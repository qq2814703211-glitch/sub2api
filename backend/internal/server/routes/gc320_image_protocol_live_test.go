//go:build unit

package routes

// GC320 A04 真实链路：经 RegisterGatewayRoutes 挂载生产同款中间件链
// （bodyLimit→apiKeyAuth→routeCandidates→groupModelAllowlist→
// rejectConflictingFields→compositeTarget→…），处理器是真实的
// h.OpenAIGateway.Images / h.OpenAIGateway.GrokImages，出站经 HTTPUpstream
// 桩捕获（本机可计数、零真实网络）。
//
// 覆盖三件事：
//  1. 具体分组（openai / grok）不带头 → 旧行为完全不变，实达本族处理器；
//  2. 具体分组带本族 X-Image-Protocol → 必须被接受、仍实达原处理器，
//     且该私有头绝不上送（已批准前端 21b013fa 会对手选 openai/grok 发该头）；
//  3. 具体分组带冲突/未知提示 → 明确拒绝且零出网。
//  4. 复合分组同名双候选 → 合法提示在同一 Images 入口实达对应处理器。

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/pkg/xai"
	servermiddleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const gc320LiveGroupID = int64(9401)

type gc320LiveAccountRepo struct {
	service.AccountRepository
	accounts []service.Account
}

func (r gc320LiveAccountRepo) GetByID(_ context.Context, id int64) (*service.Account, error) {
	for i := range r.accounts {
		if r.accounts[i].ID == id {
			account := r.accounts[i]
			return &account, nil
		}
	}
	return nil, service.ErrNoAvailableAccounts
}

func (r gc320LiveAccountRepo) ListModelAvailabilityCandidates(context.Context, *int64, []string, bool) ([]service.Account, error) {
	return r.accounts, nil
}

func (r gc320LiveAccountRepo) ListSchedulableByGroupIDAndPlatform(_ context.Context, groupID int64, platform string) ([]service.Account, error) {
	return r.forPlatform(platform), nil
}

func (r gc320LiveAccountRepo) ListSchedulableByPlatform(_ context.Context, platform string) ([]service.Account, error) {
	return r.forPlatform(platform), nil
}

func (r gc320LiveAccountRepo) ListSchedulableUngroupedByPlatform(_ context.Context, platform string) ([]service.Account, error) {
	return r.forPlatform(platform), nil
}

func (r gc320LiveAccountRepo) ListSchedulableByGroupID(context.Context, int64) ([]service.Account, error) {
	return r.accounts, nil
}

func (r gc320LiveAccountRepo) forPlatform(platform string) []service.Account {
	out := make([]service.Account, 0, len(r.accounts))
	for _, account := range r.accounts {
		if account.Platform == platform {
			out = append(out, account)
		}
	}
	return out
}

type gc320LiveCapturedRequest struct {
	accountID      int64
	path           string
	host           string
	model          string
	protocolHeader string
	body           string
}

type gc320LiveUpstream struct {
	service.HTTPUpstream
	mu       sync.Mutex
	captured []gc320LiveCapturedRequest
}

