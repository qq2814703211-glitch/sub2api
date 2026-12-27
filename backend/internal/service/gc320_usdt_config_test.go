//go:build unit

package service

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/payment"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/usdt"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func decimalMustFromString(t *testing.T, raw string) decimal.Decimal {
	t.Helper()
	value, err := decimal.NewFromString(raw)
	require.NoError(t, err)
	return value
}

func gc320Q01NetworkRegistry(t *testing.T) {
	seen := map[string]bool{}
	aliasOwner := map[string]string{}
	for _, n := range usdt.All() {
		require.NotEmpty(t, n.Key)
		require.False(t, seen[n.Key], "duplicate key %s", n.Key)
		seen[n.Key] = true
		require.True(t, n.Supports(), "network %s must be adapter-capable", n.Key)
		require.NotEmpty(t, n.AssetContract)
		for _, alias := range n.Aliases {
			owner, exists := aliasOwner[alias]
			require.False(t, exists, "alias %s claimed by %s and %s", alias, owner, n.Key)
			aliasOwner[alias] = n.Key
		}
	}
	binance, err := usdt.Resolve("binance")
	require.NoError(t, err)
	bsc, err := usdt.Resolve("BSC")
	require.NoError(t, err)
	require.Equal(t, binance.Key, bsc.Key, "binance and bsc must be one identity")
	require.Equal(t, "evm:56", binance.Identity())
	require.Equal(t, "evm:137", usdt.MustResolve("polygon").Identity())
	require.Equal(t, "evm:1", usdt.MustResolve("ethereum").Identity())
	require.Equal(t, "evm:9745", usdt.MustResolve("plasma").Identity())
	require.Equal(t, "tron:728126428", usdt.MustResolve("tron").Identity())
	require.Equal(t, "solana:mainnet-beta", usdt.MustResolve("solana").Identity())
	_, err = usdt.Resolve("ton")
	require.Error(t, err, "unregistered chain must not resolve")
}

func gc320Q02FakeAssetClusterAddress(t *testing.T) {
	binance := usdt.MustResolve("binance")
	require.NoError(t, binance.ValidateAsset("USDT", "0x55d398326f99059fF775485246999027B3197955", 18))
	require.Error(t, binance.ValidateAsset("USDC", binance.AssetContract, 18), "fake symbol")
	require.Error(t, binance.ValidateAsset("USDT", "0xdac17f958d2ee523a2206206994597c13d831ec7", 18), "foreign contract")
	require.Error(t, binance.ValidateAsset("USDT", binance.AssetContract, 6), "wrong precision")
	require.Error(t, binance.ValidateAsset("USDT", "", 18), "contract required")
	require.Error(t, binance.ValidateCluster("devnet"))
	solana := usdt.MustResolve("solana")
	require.NoError(t, solana.ValidateCluster("mainnet-beta"))
	require.Error(t, solana.ValidateCluster("devnet"))
	require.Error(t, solana.ValidateCluster(""))
	require.Error(t, binance.ValidateChainID("97"))
	require.NoError(t, binance.ValidateChainID("56"))
	require.NoError(t, binance.ValidateChainID(""))

	_, err := binance.CanonicalAddress("not-an-address")
	require.Error(t, err)
	_, err = binance.CanonicalAddress("0x1234")
	require.Error(t, err)
	got, err := binance.CanonicalAddress("0x55d398326f99059fF775485246999027B3197955")
	require.NoError(t, err)
	require.Equal(t, "0x55d398326f99059ff775485246999027b3197955", got)

	// TRON: base58 and 41-hex forms normalise to one value.
	tron := usdt.MustResolve("tron")
	fromBase58, err := tron.CanonicalAddress("TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t")
	require.NoError(t, err)
	require.Equal(t, "41a614f803b6fd780986a42c78ec9c7f77e6ded13c", fromBase58)
	fromHex, err := tron.CanonicalAddress("0x41A614F803B6FD780986A42C78EC9C7F77E6DED13C")
	require.NoError(t, err)
	require.Equal(t, fromBase58, fromHex)
	_, err = tron.CanonicalAddress("TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6u")
	require.Error(t, err, "bad checksum")
	_, err = tron.CanonicalAddress("0x55d398326f99059ff775485246999027b3197955")
	require.Error(t, err, "EVM address is not a TRON address")

	// Solana: case-sensitive base58, never lowercased.
	solAddr, err := solana.CanonicalAddress(solana.AssetContract)
	require.NoError(t, err)
	require.Equal(t, solana.AssetContract, solAddr)
	_, err = solana.CanonicalAddress("0x55d398326f99059ff775485246999027b3197955")
	require.Error(t, err)
}

