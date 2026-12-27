package service

import (
	"context"
	"math"
	"time"

	"github.com/shopspring/decimal"

	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
)

// 管理端团队服务（GloryCode 0.3.20 / gc320-team）。
// 参考：kiss-kedaya/sub2api 2.5.33 @ 8847cdeb 的 service/team_service.go 管理端分支。
// 本机适配：无 subsite；无 outbox live 余额广播。

// AdminListTeams 分页列出团队。
func (s *TeamService) AdminListTeams(ctx context.Context, params pagination.PaginationParams, status, search string) ([]Team, *pagination.PaginationResult, error) {
	if s == nil || s.teamRepo == nil {
		return nil, nil, ErrServiceUnavailable
	}
	if status != "" && status != TeamStatusActive && status != TeamStatusDisabled {
		return nil, nil, teamInvalidInput("status must be active or disabled")
	}
	return s.teamRepo.ListAllTeams(ctx, params, status, search)
}

// AdminGetTeam 管理端读团队（含已解散）。
func (s *TeamService) AdminGetTeam(ctx context.Context, teamID int64) (*Team, error) {
	if s == nil || s.teamRepo == nil || teamID <= 0 {
		return nil, ErrTeamNotFound
	}
	return s.teamRepo.GetTeamByIDIncludingDeleted(ctx, teamID)
}

// AdminUpdateTeam 管理端改团队配置。
func (s *TeamService) AdminUpdateTeam(ctx context.Context, teamID int64, name *string, maxAPIKeys *int, allowMemberKeyCreation *bool) (*Team, error) {
	if s == nil || s.teamRepo == nil {
		return nil, ErrServiceUnavailable
	}
	var normalizedName *string
	if name != nil {
		n := sanitizeTeamPlainText(*name, 100)
		if n == "" {
			return nil, teamInvalidInput("team name cannot be empty")
		}
		normalizedName = &n
	}
	if maxAPIKeys != nil && (*maxAPIKeys < 1 || *maxAPIKeys > TeamMaxAPIKeysCap) {
		return nil, teamInvalidInput("max_api_keys must be between 1 and 10000")
	}
	updated, err := s.teamRepo.AdminUpdateTeamAtomic(ctx, teamID, normalizedName, maxAPIKeys, allowMemberKeyCreation)
	if err != nil {
		return nil, err
	}
	s.invalidateTeamAuthCache(ctx, teamID)
	return updated, nil
}

// AdminSetTeamStatus 启用 / 禁用团队；禁用会停用该团队名下所有 Key，并阻止新团队 Key 创建。
func (s *TeamService) AdminSetTeamStatus(ctx context.Context, teamID int64, status string) (*Team, error) {
	if s == nil || s.teamRepo == nil {
		return nil, ErrServiceUnavailable
	}
	updated, err := s.teamRepo.AdminSetTeamStatusAtomic(ctx, teamID, status)
	if err != nil {
		return nil, err
	}
	// gc320 B3：团队停用/启用改变整团每个 Key 的准入结论，写后同步驱逐。
	s.invalidateTeamAuthCache(ctx, teamID)
	return updated, nil
}

// AdminAdjustTeamBalance 管理端调账（正负均可，写 admin_adjust 账本）。
func (s *TeamService) AdminAdjustTeamBalance(ctx context.Context, teamID, adminUserID int64, amount float64, refID, note string) (*TeamWalletLedgerEntry, error) {
	if s == nil || s.teamRepo == nil {
		return nil, ErrServiceUnavailable
	}
	// 管理端调账允许负值（扣减），故不复用「非负」校验函数。
	if math.IsNaN(amount) || math.IsInf(amount, 0) || math.Abs(amount) > TeamMaxMonetaryAmount {
		return nil, ErrTeamInvalidAmount
	}
	if decimal.NewFromFloat(amount).Truncate(8).IsZero() {
		return nil, ErrTeamInvalidAmount
	}
	entry, err := s.teamRepo.AdminAdjustTeamBalanceAtomic(ctx, teamID, adminUserID, amount, refID, sanitizeTeamPlainText(note, 200))
	if err != nil {
		return nil, err
	}
	// gc320 B3：团队余额变化（准入闸门读余额）后同步驱逐整团快照。
	s.invalidateTeamAuthCache(ctx, teamID)
	return entry, nil
}

