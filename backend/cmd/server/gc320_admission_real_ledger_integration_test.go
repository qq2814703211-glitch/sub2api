//go:build integration

package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/pkg/geminicli"
	"github.com/Wei-Shaw/sub2api/internal/pkg/httpclient"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	_ "github.com/lib/pq"
	redisclient "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	tcredis "github.com/testcontainers/testcontainers-go/modules/redis"
)

const (
	gc320PostgresImage = "postgres:18.1-alpine3.23"
	gc320RedisImage    = "redis:8.4-alpine"
	gc320Model         = "gpt-4o-mini"
	gc320UnpricedModel = "gc320-unpriced-sku"
	gc320FreeModel     = "gc320-free-sku"
)

// gc320IsolatedServices boots a disposable PostgreSQL + Redis pair for the
// GC320 admission slice. Explicit SUB2API_GC320_TEST_POSTGRES_DSN /
// SUB2API_GC320_TEST_REDIS_ADDR overrides the Testcontainers path.
func gc320IsolatedServices(t *testing.T, ctx context.Context) (dsn, redisAddr string) {
	t.Helper()
	if dsnEnv, addrEnv := strings.TrimSpace(os.Getenv("SUB2API_GC320_TEST_POSTGRES_DSN")),
		strings.TrimSpace(os.Getenv("SUB2API_GC320_TEST_REDIS_ADDR")); dsnEnv != "" || addrEnv != "" {
		require.NotEmpty(t, dsnEnv, "SUB2API_GC320_TEST_POSTGRES_DSN required with redis addr")
		require.NotEmpty(t, addrEnv, "SUB2API_GC320_TEST_REDIS_ADDR required with postgres dsn")
		return dsnEnv, addrEnv
	}
	pgContainer, err := tcpostgres.Run(ctx, gc320PostgresImage,
		tcpostgres.WithDatabase("gc320_admit_pos"),
		tcpostgres.WithUsername("postgres"),
		tcpostgres.WithPassword("postgres"),
		tcpostgres.BasicWaitStrategies(),
	)
	require.NoError(t, err, "start isolated postgres")
	t.Cleanup(func() { _ = pgContainer.Terminate(context.Background()) })
	dsn, err = pgContainer.ConnectionString(ctx, "sslmode=disable", "TimeZone=UTC")
	require.NoError(t, err)

	redisContainer, err := tcredis.Run(ctx, gc320RedisImage)
	require.NoError(t, err, "start isolated redis")
	t.Cleanup(func() { _ = redisContainer.Terminate(context.Background()) })
	rHost, err := redisContainer.Host(ctx)
	require.NoError(t, err)
	rPort, err := redisContainer.MappedPort(ctx, "6379/tcp")
	require.NoError(t, err)
	return dsn, fmt.Sprintf("%s:%d", rHost, rPort.Int())
}

func gc320DumpRedisKeys(t *testing.T, ctx context.Context, rdb *redisclient.Client, pattern string) map[string]string {
	t.Helper()
	var cursor uint64
	keys := make([]string, 0, 16)
	for {
		batch, next, err := rdb.Scan(ctx, cursor, pattern, 200).Result()
		require.NoError(t, err)
		keys = append(keys, batch...)
		cursor = next
		if cursor == 0 {
			break
		}
	}
	sort.Strings(keys)
	out := make(map[string]string, len(keys))
	for _, k := range keys {
		typ, err := rdb.Type(ctx, k).Result()
		if err != nil {
			out[k] = "type-error: " + err.Error()
			continue
		}
		switch typ {
		case "hash":
			m, err := rdb.HGetAll(ctx, k).Result()
			if err != nil {
				out[k] = "hgetall-error: " + err.Error()
				continue
			}
			b, _ := json.Marshal(m)
			out[k] = "hash " + string(b)
		case "zset":
			zs, err := rdb.ZRangeWithScores(ctx, k, 0, -1).Result()
			if err != nil {
				out[k] = "zrange-error: " + err.Error()
				continue
			}
			parts := make([]string, 0, len(zs))
			for _, z := range zs {
				parts = append(parts, fmt.Sprintf("%v=%v", z.Member, z.Score))
			}
			out[k] = "zset [" + strings.Join(parts, ",") + "]"
		case "string":
			v, err := rdb.Get(ctx, k).Result()
			if err != nil {
				out[k] = "get-error: " + err.Error()
				continue
			}
			out[k] = "string " + v
		default:
			out[k] = typ
		}
	}
	return out
}

type gc320HTTPResult struct {
	code int
	body string
	err  error
}

// gc320Harness is one disposable, fully real stack: migrated PostgreSQL, Redis,
// the production Gin router from initializeApplication, and a counting upstream.
type gc320Harness struct {
	t    *testing.T
	ctx  context.Context
	db   *sql.DB
	rdb  *redisclient.Client
	app  *Application
	base string

	userID, groupID, apiKeyID, accountID int64
	apiKeySecret                         string
	upstreamURL                          string

	calls         *atomic.Int64
	mu            *sync.Mutex
	seen          []string
	blockFirst    bool
	arrived       chan struct{}
	release       chan struct{}
	releaseOnce   *sync.Once
	wakeFirstOnce *sync.Once
}

type gc320HarnessOptions struct {
	groupModelPricing  string
	blockFirstUpstream bool
	batchImageEnabled  bool
	imageStorageURL    string
	imageProvider      http.Handler
}

