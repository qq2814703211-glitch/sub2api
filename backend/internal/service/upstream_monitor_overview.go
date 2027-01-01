package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/shopspring/decimal"
)

// Upstream-monitor admin facade (GloryCode 0.3.20, lane up-bind, segment M).
//
// Type ownership: this package owns every type crossing the admin API boundary
// (channels, groups, day stats, binding stats, money). The repository package
// implements UpMonAdminRepository as an adapter over its own rows — it must not
// leak its storage structs upward, and this package must not import it.
//
// Money keeps three states and never collapses them: a real zero is a number,
// "no observation" is nil with a reason, and the coverage window plus currency
// travel with every amount so a caller can tell a short window from a full one.

const (
	// UpMonMoneyNoData means the upstream produced no observation for the scope.
	UpMonMoneyNoData = "no_data"
	// UpMonMoneyWindowTruncated means the requested window is longer than the
	// data actually covers; the amount is for the covered part only.
	UpMonMoneyWindowTruncated = "window_truncated"
	// UpMonMoneyScopeMismatch means the amount exists but for another scope or
	// unit and therefore cannot be compared with the requested one.
	UpMonMoneyScopeMismatch = "scope_mismatch"
	// UpMonMoneyUnsupported means the upstream does not expose this figure.
	UpMonMoneyUnsupported = "unsupported"
)

// UpMonAdminChannel is one upstream channel as the admin API exposes it.
type UpMonAdminChannel struct {
	ID                              int64
	Name                            string
	DisplayName                     string
	Type                            string
	SiteURL                         string
	Timezone                        string
	Currency                        string
	MonitorEnabled                  bool
	Revision                        int64
	RefreshIntervalSeconds          *int
	EffectiveRefreshIntervalSeconds int
	NextRefreshAt                   *time.Time
	RefreshStatus                   string
	AutoRefreshPaused               bool
	BalanceObservedAt               *time.Time
	LastBalance                     *decimal.Decimal
	LastTodayCost                   *decimal.Decimal
	LastCheckedAt                   *time.Time
	LastSuccessAt                   *time.Time
	LastError                       string
	OnlyCreatedKeyGroupsEnable      bool
	SubscriptionEnabled             bool
	BalanceThreshold                *decimal.Decimal
	RechargeMultiplier              *decimal.Decimal
	RechargeMultiplierMode          string
	Tags                            []string
	IgnoreAnnouncements             bool
	Notes                           string
}

// UpMonAdminChannelInput is the create payload for a channel.
type UpMonAdminChannelInput struct {
	Name                       string
	DisplayName                string
	Type                       string
	SiteURL                    string
	Username                   string
	Timezone                   string
	Currency                   string
	MonitorEnabled             bool
	RefreshIntervalSeconds     *int
	SortOrder                  int
	Notes                      string
	CredentialMode             string
	Tags                       []string
	BalanceThreshold           *decimal.Decimal
	RechargeMultiplier         *decimal.Decimal
	RechargeMultiplierMode     string
	IgnoreAnnouncements        bool
	OnlyCreatedKeyGroupsEnable bool
	SubscriptionEnabled        bool
}

// UpMonAdminChannelPatch is a partial channel update: a nil field keeps the
// stored value. The double pointers allow clearing a nullable setting.
type UpMonAdminChannelPatch struct {
	Name                       *string
	SiteURL                    *string
	Username                   *string
	Notes                      *string
	SortOrder                  *int
	MonitorEnabled             *bool
	RefreshIntervalSeconds     **int
	Timezone                   *string
	Currency                   *string
	BalanceThreshold           **decimal.Decimal
	RechargeMultiplier         **decimal.Decimal
	RechargeMultiplierMode     *string
	Tags                       *[]string
	SubscriptionEnabled        *bool
	OnlyCreatedKeyGroupsEnable *bool
	IgnoreAnnouncements        *bool
}

// UpMonAdminGroup is one remote group as the admin API exposes it.
type UpMonAdminGroup struct {
	ID                 int64            `json:"group_id"`
	ChannelID          int64            `json:"channel_id"`
	StableKey          string           `json:"stable_key"`
	Name               string           `json:"name"`
	Status             string           `json:"status"`
	Pinned             bool             `json:"pinned"`
	Revision           int64            `json:"revision"`
	PinnedAt           *time.Time       `json:"pinned_at,omitempty"`
	RateSource         string           `json:"rate_source,omitempty"`
	RateObservedAt     *time.Time       `json:"rate_observed_at,omitempty"`
	EffectiveBaseRatio *decimal.Decimal `json:"effective_base_ratio,omitempty"`
}

// UpMonAdminRemoteKey is one remote key reference of a channel. Only the
// masked reference is ever exposed: the stored ciphertext is never returned.
type UpMonAdminRemoteKey struct {
	ID        int64  `json:"id"`
	ChannelID int64  `json:"channel_id"`
	Name      string `json:"name"`
	MaskedRef string `json:"masked_ref"`
	Status    string `json:"status"`
}

// UpMonAdminDailyStats is the channel-scope money picture of a day window.
// SpentByDay holds exactly one value per natural day: the day's final valid
// cumulative amount (never the sum of every sample). A day the upstream never
// observed is absent from SpentByDay and present in NullReasonBy instead.
type UpMonAdminDailyStats struct {
	ChannelID      int64
	Currency       string
	Timezone       string
	FromDay        string
	ToDay          string
	SpentByDay     map[string]*decimal.Decimal
	CurrencyByDay  map[string]string
	EstimatedByDay map[string]bool
	NullReasonBy   map[string]string
	CoverageStart  time.Time
	CoverageEnd    time.Time
}

// UpMonAdminBindingRow is one account's contribution while bound to a group.
// Local and upstream amounts are separate: the upstream figure only exists when
// the remote key has its own same-day observation, and is never derived from
// the local cost.
type UpMonAdminBindingRow struct {
	BindingID       int64     `json:"binding_id"`
	AccountID       int64     `json:"account_id"`
	AccountName     string    `json:"account_name"`
	GroupID         int64     `json:"group_id"`
	GroupName       string    `json:"group_name"`
	RemoteKeyID     *int64    `json:"remote_key_id"`
	RemoteKeyMasked string    `json:"remote_key_masked"`
	StartedAt       time.Time `json:"started_at"`
	// TodayLocalCost / SelectedLocalCost / TotalLocalCost are THIS SITE's cost
	// for the account in the three windows (today, selected natural day, the
	// binding's own covered interval).
	TodayLocalCost    *decimal.Decimal `json:"today_local_cost"`
	SelectedLocalCost *decimal.Decimal `json:"selected_local_cost"`
	TotalLocalCost    *decimal.Decimal `json:"total_local_cost"`
	AccountTotalCost  *decimal.Decimal `json:"account_total_cost"`
	// Each reason is only present when its corresponding amount is unavailable.
	TodayLocalNullReason    string `json:"today_local_null_reason,omitempty"`
	SelectedLocalNullReason string `json:"selected_local_null_reason,omitempty"`
	TotalLocalNullReason    string `json:"total_local_null_reason,omitempty"`
	AccountTotalNullReason  string `json:"account_total_null_reason,omitempty"`
	// UpstreamDebit is the selected-day upstream debit (the original field,
	// kept so existing consumers keep working). The three explicit windows
	// below carry the same upstream figure per window; they are only filled
	// from real remote-key daily rows, never copied from the channel total.
	UpstreamDebit *decimal.Decimal `json:"upstream_debit"`
	// UpstreamTodayDebit / UpstreamSelectedDebit / UpstreamTotalDebit are the
	// upstream debits of this row's remote key for today, the selected
	// natural day and the covered range. nil means unknown (never 0).
	UpstreamTodayDebit    *decimal.Decimal `json:"upstream_today_debit"`
	UpstreamSelectedDebit *decimal.Decimal `json:"upstream_selected_debit"`
	UpstreamTotalDebit    *decimal.Decimal `json:"upstream_total_debit"`
	// Each flag describes whether its returned debit includes an estimate.
	UpstreamTodayEstimated    bool `json:"upstream_today_estimated,omitempty"`
	UpstreamSelectedEstimated bool `json:"upstream_selected_estimated,omitempty"`
	UpstreamTotalEstimated    bool `json:"upstream_total_estimated,omitempty"`
	// UpstreamScope names the data basis of the upstream figures
	// (remote_key_daily) and UpstreamTotalScope the basis of the total
	// (covered_range: the natural days that actually have a remote-key row).
	UpstreamScope            string `json:"upstream_scope"`
	UpstreamTotalScope       string `json:"upstream_total_scope"`
	UpstreamRemoteKeyID      *int64 `json:"upstream_remote_key_id"`
	UpstreamTodayCurrency    string `json:"upstream_today_currency,omitempty"`
	UpstreamSelectedCurrency string `json:"upstream_selected_currency,omitempty"`
	UpstreamTotalCurrency    string `json:"upstream_total_currency,omitempty"`
	UpstreamCurrency         string `json:"upstream_currency"`
	Currency                 string `json:"currency"`
	Timezone                 string `json:"timezone"`
	UpstreamCoverageFrom     string `json:"upstream_coverage_from,omitempty"`
	UpstreamCoverageTo       string `json:"upstream_coverage_to,omitempty"`
	// UpstreamShared is true when several active bindings of this channel point
	// at the same remote key: the debit is the key's own figure and must be
	// read once, never multiplied by the number of accounts.
	UpstreamShared             bool   `json:"upstream_shared"`
	UpstreamSharedAccountCount int    `json:"upstream_shared_account_count"`
	LocalNullReason            string `json:"local_null_reason,omitempty"` // Legacy row-wide reason.
	UpstreamNullReason         string `json:"upstream_null_reason,omitempty"`
	UpstreamTodayNullReason    string `json:"upstream_today_null_reason,omitempty"`
	UpstreamSelectedNullReason string `json:"upstream_selected_null_reason,omitempty"`
	UpstreamTotalNullReason    string `json:"upstream_total_null_reason,omitempty"`
	// LocalCoverageStart/LocalCoverageEnd bound the interval actually summed for
	// the total column (the binding's own interval so far).
	LocalCoverageStart time.Time `json:"local_coverage_start"`
	LocalCoverageEnd   time.Time `json:"local_coverage_end"`
	// UpstreamCoverageStart/UpstreamCoverageEnd bound the covered range of the
	// upstream total (first and last natural day with a remote-key row).
	UpstreamCoverageStart *time.Time `json:"upstream_coverage_start,omitempty"`
	UpstreamCoverageEnd   *time.Time `json:"upstream_coverage_end,omitempty"`
}

