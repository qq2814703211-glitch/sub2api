package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
)

// priceUnavailableMessage is the stable customer-facing text for a request
// rejected by pricing admission (model_price_unavailable).
const priceUnavailableMessage = "该模型暂未定价"

// requestPriceChecker is the service-side pricing admission entry implemented
// by both GatewayService and OpenAIGatewayService (see service.CheckRequestPrice).
// It resolves through the same resolver, billing service and pinned request
// catalog snapshot that settlement reads.
type requestPriceChecker interface {
	CheckRequestPrice(ctx context.Context, apiKey *service.APIKey, input service.PriceCheckInput) (*service.PriceCheck, error)
}

func isBillingUnavailableErr(err error) bool {
	var priceErr *service.PriceCheckError
	return errors.As(err, &priceErr) && priceErr.Reason == "billing service unavailable"
}

// admitRequestPrice runs the single pricing admission decision before any
// reservation, upstream call or queued task. It returns true when it wrote the
// protocol error envelope and the caller must stop. A "billing service
// unavailable" failure (unit fixtures without a billing service) does not
// change handler behavior; only a genuinely unpriced model is rejected.
func admitRequestPrice(c *gin.Context, checker requestPriceChecker, apiKey *service.APIKey, input service.PriceCheckInput, write func(*gin.Context, error)) bool {
	if checker == nil || c == nil || strings.TrimSpace(input.Model) == "" {
		return false
	}
	ctx := context.Background()
	if c.Request != nil {
		ctx = c.Request.Context()
	}
	if err := checkPriceAdmission(ctx, checker, apiKey, input); err != nil {
		markPriceUnavailable(c)
		write(c, err)
		return true
	}
	return false
}

// checkPriceAdmission returns the admission error for an unpriced model, or nil
// when the request may proceed. A "billing service unavailable" failure (unit
// fixtures without a billing service) is not a pricing rejection and returns nil.
func checkPriceAdmission(ctx context.Context, checker requestPriceChecker, apiKey *service.APIKey, input service.PriceCheckInput) error {
	if checker == nil || strings.TrimSpace(input.Model) == "" {
		return nil
	}
	_, err := checker.CheckRequestPrice(ctx, apiKey, input)
	if err == nil || !isPriceUnavailableError(err) {
		return nil
	}
	if isBillingUnavailableErr(err) {
		return nil
	}
	return err
}

func isPriceUnavailableError(err error) bool {
	if err == nil {
		return false
	}
	var priceErr *service.PriceCheckError
	if errors.As(err, &priceErr) {
		return true
	}
	var issue *service.TariffPriceIssue
	if errors.As(err, &issue) {
		return true
	}
	return errors.Is(err, service.ErrModelPricingUnavailable)
}

// markPriceUnavailable classifies the rejection as a local model-configuration
// business limit so ops does not attribute it to an upstream account.
func markPriceUnavailable(c *gin.Context) {
	service.MarkOpsClientBusinessLimited(c, service.OpsClientBusinessLimitedReasonLocalModelConfiguration)
}

// ---- protocol error envelopes -------------------------------------------------

// writeAnthropicPriceError writes the Anthropic Messages error envelope.
func writeAnthropicPriceError(c *gin.Context, _ error) {
	service.SetOpsLocalErrorType(c, "api_error", service.PriceCheckUnavailableCode)
	c.JSON(http.StatusServiceUnavailable, gin.H{
		"type": "error",
		"error": gin.H{
			"type":    "api_error",
			"code":    service.PriceCheckUnavailableCode,
			"message": priceUnavailableMessage,
		},
	})
}

// writeChatCompletionsPriceError writes the OpenAI chat-completions envelope.
func writeChatCompletionsPriceError(c *gin.Context, _ error) {
	service.SetOpsLocalErrorType(c, "api_error", service.PriceCheckUnavailableCode)
	c.JSON(http.StatusServiceUnavailable, gin.H{
		"error": gin.H{
			"type":    "api_error",
			"code":    service.PriceCheckUnavailableCode,
			"message": priceUnavailableMessage,
		},
	})
}

