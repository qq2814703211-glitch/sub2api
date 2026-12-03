package repository

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// 每张 key 汇总表各有一把排他构建锁，互不阻塞。
//
// 为什么必须互斥：building_until / build_dirty_from 是**一条**状态行上的共享
// 单槽，语义却是「属于本次构建者」。只要允许两个构建者并发，无论加多少列都会
// 出现「谁清谁的标记」——第四个反例的确切时序是：
//
//	A 重算完 [5,10)、closed_before=5，准备发布
//	日 3 被更正 → closed_before=3、build_dirty_from=3（此刻快/慢都是 16.5，正确）
//	B 登记 → 走非稳态分支把 build_dirty_from 清成 NULL（日 3 待重建被抹掉）
//	A 发布 → LEAST(10, COALESCE(NULL,10))=10，可 A 从没重算过日 3
//	→ 快路径带着旧桶回答日 3：8.75 / 原查 16.5
//
// 串行化之后这个时序在第一步就断开：B 拿不到锁，这一拍直接跳过，日 3 的脏标记
// 一直留到 A 发布之后（A 只会发布到 LEAST(目标, 脏日)），下一拍再从日 3 重建。
// 单槽语义随之重新成立：任何失效都发生在持有者眼皮底下，不会被别人清掉。
//
// 锁用会话级 pg_try_advisory_lock：Sync 的 register / 重算 / publish 三条语句
// 之间不能持有状态行的 FOR UPDATE —— 那会让 usage_logs 的写入在整段重建期间
// 阻塞在失效函数的 FOR KEY SHARE 上。改用构建锁把并发挡在门外，状态行锁仍只
// 存在于单条语句内。
const (
	keyDailyRollupBuildLockSQL        = "SELECT pg_try_advisory_lock(hashtext('usage_key_daily_rollups:build'))"
	keyDailyRollupBuildUnlockSQL      = "SELECT pg_advisory_unlock(hashtext('usage_key_daily_rollups:build'))"
	keyModelDailyRollupBuildLockSQL   = "SELECT pg_try_advisory_lock(hashtext('usage_key_model_daily_rollups:build'))"
	keyModelDailyRollupBuildUnlockSQL = "SELECT pg_advisory_unlock(hashtext('usage_key_model_daily_rollups:build'))"

	// keyRollupBuildLockWait 是全量回填等待构建锁的上限。回填是显式运维动作，
	// 跳过一拍会被误读成「已经做完了」，所以这里等而不是跳过；超过上限就报错，
	// 让调用方看到「另一轮重建还在跑」而不是一个静默的 0 分片。
	keyRollupBuildLockWait  = time.Minute
	keyRollupBuildLockRetry = 250 * time.Millisecond
)

// keyRollupBuildLock 描述一把构建锁的 SQL 与拿不到时的策略。
type keyRollupBuildLock struct {
	acquireSQL string
	releaseSQL string
	// wait=true：拿不到就等（回填）；false：拿不到就跳过这一拍（周期 Sync）。
	wait bool
}

var (
	keyDailyRollupSyncLock     = keyRollupBuildLock{acquireSQL: keyDailyRollupBuildLockSQL, releaseSQL: keyDailyRollupBuildUnlockSQL}
	keyDailyRollupBackfillLock = keyRollupBuildLock{acquireSQL: keyDailyRollupBuildLockSQL, releaseSQL: keyDailyRollupBuildUnlockSQL, wait: true}
	keyModelRollupSyncLock     = keyRollupBuildLock{acquireSQL: keyModelDailyRollupBuildLockSQL, releaseSQL: keyModelDailyRollupBuildUnlockSQL}
	keyModelRollupBackfillLock = keyRollupBuildLock{acquireSQL: keyModelDailyRollupBuildLockSQL, releaseSQL: keyModelDailyRollupBuildUnlockSQL, wait: true}
)

