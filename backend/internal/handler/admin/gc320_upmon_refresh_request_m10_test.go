//go:build integration

package admin

// M10 acceptance (GloryCode 0.3.20, lane up-bind-fix, #2287/#2321):
// the complete production chain from a real admin refresh to the next real
// gateway selection and settlement:
//
//   controlled local Sub2API HTTP upstream (httptest, atomic hit counters)
//     -> the real refresh route calls the production connector
//        service.UpMonConnectorFor(service.UpMonTypeSub2API) and production
//        PersistRefresh
//     -> upmon_groups.effective_base_ratio + accounts.rate_multiplier in PostgreSQL
//     -> SyncBoundGroupRates + scheduler snapshot in a real isolated Redis
//     -> GatewayService.SelectAccountForModel picks the bound account
//     -> GatewayService.RecordUsage writes usage_logs + settles the ledger
//     -> admin GET /channels/:id/bindings reads the local cost back
//
// No account multiplier is hand-written, no group rate is injected in-process,
// and no usage row is hand-built: the new rate (0.60) is served by the
// controlled HTTP upstream and read by the production connector, the
// pre-refresh request keeps the old multiplier (0.25), the post-refresh request
// carries the new one, and the customer charge (actual_cost) for identical
// usage stays the same. The same two usage rows read back through the admin
// bindings endpoint sum to 1.7 = 2.0*0.25 + 2.0*0.60, which proves the earlier
// row keeps the multiplier that was in force when it was served.
//
// Run:
//   GOMAXPROCS=2 go test -tags=integration -p 1 -count=1 -v -run '^TestGC320M10' ./internal/handler/admin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	_ "github.com/Wei-Shaw/sub2api/ent/runtime"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

type m10PricingRemote struct{ body string }

func (r *m10PricingRemote) FetchPricingJSON(context.Context, string) ([]byte, error) {
	return []byte(r.body), nil
}
func (*m10PricingRemote) FetchHashText(context.Context, string) (string, error) {
	return "m10-fixture", nil
}

// m10Sub2Upstream is the controlled local Sub2API site the real admin refresh
// talks to over HTTP. It answers every endpoint the production
// service.UpMonConnectorFor(service.UpMonTypeSub2API) connector calls during
// one refresh and counts each hit with atomics, so the test can prove the new
// group rate really crossed HTTP instead of being injected in-process.
type m10Sub2Upstream struct {
	// Served pinned group (filled after the group row exists, before refresh).
	remoteGroupID int64
	groupName     string
	groupRate     float64

	loginHits        atomic.Int64
	meHits           atomic.Int64
	costsHits        atomic.Int64
	checkoutHits     atomic.Int64
	availableHits    atomic.Int64
	ratesHits        atomic.Int64
	announcementHits atomic.Int64
	subscriptionHits atomic.Int64

	mu            sync.Mutex
	loginEmail    string
	availableAuth string
}

