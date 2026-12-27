//go:build unit

package handler

// GC320 Persistent 使用记录闭环：真实 POST /v1/responses → OpenAI 网关 handler
// → service.OpenAIGatewayService → 可计数本地受控 HTTPUpstream（不发真网络）
// → 真实 PostgreSQL usage_logs（reasoning_effort / requested_reasoning_effort 两列）
// → 普通用户 GET /usage 与管理员 GET /admin/usage 的真实 HTTP JSON。
//
// 需要外部隔离 PostgreSQL DSN（绝不指向生产；未设置则 skip）：
//
//	GC320_PERSISTENT_TEST_POSTGRES_DSN=postgres://postgres@127.0.0.1:55440/gc320_persistent_it?sslmode=disable
//
// 每次运行在 base DSN 上 CREATE DATABASE ... TEMPLATE template0 派生新库并跑
// repository.ApplyMigrations，测试结束 DROP，不写入既有库。

import (
	"bytes"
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
	"sync"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	_ "github.com/Wei-Shaw/sub2api/ent/runtime"
	"github.com/Wei-Shaw/sub2api/internal/config"
	adminhandler "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const gc320PersistentTestModel = "gpt-6.3-astra"

func gc320PersistentHTTPDSN(t *testing.T) string {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("GC320_PERSISTENT_TEST_POSTGRES_DSN"))
	if dsn == "" {
		t.Skip("GC320_PERSISTENT_TEST_POSTGRES_DSN not set; isolated PostgreSQL required")
	}
	return dsn
}

// gc320PersistentNewIsolatedDB 在 base DSN 上建独立库并跑全部迁移（与 gc320-sla 同模式）。
func gc320PersistentNewIsolatedDB(t *testing.T, baseDSN string) *sql.DB {
	t.Helper()
	admin, err := sql.Open("postgres", baseDSN)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })

	name := fmt.Sprintf("gc320persist_%d_%d", time.Now().UnixNano(), os.Getpid())
	_, err = admin.Exec(`CREATE DATABASE ` + name + ` TEMPLATE template0`)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = admin.Exec(`DROP DATABASE IF EXISTS ` + name + ` WITH (FORCE)`) })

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

type gc320PersistentFixtures struct {
	userID, keyID, accountID, groupID int64
	apiKey                            *service.APIKey
	account                           *service.Account
	group                             *service.Group
}

func gc320PersistentSeed(t *testing.T, db *sql.DB, maxEffort, overLimit string, balance float64) gc320PersistentFixtures {
	t.Helper()
	ctx := context.Background()
	// 表列顺序见 migrations/001_init.sql 与后续 ADD COLUMN；只填 NOT NULL 无默认值列。
	var f gc320PersistentFixtures
	require.NoError(t, db.QueryRowContext(ctx, `INSERT INTO users (email, password_hash, balance) VALUES ($1, 'x', $2) RETURNING id`, "gc320persist@fixture.invalid", balance).Scan(&f.userID))
	require.NoError(t, db.QueryRowContext(ctx, `INSERT INTO accounts (name, platform, type, credentials) VALUES ('gc320persist-acct', 'openai', 'apikey', '{"api_key":"synthetic","base_url":"https://upstream.example"}'::jsonb) RETURNING id`).Scan(&f.accountID))
	require.NoError(t, db.QueryRowContext(ctx, `INSERT INTO groups (name, platform, max_reasoning_effort, max_reasoning_effort_over_limit, rate_multiplier) VALUES ('gc320persist-group', 'openai', $1, $2, 1) RETURNING id`, maxEffort, overLimit).Scan(&f.groupID))
	_, err := db.ExecContext(ctx, `INSERT INTO account_groups (account_id, group_id) VALUES ($1, $2)`, f.accountID, f.groupID)
	require.NoError(t, err)
	var keyID int64
	require.NoError(t, db.QueryRowContext(ctx, `INSERT INTO api_keys (user_id, key, name, group_id) VALUES ($1, 'sk-gc320persist-fixture', 'gc320persist', $2) RETURNING id`, f.userID, f.groupID).Scan(&keyID))
	f.keyID = keyID
	gid := f.groupID
	uid := f.userID
	// 真实从 DB 读回 Group（含 max_reasoning_effort / over_limit），与线上策略入口同源。
	group, err := repository.NewGroupRepository(dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, db))), db).GetByIDLite(ctx, gid)
	require.NoError(t, err)
	require.NotNil(t, group)
	f.group = group
	f.apiKey = &service.APIKey{
		ID: keyID, UserID: uid, GroupID: &gid, Key: "sk-gc320persist-fixture",
		User:  &service.User{ID: uid, Status: service.StatusActive, Balance: balance},
		Group: group,
	}
	f.account = &service.Account{
		ID: f.accountID, Name: "gc320persist-acct", Platform: service.PlatformOpenAI,
		Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true,
		Concurrency: 1, Credentials: map[string]any{"api_key": "synthetic", "base_url": "https://upstream.example"},
		GroupIDs: []int64{gid},
	}
	return f
}

