//go:build integration

package handler_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestGC320TC17 团队开关 teams_enabled：缺省开启；显式 false 时所有团队接口一致拒绝。
// 覆盖晓的「可开关、可删干净」要求，并验证开关状态经真实 settings 表读写生效。
func TestGC320TC17(t *testing.T) {
	f := newGC320TeamFixtureWithSettings(t)
	// 开关是全局设置：先清掉历史残留，结束时也恢复缺省（删除该行），
	// 避免污染同库其它用例（本机所有集成用例共用 GC320_TEAM_DATABASE_URL 指向的库）。
	require.NoError(t, f.deleteRawSetting("teams_enabled"))
	t.Cleanup(func() {
		_, _ = f.db.Exec(`DELETE FROM settings WHERE key = 'teams_enabled'`)
	})
	owner, _ := f.createUser("tc17_owner")
	require.NoError(t, f.setBalance(owner, "10.00000000"))

	// 缺省（未写 settings 行）→ 开启
	resp := f.do("POST", "/api/v1/teams", owner, map[string]any{"name": "TC17 Team"})
	require.Equal(t, 200, resp.HTTPStatus, "default(absent) must be enabled: message=%s", resp.Message)
	teamID := gc320TeamID(t, resp)
	defer f.cleanupTeam(teamID)

	// 显式关闭 → 用户面接口全部 403 TEAMS_DISABLED
	require.NoError(t, f.setRawSetting("teams_enabled", "false"))
	f.reloadSettings()

	blocked := f.do("POST", "/api/v1/teams", owner, map[string]any{"name": "TC17 Blocked"})
	require.Equal(t, 403, blocked.HTTPStatus, "message=%s", blocked.Message)
	require.Equal(t, "TEAMS_DISABLED", blocked.Reason)

	blockedList := f.do("GET", "/api/v1/teams", owner, nil)
	require.Equal(t, 403, blockedList.HTTPStatus)
	require.Equal(t, "TEAMS_DISABLED", blockedList.Reason)

	blockedDeposit := f.do("POST", fmt.Sprintf("/api/v1/teams/%d/wallet/deposit", teamID), owner,
		map[string]any{"amount": 1, "ref_id": "tc17-dep"})
	require.Equal(t, 403, blockedDeposit.HTTPStatus)
	require.Equal(t, "TEAMS_DISABLED", blockedDeposit.Reason)

	blockedKey := f.do("POST", fmt.Sprintf("/api/v1/teams/%d/api-keys", teamID), owner, map[string]any{"name": "k"})
	require.Equal(t, 403, blockedKey.HTTPStatus)
	require.Equal(t, "TEAMS_DISABLED", blockedKey.Reason)

	// 重新开启 → 恢复
	require.NoError(t, f.setRawSetting("teams_enabled", "true"))
	f.reloadSettings()
	require.Equal(t, 200, f.do("GET", "/api/v1/teams", owner, nil).HTTPStatus)
}
