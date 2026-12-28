package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func officialFixture(t *testing.T, name string) []byte {
	t.Helper()
	body, err := os.ReadFile("testdata/price_sync_official/" + name)
	require.NoError(t, err)
	return body
}

func TestPriceSyncOfficialKimi(t *testing.T) {
	for _, tc := range []struct {
		fixture    string
		want, high []float64
	}{
		{"kimi.html", []float64{13e-6, 68e-6, 1.3e-6, 13e-6, 26e-6}, []float64{26e-6, 136e-6, 1.3e-6, 26e-6, 52e-6}},
		{"kimi-changed.html", []float64{19.12e-6, 77.34e-6, 2.21e-6, 21.39e-6, 33.79e-6}, []float64{28.41e-6, 155.87e-6, 3.43e-6, 30.44e-6, 53.94e-6}},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			quotes, problems := parseOfficialKimi(officialFixture(t, tc.fixture))
			require.Empty(t, problems)
			fields := []string{"input_cost_per_token", "output_cost_per_token", "cache_read_input_token_cost", "cache_creation_input_token_cost", "cache_creation_input_token_cost_above_1hr"}
			for i, key := range fields {
				require.InDelta(t, tc.want[i], quotes["kimi-k3.1-pro"].Rates[key], 1e-16, key)
				require.InDelta(t, tc.high[i], quotes["kimi-k3.1-pro-highspeed"].Rates[key], 1e-16, key)
			}
			require.NotContains(t, quotes["kimi-k2.7-code"].Rates, "cache_creation_input_token_cost")
			require.NotContains(t, quotes["kimi-k3.1-pro"].Rates, "cache_creation_input_token_cost_30m")
		})
	}
	_, problems := parseOfficialKimi([]byte(`<table><thead><tr/></thead><tbody/></table>`))
	require.NotEmpty(t, problems["kimi-k3.1-pro"])
}

func TestPriceSyncOfficialDeepSeek(t *testing.T) {
	doc := officialFixture(t, "deepseek.md")
	quotes, problems := parseOfficialDeepSeek(doc)
	flash := quotes["deepseek-flash"]
	require.Equal(t, map[string]float64{"input_cost_per_token": 1e-6, "output_cost_per_token": 4e-6, "cache_read_input_token_cost": .02e-6}, flash.Rates)
	require.Len(t, flash.Windows, 2)
	require.Equal(t, PriceSyncWindow{Timezone: "Asia/Shanghai", Weekdays: []int{1, 2, 3, 4, 5}, Start: "09:00", End: "12:00", ExcludeCNHolidays: true, Rates: map[string]float64{"input_cost_per_token": 2e-6, "output_cost_per_token": 8e-6, "cache_read_input_token_cost": .04e-6}}, flash.Windows[0])
	require.Equal(t, "14:00", flash.Windows[1].Start)
	require.Equal(t, "18:00", flash.Windows[1].End)
	require.Equal(t, flash.Rates, quotes["deepseek-v4-flash"].Rates)
	require.Equal(t, flash.Rates, quotes["deepseek-v4-flash-vision-exp"].Rates)
	require.NotContains(t, quotes, "deepseek-v4.1-flash-1017")
	require.NotEmpty(t, problems["deepseek-v4.1-flash-1017"])
	require.NotContains(t, quotes, "deepseek-v4.1-flash")
	require.NotContains(t, quotes, "deepseek-chat")
	require.NotContains(t, flash.Rates, "cache_creation_input_token_cost")
	require.InDelta(t, 4.5e-6, quotes["deepseek-v4-pro"].Rates["input_cost_per_token"], 1e-16)
	changed := strings.NewReplacer("0.02元", "0.03元", "0.04元", "0.06元", "9:00 - 12:00", "8:15 - 11:30").Replace(string(doc))
	quotes, _ = parseOfficialDeepSeek([]byte(changed))
	require.InDelta(t, .03e-6, quotes["deepseek-flash"].Rates["cache_read_input_token_cost"], 1e-16)
	require.Equal(t, "08:15", quotes["deepseek-flash"].Windows[0].Start)
	quotes, problems = parseOfficialDeepSeek([]byte(strings.Replace(string(doc), "不含中国法定节假日", "含中国法定节假日", 1)))
	require.NotContains(t, quotes, "deepseek-flash")
	require.NotEmpty(t, problems["deepseek-flash"])
	quotes, problems = parseOfficialDeepSeek([]byte(strings.Replace(string(doc), "0.04元", "0.08元", 1)))
	require.NotContains(t, quotes, "deepseek-flash")
	require.Contains(t, problems["deepseek-flash"], "disagree")
	require.Contains(t, quotes, "deepseek-v4-pro")
}

