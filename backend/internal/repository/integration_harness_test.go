//go:build integration

package repository

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	_ "github.com/Wei-Shaw/sub2api/ent/runtime"
	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	_ "github.com/lib/pq"
	redisclient "github.com/redis/go-redis/v9"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	tcredis "github.com/testcontainers/testcontainers-go/modules/redis"
	"github.com/testcontainers/testcontainers-go/wait"
)

const (
	redisImageTag    = "redis:8.4-alpine"
	postgresImageTag = "postgres:18.1-alpine3.23"
)

var (
	integrationDB        *sql.DB
	integrationDSN       string
	integrationEntClient *dbent.Client
	integrationRedis     *redisclient.Client

	// integrationRedisAddr 记录父进程实际连上的 Redis 地址。跨时区回归要拉起
	// 写入子进程，它必须复用父进程的库和缓存，而不是各自再起一套 Testcontainers。
	integrationRedisAddr string

	// integrationSelfProvisioned 记录本次运行是否由本套件自己拉起 PostgreSQL 实例
	// （默认 Testcontainers 路径为 true，显式 SUB2API_TEST_POSTGRES_DSN 路径为 false）。
	//
	// 反向控制的「错库」来源按它分档（评论 895）：
	//   - 自己的实例 → 建一个唯一名的第二个库，真实写入子进程连进去；
	//   - 调用方的显式专库 → 只保证一个库，也不该要求额外授权，改用真实连接 +
	//     合成 identity，并在日志里明写不是真实跨库。
	integrationSelfProvisioned bool

	redisNamespaceSeq uint64
)

