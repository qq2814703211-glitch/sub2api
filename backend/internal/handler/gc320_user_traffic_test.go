//go:build integration

package handler_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/server/routes"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// GLORYCODE 0.3.20 · DB01–DB03 纵切（真实 PG + 真实 Redis + 真实路由）。
//
// 跑法：
//
//	SUB2API_TEST_POSTGRES_DSN='postgres://postgres@127.0.0.1:55501/sub2api_handler_test?sslmode=disable' \
//	SUB2API_TEST_REDIS_ADDR='127.0.0.1:16401' \
//	go test -tags=integration -count=1 -v -run '^TestGC320DB[0-9]+$' ./internal/handler
//
// 本包没有既有集成测试脚手架（integration_harness_test.go 仅存在于 repository 包），
// 因此由本文件自带 TestMain：连显式给出的专用测试库，绝不使用共享/生产 DSN。
// Redis 每个测试用独立 db index（每轮自增）隔离，测试结束不 FlushAll 全库。

var (
	gc320DB        *sql.DB
	gc320Ent       *dbent.Client
	gc320Redis     *redis.Client
	gc320RedisAddr string
	gc320RedisIdx  int
)

func requireGC320TrafficDB(t *testing.T) {
	t.Helper()
	if gc320DB == nil || gc320Redis == nil {
		t.Skip("GC320 traffic tests require SUB2API_TEST_POSTGRES_DSN and SUB2API_TEST_REDIS_ADDR")
	}
}

func TestMain(m *testing.M) {
	dsn := strings.TrimSpace(os.Getenv("SUB2API_TEST_POSTGRES_DSN"))
	redisAddr := strings.TrimSpace(os.Getenv("SUB2API_TEST_REDIS_ADDR"))
	if dsn == "" || redisAddr == "" {
		os.Exit(m.Run())
	}
	timezone.Init("UTC")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		fmt.Fprintf(os.Stderr, "GC320_DB_FAIL: open postgres: %v\n", err)
		os.Exit(1)
	}
	for i := 0; i < 30; i++ {
		if err = db.PingContext(ctx); err == nil {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "GC320_DB_FAIL: ping postgres: %v\n", err)
		os.Exit(1)
	}
	if err := repository.ApplyMigrations(ctx, db); err != nil {
		fmt.Fprintf(os.Stderr, "GC320_DB_FAIL: apply migrations: %v\n", err)
		os.Exit(1)
	}
	rdb := redis.NewClient(&redis.Options{Addr: redisAddr, DB: 15})
	if err := rdb.Ping(ctx).Err(); err != nil {
		fmt.Fprintf(os.Stderr, "GC320_DB_FAIL: ping redis: %v\n", err)
		os.Exit(1)
	}

	gc320DB = db
	gc320Redis = rdb
	gc320RedisAddr = redisAddr
	gc320Ent = dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, db)))

	code := m.Run()
	_ = gc320Ent.Close()
	_ = rdb.Close()
	_ = db.Close()
	os.Exit(code)
}

// gc320Router 用真实路由注册表 + 真实中间件链装配引擎。
// JWT 中间件替换成测试桩：按 X-Test-User 头把 AuthSubject 写进上下文（真实 JWT 由 PA 套件覆盖）。
func gc320Router(t *testing.T, db *sql.DB, rdb *redis.Client, dbIndex int) (*gin.Engine, *handler.UserTrafficHandler) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	cfg := &config.Config{}
	userRepo := repository.NewUserRepository(gc320Ent, db)
	usageLogRepo := repository.NewUsageLogRepository(gc320Ent, db)
	groupRepo := repository.NewGroupRepository(gc320Ent, db)
	settingRepo := repository.NewSettingRepository(gc320Ent)

	settingService := service.NewSettingService(settingRepo, cfg)
	usageService := service.NewUsageService(usageLogRepo, userRepo, gc320Ent, nil)
	inflightStore := repository.NewUsageInflightCache(rdb, 15)
	inflightService := service.NewUsageInflightService(inflightStore, groupRepo)

	trafficKeyRepo := repository.NewUserTrafficKeyOptionsRepository(db)
	trafficHandler := handler.NewUserTrafficHandler(inflightService, usageService, trafficKeyRepo, nil, settingService)
	handlers := &handler.Handlers{UserTraffic: trafficHandler}

	jwtStub := middleware.JWTAuthMiddleware(func(c *gin.Context) {
		raw := strings.TrimSpace(c.GetHeader("X-Test-User"))
		var uid int64
		if raw == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"code": 401, "message": "missing X-Test-User"})
			return
		}
		if _, err := fmt.Sscanf(raw, "%d", &uid); err != nil || uid <= 0 {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"code": 401, "message": "bad X-Test-User"})
			return
		}
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: uid, Concurrency: 5})
		c.Set(string(middleware.ContextKeyUserRole), "user")
		c.Next()
	})
	auditStub := middleware.AuditLogMiddleware(func(c *gin.Context) { c.Next() })
	panelLimiter := middleware.NewPanelRateLimiter(rdb, settingService)

	engine := gin.New()
	v1 := engine.Group("/api/v1")
	routes.RegisterUserRoutes(v1, handlers, jwtStub, auditStub, settingService, panelLimiter)
	return engine, trafficHandler
}

