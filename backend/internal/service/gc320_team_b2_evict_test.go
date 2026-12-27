package service

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

// gc320 B2 生产路径验收：applyUsageBilling 在结算结果里看到 TeamBudgetExhausted /
// MemberQuotaExhausted 时，必须真的调用团队认证缓存驱逐（evictTeamUsageAuthCaches）。
//
// 明镜 #2288 退回的 B2 根因是「预算判定结果被丢弃」，修复分两段：
//   1. repository 侧把 BudgetExhausted 扫进结果（已由 gc320 B2 集成用例覆盖）；
//   2. service 侧结算收尾要消费这两个标记去驱逐快照（本用例覆盖）。
// 第 2 段若缺失，已预热的快照会在 TTL 内继续放行，表现为「打满后仍能过」。
//
// 本用例用真实 applyUsageBilling + 假 repo + 记录型 APIKeyService，
// 断言业务结果：驱逐被调用、作用域正确（整团 vs 单成员）、无标记时不动缓存。

// teamEvictRecorder 记录驱逐调用，实现 apiKeyAuthCacheInvalidator + 两个团队驱逐方法。
type teamEvictRecorder struct {
	byKeyCalls   []string
	byTeamCalls  []int64
	byTeamUserCx [][2]int64
}

func (r *teamEvictRecorder) InvalidateAuthCacheByKey(_ context.Context, key string) {
	r.byKeyCalls = append(r.byKeyCalls, key)
}

func (r *teamEvictRecorder) InvalidateAuthCacheByUserID(context.Context, int64) {}

func (r *teamEvictRecorder) InvalidateAuthCacheByGroupID(context.Context, int64) {}

func (r *teamEvictRecorder) InvalidateAuthCacheByTeamID(_ context.Context, teamID int64) {
	r.byTeamCalls = append(r.byTeamCalls, teamID)
}

func (r *teamEvictRecorder) InvalidateAuthCacheByTeamAndUserID(_ context.Context, teamID, userID int64) {
	r.byTeamUserCx = append(r.byTeamUserCx, [2]int64{teamID, userID})
}

// UpdateQuotaUsed / UpdateRateLimitUsage 满足 APIKeyQuotaUpdater；
// 本用例只关心驱逐，配额累加直接忽略（另有用例覆盖）。
func (r *teamEvictRecorder) UpdateQuotaUsed(context.Context, int64, float64) error { return nil }

func (r *teamEvictRecorder) UpdateRateLimitUsage(context.Context, int64, float64) error { return nil }

// gc320ApplyRepo 直接返回预设结算结果，不发真实 SQL。
// 内嵌 UsageBillingRepository 以满足接口，未实现的方法不被本用例调用。
type gc320ApplyRepo struct {
	UsageBillingRepository
	result *UsageBillingApplyResult
}

func (r *gc320ApplyRepo) Apply(context.Context, *UsageBillingCommand) (*UsageBillingApplyResult, error) {
	if r.result == nil {
		return nil, errors.New("no result")
	}
	return r.result, nil
}

func (r *gc320ApplyRepo) ApplyBatch(context.Context, []*UsageBillingCommand) ([]UsageBillingBatchOutcome, error) {
	return nil, errors.New("not used")
}

// gc320B2Params 构造一个团队 Key 的结算参数。
func gc320B2Params(rec *teamEvictRecorder, teamID, userID int64) *postUsageBillingParams {
	return &postUsageBillingParams{
		Account:       &Account{ID: 1},
		APIKeyService: rec,
		APIKey: &APIKey{
			ID:     77,
			Key:    "sk-team-demo",
			UserID: userID,
			TeamID: &teamID,
		},
		User: &User{ID: userID},
		// Cost 必须非 nil 才会走 repo.Apply（真实结算通道）；置为零值让
		// finalizePostUsageBilling 的各扣款分支都不触发，只验证驱逐分支。
		Cost:             &CostBreakdown{},
		SkipBalanceCache: true,
	}
}

// TestGC320B2ApplyUsageBillingEvictsTeamAuthCaches 团队预算打满 → 整团驱逐。
func TestGC320B2ApplyUsageBillingEvictsTeamAuthCaches(t *testing.T) {
	rec := &teamEvictRecorder{}
	repo := &gc320ApplyRepo{result: &UsageBillingApplyResult{
		Applied:             true,
		PayerTeamID:         gc320TeamIDPtr(9101),
		TeamBudgetExhausted: true,
	}}
	p := gc320B2Params(rec, 9101, 501)

	applied, err := applyUsageBilling(context.Background(), "req-team-budget", nil, p,
		&billingDeps{deferredService: &DeferredService{}}, repo)
	require.NoError(t, err)
	require.True(t, applied)

	require.Equal(t, []int64{9101}, rec.byTeamCalls,
		"B2: team budget exhaustion must evict the whole team's auth caches")
	require.Empty(t, rec.byKeyCalls, "team eviction must not fall back to single-key eviction")
}

