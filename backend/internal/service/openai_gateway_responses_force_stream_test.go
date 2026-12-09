//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// ── 上游 SSE 夹具 ────────────────────────────────────────────────────────────
//
// 每个夹具模拟 mdkj 那类「只接受流式」的上游：非流式直接 400，流式回一整条
// Responses SSE。句子内容固定，便于断言聚合结果与 terminal response 一致。

const responsesForceStreamText = "聚合后的正文"

func responsesForceStreamSSE(terminalOutputJSON string, usageJSON string) string {
	frames := []string{
		`event: response.created
data: {"type":"response.created","response":{"id":"resp_fs_1","object":"response","created_at":1700000000,"model":"gpt-6.1-sol","status":"in_progress","output":[]}}

`,
		`event: response.output_item.added
data: {"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg_fs_1","role":"assistant","status":"in_progress","content":[]}}

`,
		`event: response.content_part.added
data: {"type":"response.content_part.added","output_index":0,"content_index":0,"part":{"type":"output_text","text":""}}

`,
		`event: response.output_text.delta
data: {"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"` + responsesForceStreamText + `"}

`,
		`event: response.output_text.done
data: {"type":"response.output_text.done","output_index":0,"content_index":0,"text":"` + responsesForceStreamText + `"}

`,
	}
	if terminalOutputJSON == "" {
		terminalOutputJSON = `[{"type":"message","id":"msg_fs_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"` + responsesForceStreamText + `"}]}]`
	}
	if usageJSON == "" {
		usageJSON = `{"input_tokens":11,"output_tokens":22,"total_tokens":33,"input_tokens_details":{"cached_tokens":2},"output_tokens_details":{"reasoning_tokens":0}}`
	}
	frames = append(frames,
		`event: response.completed
data: {"type":"response.completed","response":{"id":"resp_fs_1","object":"response","created_at":1700000000,"model":"gpt-6.1-sol","status":"completed","output":`+terminalOutputJSON+`,"usage":`+usageJSON+`}}

`,
	)
	return strings.Join(frames, "")
}

func responsesForceStreamSSEWithOutputOnly(outputJSON string) string {
	frames := []string{
		`event: response.created
data: {"type":"response.created","response":{"id":"resp_fs_1","object":"response","created_at":1700000000,"model":"gpt-6.1-sol","status":"in_progress","output":[]}}

`,
	}
	outputs := gjson.Parse(outputJSON).Array()
	_ = outputs
	return strings.Join(frames, "") + `event: response.completed
data: {"type":"response.completed","response":{"id":"resp_fs_1","object":"response","created_at":1700000000,"model":"gpt-6.1-sol","status":"completed","output":` + outputJSON + `,"usage":{"input_tokens":11,"output_tokens":22,"total_tokens":33}}}

`
}

func responsesForceStreamFailedSSE(message string) string {
	return responsesForceStreamFailedSSEWithCode("server_error", message)
}

func responsesForceStreamFailedSSEWithCode(code, message string) string {
	return `event: response.created
data: {"type":"response.created","response":{"id":"resp_fs_fail","object":"response","created_at":1700000000,"model":"gpt-6.1-sol","status":"in_progress","output":[]}}

event: response.failed
data: {"type":"response.failed","response":{"id":"resp_fs_fail","object":"response","created_at":1700000000,"model":"gpt-6.1-sol","status":"failed","output":[],"error":{"code":"` + code + `","message":"` + message + `"}}}

`
}

func responsesForceStreamNoTerminalSSE() string {
	return `event: response.created
data: {"type":"response.created","response":{"id":"resp_fs_cut","object":"response","created_at":1700000000,"model":"gpt-6.1-sol","status":"in_progress","output":[]}}

event: response.output_text.delta
data: {"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"半句"}

`
}

// responsesForceStreamAccount 构造一个 OpenAI API Key 账号，Extra 由调用方决定。
func responsesForceStreamAccount(extra map[string]any) *Account {
	return &Account{
		ID:          921,
		Name:        "mdkj-apikey",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeAPIKey,
		Concurrency: 1,
		Status:      StatusActive,
		Schedulable: true,
		Credentials: map[string]any{
			"api_key":  "sk-mdkj",
			"base_url": "https://mdkj.example",
		},
		Extra: extra,
	}
}

