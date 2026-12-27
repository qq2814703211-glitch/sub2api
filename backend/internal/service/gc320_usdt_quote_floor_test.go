//go:build integration

package service

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/payment"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/usdt"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

// GC320 hotfix 0.3.21: the live production quote cny_per_usdt=6.63 does not
// terminate (6.63 = 3*13*17). A 10 CNY order must floor to 1.508295... USDT at
// 18 decimals and 1.508295 at 6 decimals instead of returning INVALID_QUOTE,
// and the 6.63 CNY boundary must floor to exactly 1 USDT (never one raw unit
// short, which is what a truncated reciprocal or 16-digit division gives).
// Two same-amount orders then take distinct tail slots 0.0001 apart.
func gc320R11QuoteFloor6_63(t *testing.T) {
	now := time.Date(2026, 12, 27, 13, 52, 0, 0, time.UTC)

	t.Run("binance_18_decimals", func(t *testing.T) {
		client, db, ctx := gc320Postgres(t)
		userID := gc320SeedUser(t, db, ctx)
		settings := gc320NativeSettings("binance", gc320BinanceAddress)
		repo := &gc320SettingRepo{values: settings}
		cfgSvc := &PaymentConfigService{entClient: client, settingRepo: repo}
		cfgSvc.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
			return gc320QuoteFixture(now, "6.63"), nil
		}
		svc := &PaymentService{entClient: client, configService: cfgSvc, userRepo: &gc320UserRepo{db: db}}

		first, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
			UserID: userID, Amount: 10, NetworkKey: "binance", IdempotencyKey: "qf-10-1", Now: now,
		})
		require.NoError(t, err, "10 CNY against the live 6.63 quote must create an order, not INVALID_QUOTE")
		second, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
			UserID: userID, Amount: 10, NetworkKey: "binance", IdempotencyKey: "qf-10-2", Now: now,
		})
		require.NoError(t, err)
		// base raw floor(10*10^18/6.63) = 1508295625942684766; +1 step (0.0001)
		require.Equal(t, "1508395625942684766", first.PayableRawUnits)
		require.Equal(t, "1508495625942684766", second.PayableRawUnits)
		require.Equal(t, "1.508395625942684766", first.PayableUSDT)
		require.Equal(t, "1.508495625942684766", second.PayableUSDT)
		require.Equal(t, "10.00", first.CreditAmount)

		var baseRaw, payableRaw, payable string
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT s.base_raw_units::text, i.payable_raw_units::text, i.payable_amount::text
			   FROM usdt_intents i JOIN usdt_amount_slots s ON s.order_id = i.order_id WHERE i.order_id=$1`,
			first.OrderID).Scan(&baseRaw, &payableRaw, &payable))
		require.Equal(t, "1508295625942684766", baseRaw)
		require.Equal(t, "1508395625942684766", payableRaw)
		require.True(t, decimal.RequireFromString(payable).Equal(decimal.RequireFromString("1.508395625942684766")), "payable=%s", payable)

		// 6.63 CNY is exactly 1 USDT: the floored base must be 10^18, not
		// 999999999999999956 (the truncated-reciprocal result).
		boundary, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
			UserID: userID, Amount: 6.63, NetworkKey: "binance", IdempotencyKey: "qf-663-1", Now: now,
		})
		require.NoError(t, err)
		require.Equal(t, "1.0001", boundary.PayableUSDT)
		require.Equal(t, "1000100000000000000", boundary.PayableRawUnits)
		var boundaryBase string
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT base_raw_units::text FROM usdt_amount_slots WHERE order_id=$1`, boundary.OrderID).Scan(&boundaryBase))
		require.Equal(t, "1000000000000000000", boundaryBase, "6.63 CNY must floor to exactly 1 USDT, never 1 unit less")
	})

	t.Run("solana_6_decimals", func(t *testing.T) {
		client, db, ctx := gc320Postgres(t)
		userID := gc320SeedUser(t, db, ctx)
		settings := gc320NativeSettings("solana", "Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB")
		repo := &gc320SettingRepo{values: settings}
		cfgSvc := &PaymentConfigService{entClient: client, settingRepo: repo}
		cfgSvc.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
			return gc320QuoteFixture(now, "6.63"), nil
		}
		svc := &PaymentService{entClient: client, configService: cfgSvc, userRepo: &gc320UserRepo{db: db}}

		first, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
			UserID: userID, Amount: 10, NetworkKey: "solana", IdempotencyKey: "s-10-1", Now: now,
		})
		require.NoError(t, err)
		second, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
			UserID: userID, Amount: 10, NetworkKey: "solana", IdempotencyKey: "s-10-2", Now: now,
		})
		require.NoError(t, err)
		// floor(10*10^6/6.63) = 1508295; step at 6 decimals is 100 raw.
		require.Equal(t, "1508395", first.PayableRawUnits)
		require.Equal(t, "1508495", second.PayableRawUnits)
		require.Equal(t, "1.508395", first.PayableUSDT)
		require.Equal(t, "1.508495", second.PayableUSDT)

		boundary, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
			UserID: userID, Amount: 6.63, NetworkKey: "solana", IdempotencyKey: "s-663-1", Now: now,
		})
		require.NoError(t, err)
		require.Equal(t, "1000100", boundary.PayableRawUnits)
		require.Equal(t, "1.0001", boundary.PayableUSDT)
	})
}

