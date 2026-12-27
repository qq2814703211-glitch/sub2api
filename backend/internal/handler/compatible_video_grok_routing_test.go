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
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/Wei-Shaw/sub2api/internal/testutil"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// compatibleRoutingUpstream records the upstream request the handler produced.
type compatibleRoutingUpstream struct {
	service.HTTPUpstream
	mu         sync.Mutex
	lastReq    *http.Request
	lastBody   []byte
	accountIDs []int64
	status     int
	body       string
	calls      int
}

func (u *compatibleRoutingUpstream) Do(req *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.calls++
	u.lastReq = req
	u.accountIDs = append(u.accountIDs, accountID)
	if req != nil && req.Body != nil {
		body, _ := io.ReadAll(req.Body)
		u.lastBody = body
		_ = req.Body.Close()
		req.Body = io.NopCloser(strings.NewReader(string(body)))
	}
	status := u.status
	if status == 0 {
		status = http.StatusOK
	}
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(u.body)),
	}, nil
}

func (u *compatibleRoutingUpstream) responds(body string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.body = body
}

func (u *compatibleRoutingUpstream) accountIDsSeen() []int64 {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]int64(nil), u.accountIDs...)
}

func (u *compatibleRoutingUpstream) request(t *testing.T) *http.Request {
	t.Helper()
	u.mu.Lock()
	defer u.mu.Unlock()
	require.NotNil(t, u.lastReq, "upstream was never called")
	return u.lastReq
}

func (u *compatibleRoutingUpstream) requestBody(t *testing.T) []byte {
	t.Helper()
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]byte(nil), u.lastBody...)
}

const (
	compatibleRoutingGroupID       = int64(30)
	compatibleRoutingGrokAccountID = int64(553)
	compatibleRoutingOpenAIAccount = int64(247)
)

// compatibleRoutingCache records every sticky/billing key the handler touches so
// the tests can prove which task-id namespace each side used.
type compatibleRoutingCache struct {
	testutil.StubGatewayCache
	mu        sync.Mutex
	sessions  map[string]int64
	pending   map[string][]byte
	billed    map[string]string
	readCalls []string
	// leaseCalls records "claim:<key>" / "release:<key>" in call order.
	leaseCalls []string
}

func (c *compatibleRoutingCache) SetSessionAccountID(_ context.Context, groupID int64, key string, accountID int64, _ time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sessions == nil {
		c.sessions = make(map[string]int64)
	}
	c.sessions[fmt.Sprintf("%d|%s", groupID, key)] = accountID
	return nil
}

func (c *compatibleRoutingCache) GetSessionAccountID(_ context.Context, groupID int64, key string) (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if owner, ok := c.sessions[fmt.Sprintf("%d|%s", groupID, key)]; ok {
		return owner, nil
	}
	return 0, service.ErrStickySessionNotFound
}

func (c *compatibleRoutingCache) RefreshSessionTTL(context.Context, int64, string, time.Duration) error {
	return nil
}

func (c *compatibleRoutingCache) DeleteSessionAccountID(context.Context, int64, string) error {
	return nil
}

func (c *compatibleRoutingCache) SetGrokVideoPendingBilling(_ context.Context, key string, payload []byte, _ time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending == nil {
		c.pending = make(map[string][]byte)
	}
	c.pending[key] = append([]byte(nil), payload...)
	return nil
}

func (c *compatibleRoutingCache) GetGrokVideoPendingBilling(_ context.Context, key string) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.readCalls = append(c.readCalls, key)
	return c.pending[key], nil
}

func (c *compatibleRoutingCache) ClaimGrokVideoBilled(_ context.Context, key, owner string, _ time.Duration) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.leaseCalls = append(c.leaseCalls, "claim:"+key)
	if c.billed == nil {
		c.billed = make(map[string]string)
	}
	if c.billed[key] != "" {
		return false, nil
	}
	c.billed[key] = owner
	return true, nil
}

func (c *compatibleRoutingCache) ReleaseGrokVideoBilled(_ context.Context, key, owner string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.leaseCalls = append(c.leaseCalls, "release:"+key)
	if c.billed[key] == owner {
		delete(c.billed, key)
	}
	return nil
}

