//go:build integration

package handler_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/server/routes"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

// GC320 团队协作域行为测试（TC01–TC04 首个可用闭环 + 邀请只消费一次）。
// 真实 PostgreSQL（隔离库，见 GC320_TEAM_DATABASE_URL）+ 真实 Gin 路由（routes.RegisterTeamRoutes）。
// 运行：(cd backend && GC320_TEAM_DATABASE_URL=... go test -tags=integration -count=1 -v -run '^TestGC320TC[0-9]+$' ./internal/handler)

const gc320TeamDefaultDSN = "postgres://postgres@127.0.0.1:55440/gc320_team?sslmode=disable"

type gc320TeamFixture struct {
	t        *testing.T
	db       *sql.DB
	engine   *gin.Engine
	settings *service.SettingService
	seq      int
}

// newGC320TeamFixtureForDB 复用外部已开好的 PG 连接（计费测试共享同一隔离库）。
func newGC320TeamFixtureForDB(t *testing.T, db *sql.DB) *gc320TeamFixture {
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
	engine.Use(func(c *gin.Context) {
		if raw := c.GetHeader("X-GC320-User-ID"); raw != "" {
			var uid int64
			_, _ = fmt.Sscanf(raw, "%d", &uid)
			c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: uid})
		}
		if method := c.GetHeader("X-GC320-Auth-Method"); method != "" {
			c.Set("auth_method", method)
		}
		c.Next()
	})
	v1 := engine.Group("/api/v1")
	routes.RegisterTeamRoutes(v1, h, nil, nil, nil, nil, nil)
	routes.RegisterAdminTeamRoutesForTest(v1, h)
	return &gc320TeamFixture{t: t, db: db, engine: engine}
}

func newGC320TeamFixture(t *testing.T) *gc320TeamFixture {
	t.Helper()
	return newGC320TeamFixtureOpts(t, nil, nil)
}

// newGC320TeamFixtureOpts 允许注入 SettingService（团队开关测试）并复用同一套路由装配。
func newGC320TeamFixtureOpts(t *testing.T, db *sql.DB, settingSvc *service.SettingService) *gc320TeamFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)

	owned := false
	if db == nil {
		dsn := strings.TrimSpace(os.Getenv("GC320_TEAM_DATABASE_URL"))
		if dsn == "" {
			dsn = gc320TeamDefaultDSN
		}
		var err error
		db, err = sql.Open("postgres", dsn)
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
		defer cancel()
		require.NoError(t, db.PingContext(ctx))
		require.NoError(t, repository.ApplyMigrations(ctx, db), "apply migrations on gc320_team")
		owned = true
	}
	_ = owned

	repo := repository.NewTeamCollaborationRepository(db)
	svc := service.NewTeamService(repo, settingSvc)
	h := &handler.Handlers{
		Team:      handler.NewTeamCollaborationHandler(svc),
		AdminTeam: handler.NewAdminTeamHandler(svc),
	}

	engine := gin.New()
	engine.Use(gin.Recovery())
	gc320InstallMatchedRouteRecorder(engine)
	engine.Use(func(c *gin.Context) {
		if raw := c.GetHeader("X-GC320-User-ID"); raw != "" {
			var uid int64
			_, _ = fmt.Sscanf(raw, "%d", &uid)
			c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: uid})
		}
		if method := c.GetHeader("X-GC320-Auth-Method"); method != "" {
			c.Set("auth_method", method)
		}
		c.Next()
	})
	v1 := engine.Group("/api/v1")
	routes.RegisterTeamRoutes(v1, h, nil, nil, nil, nil, nil)
	// 管理端团队路由：admin 组（真实网关用 adminAuth；测试用同一假中间件模拟已认证主体）
	routes.RegisterAdminTeamRoutesForTest(v1, h)

	return &gc320TeamFixture{t: t, db: db, engine: engine, settings: settingSvc}
}

