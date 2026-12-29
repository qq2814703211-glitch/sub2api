//go:build integration

package admin

// M09 acceptance (GloryCode 0.3.20, lane up-bind-fix, plan 358): the manual
// refresh outcome reports each channel's persisted last success time for both
// the single-channel and the all-channel entry point, and a failed refresh
// keeps the previous last_success_at instead of moving it forward.
//
// The refresh runs through the real refresh service + real production store +
// PostgreSQL; only the remote upstream connector is a controlled in-process
// double (no network).
//
// Run:
//   go test -tags=integration -p 1 -count=1 -v -run '^TestGC320M09' ./internal/handler/admin

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	_ "github.com/Wei-Shaw/sub2api/ent/runtime"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

type m09Connector struct {
	fail bool
	// groups is what a successful GetGroupRates returns. Empty keeps the
	// original M09 behaviour (no group list, so no rate write-back at all);
	// non-empty exercises the real group upsert + bound-account rate sync.
	groups []service.UpMonGroupRate
}

func (c *m09Connector) Type() service.UpMonChannelType { return service.UpMonTypeNewAPI }

func (c *m09Connector) Login(_ context.Context, _ *service.UpMonChannelConfig) (*service.UpMonSession, error) {
	return &service.UpMonSession{AccessToken: "m09-token", ExpiresAt: time.Now().Add(time.Hour)}, nil
}

func (c *m09Connector) CheckAuth(_ context.Context, _ *service.UpMonChannelConfig, _ *service.UpMonSession) error {
	return nil
}

func (c *m09Connector) RefreshSession(_ context.Context, _ *service.UpMonChannelConfig, _ *service.UpMonSession) (*service.UpMonSession, error) {
	return nil, nil
}

func (c *m09Connector) GetBalance(_ context.Context, _ *service.UpMonChannelConfig, _ *service.UpMonSession) (*service.UpMonBalanceResult, error) {
	if c.fail {
		return nil, fmt.Errorf("upstream 503 balance")
	}
	value := 7.5
	return &service.UpMonBalanceResult{Balance: &value, Currency: "USD", SampledAt: time.Now().UTC()}, nil
}

func (c *m09Connector) GetCosts(_ context.Context, _ *service.UpMonChannelConfig, _ *service.UpMonSession) (*service.UpMonCostResult, error) {
	if c.fail {
		return nil, fmt.Errorf("upstream 503 costs")
	}
	today, total := 1.25, 9.75
	return &service.UpMonCostResult{TodayCost: &today, TotalCost: &total, Currency: "USD"}, nil
}

func (c *m09Connector) GetGroupRates(_ context.Context, _ *service.UpMonChannelConfig, _ *service.UpMonSession, _ *service.UpMonOverrideSnapshot) (*service.UpMonGroupRatesResult, error) {
	if c.fail {
		return nil, fmt.Errorf("upstream 503 rates")
	}
	groups := c.groups
	if groups == nil {
		groups = []service.UpMonGroupRate{}
	}
	return &service.UpMonGroupRatesResult{OverrideState: service.UpMonOverrideFreshEmpty, Groups: groups}, nil
}

func (c *m09Connector) GetAnnouncements(_ context.Context, _ *service.UpMonChannelConfig, _ *service.UpMonSession) ([]service.UpMonAnnouncement, error) {
	if c.fail {
		return nil, fmt.Errorf("upstream 503 announcements")
	}
	return []service.UpMonAnnouncement{}, nil
}

func (c *m09Connector) GetSubscriptionUsage(_ context.Context, _ *service.UpMonChannelConfig, _ *service.UpMonSession) ([]service.UpMonSubscriptionUsage, error) {
	if c.fail {
		return nil, fmt.Errorf("upstream 503 subscriptions")
	}
	return []service.UpMonSubscriptionUsage{}, nil
}

func (c *m09Connector) GetKeyDebit(_ context.Context, _ *service.UpMonChannelConfig, _ *service.UpMonSession, _ int64, _, _, _ string) (*service.UpMonKeyDebit, error) {
	return nil, fmt.Errorf("unsupported")
}

func (c *m09Connector) GetKeyDaily(_ context.Context, _ *service.UpMonChannelConfig, _ *service.UpMonSession, _ int64, _ int, _ string) ([]service.UpMonKeyDailyPoint, error) {
	return nil, fmt.Errorf("unsupported")
}

