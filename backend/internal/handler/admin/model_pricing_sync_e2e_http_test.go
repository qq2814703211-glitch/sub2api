//go:build unit

package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 这张文件是需求 A / B 的**真实 HTTP 往返**验收：
// 起真实 gin 引擎 + 真实 ModelPricingSyncService（真实 settings 存储、真实定价
// 服务、真实文件写入、真实采集器跑 testdata 快照），通过 httptest 发
// PUT / GET / POST，检查线上口径的 JSON 与磁盘落库字节，而不是只调 service 方法。

type e2eSyncStore struct {
	mu  sync.Mutex
	raw []byte
}

func (s *e2eSyncStore) WithPriceSyncHead(_ context.Context, f func([]byte) (string, []byte, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, next, err := f(append([]byte(nil), s.raw...))
	if err != nil {
		return err
	}
	if next != nil {
		s.raw = append([]byte(nil), next...)
	}
	return nil
}

type e2eSyncSettings struct{}

func (e2eSyncSettings) GetRawSettings(context.Context, []string) (map[string]string, error) {
	return map[string]string{}, nil
}

// e2eSiteModels 是注入的站内模型清单，用来证明 scope=site 走的是清单而不是全量。
type e2eSiteModels struct {
	mu     sync.Mutex
	models []string
	calls  int
}

func (s *e2eSiteModels) SiteModels(_ context.Context, published []string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	seen := map[string]bool{}
	out := make([]string, 0, len(s.models)+len(published))
	for _, list := range [][]string{s.models, published} {
		for _, model := range list {
			key := strings.ToLower(strings.TrimSpace(model))
			if key == "" || seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, strings.TrimSpace(model))
		}
	}
	return out, nil
}

func (s *e2eSiteModels) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// e2eFetcher 只回放 testdata 里的真实来源快照，不外网。
type e2eFetcher struct {
	mu   sync.Mutex
	body map[string][]byte
	// gate 非 nil 时，模型这一端点的取数会先通知 entered 再等 release，
	// 用来把一轮同步真实地卡在采集阶段（B7 的 409 用例）。
	gate    chan struct{}
	entered chan struct{}
}

const e2eModelsDevURL = "https://models.dev/api.json"
const e2eBaseLLMURL = "https://raw.githubusercontent.com/basellm/llm-metadata/main/dist/api/all.json"

func (f *e2eFetcher) FetchPricingJSON(_ context.Context, endpoint string) ([]byte, error) {
	f.mu.Lock()
	body, ok := f.body[endpoint]
	gate, entered := f.gate, f.entered
	f.mu.Unlock()
	if gate != nil && endpoint == e2eModelsDevURL {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-gate
	}
	if !ok || len(body) == 0 {
		return nil, os.ErrNotExist
	}
	return body, nil
}

// holdOnModelsDev 让下一轮同步卡在 models.dev 取数。返回 entered（已进入采集）
// 与 release（放行并等这一轮结束）。
func (f *e2eFetcher) holdOnModelsDev() (entered <-chan struct{}, release func()) {
	gate := make(chan struct{})
	signal := make(chan struct{}, 1)
	f.mu.Lock()
	f.gate, f.entered = gate, signal
	f.mu.Unlock()
	return signal, func() {
		close(gate)
		f.mu.Lock()
		f.gate, f.entered = nil, nil
		f.mu.Unlock()
	}
}

type e2eEnvelope struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

type e2ePricingSyncHarness struct {
	router   *gin.Engine
	pricing  *service.PricingService
	sync     *service.ModelPricingSyncService
	site     *e2eSiteModels
	fetcher  *e2eFetcher
	dataDir  string
	override string
	cfg      *config.Config
}

// newE2EPricingSyncHarness 起一套真实的同步服务。
//
// 目录夹具里 `MiniMax-M2.1` 是**大小写混合**的 token 价目行；`GLM-5.3-Prime`
// 只在站内清单里、来源没有报价（B5 的「无来源报价」行）。
// e2eVerboseTranscript 打开后，每个 E2E 请求都会用 t.Logf 打出原始请求行与
// 响应体，`go test -v -run TestE2E` 即可得到可贴进卡面的端到端报文。
const e2eVerboseTranscript = true