// writeResponsesPriceError writes the Responses error envelope.
func writeResponsesPriceError(c *gin.Context, _ error) {
	service.SetOpsLocalErrorType(c, "api_error", service.PriceCheckUnavailableCode)
	c.JSON(http.StatusServiceUnavailable, gin.H{
		"error": gin.H{
			"code":    service.PriceCheckUnavailableCode,
			"message": priceUnavailableMessage,
		},
	})
}

// writeOpenAIPriceError writes the OpenAI-compatible error envelope used by the
// OpenAI gateway handler (chat, embeddings, images, search, tools).
func writeOpenAIPriceError(c *gin.Context, _ error) {
	service.SetOpsLocalErrorType(c, "api_error", service.PriceCheckUnavailableCode)
	c.JSON(http.StatusServiceUnavailable, gin.H{
		"error": gin.H{
			"type":    "api_error",
			"code":    service.PriceCheckUnavailableCode,
			"message": priceUnavailableMessage,
		},
	})
}

// writeGeminiPriceError writes the Google error envelope plus the stable
// machine-readable code.
func writeGeminiPriceError(c *gin.Context, _ error) {
	service.SetOpsLocalErrorType(c, "api_error", service.PriceCheckUnavailableCode)
	c.JSON(http.StatusServiceUnavailable, gin.H{
		"error": gin.H{
			"code":    http.StatusServiceUnavailable,
			"message": priceUnavailableMessage,
			"status":  "UNAVAILABLE",
		},
	})
}

// writeBatchImagePriceError writes the batch image error envelope.
func writeBatchImagePriceError(c *gin.Context, _ error) {
	c.JSON(http.StatusServiceUnavailable, gin.H{
		"error": gin.H{
			"type":    "invalid_request_error",
			"code":    service.PriceCheckUnavailableCode,
			"message": priceUnavailableMessage,
		},
	})
}

// ---- handler admission helpers ------------------------------------------------

func (h *GatewayHandler) gatewayAttemptBillingModel(ctx context.Context, c *gin.Context, apiKey *service.APIKey, account *service.Account, model string, mapping service.ChannelMappingResult) string {
	fields := mapping.ToUsageFields(clientRequestedModel(c, model), "")
	return h.gatewayService.GatewayBillingIdentityForAccount(ctx, apiKey, account, openAIChannelForwardModel(mapping, model), fields)
}

func reserveSelectedPrice(c *gin.Context, state *keyRouteBindingState, billing *service.BillingCacheService, gateway keyRouteBillingProvider, key *service.APIKey, sub *service.UserSubscription, estimate service.InflightEstimateRequest, release func(), respond func(int, string, string)) bool {
	if err := state.reserveAdmittedAttempt(c, billing, gateway, key, sub, estimate); err != nil {
		release()
		status, code, message, retryAfter := billingErrorDetails(err)
		if retryAfter > 0 {
			c.Header("Retry-After", strconv.Itoa(retryAfter))
		}
		respond(status, code, message)
		return false
	}
	return true
}

func checkResponsesImagePrice(ctx context.Context, checker requestPriceChecker, key *service.APIKey, model string, body []byte) error {
	input, err := service.OpenAIResponsesImagePrice(body, model)
	if err != nil {
		return err
	}
	return checkPriceAdmission(ctx, checker, key, input)
}

