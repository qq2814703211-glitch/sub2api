//go:build integration

package repository

// GC320 H04/H05 补测：真实「混版桶」读取。
//
// 既有 H04 只验证了新写小时桶的总和与重跑幂等，没有覆盖「读取时同时存在旧版桶与
// 新版桶」的情况。这里的窗口固定跨日、首尾各半小时，中间三个完整小时分别放：
//
//	A+1h：旧版（sla_outcome_version=0）桶，数值被人为写成异常值 999，但该小时原始
//	      明细仍在 → 必须按当前规则从原始明细重建，绝不能照抄 999；
//	A+2h：当前版本桶，数值正常 → 原样使用；
//	A+3h：旧版桶且该小时原始明细已被清理（保留期已过/被删）→ 只能保留旧值，必须
//	      计入 sla_legacy_bucket_count 并把响应口径版本降到 0，绝不冒充新版重算。
//
// 判据：
//  1. 总览 preagg 数值 = 重建桶(来自原始明细) + 当前桶 + 保留旧桶；
//  2. 总览 raw 数值 = 三个小时全部来自原始明细（第五项作为对照组，说明差异只在
//     「明细已过期」这一小时，不是聚合算错）；
//  3. 响应携带 sla_outcome_version / sla_legacy_bucket_count / sla_rebuilt_bucket_count，
//     调用方能把「历史口径保留」与「已按新版重算」区分开；
//  4. 趋势（读原始明细）逐桶给出一致结果；日聚合的 sla_outcome_version 取 MIN。

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// TestGC320H04MixedVersionBucketsRebuiltOrMarked 是混版桶的主判据。
func TestGC320H04MixedVersionBucketsRebuiltOrMarked(t *testing.T) {
	db, _ := newIsolatedIntegrationDB(t)
	ctx := context.Background()
	repo := NewOpsRepository(db).(*opsRepository)

	// 跨日、首尾半小时：A 取「48 小时前」并落在半点上，保证 head/tail 都是半小时。
	a := time.Now().UTC().Truncate(time.Hour).Add(-48 * time.Hour).Add(30 * time.Minute)
	b1 := a.Add(30 * time.Minute).Truncate(time.Hour) // A+1h 整点
	b2 := b1.Add(time.Hour)                           // A+2h
	b3 := b2.Add(time.Hour)                           // A+3h
	start := a
	// 结束点取 b3+1h+30m：floor 后为 b3+1h，预聚合稳定段才真正覆盖 b1/b2/b3 三桶
	// （若只到 b3+30m，b3 会退化成尾部原始片段，测不到混版读取）。
	end := b3.Add(time.Hour).Add(30 * time.Minute)

	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, `DELETE FROM ops_error_logs WHERE created_at >= $1 AND created_at < $2`, start, end)
		_, _ = db.ExecContext(ctx, `DELETE FROM ops_metrics_hourly WHERE bucket_start >= $1 AND bucket_start < $2`, b1, b3.Add(time.Hour))
		_, _ = db.ExecContext(ctx, `DELETE FROM ops_metrics_daily WHERE bucket_date >= $1::date AND bucket_date < $2::date`, b1, b3.Add(24*time.Hour))
	})

	insertRaw := func(bucket time.Time, n int) {
		t.Helper()
		_, err := db.ExecContext(ctx, `INSERT INTO ops_error_logs
 (created_at, error_phase, error_type, error_owner, status_code, is_business_limited, sla_outcome, sla_counted, sla_outcome_version, error_message)
SELECT $1::timestamptz + INTERVAL '1 minute' * g, 'upstream', 'api_error', 'platform', 500, FALSE, 'gateway_error', TRUE, $2, 'gc320'
FROM generate_series(0, $3) g`, bucket, service.OpsSLAOutcomeVersion, n-1)
		require.NoError(t, err)
	}
	// 每个完整小时各放 2/3/4 条真实网关失败的原始明细。
	insertRaw(b1, 2)
	insertRaw(b2, 3)
	insertRaw(b3, 4)

	insertPreagg := func(bucket time.Time, version int, sla, unknown int64) {
		t.Helper()
		_, err := db.ExecContext(ctx, `INSERT INTO ops_metrics_hourly
 (bucket_start, platform, group_id, success_count, ttft_sample_count, error_count_total,
  business_limited_count, error_count_sla, sla_unknown_count, sla_outcome_version,
  upstream_error_count_excl_429_529, upstream_429_count, upstream_529_count, token_consumed)
VALUES ($1, NULL, NULL, 0, 0, $2, 0, $3, $4, $5, $3, 0, 0, 0)`,
			bucket, sla, sla, unknown, version)
		require.NoError(t, err)
	}
	// A+1h：旧版桶 + 人为异常值 999（该小时明细仍在，必须被重建覆盖）。
	insertPreagg(b1, 0, 999, 0)
	// A+2h：当前版本桶，数值正确。
	insertPreagg(b2, service.OpsSLAOutcomeVersion, 3, 0)

	// A+3h：先写旧版桶，再把该小时原始明细删掉（模拟明细已过期）。
	insertPreagg(b3, 0, 7, 0)
	_, err := db.ExecContext(ctx, `DELETE FROM ops_error_logs WHERE created_at >= $1 AND created_at < $2`, b3, b3.Add(time.Hour))
	require.NoError(t, err)

	preaggFilter := &service.OpsDashboardFilter{StartTime: start, EndTime: end, QueryMode: service.OpsQueryModePreagg}
	overviewPreagg, err := repo.GetDashboardOverview(ctx, preaggFilter)
	require.NoError(t, err)

	// 重建桶来自原始明细(2) + 当前桶(3) + 保留旧桶(7) = 12。
	require.EqualValues(t, 12, overviewPreagg.ErrorCountSLA,
		"A+1h 的异常值 999 必须被原始明细重建覆盖为 2；A+3h 明细已过期只能保留 7")
	require.EqualValues(t, 0, overviewPreagg.SLAUnknownCount)
	require.EqualValues(t, 1, overviewPreagg.SLARebuiltBucketCount, "只有 A+1h 是可证重建的旧桶")
	require.EqualValues(t, 1, overviewPreagg.SLALegacyBucketCount, "只有 A+3h 是明细已过期、只能保留的旧桶")
	require.Equal(t, 0, overviewPreagg.SLAOutcomeVersion,
		"响应含无法重算的旧版桶时，口径版本必须降到旧版号，不能声称全部按新版重算")

	// 对照组：raw 模式下三个小时都直接读明细，但 A+3h 明细已删 → 只有 2+3=5。
	rawFilter := &service.OpsDashboardFilter{StartTime: start, EndTime: end, QueryMode: service.OpsQueryModeRaw}
	overviewRaw, err := repo.GetDashboardOverview(ctx, rawFilter)
	require.NoError(t, err)
	require.EqualValues(t, 5, overviewRaw.ErrorCountSLA,
		"raw 模式只能证明明细仍存在的两个小时；A+3h 的 7 来自已过期的旧桶，两份数字差异必须能这样解释")

	// auto 模式正常窗口应等同 preagg（预聚合已填满），不是回落 raw。
	autoFilter := &service.OpsDashboardFilter{StartTime: start, EndTime: end, QueryMode: service.OpsQueryModeAuto}
	overviewAuto, err := repo.GetDashboardOverview(ctx, autoFilter)
	require.NoError(t, err)
	require.EqualValues(t, overviewPreagg.ErrorCountSLA, overviewAuto.ErrorCountSLA)
	require.Equal(t, overviewPreagg.SLALegacyBucketCount, overviewAuto.SLALegacyBucketCount)

	// 趋势读原始明细：A+1h=2、A+2h=3、A+3h=0（明细已删）。逐桶与原始一致。
	trend, err := repo.GetErrorTrend(ctx, rawFilter, 3600)
	require.NoError(t, err)
	byBucket := map[int64]int64{}
	for _, p := range trend.Points {
		byBucket[p.BucketStart.UTC().Unix()] = p.ErrorCountSLA
	}
	require.EqualValues(t, 2, byBucket[b1.Unix()], "A+1h 趋势按原始明细=2")
	require.EqualValues(t, 3, byBucket[b2.Unix()], "A+2h 趋势按原始明细=3")
	require.EqualValues(t, 0, byBucket[b3.Unix()], "A+3h 明细已删，趋势为 0——与 preagg 保留的 7 差异必须由 legacy 标记解释")
}