func (u *m10Sub2Upstream) handler() http.Handler {
	mux := http.NewServeMux()
	write := func(w http.ResponseWriter, data any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "success", "data": data})
	}
	mux.HandleFunc("/api/v1/auth/login", func(w http.ResponseWriter, r *http.Request) {
		u.loginHits.Add(1)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		email, _ := body["email"].(string)
		u.mu.Lock()
		u.loginEmail = email
		u.mu.Unlock()
		write(w, map[string]any{
			"access_token":  "m10-access-token",
			"refresh_token": "m10-refresh-token",
			"expires_in":    3600,
		})
	})
	mux.HandleFunc("/api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		u.meHits.Add(1)
		write(w, map[string]any{
			"id": 7, "email": "m10-monitor@example.invalid", "role": "user", "status": "active", "balance": 12.5,
		})
	})
	mux.HandleFunc("/api/v1/payment/checkout-info", func(w http.ResponseWriter, r *http.Request) {
		u.checkoutHits.Add(1)
		write(w, map[string]any{})
	})
	mux.HandleFunc("/api/v1/usage/dashboard/stats", func(w http.ResponseWriter, r *http.Request) {
		u.costsHits.Add(1)
		write(w, map[string]any{"today_actual_cost": 1.25, "total_actual_cost": 9.75})
	})
	mux.HandleFunc("/api/v1/usage/stats", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("timezone") != "UTC" || q.Get("start_date") == "" || q.Get("start_date") != q.Get("end_date") || q.Get("api_key_id") != "" {
			w.WriteHeader(400)
			return
		}
		write(w, map[string]any{"total_actual_cost": 1.75})
	})
	mux.HandleFunc("/api/v1/groups/available", func(w http.ResponseWriter, r *http.Request) {
		u.availableHits.Add(1)
		u.mu.Lock()
		u.availableAuth = r.Header.Get("Authorization")
		u.mu.Unlock()
		write(w, []map[string]any{{
			"id":              u.remoteGroupID,
			"name":            u.groupName,
			"description":     u.groupName,
			"platform":        "anthropic",
			"rate_multiplier": u.groupRate,
			"status":          "active",
		}})
	})
	mux.HandleFunc("/api/v1/groups/rates", func(w http.ResponseWriter, r *http.Request) {
		u.ratesHits.Add(1)
		write(w, map[string]float64{})
	})
	mux.HandleFunc("/api/v1/announcements", func(w http.ResponseWriter, r *http.Request) {
		u.announcementHits.Add(1)
		write(w, []any{})
	})
	mux.HandleFunc("/api/v1/subscriptions/progress", func(w http.ResponseWriter, r *http.Request) {
		u.subscriptionHits.Add(1)
		write(w, []any{})
	})
	return mux
}

