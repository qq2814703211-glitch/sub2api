package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// Upstream-monitor statistics (GloryCode 0.3.20, lane up-bind, segment M).
//
// The read side here answers four separate questions and never conflates them:
//  1. what the upstream channel says it spent on a natural day (upmon_daily);
//  2. what this site's accounts cost while bound to a group (usage_logs, using
//     the request-time snapshot columns, never the current account rate);
//  3. which accounts are bound to a group right now (upmon_bindings active);
//  4. what the upstream says a single remote key debited (upmon_daily scope
//     'remote_key'), which is null unless the key has its own observation.
//
// Amounts keep three states: a true zero is a number, "no data" is nil with a
// reason, and nothing is ever coerced into 0 to make a table look full.

const (
	UpmonMoneyUnavailableNoData        = "no_data"
	UpmonMoneyUnavailableNotComparable = "not_comparable"
	UpmonMoneyUnavailableWindowShort   = "window_truncated"
	UpmonMoneyUnavailableUnsupported   = "unsupported"
	UpmonMoneyUnavailableScope         = "scope_mismatch"

	upmonLocalCostNoRequests    = "no_requests"
	upmonLocalCostBeforeBinding = "before_binding"
	upmonLocalCostUnsettled     = "account_stats_unsettled"
	upmonLocalCostQueryFailed   = "query_failed"

	upmonDayLayout = "2006-01-02"
)

// UpmonBindingStatsRow is one account's contribution while bound to a group.
type UpmonBindingStatsRow struct {
	BindingID         int64
	AccountID         int64
	AccountName       string
	GroupID           int64
	GroupName         string
	RemoteKeyID       *int64
	RemoteKeyMasked   string
	StartedAt         time.Time
	EndedAt           *time.Time
	TodayLocalCost    *decimal.Decimal
	SelectedLocalCost *decimal.Decimal
	TotalLocalCost    *decimal.Decimal
	// SelectedDay is the natural day the SelectedLocalCost covers.
	SelectedDay string
	Currency    string
	Timezone    string
	// CoverageStart/CoverageEnd bound the local-cost interval that was actually
	// aggregated, so a caller can tell a short window from a full one.
	CoverageStart      time.Time
	CoverageEnd        time.Time
	LocalNullReason    string
	UpstreamDebit      *decimal.Decimal
	UpstreamNullReason string
}

// UpmonChannelDailyStats is the channel-scope money picture for a window.
type UpmonChannelDailyStats struct {
	ChannelID int64
	Currency  string
	Timezone  string
	FromDay   string
	ToDay     string
	// SpentByDay is the final spend per natural day (last valid cumulative
	// value, never a sum of every sample). Missing days are absent.
	SpentByDay     map[string]*decimal.Decimal
	EstimatedByDay map[string]bool
	NullReasonBy   map[string]string
	// CoverageStart/CoverageEnd are the half-open bounds actually read.
	CoverageStart time.Time
	CoverageEnd   time.Time
}

// UpmonChannelBindingStats is the per-group/per-account picture for the
// bindings endpoint of one channel.
type UpmonChannelBindingStats struct {
	ChannelID int64
	// ActiveAccountCount is the number of distinct accounts bound right now.
	ActiveAccountCount int
	// AccountsByGroup counts distinct bound accounts per group name/id.
	AccountsByGroup map[int64]int
	Rows            []UpmonBindingStatsRow
	History         []UpmonBindingHistoryRow
	Currency        string
	Timezone        string
	SelectedDay     string
	// WindowBound is false when no window was requested; both bounds are then
	// zero and the caller must not present a range.
	WindowBound   bool
	CoverageStart time.Time
	CoverageEnd   time.Time
}

// UpmonBindingHistoryRow describes a closed binding interval.
type UpmonBindingHistoryRow struct {
	BindingID       int64
	AccountID       int64
	AccountName     string
	GroupID         int64
	GroupName       string
	RemoteKeyID     *int64
	RemoteKeyMasked string
	StartedAt       time.Time
	EndedAt         time.Time
}

