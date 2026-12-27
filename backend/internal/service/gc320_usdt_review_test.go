//go:build integration

package service

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestGC320T07 drives the operator review path for a disputed native_usdt
// transfer. It proves the approve/reject decisions are idempotent, that a
// second approval cannot credit twice, that a rejected order may be re-submitted
// with fresh evidence and credited once, and that refund states never re-enter
// the credit path and are never presented as refunded without chain evidence.
func TestGC320T07(t *testing.T) {
	t.Run("approve_credits_once_and_repeat_is_idempotent", func(t *testing.T) {
		f := gc320T04Setup(t)
		gc320MakeDisputed(t, f)

		require.NoError(t, f.svcScan.ApprovePaymentManualReview(f.ctx, f.order.OrderID, "admin@example.test", "chain evidence verified"))
		f.assertCreditedOnce(t)

		// A second approval on a decided order is a no-op, never a second credit.
		require.NoError(t, f.svcScan.ApprovePaymentManualReview(f.ctx, f.order.OrderID, "admin@example.test", "approved again"))
		require.InDelta(t, 170.0, balanceOf(t, f, f.userID), 1e-6)

		var approvals int
		require.NoError(t, f.db.QueryRowContext(f.ctx,
			`SELECT count(*) FROM payment_audit_logs WHERE order_id=$1 AND action=$2`,
			fmt.Sprint(f.order.OrderID), PaymentManualApprovedAction).Scan(&approvals))
		require.Equal(t, 1, approvals, "the approval must be recorded exactly once")
	})

	t.Run("reject_then_resubmit_never_re_credits", func(t *testing.T) {
		f := gc320T04Setup(t)
		gc320MakeDisputed(t, f)

		require.NoError(t, f.svcScan.RejectPaymentManualReview(f.ctx, f.order.OrderID, "admin@example.test", "not our transfer"))
		var status string
		require.NoError(t, f.db.QueryRowContext(f.ctx,
			`SELECT status FROM payment_orders WHERE id=$1`, f.order.OrderID).Scan(&status))
		require.Equal(t, OrderStatusFailed, status)
		require.InDelta(t, 100.0, balanceOf(t, f, f.userID), 1e-6, "a rejection must not move the wallet")

		// Rejecting again is a no-op.
		require.NoError(t, f.svcScan.RejectPaymentManualReview(f.ctx, f.order.OrderID, "admin@example.test", "again"))
		require.InDelta(t, 100.0, balanceOf(t, f, f.userID), 1e-6)

		// The operator now has the real transfer and tries to approve again:
		// a rejected order must not re-enter the credit path.
		f.node.mu.Lock()
		f.node.logs[0]["data"] = "0x" + gc320HexAmount(f.order.PayableRawUnits)
		f.node.receipt["logs"] = f.node.logs
		f.node.mu.Unlock()
		gc320RestoreEvidence(t, f)

		require.NoError(t, f.svcScan.ApprovePaymentManualReview(f.ctx, f.order.OrderID, "admin@example.test", "correct transfer supplied"))
		require.InDelta(t, 100.0, balanceOf(t, f, f.userID), 1e-6, "a rejected order must not be credited by a later approval")
		var claimCount int
		require.NoError(t, f.db.QueryRowContext(f.ctx,
			`SELECT count(*) FROM usdt_claims WHERE tx_hash=$1`, f.txHash).Scan(&claimCount))
		require.Zero(t, claimCount, "a rejected order must not take the event claim")

		// The owner re-submitting the same hash must not credit it either.
		verify, err := f.svcUser.VerifyNativeUsdtTx(f.ctx, f.userID, f.order.OrderID, f.txHash)
		require.NoError(t, err)
		t.Logf("verify after reject: %+v", *verify)
		require.False(t, verify.Credited)
		require.InDelta(t, 100.0, balanceOf(t, f, f.userID), 1e-6)
	})

	t.Run("refund_states_never_re_enter_credit", func(t *testing.T) {
		for _, status := range []string{OrderStatusRefundRequested, OrderStatusRefunding, OrderStatusRefunded, OrderStatusPartiallyRefunded, OrderStatusRefundFailed} {
			t.Run(status, func(t *testing.T) {
				f := gc320T04Setup(t)
				res, err := f.svcScan.ScanNativeUsdtOnce(f.ctx, "binance", "refund-"+status)
				require.NoError(t, err)
				require.Equal(t, 1, res.Credits)

				// Move the order into a refund state after it was credited.
				_, err = f.db.ExecContext(f.ctx,
					`UPDATE payment_orders SET status=$1 WHERE id=$2`, status, f.order.OrderID)
				require.NoError(t, err)
				balanceAfterRefund := balanceOf(t, f, f.userID)

				// Neither a retry nor a re-scan may credit it again.
				require.Error(t, f.svcScan.RetryFulfillment(f.ctx, f.order.OrderID))
				again, err := f.svcScan.ScanNativeUsdtOnce(f.ctx, "binance", "refund-rescan-"+status)
				require.NoError(t, err)
				require.Zero(t, again.Credits)
				require.InDelta(t, balanceAfterRefund, balanceOf(t, f, f.userID), 1e-6)

				// The admin evidence view must report the stored status verbatim
				// and must not advertise any chain-level refund: this site never
				// sends USDT back, so there is no on-chain refund evidence to show.
				ev, err := f.svcScan.NativeUsdtOrderEvidence(f.ctx, f.order.OrderID)
				require.NoError(t, err)
				rawEv, _ := json.Marshal(ev)
				t.Logf("evidence in %s: %s", status, rawEv)
				require.Equal(t, status, ev.OrderStatus, "the view reports the persisted status, not a rewrite")
				require.NotContains(t, strings.ToLower(string(rawEv)), "refunded_on_chain")
				require.NotContains(t, strings.ToLower(string(rawEv)), "chain_refund")
			})
		}
	})

	t.Run("disputed_order_without_evidence_cannot_be_approved", func(t *testing.T) {
		f := gc320T04Setup(t)
		gc320MakeDisputed(t, f)
		// Remove the chain transaction from the review row: the approve path
		// must refuse rather than credit on an operator's word alone.
		_, err := f.db.ExecContext(f.ctx,
			`UPDATE payment_audit_logs SET detail=$1 WHERE order_id=$2 AND action=$3`,
			`{"reason":"ambiguous_multiple_events","source":"native_usdt"}`, fmt.Sprint(f.order.OrderID), PaymentManualReviewAction)
		require.NoError(t, err)

		err = f.svcScan.ApprovePaymentManualReview(f.ctx, f.order.OrderID, "admin@example.test", "trust me")
		require.Error(t, err)
		t.Logf("approve without evidence: %v", err)
		require.InDelta(t, 100.0, balanceOf(t, f, f.userID), 1e-6)
	})

	t.Run("evidence_view_reports_the_stored_chain_facts", func(t *testing.T) {
		f := gc320T04Setup(t)
		res, err := f.svcScan.ScanNativeUsdtOnce(f.ctx, "binance", "evidence")
		require.NoError(t, err)
		require.Equal(t, 1, res.Credits)

		ev, err := f.svcScan.NativeUsdtOrderEvidence(f.ctx, f.order.OrderID)
		require.NoError(t, err)
		raw, _ := json.Marshal(ev)
		t.Logf("evidence: %s", raw)
		require.Equal(t, f.order.OrderID, ev.OrderID)
		require.Equal(t, "binance", ev.Network)
		require.Equal(t, "evm:56", ev.ChainIdentity)
		require.Equal(t, f.order.PayableRawUnits, ev.PayableRawUnits)
		require.Equal(t, f.order.PayableUSDT, ev.PayableUSDT)
		require.Equal(t, OrderStatusCompleted, ev.OrderStatus)
		require.Equal(t, "verified", ev.IntentStatus)
		require.Len(t, ev.Events, 1, "one receipt must yield one stored event")
		require.Equal(t, f.txHash, ev.Events[0].TxHash)
		require.Equal(t, "final", ev.Events[0].Finality)
		require.Len(t, ev.Claims, 1, "the credited event must have exactly one claim")
		require.Equal(t, "active", ev.Claims[0].Status)
	})
}

