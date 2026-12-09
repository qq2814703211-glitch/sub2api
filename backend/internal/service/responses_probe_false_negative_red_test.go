package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/stretchr/testify/require"
)

// 本文件是「Responses 能力探测假阴性」的 RED/GREEN 对照用例。
//
// 它刻意只用基线 0a89c2a 上就已经存在的接口与测试夹具（Account /
// AccountTestService.ProbeOpenAIAPIKeyResponsesSupport / snapshotUpdateAccountRepo /
// httpUpstreamRecorder），因此在修复前后都能编译，跑出来的红绿差异只能来自被修的
// 那段判定逻辑本身，而不是测试文件引用了新符号。
//
// 上游形态取生产 vip.mdkj.lol 上两个 ChatGPT-Pro 账号的实测形态：
//   - 非流式：shim 忽略 tool_choice=required，返回 completed + 一条普通 message
//   - 流式：同一上游正常产出 function_call
//
// 期望：最终标记不能是 false（拿到 function_call 时应为 true）。
func buildResponsesProbeRedAccount(id int64) Account {
	return Account{
		ID:          id,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeAPIKey,
		Name:        "mdkj-probe",
		Concurrency: 1,
		Credentials: map[string]any{
			"api_key":  "sk-test",
			"base_url": "https://compat-upstream.example/v1",
		},
	}
}

const (
	responsesProbeRedUnaryBody = `{"id":"resp_1","status":"completed",` +
		`"output":[{"type":"message","role":"assistant","id":"msg_1",` +
		`"content":[{"type":"output_text","text":"Ready."}]}]}`

	responsesProbeRedStreamBody = "event: response.output_item.done\n" +
		`data: {"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"probe_ping","arguments":"{\"ok\":true}","status":"completed"}}` + "\n\n" +
		"event: response.completed\n" +
		`data: {"type":"response.completed","response":{"id":"resp_2","status":"completed","output":[{"type":"function_call","id":"fc_1","call_id":"call_1","name":"probe_ping","arguments":"{\"ok\":true}","status":"completed"}]}}` + "\n\n" +
		"data: [DONE]\n\n"
)

func responsesProbeRedHTTPResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

// TestResponsesProbeFalseNegativeRedGreen 断言：非流式 2xx 只有 message（无
// function_call）、流式 2xx 给出 function_call 时，最终必须写成 true。
//
// 基线失败原因（RED）：decideResponsesProbeSupport 看到非流式 output 无
// function_call 就直接返回 false，落标 openai_responses_supported=false，网关
// 随后把 Codex 的 tools 请求降级到 Chat Completions。
// 修复后（GREEN）：做一次流式补探，认到 function_call 后写 true。
func TestResponsesProbeFalseNegativeRedGreen(t *testing.T) {
	account := buildResponsesProbeRedAccount(4300)
	updateCalls := make(chan map[string]any, 1)
	repo := &snapshotUpdateAccountRepo{
		stubOpenAIAccountRepo: stubOpenAIAccountRepo{accounts: []Account{account}},
		updateExtraCalls:      updateCalls,
	}
	upstream := &httpUpstreamRecorder{responses: []*http.Response{
		responsesProbeRedHTTPResponse(http.StatusOK, responsesProbeRedUnaryBody),
		responsesProbeRedHTTPResponse(http.StatusOK, responsesProbeRedStreamBody),
	}}
	svc := &AccountTestService{
		accountRepo:  repo,
		httpUpstream: upstream,
		cfg:          &config.Config{Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{Enabled: false}}},
	}

	svc.ProbeOpenAIAPIKeyResponsesSupport(context.Background(), account.ID)

	// 非流式首探必须是无 tools 效果的 completed + message 形态。
	require.NotEmpty(t, upstream.bodies, "探测必须至少发一次上游请求")
	require.False(t, strings.Contains(string(upstream.bodies[0]), `"stream":true`),
		"首探应为非流式（stream:false），实际载荷：%s", upstream.bodies[0])

	select {
	case updates := <-updateCalls:
		require.Equal(t, true, updates[openai_compat.ExtraKeyResponsesSupported],
			"流式补探已拿到 function_call，最终标记必须是 true；写成 false 就是本卡要修的假阴性")
	default:
		t.Fatal("探测没有落标：流式补探拿到 function_call 时不能保持 unknown")
	}
}
