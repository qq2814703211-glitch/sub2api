package routes

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type fallbackAccounts struct{ toolAccounts }

func (r fallbackAccounts) ListSchedulableByGroupID(ctx context.Context, id int64) ([]service.Account, error) {
	return r.ListSchedulableByGroupIDAndPlatform(ctx, id, r.account.Platform)
}

type toolGroups struct {
	service.GroupRepository
	byID map[int64]*service.Group
}

func (g toolGroups) GetByID(_ context.Context, id int64) (*service.Group, error) {
	if group := g.byID[id]; group != nil {
		return group, nil
	}
	return nil, service.ErrGroupNotFound
}
func (g toolGroups) GetByIDLite(ctx context.Context, id int64) (*service.Group, error) {
	return g.GetByID(ctx, id)
}

type toolChannels struct{ service.ChannelRepository }

func (toolChannels) ListAll(context.Context) ([]service.Channel, error) { return nil, nil }

type toolHolds struct {
	service.BillingCache
	amounts []float64
	deny    bool
}

func (*toolHolds) GetUserBalance(context.Context, int64) (float64, error)  { return 10, nil }
func (*toolHolds) DeductUserBalance(context.Context, int64, float64) error { return nil }
func (s *toolHolds) ReserveInflightBalance(_ context.Context, _ int64, _ string, amount, _ float64, _ time.Duration) (bool, float64, error) {
	s.amounts = append(s.amounts, amount)
	return !s.deny, 0, nil
}
func (*toolHolds) ReleaseInflightBalance(context.Context, int64, string) error { return nil }

