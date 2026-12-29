//go:build integration

package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	dbent "github.com/Wei-Shaw/sub2api/ent"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

func TestGC320R16ChannelHTTP(t *testing.T) {
	h := mTestHarness(t)
	ctx := context.Background()
	enc, err := repository.NewAESEncryptor(&config.Config{Totp: config.TotpConfig{EncryptionKey: strings.Repeat("12", 32)}})
	require.NoError(t, err)
	repo := repository.NewUpstreamMonitorRepository(h.db)
	ops := repository.NewUpMonAdminOpsAdapter(repo, enc)
	refresh := &service.UpMonRefreshService{Store: repository.NewUpMonRefreshStore(repo, nil, enc), Lease: repository.NewUpMonRepoLease(repo)}
	svc := &service.UpMonAdminService{Repo: repository.NewUpMonAdminRepositoryAdapter(repo, nil), Ops: ops, Refresh: refresh}
	server := httptest.NewServer(r15Router(t, svc))
	defer server.Close()
	const root = "/api/v1/admin/upstream-monitor/channels"
	const username = "r16-private@example.invalid"
	const displayName = "R16 binding site"
	call := func(method, path string, body any, want int) map[string]any {
		t.Helper()
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		req, err := http.NewRequest(method, server.URL+path, bytes.NewReader(raw))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := server.Client().Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		var result map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&result))
		summary := fmt.Sprint(result)
		for _, private := range []string{"r16-secret", "cipher_text", username, "m10-monitor@example.invalid", "m10-access-token", "m10-refresh-token"} {
			require.False(t, strings.Contains(summary, private), "response exposed private fixture data")
		}
		require.Equal(t, want, resp.StatusCode, summary)
		t.Log(method, path, resp.StatusCode)
		if want != http.StatusOK {
			return result
		}
		return result["data"].(map[string]any)
	}
	upstream := &m10Sub2Upstream{remoteGroupID: 77, groupName: "r16-group", groupRate: 0.25}
	mux := http.NewServeMux()
	mux.Handle("/", upstream.handler())
	// After clearing the local override, the upstream must supply the rate
	// that makes the shared key's debit a verified USD amount.
	mux.HandleFunc("/api/v1/payment/checkout-info", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"balance_recharge_multiplier": 1}})
	})
	var keyListHits atomic.Int32
	var reviseDuringKeyRead atomic.Int64
	mux.HandleFunc("/api/v1/keys", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer m10-access-token" {
			w.WriteHeader(403)
			return
		}
		keyListHits.Add(1)
		items := []map[string]any{{"id": 501, "group_id": 77, "group": map[string]any{"name": "r16-group"}, "key": "sk-r16-secret-1234", "name": "r16-public", "status": "active"}}
		if channelID := reviseDuringKeyRead.Swap(0); channelID != 0 {
			if _, err := h.db.ExecContext(r.Context(), "UPDATE upmon_channels SET revision=revision+1 WHERE id=$1", channelID); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			items = items[:0]
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"items": items, "total": len(items)}})
	})
	var keyHits atomic.Int32
	mux.HandleFunc("/api/v1/usage/stats", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("api_key_id") == "" {
			upstream.handler().ServeHTTP(w, r)
			return
		}
		if q.Get("api_key_id") != "501" || q.Get("timezone") != "UTC" || q.Get("start_date") == "" || q.Get("start_date") != q.Get("end_date") {
			w.WriteHeader(400)
			return
		}
		keyHits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"total_actual_cost": 0.53}})
	})
	mux.HandleFunc("/api/v1/announcements", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": []map[string]any{{"id": 9100, "title": "R16 new", "content": "R16 live"}}})
	})
	remote := httptest.NewServer(mux)
	defer remote.Close()
	name := fmt.Sprintf("r16-%d", time.Now().UnixNano())
	body := map[string]any{"name": name, "display_name": displayName, "username": username, "type": "sub2api", "site_url": remote.URL, "currency": "", "timezone": "UTC", "monitor_enabled": true, "credential": "r16-secret-a"}
	body["tags"] = []string{"qa", "qa"}
	body["balance_threshold"] = "3.125"
	body["recharge_multiplier"] = "1.5"
	body["recharge_multiplier_mode"] = "multiply"
	body["subscription_enabled"] = true
	body["ignore_announcements"] = true
	body["only_created_key_groups_enabled"] = true
	body["refresh_interval_seconds"] = 42
	created := call("POST", root, body, 200)
	require.Equal(t, "pending", created["RefreshStatus"])
	require.EqualValues(t, 42, created["EffectiveRefreshIntervalSeconds"])
	require.NotEmpty(t, created["NextRefreshAt"])
	id := int64(created["ID"].(float64))
	path := fmt.Sprintf("%s/%d", root, id)
	readSecret := func(want string) string {
		t.Helper()
		cred, err := repo.GetChannelCredential(ctx, id)
		require.NoError(t, err)
		require.NotContains(t, cred.CipherText, "r16-secret")
		got, err := enc.Decrypt(cred.CipherText)
		require.NoError(t, err)
		require.Equal(t, want, got)
		ch, err := repo.GetChannel(ctx, id)
		require.NoError(t, err)
		require.Equal(t, cred.Ref, ch.CredentialRef)
		return cred.CipherText
	}
	saved := call("GET", path, nil, 200)
	require.Equal(t, []any{"qa"}, saved["Tags"])
	require.Equal(t, "3.125", saved["BalanceThreshold"])
	require.Equal(t, "1.5", saved["RechargeMultiplier"])
	require.Equal(t, "multiply", saved["RechargeMultiplierMode"])
	require.Equal(t, true, saved["IgnoreAnnouncements"])
	require.Equal(t, true, saved["SubscriptionEnabled"])
	require.Equal(t, true, saved["OnlyCreatedKeyGroupsEnable"])
	require.EqualValues(t, 42, saved["RefreshIntervalSeconds"])
	ciphertext := readSecret("r16-secret-a")
	_, err = h.db.ExecContext(ctx, `UPDATE upmon_channels SET last_error=$2 WHERE id=$1`, id, "upstream session_invalid (status 401): r16-secret-legacy-echo")
	require.NoError(t, err)
	blank := call("PATCH", path, map[string]any{"revision": created["Revision"], "credential": "  ", "credential_mode": "token", "notes": "retained", "refresh_interval_seconds": nil, "ignore_announcements": false, "recharge_multiplier": nil}, 200)
	require.Nil(t, blank["RefreshIntervalSeconds"])
	require.Nil(t, blank["RechargeMultiplier"])
	require.EqualValues(t, 300, blank["EffectiveRefreshIntervalSeconds"])
	require.Equal(t, "failed", blank["RefreshStatus"])
	require.Equal(t, "upstream session_invalid (status 401)", blank["LastError"])
	require.Equal(t, blank["LastError"], call("GET", path, nil, 200)["LastError"])
	require.Equal(t, ciphertext, readSecret("r16-secret-a"))
	require.Equal(t, "password", call("GET", path+"/credential", nil, 200)["credential_mode"])
	call("PATCH", path, map[string]any{"revision": created["Revision"], "credential": "r16-secret-b"}, 409)
	require.Equal(t, ciphertext, readSecret("r16-secret-a"))
	call("PATCH", path, map[string]any{"revision": blank["Revision"], "credential": "r16-secret-b", "credential_mode": "bad"}, 400)
	require.Equal(t, ciphertext, readSecret("r16-secret-a"))
	// A failure after the channel write must roll back both creates and edits.
	// Build a separate handler for missing encryption dependencies.
	badSvc := *svc
	badSvc.Ops = repository.NewUpMonAdminOpsAdapter(repo, nil)
	badServer := httptest.NewServer(r15Router(t, &badSvc))
	defer badServer.Close()
	normalServer := server
	server = badServer
	body["username"] = name + "-rollback"
	call("POST", root, body, 503)
	call("PATCH", path, map[string]any{"revision": blank["Revision"], "notes": "rollback", "credential": "r16-secret-b"}, 503)
	var count int
	require.NoError(t, h.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM upmon_channels WHERE username=$1", body["username"]).Scan(&count))
	require.Zero(t, count)
	require.Equal(t, "retained", call("GET", path, nil, 200)["Notes"])
	server = normalServer
	call("PATCH", path, map[string]any{"revision": blank["Revision"], "credential": "r16-secret-b", "credential_mode": "token"}, 200)
	require.NotEqual(t, ciphertext, readSecret("r16-secret-b"))
	require.Equal(t, true, call("POST", path+"/test-login", nil, 200)["ok"])
	require.Zero(t, upstream.loginHits.Load(), "a token must never be sent to the password endpoint")
	require.EqualValues(t, 1, upstream.meHits.Load())
	call("POST", path+"/clear-login-info", nil, 200)
	require.Equal(t, false, call("POST", path+"/test-login", nil, 200)["ok"])
	call("PUT", path+"/credential", map[string]any{"credential": "r16-secret-c", "credential_mode": "password"}, 200)

	sites := call("GET", "/api/v1/admin/upstream-monitor/binding-channels", nil, 200)["items"]
	require.Contains(t, sites, map[string]any{"id": created["ID"], "name": displayName})
	require.Empty(t, call("GET", path+"/remote-keys", nil, 200)["items"])
	require.Zero(t, keyListHits.Load())
	beforeOptions := call("GET", path, nil, 200)
	firstOptions := call("POST", path+"/binding-options", nil, 200)
	require.Equal(t, false, firstOptions["cached"])
	require.Equal(t, created["ID"], firstOptions["channel_id"])
	require.Equal(t, beforeOptions["Revision"], firstOptions["channel_revision"])
	require.NotEmpty(t, firstOptions["observed_at"])
	require.Empty(t, firstOptions["groups"])
	firstKeys := firstOptions["keys"].([]any)
	require.Len(t, firstKeys, 1)
	firstKey := firstKeys[0].(map[string]any)
	require.Equal(t, "r16-public", firstKey["name"])
	require.Equal(t, "***1234", firstKey["masked_ref"])
	require.EqualValues(t, 1, keyListHits.Load())
	require.EqualValues(t, 1, upstream.loginHits.Load())
	require.Zero(t, upstream.costsHits.Load())
	afterOptions := call("GET", path, nil, 200)
	for _, field := range []string{"Revision", "RefreshStatus", "LastCheckedAt", "LastSuccessAt"} {
		require.Equal(t, beforeOptions[field], afterOptions[field], field)
	}

	for _, rate := range []float64{0.25, 0.75, 0.75} {
		upstream.mu.Lock()
		upstream.groupRate = rate
		upstream.mu.Unlock()
		outcome := call("POST", path+"/refresh", nil, 200)
		require.Equal(t, true, outcome["applied"], outcome)
		require.Empty(t, outcome["last_error"], outcome)
	}
	require.EqualValues(t, 1, upstream.loginHits.Load(), "refreshes should reuse an authenticated session for the same revision")
	changes := call("GET", path+"/rate-changes", nil, 200)
	require.EqualValues(t, 1, changes["total"])
	row := changes["items"].([]any)[0].(map[string]any)
	require.Equal(t, "r16-group", row["model_name"])
	require.EqualValues(t, 0.25, row["old_ratio"])
	require.EqualValues(t, 0.75, row["new_ratio"])
	require.NoError(t, h.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM upmon_events WHERE channel_id=$1 AND event_type='rate_changed'", id).Scan(&count))
	require.Equal(t, 1, count)
	stored := call("GET", path+"/announcements?live=0", nil, 200)
	require.EqualValues(t, 1, stored["total"])

	options := call("POST", path+"/binding-options", nil, 200)
	require.Equal(t, false, options["cached"])
	require.Equal(t, beforeOptions["Revision"], options["channel_revision"])
	require.EqualValues(t, 1, upstream.loginHits.Load())
	optionGroups := options["groups"].([]any)
	require.Len(t, optionGroups, 1)
	optionGroup := optionGroups[0].(map[string]any)
	require.Equal(t, "r16-group", optionGroup["name"])
	require.Equal(t, "active", optionGroup["status"])
	require.Equal(t, false, optionGroup["pinned"])
	require.Equal(t, "0.75", optionGroup["effective_base_ratio"])
	require.EqualValues(t, 0.75, optionGroup["account_rate_multiplier"])
	optionKey := map[string]any{
		"id": firstKey["id"], "channel_id": created["ID"], "name": "r16-public", "masked_ref": "***1234", "status": "active",
		"group_id": optionGroup["group_id"], "group_key": "rid:77",
	}
	require.Equal(t, []any{optionKey}, options["keys"])

	reads := keyListHits.Load()
	const leaseOwner = "r16-binding-test"
	generation, acquired, err := repo.AcquireRefreshLease(ctx, id, leaseOwner, time.Minute)
	require.NoError(t, err)
	require.True(t, acquired)
	busy := call("POST", path+"/binding-options", nil, 200)
	require.NoError(t, repo.ReleaseRefreshLease(ctx, id, leaseOwner, generation))
	require.Equal(t, reads, keyListHits.Load())
	require.Equal(t, true, busy["cached"])
	require.Equal(t, "unavailable", busy["reason"])
	require.Equal(t, options["keys"], busy["keys"])
	require.Equal(t, options["observed_at"], busy["observed_at"])

	// A complete empty list under the old revision would remove the existing Key.
	reviseDuringKeyRead.Store(id)
	stale := call("POST", path+"/binding-options", nil, 200)
	require.Equal(t, reads+1, keyListHits.Load())
	require.Equal(t, true, stale["cached"])
	require.Equal(t, "unavailable", stale["reason"])
	require.Equal(t, options["channel_revision"].(float64)+1, stale["channel_revision"])
	require.Equal(t, options["keys"], stale["keys"])
	require.Equal(t, options["observed_at"], stale["observed_at"])

	call("POST", path+"/disable", nil, 200)
	call("POST", path+"/refresh", nil, 400)
	require.EqualValues(t, 1, upstream.loginHits.Load())
	call("POST", path+"/enable", nil, 200)
	keys := call("GET", path+"/remote-keys", nil, 200)["items"].([]any)
	require.Equal(t, reads+1, keyListHits.Load())
	require.Len(t, keys, 1)
	item := keys[0].(map[string]any)
	require.Equal(t, optionKey["id"], item["id"])
	require.Equal(t, "r16-public", item["name"])
	require.NotEmpty(t, item["masked_ref"])
	var masked string
	require.NoError(t, h.db.QueryRowContext(ctx, "SELECT masked_ref FROM upmon_remote_keys WHERE channel_id=$1 AND remote_key_id='501'", id).Scan(&masked))
	require.Equal(t, item["masked_ref"], masked)
	require.Zero(t, keyHits.Load())
	groups := call("GET", path+"/groups", nil, 200)["items"].([]any)
	require.Len(t, groups, 1)
	group := groups[0].(map[string]any)
	require.Equal(t, optionGroup["group_id"], group["group_id"])
	require.Equal(t, optionGroup["revision"], group["revision"])
	pin := call("PATCH", fmt.Sprintf("/api/v1/admin/upstream-monitor/groups/%.0f", group["group_id"]), map[string]any{"revision": group["revision"], "pinned": true}, 200)
	client := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, h.db)))
	accounts := repository.NewAdminAccountRepository(client, h.db, nil)
	for _, suffix := range []string{"-a", "-b"} {
		accountID := l10CreateAccount(t, client, name+suffix)
		account := l10LoadAccount(t, accounts, accountID)
		require.NoError(t, accounts.UpdateWithAccountBillingSettings(ctx, account, service.AccountBillingSettingsUpdate{
			Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{
				GroupID: int64(group["group_id"].(float64)), Revision: int64(pin["revision"].(float64)), RemoteKeyRef: fmt.Sprintf("local:%.0f", item["id"]),
			}},
		}))
	}
	call("POST", path+"/refresh", nil, 200)
	require.EqualValues(t, 1, keyHits.Load())
	bindings := call("GET", path+"/bindings?timezone=Asia%2FShanghai", nil, 200)
	require.Equal(t, "UTC", bindings["business_timezone"])
	summary := bindings["upstream_summary"].(map[string]any)
	require.Equal(t, "0.53", summary["today"])
	require.Equal(t, "USD", summary["currency"])
	for _, row := range bindings["rows"].([]any) {
		require.Equal(t, "USD", row.(map[string]any)["upstream_currency"])
	}
	var daily float64
	require.NoError(t, h.db.QueryRowContext(ctx, "SELECT latest_value FROM upmon_daily WHERE channel_id=$1 AND scope='channel' AND business_day=(now() AT TIME ZONE 'UTC')::date", id).Scan(&daily))
	require.Equal(t, "1.75", l10Num(t, daily), "read the selected day, dashboard reports 1.25 on another timezone")
	require.EqualValues(t, 1, summary["shared_key_count"])
	require.NoError(t, h.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM upmon_daily WHERE channel_id=$1 AND scope='remote_key' AND latest_value=0.53", id).Scan(&count))
	require.Equal(t, 1, count)
	body["type"] = "newapi"
	other := call("POST", root, body, 200)
	otherPath := fmt.Sprintf("%s/%.0f", root, other["ID"])
	unavailable := call("GET", otherPath+"/subscription-usage", nil, 503)
	require.Equal(t, "UPSTREAM_MONITOR_UNAVAILABLE", unavailable["error"])
	require.Contains(t, unavailable["message"], "newapi")
	call("DELETE", otherPath, nil, 200)
	call("DELETE", path, nil, 200)
}

