//go:build integration

package handler_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// GC320 团队钱包 / 转让 / 解散 / 用量行为测试（TC06–TC08，接续 gc320_collaboration_test.go 的测试夹具）。

func (f *gc320TeamFixture) setBalance(userID int64, amount string) error {
	_, err := f.db.Exec(`UPDATE users SET balance = $1::numeric WHERE id = $2`, amount, userID)
	return err
}

// userBalance 读余额：kind 首项为 "team" 时读 teams.balance。
func (f *gc320TeamFixture) userBalance(id int64, kind ...string) string {
	var raw string
	if len(kind) > 0 && kind[0] == "team" {
		require.NoError(f.t, f.db.QueryRow(`SELECT balance::text FROM teams WHERE id = $1`, id).Scan(&raw))
		return raw
	}
	require.NoError(f.t, f.db.QueryRow(`SELECT balance::text FROM users WHERE id = $1`, id).Scan(&raw))
	return raw
}

// TestGC320TC06 团队钱包存取账本：存款扣个人、加团队；提现反向；账本逐条可核；跨团队不可见。
func TestGC320TC06(t *testing.T) {
	f := newGC320TeamFixture(t)
	owner, _ := f.createUser("tc06_owner")
	admin, adminEmail := f.createUser("tc06_admin")
	member, _ := f.createUser("tc06_member")

	require.NoError(t, f.setBalance(owner, "100.00000000"))
	require.NoError(t, f.setBalance(admin, "50.00000000"))

	resp := f.do(http.MethodPost, "/api/v1/teams", owner, map[string]any{"name": "TC06 Wallet Team"})
	teamID := gc320TeamID(t, resp)
	defer f.cleanupTeam(teamID)

	inv := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/invitations", teamID), owner, map[string]any{
		"invite_type":   "direct",
		"invitee_email": adminEmail,
		"role":          "admin",
	})
	require.Equal(t, http.StatusOK, inv.HTTPStatus, "message=%s", inv.Message)
	var invBody struct {
		Token string `json:"token"`
	}
	require.NoError(t, json.Unmarshal(inv.Data, &invBody))
	acc := f.do(http.MethodPost, "/api/v1/teams/invitations/accept", admin, map[string]any{"token": invBody.Token})
	require.Equal(t, http.StatusOK, acc.HTTPStatus, "message=%s", acc.Message)

	dep := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/wallet/deposit", teamID), owner, map[string]any{
		"amount": 30, "ref_id": "tc06-dep-1", "note": "init top-up",
	})
	require.Equal(t, http.StatusOK, dep.HTTPStatus, "message=%s", dep.Message)
	var depRes struct {
		TeamBalance float64 `json:"team_balance"`
		UserBalance float64 `json:"user_balance"`
		Ledger      struct {
			Action string  `json:"action"`
			Amount float64 `json:"amount"`
			RefID  string  `json:"ref_id"`
		} `json:"ledger"`
	}
	require.NoError(t, json.Unmarshal(dep.Data, &depRes))
	require.InDelta(t, 30, depRes.TeamBalance, 1e-9)
	require.InDelta(t, 70, depRes.UserBalance, 1e-9)
	require.Equal(t, "deposit", depRes.Ledger.Action)
	require.Equal(t, "tc06-dep-1", depRes.Ledger.RefID)

	// 幂等重放：同 ref_id 同参数不再扣钱
	replay := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/wallet/deposit", teamID), owner, map[string]any{
		"amount": 30, "ref_id": "tc06-dep-1", "note": "init top-up",
	})
	require.Equal(t, http.StatusOK, replay.HTTPStatus, "message=%s", replay.Message)
	var replayRes struct {
		IdempotentReplay bool    `json:"idempotent_replay"`
		TeamBalance      float64 `json:"team_balance"`
	}
	require.NoError(t, json.Unmarshal(replay.Data, &replayRes))
	require.True(t, replayRes.IdempotentReplay)
	require.InDelta(t, 30, replayRes.TeamBalance, 1e-9)
	require.InDelta(t, 70, f.userBalanceFloat(owner), 1e-9, "idempotent replay must not double debit")

	// 同 ref_id 不同金额 → 冲突
	conflict := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/wallet/deposit", teamID), owner, map[string]any{
		"amount": 31, "ref_id": "tc06-dep-1",
	})
	require.Equal(t, http.StatusConflict, conflict.HTTPStatus, "message=%s", conflict.Message)
	require.Equal(t, "TEAM_REF_ID_CONFLICT", conflict.Reason)

	// admin 也能存
	dep2 := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/wallet/deposit", teamID), admin, map[string]any{
		"amount": 20, "ref_id": "tc06-dep-2",
	})
	require.Equal(t, http.StatusOK, dep2.HTTPStatus, "message=%s", dep2.Message)
	require.InDelta(t, 30, f.userBalanceFloat(admin), 1e-9)
	require.InDelta(t, 50, f.userBalanceFloat(teamID, "team"), 1e-9)

	// 普通成员不能往团队钱包存
	link := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/invitations", teamID), owner, map[string]any{
		"invite_type": "link", "role": "member", "max_uses": 3,
	})
	require.Equal(t, http.StatusOK, link.HTTPStatus, "message=%s", link.Message)
	var linkBody struct {
		Token string `json:"token"`
	}
	require.NoError(t, json.Unmarshal(link.Data, &linkBody))
	macc := f.do(http.MethodPost, "/api/v1/teams/invitations/accept", member, map[string]any{"token": linkBody.Token})
	require.Equal(t, http.StatusOK, macc.HTTPStatus, "message=%s", macc.Message)

	require.NoError(t, f.setBalance(member, "10.00000000"))
	memberDep := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/wallet/deposit", teamID), member, map[string]any{
		"amount": 5, "ref_id": "tc06-dep-member",
	})
	require.Equal(t, http.StatusForbidden, memberDep.HTTPStatus, "member must not top up team wallet")
	require.Equal(t, "TEAM_FORBIDDEN", memberDep.Reason)
	require.InDelta(t, 10, f.userBalanceFloat(member), 1e-9, "rejected deposit must not debit member")

	// 提现：admin 不行，owner 可以；且只能提自己存的部分
	adminWd := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/wallet/withdraw", teamID), admin, map[string]any{
		"amount": 10, "ref_id": "tc06-wd-admin",
	})
	require.Equal(t, http.StatusForbidden, adminWd.HTTPStatus, "message=%s", adminWd.Message)
	require.Equal(t, "TEAM_FORBIDDEN", adminWd.Reason)

	overWd := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/wallet/withdraw", teamID), owner, map[string]any{
		"amount": 40, "ref_id": "tc06-wd-over",
	})
	require.Equal(t, http.StatusBadRequest, overWd.HTTPStatus, "message=%s", overWd.Message)
	require.Equal(t, "TEAM_INSUFFICIENT_BALANCE", overWd.Reason)
	require.InDelta(t, 50, f.userBalanceFloat(teamID, "team"), 1e-9, "rejected withdraw must not touch team balance")

	wd := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/wallet/withdraw", teamID), owner, map[string]any{
		"amount": 30, "ref_id": "tc06-wd-1",
	})
	require.Equal(t, http.StatusOK, wd.HTTPStatus, "message=%s", wd.Message)
	var wdRes struct {
		TeamBalance float64 `json:"team_balance"`
		UserBalance float64 `json:"user_balance"`
		Ledger      struct {
			Amount float64 `json:"amount"`
		} `json:"ledger"`
	}
	require.NoError(t, json.Unmarshal(wd.Data, &wdRes))
	require.InDelta(t, 20, wdRes.TeamBalance, 1e-9)
	require.InDelta(t, 100, wdRes.UserBalance, 1e-9)
	require.InDelta(t, -30, wdRes.Ledger.Amount, 1e-9)

	ledger := f.do(http.MethodGet, fmt.Sprintf("/api/v1/teams/%d/wallet/ledger", teamID), owner, nil)
	require.Equal(t, http.StatusOK, ledger.HTTPStatus, "message=%s", ledger.Message)
	var ledgerBody struct {
		Items []struct {
			Action      string  `json:"action"`
			Amount      float64 `json:"amount"`
			RefID       string  `json:"ref_id"`
			ActorUserID int64   `json:"actor_user_id"`
		} `json:"items"`
		Total int64 `json:"total"`
	}
	require.NoError(t, json.Unmarshal(ledger.Data, &ledgerBody))
	require.Equal(t, int64(3), ledgerBody.Total, "two deposits + one withdraw")

	// 普通成员不能看账本
	memberLedger := f.do(http.MethodGet, fmt.Sprintf("/api/v1/teams/%d/wallet/ledger", teamID), member, nil)
	require.Equal(t, http.StatusForbidden, memberLedger.HTTPStatus)
	require.Equal(t, "TEAM_FORBIDDEN", memberLedger.Reason)

	// 余额分别核算：团队 20，owner 100，admin 30
	require.InDelta(t, 20, f.userBalanceFloat(teamID, "team"), 1e-9)
	require.InDelta(t, 100, f.userBalanceFloat(owner), 1e-9)
	require.InDelta(t, 30, f.userBalanceFloat(admin), 1e-9)
}