func TestDeepSeekToolsFallbackGroup(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name, model, entryPlatform, backupPlatform          string
		inactiveEntry, exclusiveBackup, denyHold, openEntry bool
		body                                                string
		want                                                int
	}{
		{name: "backup model", model: "backup-model", want: 200},
		{name: "discovered backup model", want: 200},
		{name: "both deny model", model: "unlisted", want: 503},
		{name: "open entry does not authorize a denied backup candidate", openEntry: true, body: `{"query":"test","session":{"model":"unlisted"}}`, want: 503},
		{name: "non-DeepSeek entry", entryPlatform: service.PlatformOpenAI, model: "backup-model", want: 404},
		{name: "inactive non-DeepSeek entry", entryPlatform: service.PlatformOpenAI, model: "backup-model", inactiveEntry: true, want: 404},
		{name: "non-DeepSeek backup", backupPlatform: service.PlatformOpenAI, model: "backup-model", want: 503},
		{name: "exclusive backup", model: "backup-model", exclusiveBackup: true, want: 503},
		{name: "backup hold denied", model: "backup-model", denyHold: true, want: 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.entryPlatform == "" {
				tc.entryPlatform = service.PlatformDeepseek
			}
			if tc.backupPlatform == "" {
				tc.backupPlatform = service.PlatformDeepseek
			}
			calls := atomic.Int32{}
			up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"results":[{"title":"result"}]}`)
			}))
			t.Cleanup(up.Close)
			priceA, priceB := 10., 75.
			cardA, cardB := .03, .125
			toolCard := func(id int64, price *float64) []service.ChannelModelPricing {
				return []service.ChannelModelPricing{{ID: id, Models: []string{"deepseek-tools-search"}, Platform: service.PlatformDeepseek, BillingMode: service.BillingModePerRequest, PerRequestPrice: price}}
			}
			a := &service.Group{ID: 11, Hydrated: true, Status: service.StatusActive, Platform: tc.entryPlatform, SubscriptionType: service.SubscriptionTypeStandard, RateMultiplier: 1, SearchPricePer1k: &priceA, ModelAllowlist: service.GroupModelAllowlist{Enabled: true, Models: []string{"entry-model"}}}
			a.ModelPricing = toolCard(101, &cardA)
			b := *a
			b.ID = 12
			b.Platform = tc.backupPlatform
			b.SearchPricePer1k = &priceB
			b.ModelPricing = toolCard(102, &cardB)
			b.RateMultiplier = 2
			b.ModelAllowlist.Models = []string{"backup-model"}
			b.IsExclusive = tc.exclusiveBackup
			if tc.openEntry {
				a.ModelAllowlist.Enabled = false
			}
			if tc.inactiveEntry {
				a.Status = service.StatusDisabled
			}
			groups := toolGroups{byID: map[int64]*service.Group{a.ID: a, b.ID: &b}}
			users := toolUsers{user: &service.User{ID: 42, Status: service.StatusActive, Role: service.RoleUser, Balance: 10}}
			key := &service.APIKey{ID: 43, UserID: 42, User: users.user, Key: toolSiteKey, Status: service.StatusActive, Group: a, GroupID: &a.ID, RouteGroupIDs: []int64{a.ID, b.ID}}
			cfg := &config.Config{RunMode: config.RunModeStandard}
			cfg.Gateway.MaxBodySize = 1 << 20
			cfg.Gateway.TextMaxBodySize = 1 << 20
			cfg.Billing.InflightReservation.Enabled = true
			cfg.Billing.InflightReservation.FailClosedOnUnpriced = true
			keys := service.NewAPIKeyService(&toolKeyRepo{keyBillingRouteAPIKeyRepo{apiKey: key}}, users, groups, nil, nil, nil, cfg)
			accounts := fallbackAccounts{toolAccounts{groupID: b.ID, account: service.Account{ID: 44, Platform: tc.backupPlatform, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true, GroupIDs: []int64{b.ID}, Credentials: map[string]any{"api_key": toolProviderKey, "base_url": up.URL, "model_mapping": map[string]any{"backup-model": "deepseek-chat"}}}}}
			usage, debits, holds := &toolUsage{}, &toolDebits{}, &toolHolds{deny: tc.denyHold}
			cache := service.NewBillingCacheService(holds, users, nil, nil, nil, nil, cfg, nil)
			t.Cleanup(cache.Stop)
			channels := service.NewChannelService(toolChannels{}, groups, nil, nil, nil)
			gateway := service.NewOpenAIGatewayService(accounts, usage, debits, users, nil, nil, nil, cfg, nil, nil, service.NewBillingService(cfg, nil), nil, cache, toolTransport{server: up}, &service.DeferredService{}, nil, nil, nil, channels, nil, nil, nil)
			h := handler.NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(nil), cache, keys, nil, nil, nil, nil, cfg)
			r := gin.New()
			RegisterGatewayRoutes(r, &handler.Handlers{Gateway: &handler.GatewayHandler{}, OpenAIGateway: h}, middleware.NewAPIKeyAuthMiddleware(keys, nil, cfg), keys, nil, nil, nil, nil, cfg, nil)
			body := `{"query":"test"}`
			if tc.model != "" {
				body = fmt.Sprintf(`{"query":"test","model":%q}`, tc.model)
			}
			if tc.body != "" {
				body = tc.body
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/tools/search", bytes.NewBufferString(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("x-api-key", toolSiteKey)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			t.Logf("status=%d upstream=%d holds=%v", w.Code, calls.Load(), holds.amounts)
			require.Equal(t, tc.want, w.Code, w.Body.String())
			if tc.want == 200 || tc.denyHold {
				require.Len(t, holds.amounts, 1)
				require.InDelta(t, .25, holds.amounts[0], 1e-9)
			} else {
				require.Empty(t, holds.amounts)
			}
			if tc.want != 200 {
				require.Zero(t, calls.Load())
				require.Empty(t, usage.logs)
				require.Empty(t, debits.commands)
				return
			}
			require.EqualValues(t, 1, calls.Load())
			require.Len(t, usage.logs, 1)
			require.Equal(t, &b.ID, usage.logs[0].GroupID)
			require.InDelta(t, .25, usage.logs[0].ActualCost, 1e-9)
			require.NotNil(t, usage.logs[0].PriceTrace)
			require.EqualValues(t, 102, usage.logs[0].PriceTrace.Basis.CardID)
			require.Len(t, debits.commands, 1)
			require.InDelta(t, .25, debits.commands[0].BalanceCost, 1e-9)
			require.EqualValues(t, 44, debits.commands[0].AccountID)
		})
	}
}
