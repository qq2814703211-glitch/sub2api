package handler

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// 团队协作 HTTP 接入（GloryCode 0.3.20 / gc320-team）。
// 参考：kiss-kedaya/sub2api 2.5.33 @ 8847cdeb 的 handler/team_handler.go。
// 第一阶段：建团队、读自己的团队、跨团队拒绝、邀请全生命周期（含只消费一次）；
// 钱包/解散/转让/用量/团队 Key/管理端在后续阶段追加（路由同步挂载）。

const teamSensitiveBodyMaxBytes = 64 * 1024

// TeamCollaborationHandler 团队协作用户面处理器。
type TeamCollaborationHandler struct {
	teamService *service.TeamService
}

// NewTeamCollaborationHandler 构造团队协作处理器。
func NewTeamCollaborationHandler(teamService *service.TeamService) *TeamCollaborationHandler {
	return &TeamCollaborationHandler{teamService: teamService}
}

// requireInteractiveUser 只接受交互式浏览器会话（auth_method 为空或 "jwt"），
// 个人接口密钥（user_api_key）与其他机器凭证一律 403 PERSONAL_API_KEY_FORBIDDEN。
func (h *TeamCollaborationHandler) requireInteractiveUser(c *gin.Context) (int64, bool) {
	if c == nil || c.Request == nil {
		return 0, false
	}
	authMethod := strings.TrimSpace(c.GetString("auth_method"))
	if authMethod == service.PersonalAPIKeyAuthMethod || (authMethod != "" && authMethod != service.AuditAuthMethodJWT) {
		response.ErrorFrom(c, service.ErrTeamPersonalAPIKeyForbidden)
		return 0, false
	}
	subject, ok := middleware2.GetAuthSubjectFromContext(c)
	if !ok || subject.UserID <= 0 {
		response.Unauthorized(c, "User not authenticated")
		return 0, false
	}
	if h == nil || h.teamService == nil {
		response.ErrorFrom(c, service.ErrServiceUnavailable)
		return 0, false
	}
	return subject.UserID, true
}

func parseTeamPathID(c *gin.Context, param string) (int64, bool) {
	id, err := strconv.ParseInt(c.Param(param), 10, 64)
	if err != nil || id <= 0 {
		response.BadRequest(c, "Invalid "+param)
		return 0, false
	}
	return id, true
}

// ListMyTeams GET /api/v1/teams
func (h *TeamCollaborationHandler) ListMyTeams(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	userID, ok := h.requireInteractiveUser(c)
	if !ok {
		return
	}
	teams, err := h.teamService.ListMyTeams(c.Request.Context(), userID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, gin.H{"items": teams})
}

// CreateTeam POST /api/v1/teams
func (h *TeamCollaborationHandler) CreateTeam(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	userID, ok := h.requireInteractiveUser(c)
	if !ok {
		return
	}
	var req service.CreateTeamRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request parameters")
		return
	}
	detail, err := h.teamService.CreateTeam(c.Request.Context(), userID, req)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, detail)
}

// GetTeamDetail GET /api/v1/teams/:id
func (h *TeamCollaborationHandler) GetTeamDetail(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	userID, ok := h.requireInteractiveUser(c)
	if !ok {
		return
	}
	teamID, ok := parseTeamPathID(c, "id")
	if !ok {
		return
	}
	detail, err := h.teamService.GetTeamDetail(c.Request.Context(), teamID, userID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, detail)
}

// UpdateTeam PATCH /api/v1/teams/:id
func (h *TeamCollaborationHandler) UpdateTeam(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	userID, ok := h.requireInteractiveUser(c)
	if !ok {
		return
	}
	teamID, ok := parseTeamPathID(c, "id")
	if !ok {
		return
	}
	var req service.UpdateTeamRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request parameters")
		return
	}
	updated, err := h.teamService.UpdateTeam(c.Request.Context(), teamID, userID, req)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, updated)
}

// ListMembers GET /api/v1/teams/:id/members
func (h *TeamCollaborationHandler) ListMembers(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	userID, ok := h.requireInteractiveUser(c)
	if !ok {
		return
	}
	teamID, ok := parseTeamPathID(c, "id")
	if !ok {
		return
	}
	list := h.teamService.ListMembers
	if c.Query("view") == "directory" {
		list = h.teamService.TeamDirectory
	}
	members, err := list(c.Request.Context(), teamID, userID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, gin.H{"items": members})
}