func (c *compatibleRoutingCache) sessionOwners(t *testing.T) []int64 {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	owners := make([]int64, 0, len(c.sessions))
	for _, owner := range c.sessions {
		owners = append(owners, owner)
	}
	return owners
}

func (c *compatibleRoutingCache) keysFor(section string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var keys []string
	switch section {
	case "pending":
		for key := range c.pending {
			keys = append(keys, key)
		}
	case "read":
		keys = append(keys, c.readCalls...)
	case "lease":
		keys = append(keys, c.leaseCalls...)
	}
	return keys
}

func (c *compatibleRoutingCache) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sessions = nil
	c.pending = nil
	c.billed = nil
	c.readCalls = nil
	c.leaseCalls = nil
}

func compatibleRoutingAccounts() []service.Account {
	return []service.Account{
		{
			ID: compatibleRoutingGrokAccountID, Name: "okai_grok", Platform: service.PlatformGrok,
			Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true,
			Concurrency: 50, Priority: 0, GroupIDs: []int64{compatibleRoutingGroupID},
			Credentials: map[string]any{"api_key": "grok-key", "base_url": "https://xai.test/v1"},
		},
		{
			ID: compatibleRoutingOpenAIAccount, Name: "ai.zyyun", Platform: service.PlatformOpenAI,
			Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true,
			Concurrency: 50, Priority: 0, GroupIDs: []int64{compatibleRoutingGroupID},
			Credentials: map[string]any{"api_key": "relay-key", "base_url": "https://relay.test/v1"},
		},
	}
}

func newCompatibleVideoRoutingHandler(t *testing.T, accounts []service.Account, routes []service.CompositeModelRoute) (*OpenAIGatewayHandler, *compatibleRoutingCache, *compatibleRoutingUpstream) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	cache := &compatibleRoutingCache{}
	slots := &grokMediaSlotsCache{accounts: map[string]int64{}, users: map[string]int64{}}
	concurrency := service.NewConcurrencyService(slots)
	upstream := &compatibleRoutingUpstream{}
	cfg := &config.Config{RunMode: config.RunModeSimple}
	cfg.Gateway.Scheduling.StickySessionWaitTimeout = 20 * time.Millisecond
	cfg.Gateway.Scheduling.StickySessionMaxWaiting = 3
	repo := openAIImagesFailoverAccountRepo{accounts: accounts}
	provider := service.NewGrokTokenProvider(repo, nil)
	// Pricing dependency: the harness previously left the catalog nil; the
	// public relay alias sora-2 has no built-in fallback price, so a strict
	// pricing admission rejects it before reaching the relay. Give the fixture
	// a catalog row for sora-2 only (assertions unchanged).
	cfg.Default.RateMultiplier = 1
	cfg.Pricing.DataDir = t.TempDir()
	cfg.Pricing.UpdateIntervalHours = 24
	require.NoError(t, os.WriteFile(filepath.Join(cfg.Pricing.DataDir, "model_pricing.json"),
		[]byte(`{"sora-2":{"input_cost_per_token":0.000002,"output_cost_per_token":0.000008}}`), 0600))
	catalog := service.NewPricingService(cfg, nil)
	require.NoError(t, catalog.Initialize())
	t.Cleanup(catalog.Stop)
	billingService := service.NewBillingService(cfg, catalog)
	gateway := service.NewOpenAIGatewayService(repo, nil, nil, nil, nil, nil, cache, cfg, nil, concurrency, billingService, nil, nil, upstream, nil, nil, provider, service.NewModelPricingResolver(nil, billingService), nil, nil, nil, nil)
	billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	h := NewOpenAIGatewayHandler(gateway, concurrency, billing, service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)
	h.compositeResolver = service.NewCompositeRouteResolver(&compositeWSRouteRepo{routes: routes})
	return h, cache, upstream
}