func (u *gc320LiveUpstream) Do(req *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
	}
	u.mu.Lock()
	u.captured = append(u.captured, gc320LiveCapturedRequest{
		accountID:      accountID,
		path:           req.URL.Path,
		host:           req.URL.Hostname(),
		model:          gjson.GetBytes(body, "model").String(),
		protocolHeader: req.Header.Get(service.ImageProtocolHintHeader),
		body:           string(body),
	})
	u.mu.Unlock()
	if strings.Contains(req.URL.Path, "/images/") {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}, "X-Request-Id": {"gc320-live-image"}},
			Body:       io.NopCloser(strings.NewReader(`{"created":1,"data":[{"b64_json":"aW1hZ2U="},{"url":"https://images.test/cat.png"}]}`)),
		}, nil
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"data":[]}`)),
	}, nil
}

func (u *gc320LiveUpstream) snapshot() []gc320LiveCapturedRequest {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]gc320LiveCapturedRequest(nil), u.captured...)
}

func (u *gc320LiveUpstream) reset() {
	u.mu.Lock()
	u.captured = nil
	u.mu.Unlock()
}

type gc320LiveUsage struct {
	service.UsageLogRepository
	mu   sync.Mutex
	logs []*service.UsageLog
}

func (r *gc320LiveUsage) Create(_ context.Context, log *service.UsageLog) (bool, error) {
	r.mu.Lock()
	r.logs = append(r.logs, log)
	r.mu.Unlock()
	return true, nil
}

func (r *gc320LiveUsage) snapshot() []*service.UsageLog {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*service.UsageLog(nil), r.logs...)
}

type gc320LiveBilling struct{ service.UsageBillingRepository }

func (r gc320LiveBilling) Apply(_ context.Context, _ *service.UsageBillingCommand) (*service.UsageBillingApplyResult, error) {
	return &service.UsageBillingApplyResult{Applied: true}, nil
}

func gc320LiveGroup(platform string) *service.Group {
	price := 0.04
	return &service.Group{
		ID: gc320LiveGroupID, Status: service.StatusActive, Hydrated: true,
		Platform: platform, SubscriptionType: service.SubscriptionTypeStandard, RateMultiplier: 1,
		AllowImageGeneration: true,
		ImagePrice1K:         &price, ImagePrice2K: &price, ImagePrice4K: &price,
	}
}

// gc320LiveRouter 用生产同款装配：RegisterGatewayRoutes + 真实两套 handler。
func gc320LiveRouter(t *testing.T, group *service.Group, accounts []service.Account, routes []service.CompositeModelRoute) (*gin.Engine, *gc320LiveUpstream, *gc320LiveUsage) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	t.Setenv(xai.EnvAllowUnsafeURLOverrides, "true")

	cfg := &config.Config{RunMode: config.RunModeSimple}
	cfg.Gateway.MaxBodySize = 4 << 20
	cfg.Gateway.TextMaxBodySize = 1 << 20
	cfg.Gateway.MaxAccountSwitches = 1
	cfg.Security.URLAllowlist.AllowInsecureHTTP = true

	repo := gc320LiveAccountRepo{accounts: accounts}
	usage := &gc320LiveUsage{}
	upstream := &gc320LiveUpstream{}
	user := &service.User{ID: 9601, Status: service.StatusActive, Balance: 100}

	billingService := service.NewBillingService(cfg, nil)
	billingCache := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billingCache.Stop)
	concurrency := service.NewConcurrencyService(&gc320LiveConcurrency{})

	var compositeResolver *service.CompositeRouteResolver
	if group.Platform == service.PlatformComposite {
		compositeResolver = service.NewCompositeRouteResolver(compositeRouteRepoStub{routes: routes})
	}

	genericGateway := service.NewGatewayService(
		repo, &gc320LiveGroupRepo{group: group}, usage, gc320LiveBilling{}, nil, nil, nil, nil, cfg, nil,
		concurrency, billingService, nil, billingCache, nil,
		upstream, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil, nil,
		compositeResolver, nil, nil,
	)
	openAIGateway := service.NewOpenAIGatewayService(
		repo, usage, gc320LiveBilling{}, nil, nil, nil, nil, cfg, nil, nil,
		billingService, nil, billingCache, upstream, &service.DeferredService{},
		nil, nil, nil, nil, nil, nil, nil,
	)

	handlers := &handler.Handlers{
		Gateway: handler.NewGatewayHandler(
			genericGateway, nil, nil, nil, nil,
			concurrency, billingCache, nil, nil, nil, nil, nil, nil,
			cfg, nil,
		),
		OpenAIGateway: handler.NewOpenAIGatewayHandler(
			openAIGateway, concurrency, billingCache, &service.APIKeyService{},
			nil, nil, nil, nil, cfg,
		),
		AsyncImage: handler.NewAsyncImageHandler(nil, nil),
	}

	apiKey := &service.APIKey{ID: 9611, UserID: user.ID, Key: "site-key", Status: service.StatusActive,
		GroupID: &group.ID, Group: group, User: user}

	router := gin.New()
	RegisterGatewayRoutes(
		router,
		handlers,
		servermiddleware.APIKeyAuthMiddleware(func(c *gin.Context) {
			c.Set(string(servermiddleware.ContextKeyAPIKey), apiKey)
			c.Set(string(servermiddleware.ContextKeyUser), servermiddleware.AuthSubject{UserID: user.ID, Concurrency: 4})
			c.Next()
		}),
		nil, nil, nil, nil, compositeResolver, cfg, nil,
	)
	return router, upstream, usage
}

type gc320LiveGroupRepo struct {
	service.GroupRepository
	group *service.Group
}

func (r *gc320LiveGroupRepo) GetByIDLite(_ context.Context, id int64) (*service.Group, error) {
	if r.group == nil || id != r.group.ID {
		return nil, service.ErrGroupNotFound
	}
	return r.group, nil
}

type gc320LiveConcurrency struct{ gc320LiveConcurrencyCache }

type gc320LiveConcurrencyCache struct {
	service.ConcurrencyCache
}

func (c gc320LiveConcurrencyCache) AcquireAccountSlot(context.Context, int64, int, string) (bool, error) {
	return true, nil
}
func (c gc320LiveConcurrencyCache) ReleaseAccountSlot(context.Context, int64, string) error {
	return nil
}
func (c gc320LiveConcurrencyCache) AcquireUserSlot(context.Context, int64, int, string) (bool, error) {
	return true, nil
}
func (c gc320LiveConcurrencyCache) ReleaseUserSlot(context.Context, int64, string) error { return nil }
func (c gc320LiveConcurrencyCache) GetAccountConcurrency(context.Context, int64) (int, error) {
	return 0, nil
}
func (c gc320LiveConcurrencyCache) GetUserConcurrency(context.Context, int64) (int, error) {
	return 0, nil
}
func (c gc320LiveConcurrencyCache) IncrementAccountWaitCount(context.Context, int64, int) (bool, error) {
	return true, nil
}
func (c gc320LiveConcurrencyCache) DecrementAccountWaitCount(context.Context, int64) error {
	return nil
}
func (c gc320LiveConcurrencyCache) GetAccountWaitingCount(context.Context, int64) (int, error) {
	return 0, nil
}
func (c gc320LiveConcurrencyCache) IncrementWaitCount(context.Context, int64, int) (bool, error) {
	return true, nil
}
func (c gc320LiveConcurrencyCache) DecrementWaitCount(context.Context, int64) error { return nil }
func (c gc320LiveConcurrencyCache) GetAccountsLoadBatch(context.Context, []service.AccountWithConcurrency) (map[int64]*service.AccountLoadInfo, error) {
	return nil, nil
}
func (c gc320LiveConcurrencyCache) GetAccountsLoad(context.Context, []service.AccountWithConcurrency) (map[int64]*service.AccountLoadInfo, error) {
	return nil, nil
}

func gc320LivePost(t *testing.T, router *gin.Engine, path, body, protocol string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if protocol != "" {
		req.Header.Set(service.ImageProtocolHintHeader, protocol)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func gc320LiveOpenAIAccount() service.Account {
	return service.Account{
		ID: 9701, Name: "gc320-openai", Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey,
		Status: service.StatusActive, Schedulable: true, Concurrency: 4, Priority: 0,
		GroupIDs: []int64{gc320LiveGroupID},
		AccountGroups: []service.AccountGroup{
			{AccountID: 9701, GroupID: gc320LiveGroupID, Priority: 1},
		},
		Credentials: map[string]any{
			"api_key":       "gc320-openai-fixture-key",
			"base_url":      "https://gc320-openai-fixture.test/v1",
			"model_mapping": map[string]any{"gpt-image-2": "gpt-image-2"},
		},
	}
}

func gc320LiveGrokAccount(model string) service.Account {
	return service.Account{
		ID: 9702, Name: "gc320-grok", Platform: service.PlatformGrok, Type: service.AccountTypeAPIKey,
		Status: service.StatusActive, Schedulable: true, Concurrency: 4, Priority: 0,
		GroupIDs: []int64{gc320LiveGroupID},
		AccountGroups: []service.AccountGroup{
			{AccountID: 9702, GroupID: gc320LiveGroupID, Priority: 1},
		},
		Credentials: map[string]any{
			"api_key":       "gc320-grok-fixture-key",
			"base_url":      "https://gc320-grok-fixture.test/v1",
			"model_mapping": map[string]any{model: model},
		},
	}
}

// 具体 OpenAI 分组：无提示沿用旧行为；本族提示被接受且不上送；冲突/未知拒绝且零出网。
func TestGC320A04ConcreteGroupHintKeepsOriginalHandler(t *testing.T) {
	accounts := []service.Account{gc320LiveOpenAIAccount()}
	group := gc320LiveGroup(service.PlatformOpenAI)
	router, upstream, _ := gc320LiveRouter(t, group, accounts, nil)
	body := `{"model":"gpt-image-2","prompt":"gc320 draw","n":1}`

	t.Run("no_hint_legacy_behaviour", func(t *testing.T) {
		upstream.reset()
		rec := gc320LivePost(t, router, "/v1/images/generations", body, "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		captured := upstream.snapshot()
		require.Len(t, captured, 1)
		require.Equal(t, int64(9701), captured[0].accountID)
		require.Equal(t, "/v1/images/generations", captured[0].path)
		require.Equal(t, "gpt-image-2", captured[0].model)
		require.Empty(t, captured[0].protocolHeader)
	})

	t.Run("own_family_hint_accepted_and_private", func(t *testing.T) {
		upstream.reset()
		rec := gc320LivePost(t, router, "/v1/images/generations", body, service.ImageProtocolOpenAI)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		captured := upstream.snapshot()
		require.Len(t, captured, 1, "an own-family hint must keep the already-allowed OpenAI handler")
		require.Equal(t, int64(9701), captured[0].accountID)
		require.Equal(t, "/v1/images/generations", captured[0].path)
		require.Empty(t, captured[0].protocolHeader, "the private hint must never reach the upstream")
	})

	t.Run("conflicting_hint_rejected_without_egress", func(t *testing.T) {
		upstream.reset()
		rec := gc320LivePost(t, router, "/v1/images/generations", body, service.ImageProtocolGrok)
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), "invalid_request_error")
		require.Empty(t, upstream.snapshot(), "a rejected hint must not reach any upstream")
	})

	t.Run("unknown_hint_rejected_without_egress", func(t *testing.T) {
		upstream.reset()
		rec := gc320LivePost(t, router, "/v1/images/generations", body, "dall-e")
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		require.Empty(t, upstream.snapshot())
	})
}

// 具体 Grok 分组（含 edits 入口 multipart）：同一组开关与私有头语义。
func TestGC320A04ConcreteGrokGroupHintAndMultipart(t *testing.T) {
	const model = "grok-imagine-image-2.0"
	accounts := []service.Account{gc320LiveGrokAccount(model)}
	group := gc320LiveGroup(service.PlatformGrok)
	router, upstream, _ := gc320LiveRouter(t, group, accounts, nil)
	body := `{"model":"` + model + `","prompt":"gc320 draw","n":1}`

	t.Run("no_hint_legacy_behaviour", func(t *testing.T) {
		upstream.reset()
		rec := gc320LivePost(t, router, "/v1/images/generations", body, "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		captured := upstream.snapshot()
		require.Len(t, captured, 1)
		require.Equal(t, int64(9702), captured[0].accountID)
		require.Equal(t, "/v1/images/generations", captured[0].path)
	})

	t.Run("own_family_hint_accepted_and_private", func(t *testing.T) {
		upstream.reset()
		rec := gc320LivePost(t, router, "/v1/images/generations", body, service.ImageProtocolGrok)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		captured := upstream.snapshot()
		require.Len(t, captured, 1, "an own-family hint must keep the already-allowed Grok handler")
		require.Equal(t, int64(9702), captured[0].accountID)
		require.Empty(t, captured[0].protocolHeader)
	})

	t.Run("openai_hint_cannot_move_a_grok_group", func(t *testing.T) {
		upstream.reset()
		rec := gc320LivePost(t, router, "/v1/images/generations", body, service.ImageProtocolOpenAI)
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		require.Empty(t, upstream.snapshot())
	})

	t.Run("multipart_edits_own_family_hint_accepted_and_private", func(t *testing.T) {
		upstream.reset()
		var buf bytes.Buffer
		writer := multipart.NewWriter(&buf)
		require.NoError(t, writer.WriteField("model", model))
		require.NoError(t, writer.WriteField("prompt", "gc320 edit"))
		part, err := writer.CreateFormFile("image", "input.png")
		require.NoError(t, err)
		_, err = part.Write([]byte("\x89PNG\r\n\x1a\ngc320"))
		require.NoError(t, err)
		require.NoError(t, writer.Close())

		req := httptest.NewRequest(http.MethodPost, "/v1/images/edits", &buf)
		req.Header.Set("Content-Type", writer.FormDataContentType())
		req.Header.Set(service.ImageProtocolHintHeader, service.ImageProtocolGrok)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		captured := upstream.snapshot()
		require.Len(t, captured, 1)
		require.Equal(t, int64(9702), captured[0].accountID)
		require.Equal(t, "/v1/images/edits", captured[0].path)
		require.Empty(t, captured[0].protocolHeader)
	})
}

// 复合分组：同一公开名在 OpenAI 与 Grok 各有一个账号，合法提示在同一 Images
// 入口实达对应处理器；越权提示零出网。公开名取 grok 生图族命名，使
// /v1/images 入口的模型校验对两族账号都成立（上游模型由账号 mapping 决定）。
func TestGC320A04CompositeSharedNameHintDispatchesRealHandler(t *testing.T) {
	const publicModel = "grok-imagine-image-gc320"
	openAI := service.Account{
		ID: 9711, Name: "gc320-composite-openai", Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey,
		Status: service.StatusActive, Schedulable: true, Concurrency: 4, Priority: 0,
		GroupIDs: []int64{gc320LiveGroupID},
		AccountGroups: []service.AccountGroup{
			{AccountID: 9711, GroupID: gc320LiveGroupID, Priority: 1},
		},
		Credentials: map[string]any{
			"api_key":       "gc320-composite-openai-key",
			"base_url":      "https://gc320-openai-fixture.test/v1",
			"model_mapping": map[string]any{publicModel: "gpt-image-2"},
		},
	}
	grok := service.Account{
		ID: 9712, Name: "gc320-composite-grok", Platform: service.PlatformGrok, Type: service.AccountTypeAPIKey,
		Status: service.StatusActive, Schedulable: true, Concurrency: 4, Priority: 1,
		GroupIDs: []int64{gc320LiveGroupID},
		AccountGroups: []service.AccountGroup{
			{AccountID: 9712, GroupID: gc320LiveGroupID, Priority: 1},
		},
		Credentials: map[string]any{
			"api_key":       "gc320-composite-grok-key",
			"base_url":      "https://gc320-grok-fixture.test/v1",
			"model_mapping": map[string]any{publicModel: "grok-imagine-image"},
		},
	}
	group := gc320LiveGroup(service.PlatformComposite)
	router, upstream, _ := gc320LiveRouter(t, group, []service.Account{openAI, grok}, nil)
	body := `{"model":"` + publicModel + `","prompt":"gc320 draw","n":1}`

	t.Run("hint_picks_the_matching_handler", func(t *testing.T) {
		upstream.reset()
		rec := gc320LivePost(t, router, "/v1/images/generations", body, service.ImageProtocolGrok)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		captured := upstream.snapshot()
		require.Len(t, captured, 1)
		require.Equal(t, int64(9712), captured[0].accountID, "a legal grok hint must reach the Grok account")
		require.Equal(t, "gc320-grok-fixture.test", captured[0].host)
		require.Empty(t, captured[0].protocolHeader)

		upstream.reset()
		rec = gc320LivePost(t, router, "/v1/images/generations", body, service.ImageProtocolOpenAI)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		captured = upstream.snapshot()
		require.Len(t, captured, 1)
		require.Equal(t, int64(9711), captured[0].accountID, "a legal openai hint must reach the OpenAI account")
		require.Equal(t, "gc320-openai-fixture.test", captured[0].host)
		require.Empty(t, captured[0].protocolHeader)
	})

	t.Run("gemini_hint_is_not_a_bypass", func(t *testing.T) {
		upstream.reset()
		rec := gc320LivePost(t, router, "/v1/images/generations", body, service.ImageProtocolGemini)
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), "/v1beta")
		require.Empty(t, upstream.snapshot())
	})

}

// gc320LiveDiscoveryEntry 解析 /v1/models?include=image_protocols 的协议字段（区分缺失/空数组）。
type gc320LiveDiscoveryEntry struct {
	ID               string
	Protocols        []string
	ProtocolsPresent bool
	Preferred        string
	PreferredPresent bool
}

func gc320LiveDiscovery(t *testing.T, router *gin.Engine) map[string]gc320LiveDiscoveryEntry {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/models?include=image_protocols", nil)
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var raw struct {
		Data []map[string]json.RawMessage `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
	out := make(map[string]gc320LiveDiscoveryEntry, len(raw.Data))
	for _, entry := range raw.Data {
		var id string
		require.NoError(t, json.Unmarshal(entry["id"], &id))
		item := gc320LiveDiscoveryEntry{ID: id}
		if protocols, ok := entry["image_protocols"]; ok {
			item.ProtocolsPresent = true
			require.NoError(t, json.Unmarshal(protocols, &item.Protocols))
		}
		if preferred, ok := entry["preferred_image_protocol"]; ok {
			item.PreferredPresent = true
			require.NoError(t, json.Unmarshal(preferred, &item.Preferred))
		}
		out[id] = item
	}
	return out
}