func (c *m09Connector) GetKeysRolling30d(_ context.Context, _ *service.UpMonChannelConfig, _ *service.UpMonSession, _ []int64, _ string) ([]*service.UpMonKeyDebit, error) {
	return nil, fmt.Errorf("unsupported")
}

func TestGC320M09RefreshOutcomeReportsLastSuccessTime(t *testing.T) {
	h := mTestHarness(t)
	upmon := repository.NewUpstreamMonitorRepository(h.db)
	store := repository.NewUpMonRefreshStore(upmon, nil, nil)
	lease := repository.NewUpMonRepoLease(upmon)
	conn := &m09Connector{}
	refreshSvc := &service.UpMonRefreshService{
		Store:        store,
		Lease:        lease,
		ConnectorFor: func(service.UpMonChannelType) (service.UpMonConnector, error) { return conn, nil },
		Owner:        "m09-test",
	}
	adapter := repository.NewUpMonAdminRepositoryAdapter(upmon, nil)
	svc := &service.UpMonAdminService{Repo: adapter, Refresh: refreshSvc}
	// A dedicated router bound to this service (the shared harness one has no
	// refresh service injected).
	gin.SetMode(gin.TestMode)
	router := gin.New()
	RegisterUpstreamMonitorRoutes(router.Group("/api/v1/admin"), NewUpstreamMonitorHandler(svc))
	do := func(method, path string) map[string]any {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		return mDecode(t, rec)
	}

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	channelID := h.mCreateChannel(t, "m09-"+suffix)

	// 1) Single-channel refresh: the outcome carries the persisted timestamps.
	first := do(http.MethodPost, fmt.Sprintf("/api/v1/admin/upstream-monitor/channels/%d/refresh", channelID))
	data, _ := first["data"].(map[string]any)
	require.NotNil(t, data, "refresh outcome payload: %v", first)
	require.Equal(t, true, data["applied"], "a first refresh must persist: %v", data)
	firstSuccess, _ := data["last_success_at"].(string)
	require.NotEmpty(t, firstSuccess, "single refresh outcome must carry last_success_at: %v", data)
	require.NotEmpty(t, data["last_checked_at"], "single refresh outcome must carry last_checked_at: %v", data)
	require.Empty(t, data["last_error"], "a successful refresh has no last_error: %v", data)
	require.Equal(t, "success", data["refresh_status"])
	checkedAt, err := time.Parse(time.RFC3339Nano, data["last_checked_at"].(string))
	require.NoError(t, err)
	next, err := time.Parse(time.RFC3339Nano, data["next_refresh_at"].(string))
	require.NoError(t, err)
	require.Equal(t, 5*time.Minute, next.Sub(checkedAt))

	const updatedInterval = 43
	require.NoError(t, svc.SetDefaultRefreshInterval(context.Background(), updatedInterval))
	t.Cleanup(func() {
		_, err := h.db.Exec(`DELETE FROM settings WHERE key='upstream_monitor_default_refresh_interval_seconds'`)
		require.NoError(t, err)
	})
	verifyInterval := func(row map[string]any) {
		t.Helper()
		checked, err := time.Parse(time.RFC3339Nano, row["last_checked_at"].(string))
		require.NoError(t, err)
		next, err := time.Parse(time.RFC3339Nano, row["next_refresh_at"].(string))
		require.NoError(t, err)
		require.Equal(t, updatedInterval*time.Second, next.Sub(checked))
	}

	// 2) A failing refresh (all components fail) keeps the previous value.
	conn.fail = true
	second := do(http.MethodPost, fmt.Sprintf("/api/v1/admin/upstream-monitor/channels/%d/refresh", channelID))
	data2, _ := second["data"].(map[string]any)
	require.NotNil(t, data2)
	require.Equal(t, firstSuccess, data2["last_success_at"],
		"a failed refresh must keep the previous last_success_at: %v", data2)
	require.NotEmpty(t, data2["last_error"], "a failed refresh records its error: %v", data2)
	require.Equal(t, "failed", data2["refresh_status"])
	verifyInterval(data2)

	// 3) The all-channel cycle reports each channel's own last success time.
	conn.fail = false
	all := do(http.MethodPost, "/api/v1/admin/upstream-monitor/refresh")
	payload, _ := all["data"].(map[string]any)
	items, _ := payload["items"].([]any)
	require.NotEmpty(t, items, "refresh-all must return outcomes: %v", all)
	found := false
	for _, item := range items {
		row, _ := item.(map[string]any)
		id, _ := row["channel_id"].(float64)
		if int64(id) != channelID {
			continue
		}
		found = true
		require.NotEmpty(t, row["last_success_at"], "refresh-all outcome must carry last_success_at: %v", row)
		require.NotEmpty(t, row["last_checked_at"], "refresh-all outcome must carry last_checked_at: %v", row)
		verifyInterval(row)
	}
	require.True(t, found, "refresh-all must include channel %d: %v", channelID, items)
}

