package service

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// UpMonRefreshChannel 是刷新器从存储层读取一个渠道所需的最小状态。
type UpMonRefreshChannel struct {
	BoundRemoteIDs      []int64
	IgnoreAnnouncements bool
	SubscriptionEnabled bool
	Config              UpMonChannelConfig
	Session             *UpMonSession
	Override            *UpMonOverrideSnapshot
	Generation          int64
	ChannelRevision     int64
	Enabled             bool
}

// UpMonRefreshStore 是刷新器对 up-store 的最小持久化接口。
// 实现必须保证：
//   - PersistRefresh 只在 expectedGeneration 与当前代次一致时应用（代次比较）；
//   - 分项独立合并（余额成功但倍率失败时只落余额，不触碰上次倍率）；
//   - 成功且空的个人覆盖（RatesOverrideFresh=true 且 Overrides 为空）才清空上次覆盖；
//     失败（RatesOverrideTrusted=false）时保留上次可信覆盖。
type UpMonRefreshStore interface {
	ListMonitorEnabledForRefresh(ctx context.Context) ([]UpMonRefreshChannel, error)
	ListDueForRefresh(ctx context.Context) ([]UpMonRefreshChannel, error)
	PersistRefresh(ctx context.Context, result *UpMonRefreshResult, expectedGeneration int64) (applied bool, storedGeneration int64, err error)
}

// UpMonLease 是单渠道刷新租约的最小接口（跨实例互斥由 up-store 提供 DB 实现，
// 单实例可用 NewUpMonMemoryLease）。
type UpMonLease interface {
	Acquire(ctx context.Context, channelID uint, owner string, ttl time.Duration) (int64, bool, error)
	Release(ctx context.Context, channelID uint, owner string) error
}

type upMonMemoryLease struct {
	mu      sync.Mutex
	holders map[uint]upMonLeaseEntry
	now     func() time.Time
}

type upMonLeaseEntry struct {
	owner   string
	expires time.Time
}

func NewUpMonMemoryLease() UpMonLease {
	return &upMonMemoryLease{holders: map[uint]upMonLeaseEntry{}, now: time.Now}
}

func (l *upMonMemoryLease) Acquire(_ context.Context, channelID uint, owner string, ttl time.Duration) (int64, bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if cur, ok := l.holders[channelID]; ok && cur.expires.After(now) {
		return 0, false, nil
	}
	l.holders[channelID] = upMonLeaseEntry{owner: owner, expires: now.Add(ttl)}
	// The in-memory lock has no persistent generation.
	return 0, true, nil
}

func (l *upMonMemoryLease) Release(_ context.Context, channelID uint, owner string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if cur, ok := l.holders[channelID]; ok && cur.owner == owner {
		delete(l.holders, channelID)
	}
	return nil
}

// UpMonRefreshResult 是一次渠道刷新的分项结果。各分项错误相互独立；
// 只有会话阶段（登录/刷新）失败会导致后续分项全部跳过并统一归入 login_failed。
type UpMonRefreshResult struct {
	KeyReferences []UpMonKeyReference
	KeyDebits     []*UpMonKeyDebit
	ChannelID     uint
	// ChannelType 便于日志与事件归类；不落凭据。
	ChannelType string
	// Generation is the lease generation until commit, then the committed generation.
	LeaseOwner      string `json:"-"`
	Generation      int64
	ChannelRevision int64
	AttemptedAt     time.Time

	// SessionStageFailed 表示登录/刷新阶段失败；SessionErrorKind/Message 给出分类。
	SessionStageFailed bool
	SessionErrorKind   UpMonErrorKind
	SessionError       string
	// SessionRefreshed 表示本次通过 refresh_token 续期成功（需落库新会话）。
	SessionRefreshed bool
	// Session 是更新后的会话（仅当会话阶段成功且发生变化时非 nil）。
	Session *UpMonSession
	// LoginFailed 聚合“登录阶段或刷新中鉴权失效”，供 N03 统一触发 login_failed 事件。
	LoginFailed bool

	Balance      *UpMonBalanceResult
	BalanceError string
	BalanceKind  UpMonErrorKind

	Costs      *UpMonCostResult
	CostsError string
	CostsKind  UpMonErrorKind

	Rates                *UpMonGroupRatesResult
	RatesError           string
	RatesKind            UpMonErrorKind
	RatesOverrideFresh   bool
	RatesOverrideTrusted bool
	RatesOverrideCleared bool

	Announcements      []UpMonAnnouncement
	AnnouncementsError string
	AnnouncementsKind  UpMonErrorKind

	Subscriptions      []UpMonSubscriptionUsage
	SubscriptionsError string
	SubscriptionsKind  UpMonErrorKind

	// Applied 由刷新器在 PersistRefresh 后填写。
	Applied          bool
	Merged           bool
	StoredGeneration int64
	PersistError     string
	// Canceled 表示本轮 ctx 已取消：分项结果不完整、未写库，
	// 调用方不得把它当成一次有效刷新快照。
	Canceled bool
}

