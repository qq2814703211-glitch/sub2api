package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// gc320 B3 同根缺口：两条「直调 usageBillingRepo.Apply」的收费路径
// （grok 违规费、gemini cached content）原先都没有接团队认证缓存驱逐，
// 团队预算/成员配额打满后快照不驱逐，下一笔仍按旧快照放行。
//
// evictTeamAuthCachesForBillingResult 是这两条路径共用的按结果驱逐，
// 口径必须与 gateway_usage_billing.go 的 evictTeamUsageAuthCaches 一致：
//   - result == nil 或 !Applied（重复重放）→ 整团 + 该成员都驱逐（保守）；
//   - TeamBudgetExhausted → 整团；
//   - MemberQuotaExhausted → 仅 (team,user)；
//   - 健康结算 → 不动缓存。

func TestGC320B3EvictForBillingResultBranches(t *testing.T) {
	ctx := context.Background()

	t.Run("nil_result_evicts_team_and_member", func(t *testing.T) {
		rec := &teamEvictRecorder{}
		evictTeamAuthCachesForBillingResult(ctx, rec, 7001, 601, nil)
		require.Equal(t, []int64{7001}, rec.byTeamCalls)
		require.Equal(t, [][2]int64{{7001, 601}}, rec.byTeamUserCx)
	})

	t.Run("not_applied_replay_evicts_team_and_member", func(t *testing.T) {
		rec := &teamEvictRecorder{}
		evictTeamAuthCachesForBillingResult(ctx, rec, 7002, 602,
			&UsageBillingApplyResult{Applied: false})
		require.Equal(t, []int64{7002}, rec.byTeamCalls)
		require.Equal(t, [][2]int64{{7002, 602}}, rec.byTeamUserCx)
	})

	t.Run("team_budget_exhausted_evicts_whole_team", func(t *testing.T) {
		rec := &teamEvictRecorder{}
		evictTeamAuthCachesForBillingResult(ctx, rec, 7003, 603,
			&UsageBillingApplyResult{Applied: true, TeamBudgetExhausted: true})
		require.Equal(t, []int64{7003}, rec.byTeamCalls)
		require.Empty(t, rec.byTeamUserCx, "team budget exhaustion must not narrow to one member")
	})

	t.Run("member_quota_exhausted_evicts_member_only", func(t *testing.T) {
		rec := &teamEvictRecorder{}
		evictTeamAuthCachesForBillingResult(ctx, rec, 7004, 604,
			&UsageBillingApplyResult{Applied: true, MemberQuotaExhausted: true})
		require.Equal(t, [][2]int64{{7004, 604}}, rec.byTeamUserCx)
		require.Empty(t, rec.byTeamCalls, "member quota exhaustion must not evict the whole team")
	})

	t.Run("healthy_settlement_does_not_evict", func(t *testing.T) {
		rec := &teamEvictRecorder{}
		evictTeamAuthCachesForBillingResult(ctx, rec, 7005, 605,
			&UsageBillingApplyResult{Applied: true})
		require.Empty(t, rec.byTeamCalls)
		require.Empty(t, rec.byTeamUserCx)
	})

	t.Run("personal_key_and_nil_invalidator_are_noops", func(t *testing.T) {
		rec := &teamEvictRecorder{}
		// teamID<=0（个人 Key）不驱逐。
		evictTeamAuthCachesForBillingResult(ctx, rec, 0, 606,
			&UsageBillingApplyResult{Applied: true, TeamBudgetExhausted: true})
		require.Empty(t, rec.byTeamCalls)
		require.Empty(t, rec.byTeamUserCx)
		// 未注入失效器（nil）不得 panic。
		require.NotPanics(t, func() {
			evictTeamAuthCachesForBillingResult(ctx, nil, 7006, 607,
				&UsageBillingApplyResult{Applied: true, TeamBudgetExhausted: true})
		})
	})
}

// TestGC320B3TeamIDFromApplyResult 团队归属来自 repository 回填的 PayerTeamID。
func TestGC320B3TeamIDFromApplyResult(t *testing.T) {
	require.Equal(t, int64(0), teamIDFromApplyResult(nil))
	require.Equal(t, int64(0), teamIDFromApplyResult(&UsageBillingApplyResult{}))
	require.Equal(t, int64(8001), teamIDFromApplyResult(&UsageBillingApplyResult{PayerTeamID: gc320TeamIDPtr(8001)}))
	zero := int64(0)
	require.Equal(t, int64(0), teamIDFromApplyResult(&UsageBillingApplyResult{PayerTeamID: &zero}))
}

// TestGC320B3TeamIDFromAPIKey 团队归属来自团队 Key 的 TeamID。
func TestGC320B3TeamIDFromAPIKey(t *testing.T) {
	require.Equal(t, int64(0), teamIDFromAPIKey(nil))
	require.Equal(t, int64(0), teamIDFromAPIKey(&APIKey{}))
	teamID := int64(8002)
	require.Equal(t, int64(8002), teamIDFromAPIKey(&APIKey{TeamID: &teamID}))
	zero := int64(0)
	require.Equal(t, int64(0), teamIDFromAPIKey(&APIKey{TeamID: &zero}))
}

// TestGC320B3APIKeyAuthInvalidatorFromRejectsNonInvalidator 非失效器实现返回 nil。
func TestGC320B3APIKeyAuthInvalidatorFromRejectsNonInvalidator(t *testing.T) {
	require.Nil(t, apiKeyAuthInvalidatorFrom(nil))
	// teamEvictRecorder 同时满足 APIKeyQuotaUpdater 与 APIKeyAuthCacheInvalidator。
	rec := &teamEvictRecorder{}
	inv := apiKeyAuthInvalidatorFrom(rec)
	require.NotNil(t, inv)
	// 接口本身只有 ByKey/ByUserID/ByGroupID 三方法；团队维度驱逐靠类型断言。
	teamInv, ok := inv.(interface {
		InvalidateAuthCacheByTeamID(context.Context, int64)
	})
	require.True(t, ok, "生产装配下 APIKeyService 必须能按团队驱逐")
	teamInv.InvalidateAuthCacheByTeamID(context.Background(), 8003)
	require.Equal(t, []int64{8003}, rec.byTeamCalls)
}
