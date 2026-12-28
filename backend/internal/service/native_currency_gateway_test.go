package service

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestNativeCurrencyGatewayKeepsSelectedBillingIdentity(t *testing.T) {
	const sku, canonical, alternate = "deepseek-v4.1-flash-1214", "deepseek-flash", "gpt-5.4"
	syncService, billing, _ := manualSyncFixture(t)
	enableCNY(t, syncService)
	syncSupply(syncService, map[string]float64{canonical: 8})
	_, err := syncService.Sync(t.Context())
	require.NoError(t, err)
	resolver := NewModelPricingResolver(nil, billing)
	gateway := &GatewayService{billingService: billing, resolver: resolver}
	openAI := &OpenAIGatewayService{billingService: billing, resolver: resolver}
	ctx := gateway.WithRequestCatalog(t.Context())
	key := &APIKey{Group: &Group{ID: 17, Platform: PlatformComposite}}
	account := &Account{Platform: PlatformOpenAI}
	requested := ChannelUsageFields{BillingModelSource: BillingModelSourceRequested, OriginalModel: sku}

	for _, spelling := range []string{sku, "models/" + sku, "deepseek/" + sku, "openrouter/" + sku} {
		t.Run(spelling, func(t *testing.T) {
			require.Equal(t, spelling, gateway.billableModelWithFallback(ctx, key, spelling, alternate))
			model := gateway.billingModelForAttempt(ctx, key, account, spelling, alternate, ChannelUsageFields{})
			require.Equal(t, spelling, model)
			_, err := gateway.CheckRequestPrice(ctx, key, PriceCheckInput{Model: model})
			require.True(t, isTariffPriceIssue(err), "%v", err)
			result := &OpenAIForwardResult{Model: spelling, BillingModel: spelling, UpstreamModel: alternate}
			models := openAI.openAIBillingModelsForResult(ctx, key, account, result, ChannelUsageFields{})
			require.Equal(t, []string{spelling}, models)
			cost, err := openAI.calculateOpenAIRecordUsageCost(ctx, result, key, []string{spelling, alternate}, 1, 1, 1, 1, UsageTokens{OutputTokens: 1}, "", nil, false, time.Time{})
			require.True(t, isTariffPriceIssue(err), "%v", err)
			require.Nil(t, cost)
		})
	}

	mapped := &Account{Platform: PlatformDeepseek, Credentials: map[string]any{"model_mapping": map[string]any{sku: canonical}}}
	require.Equal(t, canonical, gateway.GatewayBillingIdentityForAccount(ctx, key, mapped, sku, ChannelUsageFields{}))
	require.Equal(t, []string{canonical}, openAI.OpenAIAttemptBillingModels(ctx, key, mapped, sku, "", ChannelUsageFields{}, false))
	require.Equal(t, []string{canonical}, openAI.OpenAIWSAttemptBillingModels(ctx, key, mapped, sku, ChannelUsageFields{}, false))
	require.Equal(t, []string{sku}, openAI.OpenAIWSAttemptBillingModels(ctx, key, mapped, sku, ChannelUsageFields{}, true))
	require.Equal(t, sku, gateway.GatewayBillingIdentityForAccount(ctx, key, mapped, sku, requested))
	require.Equal(t, []string{sku}, openAI.OpenAIAttemptBillingModels(ctx, key, mapped, sku, "", requested, false))
	_, err = openAI.CheckRequestPrice(ctx, key, PriceCheckInput{Model: canonical})
	require.NoError(t, err)
	tokens := UsageTokens{InputTokens: 1, OutputTokens: 1, CacheReadTokens: 1}
	require.False(t, responseModelCurrencyAdoptable(billing.forRequest(ctx), canonical, alternate, nil, tokens, nil))
	require.False(t, responseModelCurrencyAdoptable(billing.forRequest(ctx), canonical, sku, nil, tokens, nil))
	require.True(t, responseModelCurrencyAdoptable(billing.forRequest(ctx), canonical, "deepseek/"+canonical, nil, tokens, nil))
	unit := 1e-6
	responseCard := &ChannelModelPricing{Models: []string{alternate}, InputPrice: &unit}
	resolve := func() *ResolvedPricing {
		return resolver.resolveConfiguredPricing(responseCard, alternate, PricingSourceGroup)
	}
	require.False(t, responseModelCurrencyAdoptable(billing.forRequest(ctx), canonical, alternate, resolve, tokens, nil))
	responseCard.OutputPrice = &unit
	responseCard.CacheReadPrice = &unit
	require.True(t, responseModelCurrencyAdoptable(billing.forRequest(ctx), canonical, alternate, resolve, tokens, nil))

	settings := publishConfig(t, syncService)
	settings.Enabled = false
	publishSet(t, syncService, settings)
	_, err = gateway.CheckRequestPrice(t.Context(), key, PriceCheckInput{Model: sku})
	require.NoError(t, err)
	_, err = gateway.CheckRequestPrice(ctx, key, PriceCheckInput{Model: sku})
	require.True(t, isTariffPriceIssue(err), "%v", err)
}

