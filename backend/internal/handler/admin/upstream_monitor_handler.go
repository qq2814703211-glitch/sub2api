package admin

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// UpstreamMonitorHandler serves the upstream-monitor admin API (GloryCode
// 0.3.20, lane up-bind, segment M).
//
// Contract notes that matter for callers:
//   - Every money field is {"value", "currency", "coverage_start",
//     "coverage_end", "timezone", "reason"}: value null + reason means unknown,
//     value "0" with no reason is a real zero. Never substitute 0 for unknown.
//   - Day windows are inclusive natural days resolved in the request's
//     timezone; the resolved half-open bounds travel back with the payload.
//   - The overview's current balances are read independently of the chart
//     window, so selecting a past day cannot change them.
type UpstreamMonitorHandler struct {
	service *service.UpMonAdminService
}

// NewUpstreamMonitorHandler creates the handler.
func NewUpstreamMonitorHandler(svc *service.UpMonAdminService) *UpstreamMonitorHandler {
	return &UpstreamMonitorHandler{service: svc}
}

// --- request / response types ---

type upMonChannelCreateRequest struct {
	Name                       string               `json:"name" binding:"required,max=200"`
	DisplayName                string               `json:"display_name" binding:"max=200"`
	Type                       string               `json:"type" binding:"required,max=40"`
	SiteURL                    string               `json:"site_url" binding:"max=500"`
	Username                   string               `json:"username" binding:"max=200"`
	Timezone                   string               `json:"timezone" binding:"max=64"`
	Currency                   string               `json:"currency" binding:"max=16"`
	MonitorEnabled             bool                 `json:"monitor_enabled"`
	RefreshIntervalSeconds     *int                 `json:"refresh_interval_seconds"`
	SortOrder                  int                  `json:"sort_order"`
	Notes                      string               `json:"notes" binding:"max=2000"`
	Tags                       []string             `json:"tags"`
	BalanceThreshold           upMonOptionalDecimal `json:"balance_threshold"`
	RechargeMultiplier         upMonOptionalDecimal `json:"recharge_multiplier"`
	RechargeMultiplierMode     string               `json:"recharge_multiplier_mode"`
	IgnoreAnnouncements        bool                 `json:"ignore_announcements"`
	OnlyCreatedKeyGroupsEnable bool                 `json:"only_created_key_groups_enabled"`
	SubscriptionEnabled        bool                 `json:"subscription_enabled"`
	upMonCredentialWriteRequest
}

type upMonChannelUpdateRequest struct {
	upMonCredentialWriteRequest
	Revision                   int64                `json:"revision"`
	Name                       *string              `json:"name"`
	SiteURL                    *string              `json:"site_url"`
	Username                   *string              `json:"username"`
	Notes                      *string              `json:"notes"`
	SortOrder                  *int                 `json:"sort_order"`
	MonitorEnabled             *bool                `json:"monitor_enabled"`
	RefreshIntervalSeconds     upMonInterval        `json:"refresh_interval_seconds"`
	Timezone                   *string              `json:"timezone"`
	Currency                   *string              `json:"currency"`
	BalanceThreshold           upMonOptionalDecimal `json:"balance_threshold"`
	RechargeMultiplier         upMonOptionalDecimal `json:"recharge_multiplier"`
	RechargeMultiplierMode     *string              `json:"recharge_multiplier_mode"`
	Tags                       *[]string            `json:"tags"`
	SubscriptionEnabled        *bool                `json:"subscription_enabled"`
	OnlyCreatedKeyGroupsEnable *bool                `json:"only_created_key_groups_enabled"`
	IgnoreAnnouncements        *bool                `json:"ignore_announcements"`
}

type upMonGroupPinRequest struct {
	Pinned   *bool `json:"pinned"`
	Revision int64 `json:"revision"`
}

// A missing interval keeps the current setting. Explicit null restores the default.
type upMonInterval struct{ patch **int }

func (i *upMonInterval) UnmarshalJSON(data []byte) error {
	var seconds *int
	if err := json.Unmarshal(data, &seconds); err != nil {
		return err
	}
	if seconds != nil && (*seconds <= 0 || *seconds > service.UpMonMaxRefreshIntervalSeconds) {
		return errors.New("invalid refresh interval")
	}
	i.patch = &seconds
	return nil
}

