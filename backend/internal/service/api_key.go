package service

import (
	"time"

	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ip"
)

// API Key status constants
const (
	StatusAPIKeyActive         = "active"
	StatusAPIKeyDisabled       = "disabled"
	StatusAPIKeyQuotaExhausted = "quota_exhausted"
	StatusAPIKeyExpired        = "expired"
)

// Rate limit window durations
const (
	RateLimitWindow5h = 5 * time.Hour
	RateLimitWindow1d = 24 * time.Hour
	RateLimitWindow7d = 7 * 24 * time.Hour
)

// IsWindowExpired returns true if the window starting at windowStart has exceeded the given duration.
// A nil windowStart is treated as expired — no initialized window means any accumulated usage is stale.
func IsWindowExpired(windowStart *time.Time, duration time.Duration) bool {
	return windowStart == nil || time.Since(*windowStart) >= duration
}

type APIKey struct {
	ID               int64
	UserID           int64
	Key              string
	Name             string
	GroupID          *int64
	RouteGroupIDs    []int64
	ModelAliases     []domain.APIKeyModelAlias
	RouteDecision    *CompositeRouteDecision `json:"-"`
	monitorV3Binding *channelMonitorV3KeyBinding
	Status           string
	IPWhitelist      []string
	IPBlacklist      []string
	// 预编译的 IP 规则，用于认证热路径避免重复 ParseIP/ParseCIDR。
	CompiledIPWhitelist *ip.CompiledIPRules `json:"-"`
	CompiledIPBlacklist *ip.CompiledIPRules `json:"-"`
	LastUsedAt          *time.Time
	LastUsedIP          *string
	CreatedAt           time.Time
	UpdatedAt           time.Time
	User                *User
	Group               *Group
	CurrentConcurrency  int
	ConcurrencyLimit    int
	WaitingCount        *int
	QueueStatsAvailable bool

	// Quota fields
	Quota     float64    // Quota limit in USD (0 = unlimited)
	QuotaUsed float64    // Used quota amount
	ExpiresAt *time.Time // Expiration time (nil = never expires)

	// Rate limit fields
	RateLimit5h   float64    // Rate limit in USD per 5h (0 = unlimited)
	RateLimit1d   float64    // Rate limit in USD per 1d (0 = unlimited)
	RateLimit7d   float64    // Rate limit in USD per 7d (0 = unlimited)
	Usage5h       float64    // Used amount in current 5h window
	Usage1d       float64    // Used amount in current 1d window
	Usage7d       float64    // Used amount in current 7d window
	Window5hStart *time.Time // Start of current 5h window
	Window1dStart *time.Time // Start of current 1d window
	Window7dStart *time.Time // Start of current 7d window

	// TeamID 团队归属（gc320：938 加列；nil = 个人 Key，行为不变）
	TeamID *int64
	// Team / TeamMember 团队 Key 的准入上下文（gc320 B1）。
	// 仅团队 Key（TeamID 非空）在认证与准入链上填充；个人 Key 恒为 nil，行为不变。
	// 认证缓存快照必须携带这两块，否则命中缓存时会退化成"看不到团队"，
	// 让团队余额/成员配额/团队预算的闸门静默失效。
	Team       *APIKeyTeamContext
	TeamMember *APIKeyTeamMemberContext
}

// APIKeyTeamContext 团队 Key 准入所需的团队主体快照（独立钱包 + 日/月预算窗口）。
type APIKeyTeamContext struct {
	ID                 int64
	Name               string
	Status             string
	OwnerUserID        int64
	Balance            float64
	DailyLimitUSD      *float64
	DailyUsageUSD      float64
	DailyWindowStart   *time.Time
	MonthlyLimitUSD    *float64
	MonthlyUsageUSD    float64
	MonthlyWindowStart *time.Time
}

// IsActive 团队存在且状态为 active。
func (t *APIKeyTeamContext) IsActive() bool {
	return t != nil && t.ID > 0 && t.Status == TeamStatusActive
}

// EffectiveDailyUsage 返回当前 24h 团队用量；窗口过期按 0 计。
func (t *APIKeyTeamContext) EffectiveDailyUsage() float64 {
	if t == nil || IsWindowExpired(t.DailyWindowStart, RateLimitWindow1d) {
		return 0
	}
	return t.DailyUsageUSD
}

