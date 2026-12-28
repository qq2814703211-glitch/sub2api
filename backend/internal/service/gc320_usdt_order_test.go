//go:build integration

package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/payment"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

const (
	gc320BinanceAddress = "0x1111111111111111111111111111111111111111"
	gc320PolygonAddress = "0x2222222222222222222222222222222222222222"
	gc320SolanaAddress  = "Asq1XwemWJkh7coEbHCWYLH8tn8JRMbnSXe7PxB4CfdV"
)

// gc320QuoteFixture builds a live quote. The base clock is the real current
// time (or the caller's simulated clock if it is later), never a hard-coded
// instant: the order path validates ExpiresAt against the real clock, so a
// fixed timestamp turns the fixture into a time bomb once that instant passes.
func gc320QuoteFixture(now time.Time, cnyPerUSDT string) *NativeUsdtQuote {
	base := time.Now().UTC()
	if now.After(base) {
		base = now
	}
	return &NativeUsdtQuote{
		Currency:      "CNY",
		Asset:         "USDT",
		CNYPerUSDTRaw: cnyPerUSDT,
		Source:        "binance-p2p",
		TradeType:     "BUY",
		FetchedAt:     base.Add(-10 * time.Second),
		ExpiresAt:     base.Add(10 * time.Minute),
	}
}

func gc320NewService(t *testing.T, networkKey, address string, quote *NativeUsdtQuote) (*PaymentService, *PaymentConfigService, *dbent.Client, *sql.DB, context.Context, int64, time.Time, *time.Time) {
	t.Helper()
	client, db, ctx := gc320Postgres(t)
	userID := gc320SeedUser(t, db, ctx)
	settings := gc320NativeSettings(networkKey, address)
	repo := &gc320SettingRepo{values: settings}
	now := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	clock := &now
	cfgSvc := &PaymentConfigService{entClient: client, settingRepo: repo}
	cfgSvc.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
		q := gc320QuoteFixture(*clock, "7")
		if quote != nil {
			q = quote
		}
		return q, nil
	}
	svc := &PaymentService{entClient: client, configService: cfgSvc, userRepo: &gc320UserRepo{db: db}}
	return svc, cfgSvc, client, db, ctx, userID, now, clock
}

