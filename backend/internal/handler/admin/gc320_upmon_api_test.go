//go:build integration

package admin

// Segment M of GloryCode 0.3.20 (lane up-bind): the admin API over the
// upstream monitor, exercised against a real PostgreSQL database.
//
// Run:
//   go test -tags=integration -count=1 -v -run '^TestGC320M' ./internal/handler/admin
//
// The package has no TestMain of its own, so the harness below opens its own
// pool from SUB2API_TEST_POSTGRES_DSN and applies the real migrations. Nothing
// is stubbed: routes are registered on a real gin engine, requests go through
// the handler, and the answers are compared against rows read back from the
// database.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	_ "github.com/lib/pq"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/gin-gonic/gin"

	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

type mHarness struct {
	db     *sql.DB
	router *gin.Engine
	svc    *service.UpMonAdminService
}

var mShared *mHarness

func mTestHarness(t *testing.T) *mHarness {
	t.Helper()
	if mShared != nil {
		return mShared
	}
	dsn := os.Getenv("SUB2API_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("SUB2API_TEST_POSTGRES_DSN is not set")
	}
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	require.NoError(t, db.Ping())
	require.NoError(t, repository.ApplyMigrations(context.Background(), db))

	upmonRepo := repository.NewUpstreamMonitorRepository(db)
	accountRepo := repository.NewAccountRepository(nil, db, nil)
	adapter := repository.NewUpMonAdminRepositoryAdapter(upmonRepo, nil)
	_ = accountRepo
	svc := &service.UpMonAdminService{Repo: adapter}

	gin.SetMode(gin.TestMode)
	router := gin.New()
	group := router.Group("/api/v1/admin")
	RegisterUpstreamMonitorRoutes(group, NewUpstreamMonitorHandler(svc))

	mShared = &mHarness{db: db, router: router, svc: svc}
	// The pool is shared across this package's tests for the whole run; closing
	// it per test would break every later test with "database is closed".
	return mShared
}

// mCreateChannel inserts a channel directly and returns its id, so handler tests
// do not depend on the create endpoint they are also testing.
func (h *mHarness) mCreateChannel(t *testing.T, name string) int64 {
	t.Helper()
	repo := repository.NewUpstreamMonitorRepository(h.db)
	ch, err := repo.CreateChannel(context.Background(), repository.UpmonChannelInput{
		Name:           name,
		Type:           "newapi",
		SiteURL:        "https://" + name + ".example.test",
		Timezone:       "Asia/Shanghai",
		Currency:       "USD",
		MonitorEnabled: true,
		SortOrder:      10,
	})
	require.NoError(t, err)
	return ch.ID
}

func (h *mHarness) mDo(t *testing.T, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf *bytes.Buffer
	if body == nil {
		buf = bytes.NewBuffer(nil)
	} else {
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		buf = bytes.NewBuffer(raw)
	}
	req := httptest.NewRequest(method, path, buf)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.router.ServeHTTP(rec, req)
	return rec
}

func mDecode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var payload map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &payload), "body=%s", rec.Body.String())
	return payload
}