// ResolveNaturalDayRange converts an inclusive natural-day window in the given
// timezone into a half-open [start, nextDay) instant range. It never silently
// shortens a window: an unparsable bound is an error the caller must surface.
func ResolveNaturalDayRange(timezoneName, fromDay, toDay string) (start, end time.Time, location *time.Location, err error) {
	location, err = loadUpmonLocation(timezoneName)
	if err != nil {
		return time.Time{}, time.Time{}, nil, err
	}
	if strings.TrimSpace(fromDay) == "" || strings.TrimSpace(toDay) == "" {
		return time.Time{}, time.Time{}, nil, errors.New("upmon stats: from and to natural days are required")
	}
	from, err := time.ParseInLocation(upmonDayLayout, fromDay, location)
	if err != nil {
		return time.Time{}, time.Time{}, nil, fmt.Errorf("upmon stats: invalid from day %q: %w", fromDay, err)
	}
	to, err := time.ParseInLocation(upmonDayLayout, toDay, location)
	if err != nil {
		return time.Time{}, time.Time{}, nil, fmt.Errorf("upmon stats: invalid to day %q: %w", toDay, err)
	}
	if to.Before(from) {
		return time.Time{}, time.Time{}, nil, fmt.Errorf("upmon stats: to day %s is before from day %s", toDay, fromDay)
	}
	// Inclusive natural days on both ends => [from 00:00 local, to+1 00:00 local).
	return from, to.AddDate(0, 0, 1), location, nil
}

func loadUpmonLocation(name string) (*time.Location, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return nil, errors.New("upmon stats: timezone is required")
	}
	loc, err := time.LoadLocation(trimmed)
	if err != nil {
		return nil, fmt.Errorf("upmon stats: invalid timezone %q: %w", trimmed, err)
	}
	return loc, nil
}

// naturalDayIn returns the YYYY-MM-DD key an instant falls on in the location.
func naturalDayIn(t time.Time, loc *time.Location) string {
	return t.In(loc).Format(upmonDayLayout)
}

// ChannelDailyStats reads the channel-scope daily rows of a window and reduces
// them to exactly one spend per natural day: the day's final valid cumulative
// value. A day with no row stays absent rather than showing 0, and a day whose
// row is explicitly marked missing keeps its null reason.
func (r *UpstreamMonitorRepository) ChannelDailyStats(ctx context.Context, channelID int64, timezoneName, fromDay, toDay string) (*UpmonChannelDailyStats, error) {
	loc, err := loadUpmonLocation(timezoneName)
	if err != nil {
		return nil, err
	}
	from, err := time.ParseInLocation(upmonDayLayout, fromDay, loc)
	if err != nil {
		return nil, fmt.Errorf("upmon stats: invalid from day %q: %w", fromDay, err)
	}
	to, err := time.ParseInLocation(upmonDayLayout, toDay, loc)
	if err != nil {
		return nil, fmt.Errorf("upmon stats: invalid to day %q: %w", toDay, err)
	}
	if to.Before(from) {
		return nil, fmt.Errorf("upmon stats: to day %s is before from day %s", toDay, fromDay)
	}
	rows, err := r.ListDailyByChannel(ctx, channelID, fromDay, toDay, timezoneName)
	if err != nil {
		return nil, err
	}
	out := &UpmonChannelDailyStats{
		ChannelID:      channelID,
		Timezone:       timezoneName,
		FromDay:        fromDay,
		ToDay:          toDay,
		SpentByDay:     map[string]*decimal.Decimal{},
		EstimatedByDay: map[string]bool{},
		NullReasonBy:   map[string]string{},
		CoverageStart:  from,
		CoverageEnd:    to.AddDate(0, 0, 1),
	}
	for _, row := range rows {
		if row.Scope != "channel" {
			// Remote-key rows are a different scope: never added to the channel
			// total (that would double count the same spend).
			continue
		}
		if out.Currency == "" {
			out.Currency = row.Currency
		}
		// "final" is the last valid cumulative value of the day; fall back to
		// the latest observation only when the day was never finalized.
		value := row.FinalValue
		if value == nil {
			value = row.LatestValue
		}
		if value == nil {
			if row.NullReason != "" {
				out.NullReasonBy[row.BusinessDay] = row.NullReason
			} else {
				out.NullReasonBy[row.BusinessDay] = UpmonMoneyUnavailableNoData
			}
			continue
		}
		copied := *value
		out.SpentByDay[row.BusinessDay] = &copied
		_, out.EstimatedByDay[row.BusinessDay] = (service.UpMonProfitCost{Source: row.Source, Amount: copied}).CostBasis()
	}
	return out, nil
}

