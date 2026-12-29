//go:build integration

package admin

// R13 acceptance (GloryCode 0.3.20, lane monitor-api-gap, t_a078a4f0):
// the read-back contract for a bound account through the REAL account edit
// path and the REAL account handlers.
//
// Operator counter-examples this test pins down (jinxiu snapshot note):
//  1. PUT /admin/accounts/:id binding Gold moved PG rate_multiplier 1.23 ->
//     0.25, the list and the detail both reported group=Gold but
//     rate_applied was null and rate_multiplier was 0.25. The effective rate
//     of a healthy binding must be readable (rate_applied == the multiplier the
//     binding actually wrote), and the restore value the operator configured
//     before the binding must be readable (restore_rate_multiplier == 1.23).
//  2. GET /admin/accounts/upstream-billing-rates items[0] only carried
//     account_id + snapshot and snapshot.synced_rate_multiplier was empty. The
//     quick refresh must project the SAME binding relation, effective rate,
//     anomaly and last-success time the list projects, and the declaration
//     snapshot written on bind must carry synced_rate_multiplier.
//
// Run:
//   GOMAXPROCS=2 go test -tags=integration -p 1 -count=1 -v -run '^TestGC320R13' ./internal/handler/admin

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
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

func TestGC320R13BindingReadbackListDetailQuickRefresh(t *testing.T) {
	h := mTestHarness(t)
	ctx := context.Background()
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())

	upmon := repository.NewUpstreamMonitorRepository(h.db)
	client := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, h.db)))
	adminAccounts := repository.NewAdminAccountRepository(client, h.db, nil)
	require.NotNil(t, adminAccounts)

	channelName := "r13-" + suffix
	channelID := h.mCreateChannel(t, channelName)
	_, err := h.db.ExecContext(ctx, `UPDATE upmon_channels SET display_name = $2 WHERE id = $1`, channelID, "乔燃")
	require.NoError(t, err)
	group := l10CreateGroup(t, upmon, channelID, "r13-gold-"+suffix, "0.25")
	accountID := l10CreateAccount(t, client, "r13-acct-"+suffix)
	// The operator's pre-binding manual rate: 1.23.
	_, err = h.db.ExecContext(ctx, `UPDATE accounts SET rate_multiplier = 1.23 WHERE id = $1`, accountID)
	require.NoError(t, err)
	// Re-read through the repository so the edit carries the real 1.23 value.
	loaded := l10LoadAccount(t, adminAccounts, accountID)
	require.InDelta(t, 1.23, loaded.BillingRateMultiplier(), 1e-9)

	// --- real admin service + real account handler over gin ---
	adminSvc := service.NewAdminService(&config.Config{}, nil, nil, adminAccounts, nil, nil, nil, nil, nil,
		nil, nil, nil, nil, client, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	accountHandler := NewAccountHandler(adminSvc, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	require.NotNil(t, accountHandler)
	// The handler's service must reach the real repository's billing-aware
	// updater: NewAdminService keeps accountRepo, and adminServiceImpl falls
	// back to the accountRepo type assertion. Assert that contract here.
	_, isBilling := any(adminAccounts).(service.AccountBillingSettingsRepository)
	require.True(t, isBilling, "the admin account repository must implement AccountBillingSettingsRepository")

	gin.SetMode(gin.TestMode)
	router := gin.New()
	groupAdmin := router.Group("/api/v1/admin")
	groupAdmin.GET("/accounts", accountHandler.List)
	groupAdmin.GET("/accounts/:id", accountHandler.GetByID)
	groupAdmin.PUT("/accounts/:id", accountHandler.Update)
	groupAdmin.GET("/accounts/upstream-billing-rates", accountHandler.GetUpstreamBillingRates)

	call := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// --- 1. PUT /admin/accounts/:id with the real upstream_monitor_binding ---
	putBody := fmt.Sprintf(`{"upstream_monitor_binding":{"group_id":%d,"revision":%d}}`, group.ID, group.Revision)
	rec := call(http.MethodPut, fmt.Sprintf("/api/v1/admin/accounts/%d", accountID), putBody)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	putPayload := mDecode(t, rec)
	putData, _ := putPayload["data"].(map[string]any)
	require.NotNil(t, putData, "PUT response payload: %s", rec.Body.String())

	var pgRate string
	require.NoError(t, h.db.QueryRowContext(ctx, `SELECT rate_multiplier::text FROM accounts WHERE id = $1`, accountID).Scan(&pgRate))
	require.Equal(t, "0.2500", pgRate, "binding Gold must write the group baseline into PG")

	// The save response must already carry the binding relation with a non-null
	// effective rate and the captured restore value.
	assertBinding := func(label string, account map[string]any) map[string]any {
		t.Helper()
		binding, _ := account["upstream_monitor_binding"].(map[string]any)
		require.NotNil(t, binding, "%s: upstream_monitor_binding must be present: %v", label, account)
		require.Equal(t, "乔燃", binding["channel_name"], "%s: binding displays the upstream account name", label)
		require.True(t, strings.HasPrefix(fmt.Sprint(binding["group_name"]), "r13-gold-"), "%s: group name is the bound Gold group: %v", label, binding["group_name"])
		require.NotNil(t, binding["rate_applied"], "%s: rate_applied must not be null for a healthy binding: %v", label, binding)
		require.Equal(t, "0.25", l10Num(t, binding["rate_applied"]), "%s: rate_applied is the multiplier the binding wrote", label)
		require.NotNil(t, binding["restore_rate_multiplier"], "%s: restore_rate_multiplier must expose the pre-binding rate: %v", label, binding)
		require.Equal(t, "1.23", l10Num(t, binding["restore_rate_multiplier"]), "%s: restore value is 1.23", label)
		require.Equal(t, "0.25", l10Num(t, account["rate_multiplier"]), "%s: rate_multiplier", label)
		require.Empty(t, binding["anomaly"], "%s: healthy binding has no anomaly: %v", label, binding)
		return binding
	}
	bind := assertBinding("PUT response", putData)
	// The declaration snapshot written on bind must carry synced_rate_multiplier.
	extra, _ := putData["extra"].(map[string]any)
	probe, _ := extra["upstream_billing_probe"].(map[string]any)
	require.NotNil(t, probe, "declaration snapshot must be in extra: %v", extra)
	require.NotNil(t, probe["synced_rate_multiplier"], "snapshot.synced_rate_multiplier must not be empty after bind: %v", probe)
	require.Equal(t, "0.25", l10Num(t, probe["synced_rate_multiplier"]))
	_ = bind

	// --- 2. GET /admin/accounts/:id (detail) ---
	rec = call(http.MethodGet, fmt.Sprintf("/api/v1/admin/accounts/%d", accountID), "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	detailPayload := mDecode(t, rec)
	detailData, _ := detailPayload["data"].(map[string]any)
	assertBinding("GET detail", detailData)

	// --- 3. GET /admin/accounts (list) finds this account ---
	rec = call(http.MethodGet, fmt.Sprintf("/api/v1/admin/accounts?page=1&page_size=100&search=r13-acct-%s", suffix), "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	listPayload := mDecode(t, rec)
	listData, _ := listPayload["data"].(map[string]any)
	items, _ := listData["items"].([]any)
	require.NotEmpty(t, items, "the created account must be listed: %s", rec.Body.String())
	var listed map[string]any
	for _, item := range items {
		row, _ := item.(map[string]any)
		if int64(row["id"].(float64)) == accountID {
			listed = row
			break
		}
	}
	require.NotNil(t, listed, "account %d must appear in the list", accountID)
	assertBinding("GET list", listed)

	// --- 4. GET /admin/accounts/upstream-billing-rates (quick refresh) ---
	ratesPath := fmt.Sprintf("/api/v1/admin/accounts/upstream-billing-rates?page=1&page_size=100&search=r13-acct-%s", suffix)
	rec = call(http.MethodGet, ratesPath, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	ratesETag := rec.Header().Get("ETag")
	ratesPayload := mDecode(t, rec)
	ratesData, _ := ratesPayload["data"].(map[string]any)
	rateItems, _ := ratesData["items"].([]any)
	require.NotEmpty(t, rateItems, "quick refresh must return the account: %s", rec.Body.String())
	rateItem, _ := rateItems[0].(map[string]any)
	require.EqualValues(t, accountID, rateItem["account_id"])
	require.NotNil(t, rateItem["snapshot"], "snapshot must still be present")
	// Same-source binding fields on the quick-refresh item.
	bindingItem, _ := rateItem["upstream_monitor_binding"].(map[string]any)
	require.NotNil(t, bindingItem, "quick refresh must carry the binding relation: %v", rateItem)
	require.True(t, strings.HasPrefix(fmt.Sprint(bindingItem["group_name"]), "r13-gold-"), "quick refresh group name: %v", bindingItem["group_name"])
	require.Equal(t, "0.25", l10Num(t, bindingItem["rate_applied"]))
	require.Equal(t, "0.25", l10Num(t, bindingItem["rate_declared"]))
	require.Equal(t, "1.23", l10Num(t, bindingItem["restore_rate_multiplier"]))
	require.NotNil(t, bindingItem["last_success_at"], "binding last_success_at must be readable: %v", bindingItem)
	require.Equal(t, "0.25", l10Num(t, rateItem["rate_multiplier"]))
	// The quick-refresh item must agree with the list item field for field.
	require.Equal(t, listed["rate_multiplier"], rateItem["rate_multiplier"])
	listedBinding, _ := listed["upstream_monitor_binding"].(map[string]any)
	for _, key := range []string{"group_id", "group_name", "channel_name", "rate_applied", "rate_declared", "restore_rate_multiplier", "anomaly", "last_success_at", "base_rate_source"} {
		require.Equal(t, listedBinding[key], bindingItem[key], "quick refresh and list must agree on %s", key)
	}

	// --- 5. The binding's declaration snapshot on the quick-refresh payload ---
	snapshot, _ := rateItem["snapshot"].(map[string]any)
	require.NotNil(t, snapshot, "snapshot must be decoded in the quick refresh")
	require.NotNil(t, snapshot["synced_rate_multiplier"], "snapshot.synced_rate_multiplier must be populated: %v", snapshot)
	require.Equal(t, "0.25", l10Num(t, snapshot["synced_rate_multiplier"]))

	// Renaming the upstream account takes effect on a conditional rate refresh.
	renamed := "乔燃二号"
	_, err = upmon.UpdateChannel(ctx, channelID, 0, repository.UpmonChannelPatch{Name: &renamed})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodGet, ratesPath, nil)
	req.Header.Set("If-None-Match", ratesETag)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotEqual(t, ratesETag, rec.Header().Get("ETag"))
	refreshedItems := mDecode(t, rec)["data"].(map[string]any)["items"].([]any)
	refreshedBinding := refreshedItems[0].(map[string]any)["upstream_monitor_binding"].(map[string]any)
	require.Equal(t, renamed, refreshedBinding["channel_name"])

	// A legacy channel without a display name uses its stored name.
	_, err = h.db.ExecContext(ctx, `UPDATE upmon_channels SET display_name = '', name = $2 WHERE id = $1`, channelID, channelName)
	require.NoError(t, err)

	// --- 6. Anomaly surfaces on all three read paths when the group is missing ---
	_, err = h.db.ExecContext(ctx, `UPDATE upmon_groups SET status='missing', revision=revision+1, updated_at=NOW() WHERE id=$1`, group.ID)
	require.NoError(t, err)
	for _, path := range []string{
		fmt.Sprintf("/api/v1/admin/accounts/%d", accountID),
		fmt.Sprintf("/api/v1/admin/accounts?page=1&page_size=100&search=r13-acct-%s", suffix),
		fmt.Sprintf("/api/v1/admin/accounts/upstream-billing-rates?page=1&page_size=100&search=r13-acct-%s", suffix),
	} {
		rec = call(http.MethodGet, path, "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		payload := mDecode(t, rec)
		var account map[string]any
		switch data := payload["data"].(type) {
		case map[string]any:
			if list, ok := data["items"].([]any); ok {
				row, _ := list[0].(map[string]any)
				account = row
			} else {
				account = data
			}
		}
		require.NotNil(t, account, "account payload for %s", path)
		binding, _ := account["upstream_monitor_binding"].(map[string]any)
		require.NotNil(t, binding, "binding present for %s: %v", path, account)
		require.Equal(t, channelName, binding["channel_name"], "%s: falls back to the stored channel name", path)
		require.Equal(t, service.UpMonBindingAnomalyGroupMissing, binding["anomaly"],
			"%s: a missing group must be flagged as an anomaly, not a healthy relation", path)
		// The rate is kept, never zeroed.
		require.Equal(t, "0.25", l10Num(t, binding["rate_applied"]), "%s: anomaly must not zero the trusted rate", path)
	}

	// --- 7. Explicit unbind restores the pre-binding manual rate ---
	rec = call(http.MethodPut, fmt.Sprintf("/api/v1/admin/accounts/%d", accountID), `{"upstream_monitor_binding":null}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var restored string
	require.NoError(t, h.db.QueryRowContext(ctx, `SELECT rate_multiplier::text FROM accounts WHERE id = $1`, accountID).Scan(&restored))
	require.Equal(t, "1.2300", restored, "unbind must restore the operator's pre-binding rate")
	unbindPayload := mDecode(t, rec)
	unbindData, _ := unbindPayload["data"].(map[string]any)
	require.Nil(t, unbindData["upstream_monitor_binding"], "after unbind the relation must be absent")
	require.Equal(t, "1.23", l10Num(t, unbindData["rate_multiplier"]))
}

func TestUpstreamMonitorBindingOnlyIfUnboundHTTP(t *testing.T) {
	h := mTestHarness(t)
	ctx := context.Background()
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	upmon := repository.NewUpstreamMonitorRepository(h.db)
	client := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, h.db)))
	adminAccounts := repository.NewAdminAccountRepository(client, h.db, nil)
	channelID := h.mCreateChannel(t, "bind-if-unbound-"+suffix)
	first := l10CreateGroup(t, upmon, channelID, "first-"+suffix, "0.25")
	second := l10CreateGroup(t, upmon, channelID, "second-"+suffix, "0.75")
	accountID := l10CreateAccount(t, client, "bind-if-unbound-"+suffix)
	adminSvc := service.NewAdminService(&config.Config{}, nil, nil, adminAccounts, nil, nil, nil, nil, nil,
		nil, nil, nil, nil, client, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	accountHandler := NewAccountHandler(adminSvc, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.PUT("/api/v1/admin/accounts/:id", accountHandler.Update)

	put := func(groupID, revision int64, guarded bool) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"upstream_monitor_binding":{"group_id":%d,"revision":%d,"only_if_unbound":%t}}`, groupID, revision, guarded)
		req := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/api/v1/admin/accounts/%d", accountID), strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	assertConflict := func(rec *httptest.ResponseRecorder) {
		t.Helper()
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		require.Equal(t, "UPSTREAM_MONITOR_ACCOUNT_ALREADY_BOUND", mDecode(t, rec)["reason"])
	}

	start := make(chan struct{})
	responses := make(chan *httptest.ResponseRecorder, 2)
	for _, group := range []*repository.UpmonGroup{first, second} {
		go func() {
			<-start
			responses <- put(group.ID, group.Revision, true)
		}()
	}
	close(start)
	one, two := <-responses, <-responses
	if one.Code == http.StatusConflict {
		one, two = two, one
	}
	require.Equal(t, http.StatusOK, one.Code, one.Body.String())
	assertConflict(two)
	winner, err := upmon.GetActiveBinding(ctx, accountID)
	require.NoError(t, err)
	var replacement *repository.UpmonGroup
	var expectedRate float64
	switch winner.GroupID {
	case first.ID:
		replacement, expectedRate = second, 0.25
	case second.ID:
		replacement, expectedRate = first, 0.75
	default:
		t.Fatalf("unexpected active binding group %d", winner.GroupID)
	}
	assertConflict(put(winner.GroupID, 0, true))
	stillActive, err := upmon.GetActiveBinding(ctx, accountID)
	require.NoError(t, err)
	require.Equal(t, winner, stillActive)
	require.Equal(t, expectedRate, l10LoadAccount(t, adminAccounts, accountID).BillingRateMultiplier())
	history, err := upmon.ListBindingHistory(ctx, accountID)
	require.NoError(t, err)
	require.Len(t, history, 1)

	rec := put(replacement.ID, replacement.Revision, false)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	active, err := upmon.GetActiveBinding(ctx, accountID)
	require.NoError(t, err)
	require.Equal(t, replacement.ID, active.GroupID)
}

// TestGC320R13RefreshWritesDailyAndChannelsSpend pins the first operator
// counter-example: after a real refresh the channel list must answer today's
// spend (value + currency) from upmon_daily, and upmon_samples/upmon_daily must
// really hold rows. A failed refresh must never create a zero-valued day.
//
// Run:
//   GOMAXPROCS=2 go test -tags=integration -p 1 -count=1 -v -run '^TestGC320R13Refresh' ./internal/handler/admin

func TestGC320R13RefreshWritesDailyAndChannelsSpend(t *testing.T) {
	h := mTestHarness(t)
	ctx := context.Background()
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	upmon := repository.NewUpstreamMonitorRepository(h.db)

	anchor := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	day := "2026-12-20"
	adapter := repository.NewUpMonAdminRepositoryAdapter(upmon, repository.NewUpMonAccountCostSource(nil, h.db, nil))
	svc := &service.UpMonAdminService{Repo: adapter, Now: func() time.Time { return anchor }}
	gin.SetMode(gin.TestMode)
	router := gin.New()
	RegisterUpstreamMonitorRoutes(router.Group("/api/v1/admin"), NewUpstreamMonitorHandler(svc))

	chID := h.mCreateChannel(t, "r13-day-"+suffix)
	_, err := h.db.ExecContext(ctx, `UPDATE upmon_channels SET timezone='UTC', currency='USD' WHERE id=$1`, chID)
	require.NoError(t, err)
	ch, err := upmon.GetChannel(ctx, chID)
	require.NoError(t, err)
	require.Equal(t, "UTC", ch.Timezone)

	// Before any observation: unknown, with a reason, never 0.
	readSpend := func() map[string]any {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet,
			fmt.Sprintf("/api/v1/admin/upstream-monitor/channels?day=%s&timezone=UTC", day), nil)
		router.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		payload := mDecode(t, rec)
		data, _ := payload["data"].(map[string]any)
		for _, raw := range data["items"].([]any) {
			row, _ := raw.(map[string]any)
			if int64(row["id"].(float64)) == chID {
				spent, _ := row["today_spent"].(map[string]any)
				return spent
			}
		}
		t.Fatalf("channel %d missing from list", chID)
		return nil
	}
	before := readSpend()
	require.Nil(t, before["value"], "no observation: today_spent.value is null, never 0")
	require.NotEmpty(t, before["reason"], "unknown carries a reason")

	// A real refresh result written through the production persistence path.
	store := repository.NewUpMonRefreshStore(upmon, repository.NewAccountRepository(nil, h.db, nil), nil)
	curGen, err := upmon.CurrentRefreshGeneration(ctx, chID)
	require.NoError(t, err)
	balance, today, total := 12.5, 1.25, 9.75
	res := &service.UpMonRefreshResult{
		ChannelID: uint(chID), ChannelType: "sub2api", LeaseOwner: "r13-test", Generation: curGen + 1, AttemptedAt: anchor,
		Balance: &service.UpMonBalanceResult{Balance: &balance, Currency: "USD", SampledAt: anchor},
		Costs:   &service.UpMonCostResult{TodayCost: &today, TotalCost: &total, Currency: "USD"},
	}
	// The refresh service acquires the lease first (which bumps the generation),
	// then persists with the generation it acquired.
	_, acquired, err := upmon.AcquireRefreshLease(ctx, chID, "r13-test", time.Minute)
	require.NoError(t, err)
	require.True(t, acquired)
	applied, gen, err := store.PersistRefresh(ctx, res, curGen+1)
	require.NoError(t, err)
	t.Logf("persist applied=%v generation=%d", applied, gen)
	require.True(t, applied, "a non-empty result must persist")

	var sampleCount, dailyCount int
	require.NoError(t, h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM upmon_samples WHERE channel_id=$1`, chID).Scan(&sampleCount))
	require.NoError(t, h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM upmon_daily WHERE channel_id=$1 AND scope='channel'`, chID).Scan(&dailyCount))
	require.GreaterOrEqual(t, sampleCount, 2, "a balance and a cost sample must be recorded")
	require.Equal(t, 1, dailyCount, "exactly one channel-scope daily row for the day")

	var dailyValue, dailyCurrency, dailyTZ, dailyDay string
	require.NoError(t, h.db.QueryRowContext(ctx, `
		SELECT latest_value::text, currency, timezone, to_char(business_day,'YYYY-MM-DD')
		FROM upmon_daily WHERE channel_id=$1 AND scope='channel'`, chID).
		Scan(&dailyValue, &dailyCurrency, &dailyTZ, &dailyDay))
	require.Equal(t, "1.25", dailyValue)
	require.Equal(t, "USD", dailyCurrency)
	require.Equal(t, "UTC", dailyTZ, "the day row uses the channel's own timezone, not the server's")
	require.Equal(t, day, dailyDay, "the day row is keyed by the channel timezone natural day")

	after := readSpend()
	require.NotNil(t, after["value"], "after the refresh today_spent.value must be readable: %v", after)
	require.Equal(t, "1.25", l10Num(t, after["value"]))
	require.Equal(t, "USD", after["currency"], "today_spent.currency must not be empty")
}

// TestGC320R13ChannelGroupsAndRemoteKeys pins the two detail-panel endpoints the
// UI needs to pick a group for the FIRST pin (the pinned-groups endpoint only
// returns already pinned groups) and to offer a remote key reference:
//
//	GET /api/v1/admin/upstream-monitor/channels/:id/groups
//	GET /api/v1/admin/upstream-monitor/channels/:id/remote-keys
//
// The group list must include unpinned groups with their stable key and rate,
// the remote key list must expose only the masked reference, and a missing
// channel must be 404 rather than an empty list.
//
// Run:
//
//	GOMAXPROCS=2 go test -tags=integration -p 1 -count=1 -v -run '^TestGC320R13ChannelGroups' ./internal/handler/admin
func TestGC320R13ChannelGroupsAndRemoteKeys(t *testing.T) {
	h := mTestHarness(t)
	ctx := context.Background()
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	upmon := repository.NewUpstreamMonitorRepository(h.db)

	channelID := h.mCreateChannel(t, "r13-grp-"+suffix)
	// one active group that stays UNPINNED (must still be listed so the detail
	// panel can pin it for the first time) and one remote key.
	remoteID := time.Now().UnixNano()
	ratio := decimalRequire(t, "0.42")
	group, err := upmon.UpsertRemoteGroup(ctx, repository.UpmonGroupUpsert{
		ChannelID: channelID, RemoteGroupID: &remoteID, Name: "r13-unpinned-" + suffix,
		RawRatio: &ratio, EffectiveBaseRatio: &ratio, RateSource: repository.UpmonRateSourceImportSnapshot,
		ObservedAt: time.Now().UTC(), SourceSystem: "upstream_ops",
	})
	require.NoError(t, err)
	require.False(t, group.Pinned)
	key, err := upmon.UpsertRemoteKey(ctx, repository.UpmonRemoteKeyInput{
		ChannelID: channelID, SourceKey: "r13-key-" + suffix, RemoteKeyID: "9001",
		Name: "r13 key", MaskedRef: "sk-…r13", Status: "active",
	})
	require.NoError(t, err)

	svc := &service.UpMonAdminService{Repo: repository.NewUpMonAdminRepositoryAdapter(upmon, repository.NewUpMonAccountCostSource(nil, h.db, nil))}
	router := gin.New()
	RegisterUpstreamMonitorRoutes(router.Group("/api/v1/admin"), NewUpstreamMonitorHandler(svc))

	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}

	// --- groups: includes the unpinned group with its stable key + rate ---
	rec := get(fmt.Sprintf("/api/v1/admin/upstream-monitor/channels/%d/groups", channelID))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	payload := mDecode(t, rec)
	data, _ := payload["data"].(map[string]any)
	items, _ := data["items"].([]any)
	require.Len(t, items, 1, "the unpinned group must be listed: %s", rec.Body.String())
	row, _ := items[0].(map[string]any)
	require.EqualValues(t, group.ID, row["group_id"])
	require.Equal(t, group.Name, row["name"])
	require.Equal(t, false, row["pinned"])
	require.Equal(t, "active", row["status"])
	require.Equal(t, group.StableKey, row["stable_key"], "the stable key is what an email rule names groups by")
	require.NotEmpty(t, row["revision"])
	require.Equal(t, "0.42", l10Num(t, row["effective_base_ratio"]))

	// Pin through the real PATCH /groups/:id and confirm the detail list sees it
	// change while pinned-groups now also offers it.
	pinBody := fmt.Sprintf(`{"pinned":true,"revision":%d}`, group.Revision)
	req := httptest.NewRequest(http.MethodPatch, fmt.Sprintf("/api/v1/admin/upstream-monitor/groups/%d", group.ID), strings.NewReader(pinBody))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = get(fmt.Sprintf("/api/v1/admin/upstream-monitor/channels/%d/groups", channelID))
	require.Equal(t, http.StatusOK, rec.Code)
	payload = mDecode(t, rec)
	data, _ = payload["data"].(map[string]any)
	items, _ = data["items"].([]any)
	row, _ = items[0].(map[string]any)
	require.Equal(t, true, row["pinned"], "after PATCH the detail list must report the pin")
	require.NotEmpty(t, row["pinned_at"])

	rec = get("/api/v1/admin/upstream-monitor/pinned-groups")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), group.Name, "pinned-groups must now offer the group")

	// --- remote keys: masked reference only ---
	rec = get(fmt.Sprintf("/api/v1/admin/upstream-monitor/channels/%d/remote-keys", channelID))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotContains(t, rec.Body.String(), "cipher", "the key list must never carry ciphertext")
	payload = mDecode(t, rec)
	data, _ = payload["data"].(map[string]any)
	keys, _ := data["items"].([]any)
	require.Len(t, keys, 1)
	keyRow, _ := keys[0].(map[string]any)
	require.EqualValues(t, key.ID, keyRow["id"])
	require.Equal(t, "sk-…r13", keyRow["masked_ref"])
	require.Equal(t, "active", keyRow["status"])

	// --- missing channel is 404, not an empty list ---
	rec = get(fmt.Sprintf("/api/v1/admin/upstream-monitor/channels/%d/groups", 999999999))
	require.Equal(t, http.StatusNotFound, rec.Code, "a missing channel must be reported as 404: %s", rec.Body.String())
	rec = get(fmt.Sprintf("/api/v1/admin/upstream-monitor/channels/%d/remote-keys", 999999999))
	require.Equal(t, http.StatusNotFound, rec.Code, "a missing channel must be reported as 404: %s", rec.Body.String())
}