// TestGC320B2ApplyUsageBillingEvictsMemberOnly 成员配额打满 → 仅驱逐该成员。
func TestGC320B2ApplyUsageBillingEvictsMemberOnly(t *testing.T) {
	rec := &teamEvictRecorder{}
	repo := &gc320ApplyRepo{result: &UsageBillingApplyResult{
		Applied:              true,
		PayerTeamID:          gc320TeamIDPtr(9102),
		MemberQuotaExhausted: true,
	}}
	p := gc320B2Params(rec, 9102, 502)

	applied, err := applyUsageBilling(context.Background(), "req-team-quota", nil, p,
		&billingDeps{deferredService: &DeferredService{}}, repo)
	require.NoError(t, err)
	require.True(t, applied)

	require.Equal(t, [][2]int64{{9102, 502}}, rec.byTeamUserCx,
		"B2: member quota exhaustion must evict exactly that member's team keys")
	require.Empty(t, rec.byTeamCalls, "member quota must not evict the whole team")
}

// TestGC320B2ApplyUsageBillingNoEvictionWhenHealthy 无标记时不动团队缓存（回归保护）。
func TestGC320B2ApplyUsageBillingNoEvictionWhenHealthy(t *testing.T) {
	rec := &teamEvictRecorder{}
	repo := &gc320ApplyRepo{result: &UsageBillingApplyResult{
		Applied:     true,
		PayerTeamID: gc320TeamIDPtr(9103),
	}}
	p := gc320B2Params(rec, 9103, 503)

	applied, err := applyUsageBilling(context.Background(), "req-team-ok", nil, p,
		&billingDeps{deferredService: &DeferredService{}}, repo)
	require.NoError(t, err)
	require.True(t, applied)

	require.Empty(t, rec.byTeamCalls, "healthy settlement must not evict team caches")
	require.Empty(t, rec.byTeamUserCx, "healthy settlement must not evict member caches")
	require.Empty(t, rec.byKeyCalls)
}

// TestGC320B2ApplyUsageBillingReplayEvictsConservatively 重复重放（Applied=false）→ 保守驱逐。
func TestGC320B2ApplyUsageBillingReplayEvictsConservatively(t *testing.T) {
	rec := &teamEvictRecorder{}
	repo := &gc320ApplyRepo{result: &UsageBillingApplyResult{
		Applied:     false,
		PayerTeamID: gc320TeamIDPtr(9104),
	}}
	p := gc320B2Params(rec, 9104, 504)

	applied, err := applyUsageBilling(context.Background(), "req-team-replay", nil, p,
		&billingDeps{deferredService: &DeferredService{}}, repo)
	require.NoError(t, err)
	require.False(t, applied)

	require.Equal(t, []int64{9104}, rec.byTeamCalls,
		"B2: duplicate replay must conservatively evict the team's caches")
	require.Equal(t, [][2]int64{{9104, 504}}, rec.byTeamUserCx,
		"B2: duplicate replay must also evict the member's caches")
}

// TestGC320B2PersonalKeySettlementDoesNotEvictTeam 个人 Key 结算不触碰团队驱逐（行为不变）。
func TestGC320B2PersonalKeySettlementDoesNotEvictTeam(t *testing.T) {
	rec := &teamEvictRecorder{}
	repo := &gc320ApplyRepo{result: &UsageBillingApplyResult{
		Applied:             true,
		TeamBudgetExhausted: true,
	}}
	p := &postUsageBillingParams{
		Account:          &Account{ID: 1},
		APIKeyService:    rec,
		APIKey:           &APIKey{ID: 88, Key: "sk-personal-demo", UserID: 505},
		User:             &User{ID: 505},
		Cost:             &CostBreakdown{},
		SkipBalanceCache: true,
	}

	applied, err := applyUsageBilling(context.Background(), "req-personal", nil, p,
		&billingDeps{deferredService: &DeferredService{}}, repo)
	require.NoError(t, err)
	require.True(t, applied)

	require.Empty(t, rec.byTeamCalls, "personal key must not trigger team eviction")
	require.Empty(t, rec.byTeamUserCx)
}

func gc320TeamIDPtr(v int64) *int64 { return &v }
