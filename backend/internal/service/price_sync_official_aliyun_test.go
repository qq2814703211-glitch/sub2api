package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// All mutations are local negative controls on the captured Beijing table.
// The two source documents in testdata are unmodified HTTP response bodies.
func mutateAliyunTable(t *testing.T, doc, heading string, edit func(string) string) []byte {
	t.Helper()
	_, section, found := strings.Cut(doc, "### "+heading+" <span")
	require.True(t, found)
	section, _, _ = strings.Cut(section, "\n### ")
	_, tab, found := strings.Cut(section, `<Tab title="华北2（北京）">`)
	require.True(t, found)
	table, _, found := strings.Cut(tab, "</table>")
	require.True(t, found)
	modified := edit(table)
	require.NotEqual(t, table, modified)
	start := len(doc) - len(strings.SplitN(doc, "### "+heading+" <span", 2)[1]) + strings.Index(section, table)
	return []byte(doc[:start] + modified + doc[start+len(table):])
}

func TestPriceSyncOfficialAliyunRejectsAmbiguousTextTables(t *testing.T) {
	doc := string(officialFixture(t, "aliyun-current.mdx"))
	const thIn, thOut = "输入单价（每百万Token）", "输出单价（每百万Token）"
	for _, tc := range []struct {
		name, heading, model string
		edit                 func(string) string
	}{
		{"swapped prices", "千问Long", "qwen-long", strings.NewReplacer(thIn, thOut, thOut, thIn).Replace},
		{"swapped Plus subcolumns", "千问Plus", "qwen3.6-plus-2026-04-02", strings.NewReplacer("<strong>非思考模式</strong>", "<strong>思考模式（思维链+回答）</strong>", "<strong>思考模式（思维链+回答）</strong>", "<strong>非思考模式</strong>").Replace},
		{"extra column", "千问Long", "qwen-long", func(s string) string {
			return strings.Replace(s, "</tr>\n      </tbody>", "<td>5元</td></tr>\n      </tbody>", 1)
		}},
		{"two amounts", "千问Long", "qwen-long", func(s string) string { return strings.Replace(s, "0.5元", "0.5元 / 0.3元", 1) }},
		{"wrong unit", "千问Long", "qwen-long", func(s string) string { return strings.Replace(s, "0.5元", "0.5元/次", 1) }},
		{"two model IDs", "千问Long", "qwen-long", func(s string) string { return strings.Replace(s, "qwen-long\n", "qwen-long / qwen-plus\n", 1) }},
		{"duplicate flat row", "千问Long", "qwen-long", func(s string) string {
			p, rows, _ := strings.Cut(s, "<tbody>")
			rows, suffix, _ := strings.Cut(rows, "</tbody>")
			return p + "<tbody>" + rows + rows + "</tbody>" + suffix
		}},
		{"flat model spanning two tariffs", "千问Long", "qwen-long", func(s string) string {
			s = strings.Replace(s, `<td style=`, `<td rowSpan={2} style=`, 1)
			return strings.Replace(s, "</tbody>", "<tr><td>0.7元</td><td>3元</td><td>无</td></tr></tbody>", 1)
		}},
		{"conflicting span with valid first value", "千问Long", "qwen-long", func(s string) string {
			return strings.Replace(s, `<td style=`, `<td rowSpan={1} rowSpan={65} style=`, 1)
		}},
		{"short with no output cell", "千问Max", "qwen3.7-max-preview", func(s string) string {
			a, rest, _ := strings.Cut(s, "qwen3.7-max-preview\n")
			r, b, _ := strings.Cut(rest, "</tr>")
			i := strings.Index(r, "12元")
			return a + "qwen3.7-max-preview\n" + r[:i] + "12元</td></tr>" + b
		}},
		{"split tier bound digits", "千问Plus", "qwen3.6-plus-2026-04-02", func(s string) string {
			return strings.ReplaceAll(s, "256K", "2 56K")
		}},
		{"rowspan leaves hole", "千问Plus", "qwen3.6-plus-2026-04-02", func(s string) string {
			return regexp.MustCompile(`(?s)(qwen3\.6-plus-2026-04-02\s*</td>\s*<td[^>]*>\s*0\\<Token≤256K\s*</td>.*?)<td style=\{\{ verticalAlign: "top" \}\}>\s*48元\s*</td>`).ReplaceAllString(s, "$1")
		}},
		{"rowspan past physical rows", "千问Long", "qwen-long", func(s string) string { return strings.Replace(s, `<td style=`, `<td rowSpan={65} style=`, 1) }},
		{"overwide colspan", "千问Long", "qwen-long", func(s string) string {
			return strings.Replace(s, `<td style={{ verticalAlign: "top" }}>`+"\n            <p>无", `<td colSpan={65} style={{ verticalAlign: "top" }}>`+"\n            <p>无", 1)
		}},
		{"duplicate conflicting span", "千问Long", "qwen-long", func(s string) string {
			return strings.Replace(s, `<td style=`, `<td rowSpan={65} rowSpan={1} style=`, 1)
		}},
		{"number split at line break", "千问Long", "qwen-long", func(s string) string { return strings.Replace(s, "0.5元", "0.<br/>5元", 1) }},
		{"number split into two paragraphs", "千问Long", "qwen-long", func(s string) string { return strings.Replace(s, "0.5元", "<p>0.</p><p>5元</p>", 1) }},
		{"invalid mode", "千问Max", "qwen3.7-max-preview", func(s string) string { return strings.Replace(s, "仅思考模式", "仅限加速专属计费", 1) }},
		{"malformed span", "千问Long", "qwen-long", func(s string) string { return strings.Replace(s, `<td style=`, `<td rowSpan={broken} style=`, 1) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var quotes map[string]PriceSyncQuote
			var problems map[string]string
			mutated := mutateAliyunTable(t, doc, tc.heading, tc.edit)
			require.NotPanics(t, func() {
				quotes, problems = parseOfficialAliyun(mutated, officialFixture(t, "aliyun-context-cache.mdx"))
			})
			_, publishable := quotes[tc.model]
			require.False(t, publishable, "%s must be rejected", tc.model)
			require.NotEmpty(t, problems[tc.model])
			require.Contains(t, quotes, "wan2.6-t2i")
		})
	}
}

