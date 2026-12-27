package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"math"
	"net/mail"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/shopspring/decimal"
)

// 团队协作域（GloryCode 0.3.20 / gc320-team TC）。
// 参考：kiss-kedaya/sub2api 2.5.33 @ 8847cdeb 的 service/team.go、team_service.go。
// 本机适配（已在 938 迁移里落定）：
//   - 无 subsite 语义 → 不建 subsite 字段、不做 TEAM_SITE_MISMATCH 判定；
//   - 无 internal/util/textsanitize → 本文件自带 sanitizeTeamPlainText；
//   - 团队是独立钱包（teams.balance / frozen_balance），与用户余额严格分离。

const (
	TeamStatusActive   = "active"
	TeamStatusDisabled = "disabled"

	TeamRoleOwner  = "owner"
	TeamRoleAdmin  = "admin"
	TeamRoleMember = "member"

	TeamMemberStatusActive    = "active"
	TeamMemberStatusSuspended = "suspended"
	TeamMemberStatusRemoved   = "removed"

	TeamInviteTypeDirect = "direct"
	TeamInviteTypeLink   = "link"

	TeamInviteStatusPending  = "pending"
	TeamInviteStatusAccepted = "accepted"
	TeamInviteStatusDeclined = "declined"
	TeamInviteStatusRevoked  = "revoked"
	TeamInviteStatusExpired  = "expired"

	TeamWalletActionDeposit     = "deposit"
	TeamWalletActionWithdraw    = "withdraw"
	TeamWalletActionAdminAdjust = "admin_adjust"

	TeamDefaultMaxMembers     = 20
	TeamMaxMembersCap         = 10000
	TeamDefaultMaxAPIKeys     = 50
	TeamMaxAPIKeysCap         = 10000
	TeamDefaultMaxOwnedTeams  = 10
	TeamMaxMonetaryAmount     = 1e9
	TeamDefaultInviteTTLHours = 168 // 7 days
	TeamMaxInviteTTLHours     = 720 // 30 days
	TeamMaxInviteUses         = 1000
	TeamMaxPendingInvitations = 50

	// PersonalAPIKeyAuthMethod 标记「个人接口密钥」访问方式（PA 线启用后由中间件写入）。
	// 团队接口只接受交互式浏览器会话（auth_method 为空或 "jwt"）。
	PersonalAPIKeyAuthMethod = "user_api_key"
)

var (
	// TeamAPIKeyForbidden 个人接口密钥不得访问团队接口。
	ErrTeamPersonalAPIKeyForbidden = infraerrors.Forbidden("PERSONAL_API_KEY_FORBIDDEN", "personal API key cannot access team endpoints")

	ErrTeamsDisabled                   = infraerrors.Forbidden("TEAMS_DISABLED", "teams feature is currently disabled")
	ErrTeamNotFound                    = infraerrors.NotFound("TEAM_NOT_FOUND", "team not found")
	ErrTeamDisabled                    = infraerrors.Forbidden("TEAM_DISABLED", "team is disabled")
	ErrTeamNotMember                   = infraerrors.Forbidden("TEAM_NOT_MEMBER", "user is not an active member of this team")
	ErrTeamForbidden                   = infraerrors.Forbidden("TEAM_FORBIDDEN", "insufficient team permissions")
	ErrTeamLimitReached                = infraerrors.Forbidden("TEAM_LIMIT_REACHED", "maximum number of owned teams reached")
	ErrTeamMemberLimitReached          = infraerrors.Conflict("TEAM_MEMBER_LIMIT_REACHED", "team member limit reached")
	ErrTeamAlreadyMember               = infraerrors.Conflict("TEAM_ALREADY_MEMBER", "user is already a member of this team")
	ErrTeamOwnerCannotLeave            = infraerrors.BadRequest("TEAM_OWNER_CANNOT_LEAVE", "team owner must transfer ownership or dissolve the team before leaving")
	ErrTeamFrozenBalanceNonZero        = infraerrors.Conflict("TEAM_FROZEN_BALANCE_NON_ZERO", "team has pending frozen balance and cannot be dissolved yet")
	ErrTeamNegativeBalance             = infraerrors.Conflict("TEAM_NEGATIVE_BALANCE", "team has negative balance and must settle debt before dissolution")
	ErrTeamInflightRequestsActive      = infraerrors.Conflict("TEAM_INFLIGHT_REQUESTS_ACTIVE", "team has active in-flight requests; please retry shortly")
	ErrUserInflightRequestsActive      = infraerrors.Conflict("USER_INFLIGHT_REQUESTS_ACTIVE", "user has active in-flight requests; please retry shortly")
	ErrTeamTransferRequiresZeroBalance = infraerrors.Conflict("TEAM_TRANSFER_REQUIRES_ZERO_BALANCE", "team balance must be zero before transferring ownership")
	ErrTeamInsufficientBalance         = infraerrors.BadRequest("TEAM_INSUFFICIENT_BALANCE", "insufficient available team balance")
	ErrTeamNonOwnerBalanceRemaining    = infraerrors.Conflict("TEAM_NON_OWNER_BALANCE_REMAINING", "team still holds non-owner deposited balance; consume it before dissolving")
	ErrTeamUserInsufficientFunds       = infraerrors.BadRequest("USER_INSUFFICIENT_BALANCE", "insufficient available user balance")
	ErrTeamUnsettledPersonalBilling    = infraerrors.Conflict("TEAM_UNSETTLED_PERSONAL_BILLING", "user has unsettled personal media or batch billing jobs; please retry shortly")
	ErrTeamInvalidAmount               = infraerrors.BadRequest("TEAM_INVALID_AMOUNT", "invalid amount")
	ErrTeamRefIDConflict               = infraerrors.Conflict("TEAM_REF_ID_CONFLICT", "idempotency reference id already used with different parameters")
	ErrTeamInvitationNotFound          = infraerrors.NotFound("TEAM_INVITATION_NOT_FOUND", "team invitation not found")
	ErrTeamInvitationInvalid           = infraerrors.BadRequest("TEAM_INVITATION_INVALID", "team invitation is invalid, expired, or exhausted")
	ErrTeamInvitationWrongTarget       = infraerrors.Forbidden("TEAM_INVITATION_WRONG_TARGET", "team invitation is intended for another user")
	ErrTeamPendingInvitationsLimit     = infraerrors.Conflict("TEAM_PENDING_INVITATIONS_LIMIT", "maximum number of pending invitations reached")
	ErrTeamInviteeUnavailable          = infraerrors.BadRequest("TEAM_INVITEE_UNAVAILABLE", "target user cannot be invited to this team")
	ErrTeamInvalidInput                = infraerrors.BadRequest("TEAM_INVALID_INPUT", "invalid team request parameters")
	ErrTeamAPIKeyLimitReached          = infraerrors.Forbidden("TEAM_API_KEY_LIMIT_REACHED", "team api key limit reached")
)

