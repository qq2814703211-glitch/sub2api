//go:build integration

package repository

// GC320 H05（1201 退回 · 阻断 2）回归：旧桶有已知历史错误，但该小时错误明细已过期
// （只剩一条成功 usage，或完全为空）时，绝不能把已知历史失败/未知清零并标成当前版本。
//
// 场景（固定过去日期，窗口首尾各半小时，稳定段只覆盖中间那个整点小时）：
//   A：旧版桶 error_count_sla=7/sla_unknown_count=2/success_count=1，错误明细已过期，
//      该小时仍留 1 条 usage → 必须保留 7/2，标 legacy、不重建、版本降到 0，success 仍为 1；
//   B（正控）：旧版桶 7 条 + 错误明细完整（2 条当前口径失败的 raw 行）+ 1 条 usage
//      → 按当前谓词重建为 2，rebuilt=1、legacy=0、版本=1；
//   C（对照）：旧版桶 7 条，明细完全为空（无 usage 无错误）→ 保留 7，legacy=1、rebuilt=0。

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// TestGC320H05PartialExpiredDetailNotRebuilt 复查明镜 1201 阻断 2：一条 usage 不能
// 当作「错误明细仍覆盖该桶」的证据。
func TestGC320H05PartialExpiredDetailNotRebuilt(t *testing.T) {
	db, client := newIsolatedIntegrationDB(t)
	ctx := context.Background()
	repo := NewOpsRepository(db).(*opsRepository)

	// 固定跨日：h 落在午夜前，hFull/hEmpty 在次日（UTC 日界不同）。
	h := time.Date(2026, 12, 19, 14, 0, 0, 0, time.UTC)
	hFull := time.Date(2026, 12, 19, 18, 0, 0, 0, time.UTC)
	hEmpty := time.Date(2026, 12, 19, 22, 0, 0, 0, time.UTC)
	dayStart := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, `DELETE FROM ops_error_logs WHERE created_at >= $1 AND created_at < $2`, dayStart, dayStart.Add(48*time.Hour))
		_, _ = db.ExecContext(ctx, `DELETE FROM usage_logs WHERE created_at >= $1 AND created_at < $2`, dayStart, dayStart.Add(48*time.Hour))
		_, _ = db.ExecContext(ctx, `DELETE FROM ops_metrics_hourly WHERE bucket_start >= $1 AND bucket_start < $2`, dayStart, dayStart.Add(48*time.Hour))
	})

	user := mustCreateUser(t, client, &service.User{})
	apiKey := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID})
	account := mustCreateAccount(t, client, &service.Account{Name: "gc320-partial", Platform: service.PlatformAnthropic})

	insertUsage := func(ts time.Time, rid string) {
		t.Helper()
		_, err := db.ExecContext(ctx, `INSERT INTO usage_logs (user_id, api_key_id, account_id, request_id, model, input_tokens, output_tokens, duration_ms, request_type, created_at)
VALUES ($1, $2, $3, $4, 'gpt-test', 10, 10, 100, 1, $5)`, user.ID, apiKey.ID, account.ID, rid, ts)
		require.NoError(t, err)
	}
	insertLegacyBucket := func(bucket time.Time, sla int64, unknown int64) {
		t.Helper()
		_, err := db.ExecContext(ctx, `INSERT INTO ops_metrics_hourly
 (bucket_start, platform, group_id, success_count, ttft_sample_count, error_count_total,
  business_limited_count, error_count_sla, sla_unknown_count, sla_outcome_version,
  upstream_error_count_excl_429_529, upstream_429_count, upstream_529_count, token_consumed)
VALUES ($1, NULL, NULL, 1, 0, $2, 0, $3, $4, 0, $3, 0, 0, 0)`, bucket, sla, sla, unknown)
		require.NoError(t, err)
	}

	// A：旧桶 7 条失败 + unknown=2，错误明细已过期，只留 1 条 usage。
	insertLegacyBucket(h, 7, 2)
	insertUsage(h.Add(5*time.Minute), "gc320-partial-usage-a")

	// B 正控：旧桶 7 条 + 错误明细完整存在（2 条当前口径计入）+ 1 条 usage。
	insertLegacyBucket(hFull, 7, 0)
	insertUsage(hFull.Add(5*time.Minute), "gc320-partial-usage-b")
	_, err := db.ExecContext(ctx, `INSERT INTO ops_error_logs
 (created_at, error_phase, error_type, error_owner, status_code, is_business_limited, sla_outcome, sla_counted, sla_outcome_version, error_message)
SELECT $1::timestamptz + INTERVAL '1 minute' * g, 'upstream', 'upstream_error', 'provider', 502, FALSE, 'upstream_failure', TRUE, $2, 'gc320 partial full detail'
FROM generate_series(0, 1) g`, hFull.Add(10*time.Minute), service.OpsSLAOutcomeVersion)
	require.NoError(t, err)

	// C 对照：旧桶 7 条，明细完全为空。
	insertLegacyBucket(hEmpty, 7, 0)

	read := func(center time.Time) *service.OpsDashboardOverview {
		t.Helper()
		f := &service.OpsDashboardFilter{
			StartTime: center.Add(-30 * time.Minute),
			EndTime:   center.Add(90 * time.Minute),
			QueryMode: service.OpsQueryModePreagg,
		}
		ov, err := repo.GetDashboardOverview(ctx, f)
		require.NoError(t, err)
		return ov
	}

	ovA := read(h)
	t.Logf("CASE A partial-expired: sla=%d unknown=%d version=%d legacy=%d rebuilt=%d success=%d",
		ovA.ErrorCountSLA, ovA.SLAUnknownCount, ovA.SLAOutcomeVersion, ovA.SLALegacyBucketCount, ovA.SLARebuiltBucketCount, ovA.SuccessCount)
	require.EqualValues(t, 7, ovA.ErrorCountSLA, "错误明细已过期时，旧桶已知的 7 条历史失败必须保留，不能被清零冒充重算")
	require.EqualValues(t, 2, ovA.SLAUnknownCount, "旧桶未知数 2 同样必须保留")
	require.EqualValues(t, 1, ovA.SLALegacyBucketCount, "保留旧值的桶必须显式计为历史口径")
	require.EqualValues(t, 0, ovA.SLARebuiltBucketCount, "只有 usage 没有错误明细的小时不构成可重建证据")
	require.Equal(t, 0, ovA.SLAOutcomeVersion, "响应含无法重算的旧桶时口径版本必须降到 0")
	require.EqualValues(t, 1, ovA.SuccessCount, "旧桶成功数 1 保持")

	ovB := read(hFull)
	t.Logf("CASE B full-detail control: sla=%d version=%d legacy=%d rebuilt=%d success=%d",
		ovB.ErrorCountSLA, ovB.SLAOutcomeVersion, ovB.SLALegacyBucketCount, ovB.SLARebuiltBucketCount, ovB.SuccessCount)
	require.EqualValues(t, 2, ovB.ErrorCountSLA, "错误明细完整时按当前谓词重建为 2")
	require.EqualValues(t, 0, ovB.SLALegacyBucketCount)
	require.EqualValues(t, 1, ovB.SLARebuiltBucketCount)
	require.Equal(t, service.OpsSLAOutcomeVersion, ovB.SLAOutcomeVersion)
	require.EqualValues(t, 1, ovB.SuccessCount)

	ovC := read(hEmpty)
	t.Logf("CASE C empty-detail control: sla=%d version=%d legacy=%d rebuilt=%d success=%d",
		ovC.ErrorCountSLA, ovC.SLAOutcomeVersion, ovC.SLALegacyBucketCount, ovC.SLARebuiltBucketCount, ovC.SuccessCount)
	require.EqualValues(t, 7, ovC.ErrorCountSLA, "明细完全为空时保留旧值 7")
	require.EqualValues(t, 1, ovC.SLALegacyBucketCount)
	require.EqualValues(t, 0, ovC.SLARebuiltBucketCount)
	require.Equal(t, 0, ovC.SLAOutcomeVersion)
}
