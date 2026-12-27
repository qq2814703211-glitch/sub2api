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
		require.NotContains(t, summary, "r16-secret")
		require.NotContains(t, summary, "cipher_text")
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
	mux.HandleFunc("/api/v1/keys", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer m10-access-token" {
			w.WriteHeader(403)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"items": []map[string]any{{"id": 501, "group_id": 77, "group": map[string]any{"name": "r16-group"}, "key": "sk-r16-secret-1234", "name": "r16-public", "status": "active"}}, "total": 1}})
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
	body := map[string]any{"name": name, "username": name, "type": "sub2api", "site_url": remote.URL, "currency": "", "timezone": "UTC", "monitor_enabled": true, "credential": "r16-secret-a"}
	body["tags"] = []string{"qa", "qa"}
	body["balance_threshold"] = "3.125"
	body["recharge_multiplier"] = "1.5"
	body["recharge_multiplier_mode"] = "multiply"
	body["subscription_enabled"] = true
	body["ignore_announcements"] = true
	body["only_created_key_groups_enabled"] = true
	body["refresh_interval_seconds"] = 42
	created := call("POST", root, body, 200)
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
	blank := call("PATCH", path, map[string]any{"revision": created["Revision"], "credential": "  ", "credential_mode": "token", "notes": "retained", "refresh_interval_seconds": nil, "ignore_announcements": false, "recharge_multiplier": nil}, 200)
	require.Nil(t, call("GET", path, nil, 200)["RefreshIntervalSeconds"])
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
	for _, rate := range []float64{0.25, 0.75, 0.75} {
		upstream.mu.Lock()
		upstream.groupRate = rate
		upstream.mu.Unlock()
		outcome := call("POST", path+"/refresh", nil, 200)
		require.Equal(t, true, outcome["applied"], outcome)
		require.Empty(t, outcome["last_error"], outcome)
	}
	require.EqualValues(t, 3, upstream.loginHits.Load())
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
	call("POST", path+"/disable", nil, 200)
	call("POST", path+"/refresh", nil, 400)
	require.EqualValues(t, 3, upstream.loginHits.Load())
	call("POST", path+"/enable", nil, 200)
	keys := call("GET", path+"/remote-keys", nil, 200)["items"].([]any)
	require.Len(t, keys, 1)
	item := keys[0].(map[string]any)
	require.Equal(t, "r16-public", item["name"])
	require.NotEmpty(t, item["masked_ref"])
	var masked string
	require.NoError(t, h.db.QueryRowContext(ctx, "SELECT masked_ref FROM upmon_remote_keys WHERE channel_id=$1 AND remote_key_id='501'", id).Scan(&masked))
	require.Equal(t, item["masked_ref"], masked)
	require.Zero(t, keyHits.Load())
	groups := call("GET", path+"/groups", nil, 200)["items"].([]any)
	require.Len(t, groups, 1)
	group := groups[0].(map[string]any)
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
	refresh := &service.UpMonRefreshService{Store: repository.NewUpMonRefreshStore(repo, nil, nil), Lease: repository.NewUpMonRepoLease(repo), Owner: "same-instance"}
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

// List and acquire can be separated by a complete refresh on another instance.
type staleChannelList struct {
	service.UpMonRefreshStore
	initial []service.UpMonRefreshChannel
}

func (s staleChannelList) ListMonitorEnabledForRefresh(context.Context) ([]service.UpMonRefreshChannel, error) {
	return s.initial, nil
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
	store := repository.NewUpMonRefreshStore(repo, nil, nil)
	initial, err := store.ListMonitorEnabledForRefresh(ctx)
	require.NoError(t, err)
	refresh := &service.UpMonRefreshService{Store: staleChannelList{store, initial}, Lease: repository.NewUpMonRepoLease(repo)}
	for i := 0; i < 2; i++ {
		res, _, err := refresh.RefreshChannel(ctx, uint(id))
		require.NoError(t, err)
		require.True(t, res.Applied, "attempt %d read before acquisition", i+1)
	}
	expire.Store(true)
	refresh.Store = store
	res, _, err := refresh.RefreshChannel(ctx, uint(id))
	require.NoError(t, err)
	require.False(t, res.Applied, "expired lease without a successor")
}
