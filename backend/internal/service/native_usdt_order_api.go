package service

import (
	"context"
	"fmt"
	"strings"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/ent/paymentorder"
	"github.com/Wei-Shaw/sub2api/internal/payment"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

func isNativeUsdtOrder(o *dbent.PaymentOrder) bool {
	if o == nil {
		return false
	}
	if strings.TrimSpace(o.PaymentType) == payment.TypeNativeUsdt {
		return true
	}
	return strings.TrimSpace(psStringValue(o.ProviderKey)) == payment.TypeNativeUsdt
}

// createNativeUsdtOrderViaOrderAPI adapts the generic CreateOrder request to
// the native_usdt channel and returns the standard response shape. It never
// selects a provider instance and never calls invokeProvider.
func (s *PaymentService) createNativeUsdtOrderViaOrderAPI(ctx context.Context, req CreateOrderRequest) (*CreateOrderResponse, error) {
	if payment.GetBasePaymentType(req.PaymentType) != payment.TypeNativeUsdt {
		return nil, infraerrors.BadRequest("UNSUPPORTED_PAYMENT_TYPE", "unsupported payment type")
	}
	if strings.TrimSpace(req.RequestedNetwork) == "" {
		return nil, infraerrors.BadRequest("NATIVE_USDT_NETWORK_REQUIRED", "network is required for native usdt").
			WithMetadata(map[string]string{"parameter": "network"})
	}
	if req.OrderType != "" && req.OrderType != payment.OrderTypeBalance {
		return nil, infraerrors.BadRequest("UNSUPPORTED_ORDER_TYPE", "native_usdt only supports balance recharge")
	}
	res, err := s.createNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID:         req.UserID,
		Amount:         req.Amount,
		OrderType:      req.OrderType,
		NetworkKey:     req.RequestedNetwork,
		IdempotencyKey: req.IdempotencyKey,
		ClientIP:       req.ClientIP,
		SrcHost:        req.SrcHost,
		SrcURL:         req.SrcURL,
		ReturnURL:      req.ReturnURL,
		PaymentSource:  req.PaymentSource,
		Locale:         req.Locale,
		Now:            time.Now().UTC(),
	}, true)
	if err != nil {
		return nil, err
	}
	expiresAt := res.OrderExpiresAt
	// The status always comes from the persisted order row: a replayed order
	// that is already cancelled, expired or completed must never be presented
	// as an instruction to pay again.
	status := strings.TrimSpace(res.Status)
	if status == "" {
		status = OrderStatusPending
	}
	return &CreateOrderResponse{
		OrderID:     res.OrderID,
		Amount:      res.OrderAmount,
		PayAmount:   res.OrderPayAmount,
		FeeRate:     res.OrderFeeRate,
		BonusAmount: 0,
		Status:      status,
		ResultType:  payment.CreatePaymentResultOrderCreated,
		PaymentType: payment.TypeNativeUsdt,
		OutTradeNo:  res.OutTradeNo,
		Currency:    res.Currency,
		ExpiresAt:   expiresAt,
		PaymentMode: "native_usdt",
		NativeUsdt:  nativeUsdtOrderView(res),
	}, nil
}

// nativeUsdtOrderView projects the persisted order instruction into the public
// view. Every amount is the exact decimal string frozen at order creation.
func nativeUsdtOrderView(res *NativeUsdtOrderResult) *NativeUsdtOrderView {
	if res == nil {
		return nil
	}
	return &NativeUsdtOrderView{
		IntentID:              res.IntentID,
		Network:               res.Network,
		NetworkDisplayName:    res.NetworkDisplayName,
		ChainIdentity:         res.ChainIdentity,
		Asset:                 res.AssetSymbol,
		AssetContract:         res.AssetContract,
		AssetDecimals:         res.AssetDecimals,
		ReceiveAddress:        res.ReceiveAddress,
		Currency:              res.Currency,
		BaseAmount:            res.BaseAmount,
		PayableUSDT:           res.PayableUSDT,
		PayableRawUnits:       res.PayableRawUnits,
		CreditAmount:          res.CreditAmount,
		RequiredConfirmations: res.RequiredConfirmations,
		QuoteSource:           res.QuoteSource,
		QuoteExpiresAt:        res.QuoteExpiresAt,
		PaymentDeadline:       res.PaymentDeadline,
		ConfigVersion:         res.ConfigVersion,
		IdempotencyReplayed:   res.IdempotencyReplayed,
	}
}

