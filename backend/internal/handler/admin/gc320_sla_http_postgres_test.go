//go:build unit

package admin

// GC320 SLA：真实 HTTP → 服务 → 仓储 往返，用隔离 PostgreSQL 造「跨日、首尾半小时、
// 中间混版桶」的数据，抓取真实 API JSON 作为交付证据。
//
// 不是 mock：gin handler → admin.OpsHandler → service.OpsService → repository.opsRepository
// → 真实 PostgreSQL（独立库，跑完即删）。需要外部隔离 DSN：
//
//	GC320_SLA_TEST_POSTGRES_DSN=postgres://user:pass@127.0.0.1:PORT/postgres?sslmode=disable
//
// 与 media_pricing_http_postgres_test.go 同一模式（未设置则 skip，不污染常规单测）。

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func gc320SLAHTTPDSN(t *testing.T) string {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("GC320_SLA_TEST_POSTGRES_DSN"))
	if dsn == "" {
		t.Skip("GC320_SLA_TEST_POSTGRES_DSN not set; isolated PostgreSQL required")
	}
	return dsn
}

func gc320SLANewIsolatedDB(t *testing.T, baseDSN string) *sql.DB {
	t.Helper()
	admin, err := sql.Open("postgres", baseDSN)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })

	name := fmt.Sprintf("gc320sla_%d_%d", time.Now().UnixNano(), os.Getpid())
	_, err = admin.Exec(`CREATE DATABASE ` + name + ` TEMPLATE template0`)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = admin.Exec(`DROP DATABASE IF EXISTS ` + name) })

	if strings.HasPrefix(baseDSN, "postgres://") || strings.HasPrefix(baseDSN, "postgresql://") {
		parsed, err := url.Parse(baseDSN)
		require.NoError(t, err)
		parsed.Path = "/" + name
		db, err := sql.Open("postgres", parsed.String())
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		var actual string
		require.NoError(t, db.QueryRow(`SELECT current_database()`).Scan(&actual))
		require.Equal(t, name, actual)
		require.NoError(t, repository.ApplyMigrations(context.Background(), db))
		return db
	}

	db, err := sql.Open("postgres", baseDSN+" dbname="+name)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	var actual string
	require.NoError(t, db.QueryRow(`SELECT current_database()`).Scan(&actual))
	require.Equal(t, name, actual)
	require.NoError(t, repository.ApplyMigrations(context.Background(), db))
	return db
}

// gc320SLAFixtures 建最小真实关联行，满足 usage_logs 的外键/非空约束。
func gc320SLAFixtures(t *testing.T, db *sql.DB, tag string) (userID, keyID, accountID, groupID int64) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, db.QueryRowContext(ctx, `INSERT INTO users (email, password_hash) VALUES ($1, 'x') RETURNING id`, tag+"@fixture.invalid").Scan(&userID))
	require.NoError(t, db.QueryRowContext(ctx, `INSERT INTO accounts (name, platform, type) VALUES ($1, 'anthropic', 'apikey') RETURNING id`, tag).Scan(&accountID))
	require.NoError(t, db.QueryRowContext(ctx, `INSERT INTO groups (name, platform) VALUES ($1, 'anthropic') RETURNING id`, tag).Scan(&groupID))
	require.NoError(t, db.QueryRowContext(ctx, `INSERT INTO api_keys (user_id, key, name, group_id) VALUES ($1, $2, $3, $4) RETURNING id`, userID, "sk-"+tag, tag, groupID).Scan(&keyID))
	return
}