// RemoteKeyDailyStats returns the upstream debit a single remote key has on a
// natural day from its own scope='remote_key' row. No row means unknown, not 0.
func (r *UpstreamMonitorRepository) RemoteKeyDailyStats(ctx context.Context, channelID, remoteKeyID int64, timezoneName, day string) (*decimal.Decimal, string, error) {
	rows, err := r.ListDailyByChannel(ctx, channelID, day, day, timezoneName)
	if err != nil {
		return nil, "", err
	}
	for _, row := range rows {
		if row.Scope != "remote_key" || row.RemoteKeyID == nil || *row.RemoteKeyID != remoteKeyID {
			continue
		}
		value := row.FinalValue
		if value == nil {
			value = row.LatestValue
		}
		if value == nil {
			reason := row.NullReason
			if reason == "" {
				reason = UpmonMoneyUnavailableNoData
			}
			return nil, reason, nil
		}
		copied := *value
		return &copied, "", nil
	}
	return nil, UpmonMoneyUnavailableNoData, nil
}

// RemoteKeyDailyStatsBatch returns, for one channel and natural day, every
// remote-key-scope daily row keyed by remote key id. One query replaces the
// per-row RemoteKeyDailyStats reads in the bindings table; a key with no row is
// absent (unknown), not zero.
func (r *UpstreamMonitorRepository) RemoteKeyDailyStatsBatch(ctx context.Context, channelID int64, timezoneName, day string) (map[int64]*decimal.Decimal, map[int64]string, error) {
	values := map[int64]*decimal.Decimal{}
	reasons := map[int64]string{}
	rows, err := r.db.QueryContext(ctx, `
		SELECT remote_key_id, final_value, latest_value, null_reason
		FROM upmon_daily
		WHERE channel_id = $1 AND scope = 'remote_key' AND timezone = $2 AND business_day = $3::date
	`, channelID, timezoneName, day)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			keyID       int64
			finalValue  *decimal.Decimal
			latestValue *decimal.Decimal
			nullReason  string
		)
		if scanErr := rows.Scan(&keyID, &finalValue, &latestValue, &nullReason); scanErr != nil {
			return nil, nil, scanErr
		}
		value := finalValue
		if value == nil {
			value = latestValue
		}
		if value == nil {
			if nullReason == "" {
				nullReason = UpmonMoneyUnavailableNoData
			}
			reasons[keyID] = nullReason
			continue
		}
		copied := *value
		values[keyID] = &copied
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return values, reasons, nil
}

// Use the same request and owner identity as recordAccountStatsIssue. A
// partially priced window has no trustworthy total until the issue is resolved.
const upmonCostAggregate = `CASE WHEN BOOL_OR(EXISTS (
	SELECT 1 FROM ops_error_logs e
	WHERE e.request_id = LEFT(u.request_id, 64) AND e.account_id = u.account_id
	  AND e.api_key_id = u.api_key_id AND e.error_type = 'account_stats_unsettled' AND NOT e.resolved
)) THEN NULL ELSE SUM(` + upmonUsageLocalCost + `) END::text`

// BindingLocalCost aggregates this site's local cost for one account over a
// half-open instant range, using the request-time snapshot columns so a later
// rate change never re-prices earlier requests. The same formula as the
// existing account stats (usage_log_repo_stats.go) is used on purpose.
func (r *accountRepository) BindingLocalCost(ctx context.Context, accountID int64, start, end time.Time) (*decimal.Decimal, int64, error) {
	var costText sql.NullString
	var count int64
	err := scanSingleRow(ctx, r.upmonCostExecutor(ctx), `
		SELECT `+upmonCostAggregate+`,
		       COUNT(*)
		FROM usage_logs u
		WHERE u.account_id = $1 AND COALESCE(u.pricing_at, u.created_at) >= $2 AND COALESCE(u.pricing_at, u.created_at) < $3
	`, []any{accountID, start, end}, &costText, &count)
	if err != nil {
		return nil, 0, err
	}
	if count == 0 || !costText.Valid {
		// No requests at all in the window: the site cost is unknown, not 0.
		return nil, count, nil
	}
	value, parseErr := decimal.NewFromString(costText.String)
	if parseErr != nil {
		return nil, count, parseErr
	}
	return &value, count, nil
}