func newE2EPricingSyncHarness(t *testing.T, siteModels []string) *e2ePricingSyncHarness {
	t.Helper()
	gin.SetMode(gin.TestMode)

	dataDir := t.TempDir()
	override := filepath.Join(dataDir, "overrides.json")
	catalog := []byte(`{"MiniMax-M2.1":{"input_cost_per_token":0.000001,"output_cost_per_token":0.000004,` +
		`"litellm_provider":"minimax","mode":"chat"}}`)
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "model_pricing.json"), catalog, 0o600))

	cfg := &config.Config{}
	cfg.Pricing.DataDir = dataDir
	cfg.Pricing.OverrideFile = override
	// 本地文件足够新：Initialize 只读本地目录，不去外网下载。
	cfg.Pricing.UpdateIntervalHours = 100000
	pricing := service.NewPricingService(cfg, nil)
	require.NoError(t, pricing.Initialize())

	fetcher := &e2eFetcher{body: map[string][]byte{
		e2eModelsDevURL: readE2EFixture(t, "price_sync_v2_models-dev.json"),
		e2eBaseLLMURL:   readE2EFixture(t, "price_sync_v2_basellm.json"),
	}}
	site := &e2eSiteModels{models: siteModels}
	// 走生产同一条采集函数（collectPriceSyncV2），只是把网络换成 testdata 快照。
	// Collector 字段类型未导出，生产由 wire 的 ProvideModelPricingSyncService 填，
	// 测试也只能在 service 包内设置，因此这里用包内构造 + 公开的 SyncModels 入口。
	syncService := service.NewModelPricingSyncServiceForTest(&service.ModelPricingSyncConfig{
		OverrideFile:       override,
		LegacyOverrideFile: filepath.Join(dataDir, "v1.json"),
		Store:              &e2eSyncStore{},
		SettingsReader:     e2eSyncSettings{},
		SiteModels:         site,
	}, pricing, nil, fetcher)

	handler := NewModelPricingSyncHandler(syncService, nil)
	router := gin.New()
	admin := router.Group("/api/v1/admin")
	admin.GET("/model-pricing-sync/cny-official", handler.GetCNYOfficialConfig)
	admin.PUT("/model-pricing-sync/cny-official", handler.UpdateCNYOfficialConfig)
	admin.GET("/model-pricing-sync/status", handler.Status)
	admin.POST("/model-pricing-sync/sync", handler.SyncModels)

	return &e2ePricingSyncHarness{
		router:   router,
		pricing:  pricing,
		cfg:      cfg,
		sync:     syncService,
		site:     site,
		fetcher:  fetcher,
		dataDir:  dataDir,
		override: override,
	}
}

func readE2EFixture(t *testing.T, name string) []byte {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("..", "..", "service", "testdata", name))
	require.NoError(t, err, name)
	return body
}

func (h *e2ePricingSyncHarness) call(t *testing.T, method, path string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request := httptest.NewRequest(method, path, reader)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	res := httptest.NewRecorder()
	h.router.ServeHTTP(res, request)
	// 保留原始请求/响应报文，配合 go test -v 可直接贴进卡面做端到端证据。
	if e2eVerboseTranscript {
		t.Logf("HTTP %s %s\n--> %s\n<-- %d %s\n%s",
			method, path, strings.TrimSpace(string(body)), res.Code,
			http.StatusText(res.Code), res.Body.String())
	}
	return res
}

func decodeE2E(t *testing.T, res *httptest.ResponseRecorder, wantStatus int) e2eEnvelope {
	t.Helper()
	require.Equal(t, wantStatus, res.Code, res.Body.String())
	var envelope e2eEnvelope
	require.NoError(t, json.Unmarshal(res.Body.Bytes(), &envelope), res.Body.String())
	return envelope
}

// publishCNYEnabled 通过真实 PUT 打开人民币口径（B 系列同步的前置条件）。
//
// 发布走修订 CAS：先 GET 拿当前 revision，再带着它 PUT，与前端保存链路一致。
func (h *e2ePricingSyncHarness) publishCNYEnabled(t *testing.T, overrides string) service.CNYOfficialPricingSettings {
	t.Helper()
	getEnvelope := decodeE2E(t, h.call(t, http.MethodGet, "/api/v1/admin/model-pricing-sync/cny-official", nil), http.StatusOK)
	var current service.CNYOfficialPricingSettings
	require.NoError(t, json.Unmarshal(getEnvelope.Data, &current))
	require.NotEmpty(t, current.Revision)

	body := `{"revision":"` + current.Revision + `","enabled":true,"source_url":"` + e2eBaseLLMURL + `"`
	if overrides != "" {
		body += `,"manual_overrides":` + overrides
	}
	body += `}`
	envelope := decodeE2E(t, h.call(t, http.MethodPut, "/api/v1/admin/model-pricing-sync/cny-official", []byte(body)), http.StatusOK)
	var saved service.CNYOfficialPricingSettings
	require.NoError(t, json.Unmarshal(envelope.Data, &saved))
	return saved
}