// withKeyRollupBuildLock 在构建锁保护下执行 fn；拿不到锁时按 lock.wait 决定
// 等待还是跳过（跳过时 fn 不执行，返回 nil）。
//
// db 为 nil 时直接执行 fn：仓储是被注入的桩 / 测试包装器时没有真实连接池，
// 也就没有并发的第二个构建者可挡，这时候加锁只是空转。
func withKeyRollupBuildLock(ctx context.Context, db *sql.DB, lock keyRollupBuildLock, fn func() error) error {
	if db == nil {
		return fn()
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("获取汇总构建锁连接: %w", err)
	}
	locked, err := acquireKeyRollupBuildLock(ctx, conn, lock)
	if err != nil {
		// 查询出错时服务端可能已经授予锁，丢弃该物理连接以免锁随连接回到池里。
		discardKeyRollupLockConn(conn)
		return err
	}
	if !locked {
		return conn.Close()
	}
	defer releaseKeyRollupBuildLock(conn, lock)
	return fn()
}

func acquireKeyRollupBuildLock(ctx context.Context, conn *sql.Conn, lock keyRollupBuildLock) (bool, error) {
	deadline := time.Now().Add(keyRollupBuildLockWait)
	for {
		var locked bool
		if err := scanSingleRow(ctx, conn, lock.acquireSQL, nil, &locked); err != nil {
			return false, fmt.Errorf("获取汇总构建锁: %w", err)
		}
		if locked {
			return true, nil
		}
		if !lock.wait {
			return false, nil
		}
		if !time.Now().Before(deadline) {
			return false, fmt.Errorf("等待汇总构建锁超过 %s：另一轮重建仍在进行", keyRollupBuildLockWait)
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(keyRollupBuildLockRetry):
		}
	}
}

// releaseKeyRollupBuildLock 释放构建锁；解锁失败时丢弃物理连接，由服务端随
// 会话结束释放锁，避免锁跟着连接回到连接池。
func releaseKeyRollupBuildLock(conn *sql.Conn, lock keyRollupBuildLock) {
	unlockCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var unlocked bool
	if err := scanSingleRow(unlockCtx, conn, lock.releaseSQL, nil, &unlocked); err != nil || !unlocked {
		discardKeyRollupLockConn(conn)
		return
	}
	_ = conn.Close()
}

func discardKeyRollupLockConn(conn *sql.Conn) {
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	_ = conn.Close()
}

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
//  5. 发布是 CAS：只在本轮登记时的 closed_before 仍然是当前值时推进水位。
//     并发失效把水位退回之后，过期发布的整条 UPDATE 不生效（见
//     keyUsageDailyPublishSQL）。加上下面的构建锁，两张表各自只有一个构建者，
//     登记用的单槽脏标记（building_until / build_dirty_from）才重新成立。
type usageKeyDailyRollupRepository struct {
	sql sqlExecutor
	// lockDB 是取构建锁用的连接池；只有仓储由真实 *sql.DB 构造时才有值。
	// 注入式包装器（测试闸门、只读桩）没有独立连接池，构建锁退化为空操作 ——
	// 那条路径上防止陈旧发布的是发布语句自身的 CAS，与锁无关。
	lockDB *sql.DB
}

// NewUsageKeyDailyRollupRepository 创建键日汇总仓储。
func NewUsageKeyDailyRollupRepository(db *sql.DB) service.UsageKeyDailyRollupRepository {
	if db == nil {
		return nil
	}
	repo := newUsageKeyDailyRollupRepositoryWithSQL(db)
	repo.lockDB = db
	return repo
}

func newUsageKeyDailyRollupRepositoryWithSQL(sqlq sqlExecutor) *usageKeyDailyRollupRepository {
	return &usageKeyDailyRollupRepository{sql: sqlq}
}

