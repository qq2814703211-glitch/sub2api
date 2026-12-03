-- Migration: 930_usage_key_rollup_invalidation_epoch
--
-- 给两张 key 汇总表补一个单调递增的 invalidation_epoch，用来判定「这次发布是不是
-- 已经过期」。
--
-- 为什么需要：929 用一条状态行上的 building_until / build_dirty_from 记录「本轮
-- 重建期间哪些日被改脏了」。这对**单个**构建者是充分的，但这两个字段是一对共享
-- 单槽，语义却是「属于本次构建者」。只要有两个构建者，就一定会出现「谁清谁的
-- 标记」：
--
--   A 重算完 [5,10)，closed_before = 5，准备发布
--   日 3 被更正 → closed_before = 3、build_dirty_from = 3（此刻快/慢一致，正确）
--   B 登记 → 走非稳态分支把 build_dirty_from 清成 NULL（日 3 待重建被抹掉）
--   A 发布 → LEAST(10, COALESCE(NULL,10)) = 10，可 A 从没重算过日 3
--   → 快路径带着旧桶回答日 3（复审实测 8.75 / 原查 16.5）
--
-- 修法不是再加一列记录「谁的脏标记」，而是给状态行一个世代号：
--
--   * 任何一次**修改状态行**的失效（回退水位或记录脏日）都 +1；
--   * 任何一次登记（进入重建、写 building_until）也 +1 —— 登记即宣告「我是新的
--     一代构建者」，上一代的发布必须失效；
--   * 发布语句带上登记时读到的 epoch，只有它仍是当前值时才生效。
--
-- 于是「过期发布」在 SQL 里就是一条更新 0 行的语句，不依赖任何应用侧约定，
-- 也就不会因为注入式包装器（测试闸门、只读桩）、连接池切换、运维手工执行而失效。
--
-- 只增不减，稳态下不动：写入今天（以及任何 >= closed_before 且 >= building_until
-- 的时刻）的日志不会触发失效。所以正常 60 秒一轮的增量重建照常发布。
--
-- 应用侧另外用每表一把会话级 advisory lock 把重建设计成单构建者（见
-- key_usage_daily_rollup_repo.go 的 keyRollupBuildLock）：锁是为了不让两个构建
-- 者同时重扫 2700 万行、也为了让单槽脏标记重新可用；这一列是让「发布不得越过
-- 未重算的日」成为一条不依赖锁的硬约束。

ALTER TABLE usage_key_daily_state
    ADD COLUMN IF NOT EXISTS invalidation_epoch BIGINT NOT NULL DEFAULT 0;
ALTER TABLE usage_key_model_daily_state
    ADD COLUMN IF NOT EXISTS invalidation_epoch BIGINT NOT NULL DEFAULT 0;

COMMENT ON COLUMN usage_key_daily_state.invalidation_epoch IS
    'Bumped by every rollup invalidation and every build registration; a publication only applies while it still matches the value returned by registration.';
COMMENT ON COLUMN usage_key_model_daily_state.invalidation_epoch IS
    'Bumped by every rollup invalidation and every build registration; a publication only applies while it still matches the value returned by registration.';

-- 失效函数：逻辑与 929 逐条一致（时区按各状态表自己的 timezone_name 判日，不读
-- 写会话的 TimeZone；两张表各自独立判定），只多一处 invalidation_epoch + 1。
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
            SET closed_before = LEAST(usage_key_daily_state.closed_before, affected_date),
                build_dirty_from = CASE
                    WHEN building_until > affected_date THEN LEAST(build_dirty_from, affected_date)
                    ELSE build_dirty_from
                END,
                invalidation_epoch = invalidation_epoch + 1,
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
            SET closed_before = LEAST(usage_key_model_daily_state.closed_before, affected_date),
                build_dirty_from = CASE
                    WHEN building_until > affected_date THEN LEAST(build_dirty_from, affected_date)
                    ELSE build_dirty_from
                END,
                invalidation_epoch = invalidation_epoch + 1,
                updated_at = NOW()
            WHERE id = 1;
        END IF;
    END IF;
