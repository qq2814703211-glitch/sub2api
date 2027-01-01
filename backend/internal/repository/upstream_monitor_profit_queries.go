package repository

// The version check reads only monitor metadata, bill values, an indexed
// first-log lookup and the small delayed-write counters. A normal live usage
// insert never changes a closed day's version. Ignore sync timestamps and
// account rates: neither changes the attribution of an already priced call.
var upmonProfitLookupSQL = `
WITH requested AS MATERIALIZED (
    SELECT * FROM unnest($1::date[], $2::timestamptz[], $3::timestamptz[])
        AS r(business_day, day_start, day_end)
), site AS MATERIALIZED (
    SELECT statement_timestamp() AS checked_at, ` + upmonRefreshIntervalSQL + ` AS interval_seconds,
           (SELECT created_at FROM usage_logs ORDER BY created_at LIMIT 1) AS first_log,
           (SELECT retained_from FROM usage_key_daily_state WHERE id = 1) AS retained,
           (SELECT md5(COALESCE(string_agg((id, account_id, extract(epoch FROM started_at),
                    extract(epoch FROM ended_at))::text, ',' ORDER BY id), '')) FROM upmon_bindings) AS assignments,
           concat('4:',
             (SELECT md5(string_agg((b.id, b.channel_id, b.group_id, b.remote_key_id, a.type)::text, ',' ORDER BY b.id))
                FROM upmon_bindings b LEFT JOIN accounts a ON a.id = b.account_id), ':',
             (SELECT md5(string_agg((id, type, timezone, recharge_multiplier, recharge_multiplier_mode)::text, ',' ORDER BY id)) FROM upmon_channels), ':',
             (SELECT md5(string_agg((id, channel_id)::text, ',' ORDER BY id)) FROM upmon_groups)
           ) AS dimensions
), bills AS (
    SELECT d.business_day,
           md5(string_agg((d.channel_id, d.remote_key_id, d.timezone, COALESCE(d.final_value, d.latest_value),
                           d.currency, d.source, d.completeness, d.null_reason, d.debit_basis->'token_name_changed', extract(epoch FROM d.observed_through))::text, ','
                          ORDER BY d.channel_id, d.remote_key_id, d.observed_through DESC NULLS LAST, d.id)) AS costs
    FROM upmon_daily d JOIN requested r USING (business_day) CROSS JOIN site
    WHERE r.day_end <= site.checked_at
    GROUP BY d.business_day
), inputs AS MATERIALIZED (
    SELECT r.*, site.*, r.day_end <= site.checked_at AS closed,
           COALESCE(site.retained > r.day_start, FALSE) OR COALESCE(site.first_log >= r.day_end, FALSE) AS unavailable,
           COALESCE(b.costs, '') AS costs,
           CASE WHEN r.day_end <= site.checked_at THEN COALESCE((
               SELECT SUM(revision) FROM upmon_profit_usage_revisions
               WHERE bucket >= date_bin('15 minutes', r.day_start, TIMESTAMPTZ '2000-01-01 00:00:00+00')
                 AND bucket < r.day_end
           ), 0)::bigint ELSE 0 END AS revision
    FROM requested r CROSS JOIN site LEFT JOIN bills b USING (business_day)
), matched AS (
    SELECT i.*, s.usage_at, s.snapshot_at, s.report, s.point, s.spends, s.closed AS was_closed,
           s.closed AND i.closed AND s.assignment_version = i.assignments AND s.usage_revision = i.revision AS reusable,
           s.closed = i.closed AND s.assignment_version = i.assignments AND s.dimensions_version = i.dimensions
               AND s.history_unavailable = i.unavailable AND CASE WHEN i.closed THEN
                   s.usage_revision = i.revision AND s.costs_version = i.costs
               ELSE s.snapshot_at + make_interval(secs => i.interval_seconds) > i.checked_at END AS valid
    FROM inputs i LEFT JOIN upmon_profit_snapshots s USING (business_day, day_start, day_end)
)
SELECT business_day::text, interval_seconds, closed, COALESCE(was_closed, FALSE), unavailable,
       COALESCE(first_log < day_end, FALSE), assignments, dimensions, costs, revision, usage_at, snapshot_at,
       CASE WHEN valid THEN CASE WHEN $4 = 'detail' THEN report ELSE point END END,
       CASE WHEN reusable AND NOT valid THEN spends END,
       CASE WHEN $4 = 'overview' AND valid THEN jsonb_build_object('channels', report->'channels', 'groups', report->'groups') END
FROM matched ORDER BY business_day
`

const upmonPublishProfitSQL = `
INSERT INTO upmon_profit_snapshots (business_day, day_start, day_end, closed, usage_revision,
    assignment_version, dimensions_version, costs_version, history_unavailable, usage_at, snapshot_at, spends, report, point)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, COALESCE($10, clock_timestamp()), clock_timestamp(), $11, $12, $13)
ON CONFLICT (business_day, day_start, day_end) DO UPDATE SET
    closed = EXCLUDED.closed, usage_revision = EXCLUDED.usage_revision,
    assignment_version = EXCLUDED.assignment_version, dimensions_version = EXCLUDED.dimensions_version,
    costs_version = EXCLUDED.costs_version, history_unavailable = EXCLUDED.history_unavailable,
    usage_at = EXCLUDED.usage_at, snapshot_at = EXCLUDED.snapshot_at, spends = EXCLUDED.spends,
    report = EXCLUDED.report, point = EXCLUDED.point
RETURNING snapshot_at
`
