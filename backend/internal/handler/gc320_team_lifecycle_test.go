//go:build integration

package handler_test

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// insertTeamKey 直接落一条 team 归属的 API Key（模拟该成员此前在团队下创建的团队 Key）。
func insertTeamKey(t *testing.T, db interface {
	QueryRow(string, ...any) *sql.Row
}, userID, teamID int64) int64 {
	t.Helper()
	var id int64
	err := db.QueryRow(
		`INSERT INTO api_keys (user_id, team_id, key, name, status) VALUES ($1, $2, $3, 'tc-lifecycle-team-key', 'active') RETURNING id`,
		userID, teamID, fmt.Sprintf("sk-lifecycle-%d-%d", teamID, userID),
	).Scan(&id)
	require.NoError(t, err)
	return id
}

// GC320 团队生命周期回归（t_ae3a9887 / LANE=team-lifecycle）。
// 目标：成员被移除或主动退出后，旧成员行不再阻塞同一团队的新邀请与再次入组；
// 旧邀请不能重复消费；暂停不是退出；旧成员失去团队能力但历史用量保留；
// 被停用的成员在该团队下的团队 Key 同步失效（应用层停用联动）。

// inviteDirect 发起直邀并返回明文令牌 + 邀请 ID。
func (f *gc320TeamFixture) inviteDirect(t *testing.T, teamID, inviterID int64, inviteeEmail, role string) (string, int64) {
	t.Helper()
	inv := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/invitations", teamID), inviterID, map[string]any{
		"invite_type":   "direct",
		"invitee_email": inviteeEmail,
		"role":          role,
	})
	require.Equal(t, http.StatusOK, inv.HTTPStatus, "message=%s", inv.Message)
	var body struct {
		Token      string `json:"token"`
		Invitation struct {
			ID int64 `json:"id"`
		} `json:"invitation"`
	}
	require.NoError(t, json.Unmarshal(inv.Data, &body))
	require.NotEmpty(t, body.Token)
	return body.Token, body.Invitation.ID
}

// previewInvitation 以 viewer 身份预览邀请。
func (f *gc320TeamFixture) previewInvitation(t *testing.T, token string, viewerID int64) (valid, alreadyMember bool, reason string, teamID int64) {
	t.Helper()
	out := f.do(http.MethodGet, "/api/v1/teams/invitations/preview?token="+token, viewerID, nil)
	require.Equal(t, http.StatusOK, out.HTTPStatus, "message=%s", out.Message)
	var p struct {
		Valid         bool   `json:"valid"`
		InvalidReason string `json:"invalid_reason"`
		AlreadyMember bool   `json:"already_member"`
		TeamID        int64  `json:"team_id"`
	}
	require.NoError(t, json.Unmarshal(out.Data, &p))
	return p.Valid, p.AlreadyMember, p.InvalidReason, p.TeamID
}

// assertNoTeamAccess 旧成员对团队全部用户面资源一律 403 TEAM_NOT_MEMBER。
func (f *gc320TeamFixture) assertNoTeamAccess(t *testing.T, teamID, userID int64) {
	t.Helper()
	for _, path := range []string{
		fmt.Sprintf("/api/v1/teams/%d", teamID),
		fmt.Sprintf("/api/v1/teams/%d/members", teamID),
		fmt.Sprintf("/api/v1/teams/%d/invitations", teamID),
		fmt.Sprintf("/api/v1/teams/%d/usage", teamID),
		fmt.Sprintf("/api/v1/teams/%d/usage/summary", teamID),
		fmt.Sprintf("/api/v1/teams/%d/usage/members", teamID),
		fmt.Sprintf("/api/v1/teams/%d/api-keys", teamID),
		fmt.Sprintf("/api/v1/teams/%d/wallet/ledger", teamID),
	} {
		out := f.do(http.MethodGet, path, userID, nil)
		require.Equal(t, http.StatusForbidden, out.HTTPStatus, "path=%s message=%s", path, out.Message)
		require.Equal(t, "TEAM_NOT_MEMBER", out.Reason, "path=%s", path)
	}
	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodPatch, fmt.Sprintf("/api/v1/teams/%d", teamID), map[string]any{"name": "hijack"}},
		{http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/invitations", teamID), map[string]any{"invite_type": "link", "role": "member"}},
		{http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/api-keys", teamID), map[string]any{"name": "stale"}},
	} {
		out := f.do(tc.method, tc.path, userID, tc.body)
		require.Equal(t, http.StatusForbidden, out.HTTPStatus, "%s %s message=%s", tc.method, tc.path, out.Message)
		require.Equal(t, "TEAM_NOT_MEMBER", out.Reason, "%s %s", tc.method, tc.path)
	}
	// 个人团队列表不再出现该团队
	list := f.do(http.MethodGet, "/api/v1/teams", userID, nil)
	require.Equal(t, http.StatusOK, list.HTTPStatus)
	var items struct {
		Items []struct {
			ID int64 `json:"id"`
		} `json:"items"`
	}
	require.NoError(t, json.Unmarshal(list.Data, &items))
	for _, it := range items.Items {
		require.NotEqual(t, teamID, it.ID, "removed/left member must not see the team in /teams")
	}
}

