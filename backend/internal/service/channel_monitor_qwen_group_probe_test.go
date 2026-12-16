//go:build unit

package service

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCallProvider_QwenMergePreservesChallenge(t *testing.T) {
	swapMonitorHTTPClient(t)
	const model = "qwen-plus"
	const prompt = "Reply with only 7."
	const chatResponse = `{"choices":[{"message":{"content":"7"}}]}`
	const anthropicResponse = `{"content":[{"type":"text","text":"7"}]}`
	for _, tc := range []struct{ base, path, response string }{
		{"/compatible-mode/v1", "/compatible-mode/v1/chat/completions", chatResponse},
		{"/apps/anthropic", "/apps/anthropic/v1/messages", anthropicResponse},
		{"/apps/anthropic/v1", "/apps/anthropic/v1/messages", anthropicResponse},
	} {
		t.Run(tc.base, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, tc.path, r.URL.Path)
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				assert.Equal(t, model, body["model"])
				assert.Equal(t, []any{map[string]any{"role": "user", "content": prompt}}, body["messages"])
				assert.Equal(t, 0.25, body["temperature"])
				assert.Equal(t, false, body["stream"], "challenge explicitly disables streaming")
				if body["stream"] == true {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprint(w, "data: {}\n\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, tc.response)
			}))
			t.Cleanup(srv.Close)
			opts := &CheckOptions{
				BodyOverrideMode: MonitorBodyOverrideModeMerge,
				BodyOverride: map[string]any{
					"model":       "different-model",
					"messages":    []any{},
					"stream":      true,
					"temperature": 0.25,
				},
			}
			text, _, status, err := callProvider(t.Context(), MonitorProviderQwen, srv.URL+tc.base, "fixture", model, prompt, opts)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, status)
			require.Equal(t, "7", text, "the challenge must receive a non-streaming response")
		})
	}
}

func TestChannelMonitorQwenEndpoints(t *testing.T) {
	require.NoError(t, validateTemplateCreateParams(ChannelMonitorRequestTemplateCreateParams{Name: "Qwen", Provider: "qwen", BodyOverrideMode: "off"}))
	require.NoError(t, validateProvider("qwen"))
	require.NoError(t, validateCheckMode("qwen", "probe"))
	require.True(t, providerSupportsProbe("qwen"))
	for _, tc := range []struct{ base, want string }{
		{"dashscope.aliyuncs.com/compatible-mode/v1", "dashscope.aliyuncs.com/compatible-mode/v1/chat/completions"},
		{"dashscope-intl.aliyuncs.com/compatible-mode/v1", "dashscope-intl.aliyuncs.com/compatible-mode/v1/chat/completions"},
		{"coding.dashscope.aliyuncs.com/v1", "coding.dashscope.aliyuncs.com/v1/chat/completions"},
		{"coding-intl.dashscope.aliyuncs.com/v1", "coding-intl.dashscope.aliyuncs.com/v1/chat/completions"},
		{"token-plan.cn-beijing.maas.aliyuncs.com", "token-plan.cn-beijing.maas.aliyuncs.com/compatible-mode/v1/chat/completions"},
		{"token-plan.ap-southeast-1.maas.aliyuncs.com", "token-plan.ap-southeast-1.maas.aliyuncs.com/compatible-mode/v1/chat/completions"},
	} {
		provider, base := monitorProbeTarget("qwen", "https://"+tc.base)
		adapter := providerAdapters[provider]
		require.Equal(t, "https://"+tc.want, joinURL(base, monitorRequestPath(provider, base, adapter, "qwen-plus")))
	}
}

func TestChannelMonitorV3PlatformProbeProtocols(t *testing.T) {
	for _, tc := range []struct {
		platform, model, path, header, wire string
		systemOne                           bool
	}{
		{platform: PlatformQwen, model: "qwen-plus", path: "/v1/chat/completions", header: "Authorization", wire: `data: {"choices":[{"delta":{"content":"1"}}]}`},
		{platform: PlatformAnthropic, model: "claude-sonnet-4", path: "/v1/messages", header: "X-Api-Key", wire: `data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"1"}}`},
		{platform: PlatformGemini, model: "gemini-2.5-flash", path: "/v1beta/models/gemini-2.5-flash:streamGenerateContent?alt=sse", header: "X-Goog-Api-Key", wire: `data: {"candidates":[{"content":{"parts":[{"text":"1"}]}}]}`},
		{platform: PlatformAntigravity, model: "gemini-2.5-flash", path: "/antigravity/v1beta/models/gemini-2.5-flash:streamGenerateContent?alt=sse", header: "X-Goog-Api-Key", wire: `data: {"candidates":[{"content":{"parts":[{"text":"1"}]}}]}`},
		{platform: PlatformOpenAI, model: "gpt-4o-mini", path: "/v1/chat/completions", header: "Authorization", wire: `data: {"choices":[{"delta":{"content":"1"}}]}`},
		{platform: PlatformComposite, model: "gpt-4o-mini", path: "/v1/chat/completions", header: "Authorization", wire: `data: {"choices":[{"delta":{"content":"1"}}]}`},
		{platform: PlatformTypeSafe, model: "jev-latest", path: "/v1/systemone", header: "Authorization", wire: `{"model":"jev-latest","answers":{"probe":{"type":"noul","answer":true}},"usage":{"input_tokens":2}}`, systemOne: true},
		{platform: PlatformComposite, model: "jev-latest", path: "/v1/systemone", header: "Authorization", wire: `{"model":"jev-latest","answers":{"probe":{"type":"noul","answer":true}},"usage":{"input_tokens":2}}`, systemOne: true},
	} {
		t.Run(tc.platform+"/"+tc.model, func(t *testing.T) {
			endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, tc.path, r.URL.RequestURI())
				assert.Equal(t, ProbeUserAgent, r.UserAgent())
				wantAccept := "text/event-stream"
				if tc.systemOne {
					wantAccept = "application/json"
				}
				assert.Equal(t, wantAccept, r.Header.Get("Accept"))
				wantKey := "fixture"
				if tc.header == "Authorization" {
					wantKey = "Bearer " + wantKey
				}
				assert.Equal(t, wantKey, r.Header.Get(tc.header))
				var body map[string]any
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				if tc.platform == PlatformGemini || tc.platform == PlatformAntigravity {
					assert.NotNil(t, body["contents"])
				} else {
					assert.Equal(t, tc.model, body["model"])
				}
				if tc.systemOne {
					w.Header().Set("Content-Type", "application/json")
				} else {
					w.Header().Set("Content-Type", "text/event-stream")
				}
				_, _ = fmt.Fprint(w, tc.wire+"\n\n")
			}))
			defer endpoint.Close()
			prober := NewChannelMonitorV3Prober(nil)
			prober.BindGateway(endpoint.Listener.Addr().(*net.TCPAddr))
			latency, err := prober.ProbeGroup(t.Context(), ChannelMonitorV3ProbeCredential{Platform: tc.platform, Key: "fixture"}, tc.model)
			require.NoError(t, err)
			if tc.systemOne {
				require.Nil(t, latency)
			} else {
				require.NotNil(t, latency)
			}
		})
	}
}