// The field reader must reject unsafe input itself before indexing any cell.
func TestPriceSyncOfficialAliyunMalformedRateRows(t *testing.T) {
	beijing, err := officialAliyunBeijingTab(officialAliyunSections(string(officialFixture(t, "aliyun-current.mdx")))["千问Long"][0])
	require.NoError(t, err)
	tables, err := officialAliyunRichTables(beijing)
	require.NoError(t, err)
	require.Len(t, tables, 1)
	grid, err := officialAliyunExpandRichTable(tables[0], 4)
	require.NoError(t, err)
	require.Len(t, grid, 2)
	for _, rows := range [][][]*officialAliyunRichCell{nil, {nil}, {grid[1][:2]}, {{grid[1][0], nil, grid[1][2], grid[1][3]}}, {append(grid[1][:4:4], grid[1][3])}} {
		require.NotPanics(t, func() {
			q, issue := officialAliyunTextQuote("qwen-long", "千问Long", rows)
			require.Empty(t, q.Model)
			require.NotEmpty(t, issue)
		})
	}
}

const aliyunCacheFixtureURL = "https://help.aliyun.com/zh/model-studio/context-cache.md?mode=pure"

func collectAliyunFixtures(t *testing.T, price, cache []byte) PriceSyncCollection {
	t.Helper()
	f := &officialFixtureFetcher{bodies: map[string][]byte{officialAliyunURL: price, aliyunCacheFixtureURL: cache}, count: map[string]int{}}
	return newOfficialPriceCache().collect(context.Background(), f, true, time.Now().UTC())
}

