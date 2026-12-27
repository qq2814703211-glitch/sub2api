//go:build integration

package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/usdt"
	"github.com/stretchr/testify/require"
)

// Use one whole-second UTC clock for the database and EVM receipt. RPC
// timestamps lose subsecond precision and setup can cross a second boundary.
func gc320LateSetup(t *testing.T, orderAge, blockAge time.Duration) (db *sql.DB, ctx context.Context, svcScan *PaymentService, svcUser *PaymentService, userID, orderID int64, txHash string) {
	t.Helper()
	client, db, ctx := gc320Postgres(t)
	gc320ApplyExtraMigrations(t, db, ctx)
	userID = gc320SeedUser(t, db, ctx)
	now := time.Now().UTC().Truncate(time.Second)
	createdAt := now.Add(-orderAge)
	blockTime := now.Add(-blockAge)
	settings := gc320NativeSettings("binance", gc320BinanceAddress)
	settings[SettingOrderTimeoutMinutes] = "1"
	settings[SettingNativeUsdtGraceMinutes] = "0"

	txHash = "0x" + strings.Repeat("e", 64)
	node := newGC320Node(t, txHash, "0x55d398326f99059ff775485246999027b3197955",
		"0x"+"4444444444444444444444444444444444444444", gc320BinanceAddress, big.NewInt(1), uint64(100), blockTime)
	srv := node.server(t)
	settings[SettingNativeUsdtRPC] = srv.URL

	svcScan, cfgA, _ := gc320CreditService(t, client, db, settings)
	cfgA.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
		return gc320QuoteFixture(now, "7"), nil
	}
	clientB, dbB := gc320SecondClient(t)
	svcUser, cfgB, _ := gc320CreditService(t, clientB, dbB, settings)
	cfgB.nativeUsdtQuoteFunc = cfgA.nativeUsdtQuoteFunc

	// Order opened orderAge ago with a 1 minute payment timeout and no grace.
	res, err := svcScan.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: "late-1",
		Now: createdAt,
	})
	require.NoError(t, err)
	require.Equal(t, "10.0001", res.PayableUSDT)

	// Backdate created_at so the chain time (blockTime) falls after the order
	// was created (and, in the late case, after its payment deadline).
	_, err = db.ExecContext(ctx, `UPDATE usdt_intents SET created_at = $2 WHERE order_id=$1`, res.OrderID, createdAt)
	require.NoError(t, err)

	var created, deadline time.Time
	require.NoError(t, db.QueryRowContext(ctx, `SELECT created_at,payment_deadline FROM usdt_intents WHERE order_id=$1`, res.OrderID).Scan(&created, &deadline))
	require.True(t, blockTime.After(created))
	require.True(t, createdAt.Add(time.Minute).Equal(deadline))
	require.Equal(t, orderAge-blockAge > time.Minute, blockTime.After(deadline))
	t.Logf("UTC created=%s block=%s deadline=%s", created.UTC(), blockTime, deadline.UTC())
	raw := gc320MustBig(t, res.PayableRawUnits)
	node.mu.Lock()
	node.logs[0]["data"] = "0x" + fmt.Sprintf("%064x", raw)
	node.logs[0]["topics"] = []string{gc320TransferTopic, gc320PadTopic("0x4444444444444444444444444444444444444444"), gc320PadTopic(gc320BinanceAddress)}
	node.receipt["logs"] = node.logs
	node.mu.Unlock()
	return db, ctx, svcScan, svcUser, userID, res.OrderID, txHash
}