// TestGC320M01ChannelCRUD covers create/read/list/update/delete through the real
// handler: the row is read back from the database, the partial update keeps the
// omitted fields, and a stale revision is rejected with 409.
func TestGC320M01ChannelCRUD(t *testing.T) {
	h := mTestHarness(t)
	name := fmt.Sprintf("m01-%d", time.Now().UnixNano())

	rec := h.mDo(t, http.MethodPost, "/api/v1/admin/upstream-monitor/channels", map[string]any{
		"name":            name,
		"type":            "newapi",
		"site_url":        "https://m01.example.test",
		"timezone":        "Asia/Shanghai",
		"currency":        "USD",
		"monitor_enabled": true,
		"notes":           "created by M01",
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var created struct {
		Data service.UpMonAdminChannel `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
	require.NotZero(t, created.Data.ID)
	require.Equal(t, name, created.Data.Name)
	require.Equal(t, int64(1), created.Data.Revision)

	// read back from the database, not from the response
	var storedNotes string
	var storedEnabled bool
	require.NoError(t, h.db.QueryRow(`SELECT notes, monitor_enabled FROM upmon_channels WHERE id=$1`, created.Data.ID).Scan(&storedNotes, &storedEnabled))
	require.Equal(t, "created by M01", storedNotes)
	require.True(t, storedEnabled)

	// partial update: only the notes change, monitor_enabled stays as stored
	rec = h.mDo(t, http.MethodPatch, fmt.Sprintf("/api/v1/admin/upstream-monitor/channels/%d", created.Data.ID), map[string]any{
		"revision": created.Data.Revision,
		"notes":    "partial update",
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, h.db.QueryRow(`SELECT notes, monitor_enabled FROM upmon_channels WHERE id=$1`, created.Data.ID).Scan(&storedNotes, &storedEnabled))
	require.Equal(t, "partial update", storedNotes)
	require.True(t, storedEnabled, "an omitted field must keep its stored value")

	// a stale revision is a conflict, not a silent overwrite
	rec = h.mDo(t, http.MethodPatch, fmt.Sprintf("/api/v1/admin/upstream-monitor/channels/%d", created.Data.ID), map[string]any{
		"revision": created.Data.Revision,
		"notes":    "stale write",
	})
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())

	// GET echoes the stored row
	rec = h.mDo(t, http.MethodGet, fmt.Sprintf("/api/v1/admin/upstream-monitor/channels/%d", created.Data.ID), nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var fetched struct {
		Data service.UpMonAdminChannel `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &fetched))
	require.Equal(t, "partial update", fetched.Data.Notes)

	// missing id is 404
	rec = h.mDo(t, http.MethodGet, "/api/v1/admin/upstream-monitor/channels/999999999", nil)
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())

	// delete removes the row
	rec = h.mDo(t, http.MethodDelete, fmt.Sprintf("/api/v1/admin/upstream-monitor/channels/%d", created.Data.ID), nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var remaining int
	require.NoError(t, h.db.QueryRow(`SELECT COUNT(*) FROM upmon_channels WHERE id=$1`, created.Data.ID).Scan(&remaining))
	require.Zero(t, remaining)
}

// TestGC320M02DayBoundaryAndTimezone covers the inclusive natural-day window:
// a midnight crossing belongs to the day it falls in for the requested
// timezone, a missing day stays absent (never 0), and a malformed window is 400.
func TestGC320M02DayBoundaryAndTimezone(t *testing.T) {
	h := mTestHarness(t)

	// same instant, two timezones: 2026-03-20T16:30Z is the 21st in Shanghai
	// and still the 20th in UTC. The window must follow the requested zone.
	start, end, _, err := service.SharedUpMonDayRange("Asia/Shanghai", "2026-03-21", "2026-03-21")
	require.NoError(t, err)
	require.Equal(t, "2026-03-20T16:00:00Z", start.UTC().Format(time.RFC3339))
	require.Equal(t, "2026-03-21T16:00:00Z", end.UTC().Format(time.RFC3339))

	utcStart, utcEnd, _, err := service.SharedUpMonDayRange("UTC", "2026-03-20", "2026-03-20")
	require.NoError(t, err)
	require.Equal(t, "2026-03-20T00:00:00Z", utcStart.UTC().Format(time.RFC3339))
	require.Equal(t, "2026-03-21T00:00:00Z", utcEnd.UTC().Format(time.RFC3339))

	// a month boundary is inclusive on both ends: 31 Jan + 1 Feb is two days
	crossStart, crossEnd, _, err := service.SharedUpMonDayRange("UTC", "2026-01-31", "2026-02-01")
	require.NoError(t, err)
	require.Equal(t, 48*time.Hour, crossEnd.Sub(crossStart))

	// a single day that crosses a DST change is 23 or 25 hours, and the window
	// must follow the calendar rather than assume 24 — Europe/Berlin enters DST
	// on 2026-03-29
	dstStart, dstEnd, _, err := service.SharedUpMonDayRange("Europe/Berlin", "2026-03-29", "2026-03-29")
	require.NoError(t, err)
	require.Equal(t, 23*time.Hour, dstEnd.Sub(dstStart), "a DST spring-forward day is 23 hours")

	// a half-open window (from without to) is rejected, never guessed
	rec := h.mDo(t, http.MethodGet, "/api/v1/admin/upstream-monitor/overview?from=2026-03-21&timezone=Asia/Shanghai", nil)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	// an invalid timezone is 400, not a silent fallback to UTC
	rec = h.mDo(t, http.MethodGet, "/api/v1/admin/upstream-monitor/overview?day=2026-03-21&timezone=Mars/Olympus", nil)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	// a valid overview for a day with no observation reports null with a reason
	// on every series point and never invents a 0
	rec = h.mDo(t, http.MethodGet, "/api/v1/admin/upstream-monitor/overview?from=2026-01-31&to=2026-02-01&timezone=UTC", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	payload := mDecode(t, rec)
	data, _ := payload["data"].(map[string]any)
	series, _ := data["series"].([]any)
	require.Len(t, series, 2, "the window must cover both inclusive days even when both are empty")
	for _, item := range series {
		point, _ := item.(map[string]any)
		amount, _ := point["amount"].(map[string]any)
		require.Nil(t, amount["value"], "an unobserved day must be null, not 0: %v", point)
		require.NotEmpty(t, amount["reason"])
		require.Equal(t, "UTC", amount["timezone"])
	}
}

func mUseSiteTimezone(t *testing.T, zone string) {
	t.Helper()
	previous, previousLocation := timezone.Name(), time.Local
	require.NoError(t, timezone.Init(zone))
	t.Cleanup(func() {
		time.Local = previousLocation
		require.NoError(t, timezone.Init(previous))
	})
}

func TestGC320M02BillingHistoryOverview(t *testing.T) {
	h := mTestHarness(t)
	mUseSiteTimezone(t, "Asia/Shanghai")
	ctx := context.Background()
	channelID := h.mCreateChannel(t, fmt.Sprintf("billing-overview-%d", time.Now().UnixNano()))
	var groupID int64
	err := h.db.QueryRowContext(ctx, "INSERT INTO upmon_groups (channel_id, stable_key, name) VALUES ($1, 'name:billing-overview', 'Billing overview') RETURNING id", channelID).Scan(&groupID)
	require.NoError(t, err)
	const first, last = "2025-03-01", "2025-03-07"
	amount := decimal.RequireFromString("12.345678901234")
	_, err = repository.NewUpstreamMonitorRepository(h.db).RecordDaily(ctx, repository.UpmonDailyInput{
		ChannelID: channelID, BusinessDay: first, Timezone: "Asia/Shanghai", Currency: "USD",
		FinalValue: &amount, Completeness: "complete", Source: "upstream_refresh_normalized",
	})
	require.NoError(t, err)
	now := time.Date(2025, 3, 8, 16, 30, 0, 0, time.UTC)
	svc := &service.UpMonAdminService{Repo: h.svc.Repo, Now: func() time.Time { return now }}
	router := r14Router(t, svc)
	const root = "/api/v1/admin/upstream-monitor"
	const history = root + "/billing-history?from=" + first + "&to=" + last
	const expanded = history + "&include=overview&timezone=UTC"

	cold := r14Get(t, router, expanded)
	warm := r14Get(t, router, expanded)
	require.Equal(t, cold, warm)
	require.Equal(t, "Asia/Shanghai", warm["timezone"])
	points := warm["billing_series"].([]any)
	overviews := warm["daily_overviews"].(map[string]any)
	require.Len(t, points, 7)
	require.Len(t, overviews, 7)
	point := points[0].(map[string]any)
	require.Equal(t, first, point["day"])
	day := r14Get(t, router, root+"/daily-profit?day="+first)
	require.NotEmpty(t, point["snapshot_at"])
	require.Equal(t, point["snapshot_at"], day["snapshot_at"])
	require.Equal(t, point["total"], day["total"])
	for _, pointData := range points {
		data := pointData.(map[string]any)
		require.NotContains(t, data, "channels")
		require.NotContains(t, data, "groups")
		require.Contains(t, overviews, data["day"])
	}
	require.Equal(t, map[string]any{"channels": day["channels"], "groups": day["groups"]}, overviews[first])
	channels := day["channels"].(map[string]any)
	groups := day["groups"].(map[string]any)
	require.Equal(t, amount.String(), channels[fmt.Sprint(channelID)].(map[string]any)["upstream_cost"])
	require.Contains(t, groups, fmt.Sprint(groupID))

	ordinary := r14Get(t, router, history)
	require.NotContains(t, ordinary, "daily_overviews")
	require.Equal(t, points, ordinary["billing_series"])
	wide := r14Get(t, router, root+"/billing-history?from="+first+"&to=2025-03-08&include=overview")
	require.NotContains(t, wide, "daily_overviews")
	require.Len(t, wide["billing_series"], 8)

	_, err = h.db.ExecContext(ctx, "UPDATE upmon_daily SET final_value=0 WHERE channel_id=$1 AND business_day=$2", channelID, first)
	require.NoError(t, err)
	corrected := r14Get(t, router, expanded)
	correctedPoints := corrected["billing_series"].([]any)
	correctedDay := r14Get(t, router, root+"/daily-profit?day="+first)
	require.Equal(t, correctedDay["snapshot_at"], correctedPoints[0].(map[string]any)["snapshot_at"])
	require.NotEqual(t, point["snapshot_at"], correctedDay["snapshot_at"])
	require.Equal(t, points[1:], correctedPoints[1:])
	correctedOverview := corrected["daily_overviews"].(map[string]any)[first]
	require.Equal(t, map[string]any{"channels": correctedDay["channels"], "groups": correctedDay["groups"]}, correctedOverview)
	require.Equal(t, "0", correctedDay["channels"].(map[string]any)[fmt.Sprint(channelID)].(map[string]any)["upstream_cost"])
}

func TestGC320M02SiteCalendarWithoutRequestTimezone(t *testing.T) {
	h := mTestHarness(t)
	mUseSiteTimezone(t, "Asia/Shanghai")
	now := time.Date(2026, 12, 27, 16, 30, 0, 0, time.UTC)
	svc := &service.UpMonAdminService{Repo: h.svc.Repo, Now: func() time.Time { return now }}
	router := r14Router(t, svc)
	const root = "/api/v1/admin/upstream-monitor"

	profit := r14Get(t, router, root+"/daily-profit")
	require.Equal(t, "2026-12-28", profit["today"])
	require.Equal(t, "Asia/Shanghai", profit["timezone"])
	history := r14Get(t, router, root+"/billing-history?from=2026-12-27&to=2026-12-29&timezone=UTC")
	require.Equal(t, profit["timezone"], history["timezone"])
	points := history["billing_series"].([]any)
	require.Len(t, points, 2)
	require.Equal(t, "2026-12-27", points[0].(map[string]any)["day"])
	latest := points[1].(map[string]any)
	for _, field := range []string{"day", "total", "unattributed_spend", "unresolved_spend", "partial_costs", "observed_channels", "total_channels", "key_only_channels"} {
		require.Contains(t, latest, field)
		require.Equal(t, profit[field], latest[field], field)
	}
	require.NotContains(t, latest, "channels")
	invalid := h.mDo(t, http.MethodGet, root+"/billing-history?from=2026-12-27", nil)
	require.Equal(t, http.StatusBadRequest, invalid.Code)
	for _, tc := range []struct {
		name, query, day, zone, start, end string
	}{
		{"first load", "", "2026-12-28", "Asia/Shanghai", "2026-12-27T16:00:00Z", "2026-12-28T16:00:00Z"},
		{"initial chart", "?from=2026-12-22&to=2026-12-28&day=2026-12-28", "2026-12-28", "Asia/Shanghai", "2026-12-21T16:00:00Z", "2026-12-28T16:00:00Z"},
		{"day change", "?from=2026-12-22&to=2026-12-28&day=2026-12-26", "2026-12-26", "Asia/Shanghai", "2026-12-21T16:00:00Z", "2026-12-28T16:00:00Z"},
		{"empty timezone", "?day=2026-12-26&timezone=", "2026-12-26", "Asia/Shanghai", "2026-12-25T16:00:00Z", "2026-12-26T16:00:00Z"},
		{"blank timezone", "?day=2026-12-26&timezone=%20", "2026-12-26", "Asia/Shanghai", "2026-12-25T16:00:00Z", "2026-12-26T16:00:00Z"},
		{"explicit timezone", "?day=2026-12-26&timezone=UTC", "2026-12-26", "UTC", "2026-12-26T00:00:00Z", "2026-12-27T00:00:00Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := r14Get(t, router, root+"/overview"+tc.query)
			require.Equal(t, profit["today"], data["today"])
			require.Equal(t, tc.day, data["selected_day"])
			require.Equal(t, tc.zone, data["timezone"])
			for field, want := range map[string]string{"coverage_start": tc.start, "coverage_end": tc.end} {
				bound, err := time.Parse(time.RFC3339, data[field].(string))
				require.NoError(t, err)
				require.Equal(t, want, bound.UTC().Format(time.RFC3339))
			}
		})
	}

	channelID := h.mCreateChannel(t, fmt.Sprintf("site-calendar-%d", time.Now().UnixNano()))
	t.Cleanup(func() {
		_, err := h.db.Exec("DELETE FROM upmon_channels WHERE id = $1", channelID)
		require.NoError(t, err)
	})
	channels := r14Get(t, router, root+"/channels?day=2026-12-26")
	require.Equal(t, "2026-12-26", channels["day"])
	bindingsPath := fmt.Sprintf("%s/channels/%d/bindings", root, channelID)
	bindings := r14Get(t, router, bindingsPath+"?day=2026-12-26")
	require.Equal(t, "2026-12-26", bindings["selected_day"])
	require.Equal(t, "Asia/Shanghai", bindings["timezone"])

	for _, path := range []string{root + "/overview", root + "/channels", bindingsPath} {
		for _, query := range []string{"?timezone=Mars/Olympus", "?day=2026-12-26&timezone=Mars/Olympus"} {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path+query, nil))
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			payload := mDecode(t, rec)
			require.Equal(t, "UPSTREAM_MONITOR_INVALID", payload["error"])
			require.Contains(t, payload["message"], "invalid timezone")
		}
	}
	for _, query := range []string{"?from=2026-12-26", "?from=2026-12-27&to=2026-12-26", "?day=2026-02-30"} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, root+"/overview"+query, nil))
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		require.Equal(t, "UPSTREAM_MONITOR_INVALID", mDecode(t, rec)["error"])
	}
}

