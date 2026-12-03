package repository

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
)

// keyUsageDay 是 service.UsageKeyDailyPoint 的日期字段：汇总表的 day 是 DATE，
// 扫描出来是 time.Time（UTC 零点）。放在这里而不是 service 包，是因为 service
// 层不需要关心 SQL 的 DATE 表示。

// 读侧：已发布的日走 usage_key_daily，其余部分走 usage_logs。
//
// 「其余部分」不是「今天」这么简单，而是**任何还没发布的日**：水位会被源表变更
// 退回（迁移 929 的触发器），保留期也会把可读下界往前推。所以切点是两个动态值：
//
//	[retained_from 所在日, closed_before)  -> 汇总表
//	[start, end) 的其余部分                -> usage_logs 现算
//
// 两段的端点全部作为**查询参数**传进 SQL，不在 SQL 里由子查询现算：现算出来的
// created_at 下界对 planner 是运行期值，既进不了 index cond 也估不准选择性。
// 同类问题在 usage_group_daily_rollups 上实测过（全表扫 48.7s vs 参数化 34ms）。

// keyDailyRollupState 是 usage_key_daily_state 的一次快照，外加判定结果。
type keyDailyRollupState struct {
	// valid 表示这张汇总表当前可以被读侧信任。
	valid bool
	// closedBefore 是已发布自然日的右开边界（本地日期文本）。
	closedBefore string
	// retainedDate 是可读自然日的左闭边界（本地日期文本）。
	// 早于它的日桶对应的 usage_logs 已被保留期清理删除，不能再读。
	retainedDate string
	timezoneName string
	// watermarkAheadOfToday 表示水位落在「今天」之后。
	//
	// 这是异常状态（回填把水位推过了今天）。对按窗口读的 DailyPoints /
	// TotalsForKeys 必须回落：水位超前会让「今天」这一段被当成已发布的最终日，
	// 返回不完整的日桶。但对 LifetimeTotals 无害 —— 它统计的是「截至 now 的全部
	// 行」，水位超前只是说明今天也被标成 final，求和结果仍然等于 raw。所以由
	// 调用方按需决定，而不是在这里一刀切判无效。
	watermarkAheadOfToday bool
}

// readState 读水位。时区不一致、水位在未来、时区名解析不出来，一律按「无效」
// 处理：宁可全量重算，也不能把两份不同日历口径的日桶混在一起。
func (r *usageKeyDailyRollupRepository) readState(ctx context.Context, timezoneName, todayDate string) (keyDailyRollupState, error) {
	var rowCount int
	var closedBefore, retainedDate sql.NullString
	var stateTimezone sql.NullString
	var enabled sql.NullBool
	if err := scanSingleRow(ctx, r.sql, `
		SELECT COUNT(*), MAX(closed_before)::text, MAX(timezone_name), BOOL_AND(enabled),
		       MAX((retained_from AT TIME ZONE $1::text)::date::text)
		FROM usage_key_daily_state
		WHERE id = 1
	`, []any{timezoneName}, &rowCount, &closedBefore, &stateTimezone, &enabled, &retainedDate); err != nil {
		return keyDailyRollupState{}, fmt.Errorf("读取键日汇总水位: %w", err)
	}
	invalid := keyDailyRollupState{timezoneName: timezoneName, retainedDate: "1970-01-01"}
	if !enabled.Valid || !enabled.Bool {
		return invalid, nil
	}
	if rowCount != 1 || !closedBefore.Valid || !stateTimezone.Valid ||
		stateTimezone.String != timezoneName {
		return invalid, nil
	}
	state := keyDailyRollupState{
		valid:        true,
		closedBefore: closedBefore.String,
		retainedDate: "1970-01-01",
		timezoneName: timezoneName,
	}
	if retainedDate.Valid && retainedDate.String != "" {
		// 日期已在 SQL 侧按服务端时区截断，两边口径一致。
		state.retainedDate = retainedDate.String
	}
	// 水位落在今天之后是异常状态（回填把水位推过了今天）。按窗口读的路径必须
	// 回落（见 rollupWindow），否则「今天」会被当成已发布的最终日返回，缺掉
	// 日界之后新写入的行。累计段不受影响：它统计截至 now 的全部行，水位超前
	// 只说明今天也被标成 final，求和结果仍与 raw 一致。
	state.watermarkAheadOfToday = closedBefore.String > todayDate
	if _, err := service.ParseGroupUsageDate(state.closedBefore); err != nil {
		return invalid, nil //nolint:nilerr // 与上面的 valid 判定同语义，均降级为回落
	}
	return state, nil
}

