package service

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

// UpMonRefreshChannel 是刷新器从存储层读取一个渠道所需的最小状态。
type UpMonRefreshChannel struct {
	DayChecks           []UpMonDayCheck `json:"-"`
	BoundRemoteIDs      []int64
	AttemptedAt         time.Time // The instant used to select the channel's business day and bound keys.
	IgnoreAnnouncements bool
	SubscriptionEnabled bool
	Config              UpMonChannelConfig
	CredentialState     string
	AutoRefreshPaused   bool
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
	LoadRefreshChannel(ctx context.Context, channelID uint, dueOnly bool) (*UpMonRefreshChannel, error)
	PersistRefresh(ctx context.Context, result *UpMonRefreshResult, expectedGeneration int64) (applied bool, storedGeneration int64, err error)
}

type upMonRefreshStoreAt interface {
	LoadRefreshChannelAt(ctx context.Context, channelID uint, dueOnly bool, attemptedAt time.Time) (*UpMonRefreshChannel, error)
}

// UpMonCredentialRotator keeps the configuration and lease current while an
// explicitly supplied token is exchanged and its replacement is stored.
type UpMonCredentialRotator interface {
	RotateRefreshCredential(ctx context.Context, channel *UpMonRefreshChannel, owner string, rotate func(context.Context) (*UpMonSession, error)) (*UpMonSession, error)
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
	DayCheckIDs   []int64            `json:"-"`
	ClosedDebits  []UpMonClosedDebit `json:"-"`
	KeyReferences []UpMonKeyReference
	KeyDebits     []*UpMonKeyDebit // Daily amounts on the same basis as Costs.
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
	// SessionVerified allows a notification to close an existing login fault cycle.
	SessionVerified bool `json:"-"`
	// SessionRefreshed marks a newly authenticated password-mode session.
	SessionRefreshed bool
	// Session may be reused for password-mode polling in this process.
	Session *UpMonSession `json:"-"`
	// Used only in the post-commit notification hook and cleared before returning the result.
	notifySecrets []string
	// LoginFailed 表示登录失败或账号接口确认会话失效，供通知使用。
	LoginFailed bool

	Balance      *UpMonBalanceResult
	BalanceError string
	BalanceKind  UpMonErrorKind

	Costs          *UpMonCostResult
	CostsError     string
	CostsKind      UpMonErrorKind
	TodayCostError string
	TotalCostError string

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
	TimedOut         bool
	// Canceled 表示本轮 ctx 已取消：分项结果不完整、未写库，
	// 调用方不得把它当成一次有效刷新快照。
	Canceled bool
}