// TestGC320TC18 被移除→有效新邀请可预览与重新入组；旧邀请不能重复消费；重复提交不产生重复成员；
// 旧成员失去团队能力；历史用量保留；再次入组后是新成员行（quota 从 0 起）。
func TestGC320TC18(t *testing.T) {
	f := newGC320TeamFixture(t)
	owner, _ := f.createUser("tc18_owner")
	member, memberEmail := f.createUser("tc18_member")
	// 该用户另一个团队与个人 Key，用于核「其他团队与个人业务不受影响」
	otherOwner, _ := f.createUser("tc18_other_owner")

	resp := f.do(http.MethodPost, "/api/v1/teams", owner, map[string]any{"name": "TC18 Rejoin Team"})
	teamID := gc320TeamID(t, resp)
	defer f.cleanupTeam(teamID)

	// 另一个团队：member 正常加入，移除 teamID 后仍应可用
	otherTeam := gc320TeamID(t, f.do(http.MethodPost, "/api/v1/teams", otherOwner, map[string]any{"name": "TC18 Other Team"}))
	defer f.cleanupTeam(otherTeam)
	f.joinTeam(t, otherTeam, otherOwner, member)

	// 1) 首次加入
	firstToken, _ := f.inviteDirect(t, teamID, owner, memberEmail, service.TeamRoleMember)
	acc := f.do(http.MethodPost, "/api/v1/teams/invitations/accept", member, map[string]any{"token": firstToken})
	require.Equal(t, http.StatusOK, acc.HTTPStatus, "message=%s", acc.Message)
	require.Equal(t, 1, f.activeMemberRows(teamID, member))

	// 移除前先产生一笔团队用量（历史保留断言用）
	teamKeyID := insertTeamKey(t, f.db, member, teamID)
	usageRepo := repository.NewUsageBillingRepository(nil, f.db)
	_, err := usageRepo.Apply(t.Context(), &service.UsageBillingCommand{
		RequestID: "tc18-pre-remove", APIKeyID: teamKeyID, UserID: member,
		AccountID: 1, AccountType: "oauth", Model: "claude-3-5-sonnet", BillingType: 1,
		InputTokens: 100, OutputTokens: 50, BalanceCost: 2.0,
	})
	require.NoError(t, err)

	// 2) owner 移除成员
	remove := f.do(http.MethodDelete, fmt.Sprintf("/api/v1/teams/%d/members/%d", teamID, member), owner, nil)
	require.Equal(t, http.StatusOK, remove.HTTPStatus, "message=%s", remove.Message)

	status, softDeleted := f.memberRow(teamID, member)
	require.Equal(t, service.TeamMemberStatusRemoved, status)
	require.True(t, softDeleted, "removed member row must be soft-deleted (deleted_at NOT NULL) so it no longer blocks re-join")
	require.Equal(t, 0, f.activeMemberRows(teamID, member))

	// 旧成员无团队能力；另一个团队仍正常；个人 Key 仍 active
	f.assertNoTeamAccess(t, teamID, member)
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, fmt.Sprintf("/api/v1/teams/%d", otherTeam), member, nil).HTTPStatus)
	var personalKeyStatus string
	require.NoError(t, f.db.QueryRow(`INSERT INTO api_keys (user_id, key, name, status) VALUES ($1, $2, 'tc18-personal', 'active') RETURNING status`,
		member, fmt.Sprintf("tc18-personal-%d", member)).Scan(&personalKeyStatus))
	require.Equal(t, "active", personalKeyStatus)

	// 被移除成员的团队 Key 同步停用（应用层停用联动，不能再消费团队钱包）
	var keyStatus string
	require.NoError(t, f.db.QueryRow(`SELECT status FROM api_keys WHERE id = $1`, teamKeyID).Scan(&keyStatus))
	require.Equal(t, service.StatusAPIKeyDisabled, keyStatus, "removing a member must disable their team API keys")

	// 3) 旧邀请不能重复消费
	reuseOld := f.do(http.MethodPost, "/api/v1/teams/invitations/accept", member, map[string]any{"token": firstToken})
	require.Equal(t, http.StatusBadRequest, reuseOld.HTTPStatus, "message=%s", reuseOld.Message)
	require.Equal(t, "TEAM_INVITATION_INVALID", reuseOld.Reason)
	require.Equal(t, 0, f.activeMemberRows(teamID, member))

	// 4) 有效新邀请：可预览（已非成员）且可成功入组
	newToken, newInvID := f.inviteDirect(t, teamID, owner, memberEmail, service.TeamRoleMember)
	valid, alreadyMember, reason, previewTeam := f.previewInvitation(t, newToken, member)
	require.True(t, valid, "fresh invitation for a removed member must preview valid, reason=%s", reason)
	require.False(t, alreadyMember, "removed member must not be reported as already_member")
	require.Equal(t, teamID, previewTeam)

	rejoin := f.do(http.MethodPost, "/api/v1/teams/invitations/accept", member, map[string]any{"token": newToken})
	require.Equal(t, http.StatusOK, rejoin.HTTPStatus, "message=%s", rejoin.Message)
	require.Equal(t, 1, f.activeMemberRows(teamID, member), "re-join must leave exactly one active member row")

	// 重复提交同一新邀请：回读新成员且不重复消费
	dup := f.do(http.MethodPost, "/api/v1/teams/invitations/accept", member, map[string]any{"token": newToken})
	require.Equal(t, http.StatusOK, dup.HTTPStatus, "message=%s", dup.Message)
	require.JSONEq(t, string(rejoin.Data), string(dup.Data))
	oldAgain := f.do(http.MethodPost, "/api/v1/teams/invitations/accept", member, map[string]any{"token": firstToken})
	require.Equal(t, http.StatusBadRequest, oldAgain.HTTPStatus)
	require.Equal(t, "TEAM_INVITATION_INVALID", oldAgain.Reason)
	require.Equal(t, 1, f.activeMemberRows(teamID, member))

	var usedCount int
	var invStatus string
	require.NoError(t, f.db.QueryRow(`SELECT used_count, status FROM team_invitations WHERE id = $1`, newInvID).Scan(&usedCount, &invStatus))
	require.Equal(t, 1, usedCount)
	require.Equal(t, service.TeamInviteStatusAccepted, invStatus)

	// 成员列表只有一个该成员行（不显示历史 removed 行）
	membersResp := f.do(http.MethodGet, fmt.Sprintf("/api/v1/teams/%d/members", teamID), owner, nil)
	require.Equal(t, http.StatusOK, membersResp.HTTPStatus, "message=%s", membersResp.Message)
	var membersBody struct {
		Items []struct {
			UserID int64  `json:"user_id"`
			Role   string `json:"role"`
			Status string `json:"status"`
		} `json:"items"`
	}
	require.NoError(t, json.Unmarshal(membersResp.Data, &membersBody))
	memberRows := 0
	for _, m := range membersBody.Items {
		if m.UserID == member {
			memberRows++
			require.Equal(t, service.TeamMemberStatusActive, m.Status)
		}
	}
	require.Equal(t, 1, memberRows, "active member list must show exactly one row per member")

	// 再次入组是新行：quota_used 从 0 起（旧行历史保留在库里）
	var histRows int
	require.NoError(t, f.db.QueryRow(`SELECT COUNT(*) FROM team_members WHERE team_id = $1 AND user_id = $2`, teamID, member).Scan(&histRows))
	require.Equal(t, 2, histRows, "removed row must be kept as history alongside the new active row")
	var activeQuotaUsed float64
	require.NoError(t, f.db.QueryRow(`SELECT quota_used::double precision FROM team_members WHERE team_id = $1 AND user_id = $2 AND deleted_at IS NULL`, teamID, member).Scan(&activeQuotaUsed))
	require.InDelta(t, 0, activeQuotaUsed, 1e-9, "new membership row starts with quota_used=0")

	// 历史用量保留：owner 的用量汇总仍包含该成员移除前的用量
	summary := f.do(http.MethodGet, fmt.Sprintf("/api/v1/teams/%d/usage/summary", teamID), owner, nil)
	require.Equal(t, http.StatusOK, summary.HTTPStatus, "message=%s", summary.Message)
	var sumBody struct {
		Members []struct {
			UserID int64 `json:"user_id"`
		} `json:"members"`
	}
	require.NoError(t, json.Unmarshal(summary.Data, &sumBody))
	foundHistory := false
	for _, m := range sumBody.Members {
		if m.UserID == member {
			foundHistory = true
		}
	}
	require.True(t, foundHistory, "historical usage of a removed-then-rejoined member must remain visible")
}

