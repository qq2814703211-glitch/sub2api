package routes

import (
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// RegisterTeamRoutes 挂载用户面团队协作接口（`/api/v1/teams*`）。
// 参考：kiss-kedaya/sub2api 2.5.33 @ 8847cdeb 的 server/routes/teams.go。
// 本机适配：无 KeyVerification 限流器（用 Global/Heavy 替代）、无 TablePagination 中间件。
func RegisterTeamRoutes(
	v1 *gin.RouterGroup,
	h *handler.Handlers,
	jwtAuth middleware.JWTAuthMiddleware,
	optionalJWTAuth middleware.OptionalJWTAuthMiddleware,
	auditLog middleware.AuditLogMiddleware,
	settingService *service.SettingService,
	panelRateLimiter *middleware.PanelRateLimiter,
) {
	if v1 == nil || h == nil || h.Team == nil {
		return
	}

	// 邀请落地页预览：可选登录（匿名可读，带登录态时附 already_member）。
	preview := v1.Group("/teams")
	if panelRateLimiter != nil {
		preview.Use(panelRateLimiter.PublicIP())
	}
	if optionalJWTAuth != nil {
		preview.Use(gin.HandlerFunc(optionalJWTAuth))
	}
	if settingService != nil {
		preview.Use(middleware.BackendModeUserGuard(settingService))
	}
	if panelRateLimiter != nil {
		preview.Use(panelRateLimiter.Global())
	}
	preview.GET("/invitations/preview", h.Team.GetInvitationPreview)

	// 认证组：交互式 JWT；个人接口密钥在 handler 层 403。
	teams := v1.Group("/teams")
	if jwtAuth != nil {
		teams.Use(gin.HandlerFunc(jwtAuth))
	}
	if settingService != nil {
		teams.Use(middleware.BackendModeUserGuard(settingService))
	}
	if panelRateLimiter != nil {
		teams.Use(panelRateLimiter.Global())
	}
	if auditLog != nil {
		teams.Use(gin.HandlerFunc(auditLog))
	}

	heavyLimit := gin.HandlerFunc(func(c *gin.Context) { c.Next() })
	if panelRateLimiter != nil {
		heavyLimit = panelRateLimiter.Heavy()
	}

	// 团队列表与创建
	teams.GET("", h.Team.ListMyTeams)
	teams.POST("", h.Team.CreateTeam)

	// 我的邀请
	teams.GET("/invitations/mine", h.Team.ListMyInvitations)
	teams.POST("/invitations/accept", h.Team.AcceptInvitation)
	teams.POST("/invitations/:invite_id/accept", h.Team.AcceptInvitationByID)
	teams.POST("/invitations/:invite_id/decline", h.Team.DeclineInvitation)

	// 团队详情与变更
	teams.GET("/:id", h.Team.GetTeamDetail)
	teams.PATCH("/:id", h.Team.UpdateTeam)
	teams.DELETE("/:id", h.Team.DissolveTeam)

	// 团队钱包（独立钱包，与个人余额严格分离）
	teams.POST("/:id/wallet/deposit", h.Team.DepositToTeam)
	teams.POST("/:id/wallet/withdraw", h.Team.WithdrawFromTeam)
	teams.GET("/:id/wallet/ledger", h.Team.ListWalletLedger)

	// 所有权转让
	teams.POST("/:id/transfer-ownership", h.Team.TransferOwnership)

	// 团队用量
	teams.GET("/:id/usage", h.Team.GetTeamUsage)
	teams.GET("/:id/usage/summary", h.Team.GetTeamUsageSummary)
	teams.GET("/:id/usage/members", h.Team.GetTeamUsageMembers)

	// 成员与退出
	teams.GET("/:id/members", h.Team.ListMembers)
	teams.PATCH("/:id/members/:user_id", h.Team.UpdateMember)
	teams.POST("/:id/members/:user_id/reset-quota", h.Team.ResetMemberQuota)
	teams.DELETE("/:id/members/:user_id", h.Team.RemoveMember)
	teams.POST("/:id/leave", h.Team.LeaveTeam)

	// 团队 API Key 生命周期
	teams.GET("/:id/api-keys", h.Team.ListTeamAPIKeys)
	teams.POST("/:id/api-keys", h.Team.CreateTeamAPIKey)
	teams.PUT("/:id/api-keys/:key_id", h.Team.UpdateTeamAPIKey)
	teams.DELETE("/:id/api-keys/:key_id", h.Team.DeleteTeamAPIKey)

	// 邀请管理
	teams.GET("/:id/invitations", heavyLimit, h.Team.ListTeamInvitations)
	teams.POST("/:id/invitations", h.Team.CreateInvitation)
	teams.DELETE("/:id/invitations/:invite_id", h.Team.RevokeInvitation)
}
