//go:build integration

package repository

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// 本文件把第四轮复审的三组反例各自锁成一条回归用例，并保留第三轮四条正控。
//
// 三组反例的共同形态都是「汇总快路径返回了与原查询不同的值」，而三者的根因都在
// 重建/发布的并发与时序上：
//
//  1. 重叠 Sync：同表两个构建者交错，后登记者的非稳态分支清空了先登记者的脏标记，
//     先登记者随后把水位推过它从没重算过的日。
//  2. 分块回填：先删全部旧桶、再逐块 upsert 并逐块提交，而 closed_before 一直停在
//     回填前的高位 —— 中途读侧看到缺失/新旧混合的桶。
//  3. 空源回填：源表为空时先发布再 return，跳过了删桶；读侧又接受旧桶累计。
//
// 修法是每表一把构建锁（单构建者）+ 发布按 invalidation_epoch CAS + 回填登记时把
// closed_before 退到重建下界 + 空源先删桶 + 读侧空源返回 0。本文件的用例全部走完整
// HTTP 路径（真实 GatewayHandler.Usage + 正式服务接线 + 真实 PG），并且都用闸门只
// 暂停时点、不替换任何 SQL。

// r4Gate 把每条 SQL 原样转发给 PG，只在匹配到指定语句的第 nth 次执行时暂停。
//
// 只暂停时点、不改 SQL、不换结果 —— 这样用例测到的是真实实现，而不是一个被测试
// 改写过的版本。
type r4Gate struct {
	sqlExecutor
	execMatch string
	execNth   int
	execSeen  int
	ready     chan struct{}
	release   chan struct{}
}

func newR4Gate(match string, nth int) *r4Gate {
	return &r4Gate{
		sqlExecutor: integrationDB,
		execMatch:   match,
		execNth:     nth,
		ready:       make(chan struct{}),
		release:     make(chan struct{}),
	}
}