// TestGC320M09RefreshGroupRatesReachBoundAccountCache covers the gap the empty
// group M09 case cannot: a real refresh that returns a NON-EMPTY remote group
// list must push the new base rate into the bound account row AND into the
// scheduler snapshot the gateway reads, without anyone clearing the cache.
//
// Wiring: the refresh store gets a real account repository built on a real
// isolated Redis (repository.NewSchedulerCache) so the post-commit
// syncSchedulerAccountSnapshots path runs for real; the account is bound to the
// pinned group through the production bind path, which warms the old snapshot.
// Then the admin refresh route is called and both PostgreSQL and the cached
// GetAccount must show the new multiplier.
func TestGC320M09RefreshGroupRatesReachBoundAccountCache(t *testing.T) {
	h := mTestHarness(t)
	ctx := context.Background()
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())

	upmon := repository.NewUpstreamMonitorRepository(h.db)
	client := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, h.db)))
	schedCache := repository.NewSchedulerCache(m09IsolatedRedis(t))
	accounts := repository.NewAdminAccountRepository(client, h.db, schedCache)
	require.NotNil(t, accounts, "the real account repository must be constructible")

	store := repository.NewUpMonRefreshStore(upmon, accounts, nil)
	lease := repository.NewUpMonRepoLease(upmon)
	conn := &m09Connector{}
	refreshSvc := &service.UpMonRefreshService{
		Store:        store,
		Lease:        lease,
		ConnectorFor: func(service.UpMonChannelType) (service.UpMonConnector, error) { return conn, nil },
		Owner:        "m09-group-test",
	}
	adapter := repository.NewUpMonAdminRepositoryAdapter(upmon, repository.NewUpMonAccountCostSource(client, h.db, schedCache))
	svc := &service.UpMonAdminService{Repo: adapter, Refresh: refreshSvc}
	gin.SetMode(gin.TestMode)
	router := gin.New()
	RegisterUpstreamMonitorRoutes(router.Group("/api/v1/admin"), NewUpstreamMonitorHandler(svc))
	do := func(method, path string) map[string]any {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		return mDecode(t, rec)
	}

	channelID := h.mCreateChannel(t, "m09g-"+suffix)
	group := l10CreateGroup(t, upmon, channelID, "m09g-group-"+suffix, "0.25")
	require.NotNil(t, group.RemoteGroupID, "the pinned group must carry a remote group id")
	remoteID := *group.RemoteGroupID
	accountID := l10CreateAccount(t, client, "m09g-acct-"+suffix)

	// Bind the account to the pinned group through the production bind path:
	// this is what writes the old multiplier (0.25) into accounts and warms the
	// scheduler snapshot for the account.
	loaded := l10LoadAccount(t, accounts, accountID)
	require.NoError(t, accounts.UpdateWithAccountBillingSettings(ctx, loaded, service.AccountBillingSettingsUpdate{
		Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{
			GroupID: group.ID, Revision: group.Revision,
		}},
	}))
	_, boundGroupID := l10ActiveBinding(t, h.db, accountID)
	require.Equal(t, group.ID, boundGroupID)

	// Explicitly warm the old snapshot so the test proves the refresh rewrites
	// it rather than relying on a cache miss fallback.
	oldAccount, err := accounts.GetByID(ctx, accountID)
	require.NoError(t, err)
	require.NotNil(t, oldAccount.RateMultiplier)
	require.Equal(t, "0.2500", strconv.FormatFloat(*oldAccount.RateMultiplier, 'f', 4, 64))
	require.NoError(t, schedCache.SetAccount(ctx, oldAccount))
	cachedOld, err := schedCache.GetAccount(ctx, accountID)
	require.NoError(t, err)
	require.NotNil(t, cachedOld, "the warm-up must leave a real scheduler snapshot in Redis")
	require.NotNil(t, cachedOld.RateMultiplier)
	require.Equal(t, "0.2500", strconv.FormatFloat(*cachedOld.RateMultiplier, 'f', 4, 64),
		"the warmed snapshot must carry the old multiplier before the refresh")
	var pgRateText string
	require.NoError(t, h.db.QueryRowContext(ctx,
		`SELECT rate_multiplier::text FROM accounts WHERE id = $1`, accountID).Scan(&pgRateText))
	require.Equal(t, "0.2500", pgRateText, "the bound account must start at the old group baseline")

	// The controlled upstream now reports the SAME remote group at a new rate.
	newRate := 0.6
	conn.groups = []service.UpMonGroupRate{{
		RemoteGroupID: remoteID,
		Name:          group.Name,
		Description:   group.Description,
		BaseRate:      &newRate,
		EffectiveRate: &newRate,
		RateSource:    service.UpMonRateSourceBaseDefault,
	}}

	// A real admin refresh through the existing route.
	payload := do(http.MethodPost, fmt.Sprintf("/api/v1/admin/upstream-monitor/channels/%d/refresh", channelID))
	data, _ := payload["data"].(map[string]any)
	require.NotNil(t, data, "refresh outcome payload: %v", payload)
	require.Equal(t, true, data["applied"], "the refresh with a non-empty group list must persist: %v", data)
	require.Empty(t, data["last_error"], "the refresh must not record an error: %v", data)

	// PostgreSQL: the observed group baseline and the bound account multiplier
	// both moved to the new rate.
	updatedGroup, err := upmon.GetGroup(ctx, group.ID)
	require.NoError(t, err)
	require.NotNil(t, updatedGroup.EffectiveBaseRatio)
	require.Equal(t, "0.6000", updatedGroup.EffectiveBaseRatio.StringFixed(4),
		"the observed group baseline must be persisted at the new rate")
	require.NoError(t, h.db.QueryRowContext(ctx,
		`SELECT rate_multiplier::text FROM accounts WHERE id = $1`, accountID).Scan(&pgRateText))
	require.Equal(t, "0.6000", pgRateText, "the bound account must receive the new multiplier in PostgreSQL")

	// Redis scheduler snapshot: read back through the same cache the gateway
	// uses, without deleting or rewriting anything in between.
	cachedNew, err := schedCache.GetAccount(ctx, accountID)
	require.NoError(t, err)
	require.NotNil(t, cachedNew, "the refresh must leave the scheduler snapshot readable")
	require.NotNil(t, cachedNew.RateMultiplier)
	require.Equal(t, "0.6000", strconv.FormatFloat(*cachedNew.RateMultiplier, 'f', 4, 64),
		"the cached scheduler account must carry the new multiplier right after the refresh")
}

