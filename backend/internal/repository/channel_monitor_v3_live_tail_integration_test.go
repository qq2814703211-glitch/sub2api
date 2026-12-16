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
		if withProbes {
			require.NoError(t, fallback.applyProbeFallbackToMatrix(ctx, matrix, filter, 5, true))
		} else {
			require.NoError(t, fallback.applyLiveTail(ctx, matrix, filter, 5, true))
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

func TestChannelMonitorV3LiveTailCompletesPartialBucket(t *testing.T) {
	db, client := newIsolatedIntegrationDB(t)
	ctx := t.Context()
	v2 := &channelMonitorV2Repository{db: db}
	v3 := &channelMonitorV3Repository{db: db, v2: v2}
	group := mustCreateGroup(t, client, &service.Group{Name: "partial group", Platform: service.PlatformOpenAI})
	denied := mustCreateGroup(t, client, &service.Group{Name: "denied group", Platform: group.Platform})
	user := mustCreateUser(t, client, &service.User{})
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID, GroupID: &group.ID})
	deniedKey := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID, GroupID: &denied.ID})
	account := mustCreateAccount(t, client, &service.Account{Name: "partial account", Platform: group.Platform})
	end := time.Now().UTC().Truncate(5 * time.Minute)
	bucket := end.Add(-5 * time.Minute)
	through := bucket.Add(2 * time.Minute)
	filter := service.ChannelMonitorV2Filter{
		Range: "90m", Start: end.Add(-90 * time.Minute), End: end, Bucket: 5 * time.Minute,
		Models: []string{"selected-model"}, Platforms: []string{group.Platform},
		RestrictGroups: true, AllowedGroupIDs: []int64{group.ID},
	}
	scope := service.ChannelMonitorV3BoardScope{
		GroupIDs: []int64{group.ID, denied.ID}, Platforms: []string{group.Platform, service.PlatformAnthropic},
	}
	fallback := channelMonitorV3ProbeFallback{repo: v3, scope: scope}
	insertUsage := func(at time.Time, key *service.APIKey, id, model string, input, cache, ttft int64) {
		t.Helper()
		_, err := db.ExecContext(ctx, `
			INSERT INTO usage_logs (user_id, api_key_id, account_id, group_id, request_id, model, requested_model,
				created_at, actual_cost, input_tokens, cache_read_tokens, first_token_ms, duration_ms)
			VALUES ($1, $2, $3, $4, $5, 'upstream-model', $6, $7, 1, $8, $9, $10, 2500)`,
			user.ID, key.ID, account.ID, *key.GroupID, id, model, at, input, cache, ttft)
		require.NoError(t, err)
	}
	insertError := func(at time.Time, groupID int64, platform, id string, status int) {
		t.Helper()
		_, err := db.ExecContext(ctx, `
			INSERT INTO ops_error_logs (created_at, platform, group_id, user_id, request_id, model, requested_model,
				error_phase, error_type, error_owner, status_code, error_message, upstream_errors)
			VALUES ($1, $2, $3, $4, $5, 'upstream-model', 'selected-model', 'upstream', 'api_error', 'provider', $6,
				'test error', '[{},{}]')`, at, platform, groupID, user.ID, id, status)
		require.NoError(t, err)
	}
	readMatrix := func(admin bool) *service.ChannelMonitorV2Matrix {
		t.Helper()
		matrix, err := v2.getMatrix(ctx, filter, v3BoardConfig(scope), service.ChannelMonitorV2GroupByPlatformGroupModel, admin, nil)
		require.NoError(t, err)
		return matrix
	}
	lastPoint := func(matrix *service.ChannelMonitorV2Matrix) service.ChannelMonitorV2TrendPoint {
		t.Helper()
		require.Len(t, matrix.Items, 1)
		row := matrix.Items[0]
		require.Equal(t, &group.ID, row.GroupID)
		require.Equal(t, "selected-model", row.Model)
		require.Len(t, row.Buckets, 2)
		require.True(t, row.Buckets[1].BucketStart.Equal(bucket))
		return row.Buckets[1]
	}
	insertUsage(bucket.Add(-time.Minute), key, "previous", "selected-model", 100, 0, 90)
	insertUsage(bucket.Add(30*time.Second), key, "before-watermark", "selected-model", 100, 0, 90)
	insertError(bucket.Add(time.Minute), group.ID, group.Platform, "retried-error", 429)
	require.NoError(t, v2.RecomputeScheduledRange(ctx, filter.Start, through))
	partial := readMatrix(true)
	require.EqualValues(t, 2, lastPoint(partial).Metrics.RequestCount)
	previous := partial.Items[0].Buckets[0]
	var storedSuccess, storedErrors int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT SUM(success_requests), SUM(error_requests)
		FROM channel_monitor_v2_metrics_1m WHERE group_id = $1 AND bucket_start >= $2 AND bucket_start < $3`,
		group.ID, bucket, through).Scan(&storedSuccess, &storedErrors))
	require.EqualValues(t, 1, storedSuccess)
	require.EqualValues(t, 1, storedErrors)

	insertUsage(through, key, "at-watermark", "selected-model", 20, 80, 2400)
	insertError(through.Add(30*time.Second), group.ID, group.Platform, "retried-error", 502)
	insertError(through.Add(time.Minute), group.ID, group.Platform, "ignored-403", 403)
	insertUsage(through, key, "other-model", "other-model", 1000, 0, 50)
	insertUsage(through, deniedKey, "denied-usage", "selected-model", 1000, 0, 50)
	insertError(through, denied.ID, group.Platform, "denied-error", 502)
	insertError(through, group.ID, service.PlatformAnthropic, "wrong-platform", 502)

	require.NoError(t, fallback.applyLiveTail(ctx, partial, filter, 5, true))
	live := lastPoint(partial)
	require.Equal(t, previous, partial.Items[0].Buckets[0])
	require.Equal(t, service.ChannelMonitorBucketSourceReal, live.Source)
	require.EqualValues(t, 4, live.Metrics.RequestCount)
	require.EqualValues(t, 2, live.Metrics.ErrorRequests)
	require.EqualValues(t, 2, live.Metrics.SuccessRequests)
	require.EqualValues(t, 200, live.Metrics.CacheRateDenominator)
	require.InDelta(t, 0.4, live.Metrics.CacheRate, 1e-9)
	require.InDelta(t, 1.0/3, live.Metrics.ErrorRate, 1e-9)
	require.EqualValues(t, 100, *live.Metrics.TTFT.P50Ms)
	require.EqualValues(t, 3000, *live.Metrics.TTFT.P95Ms)
	require.EqualValues(t, 4, *live.Metrics.UpstreamAttemptCount)
	require.NoError(t, fallback.applyLiveTail(ctx, partial, filter, 5, true))
	require.Equal(t, live, lastPoint(partial))

	viewer := readMatrix(false)
	require.NoError(t, fallback.applyLiveTail(ctx, viewer, filter, 5, false))
	viewerPoint := lastPoint(viewer)
	require.Nil(t, viewerPoint.Metrics.UpstreamAttemptCount)
	require.Nil(t, viewerPoint.Metrics.UpstreamAffectedRequests)
	require.Equal(t, live.Health, viewerPoint.Health)

	require.NoError(t, v2.RecomputeScheduledRange(ctx, bucket, end))
	aggregated := readMatrix(true)
	require.NoError(t, fallback.applyLiveTail(ctx, aggregated, filter, 5, true))
	require.Equal(t, live.Metrics, lastPoint(aggregated).Metrics)
	require.Equal(t, live.Health, lastPoint(aggregated).Health)
	t.Logf("partial aggregate success=%d error=%d; whole bucket requests=%d errors=%d cache=%.2f ttft_p50=%d ttft_p95=%d; aggregate handoff requests=%d",
		storedSuccess, storedErrors, live.Metrics.RequestCount, live.Metrics.ErrorRequests, live.Metrics.CacheRate,
		*live.Metrics.TTFT.P50Ms, *live.Metrics.TTFT.P95Ms, lastPoint(aggregated).Metrics.RequestCount)
}

func TestChannelMonitorV3LiveTailCrossBucketDedup(t *testing.T) {
	db, client := newIsolatedIntegrationDB(t)
	ctx := t.Context()
	v2 := &channelMonitorV2Repository{db: db}
	v3 := &channelMonitorV3Repository{db: db, v2: v2}
	group := mustCreateGroup(t, client, &service.Group{Name: "cross bucket", Platform: service.PlatformOpenAI})
	user := mustCreateUser(t, client, &service.User{})
	scope := service.ChannelMonitorV3BoardScope{GroupIDs: []int64{group.ID}, Platforms: []string{group.Platform}}
	fallback := channelMonitorV3ProbeFallback{repo: v3, scope: scope}
	start := time.Now().UTC().Truncate(5 * time.Minute).Add(-20 * time.Minute)
	through := start.Add(2 * time.Minute)
	end := start.Add(10 * time.Minute)
	filter := service.ChannelMonitorV2Filter{Range: "90m", Bucket: 5 * time.Minute, Start: end.Add(-90 * time.Minute), End: end}
	insert := func(at time.Time, id string) {
		t.Helper()
		var stored time.Time
		require.NoError(t, db.QueryRowContext(ctx, `INSERT INTO ops_error_logs
			(created_at, platform, group_id, user_id, request_id, model, error_phase, error_type, error_owner, status_code, error_message)
			VALUES ($1, $2, $3, $4, $5, 'cross-bucket-model', 'upstream', 'api_error', 'provider', 502, 'cross bucket 502')
			RETURNING created_at`, at, group.Platform, group.ID, user.ID, id).Scan(&stored))
		require.True(t, stored.Equal(at))
	}
	read := func() *service.ChannelMonitorV2Matrix {
		t.Helper()
		matrix, err := v2.getMatrix(ctx, filter, v3BoardConfig(scope), service.ChannelMonitorV2GroupByPlatformGroup, true, nil)
		require.NoError(t, err)
		require.Len(t, matrix.Items, 1)
		return matrix
	}
	counts := func(matrix *service.ChannelMonitorV2Matrix) [2]int64 {
		var errors [2]int64
		for _, point := range matrix.Items[0].Buckets {
			if point.BucketStart.Equal(start) {
				errors[0] = point.Metrics.ErrorRequests
			}
			if point.BucketStart.Equal(start.Add(5 * time.Minute)) {
				errors[1] = point.Metrics.ErrorRequests
			}
		}
		return errors
	}
	insert(start.Add(-4*time.Minute), "outside-recomputed-range")
	insert(start.Add(time.Minute), "same-request")
	require.NoError(t, v2.RecomputeScheduledRange(ctx, filter.Start, through))
	partial := read()
	require.True(t, partial.Coverage.DataThrough.Equal(through))
	require.Equal(t, [2]int64{1, 0}, counts(partial))
	require.Len(t, partial.Items[0].Buckets, 2)
	previous := partial.Items[0].Buckets[0]
	require.True(t, previous.BucketStart.Equal(start.Add(-5*time.Minute)))

	insert(start.Add(6*time.Minute), "same-request")
	insert(start.Add(7*time.Minute), "different-request")
	_, err := db.ExecContext(ctx, `INSERT INTO channel_monitor_v3_probe_samples (group_id, status, ttft_ms, checked_at)
		VALUES ($1, $2, 50, $3)`, group.ID, service.MonitorStatusOperational, start.Add(3*time.Minute))
	require.NoError(t, err)

	// Failed raw reads must preserve the old partial point until a retry succeeds.
	_, err = db.ExecContext(ctx, `ALTER TABLE ops_error_logs RENAME TO unavailable_ops_error_logs`)
	require.NoError(t, err)
	require.ErrorContains(t, fallback.applyLiveTail(ctx, partial, filter, 5, true), `relation "ops_error_logs" does not exist`)
	require.Equal(t, [2]int64{1, 0}, counts(partial))
	require.Equal(t, previous, partial.Items[0].Buckets[0])
	_, err = db.ExecContext(ctx, `ALTER TABLE unavailable_ops_error_logs RENAME TO ops_error_logs`)
	require.NoError(t, err)

	require.NoError(t, fallback.applyLiveTail(ctx, partial, filter, 5, true))
	live := counts(partial)
	require.True(t, partial.Coverage.DataThrough.Equal(through))
	require.Equal(t, previous, partial.Items[0].Buckets[0])
	t.Run("clears old partial point", func(t *testing.T) {
		require.Equal(t, [2]int64{0, 2}, live)
		require.Len(t, partial.Items[0].Buckets, 2)
		require.True(t, partial.Items[0].Buckets[1].BucketStart.Equal(start.Add(5*time.Minute)))
	})
	t.Run("cleared point uses probe fallback", func(t *testing.T) {
		matrix := read()
		require.NoError(t, fallback.applyLiveTail(ctx, matrix, filter, 5, true))
		fallback.applyProbeFallbackToMatrix(ctx, matrix, filter, 5, true)
		require.Len(t, matrix.Items[0].Buckets, 3)
		require.Equal(t, previous, matrix.Items[0].Buckets[0])
		probe := matrix.Items[0].Buckets[1]
		require.True(t, probe.BucketStart.Equal(start))
		require.Equal(t, service.ChannelMonitorBucketSourceProbe, probe.Source)
		require.EqualValues(t, 1, probe.Metrics.RequestCount)
		require.EqualValues(t, 50, *probe.Metrics.TTFT.P50Ms)
		require.Equal(t, partial.Items[0].Buckets[len(partial.Items[0].Buckets)-1], matrix.Items[0].Buckets[2])
	})

	require.NoError(t, v2.RecomputeScheduledRange(ctx, start, end))
	aggregated := read()
	require.True(t, aggregated.Coverage.DataThrough.Equal(end))
	require.NoError(t, fallback.applyLiveTail(ctx, aggregated, filter, 5, true))
	rollup := counts(aggregated)
	var storedErrors, rawRows int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COALESCE(SUM(error_requests), 0)
		FROM channel_monitor_v2_metrics_1m WHERE group_id = $1 AND bucket_start >= $2 AND bucket_start < $3`,
		group.ID, start, end).Scan(&storedErrors))
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM ops_error_logs WHERE group_id = $1`, group.ID).Scan(&rawRows))
	t.Logf("watermark=%s→%s errors live=%v rollup=%v stored=%d raw_rows=%d preserved_bucket=%s",
		through.Format(time.RFC3339), end.Format(time.RFC3339), live, rollup, storedErrors, rawRows, previous.BucketStart.Format(time.RFC3339))
	require.Equal(t, [2]int64{0, 2}, rollup)
	require.Equal(t, rollup, live)
	require.EqualValues(t, 2, storedErrors)
	require.EqualValues(t, 4, rawRows)
	require.Equal(t, previous, aggregated.Items[0].Buckets[0])
	require.Len(t, aggregated.Items[0].Buckets, 2)
	require.Equal(t, aggregated.Items[0].Buckets[1].Metrics, partial.Items[0].Buckets[1].Metrics)
	require.Equal(t, aggregated.Items[0].Buckets[1].Health, partial.Items[0].Buckets[1].Health)
}

func TestChannelMonitorV3LiveTailBoundsAndFailure(t *testing.T) {
	db, client := newIsolatedIntegrationDB(t)
	ctx := t.Context()
	v3 := &channelMonitorV3Repository{db: db}
	group := mustCreateGroup(t, client, &service.Group{Name: "live bounds", Platform: service.PlatformOpenAI})
	user := mustCreateUser(t, client, &service.User{})
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID, GroupID: &group.ID})
	account := mustCreateAccount(t, client, &service.Account{Name: "bounds account", Platform: group.Platform})
	fallback := channelMonitorV3ProbeFallback{repo: v3, scope: service.ChannelMonitorV3BoardScope{GroupIDs: []int64{group.ID}, Platforms: []string{group.Platform}}}
	now := time.Now().UTC()
	current := now.Truncate(5 * time.Minute)
	end := current.Add(10 * time.Minute)
	filter := service.ChannelMonitorV2Filter{Start: end.Add(-24 * time.Hour), End: end, Bucket: 5 * time.Minute}
	for _, event := range []struct {
		id string
		at time.Time
	}{
		{"outside-live-window", end.Add(-90*time.Minute - time.Microsecond)},
		{"current-bucket", now.Truncate(time.Microsecond)},
		{"future-in-window", end.Add(-time.Second)},
		{"end-exclusive", end},
	} {
		_, err := db.ExecContext(ctx, `
			INSERT INTO usage_logs (user_id, api_key_id, account_id, group_id, model, request_id, created_at, actual_cost)
			VALUES ($1, $2, $3, $4, 'live-model', $5, $6, 1)`, user.ID, key.ID, account.ID, group.ID, event.id, event.at)
		require.NoError(t, err)
	}
	_, err := db.ExecContext(ctx, `
		INSERT INTO ops_error_logs (created_at, platform, group_id, model, error_phase, error_type, error_owner, status_code, error_message)
		VALUES ($1, $2, $3, 'failure-only', 'upstream', 'api_error', 'provider', 502, 'test error')`, now, group.Platform, group.ID)
	require.NoError(t, err)

	matrix := &service.ChannelMonitorV2Matrix{GroupBy: service.ChannelMonitorV2GroupByPlatformGroupModel}
	require.NoError(t, fallback.applyLiveTail(ctx, matrix, filter, 5, true))
	require.Len(t, matrix.Items, 2)
	failure := matrix.Items[0]
	require.Equal(t, "failure-only", failure.Model)
	require.Len(t, failure.Buckets, 1)
	require.True(t, failure.Buckets[0].BucketStart.Equal(current))
	require.EqualValues(t, 1, failure.Buckets[0].Metrics.ErrorRequests)
	require.EqualValues(t, 1, failure.Buckets[0].Metrics.ErrorRate)
	actual := matrix.Items[1]
	require.Equal(t, "live-model", actual.Model)
	require.Len(t, actual.Buckets, 1)
	require.True(t, actual.Buckets[0].BucketStart.Equal(current))
	require.EqualValues(t, 1, actual.Buckets[0].Metrics.RequestCount)
	t.Logf("bounded raw reads returned only current bucket %s, one success and one model with failures only", current.Format(time.RFC3339))

	// PostgreSQL rejects the error query after usage has been read. A partial
	// overlay would cause probe fallback to skip these buckets on retry.
	_, err = db.ExecContext(ctx, `ALTER TABLE ops_error_logs RENAME TO unavailable_ops_error_logs`)
	require.NoError(t, err)
	unchanged := &service.ChannelMonitorV2Matrix{GroupBy: matrix.GroupBy}
	require.ErrorContains(t, fallback.applyLiveTail(ctx, unchanged, filter, 5, true), `relation "ops_error_logs" does not exist`)
	require.Empty(t, unchanged.Items)

	filter.RestrictGroups = true
	filter.AllowedGroupIDs = []int64{group.ID + 1}
	require.NoError(t, fallback.applyLiveTail(ctx, unchanged, filter, 5, false))
	require.Empty(t, unchanged.Items)
}
