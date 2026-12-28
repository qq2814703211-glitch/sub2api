package service

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestNativeCurrencyRevisionControlsDeepSeekBilling(t *testing.T) {
	const model = "deepseek-v4.1-flash-1214"
	const catalog = `{
    "deepseek-v4.1-flash-1214": {"input_cost_per_token":0.000007,"output_cost_per_token":0.000009,"cache_read_input_token_cost":0.000002,"cache_creation_input_token_cost":0.000008,"cny_official":true},
    "deepseek/deepseek-v4.1-flash-1214": {"input_cost_per_token":0.000011,"output_cost_per_token":0.000017},
    "openrouter/deepseek-v4.1-flash-1214": {"input_cost_per_token":0.000002,"output_cost_per_token":0.000009,"cache_read_input_token_cost":0.000001},
    "resale-alias": {"alias_of":"deepseek-v4.1-flash-1214"}
  }`
	store := &publishTestStore{}
	sync, billing := publishFixture(t, store)
	ctx := t.Context()
	peak := time.Date(2026, 12, 21, 2, 0, 0, 0, time.UTC)
	tokens := UsageTokens{InputTokens: 1_000_000, OutputTokens: 1_000_000, CacheReadTokens: 1_000_000}
	quote := func(ctx context.Context, b *BillingService, model string, used UsageTokens) (*CostBreakdown, error) {
		return b.CalculateCostUnified(CostInput{Ctx: ctx, Model: model, Tokens: used, RateMultiplier: 1, Resolver: NewModelPricingResolver(nil, b), PricingAt: peak})
	}
	assertPrice := func(ctx context.Context, b *BillingService, model string, amount float64) {
		t.Helper()
		cost, err := quote(ctx, b, model, tokens)
		require.NoError(t, err, model)
		require.InDelta(t, amount, cost.ActualCost, 1e-10, model)
	}
	assertUnavailable := func(ctx context.Context, b *BillingService, model string) {
		t.Helper()
		cost, err := quote(ctx, b, model, tokens)
		require.ErrorIs(t, err, ErrModelPricingUnavailable, model)
		var issue *TariffPriceIssue
		require.ErrorAs(t, err, &issue, model)
		require.Equal(t, model, issue.Model)
		require.Nil(t, cost)
	}
	cfg := publishConfig(t, sync)
	require.False(t, cfg.Enabled)
	assertPrice(ctx, billing, model, 1.506)
	beforeEnable := pinRequestCatalog(ctx, billing, nil, false)
	enableCNY(t, sync)
	sync.cfg.Collector = func(context.Context, modelPricingSyncFetcher, string, *CNYOfficialPricingSettings) (PriceSyncCollection, error) {
		return PriceSyncCollection{NativeModels: map[string]bool{model: true}, Problems: map[string]string{model: "exact Beijing quote unavailable"}}, nil
	}
	report, err := sync.SyncModels(ctx, &PriceSyncRequest{Models: []string{model}})
	require.NoError(t, err)
	require.Equal(t, priceSyncStatusNoQuote, report.Results[0].Status)
	missing, ok := priceSyncStatus(sync.active)["native_currency_unavailable"].(map[string]string)
	require.True(t, ok)
	require.Contains(t, missing[model], "exact Beijing quote unavailable")
	assertPrice(beforeEnable, billing, model, 1.506)

	// A competing catalog row and its aliases still lack a committed CNY quote.
	refresh := func(sync *ModelPricingSyncService) {
		t.Helper()
		path := sync.pricing.getPricingFilePath()
		require.NoError(t, os.WriteFile(path, []byte(catalog), 0o600))
		require.NoError(t, sync.pricing.loadPricingData(path))
	}
	refresh(sync)
	for _, spelling := range []string{model, "models/" + model, "deepseek/" + model, "unknown-reseller/" + model, "resale-alias"} {
		assertUnavailable(ctx, billing, spelling)
	}
	assertPrice(ctx, billing, "openrouter/"+model, 12)

	cfg = publishConfig(t, sync)
	cfg.ManualOverrides[model] = publishManual(t, `{"input":1,"output":4,"cache_read":0}`)
	publishSet(t, sync, cfg)
	refresh(sync)
	for _, spelling := range []string{model, " DeepSeek-V4.1-Flash-1214 ", "models/" + model, "deepseek/" + model} {
		assertPrice(ctx, billing, spelling, 5)
	}
	costs, err := quote(ctx, billing, model, UsageTokens{CacheCreationTokens: 1_000_000})
	require.ErrorIs(t, err, ErrModelPricingUnavailable)
	require.ErrorAs(t, err, new(*TariffPriceIssue))
	require.Nil(t, costs)
	withManual := pinRequestCatalog(ctx, billing, nil, false)
	cfg = publishConfig(t, sync)
	delete(cfg.ManualOverrides, model)
	saved, err := sync.SavePublishedSettingsWithDeletions(ctx, cfg, []string{model})
	require.NoError(t, err)
	require.Empty(t, sync.active.CatalogWithheld)
	require.Equal(t, "auto", sync.active.Models[model].Mode)
	require.True(t, sync.active.Models[model].ScopeNoQuote)
	assertUnavailable(ctx, billing, model)
	assertPrice(withManual, billing, model, 5)

	peer, peerBilling := publishFixture(t, store)
	require.Equal(t, saved.Revision, publishConfig(t, peer).Revision)
	refresh(peer)
	assertUnavailable(ctx, peerBilling, model)
	assertPrice(ctx, peerBilling, "openrouter/"+model, 12)
	cfg = publishConfig(t, peer)
	cfg.Enabled = false
	publishSet(t, peer, cfg)
	require.Nil(t, peerBilling.NativeCurrencyPricingIssue(ctx, model))
	require.NotContains(t, priceSyncStatus(peer.active), "native_currency_unavailable")
	// With the strategy off, normal base-catalog and peak policies apply.
	assertPrice(ctx, peerBilling, model, 36)
}