// TestGC320H05LegacyBucketRetentionAndIdempotent 覆盖：旧写者混写（不写版本列）、
// 缺桶重建、重跑幂等，以及「明细已过期不得冒充新版重算」。
func TestGC320H05LegacyBucketRetentionAndIdempotent(t *testing.T) {
	db, _ := newIsolatedIntegrationDB(t)
	ctx := context.Background()
	repo := NewOpsRepository(db).(*opsRepository)

	// Keep all three fixtures in the same UTC day even when the test runs
	// at 21:00–22:59 UTC. The next test group covers cross-day aggregation.
	base := time.Now().UTC().Truncate(24 * time.Hour).Add(-72*time.Hour + 8*time.Hour)
	start := base.Add(30 * time.Minute)
	end := base.Add(4*time.Hour + 30*time.Minute)

	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, `DELETE FROM ops_error_logs WHERE created_at >= $1 AND created_at < $2`, start, end)
		_, _ = db.ExecContext(ctx, `DELETE FROM ops_metrics_hourly WHERE bucket_start >= $1 AND bucket_start < $2`, base, base.Add(4*time.Hour))
		_, _ = db.ExecContext(ctx, `DELETE FROM ops_metrics_daily WHERE bucket_date >= $1::date AND bucket_date < $2::date`, base, base.Add(7*24*time.Hour))
	})

	// 三个完整小时：base+1h 缺桶（明细在）、base+2h 旧写者写的桶（不写版本列，
	// 默认 0）但数值错误、base+3h 明细已删的旧桶。
	for i, n := range []int{2, 1, 5} {
		bucket := base.Add(time.Duration(i+1) * time.Hour)
		_, err := db.ExecContext(ctx, `INSERT INTO ops_error_logs
 (created_at, error_phase, error_type, error_owner, status_code, is_business_limited, sla_outcome, sla_counted, sla_outcome_version, error_message)
SELECT $1::timestamptz + INTERVAL '1 minute' * g, 'upstream', 'api_error', 'provider', 502, FALSE, 'upstream_failure', TRUE, $2, 'gc320'
FROM generate_series(0, $3) g`, bucket, service.OpsSLAOutcomeVersion, n-1)
		require.NoError(t, err)
	}

	// 旧写者：列写了但版本列为默认 0，数值 42（错）。
	_, err := db.ExecContext(ctx, `INSERT INTO ops_metrics_hourly
 (bucket_start, platform, group_id, success_count, ttft_sample_count, error_count_total,
  business_limited_count, error_count_sla, sla_unknown_count, sla_outcome_version,
  upstream_error_count_excl_429_529, upstream_429_count, upstream_529_count, token_consumed)
VALUES ($1, NULL, NULL, 0, 0, 42, 0, 42, 0, 0, 42, 0, 0, 0)`, base.Add(2*time.Hour))
	require.NoError(t, err)

	// base+3h：桶存在（旧版 5），明细删除 → 保留旧值。
	_, err = db.ExecContext(ctx, `INSERT INTO ops_metrics_hourly
 (bucket_start, platform, group_id, success_count, ttft_sample_count, error_count_total,
  business_limited_count, error_count_sla, sla_unknown_count, sla_outcome_version,
  upstream_error_count_excl_429_529, upstream_429_count, upstream_529_count, token_consumed)
VALUES ($1, NULL, NULL, 0, 0, 5, 0, 5, 0, 0, 5, 0, 0, 0)`, base.Add(3*time.Hour))
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `DELETE FROM ops_error_logs WHERE created_at >= $1 AND created_at < $2`, base.Add(3*time.Hour), base.Add(4*time.Hour))
	require.NoError(t, err)

	filter := &service.OpsDashboardFilter{StartTime: start, EndTime: end, QueryMode: service.OpsQueryModePreagg}
	overview, err := repo.GetDashboardOverview(ctx, filter)
	require.NoError(t, err)
	// 缺桶重建 2 + 旧写者桶按明细重建 1 + 明细已删保留 5 = 8。
	require.EqualValues(t, 8, overview.ErrorCountSLA,
		"缺桶与旧写者桶都必须按原始明细重建（2 与 1），只有明细已删的桶保留旧值 5")
	require.EqualValues(t, 2, overview.SLARebuiltBucketCount, "缺桶 1 + 旧写者桶 1")
	require.EqualValues(t, 1, overview.SLALegacyBucketCount)
	require.Equal(t, 0, overview.SLAOutcomeVersion, "含保留旧桶时版本降到 0")

	// 重跑聚合：不重复计数，且新写出的桶一律带当前版本。
	require.NoError(t, repo.UpsertHourlyMetrics(ctx, base.Add(time.Hour), base.Add(3*time.Hour)))
	var version int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COALESCE(MIN(sla_outcome_version), -1) FROM ops_metrics_hourly
 WHERE bucket_start >= $1 AND bucket_start < $2 AND platform IS NULL AND group_id IS NULL`,
		base.Add(time.Hour), base.Add(3*time.Hour)).Scan(&version))
	require.Equal(t, service.OpsSLAOutcomeVersion, version, "重建后写出的桶必须携带当前口径版本")

	// 重算后再读：两个有明细的小时来自新版桶，A+3h 仍是保留旧值。
	overview2, err := repo.GetDashboardOverview(ctx, filter)
	require.NoError(t, err)
	require.EqualValues(t, 8, overview2.ErrorCountSLA)
	require.EqualValues(t, 1, overview2.SLALegacyBucketCount, "明细已过期的桶数不变")
	require.Equal(t, 0, overview2.SLAOutcomeVersion)

	// 日聚合的口径版本取 MIN：只要同日含旧桶，日行就必须暴露为旧口径。
	dayStart := base.Add(time.Hour).Truncate(24 * time.Hour)
	require.NoError(t, repo.UpsertDailyMetrics(ctx, dayStart, dayStart.Add(48*time.Hour)))
	var dailyVersion, hourlyMin int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COALESCE(MIN(sla_outcome_version), -1) FROM ops_metrics_daily
 WHERE bucket_date = $1::date AND platform IS NULL AND group_id IS NULL`, dayStart).Scan(&dailyVersion))
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COALESCE(MIN(sla_outcome_version), -1) FROM ops_metrics_hourly
 WHERE bucket_start >= $1 AND bucket_start < $2 AND platform IS NULL AND group_id IS NULL`,
		dayStart, dayStart.Add(24*time.Hour)).Scan(&hourlyMin))
	require.Equal(t, hourlyMin, dailyVersion, "日聚合口径版本必须等于同日小时桶的最小版本")
	require.Equal(t, 0, dailyVersion, "同日含明细已过期的旧桶，日行必须暴露为历史口径")
}

// TestGC320H05RecoveredAndDuplicatesNotCountedTwice 覆盖重试成功/同请求重试/空 ID：
// 已恢复的尝试不进失败分子；同租户同非空 request_id 的重试终态只算一次；
// 空 request_id 的同码行不合并成一条失败。跨租户/成功抵消见
// TestGC320H05LogicalRequestTerminalDedupe 与 TestGC320H05CrossHourAndCrossDayDedupeOnce。
func TestGC320H05RecoveredAndDuplicatesNotCountedTwice(t *testing.T) {
	db, client := newIsolatedIntegrationDB(t)
	ctx := context.Background()
	repo := NewOpsRepository(db).(*opsRepository)

	start := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour)
	end := start.Add(time.Hour)
	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, `DELETE FROM ops_error_logs WHERE created_at >= $1 AND created_at < $2`, start, end)
		_, _ = db.ExecContext(ctx, `DELETE FROM usage_logs WHERE created_at >= $1 AND created_at < $2`, start, end)
	})

	user := mustCreateUser(t, client, &service.User{})
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID})

	// 1) 重试成功行（recovered_attempt）不占失败分子。
	_, err := db.ExecContext(ctx, `INSERT INTO ops_error_logs
 (created_at, request_id, user_id, api_key_id, error_phase, error_type, error_owner, status_code, is_business_limited, sla_outcome, sla_counted, sla_outcome_version, error_message)