// gc320Resp 统一响应封装：保留原始 body 供脱敏断言（String()）与结构化字段。
type gc320Resp struct {
	HTTPStatus int             `json:"-"`
	Code       int             `json:"code"`
	Message    string          `json:"message"`
	Reason     string          `json:"reason"`
	Data       json.RawMessage `json:"data"`
	raw        string
	// MatchedRoute 是本次请求被真实 Gin 路由树匹配到的模板（c.FullPath()）；空串表示未匹配。
	MatchedRoute string
}

// String 返回原始响应体，用于「不得泄露明文」类断言。
func (r gc320Resp) String() string { return r.raw }

func (f *gc320TeamFixture) do(method, path string, userID int64, body any, opts ...func(*http.Request)) gc320Resp {
	f.t.Helper()
	var reader *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		require.NoError(f.t, err)
		reader = bytes.NewReader(raw)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	if userID > 0 {
		req.Header.Set("X-GC320-User-ID", fmt.Sprintf("%d", userID))
	}
	for _, opt := range opts {
		opt(req)
	}
	rec := &gc320MatchedRoute{}
	req = req.WithContext(context.WithValue(req.Context(), gc320MatchedRouteCtx{}, rec))
	w := httptest.NewRecorder()
	f.engine.ServeHTTP(w, req)
	out := gc320Resp{HTTPStatus: w.Code, raw: w.Body.String(), MatchedRoute: rec.template}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return out
}

func (f *gc320TeamFixture) createUser(tag string) (int64, string) {
	f.t.Helper()
	f.seq++
	email := fmt.Sprintf("gc320_%s_%d_%d@example.com", tag, time.Now().UnixNano(), f.seq)
	var id int64
	err := f.db.QueryRow(
		`INSERT INTO users (email, password_hash, role, status, username)
		 VALUES ($1, 'x', 'user', 'active', $2) RETURNING id`,
		email, "u-"+tag,
	).Scan(&id)
	require.NoError(f.t, err)
	return id, email
}

func (f *gc320TeamFixture) cleanupTeam(teamID int64) {
	if teamID <= 0 {
		return
	}
	// 按外键顺序清理本用例产生的团队（仅测试库）。
	_, _ = f.db.Exec(`DELETE FROM team_invitations WHERE team_id = $1`, teamID)
	_, _ = f.db.Exec(`DELETE FROM team_members WHERE team_id = $1`, teamID)
	_, _ = f.db.Exec(`DELETE FROM team_wallet_ledger WHERE team_id = $1`, teamID)
	_, _ = f.db.Exec(`DELETE FROM team_usage_daily WHERE team_id = $1`, teamID)
	_, _ = f.db.Exec(`DELETE FROM teams WHERE id = $1`, teamID)
}

func gc320TeamID(t *testing.T, resp gc320Resp) int64 {
	t.Helper()
	require.Equal(t, http.StatusOK, resp.HTTPStatus, "body=%s", string(resp.Data))
	var detail struct {
		ID int64 `json:"id"`
	}
	require.NoError(t, json.Unmarshal(resp.Data, &detail))
	require.Greater(t, detail.ID, int64(0))
	return detail.ID
}

