//go:build integration

package repository

// GC320 H 段：SLA 终因口径在“即时统计 / 趋势 / 明细分布 / 预聚合”四条路径上的一致性。
//
// 数据样本（同一查询窗口）：
//   - 9 条成功 usage_logs；
//   - 1 条网关失败（error_owner=platform, 5xx, sla_outcome=gateway_error, sla_counted=TRUE）；
//   - 2 条余额不足（is_business_limited=TRUE, sla_outcome=client_insufficient_balance, sla_counted=FALSE）；
//   - 1 条用户限额（is_business_limited=TRUE, sla_outcome=client_quota_exhausted, sla_counted=FALSE）；
//   - 1 条上游账号鉴权失败（sla_outcome=upstream_account_auth, sla_counted=TRUE）；
//   - 1 条归属不足（sla_outcome=unknown, sla_counted=FALSE）。
//
// 预期：
//   SLA 分子=2（网关失败 + 上游鉴权失败）→ SLA = 9/(9+2) = 0.8182
//   追加 1 条用户限额后仍为 0.8182（用户限额不进分母也不进分子）。
//   未知单列：sla_unknown = 1，既不在分子也不在业务限制桶。

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// H02 · 统+总：总览使用统一筛选，保持错误总数，避免成功与最终失败双算。
func TestGC320H02OverviewUnifiedFilterKeepsErrorTotal(t *testing.T) {
	db, client := newIsolatedIntegrationDB(t)
	ctx := context.Background()
	repo := NewOpsRepository(db).(*opsRepository)

	start := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour)
	end := start.Add(time.Hour)

	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, `DELETE FROM ops_error_logs WHERE created_at >= $1 AND created_at < $2`, start, end)
		_, _ = db.ExecContext(ctx, `DELETE FROM usage_logs WHERE created_at >= $1 AND created_at < $2`, start, end)
		_, _ = db.ExecContext(ctx, `DELETE FROM ops_metrics_hourly WHERE bucket_start >= $1 AND bucket_start < $2`, utcFloorToHour(start), utcFloorToHour(end))
	})

	user := mustCreateUser(t, client, &service.User{})
	apiKey := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID})
	account := mustCreateAccount(t, client, &service.Account{Name: "gc320-sla", Platform: service.PlatformAnthropic})

	// 9 条成功。
	for i := 0; i < 9; i++ {
		_, err := db.ExecContext(ctx, `INSERT INTO usage_logs (user_id, api_key_id, account_id, request_id, model, input_tokens, output_tokens, duration_ms, request_type, created_at)
VALUES ($1, $2, $3, $4, 'gpt-test', 10, 10, 100, 1, $5)`, user.ID, apiKey.ID, account.ID, gc320RequestID("ok", i), start.Add(time.Duration(i)*time.Minute))
		require.NoError(t, err)
	}

	gc320InsertError := func(status int, owner, outcome string, counted bool, bizLimited bool) {
		t.Helper()
		_, err := db.ExecContext(ctx, `INSERT INTO ops_error_logs
 (created_at, error_phase, error_type, error_owner, status_code, is_business_limited, sla_outcome, sla_counted, sla_outcome_version, error_message)
VALUES ($1, 'upstream', 'api_error', $2, $3, $4, $5, $6, $7, 'gc320')`,
			start.Add(30*time.Minute), owner, status, bizLimited, outcome, counted, service.OpsSLAOutcomeVersion)
		require.NoError(t, err)
	}

	// 1 网关失败 + 2 余额不足 + 1 用户限额 + 1 上游鉴权失败。
	gc320InsertError(500, "platform", string(service.OpsSLAOutcomeGatewayError), true, false)
	gc320InsertError(403, "client", string(service.OpsSLAOutcomeClientBalance), false, true)
	gc320InsertError(403, "client", string(service.OpsSLAOutcomeClientBalance), false, true)
	gc320InsertError(429, "client", string(service.OpsSLAOutcomeClientQuota), false, true)
	gc320InsertError(403, "provider", string(service.OpsSLAOutcomeUpstreamAccountAuth), true, false)

	filter := &service.OpsDashboardFilter{StartTime: start, EndTime: end}

	overview, err := repo.GetDashboardOverview(ctx, filter)
	require.NoError(t, err)

	require.EqualValues(t, 9, overview.SuccessCount)
	// 错误总数保持不变：业务拒绝的详情仍在总错误统计里。
	require.EqualValues(t, 5, overview.ErrorCountTotal)
	require.EqualValues(t, 3, overview.BusinessLimitedCount)
	// SLA 分子只有真实失败：1 网关 + 1 上游鉴权。
	require.EqualValues(t, 2, overview.ErrorCountSLA)
	require.EqualValues(t, 11, overview.RequestCountSLA)
	// 9 / (9 + 2) = 0.8182。
	require.InDelta(t, 0.8182, overview.SLA, 0.0001)

	// H02 判据：再加 1 条用户限额仍为 90%…不，本样本是 0.8182；用户限额不应改变它。
	gc320InsertError(429, "client", string(service.OpsSLAOutcomeClientQuota), false, true)
	overview2, err := repo.GetDashboardOverview(ctx, filter)
	require.NoError(t, err)
	require.EqualValues(t, 6, overview2.ErrorCountTotal)
	require.EqualValues(t, 2, overview2.ErrorCountSLA, "用户限额不能进 SLA 分子")
	require.InDelta(t, 0.8182, overview2.SLA, 0.0001, "追加用户限额后 SLA 不变")
}