// TestGC320SLAHTTPOverviewJSON 抓取真实 /admin/ops/dashboard/overview 的 JSON。
func TestGC320SLAHTTPOverviewJSON(t *testing.T) {
	db := gc320SLANewIsolatedDB(t, gc320SLAHTTPDSN(t))
	ctx := context.Background()

	cfg := &config.Config{}
	cfg.Ops.Enabled = true
	cfg.Ops.UsePreaggregatedTables = true

	opsRepo := repository.NewOpsRepository(db)
	svc := service.NewOpsService(opsRepo, nil, cfg, nil, nil, nil, nil, nil, nil, nil, nil)
	handler := NewOpsHandler(svc)

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/overview", handler.GetDashboardOverview)
	router.GET("/error-trend", handler.GetDashboardErrorTrend)
	router.GET("/error-distribution", handler.GetDashboardErrorDistribution)
	router.GET("/throughput-trend", handler.GetDashboardThroughputTrend)

	// 跨日窗口、首尾各半小时：base 落在整点前一小时，start=base+30m，end=base+4h30m。
	base := time.Now().UTC().Truncate(time.Hour).Add(-50 * time.Hour)
	start := base.Add(30 * time.Minute)
	end := base.Add(4*time.Hour + 30*time.Minute)

	b1, b2, b3 := base.Add(time.Hour), base.Add(2*time.Hour), base.Add(3*time.Hour)

	insertRaw := func(bucket time.Time, n int, owner, outcome string, counted bool) {
		t.Helper()
		_, err := db.ExecContext(ctx, `INSERT INTO ops_error_logs
 (created_at, error_phase, error_type, error_owner, status_code, is_business_limited, sla_outcome, sla_counted, sla_outcome_version, error_message)
SELECT $1::timestamptz + INTERVAL '1 minute' * g, 'upstream', 'api_error', $2, 500, FALSE, $3, $4, $5, 'gc320 http fixture'
FROM generate_series(0, $6 - 1) g`, bucket, owner, outcome, counted, service.OpsSLAOutcomeVersion, n)
		require.NoError(t, err)
	}
	insertRaw(b1, 2, "platform", string(service.OpsSLAOutcomeGatewayError), true)
	insertRaw(b2, 3, "platform", string(service.OpsSLAOutcomeGatewayError), true)
	insertRaw(b3, 4, "platform", string(service.OpsSLAOutcomeGatewayError), true)

	// 成功请求：9 条 usage_logs 落在窗口内（用于 SLA 分母）。
	userID, keyID, accountID, groupID := gc320SLAFixtures(t, db, "gc320-http")
	for i := 0; i < 9; i++ {
		_, err := db.ExecContext(ctx, `INSERT INTO usage_logs (user_id, api_key_id, account_id, group_id, request_id, model, input_tokens, output_tokens, duration_ms, request_type, created_at)
VALUES ($1, $2, $3, $4, $5, 'gpt-test', 10, 10, 100, 1, $6)`, userID, keyID, accountID, groupID,
			fmt.Sprintf("gc320-http-%d-%d", os.Getpid(), i), start.Add(time.Duration(i)*time.Minute))
		require.NoError(t, err)
	}

	insertPreagg := func(bucket time.Time, version int, sla, unknown int64) {
		t.Helper()
		_, err := db.ExecContext(ctx, `INSERT INTO ops_metrics_hourly
 (bucket_start, platform, group_id, success_count, ttft_sample_count, error_count_total,
  business_limited_count, error_count_sla, sla_unknown_count, sla_attempt_failure_count, sla_outcome_version,
  upstream_error_count_excl_429_529, upstream_429_count, upstream_529_count, token_consumed)
VALUES ($1, NULL, NULL, 0, 0, $2, 0, $2, $3, $2, $4, $2, 0, 0, 0)`, bucket, sla, unknown, version)
		require.NoError(t, err)
	}
	insertPreagg(b1, 0, 999, 0)                          // 旧版 + 异常值，明细在 → 必须重建
	insertPreagg(b2, service.OpsSLAOutcomeVersion, 3, 0) // 当前版本 → 原样使用
	insertPreagg(b3, 0, 7, 0)                            // 旧版，明细随后删除 → 保留旧值并标记
	_, err := db.ExecContext(ctx, `DELETE FROM ops_error_logs WHERE created_at >= $1 AND created_at < $2`, b3, b3.Add(time.Hour))
	require.NoError(t, err)

	get := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	q10 := start.Format(time.RFC3339)
	q11 := end.Format(time.RFC3339)

	rec := get(fmt.Sprintf("/overview?start_time=%s&end_time=%s&mode=preagg", q10, q11))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	body, _ := io.ReadAll(rec.Body)
	pretty := gc320PrettyJSON(t, body)
	t.Logf("GET /overview?mode=preagg →\n%s", pretty)

	require.EqualValues(t, 12, gjson.GetBytes(body, "data.error_count_sla").Int(),
		"重建桶(原始 2) + 当前桶(3) + 明细已过期保留(7) = 12；旧的 999 不得照抄")
	require.EqualValues(t, 1, gjson.GetBytes(body, "data.sla_legacy_bucket_count").Int())
	require.EqualValues(t, 1, gjson.GetBytes(body, "data.sla_rebuilt_bucket_count").Int())
	require.EqualValues(t, 0, gjson.GetBytes(body, "data.sla_outcome_version").Int(),
		"含保留旧桶时口径版本必须降到 0")
	require.EqualValues(t, 9, gjson.GetBytes(body, "data.success_count").Int())
	require.InDelta(t, 0.4286, gjson.GetBytes(body, "data.sla").Float(), 0.0001,
		"9 成功 / (9 + 12 个计入失败) = 0.4286")
	require.EqualValues(t, 10, gjson.GetBytes(body, "data.upstream_error_count_excl_429_529").Int())
	require.InDelta(t, 10.0/(9.0+12.0), gjson.GetBytes(body, "data.upstream_error_rate").Float(), 0.0001,
		"上游错误率分母为尝试级：成功 9 + 非业务失败尝试 12（重建 2 + 当前 3 + 旧桶保留 7），不得用逻辑终态 12 混算")

	recRaw := get(fmt.Sprintf("/overview?start_time=%s&end_time=%s&mode=raw", q10, q11))
	require.Equal(t, http.StatusOK, recRaw.Code, recRaw.Body.String())
	rawBody, _ := io.ReadAll(recRaw.Body)
	t.Logf("GET /overview?mode=raw →\n%s", gc320PrettyJSON(t, rawBody))
	require.EqualValues(t, 5, gjson.GetBytes(rawBody, "data.error_count_sla").Int(),
		"raw 只能看到明细仍在的 2+3；与 preagg 的 12 差 7，恰为已过期旧桶，可复核")

	recTrend := get(fmt.Sprintf("/error-trend?start_time=%s&end_time=%s&mode=raw", q10, q11))
	require.Equal(t, http.StatusOK, recTrend.Code, recTrend.Body.String())
	trendBody, _ := io.ReadAll(recTrend.Body)
	t.Logf("GET /error-trend?mode=raw →\n%s", gc320PrettyJSON(t, trendBody))
	// 窗口 4h 走 300s 桶 → 48 个点；逐点 error_count_sla 之和必须等于 raw 总览的 5。
	require.Equal(t, 48, int(gjson.GetBytes(trendBody, "data.points.#").Int()))
	var trendSum int64
	for _, p := range gjson.GetBytes(trendBody, "data.points").Array() {
		trendSum += p.Get("error_count_sla").Int()
	}
	require.EqualValues(t, 5, trendSum, "趋势逐桶 SLA 之和必须与 raw 总览一致")

	recDist := get(fmt.Sprintf("/error-distribution?start_time=%s&end_time=%s&mode=raw", q10, q11))
	require.Equal(t, http.StatusOK, recDist.Code, recDist.Body.String())
	distBody, _ := io.ReadAll(recDist.Body)
	t.Logf("GET /error-distribution?mode=raw →\n%s", gc320PrettyJSON(t, distBody))
	require.EqualValues(t, 5, gjson.GetBytes(distBody, "data.total").Int())
}