// UpMonAdminBindingUpstreamSummary is the per-channel upstream debit summary of
// one bindings response. It is keyed by remote key: a remote key bound to two
// accounts is counted ONCE, and SharedKeyCount tells the caller how many keys
// are shared so the UI can flag them instead of adding them up per account.
type UpMonAdminBindingUpstreamSummary struct {
	TodayCurrency     string           `json:"today_currency,omitempty"`
	SelectedCurrency  string           `json:"selected_currency,omitempty"`
	TotalCurrency     string           `json:"total_currency,omitempty"`
	Today             *decimal.Decimal `json:"today"`
	Selected          *decimal.Decimal `json:"selected"`
	Total             *decimal.Decimal `json:"total"`
	TodayEstimated    bool             `json:"today_estimated,omitempty"`
	SelectedEstimated bool             `json:"selected_estimated,omitempty"`
	TotalEstimated    bool             `json:"total_estimated,omitempty"`
	Currency          string           `json:"currency"`
	Timezone          string           `json:"timezone"`
	Scope             string           `json:"scope"`
	TotalScope        string           `json:"total_scope"`
	CoverageStart     *time.Time       `json:"coverage_start,omitempty"`
	CoverageEnd       *time.Time       `json:"coverage_end,omitempty"`
	KeyCount          int              `json:"key_count"`
	SharedKeyCount    int              `json:"shared_key_count"`
	TodayReason       string           `json:"today_reason,omitempty"`
	SelectedReason    string           `json:"selected_reason,omitempty"`
	TotalReason       string           `json:"total_reason,omitempty"`
}

// UpMonAdminBindingHistoryRow is one closed binding interval with its own
// attributed local cost, reported separately from the active bindings.
type UpMonAdminBindingHistoryRow struct {
	BindingID       int64            `json:"binding_id"`
	AccountID       int64            `json:"account_id"`
	AccountName     string           `json:"account_name"`
	GroupID         int64            `json:"group_id"`
	GroupName       string           `json:"group_name"`
	RemoteKeyID     *int64           `json:"remote_key_id"`
	RemoteKeyMasked string           `json:"remote_key_masked"`
	StartedAt       time.Time        `json:"started_at"`
	EndedAt         time.Time        `json:"ended_at"`
	LocalCost       *decimal.Decimal `json:"local_cost"`
	LocalNullReason string           `json:"local_null_reason,omitempty"`
}

// UpMonAdminBindingStats is the per-channel binding picture.
type UpMonAdminBindingStats struct {
	AccountHistoryOmitted bool                   `json:"account_history_omitted,omitempty"`
	ChannelID             int64                  `json:"channel_id"`
	ActiveAccountCount    int                    `json:"active_account_count"`
	AccountsByGroup       map[int64]int          `json:"accounts_by_group"`
	Rows                  []UpMonAdminBindingRow `json:"rows"`
	// History holds closed bindings of the same channel, kept apart from the
	// active rows so a rebind never hides where earlier requests were priced.
	History  []UpMonAdminBindingHistoryRow `json:"history,omitempty"`
	Currency string                        `json:"currency"`
	Timezone string                        `json:"timezone"`
	// BusinessTimezone is the channel's own configured timezone: the day
	// boundary every upmon_daily row of this channel is written under. It is
	// reported separately from Timezone so a browser sending its own timezone
	// can still show which business day the numbers belong to.
	BusinessTimezone string    `json:"business_timezone"`
	SelectedDay      string    `json:"selected_day"`
	CoverageStart    time.Time `json:"coverage_start"`
	CoverageEnd      time.Time `json:"coverage_end"`
	// UpstreamSummary dedupes the upstream debit by remote key for the three
	// windows: a key shared by several accounts is counted once.
	UpstreamSummary *UpMonAdminBindingUpstreamSummary `json:"upstream_summary,omitempty"`
}

// UpMonAdminRepository is the persistence surface this facade needs. The
// repository package implements it by adapting its own storage types.
type UpMonAdminRepository interface {
	ListChannels(ctx context.Context) ([]UpMonAdminChannel, error)
	GetChannel(ctx context.Context, id int64) (*UpMonAdminChannel, error)
	CreateChannel(ctx context.Context, in UpMonAdminChannelInput) (*UpMonAdminChannel, error)
	UpdateChannel(ctx context.Context, id int64, expectedRevision int64, patch UpMonAdminChannelPatch) (*UpMonAdminChannel, error)
	DeleteChannel(ctx context.Context, id int64) error

	ListGroupsByChannel(ctx context.Context, channelID int64) ([]UpMonAdminGroup, error)
	ListGroupsByChannels(ctx context.Context, channelIDs []int64) (map[int64][]UpMonAdminGroup, error)
	ListRemoteKeysByChannel(ctx context.Context, channelID int64) ([]UpMonAdminRemoteKey, error)
	GetGroup(ctx context.Context, id int64) (*UpMonAdminGroup, error)
	SetGroupPinned(ctx context.Context, groupID int64, pinned bool, expectedRevision *int64) (*UpMonAdminGroup, error)

	ChannelDailyStats(ctx context.Context, channelID int64, timezoneName, fromDay, toDay string) (*UpMonAdminDailyStats, error)
	// ChannelsDailyStats loads one window for channels that share the stored
	// business timezone setting, which can include a legacy label.
	ChannelsDailyStats(ctx context.Context, channelIDs []int64, configuredTZ, fromDay, toDay string) (map[int64]*UpMonAdminDailyStats, error)
	RemoteKeyDailyStats(ctx context.Context, channelID, remoteKeyID int64, timezoneName, day string) (*decimal.Decimal, string, error)
	// ChannelBalances returns each channel's latest valid balance observation,
	// read independently of the chart window. A channel with no observation is
	// absent (unknown), a real zero is present with value 0.
	ChannelBalances(ctx context.Context, channelIDs []int64) (map[int64]UpMonChannelBalanceValue, error)
	ChannelBindingStats(ctx context.Context, channelID int64, timezoneName, day string, today time.Time) (*UpMonAdminBindingStats, error)
	// ChannelTimezone returns the stored business timezone setting.
	ChannelTimezone(ctx context.Context, channelID int64) (string, error)
	// ChannelRemoteKeyDaily returns every remote-key-scope daily row of one
	// channel written under the given timezone, keyed by remote key id then
	// business day. A missing cell means unknown (never 0).
	ChannelRemoteKeyDaily(ctx context.Context, channelID int64, timezoneName string) (map[int64]map[string]UpMonAdminRemoteKeyDay, error)
}