// TestGC320TC01 原交互身份建团队：返回 team detail（owner 自动成为唯一 owner 成员）。
func TestGC320TC01(t *testing.T) {
	f := newGC320TeamFixture(t)
	owner, _ := f.createUser("tc01_owner")

	resp := f.do(http.MethodPost, "/api/v1/teams", owner, map[string]any{"name": "TC01 Team"})
	require.Equal(t, http.StatusOK, resp.HTTPStatus, "message=%s", resp.Message)
	require.Equal(t, 0, resp.Code)
	teamID := gc320TeamID(t, resp)
	defer f.cleanupTeam(teamID)

	var detail struct {
		Name        string  `json:"name"`
		OwnerUserID int64   `json:"owner_user_id"`
		Status      string  `json:"status"`
		MyRole      string  `json:"my_role"`
		MyStatus    string  `json:"my_status"`
		MemberCount int64   `json:"member_count"`
		Balance     float64 `json:"balance"`
	}
	require.NoError(t, json.Unmarshal(resp.Data, &detail))
	require.Equal(t, "TC01 Team", detail.Name)
	require.Equal(t, owner, detail.OwnerUserID)
	require.Equal(t, service.TeamStatusActive, detail.Status)
	require.Equal(t, service.TeamRoleOwner, detail.MyRole)
	require.Equal(t, service.TeamMemberStatusActive, detail.MyStatus)
	require.Equal(t, int64(1), detail.MemberCount)
	require.InDelta(t, 0, detail.Balance, 1e-9, "new team starts with zero independent wallet")

	// owner 成员行唯一
	var role string
	var teamCount int
	require.NoError(t, f.db.QueryRow(
		`SELECT COUNT(*), COALESCE(MIN(role), '') FROM team_members WHERE team_id = $1 AND deleted_at IS NULL`,
		teamID,
	).Scan(&teamCount, &role))
	require.Equal(t, 1, teamCount)
	require.Equal(t, service.TeamRoleOwner, role)

	// 空名称被拒（无效输入）
	bad := f.do(http.MethodPost, "/api/v1/teams", owner, map[string]any{"name": "   "})
	require.Equal(t, http.StatusBadRequest, bad.HTTPStatus)
	require.Equal(t, "TEAM_INVALID_INPUT", bad.Reason)
}

// TestGC320TC02 读自己的团队：只返回自己 active 成员关系命中的团队，不串他人团队。
func TestGC320TC02(t *testing.T) {
	f := newGC320TeamFixture(t)
	ownerA, _ := f.createUser("tc02_ownerA")
	ownerB, _ := f.createUser("tc02_ownerB")

	respA := f.do(http.MethodPost, "/api/v1/teams", ownerA, map[string]any{"name": "TC02 Team A"})
	teamA := gc320TeamID(t, respA)
	defer f.cleanupTeam(teamA)
	respB := f.do(http.MethodPost, "/api/v1/teams", ownerB, map[string]any{"name": "TC02 Team B"})
	teamB := gc320TeamID(t, respB)
	defer f.cleanupTeam(teamB)

	listA := f.do(http.MethodGet, "/api/v1/teams", ownerA, nil)
	require.Equal(t, http.StatusOK, listA.HTTPStatus, "message=%s", listA.Message)
	var itemsA struct {
		Items []struct {
			ID      int64    `json:"id"`
			MyRole  string   `json:"my_role"`
			Balance *float64 `json:"balance"`
		} `json:"items"`
	}
	require.NoError(t, json.Unmarshal(listA.Data, &itemsA))
	idsA := make([]int64, 0, len(itemsA.Items))
	for _, it := range itemsA.Items {
		idsA = append(idsA, it.ID)
		if it.ID == teamA {
			require.Equal(t, service.TeamRoleOwner, it.MyRole)
			require.NotNil(t, it.Balance, "owner sees balance")
		}
	}
	require.Contains(t, idsA, teamA)
	require.NotContains(t, idsA, teamB, "ownerA must not see ownerB's team")

	// 读自己的团队详情成功
	getA := f.do(http.MethodGet, fmt.Sprintf("/api/v1/teams/%d", teamA), ownerA, nil)
	require.Equal(t, http.StatusOK, getA.HTTPStatus)

	// 不存在的团队 → TEAM_NOT_FOUND
	missing := f.do(http.MethodGet, "/api/v1/teams/999999999", ownerA, nil)
	require.Equal(t, http.StatusNotFound, missing.HTTPStatus)
	require.Equal(t, "TEAM_NOT_FOUND", missing.Reason)
}