END;
$$;

-- 登记函数返回 (重建起点, 本轮世代号)。
--
-- 返回类型变了，CREATE OR REPLACE 换不了，必须先 DROP。这两个函数只被
-- internal/repository/key_usage_daily_rollup_repo.go 与
-- key_model_daily_rollup_repo.go 调用，没有视图、触发器或默认值依赖它们。
--
-- closed_before 在登记时不动：本轮重算的区间 [start_date, target_date) 本来就
-- 全是未发布的日，读者仍在 raw 上回答它们；重算失败中断也不会让读者读到半成品。
DROP FUNCTION IF EXISTS register_key_usage_daily_rollup_build(DATE, TEXT);
DROP FUNCTION IF EXISTS register_key_usage_model_daily_rollup_build(DATE, TEXT);

CREATE FUNCTION register_key_usage_daily_rollup_build(target_date DATE, bucket_timezone TEXT)
RETURNS TABLE (start_date DATE, invalidation_epoch BIGINT)
LANGUAGE plpgsql
AS $$
DECLARE
    state_closed_before DATE;
    state_timezone TEXT;
    state_retained_date DATE;
    state_building_until DATE;
    rebuild_start DATE;
    next_epoch BIGINT;
BEGIN
    SELECT closed_before, timezone_name, (retained_from AT TIME ZONE bucket_timezone)::date, building_until
    INTO state_closed_before, state_timezone, state_retained_date, state_building_until
    FROM usage_key_daily_state
    WHERE id = 1
    FOR UPDATE;

    IF NOT FOUND THEN
        RETURN;
    END IF;

    IF state_timezone = bucket_timezone AND state_closed_before = target_date THEN
        -- 稳态：没有要重算的日，顺手清掉上次中断留下的登记，否则后续失效会一直
        -- 记脏。这里不动 epoch：没有新的构建世代开始。
        UPDATE usage_key_daily_state
        SET building_until = NULL, build_dirty_from = NULL, updated_at = NOW()
        WHERE id = 1 AND building_until IS NOT NULL;
        RETURN;
    END IF;

    -- 时区口径变了，或水位已经落在保留期里：已有的日桶不能再信任，从可读下界重建。
    rebuild_start := state_closed_before;
    IF state_timezone <> bucket_timezone OR state_closed_before <= state_retained_date THEN
        rebuild_start := state_retained_date;
    END IF;
    IF rebuild_start > target_date THEN
        rebuild_start := target_date;
    END IF;

    -- 登记本身 bump epoch：它宣告一个**新的构建世代**开始，此前任何在飞的发布
    -- 都是上一代的产物，必须失效。这是「重叠 Sync」反例的正面解 ——
    -- B 登记时不会去动 A 的脏标记（那会让 A 的发布看不见失效），而是让 A 的发布
    -- 因为世代号不匹配整条 no-op。
    UPDATE usage_key_daily_state
    SET building_until = target_date,
        build_dirty_from = NULL,
        invalidation_epoch = usage_key_daily_state.invalidation_epoch + 1,
        updated_at = NOW()
    WHERE id = 1
    RETURNING usage_key_daily_state.invalidation_epoch INTO next_epoch;

    start_date := rebuild_start;
    invalidation_epoch := next_epoch;
    RETURN NEXT;
END;
$$;

CREATE FUNCTION register_key_usage_model_daily_rollup_build(target_date DATE, bucket_timezone TEXT)
RETURNS TABLE (start_date DATE, invalidation_epoch BIGINT)
LANGUAGE plpgsql
AS $$
DECLARE
    state_closed_before DATE;
    state_backfilled_from DATE;
    state_timezone TEXT;
    state_retained_date DATE;
    state_building_until DATE;
    rebuild_start DATE;
    next_epoch BIGINT;
