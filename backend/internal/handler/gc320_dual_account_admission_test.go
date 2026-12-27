//go:build unit

package handler

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	middleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// buildDualAccountMediaHandler builds a Grok media handler where the group has
// two accounts with the same requested model but different account-level model
// mappings: account 1 (Priority 0, selected first) maps public-video to
// "missing-video-x" (no price anywhere) and account 2 (Priority 1) maps it to
// "remote-video" (catalog per_request price). The catalog also knows nothing
// about the public name itself, which is exactly the borrowed-price setup.
func buildDualAccountMediaHandler(t *testing.T, firstMapped string) (*OpenAIGatewayHandler, *grokMediaSlotUpstream, *mediaRuntimeLedger, *mediaRuntimeLogs) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	accounts := make([]service.Account, 2)
	for i := range accounts {
		accounts[i] = service.Account{ID: int64(i + 1), Name: fmt.Sprintf("grok-%d", i+1), Platform: service.PlatformGrok, Type: service.AccountTypeAPIKey,
			Status: service.StatusActive, Schedulable: true, Concurrency: 50, Priority: i,
			GroupIDs:    []int64{24},
			Credentials: map[string]any{"api_key": "fixture-key", "base_url": "https://grok.example/v1"}}
	}
	accounts[0].Credentials["model_mapping"] = map[string]any{"public-video": firstMapped}
	accounts[1].Credentials["model_mapping"] = map[string]any{"public-video": "remote-video"}

	slots := &grokMediaSlotsCache{accounts: map[string]int64{}, users: map[string]int64{}}
	concurrency := service.NewConcurrencyService(slots)
	base := &grokMediaSlotBindings{owner: 1}
	bindings := &mediaRuntimeBindings{grokMediaSlotBindings: base}
	ledger := &mediaRuntimeLedger{applied: map[string]*service.UsageBillingCommand{}}
	logs := &mediaRuntimeLogs{}
	upstream := &grokMediaSlotUpstream{call: func(*http.Request, int64) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"request_id":"task-dual","status":"pending"}`))}, nil
	}}

	cfg := &config.Config{RunMode: config.RunModeSimple}
	cfg.Default.RateMultiplier = 1
	cfg.Gateway.Scheduling.StickySessionWaitTimeout = 20 * 1000 * 1000
	cfg.Gateway.OpenAIScheduler.StickyEscapeEnabled = true
	cfg.Pricing.DataDir = t.TempDir()
	cfg.Pricing.UpdateIntervalHours = 24
	require.NoError(t, os.WriteFile(filepath.Join(cfg.Pricing.DataDir, "model_pricing.json"),
		[]byte(`{"remote-video":{"glory_billing_mode":"per_request","cost_per_request":0.375,"cost_per_second":0.375}}`), 0600))
	catalog := service.NewPricingService(cfg, nil)
	require.NoError(t, catalog.Initialize())
	t.Cleanup(catalog.Stop)
	billingService := service.NewBillingService(cfg, catalog)
	provider := service.NewGrokTokenProvider(grokMediaSlotRepo{openAIImagesFailoverAccountRepo: openAIImagesFailoverAccountRepo{accounts: accounts}}, nil)
	gateway := service.NewOpenAIGatewayService(grokMediaSlotRepo{openAIImagesFailoverAccountRepo: openAIImagesFailoverAccountRepo{accounts: accounts}},
		logs, ledger, nil, nil, nil, bindings, cfg, nil, concurrency, billingService, nil, &service.BillingCacheService{},
		upstream, &service.DeferredService{}, nil, provider, service.NewModelPricingResolver(nil, billingService), nil, nil, nil, nil)
	billingCache := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billingCache.Stop)
	handler := NewOpenAIGatewayHandler(gateway, concurrency, billingCache, service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)
	return handler, upstream, ledger, logs
}

func dualAccountVideoContext() (*gin.Context, *httptest.ResponseRecorder) {
	groupID := int64(24)
	body := `{"model":"public-video","prompt":"dual account","duration":4}`
	req := httptest.NewRequest(http.MethodPost, "/v1/videos/generations", strings.NewReader(body)).WithContext(context.Background())
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = req
	c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{ID: 20, UserID: 10, GroupID: &groupID,
		Group: &service.Group{ID: groupID, Platform: service.PlatformGrok, AllowImageGeneration: true}, User: &service.User{ID: 10}})
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 10, Concurrency: 5})
	return c, w
}

// GC320 dual-account admission: the selected account's own billing identity is
// the only one admission may use. Account 2 has a priced mapping but the
// scheduler selects account 1 (Priority 0), whose mapping has no price at all.
func TestGC320DualAccountSelectedUnpricedMappingRejected(t *testing.T) {
	for _, tc := range []struct {
		name      string
		firstMap  string
		wantCode  int
		wantCalls int
	}{
		{name: "selected_b_unpriced_mapping_rejected", firstMap: "missing-video-x", wantCode: http.StatusServiceUnavailable, wantCalls: 0},
		{name: "selected_a_priced_mapping_positive_control", firstMap: "remote-video", wantCode: http.StatusOK, wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, upstream, ledger, logs := buildDualAccountMediaHandler(t, tc.firstMap)
			c, w := dualAccountVideoContext()
			h.GrokVideoGeneration(c)
			require.Equal(t, tc.wantCode, w.Code, w.Body.String())
			require.Equal(t, tc.wantCalls, upstream.calls, "upstream calls")
			if tc.wantCode != http.StatusOK {
				require.Contains(t, w.Body.String(), service.PriceCheckUnavailableCode)
				require.Empty(t, ledger.applied, "no billing command may be applied")
				require.Empty(t, logs.rows, "no usage_log row may be written")
			}
			_ = ledger
		})
	}
}