// TestGC320TC03 无权跨团队访问：非成员读他人团队一律 403 TEAM_NOT_MEMBER，且不泄露数据。
func TestGC320TC03(t *testing.T) {
	f := newGC320TeamFixture(t)
	owner, _ := f.createUser("tc03_owner")
	outsider, _ := f.createUser("tc03_outsider")

	resp := f.do(http.MethodPost, "/api/v1/teams", owner, map[string]any{"name": "TC03 Secret Team"})
	teamID := gc320TeamID(t, resp)
	defer f.cleanupTeam(teamID)

	for _, path := range []string{
		fmt.Sprintf("/api/v1/teams/%d", teamID),
		fmt.Sprintf("/api/v1/teams/%d/members", teamID),
		fmt.Sprintf("/api/v1/teams/%d/invitations", teamID),
	} {
		out := f.do(http.MethodGet, path, outsider, nil)
		require.Equal(t, http.StatusForbidden, out.HTTPStatus, "path=%s message=%s", path, out.Message)
		require.Equal(t, "TEAM_NOT_MEMBER", out.Reason, "path=%s", path)
	}

	// 非成员不能改团队、不能改成员、不能邀人
	patch := f.do(http.MethodPatch, fmt.Sprintf("/api/v1/teams/%d", teamID), outsider, map[string]any{"name": "hijack"})
	require.Equal(t, http.StatusForbidden, patch.HTTPStatus)
	inv := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/invitations", teamID), outsider, map[string]any{
		"invite_type": "link", "role": "member",
	})
	require.Equal(t, http.StatusForbidden, inv.HTTPStatus, "message=%s", inv.Message)

	// 个人接口密钥（非交互式凭证）一律 403 PERSONAL_API_KEY_FORBIDDEN
	uak := f.do(http.MethodGet, "/api/v1/teams", owner, nil, func(r *http.Request) {
		r.Header.Set("X-GC320-Auth-Method", service.PersonalAPIKeyAuthMethod)
	})
	require.Equal(t, http.StatusForbidden, uak.HTTPStatus)
	require.Equal(t, "PERSONAL_API_KEY_FORBIDDEN", uak.Reason)
	uakCreate := f.do(http.MethodPost, "/api/v1/teams", owner, map[string]any{"name": "uak"}, func(r *http.Request) {
		r.Header.Set("X-GC320-Auth-Method", service.PersonalAPIKeyAuthMethod)
	})
	require.Equal(t, http.StatusForbidden, uakCreate.HTTPStatus)
	require.Equal(t, "PERSONAL_API_KEY_FORBIDDEN", uakCreate.Reason)

	// 未认证（无身份）→ 401
	anon := f.do(http.MethodGet, "/api/v1/teams", 0, nil)
	require.Equal(t, http.StatusUnauthorized, anon.HTTPStatus)
}