// BindingLocalCostInBindingInterval aggregates an account's local cost for
// requests that fall inside a binding's own [started, ended) interval, so the
// cost is attributed to the group that was in force at request time.
func (r *accountRepository) BindingLocalCostInBindingInterval(ctx context.Context, accountID, bindingID int64) (*decimal.Decimal, int64, error) {
	var costText sql.NullString
	var count int64
	err := scanSingleRow(ctx, r.upmonCostExecutor(ctx), `
		SELECT `+upmonCostAggregate+`,
		       COUNT(*)
		FROM usage_logs u
		JOIN upmon_bindings b ON b.account_id = u.account_id AND b.id = $2
		WHERE u.account_id = $1
		  AND COALESCE(u.pricing_at, u.created_at) >= b.started_at
		  AND (b.ended_at IS NULL OR COALESCE(u.pricing_at, u.created_at) < b.ended_at)
	`, []any{accountID, bindingID}, &costText, &count)
	if err != nil {
		return nil, 0, err
	}
	if count == 0 || !costText.Valid {
		return nil, count, nil
	}
	value, parseErr := decimal.NewFromString(costText.String)
	if parseErr != nil {
		return nil, count, parseErr
	}
	return &value, count, nil
}

// UpmonBindingWindowCost holds the amount or unavailability reason for each
// local-cost window shown by the admin bindings table.
type UpmonBindingWindowCost struct {
	Today                  *decimal.Decimal
	Selected               *decimal.Decimal
	Total                  *decimal.Decimal
	AccountTotal           *decimal.Decimal
	TodayNullReason        string
	SelectedNullReason     string
	TotalNullReason        string
	AccountTotalNullReason string
	Unsettled              bool
}

func scanWindowCosts(rows *sql.Rows) (map[int64]*decimal.Decimal, error) {
	out := map[int64]*decimal.Decimal{}
	for rows.Next() {
		var (
			bindingID int64
			costText  sql.NullString
			count     int64
		)
		if err := rows.Scan(&bindingID, &costText, &count); err != nil {
			return nil, err
		}
		if count == 0 {
			continue
		}
		if !costText.Valid {
			out[bindingID] = nil
			continue
		}
		value, parseErr := decimal.NewFromString(costText.String)
		if parseErr != nil {
			return nil, parseErr
		}
		out[bindingID] = &value
	}
	return out, rows.Err()
}

const upmonUsageLocalCost = `COALESCE(u.account_stats_cost, u.total_cost) * COALESCE(u.account_rate_multiplier, 1)`

func (r *accountRepository) upmonCostExecutor(ctx context.Context) sqlExecutor {
	if tx := dbent.TxFromContext(ctx); tx != nil {
		return tx.Client()
	}
	if r.sql == nil {
		return r.client
	}
	return r.sql
}