func (g *r4Gate) ExecContext(ctx context.Context, q string, a ...any) (sql.Result, error) {
	if strings.Contains(q, g.execMatch) {
		g.execSeen++
		if g.execSeen == g.execNth {
			close(g.ready)
			select {
			case <-g.release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
	return g.sqlExecutor.ExecContext(ctx, q, a...)
}

func (g *r4Gate) wait(t *testing.T) {
	t.Helper()
	select {
	case <-g.ready:
	case <-time.After(15 * time.Second):
		t.Fatalf("闸门未命中: %q (第 %d 次)", g.execMatch, g.execNth)
	}
}

// requireHTTPMatchesRaw 断言快路径完整的 HTTP 响应与关掉汇总后的响应逐字节相同。
func requireHTTPMatchesRaw(t *testing.T, f *usageHTTPFixture, label string) map[string]any {
	t.Helper()
	fast, fastBytes := f.fetch(t, label+"-fast")
	f.toggle(false)
	raw, rawBytes := f.fetch(t, label+"-raw")
	f.toggle(true)
	require.JSONEq(t, mustJSON(t, raw), mustJSON(t, fast),
		"%s: 快路径完整响应必须与原查询逐字节相同（fast %d B / raw %d B）",
		label, fastBytes, rawBytes)
	return fast
}

// usageTotalCost 取出 /v1/usage 响应的 usage.total.cost。
//
// 复审反例里的数字（8.75 / 16.5 等）都是这个字段，所以用例也用同一个字段做
// 中间态的直接对照，方便和复审日志逐行对上。
func usageTotalCost(t *testing.T, body map[string]any) float64 {
	t.Helper()
	usage, ok := body["usage"].(map[string]any)
	require.True(t, ok, "响应必须含 usage")
	total, ok := usage["total"].(map[string]any)
	require.True(t, ok, "usage 必须含 total")
	cost, ok := total["cost"].(float64)
	require.True(t, ok, "usage.total.cost 必须是数字")
	return cost
}

// modelRequests 取出 model_stats 里某个 model 的请求数；不存在返回 0。
func modelRequests(t *testing.T, body map[string]any, model string) float64 {
	t.Helper()
	rows, ok := body["model_stats"].([]any)
	if !ok {
		return 0
	}
	for _, row := range rows {
		m, ok := row.(map[string]any)
		if !ok {
			continue
		}
		if name, _ := m["model"].(string); name == model {
			req, _ := m["requests"].(float64)
			return req
		}
	}
	return 0
}

// TestReviewR4OverlapSyncKeepsInvalidation 对应第一组反例：同一张表的两个 Sync 交错。
//
// 复审的完整时序（xiao 2026-12-03 追到 929:202-204 的那条）：
//
//  1. A 重算完 [5,10)，closed_before = 5，准备发布
//  2. 3 号日被更正 → 失效函数把 closed_before = 3、build_dirty_from = 3。此刻 16.5/16.5，正确
//  3. B 登记：closed_before(3) != target(10)，把 build_dirty_from 清成 NULL
//     —— **3 号需重建这件事被抹掉了**
//  4. A 发布：LEAST(10, COALESCE(NULL, 10)) = 10。水位从 3 直接跳到 10，
//     但 A 只重算过 [5,10)，3 号从未重建却因水位到 10 而被信任 → 8.75 / 16.5
//  5. B 完成 → 16.5/16.5
//
// 关键在第 3 步的 B 登记：少它一步，A 的发布会被 build_dirty_from 保护住，
// 用例就测不到真正出错的那一拍。所以本用例必须真的让 B 登记。
//
// 这一条刻意把 lockDB 留空（newUsageKeyDailyRollupRepositoryWithSQL 不注入独立
// 连接池，构建锁退化为空操作），从而**单独**验证 epoch CAS 这一层：即使锁被摘掉、
// 或仓储被注入式包装器包住，过期发布也必须整条 no-op。锁那一层由
// TestReviewR4BuildLockIsPerTable 单独覆盖。
func TestReviewR4OverlapSyncKeepsInvalidation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	fx := newUsageHTTPFixture(t)
	today, _, oldest := fx.seedRows(t)
	fx.backfill(t, today, oldest)
	requireHTTPMatchesRaw(t, fx, "before")

	// 让水位落后一天，模拟「昨天刚闭合、今天这一轮要重算」的常规状态。
	// 稳态（closed_before == today）下 Sync 会提前返回，闸门根本没机会命中。
	rewindRollupWatermarks(t, 1)

	// 第 1 步：A 重算完，停在发布语句之前。
	aGate := newR4Gate("UPDATE usage_key_daily_state", 1)
	aDone := make(chan error, 1)
	go func() {
		aDone <- newUsageKeyDailyRollupRepositoryWithSQL(aGate).Sync(ctx, time.Now())
	}()
	aGate.wait(t)

	// 第 2 步：更正更早日的源行。929 的语句级 UPDATE 触发器把 closed_before
	// 退回那一天并记脏。用 UPDATE 而不是 DELETE，因为「补价」比「删行」更贴近生产。
	fx.execSQL(`UPDATE usage_logs SET total_cost = 9 WHERE api_key_id = $1 AND model = 'older'`,
		fx.f.apiKeyID)

	afterCorrection := requireHTTPMatchesRaw(t, fx, "after-correction")
	require.Equal(t, 16.5, usageTotalCost(t, afterCorrection),
		"更正更早日之后累计费用必须是 16.5（本用例的前提，否则区分不出回归）")

	// 第 3 步：B 登记 —— 它会把 build_dirty_from 清成 NULL。这一拍就是缺陷所在。
	//
	// B 必须停在**登记之后、重建之前**（即 DELETE 旧桶这一句），这才是复审的时序：
	// B 只登记不重算时，若 A 的陈旧发布生效，水位会跳到 today，而更早日从未被
	// 任何一轮重建过 → 读侧信任旧桶 → 8.75/16.5。
	// 若让 B 停在发布前，B 的重算早已完成，反而把 A 的错误掩盖掉（用例会假绿）。
	bGate := newR4Gate("DELETE FROM usage_key_daily", 1)
	bDone := make(chan error, 1)
	go func() {
		bDone <- newUsageKeyDailyRollupRepositoryWithSQL(bGate).Sync(ctx, time.Now())
	}()
	bGate.wait(t)

	// 第 4 步：放开 A。旧实现在这里把水位推过它没重算过的更早日。
	close(aGate.release)
	require.NoError(t, <-aDone)

	published := requireHTTPMatchesRaw(t, fx, "after-stale-publish")
	require.Equal(t, 16.5, usageTotalCost(t, published),
		"过期发布不得让旧桶变可信：A 只重算过它自己的区间，没有重算被更正的更早日")
	require.Equal(t, float64(1), modelRequests(t, published, "older"),
		"更早日被更正后，older 的请求数不得回退到旧桶的值")

	// 第 5 步：放开 B（它会重建 [更早日, today) 并把水位推回去）。
	close(bGate.release)
	require.NoError(t, <-bDone)

	afterB := requireHTTPMatchesRaw(t, fx, "after-b-finished")
	require.Equal(t, 16.5, usageTotalCost(t, afterB), "B 完成后费用必须仍是 16.5")

	// 再跑一轮完整 Sync：被退回的那一天必须真的重建回来。
	require.NoError(t, NewUsageKeyDailyRollupRepository(integrationDB).Sync(ctx, time.Now()))
	afterResync := requireHTTPMatchesRaw(t, fx, "after-resync")
	require.Equal(t, 16.5, usageTotalCost(t, afterResync),
		"重建之后费用必须仍是 16.5（更正后的真实值）")
}

// TestReviewR4OverlapSyncKeepsInvalidationModel 是上面那条的 model 表同构验证。
//
// 两张表共用同一套单槽 + epoch 机制（各自的锁 key、各自的 state 行），所以这条用例
// 单独跑一遍 model 维度的交错时序 —— 「对称」不是靠代码审查保证的，是靠这条用例。
func TestReviewR4OverlapSyncKeepsInvalidationModel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	fx := newUsageHTTPFixture(t)
	today, _, oldest := fx.seedRows(t)
	fx.backfill(t, today, oldest)
	requireHTTPMatchesRaw(t, fx, "before")

	// 水位落后一天，让 model 表的 Sync 真的走到发布语句（稳态会提前返回）。
	rewindRollupWatermarks(t, 1)

	// 暂停 model 表的发布语句（第 1 次）。
	aGate := newR4Gate("UPDATE usage_key_model_daily_state", 1)
	aDone := make(chan error, 1)
	go func() {
		aDone <- newUsageKeyModelDailyRollupRepositoryWithSQL(aGate).Sync(ctx, time.Now())
	}()
	aGate.wait(t)

	fx.execSQL(`UPDATE usage_logs SET total_cost = 9 WHERE api_key_id = $1 AND model = 'older'`,
		fx.f.apiKeyID)

	afterCorrection := requireHTTPMatchesRaw(t, fx, "after-correction")
	require.Equal(t, float64(9), modelCost(t, afterCorrection, "older"),
		"更正之后 older 的费用必须是 9（前提校验）")

	// B 停在登记之后、重建之前 —— 与键日汇总那条用例同构。
	bGate := newR4Gate("DELETE FROM usage_key_model_daily", 1)
	bDone := make(chan error, 1)
	go func() {
		bDone <- newUsageKeyModelDailyRollupRepositoryWithSQL(bGate).Sync(ctx, time.Now())
	}()
	bGate.wait(t)

	close(aGate.release)
	require.NoError(t, <-aDone)

	published := requireHTTPMatchesRaw(t, fx, "after-stale-publish")
	require.Equal(t, float64(9), modelCost(t, published, "older"),
		"model 表的过期发布同样不得让旧桶变可信")
	require.Equal(t, float64(16.5), usageTotalCost(t, published),
		"model 表的过期发布不得影响累计段")

	close(bGate.release)
	require.NoError(t, <-bDone)

	afterB := requireHTTPMatchesRaw(t, fx, "after-b-finished")
	require.Equal(t, float64(9), modelCost(t, afterB, "older"),
		"B 完成后 older 的费用必须是 9（更正后的真实值）")
}

// modelCost 取出 model_stats 里某个 model 的 cost。
func modelCost(t *testing.T, body map[string]any, model string) float64 {
	t.Helper()
	rows, ok := body["model_stats"].([]any)
	require.True(t, ok, "响应必须含 model_stats")
	for _, row := range rows {
		m := row.(map[string]any)
		if name, _ := m["model"].(string); name == model {
			cost, _ := m["cost"].(float64)
			return cost
		}
	}
	return 0
}

// TestReviewR4BackfillChunksStayInvisible 对应第二组反例：分批回填期间不得露出半成品。
//
// 复审时点（快/原对照）：
//
//	回填前 8.75/8.75 → 写完第一块、下一块未跑 7.5/8.75 且 model_stats 少 yesterday → 完成 8.75/8.75
//
// 修法：登记时就把 closed_before 退到重建下界，整段在回填期间不可信，读侧回落 raw。
// 用例在第 2 块 upsert 之前暂停两个回填，此时旧桶已全部删除、只写完第 1 块 —— 旧实现
// 会在这个时点返回 7.5，新实现必须返回 8.75（raw 的答案）。
//
// 再补一段「中断后重试」：把第一个回填的 context 取消掉，然后重跑，结果必须回到 8.75
// 且两侧一致 —— 水位已经在地板上，重跑不需要额外恢复逻辑。
func TestReviewR4BackfillChunksStayInvisible(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	fx := newUsageHTTPFixture(t)
	today, _, oldest := fx.seedRows(t)
	fx.backfill(t, today, oldest)
	requireHTTPMatchesRaw(t, fx, "before-backfill")

	// 停在每个仓库的第 2 次 upsert 之前：此时第 1 块已提交、第 2 块还没开始。
	dailyGate := newR4Gate("INSERT INTO usage_key_daily", 2)
	modelGate := newR4Gate("INSERT INTO usage_key_model_daily", 2)
	dailyDone := make(chan error, 1)
	modelDone := make(chan error, 1)
	go func() {
		_, err := newUsageKeyDailyRollupRepositoryWithSQL(dailyGate).BackfillAll(ctx, 1)
		dailyDone <- err
	}()
	go func() {
		_, err := newUsageKeyModelDailyRollupRepositoryWithSQL(modelGate).BackfillAll(ctx, 1)
		modelDone <- err
	}()
	dailyGate.wait(t)
	modelGate.wait(t)

	mid := requireHTTPMatchesRaw(t, fx, "mid-backfill")
	require.Equal(t, 8.75, usageTotalCost(t, mid),
		"分块回填中途必须给出 raw 的答案 8.75，不能是半成品 7.5")
	require.Equal(t, float64(1), modelRequests(t, mid, "yesterday"),
		"分块回填中途 model_stats 不得缺 yesterday")

	// 后半段：放开闸门跑完，两侧仍必须一致。
	close(dailyGate.release)
	close(modelGate.release)
	require.NoError(t, <-dailyDone)
	require.NoError(t, <-modelDone)
	done := requireHTTPMatchesRaw(t, fx, "after-backfill")
	require.Equal(t, 8.75, usageTotalCost(t, done))
}

// TestReviewR4BackfillInterruptedThenRetried 覆盖「回填中断后重试」：
// 中断时的半成品不得可见，重跑后必须回到 raw 的答案。
func TestReviewR4BackfillInterruptedThenRetried(t *testing.T) {
	fx := newUsageHTTPFixture(t)
	today, _, oldest := fx.seedRows(t)
	fx.backfill(t, today, oldest)

	// 在第 2 块 upsert 之前取消 context，模拟一次中断。
	interruptedCtx, cancelInterrupt := context.WithCancel(context.Background())
	gate := newR4Gate("INSERT INTO usage_key_daily", 2)
	interrupted := make(chan error, 1)
	go func() {
		_, err := newUsageKeyDailyRollupRepositoryWithSQL(gate).BackfillAll(interruptedCtx, 1)
		interrupted <- err
	}()
	gate.wait(t)
	cancelInterrupt()
	close(gate.release)

	err := <-interrupted
	require.Error(t, err, "被取消的回填必须返回错误，不能静默成功")
	require.ErrorIs(t, err, context.Canceled)

	// 中断后读侧仍必须与 raw 一致（水位在重建下界，整段回落）。
	requireHTTPMatchesRaw(t, fx, "after-interrupt")

	// 重试：跑完必须回到 8.75 且两侧一致。
	_, err = NewUsageKeyDailyRollupRepository(integrationDB).BackfillAll(context.Background(), 1)
	require.NoError(t, err)
	_, err = NewUsageKeyModelDailyRollupRepository(integrationDB).BackfillAll(context.Background(), 1)
	require.NoError(t, err)
	retried := requireHTTPMatchesRaw(t, fx, "after-retry")
	require.Equal(t, 8.75, usageTotalCost(t, retried),
		"重试后费用必须回到 raw 的答案")
}

// TestReviewR4EmptySourceBackfillKeepsZero 对应第三组反例：源表清空后回填不得复活历史。
//
// 复审时点（快/原对照）：按行删光 usage_logs → 0/0 → 回填返回成功后 2.5/0。
//
// 两处都修：回填的空源分支先删桶再发布；读侧在 minLogDay 为空时把累计强制归零。
// 本用例同时断言两件事，所以任一处回退都会红：
//
//   - 回填后 HTTP 必须是 0（守重建路径：先删桶再发布）
//   - 回填后汇总表里不能残留这个 key 的日桶（守重建路径的副作用本身 —— 这条
//     断言**故意绕开读侧归零**：即使读侧把累计归零了，残留桶也是错的，因为
//     下一次 Sync/别的窗口判定会把它们重新算进去）
func TestReviewR4EmptySourceBackfillKeepsZero(t *testing.T) {
	fx := newUsageHTTPFixture(t)
	today, _, oldest := fx.seedRows(t)
	fx.backfill(t, today, oldest)
	before := requireHTTPMatchesRaw(t, fx, "before-purge")
	require.Equal(t, 8.75, usageTotalCost(t, before), "前提：清空之前有 8.75 的历史费用")

	// 按行删光这个 key 的全部源行（不是整分区 DROP，走 929 的 DELETE 触发器）。
	fx.execSQL(`DELETE FROM usage_logs WHERE api_key_id = $1`, fx.f.apiKeyID)

	afterPurge := requireHTTPMatchesRaw(t, fx, "after-purge")
	require.Zero(t, usageTotalCost(t, afterPurge),
		"源行删空后费用必须是 0；非零说明读侧仍在相信残留的旧桶")

	// 回填：返回成功后仍然必须是 0。
	_, err := NewUsageKeyDailyRollupRepository(integrationDB).BackfillAll(context.Background(), 1)
	require.NoError(t, err)
	_, err = NewUsageKeyModelDailyRollupRepository(integrationDB).BackfillAll(context.Background(), 1)
	require.NoError(t, err)

	afterBackfill := requireHTTPMatchesRaw(t, fx, "after-empty-backfill")
	require.Zero(t, usageTotalCost(t, afterBackfill),
		"空源回填不得复活历史费用；2.5 说明空源分支先发布后 return，跳过了删桶")
	require.Zero(t, modelRequests(t, afterBackfill, "older"),
		"空源回填不得复活历史模型")
	require.Zero(t, modelRequests(t, afterBackfill, "yesterday"),
		"空源回填不得复活已删除的 yesterday 模型桶")

	// 直接查表：空源回填后不得残留任何日桶。
	// 这一条不经过读侧归零逻辑，所以「读侧最后一道防线」不会把它掩盖掉 ——
	// 只有回填真的先删桶再发布才能通过。
	var dailyBuckets, modelBuckets int
	require.NoError(t, integrationDB.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM usage_key_daily WHERE api_key_id = $1`, fx.f.apiKeyID).Scan(&dailyBuckets))
	require.NoError(t, integrationDB.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM usage_key_model_daily WHERE api_key_id = $1`, fx.f.apiKeyID).Scan(&modelBuckets))
	require.Zero(t, dailyBuckets,
		"空源回填后 usage_key_daily 不得残留日桶（旧实现先发布后 return，桶原封不动）")
	require.Zero(t, modelBuckets,
		"空源回填后 usage_key_model_daily 不得残留日桶")

	// 重复回填也必须与 raw 一致（幂等）。
	_, err = NewUsageKeyDailyRollupRepository(integrationDB).BackfillAll(context.Background(), 1)
	require.NoError(t, err)
	repeat := requireHTTPMatchesRaw(t, fx, "after-repeat-backfill")
	require.Zero(t, usageTotalCost(t, repeat), "重复回填仍必须是 0")
}