// gc320PersistentAccountRepo 复用既有 normalForwardHandlerAccounts（内含
// ListByGroup / ListModelAvailabilityCandidates 等快照所需方法），只覆写按组过滤。
type gc320PersistentAccountRepo struct{ normalForwardHandlerAccounts }

func (r *gc320PersistentAccountRepo) ListSchedulableByGroupID(_ context.Context, groupID int64) ([]service.Account, error) {
	out := make([]service.Account, 0, len(r.accounts))
	for _, a := range r.accounts {
		for _, g := range a.GroupIDs {
			if g == groupID {
				out = append(out, a)
			}
		}
	}
	return out, nil
}

func (r *gc320PersistentAccountRepo) ListSchedulableByGroupIDAndPlatform(ctx context.Context, groupID int64, platform string) ([]service.Account, error) {
	out, _ := r.ListSchedulableByGroupID(ctx, groupID)
	filtered := out[:0]
	for _, a := range out {
		if a.Platform == platform {
			filtered = append(filtered, a)
		}
	}
	return filtered, nil
}

func (r *gc320PersistentAccountRepo) ListSchedulableByGroupIDAndPlatforms(ctx context.Context, groupID int64, platforms []string) ([]service.Account, error) {
	out, _ := r.ListSchedulableByGroupID(ctx, groupID)
	filtered := out[:0]
	for _, a := range out {
		for _, p := range platforms {
			if a.Platform == p {
				filtered = append(filtered, a)
				break
			}
		}
	}
	return filtered, nil
}

// gc320PersistentUpstream 是可计数的受控上游：记录每次调用的请求体与账号，
// 返回一个合法的 Responses 完成对象（含 usage），从不访问真实网络。
type gc320PersistentUpstream struct {
	service.HTTPUpstream
	name      string
	mu        sync.Mutex
	calls     int
	accountID []int64
	bodies    []string
	usage     string
	// sse=true 时以 text/event-stream 返回 response.created + response.completed
	// （与 composite_platform_test.go 的 SSE 受控 receiver 同形），模拟流式上游。
	sse bool
}

func (u *gc320PersistentUpstream) Do(req *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	var raw []byte
	if req.Body != nil {
		raw, _ = io.ReadAll(req.Body)
	}
	u.mu.Lock()
	u.calls++
	u.accountID = append(u.accountID, accountID)
	u.bodies = append(u.bodies, string(raw))
	sse := u.sse
	u.mu.Unlock()
	usage := u.usage
	if usage == "" {
		usage = `{"input_tokens":1000,"output_tokens":200}`
	}
	if sse {
		sseBody := strings.Join([]string{
			`event: response.created`,
			`data: {"type":"response.created","response":{"id":"resp-gc320persist","status":"in_progress","output":[]}}`,
			``,
			`event: response.completed`,
			`data: {"type":"response.completed","response":{"id":"resp-gc320persist","object":"response","status":"completed","model":"` + gc320PersistentTestModel + `","output":[{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok","annotations":[]}]}],"usage":` + usage + `}}`,
			``,
			``,
		}, "\n")
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "X-Request-Id": []string{"upstream-gc320persist"}},
			Body:       io.NopCloser(strings.NewReader(sseBody)),
			Request:    req,
		}, nil
	}
	payload := `{"id":"resp-gc320persist","object":"response","status":"completed","model":"` + gc320PersistentTestModel + `","output":[{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok","annotations":[]}]}],"usage":` + usage + `}`
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}, "X-Request-Id": []string{"upstream-gc320persist"}},
		Body:       io.NopCloser(strings.NewReader(payload)),
		Request:    req,
	}, nil
}

func (u *gc320PersistentUpstream) snapshot() (int, []string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.calls, append([]string(nil), u.bodies...)
}

// useSSE 让受控上游以 text/event-stream 作答，锁定流式路径。
func (u *gc320PersistentUpstream) useSSE() {
	u.mu.Lock()
	u.sse = true
	u.mu.Unlock()
}

