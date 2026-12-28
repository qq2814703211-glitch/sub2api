//go:build integration

package service

import (
	"context"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/payment"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/usdt"
	"github.com/stretchr/testify/require"
)

// A 6.63 CNY/USDT quote has a repeating reciprocal. The payable amount
// stays at cent precision on every network while the raw units scale with
// the token's on-chain precision.
func gc320R11QuoteRound6_63(t *testing.T) {
	now := time.Date(2026, 12, 27, 13, 52, 0, 0, time.UTC)
	for _, tc := range []struct {
		network, address                 string
		firstRaw, secondRaw, boundaryRaw string
	}{
		{"binance", gc320BinanceAddress, "1510000000000000000", "1520000000000000000", "1000000000000000000"},
		{"polygon", gc320PolygonAddress, "1510000", "1520000", "1000000"},
		{"tron", "0x411111111111111111111111111111111111111111", "1510000", "1520000", "1000000"},
		{"solana", gc320SolanaAddress, "1510000", "1520000", "1000000"},
	} {
		t.Run(tc.network, func(t *testing.T) {
			client, db, ctx := gc320Postgres(t)
			userID := gc320SeedUser(t, db, ctx)
			settings := gc320NativeSettings(tc.network, tc.address)
			cfgSvc := &PaymentConfigService{entClient: client, settingRepo: &gc320SettingRepo{values: settings}}
			cfgSvc.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
				return gc320QuoteFixture(now, "6.63"), nil
			}
			svc := &PaymentService{entClient: client, configService: cfgSvc, userRepo: &gc320UserRepo{db: db}}
			create := func(fiat float64, key string) *NativeUsdtOrderResult {
				t.Helper()
				order, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
					UserID: userID, Amount: fiat, NetworkKey: tc.network, IdempotencyKey: key, Now: now,
				})
				require.NoError(t, err)
				return order
			}
			first := create(10, "round-first")
			require.Equal(t, "1.51", first.PayableUSDT)
			require.Equal(t, tc.firstRaw, first.PayableRawUnits)
			require.Equal(t, "10.00", first.CreditAmount)
			// 10.01 CNY is a different fiat amount that rounds to the same
			// USDT amount. Collision detection applies to the raw payable.
			second := create(10.01, "round-second")
			require.Equal(t, "1.52", second.PayableUSDT)
			require.Equal(t, tc.secondRaw, second.PayableRawUnits)
			require.Equal(t, "10.01", second.CreditAmount)
			require.Equal(t, "1.51", create(10, "round-first").PayableUSDT)

			var baseRaw, payableRaw, payable string
			require.NoError(t, db.QueryRowContext(ctx,
				`SELECT s.base_raw_units::text, i.payable_raw_units::text, i.payable_amount::text
				   FROM usdt_intents i JOIN usdt_amount_slots s ON s.order_id = i.order_id WHERE i.order_id=$1`,
				second.OrderID).Scan(&baseRaw, &payableRaw, &payable))
			require.Equal(t, tc.firstRaw, baseRaw)
			require.Equal(t, tc.secondRaw, payableRaw)
			require.Equal(t, "1.52", trimDecimalPadding(payable))

			boundary := create(6.63, "round-exact")
			require.Equal(t, "1", boundary.PayableUSDT)
			require.Equal(t, tc.boundaryRaw, boundary.PayableRawUnits)
		})
	}
}

func gc320R11RoundingBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, fiat, cnyPerUsdt, usdtPerCny, want string
	}{
		{"below_minimum", "0.01", "1.01", "", ""},
		{"exact_minimum", "0.01", "1", "", "0.01"},
		{"less_than_half", "2.01", "2.0001", "", "1"},
		{"exact_half", "2.01", "2", "", "1.01"},
		{"inverse_exact_half", "2.01", "", "0.5", "1.01"},
		{"negative_quote", "2.01", "-2", "", ""},
		{"over_storage_range", "10", "0.00000000000000000001", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := nativeUsdtAmountInput{
				Currency: "CNY", PayAmountFiat: tc.fiat, CreditBaseAmount: "1.00", ExpectedCredit: "1.00",
				CNYPerUSDT: tc.cnyPerUsdt, USDTPerCNY: tc.usdtPerCny, AssetDecimals: 18, QuoteSource: "binance-p2p",
			}
			got, err := calculateNativeUsdtAmounts(input)
			if tc.want == "" {
				require.Nil(t, got)
				wantReason := "INVALID_AMOUNT"
				if tc.name == "negative_quote" {
					wantReason = "INVALID_QUOTE"
				}
				require.Equal(t, wantReason, infraerrors.Reason(err))
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got.BaseUSDT)
		})
	}
}