// TestGC320TC04 邀请只消费一次：直邀一次性、过期/撤回/错目标都拒，同一成员重试只读回；一次有效邀请不能造成重复成员。
func TestGC320TC04(t *testing.T) {
	f := newGC320TeamFixture(t)
	owner, _ := f.createUser("tc04_owner")
	invitee, inviteeEmail := f.createUser("tc04_invitee")
	other, _ := f.createUser("tc04_other")

	resp := f.do(http.MethodPost, "/api/v1/teams", owner, map[string]any{"name": "TC04 Invite Team"})
	teamID := gc320TeamID(t, resp)
	defer f.cleanupTeam(teamID)

	// 1) 直邀：必填邮箱、默认一次性
	created := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/invitations", teamID), owner, map[string]any{
		"invite_type":   "direct",
		"invitee_email": inviteeEmail,
		"role":          "member",
	})
	require.Equal(t, http.StatusOK, created.HTTPStatus, "message=%s", created.Message)
	var createdBody struct {
		Token      string `json:"token"`
		Invitation struct {
			ID        int64  `json:"id"`
			MaxUses   int    `json:"max_uses"`
			UsedCount int    `json:"used_count"`
			Status    string `json:"status"`
		} `json:"invitation"`
	}
	require.NoError(t, json.Unmarshal(created.Data, &createdBody))
	require.True(t, strings.HasPrefix(createdBody.Token, "tinv_"), "raw token only returned once")
	require.Equal(t, 1, createdBody.Invitation.MaxUses)
	require.Equal(t, 0, createdBody.Invitation.UsedCount)
	require.Equal(t, service.TeamInviteStatusPending, createdBody.Invitation.Status)
	inviteID := createdBody.Invitation.ID

	// 2) 预览：目标本人看到 valid=true；他人看到 wrong target
	previewOwner := f.do(http.MethodGet, "/api/v1/teams/invitations/preview?token="+createdBody.Token, 0, nil)
	require.Equal(t, http.StatusOK, previewOwner.HTTPStatus, "message=%s", previewOwner.Message)
	var prev struct {
		Valid         bool   `json:"valid"`
		InvalidReason string `json:"invalid_reason"`
		AlreadyMember bool   `json:"already_member"`
		TeamID        int64  `json:"team_id"`
		Role          string `json:"role"`
	}
	require.NoError(t, json.Unmarshal(previewOwner.Data, &prev))
	require.True(t, prev.Valid, "anonymous preview of pending invite is valid")
	require.Equal(t, teamID, prev.TeamID)
	require.Equal(t, service.TeamRoleMember, prev.Role)

	previewWrong := f.do(http.MethodGet, "/api/v1/teams/invitations/preview?token="+createdBody.Token, other, nil)
	require.Equal(t, http.StatusOK, previewWrong.HTTPStatus)
	require.NoError(t, json.Unmarshal(previewWrong.Data, &prev))
	require.False(t, prev.Valid)
	require.Equal(t, "TEAM_INVITATION_WRONG_TARGET", prev.InvalidReason)

	// 3) 错目标接受被拒（不能消费邀请）
	wrongAccept := f.do(http.MethodPost, "/api/v1/teams/invitations/accept", other, map[string]any{"token": createdBody.Token})
	require.Equal(t, http.StatusForbidden, wrongAccept.HTTPStatus, "message=%s", wrongAccept.Message)
	require.Equal(t, "TEAM_INVITATION_WRONG_TARGET", wrongAccept.Reason)

	// 4) 本人第一次接受成功
	accept := f.do(http.MethodPost, "/api/v1/teams/invitations/accept", invitee, map[string]any{"token": createdBody.Token})
	require.Equal(t, http.StatusOK, accept.HTTPStatus, "message=%s", accept.Message)
	var member struct {
		TeamID int64  `json:"team_id"`
		UserID int64  `json:"user_id"`
		Role   string `json:"role"`
		Status string `json:"status"`
	}
	require.NoError(t, json.Unmarshal(accept.Data, &member))
	require.Equal(t, teamID, member.TeamID)
	require.Equal(t, invitee, member.UserID)
	require.Equal(t, service.TeamRoleMember, member.Role)
	require.Equal(t, service.TeamMemberStatusActive, member.Status)

	// 邀请已被消费：status=accepted, used_count=1
	var invStatus string
	var used int
	require.NoError(t, f.db.QueryRow(`SELECT status, used_count FROM team_invitations WHERE id = $1`, inviteID).Scan(&invStatus, &used))
	require.Equal(t, service.TeamInviteStatusAccepted, invStatus)
	require.Equal(t, 1, used)

	// 5) 第二次接受同一令牌只回读原成员，不重复消费。
	again := f.do(http.MethodPost, "/api/v1/teams/invitations/accept", invitee, map[string]any{"token": createdBody.Token})
	require.Equal(t, http.StatusOK, again.HTTPStatus, "message=%s", again.Message)
	require.JSONEq(t, string(accept.Data), string(again.Data))
	byID := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/invitations/%d/accept", inviteID), invitee, nil)
	require.Equal(t, http.StatusOK, byID.HTTPStatus)
	require.JSONEq(t, string(accept.Data), string(byID.Data))
	wrongRetry := f.do(http.MethodPost, "/api/v1/teams/invitations/accept", other, map[string]any{"token": createdBody.Token})
	require.Equal(t, http.StatusBadRequest, wrongRetry.HTTPStatus)
	require.Equal(t, "TEAM_INVITATION_INVALID", wrongRetry.Reason)
	require.NoError(t, f.db.QueryRow(`SELECT used_count FROM team_invitations WHERE id = $1`, inviteID).Scan(&used))
	require.Equal(t, 1, used)
	var memberCount int
	require.NoError(t, f.db.QueryRow(`SELECT COUNT(*) FROM team_members WHERE team_id = $1 AND user_id = $2 AND deleted_at IS NULL`, teamID, invitee).Scan(&memberCount))
	require.Equal(t, 1, memberCount, "one invitation produces exactly one membership")

	// 6) 被消费后预览不再 valid
	previewAfter := f.do(http.MethodGet, "/api/v1/teams/invitations/preview?token="+createdBody.Token, 0, nil)
	require.Equal(t, http.StatusOK, previewAfter.HTTPStatus)
	require.NoError(t, json.Unmarshal(previewAfter.Data, &prev))
	require.False(t, prev.Valid)
	require.Equal(t, "INVITATION_ACCEPTED", prev.InvalidReason)

	// 7) 新成员可以看到自己所在的团队，且角色是 member、余额不可见
	list := f.do(http.MethodGet, "/api/v1/teams", invitee, nil)
	require.Equal(t, http.StatusOK, list.HTTPStatus)
	var listBody struct {
		Items []struct {
			ID      int64    `json:"id"`
			MyRole  string   `json:"my_role"`
			Balance *float64 `json:"balance"`
		} `json:"items"`
	}
	require.NoError(t, json.Unmarshal(list.Data, &listBody))
	found := false
	for _, it := range listBody.Items {
		if it.ID == teamID {
			found = true
			require.Equal(t, service.TeamRoleMember, it.MyRole)
			require.Nil(t, it.Balance, "member does not see team balance")
		}
	}
	require.True(t, found, "invitee joined team must appear in own list")

	// 8) 撤回：新建链接邀请后 owner 撤回，令牌立即失效；被撤回不能再接受
	linkCreated := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/invitations", teamID), owner, map[string]any{
		"invite_type": "link",
		"role":        "member",
		"max_uses":    5,
	})
	require.Equal(t, http.StatusOK, linkCreated.HTTPStatus, "message=%s", linkCreated.Message)
	var linkBody struct {
		Token      string `json:"token"`
		Invitation struct {
			ID int64 `json:"id"`
		} `json:"invitation"`
	}
	require.NoError(t, json.Unmarshal(linkCreated.Data, &linkBody))
	require.Equal(t, 5, func() int {
		var maxUses int
		require.NoError(t, f.db.QueryRow(`SELECT max_uses FROM team_invitations WHERE id = $1`, linkBody.Invitation.ID).Scan(&maxUses))
		return maxUses
	}())

	revoke := f.do(http.MethodDelete, fmt.Sprintf("/api/v1/teams/%d/invitations/%d", teamID, linkBody.Invitation.ID), owner, nil)
	require.Equal(t, http.StatusOK, revoke.HTTPStatus, "message=%s", revoke.Message)

	// 撤回后他人不能再用该链接
	afterRevoke := f.do(http.MethodPost, "/api/v1/teams/invitations/accept", other, map[string]any{"token": linkBody.Token})
	require.Equal(t, http.StatusBadRequest, afterRevoke.HTTPStatus, "message=%s", afterRevoke.Message)
	require.Equal(t, "TEAM_INVITATION_INVALID", afterRevoke.Reason)

	// 9) 被移除的成员刷新列表即失去访问（撤销后 API 同步失去）
	remove := f.do(http.MethodDelete, fmt.Sprintf("/api/v1/teams/%d/members/%d", teamID, invitee), owner, nil)
	require.Equal(t, http.StatusOK, remove.HTTPStatus, "message=%s", remove.Message)
	afterRemove := f.do(http.MethodGet, fmt.Sprintf("/api/v1/teams/%d", teamID), invitee, nil)
	require.Equal(t, http.StatusForbidden, afterRemove.HTTPStatus)
	require.Equal(t, "TEAM_NOT_MEMBER", afterRemove.Reason)
}