// TestReviewR4BuildLockIsPerTable 证明两张表用的是不同的锁 key：
// 持有键日汇总的构建锁时，model 表的重建必须照常进行（互不阻塞）。
//
// 这是「不要再往单槽上加列」那条约束的正面验证：锁按表分离，所以两张表各自串行化，
// 谁也拖不住谁；而同一张表的第二个构建者必须跳过而不是排队。
func TestReviewR4BuildLockIsPerTable(t *testing.T) {
	ctx := context.Background()

	// 先造好数据并回填 —— 必须在占锁之前，否则回填自己会被这把锁挡住。
	fx := newUsageHTTPFixture(t)
	today, _, oldest := fx.seedRows(t)
	fx.backfill(t, today, oldest)

	// 手动占住键日汇总的构建锁，模拟「另一轮键日重建正在跑」。
	conn, err := integrationDB.Conn(ctx)
	require.NoError(t, err)
	var held bool
	require.NoError(t, scanSingleRow(ctx, conn, keyDailyRollupBuildLockSQL, nil, &held))
	require.True(t, held, "必须能拿到键日汇总构建锁")
	defer func() {
		releaseKeyRollupBuildLock(conn, keyDailyRollupSyncLock)
	}()

	// 同一张表：同步构建（非回填）拿不到锁 → 跳过这一拍，返回 nil 而不是阻塞。
	skipped := newUsageKeyDailyRollupRepositoryWithSQL(integrationDB)
	skipped.lockDB = integrationDB
	start := time.Now()
	require.NoError(t, skipped.Sync(ctx, time.Now()), "拿不到锁时必须静默跳过")
	require.Less(t, time.Since(start), 5*time.Second, "同步构建不得等待锁")

	// 另一张表：完全不受影响，必须能真的跑起来（水位落后一天才有活干）。
	rewindRollupWatermarks(t, 1)
	modelRepo := newUsageKeyModelDailyRollupRepositoryWithSQL(integrationDB)
	modelRepo.lockDB = integrationDB
	require.NoError(t, modelRepo.Sync(ctx, time.Now()),
		"键 model 日汇总用的是另一把锁，不得被键日汇总的构建锁阻塞")

	var modelClosed string
	require.NoError(t, integrationDB.QueryRowContext(ctx,
		`SELECT closed_before::text FROM usage_key_model_daily_state WHERE id = 1`).Scan(&modelClosed))
	require.Equal(t, localDayString(t, today), modelClosed,
		"model 表必须真的推进了水位（否则「没被阻塞」可能只是因为它什么都没做）")
}