// HasAnySuccess 判断本次是否至少有一个分项成功（用于最后成功时间）。
func (r *UpMonRefreshResult) HasAnySuccess() bool {
	if r == nil {
		return false
	}
	if r.Balance != nil && r.Balance.Balance != nil {
		return true
	}
	if r.Costs != nil && (r.Costs.TodayCost != nil || r.Costs.TotalCost != nil) {
		return true
	}
	if r.Rates != nil && len(r.Rates.Groups) > 0 {
		return true
	}
	if r.RatesError == "" && r.RatesKind == "" && r.Rates != nil {
		return true
	}
	if r.AnnouncementsError == "" && r.AnnouncementsKind == "" && r.Announcements != nil {
		return true
	}
	if r.SubscriptionsError == "" && r.SubscriptionsKind == "" && r.Subscriptions != nil {
		return true
	}
	return false
}

// UpMonRefreshService 统一承担手动单渠道、手动全量与周期刷新（K06/K07）。
type UpMonRefreshService struct {
	Store UpMonRefreshStore
	Lease UpMonLease
	// ConnectorFor 允许测试替换；为空时用 UpMonConnectorFor。
	ConnectorFor func(UpMonChannelType) (UpMonConnector, error)
	// Concurrency 限制 RefreshAll 的渠道并发数；<=0 时取 4。
	Concurrency int
	// ComponentConcurrency 限制单渠道内分项并发数；<=0 时取 4。
	ComponentConcurrency int
	// LeaseTTL 单渠道租约时长；<=0 时取 2 分钟。
	LeaseTTL time.Duration
	// Owner 标识本实例（多实例通过它区分租约持有者）。
	Owner string
	Now   func() time.Time
	// Results is the single post-commit attachment point for refresh results.
	// Every path that persists a refresh (manual single channel, manual cycle,
	// periodic cycle) must go through it so notification is emitted exactly
	// once per adopted result and never for canceled/superseded ones.
	Results *UpMonRefreshResultsHook
}

func (s *UpMonRefreshService) now() time.Time {
	if s != nil && s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *UpMonRefreshService) connectorFor(t UpMonChannelType) (UpMonConnector, error) {
	if s != nil && s.ConnectorFor != nil {
		return s.ConnectorFor(t)
	}
	return UpMonConnectorFor(t)
}

func (s *UpMonRefreshService) owner() string {
	if s != nil && strings.TrimSpace(s.Owner) != "" {
		return s.Owner
	}
	return "upmon-refresh"
}

func (s *UpMonRefreshService) leaseTTL() time.Duration {
	if s != nil && s.LeaseTTL > 0 {
		return s.LeaseTTL
	}
	return 2 * time.Minute
}

func (s *UpMonRefreshService) lease() UpMonLease {
	if s != nil && s.Lease != nil {
		return s.Lease
	}
	return defaultUpMonLease
}

var defaultUpMonLease = NewUpMonMemoryLease()

