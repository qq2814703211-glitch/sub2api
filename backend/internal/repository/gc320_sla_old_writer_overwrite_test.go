//go:build integration

package repository

// GC320 1201 退回 · 阻断 1 回归：旧写者（基线 66879ea1 的 ops_repo_preagg.go 原 upsert）
// 用 ON CONFLICT ... DO UPDATE 覆盖同键小时/日桶时，不写口径列；桶上的口径版本不能
// 仍保留为新版，否则 preagg/auto 会把旧口径数值当新版结果返回（H04「防旧节点混写」）。
//
// 夹具：2 行 client 403 入口鉴权拒绝（新口径不计、旧口径计）+ 1 行 provider 502 且
// is_business_limited=true（新口径计、旧口径不计）→ 新口径 1、旧口径 2，可区分。
//
// 判据：
//   1. 新写者 UpsertHourlyMetrics 后桶 error_count_sla=1、version=1；
//   2. 用基线 66879ea1 原 upsert 覆盖同键后，桶的 sla_outcome_version 必须被守卫降回 0
//      （绝不能旧值 2 挂新版号 1）；
//   3. 随后 GetDashboardOverview 的 raw / preagg / auto 同为 1；
//   4. 日桶同理由新版 1 变旧口径 2 后，sla_outcome_version 同样降回 0。

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func gc320BaselineSQL(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	require.NoError(t, err)
	return string(b)
}