// TestGC320TC05 并发只消费一次：两个不同用户同时接受同一 max_uses=1 链接邀请，
// 恰好一人成功；同一用户的直邀并发接受不会产生重复成员行。
func TestGC320TC05(t *testing.T) {
	f := newGC320TeamFixture(t)
	owner, _ := f.createUser("tc05_owner")
	userA, _ := f.createUser("tc05_a")
	userB, _ := f.createUser("tc05_b")
	invitee, inviteeEmail := f.createUser("tc05_invitee")

	resp := f.do(http.MethodPost, "/api/v1/teams", owner, map[string]any{"name": "TC05 Race Team"})
	teamID := gc320TeamID(t, resp)
	defer f.cleanupTeam(teamID)

	link := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/invitations", teamID), owner, map[string]any{
		"invite_type": "link",
		"role":        "member",
		"max_uses":    1,
	})
	require.Equal(t, http.StatusOK, link.HTTPStatus, "message=%s", link.Message)
	var linkBody struct {
		Token      string `json:"token"`
		Invitation struct {
			ID int64 `json:"id"`
		} `json:"invitation"`
	}
	require.NoError(t, json.Unmarshal(link.Data, &linkBody))

	statuses := make([]int, 2)
	reasons := make([]string, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	for i, uid := range []int64{userA, userB} {
		go func(idx int, userID int64) {
			defer wg.Done()
			out := f.do(http.MethodPost, "/api/v1/teams/invitations/accept", userID, map[string]any{"token": linkBody.Token})
			statuses[idx] = out.HTTPStatus
			reasons[idx] = out.Reason
		}(i, uid)
	}
	wg.Wait()

	successes := 0
	for i := range statuses {
		if statuses[i] == http.StatusOK {
			successes++
		} else {
			require.Equal(t, http.StatusBadRequest, statuses[i], "reason=%s", reasons[i])
			require.Equal(t, "TEAM_INVITATION_INVALID", reasons[i])
		}
	}
	require.Equal(t, 1, successes, "max_uses=1 link invitation must be consumed exactly once: %v %v", statuses, reasons)

	var usedCount, acceptedMembers int
	var invStatusAfterRace string
	require.NoError(t, f.db.QueryRow(`SELECT used_count, status FROM team_invitations WHERE id = $1`, linkBody.Invitation.ID).Scan(&usedCount, &invStatusAfterRace))
	require.Equal(t, 1, usedCount)
	require.Equal(t, service.TeamInviteStatusAccepted, invStatusAfterRace)
	require.NoError(t, f.db.QueryRow(
		`SELECT COUNT(*) FROM team_members WHERE team_id = $1 AND status = 'active' AND user_id IN ($2, $3) AND deleted_at IS NULL`,
		teamID, userA, userB,
	).Scan(&acceptedMembers))
	require.Equal(t, 1, acceptedMembers, "exactly one of the two concurrent acceptors becomes an active member")

	// 直邀并发接受：同一用户同时发两个接受请求，只能产生一条成员行
	direct := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/invitations", teamID), owner, map[string]any{
		"invite_type":   "direct",
		"invitee_email": inviteeEmail,
		"role":          "member",
	})
	require.Equal(t, http.StatusOK, direct.HTTPStatus, "message=%s", direct.Message)
	var directBody struct {
		Invitation struct {
			ID int64 `json:"id"`
		} `json:"invitation"`
	}
	require.NoError(t, json.Unmarshal(direct.Data, &directBody))

	dStatuses := make([]int, 2)
	dMembers := make([]string, 2)
	wg.Add(2)
	for i := 0; i < 2; i++ {
		go func(idx int) {
			defer wg.Done()
			out := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/invitations/%d/accept", directBody.Invitation.ID), invitee, nil)
			dStatuses[idx] = out.HTTPStatus
			dMembers[idx] = string(out.Data)
		}(i)
	}
	wg.Wait()
	require.Equal(t, []int{http.StatusOK, http.StatusOK}, dStatuses)
	require.JSONEq(t, dMembers[0], dMembers[1])
	require.NoError(t, f.db.QueryRow(`SELECT used_count FROM team_invitations WHERE id = $1`, directBody.Invitation.ID).Scan(&usedCount))
	require.Equal(t, 1, usedCount)

	var memberRows int
	require.NoError(t, f.db.QueryRow(
		`SELECT COUNT(*) FROM team_members WHERE team_id = $1 AND user_id = $2 AND deleted_at IS NULL`,
		teamID, invitee,
	).Scan(&memberRows))
	require.Equal(t, 1, memberRows)
}

