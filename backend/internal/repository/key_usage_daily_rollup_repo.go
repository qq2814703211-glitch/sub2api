package repository

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// usageKeyDailyRollupRepository 维护 usage_key_daily 这张派生日汇总表。
//
// 设计要点（与 usage_group_daily_rollups 保持同一套语义，避免两处口径分叉）：
//
//  1. 日桶 = 服务端配置时区内的自然日，SQL 里显式写时区名，不依赖 session
//     默认值。PG 的 timezone GUC 一旦被改成 UTC，`(created_at)::date` 会让
//     上海时间 00:00-08:00 的日志落到前一天；本地实测 1755 万行里有 585 万
//     行（33.4%）在 UTC 与 Asia/Shanghai 下落入不同日期。
//  2. 整日重算，不做累加。同一天可能有迟到日志（重试、补录），累加会重复
//     计费；DELETE+INSERT 或 ON CONFLICT DO UPDATE 覆盖才是幂等的。
//  3. 只发布「已关闭」的日（day < closed_before）。今天还在增长，读侧用
//     usage_logs 补这一段，避免把不完整的日桶当成最终值返回给用户。
//  4. closed_before 会被源表变更退回（迁移 929 的语句级触发器）。所以 Sync 的
//     工作不是「推进到昨天」，而是「把 [closed_before, closedBeforeTarget) 这段
//     重新算一遍并把水位推回目标值」—— 正常情况下这段就是昨天一天，被失效退回
//     时可能是多天。
type usageKeyDailyRollupRepository struct {
	sql sqlExecutor
}

// NewUsageKeyDailyRollupRepository 创建键日汇总仓储。
func NewUsageKeyDailyRollupRepository(db *sql.DB) service.UsageKeyDailyRollupRepository {
	if db == nil {
		return nil
	}
	return newUsageKeyDailyRollupRepositoryWithSQL(db)
}

func newUsageKeyDailyRollupRepositoryWithSQL(sqlq sqlExecutor) *usageKeyDailyRollupRepository {
	return &usageKeyDailyRollupRepository{sql: sqlq}
}

// Sync 把 closed_before 之后、今日之前的用量发布进 usage_key_daily。
//
// 每次只重算 [closedBefore, todayStart) 这一段：已发布的日不重复扫。正常情况
// 下这段只有昨天一天；源表变更把水位退回之后，这段会覆盖被退回的每一天。
func (r *usageKeyDailyRollupRepository) Sync(ctx context.Context, now time.Time) error {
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
	if !state.valid {
		return nil
	}

	// 927 给 usage_key_daily 加了 duration 计数器，但既有日桶都是默认值。
	// Sync 只重算 [closedBefore, today)，永远不会回头修这些历史行 —— 而读侧
	// 一见到「未计算」就必须回落（见 LifetimeTotals），于是快路径会一直失效。
	//
	// 所以每轮先检查一次：只要存在 duration_counts_computed = false 的日桶，
	// 就先把它们重算掉。这只会发生在迁移刚上线、或回填被中断之后，稳态下这条
	// 检查是一条走索引的空查询。
	if err := r.repairMissingDurationCounts(ctx, timezoneName); err != nil {
		return err
	}

	if state.closedBefore == todayDate {
		return nil
	}

	rebuildStart, err := service.ParseGroupUsageDate(state.closedBefore)
	if err != nil {
		return fmt.Errorf("解析键日汇总水位 %q: %w", state.closedBefore, err)
	}

	// 该日之后的桶全部作废重算。带 day 下界，避免无谓的全表扫描。
	if _, err := r.sql.ExecContext(ctx, `
		DELETE FROM usage_key_daily
		WHERE day >= $1::date AND day < $2::date
	`, state.closedBefore, todayDate); err != nil {
		return fmt.Errorf("清理键日汇总日桶: %w", err)
	}

	if _, err := r.sql.ExecContext(ctx, keyUsageDailyUpsertSQL,
		rebuildStart.UTC(), todayStart.UTC(), timezoneName); err != nil {
		return fmt.Errorf("重建键日汇总日桶: %w", err)
	}

	if _, err := r.sql.ExecContext(ctx, `
		UPDATE usage_key_daily_state
		SET closed_before = $1::date, timezone_name = $2, updated_at = now()
		WHERE id = 1
	`, todayDate, timezoneName); err != nil {
		return fmt.Errorf("更新键日汇总水位: %w", err)
	}
	return nil
}

