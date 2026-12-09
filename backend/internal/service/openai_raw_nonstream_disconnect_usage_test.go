//go:build unit

package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 本轮（第二轮返工）的核心契约：客户端无论在第几阶段断开，该请求都必须留在
// usage_logs 里，且绝不能靠估算/伪造 token 凑数。
//
// 生产依据（2026-12-08 grok-4.6 / account 554 / api_key 1001338 / upstream id
// 23272223）：一条非流式请求在上游跑满 2,845,030ms（47.4 分钟）、计费
// in=266 / out=498451 / cache_read=1280，而站内 usage_logs 一条行都没有 ——
// 同分钟另外 160 行正常记录，说明不是整分钟丢库，是这一条被单独丢了。
// 站内非流式 duration_ms 的上限恰好钉在 1,355,412ms、跨 9 天 127,119 行无一例外，
// 而同一批上游请求跑 2,345~6,475s：差出来的正是「客户端离开后 180s 排空窗口」。

// --- 三种断开时机 ---

type disconnectStage int

const (
	// 0ms：上游响应头已到、响应体一个字节都还没读，客户端就断开。
	disconnectBeforeFirstByte disconnectStage = iota
	// 中途：上游已吐了一部分字节，客户端断开，整块 JSON 仍未读完。
	disconnectMidBody
	// 尾部：上游几乎读完，客户端在收尾阶段断开。
	disconnectTail
)

// failingReadCloser 复现「客户端断开后排空窗口到期、上游读取被 cancel」的读端：
// 前 lead 字节正常返回，之后持续报错（与 io.ReadAll 在 cancel 后拿到的错误同形）。
type failingReadCloser struct {
	lead []byte
	err  error
	done bool
}

func (f *failingReadCloser) Read(p []byte) (int, error) {
	if len(f.lead) > 0 {
		n := copy(p, f.lead)
		f.lead = f.lead[n:]
		return n, nil
	}
	f.done = true
	return 0, f.err
}

func (f *failingReadCloser) Close() error { return nil }

func rawChatIncompleteTestService(t *testing.T, body io.ReadCloser) (*OpenAIGatewayService, *httptest.ResponseRecorder, *gin.Context, *Account, []byte) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	reqBody := []byte(`{"model":"grok-4.6","messages":[{"role":"user","content":"hello"}],"stream":false}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(reqBody))
	c.Request.Header.Set("Content-Type", "application/json")

	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type": []string{"application/json"},
			"X-Request-Id": []string{"req_xai_incomplete_554"},
		},
		Body: body,
	}}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
	account := rawChatCompletionsTestAccount()
	account.ID = 554
	account.Platform = PlatformGrok
	account.Credentials["base_url"] = "https://cli-DeepSeek-V4.1-Flashxy.grok.com/v1"
	return svc, rec, c, account, reqBody
}

// wantIncompleteRecord 是所有断开时机共同的验收：拿到非 nil result（否则 handler
// 无可提交、整条请求从 usage_logs 消失），token 全为 0（不伪造），Ops 侧有
// usage_incomplete 事件可对账。
func wantIncompleteRecord(t *testing.T, c *gin.Context, result *OpenAIForwardResult) {
	t.Helper()
	require.NotNil(t, result, "a disconnect must still yield a result so usage_logs gets a row")
	var nilResult *OpenAIForwardResult
	require.NotEqual(t, nilResult, result)
	require.Equal(t, 0, result.Usage.InputTokens)
	require.Equal(t, 0, result.Usage.OutputTokens)
	require.True(t, usageIncompleteWithoutAnyUsage(result, false, nil),
		"an all-zero disconnect must be classified usage_incomplete")

	raw, ok := c.Get(OpsUpstreamErrorsKey)
	require.True(t, ok, "disconnect must leave an ops event for reconciliation")
	events, ok := raw.([]*OpsUpstreamErrorEvent)
	require.True(t, ok)
	require.Len(t, events, 1)
	require.Equal(t, "usage_incomplete", events[0].Kind)
	require.Equal(t, "req_xai_incomplete_554", events[0].UpstreamRequestID)
	require.Equal(t, int64(554), events[0].AccountID)
}

func TestForwardAsRawChatCompletions_NonStreamDisconnectBeforeFirstByteStillRecordsRow(t *testing.T) {
	svc, _, c, account, reqBody := rawChatIncompleteTestService(t, &failingReadCloser{
		err: context.Canceled,
	})
	result, err := svc.forwardAsRawChatCompletions(context.Background(), c, account, reqBody, "")
	require.NoError(t, err, "a disconnect is not a forwarding failure once the row is guaranteed")
	wantIncompleteRecord(t, c, result)
}

func TestForwardAsRawChatCompletions_NonStreamDisconnectMidBodyStillRecordsRow(t *testing.T) {
	svc, _, c, account, reqBody := rawChatIncompleteTestService(t, &failingReadCloser{
		lead: []byte(`{"id":"chatcmpl_mid","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"partial"),`),
		err:  context.Canceled,
	})
	result, err := svc.forwardAsRawChatCompletions(context.Background(), c, account, reqBody, "")
	require.NoError(t, err)
	wantIncompleteRecord(t, c, result)
}

func TestForwardAsRawChatCompletions_NonStreamDisconnectAtTailStillRecordsRow(t *testing.T) {
	svc, _, c, account, reqBody := rawChatIncompleteTestService(t, &failingReadCloser{
		lead: []byte(`{"id":"chatcmpl_tail","object":"chat.completion","model":"grok-4.6","choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]`),
		err:  context.Canceled,
	})
	result, err := svc.forwardAsRawChatCompletions(context.Background(), c, account, reqBody, "")
	require.NoError(t, err)
	wantIncompleteRecord(t, c, result)
}

// 反面：非流式响应体完整读到且带 usage 时，绝不能被标成 incomplete —— 那会把
// 正常计费请求误判成待回填行，破坏对账基线。
func TestForwardAsRawChatCompletions_NonStreamCompleteUsageIsNotIncomplete(t *testing.T) {
	svc, _, c, account, reqBody := rawChatIncompleteTestService(t, io.NopCloser(strings.NewReader(
		`{"id":"chatcmpl_ok","object":"chat.completion","model":"grok-4.6","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":266,"completion_tokens":498451,"total_tokens":498717,"prompt_tokens_details":{"cached_tokens":1280}}}`,
	)))
	result, err := svc.forwardAsRawChatCompletions(context.Background(), c, account, reqBody, "")
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 498451, result.Usage.OutputTokens)
	require.False(t, usageIncompleteWithoutAnyUsage(result, false, nil),
		"a fully measured response must not be flagged usage_incomplete")
}

// 上游响应体超限是另一类错误（有明确 client 错误信封、且不计费），不得被本轮的
// 「一律落行」改写吞掉。
func TestForwardAsRawChatCompletions_NonStreamTooLargeStillFails(t *testing.T) {
	svc, _, c, account, reqBody := rawChatIncompleteTestService(t, &failingReadCloser{
		lead: bytes.Repeat([]byte("x"), 64),
		err:  errors.New("boom"),
	})
	svc.cfg.Gateway.UpstreamResponseReadMaxBytes = 8
	result, err := svc.forwardAsRawChatCompletions(context.Background(), c, account, reqBody, "")
	require.Error(t, err)
	require.Nil(t, result)
}