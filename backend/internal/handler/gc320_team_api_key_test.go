//go:build integration

package handler_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

// GC320 团队 API Key 生命周期行为测试（TC09–TC10）。
// 覆盖：创建/列出/更新/删除、明文仅创建返回一次、列表永不泄露 Key、
// max_api_keys 上限、allow_member_key_creation 关闭、成员只能管自己的 Key、跨团队 Key 不可见。

// TestGC320TC09 团队 Key 生命周期：创建只回一次明文；列表脱敏；上限、权限、跨团队边界。
func TestGC320TC09(t *testing.T) {
	f := newGC320TeamFixture(t)
	owner, _ := f.createUser("tc09_owner")
	admin, adminEmail := f.createUser("tc09_admin")
	member, memberEmail := f.createUser("tc09_member")
	outsider, _ := f.createUser("tc09_outsider")

	resp := f.do(http.MethodPost, "/api/v1/teams", owner, map[string]any{
		"name": "TC09 Key Team", "max_api_keys": 2,
	})
	teamID := gc320TeamID(t, resp)
	defer f.cleanupTeam(teamID)

	// 邀请 admin + member
	for _, it := range []struct {
		email string
		role  string
		uid   int64
	}{
		{adminEmail, "admin", admin}, {memberEmail, "member", member},
	} {
		inv := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/invitations", teamID), owner, map[string]any{
			"invite_type": "direct", "invitee_email": it.email, "role": it.role,
		})
		require.Equal(t, http.StatusOK, inv.HTTPStatus, "message=%s", inv.Message)
		var b struct {
			Token string `json:"token"`
		}
		require.NoError(t, json.Unmarshal(inv.Data, &b))
		require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/teams/invitations/accept", it.uid, map[string]any{"token": b.Token}).HTTPStatus)
	}

	// owner 建 Key → 仅此一次返回明文
	created := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/api-keys", teamID), owner, map[string]any{
		"name": "owner-key",
	})
	require.Equal(t, http.StatusOK, created.HTTPStatus, "message=%s", created.Message)
	var createdBody struct {
		Key    string `json:"key"`
		APIKey struct {
			ID        int64   `json:"id"`
			UserID    int64   `json:"user_id"`
			TeamID    *int64  `json:"team_id"`
			Name      string  `json:"name"`
			Status    string  `json:"status"`
			KeyPrefix string  `json:"key_prefix"`
			Quota     float64 `json:"quota"`
		} `json:"api_key"`
	}
	require.NoError(t, json.Unmarshal(created.Data, &createdBody))
	require.True(t, len(createdBody.Key) >= 16, "plaintext key returned once at creation")
	require.Equal(t, teamID, *createdBody.APIKey.TeamID)
	require.Equal(t, owner, createdBody.APIKey.UserID)
	require.Equal(t, "owner-key", createdBody.APIKey.Name)
	require.Equal(t, "active", createdBody.APIKey.Status)
	require.NotContains(t, createdBody.APIKey.KeyPrefix, createdBody.Key, "DTO must not echo the full key")
	ownerKeyID := createdBody.APIKey.ID

	// 库里确实落的是团队归属 + 明文 Key（供网关验签）
	var storedKey string
	var storedTeamID int64
	require.NoError(t, f.db.QueryRow(`SELECT key, team_id FROM api_keys WHERE id = $1`, ownerKeyID).Scan(&storedKey, &storedTeamID))
	require.Equal(t, createdBody.Key, storedKey)
	require.Equal(t, teamID, storedTeamID)

	// 列表：返回脱敏前缀，不含明文
	list := f.do(http.MethodGet, fmt.Sprintf("/api/v1/teams/%d/api-keys", teamID), owner, nil)
	require.Equal(t, http.StatusOK, list.HTTPStatus, "message=%s", list.Message)
	require.NotContains(t, list.String(), createdBody.Key, "list response must never leak plaintext key")
	var listBody struct {
		Items []struct {
			ID        int64  `json:"id"`
			KeyPrefix string `json:"key_prefix"`
		} `json:"items"`
		Total int64 `json:"total"`
	}
	require.NoError(t, json.Unmarshal(list.Data, &listBody))
	require.Equal(t, int64(1), listBody.Total)
	require.Equal(t, ownerKeyID, listBody.Items[0].ID)
	require.Contains(t, listBody.Items[0].KeyPrefix, "…")

	// 成员也能建自己的 Key（allow_member_key_creation 默认 true）
	memberCreated := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/api-keys", teamID), member, map[string]any{
		"name": "member-key", "quota": 5,
	})
	require.Equal(t, http.StatusOK, memberCreated.HTTPStatus, "message=%s", memberCreated.Message)
	var memberBody struct {
		Key    string `json:"key"`
		APIKey struct {
			ID     int64   `json:"id"`
			UserID int64   `json:"user_id"`
			Quota  float64 `json:"quota"`
		} `json:"api_key"`
	}
	require.NoError(t, json.Unmarshal(memberCreated.Data, &memberBody))
	require.Equal(t, member, memberBody.APIKey.UserID)
	require.InDelta(t, 5, memberBody.APIKey.Quota, 1e-9)
	memberKeyID := memberBody.APIKey.ID

	// 已达 max_api_keys=2 → 再建被拒
	overLimit := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/api-keys", teamID), owner, map[string]any{
		"name": "third-key",
	})
	require.Equal(t, http.StatusForbidden, overLimit.HTTPStatus, "message=%s", overLimit.Message)
	require.Equal(t, "TEAM_API_KEY_LIMIT_REACHED", overLimit.Reason)

	// 普通成员 List 只能看到自己的 Key
	memberList := f.do(http.MethodGet, fmt.Sprintf("/api/v1/teams/%d/api-keys", teamID), member, nil)
	require.Equal(t, http.StatusOK, memberList.HTTPStatus, "message=%s", memberList.Message)
	require.NoError(t, json.Unmarshal(memberList.Data, &listBody))
	require.Equal(t, int64(1), listBody.Total)
	require.Equal(t, memberKeyID, listBody.Items[0].ID)

	// 普通成员不能改别人的 Key；owner 可以改
	memberEditOthers := f.do(http.MethodPut, fmt.Sprintf("/api/v1/teams/%d/api-keys/%d", teamID, ownerKeyID), member, map[string]any{
		"name": "hijack",
	})
	require.Equal(t, http.StatusForbidden, memberEditOthers.HTTPStatus, "message=%s", memberEditOthers.Message)
	require.Equal(t, "TEAM_FORBIDDEN", memberEditOthers.Reason)

	ownerEdit := f.do(http.MethodPut, fmt.Sprintf("/api/v1/teams/%d/api-keys/%d", teamID, memberKeyID), owner, map[string]any{
		"name": "renamed-by-owner", "reset_quota": true,
	})
	require.Equal(t, http.StatusOK, ownerEdit.HTTPStatus, "message=%s", ownerEdit.Message)
	var edited struct {
		Name   string `json:"name"`
		Status string `json:"status"`
	}
	require.NoError(t, json.Unmarshal(ownerEdit.Data, &edited))
	require.Equal(t, "renamed-by-owner", edited.Name)

	// 普通成员不能激活 Key（仅 owner/admin 能改状态）
	memberActivate := f.do(http.MethodPut, fmt.Sprintf("/api/v1/teams/%d/api-keys/%d", teamID, memberKeyID), member, map[string]any{
		"status": "active",
	})
	require.Equal(t, http.StatusForbidden, memberActivate.HTTPStatus, "message=%s", memberActivate.Message)

	// 管理端停用（disabled）→ 成员不能自行改回 active
	disable := f.do(http.MethodPut, fmt.Sprintf("/api/v1/teams/%d/api-keys/%d", teamID, memberKeyID), admin, map[string]any{
		"status": "disabled",
	})
	require.Equal(t, http.StatusOK, disable.HTTPStatus, "message=%s", disable.Message)
	reactivateByMember := f.do(http.MethodPut, fmt.Sprintf("/api/v1/teams/%d/api-keys/%d", teamID, memberKeyID), member, map[string]any{
		"status": "active",
	})
	require.Equal(t, http.StatusForbidden, reactivateByMember.HTTPStatus, "message=%s", reactivateByMember.Message)

	// 跨团队 / 非成员不能碰这个团队的 Key
	outsiderList := f.do(http.MethodGet, fmt.Sprintf("/api/v1/teams/%d/api-keys", teamID), outsider, nil)
	require.Equal(t, http.StatusForbidden, outsiderList.HTTPStatus)
	require.Equal(t, "TEAM_NOT_MEMBER", outsiderList.Reason)

	// 另一团队 owner 也不能读到这个团队的 Key
	otherTeamResp := f.do(http.MethodPost, "/api/v1/teams", outsider, map[string]any{"name": "TC09 Other Team"})
	otherTeamID := gc320TeamID(t, otherTeamResp)
	defer f.cleanupTeam(otherTeamID)
	otherCreated := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/api-keys", otherTeamID), outsider, map[string]any{"name": "other-key"})
	require.Equal(t, http.StatusOK, otherCreated.HTTPStatus, "message=%s", otherCreated.Message)
	var otherBody struct {
		APIKey struct {
			ID int64 `json:"id"`
		} `json:"api_key"`
	}
	require.NoError(t, json.Unmarshal(otherCreated.Data, &otherBody))

	crossTeamEdit := f.do(http.MethodPut, fmt.Sprintf("/api/v1/teams/%d/api-keys/%d", teamID, otherBody.APIKey.ID), owner, map[string]any{
		"name": "cross-team-hijack",
	})
	require.Equal(t, http.StatusNotFound, crossTeamEdit.HTTPStatus, "message=%s", crossTeamEdit.Message)
	require.Equal(t, "API_KEY_NOT_FOUND", crossTeamEdit.Reason)

	// 删除：owner 删自己的 Key → 软删，列表里消失，个人 Key 路径不受影响
	del := f.do(http.MethodDelete, fmt.Sprintf("/api/v1/teams/%d/api-keys/%d", teamID, ownerKeyID), owner, nil)
	require.Equal(t, http.StatusOK, del.HTTPStatus, "message=%s", del.Message)
	afterDel := f.do(http.MethodGet, fmt.Sprintf("/api/v1/teams/%d/api-keys", teamID), owner, nil)
	require.Equal(t, http.StatusOK, afterDel.HTTPStatus)
	require.NoError(t, json.Unmarshal(afterDel.Data, &listBody))
	require.Equal(t, int64(1), listBody.Total, "deleted key must vanish from list")

	var deleted bool
	require.NoError(t, f.db.QueryRow(`SELECT deleted_at IS NOT NULL FROM api_keys WHERE id = $1`, ownerKeyID).Scan(&deleted))
	require.True(t, deleted)
}

