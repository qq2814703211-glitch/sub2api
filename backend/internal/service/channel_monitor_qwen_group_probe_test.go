//go:build unit

package service

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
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

type stubV3Encryptor struct{ prefix string }

func (s stubV3Encryptor) Encrypt(plain string) (string, error) { return s.prefix + plain, nil }
func (s stubV3Encryptor) Decrypt(cipher string) (string, error) {
	return strings.TrimPrefix(cipher, s.prefix), nil
}

func TestChannelMonitorV3QwenProbe(t *testing.T) {
	const model = "qwen-plus"
	const key = "fixture"
	repo := &channelMonitorV3RepoStub{}
	svc := NewChannelMonitorV3Service(repo)
	cfg := defaultTestV3Config()
	cfg.Groups = []ChannelMonitorV3Group{{GroupID: 41, Enabled: true, ProbeEnabled: true, Probe: ChannelMonitorV3Probe{Endpoint: "https://203.0.113.20/compatible-mode/v1", Provider: "qwen", PrimaryModel: model, IntervalSeconds: 120}}}
	_, err := svc.UpdateConfig(t.Context(), *cfg, 1, 9)
	require.NoError(t, err)
	got, err := svc.GetConfig(t.Context())
	require.NoError(t, err)
	require.Empty(t, got.Groups[0].Probe.Provider)
	require.Equal(t, model, got.Groups[0].Probe.PrimaryModel)
	prober := NewChannelMonitorV3Prober(stubV3Encryptor{prefix: "enc:"})
	swapMonitorHTTPClient(t)
	for _, tc := range []struct {
		base, path string
		anthropic  bool
	}{{"/compatible-mode/v1", "/compatible-mode/v1/chat/completions", false}, {"/apps/anthropic", "/apps/anthropic/v1/messages", true}} {
		t.Run(tc.base, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if json.NewDecoder(r.Body).Decode(&body) != nil || body["model"] != model || body["messages"] == nil || r.URL.Path != tc.path {
					t.Error("unexpected probe model, body or path")
					w.WriteHeader(400)
					return
				}
				if tc.anthropic {
					if r.Header.Get("X-Api-Key") != key || r.Header.Get("Anthropic-Version") == "" {
						t.Error("incorrect Anthropic headers")
					}
				} else if r.Header.Get("Authorization") != "Bearer "+key {
					t.Error("incorrect chat authorization")
				}
				if isProbeRequest(r) {
					assert.Equal(t, true, body["stream"], "the TTFT request must stream")
					if tc.anthropic {
						w.Header().Set("Content-Type", "text/event-stream")
						fmt.Fprint(w, `data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"1"}}`+"\n\n")
					} else {
						writeProbeSSE(w)
					}
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if tc.anthropic {
					fmt.Fprintf(w, `{"content":[{"type":"thinking"},{"type":"text","text":%q}]}`, answerFromOpenAIRequest(body))
				} else {
					fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}]}`, answerFromOpenAIRequest(body))
				}
			}))
			defer srv.Close()
			probe := got.Groups[0].Probe
			probe.Provider = MonitorProviderQwen
			probe.Endpoint = srv.URL + tc.base
			probe.APIKeyEncrypted = key
			samples := prober.ProbeGroup(t.Context(), probe, 41, []string{model})
			require.Len(t, samples, 1)
			require.True(t, samples[0].Success)
			require.NotNil(t, samples[0].TTFTMs)
		})
	}
}
