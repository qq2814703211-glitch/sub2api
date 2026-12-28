package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/lib/pq"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

type upmonProfitDay struct {
	label      string
	start, end time.Time
}

type upmonProfitBindingRow struct {
	service.UpMonProfitBinding
	start time.Time
	end   sql.NullTime
}

type upmonProfitChannelRow struct {
	service.UpMonProfitChannel
	timezone string
}

type upmonProfitHistory struct {
	first, retained        sql.NullTime
	closedBefore, timezone sql.NullString
	enabled                sql.NullBool
	epoch                  sql.NullInt64
}

// The existing key rollup lacks account and pricing-time dimensions. Its
// watermark and epoch still track ordinary changes to the underlying logs.
// Cache only closed, fully retained days. The TTL bounds staleness for imports
// or maintenance operations outside the paths that invalidate the watermark.
const upmonProfitCacheTTL = 15 * time.Minute

type upmonProfitCacheEntry struct {
	spends  []service.UpMonProfitSpend
	expires time.Time
}

type upmonProfitSpendCache struct {
	mu       sync.Mutex
	history  upmonProfitHistory
	bindings []upmonProfitBindingRow
	days     map[upmonProfitDay]upmonProfitCacheEntry
}

func (day upmonProfitDay) cacheKey() upmonProfitDay {
	day.start, day.end = day.start.UTC(), day.end.UTC()
	return day
}

func (c *upmonProfitSpendCache) load(history upmonProfitHistory, bindings []upmonProfitBindingRow, days []upmonProfitDay, now time.Time) map[upmonProfitDay][]service.UpMonProfitSpend {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.history != history || !slices.Equal(c.bindings, bindings) {
		return nil
	}
	out := make(map[upmonProfitDay][]service.UpMonProfitSpend, len(days))
	for _, day := range days {
		if entry, ok := c.days[day.cacheKey()]; ok && now.Before(entry.expires) {
			out[day] = slices.Clone(entry.spends)
		}
	}
	return out
}

func (c *upmonProfitSpendCache) store(history upmonProfitHistory, bindings []upmonProfitBindingRow, days map[upmonProfitDay][]service.UpMonProfitSpend, fetchedAt time.Time) {
	if len(days) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.history != history || !slices.Equal(c.bindings, bindings) || c.days == nil {
		c.history, c.bindings = history, bindings
		c.days = make(map[upmonProfitDay]upmonProfitCacheEntry, len(days))
	}
	for day, entry := range c.days {
		if !fetchedAt.Before(entry.expires) {
			delete(c.days, day)
		}
	}
	if len(c.days)+len(days) > service.UpMonBillingMaxDays {
		clear(c.days)
	}
	for day, spends := range days {
		c.days[day.cacheKey()] = upmonProfitCacheEntry{spends: slices.Clone(spends), expires: fetchedAt.Add(upmonProfitCacheTTL)}
	}
}

// ReadDailyProfit captures usage and upstream observations under one snapshot.
func (r *UpMonAdminRepositoryAdapter) ReadDailyProfit(ctx context.Context, start, end time.Time) (*service.UpMonDailyProfitData, error) {
	day := upmonProfitDay{label: start.Format(upmonDayLayout), start: start, end: end}
	data, err := r.readDailyProfitDays(ctx, []upmonProfitDay{day})
	return data[day.label], err
}

// ReadDailyProfitRange returns one ledger per site day in [start, end).
func (r *UpMonAdminRepositoryAdapter) ReadDailyProfitRange(ctx context.Context, start, end time.Time) (map[string]*service.UpMonDailyProfitData, error) {
	loc := start.Location()
	year, month, day := start.Date()
	date := time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
	var days []upmonProfitDay
	for first := start; first.Before(end); {
		nextDate := date.AddDate(0, 0, 1)
		next := service.UpMonBusinessDayStart(nextDate, loc).In(loc)
		if next.After(end) || len(days) >= service.UpMonBillingMaxDays {
			return nil, errors.New("upmon daily profit: invalid day range")
		}
		// An offset change can skip an entire civil date.
		if first.Before(next) {
			days = append(days, upmonProfitDay{label: date.Format(upmonDayLayout), start: first, end: next})
		}
		date, first = nextDate, next
	}
	return r.readDailyProfitDays(ctx, days)
}