func TestPriceSyncOfficialOpenAI(t *testing.T) {
	docs := map[string][]byte{"gpt-6.2-astra": officialFixture(t, "astra.md"), "gpt-6.2-sol": officialFixture(t, "sol.md")}
	pricing := officialFixture(t, "openai-pricing.md")
	quotes, problems := parseOfficialOpenAI(pricing, docs)
	require.Empty(t, problems)
	for model, want := range map[string][]float64{"gpt-6.2-astra": {10e-6, 20e-6, 20e-6, 40e-6, 60e-6}, "gpt-6.2-sol": {2.5e-6, 5e-6, 5e-6, 10e-6, 15e-6}} {
		q := quotes[model]
		require.InDelta(t, want[0], q.Rates["cache_creation_input_token_cost_30m"], 1e-16)
		require.InDelta(t, want[1], q.Rates["cache_creation_input_token_cost_12h"], 1e-16)
		require.NotContains(t, q.Rates, "cache_creation_input_token_cost_above_1hr")
		require.NotContains(t, q.Rates, "cache_creation_input_token_cost")
		require.Len(t, q.Tiers, 1)
		require.Equal(t, 272000, q.Tiers[0].Threshold)
		require.False(t, q.Tiers[0].Inclusive)
		require.InDelta(t, want[2], q.Tiers[0].Rates["cache_creation_input_token_cost_30m"], 1e-16)
		require.InDelta(t, want[3], q.Tiers[0].Rates["cache_creation_input_token_cost_12h"], 1e-16)
		require.InDelta(t, want[4], q.Tiers[0].Rates["output_cost_per_token"], 1e-16)
	}
	docs["gpt-6.2-astra"] = []byte(strings.Replace(string(docs["gpt-6.2-astra"]), "$20 per million", "$21 per million", 1))
	quotes, problems = parseOfficialOpenAI(pricing, docs)
	require.NotContains(t, quotes, "gpt-6.2-astra")
	require.Contains(t, problems["gpt-6.2-astra"], "disagree")
	require.Contains(t, quotes, "gpt-6.2-sol")
}

