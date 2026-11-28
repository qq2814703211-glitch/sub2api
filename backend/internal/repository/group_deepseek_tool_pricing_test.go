package repository

import (
	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestDeepSeekToolPricingProjection(t *testing.T) {
	for _, p := range []*float64{nil, new(float64), func() *float64 { v := 4.5; return &v }()} {
		g := groupEntityToService(&dbent.Group{FetchPricePer1k: p, OcrPricePer1kPages: p, ToolRateIndependent: true, ToolRateMultiplier: .75})
		require.Equal(t, p, g.FetchPricePer1k)
		require.Equal(t, p, g.OCRPricePer1kPages)
		require.True(t, g.ToolRateIndependent)
		require.Equal(t, .75, g.ToolRateMultiplier)
	}
}