type gc320PersistentEnv struct {
	db       *sql.DB
	router   *gin.Engine
	gateway  *service.OpenAIGatewayService
	handler  *OpenAIGatewayHandler
	upstream *gc320PersistentUpstream
	f        gc320PersistentFixtures
}

func gc320PersistentNewEnv(t *testing.T, db *sql.DB, maxEffort, overLimit string, usageJSON string) *gc320PersistentEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)
	f := gc320PersistentSeed(t, db, maxEffort, overLimit, 100)

	cfg := &config.Config{RunMode: config.RunModeStandard}
	cfg.Default.RateMultiplier = 1
	cfg.Gateway.MaxAccountSwitches = 1
	cfg.Gateway.Scheduling.DbFallbackEnabled = true

	upstream := &gc320PersistentUpstream{name: "gc320persist", usage: usageJSON}
	accountRepo := &gc320PersistentAccountRepo{normalForwardHandlerAccounts{accounts: []service.Account{*f.account}}}
	entClient := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	logRepo := repository.NewUsageLogRepository(entClient, db)
	billingRepo := repository.NewUsageBillingRepository(entClient, db)
	userRepo := repository.NewUserRepository(entClient, db)
	groupRepo := repository.NewGroupRepository(entClient, db)
	snapshot := service.NewSchedulerSnapshotService(nil, nil, accountRepo, groupRepo, cfg)
	billing := service.NewBillingCacheService(nil, userRepo, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	gateway := service.NewOpenAIGatewayService(
		accountRepo,
		logRepo,
		billingRepo,
		userRepo,
		nil,
		nil,
		nil,
		cfg,
		snapshot,
		service.NewConcurrencyService(&normalForwardHandlerSlots{}),
		service.NewBillingService(cfg, nil),
		nil,
		billing,
		upstream,
		&service.DeferredService{},
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
	)
	h := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(&normalForwardHandlerSlots{}), billing, &service.APIKeyService{}, nil, nil, nil, nil, cfg)

	userUsageService := service.NewUsageService(logRepo, userRepo, nil, nil)
	userUsageHandler := NewUsageHandler(userUsageService, &service.APIKeyService{}, nil, nil, nil)
	adminUsageService := service.NewUsageService(logRepo, userRepo, nil, nil)
	adminUsageHandler := adminhandler.NewUsageHandler(adminUsageService, nil, nil, nil)

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(string(middleware2.ContextKeyAPIKey), f.apiKey)
		c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: f.userID, Concurrency: 1})
		c.Next()
	})
	r.POST("/v1/responses", h.Responses)
	r.GET("/api/v1/usage", userUsageHandler.List)
	r.GET("/api/v1/admin/usage", adminUsageHandler.List)

	return &gc320PersistentEnv{db: db, router: r, gateway: gateway, handler: h, upstream: upstream, f: f}
}

type gc320PersistentResult struct {
	status int
	body   string
}

func (e *gc320PersistentEnv) postResponses(t *testing.T, clientRequestID, body string) gc320PersistentResult {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	if clientRequestID != "" {
		req = req.WithContext(context.WithValue(req.Context(), ctxkey.ClientRequestID, clientRequestID))
	}
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	return gc320PersistentResult{status: rec.Code, body: rec.Body.String()}
}

func (e *gc320PersistentEnv) get(t *testing.T, path string) gc320PersistentResult {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	return gc320PersistentResult{status: rec.Code, body: rec.Body.String()}
}

func gc320PersistentUsageRow(t *testing.T, db *sql.DB, requestID string) (effort, requested sql.NullString, rowID int64) {
	t.Helper()
	err := db.QueryRow(`SELECT id, reasoning_effort, requested_reasoning_effort FROM usage_logs WHERE request_id=$1`, requestID).Scan(&rowID, &effort, &requested)
	require.NoError(t, err)
	return
}

// gc320PersistentBillingRow 回读 usage_logs 的计费列：同用量（1000/200）下
// persistent / 固定档 / 无 effort 的 actual_cost 均为 0.016（#2483 探针实测），
// 倍率为分组默认 1，service_tier 不受影响。
func gc320PersistentBillingRow(t *testing.T, db *sql.DB, requestID string) (actualCost, rateMultiplier float64, serviceTier sql.NullString) {
	t.Helper()
	err := db.QueryRow(`SELECT actual_cost, COALESCE(rate_multiplier, 0), service_tier FROM usage_logs WHERE request_id=$1`, requestID).
		Scan(&actualCost, &rateMultiplier, &serviceTier)
	require.NoError(t, err)
	return
}

