package admin

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"

	"github.com/gin-gonic/gin"
)

// N01（lane up-mail）：上游监控订阅邮件的独立子资源。
//
// GET/PUT /api/v1/admin/settings/upstream-monitor-email
//
// 只读写 upmon_email_rules：一份共用收件人 + 若干条订阅规则。
// 与全局设置（PUT /admin/settings）和 SMTP 配置完全分离：本处理器没有
// SettingService 引用，物理上不可能改动 smtp_host / smtp_password。
type UpstreamMonitorEmailHandler struct {
	notify *service.UpMonNotifyService
}

func NewUpstreamMonitorEmailHandler(notify *service.UpMonNotifyService) *UpstreamMonitorEmailHandler {
	return &UpstreamMonitorEmailHandler{notify: notify}
}

// UpstreamMonitorEmailRuleRequest 是 PUT 中的单条规则。
//
// Recipients 用指针区分「请求里省略该字段」与「显式给了数组」：
//   - 省略（nil）且 ID>0：保留库里已有明文收件人，只改其余字段
//     （GET 只回掩码，UI 改名称/事件/阈值时不该被迫重填收件人）；
//   - 显式给定（含 []）：整份替换该规则收件人。
//
// 掩码回显（含 ***）一律 400，绝不落库。
type UpstreamMonitorEmailRuleRequest struct {
	ID         int64           `json:"id"`
	Revision   int64           `json:"revision"`
	Name       string          `json:"name"`
	Recipients *[]string       `json:"recipients"`
	Mode       string          `json:"mode"`
	Groups     []string        `json:"groups"`
	Events     []string        `json:"events"`
	Thresholds json.RawMessage `json:"thresholds"`
	Enabled    *bool           `json:"enabled"`
	ChannelIDs []int64         `json:"channel_ids"`
}

// UpdateUpstreamMonitorEmailRequest 是 PUT 请求体。
//
// shared_recipients 为 null/缺省表示"本次不改共用收件人"，显式 [] 表示清空。
// rules 为指针：省略该字段时只增改不删；显式给定（含 []）时是整份替换，
// 库里既有本地规则若不在本次 rules 的 id 集合内会被删除。
type UpdateUpstreamMonitorEmailRequest struct {
	CollectionVersion string                             `json:"collection_version"`
	SharedRecipients  *[]string                          `json:"shared_recipients"`
	Rules             *[]UpstreamMonitorEmailRuleRequest `json:"rules"`
	DeleteRuleIDs     []int64                            `json:"delete_rule_ids"`
}

// GetUpstreamMonitorEmail 返回规则与共用收件人（全部脱敏）。
// GET /api/v1/admin/settings/upstream-monitor-email
func (h *UpstreamMonitorEmailHandler) GetUpstreamMonitorEmail(c *gin.Context) {
	if h == nil || h.notify == nil {
		response.Error(c, http.StatusServiceUnavailable, "upstream monitor email is not configured")
		return
	}
	view, err := h.notify.ReadRules(c.Request.Context())
	if err != nil {
		writeUpMonEmailError(c, err)
		return
	}
	response.Success(c, view)
}

// UpdateUpstreamMonitorEmail 保存共用收件人与规则。
// PUT /api/v1/admin/settings/upstream-monitor-email
func (h *UpstreamMonitorEmailHandler) UpdateUpstreamMonitorEmail(c *gin.Context) {
	if h == nil || h.notify == nil {
		response.Error(c, http.StatusServiceUnavailable, "upstream monitor email is not configured")
		return
	}
	var req UpdateUpstreamMonitorEmailRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}
	in := service.UpMonNotifyRulesWrite{
		CollectionVersion: req.CollectionVersion,
		SharedRecipients:  req.SharedRecipients,
		DeleteRuleIDs:     req.DeleteRuleIDs,
		Rules:             make([]service.UpMonNotifyRuleWrite, 0),
	}
	if req.Rules != nil {
		in.ReplaceRules = true
		for _, r := range *req.Rules {
			enabled := true
			if r.Enabled != nil {
				enabled = *r.Enabled
			}
			w := service.UpMonNotifyRuleWrite{
				ID:         r.ID,
				Revision:   r.Revision,
				Name:       r.Name,
				Mode:       r.Mode,
				Groups:     r.Groups,
				Events:     r.Events,
				Thresholds: r.Thresholds,
				Enabled:    enabled,
				ChannelIDs: r.ChannelIDs,
			}
			if r.Recipients != nil {
				w.Recipients = *r.Recipients
				w.RecipientsSet = true
			}
			in.Rules = append(in.Rules, w)
		}
	}
	view, err := h.notify.WriteRules(c.Request.Context(), in)
	if err != nil {
		writeUpMonEmailError(c, err)
		return
	}
	response.Success(c, view)
}

// writeUpMonEmailError 把校验错误映射成 400、版本冲突映射成 409，其余按统一错误出口。
func writeUpMonEmailError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, service.ErrUpMonNotifyInvalidRule),
		errors.Is(err, service.ErrUpMonNotifyInvalidEventSet),
		errors.Is(err, service.ErrUpMonNotifyUnknownChannel),
		errors.Is(err, service.ErrUpMonNotifyUnknownGroup),
		errors.Is(err, service.ErrUpMonNotifyTooManyRules),
		errors.Is(err, service.ErrUpMonNotifyNoRecipients),
		errors.Is(err, service.ErrUpMonNotifyMaskedRecipient):
		response.BadRequest(c, strings.TrimSpace(err.Error()))
	case errors.Is(err, service.ErrUpMonNotifyRevisionConflict):
		// 过期 revision：让前端能区分"冲突重载"与"服务异常"。
		response.Error(c, http.StatusConflict, strings.TrimSpace(err.Error()))
	case errors.Is(err, service.ErrUpMonNotifyRuleNotFound):
		response.NotFound(c, strings.TrimSpace(err.Error()))
	case errors.Is(err, service.ErrUpMonNotifyNotFound):
		response.NotFound(c, strings.TrimSpace(err.Error()))
	default:
		if !response.ErrorFrom(c, err) {
			response.InternalError(c, strings.TrimSpace(err.Error()))
		}
	}
}
