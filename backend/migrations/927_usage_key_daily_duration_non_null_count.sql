-- Migration: 927_usage_key_daily_duration_non_null_count
--
-- Why: DashboardStats.AverageDurationMs is AVG(duration_ms) over usage_logs.
-- AVG(duration_ms) ignores NULL rows (duration_ms is nullable and is written
-- as NULL when a request never carried a duration). The rollup already stores
-- duration_sum = SUM(COALESCE(duration_ms, 0)) and duration_count = COUNT(*),
-- which counts NULL rows in the denominator as zero. Those two disagree the
-- moment any row in the window has a NULL duration_ms, so AVG cannot be
-- answered from the rollup today.
--
-- This column makes the rollup able to answer AVG exactly:
--   AVG(duration_ms) = duration_sum / NULLIF(duration_non_null_count, 0)
-- duration_sum already treats NULL as 0, which is a no-op once the denominator
-- excludes those rows.
--
-- Backfill: the column defaults to 0 so the migration is cheap on a large table.
-- Existing rows are corrected by usageKeyDailyRollupRepository.Sync, which calls
-- repairMissingDurationCounts on every tick: it finds the days that still have
-- duration_count > 0 but duration_non_null_count = 0 and re-aggregates exactly
-- those days with the same upsert the incremental path uses. Without that step
-- the old buckets would stay at 0 forever (Sync only ever recomputes the last
-- day), and readers would fall back on every request.
-- Until a day is repaired the value is 0, and readers treat a zero count as
-- "not answerable from the rollup" and fall back to the raw scan, so no reader
-- ever sees a wrong average.
ALTER TABLE usage_key_daily
    ADD COLUMN IF NOT EXISTS duration_non_null_count BIGINT NOT NULL DEFAULT 0;

COMMENT ON COLUMN usage_key_daily.duration_non_null_count IS
    'COUNT(duration_ms) over the day (NULLs excluded). With duration_sum it answers AVG(duration_ms) exactly. 0 means "not yet computed" for rows written before migration 927.';