// R02: two orders on the same chain, same address, same 70 CNY, identical base
// quote -> 10 and 10.01; credit stays 70.00 for both; 18-decimal raw
// units exceed int64. Re-running the same idempotency key returns the same
// order without consuming another slot.
// R02 replay contract: a replayed idempotency key must return the persisted
// instruction, never a fresh one — and it must refuse a request that differs
// from the one the key was bound to. A terminal order must never come back
// looking like a payable instruction.
func gc320R02ReplayContract(t *testing.T) {
	client, db, ctx := gc320Postgres(t)
	userID := gc320SeedUser(t, db, ctx)
	settings := gc320NativeSettings("binance", gc320BinanceAddress)
	settings[SettingNativeUsdtNetworks] = fmt.Sprintf(
		`{"schema_version":1,"version":7,"networks":[{"key":"binance","enabled":true,"receive_address":%q},{"key":"polygon","enabled":true,"receive_address":%q}]}`,
		gc320BinanceAddress, gc320PolygonAddress)
	repo := &gc320SettingRepo{values: settings}
	now := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	cfgSvc := &PaymentConfigService{entClient: client, settingRepo: repo}
	cfgSvc.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
		return gc320QuoteFixture(now, "7"), nil
	}
	svc := &PaymentService{entClient: client, configService: cfgSvc, userRepo: &gc320UserRepo{db: db}}

	create := func(amount float64, network, key string) (*CreateOrderResponse, error) {
		return svc.CreateOrder(ctx, CreateOrderRequest{
			UserID: userID, Amount: amount, PaymentType: payment.TypeNativeUsdt,
			RequestedNetwork: network, OrderType: payment.OrderTypeBalance, IdempotencyKey: key,
		})
	}

	first, err := create(70, "binance", "rp-1")
	require.NoError(t, err)
	require.Equal(t, OrderStatusPending, first.Status)
	require.Equal(t, "10", first.NativeUsdt.PayableUSDT)

	// 1) identical replay: the same order and the same instruction, flagged.
	again, err := create(70, "binance", "rp-1")
	require.NoError(t, err)
	require.Equal(t, first.OrderID, again.OrderID)
	require.Equal(t, "10", again.NativeUsdt.PayableUSDT)
	require.True(t, again.NativeUsdt.IdempotencyReplayed)

	// 2) a network ALIAS of the same chain is the same request, not a new one.
	alias, err := create(70, "bsc", "rp-1")
	require.NoError(t, err, "bsc is an alias of binance and must replay, not conflict")
	require.Equal(t, first.OrderID, alias.OrderID)
	require.Equal(t, "evm:56", alias.NativeUsdt.ChainIdentity)

	// 3) a different amount under the same key is a different request.
	_, err = create(140, "binance", "rp-1")
	require.Error(t, err, "a key bound to 70 CNY must not silently return the 70 CNY order for a 140 CNY request")
	require.Equal(t, "IDEMPOTENCY_CONFLICT", infraerrors.Reason(err))

	// 4) a different network under the same key is a different request.
	_, err = create(70, "polygon", "rp-1")
	require.Error(t, err, "a key bound to binance must not hand out the binance order for a polygon request")
	require.Equal(t, "IDEMPOTENCY_CONFLICT", infraerrors.Reason(err))

	// 5) a cancelled order replayed returns the persisted terminal status, not
	//    "pending payment" with a payable instruction.
	orderRow, err := svc.entClient.PaymentOrder.Get(ctx, first.OrderID)
	require.NoError(t, err)
	_, err = svc.cancelNativeUsdtOrder(ctx, orderRow, OrderStatusCancelled, "tester", "replay contract")
	require.NoError(t, err)

	terminal, err := create(70, "binance", "rp-1")
	require.NoError(t, err)
	require.Equal(t, first.OrderID, terminal.OrderID)
	require.Equal(t, OrderStatusCancelled, terminal.Status,
		"a cancelled order must not be replayed as pending payment")

	var statuses []string
	rows, err := db.QueryContext(ctx, `SELECT status FROM usdt_intents WHERE order_id=$1`, first.OrderID)
	require.NoError(t, err)
	for rows.Next() {
		var s string
		require.NoError(t, rows.Scan(&s))
		statuses = append(statuses, s)
	}
	require.NoError(t, rows.Close())
	require.Equal(t, []string{"needs_review"}, statuses)

	// Only the one order ever existed: a refused replay created no row.
	var orderCount int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM payment_orders`).Scan(&orderCount))
	require.Equal(t, 1, orderCount)
	gc320EvidenceDump(t, db, ctx)
}

func gc320R02Amounts(t *testing.T) {
	binance := "binance"
	client, db, ctx := gc320Postgres(t)
	userID := gc320SeedUser(t, db, ctx)
	settings := gc320NativeSettings(binance, gc320BinanceAddress)
	repo := &gc320SettingRepo{values: settings}
	now := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	cfgSvc := &PaymentConfigService{entClient: client, settingRepo: repo}
	cfgSvc.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
		return gc320QuoteFixture(now, "7"), nil
	}
	svc := &PaymentService{entClient: client, configService: cfgSvc, userRepo: &gc320UserRepo{db: db}}

	first, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 70, NetworkKey: binance, IdempotencyKey: "k-1", Now: now,
	})
	require.NoError(t, err)
	require.Equal(t, "10", first.PayableUSDT)
	require.Equal(t, "70.00", first.BaseAmount)
	require.Equal(t, "70.00", first.CreditAmount)

	second, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 70, NetworkKey: binance, IdempotencyKey: "k-2", Now: now,
	})
	require.NoError(t, err)
	require.Equal(t, "10.01", second.PayableUSDT)
	require.Equal(t, "70.00", second.CreditAmount)

	// replay the first key: same order, no extra row, no extra slot
	replay, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 70, NetworkKey: binance, IdempotencyKey: "k-1", Now: now,
	})
	require.NoError(t, err)
	require.True(t, replay.IdempotencyReplayed)
	require.Equal(t, first.OrderID, replay.OrderID)
	require.Equal(t, "10", replay.PayableUSDT)

	var orderCount, slotCount, intentCount int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM payment_orders WHERE payment_type='native_usdt'`).Scan(&orderCount))
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usdt_amount_slots`).Scan(&slotCount))
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usdt_intents`).Scan(&intentCount))
	require.Equal(t, 2, orderCount)
	require.Equal(t, 2, slotCount)
	require.Equal(t, 2, intentCount)

	// read the frozen raw units back from PostgreSQL and confirm they are exact.
	var raw, payable string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT payable_raw_units::text, payable_amount::text FROM usdt_intents WHERE order_id=$1`, first.OrderID).Scan(&raw, &payable))
	// binance is BSC USDT with 18 decimals: 10 USDT = 10000000000000000000
	require.True(t, decimal.RequireFromString(raw).Equal(decimal.RequireFromString("10000000000000000000")), "raw=%s", raw)
	require.True(t, decimal.RequireFromString(payable).Equal(decimal.RequireFromString("10")), "payable=%s", payable)
	var snap map[string]any
	var snapRaw []byte
	require.NoError(t, db.QueryRowContext(ctx, `SELECT provider_snapshot FROM payment_orders WHERE id=$1`, first.OrderID).Scan(&snapRaw))
	require.NoError(t, json.Unmarshal(snapRaw, &snap))
	require.Equal(t, "native_usdt", snap["provider_key"])
	require.Equal(t, float64(3), snap["schema_version"])
	require.Equal(t, "10", snap["payable_amount"])
	require.Equal(t, "10000000000000000000", snap["payable_raw_units"])
	require.Equal(t, "70.00", snap["expected_credit"])
	require.Equal(t, "0", snap["tail_raw_units"])
	require.Equal(t, "0.01", snap["step_usdt"])
	require.Equal(t, "0.01", replay.ProviderSnapshot["step_usdt"])
	require.Equal(t, float64(18), snap["asset_decimals"])

	// Solana uses 6 decimals for the same payable amount.
	solanaClient, solDB, solCtx := gc320Postgres(t)
	solUser := gc320SeedUser(t, solDB, solCtx)
	solSettings := gc320NativeSettings("solana", gc320SolanaAddress)
	solRepo := &gc320SettingRepo{values: solSettings}
	solCfg := &PaymentConfigService{entClient: solanaClient, settingRepo: solRepo}
	solCfg.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
		return gc320QuoteFixture(now, "7"), nil
	}
	solSvc := &PaymentService{entClient: solanaClient, configService: solCfg, userRepo: &gc320UserRepo{db: solDB}}
	solOrder, err := solSvc.CreateNativeUsdtOrder(solCtx, NativeUsdtCreateOrderRequest{
		UserID: solUser, Amount: 70, NetworkKey: "solana", IdempotencyKey: "sol-1", Now: now,
	})
	require.NoError(t, err)
	require.Equal(t, "10", solOrder.PayableUSDT)
	// Solana USDT is 6 decimals: 10 USDT = 10000000 raw units.
	var solRaw string
	require.NoError(t, solDB.QueryRowContext(solCtx, `SELECT payable_raw_units::text FROM usdt_intents WHERE order_id=$1`, solOrder.OrderID).Scan(&solRaw))
	require.True(t, decimal.RequireFromString(solRaw).Equal(decimal.RequireFromString("10000000")), "solRaw=%s", solRaw)
	require.Equal(t, 6, solOrder.AssetDecimals)
}

// R03: slot uniqueness is global per chain identity + contract + address +
// final raw units. Exhaustion returns NATIVE_USDT_SLOTS_EXHAUSTED and never
// raises the tail budget.
func gc320R05SlotExhaustion(t *testing.T) {
	client, db, ctx := gc320Postgres(t)
	userID := gc320SeedUser(t, db, ctx)
	settings := gc320NativeSettings("binance", gc320BinanceAddress)
	settings[SettingNativeUsdtMaxTailSteps] = "2"
	repo := &gc320SettingRepo{values: settings}
	now := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	cfgSvc := &PaymentConfigService{entClient: client, settingRepo: repo}
	cfgSvc.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
		return gc320QuoteFixture(now, "7"), nil
	}
	svc := &PaymentService{entClient: client, configService: cfgSvc, userRepo: &gc320UserRepo{db: db}}

	seen := map[string]bool{}
	for i := 0; i < 2; i++ {
		res, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
			UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: fmt.Sprintf("ex-%d", i), Now: now,
		})
		require.NoError(t, err)
		require.False(t, seen[res.PayableUSDT], "duplicate payable %s", res.PayableUSDT)
		seen[res.PayableUSDT] = true
		require.Equal(t, []string{"10", "10.01"}[i], res.PayableUSDT)
	}
	// third order: only 2 tail steps configured, both taken -> explicit refusal
	_, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: "ex-2", Now: now,
	})
	require.Error(t, err)
	require.Equal(t, "NATIVE_USDT_SLOTS_EXHAUSTED", infraerrors.Reason(err))
	var orderCount int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM payment_orders WHERE payment_type='native_usdt'`).Scan(&orderCount))
	require.Equal(t, 2, orderCount, "failed slot reservation must roll back order and intent")
	var bindCount int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usdt_idempotency_binds WHERE idempotency_key='ex-2'`).Scan(&bindCount))
	require.Equal(t, 0, bindCount)
}

func gc320R05SameAddressOtherNetwork(t *testing.T) {
	// The same EVM address on binance and polygon must be able to hold the same
	// raw payable amount because the matching space is per chain identity.
	client, db, ctx := gc320Postgres(t)
	userID := gc320SeedUser(t, db, ctx)
	now := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	settings := gc320NativeSettings("binance", gc320BinanceAddress)
	settings[SettingNativeUsdtNetworks] = fmt.Sprintf(
		`{"schema_version":1,"version":7,"networks":[{"key":"binance","enabled":true,"receive_address":%q},{"key":"polygon","enabled":true,"receive_address":%q}]}`,
		gc320BinanceAddress, gc320BinanceAddress)
	repo := &gc320SettingRepo{values: settings}
	cfgSvc := &PaymentConfigService{entClient: client, settingRepo: repo}
	cfgSvc.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
		return gc320QuoteFixture(now, "7"), nil
	}
	svc := &PaymentService{entClient: client, configService: cfgSvc, userRepo: &gc320UserRepo{db: db}}
	bin, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: "n-bin", Now: now,
	})
	require.NoError(t, err)
	poly, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 70, NetworkKey: "polygon", IdempotencyKey: "n-poly", Now: now,
	})
	require.NoError(t, err)
	require.NotEmpty(t, bin.PayableUSDT)
	require.NotEmpty(t, poly.PayableUSDT)

	// DB level: the same (contract, canonical address, raw units) on another
	// chain identity must be insertable; on the same chain identity it must not.
	var slotIntent, slotOrder int64
	var raw string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT intent_id, order_id, payable_raw_units::text FROM usdt_amount_slots WHERE order_id=$1`, bin.OrderID).Scan(&slotIntent, &slotOrder, &raw))
	_, sameChainErr := db.ExecContext(ctx, `INSERT INTO usdt_amount_slots
		(intent_id, order_id, network_key, chain_identity, asset_contract, receive_address_canonical,
		 payable_raw_units, base_raw_units, slot_offset, slot_step, status, cooldown_until)
		VALUES ($1,$2,'binance','evm:56','0x55d398326f99059ff775485246999027b3197955',$3,$4::numeric,$4::numeric,99,'0.0001','active',NOW())`,
		slotIntent, slotOrder, gc320BinanceAddress, raw)
	require.Error(t, sameChainErr, "same chain identity must collide")

	_, otherChainErr := db.ExecContext(ctx, `INSERT INTO usdt_amount_slots
		(intent_id, order_id, network_key, chain_identity, asset_contract, receive_address_canonical,
		 payable_raw_units, base_raw_units, slot_offset, slot_step, status, cooldown_until)
		VALUES ($1,$2,'polygon','evm:137','0x55d398326f99059ff775485246999027b3197955',$3,$4::numeric,$4::numeric,99,'0.0001','active',NOW())`,
		slotIntent, slotOrder, gc320BinanceAddress, raw)
	require.NoError(t, otherChainErr, "same EVM address on another chain identity is a distinct slot")
	_, _ = db.ExecContext(ctx, `DELETE FROM usdt_amount_slots WHERE chain_identity='evm:137' AND slot_offset=99`)
}