// UpdateMember PATCH /api/v1/teams/:id/members/:user_id
func (h *TeamCollaborationHandler) UpdateMember(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	userID, ok := h.requireInteractiveUser(c)
	if !ok {
		return
	}
	teamID, ok := parseTeamPathID(c, "id")
	if !ok {
		return
	}
	targetUserID, ok := parseTeamPathID(c, "user_id")
	if !ok {
		return
	}
	var req service.UpdateTeamMemberRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request parameters")
		return
	}
	updated, err := h.teamService.UpdateMember(c.Request.Context(), teamID, userID, targetUserID, req)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, updated)
}

// ResetMemberQuota POST /api/v1/teams/:id/members/:user_id/reset-quota
func (h *TeamCollaborationHandler) ResetMemberQuota(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	userID, ok := h.requireInteractiveUser(c)
	if !ok {
		return
	}
	teamID, ok := parseTeamPathID(c, "id")
	if !ok {
		return
	}
	targetUserID, ok := parseTeamPathID(c, "user_id")
	if !ok {
		return
	}
	updated, err := h.teamService.ResetMemberQuota(c.Request.Context(), teamID, userID, targetUserID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, updated)
}

// RemoveMember DELETE /api/v1/teams/:id/members/:user_id
func (h *TeamCollaborationHandler) RemoveMember(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	userID, ok := h.requireInteractiveUser(c)
	if !ok {
		return
	}
	teamID, ok := parseTeamPathID(c, "id")
	if !ok {
		return
	}
	targetUserID, ok := parseTeamPathID(c, "user_id")
	if !ok {
		return
	}
	if err := h.teamService.RemoveMember(c.Request.Context(), teamID, userID, targetUserID); err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, gin.H{"message": "Member removed"})
}

// LeaveTeam POST /api/v1/teams/:id/leave
func (h *TeamCollaborationHandler) LeaveTeam(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	userID, ok := h.requireInteractiveUser(c)
	if !ok {
		return
	}
	teamID, ok := parseTeamPathID(c, "id")
	if !ok {
		return
	}
	if err := h.teamService.LeaveTeam(c.Request.Context(), teamID, userID); err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, gin.H{"message": "Left team successfully"})
}

// ListTeamInvitations GET /api/v1/teams/:id/invitations
func (h *TeamCollaborationHandler) ListTeamInvitations(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	userID, ok := h.requireInteractiveUser(c)
	if !ok {
		return
	}
	teamID, ok := parseTeamPathID(c, "id")
	if !ok {
		return
	}
	page, pageSize := response.ParsePagination(c)
	items, pageRes, err := h.teamService.ListTeamInvitations(c.Request.Context(), teamID, userID, pagination.PaginationParams{
		Page:     page,
		PageSize: pageSize,
	})
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Paginated(c, items, pageRes.Total, pageRes.Page, pageRes.PageSize)
}

// CreateInvitation POST /api/v1/teams/:id/invitations
func (h *TeamCollaborationHandler) CreateInvitation(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	userID, ok := h.requireInteractiveUser(c)
	if !ok {
		return
	}
	teamID, ok := parseTeamPathID(c, "id")
	if !ok {
		return
	}
	if c.Request == nil || c.Request.Body == nil {
		response.BadRequest(c, "Invalid request parameters")
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, teamSensitiveBodyMaxBytes)
	var req service.CreateTeamInvitationRequest
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), `"invitee_user_id"`) {
			response.BadRequest(c, "invitee_user_id is not supported; invite by invitee_email or link")
			return
		}
		response.BadRequest(c, "Invalid request parameters")
		return
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		response.BadRequest(c, "Invalid request parameters")
		return
	}
	created, err := h.teamService.CreateInvitation(c.Request.Context(), teamID, userID, req)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, created)
}

// RevokeInvitation DELETE /api/v1/teams/:id/invitations/:invite_id
func (h *TeamCollaborationHandler) RevokeInvitation(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	userID, ok := h.requireInteractiveUser(c)
	if !ok {
		return
	}
	teamID, ok := parseTeamPathID(c, "id")
	if !ok {
		return
	}
	inviteID, ok := parseTeamPathID(c, "invite_id")
	if !ok {
		return
	}
	if err := h.teamService.RevokeInvitation(c.Request.Context(), teamID, userID, inviteID); err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, gin.H{"message": "Invitation revoked"})
}

// ListMyInvitations GET /api/v1/teams/invitations/mine
func (h *TeamCollaborationHandler) ListMyInvitations(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	userID, ok := h.requireInteractiveUser(c)
	if !ok {
		return
	}
	items, err := h.teamService.ListMyInvitations(c.Request.Context(), userID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, gin.H{"items": items})
}