// TestGC320TC10 allow_member_key_creation=false：普通成员不能创建 Key，owner/admin 仍可。
func TestGC320TC10(t *testing.T) {
	f := newGC320TeamFixture(t)
	owner, _ := f.createUser("tc10_owner")
	member, memberEmail := f.createUser("tc10_member")

	resp := f.do(http.MethodPost, "/api/v1/teams", owner, map[string]any{
		"name": "TC10 Member Key Off Team", "allow_member_key_creation": false,
	})
	teamID := gc320TeamID(t, resp)
	defer f.cleanupTeam(teamID)

	inv := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/invitations", teamID), owner, map[string]any{
		"invite_type": "direct", "invitee_email": memberEmail, "role": "member",
	})
	require.Equal(t, http.StatusOK, inv.HTTPStatus, "message=%s", inv.Message)
	var b struct {
		Token string `json:"token"`
	}
	require.NoError(t, json.Unmarshal(inv.Data, &b))
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/teams/invitations/accept", member, map[string]any{"token": b.Token}).HTTPStatus)

	memberCreate := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/api-keys", teamID), member, map[string]any{"name": "blocked"})
	require.Equal(t, http.StatusForbidden, memberCreate.HTTPStatus, "message=%s", memberCreate.Message)
	require.Equal(t, "TEAM_FORBIDDEN", memberCreate.Reason)

	ownerCreate := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/api-keys", teamID), owner, map[string]any{"name": "owner-ok"})
	require.Equal(t, http.StatusOK, ownerCreate.HTTPStatus, "message=%s", ownerCreate.Message)

	// 关闭开关后 owner 仍可改回 true（owner 权限）
	patch := f.do(http.MethodPatch, fmt.Sprintf("/api/v1/teams/%d", teamID), owner, map[string]any{
		"allow_member_key_creation": true,
	})
	require.Equal(t, http.StatusOK, patch.HTTPStatus, "message=%s", patch.Message)
	memberCreate2 := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/api-keys", teamID), member, map[string]any{"name": "now-allowed"})
	require.Equal(t, http.StatusOK, memberCreate2.HTTPStatus, "message=%s", memberCreate2.Message)
}