// R04: the reserved slot is not released when the order is cancelled; it moves
// to cooldown so a late transfer still cannot match a newer order.
func gc320R07CancelCooldown(t *testing.T) {
	client, db, ctx := gc320Postgres(t)
	userID := gc320SeedUser(t, db, ctx)
	settings := gc320NativeSettings("binance", gc320BinanceAddress)
	settings[SettingNativeUsdtMaxTailSteps] = "1"
	gc320ApplyExtraMigrations(t, db, ctx)
	var archiveMissing atomic.Bool
	var finalized atomic.Uint64
	finalized.Store(75)
	epoch := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Second)
	rpc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string
			Params []json.RawMessage
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			w.WriteHeader(400)
			return
		}
		var result any
		switch req.Method {
		case "eth_chainId":
			result = "0x38"
		case "eth_blockNumber":
			result = "0x78"
		case "eth_getBlockByNumber":
			var tag string
			_ = json.Unmarshal(req.Params[0], &tag)
			number := finalized.Load()
			if tag != "finalized" {
				_, _ = fmt.Sscanf(tag, "0x%x", &number)
			}
			result = map[string]string{"number": gc320Hex(number), "hash": fmt.Sprintf("0x%064x", number), "timestamp": gc320Hex(uint64(epoch.Unix()) + number)}
		case "eth_getLogs":
			if archiveMissing.Load() {
				w.WriteHeader(503)
				return
			}
			result = []any{}
		default:
			w.WriteHeader(400)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": result})
	}))
	t.Cleanup(rpc.Close)
	settings[SettingNativeUsdtRPC] = rpc.URL
	repo := &gc320SettingRepo{values: settings}
	now := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	clock := now
	cfgSvc := &PaymentConfigService{entClient: client, settingRepo: repo}
	cfgSvc.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
		return gc320QuoteFixture(clock, "7"), nil
	}
	svc := &PaymentService{entClient: client, configService: cfgSvc, userRepo: &gc320UserRepo{db: db}}
	first, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: "cd-1", Now: now,
	})
	require.NoError(t, err)
	require.Equal(t, "10", first.PayableUSDT)

	until := now.Add(15 * time.Minute)
	n, err := moveNativeUsdtSlotToCooldown(ctx, client, first.OrderID, until)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	var status string
	var cooldown time.Time
	require.NoError(t, db.QueryRowContext(ctx, `SELECT status, cooldown_until FROM usdt_amount_slots WHERE order_id=$1`, first.OrderID).Scan(&status, &cooldown))
	require.Equal(t, "cooldown", status)
	require.WithinDuration(t, until, cooldown, time.Second)

	// a new order must not reuse the cooldown amount while it is still cooling.
	clock = now.Add(time.Minute)
	_, err = svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: "cd-2", Now: clock,
	})
	require.Error(t, err)
	require.Equal(t, "NATIVE_USDT_SLOTS_EXHAUSTED", infraerrors.Reason(err))

	// A wall clock alone cannot prove that the old payment window was scanned.
	_, err = db.ExecContext(ctx, `UPDATE payment_orders SET status='CANCELLED' WHERE id=$1`, first.OrderID)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE usdt_intents SET status='needs_review', created_at=$2, payment_deadline=$3 WHERE order_id=$1`, first.OrderID, epoch.Add(10*time.Second), epoch.Add(90*time.Second))
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE usdt_amount_slots SET cooldown_until=$2 WHERE order_id=$1`, first.OrderID, epoch.Add(60*time.Second))
	require.NoError(t, err)
	clock = time.Now().UTC()
	blocked := func(key string) {
		t.Helper()
		_, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: key, Now: clock})
		require.Error(t, err)
		require.Equal(t, "NATIVE_USDT_SLOTS_EXHAUSTED", infraerrors.Reason(err))
	}
	blocked("no-scan")
	_, err = svc.ScanNativeUsdtOnce(ctx, "binance", "before-finality")
	require.NoError(t, err)
	blocked("not-final")
	finalized.Store(110)
	archiveMissing.Store(true)
	scan, err := svc.ScanNativeUsdtOnce(ctx, "binance", "archive-gap")
	require.True(t, err != nil || scan.Incomplete)
	blocked("incomplete")
	archiveMissing.Store(false)
	scan, err = svc.ScanNativeUsdtOnce(ctx, "binance", "archive-restored")
	require.NoError(t, err)
	require.False(t, scan.Incomplete)
	var status2 string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT status FROM usdt_amount_slots WHERE order_id=$1`, first.OrderID).Scan(&status2))
	require.Equal(t, "released", status2)
	blocked("unresolved-after-finality")

	// The same released slot becomes eligible when its order is resolved.
	_, err = db.ExecContext(ctx, `UPDATE payment_orders SET status='COMPLETED' WHERE id=$1`, first.OrderID)
	require.NoError(t, err)
	reuse, reuseErr := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: "cd-3", Now: clock,
	})
	require.NoError(t, reuseErr)
	require.Equal(t, "10", reuse.PayableUSDT)
}

// R05/R06: concurrent creation on the same (network, address, base price) must
// converge on distinct slots — never the same payable amount twice, and never
// more successes than configured tail steps.
func gc320R04ConcurrentSlots(t *testing.T) {
	client, db, ctx := gc320Postgres(t)
	userID := gc320SeedUser(t, db, ctx)
	settings := gc320NativeSettings("binance", gc320BinanceAddress)
	settings[SettingNativeUsdtMaxTailSteps] = "5"
	settings[SettingMaxPendingOrders] = "50"
	repo := &gc320SettingRepo{values: settings}
	now := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	cfgSvc := &PaymentConfigService{entClient: client, settingRepo: repo}
	cfgSvc.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
		return gc320QuoteFixture(now, "7"), nil
	}
	svc := &PaymentService{entClient: client, configService: cfgSvc, userRepo: &gc320UserRepo{db: db}}

	const workers = 8
	var wg sync.WaitGroup
	results := make([]*NativeUsdtOrderResult, workers)
	errs := make([]error, workers)
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errs[i] = svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
				UserID: userID, Amount: 70, NetworkKey: "binance",
				IdempotencyKey: fmt.Sprintf("conc-%d", i), Now: now,
			})
		}(i)
	}
	close(start)
	wg.Wait()

	success := map[string]int{}
	exhausted := 0
	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			require.Equal(t, "NATIVE_USDT_SLOTS_EXHAUSTED", infraerrors.Reason(errs[i]), "unexpected error: %v", errs[i])
			exhausted++
			continue
		}
		success[results[i].PayableUSDT]++
		require.Equal(t, "70.00", results[i].CreditAmount)
	}
	require.LessOrEqual(t, len(success), 5, "never more slots than the configured tail steps")
	require.Equal(t, workers, len(success)+exhausted, "every request either got a slot or was refused")
	for payable, n := range success {
		require.Equal(t, 1, n, "payable %s handed out twice", payable)
	}
	var slotRows int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usdt_amount_slots WHERE status='active'`).Scan(&slotRows))
	require.Equal(t, len(success), slotRows)

	// the unique index itself must reject a manual duplicate insert.
	var intentID, orderID int64
	var raw string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT intent_id, order_id, payable_raw_units::text FROM usdt_amount_slots LIMIT 1`).Scan(&intentID, &orderID, &raw))
	_, dupErr := db.ExecContext(ctx, `INSERT INTO usdt_amount_slots
		(intent_id, order_id, network_key, chain_identity, asset_contract, receive_address_canonical,
		 payable_raw_units, base_raw_units, slot_offset, slot_step, status, cooldown_until)
		VALUES ($1,$2,'binance','evm:56','0x55d398326f99059ff775485246999027b3197955',$3,$4::numeric,$4::numeric,99,'0.0001','active',NOW())`,
		intentID, orderID, gc320BinanceAddress, raw)
	require.Error(t, dupErr)
	require.Contains(t, strings.ToLower(dupErr.Error()), "uq_usdt_amount_slots_in_use")
}

// R05: the allocator always hands out the LOWEST free slot for the exact base
// amount on that (chain, asset, address). A hole left behind by a released
// cooldown must be refilled before a higher offset, and the allocation space is
// per chain identity.
func gc320R05FirstFreeSlot(t *testing.T) {
	client, db, ctx := gc320Postgres(t)
	userID := gc320SeedUser(t, db, ctx)
	settings := gc320NativeSettings("binance", gc320BinanceAddress)
	settings[SettingNativeUsdtMaxTailSteps] = "10"
	repo := &gc320SettingRepo{values: settings}
	now := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	cfgSvc := &PaymentConfigService{entClient: client, settingRepo: repo}
	cfgSvc.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
		return gc320QuoteFixture(now, "7"), nil
	}
	svc := &PaymentService{entClient: client, configService: cfgSvc, userRepo: &gc320UserRepo{db: db}}

	first, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: "ff-1", Now: now,
	})
	require.NoError(t, err)
	require.Equal(t, "10", first.PayableUSDT, "the first order takes the base amount")

	second, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: "ff-2", Now: now,
	})
	require.NoError(t, err)
	require.Equal(t, "10.01", second.PayableUSDT)

	// Leave a hole at offset 0 with a settled order and released slot.
	_, err = db.ExecContext(ctx, `UPDATE payment_orders SET status='COMPLETED' WHERE id=$1`, first.OrderID)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE usdt_amount_slots SET status='released' WHERE order_id=$1`, first.OrderID)
	require.NoError(t, err)

	third, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: "ff-3", Now: now,
	})
	require.NoError(t, err)
	require.Equal(t, "10", third.PayableUSDT, "a freed lower offset must be refilled before a higher one")
	var offset int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT slot_offset FROM usdt_amount_slots WHERE order_id=$1`, third.OrderID).Scan(&offset))
	require.Zero(t, offset)

	// A different chain identity starts its own sequence at the first free slot.
	settings2 := gc320NativeSettings("polygon", gc320PolygonAddress)
	settings2[SettingNativeUsdtMaxTailSteps] = "10"
	repo2 := &gc320SettingRepo{values: settings2}
	cfgSvc2 := &PaymentConfigService{entClient: client, settingRepo: repo2}
	cfgSvc2.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
		return gc320QuoteFixture(now, "7"), nil
	}
	svc2 := &PaymentService{entClient: client, configService: cfgSvc2, userRepo: &gc320UserRepo{db: db}}
	poly, err := svc2.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 70, NetworkKey: "polygon", IdempotencyKey: "ff-poly", Now: now,
	})
	require.NoError(t, err)
	require.Equal(t, "10", poly.PayableUSDT, "another chain identity is not blocked by binance slots")
	gc320EvidenceDump(t, db, ctx)
}

// R04: the per-user pending-order cap holds under concurrent creation from two
// independent service instances with their own connection pools. The same key
// converges on the winner's order (never TOO_MANY_PENDING), different keys
// never exceed the cap, and a refused request leaves no row in any of the four
// tables.
func gc320R04PendingLimit(t *testing.T) {
	clientA, dbA, ctx := gc320Postgres(t)
	userID := gc320SeedUser(t, dbA, ctx)
	settings := gc320NativeSettings("binance", gc320BinanceAddress)
	settings[SettingMaxPendingOrders] = "1"
	settings[SettingNativeUsdtMaxTailSteps] = "50"
	now := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)

	newSvc := func(client *dbent.Client, db *sql.DB) *PaymentService {
		repo := &gc320SettingRepo{values: settings}
		cfgSvc := &PaymentConfigService{entClient: client, settingRepo: repo}
		cfgSvc.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
			return gc320QuoteFixture(now, "7"), nil
		}
		return &PaymentService{entClient: client, configService: cfgSvc, userRepo: &gc320UserRepo{db: db}}
	}
	svcA := newSvc(clientA, dbA)
	clientB, dbB := gc320SecondClient(t)
	svcB := newSvc(clientB, dbB)

	counts := func() (orders, intents, slots, binds int) {
		require.NoError(t, dbA.QueryRowContext(ctx, `SELECT count(*) FROM payment_orders WHERE payment_type='native_usdt'`).Scan(&orders))
		require.NoError(t, dbA.QueryRowContext(ctx, `SELECT count(*) FROM usdt_intents`).Scan(&intents))
		require.NoError(t, dbA.QueryRowContext(ctx, `SELECT count(*) FROM usdt_amount_slots`).Scan(&slots))
		require.NoError(t, dbA.QueryRowContext(ctx, `SELECT count(*) FROM usdt_idempotency_binds`).Scan(&binds))
		return
	}

	// 1) same key, both instances at once, limit=1: both must return the SAME
	//    order — the loser waits on the per-user lock, sees the winner's bind
	//    and replays it instead of being refused by the pending-order cap.
	var wg sync.WaitGroup
	start := make(chan struct{})
	same := make([]*NativeUsdtOrderResult, 2)
	sameErr := make([]error, 2)
	for i, svc := range []*PaymentService{svcA, svcB} {
		wg.Add(1)
		go func(i int, svc *PaymentService) {
			defer wg.Done()
			<-start
			same[i], sameErr[i] = svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
				UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: "pl-same", Now: now,
			})
		}(i, svc)
	}
	close(start)
	wg.Wait()
	for i := range same {
		require.NoError(t, sameErr[i], "same-key request %d must replay, not be refused: %v", i, sameErr[i])
	}
	require.Equal(t, same[0].OrderID, same[1].OrderID, "same key must converge on one order under limit=1")
	require.Equal(t, "10", same[0].PayableUSDT)
	o, i, s, b := counts()
	require.Equal(t, 1, o, "exactly one pending order")
	require.Equal(t, 1, i)
	require.Equal(t, 1, s)
	require.Equal(t, 1, b)

	// 2) different key while the cap is full: refused with TOO_MANY_PENDING
	//    and no row in any table.
	beforeO, beforeI, beforeS, beforeB := counts()
	_, err := svcB.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: "pl-over", Now: now,
	})
	require.Error(t, err)
	require.Equal(t, "TOO_MANY_PENDING", infraerrors.Reason(err))
	o, i, s, b = counts()
	require.Equal(t, beforeO, o, "refused request left an order row")
	require.Equal(t, beforeI, i, "refused request left an intent row")
	require.Equal(t, beforeS, s, "refused request left a slot row")
	require.Equal(t, beforeB, b, "refused request left an idempotency bind row")

	// 3) same key with a DIFFERENT amount while full: conflict, never replay
	//    and never TOO_MANY_PENDING.
	_, err = svcA.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 140, NetworkKey: "binance", IdempotencyKey: "pl-same", Now: now,
	})
	require.Error(t, err)
	require.Equal(t, "IDEMPOTENCY_CONFLICT", infraerrors.Reason(err))

	// 4) free the pending slot and race two instances with different keys for
	//    it: exactly one wins, the other gets TOO_MANY_PENDING (never two rows).
	//    Cancel through the real path so the order, intent and slot move
	//    together (order=CANCELLED, slot=cooldown, intent=needs_review).
	_, err = svcA.CancelOrder(ctx, same[0].OrderID, userID)
	require.NoError(t, err)
	var wg2 sync.WaitGroup
	start2 := make(chan struct{})
	race := make([]*NativeUsdtOrderResult, 2)
	raceErr := make([]error, 2)
	for i, svc := range []*PaymentService{svcA, svcB} {
		wg2.Add(1)
		go func(i int, svc *PaymentService) {
			defer wg2.Done()
			<-start2
			race[i], raceErr[i] = svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
				UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: fmt.Sprintf("pl-race-%d", i), Now: now,
			})
		}(i, svc)
	}
	close(start2)
	wg2.Wait()
	okCount, refused := 0, 0
	for i, e := range raceErr {
		if e == nil {
			okCount++
			require.NotNil(t, race[i])
			continue
		}
		require.Equal(t, "TOO_MANY_PENDING", infraerrors.Reason(e), "worker %d: %v", i, e)
		refused++
	}
	require.Equal(t, 1, okCount, "limit=1 must admit exactly one of the two concurrent new-key requests")
	require.Equal(t, 1, refused)
	var pending int
	require.NoError(t, dbA.QueryRowContext(ctx, `SELECT count(*) FROM payment_orders WHERE status='PENDING'`).Scan(&pending))
	require.Equal(t, 1, pending, "pending rows must never exceed the cap")

	// 5) wider race: limit=3, eight concurrent requests across both instances.
	var pendingIDs []int64
	rows, err := dbA.QueryContext(ctx, `SELECT id FROM payment_orders WHERE status='PENDING' ORDER BY id`)
	require.NoError(t, err)
	for rows.Next() {
		var id int64
		require.NoError(t, rows.Scan(&id))
		pendingIDs = append(pendingIDs, id)
	}
	require.NoError(t, rows.Close())
	require.Len(t, pendingIDs, 1)
	for _, id := range pendingIDs {
		_, err = svcA.CancelOrder(ctx, id, userID)
		require.NoError(t, err)
	}
	settings[SettingMaxPendingOrders] = "3"
	var wg3 sync.WaitGroup
	start3 := make(chan struct{})
	errs := make([]error, 8)
	for i := 0; i < 8; i++ {
		wg3.Add(1)
		go func(i int) {
			defer wg3.Done()
			<-start3
			svc := svcA
			if i%2 == 1 {
				svc = svcB
			}
			_, errs[i] = svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
				UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: fmt.Sprintf("pl-wide-%d", i), Now: now,
			})
		}(i)
	}
	close(start3)
	wg3.Wait()
	wideOK := 0
	for _, e := range errs {
		if e == nil {
			wideOK++
			continue
		}
		require.Equal(t, "TOO_MANY_PENDING", infraerrors.Reason(e), "unexpected error: %v", e)
	}
	var pending2 int
	require.NoError(t, dbA.QueryRowContext(ctx, `SELECT count(*) FROM payment_orders WHERE status='PENDING'`).Scan(&pending2))
	require.Equal(t, 3, pending2, "limit=3 must leave exactly 3 pending orders")
	require.Equal(t, 3, wideOK)

	// 6) four-table consistency: every order row has exactly one intent and one
	//    bind; the 3 live pending orders hold the 3 active slots while the 2
	//    cancelled orders keep their slots in cooldown; no refused request left
	//    an orphan in any table.
	o, i, s, b = counts()
	require.Equal(t, 5, o, "3 pending + 2 cancelled orders from earlier steps")
	require.Equal(t, 5, i, "one intent per order")
	require.Equal(t, 5, b, "one idempotency bind per order")
	var activeSlots, cooldownSlots int
	require.NoError(t, dbA.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE status='active'), count(*) FILTER (WHERE status='cooldown') FROM usdt_amount_slots`).Scan(&activeSlots, &cooldownSlots))
	require.Equal(t, 3, activeSlots, "only the 3 pending orders still hold an active slot")
	require.Equal(t, 2, cooldownSlots, "cancelled orders keep their slot in cooldown, never released")
	require.Equal(t, 5, s, "every order keeps its slot row; cancelled slots stay in cooldown")
	var distinctKeys int
	require.NoError(t, dbA.QueryRowContext(ctx, `SELECT count(DISTINCT idempotency_key) FROM usdt_idempotency_binds`).Scan(&distinctKeys))
	require.Equal(t, 5, distinctKeys)
	var orphans int
	require.NoError(t, dbA.QueryRowContext(ctx, `
		SELECT count(*) FROM usdt_amount_slots s
		LEFT JOIN payment_orders o ON o.id = s.order_id
		WHERE s.status='active' AND (o.id IS NULL OR o.status <> 'PENDING')`).Scan(&orphans))
	require.Equal(t, 0, orphans, "an active slot must always belong to a PENDING order")
	gc320EvidenceDump(t, dbA, ctx)

	// 7) the generic gateway path takes the SAME per-user lock: holding the
	//    lock in one transaction blocks the advisory lock from another pool.
	tx, err := clientA.Tx(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	require.NoError(t, lockPaymentOrderUser(ctx, tx.Client(), userID))
	var got bool
	require.NoError(t, dbB.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended('payment_order_user:' || $1::text, 0))`, userID).Scan(&got))
	require.False(t, got, "a second pool must not acquire the same user lock while the first holds it")
	require.NoError(t, tx.Rollback())
	require.NoError(t, dbB.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended('payment_order_user:' || $1::text, 0))`, userID).Scan(&got))
	require.True(t, got, "after rollback the user lock is free again")
}

