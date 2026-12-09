//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 本文件用真实 httptest 服务器复现现网 mdkj 那类 shim 的行为：
//   - 收到 stream=false 的 /v1/responses → 400 invalid_request_error（泛化错误）
//   - 收到 stream=true 的 /v1/responses  → 200 + Responses SSE
//
// 这与 responses_force_stream_test.go 里的静态 stub 不同：那里的响应是常量，
// 这里的响应是上游对**请求形态**的判定，因此能证明「开关关闭必然复现 400、
// 开关打开必然拿到完整 JSON」这条因果链，而不只是断言我们发了什么。

// mdkjShimUpstream 真实转发到 httptest 服务器，并按上游回包原样构造响应。
// 不能直接复用 httpUpstreamRecorder（它返回固定 resp），因为这里要的是
// 「上游根据请求内容决定回什么」。
type mdkjShimUpstream struct {
	server  *httptest.Server
	reqs    []*http.Request
	bodies  [][]byte
	lastReq *http.Request
}

func (u *mdkjShimUpstream) Do(req *http.Request, proxyURL string, accountID int64, accountConcurrency int) (*http.Response, error) {
	u.lastReq = req
	if req != nil && req.Body != nil {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		u.bodies = append(u.bodies, body)
		req.Body = io.NopCloser(strings.NewReader(string(body)))
	}
	u.reqs = append(u.reqs, req)
	return http.DefaultClient.Do(req)
}

// HTTPUpstream 接口要求 DoWithTLS；本测试不涉及 TLS 指纹，转发到同一个服务器。
func (u *mdkjShimUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, accountConcurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, accountConcurrency)
}

// newMDKJShimServer 起一个「只接受流式」的上游。
// nonStreamCalls 记录被拒绝的非流式请求数，用于断言开关是否真的改写了出站形态。
func newMDKJShimServer(t *testing.T) (*httptest.Server, *int) {
	t.Helper()
	nonStreamCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if !gjson.GetBytes(body, "stream").Bool() {
			nonStreamCalls++
			// mdkj 的泛化 400：正是本卡要绕开的那个失败。
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","message":"Invalid request"}}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Request-Id", "rid_mdkj")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, responsesForceStreamSSE("", ""))
	}))
	t.Cleanup(server.Close)
	return server, &nonStreamCalls
}

// mdkjShimService 把 service 的上游调用指向真实 httptest 服务器。
func mdkjShimService(upstream *mdkjShimUpstream) *OpenAIGatewayService {
	svc := responsesForceStreamService(&httpUpstreamRecorder{})
	svc.httpUpstream = upstream
	return svc
}

// mdkjShimAccount 指向 httptest 服务器，Extra 由调用方决定。
func mdkjShimAccount(baseURL string, extra map[string]any) *Account {
	account := responsesForceStreamAccount(extra)
	account.Credentials = map[string]any{
		"api_key":  "sk-mdkj",
		"base_url": baseURL,
	}
	return account
}

// 开关打开：同一个「只接受流式」的上游，客户端 stream=false 也拿到完整 JSON。
// 这是本卡要证明的端到端行为，也是现网 400 的兜底路径。
func TestResponsesForceStreamEndToEndShimAcceptsStreamingOnly(t *testing.T) {
	gin.SetMode(gin.TestMode)
	server, nonStreamCalls := newMDKJShimServer(t)
	upstream := &mdkjShimUpstream{}
	svc := mdkjShimService(upstream)

	body := []byte(`{"model":"gpt-6.1-sol","stream":false,"input":[{"type":"message","role":"user","content":"hi"}]}`)
	account := mdkjShimAccount(server.URL, map[string]any{openai_compat.ExtraKeyResponsesForceStream: true})
	c, rec := responsesForceStreamContext(body, "")

	result, err := svc.Forward(context.Background(), c, account, body)
	require.NoError(t, err, "flag on: the streaming-only shim must not reject the request")
	require.NotNil(t, result)

	// 上游确实只收到流式请求，非流式一次都没发出去。
	require.Zero(t, *nonStreamCalls, "upstream must never see a non-streaming request when the flag is on")
	require.Len(t, upstream.bodies, 1)
	require.True(t, gjson.GetBytes(upstream.bodies[0], "stream").Bool(), "outbound body must carry stream=true")

	// 客户端拿到的是非流式 JSON，内容与 terminal response 一致。
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Header().Get("Content-Type"), "application/json; charset=utf-8")
	require.NotContains(t, rec.Header().Get("Content-Type"), "event-stream")
	require.False(t, strings.HasPrefix(rec.Body.String(), "event:"), "raw SSE must not leak to the client")
	require.Equal(t, "completed", gjson.GetBytes(rec.Body.Bytes(), "status").String())
	require.Equal(t, responsesForceStreamText, gjson.GetBytes(rec.Body.Bytes(), "output.0.content.0.text").String())
	require.Equal(t, "resp_fs_1", gjson.GetBytes(rec.Body.Bytes(), "id").String())
	require.False(t, result.Stream)
	require.Equal(t, 11, result.Usage.InputTokens)
	require.Equal(t, 22, result.Usage.OutputTokens)
}

