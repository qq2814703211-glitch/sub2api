//go:build unit

package handler

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// miniMaxAlignUpstream 记录每次上游请求体并返回一段最小的 Responses SSE 成功流。
type miniMaxAlignUpstream struct {
	service.HTTPUpstream
	mu     sync.Mutex
	bodies [][]byte
}

func (u *miniMaxAlignUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	var body []byte
	if req != nil && req.Body != nil {
		body, _ = io.ReadAll(req.Body)
		_ = req.Body.Close()
	}
	u.mu.Lock()
	u.bodies = append(u.bodies, append([]byte(nil), body...))
	u.mu.Unlock()
	payload := "event: response.completed\n" +
		`data: {"type":"response.completed","response":{"id":"resp_mm_ok","status":"completed","model":"MiniMax-M4","output":[],"usage":{"input_tokens":11,"output_tokens":7}}}` + "\n\n"
	return &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type": []string{"text/event-stream"},
			"X-Request-Id": []string{"upstream-req-1"},
		},
		Body: io.NopCloser(bytes.NewBufferString(payload)),
	}, nil
}

func (u *miniMaxAlignUpstream) snapshot() [][]byte {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([][]byte(nil), u.bodies...)
}

func newMiniMaxAlignHandlerTest(t *testing.T, platform string) (*OpenAIGatewayHandler, *miniMaxAlignUpstream, int64) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	groupID := int64(7001)
	accounts := []service.Account{{
		ID:          7001,
		Name:        "minimax-align-" + platform,
		Platform:    platform,
		Type:        service.AccountTypeAPIKey,
		Status:      service.StatusActive,
		Schedulable: true,
		Concurrency: 0,
		Priority:    0,
		Credentials: map[string]any{
			"api_key":      "test-key",
			"base_url":     "https://minimax.example/v1",
			"api_protocol": service.APIProtocolResponses,
		},
	}}
	accountRepo := openAIImagesFailoverAccountRepo{accounts: accounts}
	upstream := &miniMaxAlignUpstream{}
	cfg := &config.Config{RunMode: config.RunModeSimple}
	gatewayService := service.NewOpenAIGatewayService(
		accountRepo, nil, nil, nil, nil, nil, nil, cfg,
		nil, nil, nil, nil, nil, upstream, nil, nil, nil, nil, nil, nil, nil, nil,
	)
	billingService := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billingService.Stop)
	h := NewOpenAIGatewayHandler(
		gatewayService,
		service.NewConcurrencyService(nil),
		billingService,
		service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg),
		nil, nil, nil, nil, cfg,
	)
	h.maxAccountSwitches = 3
	return h, upstream, groupID
}

func runMiniMaxAlignRequest(t *testing.T, platform, path, body string, dispatch func(h *OpenAIGatewayHandler, c *gin.Context)) (*httptest.ResponseRecorder, *miniMaxAlignUpstream) {
	t.Helper()
	h, upstream, groupID := newMiniMaxAlignHandlerTest(t, platform)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = req
	c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{
		ID:      7002,
		GroupID: &groupID,
		Group:   &service.Group{ID: groupID, Platform: platform, Status: service.StatusActive, RateMultiplier: 1},
		User:    &service.User{ID: 7003, Status: service.StatusActive, Balance: 100},
	})
	c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 7003, Concurrency: 0})
	dispatch(h, c)
	return rec, upstream
}

func runMiniMaxAlignResponses(t *testing.T, platform, previousResponseID string) (*httptest.ResponseRecorder, *miniMaxAlignUpstream) {
	t.Helper()
	body := `{"model":"MiniMax-M4","stream":true,"input":"hello","previous_response_id":"` + previousResponseID + `"}`
	return runMiniMaxAlignRequest(t, platform, "/openai/v1/responses", body, func(h *OpenAIGatewayHandler, c *gin.Context) { h.Responses(c) })
}

// 需求 3：MiniMax 分组携带不存在或 msg_ 形式的 previous_response_id 都不再 400，
// 且出站 body 被显式删除该字段（上游请求体里没有 previous_response_id）。
func TestOpenAIResponsesMiniMaxGroupSkipsPreviousResponseIDValidation(t *testing.T) {
	for _, previousResponseID := range []string{"resp_doesnotexist123", "msg_123456"} {
		rec, upstream := runMiniMaxAlignResponses(t, service.PlatformMiniMax, previousResponseID)
		require.Equal(t, http.StatusOK, rec.Code,
			"previous_response_id=%s 应正常转发 200，body=%s", previousResponseID, rec.Body.String())
		require.NotContains(t, rec.Body.String(), "previous_response_id is not available for this user")
		require.NotContains(t, rec.Body.String(), "previous_response_id must be a response.id")
		bodies := upstream.snapshot()
		require.Len(t, bodies, 1, "previous_response_id=%s 应正常转发一次", previousResponseID)
		require.False(t, gjson.GetBytes(bodies[0], "previous_response_id").Exists(),
			"MiniMax 出站 body 必须删除 previous_response_id，body=%s", string(bodies[0]))
	}
}