func teamInvalidInput(msg string) error {
	return infraerrors.New(400, "TEAM_INVALID_INPUT", msg)
}

// Team 团队主体（独立钱包）。
type Team struct {
	ID                     int64      `json:"id"`
	Name                   string     `json:"name"`
	Description            string     `json:"description"`
	OwnerUserID            int64      `json:"owner_user_id"`
	Status                 string     `json:"status"`
	Balance                float64    `json:"balance"`
	FrozenBalance          float64    `json:"frozen_balance"`
	MaxMembers             int        `json:"max_members"`
	MaxAPIKeys             int        `json:"max_api_keys"`
	AllowMemberKeyCreation bool       `json:"allow_member_key_creation"`
	DailyLimitUSD          *float64   `json:"daily_limit_usd,omitempty"`
	DailyUsageUSD          float64    `json:"daily_usage_usd"`
	DailyWindowStart       *time.Time `json:"daily_window_start,omitempty"`
	MonthlyLimitUSD        *float64   `json:"monthly_limit_usd,omitempty"`
	MonthlyUsageUSD        float64    `json:"monthly_usage_usd"`
	MonthlyWindowStart     *time.Time `json:"monthly_window_start,omitempty"`
	CreatedAt              time.Time  `json:"created_at"`
	UpdatedAt              time.Time  `json:"updated_at"`
	DeletedAt              *time.Time `json:"deleted_at,omitempty"`
}

// TeamSummary 成员视角的团队条目（余额仅 owner/admin 可见）。
type TeamSummary struct {
	ID                     int64     `json:"id"`
	Name                   string    `json:"name"`
	Description            string    `json:"description"`
	OwnerUserID            int64     `json:"owner_user_id"`
	Status                 string    `json:"status"`
	MyRole                 string    `json:"my_role"`
	MyStatus               string    `json:"my_status"`
	MyQuotaLimit           float64   `json:"my_quota_limit"`
	MyQuotaUsed            float64   `json:"my_quota_used"`
	MemberCount            int64     `json:"member_count"`
	AllowMemberKeyCreation bool      `json:"allow_member_key_creation"`
	Balance                *float64  `json:"balance,omitempty"`
	CreatedAt              time.Time `json:"created_at"`
	UpdatedAt              time.Time `json:"updated_at"`
}

// TeamDetail 团队详情。
type TeamDetail struct {
	ID                     int64      `json:"id"`
	Name                   string     `json:"name"`
	Description            string     `json:"description"`
	OwnerUserID            int64      `json:"owner_user_id"`
	Status                 string     `json:"status"`
	MaxMembers             int        `json:"max_members"`
	MaxAPIKeys             int        `json:"max_api_keys"`
	AllowMemberKeyCreation bool       `json:"allow_member_key_creation"`
	MemberCount            int64      `json:"member_count"`
	MyRole                 string     `json:"my_role"`
	MyStatus               string     `json:"my_status"`
	MyQuotaLimit           float64    `json:"my_quota_limit"`
	MyQuotaUsed            float64    `json:"my_quota_used"`
	Balance                *float64   `json:"balance,omitempty"`
	FrozenBalance          *float64   `json:"frozen_balance,omitempty"`
	DailyLimitUSD          *float64   `json:"daily_limit_usd,omitempty"`
	DailyUsageUSD          *float64   `json:"daily_usage_usd,omitempty"`
	DailyWindowStart       *time.Time `json:"daily_window_start,omitempty"`
	MonthlyLimitUSD        *float64   `json:"monthly_limit_usd,omitempty"`
	MonthlyUsageUSD        *float64   `json:"monthly_usage_usd,omitempty"`
	MonthlyWindowStart     *time.Time `json:"monthly_window_start,omitempty"`
	CreatedAt              time.Time  `json:"created_at"`
	UpdatedAt              time.Time  `json:"updated_at"`
}

// TeamMember 团队成员。
type TeamMember struct {
	ID         int64     `json:"id"`
	TeamID     int64     `json:"team_id"`
	UserID     int64     `json:"user_id"`
	Email      string    `json:"email,omitempty"`
	Username   string    `json:"username"`
	Role       string    `json:"role"`
	Status     string    `json:"status"`
	QuotaLimit *float64  `json:"quota_limit,omitempty"`
	QuotaUsed  *float64  `json:"quota_used,omitempty"`
	InvitedBy  *int64    `json:"invited_by,omitempty"`
	JoinedAt   time.Time `json:"joined_at"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// TeamInvitation 团队邀请。
type TeamInvitation struct {
	ID            int64      `json:"id"`
	TeamID        int64      `json:"team_id"`
	TeamName      string     `json:"team_name,omitempty"`
	InviterUserID int64      `json:"inviter_user_id"`
	InviterName   string     `json:"inviter_name,omitempty"`
	InviteeUserID *int64     `json:"invitee_user_id,omitempty"`
	InviteeEmail  string     `json:"invitee_email,omitempty"`
	InviteType    string     `json:"invite_type"`
	Role          string     `json:"role"`
	TokenPrefix   string     `json:"token_prefix"`
	MaxUses       int        `json:"max_uses"`
	UsedCount     int        `json:"used_count"`
	Status        string     `json:"status"`
	ExpiresAt     time.Time  `json:"expires_at"`
	AcceptedBy    *int64     `json:"accepted_by,omitempty"`
	AcceptedAt    *time.Time `json:"accepted_at,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
}