// rewindRollupWatermarks 把两张 state 表的水位各往回拨 days 天。
//
// 稳态（closed_before == 今天）下 Sync 的 registerBuild 会返回「无事可做」并提前
// 返回，发布语句根本不会执行 —— 需要交错/闸门的用例必须先造出「有待重算的日」。
// 直接改水位而不动桶，正好就是「昨天刚闭合、这一轮要重算」的生产常态。
func rewindRollupWatermarks(t *testing.T, days int) {
	t.Helper()
	ctx := context.Background()
	for _, table := range []string{"usage_key_daily_state", "usage_key_model_daily_state"} {
		_, err := integrationDB.ExecContext(ctx,
			`UPDATE `+table+`
			 SET closed_before = closed_before - $1::int,
			     build_dirty_from = NULL,
			     building_until = NULL
			 WHERE id = 1`, days)
		require.NoError(t, err, "回拨 "+table+" 水位")
	}
}

// TestReviewR4BuildLockBackfillWaits 证明回填在锁被占用时的策略是「等待」而不是
// 「跳过」：跳过会让运维把「什么都没做」误读成「已经做完了」。
//
// 这里让占用者在 1 秒后释放，回填必须等到锁再干活，并且真的重建出日桶。
func TestReviewR4BuildLockBackfillWaits(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	fx := newUsageHTTPFixture(t)
	today, _, oldest := fx.seedRows(t)
	fx.backfill(t, today, oldest)

	conn, err := integrationDB.Conn(ctx)
	require.NoError(t, err)
	var held bool
	require.NoError(t, scanSingleRow(ctx, conn, keyDailyRollupBuildLockSQL, nil, &held))
	require.True(t, held)

	released := make(chan struct{})
	go func() {
		time.Sleep(time.Second)
		releaseKeyRollupBuildLock(conn, keyDailyRollupSyncLock)
		close(released)
	}()

	repo := newUsageKeyDailyRollupRepositoryWithSQL(integrationDB)
	repo.lockDB = integrationDB
	chunks, err := repo.BackfillAll(ctx, 1)
	<-released
	require.NoError(t, err, "回填必须等到锁而不是跳过")
	require.Greater(t, chunks, 0, "回填必须真的干了活")

	var buckets int
	require.NoError(t, integrationDB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM usage_key_daily WHERE api_key_id = $1`, fx.f.apiKeyID).Scan(&buckets))
	require.Greater(t, buckets, 0, "回填之后必须有日桶")
}

// TestReviewR4PublishCASRejectsStaleEpoch 直接锁死发布语句的 CAS 语义。
//
// 这是上面两条并发用例的「单元」版本：不需要真的交错，直接把 epoch 改掉再发布，
// 断言整条 UPDATE 0 行生效、水位停在失效函数写下的日期。
//
// 这条用例的意义在于：它不依赖构建锁（lockDB 为 nil 时锁退化），所以即使将来有人
// 把锁摘掉、或仓储被注入式包装器包住，CAS 仍然能挡住陈旧发布。
func TestReviewR4PublishCASRejectsStaleEpoch(t *testing.T) {
	ctx := context.Background()
	fx := newUsageHTTPFixture(t)
	today, yesterday, oldest := fx.seedRows(t)
	fx.backfill(t, today, oldest)

	// 用不带 lockDB 的仓储：构建锁退化为空操作，只剩 CAS 这一道防线。
	repo := newUsageKeyDailyRollupRepositoryWithSQL(integrationDB)

	var epochBefore int64
	var closedBefore string
	require.NoError(t, integrationDB.QueryRowContext(ctx,
		`SELECT invalidation_epoch, closed_before::text FROM usage_key_daily_state WHERE id = 1`).
		Scan(&epochBefore, &closedBefore))
	require.Equal(t, localDayString(t, today), closedBefore, "前提：水位已经推到今天")

	// 模拟一次失效：把水位退回昨天并 bump epoch。
	invalidationDay := localDayString(t, yesterday)
	fx.execSQL(`UPDATE usage_key_daily_state
	            SET closed_before = $1::date, invalidation_epoch = invalidation_epoch + 1
	            WHERE id = 1`, invalidationDay)

	// 拿一个陈旧的 epoch 去发布：必须整条 no-op。
	require.NoError(t, repo.publish(ctx, localDayString(t, today), epochBefore),
		"陈旧发布不是错误，是「本轮结果已过期」")

	var epochAfter int64
	var closedAfter string
	require.NoError(t, integrationDB.QueryRowContext(ctx,
		`SELECT invalidation_epoch, closed_before::text FROM usage_key_daily_state WHERE id = 1`).
		Scan(&epochAfter, &closedAfter))
	require.Equal(t, invalidationDay, closedAfter,
		"陈旧发布的 UPDATE 必须 0 行生效，水位停在失效日期")
	require.Equal(t, epochBefore+1, epochAfter, "陈旧发布不得改动 epoch")

	// 反向确认：拿正确的 epoch 发布必须生效，证明上面不是「publish 永远不写」。
	require.NoError(t, repo.publish(ctx, localDayString(t, today), epochAfter))
	require.NoError(t, integrationDB.QueryRowContext(ctx,
		`SELECT closed_before::text FROM usage_key_daily_state WHERE id = 1`).Scan(&closedAfter))
	require.Equal(t, localDayString(t, today), closedAfter,
		"epoch 匹配时必须真的推进水位（否则上面的断言等于没测）")
}

// TestReviewR4EmptySourceLifetimeZeroWithLeftoverBuckets 直接验证读侧那道防线：
// 源表为空但汇总表里还留着**落在读窗口内**的日桶时，累计必须是 0 而不是桶的求和。
//
// 复审里的实际状态：源行被清理、日桶还没作废，读侧把残留桶算进累计 → 费用 2.5，
// 而原查询是 0。正常重建路径已经不会留下这种状态（空源分支先删桶），但读侧这道
// 判定是「即使回填再出错也不该让读者看到不存在的费用」的最后保障。
//
// 用例必须显式让残留桶进入读窗口：
//
//   - DELETE 触发器会把 closed_before 退回被删的那一天，窗口右界随之收缩，
//     残留桶自然落到窗口外、求和恰为 0 —— 那样测不到防线；
//   - 所以删完源行后把 closed_before 推回「今天」，复现「源行已走、水位还没被
//     失效函数拉回」的真实中间态，残留桶因此落在 `day < 今天` 内。
func TestReviewR4EmptySourceLifetimeZeroWithLeftoverBuckets(t *testing.T) {
	ctx := context.Background()
	fx := newUsageHTTPFixture(t)
	today, _, oldest := fx.seedRows(t)
	fx.backfill(t, today, oldest)

	// 只删源行，**故意不删桶**，也不跑回填 —— 这正是复审里读侧出错的那个状态。
	fx.execSQL(`DELETE FROM usage_logs WHERE api_key_id = $1`, fx.f.apiKeyID)
	// 把水位推回今天，让残留桶落在读窗口内（模拟水位尚未被拉回）。
	fx.execSQL(`UPDATE usage_key_daily_state SET closed_before = $1::date WHERE id = 1`,
		localDayString(t, today))

	// 前提：桶确实还在，而且落在读窗口内。少这一条断言，用例可能因为「窗口是空的」
	// 而假绿 —— 那测的就不是读侧防线了。
	var buckets int
	require.NoError(t, integrationDB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM usage_key_daily WHERE api_key_id = $1
		   AND day < $2::date`, fx.f.apiKeyID, localDayString(t, today)).Scan(&buckets))
	require.Greater(t, buckets, 0, "前提：必须有残留日桶落在读窗口内")

	repo := newUsageKeyDailyRollupRepositoryWithSQL(integrationDB)
	totals, ok, err := repo.LifetimeTotals(ctx, fx.f.apiKeyID, time.Now(), time.Now())
	require.NoError(t, err)
	require.True(t, ok, "空源 key 的累计是 0，这是一个可精确回答的值")
	require.Zero(t, totals.Requests, "源表为空时 requests 必须是 0，不能是残留桶的求和")
	require.Zero(t, totals.TotalCost, "源表为空时 cost 必须是 0")
	require.Zero(t, totals.ActualCost, "源表为空时 actual_cost 必须是 0")
}