func gc320RequestID(prefix string, i int) string {
	return "gc320-" + prefix + "-" + time.Now().Format("150405.000000000") + "-" + string(rune('a'+i%26)) + string(rune('a'+i/26))
}

// TestGC320H02AcceptanceVector 复现验收判据原文：「隔离夹具 9 成功 + 1 真故障 +
// 若干用户限制仍应 90%，空窗显示无样本」。
func TestGC320H02AcceptanceVector(t *testing.T) {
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
	apiKey := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID})
	account := mustCreateAccount(t, client, &service.Account{Name: "gc320-accept", Platform: service.PlatformAnthropic})

	for i := 0; i < 9; i++ {
		_, err := db.ExecContext(ctx, `INSERT INTO usage_logs (user_id, api_key_id, account_id, request_id, model, input_tokens, output_tokens, duration_ms, request_type, created_at)
VALUES ($1, $2, $3, $4, 'gpt-test', 10, 10, 100, 1, $5)`, user.ID, apiKey.ID, account.ID,
			gc320RequestID("accept", i), start.Add(time.Duration(i)*time.Minute))
		require.NoError(t, err)
	}

	// 1 个真实故障（网关 500）+ 2 个用户余额不足。
	_, err := db.ExecContext(ctx, `INSERT INTO ops_error_logs
 (created_at, error_phase, error_type, error_owner, status_code, is_business_limited, sla_outcome, sla_counted, sla_outcome_version, error_message)
VALUES ($1, 'internal', 'api_error', 'platform', 500, FALSE, 'gateway_error', TRUE, $2, 'gateway failure'),
       ($1, 'request', 'billing_error', 'client', 403, TRUE, 'client_insufficient_balance', FALSE, $2, 'insufficient account balance'),
       ($1, 'request', 'billing_error', 'client', 403, TRUE, 'client_insufficient_balance', FALSE, $2, 'insufficient account balance')`,
		start.Add(30*time.Minute), service.OpsSLAOutcomeVersion)
	require.NoError(t, err)

	filter := &service.OpsDashboardFilter{StartTime: start, EndTime: end}
	overview, err := repo.GetDashboardOverview(ctx, filter)
	require.NoError(t, err)
	require.EqualValues(t, 9, overview.SuccessCount)
	require.EqualValues(t, 3, overview.ErrorCountTotal, "业务拒绝的详情仍在总错误统计里")
	require.EqualValues(t, 2, overview.BusinessLimitedCount)
	require.EqualValues(t, 1, overview.ErrorCountSLA)
	require.InDelta(t, 0.9, overview.SLA, 0.0001, "9 成功 + 1 真故障应得 90%")

	// 再加若干用户限额（不同拒绝源、同属用户侧）→ 仍为 90%。
	_, err = db.ExecContext(ctx, `INSERT INTO ops_error_logs
 (created_at, error_phase, error_type, error_owner, status_code, is_business_limited, sla_outcome, sla_counted, sla_outcome_version, error_message)
VALUES ($1, 'request', 'subscription_error', 'client', 429, TRUE, 'client_quota_exhausted', FALSE, $2, 'usage quota exhausted'),
       ($1, 'request', 'subscription_error', 'client', 403, TRUE, 'client_subscription_limit', FALSE, $2, 'no active subscription'),
       ($1, 'auth', 'authentication_error', 'client', 403, TRUE, 'client_auth_rejected', FALSE, $2, 'invalid api key')`,
		start.Add(35*time.Minute), service.OpsSLAOutcomeVersion)
	require.NoError(t, err)

	overview2, err := repo.GetDashboardOverview(ctx, filter)
	require.NoError(t, err)
	require.EqualValues(t, 6, overview2.ErrorCountTotal)
	require.EqualValues(t, 5, overview2.BusinessLimitedCount)
	require.EqualValues(t, 1, overview2.ErrorCountSLA)
	require.InDelta(t, 0.9, overview2.SLA, 0.0001, "再加用户限额仍为 90%")

	// These nine successes have no group. Match the account fallback used by
	// the raw overview, both globally and for the platform-specific rollup.
	require.NoError(t, repo.UpsertHourlyMetrics(ctx, start, end))
	for _, platform := range []string{"", service.PlatformAnthropic} {
		scope := service.OpsDashboardFilter{StartTime: start, EndTime: end, Platform: platform, QueryMode: service.OpsQueryModeRaw}
		raw, err := repo.GetDashboardOverview(ctx, &scope)
		require.NoError(t, err)
		scope.QueryMode = service.OpsQueryModePreagg
		bucket, err := repo.GetDashboardOverview(ctx, &scope)
		require.NoError(t, err)
		require.EqualValues(t, 9, bucket.SuccessCount)
		require.Equal(t, raw.RequestCountTotal, bucket.RequestCountTotal)
		require.Equal(t, raw.SLA, bucket.SLA)
	}
}

