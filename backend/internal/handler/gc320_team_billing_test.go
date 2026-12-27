//go:build integration

package handler_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// GC320 团队计费通道测试（TC13–TC14）。
// 覆盖晓 07:02 指示的三条硬约束：
//   1. 同一请求只扣一个获准主体（团队 Key → 团队钱包，个人 Key → 本人），绝不双扣；
//   2. 保留用量与付款主体审计（team_usage_daily + PayerTeamID/CollectedAmount）；
//   3. owner 兜底仅在「团队在途已解散」时生效，不把余额不足/普通失败扩大成转扣个人。

// gc320BillingFixture 直接驱动 usage billing 仓库的夹具。
type gc320BillingFixture struct {
	t    *testing.T
	db   *sql.DB
	repo service.UsageBillingBatchRepository
}

func newGC320BillingFixture(t *testing.T) *gc320BillingFixture {
	t.Helper()
	master := newGC320TeamFixture(t)
	return &gc320BillingFixture{t: t, db: master.db, repo: repository.NewUsageBillingRepository(nil, master.db)}
}

// createKey 建个人或团队 Key（teamID=nil 表示个人 Key）。
func (f *gc320BillingFixture) createKey(userID int64, teamID *int64) int64 {
	f.t.Helper()
	key := fmt.Sprintf("sk-gc320-billing-%d", time.Now().UnixNano())
	var id int64
	var err error
	if teamID != nil {
		err = f.db.QueryRow(
			`INSERT INTO api_keys (user_id, team_id, key, name, status) VALUES ($1, $2, $3, 'billing-test', 'active') RETURNING id`,
			userID, *teamID, key,
		).Scan(&id)
	} else {
		err = f.db.QueryRow(
			`INSERT INTO api_keys (user_id, key, name, status) VALUES ($1, $2, 'billing-test', 'active') RETURNING id`,
			userID, key,
		).Scan(&id)
	}
	require.NoError(f.t, err)
	return id
}

func (f *gc320BillingFixture) cmd(requestID string, keyID, userID int64, cost float64) *service.UsageBillingCommand {
	return &service.UsageBillingCommand{
		RequestID:    requestID,
		APIKeyID:     keyID,
		UserID:       userID,
		AccountID:    1,
		AccountType:  "oauth",
		Model:        "claude-3-5-sonnet",
		BillingType:  1,
		InputTokens:  100,
		OutputTokens: 50,
		BalanceCost:  cost,
	}
}