func TestPriceSyncOfficialOpenAICurrent(t *testing.T) {
	const contextRule = "For models and service tiers with **Long** rates, use **Short** for requests with up to 272,000 input tokens, including cached input. Above 272,000 input tokens, Long rates apply to all input and output tokens in that request."
	const astraRow = "| gpt-6.2-astra | $8.00 | $40.00 | $0.40 | $10.00 | $20.00 | $16.00 | $60.00 | $0.80 | $20.00 | $40.00 |"
	const specialized = "<a id=\"specialized-models\"></a>"
	pricing := string(officialFixture(t, "openai-pricing-current.md"))
	bodies := priceCoverageOfficialBodies(t)
	bodies[officialOpenAIURL] = []byte(pricing)
	quotes, problems, err := loadOfficialOpenAI(context.Background(), priceCoverageFetcher(bodies))
	require.NoError(t, err)
	require.Empty(t, problems)
	require.Len(t, quotes, 2)
	for _, tc := range []struct {
		model string
		short map[string]float64
		long  map[string]float64
	}{
		{
			model: "gpt-6.2-astra",
			short: map[string]float64{officialInput: 8e-6, officialOutput: 40e-6, officialCacheRead: 0.40e-6, officialCache30m: 10e-6, officialCache12h: 20e-6},
			long:  map[string]float64{officialInput: 16e-6, officialOutput: 60e-6, officialCacheRead: 0.80e-6, officialCache30m: 20e-6, officialCache12h: 40e-6},
		},
		{
			model: "gpt-6.2-sol",
			short: map[string]float64{officialInput: 2e-6, officialOutput: 10e-6, officialCacheRead: 0.10e-6, officialCache30m: 2.5e-6, officialCache12h: 5e-6},
			long:  map[string]float64{officialInput: 4e-6, officialOutput: 15e-6, officialCacheRead: 0.20e-6, officialCache30m: 5e-6, officialCache12h: 10e-6},
		},
	} {
		q := quotes[tc.model]
		require.Equal(t, tc.model, q.Model)
		require.Equal(t, "openai", q.Provider)
		require.Equal(t, "USD", q.Currency)
		require.Equal(t, "token", q.BillingMode)
		require.InDeltaMapValues(t, tc.short, q.Rates, 1e-16)
		require.Len(t, q.Tiers, 1)
		require.Equal(t, 272000, q.Tiers[0].Threshold)
		require.False(t, q.Tiers[0].Inclusive)
		require.InDeltaMapValues(t, tc.long, q.Tiers[0].Rates, 1e-16)
		require.Equal(t, officialOpenAIURL+"#standard-pricing-data", q.SourceURL)
		require.Contains(t, q.Evidence, "model_rule="+officialOpenAIModelURL(tc.model)+"; sha256:")
	}
	for _, tc := range []struct {
		name, from, to, why string
	}{
		{"no-boundary", contextRule, "", "context boundary"},
		{"conflicting-counts", "Above 272,000", "Above 273,000", "conflicting"},
		{"invalid-grouping", "Above 272,000", "Above 27,2000", "context boundary"},
		{"excludes-cache", "including cached input", "excluding cached input", "context boundary"},
		{"only-excess-tokens", "all input and output tokens in that request", "input tokens above the threshold", "context boundary"},
		{"duplicate-boundary", contextRule, contextRule + "\nShort context: ≤272K input tokens. Long context: >272K input tokens.", "ambiguous"},
		{"duplicate-table", "### Fast pricing data", "### Standard pricing data", "ambiguous"},
		{"missing-flagship-unit", "    Prices per 1M tokens.", "    Prices per 1K tokens.", "per-million-token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Contains(t, pricing, tc.from)
			bodies[officialOpenAIURL] = []byte(strings.Replace(pricing, tc.from, tc.to, 1))
			quotes, problems, err := loadOfficialOpenAI(context.Background(), priceCoverageFetcher(bodies))
			require.NoError(t, err)
			require.Empty(t, quotes)
			for _, model := range officialOpenAIModels {
				require.Contains(t, problems[model], tc.why)
			}
		})
	}
	t.Run("never-reuses-a-neighbor-or-other-tier", func(t *testing.T) {
		bodies[officialOpenAIURL] = []byte(strings.Replace(pricing, astraRow, "", 1))
		quotes, problems, err := loadOfficialOpenAI(context.Background(), priceCoverageFetcher(bodies))
		require.NoError(t, err)
		require.NotContains(t, quotes, "gpt-6.2-astra")
		require.Contains(t, problems["gpt-6.2-astra"], "exact USD Standard")
		require.Contains(t, quotes, "gpt-6.2-sol")
	})
	t.Run("ignores-separate-pricing-categories", func(t *testing.T) {
		bodies[officialOpenAIURL] = []byte(strings.Replace(pricing, specialized, specialized+"\n"+contextRule+"\n### Standard pricing data", 1))
		quotes, problems, err := loadOfficialOpenAI(context.Background(), priceCoverageFetcher(bodies))
		require.NoError(t, err)
		require.Empty(t, problems)
		require.Len(t, quotes, 2)
	})
}

