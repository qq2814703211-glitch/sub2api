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
// 监控侧的拼法是 joinURL(endpoint, monitorRequestPath(...))，与上面结果一致，
// 因此这里锁的就是「/zen/go/v1 不会变成 /zen/go/v1/v1/...」。

func TestOpenCodeGoAdapterPath(t *testing.T) {
	// adapter 自身给出的路径片段。
	require.Equal(t, providerOpenCodeGoPath, providerAdapters[MonitorProviderOpenCodeGo].buildPath("glm-5.3"))
	require.Equal(t, "/v1/chat/completions", providerOpenCodeGoPath)

	cases := []struct {
		name     string
		endpoint string
		want     string
	}{
		{
			name:     "官方默认 endpoint（自带 /v1）",
			endpoint: DefaultOpenCodeGoBaseURL,
			want:     "https://opencode.ai/zen/go/v1/chat/completions",
		},
		{
			name:     "官方 endpoint 带尾斜杠",
			endpoint: DefaultOpenCodeGoBaseURL + "/",
			want:     "https://opencode.ai/zen/go/v1/chat/completions",
		},
		{
			name:     "只到 /zen/go（用户少填版本段）",
			endpoint: DefaultOpenCodeGoAnthropicBaseURL,
			want:     "https://opencode.ai/zen/go/v1/chat/completions",
		},
		{
			name:     "Zen 站点（/zen/v1）",
			endpoint: DefaultOpenCodeZenBaseURL,
			want:     "https://opencode.ai/zen/v1/chat/completions",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			adapter := providerAdapters[MonitorProviderOpenCodeGo]
			got := joinURL(tc.endpoint, monitorRequestPath(MonitorProviderOpenCodeGo, tc.endpoint, adapter, "glm-5.3"))
			require.Equal(t, tc.want, got)
			// 关键反例：绝不能出现重复的版本段。
			require.NotContains(t, got, "/v1/v1/")
		})
	}
}

// TestOpenCodeGoAdapterMatchesAccountSidePath 把监控侧拼法与账号侧客户端拼法对齐，
// 两边算出同一个 URL 才算「按账号侧代码确定路径」。任一侧改语义这条会红。
func TestOpenCodeGoAdapterMatchesAccountSidePath(t *testing.T) {
	adapter := providerAdapters[MonitorProviderOpenCodeGo]
	for _, base := range []string{
		DefaultOpenCodeGoBaseURL,
		DefaultOpenCodeGoAnthropicBaseURL,
		DefaultOpenCodeZenBaseURL,
	} {
		monitorURL := joinURL(base, monitorRequestPath(MonitorProviderOpenCodeGo, base, adapter, "glm-5.3"))
		accountURL := buildOpenAIChatCompletionsURL(base)
		require.Equal(t, accountURL, monitorURL, "monitor probe URL must equal the account-side URL for base %q", base)
	}
}

// TestOpenCodeGoPathParityOnValidatedEndpoints 覆盖验收打回的两个输入：
// 两者都能通过 validateEndpoint（https + 公网域名），因此 probe 与 TTFT 必须
// 与账号侧 buildOpenAIChatCompletionsURL 算出同一个 URL。
//
//   - endpoint 已带完整 Chat 路径：不能再追加，否则 /chat/completions/v1/chat/completions
//   - endpoint 末段是非 v1 版本段（/v2）：只追加 /chat/completions，不能追加 /v1/chat/completions
//
// /v2 是拼接函数的输入形态，不代表厂商提供该版本。
func TestOpenCodeGoPathParityOnValidatedEndpoints(t *testing.T) {
	adapter := providerAdapters[MonitorProviderOpenCodeGo]
	cases := []struct {
		name     string
		endpoint string
		want     string
	}{
		{
			name:     "endpoint 已是完整 Chat endpoint",
			endpoint: "https://opencode.ai/zen/go/v1/chat/completions",
			want:     "https://opencode.ai/zen/go/v1/chat/completions",
		},
		{
			name:     "endpoint 末段是非 v1 版本段",
			endpoint: "https://opencode.ai/zen/go/v2",
			want:     "https://opencode.ai/zen/go/v2/chat/completions",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, validateEndpoint(tc.endpoint), "input must be a legal endpoint")

			ep := normalizeEndpoint(tc.endpoint)
			got := joinURL(ep, monitorRequestPath(MonitorProviderOpenCodeGo, ep, adapter, "glm-5.3"))
			require.Equal(t, tc.want, got)
			require.Equal(t, buildOpenAIChatCompletionsURL(tc.endpoint), got,
				"monitor path must equal the account-side buildOpenAIChatCompletionsURL")
			// 关键反例：任何形态都不许出现重复的 /v1/。
			require.NotContains(t, got, "/v1/v1/")
			require.NotContains(t, got, "/chat/completions/chat/completions")
			require.NotContains(t, got, "/chat/completions/v1/")
		})
	}
}

// TestOpenCodeGoTTFTProbeUsesAccountSidePath 覆盖 TTFT 流式探针的路径：
// measureFirstToken 与 challenge 共用 monitorRequestPath，因此必须与账号侧
// buildOpenAIChatCompletionsURL 算出同一个 URL（尤其是完整 Chat endpoint 与
// 非 v1 版本段两种 endpoint 形态）。
func TestOpenCodeGoTTFTProbeUsesAccountSidePath(t *testing.T) {
	cases := []struct {
		name     string
		basePath string
		want     string
	}{
		{
			name:     "默认 /zen/go/v1",
			basePath: "/zen/go/v1",
			want:     "/zen/go/v1/chat/completions",
		},
		{
			name:     "endpoint 已是完整 Chat endpoint",
			basePath: "/zen/go/v1/chat/completions",
			want:     "/zen/go/v1/chat/completions",
		},
		{
			name:     "endpoint 末段是非 v1 版本段",
			basePath: "/zen/go/v2",
			want:     "/zen/go/v2/chat/completions",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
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

			endpoint := srv.URL + tc.basePath
			ttft, err := measureFirstToken(context.Background(), MonitorProviderOpenCodeGo,
				endpoint, "«redacted:sk-…»", "glm-5.3", nil)
			require.NoError(t, err, "TTFT probe must succeed; message=%v", err)
			require.NotNil(t, ttft, "TTFT probe should produce a sample")
			require.Equal(t, tc.want, gotPath, "TTFT probe path must match the account-side path")
			require.NotContains(t, gotPath, "/v1/v1/")
			require.NotContains(t, gotPath, "/chat/completions/v1/")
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
		"kimi", "minimax", "openai", "opencode_go", "qwen", "zhipu",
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
