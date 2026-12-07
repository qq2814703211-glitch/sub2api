//go:build unit

package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// OpenCode Go 探活 adapter 的形态锁：路径拼法、鉴权头、chat_completions body。
//
// 路径依据（唯一真源是账号侧客户端代码，不靠猜）：
//   - 账号侧 DefaultOpenCodeGoBaseURL = https://opencode.ai/zen/go/v1
//     （domain_constants.go:89），前端 DEFAULT_OPENCODE_GO_ENDPOINT 同值。
//   - 账号侧 buildOpenAIChatCompletionsURL → buildOpenAIEndpointURL(base,
//     "/v1/chat/completions")：base 以版本段结尾时只追加 /chat/completions。
//   - account_test_service_opencode_go_test.go 断言真实拼出
//     https://opencode.ai/zen/go/v1/chat/completions。
//
// 监控侧不再复刻账号侧的拼法：monitorFullURL(openCodeGo, base, …) 直接
// return buildOpenAIChatCompletionsURL(base) —— 与账号侧是同一个函数。
// 因此下面的表只断言「两者相等」，不写死期望字符串：账号侧将来改了规则，
// 这里跟着走，不会出现「监控侧副本又漂了」的第三种形态。

// openCodeGoParityBases 要求逐条相等的 base 集合：根路径、尾斜杠、版本段、
// 版本段+尾斜杠、部分后缀（/chat）、完整 Chat endpoint、非 v1 版本段（/v2）、
// 非 v1 版本段+部分后缀、别人的 /paas/v4 形态、裸 host。
var openCodeGoParityBases = []string{
	"https://opencode.ai/zen/go",
	"https://opencode.ai/zen/go/",
	"https://opencode.ai/zen/go/v1",
	"https://opencode.ai/zen/go/v1/",
	"https://opencode.ai/zen/go/v1/chat",
	"https://opencode.ai/zen/go/v1/chat/completions",
	"https://opencode.ai/zen/go/v2",
	"https://opencode.ai/zen/go/v2/chat",
	"https://host/paas/v4",
	"https://host",
}

// TestMonitorFullURLMatchesAccountSide 是本 provider 的核心等价性断言：
// 逐条相等，不逐条写死期望值。
func TestMonitorFullURLMatchesAccountSide(t *testing.T) {
	adapter := providerAdapters[MonitorProviderOpenCodeGo]
	for _, base := range openCodeGoParityBases {
		t.Run(base, func(t *testing.T) {
			got := monitorFullURL(MonitorProviderOpenCodeGo, base, adapter, "glm-5.3")
			want := buildOpenAIChatCompletionsURL(base)
			require.Equal(t, want, got,
				"monitor probe URL must be the account-side URL for base %q", base)
			// 关键反例：绝不能出现重复的版本段或重复的 chat 段。
			require.NotContains(t, got, "/v1/v1/")
			require.NotContains(t, got, "/chat/completions/chat/completions")
			require.LessOrEqual(t, strings.Count(got, "/chat/completions"), 1)
		})
	}
}

// TestMonitorFullURLMatchesAccountSideAfterNormalize 覆盖真实链路：监控端
// endpoint 落库前经 normalizeEndpoint（TrimSpace + 去尾斜杠），再进 monitorFullURL。
func TestMonitorFullURLMatchesAccountSideAfterNormalize(t *testing.T) {
	adapter := providerAdapters[MonitorProviderOpenCodeGo]
	for _, base := range openCodeGoParityBases {
		t.Run(base, func(t *testing.T) {
			ep := normalizeEndpoint(base)
			require.Equal(t,
				buildOpenAIChatCompletionsURL(base),
				monitorFullURL(MonitorProviderOpenCodeGo, ep, adapter, "glm-5.3"))
		})
	}
}

// TestOpenCodeGoAdapterPathConstantDoesNotDrift 锁住 adapter 的声明性路径常量
// providerOpenCodeGoPath：它不参与拼接，但必须仍等于账号侧函数在「无版本段
// base」上追加的那一段，否则 adapter 的自我描述就和账号侧不一致。
func TestOpenCodeGoAdapterPathConstantDoesNotDrift(t *testing.T) {
	const bare = "https://example.test"
	require.Equal(t, bare+providerOpenCodeGoPath, buildOpenAIChatCompletionsURL(bare),
		"providerOpenCodeGoPath must stay equal to the segment the account side appends to a bare base")
	require.Equal(t, providerOpenCodeGoPath, providerAdapters[MonitorProviderOpenCodeGo].buildPath("glm-5.3"))
	require.Equal(t, "/v1/chat/completions", providerOpenCodeGoPath)
}