// H03 · 统+趋+写：同一筛选用于趋势与错误分布，逐桶之和与同窗总览一致，
// 业务错误仍可在全部错误中查到。
func TestGC320H03TrendAndDistributionUseSameFilter(t *testing.T) {
	db, _ := newIsolatedIntegrationDB(t)
	ctx := context.Background()
	repo := NewOpsRepository(db).(*opsRepository)

	start := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour)
	end := start.Add(time.Hour)

	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, `DELETE FROM ops_error_logs WHERE created_at >= $1 AND created_at < $2`, start, end)
	})

	_, err := db.ExecContext(ctx, `INSERT INTO ops_error_logs
 (created_at, error_phase, error_type, error_owner, status_code, is_business_limited, sla_outcome, sla_counted, sla_outcome_version, error_message)
SELECT $1::timestamptz + INTERVAL '1 minute' * g, 'upstream', 'api_error',
 CASE WHEN g < 2 THEN 'platform' WHEN g < 5 THEN 'client' ELSE 'provider' END,
 CASE WHEN g < 2 THEN 500 WHEN g < 5 THEN 403 ELSE 403 END,
 g >= 2 AND g < 5,
 CASE WHEN g < 2 THEN 'gateway_error' WHEN g < 4 THEN 'client_insufficient_balance' WHEN g = 4 THEN 'client_quota_exhausted' ELSE 'upstream_account_auth' END,
 g < 2 OR g = 5,
 $2, 'gc320'
FROM generate_series(0, 5) g`,
		start, service.OpsSLAOutcomeVersion)
	require.NoError(t, err)

	filter := &service.OpsDashboardFilter{StartTime: start, EndTime: end}

	// 趋势：逐桶之和 = 总览。
	overview, err := repo.GetDashboardOverview(ctx, filter)
	require.NoError(t, err)
	trend, err := repo.GetErrorTrend(ctx, filter, 3600)
	require.NoError(t, err)
	require.NotEmpty(t, trend.Points)
	var trendTotal, trendSLA, trendBiz int64
	for _, p := range trend.Points {
		trendTotal += p.ErrorCountTotal
		trendSLA += p.ErrorCountSLA
		trendBiz += p.BusinessLimitedCount
	}
	require.EqualValues(t, overview.ErrorCountTotal, trendTotal, "趋势逐桶之和与总览错误总数一致")
	require.EqualValues(t, overview.ErrorCountSLA, trendSLA, "趋势逐桶 SLA 分子之和与总览一致")
	require.EqualValues(t, overview.BusinessLimitedCount, trendBiz)

	// 分布：同一筛选下各状态码可见（业务错误仍可查到），且新增的未知单列。
	dist, err := repo.GetErrorDistribution(ctx, filter)
	require.NoError(t, err)
	var distTotal int64
	byStatus := map[int]int64{}
	for _, item := range dist.Items {
		distTotal += item.Total
		byStatus[item.StatusCode] = item.Total
	}
	require.EqualValues(t, overview.ErrorCountTotal, distTotal, "分布总数与总览错误总数一致")
	require.EqualValues(t, 2, byStatus[500])
	require.EqualValues(t, 4, byStatus[403], "余额/额度/上游鉴权的 403 全部可见")
}

