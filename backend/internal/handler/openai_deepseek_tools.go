package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ip"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

func (h *OpenAIGatewayHandler) DeepSeekToolsSearch(c *gin.Context) { h.deepSeekTools(c, "search") }
func (h *OpenAIGatewayHandler) DeepSeekToolsFetch(c *gin.Context)  { h.deepSeekTools(c, "fetch") }
func (h *OpenAIGatewayHandler) DeepSeekToolsTTS(c *gin.Context)    { h.deepSeekTools(c, "tts") }
func (h *OpenAIGatewayHandler) DeepSeekToolsASR(c *gin.Context)    { h.deepSeekTools(c, "asr") }
func (h *OpenAIGatewayHandler) DeepSeekToolsOCR(c *gin.Context)    { h.deepSeekTools(c, "ocr") }
func (h *OpenAIGatewayHandler) deepSeekTools(c *gin.Context, tool string) {
	streamStarted := false
	defer h.recoverResponsesPanic(c, &streamStarted)
	setOpenAIClientTransportHTTP(c)
	requestStart := time.Now()
	apiKey, ok := middleware2.GetAPIKeyFromContext(c)
	if !ok || apiKey == nil {
		h.errorResponse(c, 401, "authentication_error", "Invalid API key")
		return
	}
	if apiKey.GroupID == nil || apiKey.Group == nil || apiKey.Group.Platform != service.PlatformDeepseek {
		h.errorResponse(c, 404, "not_found_error", "DeepSeek tools require a DeepSeek group")
		return
	}
	subject, ok := middleware2.GetAuthSubjectFromContext(c)
	if !ok {
		h.errorResponse(c, http.StatusInternalServerError, "api_error", "User context not found")
		return
	}
	reqLog := requestLogger(
		c,
		"handler.openai_gateway.deepseek_tools",
		zap.Int64("user_id", subject.UserID),
		zap.Int64("api_key_id", apiKey.ID),
		zap.Any("group_id", apiKey.GroupID),
	)
	if !h.ensureResponsesDependencies(c, reqLog) {
		return
	}

	body, err := pkghttputil.ReadRequestBodyWithPrealloc(c.Request)
	if err != nil {
		if handleRequestBodyReadError(c, reqLog, err) {
			return
		}
		status, message := requestBodyReadFailure(reqLog, c.Request, err)
		h.errorResponse(c, status, "invalid_request_error", message)
		return
	}
	input, err := validateDeepSeekInput(tool, c.GetHeader("Content-Type"), body)
	if err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			h.errorResponse(c, 413, "invalid_request_error", "Request body exceeds the "+strconv.FormatInt(limit.Limit, 10)+" byte limit")
		} else {
			h.errorResponse(c, 400, "invalid_request_error", err.Error())
		}
		return
	}
	if hint := strings.TrimSpace(c.Query("model")); hint != "" {
		if input.model != "" && input.model != hint {
			h.errorResponse(c, 400, "invalid_request_error", "Conflicting model hints")
			return
		}
		input.model = hint
	}
	sku := "deepseek-tools-" + tool
	setOpsRequestContext(c, sku, false)
	setOpsEndpointContext(c, "", int16(service.RequestTypeSync))
	if input.prompt != "" {
		auditBody, _ := json.Marshal(map[string]any{"messages": []map[string]string{{"role": "user", "content": input.prompt}}})
		if d := h.checkSecurityAudit(c, reqLog, apiKey, subject, service.ContentModerationProtocolOpenAIChat, sku, auditBody); d != nil && !d.AllowNextStage {
			h.openAISecurityAuditError(c, d)
			return
		}
	}
	subscription, _ := middleware2.GetSubscriptionFromContext(c)
	routeState := newKeyRouteAdmissionState(c, apiKey, h.gatewayService, h.billingCacheService)
	defer routeState.Close()
	service.SetOpsLatencyMs(c, service.OpsAuthLatencyMsKey, time.Since(requestStart).Milliseconds())

	userReleaseFunc, acquired := h.acquireResponsesUserSlot(c, subject.UserID, subject.Concurrency, false, &streamStarted, reqLog)
	if !acquired {
		return
	}
	if userReleaseFunc != nil {
		defer userReleaseFunc()
	}

	if err := h.billingCacheService.CheckBillingEligibility(c.Request.Context(), apiKey.User, apiKey, apiKey.Group, subscription, service.QuotaPlatform(c.Request.Context(), apiKey)); err != nil {
		reqLog.Info("deepseek_tools.billing_check_failed", zap.Error(err))
		status, code, message, retryAfter := billingErrorDetails(err)
		if retryAfter > 0 {
			c.Header("Retry-After", strconv.Itoa(retryAfter))
		}
		h.errorResponse(c, status, code, message)
		return
	}

	ctx, pricingAt := h.gatewayService.WithOpenAIRequestPricingContext(c.Request.Context(), apiKey.GroupID)
	ctx, models, err := h.gatewayService.PrepareDeepSeekToolsRouting(ctx, apiKey, input.model, defaultCodexModelIDsForPlatform(service.PlatformDeepseek))
	if err != nil {
		h.errorResponse(c, 503, "upstream_error", "No available DeepSeek tool accounts")
		return
	}
	c.Request = c.Request.WithContext(ctx)
	sessionHash := h.gatewayService.GenerateSessionHashWithFallback(c, nil, "")
	excluded := map[int64]struct{}{}
	vetoes := 0
	routingStart := time.Now()
	for i := 0; i < len(models); {
		model := models[i]
		scheduleModel := model
		if !apiKey.HasMultipleRoutes() {
			mapping, restricted := h.gatewayService.ResolveChannelMappingAndRestrict(c.Request.Context(), apiKey.GroupID, model)
			if restricted {
				i++
				continue
			}
			scheduleModel = openAIChannelForwardModel(mapping, model)
		}
		selection, _, routed, err := h.gatewayService.SelectAccountWithSchedulerForCapabilityAlongKeyRoutes(c.Request.Context(), apiKey, "", sessionHash, scheduleModel, excluded, service.OpenAIUpstreamTransportHTTPSSE, service.OpenAIEndpointCapabilityChatCompletions, false, false, false, service.PlatformDeepseek)
		if err != nil || selection == nil || selection.Account == nil {
			if err != nil && !errors.Is(err, service.ErrNoAvailableAccounts) {
				break
			}
			i++
			continue
		}
		account := selection.Account
		if routed == nil || routed.Group == nil || routed.Group.Platform != service.PlatformDeepseek || account.Platform != service.PlatformDeepseek || account.Type != service.AccountTypeAPIKey || !routed.Group.ModelAllowlist.Allows(model) {
			releaseRejectedKeyRouteSelection(selection)
			break
		}
		if err := routeState.bind(c, h.gatewayService, h.billingCacheService, apiKey, routed, &subscription, nil, model, body); err != nil {
			releaseRejectedKeyRouteSelection(selection)
			status, code, msg, _ := billingErrorDetails(err)
			h.errorResponse(c, status, code, msg)
			return
		}
		apiKey = routed
		setOpsSelectedAccount(c, account.ID, account.Platform)
		if err := h.gatewayService.CheckToolRequestPrice(c.Request.Context(), apiKey, sku, input.units); err != nil {
			selectionReleaseFunc(selection)()
			markPriceUnavailable(c)
			writeOpenAIPriceError(c, err)
			return
		}
		estimate := service.InflightEstimateRequest{NativeToolSKU: sku, Units: input.units, Model: sku}
		if !reserveSelectedPrice(c, routeState, h.billingCacheService, h.gatewayService, apiKey, subscription, estimate, selectionReleaseFunc(selection), func(status int, code, message string) {
			h.errorResponse(c, status, code, message)
		}) {
			return
		}
		release, slot := h.acquireResponsesAccountSlot(c, apiKey.GroupID, sessionHash, selection, false, &streamStarted, reqLog)
		if slot == openAISlotAcquireProfitVetoed {
			if !recordOpenAIProfitVeto(excluded, account.ID, &vetoes) {
				h.handleOpenAIProfitVetoExhausted(c, false, reqLog, vetoes)
				return
			}
			continue
		}
		if slot != openAISlotAcquireOK {
			return
		}
		service.SetOpsLatencyMs(c, service.OpsRoutingLatencyMsKey, time.Since(routingStart).Milliseconds())
		start := time.Now()
		result, forwardErr := func() (*service.OpenAIForwardResult, error) {
			if release != nil {
				defer release()
			}
			return h.gatewayService.ForwardDeepSeekTool(c.Request.Context(), c, account, tool, body)
		}()
		service.SetOpsLatencyMs(c, service.OpsResponseLatencyMsKey, time.Since(start).Milliseconds())
		if result == nil {
			result = &service.OpenAIForwardResult{Model: sku, UnitRequestFailed: true, UpstreamEndpoint: "/v1/tools/" + tool, Duration: time.Since(start)}
		}
		h.recordDeepSeekToolsUsage(c, reqLog, apiKey, account, subscription, body, result, subject.UserID, pricingAt)
		healthy := forwardErr == nil && c.Writer.Status() < 500
		h.gatewayService.ReportOpenAIAccountScheduleResult(account, scheduleModel, healthy, nil, forwardErr)
		if forwardErr != nil {
			if !c.Writer.Written() && !failoverClientGone(c) {
				h.errorResponse(c, 502, "upstream_error", "DeepSeek tool request failed")
			} else if c.Writer.Written() {
				c.Abort()
				_ = c.Error(http.ErrAbortHandler)
			}
		}
		return
	}
	h.errorResponse(c, 503, "upstream_error", "No available DeepSeek tool accounts")
}

