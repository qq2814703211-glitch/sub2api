//go:build unit

package service

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestPriceSyncOfficialAliyunPublishesRealtimeTariffs(t *testing.T) {
	ctx := context.Background()
	sync, billing := publishFixture(t, &publishTestStore{})
	settings := publishConfig(t, sync)
	settings.Enabled = true
	publishSet(t, sync, settings)
	sync.cfg.Collector = collectPriceSyncV2
	sync.fetcher = &officialFixtureFetcher{count: map[string]int{}, bodies: map[string][]byte{
		modelPricingSyncRegistryURL: officialFixture(t, "../price_sync_v2_models-dev.json"),
		cnyOfficialDefaultSourceURL: officialFixture(t, "../llm-metadata-all.json"),
		officialAliyunURL:           officialFixture(t, "aliyun-current.mdx"),
		officialAliyunCacheURL:      officialFixture(t, "aliyun-context-cache.mdx"),
	}}
	_, err := sync.Sync(ctx)
	require.NoError(t, err)
	const long = "qwen-long"
	longPrice := sync.active.Models[long]
	require.NotNil(t, longPrice)
	require.Empty(t, longPrice.Issue)
	require.NotNil(t, longPrice.Effective)
	require.Equal(t, officialAliyunURL, longPrice.Effective.SourceURL)
	require.Equal(t, "CNY", longPrice.Effective.Currency)
	require.Contains(t, sync.active.Entries, long)
	cost, err := billing.CalculateCost(long, UsageTokens{InputTokens: 10000, OutputTokens: 1000}, 1)
	require.NoError(t, err)
	require.InDelta(t, 0, cost.CacheReadCost, 1e-12)
	require.InDelta(t, .007, cost.ActualCost, 1e-12)
	t.Logf("%s activated CNY tariff, cache hit cost=%g, total=%g", long, cost.CacheReadCost, cost.ActualCost)
	const retired = "qwen3.8-omni-flash"
	state := sync.active.Models[retired]
	require.NotNil(t, state)
	require.Regexp(t, `^expected gap:`, state.Issue)
	require.Nil(t, state.Effective)
	require.NotContains(t, sync.active.Entries, retired)
	for _, id := range officialAliyunTextModels {
		model := sync.active.Models[id]
		require.NotNil(t, model, id)
		if model.Effective == nil {
			require.NotEmpty(t, model.Issue, id)
			t.Logf("diagnosed %s %s", id, model.Issue)
		} else {
			require.Empty(t, model.Issue, id)
			t.Logf("active %s", id)
		}
	}
}

func TestPriceSyncOfficialAliyunPublishedExplicitCacheTiers(t *testing.T) {
	const sku = "qwen3.6-plus"
	got := collectAliyunFixtures(t, officialFixture(t, "aliyun-current.mdx"), officialFixture(t, "aliyun-context-cache.mdx"))
	q := got.Quotes[sku]
	require.Equal(t, sku, q.Model)
	row, err := priceSyncRender(nil, &q, nil, true)
	require.NoError(t, err)
	body, err := json.Marshal(map[string]json.RawMessage{sku: row})
	require.NoError(t, err)
	billing := NewBillingService(&config.Config{}, newStubPricingServiceFromJSON(t, string(body)))
	// The tier counts all input, including newly written and hit tokens.
	// These are normalized usage vectors. Raw wire-field coverage is separate.
	for _, tc := range []struct {
		fresh                     int
		input, output, write, hit float64
	}{
		{253952, .507904, .000012, .00256, .0002048},
		{253953, 2.031624, .000048, .01024, .0008192},
	} {
		c, err := billing.CalculateCost(sku, UsageTokens{InputTokens: tc.fresh, OutputTokens: 1, CacheCreationTokens: 1024, CacheReadTokens: 1024}, 1)
		require.NoError(t, err)
		require.InDelta(t, tc.input, c.InputCost, 1e-12)
		require.InDelta(t, tc.output, c.OutputCost, 1e-12)
		require.InDelta(t, tc.write, c.CacheCreationCost, 1e-12)
		require.InDelta(t, tc.hit, c.CacheReadCost, 1e-12)
		require.InDelta(t, tc.input+tc.output+tc.write+tc.hit, c.ActualCost, 1e-12)
	}
}