func newGC320Harness(t *testing.T, opts gc320HarnessOptions) *gc320Harness {
	t.Helper()
	ctx := t.Context()
	h := &gc320Harness{t: t, ctx: ctx, calls: &atomic.Int64{}, mu: &sync.Mutex{},
		arrived: make(chan struct{}), release: make(chan struct{}),
		releaseOnce: &sync.Once{}, wakeFirstOnce: &sync.Once{}, blockFirst: opts.blockFirstUpstream}

	dsn, redisAddr := gc320IsolatedServices(t, ctx)
	parsed, err := url.Parse(dsn)
	require.NoError(t, err)
	dbName := strings.TrimPrefix(parsed.Path, "/")

	h.db, err = sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.db.Close() })
	require.NoError(t, h.db.PingContext(ctx))
	require.NoError(t, repository.ApplyMigrations(ctx, h.db))

	// --- seed: user + group + api key (quota 100 USD) + account pointing at the
	// controlled counting upstream ------------------------------------------------
	const email = "gc320-admit@example.invalid"
	h.apiKeySecret = "sk-gc320-admission-fixture-0001"
	require.NoError(t, h.db.QueryRowContext(ctx,
		`INSERT INTO users (email,password_hash,balance) VALUES ($1,'fixture',10) RETURNING id`, email).Scan(&h.userID))
	if opts.groupModelPricing != "" {
		require.NoError(t, h.db.QueryRowContext(ctx,
			`INSERT INTO groups (name,platform,model_pricing) VALUES ('gc320-admit-group','openai',$1::jsonb) RETURNING id`,
			opts.groupModelPricing).Scan(&h.groupID))
	} else {
		require.NoError(t, h.db.QueryRowContext(ctx,
			`INSERT INTO groups (name,platform) VALUES ('gc320-admit-group','openai') RETURNING id`).Scan(&h.groupID))
	}
	_, err = h.db.ExecContext(ctx, `INSERT INTO user_allowed_groups (user_id,group_id) VALUES ($1,$2)`, h.userID, h.groupID)
	require.NoError(t, err)
	require.NoError(t, h.db.QueryRowContext(ctx,
		`INSERT INTO api_keys (user_id,group_id,key,name,quota,quota_used) VALUES ($1,$2,$3,'gc320-admit-key',100,0) RETURNING id`,
		h.userID, h.groupID, h.apiKeySecret).Scan(&h.apiKeyID))

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := h.calls.Add(1)
		h.mu.Lock()
		h.seen = append(h.seen, fmt.Sprintf("%s %s", r.Method, r.URL.Path))
		h.mu.Unlock()
		if n == 1 && h.blockFirst {
			h.wakeFirstOnce.Do(func() { close(h.arrived) })
			select {
			case <-h.release:
			case <-time.After(8 * time.Second):
			}
		}
		if opts.imageProvider != nil {
			opts.imageProvider.ServeHTTP(w, r)
			return
		}
		var payload struct {
			Model string `json:"model"`
		}
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		_ = json.Unmarshal(raw, &payload)
		echoModel := payload.Model
		if echoModel == "" {
			echoModel = gc320Model
		}
		w.Header().Set("X-Request-Id", "gc320-upstream-1")
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"id":"chatcmpl-gc320","object":"chat.completion","model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100}}`, echoModel)
	}))
	t.Cleanup(upstream.Close)
	h.upstreamURL = upstream.URL

	require.NoError(t, h.db.QueryRowContext(ctx,
		`INSERT INTO accounts (name,platform,type,credentials,extra) VALUES
		 ('gc320-admit-account','openai','apikey',jsonb_build_object('base_url',$1::text,'api_key','fixture-upstream'),'{"openai_responses_supported":false}') RETURNING id`,
		h.upstreamURL).Scan(&h.accountID))
	_, err = h.db.ExecContext(ctx, `INSERT INTO account_groups (account_id,group_id) VALUES ($1,$2)`, h.accountID, h.groupID)
	require.NoError(t, err)

	// --- production configuration + real router ----------------------------------
	stateDir := t.TempDir()
	configPath := filepath.Join(stateDir, "gc320-admit-config.yaml")
	require.NoError(t, os.WriteFile(configPath, []byte("pricing:\n  remote_url: \"\"\n  hash_url: \"\"\n"), 0600))
	fallback, err := filepath.Abs("../../resources/model-pricing/model_prices_and_context_window.json")
	require.NoError(t, err)
	pricing, err := os.ReadFile(fallback)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(stateDir, "model_pricing.json"), pricing, 0600))

	rHost, rPort, err := net.SplitHostPort(redisAddr)
	require.NoError(t, err)
	password, _ := parsed.User.Password()
	if opts.imageStorageURL != "" {
		t.Setenv("IMAGE_STORAGE_ENABLED", "true")
		t.Setenv("IMAGE_STORAGE_ENDPOINT", opts.imageStorageURL)
		t.Setenv("IMAGE_STORAGE_REGION", "us-east-1")
		t.Setenv("IMAGE_STORAGE_BUCKET", "gc320")
		t.Setenv("IMAGE_STORAGE_ACCESS_KEY_ID", "fixture")
		t.Setenv("IMAGE_STORAGE_SECRET_ACCESS_KEY", "fixture")
		t.Setenv("IMAGE_STORAGE_FORCE_PATH_STYLE", "true")
		t.Setenv("IMAGE_STORAGE_PUBLIC_BASE_URL", opts.imageStorageURL+"/gc320")
	}
	for key, value := range map[string]string{
		"CONFIG_FILE": configPath, "DATA_DIR": stateDir, "BACKGROUND_JOBS_ENABLED": "false",
		"RUN_MODE": "standard", "SERVER_HOST": "127.0.0.1", "SERVER_PORT": "0",
		"DATABASE_HOST": parsed.Hostname(), "DATABASE_PORT": parsed.Port(), "DATABASE_USER": parsed.User.Username(),
		"DATABASE_PASSWORD": password, "DATABASE_DBNAME": dbName, "DATABASE_SSLMODE": "disable",
		"REDIS_HOST": rHost, "REDIS_PORT": rPort, "REDIS_PASSWORD": "", "REDIS_DB": "0",
		"JWT_SECRET": strings.Repeat("a", 48), "TZ": "UTC", "LOG_OUTPUT_FILE": "false",
		"SECURITY_URL_ALLOWLIST_ENABLED": "false", "SECURITY_URL_ALLOWLIST_ALLOW_INSECURE_HTTP": "true",
		"PRICING_DATA_DIR": stateDir, "PRICING_FALLBACK_FILE": fallback,
		"BATCH_IMAGE_ENABLED": fmt.Sprintf("%t", opts.batchImageEnabled),
	} {
		t.Setenv(key, value)
	}

	h.rdb = redisclient.NewClient(&redisclient.Options{Addr: redisAddr})
	t.Cleanup(func() { _ = h.rdb.Close() })
	// A published container port can accept and close the first connection
	// before Redis is ready. Require a real PONG before wiring the server.
	require.Eventually(t, func() bool {
		pong, err := h.rdb.Ping(ctx).Result()
		return err == nil && pong == "PONG"
	}, 8*time.Second, 100*time.Millisecond)

	h.app, err = initializeApplication(handler.BuildInfo{Version: "gc320-admit-integration", BuildType: "source"})
	require.NoError(t, err)
	t.Cleanup(h.app.Cleanup)
	t.Cleanup(func() {
		// Rejections flush to the database on the Ops workers' batch timer.
		require.Eventually(t, func() bool {
			return handler.OpsErrorLogProcessedTotal() >= handler.OpsErrorLogEnqueuedTotal()
		}, 3*time.Second, 20*time.Millisecond)
	})

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = h.app.Server.Serve(listener) }()
	t.Cleanup(func() { _ = h.app.Server.Close() })
	h.base = "http://" + listener.Addr().String()
	return h
}