// EffectiveMonthlyUsage 返回当前 30d 团队用量；窗口过期按 0 计。
func (t *APIKeyTeamContext) EffectiveMonthlyUsage() float64 {
	if t == nil || IsWindowExpired(t.MonthlyWindowStart, 30*24*time.Hour) {
		return 0
	}
	return t.MonthlyUsageUSD
}

// IsBudgetExhausted 团队日/月预算是否已打满（limit 为 nil 或 <=0 视为不限）。
func (t *APIKeyTeamContext) IsBudgetExhausted() bool {
	if t == nil {
		return false
	}
	if t.DailyLimitUSD != nil && *t.DailyLimitUSD > 0 && t.EffectiveDailyUsage() >= *t.DailyLimitUSD {
		return true
	}
	if t.MonthlyLimitUSD != nil && *t.MonthlyLimitUSD > 0 && t.EffectiveMonthlyUsage() >= *t.MonthlyLimitUSD {
		return true
	}
	return false
}

// APIKeyTeamMemberContext 团队 Key 创建者的成员快照。
type APIKeyTeamMemberContext struct {
	ID         int64
	Role       string
	Status     string
	QuotaLimit float64
	QuotaUsed  float64
}

// IsActive 成员存在且状态为 active（suspended/removed 均不放行）。
func (m *APIKeyTeamMemberContext) IsActive() bool {
	return m != nil && m.ID > 0 && m.Status == TeamMemberStatusActive
}

// IsQuotaExhausted 成员个人配额是否打满（quota_limit <= 0 视为不限）。
func (m *APIKeyTeamMemberContext) IsQuotaExhausted() bool {
	if m == nil || m.QuotaLimit <= 0 {
		return false
	}
	return m.QuotaUsed >= m.QuotaLimit
}

func (k *APIKey) IsActive() bool {
	return k.Status == StatusActive
}

// HasRateLimits returns true if any rate limit window is configured
func (k *APIKey) HasRateLimits() bool {
	return k.RateLimit5h > 0 || k.RateLimit1d > 0 || k.RateLimit7d > 0
}

// IsExpired checks if the API key has expired
func (k *APIKey) IsExpired() bool {
	if k.ExpiresAt == nil {
		return false
	}
	return time.Now().After(*k.ExpiresAt)
}

// IsQuotaExhausted checks if the API key quota is exhausted
func (k *APIKey) IsQuotaExhausted() bool {
	if k.Quota <= 0 {
		return false // unlimited
	}
	return k.QuotaUsed >= k.Quota
}

// GetQuotaRemaining returns remaining quota (-1 for unlimited)
func (k *APIKey) GetQuotaRemaining() float64 {
	if k.Quota <= 0 {
		return -1 // unlimited
	}
	remaining := k.Quota - k.QuotaUsed
	if remaining < 0 {
		return 0
	}
	return remaining
}

// GetDaysUntilExpiry returns days until expiry (-1 for never expires)
func (k *APIKey) GetDaysUntilExpiry() int {
	if k.ExpiresAt == nil {
		return -1 // never expires
	}
	duration := time.Until(*k.ExpiresAt)
	if duration < 0 {
		return 0
	}
	return int(duration.Hours() / 24)
}

// EffectiveUsage5h returns the 5h window usage, or 0 if the window has expired.
func (k *APIKey) EffectiveUsage5h() float64 {
	if IsWindowExpired(k.Window5hStart, RateLimitWindow5h) {
		return 0
	}
	return k.Usage5h
}

// EffectiveUsage1d returns the 1d window usage, or 0 if the window has expired.
func (k *APIKey) EffectiveUsage1d() float64 {
	if IsWindowExpired(k.Window1dStart, RateLimitWindow1d) {
		return 0
	}
	return k.Usage1d
}

// EffectiveUsage7d returns the 7d window usage, or 0 if the window has expired.
func (k *APIKey) EffectiveUsage7d() float64 {
	if IsWindowExpired(k.Window7dStart, RateLimitWindow7d) {
		return 0
	}
	return k.Usage7d
}

// APIKeyListFilters holds optional filtering parameters for listing API keys.
type APIKeyListFilters struct {
	Search  string
	Status  string
	GroupID *int64 // nil=不筛选, 0=无分组, >0=指定分组
}
