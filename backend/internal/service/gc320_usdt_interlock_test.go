//go:build integration

package service

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestGC320T05 proves the bidirectional interlock with the EPUSDT era in both
// directions, using the real claim tables (247/248) and the real audit-log
// bridge, never a stubbed conflict.
//
//	direction old -> new: a tx hash already bound to another order by
//	  epusdt_payment_claims / epusdt_payment_trade_claims, or recorded as an
//	  EPUSDT manual review, must never be auto-credited to a native order.
//	direction new -> old: an EPUSDT claim for a hash a native order already
//	  owns must be refused, so one transfer never funds two orders.
func TestGC320T05(t *testing.T) {
	t.Run("legacy_claim_blocks_native_credit", func(t *testing.T) {
		f := gc320T04Setup(t)
		// A different order already owns this tx hash in the EPUSDT era.
		otherOrder := gc320SeedEpusdtOrder(t, f.db, f.ctx, f.userID)
		_, err := f.db.ExecContext(f.ctx,
			`INSERT INTO epusdt_payment_claims (block_transaction_id, order_id, trade_no, amount, actual_amount)
			 VALUES ($1,$2,'epusdt-trade-1',70,70)`, f.txHash, otherOrder)
		require.NoError(t, err)

		res, err := f.svcUser.VerifyNativeUsdtTx(f.ctx, f.userID, f.order.OrderID, f.txHash)
		require.NoError(t, err)
		t.Logf("verify with legacy claim: %+v", *res)
		require.False(t, res.Credited, "a hash owned by an EPUSDT claim must never credit natively")
		require.Equal(t, "legacy_claim_conflict", res.Reason)

		// the order stays unpaid and nothing was granted
		var status string
		require.NoError(t, f.db.QueryRowContext(f.ctx, `SELECT status FROM payment_orders WHERE id=$1`, f.order.OrderID).Scan(&status))
		require.Equal(t, OrderStatusPending, status)
		var claims, redeems int
		require.NoError(t, f.db.QueryRowContext(f.ctx, `SELECT count(*) FROM usdt_claims WHERE order_id=$1`, f.order.OrderID).Scan(&claims))
		require.NoError(t, f.db.QueryRowContext(f.ctx, `SELECT count(*) FROM redeem_codes WHERE used_by=$1`, f.userID).Scan(&redeems))
		require.Zero(t, claims)
		require.Zero(t, redeems)
	})

	t.Run("legacy_trade_claim_blocks_native_credit", func(t *testing.T) {
		f := gc320T04Setup(t)
		otherOrder := gc320SeedEpusdtOrder(t, f.db, f.ctx, f.userID)
		_, err := f.db.ExecContext(f.ctx,
			`INSERT INTO epusdt_payment_trade_claims (trade_no, order_id, block_transaction_id)
			 VALUES ('gmpay-trade-9',$1,$2)`, otherOrder, f.txHash)
		require.NoError(t, err)

		res, err := f.svcUser.VerifyNativeUsdtTx(f.ctx, f.userID, f.order.OrderID, f.txHash)
		require.NoError(t, err)
		t.Logf("verify with legacy trade claim: %+v", *res)
		require.False(t, res.Credited)
		require.Equal(t, "legacy_claim_conflict", res.Reason)
	})

	t.Run("legacy_audit_review_blocks_native_credit", func(t *testing.T) {
		f := gc320T04Setup(t)
		otherOrder := gc320SeedEpusdtOrder(t, f.db, f.ctx, f.userID)
		// Pre-claim-table era: the hash only exists in a manual review audit.
		detail := fmt.Sprintf(`{"blockTransactionID":%q}`, strings.ToUpper(strings.TrimPrefix(f.txHash, "0x")))
		_, err := f.db.ExecContext(f.ctx,
			`INSERT INTO payment_audit_logs (order_id, action, operator, detail, created_at)
			 VALUES ($1,$2,'admin',$3,NOW())`, fmt.Sprintf("%d", otherOrder), PaymentManualReviewAction, detail)
		require.NoError(t, err)

		res, err := f.svcUser.VerifyNativeUsdtTx(f.ctx, f.userID, f.order.OrderID, f.txHash)
		require.NoError(t, err)
		t.Logf("verify with legacy audit review: %+v", *res)
		require.False(t, res.Credited)
		require.Equal(t, "legacy_claim_conflict", res.Reason)
	})

	t.Run("legacy_claim_for_same_order_does_not_block", func(t *testing.T) {
		f := gc320T04Setup(t)
		// The same order's own EPUSDT claim must not block its native credit:
		// the interlock only guards cross-order double funding.
		_, err := f.db.ExecContext(f.ctx,
			`INSERT INTO epusdt_payment_claims (block_transaction_id, order_id, trade_no, amount, actual_amount)
			 VALUES ($1,$2,'epusdt-self',70,70)`, f.txHash, f.order.OrderID)
		require.NoError(t, err)

		res, err := f.svcUser.VerifyNativeUsdtTx(f.ctx, f.userID, f.order.OrderID, f.txHash)
		require.NoError(t, err)
		t.Logf("verify with own legacy claim: %+v", *res)
		require.True(t, res.Credited)
		require.Equal(t, "matched_unique", res.Reason)
		f.assertCreditedOnce(t)
	})

	t.Run("native_claim_blocks_epusdt_claim", func(t *testing.T) {
		f := gc320T04Setup(t)
		res, err := f.svcUser.VerifyNativeUsdtTx(f.ctx, f.userID, f.order.OrderID, f.txHash)
		require.NoError(t, err)
		require.True(t, res.Credited)

		// New -> old: the EPUSDT claim path must now refuse this hash for a
		// different order, reading the native claim table.
		otherOrder := gc320SeedEpusdtOrder(t, f.db, f.ctx, f.userID)
		owner, err := claimEpusdtBlockTransactionForCurrency(f.ctx, f.svcUser.entClient, f.txHash, otherOrder, "gmpay-late", 70, 70, "USDT")
		require.NoError(t, err)
		require.Equal(t, f.order.OrderID, owner, "the EPUSDT claim must be refused and report the native owner")

		var rows int
		require.NoError(t, f.db.QueryRowContext(f.ctx,
			`SELECT count(*) FROM epusdt_payment_claims WHERE order_id=$1`, otherOrder).Scan(&rows))
		require.Zero(t, rows, "no EPUSDT claim row may be created for a natively-claimed hash")
	})

	t.Run("native_claim_blocks_epusdt_claim_without_0x_prefix", func(t *testing.T) {
		f := gc320T04Setup(t)
		res, err := f.svcUser.VerifyNativeUsdtTx(f.ctx, f.userID, f.order.OrderID, f.txHash)
		require.NoError(t, err)
		require.True(t, res.Credited)

		otherOrder := gc320SeedEpusdtOrder(t, f.db, f.ctx, f.userID)
		bare := strings.TrimPrefix(f.txHash, "0x")
		owner, err := claimEpusdtBlockTransactionForCurrency(f.ctx, f.svcUser.entClient, bare, otherOrder, "gmpay-bare", 70, 70, "USDT")
		require.NoError(t, err)
		require.Equal(t, f.order.OrderID, owner, "hash form must not defeat the interlock")
	})
}