func gc320Tag(t *testing.T) string {
	t.Helper()
	return fmt.Sprintf("gc320-%s-%d", strings.ReplaceAll(t.Name(), "/", "_"), time.Now().UnixNano())
}

type gc320Fixture struct {
	tag   string
	userA int64
	userB int64
	keyA1 int64
	keyA2 int64
	keyB1 int64
	acct  int64
}

// gc320Seed 建立两名隔离用户、各自 API Key 与一个上游账号（usage_logs 的 NOT NULL FK）。
func gc320Seed(t *testing.T, db *sql.DB) gc320Fixture {
	t.Helper()
	tag := gc320Tag(t)
	f := gc320Fixture{tag: tag}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	insertUser := func(suffix, email string) int64 {
		var id int64
		err := db.QueryRow(`INSERT INTO users (email, password_hash, role, status, concurrency) VALUES ($1,$2,'user','active',5) RETURNING id`,
			email, "hash-"+tag).Scan(&id)
		must(err)
		return id
	}
	f.userA = insertUser("a", tag+"-alice@example.test")
	f.userB = insertUser("b", tag+"-bob@example.test")

	insertKey := func(uid int64, name, secret string) int64 {
		var id int64
		err := db.QueryRow(`INSERT INTO api_keys (user_id, key, name, status) VALUES ($1,$2,$3,'active') RETURNING id`,
			uid, secret, name).Scan(&id)
		must(err)
		return id
	}
	f.keyA1 = insertKey(f.userA, "alice-main-"+tag, "sk-alice1-"+tag)
	f.keyA2 = insertKey(f.userA, "alice-extra-"+tag, "sk-alice2-"+tag)
	f.keyB1 = insertKey(f.userB, "bob-main-"+tag, "sk-bob1-"+tag)

	err := db.QueryRow(`INSERT INTO accounts (name, platform, type, status) VALUES ($1,'anthropic','apikey','active') RETURNING id`, "acct-"+tag).Scan(&f.acct)
	must(err)
	return f
}

func gc320Snapshot(f gc320Fixture, uid, keyID int64, keyName, reqID, model string, startedAt time.Time) service.UsageInflightSnapshot {
	return service.UsageInflightSnapshot{
		RequestID:  reqID,
		UserID:     uid,
		APIKeyID:   keyID,
		APIKeyName: keyName,
		GroupID:    0,
		Email:      "leak-" + reqID + "@example.test",
		Username:   "leak-user-" + reqID,
		Model:      model,
		Stream:     true,
		StartedAt:  startedAt,
	}
}

type gc320Envelope struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func gc320Do(t *testing.T, engine *gin.Engine, method, path string, uid int64) (int, []byte) {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	if uid > 0 {
		req.Header.Set("X-Test-User", fmt.Sprintf("%d", uid))
	}
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)
	body, _ := io.ReadAll(w.Body)
	return w.Code, body
}