// Sync 把 closed_before 之后、今日之前的用量发布进 usage_key_daily。
//
// 每次只重算 [closed_before, todayStart) 这一段：已发布的日不重复扫。正常情况
// 下这段只有昨天一天；源表变更把水位退回之后，这段会覆盖被退回的每一天。
//
// 三步：登记 → 重算 → 发布。登记把 building_until 推到今天，此后落在今天之前的
// 源记录变更会被 929 的失效函数记进 build_dirty_from；发布只推进到
// LEAST(今天, build_dirty_from)。没有这一步，重算期间别的会话回退的日会被这次
// 发布直接盖掉 —— 快路径从此带着旧桶回答那个日（复审反例：快 8.75 / 原查 16.5）。
//
// 整段在构建锁下执行：building_until / build_dirty_from 是单槽，只在一个构建者
// 时语义才成立（见 keyDailyRollupBuildLockSQL 的说明）。拿不到锁说明有另一轮
// 重建在跑，这一拍直接跳过（返回 nil），下一拍再来。
func (r *usageKeyDailyRollupRepository) Sync(ctx context.Context, now time.Time) error {
	if r == nil || r.sql == nil {
		return nil
	}
	return withKeyRollupBuildLock(ctx, r.lockDB, keyDailyRollupSyncLock, func() error {
		return r.syncLocked(ctx, now)
	})
}

// syncLocked 是 Sync 的实际工作，调用方必须已经持有构建锁。
func (r *usageKeyDailyRollupRepository) syncLocked(ctx context.Context, now time.Time) error {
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

	startDate, epoch, err := r.registerBuild(ctx, todayDate, timezoneName)
	if err != nil {
		return err
	}
	if startDate == "" {
		return nil
	}

	rebuildStart, err := service.ParseGroupUsageDate(startDate)
	if err != nil {
		return fmt.Errorf("解析键日汇总重建起点 %q: %w", startDate, err)
	}

	// 该日之后的桶全部作废重算。带 day 下界，避免无谓的全表扫描。
	// 清掉的都是 >= closed_before 的日，读者本来就不信任它们，所以没有中间态。
	if _, err := r.sql.ExecContext(ctx, `
		DELETE FROM usage_key_daily
		WHERE day >= $1::date AND day < $2::date
	`, startDate, todayDate); err != nil {
		return fmt.Errorf("清理键日汇总日桶: %w", err)
	}

	if _, err := r.sql.ExecContext(ctx, keyUsageDailyUpsertSQL,
		rebuildStart.UTC(), todayStart.UTC(), timezoneName); err != nil {
		return fmt.Errorf("重建键日汇总日桶: %w", err)
	}

	if err := r.publish(ctx, todayDate, epoch); err != nil {
		return err
	}
	return nil
}

// registerBuild 登记本轮重建，返回起始本地日与登记时的失效 epoch。
//
// 返回的 startDate 为空表示今天以前都已发布（稳态，无需重算）。epoch 是本轮
// 快照的世代号：发布语句要求它仍然是当前值，否则整条 no-op（见 publish）。
//
// 登记与失效共用状态行上的锁：失效函数取 FOR KEY SHARE，登记取 FOR UPDATE，
// 所以每次源记录变更要么先于登记提交（被本轮重算的快照看到），要么看到登记
// （记进 build_dirty_from 并 bump epoch）。两种之外没有第三种可能。
func (r *usageKeyDailyRollupRepository) registerBuild(ctx context.Context, todayDate, timezoneName string) (string, int64, error) {
	var startDate *string
	var epoch int64
	err := scanSingleRow(ctx, r.sql,
		`SELECT start_date::text, invalidation_epoch FROM register_key_usage_daily_rollup_build($1::date, $2)`,
		[]any{todayDate, timezoneName}, &startDate, &epoch)
	if errors.Is(err, sql.ErrNoRows) {
		// 稳态分支（register_... 里的 `RETURN;`）一行都不返回，不是错误。
		return "", 0, nil
	}
	if err != nil {
		return "", 0, fmt.Errorf("登记键日汇总重建: %w", err)
	}
	if startDate == nil {
		return "", 0, nil
	}
	return *startDate, epoch, nil
}