func responsesForceStreamContext(body []byte, path string) (*gin.Context, *httptest.ResponseRecorder) {
	if path == "" {
		path = "/v1/responses"
	}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	return c, rec
}

func responsesForceStreamService(upstream *httpUpstreamRecorder) *OpenAIGatewayService {
	return &OpenAIGatewayService{
		cfg: &config.Config{
			Security: config.SecurityConfig{
				URLAllowlist: config.URLAllowlistConfig{
					Enabled:           false,
					AllowInsecureHTTP: true,
				},
			},
		},
		httpUpstream: upstream,
	}
}

// ── 出站形态：开关决定上游是否收到 stream=true ───────────────────────────────

func TestResponsesForceStreamFlagOnRewritesUpstreamStream(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body := []byte(`{"model":"gpt-6.1-sol","stream":false,"input":[{"type":"message","role":"user","content":"hi"}]}`)

	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_fs_on"}},
		Body:       io.NopCloser(strings.NewReader(responsesForceStreamSSE("", ""))),
	}}
	svc := responsesForceStreamService(upstream)
	account := responsesForceStreamAccount(map[string]any{openai_compat.ExtraKeyResponsesForceStream: true})
	c, rec := responsesForceStreamContext(body, "")

	result, err := svc.Forward(context.Background(), c, account, body)
	require.NoError(t, err)
	require.NotNil(t, result)

	// 上游拿到的是流式请求。
	require.NotNil(t, upstream.lastReq, "upstream must be called")
	require.True(t, gjson.GetBytes(upstream.lastBody, "stream").Bool(), "upstream body must carry stream=true")
	// API Key 账号不走 Codex 协议，accept 不强制；关键是不得声明 application/json。
	require.NotEqual(t, "application/json", upstream.lastReq.Header.Get("accept"))

	// 客户端拿到的是非流式 JSON。
	require.False(t, result.Stream, "client-visible semantics stay stream=false")
	require.Equal(t, responsesForceStreamText, gjson.GetBytes(rec.Body.Bytes(), "output.0.content.0.text").String())
	require.Equal(t, "completed", gjson.GetBytes(rec.Body.Bytes(), "status").String())
	require.Contains(t, rec.Header().Get("Content-Type"), "application/json")
	require.NotContains(t, rec.Header().Get("Content-Type"), "event-stream")
	require.False(t, strings.HasPrefix(rec.Body.String(), "event:"), "raw SSE must not leak to the client")

	// usage 与计费口径照常。
	require.Equal(t, 11, result.Usage.InputTokens)
	require.Equal(t, 22, result.Usage.OutputTokens)
	require.Equal(t, "resp_fs_1", result.ResponseID)
}

func TestResponsesForceStreamFlagOffKeepsNonStreamingUpstream(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body := []byte(`{"model":"gpt-6.1-sol","stream":false,"input":[{"type":"message","role":"user","content":"hi"}]}`)

	const plainJSONResponse = `{"id":"resp_off_1","object":"response","created_at":1700000000,"model":"gpt-6.1-sol","status":"completed","output":[{"type":"message","id":"msg_off_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"普通非流式"}]}],"usage":{"input_tokens":5,"output_tokens":6,"total_tokens":11}}`

	for _, extra := range []map[string]any{
		nil,
		{},
		{openai_compat.ExtraKeyResponsesForceStream: false},
		{openai_compat.ExtraKeyResponsesForceStream: "true"},
		{openai_compat.ExtraKeyResponsesForceStream: 1},
	} {
		// 每次迭代都要新建 response：body 只能被读一次。
		upstream := &httpUpstreamRecorder{resp: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}, "X-Request-Id": []string{"rid_fs_off"}},
			Body:       io.NopCloser(strings.NewReader(plainJSONResponse)),
		}}
		svc := responsesForceStreamService(upstream)
		account := responsesForceStreamAccount(extra)
		c, rec := responsesForceStreamContext(body, "")

		result, err := svc.Forward(context.Background(), c, account, body)
		require.NoError(t, err)
		require.NotNil(t, result)
		// 开关未开（或脏值）时，上游请求形态与改动前完全一致。
		require.False(t, gjson.GetBytes(upstream.lastBody, "stream").Bool(), "upstream must keep stream=false for extra=%v", extra)
		require.Equal(t, "普通非流式", gjson.GetBytes(rec.Body.Bytes(), "output.0.content.0.text").String())
		require.False(t, result.Stream)
	}
}

