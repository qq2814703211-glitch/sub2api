package handler

import (
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// requireAdminSubject 读管理端操作者用户 ID（adminAuth 已注入 AuthSubject）。
func (h *AdminTeamHandler) requireAdminSubject(c *gin.Context) (int64, bool) {
	subject, ok := middleware.GetAuthSubjectFromContext(c)
	if !ok || subject.UserID <= 0 {
		response.Unauthorized(c, "User not authenticated")
		return 0, false
	}
	return subject.UserID, true
}

// 管理端团队 HTTP 接入（GloryCode 0.3.20 / gc320-team）。
// 参考：kiss-kedaya/sub2api 2.5.33 @ 8847cdeb 的 handler/admin_team_handler.go。
// 路由挂在 /api/v1/admin/teams 与 /api/v1/admin/users/:id/teams（adminAuth + auditLog + stepUp 由上层组挂载）。

// AdminTeamHandler 管理端团队处理器。
type AdminTeamHandler struct {
	teamService *service.TeamService
}

// NewAdminTeamHandler 构造管理端团队处理器。
func NewAdminTeamHandler(teamService *service.TeamService) *AdminTeamHandler {
	return &AdminTeamHandler{teamService: teamService}
}

func (h *AdminTeamHandler) service() (*service.TeamService, bool) {
	if h == nil || h.teamService == nil {
		return nil, false
	}
	return h.teamService, true
}

// List GET /api/v1/admin/teams
func (h *AdminTeamHandler) List(c *gin.Context) {
	svc, ok := h.service()
	if !ok {
		response.ErrorFrom(c, service.ErrServiceUnavailable)
		return
	}
	page, pageSize := response.ParsePagination(c)
	items, pageRes, err := svc.AdminListTeams(c.Request.Context(), pagination.PaginationParams{
		Page:     page,
		PageSize: pageSize,
	}, strings.TrimSpace(c.Query("status")), strings.TrimSpace(c.Query("search")))
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Paginated(c, items, pageRes.Total, pageRes.Page, pageRes.PageSize)
}

// Get GET /api/v1/admin/teams/:id
func (h *AdminTeamHandler) Get(c *gin.Context) {
	svc, ok := h.service()
	if !ok {
		response.ErrorFrom(c, service.ErrServiceUnavailable)
		return
	}
	teamID, ok := parseTeamPathID(c, "id")
	if !ok {
		return
	}
	team, err := svc.AdminGetTeam(c.Request.Context(), teamID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, team)
}

type adminUpdateTeamRequest struct {
	Name                   *string `json:"name"`
	MaxAPIKeys             *int    `json:"max_api_keys"`
	AllowMemberKeyCreation *bool   `json:"allow_member_key_creation"`
}

// Update PUT /api/v1/admin/teams/:id
func (h *AdminTeamHandler) Update(c *gin.Context) {
	svc, ok := h.service()
	if !ok {
		response.ErrorFrom(c, service.ErrServiceUnavailable)
		return
	}
	teamID, ok := parseTeamPathID(c, "id")
	if !ok {
		return
	}
	var req adminUpdateTeamRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request parameters")
		return
	}
	team, err := svc.AdminUpdateTeam(c.Request.Context(), teamID, req.Name, req.MaxAPIKeys, req.AllowMemberKeyCreation)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, team)
}

type adminSetTeamStatusRequest struct {
	Status string `json:"status"`
}

// SetStatus POST /api/v1/admin/teams/:id/status
func (h *AdminTeamHandler) SetStatus(c *gin.Context) {
	svc, ok := h.service()
	if !ok {
		response.ErrorFrom(c, service.ErrServiceUnavailable)
		return
	}
	teamID, ok := parseTeamPathID(c, "id")
	if !ok {
		return
	}
	var req adminSetTeamStatusRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request parameters")
		return
	}
	team, err := svc.AdminSetTeamStatus(c.Request.Context(), teamID, strings.ToLower(strings.TrimSpace(req.Status)))
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, team)
}

type adminAdjustTeamBalanceRequest struct {
	Amount float64 `json:"amount"`
	RefID  string  `json:"ref_id"`
	Note   string  `json:"note"`
}