func TestGC320R16TokenRotationSurvivesWorkerRestart(t *testing.T) {
	h := mTestHarness(t)
	ctx := context.Background()
	enc, err := repository.NewAESEncryptor(&config.Config{Totp: config.TotpConfig{EncryptionKey: strings.Repeat("12", 32)}})
	require.NoError(t, err)
	const oldAccess, oldRefresh = "r16-expired-token-fixture", "r16-refresh-token-fixture"
	const newAccess, newRefresh = "r16-rotated-token-fixture", "r16-rotated-refresh-fixture"
	oldPair := fmt.Sprintf(`{"access_token":%q,"refresh_token":%q}`, oldAccess, oldRefresh)
	newPair := fmt.Sprintf(`{"access_token":%q,"refresh_token":%q}`, newAccess, newRefresh)
	var exchanges atomic.Int32
	mux := http.NewServeMux()
	upstream := (&m10Sub2Upstream{remoteGroupID: 77, groupName: "rotation", groupRate: 0.5}).handler()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+newAccess || exchanges.Load() != 1 {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = fmt.Fprintf(w, `{"code":401,"message":%q}`, oldAccess)
			return
		}
		upstream.ServeHTTP(w, r)
	})
	mux.HandleFunc("/api/v1/auth/refresh", func(w http.ResponseWriter, r *http.Request) {
		var input map[string]string
		if json.NewDecoder(r.Body).Decode(&input) != nil || input["refresh_token"] != oldRefresh || !exchanges.CompareAndSwap(0, 1) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = fmt.Fprintf(w, `{"code":0,"data":%s}`, newPair)
	})
	remote := httptest.NewServer(mux)
	defer remote.Close()
	newWorker := func() *gin.Engine {
		repo := repository.NewUpstreamMonitorRepository(h.db)
		return r15Router(t, &service.UpMonAdminService{
			Repo: repository.NewUpMonAdminRepositoryAdapter(repo, nil),
			Ops:  repository.NewUpMonAdminOpsAdapter(repo, enc),
			Refresh: &service.UpMonRefreshService{
				Store: repository.NewUpMonRefreshStore(repo, nil, enc),
				Lease: repository.NewUpMonRepoLease(repo),
			},
		})
	}
	worker := newWorker()
	call := func(method, path string, body any) map[string]any {
		t.Helper()
		code, payload, raw := r15Do(t, worker, method, path, body)
		for _, credential := range []string{oldAccess, oldRefresh, newAccess, newRefresh} {
			require.False(t, strings.Contains(raw, credential), "response exposed a token")
		}
		require.Equal(t, http.StatusOK, code, raw)
		return r15Data(t, payload, raw)
	}
	const root = "/api/v1/admin/upstream-monitor/channels"
	created := call(http.MethodPost, root, map[string]any{
		"name": "r16-token-rotation", "type": "sub2api", "site_url": remote.URL, "timezone": "UTC",
		"monitor_enabled": true, "ignore_announcements": true, "credential": oldPair, "credential_mode": "token",
	})
	id := int64(created["ID"].(float64))
	repo := repository.NewUpstreamMonitorRepository(h.db)
	t.Cleanup(func() { _ = repo.DeleteChannel(ctx, id) })
	path := fmt.Sprintf("%s/%d", root, id)
	before, err := repo.GetChannelCredential(ctx, id)
	require.NoError(t, err)
	probe := call(http.MethodPost, path+"/test-login", nil)
	require.Equal(t, false, probe["ok"])
	require.Equal(t, "session_invalid", probe["kind"])
	require.Equal(t, "upstream session_invalid (status 401)", probe["message"])
	require.Zero(t, exchanges.Load())
	unchanged, err := repo.GetChannelCredential(ctx, id)
	require.NoError(t, err)
	require.Equal(t, before.CipherText, unchanged.CipherText)
	outcome := call(http.MethodPost, path+"/refresh", nil)
	require.Equal(t, true, outcome["applied"])
	require.Equal(t, "success", outcome["refresh_status"], outcome)
	require.EqualValues(t, 1, exchanges.Load())
	stored, err := repo.GetChannelCredential(ctx, id)
	require.NoError(t, err)
	plain, err := enc.Decrypt(stored.CipherText)
	require.NoError(t, err)
	require.JSONEq(t, newPair, plain)
	require.Equal(t, created["Revision"], call(http.MethodGet, path, nil)["Revision"])
	worker = newWorker()
	require.Equal(t, true, call(http.MethodPost, path+"/test-login", nil)["ok"])
	require.Equal(t, "success", call(http.MethodPost, path+"/refresh", nil)["refresh_status"])
	require.EqualValues(t, 1, exchanges.Load())
}