// RefreshChannel 刷新单个渠道；若租约已被另一刷新持有则返回 (nil, false, nil)，
// 表示“已有刷新合并”，绝不并发写同一渠道。
func (s *UpMonRefreshService) RefreshChannel(ctx context.Context, channelID uint) (*UpMonRefreshResult, bool, error) {
	if s == nil || s.Store == nil {
		return nil, false, newUpMonError(UpMonErrUnavailable, 0, "refresh service store is not configured")
	}
	// 重新读取渠道状态（不复用调用方传入的快照）。
	channels, err := s.Store.ListMonitorEnabledForRefresh(ctx)
	if err != nil {
		return nil, false, err
	}
	var target *UpMonRefreshChannel
	for i := range channels {
		if channels[i].Config.ID == channelID {
			c := channels[i]
			target = &c
			break
		}
	}
	if target == nil {
		return nil, false, newUpMonError(UpMonErrNotFound, 0, "channel not found or monitor disabled")
	}
	if !target.Enabled {
		return nil, false, nil
	}

	return s.refreshChannelState(ctx, target)
}

func (s *UpMonRefreshService) refreshWithLease(ctx context.Context, target *UpMonRefreshChannel, owner string) (*UpMonRefreshResult, bool, error) {
	defer func() {
		_ = s.lease().Release(context.WithoutCancel(ctx), target.Config.ID, owner)
	}()
	result := s.collect(ctx, target)
	result.LeaseOwner = owner
	if ctxErr := ctx.Err(); ctxErr != nil {
		// 已取消的轮次不写库、也不作为一次有效刷新上报：
		// 避免把半取消的分项当成新快照覆盖上次可信值。
		result.Canceled = true
		result.Applied = false
		result.PersistError = "refresh canceled; result not persisted: " + ctxErr.Error()
		return result, false, nil
	}
	result.Applied, result.StoredGeneration, _ = s.persist(ctx, result, target.Generation)
	if result.Applied {
		result.Generation = result.StoredGeneration
	}
	// Post-commit notification: exactly one attachment point shared by the
	// manual single-channel, manual cycle and periodic cycle paths.
	s.deliverResults(ctx, []*UpMonRefreshResult{result})
	return result, true, nil
}

// deliverResults forwards adopted results to the configured post-commit hook.
// It never mutates the result and never turns a notification problem into a
// refresh failure: a reporting sink that is down must not make the monitor look
// broken, and the refresh itself is already persisted. The error is logged so
// an operator can see that the outbox accepted nothing and the deliverable
// identity stays retryable in the hook.
func (s *UpMonRefreshService) deliverResults(ctx context.Context, results []*UpMonRefreshResult) {
	if s == nil || s.Results == nil {
		return
	}
	func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				slog.Warn("upstream_monitor_refresh_notify_panic", "panic", fmt.Sprint(recovered))
			}
		}()
		if _, err := s.Results.Deliver(ctx, results); err != nil {
			slog.Warn("upstream_monitor_refresh_notify_failed", "err", upMonSanitizeMessage(err.Error()))
		}
	}()
}

func (s *UpMonRefreshService) persist(ctx context.Context, result *UpMonRefreshResult, expected int64) (bool, int64, error) {
	applied, stored, err := s.Store.PersistRefresh(ctx, result, expected)
	if err != nil {
		result.PersistError = "refresh persistence failed"
		slog.Warn("upstream_monitor_refresh_persist_failed",
			"channel_id", result.ChannelID, "err", upMonSanitizeMessage(err.Error()))
	}
	return applied, stored, err
}

// RefreshAll 并发刷新所有启用渠道（有界并发）；单渠道失败不影响其他。
// 信号量获取与分项 goroutine 均响应 ctx.Done()，取消后不再发起新的渠道/分项。
func (s *UpMonRefreshService) RefreshAll(ctx context.Context) ([]*UpMonRefreshResult, error) {
	return s.refreshAll(ctx, false)
}

