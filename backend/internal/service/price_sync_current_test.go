package service

import (
	"encoding/json"
	"maps"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestPriceSyncCurrentPriceMatchesBilling(t *testing.T) {
	const model = "deepseek-flash"
	catalog := newStubPricingServiceFromJSON(t, tariffWindowFixture)
	row := catalog.pricingData[model]
	billing := NewBillingService(&config.Config{}, catalog)
	for _, tc := range []struct {
		name, at, until, issue string
		index                  int
	}{
		{name: "before", at: "2026-11-09T00:59:59.999Z", until: "2026-11-09T01:00:00Z", index: -1},
		{name: "inclusive start", at: "2026-11-09T01:00:00Z", until: "2026-11-09T04:00:00Z"},
		{name: "exclusive end", at: "2026-11-09T04:00:00Z", until: "2026-11-10T01:00:00Z", index: -1},
		{name: "weekend", at: "2026-11-14T02:00:00Z", until: "2026-11-16T01:00:00Z", index: -1},
		{name: "holiday", at: "2026-10-02T02:00:00Z", until: "2026-10-08T01:00:00Z", index: -1},
		{name: "unknown calendar begins", at: "2028-03-06T00:59:30Z", until: "2028-03-06T01:00:00Z", index: -1},
		{name: "unknown calendar", at: "2028-03-06T01:00:10Z", until: "2028-03-06T01:01:00Z", index: -1, issue: "missing CN holiday calendar"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at, err := time.Parse(time.RFC3339Nano, tc.at)
			require.NoError(t, err)
			current := row.currentPriceAt(at)
			require.Equal(t, tc.index, current.WindowIndex)
			require.Equal(t, tc.until, current.ValidUntil)
			got, err := billing.CalculateCostUnified(CostInput{Model: model, PricingAt: at,
				Tokens: UsageTokens{InputTokens: 1, OutputTokens: 1, CacheReadTokens: 1}, RateMultiplier: 1})
			if tc.issue != "" {
				require.ErrorContains(t, err, tc.issue)
				require.Contains(t, current.Error, tc.issue)
				require.Empty(t, current.Rates)
				return
			}
			require.NoError(t, err)
			require.Empty(t, current.Error)
			require.Equal(t, map[string]float64{officialInput: got.InputCost, officialOutput: got.OutputCost, officialCacheRead: got.CacheReadCost}, current.Rates)
		})
	}
}