// upMonOptionalDecimal tells "field omitted" (Set=false: keep stored value)
// apart from an explicit null (Set=true, Value=nil: clear) and a numeric value.
// A plain pointer cannot make that distinction: encoding/json turns both an
// absent key and a null into a nil outer pointer.
type upMonOptionalDecimal struct {
	Set   bool
	Value *decimal.Decimal
}

func (o *upMonOptionalDecimal) UnmarshalJSON(data []byte) error {
	o.Set = true
	text := strings.TrimSpace(string(data))
	if text == "null" {
		o.Value = nil
		return nil
	}
	text = strings.Trim(text, `"`)
	if text == "" {
		return errors.New("must be a number or null")
	}
	parsed, err := decimal.NewFromString(text)
	if err != nil {
		return errors.New("is not a valid decimal")
	}
	o.Value = &parsed
	return nil
}

// --- helpers ---

// writeUpMonError maps a classified admin failure to its HTTP status. Unknown
// errors keep the codebase's existing mapping so a bug stays a 500.
func writeUpMonError(c *gin.Context, err error) {
	if err == nil {
		return
	}
	var failure *service.UpMonAdminFailure
	if errors.As(err, &failure) {
		status, reason, message := service.UpMonAdminErrorStatus(err)
		c.JSON(status, gin.H{"error": reason, "message": message})
		return
	}
	response.ErrorFrom(c, err)
}

func upMonDayQuery(c *gin.Context) (timezoneName, fromDay, toDay, day string, ok bool) {
	fromDay = strings.TrimSpace(c.Query("from"))
	toDay = strings.TrimSpace(c.Query("to"))
	day = strings.TrimSpace(c.Query("day"))
	// A window must be complete or absent: half a window would silently cover
	// only one end and misreport a total.
	if (fromDay == "") != (toDay == "") {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "UPSTREAM_MONITOR_INVALID",
			"message": "from and to must be supplied together",
		})
		return "", "", "", "", false
	}
	timezoneName, err := service.ResolveUpMonRequestTimezone(c.Query("timezone"))
	if err != nil {
		writeUpMonError(c, err)
		return "", "", "", "", false
	}
	if fromDay != "" {
		if _, _, _, err := service.SharedUpMonDayRange(timezoneName, fromDay, toDay); err != nil {
			writeUpMonError(c, service.UpMonAdminError(service.UpMonAdminErrInvalid, err.Error()))
			return "", "", "", "", false
		}
	}
	if day != "" {
		if _, _, _, err := service.SharedUpMonDayRange(timezoneName, day, day); err != nil {
			writeUpMonError(c, service.UpMonAdminError(service.UpMonAdminErrInvalid, err.Error()))
			return "", "", "", "", false
		}
	}
	return timezoneName, fromDay, toDay, day, true
}

// --- handlers ---

// Overview GET /api/v1/admin/upstream-monitor/overview
func (h *UpstreamMonitorHandler) Overview(c *gin.Context) {
	timezoneName, fromDay, toDay, day, ok := upMonDayQuery(c)
	if !ok {
		return
	}
	overview, err := h.service.Overview(c.Request.Context(), timezoneName, fromDay, toDay, day)
	if err != nil {
		writeUpMonError(c, err)
		return
	}
	response.Success(c, overview)
}

// UpdateDefaultRefreshInterval PUT /api/v1/admin/upstream-monitor/refresh-interval
func (h *UpstreamMonitorHandler) UpdateDefaultRefreshInterval(c *gin.Context) {
	var settings struct {
		DefaultRefreshIntervalSeconds int `json:"default_refresh_interval_seconds"`
	}
	if err := c.ShouldBindJSON(&settings); err != nil {
		writeUpMonError(c, service.UpMonAdminError(service.UpMonAdminErrInvalid, "invalid refresh interval"))
		return
	}
	if err := h.service.SetDefaultRefreshInterval(c.Request.Context(), settings.DefaultRefreshIntervalSeconds); err != nil {
		writeUpMonError(c, err)
		return
	}
	response.Success(c, settings)
}