func gc320PersistentFindItem(body, requestID string) (gjson.Result, bool) {
	items := gjson.Get(body, "data.items")
	found := gjson.Result{}
	ok := false
	items.ForEach(func(_, v gjson.Result) bool {
		if v.Get("request_id").String() == requestID {
			found = v
			ok = true
			return false
		}
		return true
	})
	return found, ok
}

// TestGC320PersistentUsageHTTPPostgresRoundTrip 是 PER01/PER02/PER04 的真实闭环：
// 原生 persistent 请求 → 上游收到逐字保留的 persistent 对象 → usage_logs 两列均
// 记 persistent → /api/v1/usage 与 /api/v1/admin/usage 均能看到；计费倍率保持 1。
func TestGC320PersistentUsageHTTPPostgresRoundTrip(t *testing.T) {
	db := gc320PersistentNewIsolatedDB(t, gc320PersistentHTTPDSN(t))
	env := gc320PersistentNewEnv(t, db, "", "", "")

	const clientReqID = "gc320-persist-native-1"
	body := `{"model":"gpt-6.3-astra","tools":[{"type":"clock"}],"input":[{"role":"user","content":"hi"}],"reasoning":{"summary":"auto","experimental":{"persistent":{"deadline":"24h"}}}}`

	res := env.postResponses(t, clientReqID, body)
	require.Equal(t, 200, res.status, res.body)

	calls, upstreamBodies := env.upstream.snapshot()
	require.Equal(t, 1, calls, "single native persistent request must hit upstream exactly once")
	require.Contains(t, upstreamBodies[0], `"persistent":{"deadline":"24h"}`, "upstream must receive the native persistent object verbatim")
	require.False(t, gjson.Get(upstreamBodies[0], "reasoning.effort").Exists(), "no fixed reasoning.effort may be injected for native persistent")

	wantRequestID := "client:" + clientReqID
	effort, requested, _ := gc320PersistentUsageRow(t, db, wantRequestID)
	require.True(t, effort.Valid, "reasoning_effort must be recorded for native persistent")
	require.Equal(t, "persistent", effort.String)
	require.True(t, requested.Valid, "requested_reasoning_effort must be recorded for native persistent")
	require.Equal(t, "persistent", requested.String)

	user := env.get(t, "/api/v1/usage?page=1&page_size=20")
	require.Equal(t, 200, user.status, user.body)
	userItem, ok := gc320PersistentFindItem(user.body, wantRequestID)
	require.True(t, ok, "user usage API must expose the persisted row: "+user.body)
	require.Equal(t, "persistent", userItem.Get("reasoning_effort").String())
	require.False(t, userItem.Get("upstream_reasoning_effort").Exists(), "user API must not expose admin-only upstream_reasoning_effort")

	admin := env.get(t, "/api/v1/admin/usage?page=1&page_size=20")
	require.Equal(t, 200, admin.status, admin.body)
	adminItem, ok := gc320PersistentFindItem(admin.body, wantRequestID)
	require.True(t, ok, "admin usage API must expose the persisted row: "+admin.body)
	require.Equal(t, "persistent", adminItem.Get("reasoning_effort").String())

	// clock 与输入更新应保真（PER01）：上游逐字保留 tools[].type=clock。
	require.Equal(t, "clock", gjson.Get(upstreamBodies[0], "tools.0.type").String(), "clock tool must be preserved verbatim")
	require.Equal(t, `[{"type":"clock"}]`, gjson.Get(upstreamBodies[0], "tools").Raw, "tools must stay untouched")

	// 计费倍率：cost 列有值且未因 persistent 产生额外倍率/估算；service_tier 保持空。
	actualCost, rateMultiplier, serviceTier := gc320PersistentBillingRow(t, db, wantRequestID)
	require.InDelta(t, 1.0, rateMultiplier, 1e-9, "rate_multiplier must remain group default 1")
	require.InDelta(t, 0.016, actualCost, 1e-12, "token billing must keep 1000/200 token cost 0.016")
	require.False(t, serviceTier.Valid, "persistent must not change service_tier")
}

