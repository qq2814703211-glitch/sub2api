package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// responsesProbeScriptedUpstream 按脚本逐次返回响应，并可为某一次调用注入失败。
//
// httpUpstreamRecorder 的 err 字段对所有调用生效，没法只让「流式补探」那一次失败；
// 补探的错误路径正是本卡要求覆盖的形态，所以这里单独做一个按序脚本化的端口实现。
type responsesProbeScriptedUpstream struct {
	responses []*http.Response
	errs      map[int]error // key = 第几次调用（0 起）
	requests  []*http.Request
	bodies    [][]byte
}

func (u *responsesProbeScriptedUpstream) next(req *http.Request) (*http.Response, error) {
	callIndex := len(u.requests)
	u.requests = append(u.requests, req)
	if req != nil && req.Body != nil {
		b, _ := io.ReadAll(req.Body)
		_ = req.Body.Close()
		req.Body = io.NopCloser(strings.NewReader(string(b)))
		u.bodies = append(u.bodies, b)
	} else {
		u.bodies = append(u.bodies, nil)
	}
	if err, ok := u.errs[callIndex]; ok {
		return nil, err
	}
	if callIndex >= len(u.responses) {
		return nil, errors.New("unexpected extra probe request")
	}
	return u.responses[callIndex], nil
}

func (u *responsesProbeScriptedUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	return u.next(req)
}

func (u *responsesProbeScriptedUpstream) DoWithTLS(req *http.Request, _ string, _ int64, _ int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.next(req)
}

// 上游形态常量：与生产 vip.mdkj.lol 上那两个 ChatGPT-Pro 账号一致。
const (
	// mdkjUnaryIgnoresToolChoice 是第三方 shim 在非流式模式下忽略 tool_choice=required
	// 的响应：completed、只有一条普通 message，没有任何 function_call。
	mdkjUnaryIgnoresToolChoice = `{"id":"resp_1","status":"completed",` +
		`"output":[{"type":"message","role":"assistant","id":"msg_1",` +
		`"content":[{"type":"output_text","text":"Ready."}]}]}`

	// mdkjStreamFunctionCall 是同一上游在流式模式下的响应：output_item.done 带
	// function_call，终态 response.completed 也把它放进 output。
	mdkjStreamFunctionCall = "event: response.output_item.done\n" +
		`data: {"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"probe_ping","arguments":"{\"ok\":true}","status":"completed"}}` + "\n\n" +
		"event: response.completed\n" +
		`data: {"type":"response.completed","response":{"id":"resp_2","status":"completed","output":[{"type":"function_call","id":"fc_1","call_id":"call_1","name":"probe_ping","arguments":"{\"ok\":true}","status":"completed"}]}}` + "\n\n" +
		"data: [DONE]\n\n"

	// streamCompletedWithoutFunctionCall 是流式补探跑完但确实没有 function_call 的形态
	// （火山方舟 coding/v3 × kimi-k2.6）。
	streamCompletedWithoutFunctionCall = "event: response.output_item.done\n" +
		`data: {"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[]}}` + "\n\n" +
		"event: response.completed\n" +
		`data: {"type":"response.completed","response":{"id":"resp_3","status":"completed","output":[{"type":"reasoning","id":"rs_1","summary":[]}]}}` + "\n\n" +
		"data: [DONE]\n\n"

	// streamWithoutTerminalEvent：连接被上游提前断掉，读到的只有半截事件。
	streamWithoutTerminalEvent = "event: response.output_item.done\n" +
		`data: {"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"msg_9","role":"assistant","content":[]}}` + "\n\n"
)

// runScriptedResponsesProbe 用脚本化上游跑一次完整探测。
func runScriptedResponsesProbe(t *testing.T, upstream *responsesProbeScriptedUpstream) map[string]any {
	t.Helper()
	account := newResponsesProbeAccount(4200)
	updateCalls := make(chan map[string]any, 1)
	repo := &snapshotUpdateAccountRepo{
		stubOpenAIAccountRepo: stubOpenAIAccountRepo{accounts: []Account{account}},
		updateExtraCalls:      updateCalls,
	}
	svc := &AccountTestService{
		accountRepo:  repo,
		httpUpstream: upstream,
		cfg:          &config.Config{Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{Enabled: false}}},
	}

	svc.ProbeOpenAIAPIKeyResponsesSupport(context.Background(), account.ID)

	select {
	case updates := <-updateCalls:
		return updates
	default:
		return nil
	}
}

