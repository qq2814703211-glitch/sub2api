package routes

import (
	"github.com/Wei-Shaw/sub2api/internal/handler"

	"github.com/gin-gonic/gin"
)

// 管理端团队路由（GloryCode 0.3.20 / gc320-team）。
// 参考：kiss-kedaya/sub2api 2.5.33 @ 8847cdeb 的 routes/admin.go registerAdminTeamRoutes。
//
// 挂载位置：admin 组内（adminAuth + panelRateLimiter + auditLog + AdminComplianceGuard 已生效）。
// 读写均需管理员身份；余额调账与解散属高风险变更，与参考一致由 admin 组整体覆盖，
// 本机 stepUpAuth 未在参考的团队路由上单独挂载，故保持一致（不额外加限制）。

// registerAdminTeamRoutes 挂载 /api/v1/admin/teams* 与 /api/v1/admin/users/:id/teams。
func registerAdminTeamRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	if h == nil || h.AdminTeam == nil {
		return
	}
	team := h.AdminTeam
	teams := admin.Group("/teams")
	{
		teams.GET("", team.List)
		teams.GET("/:id", team.Get)
		teams.PUT("/:id", team.Update)
		teams.POST("/:id/status", team.SetStatus)
		teams.POST("/:id/balance", team.AdjustBalance)
		teams.GET("/:id/members", team.ListMembers)
		teams.DELETE("/:id/members/:user_id", team.RemoveMember)
		teams.GET("/:id/usage", team.ListUsage)
		teams.GET("/:id/usage/summary", team.GetUsageSummary)
		teams.GET("/:id/ledger", team.ListLedger)
		teams.DELETE("/:id", team.Dissolve)
	}
	admin.GET("/users/:id/teams", team.ListUserTeams)
}

// RegisterAdminTeamRoutesForTest 测试专用：把管理端团队路由挂到 /api/v1/admin，
// 不附带 adminAuth/审计中间件（测试用假主体头模拟已认证管理员）。
func RegisterAdminTeamRoutesForTest(v1 *gin.RouterGroup, h *handler.Handlers) {
	admin := v1.Group("/admin")
	registerAdminTeamRoutes(admin, h)
}
