//go:build integration

package repository

import (
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestChannelMonitorV2ErrorAggregationExcludesProbeFailures(t *testing.T) {
	db, client := newIsolatedIntegrationDB(t)
	ctx := t.Context()
	v2 := &channelMonitorV2Repository{db: db}
	v3 := &channelMonitorV3Repository{db: db, v2: v2}
	group := mustCreateGroup(t, client, &service.Group{Name: "probe error group", Platform: service.PlatformOpenAI})
	user := mustCreateUser(t, client, &service.User{})
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID, GroupID: &group.ID})
	account := mustCreateAccount(t, client, &service.Account{Name: "probe error account", Platform: group.Platform})
	scope := service.ChannelMonitorV3BoardScope{GroupIDs: []int64{group.ID}, Platforms: []string{group.Platform}, CacheAverageWindowMinutes: 30}
	fallback := channelMonitorV3ProbeFallback{repo: v3, scope: scope}
	start := time.Now().UTC().Truncate(5 * time.Minute).Add(-10 * time.Minute)
	mixed := start.Add(5 * time.Minute)
	require.NoError(t, v2.RecomputeScheduledRange(ctx, start.Add(-5*time.Minute), start))

	insertError := func(at time.Time, requestID, agent any, status int) {
		t.Helper()
		var id int64
		require.NoError(t, db.QueryRowContext(ctx, `
			INSERT INTO ops_error_logs (created_at, platform, group_id, user_id, account_id, request_id,
				model, user_agent, error_phase, error_type, error_owner, status_code, error_message)
			VALUES ($1, $2, $3, $4, $5, $6, 'probe-error-model', $7, 'upstream', 'api_error', 'provider', $8, 'test failure')
			RETURNING id`, at, group.Platform, group.ID, user.ID, account.ID, requestID, agent, status).Scan(&id))
		require.Positive(t, id)
	}
	insertSuccess := func(at time.Time, id, agent string, cacheRead int) {
		t.Helper()
		_, err := db.ExecContext(ctx, `
			INSERT INTO usage_logs (user_id, api_key_id, account_id, group_id, model, request_id, created_at,
				user_agent, actual_cost, input_tokens, cache_read_tokens, first_token_ms, duration_ms)
			VALUES ($1, $2, $3, $4, 'probe-error-model', $5, $6, $7, 1, 100 - $8, $8, 90, 450)`,
			user.ID, key.ID, account.ID, group.ID, id, at, agent, cacheRead)
		require.NoError(t, err)
	}
	readBucket := func(start time.Time) service.ChannelMonitorV2TrendPoint {
		t.Helper()
		filter := service.ChannelMonitorV2Filter{Range: "90m", Bucket: 5 * time.Minute, Start: start, End: start.Add(5 * time.Minute)}
		matrix, err := v2.getMatrix(ctx, filter, v3BoardConfig(scope), service.ChannelMonitorV2GroupByPlatformGroup, true, nil)
		require.NoError(t, err)
		require.NoError(t, fallback.applyLiveTail(ctx, matrix, filter, 5, true))
		fallback.applyProbeFallbackToMatrix(ctx, matrix, filter, 5, true)
		require.Len(t, matrix.Items, 1)
		require.Len(t, matrix.Items[0].Buckets, 1)
		return matrix.Items[0].Buckets[0]
	}
	readAggregatedErrors := func(start time.Time) [4]int64 {
		t.Helper()
		var errors [4]int64
		require.NoError(t, db.QueryRowContext(ctx, `SELECT
			(SELECT COALESCE(SUM(error_requests), 0) FROM channel_monitor_v2_metrics_1m WHERE group_id = $1 AND bucket_start >= $2 AND bucket_start < $3),
			(SELECT COALESCE(SUM(error_requests), 0) FROM channel_monitor_v2_user_metrics_1m WHERE group_id = $1 AND bucket_start >= $2 AND bucket_start < $3),
			(SELECT COALESCE(SUM(error_requests), 0) FROM channel_monitor_v2_error_metrics_1m WHERE group_id = $1 AND bucket_start >= $2 AND bucket_start < $3),
			(SELECT COALESCE(SUM(error_requests), 0) FROM channel_monitor_v2_metrics_rollup WHERE group_id = $1 AND bucket_seconds = 300 AND bucket_start = $2)`,
			group.ID, start, start.Add(5*time.Minute)).Scan(&errors[0], &errors[1], &errors[2], &errors[3]))
		return errors
	}

	insertError(start.Add(time.Minute), "probe-only", service.ProbeUserAgent, 502)
	insertError(start.Add(time.Minute), "", service.ProbeUserAgent, 502)
	insertError(start.Add(time.Minute), nil, service.ProbeUserAgent, 502)
	insertSuccess(start.Add(time.Minute), "probe-usage", service.ProbeUserAgent, 100)
	require.NoError(t, v3.InsertProbeSamples(ctx, []service.ChannelMonitorV3ProbeSample{
		{GroupID: group.ID, CheckedAt: start.Add(time.Minute)},
		{GroupID: group.ID, CheckedAt: mixed.Add(time.Minute)},
	}))

	probe := readBucket(start)
	require.Equal(t, service.ChannelMonitorBucketSourceProbe, probe.Source)
	require.EqualValues(t, 1, probe.Metrics.RequestCount)
	require.EqualValues(t, 1, probe.Metrics.ErrorRequests)
	require.NotNil(t, probe.Metrics.CacheRateKnown)
	require.False(t, *probe.Metrics.CacheRateKnown)
	require.Equal(t, "critical", probe.Health.Overall)
	require.NoError(t, v2.RecomputeScheduledRange(ctx, start, mixed))
	probeCounts := readAggregatedErrors(start)
	require.Equal(t, [4]int64{}, probeCounts, "probe errors must be absent from all four aggregate reads")
	require.Equal(t, probe, readBucket(start))

	// A probe log sharing a request ID must never hide the genuine earlier error.
	insertError(mixed.Add(time.Minute), "shared", nil, 429)
	insertError(mixed.Add(2*time.Minute), "shared", service.ProbeUserAgent, 502)
	insertError(mixed.Add(2*time.Minute), "", service.ProbeUserAgent, 502)
	insertError(mixed.Add(2*time.Minute), "", "", 502)
	insertSuccess(mixed.Add(3*time.Minute), "organic-usage", "client", 30)
	live := readBucket(mixed)
	require.Equal(t, service.ChannelMonitorBucketSourceReal, live.Source)
	require.EqualValues(t, 3, live.Metrics.RequestCount)
	require.EqualValues(t, 2, live.Metrics.ErrorRequests)
	require.EqualValues(t, 1, live.Metrics.SuccessRequests)
	require.InDelta(t, 0.3, live.Metrics.CacheRate, 1e-9)

	require.NoError(t, v2.RecomputeScheduledRange(ctx, mixed, mixed.Add(5*time.Minute)))
	mixedCounts := readAggregatedErrors(mixed)
	require.Equal(t, [4]int64{2, 2, 2, 2}, mixedCounts)
	aggregated := readBucket(mixed)
	require.Equal(t, live.Metrics, aggregated.Metrics)
	require.Equal(t, live.Health, aggregated.Health)
	probeWithAverage := readBucket(start)
	require.Equal(t, service.ChannelMonitorBucketSourceProbe, probeWithAverage.Source)
	require.EqualValues(t, 1, probeWithAverage.Metrics.ErrorRequests)
	require.NotNil(t, probeWithAverage.Metrics.CacheRateKnown)
	require.True(t, *probeWithAverage.Metrics.CacheRateKnown)
	require.InDelta(t, 0.3, probeWithAverage.Metrics.CacheRate, 1e-9)
	var rateLimited, upstream5xx int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT
		COALESCE(SUM(error_requests) FILTER (WHERE error_category = 'rate_or_capacity'), 0),
		COALESCE(SUM(error_requests) FILTER (WHERE error_category = 'upstream_5xx'), 0)
		FROM channel_monitor_v2_error_metrics_1m WHERE group_id = $1 AND bucket_start >= $2`, group.ID, mixed).Scan(&rateLimited, &upstream5xx))
	require.EqualValues(t, 1, rateLimited)
	require.EqualValues(t, 1, upstream5xx)
	var auditRows int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM ops_error_logs WHERE group_id = $1 AND user_agent = $2`, group.ID, service.ProbeUserAgent).Scan(&auditRows))
	require.EqualValues(t, 5, auditRows)
	probes, err := v3.ListProbeSamples(ctx, start, mixed.Add(5*time.Minute))
	require.NoError(t, err)
	require.Len(t, probes, 2)
	for _, sample := range probes {
		require.False(t, sample.Success)
	}
	t.Logf("probe-only aggregate errors=%v probe count=1; mixed aggregate errors=%v organic requests=%d; stored probe samples=%d ops audit rows=%d probe cache average=%.2f", probeCounts, mixedCounts, aggregated.Metrics.RequestCount, len(probes), auditRows, probeWithAverage.Metrics.CacheRate)
}