// TeamInvitationCreated 创建结果（明文令牌仅此一次返回）。
type TeamInvitationCreated struct {
	Invitation *TeamInvitation `json:"invitation"`
	Token      string          `json:"token"`
}

// TeamInvitationPreview 邀请落地页预览（无需登录即可读）。
type TeamInvitationPreview struct {
	TeamID          int64     `json:"team_id"`
	TeamName        string    `json:"team_name"`
	TeamDescription string    `json:"team_description"`
	TeamStatus      string    `json:"team_status"`
	Role            string    `json:"role"`
	InviteType      string    `json:"invite_type"`
	InviterName     string    `json:"inviter_name"`
	ExpiresAt       time.Time `json:"expires_at"`
	Valid           bool      `json:"valid"`
	InvalidReason   string    `json:"invalid_reason,omitempty"`
	AlreadyMember   bool      `json:"already_member,omitempty"`
}

// TeamUserRecord 团队域需要的用户最小投影。
type TeamUserRecord struct {
	ID            int64
	Email         string
	Username      string
	Status        string
	Balance       decimal.Decimal
	FrozenBalance decimal.Decimal
}

// TeamCreateInput 仓库层创建入参。
type TeamCreateInput struct {
	OwnerUserID            int64
	Name                   string
	Description            string
	MaxMembers             int
	MaxAPIKeys             int
	AllowMemberKeyCreation bool
	DailyLimitUSD          *decimal.Decimal
	MonthlyLimitUSD        *decimal.Decimal
	MaxOwnedTeams          int
}

// TeamUpdateInput 仓库层更新入参。
type TeamUpdateInput struct {
	Name                   *string
	Description            *string
	MaxMembers             *int
	MaxAPIKeys             *int
	AllowMemberKeyCreation *bool
	DailyLimitUSD          *decimal.Decimal
	ClearDailyLimit        bool
	MonthlyLimitUSD        *decimal.Decimal
	ClearMonthlyLimit      bool
	Status                 *string
}

// TeamMemberUpdateInput 成员更新入参。
type TeamMemberUpdateInput struct {
	Role       *string
	Status     *string
	QuotaLimit *decimal.Decimal
}

// TeamCreateInvitationInput 仓库层邀请入参。
type TeamCreateInvitationInput struct {
	TeamID        int64
	InviterUserID int64
	InviteType    string
	InviteeEmail  string
	Role          string
	TokenHash     string
	TokenPrefix   string
	MaxUses       int
	ExpiresAt     time.Time
}

// TeamTxHook 仓库事务内钩子（提交前执行）。
type TeamTxHook func(ctx context.Context, tx *sql.Tx) error

// TeamRepository 团队域持久层契约（第一阶段：首个可用闭环 + 邀请全生命周期；
// 钱包/转让/解散/用量/团队 Key/管理端在后续阶段追加方法）。
type TeamRepository interface {
	GetUserByID(ctx context.Context, userID int64) (*TeamUserRecord, error)
	GetUserByEmail(ctx context.Context, email string) (*TeamUserRecord, error)

	CreateTeamAtomic(ctx context.Context, input TeamCreateInput) (*Team, *TeamMember, error)
	GetTeamByID(ctx context.Context, teamID int64) (*Team, error)
	GetMember(ctx context.Context, teamID, userID int64) (*TeamMember, error)
	CountActiveMembers(ctx context.Context, teamID int64) (int64, error)
	ListTeamsByUser(ctx context.Context, userID int64) ([]TeamSummary, error)
	UpdateTeamAtomic(ctx context.Context, teamID, actorUserID int64, input TeamUpdateInput) (*Team, bool, error)

	ListMembers(ctx context.Context, teamID int64) ([]TeamMember, error)
	UpdateMemberAtomic(ctx context.Context, teamID, actorUserID, targetUserID int64, input TeamMemberUpdateInput, deactivateHook TeamTxHook) (*TeamMember, bool, error)
	ResetMemberQuotaAtomic(ctx context.Context, teamID, actorUserID, targetUserID int64) (*TeamMember, error)
	RemoveMemberAtomic(ctx context.Context, teamID, actorUserID, targetUserID int64, deactivateHook TeamTxHook) error
	LeaveTeamAtomic(ctx context.Context, teamID, userID int64, deactivateHook TeamTxHook) error

	CreateInvitationAtomic(ctx context.Context, input TeamCreateInvitationInput) (*TeamInvitation, error)
	ListTeamInvitations(ctx context.Context, teamID int64, params pagination.PaginationParams) ([]TeamInvitation, *pagination.PaginationResult, error)
	RevokeInvitationAtomic(ctx context.Context, teamID, actorUserID, inviteID int64) error
	ListMyInvitations(ctx context.Context, userID int64, userEmail string) ([]TeamInvitation, error)
	GetInvitationPreviewByTokenHash(ctx context.Context, tokenHash string, viewerUserID int64) (*TeamInvitationPreview, error)
	AcceptInvitationByTokenHashAtomic(ctx context.Context, tokenHash string, userID int64) (*TeamMember, error)
	AcceptInvitationByIDAtomic(ctx context.Context, inviteID, userID int64) (*TeamMember, error)
	DeclineInvitationAtomic(ctx context.Context, inviteID, userID int64) error

	// 钱包 / 所有权 / 解散 / 用量（第二阶段能力）
	DepositToTeamAtomic(ctx context.Context, teamID, actorUserID int64, amount decimal.Decimal, refID, note string) (*TeamWalletTransferResult, error)
	WithdrawFromTeamAtomic(ctx context.Context, teamID, ownerUserID int64, amount decimal.Decimal, refID, note string) (*TeamWalletTransferResult, error)
	ListWalletLedger(ctx context.Context, teamID int64, params pagination.PaginationParams) ([]TeamWalletLedgerEntry, *pagination.PaginationResult, error)
	TransferOwnershipAtomic(ctx context.Context, teamID, currentOwnerID, targetUserID int64) (*Team, error)
	DissolveTeamAtomic(ctx context.Context, teamID, ownerUserID int64, refID string, txHook TeamTxHook) (*TeamDissolveResult, error)
	GetTeamUsageSummary(ctx context.Context, teamID int64, startDate, endDate time.Time, onlyUserID *int64) (*TeamUsageSummary, error)
	ListTeamUsage(ctx context.Context, teamID int64, query TeamUsageQuery) ([]TeamUsageRecord, *pagination.PaginationResult, error)

	// 团队 API Key 生命周期（第三阶段能力）
	// 管理端团队能力（Super-Admin 视角）
	ListAllTeams(ctx context.Context, params pagination.PaginationParams, status, search string) ([]Team, *pagination.PaginationResult, error)
	GetTeamByIDIncludingDeleted(ctx context.Context, teamID int64) (*Team, error)
	AdminUpdateTeamAtomic(ctx context.Context, teamID int64, name *string, maxAPIKeys *int, allowMemberKeyCreation *bool) (*Team, error)
	AdminSetTeamStatusAtomic(ctx context.Context, teamID int64, status string) (*Team, error)
	AdminAdjustTeamBalanceAtomic(ctx context.Context, teamID, adminUserID int64, amount float64, refID, note string) (*TeamWalletLedgerEntry, error)
	ListUserTeams(ctx context.Context, userID int64) ([]TeamMembershipRecord, error)
	AdminRemoveMemberAtomic(ctx context.Context, teamID, userID int64) error
	DisableTeamAPIKeys(ctx context.Context, teamID int64) error

	ListTeamAPIKeys(ctx context.Context, teamID int64, onlyUserID *int64, params pagination.PaginationParams, status string) ([]APIKey, *pagination.PaginationResult, error)
	CreateTeamAPIKeyAtomic(ctx context.Context, input TeamAPIKeyCreateInput, maxKeys int) (*APIKey, error)
	GetTeamAPIKey(ctx context.Context, teamID, keyID int64) (*APIKey, error)
	UpdateTeamAPIKeyAtomic(ctx context.Context, teamID, keyID int64, input TeamAPIKeyUpdateInput) (*APIKey, error)
	DeleteTeamAPIKeyAtomic(ctx context.Context, teamID, keyID int64) error
}

