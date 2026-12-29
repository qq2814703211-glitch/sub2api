//go:build integration

package admin

// R15 acceptance (GloryCode 0.3.20, lane monitor-api-gap, t_a078a4f0):
// the O/P management HTTP blocked in mingjing round 1 (#2478) blocker 3:
// provider credential safe write + omitted/blank preservation, live login test,
// clear-login-info, announcements (live fetch -> upmon_events -> paged read),
// rate-change history, subscription usage, enable/disable.
//
// Every route is exercised over real local HTTP against a controlled Sub2API
// upstream (httptest, atomic hit counters) with the production connector, and
// every write is read back from the isolated PostgreSQL. No external call is
// made; the upstream host is 127.0.0.1.
//
// Run:
//   GOMAXPROCS=2 go test -tags=integration -p 1 -count=1 -v -run '^TestGC320R15' ./internal/handler/admin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

type r15Sub2Upstream struct {
	loginHits         atomic.Int64
	announcementHits  atomic.Int64
	subscriptionHits  atomic.Int64
	lastLoginPassword atomic.Value
}

func (u *r15Sub2Upstream) handler() http.Handler {
	mux := http.NewServeMux()
	write := func(w http.ResponseWriter, data any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "success", "data": data})
	}
	mux.HandleFunc("/api/v1/auth/login", func(w http.ResponseWriter, r *http.Request) {
		u.loginHits.Add(1)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if pw, ok := body["password"].(string); ok {
			u.lastLoginPassword.Store(pw)
		}
		write(w, map[string]any{
			"access_token":  "r15-access-token",
			"refresh_token": "r15-refresh-token",
			"expires_in":    3600,
		})
	})
	mux.HandleFunc("/api/v1/announcements", func(w http.ResponseWriter, r *http.Request) {
		u.announcementHits.Add(1)
		if r.Header.Get("Authorization") != "Bearer r15-access-token" {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 401, "message": "not authenticated"})
			return
		}
		write(w, []map[string]any{
			{
				"id": 9001, "title": "R15 maintenance", "content": "window 02:00-03:00 UTC",
				"notify_mode": "info", "starts_at": "2026-06-10T00:00:00Z",
				"created_at": "2026-06-09T00:00:00Z", "updated_at": "2026-06-09T12:00:00Z",
			},
			{
				"id": 9002, "title": "R15 price note", "content": "no change",
				"notify_mode": "warning", "starts_at": "2026-06-08T00:00:00Z",
				"created_at": "2026-06-08T00:00:00Z", "updated_at": "2026-06-08T00:00:00Z",
			},
		})
	})
	mux.HandleFunc("/api/v1/subscriptions/progress", func(w http.ResponseWriter, r *http.Request) {
		u.subscriptionHits.Add(1)
		write(w, []map[string]any{{
			"subscription": map[string]any{
				"id": 31, "group_id": 77, "status": "active",
				"starts_at": "2026-06-01T00:00:00Z", "expires_at": "2026-07-01T00:00:00Z",
			},
			"progress": map[string]any{
				"id": 31, "group_name": "r15-pro", "status": "active", "expires_in_days": 21,
				"expires_at": "2026-07-01T00:00:00Z",
				"daily": map[string]any{
					"limit_usd": 10.0, "used_usd": 4.0, "remaining_usd": 6.0,
					"percentage": 40.0, "window_start": "2026-06-10T00:00:00Z",
					"resets_at": "2026-06-11T00:00:00Z", "resets_in_seconds": 3600,
				},
				"weekly": map[string]any{"limit_usd": 50.0, "used_usd": 10.0, "remaining_usd": 40.0, "percentage": 20.0},
			},
		}})
	})
	return mux
}

func r15Router(t *testing.T, svc *service.UpMonAdminService) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	router := gin.New()
	RegisterUpstreamMonitorRoutes(router.Group("/api/v1/admin"), NewUpstreamMonitorHandler(svc))
	return router
}