// 需求 3 回归：OpenAI 分组的未授权 previous_response_id 仍在出网前 400。
func TestOpenAIResponsesOpenAIGroupStillRejectsUnownedPreviousResponseID(t *testing.T) {
	rec, upstream := runMiniMaxAlignResponses(t, service.PlatformOpenAI, "resp_unknown")
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "previous_response_id is not available for this user")
	require.Empty(t, upstream.snapshot(), "OpenAI 未授权 previous_response_id 不得触达上游")
}

// 需求 4B：/v1/responses 非法数值参数在出网前 400，结构带 param 与 invalid_type。
func TestOpenAIResponsesRejectsInvalidIntegerFields(t *testing.T) {
	rec, upstream := runMiniMaxAlignRequest(t, service.PlatformMiniMax, "/openai/v1/responses",
		`{"model":"MiniMax-M4","stream":true,"input":"hello","max_output_tokens":"abc"}`,
		func(h *OpenAIGatewayHandler, c *gin.Context) { h.Responses(c) })
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Equal(t, "invalid_request_error", gjson.GetBytes(rec.Body.Bytes(), "error.type").String())
	require.Equal(t, "max_output_tokens", gjson.GetBytes(rec.Body.Bytes(), "error.param").String())
	require.Equal(t, "invalid_type", gjson.GetBytes(rec.Body.Bytes(), "error.code").String())
	require.Contains(t, rec.Body.String(), "max_output_tokens")
	require.Empty(t, upstream.snapshot(), "非法数值参数不得出网")

	for _, body := range []string{
		`{"model":"MiniMax-M4","stream":true,"input":"hello","max_tokens":true}`,
		`{"model":"MiniMax-M4","stream":true,"input":"hello","max_completion_tokens":{"a":1}}`,
		`{"model":"MiniMax-M4","stream":true,"input":"hello","max_output_tokens":-1}`,
		`{"model":"MiniMax-M4","stream":true,"input":"hello","max_output_tokens":1.5}`,
	} {
		rec, upstream := runMiniMaxAlignRequest(t, service.PlatformMiniMax, "/openai/v1/responses", body,
			func(h *OpenAIGatewayHandler, c *gin.Context) { h.Responses(c) })
		require.Equal(t, http.StatusBadRequest, rec.Code, "body=%s resp=%s", body, rec.Body.String())
		require.Equal(t, "invalid_request_error", gjson.GetBytes(rec.Body.Bytes(), "error.type").String(), "body=%s", body)
		require.Empty(t, upstream.snapshot(), "body=%s 不得出网", body)
	}
}

// 需求 4B：/v1/responses 混合正控：一个字段整数、一个 null、一个缺省 → 上游 count=1。
func TestOpenAIResponsesAcceptsValidIntegerFields(t *testing.T) {
	for _, body := range []string{
		`{"model":"MiniMax-M4","stream":true,"input":"hello"}`,
		`{"model":"MiniMax-M4","stream":true,"input":"hello","max_output_tokens":null}`,
		`{"model":"MiniMax-M4","stream":true,"input":"hello","max_output_tokens":64,"max_tokens":null,"max_completion_tokens":31}`,
	} {
		rec, upstream := runMiniMaxAlignRequest(t, service.PlatformMiniMax, "/openai/v1/responses", body,
			func(h *OpenAIGatewayHandler, c *gin.Context) { h.Responses(c) })
		require.NotEqual(t, http.StatusBadRequest, rec.Code, "body=%s resp=%s", body, rec.Body.String())
		require.Len(t, upstream.snapshot(), 1, "body=%s 应转发一次", body)
	}
}

