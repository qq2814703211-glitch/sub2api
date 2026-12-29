//go:build unit

package routes

// Route-table assertions for the upstream-monitor admin API (GloryCode 0.3.20,
// lane up-bind, segment M01).
//
// The registration function is called on the same authenticated admin group the
// rest of the admin API uses, so the assertions here are about the path table:
// every documented endpoint is registered, the group is not the bare engine
// root, and a nil handler is a no-op rather than a panic.

import (
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	adminhandler "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

func TestGC320M01RouteTableRegistration(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	adminGroup := router.Group("/api/v1/admin")
	handler := adminhandler.NewUpstreamMonitorHandler(&service.UpMonAdminService{})

	RegisterUpstreamMonitorRoutes(adminGroup, handler)

	routes := router.Routes()
	registered := map[string]string{}
	for _, route := range routes {
		registered[route.Method+" "+route.Path] = route.Handler
	}

	expected := []string{
		"GET /api/v1/admin/upstream-monitor/overview",
		"PUT /api/v1/admin/upstream-monitor/refresh-interval",
		"GET /api/v1/admin/upstream-monitor/daily-profit",
		"GET /api/v1/admin/upstream-monitor/billing-history",
		"GET /api/v1/admin/upstream-monitor/announcements",
		"GET /api/v1/admin/upstream-monitor/rate-changes",
		"GET /api/v1/admin/upstream-monitor/channels",
		"POST /api/v1/admin/upstream-monitor/channels",
		"GET /api/v1/admin/upstream-monitor/channels/:id",
		"PATCH /api/v1/admin/upstream-monitor/channels/:id",
		"DELETE /api/v1/admin/upstream-monitor/channels/:id",
		"POST /api/v1/admin/upstream-monitor/channels/:id/refresh",
		"POST /api/v1/admin/upstream-monitor/refresh",
		"GET /api/v1/admin/upstream-monitor/binding-channels",
		"POST /api/v1/admin/upstream-monitor/channels/:id/binding-options",
		"GET /api/v1/admin/upstream-monitor/pinned-groups",
		"PATCH /api/v1/admin/upstream-monitor/groups/:id",
		"GET /api/v1/admin/upstream-monitor/channels/:id/groups",
		"GET /api/v1/admin/upstream-monitor/channels/:id/remote-keys",
		"GET /api/v1/admin/upstream-monitor/channels/:id/bindings",
		"GET /api/v1/admin/upstream-monitor/channels/:id/credential",
		"PUT /api/v1/admin/upstream-monitor/channels/:id/credential",
		"POST /api/v1/admin/upstream-monitor/channels/:id/test-login",
		"POST /api/v1/admin/upstream-monitor/channels/:id/clear-login-info",
		"GET /api/v1/admin/upstream-monitor/channels/:id/announcements",
		"GET /api/v1/admin/upstream-monitor/channels/:id/rate-changes",
		"GET /api/v1/admin/upstream-monitor/channels/:id/subscription-usage",
		"POST /api/v1/admin/upstream-monitor/channels/:id/enable",
		"POST /api/v1/admin/upstream-monitor/channels/:id/disable",
	}
	for _, want := range expected {
		require.Contains(t, registered, want, "endpoint %s must be registered", want)
	}
	require.Len(t, registered, len(expected), "no extra route may be registered under the admin group")

	// every registered path lives under the authenticated admin prefix; a route
	// outside it would bypass the admin middleware.
	for key := range registered {
		require.Contains(t, key, "/api/v1/admin/upstream-monitor/", "%s must live under the admin prefix", key)
	}

	// a nil handler must not panic: wiring is optional per deployment.
	require.NotPanics(t, func() {
		RegisterUpstreamMonitorRoutes(router.Group("/api/v1/admin"), nil)
	})
	require.NotPanics(t, func() {
		RegisterUpstreamMonitorRoutes(nil, handler)
	})
}