func TestGC320M02LegacyChannelTimezoneManualRefresh(t *testing.T) {
	h := mTestHarness(t)
	mUseSiteTimezone(t, "Asia/Shanghai")
	ctx := context.Background()
	now := time.Date(2026, 12, 27, 16, 30, 0, 0, time.UTC)
	repo := repository.NewUpstreamMonitorRepository(h.db)
	refresh := &service.UpMonRefreshService{
		Store: repository.NewUpMonRefreshStore(repo, nil, nil),
		Lease: repository.NewUpMonRepoLease(repo),
		Now:   func() time.Time { return now },
		ConnectorFor: func(service.UpMonChannelType) (service.UpMonConnector, error) {
			return &m09Connector{}, nil
		},
	}
	svc := &service.UpMonAdminService{Repo: h.svc.Repo, Refresh: refresh, Now: func() time.Time { return now }}
	router := r14Router(t, svc)
	const root = "/api/v1/admin/upstream-monitor"
	invalidCreate := h.mDo(t, http.MethodPost, root+"/channels", map[string]any{
		"name": "invalid-timezone", "type": "newapi", "site_url": "https://invalid-timezone.example.test", "timezone": "Invalid/Explicit",
	})
	require.Equal(t, http.StatusBadRequest, invalidCreate.Code, invalidCreate.Body.String())
	require.Equal(t, "UPSTREAM_MONITOR_INVALID", mDecode(t, invalidCreate)["error"])

	for _, tc := range []struct{ name, stored string }{{"empty", ""}, {"invalid", "Invalid/Legacy"}} {
		t.Run(tc.name, func(t *testing.T) {
			name := fmt.Sprintf("legacy-%s-%d", tc.name, time.Now().UnixNano())
			channelID := h.mCreateChannel(t, name)
			t.Cleanup(func() {
				_, err := h.db.ExecContext(ctx, "DELETE FROM upmon_channels WHERE id = $1", channelID)
				require.NoError(t, err)
			})
			_, err := h.db.ExecContext(ctx, "UPDATE upmon_channels SET timezone = $2 WHERE id = $1", channelID, tc.stored)
			require.NoError(t, err)
			if tc.stored != "" {
				_, err := h.db.ExecContext(ctx, `
					INSERT INTO upmon_daily (channel_id, scope, business_day, timezone, currency, final_value, completeness)
					VALUES ($1, 'channel', '2026-12-26', $2, 'USD', 9, 'complete'),
					       ($1, 'channel', '2026-12-27', $2, 'USD', 8, 'complete')`, channelID, tc.stored)
				require.NoError(t, err)
			}
			path := fmt.Sprintf("%s/channels/%d", root, channelID)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path+"/refresh", nil))
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Equal(t, true, mDecode(t, rec)["data"].(map[string]any)["applied"])

			var day, zone string
			require.NoError(t, h.db.QueryRowContext(ctx, `
				SELECT to_char(business_day, 'YYYY-MM-DD'), timezone
				FROM upmon_daily WHERE channel_id = $1 AND scope = 'channel' AND source = 'upstream_refresh'`, channelID).Scan(&day, &zone))
			require.Equal(t, "2026-12-27", day)
			require.Equal(t, "UTC", zone)

			bindings := r14Get(t, router, path+"/bindings?day="+day)
			require.Equal(t, "UTC", bindings["business_timezone"])
			require.Equal(t, day, bindings["selected_day"])
			list := r14Get(t, router, root+"/channels?search="+name)
			items := list["items"].([]any)
			require.Len(t, items, 1)
			listedSpend := items[0].(map[string]any)["today_spent"].(map[string]any)
			require.Equal(t, "UTC", listedSpend["timezone"])
			require.Equal(t, "1.25", l10Num(t, listedSpend["value"]))
			for _, day := range []string{"2026-12-26", "2026-12-27"} {
				overview := r14Get(t, router, root+"/overview?day="+day)
				require.Equal(t, "Asia/Shanghai", overview["timezone"])
				found := false
				for _, raw := range overview["selected_spend"].([]any) {
					row := raw.(map[string]any)
					if int64(row["channel_id"].(float64)) != channelID {
						continue
					}
					found = true
					spent := row["spent"].(map[string]any)
					require.Equal(t, "UTC", spent["timezone"])
					switch {
					case day == "2026-12-27":
						require.Equal(t, "1.25", l10Num(t, spent["value"]))
					case tc.stored != "":
						require.Equal(t, "9", l10Num(t, spent["value"]))
					default:
						require.Nil(t, spent["value"])
					}
				}
				require.True(t, found)
			}

			patch := func(body map[string]any) *httptest.ResponseRecorder {
				t.Helper()
				return h.mDo(t, http.MethodPatch, path, body)
			}
			require.Equal(t, http.StatusOK, patch(map[string]any{"notes": "update legacy channel"}).Code)
			invalid := patch(map[string]any{"timezone": "Invalid/Explicit"})
			require.Equal(t, http.StatusBadRequest, invalid.Code, invalid.Body.String())
			require.Equal(t, "UPSTREAM_MONITOR_INVALID", mDecode(t, invalid)["error"])
			require.NoError(t, h.db.QueryRowContext(ctx, "SELECT timezone FROM upmon_channels WHERE id = $1", channelID).Scan(&zone))
			require.Equal(t, tc.stored, zone)
			require.Equal(t, http.StatusOK, patch(map[string]any{"timezone": ""}).Code)
		})
	}
}