// userBalanceFloat 便捷读取余额为 float64（kind 首项为 "team" 时读 teams.balance）。
func (f *gc320TeamFixture) userBalanceFloat(id int64, kind ...string) float64 {
	raw := f.userBalance(id, kind...)
	var out float64
	_, _ = fmt.Sscanf(raw, "%f", &out)
	return out
}

// mustParseFloat 解析 numeric::text 到 float64。
func mustParseFloat(t *testing.T, raw string) float64 {
	t.Helper()
	var out float64
	_, err := fmt.Sscanf(raw, "%f", &out)
	require.NoError(t, err, "parse %q as float", raw)
	return out
}

// joinTeam 走真实邀请/接受链路把已存在的 userID 加入团队（member 角色）。
// 直邀按邮箱定位目标账号，故用该用户自己的邮箱发起邀请。
func (f *gc320TeamFixture) joinTeam(t *testing.T, teamID, inviterID, userID int64) {
	t.Helper()
	_ = f.joinTeamToken(t, teamID, inviterID, userID)
}

// joinTeamToken 同 joinTeam，但返回本次直邀的明文令牌（供「旧邀请不能重复消费」断言）。
func (f *gc320TeamFixture) joinTeamToken(t *testing.T, teamID, inviterID, userID int64) string {
	t.Helper()
	var inviteeEmail string
	require.NoError(t, f.db.QueryRow(`SELECT email FROM users WHERE id = $1`, userID).Scan(&inviteeEmail))

	inv := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/invitations", teamID), inviterID, map[string]any{
		"invite_type": "direct", "invitee_email": inviteeEmail, "role": "member",
	})
	require.Equal(t, http.StatusOK, inv.HTTPStatus, "message=%s", inv.Message)
	var body struct {
		Token string `json:"token"`
	}
	require.NoError(t, json.Unmarshal(inv.Data, &body))
	acc := f.do(http.MethodPost, "/api/v1/teams/invitations/accept", userID, map[string]any{"token": body.Token})
	require.Equal(t, http.StatusOK, acc.HTTPStatus, "message=%s", acc.Message)
	return body.Token
}

// memberRow 读取某用户在该团队「最后一条」成员行的状态与软删时间（removed 后必须软删）。
func (f *gc320TeamFixture) memberRow(teamID, userID int64) (status string, deleted bool) {
	f.t.Helper()
	var deletedAt sql.NullTime
	require.NoError(f.t, f.db.QueryRow(
		`SELECT status, deleted_at FROM team_members
		  WHERE team_id = $1 AND user_id = $2
		  ORDER BY id DESC LIMIT 1`,
		teamID, userID,
	).Scan(&status, &deletedAt))
	return status, deletedAt.Valid
}

// activeMemberRows 统计某用户在该团队的有效成员行数（deleted_at IS NULL）。
func (f *gc320TeamFixture) activeMemberRows(teamID, userID int64) int {
	f.t.Helper()
	var n int
	require.NoError(f.t, f.db.QueryRow(
		`SELECT COUNT(*) FROM team_members WHERE team_id = $1 AND user_id = $2 AND deleted_at IS NULL`,
		teamID, userID,
	).Scan(&n))
	return n
}