func TestPriceSyncOfficialAliyunCurrentTextFamilies(t *testing.T) {
	body := officialFixture(t, "aliyun-current.mdx")
	require.Contains(t, string(body), "## 阶梯计费规则")
	require.Contains(t, string(body), "计费区间中的 K 表示 1,000")
	require.Contains(t, string(body), "上下文缓存")
	require.Contains(t, string(body), `<Tab title="华北2（北京）">`)
	require.Contains(t, string(body), "输入单价（每百万Token）")
	quotes, problems := parseOfficialAliyun(body, officialFixture(t, "aliyun-context-cache.mdx"))
	wantModels := []string{"qwen3.6-plus", "qwen3.6-plus-2026-04-02", "qwen3.7-max-preview", "qwen3.7-max-2026-05-17", "qwen-flash-2025-07-28", "qwen-long"}
	for _, model := range wantModels {
		require.NotContains(t, problems, model)
		require.Equal(t, "alibaba", quotes[model].Provider, model)
		require.Equal(t, "CNY", quotes[model].Currency, model)
		require.Equal(t, "token", quotes[model].BillingMode, model)
	}
	// The dated SKU is absent from both Beijing cache lists, independently
	// of its undated counterpart's explicit-cache terms.
	require.Equal(t, map[string]float64{officialInput: 2e-6, officialOutput: 12e-6}, quotes["qwen3.6-plus-2026-04-02"].Rates)
	require.Equal(t, []PriceSyncTier{{Threshold: 256000, Rates: map[string]float64{officialInput: 8e-6, officialOutput: 48e-6}}}, quotes["qwen3.6-plus-2026-04-02"].Tiers)
	require.Equal(t, map[string]float64{officialInput: .15e-6, officialOutput: 1.5e-6}, quotes["qwen-flash-2025-07-28"].Rates)
	require.Equal(t, []PriceSyncTier{
		{Threshold: 128000, Rates: map[string]float64{officialInput: .6e-6, officialOutput: 6e-6}},
		{Threshold: 256000, Rates: map[string]float64{officialInput: 1.2e-6, officialOutput: 12e-6}},
	}, quotes["qwen-flash-2025-07-28"].Tiers)
	require.Equal(t, map[string]float64{officialInput: 12e-6, officialOutput: 36e-6}, quotes["qwen3.7-max-preview"].Rates)
	require.Empty(t, quotes["qwen3-max"], "do not alias this absent SKU to a neighboring Qwen model")
	require.Contains(t, problems["qwen3-max"], "exact")
	require.Equal(t, map[string]float64{officialInput: .5e-6, officialOutput: 2e-6}, quotes["qwen-long"].Rates, "the Batch endpoint has its own tariff; ordinary realtime calls pay list price")
	require.NotContains(t, problems, "qwen-long")

	for model, why := range map[string]string{
		"qwen-flash":              "cache",
		"qwen3.7-plus":            "cache",
		"qwen3.7-plus-2026-05-26": "cache",
		"qwen3.7-max":             "cache",
		"qwen3.7-flash":           "cache",
		"qwen3.8-max":             "cache",
		"qwen3.8-max-0902":        "cache",
		"qwen3.8-flash":           "cache",
		"qwen3.8-2.4t-a95b":       "cache",
		"qwen3.8-27b":             "cache",
	} {
		require.Empty(t, quotes[model], "%s has a documented tariff dimension the quote schema cannot represent: %s", model, why)
		require.Contains(t, problems[model], why, model)
	}
}

