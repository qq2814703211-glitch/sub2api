package service

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
)

// 团队 API Key 生命周期（GloryCode 0.3.20 / gc320-team）。
// 参考：kiss-kedaya/sub2api 2.5.33 @ 8847cdeb 的 service/team_api_key_service.go。
//
// 本机适配：
//   - 团队 Key 通过 api_keys.team_id 归属团队（938 已加列），user_id 仍是创建者；
//     一个 Key 只属于一个团队或个人，绝不出现「同一请求双扣」。
//   - 本机无 KeyVerificationService：团队 Key 一律要求交互式会话 + 团队角色校验。
//   - 本机无 subsite：不做分组 subsite overlay。
//   - 个人接口密钥不得管理团队 Key（PERSONAL_API_KEY_FORBIDDEN 在 handler 层拦截）。

// TeamAPIKeyListFilters 团队 Key 列表过滤。
type TeamAPIKeyListFilters struct {
	Status string
}

// CreateTeamAPIKeyRequest 创建团队 Key。
type CreateTeamAPIKeyRequest struct {
	Name             string   `json:"name"`
	GroupID          *int64   `json:"group_id"`
	GroupIDs         []int64  `json:"group_ids"`
	IPWhitelist      []string `json:"ip_whitelist"`
	IPBlacklist      []string `json:"ip_blacklist"`
	ConcurrencyLimit int      `json:"concurrency_limit"`
	Quota            float64  `json:"quota"`
	ExpiresInDays    *int     `json:"expires_in_days"`
	RateLimit5h      float64  `json:"rate_limit_5h"`
	RateLimit1d      float64  `json:"rate_limit_1d"`
	RateLimit7d      float64  `json:"rate_limit_7d"`
}

// UpdateTeamAPIKeyRequest 更新团队 Key（nil = 不修改）。
type UpdateTeamAPIKeyRequest struct {
	Name             *string    `json:"name"`
	GroupID          *int64     `json:"group_id"`
	Status           *string    `json:"status"`
	IPWhitelist      *[]string  `json:"ip_whitelist"`
	IPBlacklist      *[]string  `json:"ip_blacklist"`
	ConcurrencyLimit *int       `json:"concurrency_limit"`
	Quota            *float64   `json:"quota"`
	ExpiresAt        *time.Time `json:"expires_at"`
	ResetQuota       *bool      `json:"reset_quota"`
}

// TeamAPIKeyCreateInput 仓库层建 Key 入参。
type TeamAPIKeyCreateInput struct {
	TeamID           int64
	OwnerUserID      int64
	Key              string
	Name             string
	GroupID          *int64
	IPWhitelist      []string
	IPBlacklist      []string
	ConcurrencyLimit int
	Quota            float64
	ExpiresAt        *time.Time
	RateLimit5h      float64
	RateLimit1d      float64
	RateLimit7d      float64
}

// TeamAPIKeyUpdateInput 仓库层改 Key 入参。
type TeamAPIKeyUpdateInput struct {
	Name             *string
	GroupID          *int64
	Status           *string
	IPWhitelist      *[]string
	IPBlacklist      *[]string
	ConcurrencyLimit *int
	Quota            *float64
	ExpiresAt        *time.Time
	ResetQuota       bool
}

// SetKeyPrefix 注入 Key 前缀（与 APIKeyService 共用配置，保证与个人 Key 同格式）。
func (s *TeamService) SetKeyPrefix(prefix string) {
	if s == nil {
		return
	}
	s.keyPrefix = strings.TrimSpace(prefix)
}

// SetTeamKeyQuotaValidator 注入 Key 额度校验（复用 APIKeyService 的校验规则）。
func (s *TeamService) SetTeamKeyQuotaValidator(fn func(float64) error) {
	if s == nil {
		return
	}
	s.keyQuotaValidator = fn
}

func (s *TeamService) generateTeamAPIKey() (string, error) {
	hexPart, err := generateTeamRandomHex(32)
	if err != nil {
		return "", err
	}
	prefix := s.keyPrefix
	if prefix == "" {
		prefix = "sk-"
	}
	return prefix + hexPart, nil
}