func (s *UpMonRefreshService) refreshAll(ctx context.Context, dueOnly bool) ([]*UpMonRefreshResult, error) {
	if s == nil || s.Store == nil {
		return nil, newUpMonError(UpMonErrUnavailable, 0, "refresh service store is not configured")
	}
	list := s.Store.ListMonitorEnabledForRefresh
	if dueOnly {
		list = s.Store.ListDueForRefresh
	}
	channels, err := list(ctx)
	if err != nil {
		return nil, err
	}
	enabled := make([]UpMonRefreshChannel, 0, len(channels))
	for _, ch := range channels {
		if ch.Enabled {
			enabled = append(enabled, ch)
		}
	}
	concurrency := s.Concurrency
	if concurrency <= 0 {
		concurrency = 4
	}
	results := make([]*UpMonRefreshResult, len(enabled))
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
loop:
	for i := range enabled {
		ch := enabled[i]
		wg.Add(1)
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Done()
			break loop
		}
		go func(idx int, ch UpMonRefreshChannel) {
			defer wg.Done()
			defer func() { <-sem }()
			if ctx.Err() != nil {
				return
			}
			chCopy := ch
			res, ok, err := s.refreshChannelState(ctx, &chCopy)
			if err != nil {
				slog.Warn("upstream_monitor_refresh_channel_failed",
					"channel_id", ch.Config.ID, "err", upMonSanitizeMessage(err.Error()))
				results[idx] = &UpMonRefreshResult{ChannelID: ch.Config.ID, PersistError: "refresh lease unavailable"}
			} else if ok {
				results[idx] = res
			} else if res == nil && ctx.Err() == nil {
				results[idx] = &UpMonRefreshResult{ChannelID: ch.Config.ID, Merged: true}
			}
		}(i, ch)
	}
	wg.Wait()
	out := make([]*UpMonRefreshResult, 0, len(results))
	for _, r := range results {
		if r != nil {
			out = append(out, r)
		}
	}
	// The per-channel delivery above already ran for each persisted result;
	// the hook de-duplicates on the result identity, so the cycle does not need
	// a second pass and a caller-invoked pass stays a single delivery.
	return out, nil
}

// refreshChannelState 对已读取的渠道状态加租约并执行采集。
// 返回 (result, merged, err)：merged=false 表示这次没有产生新的有效快照
// （租约被他人持有而合并，或本轮被取消 —— 后者 result 非 nil 且 Canceled=true）。
func (s *UpMonRefreshService) refreshChannelState(ctx context.Context, target *UpMonRefreshChannel) (*UpMonRefreshResult, bool, error) {
	// A slow request may outlive its lease. Its release must never clear a
	// newer lease acquired by the same process.
	owner := s.owner() + ":" + uuid.NewString()
	generation, acquired, err := s.lease().Acquire(ctx, target.Config.ID, owner, s.leaseTTL())
	if err != nil {
		return nil, false, err
	}
	if !acquired {
		// 已有刷新在跑：合并，不重复触发。
		return nil, false, nil
	}
	if generation > 0 {
		target.Generation = generation
	}
	return s.refreshWithLease(ctx, target, owner)
}