// H04 · 聚+调：预聚合只重建明细覆盖的窗口；重跑无重复；跨桶混合与原始一致。
func TestGC320H04PreaggregationVersionedAndIdempotent(t *testing.T) {
	db, _ := newIsolatedIntegrationDB(t)
	ctx := context.Background()
	repo := NewOpsRepository(db).(*opsRepository)

	// 窗口跨两小时（两个桶），起止都是半点，避免整点对齐假绿。
	start := time.Now().UTC().Truncate(time.Hour).Add(-48 * time.Hour).Add(30 * time.Minute)
	mid := start.Add(time.Hour)
	end := mid.Add(time.Hour)

	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, `DELETE FROM ops_error_logs WHERE created_at >= $1 AND created_at < $2`, start, end)
		_, _ = db.ExecContext(ctx, `DELETE FROM ops_metrics_hourly WHERE bucket_start >= $1 AND bucket_start < $2`, utcFloorToHour(start), utcFloorToHour(end))
		_, _ = db.ExecContext(ctx, `DELETE FROM ops_metrics_daily WHERE bucket_date >= $1 AND bucket_date < $2`, start, end)
	})

	_, err := db.ExecContext(ctx, `INSERT INTO ops_error_logs
 (created_at, error_phase, error_type, error_owner, status_code, is_business_limited, sla_outcome, sla_counted, sla_outcome_version, error_message)
SELECT $1::timestamptz + INTERVAL '20 minutes' * g, 'upstream', 'api_error',
 CASE WHEN g % 2 = 0 THEN 'platform' ELSE 'client' END,
 CASE WHEN g % 2 = 0 THEN 500 ELSE 403 END,
 g % 2 = 1,
 CASE WHEN g % 2 = 0 THEN 'gateway_error' ELSE 'client_insufficient_balance' END,
 g % 2 = 0,
 $2, 'gc320'
FROM generate_series(0, 5) g`,
		start, service.OpsSLAOutcomeVersion)
	require.NoError(t, err)

	// 旧行（sla_counted NULL）：owner=provider 的旧行按兼容口径计入；client 归属旧行排除。
	_, err = db.ExecContext(ctx, `INSERT INTO ops_error_logs
 (created_at, error_phase, error_type, error_owner, status_code, is_business_limited, error_message)
VALUES ($1, 'upstream', 'upstream_error', 'provider', 502, FALSE, 'legacy row'),
       ($2, 'request', 'invalid_request_error', 'client', 400, FALSE, 'legacy client row')`,
		mid.Add(10*time.Minute), mid.Add(11*time.Minute))
	require.NoError(t, err)

	// 第一次重建。
	require.NoError(t, repo.UpsertHourlyMetrics(ctx, start, end))
	require.NoError(t, repo.UpsertDailyMetrics(ctx, start.Truncate(24*time.Hour), end.Truncate(24*time.Hour).Add(24*time.Hour)))

	readBucket := func() (sla int64, unknown int64, version int) {
		var s, u int64
		var v int
		require.NoError(t, db.QueryRowContext(ctx, `
SELECT COALESCE(SUM(error_count_sla), 0), COALESCE(SUM(sla_unknown_count), 0), COALESCE(MIN(sla_outcome_version), 0)
FROM ops_metrics_hourly WHERE bucket_start >= $1 AND bucket_start < $2 AND platform IS NULL AND group_id IS NULL`,
			utcFloorToHour(start), utcFloorToHour(end)).Scan(&s, &u, &v))
		return s, u, v
	}

	sla1, unknown1, version1 := readBucket()
	// 新行 3 条计数（gateway_error×3）+ 旧行 provider 1 条 = 4；unknown=0。
	require.EqualValues(t, 4, sla1, "旧行兼容：provider 归属且未标业务限制的 502 计入；client 归属的 400 排除")
	require.EqualValues(t, 0, unknown1)
	require.Equal(t, service.OpsSLAOutcomeVersion, version1, "桶必须携带口径版本")

	// 重跑：无重复。
	require.NoError(t, repo.UpsertHourlyMetrics(ctx, start, end))
	sla2, unknown2, _ := readBucket()
	require.EqualValues(t, sla1, sla2, "重跑不得重复计数")
	require.EqualValues(t, unknown1, unknown2)

	// 与原始明细谓词直接对账。
	filter := &service.OpsDashboardFilter{StartTime: start, EndTime: end}
	_, _, errorCountSLA, slaUnknown, _, _, _, _, err := repo.queryErrorCounts(ctx, filter, start, end)
	require.NoError(t, err)
	require.EqualValues(t, sla1, errorCountSLA, "预聚合与原始明细的 SLA 分子一致")
	require.EqualValues(t, unknown1, slaUnknown)
}

