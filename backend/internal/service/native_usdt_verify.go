package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/usdt"
)

// NativeUsdtVerifyResult is the service-level answer to POST /orders/:id/verify-tx.
// It reports progress and the persisted outcome; only a unique, final transfer
// actually claims an event and moves the order to Paid.
type NativeUsdtVerifyResult struct {
	OrderID         int64  `json:"order_id"`
	Status          string `json:"status"`
	IntentStatus    string `json:"intent_status"`
	OutTradeNo      string `json:"out_trade_no"`
	TxHash          string `json:"tx_hash"`
	Network         string `json:"network"`
	Matched         bool   `json:"matched"`
	Credited        bool   `json:"credited"`
	AlreadyCredited bool   `json:"already_credited"`
	Confirmations   uint64 `json:"confirmations"`
	RequiredConfs   int    `json:"required_confirmations"`
	Reason          string `json:"reason"`
	PayableUSDT     string `json:"payable_usdt"`
	CreditAmount    string `json:"credit_amount"`
	PaymentDeadline string `json:"payment_deadline"`
	CheckNote       string `json:"check_note,omitempty"`
}

// ErrNativeUsdtTxRateLimited reports too many lookup attempts on one order.
var ErrNativeUsdtTxRateLimited = errors.New("native usdt tx lookup rate limited")

// VerifyNativeUsdtTx handles a user-submitted transaction hash for their own
// order. The hash is only an index into the same observation + matcher the
// scanner uses: an unconfirmed transfer records progress, a wrong asset or
// another order's hash never claims, and a repeated query returns the same
// persisted state.
func (s *PaymentService) VerifyNativeUsdtTx(ctx context.Context, userID, orderID int64, txHash string) (*NativeUsdtVerifyResult, error) {
	if s == nil || s.entClient == nil || s.configService == nil {
		return nil, errors.New("native usdt verify unavailable")
	}
	txHash = strings.TrimSpace(txHash)
	if len(txHash) == 0 || len(txHash) > 128 {
		return nil, infraerrors.BadRequest("INVALID_TX_HASH", "transaction hash is required")
	}
	order, err := s.entClient.PaymentOrder.Get(ctx, orderID)
	if err != nil {
		if dbent.IsNotFound(err) {
			return nil, infraerrors.NotFound("NOT_FOUND", "order not found")
		}
		return nil, fmt.Errorf("load order: %w", err)
	}
	if order.UserID != userID {
		return nil, infraerrors.Forbidden("FORBIDDEN", "no permission for this order")
	}
	if !isNativeUsdtOrder(order) {
		return nil, infraerrors.BadRequest("INVALID_PAYMENT_TYPE", "order is not a native_usdt order")
	}
	intent, err := getNativeUsdtIntent(ctx, s.entClient, orderID)
	if err != nil {
		return nil, fmt.Errorf("load native usdt intent: %w", err)
	}
	txHash = normalizeNativeUsdtTxHash(intent.NetworkKey, txHash)
	res := &NativeUsdtVerifyResult{
		OrderID:         order.ID,
		Status:          order.Status,
		IntentStatus:    intent.Status,
		OutTradeNo:      intent.OutTradeNo,
		TxHash:          txHash,
		Network:         intent.NetworkKey,
		RequiredConfs:   intent.RequiredConfirmations,
		PayableUSDT:     intent.PayableAmount,
		CreditAmount:    intent.ExpectedCredit,
		PaymentDeadline: intent.PaymentDeadline.UTC().Format(time.RFC3339),
	}
	if order.Status == OrderStatusCompleted || order.Status == OrderStatusPaid || order.Status == OrderStatusRecharging {
		res.Matched = true
		res.Credited = false
		res.AlreadyCredited = order.Status == OrderStatusCompleted
		res.Reason = "order_already_paid"
		return res, nil
	}
	profile, ok := profileForNetworkKey(intent.NetworkKey)
	if !ok {
		return nil, fmt.Errorf("no chain profile for %s", intent.NetworkKey)
	}
	// Per-order lookup throttle: count manual_tx observations already stored
	// for this order's tx in the recent window. Repeated clicks are cheap (no
	// chain call) and never change the outcome.
	if s.nativeUsdtLookupTooFrequent(ctx, orderID) {
		return nil, infraerrors.TooManyRequests("NATIVE_USDT_TX_LOOKUP_RATE_LIMITED", "too many transaction lookups for this order, retry shortly")
	}
	source, err := s.nativeUsdtChainSource(ctx, profile, nativeUsdtIntentRPCVersion(intent, order.ProviderSnapshot))
	if err != nil {
		return nil, err
	}
	if err := source.VerifyChain(ctx); err != nil {
		return nil, nativeUsdtNodeError(err)
	}
	observations, verr := source.VerifyTransaction(ctx, txHash, usdt.SourceManualTx)
	if verr != nil {
		if usdt.IsTransientRejection(verr) {
			res.Reason = "awaiting_confirmation"
			res.CheckNote = usdt.RejectionCode(verr)
			return res, nil
		}
		res.Reason = usdt.RejectionCode(verr)
		if res.Reason == "" {
			return nil, nativeUsdtNodeError(verr)
		}
		res.CheckNote = res.Reason
		return res, nil
	}
	eventIDs, err := s.storeNativeUsdtObservations(ctx, observations)
	if err != nil {
		return nil, err
	}
	decision, err := s.claimAndCreditNativeUsdtTransaction(ctx, intent, observations, eventIDs, false)
	if err != nil {
		return nil, err
	}
	res.Confirmations = decision.Confirmations
	res.Reason = decision.Reason
	switch decision.Reason {
	case usdt.ReasonAwaitingFinality:
		res.Reason = "awaiting_confirmation"
	case usdt.ReasonNoTransfer:
		res.Reason = "no_matching_transfer"
	case "order_already_paid":
		current, err := s.entClient.PaymentOrder.Get(ctx, orderID)
		if err != nil {
			return nil, fmt.Errorf("read back paid usdt order: %w", err)
		}
		res.Status = current.Status
		res.Matched = true
		res.AlreadyCredited = current.Status == OrderStatusCompleted
		res.IntentStatus = "verified"
	}
	if decision.Credited {
		order, err := s.entClient.PaymentOrder.Get(ctx, orderID)
		if err != nil {
			return nil, fmt.Errorf("read back fulfilled usdt order: %w", err)
		}
		res.Matched = true
		res.Credited = true
		res.Status = order.Status
		res.IntentStatus = "verified"
	} else if decision.ReviewNeeded {
		_, err := s.recordNativeUsdtScanReview(ctx, orderID, decision.Reason, txHash, decision.ReviewDetail)
		if err != nil {
			return nil, err
		}
		res.IntentStatus = "needs_review"
	}

	return res, nil
}