// TestGC320TC13 团队 Key 只扣团队钱包、个人 Key 只扣本人；用量记到 team_usage_daily 并回报付款主体。
func TestGC320TC13(t *testing.T) {
	f := newGC320BillingFixture(t)
	teamFix := newGC320TeamFixtureForDB(t, f.db)
	owner, _ := teamFix.createUser("tc13_owner")
	member, _ := teamFix.createUser("tc13_member")

	require.NoError(t, teamFix.setBalance(owner, "200.00000000"))
	require.NoError(t, teamFix.setBalance(member, "200.00000000"))

	resp := teamFix.do("POST", "/api/v1/teams", owner, map[string]any{"name": "TC13 Billing Team"})
	teamID := gc320TeamID(t, resp)
	defer teamFix.cleanupTeam(teamID)

	// 团队钱包注资 100
	dep := teamFix.do("POST", fmt.Sprintf("/api/v1/teams/%d/wallet/deposit", teamID), owner, map[string]any{
		"amount": 100, "ref_id": "tc13-dep",
	})
	require.Equal(t, 200, dep.HTTPStatus, "message=%s", dep.Message)

	// member 需真实入队，团队计费才会累加其成员配额（team_members 行必须存在）。
	teamFix.joinTeam(t, teamID, owner, member)

	teamKeyID := f.createKey(member, &teamID)
	personalKeyID := f.createKey(member, nil)

	ctx := context.Background()
	// 存款后取基准：owner 存了 100，其个人余额已变 100，后续断言以此为准。
	ownerBase := teamFix.userBalanceFloat(owner)
	memberBase := teamFix.userBalanceFloat(member)
	teamBase := teamFix.userBalanceFloat(teamID, "team")

	// 团队 Key 请求：扣团队，不扣成员个人
	teamCost := 7.5
	res, err := f.repo.Apply(ctx, f.cmd("tc13-req-team", teamKeyID, member, teamCost))
	require.NoError(t, err)
	require.True(t, res.Applied)
	require.NotNil(t, res.PayerTeamID, "team key billing must report team payer")
	require.Equal(t, teamID, *res.PayerTeamID)
	require.InDelta(t, teamCost, res.CollectedAmount, 1e-9)
	require.Nil(t, res.FallbackOwnerUserID, "no owner fallback for a live team")
	require.InDelta(t, teamBase-teamCost, teamFix.userBalanceFloat(teamID, "team"), 1e-6, "team wallet must be debited")
	require.InDelta(t, memberBase, teamFix.userBalanceFloat(member), 1e-6, "member personal balance must stay untouched")
	require.InDelta(t, ownerBase, teamFix.userBalanceFloat(owner), 1e-6, "owner personal balance must stay untouched")

	// 个人 Key 请求：扣本人，不扣团队
	personalCost := 3.25
	res2, err := f.repo.Apply(ctx, f.cmd("tc13-req-personal", personalKeyID, member, personalCost))
	require.NoError(t, err)
	require.True(t, res2.Applied)
	require.Nil(t, res2.PayerTeamID, "personal key billing must not report a team payer")
	require.InDelta(t, memberBase-personalCost, teamFix.userBalanceFloat(member), 1e-6, "personal key must debit member")
	require.InDelta(t, teamBase-teamCost, teamFix.userBalanceFloat(teamID, "team"), 1e-6, "personal key must not touch team wallet")

	// 幂等：同 request_id 重放不重复扣
	replay, err := f.repo.Apply(ctx, f.cmd("tc13-req-team", teamKeyID, member, teamCost))
	require.NoError(t, err)
	require.False(t, replay.Applied, "duplicate request id must not apply twice")
	require.InDelta(t, teamBase-teamCost, teamFix.userBalanceFloat(teamID, "team"), 1e-6)

	// 用量审计：team_usage_daily 有该成员的当日聚合
	var requests int64
	var actualRaw string
	require.NoError(t, f.db.QueryRow(
		`SELECT requests, actual_cost::text FROM team_usage_daily
		  WHERE team_id = $1 AND user_id = $2 AND bucket_date = (NOW() AT TIME ZONE 'UTC')::date`,
		teamID, member,
	).Scan(&requests, &actualRaw))
	require.Equal(t, int64(1), requests, "only the team-key request counts toward team usage")
	require.InDelta(t, teamCost, mustParseFloat(t, actualRaw), 1e-6)

	// 成员配额累加：member 的 quota_used 加了团队那笔
	var quotaUsed float64
	require.NoError(t, f.db.QueryRow(
		`SELECT quota_used::double precision FROM team_members WHERE team_id = $1 AND user_id = $2`,
		teamID, member,
	).Scan(&quotaUsed))
	require.InDelta(t, teamCost, quotaUsed, 1e-6)
}