func TestPriceSyncOfficialAliyunCurrentTextFamilyCoverageAndErrors(t *testing.T) {
	body := officialFixture(t, "aliyun-current.mdx")
	quotes, problems := parseOfficialAliyun(body, officialFixture(t, "aliyun-context-cache.mdx"))
	models := []string{
		"qwen-flash", "qwen-flash-2025-07-28", "qwen-long", "qwen3-max",
		"qwen3.6-plus", "qwen3.6-plus-2026-04-02",
		"qwen3.7-flash", "qwen3.7-flash-2026-07-15",
		"qwen3.7-max", "qwen3.7-max-2026-05-17", "qwen3.7-max-2026-05-20", "qwen3.7-max-2026-06-08", "qwen3.7-max-preview",
		"qwen3.7-plus", "qwen3.7-plus-2026-05-26",
		"qwen3.8-2.4t-a95b", "qwen3.8-27b", "qwen3.8-flash", "qwen3.8-max", "qwen3.8-max-0902",
	}
	for _, model := range models {
		_, hasQuote := quotes[model]
		_, hasProblem := problems[model]
		require.NotEqual(t, hasQuote, hasProblem, "%s must have exactly one of a complete quote or a diagnosed gap", model)
	}
	brokenDoc := string(body)
	plusStart := strings.Index(brokenDoc, "### 千问Plus")
	require.NotEqual(t, -1, plusStart)
	plusEndRel := strings.Index(brokenDoc[plusStart+len("### 千问Plus"):], "### ")
	require.NotEqual(t, -1, plusEndRel)
	plusEnd := plusStart + len("### 千问Plus") + plusEndRel
	brokenSection := strings.Replace(brokenDoc[plusStart:plusEnd], "模型 ID（Model ID）", "未知列名", 1)
	brokenDoc = brokenDoc[:plusStart] + brokenSection + brokenDoc[plusEnd:]
	badCollection := newOfficialPriceCache().collect(context.Background(), &officialFixtureFetcher{bodies: map[string][]byte{
		officialAliyunURL: []byte(brokenDoc), officialAliyunCacheURL: officialFixture(t, "aliyun-context-cache.mdx"),
	}, count: map[string]int{}, err: map[string]error{}}, true, time.Now().UTC())
	require.Contains(t, badCollection.SourceErrors[officialAliyunURL], "incomplete official document")
	collection := newOfficialPriceCache().collect(context.Background(), &officialFixtureFetcher{bodies: map[string][]byte{
		officialAliyunURL: body, officialAliyunCacheURL: officialFixture(t, "aliyun-context-cache.mdx"),
	}, count: map[string]int{}, err: map[string]error{}}, true, time.Now().UTC())
	require.NotContains(t, collection.SourceErrors, officialAliyunURL, "the explicitly diagnosed expected Qwen gaps must not look like an unavailable source")
	require.Contains(t, collection.Problems["qwen3-max"], "exact")
}

func TestPriceSyncOfficialAliyun(t *testing.T) {
	body := officialFixture(t, "aliyun.mdx")
	quotes, problems := parseOfficialAliyun(body, officialFixture(t, "aliyun-context-cache.mdx"))
	want := map[string]struct {
		mode, key string
		rate      float64
	}{
		"qwen3-asr-flash":           {"per_second", "cost_per_second", .00022},
		"qwen3-asr-flash-filetrans": {"per_second", "cost_per_second", .00022},
		"qwen3-asr-flash-realtime":  {"per_second", "cost_per_second", .00033},
		"wan2.6-t2i":                {"per_image", "output_cost_per_image", .2},
		"facechain-finetune":        {"per_request", "cost_per_request", 2.5},
	}
	for model, v := range want {
		q := quotes[model]
		require.Equal(t, v.mode, q.BillingMode, model)
		require.Equal(t, map[string]float64{v.key: v.rate}, q.Rates, model)
	}
	require.NotContains(t, quotes, "qwen-image-3.0-pro")
	require.Contains(t, problems["qwen-image-3.0-pro"], "input")
	require.NotContains(t, quotes, "happyoyster-1.0-adventure")
	require.Contains(t, problems["happyoyster-1.0-adventure"], "mixed")
	quotes, problems = parseOfficialAliyun([]byte(strings.Replace(string(body), `<Tab title="华北2（北京）">`, `<Tab title="华东1（杭州）">`, 1)), nil)
	require.NotContains(t, quotes, "qwen3-asr-flash")
	require.Contains(t, problems["qwen3-asr-flash"], "Beijing")
	require.Contains(t, quotes, "wan2.6-t2i")
}