VALUES ($1, 'gc320-retry-1', $2, $3, 'upstream', 'upstream_error', 'provider', 200, FALSE, 'recovered_attempt', FALSE, $4, 'Recovered upstream error 502')`,
		start.Add(time.Minute), user.ID, key.ID, service.OpsSLAOutcomeVersion)
	require.NoError(t, err)

	// 2) 同一 request_id 的最终真实失败（只算一次）。
	_, err = db.ExecContext(ctx, `INSERT INTO ops_error_logs
 (created_at, request_id, user_id, api_key_id, error_phase, error_type, error_owner, status_code, is_business_limited, sla_outcome, sla_counted, sla_outcome_version, error_message)
VALUES ($1, 'gc320-retry-2', $2, $3, 'upstream', 'upstream_error', 'provider', 502, FALSE, 'upstream_failure', TRUE, $4, 'upstream failed'),
       ($1, 'gc320-retry-2', $2, $3, 'upstream', 'upstream_error', 'provider', 502, FALSE, 'upstream_failure', TRUE, $4, 'upstream failed (retry row)')`,
		start.Add(2*time.Minute), user.ID, key.ID, service.OpsSLAOutcomeVersion)
	require.NoError(t, err)

	// 3) 空 request_id：两行独立，不能按空字符串合并。
	_, err = db.ExecContext(ctx, `INSERT INTO ops_error_logs
 (created_at, user_id, api_key_id, error_phase, error_type, error_owner, status_code, is_business_limited, sla_outcome, sla_counted, sla_outcome_version, error_message)