func TestMain(m *testing.M) {
	ctx := context.Background()

	if err := timezone.Init("UTC"); err != nil {
		log.Printf("failed to init timezone: %v", err)
		os.Exit(1)
	}

	// Optional dedicated services for environments without a Docker CLI/socket
	// inside the Go runner. Migrations write to this DB; never use a shared or
	// production DSN. Supplying just one endpoint is an error, never a skip.
	dsn := strings.TrimSpace(os.Getenv("SUB2API_TEST_POSTGRES_DSN"))
	redisAddr := strings.TrimSpace(os.Getenv("SUB2API_TEST_REDIS_ADDR"))

	// 跨时区回归要拉起写入子进程（timezone.Init 是进程级全局状态，同一进程换不掉）。
	// 子进程必须连父进程实际连上的同一个库：父进程把 DSN 通过 *_CHILD 传下来，
	// 这里优先采用，**禁止**再起一套 Testcontainers —— 否则父子各初始化一个库，
	// 父进程回读到的仍是迁移默认的 UTC，回归要么假绿要么像评论 835 那样假红。
	//
	// 反向控制（连错库）按环境分档（评论 895）：
	//   - 默认 Testcontainers 路径：实例归本套件所有，测试自己建一个唯一名库，让真实
	//     写入子进程连进去；子进程走正常的 external 分支（会迁移那个新库），不需要
	//     调用方给任何额外授权。
	//   - 显式 DSN 路径：调用方只保证一个专库，测试不建库、不借库，反向控制改用
	//     「真实连接读到的父库标识 + 合成异库名」，由用例自己断言比较逻辑拒绝异库。
	//
	// identity-only 分支只剩一个用途：正控里读同一个库的 catalog 作为对照
	// （不跑迁移、不写库、不连 Redis），它同样不要求 CREATEDB。
	identityOnly := strings.TrimSpace(os.Getenv("SUB2API_TEST_IDENTITY_ONLY")) == "1"
	if childDSN := strings.TrimSpace(os.Getenv("SUB2API_TEST_POSTGRES_DSN_CHILD")); childDSN != "" {
		childRedis := strings.TrimSpace(os.Getenv("SUB2API_TEST_REDIS_ADDR_CHILD"))
		if childRedis == "" && !identityOnly {
			log.Print("SUB2API_TEST_POSTGRES_DSN_CHILD requires SUB2API_TEST_REDIS_ADDR_CHILD")
			os.Exit(1)
		}
		dsn, redisAddr = childDSN, childRedis
	}
	if identityOnly {
		if dsn == "" {
			log.Print("SUB2API_TEST_IDENTITY_ONLY requires SUB2API_TEST_POSTGRES_DSN (or *_CHILD)")
			os.Exit(1)
		}
		os.Exit(runIntegrationIdentityOnly(ctx, dsn))
	}
	if dsn != "" || redisAddr != "" {
		if dsn == "" || redisAddr == "" {
			log.Print("both SUB2API_TEST_POSTGRES_DSN and SUB2API_TEST_REDIS_ADDR are required")
			os.Exit(1)
		}
		os.Exit(runIntegrationWithExternalServices(ctx, m, dsn, redisAddr))
	}

	if !dockerIsAvailable(ctx) {
		// In CI we expect Docker to be available so integration tests should fail loudly.
		if os.Getenv("CI") != "" {
			log.Printf("docker is not available (CI=true); failing integration tests")
			os.Exit(1)
		}
		log.Printf("docker is not available; skipping integration tests (start Docker to enable)")
		os.Exit(0)
	}

	postgresImage := selectDockerImage(ctx, postgresImageTag)
	pgContainer, err := tcpostgres.Run(
		ctx,
		postgresImage,
		tcpostgres.WithDatabase("sub2api_test"),
		tcpostgres.WithUsername("postgres"),
		tcpostgres.WithPassword("postgres"),
		tcpostgres.BasicWaitStrategies(),
	)
	if err != nil {
		log.Printf("failed to start postgres container: %v", err)
		os.Exit(1)
	}
	defer func() { _ = pgContainer.Terminate(ctx) }()

	redisContainer, err := tcredis.Run(ctx, redisImageTag, testcontainers.WithWaitStrategy(
		wait.ForLog("* Ready to accept connections"),
		wait.ForListeningPort("6379/tcp").WithStartupTimeout(10*time.Second).SkipExternalCheck(),
	))
	if err != nil {
		log.Printf("failed to start redis container: %v", err)
		os.Exit(1)
	}
	defer func() { _ = redisContainer.Terminate(ctx) }()

	dsn, err = pgContainer.ConnectionString(ctx, "sslmode=disable", "TimeZone=UTC")
	if err != nil {
		log.Printf("failed to get postgres dsn: %v", err)
		os.Exit(1)
	}

	integrationDSN = dsn
	integrationDB, err = openSQLWithRetry(ctx, dsn, 30*time.Second)
	if err != nil {
		log.Printf("failed to open sql db: %v", err)
		os.Exit(1)
	}
	if err := ApplyMigrations(ctx, integrationDB); err != nil {
		log.Printf("failed to apply db migrations: %v", err)
		os.Exit(1)
	}

	// 创建 ent client 用于集成测试
	drv := entsql.OpenDB(dialect.Postgres, integrationDB)
	integrationEntClient = dbent.NewClient(dbent.Driver(drv))

	redisHost, err := redisContainer.Host(ctx)
	if err != nil {
		log.Printf("failed to get redis host: %v", err)
		os.Exit(1)
	}
	redisPort, err := redisContainer.MappedPort(ctx, "6379/tcp")
	if err != nil {
		log.Printf("failed to get redis port: %v", err)
		os.Exit(1)
	}

	integrationRedis = redisclient.NewClient(&redisclient.Options{
		Addr: fmt.Sprintf("%s:%d", redisHost, redisPort.Int()),
		DB:   0,
	})
	if err := integrationRedis.Ping(ctx).Err(); err != nil {
		log.Printf("failed to ping redis: %v", err)
		os.Exit(1)
	}
	integrationRedisAddr = integrationRedis.Options().Addr

	// 实例与缓存都由本套件自己拉起：反向控制可以放心建第二个库。
	integrationSelfProvisioned = true

	code := m.Run()

	_ = integrationEntClient.Close()
	_ = integrationRedis.Close()
	_ = integrationDB.Close()

	os.Exit(code)
}