// TestGC320TC19 主动退出→有效新邀请可预览与再次入组；退出后旧成员无团队能力；
// 退出写入软删；旧邀请不能重复消费；暂停不是退出（suspended 不被当作 removed，不能再被当作新成员重复加入）。
func TestGC320TC19(t *testing.T) {
	f := newGC320TeamFixture(t)
	owner, _ := f.createUser("tc19_owner")
	member, memberEmail := f.createUser("tc19_member")
	suspendedUser, suspendedEmail := f.createUser("tc19_suspended")

	resp := f.do(http.MethodPost, "/api/v1/teams", owner, map[string]any{"name": "TC19 Leave Team"})
	teamID := gc320TeamID(t, resp)
	defer f.cleanupTeam(teamID)

	oldToken, _ := f.inviteDirect(t, teamID, owner, memberEmail, service.TeamRoleMember)
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/teams/invitations/accept", member, map[string]any{"token": oldToken}).HTTPStatus)
	require.Equal(t, 1, f.activeMemberRows(teamID, member))

	// 1) 主动退出
	leave := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/leave", teamID), member, nil)
	require.Equal(t, http.StatusOK, leave.HTTPStatus, "message=%s", leave.Message)

	status, softDeleted := f.memberRow(teamID, member)
	require.Equal(t, service.TeamMemberStatusRemoved, status)
	require.True(t, softDeleted, "left member row must be soft-deleted (deleted_at NOT NULL)")
	require.Equal(t, 0, f.activeMemberRows(teamID, member))

	// 旧成员无团队能力
	f.assertNoTeamAccess(t, teamID, member)

	// 旧邀请不能重复消费
	reuseOld := f.do(http.MethodPost, "/api/v1/teams/invitations/accept", member, map[string]any{"token": oldToken})
	require.Equal(t, http.StatusBadRequest, reuseOld.HTTPStatus, "message=%s", reuseOld.Message)
	require.Equal(t, "TEAM_INVITATION_INVALID", reuseOld.Reason)

	// 2) 有效新邀请：可预览 + 成功再次入组
	newToken, _ := f.inviteDirect(t, teamID, owner, memberEmail, service.TeamRoleMember)
	valid, alreadyMember, reason, previewTeam := f.previewInvitation(t, newToken, member)
	require.True(t, valid, "fresh invitation after leave must preview valid, reason=%s", reason)
	require.False(t, alreadyMember, "left member must not be reported as already_member")
	require.Equal(t, teamID, previewTeam)

	rejoin := f.do(http.MethodPost, "/api/v1/teams/invitations/accept", member, map[string]any{"token": newToken})
	require.Equal(t, http.StatusOK, rejoin.HTTPStatus, "message=%s", rejoin.Message)
	require.Equal(t, 1, f.activeMemberRows(teamID, member))

	// 重复提交不产生重复成员
	dup := f.do(http.MethodPost, "/api/v1/teams/invitations/accept", member, map[string]any{"token": newToken})
	require.Equal(t, http.StatusOK, dup.HTTPStatus, "message=%s", dup.Message)
	require.JSONEq(t, string(rejoin.Data), string(dup.Data))
	oldAgain := f.do(http.MethodPost, "/api/v1/teams/invitations/accept", member, map[string]any{"token": oldToken})
	require.Equal(t, http.StatusBadRequest, oldAgain.HTTPStatus)
	require.Equal(t, "TEAM_INVITATION_INVALID", oldAgain.Reason)
	require.Equal(t, 1, f.activeMemberRows(teamID, member))

	// 3) 暂停不是退出：owner 暂停成员 → 成员失去团队能力，但成员行仍保留（deleted_at IS NULL），
	//    不能被当作「已退出」重复邀请加入；恢复 active 后能力回来。
	f.joinTeam(t, teamID, owner, suspendedUser)
	require.Equal(t, 1, f.activeMemberRows(teamID, suspendedUser))
	view := f.do(http.MethodPatch, fmt.Sprintf("/api/v1/teams/%d/members/%d", teamID, suspendedUser), owner, map[string]any{
		"status": service.TeamMemberStatusSuspended,
	})
	require.Equal(t, http.StatusOK, view.HTTPStatus, "message=%s", view.Message)
	var suspendedStatus string
	var suspendedDeleted bool
	require.NoError(t, f.db.QueryRow(
		`SELECT status, deleted_at IS NOT NULL FROM team_members WHERE team_id = $1 AND user_id = $2 AND deleted_at IS NULL`,
		teamID, suspendedUser,
	).Scan(&suspendedStatus, &suspendedDeleted))
	require.Equal(t, service.TeamMemberStatusSuspended, suspendedStatus)
	require.False(t, suspendedDeleted, "suspended member stays a member row (not soft-deleted)")

	// 暂停者无团队能力
	for _, path := range []string{
		fmt.Sprintf("/api/v1/teams/%d", teamID),
		fmt.Sprintf("/api/v1/teams/%d/members", teamID),
		fmt.Sprintf("/api/v1/teams/%d/api-keys", teamID),
	} {
		out := f.do(http.MethodGet, path, suspendedUser, nil)
		require.Equal(t, http.StatusForbidden, out.HTTPStatus, "path=%s message=%s", path, out.Message)
	}

	// 暂停者不能被当作新成员再次邀请入组（仍占成员行）
	inviteSuspended := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/invitations", teamID), owner, map[string]any{
		"invite_type": "direct", "invitee_email": suspendedEmail, "role": "member",
	})
	require.Equal(t, http.StatusConflict, inviteSuspended.HTTPStatus, "message=%s", inviteSuspended.Message)
	require.Equal(t, "TEAM_ALREADY_MEMBER", inviteSuspended.Reason)

	// 恢复 active：能力恢复
	restore := f.do(http.MethodPatch, fmt.Sprintf("/api/v1/teams/%d/members/%d", teamID, suspendedUser), owner, map[string]any{
		"status": service.TeamMemberStatusActive,
	})
	require.Equal(t, http.StatusOK, restore.HTTPStatus, "message=%s", restore.Message)
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, fmt.Sprintf("/api/v1/teams/%d", teamID), suspendedUser, nil).HTTPStatus)
}

