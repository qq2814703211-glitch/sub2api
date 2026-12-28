//go:build unit

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestGetPublicSettingsCustomHeaderButtons(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const key = service.SettingKeyCustomHeaderButtons
	const stored = `[{"id":"info","text":"Info","icon":"telegram","action":"dialog","title":"Information","content_format":"html","content":"</script><img src='/media/qr.png' alt='QR'>","private":"remove"}]`
	const expected = `[{"id":"info","text":"Info","icon":"telegram","action":"dialog","url":"","title":"Information","content_format":"html","content":"</script><img src='/media/qr.png' alt='QR'>"}]`
	const withIcon = `[{"id":"help","text":"Help","icon":"qq","icon_url":"/api/v1/announcements/images/0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef.png","action":"link","url":"/help","title":"","content":"","content_format":"markdown"}]`
	const unsafeIcon = `[{"id":"info","text":"Info","icon":"telegram","icon_url":"//elsewhere.test/info.png","action":"dialog","title":"Information","content_format":"html","content":"</script><img src='/media/qr.png' alt='QR'>"}]`
	tests := []struct {
		name string
		data map[string]string
		want string
	}{
		{"old database", nil, `[]`},
		{"null", map[string]string{key: `null`}, `[]`},
		{"malformed", map[string]string{key: `{broken`}, `[]`},
		{"unsafe stored link", map[string]string{key: `[{"id":"bad","text":"Bad","action":"link","url":"javascript:void(0)"}]`}, `[]`},
		{"valid", map[string]string{key: stored}, expected},
		{"custom icon", map[string]string{key: withIcon}, withIcon},
		{"unsafe stored icon", map[string]string{key: unsafeIcon}, expected},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := service.NewSettingService(&settingHandlerPublicRepoStub{values: tt.data}, &config.Config{})
			h := NewSettingHandler(svc, "test-version")
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/settings/public", nil)
			h.GetPublicSettings(c)
			require.Equal(t, http.StatusOK, rec.Code)

			var envelope struct {
				Data map[string]json.RawMessage `json:"data"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &envelope))
			require.JSONEq(t, tt.want, string(envelope.Data[key]))

			payload, err := svc.GetPublicSettingsForInjection(context.Background())
			require.NoError(t, err)
			injectionJSON, err := json.Marshal(payload)
			require.NoError(t, err)
			var injection map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(injectionJSON, &injection))
			require.JSONEq(t, tt.want, string(injection[key]))
			require.NotContains(t, string(injectionJSON), "</script>")
			if tt.name == "valid" {
				require.Contains(t, string(injection[key]), `\u003c/script\u003e`)
			}
		})
	}
}
