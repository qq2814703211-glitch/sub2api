//go:build unit

package handler

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/model"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const (
	qwenOpsModel       = "qwen3.6-plus"
	qwenOpsRequestPath = "/v1/chat/completions"
	qwenOpsResponses   = "/v1/responses"
	qwenOpsUpstreamID  = "req-qwen-ops-fixture"
	qwenOpsPolicyBody  = `{"error":{"message":"Input data may contain inappropriate content.","code":"DataInspectionFailed","type":"DataInspectionFailed","param":"messages"},"echo":"upstream-only-fixture"}`
	qwenOpsAuthBody    = `{"code":"InvalidApiKey","message":"The upstream credential was rejected.","echo":"upstream-only-fixture"}`
)

func TestOpsErrorLoggerQwenInvalidAPIKeyFilter(t *testing.T) {
	ops := service.NewOpsService(nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	qwen := &service.OpsUpstreamErrorEvent{Platform: service.PlatformQwen, UpstreamStatusCode: 401}
	openai := &service.OpsUpstreamErrorEvent{Platform: service.PlatformOpenAI, UpstreamStatusCode: 401}
	for _, tc := range []struct {
		name   string
		events []*service.OpsUpstreamErrorEvent
		skip   bool
	}{
		{"client_admission", nil, true},
		{"final_other_provider", []*service.OpsUpstreamErrorEvent{qwen, openai}, true},
		{"final_qwen", []*service.OpsUpstreamErrorEvent{openai, qwen}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, qwenOpsRequestPath, nil)
			c.Set(service.OpsUpstreamErrorsKey, tc.events)
			require.Equal(t, tc.skip, shouldSkipOpsErrorLog(c, ops, "", `{"error":{"code":"invalid_api_key"}}`, "invalid_api_key"))
		})
	}
}

func TestOpsErrorLoggerQwenForwardedHTTPError(t *testing.T) {
	client, entry, event := forwardQwenOpsHTTPError(t, qwenOpsRequestPath, service.PlatformQwen, http.StatusBadRequest, qwenOpsPolicyBody, false)
	require.Equal(t, http.StatusBadRequest, client.status)
	require.JSONEq(t, `{"error":{"type":"invalid_request_error","message":"Input data may contain inappropriate content.","code":"DataInspectionFailed"}}`, client.body)
	require.Equal(t, service.PlatformQwen, entry.Platform)
	require.Equal(t, qwenOpsModel, entry.RequestedModel)
	require.Equal(t, "upstream", entry.ErrorPhase)
	require.Equal(t, "provider", entry.ErrorOwner)
	require.Equal(t, "http_error", event.Kind)
	requireQwenOpsCodeOnly(t, entry, event, "DataInspectionFailed")
}

func TestOpsErrorLoggerQwenForwardedHTTPFailover(t *testing.T) {
	for _, path := range []string{qwenOpsRequestPath, qwenOpsResponses} {
		t.Run(strings.TrimPrefix(path, "/v1/"), func(t *testing.T) {
			client, entry, event := forwardQwenOpsHTTPError(t, path, service.PlatformQwen, http.StatusUnauthorized, qwenOpsAuthBody, false)
			require.Equal(t, http.StatusBadGateway, client.status)
			require.JSONEq(t, `{"error":{"type":"upstream_error","message":"Upstream authentication failed, please contact administrator","code":"InvalidApiKey"}}`, client.body)
			require.Equal(t, "failover", event.Kind)
			requireQwenOpsCodeOnly(t, entry, event, "InvalidApiKey")
		})
	}
}

