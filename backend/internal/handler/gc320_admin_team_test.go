//go:build integration

package handler_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

// GC320 管理端团队行为测试（TC11–TC12）。
// 覆盖：全量列表/搜索/状态过滤、读含已解散、改配置、启停、调账（写 admin_adjust 账本）、
// 成员管理（不能移除 owner）、用量/账本读取、解散、按用户查所属团队。

// TestGC320TC11 管理端团队总览与变更。
func TestGC320TC11(t *testing.T) {
	f := newGC320TeamFixture(t)
	owner, _ := f.createUser("tc11_owner")
	member, memberEmail := f.createUser("tc11_member")
	admin, _ := f.createUser("tc11_admin")

	require.NoError(t, f.setBalance(owner, "100.00000000"))
	resp := f.do(http.MethodPost, "/api/v1/teams", owner, map[string]any{"name": "TC11 Admin Team"})
	teamID := gc320TeamID(t, resp)
	defer f.cleanupTeam(teamID)

	inv := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/invitations", teamID), owner, map[string]any{
		"invite_type": "direct", "invitee_email": memberEmail, "role": "member",
	})
	require.Equal(t, http.StatusOK, inv.HTTPStatus, "message=%s", inv.Message)
	var invBody struct {
		Token string `json:"token"`
	}
	require.NoError(t, json.Unmarshal(inv.Data, &invBody))
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/teams/invitations/accept", member, map[string]any{"token": invBody.Token}).HTTPStatus)

	// 管理端列表：按名字搜索能命中
	list := f.do(http.MethodGet, "/api/v1/admin/teams?search=TC11%20Admin", admin, nil)
	require.Equal(t, http.StatusOK, list.HTTPStatus, "message=%s", list.Message)
	var listBody struct {
		Items []struct {
			ID     int64  `json:"id"`
			Name   string `json:"name"`
			Status string `json:"status"`
		} `json:"items"`
		Total int64 `json:"total"`
	}
	require.NoError(t, json.Unmarshal(list.Data, &listBody))
	require.GreaterOrEqual(t, listBody.Total, int64(1))
	found := false
	for _, it := range listBody.Items {
		if it.ID == teamID {
			found = true
			require.Equal(t, "active", it.Status)
		}
	}
	require.True(t, found, "admin list must include the created team")

	// 读详情
	get := f.do(http.MethodGet, fmt.Sprintf("/api/v1/admin/teams/%d", teamID), admin, nil)
	require.Equal(t, http.StatusOK, get.HTTPStatus, "message=%s", get.Message)

	// 改配置：名字 + max_api_keys
	upd := f.do(http.MethodPut, fmt.Sprintf("/api/v1/admin/teams/%d", teamID), admin, map[string]any{
		"name": "TC11 Admin Team Renamed", "max_api_keys": 7,
	})
	require.Equal(t, http.StatusOK, upd.HTTPStatus, "message=%s", upd.Message)
	var updBody struct {
		Name       string `json:"name"`
		MaxAPIKeys int    `json:"max_api_keys"`
	}
	require.NoError(t, json.Unmarshal(upd.Data, &updBody))
	require.Equal(t, "TC11 Admin Team Renamed", updBody.Name)
	require.Equal(t, 7, updBody.MaxAPIKeys)

	// 空名字被拒
	badName := f.do(http.MethodPut, fmt.Sprintf("/api/v1/admin/teams/%d", teamID), admin, map[string]any{"name": "   "})
	require.Equal(t, http.StatusBadRequest, badName.HTTPStatus, "message=%s", badName.Message)

	// 调账：+25 → 团队余额 25，账本 action=admin_adjust
	adj := f.do(http.MethodPost, fmt.Sprintf("/api/v1/admin/teams/%d/balance", teamID), admin, map[string]any{
		"amount": 25, "ref_id": "tc11-adj-1", "note": "goodwill credit",
	})
	require.Equal(t, http.StatusOK, adj.HTTPStatus, "message=%s", adj.Message)
	var adjBody struct {
		Action           string  `json:"action"`
		Amount           float64 `json:"amount"`
		TeamBalanceAfter float64 `json:"team_balance_after"`
		RefID            string  `json:"ref_id"`
	}
	require.NoError(t, json.Unmarshal(adj.Data, &adjBody))
	require.Equal(t, "admin_adjust", adjBody.Action)
	require.InDelta(t, 25, adjBody.Amount, 1e-9)
	require.InDelta(t, 25, adjBody.TeamBalanceAfter, 1e-9)
	require.InDelta(t, 25, f.userBalanceFloat(teamID, "team"), 1e-9)

	// 调账幂等：同 ref 同额不再加
	adjReplay := f.do(http.MethodPost, fmt.Sprintf("/api/v1/admin/teams/%d/balance", teamID), admin, map[string]any{
		"amount": 25, "ref_id": "tc11-adj-1", "note": "goodwill credit",
	})
	require.Equal(t, http.StatusOK, adjReplay.HTTPStatus, "message=%s", adjReplay.Message)
	require.InDelta(t, 25, f.userBalanceFloat(teamID, "team"), 1e-9, "admin adjust replay must not double credit")

	// 负向调账
	adjNeg := f.do(http.MethodPost, fmt.Sprintf("/api/v1/admin/teams/%d/balance", teamID), admin, map[string]any{
		"amount": -5, "ref_id": "tc11-adj-2",
	})
	require.Equal(t, http.StatusOK, adjNeg.HTTPStatus, "message=%s", adjNeg.Message)
	require.InDelta(t, 20, f.userBalanceFloat(teamID, "team"), 1e-9)

	// 账本可读，含 admin_adjust 行
	ledger := f.do(http.MethodGet, fmt.Sprintf("/api/v1/admin/teams/%d/ledger", teamID), admin, nil)
	require.Equal(t, http.StatusOK, ledger.HTTPStatus, "message=%s", ledger.Message)
	var ledgerBody struct {
		Items []struct {
			Action string `json:"action"`
		} `json:"items"`
		Total int64 `json:"total"`
	}
	require.NoError(t, json.Unmarshal(ledger.Data, &ledgerBody))
	require.Equal(t, int64(2), ledgerBody.Total)
	require.Equal(t, "admin_adjust", ledgerBody.Items[0].Action, "newest first")

	// 成员列表 + 移除成员（owner 不可移除）
	members := f.do(http.MethodGet, fmt.Sprintf("/api/v1/admin/teams/%d/members", teamID), admin, nil)
	require.Equal(t, http.StatusOK, members.HTTPStatus, "message=%s", members.Message)
	var memberBody struct {
		Items []struct {
			UserID int64  `json:"user_id"`
			Role   string `json:"role"`
			Status string `json:"status"`
		} `json:"items"`
	}
	require.NoError(t, json.Unmarshal(members.Data, &memberBody))
	require.Len(t, memberBody.Items, 2)

	removeOwner := f.do(http.MethodDelete, fmt.Sprintf("/api/v1/admin/teams/%d/members/%d", teamID, owner), admin, nil)
	require.Equal(t, http.StatusForbidden, removeOwner.HTTPStatus, "message=%s", removeOwner.Message)

	removeMember := f.do(http.MethodDelete, fmt.Sprintf("/api/v1/admin/teams/%d/members/%d", teamID, member), admin, nil)
	require.Equal(t, http.StatusOK, removeMember.HTTPStatus, "message=%s", removeMember.Message)
	var activeCount int
	require.NoError(t, f.db.QueryRow(`SELECT COUNT(*) FROM team_members WHERE team_id = $1 AND deleted_at IS NULL`, teamID).Scan(&activeCount))
	require.Equal(t, 1, activeCount)

	// 按用户查所属团队
	userTeams := f.do(http.MethodGet, fmt.Sprintf("/api/v1/admin/users/%d/teams", member), admin, nil)
	require.Equal(t, http.StatusOK, userTeams.HTTPStatus, "message=%s", userTeams.Message)
	var userTeamsBody struct {
		Items []struct {
			TeamID int64 `json:"team_id"`
		} `json:"items"`
	}
	require.NoError(t, json.Unmarshal(userTeams.Data, &userTeamsBody))
	require.Len(t, userTeamsBody.Items, 0, "removed member should not appear")

	ownerTeams := f.do(http.MethodGet, fmt.Sprintf("/api/v1/admin/users/%d/teams", owner), admin, nil)
	require.Equal(t, http.StatusOK, ownerTeams.HTTPStatus, "message=%s", ownerTeams.Message)
	require.NoError(t, json.Unmarshal(ownerTeams.Data, &userTeamsBody))
	require.Len(t, userTeamsBody.Items, 1, "owner still belongs to the team")
	require.Equal(t, teamID, userTeamsBody.Items[0].TeamID)

	// 禁用团队 → 团队 Key 全部失效、成员无法建 Key、团队接口拒绝
	require.NoError(t, f.setBalance(owner, "100.00000000"))
	_ = f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/api-keys", teamID), owner, map[string]any{"name": "pre-disable"})
	disable := f.do(http.MethodPost, fmt.Sprintf("/api/v1/admin/teams/%d/status", teamID), admin, map[string]any{"status": "disabled"})
	require.Equal(t, http.StatusOK, disable.HTTPStatus, "message=%s", disable.Message)

	var activeKeys int
	require.NoError(t, f.db.QueryRow(`SELECT COUNT(*) FROM api_keys WHERE team_id = $1 AND status = 'active' AND deleted_at IS NULL`, teamID).Scan(&activeKeys))
	require.Equal(t, 0, activeKeys, "disabling team must disable all its keys")

	blockedCreate := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/api-keys", teamID), owner, map[string]any{"name": "post-disable"})
	require.Equal(t, http.StatusForbidden, blockedCreate.HTTPStatus, "message=%s", blockedCreate.Message)
	require.Equal(t, "TEAM_DISABLED", blockedCreate.Reason)

	// 重新启用
	enable := f.do(http.MethodPost, fmt.Sprintf("/api/v1/admin/teams/%d/status", teamID), admin, map[string]any{"status": "active"})
	require.Equal(t, http.StatusOK, enable.HTTPStatus, "message=%s", enable.Message)
}

