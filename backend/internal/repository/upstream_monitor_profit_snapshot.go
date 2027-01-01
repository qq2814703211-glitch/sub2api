package repository

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/lib/pq"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

type upmonProfitSnapshot struct {
	day                                     upmonProfitDay
	closed, wasClosed, unavailable, hasLogs bool
	assignments, dimensions, costs          string
	revision                                int64
	interval                                time.Duration
	usageAt, snapshotAt                     sql.NullTime
	payload, spends, overview               []byte
}

type upmonProfitProjection string

const (
	upmonProfitPoint    upmonProfitProjection = "point"
	upmonProfitDetail   upmonProfitProjection = "detail"
	upmonProfitOverview upmonProfitProjection = "overview"
)

const upmonProfitOverviewMaxBytes = 2 * 1024 * 1024

func (r *UpMonAdminRepositoryAdapter) ReadDailyProfit(ctx context.Context, start, end time.Time) (*service.UpMonDailyProfit, error) {
	day := upmonProfitDay{label: start.Format(upmonDayLayout), start: start, end: end}
	rows, err := r.profitSnapshots(ctx, []upmonProfitDay{day}, upmonProfitDetail)
	if err != nil {
		return nil, err
	}
	var report service.UpMonDailyProfit
	if err := json.Unmarshal(rows[0].payload, &report); err != nil {
		return nil, fmt.Errorf("decode daily profit: %w", err)
	}
	rows[0].stamp(&report.UpMonBillingSeriesPoint)
	return &report, nil
}

func (r *UpMonAdminRepositoryAdapter) ReadDailyProfitRange(ctx context.Context, start, end time.Time) ([]service.UpMonBillingSeriesPoint, error) {
	points, _, err := r.readDailyProfitRange(ctx, start, end, upmonProfitPoint)
	return points, err
}

func (r *UpMonAdminRepositoryAdapter) ReadDailyProfitRangeWithOverview(ctx context.Context, start, end time.Time) ([]service.UpMonBillingSeriesPoint, map[string]service.UpMonDailyProfitOverview, error) {
	return r.readDailyProfitRange(ctx, start, end, upmonProfitOverview)
}

func (r *UpMonAdminRepositoryAdapter) readDailyProfitRange(ctx context.Context, start, end time.Time, projection upmonProfitProjection) ([]service.UpMonBillingSeriesPoint, map[string]service.UpMonDailyProfitOverview, error) {
	days, err := upmonProfitDays(start, end)
	if err != nil {
		return nil, nil, err
	}
	rows, err := r.profitSnapshots(ctx, days, projection)
	if err != nil {
		return nil, nil, err
	}
	points := make([]service.UpMonBillingSeriesPoint, len(rows))
	for i, row := range rows {
		if err := json.Unmarshal(row.payload, &points[i]); err != nil {
			return nil, nil, fmt.Errorf("decode billing point: %w", err)
		}
		row.stamp(&points[i])
	}
	if projection != upmonProfitOverview {
		return points, nil, nil
	}
	overviews, err := upmonDailyProfitOverviews(rows)
	return points, overviews, err
}

func upmonDailyProfitOverviews(rows []upmonProfitSnapshot) (map[string]service.UpMonDailyProfitOverview, error) {
	// jsonb includes whitespace in its text representation. Count compact bytes
	// so the limit is the same for a newly built snapshot and a subsequent hit.
	var compact bytes.Buffer
	size := 1 // Outer map braces, less the trailing separator counted below.
	overviews := make(map[string]service.UpMonDailyProfitOverview, len(rows))
	for _, row := range rows {
		compact.Reset()
		if err := json.Compact(&compact, row.overview); err != nil {
			return nil, fmt.Errorf("decode billing overview for %s: %w", row.day.label, err)
		}
		size += len(row.day.label) + 4 + compact.Len() // Quoted date, colon and separator.
		if size > upmonProfitOverviewMaxBytes {
			return nil, nil
		}
		var overview service.UpMonDailyProfitOverview
		if err := json.Unmarshal(compact.Bytes(), &overview); err != nil {
			return nil, fmt.Errorf("decode billing overview for %s: %w", row.day.label, err)
		}
		overviews[row.day.label] = overview
	}
	return overviews, nil
}

func (s upmonProfitSnapshot) stamp(point *service.UpMonBillingSeriesPoint) {
	at := s.snapshotAt.Time.UTC()
	point.Day, point.SnapshotAt = s.day.label, &at
	if !s.closed {
		expires := at.Add(s.interval)
		if expires.After(s.day.end) {
			expires = s.day.end.UTC()
		}
		point.ExpiresAt = &expires
	}
}

