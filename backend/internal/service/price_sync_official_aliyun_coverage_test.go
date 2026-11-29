package service

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The Beijing price document groups Alibaba-hosted text models under these
// top-level sections; the section bodies themselves say whether the meter is
// per token. Enumerating SKUs from the document (not from the implementation's
// heading list) is the point: a heading the parser forgets must fail here.
var aliyunNativeTextParents = []string{"文本生成-千问", "文本生成-千问-开源版", "行业模型"}

var aliyunTokenBillingRule = regexp.MustCompile(`(?i)token[^。\n]{0,24}计费|计费[^。\n]{0,24}token`)

func documentedAliyunBeijingTextSKUs(t *testing.T, doc string) map[string]string {
	t.Helper()
	found := map[string]string{}
	sections := officialAliyunSections(doc)
	for _, heading := range aliyunTokenTextSections(t, doc) {
		require.Len(t, sections[heading], 1, heading)
		beijing, err := officialAliyunBeijingTab(sections[heading][0])
		require.NoError(t, err, heading)
		tables, err := officialAliyunRichTables(beijing)
		require.NoError(t, err, heading)
		require.NotEmpty(t, tables, heading)
		for _, table := range tables {
			for _, row := range table {
				if len(row.cells) == 0 || row.cells[0].header {
					continue
				}
				// A SKU cell reads "<id>" or "<id> > <annotation>"; the id is
				// everything before the first space.
				id, _, _ := strings.Cut(row.cells[0].text, " ")
				if !aliyunDocumentSKU.MatchString(id) {
					continue
				}
				require.NotContains(t, found, id, "%s is priced by two Beijing headings", id)
				found[id] = heading
			}
		}
		// 千问Omni prices one SKU in a plain Markdown table inside the tab.
		for id := range aliyunMarkdownTokenRows(beijing) {
			require.NotContains(t, found, id, "%s is priced by two Beijing headings", id)
			found[id] = heading
		}
	}
	return found
}

var aliyunDocumentSKU = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9._/-]*$`)

// aliyunMarkdownTokenRows pulls SKU ids out of the plain pipe tables the
// document also uses inside a Beijing tab, restricted to tables whose header
// line carries a per-million-token rate.
func aliyunMarkdownTokenRows(tab string) map[string]string {
	rows := map[string]string{}
	tokenTable := false
	for _, line := range strings.Split(tab, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "|") {
			tokenTable = false
			continue
		}
		cells := strings.Split(strings.Trim(line, "|"), "|")
		if len(cells) < 2 {
			continue
		}
		if !tokenTable {
			if strings.Contains(line, "每百万") && strings.Contains(line, "模型") {
				tokenTable = true
			}
			continue
		}
		cell := strings.TrimSpace(cells[0])
		if cell == "" || strings.HasPrefix(cell, "-") {
			continue
		}
		id := strings.Trim(cell, "`")
		if !aliyunDocumentSKU.MatchString(id) || strings.EqualFold(id, "model") {
			continue
		}
		rows[id] = ""
	}
	return rows
}

// aliyunTokenTextSections lists the level-3 headings under the Alibaba text
// sections whose body states a per-token billing rule. The rule text comes from
// the document, so a new section cannot be skipped by being absent from a Go
// list, and a section that stops being token-priced drops out on its own.
func aliyunTokenTextSections(t *testing.T, doc string) []string {
	t.Helper()
	matches := officialAliyunHeading.FindAllStringSubmatchIndex(doc, -1)
	var parent string
	var headings []string
	for i, m := range matches {
		depth := strings.Count(doc[m[0]:m[2]], "#")
		title, _, _ := strings.Cut(doc[m[2]:m[3]], " <span")
		title = strings.TrimSpace(title)
		end := len(doc)
		if i+1 < len(matches) {
			end = matches[i+1][0]
		}
		body := doc[m[1]:end]
		switch depth {
		case 2:
			parent = title
		case 3:
			if slices.Contains(aliyunNativeTextParents, parent) && aliyunTokenBillingRule.MatchString(body) {
				headings = append(headings, title)
			}
		}
	}
	require.NotEmpty(t, headings)
	return headings
}