// 具体 OpenAI 分组：入口实际能服务的兼容族（gemini 兼容族 / seedream 族 / grok 族）
// 在无提示时 200 出网，发现与手选必须同源：发现给出 openai、手选 openai 200 且
// 实达同一账号同一处理器、异族提示 400 零出网；无依据别名 public-image 仍省略字段。
func TestGC320A04ConcreteOpenAICompatibleFamiliesDiscoveryAndHint(t *testing.T) {
	account := gc320LiveOpenAIAccount()
	account.Credentials["model_mapping"] = map[string]any{
		"gpt-image-2":            "gpt-image-2",
		"gemini-3.1-flash-image": "gemini-3.1-flash-image",
		"seedream-3.0":           "seedream-3.0",
		"grok-imagine-image":     "grok-imagine-image",
		"public-image":           "gpt-image-2",
	}
	group := gc320LiveGroup(service.PlatformOpenAI)
	router, upstream, _ := gc320LiveRouter(t, group, []service.Account{account}, nil)

	discovery := gc320LiveDiscovery(t, router)
	for _, model := range []string{"gpt-image-2", "gemini-3.1-flash-image", "seedream-3.0", "grok-imagine-image"} {
		entry, visible := discovery[model]
		require.True(t, visible, "%s must be visible in discovery", model)
		require.True(t, entry.ProtocolsPresent,
			"the OpenAI images entry serves %s without a hint; discovery must not omit image_protocols", model)
		require.Equal(t, []string{service.ImageProtocolOpenAI}, entry.Protocols, model)
		require.True(t, entry.PreferredPresent, model)
		require.Equal(t, service.ImageProtocolOpenAI, entry.Preferred, model)
	}
	alias, visible := discovery["public-image"]
	require.True(t, visible, "public-image must stay in the visible list")
	require.False(t, alias.ProtocolsPresent,
		"an alias with no model-name family evidence must keep omitting image_protocols")
	require.False(t, alias.PreferredPresent)

	for _, model := range []string{"gpt-image-2", "gemini-3.1-flash-image", "seedream-3.0", "grok-imagine-image"} {
		body := `{"model":"` + model + `","prompt":"gc320 draw","n":1}`
		t.Run("no_hint/"+model, func(t *testing.T) {
			upstream.reset()
			rec := gc320LivePost(t, router, "/v1/images/generations", body, "")
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			captured := upstream.snapshot()
			require.Len(t, captured, 1)
			require.Equal(t, int64(9701), captured[0].accountID)
			require.Equal(t, model, captured[0].model)
		})
		t.Run("own_hint/"+model, func(t *testing.T) {
			upstream.reset()
			rec := gc320LivePost(t, router, "/v1/images/generations", body, service.ImageProtocolOpenAI)
			require.Equal(t, http.StatusOK, rec.Code,
				"discovery advertises openai for %s, so selecting openai must succeed", model)
			captured := upstream.snapshot()
			require.Len(t, captured, 1)
			require.Equal(t, int64(9701), captured[0].accountID)
			require.Equal(t, model, captured[0].model)
			require.Empty(t, captured[0].protocolHeader)
		})
		t.Run("conflicting_hint/"+model, func(t *testing.T) {
			upstream.reset()
			rec := gc320LivePost(t, router, "/v1/images/generations", body, service.ImageProtocolGrok)
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			require.Empty(t, upstream.snapshot(), "a conflicting hint must not reach any upstream")
		})
	}

	t.Run("alias_without_evidence_is_not_advertised", func(t *testing.T) {
		upstream.reset()
		rec := gc320LivePost(t, router, "/v1/images/generations", `{"model":"public-image","prompt":"gc320 draw","n":1}`, service.ImageProtocolOpenAI)
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		require.Empty(t, upstream.snapshot())
	})
}