// HasAnySuccess 判断本次是否至少有一个分项成功（用于最后成功时间）。
func (r *UpMonRefreshResult) HasAnySuccess() bool {
	if r == nil {
		return false
	}
	if r.Balance != nil && r.Balance.Balance != nil && r.BalanceError == "" {
		return true
	}
	if r.Costs != nil && r.CostsError == "" && (r.Costs.TodayCost != nil || r.Costs.TotalCost != nil) {
		return true
	}
	if r.RatesError == "" && r.RatesKind == "" && r.Rates != nil && r.Rates.Groups != nil {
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

// BlocksAutomaticRefresh marks errors that require an operator to intervene.
// Retrying a password cannot satisfy the provider's login challenge.
func (r *UpMonRefreshResult) BlocksAutomaticRefresh() bool {
	if !r.SessionStageFailed {
		return false
	}
	switch r.SessionErrorKind {
	case UpMonErrCaptchaRequired, UpMonErrTwoFactorRequired, UpMonErrSessionLimit:
		return true
	}
	return r.SessionError == "upstream credential_missing" || r.SessionError == "upstream credential_needs_reauth"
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

	sessionMu     sync.Mutex
	sessions      map[uint]upMonCachedSession
	nextSessionGC time.Time
}

type upMonCachedSession struct {
	revision int64
	session  UpMonSession
	until    time.Time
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

// RefreshChannel refreshes one eligible channel. An existing lease produces
// a merged outcome as the competing refresh already owns the channel.
func (s *UpMonRefreshService) RefreshChannel(ctx context.Context, channelID uint) (*UpMonRefreshResult, bool, error) {
	if s == nil || s.Store == nil {
		return nil, false, newUpMonError(UpMonErrUnavailable, 0, "refresh service store is not configured")
	}
	return s.refreshChannelState(ctx, channelID, false)
}

func (s *UpMonRefreshService) refreshWithLease(ctx context.Context, target *UpMonRefreshChannel, owner string) (*UpMonRefreshResult, bool, error) {
	// Leave time in the lease for recording the attempt, even if an upstream
	// request or the bound-key batch reaches its deadline.
	collectCtx, cancel := context.WithTimeout(ctx, s.leaseTTL()*3/4)
	result := s.collect(collectCtx, target, owner)
	defer func() { result.notifySecrets = nil }()
	result.TimedOut = ctx.Err() == nil && collectCtx.Err() == context.DeadlineExceeded
	cancel()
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
		if result.SessionRefreshed || result.LoginFailed {
			s.rememberSession(target, result.AttemptedAt, result.Session, result.LoginFailed)
		}
	} else if result.PersistError == "" {
		result.PersistError = "refresh result superseded"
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
	listCtx, cancel := context.WithTimeout(ctx, s.leaseTTL()/4)
	channels, err := list(listCtx)
	cancel()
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
		go func(idx int, channelID uint) {
			defer wg.Done()
			defer func() { <-sem }()
			if ctx.Err() != nil {
				return
			}
			res, _, err := s.refreshChannelState(ctx, channelID, dueOnly)
			if err != nil && ctx.Err() == nil {
				slog.Warn("upstream_monitor_refresh_channel_failed", "channel_id", channelID, "err", upMonPublicError(err))
				results[idx] = &UpMonRefreshResult{ChannelID: channelID, PersistError: "refresh state unavailable"}
			} else if res != nil && !res.Canceled {
				results[idx] = res
			}
		}(i, ch.Config.ID)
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

// Load the current channel after acquisition. The due list can predate a
// refresh or a configuration update committed on another replica.
func (s *UpMonRefreshService) refreshChannelState(ctx context.Context, channelID uint, dueOnly bool) (*UpMonRefreshResult, bool, error) {
	leaseCtx, cancel := context.WithTimeout(ctx, s.leaseTTL())
	defer cancel()
	owner, generation, release, err := s.acquireChannelLease(leaseCtx, channelID)
	if err != nil {
		return nil, false, err
	}
	if release == nil {
		return &UpMonRefreshResult{ChannelID: channelID, Merged: true}, false, nil
	}
	defer release()
	attemptedAt := s.now()
	var target *UpMonRefreshChannel
	if store, ok := s.Store.(upMonRefreshStoreAt); ok {
		target, err = store.LoadRefreshChannelAt(leaseCtx, channelID, dueOnly, attemptedAt)
	} else {
		target, err = s.Store.LoadRefreshChannel(leaseCtx, channelID, dueOnly)
	}
	if err != nil || target == nil || !target.Enabled {
		return nil, false, err
	}
	if generation > 0 {
		target.Generation = generation
	}
	target.AttemptedAt = attemptedAt
	return s.refreshWithLease(leaseCtx, target, owner)
}

func (s *UpMonRefreshService) acquireChannelLease(ctx context.Context, channelID uint) (string, int64, func(), error) {
	// A slow request may outlive its lease. Its release must never clear a
	// newer lease acquired by the same process.
	owner := s.owner() + ":" + uuid.NewString()
	lease := s.lease()
	generation, acquired, err := lease.Acquire(ctx, channelID, owner, s.leaseTTL())
	if err != nil || !acquired {
		return "", 0, nil, err
	}
	return owner, generation, func() {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		if err := lease.Release(releaseCtx, channelID, owner); err != nil {
			slog.Warn("upstream_monitor_refresh_release_failed", "channel_id", channelID)
		}
	}, nil
}

// collect 执行一次完整的分项采集：会话阶段 → 并发分项独立采集。
func (s *UpMonRefreshService) collect(ctx context.Context, target *UpMonRefreshChannel, owner string) *UpMonRefreshResult {
	ctx = withUpMonReads(ctx)
	cfg := target.Config
	attemptedAt := target.AttemptedAt
	if attemptedAt.IsZero() {
		attemptedAt = s.now()
	}
	result := &UpMonRefreshResult{
		ChannelID:       cfg.ID,
		ChannelType:     string(cfg.Type),
		LeaseOwner:      owner,
		Generation:      target.Generation,
		ChannelRevision: target.ChannelRevision,
		AttemptedAt:     attemptedAt,
		notifySecrets:   []string{cfg.Password, cfg.TurnstileToken},
	}
	for _, check := range target.DayChecks {
		result.DayCheckIDs = append(result.DayCheckIDs, check.ID)
	}
	tz, loc := UpMonChannelBusinessTimezone(cfg.Timezone)
	cfg.Timezone = tz
	cfg.BusinessDay = result.AttemptedAt.In(loc).Format("2006-01-02")
	cfg.Now = func() time.Time { return result.AttemptedAt }
	conn, err := s.connectorFor(cfg.Type)
	if err != nil {
		result.SessionStageFailed = true
		result.SessionErrorKind = UpMonErrorKindOf(err)
		result.SessionError = upMonPublicError(err)
		return result
	}

	if cfg.CredentialMode == "token" {
		if provided, err := cfg.providedTokenSession(); err == nil {
			result.notifySecrets = append(result.notifySecrets, upMonNotifySessionSecrets(provided)...)
		}
	}
	session, refreshed, verified, sessionErr := s.refreshSession(ctx, conn, &cfg, target, owner)
	if sessionErr != nil {
		result.SessionStageFailed = true
		result.LoginFailed = UpMonIsLoginFailure(sessionErr)
		result.SessionErrorKind = UpMonErrorKindOf(sessionErr)
		result.SessionError = upMonPublicError(sessionErr)
		if result.LoginFailed && cfg.Password == "" {
			switch target.CredentialState {
			case "missing":
				result.SessionError = "upstream credential_missing"
			case "needs_reauth":
				result.SessionError = "upstream credential_needs_reauth"
			}
		}
		return result
	}
	result.SessionVerified = verified
	result.notifySecrets = append(result.notifySecrets, upMonNotifySessionSecrets(session)...)
	if cfg.CredentialMode != "token" {
		result.SessionRefreshed = refreshed
		result.Session = session
	}

	compConc := s.ComponentConcurrency
	if compConc <= 0 {
		compConc = 4
	}
	var keyKind UpMonErrorKind
	type component func()
	components := []component{
		func() {
			reader, ok := conn.(upMonKeyReader)
			if !ok {
				return
			}
			// Optional read capability: a failed enumeration keeps prior references.
			refs, err := reader.listKeyReferences(ctx, &cfg, session)
			if err == nil {
				result.KeyReferences = refs
			} else if cfg.Type == UpMonTypeNewAPI || upMonKeyReadStopsBatch(UpMonErrorKindOf(err)) {
				keyKind = UpMonErrorKindOf(err)
				return
			}
			day := cfg.BusinessDay
			var multiplier *decimal.Decimal
			if len(target.BoundRemoteIDs) == 0 {
				return
			}
			if cfg.Type == UpMonTypeSub2API {
				multiplier = upMonSub2CostMultiplier(ctx, &cfg, session)
			} else if _, ok := conn.(*upMonNewAPIConnector); ok {
				// Key debits cannot be persisted when the shared status read fails.
				if _, err := upMonNewAPIFetchStatus(ctx, upMonHTTPClient(&cfg), cfg.siteURL()); err != nil {
					keyKind = err.Kind
					return
				}
			}
			for _, remoteID := range target.BoundRemoteIDs {
				if ctx.Err() != nil {
					return
				}
				debit, err := conn.GetKeyDebit(ctx, &cfg, session, remoteID, day, day, cfg.Timezone)
				if kind := UpMonErrorKindOf(err); upMonKeyReadStopsBatch(kind) {
					keyKind = kind
					return
				}
				if err != nil || !debit.matchesDay(remoteID, day, cfg.Timezone) {
					continue
				}
				if cfg.Type == UpMonTypeSub2API {
					amount := debit.AmountDecimal
					if amount == nil {
						value := decimal.NewFromFloat(*debit.Amount)
						amount = &value
					}
					normalized := *debit
					normalized.Unverified = multiplier == nil
					if normalized.Unverified {
						normalized.Currency = "quota"
					} else {
						normalized.Conversion = &UpMonCostConversion{Multiplier: *multiplier, Mode: upMonNormalizeRechargeMultiplierMode(cfg.RechargeMultiplierMode)}
					}
					normalized.AmountDecimal = normalized.Conversion.Normalize(amount)
					var conversionErr *UpMonError
					normalized.Amount, conversionErr = upMonSub2CostFloat(normalized.AmountDecimal, nil)
					if conversionErr != nil {
						continue
					}
					debit = &normalized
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
			if b == nil || !upMonValidAmount(b.Balance) {
				kind := UpMonErrMissingField
				var reason string
				if b != nil {
					kind = upMonAmountErrorKind(b.Balance, b.Kind)
					reason = b.Reason
				}
				result.BalanceKind = kind
				result.BalanceError = upMonAmountErrorMessage(kind, reason)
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
			if c == nil {
				result.CostsKind = UpMonErrMissingField
				result.CostsError = upMonPublicError(&UpMonError{Kind: UpMonErrMissingField})
				return
			}
			copy := *c
			if !upMonValidAmount(copy.TodayCost) {
				copy.TodayKind = upMonAmountErrorKind(copy.TodayCost, copy.TodayKind)
				result.TodayCostError = upMonAmountErrorMessage(copy.TodayKind, copy.TodayReason)
				copy.TodayReason = result.TodayCostError
				copy.TodayCost = nil
				copy.TodayCostDecimal = nil
			}
			if !upMonValidAmount(copy.TotalCost) {
				copy.TotalKind = upMonAmountErrorKind(copy.TotalCost, copy.TotalKind)
				result.TotalCostError = upMonAmountErrorMessage(copy.TotalKind, copy.TotalReason)
				copy.TotalReason = result.TotalCostError
				copy.TotalCost = nil
				copy.TotalCostDecimal = nil
			}
			result.Costs = &copy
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
			if r == nil {
				result.RatesKind = UpMonErrMissingField
				result.RatesError = upMonPublicError(&UpMonError{Kind: UpMonErrMissingField})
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
				if result.RatesError == "" {
					result.RatesError = upMonPublicError(&UpMonError{Kind: result.RatesKind})
				}
			}
		},
		func() {
			if target.IgnoreAnnouncements {
				return
			}
			a, e := conn.GetAnnouncements(ctx, &cfg, session)
			if e != nil {
				if upMonAnnouncementEndpointAbsent(UpMonErrorOf(e)) {
					return
				}
				result.AnnouncementsError = upMonPublicError(e)
				result.AnnouncementsKind = UpMonErrorKindOf(e)
				return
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
			if ctx.Err() == nil {
				run()
			}
		}(fn)
	}
	wg.Wait()
	kinds := []UpMonErrorKind{result.BalanceKind, result.CostsKind, result.RatesKind, result.AnnouncementsKind, result.SubscriptionsKind, keyKind}
	if result.Costs != nil {
		kinds = append(kinds, result.Costs.TodayKind, result.Costs.TotalKind)
	}
	var loginFailure, retryLimited bool
	for _, kind := range kinds {
		loginFailure = loginFailure || upMonIsLoginFailure(kind)
		retryLimited = retryLimited || upMonRetryLimited(kind)
	}
	if loginFailure {
		result.SessionVerified = false
	}
	if !result.SessionVerified && !retryLimited && (loginFailure || result.Balance != nil) {
		// The account endpoint determines whether a single read's 401 is
		// also a session failure. A successful account read is cached.
		err := conn.CheckAuth(ctx, &cfg, session)
		result.SessionVerified = err == nil
		if UpMonIsLoginFailure(err) {
			result.LoginFailed = true
			result.SessionErrorKind = UpMonErrorKindOf(err)
			result.SessionError = upMonPublicError(err)
		}
	}
	inheritUpMonKeyGroups(ctx, &cfg, session, result.KeyReferences)
	if len(target.DayChecks) != 0 && !retryLimited {
		result.checkPreviousDay(ctx, conn, &cfg, session, target.DayChecks)
	}
	return result
}

func upMonAnnouncementEndpointAbsent(err *UpMonError) bool {
	if err == nil {
		return false
	}
	switch err.Status {
	case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return true
	default:
		return false
	}
}

func upMonValidAmount(amount *float64) bool {
	return amount != nil && !math.IsNaN(*amount) && !math.IsInf(*amount, 0)
}

func upMonAmountErrorKind(amount *float64, kind UpMonErrorKind) UpMonErrorKind {
	if kind != "" {
		return kind
	}
	if amount == nil {
		return UpMonErrMissingField
	}
	return UpMonErrInvalidResponse
}

func upMonAmountErrorMessage(kind UpMonErrorKind, reason string) string {
	safe := upMonDisplayRefreshError(reason)
	if strings.HasPrefix(safe, "upstream "+string(kind)) {
		return safe
	}
	return upMonPublicError(&UpMonError{Kind: kind})
}

func (s *UpMonRefreshService) cachedSession(target *UpMonRefreshChannel, now time.Time) *UpMonSession {
	s.sessionMu.Lock()
	defer s.sessionMu.Unlock()
	if !now.Before(s.nextSessionGC) {
		for id, cached := range s.sessions {
			if !cached.until.After(now) {
				delete(s.sessions, id)
			}
		}
		s.nextSessionGC = now.Add(time.Hour)
	}
	cached, ok := s.sessions[target.Config.ID]
	if !ok || !cached.until.After(now) || cached.revision != target.ChannelRevision {
		return nil
	}
	return &cached.session
}

func (s *UpMonRefreshService) rememberSession(target *UpMonRefreshChannel, attemptedAt time.Time, session *UpMonSession, loginFailed bool) {
	if target.Config.CredentialMode == "token" {
		return
	}
	s.sessionMu.Lock()
	defer s.sessionMu.Unlock()
	if loginFailed {
		delete(s.sessions, target.Config.ID)
		return
	}
	if session == nil {
		return
	}
	if s.sessions == nil {
		s.sessions = make(map[uint]upMonCachedSession)
	}
	s.sessions[target.Config.ID] = upMonCachedSession{
		revision: target.ChannelRevision,
		session:  *session,
		until:    attemptedAt.Add(24 * time.Hour),
	}
}

func (s *UpMonRefreshService) refreshSession(ctx context.Context, conn UpMonConnector, cfg *UpMonChannelConfig, target *UpMonRefreshChannel, owner string) (session *UpMonSession, refreshed, verified bool, err error) {
	prior := target.Session
	if prior == nil && cfg.CredentialMode != "token" {
		prior = s.cachedSession(target, cfg.now())
	}
	session, verified, err = s.ensureSession(ctx, conn, cfg, prior)
	if err != nil && cfg.Type == UpMonTypeSub2API && cfg.CredentialMode == "token" {
		session, err = s.rotateCredential(ctx, conn, cfg, target, owner, err)
		verified = err == nil
	}
	return session, prior != session, verified, err
}

func (s *UpMonRefreshService) rotateCredential(ctx context.Context, conn UpMonConnector, cfg *UpMonChannelConfig, target *UpMonRefreshChannel, owner string, authErr error) (*UpMonSession, error) {
	if UpMonErrorKindOf(authErr) != UpMonErrSessionInvalid || UpMonErrorOf(authErr).Status != http.StatusUnauthorized {
		return nil, authErr
	}
	provided, err := cfg.providedTokenSession()
	if err != nil || provided.RefreshToken == "" {
		return nil, authErr
	}
	rotator, ok := s.Store.(UpMonCredentialRotator)
	if !ok {
		return nil, authErr
	}
	return rotator.RotateRefreshCredential(ctx, target, owner, func(rotateCtx context.Context) (*UpMonSession, error) {
		return conn.RefreshSession(rotateCtx, cfg, provided)
	})
}

// ensureSession 检查给定会话；过期则刷新；刷新鉴权失效或缺失会话时回退密码登录。
// 所有失败均带 UpMonErrorKind；登录/2FA/验证码/会话失效统一可被 UpMonIsLoginFailure 识别。
func (s *UpMonRefreshService) ensureSession(ctx context.Context, conn UpMonConnector, cfg *UpMonChannelConfig, existing *UpMonSession) (*UpMonSession, bool, error) {
	if cfg.CredentialMode != "token" && upMonUsableSession(existing) {
		if existing.ExpiresAt.IsZero() || existing.ExpiresAt.After(cfg.now()) {
			// 先校验一次，发现失效再刷新/登录。
			err := conn.CheckAuth(ctx, cfg, existing)
			if upMonRetryLimited(UpMonErrorKindOf(err)) {
				return nil, false, err
			}
			if !UpMonIsLoginFailure(err) {
				// Keep collecting independent observations after a probe failure.
				return existing, err == nil, nil
			}
		}
		if strings.TrimSpace(existing.AccessToken) != "" && strings.TrimSpace(existing.RefreshToken) != "" {
			session, err := s.refreshOrLogin(ctx, conn, cfg, existing)
			return session, err == nil, err
		}
	}
	session, err := s.login(ctx, conn, cfg)
	return session, err == nil, err
}

func (s *UpMonRefreshService) refreshOrLogin(ctx context.Context, conn UpMonConnector, cfg *UpMonChannelConfig, existing *UpMonSession) (*UpMonSession, error) {
	if strings.TrimSpace(existing.RefreshToken) == "" {
		return s.login(ctx, conn, cfg)
	}
	refreshed, err := conn.RefreshSession(ctx, cfg, existing)
	if err == nil {
		if !upMonUsableSession(refreshed) {
			return nil, newUpMonError(UpMonErrInvalidResponse, 0, "refresh returned empty session")
		}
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
		return nil, err
	}
	if !upMonUsableSession(session) {
		return nil, newUpMonError(UpMonErrInvalidResponse, 0, "login returned empty session")
	}
	return session, nil
}

func upMonUsableSession(session *UpMonSession) bool {
	return session != nil && (strings.TrimSpace(session.AccessToken) != "" || strings.TrimSpace(session.Cookie) != "")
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