func (r *UpMonAdminRepositoryAdapter) readDailyProfitDays(ctx context.Context, days []upmonProfitDay) (map[string]*service.UpMonDailyProfitData, error) {
	out := make(map[string]*service.UpMonDailyProfitData, len(days))
	if len(days) == 0 {
		return out, nil
	}
	db, ok := r.Upmon.db.(upmonBeginner)
	if !ok {
		return nil, errors.New("upmon daily profit: database does not support transactions")
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, fmt.Errorf("upmon daily profit: begin snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Bound parallel shared memory use under frequent dashboard polling.
	if _, err := tx.ExecContext(ctx, "SET LOCAL max_parallel_workers_per_gather = 0; SET LOCAL jit = off"); err != nil {
		return nil, fmt.Errorf("upmon daily profit: configure snapshot: %w", err)
	}
	fetchedAt := time.Now()
	var history upmonProfitHistory
	if err := tx.QueryRowContext(ctx, upmonDailyProfitHistorySQL).Scan(&history.first, &history.retained, &history.closedBefore, &history.timezone, &history.enabled, &history.epoch); err != nil {
		return nil, fmt.Errorf("upmon daily profit: read usage retention: %w", err)
	}
	// lib/pq may load separate time.Location instances across pool connections.
	// Compare all cache timestamps by instant.
	history.first.Time = history.first.Time.UTC()
	history.retained.Time = history.retained.Time.UTC()
	var bindings []upmonProfitBindingRow
	if err := readUpmonProfitRows(ctx, tx, &bindings, "bindings", upmonDailyProfitBindingsSQL, func(rows *sql.Rows, row *upmonProfitBindingRow) error {
		if err := rows.Scan(&row.ID, &row.AccountID, &row.ChannelID, &row.GroupID, &row.KeyID, &row.Active, &row.start, &row.end); err != nil {
			return err
		}
		row.start, row.end.Time = row.start.UTC(), row.end.Time.UTC()
		return nil
	}); err != nil {
		return nil, err
	}
	for _, day := range days {
		out[day.label] = &service.UpMonDailyProfitData{
			HistoryUnavailable: (history.retained.Valid && history.retained.Time.After(day.start)) || (history.first.Valid && !history.first.Time.Before(day.end)),
			MismatchedChannels: make(map[int64]bool),
		}
	}
	cached := r.profitSpends.load(history, bindings, days, fetchedAt)
	if err := readUpmonProfitSpends(ctx, tx, days, history.first, cached, out); err != nil {
		return nil, err
	}
	for _, day := range days {
		data := out[day.label]
		data.Bindings = upmonProfitBindingsForDay(bindings, day, data.Spends)
	}
	if err := readUpmonProfitCosts(ctx, tx, days, out); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("upmon daily profit: commit snapshot: %w", err)
	}
	r.profitSpends.store(history, bindings, cacheableUpmonProfitSpends(history, days, cached, out, fetchedAt), fetchedAt)
	return out, nil
}

func readUpmonProfitSpends(ctx context.Context, tx *sql.Tx, days []upmonProfitDay, firstLog sql.NullTime, cached map[upmonProfitDay][]service.UpMonProfitSpend, out map[string]*service.UpMonDailyProfitData) error {
	var uncached []int64
	bounds := make([]string, len(days))
	for i, day := range days {
		bounds[i] = day.start.UTC().Format(time.RFC3339Nano)
		if spends, ok := cached[day]; ok {
			out[day.label].Spends = spends
		} else if firstLog.Valid && firstLog.Time.Before(day.end) {
			uncached = append(uncached, int64(i+1)) // width_bucket is 1-based.
		}
	}
	if len(uncached) == 0 {
		return nil
	}
	firstIndex, lastIndex := uncached[0], uncached[len(uncached)-1]
	first, last := days[firstIndex-1], days[lastIndex-1]
	var indexFilter any
	if lastIndex-firstIndex+1 != int64(len(uncached)) {
		indexFilter = pq.Array(uncached)
	}
	rows, err := tx.QueryContext(ctx, upmonDailyProfitSpendSQL, first.start, last.end, pq.Array(bounds), indexFilter)
	if err != nil {
		return fmt.Errorf("upmon daily profit: query usage: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var i int
		var row service.UpMonProfitSpend
		if err := rows.Scan(&i, &row.BindingID, &row.Inferred, &row.Amount); err != nil {
			return fmt.Errorf("upmon daily profit: scan usage: %w", err)
		}
		data := out[days[i-1].label]
		data.Spends = append(data.Spends, row)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("upmon daily profit: read usage: %w", err)
	}
	// Sort the small set of bucket totals after PostgreSQL aggregates the logs.
	for _, day := range days {
		spends := out[day.label].Spends
		sort.Slice(spends, func(i, j int) bool {
			if spends[i].BindingID == spends[j].BindingID {
				return !spends[i].Inferred && spends[j].Inferred
			}
			return spends[i].BindingID < spends[j].BindingID
		})
	}
	return nil
}

func cacheableUpmonProfitSpends(history upmonProfitHistory, days []upmonProfitDay, cached map[upmonProfitDay][]service.UpMonProfitSpend, out map[string]*service.UpMonDailyProfitData, fetchedAt time.Time) map[upmonProfitDay][]service.UpMonProfitSpend {
	if !history.enabled.Bool || !history.closedBefore.Valid || !history.timezone.Valid || !history.epoch.Valid {
		return nil
	}
	// Rollup triggers check the earliest timestamp in a write batch. While
	// pre-retention logs exist, a batch spanning the cutoff can bypass them.
	if !history.retained.Valid || (history.first.Valid && history.first.Time.Before(history.retained.Time)) {
		return nil
	}
	loc, err := time.LoadLocation(history.timezone.String)
	if err != nil {
		return nil
	}
	closedBefore, err := time.Parse(upmonDayLayout, history.closedBefore.String)
	if err != nil {
		return nil
	}
	closedAt := service.UpMonBusinessDayStart(closedBefore, loc)
	if closedAt.After(fetchedAt) {
		closedAt = fetchedAt
	}
	entries := make(map[upmonProfitDay][]service.UpMonProfitSpend)
	for _, day := range days {
		if _, ok := cached[day]; !ok && !day.end.After(closedAt) && !out[day.label].HistoryUnavailable {
			entries[day] = out[day.label].Spends
		}
	}
	return entries
}

// Keep intersecting bindings and those referenced by the day's charges. An
// active binding with the same dimensions can also display referenced history.
func upmonProfitBindingsForDay(bindings []upmonProfitBindingRow, day upmonProfitDay, spends []service.UpMonProfitSpend) []service.UpMonProfitBinding {
	type attribution struct{ account, channel, group, key int64 }
	used := make(map[int64]bool, len(spends))
	for _, spend := range spends {
		used[spend.BindingID] = true
	}
	successors := make(map[attribution]bool)
	for _, b := range bindings {
		if used[b.ID] {
			successors[attribution{b.AccountID, b.ChannelID, b.GroupID, b.KeyID}] = true
		}
	}
	var out []service.UpMonProfitBinding
	for _, b := range bindings {
		overlaps := b.start.Before(day.end) && (!b.end.Valid || (b.end.Time.After(day.start) && b.end.Time.After(b.start)))
		if overlaps || used[b.ID] || (b.Active && successors[attribution{b.AccountID, b.ChannelID, b.GroupID, b.KeyID}]) {
			out = append(out, b.UpMonProfitBinding)
		}
	}
	return out
}

func readUpmonProfitCosts(ctx context.Context, tx *sql.Tx, days []upmonProfitDay, out map[string]*service.UpMonDailyProfitData) error {
	var channelRows []upmonProfitChannelRow
	if err := readUpmonProfitRows(ctx, tx, &channelRows, "channels", "SELECT id, type, timezone FROM upmon_channels ORDER BY id", func(rows *sql.Rows, row *upmonProfitChannelRow) error {
		return rows.Scan(&row.ID, &row.Kind, &row.timezone)
	}); err != nil {
		return err
	}
	var groups []service.UpMonProfitGroup
	if err := readUpmonProfitRows(ctx, tx, &groups, "groups", "SELECT id, channel_id FROM upmon_groups ORDER BY id", func(rows *sql.Rows, row *service.UpMonProfitGroup) error {
		return rows.Scan(&row.ID, &row.ChannelID)
	}); err != nil {
		return err
	}
	var eligibleDays []string
	var eligibleChannels []int64
	var currentTimezones, legacyChannelTimezones, legacyKeyTimezones []string
	var channels []service.UpMonProfitChannel
	for _, row := range channelRows {
		channels = append(channels, row.UpMonProfitChannel)
		current, loc := service.UpMonChannelBusinessTimezone(row.timezone)
		for _, day := range days {
			legacyChannel, legacyKey, matches := upmonDailyProfitCostTimezones(day.label, row.timezone, current, loc, day.start, day.end)
			if !matches {
				out[day.label].MismatchedChannels[row.ID] = true
				continue
			}
			eligibleDays = append(eligibleDays, day.label)
			eligibleChannels = append(eligibleChannels, row.ID)
			currentTimezones = append(currentTimezones, current)
			legacyChannelTimezones = append(legacyChannelTimezones, legacyChannel)
			legacyKeyTimezones = append(legacyKeyTimezones, legacyKey)
		}
	}
	for _, data := range out {
		data.Channels, data.Groups = channels, groups
	}
	if len(eligibleDays) == 0 {
		return nil
	}
	rows, err := tx.QueryContext(ctx, upmonDailyProfitCostSQL,
		days[0].label, days[len(days)-1].label, pq.Array(eligibleDays), pq.Array(eligibleChannels), pq.Array(currentTimezones),
		pq.Array(legacyChannelTimezones), pq.Array(legacyKeyTimezones), UpmonDailySourceRefreshUnverified)
	if err != nil {
		return fmt.Errorf("upmon daily profit: query upstream cost: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var day string
		var row service.UpMonProfitCost
		if err := rows.Scan(&day, &row.ChannelID, &row.KeyID, &row.Amount, &row.Currency, &row.Source, &row.Partial); err != nil {
			return fmt.Errorf("upmon daily profit: scan upstream cost: %w", err)
		}
		data := out[day]
		data.Costs = append(data.Costs, row)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("upmon daily profit: read upstream cost: %w", err)
	}
	return nil
}
