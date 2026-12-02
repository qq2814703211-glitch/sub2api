package repository

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// usageKeyModelDailyRollupRepository 维护 usage_key_model_daily。
//
// 语义与 usageKeyDailyRollupRepository 保持一致（见 key_usage_daily_rollup_repo.go
// 的设计要点）：本地自然日桶、整日重算、只发布已关闭的日、时区显式写入 SQL。
//
// 差异在于维度：这张表多了 model，因此 upsert 的主键是 (api_key_id, day, model)。
// model 在写入侧就物化成 COALESCE(NULLIF(TRIM(requested_model), ”), model)，
// 与 usagestats.ModelSourceRequested 的分组表达式逐字相同；读侧不能再拼这个
// 表达式，否则等价性就断了。
type usageKeyModelDailyRollupRepository struct {
	sql sqlExecutor
}

// NewUsageKeyModelDailyRollupRepository 创建键 model 日汇总仓储。
func NewUsageKeyModelDailyRollupRepository(db *sql.DB) service.UsageKeyModelDailyRollupRepository {
	if db == nil {
		return nil
	}
	return newUsageKeyModelDailyRollupRepositoryWithSQL(db)
}

func newUsageKeyModelDailyRollupRepositoryWithSQL(sqlq sqlExecutor) *usageKeyModelDailyRollupRepository {
	return &usageKeyModelDailyRollupRepository{sql: sqlq}
}

type keyModelDailyRollupState struct {
	valid          bool
	enabled        bool
	closedBefore   string
	backfilledFrom string
	timezoneName   string
}

// readState 读水位。与 usage_key_daily 的 readState 同一套「宁可无效也不混读」
// 的判定：时区不一致、水位在未来、未启用，一律返回无效。
func (r *usageKeyModelDailyRollupRepository) readState(ctx context.Context, timezoneName, todayDate string) (keyModelDailyRollupState, error) {
	var rowCount int
	var closedBefore, backfilledFrom sql.NullString
	var stateTimezone sql.NullString
	var enabled sql.NullBool
	if err := scanSingleRow(ctx, r.sql, `
		SELECT COUNT(*), MAX(closed_before)::text, MAX(backfilled_from)::text,
		       MAX(timezone_name), BOOL_AND(enabled)
		FROM usage_key_model_daily_state
		WHERE id = 1
	`, nil, &rowCount, &closedBefore, &backfilledFrom, &stateTimezone, &enabled); err != nil {
		return keyModelDailyRollupState{}, fmt.Errorf("读取键 model 日汇总水位: %w", err)
	}
	state := keyModelDailyRollupState{
		closedBefore:   "1970-01-01",
		backfilledFrom: "9999-12-31",
		timezoneName:   timezoneName,
	}
	if !enabled.Valid || !enabled.Bool {
		return state, nil
	}
	state.enabled = true
	if rowCount != 1 || !closedBefore.Valid || !stateTimezone.Valid ||
		stateTimezone.String != timezoneName || closedBefore.String > todayDate {
		return state, nil
	}
	state.valid = true
	state.closedBefore = closedBefore.String
	if backfilledFrom.Valid {
		state.backfilledFrom = backfilledFrom.String
	}
	return state, nil
}

// keyModelDailyUpsertSQL 是唯一一处定义 model 日桶口径的 SQL。
const keyModelDailyUpsertSQL = `
INSERT INTO usage_key_model_daily (
    api_key_id, day, model, requests, input_tokens, output_tokens,
    cache_creation_tokens, cache_read_tokens, total_tokens, total_cost,
    actual_cost, account_cost, computed_at
)
SELECT
    ul.api_key_id,
    (ul.created_at AT TIME ZONE $3::text)::date AS day,
    COALESCE(NULLIF(TRIM(ul.requested_model), ''), ul.model) AS model,
    COUNT(*),
    COALESCE(SUM(ul.input_tokens), 0),
    COALESCE(SUM(ul.output_tokens), 0),
    COALESCE(SUM(ul.cache_creation_tokens), 0),
    COALESCE(SUM(ul.cache_read_tokens), 0),
    COALESCE(SUM(ul.input_tokens + ul.output_tokens + ul.cache_creation_tokens + ul.cache_read_tokens), 0),
    COALESCE(SUM(ul.total_cost), 0),
    COALESCE(SUM(ul.actual_cost), 0),
    COALESCE(SUM(COALESCE(ul.account_stats_cost, ul.total_cost) * COALESCE(ul.account_rate_multiplier, 1)), 0),
    now()
FROM usage_logs ul
WHERE ul.created_at >= $1 AND ul.created_at < $2
GROUP BY 1, 2, 3
ON CONFLICT (api_key_id, day, model) DO UPDATE SET
    requests              = EXCLUDED.requests,
    input_tokens          = EXCLUDED.input_tokens,
    output_tokens         = EXCLUDED.output_tokens,
    cache_creation_tokens = EXCLUDED.cache_creation_tokens,
    cache_read_tokens     = EXCLUDED.cache_read_tokens,
    total_tokens          = EXCLUDED.total_tokens,
    total_cost            = EXCLUDED.total_cost,
    actual_cost           = EXCLUDED.actual_cost,
    account_cost          = EXCLUDED.account_cost,
    computed_at           = EXCLUDED.computed_at
`

