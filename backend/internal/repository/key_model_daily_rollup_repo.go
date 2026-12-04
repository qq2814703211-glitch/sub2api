package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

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
	// lockDB 见 usageKeyDailyRollupRepository.lockDB 的说明：只有由真实 *sql.DB
	// 构造时才有值，注入式包装器上构建锁退化为空操作。
	lockDB *sql.DB
}

// NewUsageKeyModelDailyRollupRepository 创建键 model 日汇总仓储。
func NewUsageKeyModelDailyRollupRepository(db *sql.DB) service.UsageKeyModelDailyRollupRepository {
	if db == nil {
		return nil
	}
	repo := newUsageKeyModelDailyRollupRepositoryWithSQL(db)
	repo.lockDB = db
	return repo
}

func newUsageKeyModelDailyRollupRepositoryWithSQL(sqlq sqlExecutor) *usageKeyModelDailyRollupRepository {
	return &usageKeyModelDailyRollupRepository{sql: sqlq}
}

// keyModelDailyRollupState 是 usage_key_model_daily_state 的一次快照。
//
// 与 keyDailyRollupState 分开定义而不是复用：两张表的水位列不完全相同
// （model 表多 backfilled_from），而且模型段读路径需要 backfilled_from 来判断
// 「汇总表从哪天开始有日桶」，日表用的是「逐 key 比 MIN(day)」的另一套判据。
type keyModelDailyRollupState struct {
	valid          bool
	closedBefore   string // date，已发布日的右开边界
	backfilledFrom string // date，已发布区间的左闭边界
	retainedDate   string // date，可读下界（更早的 raw 已被保留期清理）
	timezoneName   string
}

// readState 读水位。与 usage_key_daily 的 readState 同一套「宁可无效也不混读」
// 的判定：时区不一致、未启用，一律返回无效。
//
// 水位落在「今天」之后（回填把水位推过头）**不**判无效：读侧把上界封顶在「今天」，
// 今天的桶永远不参与，也就不会把未完成的日当终值读出来。判无效只会让快路径永久
// 关闭，换不来任何正确性。
func (r *usageKeyModelDailyRollupRepository) readState(ctx context.Context, timezoneName string) (keyModelDailyRollupState, error) {
	var rowCount int
	var closedBefore, backfilledFrom, retainedDate sql.NullString
	var stateTimezone sql.NullString
	var enabled sql.NullBool
	if err := scanSingleRow(ctx, r.sql, `
		SELECT COUNT(*), MAX(closed_before)::text, MAX(backfilled_from)::text,
		       MAX(timezone_name), BOOL_AND(enabled),
		       MAX((retained_from AT TIME ZONE $1::text)::date::text)
		FROM usage_key_model_daily_state
		WHERE id = 1
	`, []any{timezoneName}, &rowCount, &closedBefore, &backfilledFrom, &stateTimezone, &enabled, &retainedDate); err != nil {
		return keyModelDailyRollupState{}, fmt.Errorf("读取键 model 日汇总水位: %w", err)
	}
	state := keyModelDailyRollupState{
		closedBefore:   "1970-01-01",
		backfilledFrom: "9999-12-31",
		retainedDate:   "1970-01-01",
		timezoneName:   timezoneName,
	}
	if !enabled.Valid || !enabled.Bool {
		return state, nil
	}
	if rowCount != 1 || !closedBefore.Valid || !backfilledFrom.Valid || !stateTimezone.Valid ||
		stateTimezone.String != timezoneName {
		return state, nil
	}
	if _, err := service.ParseGroupUsageDate(closedBefore.String); err != nil {
		return state, nil //nolint:nilerr // 解析不出来就是水位不可信，交由调用方回落
	}
	if _, err := service.ParseGroupUsageDate(backfilledFrom.String); err != nil {
		return state, nil //nolint:nilerr // 同上
	}
	state.valid = true
	state.closedBefore = closedBefore.String
	state.backfilledFrom = backfilledFrom.String
	if retainedDate.Valid && retainedDate.String != "" {
		state.retainedDate = retainedDate.String
	}
	return state, nil
}

