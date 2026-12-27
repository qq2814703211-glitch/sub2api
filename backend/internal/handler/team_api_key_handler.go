package handler

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// 团队 API Key 生命周期 HTTP 接入（GloryCode 0.3.20 / gc320-team）。
// 参考：kiss-kedaya/sub2api 2.5.33 @ 8847cdeb 的 handler/team_api_key_handler.go。
// 本机适配：无 KeyVerificationService 中间件（交互式会话 + 角色校验在 service 层），
// 无 TablePagination。

// teamAPIKeyDTO 团队 Key 响应体：永不返回明文 key（仅创建时返回一次）。
type teamAPIKeyDTO struct {
	ID               int64    `json:"id"`
	UserID           int64    `json:"user_id"`
	TeamID           *int64   `json:"team_id,omitempty"`
	Name             string   `json:"name"`
	GroupID          *int64   `json:"group_id"`
	Status           string   `json:"status"`
	KeyPrefix        string   `json:"key_prefix"`
	IPWhitelist      []string `json:"ip_whitelist,omitempty"`
	IPBlacklist      []string `json:"ip_blacklist,omitempty"`
	ConcurrencyLimit int      `json:"concurrency_limit"`
	Quota            float64  `json:"quota"`
	QuotaUsed        float64  `json:"quota_used"`
	ExpiresAt        *string  `json:"expires_at"`
	RateLimit5h      float64  `json:"rate_limit_5h"`
	RateLimit1d      float64  `json:"rate_limit_1d"`
	RateLimit7d      float64  `json:"rate_limit_7d"`
	Usage5h          float64  `json:"usage_5h"`
	Usage1d          float64  `json:"usage_1d"`
	Usage7d          float64  `json:"usage_7d"`
	CreatedAt        string   `json:"created_at"`
	UpdatedAt        string   `json:"updated_at"`
}

// maskTeamAPIKeyPrefix 只暴露 Key 前几位，避免响应泄露可用凭证。
func maskTeamAPIKeyPrefix(key string) string {
	trimmed := strings.TrimSpace(key)
	if len(trimmed) <= 6 {
		return ""
	}
	return trimmed[:6] + "…"
}

func teamAPIKeyToDTO(k *service.APIKey, rawKey string) *teamAPIKeyDTO {
	if k == nil {
		return nil
	}
	out := &teamAPIKeyDTO{
		ID:               k.ID,
		UserID:           k.UserID,
		TeamID:           k.TeamID,
		Name:             k.Name,
		GroupID:          k.GroupID,
		Status:           k.Status,
		KeyPrefix:        maskTeamAPIKeyPrefix(k.Key),
		IPWhitelist:      k.IPWhitelist,
		IPBlacklist:      k.IPBlacklist,
		ConcurrencyLimit: k.ConcurrencyLimit,
		Quota:            k.Quota,
		QuotaUsed:        k.QuotaUsed,
		RateLimit5h:      k.RateLimit5h,
		RateLimit1d:      k.RateLimit1d,
		RateLimit7d:      k.RateLimit7d,
		Usage5h:          k.Usage5h,
		Usage1d:          k.Usage1d,
		Usage7d:          k.Usage7d,
		CreatedAt:        k.CreatedAt.Format("2006-01-02T15:04:05Z07:00"),
		UpdatedAt:        k.UpdatedAt.Format("2006-01-02T15:04:05Z07:00"),
	}
	if k.ExpiresAt != nil {
		v := k.ExpiresAt.Format("2006-01-02T15:04:05Z07:00")
		out.ExpiresAt = &v
	}
	if rawKey != "" {
		out.KeyPrefix = rawKey
	}
	return out
}

// ListTeamAPIKeys GET /api/v1/teams/:id/api-keys
func (h *TeamCollaborationHandler) ListTeamAPIKeys(c *gin.Context) {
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
	filters := service.TeamAPIKeyListFilters{Status: strings.TrimSpace(c.Query("status"))}
	items, pageRes, err := h.teamService.ListTeamAPIKeys(c.Request.Context(), teamID, userID, pagination.PaginationParams{
		Page:     page,
		PageSize: pageSize,
	}, filters)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	dtos := make([]*teamAPIKeyDTO, 0, len(items))
	for i := range items {
		dtos = append(dtos, teamAPIKeyToDTO(&items[i], ""))
	}
	response.Paginated(c, dtos, pageRes.Total, pageRes.Page, pageRes.PageSize)
}

// CreateTeamAPIKey POST /api/v1/teams/:id/api-keys
func (h *TeamCollaborationHandler) CreateTeamAPIKey(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	userID, ok := h.requireInteractiveUser(c)
	if !ok {
		return
	}
	teamID, ok := parseTeamPathID(c, "id")
	if !ok {
		return
	}
	var req service.CreateTeamAPIKeyRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request parameters")
		return
	}
	created, err := h.teamService.CreateTeamAPIKey(c.Request.Context(), teamID, userID, req)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	// 明文 Key 只在本次创建响应里返回一次。
	response.Success(c, gin.H{
		"key":     created.Key,
		"api_key": teamAPIKeyToDTO(created, ""),
	})
}

// UpdateTeamAPIKey PUT /api/v1/teams/:id/api-keys/:key_id
func (h *TeamCollaborationHandler) UpdateTeamAPIKey(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	userID, ok := h.requireInteractiveUser(c)
	if !ok {
		return
	}
	teamID, ok := parseTeamPathID(c, "id")
	if !ok {
		return
	}
	keyID, ok := parseTeamPathID(c, "key_id")
	if !ok {
		return
	}
	var req service.UpdateTeamAPIKeyRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request parameters")
		return
	}
	updated, err := h.teamService.UpdateTeamAPIKey(c.Request.Context(), teamID, keyID, userID, req)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, teamAPIKeyToDTO(updated, ""))
}

// DeleteTeamAPIKey DELETE /api/v1/teams/:id/api-keys/:key_id
func (h *TeamCollaborationHandler) DeleteTeamAPIKey(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	userID, ok := h.requireInteractiveUser(c)
	if !ok {
		return
	}
	teamID, ok := parseTeamPathID(c, "id")
	if !ok {
		return
	}
	keyID, ok := parseTeamPathID(c, "key_id")
	if !ok {
		return
	}
	if err := h.teamService.DeleteTeamAPIKey(c.Request.Context(), teamID, keyID, userID); err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, gin.H{"message": "Team API key deleted"})
}

// parseTeamQueryInt64 解析可选整数查询参数。
func parseTeamQueryInt64(c *gin.Context, name string) *int64 {
	raw := strings.TrimSpace(c.Query(name))
	if raw == "" {
		return nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return nil
	}
	return &v
}

var _ = http.StatusOK
