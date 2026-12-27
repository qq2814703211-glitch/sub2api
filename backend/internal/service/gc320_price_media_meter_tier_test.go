//go:build unit

package service

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/config"
)

// gc320TierCard builds a real tiered group card the way production stores it:
// the tiers live in ModelPricing.Intervals (per-request/image mode), not in the
// flat ImagePrice* columns. media_price_config.go only projects flat columns.
func gc320TierCard(id int64, model string, intervals []PricingInterval, def *float64) *Group {
	return &Group{ID: id, Platform: PlatformOpenAI, RateMultiplier: 1, ModelPricing: []ChannelModelPricing{{
		Models:          []string{model},
		BillingMode:     BillingModeImage,
		PerRequestPrice: def,
		Intervals:       intervals,
	}}}
}

func gc320LiveCatalog(t *testing.T, body string) (*BillingService, *ModelPricingResolver) {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "model_pricing.json"), []byte(body), 0o600))
	cfg := &config.Config{}
	cfg.Default.RateMultiplier = 1
	cfg.Pricing.DataDir = dir
	cfg.Pricing.UpdateIntervalHours = 100000
	pricing := NewPricingService(cfg, nil)
	require.NoError(t, pricing.Initialize())
	bs := NewBillingService(cfg, pricing)
	return bs, NewModelPricingResolver(nil, bs)
}

// gc320RecordImageUsage runs the real settlement entry (=the same call the
// gateway makes after an image response) for a tiered group card and returns
// the usage log plus the billing command the wallet would apply.
func gc320RecordImageUsage(t *testing.T, bs *BillingService, group *Group, model, tier string, count int, withheld bool) (*UsageLog, *UsageBillingCommand) {
	t.Helper()
	usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
	billingRepo := &openAIRecordUsageBillingRepoStub{result: &UsageBillingApplyResult{Applied: true}}
	svc := newOpenAIRecordUsageServiceWithBillingRepoForTest(usageRepo, billingRepo, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
	svc.billingService = bs
	svc.resolver = NewModelPricingResolver(nil, bs)
	if withheld {
		bs.pricingService.mu.Lock()
		bs.pricingService.withheldCatalogRows = map[string]bool{model: true}
		bs.pricingService.mu.Unlock()
	}
	gid := group.ID
	err := svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
		Result: &OpenAIForwardResult{
			RequestID:     "gc320-media-" + tier,
			Model:         model,
			ImageCount:    count,
			ImageSize:     tier,
			ImageEndpoint: true,
			Duration:      time.Second,
		},
		APIKey:  &APIKey{ID: 7, GroupID: &gid, Group: group},
		User:    &User{ID: 70},
		Account: &Account{ID: 90, Type: AccountTypeAPIKey},
	})
	require.NoError(t, err)
	require.NotNil(t, usageRepo.lastLog)
	require.NotNil(t, billingRepo.lastCmd)
	return usageRepo.lastLog, billingRepo.lastCmd
}