VALUES ($1, $2, $3, 'upstream', 'upstream_error', 'provider', 502, FALSE, 'upstream_failure', TRUE, $4, 'no request id a'),
       ($1, $2, $3, 'upstream', 'upstream_error', 'provider', 502, FALSE, 'upstream_failure', TRUE, $4, 'no request id b')`,
		start.Add(3*time.Minute), user.ID, key.ID, service.OpsSLAOutcomeVersion)
	require.NoError(t, err)

	filter := &service.OpsDashboardFilter{StartTime: start, EndTime: end, QueryMode: service.OpsQueryModeRaw}
	overview, err := repo.GetDashboardOverview(ctx, filter)
	require.NoError(t, err)
	require.EqualValues(t, 3, overview.ErrorCountSLA,
		"同租户同 request_id 的两条 502 是同一逻辑请求的重试终态，只算 1；2 行空 ID 各自独立算 2；recovered_attempt 不计入 → 3")
	// 已恢复尝试按设计写 2xx（provider 健康行），因此不进 status>=400 的错误总数，
	// 但仍完整落库可查；明细总数用一次直读表行数证明没有丢记录。
	// 全部错误总数保持原始行口径（H02/H03）：4 条 status>=400 明细全部计入；
	// 去重只作用于 SLA 终态分子（3）。
	require.EqualValues(t, 4, overview.ErrorCountTotal, "status>=400 全部错误保持原始行口径=4（SLA 终态=3）")
	var statusRows int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM ops_error_logs WHERE created_at >= $1 AND created_at < $2 AND status_code >= 400`, start, end).Scan(&statusRows))
	require.EqualValues(t, 4, statusRows, "status>=400 的明细行仍保留 4 行，去重只作用于计数")
	var rows int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM ops_error_logs WHERE created_at >= $1 AND created_at < $2`, start, end).Scan(&rows))
	require.EqualValues(t, 5, rows, "已恢复尝试不丢弃，仍以 2xx provider 行保存在明细里")
}

// TestGC320H05DailyRollupMatchesHourly 日聚合与小时聚合在同窗内的 SLA 分子一致，
// 且日聚合的口径版本是小时桶版本的最小值。
func TestGC320H05DailyRollupMatchesHourly(t *testing.T) {
	db, _ := newIsolatedIntegrationDB(t)
	ctx := context.Background()
	repo := NewOpsRepository(db).(*opsRepository)

	start := time.Now().UTC().Truncate(24 * time.Hour).Add(-24 * time.Hour)
	end := start.Add(24 * time.Hour)
	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, `DELETE FROM ops_error_logs WHERE created_at >= $1 AND created_at < $2`, start, end)
		_, _ = db.ExecContext(ctx, `DELETE FROM ops_metrics_hourly WHERE bucket_start >= $1 AND bucket_start < $2`, start, end)
		_, _ = db.ExecContext(ctx, `DELETE FROM ops_metrics_daily WHERE bucket_date >= $1::date AND bucket_date < $2::date`, start, end)
	})

	// 24 小时内每 3 小时一条真实失败 + 一条余额不足。
	_, err := db.ExecContext(ctx, `INSERT INTO ops_error_logs
 (created_at, error_phase, error_type, error_owner, status_code, is_business_limited, sla_outcome, sla_counted, sla_outcome_version, error_message)
