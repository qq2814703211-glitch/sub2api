package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func deepSeekToolAccount(base string) *Account {
	return &Account{ID: 73, Concurrency: 3, Platform: PlatformDeepseek, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "unit-test-key", "base_url": base}}
}
func deepSeekToolContext() (*gin.Context, *httptest.ResponseRecorder) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/client", nil)
	return c, rec
}
func deepSeekToolService(t *testing.T, handler http.HandlerFunc) (*OpenAIGatewayService, *Account) {
	t.Helper()
	up := httptest.NewTLSServer(handler)
	t.Cleanup(up.Close)
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: deepSeekToolHTTP{roundTrip: func(r *http.Request, _ string, _ int64, _ int) (*http.Response, error) { return up.Client().Do(r) }}}
	return svc, deepSeekToolAccount(up.URL)
}

func TestForwardDeepSeekToolNoCharge(t *testing.T) {
	for _, tc := range []struct {
		name, tool string
		status     int
		ct, reply  string
		want       int
	}{
		{"no hits", "search", 200, "application/json", `{"results":[]}`, 200},
		{"no entries", "search", 200, "application/json", `{"results":[null,{}]}`, 200},
		{"no content", "fetch", 200, "application/json", `{"content":"  "}`, 200},
		{"no pages", "ocr", 200, "application/json", `{"page_count":0}`, 200},
		{"fractional pages", "ocr", 200, "application/json", `{"page_count":1.5}`, 200},
		{"past int range", "ocr", 200, "application/json", `{"page_count":9223372036854775808}`, 200},
		{"missing duration", "asr", 200, "application/json", `{"text":"recognized"}`, 200},
		{"no transcription", "asr", 200, "application/json", `{"text":"  ","duration_ms":1000}`, 200},
		{"negative duration", "asr", 200, "application/json", `{"text":"hi","duration_ms":-1}`, 200},
		{"invalid duration", "asr", 200, "application/json", `{"text":"hi","duration_ms":"800"}`, 200},
		{"no audio", "tts", 200, "audio/mpeg", "", 200},
		{"json not audio", "tts", 200, "application/json", `{"error":"private-debug"}`, 502},
		{"invalid response", "fetch", 200, "application/json", `private-debug`, 502},
		{"error alongside results", "search", 200, "application/json", `{"results":[1],"error":"private-debug"}`, 502},
		{"error after keepalive", "ocr", 200, "application/json", "\n" + `{"page_count":5,"error":"private-debug"}`, 200},
		{"accepted not completed", "asr", 202, "application/json", `{"id":"processing"}`, 202},
		{"redirect", "fetch", 307, "text/html", "private-debug", 502},
		{"bad payload", "asr", 400, "text/html", "private-debug", 400},
		{"denied", "ocr", 403, "application/json", `{"message":"private-debug"}`, 403},
		{"quota", "tts", 429, "text/plain", "private-debug", 429},
		{"upstream failure", "search", 500, "text/plain", "private-debug", 500},
		{"unavailable", "fetch", 503, "application/json", `{"content":"private-debug"}`, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, a := deepSeekToolService(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.ct)
				w.Header().Set("X-Debug", "private-debug")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.reply)
			})
			c, rec := deepSeekToolContext()
			got, err := svc.ForwardDeepSeekTool(t.Context(), c, a, tc.tool, []byte(`{"text":"should not bill"}`))
			require.NoError(t, err)
			require.Nil(t, got)
			require.Equal(t, tc.want, rec.Code)
			require.Empty(t, rec.Header().Get("X-Debug"))
			require.NotContains(t, rec.Body.String(), "private-debug")
			require.NotContains(t, c.GetString(OpsUpstreamErrorDetailKey), "private-debug")
			if tc.status == 202 {
				require.JSONEq(t, tc.reply, rec.Body.String())
			}
		})
	}
}

func TestForwardDeepSeekToolRejectsBeforeDial(t *testing.T) {
	for _, tc := range []struct {
		name, tool string
		modify     func(*Account)
	}{
		{"wrong platform", "search", func(a *Account) { a.Platform = PlatformOpenAI }},
		{"wrong account type", "tts", func(a *Account) { a.Type = AccountTypeOAuth }},
		{"upstream account type", "ocr", func(a *Account) { a.Type = AccountTypeUpstream }},
		{"missing key", "fetch", func(a *Account) { delete(a.Credentials, "api_key") }},
		{"unsupported tool", "../chat/completions", func(*Account) {}},
		{"bad account URL", "asr", func(a *Account) { a.Credentials["base_url"] = "file:///private-debug" }},
		{"embedded password", "search", func(a *Account) { a.Credentials["base_url"] = "https://user:private-debug@example.org" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &OpenAIGatewayService{httpUpstream: deepSeekToolHTTP{roundTrip: func(*http.Request, string, int64, int) (*http.Response, error) {
				t.Fatal("unexpected dial")
				return nil, nil
			}}}
			a := deepSeekToolAccount("https://example.org")
			tc.modify(a)
			c, _ := deepSeekToolContext()
			got, err := svc.ForwardDeepSeekTool(t.Context(), c, a, tc.tool, nil)
			require.Error(t, err)
			require.NotContains(t, err.Error(), "private-debug")
			require.Nil(t, got)
		})
	}
}