func TestOpsErrorLoggerQwenForwardedHTTPFailoverKeepsStartedSSE(t *testing.T) {
	for _, path := range []string{qwenOpsRequestPath, qwenOpsResponses} {
		t.Run(strings.TrimPrefix(path, "/v1/"), func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, path, nil)
			c.Header("Content-Type", "text/event-stream")
			c.Writer.Flush()
			code := "InvalidApiKey"
			(&OpenAIGatewayHandler{}).handleFailoverExhausted(c, &service.UpstreamFailoverError{
				StatusCode:        http.StatusUnauthorized,
				ResponseBody:      []byte(qwenOpsAuthBody),
				QwenHTTPErrorCode: &code,
			}, true)
			require.Equal(t, http.StatusOK, recorder.Code)
			if path == qwenOpsResponses {
				require.Contains(t, recorder.Body.String(), "event: response.failed\n")
				require.Contains(t, recorder.Body.String(), `"code":"upstream_error"`)
			} else {
				require.Contains(t, recorder.Body.String(), "event: error\n")
			}
			require.NotContains(t, recorder.Body.String(), code)
		})
	}
}

func TestOpsErrorLoggerQwenForwardedResponsesHTTPError(t *testing.T) {
	client, entry, event := forwardQwenOpsHTTPError(t, qwenOpsResponses, service.PlatformQwen, http.StatusBadRequest, qwenOpsPolicyBody, false)
	require.Equal(t, http.StatusBadRequest, client.status)
	require.JSONEq(t, `{"error":{"type":"DataInspectionFailed","message":"Input data may contain inappropriate content.","code":"DataInspectionFailed","param":"messages"}}`, client.body)
	require.Equal(t, "http_error", event.Kind)
	requireQwenOpsCodeOnly(t, entry, event, "DataInspectionFailed")
}

func TestOpsErrorLoggerQwenForwardedHTTPCodeAliases(t *testing.T) {
	for _, tc := range []struct {
		code, body string
		status     int
	}{
		{"data_inspection_failed", `{"error":{"code":"data_inspection_failed","message":"rejected"}}`, http.StatusBadRequest},
		{"ModelNotFound", `{"error":{"code":"ModelNotFound","message":"The requested model was not found."}}`, http.StatusNotFound},
		{"model_not_found", `{"error":{"code":"model_not_found","message":"The requested model was not found."}}`, http.StatusNotFound},
		{"Arrearage", `{"code":"Arrearage","message":"The request was rejected."}`, http.StatusBadRequest},
		{"Throttling", `{"error":{"code":"Throttling","message":"The request was rejected."}}`, http.StatusBadRequest},
	} {
		for _, path := range []string{qwenOpsRequestPath, qwenOpsResponses} {
			t.Run(tc.code+path, func(t *testing.T) {
				client, entry, event := forwardQwenOpsHTTPError(t, path, service.PlatformQwen, tc.status, tc.body, false)
				wantStatus, wantType := tc.status, "invalid_request_error"
				if tc.status == http.StatusNotFound {
					wantType = "not_found_error"
					if path == qwenOpsResponses {
						wantStatus, wantType = http.StatusBadGateway, "upstream_error"
					}
				}
				require.Equal(t, wantStatus, client.status)
				require.Equal(t, wantType, gjson.Get(client.body, "error.type").String())
				require.Equal(t, tc.code, gjson.Get(client.body, "error.code").String())
				requireQwenOpsCodeOnly(t, entry, event, tc.code)
			})
		}
	}
}