// Simulate an expired lease with two overlapping requests from one instance.
func TestGC320R16LeaseTakeover(t *testing.T) {
	h := mTestHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	repo := repository.NewUpstreamMonitorRepository(h.db)
	started := make(chan int, 2)
	release := []chan struct{}{make(chan struct{}), make(chan struct{})}
	var hits atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(hits.Add(1)) - 1
		if n < 2 {
			started <- n
			select {
			case <-release[n]:
			case <-ctx.Done():
				return
			}
		}
		w.WriteHeader(401)
	}))
	defer remote.Close()
	defer cancel()
	ch, err := repo.CreateChannel(ctx, repository.UpmonChannelInput{Name: "lease", Type: "sub2api", SiteURL: remote.URL, MonitorEnabled: true})
	require.NoError(t, err)
	defer repo.DeleteChannel(context.Background(), ch.ID)
	enc, err := repository.NewAESEncryptor(&config.Config{Totp: config.TotpConfig{EncryptionKey: strings.Repeat("12", 32)}})
	require.NoError(t, err)
	_, err = repository.NewUpMonAdminOpsAdapter(repo, enc).StoreCredential(ctx, ch.ID, "token", "r16-lease-fixture")
	require.NoError(t, err)
	ch, err = repo.GetChannel(ctx, ch.ID)
	require.NoError(t, err)
	refresh := &service.UpMonRefreshService{Store: repository.NewUpMonRefreshStore(repo, nil, enc), Lease: repository.NewUpMonRepoLease(repo), Owner: "same-instance"}
	done := make(chan *service.UpMonRefreshResult, 2)
	run := func() { result, _, _ := refresh.RefreshChannel(ctx, uint(ch.ID)); done <- result }
	start := func() string {
		t.Helper()
		go run()
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		var owner string
		require.NoError(t, h.db.QueryRowContext(ctx, "SELECT lease_owner FROM upmon_refresh_leases WHERE channel_id=$1", ch.ID).Scan(&owner))
		return owner
	}
	first := start()
	_, err = h.db.ExecContext(ctx, "UPDATE upmon_refresh_leases SET lease_until=NOW()-interval '1 second' WHERE channel_id=$1", ch.ID)
	require.NoError(t, err)
	second := start()
	require.NotEqual(t, first, second)
	close(release[0])
	old := <-done
	require.NotNil(t, old)
	require.False(t, old.Applied)
	_, acquired, err := repo.AcquireRefreshLease(ctx, ch.ID, "third", time.Minute)
	require.NoError(t, err)
	require.False(t, acquired)
	disabled := false
	_, err = repo.UpdateChannel(ctx, ch.ID, ch.Revision, repository.UpmonChannelPatch{MonitorEnabled: &disabled})
	require.NoError(t, err)
	close(release[1])
	current := <-done
	require.NotNil(t, current)
	require.False(t, current.Applied)
	stored, err := repo.GetChannel(ctx, ch.ID)
	require.NoError(t, err)
	require.Nil(t, stored.LastCheckedAt)
}