// Sync 把今日以前的用量发布进 usage_key_model_daily。
//
// 每次只重算 [closedBefore, todayStart) 这一段，水位前进到今日零点，因此稳态下
// 每次只处理昨天一天，成本与历史深度无关。
func (r *usageKeyModelDailyRollupRepository) Sync(ctx context.Context, now time.Time) error {
	if r == nil || r.sql == nil {
		return nil
	}
	todayStart := service.GroupUsageTodayStart(now)
	todayDate := service.GroupUsageDate(todayStart)
	timezoneName := service.GroupUsageTimezoneName()

	state, err := r.readState(ctx, timezoneName, todayDate)
	if err != nil {
		return err
	}
	if !state.enabled || !state.valid {
		return nil
	}

	// 全新表第一次进来：backfilled_from 还停在建表默认值 9999-12-31，水位是
	// 1970-01-01。此时若按增量路径走，会把「1970 到现在」压成一个事务，在
	// 生产 2753 万行上是单条超大 DELETE + 超大 upsert，既慢又容易撞锁。
	//
	// 改走 BackfillAll：它按本地日分片提交，中断可重入，跑完会自己把
	// closed_before 与 backfilled_from 一起推到正确值。之后每轮都走增量。
	if state.backfilledFrom == "9999-12-31" {
		if _, err := r.BackfillAll(ctx, 7); err != nil {
			return fmt.Errorf("首次回填键 model 日汇总: %w", err)
		}
		return nil
	}

	if state.closedBefore == todayDate {
		return nil
	}

	rebuildStart, err := service.ParseGroupUsageDate(state.closedBefore)
	if err != nil {
		return fmt.Errorf("解析键 model 日汇总水位 %q: %w", state.closedBefore, err)
	}

	// 该日之前的桶全部作废重算，避免迟到日志造成的重复计数。
	if _, err := r.sql.ExecContext(ctx, `
		DELETE FROM usage_key_model_daily
		WHERE day >= $1::date AND day < $2::date
	`, state.closedBefore, todayDate); err != nil {
		return fmt.Errorf("清理键 model 日汇总日桶: %w", err)
	}

	if _, err := r.sql.ExecContext(ctx, keyModelDailyUpsertSQL,
		rebuildStart.UTC(), todayStart.UTC(), timezoneName); err != nil {
		return fmt.Errorf("重建键 model 日汇总日桶: %w", err)
	}

	if _, err := r.sql.ExecContext(ctx, `
		UPDATE usage_key_model_daily_state
		SET closed_before = $1::date,
		    backfilled_from = LEAST(backfilled_from, $1::date),
		    timezone_name = $2, updated_at = now()
		WHERE id = 1
	`, todayDate, timezoneName); err != nil {
		return fmt.Errorf("更新键 model 日汇总水位: %w", err)
	}
	return nil
}