// BillingHistory reads a range of site days independently of live balances.
func (h *UpstreamMonitorHandler) BillingHistory(c *gin.Context) {
	read := h.service.BillingHistory
	if c.Query("include") == "overview" {
		read = h.service.BillingHistoryWithOverview
	}
	report, err := read(c.Request.Context(), c.Query("from"), c.Query("to"))
	if err != nil {
		writeUpMonError(c, err)
		return
	}
	response.Success(c, report)
}

// DailyProfit uses the site's accounting day even when a client supplies a
// browser timezone. An upstream day cannot be split into smaller time windows.
func (h *UpstreamMonitorHandler) DailyProfit(c *gin.Context) {
	report, err := h.service.DailyProfit(c.Request.Context(), c.Query("day"))
	if err != nil {
		writeUpMonError(c, err)
		return
	}
	response.Success(c, report)
}

// ListChannels GET /api/v1/admin/upstream-monitor/channels
func (h *UpstreamMonitorHandler) ListChannels(c *gin.Context) {
	timezoneName, fromDay, toDay, day, ok := upMonDayQuery(c)
	if !ok {
		return
	}
	query := service.UpMonChannelQuery{
		Timezone: timezoneName, From: fromDay, To: toDay, Day: day,
		Search: c.Query("search"), Status: c.Query("status"), Sort: c.Query("sort"),
		FailureKind: c.Query("failure_kind"),
	}
	if c.Query("page") != "" || c.Query("page_size") != "" {
		query.Page, query.PageSize = parseUpMonPageQuery(c)
	}
	channels, err := h.service.ChannelPage(c.Request.Context(), query)
	if err != nil {
		writeUpMonError(c, err)
		return
	}
	response.Success(c, channels)
}

// CreateChannel POST /api/v1/admin/upstream-monitor/channels
func (h *UpstreamMonitorHandler) CreateChannel(c *gin.Context) {
	var req upMonChannelCreateRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}
	created, err := h.service.CreateChannelWithCredential(c.Request.Context(), req.input(), service.UpMonAdminChannelInput{
		Name:                       strings.TrimSpace(req.Name),
		DisplayName:                req.DisplayName,
		Type:                       req.Type,
		SiteURL:                    req.SiteURL,
		Username:                   req.Username,
		Timezone:                   req.Timezone,
		Currency:                   req.Currency,
		MonitorEnabled:             req.MonitorEnabled,
		RefreshIntervalSeconds:     req.RefreshIntervalSeconds,
		SortOrder:                  req.SortOrder,
		Notes:                      req.Notes,
		Tags:                       req.Tags,
		BalanceThreshold:           req.BalanceThreshold.Value,
		RechargeMultiplier:         req.RechargeMultiplier.Value,
		RechargeMultiplierMode:     req.RechargeMultiplierMode,
		IgnoreAnnouncements:        req.IgnoreAnnouncements,
		OnlyCreatedKeyGroupsEnable: req.OnlyCreatedKeyGroupsEnable,
		SubscriptionEnabled:        req.SubscriptionEnabled,
	})
	if err != nil {
		writeUpMonError(c, err)
		return
	}
	response.Success(c, created)
}

// GetChannel GET /api/v1/admin/upstream-monitor/channels/:id
func (h *UpstreamMonitorHandler) GetChannel(c *gin.Context) {
	channelID, ok := upMonPathID(c)
	if !ok {
		return
	}
	channel, err := h.service.GetChannel(c.Request.Context(), channelID)
	if err != nil {
		writeUpMonError(c, err)
		return
	}
	response.Success(c, channel)
}

// UpdateChannel PATCH /api/v1/admin/upstream-monitor/channels/:id
func (h *UpstreamMonitorHandler) UpdateChannel(c *gin.Context) {
	channelID, ok := upMonPathID(c)
	if !ok {
		return
	}
	var req upMonChannelUpdateRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}
	var balanceThreshold **decimal.Decimal
	if req.BalanceThreshold.Set {
		balanceThreshold = &req.BalanceThreshold.Value
	}
	var rechargeMultiplier **decimal.Decimal
	if req.RechargeMultiplier.Set {
		rechargeMultiplier = &req.RechargeMultiplier.Value
	}
	updated, err := h.service.UpdateChannelWithCredential(c.Request.Context(), channelID, req.Revision, req.input(), service.UpMonAdminChannelPatch{
		Name:                       req.Name,
		SiteURL:                    req.SiteURL,
		Username:                   req.Username,
		Notes:                      req.Notes,
		SortOrder:                  req.SortOrder,
		MonitorEnabled:             req.MonitorEnabled,
		RefreshIntervalSeconds:     req.RefreshIntervalSeconds.patch,
		Timezone:                   req.Timezone,
		Currency:                   req.Currency,
		BalanceThreshold:           balanceThreshold,
		RechargeMultiplier:         rechargeMultiplier,
		RechargeMultiplierMode:     req.RechargeMultiplierMode,
		Tags:                       req.Tags,
		SubscriptionEnabled:        req.SubscriptionEnabled,
		OnlyCreatedKeyGroupsEnable: req.OnlyCreatedKeyGroupsEnable,
		IgnoreAnnouncements:        req.IgnoreAnnouncements,
	})
	if err != nil {
		writeUpMonError(c, err)
		return
	}
	response.Success(c, updated)
}