func TestResponsesForceStreamClientStreamTrueIsUnchanged(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body := []byte(`{"model":"gpt-6.1-sol","stream":true,"input":[{"type":"message","role":"user","content":"hi"}]}`)

	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_fs_stream"}},
		Body:       io.NopCloser(strings.NewReader(responsesForceStreamSSE("", ""))),
	}}
	svc := responsesForceStreamService(upstream)
	account := responsesForceStreamAccount(map[string]any{openai_compat.ExtraKeyResponsesForceStream: true})
	c, rec := responsesForceStreamContext(body, "")

	result, err := svc.Forward(context.Background(), c, account, body)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.True(t, result.Stream, "client asked for streaming; semantics unchanged")
	require.True(t, gjson.GetBytes(upstream.lastBody, "stream").Bool())
	// 流式路径仍把 SSE 原样透出。
	require.Contains(t, rec.Header().Get("Content-Type"), "text/event-stream")
	require.Contains(t, rec.Body.String(), "response.completed")
}

func TestResponsesForceStreamSkipsCompactAndInputTokens(t *testing.T) {
	gin.SetMode(gin.TestMode)
	account := responsesForceStreamAccount(map[string]any{openai_compat.ExtraKeyResponsesForceStream: true})
	body := []byte(`{"model":"gpt-6.1-sol","stream":false,"input":[{"type":"message","role":"user","content":"hi"}]}`)

	for _, path := range []string{"/v1/responses/compact", "/v1/responses/input_tokens"} {
		upstream := &httpUpstreamRecorder{resp: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"resp_x","object":"response","created_at":1700000000,"model":"gpt-6.1-sol","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}`)),
		}}
		svc := responsesForceStreamService(upstream)
		c, _ := responsesForceStreamContext(body, path)

		_, _ = svc.Forward(context.Background(), c, account, body)
		require.NotNil(t, upstream.lastReq)
		require.False(t, gjson.GetBytes(upstream.lastBody, "stream").Bool(),
			"%s must not be rewritten to a streaming request", path)
	}
}

// ── 聚合语义：非流式 Responses 的各类输出 ───────────────────────────────────

func TestResponsesBufferedAggregatesTextReasoningAndFunctionCall(t *testing.T) {
	gin.SetMode(gin.TestMode)
	terminalOutput := `[` +
		`{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"先想一下"}],"encrypted_content":"enc_1"},` +
		`{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"` + responsesForceStreamText + `"}]},` +
		`{"type":"function_call","id":"fc_1","call_id":"call_1","name":"get_weather","arguments":"{\"city\":\"上海\"}","status":"completed"}` +
		`]`
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_mixed"}},
		Body:       io.NopCloser(strings.NewReader(responsesForceStreamSSEWithOutputOnly(terminalOutput))),
	}
	c, rec := responsesForceStreamContext([]byte(`{}`), "")

	result, err := responsesForceStreamService(&httpUpstreamRecorder{}).handleResponsesBufferedStreamingResponse(
		resp, c, responsesForceStreamAccount(nil), "gpt-6.1-sol", "gpt-6.1-sol",
	)
	require.NoError(t, err)
	require.NotNil(t, result)

	body := rec.Body.Bytes()
	require.Equal(t, 3, len(gjson.GetBytes(body, "output").Array()))
	require.Equal(t, "reasoning", gjson.GetBytes(body, "output.0.type").String())
	require.Equal(t, "先想一下", gjson.GetBytes(body, "output.0.summary.0.text").String())
	require.Equal(t, "enc_1", gjson.GetBytes(body, "output.0.encrypted_content").String())
	require.Equal(t, "message", gjson.GetBytes(body, "output.1.type").String())
	require.Equal(t, responsesForceStreamText, gjson.GetBytes(body, "output.1.content.0.text").String())
	require.Equal(t, "function_call", gjson.GetBytes(body, "output.2.type").String())
	require.Equal(t, "call_1", gjson.GetBytes(body, "output.2.call_id").String())
	require.Equal(t, "get_weather", gjson.GetBytes(body, "output.2.name").String())
	require.JSONEq(t, `{"city":"上海"}`, gjson.GetBytes(body, "output.2.arguments").String())
	require.Contains(t, rec.Header().Get("Content-Type"), "application/json; charset=utf-8")
	require.Equal(t, 11, result.usage.InputTokens)
	require.Equal(t, 22, result.usage.OutputTokens)
	require.Empty(t, result.responseID == "", "response id must be extracted from the aggregated body")
}