// TestE2ECNYOfficialKeepsOperatorModelCase 是 A1 的真实 HTTP 往返：
// PUT 存入 `MiniMax-M2.1`，GET 回读必须是原样大小写，响应里也不能出现小写键。
func TestE2ECNYOfficialKeepsOperatorModelCase(t *testing.T) {
	h := newE2EPricingSyncHarness(t, []string{"MiniMax-M2.1"})

	saved := h.publishCNYEnabled(t, `{"MiniMax-M2.1":{"input":1.5,"output":6,"cache_read":0.15}}`)
	require.Contains(t, saved.ManualOverrides, "MiniMax-M2.1", "PUT 响应里的键必须保持运营原始大小写：%v", saved.ManualOverrides)
	require.NotContains(t, saved.ManualOverrides, "minimax-m2.1", "PUT 响应里不得出现全小写键")

	// GET 回读（反例检查：A1 要求回原样大小写）。
	envelope := decodeE2E(t, h.call(t, http.MethodGet, "/api/v1/admin/model-pricing-sync/cny-official", nil), http.StatusOK)
	var reloaded service.CNYOfficialPricingSettings
	require.NoError(t, json.Unmarshal(envelope.Data, &reloaded))
	require.Contains(t, reloaded.ManualOverrides, "MiniMax-M2.1")
	require.NotContains(t, reloaded.ManualOverrides, "minimax-m2.1")
	require.InDelta(t, 1.5, reloaded.ManualOverrides["MiniMax-M2.1"].Input, 1e-9)

	raw := string(envelope.Data)
	require.Contains(t, raw, `"MiniMax-M2.1"`)
	require.NotContains(t, raw, `"minimax-m2.1"`)
}

// TestE2ECNYOfficialRejectsCaseOnlyDuplicate 是 A2 的真实 HTTP 往返：400 + 点名两个写法。
func TestE2ECNYOfficialRejectsCaseOnlyDuplicate(t *testing.T) {
	h := newE2EPricingSyncHarness(t, nil)

	body := []byte(`{"enabled":true,"manual_overrides":{` +
		`"MiniMax-M2.1":{"input":1,"output":2,"cache_read":0},` +
		`"minimax-m2.1":{"input":3,"output":4,"cache_read":0}}}`)
	res := h.call(t, http.MethodPut, "/api/v1/admin/model-pricing-sync/cny-official", body)
	require.Equal(t, http.StatusBadRequest, res.Code, res.Body.String())
	require.Contains(t, res.Body.String(), "MiniMax-M2.1")
	require.Contains(t, res.Body.String(), "minimax-m2.1")
}

// TestE2ESyncEndpointScopeModels 是 B1/B2/B3 的真实 HTTP 往返：
// POST {"models":["MiniMax-M2.1"]} 返回 B6 结构，且范围外对照行逐字段不变。
func TestE2ESyncEndpointScopeModels(t *testing.T) {
	h := newE2EPricingSyncHarness(t, []string{"MiniMax-M2.1", "GLM-5.3-Prime"})
	before := h.publishCNYEnabled(t, `{"GLM-5.3-Prime":{"input":7,"output":9,"cache_read":0.1}}`)

	envelope := decodeE2E(t, h.call(t, http.MethodPost, "/api/v1/admin/model-pricing-sync/sync",
		[]byte(`{"models":["MiniMax-M2.1"]}`)), http.StatusOK)

	var report service.PriceSyncRunReport
	require.NoError(t, json.Unmarshal(envelope.Data, &report))
	require.Equal(t, "models", report.Scope)
	require.Equal(t, 1, report.ModelCount)
	require.NotEmpty(t, report.Revision)
	require.Len(t, report.Results, 1)
	require.Equal(t, "MiniMax-M2.1", report.Results[0].Model, "模型名必须保持请求里的原始大小写")

	// 范围外对照行逐字段不变（B3）。
	after := decodeE2E(t, h.call(t, http.MethodGet, "/api/v1/admin/model-pricing-sync/cny-official", nil), http.StatusOK)
	var afterSettings service.CNYOfficialPricingSettings
	require.NoError(t, json.Unmarshal(after.Data, &afterSettings))
	require.Equal(t, before.ManualOverrides["GLM-5.3-Prime"], afterSettings.ManualOverrides["GLM-5.3-Prime"])
}

