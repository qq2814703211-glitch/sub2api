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
--   2. Only closed_before (and the in-flight build registration) is rolled back.
--      The key read paths re-derive whole days from usage_logs, so "this day is
--      no longer final" is the entire signal they need. There are no partial-day
--      buckets to protect.
--
-- Rolling closed_before back is always safe: readers stop using that day and the
-- original query answers instead, then the next Sync re-derives it. That is also
-- why the triggers never need to touch the derived tables themselves.
--
-- retained_from is the other half of the retention story. Before usage_logs rows
-- are deleted, the cleanup advances retained_from to the local-day-aligned
-- cutoff. Triggers ignore instants older than retained_from (those rows are
-- outside every readable bucket by construction), and readers floor their rollup
-- window at it. Without that, the cleanup's own DELETEs would roll the watermark
-- back to 1970 and force a full rebuild on every retention run.
--
-- building_until / build_dirty_from are the non-blocking-build registration, the
-- same pair migration 251 added for the group rollup. Sync registers the target
-- date before it starts deleting and recomputing buckets; an invalidation that
-- lands inside the build interval records its day in build_dirty_from, and the
-- publication only advances closed_before to LEAST(target, build_dirty_from).
-- Without the registration, a publication that read closed_before *before* a
-- concurrent correction would overwrite the correction's rollback and publish a
-- bucket that was never rebuilt.

SET LOCAL lock_timeout = '5s';

ALTER TABLE usage_key_daily_state
    ADD COLUMN IF NOT EXISTS retained_from TIMESTAMPTZ NOT NULL DEFAULT TIMESTAMPTZ '1970-01-01 00:00:00+00',
    ADD COLUMN IF NOT EXISTS building_until DATE,
    ADD COLUMN IF NOT EXISTS build_dirty_from DATE;

COMMENT ON COLUMN usage_key_daily_state.retained_from IS
    'usage_logs before this instant are deleted by retention cleanup; day buckets before it are not readable.';
COMMENT ON COLUMN usage_key_daily_state.building_until IS
    'Target date of an in-flight rebuild (exclusive upper bound); NULL when no rebuild is running.';
COMMENT ON COLUMN usage_key_daily_state.build_dirty_from IS
    'Earliest day whose source rows changed while a rebuild was in flight; publication does not advance past it.';

ALTER TABLE usage_key_model_daily_state
    ADD COLUMN IF NOT EXISTS building_until DATE,
    ADD COLUMN IF NOT EXISTS build_dirty_from DATE;

COMMENT ON COLUMN usage_key_model_daily_state.building_until IS
    'Target date of an in-flight rebuild (exclusive upper bound); NULL when no rebuild is running.';
COMMENT ON COLUMN usage_key_model_daily_state.build_dirty_from IS
    'Earliest day whose source rows changed while a rebuild was in flight; publication does not advance past it.';

-- 按受影响日期后退两张汇总表的发布水位，并登记重建期间出现的脏日期。
--
-- bucket_timezone 不再由调用方传入：写会话的 TimeZone 与日桶口径是两件事，
-- 同一个事务完全可能 SET LOCAL TIME ZONE 成别的时区（清理脚本、运维会话、
-- 未来的批量导入都会）。两张 state 表各自记着日桶实际使用的时区名，那也是
-- 读侧唯一信任的口径，所以这里按表读取，函数签名只留 affected_at。
--
-- 早于 retained_from 的变更不属于任何可读日桶，直接忽略。
-- 两张表各自独立判定：某一张被关闭时，另一张仍然要正确失效。
CREATE OR REPLACE FUNCTION invalidate_key_usage_rollups_at(affected_at TIMESTAMPTZ)
RETURNS VOID
LANGUAGE plpgsql
AS $$
DECLARE
    state_timezone TEXT;
    state_closed_before DATE;
    state_retained_from TIMESTAMPTZ;
    state_building_until DATE;
    state_build_dirty_from DATE;
    affected_date DATE;