// keyModelDailyUpsertSQL 是唯一一处定义 model 日桶口径的 SQL。
//
// account_cost 的乘积在写入侧算一次，读侧直接 SUM。列类型是裸 NUMERIC，
// 所以乘积的 14 位小数在写入时不会被舍入（见迁移 928 的说明）。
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

// Sync 把 closed_before 之后、今日之前的用量发布进 usage_key_model_daily。
//
// 每次只重算 [closedBefore, todayStart) 这一段，水位前进到今日零点，因此稳态下
// 每次只处理昨天一天，成本与历史深度无关。源表变更把水位退回之后（迁移 929），
// 这一段会覆盖被退回的每一天。
//
// 与 usage_key_daily 同样三步：登记 → 重算 → 发布。发布只推进到
// LEAST(今天, build_dirty_from)，且要求失效 epoch 仍是登记时那一代 ——
// 否则整条 UPDATE 不生效（见 keyModelDailyPublishSQL）。
//
// 整段在构建锁下执行；拿不到锁说明有另一轮重建在跑，这一拍跳过。
func (r *usageKeyModelDailyRollupRepository) Sync(ctx context.Context, now time.Time) error {
	if r == nil || r.sql == nil {
		return nil
	}
	return withKeyRollupBuildLock(ctx, r.lockDB, keyModelRollupSyncLock, func() error {
		return r.syncLocked(ctx, now)
	})
}

// syncLocked 是 Sync 的实际工作，调用方必须已经持有构建锁。
func (r *usageKeyModelDailyRollupRepository) syncLocked(ctx context.Context, now time.Time) error {
	todayStart := service.GroupUsageTodayStart(now)
	todayDate := service.GroupUsageDate(todayStart)
	timezoneName := service.GroupUsageTimezoneName()

	state, err := r.readState(ctx, timezoneName)
	if err != nil {
		return err
	}
	if !state.valid {
		return nil
	}

	// 全新表第一次进来：backfilled_from 还停在建表默认值 9999-12-31，水位是
	// 1970-01-01。此时若按增量路径走，会把「1970 到现在」压成一个事务，在
	// 生产 2753 万行上是单条超大 DELETE + 超大 upsert，既慢又容易撞锁。
	//
	// 改走 BackfillAll：它按本地日分片提交，中断可重入，跑完会自己把
	// closed_before 与 backfilled_from 一起推到正确值。之后每轮都走增量。
	if state.backfilledFrom == "9999-12-31" {
		if _, err := r.backfillLocked(ctx, 7); err != nil {
			return fmt.Errorf("首次回填键 model 日汇总: %w", err)
		}
		return nil
	}

	startDate, epoch, err := r.registerBuild(ctx, todayDate, timezoneName)
	if err != nil {
		return err
	}
	if startDate == "" {
		return nil
	}

	rebuildStart, err := service.ParseGroupUsageDate(startDate)
	if err != nil {
		return fmt.Errorf("解析键 model 日汇总重建起点 %q: %w", startDate, err)
	}

	// 该日之后的桶全部作废重算，避免迟到日志造成的重复计数。
	// 清掉的都是 >= closed_before 的日，读者本来就不信任它们，所以没有中间态。
	if _, err := r.sql.ExecContext(ctx, `
		DELETE FROM usage_key_model_daily
		WHERE day >= $1::date AND day < $2::date
	`, startDate, todayDate); err != nil {
		return fmt.Errorf("清理键 model 日汇总日桶: %w", err)
	}

	if _, err := r.sql.ExecContext(ctx, keyModelDailyUpsertSQL,
		rebuildStart.UTC(), todayStart.UTC(), timezoneName); err != nil {
		return fmt.Errorf("重建键 model 日汇总日桶: %w", err)
	}

	if err := r.publish(ctx, todayDate, epoch); err != nil {
		return err
	}
	return nil
}