// AdjustBalance POST /api/v1/admin/teams/:id/balance
func (h *AdminTeamHandler) AdjustBalance(c *gin.Context) {
	svc, ok := h.service()
	if !ok {
		response.ErrorFrom(c, service.ErrServiceUnavailable)
		return
	}
	teamID, ok := parseTeamPathID(c, "id")
	if !ok {
		return
	}
	adminID, ok := h.requireAdminSubject(c)
	if !ok {
		return
	}
	var req adminAdjustTeamBalanceRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request parameters")
		return
	}
	entry, err := svc.AdminAdjustTeamBalance(c.Request.Context(), teamID, adminID, req.Amount, req.RefID, req.Note)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, entry)
}

// ListMembers GET /api/v1/admin/teams/:id/members
func (h *AdminTeamHandler) ListMembers(c *gin.Context) {
	svc, ok := h.service()
	if !ok {
		response.ErrorFrom(c, service.ErrServiceUnavailable)
		return
	}
	teamID, ok := parseTeamPathID(c, "id")
	if !ok {
		return
	}
	members, err := svc.AdminListTeamMembers(c.Request.Context(), teamID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, gin.H{"items": members})
}

// RemoveMember DELETE /api/v1/admin/teams/:id/members/:user_id
func (h *AdminTeamHandler) RemoveMember(c *gin.Context) {
	svc, ok := h.service()
	if !ok {
		response.ErrorFrom(c, service.ErrServiceUnavailable)
		return
	}
	teamID, ok := parseTeamPathID(c, "id")
	if !ok {
		return
	}
	userID, ok := parseTeamPathID(c, "user_id")
	if !ok {
		return
	}
	if err := svc.AdminRemoveTeamMember(c.Request.Context(), teamID, userID); err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, gin.H{"message": "Team member removed"})
}

// ListUsage GET /api/v1/admin/teams/:id/usage
func (h *AdminTeamHandler) ListUsage(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	if c.Query("view") == "summary" {
		h.GetUsageSummary(c)
		return
	}
	svc, ok := h.service()
	if !ok {
		response.ErrorFrom(c, service.ErrServiceUnavailable)
		return
	}
	teamID, ok := parseTeamPathID(c, "id")
	if !ok {
		return
	}
	query, ok := parseTeamUsageQuery(c)
	if !ok {
		return
	}
	items, page, err := svc.AdminListTeamUsage(c.Request.Context(), teamID, query)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Paginated(c, items, page.Total, page.Page, page.PageSize)
}

// GetUsageSummary GET /api/v1/admin/teams/:id/usage/summary
func (h *AdminTeamHandler) GetUsageSummary(c *gin.Context) {
	svc, ok := h.service()
	if !ok {
		response.ErrorFrom(c, service.ErrServiceUnavailable)
		return
	}
	teamID, ok := parseTeamPathID(c, "id")
	if !ok {
		return
	}
	start, end, ok := parseTeamUsageDates(c)
	if !ok {
		return
	}
	summary, err := svc.AdminGetTeamUsageSummary(c.Request.Context(), teamID, start, end)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, summary)
}

// ListLedger GET /api/v1/admin/teams/:id/ledger
func (h *AdminTeamHandler) ListLedger(c *gin.Context) {
	svc, ok := h.service()
	if !ok {
		response.ErrorFrom(c, service.ErrServiceUnavailable)
		return
	}
	teamID, ok := parseTeamPathID(c, "id")
	if !ok {
		return
	}
	page, pageSize := response.ParsePagination(c)
	items, pageRes, err := svc.AdminListTeamLedger(c.Request.Context(), teamID, pagination.PaginationParams{
		Page:     page,
		PageSize: pageSize,
	})
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Paginated(c, items, pageRes.Total, pageRes.Page, pageRes.PageSize)
}

// Dissolve DELETE /api/v1/admin/teams/:id
func (h *AdminTeamHandler) Dissolve(c *gin.Context) {
	svc, ok := h.service()
	if !ok {
		response.ErrorFrom(c, service.ErrServiceUnavailable)
		return
	}
	teamID, ok := parseTeamPathID(c, "id")
	if !ok {
		return
	}
	res, err := svc.AdminDissolveTeam(c.Request.Context(), teamID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, res)
}

// ListUserTeams GET /api/v1/admin/users/:id/teams
func (h *AdminTeamHandler) ListUserTeams(c *gin.Context) {
	svc, ok := h.service()
	if !ok {
		response.ErrorFrom(c, service.ErrServiceUnavailable)
		return
	}
	userID, ok := parseTeamPathID(c, "id")
	if !ok {
		return
	}
	records, err := svc.AdminListUserTeams(c.Request.Context(), userID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, gin.H{"items": records})
}
