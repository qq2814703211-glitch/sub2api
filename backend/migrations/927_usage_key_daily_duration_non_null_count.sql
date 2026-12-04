-- Migration: 927_usage_key_daily_duration_non_null_count
--
-- Why: DashboardStats.AverageDurationMs is COALESCE(AVG(duration_ms), 0) over
-- usage_logs. AVG(duration_ms) ignores NULL rows (duration_ms is nullable and is
-- written as NULL when a request never carried a duration). The rollup already
-- stores duration_sum = SUM(COALESCE(duration_ms, 0)) and duration_count =
-- COUNT(*), which counts NULL rows in the denominator as zero. Those two
-- disagree the moment any row in the window has a NULL duration_ms, so AVG
-- cannot be answered from the rollup with those two columns alone.
--
-- duration_non_null_count makes the rollup able to answer AVG exactly:
--   AVG(duration_ms) = CASE WHEN duration_non_null_count = 0 THEN 0
--                          ELSE duration_sum / duration_non_null_count END
-- duration_sum already treats NULL as 0, which is a no-op once the denominator
-- excludes those rows. The `= 0` branch is not a fallback: AVG over a group
-- whose rows are all NULL returns NULL, and the original query wraps it in
-- COALESCE(..., 0), so 0 is the exact answer for a fully-NULL bucket.
--
-- That last sentence is why the column alone is not enough. A bucket that has
-- never been recomputed since this migration also reads 0 here, and the reader
-- cannot tell "all durations are NULL, answer is 0" from "this day predates the
-- migration, the count is unknown". Treating the first case as unknown makes the
-- fast path fall back forever; treating the second as known returns a silently
-- wrong average. duration_counts_computed separates the two states explicitly:
--
--   duration_counts_computed = false -> the counter has never been written for
--       this bucket (pre-927 row, columns still at their defaults). Readers MUST
--       fall back, and Sync MUST recompute the bucket.
--   duration_counts_computed = true  -> duration_non_null_count is the real
--       COUNT(duration_ms) for that day, including a legitimate 0.
--
-- Backfill: both columns default so the ALTER is cheap on a large table. Existing
-- rows stay at (0, false) until usageKeyDailyRollupRepository.Sync recomputes
-- them. Sync calls repairMissingDurationCounts on every tick, which selects the
-- distinct days that still have duration_counts_computed = false and re-aggregates
-- exactly those days with the same upsert the incremental path uses. Once a day
-- is repaired it is never selected again, so a steady-state Sync neither rewrites
-- the bucket nor bumps computed_at.
ALTER TABLE usage_key_daily
    ADD COLUMN IF NOT EXISTS duration_non_null_count BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS duration_counts_computed BOOLEAN NOT NULL DEFAULT FALSE;

COMMENT ON COLUMN usage_key_daily.duration_non_null_count IS
    'COUNT(duration_ms) over the day (NULLs excluded). With duration_sum it answers AVG(duration_ms) exactly. Only meaningful when duration_counts_computed is true.';
COMMENT ON COLUMN usage_key_daily.duration_counts_computed IS
    'false = this bucket predates migration 927 and its duration counters have never been written; readers must fall back and Sync must recompute it. true = the counters are the real aggregate, including a legitimate 0.';