// R04: the pending-order cap is ONE per-user budget shared by the in-site
// channel and the generic gateway path: a pending native order blocks a new
// gateway order, a pending gateway order blocks a new native order, and the
// generic path takes the same database lock before counting.
func gc320R04CrossPathLimit(t *testing.T) {
	client, db, ctx := gc320Postgres(t)
	userID := gc320SeedUser(t, db, ctx)
	settings := gc320NativeSettings("binance", gc320BinanceAddress)
	settings[SettingMaxPendingOrders] = "1"
	settings[SettingNativeUsdtMaxTailSteps] = "50"
	settings[SettingPaymentVisibleMethodAlipayEnabled] = "true"
	now := time.Now().UTC()
	repo := &gc320SettingRepo{values: settings}
	cfgSvc := &PaymentConfigService{entClient: client, settingRepo: repo}
	cfgSvc.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
		return gc320QuoteFixture(now, "7"), nil
	}
	// stripe is used as the generic gateway method: its provider selection does
	// not require a visible-method provider instance row, so the request reaches
	// createOrderInTx where the shared pending-order cap is enforced.
	lb := &gc320CountingLoadBalancer{sel: &payment.InstanceSelection{
		InstanceID: "1", ProviderKey: payment.TypeStripe, Config: map[string]string{"currency": "CNY"},
	}}
	svc := &PaymentService{
		entClient: client, configService: cfgSvc, userRepo: &gc320UserRepo{db: db},
		loadBalancer: lb,
	}
	pendingCount := func() int {
		var n int
		require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM payment_orders WHERE user_id=$1 AND status='PENDING'`, userID).Scan(&n))
		return n
	}

	// 1) a pending native order consumes the only slot: the generic gateway
	//    path must refuse with TOO_MANY_PENDING and create nothing.
	native, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: "cross-native", Now: now,
	})
	require.NoError(t, err)
	require.Equal(t, 1, pendingCount())
	_, err = svc.CreateOrder(ctx, CreateOrderRequest{
		UserID: userID, Amount: 70, PaymentType: payment.TypeStripe,
		OrderType: payment.OrderTypeBalance, IdempotencyKey: "cross-gateway-blocked",
	})
	require.Error(t, err)
	require.Equal(t, "TOO_MANY_PENDING", infraerrors.Reason(err),
		"the generic path must see the pending native order: %v", err)
	require.Equal(t, 1, pendingCount(), "the refused gateway request must not create an order")

	// 2) free the slot, then a pending gateway-side order must block a new
	//    native order: the budget is counted across payment types, not per type.
	_, err = svc.CancelOrder(ctx, native.OrderID, userID)
	require.NoError(t, err)
	var gatewayOrderID int64
	require.NoError(t, db.QueryRowContext(ctx, `INSERT INTO payment_orders
		(user_id, user_email, user_name, user_notes, amount, pay_amount, fee_rate, bonus_amount, recharge_code, order_type, status, payment_type, out_trade_no, payment_trade_no, client_ip, src_host, src_url, expires_at, created_at, updated_at, provider_snapshot)
		VALUES ($1, 'gc320@example.test', 'gc320', '', 70, 70, 0, 0, 'PAY-R04-XP', 'balance', 'PENDING', 'alipay', 'r04-xp-1', '', '127.0.0.1', 'localhost', '/', NOW() + interval '30 minutes', NOW(), NOW(), '{}'::jsonb) RETURNING id`, userID).Scan(&gatewayOrderID))
	require.Equal(t, 1, pendingCount())
	_, err = svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: "cross-native-blocked", Now: now,
	})
	require.Error(t, err)
	require.Equal(t, "TOO_MANY_PENDING", infraerrors.Reason(err),
		"the in-site path must see the pending gateway order: %v", err)
	require.Equal(t, 1, pendingCount(), "the refused native request must not create an order")
	_, err = db.ExecContext(ctx, `UPDATE payment_orders SET status='CANCELLED' WHERE id=$1`, gatewayOrderID)
	require.NoError(t, err)

	// 3) the generic path really takes the per-user database lock: while the
	//    lock is held by another transaction, CreateOrder cannot commit a row
	//    and surfaces the wait instead of counting a stale zero.
	tx, err := client.Tx(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	require.NoError(t, lockPaymentOrderUser(ctx, tx.Client(), userID))
	waitCtx, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
	defer cancel()
	_, err = svc.CreateOrder(waitCtx, CreateOrderRequest{
		UserID: userID, Amount: 70, PaymentType: payment.TypeStripe,
		OrderType: payment.OrderTypeBalance, IdempotencyKey: "cross-gateway-lock",
	})
	require.Error(t, err, "the generic path must block on the shared per-user lock")
	require.Contains(t, err.Error(), "lock pending order user",
		"the failure must come from waiting on the shared per-user lock, got: %v", err)
	require.Equal(t, 0, pendingCount(), "no order row may be committed while the lock is held")
	require.NoError(t, tx.Rollback())
}

// R04: two independent services (own ent client / own connection pool) creating
// orders concurrently must converge: the same idempotency key yields exactly one
// order, different keys never collide on a payable amount, and a failed
// reservation leaves no orphan row anywhere.
func gc320R04TwoInstances(t *testing.T) {
	clientA, dbA, ctx := gc320Postgres(t)
	userID := gc320SeedUser(t, dbA, ctx)
	settings := gc320NativeSettings("binance", gc320BinanceAddress)
	settings[SettingNativeUsdtMaxTailSteps] = "6"
	settings[SettingMaxPendingOrders] = "50"
	now := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)

	newSvc := func(client *dbent.Client, db *sql.DB) *PaymentService {
		repo := &gc320SettingRepo{values: settings}
		cfgSvc := &PaymentConfigService{entClient: client, settingRepo: repo}
		cfgSvc.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
			return gc320QuoteFixture(now, "7"), nil
		}
		return &PaymentService{entClient: client, configService: cfgSvc, userRepo: &gc320UserRepo{db: db}}
	}
	svcA := newSvc(clientA, dbA)
	clientB, dbB := gc320SecondClient(t)
	svcB := newSvc(clientB, dbB)

	// Same idempotency key fired at both instances at once: exactly one order.
	var wg sync.WaitGroup
	start := make(chan struct{})
	same := make([]*NativeUsdtOrderResult, 2)
	sameErr := make([]error, 2)
	for i, svc := range []*PaymentService{svcA, svcB} {
		wg.Add(1)
		go func(i int, svc *PaymentService) {
			defer wg.Done()
			<-start
			same[i], sameErr[i] = svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
				UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: "dup-key", Now: now,
			})
		}(i, svc)
	}
	close(start)
	wg.Wait()
	for i := range same {
		require.NoError(t, sameErr[i], "instance %d", i)
	}
	require.Equal(t, same[0].OrderID, same[1].OrderID, "same key must converge on one order")
	var dupOrders, dupSlots int
	require.NoError(t, dbA.QueryRowContext(ctx, `SELECT count(*) FROM payment_orders WHERE payment_type='native_usdt'`).Scan(&dupOrders))
	require.NoError(t, dbA.QueryRowContext(ctx, `SELECT count(*) FROM usdt_amount_slots`).Scan(&dupSlots))
	require.Equal(t, 1, dupOrders)
	require.Equal(t, 1, dupSlots)

	// Different keys from both instances at once: no payable amount handed out twice.
	const workers = 6
	results := make([]*NativeUsdtOrderResult, workers)
	errs := make([]error, workers)
	start2 := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start2
			svc := svcA
			if i%2 == 1 {
				svc = svcB
			}
			results[i], errs[i] = svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
				UserID: userID, Amount: 70, NetworkKey: "binance",
				IdempotencyKey: fmt.Sprintf("two-%d", i), Now: now,
			})
		}(i)
	}
	close(start2)
	wg.Wait()

	seen := map[string]int{}
	ok := 0
	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			require.Equal(t, "NATIVE_USDT_SLOTS_EXHAUSTED", infraerrors.Reason(errs[i]), "unexpected error: %v", errs[i])
			continue
		}
		ok++
		seen[results[i].PayableUSDT]++
	}
	require.LessOrEqual(t, ok, 5, "6 orders, 6 configured steps minus the duplicate-key slot")
	for payable, n := range seen {
		require.Equal(t, 1, n, "payable %s was handed out twice", payable)
	}
	var orderCount, intentCount, slotCount, bindCount int
	require.NoError(t, dbA.QueryRowContext(ctx, `SELECT count(*) FROM payment_orders WHERE payment_type='native_usdt'`).Scan(&orderCount))
	require.NoError(t, dbA.QueryRowContext(ctx, `SELECT count(*) FROM usdt_intents`).Scan(&intentCount))
	require.NoError(t, dbA.QueryRowContext(ctx, `SELECT count(*) FROM usdt_amount_slots`).Scan(&slotCount))
	require.NoError(t, dbA.QueryRowContext(ctx, `SELECT count(*) FROM usdt_idempotency_binds`).Scan(&bindCount))
	require.Equal(t, 1+ok, orderCount, "no orphan order from a refused reservation")
	require.Equal(t, 1+ok, intentCount)
	require.Equal(t, 1+ok, slotCount, "no orphan slot from a refused reservation")
	require.Equal(t, 1+ok, bindCount, "the refused reservation must not keep its idempotency bind")
	gc320EvidenceDump(t, dbA, ctx)
}

// R03: native_usdt is the only USDT entry and remains subject to the site-wide switches. Proven through the real CreateOrder entry
// with a countable isolated load balancer, not by calling NativeUsdtMethodLimits.
func gc320R03SingleUsdtEntry(t *testing.T) {
	client, db, ctx := gc320Postgres(t)
	userID := gc320SeedUser(t, db, ctx)
	now := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)

	settings := gc320NativeSettings("binance", gc320BinanceAddress)
	settings[SettingPaymentEnabled] = "true"
	settings["PAYMENT_EPUSDT_ENABLED"] = "true"
	repo := &gc320SettingRepo{values: settings}
	cfgSvc := &PaymentConfigService{entClient: client, settingRepo: repo}
	cfgSvc.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
		return gc320QuoteFixture(now, "7"), nil
	}
	lb := &gc320CountingLoadBalancer{sel: &payment.InstanceSelection{
		InstanceID: "1", ProviderKey: payment.TypeEpusdt, Config: map[string]string{"currency": "CNY"},
	}}
	svc := &PaymentService{
		entClient: client, configService: cfgSvc, userRepo: &gc320UserRepo{db: db},
		loadBalancer: newVisibleMethodLoadBalancer(lb, cfgSvc),
	}

	// 1) enabled in-site channel: a native order is created with no provider
	//    selection at all.
	resp, err := svc.CreateOrder(ctx, CreateOrderRequest{
		UserID: userID, Amount: 70, PaymentType: payment.TypeNativeUsdt,
		RequestedNetwork: "binance", OrderType: payment.OrderTypeBalance, IdempotencyKey: "entry-native",
	})
	require.NoError(t, err)
	require.Equal(t, payment.TypeNativeUsdt, resp.PaymentType)
	require.Equal(t, 0, lb.total(), "the in-site channel must never reach provider selection")

	// 2) the legacy EPUSDT create path is no longer a second USDT entry.
	_, err = svc.CreateOrder(ctx, CreateOrderRequest{
		UserID: userID, Amount: 70, PaymentType: payment.TypeEpusdt,
		OrderType: payment.OrderTypeBalance, IdempotencyKey: "entry-epusdt",
	})
	require.Error(t, err, "legacy gateway must refuse USDT orders with the in-site channel enabled")
	require.Equal(t, "NATIVE_USDT_TAKEOVER", infraerrors.Reason(err))
	require.Equal(t, 0, lb.total(), "the legacy path must be refused before any provider is selected")

	// 3) site-wide payment switch applies to the in-site channel too.
	settings[SettingPaymentEnabled] = "false"
	_, err = svc.CreateOrder(ctx, CreateOrderRequest{
		UserID: userID, Amount: 70, PaymentType: payment.TypeNativeUsdt,
		RequestedNetwork: "binance", OrderType: payment.OrderTypeBalance, IdempotencyKey: "entry-off",
	})
	require.Error(t, err)
	require.Equal(t, "PAYMENT_DISABLED", infraerrors.Reason(err))
	require.Equal(t, 0, lb.total())
	settings[SettingPaymentEnabled] = "true"

	// 4) balance recharge switch applies to the in-site channel too.
	settings[SettingBalancePayDisabled] = "true"
	_, err = svc.CreateOrder(ctx, CreateOrderRequest{
		UserID: userID, Amount: 70, PaymentType: payment.TypeNativeUsdt,
		RequestedNetwork: "binance", OrderType: payment.OrderTypeBalance, IdempotencyKey: "entry-balance-off",
	})
	require.Error(t, err)
	require.Equal(t, "BALANCE_PAYMENT_DISABLED", infraerrors.Reason(err))
	settings[SettingBalancePayDisabled] = "false"

	// Only the one successful order exists; refused entries created nothing.
	var orderCount, slotCount int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM payment_orders`).Scan(&orderCount))
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usdt_amount_slots`).Scan(&slotCount))
	require.Equal(t, 1, orderCount)
	require.Equal(t, 1, slotCount)

	// 5) Disabling the in-site channel keeps the legacy gateway retired.
	settings[SettingNativeUsdtEnabled] = "false"
	_, err = svc.CreateOrder(ctx, CreateOrderRequest{
		UserID: userID, Amount: 70, PaymentType: payment.TypeEpusdt,
		OrderType: payment.OrderTypeBalance,
	})
	require.Equal(t, "NATIVE_USDT_TAKEOVER", infraerrors.Reason(err))
	require.Zero(t, lb.total(), "retired USDT creation never selects a provider")
	gc320EvidenceDump(t, db, ctx)
}

// R04: the quote path is exercised end to end through real TLS and the actual
// HTTP client: the parsed document, TTL clamping and every rejection path must
// participate, not just an injected return value.
func gc320R07QuoteTransport(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	// The shared parser only accepts a quote whose window is at most 5 minutes
	// wide and no older than 5 minutes, so the fixtures stay inside that window.
	good := fmt.Sprintf(`{"cny":{"usdt":0.125},"cny_per_usdt":8,"source":"binance-p2p","trade_type":"BUY","fetched_at":%q,"expires_at":%q}`,
		now.Add(-10*time.Second).Format(time.RFC3339), now.Add(2*time.Minute).Format(time.RFC3339))
	expired := fmt.Sprintf(`{"cny":{"usdt":0.125},"cny_per_usdt":8,"source":"binance-p2p","trade_type":"BUY","fetched_at":%q,"expires_at":%q}`,
		now.Add(-4*time.Minute).Format(time.RFC3339), now.Add(-3*time.Minute).Format(time.RFC3339))
	inconsistent := fmt.Sprintf(`{"cny":{"usdt":0.5},"cny_per_usdt":8,"source":"binance-p2p","trade_type":"BUY","fetched_at":%q,"expires_at":%q}`,
		now.Add(-10*time.Second).Format(time.RFC3339), now.Add(2*time.Minute).Format(time.RFC3339))

	var body atomic.Value
	var status atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, nativeUsdtQuotePath, r.URL.Path, "the channel always reads its own rate path")
		code := int(status.Load())
		if code == 0 {
			code = http.StatusOK
		}
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body.Load().(string)))
	}))
	defer server.Close()

	cfgSvc := &PaymentConfigService{rateHTTPClient: server.Client()}
	cfg := &NativeUsdtConfig{
		Enabled:         true,
		QuoteURL:        server.URL + "/rates/cny.json",
		QuoteTTLSeconds: 120,
	}
	ctx := context.Background()

	// 1) a real HTTPS round trip parses the exact directions and clamps the TTL.
	body.Store(good)
	quote, err := cfgSvc.GetNativeUsdtQuote(ctx, cfg)
	require.NoError(t, err)
	require.Equal(t, "8", quote.CNYPerUSDTRaw)
	require.Equal(t, "0.125", quote.USDTPerCNYRaw)
	require.Equal(t, 8.0, quote.CNYPerUSDT)
	require.Equal(t, 0.125, quote.USDTPerCNY)
	require.True(t, quote.ExpiresAt.Before(now.Add(2*time.Minute)),
		"the configured 120s TTL must shorten the document expiry")
	cnyPer, _, err := nativeUsdtQuoteExactDirections(quote, time.Now().UTC())
	require.NoError(t, err)
	require.Equal(t, "8", cnyPer)

	// 2) an expired document never reports success.
	body.Store(expired)
	_, err = cfgSvc.GetNativeUsdtQuote(ctx, cfg)
	require.Error(t, err)
	require.Equal(t, "NATIVE_USDT_QUOTE_EXPIRED", infraerrors.Reason(err))

	// 3) inconsistent directions are refused by the shared parser.
	body.Store(inconsistent)
	_, err = cfgSvc.GetNativeUsdtQuote(ctx, cfg)
	require.Error(t, err)
	require.Equal(t, "NATIVE_USDT_QUOTE_UNAVAILABLE", infraerrors.Reason(err))

	// 4) a non-2xx response never reports success.
	body.Store(good)
	status.Store(http.StatusBadGateway)
	_, err = cfgSvc.GetNativeUsdtQuote(ctx, cfg)
	require.Error(t, err)
	require.Equal(t, "NATIVE_USDT_QUOTE_UNAVAILABLE", infraerrors.Reason(err))
	status.Store(http.StatusOK)

	// 5) a redirect is not followed: a 3xx is refused instead of chasing a host.
	status.Store(http.StatusFound)
	_, err = cfgSvc.GetNativeUsdtQuote(ctx, cfg)
	require.Error(t, err)
	require.Equal(t, "NATIVE_USDT_QUOTE_UNAVAILABLE", infraerrors.Reason(err))

	// 6) an oversized body is refused before parsing.
	status.Store(http.StatusOK)
	body.Store(strings.Repeat(" ", nativeUsdtQuoteMaxBody+1024))
	_, err = cfgSvc.GetNativeUsdtQuote(ctx, cfg)
	require.Error(t, err)
	require.Equal(t, "NATIVE_USDT_QUOTE_UNAVAILABLE", infraerrors.Reason(err))

	// 7) a document that yields no usable direction cannot create an order.
	body.Store(fmt.Sprintf(`{"source":"binance-p2p","trade_type":"BUY","fetched_at":%q,"expires_at":%q}`,
		now.Add(-10*time.Second).Format(time.RFC3339), now.Add(2*time.Minute).Format(time.RFC3339)))
	_, err = cfgSvc.GetNativeUsdtQuote(ctx, cfg)
	require.Error(t, err)
	require.Equal(t, "NATIVE_USDT_QUOTE_UNAVAILABLE", infraerrors.Reason(err))
}

// R06: snapshot is frozen; changing settings afterward does not alter an
// existing order's payable, credit or network.
func gc320R06Snapshot(t *testing.T) {
	client, db, ctx := gc320Postgres(t)
	userID := gc320SeedUser(t, db, ctx)
	settings := gc320NativeSettings("binance", gc320BinanceAddress)
	repo := &gc320SettingRepo{values: settings}
	now := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	cfgSvc := &PaymentConfigService{entClient: client, settingRepo: repo}
	cfgSvc.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
		return gc320QuoteFixture(now, "7"), nil
	}
	svc := &PaymentService{entClient: client, configService: cfgSvc, userRepo: &gc320UserRepo{db: db}}
	order, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: "snap-1", Now: now,
	})
	require.NoError(t, err)

	// mutate settings: multiplier, step, fee, address
	settings[SettingNativeUsdtBalanceMultiplier] = "2"
	settings[SettingNativeUsdtStep] = "0.01"
	settings[SettingNativeUsdtFeeRate] = "5"
	settings[SettingNativeUsdtNetworks] = `{"schema_version":1,"version":99,"networks":[{"key":"binance","enabled":true,"receive_address":"0x9999999999999999999999999999999999999999"}]}`

	reloaded, err := svc.loadNativeUsdtOrderResult(ctx, order.OrderID)
	require.NoError(t, err)
	require.Equal(t, "10", reloaded.PayableUSDT)
	require.Equal(t, "70.00", reloaded.CreditAmount)
	require.Equal(t, "0x1111111111111111111111111111111111111111", reloaded.ReceiveAddress)
	require.Equal(t, "binance", reloaded.Network)

	var snapRaw []byte
	require.NoError(t, db.QueryRowContext(ctx, `SELECT provider_snapshot FROM payment_orders WHERE id=$1`, order.OrderID).Scan(&snapRaw))
	var snap map[string]any
	require.NoError(t, json.Unmarshal(snapRaw, &snap))
	require.Equal(t, "0x1111111111111111111111111111111111111111", snap["receive_address"])
	require.Equal(t, "10000000000000000000", snap["payable_raw_units"])
	require.Equal(t, float64(7), snap["config_version"])
	require.Equal(t, float64(7), snap["networks_version"])
	require.Equal(t, float64(2), snap["snapshot_version"])
	require.NotEmpty(t, snap["expires_at"])
}

// R07: quote expiry blocks new orders; an already created order is never
// repriced. Also proves the independent quote adapter path is used (no EPUSDT
// instance/gateway involved).
func gc320R07QuoteExpiry(t *testing.T) {
	client, db, ctx := gc320Postgres(t)
	userID := gc320SeedUser(t, db, ctx)
	settings := gc320NativeSettings("binance", gc320BinanceAddress)
	repo := &gc320SettingRepo{values: settings}
	now := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	cfgSvc := &PaymentConfigService{entClient: client, settingRepo: repo}
	cfgSvc.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
		return gc320QuoteFixture(now, "7"), nil
	}
	svc := &PaymentService{entClient: client, configService: cfgSvc, userRepo: &gc320UserRepo{db: db}}
	order, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: "exp-1", Now: now,
	})
	require.NoError(t, err)

	// now the provider returns an expired quote
	expired := gc320QuoteFixture(now, "7")
	expired.FetchedAt = now.Add(-2 * time.Minute)
	expired.ExpiresAt = now.Add(-time.Minute)
	cfgSvc.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
		return expired, nil
	}
	_, err = svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: "exp-2", Now: now,
	})
	require.Error(t, err)
	require.Equal(t, "NATIVE_USDT_QUOTE_EXPIRED", infraerrors.Reason(err))

	// the existing order keeps its original frozen price
	reloaded, err := svc.loadNativeUsdtOrderResult(ctx, order.OrderID)
	require.NoError(t, err)
	require.Equal(t, "10", reloaded.PayableUSDT)
	var orderCount int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM payment_orders WHERE payment_type='native_usdt'`).Scan(&orderCount))
	require.Equal(t, 1, orderCount)
}

