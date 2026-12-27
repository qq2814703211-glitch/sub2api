//go:build unit

package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// gc320PublicSettingsTeamsEnabled 走真实 SettingHandler.GetPublicSettings 链路，
// 用与既有公开设置用例相同的 settings 仓储 stub 注入 teams_enabled 行，只断言 HTTP body。
func gc320PublicSettingsTeamsEnabled(t *testing.T, values map[string]string) bool {
	t.Helper()
	gin.SetMode(gin.TestMode)
	h := NewSettingHandler(
		service.NewSettingService(&settingHandlerPublicRepoStub{values: values}, &config.Config{}),
		"test-version",
	)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/settings/public", nil)

	h.GetPublicSettings(c)

	require.Equal(t, http.StatusOK, recorder.Code)

	var resp struct {
		Code int `json:"code"`
		Data struct {
			TeamsEnabled *bool `json:"teams_enabled"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &resp))
	require.Equal(t, 0, resp.Code)
	require.NotNil(t, resp.Data.TeamsEnabled,
		"GET /api/v1/settings/public 必须带 teams_enabled（缺字段会让前端与 embed 注入分叉）")
	return *resp.Data.TeamsEnabled
}

// TestGC320PublicSettings_TeamsEnabled 覆盖缺省 / 显式开 / 显式关三种落库状态，
// 语义与 service.GetPublicSettings 及团队业务守卫 ensureEnabled 的缺省开启一致。
func TestGC320PublicSettings_TeamsEnabled(t *testing.T) {
	require.True(t, gc320PublicSettingsTeamsEnabled(t, map[string]string{}),
		"settings 无 teams_enabled 行（缺省）时应为开启")

	require.True(t, gc320PublicSettingsTeamsEnabled(t, map[string]string{
		service.SettingKeyTeamsEnabled: "true",
	}), "显式 true 时应为开启")

	require.False(t, gc320PublicSettingsTeamsEnabled(t, map[string]string{
		service.SettingKeyTeamsEnabled: "false",
	}), "显式 false 时应为关闭")
}