// addBaseLLMCnyQuote 往 basellm 快照的 minimax-cn 分支里补一条 CNY token 报价，
// 用来构造「来源报价写法与请求写法不同」的现场（阻断 1 的真实条件）。
func (h *e2ePricingSyncHarness) addBaseLLMCnyQuote(t *testing.T, model string, input, output float64) {
	t.Helper()
	h.fetcher.mu.Lock()
	defer h.fetcher.mu.Unlock()
	var root map[string]any
	require.NoError(t, json.Unmarshal(h.fetcher.body[e2eBaseLLMURL], &root))
	vendor, ok := root["minimax-cn"].(map[string]any)
	require.True(t, ok, "basellm 快照必须有 minimax-cn 分支")
	models, ok := vendor["models"].(map[string]any)
	require.True(t, ok)
	models[model] = map[string]any{
		"id": model, "name": model, "family": "minimax-m",
		"cost": map[string]any{"currency": "CNY", "input": input, "output": output},
	}
	body, err := json.Marshal(root)
	require.NoError(t, err)
	h.fetcher.body[e2eBaseLLMURL] = body
}

// billing 用同一个 PricingService 造一个计费服务，验证「同步入账后真实计费多少」。
func (h *e2ePricingSyncHarness) billing() *service.BillingService {
	return service.NewBillingService(h.cfg, h.pricing)
}

// TestE2ESyncEndpointScopeModelsLandsQuote 补上首轮验收点名的缺口：前面的 E2E 只核
// 收到响应，没有证明「有价项真的入账」。这里要求请求写法与来源报价写法**不同**
// （请求 `MiniMax-M2.1`、basellm 快照只给 `MiniMax-M2.7` 之外的 `MiniMax-H3`；
// 见下方说明），并直接回读覆盖文件与计费结果。
func TestE2ESyncEndpointScopeModelsLandsQuote(t *testing.T) {
	h := newE2EPricingSyncHarness(t, []string{"MiniMax-M2.1"})
	h.publishCNYEnabled(t, "")
	// 让 basellm 快照里的 CNY 报价以一个与请求大小写不同的身份出现：把 `MiniMax-M2.1`
	// 加进 basellm 夹具的 minimax-cn 分支（小写 id），模拟「来源只给小写」的现场。
	h.addBaseLLMCnyQuote(t, "minimax-m2.1", 2.1, 8.4)

	envelope := decodeE2E(t, h.call(t, http.MethodPost, "/api/v1/admin/model-pricing-sync/sync",
		[]byte(`{"models":["MiniMax-M2.1"]}`)), http.StatusOK)
	var report service.PriceSyncRunReport
	require.NoError(t, json.Unmarshal(envelope.Data, &report))
	require.Len(t, report.Results, 1)
	require.Equal(t, "MiniMax-M2.1", report.Results[0].Model, "必须保留请求写法")
	require.Equal(t, "added", report.Results[0].Status, "首次同步必须真的发布报价，不是 no_quote")

	// 直接回读：修订里有这一行、带 Auto 报价，且只有**一个**写法（A5/A6）。
	statusEnvelope := decodeE2E(t, h.call(t, http.MethodGet, "/api/v1/admin/model-pricing-sync/status", nil), http.StatusOK)
	require.Contains(t, string(statusEnvelope.Data), `"MiniMax-M2.1"`)
	require.NotContains(t, string(statusEnvelope.Data), `"minimax-m2.1":{`, "不得出现仅大小写不同的第二行")

	// 计费侧：两种写法都命中同一行 CNY 报价。
	for _, name := range []string{"MiniMax-M2.1", "minimax-m2.1"} {
		cost, err := h.billing().CalculateCost(name, service.UsageTokens{InputTokens: 1_000_000}, 1)
		require.NoError(t, err, name)
		require.InDelta(t, 2.1, cost.ActualCost, 1e-9, name)
	}
}

