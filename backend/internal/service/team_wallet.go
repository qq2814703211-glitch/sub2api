package service

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
	"github.com/shopspring/decimal"
)

// 团队钱包 / 转让 / 解散 / 用量（第一阶段之后的追加能力）。
// 参考：kiss-kedaya/sub2api 2.5.33 @ 8847cdeb 的
//   service/team_service.go（DepositToTeam/WithdrawFromTeam/ListWalletLedger/
//   TransferOwnership/DissolveTeam/GetTeamUsageSummary）。
//
// 本机适配（不猜、按实际 schema 落地）：
//   - 本机无 billing_balance_settlements / live_team_balance_adjustment_outbox：
//     团队可用余额直接取 teams.balance（本地没有「未结算扣减」这一层），
//     也暂不做跨实例 live balance 同步（本地无对应 outbox），
//     余额缓存失效交由 938 的认证缓存失效触发器与后续计费阶段处理。
//   - 本机 users 无 balance_disabled：存款不再多一道该开关校验。
//   - 本机无 subsite：转让不再有 TEAM_SITE_MISMATCH 分支。
//   - 批量图占用的判定改为「该团队名下的 Key 还有未结束的批图任务」，
//     因为本机 batch_image_jobs 通过 api_keys.team_id 归属团队。

// TeamWalletLedgerEntry 团队钱包账本条目。
type TeamWalletLedgerEntry struct {
	ID               int64     `json:"id"`
	TeamID           int64     `json:"team_id"`
	ActorUserID      int64     `json:"actor_user_id"`
	ActorUsername    string    `json:"actor_username,omitempty"`
	ActorEmail       string    `json:"actor_email,omitempty"`
	Action           string    `json:"action"`
	Amount           float64   `json:"amount"`
	TeamBalanceAfter float64   `json:"team_balance_after"`
	UserBalanceAfter *float64  `json:"user_balance_after,omitempty"`
	RefID            string    `json:"ref_id"`
	Note             string    `json:"note"`
	CreatedAt        time.Time `json:"created_at"`
}

// TeamWalletTransferResult 团队钱包划转结果。
type TeamWalletTransferResult struct {
	Ledger           *TeamWalletLedgerEntry `json:"ledger"`
	TeamBalance      float64                `json:"team_balance"`
	UserBalance      float64                `json:"user_balance"`
	IdempotentReplay bool                   `json:"idempotent_replay,omitempty"`
	UserBalanceDelta float64                `json:"-"`
}

// TeamDissolveResult 解散团队结果（余额退还 owner）。
type TeamDissolveResult struct {
	TeamID         int64   `json:"team_id"`
	OwnerUserID    int64   `json:"owner_user_id,omitempty"`
	RefundedAmount float64 `json:"refunded_amount"`
	OwnerBalance   float64 `json:"owner_balance"`
}

// TeamMemberUsageItem 成员用量条目。
type TeamMemberUsageItem struct {
	UserID       int64   `json:"user_id"`
	Username     string  `json:"username"`
	Email        string  `json:"email,omitempty"`
	Role         string  `json:"role"`
	Status       string  `json:"status"`
	Requests     int64   `json:"requests"`
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	CacheTokens  int64   `json:"cache_tokens"`
	TotalCost    float64 `json:"total_cost"`
	ActualCost   float64 `json:"actual_cost"`
}

// TeamUsageSummary 团队用量汇总。
type TeamUsageSummary struct {
	TeamID       int64                 `json:"team_id"`
	StartDate    string                `json:"start_date"`
	EndDate      string                `json:"end_date"`
	Requests     int64                 `json:"requests"`
	InputTokens  int64                 `json:"input_tokens"`
	OutputTokens int64                 `json:"output_tokens"`
	CacheTokens  int64                 `json:"cache_tokens"`
	TotalCost    float64               `json:"total_cost"`
	ActualCost   float64               `json:"actual_cost"`
	Members      []TeamMemberUsageItem `json:"members"`
}

// TeamMembershipRecord 管理端「某用户名下的团队」条目。
type TeamMembershipRecord struct {
	TeamID       int64     `json:"team_id"`
	TeamName     string    `json:"team_name"`
	OwnerUserID  int64     `json:"owner_user_id"`
	TeamStatus   string    `json:"team_status"`
	Role         string    `json:"role"`
	MemberStatus string    `json:"member_status"`
	JoinedAt     time.Time `json:"joined_at"`
}

// TeamDepositRequest 团队钱包存款请求体。
type TeamDepositRequest struct {
	Amount float64 `json:"amount"`
	RefID  string  `json:"ref_id"`
	Note   string  `json:"note"`
}