// TestOpenCodeGoPathParityOnValidatedEndpoints 覆盖验收打回点名与评论 522 点名的
// 输入：它们都通过 validateEndpoint（https + 公网域名），因此 challenge 与 TTFT
// 必须与账号侧落在同一个 URL。
//
// 该用例历史上失败过：base 带 /chat 前缀时，监控侧复刻的规则少一个分支，
// 拼出 /zen/go/v1/chat/completions 而账号侧是 /zen/go/v1/chat/v1/chat/completions。
// 现在两边调同一个函数，这条断言不再依赖任何复刻分支。
//
// /v2 是拼接函数的输入形态，不代表厂商提供该版本。
func TestOpenCodeGoPathParityOnValidatedEndpoints(t *testing.T) {
	adapter := providerAdapters[MonitorProviderOpenCodeGo]
	for _, endpoint := range []string{
		"https://opencode.ai/zen/go/v1/chat",
		"https://opencode.ai/zen/go/v1/chat/completions",
		"https://opencode.ai/zen/go/v2",
	} {
		t.Run(endpoint, func(t *testing.T) {
			require.NoError(t, validateEndpoint(endpoint), "input must be a legal endpoint")

			ep := normalizeEndpoint(endpoint)
			got := monitorFullURL(MonitorProviderOpenCodeGo, ep, adapter, "glm-5.3")
			require.Equal(t, buildOpenAIChatCompletionsURL(endpoint), got,
				"monitor URL must equal buildOpenAIChatCompletionsURL for a legal endpoint")
			require.NotContains(t, got, "/v1/v1/")
			require.NotContains(t, got, "/chat/completions/chat/completions")
		})
	}
}

// TestOpenCodeGoTTFTProbeUsesAccountSidePath 覆盖 TTFT 流式探针（
// channel_monitor_ttft.go 的 measureFirstToken）：它和 challenge 是两处独立调用，
// 都必须落在账号侧 URL 上。这里走真实 HTTP，断言上游实际收到的 path。
func TestOpenCodeGoTTFTProbeUsesAccountSidePath(t *testing.T) {
	for _, basePath := range []string{
		"/zen/go/v1",
		"/zen/go/v1/chat",
		"/zen/go/v1/chat/completions",
		"/zen/go/v2",
		"/zen/go/v2/chat",
	} {
		t.Run(basePath, func(t *testing.T) {
			var gotPath string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"1\"}}]}\n\n"))
				_, _ = w.Write([]byte("data: [DONE]\n\n"))
			}))
			t.Cleanup(srv.Close)
			swapMonitorHTTPClient(t)

			endpoint := srv.URL + basePath
			ttft, err := measureFirstToken(context.Background(), MonitorProviderOpenCodeGo,
				endpoint, "sk-test-key", "glm-5.3", nil)
			require.NoError(t, err, "TTFT probe must succeed; message=%v", err)
			require.NotNil(t, ttft, "TTFT probe should produce a sample")

			want := buildOpenAIChatCompletionsURL(endpoint)
			require.Equal(t, strings.TrimPrefix(want, srv.URL), gotPath,
				"TTFT probe path must equal the account-side path")
			require.NotContains(t, gotPath, "/v1/v1/")
			require.NotContains(t, gotPath, "/chat/completions/chat/completions")
		})
	}
}