// TestGC320E02c is the assertion-based replacement for the operator's A3/G1
// diagnostics: same real tiered card, same frozen identity/tier, admission via
// CheckRequestPrice and settlement via RecordUsage, function quote and wallet
// deduction asserted separately.
func TestGC320E02c(t *testing.T) {
	const catalog = `{
	  "gemini-nano-banana-3": {"litellm_provider":"gemini","mode":"image_generation","output_cost_per_image":0.0336},
	  "gpt-image-2": {"litellm_provider":"openai","mode":"image_generation","output_cost_per_image":0.04}
	}`
	ctx := context.Background()
	p1k, p4k, pZero, pDefault := 0.04, 0.16, 0.0, 0.07

	// A3: tiered card 1K=0.04 + default 0.07, request 4K on the media endpoint.
	t.Run("A3 missing 4K tier on tiered card is rejected at admission AND settles nothing", func(t *testing.T) {
		bs, resolver := gc320LiveCatalog(t, catalog)
		card := gc320TierCard(301, "gemini-nano-banana-3", []PricingInterval{{TierLabel: "1K", PerRequestPrice: &p1k}}, &pDefault)
		_, err := CheckRequestPrice(ctx, resolver, bs, PriceCheckInput{
			Model: "gemini-nano-banana-3", Group: card, SizeTier: "4K", RequestCount: 1, MediaMeter: MediaMeterImage,
		})
		require.Error(t, err, "4K missing tier must not be admitted via catalog image price 0.0336")
		require.ErrorIs(t, err, ErrModelPricingUnavailable)
		require.Contains(t, err.Error(), "size tier 4K rate missing")

		log, cmd := gc320RecordImageUsage(t, bs, card, "gemini-nano-banana-3", "4K", 1, false)
		// Function quote (CalculateImageCost-equivalent path) and wallet deduction
		// are both asserted: the missing tier must settle at 0, never 0.113 or 0.0336.
		require.Zero(t, log.ActualCost, "wallet must not be charged a built-in 0.113 for a missing tier")
		require.Zero(t, cmd.BalanceCost)
	})

	// B1: explicit 4K=0 on the same tiered card is a free tier and must be admitted
	// at 0, with the wallet command also 0.
	t.Run("B1 explicit zero 4K tier is admitted free and settles 0", func(t *testing.T) {
		bs, resolver := gc320LiveCatalog(t, catalog)
		card := gc320TierCard(302, "gemini-nano-banana-3", []PricingInterval{{TierLabel: "1K", PerRequestPrice: &p1k}, {TierLabel: "4K", PerRequestPrice: &pZero}}, &pDefault)
		chk, err := CheckRequestPrice(ctx, resolver, bs, PriceCheckInput{
			Model: "gemini-nano-banana-3", Group: card, SizeTier: "4K", RequestCount: 1, MediaMeter: MediaMeterImage,
		})
		require.NoError(t, err)
		require.NotNil(t, chk.UnitPrice)
		require.Zero(t, *chk.UnitPrice)
		log, cmd := gc320RecordImageUsage(t, bs, card, "gemini-nano-banana-3", "4K", 1, false)
		require.Zero(t, log.ActualCost)
		require.Zero(t, cmd.BalanceCost)
	})

	// C1: priced 4K tier 0.16 — admission UnitPrice equals settlement charge.
	t.Run("C1 priced 4K tier admits 0.16 and the wallet is charged 0.16", func(t *testing.T) {
		bs, resolver := gc320LiveCatalog(t, catalog)
		card := gc320TierCard(303, "gemini-nano-banana-3", []PricingInterval{{TierLabel: "1K", PerRequestPrice: &p1k}, {TierLabel: "4K", PerRequestPrice: &p4k}}, &pDefault)
		chk, err := CheckRequestPrice(ctx, resolver, bs, PriceCheckInput{
			Model: "gemini-nano-banana-3", Group: card, SizeTier: "4K", RequestCount: 1, MediaMeter: MediaMeterImage,
		})
		require.NoError(t, err)
		require.NotNil(t, chk.UnitPrice)
		require.InDelta(t, 0.16, *chk.UnitPrice, 1e-12)
		log, cmd := gc320RecordImageUsage(t, bs, card, "gemini-nano-banana-3", "4K", 1, false)
		require.InDelta(t, 0.16, log.ActualCost, 1e-12)
		require.InDelta(t, 0.16, cmd.BalanceCost, 1e-12)
	})

	// G1: withheld catalog row with no independent sales card must be rejected,
	// never revived by the built-in gemini-nano-banana-3 default (0.0504 for 2K).
	t.Run("G1 withheld catalog row is not revived by a built-in default", func(t *testing.T) {
		bs, resolver := gc320LiveCatalog(t, catalog)
		bs.pricingService.mu.Lock()
		bs.pricingService.withheldCatalogRows = map[string]bool{"gemini-nano-banana-3": true}
		bs.pricingService.mu.Unlock()
		_, err := CheckRequestPrice(ctx, resolver, bs, PriceCheckInput{
			Model: "gemini-nano-banana-3", SizeTier: "2K", RequestCount: 1, MediaMeter: MediaMeterImage,
		})
		require.Error(t, err, "withheld catalog price must not come back as builtin_model_default")
		require.ErrorIs(t, err, ErrModelPricingUnavailable)
	})

	// G1 positive control: an independent, valid group card on the same withheld
	// model keeps selling at its own price.
	t.Run("G1 independent group card still sells at its own price", func(t *testing.T) {
		bs, resolver := gc320LiveCatalog(t, catalog)
		bs.pricingService.mu.Lock()
		bs.pricingService.withheldCatalogRows = map[string]bool{"gemini-nano-banana-3": true}
		bs.pricingService.mu.Unlock()
		p2k := 0.05
		card := gc320TierCard(304, "gemini-nano-banana-3", []PricingInterval{{TierLabel: "2K", PerRequestPrice: &p2k}}, nil)
		chk, err := CheckRequestPrice(ctx, resolver, bs, PriceCheckInput{
			Model: "gemini-nano-banana-3", Group: card, SizeTier: "2K", RequestCount: 1, MediaMeter: MediaMeterImage,
		})
		require.NoError(t, err)
		require.NotNil(t, chk.UnitPrice)
		require.InDelta(t, 0.05, *chk.UnitPrice, 1e-12)
		log, cmd := gc320RecordImageUsage(t, bs, card, "gemini-nano-banana-3", "2K", 1, true)
		require.InDelta(t, 0.05, log.ActualCost, 1e-12)
		require.InDelta(t, 0.05, cmd.BalanceCost, 1e-12)
	})
}