func TestNativeCurrencyTrustedQuoteSurvivesOutageAndValidatesSellingMeters(t *testing.T) {
	const model = "deepseek-flash"
	ctx := t.Context()
	sync, billing := publishFixture(t, &publishTestStore{})
	enableCNY(t, sync)
	q := publishQuote(model, 4, 1, "same-SKU CNY evidence")
	q.Rates = map[string]float64{"input_cost_per_token": 1e-6, "output_cost_per_token": 4e-6, "cache_read_input_token_cost": .02e-6}
	publishSupply(sync, q)
	_, err := sync.Sync(ctx)
	require.NoError(t, err)
	sync.cfg.Collector = func(context.Context, modelPricingSyncFetcher, string, *CNYOfficialPricingSettings) (PriceSyncCollection, error) {
		return PriceSyncCollection{SourceErrors: map[string]string{"basellm": "fixture timeout"}}, nil
	}
	report, err := sync.SyncModels(ctx, &PriceSyncRequest{Models: []string{model}})
	require.NoError(t, err)
	require.Equal(t, priceSyncStatusFailed, report.Results[0].Status)
	require.NotContains(t, priceSyncStatus(sync.active), "native_currency_unavailable")
	peer, peerBilling := publishFixture(t, sync.cfg.Store)
	publishConfig(t, peer)

	zero := 0.0
	group := &Group{ID: 7, ModelPricing: []ChannelModelPricing{{Models: []string{model}, OutputPrice: &zero}}}
	usage := UsageTokens{InputTokens: 1_000_000, OutputTokens: 1_000_000, CacheReadTokens: 1_000_000}
	for _, node := range []*BillingService{billing, peerBilling} {
		resolver := NewModelPricingResolver(nil, node)
		cost, err := node.CalculateCost(model, usage, 1)
		require.NoError(t, err)
		require.InDelta(t, 5.02, cost.ActualCost, 1e-10)
		input := CostInput{Ctx: ctx, Model: model, Group: group, Tokens: usage, RateMultiplier: 1, Resolver: resolver}
		cost, err = node.CalculateCostUnified(input)
		require.NoError(t, err)
		require.InDelta(t, 1.02, cost.ActualCost, 1e-10)
		input.Tokens.CacheCreationTokens = 1_000_000
		cost, err = node.CalculateCostUnified(input)
		require.ErrorIs(t, err, ErrModelPricingUnavailable)
		require.ErrorAs(t, err, new(*TariffPriceIssue))
		require.Nil(t, cost)
		group.ModelPricing[0].CacheWritePrice = &zero
		cost, err = node.CalculateCostUnified(input)
		require.NoError(t, err)
		require.InDelta(t, 1.02, cost.ActualCost, 1e-10)
		group.ModelPricing[0].CacheWritePrice = nil
		group.ModelPricing[0].ImageInputPrice = &zero
		input.Tokens = UsageTokens{InputTokens: 1_000_000, ImageInputTokens: 1_000_000}
		cost, err = node.CalculateCostUnified(input)
		require.NoError(t, err)
		require.Zero(t, cost.ActualCost)
		group.ModelPricing[0].ImageInputPrice = nil
	}
}

