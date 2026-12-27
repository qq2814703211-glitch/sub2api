package service

import (
	"context"
	"fmt"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
)

// 团队 Key 准入闸门（gc320 B1）。
//
// 语义与参考 8847cdeb 的 service/billing_cache_service_team.go:848-875 一致：
// 团队 Key 的准入只读团队主体、成员状态、成员配额、团队日/月预算与团队钱包余额，
// 绝不回落到个人余额分支。六道闸门顺序固定，改动顺序会改变错误码，进而改变
// 客户端行为（429 会退避重试，403 不会）。

// checkTeamBillingEligibility 团队 Key 的准入总入口。
func (s *BillingCacheService) checkTeamBillingEligibility(ctx context.Context, apiKey *APIKey, group *Group) error {
	if apiKey == nil || apiKey.TeamID == nil || *apiKey.TeamID <= 0 {
		return ErrTeamNotMember
	}
	// 团队 Key 不支持订阅组计费：订阅额度属于个人计费主体。
	if group != nil && group.IsSubscriptionType() {
		return ErrTeamSubscriptionDenied
	}
	// 团队不存在/已软删/已停用 → 拒绝。Team 为 nil 说明授权时团队已不可见
	// （解散或软删），此时不能退化成个人余额分支。
	if apiKey.Team == nil || !apiKey.Team.IsActive() {
		return ErrTeamDisabled
	}
	// 成员非 active（suspended / removed）→ 拒绝。TeamMember 为 nil 说明
	// 成员记录已不存在（被移除或软删）。
	if apiKey.TeamMember == nil || !apiKey.TeamMember.IsActive() {
		return ErrTeamNotMember
	}
	// 成员个人配额打满（quota_limit>0 且 quota_used>=quota_limit）→ 拒绝。
	if apiKey.TeamMember.IsQuotaExhausted() {
		return ErrTeamMemberQuotaExhausted
	}
	// 团队日/月预算打满 → 拒绝。
	if apiKey.Team.IsBudgetExhausted() {
		return ErrTeamBudgetExhausted
	}
	return s.checkTeamBalanceEligibility(ctx, *apiKey.TeamID)
}

// checkTeamBalanceEligibility 团队钱包余额闸门。
// 团队余额不足直接拒绝，绝不改用成员个人余额（团队是独立钱包）。
func (s *BillingCacheService) checkTeamBalanceEligibility(ctx context.Context, teamID int64) error {
	balance, err := s.GetTeamBalance(ctx, teamID)
	if err != nil {
		if s.circuitBreaker != nil {
			s.circuitBreaker.OnFailure(err)
		}
		logger.LegacyPrintf("service.billing_cache", "ALERT: billing team balance check failed for team %d: %v", teamID, err)
		return ErrBillingServiceUnavailable.WithCause(err)
	}
	if s.circuitBreaker != nil {
		s.circuitBreaker.OnSuccess()
	}
	if s.balanceBelowEligibilityThreshold(balance) {
		return ErrInsufficientTeamBalance
	}
	return nil
}

// SetTeamRepository wires the team billing checks before the service accepts traffic.
func (s *BillingCacheService) SetTeamRepository(teamRepo TeamRepository) {
	if s == nil {
		return
	}
	s.teamRepo = teamRepo
}

// GetTeamBalance 读取团队可用余额（直接回源 teams 表）。
// 团队余额没有独立的 live-wallet 通道（本机无参考 377/378/380/382 的结算表），
// 因此这里直接回源，避免引入未验证的第二份余额口径。
func (s *BillingCacheService) GetTeamBalance(ctx context.Context, teamID int64) (float64, error) {
	if s == nil || teamID <= 0 {
		return 0, fmt.Errorf("invalid team id: %d", teamID)
	}
	if s.teamRepo == nil {
		return 0, fmt.Errorf("team repository not configured")
	}
	team, err := s.teamRepo.GetTeamByID(ctx, teamID)
	if err != nil {
		return 0, err
	}
	if team == nil {
		return 0, fmt.Errorf("team %d not found", teamID)
	}
	return team.Balance, nil
}