func TestResponsesBufferedSupplementsEmptyTerminalOutputFromDeltas(t *testing.T) {
	gin.SetMode(gin.TestMode)
	// 终止事件的 output 是空数组：内容只能从 delta 事件累加得到。
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_empty_output"}},
		Body:       io.NopCloser(strings.NewReader(responsesForceStreamSSE("[]", ""))),
	}
	c, rec := responsesForceStreamContext([]byte(`{}`), "")

	_, err := responsesForceStreamService(&httpUpstreamRecorder{}).handleResponsesBufferedStreamingResponse(
		resp, c, responsesForceStreamAccount(nil), "gpt-6.1-sol", "gpt-6.1-sol",
	)
	require.NoError(t, err)

	body := rec.Body.Bytes()
	require.Equal(t, responsesForceStreamText, gjson.GetBytes(body, "output.0.content.0.text").String(),
		"delta text must be replayed into the aggregated output")
	require.Equal(t, "completed", gjson.GetBytes(body, "status").String())
}

func TestResponsesBufferedReplacesMappedModelWithClientModel(t *testing.T) {
	gin.SetMode(gin.TestMode)
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(responsesForceStreamSSE("", ""))),
	}
	c, rec := responsesForceStreamContext([]byte(`{}`), "")

	_, err := responsesForceStreamService(&httpUpstreamRecorder{}).handleResponsesBufferedStreamingResponse(
		resp, c, responsesForceStreamAccount(nil), "client-alias", "gpt-6.1-sol",
	)
	require.NoError(t, err)
	require.Equal(t, "client-alias", gjson.GetBytes(rec.Body.Bytes(), "model").String())
}

// ── 失败边界 ────────────────────────────────────────────────────────────────

func TestResponsesBufferedFailedEventFailsOver(t *testing.T) {
	gin.SetMode(gin.TestMode)
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "X-Request-Id": []string{"rid_failed"}},
		Body:       io.NopCloser(strings.NewReader(responsesForceStreamFailedSSE("We are having trouble. Please try again later."))),
	}
	c, rec := responsesForceStreamContext([]byte(`{}`), "")

	result, err := responsesForceStreamService(&httpUpstreamRecorder{}).handleResponsesBufferedStreamingResponse(
		resp, c, responsesForceStreamAccount(nil), "gpt-6.1-sol", "gpt-6.1-sol",
	)
	require.Error(t, err)
	require.Nil(t, result)

	var failoverErr *UpstreamFailoverError
	require.ErrorAs(t, err, &failoverErr, "a transient upstream failure must be replayable on another account")
	require.Equal(t, "rid_failed", failoverErr.ResponseHeaders.Get("x-request-id"))
	require.False(t, c.Writer.Written(), "nothing may reach the client before failover")
	require.Empty(t, rec.Body.String())
}

func TestResponsesBufferedFailedEventWithoutFailoverWritesJSONError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	// invalid_request 类失败不可换号：按非流式错误格式回写，且是 JSON 而不是 SSE。
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "X-Request-Id": []string{"rid_invalid"}},
		Body:       io.NopCloser(strings.NewReader(responsesForceStreamFailedSSEWithCode("invalid_request_error", "Invalid value for 'input'."))),
	}
	c, rec := responsesForceStreamContext([]byte(`{}`), "")

	_, err := responsesForceStreamService(&httpUpstreamRecorder{}).handleResponsesBufferedStreamingResponse(
		resp, c, responsesForceStreamAccount(nil), "gpt-6.1-sol", "gpt-6.1-sol",
	)
	require.Error(t, err)

	var failoverErr *UpstreamFailoverError
	require.NotErrorAs(t, err, &failoverErr)
	require.Equal(t, http.StatusBadGateway, rec.Code)
	require.Contains(t, rec.Header().Get("Content-Type"), "application/json")
	require.NotEmpty(t, gjson.GetBytes(rec.Body.Bytes(), "error.message").String())
	require.NotContains(t, rec.Body.String(), "event:")
}