// UpMonAdminRemoteKeyDay is one remote-key-scope daily cell: the key's
// upstream debit on one natural day. A missing cell means unknown (never 0).
type UpMonAdminRemoteKeyDay struct {
	Value        *decimal.Decimal
	Reason       string
	Currency     string
	Completeness string
	Estimated    bool
}

// UpMonAdminService is the admin-facing facade.
type UpMonAdminService struct {
	Repo UpMonAdminRepository
	Now  func() time.Time
	// Refresh is the manual refresh entry point for the admin API. It is the
	// same refresh service the scheduler drives, so a manual refresh goes
	// through the same lease, persist and post-commit notification hook as a
	// periodic one — there is no second code path for manual refreshes.
	Refresh *UpMonRefreshService
	// Ops is the credential / event / login-test storage surface used by the
	// O/P management endpoints (credential write, announcements, rate-change
	// history, test-login, clear-login-info). It is nil in builds that do not
	// wire it; the ops endpoints then answer 503 unavailable instead of
	// inventing data.
	Ops UpMonAdminOpsRepository
	// ConnectorFor lets tests (and alternative compositions) substitute the
	// connector the ops endpoints use for live login / announcements /
	// subscription usage. Nil means UpMonConnectorFor.
	ConnectorFor func(UpMonChannelType) (UpMonConnector, error)
}

func (s *UpMonAdminService) now() time.Time {
	if s != nil && s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// ResolveUpMonRequestTimezone uses the site's accounting timezone when a
// caller omits the timezone. Explicit timezone names must be valid.
func ResolveUpMonRequestTimezone(timezoneName string) (string, error) {
	tz := strings.TrimSpace(timezoneName)
	if tz == "" {
		tz = GroupUsageTimezoneName()
	}
	if _, err := loadUpMonTimezone(tz); err != nil {
		return "", UpMonAdminError(UpMonAdminErrInvalid, err.Error())
	}
	return tz, nil
}

// UpMonChannelBusinessTimezone returns the timezone used to collect and store
// the channel's business day. Older channels with a blank or invalid setting
// have observations based on UTC.
func UpMonChannelBusinessTimezone(configured string) (string, *time.Location) {
	tz := strings.TrimSpace(configured)
	loc, err := loadUpMonTimezone(tz)
	if err != nil {
		return "UTC", time.UTC
	}
	return tz, loc
}

// groupUpMonChannelsByTimezone keeps the stored label for finding older UTC-day
// rows with an invalid timezone label, while presenting the effective timezone.
func groupUpMonChannelsByTimezone(channels []UpMonAdminChannel) (map[string][]int64, map[int64]string) {
	groups := make(map[string][]int64)
	zones := make(map[int64]string, len(channels))
	for _, ch := range channels {
		configured := strings.TrimSpace(ch.Timezone)
		tz, _ := UpMonChannelBusinessTimezone(configured)
		if configured == "" {
			configured = tz
		}
		groups[configured] = append(groups[configured], ch.ID)
		zones[ch.ID] = tz
	}
	return groups, zones
}

func loadUpMonTimezone(name string) (*time.Location, error) {
	if name == "" {
		return nil, errors.New("upstream monitor: timezone is required")
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, fmt.Errorf("upstream monitor: invalid timezone %q: %w", name, err)
	}
	return loc, nil
}

// SharedUpMonDayRange resolves an inclusive natural-day window in a timezone to
// the half-open instant range [start, nextDay). It never silently shortens a
// window: an unparsable bound or an unknown timezone is an error, because
// answering with a narrower range while presenting the requested one would make
// the caller's totals quietly wrong.
func SharedUpMonDayRange(timezoneName, fromDay, toDay string) (start, end time.Time, location *time.Location, err error) {
	location, err = loadUpMonTimezone(strings.TrimSpace(timezoneName))
	if err != nil {
		return time.Time{}, time.Time{}, nil, err
	}
	fromDay = strings.TrimSpace(fromDay)
	toDay = strings.TrimSpace(toDay)
	if fromDay == "" || toDay == "" {
		return time.Time{}, time.Time{}, nil, errors.New("upstream monitor: from and to natural days are required")
	}
	from, parseErr := time.ParseInLocation("2006-01-02", fromDay, location)
	if parseErr != nil {
		return time.Time{}, time.Time{}, nil, fmt.Errorf("upstream monitor: invalid from day %q: %w", fromDay, parseErr)
	}
	to, parseErr := time.ParseInLocation("2006-01-02", toDay, location)
	if parseErr != nil {
		return time.Time{}, time.Time{}, nil, fmt.Errorf("upstream monitor: invalid to day %q: %w", toDay, parseErr)
	}
	if to.Before(from) {
		return time.Time{}, time.Time{}, nil, fmt.Errorf("upstream monitor: to day %s is before from day %s", toDay, fromDay)
	}
	return from, to.AddDate(0, 0, 1), location, nil
}

// naturalDayInService formats an instant as a natural day in a timezone.
func naturalDayInService(t time.Time, timezoneName string) string {
	loc, err := time.LoadLocation(timezoneName)
	if err != nil {
		loc = time.UTC
	}
	return t.In(loc).Format("2006-01-02")
}

func upMonTimePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	v := t
	return &v
}

func (ch *UpMonAdminChannel) refreshDetails(now time.Time, defaultInterval int) {
	ch.EffectiveRefreshIntervalSeconds = defaultInterval
	if ch.RefreshIntervalSeconds != nil && validUpMonRefreshInterval(*ch.RefreshIntervalSeconds) {
		ch.EffectiveRefreshIntervalSeconds = *ch.RefreshIntervalSeconds
	}
	ch.NextRefreshAt = nil
	ch.LastError = upMonDisplayRefreshError(ch.LastError)
	if !ch.MonitorEnabled {
		ch.RefreshStatus = "disabled"
		return
	}
	if !ch.AutoRefreshPaused {
		due := now
		if ch.LastCheckedAt != nil {
			due = ch.LastCheckedAt.Add(time.Duration(ch.EffectiveRefreshIntervalSeconds) * time.Second)
		}
		ch.NextRefreshAt = upMonTimePtr(due.UTC())
	}
	if ch.LastCheckedAt == nil && ch.LastError == "" {
		ch.RefreshStatus = "pending"
		return
	}
	ch.RefreshStatus = "failed"
	if ch.LastCheckedAt != nil && ch.LastSuccessAt != nil && ch.LastSuccessAt.Equal(*ch.LastCheckedAt) {
		ch.RefreshStatus = "success"
		if ch.LastError != "" {
			ch.RefreshStatus = "partial"
		}
	}
}

// Historical imported errors can contain an upstream response body. Channel
// cards and refresh outcomes only expose known diagnostic codes and statuses.
var upMonRefreshDiagnostic = regexp.MustCompile(`^(upstream )?(login_failed|two_factor_required|captcha_required|session_invalid|session_limit|forbidden|not_found|rate_limited|timeout|network|upstream_5xx|invalid_response|missing_field|out_of_range|unavailable|unknown|credential_missing|credential_needs_reauth)\b( \(status [1-5][0-9]{2}\))?(: context deadline exceeded)?`)

func upMonSplitRefreshComponent(diagnostic string) (prefix string, issue string) {
	if component, value, ok := strings.Cut(diagnostic, ": "); ok {
		switch component {
		case "balance", "costs", "today_cost", "total_cost", "rates", "announcements", "subscriptions", "refresh":
			return component + ": ", value
		}
	}
	return "", diagnostic
}

var upMonLegacyHTTPDiagnostic = regexp.MustCompile(`^(?:newapi|sub2api) (?:login|refresh(?: token)?|me|self): status ([1-5][0-9]{2})(?:$|:)`)

