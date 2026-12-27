//go:build integration

package handler_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/server/routes"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// TestGC320RouteStatesProbe3 补探：三态缺口补齐场景（用户面 DENY/INVALID 缺口 + 管理端真实 adminAuth 401）。
func TestGC320RouteStatesProbe3(t *testing.T) {
	probeLog = nil
	f := newGC320TeamFixture(t)
	gc320RunRouteStateScenario3(t, f)

	probeLog = nil
	db := openGC320TeamDB(t)
	defer db.Close()
	af := newGC320AdminAuthFixture(t, db)
	gc320RunAdminAuthDenyScenario(t, af)
}

func openGC320TeamDB(t *testing.T) *sql.DB {
	t.Helper()
	f := newGC320TeamFixture(t)
	return f.db
}

// newGC320AdminAuthFixture 用真实 middleware.NewAdminAuthMiddleware 挂载管理端团队路由（未带凭证应 401），
// 不挂用户面路由，避免与其它 fixture 的重复注册冲突。
func newGC320AdminAuthFixture(t *testing.T, db *sql.DB) *gc320TeamFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	repo := repository.NewTeamCollaborationRepository(db)
	svc := service.NewTeamService(repo, nil)
	h := &handler.Handlers{
		Team:      handler.NewTeamCollaborationHandler(svc),
		AdminTeam: handler.NewAdminTeamHandler(svc),
	}
	engine := gin.New()
	engine.Use(gin.Recovery())
	gc320InstallMatchedRouteRecorder(engine)
	// 真实 adminAuth 挂在引擎层：本 fixture 只注册管理端团队路由，未带凭证一律 401。
	engine.Use(gin.HandlerFunc(middleware.NewAdminAuthMiddleware(nil, nil, nil, nil)))
	v1 := engine.Group("/api/v1")
	routes.RegisterAdminTeamRoutesForTest(v1, h)
	return &gc320TeamFixture{t: t, db: db, engine: engine}
}

// probeAdminAuth 发一次管理端请求，按真实 adminAuth 的响应体（code=字符串）记录 reason。
func (f *gc320TeamFixture) probeAdminAuth(label, method, path string, userID int64, body any) routeState {
	f.t.Helper()
	out := f.do(method, path, userID, body)
	reason := out.Reason
	if reason == "" {
		var shaped struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		if json.Unmarshal([]byte(out.raw), &shaped) == nil && shaped.Code != "" {
			reason = shaped.Code
		}
	}
	if reason == "" {
		reason = "-"
	}
	template := out.MatchedRoute
	if template == "" {
		template = "UNMATCHED " + gc320NormalizePath(path)
	}
	f.t.Logf("PROBE|%s|%s %s|tpl=%s|uid=%d|status=%d|reason=%s|rawlen=%d",
		label, method, path, template, userID, out.HTTPStatus, reason, len(out.raw))
	st := routeState{label: label, method: method, path: template, query: gc320NormalizeQuery(path), userID: userID, status: out.HTTPStatus, reason: reason}
	probeLog = append(probeLog, st)
	return st
}

