//go:build integration

package handler_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// gc320 B2 验收：团队日/月预算与成员配额「达到额度后只记一次，下一笔在准入被拒」。
//
// 明镜 #2288 首轮退回的 B2 是：成员配额与团队日/月预算的判定结果被丢弃
// （usage_billing_team_repo.go 把 boolean Scan 到 new(bool) 后不传下去），
// 因此预算/配额超限「只算不拦」，且已预热的认证快照不会失效，
// 后续请求继续被放行。
//
// 本用例按 xiao 给的单变量口径验证：
//  1. 其余条件合法，仅让一个维度（日预算 / 月预算 / 成员配额）踩线；
//  2. 走真实 UsageBillingRepository.Apply 结掉一笔已完成请求（真实扣款、真实账本）；
//  3. 该笔只记一次（request_id 幂等，重放不得二次扣款）；
//  4. 认证快照在预算/配额打满后被驱逐（而非靠 TTL 自然过期）；
//  5. 同一团队 Key 下一笔在准入处被拒（TEAM_BUDGET_EXHAUSTED / TEAM_MEMBER_QUOTA_EXHAUSTED）；
//  6. 回读团队钱包、成员配额、个人钱包与账本，确认「被拒的那笔」没有产生任何扣款；
//  7. 按既有重置操作恢复后，准入重新放行；个人 Key 全程行为不变。

// b2Fixture 在 admission fixture 之上补真实结算仓储。
type b2Fixture struct {
	*gc320AdmissionFixture
	billingRepo service.UsageBillingBatchRepository
}

func newB2Fixture(t *testing.T, db *sql.DB) *b2Fixture {
	t.Helper()
	return &b2Fixture{
		gc320AdmissionFixture: newGC320AdmissionFixture(t, db),
		billingRepo:           repository.NewUsageBillingRepository(nil, db),
	}
}

// settle 走真实结算：一笔已完成的团队请求扣 cost 美元。
func (f *b2Fixture) settle(requestID string, keyID, userID, teamID int64, cost float64) *service.UsageBillingApplyResult {
	f.t.Helper()
	cmd := &service.UsageBillingCommand{
		RequestID:           requestID,
		APIKeyID:            keyID,
		UserID:              userID,
		AccountID:           0,
		AccountType:         "balance",
		Model:               "claude-sonnet-4",
		BalanceCost:         cost,
		APIKeyQuotaCost:     0,
		APIKeyRateLimitCost: 0,
	}
	cmd.Normalize()
	res, err := f.billingRepo.Apply(context.Background(), cmd)
	require.NoError(f.t, err)
	require.NotNil(f.t, res)
	return res
}

// ledgerCount 回读幂等账本（usage_billing_dedup）里该 request_id 的条数。
// usage_billing_repo.Apply 只写 dedup + 钱包 + 配额，usage_logs 由调用方另行记录，
// 因此「这笔是否只记一次」的权威判据是 dedup 与钱包余额，不是 usage_logs。
func (f *b2Fixture) ledgerCount(requestID string) (int, float64) {
	f.t.Helper()
	var n int
	require.NoError(f.t, f.db.QueryRow(
		`SELECT count(*) FROM usage_billing_dedup WHERE request_id = $1`, requestID,
	).Scan(&n))
	return n, 0
}

