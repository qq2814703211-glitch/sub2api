//go:build integration

package handler_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// gc320MatchedRouteCtx 请求上下文键：记录本次请求被真实 Gin 匹配到的路由模板（c.FullPath()）。
type gc320MatchedRouteCtx struct{}

// gc320MatchedRoute 一次请求的匹配结果；template 为空表示未匹配到任何注册路由。
type gc320MatchedRoute struct{ template string }

// gc320InstallMatchedRouteRecorder 安装匹配模板记录中间件。
// Gin 在进入 handler 链前已写好 c.fullPath，因此中间件里 c.FullPath() 就是真实匹配模板，
// 不再用「数字段一律替换成 :id」的静态归一化猜模板。
func gc320InstallMatchedRouteRecorder(engine *gin.Engine) {
	engine.Use(func(c *gin.Context) {
		c.Next()
		if rec, ok := c.Request.Context().Value(gc320MatchedRouteCtx{}).(*gc320MatchedRoute); ok && rec != nil {
			rec.template = c.FullPath()
		}
	})
}

// routeState 三态探测记录：某路由在某身份下的实际 HTTP 状态与业务 reason。
type routeState struct {
	label  string
	method string
	path   string
	query  string
	userID int64
	status int
	reason string
}

// probe 记录一次请求的真实三态响应（opts 可选，用于注入身份/鉴权头）。
func (f *gc320TeamFixture) probe(label, method, path string, userID int64, body any, opts ...func(*http.Request)) routeState {
	st, _ := f.probeRaw(label, method, path, userID, body, opts...)
	return st
}

// probeRaw 同 probe，同时返回完整响应体供后续步骤（如拿新建资源 id）使用。
func (f *gc320TeamFixture) probeRaw(label, method, path string, userID int64, body any, opts ...func(*http.Request)) (routeState, gc320Resp) {
	f.t.Helper()
	out := f.do(method, path, userID, body, opts...)
	reason := out.Reason
	if reason == "" {
		reason = "-"
	}
	data := string(out.Data)
	if len(data) > 160 {
		data = data[:160] + "…"
	}
	template := out.MatchedRoute
	if template == "" {
		// 未匹配到注册路由：保留清晰标记，让断言以「未匹配」失败，而不是把真实路径当模板。
		template = "UNMATCHED " + gc320NormalizePath(path)
	}
	f.t.Logf("PROBE|%s|%s %s|tpl=%s|uid=%d|status=%d|reason=%s|data=%s",
		label, method, path, template, userID, out.HTTPStatus, reason, data)
	probesSeen[method+" "+template] = true
	st := routeState{label: label, method: method, path: template, query: gc320NormalizeQuery(path), userID: userID, status: out.HTTPStatus, reason: reason}
	probeLog = append(probeLog, st)
	return st, out
}

// gc320NormalizePath 把真实请求路径归一化为路由模板：去掉查询串、把数字段替换成 :id。
func gc320NormalizePath(p string) string {
	p = gc320StripQuery(p)
	parts := strings.Split(p, "/")
	for i, seg := range parts {
		if seg == "" {
			continue
		}
		allDigits := true
		for _, r := range seg {
			if r < '0' || r > '9' {
				allDigits = false
				break
			}
		}
		if allDigits {
			parts[i] = ":id"
		}
	}
	return strings.Join(parts, "/")
}

// gc320NormalizeQuery 保留查询串的键，令牌值归一化为 *（不落盘真实 token）。
func gc320NormalizeQuery(p string) string {
	i := strings.IndexByte(p, '?')
	if i < 0 {
		return ""
	}
	q := p[i+1:]
	if strings.HasPrefix(q, "token=") {
		return "token=*"
	}
	return q
}

func gc320StripQuery(p string) string {
	if i := strings.IndexByte(p, '?'); i >= 0 {
		return p[:i]
	}
	return p
}

// routePath 去掉查询串，仅保留路径用于路由覆盖率比对。
func (f *gc320TeamFixture) routePath(p string) string {
	if i := strings.IndexByte(p, '?'); i >= 0 {
		return p[:i]
	}
	return p
}