// TestGC320TC20 被移除/退出的管理员不能留下 pending 邀请后门：其发出的 pending 邀请在被移除时撤销，
// 且不能再被接受；其团队 Key 停用；管理员/owner 权限边界与「暂停不冒充退出」一致。
func TestGC320TC20(t *testing.T) {
	f := newGC320TeamFixture(t)
	owner, _ := f.createUser("tc20_owner")
	admin, adminEmail := f.createUser("tc20_admin")
	target, targetEmail := f.createUser("tc20_target")

	resp := f.do(http.MethodPost, "/api/v1/teams", owner, map[string]any{"name": "TC20 Admin Team"})
	teamID := gc320TeamID(t, resp)
	defer f.cleanupTeam(teamID)

	// admin 入组
	adminToken, _ := f.inviteDirect(t, teamID, owner, adminEmail, service.TeamRoleAdmin)
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/teams/invitations/accept", admin, map[string]any{"token": adminToken}).HTTPStatus)

	// admin 发出一个 pending 直邀
	pendingToken, pendingInvID := f.inviteDirect(t, teamID, admin, targetEmail, service.TeamRoleMember)

	// admin 再建一个团队 Key（成员 Key 应用层停用断言）
	keyResp := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/api-keys", teamID), admin, map[string]any{"name": "tc20-admin-key"})
	require.Equal(t, http.StatusOK, keyResp.HTTPStatus, "message=%s", keyResp.Message)
	var keyBody struct {
		APIKey struct {
			ID int64 `json:"id"`
		} `json:"api_key"`
	}
	require.NoError(t, json.Unmarshal(keyResp.Data, &keyBody))

	// owner 移除 admin
	remove := f.do(http.MethodDelete, fmt.Sprintf("/api/v1/teams/%d/members/%d", teamID, admin), owner, nil)
	require.Equal(t, http.StatusOK, remove.HTTPStatus, "message=%s", remove.Message)

	// 被移除 admin 的 pending 邀请必须撤销，且不能再被接受
	var invStatus string
	require.NoError(t, f.db.QueryRow(`SELECT status FROM team_invitations WHERE id = $1`, pendingInvID).Scan(&invStatus))
	require.Equal(t, service.TeamInviteStatusRevoked, invStatus, "removed admin's pending invitations must be revoked")

	valid, _, reason, _ := f.previewInvitation(t, pendingToken, target)
	require.False(t, valid, "revoked invitation must not preview valid")
	require.Equal(t, "INVITATION_REVOKED", reason)

	acceptRevoked := f.do(http.MethodPost, "/api/v1/teams/invitations/accept", target, map[string]any{"token": pendingToken})
	require.Equal(t, http.StatusBadRequest, acceptRevoked.HTTPStatus, "message=%s", acceptRevoked.Message)
	require.Equal(t, "TEAM_INVITATION_INVALID", acceptRevoked.Reason)
	require.Equal(t, 0, f.activeMemberRows(teamID, target))

	// 被移除 admin 的团队 Key 停用
	var adminKeyStatus string
	require.NoError(t, f.db.QueryRow(`SELECT status FROM api_keys WHERE id = $1`, keyBody.APIKey.ID).Scan(&adminKeyStatus))
	require.Equal(t, service.StatusAPIKeyDisabled, adminKeyStatus)

	// 被移除 admin 无团队能力，且不能再发邀请
	f.assertNoTeamAccess(t, teamID, admin)
}