// BindingWindowCosts clips each window to the active binding. AccountTotal
// includes earlier bindings and unbound history. The correlated aggregate
// reads each account once and shares a snapshot across all four windows.
// The uncorrelated IN lets PostgreSQL hash unsettled request identities once.
func (r *accountRepository) BindingWindowCosts(ctx context.Context, channelID int64, todayStart, todayEnd, dayStart, dayEnd, now time.Time) (map[int64]UpmonBindingWindowCost, error) {
	rows, err := r.upmonCostExecutor(ctx).QueryContext(ctx, `
		SELECT b.id, b.started_at, cost.*
		FROM upmon_bindings b
		JOIN accounts acc ON acc.id = b.account_id AND acc.deleted_at IS NULL
		CROSS JOIN LATERAL (
			SELECT SUM(`+upmonUsageLocalCost+`) FILTER (WHERE w.today AND w.active) AS today,
			       SUM(`+upmonUsageLocalCost+`) FILTER (WHERE w.selected AND w.active) AS selected,
			       SUM(`+upmonUsageLocalCost+`) FILTER (WHERE w.active) AS binding,
			       SUM(`+upmonUsageLocalCost+`) AS account,
			       COUNT(*) FILTER (WHERE w.today AND w.active) AS today_requests,
			       COUNT(*) FILTER (WHERE w.selected AND w.active) AS selected_requests,
			       COUNT(*) FILTER (WHERE w.active) AS binding_requests,
			       COUNT(*) AS account_requests,
			       COUNT(*) FILTER (WHERE w.today AND NOT w.active) > 0 AS today_has_prebinding_requests,
			       COUNT(*) FILTER (WHERE w.selected AND NOT w.active) > 0 AS selected_has_prebinding_requests,
			       COALESCE(BIT_OR(CASE WHEN (LEFT(u.request_id, 64), u.account_id, u.api_key_id) IN (
			           SELECT e.request_id, e.account_id, e.api_key_id
			           FROM ops_error_logs e
			           WHERE e.error_type = 'account_stats_unsettled' AND NOT e.resolved
			       ) THEN
			           8 | CASE WHEN w.today AND w.active THEN 1 ELSE 0 END
			             | CASE WHEN w.selected AND w.active THEN 2 ELSE 0 END
			             | CASE WHEN w.active THEN 4 ELSE 0 END
			           ELSE 0 END), 0) AS unsettled_windows
			FROM usage_logs u
			CROSS JOIN LATERAL (SELECT
				COALESCE(u.pricing_at, u.created_at) >= $2::timestamptz
				  AND COALESCE(u.pricing_at, u.created_at) < $3::timestamptz AS today,
				COALESCE(u.pricing_at, u.created_at) >= $4::timestamptz
				  AND COALESCE(u.pricing_at, u.created_at) < $5::timestamptz AS selected,
				COALESCE(u.pricing_at, u.created_at) >= b.started_at AS active
			) w
			WHERE u.account_id = b.account_id AND COALESCE(u.pricing_at, u.created_at) < $6::timestamptz
		) cost
		WHERE b.channel_id = $1 AND b.ended_at IS NULL
	`, channelID, todayStart, todayEnd, dayStart, dayEnd, now)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[int64]UpmonBindingWindowCost{}
	for rows.Next() {
		var id int64
		var startedAt time.Time
		var costs UpmonBindingWindowCost
		var todayRequests, selectedRequests, bindingRequests, accountRequests int64
		var todayPrebinding, selectedPrebinding bool
		var unsettled int
		if err := rows.Scan(&id, &startedAt, &costs.Today, &costs.Selected, &costs.Total, &costs.AccountTotal,
			&todayRequests, &selectedRequests, &bindingRequests, &accountRequests,
			&todayPrebinding, &selectedPrebinding, &unsettled); err != nil {
			return nil, err
		}
		// The SQL sets one bit per window and evaluates the unsettled lookup
		// only once per usage row, even when it falls in several windows.
		costs.Unsettled = unsettled != 0
		costs.Today, costs.TodayNullReason = bindingWindowAmount(costs.Today, todayRequests, todayPrebinding || !startedAt.Before(todayEnd), unsettled&1 != 0)
		costs.Selected, costs.SelectedNullReason = bindingWindowAmount(costs.Selected, selectedRequests, selectedPrebinding || !startedAt.Before(dayEnd), unsettled&2 != 0)
		costs.Total, costs.TotalNullReason = bindingWindowAmount(costs.Total, bindingRequests, false, unsettled&4 != 0)
		costs.AccountTotal, costs.AccountTotalNullReason = bindingWindowAmount(costs.AccountTotal, accountRequests, false, unsettled&8 != 0)
		out[id] = costs
	}
	return out, rows.Err()
}

func bindingWindowAmount(amount *decimal.Decimal, requests int64, beforeBinding, unsettled bool) (*decimal.Decimal, string) {
	switch {
	case unsettled:
		return nil, upmonLocalCostUnsettled
	case amount != nil:
		return amount, ""
	case requests > 0:
		return nil, UpmonMoneyUnavailableNoData
	case beforeBinding:
		return nil, upmonLocalCostBeforeBinding
	default:
		return nil, upmonLocalCostNoRequests
	}
}

