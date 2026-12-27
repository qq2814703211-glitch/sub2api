//go:build integration

package handler_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// tc01Expect 一条三态实测断言：某标签的请求打到某路由模板，期望的真实 HTTP 状态与业务 reason。
type tc01Expect struct {
	label  string
	method string
	path   string
	query  string
	status int
	reason string
}

// TestGC320TC01RouteStates 把 41 条团队路由的逐方法三态实测固化为正式断言：
// 复用 gc320RunRouteStateScenario（成功 / 角色不适用 / 资源无效 / 破坏性成功）与
// gc320RunRouteStateScenario2（邀请 ID 接受 / 禁用团队 / 跨团队 Key / 转让权限前置）两套场景，
// 按调用顺序逐条比对真实 HTTP 状态与业务 reason，并校验 41 条注册路由全部被覆盖。
//
// 断言口径：OK=2xx；DENY=401/403；INVALID=400/404/409/422。
// 期望值来自本树真实往返（probe-route-states*.log），不是按文档臆测。
func TestGC320TC01RouteStates(t *testing.T) {
	probeLog = nil
	f := newGC320TeamFixture(t)
	gc320RunRouteStateScenario(t, f)
	mainLog := append([]routeState(nil), probeLog...)

	probeLog = nil
	f2 := newGC320TeamFixture(t)
	gc320RunRouteStateScenario2(t, f2)
	extraLog := append([]routeState(nil), probeLog...)

	requireSame := func(name string, got []routeState, want []tc01Expect) {
		t.Helper()
		require.Len(t, got, len(want), "%s: 实测条数与期望不一致", name)
		for i := range want {
			w := want[i]
			g := got[i]
			require.Equal(t, w.method, g.method, "%s[%d] %s method", name, i, w.label)
			require.Equal(t, w.path, g.path, "%s[%d] %s %s path", name, i, w.label, w.method)
			require.Equal(t, w.query, g.query, "%s[%d] %s %s query", name, i, w.label, w.method)
			require.Equal(t, w.status, g.status, "%s[%d] %s %s %s status", name, i, w.label, w.method, w.path)
			require.Equal(t, w.reason, g.reason, "%s[%d] %s %s %s reason", name, i, w.label, w.method, w.path)
		}
	}
	requireSame("main", mainLog, tc01ExpectMain)
	requireSame("extra", extraLog, tc01ExpectExtra)

	// 41 条注册路由必须全部被这两套场景真实打到（不允许只注册不验证）。
	matrix := gc320RegisteredRoutesForTC01(t)
	covered := map[string]bool{}
	for _, st := range append(append([]routeState(nil), mainLog...), extraLog...) {
		covered[st.method+" "+st.path] = true
	}
	var missing []string
	for _, r := range matrix {
		key := r[0] + " " + r[1]
		if !covered[key] {
			missing = append(missing, key)
		}
	}
	require.Empty(t, missing, "以下注册路由未被三态场景覆盖: %v", missing)
	require.Equal(t, 41, len(matrix), "注册路由数应为 41")
	require.GreaterOrEqual(t, len(covered), 41, "覆盖路由数应 >= 41")

	// 三态类别统计：按接口合同记录当前实测覆盖到的类别，供交付报告如实披露缺口。
	classes := map[string]map[string]bool{}
	for _, st := range append(append([]routeState(nil), mainLog...), extraLog...) {
		c := tc01Class(st.status)
		k := st.method + " " + st.path
		if classes[k] == nil {
			classes[k] = map[string]bool{}
		}
		classes[k][c] = true
	}
	for _, r := range matrix {
		k := r[0] + " " + r[1]
		got := []string{}
		for _, c := range []string{"OK", "DENY", "INVALID"} {
			if classes[k][c] {
				got = append(got, c)
			}
		}
		t.Logf("TC01|%s|%s|classes=%v", r[0], r[1], got)
	}
}

// tc01Class 三态口径：OK=2xx；DENY=401/403；INVALID=400/404/409/422。
func tc01Class(status int) string {
	switch {
	case status >= 200 && status < 300:
		return "OK"
	case status == 401 || status == 403:
		return "DENY"
	case status == 400 || status == 404 || status == 409 || status == 422:
		return "INVALID"
	default:
		return fmt.Sprintf("OTHER(%d)", status)
	}
}

