package service

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// documentedAliyunBeijingTextSKUs reads the SKU ids straight out of the
// captured Beijing price tables, so the denominator of a coverage assertion
// never comes from the implementation's own model list.
func documentedAliyunBeijingTextSKUs(t *testing.T, doc string) map[string]string {
	t.Helper()
	idPattern := regexp.MustCompile(`^qwen(?:-[a-z0-9.-]+|[0-9][0-9a-zA-Z.-]*)$`)
	found := map[string]string{}
	for _, heading := range []string{"千问Max", "千问Plus", "千问Flash", "千问Long", "Qwen3.8"} {
		sections := officialAliyunSections(doc)[heading]
		require.Len(t, sections, 1, heading)
		beijing, err := officialAliyunBeijingTab(sections[0])
		require.NoError(t, err, heading)
		tables, err := officialAliyunRichTables(beijing)
		require.NoError(t, err, heading)
		for _, table := range tables {
			for _, row := range table {
				for _, cell := range row.cells {
					if cell.header {
						continue
					}
					id, _, _ := strings.Cut(cell.text, " ")
					if idPattern.MatchString(id) {
						found[id] = heading
					}
				}
			}
		}
	}
	return found
}

// Every SKU the Beijing text tables bill must either publish a verified quote
// or carry an explicit per-SKU diagnostic. Silently dropping one is the defect
// this asserts against.
func TestPriceSyncOfficialAliyunCoversDocumentedBeijingRows(t *testing.T) {
	price, cache := officialFixture(t, "aliyun-current.mdx"), officialFixture(t, "aliyun-context-cache.mdx")
	documented := documentedAliyunBeijingTextSKUs(t, string(price))
	require.NotEmpty(t, documented)
	quotes, problems := parseOfficialAliyun(price, cache)
	published := 0
	for id := range documented {
		_, hasQuote := quotes[id]
		require.True(t, hasQuote || problems[id] != "", "%s (%s): documented Beijing SKU has neither a quote nor a diagnostic", id, documented[id])
		if hasQuote {
			published++
		}
	}
	t.Logf("documented Beijing text SKUs=%d published=%d diagnosed=%d", len(documented), published, len(documented)-published)
	// Guard the sample itself: a table-shape regression that stops seeing rows
	// must fail here instead of shrinking the assertion set.
	require.GreaterOrEqual(t, len(documented), 36)
	for _, id := range []string{"qwen-max", "qwen4-max", "qwen3.5-plus", "qwen3.6-flash", "qwen-long", "qwen-plus", "qwen-flash", "qwen-plus-2024-12-20"} {
		require.Contains(t, documented, id)
	}
}

// qwen-max is published from the flat 更多模型 table: one band, no tiers, and
// the two output sub-columns are not present because the model is
// non-thinking only.
func TestPriceSyncOfficialAliyunFlatMoreModelsTable(t *testing.T) {
	quotes, problems := parseOfficialAliyun(officialFixture(t, "aliyun-current.mdx"), officialFixture(t, "aliyun-context-cache.mdx"))
	q := quotes["qwen-max"]
	require.Empty(t, problems["qwen-max"])
	require.Equal(t, "CNY", q.Currency)
	require.Equal(t, "token", q.BillingMode)
	require.Empty(t, q.Tiers)
	require.Len(t, q.Rates, 3)
	require.InDelta(t, 2.4e-6, q.Rates[officialInput], 1e-18)
	require.InDelta(t, 9.6e-6, q.Rates[officialOutput], 1e-18)
	// qwen-max is on the implicit list only, so hits bill at the 20% ratio and
	// no explicit write meter exists for it.
	require.InDelta(t, 0.48e-6, q.Rates[officialCacheRead], 1e-18)
	require.NotContains(t, q.Rates, officialCacheWrite)
}

// A three-tier Beijing block must bind every tier, not just the first.
func TestPriceSyncOfficialAliyunThreeTierPlusRows(t *testing.T) {
	quotes := mustAliyunQuotes(t)
	for _, tc := range []struct {
		sku     string
		in, out float64
		tiers   []struct {
			threshold, in, out float64
		}
	}{
		{"qwen3.5-plus", .8e-6, 4.8e-6, []struct{ threshold, in, out float64 }{{128000, 2e-6, 12e-6}, {256000, 4e-6, 24e-6}}},
		{"qwen3.6-flash", 1.2e-6, 7.2e-6, []struct{ threshold, in, out float64 }{{256000, 4.8e-6, 28.8e-6}}},
	} {
		q, ok := quotes[tc.sku]
		require.True(t, ok, tc.sku)
		require.InDelta(t, tc.in, q.Rates[officialInput], 1e-18, tc.sku)
		require.InDelta(t, tc.out, q.Rates[officialOutput], 1e-18, tc.sku)
		require.Len(t, q.Tiers, len(tc.tiers), tc.sku)
		for i, want := range tc.tiers {
			require.Equal(t, int(want.threshold), q.Tiers[i].Threshold, tc.sku)
			require.InDelta(t, want.in, q.Tiers[i].Rates[officialInput], 1e-18, tc.sku)
			require.InDelta(t, want.out, q.Tiers[i].Rates[officialOutput], 1e-18, tc.sku)
		}
	}
}

func mustAliyunQuotes(t *testing.T) map[string]PriceSyncQuote {
	t.Helper()
	quotes, problems := parseOfficialAliyun(officialFixture(t, "aliyun-current.mdx"), officialFixture(t, "aliyun-context-cache.mdx"))
	require.Contains(t, quotes, "qwen3.6-plus")
	require.Contains(t, problems, "qwen3.7-plus")
	return quotes
}

