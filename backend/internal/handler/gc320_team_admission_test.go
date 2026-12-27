//go:build integration

package handler_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	dbent "github.com/Wei-Shaw/sub2api/ent"
)

// gc320 B1/B2 准入与结算闸门验收。
//
// 明镜 #2288 首轮退回的 B1（团队 Key 在认证/准入链上没有被识别为团队 Key）
// 与 B2（成员配额与团队日/月预算「只算不拦」）必须用真实链路验证，不能用
// 打印 PASS 代替：
//   - 真实 PG（隔离库）上的 api_keys / teams / team_members 行；
//   - 真实 repository.NewAPIKeyRepository 的 GetByKeyForAuth（团队上下文装载）；
//   - 真实 service.BillingCacheService.CheckBillingEligibility（准入闸门）；
//   - 真实 service.NewAPIKeyService 的认证缓存（预热 + 驱逐）；
//   - 每条用例回读钱包/配额/账本，确认「不放行时不产生任何扣款」。
//
// 单变量原则（对应明镜意见）：余额、成员额度、日预算、月预算四个维度，
// 每次只让一个维度越界，其余全部合法，逐一验证是哪一个闸门在拒绝。

type gc320AdmissionFixture struct {
	t       *testing.T
	db      *sql.DB
	teamSvc *service.TeamService
	apiKeys *service.APIKeyService
	billing *service.BillingCacheService
	team    *gc320TeamFixture
}