var tc01ExpectMain = []tc01Expect{
	{label: "OK", method: "GET", path: "/api/v1/teams", query: "", status: 200, reason: "-"},
	{label: "OK", method: "GET", path: "/api/v1/teams/:id", query: "", status: 200, reason: "-"},
	{label: "OK", method: "PATCH", path: "/api/v1/teams/:id", query: "", status: 200, reason: "-"},
	{label: "OK", method: "GET", path: "/api/v1/teams/:id/members", query: "", status: 200, reason: "-"},
	{label: "OK", method: "GET", path: "/api/v1/teams/:id/members", query: "", status: 200, reason: "-"},
	{label: "OK", method: "PATCH", path: "/api/v1/teams/:id/members/:user_id", query: "", status: 200, reason: "-"},
	{label: "OK", method: "POST", path: "/api/v1/teams/:id/members/:user_id/reset-quota", query: "", status: 200, reason: "-"},
	{label: "OK", method: "GET", path: "/api/v1/teams/:id/invitations", query: "", status: 200, reason: "-"},
	{label: "OK", method: "GET", path: "/api/v1/teams/invitations/mine", query: "", status: 200, reason: "-"},
	{label: "OK", method: "GET", path: "/api/v1/teams/invitations/preview", query: "token=*", status: 200, reason: "-"},
	{label: "OK", method: "GET", path: "/api/v1/teams/:id/wallet/ledger", query: "", status: 200, reason: "-"},
	{label: "OK", method: "POST", path: "/api/v1/teams/:id/wallet/deposit", query: "", status: 200, reason: "-"},
	{label: "OK", method: "POST", path: "/api/v1/teams/:id/wallet/withdraw", query: "", status: 200, reason: "-"},
	{label: "OK", method: "GET", path: "/api/v1/teams/:id/usage", query: "", status: 200, reason: "-"},
	{label: "OK", method: "GET", path: "/api/v1/teams/:id/usage/summary", query: "", status: 200, reason: "-"},
	{label: "OK", method: "GET", path: "/api/v1/teams/:id/usage/members", query: "", status: 200, reason: "-"},
	{label: "OK", method: "GET", path: "/api/v1/teams/:id/api-keys", query: "", status: 200, reason: "-"},
	{label: "OK", method: "POST", path: "/api/v1/teams/:id/api-keys", query: "", status: 200, reason: "-"},
	{label: "OK", method: "PUT", path: "/api/v1/teams/:id/api-keys/:key_id", query: "", status: 200, reason: "-"},
	{label: "OK", method: "GET", path: "/api/v1/admin/teams", query: "", status: 200, reason: "-"},
	{label: "OK", method: "GET", path: "/api/v1/admin/teams/:id", query: "", status: 200, reason: "-"},
	{label: "OK", method: "PUT", path: "/api/v1/admin/teams/:id", query: "", status: 200, reason: "-"},
	{label: "OK", method: "POST", path: "/api/v1/admin/teams/:id/status", query: "", status: 200, reason: "-"},
	{label: "OK", method: "POST", path: "/api/v1/admin/teams/:id/balance", query: "", status: 200, reason: "-"},
	{label: "OK", method: "GET", path: "/api/v1/admin/teams/:id/members", query: "", status: 200, reason: "-"},
	{label: "OK", method: "GET", path: "/api/v1/admin/teams/:id/usage", query: "", status: 200, reason: "-"},
	{label: "OK", method: "GET", path: "/api/v1/admin/teams/:id/usage/summary", query: "", status: 200, reason: "-"},
	{label: "OK", method: "GET", path: "/api/v1/admin/teams/:id/ledger", query: "", status: 200, reason: "-"},
	{label: "OK", method: "GET", path: "/api/v1/admin/users/:id/teams", query: "", status: 200, reason: "-"},
	{label: "ROLE", method: "GET", path: "/api/v1/teams/:id/members", query: "", status: 403, reason: "TEAM_FORBIDDEN"},
	{label: "ROLE", method: "PATCH", path: "/api/v1/teams/:id", query: "", status: 403, reason: "TEAM_FORBIDDEN"},
	{label: "ROLE", method: "PATCH", path: "/api/v1/teams/:id/members/:user_id", query: "", status: 403, reason: "TEAM_FORBIDDEN"},
	{label: "ROLE", method: "POST", path: "/api/v1/teams/:id/members/:user_id/reset-quota", query: "", status: 403, reason: "TEAM_FORBIDDEN"},
	{label: "ROLE", method: "GET", path: "/api/v1/teams/:id/invitations", query: "", status: 403, reason: "TEAM_FORBIDDEN"},
	{label: "ROLE", method: "POST", path: "/api/v1/teams/:id/invitations", query: "", status: 403, reason: "TEAM_FORBIDDEN"},
	{label: "ROLE", method: "POST", path: "/api/v1/teams/:id/wallet/deposit", query: "", status: 403, reason: "TEAM_FORBIDDEN"},
	{label: "ROLE", method: "GET", path: "/api/v1/teams/:id/wallet/ledger", query: "", status: 403, reason: "TEAM_FORBIDDEN"},
	{label: "ROLE", method: "POST", path: "/api/v1/teams/:id/transfer-ownership", query: "", status: 400, reason: "TEAM_INVALID_INPUT"},
	{label: "ROLE", method: "DELETE", path: "/api/v1/teams/:id", query: "", status: 403, reason: "TEAM_FORBIDDEN"},
	{label: "ROLE", method: "POST", path: "/api/v1/teams/:id/leave", query: "", status: 400, reason: "TEAM_OWNER_CANNOT_LEAVE"},
	{label: "ROLE", method: "PUT", path: "/api/v1/teams/:id/api-keys/:key_id", query: "", status: 403, reason: "TEAM_NOT_MEMBER"},
	{label: "ROLE", method: "POST", path: "/api/v1/teams/:id/api-keys", query: "", status: 403, reason: "TEAM_NOT_MEMBER"},
	{label: "ROLE", method: "POST", path: "/api/v1/teams/:id/invitations", query: "", status: 403, reason: "TEAM_FORBIDDEN"},
	{label: "NONMEMBER", method: "GET", path: "/api/v1/teams/:id", query: "", status: 403, reason: "TEAM_NOT_MEMBER"},
	{label: "NONMEMBER", method: "GET", path: "/api/v1/teams/:id/usage", query: "", status: 403, reason: "TEAM_NOT_MEMBER"},
	{label: "NONMEMBER", method: "GET", path: "/api/v1/teams/:id/api-keys", query: "", status: 403, reason: "TEAM_NOT_MEMBER"},
	{label: "NONMEMBER", method: "GET", path: "/api/v1/teams/:id/wallet/ledger", query: "", status: 403, reason: "TEAM_NOT_MEMBER"},
	{label: "NONMEMBER", method: "POST", path: "/api/v1/teams/invitations/:invite_id/decline", query: "", status: 403, reason: "TEAM_INVITATION_WRONG_TARGET"},
	{label: "INVALID", method: "GET", path: "/api/v1/teams/:id", query: "", status: 404, reason: "TEAM_NOT_FOUND"},
	{label: "INVALID", method: "PATCH", path: "/api/v1/teams/:id", query: "", status: 404, reason: "TEAM_NOT_FOUND"},
	{label: "INVALID", method: "GET", path: "/api/v1/teams/:id/members", query: "", status: 404, reason: "TEAM_NOT_FOUND"},
	{label: "INVALID", method: "PATCH", path: "/api/v1/teams/:id/members/:user_id", query: "", status: 403, reason: "TEAM_NOT_MEMBER"},
	{label: "INVALID", method: "POST", path: "/api/v1/teams/:id/members/:user_id/reset-quota", query: "", status: 403, reason: "TEAM_NOT_MEMBER"},
	{label: "INVALID", method: "DELETE", path: "/api/v1/teams/:id/members/:user_id", query: "", status: 403, reason: "TEAM_NOT_MEMBER"},
	{label: "INVALID", method: "POST", path: "/api/v1/teams/:id/leave", query: "", status: 404, reason: "TEAM_NOT_FOUND"},
	{label: "INVALID", method: "DELETE", path: "/api/v1/teams/:id/invitations/:invite_id", query: "", status: 404, reason: "TEAM_INVITATION_NOT_FOUND"},
	{label: "INVALID", method: "POST", path: "/api/v1/teams/invitations/accept", query: "", status: 404, reason: "TEAM_INVITATION_NOT_FOUND"},
	{label: "INVALID", method: "GET", path: "/api/v1/teams/invitations/preview", query: "token=*", status: 404, reason: "TEAM_INVITATION_NOT_FOUND"},
	{label: "INVALID", method: "GET", path: "/api/v1/teams/invitations/preview", query: "", status: 400, reason: "-"},
	{label: "INVALID", method: "GET", path: "/api/v1/teams/:id/usage", query: "start_date=bad", status: 400, reason: "-"},
	{label: "INVALID", method: "GET", path: "/api/v1/teams/:id/usage/members", query: "start_date=bad", status: 400, reason: "-"},
	{label: "INVALID", method: "PUT", path: "/api/v1/teams/:id/api-keys/:key_id", query: "", status: 404, reason: "API_KEY_NOT_FOUND"},
	{label: "INVALID", method: "DELETE", path: "/api/v1/teams/:id/api-keys/:key_id", query: "", status: 404, reason: "API_KEY_NOT_FOUND"},
	{label: "INVALID", method: "PUT", path: "/api/v1/teams/:id/api-keys/:key_id", query: "", status: 403, reason: "TEAM_NOT_MEMBER"},
	{label: "INVALID", method: "POST", path: "/api/v1/teams/:id/api-keys", query: "", status: 404, reason: "TEAM_NOT_FOUND"},
	{label: "INVALID", method: "POST", path: "/api/v1/teams/:id/wallet/deposit", query: "", status: 404, reason: "TEAM_NOT_FOUND"},
	{label: "INVALID", method: "POST", path: "/api/v1/teams/:id/wallet/withdraw", query: "", status: 404, reason: "TEAM_NOT_FOUND"},
	{label: "INVALID", method: "POST", path: "/api/v1/teams/:id/transfer-ownership", query: "", status: 400, reason: "TEAM_INVALID_INPUT"},
	{label: "INVALID", method: "GET", path: "/api/v1/admin/teams/:id", query: "", status: 404, reason: "TEAM_NOT_FOUND"},
	{label: "INVALID", method: "PUT", path: "/api/v1/admin/teams/:id", query: "", status: 404, reason: "TEAM_NOT_FOUND"},
	{label: "INVALID", method: "POST", path: "/api/v1/admin/teams/:id/status", query: "", status: 404, reason: "TEAM_NOT_FOUND"},
	{label: "INVALID", method: "POST", path: "/api/v1/admin/teams/:id/balance", query: "", status: 404, reason: "TEAM_NOT_FOUND"},
	{label: "INVALID", method: "GET", path: "/api/v1/admin/teams/:id/members", query: "", status: 200, reason: "-"},
	{label: "INVALID", method: "DELETE", path: "/api/v1/admin/teams/:id/members/:user_id", query: "", status: 403, reason: "TEAM_NOT_MEMBER"},
	{label: "INVALID", method: "GET", path: "/api/v1/admin/teams/:id/usage", query: "", status: 200, reason: "-"},
	{label: "INVALID", method: "GET", path: "/api/v1/admin/teams/:id/usage/summary", query: "", status: 200, reason: "-"},
	{label: "INVALID", method: "GET", path: "/api/v1/admin/teams/:id/ledger", query: "", status: 200, reason: "-"},
	{label: "INVALID", method: "DELETE", path: "/api/v1/admin/teams/:id", query: "", status: 404, reason: "TEAM_NOT_FOUND"},
	{label: "INVALID", method: "GET", path: "/api/v1/admin/users/:id/teams", query: "", status: 200, reason: "-"},
	{label: "OK", method: "DELETE", path: "/api/v1/teams/:id/members/:user_id", query: "", status: 200, reason: "-"},
	{label: "OK", method: "POST", path: "/api/v1/teams/:id/leave", query: "", status: 200, reason: "-"},
	{label: "OK", method: "POST", path: "/api/v1/teams/invitations/accept", query: "", status: 200, reason: "-"},
	{label: "OK", method: "DELETE", path: "/api/v1/teams/:id/invitations/:invite_id", query: "", status: 200, reason: "-"},
	{label: "OK", method: "DELETE", path: "/api/v1/teams/:id/api-keys/:key_id", query: "", status: 200, reason: "-"},
	{label: "OK", method: "DELETE", path: "/api/v1/admin/teams/:id/members/:user_id", query: "", status: 200, reason: "-"},
	{label: "OK", method: "DELETE", path: "/api/v1/teams/:id", query: "", status: 200, reason: "-"},
	{label: "OK", method: "DELETE", path: "/api/v1/admin/teams/:id", query: "", status: 200, reason: "-"},
	{label: "OK", method: "POST", path: "/api/v1/teams/:id/transfer-ownership", query: "", status: 200, reason: "-"},
}