// registerBuild 登记本轮重建，返回起始本地日与登记时的失效 epoch。
// 返回空串表示今天以前都已发布（稳态）。
func (r *usageKeyModelDailyRollupRepository) registerBuild(ctx context.Context, todayDate, timezoneName string) (string, int64, error) {
	var startDate *string
	var epoch int64
	err := scanSingleRow(ctx, r.sql,
		`SELECT start_date::text, invalidation_epoch FROM register_key_usage_model_daily_rollup_build($1::date, $2)`,
		[]any{todayDate, timezoneName}, &startDate, &epoch)
	if errors.Is(err, sql.ErrNoRows) {
		// 稳态分支（register_... 里的 `RETURN;`）一行都不返回，不是错误。
		// 首次回填前（backfilled_from 仍是 9999-12-31）也走这条。
		return "", 0, nil
	}
	if err != nil {
		return "", 0, fmt.Errorf("登记键 model 日汇总重建: %w", err)
	}
	if startDate == nil {
		return "", 0, nil
	}
	return *startDate, epoch, nil
}

// registerBackfill 登记一次全量回填，返回登记时的失效 epoch。
// 与键日汇总同义：先把 closed_before 退到重建下界，使整段在回填期间不可信。
func (r *usageKeyModelDailyRollupRepository) registerBackfill(ctx context.Context, floorDate, targetDate string) (int64, error) {
	var epoch int64
	if err := scanSingleRow(ctx, r.sql,
		`SELECT invalidation_epoch FROM register_key_usage_model_daily_rollup_backfill($1::date, $2::date)`,
		[]any{floorDate, targetDate}, &epoch); err != nil {
		return 0, fmt.Errorf("登记键 model 日汇总全量回填: %w", err)
	}
	return epoch, nil
}

// keyModelDailyPublishSQL 是唯一一处推进 model 水位的地方。
//
// closed_before 只能推进到 LEAST(本轮目标, build_dirty_from)，理由与
// keyUsageDailyPublishSQL 相同：重算期间被别的会话改脏的日这一轮快照不可信。
// 而且只有失效 epoch 仍是登记时那一代时才生效 —— 过期发布整条 no-op，
// 水位留在失效函数写下的更早日期等下一轮重建。
// backfilled_from 只往回扩，不随发布前进。
const keyModelDailyPublishSQL = `
UPDATE usage_key_model_daily_state
SET closed_before = LEAST($1::date, COALESCE(build_dirty_from, $1::date)),
    backfilled_from = LEAST(backfilled_from, $1::date),
    building_until = NULL,
    build_dirty_from = NULL,
    timezone_name = $2,
    updated_at = now()
WHERE id = 1
  AND invalidation_epoch = $3
`

// publish 在 epoch CAS 保护下推进 model 水位。语义与键日汇总的 publish 相同。
func (r *usageKeyModelDailyRollupRepository) publish(ctx context.Context, targetDate string, expectedEpoch int64) error {
	if _, err := r.sql.ExecContext(ctx, keyModelDailyPublishSQL, targetDate, service.GroupUsageTimezoneName(), expectedEpoch); err != nil {
		return fmt.Errorf("更新键 model 日汇总水位: %w", err)
	}
	return nil
}

// BackfillAll 一次性重建全部历史（分批，可重入）。
//
// 语义是「以 usage_logs 为准重建这个区间」：区间内的旧桶先删掉再写，否则每天都被
// 删空的模型分组会把旧桶永远留在表里（复审反例：删掉 yesterday 的唯一日志后回填，
// model_stats.yesterday 又出现）。
//
// 与键日汇总同样的两个硬要求：分块期间不得露出半成品（登记时把 closed_before
// 退到重建下界），空源必须与 raw 一致（先删桶再收尾）。整段在构建锁下等待执行。
func (r *usageKeyModelDailyRollupRepository) BackfillAll(ctx context.Context, chunkDays int) (int, error) {
	if r == nil || r.sql == nil {
		return 0, nil
	}
	if chunkDays <= 0 {
		chunkDays = 7
	}
	chunks := 0
	err := withKeyRollupBuildLock(ctx, r.lockDB, keyModelRollupBackfillLock, func() error {
		var err error
		chunks, err = r.backfillLocked(ctx, chunkDays)
		return err
	})
	return chunks, err
}