func (h *gc320Harness) do(method, path string, body string) gc320HTTPResult {
	h.t.Helper()
	return h.doWithKey(method, path, body, h.apiKeySecret)
}

func (h *gc320Harness) doWithKey(method, path, body, key string) gc320HTTPResult {
	h.t.Helper()
	var reader io.Reader
	if body != "" {
		reader = bytes.NewBufferString(body)
	}
	req, err := http.NewRequestWithContext(h.ctx, method, h.base+path, reader)
	if err != nil {
		return gc320HTTPResult{err: err}
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return gc320HTTPResult{err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return gc320HTTPResult{code: resp.StatusCode, body: string(out), err: err}
}

func (h *gc320Harness) startChat(model string) <-chan gc320HTTPResult {
	done := make(chan gc320HTTPResult, 1)
	go func() {
		body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"gc320 admission slice"}]}`, model)
		done <- h.do(http.MethodPost, "/v1/chat/completions", body)
	}()
	return done
}

func (h *gc320Harness) chat(model string) gc320HTTPResult {
	h.t.Helper()
	res := <-h.startChat(model)
	require.NoError(h.t, res.err)
	return res
}

type gc320LedgerSnapshot struct {
	wallet    float64
	quotaUsed float64
	usageRows int
}

func (h *gc320Harness) ledgerSnapshot() gc320LedgerSnapshot {
	h.t.Helper()
	var s gc320LedgerSnapshot
	require.NoError(h.t, h.db.QueryRowContext(h.ctx, `SELECT balance FROM users WHERE id=$1`, h.userID).Scan(&s.wallet))
	require.NoError(h.t, h.db.QueryRowContext(h.ctx, `SELECT quota_used FROM api_keys WHERE id=$1`, h.apiKeyID).Scan(&s.quotaUsed))
	require.NoError(h.t, h.db.QueryRowContext(h.ctx, `SELECT COUNT(*) FROM usage_logs WHERE user_id=$1`, h.userID).Scan(&s.usageRows))
	return s
}

func (h *gc320Harness) reservations() map[string]string {
	return gc320DumpRedisKeys(h.t, h.ctx, h.rdb, "billing:inflight*")
}

// TestGC320AdmissionPositiveControlRealLedger is the minimal real-ledger
// positive control: production Gin router (initializeApplication) + isolated
// PostgreSQL (migrated) + isolated Redis + a counting upstream. It asserts the
// full purchasable path end to end: HTTP 200, exactly one upstream call, an
// in-flight reservation observed while the upstream was still open, the wallet
// debit, the API key quota consumption, the usage_logs row and the settlement
// readback.
func TestGC320AdmissionPositiveControlRealLedger(t *testing.T) {
	h := newGC320Harness(t, gc320HarnessOptions{blockFirstUpstream: true})
	before := h.ledgerSnapshot()

	done := h.startChat(gc320Model)
	select {
	case <-h.arrived:
	case res := <-done:
		t.Fatalf("upstream was never reached before the request finished: code=%d body=%s err=%v", res.code, res.body, res.err)
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for the upstream to receive the request")
	}

	reservedKeys := h.reservations()
	t.Logf("RESERVATION during in-flight (%d keys): %s", len(reservedKeys), mustJSON(reservedKeys))
	require.NotEmpty(t, reservedKeys, "an in-flight reservation must exist in Redis while the upstream call is open")

	h.releaseOnce.Do(func() { close(h.release) })
	res := <-done
	t.Logf("HTTP response: status=%d body=%s", res.code, res.body)
	require.NoError(t, res.err)
	require.Equal(t, http.StatusOK, res.code, "positive control must be sold: %s", res.body)
	require.Equal(t, int64(1), h.calls.Load(), "upstream must be called exactly once")
	h.mu.Lock()
	t.Logf("UPSTREAM calls=%d seen=%v", h.calls.Load(), h.seen)
	h.mu.Unlock()

	var after gc320LedgerSnapshot
	var reqID, model string
	var inTok, outTok int
	var totalCost, actualCost float64
	require.Eventually(t, func() bool {
		after = h.ledgerSnapshot()
		return after.wallet < before.wallet && after.quotaUsed > before.quotaUsed && after.usageRows == before.usageRows+1
	}, 15*time.Second, 100*time.Millisecond, "settlement must debit wallet, consume key quota and write usage_logs")
	require.NoError(t, h.db.QueryRowContext(h.ctx,
		`SELECT COALESCE(request_id,''), model, input_tokens, output_tokens, total_cost::float8, actual_cost::float8
		 FROM usage_logs WHERE user_id=$1 ORDER BY id DESC LIMIT 1`, h.userID).
		Scan(&reqID, &model, &inTok, &outTok, &totalCost, &actualCost))
	afterReservations := h.reservations()

	t.Logf("LEDGER wallet.balance %.6f -> %.6f (delta %.10f)", before.wallet, after.wallet, before.wallet-after.wallet)
	t.Logf("LEDGER api_keys.quota_used %.6f -> %.6f (delta %.10f)", before.quotaUsed, after.quotaUsed, after.quotaUsed-before.quotaUsed)
	t.Logf("LEDGER usage_logs rows %d -> %d; request_id=%s model=%s input_tokens=%d output_tokens=%d total_cost=%.10f actual_cost=%.10f",
		before.usageRows, after.usageRows, reqID, model, inTok, outTok, totalCost, actualCost)
	t.Logf("RESERVATION after completion (%d keys): %s", len(afterReservations), mustJSON(afterReservations))

	require.Equal(t, gc320Model, model)
	require.Equal(t, 1000, inTok)
	require.Equal(t, 100, outTok)
	require.Greater(t, actualCost, 0.0, "settlement must charge a positive amount for a priced model")
	require.InDelta(t, actualCost, before.wallet-after.wallet, 1e-6, "wallet debit must equal the settled actual_cost")
	require.InDelta(t, actualCost, after.quotaUsed-before.quotaUsed, 1e-6, "key quota consumption must equal the settled actual_cost")
	require.Empty(t, afterReservations, "reservation must be released after settlement")
}

// TestGC320AdmissionUnpricedModelRejected503: a model with no price anywhere
// must be rejected with 503 model_price_unavailable before any reservation,
// upstream call, wallet/quota move or usage_logs row.
func TestGC320AdmissionUnpricedModelRejected503(t *testing.T) {
	h := newGC320Harness(t, gc320HarnessOptions{})
	before := h.ledgerSnapshot()

	res := h.chat(gc320UnpricedModel)
	t.Logf("HTTP response: status=%d body=%s", res.code, res.body)
	require.NoError(t, res.err)
	require.Equal(t, http.StatusServiceUnavailable, res.code)
	require.Contains(t, res.body, "model_price_unavailable")
	require.Equal(t, int64(0), h.calls.Load(), "no upstream call may happen for an unpriced model")
	require.Empty(t, h.reservations(), "no reservation may exist for an unpriced model")

	// Give any stray async path a moment, then confirm nothing moved.
	time.Sleep(500 * time.Millisecond)
	after := h.ledgerSnapshot()
	t.Logf("LEDGER unchanged: wallet %.6f -> %.6f; quota_used %.6f -> %.6f; usage_logs %d -> %d; upstream calls=%d; reservation keys=%d",
		before.wallet, after.wallet, before.quotaUsed, after.quotaUsed, before.usageRows, after.usageRows, h.calls.Load(), len(h.reservations()))
	require.InDelta(t, before.wallet, after.wallet, 1e-9)
	require.InDelta(t, before.quotaUsed, after.quotaUsed, 1e-9)
	require.Equal(t, before.usageRows, after.usageRows)
}

// TestGC320AdmissionExplicitZeroPerRequestFree: a group per-request card that
// explicitly prices the model at 0 is a valid free SKU: admission accepts it,
// the request goes upstream once, settlement charges 0 and leaves wallet and
// quota untouched.
func TestGC320AdmissionExplicitZeroPerRequestFree(t *testing.T) {
	const card = `[{"platform":"openai","models":["gc320-free-sku"],"billing_mode":"per_request","per_request_price":0}]`
	h := newGC320Harness(t, gc320HarnessOptions{groupModelPricing: card})
	before := h.ledgerSnapshot()

	res := h.chat(gc320FreeModel)
	t.Logf("HTTP response: status=%d body=%s", res.code, res.body)
	require.NoError(t, res.err)
	require.Equal(t, http.StatusOK, res.code, "explicit 0 per-request card must be sold as free: %s", res.body)
	require.Equal(t, int64(1), h.calls.Load(), "free SKU must still reach the upstream exactly once")

	var after gc320LedgerSnapshot
	var usageRows int
	require.Eventually(t, func() bool {
		after = h.ledgerSnapshot()
		_ = h.db.QueryRowContext(h.ctx, `SELECT COUNT(*) FROM usage_logs WHERE user_id=$1`, h.userID).Scan(&usageRows)
		return after.usageRows == before.usageRows+1
	}, 10*time.Second, 100*time.Millisecond, "a settled free request still records a usage_logs row")

	var model string
	var totalCost, actualCost float64
	require.NoError(t, h.db.QueryRowContext(h.ctx,
		`SELECT model, total_cost::float8, actual_cost::float8 FROM usage_logs WHERE user_id=$1 ORDER BY id DESC LIMIT 1`, h.userID).
		Scan(&model, &totalCost, &actualCost))
	t.Logf("LEDGER wallet %.6f -> %.6f; quota_used %.6f -> %.6f; usage_logs %d -> %d; model=%s total_cost=%.10f actual_cost=%.10f",
		before.wallet, after.wallet, before.quotaUsed, after.quotaUsed, before.usageRows, after.usageRows, model, totalCost, actualCost)
	require.Equal(t, gc320FreeModel, model)
	require.InDelta(t, 0.0, actualCost, 1e-9, "explicit 0 card must settle at zero")
	require.InDelta(t, before.wallet, after.wallet, 1e-9, "free SKU must not debit the wallet")
	require.InDelta(t, before.quotaUsed, after.quotaUsed, 1e-9, "free SKU must not consume key quota")
	require.Empty(t, h.reservations(), "reservation must be released after settlement")
}

func TestGC320SelectedAccountTextAdmission(t *testing.T) {
	const publicModel = "gc320-selected-alias"
	const zeroModel = "gc320-selected-zero"
	t.Run("OpenAI_selected_group_zero", func(t *testing.T) {
		card := fmt.Sprintf(`[{"platform":"openai","models":[%q],"billing_mode":"per_request","per_request_price":0}]`, zeroModel)
		h := newGC320Harness(t, gc320HarnessOptions{groupModelPricing: card})
		_, err := h.db.ExecContext(h.ctx, `UPDATE accounts SET credentials = credentials || jsonb_build_object(
			'model_mapping', jsonb_build_object($2::text,$3::text)) WHERE id=$1`, h.accountID, publicModel, zeroModel)
		require.NoError(t, err)
		before := h.ledgerSnapshot()
		res := h.chat(publicModel)
		t.Logf("OpenAI selected mapping %s -> %s status=%d body=%s upstream=%d", publicModel, zeroModel, res.code, res.body, h.calls.Load())
		require.Equal(t, http.StatusOK, res.code, res.body)
		require.Equal(t, int64(1), h.calls.Load())
		require.Eventually(t, func() bool {
			after := h.ledgerSnapshot()
			return after.usageRows == before.usageRows+1 && after.wallet == before.wallet && after.quotaUsed == before.quotaUsed
		}, 5*time.Second, 30*time.Millisecond)
		require.Empty(t, h.reservations())
	})
	t.Run("generic_missing_before_estimate", func(t *testing.T) {
		t.Setenv("BILLING_INFLIGHT_RESERVATION_FAIL_CLOSED_ON_UNPRICED", "true")
		h := newGC320Harness(t, gc320HarnessOptions{})
		_, err := h.db.ExecContext(h.ctx, `UPDATE groups SET platform='anthropic' WHERE id=$1`, h.groupID)
		require.NoError(t, err)
		_, err = h.db.ExecContext(h.ctx, `UPDATE accounts SET platform='anthropic', credentials = credentials || jsonb_build_object(
			'model_mapping', jsonb_build_object($2::text,$2::text)) WHERE id=$1`, h.accountID, publicModel)
		require.NoError(t, err)
		before := h.ledgerSnapshot()
		res := h.do(http.MethodPost, "/v1/messages", fmt.Sprintf(`{"model":%q,"max_tokens":10,"messages":[{"role":"user","content":"test"}]}`, publicModel))
		t.Logf("generic unpriced status=%d body=%s upstream=%d", res.code, res.body, h.calls.Load())
		require.NoError(t, res.err)
		require.Equal(t, http.StatusServiceUnavailable, res.code, res.body)
		require.Contains(t, res.body, service.PriceCheckUnavailableCode)
		require.Zero(t, h.calls.Load())
		require.Empty(t, h.reservations())
		require.Equal(t, before, h.ledgerSnapshot())
		models := h.do(http.MethodGet, "/v1/models", "")
		require.NoError(t, models.err)
		require.Equal(t, http.StatusOK, models.code)
		require.Zero(t, h.calls.Load())
	})
	t.Run("OpenAI_switch_to_unpriced_group", func(t *testing.T) {
		var requests []string
		var upstreamMu sync.Mutex
		card := fmt.Sprintf(`[{"platform":"openai","models":[%q],"billing_mode":"per_request","per_request_price":0.01}]`, gc320Model)
		h := newGC320Harness(t, gc320HarnessOptions{groupModelPricing: card, imageProvider: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			upstreamMu.Lock()
			requests = append(requests, r.Header.Get("Authorization"))
			upstreamMu.Unlock()
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"type":"server_error","message":"fixture primary unavailable"}}`)
		})})
		var fallbackGroupID, fallbackAccountID int64
		require.NoError(t, h.db.QueryRowContext(h.ctx, `INSERT INTO groups (name,platform) VALUES ('gc320-fallback','openai') RETURNING id`).Scan(&fallbackGroupID))
		_, err := h.db.ExecContext(h.ctx, `INSERT INTO user_allowed_groups (user_id,group_id) VALUES ($1,$2)`, h.userID, fallbackGroupID)
		require.NoError(t, err)
		_, err = h.db.ExecContext(h.ctx, `INSERT INTO api_key_group_routes (api_key_id,group_id,position) VALUES ($1,$2,1),($1,$3,2)`, h.apiKeyID, h.groupID, fallbackGroupID)
		require.NoError(t, err)
		require.NoError(t, h.db.QueryRowContext(h.ctx, `INSERT INTO accounts (name,platform,type,credentials,extra)
			VALUES ('gc320-fallback','openai','apikey',jsonb_build_object('base_url',$1::text,'api_key','fixture-fallback',
			'model_mapping',jsonb_build_object($2::text,$3::text)),'{"openai_responses_supported":false}') RETURNING id`,
			h.upstreamURL, publicModel, gc320UnpricedModel).Scan(&fallbackAccountID))
		_, err = h.db.ExecContext(h.ctx, `INSERT INTO account_groups (account_id,group_id) VALUES ($1,$2)`, fallbackAccountID, fallbackGroupID)
		require.NoError(t, err)
		_, err = h.db.ExecContext(h.ctx, `UPDATE accounts SET credentials = credentials || jsonb_build_object(
			'model_mapping', jsonb_build_object($2::text,$3::text)) WHERE id=$1`, h.accountID, publicModel, gc320Model)
		require.NoError(t, err)

		before := h.ledgerSnapshot()
		res := h.chat(publicModel)
		upstreamMu.Lock()
		seen := append([]string(nil), requests...)
		upstreamMu.Unlock()
		t.Logf("OpenAI selected group failover status=%d body=%s primary=%d fallback=%d upstream_attempts=%d", res.code, res.body, h.groupID, fallbackGroupID, len(seen))
		require.Equal(t, http.StatusServiceUnavailable, res.code, res.body)
		require.Contains(t, res.body, service.PriceCheckUnavailableCode)
		require.Equal(t, []string{"Bearer fixture-upstream"}, seen)
		require.Empty(t, h.reservations())
		require.Equal(t, before, h.ledgerSnapshot())
	})
}

