//go:build integration

package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/payment"
	"github.com/Wei-Shaw/sub2api/internal/usdt"
	"github.com/stretchr/testify/require"
)

// TestGC320T05Race proves the bidirectional interlock under concurrency, not
// just for pre-seeded rows: the SAME on-chain transfer is raced into the
// native_usdt path (VerifyNativeUsdtTx) and the EPUSDT-era path (toPaidEpusdt,
// two different orders, two independent service instances = two processes).
// The shared tx-hash advisory lock added in payment_evidence_lock.go is the
// single serialisation point, so exactly one channel may own the transfer,
// only one order may complete, and the wallet gains exactly one credit.
//
// It also covers late delivery and replay (sequential, after the winner
// committed) and keeps the positive control that two DIFFERENT events of the
// same transaction are independent and may each fund their own order.
func TestGC320T05Race(t *testing.T) {
	t.Run("concurrent_native_and_epusdt_same_transfer_credits_once", func(t *testing.T) {
		client, db, ctx := gc320Postgres(t)
		gc320ApplyExtraMigrations(t, db, ctx)
		now := time.Now().UTC()
		settings := gc320NativeSettings("binance", gc320BinanceAddress)
		settings[SettingNativeUsdtQuoteTTLSeconds] = "600"
		settings[SettingNativeUsdtRPC] = "http://127.0.0.1:1" // unreachable: the node is per-iteration below
		_ = client

		// A single mutable EVM node whose receipt answers for every hash the
		// test registers; each iteration sets the amount + hash it needs.
		node := &gc320RaceNode{
			head: 110, final: 100, block: 100,
			hash:    "0x" + strings.Repeat("a", 64),
			btime:   uint64(now.Unix()) + 600,
			amounts: map[string]string{},
			btimes:  map[string]uint64{},
		}
		srv := node.server(t)
		settings[SettingNativeUsdtRPC] = srv.URL

		svcNative, cfgNative, _ := gc320CreditService(t, client, db, settings)
		cfgNative.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
			return gc320QuoteFixture(now, "7"), nil
		}
		clientB, dbB := gc320SecondClient(t)
		svcLegacy, cfgLegacy, _ := gc320CreditService(t, clientB, dbB, settings)
		cfgLegacy.nativeUsdtQuoteFunc = cfgNative.nativeUsdtQuoteFunc

		const iters = 40
		doubleClaims, nativeWins, legacyWins, neither := 0, 0, 0, 0
		for i := 0; i < iters; i++ {
			hash := fmt.Sprintf("0x%064x", 0xd10000+i)
			userID := gc320SeedUser(t, db, ctx)
			order, err := svcNative.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
				UserID: userID, Amount: 70, NetworkKey: "binance",
				IdempotencyKey: fmt.Sprintf("t05-race-%d", i), Now: now,
			})
			require.NoError(t, err)
			// The transfer must land inside the order window: after the order
			// was created and before its deadline.
			node.set(hash, "0x"+fmt.Sprintf("%064x", gc320MustBig(t, order.PayableRawUnits)), uint64(time.Now().Add(2*time.Second).Unix()))

			epOrder := gc320SeedEpusdtOrderWithSnapshot(t, db, ctx, userID, i, now.Add(time.Hour))
			metadata := map[string]string{
				"pid": "1000", "token": "USDT", "actual_amount": "70",
				"block_transaction_id": hash, "network_verification": "gateway_signed",
			}
			stagger := time.Duration(i) * 250 * time.Microsecond // 0 .. 9.75 ms

			var wg sync.WaitGroup
			var verifyRes *NativeUsdtVerifyResult
			var verifyErr, epErr error
			wg.Add(2)
			go func() {
				defer wg.Done()
				verifyRes, verifyErr = svcNative.VerifyNativeUsdtTx(ctx, userID, order.OrderID, hash)
			}()
			go func() {
				defer wg.Done()
				time.Sleep(stagger)
				o := &dbent.PaymentOrder{ID: epOrder}
				epErr = svcLegacy.toPaidEpusdt(ctx, o, fmt.Sprintf("t05-trade-%d", i), 70, payment.TypeEpusdt, metadata)
			}()
			wg.Wait()
			require.NoError(t, verifyErr)
			// The losing channel is expected to report the conflict: the EPUSDT
			// path returns "belongs to another order" when the native claim won.
			if epErr != nil {
				require.Contains(t, epErr.Error(), "belongs to another order",
					"iter %d: unexpected EPUSDT error: %v", i, epErr)
			}

			var nativeRows, legacyRows, completed, successAudits int
			var balance float64
			require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usdt_claims WHERE lower(tx_hash)=$1`, hash).Scan(&nativeRows))
			require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM epusdt_payment_claims WHERE lower(block_transaction_id)=$1`, hash).Scan(&legacyRows))
			require.NoError(t, db.QueryRowContext(ctx, `SELECT balance FROM users WHERE id=$1`, userID).Scan(&balance))
			require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM payment_orders WHERE user_id=$1 AND status='COMPLETED'`, userID).Scan(&completed))
			require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM payment_audit_logs WHERE order_id IN ($1,$2) AND action='RECHARGE_SUCCESS'`,
				fmt.Sprintf("%d", order.OrderID), fmt.Sprintf("%d", epOrder)).Scan(&successAudits))

			if nativeRows > 0 && legacyRows > 0 {
				doubleClaims++
				t.Logf("iter %d stagger=%s DOUBLE CREDIT: nativeClaims=%d epusdtClaims=%d balance=%.2f completedOrders=%d verifyReason=%s verifyCredited=%v",
					i, stagger, nativeRows, legacyRows, balance, completed, verifyRes.Reason, verifyRes.Credited)
				continue
			}
			if nativeRows > 0 || legacyRows > 0 {
				if nativeRows > 0 {
					nativeWins++
				} else {
					legacyWins++
				}
				require.Equal(t, 1, completed, "iter %d: exactly one order may complete", i)
				require.Equal(t, 1, successAudits, "iter %d: exactly one RECHARGE_SUCCESS audit", i)
				require.InDelta(t, 170.0, balance, 1e-6, "iter %d: wallet may grow by exactly one 70 credit", i)
				// Bidirectional: the native channel reports Credited=true iff it
				// actually owns the usdt_claims row for this transfer. The only
				// legitimate Credited=false outcomes here are when the EPUSDT
				// channel won first (legacy_claim_conflict) and the same-tx
				// order was never claimed natively; an order_already_paid replay
				// cannot occur because each iteration creates a fresh order.
				require.Equal(t, nativeRows > 0, verifyRes.Credited,
					"iter %d: verifyRes.Credited=%v must match native claim ownership (nativeRows=%d, reason=%s)",
					i, verifyRes.Credited, nativeRows, verifyRes.Reason)
			} else {
				neither++
				// Neither channel claimed: the only legitimate reason is a
				// same-second window rejection from the fixture clock; the
				// wallet must be untouched.
				require.InDelta(t, 100.0, balance, 1e-6, "iter %d: no claim must leave the wallet at 100", i)
				t.Logf("iter %d neither claimed: verifyReason=%s epErr=%v", i, verifyRes.Reason, epErr)
			}
		}
		t.Logf("RESULT real-path iters=%d doubleCreditIters=%d nativeWins=%d legacyWins=%d neither=%d",
			iters, doubleClaims, nativeWins, legacyWins, neither)
		require.Zero(t, doubleClaims, "one on-chain transfer must never be claimable by both channels")
		require.Equal(t, iters, nativeWins+legacyWins+neither)
		require.GreaterOrEqual(t, nativeWins+legacyWins, iters-2, "almost every round must produce exactly one owner")
	})

	t.Run("late_epusdt_callback_after_native_credit_is_refused", func(t *testing.T) {
		f := gc320T04Setup(t)
		res, err := f.svcUser.VerifyNativeUsdtTx(f.ctx, f.userID, f.order.OrderID, f.txHash)
		require.NoError(t, err)
		require.True(t, res.Credited)
		f.assertCreditedOnce(t)

		otherUser := gc320SeedUser(t, f.db, f.ctx)
		otherOrder := gc320SeedEpusdtOrderWithSnapshot(t, f.db, f.ctx, otherUser, 77, time.Now().Add(time.Hour))
		metadata := map[string]string{
			"pid": "1000", "token": "USDT", "actual_amount": "70",
			"block_transaction_id": f.txHash, "network_verification": "gateway_signed",
		}
		// The old EPUSDT gateway callback arrives LATE, for another order.
		err = f.svcUser.toPaidEpusdt(f.ctx, &dbent.PaymentOrder{ID: otherOrder}, "late-trade-1", 70, payment.TypeEpusdt, metadata)
		require.Error(t, err)
		require.Contains(t, err.Error(), "belongs to another order")

		// Replay the late callback: still refused, nothing new.
		err = f.svcUser.toPaidEpusdt(f.ctx, &dbent.PaymentOrder{ID: otherOrder}, "late-trade-1", 70, payment.TypeEpusdt, metadata)
		require.Error(t, err)

		var legacyRows int
		require.NoError(t, f.db.QueryRowContext(f.ctx,
			`SELECT count(*) FROM epusdt_payment_claims WHERE lower(block_transaction_id)=$1 AND order_id=$2`, f.txHash, otherOrder).Scan(&legacyRows))
		require.Zero(t, legacyRows)
		var status string
		require.NoError(t, f.db.QueryRowContext(f.ctx, `SELECT status FROM payment_orders WHERE id=$1`, otherOrder).Scan(&status))
		require.Equal(t, OrderStatusPending, status)
		var balance float64
		require.NoError(t, f.db.QueryRowContext(f.ctx, `SELECT balance FROM users WHERE id=$1`, otherUser).Scan(&balance))
		require.InDelta(t, 100.0, balance, 1e-6, "the late EPUSDT callback must not credit the other user")
		f.assertCreditedOnce(t)
	})

	t.Run("late_native_verify_after_epusdt_credit_is_refused", func(t *testing.T) {
		f := gc320T04Setup(t)
		// Same user: the EPUSDT order pays first through its real path.
		epOrder := gc320SeedEpusdtOrderWithSnapshot(t, f.db, f.ctx, f.userID, 99, time.Now().Add(time.Hour))
		metadata := map[string]string{
			"pid": "1000", "token": "USDT", "actual_amount": "70",
			"block_transaction_id": f.txHash, "network_verification": "gateway_signed",
		}
		require.NoError(t, f.svcScan.toPaidEpusdt(f.ctx, &dbent.PaymentOrder{ID: epOrder}, "ep-first-trade", 70, payment.TypeEpusdt, metadata))

		// The native order's owner then submits the same hash: refused by the
		// legacy interlock, no native claim, no second credit.
		verify, err := f.svcUser.VerifyNativeUsdtTx(f.ctx, f.userID, f.order.OrderID, f.txHash)
		require.NoError(t, err)
		t.Logf("verify after epusdt credit: %+v", *verify)
		require.False(t, verify.Credited)
		require.Equal(t, "legacy_claim_conflict", verify.Reason)

		// Replay it twice: still refused.
		for i := 0; i < 2; i++ {
			again, rerr := f.svcUser.VerifyNativeUsdtTx(f.ctx, f.userID, f.order.OrderID, f.txHash)
			require.NoError(t, rerr)
			require.False(t, again.Credited)
		}

		var nativeClaims int
		require.NoError(t, f.db.QueryRowContext(f.ctx, `SELECT count(*) FROM usdt_claims WHERE lower(tx_hash)=$1`, f.txHash).Scan(&nativeClaims))
		require.Zero(t, nativeClaims)
		var status string
		require.NoError(t, f.db.QueryRowContext(f.ctx, `SELECT status FROM payment_orders WHERE id=$1`, f.order.OrderID).Scan(&status))
		require.Equal(t, OrderStatusPending, status)
		var balance float64
		require.NoError(t, f.db.QueryRowContext(f.ctx, `SELECT balance FROM users WHERE id=$1`, f.userID).Scan(&balance))
		require.InDelta(t, 170.0, balance, 1e-6, "only the EPUSDT credit may land")
	})

	t.Run("same_tx_two_events_are_independent_positive_control", func(t *testing.T) {
		client, db, ctx := gc320Postgres(t)
		gc320ApplyExtraMigrations(t, db, ctx)
		now := time.Now().UTC()
		settings := gc320NativeSettings("binance", gc320BinanceAddress)
		settings[SettingNativeUsdtQuoteTTLSeconds] = "600"
		svc, cfgSvc, _ := gc320CreditService(t, client, db, settings)
		cfgSvc.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
			return gc320QuoteFixture(now, "7"), nil
		}
		userID := gc320SeedUser(t, db, ctx)
		first, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
			UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: "t05-ev-1", Now: now,
		})
		require.NoError(t, err)
		second, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
			UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: "t05-ev-2", Now: now,
		})
		require.NoError(t, err)
		require.NotEqual(t, first.PayableRawUnits, second.PayableRawUnits, "two orders must use distinct amount slots")

		txHash := "0x" + strings.Repeat("d", 64)
		mkObs := func(idx int, raw string) usdt.Observation {
			return usdt.Observation{
				ChainIdentity: "evm:56", NetworkKey: "binance", TxHash: txHash, EventIndex: idx,
				BlockNumber: 100, BlockHash: "0x" + strings.Repeat("a", 64),
				BlockTime:   time.Now().Add(-5 * time.Second),
				FromAddress: "0x3333333333333333333333333333333333333333", ToAddress: gc320BinanceAddress,
				AssetContract: "0x55d398326f99059ff775485246999027b3197955", AssetDecimals: 18,
				AmountRaw: gc320MustBig(t, raw), Finality: usdt.FinalityFinal, Confirmations: 10, Source: usdt.SourceScan,
			}
		}
		observations := []usdt.Observation{mkObs(0, first.PayableRawUnits), mkObs(1, second.PayableRawUnits)}
		eventIDs, err := svc.storeNativeUsdtObservations(ctx, observations)
		require.NoError(t, err)
		for idx, ord := range []*NativeUsdtOrderResult{first, second} {
			intent, err := getNativeUsdtIntent(ctx, client, ord.OrderID)
			require.NoError(t, err)
			intent.CreatedAt = time.Now().Add(-time.Minute)
			intent.PaymentDeadline = time.Now().Add(time.Hour)
			decision, err := svc.claimAndCreditNativeUsdtTransaction(ctx, intent, observations, eventIDs, false)
			require.NoError(t, err)
			require.True(t, decision.Credited, "order %d event %d must credit", ord.OrderID, idx)
			require.Equal(t, idx, decision.Observation.EventIndex)
		}
		var claims int
		require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usdt_claims WHERE lower(tx_hash)=$1`, txHash).Scan(&claims))
		require.Equal(t, 2, claims, "two events of one tx keep independent claims")
		var balance float64
		require.NoError(t, db.QueryRowContext(ctx, `SELECT balance FROM users WHERE id=$1`, userID).Scan(&balance))
		require.InDelta(t, 240.0, balance, 1e-6, "both independent events credit 70 each on top of 100")

		// Replaying event 0 against the second order changes nothing.
		intent2, ierr := getNativeUsdtIntent(ctx, client, second.OrderID)
		require.NoError(t, ierr)
		obs0 := mkObs(0, first.PayableRawUnits)
		ev0, uerr := nativeUsdtUpsertEvent(ctx, client, obs0)
		require.NoError(t, uerr)
		replay, derr := svc.claimAndCreditNativeUsdtTransaction(ctx, intent2, []usdt.Observation{obs0}, map[usdt.EventKey]int64{obs0.Key(): ev0}, false)
		require.NoError(t, derr)
		require.False(t, replay.Credited)
		require.NoError(t, db.QueryRowContext(ctx, `SELECT balance FROM users WHERE id=$1`, userID).Scan(&balance))
		require.InDelta(t, 240.0, balance, 1e-6)
	})
}

// gc320SeedEpusdtOrderWithSnapshot inserts a PENDING EPUSDT order carrying a
// provider snapshot the real toPaidEpusdt validation accepts.
func gc320SeedEpusdtOrderWithSnapshot(t *testing.T, db *sql.DB, ctx context.Context, userID int64, i int, expires time.Time) int64 {
	t.Helper()
	snapshot := map[string]any{
		"schema_version": 2,
		"provider_key":   payment.TypeEpusdt,
		"merchant_id":    "1000",
		"asset":          "USDT",
		"currency":       "USD",
	}
	raw, err := json.Marshal(snapshot)
	require.NoError(t, err)
	var id int64
	require.NoError(t, db.QueryRowContext(ctx,
		`INSERT INTO payment_orders (user_id, user_email, user_name, amount, pay_amount, recharge_code,
			out_trade_no, payment_type, payment_trade_no, status, order_type, provider_snapshot, client_ip, src_host, expires_at, created_at, updated_at)
		 VALUES ($1,'gc320@example.test','gc320',70,70,$2,$3,'epusdt','',$4,'balance',$5::jsonb,'127.0.0.1','localhost',$6,NOW(),NOW())
		 RETURNING id`,
		userID, fmt.Sprintf("EPUSDTCODE-T05-%d", i), fmt.Sprintf("epusdt_out_t05_%d", i),
		"PENDING", string(raw), expires).Scan(&id))
	return id
}

var _ = gc320RaceNode{}