func compatibleRoutingGinContext(t *testing.T, method, path, body string, platform string) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	groupID := compatibleRoutingGroupID
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = req
	if method == http.MethodGet {
		c.Params = gin.Params{{Key: "task_id", Value: strings.TrimPrefix(path, "/v1/video/generations/")}}
	}
	c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{
		ID: 20, UserID: 10, GroupID: &groupID,
		Group: &service.Group{ID: groupID, Platform: platform, AllowImageGeneration: true},
		User:  &service.User{ID: 10},
	})
	c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 10, Concurrency: 5})
	return c, w
}

func compatibleVideoGrokRoute(publicModel string) service.CompositeModelRoute {
	return service.CompositeModelRoute{
		GroupID: compatibleRoutingGroupID, PublicModel: publicModel, MatchType: service.CompositeRouteMatchExact,
		TargetPlatform: service.PlatformGrok, UpstreamModel: publicModel,
		Endpoint: service.CompositeRouteEndpointAny, Priority: 100, Enabled: true,
	}
}

func compatibleVideoOpenAIRoute(publicModel string) service.CompositeModelRoute {
	return service.CompositeModelRoute{
		GroupID: compatibleRoutingGroupID, PublicModel: publicModel, MatchType: service.CompositeRouteMatchExact,
		TargetPlatform: service.PlatformOpenAI, UpstreamModel: publicModel,
		Endpoint: service.CompositeRouteEndpointAny, Priority: 100, Enabled: true,
	}
}

// Composite group + grok route: the singular create must reach the native grok
// video upstream on a grok account, translate referenceImages into image_url and
// keep the bare upstream task id for owner binding and billing.
func TestCompatibleVideoTasksCompositeGrokRouteCreate(t *testing.T) {
	h, cache, upstream := newCompatibleVideoRoutingHandler(t, compatibleRoutingAccounts(),
		[]service.CompositeModelRoute{compatibleVideoGrokRoute("grok-imagine-video")})
	upstream.responds(`{"request_id":"video-task-1","status":"pending"}`)

	body := `{"model":"grok-imagine-video","prompt":"waves","referenceImages":["https://ref.test/first.png","https://ref.test/second.png"]}`
	c, w := compatibleRoutingGinContext(t, http.MethodPost, "/v1/video/generations", body, service.PlatformComposite)
	h.CompatibleVideoTasks(c)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, []int64{compatibleRoutingGrokAccountID}, upstream.accountIDsSeen(), "create must select the grok account")
	req := upstream.request(t)
	require.Equal(t, "https://xai.test/v1/videos/generations", req.URL.String(), "create must hit the native grok video endpoint")
	require.Equal(t, http.MethodPost, req.Method)
	require.Equal(t, "Bearer grok-key", req.Header.Get("Authorization"))
	sent := upstream.requestBody(t)
	require.Equal(t, "https://ref.test/first.png", gjson.GetBytes(sent, "image_url").String())
	require.Equal(t, gjson.String, gjson.GetBytes(sent, "image_url").Type)
	require.False(t, gjson.GetBytes(sent, "referenceImages").Exists())
	require.Equal(t, "grok-imagine-video", gjson.GetBytes(sent, "model").String())

	// The client receives the compatible-video create shape: the protocol's id
	// field is added next to the native request_id, which stays in place.
	require.JSONEq(t, `{"request_id":"video-task-1","status":"pending","id":"video-task-1"}`, w.Body.String())

	// Owner binding: the bare upstream id (native billing + plural content route)
	// and the singular compat-video:<id> alias both resolve to the same account.
	require.Equal(t, []int64{compatibleRoutingGrokAccountID, compatibleRoutingGrokAccountID}, cache.sessionOwners(t))

	// Billing snapshot is keyed by the bare upstream id so the native observation
	// path (status poll and /v1/videos/{id}/content) shares one claim key.
	pendingKeys := cache.keysFor("pending")
	require.Len(t, pendingKeys, 1)
	require.True(t, strings.HasSuffix(pendingKeys[0], "video-task-1"), pendingKeys[0])
	require.NotContains(t, pendingKeys[0], "compat-video")
}