// 需求 4B：/v1/chat/completions 非法 max_tokens 在出网前 400（param/code 结构）。
func TestOpenAIChatCompletionsRejectsInvalidIntegerFields(t *testing.T) {
	cases := []struct {
		body  string
		param string
		code  string
	}{
		{`{"model":"MiniMax-M4","stream":true,"messages":[{"role":"user","content":"hi"}],"max_tokens":"abc"}`, "max_tokens", "invalid_type"},
		{`{"model":"MiniMax-M4","stream":true,"messages":[{"role":"user","content":"hi"}],"max_completion_tokens":true}`, "max_completion_tokens", "invalid_type"},
		{`{"model":"MiniMax-M4","stream":true,"messages":[{"role":"user","content":"hi"}],"max_output_tokens":1.5}`, "max_output_tokens", "invalid_value"},
	}
	for _, tc := range cases {
		rec, upstream := runMiniMaxAlignRequest(t, service.PlatformMiniMax, "/openai/v1/chat/completions", tc.body,
			func(h *OpenAIGatewayHandler, c *gin.Context) { h.ChatCompletions(c) })
		require.Equal(t, http.StatusBadRequest, rec.Code, "body=%s resp=%s", tc.body, rec.Body.String())
		require.Equal(t, "invalid_request_error", gjson.GetBytes(rec.Body.Bytes(), "error.type").String(), "body=%s", tc.body)
		require.Equal(t, tc.param, gjson.GetBytes(rec.Body.Bytes(), "error.param").String(), "body=%s", tc.body)
		require.Equal(t, tc.code, gjson.GetBytes(rec.Body.Bytes(), "error.code").String(), "body=%s", tc.body)
		require.Empty(t, upstream.snapshot(), "body=%s 非法数值参数不得出网", tc.body)
	}
}

// 需求 4B：/v1/chat/completions 混合正控：整数 + null + 缺省 → 上游 count=1。
func TestOpenAIChatCompletionsAcceptsValidIntegerFields(t *testing.T) {
	for _, body := range []string{
		`{"model":"MiniMax-M4","stream":true,"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"MiniMax-M4","stream":true,"messages":[{"role":"user","content":"hi"}],"max_tokens":null}`,
		`{"model":"MiniMax-M4","stream":true,"messages":[{"role":"user","content":"hi"}],"max_tokens":64,"max_completion_tokens":null,"max_output_tokens":32}`,
	} {
		rec, upstream := runMiniMaxAlignRequest(t, service.PlatformMiniMax, "/openai/v1/chat/completions", body,
			func(h *OpenAIGatewayHandler, c *gin.Context) { h.ChatCompletions(c) })
		require.NotEqual(t, http.StatusBadRequest, rec.Code, "body=%s resp=%s", body, rec.Body.String())
		require.Len(t, upstream.snapshot(), 1, "body=%s 应转发一次", body)
	}
}

// 需求 4B：/v1/messages 非法 max_tokens 走 Anthropic 错误格式 400，不出网。
func TestOpenAIMessagesRejectsInvalidIntegerFields(t *testing.T) {
	for _, body := range []string{
		`{"model":"MiniMax-M4","stream":true,"max_tokens":"abc","messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"MiniMax-M4","stream":true,"max_tokens":false,"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"MiniMax-M4","stream":true,"max_tokens":-1,"messages":[{"role":"user","content":"hi"}]}`,
	} {
		rec, upstream := runMiniMaxAlignRequest(t, service.PlatformMiniMax, "/openai/v1/messages", body,
			func(h *OpenAIGatewayHandler, c *gin.Context) { h.Messages(c) })
		require.Equal(t, http.StatusBadRequest, rec.Code, "body=%s resp=%s", body, rec.Body.String())
		require.Equal(t, "error", gjson.GetBytes(rec.Body.Bytes(), "type").String(), "body=%s", body)
		require.Equal(t, "invalid_request_error", gjson.GetBytes(rec.Body.Bytes(), "error.type").String(), "body=%s", body)
		require.Contains(t, gjson.GetBytes(rec.Body.Bytes(), "error.message").String(), "max_tokens", "body=%s", body)
		require.Empty(t, upstream.snapshot(), "body=%s 非法数值参数不得出网", body)
	}
}

// 需求 4B：/v1/messages 正控：整数 / null / 缺省 各自放行 → 上游 count=1。
func TestOpenAIMessagesAcceptsValidIntegerFields(t *testing.T) {
	for _, body := range []string{
		`{"model":"MiniMax-M4","stream":true,"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"MiniMax-M4","stream":true,"messages":[{"role":"user","content":"hi"}],"max_tokens":null}`,
		`{"model":"MiniMax-M4","stream":true,"messages":[{"role":"user","content":"hi"}],"max_tokens":64}`,
	} {
		rec, upstream := runMiniMaxAlignRequest(t, service.PlatformMiniMax, "/openai/v1/messages", body,
			func(h *OpenAIGatewayHandler, c *gin.Context) { h.Messages(c) })
		require.NotEqual(t, http.StatusBadRequest, rec.Code, "body=%s resp=%s", body, rec.Body.String())
		require.Len(t, upstream.snapshot(), 1, "body=%s 应转发一次", body)
	}
}