// backfillLocked 是 BackfillAll 的实际工作，调用方必须已经持有构建锁。
func (r *usageKeyModelDailyRollupRepository) backfillLocked(ctx context.Context, chunkDays int) (int, error) {
	timezoneName := service.GroupUsageTimezoneName()
	todayStart := service.GroupUsageTodayStart(time.Now())
	todayDate := service.GroupUsageDate(todayStart)

	// 保留下界的本地日：更早的桶对应的 raw 已被保留期删除。
	var retainedDate string
	if err := scanSingleRow(ctx, r.sql, `
		SELECT (retained_from AT TIME ZONE $1::text)::date::text
		FROM usage_key_model_daily_state WHERE id = 1
	`, []any{timezoneName}, &retainedDate); err != nil {
		return 0, fmt.Errorf("读取键 model 日汇总保留下界: %w", err)
	}

	// 登记：把 closed_before 退到重建下界，整段在回填期间不可信。
	epoch, err := r.registerBackfill(ctx, retainedDate, todayDate)
	if err != nil {
		return 0, err
	}

	// 可读窗口内的旧桶全部作废，再按源表重建。
	//
	// 为什么不是「只删这次要重算的区间」：那个区间的下界来自源表 MIN(created_at)，
	// 而「某一天的全部源行被清理掉」时，那天的旧桶落在区间之外，会永久留着 ——
	// 快路径从此把已被删除的模型、费用继续算进去（复审反例：删掉 yesterday 的唯一
	// 日志后回填，model_stats.yesterday 又出现）。
	if _, err := r.sql.ExecContext(ctx, `
		DELETE FROM usage_key_model_daily
		WHERE day >= $1::date
	`, retainedDate); err != nil {
		return 0, fmt.Errorf("清理键 model 日汇总日桶: %w", err)
	}

	var earliest, latest sql.NullTime
	if err := scanSingleRow(ctx, r.sql,
		`SELECT MIN(created_at), MAX(created_at) FROM usage_logs`, nil,
		&earliest, &latest); err != nil {
		return 0, fmt.Errorf("读取用量时间范围: %w", err)
	}

	// 源表为空：桶已经清干净，发布把水位推回今天（同时清掉 building_until）。
	// 顺序不能反 —— 先发布再 return 会让旧桶原封不动留着，把已删除的模型复活。
	if !earliest.Valid || !latest.Valid {
		if err := r.publish(ctx, todayDate, epoch); err != nil {
			return 0, err
		}
		return 0, nil
	}

	fromDate := service.GroupUsageDate(service.GroupUsageTodayStart(earliest.Time))
	cursor := service.GroupUsageTodayStart(earliest.Time)
	end := service.GroupUsageTodayStart(latest.Time.Add(24 * time.Hour))
	// 上限不能超过「今天零点」。closed_before 的语义是「已发布日的右开边界」，
	// 今天还没过完，水位越过今天会让 readState 的 `closedBefore > todayDate`
	// 防御判定成立、整个汇总表被判为无效 —— 回填反而把快路径关掉了。
	// 生产库的 MAX(created_at) 就是「今天」，这条分支每次都会走到。
	if end.After(todayStart) {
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
		if err := ctx.Err(); err != nil {
			return chunks, err
		}
	}

	// backfilled_from 记「这一轮实际发布了哪一段」，所以用 fromDate（源表最早的本地日），
	// 不是 end —— 用 end 会让读侧以为汇总表只覆盖最后一天，head 段白白回扫全部历史。
	//
	// backfilled_from 的推进与水位一起受 epoch CAS 保护：清桶期间若有并发失效
	// （例如按行清理删掉了更早的日），这一轮结果已过期，整条不生效，下一轮重建。
	if _, err := r.sql.ExecContext(ctx, `
		UPDATE usage_key_model_daily_state
		SET closed_before = LEAST($1::date, COALESCE(build_dirty_from, $1::date)),
		    backfilled_from = LEAST(backfilled_from, $2::date),
		    building_until = NULL,
		    build_dirty_from = NULL,
		    timezone_name = $3,
		    updated_at = now()
		WHERE id = 1
		  AND invalidation_epoch = $4
	`, service.GroupUsageDate(end), fromDate, timezoneName, epoch); err != nil {
		return chunks, fmt.Errorf("更新键 model 日汇总水位: %w", err)
	}
	return chunks, nil
}