// A group with no composite_model_routes entry for the model must keep the relay
// behaviour: the resolver's built-in model-name detector (grok-* → grok) is not
// the group's configured routing and may not move the request.
func TestCompatibleVideoTasksCompositeNoGrokRouteKeepsRelayBehaviour(t *testing.T) {
	h, cache, upstream := newCompatibleVideoRoutingHandler(t, compatibleRoutingAccounts(), nil)
	upstream.responds(`{"id":"sora-task-9","status":"queued"}`)

	body := `{"model":"grok-imagine-video","prompt":"waves"}`
	c, w := compatibleRoutingGinContext(t, http.MethodPost, "/v1/video/generations", body, service.PlatformComposite)
	h.CompatibleVideoTasks(c)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, []int64{compatibleRoutingOpenAIAccount}, upstream.accountIDsSeen(), "no route means the relay account serves the request")
	require.Equal(t, "https://relay.test/v1/video/generations", upstream.request(t).URL.String())
	require.JSONEq(t, body, string(upstream.requestBody(t)))
	require.Equal(t, `{"id":"sora-task-9","status":"queued"}`, w.Body.String(), "the relay envelope must not be adapted")
	pendingKeys := cache.keysFor("pending")
	require.Len(t, pendingKeys, 1)
	require.Contains(t, pendingKeys[0], "compat-video:sora-task-9")
}

// Same rule through the middleware path: compositeTargetPlatformMiddleware stores
// detector and account-ownership matches in the same context keys as routes, so
// the platform alone is not enough — the decision source decides.
func TestCompatibleVideoTasksCompositeNonRouteDecisionKeepsRelayBehaviour(t *testing.T) {
	body := `{"model":"grok-imagine-video","prompt":"waves"}`

	for _, source := range []string{service.CompositeRouteSourceDetector, ""} {
		source := source
		t.Run("source="+source, func(t *testing.T) {
			h, _, upstream := newCompatibleVideoRoutingHandler(t, compatibleRoutingAccounts(), nil)
			upstream.responds(`{"id":"sora-task-8","status":"queued"}`)

			c, w := compatibleRoutingGinContext(t, http.MethodPost, "/v1/video/generations", body, service.PlatformComposite)
			c.Request = c.Request.WithContext(service.WithCompositeRouteDecision(c.Request.Context(), service.CompositeRouteDecision{
				Matched: true, Source: source, GroupID: compatibleRoutingGroupID,
				PublicModel: "grok-imagine-video", UpstreamModel: "grok-imagine-video",
				TargetPlatform: service.PlatformGrok, Endpoint: service.CompositeRouteEndpointAny,
			}))
			h.CompatibleVideoTasks(c)

			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			require.Equal(t, []int64{compatibleRoutingOpenAIAccount}, upstream.accountIDsSeen())
			require.Equal(t, "https://relay.test/v1/video/generations", upstream.request(t).URL.String())
			require.Equal(t, `{"id":"sora-task-8","status":"queued"}`, w.Body.String())
		})
	}

	// Account ownership: the group's account explicitly claims the model, so the
	// scheduler accepts it and the decision is a legitimate one — it still may not
	// move the request onto the native grok upstream, only an explicit route may.
	t.Run("account_model", func(t *testing.T) {
		accounts := compatibleRoutingAccounts()
		for i := range accounts {
			if accounts[i].ID == compatibleRoutingOpenAIAccount {
				accounts[i].Credentials["model_mapping"] = map[string]string{"grok-imagine-video": "grok-imagine-video"}
			}
		}
		h, _, upstream := newCompatibleVideoRoutingHandler(t, accounts, nil)
		upstream.responds(`{"id":"sora-task-8","status":"queued"}`)

		c, w := compatibleRoutingGinContext(t, http.MethodPost, "/v1/video/generations", body, service.PlatformComposite)
		c.Request = c.Request.WithContext(service.WithCompositeRouteDecision(c.Request.Context(), service.CompositeRouteDecision{
			Matched: true, Source: service.CompositeRouteSourceAccount, GroupID: compatibleRoutingGroupID,
			PublicModel: "grok-imagine-video", UpstreamModel: "grok-imagine-video",
			TargetPlatform: service.PlatformGrok, Endpoint: service.CompositeRouteEndpointAny,
		}))
		h.CompatibleVideoTasks(c)

		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.Equal(t, []int64{compatibleRoutingOpenAIAccount}, upstream.accountIDsSeen())
		require.Equal(t, "https://relay.test/v1/video/generations", upstream.request(t).URL.String())
		require.Equal(t, `{"id":"sora-task-8","status":"queued"}`, w.Body.String())
	})
}

