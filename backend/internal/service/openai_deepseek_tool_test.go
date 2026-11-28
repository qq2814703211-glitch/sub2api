package service

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type deepSeekToolHTTP struct {
	HTTPUpstream
	roundTrip func(*http.Request, string, int64, int) (*http.Response, error)
}

func (h deepSeekToolHTTP) Do(r *http.Request, proxy string, id int64, concurrency int) (*http.Response, error) {
	return h.roundTrip(r, proxy, id, concurrency)
}

func TestForwardDeepSeekToolNative(t *testing.T) {
	for _, tc := range []struct {
		tool, requestType, body, replyType, reply string
		units                                     int
	}{
		{"search", "application/json", `{"query":"needle"}`, "application/json", `{"results":[{"title":"item"}]}`, 1},
		{"fetch", "application/json", `{"url":"https://example.org/"}`, "application/json", `{"content":"body"}`, 1},
		{"ocr", "multipart/form-data; boundary=fixture", "--fixture\r\n\x00\xff", "application/json", "\n\n" + `{"page_count":3,"pages":[]}`, 3},
		{"asr", "multipart/form-data; boundary=fixture", "--fixture\r\n\x00\xff", "application/json", `{"text":"heard","duration_ms":3000.1}`, 4},
		{"tts", "application/json", `{"text":"好A🙂𠀀"}`, "audio/pcm", "\x00\xffaudio", 6},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/account/v1/tools/"+tc.tool, r.URL.Path)
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, "Bearer unit-test-key", r.Header.Get("Authorization"))
				assert.Empty(t, r.Header.Get("Cookie"))
				assert.Equal(t, tc.requestType, r.Header.Get("Content-Type"))
				payload, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				assert.Equal(t, tc.body, string(payload))
				w.Header().Set("Content-Type", tc.replyType)
				w.Header().Set("X-Request-Id", "fixture-id")
				w.Header().Set("Set-Cookie", "private=1")
				_, _ = io.WriteString(w, tc.reply)
			}))
			defer upstream.Close()
			svc := &OpenAIGatewayService{httpUpstream: deepSeekToolHTTP{roundTrip: func(r *http.Request, proxy string, id int64, concurrency int) (*http.Response, error) {
				wantProfile := HTTPUpstreamProfileDefault
				if tc.tool == "ocr" || tc.tool == "asr" || tc.tool == "tts" {
					wantProfile = HTTPUpstreamProfileDeepSeekMedia
				}
				assert.Equal(t, wantProfile, HTTPUpstreamProfileFromContext(r.Context()))
				assert.EqualValues(t, 73, id)
				assert.Equal(t, 3, concurrency)
				return upstream.Client().Do(r)
			}}}
			a := deepSeekToolAccount(upstream.URL + "/account/v1/")
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/irrelevant?caller=query", nil)
			c.Request.Header.Set("Content-Type", tc.requestType)
			c.Request.Header.Set("Cookie", "caller=1")
			c.Request.Header.Set("Authorization", "Bearer caller")
			got, err := svc.ForwardDeepSeekTool(t.Context(), c, a, tc.tool, []byte(tc.body))
			require.NoError(t, err)
			require.NotNil(t, got)
			require.Equal(t, tc.units, got.DeepSeekToolUnits)
			require.Equal(t, "deepseek-tools-"+tc.tool, got.Model)
			require.Equal(t, "fixture-id", got.RequestID)
			require.Equal(t, tc.reply, rec.Body.String())
			require.Equal(t, tc.replyType, rec.Header().Get("Content-Type"))
			require.Empty(t, rec.Header().Get("Set-Cookie"))
			require.Equal(t, "fixture-id", rec.Header().Get("X-Request-Id"))
		})
	}
}