// GetInvitationPreview GET /api/v1/teams/invitations/preview?token=...
func (h *TeamCollaborationHandler) GetInvitationPreview(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	if c == nil || c.Request == nil {
		return
	}
	authMethod := strings.TrimSpace(c.GetString("auth_method"))
	if authMethod == service.PersonalAPIKeyAuthMethod || (authMethod != "" && authMethod != service.AuditAuthMethodJWT) {
		response.ErrorFrom(c, service.ErrTeamPersonalAPIKeyForbidden)
		return
	}
	if h == nil || h.teamService == nil {
		response.ErrorFrom(c, service.ErrServiceUnavailable)
		return
	}
	var viewerUserID int64
	if subject, ok := middleware2.GetAuthSubjectFromContext(c); ok && subject.UserID > 0 {
		viewerUserID = subject.UserID
	}
	token := strings.TrimSpace(c.Query("token"))
	if token == "" {
		response.BadRequest(c, "Invitation token is required")
		return
	}
	preview, err := h.teamService.GetInvitationPreview(c.Request.Context(), token, viewerUserID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, preview)
}

type acceptInvitationRequest struct {
	Token string `json:"token" binding:"required"`
}

// AcceptInvitation POST /api/v1/teams/invitations/accept
func (h *TeamCollaborationHandler) AcceptInvitation(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	userID, ok := h.requireInteractiveUser(c)
	if !ok {
		return
	}
	var req acceptInvitationRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invitation token is required")
		return
	}
	member, err := h.teamService.AcceptInvitationByToken(c.Request.Context(), req.Token, userID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, member)
}

// AcceptInvitationByID POST /api/v1/teams/invitations/:invite_id/accept
func (h *TeamCollaborationHandler) AcceptInvitationByID(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	userID, ok := h.requireInteractiveUser(c)
	if !ok {
		return
	}
	inviteID, ok := parseTeamPathID(c, "invite_id")
	if !ok {
		return
	}
	member, err := h.teamService.AcceptInvitationByID(c.Request.Context(), inviteID, userID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, member)
}

// DeclineInvitation POST /api/v1/teams/invitations/:invite_id/decline
func (h *TeamCollaborationHandler) DeclineInvitation(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	userID, ok := h.requireInteractiveUser(c)
	if !ok {
		return
	}
	inviteID, ok := parseTeamPathID(c, "invite_id")
	if !ok {
		return
	}
	if err := h.teamService.DeclineInvitation(c.Request.Context(), inviteID, userID); err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, gin.H{"message": "Invitation declined"})
}

// DepositToTeam POST /api/v1/teams/:id/wallet/deposit
func (h *TeamCollaborationHandler) DepositToTeam(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	userID, ok := h.requireInteractiveUser(c)
	if !ok {
		return
	}
	teamID, ok := parseTeamPathID(c, "id")
	if !ok {
		return
	}
	var req service.TeamDepositRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request parameters")
		return
	}
	res, err := h.teamService.DepositToTeam(c.Request.Context(), teamID, userID, req)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, res)
}

// WithdrawFromTeam POST /api/v1/teams/:id/wallet/withdraw
func (h *TeamCollaborationHandler) WithdrawFromTeam(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	userID, ok := h.requireInteractiveUser(c)
	if !ok {
		return
	}
	teamID, ok := parseTeamPathID(c, "id")
	if !ok {
		return
	}
	var req service.TeamWithdrawRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request parameters")
		return
	}
	res, err := h.teamService.WithdrawFromTeam(c.Request.Context(), teamID, userID, req)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, res)
}

// ListWalletLedger GET /api/v1/teams/:id/wallet/ledger
func (h *TeamCollaborationHandler) ListWalletLedger(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	userID, ok := h.requireInteractiveUser(c)
	if !ok {
		return
	}
	teamID, ok := parseTeamPathID(c, "id")
	if !ok {
		return
	}
	page, pageSize := response.ParsePagination(c)
	items, pageRes, err := h.teamService.ListWalletLedger(c.Request.Context(), teamID, userID, pagination.PaginationParams{
		Page:     page,
		PageSize: pageSize,
	})
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Paginated(c, items, pageRes.Total, pageRes.Page, pageRes.PageSize)
}