BEGIN
    IF affected_at IS NULL THEN
        RETURN;
    END IF;

    -- usage_key_daily
    SELECT timezone_name, closed_before, retained_from, building_until, build_dirty_from
    INTO state_timezone, state_closed_before, state_retained_from, state_building_until, state_build_dirty_from
    FROM usage_key_daily_state
    WHERE id = 1
    FOR KEY SHARE;

    IF FOUND AND affected_at >= state_retained_from THEN
        affected_date := (affected_at AT TIME ZONE COALESCE(NULLIF(state_timezone, ''), 'UTC'))::date;
        IF state_closed_before > affected_date
            OR (
                state_building_until > affected_date
                AND (state_build_dirty_from IS NULL OR state_build_dirty_from > affected_date)
            ) THEN
            UPDATE usage_key_daily_state
            SET closed_before = LEAST(closed_before, affected_date),
                build_dirty_from = CASE
                    WHEN building_until > affected_date THEN LEAST(build_dirty_from, affected_date)
                    ELSE build_dirty_from
                END,
                updated_at = NOW()
            WHERE id = 1;
        END IF;
    END IF;

    -- usage_key_model_daily
    SELECT timezone_name, closed_before, retained_from, building_until, build_dirty_from
    INTO state_timezone, state_closed_before, state_retained_from, state_building_until, state_build_dirty_from
    FROM usage_key_model_daily_state
    WHERE id = 1
    FOR KEY SHARE;

    IF FOUND AND affected_at >= state_retained_from THEN
        affected_date := (affected_at AT TIME ZONE COALESCE(NULLIF(state_timezone, ''), 'UTC'))::date;
        IF state_closed_before > affected_date
            OR (
                state_building_until > affected_date
                AND (state_build_dirty_from IS NULL OR state_build_dirty_from > affected_date)
            ) THEN
            UPDATE usage_key_model_daily_state
            SET closed_before = LEAST(closed_before, affected_date),
                build_dirty_from = CASE
                    WHEN building_until > affected_date THEN LEAST(build_dirty_from, affected_date)
                    ELSE build_dirty_from
                END,
                updated_at = NOW()
            WHERE id = 1;
        END IF;
    END IF;
END;
$$;

-- 登记一次非阻塞重建，返回本轮要重算的起始本地日；无需重算时返回 NULL。
--
-- 为什么要有登记：Sync 的旧写法是「读完 closed_before → 重算 → 把 closed_before
-- 写成今天」。如果重算期间有别的会话把某个更早的日改脏（触发器的回退），这次
-- 发布就会把它盖掉，那个日从此带着旧桶出现在快路径里。
--
-- 登记把 building_until 推到 target_date；此后落在 target_date 之前的源记录变更
-- 由 invalidate_key_usage_rollups_at 记进 build_dirty_from，发布时只推进到
-- build_dirty_from。登记用 FOR UPDATE 锁状态行：失效函数取 FOR KEY SHARE，两者
-- 互斥，于是每次源记录变更要么先于登记提交、被本轮重算的快照看到，要么看到
-- 登记并记脏 —— 不存在第三种可能。
--
-- closed_before 在登记时不动：本轮重算的区间 [start_date, target_date) 本来就
-- 全是未发布的日，读者仍在 raw 上回答它们；重算失败中断也不会让读者读到半成品。
CREATE OR REPLACE FUNCTION register_key_usage_daily_rollup_build(target_date DATE, bucket_timezone TEXT)
RETURNS DATE
LANGUAGE plpgsql
AS $$
DECLARE
    state_closed_before DATE;
    state_timezone TEXT;
    state_retained_date DATE;
    start_date DATE;
BEGIN
    SELECT closed_before, timezone_name, (retained_from AT TIME ZONE bucket_timezone)::date
    INTO state_closed_before, state_timezone, state_retained_date
    FROM usage_key_daily_state
    WHERE id = 1
    FOR UPDATE;

    IF NOT FOUND THEN
        RETURN NULL;
    END IF;

    IF state_timezone = bucket_timezone AND state_closed_before = target_date THEN
        -- 稳态：没有要重算的日，顺手清掉上次中断留下的登记，否则后续失效会一直记脏。
        UPDATE usage_key_daily_state
        SET building_until = NULL, build_dirty_from = NULL, updated_at = NOW()
        WHERE id = 1 AND building_until IS NOT NULL;
        RETURN NULL;
    END IF;

    -- 时区口径变了，或水位已经落在保留期里：已有的日桶不能再信任，从可读下界重建。
    start_date := state_closed_before;
    IF state_timezone <> bucket_timezone OR state_closed_before <= state_retained_date THEN
        start_date := state_retained_date;
    END IF;
    IF start_date > target_date THEN
        start_date := target_date;
    END IF;

    UPDATE usage_key_daily_state
    SET building_until = target_date, build_dirty_from = NULL, updated_at = NOW()
    WHERE id = 1;

    RETURN start_date;