// BackfillAll 一次性重建全部历史（分批，可重入）。
func (r *usageKeyModelDailyRollupRepository) BackfillAll(ctx context.Context, chunkDays int) (int, error) {
	if r == nil || r.sql == nil {
		return 0, nil
	}
	if chunkDays <= 0 {
		chunkDays = 7
	}
	timezoneName := service.GroupUsageTimezoneName()

	var earliest, latest sql.NullTime
	if err := scanSingleRow(ctx, r.sql,
		`SELECT MIN(created_at), MAX(created_at) FROM usage_logs`, nil,
		&earliest, &latest); err != nil {
		return 0, fmt.Errorf("读取用量时间范围: %w", err)
	}
	if !earliest.Valid || !latest.Valid {
		return 0, nil
	}

	fromDate := service.GroupUsageDate(service.GroupUsageTodayStart(earliest.Time))
	cursor := service.GroupUsageTodayStart(earliest.Time)
	end := service.GroupUsageTodayStart(latest.Time.Add(24 * time.Hour))
	// 上限不能超过「今天零点」。closed_before 的语义是「已关闭日的右开边界」，
	// 今天还没关，水位越过今天会让 readState 的 `closedBefore > todayDate`
	// 防御判定成立、整个汇总表被判为无效 —— 回填反而把快路径关掉了。
	// 生产库的 MAX(created_at) 就是「今天」，这条分支每次都会走到。
	if todayStart := service.GroupUsageTodayStart(time.Now()); end.After(todayStart) {
		end = todayStart
	}
	chunks := 0
	for cursor.Before(end) {
		next := cursor.AddDate(0, 0, chunkDays)
		if next.After(end) {
			next = end
		}
		if _, err := r.sql.ExecContext(ctx, keyModelDailyUpsertSQL, cursor.UTC(), next.UTC(), timezoneName); err != nil {
			return chunks, fmt.Errorf("回填键 model 日汇总 %s~%s: %w",
				cursor.Format("2006-01-02"), next.Format("2006-01-02"), err)
		}
		cursor = next
		chunks++
	}

	if _, err := r.sql.ExecContext(ctx, `
		UPDATE usage_key_model_daily_state
		SET closed_before = $1::date,
		    backfilled_from = LEAST(backfilled_from, $2::date),
		    timezone_name = $3, updated_at = now()
		WHERE id = 1
	`, service.GroupUsageDate(end), fromDate, timezoneName); err != nil {
		return chunks, fmt.Errorf("更新键 model 日汇总水位: %w", err)
	}
	return chunks, nil
}

// RollupUsable 报告汇总表是否可服务读请求。
func (r *usageKeyModelDailyRollupRepository) RollupUsable(ctx context.Context) (bool, error) {
	if r == nil || r.sql == nil {
		return false, nil
	}
	todayDate := service.GroupUsageDate(service.GroupUsageTodayStart(time.Now()))
	state, err := r.readState(ctx, service.GroupUsageTimezoneName(), todayDate)
	if err != nil {
		return false, err
	}
	if !state.valid {
		return false, nil
	}
	var hasRows bool
	if err := scanSingleRow(ctx, r.sql,
		`SELECT EXISTS(SELECT 1 FROM usage_key_model_daily)`, nil, &hasRows); err != nil {
		return false, err
	}
	return hasRows, nil
}