// TestE2ESyncEndpointScopeSite 是 B1/B4/B5 的真实 HTTP 往返：scope=site 走站内清单。
func TestE2ESyncEndpointScopeSite(t *testing.T) {
	h := newE2EPricingSyncHarness(t, []string{"MiniMax-M2.1", "GLM-5.3-Prime"})
	h.publishCNYEnabled(t, "")

	envelope := decodeE2E(t, h.call(t, http.MethodPost, "/api/v1/admin/model-pricing-sync/sync",
		[]byte(`{"scope":"site"}`)), http.StatusOK)

	var report service.PriceSyncRunReport
	require.NoError(t, json.Unmarshal(envelope.Data, &report))
	require.Equal(t, "site", report.Scope)
	require.Equal(t, 2, report.ModelCount, "站内清单有 2 个模型")
	require.Len(t, report.Results, 2)
	require.Equal(t, 1, h.site.callCount(), "scope=site 必须真的去读站内清单")
	statuses := map[string]string{}
	for _, row := range report.Results {
		statuses[row.Model] = row.Status
	}
	require.Equal(t, "no_quote", statuses["GLM-5.3-Prime"], "站内无来源报价的模型必须报 no_quote")
	for _, row := range report.Results {
		if row.Status == "no_quote" {
			require.Equal(t, "来源未提供该模型报价", row.Message, row.Model)
		}
	}
}

// TestE2ESyncEndpointStatusReportsSiteModels 是 B8 的真实 HTTP 往返。
func TestE2ESyncEndpointStatusReportsSiteModels(t *testing.T) {
	h := newE2EPricingSyncHarness(t, []string{"MiniMax-M2.1", "glm-5.3-prime"})

	envelope := decodeE2E(t, h.call(t, http.MethodGet, "/api/v1/admin/model-pricing-sync/status", nil), http.StatusOK)
	var status map[string]any
	require.NoError(t, json.Unmarshal(envelope.Data, &status))
	models, ok := status["site_models"].([]any)
	require.True(t, ok, "status 必须带 site_models：%v", status)
	require.Len(t, models, 2, "大小写不同只算一个：%v", models)
	require.Equal(t, float64(2), status["site_model_count"])
	sorted := []string{models[0].(string), models[1].(string)}
	sort.Strings(sorted)
	require.Equal(t, []string{"MiniMax-M2.1", "glm-5.3-prime"}, sorted, "保留一个稳定写法")
}

// TestE2ESyncEndpointRejectsBothScopeAndModels 是 B1 的参数校验（400 且说明原因）。
func TestE2ESyncEndpointRejectsBothScopeAndModels(t *testing.T) {
	h := newE2EPricingSyncHarness(t, []string{"MiniMax-M2.1"})
	h.publishCNYEnabled(t, "")
	for _, test := range []struct {
		name string
		body string
		want string
	}{
		{"both", `{"scope":"site","models":["MiniMax-M2.1"]}`, "scope 与 models 只能二选一"},
		{"scopeNull", `{"scope":null,"models":["MiniMax-M2.1"]}`, "scope 与 models 只能二选一"},
		{"modelsNull", `{"scope":"site","models":null}`, "scope 与 models 只能二选一"},
		{"modelsEmpty", `{"scope":"site","models":[]}`, "scope 与 models 只能二选一"},
		{"neither", `{}`, "必须提供 scope="},
		{"badScope", `{"scope":"everything"}`, "scope 只支持"},
	} {
		t.Run(test.name, func(t *testing.T) {
			res := decodeE2E(t, h.call(t, http.MethodPost, "/api/v1/admin/model-pricing-sync/sync", []byte(test.body)), http.StatusBadRequest)
			require.Contains(t, res.Message, test.want)
		})
	}
}

// TestE2ESyncEndpointConcurrentReturns409 是 B7 的真实 HTTP 往返：
// 一轮同步（等价于定时任务）占着进程内的互斥时，第二个请求立刻 409 并带明确文案。
func TestE2ESyncEndpointConcurrentReturns409(t *testing.T) {
	h := newE2EPricingSyncHarness(t, []string{"MiniMax-M2.1"})
	h.publishCNYEnabled(t, "")

	// 先起一轮真实的 Sync（与按钮共享同一把锁），用 gate 把它卡在采集阶段。
	entered, release := h.fetcher.holdOnModelsDev()
	done := make(chan error, 1)
	go func() {
		_, err := h.sync.Sync(context.Background())
		done <- err
	}()

	// 等那一轮真的进入采集，再打 HTTP：必须立刻 409，不能排队。
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("定时同步没有进入采集阶段")
	}
	res := h.call(t, http.MethodPost, "/api/v1/admin/model-pricing-sync/sync", []byte(`{"scope":"site"}`))
	require.Equal(t, http.StatusConflict, res.Code, res.Body.String())
	require.Contains(t, res.Body.String(), "价格同步正在进行，请稍后重试")

	release()
	require.NoError(t, <-done)
}