// TestGC320R13ChannelSettingsPatch pins the channel settings the email/notification
// and detail UI need to persist through PATCH /channels/:id:
// balance_threshold, recharge_multiplier(+mode), tags, subscription_enabled,
// only_created_key_groups_enabled, ignore_announcements. Omitted fields must keep
// their stored value and an explicit null must clear the nullable numeric ones.
func TestGC320R13ChannelSettingsPatch(t *testing.T) {
	h := mTestHarness(t)
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	channelID := h.mCreateChannel(t, "r13-set-"+suffix)

	upmonForHandler := repository.NewUpstreamMonitorRepository(h.db)
	svc := &service.UpMonAdminService{Repo: repository.NewUpMonAdminRepositoryAdapter(upmonForHandler, repository.NewUpMonAccountCostSource(nil, h.db, nil))}
	router := gin.New()
	RegisterUpstreamMonitorRoutes(router.Group("/api/v1/admin"), NewUpstreamMonitorHandler(svc))

	// read current revision via GET detail
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/admin/upstream-monitor/channels/%d", channelID), nil))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	detail := mDecode(t, rec)
	d, _ := detail["data"].(map[string]any)
	rev := int64(d["Revision"].(float64))

	body := fmt.Sprintf(`{"revision":%d,"balance_threshold":"12.5","recharge_multiplier":"0.85","recharge_multiplier_mode":"multiply","tags":["prod","  prod ","vip"],"subscription_enabled":true,"only_created_key_groups_enabled":true,"ignore_announcements":true}`, rev)
	req := httptest.NewRequest(http.MethodPatch, fmt.Sprintf("/api/v1/admin/upstream-monitor/channels/%d", channelID), strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// read back from the real store
	upmon := repository.NewUpstreamMonitorRepository(h.db)
	ch, err := upmon.GetChannel(context.Background(), channelID)
	require.NoError(t, err)
	require.NotNil(t, ch.BalanceThreshold)
	require.Equal(t, "12.5", ch.BalanceThreshold.String())
	require.NotNil(t, ch.RechargeMultiplier)
	require.Equal(t, "0.85", ch.RechargeMultiplier.String())
	require.Equal(t, "multiply", ch.RechargeMultiplierMode)
	require.Equal(t, []string{"prod", "vip"}, ch.Tags, "tags must be trimmed and de-duplicated")
	require.True(t, ch.SubscriptionEnabled)
	require.True(t, ch.OnlyCreatedKeyGroupsEnable)
	require.True(t, ch.IgnoreAnnouncements)

	// omitted fields keep stored values; explicit null clears the nullable numeric
	curRev := ch.Revision
	body = fmt.Sprintf(`{"revision":%d,"balance_threshold":null}`, curRev)
	req = httptest.NewRequest(http.MethodPatch, fmt.Sprintf("/api/v1/admin/upstream-monitor/channels/%d", channelID), strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	ch, err = upmon.GetChannel(context.Background(), channelID)
	require.NoError(t, err)
	require.Nil(t, ch.BalanceThreshold, "explicit null must clear balance_threshold")
	require.NotNil(t, ch.RechargeMultiplier, "omitted recharge_multiplier must be kept")
	require.Equal(t, []string{"prod", "vip"}, ch.Tags, "omitted tags must be kept")
}

func TestUpstreamMonitorProbeBindingBulkCredentialHTTP(t *testing.T) {
	h := mTestHarness(t)
	ctx := context.Background()
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	client := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, h.db)))
	adminAccounts := repository.NewAdminAccountRepository(client, h.db, nil)
	channelID := h.mCreateChannel(t, "bulk-probe-binding-"+suffix)
	group := l10CreateGroup(t, repository.NewUpstreamMonitorRepository(h.db), channelID, "bulk-"+suffix, "0.25")
	protectedID := l10CreateAccount(t, client, "bulk-protected-"+suffix)
	ordinaryID := l10CreateAccount(t, client, "bulk-ordinary-"+suffix)
	// An already verified probe binding exercises the public batch guard.
	_, err := h.db.ExecContext(ctx, `
		INSERT INTO upmon_bindings (account_id, channel_id, group_id, started_at, base_rate_source)
		VALUES ($1, $2, $3, NOW(), $4)
	`, protectedID, channelID, group.ID, service.UpMonProbeSource)
	require.NoError(t, err)
	protected := l10LoadAccount(t, adminAccounts, protectedID)
	ordinary := l10LoadAccount(t, adminAccounts, ordinaryID)
	adminSvc := service.NewAdminService(&config.Config{}, nil, nil, adminAccounts, nil, nil, nil, nil, nil,
		nil, nil, nil, nil, client, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	handler := NewAccountHandler(adminSvc, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/api/v1/admin/accounts/bulk-update", handler.BulkUpdate)
	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/accounts/bulk-update", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	for _, field := range []string{"api_key", "base_url"} {
		t.Run(field, func(t *testing.T) {
			rec := post(fmt.Sprintf(`{"account_ids":[%d,%d],"name":"must-roll-back","credentials":{%q:"https://wrong.example.test"}}`,
				ordinaryID, protectedID, field))
			require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
			require.Equal(t, "UPSTREAM_MONITOR_PROBE_BINDING_IDENTITY_CHANGED", mDecode(t, rec)["reason"])
			for _, before := range []*service.Account{protected, ordinary} {
				after := l10LoadAccount(t, adminAccounts, before.ID)
				require.Equal(t, before.Name, after.Name)
				require.Equal(t, before.Credentials, after.Credentials)
			}
		})
	}

	rec := post(fmt.Sprintf(`{"account_ids":[%d],"name":"allowed","credentials":{"base_url":%q,"model_mapping":{"test":"test"}}}`,
		protectedID, protected.GetCredential("base_url")+"/v1"))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "allowed", l10LoadAccount(t, adminAccounts, protectedID).Name)
	rec = post(fmt.Sprintf(`{"account_ids":[%d],"credentials":{"api_key":"rotated-ordinary-key","base_url":"https://other.example.test"}}`,
		ordinaryID))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "rotated-ordinary-key", l10LoadAccount(t, adminAccounts, ordinaryID).GetCredential("api_key"))
}
