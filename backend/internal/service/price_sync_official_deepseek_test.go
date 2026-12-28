package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const deepSeekCurrentFixtureSKU = "deepseek-v4.1-flash-1214"

func TestPriceSyncOfficialDeepSeekDatedFlash(t *testing.T) {
	doc := string(officialFixture(t, "deepseek-current.md"))
	quotes, problems := parseOfficialDeepSeek([]byte(doc))
	current := quotes[deepSeekCurrentFixtureSKU]
	require.Equal(t, deepSeekCurrentFixtureSKU, current.Model, problems)
	require.Equal(t, "CNY", current.Currency)
	require.Equal(t, map[string]float64{officialInput: 1e-6, officialOutput: 4e-6, officialCacheRead: .02e-6}, current.Rates)
	require.Equal(t, quotes[officialDeepSeekFlash].Windows, current.Windows)
	require.Equal(t, "tariff_for=deepseek-flash; backend_version="+deepSeekCurrentFixtureSKU, current.Evidence)
	for _, alias := range []string{"deepseek-v4-flash", "deepseek-v4-flash-vision-exp"} {
		require.Equal(t, current.Rates, quotes[alias].Rates)
	}
	require.NotContains(t, quotes, "deepseek-v4.1-flash")
	require.NotContains(t, quotes, "deepseek-v4.1-flash-1017")

	for _, tc := range []struct{ name, doc string }{
		{"different table version", strings.Replace(doc, "DeepSeek-V4.1-Flash-1214", "DeepSeek-V4.1-Flash-1215", 1)},
		{"different version in upgrade note", strings.Replace(doc, "现已升级为 DeepSeek-V4.1-Flash-1214", "现已升级为 DeepSeek-V4.1-Flash-1215", 1)},
		{"different version in alias note", strings.Replace(doc, "请求由 DeepSeek-V4.1-Flash-1214", "请求由 DeepSeek-V4.1-Flash-1215", 1)},
		{"wrong footnote number", strings.Replace(doc, "deepseek-flash(1)", "deepseek-flash(9)", 1)},
		{"duplicate footnote number", strings.Replace(doc, "(3) 更多并发限制", "(1) 更多并发限制", 1)},
		{"conflicting API column", strings.Replace(doc, "| deepseek-v4-pro ", "| DeepSeek-V4.1-Flash-1214 ", 1)},
		{"same version in Pro column", strings.Replace(doc, "DeepSeek-V4-Pro-0813", "DeepSeek-V4.1-Flash-1214", 1)},
		{"current version listed as retired", strings.Replace(doc, "旧模型名 `deepseek-v4-flash`", "旧模型名 `deepseek-v4.1-flash-1214`", 1)},
		{"historical version", strings.ReplaceAll(doc, "Flash-1214", "Flash-1017")},
		{"undated model", strings.ReplaceAll(doc, "Flash-1214", "Flash")},
		{"invalid date", strings.ReplaceAll(doc, "Flash-1214", "Flash-1332")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			quotes, _ := parseOfficialDeepSeek([]byte(tc.doc))
			require.Contains(t, quotes, officialDeepSeekFlash)
			for model := range quotes {
				require.False(t, officialDeepSeekDatedFlash.MatchString(model), model)
			}
		})
	}
}

func TestPriceSyncOfficialDeepSeekDatedFlashCollection(t *testing.T) {
	ctx := context.Background()
	bodies := priceCoverageOfficialBodies(t)
	bodies[officialDeepSeekURL] = officialFixture(t, "deepseek-current.md")
	bodies[modelPricingSyncRegistryURL] = []byte(`{"tencent-tokenhub":{"id":"tencent-tokenhub","models":{
		"deepseek-v4.1-flash-1214":{"id":"deepseek-v4.1-flash-1214","cost":{"input":0.15,"output":0.6,"cache_read":0.003}},
		"deepseek-v4.1-flash-1214-fast":{"id":"deepseek-v4.1-flash-1214-fast","cost":{"input":0.3,"output":1.2}},
		"tencent/deepseek-v4.1-flash-1214":{"id":"tencent/deepseek-v4.1-flash-1214","cost":{"input":0.3,"output":1.2}}
	}}}`)
	bodies[cnyOfficialDefaultSourceURL] = []byte(`{"alibaba-cn":{"id":"alibaba-cn","models":{
		"deepseek-v4.1-flash-1214":{"id":"deepseek-v4.1-flash-1214","cost":{"currency":"CNY","input":9,"output":18}},
		"deepseek-v4.1-flash-1017":{"id":"deepseek-v4.1-flash-1017","cost":{"currency":"CNY","input":9,"output":18}}
	}}}`)
	got, err := collectPriceSyncV2(ctx, priceCoverageFetcher(bodies), "", &CNYOfficialPricingSettings{Enabled: true})
	require.NoError(t, err)
	q := got.Quotes[deepSeekCurrentFixtureSKU]
	require.True(t, got.NativeModels[deepSeekCurrentFixtureSKU])
	require.True(t, officialDeepSeekVersionQuote(q), q)
	require.Equal(t, 1e-6, q.Rates[officialInput])
	require.NotEmpty(t, q.VerifiedAt)
	require.Contains(t, q.Evidence, "region=CN; sha256:")
	require.NotContains(t, got.Problems, deepSeekCurrentFixtureSKU)
	for _, model := range []string{"deepseek-v4.1-flash", "deepseek-v4.1-flash-1017", "deepseek-v4.1-flash-1214-fast", "tencent/deepseek-v4.1-flash-1214"} {
		require.NotContains(t, got.Quotes, model)
	}

	got, err = collectPriceSyncV2(ctx, priceCoverageFetcher(bodies), "", &CNYOfficialPricingSettings{Enabled: false})
	require.NoError(t, err)
	require.NotContains(t, got.Quotes, deepSeekCurrentFixtureSKU)
}

