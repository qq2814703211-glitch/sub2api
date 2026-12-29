package repository

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lib/pq"
	"github.com/shopspring/decimal"
	"golang.org/x/sync/singleflight"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

var upmonBindingCostStateSQL = `
	SELECT ` + upmonRefreshIntervalSQL + `,
	       state.invalidation_epoch, state.retained_from,
	       state.closed_before::text, state.timezone_name
	FROM (SELECT 1 AS id) singleton
	LEFT JOIN usage_key_daily_state state USING (id)
`

const (
	upmonBindingCostCacheEntries = 128
	upmonBindingCostCacheSpans   = 2048
	// The site interval can be configured for much longer than a backfill should take to appear.
	upmonBindingCostCacheMaxAge = 5 * time.Minute
	// A regressed watermark can leave months of raw data. Keep that out of the
	// materialized live query, while allowing a few days of normal rollover.
	upmonBindingCostRecentMaxAge = 72 * time.Hour
)

func upmonBindingReadExecutor(ctx context.Context, db sqlExecutor) sqlExecutor {
	if tx := dbent.TxFromContext(ctx); tx != nil {
		return tx.Client()
	}
	return db
}

type upmonBindingCostSpan struct {
	id, accountID       int64
	startedAt, from, to time.Time
}

type upmonBindingCostAmounts struct {
	bound, account                 *decimal.Decimal
	boundRequests, accountRequests int64
}

func (a upmonBindingCostAmounts) add(b upmonBindingCostAmounts) upmonBindingCostAmounts {
	return upmonBindingCostAmounts{
		bound: addUpmonBindingCost(a.bound, b.bound), account: addUpmonBindingCost(a.account, b.account),
		boundRequests: a.boundRequests + b.boundRequests, accountRequests: a.accountRequests + b.accountRequests,
	}
}

func addUpmonBindingCost(a, b *decimal.Decimal) *decimal.Decimal {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	sum := a.Add(*b)
	return &sum
}

type upmonBindingCostCachePolicy struct {
	ttl          time.Duration
	usageEpoch   int64
	retainedFrom time.Time
	closedBefore time.Time
}

type upmonBindingCostCacheKey struct {
	channelID          int64
	closed             bool
	bindingHistoryOnly bool
}

type upmonBindingCostCacheEntry struct {
	spans               []upmonBindingCostSpan
	amounts             []upmonBindingCostAmounts
	loadedAt, expiresAt time.Time
	usageEpoch          int64
	retainedFrom        time.Time
	closedBefore        time.Time
}

type upmonBindingCostCache struct {
	mu      sync.Mutex
	entries map[upmonBindingCostCacheKey]upmonBindingCostCacheEntry
	loads   singleflight.Group
}

func (c *upmonBindingCostCache) fresh(key upmonBindingCostCacheKey, policy upmonBindingCostCachePolicy) upmonBindingCostCacheEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[key]
	now := time.Now()
	if now.Before(entry.expiresAt) && now.Before(entry.loadedAt.Add(policy.ttl)) &&
		entry.usageEpoch == policy.usageEpoch && entry.retainedFrom.Equal(policy.retainedFrom) &&
		entry.closedBefore.Equal(policy.closedBefore) {
		return entry
	}
	return upmonBindingCostCacheEntry{}
}