func TestGC320K07LeaseReadBeforeAcquire(t *testing.T) {
	h := mTestHarness(t)
	ctx := context.Background()
	repo := repository.NewUpstreamMonitorRepository(h.db)
	var expire atomic.Bool
	var id int64
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if expire.Load() {
			_, err := h.db.ExecContext(ctx, "UPDATE upmon_refresh_leases SET lease_until=NOW()-interval '1 second' WHERE channel_id=$1", id)
			if err != nil {
				t.Error(err)
			}
		}
		w.WriteHeader(401)
	}))
	defer remote.Close()
	ch, err := repo.CreateChannel(ctx, repository.UpmonChannelInput{Name: "delayed", Type: "sub2api", SiteURL: remote.URL, MonitorEnabled: true})
	require.NoError(t, err)
	id = ch.ID
	defer repo.DeleteChannel(ctx, id)
	enc, err := repository.NewAESEncryptor(&config.Config{Totp: config.TotpConfig{EncryptionKey: strings.Repeat("12", 32)}})
	require.NoError(t, err)
	_, err = repository.NewUpMonAdminOpsAdapter(repo, enc).StoreCredential(ctx, ch.ID, "token", "r16-expiring-fixture")
	require.NoError(t, err)
	store := repository.NewUpMonRefreshStore(repo, nil, enc)
	refresh := &service.UpMonRefreshService{Store: store, Lease: repository.NewUpMonRepoLease(repo)}
	for i := 0; i < 2; i++ {
		res, _, err := refresh.RefreshChannel(ctx, uint(id))
		require.NoError(t, err)
		require.True(t, res.Applied, "attempt %d acquires the newest generation", i+1)
	}
	expire.Store(true)
	res, _, err := refresh.RefreshChannel(ctx, uint(id))
	require.NoError(t, err)
	require.False(t, res.Applied, "expired lease without a successor")
}