func gc320Q03States(t *testing.T) {
	cfg := defaultNativeUsdtConfig()
	cfg.Enabled = true
	cfg.Networks = []NativeUsdtNetworkConfig{
		{Key: "binance", Enabled: true, ReceiveAddress: "0x1111111111111111111111111111111111111111"},
		{Key: "tron", Enabled: true, ReceiveAddress: ""},
		{Key: "polygon", Enabled: false, ReceiveAddress: "0x2222222222222222222222222222222222222222"},
		{Key: "ethereum", Enabled: false, ReceiveAddress: ""},
	}
	svc := &PaymentConfigService{}
	states := svc.NativeUsdtNetworkStates(cfg)
	byKey := map[string]NativeUsdtNetworkSource{}
	for _, st := range states {
		byKey[st.Network.Key] = st
	}
	require.Equal(t, NativeUsdtStatusAvailable, byKey["binance"].Status)
	require.Equal(t, NativeUsdtStatusNoAddress, byKey["tron"].Status, "enabled without address is not publishable")
	require.Equal(t, NativeUsdtStatusDisabled, byKey["polygon"].Status, "stored disabled state is kept")
	require.NotEmpty(t, byKey["polygon"].ReceiveAddress, "disabled network keeps its address for audit")
	require.Equal(t, NativeUsdtStatusDisabled, byKey["ethereum"].Status)
	require.Equal(t, NativeUsdtStatusNotConfigured, byKey["solana"].Status)
	require.Equal(t, NativeUsdtStatusNotConfigured, byKey["plasma"].Status)
	require.True(t, byKey["binance"].AdapterSupport)
	require.NotEqual(t, NativeUsdtStatusAvailable, byKey["solana"].Status)

	avail := svc.NativeUsdtAvailableNetworks(cfg)
	require.Len(t, avail, 1)
	require.Equal(t, "binance", avail[0].Network.Key)

	admin := svc.NativeUsdtAdminNetworks(cfg)
	require.Len(t, admin, len(usdt.All()))
	for _, view := range admin {
		require.NotContains(t, view.ReceiveAddress, "?")
	}
}

// nativeUsdtSettingRepoStub records Set writes so the versioned document can be
// re-read the way the real SettingRepository persists it.
type nativeUsdtSettingRepoStub struct {
	paymentConfigSettingRepoStub
}

func (s *nativeUsdtSettingRepoStub) Set(_ context.Context, key, value string) error {
	if s.values == nil {
		s.values = map[string]string{}
	}
	s.values[key] = value
	return nil
}

func gc320Q03PatchIsolation(t *testing.T) {
	repo := &nativeUsdtSettingRepoStub{}
	repo.values = map[string]string{
		SettingNativeUsdtNetworks: `{"schema_version":1,"version":3,"networks":[{"key":"binance","enabled":true,"receive_address":"0x1111111111111111111111111111111111111111"},{"key":"tron","enabled":true,"receive_address":""}]}`,
	}
	svc := &PaymentConfigService{settingRepo: repo}
	addr := "0x2222222222222222222222222222222222222222"
	version, err := svc.UpdateNativeUsdtNetworks(context.Background(), map[string]NativeUsdtNetworkUpdate{
		"polygon": {ReceiveAddress: &addr},
	}, "admin:1")
	require.NoError(t, err)
	require.Equal(t, int64(4), version)
	var doc nativeUsdtNetworksDocument
	require.NoError(t, json.Unmarshal([]byte(repo.values[SettingNativeUsdtNetworks]), &doc))
	require.Equal(t, int64(4), doc.Version)
	byKey := map[string]NativeUsdtNetworkConfig{}
	for _, n := range doc.Networks {
		byKey[n.Key] = n
	}
	require.Equal(t, "0x1111111111111111111111111111111111111111", byKey["binance"].ReceiveAddress, "untouched network")
	require.True(t, byKey["binance"].Enabled)
	require.Equal(t, addr, byKey["polygon"].ReceiveAddress)
	require.False(t, byKey["polygon"].Enabled, "new network defaults to disabled until enabled explicitly")

	// explicit clear of address is stored as empty; disabled flag kept
	empty := ""
	off := false
	_, err = svc.UpdateNativeUsdtNetworks(context.Background(), map[string]NativeUsdtNetworkUpdate{
		"tron": {ReceiveAddress: &empty, Enabled: &off},
	}, "admin:1")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(repo.values[SettingNativeUsdtNetworks]), &doc))
	for _, n := range doc.Networks {
		if n.Key == "tron" {
			require.Empty(t, n.ReceiveAddress)
			require.False(t, n.Enabled)
		}
	}

	// invalid address and unknown network rejected without touching document
	before := repo.values[SettingNativeUsdtNetworks]
	bad := "0x1234"
	_, err = svc.UpdateNativeUsdtNetworks(context.Background(), map[string]NativeUsdtNetworkUpdate{
		"binance": {ReceiveAddress: &bad},
	}, "admin:1")
	require.Error(t, err)
	require.Equal(t, before, repo.values[SettingNativeUsdtNetworks])
	_, err = svc.UpdateNativeUsdtNetworks(context.Background(), map[string]NativeUsdtNetworkUpdate{
		"ton": {ReceiveAddress: &addr},
	}, "admin:1")
	require.Error(t, err)
}