// rollupStateUsable 判断汇总表当前能否被信任（整表级）。
//
// 四种情况一律不可用，读侧必须回落原路径：
//   - 表或 state 行不存在（迁移刚跑完、还没 backfill）
//   - enabled = false（运维手动关闭）
//   - 记录的时区口径与当前配置不一致（历史行是另一个日历，混读会算错钱）
//   - 表里一行汇总都没有（还没回填）
func (r *usageKeyDailyRollupRepository) rollupStateUsable(ctx context.Context, timezoneName string) (bool, error) {
	var rowCount int
	var enabled sql.NullBool
	var stateTimezone sql.NullString
	var hasRows bool
	if err := scanSingleRow(ctx, r.sql, `
		SELECT COUNT(*), MAX(s.enabled::int) = 1, MAX(s.timezone_name),
		       EXISTS(SELECT 1 FROM usage_key_daily)
		FROM usage_key_daily_state s
		WHERE s.id = 1
	`, nil, &rowCount, &enabled, &stateTimezone, &hasRows); err != nil {
		return false, err
	}
	if rowCount != 1 || !enabled.Valid || !enabled.Bool || !hasRows {
		return false, nil
	}
	if !stateTimezone.Valid || stateTimezone.String != timezoneName {
		return false, nil
	}
	return true, nil
}

// RollupUsable 报告汇总表是否可服务读请求。
func (r *usageKeyDailyRollupRepository) RollupUsable(ctx context.Context) (bool, error) {
	if r == nil || r.sql == nil {
		return false, nil
	}
	return r.rollupStateUsable(ctx, service.GroupUsageTimezoneName())
}