// gc320RunRouteStateScenario3 补齐 main/extra 场景未覆盖的第三态：
//   - 用户面：列表/读接口的 INVALID（无效团队 id）、写接口缺失的 DENY（非成员/非 owner）；
//   - 管理端：真实 adminAuth 未认证 401（DENY）与查询参数/路径反例（INVALID）。
func gc320RunRouteStateScenario3(t *testing.T, f *gc320TeamFixture) {
	owner, _ := f.createUser("s3_owner")
	member, _ := f.createUser("s3_member")
	outsider, _ := f.createUser("s3_outsider")
	invitee, inviteeEmail := f.createUser("s3_invitee")
	owner2, _ := f.createUser("s3_owner2")
	for _, u := range []int64{owner, member, outsider, invitee, owner2} {
		require.NoError(t, f.setBalance(u, "100.00000000"))
	}

	// POST /api/v1/teams：OK（成功建团队） + INVALID（空 name）
	_, createOut := f.probeRaw("OK-CREATE", http.MethodPost, "/api/v1/teams", owner, map[string]any{"name": "S3 Team"})
	teamID := gc320TeamID(t, createOut)
	defer f.cleanupTeam(teamID)
	f.probe("BAD-NAME", http.MethodPost, "/api/v1/teams", owner, map[string]any{"name": ""})
	teamB := gc320TeamID(t, f.do(http.MethodPost, "/api/v1/teams", owner2, map[string]any{"name": "S3 Team B"}))
	defer f.cleanupTeam(teamB)

	f.joinTeam(t, teamID, owner, member)

	// POST /teams/:id/invitations：OK（link） + INVALID（非法 role）
	_, linkOut := f.probeRaw("OK-INVITE", http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/invitations", teamID), owner, map[string]any{
		"invite_type": "link", "role": "member", "max_uses": 2,
	})
	var linkBody struct {
		Invitation struct {
			ID int64 `json:"id"`
		} `json:"invitation"`
	}
	require.NoError(t, json.Unmarshal(linkOut.Data, &linkBody))
	f.probe("BAD-ROLE", http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/invitations", teamID), owner, map[string]any{
		"invite_type": "link", "role": "owner",
	})

	// POST /teams/invitations/:invite_id/decline：OK（目标用户拒绝） + INVALID（不存在邀请）
	directInv := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/invitations", teamID), owner, map[string]any{
		"invite_type": "direct", "invitee_email": inviteeEmail, "role": "member",
	})
	require.Equal(t, http.StatusOK, directInv.HTTPStatus, "direct invite: %s", directInv.Message)
	var directBody struct {
		Invitation struct {
			ID int64 `json:"id"`
		} `json:"invitation"`
	}
	require.NoError(t, json.Unmarshal(directInv.Data, &directBody))
	f.probe("OK-DECLINE", http.MethodPost, fmt.Sprintf("/api/v1/teams/invitations/%d/decline", directBody.Invitation.ID), invitee, nil)
	f.probe("BAD-DECLINE", http.MethodPost, "/api/v1/teams/invitations/999999999/decline", invitee, nil)

	// GET /teams/invitations/mine：DENY（个人 API Key）
	f.probe("PERSONAL-AK-MINE", http.MethodGet, "/api/v1/teams/invitations/mine", invitee, nil,
		func(r *http.Request) { r.Header.Set("X-GC320-Auth-Method", "apikey") })

	// GET /teams/:id/usage/summary：DENY（非成员） + INVALID（非法日期）
	f.probe("NONMEMBER-SUMMARY", http.MethodGet, fmt.Sprintf("/api/v1/teams/%d/usage/summary", teamID), outsider, nil)
	f.probe("BAD-DATE-SUMMARY", http.MethodGet, fmt.Sprintf("/api/v1/teams/%d/usage/summary?start_date=bad", teamID), owner, nil)
	// GET /teams/:id/usage/members：DENY（非成员）
	f.probe("NONMEMBER-MEMBERS-USAGE", http.MethodGet, fmt.Sprintf("/api/v1/teams/%d/usage/members", teamID), outsider, nil)

	// 读接口 INVALID：不存在的团队 id
	badTeam := int64(999999999)
	f.probe("BAD-TEAM-KEYS", http.MethodGet, fmt.Sprintf("/api/v1/teams/%d/api-keys", badTeam), owner, nil)
	f.probe("BAD-TEAM-INVITATIONS", http.MethodGet, fmt.Sprintf("/api/v1/teams/%d/invitations", badTeam), owner, nil)
	f.probe("BAD-TEAM-LEDGER", http.MethodGet, fmt.Sprintf("/api/v1/teams/%d/wallet/ledger", badTeam), owner, nil)

	// 写接口缺失的 DENY / INVALID
	f.probe("BAD-TEAM-DISSOLVE", http.MethodDelete, fmt.Sprintf("/api/v1/teams/%d", badTeam), owner, nil)
	f.probe("BAD-MEMBER-ID-PATCH", http.MethodPatch, fmt.Sprintf("/api/v1/teams/%d/members/abc", teamID), owner, map[string]any{"quota_limit": 1})
	f.probe("PATCH-STATUS-REMOVED", http.MethodPatch, fmt.Sprintf("/api/v1/teams/%d/members/%d", teamID, member), owner, map[string]any{"status": "removed"})
	f.probe("BAD-MEMBER-ID-RESET", http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/members/abc/reset-quota", teamID), owner, nil)
	f.probe("BAD-MEMBER-ID-REMOVE", http.MethodDelete, fmt.Sprintf("/api/v1/teams/%d/members/abc", teamID), owner, nil)
	f.probe("NONMEMBER-LEAVE", http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/leave", teamID), outsider, nil)
	f.probe("MEMBER-WITHDRAW", http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/wallet/withdraw", teamID), member, map[string]any{"amount": 1, "ref_id": "s3-m-wd"})

	mkResp := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/api-keys", teamID), member, map[string]any{"name": "s3-key"})
	require.Equal(t, http.StatusOK, mkResp.HTTPStatus, "member key: %s", mkResp.Message)
	var mk struct {
		APIKey struct {
			ID int64 `json:"id"`
		} `json:"api_key"`
	}
	require.NoError(t, json.Unmarshal(mkResp.Data, &mk))
	f.probe("NONMEMBER-DELETE-KEY", http.MethodDelete, fmt.Sprintf("/api/v1/teams/%d/api-keys/%d", teamID, mk.APIKey.ID), outsider, nil)
	f.probe("MEMBER-REVOKE-INVITE", http.MethodDelete, fmt.Sprintf("/api/v1/teams/%d/invitations/%d", teamID, linkBody.Invitation.ID), member, nil)
	f.probe("PERSONAL-AK-ACCEPT", http.MethodPost, "/api/v1/teams/invitations/accept", owner, map[string]any{"token": "abc"},
		func(r *http.Request) { r.Header.Set("X-GC320-Auth-Method", "apikey") })

	// 管理端 INVALID（查询参数/路径反例，不存在的团队对列表型读取按合同返回 200，另行标注不适用）
	f.probe("ADMIN-BAD-STATUS-FILTER", http.MethodGet, "/api/v1/admin/teams?status=bogus", 1, nil)
	f.probe("ADMIN-BAD-DATE-USAGE", http.MethodGet, fmt.Sprintf("/api/v1/admin/teams/%d/usage?start_date=bad", teamID), 1, nil)
	f.probe("ADMIN-BAD-DATE-SUMMARY", http.MethodGet, fmt.Sprintf("/api/v1/admin/teams/%d/usage/summary?start_date=bad", teamID), 1, nil)
	f.probe("ADMIN-BAD-MEMBER-ID", http.MethodDelete, fmt.Sprintf("/api/v1/admin/teams/%d/members/abc", teamID), 1, nil)
	f.probe("ADMIN-BAD-ID-MEMBERS", http.MethodGet, "/api/v1/admin/teams/abc/members", 1, nil)
	f.probe("ADMIN-BAD-ID-LEDGER", http.MethodGet, "/api/v1/admin/teams/abc/ledger", 1, nil)
	f.probe("ADMIN-BAD-USER-ID", http.MethodGet, "/api/v1/admin/users/abc/teams", 1, nil)
}

// gc320RunAdminAuthDenyScenario 对 11 条管理端团队路由发未带凭证请求，验证真实 adminAuth 返回 401。
func gc320RunAdminAuthDenyScenario(t *testing.T, f *gc320TeamFixture) {
	const team = int64(1)
	f.probeAdminAuth("DENY", http.MethodGet, "/api/v1/admin/teams", 1, nil)
	f.probeAdminAuth("DENY", http.MethodGet, fmt.Sprintf("/api/v1/admin/teams/%d", team), 1, nil)
	f.probeAdminAuth("DENY", http.MethodPut, fmt.Sprintf("/api/v1/admin/teams/%d", team), 1, map[string]any{"max_api_keys": 2})
	f.probeAdminAuth("DENY", http.MethodPost, fmt.Sprintf("/api/v1/admin/teams/%d/status", team), 1, map[string]any{"status": "active"})
	f.probeAdminAuth("DENY", http.MethodPost, fmt.Sprintf("/api/v1/admin/teams/%d/balance", team), 1, map[string]any{"amount": 1, "ref_id": "deny-adj"})
	f.probeAdminAuth("DENY", http.MethodGet, fmt.Sprintf("/api/v1/admin/teams/%d/members", team), 1, nil)
	f.probeAdminAuth("DENY", http.MethodDelete, fmt.Sprintf("/api/v1/admin/teams/%d/members/%d", team, 2), 1, nil)
	f.probeAdminAuth("DENY", http.MethodGet, fmt.Sprintf("/api/v1/admin/teams/%d/usage", team), 1, nil)
	f.probeAdminAuth("DENY", http.MethodGet, fmt.Sprintf("/api/v1/admin/teams/%d/usage/summary", team), 1, nil)
	f.probeAdminAuth("DENY", http.MethodGet, fmt.Sprintf("/api/v1/admin/teams/%d/ledger", team), 1, nil)
	f.probeAdminAuth("DENY", http.MethodDelete, fmt.Sprintf("/api/v1/admin/teams/%d", team), 1, nil)
	f.probeAdminAuth("DENY", http.MethodGet, fmt.Sprintf("/api/v1/admin/users/%d/teams", 1), 1, nil)
	_ = strings.TrimSpace("")
	_ = context.Background()
}