// collect 执行一次完整的分项采集：会话阶段 → 并发分项独立采集。
func (s *UpMonRefreshService) collect(ctx context.Context, target *UpMonRefreshChannel) *UpMonRefreshResult {
	cfg := target.Config
	result := &UpMonRefreshResult{
		ChannelID:       cfg.ID,
		ChannelType:     string(cfg.Type),
		Generation:      target.Generation,
		ChannelRevision: target.ChannelRevision,
		AttemptedAt:     s.now(),
	}
	if strings.TrimSpace(cfg.Timezone) == "" {
		cfg.Timezone = "UTC"
	}
	cfg.BusinessDay = result.AttemptedAt.In(upMonLocation(cfg.Timezone)).Format("2006-01-02")
	cfg.Now = func() time.Time { return result.AttemptedAt }
	conn, err := s.connectorFor(cfg.Type)
	if err != nil {
		result.SessionStageFailed = true
		result.SessionErrorKind = UpMonErrorKindOf(err)
		result.SessionError = upMonPublicError(err)
		return result
	}

	session, sessionErr := s.ensureSession(ctx, conn, &cfg, target.Session)
	if sessionErr != nil {
		result.SessionStageFailed = true
		result.LoginFailed = UpMonIsLoginFailure(sessionErr)
		result.SessionErrorKind = UpMonErrorKindOf(sessionErr)
		result.SessionError = upMonPublicError(sessionErr)
		return result
	}
	if session != nil && target.Session != nil && (session.AccessToken != target.Session.AccessToken || session.RefreshToken != target.Session.RefreshToken || session.Cookie != target.Session.Cookie || session.UserID != target.Session.UserID) {
		result.SessionRefreshed = true
		result.Session = session
	}

	compConc := s.ComponentConcurrency
	if compConc <= 0 {
		compConc = 4
	}
	type component func()
	components := []component{
		func() {
			reader, ok := conn.(upMonKeyReader)
			if !ok {
				return
			}
			// Optional read capability: a failed enumeration keeps prior references.
			refs, err := reader.listKeyReferences(ctx, &cfg, session)
			if err != nil {
				return
			}
			result.KeyReferences = refs
			day := cfg.BusinessDay
			for _, remoteID := range target.BoundRemoteIDs {
				if ctx.Err() != nil {
					return
				}
				debit, err := conn.GetKeyDebit(ctx, &cfg, session, remoteID, day, day, cfg.Timezone)
				if err != nil || debit == nil || debit.Amount == nil || debit.RemoteKeyID != remoteID || debit.Scope != UpMonKeyScopeRange || strings.TrimSpace(debit.Currency) == "" || debit.StartDate != day || debit.EndDate != day || debit.Timezone != cfg.Timezone {
					continue
				}
				result.KeyDebits = append(result.KeyDebits, debit)
			}
		},
		func() {
			b, e := conn.GetBalance(ctx, &cfg, session)
			if e != nil {
				result.BalanceError = upMonPublicError(e)
				result.BalanceKind = UpMonErrorKindOf(e)
				return
			}
			result.Balance = b
		},
		func() {
			c, e := conn.GetCosts(ctx, &cfg, session)
			if e != nil {
				result.CostsError = upMonPublicError(e)
				result.CostsKind = UpMonErrorKindOf(e)
				return
			}
			result.Costs = c
		},
		func() {
			r, e := conn.GetGroupRates(ctx, &cfg, session, target.Override)
			if e != nil {
				result.RatesError = upMonPublicError(e)
				result.RatesKind = UpMonErrorKindOf(e)
				// 失败时不得覆盖上次可信覆盖：保留状态由存储层沿用 target.Override。
				result.RatesOverrideTrusted = false
				return
			}
			result.Rates = r
			switch r.OverrideState {
			case UpMonOverrideFresh, UpMonOverrideFreshEmpty:
				result.RatesOverrideTrusted = true
				result.RatesOverrideFresh = true
				if r.OverrideState == UpMonOverrideFreshEmpty {
					result.RatesOverrideCleared = true
				}
			default:
				// retained_after_failure / unknown_no_prior：保留上次可信，不写新覆盖，
				// 但必须按真实错误类别（network/rate_limited/5xx/…）上报，不得一律标 5xx。
				result.RatesOverrideTrusted = false
				result.RatesError = upMonSanitizeMessage(r.OverrideError)
				result.RatesKind = r.OverrideKind
				if result.RatesKind == "" {
					result.RatesKind = UpMonErrUnknown
				}
			}
		},
		func() {
			if target.IgnoreAnnouncements {
				return
			}
			a, e := conn.GetAnnouncements(ctx, &cfg, session)
			if e != nil {
				result.AnnouncementsError = upMonPublicError(e)
				result.AnnouncementsKind = UpMonErrorKindOf(e)
				return
			}
			if a == nil {
				a = []UpMonAnnouncement{}
			}
			result.Announcements = a
		},
		func() {
			if !target.SubscriptionEnabled {
				return
			}
			subs, e := conn.GetSubscriptionUsage(ctx, &cfg, session)
			if e != nil {
				result.SubscriptionsError = upMonPublicError(e)
				result.SubscriptionsKind = UpMonErrorKindOf(e)
				return
			}
			if subs == nil {
				subs = []UpMonSubscriptionUsage{}
			}
			result.Subscriptions = subs
		},
	}
	sem := make(chan struct{}, compConc)
	var wg sync.WaitGroup
compLoop:
	for _, fn := range components {
		wg.Add(1)
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Done()
			break compLoop
		}
		go func(run component) {
			defer wg.Done()
			defer func() { <-sem }()
			run()
		}(fn)
	}
	wg.Wait()
	for _, kind := range []UpMonErrorKind{result.BalanceKind, result.CostsKind, result.RatesKind, result.AnnouncementsKind, result.SubscriptionsKind} {
		if UpMonIsLoginFailure(&UpMonError{Kind: kind}) {
			result.LoginFailed = true
			result.SessionErrorKind = kind
			result.SessionError = string(kind)
			break
		}
	}
	return result
}

