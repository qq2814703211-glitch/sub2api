//go:build integration

package service

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/payment"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/stretchr/testify/require"
)

// TestGC320B02ScanRunnerAutoDiscover proves the background runner added for
// reviewer B2: with no admin scan call and no submitted hash, a running
// NativeUsdtScanRunner discovers a new paid order from the chain, credits it
// once, stops cleanly, and after a restart (fresh service + fresh runner over
// the same cursor table) resumes from the persisted cursor without
// re-crediting. Disabling the channel stops new credits while old orders stay
// readable.
func TestGC320B02ScanRunnerAutoDiscover(t *testing.T) {
	now := time.Now().UTC()
	client, db, ctx := gc320Postgres(t)
	gc320ApplyExtraMigrations(t, db, ctx)
	userID := gc320SeedUser(t, db, ctx)
	settings := gc320NativeSettings("binance", gc320BinanceAddress)

	tx1 := "0x" + strings.Repeat("a1", 32)
	node := newGC320Node(t, tx1, "0x55d398326f99059ff775485246999027b3197955",
		"0x"+"4444444444444444444444444444444444444444", gc320BinanceAddress, big.NewInt(1), uint64(100), now)
	srv := node.server(t)
	settings[SettingNativeUsdtRPC] = srv.URL

	svc, cfg, _ := gc320CreditService(t, client, db, settings)
	cfg.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
		return gc320QuoteFixture(now, "7"), nil
	}
	res1, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: "b02-1", Now: now,
	})
	require.NoError(t, err)
	require.Equal(t, "10", res1.PayableUSDT)
	setNodePayment(t, node, gc320MustBig(t, res1.PayableRawUnits))

	// The synthetic event must occur after the DB assigned the order time,
	// even when setup crosses an EVM timestamp second boundary.
	node.mu.Lock()
	node.blockTime = uint64(time.Now().Unix() + 1)
	node.mu.Unlock()

	// --- run 1: the runner alone (no ScanOnce call, no admin endpoint) --------
	runner := NewNativeUsdtScanRunner(svc, 40*time.Millisecond)
	runner.Start()
	t.Cleanup(runner.Stop)
	require.Eventually(t, func() bool {
		var bal float64
		_ = db.QueryRowContext(ctx, `SELECT balance FROM users WHERE id=$1`, userID).Scan(&bal)
		return bal >= 170.0-1e-6
	}, 10*time.Second, 50*time.Millisecond, "runner must auto-discover and credit the paid order")
	runner.Stop()

	var claims1 int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usdt_claims WHERE tx_hash=$1`, tx1).Scan(&claims1))
	require.Equal(t, 1, claims1)
	var cursor int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT last_block_number FROM usdt_cursors WHERE network_key='binance'`).Scan(&cursor))
	require.GreaterOrEqual(t, cursor, int64(100), "runner must advance the persisted cursor")
	var bal, rech float64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT balance, total_recharged FROM users WHERE id=$1`, userID).Scan(&bal, &rech))
	require.InDelta(t, 170.0, bal, 1e-6)
	require.InDelta(t, 70.0, rech, 1e-6)

	// --- restart: fresh client/service/runner over the same database ---------
	clientB, dbB := gc320SecondClient(t)
	settingsB := gc320NativeSettings("binance", gc320BinanceAddress)
	settingsB[SettingNativeUsdtRPC] = srv.URL
	svcB, cfgB, _ := gc320CreditService(t, clientB, dbB, settingsB)
	cfgB.nativeUsdtQuoteFunc = cfg.nativeUsdtQuoteFunc
	runner2 := NewNativeUsdtScanRunner(svcB, 40*time.Millisecond)
	runner2.Start()
	time.Sleep(400 * time.Millisecond)
	runner2.Stop()

	require.NoError(t, db.QueryRowContext(ctx, `SELECT balance FROM users WHERE id=$1`, userID).Scan(&bal))
	require.InDelta(t, 170.0, bal, 1e-6, "restart from the persisted cursor must not re-credit")
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usdt_claims WHERE tx_hash=$1`, tx1).Scan(&claims1))
	require.Equal(t, 1, claims1)

	// --- disabled channel: no new credits, old order still readable ----------
	require.NoError(t, cfgB.settingRepo.Set(ctx, SettingNativeUsdtEnabled, "false"))
	open, err := svcB.nativeUsdtOpenScanNetworks(ctx)
	require.NoError(t, err)
	require.NotContains(t, open, "binance", "a completed order in cooldown does not need polling")
	runner3 := NewNativeUsdtScanRunner(svcB, 40*time.Millisecond)
	runner3.Start()
	time.Sleep(300 * time.Millisecond)
	runner3.Stop()
	require.NoError(t, db.QueryRowContext(ctx, `SELECT balance FROM users WHERE id=$1`, userID).Scan(&bal))
	require.InDelta(t, 170.0, bal, 1e-6, "disabled channel must not credit")
	ev, err := svcB.NativeUsdtOrderEvidence(ctx, res1.OrderID)
	require.NoError(t, err)
	require.Equal(t, OrderStatusCompleted, ev.OrderStatus)
	require.Len(t, ev.Claims, 1)
	_ = svc
}