func TestPriceSyncOfficialAliyunBeijingCache(t *testing.T) {
	price, cache := officialFixture(t, "aliyun-current.mdx"), officialFixture(t, "aliyun-context-cache.mdx")
	got := collectAliyunFixtures(t, price, cache)
	for _, tc := range []struct {
		sku     string
		reasons []string
	}{
		{"qwen3.7-max-2026-06-08", []string{"explicit", "10%", "implicit", "20%", officialCacheRead}},
		{"qwen3.7-max-2026-05-20", []string{"10%", "20%"}},
		{"qwen3.7-flash-2026-07-15", []string{"10%", "20%"}},
		{"qwen3.7-plus", []string{"10%", "20%", "base input/output=2/8", ">256000 input/output=6/24"}},
		{"qwen3.7-flash", []string{"base input/output=0.2/0.8", ">32000 input/output=0.6/2.4", ">256000 input/output=1.2/4.8"}},
		{"qwen3.8-27b", []string{"10%", "20%", "base input/output=3/12"}},
		{"qwen3.8-max", []string{"write 125%", "explicit hit", "implicit hit", "console", "base input/output=12/36"}},
		{"qwen3.8-max-0902", []string{"write 125%", "console"}},
		{"qwen3.8-2.4t-a95b", []string{"write 125%", "console"}},
		{"qwen3.8-flash", []string{"explicit write", "explicit hit", "implicit hit", "console"}},
	} {
		t.Run(tc.sku, func(t *testing.T) {
			_, published := got.Quotes[tc.sku]
			require.False(t, published, "partial tariff would misbill cache hits")
			for _, want := range tc.reasons {
				require.Contains(t, got.Problems[tc.sku], want)
			}
		})
	}
	// This exact ID is on Beijing's explicit-only list. Bind both 5m
	// components to the input price of EACH tier, not just the first one.
	q := got.Quotes["qwen3.6-plus"]
	assertRates := func(t *testing.T, rates map[string]float64, in, out, write, read float64) {
		t.Helper()
		require.Len(t, rates, 4)
		for k, v := range map[string]float64{officialInput: in, officialOutput: out, officialCacheWrite: write, officialCacheRead: read} {
			require.InDelta(t, v, rates[k], 1e-18, k)
		}
	}
	assertRates(t, q.Rates, 2e-6, 12e-6, 2.5e-6, .2e-6)
	require.Len(t, q.Tiers, 1)
	require.Equal(t, 256000, q.Tiers[0].Threshold)
	require.False(t, q.Tiers[0].Inclusive)
	assertRates(t, q.Tiers[0].Rates, 8e-6, 48e-6, 10e-6, .8e-6)
	for _, v := range []string{fmt.Sprintf("%x", sha256.Sum256(price)), aliyunCacheFixtureURL, fmt.Sprintf("%x", sha256.Sum256(cache))} {
		require.Contains(t, q.Evidence, v)
	}
	require.Equal(t, map[string]float64{officialInput: 2e-6, officialOutput: 12e-6}, got.Quotes["qwen3.6-plus-2026-04-02"].Rates)
	require.Equal(t, map[string]float64{officialInput: 12e-6, officialOutput: 36e-6}, got.Quotes["qwen3.7-max-2026-05-17"].Rates)
}

func TestPriceSyncOfficialAliyunRetiredOmniIsExpectedGap(t *testing.T) {
	const sku = "qwen3.8-omni-flash"
	price := officialFixture(t, "aliyun-current.mdx")
	cache := officialFixture(t, "aliyun-context-cache.mdx")
	retiredRows := regexp.MustCompile("(?m)^\\| `" + regexp.QuoteMeta(sku) + "`[^\\n]*\\n")
	withoutOmni := retiredRows.ReplaceAll(price, nil)
	require.NotEqual(t, price, withoutOmni)
	require.Contains(t, string(withoutOmni), "qwen3.8-omni-flash-realtime")

	got := collectAliyunFixtures(t, withoutOmni, cache)
	require.Empty(t, got.SourceErrors[officialAliyunURL])
	require.NotContains(t, got.Quotes, sku)
	require.Regexp(t, `^expected gap:`, got.Problems[sku])
	require.Equal(t, map[string]float64{officialInput: .5e-6, officialOutput: 2e-6}, got.Quotes["qwen-long"].Rates)
	require.Equal(t, map[string]float64{officialInput: 12e-6, officialOutput: 36e-6}, got.Quotes["qwen3.7-max-preview"].Rates)

	withoutLong := mutateAliyunTable(t, string(withoutOmni), "千问Long", func(table string) string {
		row := regexp.MustCompile(`(?s)<tr>\s*<td[^>]*>\s*qwen-long\s.*?</tr>`)
		return row.ReplaceAllString(table, "")
	})
	got = collectAliyunFixtures(t, withoutLong, cache)
	require.NotContains(t, got.Quotes, "qwen-long")
	require.Contains(t, got.SourceErrors[officialAliyunURL], "incomplete official document: qwen-long:")
}