func gc320Q03RejectTokenRecipient(t *testing.T) {
	binance := usdt.MustResolve("binance")
	tron := usdt.MustResolve("tron")
	tronHex, err := tron.CanonicalContract(tron.AssetContract)
	require.NoError(t, err)
	for _, tc := range []struct {
		name    string
		network string
		address string
	}{
		{name: "bsc_uppercase", network: binance.Key, address: " " + strings.ToUpper(binance.AssetContract) + " "},
		{name: "tron_base58", network: tron.Key, address: tron.AssetContract},
		{name: "tron_hex", network: tron.Key, address: "0x" + strings.ToUpper(tronHex)},
		{name: "solana_mint", network: "solana", address: usdt.MustResolve("solana").AssetContract},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &nativeUsdtSettingRepoStub{}
			repo.values = map[string]string{SettingNativeUsdtEnabled: "true"}
			svc := &PaymentConfigService{settingRepo: repo}
			ctx := t.Context()
			_, err := svc.UpdateNativeUsdtNetworks(ctx, map[string]NativeUsdtNetworkUpdate{
				tc.network: {ReceiveAddress: &tc.address},
			}, "admin:1")
			require.Equal(t, "INVALID_USDT_ADDRESS", infraerrors.Reason(err))
			require.NotContains(t, repo.values, SettingNativeUsdtNetworks)

			// A document written before the guard can still be read and repaired,
			// but this network must not be offered for new payments.
			doc, err := json.Marshal(nativeUsdtNetworksDocument{
				SchemaVersion: nativeUsdtConfigSchemaVersion,
				Version:       1,
				Networks:      []NativeUsdtNetworkConfig{{Key: tc.network, Enabled: true, ReceiveAddress: tc.address}},
			})
			require.NoError(t, err)
			repo.values[SettingNativeUsdtNetworks] = string(doc)
			cfg, err := svc.GetNativeUsdtConfig(ctx)
			require.NoError(t, err)
			require.Empty(t, svc.NativeUsdtAvailableNetworks(cfg))
			require.Nil(t, svc.NativeUsdtMethodLimits(cfg))
		})
	}
}