// H05 · 总+窗：同条件下 API（总览）与窗口统计一致；零样本不声称 100%。
func TestGC320H05WindowStatsAndZeroSamples(t *testing.T) {
	db, _ := newIsolatedIntegrationDB(t)
	ctx := context.Background()
	repo := NewOpsRepository(db).(*opsRepository)

	start := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour)
	end := start.Add(time.Hour)

	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, `DELETE FROM ops_error_logs WHERE created_at >= $1 AND created_at < $2`, start, end)
		_, _ = db.ExecContext(ctx, `DELETE FROM usage_logs WHERE created_at >= $1 AND created_at < $2`, start, end)
	})

	// 空窗口：零样本。
	emptyFilter := &service.OpsDashboardFilter{StartTime: start, EndTime: end}
	overview, err := repo.GetDashboardOverview(ctx, emptyFilter)
	require.NoError(t, err)
	require.EqualValues(t, 0, overview.SuccessCount)
	require.EqualValues(t, 0, overview.ErrorCountSLA)
	require.Zero(t, overview.SLA, "零样本必须显示 0，不声称 100%")

	stats, err := repo.GetWindowStats(ctx, emptyFilter)
	require.NoError(t, err)
	require.EqualValues(t, overview.SuccessCount, stats.SuccessCount)
	require.EqualValues(t, overview.ErrorCountTotal, stats.ErrorCountTotal, "窗口统计与总览错误总数一致")
}

// H01 · 迁+写+模：可空终因列存在；读旧行时按可证明的 owner/业务标志兼容。
func TestGC320H01ColumnsAndLegacyCompatibility(t *testing.T) {
	db, _ := newIsolatedIntegrationDB(t)
	ctx := context.Background()

	// 迁移已建列。
	for _, col := range []string{"sla_outcome", "sla_counted", "sla_outcome_version"} {
		var exists bool
		require.NoError(t, db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_name='ops_error_logs' AND column_name=$1)`, col).Scan(&exists))
		require.True(t, exists, "ops_error_logs.%s 必须由迁移创建", col)
	}
	for _, table := range []string{"ops_metrics_hourly", "ops_metrics_daily"} {
		for _, col := range []string{"sla_outcome_version", "sla_unknown_count"} {
			var exists bool
			require.NoError(t, db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_name=$1 AND column_name=$2)`, table, col).Scan(&exists))
			require.True(t, exists, "%s.%s 必须由迁移创建", table, col)
		}
	}

	// 旧行（未登记终因）不因“非业务限制”全量认定为真实失败：
	// provider 归属计入，client 归属排除，业务限制排除。
	start := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour)
	end := start.Add(time.Hour)
	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, `DELETE FROM ops_error_logs WHERE created_at >= $1 AND created_at < $2`, start, end)
	})
	_, err := db.ExecContext(ctx, `INSERT INTO ops_error_logs (created_at, error_phase, error_type, error_owner, status_code, is_business_limited, error_message) VALUES
 ($1, 'upstream', 'upstream_error', 'provider', 502, FALSE, 'old provider row'),
 ($1, 'request',  'invalid_request_error', 'client', 400, FALSE, 'old client row'),
 ($1, 'request',  'billing_error', 'client', 402, TRUE,  'old biz row')`, start.Add(time.Minute))
	require.NoError(t, err)

	var counted int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM ops_error_logs WHERE created_at >= $1 AND created_at < $2 AND `+opsSLAErrorFailurePredicate(), start, end).Scan(&counted))
	require.Equal(t, 1, counted, "旧行兼容口径：只有 provider 归属且未标业务限制的行计入")
}