func r15Do(t *testing.T, router *gin.Engine, method, path string, body any) (int, map[string]any, string) {
	t.Helper()
	var reader *strings.Reader
	if body == nil {
		reader = strings.NewReader("")
	} else {
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		reader = strings.NewReader(string(raw))
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	var payload map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &payload)
	return rec.Code, payload, rec.Body.String()
}

func r15Data(t *testing.T, payload map[string]any, raw string) map[string]any {
	t.Helper()
	data, _ := payload["data"].(map[string]any)
	require.NotNil(t, data, "data payload missing: %s", raw)
	return data
}

func TestGC320R15AdminOpsHTTP(t *testing.T) {
	h := mTestHarness(t)
	ctx := context.Background()
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())

	enc, err := repository.NewAESEncryptor(&config.Config{Totp: config.TotpConfig{EncryptionKey: strings.Repeat("42", 32)}})
	require.NoError(t, err)
	upmon := repository.NewUpstreamMonitorRepository(h.db)
	ops := repository.NewUpMonAdminOpsAdapter(upmon, enc)
	adminAdapter := repository.NewUpMonAdminRepositoryAdapter(upmon, nil)
	svc := &service.UpMonAdminService{
		Repo:         adminAdapter,
		Ops:          ops,
		ConnectorFor: service.UpMonConnectorFor,
	}
	router := r15Router(t, svc)

	up := &r15Sub2Upstream{}
	srv := httptest.NewServer(up.handler())
	t.Cleanup(srv.Close)

	ch, err := upmon.CreateChannel(ctx, repository.UpmonChannelInput{
		Name:           "r15-ops-" + suffix,
		Type:           "sub2api",
		SiteURL:        srv.URL,
		Username:       "r15-monitor@example.invalid",
		Timezone:       "UTC",
		Currency:       "USD",
		MonitorEnabled: true,
		CredentialMode: "password",
	})
	require.NoError(t, err)
	chID := ch.ID
	base := fmt.Sprintf("/api/v1/admin/upstream-monitor/channels/%d", chID)

	// ── credential: safe write, never echoed, blank/omitted preserves ────────
	code, payload, raw := r15Do(t, router, http.MethodPut, base+"/credential", map[string]any{
		"credential": "r15-super-secret-pw", "credential_mode": "password",
	})
	require.Equal(t, http.StatusOK, code, raw)
	data := r15Data(t, payload, raw)
	require.Equal(t, "wrapped", data["state"])
	require.Equal(t, true, data["has_credential"])
	require.Equal(t, "password", data["credential_mode"])
	require.NotContains(t, raw, "r15-super-secret-pw", "the plaintext must never be echoed")
	require.NotContains(t, raw, "cipher_text", "the ciphertext must never be exposed")

	var cipherText, credState, credMode string
	require.NoError(t, h.db.QueryRowContext(ctx,
		`SELECT cipher_text, state, credential_mode FROM upmon_credentials WHERE channel_id=$1`, chID).
		Scan(&cipherText, &credState, &credMode))
	require.Equal(t, "wrapped", credState)
	require.Equal(t, "password", credMode)
	require.NotEqual(t, "r15-super-secret-pw", cipherText, "the stored credential must be ciphertext, not plaintext")
	plain, err := enc.Decrypt(cipherText)
	require.NoError(t, err)
	require.Equal(t, "r15-super-secret-pw", plain)

	code, payload, raw = r15Do(t, router, http.MethodGet, base+"/credential", nil)
	require.Equal(t, http.StatusOK, code, raw)
	data = r15Data(t, payload, raw)
	require.Equal(t, "wrapped", data["state"])
	require.Equal(t, true, data["has_credential"])
	require.NotContains(t, raw, cipherText, "GET must not return the ciphertext")
	require.NotContains(t, raw, "r15-super-secret-pw")

	// Blank credential -> preserved, stored ciphertext untouched.
	code, payload, raw = r15Do(t, router, http.MethodPut, base+"/credential", map[string]any{"credential": "   "})
	require.Equal(t, http.StatusOK, code, raw)
	data = r15Data(t, payload, raw)
	require.Equal(t, true, data["preserved"], "a blank credential must report preserved: %s", raw)
	require.Equal(t, "wrapped", data["state"])
	var afterBlank string
	require.NoError(t, h.db.QueryRowContext(ctx, `SELECT cipher_text FROM upmon_credentials WHERE channel_id=$1`, chID).Scan(&afterBlank))
	require.Equal(t, cipherText, afterBlank, "a blank credential must not rewrite the stored ciphertext")

	// Omitted credential -> preserved as well.
	code, payload, raw = r15Do(t, router, http.MethodPut, base+"/credential", map[string]any{})
	require.Equal(t, http.StatusOK, code, raw)
	data = r15Data(t, payload, raw)
	require.Equal(t, true, data["preserved"], "an omitted credential must report preserved: %s", raw)
	var afterOmit string
	require.NoError(t, h.db.QueryRowContext(ctx, `SELECT cipher_text FROM upmon_credentials WHERE channel_id=$1`, chID).Scan(&afterOmit))
	require.Equal(t, cipherText, afterOmit)

	// ── test-login: real HTTP login through the production connector ─────────
	code, payload, raw = r15Do(t, router, http.MethodPost, base+"/test-login", nil)
	require.Equal(t, http.StatusOK, code, raw)
	data = r15Data(t, payload, raw)
	require.Equal(t, true, data["ok"], "login test must succeed: %s", raw)
	require.Equal(t, false, data["session_stored"])
	require.Equal(t, int64(1), up.loginHits.Load(), "the login probe must hit the upstream exactly once")
	require.Equal(t, "r15-super-secret-pw", up.lastLoginPassword.Load(), "the probe must use the decrypted stored credential")
	// The monitor schema has no session table at all: a login probe cannot
	// leave a session behind (the refresh path builds its session in memory).
	var sessionTables int
	require.NoError(t, h.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM information_schema.tables WHERE table_schema='public' AND table_name='upmon_sessions'`).Scan(&sessionTables))
	require.Zero(t, sessionTables, "upstream monitor persists no login sessions")

	// ── enable / disable ────────────────────────────────────────────────────
	code, payload, raw = r15Do(t, router, http.MethodPost, base+"/disable", nil)
	require.Equal(t, http.StatusOK, code, raw)
	data = r15Data(t, payload, raw)
	require.Equal(t, false, data["monitor_enabled"])
	var enabled bool
	require.NoError(t, h.db.QueryRowContext(ctx, `SELECT monitor_enabled FROM upmon_channels WHERE id=$1`, chID).Scan(&enabled))
	require.False(t, enabled, "disable must persist monitor_enabled=false")
	code, payload, raw = r15Do(t, router, http.MethodPost, base+"/enable", nil)
	require.Equal(t, http.StatusOK, code, raw)
	require.NoError(t, h.db.QueryRowContext(ctx, `SELECT monitor_enabled FROM upmon_channels WHERE id=$1`, chID).Scan(&enabled))
	require.True(t, enabled, "enable must persist monitor_enabled=true")

	// ── announcements: live fetch -> upmon_events (import-compatible key) ────
	// Pre-seed one announcement as the importer would write it, so the live
	// fetch must not duplicate the existing row.
	_, _, err = upmon.UpsertEvent(ctx, repository.UpmonEventInput{
		ChannelID: chID, DedupKey: "announcement:9002", EventType: "announcement",
		SourceKey: "9002", OccurredAt: time.Date(2026, 6, 8, 0, 0, 0, 0, time.UTC),
		Summary: "R15 price note", Payload: map[string]any{"title": "R15 price note", "content": "no change"},
		Severity: "info", Source: "upstream_ops_import", SourceTable: "announcements",
	})
	require.NoError(t, err)

	code, payload, raw = r15Do(t, router, http.MethodGet, base+"/announcements?page=1&page_size=20", nil)
	require.Equal(t, http.StatusOK, code, raw)
	data = r15Data(t, payload, raw)
	require.Equal(t, "ok", data["upstream_state"], raw)
	require.Equal(t, int64(1), up.announcementHits.Load())
	items, _ := data["items"].([]any)
	require.Len(t, items, 2, "one imported + one newly fetched announcement: %s", raw)
	require.EqualValues(t, 2, data["total"])
	require.EqualValues(t, 1, data["page"])
	require.EqualValues(t, 20, data["page_size"])
	first, _ := items[0].(map[string]any)
	require.Equal(t, "9001", first["source_key"], "newest announcement first: %s", raw)
	require.Equal(t, "R15 maintenance", first["title"])
	require.Equal(t, "window 02:00-03:00 UTC", first["content"])
	require.Equal(t, "info", first["type"])

	var eventCount int
	require.NoError(t, h.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM upmon_events WHERE channel_id=$1 AND event_type='announcement'`, chID).Scan(&eventCount))
	require.Equal(t, 2, eventCount, "live fetch must upsert under announcement:<source_key>, not duplicate the imported row")

	// Second call: dedupe holds, no extra rows.
	code, _, raw = r15Do(t, router, http.MethodGet, base+"/announcements?page=1&page_size=20", nil)
	require.Equal(t, http.StatusOK, code, raw)
	require.Equal(t, int64(2), up.announcementHits.Load())
	require.NoError(t, h.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM upmon_events WHERE channel_id=$1 AND event_type='announcement'`, chID).Scan(&eventCount))
	require.Equal(t, 2, eventCount, "repeated fetch must stay deduplicated")

	// live=0 reads stored rows only and does not call the upstream.
	code, payload, raw = r15Do(t, router, http.MethodGet, base+"/announcements?live=0&page=2&page_size=1", nil)
	require.Equal(t, http.StatusOK, code, raw)
	require.Equal(t, int64(2), up.announcementHits.Load(), "live=0 must not touch the upstream")
	data = r15Data(t, payload, raw)
	require.EqualValues(t, 2, data["total"])
	require.Empty(t, data["upstream_state"])
	page2, _ := data["items"].([]any)
	require.Len(t, page2, 1)
	row2, _ := page2[0].(map[string]any)
	require.Equal(t, "9002", row2["source_key"])

	// ── rate-change history ─────────────────────────────────────────────────
	_, _, err = upmon.UpsertEvent(ctx, repository.UpmonEventInput{
		ChannelID: chID, DedupKey: "rate_change_log:41", EventType: "rate_changed",
		SourceKey: "channel:1:model:claude-x:at:2026-06-09", OccurredAt: time.Date(2026, 6, 9, 3, 0, 0, 0, time.UTC),
		Summary: "rate changed for claude-x",
		Payload: map[string]any{"model_name": "claude-x", "old_ratio": 0.5, "new_ratio": 0.25,
			"old_completion_ratio": 1.5, "new_completion_ratio": 1.0},
		Severity: "warning", Source: "upstream_ops_import", SourceTable: "rate_change_logs",
	})
	require.NoError(t, err)

	code, payload, raw = r15Do(t, router, http.MethodGet, base+"/rate-changes?page=1&page_size=10", nil)
	require.Equal(t, http.StatusOK, code, raw)
	data = r15Data(t, payload, raw)
	require.EqualValues(t, 1, data["total"], raw)
	changes, _ := data["items"].([]any)
	require.Len(t, changes, 1)
	cr, _ := changes[0].(map[string]any)
	require.Equal(t, "claude-x", cr["model_name"])
	require.EqualValues(t, 0.5, cr["old_ratio"])
	require.EqualValues(t, 0.25, cr["new_ratio"])
	require.EqualValues(t, 1.5, cr["old_completion_ratio"])
	require.EqualValues(t, 1.0, cr["new_completion_ratio"])
	require.NotEmpty(t, cr["changed_at"])
	_, _, err = upmon.UpsertEvent(ctx, repository.UpmonEventInput{
		ChannelID: chID, DedupKey: "rate_change_log:42", EventType: "rate_changed",
		OccurredAt: time.Date(2026, 6, 10, 3, 0, 0, 0, time.UTC), Summary: "completion only",
		Payload: map[string]any{"model_name": "completion only", "old_ratio": 2, "new_ratio": 2.0,
			"old_completion_ratio": 1, "new_completion_ratio": 3},
		SourceTable: "rate_change_logs",
	})
	require.NoError(t, err)
	code, payload, raw = r15Do(t, router, http.MethodGet, base+"/rate-changes?page=1&page_size=1", nil)
	require.Equal(t, http.StatusOK, code, raw)
	data = r15Data(t, payload, raw)
	require.EqualValues(t, 2, data["total"])
	require.Equal(t, "completion only", data["items"].([]any)[0].(map[string]any)["model_name"])
	code, payload, raw = r15Do(t, router, http.MethodGet, base+"/rate-changes?page=1&page_size=1&group_only=1", nil)
	require.Equal(t, http.StatusOK, code, raw)
	data = r15Data(t, payload, raw)
	require.EqualValues(t, 1, data["total"])
	require.EqualValues(t, 1, data["pages"])
	require.Equal(t, cr, data["items"].([]any)[0])
	for _, path := range []string{
		"/rate-changes?page=9223372036854775807&page_size=100&group_only=1",
		"/announcements?page=9223372036854775807&page_size=100&live=0",
	} {
		code, payload, raw = r15Do(t, router, http.MethodGet, base+path, nil)
		require.Equal(t, http.StatusOK, code, raw)
		require.Equal(t, []any{}, r15Data(t, payload, raw)["items"])
	}

	// ── subscription usage: live read from the upstream ─────────────────────
	code, payload, raw = r15Do(t, router, http.MethodGet, base+"/subscription-usage", nil)
	require.Equal(t, http.StatusOK, code, raw)
	data = r15Data(t, payload, raw)
	require.Equal(t, int64(1), up.subscriptionHits.Load())
	subs, _ := data["items"].([]any)
	require.Len(t, subs, 1, raw)
	sub, _ := subs[0].(map[string]any)
	require.EqualValues(t, 31, sub["id"])
	require.EqualValues(t, 77, sub["group_id"])
	require.Equal(t, "r15-pro", sub["group_name"])
	require.Equal(t, "active", sub["status"])
	require.EqualValues(t, 21, sub["expires_in_days"])
	daily, _ := sub["daily"].(map[string]any)
	require.NotNil(t, daily, "daily window: %s", raw)
	require.EqualValues(t, 10.0, daily["limit_usd"])
	require.EqualValues(t, 4.0, daily["used_usd"])
	require.EqualValues(t, 6.0, daily["remaining_usd"])
	require.InDelta(t, 60.0, daily["remaining_percent"], 1e-6)
	require.InDelta(t, 40.0, daily["used_percent"], 1e-6)
	require.EqualValues(t, 3600, daily["resets_in_seconds"])
	weekly, _ := sub["weekly"].(map[string]any)
	require.NotNil(t, weekly)
	require.EqualValues(t, 50.0, weekly["limit_usd"])
	require.Nil(t, sub["monthly"])

	// ── clear-login-info: clears last_error, keeps the password credential ──
	_, err = h.db.ExecContext(ctx, `UPDATE upmon_channels SET last_error='upstream login failed: bad password' WHERE id=$1`, chID)
	require.NoError(t, err)
	code, payload, raw = r15Do(t, router, http.MethodPost, base+"/clear-login-info", nil)
	require.Equal(t, http.StatusOK, code, raw)
	data = r15Data(t, payload, raw)
	require.Equal(t, true, data["last_error_cleared"])
	require.Equal(t, "wrapped", data["credential_state"], "a password credential survives clear-login-info")
	cleared, _ := data["cleared"].([]any)
	require.Contains(t, cleared, "last_error")
	var lastError string
	require.NoError(t, h.db.QueryRowContext(ctx, `SELECT last_error FROM upmon_channels WHERE id=$1`, chID).Scan(&lastError))
	require.Empty(t, lastError, "clear-login-info must persist an empty last_error")
	var postClearState string
	require.NoError(t, h.db.QueryRowContext(ctx, `SELECT state FROM upmon_credentials WHERE channel_id=$1`, chID).Scan(&postClearState))
	require.Equal(t, "wrapped", postClearState, "password-mode credential stays wrapped")

	// Token-mode credential: clear-login-info drops the stored token.
	code, payload, raw = r15Do(t, router, http.MethodPut, base+"/credential", map[string]any{
		"credential": "r15-token-value", "credential_mode": "token",
	})
	require.Equal(t, http.StatusOK, code, raw)
	code, payload, raw = r15Do(t, router, http.MethodPost, base+"/clear-login-info", nil)
	require.Equal(t, http.StatusOK, code, raw)
	data = r15Data(t, payload, raw)
	require.Equal(t, "missing", data["credential_state"])
	cleared, _ = data["cleared"].([]any)
	require.Contains(t, cleared, "token")
	var tokenState string
	require.NoError(t, h.db.QueryRowContext(ctx, `SELECT state FROM upmon_credentials WHERE channel_id=$1`, chID).Scan(&tokenState))
	require.Equal(t, "missing", tokenState, "token-mode clear must persist state=missing")
}

func TestGC320R15GlobalEventsHTTP(t *testing.T) {
	h := mTestHarness(t)
	ctx := context.Background()
	upmon := repository.NewUpstreamMonitorRepository(h.db)
	svc := &service.UpMonAdminService{
		Ops: repository.NewUpMonAdminOpsAdapter(upmon, nil),
		ConnectorFor: func(service.UpMonChannelType) (service.UpMonConnector, error) {
			t.Fatal("Global events must use local storage")
			return nil, nil
		},
	}
	router := r15Router(t, svc)
	get := func(path string) map[string]any {
		t.Helper()
		code, payload, raw := r15Do(t, router, http.MethodGet, "/api/v1/admin/upstream-monitor/"+path, nil)
		require.Equal(t, http.StatusOK, code, raw)
		return r15Data(t, payload, raw)
	}
	rateBaseline := int(get("rate-changes")["total"].(float64))
	announcementBaseline := int(get("announcements")["total"].(float64))
	makeChannel := func(name string, enabled, ignoreAnnouncements, keyGroupsOnly bool) int64 {
		t.Helper()
		channel, err := upmon.CreateChannel(ctx, repository.UpmonChannelInput{
			Name: name, Type: "newapi", SiteURL: "https://example.invalid", Username: name,
			MonitorEnabled: enabled, IgnoreAnnouncements: ignoreAnnouncements, OnlyCreatedKeyGroupsEnable: keyGroupsOnly,
		})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, upmon.DeleteChannel(ctx, channel.ID)) })
		return channel.ID
	}
	alpha := makeChannel("Global events A", true, false, true)
	beta := makeChannel("Global events B", true, false, false)
	ignored := makeChannel("Global events announcements disabled", true, true, false)
	paused := makeChannel("Global events paused", false, false, false)
	_, err := h.db.Exec(`INSERT INTO upmon_groups (channel_id, remote_group_id, stable_key, name, pinned)
		VALUES ($1, 42, 'rid:42', 'visible', FALSE), ($1, 43, 'rid:43', 'hidden', TRUE)`, alpha)
	require.NoError(t, err)
	_, err = h.db.Exec(`UPDATE upmon_channels SET key_group_keys=ARRAY['rid:42'] WHERE id=$1`, alpha)
	require.NoError(t, err)

	stamp := time.Date(2099, 12, 28, 1, 1, 0, 0, time.UTC)
	insert := func(channel int64, key, kind, table, sourceKey string, payload map[string]any) int64 {
		t.Helper()
		id, inserted, insertErr := upmon.UpsertEvent(ctx, repository.UpmonEventInput{
			ChannelID: channel, DedupKey: key, EventType: kind, SourceTable: table, SourceKey: sourceKey,
			OccurredAt: stamp, Payload: payload,
		})
		require.NoError(t, insertErr)
		require.True(t, inserted)
		return id
	}
	rate := func(group string, oldRatio, newRatio float64) map[string]any {
		return map[string]any{"model_name": group, "old_ratio": oldRatio, "new_ratio": newRatio,
			"old_completion_ratio": 3, "new_completion_ratio": 4}
	}
	imported := insert(alpha, "imported", "rate_changed", "rate_change_logs", "channel:1:model:visible:at:2026-12-28", rate("visible", 0, 2))
	refreshed := insert(beta, "refresh", "rate_changed", "", "name:refresh", rate("refresh", 1, 2))
	insert(beta, "output-only", "rate_changed", "rate_change_logs", "", rate("output-only", 1, 1))
	insert(alpha, "hidden", "rate_changed", "rate_change_logs", "", rate("hidden", 1, 2))
	insert(paused, "paused", "rate_changed", "rate_change_logs", "", rate("paused", 1, 2))
	announcement := map[string]any{"title": "Notice", "content": "Notice content"}
	insert(alpha, "a", "announcement", "", "1", announcement)
	latest := insert(beta, "b", "announcement", "", "1", announcement)
	insert(ignored, "ignored", "announcement", "", "1", announcement)
	insert(paused, "paused-a", "announcement", "", "1", announcement)

	ratePage := get("rate-changes?page=1&page_size=1")
	require.EqualValues(t, rateBaseline+2, ratePage["total"])
	require.EqualValues(t, rateBaseline+2, ratePage["pages"])
	row := ratePage["items"].([]any)[0].(map[string]any)
	require.EqualValues(t, refreshed, row["id"])
	require.EqualValues(t, beta, row["channel_id"])
	require.Equal(t, "Global events B", row["channel_name"])
	require.NotContains(t, row, "old_completion_ratio")
	require.NotContains(t, row, "new_completion_ratio")
	row = get("rate-changes?page=2&page_size=1")["items"].([]any)[0].(map[string]any)
	require.EqualValues(t, imported, row["id"])
	require.EqualValues(t, 0, row["old_ratio"])
	require.Equal(t, "visible", row["model_name"])
	require.Empty(t, get("rate-changes?page=9223372036854775807&page_size=100")["items"])

	channelPath := fmt.Sprintf("channels/%d/rate-changes?group_only=1&page_size=1", alpha)
	channelPage := get(channelPath + "&page=1")
	require.EqualValues(t, 1, channelPage["total"])
	require.EqualValues(t, 1, channelPage["pages"])
	row = channelPage["items"].([]any)[0].(map[string]any)
	require.EqualValues(t, imported, row["id"])
	require.Empty(t, get(channelPath + "&page=2")["items"])

	annPage := get("announcements?page=1&page_size=1&live=1")
	require.EqualValues(t, announcementBaseline+2, annPage["total"])
	require.EqualValues(t, 1, annPage["page"])
	require.EqualValues(t, 1, annPage["page_size"])
	require.EqualValues(t, announcementBaseline+2, annPage["pages"])
	row = annPage["items"].([]any)[0].(map[string]any)
	require.EqualValues(t, latest, row["id"])
	require.EqualValues(t, beta, row["channel_id"])
	require.Equal(t, "Global events B", row["channel_name"])
	require.Equal(t, "Notice content", row["content"])
	require.NotContains(t, annPage, "upstream_state")
}