// keyModelPointsSQL 把「整日来自汇总表」和「两端半日来自 usage_logs」拼成一个
// 按 model 的合计。
//
// 参数：$1 api_key_id, $2 窗口起点, $3 窗口终点,
// $4 rollup_start（汇总表能服务的第一个整日边界，timestamptz）,
// $5 rollup_end（最后一个整日的右开边界）, $6 汇总表能否服务,
// $7 时区名。
//
// 三段互不重叠、并集恰好是 [start, end)：
//
//	raw_head   [start, rollup_start)      —— 起点那个半日 + 汇总表没覆盖的更早历史
//	rollup     [rollup_start, rollup_end) —— 整日，走汇总表
//	raw_tail   [rollup_end, end)          —— 终点那个半日 + 今天
//
// 四个刻意的写法，全部由本地 8.9M 行实测逼出来：
//
//  1. 区间端点全部是**绑定参数**，不在 SQL 里引用其他 CTE 的列。CTE 列是运行期
//     值，planner 估不出选择性，会放弃 (api_key_id, created_at) 改走
//     idx_usage_logs_created_at 再 filter：实测同一个半日 23 ms 变 105 ms。
//  2. 不用 `NOT (created_at >= a AND created_at < b)` 表达「排除整日」：
//     planner 把 NOT 展开成 OR 后同样放弃复合索引，实测 984 ms 变 2477 ms。
//  3. 不用 `CASE WHEN ... THEN a ELSE b END` 当端点：运行期端点，实测 3236 ms。
//  4. 所以 head / tail 是两条端点全是参数的独立 SELECT，UNION ALL 合并。
//
// total_tokens 直接 SUM 汇总表里已经存好的行级合计，不在读侧用四个分列求和
// 重算：raw 查询是 SUM(input + output + cc + cr)，四列里有任一列为 NULL 时整行
// 贡献为 NULL 被丢弃；分列求和会把这种行当成 0 继续计入其余列，两者不等。
//
// 窗口整日对齐且汇总表全覆盖时，head/tail 结果集为空，rollup 独答。
const keyModelPointsSQL = `
WITH rollup_part AS (
    SELECT d.model,
           SUM(d.requests) AS requests,
           SUM(d.input_tokens) AS input_tokens,
           SUM(d.output_tokens) AS output_tokens,
           SUM(d.cache_creation_tokens) AS cache_creation_tokens,
           SUM(d.cache_read_tokens) AS cache_read_tokens,
           SUM(d.total_tokens) AS total_tokens,
           SUM(d.total_cost) AS total_cost,
           SUM(d.actual_cost) AS actual_cost,
           SUM(d.account_cost) AS account_cost
    FROM usage_key_model_daily d
    WHERE $6::boolean
      AND d.api_key_id = $1
      AND d.day >= ($4 AT TIME ZONE $7::text)::date
      AND d.day <  ($5 AT TIME ZONE $7::text)::date
    GROUP BY d.model
),
raw_head AS (
    SELECT COALESCE(NULLIF(TRIM(ul.requested_model), ''), ul.model) AS model,
           COUNT(*) AS requests,
           COALESCE(SUM(ul.input_tokens), 0) AS input_tokens,
           COALESCE(SUM(ul.output_tokens), 0) AS output_tokens,
           COALESCE(SUM(ul.cache_creation_tokens), 0) AS cache_creation_tokens,
           COALESCE(SUM(ul.cache_read_tokens), 0) AS cache_read_tokens,
           COALESCE(SUM(ul.input_tokens + ul.output_tokens + ul.cache_creation_tokens + ul.cache_read_tokens), 0) AS total_tokens,
           COALESCE(SUM(ul.total_cost), 0) AS total_cost,
           COALESCE(SUM(ul.actual_cost), 0) AS actual_cost,
           COALESCE(SUM(COALESCE(ul.account_stats_cost, ul.total_cost) * COALESCE(ul.account_rate_multiplier, 1)), 0) AS account_cost
    FROM usage_logs ul
    WHERE $6::boolean
      AND ul.api_key_id = $1
      AND ul.created_at >= $2
      AND ul.created_at <  $4
    GROUP BY 1
),
raw_tail AS (
    SELECT COALESCE(NULLIF(TRIM(ul.requested_model), ''), ul.model) AS model,
           COUNT(*) AS requests,
           COALESCE(SUM(ul.input_tokens), 0) AS input_tokens,
           COALESCE(SUM(ul.output_tokens), 0) AS output_tokens,
           COALESCE(SUM(ul.cache_creation_tokens), 0) AS cache_creation_tokens,
           COALESCE(SUM(ul.cache_read_tokens), 0) AS cache_read_tokens,
           COALESCE(SUM(ul.input_tokens + ul.output_tokens + ul.cache_creation_tokens + ul.cache_read_tokens), 0) AS total_tokens,
           COALESCE(SUM(ul.total_cost), 0) AS total_cost,
           COALESCE(SUM(ul.actual_cost), 0) AS actual_cost,
           COALESCE(SUM(COALESCE(ul.account_stats_cost, ul.total_cost) * COALESCE(ul.account_rate_multiplier, 1)), 0) AS account_cost
    FROM usage_logs ul
    WHERE $6::boolean
      AND ul.api_key_id = $1
      AND ul.created_at >= $5
      AND ul.created_at <  $3
    GROUP BY 1
),
raw_all AS (
    SELECT COALESCE(NULLIF(TRIM(ul.requested_model), ''), ul.model) AS model,
           COUNT(*) AS requests,
           COALESCE(SUM(ul.input_tokens), 0) AS input_tokens,
           COALESCE(SUM(ul.output_tokens), 0) AS output_tokens,
           COALESCE(SUM(ul.cache_creation_tokens), 0) AS cache_creation_tokens,
           COALESCE(SUM(ul.cache_read_tokens), 0) AS cache_read_tokens,
           COALESCE(SUM(ul.input_tokens + ul.output_tokens + ul.cache_creation_tokens + ul.cache_read_tokens), 0) AS total_tokens,
           COALESCE(SUM(ul.total_cost), 0) AS total_cost,
           COALESCE(SUM(ul.actual_cost), 0) AS actual_cost,
           COALESCE(SUM(COALESCE(ul.account_stats_cost, ul.total_cost) * COALESCE(ul.account_rate_multiplier, 1)), 0) AS account_cost
    FROM usage_logs ul
    WHERE NOT $6::boolean
      AND ul.api_key_id = $1
      AND ul.created_at >= $2
      AND ul.created_at <  $3
    GROUP BY 1
)
SELECT model, SUM(requests), SUM(input_tokens), SUM(output_tokens),
       SUM(cache_creation_tokens), SUM(cache_read_tokens),
       SUM(total_tokens), SUM(total_cost), SUM(actual_cost), SUM(account_cost)
FROM (
    SELECT * FROM rollup_part
    UNION ALL SELECT * FROM raw_head
    UNION ALL SELECT * FROM raw_tail
    UNION ALL SELECT * FROM raw_all
) merged
GROUP BY model
ORDER BY SUM(total_tokens) DESC
`

