package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lib/pq"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// The retention watermark detects partial days. The oldest raw log also detects
// days entirely before the observed history when the watermark predates it.
const upmonDailyProfitHistorySQL = `
SELECT COALESCE((SELECT retained_from > $1 FROM usage_key_daily_state WHERE id = 1), FALSE)
    OR COALESCE((SELECT created_at >= $2 FROM usage_logs ORDER BY created_at LIMIT 1), FALSE)
`

// Separate the binding history into disjoint intervals before joining the daily
// usage slice. In legacy overlapping intervals, the most recent start wins.
// The day comes from created_at, while a request's binding comes from pricing_at
// when available. Streams may have been priced before the selected day.
const upmonDailyProfitSpendSQL = `
WITH binding_edges AS (
    SELECT account_id, started_at AS edge FROM upmon_bindings
    UNION
    SELECT account_id, ended_at FROM upmon_bindings WHERE ended_at IS NOT NULL
), segments AS (
    SELECT account_id, edge AS starts_at,
           LEAD(edge, 1, 'infinity'::timestamptz) OVER (PARTITION BY account_id ORDER BY edge) AS ends_at
    FROM binding_edges
), exact_bindings AS (
    SELECT DISTINCT ON (s.account_id, s.starts_at)
           s.account_id, s.starts_at, s.ends_at, b.id AS binding_id
    FROM segments s
    JOIN upmon_bindings b ON b.account_id = s.account_id
        AND b.started_at <= s.starts_at AND (b.ended_at IS NULL OR b.ended_at > s.starts_at)
    ORDER BY s.account_id, s.starts_at, b.started_at DESC, b.id DESC
), first_bindings AS (
    SELECT DISTINCT ON (account_id) account_id, id AS binding_id, started_at
    FROM upmon_bindings
    WHERE ended_at IS NULL OR ended_at > started_at
    ORDER BY account_id, started_at, id
), assignments AS MATERIALIZED (
    SELECT account_id, starts_at, ends_at, binding_id, FALSE AS inferred FROM exact_bindings
    UNION ALL
    SELECT account_id, '-infinity'::timestamptz, started_at, binding_id, TRUE FROM first_bindings
)
SELECT COALESCE(a.binding_id, 0), COALESCE(a.inferred, FALSE), SUM(u.actual_cost)
FROM usage_logs u
LEFT JOIN assignments a ON a.account_id = u.account_id
    AND COALESCE(u.pricing_at, u.created_at) >= a.starts_at
    AND COALESCE(u.pricing_at, u.created_at) < a.ends_at
WHERE u.created_at >= $1 AND u.created_at < $2
GROUP BY 1, 2
ORDER BY 1, 2
`

// Preserve the actual binding for every debit. A later active binding with the
// same attribution dimensions can display that history on its current row.
const upmonDailyProfitBindingsSQL = `
WITH referenced_bindings AS (
    SELECT id, account_id, channel_id, group_id, remote_key_id
    FROM upmon_bindings WHERE id = ANY($3::bigint[])
), relevant_bindings AS (
    SELECT id FROM upmon_bindings
    WHERE started_at < $2 AND (ended_at IS NULL OR ended_at > GREATEST(started_at, $1::timestamptz))
    UNION
    SELECT id FROM referenced_bindings
    UNION
    SELECT active.id FROM upmon_bindings active
    JOIN referenced_bindings referenced USING (account_id, channel_id, group_id)
    WHERE active.ended_at IS NULL AND active.remote_key_id IS NOT DISTINCT FROM referenced.remote_key_id
)
SELECT b.id, b.account_id, b.channel_id, b.group_id, COALESCE(b.remote_key_id, 0), b.ended_at IS NULL
FROM relevant_bindings relevant JOIN upmon_bindings b USING (id)
ORDER BY b.id
`

const upmonDailyProfitCostSQL = `
SELECT channel_id, COALESCE(remote_key_id, 0), amount, currency, source,
       completeness <> 'complete' OR NULLIF(btrim(null_reason), '') IS NOT NULL OR amount < 0
FROM (
    SELECT DISTINCT ON (d.channel_id, d.remote_key_id)
           d.channel_id, d.remote_key_id, COALESCE(d.final_value, d.latest_value) AS amount,
           d.currency, d.source, d.completeness, d.null_reason
    FROM upmon_daily d
    JOIN unnest($2::bigint[], $3::text[], $4::text[], $5::text[]) AS eligible(channel_id, current_timezone, legacy_channel_timezone, legacy_key_timezone)
        ON d.channel_id = eligible.channel_id
        AND d.timezone IN (eligible.current_timezone, CASE WHEN d.scope = 'channel'
            THEN NULLIF(eligible.legacy_channel_timezone, '') ELSE NULLIF(eligible.legacy_key_timezone, '') END)
    WHERE d.business_day = $1::date
        AND COALESCE(d.final_value, d.latest_value)::text NOT IN ('NaN', 'Infinity', '-Infinity')
    ORDER BY d.channel_id, d.remote_key_id, (d.source = $6) ASC, d.observed_through DESC NULLS LAST,
        CASE WHEN d.scope = 'channel' THEN d.timezone = eligible.legacy_channel_timezone
             ELSE d.timezone = eligible.current_timezone END DESC
) daily
ORDER BY channel_id, remote_key_id NULLS FIRST
`