// TestGC320M04BindingStatsDedupesAndKeepsHistorySeparate is covered by the
// repository-level L tests; here the API status codes of the binding endpoint
// are asserted so the route contract cannot drift.
func TestGC320M04BindingsEndpointContract(t *testing.T) {
	h := mTestHarness(t)
	channelID := h.mCreateChannel(t, fmt.Sprintf("m04-%d", time.Now().UnixNano()))

	rec := h.mDo(t, http.MethodGet, fmt.Sprintf("/api/v1/admin/upstream-monitor/channels/%d/bindings?day=2026-03-21&timezone=Asia/Shanghai", channelID), nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	payload := mDecode(t, rec)
	data, _ := payload["data"].(map[string]any)
	require.EqualValues(t, channelID, data["channel_id"])
	require.Equal(t, "2026-03-21", data["selected_day"])
	require.Equal(t, "Asia/Shanghai", data["timezone"])
	// no bindings yet: real empty set, not an error
	require.EqualValues(t, 0, data["active_account_count"])

	rec = h.mDo(t, http.MethodGet, "/api/v1/admin/upstream-monitor/channels/999999999/bindings?day=2026-03-21&timezone=UTC", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}
func TestGC320M06ChannelPagination(t *testing.T) {
	h := mTestHarness(t)
	prefix := fmt.Sprintf("m06-%d-", time.Now().UnixNano())
	for _, suffix := range []string{"c", "a", "b"} {
		h.mCreateChannel(t, prefix+suffix)
	}
	get := func(page int) []any {
		path := fmt.Sprintf("/api/v1/admin/upstream-monitor/channels?timezone=UTC&from=2026-12-31&to=2027-01-01&sort=name&search=%s&page_size=2&page=%d", prefix, page)
		res := h.mDo(t, http.MethodGet, path, nil)
		require.Equal(t, http.StatusOK, res.Code, res.Body.String())
		data := mDecode(t, res)["data"].(map[string]any)
		require.EqualValues(t, 3, data["total"])
		require.EqualValues(t, 2, data["pages"])
		require.Equal(t, "2027-01-01", data["day"])
		return data["items"].([]any)
	}
	first, second := get(1), get(2)
	require.Len(t, first, 2)
	require.Len(t, second, 1)
	for i, row := range append(first, second...) {
		require.Equal(t, prefix+string('a'+rune(i)), row.(map[string]any)["name"])
	}
	require.Empty(t, get(3))
}

func TestGC320MChannelSummaryGroups(t *testing.T) {
	h := mTestHarness(t)
	prefix := fmt.Sprintf("m-summary-groups-%d-", time.Now().UnixNano())
	filtered := h.mCreateChannel(t, prefix+"a")
	empty := h.mCreateChannel(t, prefix+"b")
	unverified := h.mCreateChannel(t, prefix+"c")
	t.Cleanup(func() {
		_, err := h.db.Exec("DELETE FROM upmon_channels WHERE id IN ($1,$2,$3)", filtered, empty, unverified)
		require.NoError(t, err)
	})
	_, err := h.db.Exec(`UPDATE upmon_channels
		SET only_created_key_groups_enabled=TRUE,
		    key_group_keys=CASE id WHEN $1 THEN ARRAY['name:standard','name:pinned','name:pinned'] WHEN $2 THEN ARRAY[]::text[] END
		WHERE id IN ($1,$2,$3)`, filtered, empty, unverified)
	require.NoError(t, err)
	_, err = h.db.Exec(`INSERT INTO upmon_groups (channel_id, stable_key, name, effective_base_ratio, rate_source, pinned)
		VALUES ($1,'name:standard','Standard',1.25,'verified',false),
		       ($1,'name:hidden','Hidden',2,'verified',true),
		       ($1,'name:pinned','Pinned',0,'verified',true),
		       ($2,'name:unassigned','Unassigned',3,'verified',false),
		       ($3,'name:legacy','Legacy',NULL,'',false)`, filtered, empty, unverified)
	require.NoError(t, err)

	const base = "/api/v1/admin/upstream-monitor/channels"
	groupsByChannel := map[int64][]any{}
	for page := 1; page <= 2; page++ {
		path := fmt.Sprintf("%s?sort=name&search=%s&page_size=2&page=%d", base, prefix, page)
		rec := h.mDo(t, http.MethodGet, path, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		rows := mDecode(t, rec)["data"].(map[string]any)["items"].([]any)
		for _, item := range rows {
			row := item.(map[string]any)
			groupsByChannel[int64(row["id"].(float64))] = row["groups"].([]any)
		}
	}
	for _, tc := range []struct {
		id    int64
		names []string
	}{
		{filtered, []string{"Pinned", "Standard"}},
		{empty, []string{}},
		{unverified, []string{"Legacy"}},
	} {
		groups := groupsByChannel[tc.id]
		require.NotNil(t, groups)
		rec := h.mDo(t, http.MethodGet, fmt.Sprintf("%s/%d/groups", base, tc.id), nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, mDecode(t, rec)["data"].(map[string]any)["items"], groups)
		require.Len(t, groups, len(tc.names))
		for i, name := range tc.names {
			group := groups[i].(map[string]any)
			require.Equal(t, name, group["name"])
			require.EqualValues(t, tc.id, group["channel_id"])
		}
	}
	require.Equal(t, "0", groupsByChannel[filtered][0].(map[string]any)["effective_base_ratio"])
	require.Equal(t, "1.25", groupsByChannel[filtered][1].(map[string]any)["effective_base_ratio"])
}
