//go:build unit

package service

import (
	"context"
	"errors"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

// gc320WithheldBilling builds a BillingService whose pricing service has the
// given models in the withheld (withdrawn) set, mirroring how a published
// revision marks a SKU as having no usable price.
func gc320WithheldBilling(t *testing.T, models ...string) *BillingService {
	t.Helper()
	cfg := &config.Config{}
	pricing := NewPricingService(cfg, nil)
	pricing.mu.Lock()
	pricing.withheldCatalogRows = map[string]bool{}
	for _, m := range models {
		pricing.withheldCatalogRows[m] = true
	}
	pricing.mu.Unlock()
	return NewBillingService(cfg, pricing)
}

// TestGC320AudioSearchMeterAdmission locks the audio/search/websearch meter
// admission branches added to mediaMeterAdmissiblePrice. Each branch mirrors
// the exact source CalculateAudioCost / CalculateSearchCost /
// CalculateWebSearchCost read, keeping "missing / explicit zero / priced"
// separate, and a withdrawn (withheld) SKU may never be revived by the
// built-in default.
func TestGC320AudioSearchMeterAdmission(t *testing.T) {
	ctx := context.Background()
	billing := NewBillingService(&config.Config{}, nil)
	zero := 0.0
	ttsPrice := 12.0

	t.Run("audio: group column price is admitted at that price", func(t *testing.T) {
		group := &Group{ID: 31, AudioTTSPricePerMillionChars: &ttsPrice}
		chk, err := CheckRequestPrice(ctx, nil, billing, PriceCheckInput{
			Model: "tts", Group: group, SizeTier: "tts", MediaMeter: MediaMeterAudio,
		})
		require.NoError(t, err)
		require.NotNil(t, chk.UnitPrice)
		require.Equal(t, ttsPrice, *chk.UnitPrice)
		require.Equal(t, PricingSourceGroup, chk.Source)
		require.Equal(t, BillingModePerRequest, chk.Mode)
	})

	t.Run("audio: explicit zero group column is admitted as free", func(t *testing.T) {
		group := &Group{ID: 32, AudioRealtimePricePerMin: &zero}
		chk, err := CheckRequestPrice(ctx, nil, billing, PriceCheckInput{
			Model: "grok-voice-latest", Group: group, SizeTier: "realtime", MediaMeter: MediaMeterAudio,
		})
		require.NoError(t, err)
		require.NotNil(t, chk.UnitPrice)
		require.Zero(t, *chk.UnitPrice)
		require.Equal(t, PricingSourceGroup, chk.Source)
	})

	t.Run("audio: per-mode built-in default is admitted without a group card", func(t *testing.T) {
		chk, err := CheckRequestPrice(ctx, nil, billing, PriceCheckInput{
			Model: "stt", SizeTier: "stt", MediaMeter: MediaMeterAudio,
		})
		require.NoError(t, err)
		require.NotNil(t, chk.UnitPrice)
		require.Equal(t, defaultAudioSTTPricePerHour, *chk.UnitPrice)
		require.Equal(t, "builtin_model_default", chk.Source)
	})

	t.Run("audio: unknown mode is rejected", func(t *testing.T) {
		_, err := CheckRequestPrice(ctx, nil, billing, PriceCheckInput{
			Model: "custom-voices", SizeTier: "custom-voices", MediaMeter: MediaMeterAudio,
		})
		var pcErr *PriceCheckError
		require.ErrorAs(t, err, &pcErr)
		require.Equal(t, PriceCheckUnavailableCode, pcErr.Code())
	})

	t.Run("audio: withheld model is rejected even though the default exists", func(t *testing.T) {
		withheld := gc320WithheldBilling(t, "tts")
		_, err := CheckRequestPrice(ctx, nil, withheld, PriceCheckInput{
			Model: "tts", SizeTier: "tts", MediaMeter: MediaMeterAudio,
		})
		var pcErr *PriceCheckError
		require.ErrorAs(t, err, &pcErr)
		require.Equal(t, PriceCheckUnavailableCode, pcErr.Code())
	})

	t.Run("search: group SearchPricePer1k is admitted at that price", func(t *testing.T) {
		per1k := 10.0
		group := &Group{ID: 33, SearchPricePer1k: &per1k}
		chk, err := CheckRequestPrice(ctx, nil, billing, PriceCheckInput{
			Model: "grok-web-search", Group: group, SizeTier: "web_search", MediaMeter: MediaMeterSearch,
		})
		require.NoError(t, err)
		require.NotNil(t, chk.UnitPrice)
		require.Equal(t, per1k, *chk.UnitPrice)
		require.Equal(t, PricingSourceGroup, chk.Source)
	})

	t.Run("search: explicit zero group price is admitted as free", func(t *testing.T) {
		group := &Group{ID: 34, SearchPricePer1k: &zero}
		chk, err := CheckRequestPrice(ctx, nil, billing, PriceCheckInput{
			Model: "grok-x-search", Group: group, SizeTier: "x_search", MediaMeter: MediaMeterSearch,
		})
		require.NoError(t, err)
		require.NotNil(t, chk.UnitPrice)
		require.Zero(t, *chk.UnitPrice)
	})

	t.Run("search: built-in 5.0 per 1k default is admitted without a group card", func(t *testing.T) {
		chk, err := CheckRequestPrice(ctx, nil, billing, PriceCheckInput{
			Model: "grok-web-search", SizeTier: "web_search", MediaMeter: MediaMeterSearch,
		})
		require.NoError(t, err)
		require.NotNil(t, chk.UnitPrice)
		require.Equal(t, defaultSearchPricePer1k, *chk.UnitPrice)
		require.Equal(t, "builtin_model_default", chk.Source)
	})

	t.Run("search: withheld model is rejected even though the default exists", func(t *testing.T) {
		withheld := gc320WithheldBilling(t, "grok-web-search")
		_, err := CheckRequestPrice(ctx, nil, withheld, PriceCheckInput{
			Model: "grok-web-search", SizeTier: "web_search", MediaMeter: MediaMeterSearch,
		})
		var pcErr *PriceCheckError
		require.ErrorAs(t, err, &pcErr)
		require.Equal(t, PriceCheckUnavailableCode, pcErr.Code())
	})

	t.Run("websearch: group WebSearchPricePerCall is admitted at that price", func(t *testing.T) {
		perCall := 0.02
		group := &Group{ID: 35, WebSearchPricePerCall: &perCall}
		chk, err := CheckRequestPrice(ctx, nil, billing, PriceCheckInput{
			Model: "gpt-5.4", Group: group, SizeTier: "gpt-5.4", MediaMeter: MediaMeterWebSearch,
		})
		require.NoError(t, err)
		require.NotNil(t, chk.UnitPrice)
		require.Equal(t, perCall, *chk.UnitPrice)
		require.Equal(t, PricingSourceGroup, chk.Source)
	})

	t.Run("websearch: explicit zero group price is admitted as free", func(t *testing.T) {
		group := &Group{ID: 36, WebSearchPricePerCall: &zero}
		chk, err := CheckRequestPrice(ctx, nil, billing, PriceCheckInput{
			Model: "gpt-5.4", Group: group, SizeTier: "gpt-5.4", MediaMeter: MediaMeterWebSearch,
		})
		require.NoError(t, err)
		require.NotNil(t, chk.UnitPrice)
		require.Zero(t, *chk.UnitPrice)
	})

	t.Run("websearch: built-in 0.01 per call default is admitted without a group card", func(t *testing.T) {
		chk, err := CheckRequestPrice(ctx, nil, billing, PriceCheckInput{
			Model: "gpt-5.4", SizeTier: "gpt-5.4", MediaMeter: MediaMeterWebSearch,
		})
		require.NoError(t, err)
		require.NotNil(t, chk.UnitPrice)
		require.Equal(t, defaultWebSearchPricePerCall, *chk.UnitPrice)
		require.Equal(t, "builtin_model_default", chk.Source)
	})

	t.Run("websearch: withheld model is rejected even though the default exists", func(t *testing.T) {
		withheld := gc320WithheldBilling(t, "gpt-5.4")
		_, err := CheckRequestPrice(ctx, nil, withheld, PriceCheckInput{
			Model: "gpt-5.4", SizeTier: "gpt-5.4", MediaMeter: MediaMeterWebSearch,
		})
		var pcErr *PriceCheckError
		require.ErrorAs(t, err, &pcErr)
		require.Equal(t, PriceCheckUnavailableCode, pcErr.Code())
	})
}

// TestGC320BatchUnitPriceKeepsGroupCard locks the F05 fix: a submit-time
// PricingInput that carries an independent complete group card must be priced
// from that card even when the model has no catalog unit row; without any
// card or catalog row the same call still reports pricing missing.
func TestGC320BatchUnitPriceKeepsGroupCard(t *testing.T) {
	ctx := context.Background()
	price := 0.05
	card := gc320TierCard(41, "gpt-image-2", nil, &price)
	billing := NewBillingService(&config.Config{}, nil)
	resolver := &BatchImageModelPricingResolver{Resolver: NewModelPricingResolver(nil, billing)}
	groupID := int64(41)

	unit, mode, err := resolver.batchUnitPrice(ctx, PricingInput{Model: "gpt-image-2", GroupID: &groupID, Group: card})
	require.NoError(t, err)
	require.Equal(t, price, unit)
	require.Equal(t, BillingMode(""), mode)

	unit, mode, err = resolver.batchUnitPrice(ctx, PricingInput{Model: "gpt-image-2"})
	require.Error(t, err)
	require.True(t, errors.Is(err, ErrBatchImageSettlementPricingMissing))
	require.Zero(t, unit)
	require.Equal(t, BillingMode(""), mode)
}