func runIntegrationWithExternalServices(ctx context.Context, m *testing.M, dsn, redisAddr string) int {
	var err error
	integrationDSN = dsn
	integrationDB, err = openSQLWithRetry(ctx, dsn, 30*time.Second)
	if err != nil {
		log.Printf("failed to open external test DB: %v", err)
		return 1
	}
	defer func() { _ = integrationDB.Close() }()
	if err := ApplyMigrations(ctx, integrationDB); err != nil {
		log.Printf("failed to migrate external test DB: %v", err)
		return 1
	}
	integrationEntClient = dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, integrationDB)))
	defer func() { _ = integrationEntClient.Close() }()
	integrationRedis = redisclient.NewClient(&redisclient.Options{Addr: redisAddr})
	defer func() { _ = integrationRedis.Close() }()
	if err := integrationRedis.Ping(ctx).Err(); err != nil {
		log.Printf("failed to ping external test Redis: %v", err)
		return 1
	}
	integrationRedisAddr = redisAddr
	log.Print("integration tests use explicitly configured PostgreSQL and Redis")
	return m.Run()
}

// runIntegrationIdentityOnly 只连一次 DSN、回报库标识与「这个库有没有汇总表」然后退出。
//
// 它是正控（TestUsageCrossZoneIdentityProbeOnParentDatabase）的子进程：证明同一库上
// 探针确实连得上、读到同一个标识、且看到迁移建过的汇总表。这条路径刻意**不跑迁移、
// 不写任何东西、不连 Redis**，因此不需要 CREATEDB 或任何额外授权。
//
// 反向控制的错库对照不再走这条路径（评论 895：显式 DSN 的调用方只保证一个专库），
// 默认路径改用真实写入子进程 + 测试自建的唯一库，显式路径改用合成 identity。
func runIntegrationIdentityOnly(ctx context.Context, dsn string) int {
	db, err := openSQLWithRetry(ctx, dsn, 30*time.Second)
	if err != nil {
		log.Printf("identity-only probe failed to open DB: %v", err)
		return 1
	}
	defer func() { _ = db.Close() }()

	raw := ""
	if err := db.QueryRowContext(ctx, crossZoneDBIdentitySQL).Scan(&raw); err != nil {
		log.Printf("identity-only probe failed to read its database identity: %v", err)
		return 1
	}
	id, err := parseCrossZoneDBID(raw)
	if err != nil {
		log.Printf("identity-only probe got a malformed identity: %v", err)
		return 1
	}
	var hasTables bool
	if err := db.QueryRowContext(ctx, crossZoneRollupTableProbeSQL).Scan(&hasTables); err != nil {
		log.Printf("identity-only probe failed to read its catalog: %v", err)
		return 1
	}
	fmt.Printf("%s%s\n", crossZoneChildIdentityMarker, id.wire())
	fmt.Printf("%s%t\n", crossZoneChildRollupTablesMarker, hasTables)
	return 0
}

func dockerIsAvailable(ctx context.Context) bool {
	cmd := exec.CommandContext(ctx, "docker", "info")
	cmd.Env = os.Environ()
	return cmd.Run() == nil
}

// selectDockerImage resolves the container image for the harness.
//
// SUB2API_TEST_POSTGRES_IMAGE overrides the PostgreSQL image so the suite can be
// run against the oldest documented-supported server, not just the newest. That
// matters for SQL that behaves differently across major versions: jsonpath
// .datetime() only accepts the ISO-8601 "Z" designator from PostgreSQL 17 on, so
// a suite pinned to 18 cannot observe breakage on 14-16.
//
//	SUB2API_TEST_POSTGRES_IMAGE=postgres:15-alpine go test -tags integration ./internal/repository/
func selectDockerImage(ctx context.Context, preferred string) string {
	if override := strings.TrimSpace(os.Getenv("SUB2API_TEST_POSTGRES_IMAGE")); override != "" &&
		strings.HasPrefix(preferred, "postgres:") {
		return override
	}
	if dockerImageExists(ctx, preferred) {
		return preferred
	}

	return preferred
}

func dockerImageExists(ctx context.Context, image string) bool {
	cmd := exec.CommandContext(ctx, "docker", "image", "inspect", image)
	cmd.Env = os.Environ()
	cmd.Stdout = nil
	cmd.Stderr = nil
	return cmd.Run() == nil
}