// TestGC320PersistentUsageHTTPPostgresControlCases 补齐 B1 的闭环正控与续期/保真：
// 固定 medium、无 effort、thinking.type=disabled、顶层 persistent + input
// configuration_update 固定 effort 覆盖、input configuration_update 纯续期、
// configuration_update none。期望值复用 #2483 探针实测结果。
func TestGC320PersistentUsageHTTPPostgresControlCases(t *testing.T) {
	cases := []struct {
		name       string
		body       string
		wantEffort string // "" 表示 usage_logs 两列 NULL 且 API 无 reasoning_effort 键
	}{
		{"fixed_medium",
			`{"model":"gpt-6.3-astra","input":"hi","reasoning":{"effort":"medium"}}`, "medium"},
		{"no_effort",
			`{"model":"gpt-6.3-astra","input":"hi"}`, ""},
		{"thinking_disabled",
			`{"model":"gpt-6.3-astra","input":"hi","thinking":{"type":"disabled"}}`, ""},
		{"persistent_then_fixed_update",
			`{"model":"gpt-6.3-astra","input":[{"role":"user","content":"hi"},{"type":"configuration_update","reasoning":{"effort":"medium"}}],"reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}}`, "medium"},
		{"thinking_enabled",
			`{"model":"gpt-6.3-astra","input":"hi","thinking":{"type":"enabled"}}`, ""},
		{"input_update_persistent_renewal",
			`{"model":"gpt-6.3-astra","input":[{"role":"user","content":"hi"},{"type":"configuration_update","reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}}]}`, "persistent"},
		{"input_update_none",
			`{"model":"gpt-6.3-astra","input":[{"role":"user","content":"hi"},{"type":"configuration_update","reasoning":{"effort":"none"}}]}`, "none"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := gc320PersistentNewIsolatedDB(t, gc320PersistentHTTPDSN(t))
			env := gc320PersistentNewEnv(t, db, "", "", "")

			clientReqID := "gc320-persist-ctl-" + tc.name
			res := env.postResponses(t, clientReqID, tc.body)
			require.Equal(t, 200, res.status, res.body)

			calls, upstreamBodies := env.upstream.snapshot()
			require.Equal(t, 1, calls, "control request must hit upstream exactly once")
			require.JSONEq(t, tc.body, upstreamBodies[0], "upstream must receive the control body verbatim")

			wantRequestID := "client:" + clientReqID
			effort, requested, _ := gc320PersistentUsageRow(t, db, wantRequestID)
			if tc.wantEffort == "" {
				require.False(t, effort.Valid, "reasoning_effort must stay NULL")
				require.False(t, requested.Valid, "requested_reasoning_effort must stay NULL")
			} else {
				require.True(t, effort.Valid, "reasoning_effort must be recorded")
				require.Equal(t, tc.wantEffort, effort.String)
				require.True(t, requested.Valid, "requested_reasoning_effort must be recorded")
				require.Equal(t, tc.wantEffort, requested.String)
			}

			user := env.get(t, "/api/v1/usage?page=1&page_size=20")
			require.Equal(t, 200, user.status, user.body)
			userItem, ok := gc320PersistentFindItem(user.body, wantRequestID)
			require.True(t, ok, "user usage API must expose row: "+user.body)
			admin := env.get(t, "/api/v1/admin/usage?page=1&page_size=20")
			require.Equal(t, 200, admin.status, admin.body)
			adminItem, ok := gc320PersistentFindItem(admin.body, wantRequestID)
			require.True(t, ok, "admin usage API must expose row: "+admin.body)
			if tc.wantEffort == "" {
				require.False(t, userItem.Get("reasoning_effort").Exists(), "user API must omit reasoning_effort for empty signal: "+userItem.Raw)
				require.False(t, adminItem.Get("reasoning_effort").Exists(), "admin API must omit reasoning_effort for empty signal: "+adminItem.Raw)
			} else {
				require.Equal(t, tc.wantEffort, userItem.Get("reasoning_effort").String())
				require.Equal(t, tc.wantEffort, adminItem.Get("reasoning_effort").String())
			}
			require.False(t, userItem.Get("upstream_reasoning_effort").Exists())
			require.False(t, adminItem.Get("upstream_reasoning_effort").Exists(),
				"log labels agree; admin upstream_reasoning_effort must be omitted")

			// 同用量（1000/200）账单一致：persistent / 固定档 / 无 effort 均 0.016，service_tier 为空。
			actualCost, rateMultiplier, serviceTier := gc320PersistentBillingRow(t, db, wantRequestID)
			require.InDelta(t, 1.0, rateMultiplier, 1e-9)
			require.InDelta(t, 0.016, actualCost, 1e-12, "same usage must bill identically (probe value 0.016)")
			require.False(t, serviceTier.Valid, "service_tier must stay unchanged")
		})
	}
}