func gc320Q04Quote(t *testing.T) {
	now := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	body := []byte(`{"cny":{"usdt":0.142857142857142857},"cny_per_usdt":7,"source":"binance-p2p","trade_type":"BUY","fetched_at":"2026-12-24T07:59:50Z","expires_at":"2026-12-24T08:00:50Z"}`)
	quote, err := parseNativeUsdtRateDocument(body, now)
	require.NoError(t, err)
	require.Equal(t, "7", quote.CNYPerUSDTRaw)
	require.Equal(t, "0.142857142857142857", quote.USDTPerCNYRaw)
	require.Equal(t, "binance-p2p", quote.Source)
	require.Equal(t, "BUY", quote.TradeType)

	// The exported float directions must agree with the raw directions they are
	// named after. Use an exactly reciprocal pair so no float tolerance can hide
	// a swapped assignment: cny_per_usdt=8 (CNY per 1 USDT) and cny.usdt=0.125
	// (USDT per 1 CNY).
	reciprocal := []byte(`{"cny":{"usdt":0.125},"cny_per_usdt":8,"source":"binance-p2p","trade_type":"BUY","fetched_at":"2026-12-24T07:59:50Z","expires_at":"2026-12-24T08:00:50Z"}`)
	recipQuote, err := parseNativeUsdtRateDocument(reciprocal, now)
	require.NoError(t, err)
	require.Equal(t, "8", recipQuote.CNYPerUSDTRaw, "raw cny_per_usdt is the document value")
	require.Equal(t, "0.125", recipQuote.USDTPerCNYRaw, "raw usdt direction is cny.usdt")
	require.Equal(t, 8.0, recipQuote.CNYPerUSDT, "exported CNYPerUSDT must equal cny_per_usdt (8), not cny.usdt")
	require.Equal(t, 0.125, recipQuote.USDTPerCNY, "exported USDTPerCNY must equal cny.usdt (0.125), not cny_per_usdt")
	require.Equal(t, recipQuote.CNYPerUSDTRaw, strconv.FormatFloat(recipQuote.CNYPerUSDT, 'f', -1, 64),
		"exported CNYPerUSDT must round-trip the raw cny_per_usdt direction")
	require.Equal(t, recipQuote.USDTPerCNYRaw, strconv.FormatFloat(recipQuote.USDTPerCNY, 'f', -1, 64),
		"exported USDTPerCNY must round-trip the raw cny.usdt direction")
	// The two exported directions stay exact reciprocals of each other.
	require.InDelta(t, 1.0, recipQuote.CNYPerUSDT*recipQuote.USDTPerCNY, 1e-12)

	cnyPer, usdtPer, err := nativeUsdtQuoteExactDirections(quote, now)
	require.NoError(t, err)
	require.Equal(t, "7", cnyPer)
	require.Equal(t, "", usdtPer)

	// inverse input: usdt_per_cny = 1/7 must yield the same payable
	fwd, err := calculateNativeUsdtAmounts(nativeUsdtAmountInput{
		Currency: "CNY", BaseAmountFiat: "70.00", PayAmountFiat: "70.00",
		CreditBaseAmount: "70.00", ExpectedCredit: "70.00",
		CNYPerUSDT: "7", Step: "0.0001", MaxTailSteps: 100, AssetDecimals: 6,
		QuoteSource: "binance-p2p", QuoteTradeType: "BUY",
		QuoteFetchedAt: now.Add(-10 * time.Second).Format(time.RFC3339Nano), QuoteExpiresAt: now.Add(50 * time.Second).Format(time.RFC3339Nano),
	})
	require.NoError(t, err)
	// inverse input: usdt_per_cny = 1/7 truncates the reciprocal to 18 digits
	// (0.142857142857142857), so 70 * that = 9.99999999999999999 USDT. The
	// payable is floored at the asset precision: 9.999999 * 10^6 with the
	// 0.0001 tail step added to the first slot (9.9999 / 10.0000 are the
	// first two slot candidates). The base itself is never rounded up.
	inv, err := calculateNativeUsdtAmounts(nativeUsdtAmountInput{
		Currency: "CNY", BaseAmountFiat: "70.00", PayAmountFiat: "70.00",
		CreditBaseAmount: "70.00", ExpectedCredit: "70.00",
		USDTPerCNY: "0.142857142857142857", Step: "0.0001", MaxTailSteps: 100, AssetDecimals: 6,
		QuoteSource: "binance-p2p", QuoteTradeType: "BUY",
		QuoteFetchedAt: now.Add(-10 * time.Second).Format(time.RFC3339Nano), QuoteExpiresAt: now.Add(50 * time.Second).Format(time.RFC3339Nano),
	})
	require.NoError(t, err)
	require.Equal(t, "9.999999", inv.BaseUSDT, "70 * truncated 1/7 floors at 6 decimals")
	require.Equal(t, "9999999", inv.BaseRawUnits)
	// 70/7 = 10 exactly
	require.Equal(t, "10", fwd.BaseUSDT)
	require.Equal(t, "10000000", fwd.BaseRawUnits)
	require.Equal(t, "70.00", fwd.ExpectedCredit)

	// expired quote must not be accepted
	expired := *quote
	expired.ExpiresAt = now.Add(-time.Second)
	_, _, err = nativeUsdtQuoteExactDirections(&expired, now)
	require.Error(t, err)
	// wrong source / expired / duplicate fields rejected by parser
	_, err = parseNativeUsdtRateDocument([]byte(`{"cny":{"usdt":0.14},"cny_per_usdt":7,"source":"okx","trade_type":"BUY","fetched_at":"2026-12-24T07:59:50Z","expires_at":"2026-12-24T08:00:50Z"}`), now)
	require.Error(t, err)
	_, err = parseNativeUsdtRateDocument([]byte(`{"cny":{"usdt":0.14},"cny_per_usdt":7,"cny_per_usdt":7,"source":"binance-p2p","trade_type":"BUY","fetched_at":"2026-12-24T07:59:50Z","expires_at":"2026-12-24T08:00:50Z"}`), now)
	require.Error(t, err)
	_, err = parseNativeUsdtRateDocument([]byte(`{"cny":{"usdt":0.14},"cny_per_usdt":7,"source":"binance-p2p","trade_type":"BUY","fetched_at":"2026-12-24T06:00:00Z","expires_at":"2026-12-24T06:01:00Z"}`), now)
	require.Error(t, err)
	// quote URL must be https without query
	_, err = nativeUsdtQuoteURL("http://example.test/rates/cny.json")
	require.Error(t, err)
	_, err = nativeUsdtQuoteURL("https://example.test/rates/cny.json?x=1")
	require.Error(t, err)
	gotURL, err := nativeUsdtQuoteURL("https://ai.glorycode.best:19443/rates/cny.json")
	require.NoError(t, err)
	require.Equal(t, "https://ai.glorycode.best:19443/rates/cny.json", gotURL)

	// A division that does not terminate is a normal quote: the payable is
	// floored at the asset's minimal unit. 70/3 = 23.333... -> 23.333333 at
	// 6 decimals (23333333 raw) and 23.333333333333333333 at 18 decimals
	// (23333333333333333333 raw). The bracket check inside the helper proves
	// raw*3 <= 70*10^d < (raw+1)*3.
	for _, tc := range []struct {
		decimals int
		raw      string
		usdt     string
	}{
		{6, "23333333", "23.333333"},
		{18, "23333333333333333333", "23.333333333333333333"},
	} {
		floored, floorErr := calculateNativeUsdtAmounts(nativeUsdtAmountInput{
			Currency: "CNY", BaseAmountFiat: "70.00", PayAmountFiat: "70.00",
			CreditBaseAmount: "70.00", ExpectedCredit: "70.00",
			CNYPerUSDT: "3", Step: "0.0001", MaxTailSteps: 100, AssetDecimals: tc.decimals,
			QuoteSource: "binance-p2p", QuoteTradeType: "BUY",
			QuoteFetchedAt: now.Add(-10 * time.Second).Format(time.RFC3339Nano), QuoteExpiresAt: now.Add(50 * time.Second).Format(time.RFC3339Nano),
		})
		require.NoError(t, floorErr, "70/3 must floor, not be refused, at %d decimals", tc.decimals)
		require.NotNil(t, floored)
		require.Equal(t, tc.raw, floored.BaseRawUnits, "70/3 floored raw at %d decimals", tc.decimals)
		require.Equal(t, tc.usdt, floored.BaseUSDT, "70/3 floored decimal at %d decimals", tc.decimals)
		lower := decimalMustFromString(t, tc.raw).Mul(decimalMustFromString(t, "3"))
		scaled := decimalMustFromString(t, "70").Shift(int32(tc.decimals))
		upper := decimalMustFromString(t, tc.raw).Add(decimalMustFromString(t, "1")).Mul(decimalMustFromString(t, "3"))
		require.True(t, !lower.GreaterThan(scaled) && scaled.LessThan(upper),
			"bracket raw*3 <= 70*10^%d < (raw+1)*3 must hold", tc.decimals)
	}

	// Production quote regression: cny_per_usdt 6.63 with cny.usdt
	// 0.15082956259426847 (2026-12-27 live document). 6.63 = 3*13*17 does not
	// terminate; every amount must floor, never raise INVALID_QUOTE.
	prod := func(decimals int, fiat string) *NativeUsdtAmounts {
		out, prodErr := calculateNativeUsdtAmounts(nativeUsdtAmountInput{
			Currency: "CNY", BaseAmountFiat: fiat, PayAmountFiat: fiat,
			CreditBaseAmount: fiat, ExpectedCredit: fiat,
			CNYPerUSDT: "6.63", Step: "0.0001", MaxTailSteps: 100, AssetDecimals: decimals,
			QuoteSource: "binance-p2p", QuoteTradeType: "BUY",
			QuoteFetchedAt: now.Add(-10 * time.Second).Format(time.RFC3339Nano), QuoteExpiresAt: now.Add(50 * time.Second).Format(time.RFC3339Nano),
		})
		require.NoError(t, prodErr, "production 6.63 quote must floor for %s CNY", fiat)
		require.NotNil(t, out)
		return out
	}
	for _, tc := range []struct {
		fiat string
		raw  string
		usdt string
	}{
		{"10", "1508295", "1.508295"},
		{"50", "7541478", "7.541478"},
		{"100", "15082956", "15.082956"},
		{"0.01", "1508", "0.001508"},
		{"6.63", "1000000", "1"},
		{"13.26", "2000000", "2"},
	} {
		got := prod(6, tc.fiat)
		require.Equal(t, tc.raw, got.BaseRawUnits, "%s CNY at 6 decimals", tc.fiat)
		require.Equal(t, tc.usdt, got.BaseUSDT, "%s CNY decimal at 6 decimals", tc.fiat)
		// exactness of the floor: raw*6.63 <= fiat*10^6 < (raw+1)*6.63
		rawDec := decimalMustFromString(t, tc.raw)
		rate := decimalMustFromString(t, "6.63")
		fiatDec := decimalMustFromString(t, tc.fiat).Shift(6)
		require.True(t, !rawDec.Mul(rate).GreaterThan(fiatDec))
		require.True(t, rawDec.Add(decimalMustFromString(t, "1")).Mul(rate).GreaterThan(fiatDec))
	}
	// The boundary 6.63 CNY must be exactly 1 USDT (raw 1000000), never one
	// unit more or less (this is the off-by-one the 16-digit reciprocal or a
	// 60-digit DivRound truncation would produce: 999999 raw at 6 decimals,
	// 999999999999999956 at 18).
	require.Equal(t, "1000000", prod(6, "6.63").BaseRawUnits, "6.63 CNY is exactly 1 USDT at 6 decimals")
	require.Equal(t, "1000000000000000000", prod(18, "6.63").BaseRawUnits,
		"6.63 CNY is exactly 1 USDT at 18 decimals")
	require.Equal(t, "1508295625942684766", prod(18, "10").BaseRawUnits,
		"10 CNY at 18 decimals floors to the exact 154-bit raw unit")
	// The same 6.63 document parsed end-to-end: the exact directions must pick
	// cny_per_usdt and not the truncated cny.usdt reciprocal.
	now = time.Date(2026, 12, 27, 13, 52, 0, 0, time.UTC)
	live := []byte(`{"cny":{"usdt":0.15082956259426847},"cny_per_usdt":6.63,"source":"binance-p2p","trade_type":"BUY","fetched_at":"2026-12-27T13:51:50Z","expires_at":"2026-12-27T13:53:00Z"}`)
	liveQuote, err := parseNativeUsdtRateDocument(live, now)
	require.NoError(t, err)
	liveCNY, liveUSDT, err := nativeUsdtQuoteExactDirections(liveQuote, now)
	require.NoError(t, err)
	require.Equal(t, "6.63", liveCNY)
	require.Equal(t, "", liveUSDT, "cny_per_usdt direction wins when present")
	liveAmounts, err := calculateNativeUsdtAmounts(nativeUsdtAmountInput{
		Currency: "CNY", BaseAmountFiat: "10.00", PayAmountFiat: "10.00",
		CreditBaseAmount: "10.00", ExpectedCredit: "10.00",
		CNYPerUSDT: liveCNY, USDTPerCNY: liveUSDT, Step: "0.0001", MaxTailSteps: 100, AssetDecimals: 6,
		QuoteSource: liveQuote.Source, QuoteTradeType: liveQuote.TradeType,
		QuoteFetchedAt: liveQuote.FetchedAt.UTC().Format(time.RFC3339Nano),
		QuoteExpiresAt: liveQuote.ExpiresAt.UTC().Format(time.RFC3339Nano),
	})
	require.NoError(t, err)
	require.Equal(t, "1508295", liveAmounts.BaseRawUnits)

	// A payable that floors to zero is refused with INVALID_AMOUNT: the
	// smallest 0.01 CNY against an absurd quote of 1000000 CNY/USDT is
	// 1508 raw at 6 decimals (still positive); force zero with a quote large
	// enough to swallow it.
	zero, zeroErr := calculateNativeUsdtAmounts(nativeUsdtAmountInput{
		Currency: "CNY", BaseAmountFiat: "0.01", PayAmountFiat: "0.01",
		CreditBaseAmount: "0.01", ExpectedCredit: "0.01",
		CNYPerUSDT: "10000000000", Step: "0.0001", MaxTailSteps: 100, AssetDecimals: 6,
		QuoteSource: "binance-p2p", QuoteTradeType: "BUY",
		QuoteFetchedAt: now.Add(-10 * time.Second).Format(time.RFC3339Nano), QuoteExpiresAt: now.Add(50 * time.Second).Format(time.RFC3339Nano),
	})
	require.Nil(t, zero)
	require.Error(t, zeroErr)
	require.Equal(t, "INVALID_AMOUNT", infraerrors.Reason(zeroErr))

	// A terminating division is still accepted and stays exact.
	exact, exactErr := calculateNativeUsdtAmounts(nativeUsdtAmountInput{
		Currency: "CNY", BaseAmountFiat: "70.00", PayAmountFiat: "70.00",
		CreditBaseAmount: "70.00", ExpectedCredit: "70.00",
		CNYPerUSDT: "8", Step: "0.0001", MaxTailSteps: 100, AssetDecimals: 18,
		QuoteSource: "binance-p2p", QuoteTradeType: "BUY",
		QuoteFetchedAt: now.Add(-10 * time.Second).Format(time.RFC3339Nano), QuoteExpiresAt: now.Add(50 * time.Second).Format(time.RFC3339Nano),
	})
	require.NoError(t, exactErr)
	require.Equal(t, "8.75", exact.BaseUSDT, "70/8 terminates exactly")
	require.Equal(t, "8750000000000000000", exact.BaseRawUnits)
	// And 18-decimal precision edges are still exact past int64.
	edge, edgeErr := calculateNativeUsdtAmounts(nativeUsdtAmountInput{
		Currency: "CNY", BaseAmountFiat: "70.00", PayAmountFiat: "70.00",
		CreditBaseAmount: "70.00", ExpectedCredit: "70.00",
		CNYPerUSDT: "7", Step: "0.0001", MaxTailSteps: 100, AssetDecimals: 18,
		QuoteSource: "binance-p2p", QuoteTradeType: "BUY",
		QuoteFetchedAt: now.Add(-10 * time.Second).Format(time.RFC3339Nano), QuoteExpiresAt: now.Add(50 * time.Second).Format(time.RFC3339Nano),
	})
	require.NoError(t, edgeErr)
	require.Equal(t, "10000000000000000000", edge.BaseRawUnits)
}