// TestGC320TC12 管理端解散：清空余额退 owner、软删团队、成员与邀请清理、管理员仍可读。
func TestGC320TC12(t *testing.T) {
	f := newGC320TeamFixture(t)
	owner, _ := f.createUser("tc12_owner")
	admin, _ := f.createUser("tc12_admin")

	require.NoError(t, f.setBalance(owner, "50.00000000"))
	resp := f.do(http.MethodPost, "/api/v1/teams", owner, map[string]any{"name": "TC12 Dissolve Team"})
	teamID := gc320TeamID(t, resp)

	// 存 10 到团队
	dep := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/wallet/deposit", teamID), owner, map[string]any{"amount": 10, "ref_id": "tc12-dep"})
	require.Equal(t, http.StatusOK, dep.HTTPStatus, "message=%s", dep.Message)
	require.InDelta(t, 40, f.userBalanceFloat(owner), 1e-9)

	// 管理端解散：余额 10 退回 owner
	dissolve := f.do(http.MethodDelete, fmt.Sprintf("/api/v1/admin/teams/%d", teamID), admin, nil)
	require.Equal(t, http.StatusOK, dissolve.HTTPStatus, "message=%s", dissolve.Message)
	var disBody struct {
		RefundedAmount float64 `json:"refunded_amount"`
		OwnerBalance   float64 `json:"owner_balance"`
	}
	require.NoError(t, json.Unmarshal(dissolve.Data, &disBody))
	require.InDelta(t, 10, disBody.RefundedAmount, 1e-9)
	require.InDelta(t, 50, disBody.OwnerBalance, 1e-9)
	require.InDelta(t, 50, f.userBalanceFloat(owner), 1e-9, "refund must land back on owner balance")

	var deleted bool
	require.NoError(t, f.db.QueryRow(`SELECT deleted_at IS NOT NULL FROM teams WHERE id = $1`, teamID).Scan(&deleted))
	require.True(t, deleted)

	// 管理端仍可读已解散团队
	after := f.do(http.MethodGet, fmt.Sprintf("/api/v1/admin/teams/%d", teamID), admin, nil)
	require.Equal(t, http.StatusOK, after.HTTPStatus, "message=%s", after.Message)

	// 用户面读团队 404
	userView := f.do(http.MethodGet, fmt.Sprintf("/api/v1/teams/%d", teamID), owner, nil)
	require.Equal(t, http.StatusNotFound, userView.HTTPStatus)

	// 已解散的团队不能再被解散（幂等安全）
	again := f.do(http.MethodDelete, fmt.Sprintf("/api/v1/admin/teams/%d", teamID), admin, nil)
	require.Equal(t, http.StatusNotFound, again.HTTPStatus, "message=%s", again.Message)
}