// An explicit route may rename the model. The native path must schedule and
// forward with the route's upstream model instead of 503-ing on the public alias.
func TestCompatibleVideoTasksCompositeRouteUpstreamModelAliasRoutesGrok(t *testing.T) {
	route := service.CompositeModelRoute{
		GroupID: compatibleRoutingGroupID, PublicModel: "my-video", MatchType: service.CompositeRouteMatchExact,
		TargetPlatform: service.PlatformGrok, UpstreamModel: "grok-imagine-video",
		Endpoint: service.CompositeRouteEndpointAny, Priority: 100, Enabled: true,
	}
	h, cache, upstream := newCompatibleVideoRoutingHandler(t, compatibleRoutingAccounts(), []service.CompositeModelRoute{route})
	upstream.responds(`{"request_id":"video-task-5","status":"pending"}`)

	body := `{"model":"my-video","prompt":"waves"}`
	c, w := compatibleRoutingGinContext(t, http.MethodPost, "/v1/video/generations", body, service.PlatformComposite)
	h.CompatibleVideoTasks(c)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, []int64{compatibleRoutingGrokAccountID}, upstream.accountIDsSeen(), "the alias route must reach the grok account")
	require.Equal(t, "https://xai.test/v1/videos/generations", upstream.request(t).URL.String())
	sent := upstream.requestBody(t)
	require.Equal(t, "grok-imagine-video", gjson.GetBytes(sent, "model").String(), "the forwarded body must carry the route's upstream model")
	require.Equal(t, "waves", gjson.GetBytes(sent, "prompt").String())
	require.JSONEq(t, `{"request_id":"video-task-5","status":"pending","id":"video-task-5"}`, w.Body.String())

	// The billing snapshot records the upstream model, not the public alias.
	pendingKeys := cache.keysFor("pending")
	require.Len(t, pendingKeys, 1)
	require.True(t, strings.HasSuffix(pendingKeys[0], "video-task-5"), pendingKeys[0])
}

// The same alias through the middleware path (context decision instead of a
// direct resolve) must behave identically.
func TestCompatibleVideoTasksCompositeExplicitDecisionInContextRoutesGrok(t *testing.T) {
	h, _, upstream := newCompatibleVideoRoutingHandler(t, compatibleRoutingAccounts(), nil)
	upstream.responds(`{"request_id":"video-task-6","status":"pending"}`)

	c, w := compatibleRoutingGinContext(t, http.MethodPost, "/v1/video/generations", `{"model":"my-video","prompt":"waves"}`, service.PlatformComposite)
	c.Request = c.Request.WithContext(service.WithCompositeRouteDecision(c.Request.Context(), service.CompositeRouteDecision{
		Matched: true, Source: service.CompositeRouteSourceExplicit, GroupID: compatibleRoutingGroupID,
		PublicModel: "my-video", UpstreamModel: "grok-imagine-video",
		TargetPlatform: service.PlatformGrok, Endpoint: service.CompositeRouteEndpointAny,
	}))
	h.CompatibleVideoTasks(c)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, []int64{compatibleRoutingGrokAccountID}, upstream.accountIDsSeen())
	require.Equal(t, "https://xai.test/v1/videos/generations", upstream.request(t).URL.String())
	require.Equal(t, "grok-imagine-video", gjson.GetBytes(upstream.requestBody(t), "model").String())
	require.JSONEq(t, `{"request_id":"video-task-6","status":"pending","id":"video-task-6"}`, w.Body.String())
}

