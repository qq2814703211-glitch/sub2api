package service

import (
	"context"
	"fmt"
	"strings"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/ent/paymentauditlog"
	"github.com/Wei-Shaw/sub2api/ent/paymentorder"
	"github.com/Wei-Shaw/sub2api/internal/payment"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/usdt"
)

// approveNativeUsdtManualReview is the operator path for a disputed
// native_usdt transfer. It re-runs the SAME chain source + matcher the scanner
// uses (evidence de-duplication is identical) and only the status transition
// differs: a Cancelled/Expired order and a needs_review intent may be recovered.
// Every uniqueness gate (event claim, active intent claim, legacy interlock,
// matcher) still applies, so approving twice or approving a transfer already
// bound to another order cannot credit twice.
func (s *PaymentService) approveNativeUsdtManualReview(ctx context.Context, orderID int64, operator, note string) error {
	note = strings.TrimSpace(note)
	if note == "" {
		return infraerrors.BadRequest("REVIEW_NOTE_REQUIRED", "approval note is required")
	}
	order, err := s.entClient.PaymentOrder.Get(ctx, orderID)
	if err != nil {
		return infraerrors.NotFound("NOT_FOUND", "order not found")
	}
	if payment.GetBasePaymentType(order.PaymentType) != payment.TypeNativeUsdt {
		return infraerrors.BadRequest("INVALID_PROVIDER", "order is not a native_usdt order")
	}
	decision, derr := manualReviewDecisionWithClient(ctx, s.entClient, orderID)
	if derr != nil {
		return derr
	}
	if decision == PaymentManualApprovedAction {
		return s.executeFulfillment(ctx, orderID)
	}
	if decision != "" {
		return nil
	}
	review, rerr := latestManualReviewWithClient(ctx, s.entClient, orderID)
	if rerr != nil {
		return rerr
	}
	txHash := strings.TrimSpace(manualReviewBlockTransactionID(review.Detail))
	if txHash == "" {
		return infraerrors.BadRequest("MANUAL_REVIEW_EVIDENCE_MISSING", "manual review has no blockchain transaction")
	}
	intent, ierr := getNativeUsdtIntent(ctx, s.entClient, orderID)
	if ierr != nil {
		return infraerrors.BadRequest("MANUAL_REVIEW_EVIDENCE_MISSING", "native_usdt order has no frozen intent")
	}
	profile, ok := profileForNetworkKey(intent.NetworkKey)
	if !ok {
		return fmt.Errorf("no chain profile for %s", intent.NetworkKey)
	}
	source, serr := s.nativeUsdtChainSource(ctx, profile, nativeUsdtIntentRPCVersion(intent, order.ProviderSnapshot))
	if serr != nil {
		return serr
	}
	if verr := source.VerifyChain(ctx); verr != nil {
		return nativeUsdtNodeError(verr)
	}
	observations, oerr := source.VerifyTransaction(ctx, txHash, usdt.SourceManualTx)
	if oerr != nil {
		code := usdt.RejectionCode(oerr)
		if code == "" {
			return nativeUsdtNodeError(oerr)
		}
		return infraerrors.BadRequest("MANUAL_REVIEW_EVIDENCE_INVALID", "chain evidence rejected: "+code)
	}
	eventIDs, err := s.storeNativeUsdtObservations(ctx, observations)
	if err != nil {
		return err
	}
	credit, err := s.claimAndCreditNativeUsdtTransaction(ctx, intent, observations, eventIDs, true)
	if err != nil {
		return err
	}
	if credit.Reason == usdt.ReasonAwaitingFinality {
		return infraerrors.Conflict("MANUAL_REVIEW_NOT_FINAL", "transfer is not final yet")
	}
	if !credit.Credited {
		return infraerrors.Conflict("MANUAL_REVIEW_NOT_CREDITABLE", "evidence cannot credit this order: "+credit.Reason)
	}
	obs := credit.Observation
	detail := map[string]any{
		"note":               note,
		"blockTransactionID": txHash,
		"eventIndex":         obs.EventIndex,
		"amountRaw":          obs.AmountRaw.String(),
		"source":             "native_usdt",
		"approvedVia":        "manual_review",
	}
	if err := writePaymentAuditLogErr(ctx, s.entClient, orderID, PaymentManualApprovedAction, operator, detail); err != nil {
		return fmt.Errorf("approve native usdt manual review: write audit: %w", err)
	}
	return nil
}

// rejectNativeUsdtManualReviewInOwnTx closes a disputed native_usdt order
// without any balance movement. It is idempotent: an already decided order is a
// no-op, and an order that is already Paid/Completed/Refunding cannot be
// rejected (it is no longer "awaiting review").
func (s *PaymentService) rejectNativeUsdtManualReviewInOwnTx(ctx context.Context, orderID int64, operator, note string) error {
	tx, err := s.entClient.Tx(ctx)
	if err != nil {
		return fmt.Errorf("begin reject native usdt manual review: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	txCtx := dbent.NewTxContext(ctx, tx)
	client := tx.Client()
	order, err := paymentOrderForManualReviewUpdate(txCtx, tx, orderID)
	if err != nil {
		if dbent.IsNotFound(err) {
			return infraerrors.NotFound("NOT_FOUND", "order not found")
		}
		return fmt.Errorf("load native usdt manual review order: %w", err)
	}
	if payment.GetBasePaymentType(order.PaymentType) != payment.TypeNativeUsdt {
		return infraerrors.BadRequest("INVALID_PROVIDER", "order is not a native_usdt order")
	}
	decision, derr := manualReviewDecisionWithClient(txCtx, client, orderID)
	if derr != nil {
		return derr
	}
	if decision != "" {
		return nil
	}
	if _, rerr := latestManualReviewWithClient(txCtx, client, orderID); rerr != nil {
		return rerr
	}
	updated, uerr := client.PaymentOrder.Update().
		Where(paymentorder.IDEQ(orderID), paymentorder.StatusIn(OrderStatusPending, OrderStatusCancelled, OrderStatusExpired)).
		SetStatus(OrderStatusFailed).
		SetFailedAt(time.Now()).
		SetFailedReason("manual payment review rejected").
		Save(txCtx)
	if uerr != nil {
		return fmt.Errorf("reject native usdt manual review: %w", uerr)
	}
	if updated == 0 {
		return infraerrors.Conflict("MANUAL_REVIEW_STATE_CHANGED", "order is no longer awaiting manual review")
	}
	if werr := writePaymentAuditLogErr(txCtx, client, orderID, PaymentManualRejectedAction, operator, map[string]any{"note": note, "source": "native_usdt"}); werr != nil {
		return fmt.Errorf("reject native usdt manual review: write audit: %w", werr)
	}
	if cerr := tx.Commit(); cerr != nil {
		return fmt.Errorf("commit rejected native usdt manual review: %w", cerr)
	}
	return nil
}

var _ = paymentauditlog.ActionEQ
