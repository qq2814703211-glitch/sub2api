//go:build unit

package service

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestParseEpusdtCNYRateDocumentAcceptsFreshQuote(t *testing.T) {
	now := time.Date(2026, 10, 18, 10, 1, 0, 0, time.UTC)
	quote, err := parseEpusdtRateDocument([]byte(`{
		"cny":{"usdt":0.14925373134328357},
		"source":"binance-p2p",
		"trade_type":"BUY",
		"cny_per_usdt":6.7,
		"fetched_at":"2026-10-18T10:00:00Z",
		"expires_at":"2026-10-18T10:05:00Z"
	}`), now)
	require.NoError(t, err)
	require.Equal(t, "CNY", quote.Currency)
	require.Equal(t, "USDT", quote.Asset)
	require.InDelta(t, 0.14925373134328357, quote.USDTPerUnit, 1e-15)
	require.Equal(t, "binance-p2p", quote.Source)
	require.Equal(t, "BUY", quote.TradeType)
	require.Equal(t, "2026-10-18T10:00:00Z", quote.FetchedAt.UTC().Format(time.RFC3339))
	require.Equal(t, "2026-10-18T10:05:00Z", quote.ExpiresAt.UTC().Format(time.RFC3339))
}

func TestParseEpusdtCNYRateDocumentRejectsExpiredQuote(t *testing.T) {
	now := time.Date(2026, 10, 18, 10, 5, 0, 0, time.UTC)
	_, err := parseEpusdtRateDocument([]byte(`{
		"cny":{"usdt":0.14925373134328357},
		"source":"binance-p2p",
		"trade_type":"BUY",
		"cny_per_usdt":6.7,
		"fetched_at":"2026-10-18T10:00:00Z",
		"expires_at":"2026-10-18T10:05:00Z"
	}`), now)
	require.Error(t, err)
	require.ErrorContains(t, err, "expired")
}

func TestParseEpusdtCNYRateDocumentRejectsInvalidQuote(t *testing.T) {
	now := time.Date(2026, 10, 18, 10, 1, 0, 0, time.UTC)
	_, err := parseEpusdtRateDocument([]byte(`{
		"cny":{"usdt":0},
		"source":"binance-p2p",
		"trade_type":"BUY",
		"cny_per_usdt":6.7,
		"fetched_at":"2026-10-18T10:00:00Z",
		"expires_at":"2026-10-18T10:05:00Z"
	}`), now)
	require.Error(t, err)
	require.ErrorContains(t, err, "positive")
}

func TestParseEpusdtCNYRateDocumentRejectsDuplicateFields(t *testing.T) {
	now := time.Date(2026, 10, 18, 10, 1, 0, 0, time.UTC)
	_, err := parseEpusdtRateDocument([]byte(`{
		"cny":{"usdt":0.14925373134328357},
		"source":"binance-p2p",
		"source":"forged",
		"trade_type":"BUY",
		"cny_per_usdt":6.7,
		"fetched_at":"2026-10-18T10:00:00Z",
		"expires_at":"2026-10-18T10:05:00Z"
	}`), now)
	require.Error(t, err)
	require.ErrorContains(t, err, "duplicate")
}