// TestGC320SLAHTTPAcceptanceVectorAndEmptyWindow 抓两种关键 JSON：
// 90% 验收向量（9 成功 + 1 真失败 + 业务限制）与零样本窗口（必须是 0 与 null，
// 不能伪造成 100%）。
func TestGC320SLAHTTPAcceptanceVectorAndEmptyWindow(t *testing.T) {
	db := gc320SLANewIsolatedDB(t, gc320SLAHTTPDSN(t))
	ctx := context.Background()

	cfg := &config.Config{}
	cfg.Ops.Enabled = true
	cfg.Ops.UsePreaggregatedTables = true
	svc := service.NewOpsService(repository.NewOpsRepository(db), nil, cfg, nil, nil, nil, nil, nil, nil, nil, nil)
	handler := NewOpsHandler(svc)

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/overview", handler.GetDashboardOverview)
	router.GET("/window", func(c *gin.Context) {
		start, end, err := parseOpsTimeRange(c, "1h")
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		stats, err := svc.GetWindowStats(c.Request.Context(), start, end)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"data": stats})
	})

	start := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour)
	end := start.Add(time.Hour)

	userID, keyID, accountID, groupID := gc320SLAFixtures(t, db, "gc320-vector")
	for i := 0; i < 9; i++ {
		_, err := db.ExecContext(ctx, `INSERT INTO usage_logs (user_id, api_key_id, account_id, group_id, request_id, model, input_tokens, output_tokens, duration_ms, request_type, created_at)
VALUES ($1, $2, $3, $4, $5, 'gpt-test', 10, 10, 100, 1, $6)`, userID, keyID, accountID, groupID,
			fmt.Sprintf("gc320-vec-%d-%d", os.Getpid(), i), start.Add(time.Duration(i)*time.Minute))
		require.NoError(t, err)
	}
	_, err := db.ExecContext(ctx, `INSERT INTO ops_error_logs
 (created_at, error_phase, error_type, error_owner, status_code, is_business_limited, sla_outcome, sla_counted, sla_outcome_version, error_message)
VALUES ($1, 'internal', 'api_error', 'platform', 500, FALSE, 'gateway_error', TRUE, $2, 'gateway failure'),
       ($1, 'request', 'billing_error', 'client', 403, TRUE, 'client_insufficient_balance', FALSE, $2, 'insufficient balance'),
       ($1, 'request', 'billing_error', 'client', 403, TRUE, 'client_insufficient_balance', FALSE, $2, 'insufficient balance')`,
		start.Add(30*time.Minute), service.OpsSLAOutcomeVersion)
	require.NoError(t, err)

	q := fmt.Sprintf("start_time=%s&end_time=%s", start.Format(time.RFC3339), end.Format(time.RFC3339))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/overview?"+q, nil))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	body, _ := io.ReadAll(rec.Body)
	t.Logf("GET /overview（90%% 向量）→\n%s", gc320PrettyJSON(t, body))
	require.InDelta(t, 0.9, gjson.GetBytes(body, "data.sla").Float(), 0.0001)
	require.EqualValues(t, 9, gjson.GetBytes(body, "data.success_count").Int())
	require.EqualValues(t, 3, gjson.GetBytes(body, "data.error_count_total").Int())
	require.EqualValues(t, 2, gjson.GetBytes(body, "data.business_limited_count").Int())
	require.EqualValues(t, 1, gjson.GetBytes(body, "data.error_count_sla").Int())

	// 再加用户限额/订阅/入口鉴权：仍为 90%。
	_, err = db.ExecContext(ctx, `INSERT INTO ops_error_logs
 (created_at, error_phase, error_type, error_owner, status_code, is_business_limited, sla_outcome, sla_counted, sla_outcome_version, error_message)
VALUES ($1, 'request', 'subscription_error', 'client', 429, TRUE, 'client_quota_exhausted', FALSE, $2, 'quota exhausted'),
       ($1, 'request', 'subscription_error', 'client', 403, TRUE, 'client_subscription_limit', FALSE, $2, 'no subscription'),
       ($1, 'auth', 'authentication_error', 'client', 403, TRUE, 'client_auth_rejected', FALSE, $2, 'invalid api key')`,
		start.Add(35*time.Minute), service.OpsSLAOutcomeVersion)
	require.NoError(t, err)

	rec2 := httptest.NewRecorder()
	router.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/overview?"+q, nil))
	require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())
	body2, _ := io.ReadAll(rec2.Body)
	t.Logf("GET /overview（再加业务限制）→\n%s", gc320PrettyJSON(t, body2))
	require.InDelta(t, 0.9, gjson.GetBytes(body2, "data.sla").Float(), 0.0001, "业务限制不得拉低 SLA")
	require.EqualValues(t, 6, gjson.GetBytes(body2, "data.error_count_total").Int())

	// 零样本窗口：SLA 与各计数为 0，样本类字段（延迟分位）为 null，绝不显示 100%。
	emptyStart := time.Now().UTC().Truncate(time.Hour).Add(-30 * 24 * time.Hour)
	emptyEnd := emptyStart.Add(time.Hour)
	eq := fmt.Sprintf("start_time=%s&end_time=%s", emptyStart.Format(time.RFC3339), emptyEnd.Format(time.RFC3339))
	recEmpty := httptest.NewRecorder()
	router.ServeHTTP(recEmpty, httptest.NewRequest(http.MethodGet, "/overview?"+eq, nil))
	require.Equal(t, http.StatusOK, recEmpty.Code, recEmpty.Body.String())
	emptyBody, _ := io.ReadAll(recEmpty.Body)
	t.Logf("GET /overview（零样本窗口）→\n%s", gc320PrettyJSON(t, emptyBody))
	require.EqualValues(t, 0, gjson.GetBytes(emptyBody, "data.success_count").Int())
	require.EqualValues(t, 0, gjson.GetBytes(emptyBody, "data.sla").Float(), "零样本显示 0，不声称 100%%")
	require.Equal(t, "null", gjson.GetBytes(emptyBody, "data.duration.p50_ms").Raw, "无样本分位必须是 null")

	recWin := httptest.NewRecorder()
	router.ServeHTTP(recWin, httptest.NewRequest(http.MethodGet, "/window?"+eq, nil))
	require.Equal(t, http.StatusOK, recWin.Code, recWin.Body.String())
	winBody, _ := io.ReadAll(recWin.Body)
	t.Logf("GET /window（零样本窗口）→\n%s", gc320PrettyJSON(t, winBody))
	require.EqualValues(t, 0, gjson.GetBytes(winBody, "data.success_count").Int())
	require.EqualValues(t, 0, gjson.GetBytes(winBody, "data.error_count_total").Int())
}

func gc320PrettyJSON(t *testing.T, raw []byte) string {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return string(raw)
	}
	out, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return string(raw)
	}
	return string(out)
}