func openSQLWithRetry(ctx context.Context, dsn string, timeout time.Duration) (*sql.DB, error) {
	deadline := time.Now().Add(timeout)
	var lastErr error

	for time.Now().Before(deadline) {
		db, err := sql.Open("postgres", dsn)
		if err != nil {
			lastErr = err
			time.Sleep(250 * time.Millisecond)
			continue
		}

		if err := pingWithTimeout(ctx, db, 2*time.Second); err != nil {
			lastErr = err
			_ = db.Close()
			time.Sleep(250 * time.Millisecond)
			continue
		}

		return db, nil
	}

	return nil, fmt.Errorf("db not ready after %s: %w", timeout, lastErr)
}

func pingWithTimeout(ctx context.Context, db *sql.DB, timeout time.Duration) error {
	pingCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return db.PingContext(pingCtx)
}

func testTx(t *testing.T) *sql.Tx {
	t.Helper()

	tx, err := integrationDB.BeginTx(context.Background(), nil)
	require.NoError(t, err, "begin tx")
	t.Cleanup(func() {
		_ = tx.Rollback()
	})
	return tx
}

// testEntClient 返回全局的 ent client，用于测试需要内部管理事务的代码（如 Create/Update 方法）。
// 注意：此 client 的操作会真正写入数据库，测试结束后不会自动回滚。
func testEntClient(t *testing.T) *dbent.Client {
	t.Helper()
	return integrationEntClient
}

// testEntTx 返回一个 ent 事务，用于需要事务隔离的测试。
// 测试结束后会自动回滚，不会影响数据库状态。
func testEntTx(t *testing.T) *dbent.Tx {
	t.Helper()

	tx, err := integrationEntClient.Tx(context.Background())
	require.NoError(t, err, "begin ent tx")
	t.Cleanup(func() {
		_ = tx.Rollback()
	})
	return tx
}

// testEntSQLTx 已弃用：不要在新测试中使用此函数。
// 基于 *sql.Tx 创建的 ent client 在调用 client.Tx() 时会 panic。
// 对于需要测试内部使用事务的代码，请使用 testEntClient。
// 对于需要事务隔离的测试，请使用 testEntTx。
//
// Deprecated: Use testEntClient or testEntTx instead.
func testEntSQLTx(t *testing.T) (*dbent.Client, *sql.Tx) {
	t.Helper()

	// 直接失败，避免旧测试误用导致的事务嵌套 panic。
	t.Fatalf("testEntSQLTx 已弃用：请使用 testEntClient 或 testEntTx")
	return nil, nil
}

func testRedis(t *testing.T) *redisclient.Client {
	t.Helper()

	prefix := fmt.Sprintf(
		"it:%s:%d:%d:",
		sanitizeRedisNamespace(t.Name()),
		time.Now().UnixNano(),
		atomic.AddUint64(&redisNamespaceSeq, 1),
	)

	opts := *integrationRedis.Options()
	rdb := redisclient.NewClient(&opts)
	rdb.AddHook(prefixHook{prefix: prefix})

	t.Cleanup(func() {
		ctx := context.Background()

		var cursor uint64
		for {
			keys, nextCursor, err := integrationRedis.Scan(ctx, cursor, prefix+"*", 500).Result()
			require.NoError(t, err, "scan redis keys for cleanup")
			if len(keys) > 0 {
				require.NoError(t, integrationRedis.Unlink(ctx, keys...).Err(), "unlink redis keys for cleanup")
			}

			cursor = nextCursor
			if cursor == 0 {
				break
			}
		}

		_ = rdb.Close()
	})

	return rdb
}

func assertTTLWithin(t *testing.T, ttl time.Duration, min, max time.Duration) {
	t.Helper()
	require.GreaterOrEqual(t, ttl, min, "ttl should be >= min")
	require.LessOrEqual(t, ttl, max, "ttl should be <= max")
}

func sanitizeRedisNamespace(name string) string {
	name = strings.ReplaceAll(name, "/", "_")
	name = strings.ReplaceAll(name, " ", "_")
	return name
}

type prefixHook struct {
	prefix string
}

func (h prefixHook) DialHook(next redisclient.DialHook) redisclient.DialHook { return next }