// TeamService 团队协作服务。
type TeamService struct {
	teamRepo          TeamRepository
	settingService    *SettingService
	keyPrefix         string
	keyQuotaValidator func(float64) error
	// authCache 认证缓存失效器（gc320 B3）。由业务装配点注入，见
	// team_auth_cache_hooks.go 与 service.ProvideTeamService。
	authCache teamAuthCacheInvalidator
}

// NewTeamService 构造团队服务。
func NewTeamService(teamRepo TeamRepository, settingService *SettingService) *TeamService {
	return &TeamService{teamRepo: teamRepo, settingService: settingService}
}

// ensureEnabled 团队开关：未持久化该设置时视为开启（与参考 teams_enabled 缺省一致）。
func (s *TeamService) ensureEnabled(ctx context.Context) error {
	if s == nil || s.teamRepo == nil {
		return ErrServiceUnavailable
	}
	if s.settingService != nil {
		raw, err := s.settingService.GetRawSettings(ctx, []string{SettingKeyTeamsEnabled})
		if err == nil {
			if isFalseSettingValue(raw[SettingKeyTeamsEnabled]) {
				return ErrTeamsDisabled
			}
		}
	}
	return nil
}

// Request 结构体（HTTP 绑定用）。
type CreateTeamRequest struct {
	Name                   string   `json:"name"`
	Description            string   `json:"description"`
	MaxMembers             *int     `json:"max_members"`
	MaxAPIKeys             *int     `json:"max_api_keys"`
	AllowMemberKeyCreation *bool    `json:"allow_member_key_creation"`
	DailyLimitUSD          *float64 `json:"daily_limit_usd"`
	MonthlyLimitUSD        *float64 `json:"monthly_limit_usd"`
}

type UpdateTeamRequest struct {
	Name                   *string  `json:"name"`
	Description            *string  `json:"description"`
	MaxMembers             *int     `json:"max_members"`
	MaxAPIKeys             *int     `json:"max_api_keys"`
	AllowMemberKeyCreation *bool    `json:"allow_member_key_creation"`
	DailyLimitUSD          *float64 `json:"daily_limit_usd"`
	ClearDailyLimit        bool     `json:"clear_daily_limit"`
	MonthlyLimitUSD        *float64 `json:"monthly_limit_usd"`
	ClearMonthlyLimit      bool     `json:"clear_monthly_limit"`
	Status                 *string  `json:"status"`
}

type UpdateTeamMemberRequest struct {
	Role       *string  `json:"role"`
	Status     *string  `json:"status"`
	QuotaLimit *float64 `json:"quota_limit"`
}

type CreateTeamInvitationRequest struct {
	InviteType     string `json:"invite_type"`
	InviteeEmail   string `json:"invitee_email"`
	Role           string `json:"role"`
	MaxUses        *int   `json:"max_uses"`
	ExpiresInHours *int   `json:"expires_in_hours"`
}