// ClosedBindingCosts returns the interval-local cost of every closed binding of
// a channel in one statement, keyed by binding id.
func (r *accountRepository) ClosedBindingCosts(ctx context.Context, channelID int64) (map[int64]*decimal.Decimal, error) {
	rows, err := r.upmonCostExecutor(ctx).QueryContext(ctx, `
		SELECT b.id,
		       `+upmonCostAggregate+`,
		       COUNT(u.id)
		FROM upmon_bindings b
		JOIN accounts acc ON acc.id = b.account_id
		LEFT JOIN usage_logs u ON u.account_id = b.account_id
			AND COALESCE(u.pricing_at, u.created_at) >= b.started_at
			AND COALESCE(u.pricing_at, u.created_at) < COALESCE(b.ended_at,acc.deleted_at)
		WHERE b.channel_id = $1 AND COALESCE(b.ended_at,acc.deleted_at) IS NOT NULL
		GROUP BY b.id
	`, channelID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanWindowCosts(rows)
}

// ChannelBindingStats reads active and closed intervals from the same snapshot
// so a rebind during the read cannot put one interval in both lists.
func (r *UpstreamMonitorRepository) ChannelBindingStats(ctx context.Context, channelID int64, timezoneName, day string, today time.Time) (*UpmonChannelBindingStats, error) {
	if day == "" {
		day = naturalDayIn(today, mustLoadUpmonLocation(timezoneName))
	}
	loc, err := loadUpmonLocation(timezoneName)
	if err != nil {
		return nil, err
	}
	dayStart, err := time.ParseInLocation(upmonDayLayout, day, loc)
	if err != nil {
		return nil, fmt.Errorf("upmon stats: invalid day %q: %w", day, err)
	}
	dayEnd := dayStart.AddDate(0, 0, 1)
	todayStart, err := time.ParseInLocation(upmonDayLayout, naturalDayIn(today, loc), loc)
	if err != nil {
		return nil, err
	}
	todayEnd := todayStart.AddDate(0, 0, 1)

	currency := r.channelCurrency(ctx, channelID)
	out := &UpmonChannelBindingStats{
		ChannelID:       channelID,
		AccountsByGroup: map[int64]int{},
		Currency:        currency,
		Timezone:        timezoneName,
		SelectedDay:     day,
		CoverageStart:   dayStart,
		CoverageEnd:     dayEnd,
		WindowBound:     true,
	}
	rows, err := upmonBindingReadExecutor(ctx, r.db).QueryContext(ctx, `
		SELECT b.id, b.account_id, COALESCE(a.name, ''), b.group_id, COALESCE(g.name, ''),
		       b.remote_key_id, COALESCE(k.masked_ref, ''), b.started_at, COALESCE(b.ended_at, a.deleted_at)
		FROM upmon_bindings b
		JOIN upmon_groups g ON g.id = b.group_id AND g.channel_id = b.channel_id
		LEFT JOIN upmon_remote_keys k ON k.id = b.remote_key_id AND k.channel_id = b.channel_id
		JOIN accounts a ON a.id = b.account_id
		WHERE b.channel_id = $1
		ORDER BY b.started_at ASC, b.id ASC
	`, channelID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	seenAccounts := map[int64]struct{}{}
	for rows.Next() {
		var (
			bindingID, accountID, groupID  int64
			accountName, groupName, masked string
			remoteKeyID                    *int64
			startedAt                      time.Time
			endedAt                        *time.Time
		)
		if scanErr := rows.Scan(&bindingID, &accountID, &accountName, &groupID, &groupName,
			&remoteKeyID, &masked, &startedAt, &endedAt); scanErr != nil {
			return nil, scanErr
		}
		if endedAt != nil {
			out.History = append(out.History, UpmonBindingHistoryRow{
				BindingID: bindingID, AccountID: accountID, AccountName: accountName,
				GroupID: groupID, GroupName: groupName, RemoteKeyID: remoteKeyID, RemoteKeyMasked: masked,
				StartedAt: startedAt, EndedAt: *endedAt,
			})
			continue
		}
		if _, dup := seenAccounts[accountID]; dup {
			continue
		}
		seenAccounts[accountID] = struct{}{}
		out.ActiveAccountCount++
		out.AccountsByGroup[groupID]++
		row := UpmonBindingStatsRow{
			BindingID:       bindingID,
			AccountID:       accountID,
			AccountName:     accountName,
			GroupID:         groupID,
			GroupName:       groupName,
			RemoteKeyID:     remoteKeyID,
			RemoteKeyMasked: masked,
			StartedAt:       startedAt,
			EndedAt:         endedAt,
			Currency:        currency,
			Timezone:        timezoneName,
			SelectedDay:     day,
			CoverageStart:   startedAt,
			CoverageEnd:     todayEnd,
		}
		out.Rows = append(out.Rows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	_ = rows.Close()
	sortBindingStatsRows(out.Rows)
	return out, nil
}

func mustLoadUpmonLocation(name string) *time.Location {
	loc, err := loadUpmonLocation(name)
	if err != nil {
		return time.UTC
	}
	return loc
}

func (r *UpstreamMonitorRepository) channelCurrency(ctx context.Context, channelID int64) string {
	var cur string
	err := scanSingleRow(ctx, upmonBindingReadExecutor(ctx, r.db), `SELECT COALESCE(currency, '') FROM upmon_channels WHERE id = $1`, []any{channelID}, &cur)
	if err != nil {
		return ""
	}
	return cur
}

// sortBindingStatsRows orders rows deterministically for the API response.
func sortBindingStatsRows(rows []UpmonBindingStatsRow) {
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].GroupID != rows[j].GroupID {
			return rows[i].GroupID < rows[j].GroupID
		}
		return rows[i].AccountID < rows[j].AccountID
	})
}