func newGC320AdmissionFixture(t *testing.T, db *sql.DB) *gc320AdmissionFixture {
	t.Helper()
	teamRepo := repository.NewTeamCollaborationRepository(db)
	entClient := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	t.Cleanup(func() { _ = entClient.Close() })
	apiKeyRepo := repository.NewAPIKeyRepository(entClient, db)
	cfg := &config.Config{}
	cfg.Default.RateMultiplier = 1.0

	billing := service.NewBillingCacheService(nil, repository.NewUserRepository(entClient, db), nil, apiKeyRepo, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	billing.SetTeamRepository(teamRepo)

	apiKeys := service.NewAPIKeyService(apiKeyRepo, repository.NewUserRepository(entClient, db), nil, nil, nil, nil, cfg)

	return &gc320AdmissionFixture{
		t:       t,
		db:      db,
		teamSvc: service.NewTeamService(teamRepo, nil),
		apiKeys: apiKeys,
		billing: billing,
		team:    newGC320TeamFixtureForDB(t, db),
	}
}

// seedTeamKey 建一个团队 + owner + 一张归属于团队的 Key，并把钱包/预算/配额写成指定值。
// 返回值：teamID、keyID、key 明文、owner 用户 ID。
func (f *gc320AdmissionFixture) seedTeamKey(tag string, setup func(teamID, keyID, ownerID int64, memberID int64)) (int64, int64, string, int64, int64) {
	f.t.Helper()
	owner, _ := f.team.createUser("adm_" + tag)
	teamID := f.createTeamDirect(owner, "ADM "+tag)

	keyValue := fmt.Sprintf("sk-gc320adm-%s-%d", tag, time.Now().UnixNano())
	var keyID int64
	require.NoError(f.t, f.db.QueryRow(
		`INSERT INTO api_keys (user_id, team_id, key, name, status, quota, quota_used)
		 VALUES ($1, $2, $3, $4, 'active', 0, 0) RETURNING id`,
		owner, teamID, keyValue, "adm-key-"+tag,
	).Scan(&keyID))

	var memberID int64
	require.NoError(f.t, f.db.QueryRow(
		`SELECT id FROM team_members WHERE team_id = $1 AND user_id = $2 AND deleted_at IS NULL`,
		teamID, owner,
	).Scan(&memberID))

	if setup != nil {
		setup(teamID, keyID, owner, memberID)
	}
	return teamID, keyID, keyValue, owner, memberID
}

// createTeamDirect 直接落一条团队行（绕过 HTTP，便于精确控制钱包/预算初值）。
func (f *gc320AdmissionFixture) createTeamDirect(ownerID int64, name string) int64 {
	f.t.Helper()
	var teamID int64
	require.NoError(f.t, f.db.QueryRow(
		`INSERT INTO teams (name, owner_user_id, status) VALUES ($1, $2, 'active') RETURNING id`,
		name, ownerID,
	).Scan(&teamID))
	require.NoError(f.t, f.db.QueryRow(
		`INSERT INTO team_members (team_id, user_id, role, status, quota_limit, quota_used)
		 VALUES ($1, $2, 'owner', 'active', 0, 0) RETURNING id`,
		teamID, ownerID,
	).Scan(new(int64)))
	f.t.Cleanup(func() { f.team.cleanupTeam(teamID) })
	return teamID
}

// authKey 走真实认证路径（repository.GetByKeyForAuth → 团队上下文 → APIKeyService 缓存）。
func (f *gc320AdmissionFixture) authKey(keyValue string) *service.APIKey {
	f.t.Helper()
	key, _, err := f.apiKeys.ValidateKey(context.Background(), keyValue)
	require.NoError(f.t, err, "team key must authenticate")
	require.NotNil(f.t, key)
	return key
}

// elig 走真实准入闸门。
func (f *gc320AdmissionFixture) elig(key *service.APIKey) error {
	f.t.Helper()
	return f.billing.CheckBillingEligibility(context.Background(), key.User, key, key.Group, nil, "")
}

// readWalletState 回读团队钱包 / 成员配额 / 团队日用量，用于断言「拒绝不产生扣款」。
type gc320WalletState struct {
	TeamBalance     float64
	TeamDailyUsage  float64
	TeamMonthUsage  float64
	MemberQuotaUsed float64
	UserBalance     float64
}

func (f *gc320AdmissionFixture) readWalletState(teamID, memberID, userID int64) gc320WalletState {
	f.t.Helper()
	var st gc320WalletState
	require.NoError(f.t, f.db.QueryRow(
		`SELECT balance::double precision, daily_usage_usd::double precision, monthly_usage_usd::double precision
		   FROM teams WHERE id = $1`, teamID,
	).Scan(&st.TeamBalance, &st.TeamDailyUsage, &st.TeamMonthUsage))
	require.NoError(f.t, f.db.QueryRow(
		`SELECT quota_used::double precision FROM team_members WHERE id = $1`, memberID,
	).Scan(&st.MemberQuotaUsed))
	require.NoError(f.t, f.db.QueryRow(
		`SELECT balance::double precision FROM users WHERE id = $1`, userID,
	).Scan(&st.UserBalance))
	return st
}

func (f *gc320AdmissionFixture) setTeamWallet(teamID int64, balance float64) {
	f.t.Helper()
	_, err := f.db.Exec(`UPDATE teams SET balance = $1 WHERE id = $2`, balance, teamID)
	require.NoError(f.t, err)
}

func (f *gc320AdmissionFixture) setUserBalance(userID int64, balance float64) {
	f.t.Helper()
	_, err := f.db.Exec(`UPDATE users SET balance = $1 WHERE id = $2`, balance, userID)
	require.NoError(f.t, err)
}

func (f *gc320AdmissionFixture) setMemberQuota(memberID int64, limit, used float64) {
	f.t.Helper()
	_, err := f.db.Exec(
		`UPDATE team_members SET quota_limit = $1, quota_used = $2 WHERE id = $3`,
		limit, used, memberID,
	)
	require.NoError(f.t, err)
}

// errCode 取业务错误码（infraerrors.ApplicationError 的 Reason 字段）。
// 本仓错误类型把 reason 做成嵌入 Status 的字段而非方法，故用 errors.As 取值。
func gc320ErrCode(err error) string {
	if err == nil {
		return ""
	}
	var appErr *infraerrors.ApplicationError
	if errors.As(err, &appErr) && appErr != nil {
		return appErr.Reason
	}
	return err.Error()
}

// TestGC320B1TeamKeyAdmissionGates 覆盖明镜 B1 的四个拒绝态 + 两个放行对照，
// 全部走真实 GetByKeyForAuth + CheckBillingEligibility，并回读钱包确认无扣款。
func TestGC320B1TeamKeyAdmissionGates(t *testing.T) {
	db := newGC320TeamFixture(t).db
	f := newGC320AdmissionFixture(t, db)

	t.Run("team_key_carries_team_context", func(t *testing.T) {
		teamID, keyID, keyValue, ownerID, memberID := f.seedTeamKey("ctx", func(teamID, keyID, ownerID, memberID int64) {
			f.setTeamWallet(teamID, 100)
		})
		_ = keyID

		key := f.authKey(keyValue)
		require.NotNil(t, key.TeamID, "team key must carry TeamID through auth")
		require.Equal(t, teamID, *key.TeamID)
		require.NotNil(t, key.Team, "team key must carry team context")
		require.Equal(t, teamID, key.Team.ID)
		require.Equal(t, service.TeamStatusActive, key.Team.Status)
		require.InDelta(t, 100.0, key.Team.Balance, 1e-9)
		require.NotNil(t, key.TeamMember, "team key must carry member context")
		require.Equal(t, memberID, key.TeamMember.ID)
		require.Equal(t, service.TeamRoleOwner, key.TeamMember.Role)
		require.Equal(t, service.TeamMemberStatusActive, key.TeamMember.Status)
		require.Equal(t, ownerID, key.UserID)

		// 放行对照：团队有余额、成员 active、无配额/预算限制 → 准入通过。
		require.NoError(t, f.elig(key), "baseline team key must be admitted")

		before := f.readWalletState(teamID, memberID, ownerID)
		require.InDelta(t, 100.0, before.TeamBalance, 1e-9)
	})

	t.Run("member_personal_balance_zero_uses_team_wallet", func(t *testing.T) {
		// 单变量：成员个人余额 = 0，其余（团队余额/成员配额/团队预算）全部合法。
		teamID, _, keyValue, ownerID, memberID := f.seedTeamKey("memberbal", func(teamID, keyID, ownerID, memberID int64) {
			f.setTeamWallet(teamID, 100)
			f.setUserBalance(ownerID, 0)
		})

		key := f.authKey(keyValue)
		require.NoError(t, f.elig(key),
			"team with balance must admit even when member personal balance is 0")

		after := f.readWalletState(teamID, memberID, ownerID)
		require.InDelta(t, 100.0, after.TeamBalance, 1e-9, "admission itself must not charge")
		require.InDelta(t, 0.0, after.TeamDailyUsage, 1e-9)
	})

	t.Run("team_balance_zero_rejects_even_if_member_rich", func(t *testing.T) {
		// 单变量：团队余额 = 0，成员个人余额 = 100。团队 Key 不得改用个人余额。
		teamID, _, keyValue, ownerID, memberID := f.seedTeamKey("teambal0", func(teamID, keyID, ownerID, memberID int64) {
			f.setTeamWallet(teamID, 0)
			f.setUserBalance(ownerID, 100)
		})

		key := f.authKey(keyValue)
		err := f.elig(key)
		require.Error(t, err, "empty team wallet must reject the team key")
		require.Equal(t, "INSUFFICIENT_TEAM_BALANCE", gc320ErrCode(err))

		after := f.readWalletState(teamID, memberID, ownerID)
		require.InDelta(t, 0.0, after.TeamBalance, 1e-9, "rejection must not charge team wallet")
		require.InDelta(t, 100.0, after.UserBalance, 1e-9, "rejection must not touch personal balance")
	})

	t.Run("member_quota_exhausted_rejects", func(t *testing.T) {
		// 单变量：成员配额打满（limit=1, used=5），团队余额 100，无团队预算。
		teamID, _, keyValue, ownerID, memberID := f.seedTeamKey("memberquota", func(teamID, keyID, ownerID, memberID int64) {
			f.setTeamWallet(teamID, 100)
			f.setMemberQuota(memberID, 1, 5)
		})

		key := f.authKey(keyValue)
		err := f.elig(key)
		require.Error(t, err, "exhausted member quota must reject")
		require.Equal(t, "TEAM_MEMBER_QUOTA_EXHAUSTED", gc320ErrCode(err))

		after := f.readWalletState(teamID, memberID, ownerID)
		require.InDelta(t, 100.0, after.TeamBalance, 1e-9)
		require.InDelta(t, 5.0, after.MemberQuotaUsed, 1e-9, "rejection must not consume more quota")
	})

	t.Run("team_daily_budget_exhausted_rejects", func(t *testing.T) {
		// 单变量：团队日预算打满（daily_limit=1, daily_usage=10），成员配额合法，余额 100。
		teamID, _, keyValue, ownerID, memberID := f.seedTeamKey("dailybudget", func(teamID, keyID, ownerID, memberID int64) {
			f.setTeamWallet(teamID, 100)
			_, err := f.db.Exec(
				`UPDATE teams SET daily_limit_usd = 1, daily_usage_usd = 10, daily_window_start = NOW()
				 WHERE id = $1`, teamID)
			require.NoError(t, err)
		})

		key := f.authKey(keyValue)
		err := f.elig(key)
		require.Error(t, err, "exhausted daily budget must reject")
		require.Equal(t, "TEAM_BUDGET_EXHAUSTED", gc320ErrCode(err))

		after := f.readWalletState(teamID, memberID, ownerID)
		require.InDelta(t, 100.0, after.TeamBalance, 1e-9)
		require.InDelta(t, 10.0, after.TeamDailyUsage, 1e-9)
	})

	t.Run("team_monthly_budget_exhausted_rejects", func(t *testing.T) {
		// 单变量：月预算打满（monthly_limit=1, monthly_usage=10），日预算不限。
		teamID, _, keyValue, ownerID, memberID := f.seedTeamKey("monthbudget", func(teamID, keyID, ownerID, memberID int64) {
			f.setTeamWallet(teamID, 100)
			_, err := f.db.Exec(
				`UPDATE teams SET monthly_limit_usd = 1, monthly_usage_usd = 10, monthly_window_start = NOW()
				 WHERE id = $1`, teamID)
			require.NoError(t, err)
		})

		key := f.authKey(keyValue)
		err := f.elig(key)
		require.Error(t, err, "exhausted monthly budget must reject")
		require.Equal(t, "TEAM_BUDGET_EXHAUSTED", gc320ErrCode(err))

		after := f.readWalletState(teamID, memberID, ownerID)
		require.InDelta(t, 100.0, after.TeamBalance, 1e-9)
	})

	t.Run("member_suspended_rejects", func(t *testing.T) {
		teamID, _, keyValue, ownerID, memberID := f.seedTeamKey("suspended", func(teamID, keyID, ownerID, memberID int64) {
			f.setTeamWallet(teamID, 100)
			_, err := f.db.Exec(`UPDATE team_members SET status = 'suspended' WHERE id = $1`, memberID)
			require.NoError(t, err)
		})

		key := f.authKey(keyValue)
		err := f.elig(key)
		require.Error(t, err, "suspended member must reject")
		require.Equal(t, "TEAM_NOT_MEMBER", gc320ErrCode(err))

		after := f.readWalletState(teamID, memberID, ownerID)
		require.InDelta(t, 100.0, after.TeamBalance, 1e-9)
	})

	t.Run("member_removed_rejects", func(t *testing.T) {
		teamID, _, keyValue, ownerID, memberID := f.seedTeamKey("removed", func(teamID, keyID, ownerID, memberID int64) {
			f.setTeamWallet(teamID, 100)
			_, err := f.db.Exec(
				`UPDATE team_members SET status = 'removed', deleted_at = NOW() WHERE id = $1`, memberID)
			require.NoError(t, err)
		})

		key := f.authKey(keyValue)
		err := f.elig(key)
		require.Error(t, err, "removed member must reject")
		require.Equal(t, "TEAM_NOT_MEMBER", gc320ErrCode(err))

		after := f.readWalletState(teamID, memberID, ownerID)
		require.InDelta(t, 100.0, after.TeamBalance, 1e-9)
	})

	t.Run("team_disabled_rejects", func(t *testing.T) {
		teamID, _, keyValue, ownerID, memberID := f.seedTeamKey("teamdisabled", func(teamID, keyID, ownerID, memberID int64) {
			f.setTeamWallet(teamID, 100)
			_, err := f.db.Exec(`UPDATE teams SET status = 'disabled' WHERE id = $1`, teamID)
			require.NoError(t, err)
		})

		key := f.authKey(keyValue)
		err := f.elig(key)
		require.Error(t, err, "disabled team must reject")
		require.Equal(t, "TEAM_DISABLED", gc320ErrCode(err))

		after := f.readWalletState(teamID, memberID, ownerID)
		require.InDelta(t, 100.0, after.TeamBalance, 1e-9)
	})

	t.Run("team_dissolved_in_flight_key_rejects", func(t *testing.T) {
		// 团队软删（在途解散）：Key 仍在，但团队不可见 → TEAM_DISABLED，
		// 绝不退化成个人余额分支。
		teamID, _, keyValue, ownerID, memberID := f.seedTeamKey("dissolved", func(teamID, keyID, ownerID, memberID int64) {
			f.setTeamWallet(teamID, 100)
			f.setUserBalance(ownerID, 500)
			_, err := f.db.Exec(`UPDATE teams SET deleted_at = NOW() WHERE id = $1`, teamID)
			require.NoError(t, err)
		})

		key := f.authKey(keyValue)
		err := f.elig(key)
		require.Error(t, err, "dissolved team must reject the key")
		require.Equal(t, "TEAM_DISABLED", gc320ErrCode(err))

		after := f.readWalletState(teamID, memberID, ownerID)
		require.InDelta(t, 500.0, after.UserBalance, 1e-9, "must not fall back to personal balance")
	})

	t.Run("warm_snapshot_keeps_team_context", func(t *testing.T) {
		// B1 关键回归：命中认证缓存（预热快照）时，团队上下文必须还在。
		// 否则第一次请求走 DB 能看到团队，第二次走快照就"看不到团队"，
		// 团队余额/配额/预算闸门静默失效 —— 这正是明镜 B1 的实测现象。
		teamID, _, keyValue, ownerID, memberID := f.seedTeamKey("warmsnap", func(teamID, keyID, ownerID, memberID int64) {
			f.setTeamWallet(teamID, 100)
		})
		_ = memberID
		_ = ownerID

		first := f.authKey(keyValue) // 未命中 → 回源 DB 并写入快照
		require.NotNil(t, first.Team)
		require.NotNil(t, first.TeamMember)

		second := f.authKey(keyValue) // 命中快照
		require.NotNil(t, second.TeamID, "warm snapshot must keep TeamID")
		require.Equal(t, teamID, *second.TeamID)
		require.NotNil(t, second.Team, "warm snapshot must keep team context")
		require.Equal(t, teamID, second.Team.ID)
		require.InDelta(t, 100.0, second.Team.Balance, 1e-9)
		require.NotNil(t, second.TeamMember, "warm snapshot must keep member context")

		require.NoError(t, f.elig(second), "warm snapshot must still be admitted")
	})

	t.Run("personal_key_unaffected", func(t *testing.T) {
		// 个人 Key 行为不变：无团队字段，仍走个人余额闸门。
		userID, _ := f.team.createUser("personal")
		f.setUserBalance(userID, 50)
		keyValue := fmt.Sprintf("sk-gc320personal-%d", time.Now().UnixNano())
		var keyID int64
		require.NoError(t, f.db.QueryRow(
			`INSERT INTO api_keys (user_id, key, name, status, quota, quota_used)
			 VALUES ($1, $2, 'personal-key', 'active', 0, 0) RETURNING id`,
			userID, keyValue,
		).Scan(&keyID))
		t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM api_keys WHERE id = $1`, keyID) })

		key := f.authKey(keyValue)
		require.Nil(t, key.TeamID, "personal key must not carry TeamID")
		require.Nil(t, key.Team)
		require.Nil(t, key.TeamMember)
		require.NoError(t, f.elig(key), "personal key with balance must still be admitted")

		// 个人余额 0 → 个人闸门拒绝（与改动前同码）
		f.setUserBalance(userID, 0)
		f.apiKeys.InvalidateAuthCacheByUserID(context.Background(), userID)
		key = f.authKey(keyValue)
		err := f.elig(key)
		require.Error(t, err)
		require.Equal(t, "INSUFFICIENT_BALANCE", gc320ErrCode(err))

		var balance float64
		require.NoError(t, f.db.QueryRow(`SELECT balance::double precision FROM users WHERE id = $1`, userID).Scan(&balance))
		require.InDelta(t, 0.0, balance, 1e-9)
	})
}

// asServiceError 已随 gc320ErrCode 改用 errors.As 而移除。