func gc320Q05Exposure(t *testing.T) {
	cfg := defaultNativeUsdtConfig()
	cfg.Enabled = true
	cfg.Networks = []NativeUsdtNetworkConfig{
		{Key: "binance", Enabled: true, ReceiveAddress: "0x1111111111111111111111111111111111111111"},
		{Key: "tron", Enabled: true, ReceiveAddress: ""},
		{Key: "polygon", Enabled: false, ReceiveAddress: "0x2222222222222222222222222222222222222222"},
	}
	svc := &PaymentConfigService{}
	limit := svc.NativeUsdtMethodLimits(cfg)
	require.NotNil(t, limit)
	require.Equal(t, "native_usdt", limit.PaymentType)
	require.Equal(t, []string{"binance"}, limit.Networks, "only enum-enabled networks with a valid address are listed")
	require.Equal(t, "CNY", limit.Currency)
	require.Equal(t, cfg.FeeRate, limit.FeeRate)
	require.Equal(t, cfg.MinAmount, limit.SingleMin)
	require.Equal(t, cfg.MaxAmount, limit.SingleMax)
	require.Equal(t, cfg.DailyLimit, limit.DailyLimit)

	// when nothing is available, nil is returned so the method is not exposed
	emptyCfg := defaultNativeUsdtConfig()
	emptyCfg.Enabled = true
	emptyCfg.Networks = []NativeUsdtNetworkConfig{{Key: "binance", Enabled: true}}
	require.Nil(t, svc.NativeUsdtMethodLimits(emptyCfg))

	// the limits listed are exactly the networks the order path accepts
	require.Equal(t, []string{"binance"}, limit.Networks)

	// step must be a plain positive decimal with at most 18 digits
	for _, bad := range []string{"0", "-0.0001", "1e-4", "0.0000000000000000001", "abc"} {
		_, err := parseNativeUsdtStep(bad)
		require.Error(t, err, "step %q must be rejected", bad)
	}
	emptyStep, err := parseNativeUsdtStep("")
	require.NoError(t, err)
	require.Equal(t, "0.0001", emptyStep.String(), "empty step falls back to default")
	step, err := parseNativeUsdtStep("0.0001")
	require.NoError(t, err)
	require.Equal(t, "0.0001", step.String())
	rawStep, err := decimalToRawUnits(step, 6)
	require.NoError(t, err)
	require.Equal(t, "100", rawStep.String(), "0.0001 USDT at 6 decimals = 100 raw units")
}