func TestOpsErrorLoggerQwenForwardedHTTPCodeRetentionBoundaries(t *testing.T) {
	const unknownCode = "upstream-only-fixture"
	for _, tc := range []struct {
		name, platform, body, kind   string
		upstreamStatus, clientStatus int
	}{
		{"unknown", service.PlatformQwen, `{"error":{"code":"` + unknownCode + `","message":"rejected"}}`, "http_error", 400, 400},
		{"non_string", service.PlatformQwen, `{"error":{"code":["DataInspectionFailed"],"message":"rejected"}}`, "http_error", 400, 400},
		{"only_type_and_message", service.PlatformQwen, `{"error":{"type":"DataInspectionFailed","message":"DataInspectionFailed"}}`, "http_error", 400, 400},
		{"malformed", service.PlatformQwen, qwenOpsPolicyBody + " trailing text", "http_error", 400, 400},
		{"unlisted_model_code", service.PlatformQwen, `{"error":{"code":"MODEL_NOT_FOUND","message":"The requested model was not found."}}`, "failover", 400, 400},
		{"other_platform", service.PlatformOpenAI, qwenOpsPolicyBody, "http_error", 400, 400},
		{"other_platform_401", service.PlatformOpenAI, qwenOpsAuthBody, "failover", 401, 502},
		{"status_429", service.PlatformQwen, qwenOpsPolicyBody, "failover", 429, 429},
		{"status_529", service.PlatformQwen, qwenOpsPolicyBody, "failover", 529, 503},
	} {
		for _, path := range []string{qwenOpsRequestPath, qwenOpsResponses} {
			t.Run(tc.name+path, func(t *testing.T) {
				client, entry, event := forwardQwenOpsHTTPError(t, path, tc.platform, tc.upstreamStatus, tc.body, false)
				require.Equal(t, tc.clientStatus, client.status)
				clientCode := gjson.Get(client.body, "error.code")
				if path == qwenOpsResponses && tc.platform == service.PlatformOpenAI && tc.upstreamStatus == http.StatusBadRequest {
					// Native OpenAI Responses already forwards its deterministic error.code.
					require.Equal(t, "DataInspectionFailed", clientCode.String())
				} else {
					require.False(t, clientCode.Exists())
				}
				if tc.upstreamStatus == http.StatusTooManyRequests {
					// 429 非 capacity-shed 且 Retry-After 安全：透传上游冷却提示。
					require.Equal(t, "7", client.header.Get("Retry-After"))
				}
				if tc.upstreamStatus == 529 {
					// 529 不再透传 Retry-After（辉 2026-12-05 裁决 A，跟随上游窄化策略）。
					// 依据 backend/internal/service/retry_after.go 的
					// UpstreamRateLimitRetryAfterSeconds：只有 statusCode == 429 且非
					// capacity-shed 才写入，通用 5xx 一律忽略——上游给出的多分钟窗口会
					// 让客户端睡过一次短暂抖动（#8560、#8938）。
					require.Empty(t, client.header.Get("Retry-After"))
				}
				require.Equal(t, tc.kind, event.Kind)
				require.False(t, entry.IsBusinessLimited)
				require.Nil(t, entry.UpstreamErrorDetail)
				require.Empty(t, event.Detail)
				require.Empty(t, event.UpstreamResponseBody)
				require.NotContains(t, entry.ErrorBody, unknownCode)
				require.NotContains(t, *entry.UpstreamErrorsJSON, unknownCode)
			})
		}
	}
}

func TestOpsErrorLoggerQwenForwardedHTTPBodyLoggingEnabled(t *testing.T) {
	client, entry, event := forwardQwenOpsHTTPError(t, qwenOpsRequestPath, service.PlatformQwen, http.StatusBadRequest, qwenOpsPolicyBody, true)
	require.Equal(t, http.StatusBadRequest, client.status)
	require.Equal(t, "DataInspectionFailed", gjson.Get(client.body, "error.code").String())
	require.NotNil(t, entry.UpstreamErrorDetail)
	require.JSONEq(t, qwenOpsPolicyBody, *entry.UpstreamErrorDetail)
	require.JSONEq(t, qwenOpsPolicyBody, event.Detail)
}