// R04/R07: the per-user lock serializes order creation. A genuinely new order
// that waits on that lock may see its quote expire in the meantime: it must be
// refused with NATIVE_USDT_QUOTE_EXPIRED and leave zero rows in all four tables.
// A same-key replay that waits on the lock and already owns an order must
// still return the stored order — an older quote never re-prices it.
func gc320R04QuoteExpiryAcrossLockWait(t *testing.T) {
	client, db, ctx := gc320Postgres(t)
	userID := gc320SeedUser(t, db, ctx)
	settings := gc320NativeSettings("binance", gc320BinanceAddress)
	settings[SettingMaxPendingOrders] = "50"
	settings[SettingNativeUsdtMaxTailSteps] = "50"

	// Controlled, short-lived quote: the order path validates it against the
	// trusted wall clock, so a request that blocks on the per-user lock longer
	// than this TTL must refuse to issue a new order.
	var mu sync.Mutex
	quote := &NativeUsdtQuote{
		Currency: "CNY", Asset: "USDT", CNYPerUSDTRaw: "7", Source: "binance-p2p", TradeType: "BUY",
		FetchedAt: time.Now().UTC().Add(-10 * time.Second), ExpiresAt: time.Now().UTC().Add(2 * time.Second),
	}
	setQuote := func(q *NativeUsdtQuote) {
		mu.Lock()
		defer mu.Unlock()
		quote = q
	}
	getQuote := func() *NativeUsdtQuote {
		mu.Lock()
		defer mu.Unlock()
		return quote
	}

	repo := &gc320SettingRepo{values: settings}
	cfgSvc := &PaymentConfigService{entClient: client, settingRepo: repo}
	cfgSvc.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
		return getQuote(), nil
	}
	svc := &PaymentService{entClient: client, configService: cfgSvc, userRepo: &gc320UserRepo{db: db}}

	counts := func() (orders, intents, slots, binds int) {
		require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM payment_orders WHERE payment_type='native_usdt'`).Scan(&orders))
		require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usdt_intents`).Scan(&intents))
		require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usdt_amount_slots`).Scan(&slots))
		require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usdt_idempotency_binds`).Scan(&binds))
		return
	}
	o0, i0, s0, b0 := counts()
	require.Equal(t, [4]int{0, 0, 0, 0}, [4]int{o0, i0, s0, b0})

	// 1) Hold the per-user lock in an unrelated transaction; the new order must
	//    block on it (pg_stat_activity shows a Lock wait), let the quote expire
	//    while blocked, then release: the request must be refused cleanly.
	tx, err := client.Tx(ctx)
	require.NoError(t, err)
	require.NoError(t, lockPaymentOrderUser(ctx, tx.Client(), userID))

	type outcome struct {
		res *NativeUsdtOrderResult
		err error
	}
	done := make(chan outcome, 1)
	reqNow := time.Now().UTC()
	go func() {
		r, e := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
			UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: "ql-expired", Now: reqNow,
		})
		done <- outcome{r, e}
	}()

	select {
	case o := <-done:
		t.Fatalf("request did not block on the per-user lock: res=%+v err=%v", o.res, o.err)
	case <-time.After(700 * time.Millisecond):
	}
	waitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	var waiting int
	require.NoError(t, db.QueryRowContext(waitCtx,
		`SELECT count(*) FROM pg_stat_activity WHERE wait_event_type='Lock' AND datname=current_database()`).Scan(&waiting))
	cancel()
	require.GreaterOrEqual(t, waiting, 1, "the new-order transaction must wait on the shared per-user lock")

	// Let the short-lived quote expire before releasing the lock.
	expiresAt := getQuote().ExpiresAt
	if wait := time.Until(expiresAt) + 1200*time.Millisecond; wait > 0 {
		time.Sleep(wait)
	}
	releasedAt := time.Now().UTC()
	require.True(t, expiresAt.Before(releasedAt), "quote must be expired before the lock is released")
	require.NoError(t, tx.Rollback())

	select {
	case o := <-done:
		require.Error(t, o.err, "a new order whose quote expired while waiting on the lock must be refused")
		require.Equal(t, "NATIVE_USDT_QUOTE_EXPIRED", infraerrors.Reason(o.err), "unexpected error: %v", o.err)
		require.Nil(t, o.res)
	case <-time.After(10 * time.Second):
		t.Fatal("request never returned after lock release")
	}
	o1, i1, s1, b1 := counts()
	require.Equal(t, [4]int{o0, i0, s0, b0}, [4]int{o1, i1, s1, b1},
		"a refused expired-quote request must leave zero rows in orders/intents/slots/binds")

	// 2) Positive control: lock free + fresh quote -> new order succeeds, all
	//    four tables gain exactly one row.
	fresh := &NativeUsdtQuote{
		Currency: "CNY", Asset: "USDT", CNYPerUSDTRaw: "7", Source: "binance-p2p", TradeType: "BUY",
		FetchedAt: time.Now().UTC().Add(-5 * time.Second), ExpiresAt: time.Now().UTC().Add(2 * time.Minute),
	}
	setQuote(fresh)
	ctrl, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: "ql-fresh", Now: time.Now().UTC(),
	})
	require.NoError(t, err)
	require.Equal(t, OrderStatusPending, ctrl.Status)
	require.Equal(t, "10", ctrl.PayableUSDT)
	o2, i2, s2, b2 := counts()
	require.Equal(t, [4]int{o1 + 1, i1 + 1, s1 + 1, b1 + 1}, [4]int{o2, i2, s2, b2})

	// 3) Same-key replay whose request blocks on the per-user lock while its
	//    own quote is already expired: must return the stored order unchanged,
	//    never re-price it, and add no rows. This replay runs against the same
	//    expired quote with lock held to force the in-lock re-check path.
	expiredQuote := &NativeUsdtQuote{
		Currency: "CNY", Asset: "USDT", CNYPerUSDTRaw: "7", Source: "binance-p2p", TradeType: "BUY",
		FetchedAt: time.Now().UTC().Add(-5 * time.Minute), ExpiresAt: time.Now().UTC().Add(-time.Minute),
	}
	setQuote(expiredQuote)
	// Even with the lock free, an existing key must win over the expired quote.
	replay, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: "ql-fresh", Now: time.Now().UTC(),
	})
	require.NoError(t, err, "an existing same-key order must replay even when the quote is expired: %v", err)
	require.True(t, replay.IdempotencyReplayed)
	require.Equal(t, ctrl.OrderID, replay.OrderID)
	require.Equal(t, ctrl.PayableUSDT, replay.PayableUSDT)
	require.Equal(t, ctrl.Status, replay.Status)
	o3, i3, s3, b3 := counts()
	require.Equal(t, [4]int{o2, i2, s2, b2}, [4]int{o3, i3, s3, b3}, "replay must not add rows")

	// And while another transaction holds the per-user lock, the same-key
	// replay still returns the stored order promptly (it never waits on the
	// lock and never re-prices against the expired quote).
	tx2, err := client.Tx(ctx)
	require.NoError(t, err)
	require.NoError(t, lockPaymentOrderUser(ctx, tx2.Client(), userID))
	done2 := make(chan outcome, 1)
	go func() {
		r, e := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
			UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: "ql-fresh", Now: time.Now().UTC(),
		})
		done2 <- outcome{r, e}
	}()
	select {
	case o := <-done2:
		require.NoError(t, o.err, "replay while the user lock is held must still return the stored order: %v", o.err)
		require.True(t, o.res.IdempotencyReplayed)
		require.Equal(t, ctrl.OrderID, o.res.OrderID)
		require.Equal(t, "10", o.res.PayableUSDT)
	case <-time.After(5 * time.Second):
		require.NoError(t, tx2.Rollback())
		t.Fatal("same-key replay blocked on the per-user lock")
	}
	require.NoError(t, tx2.Rollback())
	o4, i4, s4, b4 := counts()
	require.Equal(t, [4]int{o3, i3, s3, b3}, [4]int{o4, i4, s4, b4})

	// 4) A fresh quote on a new key after all that still works: same key with a
	//    valid quote and a new amount under a fresh key both succeed.
	setQuote(fresh)
	again, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: "ql-after", Now: time.Now().UTC(),
	})
	require.NoError(t, err)
	require.Equal(t, "10.01", again.PayableUSDT)
	o5, i5, s5, b5 := counts()
	require.Equal(t, [4]int{o4 + 1, i4 + 1, s4 + 1, b4 + 1}, [4]int{o5, i5, s5, b5})
	gc320EvidenceDump(t, db, ctx)
}

