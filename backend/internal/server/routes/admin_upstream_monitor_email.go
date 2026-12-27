package routes

import (
	"github.com/Wei-Shaw/sub2api/internal/handler"

	"github.com/gin-gonic/gin"
)

// N 段（lane up-mail）的最小注册点：上游监控订阅邮件的独立子资源。
//
// 单独抽成一个函数，是为了让验收测试挂载的正是生产用的同一段注册逻辑，
// 而不是测试里另抄一遍路由字符串。
func registerUpstreamMonitorEmailSettings(adminSettings *gin.RouterGroup, h *handler.Handlers) {
	if adminSettings == nil || h == nil || h.Admin == nil || h.Admin.UpstreamMonitorEmail == nil {
		return
	}
	adminSettings.GET("/upstream-monitor-email", h.Admin.UpstreamMonitorEmail.GetUpstreamMonitorEmail)
	adminSettings.PUT("/upstream-monitor-email", h.Admin.UpstreamMonitorEmail.UpdateUpstreamMonitorEmail)
}

// RegisterAdminUpstreamMonitorEmailRoutesForTest 测试专用：只挂本子资源，
// 不附带 adminAuth / 审计 / 面板限流中间件（测试用假主体直接调用）。
func RegisterAdminUpstreamMonitorEmailRoutesForTest(v1 *gin.RouterGroup, h *handler.Handlers) {
	adminSettings := v1.Group("/admin").Group("/settings")
	registerUpstreamMonitorEmailSettings(adminSettings, h)
}
