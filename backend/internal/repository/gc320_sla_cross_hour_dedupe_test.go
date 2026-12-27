//go:build integration

package repository

// GC320 1221 复核 · #2240 / 阻断 3 补测：同一去重修复在跨小时、跨日时的行为。
//
// 夹具（与 H05 去重同口径）：
//   - 跨日重复：同一租户同一 request_id 在 23:59:59 与 00:00:01 各一条失败 → 只算 1；
//   - 跨小时失败→成功：22:59:58 失败 + 23:00:02 成功 usage(local:) → 失败 0；
//   - 跨小时成功→失败：22:59:50 成功 usage(local:) + 23:00:04 失败 → 失败 0；
//   - 空 ID 跨小时两条 → 2（各自独立，不按空串合并）；
//   - 异租户同 request_id 跨小时两条 → 2（不跨租户合并）。
//
// 断言：合并窗口 raw/preagg/auto 同为 5；逐小时桶之和 = 5；日桶之和 = 5；
// 原错误行 7 条全保留；同窗分桶不会把一次请求算两次。

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestGC320H05CrossHourAndCrossDayDedupeOnce(t *testing.T) {
	db, client := newIsolatedIntegrationDB(t)
	ctx := context.Background()
	repo := NewOpsRepository(db).(*opsRepository)

	// 窗口：22:30 → 次日 01:30（稳定段 23:00、00:00 两个桶；头尾各半小时读原始）。
	winStart := time.Date(2026, 12, 14, 22, 30, 0, 0, time.UTC)
	winEnd := time.Date(2026, 12, 15, 1, 30, 0, 0, time.UTC)
	aggStart := time.Date(2026, 12, 14, 22, 0, 0, 0, time.UTC)
	aggEnd := time.Date(2026, 12, 15, 1, 0, 0, 0, time.UTC)
	day14 := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	day15 := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, `DELETE FROM ops_error_logs WHERE created_at >= $1 AND created_at < $2`, winStart.Add(-time.Hour), winEnd.Add(time.Hour))
		_, _ = db.ExecContext(ctx, `DELETE FROM usage_logs WHERE created_at >= $1 AND created_at < $2`, winStart.Add(-time.Hour), winEnd.Add(time.Hour))
		_, _ = db.ExecContext(ctx, `DELETE FROM ops_metrics_hourly WHERE bucket_start >= $1 AND bucket_start < $2`, aggStart.Add(-time.Hour), aggEnd.Add(time.Hour))
		_, _ = db.ExecContext(ctx, `DELETE FROM ops_metrics_daily WHERE bucket_date >= $1::date AND bucket_date < $2::date`, day14, day15.Add(48*time.Hour))
	})

	u1 := mustCreateUser(t, client, &service.User{})
	u2 := mustCreateUser(t, client, &service.User{})
	k1 := mustCreateApiKey(t, client, &service.APIKey{UserID: u1.ID})
	k2 := mustCreateApiKey(t, client, &service.APIKey{UserID: u2.ID})
	acct := mustCreateAccount(t, client, &service.Account{Name: "gc320-crosshour", Platform: service.PlatformAnthropic})

	grp := mustCreateGroup(t, client, &service.Group{Name: "gc320-crosshour-grp"})
	insUsage := func(ts time.Time, uid, kid int64, rid string) {
		t.Helper()
		_, err := db.ExecContext(ctx, `INSERT INTO usage_logs (user_id, api_key_id, account_id, group_id, request_id, model, input_tokens, output_tokens, duration_ms, request_type, created_at)
VALUES ($1, $2, $3, $4, $5, 'gpt-test', 10, 10, 100, 1, $6)`, uid, kid, acct.ID, grp.ID, rid, ts)
		require.NoError(t, err)
	}
	insErr := func(ts time.Time, rid string, uid, kid int64, msg string) {
		t.Helper()
		_, err := db.ExecContext(ctx, `INSERT INTO ops_error_logs
 (created_at, request_id, user_id, api_key_id, error_phase, error_type, error_owner, status_code, is_business_limited, sla_outcome, sla_counted, sla_outcome_version, error_message)
VALUES ($1, NULLIF($2, ''), $3, $4, 'upstream', 'upstream_error', 'provider', 502, FALSE, 'upstream_failure', TRUE, $5, $6)`,
			ts, rid, uid, kid, service.OpsSLAOutcomeVersion, msg)
		require.NoError(t, err)
	}

	// 1) 跨日重复：23:59:59 与 00:00:01 同租户同 request_id 两条失败 → 只算 1。
	insErr(time.Date(2026, 12, 14, 23, 59, 59, 0, time.UTC), "gc320-xday-dup", u1.ID, k1.ID, "day attempt 1")
	insErr(time.Date(2026, 12, 15, 0, 0, 1, 0, time.UTC), "gc320-xday-dup", u1.ID, k1.ID, "day attempt 2 final")

	// 2) 跨小时失败→成功：22:59:58 失败 + 23:00:02 成功 usage(local:) → 不计失败。
	insErr(time.Date(2026, 12, 14, 22, 59, 58, 0, time.UTC), "gc320-xhour-ok", u1.ID, k1.ID, "fail before success")
	insUsage(time.Date(2026, 12, 14, 23, 0, 2, 0, time.UTC), u1.ID, k1.ID, "local:gc320-xhour-ok")

	// 3) 跨小时成功→失败：22:59:50 成功 usage(local:) + 23:00:04 失败 → 不计失败。
	insUsage(time.Date(2026, 12, 14, 22, 59, 50, 0, time.UTC), u1.ID, k1.ID, "local:gc320-xhour-ok2")
	insErr(time.Date(2026, 12, 14, 23, 0, 4, 0, time.UTC), "gc320-xhour-ok2", u1.ID, k1.ID, "fail after success")

	// 4) 空 ID 跨小时两条 → 各自独立，计 2。
	insErr(time.Date(2026, 12, 14, 22, 59, 59, 0, time.UTC), "", u1.ID, k1.ID, "empty before boundary")
	insErr(time.Date(2026, 12, 14, 23, 0, 1, 0, time.UTC), "", u1.ID, k1.ID, "empty after boundary")

	// 5) 异租户同 request_id 跨小时两条 → 不合并，计 2。
	insErr(time.Date(2026, 12, 14, 22, 59, 57, 0, time.UTC), "gc320-xhour-cross-tenant", u1.ID, k1.ID, "tenant 1 before boundary")
	insErr(time.Date(2026, 12, 14, 23, 0, 3, 0, time.UTC), "gc320-xhour-cross-tenant", u2.ID, k2.ID, "tenant 2 after boundary")

	// 先按生产路径滚出小时/日桶，再读 preagg/auto。
	require.NoError(t, repo.UpsertHourlyMetrics(ctx, aggStart, aggEnd))
	require.NoError(t, repo.UpsertDailyMetrics(ctx, day14, day15.Add(24*time.Hour)))

	readMode := func(mode service.OpsQueryMode) *service.OpsDashboardOverview {
		t.Helper()
		ov, err := repo.GetDashboardOverview(ctx, &service.OpsDashboardFilter{StartTime: winStart, EndTime: winEnd, QueryMode: mode})
		require.NoError(t, err)
		return ov
	}
	rawOv := readMode(service.OpsQueryModeRaw)
	preaggOv := readMode(service.OpsQueryModePreagg)
	autoOv := readMode(service.OpsQueryModeAuto)
	t.Logf("merged window: raw(success=%d err_total=%d err_sla=%d) preagg(success=%d err_total=%d err_sla=%d v=%d legacy=%d rebuilt=%d) auto(err_sla=%d)",
		rawOv.SuccessCount, rawOv.ErrorCountTotal, rawOv.ErrorCountSLA,
		preaggOv.SuccessCount, preaggOv.ErrorCountTotal, preaggOv.ErrorCountSLA,
		preaggOv.SLAOutcomeVersion, preaggOv.SLALegacyBucketCount, preaggOv.SLARebuiltBucketCount, autoOv.ErrorCountSLA)

	require.EqualValues(t, 2, rawOv.SuccessCount, "2 条成功 usage")
	require.EqualValues(t, 5, rawOv.ErrorCountSLA, "跨小时/跨日仍只计 5 条终态失败：跨日 1 + 空 ID 2 + 异租户 2")
	// 全部错误总数保持原始行口径（H02/H03）：同窗 8 条 502 明细全部计入，不随 SLA 终态去重收窄。
	require.EqualValues(t, 8, rawOv.ErrorCountTotal, "raw 全部错误总数保持原始行=8（去重只作用于 SLA 终态）")
	require.EqualValues(t, 8, preaggOv.ErrorCountTotal, "preagg 全部错误总数保持原始行=8")
	require.EqualValues(t, 8, autoOv.ErrorCountTotal, "auto 全部错误总数保持原始行=8")
	require.EqualValues(t, 5, preaggOv.ErrorCountSLA, "preagg 合并窗口与 raw 同口径")
	require.EqualValues(t, 2, preaggOv.SuccessCount)
	require.EqualValues(t, 5, autoOv.ErrorCountSLA, "auto 合并窗口与 raw/preagg 同口径")
	require.EqualValues(t, 0, preaggOv.SLALegacyBucketCount)
	require.EqualValues(t, 0, preaggOv.SLARebuiltBucketCount)
	require.Equal(t, service.OpsSLAOutcomeVersion, preaggOv.SLAOutcomeVersion)

	// 趋势按小时分桶：SLA 逐桶之和必须仍为 5（分桶不得把同一次请求算两次）；
	// 全部错误逐桶之和为原始行 8（22/23/00 时分别为 3/4/1）。
	trend, err := repo.GetErrorTrend(ctx, &service.OpsDashboardFilter{StartTime: winStart, EndTime: winEnd}, 3600)
	require.NoError(t, err)
	var trendSLA, trendTotal int64
	byHour := map[int64]int64{}
	byHourTotal := map[int64]int64{}
	for _, p := range trend.Points {
		trendSLA += p.ErrorCountSLA
		trendTotal += p.ErrorCountTotal
		byHour[p.BucketStart.Unix()] = p.ErrorCountSLA
		byHourTotal[p.BucketStart.Unix()] = p.ErrorCountTotal
	}
	t.Logf("trend hourly buckets: 22:00=%d 23:00=%d 00:00=%d 01:00=%d sum=%d",
		byHour[time.Date(2026, 12, 14, 22, 0, 0, 0, time.UTC).Unix()],
		byHour[time.Date(2026, 12, 14, 23, 0, 0, 0, time.UTC).Unix()],
		byHour[time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC).Unix()],
		byHour[time.Date(2026, 12, 15, 1, 0, 0, 0, time.UTC).Unix()], trendSLA)
	require.EqualValues(t, 5, trendSLA, "趋势逐桶 SLA 之和与合并窗口一致")
	require.EqualValues(t, 8, trendTotal, "趋势逐桶全部错误之和保持原始行=8")
	require.EqualValues(t, 2, byHour[time.Date(2026, 12, 14, 22, 0, 0, 0, time.UTC).Unix()],
		"22:00 桶：空 ID 1 + 异租户 u1 1；22:59:58 的失败被 23:00:02 的成功抵消，不计")
	require.EqualValues(t, 2, byHour[time.Date(2026, 12, 14, 23, 0, 0, 0, time.UTC).Unix()],
		"23:00 桶：空 ID 1 + 异租户 u2 1；23:59:59 的失败被 00:00:01 的终态取代，不计；23:00:04 的失败被 22:59:50 的成功抵消，不计")
	require.EqualValues(t, 1, byHour[time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC).Unix()],
		"00:00 桶：跨日重复只在 00:00:01 终态计 1")
	require.EqualValues(t, 3, byHourTotal[time.Date(2026, 12, 14, 22, 0, 0, 0, time.UTC).Unix()],
		"22:00 全部错误原始行=3（22:59:57 异租户 u1 + 22:59:58 + 22:59:59 空 ID）")
	require.EqualValues(t, 4, byHourTotal[time.Date(2026, 12, 14, 23, 0, 0, 0, time.UTC).Unix()],
		"23:00 全部错误原始行=4（23:00:01 空 ID + 23:00:03 异租户 u2 + 23:00:04 + 23:59:59 跨日首行）")
	require.EqualValues(t, 1, byHourTotal[time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC).Unix()],
		"00:00 全部错误原始行=1（00:00:01 跨日终态行）")

	// 预聚合小时桶 + 日桶：与趋势/总览同口径（重跑幂等：再跑一次结果不变）。
	require.NoError(t, repo.UpsertHourlyMetrics(ctx, aggStart, aggEnd))
	require.NoError(t, repo.UpsertDailyMetrics(ctx, day14, day15.Add(24*time.Hour)))
	var hourlySum, dailySum, hourlyTotalSum, dailyTotalSum int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COALESCE(SUM(error_count_sla), 0), COALESCE(SUM(error_count_total), 0) FROM ops_metrics_hourly
 WHERE bucket_start >= $1 AND bucket_start < $2 AND platform IS NULL AND group_id IS NULL`, aggStart, aggEnd).Scan(&hourlySum, &hourlyTotalSum))
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COALESCE(SUM(error_count_sla), 0), COALESCE(SUM(error_count_total), 0) FROM ops_metrics_daily
 WHERE bucket_date >= $1::date AND bucket_date < $2::date AND platform IS NULL AND group_id IS NULL`, day14, day15.Add(24*time.Hour)).Scan(&dailySum, &dailyTotalSum))
	t.Logf("preagg buckets: hourly sla=%d total=%d | daily sla=%d total=%d", hourlySum, hourlyTotalSum, dailySum, dailyTotalSum)
	require.EqualValues(t, 5, hourlySum, "小时桶 SLA 之和与合并窗口一致")
	require.EqualValues(t, 5, dailySum, "日桶 SLA 之和与合并窗口一致（跨日不重复计一次请求）")
	require.EqualValues(t, 8, hourlyTotalSum, "小时桶全部错误保持原始行口径之和=8")
	require.EqualValues(t, 8, dailyTotalSum, "日桶全部错误保持原始行口径之和=8")

	var rows int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM ops_error_logs WHERE created_at >= $1 AND created_at < $2`, winStart, winEnd).Scan(&rows))
	require.EqualValues(t, 8, rows, "去重只作用于 SLA 计数，8 条错误行原样保留")
}