// DeleteChannel DELETE /api/v1/admin/upstream-monitor/channels/:id
func (h *UpstreamMonitorHandler) DeleteChannel(c *gin.Context) {
	channelID, ok := upMonPathID(c)
	if !ok {
		return
	}
	if err := h.service.DeleteChannel(c.Request.Context(), channelID); err != nil {
		writeUpMonError(c, err)
		return
	}
	response.Success(c, gin.H{"deleted": channelID})
}

func (h *UpstreamMonitorHandler) BindingChannels(c *gin.Context) {
	channels, err := h.service.BindingChannels(c.Request.Context())
	if err != nil {
		writeUpMonError(c, err)
		return
	}
	response.Success(c, gin.H{"items": channels})
}

func (h *UpstreamMonitorHandler) BindingOptions(c *gin.Context) {
	channelID, ok := upMonPathID(c)
	if !ok {
		return
	}
	options, err := h.service.BindingOptions(c.Request.Context(), channelID)
	if err != nil {
		writeUpMonError(c, err)
		return
	}
	response.Success(c, options)
}

// PinnedGroups GET /api/v1/admin/upstream-monitor/pinned-groups
func (h *UpstreamMonitorHandler) PinnedGroups(c *gin.Context) {
	groups, err := h.service.ListPinnedGroups(c.Request.Context())
	if err != nil {
		writeUpMonError(c, err)
		return
	}
	response.Success(c, gin.H{"items": groups})
}

// UpdateGroupPin PATCH /api/v1/admin/upstream-monitor/groups/:id
func (h *UpstreamMonitorHandler) UpdateGroupPin(c *gin.Context) {
	groupID, ok := upMonPathID(c)
	if !ok {
		return
	}
	var req upMonGroupPinRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}
	if req.Pinned == nil {
		writeUpMonError(c, service.UpMonAdminError(service.UpMonAdminErrInvalid, "pinned is required"))
		return
	}
	group, err := h.service.SetGroupPinned(c.Request.Context(), groupID, *req.Pinned, req.Revision)
	if err != nil {
		writeUpMonError(c, err)
		return
	}
	response.Success(c, group)
}

// ChannelGroups GET /api/v1/admin/upstream-monitor/channels/:id/groups
func (h *UpstreamMonitorHandler) ChannelGroups(c *gin.Context) {
	channelID, ok := upMonPathID(c)
	if !ok {
		return
	}
	groups, err := h.service.ChannelGroups(c.Request.Context(), channelID)
	if err != nil {
		writeUpMonError(c, err)
		return
	}
	response.Success(c, gin.H{"items": groups})
}

// ChannelRemoteKeys GET /api/v1/admin/upstream-monitor/channels/:id/remote-keys
func (h *UpstreamMonitorHandler) ChannelRemoteKeys(c *gin.Context) {
	channelID, ok := upMonPathID(c)
	if !ok {
		return
	}
	keys, err := h.service.ChannelRemoteKeys(c.Request.Context(), channelID)
	if err != nil {
		writeUpMonError(c, err)
		return
	}
	response.Success(c, gin.H{"items": keys})
}

// RefreshChannel POST /api/v1/admin/upstream-monitor/channels/:id/refresh
func (h *UpstreamMonitorHandler) RefreshChannel(c *gin.Context) {
	channelID, ok := upMonPathID(c)
	if !ok {
		return
	}
	outcome, err := h.service.RefreshChannel(c.Request.Context(), channelID)
	if err != nil {
		writeUpMonError(c, err)
		return
	}
	response.Success(c, outcome)
}