// TeamWithdrawRequest 团队钱包提现请求体（仅 owner）。
type TeamWithdrawRequest struct {
	Amount float64 `json:"amount"`
	RefID  string  `json:"ref_id"`
	Note   string  `json:"note"`
}

// TransferOwnershipRequest 转让所有权请求体。
type TransferOwnershipRequest struct {
	TargetUserID int64 `json:"target_user_id"`
}

// DepositToTeam owner/admin 用个人余额给团队充值（团队独立钱包，绝不同笔双扣）。
func (s *TeamService) DepositToTeam(ctx context.Context, teamID, actorUserID int64, req TeamDepositRequest) (*TeamWalletTransferResult, error) {
	if err := s.ensureEnabled(ctx); err != nil {
		return nil, err
	}
	amtDec, err := validateTeamMonetaryFloat(req.Amount, false)
	if err != nil {
		return nil, err
	}
	team, err := s.teamRepo.GetTeamByID(ctx, teamID)
	if err != nil {
		return nil, err
	}
	member, err := s.teamRepo.GetMember(ctx, teamID, actorUserID)
	if err != nil {
		return nil, err
	}
	if member.Status != TeamMemberStatusActive {
		return nil, ErrTeamNotMember
	}
	if member.Role != TeamRoleOwner && member.Role != TeamRoleAdmin {
		return nil, ErrTeamForbidden
	}
	// 平台禁用的团队只允许 owner 补缴欠款（由仓库层按负数余额上限校验）。
	if team.Status != TeamStatusActive && member.Role != TeamRoleOwner {
		return nil, ErrTeamDisabled
	}

	cleanRef := sanitizeTeamPlainText(strings.TrimSpace(req.RefID), 128)
	if cleanRef == "" {
		rnd, genErr := generateTeamRandomHex(12)
		if genErr != nil {
			return nil, fmt.Errorf("generate deposit ref id: %w", genErr)
		}
		cleanRef = "dep:" + rnd
	}
	cleanNote := sanitizeTeamPlainText(strings.TrimSpace(req.Note), 500)

	res, err := s.teamRepo.DepositToTeamAtomic(ctx, teamID, actorUserID, amtDec, cleanRef, cleanNote)
	if err != nil {
		return nil, err
	}
	// gc320 B3：团队余额变化后同步驱逐整团认证快照（准入闸门读团队钱包）。
	s.invalidateTeamAuthCache(ctx, teamID)
	return res, nil
}

// WithdrawFromTeam 仅 owner 可从团队钱包提回个人余额，且不越过「非 owner 存入额度」上限。
func (s *TeamService) WithdrawFromTeam(ctx context.Context, teamID, ownerUserID int64, req TeamWithdrawRequest) (*TeamWalletTransferResult, error) {
	if err := s.ensureEnabled(ctx); err != nil {
		return nil, err
	}
	amtDec, err := validateTeamMonetaryFloat(req.Amount, false)
	if err != nil {
		return nil, err
	}
	team, err := s.teamRepo.GetTeamByID(ctx, teamID)
	if err != nil {
		return nil, err
	}
	if team.OwnerUserID != ownerUserID {
		return nil, ErrTeamForbidden
	}

	cleanRef := sanitizeTeamPlainText(strings.TrimSpace(req.RefID), 128)
	if cleanRef == "" {
		rnd, genErr := generateTeamRandomHex(12)
		if genErr != nil {
			return nil, fmt.Errorf("generate withdraw ref id: %w", genErr)
		}
		cleanRef = "wd:" + rnd
	}
	cleanNote := sanitizeTeamPlainText(strings.TrimSpace(req.Note), 500)

	res, err := s.teamRepo.WithdrawFromTeamAtomic(ctx, teamID, ownerUserID, amtDec, cleanRef, cleanNote)
	if err != nil {
		return nil, err
	}
	s.invalidateTeamAuthCache(ctx, teamID)
	return res, nil
}