func qwenCNYRegistryFixture(t *testing.T, costs map[string]string) []byte {
	t.Helper()
	var registry map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(officialFixture(t, "../llm-metadata-all.json"), &registry))
	var provider struct {
		ID     string                     `json:"id"`
		Models map[string]json.RawMessage `json:"models"`
	}
	require.NoError(t, json.Unmarshal(registry["alibaba-cn"], &provider))
	for sku, cost := range costs {
		var row map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(provider.Models[sku], &row), sku)
		row["cost"] = json.RawMessage(cost)
		var err error
		provider.Models[sku], err = json.Marshal(row)
		require.NoError(t, err)
	}
	var err error
	registry["alibaba-cn"], err = json.Marshal(provider)
	require.NoError(t, err)
	body, err := json.Marshal(registry)
	require.NoError(t, err)
	return body
}

// The context-cache document is a separate source. Losing it must not delete a
// CNY row another source already verified, and must stay visible as a source
// error rather than being folded into a per-SKU rejection.
func TestPriceSyncOfficialAliyunCacheOutageKeepsRegistryQuote(t *testing.T) {
	const sku = "qwen3-max"
	docs := map[string][]byte{
		modelPricingSyncRegistryURL: []byte(`{}`),
		cnyOfficialDefaultSourceURL: qwenCNYRegistryFixture(t, map[string]string{sku: `{"currency":"CNY","input":17,"output":31,"cache_read":3}`}),
		officialAliyunURL:           officialFixture(t, "aliyun-current.mdx"),
		officialAliyunCacheURL:      officialFixture(t, "aliyun-context-cache.mdx"),
	}
	collect := func() PriceSyncCollection {
		got, err := collectPriceSyncV2(context.Background(), &officialFixtureFetcher{bodies: docs, count: map[string]int{}}, "", &CNYOfficialPricingSettings{Enabled: true})
		require.NoError(t, err)
		return got
	}
	before := collect()
	require.Equal(t, "alibaba-cn", before.Quotes[sku].Provider)
	require.InDelta(t, 17e-6, before.Quotes[sku].Rates[officialInput], 1e-18)

	delete(docs, officialAliyunCacheURL)
	after := collect()
	require.Contains(t, after.SourceErrors[officialAliyunURL], officialAliyunCacheURL)
	q, found := after.Quotes[sku]
	require.True(t, found, "cache outage is not evidence about this separately validated registry row")
	require.Equal(t, "alibaba-cn", q.Provider)
	require.InDelta(t, 17e-6, q.Rates[officialInput], 1e-18)
	require.NotContains(t, after.Problems, sku, "a downgraded outage must not surface as a per-SKU rejection")
	require.Contains(t, after.Quotes, "wan2.6-t2i", "the image schema does not depend on the cache document")
	// A SKU that only the cache document could price keeps its diagnostic.
	require.Contains(t, after.Problems["qwen3.6-plus"], "context-cache")
	require.True(t, strings.HasPrefix(after.Problems["qwen3.6-plus"], officialUnavailablePrefix))
}

// A re-published cache document that proves the managed single-rate tariff
// cannot bill this SKU must retire the projection instead of continuing to
// settle cache hits at the stale rate.
func TestPriceSyncOfficialAliyunContradictedTariffRetiresProjection(t *testing.T) {
	ctx := context.Background()
	const sku, sibling = "qwen3.7-plus", "qwen-long"
	original := string(officialFixture(t, "aliyun-context-cache.mdx"))
	initial := strings.Replace(original, "千问 Plus：qwen3.7-plus、qwen3.7-plus-2026-05-26", "千问 Plus：qwen3.7-plus-2026-05-26", 1)
	require.NotEqual(t, original, initial)
	f := &officialFixtureFetcher{count: map[string]int{}, bodies: map[string][]byte{
		modelPricingSyncRegistryURL: officialFixture(t, "../price_sync_v2_models-dev.json"),
		cnyOfficialDefaultSourceURL: officialFixture(t, "../llm-metadata-all.json"),
		officialAliyunURL:           officialFixture(t, "aliyun-current.mdx"),
		officialAliyunCacheURL:      []byte(initial),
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
	require.NotEmpty(t, s.active.Entries[sku])
	require.NotEmpty(t, s.active.Entries[sibling])
	usage := UsageTokens{InputTokens: 1024, CacheReadTokens: 10000}
	first, err := billing.CalculateCost(sku, usage, 1)
	require.NoError(t, err)
	require.InDelta(t, .004, first.CacheReadCost, 1e-12)

	// Restoring the source reintroduces a second, incompatible cache-hit price.
	f.bodies[officialAliyunCacheURL] = []byte(original)
	_, err = s.Sync(ctx)
	require.NoError(t, err)
	m := s.active.Models[sku]
	require.Contains(t, m.Issue, "10%")
	require.Contains(t, m.Issue, "20%")
	require.Nil(t, m.Auto)
	require.Nil(t, m.Effective)
	require.Empty(t, s.active.Entries[sku], "the superseded single-rate projection must stop billing")
	require.NotContains(t, s.active.SourceErrors, officialAliyunURL, "a fetched contradictory document is not a source outage")
	require.NotEmpty(t, s.active.Entries[sibling], "an unrelated verified SKU keeps billing")
	require.NotEmpty(t, s.active.Entries["manual-kept"], "a manual override is untouched")
	_, billErr := billing.CalculateCost(sku, usage, 1)
	require.Error(t, billErr, "an unverified cache tariff must fail closed, not settle at the stale rate")
}