// 本卡主用例：非流式 2xx completed 只有 message（无 function_call）时绝不能写 false。
// 上游在流式模式下会给出 function_call，补探必须把它认出来并落标 true。
func TestResponsesProbe_NonStreamingToolChoiceIgnored_StreamConfirmsFunctionCall(t *testing.T) {
	upstream := &responsesProbeScriptedUpstream{responses: []*http.Response{
		newResponsesProbeHTTPResponse(http.StatusOK, mdkjUnaryIgnoresToolChoice),
		newResponsesProbeHTTPResponse(http.StatusOK, mdkjStreamFunctionCall),
	}}

	updates := runScriptedResponsesProbe(t, upstream)

	require.NotNil(t, updates, "流式补探拿到 function_call 时必须落标")
	require.Equal(t, true, updates[openai_compat.ExtraKeyResponsesSupported])
	require.Len(t, upstream.requests, 2, "非流式落 false 前必须做一次流式补探")

	// 补探与首探同 model / tools / tool_choice，只是 stream 由 false 变 true。
	first := upstream.bodies[0]
	second := upstream.bodies[1]
	require.False(t, gjson.GetBytes(first, "stream").Bool(), "首探保持非流式")
	require.True(t, gjson.GetBytes(second, "stream").Bool(), "补探必须走流式")
	require.Equal(t, gjson.GetBytes(first, "model").String(), gjson.GetBytes(second, "model").String())
	require.Equal(t, "required", gjson.GetBytes(second, "tool_choice").String())
	require.Equal(t, "probe_ping", gjson.GetBytes(second, "tools.0.name").String())
	require.Equal(t, gjson.GetBytes(first, "max_output_tokens").Raw, gjson.GetBytes(second, "max_output_tokens").Raw)
	require.Equal(t, "text/event-stream", upstream.requests[1].Header.Get("Accept"))
}

// 2xx completed 直接带 function_call 时不需要第二次往返。
func TestResponsesProbe_UnaryFunctionCallPersistsTrueWithoutStreamConfirm(t *testing.T) {
	upstream := &responsesProbeScriptedUpstream{responses: []*http.Response{
		newResponsesProbeHTTPResponse(http.StatusOK,
			`{"status":"completed","output":[{"type":"reasoning"},{"type":"function_call","name":"probe_ping"}]}`),
	}}

	updates := runScriptedResponsesProbe(t, upstream)

	require.NotNil(t, updates)
	require.Equal(t, true, updates[openai_compat.ExtraKeyResponsesSupported])
	require.Len(t, upstream.requests, 1, "已经拿到 function_call 就不该再补探一次")
}

// 两条腿都跑完且都没有 function_call 才允许写 false（kimi-k2.6 形态）。
func TestResponsesProbe_BothLegsCompleteWithoutFunctionCallMarksFalse(t *testing.T) {
	upstream := &responsesProbeScriptedUpstream{responses: []*http.Response{
		newResponsesProbeHTTPResponse(http.StatusOK,
			`{"status":"completed","output":[{"type":"reasoning"}]}`),
		newResponsesProbeHTTPResponse(http.StatusOK, streamCompletedWithoutFunctionCall),
	}}

	updates := runScriptedResponsesProbe(t, upstream)

	require.NotNil(t, updates, "非流式与流式都跑完且都没有 function_call 时允许落标")
	require.Equal(t, false, updates[openai_compat.ExtraKeyResponsesSupported])
	require.Len(t, upstream.requests, 2)
}

