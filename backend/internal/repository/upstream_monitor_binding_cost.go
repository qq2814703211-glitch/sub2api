package repository

import (
	"context"
	"database/sql"
	"fmt"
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
	createdFrom         time.Time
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
	channelID int64
	closed    bool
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

func (c *upmonBindingCostCache) get(key upmonBindingCostCacheKey, spans []upmonBindingCostSpan, policy upmonBindingCostCachePolicy) []upmonBindingCostAmounts {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[key]
	now := time.Now()
	if now.Before(entry.expiresAt) && now.Before(entry.loadedAt.Add(policy.ttl)) &&
		entry.usageEpoch == policy.usageEpoch && entry.retainedFrom.Equal(policy.retainedFrom) &&
		entry.closedBefore.Equal(policy.closedBefore) && slices.Equal(entry.spans, spans) {
		return entry.amounts
	}
	return nil
}

func (c *upmonBindingCostCache) load(ctx context.Context, q sqlQueryer, key upmonBindingCostCacheKey, spans []upmonBindingCostSpan, policy upmonBindingCostCachePolicy) ([]upmonBindingCostAmounts, error) {
	if amounts := c.get(key, spans, policy); amounts != nil {
		return amounts, nil
	}
	var flightKey strings.Builder
	fmt.Fprintf(&flightKey, "%d/%t/%d/%s/%s", key.channelID, key.closed, policy.usageEpoch,
		policy.retainedFrom.Format(time.RFC3339Nano), policy.closedBefore.Format(time.RFC3339Nano))
	for _, span := range spans {
		fmt.Fprintf(&flightKey, "/%d/%d/%s/%s/%s", span.id, span.accountID, span.startedAt.Format(time.RFC3339Nano), span.from.Format(time.RFC3339Nano), span.to.Format(time.RFC3339Nano))
	}
	result := c.loads.DoChan(flightKey.String(), func() (any, error) {
		if amounts := c.get(key, spans, policy); amounts != nil {
			return amounts, nil
		}
		queryCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		loadedAt := time.Now()
		amounts, err := readUpmonBindingCostAmounts(queryCtx, q, spans, &policy.closedBefore)
		if err != nil {
			return nil, err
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
			spans: spans, amounts: amounts, loadedAt: loadedAt, expiresAt: loadedAt.Add(policy.ttl),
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
				return readUpmonBindingCostAmounts(ctx, q, spans, &policy.closedBefore)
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

func (c *upmonBindingCostCache) read(ctx context.Context, q sqlQueryer, key upmonBindingCostCacheKey, spans []upmonBindingCostSpan, policy upmonBindingCostCachePolicy) ([]upmonBindingCostAmounts, error) {
	closed, boundary, err := c.readClosed(ctx, q, key, spans, policy)
	if err != nil {
		return nil, err
	}
	// The invalidation watermark is based on creation time. A request priced
	// within a cached binding can finish after the watermark and land here.
	liveSpans := slices.Clone(spans)
	setUpmonCreatedFrom(liveSpans, boundary)
	live, err := readUpmonBindingCostAmounts(ctx, q, liveSpans, nil)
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

// The live remainder is scanned by created_at even when pricing_at is older.
func setUpmonCreatedFrom(spans []upmonBindingCostSpan, boundary time.Time) {
	for i := range spans {
		spans[i].createdFrom = boundary
	}
}

// The covering index can restrict each scan by account and pricing time. The
// sum and counts use the same snapshot columns for every type of cost window.
func readUpmonBindingCostAmounts(ctx context.Context, q sqlQueryer, spans []upmonBindingCostSpan, createdBefore *time.Time) ([]upmonBindingCostAmounts, error) {
	amounts := make([]upmonBindingCostAmounts, 0, len(spans))
	if len(spans) == 0 {
		return amounts, nil
	}
	accounts := make([]int64, 0, len(spans))
	starts, froms, tos := make([]string, 0, len(spans)), make([]string, 0, len(spans)), make([]string, 0, len(spans))
	createdFroms := make([]string, 0, len(spans))
	for _, span := range spans {
		accounts = append(accounts, span.accountID)
		starts = append(starts, span.startedAt.Format(time.RFC3339Nano))
		from := "-infinity"
		if !span.from.IsZero() {
			from = span.from.Format(time.RFC3339Nano)
		}
		froms = append(froms, from)
		tos = append(tos, span.to.Format(time.RFC3339Nano))
		createdFrom := "-infinity"
		if !span.createdFrom.IsZero() {
			createdFrom = span.createdFrom.Format(time.RFC3339Nano)
		}
		createdFroms = append(createdFroms, createdFrom)
	}
	rows, err := q.QueryContext(ctx, `
		SELECT cost.*
		FROM unnest($1::bigint[], $2::timestamptz[], $3::timestamptz[], $4::timestamptz[], $5::timestamptz[])
		     WITH ORDINALITY AS w(account_id, started_at, from_at, to_at, created_from, ord)
		CROSS JOIN LATERAL (
			SELECT SUM(priced.amount) FILTER (WHERE priced.bound), SUM(priced.amount),
			       COUNT(*) FILTER (WHERE priced.bound), COUNT(*)
			FROM usage_logs u
			CROSS JOIN LATERAL (SELECT `+upmonUsageLocalCost+` AS amount,
			                      COALESCE(u.pricing_at, u.created_at) >= w.started_at AS bound) priced
			WHERE u.account_id = w.account_id AND COALESCE(u.pricing_at, u.created_at) >= w.from_at
			  AND COALESCE(u.pricing_at, u.created_at) < w.to_at
			  AND u.created_at >= w.created_from
			  AND u.created_at < COALESCE($6::timestamptz, 'infinity'::timestamptz)
		) cost
		ORDER BY w.ord
	`, pq.Array(accounts), pq.Array(starts), pq.Array(froms), pq.Array(tos), pq.Array(createdFroms), createdBefore)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var amount upmonBindingCostAmounts
		if err := rows.Scan(&amount.bound, &amount.account, &amount.boundRequests, &amount.accountRequests); err != nil {
			return nil, err
		}
		amounts = append(amounts, amount)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(amounts) != len(spans) {
		return nil, fmt.Errorf("upmon: expected %d cost windows, got %d", len(spans), len(amounts))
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
	// Injected cost sources and caller-owned transactions keep their own semantics.
	if snapshot == nil || now.Before(todayStart) || !now.Before(todayEnd) {
		source := a.Account
		if snapshot != nil {
			source = &accountRepository{sql: snapshot}
		}
		var costs map[int64]UpmonBindingWindowCost
		var err error
		if len(active) > 0 {
			costs, err = source.BindingWindowCosts(ctx, channelID, todayStart, todayEnd, dayStart, dayEnd, now)
		}
		if len(history) > 0 {
			closedCosts, closedErr := source.ClosedBindingCosts(ctx, channelID)
			applyUpmonClosedBindingCosts(history, closedCosts, closedErr)
		}
		return costs, err
	}

	policy := readUpmonBindingCostCachePolicy(ctx, snapshot)
	activeAmounts, activeErr := a.readActiveBindingCostAmounts(ctx, snapshot, channelID, policy, active, todayStart, todayEnd, dayStart, dayEnd, now)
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
		amounts, closedErr = a.bindingCostCache.read(ctx, snapshot, upmonBindingCostCacheKey{channelID: channelID, closed: true}, spans, policy)
	}
	incidents, err := readUpmonBindingCostIncidents(ctx, snapshot, active, history)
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
	return activeAmounts.costs(incidents, todayEnd, dayEnd), nil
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

func (a *UpMonAdminRepositoryAdapter) readActiveBindingCostAmounts(ctx context.Context, q sqlQueryer, channelID int64, policy upmonBindingCostCachePolicy, active []UpmonBindingStatsRow, todayStart, todayEnd, dayStart, dayEnd, now time.Time) (upmonActiveBindingCostWindows, error) {
	if len(active) == 0 {
		return nil, nil
	}
	history := make([]upmonBindingCostSpan, 0, len(active))
	live := make([]upmonBindingCostSpan, 0, 3*len(active))
	for _, row := range active {
		span := upmonBindingCostSpan{id: row.BindingID, accountID: row.AccountID, startedAt: row.StartedAt.UTC(), to: todayStart.UTC()}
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
	historyAmounts, boundary, err := a.bindingCostCache.readClosed(ctx, q, upmonBindingCostCacheKey{channelID: channelID}, history, policy)
	if err != nil {
		return nil, err
	}
	historyOffset := len(live)
	live = append(live, history...)
	setUpmonCreatedFrom(live[historyOffset:], boundary)
	liveAmounts, err := readUpmonBindingCostAmounts(ctx, q, live, nil)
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
		combined := liveAmounts[historyOffset+i].add(today)
		if len(historyAmounts) > 0 {
			combined = combined.add(historyAmounts[i])
		}
		out[i] = upmonActiveBindingCostAmounts{
			account: accountSpan, today: live[i], selected: selectedSpan,
			combined: combined, todayAmount: today, selectedAmount: selected,
		}
	}
	return out, nil
}

func (windows upmonActiveBindingCostWindows) costs(incidents map[int64][]time.Time, todayEnd, dayEnd time.Time) map[int64]UpmonBindingWindowCost {
	out := make(map[int64]UpmonBindingWindowCost, len(windows))
	for _, row := range windows {
		pending := incidents[row.account.accountID]
		bindingUnsettled := unsettledUpmonActiveCost(row.account, pending)
		accountUnsettled := row.account.unsettled(pending)
		today, selected, combined := row.todayAmount, row.selectedAmount, row.combined
		var cost UpmonBindingWindowCost
		cost.Today, cost.TodayNullReason = bindingWindowAmount(today.bound, today.boundRequests,
			today.accountRequests > today.boundRequests || !row.account.startedAt.Before(todayEnd), unsettledUpmonActiveCost(row.today, pending))
		cost.Selected, cost.SelectedNullReason = bindingWindowAmount(selected.bound, selected.boundRequests,
			selected.accountRequests > selected.boundRequests || !row.account.startedAt.Before(dayEnd), unsettledUpmonActiveCost(row.selected, pending))
		cost.Total, cost.TotalNullReason = bindingWindowAmount(combined.bound, combined.boundRequests, false, bindingUnsettled)
		cost.AccountTotal, cost.AccountTotalNullReason = bindingWindowAmount(combined.account, combined.accountRequests, false, accountUnsettled)
		cost.Unsettled = accountUnsettled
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
