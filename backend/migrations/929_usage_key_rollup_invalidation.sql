-- Migration: 929_usage_key_rollup_invalidation
--
-- usage_key_daily and usage_key_model_daily are derived tables: every row is a
-- re-aggregation of a closed local day of usage_logs. Until this migration
-- nothing tied them back to the source table, so any change to a published day
-- left a stale bucket behind and the read path kept serving it:
--
--   * retention cleanup deletes usage_logs rows (whole days, then whole monthly
--     partitions) and the key buckets kept the deleted history, so the rollup
--     lifetime totals and costs came out higher than the original query;
--   * an admin deleting a single usage log, or a pricing correction updating
--     total_cost/actual_cost on an old row, left the bucket silently wrong for
--     that day;
--   * a late-arriving row (a retry that committed after the day closed) was
--     never picked up, because closed_before had already moved past its day.
--
-- The group rollup (migrations 222 / 251) solved the same problem with row-level
-- triggers that roll the publish watermark back to the affected day. The key
-- rollups need the same treatment, with two differences that make the design
-- cheaper and simpler here:
--
--   1. Statement-level triggers with transition tables, so a bulk INSERT of N
--      rows locks and touches the state row once per statement instead of once
--      per row. usage_logs is the gateway write hot path; per-row state locks
--      there would serialize every request.
--   2. Only closed_before is rolled back. The key read paths re-derive whole days
--      from usage_logs, so "this day is no longer final" is the entire signal
--      they need. There are no partial-day buckets to protect.
--
-- Rolling closed_before back is always safe: readers stop using that day and the
-- original query answers instead, then the next Sync re-derives it. That is also
-- why the triggers never need to touch the derived tables themselves.
--
-- retained_from is the other half of the retention story. Before usage_logs rows
-- are deleted, the cleanup advances retained_from to the local-day-aligned
-- cutoff and drops the day buckets before it. Triggers ignore instants older than
-- retained_from (those rows are outside every readable bucket by construction),
-- and readers floor their rollup window at it. Without that, the cleanup's own
-- DELETEs would roll the watermark back to 1970 and force a full rebuild on
-- every retention run.

SET LOCAL lock_timeout = '5s';

ALTER TABLE usage_key_daily_state
    ADD COLUMN IF NOT EXISTS retained_from TIMESTAMPTZ NOT NULL DEFAULT TIMESTAMPTZ '1970-01-01 00:00:00+00';

COMMENT ON COLUMN usage_key_daily_state.retained_from IS
    'usage_logs before this instant are deleted by retention cleanup; day buckets before it are not readable.';

-- 按受影响日期后退两张汇总表的发布水位。
--
-- affected_at 是发生变化的 usage_logs 行的 created_at；按其所在本地自然日截断。
-- 早于 retained_from 的变更不属于任何可读日桶，直接忽略。
-- 两张表各自独立判定：某一张被关闭时，另一张仍然要正确失效。
CREATE OR REPLACE FUNCTION invalidate_key_usage_rollups_at(affected_at TIMESTAMPTZ, bucket_timezone TEXT)
RETURNS VOID
LANGUAGE plpgsql
AS $$
DECLARE
    affected_date DATE;
    state_closed_before DATE;
    state_retained_from TIMESTAMPTZ;
BEGIN
    IF affected_at IS NULL THEN
        RETURN;
    END IF;

    affected_date := (affected_at AT TIME ZONE bucket_timezone)::date;

    -- usage_key_daily
    SELECT closed_before, retained_from
    INTO state_closed_before, state_retained_from
    FROM usage_key_daily_state
    WHERE id = 1
    FOR KEY SHARE;

    IF FOUND AND affected_at >= state_retained_from AND state_closed_before > affected_date THEN
        UPDATE usage_key_daily_state
        SET closed_before = affected_date, updated_at = NOW()
        WHERE id = 1;
    END IF;

    -- usage_key_model_daily
    SELECT closed_before, retained_from
    INTO state_closed_before, state_retained_from
    FROM usage_key_model_daily_state
    WHERE id = 1
    FOR KEY SHARE;

    IF FOUND AND affected_at >= state_retained_from AND state_closed_before > affected_date THEN
        UPDATE usage_key_model_daily_state
        SET closed_before = affected_date, updated_at = NOW()
        WHERE id = 1;
    END IF;
