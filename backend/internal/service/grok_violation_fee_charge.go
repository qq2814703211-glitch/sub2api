package service

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ip"
	"github.com/gin-gonic/gin"
)

// grokViolationFeeRequestIDSuffix keeps the fee row on its own billing key so it
// can never collide with (or be deduplicated against) the request's normal usage
// row. The usage-billing repository applies each key at most once.
const grokViolationFeeRequestIDSuffix = ":violation_fee"

// GrokViolationFeeInput describes a detected xAI safety-check violation that must
// be billed to the calling credential.
type GrokViolationFeeInput struct {
	RequestID    string
	Model        string
	StatusCode   int
	Stream       bool
	APIKey       *APIKey
	Account      *Account
	Subscription *UserSubscription
	// Inbound/Upstream endpoint and request metadata are recorded on the fee row
	// so the charge is traceable in the normal usage log view.
	InboundEndpoint    string
	UpstreamEndpoint   string
	UserAgent          string
	IPAddress          string
	SessionID          string
	RequestPayloadHash string
	APIKeyService      APIKeyQuotaUpdater
}

// ChargeGrokViolationFeeIfNeeded bills the caller for one detected xAI
// usage-guidelines violation.
//
// Why a separate charge: xAI charges the account holder an extra fee for a
// request its safety check blocks. Without this, that cost is invisible on the
// caller-facing ledger. The amount is operator-configurable
// (grok_violation_fee_settings) and multiplied by the caller's group rate, so a
// violation costs the same proportion as normal usage.
//
// It is deliberately idempotent per request: the billing key is
// "<request_id>:violation_fee", so a retried refusal inside the same request
// cannot double-charge.
func (s *OpenAIGatewayService) ChargeGrokViolationFeeIfNeeded(ctx context.Context, in GrokViolationFeeInput) bool {
	if s == nil || in.APIKey == nil || in.APIKey.User == nil || s.usageBillingRepo == nil {
		return false
	}
	requestID := strings.TrimSpace(in.RequestID)
	model := strings.TrimSpace(in.Model)
	if requestID == "" || model == "" {
		return false
	}

	amount := s.grokViolationFeeAmount(ctx)
	if amount <= 0 {
		return false
	}

	multiplier := 1.0
	if in.APIKey.Group != nil {
		groupID := int64(0)
		if in.APIKey.GroupID != nil {
			groupID = *in.APIKey.GroupID
		}
		multiplier = s.ResolveUserGroupRateMultiplier(
			ctx, in.APIKey.User.ID, groupID, in.APIKey.Group.RateMultiplier)
	}
	if multiplier < 0 {
		multiplier = 0
	}
	cost := amount * multiplier

	var accountID int64
	if in.Account != nil {
		accountID = in.Account.ID
	}
	var subscriptionID *int64
	if in.Subscription != nil {
		subscriptionID = &in.Subscription.ID
	}

	cmd := &UsageBillingCommand{
		RequestID:       requestID + grokViolationFeeRequestIDSuffix,
		APIKeyID:        in.APIKey.ID,
		UserID:          in.APIKey.User.ID,
		AccountID:       accountID,
		SubscriptionID:  subscriptionID,
		Model:           model,
		BillingType:     BillingTypeBalance,
		BalanceCost:     cost,
		APIKeyQuotaCost: cost,
	}
	result, err := s.usageBillingRepo.Apply(ctx, cmd)
	if err != nil {
		slog.Warn("grok_violation_fee_apply_failed",
			"request_id", requestID, "model", model, "error", err)
		return false
	}
	// gc320 B3（#2327 同根缺口）：这条直调 Apply 的收费路径同样可能把团队预算/
	// 成员配额打满（团队 Key 由 usage_billing_repo.go 的 resolveTeamIDForBillingTx
	// 走团队钱包），必须按结果驱逐认证快照，否则打满后仍按旧快照放行。
	// 失效器取自服务实例本身：生产装配点 handler.ProvideOpenAIGatewayHandler 已用
	// SetVideoBillingAuthCache(apiKeyService) 注入与认证中间件同一份 *APIKeyService
	// （与 cached content 路径的注入同一口径），故真实拒绝收费链无需调用方传参。
	if teamID := teamIDFromAPIKey(in.APIKey); teamID > 0 {
		evictTeamAuthCachesForBillingResult(ctx, s.violationFeeAuthInvalidator(in), teamID, in.APIKey.User.ID, result)
	}
	s.recordGrokViolationFeeUsageLog(ctx, in, cost, multiplier)
	return true
}

// teamIDFromAPIKey 返回团队 Key 的团队 ID（个人 Key 返回 0）。
func teamIDFromAPIKey(key *APIKey) int64 {
	if key == nil || key.TeamID == nil || *key.TeamID <= 0 {
		return 0
	}
	return *key.TeamID
}

// apiKeyAuthInvalidatorFrom 从收费输入里的 APIKeyService 取认证缓存失效能力。
// 生产装配下服务实例自身已持有同一份 *APIKeyService（见 violationFeeAuthInvalidator），
// 该函数仅作独立构造测试的兜底。
func apiKeyAuthInvalidatorFrom(updater APIKeyQuotaUpdater) APIKeyAuthCacheInvalidator {
	inv, ok := updater.(APIKeyAuthCacheInvalidator)
	if !ok {
		return nil
	}
	return inv
}