// TestGC320PersistentUsageHTTPPostgresSSE 锁定 SSE 路径（stream:true）：真实
// Responses handler → 可计数 SSE 受控上游（text/event-stream response.completed）
// → PG 两列 → 用户/管理 API 回读；上游收包原样保真。
func TestGC320PersistentUsageHTTPPostgresSSE(t *testing.T) {
	cases := []struct {
		name       string
		body       string
		wantEffort string
	}{
		{"native_persistent",
			`{"model":"gpt-6.3-astra","stream":true,"tools":[{"type":"clock"}],"input":[{"role":"user","content":"hi"}],"reasoning":{"summary":"auto","experimental":{"persistent":{"deadline":"24h"}}}}`, "persistent"},
		{"codex_disabled",
			`{"model":"gpt-6.3-astra","stream":true,"reasoning":{"effort":"disabled"},"input":"hello"}`, "persistent"},
		{"fixed_medium",
			`{"model":"gpt-6.3-astra","stream":true,"input":"hi","reasoning":{"effort":"medium"}}`, "medium"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := gc320PersistentNewIsolatedDB(t, gc320PersistentHTTPDSN(t))
			env := gc320PersistentNewEnv(t, db, "", "", "")
			env.upstream.useSSE()

			clientReqID := "gc320-persist-sse-" + tc.name
			res := env.postResponses(t, clientReqID, tc.body)
			require.Equal(t, 200, res.status, res.body)
			require.Contains(t, res.body, `"type":"response.completed"`, "SSE client must receive response.completed")
			require.Contains(t, res.body, "event: response.completed")

			calls, upstreamBodies := env.upstream.snapshot()
			require.Equal(t, 1, calls, "SSE request must hit upstream exactly once")
			require.JSONEq(t, tc.body, upstreamBodies[0], "SSE upstream must receive the request body verbatim")

			wantRequestID := "client:" + clientReqID
			effort, requested, _ := gc320PersistentUsageRow(t, db, wantRequestID)
			require.True(t, effort.Valid, "SSE reasoning_effort must be recorded")
			require.Equal(t, tc.wantEffort, effort.String)
			require.True(t, requested.Valid, "SSE requested_reasoning_effort must be recorded")
			require.Equal(t, tc.wantEffort, requested.String)

			user := env.get(t, "/api/v1/usage?page=1&page_size=20")
			require.Equal(t, 200, user.status, user.body)
			userItem, ok := gc320PersistentFindItem(user.body, wantRequestID)
			require.True(t, ok, "user usage API must expose SSE row: "+user.body)
			require.Equal(t, tc.wantEffort, userItem.Get("reasoning_effort").String())
			require.False(t, userItem.Get("upstream_reasoning_effort").Exists())

			admin := env.get(t, "/api/v1/admin/usage?page=1&page_size=20")
			require.Equal(t, 200, admin.status, admin.body)
			adminItem, ok := gc320PersistentFindItem(admin.body, wantRequestID)
			require.True(t, ok, "admin usage API must expose SSE row: "+admin.body)
			require.Equal(t, tc.wantEffort, adminItem.Get("reasoning_effort").String())

			actualCost, rateMultiplier, serviceTier := gc320PersistentBillingRow(t, db, wantRequestID)
			require.InDelta(t, 1.0, rateMultiplier, 1e-9)
			require.InDelta(t, 0.016, actualCost, 1e-12)
			require.False(t, serviceTier.Valid)
		})
	}
}