// m09IsolatedRedis returns a Redis client namespaced to this test, so the
// scheduler snapshots written by the refresh never collide with other rows in
// the shared isolated Redis instance.
func m09IsolatedRedis(t *testing.T) *redis.Client {
	t.Helper()
	addr := strings.TrimSpace(os.Getenv("SUB2API_TEST_REDIS_ADDR"))
	if addr == "" {
		t.Skip("SUB2API_TEST_REDIS_ADDR is not set")
	}
	prefix := fmt.Sprintf("m09g:%d:", time.Now().UnixNano())
	rdb := redis.NewClient(&redis.Options{Addr: addr})
	rdb.AddHook(m09PrefixHook{prefix: prefix})
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		var cursor uint64
		for {
			keys, next, scanErr := rdb.Scan(cleanupCtx, cursor, "*", 500).Result()
			if scanErr != nil {
				break
			}
			if len(keys) > 0 {
				_ = rdb.Unlink(cleanupCtx, keys...).Err()
			}
			cursor = next
			if cursor == 0 {
				break
			}
		}
		_ = rdb.Close()
	})
	return rdb
}

// m09PrefixHook namespaces every key the scheduler cache touches so the test
// can run against the shared isolated Redis without touching other keys.
type m09PrefixHook struct{ prefix string }

func (h m09PrefixHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h m09PrefixHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		h.prefixCmd(cmd)
		return next(ctx, cmd)
	}
}

func (h m09PrefixHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		for _, cmd := range cmds {
			h.prefixCmd(cmd)
		}
		return next(ctx, cmds)
	}
}

func (h m09PrefixHook) prefixCmd(cmd redis.Cmder) {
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