// TestGC320B06LatePaymentAmbiguity proves plan L480 / reviewer B6: a final
// exact-amount transfer whose block time is after the order's payment deadline
// is ambiguous "late payment" — it is NEVER auto-credited (no usdt_claims, no
// balance change, order stays PENDING) and is recorded as a manual review that
// operators can read back. The on-time control credits exactly once.
func TestGC320B06LatePaymentAmbiguity(t *testing.T) {
	t.Run("pure_scan_review_and_dedup", func(t *testing.T) {
		db, ctx, svc, _, userID, orderID, txHash := gc320LateSetup(t, 10*time.Minute, time.Minute)
		for pass := 1; pass <= 2; pass++ {
			if pass == 2 {
				// Replay the same window rather than polling a cursor past the receipt.
				_, err := db.ExecContext(ctx, "UPDATE usdt_cursors SET retry_from_block=1, retry_to_block=110, incomplete_reason='replay' WHERE chain_identity='evm:56' AND cursor_kind='head'")
				require.NoError(t, err)
			}
			scan, err := svc.ScanNativeUsdtOnce(ctx, "binance", "b06-scan")
			require.NoError(t, err)
			require.Equal(t, 1, scan.EventsStored)
			require.Zero(t, scan.Credits)
			view, err := svc.NativeUsdtOrderEvidence(ctx, orderID)
			require.NoError(t, err)
			require.Equal(t, usdt.ReasonOutOfWindow, view.ReviewReason)
			require.Equal(t, "needs_review", view.IntentStatus)
			require.Equal(t, OrderStatusPending, view.OrderStatus)
			require.Empty(t, view.Claims)
			require.Len(t, view.Events, 1)
			require.Equal(t, txHash, view.Events[0].TxHash)
			require.Equal(t, string(usdt.SourceScan), view.Events[0].Source)
			var reviews, lookups, successes int
			require.NoError(t, db.QueryRowContext(ctx,
				`SELECT count(*) FILTER (WHERE action=$2), count(*) FILTER (WHERE action='NATIVE_USDT_TX_LOOKUP'),
				 count(*) FILTER (WHERE action IN ('ORDER_PAID','RECHARGE_SUCCESS')) FROM payment_audit_logs WHERE order_id=$1`,
				fmt.Sprint(orderID), PaymentManualReviewAction).Scan(&reviews, &lookups, &successes))
			require.Equal(t, 1, reviews)
			require.Zero(t, lookups)
			require.Zero(t, successes)
			var balance, total float64
			require.NoError(t, db.QueryRowContext(ctx, `SELECT balance, total_recharged FROM users WHERE id=$1`, userID).Scan(&balance, &total))
			require.Equal(t, 100.0, balance)
			require.Zero(t, total)
			t.Logf("pure scan %d intent=%s review=%s audits=%d lookups=%d balance=%g total=%g", pass, view.IntentStatus, view.ReviewReason, reviews, lookups, balance, total)
		}
	})

	t.Run("late_payment_not_credited_review_readable", func(t *testing.T) {
		db, ctx, svcScan, svcUser, userID, orderID, txHash := gc320LateSetup(t, 10*time.Minute, time.Minute)

		// User hash lookup: same observation path, never credits.
		res, err := svcUser.VerifyNativeUsdtTx(ctx, userID, orderID, txHash)
		require.NoError(t, err)
		require.False(t, res.Credited, "late payment must never be credited")
		t.Logf("LATE verify res=%+v check=%s", res, res.CheckNote)
		require.Equal(t, usdt.ReasonOutOfWindow, res.Reason)
		require.Equal(t, OrderStatusPending, res.Status)

		assertLateState := func(t *testing.T) {
			t.Helper()
			var claims int
			require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usdt_claims WHERE tx_hash=$1`, txHash).Scan(&claims))
			require.Equal(t, 0, claims, "late transfer must not create a usdt_claims row")
			var status string
			var tradeNo *string
			require.NoError(t, db.QueryRowContext(ctx, `SELECT status, payment_trade_no FROM payment_orders WHERE id=$1`, orderID).Scan(&status, &tradeNo))
			require.Equal(t, OrderStatusPending, status)
			require.True(t, tradeNo == nil || *tradeNo == "")
			var balance, total float64
			require.NoError(t, db.QueryRowContext(ctx, `SELECT balance, total_recharged FROM users WHERE id=$1`, userID).Scan(&balance, &total))
			require.InDelta(t, 100.0, balance, 1e-6)
			require.InDelta(t, 0.0, total, 1e-6)
			var redeem int
			require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM redeem_codes WHERE used_by=$1`, userID).Scan(&redeem))
			require.Equal(t, 0, redeem)
		}
		assertLateState(t)

		// Scanner path over the same event: also refuses to credit.
		scan, err := svcScan.ScanNativeUsdtOnce(ctx, "binance", "b06-test")
		require.NoError(t, err)
		require.Equal(t, 0, scan.Credits)
		require.GreaterOrEqual(t, scan.Reviews, 1, "scanner must count the late candidate as needing review")
		assertLateState(t)

		// Manual review row readable from payment_audit_logs and from the
		// admin evidence endpoint.
		var detailJSON string
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT detail FROM payment_audit_logs WHERE order_id=$1 AND action=$2 ORDER BY id DESC LIMIT 1`,
			fmt.Sprintf("%d", orderID), PaymentManualReviewAction).Scan(&detailJSON))
		t.Logf("review detail raw=%s", detailJSON)
		var detail map[string]any
		require.NoError(t, json.Unmarshal([]byte(detailJSON), &detail))
		require.Equal(t, usdt.ReasonOutOfWindow, detail["reason"])
		require.Equal(t, txHash, detail["blockTransactionID"])

		view, err := svcScan.NativeUsdtOrderEvidence(ctx, orderID)
		require.NoError(t, err)
		require.Equal(t, usdt.ReasonOutOfWindow, view.ReviewReason)
		require.Equal(t, OrderStatusPending, view.OrderStatus)
		require.Empty(t, view.Claims)
		require.NotEmpty(t, view.Events, "the rejected late event must be visible to the reviewer")
	})

	t.Run("on_time_control_credits_once", func(t *testing.T) {
		db, ctx, _, svcUser, userID, orderID, txHash := gc320LateSetup(t, 30*time.Second, 10*time.Second)

		res, err := svcUser.VerifyNativeUsdtTx(ctx, userID, orderID, txHash)
		require.NoError(t, err)
		t.Logf("ONTIME verify res=%+v check=%s", res, res.CheckNote)
		require.True(t, res.Credited)
		require.Equal(t, usdt.ReasonMatched, res.Reason)

		var claims int
		require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usdt_claims WHERE tx_hash=$1 AND status='active'`, txHash).Scan(&claims))
		require.Equal(t, 1, claims)
		var status string
		require.NoError(t, db.QueryRowContext(ctx, `SELECT status FROM payment_orders WHERE id=$1`, orderID).Scan(&status))
		require.Equal(t, OrderStatusCompleted, status)
		var balance float64
		require.NoError(t, db.QueryRowContext(ctx, `SELECT balance FROM users WHERE id=$1`, userID).Scan(&balance))
		require.InDelta(t, 170.0, balance, 1e-6)
	})
}

