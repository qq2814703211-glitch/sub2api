package admin

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// Upstream-monitor management operations (GloryCode 0.3.20, lane
// gc320-monitor-api-gap, round R15): the O/P-segment endpoints that the
// upstream-ops main page exposes per channel card.
//
// Every response is a thin facade over the existing service/connector surface.
// Credentials are write-only from the API's point of view: GET returns metadata
// only, PUT with a blank/omitted secret preserves the stored credential.

type upMonCredentialWriteRequest struct {
	Credential     *string `json:"credential"`
	CredentialMode *string `json:"credential_mode"`
}

func (r upMonCredentialWriteRequest) input() service.UpMonAdminCredentialInput {
	return service.UpMonAdminCredentialInput{Credential: r.Credential, CredentialMode: r.CredentialMode}
}

// ChannelCredential GET /api/v1/admin/upstream-monitor/channels/:id/credential
func (h *UpstreamMonitorHandler) ChannelCredential(c *gin.Context) {
	channelID, ok := upMonPathID(c)
	if !ok {
		return
	}
	status, err := h.service.ChannelCredential(c.Request.Context(), channelID)
	if err != nil {
		writeUpMonError(c, err)
		return
	}
	response.Success(c, status)
}

// UpdateChannelCredential PUT /api/v1/admin/upstream-monitor/channels/:id/credential
func (h *UpstreamMonitorHandler) UpdateChannelCredential(c *gin.Context) {
	channelID, ok := upMonPathID(c)
	if !ok {
		return
	}
	var req upMonCredentialWriteRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}
	status, err := h.service.UpdateChannelCredential(c.Request.Context(), channelID, req.input())
	if err != nil {
		writeUpMonError(c, err)
		return
	}
	response.Success(c, status)
}

// TestLogin POST /api/v1/admin/upstream-monitor/channels/:id/test-login
func (h *UpstreamMonitorHandler) TestLogin(c *gin.Context) {
	channelID, ok := upMonPathID(c)
	if !ok {
		return
	}
	result, err := h.service.TestChannelLogin(c.Request.Context(), channelID)
	if err != nil {
		writeUpMonError(c, err)
		return
	}
	response.Success(c, result)
}

// ClearLoginInfo POST /api/v1/admin/upstream-monitor/channels/:id/clear-login-info
func (h *UpstreamMonitorHandler) ClearLoginInfo(c *gin.Context) {
	channelID, ok := upMonPathID(c)
	if !ok {
		return
	}
	result, err := h.service.ClearChannelLoginInfo(c.Request.Context(), channelID)
	if err != nil {
		writeUpMonError(c, err)
		return
	}
	response.Success(c, result)
}

func upMonPageQuery(c *gin.Context) (page, pageSize int) {
	page, pageSize = parseUpMonPageQuery(c)
	return page, min(pageSize, 100)
}

func parseUpMonPageQuery(c *gin.Context) (page, pageSize int) {
	page = 1
	pageSize = 20
	if raw := strings.TrimSpace(c.Query("page")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			page = v
		}
	}
	if raw := strings.TrimSpace(c.Query("page_size")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			pageSize = v
		}
	}
	return page, pageSize
}

// GlobalAnnouncements GET /api/v1/admin/upstream-monitor/announcements
func (h *UpstreamMonitorHandler) GlobalAnnouncements(c *gin.Context) {
	page, pageSize := upMonPageQuery(c)
	out, err := h.service.GlobalAnnouncements(c.Request.Context(), page, pageSize)
	if err != nil {
		writeUpMonError(c, err)
		return
	}
	response.Success(c, out)
}

// GlobalRateChanges GET /api/v1/admin/upstream-monitor/rate-changes
func (h *UpstreamMonitorHandler) GlobalRateChanges(c *gin.Context) {
	page, pageSize := upMonPageQuery(c)
	out, err := h.service.GlobalRateChanges(c.Request.Context(), page, pageSize)
	if err != nil {
		writeUpMonError(c, err)
		return
	}
	response.Success(c, out)
}

// ChannelAnnouncements GET /api/v1/admin/upstream-monitor/channels/:id/announcements?page=&page_size=&live=0|1
func (h *UpstreamMonitorHandler) ChannelAnnouncements(c *gin.Context) {
	channelID, ok := upMonPathID(c)
	if !ok {
		return
	}
	page, pageSize := upMonPageQuery(c)
	live := true
	if raw := strings.TrimSpace(c.Query("live")); raw != "" {
		if v, err := strconv.ParseBool(raw); err == nil {
			live = v
		}
	}
	out, err := h.service.ChannelAnnouncements(c.Request.Context(), channelID, page, pageSize, live)
	if err != nil {
		writeUpMonError(c, err)
		return
	}
	response.Success(c, out)
}

// ChannelRateChanges GET /api/v1/admin/upstream-monitor/channels/:id/rate-changes?page=&page_size=&group_only=1
func (h *UpstreamMonitorHandler) ChannelRateChanges(c *gin.Context) {
	channelID, ok := upMonPathID(c)
	if !ok {
		return
	}
	page, pageSize := upMonPageQuery(c)
	groupOnly, _ := strconv.ParseBool(strings.TrimSpace(c.Query("group_only")))
	out, err := h.service.ChannelRateChanges(c.Request.Context(), channelID, page, pageSize, groupOnly)
	if err != nil {
		writeUpMonError(c, err)
		return
	}
	response.Success(c, out)
}

// ChannelSubscriptionUsage GET /api/v1/admin/upstream-monitor/channels/:id/subscription-usage
func (h *UpstreamMonitorHandler) ChannelSubscriptionUsage(c *gin.Context) {
	channelID, ok := upMonPathID(c)
	if !ok {
		return
	}
	out, err := h.service.ChannelSubscriptionUsage(c.Request.Context(), channelID)
	if err != nil {
		writeUpMonError(c, err)
		return
	}
	response.Success(c, out)
}

// EnableChannel POST /api/v1/admin/upstream-monitor/channels/:id/enable
func (h *UpstreamMonitorHandler) EnableChannel(c *gin.Context) { h.setMonitorEnabled(c, true) }

// DisableChannel POST /api/v1/admin/upstream-monitor/channels/:id/disable
func (h *UpstreamMonitorHandler) DisableChannel(c *gin.Context) { h.setMonitorEnabled(c, false) }

func (h *UpstreamMonitorHandler) setMonitorEnabled(c *gin.Context, enabled bool) {
	channelID, ok := upMonPathID(c)
	if !ok {
		return
	}
	channel, err := h.service.GetChannel(c.Request.Context(), channelID)
	if err != nil {
		writeUpMonError(c, err)
		return
	}
	updated, err := h.service.UpdateChannel(c.Request.Context(), channelID, channel.Revision, service.UpMonAdminChannelPatch{
		MonitorEnabled: &enabled,
	})
	if err != nil {
		writeUpMonError(c, err)
		return
	}
	response.Success(c, gin.H{"channel_id": channelID, "monitor_enabled": updated.MonitorEnabled})
}

// ensure net/http is referenced for status constants used by shared helpers.
var _ = http.StatusOK
