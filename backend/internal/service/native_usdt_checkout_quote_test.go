package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/usdt"
	"github.com/stretchr/testify/require"
)

func nativeUsdtCheckoutTestRepo(quoteURL string) *paymentConfigSettingRepoStub {
	return &paymentConfigSettingRepoStub{values: map[string]string{
		SettingPaymentEnabled:            "true",
		SettingNativeUsdtEnabled:         "true",
		SettingNativeUsdtFeeRate:         "2",
		SettingNativeUsdtQuoteURL:        quoteURL,
		SettingNativeUsdtRPC:             "https://rpc.example.invalid",
		SettingNativeUsdtQuoteTTLSeconds: "25",
		SettingNativeUsdtNetworks:        `{"schema_version":1,"version":1,"networks":[{"key":"binance","enabled":true,"receive_address":"0x1111111111111111111111111111111111111111"}]}`,
	}}
}

func TestNativeUsdtCheckoutQuoteRateAndAmount(t *testing.T) {
	ctx := context.Background()
	fetchedAt := time.Now().UTC().Add(-time.Second).Truncate(time.Millisecond)
	var fetches atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != nativeUsdtQuotePath || r.URL.RawQuery != "" {
			http.Error(w, "unexpected upstream request", http.StatusBadRequest)
			return
		}
		fmt.Fprintf(w, `{"cny":{"usdt":0.125},"source":"binance-p2p","trade_type":"BUY","cny_per_usdt":8,"fetched_at":%q,"expires_at":%q}`,
			fetchedAt.Format(time.RFC3339Nano), fetchedAt.Add(time.Minute).Format(time.RFC3339Nano))
	}))
	defer server.Close()
	svc := &PaymentConfigService{settingRepo: nativeUsdtCheckoutTestRepo(server.URL + nativeUsdtQuotePath), rateHTTPClient: server.Client()}

	rate, err := svc.GetNativeUsdtCheckoutQuote(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, "binance-p2p", rate.Source)
	require.Equal(t, "BUY", rate.TradeType)
	require.Equal(t, 8.0, rate.CNYPerUSDT)
	require.Equal(t, fetchedAt, rate.FetchedAt)
	require.Equal(t, fetchedAt.Add(25*time.Second), rate.ExpiresAt)
	body, err := json.Marshal(rate)
	require.NoError(t, err)
	require.NotContains(t, string(body), "pay_cny")
	require.NotContains(t, string(body), "base_usdt")
	require.NotContains(t, string(body), server.URL)

	amount := 9.84 // 2% fee rounds up to 0.20. 10.04 / 8 = 1.255.
	estimate, err := svc.GetNativeUsdtCheckoutQuote(ctx, &amount)
	require.NoError(t, err)
	require.Equal(t, "10.04", estimate.PayCNY)
	require.Equal(t, "1.26", estimate.BaseUSDT)

	cfg, err := svc.GetNativeUsdtConfig(ctx)
	require.NoError(t, err)
	quote, err := svc.GetNativeUsdtQuote(ctx, cfg)
	require.NoError(t, err)
	for _, network := range usdt.All() {
		amounts, _, err := priceNativeUsdtCheckout(amount, cfg, quote, time.Now(), network.AssetDecimals, network.Family)
		require.NoError(t, err, network.Key)
		require.Equal(t, estimate.PayCNY, amounts.PayAmount, network.Key)
		require.Equal(t, estimate.BaseUSDT, amounts.BaseUSDT, network.Key)
	}
	tooPrecise := 9.841
	_, err = svc.GetNativeUsdtCheckoutQuote(ctx, &tooPrecise)
	require.Equal(t, "INVALID_AMOUNT", infraerrors.Reason(err))
	require.EqualValues(t, 3, fetches.Load(), "invalid fiat amount must be rejected before any rate fetch")
}

func TestNativeUsdtCheckoutQuoteUnavailable(t *testing.T) {
	ctx := context.Background()
	fetchedAt := time.Now().UTC().Add(-40 * time.Second)
	var documentExpiry atomic.Int64
	documentExpiry.Store(fetchedAt.Add(time.Minute).Unix())
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"cny":{"usdt":0.125},"source":"binance-p2p","trade_type":"BUY","cny_per_usdt":8,"fetched_at":%q,"expires_at":%q}`,
			fetchedAt.Format(time.RFC3339Nano), time.Unix(documentExpiry.Load(), 0).UTC().Format(time.RFC3339Nano))
	}))
	defer server.Close()
	quoteURL := server.URL + nativeUsdtQuotePath
	repo := nativeUsdtCheckoutTestRepo(quoteURL)
	svc := &PaymentConfigService{settingRepo: repo, rateHTTPClient: server.Client()}

	_, err := svc.GetNativeUsdtCheckoutQuote(ctx, nil)
	require.Equal(t, "NATIVE_USDT_QUOTE_EXPIRED", infraerrors.Reason(err), "configured TTL has elapsed")
	documentExpiry.Store(fetchedAt.Add(10 * time.Second).Unix())
	_, err = svc.GetNativeUsdtCheckoutQuote(ctx, nil)
	require.Equal(t, "NATIVE_USDT_QUOTE_EXPIRED", infraerrors.Reason(err), "source expiry has elapsed")

	for _, tc := range []struct{ key, value, reason string }{
		{SettingPaymentEnabled, "false", "PAYMENT_DISABLED"},
		{SettingNativeUsdtEnabled, "false", "NATIVE_USDT_DISABLED"},
		{SettingBalancePayDisabled, "true", "BALANCE_PAYMENT_DISABLED"},
		{SettingNativeUsdtNetworks, "", "NATIVE_USDT_QUOTE_UNAVAILABLE"},
		{SettingNativeUsdtRPC, "", "NATIVE_USDT_QUOTE_UNAVAILABLE"},
		{SettingNativeUsdtRPC, "wss://rpc.example.invalid", "NATIVE_USDT_QUOTE_UNAVAILABLE"},
		{SettingNativeUsdtQuoteURL, quoteURL + "?secret=private", "NATIVE_USDT_QUOTE_UNAVAILABLE"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			repo := nativeUsdtCheckoutTestRepo(quoteURL)
			repo.values[tc.key] = tc.value
			svc := &PaymentConfigService{settingRepo: repo, rateHTTPClient: server.Client()}
			quote, err := svc.GetNativeUsdtCheckoutQuote(ctx, nil)
			require.Nil(t, quote)
			require.Equal(t, tc.reason, infraerrors.Reason(err))
			_, status := infraerrors.ToHTTP(err)
			require.Empty(t, status.Metadata)
			require.NotContains(t, status.Message, "private")
		})
	}
}
