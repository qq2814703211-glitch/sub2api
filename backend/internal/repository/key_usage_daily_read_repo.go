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

// 读侧：已关闭的日走 usage_key_daily，今天（还没关闭的日）走 usage_logs 补算。
//
// 两段的切点作为**查询参数**传进 SQL，不在 SQL 里由子查询现算：现算出来的
// created_at 下界对 planner 是运行期值，既进不了 index cond 也估不准选择性。
// 同类问题在 usage_group_daily_rollups 上实测过（全表扫 48.7s vs 参数化 34ms）。

// keyDailyRollupCoversThrough 返回该时刻之前（不含）的日可以由汇总表服务。
//
// 汇总表只发布「已关闭的自然日」，所以上界就是本地今日零点。
func keyDailyRollupCoversThrough(now time.Time) time.Time {
	return service.GroupUsageTodayStart(now)
}

// rollupStateUsable 判断汇总表当前能否被信任。
//
// 三种情况一律不可用，读侧必须回落原路径：
//   - 表或 state 行不存在（迁移刚跑完、还没 backfill）
//   - enabled = false（运维手动关闭）
//   - 记录的时区口径与当前配置不一致（历史行是另一个日历，混读会算错钱）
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

// stateEnabledForTimezone 只判 state 行本身：存在、enabled、时区口径一致。
//
// 与 rollupStateUsable 的差别是它不看 usage_key_daily 有没有行。累计段需要这个
// 更窄的判定：某个 key 一条汇总都没有是正常情形（新 key），此时正确答案是全 0，
// 不该因为「表里没这个 key 的行」就回扫全历史。
func (r *usageKeyDailyRollupRepository) stateEnabledForTimezone(ctx context.Context, timezoneName string) (bool, error) {
	var rowCount int
	var enabled sql.NullBool
	var stateTimezone sql.NullString
	if err := scanSingleRow(ctx, r.sql, `
		SELECT COUNT(*), MAX(s.enabled::int) = 1, MAX(s.timezone_name)
		FROM usage_key_daily_state s
		WHERE s.id = 1
	`, nil, &rowCount, &enabled, &stateTimezone); err != nil {
		return false, err
	}
	if rowCount != 1 || !enabled.Valid || !enabled.Bool {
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
// 返回的每一天都等于直接扫 usage_logs 同一天的分组结果：已关闭日来自汇总表，
// 今天这一日由 usage_logs 现算（它还没关闭，汇总表里没有）。
func (r *usageKeyDailyRollupRepository) DailyPoints(
	ctx context.Context, apiKeyID int64, start, end time.Time, now time.Time,
) ([]service.UsageKeyDailyPoint, error) {
	if r == nil || r.sql == nil || apiKeyID <= 0 || !end.After(start) {
		return nil, nil
	}
	timezoneName := service.GroupUsageTimezoneName()
	closedThrough := keyDailyRollupCoversThrough(now)

	// tailStart 是「汇总表已经不覆盖」的那一瞬。若查询窗口整体在它之前，
	// 就没有 tail，参数取 end 本身让 tail 分支自然为空。
	tailStart := start
	if closedThrough.After(tailStart) {
		tailStart = closedThrough
	}
	rollupEnd := end
	if closedThrough.Before(rollupEnd) {
		rollupEnd = closedThrough
	}

	rows, err := r.sql.QueryContext(ctx, keyDailyPointsSQL,
		apiKeyID, start, end, rollupEnd, tailStart, timezoneName)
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

// keyDailyPointsSQL 把「已关闭日」和「今天」拼成一个按日序列。
//
// 参数：$1 api_key_id, $2 窗口起点, $3 窗口终点, $4 汇总表上界（本地今日零点）,
// $5 tail 起点, $6 时区名。
//
// 日桶口径与写入侧逐字相同：(created_at AT TIME ZONE $6)::date。
const keyDailyPointsSQL = `
WITH rollup_part AS (
    SELECT day, requests, input_tokens, output_tokens,
           cache_creation_tokens, cache_read_tokens,
           total_cost, actual_cost, duration_sum, duration_count,
           duration_non_null_count
    FROM usage_key_daily
    WHERE api_key_id = $1
      AND day >= ($2 AT TIME ZONE $6::text)::date
      AND day <  ($4 AT TIME ZONE $6::text)::date
),
tail_part AS (
    SELECT (ul.created_at AT TIME ZONE $6::text)::date AS day,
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
      AND ul.created_at >= $5
      AND ul.created_at < $3
    GROUP BY 1
)
SELECT day, SUM(requests), SUM(input_tokens), SUM(output_tokens),
       SUM(cache_creation_tokens), SUM(cache_read_tokens),
       SUM(total_cost), SUM(actual_cost), SUM(duration_sum), SUM(duration_count),
       SUM(duration_non_null_count)
FROM (
    SELECT * FROM rollup_part
    UNION ALL
    SELECT * FROM tail_part
) merged
GROUP BY day
ORDER BY day
`

// TotalsForKeys 返回一批 key 在 [startDay, endDay) 的合计。
//
// 「今天」这一段永远由 usage_logs 现算，所以调用方不需要区分窗口是否包含今天。
func (r *usageKeyDailyRollupRepository) TotalsForKeys(
	ctx context.Context, apiKeyIDs []int64, start, end time.Time, now time.Time,
) (map[int64]service.UsageKeyDailyPoint, error) {
	out := make(map[int64]service.UsageKeyDailyPoint, len(apiKeyIDs))
	if r == nil || r.sql == nil || len(apiKeyIDs) == 0 || !end.After(start) {
		return out, nil
	}
	timezoneName := service.GroupUsageTimezoneName()
	closedThrough := keyDailyRollupCoversThrough(now)

	tailStart := start
	if closedThrough.After(tailStart) {
		tailStart = closedThrough
	}
	rollupEnd := end
	if closedThrough.Before(rollupEnd) {
		rollupEnd = closedThrough
	}

	rows, err := r.sql.QueryContext(ctx, keyDailyTotalsSQL,
		pq.Array(apiKeyIDs), start, end, rollupEnd, tailStart, timezoneName)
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

// keyDailyTotalsSQL 把汇总表分片与今天的 tail 分片合计成一批 key 的汇总。
const keyDailyTotalsSQL = `
WITH rollup_part AS (
    SELECT api_key_id, requests, input_tokens, output_tokens,
           cache_creation_tokens, cache_read_tokens,
           total_cost, actual_cost, duration_sum, duration_count,
           duration_non_null_count
    FROM usage_key_daily
    WHERE api_key_id = ANY($1)
      AND day >= ($2 AT TIME ZONE $6::text)::date
      AND day <  ($4 AT TIME ZONE $6::text)::date
),
tail_part AS (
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
      AND ul.created_at >= $5
      AND ul.created_at < $3
    GROUP BY ul.api_key_id
)
SELECT api_key_id, SUM(requests), SUM(input_tokens), SUM(output_tokens),
       SUM(cache_creation_tokens), SUM(cache_read_tokens),
       SUM(total_cost), SUM(actual_cost), SUM(duration_sum), SUM(duration_count),
       SUM(duration_non_null_count)
FROM (
    SELECT * FROM rollup_part
    UNION ALL
    SELECT * FROM tail_part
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
// 用 COUNT(*) 当分母会把 NULL 行按 0 计入，均值偏小。
//
// 上界 $2 是「现在」：汇总表只发布到 closed_before（本地今日零点）为止，
// 今天这一段必须由 tail 分支现算，否则累计值会少掉今天。$4 同样是 now，
// rollup 分支的上界取 closed_before，tail 分支覆盖 [closed_before, now)。
const keyLifetimeTotalsSQL = `
WITH rollup_part AS (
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
           -- 927 之前写入的日桶 duration_non_null_count 还是默认 0。只要窗口内
           -- 有一天是这样，AVG(duration_ms) 的分母就只覆盖了一部分分子，
           -- 均值必然偏小 —— 读侧必须据此回落，而不是拿它当答案。
           COALESCE(SUM(CASE WHEN duration_count > 0 AND duration_non_null_count = 0
                             THEN 1 ELSE 0 END), 0) AS unbackfilled_days
    FROM usage_key_daily
    WHERE api_key_id = $1
      AND day < ($4 AT TIME ZONE $5::text)::date
),
tail_part AS (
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
           0::bigint AS unbackfilled_days
    FROM usage_logs ul
    WHERE ul.api_key_id = $1
      AND ul.created_at >= $3
      AND ul.created_at < $2
)
SELECT SUM(requests), SUM(input_tokens), SUM(output_tokens),
       SUM(cache_creation_tokens), SUM(cache_read_tokens),
       SUM(total_cost), SUM(actual_cost),
       SUM(duration_sum), SUM(duration_count), SUM(duration_non_null_count),
       SUM(unbackfilled_days)
FROM (
    SELECT * FROM rollup_part
    UNION ALL
    SELECT * FROM tail_part
) merged
`

// LifetimeTotals 返回某 key 的累计值，语义与 GetAPIKeyDashboardStats 的 total 段
// 逐字段一致。第二个返回值 false 表示「汇总表回答不了」，调用方必须回落原始
// 全历史聚合，绝不能拿部分结果凑数。
//
// 三个必须返回 false 的条件：
//   - 汇总表不可用（未启用 / 时区口径不符 / 空表）
//   - 汇总表没有覆盖到 key 的最早一条记录（例如该 key 有比 backfill 上界更早的
//     行，或 backfill 只做了后半段）——此时 rollup 分支会漏算历史
//   - 窗口内有日桶的 duration_non_null_count 尚未回填（927 之前写入的行），
//     均值无法精确回答
//
// 注意「覆盖到最早一条」的判定不能只靠 closed_before：closed_before 只说明
// 「今天以前的日都发布了」，不说明「发布是从哪一天开始的」。所以这里显式比较
// 汇总表最早日与 usage_logs 最早日。
func (r *usageKeyDailyRollupRepository) LifetimeTotals(
	ctx context.Context, apiKeyID int64, end, now time.Time,
) (service.UsageKeyDailyPoint, bool, error) {
	var out service.UsageKeyDailyPoint
	if r == nil || r.sql == nil || apiKeyID <= 0 {
		return out, false, nil
	}
	timezoneName := service.GroupUsageTimezoneName()
	// state 本身不可信时（enabled=false / 时区口径不符 / state 行缺失）一律回落。
	// 这条检查是回滚承诺的落点：运维把 enabled 置 false 就该立刻退回原查询。
	//
	// 这里刻意不调 rollupStateUsable：它额外要求 usage_key_daily 全局非空，
	// 那是 DailyPoints 那种「整表能不能用」的判定。累计段的正确性由下面
	// 「汇总表最早日 == raw 最早日」这条逐 key 判定保证 —— 表是空的，MIN(day)
	// 为 NULL，同样会回落。用一个更宽的检查会让「空表 + 空 key」这种合法情形
	// 也被判成不可用，白白回扫。
	stateOK, err := r.stateEnabledForTimezone(ctx, timezoneName)
	if err != nil {
		return out, false, fmt.Errorf("检查 key 日汇总可用性: %w", err)
	}
	if !stateOK {
		return out, false, nil
	}
	// 汇总表只发布「本地今日零点以前」的日；今天这一段由 tail 分支现算。
	// 调用方传进来的 end 就是 now，因此 closedThrough 恒 <= end。
	closedThrough := keyDailyRollupCoversThrough(now)
	if closedThrough.After(end) {
		closedThrough = end
	}

	// 汇总表必须从 key 的最早一条记录那一天开始就有日桶，否则 rollup 分支会
	// 静默漏掉更早的历史。两条 MIN 查询都走 (api_key_id, created_at) 索引。
	//
	// 日界在 SQL 里按汇总表同一个时区截断，不在 Go 侧 floor：usage_key_daily.day
	// 是「本地自然日」，只有 SQL 侧用同一个 AT TIME ZONE 才能保证两边可比。
	var earliestLogDay sql.NullString
	if err := scanSingleRow(ctx, r.sql,
		`SELECT (MIN(created_at) AT TIME ZONE $2::text)::date::text
		   FROM usage_logs WHERE api_key_id = $1`, []any{apiKeyID, timezoneName},
		&earliestLogDay); err != nil {
		return out, false, fmt.Errorf("读取 key 最早用量时间: %w", err)
	}
	if !earliestLogDay.Valid {
		// 该 key 一条记录都没有：累计值全 0，与原始查询的 COALESCE(...,0) 一致。
		return out, true, nil
	}
	var earliestBucketDay sql.NullString
	if err := scanSingleRow(ctx, r.sql,
		`SELECT MIN(day)::text FROM usage_key_daily WHERE api_key_id = $1`, []any{apiKeyID},
		&earliestBucketDay); err != nil {
		return out, false, fmt.Errorf("读取 key 日汇总最早日: %w", err)
	}
	if !earliestBucketDay.Valid {
		return out, false, nil
	}
	// 两个方向都要挡住，否则会静默算错：
	//
	//   bucketDay > earliestLogDay —— 汇总表开始得比 raw 晚，rollup 分支漏算历史，
	//                                 累计值偏小。
	//   bucketDay < earliestLogDay —— 汇总表有 raw 已经没有的日子（保留期清理把
	//                                 usage_logs 旧行删了，汇总表没删）。原查询只看
	//                                 usage_logs，此时它给出的累计值比汇总表小；若
	//                                 这里照抄汇总表就会把已删除的历史算进去，偏高。
	//
	// 两者只能相等，否则这段历史无法用汇总表精确回答，一律回落。
	//
	// 两边都是 SQL 侧按同一时区截断出来的 YYYY-MM-DD 文本，直接比字符串即可，
	// 不需要 Go 侧再构造日界（那会重新引入全局时区依赖）。
	if earliestBucketDay.String != earliestLogDay.String {
		return out, false, nil
	}

	var unbackfilledDays int64
	if err := scanSingleRow(ctx, r.sql, keyLifetimeTotalsSQL,
		[]any{apiKeyID, end, closedThrough, closedThrough, timezoneName},
		&out.Requests, &out.InputTokens, &out.OutputTokens,
		&out.CacheCreationTokens, &out.CacheReadTokens,
		&out.TotalCost, &out.ActualCost,
		&out.DurationSum, &out.DurationCount, &out.DurationNonNullCount,
		&unbackfilledDays,
	); err != nil {
		return out, false, fmt.Errorf("读取 key 累计汇总: %w", err)
	}
	out.APIKeyID = apiKeyID
	if unbackfilledDays > 0 {
		// 窗口内有日桶还没回填 duration_non_null_count：分子含这些天的时长，分母
		// 却不含，均值会偏小。不能只看总量非零就放行 —— 今天那一段总是非零，
		// 会把历史日桶的 0 掩盖掉。
		return out, false, nil
	}
	if out.DurationNonNullCount <= 0 {
		// 均值不可精确回答（927 之前的行还没被重算）。返回 false 让调用方回扫，
		// 而不是返回一个偏小的均值。
		return out, false, nil
	}
	return out, true, nil
}

var _ service.UsageKeyDailyRollupRepository = (*usageKeyDailyRollupRepository)(nil)