func TestPriceSyncOfficialRetainsCompleteQuoteAndBacksOffIndependently(t *testing.T) {
	now := time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC)
	f := &officialFixtureFetcher{bodies: map[string][]byte{
		officialKimiURL: officialFixture(t, "kimi.html"), officialDeepSeekURL: officialFixture(t, "deepseek.md"), officialAliyunURL: officialFixture(t, "aliyun-current.mdx"), officialAliyunCacheURL: officialFixture(t, "aliyun-context-cache.mdx"), officialOpenAIURL: officialFixture(t, "openai-pricing.md"),
		officialOpenAIModelURL("gpt-6.2-astra"): officialFixture(t, "astra.md"), officialOpenAIModelURL("gpt-6.2-sol"): officialFixture(t, "sol.md"),
	}, count: map[string]int{}, err: map[string]error{}}
	state := newOfficialPriceCache()
	first := state.collect(context.Background(), f, true, now)
	require.Empty(t, first.SourceErrors)
	require.Equal(t, now, first.Quotes["kimi-k3.1-pro"].VerifiedAt)
	require.Contains(t, first.Quotes["gpt-6.2-astra"].Evidence, "sha256:")
	first.Quotes["kimi-k3.1-pro"].Rates["input_cost_per_token"] = 0 // caller must not be able to mutate cache
	f.bodies[officialKimiURL] = []byte(strings.Replace(string(f.bodies[officialKimiURL]), "¥52.00 / MTok", "-", 1))
	f.err[officialDeepSeekURL] = errors.New("HTTP 503")
	next := state.collect(context.Background(), f, true, now.Add(time.Minute))
	require.Contains(t, next.SourceErrors[officialDeepSeekURL], "503")
	require.Contains(t, next.SourceErrors[officialKimiURL], "incomplete")
	require.Equal(t, now, next.Quotes["deepseek-flash"].VerifiedAt)
	require.Equal(t, now, next.Quotes["kimi-k3.1-pro-highspeed"].VerifiedAt)
	require.InDelta(t, 52e-6, next.Quotes["kimi-k3.1-pro-highspeed"].Rates["cache_creation_input_token_cost_above_1hr"], 1e-16)
	require.InDelta(t, 13e-6, next.Quotes["kimi-k3.1-pro"].Rates["input_cost_per_token"], 1e-16)
	require.Equal(t, now.Add(time.Minute), next.Quotes["gpt-6.2-astra"].VerifiedAt)
	f.bodies[officialKimiURL] = officialFixture(t, "kimi-changed.html")
	during := state.collect(context.Background(), f, true, now.Add(time.Minute+time.Second))
	require.Contains(t, during.SourceErrors[officialKimiURL], "backoff")
	require.Equal(t, 2, f.count[officialKimiURL])
	require.Equal(t, 3, f.count[officialOpenAIURL])
	recovered := state.collect(context.Background(), f, true, now.Add(20*time.Minute))
	require.NotContains(t, recovered.SourceErrors, officialKimiURL)
	require.InDelta(t, 19.12e-6, recovered.Quotes["kimi-k3.1-pro"].Rates["input_cost_per_token"], 1e-16)
	require.NotEqual(t, first.Quotes["kimi-k3.1-pro"].Evidence, recovered.Quotes["kimi-k3.1-pro"].Evidence)
	onlyUSD := newOfficialPriceCache().collect(context.Background(), f, false, now)
	require.Empty(t, onlyUSD.NativeModels)
	require.Equal(t, 2, len(onlyUSD.Quotes))
}

type officialFixtureFetcher struct {
	mu     sync.Mutex
	bodies map[string][]byte
	count  map[string]int
	err    map[string]error
}