func TestPriceSyncCurrentPriceNextBoundary(t *testing.T) {
	rates := map[string]float64{officialInput: 7, officialOutput: 9}
	for _, tc := range []struct {
		name, at, until, issue string
		windows                []PriceSyncWindow
		index                  int
	}{
		{
			name: "overnight uses start weekday", at: "2026-11-09T18:00:00Z", until: "2026-11-09T19:00:00Z",
			windows: []PriceSyncWindow{{Timezone: "Asia/Shanghai", Weekdays: []int{1}, Start: "23:00", End: "03:00"}},
		},
		{
			name: "Beijing midnight during another timezone window", at: "2026-10-07T15:45:00Z", until: "2026-10-07T16:00:00Z", index: -1,
			windows: []PriceSyncWindow{{Timezone: "Europe/London", Start: "16:00", End: "20:00", ExcludeCNHolidays: true}},
		},
		{
			name: "two holiday Mondays exceed the prediction horizon", at: "2026-02-10T01:00:05Z", until: "2026-02-10T01:01:00Z", index: -1,
			windows: []PriceSyncWindow{{Timezone: "Asia/Shanghai", Weekdays: []int{1}, Start: "09:00", End: "12:00", ExcludeCNHolidays: true}},
		},
		{
			name: "spring forward enters a window", at: "2026-03-08T06:50:00Z", until: "2026-03-08T07:00:00Z", index: -1,
			windows: []PriceSyncWindow{{Timezone: "America/New_York", Start: "02:30", End: "03:15"}},
		},
		{
			name: "fall back enters the same window again", at: "2026-11-01T05:50:00Z", until: "2026-11-01T06:15:00Z", index: -1,
			windows: []PriceSyncWindow{{Timezone: "America/New_York", Start: "01:15", End: "01:45"}},
		},
		{
			name: "24:00 follows local day", at: "2026-11-09T14:50:00Z", until: "2026-11-09T15:00:00Z",
			windows: []PriceSyncWindow{{Timezone: "Asia/Tokyo", Start: "23:00", End: "24:00"}},
		},
		{
			name: "adjacent windows with equal rates still change index", at: "2026-11-09T01:45:00Z", until: "2026-11-09T02:00:00Z", index: 1,
			windows: []PriceSyncWindow{{Timezone: "UTC", Start: "02:00", End: "03:00"}, {Timezone: "UTC", Start: "01:00", End: "02:00"}},
		},
		{
			name: "stops at later overlap", at: "2026-11-09T01:45:00Z", until: "2026-11-09T02:00:00Z",
			windows: []PriceSyncWindow{{Timezone: "UTC", Start: "01:00", End: "03:00"}, {Timezone: "UTC", Start: "02:00", End: "03:00"}},
		},
		{
			name: "active overlap is unpriced", at: "2026-11-09T02:10:15Z", until: "2026-11-09T02:11:00Z", index: -1, issue: "overlapping price windows",
			windows: []PriceSyncWindow{{Timezone: "UTC", Start: "01:00", End: "03:00"}, {Timezone: "UTC", Start: "02:00", End: "03:00"}},
		},
		{
			name: "full day every day", at: "2026-11-09T01:45:00Z",
			windows: []PriceSyncWindow{{Timezone: "UTC", Start: "00:00", End: "24:00"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := PriceSyncQuote{Model: "tariff-test", BillingMode: "token", Rates: rates, Windows: tc.windows}
			for i := range q.Windows {
				q.Windows[i].Rates = rates
			}
			at, err := time.Parse(time.RFC3339, tc.at)
			require.NoError(t, err)
			raw, err := priceSyncRender(nil, &q, nil, false)
			require.NoError(t, err)
			body, err := json.Marshal(map[string]json.RawMessage{q.Model: raw})
			require.NoError(t, err)
			catalog := newStubPricingServiceFromJSON(t, string(body))
			current := catalog.pricingData[q.Model].currentPriceAt(at)
			require.Equal(t, tc.index, current.WindowIndex)
			require.Equal(t, tc.until, current.ValidUntil)
			if tc.issue != "" {
				require.Contains(t, current.Error, tc.issue)
				require.Empty(t, current.Rates)
			} else {
				require.Empty(t, current.Error)
				require.Equal(t, rates, current.Rates)
			}
		})
	}
}

func TestPriceSyncCurrentPriceDefaultMatchesFoldedCatalog(t *testing.T) {
	const body = `{
		"Tariff-Example": {
			"input_cost_per_token": 0, "output_cost_per_token": 0,
			"glory_price_windows":[{"timezone":"UTC","start":"01:00","end":"03:00",
			"rates":{"input_cost_per_token":7,"output_cost_per_token":9}}]
		},
		"tariff-example": {"input_cost_per_token": 2, "output_cost_per_token": 3}
	}`
	catalog := newStubPricingServiceFromJSON(t, body)
	catalog.installCatalogLocked(catalog.pricingData)
	billing := NewBillingService(&config.Config{}, catalog)
	at := time.Date(2026, 11, 9, 0, 30, 0, 0, time.UTC)
	cost, err := billing.CalculateCostUnified(CostInput{Model: "Tariff-Example", PricingAt: at,
		Tokens: UsageTokens{InputTokens: 1, OutputTokens: 1}, RateMultiplier: 1})
	require.NoError(t, err)
	current := catalog.pricingData["Tariff-Example"].currentPriceAt(at)
	require.Equal(t, -1, current.WindowIndex)
	require.Equal(t, cost.InputCost, current.Rates[officialInput])
	require.Equal(t, cost.OutputCost, current.Rates[officialOutput])
}

func TestPriceSyncStatusCurrentPricesUseInstalledCatalog(t *testing.T) {
	s, b := publishFixture(t, &publishTestStore{})
	cfg := publishConfig(t, s)
	cfg.Enabled = true
	publishSet(t, s, cfg)
	q := publishQuote(publishModel, 11, 7, "schedule fixture")
	window := PriceSyncWindow{Timezone: "UTC", Start: "00:00", End: "24:00", Rates: maps.Clone(q.Rates)}
	window.Rates[officialOutput] = 0
	q.Windows = []PriceSyncWindow{window}
	publishSupply(s, q)
	_, err := s.Sync(t.Context())
	require.NoError(t, err)
	status, ok := s.Status()["pricing_v2"].(map[string]any)
	require.True(t, ok)
	evaluated, ok := status["evaluated_at"].(string)
	require.True(t, ok)
	at, err := time.Parse(time.RFC3339Nano, evaluated)
	require.NoError(t, err)
	current, ok := status["current_prices"].(map[string]priceSyncCurrentPrice)
	require.True(t, ok)
	require.Len(t, current, 1)
	require.Contains(t, current, publishModel)
	require.Equal(t, priceSyncCurrentPrice{Rates: window.Rates}, current[publishModel])
	cost, err := b.CalculateCostUnified(CostInput{Model: publishModel, PricingAt: at,
		Tokens: UsageTokens{InputTokens: 1, OutputTokens: 1}, RateMultiplier: 1})
	require.NoError(t, err)
	require.Equal(t, current[publishModel].Rates[officialInput], cost.InputCost)
	require.Zero(t, cost.OutputCost)
	current[publishModel].Rates[officialInput] = 999
	fresh, ok := s.Status()["pricing_v2"].(map[string]any)
	require.True(t, ok)
	prices, ok := fresh["current_prices"].(map[string]priceSyncCurrentPrice)
	require.True(t, ok)
	require.Equal(t, window.Rates, prices[publishModel].Rates)

	// An older status snapshot must not claim a price from a newer catalog.
	old := *s.active
	old.Revision = "old revision"
	status = priceSyncStatus(&old)
	s.pricing.addPriceSyncCurrentPrices(status, &old)
	require.NotContains(t, status, "current_prices")

	// Even a stale effective quote with windows cannot advertise an unavailable
	// native tariff. The installed native currency policy is authoritative.
	s.pricing.mu.Lock()
	s.pricing.nativeCurrency = &nativeCurrencyPricing{models: s.pricing.nativeCurrency.models}
	s.pricing.mu.Unlock()
	status, ok = s.Status()["pricing_v2"].(map[string]any)
	require.True(t, ok)
	require.NotContains(t, status, "current_prices")
	require.Contains(t, status["native_currency_unavailable"], publishModel)
}