// ModelPoints 返回某 key 在 [start, end) 内按 model 的合计。
//
// 语义与 usageLogRepository.getModelStatsWithFiltersBySource 在
// ModelSourceRequested 下的结果逐字段一致：同样的 model 表达式、同样的九列、
// 同样的 ORDER BY requests DESC（原查询是 total_tokens DESC，调用方按需重排时
// 不会依赖这里的顺序；这里按 requests 排只是让结果稳定）。
func (r *usageKeyModelDailyRollupRepository) ModelPoints(
	ctx context.Context, apiKeyID int64, start, end, now time.Time,
) ([]service.UsageKeyModelDailyPoint, error) {
	if r == nil || r.sql == nil || apiKeyID <= 0 || !end.After(start) {
		return nil, nil
	}
	timezoneName := service.GroupUsageTimezoneName()
	loc := timezone.Location()

	state, err := r.readState(ctx, timezoneName, service.GroupUsageDate(service.GroupUsageTodayStart(now)))
	if err != nil {
		return nil, err
	}

	// 汇总表只能服务「整日」，且端点必须是常数（运行期端点进不了 index cond）。
	// 所以这里把三段区间全部算成具体时刻，SQL 只负责比较。
	rollupStart := ceilToLocalDay(start, loc)
	rollupEnd := floorToLocalDay(end, loc)

	if state.valid && state.enabled {
		// 汇总表覆盖不到的历史必须走 raw：把起点推后到 backfilled_from。
		if from, parseErr := service.ParseGroupUsageDate(state.backfilledFrom); parseErr == nil {
			if fromLocal := from.In(loc); fromLocal.After(rollupStart) {
				rollupStart = fromLocal
			}
		}
		// 今天及以后还没有日桶：终点提前到本地今日零点。
		if closedThrough := closedThroughLocal(now, loc); closedThrough.Before(rollupEnd) {
			rollupEnd = closedThrough
		}
	}
	rollupUsed := state.valid && state.enabled && rollupStart.Before(rollupEnd)

	rows, err := r.sql.QueryContext(ctx, keyModelPointsSQL,
		apiKeyID, start, end, rollupStart, rollupEnd, rollupUsed, timezoneName)
	if err != nil {
		return nil, fmt.Errorf("读取键 model 日汇总: %w", err)
	}
	defer func() { _ = rows.Close() }()

	points := make([]service.UsageKeyModelDailyPoint, 0, 16)
	for rows.Next() {
		var p service.UsageKeyModelDailyPoint
		p.APIKeyID = apiKeyID
		if err := rows.Scan(
			&p.Model, &p.Requests,
			&p.InputTokens, &p.OutputTokens,
			&p.CacheCreationTokens, &p.CacheReadTokens,
			&p.TotalTokens, &p.TotalCost, &p.ActualCost, &p.AccountCost,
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

// ceilToLocalDay 把 t 向上取整到本地自然日界：t 恰在日界时原样返回，
// 否则返回下一个本地日界。返回值带 loc 时区，与 t 可直接比较。
func ceilToLocalDay(t time.Time, loc *time.Location) time.Time {
	local := t.In(loc)
	y, m, d := local.Date()
	dayStart := time.Date(y, m, d, 0, 0, 0, 0, loc)
	if local.Equal(dayStart) {
		return dayStart
	}
	return dayStart.AddDate(0, 0, 1)
}

// floorToLocalDay 把 t 向下取整到本地自然日界。
func floorToLocalDay(t time.Time, loc *time.Location) time.Time {
	local := t.In(loc)
	y, m, d := local.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, loc)
}

// closedThroughLocal 返回「汇总表已闭合到」的本地日界（本地今日零点）。
//
// 与 keyDailyRollupCoversThrough 同一个语义（那个函数返回 UTC 时刻，这里返回
// 带 loc 的时刻，便于与本函数的其他返回值直接比较）。
func closedThroughLocal(now time.Time, loc *time.Location) time.Time {
	return floorToLocalDay(now, loc)
}

var _ service.UsageKeyModelDailyRollupRepository = (*usageKeyModelDailyRollupRepository)(nil)
