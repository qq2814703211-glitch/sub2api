package service

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/stretchr/testify/require"
)

// catalogNamesForProvider returns the catalog model names for the platform whose
// LiteLLM provider label matches provider. Upstream 0.2.27 replaced
// ListModelNamesByProvider(string) with ListModelNamesForPlatform(PlatformSpec),
// so the provider label is mapped back through the platform registry.
func catalogNamesForProvider(t *testing.T, catalog *PricingService, provider string) []string {
	t.Helper()
	provider = strings.TrimSpace(provider)
	for _, spec := range domain.Platforms() {
		if strings.EqualFold(spec.LiteLLMProvider, provider) {
			return catalog.ListModelNamesForPlatform(spec)
		}
	}
	t.Fatalf("no platform registered for LiteLLM provider %q", provider)
	return nil
}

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
				require.Contains(t, catalogNamesForProvider(t, catalog, "dashscope"), tc.model)
			} else {
				require.NotContains(t, catalogNamesForProvider(t, catalog, "dashscope"), tc.model)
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

// A same-named base catalog row must not bill after the first-party document
// retires its projection. Before this, only the override projection was
// removed, so pricing_service kept serving model_pricing.json's qwen-doc-turbo
// row and a million cached tokens settled at the catalog rate (0.000071) with
// no error. Every path that installs a catalog — first sync, a contradiction
// after a verified publish, a fresh node replaying the revision — must drop it,
// while a manual card, an unrelated catalog SKU and a transient source outage
// keep their rows.
//
// The same requirement covers the opposite first round: qwen3-max has no
// published Beijing row at all, so the revision ends with no Auto, no
// Effective and no Entries. The decision must be persisted in that state
// instead of in the diagnostic text, because a later round replaces the text
// with an outage or "no exact row" message.
func TestPriceSyncWithheldCatalogRowsFailClosed(t *testing.T) {
	ctx := context.Background()
	const sku = "qwen-doc-turbo"
	// qwen3-max is the other half of the contract: Beijing never publishes an
	// exact row for it, so the very first sync has no Auto/Effective/Entries at
	// all. The base catalog row must not bill that state either.
	const uncatalogued = "qwen3-max"
	const catalogJSON = `{"ledger-control":{"input_cost_per_token":0.003},"qwen3-max":{"mode":"chat","litellm_provider":"dashscope","input_cost_per_token":0.000083},"qwen-doc-turbo":{"mode":"chat","litellm_provider":"dashscope","input_cost_per_token":0.000081,"output_cost_per_token":0.000091,"cache_read_input_token_cost":0.000071}}`
	newNode := func(store PriceSyncPublishStore) (*ModelPricingSyncService, *BillingService) {
		t.Helper()
		c := &config.Config{}
		c.Pricing.DataDir = t.TempDir()
		c.Pricing.OverrideFile = filepath.Join(c.Pricing.DataDir, "projection.json")
		require.NoError(t, os.WriteFile(filepath.Join(c.Pricing.DataDir, "model_pricing.json"), []byte(catalogJSON), 0600))
		p := NewPricingService(c, nil)
		svc := NewModelPricingSyncService(&ModelPricingSyncConfig{OverrideFile: c.Pricing.OverrideFile, LegacyOverrideFile: filepath.Join(c.Pricing.DataDir, "v1.json"), Store: store}, p, nil, nil)
		return svc, NewBillingService(c, p)
	}
	real := string(officialFixture(t, "aliyun-context-cache.mdx"))
	explicitOnly := strings.Replace(real, "      - [数据挖掘](/zh/model-studio/data-mining-qwen-doc)：qwen-doc-turbo\n", "", 1)
	require.NotEqual(t, real, explicitOnly)
	f := &officialFixtureFetcher{count: map[string]int{}, bodies: map[string][]byte{
		modelPricingSyncRegistryURL: officialFixture(t, "../price_sync_v2_models-dev.json"),
		cnyOfficialDefaultSourceURL: officialFixture(t, "../llm-metadata-all.json"),
		officialAliyunURL:           officialFixture(t, "aliyun-current.mdx"),
		officialAliyunCacheURL:      []byte(real),
	}}
	store := &publishTestStore{}
	s, billing := newNode(store)
	cfg := publishConfig(t, s)
	cfg.Enabled = true
	cfg.ManualOverrides["manual-kept"] = publishManual(t, `{"input":13,"output":68}`)
	publishSet(t, s, cfg)
	s.cfg.Collector, s.fetcher = collectPriceSyncV2, f
	_, err := s.Sync(ctx)
	require.NoError(t, err)

	// The contradiction is present from the very first sync: no prior Auto ever
	// existed, so the base catalog row was the only billable tariff.
	m := s.active.Models[sku]
	require.Nil(t, m.Auto)
	require.Nil(t, m.Effective)
	require.Contains(t, m.Issue, "verified CNY/MTok:")
	require.Empty(t, s.active.Entries[sku])
	require.Nil(t, s.pricing.GetModelPricing(sku), "the contradicted base catalog row must not stay installed")
	s.pricing.mu.RLock()
	_, installed := s.pricing.pricingData[sku]
	withheld := s.pricing.withheldCatalogRows[sku]
	s.pricing.mu.RUnlock()
	require.False(t, installed, "pricingData must not carry the contradicted SKU")
	require.True(t, withheld, "the revision must record the withholding so rebuilds keep it out")
	for _, usage := range []UsageTokens{
		{CacheReadTokens: 1_000_000},
		{InputTokens: 1_000, OutputTokens: 1_000},
	} {
		cost, billErr := billing.CalculateCost(sku, usage, 1)
		require.Error(t, billErr, "billing must fail closed for %+v", usage)
		require.Nil(t, cost)
	}
	require.NotEmpty(t, s.active.Entries["manual-kept"], "a manual card is untouched")
	manualCost, err := billing.CalculateCost("manual-kept", UsageTokens{InputTokens: 1_000_000, OutputTokens: 1_000_000}, 1)
	require.NoError(t, err)
	require.InDelta(t, 81.0, manualCost.ActualCost, 1e-9)
	controlCost, err := billing.CalculateCost("ledger-control", UsageTokens{InputTokens: 1_000_000}, 1)
	require.NoError(t, err, "an unrelated catalog SKU keeps billing")
	require.InDelta(t, 3000.0, controlCost.ActualCost, 1e-9)

	// The first sync never published a qwen3-max row (no exact Beijing tariff),
	// so its state is "native CNY auto with no quote at all" rather than a
	// documented contradiction. That is the same settled decision: the
	// same-named catalog row must not bill input, output or cache hits.
	gap := s.active.Models[uncatalogued]
	require.NotNil(t, gap)
	require.True(t, gap.NativeCNY)
	require.Nil(t, gap.Auto)
	require.Nil(t, gap.Effective)
	require.Empty(t, s.active.Entries[uncatalogued])
	require.Contains(t, gap.Issue, "no exact Beijing tariff row")
	require.Nil(t, s.pricing.GetModelPricing(uncatalogued), "an unpriced native SKU must not fall back to the catalog row")
	for _, usage := range []UsageTokens{
		{InputTokens: 1_000_000},
		{OutputTokens: 1_000_000},
		{CacheReadTokens: 1_000_000},
	} {
		cost, billErr := billing.CalculateCost(uncatalogued, usage, 1)
		require.Error(t, billErr, "billing must fail closed for %+v", usage)
		require.Nil(t, cost)
	}

	// The withholding is persisted revision state, not the transient diagnostic
	// text. The next round can lose the cache document entirely (deadline, 500,
	// empty body, missing section) and the diagnosis becomes "unavailable
	// source: ..." instead of the contradiction; that rewrite must not put the
	// contradicted catalog row back into billing.
	beforeRevision := s.active.Revision
	for _, outage := range []struct {
		name string
		body []byte
		err  error
	}{
		{"deadline", nil, context.DeadlineExceeded},
		{"empty-body", []byte(""), nil},
		{"missing-section", []byte(strings.ReplaceAll(real, "## 显式缓存", "## 显式缓存(已下线)")), nil},
	} {
		t.Run("outage-"+outage.name, func(t *testing.T) {
			f.err = nil
			if outage.err != nil {
				f.err = map[string]error{officialAliyunCacheURL: outage.err}
			}
			if outage.body != nil {
				f.bodies[officialAliyunCacheURL] = outage.body
			}
			_, err := s.Sync(ctx)
			require.NoError(t, err)
			m := s.active.Models[sku]
			require.Nil(t, m.Auto)
			require.Nil(t, m.Effective)
			require.Empty(t, s.active.Entries[sku])
			require.Nil(t, s.pricing.GetModelPricing(sku), "an outage cannot resurrect the withheld catalog row")
			s.pricing.mu.RLock()
			_, installed := s.pricing.pricingData[sku]
			withheld := s.pricing.withheldCatalogRows[sku]
			s.pricing.mu.RUnlock()
			require.False(t, installed, outage.name)
			require.True(t, withheld, outage.name)
			for _, usage := range []UsageTokens{
				{CacheReadTokens: 1_000_000},
				{InputTokens: 1_000_000},
				{OutputTokens: 1_000_000},
			} {
				cost, billErr := billing.CalculateCost(sku, usage, 1)
				require.Error(t, billErr, "%s: billing must stay closed for %+v", outage.name, usage)
				require.Nil(t, cost)
			}
			require.NotEmpty(t, s.active.Entries["manual-kept"], outage.name)
			manualCost, err := billing.CalculateCost("manual-kept", UsageTokens{InputTokens: 1_000_000, OutputTokens: 1_000_000}, 1)
			require.NoError(t, err)
			require.InDelta(t, 81.0, manualCost.ActualCost, 1e-9)
			controlCost, err := billing.CalculateCost("ledger-control", UsageTokens{InputTokens: 1_000_000}, 1)
			require.NoError(t, err)
			require.InDelta(t, 3000.0, controlCost.ActualCost, 1e-9)
			// A fresh node replaying this revision from the store must reach the
			// same fail-closed verdict, without any refetch of the documents.
			peer, peerBilling := newNode(store)
			peer.cfg.Collector = func(context.Context, modelPricingSyncFetcher, string, *CNYOfficialPricingSettings) (PriceSyncCollection, error) {
				t.Fatal("a fresh node replaying a committed revision must not re-collect")
				return PriceSyncCollection{}, nil
			}
			_, err = peer.PublishedSettings(ctx)
			require.NoError(t, err)
			require.Empty(t, peer.active.Entries[sku])
			require.Nil(t, peer.pricing.GetModelPricing(sku))
			peerCost, peerErr := peerBilling.CalculateCost(sku, UsageTokens{CacheReadTokens: 1_000_000}, 1)
			require.Error(t, peerErr)
			require.Nil(t, peerCost)
		})
	}
	require.NotEqual(t, beforeRevision, s.active.Revision)

	// A fresh node replaying the committed revision (no refetch) also reaches
	// the fail-closed verdict.
	peerReplay, peerReplayBilling := newNode(store)
	_, err = peerReplay.PublishedSettings(ctx)
	require.NoError(t, err)
	require.Empty(t, peerReplay.active.Entries[sku])
	require.Nil(t, peerReplay.pricing.GetModelPricing(sku))
	peerCost, peerErr := peerReplayBilling.CalculateCost(sku, UsageTokens{CacheReadTokens: 1_000_000}, 1)
	require.Error(t, peerErr)
	require.Nil(t, peerCost)

	// A verified quote releases the withholding: publishing the explicit-only
	// document (a single readable 10% hit rate) republishes the projection and
	// installs the catalog row agreement again.
	f.err = nil
	f.bodies[officialAliyunCacheURL] = []byte(explicitOnly)
	_, err = s.Sync(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, s.active.Entries[sku])
	require.Empty(t, s.active.Models[sku].Issue)
	require.NotNil(t, s.pricing.GetModelPricing(sku), "a restored verified tariff must be installed again")
	restored, err := billing.CalculateCost(sku, UsageTokens{CacheReadTokens: 1_000_000}, 1)
	require.NoError(t, err)
	require.InDelta(t, 0.06, restored.ActualCost, 1e-12)
}