// Upstream Ops predates the stable diagnostic codes. Recognize the prefixes
// emitted by its connectors and retain only our own diagnostic code and status.
func upMonLegacyRefreshError(stored string) string {
	message := strings.ToLower(stored)
	authKind := UpMonErrSessionInvalid
	if strings.HasPrefix(message, "sub2api login") || strings.HasPrefix(message, "newapi login") {
		authKind = UpMonErrLoginFailed
	}
	if match := upMonLegacyHTTPDiagnostic.FindStringSubmatch(message); match != nil {
		status, _ := strconv.Atoi(match[1])
		return upMonPublicError(upMonClassifyFailure(status, "", "", authKind))
	}
	switch {
	case strings.HasPrefix(message, "token 已失效，请重新粘贴凭据："), strings.HasPrefix(message, "登录后鉴权失败："), message == "session expired":
		return "upstream session_invalid"
	case strings.HasPrefix(message, "登录信息已清空，请重新编辑渠道填写凭据"), strings.HasPrefix(message, "missing newapi credential:"), message == "missing sub2api access_token":
		return "upstream credential_missing"
	case strings.HasPrefix(message, "decrypt credential:"), strings.HasPrefix(message, "parse newapi token credential:"), strings.HasPrefix(message, "parse sub2api token credential:"):
		return "upstream credential_needs_reauth"
	case strings.HasPrefix(message, "newapi account requires 2fa;"), strings.HasPrefix(message, "sub2api account requires 2fa;"):
		return "upstream two_factor_required"
	case strings.HasPrefix(message, "newapi login http:"), strings.HasPrefix(message, "sub2api login http:"), strings.HasPrefix(message, "newapi refresh http:"), strings.HasPrefix(message, "sub2api refresh token http:"):
		if strings.Contains(message, "context deadline exceeded") || strings.Contains(message, "i/o timeout") {
			return "upstream timeout"
		}
		return "upstream network"
	case strings.HasPrefix(message, "newapi login decode:"), strings.HasPrefix(message, "sub2api login decode:"), strings.HasPrefix(message, "sub2api login data:"):
		return "upstream invalid_response"
	case strings.HasPrefix(message, "newapi login:"), strings.HasPrefix(message, "sub2api login:"), strings.HasPrefix(message, "登录失败："), strings.HasPrefix(message, "登录失败:"):
		return "upstream login_failed"
	default:
		return "upstream unknown"
	}
}

func upMonDisplayRefreshError(stored string) string {
	stored = strings.TrimSpace(stored)
	if stored == "" {
		return ""
	}
	first, _, _ := strings.Cut(stored, ";")
	if prefix, diagnostic := upMonSplitRefreshComponent(first); prefix == "" && !upMonRefreshDiagnostic.MatchString(diagnostic) {
		return upMonLegacyRefreshError(stored)
	}
	var parts []string
	for _, raw := range strings.Split(stored, ";") {
		diagnostic := strings.TrimSpace(raw)
		if diagnostic == "" {
			continue
		}
		prefix, diagnostic := upMonSplitRefreshComponent(diagnostic)
		if match := upMonRefreshDiagnostic.FindString(diagnostic); match != "" {
			parts = append(parts, prefix+match)
		} else if len(parts) == 0 || prefix != "" {
			parts = append(parts, prefix+"upstream unknown")
		}
		if len(parts) == 8 {
			break
		}
	}
	if len(parts) == 0 {
		return "upstream unknown"
	}
	return strings.Join(parts, "; ")
}

// UpMonMoney is one amount on the wire: value, currency, coverage and reason.
// Value == nil means unknown and Reason is then non-empty; a real zero is Value
// pointing at 0 with an empty Reason.
type UpMonMoney struct {
	Value         *decimal.Decimal `json:"value"`
	Currency      string           `json:"currency"`
	Estimated     bool             `json:"estimated,omitempty"`
	CoverageStart *time.Time       `json:"coverage_start,omitempty"`
	CoverageEnd   *time.Time       `json:"coverage_end,omitempty"`
	Timezone      string           `json:"timezone"`
	Reason        string           `json:"reason,omitempty"`
}

func upMonMoneyFromDay(stats *UpMonAdminDailyStats, day string) UpMonMoney {
	money := UpMonMoney{
		Currency:      stats.dayCurrency(day),
		Timezone:      stats.Timezone,
		CoverageStart: upMonTimePtr(stats.CoverageStart),
		CoverageEnd:   upMonTimePtr(stats.CoverageEnd),
	}
	if value, ok := stats.SpentByDay[day]; ok && value != nil {
		copied := *value
		money.Value = &copied
		money.Estimated = stats.EstimatedByDay[day]
		return money
	}
	money.Reason = stats.NullReasonBy[day]
	if money.Reason == "" {
		money.Reason = UpMonMoneyNoData
	}
	return money
}

func (s *UpMonAdminDailyStats) dayCurrency(day string) string {
	if currency, ok := s.CurrencyByDay[day]; ok {
		return currency
	}
	return s.Currency
}

// UpMonChannelBalanceValue is a channel's latest valid balance observation.
type UpMonChannelBalanceValue struct {
	Value     *decimal.Decimal
	Currency  string
	SampledAt *time.Time
}

// UpMonChannelSummary is one row of the channels listing.
type UpMonChannelSummary struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	Type        string `json:"type"`
	SiteURL     string `json:"site_url,omitempty"`
	Timezone    string `json:"timezone"`
	// BusinessTimezone is the channel's configured business timezone: the day
	// boundary its upmon_daily rows are written and read under.
	BusinessTimezone       string     `json:"business_timezone"`
	Currency               string     `json:"currency"`
	MonitorEnabled         bool       `json:"monitor_enabled"`
	Revision               int64      `json:"revision"`
	TodaySpent             UpMonMoney `json:"today_spent"`
	Balance                UpMonMoney `json:"balance"`
	RefreshIntervalSeconds int        `json:"refresh_interval_seconds"`
	NextRefreshAt          *time.Time `json:"next_refresh_at"`
	LastCheckedAt          *time.Time `json:"last_checked_at"`
	LastSuccessAt          *time.Time `json:"last_success_at"`
	LastError              string     `json:"last_error"`
	RefreshStatus          string     `json:"refresh_status"`
	RefreshFailureKinds    []string   `json:"refresh_failure_kinds"`
	AutoRefreshPaused      bool       `json:"auto_refresh_paused"`
	BalanceObservedAt      *time.Time `json:"balance_observed_at"`

	Groups []UpMonAdminGroup `json:"groups"`
}

// UpMonChannelQuery keeps the channel cards independent of the chart. A zero
// page size is the existing unpaged API used by settings and binding pickers.
type UpMonChannelQuery struct {
	Timezone, Day, From, To string
	Search, Status, Sort    string
	FailureKind             string
	Page, PageSize          int
}

type UpMonChannelPage struct {
	Items    []UpMonChannelSummary `json:"items"`
	Total    int                   `json:"total"`
	Page     int                   `json:"page"`
	PageSize int                   `json:"page_size"`
	Pages    int                   `json:"pages"`
	From     string                `json:"from,omitempty"`
	To       string                `json:"to,omitempty"`
	Day      string                `json:"day,omitempty"`
}

func (s *UpMonAdminService) ListChannels(ctx context.Context, timezoneName, day string) ([]UpMonChannelSummary, error) {
	result, err := s.ChannelPage(ctx, UpMonChannelQuery{Timezone: timezoneName, Day: day})
	if err != nil {
		return nil, err
	}
	return result.Items, nil
}

// channelRefreshFailureKinds reads only sanitized diagnostics. A partial sync
// can have several causes from different components.
func channelRefreshFailureKinds(ch UpMonAdminChannel) []string {
	kinds := []string{}
	for issue := range strings.SplitSeq(ch.LastError, "; ") {
		_, diagnostic := upMonSplitRefreshComponent(issue)
		match := upMonRefreshDiagnostic.FindStringSubmatch(diagnostic)
		if match == nil {
			continue
		}
		kind := match[2]
		if kind == "network" && match[4] != "" {
			kind = "timeout"
		}
		if !slices.Contains(kinds, kind) {
			kinds = append(kinds, kind)
		}
	}
	if len(kinds) == 0 && ch.RefreshStatus == "failed" {
		kinds = append(kinds, string(UpMonErrUnknown))
	}
	return kinds
}