// registerBackfill 登记一次全量回填，返回登记时的失效 epoch。
//
// 它比 registerBuild 多做一件关键的事：把 closed_before 退到重建下界，使整段在
// 回填期间不可信。回填是「先删旧桶、再逐块写入、逐块提交」，若水位仍停在回填前
// 的高位，从删完旧桶到写完最后一块之间读侧会看到半成品（复审实测：回填前
// 8.75/8.75，写完第一块 7.5/8.75 且 model_stats 少 yesterday）。
func (r *usageKeyDailyRollupRepository) registerBackfill(ctx context.Context, floorDate, targetDate string) (int64, error) {
	var epoch int64
	if err := scanSingleRow(ctx, r.sql,
		`SELECT invalidation_epoch FROM register_key_usage_daily_rollup_backfill($1::date, $2::date)`,
		[]any{floorDate, targetDate}, &epoch); err != nil {
		return 0, fmt.Errorf("登记键日汇总全量回填: %w", err)
	}
	return epoch, nil
}

// keyUsageDailyPublishSQL 是唯一一处推进发布水位的地方。
//
// closed_before 只能推进到 LEAST(本轮目标, build_dirty_from)：重算期间被别的
// 会话改脏的日（build_dirty_from 及之后）这一轮的快照不可信，必须留给下一轮。
// 直接写目标日期会把并发失效盖掉，那正是复审第一组反例。
//
// 但只看 build_dirty_from 还不够：它是一对共享单槽，会被下一个登记者清成 NULL，
// 而这条 UPDATE 只按 id = 1 定位 —— 于是「A 已重算待发布 → 更早日被更正 →
// B 登记清空脏标记 → A 发布」这条时序里，A 会把水位推过它从没重算过的日。
//
// 所以加两道：应用侧的构建锁挡掉并发构建者（单槽语义因此重新成立），以及这条
// 语句自身的 epoch CAS —— 只在失效 epoch 仍是登记时读到的那一代时才发布。
// 任何一个失效函数动过状态行都会 bump epoch，过期发布整条 UPDATE 不生效，
// 水位留在失效函数写下的更早日期，等下一轮重建。CAS 是唯一能穿过 SQL 注入式
// 包装器（测试闸门、只读桩）生效的那道，所以即使构建锁退化也不能少了它。
const keyUsageDailyPublishSQL = `
UPDATE usage_key_daily_state
SET closed_before = LEAST($1::date, COALESCE(build_dirty_from, $1::date)),
    building_until = NULL,
    build_dirty_from = NULL,
    timezone_name = $2,
    updated_at = now()
WHERE id = 1
  AND invalidation_epoch = $3
`