// 流式补探的上游忽略 stream:true、直接回整体 JSON 且带 function_call → true。
func TestResponsesProbe_StreamProbeFallsBackToUnaryJSONWithFunctionCall(t *testing.T) {
	upstream := &responsesProbeScriptedUpstream{responses: []*http.Response{
		newResponsesProbeHTTPResponse(http.StatusOK, mdkjUnaryIgnoresToolChoice),
		newResponsesProbeHTTPResponse(http.StatusOK,
			`{"status":"completed","output":[{"type":"function_call","name":"probe_ping","arguments":"{\"ok\":true}"}]}`),
	}}

	updates := runScriptedResponsesProbe(t, upstream)

	require.NotNil(t, updates)
	require.Equal(t, true, updates[openai_compat.ExtraKeyResponsesSupported])
}

// 流式补探下不了结论的形态：一律保持 unknown，绝不写 false。
func TestResponsesProbe_StreamConfirmInconclusiveKeepsUnknown(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		body       string
		requestErr error
	}{
		{
			name:   "stream_probe_non_2xx",
			status: http.StatusBadGateway,
			body:   `{"error":{"message":"bad gateway"}}`,
		},
		{
			name:   "stream_probe_no_terminal_event",
			status: http.StatusOK,
			body:   streamWithoutTerminalEvent,
		},
		{
			name:   "stream_probe_empty_body",
			status: http.StatusOK,
			body:   "",
		},
		{
			name:   "stream_probe_failed_event",
			status: http.StatusOK,
			body: "event: response.failed\n" +
				`data: {"type":"response.failed","response":{"id":"resp_4","status":"failed","error":{"code":"server_error"}}}` + "\n\n",
		},
		{
			name:   "stream_probe_incomplete_max_output_tokens",
			status: http.StatusOK,
			body: "event: response.incomplete\n" +
				`data: {"type":"response.incomplete","response":{"id":"resp_5","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[{"type":"reasoning"}]}}` + "\n\n",
		},
		{
			name:       "stream_probe_network_error",
			requestErr: errors.New("dial tcp: connection refused"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &responsesProbeScriptedUpstream{
				responses: []*http.Response{
					newResponsesProbeHTTPResponse(http.StatusOK, mdkjUnaryIgnoresToolChoice),
					newResponsesProbeHTTPResponse(tc.status, tc.body),
				},
				errs: map[int]error{},
			}
			if tc.requestErr != nil {
				upstream.errs[1] = tc.requestErr
			}

			updates := runScriptedResponsesProbe(t, upstream)

			require.Nil(t, updates, "流式补探下不了结论时必须保持 unknown，不得落标")
			require.Len(t, upstream.requests, 2, "确实做了流式补探，只是没有拿到可用证据")
		})
	}
}

// 探测模型不可用（400 model_not_found）与端点不存在（404/405）不触发流式补探。
func TestResponsesProbe_NoStreamConfirmForModelUnavailableOrMissingEndpoint(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		body        string
		wantUpdates bool
		wantSupport bool
	}{
		{
			name:        "400_model_not_found_keeps_unknown",
			status:      http.StatusBadRequest,
			body:        `{"error":{"code":"model_not_found","message":"The model gpt-5.5 does not exist"}}`,
			wantUpdates: false,
		},
		{
			name:        "404_endpoint_absent_marks_false",
			status:      http.StatusNotFound,
			body:        `404 page not found`,
			wantUpdates: true,
			wantSupport: false,
		},
		{
			name:        "405_endpoint_absent_marks_false",
			status:      http.StatusMethodNotAllowed,
			body:        `{"error":{"message":"method not allowed"}}`,
			wantUpdates: true,
			wantSupport: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &responsesProbeScriptedUpstream{responses: []*http.Response{
				newResponsesProbeHTTPResponse(tc.status, tc.body),
			}}

			updates := runScriptedResponsesProbe(t, upstream)

			require.Len(t, upstream.requests, 1, "这些形态不需要流式补探")
			if !tc.wantUpdates {
				require.Nil(t, updates)
				return
			}
			require.NotNil(t, updates)
			require.Equal(t, tc.wantSupport, updates[openai_compat.ExtraKeyResponsesSupported])
		})
	}
}