// TestGC320PersistentUsageHTTPPostgresPolicyDeny 锁定 PER03 策略零收包：
// 组上限 high + deny 时，原生 persistent 请求被 403 拒绝，上游调用次数为 0，
// 且不写 usage_logs。
func TestGC320PersistentUsageHTTPPostgresPolicyDeny(t *testing.T) {
	db := gc320PersistentNewIsolatedDB(t, gc320PersistentHTTPDSN(t))
	env := gc320PersistentNewEnv(t, db, "high", "deny", "")

	const clientReqID = "gc320-persist-deny-1"
	body := `{"model":"gpt-6.3-astra","tools":[{"type":"clock"}],"reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}}`
	res := env.postResponses(t, clientReqID, body)
	require.Equal(t, http.StatusForbidden, res.status, res.body)

	calls, _ := env.upstream.snapshot()
	require.Equal(t, 0, calls, "policy deny must not reach upstream")
	var n int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM usage_logs`).Scan(&n))
	require.Equal(t, 0, n, "denied request must not write usage_logs")
}

// TestGC320PersistentUsageHTTPPostgresCodexDisabled 锁定 PER02 的 Codex disabled
// 记录语义：GPT-6.3 + reasoning.effort="disabled" 时上游仍逐字收到 "disabled"，
// usage_logs 两列记 "persistent"（不回写协议）。
func TestGC320PersistentUsageHTTPPostgresCodexDisabled(t *testing.T) {
	db := gc320PersistentNewIsolatedDB(t, gc320PersistentHTTPDSN(t))
	env := gc320PersistentNewEnv(t, db, "", "", "")

	const clientReqID = "gc320-persist-disabled-1"
	body := `{"model":"gpt-6.3-astra","reasoning":{"effort":"disabled"},"input":"hello"}`
	res := env.postResponses(t, clientReqID, body)
	require.Equal(t, 200, res.status, res.body)

	calls, upstreamBodies := env.upstream.snapshot()
	require.Equal(t, 1, calls)
	require.Equal(t, "disabled", gjson.Get(upstreamBodies[0], "reasoning.effort").String(), "wire value must stay disabled")

	wantRequestID := "client:" + clientReqID
	effort, requested, _ := gc320PersistentUsageRow(t, db, wantRequestID)
	require.Equal(t, "persistent", effort.String)
	require.Equal(t, "persistent", requested.String)

	admin := env.get(t, "/api/v1/admin/usage?page=1&page_size=20")
	require.Equal(t, 200, admin.status, admin.body)
	adminItem, ok := gc320PersistentFindItem(admin.body, wantRequestID)
	require.True(t, ok, admin.body)
	require.Equal(t, "persistent", adminItem.Get("reasoning_effort").String())
	// 记录语义两列同为 persistent，因此 adminUpstreamReasoningEffort 不输出
	// upstream_reasoning_effort（仅在记录值不同时输出）；真实线值 "disabled"
	// 已在上面由受控上游收包体逐字证明。
	require.False(t, adminItem.Get("upstream_reasoning_effort").Exists(),
		"log labels agree (both persistent); wire-level disabled stays out of usage API")
}

// TestGC320PersistentUsageHTTPPostgresDowngrade 锁定 PER03/PER04 降档语义：
// 组上限 high、over_limit=downgrade 时，上游收到改写后的 reasoning.effort=high，
// 普通用户 API 只见 requested（persistent），管理员额外见 upstream_reasoning_effort。
func TestGC320PersistentUsageHTTPPostgresDowngrade(t *testing.T) {
	db := gc320PersistentNewIsolatedDB(t, gc320PersistentHTTPDSN(t))
	env := gc320PersistentNewEnv(t, db, "high", "downgrade", "")

	const clientReqID = "gc320-persist-downgrade-1"
	body := `{"model":"gpt-6.3-astra","tools":[{"type":"clock"}],"reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}}`
	res := env.postResponses(t, clientReqID, body)
	require.Equal(t, 200, res.status, res.body)

	calls, upstreamBodies := env.upstream.snapshot()
	require.Equal(t, 1, calls)
	require.Equal(t, "high", gjson.Get(upstreamBodies[0], "reasoning.effort").String())
	require.False(t, gjson.Get(upstreamBodies[0], "reasoning.experimental.persistent").Exists(), "downgrade removes the persistent object")

	wantRequestID := "client:" + clientReqID
	effort, requested, _ := gc320PersistentUsageRow(t, db, wantRequestID)
	require.Equal(t, "high", effort.String, "forwarded effort after downgrade")
	require.Equal(t, "persistent", requested.String, "client-requested effort before downgrade")

	user := env.get(t, "/api/v1/usage?page=1&page_size=20")
	require.Equal(t, 200, user.status, user.body)
	userItem, ok := gc320PersistentFindItem(user.body, wantRequestID)
	require.True(t, ok, user.body)
	require.Equal(t, "persistent", userItem.Get("reasoning_effort").String(), "user only sees requested effort")
	require.False(t, userItem.Get("upstream_reasoning_effort").Exists())

	admin := env.get(t, "/api/v1/admin/usage?page=1&page_size=20")
	require.Equal(t, 200, admin.status, admin.body)
	adminItem, ok := gc320PersistentFindItem(admin.body, wantRequestID)
	require.True(t, ok, admin.body)
	require.Equal(t, "persistent", adminItem.Get("reasoning_effort").String())
	require.Equal(t, "high", adminItem.Get("upstream_reasoning_effort").String())
}

// 让 usagestats 导入被使用（过滤器类型与 admin 列表一致），同时挡住误删。
var _ = usagestats.UsageLogFilters{}

var _ = json.Marshal

// TestGC320PersistentUsageWSFrames 锁定 WS（Responses WebSocket v2 passthrough）
// 逐帧 usage 记录语义：原生 persistent 帧记 persistent、随后固定 medium 帧记
// medium，两帧互不串值；别名首帧 persistent、次帧无 reasoning 记 NULL；Codex
// disabled 帧记 persistent。复用既有 runOpenAIResponsesWebSocketUsageLogCase。
func TestGC320PersistentUsageWSFrames(t *testing.T) {
	ptr := func(s *string) string {
		if s == nil {
			return "<nil>"
		}
		return *s
	}
	t.Run("native_persistent_then_fixed", func(t *testing.T) {
		got := runOpenAIResponsesWebSocketUsageLogCase(t, openAIResponsesWSUsageLogCase{
			firstPayload:  `{"type":"response.create","model":"gpt-6.3-astra","stream":false,"reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}}`,
			secondPayload: `{"type":"response.create","model":"gpt-6.3-astra","stream":false,"reasoning":{"effort":"medium"}}`,
		})
		require.Len(t, got.logs, 2)
		require.Len(t, got.upstreamPayloads, 2)
		require.Equal(t, `{"type":"response.create","model":"gpt-6.3-astra","stream":false,"reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}}`, string(got.upstreamPayloads[0]))
		require.Equal(t, `{"type":"response.create","model":"gpt-6.3-astra","stream":false,"reasoning":{"effort":"medium"}}`, string(got.upstreamPayloads[1]))
		require.NotNil(t, got.logs[0].ReasoningEffort)
		require.Equal(t, "persistent", ptr(got.logs[0].ReasoningEffort))
		require.NotNil(t, got.logs[0].RequestedReasoningEffort)
		require.Equal(t, "persistent", ptr(got.logs[0].RequestedReasoningEffort))
		require.NotNil(t, got.logs[1].ReasoningEffort)
		require.Equal(t, "medium", ptr(got.logs[1].ReasoningEffort))
		require.NotNil(t, got.logs[1].RequestedReasoningEffort)
		require.Equal(t, "medium", ptr(got.logs[1].RequestedReasoningEffort))
		require.Equal(t, "gpt-6.3-astra", got.logs[0].Model)
		require.Equal(t, "gpt-6.3-astra", got.logs[1].Model)
	})
	t.Run("alias_persistent_then_inherit_no_reasoning", func(t *testing.T) {
		got := runOpenAIResponsesWebSocketUsageLogCase(t, openAIResponsesWSUsageLogCase{
			firstPayload:        `{"type":"response.create","model":"astra-alias","stream":false,"reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}}`,
			secondPayload:       `{"type":"response.create","stream":false}`,
			channelMapping:      map[string]string{"astra-alias": "gpt-6.3-astra"},
			accountModelMapping: map[string]any{"gpt-6.3-astra": "gpt-6.3-astra"},
		})
		require.Len(t, got.logs, 2)
		require.Len(t, got.upstreamPayloads, 2)
		require.Contains(t, string(got.upstreamPayloads[0]), `"experimental":{"persistent":{"deadline":"24h"}}`)
		require.Contains(t, string(got.upstreamPayloads[1]), `"model":"gpt-6.3-astra"`)
		require.False(t, gjson.GetBytes(got.upstreamPayloads[1], "reasoning").Exists(), "second WS frame carries no reasoning")
		require.Equal(t, "persistent", ptr(got.logs[0].ReasoningEffort))
		require.Equal(t, "persistent", ptr(got.logs[0].RequestedReasoningEffort))
		require.Equal(t, "astra-alias", got.logs[0].Model)
		require.Nil(t, got.logs[1].ReasoningEffort, "second frame must not inherit the first frame's persistent value")
		require.Nil(t, got.logs[1].RequestedReasoningEffort)
		require.Equal(t, "astra-alias", got.logs[1].Model)
	})
	t.Run("codex_disabled", func(t *testing.T) {
		got := runOpenAIResponsesWebSocketUsageLogCase(t, openAIResponsesWSUsageLogCase{
			firstPayload: `{"type":"response.create","model":"gpt-6.3-astra","stream":false,"reasoning":{"effort":"disabled"}}`,
		})
		require.Len(t, got.logs, 1)
		require.Equal(t, "persistent", ptr(got.logs[0].ReasoningEffort))
		require.Equal(t, "persistent", ptr(got.logs[0].RequestedReasoningEffort))
	})
}