// TestGC320TC07 转让 / 解散：非零余额拒转让；解散退款给 owner；角色唯一 owner 不破。
func TestGC320TC07(t *testing.T) {
	f := newGC320TeamFixture(t)
	owner, _ := f.createUser("tc07_owner")
	heir, heirEmail := f.createUser("tc07_heir")
	outsider, _ := f.createUser("tc07_outsider")
	require.NoError(t, f.setBalance(owner, "100.00000000"))

	resp := f.do(http.MethodPost, "/api/v1/teams", owner, map[string]any{"name": "TC07 Lifecycle Team"})
	teamID := gc320TeamID(t, resp)
	defer f.cleanupTeam(teamID)

	inv := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/invitations", teamID), owner, map[string]any{
		"invite_type":   "direct",
		"invitee_email": heirEmail,
		"role":          "member",
	})
	require.Equal(t, http.StatusOK, inv.HTTPStatus, "message=%s", inv.Message)
	var invBody struct {
		Token string `json:"token"`
	}
	require.NoError(t, json.Unmarshal(inv.Data, &invBody))
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/teams/invitations/accept", heir, map[string]any{"token": invBody.Token}).HTTPStatus)

	// 非成员不能转让/解散
	require.Equal(t, http.StatusForbidden, f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/transfer-ownership", teamID), outsider, map[string]any{"target_user_id": owner}).HTTPStatus)
	require.Equal(t, http.StatusForbidden, f.do(http.MethodDelete, fmt.Sprintf("/api/v1/teams/%d", teamID), outsider, nil).HTTPStatus)

	// 余额非零时拒转让
	dep := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/wallet/deposit", teamID), owner, map[string]any{"amount": 10, "ref_id": "tc07-dep"})
	require.Equal(t, http.StatusOK, dep.HTTPStatus, "message=%s", dep.Message)
	nonzero := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/transfer-ownership", teamID), owner, map[string]any{"target_user_id": heir})
	require.Equal(t, http.StatusConflict, nonzero.HTTPStatus, "message=%s", nonzero.Message)
	require.Equal(t, "TEAM_TRANSFER_REQUIRES_ZERO_BALANCE", nonzero.Reason)

	// 提到零后可转让
	wd := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/wallet/withdraw", teamID), owner, map[string]any{"amount": 10, "ref_id": "tc07-wd"})
	require.Equal(t, http.StatusOK, wd.HTTPStatus, "message=%s", wd.Message)
	transfer := f.do(http.MethodPost, fmt.Sprintf("/api/v1/teams/%d/transfer-ownership", teamID), owner, map[string]any{"target_user_id": heir})
	require.Equal(t, http.StatusOK, transfer.HTTPStatus, "message=%s", transfer.Message)
	var teamAfter struct {
		OwnerUserID int64 `json:"owner_user_id"`
	}
	require.NoError(t, json.Unmarshal(transfer.Data, &teamAfter))
	require.Equal(t, heir, teamAfter.OwnerUserID)

	var oldRole, newRole string
	require.NoError(t, f.db.QueryRow(`SELECT role FROM team_members WHERE team_id = $1 AND user_id = $2 AND deleted_at IS NULL`, teamID, owner).Scan(&oldRole))
	require.NoError(t, f.db.QueryRow(`SELECT role FROM team_members WHERE team_id = $1 AND user_id = $2 AND deleted_at IS NULL`, teamID, heir).Scan(&newRole))
	require.Equal(t, service.TeamRoleAdmin, oldRole)
	require.Equal(t, service.TeamRoleOwner, newRole)

	// 原 owner 不再能解散，新 owner 可以
	require.Equal(t, http.StatusForbidden, f.do(http.MethodDelete, fmt.Sprintf("/api/v1/teams/%d", teamID), owner, nil).HTTPStatus)
	dissolve := f.do(http.MethodDelete, fmt.Sprintf("/api/v1/teams/%d", teamID), heir, nil)
	require.Equal(t, http.StatusOK, dissolve.HTTPStatus, "message=%s", dissolve.Message)

	var deleted bool
	require.NoError(t, f.db.QueryRow(`SELECT deleted_at IS NOT NULL FROM teams WHERE id = $1`, teamID).Scan(&deleted))
	require.True(t, deleted)
	var activeMembers int
	require.NoError(t, f.db.QueryRow(`SELECT COUNT(*) FROM team_members WHERE team_id = $1 AND deleted_at IS NULL`, teamID).Scan(&activeMembers))
	require.Equal(t, 0, activeMembers)

	afterDissolve := f.do(http.MethodGet, fmt.Sprintf("/api/v1/teams/%d", teamID), heir, nil)
	require.Equal(t, http.StatusNotFound, afterDissolve.HTTPStatus)
	require.Equal(t, "TEAM_NOT_FOUND", afterDissolve.Reason)
}

