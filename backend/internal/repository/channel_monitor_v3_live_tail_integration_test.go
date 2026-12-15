//go:build integration

package repository

import (
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestChannelMonitorV3LiveTailLateRequest(t *testing.T) {
	db, client := newIsolatedIntegrationDB(t)
	ctx := t.Context()
	repo := &channelMonitorV3Repository{db: db, v2: &channelMonitorV2Repository{db: db}}
	_, err := db.ExecContext(ctx, `SELECT setval(pg_get_serial_sequence('groups', 'id'), 11, false)`)
	require.NoError(t, err)
	group := mustCreateGroup(t, client, &service.Group{Name: "V3 group 11", Platform: service.PlatformOpenAI})
	require.EqualValues(t, 11, group.ID)
	user := mustCreateUser(t, client, &service.User{})
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID, GroupID: &group.ID})
	account := mustCreateAccount(t, client, &service.Account{Name: "V3 live tail", Platform: group.Platform})

	zone := time.FixedZone("UTC+8", 8*60*60)
	day := time.Now().In(zone).AddDate(0, 0, -1)
	bucket := time.Date(day.Year(), day.Month(), day.Day(), 15, 40, 0, 0, zone)
	through := bucket.Add(2 * time.Minute)
	lateAt := bucket.Add(3*time.Minute + 35*time.Second)
	end := bucket.Add(5 * time.Minute)
	filter := service.ChannelMonitorV2Filter{Range: "90m", Start: end.Add(-90 * time.Minute), End: end, Bucket: 5 * time.Minute}
	scope := service.ChannelMonitorV3BoardScope{GroupIDs: []int64{group.ID}, Platforms: []string{group.Platform}, CacheAverageWindowMinutes: 30}
	fallback := channelMonitorV3ProbeFallback{repo: repo, scope: scope}
	readBoard := func(withProbes bool) *service.ChannelMonitorV2Matrix {
		t.Helper()
		matrix, err := repo.v2.getMatrix(ctx, filter, v3BoardConfig(scope), service.ChannelMonitorV2GroupByPlatformGroup, true, nil)
		require.NoError(t, err)
		require.NoError(t, fallback.applyLiveTail(ctx, matrix, filter, 5, true))
		if withProbes {
			fallback.applyProbeFallbackToMatrix(ctx, matrix, filter, 5, true)
		}
		return matrix
	}
	lastPoint := func(matrix *service.ChannelMonitorV2Matrix) service.ChannelMonitorV2TrendPoint {
		t.Helper()
		require.Len(t, matrix.Items, 1)
		require.Equal(t, &group.ID, matrix.Items[0].GroupID)
		require.Len(t, matrix.Items[0].Buckets, 1)
		point := matrix.Items[0].Buckets[0]
		require.True(t, point.BucketStart.Equal(bucket), "bucket_start=%s", point.BucketStart)
		return point
	}
	require.NoError(t, repo.v2.RecomputeRange(ctx, filter.Start, through))
	var storedThrough time.Time
	require.NoError(t, db.QueryRowContext(ctx, `SELECT data_through FROM channel_monitor_v2_watermarks WHERE id = 1`).Scan(&storedThrough))
	require.True(t, storedThrough.Equal(through))
	require.Empty(t, readBoard(false).Items[0].Buckets)

	_, err = db.ExecContext(ctx, `INSERT INTO channel_monitor_v3_probe_samples (group_id, status, ttft_ms, checked_at) VALUES ($1, $2, 50, $3)`,
		group.ID, service.MonitorStatusOperational, bucket.Add(3*time.Minute))
	require.NoError(t, err)
	probe := lastPoint(readBoard(true))
	require.Equal(t, service.ChannelMonitorBucketSourceProbe, probe.Source)
	require.EqualValues(t, 50, *probe.Metrics.TTFT.P50Ms)

	var storedAt time.Time
	require.NoError(t, db.QueryRowContext(ctx, `
		INSERT INTO usage_logs (user_id, api_key_id, account_id, group_id, request_id, model, created_at,
		                        actual_cost, input_tokens, cache_read_tokens, first_token_ms, duration_ms)
		VALUES ($1, $2, $3, $4, 'group-11-late', 'v3-model', $5, 1, 60, 40, 800, 1200)
		RETURNING created_at`, user.ID, key.ID, account.ID, group.ID, lateAt).Scan(&storedAt))
	require.True(t, storedAt.Equal(lateAt))
	var minutes int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM channel_monitor_v2_metrics_1m WHERE group_id = $1`, group.ID).Scan(&minutes))
	require.Zero(t, minutes)

	live := lastPoint(readBoard(false))
	require.Equal(t, service.ChannelMonitorBucketSourceReal, live.Source)
	require.EqualValues(t, 1, live.Metrics.RequestCount)
	require.EqualValues(t, 1, live.Metrics.SuccessRequests)
	require.EqualValues(t, 1000, *live.Metrics.TTFT.P50Ms)
	require.InDelta(t, 0.4, live.Metrics.CacheRate, 1e-9)
	require.Equal(t, live, lastPoint(readBoard(true)))

	require.NoError(t, repo.v2.RecomputeScheduledRange(ctx, through, end))
	require.NoError(t, db.QueryRowContext(ctx, `SELECT data_through FROM channel_monitor_v2_watermarks WHERE id = 1`).Scan(&storedThrough))
	require.True(t, storedThrough.Equal(end))
	var rollupSuccess int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT success_requests FROM channel_monitor_v2_metrics_rollup WHERE bucket_seconds = 300 AND group_id = $1 AND bucket_start = $2`, group.ID, bucket).Scan(&rollupSuccess))
	require.EqualValues(t, 1, rollupSuccess)
	aggregated := lastPoint(readBoard(true))
	require.Equal(t, live.Metrics, aggregated.Metrics)
	require.Equal(t, live.Health, aggregated.Health)
	t.Logf("group=%d watermarks=%s→%s raw=%s bucket=%s probe_ttft=%d requests=%d→%d rollup_success=%d cache=%.2f", group.ID,
		through.Format("15:04:05"), end.Format("15:04:05"), storedAt.In(zone).Format("15:04:05"), bucket.Format("15:04:05"),
		*probe.Metrics.TTFT.P50Ms, live.Metrics.RequestCount, aggregated.Metrics.RequestCount, rollupSuccess, live.Metrics.CacheRate)
}
