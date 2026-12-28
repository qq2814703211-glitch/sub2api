package repository

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// The retention watermark detects partial days. The oldest raw log also detects
// days entirely before the observed history when the watermark predates it.
const upmonDailyProfitHistorySQL = `
SELECT (SELECT created_at FROM usage_logs ORDER BY created_at LIMIT 1),
       state.retained_from, state.closed_before::text, state.timezone_name,
       state.enabled, state.invalidation_epoch
FROM (SELECT 1 AS id) AS singleton
LEFT JOIN usage_key_daily_state state USING (id)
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
SELECT width_bucket(u.created_at, $3::timestamptz[]) AS day_index,
       COALESCE(a.binding_id, 0), COALESCE(a.inferred, FALSE), SUM(u.actual_cost)
FROM usage_logs u
LEFT JOIN assignments a ON a.account_id = u.account_id
    AND COALESCE(u.pricing_at, u.created_at) >= a.starts_at
    AND COALESCE(u.pricing_at, u.created_at) < a.ends_at
WHERE u.created_at >= $1 AND u.created_at < $2
  AND ($4::int[] IS NULL OR width_bucket(u.created_at, $3::timestamptz[]) = ANY($4))
GROUP BY 1, 2, 3
`

const upmonDailyProfitBindingsSQL = `
SELECT id, account_id, channel_id, group_id, COALESCE(remote_key_id, 0), ended_at IS NULL, started_at, ended_at
FROM upmon_bindings ORDER BY id
`

const upmonDailyProfitCostSQL = `
SELECT business_day::text, channel_id, COALESCE(remote_key_id, 0), amount, currency, source,
       completeness <> 'complete' OR NULLIF(btrim(null_reason), '') IS NOT NULL OR amount < 0
FROM (
    SELECT DISTINCT ON (d.business_day, d.channel_id, d.remote_key_id)
           d.business_day, d.channel_id, d.remote_key_id, COALESCE(d.final_value, d.latest_value) AS amount,
           d.currency, d.source, d.completeness, d.null_reason
    FROM upmon_daily d
    JOIN unnest($3::date[], $4::bigint[], $5::text[], $6::text[], $7::text[])
        AS eligible(business_day, channel_id, current_timezone, legacy_channel_timezone, legacy_key_timezone)
        ON d.business_day = eligible.business_day AND d.channel_id = eligible.channel_id
        AND d.timezone IN (eligible.current_timezone, CASE WHEN d.scope = 'channel'
            THEN NULLIF(eligible.legacy_channel_timezone, '') ELSE NULLIF(eligible.legacy_key_timezone, '') END)
    WHERE d.business_day >= $1::date AND d.business_day <= $2::date
        AND COALESCE(d.final_value, d.latest_value)::text NOT IN ('NaN', 'Infinity', '-Infinity')
    ORDER BY d.business_day, d.channel_id, d.remote_key_id, (d.source = $8) ASC, d.observed_through DESC NULLS LAST,
        CASE WHEN d.scope = 'channel' THEN d.timezone = eligible.legacy_channel_timezone
             ELSE d.timezone = eligible.current_timezone END DESC
) daily
ORDER BY business_day, channel_id, remote_key_id NULLS FIRST
`

// Match both boundaries, including days whose UTC offset changes. Older
// refreshes could label channel totals with an invalid name and use UTC for
// key debits when the stored name had surrounding whitespace.
func upmonDailyProfitCostTimezones(day, configured, current string, loc *time.Location, start, end time.Time) (legacyChannel, legacyKey string, matches bool) {
	if !upmonProfitMatchesNaturalDay(day, loc, start, end) {
		return "", "", false
	}
	trimmed := strings.TrimSpace(configured)
	if current != trimmed && trimmed != "" {
		legacyChannel = trimmed
	}
	if current != "UTC" && trimmed != configured && upmonProfitMatchesNaturalDay(day, time.UTC, start, end) {
		legacyKey = "UTC"
	}
	return legacyChannel, legacyKey, true
}

func upmonProfitMatchesNaturalDay(day string, loc *time.Location, start, end time.Time) bool {
	return naturalDayIn(start, loc) == day && naturalDayIn(start.Add(-time.Nanosecond), loc) < day &&
		naturalDayIn(end.Add(-time.Nanosecond), loc) == day && naturalDayIn(end, loc) > day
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