var tc01ExpectExtra = []tc01Expect{
	{label: "WRONGTARGET-ID", method: "POST", path: "/api/v1/teams/invitations/:invite_id/accept", query: "", status: 403, reason: "TEAM_INVITATION_WRONG_TARGET"},
	{label: "INVALID-ID", method: "POST", path: "/api/v1/teams/invitations/:invite_id/accept", query: "", status: 404, reason: "TEAM_INVITATION_NOT_FOUND"},
	{label: "OK-ID", method: "POST", path: "/api/v1/teams/invitations/:invite_id/accept", query: "", status: 200, reason: "-"},
	{label: "XFER-NONMEMBER", method: "POST", path: "/api/v1/teams/:id/transfer-ownership", query: "", status: 403, reason: "TEAM_NOT_MEMBER"},
	{label: "XFER-SELF", method: "POST", path: "/api/v1/teams/:id/transfer-ownership", query: "", status: 400, reason: "TEAM_INVALID_INPUT"},
	{label: "XFER-ADMIN", method: "POST", path: "/api/v1/teams/:id/transfer-ownership", query: "", status: 400, reason: "TEAM_INVALID_INPUT"},
	{label: "XFER-KEY-CROSSTEAM", method: "PUT", path: "/api/v1/teams/:id/api-keys/:key_id", query: "", status: 403, reason: "TEAM_NOT_MEMBER"},
	{label: "KEY-OTHER-MEMBER-ADMIN", method: "PUT", path: "/api/v1/teams/:id/api-keys/:key_id", query: "", status: 200, reason: "-"},
	{label: "KEY-SELF", method: "PUT", path: "/api/v1/teams/:id/api-keys/:key_id", query: "", status: 200, reason: "-"},
	{label: "OK-DISABLE", method: "POST", path: "/api/v1/admin/teams/:id/status", query: "", status: 200, reason: "-"},
	{label: "DISABLED-GET", method: "GET", path: "/api/v1/teams/:id", query: "", status: 200, reason: "-"},
	{label: "DISABLED-USAGE", method: "GET", path: "/api/v1/teams/:id/usage", query: "", status: 200, reason: "-"},
	{label: "DISABLED-KEY", method: "POST", path: "/api/v1/teams/:id/api-keys", query: "", status: 403, reason: "TEAM_DISABLED"},
	{label: "DISABLED-DEPOSIT", method: "POST", path: "/api/v1/teams/:id/wallet/deposit", query: "", status: 403, reason: "TEAM_DISABLED"},
	{label: "OK-REENABLE", method: "POST", path: "/api/v1/admin/teams/:id/status", query: "", status: 200, reason: "-"},
	{label: "MEMBER-LIMIT", method: "GET", path: "/api/v1/teams/:id/members", query: "", status: 200, reason: "-"},
	{label: "PERSONAL-AK", method: "GET", path: "/api/v1/teams", query: "", status: 403, reason: "PERSONAL_API_KEY_FORBIDDEN"},
	{label: "PERSONAL-AK-POST", method: "POST", path: "/api/v1/teams", query: "", status: 403, reason: "PERSONAL_API_KEY_FORBIDDEN"},
	{label: "PERSONAL-AK-PREVIEW", method: "GET", path: "/api/v1/teams/invitations/preview", query: "token=*", status: 403, reason: "PERSONAL_API_KEY_FORBIDDEN"},
}