// ensureSession 检查给定会话；过期则刷新；刷新鉴权失效或缺失会话时回退密码登录。
// 所有失败均带 UpMonErrorKind；登录/2FA/验证码/会话失效统一可被 UpMonIsLoginFailure 识别。
func (s *UpMonRefreshService) ensureSession(ctx context.Context, conn UpMonConnector, cfg *UpMonChannelConfig, existing *UpMonSession) (*UpMonSession, error) {
	now := cfg.now()
	if existing != nil && strings.TrimSpace(existing.AccessToken) != "" {
		if existing.ExpiresAt.After(now) {
			// 先校验一次，发现失效再刷新/登录。
			if err := conn.CheckAuth(ctx, cfg, existing); err == nil {
				return existing, nil
			} else if !UpMonIsLoginFailure(err) && UpMonErrorKindOf(err) != UpMonErrNetwork && UpMonErrorKindOf(err) != UpMonErrRateLimited && UpMonErrorKindOf(err) != UpMonErrUpstream5xx {
				// 非鉴权类错误（如 404 端点）不在会话阶段处理，交由分项各自报错。
				return existing, nil
			}
			return s.refreshOrLogin(ctx, conn, cfg, existing)
		}
		// 已过期仍可尝试 refresh_token
		if strings.TrimSpace(existing.RefreshToken) != "" {
			return s.refreshOrLogin(ctx, conn, cfg, existing)
		}
	}
	if existing != nil && strings.TrimSpace(existing.AccessToken) == "" && strings.TrimSpace(existing.Cookie) != "" && existing.ExpiresAt.After(now) {
		// 老版本 NewAPI Cookie 会话
		if err := conn.CheckAuth(ctx, cfg, existing); err == nil {
			return existing, nil
		}
	}
	return s.login(ctx, conn, cfg)
}

func (s *UpMonRefreshService) refreshOrLogin(ctx context.Context, conn UpMonConnector, cfg *UpMonChannelConfig, existing *UpMonSession) (*UpMonSession, error) {
	refreshed, err := conn.RefreshSession(ctx, cfg, existing)
	if err == nil {
		return refreshed, nil
	}
	kind := UpMonErrorKindOf(err)
	// 刷新阶段鉴权失效、refresh_token 缺失/过期 → 回退密码登录；
	// 网络/限流/5xx 不盲目重登（保护上游会话配额），原样上报。
	if kind == UpMonErrSessionInvalid || kind == UpMonErrForbidden || UpMonIsLoginFailure(err) {
		session, loginErr := s.login(ctx, conn, cfg)
		if loginErr != nil {
			return nil, loginErr
		}
		return session, nil
	}
	// 明确登录失败类（2FA/验证码）也归登录失败事件
	return nil, err
}

