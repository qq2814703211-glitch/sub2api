//go:build unit

package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestUpdateSettingsCustomHeaderButtons(t *testing.T) {
	h, repo := newStepUpSwitchTestHandler(t, map[string]string{})
	ctx := context.Background()
	const key = service.SettingKeyCustomHeaderButtons

	getAdminSettings := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/admin/settings", nil)
		h.GetSettings(c)
		return rec
	}
	assertButtons := func(rec *httptest.ResponseRecorder, want string) {
		t.Helper()
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var envelope struct {
			Data map[string]json.RawMessage `json:"data"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &envelope))
		require.JSONEq(t, want, string(envelope.Data[key]))
	}
	assertButtons(getAdminSettings(), `[]`)

	const submitted = `[{"id":"support","text":" 支持 ","icon":"wechat","action":"dialog","url":"/old","title":" 联系客服 ","content":"<img src='/media/qr.png' alt='QR'>","content_format":"html","private":true},{"id":"docs","text":"Docs","icon":"","action":"link","url":" /docs?q=1#quickstart ","title":"old","content":"old"}]`
	const expected = `[{"id":"support","text":"支持","icon":"wechat","action":"dialog","url":"","title":"联系客服","content":"<img src='/media/qr.png' alt='QR'>","content_format":"html"},{"id":"docs","text":"Docs","icon":"","action":"link","url":"/docs?q=1#quickstart","title":"","content":"","content_format":"markdown"}]`
	var invalidations int
	h.settingService.SetOnUpdateCallback(func() { invalidations++ })
	assertButtons(doUpdateSettings(t, h, map[string]any{key: json.RawMessage(submitted)}, nil), expected)
	require.Equal(t, 1, invalidations)
	require.JSONEq(t, expected, repo.values[key])
	assertButtons(getAdminSettings(), expected)

	assertButtons(doUpdateSettings(t, h, map[string]any{"site_name": "Example"}, nil), expected)
	require.NotContains(t, repo.lastUpdates, key)
	assertButtons(doUpdateSettings(t, h, map[string]any{key: nil}, nil), expected)
	require.NotContains(t, repo.lastUpdates, key)

	writeCount := invalidations
	invalid := doUpdateSettings(t, h, map[string]any{key: json.RawMessage(`[{"id":"bad","text":"Link","action":"link","url":"//elsewhere.test/"}]`), "site_name": "Should stay Example"}, nil)
	require.Equal(t, http.StatusBadRequest, invalid.Code, invalid.Body.String())
	require.Contains(t, invalid.Body.String(), "INVALID_CUSTOM_HEADER_BUTTONS")
	require.Equal(t, "Example", repo.values[service.SettingKeySiteName])
	require.Equal(t, writeCount, invalidations)

	assertButtons(doUpdateSettings(t, h, map[string]any{key: json.RawMessage(`[]`)}, nil), `[]`)
	require.Equal(t, writeCount+1, invalidations)
	require.Equal(t, `[]`, repo.values[key])
	payload, err := h.settingService.GetPublicSettingsForInjection(ctx)
	require.NoError(t, err)
	require.Equal(t, []service.CustomHeaderButton{}, payload.(*service.PublicSettingsInjectionPayload).CustomHeaderButtons)
}