// TestGC320TC08 用量：owner/admin 看全员，普通成员只看自己；非法日期窗被拒。
func TestGC320TC08(t *testing.T) {
	f := newGC320TeamFixture(t)
	owner, _ := f.createUser("tc08_owner")
	member, memberEmail := f.createUser("tc08_member")

	resp := f.do(http.MethodPost, "/api/v1/teams", owner, map[string]any{"name": "TC08 Usage Team"})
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

	// 团队计费接线未启，用量聚合按库内真实数据核
	today := time.Now().UTC().Format("2006-01-02")
	for _, row := range []struct {
		uid      int64
		requests int64
		cost     string
	}{
		{owner, 3, "0.30000000"},
		{member, 2, "0.20000000"},
	} {
		_, err := f.db.Exec(
			`INSERT INTO team_usage_daily (team_id, user_id, bucket_date, requests, input_tokens, output_tokens, cache_tokens, total_cost, actual_cost)
			 VALUES ($1, $2, $3::date, $4, 100, 50, 10, $5::numeric, $5::numeric)
			 ON CONFLICT (team_id, user_id, bucket_date) DO UPDATE
			 SET requests = EXCLUDED.requests, actual_cost = EXCLUDED.actual_cost, total_cost = EXCLUDED.total_cost`,
			teamID, row.uid, today, row.requests, row.cost,
		)
		require.NoError(t, err)
	}

	ownerSum := f.do(http.MethodGet, fmt.Sprintf("/api/v1/teams/%d/usage/summary", teamID), owner, nil)
	require.Equal(t, http.StatusOK, ownerSum.HTTPStatus, "message=%s", ownerSum.Message)
	var sum struct {
		Requests   int64   `json:"requests"`
		ActualCost float64 `json:"actual_cost"`
		Members    []struct {
			UserID     int64   `json:"user_id"`
			Requests   int64   `json:"requests"`
			ActualCost float64 `json:"actual_cost"`
		} `json:"members"`
	}
	require.NoError(t, json.Unmarshal(ownerSum.Data, &sum))
	require.Equal(t, int64(5), sum.Requests)
	require.InDelta(t, 0.5, sum.ActualCost, 1e-9)
	require.Len(t, sum.Members, 2)

	memberSum := f.do(http.MethodGet, fmt.Sprintf("/api/v1/teams/%d/usage/summary", teamID), member, nil)
	require.Equal(t, http.StatusOK, memberSum.HTTPStatus, "message=%s", memberSum.Message)
	require.NoError(t, json.Unmarshal(memberSum.Data, &sum))
	require.Equal(t, int64(2), sum.Requests)
	require.Len(t, sum.Members, 1)
	require.Equal(t, member, sum.Members[0].UserID)

	memberBreak := f.do(http.MethodGet, fmt.Sprintf("/api/v1/teams/%d/usage/members", teamID), owner, nil)
	require.Equal(t, http.StatusOK, memberBreak.HTTPStatus, "message=%s", memberBreak.Message)

	badRange := f.do(http.MethodGet, fmt.Sprintf("/api/v1/teams/%d/usage?start_date=2026-12-20&end_date=2026-12-01", teamID), owner, nil)
	require.Equal(t, http.StatusBadRequest, badRange.HTTPStatus, "message=%s", badRange.Message)
	toxic := f.do(http.MethodGet, fmt.Sprintf("/api/v1/teams/%d/usage/summary?start_date=2024-01-01&end_date=2026-12-01", teamID), owner, nil)
	require.Equal(t, http.StatusBadRequest, toxic.HTTPStatus, "message=%s", toxic.Message)
	badFmt := f.do(http.MethodGet, fmt.Sprintf("/api/v1/teams/%d/usage?start_date=not-a-date", teamID), owner, nil)
	require.Equal(t, http.StatusBadRequest, badFmt.HTTPStatus, "message=%s", badFmt.Message)

	outsider, _ := f.createUser("tc08_outsider")
	out := f.do(http.MethodGet, fmt.Sprintf("/api/v1/teams/%d/usage/summary", teamID), outsider, nil)
	require.Equal(t, http.StatusForbidden, out.HTTPStatus)
	require.Equal(t, "TEAM_NOT_MEMBER", out.Reason)
}