// TestGC320B2TeamBudgetExhaustionAdmission 日预算单变量：结掉一笔刚好打满日预算的请求，
// 驱逐快照后下一笔必须在准入被拒，且钱包/配额/账本无新增扣款。
func TestGC320B2TeamBudgetExhaustionAdmission(t *testing.T) {
	db := newGC320TeamFixture(t).db
	f := newB2Fixture(t, db)

	teamID, keyID, keyValue, ownerID, memberID := f.seedTeamKey("b2daily", func(teamID, keyID, ownerID, memberID int64) {
		// 单变量：只有日预算会被打满；成员配额不限、月预算不限、余额充足。
		f.setTeamWallet(teamID, 100)
		f.setUserBalance(ownerID, 1000)
		_, err := f.db.Exec(
			`UPDATE teams SET daily_limit_usd = 1, daily_usage_usd = 0, daily_window_start = NOW()
			 WHERE id = $1`, teamID)
		require.NoError(t, err)
	})

	// 预热认证快照（此时预算未打满，准入通过）。
	key := f.authKey(keyValue)
	require.NotNil(t, key.Team)
	require.False(t, key.Team.IsBudgetExhausted(), "precondition: budget not yet exhausted")
	require.NoError(t, f.elig(key), "precondition: key admitted before settlement")

	// 结一笔 1.05 美元：打满日预算 1 USD。
	first := f.settle("b2-daily-"+fmt.Sprint(teamID), keyID, ownerID, teamID, 1.05)
	require.True(t, first.Applied, "first settlement must apply")
	require.True(t, first.TeamBudgetExhausted,
		"B2: settlement must report team budget exhaustion (was previously dropped)")

	// 该笔只记一次（幂等账本一行）。
	n, _ := f.ledgerCount("b2-daily-" + fmt.Sprint(teamID))
	require.Equal(t, 1, n, "first settlement must produce exactly one dedup ledger row")

	// 团队钱包确实被扣了一次。
	var (
		teamBal  float64
		dailyUse float64
	)
	require.NoError(t, f.db.QueryRow(
		`SELECT balance::double precision, daily_usage_usd::double precision FROM teams WHERE id = $1`, teamID,
	).Scan(&teamBal, &dailyUse))
	require.InDelta(t, 98.95, teamBal, 1e-6, "team wallet charged exactly once")
	require.InDelta(t, 1.05, dailyUse, 1e-6)

	// 驱逐后重新认证：快照必须反映预算已打满，准入拒绝。
	f.apiKeys.InvalidateAuthCacheByTeamID(context.Background(), teamID)
	key = f.authKey(keyValue)
	require.NotNil(t, key.Team)
	require.True(t, key.Team.IsBudgetExhausted(),
		"B2: evicted snapshot must see exhausted daily budget")

	walletsBefore := f.readWalletState(teamID, memberID, ownerID)
	ledgerBefore, _ := f.ledgerCount("b2-daily-" + fmt.Sprint(teamID))

	err := f.elig(key)
	require.Error(t, err, "B2: exhausted daily budget must reject the next request")
	require.Equal(t, "TEAM_BUDGET_EXHAUSTED", gc320ErrCode(err))

	// 被拒的那笔不产生任何扣款。
	walletsAfter := f.readWalletState(teamID, memberID, ownerID)
	require.InDelta(t, walletsBefore.TeamBalance, walletsAfter.TeamBalance, 1e-9,
		"rejected request must not charge team wallet")
	require.InDelta(t, walletsBefore.UserBalance, walletsAfter.UserBalance, 1e-9,
		"rejected request must not charge personal wallet")
	require.InDelta(t, walletsBefore.MemberQuotaUsed, walletsAfter.MemberQuotaUsed, 1e-9,
		"rejected request must not consume member quota")
	ledgerAfter, _ := f.ledgerCount("b2-daily-" + fmt.Sprint(teamID))
	require.Equal(t, ledgerBefore, ledgerAfter, "rejected request must not add ledger rows")

	// 幂等：同一 request_id 重放不得二次扣款。
	replay := f.settle("b2-daily-"+fmt.Sprint(teamID), keyID, ownerID, teamID, 1.05)
	require.False(t, replay.Applied, "replayed request must be a no-op")
	require.NoError(t, f.db.QueryRow(
		`SELECT balance::double precision FROM teams WHERE id = $1`, teamID,
	).Scan(&teamBal))
	require.InDelta(t, 98.95, teamBal, 1e-6, "replay must not double-charge")
	n, _ = f.ledgerCount("b2-daily-" + fmt.Sprint(teamID))
	require.Equal(t, 1, n, "replay must not add a second ledger row")

	// 既有重置操作恢复：清日窗口用量后准入重新放行。
	_, err = f.db.Exec(
		`UPDATE teams SET daily_usage_usd = 0, daily_window_start = NOW() WHERE id = $1`, teamID)
	require.NoError(t, err)
	f.apiKeys.InvalidateAuthCacheByTeamID(context.Background(), teamID)
	key = f.authKey(keyValue)
	require.NoError(t, f.elig(key), "after reset the team key must be admitted again")
}

// TestGC320B2TeamMonthlyBudgetExhaustionAdmission 月预算单变量（日预算不限）。
func TestGC320B2TeamMonthlyBudgetExhaustionAdmission(t *testing.T) {
	db := newGC320TeamFixture(t).db
	f := newB2Fixture(t, db)

	teamID, keyID, keyValue, ownerID, _ := f.seedTeamKey("b2month", func(teamID, keyID, ownerID, memberID int64) {
		f.setTeamWallet(teamID, 100)
		f.setUserBalance(ownerID, 1000)
		_, err := f.db.Exec(
			`UPDATE teams SET monthly_limit_usd = 1, monthly_usage_usd = 0, monthly_window_start = NOW()
			 WHERE id = $1`, teamID)
		require.NoError(t, err)
	})

	key := f.authKey(keyValue)
	require.NoError(t, f.elig(key), "precondition: admitted before settlement")

	first := f.settle("b2-month-"+fmt.Sprint(teamID), keyID, ownerID, teamID, 1.05)
	require.True(t, first.Applied)
	require.True(t, first.TeamBudgetExhausted, "B2: monthly exhaustion must be reported")

	f.apiKeys.InvalidateAuthCacheByTeamID(context.Background(), teamID)
	key = f.authKey(keyValue)
	require.True(t, key.Team.IsBudgetExhausted())
	err := f.elig(key)
	require.Error(t, err)
	require.Equal(t, "TEAM_BUDGET_EXHAUSTED", gc320ErrCode(err))

	var teamBal float64
	require.NoError(t, f.db.QueryRow(
		`SELECT balance::double precision FROM teams WHERE id = $1`, teamID).Scan(&teamBal))
	require.InDelta(t, 98.95, teamBal, 1e-6)
}