// authorizeTeamAPIKey 判定调用者对团队 Key 的操作权限：
// owner/admin 可管全队 Key；member 只能管自己创建的 Key，且团队需允许成员自建 Key。
func (s *TeamService) authorizeTeamAPIKey(ctx context.Context, teamID, callerUserID int64, forWrite bool) (*Team, *TeamMember, error) {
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
	if member.Role == TeamRoleOwner || member.Role == TeamRoleAdmin {
		return team, member, nil
	}
	if !forWrite {
		// 普通成员连团队 Key 列表都不该看到他人的 Key。
		return team, member, nil
	}
	if !team.AllowMemberKeyCreation {
		return nil, nil, ErrTeamForbidden
	}
	if team.Status != TeamStatusActive {
		return nil, nil, ErrTeamDisabled
	}
	return team, member, nil
}

// ListTeamAPIKeys 团队 Key 列表：owner/admin 看全队；member 只看自己的。
func (s *TeamService) ListTeamAPIKeys(ctx context.Context, teamID, callerUserID int64, params pagination.PaginationParams, filters TeamAPIKeyListFilters) ([]APIKey, *pagination.PaginationResult, error) {
	if err := s.ensureEnabled(ctx); err != nil {
		return nil, nil, err
	}
	_, member, err := s.authorizeTeamAPIKey(ctx, teamID, callerUserID, false)
	if err != nil {
		return nil, nil, err
	}
	var onlyUserID *int64
	if member.Role != TeamRoleOwner && member.Role != TeamRoleAdmin {
		id := callerUserID
		onlyUserID = &id
	}
	return s.teamRepo.ListTeamAPIKeys(ctx, teamID, onlyUserID, params, filters.Status)
}

// CreateTeamAPIKey 创建团队 Key：受 max_api_keys 上限与 allow_member_key_creation 约束。
func (s *TeamService) CreateTeamAPIKey(ctx context.Context, teamID, callerUserID int64, req CreateTeamAPIKeyRequest) (*APIKey, error) {
	if err := s.ensureEnabled(ctx); err != nil {
		return nil, err
	}
	team, _, err := s.authorizeTeamAPIKey(ctx, teamID, callerUserID, true)
	if err != nil {
		return nil, err
	}
	if team.Status != TeamStatusActive {
		return nil, ErrTeamDisabled
	}
	name := sanitizeTeamPlainText(req.Name, 100)
	if name == "" {
		return nil, teamInvalidInput("key name is required")
	}
	if req.Quota < 0 || req.Quota > TeamMaxMonetaryAmount {
		return nil, teamInvalidInput("quota is out of range")
	}
	if s.keyQuotaValidator != nil {
		if err := s.keyQuotaValidator(req.Quota); err != nil {
			return nil, err
		}
	}
	if req.ConcurrencyLimit < 0 {
		return nil, teamInvalidInput("concurrency_limit must not be negative")
	}
	var expiresAt *time.Time
	if req.ExpiresInDays != nil {
		if *req.ExpiresInDays <= 0 || *req.ExpiresInDays > 3650 {
			return nil, teamInvalidInput("expires_in_days must be between 1 and 3650")
		}
		t := time.Now().AddDate(0, 0, *req.ExpiresInDays)
		expiresAt = &t
	}

	key, err := s.generateTeamAPIKey()
	if err != nil {
		return nil, err
	}

	created, err := s.teamRepo.CreateTeamAPIKeyAtomic(ctx, TeamAPIKeyCreateInput{
		TeamID:           teamID,
		OwnerUserID:      callerUserID,
		Key:              key,
		Name:             name,
		GroupID:          req.GroupID,
		IPWhitelist:      req.IPWhitelist,
		IPBlacklist:      req.IPBlacklist,
		ConcurrencyLimit: req.ConcurrencyLimit,
		Quota:            req.Quota,
		ExpiresAt:        expiresAt,
		RateLimit5h:      req.RateLimit5h,
		RateLimit1d:      req.RateLimit1d,
		RateLimit7d:      req.RateLimit7d,
	}, team.MaxAPIKeys)
	if err != nil {
		return nil, err
	}
	return created, nil
}