// 流式补探的响应体读取必须有界，且预算不随补探无限拉长。
func TestResponsesProbeStreamConfirmBounds(t *testing.T) {
	// 只有 padding、没有任何 key 事件 → unknown。
	padding := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"" +
		strings.Repeat("x", 200*1024) + "\"}\n\n"
	require.Equal(t, responsesStreamProbeUnknown, classifyResponsesProbeStreamBody([]byte(padding)))

	// 截断在事件中间 → 依旧 unknown（没有 terminal event）。
	require.Equal(t, responsesStreamProbeUnknown, classifyResponsesProbeStreamBody([]byte(mdkjStreamFunctionCall[:40])))

	// 补探的读体上限不超过首探上限。
	require.LessOrEqual(t, int64(responsesProbeStreamMaxBodyBytes), int64(responsesProbeMaxBodyBytes))
	// 两次探测的总时间预算有界。
	require.LessOrEqual(t, openaiResponsesProbeTimeout+openaiResponsesStreamProbeTimeout, 60*time.Second)
}

// classifyResponsesProbeStreamBody 的判定矩阵（纯函数层）。
func TestClassifyResponsesProbeStreamBody(t *testing.T) {
	cases := []struct {
		name string
		body string
		want responsesStreamProbeOutcome
	}{
		{
			name: "output_item_done_function_call",
			body: "data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"function_call\",\"name\":\"probe_ping\"}}\n\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[]}}\n\n",
			want: responsesStreamProbeHasFunctionCall,
		},
		{
			name: "completed_output_function_call_only",
			body: "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[{\"type\":\"function_call\",\"name\":\"probe_ping\"}]}}\n\n",
			want: responsesStreamProbeHasFunctionCall,
		},
		{
			name: "completed_without_function_call",
			body: streamCompletedWithoutFunctionCall,
			want: responsesStreamProbeNoFunctionCall,
		},
		{
			name: "completed_no_output_field",
			body: "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n",
			want: responsesStreamProbeNoFunctionCall,
		},
		{
			name: "no_terminal_event",
			body: streamWithoutTerminalEvent,
			want: responsesStreamProbeUnknown,
		},
		{
			name: "garbage",
			body: "not-an-sse-stream",
			want: responsesStreamProbeUnknown,
		},
		{
			name: "empty",
			body: "",
			want: responsesStreamProbeUnknown,
		},
		{
			name: "unary_json_with_function_call",
			body: `{"status":"completed","output":[{"type":"function_call"}]}`,
			want: responsesStreamProbeHasFunctionCall,
		},
		{
			name: "unary_json_completed_without_function_call",
			body: mdkjUnaryIgnoresToolChoice,
			want: responsesStreamProbeNoFunctionCall,
		},
		{
			name: "unary_json_failed",
			body: `{"status":"failed","output":[]}`,
			want: responsesStreamProbeUnknown,
		},
		{
			// 事件顺序异常：终态先到、function_call 的 done 后到。done 里的
			// function_call 是硬证据，不能被先到的「无 function_call」终态吃掉。
			name: "function_call_done_after_terminal_event",
			body: "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[]}}\n\n" +
				"data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"function_call\",\"name\":\"probe_ping\"}}\n\n",
			want: responsesStreamProbeHasFunctionCall,
		},
		{
			// 先拿到 function_call，随后上游报错。已观测到的工具调用能力是既成事实，
			// 不被后续失败事件抹掉。
			name: "function_call_then_error_event",
			body: "data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"function_call\",\"name\":\"probe_ping\"}}\n\n" +
				"data: {\"type\":\"error\",\"message\":\"stream aborted\"}\n\n",
			want: responsesStreamProbeHasFunctionCall,
		},
		{
			// 先报错再来终态：没有 function_call 证据，保持 unknown。
			name: "error_then_terminal_event",
			body: "data: {\"type\":\"error\",\"message\":\"stream aborted\"}\n\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[]}}\n\n",
			want: responsesStreamProbeUnknown,
		},
		{
			name: "unary_json_incomplete_max_output_tokens",
			body: `{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[]}`,
			want: responsesStreamProbeUnknown,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, classifyResponsesProbeStreamBody([]byte(tc.body)))
		})
	}
}