// TestGC320CompletedImageTaskQueryNotGated: reading an already completed async
// image task must keep working (200 + stored result) for its owner and must not
// run price admission or call any upstream, while submitting a new task for an
// unpriced model is rejected with 503 before a task record exists.
func TestGC320CompletedImageTaskQueryNotGated(t *testing.T) {
	h := newGC320Harness(t, gc320HarnessOptions{})
	before := h.ledgerSnapshot()

	now := time.Now().Unix()
	record := map[string]any{
		"id":           "gc320-task-completed-1",
		"user_id":      h.userID,
		"api_key_id":   h.apiKeyID,
		"status":       "completed",
		"http_status":  200,
		"result":       map[string]any{"created": 1, "data": []any{map[string]any{"url": "https://example.invalid/gc320.png"}}},
		"created_at":   now - 30,
		"completed_at": now - 20,
		"expires_at":   now + 3600,
	}
	raw, err := json.Marshal(record)
	require.NoError(t, err)
	require.NoError(t, h.rdb.Set(h.ctx, "image_task:gc320-task-completed-1", raw, time.Hour).Err())

	res := h.do(http.MethodGet, "/v1/images/tasks/gc320-task-completed-1", "")
	t.Logf("HTTP response: status=%d body=%s", res.code, res.body)
	require.NoError(t, res.err)
	require.Equal(t, http.StatusOK, res.code, "completed task query must return 200: %s", res.body)
	require.Contains(t, res.body, `"status":"completed"`)
	require.Contains(t, res.body, "gc320.png")
	require.Equal(t, int64(0), h.calls.Load(), "task query must not call any upstream")
	require.Empty(t, h.reservations(), "task query must not create a reservation")

	after := h.ledgerSnapshot()
	t.Logf("LEDGER unchanged: wallet %.6f -> %.6f; quota_used %.6f -> %.6f; usage_logs %d -> %d",
		before.wallet, after.wallet, before.quotaUsed, after.quotaUsed, before.usageRows, after.usageRows)
	require.InDelta(t, before.wallet, after.wallet, 1e-9)
	require.InDelta(t, before.quotaUsed, after.quotaUsed, 1e-9)
	require.Equal(t, before.usageRows, after.usageRows)
}