BEGIN
    SELECT closed_before, backfilled_from, timezone_name, (retained_from AT TIME ZONE bucket_timezone)::date, building_until
    INTO state_closed_before, state_backfilled_from, state_timezone, state_retained_date, state_building_until
    FROM usage_key_model_daily_state
    WHERE id = 1
    FOR UPDATE;

    IF NOT FOUND THEN
        RETURN;
    END IF;

    -- backfilled_from 还停在建表默认值：这张表从没被回填过，交给 BackfillAll。
    IF state_backfilled_from = DATE '9999-12-31' THEN
        RETURN;
    END IF;

    IF state_timezone = bucket_timezone AND state_closed_before = target_date THEN
        UPDATE usage_key_model_daily_state
        SET building_until = NULL, build_dirty_from = NULL, updated_at = NOW()
        WHERE id = 1 AND building_until IS NOT NULL;
        RETURN;
    END IF;

    rebuild_start := state_closed_before;
    IF state_timezone <> bucket_timezone OR state_closed_before <= state_retained_date THEN
        rebuild_start := state_retained_date;
    END IF;
    IF rebuild_start < state_backfilled_from THEN
        rebuild_start := state_backfilled_from;
    END IF;
    IF rebuild_start > target_date THEN
        rebuild_start := target_date;
    END IF;

    UPDATE usage_key_model_daily_state
    SET building_until = target_date,
        build_dirty_from = NULL,
        invalidation_epoch = usage_key_model_daily_state.invalidation_epoch + 1,
        updated_at = NOW()
    WHERE id = 1
    RETURNING usage_key_model_daily_state.invalidation_epoch INTO next_epoch;

    start_date := rebuild_start;
    invalidation_epoch := next_epoch;
    RETURN NEXT;
END;
$$;

-- 全量回填的登记：与 Sync 的登记共用同一套单槽字段，但多做一件关键的事 ——
-- **先把 closed_before 退到重建下界**。
--
-- 回填是「先删旧桶、再逐块写入、逐块提交」。旧实现只登记 building_until，
-- closed_before 一直停在回填前的高位，于是从删完旧桶到写完最后一块之间，读侧
-- 仍然认为这一段可信：
--
--   回填前                 8.75 / 8.75
--   写完第一块、下一块未跑  7.5 / 8.75，且 model_stats 少 yesterday
--   全部跑完               8.75 / 8.75
--
-- 把 closed_before 退到 floor_date 之后，整段在回填期间不可信，读侧回落 raw
-- （慢但正确）；最后用一次发布推回去。中断后重跑同理：水位已经在地板上，重新
-- 推到正确位置即可，不需要额外恢复逻辑。
CREATE FUNCTION register_key_usage_daily_rollup_backfill(floor_date DATE, target_date DATE)
RETURNS TABLE (invalidation_epoch BIGINT)
LANGUAGE plpgsql
AS $$
DECLARE
    next_epoch BIGINT;
BEGIN
    UPDATE usage_key_daily_state
    SET closed_before = LEAST(closed_before, floor_date),
        building_until = target_date,
        build_dirty_from = NULL,
        invalidation_epoch = usage_key_daily_state.invalidation_epoch + 1,
        updated_at = NOW()
    WHERE id = 1
    RETURNING usage_key_daily_state.invalidation_epoch INTO next_epoch;

    IF NOT FOUND THEN
        RETURN;
    END IF;

    invalidation_epoch := next_epoch;
    RETURN NEXT;
END;
$$;

CREATE FUNCTION register_key_usage_model_daily_rollup_backfill(floor_date DATE, target_date DATE)
RETURNS TABLE (invalidation_epoch BIGINT)
LANGUAGE plpgsql
AS $$
DECLARE
    next_epoch BIGINT;
BEGIN
    UPDATE usage_key_model_daily_state
    SET closed_before = LEAST(closed_before, floor_date),
        building_until = target_date,
        build_dirty_from = NULL,
        invalidation_epoch = usage_key_model_daily_state.invalidation_epoch + 1,
        updated_at = NOW()
    WHERE id = 1
    RETURNING usage_key_model_daily_state.invalidation_epoch INTO next_epoch;

    IF NOT FOUND THEN
        RETURN;
    END IF;

    invalidation_epoch := next_epoch;
    RETURN NEXT;
END;
$$;