// CreateTeam 建团队：owner 自动成为唯一 owner 成员。
func (s *TeamService) CreateTeam(ctx context.Context, ownerUserID int64, req CreateTeamRequest) (*TeamDetail, error) {
	if err := s.ensureEnabled(ctx); err != nil {
		return nil, err
	}
	if ownerUserID <= 0 {
		return nil, ErrTeamForbidden
	}

	name := sanitizeTeamPlainText(req.Name, 100)
	if name == "" {
		return nil, teamInvalidInput("team name is required")
	}
	desc := sanitizeTeamPlainText(req.Description, 1000)

	maxMembers := TeamDefaultMaxMembers
	if req.MaxMembers != nil {
		if *req.MaxMembers < 1 || *req.MaxMembers > TeamMaxMembersCap {
			return nil, teamInvalidInput("max_members must be between 1 and 10000")
		}
		maxMembers = *req.MaxMembers
	}

	maxAPIKeys := TeamDefaultMaxAPIKeys
	if req.MaxAPIKeys != nil {
		if *req.MaxAPIKeys < 1 || *req.MaxAPIKeys > TeamMaxAPIKeysCap {
			return nil, teamInvalidInput("max_api_keys must be between 1 and 10000")
		}
		maxAPIKeys = *req.MaxAPIKeys
	}

	allowMemberKeys := true
	if req.AllowMemberKeyCreation != nil {
		allowMemberKeys = *req.AllowMemberKeyCreation
	}

	var dailyLimitDec, monthlyLimitDec *decimal.Decimal
	if req.DailyLimitUSD != nil {
		d, err := validateTeamMonetaryFloat(*req.DailyLimitUSD, true)
		if err != nil {
			return nil, err
		}
		dailyLimitDec = &d
	}
	if req.MonthlyLimitUSD != nil {
		d, err := validateTeamMonetaryFloat(*req.MonthlyLimitUSD, true)
		if err != nil {
			return nil, err
		}
		monthlyLimitDec = &d
	}

	team, member, err := s.teamRepo.CreateTeamAtomic(ctx, TeamCreateInput{
		OwnerUserID:            ownerUserID,
		Name:                   name,
		Description:            desc,
		MaxMembers:             maxMembers,
		MaxAPIKeys:             maxAPIKeys,
		AllowMemberKeyCreation: allowMemberKeys,
		DailyLimitUSD:          dailyLimitDec,
		MonthlyLimitUSD:        monthlyLimitDec,
		MaxOwnedTeams:          TeamDefaultMaxOwnedTeams,
	})
	if err != nil {
		return nil, err
	}
	return buildTeamDetail(team, member, 1), nil
}

func buildTeamDetail(team *Team, member *TeamMember, memberCount int64) *TeamDetail {
	var qLimit, qUsed float64
	if member.QuotaLimit != nil {
		qLimit = *member.QuotaLimit
	}
	if member.QuotaUsed != nil {
		qUsed = *member.QuotaUsed
	}
	detail := &TeamDetail{
		ID:                     team.ID,
		Name:                   team.Name,
		Description:            team.Description,
		OwnerUserID:            team.OwnerUserID,
		Status:                 team.Status,
		MaxMembers:             team.MaxMembers,
		MaxAPIKeys:             team.MaxAPIKeys,
		AllowMemberKeyCreation: team.AllowMemberKeyCreation,
		MemberCount:            memberCount,
		MyRole:                 member.Role,
		MyStatus:               member.Status,
		MyQuotaLimit:           qLimit,
		MyQuotaUsed:            qUsed,
		CreatedAt:              team.CreatedAt,
		UpdatedAt:              team.UpdatedAt,
	}
	if member.Role == TeamRoleOwner || member.Role == TeamRoleAdmin {
		bal := team.Balance
		frozen := team.FrozenBalance
		dailyUsage := team.DailyUsageUSD
		monthlyUsage := team.MonthlyUsageUSD
		detail.Balance = &bal
		detail.FrozenBalance = &frozen
		detail.DailyLimitUSD = team.DailyLimitUSD
		detail.DailyUsageUSD = &dailyUsage
		detail.DailyWindowStart = team.DailyWindowStart
		detail.MonthlyLimitUSD = team.MonthlyLimitUSD
		detail.MonthlyUsageUSD = &monthlyUsage
		detail.MonthlyWindowStart = team.MonthlyWindowStart
	}
	return detail
}

// ListMyTeams 读自己的团队（仅 status=active 的成员关系命中）。
func (s *TeamService) ListMyTeams(ctx context.Context, userID int64) ([]TeamSummary, error) {
	if err := s.ensureEnabled(ctx); err != nil {
		return nil, err
	}
	if userID <= 0 {
		return []TeamSummary{}, nil
	}
	return s.teamRepo.ListTeamsByUser(ctx, userID)
}

// GetTeamDetail 读团队详情：非成员 / 非 active 成员一律拒。
func (s *TeamService) GetTeamDetail(ctx context.Context, teamID, callerUserID int64) (*TeamDetail, error) {
	if err := s.ensureEnabled(ctx); err != nil {
		return nil, err
	}
	team, err := s.teamRepo.GetTeamByID(ctx, teamID)
	if err != nil {
		return nil, err
	}
	member, err := s.teamRepo.GetMember(ctx, teamID, callerUserID)
	if err != nil {
		return nil, err
	}
	if member.Status != TeamMemberStatusActive {
		return nil, ErrTeamNotMember
	}
	memberCount, err := s.teamRepo.CountActiveMembers(ctx, teamID)
	if err != nil {
		return nil, err
	}
	return buildTeamDetail(team, member, memberCount), nil
}

