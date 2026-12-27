package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// gc320 B3（#2327）：gemini cached content 是「直调 usageBillingRepo.Apply」的
// 收费路径之一，团队扣款由 repository 的 resolveTeamIDForBillingTx 走团队钱包，
// 因此打满团队预算/成员配额后必须驱逐认证快照，否则下一笔仍按旧快照放行。
//
// 本用例用真实 ApplyCachedContentCharge 代码路径 + 假 repo + 记录型失效器，
// 断言驱逐真的被调用、作用域正确（整团 vs 单成员）、健康结算不动缓存。

// gc320CachedContentLogRepo 只桩住 Create；其余方法不被本用例触达。
type gc320CachedContentLogRepo struct {
	UsageLogRepository
	created int
}

func (r *gc320CachedContentLogRepo) Create(context.Context, *UsageLog) (bool, error) {
	r.created++
	return true, nil
}

func gc320CachedContentIntent(reqID string, apiKeyID, userID, accountID int64) *GeminiCachedContentChargeIntent {
	usage := UsageLog{
		RequestID: reqID,
		APIKeyID:  apiKeyID,
		UserID:    userID,
		AccountID: accountID,
	}
	return &GeminiCachedContentChargeIntent{
		Command: UsageBillingCommand{
			RequestID:       reqID,
			APIKeyID:        apiKeyID,
			UserID:          userID,
			AccountID:       accountID,
			Model:           "gemini-2.0-flash",
			BillingType:     BillingTypeBalance,
			BalanceCost:     0.5,
			APIKeyQuotaCost: 0.5,
		},
		Usage: usage,
	}
}

func TestGC320B3CachedContentChargeEvictsTeamCaches(t *testing.T) {
	const prefix = GeminiCachedContentUsageRequestIDPrefix

	t.Run("team_budget_exhausted_evicts_whole_team", func(t *testing.T) {
		rec := &teamEvictRecorder{}
		repo := &gc320ApplyRepo{result: &UsageBillingApplyResult{
			Applied:             true,
			PayerTeamID:         gc320TeamIDPtr(9201),
			TeamBudgetExhausted: true,
		}}
		s := &GatewayService{
			usageBillingRepo:     repo,
			usageLogRepo:         &gc320CachedContentLogRepo{},
			authCacheInvalidator: rec,
		}
		intent := gc320CachedContentIntent(prefix+"b3-1", 41, 901, 7)
		require.NoError(t, s.ApplyCachedContentCharge(context.Background(), intent))
		require.Equal(t, []int64{9201}, rec.byTeamCalls,
			"cached content 结算打满团队预算后必须整团驱逐")
		require.Empty(t, rec.byTeamUserCx)
	})

	t.Run("member_quota_exhausted_evicts_member_only", func(t *testing.T) {
		rec := &teamEvictRecorder{}
		repo := &gc320ApplyRepo{result: &UsageBillingApplyResult{
			Applied:              true,
			PayerTeamID:          gc320TeamIDPtr(9202),
			MemberQuotaExhausted: true,
		}}
		s := &GatewayService{
			usageBillingRepo:     repo,
			usageLogRepo:         &gc320CachedContentLogRepo{},
			authCacheInvalidator: rec,
		}
		intent := gc320CachedContentIntent(prefix+"b3-2", 42, 902, 7)
		require.NoError(t, s.ApplyCachedContentCharge(context.Background(), intent))
		require.Equal(t, [][2]int64{{9202, 902}}, rec.byTeamUserCx,
			"cached content 结算打满成员配额后只驱逐该成员")
		require.Empty(t, rec.byTeamCalls)
	})

	t.Run("healthy_settlement_does_not_evict", func(t *testing.T) {
		rec := &teamEvictRecorder{}
		repo := &gc320ApplyRepo{result: &UsageBillingApplyResult{
			Applied:     true,
			PayerTeamID: gc320TeamIDPtr(9203),
		}}
		s := &GatewayService{
			usageBillingRepo:     repo,
			usageLogRepo:         &gc320CachedContentLogRepo{},
			authCacheInvalidator: rec,
		}
		intent := gc320CachedContentIntent(prefix+"b3-3", 43, 903, 7)
		require.NoError(t, s.ApplyCachedContentCharge(context.Background(), intent))
		require.Empty(t, rec.byTeamCalls)
		require.Empty(t, rec.byTeamUserCx)
	})

	t.Run("personal_settlement_does_not_evict_team", func(t *testing.T) {
		rec := &teamEvictRecorder{}
		// 个人 Key：PayerTeamID 为 nil。
		repo := &gc320ApplyRepo{result: &UsageBillingApplyResult{
			Applied:             true,
			TeamBudgetExhausted: true,
		}}
		s := &GatewayService{
			usageBillingRepo:     repo,
			usageLogRepo:         &gc320CachedContentLogRepo{},
			authCacheInvalidator: rec,
		}
		intent := gc320CachedContentIntent(prefix+"b3-4", 44, 904, 7)
		require.NoError(t, s.ApplyCachedContentCharge(context.Background(), intent))
		require.Empty(t, rec.byTeamCalls)
		require.Empty(t, rec.byTeamUserCx)
	})

	t.Run("no_invalidator_does_not_panic", func(t *testing.T) {
		repo := &gc320ApplyRepo{result: &UsageBillingApplyResult{
			Applied:             true,
			PayerTeamID:         gc320TeamIDPtr(9205),
			TeamBudgetExhausted: true,
		}}
		s := &GatewayService{usageBillingRepo: repo, usageLogRepo: &gc320CachedContentLogRepo{}}
		intent := gc320CachedContentIntent(prefix+"b3-5", 45, 905, 7)
		require.NotPanics(t, func() {
			require.NoError(t, s.ApplyCachedContentCharge(context.Background(), intent))
		}, "未注入失效器时不得 panic")
	})
}