// RefreshAll POST /api/v1/admin/upstream-monitor/refresh
func (h *UpstreamMonitorHandler) RefreshAll(c *gin.Context) {
	outcomes, err := h.service.RefreshAll(c.Request.Context())
	if err != nil {
		writeUpMonError(c, err)
		return
	}
	response.Success(c, gin.H{"items": outcomes})
}

// ChannelBindings GET /api/v1/admin/upstream-monitor/channels/:id/bindings
func (h *UpstreamMonitorHandler) ChannelBindings(c *gin.Context) {
	channelID, ok := upMonPathID(c)
	if !ok {
		return
	}
	timezoneName, _, _, day, ok := upMonDayQuery(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	if value, specified := c.GetQuery("account_history"); specified {
		include, err := strconv.ParseBool(value)
		if err != nil {
			response.BadRequest(c, "invalid account_history")
			return
		}
		ctx = service.WithUpMonBindingAccountHistory(ctx, include)
	}
	stats, err := h.service.ChannelBindings(ctx, channelID, timezoneName, day)
	if err != nil {
		writeUpMonError(c, err)
		return
	}
	response.Success(c, stats)
}

func upMonPathID(c *gin.Context) (int64, bool) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		response.BadRequest(c, "invalid id")
		return 0, false
	}
	return id, true
}

// RegisterUpstreamMonitorRoutes registers the upstream-monitor admin routes on
// an already-authenticated admin group. The caller owns the group's middleware
// (admin auth, rate limit, audit); this function adds no route that is reachable
// anonymously.
func RegisterUpstreamMonitorRoutes(admin *gin.RouterGroup, h *UpstreamMonitorHandler) {
	if admin == nil || h == nil {
		return
	}
	monitor := admin.Group("/upstream-monitor")
	{
		monitor.GET("/overview", h.Overview)
		monitor.PUT("/refresh-interval", h.UpdateDefaultRefreshInterval)
		monitor.GET("/billing-history", h.BillingHistory)
		monitor.GET("/daily-profit", h.DailyProfit)
		monitor.GET("/announcements", h.GlobalAnnouncements)
		monitor.GET("/rate-changes", h.GlobalRateChanges)
		monitor.GET("/channels", h.ListChannels)
		monitor.POST("/channels", h.CreateChannel)
		monitor.GET("/channels/:id", h.GetChannel)
		monitor.PATCH("/channels/:id", h.UpdateChannel)
		monitor.DELETE("/channels/:id", h.DeleteChannel)
		monitor.POST("/channels/:id/refresh", h.RefreshChannel)
		monitor.POST("/refresh", h.RefreshAll)
		monitor.GET("/binding-channels", h.BindingChannels)
		monitor.POST("/channels/:id/binding-options", h.BindingOptions)
		monitor.GET("/pinned-groups", h.PinnedGroups)
		monitor.PATCH("/groups/:id", h.UpdateGroupPin)
		monitor.GET("/channels/:id/groups", h.ChannelGroups)
		monitor.GET("/channels/:id/remote-keys", h.ChannelRemoteKeys)
		monitor.GET("/channels/:id/bindings", h.ChannelBindings)
		// O/P management operations (round R15): credential metadata/write,
		// login probe/clear, announcements, rate-change history, subscription
		// usage, enable/disable.
		monitor.GET("/channels/:id/credential", h.ChannelCredential)
		monitor.PUT("/channels/:id/credential", h.UpdateChannelCredential)
		monitor.POST("/channels/:id/test-login", h.TestLogin)
		monitor.POST("/channels/:id/clear-login-info", h.ClearLoginInfo)
		monitor.GET("/channels/:id/announcements", h.ChannelAnnouncements)
		monitor.GET("/channels/:id/rate-changes", h.ChannelRateChanges)
		monitor.GET("/channels/:id/subscription-usage", h.ChannelSubscriptionUsage)
		monitor.POST("/channels/:id/enable", h.EnableChannel)
		monitor.POST("/channels/:id/disable", h.DisableChannel)
	}
}

// upMonNow is the injectable clock hook used by tests through the service.
var _ = time.Now