func (c *upmonBindingCostCache) load(ctx context.Context, q sqlQueryer, key upmonBindingCostCacheKey, spans []upmonBindingCostSpan, policy upmonBindingCostCachePolicy) ([]upmonBindingCostAmounts, error) {
	if len(spans) == 0 {
		return nil, nil
	}
	if entry := c.fresh(key, policy); slices.Equal(entry.spans, spans) {
		return entry.amounts, nil
	}
	var flightKey strings.Builder
	fmt.Fprintf(&flightKey, "%d/%t/%t/%d/%s/%s", key.channelID, key.closed, key.bindingHistoryOnly, policy.usageEpoch,
		policy.retainedFrom.Format(time.RFC3339Nano), policy.closedBefore.Format(time.RFC3339Nano))
	for _, span := range spans {
		fmt.Fprintf(&flightKey, "/%d/%d/%s/%s/%s", span.id, span.accountID, span.startedAt.Format(time.RFC3339Nano), span.from.Format(time.RFC3339Nano), span.to.Format(time.RFC3339Nano))
	}
	result := c.loads.DoChan(flightKey.String(), func() (any, error) {
		entry := c.fresh(key, policy)
		if slices.Equal(entry.spans, spans) {
			return entry.amounts, nil
		}
		queryCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		loadedAt := time.Now()
		amounts, reused, err := readUpmonBindingCostMisses(queryCtx, q, spans, policy.closedBefore, entry)
		if err != nil {
			return nil, err
		}
		expiresAt := loadedAt.Add(policy.ttl)
		if reused {
			loadedAt, expiresAt = entry.loadedAt, entry.expiresAt
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.entries == nil {
			c.entries = make(map[upmonBindingCostCacheKey]upmonBindingCostCacheEntry)
		}
		if current, exists := c.entries[key]; exists && loadedAt.Before(current.loadedAt) {
			return amounts, nil
		}
		if _, exists := c.entries[key]; !exists && len(c.entries) >= upmonBindingCostCacheEntries {
			var oldestKey upmonBindingCostCacheKey
			var oldest time.Time
			for candidate, entry := range c.entries {
				if oldest.IsZero() || entry.loadedAt.Before(oldest) {
					oldestKey, oldest = candidate, entry.loadedAt
				}
			}
			delete(c.entries, oldestKey)
		}
		c.entries[key] = upmonBindingCostCacheEntry{
			spans: spans, amounts: amounts, loadedAt: loadedAt, expiresAt: expiresAt,
			usageEpoch: policy.usageEpoch, retainedFrom: policy.retainedFrom, closedBefore: policy.closedBefore,
		}
		return amounts, nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case out := <-result:
		if out.Err != nil {
			if out.Shared && ctx.Err() == nil {
				// A canceled request can roll back its own snapshot during a shared load.
				return readUpmonBindingCostAmounts(ctx, q, spans, time.Time{}, &policy.closedBefore, upmonBindingPricingAmountsSQL)
			}
			return nil, out.Err
		}
		amounts, ok := out.Val.([]upmonBindingCostAmounts)
		if !ok {
			return nil, fmt.Errorf("unexpected binding cost result %T", out.Val)
		}
		return amounts, nil
	}
}

// Keep still-valid spans when a binding changes without extending their expiry.
func readUpmonBindingCostMisses(ctx context.Context, q sqlQueryer, spans []upmonBindingCostSpan, boundary time.Time, entry upmonBindingCostCacheEntry) ([]upmonBindingCostAmounts, bool, error) {
	if len(entry.spans) == 0 {
		amounts, err := readUpmonBindingCostAmounts(ctx, q, spans, time.Time{}, &boundary, upmonBindingPricingAmountsSQL)
		return amounts, false, err
	}
	bySpan := make(map[upmonBindingCostSpan]upmonBindingCostAmounts, len(entry.spans))
	for i, span := range entry.spans {
		bySpan[span] = entry.amounts[i]
	}
	amounts := make([]upmonBindingCostAmounts, len(spans))
	var missing []upmonBindingCostSpan
	var indexes []int
	for i, span := range spans {
		if amount, ok := bySpan[span]; ok {
			amounts[i] = amount
			continue
		}
		missing = append(missing, span)
		indexes = append(indexes, i)
	}
	loaded, err := readUpmonBindingCostAmounts(ctx, q, missing, time.Time{}, &boundary, upmonBindingPricingAmountsSQL)
	if err != nil {
		return nil, false, err
	}
	for i, index := range indexes {
		amounts[index] = loaded[i]
	}
	return amounts, len(missing) < len(spans), nil
}

func (c *upmonBindingCostCache) read(ctx context.Context, q sqlQueryer, key upmonBindingCostCacheKey, spans []upmonBindingCostSpan, policy upmonBindingCostCachePolicy, now time.Time) ([]upmonBindingCostAmounts, error) {
	closed, boundary, err := c.readClosed(ctx, q, key, spans, policy)
	if err != nil {
		return nil, err
	}
	live, err := readUpmonBindingCostRemainder(ctx, q, spans, boundary, now)
	if err != nil {
		return nil, err
	}
	for i, historical := range closed {
		live[i] = historical.add(live[i])
	}
	return live, nil
}

func (c *upmonBindingCostCache) readClosed(ctx context.Context, q sqlQueryer, key upmonBindingCostCacheKey, spans []upmonBindingCostSpan, policy upmonBindingCostCachePolicy) ([]upmonBindingCostAmounts, time.Time, error) {
	if policy.ttl <= 0 || policy.closedBefore.IsZero() || len(spans) > upmonBindingCostCacheSpans {
		return nil, time.Time{}, nil
	}
	amounts, err := c.load(ctx, q, key, spans, policy)
	return amounts, policy.closedBefore, err
}

// A request priced within a cached binding can finish after the watermark.
// For a recent watermark, use account and creation time to select candidates
// before applying the pricing-time boundaries of each span.
func readUpmonBindingCostRemainder(ctx context.Context, q sqlQueryer, spans []upmonBindingCostSpan, boundary, now time.Time) ([]upmonBindingCostAmounts, error) {
	query := upmonBindingPricingAmountsSQL
	if !boundary.IsZero() && now.Sub(boundary) <= upmonBindingCostRecentMaxAge {
		query = upmonBindingRecentAmountsSQL
	}
	return readUpmonBindingCostAmounts(ctx, q, spans, boundary, nil, query)
}

const upmonBindingCostWindowsSQL = `unnest($1::bigint[], $2::timestamptz[], $3::timestamptz[], $4::timestamptz[])
	 WITH ORDINALITY AS w(account_id, started_at, from_at, to_at, ord)`

// Keep the covering-index path for pricing windows and closed history.
const upmonBindingPricingAmountsSQL = `
	SELECT cost.*
	FROM ` + upmonBindingCostWindowsSQL + `
	CROSS JOIN LATERAL (
		SELECT SUM(priced.amount) FILTER (WHERE priced.bound), SUM(priced.amount),
		       COUNT(*) FILTER (WHERE priced.bound), COUNT(*)
		FROM usage_logs u
		CROSS JOIN LATERAL (SELECT ` + upmonUsageLocalCost + ` AS amount,
		                      COALESCE(u.pricing_at, u.created_at) >= w.started_at AS bound) priced
		WHERE u.account_id = w.account_id AND COALESCE(u.pricing_at, u.created_at) >= w.from_at
		  AND COALESCE(u.pricing_at, u.created_at) < w.to_at
		  AND u.created_at >= $5::timestamptz
		  AND u.created_at < COALESCE($6::timestamptz, 'infinity'::timestamptz)
	) cost
	ORDER BY w.ord
`

const upmonBindingRecentAmountsSQL = `
	WITH recent AS MATERIALIZED (
		SELECT u.account_id, COALESCE(u.pricing_at, u.created_at) AS priced_at,
		       ` + upmonUsageLocalCost + ` AS amount
		FROM usage_logs u
		WHERE u.account_id = ANY($1::bigint[])
		  AND u.created_at >= $5::timestamptz
		  AND u.created_at < COALESCE($6::timestamptz, 'infinity'::timestamptz)
	)
	SELECT SUM(r.amount) FILTER (WHERE r.priced_at >= w.started_at), SUM(r.amount),
	       COUNT(r.account_id) FILTER (WHERE r.priced_at >= w.started_at), COUNT(r.account_id)
	FROM ` + upmonBindingCostWindowsSQL + `
	LEFT JOIN recent r ON r.account_id = w.account_id AND r.priced_at >= w.from_at AND r.priced_at < w.to_at
	GROUP BY w.ord
	ORDER BY w.ord
`

func readUpmonBindingCostAmounts(ctx context.Context, q sqlQueryer, spans []upmonBindingCostSpan, createdFrom time.Time, createdBefore *time.Time, query string) ([]upmonBindingCostAmounts, error) {
	amounts := make([]upmonBindingCostAmounts, len(spans))
	if len(spans) == 0 {
		return amounts, nil
	}
	accounts := make([]int64, 0, len(spans))
	starts, froms, tos := make([]string, 0, len(spans)), make([]string, 0, len(spans)), make([]string, 0, len(spans))
	indexes := make([]int, 0, len(spans))
	for i, span := range spans {
		if !span.from.IsZero() && !span.from.Before(span.to) {
			continue
		}
		indexes = append(indexes, i)
		accounts = append(accounts, span.accountID)
		starts = append(starts, span.startedAt.Format(time.RFC3339Nano))
		from := "-infinity"
		if !span.from.IsZero() {
			from = span.from.Format(time.RFC3339Nano)
		}
		froms = append(froms, from)
		tos = append(tos, span.to.Format(time.RFC3339Nano))
	}
	if len(indexes) == 0 {
		return amounts, nil
	}
	creationFloor := "-infinity"
	if !createdFrom.IsZero() {
		creationFloor = createdFrom.Format(time.RFC3339Nano)
	}
	rows, err := q.QueryContext(ctx, query, pq.Array(accounts), pq.Array(starts), pq.Array(froms), pq.Array(tos), creationFloor, createdBefore)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	count := 0
	for rows.Next() {
		if count == len(indexes) {
			return nil, fmt.Errorf("upmon: expected %d cost windows, got extra rows", len(indexes))
		}
		amount := &amounts[indexes[count]]
		if err := rows.Scan(&amount.bound, &amount.account, &amount.boundRequests, &amount.accountRequests); err != nil {
			return nil, err
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if count != len(indexes) {
		return nil, fmt.Errorf("upmon: expected %d cost windows, got %d", len(indexes), count)
	}
	return amounts, nil
}

// Resolve incidents from the small unsettled set through the request/key index.
// Both request ID columns are varchar(64). Read this independently of cached
// amounts so a new or resolved incident is visible as soon as it commits.
func readUpmonBindingCostIncidents(ctx context.Context, q sqlQueryer, active []UpmonBindingStatsRow, closed []service.UpMonAdminBindingHistoryRow) (map[int64][]time.Time, error) {
	accounts := make([]int64, 0, len(active)+len(closed))
	seen := make(map[int64]bool, cap(accounts))
	for _, row := range active {
		accounts = append(accounts, row.AccountID)
		seen[row.AccountID] = true
	}
	for _, row := range closed {
		if !seen[row.AccountID] {
			accounts = append(accounts, row.AccountID)
			seen[row.AccountID] = true
		}
	}
	rows, err := q.QueryContext(ctx, `
		SELECT e.account_id, COALESCE(u.pricing_at, u.created_at)
		FROM ops_error_logs e
		JOIN usage_logs u ON u.request_id = e.request_id AND u.api_key_id = e.api_key_id AND u.account_id = e.account_id
		WHERE e.error_type = 'account_stats_unsettled' AND NOT e.resolved AND e.account_id = ANY($1::bigint[])
	`, pq.Array(accounts))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make(map[int64][]time.Time)
	for rows.Next() {
		var accountID int64
		var at time.Time
		if err := rows.Scan(&accountID, &at); err != nil {
			return nil, err
		}
		out[accountID] = append(out[accountID], at)
	}
	return out, rows.Err()
}

func (w upmonBindingCostSpan) unsettled(incidents []time.Time) bool {
	for _, at := range incidents {
		if !at.Before(w.from) && at.Before(w.to) {
			return true
		}
	}
	return false
}

func (a *UpMonAdminRepositoryAdapter) bindingCosts(ctx context.Context, snapshot *sql.Tx, channelID int64, active []UpmonBindingStatsRow, history []service.UpMonAdminBindingHistoryRow, todayStart, todayEnd, dayStart, dayEnd, now time.Time) (map[int64]UpmonBindingWindowCost, error) {
	if a.Account == nil || len(active)+len(history) == 0 {
		return nil, nil
	}
	includeAccountHistory := service.UpMonIncludeAccountHistory(ctx)
	var q sqlQueryer
	var policy upmonBindingCostCachePolicy
	if snapshot != nil {
		q = snapshot
	} else if account, ok := a.Account.(*accountRepository); ok && !includeAccountHistory {
		q = account.upmonCostExecutor(ctx)
	}
	// Injected sources and existing full-history transactional reads retain their cost contract.
	if q == nil || now.Before(todayStart) || !now.Before(todayEnd) {
		source := a.Account
		if snapshot != nil {
			source = &accountRepository{sql: snapshot}
		}
		var costs map[int64]UpmonBindingWindowCost
		var err error
		if len(active) > 0 {
			costs, err = source.BindingWindowCosts(ctx, channelID, todayStart, todayEnd, dayStart, dayEnd, now)
			if !includeAccountHistory {
				costs = maps.Clone(costs)
				for id, cost := range costs {
					cost.AccountTotal, cost.AccountTotalNullReason = nil, ""
					cost.Unsettled = cost.TotalNullReason == upmonLocalCostUnsettled
					costs[id] = cost
				}
			}
		}
		if len(history) > 0 {
			closedCosts, closedErr := source.ClosedBindingCosts(ctx, channelID)
			applyUpmonClosedBindingCosts(history, closedCosts, closedErr)
		}
		return costs, err
	}

	if snapshot != nil {
		policy = readUpmonBindingCostCachePolicy(ctx, snapshot)
	}
	activeAmounts, activeErr := a.readActiveBindingCostAmounts(ctx, q, channelID, policy, active, todayStart, todayEnd, dayStart, dayEnd, now, includeAccountHistory)
	spans := make([]upmonBindingCostSpan, 0, len(history))
	var amounts []upmonBindingCostAmounts
	var closedErr error
	if len(history) > 0 {
		for _, row := range history {
			spans = append(spans, upmonBindingCostSpan{
				id: row.BindingID, accountID: row.AccountID, startedAt: row.StartedAt.UTC(),
				from: row.StartedAt.UTC(), to: row.EndedAt.UTC(),
			})
		}
		amounts, closedErr = a.bindingCostCache.read(ctx, q, upmonBindingCostCacheKey{channelID: channelID, closed: true}, spans, policy, now)
	}
	incidents, err := readUpmonBindingCostIncidents(ctx, q, active, history)
	if err != nil {
		applyUpmonClosedBindingCosts(history, nil, err)
		return nil, err
	}
	if len(history) > 0 {
		closedCosts := make(map[int64]*decimal.Decimal, len(amounts))
		for i, amount := range amounts {
			span := spans[i]
			if span.unsettled(incidents[span.accountID]) {
				closedCosts[span.id] = nil
			} else if amount.boundRequests > 0 {
				closedCosts[span.id] = amount.bound
			}
		}
		applyUpmonClosedBindingCosts(history, closedCosts, closedErr)
	}
	if activeErr != nil {
		return nil, activeErr
	}
	return activeAmounts.costs(incidents, todayEnd, dayEnd, includeAccountHistory), nil
}

func readUpmonBindingCostCachePolicy(ctx context.Context, q sqlQueryer) upmonBindingCostCachePolicy {
	var seconds int
	var epoch sql.NullInt64
	var retained sql.NullTime
	var closed, timezoneName sql.NullString
	err := scanSingleRow(ctx, q, upmonBindingCostStateSQL, nil, &seconds, &epoch, &retained, &closed, &timezoneName)
	if err != nil || !epoch.Valid || !retained.Valid || !closed.Valid || !timezoneName.Valid {
		return upmonBindingCostCachePolicy{}
	}
	loc, err := time.LoadLocation(strings.TrimSpace(timezoneName.String))
	if err != nil {
		return upmonBindingCostCachePolicy{}
	}
	day, err := time.Parse(time.DateOnly, closed.String)
	if err != nil {
		return upmonBindingCostCachePolicy{}
	}
	boundary := service.UpMonBusinessDayStart(day, loc).UTC()
	if !boundary.After(retained.Time) {
		return upmonBindingCostCachePolicy{}
	}
	return upmonBindingCostCachePolicy{
		ttl: min(time.Duration(seconds)*time.Second, upmonBindingCostCacheMaxAge), usageEpoch: epoch.Int64,
		retainedFrom: retained.Time.UTC(), closedBefore: boundary,
	}
}

type upmonActiveBindingCostAmounts struct {
	account, today, selected              upmonBindingCostSpan
	combined, todayAmount, selectedAmount upmonBindingCostAmounts
}

type upmonActiveBindingCostWindows []upmonActiveBindingCostAmounts

func (a *UpMonAdminRepositoryAdapter) readActiveBindingCostAmounts(ctx context.Context, q sqlQueryer, channelID int64, policy upmonBindingCostCachePolicy, active []UpmonBindingStatsRow, todayStart, todayEnd, dayStart, dayEnd, now time.Time, includeAccountHistory bool) (upmonActiveBindingCostWindows, error) {
	if len(active) == 0 {
		return nil, nil
	}
	history := make([]upmonBindingCostSpan, 0, len(active))
	live := make([]upmonBindingCostSpan, 0, 2*len(active))
	for _, row := range active {
		span := upmonBindingCostSpan{id: row.BindingID, accountID: row.AccountID, startedAt: row.StartedAt.UTC(), to: todayStart.UTC()}
		if !includeAccountHistory {
			span.from = span.startedAt
		}
		history = append(history, span)
		span.from, span.to = todayStart.UTC(), now.UTC()
		live = append(live, span)
	}
	sameDay := todayStart.Equal(dayStart) && todayEnd.Equal(dayEnd)
	if !sameDay {
		for _, span := range history {
			end := dayEnd
			if now.Before(end) {
				end = now
			}
			span.from, span.to = dayStart.UTC(), end.UTC()
			live = append(live, span)
		}
	}
	historyAmounts, err := a.bindingCostCache.read(ctx, q, upmonBindingCostCacheKey{channelID: channelID, bindingHistoryOnly: !includeAccountHistory}, history, policy, now)
	if err != nil {
		return nil, err
	}
	liveAmounts, err := readUpmonBindingCostAmounts(ctx, q, live, time.Time{}, nil, upmonBindingPricingAmountsSQL)
	if err != nil {
		return nil, err
	}
	out := make(upmonActiveBindingCostWindows, len(active))
	for i := range active {
		today, selected := liveAmounts[i], liveAmounts[i]
		selectedSpan := live[i]
		if !sameDay {
			selected = liveAmounts[len(active)+i]
			selectedSpan = live[len(active)+i]
		}
		accountSpan := history[i]
		accountSpan.to = now
		combined := historyAmounts[i].add(today)
		out[i] = upmonActiveBindingCostAmounts{
			account: accountSpan, today: live[i], selected: selectedSpan,
			combined: combined, todayAmount: today, selectedAmount: selected,
		}
	}
	return out, nil
}

func (windows upmonActiveBindingCostWindows) costs(incidents map[int64][]time.Time, todayEnd, dayEnd time.Time, includeAccountHistory bool) map[int64]UpmonBindingWindowCost {
	out := make(map[int64]UpmonBindingWindowCost, len(windows))
	for _, row := range windows {
		pending := incidents[row.account.accountID]
		bindingUnsettled := unsettledUpmonActiveCost(row.account, pending)
		today, selected, combined := row.todayAmount, row.selectedAmount, row.combined
		var cost UpmonBindingWindowCost
		cost.Today, cost.TodayNullReason = bindingWindowAmount(today.bound, today.boundRequests,
			today.accountRequests > today.boundRequests || !row.account.startedAt.Before(todayEnd), unsettledUpmonActiveCost(row.today, pending))
		cost.Selected, cost.SelectedNullReason = bindingWindowAmount(selected.bound, selected.boundRequests,
			selected.accountRequests > selected.boundRequests || !row.account.startedAt.Before(dayEnd), unsettledUpmonActiveCost(row.selected, pending))
		cost.Total, cost.TotalNullReason = bindingWindowAmount(combined.bound, combined.boundRequests, false, bindingUnsettled)
		cost.Unsettled = bindingUnsettled
		if includeAccountHistory {
			cost.Unsettled = row.account.unsettled(pending)
			cost.AccountTotal, cost.AccountTotalNullReason = bindingWindowAmount(combined.account, combined.accountRequests, false, cost.Unsettled)
		}
		out[row.account.id] = cost
	}
	return out
}

func unsettledUpmonActiveCost(span upmonBindingCostSpan, incidents []time.Time) bool {
	if span.from.Before(span.startedAt) {
		span.from = span.startedAt
	}
	return span.unsettled(incidents)
}

func applyUpmonClosedBindingCosts(history []service.UpMonAdminBindingHistoryRow, costs map[int64]*decimal.Decimal, err error) {
	for i := range history {
		row := &history[i]
		if err != nil {
			row.LocalNullReason = upmonLocalCostQueryFailed
			continue
		}
		if amount, ok := costs[row.BindingID]; ok {
			row.LocalCost = amount
			row.LocalNullReason = ""
			if amount == nil {
				row.LocalNullReason = upmonLocalCostUnsettled
			}
		}
	}
}