// AdminListTeamMembers 管理端列团队成员（不经成员可见性过滤）。
func (s *TeamService) AdminListTeamMembers(ctx context.Context, teamID int64) ([]TeamMember, error) {
	if s == nil || s.teamRepo == nil {
		return nil, ErrServiceUnavailable
	}
	return s.teamRepo.ListMembers(ctx, teamID)
}

// AdminRemoveTeamMember 管理端移除成员（不能移除 owner）。
func (s *TeamService) AdminRemoveTeamMember(ctx context.Context, teamID, userID int64) error {
	if s == nil || s.teamRepo == nil {
		return ErrServiceUnavailable
	}
	if err := s.teamRepo.AdminRemoveMemberAtomic(ctx, teamID, userID); err != nil {
		return err
	}
	s.invalidateMemberAuthCache(ctx, teamID, userID)
	return nil
}

// AdminGetTeamUsageSummary 管理端团队用量汇总（不受成员自身可见范围限制）。
func (s *TeamService) AdminGetTeamUsageSummary(ctx context.Context, teamID int64, startDate, endDate time.Time) (*TeamUsageSummary, error) {
	if s == nil || s.teamRepo == nil {
		return nil, ErrServiceUnavailable
	}
	start, end, err := normalizeTeamUsageWindow(startDate, endDate)
	if err != nil {
		return nil, err
	}
	return s.teamRepo.GetTeamUsageSummary(ctx, teamID, start, end, nil)
}

// AdminListTeamUsage includes historical requests of a dissolved team.
func (s *TeamService) AdminListTeamUsage(ctx context.Context, teamID int64, query TeamUsageQuery) ([]TeamUsageRecord, *pagination.PaginationResult, error) {
	if s == nil || s.teamRepo == nil {
		return nil, nil, ErrServiceUnavailable
	}
	// As for the summary and ledger, a team without rows yields an empty page.
	return s.teamUsagePage(ctx, teamID, query)
}

// AdminListTeamLedger 管理端团队账本。
func (s *TeamService) AdminListTeamLedger(ctx context.Context, teamID int64, params pagination.PaginationParams) ([]TeamWalletLedgerEntry, *pagination.PaginationResult, error) {
	if s == nil || s.teamRepo == nil {
		return nil, nil, ErrServiceUnavailable
	}
	return s.teamRepo.ListWalletLedger(ctx, teamID, params)
}

// AdminDissolveTeam 管理端解散团队（owner 视角的解散逻辑，这里以团队当前 owner 为退款对象）。
func (s *TeamService) AdminDissolveTeam(ctx context.Context, teamID int64) (*TeamDissolveResult, error) {
	if s == nil || s.teamRepo == nil {
		return nil, ErrServiceUnavailable
	}
	team, err := s.teamRepo.GetTeamByID(ctx, teamID)
	if err != nil {
		return nil, err
	}
	res, err := s.teamRepo.DissolveTeamAtomic(ctx, teamID, team.OwnerUserID, "adm-dissolve:"+teamIDStr(teamID), nil)
	if err != nil {
		return nil, err
	}
	// gc320 B3：解散后整团 Key 失效（参考 AfterTeamDissolved 同口径）。
	s.invalidateTeamAuthCache(ctx, teamID)
	return res, nil
}

// AdminListUserTeams 管理端列某用户所属团队。
func (s *TeamService) AdminListUserTeams(ctx context.Context, userID int64) ([]TeamMembershipRecord, error) {
	if s == nil || s.teamRepo == nil || userID <= 0 {
		return []TeamMembershipRecord{}, nil
	}
	return s.teamRepo.ListUserTeams(ctx, userID)
}

func teamIDStr(id int64) string {
	// 避免引入 strconv 仅为拼 refID 时也可用 fmt，但保持零依赖的固定长度写法。
	const digits = "0123456789"
	if id == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	v := id
	for v > 0 {
		i--
		buf[i] = digits[v%10]
		v /= 10
	}
	return string(buf[i:])
}