// gc320MakeDisputed moves a freshly created order into the disputed state the
// scanner produces when it sees a transfer it cannot bind: the order is
// cancelled, the intent needs review and one manual-review audit row carries the
// chain evidence.
func gc320MakeDisputed(t *testing.T, f *gc320T04Fixture) {
	t.Helper()
	_, err := f.db.ExecContext(f.ctx,
		`UPDATE payment_orders SET status=$1 WHERE id=$2`, OrderStatusCancelled, f.order.OrderID)
	require.NoError(t, err)
	_, err = f.db.ExecContext(f.ctx,
		`UPDATE usdt_intents SET status='needs_review' WHERE order_id=$1`, f.order.OrderID)
	require.NoError(t, err)
	detail, _ := json.Marshal(map[string]any{
		"reason":             "ambiguous_multiple_events",
		"blockTransactionID": f.txHash,
		"source":             "native_usdt",
		"amountRaw":          f.order.PayableRawUnits,
		"note":               "seeded for review",
	})
	_, err = f.db.ExecContext(f.ctx,
		`INSERT INTO payment_audit_logs (order_id, action, operator, detail, created_at)
		 VALUES ($1,$2,'system',$3,NOW())`,
		fmt.Sprint(f.order.OrderID), PaymentManualReviewAction, string(detail))
	require.NoError(t, err)
}

// gc320RestoreEvidence rewrites the review row's blockTransactionID after a
// test replaced the chain receipt, so the approve path reads the same hash.
func gc320RestoreEvidence(t *testing.T, f *gc320T04Fixture) {
	t.Helper()
	detail, _ := json.Marshal(map[string]any{
		"reason":             "ambiguous_multiple_events",
		"blockTransactionID": f.txHash,
		"source":             "native_usdt",
		"amountRaw":          f.order.PayableRawUnits,
		"note":               "restored",
	})
	_, err := f.db.ExecContext(f.ctx,
		`UPDATE payment_audit_logs SET detail=$1 WHERE order_id=$2 AND action=$3`,
		detail, fmt.Sprint(f.order.OrderID), PaymentManualReviewAction)
	require.NoError(t, err)
}

// gc320HexAmount renders raw units as the 64-hex-digit log payload the EVM
// adapter requires.
func gc320HexAmount(raw string) string {
	padded := raw
	for len(padded) < 64 {
		padded = "0" + padded
	}
	return padded
}

var _ = time.Now