func TestNativeCurrencyManualDeleteRestoresLastVerifiedQuote(t *testing.T) {
	const model = "deepseek-flash"
	ctx := t.Context()
	store := &publishTestStore{}
	sync, billing := publishFixture(t, store)
	enableCNY(t, sync)
	q := publishQuote(model, 4, 1, "verified CNY before the outage")
	publishSupply(sync, q)
	_, err := sync.Sync(ctx)
	require.NoError(t, err)
	cfg := publishConfig(t, sync)
	cfg.ManualOverrides[model] = publishManual(t, `{"input":7,"output":9,"cache_read":1}`)
	publishSet(t, sync, cfg)
	// Model a long outage without waiting or submitting an expired quote as new.
	_, err = sync.publish(ctx, func(h *priceSyncRevision) (bool, error) {
		h.Models[model].Auto.VerifiedAt = time.Now().Add(-48 * time.Hour)
		h.Models[model].Issue = "fixture: first-party pricing endpoint unavailable"
		return true, nil
	})
	require.NoError(t, err)
	cfg = publishConfig(t, sync)
	delete(cfg.ManualOverrides, model)
	_, err = sync.SavePublishedSettingsWithDeletions(ctx, cfg, []string{model})
	require.NoError(t, err)
	peer, peerBilling := publishFixture(t, store)
	publishConfig(t, peer)
	for _, node := range []*BillingService{billing, peerBilling} {
		cost, err := node.CalculateCost(model, UsageTokens{OutputTokens: 1_000_000}, 1)
		require.NoError(t, err)
		require.InDelta(t, 4, cost.ActualCost, 1e-10)
	}
}

func TestNativeCurrencyVerifiedUnitRowStaysAvailable(t *testing.T) {
	const model = "glm-native-unit-test"
	sync, billing := publishFixture(t, &publishTestStore{})
	enableCNY(t, sync)
	q := publishQuote(model, 4, 1, "verified per-request CNY")
	q.BillingMode = "per_request"
	q.Rates = map[string]float64{"cost_per_request": 0.42}
	publishSupply(sync, q)
	_, err := sync.Sync(t.Context())
	require.NoError(t, err)
	require.NotNil(t, sync.pricing.GetModelPricing(model))
	require.NotNil(t, sync.pricing.GetIdentifiedModelPricing(model))
	cost, err := billing.CalculateCostUnified(CostInput{Ctx: t.Context(), Model: model, RequestCount: 2, RateMultiplier: 1})
	require.NoError(t, err)
	require.InDelta(t, 0.84, cost.ActualCost, 1e-10)
	_, err = billing.GetModelPricing(model)
	require.ErrorIs(t, err, ErrModelPricingUnavailable)
	require.ErrorAs(t, err, new(*TariffPriceIssue))
}