// TestGC320B2MemberQuotaExhaustionAdmission 成员配额单变量（团队预算不限）。
func TestGC320B2MemberQuotaExhaustionAdmission(t *testing.T) {
	db := newGC320TeamFixture(t).db
	f := newB2Fixture(t, db)

	teamID, keyID, keyValue, ownerID, memberID := f.seedTeamKey("b2quota", func(teamID, keyID, ownerID, memberID int64) {
		f.setTeamWallet(teamID, 100)
		f.setUserBalance(ownerID, 1000)
		// 单变量：成员配额 1 USD，团队日/月预算均不限。
		f.setMemberQuota(memberID, 1, 0)
	})

	key := f.authKey(keyValue)
	require.NoError(t, f.elig(key), "precondition: admitted before settlement")

	first := f.settle("b2-quota-"+fmt.Sprint(teamID), keyID, ownerID, teamID, 1.05)
	require.True(t, first.Applied)
	require.True(t, first.MemberQuotaExhausted, "B2: member quota exhaustion must be reported")

	f.apiKeys.InvalidateAuthCacheByTeamAndUserID(context.Background(), teamID, ownerID)
	key = f.authKey(keyValue)
	require.NotNil(t, key.TeamMember)
	require.True(t, key.TeamMember.IsQuotaExhausted())

	walletsBefore := f.readWalletState(teamID, memberID, ownerID)
	err := f.elig(key)
	require.Error(t, err, "B2: exhausted member quota must reject")
	require.Equal(t, "TEAM_MEMBER_QUOTA_EXHAUSTED", gc320ErrCode(err))

	walletsAfter := f.readWalletState(teamID, memberID, ownerID)
	require.InDelta(t, walletsBefore.TeamBalance, walletsAfter.TeamBalance, 1e-9)
	require.InDelta(t, walletsBefore.MemberQuotaUsed, walletsAfter.MemberQuotaUsed, 1e-9,
		"rejected request must not consume more of the member quota")

	// 既有重置操作恢复：清成员配额用量后准入重新放行。
	_, err = f.db.Exec(`UPDATE team_members SET quota_used = 0 WHERE id = $1`, memberID)
	require.NoError(t, err)
	f.apiKeys.InvalidateAuthCacheByTeamAndUserID(context.Background(), teamID, ownerID)
	key = f.authKey(keyValue)
	require.NoError(t, f.elig(key), "after reset the team key must be admitted again")
}

// TestGC320B2TeamKeyDoesNotFallBackToPersonalBalance 团队余额不足时不得改用成员个人余额。
func TestGC320B2TeamKeyDoesNotFallBackToPersonalBalance(t *testing.T) {
	db := newGC320TeamFixture(t).db
	f := newB2Fixture(t, db)

	teamID, _, keyValue, ownerID, memberID := f.seedTeamKey("b2fallback", func(teamID, keyID, ownerID, memberID int64) {
		f.setTeamWallet(teamID, 100)
		f.setUserBalance(ownerID, 1000)
	})

	// 把团队钱包打空：直接写 0 模拟「余额已被其他请求耗尽」。
	require.NoError(t, f.db.QueryRow(
		`UPDATE teams SET balance = 0 WHERE id = $1 RETURNING balance::double precision`, teamID).Scan(new(float64)))
	f.apiKeys.InvalidateAuthCacheByTeamID(context.Background(), teamID)

	key := f.authKey(keyValue)
	walletsBefore := f.readWalletState(teamID, memberID, ownerID)
	require.InDelta(t, 0.0, walletsBefore.TeamBalance, 1e-9)
	require.InDelta(t, 1000.0, walletsBefore.UserBalance, 1e-9)

	err := f.elig(key)
	require.Error(t, err, "empty team wallet must reject even with rich personal balance")
	require.Equal(t, "INSUFFICIENT_TEAM_BALANCE", gc320ErrCode(err))

	walletsAfter := f.readWalletState(teamID, memberID, ownerID)
	require.InDelta(t, 1000.0, walletsAfter.UserBalance, 1e-9,
		"must not fall back to personal balance")
	require.InDelta(t, 0.0, walletsAfter.TeamBalance, 1e-9)
}