// publish 在 epoch CAS 保护下推进水位。
//
// expectedEpoch 是本轮登记时读到的失效 epoch。若此刻状态行的 epoch 已经变了，
// 说明这段时间里有失效函数改过更早的日，而本轮快照里那些日的桶是旧的 ——
// 发布必须整条 no-op，让水位停在失效函数写下的日期。
//
// 不满足条件时返回 nil（不是错误）：这不是失败，是「本轮结果已过期，下一轮
// 重建」，与拿不到构建锁跳过一拍同语义。
func (r *usageKeyDailyRollupRepository) publish(ctx context.Context, targetDate string, expectedEpoch int64) error {
	if _, err := r.sql.ExecContext(ctx, keyUsageDailyPublishSQL, targetDate, service.GroupUsageTimezoneName(), expectedEpoch); err != nil {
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
//
// 语义是「以 usage_logs 为准重建这个区间」，所以区间内的旧日桶必须先删掉再写：
// 只 upsert 仍有源行的分组，会把已经被清空的那一天的旧桶永远留在表里
// （复审反例：删掉昨天唯一的日志后回填，快 8.75 / 原查 7.5）。
//
// 两个硬要求：
//
//  1. 分块期间不得露出半成品。登记时就把 closed_before 退到重建下界
//     （registerBackfill），整段在回填期间不可信，读侧回落 raw（慢但正确）；
//     最后用一次发布推回去。中断后重跑同理：水位已经在地板上，重新推到正确
//     位置即可，不需要额外恢复逻辑。
//  2. 空源必须与 raw 一致。源表一条记录都没有时，先删桶再收尾 —— 反过来
//     （先发布再 return）会让旧桶原封不动留着，快路径继续返回已删除的费用
//     （复审反例：按行删光后回填返回成功，快 2.5 / 原查 0）。
//
// 整段在构建锁下执行，且等待而不是跳过：回填是显式运维动作，跳过一拍会被误读
// 成「已经做完了」。
func (r *usageKeyDailyRollupRepository) BackfillAll(ctx context.Context, chunkDays int) (int, error) {
	if r == nil || r.sql == nil {
		return 0, nil
	}
	if chunkDays <= 0 {
		chunkDays = 7
	}
	chunks := 0
	err := withKeyRollupBuildLock(ctx, r.lockDB, keyDailyRollupBackfillLock, func() error {
		var err error
		chunks, err = r.backfillLocked(ctx, chunkDays)
		return err
	})
	return chunks, err
}

// backfillLocked 是 BackfillAll 的实际工作，调用方必须已经持有构建锁。
func (r *usageKeyDailyRollupRepository) backfillLocked(ctx context.Context, chunkDays int) (int, error) {
	timezoneName := service.GroupUsageTimezoneName()
	todayStart := service.GroupUsageTodayStart(time.Now())
	todayDate := service.GroupUsageDate(todayStart)

	// 保留下界的本地日：更早的桶对应的 raw 已被保留期删除，既不参与任何可读
	// 窗口，也不该被这次回填抹掉（抹掉只会让累计段少算）。
	var retainedDate string
	if err := scanSingleRow(ctx, r.sql, `
		SELECT (retained_from AT TIME ZONE $1::text)::date::text
		FROM usage_key_daily_state WHERE id = 1
	`, []any{timezoneName}, &retainedDate); err != nil {
		return 0, fmt.Errorf("读取键日汇总保留下界: %w", err)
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
	// 读侧拿 MIN(day) 与 MIN(created_at) 现比，从此判定「汇总表覆盖不全」而一直
	// 回落，快路径等于失效。全量回填写入前的这段删除，语义就是「以 usage_logs
	// 为准把这个 key 所有可读日重建一遍」。
	//
	// 不设上界：未来日的桶同样没有源行可重建，留着只会让水位/最早日判定失真。
	if _, err := r.sql.ExecContext(ctx, `
		DELETE FROM usage_key_daily
		WHERE day >= $1::date
	`, retainedDate); err != nil {
		return 0, fmt.Errorf("清理键日汇总日桶: %w", err)
	}

	var earliest, latest sql.NullTime
	if err := scanSingleRow(ctx, r.sql,
		`SELECT MIN(created_at), MAX(created_at) FROM usage_logs`, nil,
		&earliest, &latest); err != nil {
		return 0, fmt.Errorf("读取用量时间范围: %w", err)
	}

	// 源表为空：桶已经在上面的 DELETE 里清干净，这里只需把水位推回今天
	// （发布同时清掉 building_until），快/慢从此都返回 0。
	//
	// 注意顺序：先删桶再发布。旧实现在这个分支上先发布再 return，旧桶原封不动
	// 留着，于是「按行删光 usage_logs 后回填」会把已删除的历史费用复活。
	if !earliest.Valid || !latest.Valid {
		if err := r.publish(ctx, todayDate, epoch); err != nil {
			return 0, err
		}
		return 0, nil
	}

	cursor := service.GroupUsageTodayStart(earliest.Time)
	end := service.GroupUsageTodayStart(latest.Time.Add(24 * time.Hour))
	// 上限不能超过「今天零点」：closed_before 是「已发布日的右开边界」，越过
	// 今天会让 readState 的 `closedBefore > todayDate` 防御判定成立，整个汇总表
	// 被判为无效 —— 回填反而把快路径关掉了。生产库的 MAX(created_at) 就是今天。
	if end.After(todayStart) {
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

	if err := r.publish(ctx, service.GroupUsageDate(end), epoch); err != nil {
		return chunks, err
	}
	return chunks, nil
}