// Composite group + openai route: the relay behaviour must stay byte-identical.
func TestCompatibleVideoTasksCompositeOpenAIRouteKeepsRelayBehaviour(t *testing.T) {
	h, cache, upstream := newCompatibleVideoRoutingHandler(t, compatibleRoutingAccounts(),
		[]service.CompositeModelRoute{compatibleVideoOpenAIRoute("sora-2")})
	upstream.responds(`{"id":"sora-task-7","status":"queued"}`)

	body := `{"model":"sora-2","prompt":"waves","referenceImages":["https://ref.test/first.png"]}`
	c, w := compatibleRoutingGinContext(t, http.MethodPost, "/v1/video/generations", body, service.PlatformComposite)
	h.CompatibleVideoTasks(c)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, []int64{compatibleRoutingOpenAIAccount}, upstream.accountIDsSeen(), "the openai relay account must serve this route")
	require.Equal(t, "https://relay.test/v1/video/generations", upstream.request(t).URL.String())
	require.Equal(t, body, string(upstream.requestBody(t)), "the relay body must not be touched, byte for byte")
	require.Equal(t, `{"id":"sora-task-7","status":"queued"}`, w.Body.String(), "the relay response must not be adapted, byte for byte")

	// Only the compat-video namespace is bound; no native alias is created.
	require.Equal(t, []int64{compatibleRoutingOpenAIAccount}, cache.sessionOwners(t))
	pendingKeys := cache.keysFor("pending")
	require.Len(t, pendingKeys, 1)
	require.Contains(t, pendingKeys[0], "compat-video:sora-task-7")
}

// A pure openai group never consults composite routing.
func TestCompatibleVideoTasksOpenAIGroupKeepsRelayBehaviour(t *testing.T) {
	h, cache, upstream := newCompatibleVideoRoutingHandler(t, compatibleRoutingAccounts(),
		[]service.CompositeModelRoute{compatibleVideoGrokRoute("grok-imagine-video")})
	upstream.responds(`{"id":"relay-task-3"}`)

	body := `{"model":"grok-imagine-video","prompt":"waves"}`
	c, w := compatibleRoutingGinContext(t, http.MethodPost, "/v1/video/generations", body, service.PlatformOpenAI)
	h.CompatibleVideoTasks(c)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, []int64{compatibleRoutingOpenAIAccount}, upstream.accountIDsSeen())
	require.Equal(t, "https://relay.test/v1/video/generations", upstream.request(t).URL.String())
	require.Equal(t, body, string(upstream.requestBody(t)))
	pendingKeys := cache.keysFor("pending")
	require.Len(t, pendingKeys, 1)
	require.Contains(t, pendingKeys[0], "compat-video:relay-task-3")
}

// No schedulable grok account: the customer-visible error must stay the
// compatible-video copy, not the grok media one.
func TestCompatibleVideoTasksCompositeGrokRouteNoAccountKeepsErrorCopy(t *testing.T) {
	accounts := compatibleRoutingAccounts()
	grok := accounts[0]
	grok.Schedulable = false
	h, _, upstream := newCompatibleVideoRoutingHandler(t, []service.Account{grok},
		[]service.CompositeModelRoute{compatibleVideoGrokRoute("grok-imagine-video")})
	upstream.responds(`{}`)

	c, w := compatibleRoutingGinContext(t, http.MethodPost, "/v1/video/generations",
		`{"model":"grok-imagine-video","prompt":"waves"}`, service.PlatformComposite)
	h.CompatibleVideoTasks(c)

	require.Zero(t, upstream.calls, "no upstream call may happen without an eligible account")
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	require.JSONEq(t, `{"error":{"message":"No eligible compatible video accounts","type":"video_no_eligible_account"}}`, w.Body.String())
}