func TestResponsesBufferedCyberPolicyWritesInvalidRequestWithoutFailover(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cyber := `event: response.created
data: {"type":"response.created","response":{"id":"resp_cyber","object":"response","created_at":1700000000,"model":"gpt-6.1-sol","status":"in_progress","output":[]}}

event: response.failed
data: {"type":"response.failed","response":{"id":"resp_cyber","object":"response","created_at":1700000000,"model":"gpt-6.1-sol","status":"failed","output":[],"error":{"code":"cyber_policy","message":"Request blocked by upstream cyber-security policy"}}}

`
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "X-Request-Id": []string{"rid_cyber"}},
		Body:       io.NopCloser(strings.NewReader(cyber)),
	}
	c, rec := responsesForceStreamContext([]byte(`{}`), "")

	_, err := responsesForceStreamService(&httpUpstreamRecorder{}).handleResponsesBufferedStreamingResponse(
		resp, c, responsesForceStreamAccount(nil), "gpt-6.1-sol", "gpt-6.1-sol",
	)
	require.Error(t, err)
	var failoverErr *UpstreamFailoverError
	require.NotErrorAs(t, err, &failoverErr)
	require.NotNil(t, GetOpsCyberPolicy(c), "cyber policy must be marked for the handler")
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Equal(t, "invalid_request_error", gjson.GetBytes(rec.Body.Bytes(), "error.type").String())
}

func TestResponsesBufferedNoTerminalEventReturnsBadGateway(t *testing.T) {
	gin.SetMode(gin.TestMode)
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_cut"}},
		Body:       io.NopCloser(strings.NewReader(responsesForceStreamNoTerminalSSE())),
	}
	c, rec := responsesForceStreamContext([]byte(`{}`), "")

	result, err := responsesForceStreamService(&httpUpstreamRecorder{}).handleResponsesBufferedStreamingResponse(
		resp, c, responsesForceStreamAccount(nil), "gpt-6.1-sol", "gpt-6.1-sol",
	)
	require.Error(t, err)
	require.Nil(t, result)
	require.Equal(t, http.StatusBadGateway, rec.Code)
	require.Contains(t, rec.Header().Get("Content-Type"), "application/json")
	require.Equal(t, "upstream_error", gjson.GetBytes(rec.Body.Bytes(), "error.type").String())
	require.Contains(t, gjson.GetBytes(rec.Body.Bytes(), "error.message").String(), "terminal response event")
}

// handleResponsesBufferedStreamingResponse 在无终止事件时返回的错误既不是 failover
// 也不是 compact 信号；Forward 会把它直接冒泡给 handler，不会挂死。

func TestResponsesForceStreamJSONRoundTripMatchesTerminalResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body := []byte(`{"model":"gpt-6.1-sol","stream":false,"input":[{"type":"message","role":"user","content":"hi"}]}`)
	sse := responsesForceStreamSSE("", "")

	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "X-Request-Id": []string{"rid_roundtrip"}},
		Body:       io.NopCloser(strings.NewReader(sse)),
	}}
	svc := responsesForceStreamService(upstream)
	account := responsesForceStreamAccount(map[string]any{openai_compat.ExtraKeyResponsesForceStream: true})
	c, rec := responsesForceStreamContext(body, "")

	_, err := svc.Forward(context.Background(), c, account, body)
	require.NoError(t, err)

	// 响应必须是合法 JSON 对象，且与 terminal response 的语义一致。
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &decoded))
	require.Equal(t, "resp_fs_1", decoded["id"])
	require.Equal(t, "completed", decoded["status"])
	require.Equal(t, "gpt-6.1-sol", decoded["model"])
	outputs, ok := decoded["output"].([]any)
	require.True(t, ok)
	require.Len(t, outputs, 1)
	first, ok := outputs[0].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "message", first["type"])
	require.NotEmpty(t, decoded["created_at"], "created_at must survive on the response object (strict clients require it)")
}
