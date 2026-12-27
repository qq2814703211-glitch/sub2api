//go:build integration

package service

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/payment"
	"github.com/Wei-Shaw/sub2api/internal/usdt"
	"github.com/stretchr/testify/require"
)

// TestGC320T02 proves the finality-rollback contract (plan L481, L543):
//
//   - a reorg seen BEFORE confirmation never credits;
//   - once an event was final and credited, a later reorg only pauses that
//     event from being credited again and records operator review - it must
//     NOT reverse the user's wallet;
//   - the completed order, its trade proof, the used redeem code, the wallet
//     (balance 170 / total_recharged 70) and the original RECHARGE_SUCCESS
//     audit all stay intact;
//   - repeated notifications, rescans, the owner's own lookup and the admin
//     retry must neither add nor take money;
//   - two transfer events of the SAME transaction keep independent identities
//     (event_index 0 is targeted precisely, not widened to the whole tx).
func TestGC320T02(t *testing.T) {
	t.Run("reorged_after_credit_pauses_and_reviews_without_reversal", func(t *testing.T) {
		f := gc320T04Setup(t)
		res, err := f.svcScan.ScanNativeUsdtOnce(f.ctx, "binance", "reorg-1")
		require.NoError(t, err)
		require.Equal(t, 1, res.Credits)
		f.assertCreditedOnce(t)

		orderIDText := fmt.Sprintf("%d", f.order.OrderID)

		// The chain now reports the block at a different hash: the observation
		// is no longer canonical and the scan must demote it.
		obs := f.reorgedObservation(t)
		reorg, err := f.svcScan.nativeUsdtEventReorged(f.ctx, obs)
		require.NoError(t, err)
		t.Logf("first reorg: %+v", *reorg)
		require.True(t, reorg.ClaimPaused, "the active claim must be paused")
		require.True(t, reorg.ReviewNeeded, "an operator must review a reorged credit")
		require.True(t, reorg.ReviewRecorded, "a manual-review audit row must be stored")
		require.Equal(t, f.order.OrderID, reorg.OrderID)
		require.NotEqual(t, "reorged_credit_reversed", reorg.Reason,
			"the contract forbids reversing a final credit automatically")

		// claim paused, event demoted, intent moved to review
		var claimStatus, eventFinality, orderStatus, intentStatus, orderTradeNo string
		require.NoError(t, f.db.QueryRowContext(f.ctx,
			`SELECT status FROM usdt_claims WHERE event_id=$1`, reorg.EventID).Scan(&claimStatus))
		require.NoError(t, f.db.QueryRowContext(f.ctx,
			`SELECT finality FROM usdt_events WHERE id=$1`, reorg.EventID).Scan(&eventFinality))
		require.NoError(t, f.db.QueryRowContext(f.ctx,
			`SELECT status, payment_trade_no FROM payment_orders WHERE id=$1`, f.order.OrderID).Scan(&orderStatus, &orderTradeNo))
		require.NoError(t, f.db.QueryRowContext(f.ctx,
			`SELECT status FROM usdt_intents WHERE order_id=$1`, f.order.OrderID).Scan(&intentStatus))
		require.Equal(t, "reorg_paused", claimStatus)
		require.Equal(t, string(usdt.FinalityReorged), eventFinality)
		require.Equal(t, OrderStatusCompleted, orderStatus, "the credited order stays completed")
		require.Equal(t, f.txHash, strings.ToLower(orderTradeNo), "the original chain proof stays on the order")
		require.Equal(t, "needs_review", intentStatus)

		// the wallet is NEVER reversed: balance 170, total_recharged 70
		var balance, totalRecharged float64
		require.NoError(t, f.db.QueryRowContext(f.ctx,
			`SELECT balance, total_recharged FROM users WHERE id=$1`, f.userID).Scan(&balance, &totalRecharged))
		require.InDelta(t, 170.0, balance, 1e-6, "a reorg after final credit must not take the credit back")
		require.InDelta(t, 70.0, totalRecharged, 1e-6)
		t.Logf("PG order=%s claim=%s intent=%s balance=%g total_recharged=%g", orderStatus, claimStatus, intentStatus, balance, totalRecharged)

		// the used redeem code stays used
		var codeStatus string
		require.NoError(t, f.db.QueryRowContext(f.ctx,
			`SELECT status FROM redeem_codes WHERE used_by=$1`, f.userID).Scan(&codeStatus))
		require.Equal(t, StatusUsed, codeStatus)

		// the original successful fulfillment stays auditable, exactly once
		var successAudits, paidAudits int
		require.NoError(t, f.db.QueryRowContext(f.ctx,
			`SELECT count(*) FROM payment_audit_logs WHERE order_id=$1 AND action='RECHARGE_SUCCESS'`, orderIDText).Scan(&successAudits))
		require.NoError(t, f.db.QueryRowContext(f.ctx,
			`SELECT count(*) FROM payment_audit_logs WHERE order_id=$1 AND action='ORDER_PAID'`, orderIDText).Scan(&paidAudits))
		require.Equal(t, 1, successAudits)
		require.Equal(t, 1, paidAudits)

		// an operator-review row is recorded, pointing at the same tx
		var reviewRows int
		var reviewDetail string
		require.NoError(t, f.db.QueryRowContext(f.ctx,
			`SELECT count(*) FROM payment_audit_logs WHERE order_id=$1 AND action=$2`,
			orderIDText, PaymentManualReviewAction).Scan(&reviewRows))
		require.Equal(t, 1, reviewRows, "exactly one manual-review row for the reorged credit")
		require.NoError(t, f.db.QueryRowContext(f.ctx,
			`SELECT detail::text FROM payment_audit_logs WHERE order_id=$1 AND action=$2 ORDER BY id DESC LIMIT 1`,
			orderIDText, PaymentManualReviewAction).Scan(&reviewDetail))
		require.Contains(t, strings.ToLower(reviewDetail), f.txHash)
		require.Contains(t, reviewDetail, "event_reorged_after_final_credit")

		// A second sighting of the same non-canonical block is a no-op: no new
		// review row, no balance change, no order/code change.
		again, err := f.svcScan.nativeUsdtEventReorged(f.ctx, obs)
		require.NoError(t, err)
		t.Logf("second reorg: %+v", *again)
		require.False(t, again.ClaimPaused, "an already-paused claim is not paused twice")
		require.False(t, again.ReviewRecorded)
		var reviewRowsAfter int
		require.NoError(t, f.db.QueryRowContext(f.ctx,
			`SELECT count(*) FROM payment_audit_logs WHERE order_id=$1 AND action=$2`,
			orderIDText, PaymentManualReviewAction).Scan(&reviewRowsAfter))
		require.Equal(t, 1, reviewRowsAfter, "repeated reorg sightings must not duplicate the review row")

		// The owner's own lookup after the reorg reports the completed order
		// and must not add or take money.
		verify, err := f.svcUser.VerifyNativeUsdtTx(f.ctx, f.userID, f.order.OrderID, f.txHash)
		require.NoError(t, err)
		t.Logf("verify after reorg: %+v", *verify)
		require.False(t, verify.Credited)
		require.Equal(t, OrderStatusCompleted, verify.Status)
		require.Equal(t, "order_already_paid", verify.Reason)

		// The admin retry refuses a completed order and moves nothing.
		retryErr := f.svcUser.RetryFulfillment(f.ctx, f.order.OrderID)
		require.Error(t, retryErr, "retrying a completed order must be refused")
		t.Logf("retry after reorg: %v", retryErr)

		require.NoError(t, f.db.QueryRowContext(f.ctx,
			`SELECT balance, total_recharged FROM users WHERE id=$1`, f.userID).Scan(&balance, &totalRecharged))
		require.InDelta(t, 170.0, balance, 1e-6, "no path may auto-credit or auto-debit after the reorg")
		require.InDelta(t, 70.0, totalRecharged, 1e-6)
		require.NoError(t, f.db.QueryRowContext(f.ctx,
			`SELECT status FROM redeem_codes WHERE used_by=$1`, f.userID).Scan(&codeStatus))
		require.Equal(t, StatusUsed, codeStatus)
		require.NoError(t, f.db.QueryRowContext(f.ctx,
			`SELECT count(*) FROM payment_audit_logs WHERE order_id=$1 AND action='RECHARGE_SUCCESS'`, orderIDText).Scan(&successAudits))
		require.Equal(t, 1, successAudits)
	})

	t.Run("reorg_before_confirmation_never_credits", func(t *testing.T) {
		// Start from a committed final event. Only the demotion transaction
		// may change its state, for both precise observations and scan gaps.
		f := gc320T04Setup(t)
		for _, path := range []string{"event", "tx_gap"} {
			t.Run(path, func(t *testing.T) {
				obs := f.reorgedObservation(t)
				if path == "tx_gap" {
					obs.TxHash = "0x" + strings.Repeat("d", 64)
				}
				final := obs
				final.Finality = usdt.FinalityFinal
				final.Confirmations = 10
				id, err := nativeUsdtUpsertEvent(f.ctx, f.svcScan.entClient, final)
				require.NoError(t, err)
				check := func(expected usdt.FinalityState, confirmations int) {
					t.Helper()
					var state string
					var count int
					require.NoError(t, f.db.QueryRowContext(f.ctx,
						`SELECT finality, confirmations FROM usdt_events WHERE id=$1`, id).Scan(&state, &count))
					require.Equal(t, string(expected), state)
					require.Equal(t, confirmations, count)
					t.Logf("PG event=%d finality=%s confirmations=%d", id, state, count)
				}
				check(usdt.FinalityFinal, 10)
				var result *NativeUsdtReorgResult
				if path == "tx_gap" {
					result, err = f.svcScan.nativeUsdtTxReorged(f.ctx, obs.ChainIdentity, obs.NetworkKey, obs.TxHash)
				} else {
					result, err = f.svcScan.nativeUsdtEventReorged(f.ctx, obs)
				}
				require.NoError(t, err)
				require.Equal(t, id, result.EventID)
				require.Equal(t, "no_active_claim", result.Reason)
				require.False(t, result.ClaimPaused)
				require.False(t, result.ReviewNeeded)
				check(usdt.FinalityReorged, 0)
			})
		}

		var claims, reviews int
		require.NoError(t, f.db.QueryRowContext(f.ctx,
			`SELECT count(*) FROM usdt_claims`).Scan(&claims))
		require.Zero(t, claims, "a reorged event before confirmation must never be claimed")
		require.NoError(t, f.db.QueryRowContext(f.ctx,
			`SELECT count(*) FROM payment_audit_logs WHERE action=$1`, PaymentManualReviewAction).Scan(&reviews))
		require.Zero(t, reviews)

		var orderStatus string
		var balance, totalRecharged float64
		require.NoError(t, f.db.QueryRowContext(f.ctx,
			`SELECT status FROM payment_orders WHERE id=$1`, f.order.OrderID).Scan(&orderStatus))
		require.Equal(t, OrderStatusPending, orderStatus)
		require.NoError(t, f.db.QueryRowContext(f.ctx,
			`SELECT balance, total_recharged FROM users WHERE id=$1`, f.userID).Scan(&balance, &totalRecharged))
		require.InDelta(t, 100.0, balance, 1e-6, "nothing may be credited before finality")
		require.InDelta(t, 0.0, totalRecharged, 1e-6)
		t.Logf("PG claims=%d reviews=%d order=%s balance=%g total_recharged=%g", claims, reviews, orderStatus, balance, totalRecharged)

		// A scan against a node whose block is no longer canonical also credits
		// nothing and holds the cursor for a bounded retry.
		f2 := gc320T04Setup(t)
		f2.node.setReorged(true)
		res, err := f2.svcScan.ScanNativeUsdtOnce(f2.ctx, "binance", "reorg-pre")
		require.NoError(t, err)
		t.Logf("scan while node non-canonical: %+v", *res)
		require.Zero(t, res.Credits, "a non-canonical receipt must never credit")
		require.True(t, res.Incomplete)
		var claims2 int
		require.NoError(t, f2.db.QueryRowContext(f2.ctx,
			`SELECT count(*) FROM usdt_claims`).Scan(&claims2))
		require.Zero(t, claims2)
		require.NoError(t, f2.db.QueryRowContext(f2.ctx,
			`SELECT status FROM payment_orders WHERE id=$1`, f2.order.OrderID).Scan(&orderStatus))
		require.Equal(t, OrderStatusPending, orderStatus)
		require.NoError(t, f2.db.QueryRowContext(f2.ctx,
			`SELECT balance FROM users WHERE id=$1`, f2.userID).Scan(&balance))
		require.InDelta(t, 100.0, balance, 1e-6)
	})

	t.Run("same_tx_event_index_zero_is_an_independent_event", func(t *testing.T) {
		f := gc320T04Setup(t)
		res, err := f.svcScan.ScanNativeUsdtOnce(f.ctx, "binance", "reorg-3a")
		require.NoError(t, err)
		require.Equal(t, 1, res.Credits)
		f.assertCreditedOnce(t)

		// The fixture receipt's Transfer log carries logIndex 0x1, so the
		// claimed event is event_index 1. Store a second, unrelated transfer
		// event of the SAME transaction at event_index 0.
		var claimedIndex int
		require.NoError(t, f.db.QueryRowContext(f.ctx,
			`SELECT event_index FROM usdt_claims WHERE lower(tx_hash)=$1 AND status='active'`, f.txHash).Scan(&claimedIndex))
		require.Equal(t, 1, claimedIndex, "fixture receipt logIndex is 0x1")

		other := usdt.Observation{
			ChainIdentity: "evm:56",
			NetworkKey:    "binance",
			TxHash:        f.txHash,
			EventIndex:    0,
			BlockNumber:   100,
			BlockHash:     "0x" + strings.Repeat("a", 64),
			FromAddress:   "0x3333333333333333333333333333333333333333",
			ToAddress:     gc320BinanceAddress,
			AssetContract: "0x55d398326f99059ff775485246999027b3197955",
			AssetDecimals: 18,
			AmountRaw:     gc320MustBig(t, "5"),
			Finality:      usdt.FinalityFinal,
			Source:        usdt.SourceScan,
		}
		otherID, err := nativeUsdtUpsertEvent(f.ctx, f.svcScan.entClient, other)
		require.NoError(t, err)

		// Demote ONLY event_index 0 with a precise observation (EventIndex==0
		// is a real index, not "unknown").
		demote0 := f.reorgedObservation(t)
		demote0.EventIndex = 0
		reorg0, err := f.svcScan.nativeUsdtEventReorged(f.ctx, demote0)
		require.NoError(t, err)
		t.Logf("demote index 0: %+v", *reorg0)
		require.Equal(t, otherID, reorg0.EventID, "event_index 0 must be addressed precisely")
		require.False(t, reorg0.ClaimPaused, "the claimed event at index 1 must not be paused by an index-0 demotion")

		var enqueuedFinality, claimedStatus string
		require.NoError(t, f.db.QueryRowContext(f.ctx,
			`SELECT finality FROM usdt_events WHERE chain_identity='evm:56' AND tx_hash=$1 AND event_index=1`, f.txHash).Scan(&enqueuedFinality))
		require.Equal(t, string(usdt.FinalityFinal), enqueuedFinality, "the claimed event must stay final")
		require.NoError(t, f.db.QueryRowContext(f.ctx,
			`SELECT status FROM usdt_claims WHERE event_id=(SELECT id FROM usdt_events WHERE chain_identity='evm:56' AND tx_hash=$1 AND event_index=1)`, f.txHash).Scan(&claimedStatus))
		require.Equal(t, "active", claimedStatus)
		var balance float64
		require.NoError(t, f.db.QueryRowContext(f.ctx, `SELECT balance FROM users WHERE id=$1`, f.userID).Scan(&balance))
		require.InDelta(t, 170.0, balance, 1e-6)

		// Now demote the claimed event (index 1) explicitly: it pauses, the
		// index-0 event keeps its own (already reorged) row, balance unchanged.
		reorg1, err := f.svcScan.nativeUsdtEventReorged(f.ctx, f.reorgedObservation(t))
		require.NoError(t, err)
		t.Logf("demote index 1: %+v", *reorg1)
		require.True(t, reorg1.ClaimPaused)
		require.NotEqual(t, otherID, reorg1.EventID)
		require.NoError(t, f.db.QueryRowContext(f.ctx,
			`SELECT status FROM usdt_claims WHERE event_id=$1`, reorg1.EventID).Scan(&claimedStatus))
		require.Equal(t, "reorg_paused", claimedStatus)
		require.NoError(t, f.db.QueryRowContext(f.ctx, `SELECT balance FROM users WHERE id=$1`, f.userID).Scan(&balance))
		require.InDelta(t, 170.0, balance, 1e-6)
	})
}

