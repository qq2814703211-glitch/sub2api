package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/stretchr/testify/require"
)

// The Beijing context-cache document publishes the industry-model groups as
// Markdown links (数据挖掘, 对话分析) instead of 千问 labels. Reading only the
// 千问 groups made qwen-doc-turbo's two documented hit prices invisible, so the
// single 10% explicit rate silently billed every cached token, and the two
// tongyi-xiaomi-analysis rows lost their documented implicit rate entirely.
func TestPriceSyncOfficialAliyunIndustryCacheGroups(t *testing.T) {
	quotes, problems := parseOfficialAliyun(officialFixture(t, "aliyun-current.mdx"), officialFixture(t, "aliyun-context-cache.mdx"))

	// Two readable, different hit prices cannot be one cache_read rate: the
	// managed quote must be withheld with the verified list price in the
	// diagnostic so a stale auto price is retired instead of settling.
	doc, has := quotes["qwen-doc-turbo"]
	require.False(t, has, "explicit 10% and implicit 20% hits cannot collapse into one rate")
	require.Contains(t, problems["qwen-doc-turbo"], "explicit hit 10%")
	require.Contains(t, problems["qwen-doc-turbo"], "implicit hit 20%")
	require.Contains(t, problems["qwen-doc-turbo"], "verified CNY/MTok: base input/output=0.6/1")
	require.Empty(t, doc.Rates)

	// Both industry rows advertise a cache discount in the price table and are
	// named by the implicit support list, which is the only mode that applies.
	for sku, want := range map[string][3]float64{
		"tongyi-xiaomi-analysis-pro":   {1.0e-6, 2.7e-6, 0.20e-6},
		"tongyi-xiaomi-analysis-flash": {0.2e-6, 0.4e-6, 0.04e-6},
	} {
		q, ok := quotes[sku]
		require.True(t, ok, sku+": "+problems[sku])
		require.Empty(t, problems[sku])
		require.Equal(t, "CNY", q.Currency)
		require.Equal(t, "token", q.BillingMode)
		require.InDelta(t, want[0], q.Rates[officialInput], 1e-18, sku)
		require.InDelta(t, want[1], q.Rates[officialOutput], 1e-18, sku)
		require.InDelta(t, want[2], q.Rates[officialCacheRead], 1e-18, sku)
		require.NotContains(t, q.Rates, officialCacheWrite, sku+": the implicit list carries no write meter")
	}

	// The vendor boundary must survive the wider group read: models the same
	// tab lists under other vendors' labels are not Alibaba first-party rows.
	for _, foreign := range []string{"kimi-k2.5", "glm-5.1", "MiniMax-M2.5", "deepseek-v4-pro"} {
		require.NotContains(t, quotes, foreign)
		require.Empty(t, problems[foreign], foreign)
	}
}

// Published CNY rows for Alibaba's industry SKUs have no qwen/qvq/qwq prefix,
// so the catalog provider inference dropped them even though the ledger held a
// verified rate. They must arrive under the platform's LiteLLM provider while
// an explicit catalog provider and foreign/resale IDs stay untouched.
func TestModelPricingSyncQwenIndustryCatalogProvider(t *testing.T) {
	spec, ok := domain.LookupPlatform(domain.PlatformQwen)
	require.True(t, ok)
	require.Equal(t, "dashscope", spec.LiteLLMProvider)

	for _, tc := range []struct {
		model, provider, currency, explicit string
		native, want                        bool
	}{
		{"gui-plus", "operator", "SITE", "", true, true},
		{"gui-plus-2026-02-26", "operator", "SITE", "", true, true},
		{"tongyi-intent-detect-v3", "operator", "SITE", "", true, true},
		{"tongyi-xiaomi-analysis-pro", "alibaba", "CNY", "", true, true},
		{"qwen-doc-turbo", "alibaba", "CNY", "", true, true},
		// Explicit catalog metadata is authoritative and is never overwritten.
		{"gui-plus", "alibaba", "CNY", "alibaba", true, false},
		// A CNY vendor row is a cny_official tariff even when the caller does
		// not mark it native; the catalog provider still follows the SKU.
		{"gui-plus", "alibaba", "CNY", "", false, true},
		// A SKU outside the captured Beijing catalogue keeps its old behaviour.
		{"some-industry-model", "operator", "SITE", "", true, false},
		{"tongyi-xiaomi-analysis-pro", "openrouter", "CNY", "", true, false},
	} {
		t.Run(tc.model+"/"+tc.provider+"/"+tc.explicit, func(t *testing.T) {
			q := officialQuote(tc.model, tc.provider, tc.currency, "token", map[string]float64{officialInput: 1e-6, officialOutput: 2e-6})
			var raw json.RawMessage
			if tc.explicit != "" {
				var err error
				raw, err = json.Marshal(map[string]string{"litellm_provider": tc.explicit})
				require.NoError(t, err)
			}
			row, err := priceSyncRender(raw, &q, nil, tc.native)
			require.NoError(t, err)
			body, err := json.Marshal(map[string]json.RawMessage{tc.model: row})
			require.NoError(t, err)
			catalog := newStubPricingServiceFromJSON(t, string(body))
			if tc.want {
				require.Contains(t, catalog.ListModelNamesByProvider("dashscope"), tc.model)
			} else {
				require.NotContains(t, catalog.ListModelNamesByProvider("dashscope"), tc.model)
			}
		})
	}
}