func gc320KeysOf(t *testing.T, raw map[string]json.RawMessage) []string {
	t.Helper()
	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// TestGC320DB01 —— DB01 验收：通过实际 UsageInflightStore.ListByUser 读取两名隔离用户
// 及过期项，当前用户只见本人新鲜请求，且响应只含所需字段（无邮箱/用户名/凭据/他人账号）。
func TestGC320DB01(t *testing.T) {
	requireGC320TrafficDB(t)
	ctx := context.Background()
	db, rdb := gc320DB, gc320Redis
	engine, traffic := gc320Router(t, db, rdb, 15)
	f := gc320Seed(t, db)

	store := repository.NewUsageInflightCache(rdb, 15)
	now := time.Now().UTC()
	freshA := gc320Snapshot(f, f.userA, f.keyA1, "alice-main-"+f.tag, "req-a-fresh-"+f.tag, "claude-sonnet-4-5", now.Add(-30*time.Second))
	staleA := gc320Snapshot(f, f.userA, f.keyA2, "alice-extra-"+f.tag, "req-a-stale-"+f.tag, "claude-stale-4-5", now.Add(-2*time.Hour))
	freshB := gc320Snapshot(f, f.userB, f.keyB1, "bob-main-"+f.tag, "req-b-fresh-"+f.tag, "gpt-5-bob", now.Add(-10*time.Second))
	for _, snap := range []service.UsageInflightSnapshot{freshA, staleA, freshB} {
		if err := store.Register(ctx, snap); err != nil {
			t.Fatalf("register inflight %s: %v", snap.RequestID, err)
		}
	}
	t.Cleanup(func() {
		_ = store.Release(ctx, freshA.UserID, freshA.RequestID, 0)
		_ = store.Release(ctx, staleA.UserID, staleA.RequestID, 0)
		_ = store.Release(ctx, freshB.UserID, freshB.RequestID, 0)
	})

	// 证据 1：存储层原始 ListByUser(A) 确实有 2 条（新鲜 + 过期），证明过期过滤发生在投影期。
	rawA, err := store.ListByUser(ctx, f.userA)
	if err != nil {
		t.Fatalf("store.ListByUser(A): %v", err)
	}
	sort.Slice(rawA, func(i, j int) bool { return rawA[i].RequestID < rawA[j].RequestID })
	rawIDs := make([]string, 0, len(rawA))
	for _, s := range rawA {
		rawIDs = append(rawIDs, s.RequestID)
	}
	t.Logf("DB01 evidence: store.ListByUser(userA=%d) raw=%v", f.userA, rawIDs)
	if len(rawA) != 2 {
		t.Fatalf("DB01 precondition: store.ListByUser(A) want 2 entries (fresh+stale), got %d: %v", len(rawA), rawIDs)
	}
	for _, want := range []string{freshA.RequestID, staleA.RequestID} {
		found := false
		for _, id := range rawIDs {
			if id == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("DB01 precondition: store.ListByUser(A) missing %s (got %v)", want, rawIDs)
		}
	}

	// 请求：A 调真实路由。
	status, body := gc320Do(t, engine, http.MethodGet, "/api/v1/usage/traffic", f.userA)
	t.Logf("DB01 GET /api/v1/usage/traffic as userA -> %d body=%s", status, truncateForLog(body, 1200))
	if status != http.StatusOK {
		t.Fatalf("DB01 status=%d want 200 body=%s", status, body)
	}
	var env gc320Envelope
	if err := json.Unmarshal(body, &env); err != nil || env.Code != 0 {
		t.Fatalf("DB01 envelope invalid: err=%v code=%d body=%s", err, env.Code, body)
	}
	var report handler.UserTrafficReport
	if err := json.Unmarshal(env.Data, &report); err != nil {
		t.Fatalf("DB01 report unmarshal: %v", err)
	}

	// 断言 1：只见到本人那一条新鲜请求。
	if len(report.Inflight.Items) != 1 {
		t.Fatalf("DB01 inflight items=%d want 1 (%v)", len(report.Inflight.Items), report.Inflight.Items)
	}
	got := report.Inflight.Items[0]
	if got.RequestID != freshA.RequestID {
		t.Fatalf("DB01 inflight request_id=%s want %s", got.RequestID, freshA.RequestID)
	}
	if got.State != "inflight" || got.APIKeyID != f.keyA1 || got.Model != "claude-sonnet-4-5" || !got.Stream {
		t.Fatalf("DB01 inflight item unexpected: %+v", got)
	}
	if report.Inflight.Count != 1 || report.Summary.Inflight != 1 {
		t.Fatalf("DB01 counts: inflight.count=%d summary.inflight=%d want 1/1", report.Inflight.Count, report.Summary.Inflight)
	}

	// 断言 2：过期项与另一用户都不在（逐字查 body）。
	rawBody := string(body)
	for _, forbidden := range []string{
		staleA.RequestID, freshB.RequestID,
		"leak-", "example.test", "bob-main", "alice-extra-",
		"\"email\"", "\"username\"", "\"user_id\"", "\"password", "sk-alice", "sk-bob",
	} {
		if strings.Contains(rawBody, forbidden) {
			t.Fatalf("DB01 response leaked forbidden token %q: %s", forbidden, truncateForLog(body, 1200))
		}
	}

	// 断言 3：响应逐字段核对（白名单），无管理员/凭据字段。
	var structure struct {
		Data struct {
			Inflight struct {
				Items []map[string]json.RawMessage `json:"items"`
			} `json:"inflight"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &structure); err != nil {
		t.Fatalf("DB01 structure unmarshal: %v", err)
	}
	wantInflightKeys := []string{"api_key_id", "api_key_name", "elapsed_ms", "group_id", "model", "request_id", "started_at", "state", "stream"}
	gotKeys := gc320KeysOf(t, structure.Data.Inflight.Items[0])
	if strings.Join(gotKeys, ",") != strings.Join(wantInflightKeys, ",") {
		t.Fatalf("DB01 inflight item keys=%v want %v", gotKeys, wantInflightKeys)
	}

	// 断言 4：伪造 user_id 不能换人（服务端不读该参数）。
	forged := fmt.Sprintf("/api/v1/usage/traffic?user_id=%d", f.userB)
	status2, body2 := gc320Do(t, engine, http.MethodGet, forged, f.userA)
	if status2 != http.StatusOK {
		t.Fatalf("DB01 forged user_id status=%d body=%s", status2, body2)
	}
	var report2 handler.UserTrafficReport
	var env2 gc320Envelope
	if err := json.Unmarshal(body2, &env2); err != nil || env2.Code != 0 {
		t.Fatalf("DB01 forged envelope: %v %s", err, body2)
	}
	if err := json.Unmarshal(env2.Data, &report2); err != nil {
		t.Fatalf("DB01 forged report: %v", err)
	}
	if len(report2.Inflight.Items) != 1 || report2.Inflight.Items[0].RequestID != freshA.RequestID {
		t.Fatalf("DB01 forged user_id switched identity: %+v", report2.Inflight.Items)
	}
	if strings.Contains(string(body2), freshB.RequestID) {
		t.Fatalf("DB01 forged user_id leaked B request: %s", body2)
	}

	// 断言 5：另一用户视角只见到自己的。
	statusB, bodyB := gc320Do(t, engine, http.MethodGet, "/api/v1/usage/traffic", f.userB)
	if statusB != http.StatusOK {
		t.Fatalf("DB01 userB status=%d body=%s", statusB, bodyB)
	}
	var envB gc320Envelope
	var reportB handler.UserTrafficReport
	if err := json.Unmarshal(bodyB, &envB); err != nil {
		t.Fatalf("DB01 userB envelope: %v", err)
	}
	if err := json.Unmarshal(envB.Data, &reportB); err != nil {
		t.Fatalf("DB01 userB report: %v", err)
	}
	if len(reportB.Inflight.Items) != 1 || reportB.Inflight.Items[0].RequestID != freshB.RequestID {
		t.Fatalf("DB01 userB sees wrong items: %+v", reportB.Inflight.Items)
	}
	if strings.Contains(string(bodyB), freshA.RequestID) || strings.Contains(string(bodyB), staleA.RequestID) {
		t.Fatalf("DB01 userB sees A's requests: %s", bodyB)
	}

	// 未认证：401。
	statusAnon, bodyAnon := gc320Do(t, engine, http.MethodGet, "/api/v1/usage/traffic", 0)
	if statusAnon != http.StatusUnauthorized {
		t.Fatalf("DB01 anonymous status=%d want 401 body=%s", statusAnon, bodyAnon)
	}
	_ = traffic
}

// TestGC320DB02 —— DB02 验收：静态路由登记在 /:id 之前；伪造 user_id 不能换人；
// 筛选（api_key_id / model）与分页（page/page_size）生效；/traffic/keys 只列本人 key。
func TestGC320DB02(t *testing.T) {
	requireGC320TrafficDB(t)
	ctx := context.Background()
	db, rdb := gc320DB, gc320Redis
	engine, _ := gc320Router(t, db, rdb, 15)
	f := gc320Seed(t, db)

	store := repository.NewUsageInflightCache(rdb, 15)
	now := time.Now().UTC()
	snaps := []service.UsageInflightSnapshot{
		gc320Snapshot(f, f.userA, f.keyA1, "alice-main-"+f.tag, "req-a1-"+f.tag, "claude-sonnet-4-5", now.Add(-5*time.Second)),
		gc320Snapshot(f, f.userA, f.keyA2, "alice-extra-"+f.tag, "req-a2-"+f.tag, "gpt-5-mini", now.Add(-4*time.Second)),
		gc320Snapshot(f, f.userB, f.keyB1, "bob-main-"+f.tag, "req-b-"+f.tag, "claude-sonnet-4-5", now.Add(-3*time.Second)),
	}
	for _, snap := range snaps {
		if err := store.Register(ctx, snap); err != nil {
			t.Fatalf("register %s: %v", snap.RequestID, err)
		}
	}
	t.Cleanup(func() {
		for _, snap := range snaps {
			_ = store.Release(ctx, snap.UserID, snap.RequestID, 0)
		}
	})

	// 路由顺序：/usage/traffic 必须命中静态处理（不是被 /usage/:id 吃掉）。
	status, body := gc320Do(t, engine, http.MethodGet, "/api/v1/usage/traffic", f.userA)
	if status != http.StatusOK {
		t.Fatalf("DB02 /usage/traffic status=%d body=%s", status, body)
	}
	if strings.Contains(string(body), "Invalid id") || strings.Contains(string(body), `"byid`) {
		t.Fatalf("DB02 /usage/traffic hit dynamic /:id route: %s", body)
	}

	// 筛选 api_key_id：只留 keyA2 那条。
	status, body = gc320Do(t, engine, http.MethodGet, fmt.Sprintf("/api/v1/usage/traffic?api_key_id=%d", f.keyA2), f.userA)
	if status != http.StatusOK {
		t.Fatalf("DB02 api_key_id filter status=%d body=%s", status, body)
	}
	var env gc320Envelope
	var report handler.UserTrafficReport
	if err := json.Unmarshal(body, &env); err != nil || json.Unmarshal(env.Data, &report) != nil {
		t.Fatalf("DB02 api_key_id filter decode: %v %s", err, body)
	}
	if len(report.Inflight.Items) != 1 || report.Inflight.Items[0].APIKeyID != f.keyA2 {
		t.Fatalf("DB02 api_key_id filter got %+v", report.Inflight.Items)
	}

	// 筛选 model：claude 只剩 keyA1 那条（A 的两条 key 里只有 keyA1 是 claude）。
	status, body = gc320Do(t, engine, http.MethodGet, "/api/v1/usage/traffic?model=claude-sonnet-4-5", f.userA)
	if status != http.StatusOK {
		t.Fatalf("DB02 model filter status=%d body=%s", status, body)
	}
	report = handler.UserTrafficReport{}
	if err := json.Unmarshal(body, &env); err != nil || json.Unmarshal(env.Data, &report) != nil {
		t.Fatalf("DB02 model filter decode: %v %s", err, body)
	}
	if len(report.Inflight.Items) != 1 || report.Inflight.Items[0].APIKeyID != f.keyA1 {
		t.Fatalf("DB02 model filter got %+v", report.Inflight.Items)
	}

	// 筛选他人 api_key_id（B 的 key）：A 只会得到空集，不能看到 B 的请求。
	status, body = gc320Do(t, engine, http.MethodGet, fmt.Sprintf("/api/v1/usage/traffic?api_key_id=%d", f.keyB1), f.userA)
	if status != http.StatusOK {
		t.Fatalf("DB02 foreign api_key_id status=%d body=%s", status, body)
	}
	report = handler.UserTrafficReport{}
	if err := json.Unmarshal(body, &env); err != nil || json.Unmarshal(env.Data, &report) != nil {
		t.Fatalf("DB02 foreign api_key_id decode: %v %s", err, body)
	}
	if len(report.Inflight.Items) != 0 {
		t.Fatalf("DB02 foreign api_key_id leaked items: %+v", report.Inflight.Items)
	}

	// 分页：为 A 造 3 条已结算记录（在 24h 窗口内），page_size=2 应得到 total=3 pages=2，
	// 第 1 页 2 条、第 2 页 1 条。
	for i := 1; i <= 3; i++ {
		reqID := fmt.Sprintf("req-a-settled-%d-%s", i, f.tag)
		_, err := db.Exec(`INSERT INTO usage_logs (user_id, api_key_id, account_id, request_id, model, input_tokens, output_tokens, total_cost, actual_cost, stream, duration_ms, created_at)
			VALUES ($1,$2,$3,$4,$5,10,20,0.01,0.01,true,$6, $7)`,
			f.userA, f.keyA1, f.acct, reqID, "claude-sonnet-4-5", 100*i, now.Add(-time.Duration(i)*time.Minute))
		if err != nil {
			t.Fatalf("DB02 insert settled %d: %v", i, err)
		}
	}
	// B 也插一条，确保 A 的分页总数不包含 B。
	_, err := db.Exec(`INSERT INTO usage_logs (user_id, api_key_id, account_id, request_id, model, total_cost, actual_cost, stream, duration_ms, created_at)
		VALUES ($1,$2,$3,$4,'gpt-5-mini',0.02,0.02,false,50,$5)`, f.userB, f.keyB1, f.acct, "req-b-settled-"+f.tag, now)
	if err != nil {
		t.Fatalf("DB02 insert B settled: %v", err)
	}

	status, body = gc320Do(t, engine, http.MethodGet, "/api/v1/usage/traffic?state=settled&page=1&page_size=2", f.userA)
	if status != http.StatusOK {
		t.Fatalf("DB02 settled page1 status=%d body=%s", status, body)
	}
	report = handler.UserTrafficReport{}
	if err := json.Unmarshal(body, &env); err != nil || json.Unmarshal(env.Data, &report) != nil {
		t.Fatalf("DB02 settled page1 decode: %v %s", err, body)
	}
	if report.Settled.Total != 3 || report.Settled.Pages != 2 || len(report.Settled.Items) != 2 || report.Settled.Page != 1 {
		t.Fatalf("DB02 settled page1: total=%d pages=%d items=%d page=%d body=%s",
			report.Settled.Total, report.Settled.Pages, len(report.Settled.Items), report.Settled.Page, body)
	}
	if report.Summary.Settled != 3 {
		t.Fatalf("DB02 summary.settled=%d want 3", report.Summary.Settled)
	}
	for _, it := range report.Settled.Items {
		if !strings.HasPrefix(it.RequestID, "req-a-settled-") {
			t.Fatalf("DB02 settled leaked non-A row: %+v", it)
		}
		if it.State != "settled" {
			t.Fatalf("DB02 settled state=%s want settled", it.State)
		}
	}
	// 已结算字段白名单核对。
	var settledStruct struct {
		Data struct {
			Settled struct {
				Items []map[string]json.RawMessage `json:"items"`
			} `json:"settled"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &settledStruct); err != nil {
		t.Fatalf("DB02 settled struct: %v", err)
	}
	wantSettledKeys := []string{"actual_cost", "api_key_id", "duration_ms", "id", "model", "request_id", "request_type", "started_at", "state", "stream", "total_cost"}
	gotSettledKeys := gc320KeysOf(t, settledStruct.Data.Settled.Items[0])
	if strings.Join(gotSettledKeys, ",") != strings.Join(wantSettledKeys, ",") {
		t.Fatalf("DB02 settled item keys=%v want %v", gotSettledKeys, wantSettledKeys)
	}

	status, body = gc320Do(t, engine, http.MethodGet, "/api/v1/usage/traffic?state=settled&page=2&page_size=2", f.userA)
	if status != http.StatusOK {
		t.Fatalf("DB02 settled page2 status=%d body=%s", status, body)
	}
	report = handler.UserTrafficReport{}
	if err := json.Unmarshal(body, &env); err != nil || json.Unmarshal(env.Data, &report) != nil {
		t.Fatalf("DB02 settled page2 decode: %v %s", err, body)
	}
	if len(report.Settled.Items) != 1 || report.Settled.Page != 2 || report.Settled.Total != 3 {
		t.Fatalf("DB02 settled page2: items=%d page=%d total=%d", len(report.Settled.Items), report.Settled.Page, report.Settled.Total)
	}

	// /traffic/keys：只列本人两把 key（B 的 key 不出现），q 搜索生效。
	status, body = gc320Do(t, engine, http.MethodGet, "/api/v1/usage/traffic/keys", f.userA)
	if status != http.StatusOK {
		t.Fatalf("DB02 traffic/keys status=%d body=%s", status, body)
	}
	var keysEnv struct {
		Code int `json:"code"`
		Data struct {
			Items []service.TrafficKeyOption `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &keysEnv); err != nil || keysEnv.Code != 0 {
		t.Fatalf("DB02 traffic/keys decode: %v %s", err, body)
	}
	ids := map[int64]bool{}
	for _, k := range keysEnv.Data.Items {
		ids[k.ID] = true
	}
	if !ids[f.keyA1] || !ids[f.keyA2] || ids[f.keyB1] || len(keysEnv.Data.Items) != 2 {
		t.Fatalf("DB02 traffic/keys ids=%v want only A keys [%d,%d]", keysEnv.Data.Items, f.keyA1, f.keyA2)
	}
	if strings.Contains(string(body), "bob-main") || strings.Contains(string(body), "sk-") {
		t.Fatalf("DB02 traffic/keys leaked B key or secret: %s", body)
	}
	status, body = gc320Do(t, engine, http.MethodGet, "/api/v1/usage/traffic/keys?q=extra", f.userA)
	if status != http.StatusOK {
		t.Fatalf("DB02 traffic/keys q status=%d body=%s", status, body)
	}
	keysEnv.Data.Items = nil
	if err := json.Unmarshal(body, &keysEnv); err != nil {
		t.Fatalf("DB02 traffic/keys q decode: %v", err)
	}
	if len(keysEnv.Data.Items) != 1 || keysEnv.Data.Items[0].ID != f.keyA2 {
		t.Fatalf("DB02 traffic/keys q got %+v", keysEnv.Data.Items)
	}

	// 伪造 user_id 于 /traffic/keys 同样无效。
	status, body = gc320Do(t, engine, http.MethodGet, fmt.Sprintf("/api/v1/usage/traffic/keys?user_id=%d", f.userB), f.userA)
	if status != http.StatusOK {
		t.Fatalf("DB02 traffic/keys forged user_id status=%d body=%s", status, body)
	}
	if strings.Contains(string(body), "bob-main") {
		t.Fatalf("DB02 traffic/keys forged user_id leaked B keys: %s", body)
	}

	// 非法 state / hours 参数显式拒绝（不静默放行）。
	status, body = gc320Do(t, engine, http.MethodGet, "/api/v1/usage/traffic?state=bogus", f.userA)
	if status != http.StatusBadRequest {
		t.Fatalf("DB02 invalid state status=%d want 400 body=%s", status, body)
	}
	status, body = gc320Do(t, engine, http.MethodGet, "/api/v1/usage/traffic?hours=9999", f.userA)
	if status != http.StatusBadRequest {
		t.Fatalf("DB02 invalid hours status=%d want 400 body=%s", status, body)
	}
}

// TestGC320DB03 —— DB03 验收：一条真实挂起请求在途可见；结束后从在途消失，并能在已结算记录里查到；
// 三个分桶（在途/已结算/错误）计数分开。
func TestGC320DB03(t *testing.T) {
	requireGC320TrafficDB(t)
	ctx := context.Background()
	db, rdb := gc320DB, gc320Redis
	engine, _ := gc320Router(t, db, rdb, 15)
	f := gc320Seed(t, db)

	store := repository.NewUsageInflightCache(rdb, 15)
	reqID := "req-db03-live-" + f.tag
	started := time.Now().UTC().Add(-2 * time.Second)
	snap := gc320Snapshot(f, f.userA, f.keyA1, "alice-main-"+f.tag, reqID, "claude-sonnet-4-5", started)
	if err := store.Register(ctx, snap); err != nil {
		t.Fatalf("DB03 register: %v", err)
	}
	t.Cleanup(func() { _ = store.Release(ctx, f.userA, reqID, 0) })

	decode := func(body []byte) handler.UserTrafficReport {
		t.Helper()
		var env gc320Envelope
		if err := json.Unmarshal(body, &env); err != nil || env.Code != 0 {
			t.Fatalf("DB03 envelope: err=%v code=%d body=%s", err, env.Code, body)
		}
		var rep handler.UserTrafficReport
		if err := json.Unmarshal(env.Data, &rep); err != nil {
			t.Fatalf("DB03 report: %v body=%s", err, body)
		}
		return rep
	}

	// 挂起中：inflight 1、settled 0、errors 0（未开启错误视图时 fail-closed 给空桶）。
	status, body := gc320Do(t, engine, http.MethodGet, "/api/v1/usage/traffic", f.userA)
	if status != http.StatusOK {
		t.Fatalf("DB03 inflight status=%d body=%s", status, body)
	}
	rep := decode(body)
	if rep.Inflight.Count != 1 || rep.Summary.Inflight != 1 || rep.Inflight.Items[0].RequestID != reqID {
		t.Fatalf("DB03 inflight visible: %+v summary=%+v", rep.Inflight, rep.Summary)
	}
	if rep.Inflight.Items[0].ElapsedMS < 1500 {
		t.Fatalf("DB03 elapsed_ms=%d want >= ~2000", rep.Inflight.Items[0].ElapsedMS)
	}
	if rep.Summary.Settled != 0 || rep.Summary.Errors != 0 {
		t.Fatalf("DB03 settled/errors before settle: %+v", rep.Summary)
	}

	// 结束：Release 后从在途消失。
	if err := store.Release(ctx, f.userA, reqID, 0); err != nil {
		t.Fatalf("DB03 release: %v", err)
	}
	status, body = gc320Do(t, engine, http.MethodGet, "/api/v1/usage/traffic?state=inflight", f.userA)
	if status != http.StatusOK {
		t.Fatalf("DB03 after release status=%d body=%s", status, body)
	}
	rep = decode(body)
	if rep.Inflight.Count != 0 || len(rep.Inflight.Items) != 0 {
		t.Fatalf("DB03 inflight after release: %+v", rep.Inflight)
	}

	// 最终记录落账：同一 request_id 可从已结算查询到。
	finishedAt := time.Now().UTC()
	_, err := db.Exec(`INSERT INTO usage_logs (user_id, api_key_id, account_id, request_id, model, input_tokens, output_tokens, total_cost, actual_cost, stream, duration_ms, created_at)
		VALUES ($1,$2,$3,$4,$5,120,340,0.0123,0.0123,true,$6,$7)`,
		f.userA, f.keyA1, f.acct, reqID, "claude-sonnet-4-5", int(finishedAt.Sub(started).Milliseconds()), finishedAt)
	if err != nil {
		t.Fatalf("DB03 insert final usage_log: %v", err)
	}
	status, body = gc320Do(t, engine, http.MethodGet, fmt.Sprintf("/api/v1/usage/traffic?state=settled&page=1&page_size=10&model=claude-sonnet-4-5"), f.userA)
	if status != http.StatusOK {
		t.Fatalf("DB03 settled query status=%d body=%s", status, body)
	}
	rep = decode(body)
	found := false
	for _, it := range rep.Settled.Items {
		if it.RequestID == reqID {
			found = true
			if it.State != "settled" || it.APIKeyID != f.keyA1 || it.ActualCost != 0.0123 {
				t.Fatalf("DB03 settled row mismatch: %+v", it)
			}
		}
	}
	if !found || rep.Summary.Settled != 1 {
		t.Fatalf("DB03 final record not queried: found=%v summary=%+v items=%+v", found, rep.Summary, rep.Settled.Items)
	}

	// 三桶 state 过滤：state 只筛 items，summary 三个计数始终按窗口真实计算
	// （否则角标会因为用户切页签而被误读成 0）。
	status, body = gc320Do(t, engine, http.MethodGet, "/api/v1/usage/traffic?state=inflight", f.userA)
	if status != http.StatusOK {
		t.Fatalf("DB03 state=inflight status=%d body=%s", status, body)
	}
	rep = decode(body)
	if len(rep.Settled.Items) != 0 {
		t.Fatalf("DB03 state=inflight should drop settled items: %d", len(rep.Settled.Items))
	}
	if rep.Summary.Settled != 1 {
		t.Fatalf("DB03 state=inflight summary.settled=%d want real count 1 (summary must not be filtered by state)", rep.Summary.Settled)
	}
	if rep.Summary.Inflight != len(rep.Inflight.Items) {
		t.Fatalf("DB03 summary.inflight=%d != returned items=%d", rep.Summary.Inflight, len(rep.Inflight.Items))
	}
	status, body = gc320Do(t, engine, http.MethodGet, "/api/v1/usage/traffic?state=settled", f.userA)
	if status != http.StatusOK {
		t.Fatalf("DB03 state=settled status=%d body=%s", status, body)
	}
	rep = decode(body)
	if len(rep.Inflight.Items) != 0 || rep.Summary.Inflight != 0 {
		t.Fatalf("DB03 state=settled should drop inflight items but keep real settled count: %+v", rep.Summary)
	}
	if rep.Summary.Settled != 1 {
		t.Fatalf("DB03 state=settled summary.settled=%d want 1", rep.Summary.Settled)
	}
	status, body = gc320Do(t, engine, http.MethodGet, "/api/v1/usage/traffic?state=error", f.userA)
	if status != http.StatusOK {
		t.Fatalf("DB03 state=error status=%d body=%s", status, body)
	}
	rep = decode(body)
	if len(rep.Inflight.Items) != 0 || len(rep.Settled.Items) != 0 {
		t.Fatalf("DB03 state=error should drop inflight/settled items: inflight=%d settled=%d", len(rep.Inflight.Items), len(rep.Settled.Items))
	}
}

func truncateForLog(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(bytes.TrimSpace(b[:n])) + "...(truncated)"
}