func (s *UpMonAdminService) ChannelPage(ctx context.Context, q UpMonChannelQuery) (*UpMonChannelPage, error) {
	if s == nil || s.Repo == nil {
		return nil, newUpMonError(UpMonErrUnavailable, 0, "upstream monitor is not configured")
	}
	if _, err := ResolveUpMonRequestTimezone(q.Timezone); err != nil {
		return nil, err
	}
	all, err := s.Repo.ListChannels(ctx)
	if err != nil {
		return nil, err
	}
	defaultInterval, err := s.defaultRefreshInterval(ctx)
	if err != nil {
		return nil, err
	}
	search := strings.ToLower(strings.TrimSpace(q.Search))
	failureKind := strings.TrimSpace(q.FailureKind)
	now := s.now()
	channels := make([]UpMonAdminChannel, 0, len(all))
	for _, ch := range all {
		if (q.Status == "enabled" && !ch.MonitorEnabled) || (q.Status == "paused" && ch.MonitorEnabled) {
			continue
		}
		if search != "" && !strings.Contains(strings.ToLower(strings.Join([]string{ch.Name, ch.DisplayName, ch.SiteURL, ch.Type}, "\n")), search) {
			continue
		}
		ch.refreshDetails(now, defaultInterval)
		if q.Status == "failed" || failureKind != "" {
			kinds := channelRefreshFailureKinds(ch)
			if (q.Status == "failed" && len(kinds) == 0) || (failureKind != "" && !slices.Contains(kinds, failureKind)) {
				continue
			}
		}
		channels = append(channels, ch)
	}
	if q.Sort == "name" {
		sort.SliceStable(channels, func(i, j int) bool { return strings.ToLower(channels[i].Name) < strings.ToLower(channels[j].Name) })
	}
	if q.Day == "" {
		q.Day = q.To
	}
	total := len(channels)
	if q.PageSize > 0 {
		q.Page = max(1, q.Page)
		q.PageSize = (pagination.PaginationParams{PageSize: q.PageSize}).Limit()
	} else {
		q.Page, q.PageSize = 1, total
	}
	result := &UpMonChannelPage{Total: total, Page: q.Page, PageSize: q.PageSize, Pages: upMonPages(total, q.PageSize), From: q.From, To: q.To, Day: q.Day, Items: []UpMonChannelSummary{}}
	if q.Page > result.Pages || total == 0 {
		return result, nil
	}
	start := (q.Page - 1) * q.PageSize
	end := min(total, start+q.PageSize)
	var spends map[int64]UpMonMoney
	var balances map[int64]UpMonChannelBalanceValue
	var amount func(UpMonAdminChannel) UpMonMoney
	// Read the sort key across the matching channels. The companion amount
	// and groups are needed only for channels that make the page.
	switch q.Sort {
	case "balanceSort":
		balances, err = s.Repo.ChannelBalances(ctx, upMonChannelIDs(channels))
		amount = func(ch UpMonAdminChannel) UpMonMoney { return upMonBalanceMoney(ch, balances[ch.ID], "") }
	case "spendSort":
		spends, err = s.channelSummarySpends(ctx, channels, q.Day, now)
		amount = func(ch UpMonAdminChannel) UpMonMoney { return spends[ch.ID] }
	}
	if err != nil {
		return nil, err
	}
	if amount != nil {
		sort.SliceStable(channels, func(i, j int) bool {
			a, b := amount(channels[i]), amount(channels[j])
			if a.Currency != b.Currency {
				return a.Currency < b.Currency
			}
			return a.Value != nil && (b.Value == nil || a.Value.GreaterThan(*b.Value))
		})
	}
	channels = channels[start:end]
	ids := upMonChannelIDs(channels)
	if q.Sort != "balanceSort" {
		balances, err = s.Repo.ChannelBalances(ctx, ids)
		if err != nil {
			return nil, err
		}
	}
	if q.Sort != "spendSort" {
		spends, err = s.channelSummarySpends(ctx, channels, q.Day, now)
		if err != nil {
			return nil, err
		}
	}
	groupsByChannel, err := s.Repo.ListGroupsByChannels(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, ch := range channels {
		ctz, _ := UpMonChannelBusinessTimezone(ch.Timezone)
		observed := balances[ch.ID]
		if observed.Value == nil {
			observed.SampledAt = nil
		}
		groups := groupsByChannel[ch.ID]
		if groups == nil {
			groups = []UpMonAdminGroup{}
		}
		result.Items = append(result.Items, UpMonChannelSummary{
			ID:                     ch.ID,
			Name:                   ch.Name,
			DisplayName:            ch.DisplayName,
			Type:                   ch.Type,
			SiteURL:                ch.SiteURL,
			Timezone:               ctz,
			BusinessTimezone:       ctz,
			Currency:               ch.Currency,
			MonitorEnabled:         ch.MonitorEnabled,
			Revision:               ch.Revision,
			TodaySpent:             spends[ch.ID],
			Balance:                upMonBalanceMoney(ch, observed, ctz),
			RefreshIntervalSeconds: ch.EffectiveRefreshIntervalSeconds,
			NextRefreshAt:          ch.NextRefreshAt,
			LastCheckedAt:          ch.LastCheckedAt,
			LastSuccessAt:          ch.LastSuccessAt,
			LastError:              ch.LastError,
			RefreshStatus:          ch.RefreshStatus,
			RefreshFailureKinds:    channelRefreshFailureKinds(ch),
			AutoRefreshPaused:      ch.AutoRefreshPaused,
			BalanceObservedAt:      observed.SampledAt,
			Groups:                 groups,
		})
	}
	return result, nil
}

func upMonBalanceMoney(channel UpMonAdminChannel, observed UpMonChannelBalanceValue, timezone string) UpMonMoney {
	if observed.Value == nil {
		return UpMonMoney{Currency: channel.Currency, Timezone: timezone, Reason: UpMonMoneyNoData}
	}
	return UpMonMoney{Value: observed.Value, Currency: observed.Currency, Timezone: timezone}
}

func upMonChannelIDs(channels []UpMonAdminChannel) []int64 {
	ids := make([]int64, 0, len(channels))
	for _, ch := range channels {
		ids = append(ids, ch.ID)
	}
	return ids
}

func (s *UpMonAdminService) channelSummarySpends(ctx context.Context, channels []UpMonAdminChannel, day string, now time.Time) (map[int64]UpMonMoney, error) {
	day = strings.TrimSpace(day)
	groups, channelTZ := groupUpMonChannelsByTimezone(channels)
	spends := make(map[int64]UpMonMoney, len(channels))
	for _, ch := range channels {
		spends[ch.ID] = UpMonMoney{Currency: ch.Currency, Timezone: channelTZ[ch.ID], Reason: UpMonMoneyNoData}
	}
	// Keep the requested calendar date in each channel's business timezone.
	// Without a date, use today in each business timezone.
	for configuredTZ, ids := range groups {
		readDay := day
		if readDay == "" {
			readDay = naturalDayInService(now, channelTZ[ids[0]])
		}
		stats, err := s.Repo.ChannelsDailyStats(ctx, ids, configuredTZ, readDay, readDay)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			if stats[id] != nil {
				spends[id] = upMonMoneyFromDay(stats[id], readDay)
			}
		}
	}
	return spends, nil
}

// UpMonOverviewSeriesPoint is one day of the overview chart.
type UpMonOverviewSeriesPoint struct {
	Day      string     `json:"day"`
	Currency string     `json:"currency"`
	Amount   UpMonMoney `json:"amount"`
}

// UpMonChannelSpend is one channel's spend on the selected day.
type UpMonChannelSpend struct {
	ChannelID   int64      `json:"channel_id"`
	ChannelName string     `json:"channel_name"`
	Spent       UpMonMoney `json:"spent"`
}

// UpMonChannelBalance is a channel's balance, read independently of the chart
// window so selecting a past day never changes it.
type UpMonChannelBalance struct {
	ChannelID         int64      `json:"channel_id"`
	ChannelName       string     `json:"channel_name"`
	Balance           UpMonMoney `json:"balance"`
	BalanceObservedAt *time.Time `json:"balance_observed_at"`
}

// UpMonOverview is the overview payload.
type UpMonOverview struct {
	Series []UpMonOverviewSeriesPoint `json:"series"`
	// Currencies lists every currency present in the series. Amounts of
	// different currencies are never summed into one number.
	Currencies                    []string              `json:"currencies"`
	SelectedDay                   string                `json:"selected_day"`
	Today                         string                `json:"today"`
	SelectedSpend                 []UpMonChannelSpend   `json:"selected_spend"`
	CurrentBalances               []UpMonChannelBalance `json:"current_balances"`
	AsOf                          time.Time             `json:"as_of"`
	Timezone                      string                `json:"timezone"`
	CoverageStart                 *time.Time            `json:"coverage_start,omitempty"`
	CoverageEnd                   *time.Time            `json:"coverage_end,omitempty"`
	DefaultRefreshIntervalSeconds int                   `json:"default_refresh_interval_seconds"`
}