func TestPriceSyncOfficialAliyunFixedImplicitHit(t *testing.T) {
	price, cache := officialFixture(t, "aliyun-current.mdx"), officialFixture(t, "aliyun-context-cache.mdx")
	parseOmni := func(price, cache []byte) (PriceSyncQuote, error) {
		doc := string(price)
		policy := aliyunCachePolicy{
			explicit: parseAliyunCacheMode(string(cache), "显式缓存", true),
			implicit: parseAliyunCacheMode(string(cache), "隐式缓存", false),
		}
		return officialAliyunOmniQuote(doc, officialAliyunSections(doc)["千问Omni"], policy)
	}
	q, err := parseOmni(price, cache)
	require.NoError(t, err)
	require.Equal(t, "CNY", q.Currency)
	require.Equal(t, "token", q.BillingMode)
	require.Equal(t, map[string]float64{officialInput: .8e-6, officialCacheRead: .1e-6, officialOutput: 2.7e-6}, q.Rates)
	require.Empty(t, q.Tiers)
	for _, tc := range []struct{ name, old, new string }{
		{"wrong deployment", "中国内地       | 0.8元", "国际       | 0.8元"},
		{"swapped hit and input", "**输入单价（每百万Token）** | **缓存命中输入单价（每百万Token）**", "**缓存命中输入单价（每百万Token）** | **输入单价（每百万Token）**"},
		{"short row", "0.1元                   | 2.7元", "2.7元"},
		{"neighboring table with different columns", "| `qwen3.8-omni-flash` | 中国内地", "| `another-model` | 中国内地 | 1元 | 2元 | 3元 |\n\n| **模型 ID（Model ID）** | **服务部署范围** | **输出单价（每百万Token）** | **输入单价（每百万Token）** | **缓存命中输入单价（每百万Token）** |\n| --- | --- | --- | --- | --- |\n| `qwen3.8-omni-flash` | 中国内地"},
		{"duplicate amount", "0.1元                   | 2.7元", "0.1元/0.2元 | 2.7元"},
		{"duplicate SKU", "0.1元                   | 2.7元               |", "0.1元                   | 2.7元               |\n| `qwen3.8-omni-flash` | 中国内地 | 1元 | 2元 | 3元 |"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mutated := mutateAliyunTable(t, string(price), "千问Omni", func(s string) string { return strings.Replace(s, tc.old, tc.new, 1) })
			q, err := parseOmni(mutated, cache)
			require.Error(t, err)
			require.Empty(t, q.Model)
		})
	}
	mutated := strings.Replace(string(cache), "模型价格](/zh/model-studio/model-pricing#4c2e910ce4pcq)", "模型价格](/zh/model-studio/model-pricing#another-model)", 1)
	require.NotEqual(t, string(cache), mutated)
	q, err = parseOmni(price, []byte(mutated))
	require.ErrorContains(t, err, "implicit")
	require.Empty(t, q.Model)
}

func TestPriceSyncOfficialAliyunRegistryFallback(t *testing.T) {
	// The checked-in registry is a real capture. The second case adds a
	// model-level CNY branch in memory as a positive control for precedence.
	baseline := officialFixture(t, "../llm-metadata-all.json")
	var registry map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(baseline, &registry))
	var domestic struct {
		ID     string                     `json:"id"`
		Models map[string]json.RawMessage `json:"models"`
	}
	require.NoError(t, json.Unmarshal(registry["alibaba-cn"], &domestic))
	bodies := map[string][]byte{modelPricingSyncRegistryURL: []byte(`{}`), cnyOfficialDefaultSourceURL: baseline,
		officialAliyunURL: officialFixture(t, "aliyun-current.mdx"), aliyunCacheFixtureURL: officialFixture(t, "aliyun-context-cache.mdx")}
	get := func() PriceSyncCollection {
		v, err := collectPriceSyncV2(context.Background(), &officialFixtureFetcher{bodies: bodies, count: map[string]int{}}, "", &CNYOfficialPricingSettings{Enabled: true})
		require.NoError(t, err)
		return v
	}
	first := get()
	_, published := first.Quotes["qwen3-max"]
	require.False(t, published, "provider CNY alone does not identify a model tariff")
	require.Contains(t, first.Problems["qwen3-max"], "no exact Beijing tariff row")
	for _, sku := range []string{"qwen3-max", "qwen3.7-max", "qwen-long"} {
		var row map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(domestic.Models[sku], &row))
		row["cost"] = json.RawMessage(`{"currency":"CNY","input":17,"output":31,"cache_read":3,"tiers":[{"tier":{"type":"context","size":32000},"input":29,"output":41,"cache_read":7}]}`)
		var cost map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(row["cost"], &cost))
		control := PriceSyncQuote{Model: sku, Currency: "CNY"}
		require.NoError(t, priceSyncV2DecodeTariff(&control, cost), "the positive control must pass the normal currency/unit/tiers validator")
		var err error
		domestic.Models[sku], err = json.Marshal(row)
		require.NoError(t, err)
	}
	var err error
	registry["alibaba-cn"], err = json.Marshal(domestic)
	require.NoError(t, err)
	bodies[cnyOfficialDefaultSourceURL], err = json.Marshal(registry)
	require.NoError(t, err)
	v := get()
	q := v.Quotes["qwen3-max"]
	require.Equal(t, "alibaba-cn", q.Provider, v.Problems["qwen3-max"])
	require.Equal(t, cnyOfficialDefaultSourceURL, q.SourceURL)
	require.Contains(t, q.Evidence, "basellm sha256:")
	require.Equal(t, "CNY", q.Currency)
	require.InDelta(t, 17e-6, q.Rates[officialInput], 1e-18)
	require.Len(t, q.Tiers, 1)
	require.InDelta(t, 7e-6, q.Tiers[0].Rates[officialCacheRead], 1e-18)
	require.NotContains(t, v.Problems, "qwen3-max")
	_, published = v.Quotes["qwen3.7-max"]
	require.False(t, published, "one aggregate read rate cannot describe both billable cache modes")
	require.Contains(t, v.Problems["qwen3.7-max"], officialCacheRead)
	bodies[officialAliyunURL] = mutateAliyunTable(t, string(bodies[officialAliyunURL]), "千问Long", func(table string) string { return strings.Replace(table, "qwen-long\n", "other-archived-sku\n", 1) })
	v = get()
	require.Equal(t, "alibaba-cn", v.Quotes["qwen-long"].Provider, v.Problems["qwen-long"])
}