SELECT ts, 'upstream', 'api_error', 'platform', 500, FALSE, 'gateway_error', TRUE, $3, 'gc320'
FROM generate_series($1::timestamptz, $2::timestamptz - INTERVAL '1 hour', INTERVAL '3 hours') ts`,
		start, end, service.OpsSLAOutcomeVersion)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO ops_error_logs
 (created_at, error_phase, error_type, error_owner, status_code, is_business_limited, sla_outcome, sla_counted, sla_outcome_version, error_message)
SELECT ts, 'request', 'billing_error', 'client', 403, TRUE, 'client_insufficient_balance', FALSE, $3, 'insufficient balance'
FROM generate_series($1::timestamptz + INTERVAL '1 hour', $2::timestamptz - INTERVAL '2 hours', INTERVAL '3 hours') ts`,
		start, end, service.OpsSLAOutcomeVersion)
	require.NoError(t, err)

	require.NoError(t, repo.UpsertHourlyMetrics(ctx, start, end))
	require.NoError(t, repo.UpsertDailyMetrics(ctx, start, end.Add(24*time.Hour)))

	var hourlySLA, dailySLA, hourlyVer, dailyVer int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COALESCE(SUM(error_count_sla),0), COALESCE(MIN(sla_outcome_version),-1)
 FROM ops_metrics_hourly WHERE bucket_start >= $1 AND bucket_start < $2 AND platform IS NULL AND group_id IS NULL`,
		start, end).Scan(&hourlySLA, &hourlyVer))
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COALESCE(SUM(error_count_sla),0), COALESCE(MIN(sla_outcome_version),-1)
 FROM ops_metrics_daily WHERE bucket_date >= $1::date AND bucket_date < $2::date AND platform IS NULL AND group_id IS NULL`,
		start, end.Add(24*time.Hour)).Scan(&dailySLA, &dailyVer))
	require.EqualValues(t, hourlySLA, dailySLA, "日聚合 SLA 分子必须等于同日小时桶之和")
	require.EqualValues(t, service.OpsSLAOutcomeVersion, hourlyVer)
	require.EqualValues(t, hourlyVer, dailyVer, "日聚合口径版本取小时桶最小值")
}