// UpdateTeam 更新团队（owner/admin）。
func (s *TeamService) UpdateTeam(ctx context.Context, teamID, actorUserID int64, req UpdateTeamRequest) (*Team, error) {
	if err := s.ensureEnabled(ctx); err != nil {
		return nil, err
	}
	var repoIn TeamUpdateInput
	hasChange := false

	if req.Name != nil {
		n := sanitizeTeamPlainText(*req.Name, 100)
		if n == "" {
			return nil, teamInvalidInput("team name cannot be empty")
		}
		repoIn.Name = &n
		hasChange = true
	}
	if req.Description != nil {
		d := sanitizeTeamPlainText(*req.Description, 1000)
		repoIn.Description = &d
		hasChange = true
	}
	if req.MaxMembers != nil {
		if *req.MaxMembers < 1 || *req.MaxMembers > TeamMaxMembersCap {
			return nil, teamInvalidInput("max_members must be between 1 and 10000")
		}
		repoIn.MaxMembers = req.MaxMembers
		hasChange = true
	}
	if req.MaxAPIKeys != nil {
		if *req.MaxAPIKeys < 1 || *req.MaxAPIKeys > TeamMaxAPIKeysCap {
			return nil, teamInvalidInput("max_api_keys must be between 1 and 10000")
		}
		repoIn.MaxAPIKeys = req.MaxAPIKeys
		hasChange = true
	}
	if req.AllowMemberKeyCreation != nil {
		repoIn.AllowMemberKeyCreation = req.AllowMemberKeyCreation
		hasChange = true
	}
	if req.ClearDailyLimit {
		repoIn.ClearDailyLimit = true
		hasChange = true
	} else if req.DailyLimitUSD != nil {
		d, err := validateTeamMonetaryFloat(*req.DailyLimitUSD, true)
		if err != nil {
			return nil, err
		}
		repoIn.DailyLimitUSD = &d
		hasChange = true
	}
	if req.ClearMonthlyLimit {
		repoIn.ClearMonthlyLimit = true
		hasChange = true
	} else if req.MonthlyLimitUSD != nil {
		d, err := validateTeamMonetaryFloat(*req.MonthlyLimitUSD, true)
		if err != nil {
			return nil, err
		}
		repoIn.MonthlyLimitUSD = &d
		hasChange = true
	}
	if req.Status != nil {
		st := strings.ToLower(strings.TrimSpace(*req.Status))
		if st != TeamStatusActive && st != TeamStatusDisabled {
			return nil, teamInvalidInput("status must be active or disabled")
		}
		repoIn.Status = &st
		hasChange = true
	}
	if !hasChange {
		return nil, teamInvalidInput("no update fields provided")
	}

	updated, _, err := s.teamRepo.UpdateTeamAtomic(ctx, teamID, actorUserID, repoIn)
	if err != nil {
		return nil, err
	}
	// gc320 B3：团队状态/日/月预算变更会改变整团每个 Key 的准入结论，
	// 写后同步驱逐（938 触发器仍作兜底，但走 outbox 异步有 ~0.46s 窗口）。
	s.invalidateTeamAuthCache(ctx, teamID)
	return updated, nil
}

func (s *TeamService) activeTeamMember(ctx context.Context, teamID, callerUserID int64) (*TeamMember, error) {
	if err := s.ensureEnabled(ctx); err != nil {
		return nil, err
	}
	if _, err := s.teamRepo.GetTeamByID(ctx, teamID); err != nil {
		return nil, err
	}
	member, err := s.teamRepo.GetMember(ctx, teamID, callerUserID)
	if err != nil {
		return nil, err
	}
	if member.Status != TeamMemberStatusActive {
		return nil, ErrTeamNotMember
	}
	return member, nil
}

// ListMembers is the management view, including suspended members.
func (s *TeamService) ListMembers(ctx context.Context, teamID, callerUserID int64) ([]TeamMember, error) {
	member, err := s.activeTeamMember(ctx, teamID, callerUserID)
	if err != nil {
		return nil, err
	}

	if member.Role != TeamRoleOwner && member.Role != TeamRoleAdmin {
		return nil, ErrTeamForbidden
	}
	return s.teamRepo.ListMembers(ctx, teamID)
}

// TeamDirectory follows KISS 8847cdeb ListMembers for a read-only member view.
func (s *TeamService) TeamDirectory(ctx context.Context, teamID, callerUserID int64) ([]TeamMember, error) {
	if _, err := s.activeTeamMember(ctx, teamID, callerUserID); err != nil {
		return nil, err
	}
	members, err := s.teamRepo.ListMembers(ctx, teamID)
	if err != nil {
		return nil, err
	}
	active := make([]TeamMember, 0, len(members))
	for _, m := range members {
		if m.Status != TeamMemberStatusActive {
			continue
		}
		if m.UserID != callerUserID {
			m.Email = ""
			m.QuotaLimit = nil
			m.QuotaUsed = nil
			m.InvitedBy = nil
		}
		active = append(active, m)
	}
	return active, nil
}

// UpdateMember 改成员角色/状态/额度（owner/admin，admin 不能碰 owner）。
func (s *TeamService) UpdateMember(ctx context.Context, teamID, actorUserID, targetUserID int64, req UpdateTeamMemberRequest) (*TeamMember, error) {
	if err := s.ensureEnabled(ctx); err != nil {
		return nil, err
	}
	var in TeamMemberUpdateInput
	hasChange := false
	if req.Role != nil {
		r := strings.ToLower(strings.TrimSpace(*req.Role))
		if r != TeamRoleAdmin && r != TeamRoleMember {
			return nil, teamInvalidInput("role must be admin or member")
		}
		in.Role = &r
		hasChange = true
	}
	if req.Status != nil {
		st := strings.ToLower(strings.TrimSpace(*req.Status))
		// PATCH 只允许 active / suspended：removed 由移除/退出路径处理（软删），不能通过改状态制造残留行。
		if st != TeamMemberStatusActive && st != TeamMemberStatusSuspended {
			return nil, teamInvalidInput("status must be active or suspended")
		}
		in.Status = &st
		hasChange = true
	}
	if req.QuotaLimit != nil {
		d, err := validateTeamMonetaryFloat(*req.QuotaLimit, true)
		if err != nil {
			return nil, err
		}
		in.QuotaLimit = &d
		hasChange = true
	}
	if !hasChange {
		return nil, teamInvalidInput("no update fields provided")
	}
	updated, memberChanged, err := s.teamRepo.UpdateMemberAtomic(ctx, teamID, actorUserID, targetUserID, in, nil)
	if err != nil {
		return nil, err
	}
	// gc320 B3：停用/恢复成员、改角色或成员配额上限都会改变该成员 Key 的准入快照；
	// 成员行有变化时按 (team,user) 精确驱逐，另外整团驱逐覆盖配额上限等团队维度变化。
	if memberChanged {
		s.invalidateMemberAuthCache(ctx, teamID, targetUserID)
	}
	s.invalidateTeamAuthCache(ctx, teamID)
	return updated, nil
}