func TestGC320M10RefreshReachesNextGatewayRequest(t *testing.T) {
	h := mTestHarness(t)
	ctx := context.Background()
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())

	upmon := repository.NewUpstreamMonitorRepository(h.db)
	client := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, h.db)))
	schedCache := repository.NewSchedulerCache(m09IsolatedRedis(t))
	accountsRepo := repository.NewAccountRepository(client, h.db, schedCache)
	adminAccounts := repository.NewAdminAccountRepository(client, h.db, schedCache)
	require.NotNil(t, accountsRepo)
	require.NotNil(t, adminAccounts)

	cfg := &config.Config{}
	cfg.Default.RateMultiplier = 1
	cfg.Pricing.DataDir = t.TempDir()
	cfg.Pricing.RemoteURL = "https://fixture.invalid/prices"
	cfg.Gateway.Scheduling.DbFallbackEnabled = true
	// 1 input token = 0.001, 1 output token = 0.002 -> 1000 in + 500 out = 2.0
	ps := service.NewPricingService(cfg, &m10PricingRemote{body: `{"m10-refresh-model":{"input_cost_per_token":0.001,"output_cost_per_token":0.002}}`})
	require.NoError(t, ps.ForceUpdate())
	bill := service.NewBillingService(cfg, ps)
	resolver := service.NewModelPricingResolver(nil, bill)

	// --- local customer fixtures: user + group (rate 1) + api key ---
	u, err := client.User.Create().
		SetEmail("m10-" + suffix + "@example.invalid").
		SetPasswordHash("fixture").
		SetRole(service.RoleUser).
		SetStatus(service.StatusActive).
		SetBalance(100).
		SetConcurrency(5).
		Save(ctx)
	require.NoError(t, err)

	g, err := client.Group.Create().
		SetName("m10-grp-" + suffix).
		SetPlatform(service.PlatformAnthropic).
		SetStatus(service.StatusActive).
		SetSubscriptionType(service.SubscriptionTypeStandard).
		SetRateMultiplier(1).
		Save(ctx)
	require.NoError(t, err)

	createdKey, err := client.APIKey.Create().
		SetUserID(u.ID).
		SetKey("sk-m10-" + suffix).
		SetName("m10-key").
		SetStatus(service.StatusActive).
		SetQuota(100).
		SetGroupID(g.ID).
		Save(ctx)
	require.NoError(t, err)

	groupRepo := repository.NewGroupRepository(client, h.db)
	userRepo := repository.NewUserRepository(client, h.db)
	keyRepo := repository.NewAPIKeyRepository(client, h.db)
	apiKey, err := keyRepo.GetByID(ctx, createdKey.ID)
	require.NoError(t, err)
	svcGroup, err := groupRepo.GetByID(ctx, g.ID)
	require.NoError(t, err)
	svcUser, err := userRepo.GetByID(ctx, u.ID)
	require.NoError(t, err)
	apiKey.Group = svcGroup
	apiKey.User = svcUser
	logsRepo := repository.NewUsageLogRepository(client, h.db)
	ledgerRepo := repository.NewUsageBillingRepository(client, h.db)
	snapshot := service.NewSchedulerSnapshotService(schedCache, nil, accountsRepo, groupRepo, cfg)
	gw := service.NewGatewayService(
		accountsRepo, groupRepo, logsRepo, ledgerRepo, userRepo, nil, nil, nil, cfg,
		snapshot, nil, bill, nil, nil, nil, nil, &service.DeferredService{},
		nil, nil, nil, nil, nil, nil, nil, resolver, nil, nil, nil,
	)

	// --- controlled local Sub2API upstream over real HTTP ---
	up := &m10Sub2Upstream{}
	srv := httptest.NewServer(up.handler())
	t.Cleanup(srv.Close)
	channelUsername := "m10-monitor-" + suffix + "@example.invalid"
	ch, err := upmon.CreateChannel(ctx, repository.UpmonChannelInput{
		Name:                "m10-" + suffix,
		Type:                "sub2api",
		SiteURL:             srv.URL,
		Username:            channelUsername,
		Timezone:            "UTC",
		Currency:            "USD",
		MonitorEnabled:      true,
		SubscriptionEnabled: true,
		SortOrder:           10,
	})
	require.NoError(t, err)
	channelID := ch.ID

	// --- pinned group (0.25) + bound account ---
	group := l10CreateGroup(t, upmon, channelID, "m10-pinned-"+suffix, "0.25")
	require.NotNil(t, group.RemoteGroupID)
	up.remoteGroupID = *group.RemoteGroupID
	up.groupName = group.Name
	up.groupRate = 0.6
	accountID := l10CreateAccount(t, client, "m10-acct-"+suffix)

	// The account must be selectable for the local group.
	_, err = client.AccountGroup.Create().SetAccountID(accountID).SetGroupID(g.ID).Save(ctx)
	require.NoError(t, err)

	loaded := l10LoadAccount(t, adminAccounts, accountID)
	require.NoError(t, adminAccounts.UpdateWithAccountBillingSettings(ctx, loaded, service.AccountBillingSettingsUpdate{
		Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{
			GroupID: group.ID, Revision: group.Revision,
		}},
	}))
	_, boundGroupID := l10ActiveBinding(t, h.db, accountID)
	require.Equal(t, group.ID, boundGroupID)

	var pgRate string
	require.NoError(t, h.db.QueryRowContext(ctx,
		`SELECT rate_multiplier::text FROM accounts WHERE id = $1`, accountID).Scan(&pgRate))
	require.Equal(t, "0.2500", pgRate, "binding to the 0.25 pinned group must set the account multiplier")

	// --- first real selection + settlement BEFORE the refresh ---
	picked, err := gw.SelectAccountForModel(ctx, &g.ID, "", "m10-refresh-model")
	require.NoError(t, err)
	require.NotNil(t, picked)
	require.Equal(t, accountID, picked.ID, "gateway must select the bound account for the local group")
	require.NotNil(t, picked.RateMultiplier)
	require.Equal(t, "0.2500", fmt.Sprintf("%.4f", *picked.RateMultiplier),
		"the selected account must start at the old pinned multiplier")

	keySvc := &service.APIKeyService{}
	oldReqID := "m10-old-" + suffix
	require.NoError(t, gw.RecordUsage(ctx, &service.RecordUsageInput{
		User: svcUser, APIKey: apiKey, Account: picked, APIKeyService: keySvc,
		Result: &service.ForwardResult{
			RequestID: oldReqID, Model: "m10-refresh-model",
			Usage: service.ClaudeUsage{InputTokens: 1000, OutputTokens: 500},
		},
	}))

	var oldRate, oldActual, oldTotal float64
	require.NoError(t, h.db.QueryRowContext(ctx,
		`SELECT account_rate_multiplier, actual_cost, total_cost FROM usage_logs WHERE request_id = $1`, oldReqID).
		Scan(&oldRate, &oldActual, &oldTotal))
	require.Equal(t, 0.25, oldRate, "pre-refresh request must record the old account multiplier")
	require.InDelta(t, 2.0, oldTotal, 1e-6, "1000*0.001 + 500*0.002 = 2.0 raw cost")
	require.InDelta(t, 2.0, oldActual, 1e-6, "group rate 1 -> customer charge equals raw cost")
	var oldBalance float64
	require.NoError(t, h.db.QueryRowContext(ctx, `SELECT balance FROM users WHERE id = $1`, u.ID).Scan(&oldBalance))
	require.InDelta(t, 98.0, oldBalance, 1e-6, "customer balance must drop by actual_cost only")

	// --- real admin refresh: production connector + production PersistRefresh ---
	encryptor, err := repository.NewAESEncryptor(&config.Config{Totp: config.TotpConfig{EncryptionKey: strings.Repeat("12", 32)}})
	require.NoError(t, err)
	_, err = repository.NewUpMonAdminOpsAdapter(upmon, encryptor).StoreCredential(ctx, channelID, "password", "m10-fixture-password")
	require.NoError(t, err)
	store := repository.NewUpMonRefreshStore(upmon, accountsRepo, encryptor)
	lease := repository.NewUpMonRepoLease(upmon)
	connector, connErr := service.UpMonConnectorFor(service.UpMonTypeSub2API)
	require.NoError(t, connErr)
	require.NotNil(t, connector)
	require.Equal(t, service.UpMonTypeSub2API, connector.Type())
	refreshSvc := &service.UpMonRefreshService{
		Store:        store,
		Lease:        lease,
		ConnectorFor: service.UpMonConnectorFor,
		Owner:        "m10-test",
	}
	adapter := repository.NewUpMonAdminRepositoryAdapter(upmon, repository.NewUpMonAccountCostSource(client, h.db, schedCache))
	svc := &service.UpMonAdminService{Repo: adapter, Refresh: refreshSvc}
	gin.SetMode(gin.TestMode)
	router := gin.New()
	RegisterUpstreamMonitorRoutes(router.Group("/api/v1/admin"), NewUpstreamMonitorHandler(svc))

	// Local cost read back through the real admin bindings route.
	utcDay := time.Now().UTC().Format("2006-01-02")
	getBindings := func(day string) map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet,
			fmt.Sprintf("/api/v1/admin/upstream-monitor/channels/%d/bindings?day=%s&timezone=UTC", channelID, day), nil)
		router.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		payload := mDecode(t, rec)
		data, _ := payload["data"].(map[string]any)
		require.NotNil(t, data, "bindings payload: %v", payload)
		return data
	}

	// Before the refresh: only the old request exists, 2.0 x 0.25 = 0.50.
	before := getBindings(utcDay)
	rowsBefore, _ := before["rows"].([]any)
	require.Len(t, rowsBefore, 1, "exactly one active binding before the refresh: %v", before)
	rowBefore, _ := rowsBefore[0].(map[string]any)
	require.EqualValues(t, accountID, rowBefore["account_id"])
	require.EqualValues(t, group.ID, rowBefore["group_id"])
	require.Equal(t, "0.5", l10Num(t, rowBefore["today_local_cost"]), "old request at 0.25 -> 2.0 x 0.25 = 0.50")
	require.Equal(t, "0.5", l10Num(t, rowBefore["selected_local_cost"]))
	require.Equal(t, "0.5", l10Num(t, rowBefore["total_local_cost"]))

	require.Zero(t, up.loginHits.Load(), "the controlled upstream must not be called before the refresh")
	require.Zero(t, up.availableHits.Load(), "the controlled upstream must not be called before the refresh")
	require.Zero(t, up.ratesHits.Load(), "the controlled upstream must not be called before the refresh")

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost,
		fmt.Sprintf("/api/v1/admin/upstream-monitor/channels/%d/refresh", channelID), nil)
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	payload := mDecode(t, rec)
	data, _ := payload["data"].(map[string]any)
	require.NotNil(t, data, "refresh outcome payload: %v", payload)
	require.Equal(t, true, data["applied"], "non-empty group refresh must persist: %v", data)

	// The new rate came over HTTP from the controlled Sub2API upstream through
	// the production connector: every endpoint it calls was really hit.
	require.Equal(t, int64(1), up.loginHits.Load(), "the real connector must POST /api/v1/auth/login once")
	require.Equal(t, int64(1), up.meHits.Load(), "the real connector must GET /api/v1/auth/me")
	require.Equal(t, int64(1), up.costsHits.Load(), "the real connector must GET /api/v1/usage/dashboard/stats")
	require.GreaterOrEqual(t, up.checkoutHits.Load(), int64(1), "the real connector must GET /api/v1/payment/checkout-info")
	require.Equal(t, int64(1), up.availableHits.Load(), "the real connector must GET /api/v1/groups/available")
	require.Equal(t, int64(1), up.ratesHits.Load(), "the real connector must GET /api/v1/groups/rates")
	require.Equal(t, int64(1), up.announcementHits.Load(), "the real connector must GET /api/v1/announcements")
	require.Equal(t, int64(1), up.subscriptionHits.Load(), "the real connector must GET /api/v1/subscriptions/progress")
	t.Logf("m10 controlled upstream hits: login=%d me=%d costs=%d checkout=%d available=%d rates=%d announcements=%d subscriptions=%d",
		up.loginHits.Load(), up.meHits.Load(), up.costsHits.Load(), up.checkoutHits.Load(),
		up.availableHits.Load(), up.ratesHits.Load(), up.announcementHits.Load(), up.subscriptionHits.Load())
	up.mu.Lock()
	loginEmail, availableAuth := up.loginEmail, up.availableAuth
	up.mu.Unlock()
	require.Equal(t, channelUsername, loginEmail, "the real connector must log in with the channel's stored username")
	require.Equal(t, "Bearer m10-access-token", availableAuth, "the session token from login must authorize the groups call")
	require.Empty(t, data["last_error"], "a successful refresh reports no last_error: %v", data)

	// PostgreSQL after refresh: group baseline + account multiplier.
	updatedGroup, err := upmon.GetGroup(ctx, group.ID)
	require.NoError(t, err)
	require.NotNil(t, updatedGroup.EffectiveBaseRatio)
	require.Equal(t, "0.6000", updatedGroup.EffectiveBaseRatio.StringFixed(4))
	require.NoError(t, h.db.QueryRowContext(ctx,
		`SELECT rate_multiplier::text FROM accounts WHERE id = $1`, accountID).Scan(&pgRate))
	require.Equal(t, "0.6000", pgRate)
	var declared, synced float64
	require.NoError(t, h.db.QueryRowContext(ctx, `SELECT
	    (extra->'upstream_billing_probe'->'data'->>'resolved_rate_multiplier')::double precision,
	    (extra->'upstream_billing_probe'->>'synced_rate_multiplier')::double precision
		FROM accounts WHERE id=$1`, accountID).Scan(&declared, &synced))
	require.Equal(t, 0.6, declared)
	require.Equal(t, declared, synced)
	gen, err := upmon.CurrentRefreshGeneration(ctx, channelID)
	require.NoError(t, err)
	require.EqualValues(t, gen, data["stored_generation"])

	// Real Redis scheduler snapshot, rewritten by the refresh without a flush.
	cachedAfter, err := schedCache.GetAccount(ctx, accountID)
	require.NoError(t, err)
	require.NotNil(t, cachedAfter, "the refresh must leave the scheduler snapshot in Redis")
	require.NotNil(t, cachedAfter.RateMultiplier)
	require.Equal(t, "0.6000", fmt.Sprintf("%.4f", *cachedAfter.RateMultiplier),
		"the Redis scheduler snapshot must carry the refreshed multiplier")

	// --- the next real selection must observe the new multiplier without a cache flush ---
	picked2, err := gw.SelectAccountForModel(ctx, &g.ID, "", "m10-refresh-model")
	require.NoError(t, err)
	require.NotNil(t, picked2)
	require.Equal(t, accountID, picked2.ID)
	require.NotNil(t, picked2.RateMultiplier)
	require.Equal(t, "0.6000", fmt.Sprintf("%.4f", *picked2.RateMultiplier),
		"the very next gateway selection must carry the refreshed multiplier")

	newReqID := "m10-new-" + suffix
	require.NoError(t, gw.RecordUsage(ctx, &service.RecordUsageInput{
		User: svcUser, APIKey: apiKey, Account: picked2, APIKeyService: keySvc,
		Result: &service.ForwardResult{
			RequestID: newReqID, Model: "m10-refresh-model",
			Usage: service.ClaudeUsage{InputTokens: 1000, OutputTokens: 500},
		},
	}))

	var newRateCol, newActual, newTotal float64
	require.NoError(t, h.db.QueryRowContext(ctx,
		`SELECT account_rate_multiplier, actual_cost, total_cost FROM usage_logs WHERE request_id = $1`, newReqID).
		Scan(&newRateCol, &newActual, &newTotal))
	require.Equal(t, 0.6, newRateCol, "post-refresh request must carry the refreshed account multiplier")
	require.InDelta(t, 2.0, newTotal, 1e-6)
	require.InDelta(t, 2.0, newActual, 1e-6, "identical usage -> identical customer charge")

	// The earlier row must still hold the old multiplier (history attribution).
	var recheckOldRate float64
	require.NoError(t, h.db.QueryRowContext(ctx,
		`SELECT account_rate_multiplier FROM usage_logs WHERE request_id = $1`, oldReqID).Scan(&recheckOldRate))
	require.Equal(t, 0.25, recheckOldRate, "the pre-refresh usage row must keep its old multiplier")

	var newBalance float64
	require.NoError(t, h.db.QueryRowContext(ctx, `SELECT balance FROM users WHERE id = $1`, u.ID).Scan(&newBalance))
	require.InDelta(t, 96.0, newBalance, 1e-6, "second request charges actual_cost only, not the account multiplier")

	// --- local cost read back through the admin bindings route: each usage row
	// is multiplied by the account multiplier in force when it was served, so
	// the bound row sums to 2.0*0.25 + 2.0*0.60 = 1.70 and the old row is not
	// repriced with the new rate.
	after := getBindings(utcDay)
	rowsAfter, _ := after["rows"].([]any)
	require.Len(t, rowsAfter, 1, "exactly one active binding after the refresh: %v", after)
	rowAfter, _ := rowsAfter[0].(map[string]any)
	require.EqualValues(t, accountID, rowAfter["account_id"])
	require.EqualValues(t, group.ID, rowAfter["group_id"])
	require.Equal(t, "1.7", l10Num(t, rowAfter["today_local_cost"]),
		"today local cost = 2.0x0.25 + 2.0x0.60 = 1.70, old row keeps its own multiplier")
	require.Equal(t, "1.7", l10Num(t, rowAfter["selected_local_cost"]),
		"selected day local cost = 2.0x0.25 + 2.0x0.60 = 1.70")
	require.Equal(t, "1.7", l10Num(t, rowAfter["total_local_cost"]),
		"total local cost = 2.0x0.25 + 2.0x0.60 = 1.70")
	require.Empty(t, rowAfter["local_null_reason"], "both windows have data, so no null reason: %v", rowAfter)
	historyAfter, _ := after["history"].([]any)
	require.Empty(t, historyAfter, "nobody rebound the account, so the channel has no closed interval: %v", after)
}