// TestGC320TC14 owner 兜底仅在团队在途解散时生效；余额不足与非解散失败不得转扣个人。
func TestGC320TC14(t *testing.T) {
	f := newGC320BillingFixture(t)
	teamFix := newGC320TeamFixtureForDB(t, f.db)
	owner, _ := teamFix.createUser("tc14_owner")
	member, _ := teamFix.createUser("tc14_member")

	require.NoError(t, teamFix.setBalance(owner, "500.00000000"))
	require.NoError(t, teamFix.setBalance(member, "500.00000000"))

	resp := teamFix.do("POST", "/api/v1/teams", owner, map[string]any{"name": "TC14 Fallback Team"})
	teamID := gc320TeamID(t, resp)

	teamFix.joinTeam(t, teamID, owner, member)

	teamKeyID := f.createKey(member, &teamID)
	ctx := context.Background()

	// 团队余额只有 1 元，请求成本 5：团队被超额扣成负、owner 个人不得被扣
	dep := teamFix.do("POST", fmt.Sprintf("/api/v1/teams/%d/wallet/deposit", teamID), owner, map[string]any{
		"amount": 1, "ref_id": "tc14-dep",
	})
	require.Equal(t, 200, dep.HTTPStatus, "message=%s", dep.Message)
	// 存款后取基准：owner 已付出 1，个人余额为 499。
	ownerBase := teamFix.userBalanceFloat(owner)
	memberBase := teamFix.userBalanceFloat(member)

	res, err := f.repo.Apply(ctx, f.cmd("tc14-req-overdraft", teamKeyID, member, 5))
	require.NoError(t, err, "team overdraft must not error out the billing path")
	require.NotNil(t, res.PayerTeamID)
	require.Equal(t, teamID, *res.PayerTeamID, "payer stays the team")
	require.Nil(t, res.FallbackOwnerUserID, "insufficient team balance must NOT fall back to owner")
	require.True(t, res.BalanceOverdrafted, "overdraft must be flagged")
	require.InDelta(t, ownerBase, teamFix.userBalanceFloat(owner), 1e-6, "owner personal balance must stay untouched on overdraft")
	require.InDelta(t, memberBase, teamFix.userBalanceFloat(member), 1e-6)
	require.InDelta(t, 1-5, teamFix.userBalanceFloat(teamID, "team"), 1e-6, "team wallet goes negative, not owner")

	// 团队在途解散：先软删团队行，再让既有 Key 的请求结算 → 转扣 owner 个人
	_, err = f.db.Exec(`UPDATE teams SET deleted_at = NOW() WHERE id = $1`, teamID)
	require.NoError(t, err)

	ownerBefore := teamFix.userBalanceFloat(owner)
	memberBefore := teamFix.userBalanceFloat(member)

	res2, err := f.repo.Apply(ctx, f.cmd("tc14-req-dissolved", teamKeyID, member, 2.5))
	require.NoError(t, err)
	require.NotNil(t, res2.FallbackOwnerUserID, "dissolved-in-flight must fall back to owner")
	require.Equal(t, owner, *res2.FallbackOwnerUserID)
	require.InDelta(t, 2.5, res2.CollectedAmount, 1e-9)
	require.InDelta(t, ownerBefore-2.5, teamFix.userBalanceFloat(owner), 1e-6, "owner pays the in-flight charge")
	require.InDelta(t, memberBefore, teamFix.userBalanceFloat(member), 1e-6, "member must not be charged on fallback")

	// 注：teams.owner_user_id 为 NOT NULL + FK→users，故「软删团队查不到 owner」
	// 这一分支在本 schema 下实际不可达；此处只验证可达路径（下面硬删后 FK 置 NULL）。

	// 团队行被硬删时 api_keys.team_id 由 FK 置 NULL（938 ON DELETE SET NULL），
	// Key 随后按个人 Key 结算 —— 不会静默转扣任何人，也不会免费。
	_, err = f.db.Exec(`DELETE FROM teams WHERE id = $1`, teamID)
	require.NoError(t, err)
	var teamRef sql.NullInt64
	require.NoError(t, f.db.QueryRow(`SELECT team_id FROM api_keys WHERE id = $1`, teamKeyID).Scan(&teamRef))
	require.False(t, teamRef.Valid, "FK must clear team_id when the team row is deleted")

	memberBeforeDetach := teamFix.userBalanceFloat(member)
	res3, err := f.repo.Apply(ctx, f.cmd("tc14-req-detached", teamKeyID, member, 1.0))
	require.NoError(t, err)
	require.Nil(t, res3.PayerTeamID, "detached key bills as a personal key")
	require.Nil(t, res3.FallbackOwnerUserID)
	require.InDelta(t, memberBeforeDetach-1.0, teamFix.userBalanceFloat(member), 1e-6)
}