func TestPriceSyncOfficialAliyunCacheEvidenceChanges(t *testing.T) {
	price, original := officialFixture(t, "aliyun-current.mdx"), string(officialFixture(t, "aliyun-context-cache.mdx"))
	// Change only Beijing's explicit list in memory. Other regions still list
	// the exact same SKU. Its implicit price must follow both Beijing tiers.
	implicitOnly := strings.Replace(original, "千问 Plus：qwen3.7-plus、qwen3.7-plus-2026-05-26", "千问 Plus：qwen3.7-plus-2026-05-26", 1)
	require.NotEqual(t, original, implicitOnly)
	f := &officialFixtureFetcher{bodies: map[string][]byte{officialAliyunURL: price, aliyunCacheFixtureURL: []byte(implicitOnly)}, count: map[string]int{}}
	state := newOfficialPriceCache()
	now := time.Now().UTC()
	first := state.collect(context.Background(), f, true, now)
	q := first.Quotes["qwen3.7-plus"]
	require.InDelta(t, .4e-6, q.Rates[officialCacheRead], 1e-18)
	require.NotContains(t, q.Rates, officialCacheWrite, "automatic misses are ordinary input tokens")
	require.Len(t, q.Tiers, 1)
	require.InDelta(t, 1.2e-6, q.Tiers[0].Rates[officialCacheRead], 1e-18)
	// Restoring the actual source re-introduces the second, incompatible hit
	// price. A prior single-rate quote must not accompany this new evidence.
	f.bodies[aliyunCacheFixtureURL] = []byte(original)
	next := state.collect(context.Background(), f, true, now.Add(time.Minute))
	_, stale := next.Quotes["qwen3.7-plus"]
	require.False(t, stale)
	require.Contains(t, next.Problems["qwen3.7-plus"], "20%")
	changed := strings.Replace(original, "新创建的缓存内容按标准输入单价的 125% 计费", "新创建的缓存内容按标准输入单价的 140% 计费", 1)
	require.NotEqual(t, original, changed)
	g := collectAliyunFixtures(t, price, []byte(changed))
	require.InDelta(t, 2.8e-6, g.Quotes["qwen3.6-plus"].Rates[officialCacheWrite], 1e-18)
	require.NotEqual(t, next.Quotes["qwen3.6-plus"].Evidence, g.Quotes["qwen3.6-plus"].Evidence)
	for _, doc := range []string{"", strings.Replace(original, `<Tab title="华北2（北京）">`, `<Tab title="无北京证据">`, 1), strings.Replace(original, `<Tab title="华北2（北京）">`, `<Tab title="华北2（北京）"></Tab><Tab title="华北2（北京）">`, 1)} {
		v := collectAliyunFixtures(t, price, []byte(doc))
		_, ok := v.Quotes["qwen3.6-plus"]
		require.False(t, ok)
		require.NotEmpty(t, v.Problems["qwen3.6-plus"])
		require.Equal(t, .2, v.Quotes["wan2.6-t2i"].Rates["output_cost_per_image"])
	}
}