// reorgedObservation rebuilds the observation of the fixture receipt as a
// non-canonical one, the way the adapters report a block whose hash moved.
// The fixture receipt's single Transfer log is logIndex 0x1, so EventIndex is 1.
func (f *gc320T04Fixture) reorgedObservation(t *testing.T) usdt.Observation {
	t.Helper()
	f.node.mu.Lock()
	defer f.node.mu.Unlock()
	rawNum, _ := f.node.receipt["blockNumber"].(string)
	var blockNum uint64
	_, _ = fmt.Sscanf(rawNum, "0x%x", &blockNum)
	return usdt.Observation{
		ChainIdentity: "evm:56",
		NetworkKey:    "binance",
		TxHash:        f.txHash,
		EventIndex:    1,
		BlockNumber:   blockNum,
		BlockHash:     "0x" + strings.Repeat("b", 64),
		ToAddress:     gc320BinanceAddress,
		FromAddress:   "0x3333333333333333333333333333333333333333",
		AssetContract: "0x55d398326f99059ff775485246999027b3197955",
		AssetDecimals: 18,
		AmountRaw:     gc320MustBig(t, f.order.PayableRawUnits),
		Finality:      usdt.FinalityReorged,
		Confirmations: 0,
		Source:        usdt.SourceScan,
	}
}

var _ = payment.TypeNativeUsdt