func TestNativeCurrencyGatewayCommercialPriceIsComplete(t *testing.T) {
	const sku = "deepseek-v4.1-flash-1214-abliterated"
	syncService, billing, _ := manualSyncFixture(t)
	enableCNY(t, syncService)
	group := &Group{ID: 17, Platform: PlatformDeepseek}
	key := &APIKey{GroupID: &group.ID, Group: group}
	input, output, zero := 9e-6, 5e-6, 0.0
	complete := ChannelModelPricing{Models: []string{sku}, InputPrice: &input, OutputPrice: &output, CacheReadPrice: &zero}
	partial := complete.Clone()
	partial.CacheReadPrice = nil
	tokens := UsageTokens{InputTokens: 1_000_000, OutputTokens: 1_000_000, CacheReadTokens: 1_000_000}
	for _, source := range []string{PricingSourceGroup, PricingSourceChannel} {
		t.Run(source, func(t *testing.T) {
			check := func(card ChannelModelPricing) (*PriceCheck, *CostBreakdown, error, error) {
				var channels *ChannelService
				if source == PricingSourceGroup {
					group.ModelPricing = []ChannelModelPricing{card}
				} else {
					card.Platform = group.Platform
					channels = &ChannelService{fixedPricingCache: populateChannelCache([]Channel{{ID: 9, Status: StatusActive, GroupIDs: []int64{group.ID}, ModelPricing: []ChannelModelPricing{card}}}, map[int64]string{group.ID: group.Platform})}
				}
				resolver := NewModelPricingResolver(channels, billing)
				openAI := &OpenAIGatewayService{billingService: billing, resolver: resolver}
				ctx := openAI.WithRequestCatalog(t.Context())
				admission, admissionErr := openAI.CheckRequestPrice(ctx, key, PriceCheckInput{Model: sku})
				cost, err := openAI.calculateOpenAIRecordUsageCost(ctx, &OpenAIForwardResult{Model: sku}, key, []string{sku, "gpt-5.4"}, 1, 1, 1, 1, tokens, "", nil, false, time.Time{})
				return admission, cost, admissionErr, err
			}
			defer func() { group.ModelPricing = nil }()
			admission, cost, admissionErr, err := check(partial)
			require.True(t, isTariffPriceIssue(admissionErr), "%v", admissionErr)
			require.True(t, isTariffPriceIssue(err), "%v", err)
			require.Nil(t, admission)
			require.Nil(t, cost)
			admission, cost, admissionErr, err = check(complete)
			require.NoError(t, admissionErr)
			require.NoError(t, err)
			require.Equal(t, source, admission.Source)
			require.Equal(t, source, cost.priceBasis.Scope)
			require.InDelta(t, 14, cost.ActualCost, 1e-9)
		})
	}
}
