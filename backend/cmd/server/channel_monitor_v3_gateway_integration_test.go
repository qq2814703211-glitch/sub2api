//go:build integration

package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

func TestChannelMonitorV3GatewayPostgres(t *testing.T) {
	db := openMonitorGatewayTestDB(t)
	ctx := t.Context()
	require.NoError(t, repository.ApplyMigrations(ctx, db))
	repo := repository.NewChannelMonitorV3Repository(db)
	cfg := service.NewChannelMonitorV3Service(repo)
	var standard, subscriber, standardGroup, subscriptionGroup, subID int64
	const suffix = "@channel-monitor-v3.invalid"
	const standardKey = "sk-fixture-standard"
	const subscriptionKey = "sk-fixture-subscription"
	const model = "gpt-4o-mini"
	require.NoError(t, db.QueryRowContext(ctx, `INSERT INTO users (email,password_hash,balance) VALUES ($1,'fixture',10) RETURNING id`, "ordinary"+suffix).Scan(&standard))
	require.NoError(t, db.QueryRowContext(ctx, `INSERT INTO users (email,password_hash,balance) VALUES ('subscriber@example.invalid','fixture',0) RETURNING id`).Scan(&subscriber))
	require.NoError(t, db.QueryRowContext(ctx, `INSERT INTO groups (name,platform,is_exclusive) VALUES ('monitor-standard','openai',true) RETURNING id`).Scan(&standardGroup))
	require.NoError(t, db.QueryRowContext(ctx, `INSERT INTO groups (name,platform,subscription_type) VALUES ('monitor-subscription','openai','subscription') RETURNING id`).Scan(&subscriptionGroup))
	_, err := db.ExecContext(ctx, `INSERT INTO user_allowed_groups (user_id,group_id) VALUES ($1,$2)`, standard, standardGroup)
	require.NoError(t, err)
	require.NoError(t, db.QueryRowContext(ctx, `INSERT INTO user_subscriptions (user_id,group_id,starts_at,expires_at)
		VALUES ($1,$2,NOW()-INTERVAL '1 day',NOW()+INTERVAL '1 day') RETURNING id`, subscriber, subscriptionGroup).Scan(&subID))
	_, err = db.ExecContext(ctx, `INSERT INTO api_keys (user_id,group_id,key,name) VALUES ($1,$2,$3,'ordinary'),($4,$5,$6,'subscriber')`, standard, standardGroup, standardKey, subscriber, subscriptionGroup, subscriptionKey)
	require.NoError(t, err)

	var standardCalls, subscriptionCalls atomic.Int64
	var stallStandard atomic.Bool
	releaseStall := make(chan struct{})
	defer close(releaseStall)
	for _, target := range []struct {
		id    int64
		name  string
		calls *atomic.Int64
	}{{standardGroup, "standard", &standardCalls}, {subscriptionGroup, "subscription", &subscriptionCalls}} {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/chat/completions" {
				t.Errorf("wrong upstream endpoint: %s", r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
				return
			}
			var body struct {
				Model  string `json:"model"`
				Stream bool   `json:"stream"`
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.Model != model {
				t.Error("wrong upstream model")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			requestID := fmt.Sprintf("monitor-%s-%d", target.name, target.calls.Add(1))
			if target.id == standardGroup && stallStandard.Load() {
				select {
				case <-r.Context().Done():
				case <-releaseStall:
				}
				return
			}
			w.Header().Set("X-Request-Id", requestID)
			if body.Stream {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, "data: {\"id\":%q,\"object\":\"chat.completion.chunk\",\"model\":%q,\"choices\":[{\"index\":0,\"delta\":{\"content\":\"1\"}}],\"usage\":{\"prompt_tokens\":1000,\"completion_tokens\":100,\"total_tokens\":1100}}\n\ndata: [DONE]\n\n", requestID, model)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"id":%q,"object":"chat.completion","model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":"1"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100}}`, requestID, model)
		}))
		t.Cleanup(upstream.Close)
		var accountID int64
		require.NoError(t, db.QueryRowContext(ctx, `INSERT INTO accounts (name,platform,type,credentials,extra) VALUES
			($1,'openai','apikey',jsonb_build_object('base_url',$2::text,'api_key','fixture-upstream'),'{"openai_responses_supported":false}') RETURNING id`, target.name, upstream.URL).Scan(&accountID))
		_, err := db.ExecContext(ctx, `INSERT INTO account_groups (account_id,group_id) VALUES ($1,$2)`, accountID, target.id)
		require.NoError(t, err)
	}

	legacy := fmt.Sprintf(`[{"group_id":%d,"enabled":true,"probe_enabled":true,"probe":{"primary_model":%q,"interval_seconds":120,"endpoint":"https://ignored.invalid","provider":"qwen","api_key_encrypted":"old-fixture"}}]`, standardGroup, model)
	_, err = db.ExecContext(ctx, `UPDATE channel_monitor_v3_config SET enabled=true, groups=$1 WHERE id=1`, legacy)
	require.NoError(t, err)
	before, err := cfg.GetConfig(ctx)
	require.NoError(t, err)
	require.Equal(t, model, before.Groups[0].Probe.PrimaryModel)
	require.Equal(t, 120, before.Groups[0].Probe.IntervalSeconds)
	require.Equal(t, service.PlatformOpenAI, before.Groups[0].Platform)
	require.False(t, before.Groups[0].APIKeySet)

	// Construct the production router and exercise it over a real TCP listener.
	app, err := initializeApplication(handler.BuildInfo{Version: "monitor-integration", BuildType: "source"})
	require.NoError(t, err)
	t.Cleanup(app.Cleanup)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	app.ChannelMonitorV3Prober.BindGateway(listener.Addr().(*net.TCPAddr))
	go func() { _ = app.Server.Serve(listener) }()
	t.Cleanup(func() { _ = app.Server.Close() })
	base := "http://" + listener.Addr().String()

	require.NoError(t, app.ChannelMonitorV3Runner.ProbeOnce(ctx))
	after, err := cfg.GetConfig(ctx)
	require.NoError(t, err)
	require.True(t, after.Groups[0].APIKeySet)
	after.Groups = append(after.Groups, service.ChannelMonitorV3Group{GroupID: subscriptionGroup, Enabled: true, ProbeEnabled: true,
		Probe: service.ChannelMonitorV3Probe{PrimaryModel: model, IntervalSeconds: 120}})
	var saves sync.WaitGroup
	outcomes := make(chan error, 2)
	for range 2 {
		saves.Go(func() {
			input := *after
			input.Groups = append([]service.ChannelMonitorV3Group(nil), input.Groups...)
			_, err := cfg.UpdateConfig(ctx, input, input.Version, standard)
			outcomes <- err
		})
	}
	saves.Wait()
	close(outcomes)
	var successes int
	for err := range outcomes {
		if err == nil {
			successes++
		} else {
			require.ErrorIs(t, err, service.ErrChannelMonitorV3ConfigConflict)
		}
	}
	require.Equal(t, 1, successes)
	initial, err := repo.EnsureProbeKey(ctx, standardGroup)
	require.NoError(t, err)
	subProbe, err := repository.NewChannelMonitorV3Repository(db).EnsureProbeKey(ctx, subscriptionGroup)
	require.NoError(t, err)
	// A regular credit account also needs a valid subscription on a subscription group.
	grantSubscription := func(uid int64) int64 {
		t.Helper()
		var id int64
		require.NoError(t, db.QueryRowContext(ctx, `INSERT INTO user_subscriptions (user_id,group_id,starts_at,expires_at)
			VALUES ($1,$2,NOW()-INTERVAL '1 day',NOW()+INTERVAL '1 day') RETURNING id`, uid, subscriptionGroup).Scan(&id))
		return id
	}
	probeSubID := grantSubscription(subProbe.UserID)
	require.Equal(t, initial.UserID, subProbe.UserID)
	require.NotEqual(t, initial.KeyID, subProbe.KeyID)
	require.Equal(t, int64(1), standardCalls.Load())
	require.NoError(t, app.ChannelMonitorV3Runner.ProbeOnce(ctx))
	require.Equal(t, int64(2), standardCalls.Load())
	require.Equal(t, int64(1), subscriptionCalls.Load())
	var samples, loggedProbes, probeSubscriptions int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM channel_monitor_v3_probe_samples WHERE model=$1 AND status='operational' AND ttft_ms IS NOT NULL`, model).Scan(&samples))
	require.Equal(t, 3, samples)
	var standardCost, probeSubCost, ordinaryBalance, ordinaryDaily, actualSubCost float64
	require.Eventually(t, func() bool {
		return db.QueryRowContext(ctx, `SELECT COUNT(*),
			COALESCE(SUM(actual_cost) FILTER (WHERE group_id=$2 AND subscription_id IS NULL),0),
			COALESCE(SUM(actual_cost) FILTER (WHERE group_id=$3 AND subscription_id=$4),0)
			FROM usage_logs WHERE user_id=$1 AND group_id IN ($2,$3)`, initial.UserID, standardGroup, subscriptionGroup, probeSubID).
			Scan(&loggedProbes, &standardCost, &probeSubCost) == nil && loggedProbes == 3
	}, 5*time.Second, 10*time.Millisecond)
	require.Positive(t, standardCost)
	require.Positive(t, probeSubCost)
	require.NoError(t, db.QueryRowContext(ctx, `SELECT daily_usage_usd FROM user_subscriptions WHERE id=$1`, probeSubID).Scan(&actualSubCost))
	require.InDelta(t, probeSubCost, actualSubCost, 1e-8)
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM user_subscriptions WHERE user_id=$1`, initial.UserID).Scan(&probeSubscriptions))
	require.Equal(t, 1, probeSubscriptions)
	require.NoError(t, db.QueryRowContext(ctx, `SELECT balance FROM users WHERE id=$1`, standard).Scan(&ordinaryBalance))
	require.Equal(t, 10.0, ordinaryBalance)
	require.NoError(t, db.QueryRowContext(ctx, `SELECT daily_usage_usd FROM user_subscriptions WHERE id=$1`, subID).Scan(&ordinaryDaily))
	require.Zero(t, ordinaryDaily)
	t.Logf("ordinary gateway reached both upstreams with one system identity; samples=%d, system usage rows=%d, system subscriptions=%d", samples, loggedProbes, probeSubscriptions)

	stallStandard.Store(true)
	started := time.Now()
	// A caller deadline covers the case where both gateway and runner observe an
	// expired context. The database write must still complete for the failed group.
	probeCtx, cancelProbe := context.WithTimeout(ctx, 2*time.Second)
	defer cancelProbe()
	require.NoError(t, app.ChannelMonitorV3Runner.ProbeOnce(probeCtx))
	require.ErrorIs(t, probeCtx.Err(), context.DeadlineExceeded)
	stallStandard.Store(false)
	require.Equal(t, int64(3), standardCalls.Load())
	require.Equal(t, int64(2), subscriptionCalls.Load())
	var failedStatus, failedModel string
	var failedTTFT sql.NullInt64
	var checkedAt time.Time
	require.NoError(t, db.QueryRowContext(ctx, `SELECT status, model, ttft_ms, checked_at
		FROM channel_monitor_v3_probe_samples WHERE group_id=$1 ORDER BY id DESC LIMIT 1`, standardGroup).
		Scan(&failedStatus, &failedModel, &failedTTFT, &checkedAt))
	require.Equal(t, service.MonitorStatusFailed, failedStatus)
	require.Equal(t, model, failedModel)
	require.False(t, failedTTFT.Valid)
	require.WithinDuration(t, started, checkedAt, time.Second)
	t.Logf("TCP probe timed out after %s; PostgreSQL readback group=%d status=%s model=%s ttft=NULL checked_at=%s; fast group calls=%d",
		time.Since(started).Round(time.Millisecond), standardGroup, failedStatus, failedModel, checkedAt.UTC().Format(time.RFC3339Nano), subscriptionCalls.Load())

	post := func(key string, code int) {
		t.Helper()
		body := bytes.NewBufferString(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"1"}]}`)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/chat/completions", body)
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		response, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
		require.NoError(t, err)
		defer func() { _ = response.Body.Close() }()
		out, err := io.ReadAll(io.LimitReader(response.Body, 1<<16))
		require.NoError(t, err)
		require.Equal(t, code, response.StatusCode, "%s", out)
	}
	// Leave enough time for HTTP and the separate billing and usage writes in one bucket.
	const trafficBucketWidth = 5 * time.Minute
	bucketStart := time.Now().UTC().Truncate(trafficBucketWidth)
	if remaining := time.Until(bucketStart.Add(trafficBucketWidth)); remaining < 22*time.Second {
		time.Sleep(remaining)
		bucketStart = time.Now().UTC().Truncate(trafficBucketWidth)
	}
	post(standardKey, http.StatusOK)
	post(subscriptionKey, http.StatusOK)
	var newBalance, dailyCost float64
	require.Eventually(t, func() bool {
		return db.QueryRowContext(ctx, `SELECT balance FROM users WHERE id=$1`, standard).Scan(&newBalance) == nil &&
			db.QueryRowContext(ctx, `SELECT daily_usage_usd FROM user_subscriptions WHERE id=$1`, subID).Scan(&dailyCost) == nil &&
			newBalance < 10 && dailyCost > 0
	}, 5*time.Second, 50*time.Millisecond)
	t.Logf("ordinary balance %.6f -> %.6f; ordinary subscription daily usage %.6f USD", 10.0, newBalance, dailyCost)
	// Billing commits before usage_logs is written by the best-effort batcher.
	// Assert the runner's real-traffic prerequisite directly in PostgreSQL.
	var recordedGroups int
	require.Eventually(t, func() bool {
		return db.QueryRowContext(ctx, `SELECT COUNT(DISTINCT group_id) FROM usage_logs
			WHERE ((user_id=$1 AND group_id=$2) OR (user_id=$3 AND group_id=$4))
			AND created_at >= $5 AND created_at < $6`, standard, standardGroup,
			subscriber, subscriptionGroup, bucketStart, bucketStart.Add(trafficBucketWidth)).Scan(&recordedGroups) == nil && recordedGroups == 2
	}, 5*time.Second, 10*time.Millisecond, "both ordinary requests must be visible in the current bucket before probing")
	require.Equal(t, bucketStart, time.Now().UTC().Truncate(trafficBucketWidth), "busy check must run in the same bucket")
	t.Logf("PostgreSQL usage_logs readback: ordinary traffic in %d groups for bucket %s", recordedGroups, bucketStart.Format(time.RFC3339))
	standardBefore, subscriptionBefore := standardCalls.Load(), subscriptionCalls.Load()
	require.NoError(t, app.ChannelMonitorV3Runner.ProbeOnce(ctx))
	require.Equal(t, standardBefore, standardCalls.Load())
	require.Equal(t, subscriptionBefore, subscriptionCalls.Load())
	t.Log("real TCP requests recorded for both groups; runner made zero additional upstream calls in that bucket")

	// Warm auth entries are populated by ProbeOnce. Revoking the DB binding must
	// immediately reject those keys, even before the next runner tick.
	_, err = db.ExecContext(ctx, `DELETE FROM channel_monitor_v3_probe_keys WHERE group_id=$1`, standardGroup)
	require.NoError(t, err)
	post(initial.Key, http.StatusUnauthorized)
	rotated, err := repo.EnsureProbeKey(ctx, standardGroup)
	require.NoError(t, err)
	require.NotEqual(t, initial.KeyID, rotated.KeyID)
	post(rotated.Key, http.StatusOK)
	_, err = db.ExecContext(ctx, `UPDATE api_keys SET group_id=$1 WHERE id=$2`, subscriptionGroup, rotated.KeyID)
	require.NoError(t, err)
	post(rotated.Key, http.StatusUnauthorized)
	_, err = db.ExecContext(ctx, `UPDATE users SET status='disabled' WHERE id=$1`, subProbe.UserID)
	require.NoError(t, err)
	post(subProbe.Key, http.StatusUnauthorized)
	recovered, err := repo.EnsureProbeKey(ctx, subscriptionGroup)
	require.NoError(t, err)
	require.NotEqual(t, subProbe.UserID, recovered.UserID)
	require.NotEqual(t, subProbe.KeyID, recovered.KeyID)
	post(recovered.Key, http.StatusForbidden)
	grantSubscription(recovered.UserID)
	post(recovered.Key, http.StatusOK)
	var activeSystems, ordinaryKeys int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE signup_source='channel_monitor_v3' AND status='active'`).Scan(&activeSystems))
	require.Equal(t, 1, activeSystems)
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM api_keys WHERE status='active' AND key IN ($1,$2)`, standardKey, subscriptionKey).Scan(&ordinaryKeys))
	require.Equal(t, 2, ordinaryKeys)
	t.Log("unbound key, mismatched group and disabled system user each returned 401; replacement subscription key returned 200")
}

func openMonitorGatewayTestDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("SUB2API_MONITOR_GATEWAY_TEST_DSN")
	if dsn == "" {
		t.Skip("requires a disposable localhost PostgreSQL database with prefix sub2api_v3_gateway and Redis")
	}
	parsed, err := url.Parse(dsn)
	require.NoError(t, err)
	name := strings.TrimPrefix(parsed.Path, "/")
	require.Equal(t, "127.0.0.1", parsed.Hostname())
	require.True(t, strings.HasPrefix(name, "sub2api_v3_gateway"))
	redisHost, redisPort, err := net.SplitHostPort(os.Getenv("SUB2API_MONITOR_GATEWAY_TEST_REDIS"))
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1", redisHost)
	stateDir := os.Getenv("SUB2API_MONITOR_GATEWAY_TEST_STATE")
	require.DirExists(t, stateDir)
	configPath := filepath.Join(stateDir, "monitor-gateway-config.yaml")
	require.NoError(t, os.WriteFile(configPath, []byte("pricing:\n  remote_url: \"\"\n  hash_url: \"\"\n"), 0600))
	for key, value := range map[string]string{
		"CONFIG_FILE": configPath, "DATA_DIR": stateDir, "BACKGROUND_JOBS_ENABLED": "false",
		"RUN_MODE": "standard", "SERVER_HOST": "127.0.0.1", "SERVER_PORT": "0",
		"DATABASE_HOST": parsed.Hostname(), "DATABASE_PORT": parsed.Port(), "DATABASE_USER": parsed.User.Username(),
		"DATABASE_PASSWORD": "", "DATABASE_DBNAME": name, "DATABASE_SSLMODE": "disable",
		"REDIS_HOST": redisHost, "REDIS_PORT": redisPort, "REDIS_PASSWORD": "", "REDIS_DB": "0",
		"JWT_SECRET": strings.Repeat("a", 48), "TZ": "UTC", "LOG_OUTPUT_FILE": "false",
		"SECURITY_URL_ALLOWLIST_ENABLED": "false", "SECURITY_URL_ALLOWLIST_ALLOW_INSECURE_HTTP": "true",
	} {
		t.Setenv(key, value)
	}
	fallback, err := filepath.Abs("../../resources/model-pricing/model_prices_and_context_window.json")
	require.NoError(t, err)
	pricing, err := os.ReadFile(fallback)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(stateDir, "model_pricing.json"), pricing, 0600))
	t.Setenv("PRICING_DATA_DIR", stateDir)
	t.Setenv("PRICING_FALLBACK_FILE", fallback)
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	var actual string
	require.NoError(t, db.QueryRowContext(context.Background(), `SELECT current_database()`).Scan(&actual))
	require.Equal(t, name, actual)
	return db
}
