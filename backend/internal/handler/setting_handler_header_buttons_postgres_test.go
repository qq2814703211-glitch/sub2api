//go:build integration

package handler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestCustomHeaderButtonsPostgresReadback(t *testing.T) {
	requireGC320TrafficDB(t)
	h := gc320SettingRouter(t, gc320DB)
	const key = service.SettingKeyCustomHeaderButtons
	_, err := h.db.Exec(`DELETE FROM settings WHERE key=$1`, key)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := h.db.Exec(`DELETE FROM settings WHERE key=$1`, key)
		require.NoError(t, err)
	})

	assertResponse := func(method, path, bearer, body, want string) {
		t.Helper()
		status, response := gc320SettingDo(t, h, method, path, bearer, body)
		require.Equal(t, http.StatusOK, status, "%s %s: %s", method, path, response)
		var envelope struct {
			Data map[string]json.RawMessage `json:"data"`
		}
		require.NoError(t, json.Unmarshal(response, &envelope))
		require.JSONEq(t, want, string(envelope.Data[key]))
	}
	assertReads := func(want string) {
		t.Helper()
		assertResponse(http.MethodGet, "/api/v1/admin/settings", h.adminToken, "", want)
		assertResponse(http.MethodGet, "/api/v1/settings/public", "", "", want)

		fresh := service.NewSettingService(repository.NewSettingRepository(gc320Ent), &config.Config{})
		payload, err := fresh.GetPublicSettingsForInjection(context.Background())
		require.NoError(t, err)
		buttonsJSON, err := json.Marshal(payload.(*service.PublicSettingsInjectionPayload).CustomHeaderButtons)
		require.NoError(t, err)
		require.JSONEq(t, want, string(buttonsJSON))
	}
	assertReads(`[]`)

	const buttons = `[{"id":"guide","text":"Guide","icon":"","action":"link","url":"/docs#guide","title":"","content":"","content_format":"markdown"},{"id":"group","text":"Group","icon":"qq","action":"dialog","url":"","title":"Join the group","content":"![QR](/uploads/qr.png)","content_format":"markdown"}]`
	assertResponse(http.MethodPut, "/api/v1/admin/settings", h.adminToken, `{"custom_header_buttons":`+buttons+`}`, buttons)
	assertResponse(http.MethodPut, "/api/v1/admin/settings", h.adminToken, `{"risk_control_enabled":true}`, buttons)
	var stored string
	require.NoError(t, h.db.QueryRow(`SELECT value FROM settings WHERE key=$1`, key).Scan(&stored))
	require.JSONEq(t, buttons, stored)
	assertReads(buttons)

	assertResponse(http.MethodPut, "/api/v1/admin/settings", h.adminToken, `{"custom_header_buttons":[]}`, `[]`)
	require.NoError(t, h.db.QueryRow(`SELECT value FROM settings WHERE key=$1`, key).Scan(&stored))
	require.Equal(t, `[]`, stored)
	assertReads(`[]`)
}