// ResetMemberQuota 重置成员已用额度。
func (s *TeamService) ResetMemberQuota(ctx context.Context, teamID, actorUserID, targetUserID int64) (*TeamMember, error) {
	if err := s.ensureEnabled(ctx); err != nil {
		return nil, err
	}
	updated, err := s.teamRepo.ResetMemberQuotaAtomic(ctx, teamID, actorUserID, targetUserID)
	if err != nil {
		return nil, err
	}
	// gc320 B3（#2290）：配额打满后 owner 走业务 reset-quota，DB 立刻 quota_used=0，
	// 但 938 触发器不监听 quota_used，已预热的认证快照会继续按旧值拒绝（L2 最长 300s）。
	// 写后同步驱逐该成员在本团队的 Key，让同一 Key 的下一笔请求即恢复，不等 TTL。
	s.invalidateMemberAuthCache(ctx, teamID, targetUserID)
	s.invalidateTeamAuthCache(ctx, teamID)
	return updated, nil
}

// RemoveMember 移除成员（owner/admin）。
func (s *TeamService) RemoveMember(ctx context.Context, teamID, actorUserID, targetUserID int64) error {
	if err := s.ensureEnabled(ctx); err != nil {
		return err
	}
	if err := s.teamRepo.RemoveMemberAtomic(ctx, teamID, actorUserID, targetUserID, nil); err != nil {
		return err
	}
	s.invalidateMemberAuthCache(ctx, teamID, targetUserID)
	return nil
}

// LeaveTeam 主动退出（owner 必须先转让或解散）。
func (s *TeamService) LeaveTeam(ctx context.Context, teamID, userID int64) error {
	if err := s.ensureEnabled(ctx); err != nil {
		return err
	}
	if err := s.teamRepo.LeaveTeamAtomic(ctx, teamID, userID, nil); err != nil {
		return err
	}
	s.invalidateMemberAuthCache(ctx, teamID, userID)
	return nil
}

// CreateInvitation 创建邀请（owner 可发 admin/member，admin 只能发 member）。
func (s *TeamService) CreateInvitation(ctx context.Context, teamID, inviterUserID int64, req CreateTeamInvitationRequest) (*TeamInvitationCreated, error) {
	if err := s.ensureEnabled(ctx); err != nil {
		return nil, err
	}
	inviteType := strings.ToLower(strings.TrimSpace(req.InviteType))
	if inviteType == "" {
		if strings.TrimSpace(req.InviteeEmail) != "" {
			inviteType = TeamInviteTypeDirect
		} else {
			inviteType = TeamInviteTypeLink
		}
	}
	if inviteType != TeamInviteTypeDirect && inviteType != TeamInviteTypeLink {
		return nil, teamInvalidInput("invite_type must be direct or link")
	}

	role := strings.ToLower(strings.TrimSpace(req.Role))
	if role == "" {
		role = TeamRoleMember
	}
	if role != TeamRoleAdmin && role != TeamRoleMember {
		return nil, teamInvalidInput("invitation role must be admin or member")
	}

	inviteeEmail := ""
	maxUses := 1
	if inviteType == TeamInviteTypeDirect {
		validatedEmail, emailErr := validateTeamInviteeEmail(req.InviteeEmail)
		if emailErr != nil {
			return nil, emailErr
		}
		if validatedEmail == "" {
			return nil, teamInvalidInput("direct invitation requires invitee_email")
		}
		inviteeEmail = validatedEmail
	} else if req.MaxUses != nil {
		if *req.MaxUses < 1 || *req.MaxUses > TeamMaxInviteUses {
			return nil, teamInvalidInput("max_uses must be between 1 and 1000")
		}
		maxUses = *req.MaxUses
	}

	ttlHours := TeamDefaultInviteTTLHours
	if req.ExpiresInHours != nil {
		if *req.ExpiresInHours < 1 || *req.ExpiresInHours > TeamMaxInviteTTLHours {
			return nil, teamInvalidInput("expires_in_hours must be between 1 and 720")
		}
		ttlHours = *req.ExpiresInHours
	}

	rnd, err := generateTeamRandomHex(24)
	if err != nil {
		return nil, fmt.Errorf("generate invitation token: %w", err)
	}
	rawToken := "tinv_" + rnd
	tokenHash := hashTeamInvitationToken(rawToken)
	tokenPrefix := rawToken
	if len(tokenPrefix) > 12 {
		tokenPrefix = tokenPrefix[:12]
	}

	inv, err := s.teamRepo.CreateInvitationAtomic(ctx, TeamCreateInvitationInput{
		TeamID:        teamID,
		InviterUserID: inviterUserID,
		InviteType:    inviteType,
		InviteeEmail:  inviteeEmail,
		Role:          role,
		TokenHash:     tokenHash,
		TokenPrefix:   tokenPrefix,
		MaxUses:       maxUses,
		ExpiresAt:     time.Now().UTC().Add(time.Duration(ttlHours) * time.Hour),
	})
	if err != nil {
		return nil, err
	}
	return &TeamInvitationCreated{Invitation: inv, Token: rawToken}, nil
}

// ListTeamInvitations 团队邀请列表（owner/admin）。
func (s *TeamService) ListTeamInvitations(ctx context.Context, teamID, callerUserID int64, params pagination.PaginationParams) ([]TeamInvitation, *pagination.PaginationResult, error) {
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
	return s.teamRepo.ListTeamInvitations(ctx, teamID, params)
}

// RevokeInvitation 撤回邀请（owner/admin）。
func (s *TeamService) RevokeInvitation(ctx context.Context, teamID, actorUserID, inviteID int64) error {
	if err := s.ensureEnabled(ctx); err != nil {
		return err
	}
	return s.teamRepo.RevokeInvitationAtomic(ctx, teamID, actorUserID, inviteID)
}