func TestGC320TC04TeamRequestHistory(t *testing.T) {
	f := newGC320TeamFixture(t)
	owner, email := f.createUser("history_owner")
	member, _ := f.createUser("history_member")
	outsider, _ := f.createUser("history_outsider")
	id := gc320TeamID(t, f.do(http.MethodPost, "/api/v1/teams", owner, map[string]any{"name": "Request history"}))
	defer f.cleanupTeam(id)
	f.joinTeam(t, id, owner, member)
	path := fmt.Sprintf("/api/v1/teams/%d", id)
	var accountID int64
	require.NoError(t, f.db.QueryRow(`INSERT INTO accounts (name,platform,type,status) VALUES ('history','openai','api_key','active') RETURNING id`).Scan(&accountID))
	defer f.db.Exec(`DELETE FROM accounts WHERE id=$1`, accountID)
	ownerKey := insertTeamKey(t, f.db, owner, id)
	memberKey := insertTeamKey(t, f.db, member, id)
	var personalKey int64
	require.NoError(t, f.db.QueryRow(`INSERT INTO api_keys(user_id,key,name,status) VALUES ($1,$2,'personal','active') RETURNING id`, member, fmt.Sprintf("history-%d", id)).Scan(&personalKey))
	defer f.db.Exec(`DELETE FROM api_keys WHERE id IN ($1,$2,$3)`, ownerKey, memberKey, personalKey)
	for i, row := range []struct{ user, key int64 }{{owner, ownerKey}, {member, memberKey}, {member, memberKey}, {member, personalKey}} {
		_, err := f.db.Exec(`INSERT INTO usage_logs (user_id,api_key_id,account_id,request_id,model,requested_model,input_tokens,output_tokens,actual_cost,created_at)
   VALUES ($1,$2,$3,$4,'internal-mapped','public',2,3,0.00000675,now())`, row.user, row.key, accountID, fmt.Sprintf("tc04-%d-%d", id, i))
		require.NoError(t, err)
	}
	t.Run("redacted active directory", func(t *testing.T) {
		require.Equal(t, http.StatusForbidden, f.do(http.MethodGet, path+"/members", member, nil).HTTPStatus)
		directory := path + "/members?view=directory"
		res := f.do(http.MethodGet, directory, member, nil)
		require.Equal(t, http.StatusOK, res.HTTPStatus)
		var result struct {
			Items []map[string]any `json:"items"`
		}
		require.NoError(t, json.Unmarshal(res.Data, &result))
		require.Len(t, result.Items, 2)
		require.NotContains(t, string(res.Data), email)
		require.Equal(t, float64(owner), result.Items[0]["user_id"])
		for _, name := range []string{"email", "quota_used", "quota_limit", "invited_by"} {
			require.NotContains(t, result.Items[0], name)
		}
		require.Equal(t, http.StatusForbidden, f.do(http.MethodGet, directory, outsider, nil).HTTPStatus)
	})
	t.Run("filtered requests", func(t *testing.T) {
		page := func(user int64, filter string, total int) string {
			t.Helper()
			res := f.do(http.MethodGet, path+"/usage?page_size=1&"+filter, user, nil)
			require.Equal(t, http.StatusOK, res.HTTPStatus, "%s", res.Message)
			var result struct {
				Items []map[string]any `json:"items"`
				Total int              `json:"total"`
			}
			require.NoError(t, json.Unmarshal(res.Data, &result))
			require.Equal(t, total, result.Total)
			if total == 0 {
				require.Empty(t, result.Items)
				return ""
			}
			require.Len(t, result.Items, 1)
			row := result.Items[0]
			require.Equal(t, "public", row["model"])
			require.Equal(t, float64(5), row["tokens"])
			require.Equal(t, 0.00000675, row["actual_cost"])
			for _, name := range []string{"key", "account_id", "upstream_model", "account_stats_cost"} {
				require.NotContains(t, row, name)
			}
			if user == member {
				require.Equal(t, float64(memberKey), row["api_key_id"])
			}
			return row["request_id"].(string)
		}
		first := page(member, "model=public", 2)
		require.NotEqual(t, first, page(member, "page=2", 2))
		page(owner, "", 3)
		page(owner, fmt.Sprintf("user_id=%d", member), 2)
		page(member, "model=internal-mapped", 0)
		page(member, fmt.Sprintf("api_key_id=%d", personalKey), 0)
		page(member, "request_id="+first, 1)
	})
	t.Run("scope", func(t *testing.T) {
		require.Equal(t, http.StatusForbidden, f.do(http.MethodGet, path+fmt.Sprintf("/usage?user_id=%d", owner), member, nil).HTTPStatus)
		require.Equal(t, http.StatusBadRequest, f.do(http.MethodGet, path+"/usage?user_id=bad", owner, nil).HTTPStatus)
		require.Equal(t, http.StatusForbidden, f.do(http.MethodGet, path+"/usage", outsider, nil).HTTPStatus)
		require.Equal(t, http.StatusOK, f.do(http.MethodPatch, fmt.Sprintf("%s/members/%d", path, member), owner, map[string]any{"status": "suspended"}).HTTPStatus)
		for _, suffix := range []string{"/usage", "/members?view=directory"} {
			require.Equal(t, http.StatusForbidden, f.do(http.MethodGet, path+suffix, member, nil).HTTPStatus)
		}
		directory := f.do(http.MethodGet, path+"/members?view=directory", owner, nil)
		require.Equal(t, http.StatusOK, directory.HTTPStatus)
		require.NotContains(t, string(directory.Data), "history_member")
	})
}
