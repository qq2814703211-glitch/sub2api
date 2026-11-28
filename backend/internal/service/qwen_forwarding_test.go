//go:build unit

package service

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// Exercise a real HTTP exchange without allowing a routing regression to dial Alibaba.
type qwenLoopbackUpstream struct{ server *httptest.Server }

func (u qwenLoopbackUpstream) Do(r *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	if r.URL.Scheme != "http" || r.URL.Host != u.server.Listener.Addr().String() {
		return nil, fmt.Errorf("unexpected upstream: %s", r.URL)
	}
	return u.server.Client().Transport.RoundTrip(r)
}

func (u qwenLoopbackUpstream) DoWithTLS(r *http.Request, p string, id int64, n int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(r, p, id, n)
}

func TestQwenForwardingHTTP(t *testing.T) {
	const (
		chatPath       = "/compatible-mode/v1/chat/completions"
		anthropicPath  = "/apps/anthropic/v1/messages"
		messages       = `"messages":[{"role":"user","content":"ping"}]`
		chatReply      = `{"id":"chatcmpl-qwen","object":"chat.completion","model":"qwen3.6-plus","choices":[{"index":0,"message":{"role":"assistant","content":"pong"},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`
		anthropicReply = `{"id":"msg_qwen","type":"message","role":"assistant","model":"qwen3.6-plus","content":[{"type":"text","text":"pong"}],"stop_reason":"end_turn","usage":{"input_tokens":7,"output_tokens":3}}`
		key            = "qwen-test-only"
	)
	for _, tc := range []struct{ name, ingress, path, payload, reply, textPath string }{
		{"chat", "/v1/chat/completions", chatPath, messages, chatReply, "choices.0.message.content"},
		{"native_anthropic", "/v1/messages", anthropicPath, `"max_tokens":32,` + messages, anthropicReply, "content.0.text"},
		{"responses_via_chat", "/v1/responses", chatPath, `"input":"ping"`, chatReply, "output.0.content.0.text"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, tc.path, r.URL.Path)
				b, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				assert.JSONEq(t, `{"role":"user","content":"ping"}`, gjson.GetBytes(b, "messages.0").Raw)
				assert.Equal(t, "qwen3.6-plus", gjson.GetBytes(b, "model").String())
				assert.False(t, gjson.GetBytes(b, "input").Exists())
				if tc.path == anthropicPath {
					assert.Equal(t, key, r.Header.Get("X-Api-Key"))
					assert.Empty(t, r.Header.Get("Authorization"))
					assert.Equal(t, "2023-06-01", r.Header.Get("Anthropic-Version"))
					assert.Equal(t, int64(32), gjson.GetBytes(b, "max_tokens").Int())
				} else {
					assert.Equal(t, "Bearer "+key, r.Header.Get("Authorization"))
					assert.Empty(t, r.Header.Get("X-Api-Key"))
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.reply)
			}))
			defer server.Close()
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: qwenLoopbackUpstream{server}}
			a := adaptiveProtocolTestAccount(PlatformQwen, map[string]any{
				APIProtocolChatCompletions: server.URL + "/compatible-mode/v1",
				APIProtocolAnthropic:       server.URL + "/apps/anthropic",
			})
			a.Credentials["api_key"] = key
			a.Credentials["account_mode"] = "payg_cn"
			body := []byte(`{"model":"qwen3.6-plus","stream":false,` + tc.payload + `}`)
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, tc.ingress, bytes.NewReader(body))
			c.Request.Header.Set("Content-Type", "application/json")
			var result *OpenAIForwardResult
			var err error
			switch tc.ingress {
			case "/v1/chat/completions":
				result, err = svc.ForwardAsChatCompletions(t.Context(), c, a, body, "", "")
			case "/v1/messages":
				result, err = svc.ForwardAsAnthropic(t.Context(), c, a, body, "", "")
			case "/v1/responses":
				result, err = svc.Forward(t.Context(), c, a, body)
			}
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, "pong", gjson.GetBytes(rec.Body.Bytes(), tc.textPath).String())
			require.Equal(t, 7, result.Usage.InputTokens)
			require.Equal(t, 3, result.Usage.OutputTokens)
		})
	}
}

func TestQwenForwardingBillingCandidates(t *testing.T) {
	const claude = "claude-sonnet-4-5"
	account := &Account{Platform: PlatformQwen, Type: AccountTypeAPIKey}
	group := &Group{ID: 1, Platform: PlatformQwen}
	svc := &OpenAIGatewayService{resolver: NewModelPricingResolver(nil, newTestBillingService())}
	filter := func(models ...string) []string {
		return svc.filterCNProviderBillingModelCandidates(t.Context(), account, &APIKey{Group: group}, models)
	}
	require.Empty(t, filter(claude))
	require.Equal(t, []string{"qwen3.6-plus", "qwen-turbo"}, filter("qwen3.6-plus", claude, "qwen-turbo"))
	group.ModelPricing = []ChannelModelPricing{{Platform: PlatformQwen, Models: []string{claude}, InputPrice: float64Ptr(1e-6)}}
	require.Equal(t, []string{claude, "qwen3.6-plus"}, filter(claude, "qwen3.6-plus"))
}