func gc320R04QuoteExpiryAcrossSlotWait(t *testing.T) {
	client, db, ctx := gc320Postgres(t)
	firstUser := gc320SeedUser(t, db, ctx)
	secondUser := gc320SeedUser(t, db, ctx)
	settings := gc320NativeSettings("binance", gc320BinanceAddress)
	cfg := &PaymentConfigService{entClient: client, settingRepo: &gc320SettingRepo{values: settings}}
	svc := &PaymentService{entClient: client, configService: cfg, userRepo: &gc320UserRepo{db: db}}
	quote := gc320QuoteFixture(time.Now(), "7")
	cfg.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) { return quote, nil }
	first, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: firstUser, Amount: 77, NetworkKey: "binance", IdempotencyKey: "slot-owner",
	})
	require.NoError(t, err)
	// An uncommitted allocation holds the unique-index key without appearing
	// in the other user's preliminary read of occupied amounts.
	lockTx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = lockTx.Rollback() })
	var blockerPID int
	require.NoError(t, lockTx.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&blockerPID))
	_, err = lockTx.ExecContext(ctx, `UPDATE usdt_amount_slots SET payable_raw_units=$1 WHERE order_id=$2`,
		"10000000000000000000", first.OrderID)
	require.NoError(t, err)

	quote.ExpiresAt = time.Now().Add(3 * time.Second)
	req := NativeUsdtCreateOrderRequest{UserID: secondUser, Amount: 70, NetworkKey: "binance", IdempotencyKey: "slot-wait"}
	done := make(chan error, 1)
	go func() {
		_, err := svc.CreateNativeUsdtOrder(ctx, req)
		done <- err
	}()
	require.Eventually(t, func() bool {
		var blocked bool
		err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity
			WHERE $1 = ANY(pg_blocking_pids(pid)) AND query LIKE 'INSERT INTO usdt_amount_slots%')`, blockerPID).Scan(&blocked)
		return err == nil && blocked
	}, 2*time.Second, 20*time.Millisecond, "the second user should reach the slot's unique-index lock")
	time.Sleep(time.Until(quote.ExpiresAt) + 20*time.Millisecond)
	require.NoError(t, lockTx.Rollback())
	select {
	case err := <-done:
		require.Equal(t, "NATIVE_USDT_QUOTE_EXPIRED", infraerrors.Reason(err))
	case <-time.After(5 * time.Second):
		t.Fatal("the blocked request did not return after the slot was unlocked")
	}
	for _, table := range []string{"payment_orders", "usdt_intents", "usdt_amount_slots", "usdt_idempotency_binds"} {
		var rows int
		require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&rows))
		require.Equal(t, 1, rows, "expired order must roll back in %s", table)
	}

	quote = gc320QuoteFixture(time.Now(), "7")
	retry, err := svc.CreateNativeUsdtOrder(ctx, req)
	require.NoError(t, err)
	require.False(t, retry.IdempotencyReplayed)
	require.Equal(t, "10", retry.PayableUSDT)
}

// R04 cross-check: the order created by native_usdt never calls an upstream
// provider (there is no EPUSDT provider wired into this test service) and the
// payment_orders row is marked native_usdt with a snapshot.
func gc320R03OrderRowShape(t *testing.T) {
	client, db, ctx := gc320Postgres(t)
	userID := gc320SeedUser(t, db, ctx)
	settings := gc320NativeSettings("binance", gc320BinanceAddress)
	repo := &gc320SettingRepo{values: settings}
	now := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	cfgSvc := &PaymentConfigService{entClient: client, settingRepo: repo}
	cfgSvc.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
		return gc320QuoteFixture(now, "7"), nil
	}
	svc := &PaymentService{entClient: client, configService: cfgSvc, userRepo: &gc320UserRepo{db: db}}
	res, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: "row-1", Now: now,
		ClientIP: "203.0.113.7", SrcHost: "ai.glorycode.best",
	})
	require.NoError(t, err)
	var paymentType, providerKey, status, outTradeNo string
	var paidAt *time.Time
	require.NoError(t, db.QueryRowContext(ctx, `SELECT payment_type, provider_key, status, out_trade_no, paid_at FROM payment_orders WHERE id=$1`, res.OrderID).
		Scan(&paymentType, &providerKey, &status, &outTradeNo, &paidAt))
	require.Equal(t, payment.TypeNativeUsdt, paymentType)
	require.Equal(t, payment.TypeNativeUsdt, providerKey)
	require.Equal(t, OrderStatusPending, status)
	require.Equal(t, res.OutTradeNo, outTradeNo)
	require.Nil(t, paidAt)
	require.Contains(t, os.Getenv("GC320_TEST_DATABASE_URL"), "postgres")
}

var _ = decimal.Zero

// R02: exact decimal quote, minimal-unit raw units, tail step and independent
// credit; 18-decimal raw units exceed int64; idempotent replay reuses one slot.
func TestGC320R02(t *testing.T) {
	t.Run("amounts_tail_credit", gc320R02Amounts)
	t.Run("replay_contract", gc320R02ReplayContract)
}

// R04: concurrent same-amount orders get distinct slots through the DB unique
// constraint; replay returns the same instruction.
func TestGC320R04(t *testing.T) {
	t.Run("concurrent_slots", gc320R04ConcurrentSlots)
	t.Run("two_instances", gc320R04TwoInstances)
	t.Run("pending_limit", gc320R04PendingLimit)
	t.Run("cross_path_limit", gc320R04CrossPathLimit)
	t.Run("quote_expiry_across_lock_wait", gc320R04QuoteExpiryAcrossLockWait)
	t.Run("quote_expiry_across_slot_wait", gc320R04QuoteExpiryAcrossSlotWait)
}

// R06: the frozen instruction is immutable after address/quote/network config
// changes.
func TestGC320R06(t *testing.T) {
	t.Run("snapshot_immutable", gc320R06Snapshot)
}