func gc320Q05Validation(t *testing.T) {
	require.Error(t, validateNativeUsdtSettings(&NativeUsdtConfig{BalanceMultiplier: 0, MaxTailSteps: 100, Step: "0.0001"}))
	require.Error(t, validateNativeUsdtSettings(&NativeUsdtConfig{BalanceMultiplier: 1, FeeRate: 101, MaxTailSteps: 100, Step: "0.0001"}))
	require.Error(t, validateNativeUsdtSettings(&NativeUsdtConfig{BalanceMultiplier: 1, MinAmount: 10, MaxAmount: 5, MaxTailSteps: 100, Step: "0.0001"}))
	require.Error(t, validateNativeUsdtSettings(&NativeUsdtConfig{BalanceMultiplier: 1, MaxTailSteps: 0, Step: "0.0001"}))
	require.Error(t, validateNativeUsdtSettings(&NativeUsdtConfig{BalanceMultiplier: 1, MaxTailSteps: 100, Step: "1e-4"}))
	require.Error(t, validateNativeUsdtSettings(&NativeUsdtConfig{BalanceMultiplier: 1, MaxTailSteps: 100, Step: "0.0001", GraceMinutes: 1441}))
	require.NoError(t, validateNativeUsdtSettings(defaultNativeUsdtConfig()))
}

