//go:build integration

package handler_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestGC320RouteStatesProbe2 补探：邀请 ID 接受、禁用团队、跨团队 Key、转让权限前置。
func TestGC320RouteStatesProbe2(t *testing.T) {
	probeLog = nil
	f := newGC320TeamFixture(t)
	gc320RunRouteStateScenario2(t, f)
}

// gc320RunRouteStateScenario2 是 probe2 的场景体，供 TC01 三态正式断言复用。
func gc320RunRouteStateScenario2(t *testing.T, f *gc320TeamFixture) {
	owner, _ := f.createUser("p2_owner")
	admin, adminEmail := f.createUser("p2_admin")
	member, memberEmail := f.createUser("p2_member")
	outsider, _ := f.createUser("p2_outsider")
	invitee, inviteeEmail := f.createUser("p2_invitee")
	_ = memberEmail

	for _, u := range []int64{owner, admin, member, outsider} {
		require.NoError(t, f.setBalance(u, "200.00000000"))
	}

	teamID := gc320TeamID(t, f.do(http.MethodPost, "/api/v1/teams", owner, map[string]any{"name": "P2 Team", "max_api_keys": 10}))
	defer f.cleanupTeam(teamID)
	f.joinTeamAs(t, teamID, owner, adminEmail, "admin", admin)
	f.joinTeam(t, teamID, owner, member)

	// 直邀 invitee，拿 invitation id（走 ID 接受，而不是 token）
	inv := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/invitations", teamID), owner, map[string]any{
		"invite_type": "direct", "invitee_email": inviteeEmail, "role": "member",
	})
	require.Equal(t, http.StatusOK, inv.HTTPStatus, "direct invite: %s", inv.Message)
	var invBody struct {
		Token      string `json:"token"`
		Invitation struct {
			ID int64 `json:"id"`
		} `json:"invitation"`
	}
	require.NoError(t, json.Unmarshal(inv.Data, &invBody))

	// 非目标用户用 ID 接受
	f.probe("WRONGTARGET-ID", "POST", fmt.Sprintf("/api/v1/teams/invitations/%d/accept", invBody.Invitation.ID), outsider, nil)
	// 无效邀请 ID 接受
	f.probe("INVALID-ID", "POST", "/api/v1/teams/invitations/999999999/accept", invitee, nil)
	// 正确目标用户用 ID 接受（成功态）
	f.probe("OK-ID", "POST", fmt.Sprintf("/api/v1/teams/invitations/%d/accept", invBody.Invitation.ID), invitee, nil)

	// 转让：owner 转让给非成员
	f.probe("XFER-NONMEMBER", "POST", fmt.Sprintf("/api/v1/teams/%d/transfer-ownership", teamID), owner, map[string]any{"target_user_id": outsider})
	// 转让：owner 转让给自己
	f.probe("XFER-SELF", "POST", fmt.Sprintf("/api/v1/teams/%d/transfer-ownership", teamID), owner, map[string]any{"target_user_id": owner})
	// 转让：admin 发起（admin 不是 owner）
	f.probe("XFER-ADMIN", "POST", fmt.Sprintf("/api/v1/teams/%d/transfer-ownership", teamID), admin, map[string]any{"target_user_id": admin})

	// 跨团队 Key：member 在 teamID 建 key，owner 在别的团队
	otherOwner, otherEmail := f.createUser("p2_otherowner")
	require.NoError(t, f.setBalance(otherOwner, "200.00000000"))
	teamB := gc320TeamID(t, f.do(http.MethodPost, "/api/v1/teams", otherOwner, map[string]any{"name": "P2 Team B"}))
	defer f.cleanupTeam(teamB)
	f.joinTeam(t, teamB, otherOwner, member)
	mk := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/api-keys", teamB), member, map[string]any{"name": "p2-b-key"})
	require.Equal(t, http.StatusOK, mk.HTTPStatus, "teamB key: %s", mk.Message)
	var mkBody struct {
		APIKey struct {
			ID int64 `json:"id"`
		} `json:"api_key"`
	}
	require.NoError(t, json.Unmarshal(mk.Data, &mkBody))
	// 用 teamB 的路径 + teamID 的权限去改 teamB 的 key（owner 不是 teamB 成员）
	f.probe("XFER-KEY-CROSSTEAM", "PUT", fmt.Sprintf("/api/v1/teams/%d/api-keys/%d", teamB, mkBody.APIKey.ID), owner, map[string]any{"name": "x"})
	// 同团队但 key 属于他人：owner 改 member 的 key 应允许（管理权）
	f.probe("KEY-OTHER-MEMBER-ADMIN", "PUT", fmt.Sprintf("/api/v1/teams/%d/api-keys/%d", teamB, mkBody.APIKey.ID), otherOwner, map[string]any{"name": "renamed-by-owner"})
	// member 改自己的 key
	f.probe("KEY-SELF", "PUT", fmt.Sprintf("/api/v1/teams/%d/api-keys/%d", teamB, mkBody.APIKey.ID), member, map[string]any{"name": "renamed-by-self"})

	// 禁用团队后的成员访问（管理端 SetStatus）
	f.probe("OK-DISABLE", "POST", fmt.Sprintf("/api/v1/admin/teams/%d/status", teamID), 1, map[string]any{"status": "disabled"})
	f.probe("DISABLED-GET", "GET", fmt.Sprintf("/api/v1/teams/%d", teamID), owner, nil)
	f.probe("DISABLED-USAGE", "GET", fmt.Sprintf("/api/v1/teams/%d/usage", teamID), owner, nil)
	f.probe("DISABLED-KEY", "POST", fmt.Sprintf("/api/v1/teams/%d/api-keys", teamID), owner, map[string]any{"name": "x"})
	f.probe("DISABLED-DEPOSIT", "POST", fmt.Sprintf("/api/v1/teams/%d/wallet/deposit", teamID), owner, map[string]any{"amount": 1, "ref_id": "p2-dis-dep"})
	f.probe("OK-REENABLE", "POST", fmt.Sprintf("/api/v1/admin/teams/%d/status", teamID), 1, map[string]any{"status": "active"})

	// 成员配额上限与成员数上限
	f.probe("MEMBER-LIMIT", "GET", fmt.Sprintf("/api/v1/teams/%d/members", teamID), owner, nil)
	// 个人 API Key 走用户面
	f.probe("PERSONAL-AK", "GET", "/api/v1/teams", owner, nil, func(r *http.Request) { r.Header.Set("X-GC320-Auth-Method", "apikey") })
	f.probe("PERSONAL-AK-POST", "POST", "/api/v1/teams", owner, map[string]any{"name": "x"}, func(r *http.Request) { r.Header.Set("X-GC320-Auth-Method", "apikey") })
	f.probe("PERSONAL-AK-PREVIEW", "GET", "/api/v1/teams/invitations/preview?token=abc", 0, nil, func(r *http.Request) { r.Header.Set("X-GC320-Auth-Method", "apikey") })
	_ = otherEmail
}