// gc320RegisteredRoutesForTC01 返回引擎里真实注册的团队路由（"METHOD 模板" -> 拆分后的 [method, template]）。
func gc320RegisteredRoutesForTC01(t *testing.T) [][2]string {
	t.Helper()
	all := gc320ExpectedRouteMatrix()
	out := make([][2]string, 0, len(all))
	for _, r := range all {
		f := strings.SplitN(r, " ", 2)
		out = append(out, [2]string{f[0], f[1]})
	}
	return out
}

var tc01ExpectExtra2 = []tc01Expect{
	{label: "OK-CREATE", method: "POST", path: "/api/v1/teams", query: "", status: 200, reason: "-"},
	{label: "BAD-NAME", method: "POST", path: "/api/v1/teams", query: "", status: 400, reason: "TEAM_INVALID_INPUT"},
	{label: "OK-INVITE", method: "POST", path: "/api/v1/teams/:id/invitations", query: "", status: 200, reason: "-"},
	{label: "BAD-ROLE", method: "POST", path: "/api/v1/teams/:id/invitations", query: "", status: 400, reason: "TEAM_INVALID_INPUT"},
	{label: "OK-DECLINE", method: "POST", path: "/api/v1/teams/invitations/:invite_id/decline", query: "", status: 200, reason: "-"},
	{label: "BAD-DECLINE", method: "POST", path: "/api/v1/teams/invitations/:invite_id/decline", query: "", status: 404, reason: "TEAM_INVITATION_NOT_FOUND"},
	{label: "PERSONAL-AK-MINE", method: "GET", path: "/api/v1/teams/invitations/mine", query: "", status: 403, reason: "PERSONAL_API_KEY_FORBIDDEN"},
	{label: "NONMEMBER-SUMMARY", method: "GET", path: "/api/v1/teams/:id/usage/summary", query: "", status: 403, reason: "TEAM_NOT_MEMBER"},
	{label: "BAD-DATE-SUMMARY", method: "GET", path: "/api/v1/teams/:id/usage/summary", query: "start_date=bad", status: 400, reason: "-"},
	{label: "NONMEMBER-MEMBERS-USAGE", method: "GET", path: "/api/v1/teams/:id/usage/members", query: "", status: 403, reason: "TEAM_NOT_MEMBER"},
	{label: "BAD-TEAM-KEYS", method: "GET", path: "/api/v1/teams/:id/api-keys", query: "", status: 404, reason: "TEAM_NOT_FOUND"},
	{label: "BAD-TEAM-INVITATIONS", method: "GET", path: "/api/v1/teams/:id/invitations", query: "", status: 404, reason: "TEAM_NOT_FOUND"},
	{label: "BAD-TEAM-LEDGER", method: "GET", path: "/api/v1/teams/:id/wallet/ledger", query: "", status: 404, reason: "TEAM_NOT_FOUND"},
	{label: "BAD-TEAM-DISSOLVE", method: "DELETE", path: "/api/v1/teams/:id", query: "", status: 404, reason: "TEAM_NOT_FOUND"},
	{label: "BAD-MEMBER-ID-PATCH", method: "PATCH", path: "/api/v1/teams/:id/members/:user_id", query: "", status: 400, reason: "-"},
	{label: "PATCH-STATUS-REMOVED", method: "PATCH", path: "/api/v1/teams/:id/members/:user_id", query: "", status: 400, reason: "TEAM_INVALID_INPUT"},
	{label: "BAD-MEMBER-ID-RESET", method: "POST", path: "/api/v1/teams/:id/members/:user_id/reset-quota", query: "", status: 400, reason: "-"},
	{label: "BAD-MEMBER-ID-REMOVE", method: "DELETE", path: "/api/v1/teams/:id/members/:user_id", query: "", status: 400, reason: "-"},
	{label: "NONMEMBER-LEAVE", method: "POST", path: "/api/v1/teams/:id/leave", query: "", status: 403, reason: "TEAM_NOT_MEMBER"},
	{label: "MEMBER-WITHDRAW", method: "POST", path: "/api/v1/teams/:id/wallet/withdraw", query: "", status: 403, reason: "TEAM_FORBIDDEN"},
	{label: "NONMEMBER-DELETE-KEY", method: "DELETE", path: "/api/v1/teams/:id/api-keys/:key_id", query: "", status: 403, reason: "TEAM_NOT_MEMBER"},
	{label: "MEMBER-REVOKE-INVITE", method: "DELETE", path: "/api/v1/teams/:id/invitations/:invite_id", query: "", status: 403, reason: "TEAM_FORBIDDEN"},
	{label: "PERSONAL-AK-ACCEPT", method: "POST", path: "/api/v1/teams/invitations/accept", query: "", status: 403, reason: "PERSONAL_API_KEY_FORBIDDEN"},
	{label: "ADMIN-BAD-STATUS-FILTER", method: "GET", path: "/api/v1/admin/teams", query: "status=bogus", status: 400, reason: "TEAM_INVALID_INPUT"},
	{label: "ADMIN-BAD-DATE-USAGE", method: "GET", path: "/api/v1/admin/teams/:id/usage", query: "start_date=bad", status: 400, reason: "-"},
	{label: "ADMIN-BAD-DATE-SUMMARY", method: "GET", path: "/api/v1/admin/teams/:id/usage/summary", query: "start_date=bad", status: 400, reason: "-"},
	{label: "ADMIN-BAD-MEMBER-ID", method: "DELETE", path: "/api/v1/admin/teams/:id/members/:user_id", query: "", status: 400, reason: "-"},
	{label: "ADMIN-BAD-ID-MEMBERS", method: "GET", path: "/api/v1/admin/teams/:id/members", query: "", status: 400, reason: "-"},
	{label: "ADMIN-BAD-ID-LEDGER", method: "GET", path: "/api/v1/admin/teams/:id/ledger", query: "", status: 400, reason: "-"},
	{label: "ADMIN-BAD-USER-ID", method: "GET", path: "/api/v1/admin/users/:id/teams", query: "", status: 400, reason: "-"},
}