func normalizeNativeUsdtTxHash(networkKey, txHash string) string {
	txHash = strings.TrimSpace(txHash)
	if strings.EqualFold(strings.TrimSpace(networkKey), "solana") {
		return txHash
	}
	return strings.ToLower(txHash)
}

func (s *PaymentService) nativeUsdtLookupTooFrequent(ctx context.Context, orderID int64) bool {
	// Keep the guard cheap: a hard cap on manual_tx rows per order in the last
	// minute; a normal user retries a handful of times, a script cannot spin.
	var q string
	if nativeUsdtIsPG(s.entClient) {
		q = `SELECT COUNT(*) FROM payment_audit_logs WHERE order_id=$1 AND action='NATIVE_USDT_TX_LOOKUP' AND created_at > NOW() - interval '1 minute'`
	} else {
		q = `SELECT COUNT(*) FROM payment_audit_logs WHERE order_id=? AND action='NATIVE_USDT_TX_LOOKUP' AND created_at > datetime('now','-1 minute')`
	}
	rows, err := s.entClient.QueryContext(ctx, q, fmt.Sprintf("%d", orderID))
	if err != nil {
		return false
	}
	defer func() { _ = rows.Close() }()
	var n int
	if rows.Next() {
		_ = rows.Scan(&n)
	}
	if n >= 30 {
		return true
	}
	_ = writePaymentAuditLogErr(ctx, s.entClient, orderID, "NATIVE_USDT_TX_LOOKUP", "user", map[string]any{"at": time.Now().UTC().Format(time.RFC3339)})
	return false
}

// ensure dbent import stays used even if helpers change.
var _ *dbent.Client
