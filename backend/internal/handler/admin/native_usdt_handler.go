package admin

import (
	"strconv"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"

	"github.com/gin-gonic/gin"
)

// NativeUsdtHandler exposes the in-site native USDT channel to operators:
// versioned network settings (optimistic lock via expected_version), the scan
// cursor/lease state and the per-order chain evidence.
type NativeUsdtHandler struct {
	paymentService *service.PaymentService
	configService  *service.PaymentConfigService
}

func NewNativeUsdtHandler(paymentService *service.PaymentService, configService *service.PaymentConfigService) *NativeUsdtHandler {
	return &NativeUsdtHandler{paymentService: paymentService, configService: configService}
}

// NativeUsdtSettingsResponse is the redacted admin view of the channel.
type NativeUsdtSettingsResponse struct {
	Enabled            bool                                 `json:"enabled"`
	BalanceMultiplier  float64                              `json:"balance_multiplier"`
	FeeRate            float64                              `json:"fee_rate"`
	MinAmount          float64                              `json:"min_amount"`
	MaxAmount          float64                              `json:"max_amount"`
	DailyLimit         float64                              `json:"daily_limit"`
	GraceMinutes       int                                  `json:"grace_minutes"`
	Step               string                               `json:"step"`
	MaxTailSteps       int                                  `json:"max_tail_steps"`
	CooldownMinutes    int                                  `json:"cooldown_minutes"`
	QuoteURLConfigured bool                                 `json:"quote_url_configured"`
	QuoteTTLSeconds    int                                  `json:"quote_ttl_seconds"`
	NetworksVersion    int64                                `json:"networks_version"`
	Networks           []service.NativeUsdtAdminNetworkView `json:"networks"`
}

func (h *NativeUsdtHandler) settingsResponse(cfg *service.NativeUsdtConfig) NativeUsdtSettingsResponse {
	return NativeUsdtSettingsResponse{
		Enabled:            cfg.Enabled,
		BalanceMultiplier:  cfg.BalanceMultiplier,
		FeeRate:            cfg.FeeRate,
		MinAmount:          cfg.MinAmount,
		MaxAmount:          cfg.MaxAmount,
		DailyLimit:         cfg.DailyLimit,
		GraceMinutes:       cfg.GraceMinutes,
		Step:               cfg.Step,
		MaxTailSteps:       cfg.MaxTailSteps,
		CooldownMinutes:    cfg.CooldownMinutes,
		QuoteTTLSeconds:    cfg.QuoteTTLSeconds,
		QuoteURLConfigured: cfg.QuoteURL != "",
		NetworksVersion:    cfg.NetworksVersion,
		Networks:           h.configService.NativeUsdtAdminNetworks(cfg),
	}
}

// GetSettings returns the channel configuration.
// GET /api/v1/admin/settings/native-usdt
func (h *NativeUsdtHandler) GetSettings(c *gin.Context) {
	cfg, err := h.configService.GetNativeUsdtConfig(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, h.settingsResponse(cfg))
}

// NativeUsdtSettingsUpdate is the PUT body. ExpectedVersion is the optimistic
// lock: a stale value is refused instead of overwriting a concurrent edit.
type NativeUsdtSettingsUpdate struct {
	ExpectedVersion   *int64                                     `json:"expected_version"`
	Enabled           *bool                                      `json:"enabled"`
	BalanceMultiplier *float64                                   `json:"balance_multiplier"`
	FeeRate           *float64                                   `json:"fee_rate"`
	MinAmount         *float64                                   `json:"min_amount"`
	MaxAmount         *float64                                   `json:"max_amount"`
	DailyLimit        *float64                                   `json:"daily_limit"`
	GraceMinutes      *int                                       `json:"grace_minutes"`
	Step              *string                                    `json:"step"`
	MaxTailSteps      *int                                       `json:"max_tail_steps"`
	CooldownMinutes   *int                                       `json:"cooldown_minutes"`
	QuoteURL          *string                                    `json:"quote_url"`
	ClearQuoteURL     bool                                       `json:"clear_quote_url"`
	QuoteTTLSeconds   *int                                       `json:"quote_ttl_seconds"`
	Networks          map[string]service.NativeUsdtNetworkUpdate `json:"networks"`
}

// UpdateSettings patches the scalar settings and/or the network document.
// PUT /api/v1/admin/settings/native-usdt
func (h *NativeUsdtHandler) UpdateSettings(c *gin.Context) {
	var req NativeUsdtSettingsUpdate
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}
	actor := strings.TrimSpace(c.GetString("auth_email"))
	if actor == "" {
		actor = "admin"
	}
	updated, err := h.configService.UpdateNativeUsdtSettings(c.Request.Context(), service.NativeUsdtSettingsPatch{
		ExpectedVersion: req.ExpectedVersion,
		QuoteURL:        req.QuoteURL, ClearQuoteURL: req.ClearQuoteURL, QuoteTTLSeconds: req.QuoteTTLSeconds,
		Enabled:           req.Enabled,
		BalanceMultiplier: req.BalanceMultiplier,
		FeeRate:           req.FeeRate,
		MinAmount:         req.MinAmount,
		MaxAmount:         req.MaxAmount,
		DailyLimit:        req.DailyLimit,
		GraceMinutes:      req.GraceMinutes,
		Step:              req.Step,
		MaxTailSteps:      req.MaxTailSteps,
		CooldownMinutes:   req.CooldownMinutes,
		Networks:          req.Networks,
	}, actor)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, h.settingsResponse(updated))
}

// ScanStatus reports the cursor, retry window and lease state per network.
// GET /api/v1/admin/payment/native-usdt/scan-status
func (h *NativeUsdtHandler) ScanStatus(c *gin.Context) {
	networkKey := strings.ToLower(strings.TrimSpace(c.Query("network")))
	rows, err := h.paymentService.NativeUsdtScanStatus(c.Request.Context(), networkKey)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, gin.H{"items": rows})
}

// ScanOnce runs one bounded scan pass for a network and returns its result.
// POST /api/v1/admin/payment/native-usdt/scan
func (h *NativeUsdtHandler) ScanOnce(c *gin.Context) {
	var req struct {
		NetworkKey string `json:"network"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.NetworkKey) == "" {
		response.BadRequest(c, "network is required")
		return
	}
	actor := strings.TrimSpace(c.GetString("auth_email"))
	if actor == "" {
		actor = "admin"
	}
	res, err := h.paymentService.ScanNativeUsdtOnce(c.Request.Context(), strings.ToLower(strings.TrimSpace(req.NetworkKey)), "admin:"+actor)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, res)
}

// OrderChainEvidence returns the chain evidence stored for one order.
// GET /api/v1/admin/payment/native-usdt/orders/:id/evidence
func (h *NativeUsdtHandler) OrderChainEvidence(c *gin.Context) {
	orderID, ok := parseIDParam(c, "id")
	if !ok {
		return
	}
	evidence, err := h.paymentService.NativeUsdtOrderEvidence(c.Request.Context(), orderID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, evidence)
}

// RetryFulfillment re-runs fulfillment for a native_usdt order, reusing the
// existing admin retry path so the lease/audit semantics stay identical.
// POST /api/v1/admin/payment/native-usdt/orders/:id/retry
func (h *NativeUsdtHandler) RetryFulfillment(c *gin.Context) {
	orderID, ok := parseIDParam(c, "id")
	if !ok {
		return
	}
	if err := h.paymentService.RetryFulfillment(c.Request.Context(), orderID); err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, gin.H{"message": "fulfillment retried"})
}

var _ = strconv.Itoa