// tc01ExpectAdminAuthDeny 12 条管理端团队路由未带凭证时，真实 adminAuth 返回 401 UNAUTHORIZED。
var tc01ExpectAdminAuthDeny = []tc01Expect{
	{label: "DENY", method: "GET", path: "/api/v1/admin/teams", query: "", status: 401, reason: "UNAUTHORIZED"},
	{label: "DENY", method: "GET", path: "/api/v1/admin/teams/:id", query: "", status: 401, reason: "UNAUTHORIZED"},
	{label: "DENY", method: "PUT", path: "/api/v1/admin/teams/:id", query: "", status: 401, reason: "UNAUTHORIZED"},
	{label: "DENY", method: "POST", path: "/api/v1/admin/teams/:id/status", query: "", status: 401, reason: "UNAUTHORIZED"},
	{label: "DENY", method: "POST", path: "/api/v1/admin/teams/:id/balance", query: "", status: 401, reason: "UNAUTHORIZED"},
	{label: "DENY", method: "GET", path: "/api/v1/admin/teams/:id/members", query: "", status: 401, reason: "UNAUTHORIZED"},
	{label: "DENY", method: "DELETE", path: "/api/v1/admin/teams/:id/members/:user_id", query: "", status: 401, reason: "UNAUTHORIZED"},
	{label: "DENY", method: "GET", path: "/api/v1/admin/teams/:id/usage", query: "", status: 401, reason: "UNAUTHORIZED"},
	{label: "DENY", method: "GET", path: "/api/v1/admin/teams/:id/usage/summary", query: "", status: 401, reason: "UNAUTHORIZED"},
	{label: "DENY", method: "GET", path: "/api/v1/admin/teams/:id/ledger", query: "", status: 401, reason: "UNAUTHORIZED"},
	{label: "DENY", method: "DELETE", path: "/api/v1/admin/teams/:id", query: "", status: 401, reason: "UNAUTHORIZED"},
	{label: "DENY", method: "GET", path: "/api/v1/admin/users/:id/teams", query: "", status: 401, reason: "UNAUTHORIZED"},
}