func TestPriceSyncOfficialDeepSeekDatedFlashRequiresVersionEvidence(t *testing.T) {
	q := officialQuote(deepSeekCurrentFixtureSKU, "deepseek", "CNY", "token", map[string]float64{officialInput: 1e-6, officialOutput: 4e-6})
	q.VerifiedAt = time.Now().UTC()
	q.SourceURL = officialDeepSeekURL
	q.Evidence = "region=CN; sha256:fixture"
	for _, tc := range []struct {
		name string
		edit func(*PriceSyncQuote)
	}{
		{"missing serving version evidence", func(*PriceSyncQuote) {}},
		{"other endpoint", func(q *PriceSyncQuote) {
			q.SourceURL = officialAliyunURL
			q.Evidence += "; " + officialDeepSeekVersionEvidence(q.Model)
		}},
		{"other owner", func(q *PriceSyncQuote) {
			q.Provider = "alibaba"
			q.Evidence += "; " + officialDeepSeekVersionEvidence(q.Model)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := q
			tc.edit(&candidate)
			out, source := newOfficialCollection(), newOfficialCollection()
			source.Quotes[candidate.Model] = candidate
			collector := priceSyncV2Collector{result: &out}
			collector.mergeSupplements(source)
			require.NotContains(t, out.Quotes, candidate.Model)
			require.Contains(t, out.Problems[candidate.Model], "exact-SKU tariff")
		})
	}
}

func TestPriceSyncOfficialDeepSeekDatedFlashCacheRotation(t *testing.T) {
	ctx := context.Background()
	source := officialSimpleSource(officialDeepSeekURL, "CN", officialDeepSeekModels, parseOfficialDeepSeek)
	cache := newOfficialPriceCache()
	state := &officialSourceState{}
	doc := officialFixture(t, "deepseek-current.md")
	f := &officialFixtureFetcher{bodies: map[string][]byte{officialDeepSeekURL: doc}, count: map[string]int{}, err: map[string]error{}}
	now := time.Now().UTC()
	first := cache.collectSource(ctx, f, source, state, now)
	old := first.Quotes[deepSeekCurrentFixtureSKU]
	require.Equal(t, now, old.VerifiedAt)
	f.err[officialDeepSeekURL] = errors.New("temporary outage")
	outage := cache.collectSource(ctx, f, source, state, now.Add(time.Minute))
	require.Equal(t, old, outage.Quotes[deepSeekCurrentFixtureSKU])
	require.Contains(t, outage.SourceErrors[officialDeepSeekURL], "temporary outage")
	require.Empty(t, priceSyncDeepSeekVersionSuperseded(&old, officialDeepSeekCurrentVersion(outage.Quotes)))
	delete(f.err, officialDeepSeekURL)
	const nextSKU = "deepseek-v4.2-flash-0110"
	f.bodies[officialDeepSeekURL] = []byte(strings.ReplaceAll(string(doc), "V4.1-Flash-1214", "V4.2-Flash-0110"))
	next := cache.collectSource(ctx, f, source, state, now.Add(2*time.Minute))
	require.Empty(t, next.SourceErrors)
	require.NotContains(t, next.Quotes, deepSeekCurrentFixtureSKU)
	require.NotContains(t, state.good, deepSeekCurrentFixtureSKU)
	require.True(t, next.NativeModels[nextSKU])
	require.True(t, officialDeepSeekVersionQuote(next.Quotes[nextSKU]))
	reason := priceSyncDeepSeekVersionSuperseded(&old, officialDeepSeekCurrentVersion(next.Quotes))
	require.Contains(t, reason, nextSKU)
	require.True(t, officialContradictedTariff(reason))

	f.bodies[officialDeepSeekURL] = []byte(strings.Replace(string(f.bodies[officialDeepSeekURL]), "DeepSeek-V4-Pro-0813", "DeepSeek-V4.2-Flash-0110", 1))
	conflict := cache.collectSource(ctx, f, source, state, now.Add(3*time.Minute))
	require.NotContains(t, conflict.Quotes, nextSKU)
	require.NotContains(t, state.good, nextSKU)
	require.True(t, officialContradictedTariff(conflict.Problems[nextSKU]))
}

