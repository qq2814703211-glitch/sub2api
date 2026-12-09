//go:build unit

package service

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 生产形态复现（2026-12-08 grok-4.6 / account 554 / api_key 1001338）：
// 客户端在长生成中途断开，上游 SSE 只剩已发出的内容帧、尾部 usage 没拿到。
// 修复前该分支按「已收用量正常收尾」静默返回 200，usage_logs 落 0/0/0 而 Ops
// 完全无记录 —— 缺口无法对账。修复后必须在 ops 上下文留下 usage_missing 事件，
// 且 result.Usage 仍是 0（不发明 token）。
func TestForwardAsRawChatCompletions_ClientDisconnectWithoutUsageRecordsOpsGap(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body := []byte(`{"model":"grok-4.6","messages":[{"role":"user","content":"hello"}],"stream":true}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Writer = &openAIRawStreamDisconnectedWriter{ResponseWriter: c.Writer}
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	upstreamBody := strings.Join([]string{
		`data: {"id":"chatcmpl_gap","object":"chat.completion.chunk","model":"grok-4.6","choices":[{"index":0,"delta":{"content":"ok"}}]}`,
		"",
	}, "\n")
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "X-Request-Id": []string{"req_xai_gap_554"}},
		Body:       io.NopCloser(strings.NewReader(upstreamBody)),
	}}

	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
	account := rawChatCompletionsTestAccount()
	account.ID = 554
	account.Platform = PlatformGrok

	result, err := svc.forwardAsRawChatCompletions(context.Background(), c, account, body, "")
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 0, result.Usage.OutputTokens, "no token may be invented on the gap path")
	require.Equal(t, 0, result.Usage.InputTokens)

	raw, ok := c.Get(OpsUpstreamErrorsKey)
	require.True(t, ok, "usage gap must be recorded so the row can be reconciled against upstream usage")
	events := raw.([]*OpsUpstreamErrorEvent)
	require.Len(t, events, 1)
	require.Equal(t, "usage_missing", events[0].Kind)
	require.Equal(t, "req_xai_gap_554", events[0].UpstreamRequestID)
	require.Equal(t, int64(554), events[0].AccountID)
	require.Equal(t, http.StatusOK, events[0].UpstreamStatusCode)
}

// 反面：客户端断开但上游已吐出完整 usage（生产 1001409 的 out=496721 那批）时
// 不得记缺口事件——那会把正常计费请求误判成待回填行。
func TestForwardAsRawChatCompletions_ClientDisconnectWithUsageRecordsNoGap(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body := []byte(`{"model":"grok-4.6","messages":[{"role":"user","content":"hello"}],"stream":true}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Writer = &openAIRawStreamDisconnectedWriter{ResponseWriter: c.Writer}
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	upstreamBody := strings.Join([]string{
		`data: {"id":"chatcmpl_ok","object":"chat.completion.chunk","model":"grok-4.6","choices":[{"index":0,"delta":{"content":"ok"}}]}`,
		"",
		`data: {"id":"chatcmpl_ok","object":"chat.completion.chunk","model":"grok-4.6","choices":[],"usage":{"prompt_tokens":73,"completion_tokens":496721,"total_tokens":496794,"prompt_tokens_details":{"cached_tokens":3200}}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"req_xai_ok_554"}},
		Body:       io.NopCloser(strings.NewReader(upstreamBody)),
	}}

	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
	account := rawChatCompletionsTestAccount()
	account.ID = 554
	account.Platform = PlatformGrok

	result, err := svc.forwardAsRawChatCompletions(context.Background(), c, account, body, "")
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 496721, result.Usage.OutputTokens)
	require.Equal(t, 73, result.Usage.InputTokens)
	require.Equal(t, 3200, result.Usage.CacheReadInputTokens)

	_, recorded := c.Get(OpsUpstreamErrorsKey)
	require.False(t, recorded, "a fully billed long request must not be flagged as a usage gap")
}
