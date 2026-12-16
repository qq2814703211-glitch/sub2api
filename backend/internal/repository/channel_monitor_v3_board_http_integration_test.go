//go:build integration

package repository

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestChannelMonitorV3BoardHTTPBuckets(t *testing.T) {
	db, client := newIsolatedIntegrationDB(t)
	ctx := t.Context()
	v3 := NewChannelMonitorV3Repository(db)
	v2 := NewChannelMonitorV2Repository(db, nil)
	svc := service.NewChannelMonitorV3Service(v3, nil)
	mixed := mustCreateGroup(t, client, &service.Group{Name: "mixed", Platform: service.PlatformOpenAI})
	probe := mustCreateGroup(t, client, &service.Group{Name: "probe only", Platform: mixed.Platform})
	empty := mustCreateGroup(t, client, &service.Group{Name: "empty", Platform: mixed.Platform})
	private := mustCreateGroup(t, client, &service.Group{Name: "private", Platform: mixed.Platform, IsExclusive: true})
	disabled := mustCreateGroup(t, client, &service.Group{Name: "disabled on the V3 board", Platform: mixed.Platform})
	viewer := mustCreateUser(t, client, &service.User{})
	account := mustCreateAccount(t, client, &service.Account{Name: "V3 board", Platform: mixed.Platform})
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: viewer.ID, GroupID: &mixed.ID})
	privateKey := mustCreateApiKey(t, client, &service.APIKey{UserID: viewer.ID, GroupID: &private.ID})
	cfg, err := v3.GetConfig(ctx)
	require.NoError(t, err)
	cfg.Enabled = true
	cfg.CacheAverageWindowValue = 30
	cfg.CacheAverageWindowUnit = service.ChannelMonitorV3WindowUnitMinute
	cfg.Groups = []service.ChannelMonitorV3Group{
		{GroupID: mixed.ID, Enabled: true}, {GroupID: probe.ID, Enabled: true},
		{GroupID: empty.ID, Enabled: true}, {GroupID: private.ID, Enabled: true},
		{GroupID: disabled.ID, Enabled: false},
	}
	_, err = v3.UpdateConfig(ctx, *cfg, cfg.Version)
	require.NoError(t, err)

	keys := service.NewAPIKeyService(nil, NewUserRepository(client, db), NewGroupRepository(client, db),
		NewUserSubscriptionRepository(client), nil, nil, nil)
	h := handler.NewChannelMonitorV3Handler(svc, keys)
	router := gin.New()
	router.GET("/api/v1/channel-monitor-v3/matrix", func(c *gin.Context) {
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: viewer.ID})
		if c.GetHeader("X-Fixture-Role") == service.RoleAdmin {
			c.Set(string(middleware.ContextKeyUserRole), service.RoleAdmin)
		}
		h.Matrix(c)
	})
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)

	readMatrix := func(t *testing.T, role, query string) (service.ChannelMonitorV2Matrix, json.RawMessage) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/v1/channel-monitor-v3/matrix"+query, nil)
		require.NoError(t, err)
		req.Header.Set("X-Fixture-Role", role)
		resp, err := server.Client().Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		var envelope struct {
			Code int             `json:"code"`
			Data json.RawMessage `json:"data"`
		}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&envelope))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Zero(t, envelope.Code)
		var matrix service.ChannelMonitorV2Matrix
		require.NoError(t, json.Unmarshal(envelope.Data, &matrix))
		return matrix, envelope.Data
	}
	rowsByID := func(t *testing.T, matrix service.ChannelMonitorV2Matrix) map[int64]service.ChannelMonitorV2MatrixRow {
		t.Helper()
		rows := make(map[int64]service.ChannelMonitorV2MatrixRow)
		for _, row := range matrix.Items {
			require.NotNil(t, row.GroupID)
			require.NotContains(t, rows, *row.GroupID)
			rows[*row.GroupID] = row
		}
		return rows
	}
	checkTimeline := func(t *testing.T, matrix service.ChannelMonitorV2Matrix) {
		t.Helper()
		require.Equal(t, 90*time.Minute, matrix.Coverage.RequestedEnd.Sub(matrix.Coverage.RequestedStart))
		require.Equal(t, 300, matrix.Coverage.BucketSeconds)
		for _, row := range matrix.Items {
			require.Len(t, row.Buckets, 18, "group %s", row.GroupName)
			for i, point := range row.Buckets {
				require.True(t, point.BucketStart.Equal(matrix.Coverage.RequestedStart.Add(time.Duration(i)*5*time.Minute)), "group %s, bucket %d: %s", row.GroupName, i, point.BucketStart)
			}
		}
	}
	pointAt := func(t *testing.T, row service.ChannelMonitorV2MatrixRow, at time.Time) service.ChannelMonitorV2TrendPoint {
		t.Helper()
		for _, point := range row.Buckets {
			if point.BucketStart.Equal(at) {
				return point
			}
		}
		t.Fatalf("group %s missing bucket at %s", row.GroupName, at)
		return service.ChannelMonitorV2TrendPoint{}
	}
	insertUsage := func(k *service.APIKey, id string, at time.Time, input, cached int) {
		t.Helper()
		var stored time.Time
		err := db.QueryRowContext(ctx, `INSERT INTO usage_logs
			(user_id, api_key_id, account_id, group_id, request_id, model, created_at,
			 actual_cost, input_tokens, cache_read_tokens, first_token_ms)
			VALUES ($1, $2, $3, $4, $5, 'v3-model', $6, 1, $7, $8, 800)
			RETURNING created_at`, viewer.ID, k.ID, account.ID, *k.GroupID, id, at, input, cached).Scan(&stored)
		require.NoError(t, err)
		require.True(t, stored.Equal(at))
	}
	current := time.Now().UTC().Truncate(5 * time.Minute)
	tail := current.Add(-5 * time.Minute)
	through := tail.Add(3 * time.Minute)
	old := current.Add(-70 * time.Minute)
	gap := current.Add(-65 * time.Minute)
	probedAt := current.Add(-60 * time.Minute)
	insertUsage(key, "old-cached", old, 0, 1000)
	insertUsage(key, "partial-rollup", tail.Add(time.Minute), 100, 0)
	insertUsage(key, "at-watermark", through, 20, 80)
	insertUsage(key, "current-start", current, 60, 40)
	insertUsage(privateKey, "private-current", current, 100, 0)
	insertUsage(key, "future-at-end", current.Add(5*time.Minute), 1000, 0)
	insertUsage(key, "outside-window", current.Add(-90*time.Minute), 1000, 0)
	var rollups int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM channel_monitor_v2_metrics_rollup`).Scan(&rollups))
	require.Zero(t, rollups)

	t.Run("raw data before rollup or probes", func(t *testing.T) {
		matrix, _ := readMatrix(t, service.RoleAdmin, "")
		rows := rowsByID(t, matrix)
		require.Len(t, rows, 4)
		t.Logf("rollups=%d, requested=%s…%s, mixed buckets=%d", rollups, matrix.Coverage.RequestedStart, matrix.Coverage.RequestedEnd, len(rows[mixed.ID].Buckets))
		checkTimeline(t, matrix)
		require.True(t, matrix.Coverage.DataThrough.Equal(matrix.Coverage.RequestedStart))
		point := pointAt(t, rows[mixed.ID], current)
		require.Equal(t, service.ChannelMonitorBucketSourceReal, point.Source)
		require.EqualValues(t, 1, point.Metrics.RequestCount)
		require.InDelta(t, 0.4, point.Metrics.CacheRate, 1e-9)
	})

	t.Run("live query failure reaches the HTTP caller", func(t *testing.T) {
		_, err := db.ExecContext(ctx, `ALTER TABLE ops_error_logs RENAME TO unavailable_ops_error_logs`)
		require.NoError(t, err)
		t.Cleanup(func() {
			_, err := db.ExecContext(ctx, `ALTER TABLE unavailable_ops_error_logs RENAME TO ops_error_logs`)
			require.NoError(t, err)
		})
		resp, err := server.Client().Get(server.URL + "/api/v1/channel-monitor-v3/matrix")
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusInternalServerError, resp.StatusCode)
		t.Logf("live errors table unavailable: HTTP %d", resp.StatusCode)
	})

	_, err = db.ExecContext(ctx, `INSERT INTO ops_error_logs
		(created_at, platform, group_id, request_id, model, error_phase, error_type, error_owner, status_code, error_message)
		VALUES ($1, $2, $3, 'old-failure', 'v3-model', 'upstream', 'api_error', 'provider', 502, 'fixture error')`,
		old.Add(time.Minute), mixed.Platform, mixed.ID)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO channel_monitor_v3_probe_samples (group_id, status, ttft_ms, checked_at)
		VALUES ($1, $2, 50, $3), ($1, $2, 55, $4), ($1, $2, 60, $5),
		       ($6, $2, 70, $7), ($6, $8, NULL, $9), ($10, $2, 10, $7)`,
		mixed.ID, service.MonitorStatusOperational, old, probedAt, tail,
		probe.ID, probedAt.Add(5*time.Minute-time.Microsecond), service.MonitorStatusFailed,
		probedAt.Add(5*time.Minute), disabled.ID)
	require.NoError(t, err)
	require.NoError(t, v2.RecomputeScheduledRange(ctx, old.Add(-15*time.Minute), through))
	var storedThrough time.Time
	require.NoError(t, db.QueryRowContext(ctx, `SELECT data_through FROM channel_monitor_v2_watermarks WHERE id = 1`).Scan(&storedThrough))
	require.True(t, storedThrough.Equal(through))
	require.NoError(t, db.QueryRowContext(ctx, `SELECT success_requests FROM channel_monitor_v2_metrics_rollup
		WHERE bucket_seconds = 300 AND group_id = $1 AND bucket_start = $2`, mixed.ID, tail).Scan(&rollups))
	require.Equal(t, 1, rollups)

	t.Run("mixed timeline and watermark handoff", func(t *testing.T) {
		matrix, _ := readMatrix(t, service.RoleAdmin, "?range=90m")
		rows := rowsByID(t, matrix)
		t.Logf("watermark=%s, partial rollup success=%d, mixed buckets=%d", storedThrough, rollups, len(rows[mixed.ID].Buckets))
		checkTimeline(t, matrix)
		require.True(t, matrix.Coverage.DataThrough.Equal(storedThrough))
		require.Len(t, rows, 4)
		require.NotContains(t, rows, disabled.ID)
		oldReal := pointAt(t, rows[mixed.ID], old)
		require.EqualValues(t, 2, oldReal.Metrics.RequestCount)
		require.InDelta(t, 0.5, oldReal.Metrics.ErrorRate, 1e-9)
		require.NotEqual(t, service.ChannelMonitorBucketSourceProbe, oldReal.Source)
		placeholder := pointAt(t, rows[mixed.ID], gap)
		require.Empty(t, placeholder.Source)
		require.Equal(t, "unknown", placeholder.Health.Overall)
		require.Zero(t, placeholder.Metrics.RequestCount)
		require.Nil(t, placeholder.Metrics.TTFT.P50Ms)
		require.NotNil(t, placeholder.Metrics.CacheRateKnown)
		require.False(t, *placeholder.Metrics.CacheRateKnown)
		fallback := pointAt(t, rows[mixed.ID], probedAt)
		require.Equal(t, service.ChannelMonitorBucketSourceProbe, fallback.Source)
		require.EqualValues(t, 55, *fallback.Metrics.TTFT.P50Ms)
		require.InDelta(t, 0.4, fallback.Metrics.CacheRate, 1e-9)
		pureProbe := pointAt(t, rows[probe.ID], probedAt)
		require.Equal(t, service.ChannelMonitorBucketSourceProbe, pureProbe.Source)
		require.EqualValues(t, 70, *pureProbe.Metrics.TTFT.P50Ms)
		require.False(t, *pureProbe.Metrics.CacheRateKnown)
		failed := pointAt(t, rows[probe.ID], probedAt.Add(5*time.Minute))
		require.EqualValues(t, 1, failed.Metrics.ErrorRequests)
		require.Equal(t, "critical", failed.Health.Overall)
		for _, point := range rows[empty.ID].Buckets {
			require.Zero(t, point.Metrics.RequestCount)
			require.Equal(t, "unknown", point.Health.Overall)
		}
		live := pointAt(t, rows[mixed.ID], tail)
		require.Equal(t, service.ChannelMonitorBucketSourceReal, live.Source)
		require.EqualValues(t, 2, live.Metrics.RequestCount)
		require.InDelta(t, 0.4, live.Metrics.CacheRate, 1e-9)
		require.EqualValues(t, 1, pointAt(t, rows[mixed.ID], current).Metrics.RequestCount)

		require.NoError(t, v2.RecomputeScheduledRange(ctx, through, current))
		aggregated, _ := readMatrix(t, service.RoleAdmin, "?range=90m")
		require.True(t, aggregated.Coverage.DataThrough.Equal(current))
		ready := pointAt(t, rowsByID(t, aggregated)[mixed.ID], tail)
		require.Equal(t, live.Metrics, ready.Metrics)
		require.Equal(t, live.Health, ready.Health)
		t.Logf("group=%d real error_rate=%.2f, gap=%s, probe cache=%.2f, tail requests=%d→%d, through=%s→%s",
			mixed.ID, oldReal.Metrics.ErrorRate, gap, fallback.Metrics.CacheRate, live.Metrics.RequestCount, ready.Metrics.RequestCount, through, current)
	})

	t.Run("viewer scope and source redaction", func(t *testing.T) {
		matrix, raw := readMatrix(t, service.RoleUser, "")
		rows := rowsByID(t, matrix)
		require.Len(t, rows, 3)
		require.NotContains(t, rows, private.ID)
		require.NotContains(t, rows, disabled.ID)
		require.False(t, bytes.Contains(raw, []byte(`"source"`)), "viewer JSON contains a bucket source")
		checkTimeline(t, matrix)
		viewerTail := pointAt(t, rows[mixed.ID], current)
		require.Zero(t, viewerTail.Metrics.RequestCount)
		require.InDelta(t, 0.4, viewerTail.Metrics.CacheRate, 1e-9)
		t.Logf("viewer groups=%d, source fields=0, current bucket cache=%.2f", len(rows), viewerTail.Metrics.CacheRate)
		blocked, _ := readMatrix(t, service.RoleUser, fmt.Sprintf("?group_id=%d", private.ID))
		require.Empty(t, blocked.Items)
		unconfigured, _ := readMatrix(t, service.RoleAdmin, fmt.Sprintf("?group_id=%d", disabled.ID))
		require.Empty(t, unconfigured.Items)
	})

	for _, window := range []struct {
		name    string
		buckets int
		seconds int
	}{{"24h", 24, 3600}, {"7d", 14, 43200}, {"30d", 30, 86400}} {
		t.Run(window.name, func(t *testing.T) {
			matrix, _ := readMatrix(t, service.RoleAdmin, "?range="+window.name)
			require.Equal(t, window.seconds, matrix.Coverage.BucketSeconds)
			require.EqualValues(t, window.buckets*window.seconds, matrix.Coverage.RequestedEnd.Sub(matrix.Coverage.RequestedStart).Seconds())
			rows := rowsByID(t, matrix)
			require.NotEmpty(t, rows[probe.ID].Buckets)
			require.Empty(t, rows[empty.ID].Buckets)
			t.Logf("bucket_seconds=%d, probe buckets=%d, empty buckets=%d", window.seconds, len(rows[probe.ID].Buckets), len(rows[empty.ID].Buckets))
		})
	}

	filter, err := svc.ParseFilter("90m", nil, nil, nil)
	require.NoError(t, err)
	legacy, err := v2.GetMatrix(ctx, filter, v3BoardConfig(service.ChannelMonitorV3BoardScope{
		GroupIDs: []int64{mixed.ID, empty.ID}, Platforms: []string{mixed.Platform},
	}), service.ChannelMonitorV2GroupByPlatformGroup, true)
	require.NoError(t, err)
	legacyRows := rowsByID(t, *legacy)
	require.Less(t, len(legacyRows[mixed.ID].Buckets), 18)
	require.Empty(t, legacyRows[empty.ID].Buckets)
}