// TransferOwnership POST /api/v1/teams/:id/transfer-ownership
func (h *TeamCollaborationHandler) TransferOwnership(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	userID, ok := h.requireInteractiveUser(c)
	if !ok {
		return
	}
	teamID, ok := parseTeamPathID(c, "id")
	if !ok {
		return
	}
	var req service.TransferOwnershipRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request parameters")
		return
	}
	updated, err := h.teamService.TransferOwnership(c.Request.Context(), teamID, userID, req.TargetUserID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, updated)
}

// DissolveTeam DELETE /api/v1/teams/:id
func (h *TeamCollaborationHandler) DissolveTeam(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	userID, ok := h.requireInteractiveUser(c)
	if !ok {
		return
	}
	teamID, ok := parseTeamPathID(c, "id")
	if !ok {
		return
	}
	res, err := h.teamService.DissolveTeam(c.Request.Context(), teamID, userID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, res)
}

// GetTeamUsage GET /api/v1/teams/:id/usage
func (h *TeamCollaborationHandler) GetTeamUsage(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	userID, ok := h.requireInteractiveUser(c)
	if !ok {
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
	items, page, err := h.teamService.ListTeamUsage(c.Request.Context(), teamID, userID, query)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Paginated(c, items, page.Total, page.Page, page.PageSize)
}

// GetTeamUsageSummary GET /api/v1/teams/:id/usage/summary
func (h *TeamCollaborationHandler) GetTeamUsageSummary(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	userID, ok := h.requireInteractiveUser(c)
	if !ok {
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
	summary, err := h.teamService.GetTeamUsageSummary(c.Request.Context(), teamID, userID, start, end)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, summary)
}

// parseTeamUsageQuery accepts the same request filters for members and site admins.
func parseTeamUsageQuery(c *gin.Context) (service.TeamUsageQuery, bool) {
	var query service.TeamUsageQuery
	start, end, ok := parseTeamUsageDates(c)
	if !ok {
		return query, false
	}
	query.StartDate, query.EndDate = start, end
	page, size := response.ParsePagination(c)
	query.Page = pagination.PaginationParams{Page: page, PageSize: size, SortBy: "created_at", SortOrder: c.Query("sort_order")}
	if strings.EqualFold(c.Query("sort_by"), "model") {
		query.Page.SortBy = "model"
	}
	f := &query.Filters
	f.Model = strings.TrimSpace(c.Query("model"))
	f.RequestID = strings.TrimSpace(c.Query("request_id"))
	for _, field := range []struct {
		name string
		id   *int64
	}{
		{"user_id", &f.UserID}, {"api_key_id", &f.APIKeyID}, {"group_id", &f.GroupID},
	} {
		raw := strings.TrimSpace(c.Query(field.name))
		if raw == "" {
			continue
		}
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id <= 0 {
			response.BadRequest(c, "Invalid "+field.name)
			return query, false
		}
		*field.id = id
	}
	if raw := strings.TrimSpace(c.Query("request_type")); raw != "" {
		parsed, err := service.ParseUsageRequestType(raw)
		if err != nil {
			response.BadRequest(c, err.Error())
			return query, false
		}
		val := int16(parsed)
		f.RequestType = &val
	} else if raw := strings.TrimSpace(c.Query("stream")); raw != "" {
		stream, err := strconv.ParseBool(raw)
		if err != nil {
			response.BadRequest(c, "Invalid stream")
			return query, false
		}
		f.Stream = &stream
	}
	return query, true
}

// GetTeamUsageMembers GET /api/v1/teams/:id/usage/members
func (h *TeamCollaborationHandler) GetTeamUsageMembers(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	userID, ok := h.requireInteractiveUser(c)
	if !ok {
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
	items, err := h.teamService.GetTeamMemberUsageBreakdown(c.Request.Context(), teamID, userID, start, end)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, gin.H{"items": items})
}

// parseTeamUsageDates 解析 start_date/end_date（YYYY-MM-DD，缺省由服务层补默认窗口）。
func parseTeamUsageDates(c *gin.Context) (time.Time, time.Time, bool) {
	var start, end time.Time
	if raw := strings.TrimSpace(c.Query("start_date")); raw != "" {
		parsed, err := time.ParseInLocation("2006-01-02", raw, time.Local)
		if err != nil {
			response.BadRequest(c, "Invalid start_date")
			return time.Time{}, time.Time{}, false
		}
		start = parsed
	}
	if raw := strings.TrimSpace(c.Query("end_date")); raw != "" {
		parsed, err := time.ParseInLocation("2006-01-02", raw, time.Local)
		if err != nil {
			response.BadRequest(c, "Invalid end_date")
			return time.Time{}, time.Time{}, false
		}
		end = parsed
	}
	return start, end, true
}