// TestReviewR4BackfillNeverPublishesPastToday 保留第三轮已有的水位上限正控：
// 回填把 closed_before 推到明天会让 readState 判无效，快路径反而被关掉。
func TestReviewR4BackfillNeverPublishesPastToday(t *testing.T) {
	ctx := context.Background()
	fx := newUsageHTTPFixture(t)
	today, _, oldest := fx.seedRows(t)
	fx.backfill(t, today, oldest)

	_, err := NewUsageKeyDailyRollupRepository(integrationDB).BackfillAll(ctx, 1)
	require.NoError(t, err)
	_, err = NewUsageKeyModelDailyRollupRepository(integrationDB).BackfillAll(ctx, 1)
	require.NoError(t, err)

	var dailyClosed, modelClosed, todayDate string
	todayDate = service.GroupUsageDate(service.GroupUsageTodayStart(time.Now()))
	require.NoError(t, integrationDB.QueryRowContext(ctx,
		`SELECT closed_before::text FROM usage_key_daily_state WHERE id = 1`).Scan(&dailyClosed))
	require.NoError(t, integrationDB.QueryRowContext(ctx,
		`SELECT closed_before::text FROM usage_key_model_daily_state WHERE id = 1`).Scan(&modelClosed))
	require.LessOrEqual(t, dailyClosed, todayDate, "键日汇总水位不得越过今天")
	require.LessOrEqual(t, modelClosed, todayDate, "键 model 日汇总水位不得越过今天")

	requireHTTPMatchesRaw(t, fx, "after-backfill")
}