func (h *OpenAIGatewayHandler) openAIAttemptPrice(c *gin.Context, ctx context.Context, apiKey *service.APIKey, account *service.Account, model, defaultMappedModel string, mapping service.ChannelMappingResult, input service.PriceCheckInput) (string, error) {
	fields := clientRequestedUsageFields(c, mapping, model, "")
	forwardModel := openAIChannelForwardModel(mapping, model)
	var models []string
	switch endpoint := GetInboundEndpoint(c); endpoint {
	case EndpointResponses, EndpointResponsesCompact:
		models = h.gatewayService.OpenAIResponsesAttemptBillingModels(ctx, apiKey, account, forwardModel, fields, endpoint == EndpointResponsesCompact)
	default:
		models = h.gatewayService.OpenAIAttemptBillingModels(ctx, apiKey, account, forwardModel, defaultMappedModel, fields, input.MediaMeter == service.MediaMeterImage)
	}
	if input.MediaMeter == service.MediaMeterImage && len(models) > 1 {
		// Image settlement takes the first billing identity rather than the
		// token path's fallback ladder.
		models = models[:1]
	}
	input.Model = model
	if account != nil && account.IsOpenAI() {
		longContext := account.IsOpenAILongContextBillingEnabled()
		input.LongContextSet = &longContext
	}
	return checkBillingModelCandidates(ctx, h.gatewayService, apiKey, models, input)
}

func checkBillingModelCandidates(ctx context.Context, checker requestPriceChecker, apiKey *service.APIKey, models []string, input service.PriceCheckInput) (string, error) {
	var priceErr error
	for _, billingModel := range models {
		input.Model = billingModel
		priceErr = checkPriceAdmission(ctx, checker, apiKey, input)
		if priceErr == nil {
			return billingModel, nil
		}
		var issue *service.TariffPriceIssue
		if errors.As(priceErr, &issue) {
			break
		}
	}
	if len(models) == 0 {
		priceErr = &service.PriceCheckError{Model: input.Model, Reason: "selected account has no usable billing model"}
	}
	return "", priceErr
}

func (h *OpenAIGatewayHandler) admitAndReserveOpenAIAttempt(c *gin.Context, ctx context.Context, routeState *keyRouteBindingState, apiKey *service.APIKey, subscription *service.UserSubscription, selection *service.AccountSelectionResult, model, defaultMappedModel string, mapping service.ChannelMappingResult, input service.PriceCheckInput, estimate service.InflightEstimateRequest, streamStarted bool) bool {
	billingModel, err := h.openAIAttemptPrice(c, ctx, apiKey, selection.Account, model, defaultMappedModel, mapping, input)
	if err != nil {
		selectionReleaseFunc(selection)()
		markPriceUnavailable(c)
		if streamStarted {
			h.handleStreamingAwareError(c, http.StatusServiceUnavailable, service.PriceCheckUnavailableCode, priceUnavailableMessage, true)
		} else {
			writeOpenAIPriceError(c, err)
		}
		return false
	}
	estimate.Model = billingModel
	return reserveSelectedPrice(c, routeState, h.billingCacheService, h.gatewayService, apiKey, subscription, estimate, selectionReleaseFunc(selection), func(status int, code, message string) {
		h.handleStreamingAwareError(c, status, code, message, streamStarted)
	})
}

// admitOpenAIPrice gates OpenAIGatewayHandler endpoints.
func (h *OpenAIGatewayHandler) admitOpenAIPrice(c *gin.Context, apiKey *service.APIKey, input service.PriceCheckInput, write func(*gin.Context, error)) bool {
	if h == nil || h.gatewayService == nil {
		return false
	}
	return admitRequestPrice(c, h.gatewayService, apiKey, input, write)
}

// writeOpenAIWSPriceError sends the Responses error envelope as a WebSocket text
// frame so the client receives the stable model_price_unavailable code before the
// connection closes.
func writeOpenAIWSPriceError(ctx context.Context, conn *coderws.Conn) {
	if conn == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	payload, err := json.Marshal(gin.H{
		"type": "error",
		"error": gin.H{
			"type":    "api_error",
			"code":    service.PriceCheckUnavailableCode,
			"message": priceUnavailableMessage,
		},
	})
	if err != nil {
		return
	}
	writeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_ = conn.Write(writeCtx, coderws.MessageText, payload)
}