// TestGC320BatchImageSubmitKeeps400And403Priority locks the handler-level error
// priority on the production Gin router: request validation (400) and the group
// permission (403) must win over the GC320 pricing gate (503), and every
// rejection must leave no batch job, no reservation, no ledger move and no
// upstream call behind.
func TestGC320BatchImageSubmitKeeps400And403Priority(t *testing.T) {
	h := newGC320Harness(t, gc320HarnessOptions{batchImageEnabled: true})
	before := h.ledgerSnapshot()

	// Second group: batch-image enabled on the gemini platform (the only
	// platform batch images are served from).
	var allowedGroupID, allowedKeyID int64
	const allowedSecret = "sk-gc320-batch-allowed-0001"
	require.NoError(t, h.db.QueryRowContext(h.ctx,
		`INSERT INTO groups (name,platform,allow_batch_image_generation) VALUES ('gc320-batch-allowed','gemini',true) RETURNING id`).
		Scan(&allowedGroupID))
	_, err := h.db.ExecContext(h.ctx, `INSERT INTO user_allowed_groups (user_id,group_id) VALUES ($1,$2)`, h.userID, allowedGroupID)
	require.NoError(t, err)
	require.NoError(t, h.db.QueryRowContext(h.ctx,
		`INSERT INTO api_keys (user_id,group_id,key,name,quota,quota_used) VALUES ($1,$2,$3,'gc320-batch-allowed-key',100,0) RETURNING id`,
		h.userID, allowedGroupID, allowedSecret).Scan(&allowedKeyID))

	const validItems = `[{"custom_id":"gc320-item-1","prompt":"gc320 batch item"}]`
	for _, tc := range []struct {
		name       string
		key        string
		body       string
		wantStatus int
		wantCode   string
	}{
		{
			name:       "group_not_allowed_403_beats_price_503",
			key:        h.apiKeySecret,
			body:       fmt.Sprintf(`{"model":%q,"items":%s}`, gc320UnpricedModel, validItems),
			wantStatus: http.StatusForbidden,
			wantCode:   "BATCH_IMAGE_GROUP_DISABLED",
		},
		{
			name:       "empty_model_400_beats_price_503",
			key:        allowedSecret,
			body:       fmt.Sprintf(`{"model":"","items":%s}`, validItems),
			wantStatus: http.StatusBadRequest,
			wantCode:   "BATCH_IMAGE_INVALID_MODEL",
		},
		{
			name:       "empty_items_400_beats_price_503",
			key:        allowedSecret,
			body:       fmt.Sprintf(`{"model":%q,"items":[]}`, gc320UnpricedModel),
			wantStatus: http.StatusBadRequest,
			wantCode:   "BATCH_IMAGE_INVALID_ITEMS",
		},
		{
			name:       "allowed_group_unpriced_model_still_503",
			key:        allowedSecret,
			body:       fmt.Sprintf(`{"model":%q,"items":%s}`, gc320UnpricedModel, validItems),
			wantStatus: http.StatusServiceUnavailable,
			wantCode:   "model_price_unavailable",
		},
	} {
		res := h.doWithKey(http.MethodPost, "/v1/images/batches", tc.body, tc.key)
		t.Logf("case %s: status=%d body=%s", tc.name, res.code, res.body)
		require.NoError(t, res.err)
		require.Equal(t, tc.wantStatus, res.code, tc.name)
		require.Contains(t, res.body, tc.wantCode, tc.name)
	}

	var jobs int
	require.NoError(t, h.db.QueryRowContext(h.ctx, `SELECT COUNT(*) FROM batch_image_jobs`).Scan(&jobs))
	require.Zero(t, jobs, "rejected batch submits must not create a batch_image_jobs row")
	require.Empty(t, h.reservations(), "rejected batch submits must not reserve balance")
	require.Equal(t, int64(0), h.calls.Load(), "rejected batch submits must not call any upstream")
	after := h.ledgerSnapshot()
	t.Logf("after rejected batch submits: batch_image_jobs=%d reservation_keys=%d upstream_calls=%d wallet %.6f->%.6f quota_used %.6f->%.6f usage_logs %d->%d (allowed key id=%d)",
		jobs, len(h.reservations()), h.calls.Load(), before.wallet, after.wallet, before.quotaUsed, after.quotaUsed, before.usageRows, after.usageRows, allowedKeyID)
	require.InDelta(t, before.wallet, after.wallet, 1e-9)
	require.InDelta(t, before.quotaUsed, after.quotaUsed, 1e-9)
	require.Equal(t, before.usageRows, after.usageRows)
}