func TestPriceSyncOfficialDeepSeekDatedFlashManualAndRestore(t *testing.T) {
	ctx := context.Background()
	store := &publishTestStore{}
	s, billing := publishFixture(t, store)
	cfg := publishConfig(t, s)
	cfg.Enabled = true
	cfg.ManualOverrides[deepSeekCurrentFixtureSKU] = publishManual(t, `{"input":1,"output":4,"cache_read":0.02}`)
	publishSet(t, s, cfg)
	bodies := priceCoverageOfficialBodies(t)
	bodies[officialDeepSeekURL] = officialFixture(t, "deepseek-current.md")
	s.cfg.Collector, s.fetcher = collectPriceSyncV2, priceCoverageFetcher(bodies)
	_, err := s.Sync(ctx)
	require.NoError(t, err)
	row := s.active.Models[deepSeekCurrentFixtureSKU]
	require.Equal(t, "manual", row.Mode)
	require.Equal(t, "SITE", row.Effective.Currency)
	require.True(t, officialDeepSeekVersionQuote(*row.Auto))

	pricing := func(at time.Time) *CostBreakdown {
		t.Helper()
		cost, err := billing.CalculateCostUnified(CostInput{Ctx: ctx, Model: deepSeekCurrentFixtureSKU,
			Tokens:         UsageTokens{InputTokens: 1_000_000, OutputTokens: 1_000_000, CacheReadTokens: 1_000_000},
			RateMultiplier: 1, PricingAt: at})
		require.NoError(t, err)
		return cost
	}
	peak := time.Date(2026, 12, 15, 2, 0, 0, 0, time.UTC)
	require.InDelta(t, 5.02, pricing(peak).ActualCost, 1e-9)
	cfg = publishConfig(t, s)
	delete(cfg.ManualOverrides, deepSeekCurrentFixtureSKU)
	_, err = s.SavePublishedSettings(ctx, cfg)
	require.NoError(t, err)
	row = s.active.Models[deepSeekCurrentFixtureSKU]
	require.Equal(t, "auto", row.Mode)
	require.Equal(t, "CNY", row.Effective.Currency)
	require.InDelta(t, 10.04, pricing(peak).ActualCost, 1e-9)
	require.InDelta(t, 5.02, pricing(peak.Add(3*time.Hour)).ActualCost, 1e-9)

	// Install a manual card after automatic pricing has been verified, so both
	// the plain and manual states have a prior dated Auto that can be retired.
	manualStore := &publishTestStore{raw: append([]byte(nil), store.raw...)}
	manual, _ := publishFixture(t, manualStore)
	manualCfg := publishConfig(t, manual)
	manualCfg.ManualOverrides[deepSeekCurrentFixtureSKU] = publishManual(t, `{"input":1,"output":4,"cache_read":0.02}`)
	publishSet(t, manual, manualCfg)
	require.NotNil(t, manual.active.Models[deepSeekCurrentFixtureSKU].Auto)

	// A fresh observer reads the old published quote even though its collector
	// has no previous source cache. The new official version retires that price.
	s, _ = publishFixture(t, s.cfg.Store)
	cfg = publishConfig(t, s)
	require.Empty(t, cfg.ManualOverrides)
	const nextSKU = "deepseek-v4.2-flash-0110"
	bodies[officialDeepSeekURL] = []byte(strings.ReplaceAll(string(bodies[officialDeepSeekURL]), "V4.1-Flash-1214", "V4.2-Flash-0110"))
	s.cfg.Collector, s.fetcher = collectPriceSyncV2, priceCoverageFetcher(bodies)
	_, err = s.Sync(ctx)
	require.NoError(t, err)
	old := s.active.Models[deepSeekCurrentFixtureSKU]
	require.Nil(t, old.Auto)
	require.Nil(t, old.Effective)
	require.Contains(t, old.Issue, nextSKU)
	require.True(t, s.pricing.IsModelWithheld(deepSeekCurrentFixtureSKU))
	require.Equal(t, "CNY", s.active.Models[nextSKU].Effective.Currency)

	manual.cfg.Collector, manual.fetcher = collectPriceSyncV2, priceCoverageFetcher(bodies)
	_, err = manual.Sync(ctx)
	require.NoError(t, err)
	old = manual.active.Models[deepSeekCurrentFixtureSKU]
	require.Nil(t, old.Auto)
	require.Equal(t, "manual", old.Mode)
	require.Equal(t, "SITE", old.Effective.Currency)
	require.Contains(t, old.Issue, nextSKU)
	require.False(t, manual.pricing.IsModelWithheld(deepSeekCurrentFixtureSKU))
}