// DailyPoints 返回某 key 在 [startDay, endDay) 内的按日汇总。
//
// 返回的每一天都等于直接扫 usage_logs 同一天的分组结果：已发布的日来自汇总表，
// 未发布的那部分（今天、被失效退回的日、保留期边界）由 usage_logs 现算。
func (r *usageKeyDailyRollupRepository) DailyPoints(
	ctx context.Context, apiKeyID int64, start, end time.Time, now time.Time,
) ([]service.UsageKeyDailyPoint, error) {
	if r == nil || r.sql == nil || apiKeyID <= 0 || !end.After(start) {
		return nil, nil
	}
	timezoneName := service.GroupUsageTimezoneName()
	// 水位与日桶由同一条语句读取（见 keyDailyPointsSQL 的说明），$5 是「今天」，
	// 只用于「水位超前」的无效判定，与原来 readState 的 todayDate 判据一致。
	todayDate := service.GroupUsageDate(service.GroupUsageTodayStart(now))

	rows, err := r.sql.QueryContext(ctx, keyDailyPointsSQL,
		apiKeyID, start, end, timezoneName, todayDate)
	if err != nil {
		return nil, fmt.Errorf("读取键日汇总: %w", err)
	}
	defer func() { _ = rows.Close() }()

	points := make([]service.UsageKeyDailyPoint, 0, 32)
	for rows.Next() {
		var p service.UsageKeyDailyPoint
		p.APIKeyID = apiKeyID
		if err := rows.Scan(
			&p.Day, &p.Requests,
			&p.InputTokens, &p.OutputTokens,
			&p.CacheCreationTokens, &p.CacheReadTokens,
			&p.TotalCost, &p.ActualCost,
			&p.DurationSum, &p.DurationCount, &p.DurationNonNullCount,
		); err != nil {
			return nil, err
		}
		points = append(points, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return points, nil
}

// keyDailyPointsSQL 把「已发布日」「未发布的两侧」拼成一个按日序列。
//
// 参数：$1 api_key_id, $2 窗口起点, $3 窗口终点, $4 时区名。
//
// **水位与日桶必须在同一条语句里读。** 分两条 SQL 时，两语句之间可能插进一次
// BackfillAll 的「退水位 + 删桶 + 写第一块」，在途请求就会拿着旧的高水位去读
// 正在重建的桶（复审反例：在途累计 7.5 / 原查询 8.75，yesterday 整项消失）。
// 一条语句在 READ COMMITTED 下就是一个快照，这个类别从根上消失。
//
// 边界在 segment CTE 里算，与原先 Go 侧 rollupWindow 逐字对应：
//
//	lo = GREATEST(start_day, LEAST(retained_day, hi))，hi < lo 或不可用时为 NULL
//	hi = LEAST(closed_before, 覆盖 end 的那一日次日)，不可用时为 NULL
//
// 三段互不重叠、并集恰好是 [start, end)：
//
//	raw_head [+2, lo)       —— 汇总表左边界之前（保留期边界、或窗口起点本身）
//	rollup   [lo, hi)
//	raw_tail [hi, +3)       —— 未发布的日（今天、以及被失效退回的日子）
//
// 不可用时 lo/hi 都是 NULL，COALESCE 让 raw_head 取空区间、raw_tail 覆盖整窗，
// 等价于原来的 raw_all 分支。因此不需要布尔开关，也就不会出现「两套分支都留在
// 计划里」的代价膨胀（本地实测：布尔分叉让 DailyPoints 计划代价从 5,066 涨到
// 45,367，planner 由 HashAggregate 退成 Sort+GroupAggregate）。
//
// 端点用 COALESCE((SELECT ..), $2/$3) 兜底而不是 CASE：CASE 会让 planner
// 放弃 index cond，而 NULL 兜底在两个分支上都是确定值。
const keyDailyPointsSQL = `
WITH snapshot AS (
    SELECT COUNT(*) = 1
           AND COALESCE(BOOL_AND(enabled), FALSE)
           AND COALESCE(MAX(timezone_name) = $4::text, FALSE)
           AND COALESCE(MAX(closed_before) IS NOT NULL, FALSE)
           AND COALESCE(MAX(closed_before) <= $5::date, FALSE) AS usable,
           MAX(closed_before) AS closed_before,
           COALESCE(MAX((retained_from AT TIME ZONE $4::text)::date), DATE '1970-01-01') AS retained_day
    FROM usage_key_daily_state
    WHERE id = 1
),
bounds AS (
    SELECT usable,
           ($2 AT TIME ZONE $4::text)::date AS start_day,
           ($3 AT TIME ZONE $4::text)::date
             + CASE WHEN ($3 AT TIME ZONE $4::text)::time = TIME '00:00:00' THEN 0 ELSE 1 END AS end_ceil_day,
           retained_day,
           closed_before
    FROM snapshot
),
segment AS (
    SELECT CASE WHEN hi IS NOT NULL AND GREATEST(start_day, LEAST(retained_day, hi)) < hi
                THEN GREATEST(start_day, LEAST(retained_day, hi)) END AS lo,
           CASE WHEN hi IS NOT NULL AND GREATEST(start_day, LEAST(retained_day, hi)) < hi
                THEN hi END AS hi
    FROM (SELECT start_day, retained_day,
                 CASE WHEN usable AND closed_before IS NOT NULL
                      THEN LEAST(closed_before, end_ceil_day) END AS hi
          FROM bounds) b
),
rollup_part AS (
    SELECT day, requests, input_tokens, output_tokens,
           cache_creation_tokens, cache_read_tokens,
           total_cost, actual_cost, duration_sum, duration_count,
           duration_non_null_count
    FROM usage_key_daily
    WHERE api_key_id = $1
      AND day >= COALESCE((SELECT lo FROM segment), DATE '-infinity')
      AND day <  COALESCE((SELECT hi FROM segment), DATE '-infinity')
),
raw_head AS (
    SELECT (ul.created_at AT TIME ZONE $4::text)::date AS day,
           COUNT(*) AS requests,
           COALESCE(SUM(ul.input_tokens), 0) AS input_tokens,
           COALESCE(SUM(ul.output_tokens), 0) AS output_tokens,
           COALESCE(SUM(ul.cache_creation_tokens), 0) AS cache_creation_tokens,
           COALESCE(SUM(ul.cache_read_tokens), 0) AS cache_read_tokens,
           COALESCE(SUM(ul.total_cost), 0) AS total_cost,
           COALESCE(SUM(ul.actual_cost), 0) AS actual_cost,
           COALESCE(SUM(COALESCE(ul.duration_ms, 0)), 0) AS duration_sum,
           COUNT(*) AS duration_count,
           COUNT(ul.duration_ms) AS duration_non_null_count
    FROM usage_logs ul
    WHERE ul.api_key_id = $1
      AND ul.created_at >= $2
      AND ul.created_at <  COALESCE((SELECT lo FROM segment)::timestamp AT TIME ZONE $4::text, $2)
    GROUP BY 1
),
raw_tail AS (
    SELECT (ul.created_at AT TIME ZONE $4::text)::date AS day,
           COUNT(*) AS requests,
           COALESCE(SUM(ul.input_tokens), 0) AS input_tokens,
           COALESCE(SUM(ul.output_tokens), 0) AS output_tokens,
           COALESCE(SUM(ul.cache_creation_tokens), 0) AS cache_creation_tokens,
           COALESCE(SUM(ul.cache_read_tokens), 0) AS cache_read_tokens,
           COALESCE(SUM(ul.total_cost), 0) AS total_cost,
           COALESCE(SUM(ul.actual_cost), 0) AS actual_cost,
           COALESCE(SUM(COALESCE(ul.duration_ms, 0)), 0) AS duration_sum,
           COUNT(*) AS duration_count,
           COUNT(ul.duration_ms) AS duration_non_null_count
    FROM usage_logs ul
    WHERE ul.api_key_id = $1
      AND ul.created_at >= COALESCE((SELECT hi FROM segment)::timestamp AT TIME ZONE $4::text, $2)
      AND ul.created_at <  $3
    GROUP BY 1
)
SELECT day, SUM(requests), SUM(input_tokens), SUM(output_tokens),
       SUM(cache_creation_tokens), SUM(cache_read_tokens),
       SUM(total_cost), SUM(actual_cost), SUM(duration_sum), SUM(duration_count),
       SUM(duration_non_null_count)
FROM (
    SELECT * FROM rollup_part
    UNION ALL SELECT * FROM raw_head
    UNION ALL SELECT * FROM raw_tail
) merged
GROUP BY day
ORDER BY day
`

// TotalsForKeys 返回一批 key 在 [startDay, endDay) 的合计。
//
// 未发布的日永远由 usage_logs 现算，所以调用方不需要区分窗口是否包含今天。
func (r *usageKeyDailyRollupRepository) TotalsForKeys(
	ctx context.Context, apiKeyIDs []int64, start, end time.Time, now time.Time,
) (map[int64]service.UsageKeyDailyPoint, error) {
	out := make(map[int64]service.UsageKeyDailyPoint, len(apiKeyIDs))
	if r == nil || r.sql == nil || len(apiKeyIDs) == 0 || !end.After(start) {
		return out, nil
	}
	timezoneName := service.GroupUsageTimezoneName()
	// 水位与日桶由同一条语句读取（见 keyDailyPointsSQL 的说明）。
	todayDate := service.GroupUsageDate(service.GroupUsageTodayStart(now))

	rows, err := r.sql.QueryContext(ctx, keyDailyTotalsSQL,
		pq.Array(apiKeyIDs), start, end, timezoneName, todayDate)
	if err != nil {
		return nil, fmt.Errorf("读取键日汇总合计: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var id int64
		var p service.UsageKeyDailyPoint
		if err := rows.Scan(
			&id, &p.Requests,
			&p.InputTokens, &p.OutputTokens,
			&p.CacheCreationTokens, &p.CacheReadTokens,
			&p.TotalCost, &p.ActualCost,
			&p.DurationSum, &p.DurationCount, &p.DurationNonNullCount,
		); err != nil {
			return nil, err
		}
		p.APIKeyID = id
		out[id] = p
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// keyDailyTotalsSQL 把汇总表分片与两侧 raw 分片合计成一批 key 的汇总。
//
// 参数与 keyDailyPointsSQL 相同（$1 是 id 数组），水位与日桶同样由这一条语句
// 读取，理由见 keyDailyPointsSQL 的说明。
const keyDailyTotalsSQL = `
WITH snapshot AS (
    SELECT COUNT(*) = 1
           AND COALESCE(BOOL_AND(enabled), FALSE)
           AND COALESCE(MAX(timezone_name) = $4::text, FALSE)
           AND COALESCE(MAX(closed_before) IS NOT NULL, FALSE)
           AND COALESCE(MAX(closed_before) <= $5::date, FALSE) AS usable,
           MAX(closed_before) AS closed_before,
           COALESCE(MAX((retained_from AT TIME ZONE $4::text)::date), DATE '1970-01-01') AS retained_day
    FROM usage_key_daily_state
    WHERE id = 1
),
bounds AS (
    SELECT usable,
           ($2 AT TIME ZONE $4::text)::date AS start_day,
           ($3 AT TIME ZONE $4::text)::date
             + CASE WHEN ($3 AT TIME ZONE $4::text)::time = TIME '00:00:00' THEN 0 ELSE 1 END AS end_ceil_day,
           retained_day,
           closed_before
    FROM snapshot
),
segment AS (
    SELECT CASE WHEN hi IS NOT NULL AND GREATEST(start_day, LEAST(retained_day, hi)) < hi
                THEN GREATEST(start_day, LEAST(retained_day, hi)) END AS lo,
           CASE WHEN hi IS NOT NULL AND GREATEST(start_day, LEAST(retained_day, hi)) < hi
                THEN hi END AS hi
    FROM (SELECT start_day, retained_day,
                 CASE WHEN usable AND closed_before IS NOT NULL
                      THEN LEAST(closed_before, end_ceil_day) END AS hi
          FROM bounds) b
),
rollup_part AS (
    SELECT api_key_id, requests, input_tokens, output_tokens,
           cache_creation_tokens, cache_read_tokens,
           total_cost, actual_cost, duration_sum, duration_count,
           duration_non_null_count
    FROM usage_key_daily
    WHERE api_key_id = ANY($1)
      AND day >= COALESCE((SELECT lo FROM segment), DATE '-infinity')
      AND day <  COALESCE((SELECT hi FROM segment), DATE '-infinity')
),
raw_head AS (
    SELECT ul.api_key_id,
           COUNT(*) AS requests,
           COALESCE(SUM(ul.input_tokens), 0) AS input_tokens,
           COALESCE(SUM(ul.output_tokens), 0) AS output_tokens,
           COALESCE(SUM(ul.cache_creation_tokens), 0) AS cache_creation_tokens,
           COALESCE(SUM(ul.cache_read_tokens), 0) AS cache_read_tokens,
           COALESCE(SUM(ul.total_cost), 0) AS total_cost,
           COALESCE(SUM(ul.actual_cost), 0) AS actual_cost,
           COALESCE(SUM(COALESCE(ul.duration_ms, 0)), 0) AS duration_sum,
           COUNT(*) AS duration_count,
           COUNT(ul.duration_ms) AS duration_non_null_count
    FROM usage_logs ul
    WHERE ul.api_key_id = ANY($1)
      AND ul.created_at >= $2
      AND ul.created_at <  COALESCE((SELECT lo FROM segment)::timestamp AT TIME ZONE $4::text, $2)
    GROUP BY ul.api_key_id
),
raw_tail AS (
    SELECT ul.api_key_id,
           COUNT(*) AS requests,
           COALESCE(SUM(ul.input_tokens), 0) AS input_tokens,
           COALESCE(SUM(ul.output_tokens), 0) AS output_tokens,
           COALESCE(SUM(ul.cache_creation_tokens), 0) AS cache_creation_tokens,
           COALESCE(SUM(ul.cache_read_tokens), 0) AS cache_read_tokens,
           COALESCE(SUM(ul.total_cost), 0) AS total_cost,
           COALESCE(SUM(ul.actual_cost), 0) AS actual_cost,
           COALESCE(SUM(COALESCE(ul.duration_ms, 0)), 0) AS duration_sum,
           COUNT(*) AS duration_count,
           COUNT(ul.duration_ms) AS duration_non_null_count
    FROM usage_logs ul
    WHERE ul.api_key_id = ANY($1)
      AND ul.created_at >= COALESCE((SELECT hi FROM segment)::timestamp AT TIME ZONE $4::text, $2)
      AND ul.created_at <  $3
    GROUP BY ul.api_key_id
)
SELECT api_key_id, SUM(requests), SUM(input_tokens), SUM(output_tokens),
       SUM(cache_creation_tokens), SUM(cache_read_tokens),
       SUM(total_cost), SUM(actual_cost), SUM(duration_sum), SUM(duration_count),
       SUM(duration_non_null_count)
FROM (
    SELECT * FROM rollup_part
    UNION ALL SELECT * FROM raw_head
    UNION ALL SELECT * FROM raw_tail
) merged
GROUP BY api_key_id
`

// keyLifetimeTotalsSQL 回答某 key 的「全历史累计」。
//
// 语义必须与 usage_log_repo_dashboard.go 的 totalStatsQuery 逐字段一致：
//
//	COUNT(*)                                  -> requests
//	COALESCE(SUM(input_tokens), 0)            -> input_tokens
//	... 四个 token 列、total_cost、actual_cost
//	COALESCE(AVG(duration_ms), 0)             -> duration_sum / duration_non_null_count
//
// AVG 的分母是 COUNT(duration_ms)，不是 COUNT(*)：duration_ms 可为 NULL，
// 用 COUNT(*) 当分母会把 NULL 行按 0 计入，均值偏小；而一整段全是 NULL 时
// AVG 返回 NULL，原查询用 COALESCE(...,0) 折成 0 —— 所以 count = 0 时答案是 0，
// 不是「回答不了」。判定「回答不了」靠 duration_counts_computed。
//
// **水位与日桶必须在同一条语句里读**。usage_key_daily_state 与 usage_key_daily
// 分属两条 SQL 时，两语句之间可能插进一次 BackfillAll 的「退水位 + 删桶 + 写第一
// 块」，于是请求拿着旧的高水位去读正在重建的桶，累计从 8.75 掉到 7.5。一条语句
// 在 READ COMMITTED 下就是一个快照，这个类别从根上消失，不依赖任何写者自觉。
//
// 参数：$1 api_key_id, $2 now（统计上界）, $3 时区名。
//
// 边界全部在 SQL 的 bounds CTE 里算，口径与原先 Go 侧逐字对应：
//
//	rollup_to = 可用时 LEAST(closed_before, 覆盖 end 的那一日次日)，否则 '-infinity'
//	retained  = 可用时 retained_from 的本地日，否则 1970-01-01
//
// 水位超前（closed_before > 今天）对累计段无害，所以不判无效 —— 这与原实现一致：
// 上界被 end_ceil_day 封顶，今天用整日桶回答，求和结果仍等于 raw（见
// TestKeyUsageDailyRollupWatermarkAheadOfToday）。
//
// 不可用时 rollup_to 塌到 '-infinity'：rollup 段取空区间，raw_tail 的
// `created_at >= '-infinity'` 自然覆盖全历史。所以不需要 raw_all 分支，也就不
// 存在「$6::boolean 两套分支都留在计划里」导致的代价膨胀（本地 8.96M 行实测：
// 保留布尔分叉时计划代价 2,109,739 触发 JIT，同一条语句 12 ms 变 630 ms）。
const keyLifetimeTotalsSQL = `
WITH snapshot AS (
    SELECT COUNT(*) = 1
           AND COALESCE(BOOL_AND(enabled), FALSE)
           AND COALESCE(MAX(timezone_name) = $3::text, FALSE)
           AND COALESCE(MAX(closed_before) IS NOT NULL, FALSE) AS usable,
           MAX(closed_before) AS closed_before,
           COALESCE(MAX((retained_from AT TIME ZONE $3::text)::date), DATE '1970-01-01') AS retained_day
    FROM usage_key_daily_state
    WHERE id = 1
),
bounds AS (
    SELECT CASE WHEN usable
                THEN LEAST(closed_before,
                           ($2 AT TIME ZONE $3::text)::date
                           + CASE WHEN ($2 AT TIME ZONE $3::text)::time = TIME '00:00:00' THEN 0 ELSE 1 END)
                ELSE DATE '-infinity' END AS rollup_to,
           CASE WHEN usable THEN retained_day ELSE DATE '1970-01-01' END AS retained_day,
           usable
    FROM snapshot
),
rollup_part AS (
    SELECT SUM(requests) AS requests,
           SUM(input_tokens) AS input_tokens,
           SUM(output_tokens) AS output_tokens,
           SUM(cache_creation_tokens) AS cache_creation_tokens,
           SUM(cache_read_tokens) AS cache_read_tokens,
           SUM(total_cost) AS total_cost,
           SUM(actual_cost) AS actual_cost,
           SUM(duration_sum) AS duration_sum,
           SUM(duration_count) AS duration_count,
           SUM(duration_non_null_count) AS duration_non_null_count,
           MIN(day)::text AS min_bucket_day,
           -- 927 之前写入的日桶计数器从未写过：不能当成「全 NULL，答案是 0」。
           COALESCE(SUM(CASE WHEN duration_counts_computed THEN 0 ELSE 1 END), 0) AS uncomputed_days
    FROM usage_key_daily
    WHERE api_key_id = $1
      AND day >= LEAST((SELECT retained_day FROM bounds), (SELECT rollup_to FROM bounds))
      AND day <  (SELECT rollup_to FROM bounds)
),
raw_tail AS (
    SELECT COUNT(*) AS requests,
           COALESCE(SUM(ul.input_tokens), 0) AS input_tokens,
           COALESCE(SUM(ul.output_tokens), 0) AS output_tokens,
           COALESCE(SUM(ul.cache_creation_tokens), 0) AS cache_creation_tokens,
           COALESCE(SUM(ul.cache_read_tokens), 0) AS cache_read_tokens,
           COALESCE(SUM(ul.total_cost), 0) AS total_cost,
           COALESCE(SUM(ul.actual_cost), 0) AS actual_cost,
           COALESCE(SUM(COALESCE(ul.duration_ms, 0)), 0) AS duration_sum,
           COUNT(*) AS duration_count,
           COUNT(ul.duration_ms) AS duration_non_null_count,
           NULL::text AS min_bucket_day,
           0::bigint AS uncomputed_days
    FROM usage_logs ul
    WHERE ul.api_key_id = $1
      AND ul.created_at >= ((SELECT rollup_to FROM bounds)::timestamp AT TIME ZONE $3::text)
      AND ul.created_at <  $2
)
SELECT SUM(requests), SUM(input_tokens), SUM(output_tokens),
       SUM(cache_creation_tokens), SUM(cache_read_tokens),
       SUM(total_cost), SUM(actual_cost),
       SUM(duration_sum), SUM(duration_count), SUM(duration_non_null_count),
       COALESCE(SUM(uncomputed_days), 0),
       MIN(min_bucket_day),
       (SELECT usable FROM bounds),
       (SELECT rollup_to FROM bounds)::text,
       (SELECT retained_day FROM bounds)::text,
       (SELECT (MIN(created_at) AT TIME ZONE $3::text)::date::text
          FROM usage_logs WHERE api_key_id = $1)
FROM (
    SELECT * FROM rollup_part
    UNION ALL SELECT * FROM raw_tail
) merged
`

// LifetimeTotals 返回某 key 的累计值，语义与 GetAPIKeyDashboardStats 的 total 段
// 逐字段一致。第二个返回值 false 表示「汇总表回答不了」，调用方必须回落原始
// 全历史聚合，绝不能拿部分结果凑数。
//
// 四个必须返回 false 的条件：
//   - state 行不可用（未启用 / 时区口径不符 / state 行缺失）
//   - 汇总表没有覆盖到 key 的最早一条记录（例如该 key 有比 backfill 上界更早的
//     行，或 backfill 只做了后半段）——此时 rollup 分支会漏算历史
//   - usage_logs 里还有比 retained_from 更早的行 —— 那些行不在任何可读日桶里，
//     rollup 段落不到、raw 段也不覆盖，累计会偏小
//   - 窗口内有日桶的 duration_counts_computed 还是 false（927 之前写入的行），
//     均值无法精确回答
//
// 注意「覆盖到最早一条」不能只靠 closed_before：closed_before 只说明「已发布到
// 哪一天」，不说明「发布是从哪一天开始的」。所以这里显式比较**可读窗口内**汇总表
// 的最早日与 usage_logs 的最早日。
//
// 水位（usage_key_daily_state）与日桶（usage_key_daily）在同一条 SQL 里读，
// 由 SQL 返回 usable / rollup_to / retained_day 三个判定值。这样「读水位」与
// 「按水位切区间读桶」永远是同一个 MVCC 快照：BackfillAll 在两语句之间退水位、
// 删桶、写第一块时，在途请求不会读到「旧水位 + 新桶」的半成品。
func (r *usageKeyDailyRollupRepository) LifetimeTotals(
	ctx context.Context, apiKeyID int64, end, now time.Time,
) (service.UsageKeyDailyPoint, bool, error) {
	var out service.UsageKeyDailyPoint
	if r == nil || r.sql == nil || apiKeyID <= 0 {
		return out, false, nil
	}
	timezoneName := service.GroupUsageTimezoneName()

	// 不可信时（enabled=false / 时区口径不符 / state 行缺失）一律回落。这条
	// 检查是回滚承诺的落点：运维把 enabled 置 false 就该立刻退回原查询。
	// usable 由同一条语句里的 snapshot CTE 给出，与日桶同快照。
	var minBucketDay, minLogDay, rollupToText, retainedDayText sql.NullString
	var usable bool
	var uncomputedDays int64
	if err := scanSingleRow(ctx, r.sql, keyLifetimeTotalsSQL,
		[]any{apiKeyID, end, timezoneName},
		&out.Requests, &out.InputTokens, &out.OutputTokens,
		&out.CacheCreationTokens, &out.CacheReadTokens,
		&out.TotalCost, &out.ActualCost,
		&out.DurationSum, &out.DurationCount, &out.DurationNonNullCount,
		&uncomputedDays, &minBucketDay,
		&usable, &rollupToText, &retainedDayText,
		&minLogDay,
	); err != nil {
		return out, false, fmt.Errorf("读取 key 累计汇总: %w", err)
	}
	out.APIKeyID = apiKeyID
	if !usable {
		return out, false, nil
	}

	// rollup_to 是我们的右开边界：关闭日界之后的行由 raw 现算，两边不重叠。
	rollupEndDate := rollupToText.String
	retainedDate := retainedDayText.String

	if !minLogDay.Valid {
		// 该 key 在 usage_logs 里一条记录都没有。
		//
		// 这里必须是全 0，不能把 rollup_part 求和的结果当答案：源表为空的唯一
		// 正确累计是 0（原查询 COALESCE(...,0) 也是 0）。汇总表里若还留着日桶，
		// 那是「源行已被清理、日桶还没作废」的中间态 —— 读侧把它算进去就等于
		// 复活已删除的历史费用（复审反例：按行删光 usage_logs 后回填返回成功，
		// 快路径继续返回费用 2.5，原查询是 0）。
		//
		// 重建路径已经在空源分支上先删桶再发布，这是最后一道防线：即使回填
		// 再出错，也不该让读者看到不存在的费用。
		out = service.UsageKeyDailyPoint{APIKeyID: apiKeyID}
		return out, true, nil
	}
	if minLogDay.String < retainedDate {
		// raw 里还有早于可读下界的行：rollup 段与 raw 段都不覆盖它们，累计会偏小。
		return out, false, nil
	}
	if minLogDay.String < rollupEndDate {
		// 最早一条记录落在汇总表负责的那一段里，此时汇总表必须从同一天开始有日桶，
		// 否则 rollup 段静默漏算历史。两边都是 SQL 侧按同一时区截断出来的
		// YYYY-MM-DD 文本，直接比字符串即可，不需要 Go 侧再构造日界。
		if !minBucketDay.Valid || minBucketDay.String != minLogDay.String {
			return out, false, nil
		}
	}
	if uncomputedDays > 0 {
		// 窗口内有日桶的 duration 计数器还停在 927 的默认值：分子含这些天的时长，
		// 分母却是 0，均值会偏小。不能只看总量非零就放行 —— 今天那一段总是非零，
		// 会把历史日桶的 0 掩盖掉。
		return out, false, nil
	}
	return out, true, nil
}

var _ service.UsageKeyDailyRollupRepository = (*usageKeyDailyRollupRepository)(nil)