// ListWalletLedger 钱包账本（owner/admin）；普通成员只有本人操作的行才显示个人余额。
func (s *TeamService) ListWalletLedger(ctx context.Context, teamID, callerUserID int64, params pagination.PaginationParams) ([]TeamWalletLedgerEntry, *pagination.PaginationResult, error) {
	if err := s.ensureEnabled(ctx); err != nil {
		return nil, nil, err
	}
	if _, err := s.teamRepo.GetTeamByID(ctx, teamID); err != nil {
		return nil, nil, err
	}
	member, err := s.teamRepo.GetMember(ctx, teamID, callerUserID)
	if err != nil {
		return nil, nil, err
	}
	if member.Status != TeamMemberStatusActive {
		return nil, nil, ErrTeamNotMember
	}
	if member.Role != TeamRoleOwner && member.Role != TeamRoleAdmin {
		return nil, nil, ErrTeamForbidden
	}
	items, pageRes, err := s.teamRepo.ListWalletLedger(ctx, teamID, params)
	if err != nil {
		return nil, nil, err
	}
	for i := range items {
		if items[i].ActorUserID != callerUserID {
			items[i].UserBalanceAfter = nil
		}
		if items[i].Action == TeamWalletActionAdminAdjust {
			items[i].ActorEmail = ""
			items[i].ActorUsername = "admin"
		}
	}
	return items, pageRes, nil
}

// TransferOwnership 转让团队所有权：仅现任 owner、余额与冻结余额必须为 0、非 owner 存入需先消费完。
func (s *TeamService) TransferOwnership(ctx context.Context, teamID, currentOwnerID, targetUserID int64) (*Team, error) {
	if err := s.ensureEnabled(ctx); err != nil {
		return nil, err
	}
	if targetUserID <= 0 || targetUserID == currentOwnerID {
		return nil, teamInvalidInput("valid target user_id is required")
	}
	team, err := s.teamRepo.GetTeamByID(ctx, teamID)
	if err != nil {
		return nil, err
	}
	if team.OwnerUserID != currentOwnerID {
		return nil, ErrTeamForbidden
	}
	if team.Status != TeamStatusActive {
		return nil, ErrTeamDisabled
	}
	updated, err := s.teamRepo.TransferOwnershipAtomic(ctx, teamID, currentOwnerID, targetUserID)
	if err != nil {
		return nil, err
	}
	// gc320 B3：owner 变更会改变双方（旧 owner / 新 owner）Key 的准入角色结论。
	s.invalidateMemberAuthCache(ctx, teamID, currentOwnerID)
	s.invalidateMemberAuthCache(ctx, teamID, targetUserID)
	s.invalidateTeamAuthCache(ctx, teamID)
	return updated, nil
}

// DissolveTeam 解散团队：仅 owner；冻结余额必须为 0；负余额须先补缴；
// 非 owner 存入的余额不能随解散退回 owner。
func (s *TeamService) DissolveTeam(ctx context.Context, teamID, ownerUserID int64) (*TeamDissolveResult, error) {
	if err := s.ensureEnabled(ctx); err != nil {
		return nil, err
	}
	team, err := s.teamRepo.GetTeamByID(ctx, teamID)
	if err != nil {
		return nil, err
	}
	if team.OwnerUserID != ownerUserID {
		return nil, ErrTeamForbidden
	}
	suffix, err := generateTeamRandomHex(8)
	if err != nil {
		return nil, fmt.Errorf("generate dissolve ref id: %w", err)
	}
	refID := fmt.Sprintf("dissolve:%d:%s", teamID, suffix)
	res, err := s.teamRepo.DissolveTeamAtomic(ctx, teamID, ownerUserID, refID, nil)
	if err != nil {
		return nil, err
	}
	// gc320 B3：解散后整团 Key 失效（参考 AfterTeamDissolved 同口径）。
	s.invalidateTeamAuthCache(ctx, teamID)
	return res, nil
}

// normalizeTeamUsageWindow 归一化用量时间窗（缺省最近 30 天，最长 366 天）。
func normalizeTeamUsageWindow(startDate, endDate time.Time) (time.Time, time.Time, error) {
	now := time.Now().UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	if endDate.IsZero() {
		endDate = today
	} else {
		endDate = time.Date(endDate.Year(), endDate.Month(), endDate.Day(), 0, 0, 0, 0, time.UTC)
	}
	if startDate.IsZero() {
		startDate = endDate.AddDate(0, 0, -29)
	} else {
		startDate = time.Date(startDate.Year(), startDate.Month(), startDate.Day(), 0, 0, 0, 0, time.UTC)
	}
	if startDate.After(endDate) {
		return time.Time{}, time.Time{}, teamInvalidInput("start_date cannot be after end_date")
	}
	if endDate.Sub(startDate) >= TeamUsageWindowDays*24*time.Hour {
		return time.Time{}, time.Time{}, teamInvalidInput("date range cannot exceed 366 days")
	}
	return startDate, endDate, nil
}