func gc320R11SolanaRawRange(t *testing.T) {
	client, db, ctx := gc320Postgres(t)
	userID := gc320SeedUser(t, db, ctx)
	settings := gc320NativeSettings("solana", gc320SolanaAddress)
	cfg := &PaymentConfigService{entClient: client, settingRepo: &gc320SettingRepo{values: settings}}
	cfg.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
		return gc320QuoteFixture(time.Now(), "1"), nil
	}
	svc := &PaymentService{entClient: client, configService: cfg, userRepo: &gc320UserRepo{db: db}}
	req := NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 18446744073709.55, NetworkKey: "solana", IdempotencyKey: "sol-max",
	}
	last, err := svc.CreateNativeUsdtOrder(ctx, req)
	require.NoError(t, err)
	require.Equal(t, "18446744073709550000", last.PayableRawUnits)
	req.IdempotencyKey = "sol-tail-overflow"
	_, err = svc.CreateNativeUsdtOrder(ctx, req)
	require.Equal(t, "NATIVE_USDT_SLOTS_EXHAUSTED", infraerrors.Reason(err))
	req.Amount = 18446744073709.56
	_, err = svc.CreateNativeUsdtOrder(ctx, req)
	require.Equal(t, "INVALID_AMOUNT", infraerrors.Reason(err))
	var orders int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM payment_orders`).Scan(&orders))
	require.Equal(t, 1, orders)
}

func TestNativeUsdtWholePayablePreservesIntegerZeros(t *testing.T) {
	for _, tc := range []struct {
		network    string
		baseRaw    string
		payableRaw string
	}{
		{network: "binance", baseRaw: "10000000000000000000", payableRaw: "10000000000000000000"},
		{network: "ethereum", baseRaw: "10000000", payableRaw: "10000000"},
	} {
		t.Run(tc.network, func(t *testing.T) {
			client, db, ctx := gc320Postgres(t)
			gc320ApplyExtraMigrations(t, db, ctx)
			userID := gc320SeedUser(t, db, ctx)
			settings := gc320NativeSettings(tc.network, gc320BinanceAddress)
			svc, cfg, _ := gc320CreditService(t, client, db, settings)
			cfg.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
				return gc320QuoteFixture(time.Now(), "6.63"), nil
			}
			req := CreateOrderRequest{
				UserID: userID, Amount: 66.30, PaymentType: payment.TypeNativeUsdt,
				RequestedNetwork: tc.network, IdempotencyKey: "whole-payable",
			}
			created, err := svc.CreateOrder(ctx, req)
			require.NoError(t, err)
			require.Equal(t, "10", created.NativeUsdt.PayableUSDT)
			require.Equal(t, tc.payableRaw, created.NativeUsdt.PayableRawUnits)
			require.Equal(t, "66.30", created.NativeUsdt.CreditAmount)
			slot, err := getNativeUsdtSlotByOrder(ctx, client, created.OrderID)
			require.NoError(t, err)
			require.Equal(t, tc.baseRaw, slot.BaseRawUnits)
			require.Zero(t, slot.SlotOffset)

			var stored string
			readStored := func() {
				t.Helper()
				require.NoError(t, db.QueryRowContext(ctx,
					`SELECT payable_amount::text FROM usdt_intents WHERE order_id=$1`, created.OrderID).Scan(&stored))
			}
			readStored()
			require.Equal(t, "10", trimDecimalPadding(stored))
			// Recreate the old amount column while keeping the frozen raw amount.
			_, err = db.ExecContext(ctx, `UPDATE usdt_intents SET payable_amount=1 WHERE order_id=$1`, created.OrderID)
			require.NoError(t, err)
			cfg.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
				t.Fatal("reading or replaying a frozen order must not fetch a quote")
				return nil, nil
			}

			view, _, _, err := svc.NativeUsdtOrderViewForOrder(ctx, created.OrderID)
			require.NoError(t, err)
			require.Equal(t, "10", view.PayableUSDT)
			require.Equal(t, tc.payableRaw, view.PayableRawUnits)
			replayed, err := svc.CreateOrder(ctx, req)
			require.NoError(t, err)
			require.Equal(t, created.OrderID, replayed.OrderID)
			require.True(t, replayed.NativeUsdt.IdempotencyReplayed)
			require.Equal(t, "10", replayed.NativeUsdt.PayableUSDT)
			require.Equal(t, tc.payableRaw, replayed.NativeUsdt.PayableRawUnits)
			evidence, err := svc.NativeUsdtOrderEvidence(ctx, created.OrderID)
			require.NoError(t, err)
			require.Equal(t, "10", evidence.PayableUSDT)
			require.Equal(t, tc.payableRaw, evidence.PayableRawUnits)
			readStored()
			require.Equal(t, "1", trimDecimalPadding(stored))

			intent, err := svc.GetNativeUsdtIntent(ctx, created.OrderID)
			require.NoError(t, err)
			obs := usdt.Observation{
				NetworkKey: intent.NetworkKey, ChainIdentity: intent.ChainIdentity,
				AssetContract: intent.AssetContract, AssetDecimals: intent.AssetDecimals,
				ToAddress: intent.ReceiveAddressCanonical, TxHash: "0x" + strings.Repeat("c", 64), EventIndex: 1,
				BlockTime: intent.CreatedAt.Truncate(time.Second).Add(time.Second),
				AmountRaw: gc320MustBig(t, trimIntegerPadding(slot.SlotStep)), Finality: usdt.FinalityFinal,
				Confirmations: uint64(intent.RequiredConfirmations), Source: usdt.SourceScan,
			}
			underpaid, err := svc.claimAndCreditNativeUsdtTransaction(ctx, intent, []usdt.Observation{obs}, nil, false)
			require.NoError(t, err)
			require.Equal(t, usdt.ReasonUnderAmount, underpaid.Reason)
			require.False(t, underpaid.Credited)

			obs.AmountRaw = gc320MustBig(t, tc.payableRaw)
			scan := &NativeUsdtScanResult{}
			require.NoError(t, svc.processNativeUsdtObservations(ctx, []usdt.Observation{obs}, scan))
			require.Equal(t, 1, scan.Credits)
			verified, err := svc.VerifyNativeUsdtTx(ctx, userID, created.OrderID, obs.TxHash)
			require.NoError(t, err)
			require.True(t, verified.AlreadyCredited)
			require.Equal(t, "10", verified.PayableUSDT)
		})
	}
}

func TestNativeUsdtFrozenPrecisionAndLegacySlotConflict(t *testing.T) {
	client, db, ctx := gc320Postgres(t)
	gc320ApplyExtraMigrations(t, db, ctx)
	userID := gc320SeedUser(t, db, ctx)
	settings := gc320NativeSettings("binance", gc320BinanceAddress)
	svc, cfg, _ := gc320CreditService(t, client, db, settings)
	cfg.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
		return gc320QuoteFixture(time.Now(), "6.63"), nil
	}
	req := CreateOrderRequest{
		UserID: userID, Amount: 10, PaymentType: payment.TypeNativeUsdt,
		RequestedNetwork: "binance", IdempotencyKey: "legacy-bsc",
	}
	legacy, err := svc.CreateOrder(ctx, req)
	require.NoError(t, err)
	const legacyRaw = "1508395625942684766"
	const legacyUSDT = "1.508395625942684766"
	// Recreate the former base and 0.0001 tail at the precision frozen in
	// a BSC instruction created before cent-based pricing.
	_, err = db.ExecContext(ctx, `UPDATE usdt_intents SET payable_amount=$1, payable_raw_units=$2 WHERE order_id=$3`,
		legacyUSDT, legacyRaw, legacy.OrderID)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE usdt_amount_slots SET payable_raw_units=$1, base_raw_units=$2,
		slot_step=$3, slot_offset=1 WHERE order_id=$4`, legacyRaw, "1508295625942684766", "100000000000000", legacy.OrderID)
	require.NoError(t, err)

	// A legacy slot could also land on a cent exactly. Skip it even after
	// the cooldown ends if that older order could still cause ambiguity.
	centReq := req
	centReq.IdempotencyKey = "legacy-exact-cent"
	cent, err := svc.CreateOrder(ctx, centReq)
	require.NoError(t, err)
	require.Equal(t, "1.51", cent.NativeUsdt.PayableUSDT)
	_, err = db.ExecContext(ctx, `UPDATE usdt_amount_slots SET base_raw_units=$1, slot_step=$2, slot_offset=1
		WHERE order_id=$3`, "1509900000000000000", "100000000000000", cent.OrderID)
	require.NoError(t, err)
	_, err = svc.CancelOrder(ctx, cent.OrderID, userID)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE usdt_amount_slots SET status='released' WHERE order_id=$1`, cent.OrderID)
	require.NoError(t, err)
	newReq := req
	newReq.IdempotencyKey = "new-bsc"
	newOrder, err := svc.CreateOrder(ctx, newReq)
	require.NoError(t, err)
	require.Equal(t, "1.52", newOrder.NativeUsdt.PayableUSDT)
	// An expired, unresolved order blocks allocation in the same way.
	_, err = db.ExecContext(ctx, `UPDATE payment_orders SET status='EXPIRED' WHERE id=$1`, cent.OrderID)
	require.NoError(t, err)
	newReq.IdempotencyKey = "new-bsc-after-expired"
	nextOrder, err := svc.CreateOrder(ctx, newReq)
	require.NoError(t, err)
	require.Equal(t, "1.53", nextOrder.NativeUsdt.PayableUSDT)

	cfg.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
		t.Fatal("replaying the legacy instruction must not fetch a quote")
		return nil, nil
	}
	retry, err := svc.CreateOrder(ctx, req)
	require.NoError(t, err)
	require.True(t, retry.NativeUsdt.IdempotencyReplayed)
	require.Equal(t, legacy.OrderID, retry.OrderID)
	require.Equal(t, legacyUSDT, retry.NativeUsdt.PayableUSDT)
	require.Equal(t, legacyRaw, retry.NativeUsdt.PayableRawUnits)
	view, _, _, err := svc.NativeUsdtOrderViewForOrder(ctx, legacy.OrderID)
	require.NoError(t, err)
	require.Equal(t, legacyUSDT, view.PayableUSDT)

	intent, err := svc.GetNativeUsdtIntent(ctx, legacy.OrderID)
	require.NoError(t, err)
	exactRaw := gc320MustBig(t, legacyRaw)
	obs := usdt.Observation{
		NetworkKey: intent.NetworkKey, ChainIdentity: intent.ChainIdentity,
		AssetContract: intent.AssetContract, AssetDecimals: intent.AssetDecimals,
		ToAddress: intent.ReceiveAddressCanonical, TxHash: "0x" + strings.Repeat("d", 64), EventIndex: 1,
		BlockTime: intent.CreatedAt.Truncate(time.Second).Add(time.Second),
		AmountRaw: new(big.Int).Sub(exactRaw, big.NewInt(1)), Finality: usdt.FinalityFinal,
		Confirmations: uint64(intent.RequiredConfirmations), Source: usdt.SourceScan,
	}
	underpaid, err := svc.claimAndCreditNativeUsdtTransaction(ctx, intent, []usdt.Observation{obs}, nil, false)
	require.NoError(t, err)
	require.Equal(t, usdt.ReasonUnderAmount, underpaid.Reason)
	require.False(t, underpaid.Credited)
	obs.AmountRaw = exactRaw
	scan := &NativeUsdtScanResult{}
	require.NoError(t, svc.processNativeUsdtObservations(ctx, []usdt.Observation{obs}, scan))
	require.Equal(t, 1, scan.Credits)
	verified, err := svc.VerifyNativeUsdtTx(ctx, userID, legacy.OrderID, obs.TxHash)
	require.NoError(t, err)
	require.True(t, verified.AlreadyCredited)
	require.Equal(t, legacyUSDT, verified.PayableUSDT)
}

func TestGC320R11(t *testing.T) {
	t.Run("quote_round_6_63", gc320R11QuoteRound6_63)
	t.Run("rounding_boundaries", gc320R11RoundingBoundaries)
	t.Run("solana_raw_range", gc320R11SolanaRawRange)
}
