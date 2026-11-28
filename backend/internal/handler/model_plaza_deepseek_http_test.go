//go:build unit

package handler

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type plazaToolGroups struct{ service.GroupRepository }

func (plazaToolGroups) ListActive(context.Context) ([]service.Group, error) {
	return []service.Group{{ID: 1, Name: "Tools", Platform: service.PlatformDeepseek, RateMultiplier: 3,
		ToolRateIndependent: true, ToolRateMultiplier: .25, SearchPricePer1k: testPtr(8), OCRPricePer1kPages: testPtr(23),
		ModelPricing: []service.ChannelModelPricing{{Platform: service.PlatformDeepseek, Models: []string{"deepseek-tools-ocr"}, BillingMode: service.BillingModePerRequest, PerRequestPrice: testPtr(0)}},
	}}, nil
}

type plazaToolChannels struct{ service.ChannelRepository }

func (plazaToolChannels) ListAll(context.Context) ([]service.Channel, error) {
	return []service.Channel{{ID: 1, Status: service.StatusActive, GroupIDs: []int64{1}, ModelPricing: []service.ChannelModelPricing{
		{Platform: service.PlatformDeepseek, Models: []string{"deepseek-tools-search"}, BillingMode: service.BillingModePerRequest, PerRequestPrice: testPtr(15)},
		{Platform: service.PlatformDeepseek, Models: []string{"deepseek-tools-tts"}, BillingMode: service.BillingModePerRequest, PerRequestPrice: testPtr(48)},
		{Platform: service.PlatformDeepseek, Models: []string{"deepseek-tools-ocr"}, BillingMode: service.BillingModePerRequest, PerRequestPrice: testPtr(11)},
	}}}, nil
}

func (plazaToolChannels) GetGroupPlatforms(context.Context, []int64) (map[int64]string, error) {
	return map[int64]string{1: service.PlatformDeepseek}, nil
}

func TestModelPlazaHTTPDeepSeekTools(t *testing.T) {
	cfg := &config.Config{}
	cfg.Pricing.DataDir = t.TempDir()
	cfg.Pricing.UpdateIntervalHours = 24
	t.Setenv("BACKGROUND_JOBS_ENABLED", "false")
	require.NoError(t, os.WriteFile(filepath.Join(cfg.Pricing.DataDir, "model_pricing.json"), []byte(`{"deepseek-tools-asr":{"glory_billing_mode":"per_second","cost_per_second":0.002},"deepseek-tools-tts":{"glory_billing_mode":"per_request","cost_per_request":99}}`), 0600))
	pricing := service.NewPricingService(cfg, nil)
	require.NoError(t, pricing.Initialize())
	t.Cleanup(pricing.Stop)
	channels := plazaToolChannels{}
	billing := service.NewBillingService(cfg, pricing)
	resolver := service.NewModelPricingResolver(service.NewChannelService(channels, nil, nil, nil, nil), billing)
	h := NewModelPlazaHandler(service.NewModelPlazaService(channels, plazaToolGroups{}, pricing, billing, resolver), nil, service.NewSettingService(plazaVarySettingRepo{}, cfg))
	router := gin.New()
	router.GET("/api/v1/model-plaza", h.Get)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/model-plaza", nil))
	require.Equal(t, 200, w.Code)
	var out struct {
		Data struct {
			Groups []struct {
				ToolIndependent bool     `json:"tool_rate_independent"`
				ToolRate        *float64 `json:"tool_rate_multiplier"`
				Models          []modelPlazaModel
			}
		}
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
	require.Len(t, out.Data.Groups, 1)
	group := out.Data.Groups[0]
	require.True(t, group.ToolIndependent)
	require.Equal(t, testPtr(.25), group.ToolRate)
	want := map[string]float64{"deepseek-tools-search": .008, "deepseek-tools-fetch": .008, "deepseek-tools-ocr": 0, "deepseek-tools-tts": 48, "deepseek-tools-asr": 7.2}
	for _, m := range group.Models {
		require.Contains(t, want, m.Name)
		require.NotNil(t, m.Pricing, m.Name)
		require.NotNil(t, m.Pricing.PerRequestPrice, m.Name)
		require.InDelta(t, want[m.Name], *m.Pricing.PerRequestPrice, 1e-12, m.Name)
		if m.Name == "deepseek-tools-asr" {
			require.NotNil(t, m.OfficialPricing)
			require.Equal(t, service.BillingModePerSecond, m.OfficialPricing.BillingMode)
			require.Equal(t, testPtr(.002), m.OfficialPricing.UnitPrice)
		}
		delete(want, m.Name)
	}
	require.Empty(t, want)
	if path := os.Getenv("PLAZA_TOOL_HTTP_FIXTURE"); path != "" {
		require.NoError(t, os.WriteFile(path, w.Body.Bytes(), 0600))
	} else {
		fixture, err := os.ReadFile("../../../frontend/src/components/modelPlaza/__tests__/fixtures/plaza-tools-http.json")
		require.NoError(t, err)
		require.JSONEq(t, string(fixture), w.Body.String())
	}
}