func (h prefixHook) ProcessHook(next redisclient.ProcessHook) redisclient.ProcessHook {
	return func(ctx context.Context, cmd redisclient.Cmder) error {
		h.prefixCmd(cmd)
		return next(ctx, cmd)
	}
}

func (h prefixHook) ProcessPipelineHook(next redisclient.ProcessPipelineHook) redisclient.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redisclient.Cmder) error {
		for _, cmd := range cmds {
			h.prefixCmd(cmd)
		}
		return next(ctx, cmds)
	}
}

func (h prefixHook) prefixCmd(cmd redisclient.Cmder) {
	args := cmd.Args()
	if len(args) < 2 {
		return
	}

	prefixOne := func(i int) {
		if i < 0 || i >= len(args) {
			return
		}

		switch v := args[i].(type) {
		case string:
			if v != "" && !strings.HasPrefix(v, h.prefix) {
				args[i] = h.prefix + v
			}
		case []byte:
			s := string(v)
			if s != "" && !strings.HasPrefix(s, h.prefix) {
				args[i] = []byte(h.prefix + s)
			}
		}
	}

	switch strings.ToLower(cmd.Name()) {
	case "get", "set", "setnx", "setex", "psetex", "incr", "decr", "incrby", "expire", "pexpire", "ttl", "pttl",
		"hgetall", "hget", "hset", "hdel", "hincrbyfloat", "exists",
		"zadd", "zcard", "zrange", "zrangebyscore", "zrem", "zremrangebyscore", "zrevrange", "zrevrangebyscore", "zscore":
		prefixOne(1)
	case "mget":
		for i := 1; i < len(args); i++ {
			prefixOne(i)
		}
	case "del", "unlink":
		for i := 1; i < len(args); i++ {
			prefixOne(i)
		}
	case "eval", "evalsha", "eval_ro", "evalsha_ro":
		if len(args) < 3 {
			return
		}
		numKeys, err := strconv.Atoi(fmt.Sprint(args[2]))
		if err != nil || numKeys <= 0 {
			return
		}
		for i := 0; i < numKeys && 3+i < len(args); i++ {
			prefixOne(3 + i)
		}
	case "scan":
		for i := 2; i+1 < len(args); i++ {
			if strings.EqualFold(fmt.Sprint(args[i]), "match") {
				prefixOne(i + 1)
				break
			}
		}
	}
}

// IntegrationRedisSuite provides a base suite for Redis integration tests.
// Embedding suites should call SetupTest to initialize ctx and rdb.
type IntegrationRedisSuite struct {
	suite.Suite
	ctx context.Context
	rdb *redisclient.Client
}

// SetupTest initializes ctx and rdb for each test method.
func (s *IntegrationRedisSuite) SetupTest() {
	s.ctx = context.Background()
	s.rdb = testRedis(s.T())
}

// RequireNoError is a convenience method wrapping require.NoError with s.T().
func (s *IntegrationRedisSuite) RequireNoError(err error, msgAndArgs ...any) {
	s.T().Helper()
	require.NoError(s.T(), err, msgAndArgs...)
}

// AssertTTLWithin asserts that ttl is within [min, max].
func (s *IntegrationRedisSuite) AssertTTLWithin(ttl, min, max time.Duration) {
	s.T().Helper()
	assertTTLWithin(s.T(), ttl, min, max)
}

// IntegrationDBSuite provides a base suite for DB integration tests.
// Embedding suites should call SetupTest to initialize ctx and client.
type IntegrationDBSuite struct {
	suite.Suite
	ctx    context.Context
	client *dbent.Client
	tx     *dbent.Tx
}

// SetupTest initializes ctx and client for each test method.
func (s *IntegrationDBSuite) SetupTest() {
	s.ctx = context.Background()
	// 统一使用 ent.Tx，确保每个测试都有独立事务并自动回滚。
	tx := testEntTx(s.T())
	s.tx = tx
	s.client = tx.Client()
}

// RequireNoError is a convenience method wrapping require.NoError with s.T().
func (s *IntegrationDBSuite) RequireNoError(err error, msgAndArgs ...any) {
	s.T().Helper()
	require.NoError(s.T(), err, msgAndArgs...)
}