func gc320R11FloorZeroIsInvalidAmount(t *testing.T) {
	now := time.Date(2026, 12, 27, 13, 52, 0, 0, time.UTC)
	input := nativeUsdtAmountInput{
		Currency: "CNY", BaseAmountFiat: "0.01", PayAmountFiat: "0.01",
		CreditBaseAmount: "0.01", ExpectedCredit: "0.01",
		CNYPerUSDT: "6.63", Step: "0.0001", MaxTailSteps: 100, AssetDecimals: 6,
		QuoteSource: "binance-p2p", QuoteTradeType: "BUY",
		QuoteFetchedAt: now.Add(-10 * time.Second).Format(time.RFC3339Nano),
		QuoteExpiresAt: now.Add(50 * time.Second).Format(time.RFC3339Nano),
	}
	out, err := calculateNativeUsdtAmounts(input)
	require.NoError(t, err, "0.01 CNY floors to 1508 raw and stays valid")
	require.Equal(t, "1508", out.BaseRawUnits)

	for _, tc := range []struct {
		decimals     int
		oneUnitQuote string
		zeroQuote    string
	}{
		{decimals: 6, oneUnitQuote: "10000", zeroQuote: "10000.01"},
		{decimals: 18, oneUnitQuote: "10000000000000000", zeroQuote: "10000000000000000.01"},
	} {
		input.AssetDecimals = tc.decimals
		input.CNYPerUSDT = tc.oneUnitQuote
		one, err := calculateNativeUsdtAmounts(input)
		require.NoError(t, err)
		require.Equal(t, "1", one.BaseRawUnits)

		input.CNYPerUSDT = tc.zeroQuote
		zero, err := calculateNativeUsdtAmounts(input)
		require.Nil(t, zero)
		require.Equal(t, "INVALID_AMOUNT", infraerrors.Reason(err))
	}
}

func TestNativeUsdtWholePayablePreservesIntegerZeros(t *testing.T) {
	for _, tc := range []struct {
		network    string
		baseRaw    string
		payableRaw string
	}{
		{network: "binance", baseRaw: "9000000000000000000", payableRaw: "10000000000000000000"},
		{network: "ethereum", baseRaw: "9000000", payableRaw: "10000000"},
	} {
		t.Run(tc.network, func(t *testing.T) {
			client, db, ctx := gc320Postgres(t)
			gc320ApplyExtraMigrations(t, db, ctx)
			userID := gc320SeedUser(t, db, ctx)
			settings := gc320NativeSettings(tc.network, gc320BinanceAddress)
			settings[SettingNativeUsdtStep] = "1"
			svc, cfg, _ := gc320CreditService(t, client, db, settings)
			cfg.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
				return gc320QuoteFixture(time.Now(), "6.63"), nil
			}
			req := CreateOrderRequest{
				UserID: userID, Amount: 59.67, PaymentType: payment.TypeNativeUsdt,
				RequestedNetwork: tc.network, IdempotencyKey: "whole-payable",
			}
			created, err := svc.CreateOrder(ctx, req)
			require.NoError(t, err)
			require.Equal(t, "10", created.NativeUsdt.PayableUSDT)
			require.Equal(t, tc.payableRaw, created.NativeUsdt.PayableRawUnits)
			require.Equal(t, "59.67", created.NativeUsdt.CreditAmount)
			slot, err := getNativeUsdtSlotByOrder(ctx, client, created.OrderID)
			require.NoError(t, err)
			require.Equal(t, tc.baseRaw, slot.BaseRawUnits)
			require.Equal(t, 1, slot.SlotOffset)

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

func TestGC320R11(t *testing.T) {
	t.Run("quote_floor_6_63", gc320R11QuoteFloor6_63)
	t.Run("floor_zero_invalid_amount", gc320R11FloorZeroIsInvalidAmount)
}