func TestGC320R07ExpiryWorkerSettlement(t *testing.T) {
	t.Run("grace_deadline_keeps_instruction_payable", func(t *testing.T) {
		f := gc320T04Setup(t)
		now := time.Now().UTC().Truncate(time.Second)
		_, err := f.db.ExecContext(f.ctx, "UPDATE payment_orders SET expires_at=$2 WHERE id=$1", f.order.OrderID, now.Add(-time.Minute))
		require.NoError(t, err)
		_, err = f.db.ExecContext(f.ctx, "UPDATE usdt_intents SET created_at=$2, payment_deadline=$3, grace_minutes=2 WHERE order_id=$1", f.order.OrderID, now.Add(-5*time.Minute), now.Add(time.Minute))
		require.NoError(t, err)
		n, err := f.svcScan.ExpireTimedOutOrders(f.ctx)
		require.NoError(t, err)
		require.Zero(t, n)
		view, err := f.svcScan.NativeUsdtOrderEvidence(f.ctx, f.order.OrderID)
		require.NoError(t, err)
		require.Equal(t, OrderStatusPending, view.OrderStatus)
		require.Equal(t, "awaiting_payment", view.IntentStatus)
		var slotStatus string
		require.NoError(t, f.db.QueryRowContext(f.ctx, "SELECT status FROM usdt_amount_slots WHERE order_id=$1", f.order.OrderID).Scan(&slotStatus))
		require.Equal(t, "active", slotStatus)
		verified, err := f.svcUser.VerifyNativeUsdtTx(f.ctx, f.userID, f.order.OrderID, f.txHash)
		require.NoError(t, err)
		require.True(t, verified.Credited)
		require.Equal(t, OrderStatusCompleted, verified.Status)
		f.assertCreditedOnce(t)
	})

	for _, via := range []string{"scanner", "manual_hash", "late_review"} {
		t.Run(via, func(t *testing.T) {
			f := gc320T04Setup(t)
			now := time.Now().UTC().Truncate(time.Second)
			deadline := now.Add(-time.Minute)
			_, err := f.db.ExecContext(f.ctx, "UPDATE payment_orders SET expires_at=$2 WHERE id=$1", f.order.OrderID, deadline)
			require.NoError(t, err)
			_, err = f.db.ExecContext(f.ctx, "UPDATE usdt_intents SET created_at=$2, payment_deadline=$3 WHERE order_id=$1", f.order.OrderID, now.Add(-10*time.Minute), deadline)
			require.NoError(t, err)
			f.node.mu.Lock()
			if via == "late_review" {
				f.node.blockTime = uint64(deadline.Add(time.Second).Unix())
			} else {
				f.node.blockTime = uint64(deadline.Add(-time.Second).Unix())
				f.node.finalized = 0
			}
			f.node.mu.Unlock()
			if via == "scanner" {
				first, err := f.svcScan.ScanNativeUsdtOnce(f.ctx, "binance", "expiry-before-finality")
				require.NoError(t, err)
				require.True(t, first.Incomplete)
				require.Equal(t, usdt.ReasonAwaitingFinality, first.IncompleteNote)
				require.Zero(t, first.Credits)
			}
			n, err := f.svcScan.ExpireTimedOutOrders(f.ctx)
			require.NoError(t, err)
			require.Equal(t, 1, n)
			view, err := f.svcScan.NativeUsdtOrderEvidence(f.ctx, f.order.OrderID)
			require.NoError(t, err)
			require.Equal(t, OrderStatusExpired, view.OrderStatus)
			if via == "manual_hash" {
				first, err := f.svcUser.VerifyNativeUsdtTx(f.ctx, f.userID, f.order.OrderID, f.txHash)
				require.NoError(t, err)
				require.Equal(t, "awaiting_confirmation", first.Reason)
				require.False(t, first.Credited)
			}
			f.node.mu.Lock()
			f.node.finalized = f.node.head
			f.node.mu.Unlock()
			if via == "manual_hash" {
				verified, err := f.svcUser.VerifyNativeUsdtTx(f.ctx, f.userID, f.order.OrderID, f.txHash)
				require.NoError(t, err)
				require.True(t, verified.Credited)
				require.Equal(t, OrderStatusCompleted, verified.Status)
			} else {
				second, err := f.svcScan.ScanNativeUsdtOnce(f.ctx, "binance", "expiry-after-finality")
				require.NoError(t, err)
				require.False(t, second.Incomplete)
				if via == "late_review" {
					require.Zero(t, second.Credits)
					require.Equal(t, 1, second.Reviews)
					view, err := f.svcScan.NativeUsdtOrderEvidence(f.ctx, f.order.OrderID)
					require.NoError(t, err)
					require.Equal(t, OrderStatusExpired, view.OrderStatus)
					require.Equal(t, usdt.ReasonOutOfWindow, view.ReviewReason)
					require.Zero(t, countClaims(t, f))
					require.Equal(t, 100.0, balanceOf(t, f, f.userID))
					return
				}
				require.Equal(t, 1, second.Credits)
			}
			f.assertCreditedOnce(t)
		})
	}
}
