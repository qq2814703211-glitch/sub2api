//go:build integration

package repository

import (
	"fmt"
	"net/url"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

func TestChannelMonitorPolicyRangePostgres(t *testing.T) {
	db, client := newIsolatedIntegrationDB(t)
	ctx := t.Context()
	r := NewChannelMonitorV2Repository(db, nil)
	exec := func(q string, args ...any) {
		t.Helper()
		_, err := db.ExecContext(ctx, q, args...)
		require.NoError(t, err)
	}
	day := time.Now().UTC().Truncate(24 * time.Hour).Add(-24 * time.Hour)
	end := day.Add(24 * time.Hour)
	start := end.Add(-7 * 24 * time.Hour)
	u := mustCreateUser(t, client, &service.User{Email: "monitor@example.invalid", PasswordHash: "fixture"})
	g := &service.Group{Name: "policy-replay", Platform: "grok", Status: service.StatusActive, SubscriptionType: service.SubscriptionTypeStandard, RateMultiplier: 1}
	require.NoError(t, NewGroupRepository(client, db).Create(ctx, g))
	k := mustCreateApiKey(t, client, &service.APIKey{Name: "fixture", Key: "monitor-fixture", UserID: u.ID, GroupID: &g.ID})
	a := mustCreateAccount(t, client, &service.Account{Name: "fixture", Type: service.AccountTypeAPIKey, Platform: g.Platform})
	at := day.Add(13 * time.Hour)
	exec(`INSERT INTO usage_logs(user_id,api_key_id,account_id,group_id,model,created_at,actual_cost,request_id) VALUES($1,$2,$3,$4,'capacity',$5,1,'success')`, u.ID, k.ID, a.ID, g.ID, at)
	for i, tc := range []struct {
		status  int
		message string
	}{{429, "moderation service rate limit exceeded"}, {529, "moderation service unavailable"}, {429, "rate limit exceeded"}, {529, "unavailable"}, {403, "forbidden"}, {400, "content policy violation"}, {401, "unauthorized"}} {
		exec(`INSERT INTO ops_error_logs(created_at,platform,group_id,model,request_id,error_phase,error_type,error_owner,status_code,error_message) VALUES($1,'grok',$2,'capacity',$3,'upstream','api_error','provider',$4,$5)`, at, g.ID, fmt.Sprint(i), tc.status, tc.message)
	}
	exec(`INSERT INTO ops_error_logs(created_at,platform,group_id,model,error_phase,error_type,error_owner,status_code,upstream_status_code,error_message) SELECT d,'grok',$1,'old-403','upstream','api_error','provider',502,403,'upstream timeout' FROM generate_series($2::timestamptz,$3::timestamptz,interval '24 hours') d`, g.ID, start.Add(13*time.Hour), at)
	exec(`INSERT INTO channel_monitor_v2_error_metrics_1m(bucket_start,platform,group_id,model,error_category,taxonomy_version,error_requests) VALUES($1,'grok',$2,'old-403','timeout',1,1)`, at, g.ID)
	exec(`INSERT INTO channel_monitor_v2_error_metrics_rollup(bucket_start,bucket_seconds,platform,group_id,model,error_category,taxonomy_version,error_requests) VALUES($1,86400,'grok',$2,'old-403','timeout',1,1)`, day, g.ID)
	cfg, err := r.GetConfig(ctx)
	require.NoError(t, err)
	cfg.Platforms = []service.ChannelMonitorV2PlatformConfig{{Platform: "grok", Enabled: true}}
	f := service.ChannelMonitorV2Filter{Start: day, End: end, Bucket: time.Hour, Platforms: []string{"grok"}, Models: []string{"capacity"}}
	checkDay := func() {
		t.Helper()
		for _, seconds := range []int{60, 300, 3600, 43200, 86400} {
			table := "channel_monitor_v2_error_metrics_1m"
			extra := ""
			if seconds != 60 {
				table = "channel_monitor_v2_error_metrics_rollup"
				extra = fmt.Sprintf(" AND bucket_seconds=%d", seconds)
			}
			var rows, matching int
			require.NoError(t, db.QueryRow(`SELECT count(*),count(*) FILTER(WHERE error_category='upstream_forbidden' AND taxonomy_version=2 AND error_requests=1) FROM `+table+` WHERE model='old-403' AND bucket_start >= $1 AND bucket_start < $2`+extra, day, end).Scan(&rows, &matching))
			require.Equal(t, 1, rows)
			require.Equal(t, 1, matching)
		}
		snap, err := r.GetSnapshot(ctx, f, *cfg, true)
		require.NoError(t, err)
		require.EqualValues(t, 8, snap.Metrics.RequestCount)
		require.EqualValues(t, 1, snap.Metrics.SuccessRequests)
		require.EqualValues(t, 7, snap.Metrics.ErrorRequests)
		require.Equal(t, 0.2, snap.Metrics.SuccessRate)
		breakdown, err := r.GetErrors(ctx, f, *cfg, true)
		require.NoError(t, err)
		counts := map[string]int64{}
		var ignored int64
		for _, row := range breakdown.Items {
			counts[row.Category] = row.Count
			if row.Ignored {
				ignored += row.Count
			}
		}
		require.Equal(t, map[string]int64{"content_policy": 1, "authentication": 1, "upstream_forbidden": 1, "rate_or_capacity": 2, "upstream_5xx": 2}, counts)
		require.EqualValues(t, 3, ignored)
	}
	for range 2 {
		require.NoError(t, r.RecomputeRange(ctx, day, end))
		checkDay()
	}
	// The edge rewrite does not cover this day or half-day. Preserve even an older stored value.
	exec(`UPDATE channel_monitor_v2_error_metrics_rollup SET error_requests=11 WHERE model='old-403' AND bucket_seconds IN (43200,86400)`)
	require.NoError(t, r.RecomputeRange(ctx, day.Add(12*time.Hour), day.Add(14*time.Hour)))
	var preserved int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM channel_monitor_v2_error_metrics_rollup WHERE model='old-403' AND error_requests=11`).Scan(&preserved))
	require.Equal(t, 2, preserved)
	// Adjacent scheduler ticks finalize this day only after all minutes are covered.
	for hour := 0; hour < 24; hour++ {
		from := day.Add(time.Duration(hour) * time.Hour)
		require.NoError(t, r.RecomputeScheduledRange(ctx, from, from.Add(time.Hour)))
	}
	checkDay()
	for range 2 {
		require.NoError(t, r.RecomputeRange(ctx, start, end))
		checkDay()
		var days, total int
		require.NoError(t, db.QueryRow(`SELECT count(DISTINCT bucket_start),sum(error_requests) FROM channel_monitor_v2_error_metrics_rollup WHERE bucket_seconds=86400 AND model='old-403' AND error_category='upstream_forbidden' AND taxonomy_version=2`).Scan(&days, &total))
		require.Equal(t, 7, days)
		require.Equal(t, 7, total)
		wm, err := r.GetAggregationWatermark(ctx)
		require.NoError(t, err)
		require.True(t, start.Equal(wm.BackfillCursor))
		require.True(t, end.Equal(wm.DataThrough))
	}
}

func TestChannelMonitorScheduledRollupsPostgres(t *testing.T) {
	db, client := newIsolatedIntegrationDB(t)
	ctx := t.Context()
	u := mustCreateUser(t, client, &service.User{Email: "coverage@example.invalid", PasswordHash: "fixture"})
	r := NewChannelMonitorV2Repository(db, nil)
	cfg, err := r.GetConfig(ctx)
	require.NoError(t, err)
	cfg.Platforms = []service.ChannelMonitorV2PlatformConfig{{Platform: "grok", Enabled: true}}
	insert := func(t *testing.T, model string, at time.Time) {
		t.Helper()
		_, err := db.Exec(`INSERT INTO ops_error_logs(created_at,platform,model,user_id,error_phase,error_type,error_owner,status_code) VALUES ($1,'grok',$2,$3,'upstream','api_error','provider',403)`, at, model, u.ID)
		require.NoError(t, err)
	}
	snapshot := func(t *testing.T, model string, start, end time.Time, bucket time.Duration, want int64) {
		t.Helper()
		f := service.ChannelMonitorV2Filter{Start: start, End: end, Bucket: bucket, Models: []string{model}, Platforms: []string{"grok"}}
		snap, err := r.GetSnapshot(ctx, f, *cfg, true)
		require.NoError(t, err)
		require.Equal(t, want, snap.Metrics.RequestCount, "model=%s bucket=%s", model, bucket)
		detail, err := r.GetErrors(ctx, f, *cfg, true)
		require.NoError(t, err)
		require.Len(t, detail.Items, 1)
		require.Equal(t, want, detail.Items[0].Count)
		require.True(t, detail.Items[0].Ignored)
	}
	now := time.Now().UTC().Truncate(time.Minute)
	t.Run("live edge", func(t *testing.T) {
		edge := now.Truncate(5 * time.Minute).Add(-5 * time.Minute)
		insert(t, "edge", edge)
		insert(t, "edge", edge.Add(time.Minute))
		for _, after := range []time.Duration{2 * time.Minute, 5 * time.Minute} {
			end := edge.Add(after)
			require.NoError(t, r.RecomputeScheduledRange(ctx, end.Add(-10*time.Minute), end))
			for _, bucket := range []time.Duration{time.Minute, 5 * time.Minute} {
				snapshot(t, "edge", end.Add(-90*time.Minute), end, bucket, 2)
			}
		}
	})
	for _, mature := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart/mature=%t", mature), func(t *testing.T) {
			model := fmt.Sprintf("split-%t", mature)
			day := now.Truncate(24 * time.Hour).Add(-5 * 24 * time.Hour)
			for _, at := range []time.Duration{time.Hour, 13 * time.Hour, 24*time.Hour - time.Minute} {
				insert(t, model, day.Add(at))
			}
			// A mature database prunes user minutes after every commit. Reload the
			// repository between chunks, as happens after a leader or process change.
			if mature {
				_, err := db.Exec(`UPDATE channel_monitor_v2_watermarks SET backfill_cursor=$1 WHERE id=1`, now.Add(-91*24*time.Hour))
				require.NoError(t, err)
			}
			next := day.Add(24*time.Hour + 37*time.Minute)
			for hour := 24; hour >= 0; hour -= 4 {
				end := next
				r = NewChannelMonitorV2Repository(db, nil)
				require.NoError(t, r.RecomputeScheduledRange(ctx, end.Add(-4*time.Hour), end))
				wm, err := NewChannelMonitorV2Repository(db, nil).GetAggregationWatermark(ctx)
				require.NoError(t, err)
				next = end.Add(-4 * time.Hour)
				if !mature {
					require.True(t, next.Equal(wm.BackfillCursor))
					next = wm.BackfillCursor
				}

			}
			var remaining int
			require.NoError(t, db.QueryRow(`SELECT count(*) FROM channel_monitor_v2_user_metrics_1m WHERE model=$1`, model).Scan(&remaining))
			if mature {
				require.Zero(t, remaining)
			} else {
				require.Equal(t, 3, remaining)
			}
			for _, bucket := range []time.Duration{time.Hour, 12 * time.Hour, 24 * time.Hour} {
				snapshot(t, model, day, day.Add(24*time.Hour), bucket, 3)
				var userErrors int64
				require.NoError(t, db.QueryRow(`SELECT COALESCE(sum(error_requests),0) FROM channel_monitor_v2_user_metrics_rollup WHERE user_id=$1 AND model=$5 AND bucket_seconds=$2 AND bucket_start >= $3 AND bucket_start < $4`, u.ID, int(bucket.Seconds()), day, day.Add(24*time.Hour), model).Scan(&userErrors))
				require.EqualValues(t, 3, userErrors, "user bucket=%s", bucket)
			}
		})
	}
}

// Compare the shipped psql backfill with both live query paths and normal aggregation.
func TestOpsMixedPolicyCapacityPostgres(t *testing.T) {
	psql, err := exec.LookPath("psql")
	if err != nil {
		t.Skip("psql is required to replay the operator script")
	}
	db, _ := newIsolatedIntegrationDB(t)
	ctx := t.Context()
	r := &opsRepository{db: db}
	start := time.Now().UTC().Truncate(24 * time.Hour).Add(-24 * time.Hour)
	end := start.Add(24 * time.Hour)
	_, err = db.Exec(`INSERT INTO ops_error_logs(created_at,platform,error_phase,error_type,error_owner,status_code,upstream_status_code) SELECT $1,'grok','upstream','api_error','provider',c,u FROM (VALUES(403,403),(403,429),(403,529),(429,429),(529,529),(500,500)) v(c,u)`, start)
	require.NoError(t, err)
	rebuild := func() {
		t.Helper()
		require.NoError(t, r.UpsertHourlyMetrics(ctx, start, end))
		require.NoError(t, r.UpsertDailyMetrics(ctx, start, end))
	}
	check := func(limited, sla, other int64) {
		t.Helper()
		filter := &service.OpsDashboardFilter{StartTime: start, EndTime: end}
		total, b, s, _, ex, n429, n529, _, err := r.queryErrorCounts(ctx, filter, start, end)
		require.NoError(t, err)
		want := [6]int64{6, limited, sla, other, 2, 2}
		require.Equal(t, want, [6]int64{total, b, s, ex, n429, n529})
		trend, err := r.GetErrorTrend(ctx, filter, 3600)
		require.NoError(t, err)
		p := trend.Points[0]
		require.Equal(t, want, [6]int64{p.ErrorCountTotal, p.BusinessLimitedCount, p.ErrorCountSLA, p.UpstreamErrorCountExcl429529, p.Upstream429Count, p.Upstream529Count})
		for _, table := range []string{"ops_metrics_hourly", "ops_metrics_daily"} {
			var got [6]int64
			require.NoError(t, db.QueryRow(`SELECT error_count_total,business_limited_count,error_count_sla,upstream_error_count_excl_429_529,upstream_429_count,upstream_529_count FROM `+table+` WHERE platform IS NULL AND group_id IS NULL`).Scan(&got[0], &got[1], &got[2], &got[3], &got[4], &got[5]))
			require.Equal(t, want, got)
		}
	}
	var name string
	require.NoError(t, db.QueryRow(`SELECT current_database()`).Scan(&name))
	dsn := integrationDSN
	var sessionZone string
	if strings.HasPrefix(dsn, "postgresql://") || strings.HasPrefix(dsn, "postgres://") {
		connURL, err := url.Parse(dsn)
		require.NoError(t, err)
		q := connURL.Query()
		// lib/pq accepts this startup GUC in the harness URL. psql accepts it via PGTZ.
		sessionZone = q.Get("TimeZone")
		q.Del("TimeZone")
		connURL.RawQuery = q.Encode()
		dsn, err = pq.ParseURL(connURL.String())
		require.NoError(t, err)
	}
	run := func(apply bool) {
		t.Helper()
		args := []string{"-X", "-d", dsn + " dbname=" + name, "-v", "ON_ERROR_STOP=1", "-v", "from_ts=" + start.Format(time.RFC3339), "-v", "to_ts=" + end.Format(time.RFC3339)}
		if apply {
			args = append(args, "-v", "apply=true")
		}
		args = append(args, "-f", "../../scripts/ops_backfill_policy_403.sql")
		cmd := exec.CommandContext(ctx, psql, args...)
		if sessionZone != "" {
			cmd.Env = append(cmd.Environ(), "PGTZ="+sessionZone)
		}
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	rebuild()
	check(0, 6, 2)
	run(false)
	check(0, 6, 2)
	run(true)
	check(3, 3, 1)
	run(true)
	check(3, 3, 1)
	rebuild()
	check(3, 3, 1)
}