END;
$$;

-- INSERT：网关高频路径。transition table 让每个批量 INSERT 只对每个状态行取一次
-- KEY SHARE，并且只有确实落在已发布日期上的时候才写状态行。
CREATE OR REPLACE FUNCTION invalidate_key_usage_rollups_after_insert()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
DECLARE
    configured_timezone TEXT := current_setting('TimeZone');
    affected_at TIMESTAMPTZ;
BEGIN
    SELECT MIN(created_at) INTO affected_at FROM inserted_usage_logs;
    IF affected_at IS NOT NULL THEN
        PERFORM invalidate_key_usage_rollups_at(affected_at, configured_timezone);
    END IF;
    RETURN NULL;
END;
$$;

-- DELETE：保留期清理、分区删除、外键级联都会走到这里。
CREATE OR REPLACE FUNCTION invalidate_key_usage_rollups_after_delete()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
DECLARE
    configured_timezone TEXT := current_setting('TimeZone');
    affected_at TIMESTAMPTZ;
BEGIN
    SELECT MIN(created_at) INTO affected_at FROM deleted_usage_logs;
    IF affected_at IS NOT NULL THEN
        PERFORM invalidate_key_usage_rollups_at(affected_at, configured_timezone);
    END IF;
    RETURN NULL;
END;
$$;

-- UPDATE：列清单与 transition table 不能同时使用（PostgreSQL 报
-- "transition tables cannot be specified for triggers with column lists"），
-- 所以这里对整条语句生效。UPDATE 在 usage_logs 上只出现在清理、补价这类后台
-- 任务里，语句级触发器在空变更集上几乎不花钱。
--
-- 取「旧行最早时刻」与「新行最早时刻」的较小值，而不是按 id 配对后取逐行
-- LEAST：配对要求 id 全局唯一，而 usage_logs 是按 created_at 分区的，跨分区
-- 语句里 id 唯一性依赖 BIGSERIAL 的分配顺序，不该由触发器假设。取两端最小值
-- 只会让失效日期偏早，也就是多重算一天，方向是安全的；配对失败则会漏掉失效。
CREATE OR REPLACE FUNCTION invalidate_key_usage_rollups_after_update()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
DECLARE
    configured_timezone TEXT := current_setting('TimeZone');
    affected_at TIMESTAMPTZ;
BEGIN
    SELECT LEAST(
               (SELECT MIN(created_at) FROM old_usage_logs),
               (SELECT MIN(created_at) FROM new_usage_logs)
           )
    INTO affected_at;

    IF affected_at IS NOT NULL THEN
        PERFORM invalidate_key_usage_rollups_at(affected_at, configured_timezone);
    END IF;
    RETURN NULL;
END;
$$;

DROP TRIGGER IF EXISTS usage_logs_key_rollup_invalidate_insert ON usage_logs;
CREATE TRIGGER usage_logs_key_rollup_invalidate_insert
AFTER INSERT ON usage_logs
REFERENCING NEW TABLE AS inserted_usage_logs
FOR EACH STATEMENT
EXECUTE FUNCTION invalidate_key_usage_rollups_after_insert();

DROP TRIGGER IF EXISTS usage_logs_key_rollup_invalidate_delete ON usage_logs;
CREATE TRIGGER usage_logs_key_rollup_invalidate_delete
AFTER DELETE ON usage_logs
REFERENCING OLD TABLE AS deleted_usage_logs
FOR EACH STATEMENT
EXECUTE FUNCTION invalidate_key_usage_rollups_after_delete();

DROP TRIGGER IF EXISTS usage_logs_key_rollup_invalidate_update ON usage_logs;
CREATE TRIGGER usage_logs_key_rollup_invalidate_update
AFTER UPDATE ON usage_logs
REFERENCING OLD TABLE AS old_usage_logs NEW TABLE AS new_usage_logs
FOR EACH STATEMENT
EXECUTE FUNCTION invalidate_key_usage_rollups_after_update();
