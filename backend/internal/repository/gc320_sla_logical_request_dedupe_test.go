//go:build integration

package repository

// GC320 1201 退回 · 阻断 3 回归：SLA 按「逻辑请求终态」计数，每一条终态最多贡献一次。
//
// 夹具（固定过去小时桶，避免 now 漂移）：
//   - 同租户同 request_id 两条终态失败（重试）→ 1；
//   - 跨租户同 request_id 两条 → 2（绝不合并不同租户）；
//   - 空 request_id 两条 → 2（绝不按空字符串合并）；
//   - 真实成功 usage + 同租户同 request_id 的历史失败 → 0（以最终成功为准）。
// 期望：success=1、error_total=5、error_sla=5、sla=1/6；总览 / 趋势 / 分布 / 窗口统计 /
// 小时桶 / 日桶同窗一致；DB 明细 7 行原样保留；上游错误率（排除 429/529）仍按原始行=7。

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestGC320H05LogicalRequestTerminalDedupe(t *testing.T) {
	db, client := newIsolatedIntegrationDB(t)
	ctx := context.Background()
	repo := NewOpsRepository(db).(*opsRepository)

	start := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	day := start.Truncate(24 * time.Hour)
	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, `DELETE FROM ops_error_logs WHERE created_at >= $1 AND created_at < $2`, start, end)
		_, _ = db.ExecContext(ctx, `DELETE FROM usage_logs WHERE created_at >= $1 AND created_at < $2`, start, end)
		_, _ = db.ExecContext(ctx, `DELETE FROM ops_metrics_hourly WHERE bucket_start >= $1 AND bucket_start < $2`, start, end)
		_, _ = db.ExecContext(ctx, `DELETE FROM ops_metrics_daily WHERE bucket_date >= $1::date AND bucket_date < $2::date`, day, day.Add(48*time.Hour))
	})

	u1 := mustCreateUser(t, client, &service.User{})
	u2 := mustCreateUser(t, client, &service.User{})
	k1 := mustCreateApiKey(t, client, &service.APIKey{UserID: u1.ID})
	k2 := mustCreateApiKey(t, client, &service.APIKey{UserID: u2.ID})
	acct := mustCreateAccount(t, client, &service.Account{Name: "gc320-dedupe", Platform: service.PlatformAnthropic})
	grp := mustCreateGroup(t, client, &service.Group{Name: "gc320-dedupe-grp"})

	insErr := func(ts time.Time, rid string, uid, kid int64, msg string) {
		t.Helper()
		_, err := db.ExecContext(ctx, `INSERT INTO ops_error_logs
 (created_at, request_id, user_id, api_key_id, error_phase, error_type, error_owner, status_code, is_business_limited, sla_outcome, sla_counted, sla_outcome_version, error_message)
VALUES ($1, $2, $3, $4, 'upstream', 'upstream_error', 'provider', 502, FALSE, 'upstream_failure', TRUE, $5, $6)`,
			ts, rid, uid, kid, service.OpsSLAOutcomeVersion, msg)
		require.NoError(t, err)
	}

	// 1) 同租户同 request_id 两条终态失败（重试）→ 只算一次。
	insErr(start.Add(1*time.Minute), "gc320-dup-1", u1.ID, k1.ID, "attempt 1")
	insErr(start.Add(2*time.Minute), "gc320-dup-1", u1.ID, k1.ID, "attempt 2 final")
	// 2) 跨租户同 request_id → 各自独立，不能合并。
	insErr(start.Add(3*time.Minute), "gc320-shared-id", u1.ID, k1.ID, "tenant1")
	insErr(start.Add(4*time.Minute), "gc320-shared-id", u2.ID, k2.ID, "tenant2")
	// 3) 空 request_id 两条 → 各自独立。
	insErr(start.Add(5*time.Minute), "", u1.ID, k1.ID, "empty a")
	insErr(start.Add(6*time.Minute), "", u1.ID, k1.ID, "empty b")
	// 4) 真实成功 usage + 同租户同 request_id 的历史失败 → 以成功为准，失败 0。
	_, err := db.ExecContext(ctx, `INSERT INTO usage_logs (user_id, api_key_id, account_id, group_id, request_id, model, input_tokens, output_tokens, duration_ms, request_type, created_at)
VALUES ($1, $2, $3, $4, 'gc320-success-and-fail', 'gpt-test', 10, 10, 100, 1, $5)`,
		u1.ID, k1.ID, acct.ID, grp.ID, start.Add(7*time.Minute))
	require.NoError(t, err)
	insErr(start.Add(8*time.Minute), "gc320-success-and-fail", u1.ID, k1.ID, "historical failure for succeeded request")

	filter := &service.OpsDashboardFilter{StartTime: start, EndTime: end, QueryMode: service.OpsQueryModeRaw}
	overview, err := repo.GetDashboardOverview(ctx, filter)
	require.NoError(t, err)
	t.Logf("raw overview: success=%d error_total=%d error_sla=%d sla=%.4f upstream_excl=%d",
		overview.SuccessCount, overview.ErrorCountTotal, overview.ErrorCountSLA, overview.SLA, overview.UpstreamErrorCountExcl429529)

	require.EqualValues(t, 1, overview.SuccessCount, "1 条成功 usage")
	// 全部错误总数保持原始行口径（H02/H03）：7 条错误明细全部计入，不随 SLA 终态去重收窄。
	require.EqualValues(t, 7, overview.ErrorCountTotal,
		"全部错误总数保持原始行口径=7（去重只作用于 SLA 分子/分母）")
	require.EqualValues(t, 5, overview.ErrorCountSLA,
		"逻辑请求终态：重复 1 + 跨租户 2 + 空 ID 2 + 已成功请求的历史失败 0 = 5")
	require.InDelta(t, 1.0/6.0, overview.SLA, 0.0001, "SLA = 1 / (1 + 5)")
	require.EqualValues(t, 7, overview.UpstreamErrorCountExcl429529,
		"上游错误率（排除 429/529）沿用独立定义，仍按原始行统计=7，不受 SLA 去重影响")
	// 上游错误率沿用基线 66879ea 的「尝试级」分母：成功 + 「原口径非业务失败尝试」
	// （原始行 status_code >= 400 AND NOT is_business_limited）。分子仍是原始行上游失败
	// （error_owner='provider' 且排除 429/529）。SLA 继续按逻辑终态。
	// 本夹具：7 行 provider 502 非业务、成功 1 → 7/(1+7)=0.875；不截顶、不缩上游分子。
	require.InDelta(t, 7.0/8.0, overview.UpstreamErrorRate, 0.0001,
		"上游错误率 = 上游失败 7 / (成功 1 + 原口径非业务失败尝试 7) = 0.875，不得混用逻辑终态分母得出 1.1667")
	t.Logf("same-window upstream_error_rate=%.4f (upstream_excl=%d / (success=%d + attempt_failures=7))",
		overview.UpstreamErrorRate, overview.UpstreamErrorCountExcl429529, overview.SuccessCount)

	// 趋势：逐桶之和与总览一致。
	trend, err := repo.GetErrorTrend(ctx, filter, 3600)
	require.NoError(t, err)
	var trendTotal, trendSLA, trendUpstream int64
	for _, p := range trend.Points {
		trendTotal += p.ErrorCountTotal
		trendSLA += p.ErrorCountSLA
		trendUpstream += p.UpstreamErrorCountExcl429529
	}
	require.EqualValues(t, overview.ErrorCountTotal, trendTotal, "趋势逐桶之和与总览错误总数一致")
	require.EqualValues(t, overview.ErrorCountSLA, trendSLA, "趋势逐桶 SLA 分子之和与总览一致")
	require.EqualValues(t, overview.UpstreamErrorCountExcl429529, trendUpstream)

	// 错误分布：全部错误总数保持原始行 7，502 一组；SLA 分子按逻辑终态 5。
	dist, err := repo.GetErrorDistribution(ctx, filter)
	require.NoError(t, err)
	require.EqualValues(t, 7, dist.Total, "分布 total 保持原始行口径=7")
	require.EqualValues(t, 7, dist.Items[0].Total, "分布内全部错误计数保持原始行=7")
	require.EqualValues(t, 5, dist.Items[0].SLA, "分布内 SLA 分子按逻辑终态=5")

	// 窗口统计同口径：全部错误保持原始行 7。
	stats, err := repo.GetWindowStats(ctx, filter)
	require.NoError(t, err)
	require.EqualValues(t, 1, stats.SuccessCount)
	require.EqualValues(t, 7, stats.ErrorCountTotal, "窗口统计全部错误保持原始行=7")

	// 小时桶 / 日桶同窗一致：全部错误=原始行 7，SLA=逻辑终态 5。
	require.NoError(t, repo.UpsertHourlyMetrics(ctx, start, end))
	require.NoError(t, repo.UpsertDailyMetrics(ctx, day, day.Add(24*time.Hour)))
	var hourlySLA, hourlyTotal, hourlyUnknown int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT error_count_sla, error_count_total, sla_unknown_count
 FROM ops_metrics_hourly WHERE bucket_start = $1 AND platform IS NULL AND group_id IS NULL`, start).Scan(&hourlySLA, &hourlyTotal, &hourlyUnknown))
	require.EqualValues(t, 5, hourlySLA, "小时桶 SLA 分子按逻辑终态=5")
	require.EqualValues(t, 7, hourlyTotal, "小时桶全部错误保持原始行=7")
	require.EqualValues(t, 0, hourlyUnknown)
	var dailySLA, dailyTotal int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT error_count_sla, error_count_total
 FROM ops_metrics_daily WHERE bucket_date = $1::date AND platform IS NULL AND group_id IS NULL`, day).Scan(&dailySLA, &dailyTotal))
	require.EqualValues(t, 5, dailySLA, "日桶 SLA 分子等于同窗小时桶=5")
	require.EqualValues(t, 7, dailyTotal, "日桶全部错误等于同窗小时桶=7")

	// 同一窗口的 raw / preagg / auto 三路总览必须给出相同的 SLA 与上游错误率；
	// 上游错误率分母在预聚合路径同样取尝试级（success + sla_attempt_failure_count）。
	for _, mode := range []service.OpsQueryMode{service.OpsQueryModePreagg, service.OpsQueryModeAuto} {
		f := &service.OpsDashboardFilter{StartTime: start, EndTime: end, QueryMode: mode}
		ov, err := repo.GetDashboardOverview(ctx, f)
		require.NoError(t, err, "mode=%s", mode)
		require.EqualValues(t, 1, ov.SuccessCount, "mode=%s success", mode)
		require.EqualValues(t, 7, ov.ErrorCountTotal, "mode=%s 全部错误总数保持原始行=7", mode)
		require.EqualValues(t, 5, ov.ErrorCountSLA, "mode=%s error_sla", mode)
		require.InDelta(t, 1.0/6.0, ov.SLA, 0.0001, "mode=%s sla", mode)
		require.EqualValues(t, 7, ov.UpstreamErrorCountExcl429529, "mode=%s upstream 分子保持原始行=7", mode)
		require.InDelta(t, 7.0/8.0, ov.UpstreamErrorRate, 0.0001,
			"mode=%s upstream_error_rate=7/(1+7)=0.875，与 raw 同窗一致", mode)
		t.Logf("mode=%s overview: sla=%.4f error_sla=%d upstream_excl=%d upstream_rate=%.4f",
			mode, ov.SLA, ov.ErrorCountSLA, ov.UpstreamErrorCountExcl429529, ov.UpstreamErrorRate)
	}

	// 明细原样保留：7 条错误行都还在，可按 request_id 回查。
	var rows int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM ops_error_logs WHERE created_at >= $1 AND created_at < $2`, start, end).Scan(&rows))
	require.EqualValues(t, 7, rows, "去重只作用于 SLA 计数，错误明细 7 行必须原样保留")
}

// TestGC320H05DedupeLinksOnlyExistingIdentityPrefixes 成功关联只按既有身份来源拼前缀
// （usage_logs.request_id 的 local: / client: 前缀或原值相等），不得无条件剥前缀合并
// 无关请求；跨租户同后缀不得互相抵消。
func TestGC320H05DedupeLinksOnlyExistingIdentityPrefixes(t *testing.T) {
	db, client := newIsolatedIntegrationDB(t)
	ctx := context.Background()
	repo := NewOpsRepository(db).(*opsRepository)

	start := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, `DELETE FROM ops_error_logs WHERE created_at >= $1 AND created_at < $2`, start, end)
		_, _ = db.ExecContext(ctx, `DELETE FROM usage_logs WHERE created_at >= $1 AND created_at < $2`, start, end)
	})

	u1 := mustCreateUser(t, client, &service.User{})
	u2 := mustCreateUser(t, client, &service.User{})
	k1 := mustCreateApiKey(t, client, &service.APIKey{UserID: u1.ID})
	k2 := mustCreateApiKey(t, client, &service.APIKey{UserID: u2.ID})
	acct := mustCreateAccount(t, client, &service.Account{Name: "gc320-dedupe-prefix", Platform: service.PlatformAnthropic})

	insUsage := func(ts time.Time, uid, kid int64, rid string) {
		t.Helper()
		_, err := db.ExecContext(ctx, `INSERT INTO usage_logs (user_id, api_key_id, account_id, request_id, model, input_tokens, output_tokens, duration_ms, request_type, created_at)