func TestGC320H04OldWriterOverwriteResetsVersion(t *testing.T) {
	db, client := newIsolatedIntegrationDB(t)
	ctx := context.Background()
	repo := NewOpsRepository(db).(*opsRepository)

	bucket := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	end := bucket.Add(time.Hour)
	day := bucket.Truncate(24 * time.Hour)
	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, `DELETE FROM ops_error_logs WHERE created_at >= $1 AND created_at < $2`, bucket, end)
		_, _ = db.ExecContext(ctx, `DELETE FROM ops_metrics_hourly WHERE bucket_start >= $1 AND bucket_start < $2`, bucket, end)
		_, _ = db.ExecContext(ctx, `DELETE FROM ops_metrics_daily WHERE bucket_date >= $1::date AND bucket_date < $2::date`, day, day.Add(48*time.Hour))
	})

	u := mustCreateUser(t, client, &service.User{})
	k := mustCreateApiKey(t, client, &service.APIKey{UserID: u.ID})

	_, err := db.ExecContext(ctx, `INSERT INTO ops_error_logs
 (created_at, user_id, api_key_id, error_phase, error_type, error_owner, status_code, is_business_limited, sla_outcome, sla_counted, sla_outcome_version, error_message)
VALUES ($1, $2, $3, 'request', 'authentication_error', 'client', 403, FALSE, 'client_auth_rejected', FALSE, $4, 'client auth rejected'),
       ($1, $2, $3, 'request', 'authentication_error', 'client', 403, FALSE, 'client_auth_rejected', FALSE, $4, 'client auth rejected 2'),
       ($1, $2, $3, 'upstream', 'upstream_error', 'provider', 502, TRUE, 'upstream_failure', TRUE, $4, 'upstream failure marked business limited (old predicate excluded)')`,
		bucket.Add(45*time.Minute), u.ID, k.ID, service.OpsSLAOutcomeVersion)
	require.NoError(t, err)

	readHour := func() (sla int64, version int) {
		t.Helper()
		require.NoError(t, db.QueryRowContext(ctx, `SELECT error_count_sla, sla_outcome_version
 FROM ops_metrics_hourly WHERE bucket_start = $1 AND platform IS NULL AND group_id IS NULL`, bucket).Scan(&sla, &version))
		return
	}

	// STEP1：新写者写出新口径 1 / version 1。
	require.NoError(t, repo.UpsertHourlyMetrics(ctx, bucket, end))
	sla1, ver1 := readHour()
	t.Logf("STEP1 新写者: error_count_sla=%d version=%d", sla1, ver1)
	require.EqualValues(t, 1, sla1, "新口径只计 provider 502 这一条")
	require.Equal(t, service.OpsSLAOutcomeVersion, ver1)

	// STEP2：基线旧 upsert 覆盖同键（不写版本列）→ 旧口径 2。
	_, err = db.ExecContext(ctx, gc320BaselineSQL(t, "gc320_baseline_66879ea_upsert_hourly.sql"), bucket, end)
	require.NoError(t, err)
	sla2, ver2 := readHour()
	t.Logf("STEP2 旧写者覆盖后桶: error_count_sla=%d version=%d (期望旧口径 2 但版本被守卫降回 0)", sla2, ver2)
	require.EqualValues(t, 2, sla2, "基线旧 upsert 确实把桶覆盖成旧口径 2（夹具可辨）")
	require.Equal(t, 0, ver2, "被旧写者覆盖的桶绝不能保留新版号 1，必须降回 0 供读取侧识别")

	// STEP3：读路径 raw / preagg / auto 同为 1（旧桶明细可证 → 按当前规则重建）。
	winStart := bucket.Add(-30 * time.Minute)
	winEnd := bucket.Add(90 * time.Minute)
	rawFilter := &service.OpsDashboardFilter{StartTime: winStart, EndTime: winEnd, QueryMode: service.OpsQueryModeRaw}
	rawOv, err := repo.GetDashboardOverview(ctx, rawFilter)
	require.NoError(t, err)
	preaggFilter := &service.OpsDashboardFilter{StartTime: winStart, EndTime: winEnd, QueryMode: service.OpsQueryModePreagg}
	preaggOv, err := repo.GetDashboardOverview(ctx, preaggFilter)
	require.NoError(t, err)
	autoFilter := &service.OpsDashboardFilter{StartTime: winStart, EndTime: winEnd, QueryMode: service.OpsQueryModeAuto}
	autoOv, err := repo.GetDashboardOverview(ctx, autoFilter)
	require.NoError(t, err)
	t.Logf("STEP3 raw=%d preagg=%d(auto=%d) version=%d legacy=%d rebuilt=%d",
		rawOv.ErrorCountSLA, preaggOv.ErrorCountSLA, autoOv.ErrorCountSLA,
		preaggOv.SLAOutcomeVersion, preaggOv.SLALegacyBucketCount, preaggOv.SLARebuiltBucketCount)
	require.EqualValues(t, 1, rawOv.ErrorCountSLA)
	require.EqualValues(t, 1, preaggOv.ErrorCountSLA, "旧写者覆盖过的桶必须按原始明细重建回新口径 1，不得沿用旧值 2 却标当前版本")
	require.EqualValues(t, 1, autoOv.ErrorCountSLA)
	require.EqualValues(t, 1, preaggOv.SLARebuiltBucketCount)
	require.EqualValues(t, 0, preaggOv.SLALegacyBucketCount)
	require.Equal(t, service.OpsSLAOutcomeVersion, preaggOv.SLAOutcomeVersion, "重建后按当前规则，可声明当前版本")

	// STEP4：日桶同理由新版 1 被旧写者覆盖成旧口径 2 → 日桶版本也必须降回 0。
	// 先用新写者把小时桶恢复成新口径（1/version 1），再按新口径滚出日桶。
	require.NoError(t, repo.UpsertHourlyMetrics(ctx, bucket, end))
	require.NoError(t, repo.UpsertDailyMetrics(ctx, day, day.Add(24*time.Hour)))
	readDay := func() (sla int64, version int) {
		t.Helper()
		require.NoError(t, db.QueryRowContext(ctx, `SELECT error_count_sla, sla_outcome_version
 FROM ops_metrics_daily WHERE bucket_date = $1::date AND platform IS NULL AND group_id IS NULL`, day).Scan(&sla, &version))
		return
	}
	dSla1, dVer1 := readDay()
	require.EqualValues(t, 1, dSla1)
	require.EqualValues(t, service.OpsSLAOutcomeVersion, dVer1)

	// 旧写者的日聚合从小时桶求和：先把小时桶也换成旧口径，再跑基线旧日 upsert。
	_, err = db.ExecContext(ctx, gc320BaselineSQL(t, "gc320_baseline_66879ea_upsert_hourly.sql"), bucket, end)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, gc320BaselineSQL(t, "gc320_baseline_66879ea_upsert_daily.sql"), day, day.Add(24*time.Hour))
	require.NoError(t, err)
	dSla2, dVer2 := readDay()
	t.Logf("STEP4 旧写者覆盖日桶后: error_count_sla=%d version=%d", dSla2, dVer2)
	require.EqualValues(t, 2, dSla2, "基线旧日 upsert 把日桶覆盖成旧口径 2")
	require.Equal(t, 0, dVer2, "被旧写者覆盖的日桶同样不能保留新版号")
}
