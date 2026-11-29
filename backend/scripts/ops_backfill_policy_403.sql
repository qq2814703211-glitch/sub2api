-- Run with psql -X -v from_ts=<inclusive ISO timestamp> -v to_ts=<exclusive ISO timestamp>
-- and -f ops_backfill_policy_403.sql. The default is a read-only preview.
-- To apply, also pass -v apply=true. Use completed buckets and pause overlapping
-- preaggregation for the selected window. All bucket boundaries below are UTC.
\set ON_ERROR_STOP on
BEGIN;
SET LOCAL statement_timeout='10min';
\if :{?apply}
\else
  \set apply false
\endif
\if :apply
-- Only previously unmarked 403s enter the delta, so reruns cannot deduct twice.
-- Lock the selected log rows to serialize overlapping backfills.
CREATE TEMP TABLE _policy_403 ON COMMIT DROP AS
SELECT id, date_trunc('hour', created_at, 'UTC') AS bucket_start,
       COALESCE(platform, 'unknown') AS platform, group_id, error_owner,
       COALESCE(upstream_status_code, status_code) AS effective_status_code, is_count_tokens
FROM ops_error_logs
WHERE status_code = 403 AND NOT is_business_limited
  AND created_at >= :'from_ts'::timestamptz AND created_at < :'to_ts'::timestamptz
FOR UPDATE;

UPDATE ops_error_logs SET is_business_limited = true WHERE id IN (SELECT id FROM _policy_403);

-- Match the global, platform and group rows of the preaggregator. Informational
-- count_tokens probes are classified in the log but do not contribute to metrics.
CREATE TEMP TABLE _policy_hour ON COMMIT DROP AS
SELECT bucket_start, platform, group_id, count(*) AS n,
       count(*) FILTER (WHERE error_owner = 'provider' AND effective_status_code NOT IN (429,529)) AS provider_n
FROM _policy_403 WHERE NOT is_count_tokens
GROUP BY GROUPING SETS ((bucket_start), (bucket_start, platform), (bucket_start, platform, group_id))
HAVING GROUPING(group_id) = 1 OR group_id IS NOT NULL;

-- request_count_sla is derived, not a stored column. Missing hourly buckets
-- are filled by the preaggregation job on its next recomputation.
UPDATE ops_metrics_hourly m
SET business_limited_count = m.business_limited_count + d.n,
    error_count_sla = GREATEST(m.error_count_sla - d.n, 0),
    upstream_error_count_excl_429_529 = GREATEST(m.upstream_error_count_excl_429_529 - d.provider_n, 0)
FROM _policy_hour d
WHERE m.bucket_start = d.bucket_start AND m.platform IS NOT DISTINCT FROM d.platform
  AND m.group_id IS NOT DISTINCT FROM d.group_id;

WITH delta AS (
  SELECT (bucket_start AT TIME ZONE 'UTC')::date AS bucket_date, platform, group_id,
         sum(n) AS n, sum(provider_n) AS provider_n
  FROM _policy_hour GROUP BY 1,2,3
)
UPDATE ops_metrics_daily m
SET business_limited_count = m.business_limited_count + d.n,
    error_count_sla = GREATEST(m.error_count_sla - d.n, 0),
    upstream_error_count_excl_429_529 = GREATEST(m.upstream_error_count_excl_429_529 - d.provider_n, 0)
FROM delta d
WHERE m.bucket_date = d.bucket_date AND m.platform IS NOT DISTINCT FROM d.platform
  AND m.group_id IS NOT DISTINCT FROM d.group_id;
\else
SET TRANSACTION READ ONLY;
-- Capacity counters describe actual provider responses independently of SLA.
-- Mixed client-403 / upstream-capacity rows already contribute to these counts.
SELECT count(*), min(created_at), max(created_at),
       count(*) FILTER (WHERE error_owner = 'provider' AND NOT is_count_tokens AND upstream_status_code = 429) AS mixed_upstream_429,
       count(*) FILTER (WHERE error_owner = 'provider' AND NOT is_count_tokens AND upstream_status_code = 529) AS mixed_upstream_529
FROM ops_error_logs
WHERE status_code = 403 AND NOT is_business_limited
  AND created_at >= :'from_ts'::timestamptz AND created_at < :'to_ts'::timestamptz;
\endif
COMMIT;