// TestGC320TC01RouteStatesGaps 补齐三态缺口：main/extra 之外对每条路由真实打到
// 「成功 / 角色不适用 / 资源无效」全三类的剩余一侧，断言口径与主用例一致。
func TestGC320TC01RouteStatesGaps(t *testing.T) {
	probeLog = nil
	f := newGC320TeamFixture(t)
	gc320RunRouteStateScenario3(t, f)
	mainLog := append([]routeState(nil), probeLog...)

	// 管理端真实 adminAuth 401（DENY）：单独装配，避免用户面路由重复注册。
	db := openGC320TeamDB(t)
	defer db.Close()
	af := newGC320AdminAuthFixture(t, db)
	probeLog = nil
	gc320RunAdminAuthDenyScenario(t, af)
	extraLog := append([]routeState(nil), probeLog...)

	requireSame := func(name string, got []routeState, want []tc01Expect) {
		t.Helper()
		require.Len(t, got, len(want), "%s: 实测条数与期望不一致", name)
		for i := range want {
			w := want[i]
			g := got[i]
			require.Equal(t, w.method, g.method, "%s[%d] %s method", name, i, w.label)
			require.Equal(t, w.path, g.path, "%s[%d] %s %s path", name, i, w.label, w.method)
			require.Equal(t, w.query, g.query, "%s[%d] %s %s query", name, i, w.label, w.method)
			require.Equal(t, w.status, g.status, "%s[%d] %s %s %s status", name, i, w.label, w.method, w.path)
			require.Equal(t, w.reason, g.reason, "%s[%d] %s %s %s reason", name, i, w.label, w.method, w.path)
		}
	}
	requireSame("gaps-users", mainLog, tc01ExpectExtra2)
	requireSame("gaps-admin-auth", extraLog, tc01ExpectAdminAuthDeny)
}