const gc320PNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="

func gc320ImageCard(platform, model string) string {
	return fmt.Sprintf(`[{"platform":%q,"models":[%q],"billing_mode":"image","intervals":[
		{"tier_label":"1K","per_request_price":0.07},
		{"tier_label":"4K","per_request_price":0.16}
	]}]`, platform, model)
}

func (h *gc320Harness) requireImageCharge(before gc320LedgerSnapshot, model string, count int, cost float64) {
	h.t.Helper()
	require.Eventually(h.t, func() bool {
		var rows int
		err := h.db.QueryRowContext(h.ctx, `SELECT COUNT(*) FROM usage_logs WHERE user_id=$1`, h.userID).Scan(&rows)
		return err == nil && rows > before.usageRows
	}, 10*time.Second, 30*time.Millisecond)
	after := h.ledgerSnapshot()
	var mode, tier, requestID string
	var actual float64
	var images int
	require.NoError(h.t, h.db.QueryRowContext(h.ctx, `SELECT request_id, billing_mode, image_size, image_count, actual_cost
		FROM usage_logs WHERE user_id=$1 AND api_key_id=$2 AND group_id=$3 AND account_id=$4 AND model=$5 ORDER BY id DESC LIMIT 1`,
		h.userID, h.apiKeyID, h.groupID, h.accountID, model).Scan(&requestID, &mode, &tier, &images, &actual))
	h.t.Logf("request=%s key=%d group=%d account=%d model=%s mode=%s tier=%s count=%d actual=%.6f wallet %.6f->%.6f quota %.6f->%.6f usage %d->%d",
		requestID, h.apiKeyID, h.groupID, h.accountID, model, mode, tier, images, actual, before.wallet, after.wallet, before.quotaUsed, after.quotaUsed, before.usageRows, after.usageRows)
	require.Equal(h.t, "1K", tier)
	require.Equal(h.t, count, images)
	require.InDelta(h.t, cost, actual, 1e-9)
	require.Equal(h.t, before.usageRows+1, after.usageRows)
	require.InDelta(h.t, before.wallet-cost, after.wallet, 1e-9)
	require.InDelta(h.t, before.quotaUsed+cost, after.quotaUsed, 1e-9)
	require.Empty(h.t, h.reservations())
}