// Overview resolves an inclusive natural-day window. Days are never summed from
// multiple samples: each day contributes the day's final cumulative amount.
func (s *UpMonAdminService) Overview(ctx context.Context, timezoneName, fromDay, toDay, day string) (*UpMonOverview, error) {
	if s == nil || s.Repo == nil {
		return nil, newUpMonError(UpMonErrUnavailable, 0, "upstream monitor is not configured")
	}
	tz, err := ResolveUpMonRequestTimezone(timezoneName)
	if err != nil {
		return nil, err
	}
	now := s.now()
	selected := strings.TrimSpace(day)
	if selected == "" {
		selected = naturalDayInService(now, tz)
	}
	fromDay = strings.TrimSpace(fromDay)
	if fromDay == "" {
		fromDay = selected
	}
	toDay = strings.TrimSpace(toDay)
	if toDay == "" {
		toDay = selected
	}
	start, end, loc, err := SharedUpMonDayRange(tz, fromDay, toDay)
	if err != nil {
		return nil, err
	}
	channels, err := s.Repo.ListChannels(ctx)
	if err != nil {
		return nil, err
	}
	defaultInterval, err := s.defaultRefreshInterval(ctx)
	if err != nil {
		return nil, err
	}
	overview := &UpMonOverview{
		Series:                        []UpMonOverviewSeriesPoint{},
		SelectedDay:                   selected,
		Today:                         GroupUsageDate(now),
		SelectedSpend:                 []UpMonChannelSpend{},
		CurrentBalances:               []UpMonChannelBalance{},
		AsOf:                          now.UTC(),
		Timezone:                      tz,
		CoverageStart:                 upMonTimePtr(start),
		CoverageEnd:                   upMonTimePtr(end),
		DefaultRefreshIntervalSeconds: defaultInterval,
	}
	// Per-currency daily spend: different currencies are never added together.
	// A channel reports in its own currency; a channel with no currency is kept
	// under "" so it is visible instead of vanished.
	//
	// Each channel's daily rows are read under that channel's own configured
	// business timezone (upmon_channels.timezone) — the timezone PersistRefresh
	// writes them under — while the day labels keep the requested calendar. A
	// browser timezone therefore never hides an existing observation.
	tzGroups, channelTZ := groupUpMonChannelsByTimezone(channels)
	readWindow := func(first, last string) (map[int64]*UpMonAdminDailyStats, error) {
		result := make(map[int64]*UpMonAdminDailyStats, len(channels))
		for configuredTZ, gids := range tzGroups {
			batched, err := s.Repo.ChannelsDailyStats(ctx, gids, configuredTZ, first, last)
			if err != nil {
				return nil, err
			}
			for id, stats := range batched {
				result[id] = stats
			}
		}
		return result, nil
	}
	statsByChannel, err := readWindow(fromDay, toDay)
	if err != nil {
		return nil, err
	}
	// An empty day inside a successful batch is a real observation gap.
	// A selection outside the chart needs one more batch per business zone.
	selectedStats := statsByChannel
	if selected < fromDay || selected > toDay {
		selectedStats, err = readWindow(selected, selected)
		if err != nil {
			return nil, err
		}
	}
	type dailySpend struct {
		amount    decimal.Decimal
		estimated bool
	}
	spendByCurrency := map[string]map[string]dailySpend{}
	ids := upMonChannelIDs(channels)
	for _, ch := range channels {
		stats := statsByChannel[ch.ID]
		if stats == nil {
			continue
		}
		for dayKey, value := range stats.SpentByDay {
			if value == nil {
				continue
			}
			cur := stats.dayCurrency(dayKey)
			if cur == "" {
				cur = ch.Currency
			}
			byDay := spendByCurrency[cur]
			if byDay == nil {
				byDay = map[string]dailySpend{}
				spendByCurrency[cur] = byDay
			}
			amount := *value
			estimated := stats.EstimatedByDay[dayKey]
			if existing, ok := byDay[dayKey]; ok {
				amount = existing.amount.Add(*value)
				estimated = existing.estimated || estimated
			}
			byDay[dayKey] = dailySpend{amount: amount, estimated: estimated}
		}
	}
	currencies := make([]string, 0, len(spendByCurrency))
	for cur := range spendByCurrency {
		currencies = append(currencies, cur)
	}
	sort.Strings(currencies)
	overview.Currencies = currencies
	for _, cur := range currencies {
		byDay := spendByCurrency[cur]
		for cursor := start; cursor.Before(end); cursor = cursor.AddDate(0, 0, 1) {
			key := cursor.In(loc).Format("2006-01-02")
			point := UpMonOverviewSeriesPoint{
				Day:      key,
				Currency: cur,
				Amount: UpMonMoney{
					Currency:      cur,
					Timezone:      tz,
					CoverageStart: upMonTimePtr(start),
					CoverageEnd:   upMonTimePtr(end),
				},
			}
			if spend, ok := byDay[key]; ok {
				point.Amount.Value = &spend.amount
				point.Amount.Estimated = spend.estimated
			} else {
				point.Amount.Reason = UpMonMoneyNoData
			}
			overview.Series = append(overview.Series, point)
		}
	}
	if len(currencies) == 0 {
		// No channel reported at all: keep the requested days visible, one null
		// point per day with no currency, so the chart is never empty-but-ok.
		for cursor := start; cursor.Before(end); cursor = cursor.AddDate(0, 0, 1) {
			key := cursor.In(loc).Format("2006-01-02")
			overview.Series = append(overview.Series, UpMonOverviewSeriesPoint{
				Day: key,
				Amount: UpMonMoney{
					Timezone:      tz,
					CoverageStart: upMonTimePtr(start),
					CoverageEnd:   upMonTimePtr(end),
					Reason:        UpMonMoneyNoData,
				},
			})
		}
	}

	balancesByChannel := map[int64]UpMonChannelBalanceValue{}
	if len(ids) > 0 {
		balancesByChannel, err = s.Repo.ChannelBalances(ctx, ids)
		if err != nil {
			return nil, err
		}
	}
	for _, ch := range channels {
		ctz := channelTZ[ch.ID]
		spend := UpMonChannelSpend{
			ChannelID:   ch.ID,
			ChannelName: ch.Name,
			Spent:       UpMonMoney{Currency: ch.Currency, Timezone: ctz, Reason: UpMonMoneyNoData},
		}
		if stats := selectedStats[ch.ID]; stats != nil {
			spend.Spent = upMonMoneyFromDay(stats, selected)
			if spend.Spent.Currency == "" {
				spend.Spent.Currency = ch.Currency
			}
		}
		overview.SelectedSpend = append(overview.SelectedSpend, spend)
		// Current balance: latest valid observation, independent of the chart
		// window. A channel without any valid balance observation stays null
		// with a reason; a real zero is 0.
		observed := balancesByChannel[ch.ID]
		overview.CurrentBalances = append(overview.CurrentBalances, UpMonChannelBalance{
			ChannelID:         ch.ID,
			ChannelName:       ch.Name,
			Balance:           upMonBalanceMoney(ch, observed, ctz),
			BalanceObservedAt: observed.SampledAt,
		})
	}
	return overview, nil
}

// UpMonPinnedGroupView is one pinned group offered for binding.
type UpMonPinnedGroupView struct {
	GroupID               int64            `json:"group_id"`
	ChannelID             int64            `json:"channel_id"`
	ChannelName           string           `json:"channel_name"`
	StableKey             string           `json:"stable_key"`
	Name                  string           `json:"name"`
	Status                string           `json:"status"`
	Revision              int64            `json:"revision"`
	PinnedAt              *time.Time       `json:"pinned_at,omitempty"`
	EffectiveBaseRatio    *decimal.Decimal `json:"effective_base_ratio,omitempty"`
	AccountRateMultiplier *float64         `json:"account_rate_multiplier"`
}