func TestGC320B02ScanRunnerFrozenRPC(t *testing.T) {
	client, db, ctx := gc320Postgres(t)
	gc320ApplyExtraMigrations(t, db, ctx)
	userID := gc320SeedUser(t, db, ctx)
	now := time.Now().UTC().Truncate(time.Second)
	node := newGC320Node(t, "0x"+strings.Repeat("a2", 32), "0x55d398326f99059ff775485246999027b3197955",
		"0x4444444444444444444444444444444444444444", gc320BinanceAddress, big.NewInt(1), 100, now.Add(time.Second))
	settings := gc320NativeSettings("binance", gc320BinanceAddress)
	settings[SettingNativeUsdtRPC] = node.server(t).URL
	svc, cfg, _ := gc320CreditService(t, client, db, settings)
	cfg.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
		return gc320QuoteFixture(now, "7"), nil
	}
	order, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: "b02-frozen-rpc", Now: now,
	})
	require.NoError(t, err)
	setNodePayment(t, node, gc320MustBig(t, order.PayableRawUnits))
	updated, err := cfg.UpdateNativeUsdtSettings(ctx, NativeUsdtSettingsPatch{
		Networks: map[string]NativeUsdtNetworkUpdate{
			"binance": {ClearRPCURL: true},
		},
	}, "test-admin")
	require.NoError(t, err)
	require.True(t, updated.Enabled)
	require.Empty(t, updated.nativeUsdtRPCURL("binance", updated.NetworksVersion))
	require.Empty(t, cfg.NativeUsdtAvailableNetworks(updated))
	require.Nil(t, cfg.NativeUsdtMethodLimits(updated))
	_, err = cfg.GetNativeUsdtCheckoutQuote(ctx, nil)
	require.Equal(t, "NATIVE_USDT_QUOTE_UNAVAILABLE", infraerrors.Reason(err))
	_, err = svc.CreateOrder(ctx, CreateOrderRequest{
		UserID: userID, Amount: 70, PaymentType: payment.TypeNativeUsdt,
		RequestedNetwork: "binance", IdempotencyKey: "b02-rpc-cleared",
	})
	require.Equal(t, "NATIVE_USDT_NETWORK_UNAVAILABLE", infraerrors.Reason(err))
	require.Equal(t, NativeUsdtStatusNoRPC, infraerrors.FromError(err).Metadata["status"])
	view, _, _, err := svc.NativeUsdtOrderViewForOrder(ctx, order.OrderID)
	require.NoError(t, err)
	require.Equal(t, order.PayableUSDT, view.PayableUSDT)

	runner := NewNativeUsdtScanRunner(svc, 40*time.Millisecond)
	runner.Start()
	defer runner.Stop()
	require.Eventually(t, func() bool {
		view, err := svc.NativeUsdtOrderEvidence(ctx, order.OrderID)
		return err == nil && view.OrderStatus == OrderStatusCompleted && len(view.Claims) == 1
	}, 10*time.Second, 50*time.Millisecond)
	runner.Stop()
	var balance, total float64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT balance, total_recharged FROM users WHERE id=$1", userID).Scan(&balance, &total))
	require.Equal(t, 170.0, balance)
	require.Equal(t, 70.0, total)
}

func setNodePayment(t *testing.T, node *gc320EVMNode, raw *big.Int) {
	t.Helper()
	node.mu.Lock()
	defer node.mu.Unlock()
	node.logs[0]["data"] = "0x" + fmt.Sprintf("%064x", raw)
	node.logs[0]["topics"] = []string{gc320TransferTopic, gc320PadTopic("0x4444444444444444444444444444444444444444"), gc320PadTopic(gc320BinanceAddress)}
	node.receipt["logs"] = node.logs
}