// The 数据挖掘 row is billed by both cache modes at different ratios. While the
// implicit list is unreadable the parser can only see the explicit 10% rate and
// publishes it; restoring the real document must retire that projection rather
// than keep settling every cached token at the explicit-only price.
func TestPriceSyncOfficialAliyunIndustryCacheConflictRetiresProjection(t *testing.T) {
	ctx := context.Background()
	const sku = "qwen-doc-turbo"
	real := string(officialFixture(t, "aliyun-context-cache.mdx"))
	explicitOnly := strings.Replace(real, "      - [数据挖掘](/zh/model-studio/data-mining-qwen-doc)：qwen-doc-turbo\n", "", 1)
	require.NotEqual(t, real, explicitOnly)
	require.NotContains(t, explicitOnly, "data-mining-qwen-doc")

	f := &officialFixtureFetcher{count: map[string]int{}, bodies: map[string][]byte{
		modelPricingSyncRegistryURL: officialFixture(t, "../price_sync_v2_models-dev.json"),
		cnyOfficialDefaultSourceURL: officialFixture(t, "../llm-metadata-all.json"),
		officialAliyunURL:           officialFixture(t, "aliyun-current.mdx"),
		officialAliyunCacheURL:      []byte(explicitOnly),
	}}
	s, billing := publishFixture(t, &publishTestStore{})
	cfg := publishConfig(t, s)
	cfg.Enabled = true
	cfg.ManualOverrides["manual-kept"] = publishManual(t, `{"input":13,"output":68}`)
	publishSet(t, s, cfg)
	s.cfg.Collector, s.fetcher = collectPriceSyncV2, f
	_, err := s.Sync(ctx)
	require.NoError(t, err)
	require.NotNil(t, s.active.Models[sku].Effective)
	usage := UsageTokens{CacheReadTokens: 1_000_000}
	before, err := billing.CalculateCost(sku, usage, 1)
	require.NoError(t, err)
	require.InDelta(t, .06, before.ActualCost, 1e-12)

	f.bodies[officialAliyunCacheURL] = []byte(real)
	_, err = s.Sync(ctx)
	require.NoError(t, err)
	m := s.active.Models[sku]
	require.Contains(t, m.Issue, "explicit hit 10%")
	require.Contains(t, m.Issue, "implicit hit 20%")
	require.Contains(t, m.Issue, "verified CNY/MTok:")
	require.Nil(t, m.Auto)
	require.Nil(t, m.Effective)
	require.Empty(t, s.active.Entries[sku], "the superseded explicit-only projection must stop billing")
	require.NotContains(t, s.active.SourceErrors, officialAliyunURL)
	require.NotEmpty(t, s.active.Entries["manual-kept"], "a manual override is untouched")
	after, err := billing.CalculateCost(sku, usage, 1)
	require.Error(t, err, "the contradicted cache tariff must fail closed")
	require.Nil(t, after)

	// The two industry rows that only the implicit list documents settle at
	// their documented 20%/20% ratios, not at the input price.
	for model, want := range map[string]float64{
		"tongyi-xiaomi-analysis-pro":   0.2,
		"tongyi-xiaomi-analysis-flash": 0.04,
	} {
		require.NotEmpty(t, s.active.Entries[model], model)
		cost, err := billing.CalculateCost(model, usage, 1)
		require.NoError(t, err, model)
		require.InDelta(t, want, cost.ActualCost, 1e-12, model)
	}
}