func TestOpsErrorLoggerQwenForwardedHTTPCodeOnlyForFinalAttempt(t *testing.T) {
	const unrelatedBody = `{"error":{"type":"invalid_request_error","message":"unrelated error"}}`
	for _, tc := range []struct {
		name string
		last qwenOpsHTTPFailure
		want int
	}{
		{"non_failover", qwenOpsHTTPFailure{http.StatusBadRequest, unrelatedBody}, http.StatusBadRequest},
		{"failover", qwenOpsHTTPFailure{529, qwenOpsPolicyBody}, http.StatusServiceUnavailable},
	} {
		for _, path := range []string{qwenOpsRequestPath, qwenOpsResponses} {
			t.Run(tc.name+path, func(t *testing.T) {
				client, entry, events := replayQwenOpsHTTPFailures(t, path, service.PlatformQwen, false, nil,
					qwenOpsHTTPFailure{http.StatusUnauthorized, qwenOpsAuthBody}, tc.last)
				require.Equal(t, tc.want, client.status)
				require.False(t, gjson.Get(client.body, "error.code").Exists())
				require.False(t, gjson.Get(entry.ErrorBody, "error.code").Exists())
				require.Len(t, events, 2)
				require.JSONEq(t, `{"error":{"code":"InvalidApiKey"}}`, events[0].Detail)
				require.Empty(t, events[1].Detail)
				require.Nil(t, entry.UpstreamErrorDetail)
				require.NotContains(t, *entry.UpstreamErrorsJSON, "upstream-only-fixture")
			})
		}
	}
}

func TestOpsErrorLoggerQwenForwardedHTTPPassthroughOverridesClientCode(t *testing.T) {
	customStatus, customMessage := http.StatusUnprocessableEntity, "Operator-defined response"
	passthrough := service.NewErrorPassthroughService(&errorPassthroughRepoStub{rules: []*model.ErrorPassthroughRule{{
		ID:            1,
		Name:          "Qwen fixture override",
		Enabled:       true,
		ErrorCodes:    []int{http.StatusBadRequest, http.StatusUnauthorized},
		MatchMode:     model.MatchModeAny,
		ResponseCode:  &customStatus,
		CustomMessage: &customMessage,
	}}}, nil)
	for _, tc := range []struct {
		failure qwenOpsHTTPFailure
		code    string
	}{
		{qwenOpsHTTPFailure{http.StatusBadRequest, qwenOpsPolicyBody}, "DataInspectionFailed"},
		{qwenOpsHTTPFailure{http.StatusUnauthorized, qwenOpsAuthBody}, "InvalidApiKey"},
	} {
		for _, path := range []string{qwenOpsRequestPath, qwenOpsResponses} {
			t.Run(fmt.Sprint(tc.failure.status)+path, func(t *testing.T) {
				client, entry, _ := replayQwenOpsHTTPFailures(t, path, service.PlatformQwen, false, passthrough, tc.failure)
				require.Equal(t, customStatus, client.status)
				require.JSONEq(t, `{"error":{"type":"upstream_error","message":"Operator-defined response"}}`, client.body)
				require.NotNil(t, entry.UpstreamErrorDetail)
				require.Equal(t, tc.code, gjson.Get(*entry.UpstreamErrorDetail, "error.code").String())
			})
		}
	}
}

func requireQwenOpsCodeOnly(t *testing.T, entry *service.OpsInsertErrorLogInput, event *service.OpsUpstreamErrorEvent, code string) {
	t.Helper()
	detail := fmt.Sprintf(`{"error":{"code":%q}}`, code)
	require.Equal(t, detail, event.Detail)
	require.NotNil(t, entry.UpstreamErrorDetail)
	require.Equal(t, detail, *entry.UpstreamErrorDetail)
	require.Equal(t, code, gjson.Get(entry.ErrorBody, "error.code").String())
	require.Empty(t, event.UpstreamResponseBody)
	require.NotContains(t, entry.ErrorBody, "upstream-only-fixture")
	require.NotContains(t, *entry.UpstreamErrorsJSON, "upstream-only-fixture")
}

type qwenOpsLoopbackUpstream struct{ server *httptest.Server }

func (u qwenOpsLoopbackUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	if req.URL.Scheme != "http" || req.URL.Host != u.server.Listener.Addr().String() {
		return nil, fmt.Errorf("unexpected upstream URL: %s", req.URL)
	}
	return u.server.Client().Transport.RoundTrip(req)
}

