package service

import "context"

// 团队写路径的认证缓存失效（gc320 B3 / #2290 / #2327）。
//
// 背景：准入（checkTeamBillingEligibility）读的是 API Key 认证快照里的
// Team / TeamMember。938 的触发器只比较 status / role / quota_limit / deleted_at
// 四列（team_members）与 status / deleted_at / daily_limit_usd / monthly_limit_usd
// （teams），且经 auth_cache_invalidation_outbox 异步投递（实测 462–463ms 才生效）。
// 于是「业务重置成员配额」「暂停/移除/退出成员」「管理端停用团队」「改团队预算」
// 这些写路径必须像参考 2.5.33（team_platform_hooks.go:60-130）一样同步驱逐，
// 否则已预热的快照会在 TTL（L1 15s / L2 300s）内继续按旧结论拒绝或放行。
//
// 失效必须作用于「正在验同一 Key 的那份缓存」：APIKeyService 同时持有 L1/L2 与
// 驱逐能力，故装配点把同一个 *APIKeyService 注入 TeamService
// （service.ProvideTeamService → cmd/server/wire_gen.go 的业务构造点）。

// teamAuthCacheInvalidator 是 TeamService 写路径需要的认证缓存失效能力子集。
// 由 *APIKeyService 实现（api_key_auth_cache_invalidate.go）。
type teamAuthCacheInvalidator interface {
	InvalidateAuthCacheByTeamID(ctx context.Context, teamID int64)
	InvalidateAuthCacheByTeamAndUserID(ctx context.Context, teamID, userID int64)
}

// SetAuthCacheInvalidator 注入认证缓存失效器（业务装配点 service.ProvideTeamService）。
// 未注入时写路径行为与改造前一致（只依赖 938 触发器兜底），便于独立构造的测试。
func (s *TeamService) SetAuthCacheInvalidator(inv teamAuthCacheInvalidator) {
	if s == nil {
		return
	}
	s.authCache = inv
}

// invalidateTeamAuthCache 整团驱逐：团队状态、预算、余额、成员集合变化后，
// 该团队每个 Key 的准入结论都可能改变。
func (s *TeamService) invalidateTeamAuthCache(ctx context.Context, teamID int64) {
	if s == nil || s.authCache == nil || teamID <= 0 {
		return
	}
	s.authCache.InvalidateAuthCacheByTeamID(ctx, teamID)
}

// invalidateMemberAuthCache 按 (team,user) 精确驱逐：只影响该成员自己的 Key，
// 不动同团队其他成员的缓存（与参考 api_key_auth_cache_invalidate.go:203 同口径）。
func (s *TeamService) invalidateMemberAuthCache(ctx context.Context, teamID, userID int64) {
	if s == nil || s.authCache == nil || teamID <= 0 || userID <= 0 {
		return
	}
	s.authCache.InvalidateAuthCacheByTeamAndUserID(ctx, teamID, userID)
}

// evictTeamAuthCachesForBillingResult 按结算结果的团队归属同步驱逐认证快照。
// 供两条「直调 usageBillingRepo.Apply」的收费路径复用（grok 违规费、
// gemini cached content 结算）：这两条路径同样可能把团队预算/成员配额打满，
// 但原先都没有接 evictTeamUsageAuthCaches，打满后快照不驱逐。
//   - result == nil 或未 Apply（重复重放）→ 保守整团驱逐；
//   - TeamBudgetExhausted → 整团驱逐；
//   - MemberQuotaExhausted → 仅驱逐 (team,user)。
func evictTeamAuthCachesForBillingResult(ctx context.Context, inv APIKeyAuthCacheInvalidator, teamID, userID int64, result *UsageBillingApplyResult) {
	if inv == nil || teamID <= 0 {
		return
	}
	teamInv, hasTeam := inv.(interface {
		InvalidateAuthCacheByTeamID(context.Context, int64)
	})
	memberInv, hasMember := inv.(interface {
		InvalidateAuthCacheByTeamAndUserID(context.Context, int64, int64)
	})
	if result == nil || !result.Applied {
		if hasTeam {
			teamInv.InvalidateAuthCacheByTeamID(ctx, teamID)
		}
		if hasMember && userID > 0 {
			memberInv.InvalidateAuthCacheByTeamAndUserID(ctx, teamID, userID)
		}
		return
	}
	switch {
	case result.TeamBudgetExhausted:
		if hasTeam {
			teamInv.InvalidateAuthCacheByTeamID(ctx, teamID)
		}
	case result.MemberQuotaExhausted:
		if hasMember && userID > 0 {
			memberInv.InvalidateAuthCacheByTeamAndUserID(ctx, teamID, userID)
		}
	}
}

// teamIDFromApplyResult 取本次结算的付款团队（个人 Key 返回 0）。
func teamIDFromApplyResult(result *UsageBillingApplyResult) int64 {
	if result == nil || result.PayerTeamID == nil || *result.PayerTeamID <= 0 {
		return 0
	}
	return *result.PayerTeamID
}