// TestGC320RouteStatesProbe 开发期三态探测：只用 t.Logf 输出真实响应，不固化断言。
// 用于把 41 条团队路由在「成功 / 角色不适用 / 资源无效」三态下的真实 HTTP code 与 reason 摸清后写进正式断言。
func TestGC320RouteStatesProbe(t *testing.T) {
	probeLog = nil
	f := newGC320TeamFixture(t)
	gc320RunRouteStateScenario(t, f)
}

// gc320RunRouteStateScenario 依次跑「成功 / 角色不适用 / 资源无效 / 破坏性成功」四阶段真实请求，
// 每条请求经 probe() 记录真实 HTTP 状态与业务 reason。
func gc320RunRouteStateScenario(t *testing.T, f *gc320TeamFixture) {
	owner, _ := f.createUser("probe_owner")
	admin, adminEmail := f.createUser("probe_admin")
	member, memberEmail := f.createUser("probe_member")
	outsider, _ := f.createUser("probe_outsider")
	invitee, inviteeEmail := f.createUser("probe_invitee")
	ownerB, _ := f.createUser("probe_ownerB")

	require.NoError(t, f.setBalance(owner, "500.00000000"))
	require.NoError(t, f.setBalance(admin, "100.00000000"))
	require.NoError(t, f.setBalance(member, "100.00000000"))
	require.NoError(t, f.setBalance(ownerB, "100.00000000"))

	teamID := gc320TeamID(t, f.do(http.MethodPost, "/api/v1/teams", owner, map[string]any{"name": "Probe Team", "max_api_keys": 10}))
	defer f.cleanupTeam(teamID)
	teamB := gc320TeamID(t, f.do(http.MethodPost, "/api/v1/teams", ownerB, map[string]any{"name": "Probe Team B"}))
	defer f.cleanupTeam(teamB)

	// 主团队：owner=owner, admin=admin, member=member
	f.joinTeamAs(t, teamID, owner, adminEmail, "admin", admin)
	f.joinTeam(t, teamID, owner, member)
	// 第二个团队：member 也是 teamB 成员（用于「跨团队/多团队」用例）；teamB owner 为 ownerB
	f.joinTeamAs(t, teamB, ownerB, memberEmail, "member", member)

	// 待接受的直邀（invitee）
	pendingToken, pendingInvID := f.inviteDirect(t, teamID, owner, inviteeEmail, "member")
	// 待撤回的 link 邀请
	linkResp := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/invitations", teamID), owner, map[string]any{
		"invite_type": "link", "role": "member", "max_uses": 2,
	})
	require.Equal(t, http.StatusOK, linkResp.HTTPStatus, "create link invite: %s", linkResp.Message)
	var linkBody struct {
		Invitation struct {
			ID int64 `json:"id"`
		} `json:"invitation"`
	}
	require.NoError(t, json.Unmarshal(linkResp.Data, &linkBody))

	// 钱包注资
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/wallet/deposit", teamID), owner,
		map[string]any{"amount": 10, "ref_id": "probe-dep"}).HTTPStatus)

	// member 建团队 Key（后续更新/删除目标）
	mkResp := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/api-keys", teamID), member, map[string]any{"name": "probe-member-key"})
	require.Equal(t, http.StatusOK, mkResp.HTTPStatus, "member create team key: %s", mkResp.Message)
	var mkBody struct {
		APIKey struct {
			ID int64 `json:"id"`
		} `json:"api_key"`
	}
	require.NoError(t, json.Unmarshal(mkResp.Data, &mkBody))
	keyID := mkBody.APIKey.ID

	badTeam, badUser, badInvite, badKey := int64(999999999), int64(999999999), int64(999999999), int64(999999999)

	// ===================== 第一阶段：成功态（非破坏性） =====================
	f.probe("OK", "GET", "/api/v1/teams", owner, nil)
	f.probe("OK", "GET", fmt.Sprintf("/api/v1/teams/%d", teamID), member, nil)
	f.probe("OK", "PATCH", fmt.Sprintf("/api/v1/teams/%d", teamID), owner, map[string]any{"name": "Probe Team v2"})
	f.probe("OK", "GET", fmt.Sprintf("/api/v1/teams/%d/members", teamID), owner, nil)
	f.probe("OK", "GET", fmt.Sprintf("/api/v1/teams/%d/members", teamID), admin, nil)
	f.probe("OK", "PATCH", fmt.Sprintf("/api/v1/teams/%d/members/%d", teamID, member), admin, map[string]any{"quota_limit": 20})
	f.probe("OK", "POST", fmt.Sprintf("/api/v1/teams/%d/members/%d/reset-quota", teamID, member), owner, nil)
	f.probe("OK", "GET", fmt.Sprintf("/api/v1/teams/%d/invitations", teamID), owner, nil)
	f.probe("OK", "GET", "/api/v1/teams/invitations/mine", invitee, nil)
	f.probe("OK", "GET", "/api/v1/teams/invitations/preview?token="+pendingToken, invitee, nil)
	f.probe("OK", "GET", fmt.Sprintf("/api/v1/teams/%d/wallet/ledger", teamID), owner, nil)
	f.probe("OK", "POST", fmt.Sprintf("/api/v1/teams/%d/wallet/deposit", teamID), admin, map[string]any{"amount": 5, "ref_id": "probe-dep-2"})
	f.probe("OK", "POST", fmt.Sprintf("/api/v1/teams/%d/wallet/withdraw", teamID), owner, map[string]any{"amount": 1, "ref_id": "probe-wd-1"})
	f.probe("OK", "GET", fmt.Sprintf("/api/v1/teams/%d/usage", teamID), owner, nil)
	f.probe("OK", "GET", fmt.Sprintf("/api/v1/teams/%d/usage/summary", teamID), member, nil)
	f.probe("OK", "GET", fmt.Sprintf("/api/v1/teams/%d/usage/members", teamID), owner, nil)
	f.probe("OK", "GET", fmt.Sprintf("/api/v1/teams/%d/api-keys", teamID), member, nil)
	f.probe("OK", "POST", fmt.Sprintf("/api/v1/teams/%d/api-keys", teamID), owner, map[string]any{"name": "probe-owner-key"})
	f.probe("OK", "PUT", fmt.Sprintf("/api/v1/teams/%d/api-keys/%d", teamID, keyID), member, map[string]any{"name": "probe-member-key-2"})
	// 管理端成功态
	f.probe("OK", "GET", "/api/v1/admin/teams", 1, nil)
	f.probe("OK", "GET", fmt.Sprintf("/api/v1/admin/teams/%d", teamID), 1, nil)
	f.probe("OK", "PUT", fmt.Sprintf("/api/v1/admin/teams/%d", teamID), 1, map[string]any{"max_api_keys": 12})
	f.probe("OK", "POST", fmt.Sprintf("/api/v1/admin/teams/%d/status", teamID), 1, map[string]any{"status": "active"})
	f.probe("OK", "POST", fmt.Sprintf("/api/v1/admin/teams/%d/balance", teamID), 1, map[string]any{"amount": 1, "ref_id": "probe-admin-adj"})
	f.probe("OK", "GET", fmt.Sprintf("/api/v1/admin/teams/%d/members", teamID), 1, nil)
	f.probe("OK", "GET", fmt.Sprintf("/api/v1/admin/teams/%d/usage", teamID), 1, nil)
	f.probe("OK", "GET", fmt.Sprintf("/api/v1/admin/teams/%d/usage/summary", teamID), 1, nil)
	f.probe("OK", "GET", fmt.Sprintf("/api/v1/admin/teams/%d/ledger", teamID), 1, nil)
	f.probe("OK", "GET", fmt.Sprintf("/api/v1/admin/users/%d/teams", owner), 1, nil)

	// ===================== 第二阶段：角色不适用 =====================
	f.probe("ROLE", "GET", fmt.Sprintf("/api/v1/teams/%d/members", teamID), member, nil)
	f.probe("ROLE", "PATCH", fmt.Sprintf("/api/v1/teams/%d", teamID), member, map[string]any{"name": "nope"})
	f.probe("ROLE", "PATCH", fmt.Sprintf("/api/v1/teams/%d/members/%d", teamID, member), member, map[string]any{"quota_limit": 1})
	f.probe("ROLE", "POST", fmt.Sprintf("/api/v1/teams/%d/members/%d/reset-quota", teamID, member), member, nil)
	f.probe("ROLE", "GET", fmt.Sprintf("/api/v1/teams/%d/invitations", teamID), member, nil)
	f.probe("ROLE", "POST", fmt.Sprintf("/api/v1/teams/%d/invitations", teamID), member, map[string]any{"invite_type": "link", "role": "member"})
	f.probe("ROLE", "POST", fmt.Sprintf("/api/v1/teams/%d/wallet/deposit", teamID), member, map[string]any{"amount": 1, "ref_id": "probe-m-dep"})
	f.probe("ROLE", "GET", fmt.Sprintf("/api/v1/teams/%d/wallet/ledger", teamID), member, nil)
	f.probe("ROLE", "POST", fmt.Sprintf("/api/v1/teams/%d/transfer-ownership", teamID), member, map[string]any{"target_user_id": member})
	f.probe("ROLE", "DELETE", fmt.Sprintf("/api/v1/teams/%d", teamID), member, nil)
	f.probe("ROLE", "POST", fmt.Sprintf("/api/v1/teams/%d/leave", teamID), owner, nil)
	f.probe("ROLE", "PUT", fmt.Sprintf("/api/v1/teams/%d/api-keys/%d", teamID, keyID), outsider, map[string]any{"name": "x"})
	f.probe("ROLE", "POST", fmt.Sprintf("/api/v1/teams/%d/api-keys", teamID), outsider, map[string]any{"name": "x"})
	// admin 只能发 member：admin 发 admin 邀请应拒绝
	adminToAdminEmail := fmt.Sprintf("probe_admininvite_%d@example.com", badUser)
	_, _ = f.createUser("probe_admin_target")
	f.probe("ROLE", "POST", fmt.Sprintf("/api/v1/teams/%d/invitations", teamID), admin, map[string]any{
		"invite_type": "link", "role": "admin",
	})
	// 非成员读
	f.probe("NONMEMBER", "GET", fmt.Sprintf("/api/v1/teams/%d", teamID), outsider, nil)
	f.probe("NONMEMBER", "GET", fmt.Sprintf("/api/v1/teams/%d/usage", teamID), outsider, nil)
	f.probe("NONMEMBER", "GET", fmt.Sprintf("/api/v1/teams/%d/api-keys", teamID), outsider, nil)
	f.probe("NONMEMBER", "GET", fmt.Sprintf("/api/v1/teams/%d/wallet/ledger", teamID), outsider, nil)
	f.probe("NONMEMBER", "POST", fmt.Sprintf("/api/v1/teams/invitations/%d/decline", pendingInvID), outsider, nil)
	_ = adminToAdminEmail

	// ===================== 第三阶段：资源无效 =====================
	f.probe("INVALID", "GET", fmt.Sprintf("/api/v1/teams/%d", badTeam), owner, nil)
	f.probe("INVALID", "PATCH", fmt.Sprintf("/api/v1/teams/%d", badTeam), owner, map[string]any{"name": "x"})
	f.probe("INVALID", "GET", fmt.Sprintf("/api/v1/teams/%d/members", badTeam), owner, nil)
	f.probe("INVALID", "PATCH", fmt.Sprintf("/api/v1/teams/%d/members/%d", teamID, badUser), owner, map[string]any{"quota_limit": 1})
	f.probe("INVALID", "POST", fmt.Sprintf("/api/v1/teams/%d/members/%d/reset-quota", teamID, badUser), owner, nil)
	f.probe("INVALID", "DELETE", fmt.Sprintf("/api/v1/teams/%d/members/%d", teamID, badUser), owner, nil)
	f.probe("INVALID", "POST", fmt.Sprintf("/api/v1/teams/%d/leave", badTeam), outsider, nil)
	f.probe("INVALID", "DELETE", fmt.Sprintf("/api/v1/teams/%d/invitations/%d", teamID, badInvite), owner, nil)
	f.probe("INVALID", "POST", "/api/v1/teams/invitations/accept", outsider, map[string]any{"token": "not-a-real-token"})
	f.probe("INVALID", "GET", "/api/v1/teams/invitations/preview?token=not-a-real-token", outsider, nil)
	f.probe("INVALID", "GET", "/api/v1/teams/invitations/preview", outsider, nil)
	f.probe("INVALID", "GET", fmt.Sprintf("/api/v1/teams/%d/usage?start_date=bad", teamID), owner, nil)
	f.probe("INVALID", "GET", fmt.Sprintf("/api/v1/teams/%d/usage/members?start_date=bad", teamID), owner, nil)
	f.probe("INVALID", "PUT", fmt.Sprintf("/api/v1/teams/%d/api-keys/%d", teamID, badKey), owner, map[string]any{"name": "x"})
	f.probe("INVALID", "DELETE", fmt.Sprintf("/api/v1/teams/%d/api-keys/%d", teamID, badKey), owner, nil)
	f.probe("INVALID", "PUT", fmt.Sprintf("/api/v1/teams/%d/api-keys/%d", teamB, keyID), owner, map[string]any{"name": "x"})
	f.probe("INVALID", "POST", fmt.Sprintf("/api/v1/teams/%d/api-keys", badTeam), owner, map[string]any{"name": "x"})
	f.probe("INVALID", "POST", fmt.Sprintf("/api/v1/teams/%d/wallet/deposit", badTeam), owner, map[string]any{"amount": 1, "ref_id": "probe-bad-dep"})
	f.probe("INVALID", "POST", fmt.Sprintf("/api/v1/teams/%d/wallet/withdraw", badTeam), owner, map[string]any{"amount": 1, "ref_id": "probe-bad-wd"})
	f.probe("INVALID", "POST", fmt.Sprintf("/api/v1/teams/%d/transfer-ownership", badTeam), owner, map[string]any{"target_user_id": owner})
	f.probe("INVALID", "GET", fmt.Sprintf("/api/v1/admin/teams/%d", badTeam), 1, nil)
	f.probe("INVALID", "PUT", fmt.Sprintf("/api/v1/admin/teams/%d", badTeam), 1, map[string]any{"max_api_keys": 2})
	f.probe("INVALID", "POST", fmt.Sprintf("/api/v1/admin/teams/%d/status", badTeam), 1, map[string]any{"status": "active"})
	f.probe("INVALID", "POST", fmt.Sprintf("/api/v1/admin/teams/%d/balance", badTeam), 1, map[string]any{"amount": 1, "ref_id": "probe-bad-adj"})
	f.probe("INVALID", "GET", fmt.Sprintf("/api/v1/admin/teams/%d/members", badTeam), 1, nil)
	f.probe("INVALID", "DELETE", fmt.Sprintf("/api/v1/admin/teams/%d/members/%d", teamID, badUser), 1, nil)
	f.probe("INVALID", "GET", fmt.Sprintf("/api/v1/admin/teams/%d/usage", badTeam), 1, nil)
	f.probe("INVALID", "GET", fmt.Sprintf("/api/v1/admin/teams/%d/usage/summary", badTeam), 1, nil)
	f.probe("INVALID", "GET", fmt.Sprintf("/api/v1/admin/teams/%d/ledger", badTeam), 1, nil)
	f.probe("INVALID", "DELETE", fmt.Sprintf("/api/v1/admin/teams/%d", badTeam), 1, nil)
	f.probe("INVALID", "GET", fmt.Sprintf("/api/v1/admin/users/%d/teams", badUser), 1, nil)

	// ===================== 第四阶段：破坏性成功态（放最后） =====================
	// admin 移除 member（admin 只能移除 member）
	f.probe("OK", "DELETE", fmt.Sprintf("/api/v1/teams/%d/members/%d", teamID, member), admin, nil)
	// member 已移除，重新加入再测主动退出
	f.joinTeam(t, teamID, owner, member)
	f.probe("OK", "POST", fmt.Sprintf("/api/v1/teams/%d/leave", teamID), member, nil)
	// 接受直邀（一次性消费）
	f.probe("OK", "POST", "/api/v1/teams/invitations/accept", invitee, map[string]any{"token": pendingToken})
	// 撤回 link 邀请
	f.probe("OK", "DELETE", fmt.Sprintf("/api/v1/teams/%d/invitations/%d", teamID, linkBody.Invitation.ID), owner, nil)
	// 删除 team key
	f.probe("OK", "DELETE", fmt.Sprintf("/api/v1/teams/%d/api-keys/%d", teamID, keyID), owner, nil)
	// 管理端移除成员
	tmpUser, _ := f.createUser("probe_tmp")
	f.joinTeam(t, teamID, owner, tmpUser)
	f.probe("OK", "DELETE", fmt.Sprintf("/api/v1/admin/teams/%d/members/%d", teamID, tmpUser), 1, nil)
	// 解散（用户面）
	dissolveID := gc320TeamID(t, f.do(http.MethodPost, "/api/v1/teams", owner, map[string]any{"name": "Probe Dissolve Team"}))
	f.probe("OK", "DELETE", fmt.Sprintf("/api/v1/teams/%d", dissolveID), owner, nil)
	// 管理端解散
	adminDissolveID := gc320TeamID(t, f.do(http.MethodPost, "/api/v1/teams", owner, map[string]any{"name": "Probe Dissolve Team 2"}))
	f.probe("OK", "DELETE", fmt.Sprintf("/api/v1/admin/teams/%d", adminDissolveID), 1, nil)
	// 转让所有权（需要零余额新团队）
	transferID := gc320TeamID(t, f.do(http.MethodPost, "/api/v1/teams", owner, map[string]any{"name": "Probe Transfer Team"}))
	f.joinTeamAs(t, transferID, owner, adminEmail, "admin", admin)
	f.probe("OK", "POST", fmt.Sprintf("/api/v1/teams/%d/transfer-ownership", transferID), owner, map[string]any{"target_user_id": admin})

	// ===================== 路由覆盖率核对 =====================
	registered := map[string]bool{}
	for _, r := range f.engine.Routes() {
		p := r.Path
		if !strings.Contains(p, "/teams") && !strings.Contains(p, "/admin/users/") {
			continue
		}
		registered[r.Method+" "+p] = true
	}
	probed := map[string]bool{}
	for r := range probesSeen {
		probed[r] = true
	}
	var missing []string
	for r := range registered {
		if !probed[r] {
			missing = append(missing, r)
		}
	}
	sort.Strings(missing)
	t.Logf("registered=%d probed=%d missing=%d", len(registered), len(probed), len(missing))
	for _, m := range missing {
		t.Logf("MISSING_ROUTE|%s", m)
	}
}

// joinTeamAs 用指定邮箱以指定角色直邀并接受（探针/三态测试用）。
func (f *gc320TeamFixture) joinTeamAs(t *testing.T, teamID, inviterID int64, inviteeEmail, role string, inviteeID int64) {
	t.Helper()
	inv := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/invitations", teamID), inviterID, map[string]any{
		"invite_type": "direct", "invitee_email": inviteeEmail, "role": role,
	})
	require.Equal(t, http.StatusOK, inv.HTTPStatus, "create direct invite: %s", inv.Message)
	var body struct {
		Token string `json:"token"`
	}
	require.NoError(t, json.Unmarshal(inv.Data, &body))
	acc := f.do(http.MethodPost, "/api/v1/teams/invitations/accept", inviteeID, map[string]any{"token": body.Token})
	require.Equal(t, http.StatusOK, acc.HTTPStatus, "accept invite: %s", acc.Message)
}

// probesSeen 记录本次探测覆盖到的 "METHOD 路由模板"（探针内部使用）。
var probesSeen = map[string]bool{}

// probeLog 按调用顺序保存全部三态实测记录，供 TestGC320TC01RouteStates 固化断言比对。
var probeLog []routeState