func TestNativeCurrencyStatusCoversSiteAndCatalogBeforeFirstSync(t *testing.T) {
	ctx := t.Context()
	sync, billing, pricing := manualSyncFixture(t)
	path := pricing.getPricingFilePath()
	const catalog = `{
		"qwen-new-before-sync":{"input_cost_per_token":0.000002,"output_cost_per_token":0.000009},
		"glm-new-before-sync":{"input_cost_per_token":0.000002,"output_cost_per_token":0.000009},
		"seller/glm-new-before-sync":{"input_cost_per_token":0.000003,"output_cost_per_token":0.000009},
		"ordinary-row":{"input_cost_per_token":0.000001}
	}`
	require.NoError(t, os.WriteFile(path, []byte(catalog), 0o600))
	require.NoError(t, pricing.loadPricingData(path))
	sync.cfg.SiteModels = stubSiteModels{models: []string{"MiniMax-Site-Before-Sync", "unpriced-foreign-model"}}
	cfg := publishConfig(t, sync)
	require.False(t, cfg.Enabled)
	previous, err := billing.CalculateCost("qwen-new-before-sync", UsageTokens{OutputTokens: 1_000_000}, 1)
	require.NoError(t, err)
	require.InDelta(t, 9, previous.ActualCost, 1e-10)
	enableCNY(t, sync)
	require.Empty(t, sync.active.Models)
	v2, ok := sync.Status()["pricing_v2"].(map[string]any)
	require.True(t, ok)
	status, ok := v2["native_currency_unavailable"].(map[string]string)
	require.True(t, ok)
	for _, model := range []string{"qwen-new-before-sync", "glm-new-before-sync", "MiniMax-Site-Before-Sync"} {
		require.Equal(t, nativeCurrencyUnavailableReason, status[model], model)
		issue := billing.NativeCurrencyPricingIssue(ctx, model)
		require.NotNil(t, issue, model)
		require.Equal(t, issue.Reason, status[model])
	}
	for _, model := range []string{"seller/glm-new-before-sync", "ordinary-row", "unpriced-foreign-model"} {
		require.NotContains(t, status, model)
		require.Nil(t, billing.NativeCurrencyPricingIssue(ctx, model))
	}
	for _, model := range []string{"Qwen-Unknown-SKU", "glm-future-sku", "hy4", "gui-plus"} {
		_, err := billing.GetModelPricing(model)
		require.ErrorIs(t, err, ErrModelPricingUnavailable, model)
		require.ErrorAs(t, err, new(*TariffPriceIssue), model)
	}
}

func TestNativeCurrencyReplaysPublishedDeepSeekOperatorQuote(t *testing.T) {
	const model = "deepseek-v4.1-flash-1214"
	const snapshot = `{
		"revision":"previous-release-head",
		"settings":{"enabled":true,"manual_overrides":{"deepseek-v4.1-flash-1214":{"input":1,"output":4,"cache_read":0.02}}},
		"models":{"deepseek-v4.1-flash-1214":{"mode":"manual","native_cny":true,"effective":{
			"model":"deepseek-v4.1-flash-1214","currency":"SITE","provider":"operator","billing_mode":"token",
			"source_url":"settings:pricing.cny_official","evidence":"recorded-operator-card","verified_at":"2026-12-28T00:00:00Z",
			"rates":{"input_cost_per_token":0.000001,"output_cost_per_token":0.000004,"cache_read_input_token_cost":0.00000002}
		}}},
		"entries":{"deepseek-v4.1-flash-1214":{
			"glory_billing_mode":"token","cny_official":true,
			"glory_price_source":{"currency":"SITE","provider":"operator","url":"settings:pricing.cny_official","evidence":"recorded-operator-card"},
			"input_cost_per_token":0.000001,"output_cost_per_token":0.000004,"cache_read_input_token_cost":0.00000002
		}}
	}`
	ctx := t.Context()
	store := &publishTestStore{raw: []byte(snapshot)}
	sync, billing := publishFixture(t, store)
	sync.cfg.Collector = func(context.Context, modelPricingSyncFetcher, string, *CNYOfficialPricingSettings) (PriceSyncCollection, error) {
		t.Fatal("replaying a committed head must not fetch a new quote")
		return PriceSyncCollection{}, nil
	}
	require.Equal(t, "previous-release-head", publishConfig(t, sync).Revision)
	require.JSONEq(t, snapshot, string(store.raw))
	v2, ok := sync.Status()["pricing_v2"].(map[string]any)
	require.True(t, ok)
	status, _ := v2["native_currency_unavailable"].(map[string]string)
	require.NotContains(t, status, model)
	resolver := NewModelPricingResolver(nil, billing)
	_, err := CheckRequestPrice(ctx, resolver, billing, PriceCheckInput{Model: model})
	require.NoError(t, err)
	for _, at := range []time.Time{
		time.Date(2026, 12, 21, 2, 0, 0, 0, time.UTC),
		time.Date(2026, 12, 26, 2, 0, 0, 0, time.UTC),
	} {
		cost, err := billing.CalculateCostUnified(CostInput{Ctx: ctx, Model: model, PricingAt: at, Resolver: resolver, RateMultiplier: 1,
			Tokens: UsageTokens{InputTokens: 1_000_000, OutputTokens: 1_000_000, CacheReadTokens: 1_000_000}})
		require.NoError(t, err)
		require.InDelta(t, 1, cost.InputCost, 1e-10)
		require.InDelta(t, 4, cost.OutputCost, 1e-10)
		require.InDelta(t, 0.02, cost.CacheReadCost, 1e-10)
	}
}