// authorizeTeamAPIKeyTarget 校验目标 Key 确实属于该团队，且成员只能操作自己创建的 Key。
func (s *TeamService) authorizeTeamAPIKeyTarget(ctx context.Context, teamID, callerUserID, keyID int64) (*Team, *TeamMember, *APIKey, error) {
	team, member, err := s.authorizeTeamAPIKey(ctx, teamID, callerUserID, true)
	if err != nil {
		return nil, nil, nil, err
	}
	key, err := s.teamRepo.GetTeamAPIKey(ctx, teamID, keyID)
	if err != nil {
		return nil, nil, nil, err
	}
	if member.Role != TeamRoleOwner && member.Role != TeamRoleAdmin && key.UserID != callerUserID {
		return nil, nil, nil, ErrTeamForbidden
	}
	return team, member, key, nil
}

// UpdateTeamAPIKey 更新团队 Key。
func (s *TeamService) UpdateTeamAPIKey(ctx context.Context, teamID, keyID, callerUserID int64, req UpdateTeamAPIKeyRequest) (*APIKey, error) {
	if err := s.ensureEnabled(ctx); err != nil {
		return nil, err
	}
	_, member, _, err := s.authorizeTeamAPIKeyTarget(ctx, teamID, callerUserID, keyID)
	if err != nil {
		return nil, err
	}
	in := TeamAPIKeyUpdateInput{}
	hasChange := false
	if req.Name != nil {
		n := sanitizeTeamPlainText(*req.Name, 100)
		if n == "" {
			return nil, teamInvalidInput("key name cannot be empty")
		}
		in.Name = &n
		hasChange = true
	}
	if req.GroupID != nil {
		in.GroupID = req.GroupID
		hasChange = true
	}
	if req.Status != nil {
		st := strings.ToLower(strings.TrimSpace(*req.Status))
		if st != StatusAPIKeyActive && st != StatusAPIKeyDisabled {
			return nil, teamInvalidInput("status must be active or disabled")
		}
		// 普通成员不得把自己团队的 Key 置为 active 以外的特权操作同样受限：
		// 团队 Key 的启用/停用只由 owner/admin 决定。
		if member.Role == TeamRoleMember && st == StatusAPIKeyActive {
			return nil, ErrTeamForbidden
		}
		in.Status = &st
		hasChange = true
	}
	if req.IPWhitelist != nil {
		in.IPWhitelist = req.IPWhitelist
		hasChange = true
	}
	if req.IPBlacklist != nil {
		in.IPBlacklist = req.IPBlacklist
		hasChange = true
	}
	if req.ConcurrencyLimit != nil {
		if *req.ConcurrencyLimit < 0 {
			return nil, teamInvalidInput("concurrency_limit must not be negative")
		}
		in.ConcurrencyLimit = req.ConcurrencyLimit
		hasChange = true
	}
	if req.Quota != nil {
		if *req.Quota < 0 || *req.Quota > TeamMaxMonetaryAmount {
			return nil, teamInvalidInput("quota is out of range")
		}
		in.Quota = req.Quota
		hasChange = true
	}
	if req.ExpiresAt != nil {
		in.ExpiresAt = req.ExpiresAt
		hasChange = true
	}
	if req.ResetQuota != nil && *req.ResetQuota {
		in.ResetQuota = true
		hasChange = true
	}
	if !hasChange {
		return nil, teamInvalidInput("no update fields provided")
	}
	return s.teamRepo.UpdateTeamAPIKeyAtomic(ctx, teamID, keyID, in)
}

// DeleteTeamAPIKey 删除团队 Key（软删 + 认证缓存失效）。
func (s *TeamService) DeleteTeamAPIKey(ctx context.Context, teamID, keyID, callerUserID int64) error {
	if err := s.ensureEnabled(ctx); err != nil {
		return err
	}
	if _, _, _, err := s.authorizeTeamAPIKeyTarget(ctx, teamID, callerUserID, keyID); err != nil {
		return err
	}
	return s.teamRepo.DeleteTeamAPIKeyAtomic(ctx, teamID, keyID)
}

// ensureTeamKeyRepo 确保持久层实现了团队 Key 方法（编译期契约的运行时兜底）。
func (s *TeamService) ensureTeamKeyRepo() error {
	if s == nil || s.teamRepo == nil {
		return ErrServiceUnavailable
	}
	if _, ok := s.teamRepo.(interface {
		ListTeamAPIKeys(context.Context, int64, *int64, pagination.PaginationParams, string) ([]APIKey, *pagination.PaginationResult, error)
	}); !ok {
		return errors.New("team repository does not support team api keys")
	}
	return nil
}