// 具体 Grok 分组：GrokImages 入口没有模型族谓词，gpt-image-2 无提示 200 出网；
// 发现与手选同源给出 grok、手选 grok 200 实达同一账号、openai 提示 400 零出网；
// 文本/视频模型不得从名称猜成可用。
func TestGC320A04ConcreteGrokCompatibleFamiliesDiscoveryAndHint(t *testing.T) {
	account := gc320LiveGrokAccount("grok-imagine-image-2.0")
	account.Credentials["model_mapping"] = map[string]any{
		"grok-imagine-image-2.0": "grok-imagine-image-2.0",
		"gpt-image-2":            "gpt-image-2",
		"grok-4.7":               "grok-4.7",
		"grok-imagine-video":     "grok-imagine-video",
	}
	group := gc320LiveGroup(service.PlatformGrok)
	router, upstream, _ := gc320LiveRouter(t, group, []service.Account{account}, nil)

	discovery := gc320LiveDiscovery(t, router)
	for _, model := range []string{"grok-imagine-image-2.0", "gpt-image-2"} {
		entry, visible := discovery[model]
		require.True(t, visible, "%s must be visible in discovery", model)
		require.True(t, entry.ProtocolsPresent,
			"the Grok images entry serves %s without a hint; discovery must not omit image_protocols", model)
		require.Equal(t, []string{service.ImageProtocolGrok}, entry.Protocols, model)
		require.Equal(t, service.ImageProtocolGrok, entry.Preferred, model)
	}
	for _, model := range []string{"grok-4.7", "grok-imagine-video"} {
		entry, visible := discovery[model]
		require.True(t, visible)
		require.False(t, entry.ProtocolsPresent,
			"a text/video model must not be advertised as image-capable (%s)", model)
	}

	for _, model := range []string{"grok-imagine-image-2.0", "gpt-image-2"} {
		body := `{"model":"` + model + `","prompt":"gc320 draw","n":1}`
		t.Run("no_hint/"+model, func(t *testing.T) {
			upstream.reset()
			rec := gc320LivePost(t, router, "/v1/images/generations", body, "")
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			captured := upstream.snapshot()
			require.Len(t, captured, 1)
			require.Equal(t, int64(9702), captured[0].accountID)
			require.Equal(t, model, captured[0].model)
		})
		t.Run("own_hint/"+model, func(t *testing.T) {
			upstream.reset()
			rec := gc320LivePost(t, router, "/v1/images/generations", body, service.ImageProtocolGrok)
			require.Equal(t, http.StatusOK, rec.Code,
				"discovery advertises grok for %s, so selecting grok must succeed", model)
			captured := upstream.snapshot()
			require.Len(t, captured, 1)
			require.Equal(t, int64(9702), captured[0].accountID)
			require.Equal(t, model, captured[0].model)
			require.Empty(t, captured[0].protocolHeader)
		})
		t.Run("conflicting_hint/"+model, func(t *testing.T) {
			upstream.reset()
			rec := gc320LivePost(t, router, "/v1/images/generations", body, service.ImageProtocolOpenAI)
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			require.Empty(t, upstream.snapshot(), "a conflicting hint must not reach any upstream")
		})
	}
}