// ListPinnedGroups returns the pinned groups of every channel. Unpinned groups
// are never offered, so a retired group cannot be chosen for a new binding.
func (s *UpMonAdminService) ListPinnedGroups(ctx context.Context) ([]UpMonPinnedGroupView, error) {
	if s == nil || s.Repo == nil {
		return nil, newUpMonError(UpMonErrUnavailable, 0, "upstream monitor is not configured")
	}
	channels, err := s.Repo.ListChannels(ctx)
	if err != nil {
		return nil, err
	}
	out := []UpMonPinnedGroupView{}
	if len(channels) == 0 {
		return out, nil
	}
	groupsByChannel, err := s.Repo.ListGroupsByChannels(ctx, upMonChannelIDs(channels))
	if err != nil {
		return nil, err
	}
	for _, ch := range channels {
		for _, group := range groupsByChannel[ch.ID] {
			if !group.Pinned {
				continue
			}
			view := UpMonPinnedGroupView{
				GroupID:     group.ID,
				ChannelID:   ch.ID,
				ChannelName: ch.Name,
				StableKey:   group.StableKey,
				Name:        group.Name,
				Status:      group.Status,
				Revision:    group.Revision,
				PinnedAt:    group.PinnedAt,
			}
			if group.EffectiveBaseRatio != nil {
				copied := *group.EffectiveBaseRatio
				view.EffectiveBaseRatio = &copied
			}
			rate, anomaly := UpMonBindingAccountRate(group.EffectiveBaseRatio, group.RateSource, ch.RechargeMultiplier, ch.RechargeMultiplierMode)
			if group.Status == "active" && anomaly == "" {
				view.AccountRateMultiplier = &rate
			}
			out = append(out, view)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].ChannelID != out[j].ChannelID {
			return out[i].ChannelID < out[j].ChannelID
		}
		return out[i].GroupID < out[j].GroupID
	})
	return out, nil
}

// SetGroupPinned toggles a group's pin. Unpinning is always allowed (it is how
// an operator retires a group); pinning requires an active group, enforced by
// the repository so the rule cannot be bypassed by another caller.
func (s *UpMonAdminService) SetGroupPinned(ctx context.Context, groupID int64, pinned bool, revision int64) (*UpMonAdminGroup, error) {
	if s == nil || s.Repo == nil {
		return nil, newUpMonError(UpMonErrUnavailable, 0, "upstream monitor is not configured")
	}
	var expected *int64
	if revision > 0 {
		expected = &revision
	}
	return s.Repo.SetGroupPinned(ctx, groupID, pinned, expected)
}

// ChannelGroups returns every group of one channel, pinned or not, so the
// detail panel can offer a group for the first pin (only pinned groups are
// listed by ListPinnedGroups) and email rules can name a group by its stable
// key. A missing channel is reported as not found rather than as an empty list.
func (s *UpMonAdminService) ChannelGroups(ctx context.Context, channelID int64) ([]UpMonAdminGroup, error) {
	if s == nil || s.Repo == nil {
		return nil, newUpMonError(UpMonErrUnavailable, 0, "upstream monitor is not configured")
	}
	if _, err := s.Repo.GetChannel(ctx, channelID); err != nil {
		return nil, err
	}
	groups, err := s.Repo.ListGroupsByChannel(ctx, channelID)
	if err != nil {
		return nil, err
	}
	if groups == nil {
		groups = []UpMonAdminGroup{}
	}
	return groups, nil
}

// ChannelRemoteKeys returns the masked remote key references of one channel so
// an account edit can optionally pick one. The masked reference is the same
// value the binding accepts as remote_key_ref.
func (s *UpMonAdminService) ChannelRemoteKeys(ctx context.Context, channelID int64) ([]UpMonAdminRemoteKey, error) {
	if s == nil || s.Repo == nil {
		return nil, newUpMonError(UpMonErrUnavailable, 0, "upstream monitor is not configured")
	}
	if _, err := s.Repo.GetChannel(ctx, channelID); err != nil {
		return nil, err
	}
	keys, err := s.Repo.ListRemoteKeysByChannel(ctx, channelID)
	if err != nil {
		return nil, err
	}
	if keys == nil {
		keys = []UpMonAdminRemoteKey{}
	}
	return keys, nil
}

type upMonBindingHistoryKey struct{}

// WithUpMonBindingAccountHistory allows the binding panel to defer the
// full account lifetime scan until a user asks for the pre-binding history.
func WithUpMonBindingAccountHistory(ctx context.Context, include bool) context.Context {
	return context.WithValue(ctx, upMonBindingHistoryKey{}, include)
}

func UpMonIncludeAccountHistory(ctx context.Context) bool {
	include, specified := ctx.Value(upMonBindingHistoryKey{}).(bool)
	return !specified || include
}

// ChannelBindings returns the per-account binding picture for one channel.
func (s *UpMonAdminService) ChannelBindings(ctx context.Context, channelID int64, timezoneName, day string) (*UpMonAdminBindingStats, error) {
	if s == nil || s.Repo == nil {
		return nil, newUpMonError(UpMonErrUnavailable, 0, "upstream monitor is not configured")
	}
	tz, err := ResolveUpMonRequestTimezone(timezoneName)
	if err != nil {
		return nil, err
	}
	return s.Repo.ChannelBindingStats(ctx, channelID, tz, strings.TrimSpace(day), s.now())
}

// ListChannelsRaw returns the channels without statistics, for the CRUD paths
// that must not pay for day aggregation.
func (s *UpMonAdminService) ListChannelsRaw(ctx context.Context) ([]UpMonAdminChannel, error) {
	if s == nil || s.Repo == nil {
		return nil, newUpMonError(UpMonErrUnavailable, 0, "upstream monitor is not configured")
	}
	return s.Repo.ListChannels(ctx)
}

// GetChannel returns one channel.
func (s *UpMonAdminService) GetChannel(ctx context.Context, id int64) (*UpMonAdminChannel, error) {
	if s == nil || s.Repo == nil {
		return nil, newUpMonError(UpMonErrUnavailable, 0, "upstream monitor is not configured")
	}
	channel, err := s.Repo.GetChannel(ctx, id)
	if err != nil {
		return nil, err
	}
	balances, err := s.Repo.ChannelBalances(ctx, []int64{id})
	if err != nil {
		return nil, err
	}
	if observed, ok := balances[id]; ok {
		channel.LastBalance = observed.Value
		channel.BalanceObservedAt = observed.SampledAt
	}
	defaultInterval, err := s.defaultRefreshInterval(ctx)
	if err != nil {
		return nil, err
	}
	channel.refreshDetails(s.now(), defaultInterval)
	return channel, nil
}

// CreateChannel creates a channel.
func (s *UpMonAdminService) CreateChannel(ctx context.Context, in UpMonAdminChannelInput) (*UpMonAdminChannel, error) {
	if s == nil || s.Repo == nil {
		return nil, newUpMonError(UpMonErrUnavailable, 0, "upstream monitor is not configured")
	}
	if strings.TrimSpace(in.Name) == "" {
		return nil, UpMonAdminError(UpMonAdminErrInvalid, "channel name is required")
	}
	if in.RefreshIntervalSeconds != nil && !validUpMonRefreshInterval(*in.RefreshIntervalSeconds) {
		return nil, UpMonAdminError(UpMonAdminErrInvalid, "invalid refresh interval")
	}
	if err := validateUpMonRecharge(in.RechargeMultiplier, in.RechargeMultiplierMode); err != nil {
		return nil, err
	}
	in.Timezone = strings.TrimSpace(in.Timezone)
	if in.Timezone != "" {
		if _, err := loadUpMonTimezone(in.Timezone); err != nil {
			return nil, UpMonAdminError(UpMonAdminErrInvalid, err.Error())
		}
	}
	return s.Repo.CreateChannel(ctx, in)
}