func TestForwardDeepSeekToolStreamsBeforeCompletion(t *testing.T) {
	for _, tc := range []struct {
		tool, media, first, last string
		units                    int
	}{{"ocr", "application/json", " \r\n", `{"page_count":2}`, 2}, {"tts", "audio/wav", "RIFF", "bytes", 1}} {
		t.Run(tc.tool, func(t *testing.T) {
			release := make(chan struct{})
			svc, a := deepSeekToolService(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.media)
				_, _ = io.WriteString(w, tc.first)
				w.(http.Flusher).Flush()
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				_, _ = io.WriteString(w, tc.last)
			})
			type outcome struct {
				res *OpenAIForwardResult
				err error
			}
			done := make(chan outcome, 1)
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				c, _ := gin.CreateTestContext(w)
				c.Request = r
				res, err := svc.ForwardDeepSeekTool(r.Context(), c, a, tc.tool, []byte(`{"text":"x"}`))
				done <- outcome{res, err}
			}))
			t.Cleanup(gateway.Close)
			released := false
			defer func() {
				if !released {
					close(release)
				}
			}()
			cli := &http.Client{Timeout: 4 * time.Second}
			resp, err := cli.Get(gateway.URL)
			require.NoError(t, err)
			defer resp.Body.Close()
			first := make([]byte, len(tc.first))
			_, err = io.ReadFull(resp.Body, first)
			require.NoError(t, err)
			require.Equal(t, tc.first, string(first))
			select {
			case <-done:
				t.Fatal("returned before upstream EOF")
			default:
			}
			close(release)
			released = true
			last, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, tc.last, string(last))
			out := <-done
			require.NoError(t, out.err)
			require.NotNil(t, out.res)
			require.Equal(t, tc.units, out.res.DeepSeekToolUnits)
		})
	}
}

func TestForwardDeepSeekToolOCRDeadlineAndAccountTransport(t *testing.T) {
	for _, short := range []bool{false, true} {
		ctx := t.Context()
		maxTimeout := 180 * time.Second
		if short {
			var cancel context.CancelFunc
			maxTimeout = time.Second
			ctx, cancel = context.WithTimeout(ctx, maxTimeout)
			defer cancel()
		}
		svc := &OpenAIGatewayService{httpUpstream: deepSeekToolHTTP{roundTrip: func(r *http.Request, p string, id int64, concurrency int) (*http.Response, error) {
			deadline, ok := r.Context().Deadline()
			assert.True(t, ok)
			assert.InDelta(t, maxTimeout.Seconds(), time.Until(deadline).Seconds(), 0.5)
			assert.LessOrEqual(t, time.Until(deadline), maxTimeout)
			assert.True(t, HTTPUpstreamRedirectsDisabled(r.Context()))
			assert.Equal(t, "http://proxy.test:8080", p)
			assert.EqualValues(t, 73, id)
			assert.Equal(t, 3, concurrency)
			return nil, errors.New("private-debug dial failure")
		}}}
		a := deepSeekToolAccount("https://example.org")
		a.Proxy = &Proxy{ID: 1, Protocol: "http", Host: "proxy.test", Port: 8080}
		a.ProxyID = &a.Proxy.ID
		c, _ := deepSeekToolContext()
		got, err := svc.ForwardDeepSeekTool(ctx, c, a, "ocr", nil)
		require.Nil(t, got)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "private-debug")
	}
}

func TestForwardDeepSeekToolInterruptedAudio(t *testing.T) {
	svc, a := deepSeekToolService(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Header().Set("Content-Length", "200")
		_, _ = io.WriteString(w, "partial")
	})
	c, _ := deepSeekToolContext()
	got, err := svc.ForwardDeepSeekTool(t.Context(), c, a, "tts", []byte(`{"text":"x"}`))
	require.Error(t, err)
	require.Nil(t, got)
}

func TestForwardDeepSeekToolCanceledStreamIsNotSettled(t *testing.T) {
	for _, tool := range []string{"ocr", "tts"} {
		t.Run(tool, func(t *testing.T) {
			started := make(chan struct{})
			closed := make(chan struct{})
			svc, a := deepSeekToolService(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if tool == "ocr" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, "\n")
				} else {
					w.Header().Set("Content-Type", "audio/pcm")
					_, _ = io.WriteString(w, "audio")
				}
				w.(http.Flusher).Flush()
				close(started)
				<-r.Context().Done()
				close(closed)
			})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan *OpenAIForwardResult, 1)
			go func() {
				c, _ := deepSeekToolContext()
				res, _ := svc.ForwardDeepSeekTool(ctx, c, a, tool, []byte(`{"text":"paid"}`))
				done <- res
			}()
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("upstream never started")
			}
			cancel()
			select {
			case res := <-done:
				require.Nil(t, res)
			case <-time.After(3 * time.Second):
				t.Fatal("forwarding did not stop")
			}
			select {
			case <-closed:
			case <-time.After(3 * time.Second):
				t.Fatal("upstream was not canceled")
			}
		})
	}
}

func TestForwardDeepSeekToolBoundedJSON(t *testing.T) {
	for _, tool := range []string{"search", "ocr"} {
		t.Run(tool, func(t *testing.T) {
			svc, a := deepSeekToolService(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"results":[1],"page_count":1,"data":"`+strings.Repeat("private-debug", 30)+`"}`)
			})
			svc.cfg.Gateway.UpstreamResponseReadMaxBytes = 64
			c, rec := deepSeekToolContext()
			got, err := svc.ForwardDeepSeekTool(t.Context(), c, a, tool, nil)
			require.NoError(t, err)
			require.Nil(t, got)
			require.Equal(t, 502, rec.Code)
			require.NotContains(t, rec.Body.String(), "private-debug")
		})
	}
}