func (s *UpMonRefreshService) login(ctx context.Context, conn UpMonConnector, cfg *UpMonChannelConfig) (*UpMonSession, error) {
	session, err := conn.Login(ctx, cfg)
	if err != nil {
		kind := UpMonErrorKindOf(err)
		if !UpMonIsLoginFailure(err) && kind != UpMonErrNetwork && kind != UpMonErrRateLimited && kind != UpMonErrUpstream5xx {
			return nil, newUpMonError(UpMonErrLoginFailed, UpMonErrorOf(err).Status, err.Error())
		}
		return nil, err
	}
	if session == nil || strings.TrimSpace(session.AccessToken) == "" && strings.TrimSpace(session.Cookie) == "" {
		return nil, newUpMonError(UpMonErrLoginFailed, 0, "login returned empty session")
	}
	return session, nil
}

// UpMonRefreshResultJSON 输出脱敏 JSON（不含会话凭据），用于日志与交接回读。
func (r *UpMonRefreshResult) UpMonRefreshResultJSON() (string, error) {
	type safe struct {
		ChannelID        uint                `json:"channel_id"`
		ChannelType      string              `json:"channel_type"`
		Generation       int64               `json:"generation"`
		AttemptedAt      time.Time           `json:"attempted_at"`
		LoginFailed      bool                `json:"login_failed"`
		SessionErrorKind UpMonErrorKind      `json:"session_error_kind,omitempty"`
		SessionError     string              `json:"session_error,omitempty"`
		Balance          *UpMonBalanceResult `json:"balance,omitempty"`
		BalanceKind      UpMonErrorKind      `json:"balance_kind,omitempty"`
		BalanceError     string              `json:"balance_error,omitempty"`
		Costs            *UpMonCostResult    `json:"costs,omitempty"`
		CostsKind        UpMonErrorKind      `json:"costs_kind,omitempty"`
		CostsError       string              `json:"costs_error,omitempty"`
		OverrideState    UpMonOverrideState  `json:"override_state,omitempty"`
		RatesError       string              `json:"rates_error,omitempty"`
		RatesKind        UpMonErrorKind      `json:"rates_kind,omitempty"`
		AnnouncementsN   *int                `json:"announcements_count,omitempty"`
		SubscriptionsN   *int                `json:"subscriptions_count,omitempty"`
		Applied          bool                `json:"applied"`
		StoredGeneration int64               `json:"stored_generation"`
	}
	out := safe{
		ChannelID:        r.ChannelID,
		ChannelType:      r.ChannelType,
		Generation:       r.Generation,
		AttemptedAt:      r.AttemptedAt,
		LoginFailed:      r.LoginFailed,
		SessionErrorKind: r.SessionErrorKind,
		SessionError:     r.SessionError,
		Balance:          r.Balance,
		BalanceKind:      r.BalanceKind,
		BalanceError:     r.BalanceError,
		Costs:            r.Costs,
		CostsKind:        r.CostsKind,
		CostsError:       r.CostsError,
		RatesError:       r.RatesError,
		RatesKind:        r.RatesKind,
		Applied:          r.Applied,
		StoredGeneration: r.StoredGeneration,
	}
	if r.Rates != nil {
		out.OverrideState = r.Rates.OverrideState
	}
	if r.Announcements != nil {
		n := len(r.Announcements)
		out.AnnouncementsN = &n
	}
	if r.Subscriptions != nil {
		n := len(r.Subscriptions)
		out.SubscriptionsN = &n
	}
	b, err := json.Marshal(out)
	return string(b), err
}

// Keep every rate for billing and binding. This optional set scopes the channel
// display and price notifications to groups used by the provider's keys.
func (r *UpMonRefreshResult) KeyGroupSet() map[string]bool {
	if r.KeyReferences == nil {
		return nil
	}
	keys := make(map[string]bool)
	for _, ref := range r.KeyReferences {
		if ref.GroupKey != "" {
			keys[ref.GroupKey] = true
		}
	}
	return keys
}