// RollupUsable 报告汇总表是否可服务读请求。
//
// 与 usage_key_daily 的同名方法一样，它只比读节点分日时区（这里没有请求上下文）；
// 「桶能否参与」的完整判据在 keyModelPointsSQL 的 snapshot.usable 里，同时比 $4
// 读节点分日时区与 $6 请求时区。前置探测挡不住「探测之后另一个时区的节点发布」
// 那一刻，同语句快照才挡得住。
func (r *usageKeyModelDailyRollupRepository) RollupUsable(ctx context.Context) (bool, error) {
	if r == nil || r.sql == nil {
		return false, nil
	}
	state, err := r.readState(ctx, service.GroupUsageTimezoneName())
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
//	raw_tail   [rollup_end, end)          —— 终点那个半日 + 未发布的日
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
// keyModelPointsSQL 把「已发布日」「未发布的两侧」按 model 拼起来。
//
// 参数：$1 api_key_id, $2 窗口起点, $3 窗口终点, $4 时区名, $5 今天（本地日期文本）。
//
// **水位与日桶必须在同一条语句里读。** 分两条 SQL 时，两语句之间可能插进一次
// BackfillAll 的「退水位 + 删桶 + 写第一块」，在途请求就会拿着旧的高水位去读
// 正在重建的桶（复审反例：model_stats 的 yesterday 整项消失 / 少报费用）。
// 一条语句在 READ COMMITTED 下就是一个快照，这个类别从根上消失。
//
// 日桶参与的判据与 keyDailyPointsSQL 相同：时区一致（**同时**等于 $4 读节点分日
// 时区与 $6 请求时区，缺一即整窗 raw）、该本地日被窗口**完整覆盖**、
// 已发布（day < closed_before）、raw 还在（day >= retained_from 的本地日）。
// 上界同样封顶在「今天」：今天的桶不是终值，今天一律由 raw 回答。
//
//	lo = GREATEST(ceil(start 本地日), backfilled_from, retained_from 本地日)
//	hi = LEAST(floor(end 本地日), closed_before, 今天)
//	lo < hi 才启用 rollup 段，否则整窗走 raw
//
// 不可用时 lo/hi 都是 NULL，COALESCE 让 raw_head 取空区间、raw_tail 覆盖整窗，
// 等价于原来的 raw_all 分支 —— 因此不需要 $6::boolean 开关。布尔分叉会把两套
// 分支都留在计划里：本地实测 DailyPoints 同形状的计划代价从 5,066 涨到 45,367，
// 跨过 jit_above_cost 后 10 ms 级查询变成 600 ms 级（见 keyLifetimeTotalsSQL 注释）。
//
// ORDER BY 与 getModelStatsWithFiltersBySource 一致：total_tokens DESC, model ASC
// （原查询没有次级键，并列时顺序不稳；两侧都补 model ASC 才能逐行对齐）。
//
// 参数分工与 keyDailyPointsSQL 相同：$4 是桶时区（负责全部分日换算，同时是
// usable 判据的一半），$6 是请求时区（usable 判据的另一半）。只比 $6 会漏掉
// 「桶由另一个时区的节点写入并发布」这一维，在途请求就会把一条用量记到错误的
// 日期（复审反例：读节点 UTC + 请求 Asia/Shanghai + 另一节点回填发布，11-29 变
// 11-30，候选连红两遍 / 父提交连绿两遍）。
const keyModelPointsSQL = `
WITH snapshot AS (
    SELECT COUNT(*) = 1
           AND COALESCE(BOOL_AND(enabled), FALSE)
           AND COALESCE(MAX(timezone_name) = $6::text, FALSE)
           AND COALESCE(MAX(timezone_name) = $4::text, FALSE)
           AND COALESCE(MAX(closed_before) IS NOT NULL, FALSE) AS usable,
           MAX(closed_before) AS closed_before,
           MAX(backfilled_from) AS backfilled_from,
           COALESCE(MAX((retained_from AT TIME ZONE $4::text)::date), DATE '1970-01-01') AS retained_day
    FROM usage_key_model_daily_state
    WHERE id = 1
),
bounds AS (
    SELECT usable, retained_day,
           ($2 AT TIME ZONE $4::text)::date
             + CASE WHEN ($2 AT TIME ZONE $4::text)::time = TIME '00:00:00' THEN 0 ELSE 1 END AS start_ceil_day,
           ($3 AT TIME ZONE $4::text)::date AS end_floor_day,
           backfilled_from,
           closed_before,
           $5::date AS today
    FROM snapshot
),
segment AS (
    SELECT CASE WHEN hi IS NOT NULL AND lo < hi THEN lo END AS lo,
           CASE WHEN hi IS NOT NULL AND lo < hi THEN hi END AS hi
    FROM (SELECT closed_before,
                 CASE WHEN usable THEN
                     LEAST(end_floor_day, closed_before, today)
                 END AS hi,
                 GREATEST(start_ceil_day, backfilled_from, retained_day) AS lo
          FROM bounds) b
),
rollup_part AS (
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
    WHERE d.api_key_id = $1
      AND d.day >= COALESCE((SELECT lo FROM segment), DATE '-infinity')
      AND d.day <  COALESCE((SELECT hi FROM segment), DATE '-infinity')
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
    WHERE ul.api_key_id = $1
      AND ul.created_at >= $2
      AND ul.created_at <  COALESCE((SELECT lo FROM segment)::timestamp AT TIME ZONE $4::text, $2)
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
    WHERE ul.api_key_id = $1
      AND ul.created_at >= COALESCE((SELECT hi FROM segment)::timestamp AT TIME ZONE $4::text, $2)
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
) merged
GROUP BY model
ORDER BY SUM(total_tokens) DESC, model ASC
`

// ModelPoints 返回某 key 在 [start, end) 内按 model 的合计。
//
// 语义与 usageLogRepository.getModelStatsWithFiltersBySource 在
// ModelSourceRequested 下的结果逐字段一致：同样的 model 表达式、同样的九列、
// 同样的 ORDER BY total_tokens DESC, model ASC（并列时按 model 定序，两侧一致）。
//
// 汇总表只能服务「整日」，且端点必须是常数（运行期端点进不了 index cond）。
// 所以这里把三段区间全部算成具体时刻，SQL 只负责比较。左边界同时受两个水位
// 约束：backfilled_from（发布从哪天开始）与 retained_from（哪天的 raw 还在）。
func (r *usageKeyModelDailyRollupRepository) ModelPoints(
	ctx context.Context, apiKeyID int64, start, end, now time.Time, requestZone ...string,
) ([]service.UsageKeyModelDailyPoint, error) {
	if r == nil || r.sql == nil || apiKeyID <= 0 || !end.After(start) {
		return nil, nil
	}
	// $4 桶时区：所有 AT TIME ZONE 分日都用它，必须等于数据库会话时区（= 原查询
	// date_trunc 的分日口径）。$6 请求时区：只参与 usable 判据。两者不能合并，
	// 理由与 keyDailyPointsSQL 相同（复审反例：异时区请求读到 71 次 / 原查询 1 次）。
	bucketTimezone := service.GroupUsageTimezoneName()
	requestTimezone := resolveRequestTimezone(requestZone, bucketTimezone)
	// 水位与日桶由同一条语句读取（见 keyModelPointsSQL 的说明）；$5 是「今天」，
	// 桶的上界封顶在这一天。
	todayDate := service.GroupUsageDate(service.GroupUsageTodayStart(now))

	rows, err := r.sql.QueryContext(ctx, keyModelPointsSQL,
		apiKeyID, start, end, bucketTimezone, todayDate, requestTimezone)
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

var _ service.UsageKeyModelDailyRollupRepository = (*usageKeyModelDailyRollupRepository)(nil)