// Status poll: the singular key carries the compat-video: namespace, the upstream
// URL and the billing claim must both use the bare upstream task id.
func TestCompatibleVideoTasksCompositeGrokRouteStatusUsesBareTaskID(t *testing.T) {
	h, cache, upstream := newCompatibleVideoRoutingHandler(t, compatibleRoutingAccounts(),
		[]service.CompositeModelRoute{compatibleVideoGrokRoute("grok-imagine-video")})

	taskKey := service.CompatibleVideoTaskKey("video-task-1")
	groupID := compatibleRoutingGroupID
	require.NoError(t, h.gatewayService.BindGrokMediaVideoRequestAccount(context.Background(), &groupID, taskKey, 10, 20, compatibleRoutingGrokAccountID))
	// The create-time snapshot lives under the bare id.
	require.NoError(t, h.gatewayService.StoreGrokVideoPendingBilling(context.Background(), "video-task-1", 10, 20,
		service.GrokVideoPendingBilling{Model: "grok-imagine-video", BillingModel: "grok-imagine-video", UpstreamModel: "grok-imagine-video", VideoResolution: "720p", VideoDurationSeconds: 6}))
	cache.mu.Lock()
	cache.readCalls = nil
	cache.mu.Unlock()
	upstream.responds(`{"status":"done","video":{"url":"https://xai.test/v1/videos/video-task-1/content","duration":6}}`)

	c, w := compatibleRoutingGinContext(t, http.MethodGet, "/v1/video/generations/video-task-1", "", service.PlatformComposite)
	h.CompatibleVideoTasks(c)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, []int64{compatibleRoutingGrokAccountID}, upstream.accountIDsSeen())
	require.Equal(t, "https://xai.test/v1/videos/video-task-1", upstream.request(t).URL.String())
	require.NotContains(t, upstream.request(t).URL.Path, "compat-video")

	// The client gets the compatible-video status shape: done projects onto
	// completed, the proxied artifact is mirrored into data[0].url, and the
	// native video object stays in place.
	sentStatus := w.Body.Bytes()
	require.Equal(t, "completed", gjson.GetBytes(sentStatus, "status").String())
	require.Equal(t, "/v1/videos/video-task-1/content", gjson.GetBytes(sentStatus, "data.0.url").String())
	require.Equal(t, "/v1/videos/video-task-1/content", gjson.GetBytes(sentStatus, "video.url").String())
	require.False(t, gjson.GetBytes(sentStatus, "id").Exists(), "status carries no id and none is invented")

	// One claim, keyed by the bare upstream task id: the plural content route
	// claims the same key, so a second observation cannot double charge.
	leases := cache.keysFor("lease")
	require.Len(t, leases, 1, leases)
	require.True(t, strings.HasPrefix(leases[0], "claim:"), leases[0])
	require.True(t, strings.HasSuffix(leases[0], "video-task-1"), leases[0])
	require.NotContains(t, leases[0], "compat-video")
	reads := cache.keysFor("read")
	require.Len(t, reads, 1, reads)
	require.True(t, strings.HasSuffix(reads[0], "video-task-1"), reads[0])
	require.NotContains(t, reads[0], "compat-video")
}

// Status poll for a relay-owned task keeps the compatible-video upstream.
func TestCompatibleVideoTasksCompositeOpenAIRouteStatusKeepsRelayBehaviour(t *testing.T) {
	h, cache, upstream := newCompatibleVideoRoutingHandler(t, compatibleRoutingAccounts(),
		[]service.CompositeModelRoute{compatibleVideoOpenAIRoute("sora-2")})

	taskKey := service.CompatibleVideoTaskKey("sora-task-7")
	groupID := compatibleRoutingGroupID
	require.NoError(t, h.gatewayService.BindGrokMediaVideoRequestAccount(context.Background(), &groupID, taskKey, 10, 20, compatibleRoutingOpenAIAccount))
	upstream.responds(`{"status":"queued"}`)

	c, w := compatibleRoutingGinContext(t, http.MethodGet, "/v1/video/generations/sora-task-7", "", service.PlatformComposite)
	h.CompatibleVideoTasks(c)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, []int64{compatibleRoutingOpenAIAccount}, upstream.accountIDsSeen())
	require.Equal(t, "https://relay.test/v1/video/generations/sora-task-7", upstream.request(t).URL.String())
	// No native claim may fire on the relay path.
	require.Empty(t, cache.keysFor("lease"))
}