func TestGC320AsyncImageAdmissionRealLedger(t *testing.T) {
	const path = "/v1/images/generations/async"
	const model = "gpt-image-1"
	const requested = "gpt-image-gc320-mapped"
	png, err := base64.StdEncoding.DecodeString(gc320PNG)
	require.NoError(t, err)
	var puts atomic.Int64
	var objectPath atomic.Value
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		puts.Add(1)
		data, err := io.ReadAll(r.Body)
		if err != nil || r.Method != http.MethodPut || !strings.HasPrefix(r.URL.Path, "/gc320/images/") || !bytes.Equal(data, png) {
			http.Error(w, "invalid image upload", http.StatusBadRequest)
			return
		}
		objectPath.Store(r.URL.Path)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(storage.Close)
	h := newGC320Harness(t, gc320HarnessOptions{
		groupModelPricing: gc320ImageCard("openai", model),
		imageStorageURL:   storage.URL,
		imageProvider: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"created":1,"data":[{"b64_json":%q}]}`, gc320PNG)
		}),
	})
	_, err = h.db.ExecContext(h.ctx, `UPDATE groups SET allow_image_generation=true WHERE id=$1`, h.groupID)
	require.NoError(t, err)
	_, err = h.db.ExecContext(h.ctx, `UPDATE accounts SET credentials = credentials || jsonb_build_object('model_mapping',
		jsonb_build_object($2::text,$3::text,'gpt-image-gc320-unknown','gpt-image-gc320-unknown')) WHERE id=$1`, h.accountID, requested, model)
	require.NoError(t, err)
	before := h.ledgerSnapshot()
	for _, tc := range []struct {
		body   string
		status int
		code   string
	}{
		{`{"model":"gpt-image-gc320-unknown","prompt":"test","stream":true}`, 400, "invalid_request_error"},
		{`{"model":"gpt-image-gc320-unknown","prompt":"test"}`, 503, "model_price_unavailable"},
	} {
		res := h.do(http.MethodPost, path, tc.body)
		t.Logf("POST %s status=%d %s", path, res.code, res.body)
		require.NoError(t, res.err)
		require.Equal(t, tc.status, res.code)
		require.Contains(t, res.body, tc.code)
	}
	require.Empty(t, gc320DumpRedisKeys(t, h.ctx, h.rdb, "image_task:*"))
	require.Empty(t, h.reservations())
	require.Zero(t, h.calls.Load())
	require.Zero(t, puts.Load())
	require.Equal(t, before, h.ledgerSnapshot())
	t.Log("rejected before task creation: tasks=0 in-flight=0 upstream=0 PUT=0 ledger unchanged")

	res := h.do(http.MethodPost, path, fmt.Sprintf(`{"model":%q,"prompt":"test","size":"1024x1024"}`, requested))
	t.Logf("POST %s status=%d %s", path, res.code, res.body)
	require.NoError(t, res.err)
	require.Equal(t, http.StatusAccepted, res.code)
	var task service.ImageTask
	require.NoError(t, json.Unmarshal([]byte(res.body), &task))
	require.NotEmpty(t, task.ID)
	require.Equal(t, service.ImageTaskStatusProcessing, task.Status)
	poll := "/v1/images/tasks/" + task.ID
	deadline := time.Now().Add(15 * time.Second)
	for task.Status == service.ImageTaskStatusProcessing && time.Now().Before(deadline) {
		time.Sleep(40 * time.Millisecond)
		res = h.do(http.MethodGet, poll, "")
		require.NoError(t, res.err)
		require.Equal(t, http.StatusOK, res.code)
		require.NoError(t, json.Unmarshal([]byte(res.body), &task))
	}
	t.Logf("GET %s status=%d %s", poll, res.code, res.body)
	require.Equal(t, service.ImageTaskStatusCompleted, task.Status)
	require.Equal(t, int64(1), puts.Load())
	require.Equal(t, storage.URL+objectPath.Load().(string), task.ImageURL)
	require.NotContains(t, res.body, "b64_json")
	require.Equal(t, int64(1), h.calls.Load())
	h.requireImageCharge(before, requested, 1, 0.07)
}

// The production batch client uses the fixed AI Studio API address. Substitute
// only its pooled transport for this serial test, before constructing the app.
type gc320BatchTransport struct{ mock *httptest.Server }

func (m gc320BatchTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme+"://"+r.URL.Host != geminicli.AIStudioBaseURL {
		return nil, fmt.Errorf("unexpected batch destination %s", r.URL.Host)
	}
	local := r.Clone(r.Context())
	local.URL.Scheme, local.URL.Host = "http", m.mock.Listener.Addr().String()
	local.Host = local.URL.Host
	return m.mock.Client().Transport.RoundTrip(local)
}

func (h *gc320Harness) batchWorker() *service.BatchImageWorkerRuntime {
	h.t.Helper()
	// Start just the registered batch pipeline. Global background jobs include
	// remote refreshes, so the rest of this isolated application keeps them off.
	cfg, err := config.Load()
	require.NoError(h.t, err)
	cfg.BatchImage.QueueEnabled = true
	cfg.BatchImage.DelayedMoverIntervalSeconds = 1
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, h.db)))
	pricing := service.ProvideBatchImageModelPricingResolver(
		service.NewModelPricingResolver(nil, service.NewBillingService(cfg, nil)),
		repository.NewAPIKeyRepository(client, h.db), repository.NewGroupRepository(client, h.db))
	worker := service.ProvideBatchImageWorkerRuntime(
		repository.NewBatchImageRepository(h.db), repository.NewAccountRepository(client, h.db, nil),
		repository.NewBatchImageQueue(h.rdb, cfg), repository.NewUsageBillingRepository(client, h.db),
		repository.NewUsageLogRepository(client, h.db), pricing, nil, cfg)
	h.t.Cleanup(worker.Stop)
	return worker
}

func TestGC320BatchImageSaleRealLedger(t *testing.T) {
	const model = "gemini-3-pro-image-preview"
	const batchPath = "/v1/images/batches"
	const modelPath = "/v1beta/models/" + model
	image := fmt.Sprintf(`{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":%q}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":6,"candidatesTokenCount":20,"totalTokenCount":26}}`, gc320PNG)
	var calls atomic.Int64
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		t.Logf("mock Gemini %s %s", r.Method, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "POST /upload/v1beta/files":
			_, _ = io.WriteString(w, `{"file":{"name":"files/gc320-in"}}`)
		case "POST " + modelPath + ":batchGenerateContent":
			_, _ = io.WriteString(w, `{"name":"batches/gc320","state":"JOB_STATE_QUEUED"}`)
		case "GET /v1beta/batches/gc320":
			_, _ = io.WriteString(w, `{"name":"batches/gc320","state":"JOB_STATE_SUCCEEDED","dest":{"fileName":"files/gc320-out"}}`)
		case "GET /v1beta/files/gc320-out":
			_, _ = io.WriteString(w, `{"mimeType":"application/jsonl"}`)
		case "GET /v1beta/files/gc320-out:download":
			w.Header().Set("Content-Type", "application/jsonl")
			for _, key := range []string{"first", "second"} {
				_, _ = fmt.Fprintf(w, `{"key":%q,"response":%s}`+"\n", key, image)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(provider.Close)
	client, err := httpclient.GetClient(httpclient.Options{ResponseHeaderTimeout: time.Minute})
	require.NoError(t, err)
	previous := client.Transport
	client.Transport = gc320BatchTransport{mock: provider}
	t.Cleanup(func() { client.Transport = previous })
	h := newGC320Harness(t, gc320HarnessOptions{
		groupModelPricing: gc320ImageCard("gemini", model), batchImageEnabled: true,
		imageProvider: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != modelPath+":generateContent" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, image)
		}),
	})
	_, err = h.db.ExecContext(h.ctx, `UPDATE groups SET platform='gemini', allow_image_generation=true,
		allow_batch_image_generation=true, batch_image_discount_multiplier=0.5, batch_image_hold_multiplier=1 WHERE id=$1`, h.groupID)
	require.NoError(t, err)
	_, err = h.db.ExecContext(h.ctx, `UPDATE accounts SET platform='gemini' WHERE id=$1`, h.accountID)
	require.NoError(t, err)

	before := h.ledgerSnapshot()
	single := h.do(http.MethodPost, modelPath+":generateContent", `{"contents":[{"role":"user","parts":[{"text":"first"}]}],
		"generationConfig":{"responseModalities":["TEXT","IMAGE"],"imageConfig":{"imageSize":"1K"}}}`)
	t.Logf("single status=%d %s", single.code, single.body)
	require.NoError(t, single.err)
	require.Equal(t, http.StatusOK, single.code)
	require.Equal(t, int64(1), h.calls.Load())
	h.requireImageCharge(before, model, 1, 0.07)

	before = h.ledgerSnapshot()
	batch := h.do(http.MethodPost, batchPath, fmt.Sprintf(`{"model":%q,"provider":"gemini_api","image_size":"1K",
		"items":[{"custom_id":"first","prompt":"first"},{"custom_id":"second","prompt":"second"}]}`, model))
	t.Logf("POST %s status=%d %s", batchPath, batch.code, batch.body)
	require.NoError(t, batch.err)
	require.Equal(t, http.StatusOK, batch.code)
	var submitted service.BatchImagePublicBatch
	require.NoError(t, json.Unmarshal([]byte(batch.body), &submitted))
	require.Equal(t, "queued", submitted.Status)
	require.Equal(t, int64(2), calls.Load())
	id := submitted.ID
	repo := repository.NewBatchImageRepository(h.db)
	job, err := repo.GetBatchImageJobByBatchID(h.ctx, id)
	require.NoError(t, err)
	require.Equal(t, service.BatchImageJobStatusSubmitted, job.Status)
	require.Equal(t, service.BatchImageProviderGeminiAPI, job.Provider)
	require.Equal(t, &h.groupID, job.GroupID)
	require.Equal(t, service.BatchImageHoldRequestID(id), *job.HoldID)
	require.InDelta(t, 0.07, job.BaseUnitPrice, 1e-9)
	require.InDelta(t, 0.035, job.BillableUnitPrice, 1e-9)
	require.InDelta(t, 0.14, *job.HoldAmount, 1e-9)
	queue, err := h.rdb.LRange(h.ctx, "batch_image:queue:ready", 0, -1).Result()
	require.NoError(t, err)
	require.Equal(t, []string{id}, queue)
	frozen := func() float64 {
		var amount float64
		require.NoError(t, h.db.QueryRowContext(h.ctx, `SELECT frozen_balance FROM users WHERE id=$1`, h.userID).Scan(&amount))
		return amount
	}
	held := h.ledgerSnapshot()
	t.Logf("queued=%v hold=%s base=%.4f billable=%.4f wallet=%.4f frozen=%.4f quota=%.4f", queue, *job.HoldID, job.BaseUnitPrice, job.BillableUnitPrice, held.wallet, frozen(), held.quotaUsed)
	require.InDelta(t, before.wallet-0.14, held.wallet, 1e-9)
	require.InDelta(t, 0.14, frozen(), 1e-9)
	require.Equal(t, before.quotaUsed, held.quotaUsed)
	require.Equal(t, before.usageRows, held.usageRows)

	// Changing the live price after submission must not reprice the batch.
	_, err = h.db.ExecContext(h.ctx, `UPDATE groups SET model_pricing='[]',image_price_1k=0.99 WHERE id=$1`, h.groupID)
	require.NoError(t, err)
	worker := h.batchWorker()
	worker.Start()
	require.Eventually(t, func() bool {
		var status string
		err := h.db.QueryRowContext(h.ctx, `SELECT status FROM batch_image_jobs WHERE batch_id=$1`, id).Scan(&status)
		return err == nil && status == service.BatchImageJobStatusCompleted
	}, 12*time.Second, 50*time.Millisecond)
	worker.Stop()
	result := h.do(http.MethodGet, batchPath+"/"+id, "")
	t.Logf("GET %s/%s status=%d %s", batchPath, id, result.code, result.body)
	require.NoError(t, result.err)
	require.Equal(t, http.StatusOK, result.code)
	var completed service.BatchImagePublicBatch
	require.NoError(t, json.Unmarshal([]byte(result.body), &completed))
	require.Equal(t, id, completed.ID)
	require.Equal(t, "completed", completed.Status)
	require.Equal(t, 2, completed.SuccessCount)
	require.InDelta(t, 0.07, *completed.ActualCost, 1e-9)
	require.Equal(t, int64(5), calls.Load())
	require.Zero(t, frozen())
	var claims int
	require.NoError(t, h.db.QueryRowContext(h.ctx,
		`SELECT count(*) FROM usage_billing_dedup WHERE api_key_id=$1 AND request_id IN ($2,$3)`,
		h.apiKeyID, *job.HoldID, service.BatchImageCaptureRequestID(id)).Scan(&claims))
	t.Logf("frozen=%.4f hold/capture claims=%d", frozen(), claims)
	require.Equal(t, 2, claims)
	h.requireImageCharge(before, model, 2, 0.07)
	var captureRequestID, upstreamEndpoint string
	var usageGroupID int64
	require.NoError(t, h.db.QueryRowContext(h.ctx, `SELECT request_id, group_id, upstream_endpoint
		FROM usage_logs WHERE user_id=$1 AND api_key_id=$2 AND account_id=$3 AND model=$4
		ORDER BY id DESC LIMIT 1`, h.userID, h.apiKeyID, h.accountID, model).
		Scan(&captureRequestID, &usageGroupID, &upstreamEndpoint))
	require.Equal(t, service.BatchImageCaptureRequestID(id), captureRequestID)
	require.Equal(t, h.groupID, usageGroupID)
	require.Equal(t, "gemini:batchGenerateContent", upstreamEndpoint)
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(b)
}
