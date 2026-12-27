package routes

// Upstream-monitor admin route registration (GloryCode 0.3.20, lane up-bind,
// segment M01).
//
// The group inherits everything RegisterAdminRoutes already puts on the admin
// group — admin authentication, the panel rate limiter, audit logging, the
// compliance guard — so no upstream-monitor route is reachable anonymously and
// no separate auth path is introduced here. The caller (integrate) passes the
// handler; this file owns the path table only.

import (
	"github.com/gin-gonic/gin"

	"github.com/Wei-Shaw/sub2api/internal/handler/admin"
)

// RegisterUpstreamMonitorRoutes mounts the upstream-monitor endpoints under the
// existing admin group. The group carries admin authentication, the panel rate
// limiter, audit logging and the compliance guard, so no route added here is
// reachable anonymously and no second auth path exists.
//
// The handler travels as an argument rather than through handler.Handlers so
// this file does not have to touch the shared handler registry: wiring it into
// RegisterAdminRoutes belongs to the integration pass, which decides when the
// monitor is enabled per deployment.
//
// It is a no-op when the handler was not wired, so a build without the monitor
// does not panic on startup.
func RegisterUpstreamMonitorRoutes(adminGroup *gin.RouterGroup, h *admin.UpstreamMonitorHandler) {
	admin.RegisterUpstreamMonitorRoutes(adminGroup, h)
}