// UpdateChannel applies a partial update. A zero expectedRevision skips the
// optimistic check; a supplied one must match.
func (s *UpMonAdminService) UpdateChannel(ctx context.Context, id int64, expectedRevision int64, patch UpMonAdminChannelPatch) (*UpMonAdminChannel, error) {
	if s == nil || s.Repo == nil {
		return nil, newUpMonError(UpMonErrUnavailable, 0, "upstream monitor is not configured")
	}
	if patch.RefreshIntervalSeconds != nil && *patch.RefreshIntervalSeconds != nil && !validUpMonRefreshInterval(**patch.RefreshIntervalSeconds) {
		return nil, UpMonAdminError(UpMonAdminErrInvalid, "invalid refresh interval")
	}
	var multiplier *decimal.Decimal
	if patch.RechargeMultiplier != nil {
		multiplier = *patch.RechargeMultiplier
	}
	mode := upMonRechargeMultiplierModeDivide
	if patch.RechargeMultiplierMode != nil {
		mode = *patch.RechargeMultiplierMode
		if mode == "" {
			return nil, UpMonAdminError(UpMonAdminErrInvalid, "invalid recharge multiplier mode")
		}
	}
	if err := validateUpMonRecharge(multiplier, mode); err != nil {
		return nil, err
	}
	if patch.Timezone != nil {
		tz := strings.TrimSpace(*patch.Timezone)
		if tz != "" {
			if _, err := loadUpMonTimezone(tz); err != nil {
				return nil, UpMonAdminError(UpMonAdminErrInvalid, err.Error())
			}
		}
		patch.Timezone = &tz
	}
	return s.Repo.UpdateChannel(ctx, id, expectedRevision, patch)
}

func validateUpMonRecharge(multiplier *decimal.Decimal, mode string) error {
	if mode != "" && mode != upMonRechargeMultiplierModeDivide && mode != upMonRechargeMultiplierModeMultiply {
		return UpMonAdminError(UpMonAdminErrInvalid, "invalid recharge multiplier mode")
	}
	if multiplier != nil && !multiplier.IsPositive() {
		return UpMonAdminError(UpMonAdminErrInvalid, "recharge multiplier must be positive")
	}
	return nil
}

// DeleteChannel removes a channel.
func (s *UpMonAdminService) DeleteChannel(ctx context.Context, id int64) error {
	if s == nil || s.Repo == nil {
		return newUpMonError(UpMonErrUnavailable, 0, "upstream monitor is not configured")
	}
	return s.Repo.DeleteChannel(ctx, id)
}

// UpMonRefreshOutcome is the admin-visible result of a manual refresh.
type UpMonRefreshOutcome struct {
	ChannelID        int64  `json:"channel_id"`
	Accepted         bool   `json:"accepted"`
	Applied          bool   `json:"applied"`
	Merged           bool   `json:"merged"`
	Canceled         bool   `json:"canceled"`
	StoredGeneration int64  `json:"stored_generation"`
	PersistError     string `json:"persist_error,omitempty"`
	// LastSuccessAt is read back from the stored channel row after the
	// refresh was persisted. A failed refresh writes last_error but keeps the
	// previous last_success_at, so this value never moves forward on failure.
	LastSuccessAt     *time.Time `json:"last_success_at,omitempty"`
	LastCheckedAt     *time.Time `json:"last_checked_at,omitempty"`
	NextRefreshAt     *time.Time `json:"next_refresh_at"`
	RefreshStatus     string     `json:"refresh_status"`
	AutoRefreshPaused bool       `json:"auto_refresh_paused"`
	// LastError is the stored channel error text (empty when the refresh had
	// no failing component).
	LastError string `json:"last_error,omitempty"`
}

func (outcome *UpMonRefreshOutcome) readChannel(ch *UpMonAdminChannel, now time.Time, defaultInterval int) {
	if ch == nil {
		return
	}
	ch.refreshDetails(now, defaultInterval)
	outcome.LastSuccessAt = ch.LastSuccessAt
	outcome.LastCheckedAt = ch.LastCheckedAt
	outcome.NextRefreshAt = ch.NextRefreshAt
	outcome.RefreshStatus = ch.RefreshStatus
	outcome.AutoRefreshPaused = ch.AutoRefreshPaused
	outcome.LastError = ch.LastError
}

func (s *UpMonAdminService) expireManualProfit(ctx context.Context, results ...*UpMonRefreshResult) {
	repo, ok := s.Repo.(interface {
		ExpireOpenProfit(context.Context, string) error
	})
	if !ok {
		return
	}
	for _, result := range results {
		if result != nil && result.Applied {
			if err := repo.ExpireOpenProfit(ctx, GroupUsageDate(s.now())); err != nil {
				slog.Warn("upstream_monitor_expire_profit_failed", "err", upMonSanitizeMessage(err.Error()))
			}
			return
		}
	}
}

// RefreshChannel triggers a manual refresh for one channel. A refresh already
// in flight is merged (Merged=true) rather than duplicated, so a double click
// cannot produce two notifications for one采集.
func (s *UpMonAdminService) RefreshChannel(ctx context.Context, channelID int64) (*UpMonRefreshOutcome, error) {
	if s == nil || s.Repo == nil {
		return nil, UpMonAdminError(UpMonAdminErrUnavailable, "upstream monitor is not configured")
	}
	// Confirm the channel exists first: an unknown id is 404, not a silent
	// "nothing to refresh" and not a 503 that hides a bad path.
	channel, err := s.Repo.GetChannel(ctx, channelID)
	if err != nil {
		return nil, err
	}
	if !channel.MonitorEnabled {
		return nil, UpMonAdminError(UpMonAdminErrInvalid, "monitor is disabled")
	}
	if s.Refresh == nil {
		return nil, UpMonAdminError(UpMonAdminErrUnavailable, "refresh service is not configured")
	}
	result, took, err := s.Refresh.RefreshChannel(ctx, uint(channelID))
	if err != nil {
		return nil, UpMonAdminError(UpMonAdminErrUnavailable, "channel refresh is unavailable")
	}
	s.expireManualProfit(ctx, result)
	outcome := &UpMonRefreshOutcome{ChannelID: channelID, Accepted: took}
	if result != nil {
		outcome.Applied = result.Applied
		outcome.Merged = result.Merged
		outcome.Canceled = result.Canceled
		outcome.StoredGeneration = result.StoredGeneration
		outcome.PersistError = result.PersistError
	}
	stored, err := s.Repo.GetChannel(ctx, channelID)
	if err != nil {
		return nil, UpMonAdminError(UpMonAdminErrUnavailable, "refresh status could not be read")
	}
	if result == nil && !stored.MonitorEnabled {
		return nil, UpMonAdminError(UpMonAdminErrInvalid, "monitor is disabled")
	}
	defaultInterval, err := s.defaultRefreshInterval(ctx)
	if err != nil {
		return nil, UpMonAdminError(UpMonAdminErrUnavailable, "refresh status could not be read")
	}
	outcome.readChannel(stored, s.now(), defaultInterval)
	return outcome, nil
}

// RefreshAll triggers one manual cycle over every monitor-enabled channel.
func (s *UpMonAdminService) RefreshAll(ctx context.Context) ([]*UpMonRefreshOutcome, error) {
	if s == nil || s.Repo == nil {
		return nil, UpMonAdminError(UpMonAdminErrUnavailable, "upstream monitor is not configured")
	}
	if s.Refresh == nil {
		return nil, UpMonAdminError(UpMonAdminErrUnavailable, "refresh service is not configured")
	}
	results, err := s.Refresh.RefreshAll(ctx)
	if err != nil {
		return nil, UpMonAdminError(UpMonAdminErrUnavailable, "channel refresh is unavailable")
	}
	s.expireManualProfit(ctx, results...)
	out := make([]*UpMonRefreshOutcome, 0, len(results))
	if len(results) == 0 {
		return out, nil
	}
	stored, err := s.Repo.ListChannels(ctx)
	if err != nil {
		return nil, UpMonAdminError(UpMonAdminErrUnavailable, "refresh status could not be read")
	}
	defaultInterval, err := s.defaultRefreshInterval(ctx)
	if err != nil {
		return nil, UpMonAdminError(UpMonAdminErrUnavailable, "refresh status could not be read")
	}
	channels := make(map[int64]*UpMonAdminChannel, len(stored))
	for i := range stored {
		channels[stored[i].ID] = &stored[i]
	}
	now := s.now()
	for _, result := range results {
		if result == nil {
			continue
		}
		outcome := &UpMonRefreshOutcome{
			ChannelID:        int64(result.ChannelID),
			Accepted:         !result.Merged && (result.LeaseOwner != "" || result.PersistError == ""),
			Merged:           result.Merged,
			Applied:          result.Applied,
			Canceled:         result.Canceled,
			StoredGeneration: result.StoredGeneration,
			PersistError:     result.PersistError,
		}
		outcome.readChannel(channels[outcome.ChannelID], now, defaultInterval)
		out = append(out, outcome)
	}
	return out, nil
}