// recordDeepSeekToolsUsage settles only provider-confirmed standalone tool units.
func (h *OpenAIGatewayHandler) recordDeepSeekToolsUsage(
	c *gin.Context,
	reqLog *zap.Logger,
	apiKey *service.APIKey,
	account *service.Account,
	subscription *service.UserSubscription,
	body []byte,
	result *service.OpenAIForwardResult,
	userID int64,
	pricingAt time.Time,
) {
	userAgent := c.GetHeader("User-Agent")
	clientIP := ip.GetClientIP(c)
	sessionID := service.ExtractClientSessionID(c)
	requestPayloadHash := service.HashUsageRequestPayload(body)
	inboundEndpoint := GetInboundEndpoint(c)
	upstreamEndpoint := GetUpstreamEndpoint(c, account.Platform)
	if result.UpstreamEndpoint != "" {
		upstreamEndpoint = result.UpstreamEndpoint
	}
	quotaPlatform := service.QuotaPlatform(c.Request.Context(), apiKey)

	h.submitMandatoryUsageRecordTask(c.Request.Context(), func(ctx context.Context) {
		if err := h.gatewayService.RecordUsage(ctx, &service.OpenAIRecordUsageInput{
			Result:             result,
			APIKey:             apiKey,
			User:               apiKey.User,
			Account:            account,
			Subscription:       subscription,
			InboundEndpoint:    inboundEndpoint,
			UpstreamEndpoint:   upstreamEndpoint,
			UserAgent:          userAgent,
			IPAddress:          clientIP,
			RequestPayloadHash: requestPayloadHash,
			APIKeyService:      h.apiKeyService,
			QuotaPlatform:      quotaPlatform,
			SessionID:          sessionID,
			PricingAt:          pricingAt,
		}); err != nil {
			reqLog.Error("deepseek_tools.record_usage_failed",
				zap.Int64("user_id", userID),
				zap.Int64("api_key_id", apiKey.ID),
				zap.Any("group_id", apiKey.GroupID),
				zap.Int64("account_id", account.ID),
				zap.Error(err),
			)
		}
	})
}