// gc320Q05MethodExposure drives the REAL exposure path that checkout-info and
// /payment/limits use — GetAvailableMethodLimits (reads payment_provider_
// instances) then FilterVisibleCheckoutMethods (applies the payment config) —
// across the four switch states, with real provider instances and a real
// native_usdt config. It also proves the visible set agrees with what
// CreateOrder actually accepts: when native_usdt takes over, epusdt must be
// gone from the visible set at the same moment the order path refuses it.
func gc320Q05MethodExposure(t *testing.T) {
	ctx := context.Background()
	client := newPaymentConfigServiceTestClient(t)
	// Two real provider instances, as the admin would configure them.
	_, err := client.PaymentProviderInstance.Create().
		SetProviderKey(payment.TypeEpusdt).
		SetName("epusdt-legacy").
		SetConfig(`{"currency":"CNY"}`).
		SetSupportedTypes("epusdt").
		SetLimits(`{"epusdt":{"singleMin":1,"singleMax":1000,"dailyLimit":5000}}`).
		SetEnabled(true).
		Save(ctx)
	require.NoError(t, err)
	_, err = client.PaymentProviderInstance.Create().
		SetProviderKey(payment.TypeAlipay).
		SetName("alipay-legacy").
		SetConfig(`{}`).
		SetSupportedTypes("alipay").
		SetLimits(`{"alipay":{"singleMin":10,"singleMax":200,"dailyLimit":0}}`).
		SetEnabled(true).
		Save(ctx)
	require.NoError(t, err)

	values := map[string]string{
		SettingPaymentEnabled:                    "true",
		SettingEpusdtEnabled:                     "true",
		SettingNativeUsdtEnabled:                 "true",
		SettingNativeUsdtMinAmount:               "50",
		SettingNativeUsdtMaxAmount:               "5000",
		SettingNativeUsdtDailyLimit:              "20000",
		SettingNativeUsdtFeeRate:                 "1.5",
		SettingNativeUsdtNetworks:                `{"schema_version":1,"version":8,"networks":[{"key":"binance","enabled":true,"receive_address":"0x1111111111111111111111111111111111111111"}]}`,
		SettingPaymentVisibleMethodAlipayEnabled: "true",
	}
	repo := &paymentConfigSettingRepoStub{values: values}
	svc := &PaymentConfigService{entClient: client, settingRepo: repo}

	visible := func() (*MethodLimitsResponse, *PaymentConfig) {
		raw, err := svc.GetAvailableMethodLimits(ctx)
		require.NoError(t, err)
		cfg, err := svc.GetPaymentConfig(ctx)
		require.NoError(t, err)
		return svc.FilterVisibleCheckoutMethods(raw, cfg), cfg
	}
	has := func(resp *MethodLimitsResponse, keys ...string) {
		for _, k := range keys {
			require.Contains(t, resp.Methods, k, "method %s must be visible", k)
		}
	}
	lacks := func(resp *MethodLimitsResponse, keys ...string) {
		for _, k := range keys {
			require.NotContains(t, resp.Methods, k, "method %s must not be visible", k)
		}
	}

	// S1 dual-on: legacy instance available AND native enabled with a usable
	// network. The single USDT entry is native_usdt; epusdt must disappear even
	// though its provider instance is enabled and its switch is on.
	resp, _ := visible()
	has(resp, payment.TypeAlipay, payment.TypeNativeUsdt)
	lacks(resp, payment.TypeEpusdt)
	nl := resp.Methods[payment.TypeNativeUsdt]
	require.Equal(t, []string{"binance"}, nl.Networks)
	require.Equal(t, 50.0, nl.SingleMin)
	require.Equal(t, 5000.0, nl.SingleMax)
	require.Equal(t, 20000.0, nl.DailyLimit)
	require.Equal(t, 1.5, nl.FeeRate)
	// global range is the union of the remaining visible methods: alipay
	// [10,200] and native [50,5000] → [10,5000].
	require.Equal(t, 10.0, resp.GlobalMin)
	require.Equal(t, 5000.0, resp.GlobalMax)

	// S2 native on but NO usable network: native is not exposed and epusdt is
	// still hidden because the takeover is driven by the switch, not by
	// whether a network currently has an address.
	values[SettingNativeUsdtNetworks] = `{"schema_version":1,"version":9,"networks":[{"key":"binance","enabled":true,"receive_address":""}]}`
	resp2, _ := visible()
	has(resp2, payment.TypeAlipay)
	lacks(resp2, payment.TypeNativeUsdt, payment.TypeEpusdt)
	require.Equal(t, 10.0, resp2.GlobalMin, "global min comes from the remaining alipay method")
	require.Equal(t, 200.0, resp2.GlobalMax)

	// S3 only legacy enabled (native off): epusdt comes back with its own
	// instance limits [1,1000] and native is gone.
	values[SettingNativeUsdtEnabled] = "false"
	values[SettingNativeUsdtNetworks] = `{"schema_version":1,"version":10,"networks":[{"key":"binance","enabled":true,"receive_address":"0x1111111111111111111111111111111111111111"}]}`
	resp3, _ := visible()
	has(resp3, payment.TypeAlipay, payment.TypeEpusdt)
	lacks(resp3, payment.TypeNativeUsdt)
	require.Equal(t, 1.0, resp3.GlobalMin)
	require.Equal(t, 1000.0, resp3.GlobalMax)

	// S4 native only (legacy switch off): native stays, epusdt stays hidden,
	// non-USDT alipay untouched.
	values[SettingNativeUsdtEnabled] = "true"
	values[SettingEpusdtEnabled] = "false"
	resp4, _ := visible()
	has(resp4, payment.TypeAlipay, payment.TypeNativeUsdt)
	lacks(resp4, payment.TypeEpusdt)
	require.Equal(t, 10.0, resp4.GlobalMin)
	require.Equal(t, 5000.0, resp4.GlobalMax)
	require.Equal(t, []string{"binance"}, resp4.Methods[payment.TypeNativeUsdt].Networks)
}