// violationFeeAuthInvalidator 选出本次收费后驱逐认证快照用的失效器。
//
// 生产装配点 handler.ProvideOpenAIGatewayHandler 已把与认证中间件同一份
// *APIKeyService 注入服务实例（SetVideoBillingAuthCache，与 video billing 及
// cached content 路径同一口径），故优先用服务实例自身持有的这一份，作用域
// 正是「正在校验该 Key 的那份 L1/L2 缓存」；仅当独立构造的测试显式填了
// in.APIKeyService 时才退回该字段。
func (s *OpenAIGatewayService) violationFeeAuthInvalidator(in GrokViolationFeeInput) APIKeyAuthCacheInvalidator {
	if s != nil && s.videoBillingAuthCache != nil {
		return s.videoBillingAuthCache
	}
	return apiKeyAuthInvalidatorFrom(in.APIKeyService)
}

// recordGrokViolationFeeUsageLog writes the audit row for a charged fee. Failures
// are logged and never propagated: the balance was already applied above, and a
// missing audit row must not turn a billing success into a request error.
func (s *OpenAIGatewayService) recordGrokViolationFeeUsageLog(
	ctx context.Context,
	in GrokViolationFeeInput,
	cost, multiplier float64,
) {
	if s == nil || s.usageLogRepo == nil {
		return
	}
	requestedModel := strings.TrimSpace(in.Model)
	entry := &UsageLog{
		UserID:           in.APIKey.User.ID,
		APIKeyID:         in.APIKey.ID,
		RequestID:        strings.TrimSpace(in.RequestID),
		Model:            requestedModel,
		RequestedModel:   requestedModel,
		TotalCost:        cost,
		ActualCost:       cost,
		RateMultiplier:   multiplier,
		BillingType:      BillingTypeBalance,
		RequestType:      RequestTypeCyberBlocked,
		Stream:           in.Stream,
		InboundEndpoint:  optionalTrimmedString(in.InboundEndpoint),
		UpstreamEndpoint: optionalTrimmedString(in.UpstreamEndpoint),
		UserAgent:        optionalTrimmedString(in.UserAgent),
		IPAddress:        optionalTrimmedString(in.IPAddress),
		SessionID:        optionalTrimmedString(in.SessionID),
		CreatedAt:        time.Now(),
	}
	if in.Account != nil {
		entry.AccountID = in.Account.ID
	}
	if in.APIKey.GroupID != nil {
		entry.GroupID = in.APIKey.GroupID
	}
	if _, err := s.usageLogRepo.Create(ctx, entry); err != nil {
		slog.Warn("grok_violation_fee_usage_log_failed",
			"request_id", in.RequestID, "error", err)
	}
}

// GrokViolationFeeInputFromGin assembles the billing input from the live request.
// It returns ok=false when the caller identity is unavailable, in which case the
// violation is observed but not charged.
func GrokViolationFeeInputFromGin(c *gin.Context, model string, statusCode int, stream bool) (GrokViolationFeeInput, bool) {
	if c == nil {
		return GrokViolationFeeInput{}, false
	}
	apiKey := getAPIKeyFromContext(c)
	if apiKey == nil || apiKey.User == nil {
		return GrokViolationFeeInput{}, false
	}
	in := GrokViolationFeeInput{
		RequestID:       grokViolationFeeRequestIDFrom(c),
		Model:           strings.TrimSpace(model),
		StatusCode:      statusCode,
		Stream:          stream,
		APIKey:          apiKey,
		InboundEndpoint: inboundPathFromGin(c),
		UserAgent:       strings.TrimSpace(c.GetHeader("User-Agent")),
		IPAddress:       strings.TrimSpace(clientIPFromGin(c)),
		SessionID:       ExtractClientSessionID(c),
	}
	if in.RequestID == "" || in.Model == "" {
		return GrokViolationFeeInput{}, false
	}
	return in, true
}

// grokViolationFeeRequestIDFrom resolves the request id for the fee row.
//
// The request context is authoritative: the request-id middleware installs it
// before any handler runs, so it is always populated. Reading only the response
// writer header is not enough — at the moment a refusal is handled nothing has
// been written yet, so that header is still empty. That empty value silently
// cancelled every charge in the first 0.2.14 rollout.
func grokViolationFeeRequestIDFrom(c *gin.Context) string {
	if c == nil {
		return ""
	}
	if c.Request != nil {
		if id, _ := c.Request.Context().Value(ctxkey.RequestID).(string); strings.TrimSpace(id) != "" {
			return strings.TrimSpace(id)
		}
		if id, _ := c.Request.Context().Value(ctxkey.ClientRequestID).(string); strings.TrimSpace(id) != "" {
			return strings.TrimSpace(id)
		}
	}
	// Fallbacks: the writer header is populated once a response has been
	// started, and a client-supplied correlation id is a last resort.
	return firstNonEmpty(
		c.Writer.Header().Get("X-Request-Id"),
		c.Writer.Header().Get("x-request-id"),
		c.GetHeader("X-Request-Id"),
		c.GetHeader("X-Client-Request-ID"),
	)
}

// inboundPathFromGin reads the client-facing request path. The service layer
// cannot import the handler package, so the path comes straight from the request
// instead of the handler's endpoint helper.
func inboundPathFromGin(c *gin.Context) string {
	if c == nil || c.Request == nil || c.Request.URL == nil {
		return ""
	}
	return c.Request.URL.Path
}

func clientIPFromGin(c *gin.Context) string {
	if c == nil {
		return ""
	}
	return ip.GetClientIP(c)
}

func optionalTrimmedString(v string) *string {
	trimmed := strings.TrimSpace(v)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}