// ListMyInvitations 我收到的邀请。
func (s *TeamService) ListMyInvitations(ctx context.Context, userID int64) ([]TeamInvitation, error) {
	if err := s.ensureEnabled(ctx); err != nil {
		return nil, err
	}
	user, err := s.teamRepo.GetUserByID(ctx, userID)
	if err != nil {
		return nil, err
	}
	return s.teamRepo.ListMyInvitations(ctx, userID, user.Email)
}

// GetInvitationPreview 令牌预览（匿名可读，带登录态时附带 already_member）。
func (s *TeamService) GetInvitationPreview(ctx context.Context, rawToken string, viewerUserID int64) (*TeamInvitationPreview, error) {
	if err := s.ensureEnabled(ctx); err != nil {
		return nil, err
	}
	trimmed := strings.TrimSpace(rawToken)
	if trimmed == "" {
		return nil, ErrTeamInvitationNotFound
	}
	return s.teamRepo.GetInvitationPreviewByTokenHash(ctx, hashTeamInvitationToken(trimmed), viewerUserID)
}

// AcceptInvitationByToken 接受邀请（令牌方式，一次性消费）。
func (s *TeamService) AcceptInvitationByToken(ctx context.Context, rawToken string, userID int64) (*TeamMember, error) {
	if err := s.ensureEnabled(ctx); err != nil {
		return nil, err
	}
	trimmed := strings.TrimSpace(rawToken)
	if trimmed == "" {
		return nil, ErrTeamInvitationInvalid
	}
	return s.teamRepo.AcceptInvitationByTokenHashAtomic(ctx, hashTeamInvitationToken(trimmed), userID)
}

// AcceptInvitationByID 接受直邀（邀请 ID 方式，仅 direct）。
func (s *TeamService) AcceptInvitationByID(ctx context.Context, inviteID, userID int64) (*TeamMember, error) {
	if err := s.ensureEnabled(ctx); err != nil {
		return nil, err
	}
	if inviteID <= 0 {
		return nil, ErrTeamInvitationNotFound
	}
	return s.teamRepo.AcceptInvitationByIDAtomic(ctx, inviteID, userID)
}

// DeclineInvitation 拒绝直邀。
func (s *TeamService) DeclineInvitation(ctx context.Context, inviteID, userID int64) error {
	if err := s.ensureEnabled(ctx); err != nil {
		return err
	}
	if inviteID <= 0 {
		return ErrTeamInvitationNotFound
	}
	return s.teamRepo.DeclineInvitationAtomic(ctx, inviteID, userID)
}

// sanitizeTeamPlainText 本机替代参考的 textsanitize.PlainTextMax：
// 去 BOM、统一换行、剔除控制字符与零宽字符，按 rune 截断到 max。
func sanitizeTeamPlainText(raw string, max int) string {
	if raw == "" || max <= 0 {
		return ""
	}
	raw = strings.TrimPrefix(raw, "\ufeff")
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	raw = strings.ReplaceAll(raw, "\r", "\n")
	var b strings.Builder
	for _, r := range raw {
		switch r {
		case '\n', '\t':
			_, _ = b.WriteRune(r)
			continue
		}
		if r == '\u200b' || r == '\u200c' || r == '\u200d' || r == '\ufeff' {
			continue
		}
		if unicode.IsControl(r) {
			continue
		}
		_, _ = b.WriteRune(r)
	}
	out := strings.TrimSpace(b.String())
	if utf8.RuneCountInString(out) > max {
		runes := []rune(out)
		out = strings.TrimSpace(string(runes[:max]))
	}
	return out
}

// validateTeamInviteeEmail 校验直邀邮箱：长度、字符集、唯一 @ 与合法域名。
func validateTeamInviteeEmail(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if len(trimmed) > 254 {
		return "", teamInvalidInput("invitee_email must not exceed 254 characters")
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] < 0x20 || trimmed[i] == 0x7f || trimmed[i] == ' ' || trimmed[i] == '\t' || trimmed[i] == '<' || trimmed[i] == '>' {
			return "", teamInvalidInput("invalid invitee_email format")
		}
	}
	if sanitizeTeamPlainText(trimmed, 254) != trimmed {
		return "", teamInvalidInput("invalid invitee_email format")
	}
	parsed, err := mail.ParseAddress(trimmed)
	if err != nil || parsed.Address != trimmed {
		return "", teamInvalidInput("invalid invitee_email format")
	}
	at := strings.LastIndexByte(trimmed, '@')
	if at <= 0 || at >= len(trimmed)-1 || strings.IndexByte(trimmed, '@') != at {
		return "", teamInvalidInput("invalid invitee_email format")
	}
	domain := trimmed[at+1:]
	if !strings.Contains(domain, ".") || strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") || strings.Contains(domain, "..") {
		return "", teamInvalidInput("invalid invitee_email format")
	}
	return trimmed, nil
}

func generateTeamRandomHex(numBytes int) (string, error) {
	if numBytes <= 0 {
		numBytes = 16
	}
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func hashTeamInvitationToken(rawToken string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(rawToken)))
	return hex.EncodeToString(sum[:])
}

func validateTeamMonetaryFloat(v float64, allowZero bool) (decimal.Decimal, error) {
	if math.IsNaN(v) || math.IsInf(v, 0) || v > TeamMaxMonetaryAmount {
		return decimal.Zero, ErrTeamInvalidAmount
	}
	if allowZero {
		if v < 0 {
			return decimal.Zero, ErrTeamInvalidAmount
		}
	} else if v <= 0 {
		return decimal.Zero, ErrTeamInvalidAmount
	}
	d := decimal.NewFromFloat(v).Truncate(8)
	if allowZero {
		if d.IsNegative() {
			return decimal.Zero, ErrTeamInvalidAmount
		}
	} else if !d.IsPositive() {
		return decimal.Zero, ErrTeamInvalidAmount
	}
	return d, nil
}

// TeamUsageWindowDays 用量查询窗口上限（参考 ≤366 天）。
const TeamUsageWindowDays = 366