END;
$$;

-- usage_key_model_daily 的同名登记。两张表的判定逐条相同，只有表名不同：
-- 不抽成一张通用函数，是因为「换表名」这类参数化会掩盖某一张表漏改列的风险。
CREATE OR REPLACE FUNCTION register_key_usage_model_daily_rollup_build(target_date DATE, bucket_timezone TEXT)
RETURNS DATE
LANGUAGE plpgsql
AS $$
DECLARE
    state_closed_before DATE;
    state_backfilled_from DATE;
    state_timezone TEXT;
    state_retained_date DATE;
    start_date DATE;
BEGIN
    SELECT closed_before, backfilled_from, timezone_name, (retained_from AT TIME ZONE bucket_timezone)::date
    INTO state_closed_before, state_backfilled_from, state_timezone, state_retained_date
    FROM usage_key_model_daily_state
    WHERE id = 1
    FOR UPDATE;

    IF NOT FOUND THEN
        RETURN NULL;
    END IF;

    -- backfilled_from 还停在建表默认值：这张表从没被回填过，交给 BackfillAll。
    IF state_backfilled_from = DATE '9999-12-31' THEN
        RETURN NULL;
    END IF;

    IF state_timezone = bucket_timezone AND state_closed_before = target_date THEN
        UPDATE usage_key_model_daily_state
        SET building_until = NULL, build_dirty_from = NULL, updated_at = NOW()
        WHERE id = 1 AND building_until IS NOT NULL;
        RETURN NULL;
    END IF;

    start_date := state_closed_before;
    IF state_timezone <> bucket_timezone OR state_closed_before <= state_retained_date THEN
        start_date := state_retained_date;
    END IF;
    IF start_date < state_backfilled_from THEN
        start_date := state_backfilled_from;
    END IF;
    IF start_date > target_date THEN
        start_date := target_date;
    END IF;

    UPDATE usage_key_model_daily_state
    SET building_until = target_date, build_dirty_from = NULL, updated_at = NOW()
    WHERE id = 1;

    RETURN start_date;
END;
$$;

-- 保留期清理与分区删除后由应用侧调用：把某时刻之前的日桶从可读窗口里摘掉。
-- 只推进 retained_from，不动 closed_before —— 桶本身仍然连续，只是更早的
-- raw 没了，读侧必须以 retained_from 为下界。
CREATE OR REPLACE FUNCTION expire_key_usage_rollups_before(cutoff TIMESTAMPTZ)
RETURNS VOID
LANGUAGE plpgsql
AS $$
BEGIN
    IF cutoff IS NULL THEN
        RETURN;
    END IF;

    UPDATE usage_key_daily_state
    SET retained_from = GREATEST(retained_from, cutoff), updated_at = NOW()
    WHERE id = 1;

    UPDATE usage_key_model_daily_state
    SET retained_from = GREATEST(retained_from, cutoff), updated_at = NOW()
    WHERE id = 1;
END;
$$;

-- INSERT：网关高频路径。transition table 让每个批量 INSERT 只对每个状态行取一次
-- KEY SHARE，并且只有确实落在已发布日期上的时候才写状态行。
CREATE OR REPLACE FUNCTION invalidate_key_usage_rollups_after_insert()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
DECLARE
    affected_at TIMESTAMPTZ;
BEGIN
    SELECT MIN(created_at) INTO affected_at FROM inserted_usage_logs;
    IF affected_at IS NOT NULL THEN
        PERFORM invalidate_key_usage_rollups_at(affected_at);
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
    affected_at TIMESTAMPTZ;
BEGIN
    SELECT MIN(created_at) INTO affected_at FROM deleted_usage_logs;
    IF affected_at IS NOT NULL THEN
        PERFORM invalidate_key_usage_rollups_at(affected_at);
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
    affected_at TIMESTAMPTZ;
BEGIN
    SELECT LEAST(
               (SELECT MIN(created_at) FROM old_usage_logs),
               (SELECT MIN(created_at) FROM new_usage_logs)
           )
    INTO affected_at;

    IF affected_at IS NOT NULL THEN
        PERFORM invalidate_key_usage_rollups_at(affected_at);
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
