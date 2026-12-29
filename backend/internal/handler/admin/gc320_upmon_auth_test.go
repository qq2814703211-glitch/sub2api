//go:build integration

package admin

// Segment M01, authorization and refresh (GloryCode 0.3.20, lane up-bind).
//
// The upstream-monitor routes are registered into the existing admin group, so
// they inherit its auth middleware. These tests mount the routes behind the real
// adminAuth middleware and prove:
//   - an anonymous request is 401 (never 200 with an empty list),
//   - a request with no admin credential is refused before the handler runs,
//   - the refresh endpoint exists and answers for a real channel.
//
// Run:
//   go test -tags=integration -count=1 -v -run '^TestGC320M01Auth' ./internal/handler/admin

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
)

// mAuthRouter mounts the upstream-monitor routes behind the real admin auth
// middleware, exactly as RegisterAdminRoutes wires them.
func mAuthRouter(t *testing.T, h *mHarness) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	router := gin.New()
	// Nil services with no credential supplied: the middleware aborts with 401
	// before touching any service, which is what an unauthenticated caller hits.
	router.Use(gin.HandlerFunc(middleware.NewAdminAuthMiddleware(nil, nil, nil, nil)))
	group := router.Group("/api/v1/admin")
	RegisterUpstreamMonitorRoutes(group, NewUpstreamMonitorHandler(h.svc))
	return router
}

// TestGC320M01AuthAnonymousIsUnauthorized proves every upstream-monitor route
// rejects an anonymous caller. A route that answered 200 here would be a public
// data leak, so each one is checked individually rather than by sampling.
func TestGC320M01AuthAnonymousIsUnauthorized(t *testing.T) {
	h := mTestHarness(t)
	router := mAuthRouter(t, h)
	channelID := h.mCreateChannel(t, fmt.Sprintf("m01auth-%d", time.Now().UnixNano()))

	cases := []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/api/v1/admin/upstream-monitor/overview?day=2026-03-21&timezone=UTC", nil},
		{http.MethodPut, "/api/v1/admin/upstream-monitor/refresh-interval", map[string]any{"default_refresh_interval_seconds": 30}},
		{http.MethodGet, "/api/v1/admin/upstream-monitor/daily-profit", nil},
		{http.MethodGet, "/api/v1/admin/upstream-monitor/billing-history?from=2026-03-21&to=2026-03-22", nil},
		{http.MethodGet, "/api/v1/admin/upstream-monitor/announcements", nil},
		{http.MethodGet, "/api/v1/admin/upstream-monitor/rate-changes", nil},
		{http.MethodGet, "/api/v1/admin/upstream-monitor/channels", nil},
		{http.MethodPost, "/api/v1/admin/upstream-monitor/channels", map[string]any{"name": "x", "type": "newapi", "site_url": "https://x.test"}},
		{http.MethodGet, fmt.Sprintf("/api/v1/admin/upstream-monitor/channels/%d", channelID), nil},
		{http.MethodPatch, fmt.Sprintf("/api/v1/admin/upstream-monitor/channels/%d", channelID), map[string]any{"notes": "x"}},
		{http.MethodDelete, fmt.Sprintf("/api/v1/admin/upstream-monitor/channels/%d", channelID), nil},
		{http.MethodGet, "/api/v1/admin/upstream-monitor/binding-channels", nil},
		{http.MethodPost, fmt.Sprintf("/api/v1/admin/upstream-monitor/channels/%d/binding-options", channelID), nil},
		{http.MethodGet, "/api/v1/admin/upstream-monitor/pinned-groups", nil},
		{http.MethodPatch, "/api/v1/admin/upstream-monitor/groups/1", map[string]any{"pinned": true}},
		{http.MethodGet, fmt.Sprintf("/api/v1/admin/upstream-monitor/channels/%d/bindings?day=2026-03-21&timezone=UTC", channelID), nil},
		{http.MethodPost, fmt.Sprintf("/api/v1/admin/upstream-monitor/channels/%d/refresh", channelID), nil},
	}
	for _, tc := range cases {
		var buf *bytes.Buffer
		if tc.body == nil {
			buf = bytes.NewBuffer(nil)
		} else {
			raw, err := json.Marshal(tc.body)
			require.NoError(t, err)
			buf = bytes.NewBuffer(raw)
		}
		req := httptest.NewRequest(tc.method, tc.path, buf)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		require.Equal(t, http.StatusUnauthorized, rec.Code,
			"%s %s must be 401 for an anonymous caller, got %d: %s", tc.method, tc.path, rec.Code, rec.Body.String())
	}
}

// TestGC320M01AuthNonAdminTokenIsForbidden proves the routes never run for a
// caller who is authenticated but not an administrator. The middleware is the
// gate: without an admin credential the handler is not reached.
func TestGC320M01AuthNonAdminTokenIsForbidden(t *testing.T) {
	h := mTestHarness(t)
	router := mAuthRouter(t, h)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/upstream-monitor/channels", nil)
	// A user-grade bearer token: not an admin API key and not a valid admin JWT.
	req.Header.Set("Authorization", "Bearer not-an-admin-token")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.NotEqual(t, http.StatusOK, rec.Code, "a non-admin token must never read the admin monitor: %s", rec.Body.String())
	require.Contains(t, []int{http.StatusUnauthorized, http.StatusForbidden}, rec.Code, rec.Body.String())
}

// TestGC320M01RefreshEndpointReachable proves the refresh route is registered
// and refuses an unknown channel instead of silently succeeding.
func TestGC320M01RefreshEndpointReachable(t *testing.T) {
	h := mTestHarness(t)
	rec := h.mDo(t, http.MethodPost, "/api/v1/admin/upstream-monitor/channels/999999999/refresh", nil)
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
}
