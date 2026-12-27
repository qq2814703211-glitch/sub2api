//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

// TestGC320MediaMeterAdmission locks the media-meter admission decision at the
// same entry the image/video handlers call. Three states stay separate (F03):
// explicit model price → admitted, explicit zero card → admitted as free,
// no customer price anywhere → model_price_unavailable.
func TestGC320MediaMeterAdmission(t *testing.T) {
	cfg := &config.Config{}
	billing := NewBillingService(cfg, nil)
	ctx := context.Background()
	zero := 0.0

	t.Run("builtin model price is admitted", func(t *testing.T) {
		chk, err := CheckRequestPrice(ctx, nil, billing, PriceCheckInput{
			Model:      "grok-imagine-video",
			SizeTier:   "480p",
			MediaMeter: MediaMeterVideo,
		})
		require.NoError(t, err)
		require.NotNil(t, chk)
		require.NotNil(t, chk.UnitPrice)
		require.Equal(t, defaultGrokImagineVideoPrice480P, *chk.UnitPrice)
		require.Equal(t, BillingModeVideo, chk.Mode)
	})

	t.Run("explicit zero group card is admitted as free", func(t *testing.T) {
		group := &Group{ID: 24, ImagePrice2K: &zero}
		chk, err := CheckRequestPrice(ctx, nil, billing, PriceCheckInput{
			Model:      "any-image-model",
			Group:      group,
			SizeTier:   "2K",
			MediaMeter: MediaMeterImage,
		})
		require.NoError(t, err)
		require.NotNil(t, chk.UnitPrice)
		require.Zero(t, *chk.UnitPrice)
		require.Equal(t, PricingSourceGroup, chk.Source)
	})

	t.Run("unknown image model without any customer price is rejected", func(t *testing.T) {
		_, err := CheckRequestPrice(ctx, nil, billing, PriceCheckInput{
			Model:      "unknown-image-model-xyz",
			SizeTier:   "2K",
			MediaMeter: MediaMeterImage,
		})
		var pcErr *PriceCheckError
		require.ErrorAs(t, err, &pcErr)
		require.Equal(t, PriceCheckUnavailableCode, pcErr.Code())
	})

	t.Run("unknown video model does not borrow a known price", func(t *testing.T) {
		_, err := CheckRequestPrice(ctx, nil, billing, PriceCheckInput{
			Model:      "unknown-video-model-xyz",
			SizeTier:   "480p",
			MediaMeter: MediaMeterVideo,
		})
		var pcErr *PriceCheckError
		require.ErrorAs(t, err, &pcErr)
		require.Equal(t, PriceCheckUnavailableCode, pcErr.Code())
	})

	t.Run("token model with no price stays rejected", func(t *testing.T) {
		_, err := CheckRequestPrice(ctx, nil, billing, PriceCheckInput{Model: "my-model"})
		var pcErr *PriceCheckError
		require.ErrorAs(t, err, &pcErr)
		require.Equal(t, PriceCheckUnavailableCode, pcErr.Code())
	})
}