// NativeUsdtOrderViewForOrder rebuilds the frozen instruction of an existing
// order from its stored rows (never from live settings or a live quote) and
// reports the intent status plus the highest confirmation count seen for the
// order's claimed events. It is the read path behind GET /payment/orders/:id.
func (s *PaymentService) NativeUsdtOrderViewForOrder(ctx context.Context, orderID int64) (*NativeUsdtOrderView, string, int, error) {
	if s == nil || s.entClient == nil {
		return nil, "", 0, fmt.Errorf("native usdt order view unavailable")
	}
	res, err := s.loadNativeUsdtOrderResult(ctx, orderID)
	if err != nil {
		return nil, "", 0, err
	}
	intent, err := getNativeUsdtIntent(ctx, s.entClient, orderID)
	if err != nil {
		return nil, "", 0, fmt.Errorf("load native usdt intent: %w", err)
	}
	var confirmations int
	q := `SELECT COALESCE(MAX(e.confirmations), 0) FROM usdt_claims c JOIN usdt_events e ON e.id = c.event_id WHERE c.order_id = $1`
	if !nativeUsdtIsPG(s.entClient) {
		q = strings.ReplaceAll(q, "$1", "?")
	}
	rows, err := s.entClient.QueryContext(ctx, q, orderID)
	if err == nil {
		if rows.Next() {
			_ = rows.Scan(&confirmations)
		}
		_ = rows.Close()
	}
	return nativeUsdtOrderView(res), intent.Status, confirmations, nil
}

// cancelNativeUsdtOrder cancels/expires a native_usdt order without touching
// any upstream provider: there is no gateway. The reserved amount is not freed
// immediately — the slot moves to cooldown for the cooldown frozen on the
// order's intent (never the grace window, which only extends the payment
// deadline), so a late transfer cannot match a newer order.
//
// The intent is read INSIDE the transaction: if it cannot be read the whole
// cancel is rolled back and the error is returned — the order must never end
// up cancelled with its intent still awaiting_payment.
func (s *PaymentService) cancelNativeUsdtOrder(ctx context.Context, o *dbent.PaymentOrder, fs, op, ad string) (string, error) {
	if o == nil {
		return "", fmt.Errorf("cancel native usdt order: nil order")
	}
	tx, err := s.entClient.Tx(ctx)
	if err != nil {
		return "", fmt.Errorf("begin cancel native usdt transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	txClient := tx.Client()

	intent, err := getNativeUsdtIntent(ctx, txClient, o.ID)
	if err != nil {
		return "", fmt.Errorf("load native usdt intent for cancel: %w", err)
	}
	// The generic expiry worker selects by expires_at. Native orders also
	// reserve their amount throughout the frozen grace window.
	if fs == OrderStatusExpired && !time.Now().After(intent.PaymentDeadline) {
		return "", nil
	}
	updated, err := tx.PaymentOrder.Update().
		Where(paymentorder.IDEQ(o.ID), paymentorder.StatusEQ(OrderStatusPending)).
		SetStatus(fs).
		Save(ctx)
	if err != nil {
		return "", fmt.Errorf("update native usdt order status: %w", err)
	}
	if updated > 0 {
		cooldownMinutes := intent.CooldownMinutes
		if cooldownMinutes < 0 {
			cooldownMinutes = defaultNativeUsdtCooldownMinutes
		}
		until := time.Now().UTC().Add(time.Duration(cooldownMinutes) * time.Minute)
		if _, err := moveNativeUsdtSlotToCooldown(ctx, txClient, o.ID, until); err != nil {
			return "", err
		}
		if _, err := txClient.ExecContext(ctx, nativeUsdtIntentCancelQuery(nativeUsdtPG(txClient)), intent.ID); err != nil {
			return "", fmt.Errorf("mark native usdt intent: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("commit cancel native usdt: %w", err)
	}
	if updated > 0 {
		auditAction := "ORDER_CANCELLED"
		if fs == OrderStatusExpired {
			auditAction = "ORDER_EXPIRED"
		}
		s.writeAuditLog(ctx, o.ID, auditAction, op, map[string]any{"detail": ad, "native_usdt": true})
	}
	if updated == 0 {
		return "", nil
	}
	return checkPaidResultCancelled, nil
}

func nativeUsdtIntentCancelQuery(pg bool) string {
	if pg {
		return `UPDATE usdt_intents SET status = 'needs_review', updated_at = NOW() WHERE id = $1 AND status IN ('awaiting_payment','awaiting_confirmation')`
	}
	return `UPDATE usdt_intents SET status = 'needs_review', updated_at = CURRENT_TIMESTAMP WHERE id = ? AND status IN ('awaiting_payment','awaiting_confirmation')`
}