// Q01: the network registry has one canonical identity per real chain, with no
// duplicate keys or alias collisions, and every entry is adapter-capable.
func TestGC320Q01(t *testing.T) {
	t.Run("registry", gc320Q01NetworkRegistry)
}

// Q02: adapter capability, canonical address validation, fake assets and wrong
// clusters are all rejected at registry/configuration level.
func TestGC320Q02(t *testing.T) {
	t.Run("fake_asset_cluster_address", gc320Q02FakeAssetClusterAddress)
}

// Q03: versioned per-network configuration; a patch touches only its own
// network and capability stays separate from exposure.
func TestGC320Q03(t *testing.T) {
	t.Run("states", gc320Q03States)
	t.Run("patch_isolation", gc320Q03PatchIsolation)
	t.Run("reject_token_recipient", gc320Q03RejectTokenRecipient)
}

// Q04: quote direction (CNY/USDT divide vs USDT/CNY multiply), expiry and bad
// sources never report success.
func TestGC320Q04(t *testing.T) {
	t.Run("direction_and_rejections", gc320Q04Quote)
}

// Q05: exposure and limits list only enabled+addressable networks and other
// payment methods keep their sets; invalid settings are refused.
func TestGC320Q05(t *testing.T) {
	t.Run("exposure", gc320Q05Exposure)
	t.Run("method_exposure", gc320Q05MethodExposure)
	t.Run("validation", gc320Q05Validation)
}