// Match both boundaries, including days whose UTC offset changes. Older
// refreshes could label channel totals with an invalid name and use UTC for
// key debits when the stored name had surrounding whitespace.
func upmonDailyProfitCostTimezones(day, configured string, start, end time.Time) (current, legacyChannel, legacyKey string, matches bool) {
	current, loc := service.UpMonChannelBusinessTimezone(configured)
	if !upmonProfitMatchesNaturalDay(day, loc, start, end) {
		return "", "", "", false
	}
	trimmed := strings.TrimSpace(configured)
	if current != trimmed && trimmed != "" {
		legacyChannel = trimmed
	}
	if current != "UTC" && trimmed != configured && upmonProfitMatchesNaturalDay(day, time.UTC, start, end) {
		legacyKey = "UTC"
	}
	return current, legacyChannel, legacyKey, true
}

func upmonProfitMatchesNaturalDay(day string, loc *time.Location, start, end time.Time) bool {
	return naturalDayIn(start, loc) == day && naturalDayIn(start.Add(-time.Nanosecond), loc) < day &&
		naturalDayIn(end.Add(-time.Nanosecond), loc) == day && naturalDayIn(end, loc) > day
}

// ReadDailyProfit captures billed usage and the upstream daily observations
// under one snapshot so rebindings, refreshes and cleanup cannot mix versions.
func (r *UpMonAdminRepositoryAdapter) ReadDailyProfit(ctx context.Context, start, end time.Time) (*service.UpMonDailyProfitData, error) {
	db, ok := r.Upmon.db.(upmonBeginner)
	if !ok {
		return nil, errors.New("upmon daily profit: database does not support transactions")
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, fmt.Errorf("upmon daily profit: begin snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	out := service.UpMonDailyProfitData{MismatchedChannels: make(map[int64]bool)}
	if err := tx.QueryRowContext(ctx, upmonDailyProfitHistorySQL, start, end).Scan(&out.HistoryUnavailable); err != nil {
		return nil, fmt.Errorf("upmon daily profit: read usage retention: %w", err)
	}
	if err := readUpmonProfitRows(ctx, tx, &out.Spends, "usage", upmonDailyProfitSpendSQL, func(rows *sql.Rows, row *service.UpMonProfitSpend) error {
		return rows.Scan(&row.BindingID, &row.Inferred, &row.Amount)
	}, start, end); err != nil {
		return nil, err
	}
	var usedBindings []int64
	for _, spend := range out.Spends {
		if spend.BindingID != 0 {
			usedBindings = append(usedBindings, spend.BindingID)
		}
	}
	if err := readUpmonProfitRows(ctx, tx, &out.Bindings, "bindings", upmonDailyProfitBindingsSQL, func(rows *sql.Rows, row *service.UpMonProfitBinding) error {
		return rows.Scan(&row.ID, &row.AccountID, &row.ChannelID, &row.GroupID, &row.KeyID, &row.Active)
	}, start, end, pqInt64Array(usedBindings)); err != nil {
		return nil, err
	}
	day := start.Format(upmonDayLayout)
	var eligibleChannels []int64
	var currentTimezones, legacyChannelTimezones, legacyKeyTimezones []string
	if err := readUpmonProfitRows(ctx, tx, &out.Channels, "channels", "SELECT id, type, timezone FROM upmon_channels ORDER BY id", func(rows *sql.Rows, row *service.UpMonProfitChannel) error {
		var timezone string
		if err := rows.Scan(&row.ID, &row.Kind, &timezone); err != nil {
			return err
		}
		currentTZ, legacyChannelTZ, legacyKeyTZ, matches := upmonDailyProfitCostTimezones(day, timezone, start, end)
		if !matches {
			out.MismatchedChannels[row.ID] = true
			return nil
		}
		eligibleChannels = append(eligibleChannels, row.ID)
		currentTimezones = append(currentTimezones, currentTZ)
		legacyChannelTimezones = append(legacyChannelTimezones, legacyChannelTZ)
		legacyKeyTimezones = append(legacyKeyTimezones, legacyKeyTZ)
		return nil
	}); err != nil {
		return nil, err
	}
	if err := readUpmonProfitRows(ctx, tx, &out.Costs, "upstream cost", upmonDailyProfitCostSQL, func(rows *sql.Rows, row *service.UpMonProfitCost) error {
		return rows.Scan(&row.ChannelID, &row.KeyID, &row.Amount, &row.Currency, &row.Source, &row.Partial)
	}, day, pq.Array(eligibleChannels), pq.Array(currentTimezones), pq.Array(legacyChannelTimezones), pq.Array(legacyKeyTimezones), UpmonDailySourceRefreshUnverified); err != nil {
		return nil, err
	}
	if err := readUpmonProfitRows(ctx, tx, &out.Groups, "groups", "SELECT id, channel_id FROM upmon_groups ORDER BY id", func(rows *sql.Rows, row *service.UpMonProfitGroup) error {
		return rows.Scan(&row.ID, &row.ChannelID)
	}); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("upmon daily profit: commit snapshot: %w", err)
	}
	return &out, nil
}

func readUpmonProfitRows[T any](ctx context.Context, tx *sql.Tx, out *[]T, entity, query string, scan func(*sql.Rows, *T) error, args ...any) error {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("upmon daily profit: query %s: %w", entity, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var row T
		if err := scan(rows, &row); err != nil {
			return fmt.Errorf("upmon daily profit: scan %s: %w", entity, err)
		}
		*out = append(*out, row)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("upmon daily profit: read %s: %w", entity, err)
	}
	return nil
}
