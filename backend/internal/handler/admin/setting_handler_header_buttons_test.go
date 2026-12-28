//go:build unit

package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/announcementimage"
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

func TestUpdateSettingsCustomHeaderButtonIcon(t *testing.T) {
	h, repo := newStepUpSwitchTestHandler(t, map[string]string{})
	dataDir := t.TempDir()
	t.Setenv("DATA_DIR", dataDir)
	store := announcementimage.NewStore("")
	var picture bytes.Buffer
	require.NoError(t, png.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 2, 2))))
	imageName, err := store.Save(".png", picture.Bytes())
	require.NoError(t, err)
	iconURL := announcementimage.URLPrefix + imageName
	button := service.CustomHeaderButton{
		ID: "help", Text: "Help", Icon: "wechat", IconURL: iconURL, Action: "link", URL: "/help", ContentFormat: "markdown",
	}
	const key = service.SettingKeyCustomHeaderButtons
	save := func(buttons ...service.CustomHeaderButton) *httptest.ResponseRecorder {
		return doUpdateSettings(t, h, map[string]any{key: buttons}, nil)
	}
	first := save(button)
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	require.Contains(t, first.Body.String(), iconURL)
	var stored []service.CustomHeaderButton
	require.NoError(t, json.Unmarshal([]byte(repo.values[key]), &stored))
	require.Equal(t, []service.CustomHeaderButton{button}, stored)

	validJSON := repo.values[key]
	alias := strings.Repeat("1", 64) + ".png"
	require.NoError(t, os.Symlink(imageName, filepath.Join(dataDir, "announcement-images", alias)))
	for _, invalid := range []string{
		announcementimage.URLPrefix + strings.Repeat("0", 64) + ".png", // No file was uploaded.
		announcementimage.URLPrefix + alias,
		"https://example.test" + iconURL,
		"//example.test" + iconURL,
		"/uploads/other.png",
		iconURL + "?v=1",
		iconURL + "#preview",
		strings.Replace(iconURL, ".png", ".svg", 1),
		announcementimage.URLPrefix + "%2e%2e%2f" + imageName,
	} {
		changed := button
		changed.IconURL = invalid
		rec := save(changed)
		require.Equal(t, http.StatusBadRequest, rec.Code, "%s: %s", invalid, rec.Body.String())
		require.Contains(t, rec.Body.String(), "INVALID_CUSTOM_HEADER_BUTTONS")
		require.Equal(t, validJSON, repo.values[key])
	}
	// An unrelated partial settings write must work even if its image store is unavailable.
	t.Setenv("DATA_DIR", t.TempDir())
	unrelated := doUpdateSettings(t, h, map[string]any{"site_name": "New name"}, nil)
	require.Equal(t, http.StatusOK, unrelated.Code, unrelated.Body.String())
	require.Equal(t, validJSON, repo.values[key])
	t.Setenv("DATA_DIR", dataDir)

	button.IconURL = ""
	cleared := save(button)
	require.Equal(t, http.StatusOK, cleared.Code, cleared.Body.String())
	require.NotContains(t, repo.values[key], "icon_url")
	require.Contains(t, repo.values[key], `"icon":"wechat"`)
	file, err := store.Open(imageName)
	require.NoError(t, err) // Other buttons and announcements can still use this image.
	require.NoError(t, file.Close())
}