// GetTeamUsageSummary 团队用量：owner/admin 看全员，普通成员只能看自己。
func (s *TeamService) GetTeamUsageSummary(ctx context.Context, teamID, callerUserID int64, startDate, endDate time.Time) (*TeamUsageSummary, error) {
	member, err := s.activeTeamMember(ctx, teamID, callerUserID)
	if err != nil {
		return nil, err
	}
	normStart, normEnd, err := normalizeTeamUsageWindow(startDate, endDate)
	if err != nil {
		return nil, err
	}
	var onlyUserID *int64
	if member.Role != TeamRoleOwner && member.Role != TeamRoleAdmin {
		id := callerUserID
		onlyUserID = &id
	}
	return s.teamRepo.GetTeamUsageSummary(ctx, teamID, normStart, normEnd, onlyUserID)
}

// TeamUsageQuery resolves the same UTC billing days as team_usage_daily.
type TeamUsageQuery struct {
	Page               pagination.PaginationParams
	Filters            usagestats.UsageLogFilters
	StartDate, EndDate time.Time
}

// TeamUsageRecord exposes caller-visible billing fields without account or provider data.
type TeamUsageRecord struct {
	ID                  int64     `json:"id"`
	RequestID           string    `json:"request_id"`
	UserID              int64     `json:"user_id"`
	APIKeyID            int64     `json:"api_key_id"`
	Model               string    `json:"model"`
	InputTokens         int       `json:"input_tokens"`
	OutputTokens        int       `json:"output_tokens"`
	CacheReadTokens     int       `json:"cache_read_tokens"`
	CacheCreationTokens int       `json:"cache_creation_tokens"`
	Tokens              int       `json:"tokens"`
	ActualCost          float64   `json:"actual_cost"`
	CreatedAt           time.Time `json:"created_at"`
}

// ListTeamUsage applies the user scope before both counting and paging requests.
func (s *TeamService) ListTeamUsage(ctx context.Context, teamID, callerUserID int64, query TeamUsageQuery) ([]TeamUsageRecord, *pagination.PaginationResult, error) {
	member, err := s.activeTeamMember(ctx, teamID, callerUserID)
	if err != nil {
		return nil, nil, err
	}
	if member.Role != TeamRoleOwner && member.Role != TeamRoleAdmin {
		if query.Filters.UserID != 0 && query.Filters.UserID != callerUserID {
			return nil, nil, ErrTeamForbidden
		}
		query.Filters.UserID = callerUserID
	}
	return s.teamUsagePage(ctx, teamID, query)
}

func (s *TeamService) teamUsagePage(ctx context.Context, teamID int64, query TeamUsageQuery) ([]TeamUsageRecord, *pagination.PaginationResult, error) {
	start, end, err := normalizeTeamUsageWindow(query.StartDate, query.EndDate)
	if err != nil {
		return nil, nil, err
	}
	until := end.AddDate(0, 0, 1)
	query.Filters.StartTime = &start
	query.Filters.EndTime = &until
	query.Filters.ModelFilterSource = usagestats.ModelSourceRequested
	return s.teamRepo.ListTeamUsage(ctx, teamID, query)
}

// GetTeamMemberUsageBreakdown 成员用量明细（复用汇总结果）。
func (s *TeamService) GetTeamMemberUsageBreakdown(ctx context.Context, teamID, callerUserID int64, startDate, endDate time.Time) ([]TeamMemberUsageItem, error) {
	summary, err := s.GetTeamUsageSummary(ctx, teamID, callerUserID, startDate, endDate)
	if err != nil {
		return nil, err
	}
	return summary.Members, nil
}

// teamMemberActiveOrAdmin 判定调用者是该团队的 active owner/admin。
func (s *TeamService) requireTeamManager(ctx context.Context, teamID, callerUserID int64) (*Team, *TeamMember, error) {
	team, err := s.teamRepo.GetTeamByID(ctx, teamID)
	if err != nil {
		return nil, nil, err
	}
	member, err := s.teamRepo.GetMember(ctx, teamID, callerUserID)
	if err != nil {
		return nil, nil, err
	}
	if member.Status != TeamMemberStatusActive {
		return nil, nil, ErrTeamNotMember
	}
	if member.Role != TeamRoleOwner && member.Role != TeamRoleAdmin {
		return nil, nil, ErrTeamForbidden
	}
	return team, member, nil
}

// teamDecimalTrunc8 统一按 8 位小数截断（与库内 NUMERIC(20,8) 对齐）。
func teamDecimalTrunc8(d decimal.Decimal) decimal.Decimal {
	return d.Truncate(8)
}