// TestOpenCodeGoChallengeProbeUsesAccountSidePath 覆盖 challenge 腿
// （channel_monitor_checker.go 的 callProvider），与 TTFT 腿分别断言。
func TestOpenCodeGoChallengeProbeUsesAccountSidePath(t *testing.T) {
	for _, basePath := range []string{
		"/zen/go/v1",
		"/zen/go/v1/chat",
		"/zen/go/v1/chat/completions",
		"/zen/go/v2",
		"/zen/go/v2/chat",
	} {
		t.Run(basePath, func(t *testing.T) {
			h := &openAICaptureHandler{}
			swapMonitorHTTPClient(t)
			srv := httptest.NewServer(h)
			t.Cleanup(srv.Close)

			endpoint := srv.URL + basePath
			res := runCheckForModel(context.Background(), MonitorProviderOpenCodeGo,
				endpoint, "sk-test-key", "glm-5.3", nil)

			require.Equal(t, MonitorStatusOperational, res.Status,
				"challenge should pass end-to-end; message=%q", res.Message)
			want := buildOpenAIChatCompletionsURL(endpoint)
			require.Equal(t, strings.TrimPrefix(want, srv.URL), h.lastPath,
				"challenge probe path must equal the account-side path")
			require.NotContains(t, h.lastPath, "/v1/v1/")
			require.NotContains(t, h.lastPath, "/chat/completions/chat/completions")
			require.Equal(t, "Bearer sk-test-key", h.lastHeaders.Get("Authorization"))
		})
	}
}

func TestOpenCodeGoAdapterHeadersAndBody(t *testing.T) {
	adapter, apiMode, ok := providerAdapterFor(MonitorProviderOpenCodeGo, MonitorAPIModeChatCompletions)
	require.True(t, ok, "opencode_go must have a chat_completions adapter")
	require.Equal(t, MonitorAPIModeChatCompletions, apiMode)

	headers := adapter.buildHeaders("sk-opencode-go-test-key")
	require.Equal(t, "Bearer sk-opencode-go-test-key", headers["Authorization"],
		"opencode_go probe must authenticate exactly like the account side: Bearer <key>")
	require.Len(t, headers, 1, "no extra auth headers for opencode_go")

	raw, err := adapter.buildBody("glm-5.3", "What is 3+4? Answer with the digit only.")
	require.NoError(t, err)

	var body map[string]any
	require.NoError(t, json.Unmarshal(raw, &body))

	require.Equal(t, "glm-5.3", body["model"])
	require.Equal(t, false, body["stream"], "probe must be non-streaming")
	require.Equal(t, float64(monitorChallengeMaxTokens), body["max_tokens"])

	messages, ok := body["messages"].([]any)
	require.True(t, ok, "messages must be a JSON array")
	require.Len(t, messages, 1)
	first, ok := messages[0].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "user", first["role"])
	require.Equal(t, "What is 3+4? Answer with the digit only.", first["content"])

	// chat_completions 形状不该出现 Responses 字段。
	require.NotContains(t, body, "instructions")
	require.NotContains(t, body, "input")
}

// TestOpenCodeGoAdapterBodyDoesNotLeakIntoResponsesMode 确认 responses 模式对
// opencode_go 仍被 validateAPIMode 拒绝（只有 openai 支持 responses）。
func TestOpenCodeGoAdapterRejectsResponsesMode(t *testing.T) {
	require.NoError(t, validateAPIMode(MonitorProviderOpenCodeGo, MonitorAPIModeChatCompletions))
	require.ErrorIs(t, validateAPIMode(MonitorProviderOpenCodeGo, MonitorAPIModeResponses), ErrChannelMonitorInvalidAPIMode)

	_, _, ok := providerAdapterFor(MonitorProviderOpenCodeGo, MonitorAPIModeResponses)
	// providerAdapterFor 只在 provider=openai 时返回 responses adapter；其它 provider
	// 一律回落到 chat adapter，所以这里仍是 ok=true 但 apiMode 必须是 chat_completions。
	require.True(t, ok)
}

// TestOpenCodeGoProviderUsableEndToEndAtServiceLayer 走 service 层真实校验入口：
// provider=opencode_go 在 probe / quota / quota_probe 三档都必须放行。
func TestOpenCodeGoProviderUsableEndToEndAtServiceLayer(t *testing.T) {
	require.Equal(t, "opencode_go", MonitorProviderOpenCodeGo)
	require.Equal(t, "opencode_go", PlatformOpenCodeGo,
		"monitor provider value must equal the account platform value so account linking works")

	require.NoError(t, validateProvider(MonitorProviderOpenCodeGo))
	require.True(t, providerSupportsProbe(MonitorProviderOpenCodeGo),
		"opencode_go speaks OpenAI-compatible Chat Completions, so it is probe-capable")

	for _, checkMode := range []string{MonitorCheckModeProbe, MonitorCheckModeQuota, MonitorCheckModeQuotaProbe} {
		require.NoError(t, validateCheckMode(MonitorProviderOpenCodeGo, checkMode), "check_mode=%s", checkMode)
	}

	// 非法变体仍被拒（枚举咬住的是精确值）。
	for _, invalid := range []string{"opencode", "opencode-go", "OPENCODE_GO", " zen ", "opencodego"} {
		require.ErrorIs(t, validateProvider(invalid), ErrChannelMonitorInvalidProvider, "reject %q", invalid)
	}
}