// 开关关闭：同一个上游照样 400 —— 证明 400 确实来自请求形态，
// 而不是测试环境造的假象；同时证明开关关闭时行为零变化。
func TestResponsesForceStreamEndToEndShimRejectsNonStreamingWithoutFlag(t *testing.T) {
	gin.SetMode(gin.TestMode)
	server, nonStreamCalls := newMDKJShimServer(t)
	upstream := &mdkjShimUpstream{}
	svc := mdkjShimService(upstream)

	body := []byte(`{"model":"gpt-6.1-sol","stream":false,"input":[{"type":"message","role":"user","content":"hi"}]}`)
	account := mdkjShimAccount(server.URL, nil)
	c, _ := responsesForceStreamContext(body, "")

	_, err := svc.Forward(context.Background(), c, account, body)
	require.Error(t, err, "flag off: the shim still rejects non-streaming requests")
	require.Equal(t, 1, *nonStreamCalls, "exactly one non-streaming request must reach the shim")
	require.False(t, gjson.GetBytes(upstream.bodies[0], "stream").Bool(), "outbound body must keep stream=false")
}

// 这一条是「新缓冲路径不可被删掉」的守卫：上游回了 SSE 但中途断流（无终止事件）。
// 如果 Forward 不走向 handleResponsesBufferedStreamingResponse 而落回
// handleNonStreamingResponse→handleSSEToJSON，那里在没有终态时会把上游的
// text/event-stream 原样透传给一个 stream=false 的客户端，并可挂到写超时；
// 新缓冲路径则确定性地给 502 JSON。断言两者可区分，等于断言新分支确实生效。
func TestResponsesForceStreamTruncatedSSENeverLeaksActiveStream(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upstream := &mdkjShimUpstream{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Request-Id", "rid_truncated")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, responsesForceStreamNoTerminalSSE())
	}))
	t.Cleanup(server.Close)
	svc := mdkjShimService(upstream)

	body := []byte(`{"model":"gpt-6.1-sol","stream":false,"input":[{"type":"message","role":"user","content":"hi"}]}`)
	account := mdkjShimAccount(server.URL, map[string]any{openai_compat.ExtraKeyResponsesForceStream: true})
	c, rec := responsesForceStreamContext(body, "")

	_, err := svc.Forward(context.Background(), c, account, body)
	require.Error(t, err, "a truncated SSE stream must fail, not hang")

	// 客户端必须拿到非流式错误 JSON，而不是一段没有终态的 SSE。
	require.Equal(t, http.StatusBadGateway, rec.Code)
	require.Contains(t, rec.Header().Get("Content-Type"), "application/json")
	require.NotContains(t, rec.Header().Get("Content-Type"), "event-stream")
	require.False(t, strings.HasPrefix(rec.Body.String(), "event:"), "an incomplete SSE stream must never be leaked to a stream=false client")
	require.Equal(t, "upstream_error", gjson.GetBytes(rec.Body.Bytes(), "error.type").String())
}
