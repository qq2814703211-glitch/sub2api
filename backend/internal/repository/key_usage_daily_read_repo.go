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
}

// readState 读水位。时区不一致、时区名解析不出来，一律按「无效」处理：
// 宁可全量重算，也不能把两份不同日历口径的日桶混在一起。
//
// 水位落在「今天」之后（回填把水位推过头）**不再**在这里判无效：读侧的四条判据
// 里已经把它封顶在「今天」，写侧的 Sync 也把目标日夹在今天。判无效只会让快路径
// 永久关闭，而不会换来正确性。
// resolveRequestTimezone 把可选的请求时区收成单个名字。
//
// 不传、传空、或传了空串都等价于「请求时区 == 服务端配置时区」—— 服务端内部
// 调用（批量统计、后台聚合）本来就没有请求时区，让它们显式传一遍全局配置只会
// 制造「传的是哪个值」的歧义。名字相等是刻意的保守判据：Asia/Shanghai 与
// Etc/GMT+8 当前偏移相同也不是同一套规则（历史偏移、DST 都不同），不认。
func resolveRequestTimezone(values []string, fallback string) string {
	if len(values) == 0 || values[0] == "" {
		return fallback
	}
	return values[0]
}

func (r *usageKeyDailyRollupRepository) readState(ctx context.Context, timezoneName string) (keyDailyRollupState, error) {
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
//
// 它只比 state.timezone_name 与**读节点分日时区**，因为这一层没有请求上下文。
// 所以它不是「桶能否参与」的充分条件：真正的判据在取桶的同一条 SQL 里
// （snapshot.usable 同时比 $4 读节点分日时区与 $6 请求时区，见 keyDailyPointsSQL）。
// 两条语句之间 state 可能被另一个时区的节点改写并发布 —— 前置探测挡不住那一刻，
// 同语句快照才挡得住。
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
//
// timezoneName 是**本次请求**的分日口径（由 handler 的 timezone 参数解析而来，
// 空/非法时回退到服务端配置时区）。桶按桶时区存自然日，所以只有请求时区名与桶
// 时区名完全相同时桶才可能参与；否则整窗按桶时区从 usage_logs 现算 —— 用桶时区
// 而不是请求时区，是因为原查询（GetUsageTrendWithFilters）的分日靠数据库会话
// TimeZone（= DSN 里配置的服务端时区 = 桶时区），快路径的两侧 raw 段必须与它
// 逐日对齐，否则异时区请求的下日界会与慢路径错开一天。
//
// 此前这里直接读 service.GroupUsageTimezoneName() 当请求时区用，于是带 timezone
// 参数的请求既没按请求时区判定来源，也没回落 raw（复审反例：UTC 日桶被异时区
// 请求读到 71 次，原查询 1 次）。
func (r *usageKeyDailyRollupRepository) DailyPoints(
	ctx context.Context, apiKeyID int64, start, end time.Time, now time.Time, requestTimezone ...string,
) ([]service.UsageKeyDailyPoint, error) {
	if r == nil || r.sql == nil || apiKeyID <= 0 || !end.After(start) {
		return nil, nil
	}
	// $4 桶时区（负责所有分日换算）与 $6 请求时区（只参与 usable 判据）是两个
	// 不同的值，绝不合并：合并就是上一轮的缺陷形态。
	bucketTimezone := service.GroupUsageTimezoneName()
	timezoneName := resolveRequestTimezone(requestTimezone, bucketTimezone)
	// 水位与日桶由同一条语句读取（见 keyDailyPointsSQL 的说明），$5 是「今天」：
	// 桶的上界封顶在这一天，今天的桶永远不参与。原先用 $5 判「水位超前 → 整表
	// 无效」，那会让快路径永久关闭，且换不来正确性（空洞已由封顶消除）。
	//
	// 「今天」是服务端时区的今天，不是请求时区的今天：桶的右界（closed_before）
	// 本来就是服务端时区的发布边界，用它去夹请求时区的窗口只会更保守（多走 raw）。
	todayDate := service.GroupUsageDate(service.GroupUsageTodayStart(now))

	rows, err := r.sql.QueryContext(ctx, keyDailyPointsSQL,
		apiKeyID, start, end, bucketTimezone, todayDate, timezoneName)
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
// 参数：$1 api_key_id, $2 窗口起点, $3 窗口终点, $4 时区名, $5 今天（本地日期文本）。
//
// **水位与日桶必须在同一条语句里读。** 分两条 SQL 时，两语句之间可能插进一次
// BackfillAll 的「退水位 + 删桶 + 写第一块」，在途请求就会拿着旧的高水位去读
// 正在重建的桶（复审反例：在途累计 7.5 / 原查询 8.75，yesterday 整项消失）。
// 一条语句在 READ COMMITTED 下就是一个快照，这个类别从根上消失。
//
// **一个日桶要参与，必须同时满足四条判据**（缺一条就把那一天交回 raw）：
//
//  1. 桶时区 == 当前时区口径（snapshot.usable 里的 timezone_name 比较）
//  2. 该本地日被窗口**完整覆盖**：day >= ceil(起点所在本地日) 且 day < floor(终点所在本地日)
//  3. day < closed_before（已发布）
//  4. day >= retained_from 的本地日（那些天的 raw 还在）
//
// 判据 1 的 "当前时区口径" 是**两个**名字，必须同时相等：
//
//	state.timezone_name = $4  读节点分日时区（= 数据库会话时区 = 慢路径 date_trunc 口径）
//	state.timezone_name = $6  请求时区（本次 HTTP 的 timezone 参数）
//
// 只比 $6 会漏掉「桶是另一个时区的节点写的」这一维：读节点 UTC、请求
// Asia/Shanghai、另一节点以 Asia/Shanghai 回填并发布，则一条
// `2026-11-29 20:00:00+00` 的行被写进 day=2026-11-30 的桶，而 raw 段与慢路径
// 都按读节点 UTC 归到 11-29 —— 在途请求读到 11-30、原查询和新请求都是 11-29
// （复审反例：候选连红两遍，父提交连绿两遍）。$4 恒等于 GroupUsageTimezoneName()，
// 生产上三者同为 Asia/Shanghai 时该项恒真、零成本；它防的是滚动升级期间新旧
// 节点配置不一致导致「快路径安静地读错日历」。
//
// 累计段的 keyLifetimeTotalsSQL 只比状态时区与 $3（读节点分日时区），因为它没有
// 请求时区参数 —— 那个形状是对的，不要为了「一致性」给它加请求时区。
//
// 判据 2 是「完整覆盖」，不是「有交集」：日桶只能表达整个自然日。窗口起点在
// 12-01 08:00 时，12-01 这一桶只覆盖了 08:00 之后的部分；窗口终点在 12-02 00:30
// 时，12-02 这一桶还包含 00:30 之后的用量。两端一律交给 raw 按原始时间戳读
// （复审反例：起止各差一分钟导致首日 2 次 / 原查询 1 次，以及 [00:00,00:30) 的
// 窗口返回了一整天）。
//
// 判据 3 的上界还要再封顶在「今天」：今天的桶即便存在也不是终值（Sync 只发布
// day < today 的日），封顶后今天永远走 raw，也就不会出现「水位超前 → rollup_to
// 落到明天 → 今天既不在桶里也不在 raw 里」的空洞（复审反例：累计 2 次 / 原查询
// 7 次）。
//
// 边界在 CTE 里算，Go 侧不做任何日期运算：
//
//	lo = GREATEST(ceil(start 本地日), retained_from 本地日)，hi <= lo 或不可用时为 NULL
//	hi = LEAST(floor(end 本地日), closed_before, 今天)，不可用时为 NULL
//
// 三段互不重叠、并集恰好是 [start, end)：
//
//	raw_head [+2, lo)       —— 汇总表左边界之前（起点那个半日、保留期边界）
//	rollup   [lo, hi)
//	raw_tail [hi, +3)       —— 终点那个半日 + 未发布的日
//
// 不可用时 lo/hi 都是 NULL，COALESCE 让 raw_head 取空区间、raw_tail 覆盖整窗，
// 等价于原来的 raw_all 分支。因此不需要布尔开关，也就不会出现「两套分支都留在
// 计划里」的代价膨胀（本地实测：布尔分叉让 DailyPoints 计划代价从 5,066 涨到
// 45,367，planner 由 HashAggregate 退成 Sort+GroupAggregate）。
//
// 端点用 COALESCE((SELECT ..), $2/$3) 兜底而不是 CASE：CASE 会让 planner
// 放弃 index cond，而 NULL 兜底在两个分支上都是确定值。
//
// 参数分工（这一条是判据 1 的关键，别合并）：
//
//	$1 api_key_id
//	$2 窗口起点   $3 窗口终点
//	$4 桶时区名 —— 所有 AT TIME ZONE 与 retained_from 的本地日换算都用它。
//	   必须用桶时区（= 数据库会话时区 = 原查询 date_trunc 的分日口径），
//	   否则异时区请求的日用界会与慢路径错开一天，快慢不再逐字段相同。
//	   **同时它也是 usable 判据的一半**：state.timezone_name 必须等于它，
//	   否则桶的日键不是读节点日历下的日键（见上方判据 1）。
//	$5 今天（服务端时区日期文本）
//	$6 请求时区名 —— 只参与 usable 判据（判据 1 的另一半）
//
// 合并 $4/$6 就是上一轮的缺陷形态：拿全局时区当请求时区，异时区请求既没回落
// raw、分日口径也错，两个错叠在一起互相掩盖（复审反例 71 次 vs 原查询 1 次）。
const keyDailyPointsSQL = `
WITH snapshot AS (
    SELECT COUNT(*) = 1
           AND COALESCE(BOOL_AND(enabled), FALSE)
           AND COALESCE(MAX(timezone_name) = $6::text, FALSE)
           AND COALESCE(MAX(timezone_name) = $4::text, FALSE)
           AND COALESCE(MAX(closed_before) IS NOT NULL, FALSE) AS usable,
           MAX(closed_before) AS closed_before,
           COALESCE(MAX((retained_from AT TIME ZONE $4::text)::date), DATE '1970-01-01') AS retained_day
    FROM usage_key_daily_state
    WHERE id = 1
),
bounds AS (
    SELECT usable,
           ($2 AT TIME ZONE $4::text)::date
             + CASE WHEN ($2 AT TIME ZONE $4::text)::time = TIME '00:00:00' THEN 0 ELSE 1 END AS start_ceil_day,
           ($3 AT TIME ZONE $4::text)::date AS end_floor_day,
           retained_day,
           closed_before,
           $5::date AS today
    FROM snapshot
),
segment AS (
    SELECT CASE WHEN hi IS NOT NULL AND lo < hi THEN lo END AS lo,
           CASE WHEN hi IS NOT NULL AND lo < hi THEN hi END AS hi
    FROM (
        SELECT hi, GREATEST(start_ceil_day, retained_day) AS lo
        FROM (
            SELECT start_ceil_day, retained_day,
                   CASE WHEN usable
                        THEN LEAST(end_floor_day, closed_before, today) END AS hi
            FROM bounds
        ) h
    ) s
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
// timezoneName 是本次请求的时区，判据与 DailyPoints 完全相同。
func (r *usageKeyDailyRollupRepository) TotalsForKeys(
	ctx context.Context, apiKeyIDs []int64, start, end time.Time, now time.Time, requestTimezone ...string,
) (map[int64]service.UsageKeyDailyPoint, error) {
	out := make(map[int64]service.UsageKeyDailyPoint, len(apiKeyIDs))
	if r == nil || r.sql == nil || len(apiKeyIDs) == 0 || !end.After(start) {
		return out, nil
	}
	bucketTimezone := service.GroupUsageTimezoneName()
	timezoneName := resolveRequestTimezone(requestTimezone, bucketTimezone)
	// 水位与日桶由同一条语句读取（见 keyDailyPointsSQL 的说明），$5 是「今天」：
	// 桶的上界封顶在这一天，避免五分钟窗口之类不覆盖整日的窗口误用桶。
	todayDate := service.GroupUsageDate(service.GroupUsageTodayStart(now))

	rows, err := r.sql.QueryContext(ctx, keyDailyTotalsSQL,
		pq.Array(apiKeyIDs), start, end, bucketTimezone, todayDate, timezoneName)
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
// 参数与 keyDailyPointsSQL 相同（$1 是 id 数组）。usable 判据是**两个**时区名字
// 都必须等于 state.timezone_name：$4 读节点分日时区（负责全部 AT TIME ZONE 分日）
// 与 $6 请求时区。水位与日桶同样由这一条语句读取，判据也完全相同，理由见
// keyDailyPointsSQL 的说明：
//
//	lo = GREATEST(ceil(start 本地日), retained_from 本地日)
//	hi = LEAST(floor(end 本地日), closed_before, 今天)
//
// TotalsForKeys 也被五分钟窗口（RPM/TPM 那类调用）使用：那种窗口不完整覆盖任何
// 本地日，于是 lo >= hi，桶整段不参与，全部按原始时间戳从 usage_logs 读。
const keyDailyTotalsSQL = `
WITH snapshot AS (
    SELECT COUNT(*) = 1
           AND COALESCE(BOOL_AND(enabled), FALSE)
           AND COALESCE(MAX(timezone_name) = $6::text, FALSE)
           AND COALESCE(MAX(timezone_name) = $4::text, FALSE)
           AND COALESCE(MAX(closed_before) IS NOT NULL, FALSE) AS usable,
           MAX(closed_before) AS closed_before,
           COALESCE(MAX((retained_from AT TIME ZONE $4::text)::date), DATE '1970-01-01') AS retained_day
    FROM usage_key_daily_state
    WHERE id = 1
),
bounds AS (
    SELECT usable,
           ($2 AT TIME ZONE $4::text)::date
             + CASE WHEN ($2 AT TIME ZONE $4::text)::time = TIME '00:00:00' THEN 0 ELSE 1 END AS start_ceil_day,
           ($3 AT TIME ZONE $4::text)::date AS end_floor_day,
           retained_day,
           closed_before,
           $5::date AS today
    FROM snapshot
),
segment AS (
    SELECT CASE WHEN hi IS NOT NULL AND lo < hi THEN lo END AS lo,
           CASE WHEN hi IS NOT NULL AND lo < hi THEN hi END AS hi
    FROM (
        SELECT hi, GREATEST(start_ceil_day, retained_day) AS lo
        FROM (
            SELECT start_ceil_day, retained_day,
                   CASE WHEN usable
                        THEN LEAST(end_floor_day, closed_before, today) END AS hi
            FROM bounds
        ) h
    ) s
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
// 参数：$1 api_key_id, $2 now（统计上界；只用来算「今天」是哪一天）, $3 时区名。
//
// 边界全部在 SQL 的 bounds CTE 里算：
//
//	rollup_to = 可用时 LEAST(closed_before, $2 所在本地日)，否则 '-infinity'
//	retained  = 可用时 retained_from 的本地日，否则 1970-01-01
//
// **上界必须封顶在「今天」。** 只写 LEAST(closed_before, 覆盖 end 的那一日次日)
// 时，若水位被回填推到明天（升级时可能残留的异常状态），rollup_to 会落到明天，
// 而桶只到昨天 —— 今天那一段既不在 rollup 段里、也不在 raw 段里，累计直接少算
// （复审反例：累计 2 次 / 2.5，原查询 7 次 / 8.75）。封顶到今天的本地日之后，
// 今天永远由 raw 回答，空洞不存在。
//
// **raw 段没有时间上界**，与 usage_log_repo_dashboard.go 的 totalStatsQuery 逐字
// 对齐：原查询只按 api_key_id 过滤，一条 `created_at` 比应用时间快几十秒的已提交
// 行也算进累计。上一轮这里写成「今天本地日 + 1 天零点」，理由是给 planner 一个
// 具体区间以避开 JIT（当时实测代价 8,265 → 966,232、JIT 编译 543 ms）。那个上界
// **不成立**：读时钟 23:59:50、行 created_at 快 20 秒落到次日 00:00:10，就越过
// 它，累计 7 次 / 8.75 对原查询 8 次 / 10 —— 时钟偏移一旦跨午夜就是整天漏一条。
//
// 现在 raw_to 恒为 'infinity'。生产形状库（perf_shape，热点 key 8,961,000 行）
// 实测同一条语句两种写法代价相同（15839.69）、执行 8.8~11.3 ms vs 8.8~10.5 ms，
// 即这个上界对计划根本没有影响，早先的 JIT 归因来自 `usable` 的 ELSE 分支把
// '-infinity' 留在计划里，与上界无关。正确性优先。
//
// 不可用时 rollup_to 塌到 '-infinity'：rollup 段取空区间，raw 段自然覆盖全历史。
// 所以不需要 raw_all 分支，也就不存在「$6::boolean 两套分支都留在计划里」导致的
// 代价膨胀（刻意保留：布尔分叉会让两个分支都进计划）。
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
                THEN LEAST(closed_before, ($2 AT TIME ZONE $3::text)::date)
                ELSE DATE '-infinity' END AS rollup_to,
           CASE WHEN usable THEN retained_day ELSE DATE '1970-01-01' END AS retained_day,
           -- raw 段的下界是 rollup_to 的本地零点；上界是 +infinity。
           --
           -- 上界**不是**过滤条件，用不着为了让 planner 镇定而钉死一个假想边界：
           -- 原查询 totalStatsQuery 只按 api_key_id 过滤、没有时间上界，任何有限的
           -- 上界都会在时钟偏移跨过它时漏行（复审反例：跨午夜快 20 秒的行，累计
           -- 7 次 / 8.75 对原查询 8 次 / 10）。
           --
           -- 区间两端仍然写成具体的两个投影，让 planner 拿到一个半开区间而不是
           -- 「某个 CTE 列」：生产形状库实测两种写法计划代价都是 15839.69、执行
           -- 8.8~11.3 ms，所以这里选择语义正确的无上界版本。
           CASE WHEN usable
                THEN (((LEAST(closed_before, ($2 AT TIME ZONE $3::text)::date))::timestamp)
                      AT TIME ZONE $3::text)
                ELSE TIMESTAMPTZ '-infinity' END AS raw_from,
           TIMESTAMPTZ 'infinity' AS raw_to,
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
      AND ul.created_at >= (SELECT raw_from FROM bounds)
      AND ul.created_at <  (SELECT raw_to FROM bounds)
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