// Every SKU the Beijing token-priced tables bill must either publish a verified
// quote or carry an explicit per-SKU diagnostic. Silently dropping one is the
// defect this asserts against.
func TestPriceSyncOfficialAliyunCoversDocumentedBeijingRows(t *testing.T) {
	price, cache := officialFixture(t, "aliyun-current.mdx"), officialFixture(t, "aliyun-context-cache.mdx")
	documented := documentedAliyunBeijingTextSKUs(t, string(price))
	require.NotEmpty(t, documented)
	quotes, problems := parseOfficialAliyun(price, cache)
	published := 0
	headings := map[string]bool{}
	for id, heading := range documented {
		headings[heading] = true
		_, hasQuote := quotes[id]
		require.True(t, hasQuote || problems[id] != "", "%s (%s): documented Beijing SKU has neither a quote nor a diagnostic", id, heading)
		if hasQuote {
			published++
		}
	}
	t.Logf("documented Beijing token SKUs=%d headings=%d published=%d diagnosed=%d", len(documented), len(headings), published, len(documented)-published)
	// Guard the sample itself: a table-shape regression that stops seeing rows
	// must fail here instead of shrinking the assertion set.
	require.GreaterOrEqual(t, len(documented), 80)
	require.GreaterOrEqual(t, len(headings), 20)
	for _, id := range []string{
		"qwen-max", "qwen4-max", "qwen3.5-plus", "qwen3.6-flash", "qwen-long", "qwen-plus", "qwen-flash", "qwen-plus-2024-12-20",
		// Sections the sampled five headings never covered.
		"qwen3-coder-flash", "qwen3-coder-flash-2025-07-28",
		"qwen-mt-plus", "qwen-mt-flash", "qwen-mt-lite",
		"qwen-doc-turbo", "qwen-deep-research", "qwen-deep-research-2025-12-15",
		"qwen3.6-27b", "qwen3.6-35b-a3b",
		"qwen3.5-397b-a17b", "qwen3.5-122b-a10b", "qwen3.5-27b", "qwen3.5-35b-a3b",
		"qwen3-vl-plus", "qwen3.5-ocr", "qwen-vl-ocr", "qwen-vl-ocr-2025-11-20", "qwen-vl-ocr-2024-10-28",
		"tongyi-xiaomi-analysis-flash", "tongyi-xiaomi-analysis-pro", "tongyi-intent-detect-v3",
		"qwen-plus-character", "qwen-flash-character", "qwen-flash-character-2026-02-26",
		"gui-plus", "gui-plus-2026-02-26",
	} {
		require.Contains(t, documented, id)
	}
	// A text SKU must not acquire a quote outside the documented set, which
	// would mean the parser invented a row the document does not price.
	for id := range quotes {
		if slices.Contains(officialAliyunTextModels, id) {
			require.Contains(t, documented, id, "%s was published without a documented Beijing row", id)
		}
	}
	// Every tracked SKU must be priced by the document or carry a declared gap,
	// so a stale allowlist entry cannot hide a dropped row.
	for _, id := range officialAliyunTextModels {
		if _, declared := officialAliyunGaps[id]; declared {
			continue
		}
		require.Contains(t, documented, id, "%s is tracked but the Beijing document does not price it", id)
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

// A row whose two documented output prices are both readable and different is
// first-party evidence that the single managed output rate is wrong. The stale
// auto price must stop settling, while an unreadable column is only a broken
// capture and must never be treated as a tariff change.
func TestPriceSyncOfficialAliyunSplitOutputConflictRetiresAndCorruptionDoesNot(t *testing.T) {
	ctx := context.Background()
	const sku, sibling = "qwen-plus-2025-07-14", "qwen-long"
	original := string(officialFixture(t, "aliyun-current.mdx"))
	// Offline positive control: make both documented output columns 2 so a
	// single-rate quote is genuinely publishable first.
	start := strings.Index(original, "\n            "+sku+"\n")
	require.Greater(t, start, 0)
	end := start + strings.Index(original[start:], "</tr>")
	require.Contains(t, original[start:end], "8元")
	equal := original[:start] + strings.Replace(original[start:end], "            8元", "            2元", 1) + original[end:]
	corrupt := original[:start] + strings.Replace(original[start:end], "            8元", "            损坏", 1) + original[end:]
	require.NotEqual(t, original, equal)
	require.NotEqual(t, original, corrupt)

	f := &officialFixtureFetcher{count: map[string]int{}, bodies: map[string][]byte{
		modelPricingSyncRegistryURL: officialFixture(t, "../price_sync_v2_models-dev.json"),
		cnyOfficialDefaultSourceURL: officialFixture(t, "../llm-metadata-all.json"),
		officialAliyunURL:           []byte(equal),
		officialAliyunCacheURL:      officialFixture(t, "aliyun-context-cache.mdx"),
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
	usage := UsageTokens{OutputTokens: 10000}
	before, err := billing.CalculateCost(sku, usage, 1)
	require.NoError(t, err)
	require.InDelta(t, .02, before.OutputCost, 1e-12)

	// A column we cannot read is a capture defect, not a new tariff.
	f.bodies[officialAliyunURL] = []byte(corrupt)
	_, err = s.Sync(ctx)
	require.NoError(t, err)
	m := s.active.Models[sku]
	require.NotNil(t, m.Effective, "an unreadable column must not retire a verified projection")
	require.NotEmpty(t, s.active.Entries[sku])
	kept, err := billing.CalculateCost(sku, usage, 1)
	require.NoError(t, err)
	require.InDelta(t, .02, kept.OutputCost, 1e-12)
	t.Logf("corrupt issue=%q auto=%v effective=%v", m.Issue, m.Auto != nil, m.Effective != nil)
	require.NotContains(t, m.Issue, "verified CNY/MTok:", "an unreadable column is not a verified tariff change")

	// Two readable, unequal amounts are a definitive contradiction.
	f.bodies[officialAliyunURL] = []byte(original)
	_, err = s.Sync(ctx)
	require.NoError(t, err)
	m = s.active.Models[sku]
	require.Contains(t, m.Issue, "non-thinking and thinking output prices differ")
	require.Contains(t, m.Issue, "verified CNY/MTok:")
	require.Nil(t, m.Auto)
	require.Nil(t, m.Effective)
	require.Empty(t, s.active.Entries[sku], "the contradicted single-rate projection must stop billing")
	require.NotContains(t, s.active.SourceErrors, officialAliyunURL, "a fetched contradictory document is not a source outage")
	require.NotEmpty(t, s.active.Entries[sibling], "an unrelated verified SKU keeps billing")
	require.NotEmpty(t, s.active.Entries["manual-kept"], "a manual override is untouched")
	after, err := billing.CalculateCost(sku, usage, 1)
	require.Error(t, err, "a contradicted output tariff must fail closed, not settle at the stale rate")
	require.Nil(t, after, "a retired quote must not silently fall back to zero or USD")
}