func (u qwenOpsLoopbackUpstream) DoWithTLS(req *http.Request, proxy string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxy, accountID, concurrency)
}

type qwenOpsHTTPFailure struct {
	status int
	body   string
}

type qwenOpsHTTPResponse struct {
	status int
	header http.Header
	body   string
}

func forwardQwenOpsHTTPError(t *testing.T, path, platform string, status int, upstreamBody string, logBody bool) (qwenOpsHTTPResponse, *service.OpsInsertErrorLogInput, *service.OpsUpstreamErrorEvent) {
	t.Helper()
	client, entry, events := replayQwenOpsHTTPFailures(t, path, platform, logBody, nil, qwenOpsHTTPFailure{status, upstreamBody})
	require.Len(t, events, 1)
	return client, entry, events[0]
}

// Capture the final insert input after the real handler, Ops middleware and
// queue flush. Both the client and upstream connect over loopback HTTP.
func replayQwenOpsHTTPFailures(t *testing.T, path, platform string, logBody bool, passthrough *service.ErrorPassthroughService, failures ...qwenOpsHTTPFailure) (qwenOpsHTTPResponse, *service.OpsInsertErrorLogInput, []*service.OpsUpstreamErrorEvent) {
	t.Helper()
	require.NotEmpty(t, failures)
	gin.SetMode(gin.TestMode)
	setupOpsErrorLogTestQueue(t, 2)
	t.Cleanup(func() { resetOpsErrorLoggerStateForTest(t) })

	model := qwenOpsModel
	if platform == service.PlatformOpenAI {
		model = "gpt-5.1"
	}
	upstreamID := func(i int) string {
		if i == 0 {
			return qwenOpsUpstreamID
		}
		return fmt.Sprintf("%s-%d", qwenOpsUpstreamID, i)
	}
	fixtureKey := func(i int) string { return fmt.Sprintf("fixture-key-%d", i) }
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(hits.Add(1)) - 1
		if !assert.Less(t, i, len(failures), "unexpected upstream attempt") {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		failure := failures[i]
		assert.Equal(t, http.MethodPost, r.Method)
		if path == "/v1/messages" {
			assert.Equal(t, "/apps/anthropic/v1/messages", r.URL.Path)
			assert.Equal(t, fixtureKey(i), r.Header.Get("X-Api-Key"))
		} else {
			assert.Equal(t, "/compatible-mode/v1/chat/completions", r.URL.Path)
			assert.Equal(t, "Bearer "+fixtureKey(i), r.Header.Get("Authorization"))
		}
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.Equal(t, model, gjson.GetBytes(body, "model").String())
		assert.Equal(t, "ping", gjson.GetBytes(body, "messages.0.content").String())
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-Id", upstreamID(i))
		if failure.status == http.StatusTooManyRequests || failure.status == 529 {
			w.Header().Set("Retry-After", "7")
		}
		w.WriteHeader(failure.status)
		_, _ = io.WriteString(w, failure.body)
	}))
	t.Cleanup(upstream.Close)

	accounts := make([]service.Account, 0, len(failures))
	for i := range failures {
		account := service.Account{
			ID: int64(701 + i), Name: "ops-fixture", Platform: platform, Type: service.AccountTypeAPIKey,
			Status: service.StatusActive, Schedulable: true, Concurrency: 1, Priority: i + 1,
			Credentials: map[string]any{
				"api_key":      fixtureKey(i),
				"api_protocol": service.APIProtocolAdaptive,
				"account_mode": "payg_cn",
				"api_base_urls": map[string]any{
					service.APIProtocolChatCompletions: upstream.URL + "/compatible-mode/v1",
					service.APIProtocolAnthropic:       upstream.URL + "/apps/anthropic",
				},
			},
		}
		if platform == service.PlatformOpenAI {
			account.Credentials["base_url"] = upstream.URL + "/compatible-mode/v1"
			account.Extra = map[string]any{openai_compat.ExtraKeyResponsesSupported: false}
		}
		accounts = append(accounts, account)
	}
	cfg := &config.Config{RunMode: config.RunModeSimple}
	cfg.Security.URLAllowlist.AllowInsecureHTTP = true
	cfg.Gateway.LogUpstreamErrorBody = logBody
	cfg.Gateway.MaxAccountSwitches = 1
	accountsRepo := openAIImagesFailoverAccountRepo{accounts: accounts}
	gateway := service.NewOpenAIGatewayService(accountsRepo, nil, nil, nil, nil, nil, nil, cfg, nil, nil, nil, nil, nil, qwenOpsLoopbackUpstream{upstream}, nil, nil, nil, nil, nil, nil, nil, nil)
	billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	repo := &ingressRejectOpsRepo{}
	ops := service.NewOpsService(repo, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	h := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(nil), billing, service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, passthrough, nil, ops, cfg)

	router := gin.New()
	router.Use(OpsErrorLoggerMiddleware(ops))
	router.Use(func(c *gin.Context) {
		group := &service.Group{ID: 11, Platform: platform}
		c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{ID: 17, GroupID: &group.ID, Group: group, User: &service.User{ID: 23}})
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 23})
	})
	router.POST("/v1/messages", h.Messages)
	router.POST(qwenOpsRequestPath, h.ChatCompletions)
	router.POST(qwenOpsResponses, h.Responses)
	gatewayHTTP := httptest.NewServer(router)
	t.Cleanup(gatewayHTTP.Close)

	request := `{"model":"` + model + `","stream":false,"messages":[{"role":"user","content":"ping"}]}`
	if path == "/v1/messages" {
		request = `{"model":"` + model + `","max_tokens":32,"messages":[{"role":"user","content":"ping"}]}`
	} else if path == qwenOpsResponses {
		request = `{"model":"` + model + `","stream":false,"input":"ping"}`
	}
	httpClient := gatewayHTTP.Client()
	httpClient.Timeout = 5 * time.Second
	resp, err := httpClient.Post(gatewayHTTP.URL+path, "application/json", strings.NewReader(request))
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	client := qwenOpsHTTPResponse{status: resp.StatusCode, header: resp.Header, body: string(body)}
	require.Contains(t, client.header.Get("Content-Type"), "application/json")
	require.NotContains(t, client.body, "upstream-only-fixture")
	gatewayHTTP.Close() // Wait for the Ops middleware before inspecting the queue.
	require.Equal(t, len(failures), int(hits.Load()), "client response: %d %s", client.status, client.body)
	require.Equal(t, int64(1), OpsErrorLogQueueLength())
	job := <-opsErrorLogQueue
	opsErrorLogQueueLen.Add(-1)
	opsErrorLogQueueBytes.Add(-job.queuedBytes)
	flushOpsErrorLogBatch([]opsErrorLogJob{job})
	require.Len(t, repo.entries, 1)
	entry := repo.entries[0]
	require.Equal(t, client.status, entry.StatusCode)
	require.Equal(t, path, entry.RequestPath)
	require.NotNil(t, entry.AccountID)
	require.Equal(t, accounts[len(accounts)-1].ID, *entry.AccountID)
	require.NotNil(t, entry.UpstreamStatusCode)
	require.Equal(t, failures[len(failures)-1].status, *entry.UpstreamStatusCode)
	var events []*service.OpsUpstreamErrorEvent
	if entry.UpstreamErrorsJSON != nil {
		events, err = service.ParseOpsUpstreamErrors(*entry.UpstreamErrorsJSON)
		require.NoError(t, err)
		require.Len(t, events, len(failures))
		for i, event := range events {
			require.Equal(t, upstreamID(i), event.UpstreamRequestID)
			require.Equal(t, accounts[i].ID, event.AccountID)
			require.Equal(t, failures[i].status, event.UpstreamStatusCode)
			require.Equal(t, platform, event.Platform)
		}
	}
	return client, entry, events
}