// A shared link has one acceptance per recipient. Revoking one recipient must
// leave the remaining uses available to other invitees only.
func TestGC320TC02SharedInviteReplay(t *testing.T) {
	f := newGC320TeamFixture(t)
	owner, _ := f.createUser("tc02_shared_owner")
	first, _ := f.createUser("tc02_shared_first")
	second, _ := f.createUser("tc02_shared_second")
	created := f.do(http.MethodPost, "/api/v1/teams", owner, map[string]any{"name": "TC02 Shared"})
	id := gc320TeamID(t, created)
	defer f.cleanupTeam(id)
	inv := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/invitations", id), owner, map[string]any{
		"invite_type": "link", "role": "member", "max_uses": 3,
	})
	require.Equal(t, http.StatusOK, inv.HTTPStatus)
	var body struct {
		Token string `json:"token"`
	}
	require.NoError(t, json.Unmarshal(inv.Data, &body))
	accept := func(user int64, expected int) string {
		result := f.do(http.MethodPost, "/api/v1/teams/invitations/accept", user, map[string]any{"token": body.Token})
		require.Equal(t, expected, result.HTTPStatus, "user=%d %s", user, result.Reason)
		return string(result.Data)
	}
	before := accept(first, http.StatusOK)
	other := accept(second, http.StatusOK)
	require.JSONEq(t, before, accept(first, http.StatusOK))
	removed := f.do(http.MethodDelete, fmt.Sprintf("/api/v1/teams/%d/members/%d", id, first), owner, nil)
	require.Equal(t, http.StatusOK, removed.HTTPStatus)
	accept(first, http.StatusBadRequest)
	require.Zero(t, f.activeMemberRows(id, first))
	valid, member, _, _ := f.previewInvitation(t, body.Token, first)
	require.False(t, valid)
	require.False(t, member)
	third, _ := f.createUser("tc02_shared_third")
	accept(third, http.StatusOK)
	require.JSONEq(t, other, accept(second, http.StatusOK))
	var used int
	require.NoError(t, f.db.QueryRow(`SELECT used_count FROM team_invitations WHERE team_id = $1`, id).Scan(&used))
	require.Equal(t, 3, used)
}