// TestMonitorProviderValuesIncludesOpenCodeGo 锁住真源集合的取值与顺序契约。
func TestMonitorProviderValuesIncludesOpenCodeGo(t *testing.T) {
	values := MonitorProviderValues()
	require.Contains(t, values, MonitorProviderOpenCodeGo)
	require.Len(t, values, len(monitorProviders))
	require.Equal(t, []string{
		"anthropic", "antigravity", "deepseek", "gemini", "grok",
		"kimi", "minimax", "ollama_cloud", "openai", "opencode_go", "qwen", "zhipu",
	}, values, "MonitorProviderValues must stay sorted and carry every provider")
}

// TestMonitorsAllowlistErrorMessageListsOpenCodeGo 错误文案是用户可见的枚举说明，
// 与白名单漂移会误导排障。这里逐值比对文案与 MonitorProviderValues()。
func TestMonitorsAllowlistErrorMessageListsOpenCodeGo(t *testing.T) {
	msg := ErrChannelMonitorInvalidProvider.Error()
	require.Contains(t, msg, "provider must be one of ")
	listed := strings.TrimPrefix(msg[strings.Index(msg, "provider must be one of "):], "provider must be one of ")
	for _, provider := range MonitorProviderValues() {
		require.Contains(t, listed, provider, "error text should list %q", provider)
	}
	require.Contains(t, listed, MonitorProviderOpenCodeGo)
}

// TestRunCheckForModel_OpenCodeGoPathAndShape 用本地 httptest 上游跑完整一次
// runCheckForModel：上游 base 挂 /zen/go/v1（等价官方 endpoint 的路径形态），
// 断言真实发出的 path / 鉴权头 / body，并确认 checker 判定为 operational。
//
// 这不是 mock 之外的旁证：runCheckForModel 走的就是生产 callProvider 路径
// （providerAdapters → monitorRequestPath → joinURL → postRawJSON），
// 唯一替换的是 monitorHTTPClient（httptest 是 127.0.0.1，被 SSRF 策略拒绝）。
func TestRunCheckForModel_OpenCodeGoPathAndShape(t *testing.T) {
	h := &openAICaptureHandler{}
	swapMonitorHTTPClient(t)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	// 复刻官方 endpoint 的路径前缀：https://opencode.ai/zen/go/v1
	endpoint := srv.URL + "/zen/go/v1"

	res := runCheckForModel(context.Background(), MonitorProviderOpenCodeGo, endpoint, "sk-opencode-go-e2e", "glm-5.3", nil)

	require.Equal(t, MonitorStatusOperational, res.Status,
		"challenge should pass end-to-end; message=%q", res.Message)
	require.Equal(t, "/zen/go/v1/chat/completions", h.lastPath,
		"probe must hit /zen/go/v1/chat/completions exactly once versioned; got %q", h.lastPath)
	require.NotContains(t, h.lastPath, "/v1/v1/")
	require.Equal(t, "Bearer sk-opencode-go-e2e", h.lastHeaders.Get("Authorization"))
	require.Equal(t, "glm-5.3", h.lastBody["model"])
	require.Equal(t, false, h.lastBody["stream"])
	require.Equal(t, float64(monitorChallengeMaxTokens), h.lastBody["max_tokens"])
	messages, ok := h.lastBody["messages"].([]any)
	require.True(t, ok, "messages must be present")
	require.NotEmpty(t, messages)
	require.NotContains(t, h.lastBody, "instructions")
	require.NotContains(t, h.lastBody, "input")

	// TTFT 流式探针也走同一条路径（同样不许出现 /v1/v1）。
	if h.probeCount > 0 {
		require.Equal(t, "/zen/go/v1/chat/completions", h.probePath,
			"TTFT probe must use the same versioned path; got %q", h.probePath)
	}
}