VALUES ($1, $2, $3, $4, 'gpt-test', 10, 10, 100, 1, $5)`, uid, kid, acct.ID, rid, ts)
		require.NoError(t, err)
	}
	insErr := func(ts time.Time, rid, crid string, uid, kid int64, msg string) {
		t.Helper()
		_, err := db.ExecContext(ctx, `INSERT INTO ops_error_logs
 (created_at, request_id, client_request_id, user_id, api_key_id, error_phase, error_type, error_owner, status_code, is_business_limited, sla_outcome, sla_counted, sla_outcome_version, error_message)
VALUES ($1, NULLIF($2, ''), NULLIF($3, ''), $4, $5, 'upstream', 'upstream_error', 'provider', 502, FALSE, 'upstream_failure', TRUE, $6, $7)`,
			ts, rid, crid, uid, kid, service.OpsSLAOutcomeVersion, msg)
		require.NoError(t, err)
	}

	// 1) 既有 local: 前缀（ctxkey.RequestID 写进 usage_logs 时的原样来源）→ 同一请求，以成功为准。
	insUsage(start.Add(10*time.Minute), u1.ID, k1.ID, "local:gc320-local-1")
	insErr(start.Add(11*time.Minute), "gc320-local-1", "", u1.ID, k1.ID, "local prefix historical failure")
	// 2) 既有 client: 前缀（client_request_id 写进 usage_logs 时的原样来源）→ 同一请求，以成功为准。
	insUsage(start.Add(12*time.Minute), u1.ID, k1.ID, "client:gc320-crid-1")
	insErr(start.Add(13*time.Minute), "", "gc320-crid-1", u1.ID, k1.ID, "client prefix historical failure")
	// 3) 反控：另一租户用同样后缀但有自己成功 usage，同后缀租户一的失败不得被租户二的成功抵消。
	insUsage(start.Add(14*time.Minute), u1.ID, k1.ID, "local:gc320-tenant-local")
	insErr(start.Add(15*time.Minute), "gc320-tenant-local", "", u2.ID, k2.ID, "other tenant same suffix")
	// 4) 反控：无前缀且完全不等值的 usage 不得抵消无关失败。
	insUsage(start.Add(16*time.Minute), u1.ID, k1.ID, "gc320-unrelated-usage")
	insErr(start.Add(17*time.Minute), "gc320-unrelated-fail", "", u1.ID, k1.ID, "unrelated failure")

	filter := &service.OpsDashboardFilter{StartTime: start, EndTime: end, QueryMode: service.OpsQueryModeRaw}
	overview, err := repo.GetDashboardOverview(ctx, filter)
	require.NoError(t, err)
	t.Logf("prefix dedupe raw overview: success=%d error_total=%d error_sla=%d",
		overview.SuccessCount, overview.ErrorCountTotal, overview.ErrorCountSLA)
	require.EqualValues(t, 4, overview.SuccessCount)
	require.EqualValues(t, 2, overview.ErrorCountSLA,
		"local:/client: 历史失败被同租户成功抵消（2 条不计）；跨租户同后缀与无关请求仍计 2 条")
	require.EqualValues(t, 4, overview.ErrorCountTotal,
		"全部错误总数保持原始行口径=4（去重只作用于 SLA 终态计数）")
}