// repairMissingDurationCounts 重算那些 duration 计数器还停在 927 默认值的日桶。
//
// 为什么需要它：927 只加列不改历史行，而 Sync 的职责是「把 closed_before 之后
// 发布出去」，不会回头重扫历史。没有这一步，生产上迁移完成后所有旧日桶都是
// 「未计算」，读侧 LifetimeTotals 会一直判定「均值无法精确回答」而回落，
// 快路径等于没上线。
//
// 为什么按「该日」重算而不是 UPDATE 一个表达式：duration_non_null_count 需要扫
// usage_logs 才知道，只能重新聚合。这里按 day 分组找出受影响的日子（通常只有
// 迁移前的那一批），再对每一天的范围重跑同一条 upsert，保证与增量口径逐行一致。
//
// 为什么不会反复重算：选中条件是 duration_counts_computed = false，而 upsert 会
// 把它写成 true。所以一个已经修好的日桶不会再被选中 —— 即使它当天全是 NULL
// duration（duration_non_null_count = 0 但 computed = true），也不会被误判成
// 待修，Sync 也不会再改它的 computed_at。
//
// 稳态开销：`WHERE NOT duration_counts_computed` 在表只有几千行（生产 3224 行）
// 时是一条顺序扫，返回空集。
func (r *usageKeyDailyRollupRepository) repairMissingDurationCounts(ctx context.Context, timezoneName string) error {
	rows, err := r.sql.QueryContext(ctx, `
		SELECT DISTINCT day::text
		FROM usage_key_daily
		WHERE NOT duration_counts_computed
		ORDER BY 1
	`)
	if err != nil {
		return fmt.Errorf("查询待修复的键日汇总日桶: %w", err)
	}
	var days []string
	for rows.Next() {
		var day string
		if err := rows.Scan(&day); err != nil {
			_ = rows.Close()
			return err
		}
		days = append(days, day)
	}
	scanErr := rows.Err()
	closeErr := rows.Close()
	if scanErr != nil {
		return scanErr
	}
	if closeErr != nil {
		return closeErr
	}
	if len(days) == 0 {
		return nil
	}

	for _, day := range days {
		// 用 ParseGroupUsageDate 而不是把 DATE 扫成 time.Time：后者落在 UTC 午夜，
		// 再 In(本地) 会在负偏移时区上退到前一天。这里按日文本还原本地日起点。
		start, err := service.ParseGroupUsageDate(day)
		if err != nil {
			return fmt.Errorf("解析键日汇总日桶 %q: %w", day, err)
		}
		end := service.GroupUsageTodayStart(start.In(timezone.Location()).AddDate(0, 0, 1))
		if _, err := r.sql.ExecContext(ctx, keyUsageDailyUpsertSQL,
			start.UTC(), end.UTC(), timezoneName); err != nil {
			return fmt.Errorf("修复键日汇总 %s: %w", day, err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return nil
}

// keyUsageDailyUpsertSQL 是唯一一处定义日桶口径的 SQL。
//
// 查询侧与回填侧都复用它，保证「回填的日」与「增量重算的日」逐行同口径。
// 参数：$1 窗口起点, $2 窗口终点（右开）, $3 时区名。
//
// duration_counts_computed 在写入侧恒为 true：这条 upsert 刚刚从 usage_logs
// 重新聚合过，两个计数器都是真实值（包括「整天 duration_ms 全是 NULL 所以是 0」
// 这种合法情形）。
const keyUsageDailyUpsertSQL = `
INSERT INTO usage_key_daily (
    api_key_id, day, requests, input_tokens, output_tokens,
    cache_creation_tokens, cache_read_tokens, total_cost, actual_cost,
    duration_sum, duration_count, duration_non_null_count,
    duration_counts_computed, computed_at
)
SELECT
    ul.api_key_id,
    (ul.created_at AT TIME ZONE $3::text)::date AS day,
    COUNT(*),
    COALESCE(SUM(ul.input_tokens), 0),
    COALESCE(SUM(ul.output_tokens), 0),
    COALESCE(SUM(ul.cache_creation_tokens), 0),
    COALESCE(SUM(ul.cache_read_tokens), 0),
    COALESCE(SUM(ul.total_cost), 0),
    COALESCE(SUM(ul.actual_cost), 0),
    COALESCE(SUM(COALESCE(ul.duration_ms, 0)), 0),
    COUNT(*),
    COUNT(ul.duration_ms),
    TRUE,
    now()
FROM usage_logs ul
WHERE ul.created_at >= $1 AND ul.created_at < $2
GROUP BY 1, 2
ON CONFLICT (api_key_id, day) DO UPDATE SET
    requests              = EXCLUDED.requests,
    input_tokens          = EXCLUDED.input_tokens,
    output_tokens         = EXCLUDED.output_tokens,
    cache_creation_tokens = EXCLUDED.cache_creation_tokens,
    cache_read_tokens     = EXCLUDED.cache_read_tokens,
    total_cost            = EXCLUDED.total_cost,
    actual_cost           = EXCLUDED.actual_cost,
    duration_sum          = EXCLUDED.duration_sum,
    duration_count        = EXCLUDED.duration_count,
    duration_non_null_count = EXCLUDED.duration_non_null_count,
    duration_counts_computed = EXCLUDED.duration_counts_computed,
    computed_at           = EXCLUDED.computed_at
`

// BackfillAll 一次性重建全部历史（分批，可重入）。
//
// 生产 1761 万行实测 4.4s 能跑完，但生产有并发负载，所以按本地日分片提交：
// 每个事务只处理 chunkDays 天，中断后重跑会从有数据的下一片继续。
// 返回处理的分片数，便于运维判断进度。
func (r *usageKeyDailyRollupRepository) BackfillAll(ctx context.Context, chunkDays int) (int, error) {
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

	cursor := service.GroupUsageTodayStart(earliest.Time)
	end := service.GroupUsageTodayStart(latest.Time.Add(24 * time.Hour))
	// 上限不能超过「今天零点」：closed_before 是「已发布日的右开边界」，越过
	// 今天会让 readState 的 `closedBefore > todayDate` 防御判定成立，整个汇总表
	// 被判为无效 —— 回填反而把快路径关掉了。生产库的 MAX(created_at) 就是今天。
	if todayStart := service.GroupUsageTodayStart(time.Now()); end.After(todayStart) {
		end = todayStart
	}
	chunks := 0
	for cursor.Before(end) {
		next := cursor.AddDate(0, 0, chunkDays)
		if next.After(end) {
			next = end
		}
		if _, err := r.sql.ExecContext(ctx, keyUsageDailyUpsertSQL, cursor.UTC(), next.UTC(), timezoneName); err != nil {
			return chunks, fmt.Errorf("回填键日汇总 [%s,%s): %w",
				cursor.Format(service.GroupUsageDateFormat), next.Format(service.GroupUsageDateFormat), err)
		}
		chunks++
		cursor = next
		if err := ctx.Err(); err != nil {
			return chunks, err
		}
	}

	if _, err := r.sql.ExecContext(ctx, `
		UPDATE usage_key_daily_state
		SET closed_before = $1::date, timezone_name = $2, updated_at = now()
		WHERE id = 1
	`, service.GroupUsageDate(end), timezoneName); err != nil {
		return chunks, fmt.Errorf("更新键日汇总水位: %w", err)
	}
	return chunks, nil
}