func (f *officialFixtureFetcher) FetchPricingJSON(_ context.Context, url string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count[url]++
	if err := f.err[url]; err != nil {
		return nil, err
	}
	if body := f.bodies[url]; body != nil {
		return body, nil
	}
	return nil, fmt.Errorf("unexpected URL %s", url)
}

type officialTestTransport func(*http.Request) (*http.Response, error)

func (r officialTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return r(req)
}

func TestPriceSyncOfficialHTTPBounds(t *testing.T) {
	ctx := context.Background()
	var requested []string
	client := &http.Client{Transport: officialTestTransport(func(req *http.Request) (*http.Response, error) {
		requested = append(requested, req.URL.String())
		require.Equal(t, http.MethodGet, req.Method)
		require.Equal(t, "", req.Header.Get("Cookie"))
		_, hasDeadline := req.Context().Deadline()
		require.True(t, hasDeadline)
		response := &http.Response{StatusCode: 200, Header: make(http.Header), ContentLength: -1, Body: io.NopCloser(strings.NewReader("abcdef"))}
		switch req.URL.String() {
		case officialKimiURL:
			require.Equal(t, "text/html", req.Header.Get("Accept"))
		case officialDeepSeekURL:
			require.Equal(t, "text/markdown", req.Header.Get("Accept"))
			response.StatusCode = 302
			response.Header.Set("Location", "https://example.invalid/")
		case modelPricingSyncRegistryURL:
			require.Equal(t, "application/json", req.Header.Get("Accept"))
		default:
			t.Errorf("unexpected network request to %s", req.URL)
		}
		return response, nil
	})}
	_, err := FetchOfficialPricingDocument(ctx, client, "https://example.invalid/", 8)
	require.ErrorContains(t, err, "allowlist")
	_, err = FetchOfficialPricingDocument(ctx, client, officialDeepSeekURL, 8)
	require.ErrorContains(t, err, "HTTP 302")
	_, err = FetchOfficialPricingDocument(ctx, client, officialKimiURL, 5)
	require.ErrorContains(t, err, "exceeds 5 bytes")
	body, err := FetchOfficialPricingDocument(ctx, client, modelPricingSyncRegistryURL, 6)
	require.NoError(t, err)
	require.Equal(t, "abcdef", string(body))
	require.Equal(t, []string{officialDeepSeekURL, officialKimiURL, modelPricingSyncRegistryURL}, requested)
}

func TestPriceSyncOfficialPublicGET(t *testing.T) {
	proxy := os.Getenv("PRICE_SYNC_OFFICIAL_READONLY_PROXY")
	if proxy == "" {
		t.Skip("set PRICE_SYNC_OFFICIAL_READONLY_PROXY to exercise actual public sources")
	}
	proxyURL, err := url.Parse(proxy)
	require.NoError(t, err)
	base, ok := http.DefaultTransport.(*http.Transport)
	require.True(t, ok)
	transport := base.Clone()
	transport.Proxy = http.ProxyURL(proxyURL)
	t.Cleanup(transport.CloseIdleConnections)
	fetcher := modelPricingSyncHTTPFetcher{client: &http.Client{Transport: transport}}
	collection := newOfficialPriceCache().collect(context.Background(), fetcher, true, time.Now().UTC())
	for endpoint, issue := range collection.SourceErrors {
		t.Errorf("%s: %s", endpoint, issue)
	}
	for model, why := range collection.Problems {
		t.Logf("gap %s: %s", model, why)
	}
	for _, model := range []string{"kimi-k3.1-pro", "kimi-k3.1-pro-highspeed", "deepseek-flash", "qwen3-asr-flash", "facechain-finetune", "wan2.6-t2i", "gpt-6.2-astra", "gpt-6.2-sol"} {
		quote, ok := collection.Quotes[model]
		if !ok {
			t.Errorf("missing %s: %s", model, collection.Problems[model])
			continue
		}
		t.Logf("%s %s/%s %s normal=%v tiers=%v windows=%v", model, quote.Currency, quote.BillingMode, quote.Evidence, quote.Rates, quote.Tiers, quote.Windows)
	}
}