func lookupUpmonProfit(ctx context.Context, db upmonDBTX, days []upmonProfitDay, projection upmonProfitProjection) ([]upmonProfitSnapshot, error) {
	dates := upmonProfitDates(days)
	starts, ends := make([]string, len(days)), make([]string, len(days))
	for i, d := range days {
		starts[i], ends[i] = d.start.UTC().Format(time.RFC3339Nano), d.end.UTC().Format(time.RFC3339Nano)
	}
	rows, err := db.QueryContext(ctx, upmonProfitLookupSQL, pq.Array(dates), pq.Array(starts), pq.Array(ends), projection)
	if err != nil {
		return nil, fmt.Errorf("check profit snapshots: %w", err)
	}
	defer func() { _ = rows.Close() }()
	result := make([]upmonProfitSnapshot, 0, len(days))
	for rows.Next() {
		var s upmonProfitSnapshot
		var seconds int
		var label string
		if err := rows.Scan(&label, &seconds, &s.closed, &s.wasClosed, &s.unavailable, &s.hasLogs,
			&s.assignments, &s.dimensions, &s.costs, &s.revision, &s.usageAt, &s.snapshotAt, &s.payload, &s.spends, &s.overview); err != nil {
			return nil, fmt.Errorf("read profit snapshot: %w", err)
		}
		if len(result) >= len(days) || label != days[len(result)].label {
			return nil, errors.New("mismatched profit snapshot day")
		}
		s.day = days[len(result)]
		s.interval = time.Duration(seconds) * time.Second
		result = append(result, s)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(result) != len(days) {
		return nil, errors.New("incomplete profit snapshot range")
	}
	return result, nil
}

// A hit is one query for the entire chart. On a miss, publish today first
// so a long history backfill cannot hold up another caller's daily report.
// Re-read the range in one statement after mixed hits or multiple batches:
// a correction can move a charge between dates while we are building.
func (r *UpMonAdminRepositoryAdapter) profitSnapshots(ctx context.Context, days []upmonProfitDay, projection upmonProfitProjection) ([]upmonProfitSnapshot, error) {
	const batchDays = 7
	var fencedThrough time.Time
	for attempt := 0; attempt < 4; attempt++ {
		rows, err := lookupUpmonProfit(ctx, r.Upmon.db, days, projection)
		if err != nil {
			return nil, err
		}
		allReady := true
		for end := len(rows); end > 0; {
			if len(rows[end-1].payload) != 0 {
				end--
				continue
			}
			allReady = false
			first := end - 1
			for first > 0 && end-first < batchDays && rows[first].closed && len(rows[first-1].payload) == 0 {
				first--
			}
			for _, row := range rows[first:end] {
				if row.closed && !row.wasClosed && row.day.end.After(fencedThrough) {
					// The rollup trigger holds KEY SHARE until the writer commits.
					// At first close wait out pre-midnight writers, once per range.
					// Release the fence before scanning usage or waiting on builders.
					err = r.Upmon.db.QueryRowContext(ctx, `SELECT statement_timestamp() FROM usage_key_daily_state WHERE id=1 FOR UPDATE`).Scan(&fencedThrough)
					if err != nil {
						return nil, fmt.Errorf("close profit day: %w", err)
					}
					break
				}
			}
			fresh, err := r.buildProfitBatch(ctx, days[first:end], projection, fencedThrough)
			if errors.Is(err, errUpmonMidnight) {
				break
			}
			if err != nil {
				return nil, err
			}
			if first == 0 && end == len(rows) {
				return fresh, nil
			}
			end = first
		}
		if allReady {
			return rows, nil
		}
	}
	return nil, errors.New("profit inputs changed repeatedly while building billing history")
}

func (r *UpMonAdminRepositoryAdapter) buildProfitBatch(ctx context.Context, days []upmonProfitDay, projection upmonProfitProjection, fencedThrough time.Time) ([]upmonProfitSnapshot, error) {
	db, ok := r.Upmon.db.(upmonBeginner)
	if !ok {
		return nil, errors.New("profit snapshots require database transactions")
	}
	for {
		result, err := buildUpmonProfit(ctx, db, days, projection, fencedThrough)
		var pgErr *pq.Error
		if errors.As(err, &pgErr) && pgErr.Code == "40001" {
			continue
		}
		if !errors.Is(err, errUpmonProfitBusy) {
			return result, err
		}
		// Drop the old MVCC snapshot before waiting. The winner's commit
		// becomes visible to the next repeatable-read transaction.
		if _, err := r.Upmon.db.ExecContext(ctx, upmonWaitProfitSQL, pq.Array(upmonProfitDates(days))); err != nil {
			return nil, err
		}
	}
}

var (
	errUpmonMidnight   = errors.New("profit day closed during lookup")
	errUpmonProfitBusy = errors.New("profit snapshot is being built")
)

// Namespace the transaction locks by monitor feature and civil date. Builders
// for unrelated days and all cache hits proceed independently.
const upmonTryProfitSQL = `SELECT bool_and(pg_try_advisory_xact_lock(17358327, day - DATE '2000-01-01')) FROM unnest($1::date[]) AS days(day)`
const upmonWaitProfitSQL = `SELECT pg_advisory_xact_lock(17358327, day - DATE '2000-01-01') FROM unnest($1::date[]) AS days(day) ORDER BY day`

func upmonProfitDates(days []upmonProfitDay) []string {
	dates := make([]string, len(days))
	for i, day := range days {
		dates[i] = day.label
	}
	return dates
}

func buildUpmonProfit(ctx context.Context, db upmonBeginner, days []upmonProfitDay, projection upmonProfitProjection, fencedThrough time.Time) ([]upmonProfitSnapshot, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var locked bool
	if err := tx.QueryRowContext(ctx, upmonTryProfitSQL, pq.Array(upmonProfitDates(days))).Scan(&locked); err != nil {
		return nil, err
	}
	if !locked {
		return nil, errUpmonProfitBusy
	}
	rows, err := lookupUpmonProfit(ctx, tx, days, projection)
	if err != nil {
		return nil, err
	}
	var rebuild, scan []upmonProfitDay
	data := make(map[string]*service.UpMonDailyProfitData, len(days))
	for i := range rows {
		s := &rows[i]
		if len(s.payload) != 0 {
			continue
		}
		if s.closed && !s.wasClosed && s.day.end.After(fencedThrough) {
			return nil, errUpmonMidnight
		}
		item := &service.UpMonDailyProfitData{HistoryUnavailable: s.unavailable, Closed: s.closed, MismatchedChannels: make(map[int64]bool)}
		if len(s.spends) > 0 {
			if err := json.Unmarshal(s.spends, &item.Spends); err != nil {
				return nil, fmt.Errorf("decode attributed spends: %w", err)
			}
		} else {
			s.usageAt = sql.NullTime{}
			if s.hasLogs {
				scan = append(scan, s.day)
			}
		}
		rebuild = append(rebuild, s.day)
		data[s.day.label] = item
	}
	if len(rebuild) == 0 {
		return rows, nil
	}
	if _, err := tx.ExecContext(ctx, "SET LOCAL max_parallel_workers_per_gather = 0; SET LOCAL jit = off"); err != nil {
		return nil, err
	}
	if err := readUpmonProfitInputs(ctx, tx, rebuild, data, scan); err != nil {
		return nil, err
	}
	for i := range rows {
		if item := data[rows[i].day.label]; item != nil {
			if err := rows[i].publish(ctx, tx, item, projection); err != nil {
				return nil, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return rows, nil
}

func (s *upmonProfitSnapshot) publish(ctx context.Context, tx *sql.Tx, data *service.UpMonDailyProfitData, projection upmonProfitProjection) error {
	report := data.BuildReport()
	report.Day = s.day.label
	detail, err := json.Marshal(report)
	if err != nil {
		return err
	}
	point, err := json.Marshal(report.UpMonBillingSeriesPoint)
	if err != nil {
		return err
	}
	spends, err := json.Marshal(data.Spends)
	if err != nil {
		return err
	}
	err = tx.QueryRowContext(ctx, upmonPublishProfitSQL, s.day.label, s.day.start, s.day.end, s.closed, s.revision,
		s.assignments, s.dimensions, s.costs, s.unavailable, s.usageAt,
		string(spends), string(detail), string(point)).Scan(&s.snapshotAt)
	if err != nil {
		return fmt.Errorf("publish profit snapshot for %s: %w", s.day.label, err)
	}
	s.payload = point
	switch projection {
	case upmonProfitDetail:
		s.payload = detail
	case upmonProfitOverview:
		s.overview, err = json.Marshal(service.UpMonDailyProfitOverview{Channels: report.Channels, Groups: report.Groups})
		return err
	}
	return nil
}

// ExpireOpenProfit is called only by explicit administrator refreshes. Normal
// collection must leave revenue, cost and profit on a single refresh cadence.
func (r *UpMonAdminRepositoryAdapter) ExpireOpenProfit(ctx context.Context, today string) error {
	tx, err := upmonBeginTx(ctx, r.Upmon.db)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, upmonWaitProfitSQL, pq.Array([]string{today})); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM upmon_profit_snapshots WHERE business_day=$1 AND NOT closed`, today); err != nil {
		return err
	}
	return tx.Commit()
}