// tc01NotApplicableInvalid 按接口合同明确「资源无效」一态不适用的路由：
// 这两个接口没有任何路径/查询输入参数（团队列表、我的邀请列表），服务端只能按已认证主体返回，
// 不存在可构造的无效资源输入；因此不虚造 404/400 去凑三态，而是显式登记为不适用。
var tc01NotApplicableInvalid = map[string]string{
	"GET /api/v1/teams":                  "无任何输入参数（无 :id、无查询参数），按已认证主体返回列表，资源无效态不适用",
	"GET /api/v1/teams/invitations/mine": "无任何输入参数（无 :id、无查询参数），按已认证主体返回列表，资源无效态不适用",
}

// TestGC320TC01TriStateCoverage 汇总三套场景（main / extra / gaps）的实测结果，
// 逐条断言 41 条注册路由都真实打到「成功 + 角色不适用」，且「资源无效」除显式不适用项外均已覆盖。
func TestGC320TC01TriStateCoverage(t *testing.T) {
	probeLog = nil
	gc320RunRouteStateScenario(t, newGC320TeamFixture(t))
	all := append([]routeState(nil), probeLog...)

	probeLog = nil
	gc320RunRouteStateScenario2(t, newGC320TeamFixture(t))
	all = append(all, probeLog...)

	probeLog = nil
	gc320RunRouteStateScenario3(t, newGC320TeamFixture(t))
	all = append(all, probeLog...)

	db := openGC320TeamDB(t)
	defer db.Close()
	af := newGC320AdminAuthFixture(t, db)
	probeLog = nil
	gc320RunAdminAuthDenyScenario(t, af)
	all = append(all, probeLog...)

	classes := map[string]map[string]bool{}
	for _, st := range all {
		k := st.method + " " + st.path
		if classes[k] == nil {
			classes[k] = map[string]bool{}
		}
		classes[k][tc01Class(st.status)] = true
	}

	matrix := gc320RegisteredRoutesForTC01(t)
	require.Equal(t, 41, len(matrix))
	for _, r := range matrix {
		k := r[0] + " " + r[1]
		c := classes[k]
		require.NotNil(t, c, "路由 %s 无任何实测记录", k)
		require.True(t, c["OK"], "路由 %s 缺少成功态实测", k)
		require.True(t, c["DENY"], "路由 %s 缺少角色不适用/未授权态实测", k)
		if reason, na := tc01NotApplicableInvalid[k]; na {
			t.Logf("TC01-NA|%s|资源无效态不适用：%s", k, reason)
			require.False(t, c["INVALID"], "路由 %s 已登记不适用却出现了 INVALID 实测，请同步更新登记", k)
		} else {
			require.True(t, c["INVALID"], "路由 %s 缺少资源无效态实测", k)
		}
	}
	// 覆盖到的模板必须都是真实注册路由（UNMATCHED 前缀一律失败）。
	for k := range classes {
		require.NotContains(t, k, "UNMATCHED", "存在未匹配到注册路由的请求: %s", k)
	}
}
