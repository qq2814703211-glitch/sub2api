package service

// 本文件由 openai_gateway_service.go 纯移动拆分而来：用量记录、计费成本计算与
// Codex 用量快照。仅做代码搬迁，无任何行为变更。

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"go.uber.org/zap"
)

// OpenAIRecordUsageInput input for recording usage
type OpenAIRecordUsageInput struct {
	Result             *OpenAIForwardResult
	APIKey             *APIKey
	User               *User
	Account            *Account
	Subscription       *UserSubscription
	InboundEndpoint    string
	UpstreamEndpoint   string
	UserAgent          string // 请求的 User-Agent
	IPAddress          string // 请求的客户端 IP 地址
	SessionID          string // 客户端显式会话标识（session_id / X-Session-Id 等请求头），仅用于用量行会话关联
	RequestPayloadHash string
	APIKeyService      APIKeyQuotaUpdater
	QuotaPlatform      string // user×platform quota platform resolved by the handler before async billing.
	// PricingAt 是请求级定价时刻（请求开始捕获，与利润门的 D 同源）：高峰因子
	// 按该时刻计算，保证同一请求从准入到扣费不中途变价。零值回退记录时刻
	//（既有行为），供未装配的路径（图片/异步/cyber 等）沿用。
	PricingAt time.Time
	// CyberBlocked 为 true 时把该用量行标记为 cyber（request_type=cyber），计费逻辑不变。
	CyberBlocked bool
	// NativeCompactionV2 is an orthogonal semantic flag captured by the
	// Responses handler from stream=true + compaction_trigger. It never stores
	// the request payload and does not replace the transport request type.
	NativeCompactionV2 bool
	ChannelUsageFields
}

// CyberPolicyUsageInput 是 cyber 拒绝、未走正常 RecordUsage 的请求记录用量的入参。
// 用量按上游真实 token 计费，与 WS cyber 及正常请求口径一致（InputTokens/OutputTokens
// 取自上游 response.failed 报告的 usage，即 mark.UpstreamInTok/OutTok）。
type CyberPolicyUsageInput struct {
	APIKey        *APIKey
	Account       *Account
	Subscription  *UserSubscription
	RequestID     string
	Model         string
	UpstreamModel string
	PricingAt     time.Time
	Stream        bool
	InputTokens   int
	OutputTokens  int
	// 渠道归因与请求级 meta，使 cyber 计费行与正常 RecordUsage 行口径一致
	// （否则 cyber 行 channel_id 等为空，渠道维度统计会遗漏 cyber 命中）。
	InboundEndpoint    string
	UpstreamEndpoint   string
	UserAgent          string
	IPAddress          string
	SessionID          string
	RequestPayloadHash string
	APIKeyService      APIKeyQuotaUpdater
	NativeCompactionV2 bool
	ChannelUsageFields
}

// RecordCyberPolicyUsageLog 为被上游 cyber_policy 拒绝、未走正常 RecordUsage 的请求
// （HTTP forward 返回错误路径）记录用量并按上游真实 token 计费，使其与 WS cyber 路径、
// 与正常请求的计费口径统一（不再是 tokens=0 免费行）。token 取自上游 response.failed
// 报告的 usage（非流式直接拒通常为 0，cost 随之为 0）。复用 RecordUsage 完成成本计算、
// 扣费与用量行写入（request_type=cyber 由 CyberBlocked 置位）。仅 forward 返回错误的
// 路径由 handler 调用，避免与成功路径的正常 RecordUsage 重复。
func (s *OpenAIGatewayService) RecordCyberPolicyUsageLog(ctx context.Context, in CyberPolicyUsageInput) {
	if s == nil || in.APIKey == nil || in.APIKey.User == nil || in.Account == nil || strings.TrimSpace(in.Model) == "" {
		return
	}
	forwardInputModel := strings.TrimSpace(in.Model)
	if mapped := strings.TrimSpace(in.ChannelMappedModel); mapped != "" {
		forwardInputModel = mapped
	}
	billingModel := resolveOpenAIForwardModel(in.Account, forwardInputModel, "")
	upstreamModel := strings.TrimSpace(in.UpstreamModel)
	if upstreamModel == "" {
		upstreamModel = normalizeOpenAIModelForUpstream(in.Account, billingModel)
	}
	result := &OpenAIForwardResult{
		UnitRequestFailed: true,
		RequestID:         in.RequestID,
		Model:             in.Model,
		BillingModel:      billingModel,
		UpstreamModel:     upstreamModel,
		Stream:            in.Stream,
		Usage: OpenAIUsage{
			InputTokens:  in.InputTokens,
			OutputTokens: in.OutputTokens,
		},
	}
	if err := s.RecordUsage(ctx, &OpenAIRecordUsageInput{
		Result:             result,
		APIKey:             in.APIKey,
		User:               in.APIKey.User,
		Account:            in.Account,
		Subscription:       in.Subscription,
		PricingAt:          in.PricingAt,
		InboundEndpoint:    in.InboundEndpoint,
		UpstreamEndpoint:   in.UpstreamEndpoint,
		UserAgent:          in.UserAgent,
		IPAddress:          in.IPAddress,
		SessionID:          in.SessionID,
		RequestPayloadHash: in.RequestPayloadHash,
		APIKeyService:      in.APIKeyService,
		ChannelUsageFields: in.ChannelUsageFields,
		CyberBlocked:       true,
		NativeCompactionV2: in.NativeCompactionV2,
	}); err != nil {
		logger.LegacyPrintf("service.openai_gateway", "cyber usage record failed: request_id=%s err=%v", in.RequestID, err)
	}
}

// ResolveUserGroupRateMultiplier resolves the same cached multiplier used by OpenAI usage billing.
func (s *OpenAIGatewayService) ResolveUserGroupRateMultiplier(ctx context.Context, userID, groupID int64, groupDefaultMultiplier float64) float64 {
	if s == nil {
		return groupDefaultMultiplier
	}
	resolver := s.userGroupRateResolver
	if resolver == nil {
		resolver = newUserGroupRateResolver(nil, nil, resolveUserGroupRateCacheTTL(s.cfg), nil, "service.openai_gateway")
	}
	return resolver.Resolve(ctx, userID, groupID, groupDefaultMultiplier)
}

// openAIUsagePricingAt 返回本次用量记录使用的定价时刻：优先请求级 PricingAt
// （与利润门 D 同源同刻），未装配时回退记录时刻（既有行为）。
func openAIUsagePricingAt(input *OpenAIRecordUsageInput) time.Time {
	if input != nil && !input.PricingAt.IsZero() {
		return input.PricingAt
	}
	return timezone.Now()
}

func groupBillsOpenAIFastAtStandard(apiKey *APIKey, account *Account, serviceTier string) bool {
	if apiKey == nil || apiKey.Group == nil || !apiKey.Group.FreeOpenAIFast {
		return false
	}
	if account == nil || !account.IsOpenAI() {
		return false
	}
	if !groupSupportsOpenAIFast(apiKey.Group.Platform) {
		return false
	}
	switch normalizeBillingServiceTier(serviceTier) {
	case "priority", "fast":
		return true
	default:
		return false
	}
}

// 运营 preflight SQL（B2-④，上线/放量前人工执行；是一次性运营检查，不是迁移，
// 不要放进 migrations/）。用于在放量前扫出「保存期门禁（B2-③）生效前就已存在、
// 或绕过门禁写入」的无价 ollama_cloud 账号；三条都期望 0 行，均为可直接执行的
// 完整语句，在【业务主库】accounts 表跑；命中处置与存量盘点（第 0 条）见完整
// 迁移手册（运营文档）。已定价模型集合（22 名）取自 billing_service.go
// 中 Ollama 模型可用的字面价卡（含 kimi-k2.7-code）及家族兜底；查询里
// regexp_replace 剥 :tag 的二级比对与两级查价同源。
//
//	-- 1) model_mapping 目标值必须全部有价；期望 0 行（命中先甄别家族兜底
//	--    误报，再补价或改 mapping）
//	WITH priced(model) AS (VALUES
//	  ('nemotron-3-super'),('glm-5.3'),('gpt-oss:120b'),('glm-5.3-flash'),
//	  ('kimi-k2.6'),('kimi-k3'),('deepseek-v4.1-flash'),('minimax-m2.7'),
//	  ('mistral-large-3:675b'),('glm-5.1'),('glm-5.2'),('gpt-oss:20b'),
//	  ('qwen3.5:397b'),('kimi-k2.7-code'),('nemotron-3-nano:30b'),('minimax-m3'),
//	  ('gemma4:31b'),('nemotron-3-ultra'),('deepseek-v4-flash:0731'),
//	  ('deepseek-v4-pro:0813'),('deepseek-v4-flash'),('deepseek-v4-pro'))
//	SELECT a.id, a.name, kv.key AS source_model, kv.value AS target_model
//	FROM accounts a,
//	  jsonb_each_text(COALESCE(a.credentials->'model_mapping','{}'::jsonb)) AS kv
//	WHERE a.deleted_at IS NULL AND a.platform = 'ollama_cloud'
//	  AND btrim(kv.value) <> ''
//	  AND lower(btrim(kv.value)) NOT IN (SELECT model FROM priced)
//	  AND lower(regexp_replace(btrim(kv.value), ':.*$', '')) NOT IN (SELECT model FROM priced);
//
//	-- 1b) extra.allowed_models 清单值必须全部有价（清单存 accounts.extra，不在
//	--    credentials；与 model_mapping 是同地位的两条可出站来源）；期望 0 行
//	WITH priced(model) AS (VALUES
//	  ('nemotron-3-super'),('glm-5.3'),('gpt-oss:120b'),('glm-5.3-flash'),
//	  ('kimi-k2.6'),('kimi-k3'),('deepseek-v4.1-flash'),('minimax-m2.7'),
//	  ('mistral-large-3:675b'),('glm-5.1'),('glm-5.2'),('gpt-oss:20b'),
//	  ('qwen3.5:397b'),('kimi-k2.7-code'),('nemotron-3-nano:30b'),('minimax-m3'),
//	  ('gemma4:31b'),('nemotron-3-ultra'),('deepseek-v4-flash:0731'),
//	  ('deepseek-v4-pro:0813'),('deepseek-v4-flash'),('deepseek-v4-pro'))
//	SELECT a.id, a.name, btrim(m.value) AS allowed_model
//	FROM accounts a, jsonb_array_elements_text(a.extra->'allowed_models') AS m
//	WHERE a.deleted_at IS NULL AND a.platform = 'ollama_cloud'
//	  AND jsonb_typeof(a.extra->'allowed_models') = 'array'
//	  AND btrim(m.value) <> ''
//	  AND lower(btrim(m.value)) NOT IN (SELECT model FROM priced)
//	  AND lower(regexp_replace(btrim(m.value), ':.*$', '')) NOT IN (SELECT model FROM priced);
//
//	-- 2) 空 mapping 账号必须有「有效清单」（非空字符串数组）；期望 0 行
//	--    （空 mapping + 合法清单是合规形态，不算命中；此处命中的是既无 mapping
//	--    又无有效清单的账号——运行时 deny-all，需补 allowed_models/mapping 或下线）
//	SELECT a.id, a.name, a.status, a.schedulable,
//	  CASE WHEN NOT (a.extra ? 'allowed_models') THEN 'no_allowed_models_key'
//	    WHEN jsonb_typeof(a.extra->'allowed_models') <> 'array' THEN 'allowed_models_not_array'
//	    WHEN NOT EXISTS (SELECT 1 FROM jsonb_array_elements_text(a.extra->'allowed_models')
//	                     WHERE btrim(value) <> '') THEN 'allowed_models_empty'
//	  END AS reason
//	FROM accounts a
//	WHERE a.deleted_at IS NULL AND a.platform = 'ollama_cloud'
//	  AND COALESCE(a.credentials->'model_mapping','{}'::jsonb) = '{}'::jsonb
//	  AND (NOT (a.extra ? 'allowed_models')
//	    OR jsonb_typeof(a.extra->'allowed_models') <> 'array'
//	    OR NOT EXISTS (SELECT 1 FROM jsonb_array_elements_text(a.extra->'allowed_models')
//	                   WHERE btrim(value) <> ''));
//
// 上线后观察断言：日志中 `openai_usage.pricing_missing_record_zero_cost` 出现
// 次数必须为 0（出现即回滚放量）。定价门禁已前移到上游 I/O 之前的请求期预检
// （openai_gateway_ollama_cloud_pricing_preflight.go，未定价直接 400，不发上游）；
// 记账阶段不再拒绝——这里只保留零成本落账 + 本告警作为「预检漏放」的兜底观测，
// 两者不互相遮蔽：告警出现即说明有请求绕过了预检，需要排查而不是靠记账阶段补拒。
//

const cacheExceedsInputReason = "provider cache tokens exceed input tokens"

func (usage OpenAIUsage) invalidMeterReason(missingInput bool) string {
	if usage.meterIssue != "" {
		return usage.meterIssue
	}
	if reason := invalidProviderCounts(usage.InputTokens, usage.OutputTokens, usage.CacheReadInputTokens,
		usage.CacheCreationInputTokens, usage.ImageInputTokens, usage.ImageOutputTokens, usage.ImageCacheReadTokens); reason != "" {
		return reason
	}
	// OpenAI input is inclusive of cache reads and writes. Anthropic's native
	// input counter is exclusive, so this invariant is specific to this format.
	if !missingInput && (usage.CacheReadInputTokens > usage.InputTokens || usage.CacheCreationInputTokens > usage.InputTokens-usage.CacheReadInputTokens) {
		return cacheExceedsInputReason
	}
	return ""
}

func (result *OpenAIForwardResult) invalidTokenUsage(missingInput bool) (OpenAIUsage, string) {
	for i, turn := range result.TurnUsages {
		if reason := turn.invalidMeterReason(false); reason != "" {
			return turn, fmt.Sprintf("turn %d: %s", i+1, reason)
		}
	}
	if parts := result.Usage.hostedSnapshot; parts != nil {
		if reason := parts.base.invalidMeterReason(false); reason != "" {
			return parts.base, reason
		}
	}
	return result.Usage, result.Usage.invalidMeterReason(missingInput)
}

func (usage OpenAIUsage) billingUsageTokens() UsageTokens {
	creationTokens := usage.CacheCreationInputTokens
	if creationTokens <= 0 {
		creationTokens = max(usage.CacheCreation5mTokens, 0) + max(usage.CacheCreation1hTokens, 0)
	}
	tokens := UsageTokens{
		InputTokens:            max(usage.InputTokens-usage.CacheReadInputTokens-creationTokens, 0),
		ImageInputTokens:       max(usage.ImageInputTokens-usage.ImageCacheReadTokens, 0),
		ImageCacheReadTokens:   usage.ImageCacheReadTokens,
		OutputTokens:           usage.OutputTokens,
		CacheCreationTokens:    creationTokens,
		CacheCreation5mTokens:  usage.CacheCreation5mTokens,
		CacheCreation1hTokens:  usage.CacheCreation1hTokens,
		CacheCreation30mTokens: usage.CacheCreation30mInputTokens,
		CacheCreation12hTokens: usage.CacheCreation12hInputTokens,
		CacheReadTokens:        usage.CacheReadInputTokens,
		ImageOutputTokens:      usage.ImageOutputTokens,
	}
	return tokens
}

// RecordUsage records usage and deducts balance
func (s *OpenAIGatewayService) RecordUsage(ctx context.Context, input *OpenAIRecordUsageInput) error {
	if input == nil {
		return errors.New("openai usage input is nil")
	}
	result := input.Result
	if result == nil {
		return errors.New("openai usage result is nil")
	}
	// Native endpoints only settle completed, measured responses. In particular,
	// a missing meter must never enter the generic per-request fallback (one call).
	toolSKU := result.deepSeekToolSKU()
	if toolSKU != "" && (result.DeepSeekToolUnits <= 0 || input.CyberBlocked || !result.catalogUsage().success) {
		return nil
	}
	apiKey := RequestCatalogFromContext(ctx).groupFor(input.APIKey)
	user := input.User
	account := input.Account
	subscription := input.Subscription
	if err := validateAPIKeyRouteSubscriptionIdentity(apiKey, user, subscription); err != nil {
		return err
	}
	// 配额平台在入口即回退到选中账号平台（含 RecordCyberPolicyUsageLog 等缺省调用方），
	// 使 usagePricingContext 的渠道定价作用域与下方 user×platform 配额扣减严格同源。
	quotaPlatform := input.QuotaPlatform
	if quotaPlatform == "" {
		quotaPlatform = PlatformFromAPIKey(apiKey)
		if quotaPlatform == PlatformComposite && account != nil {
			quotaPlatform = account.Platform
		}
	}
	ctx = usagePricingContext(ctx, apiKey, quotaPlatform)
	if s.rateLimitService != nil && account != nil && account.Platform == PlatformOpenAI {
		s.rateLimitService.ResetOpenAI403Counter(ctx, account.ID)
	}
	billingAccount, err := resolveCredentialAccount(ctx, s.accountRepo, account)
	if err != nil {
		return err
	}
	if input.CyberBlocked {
		result.UnitRequestFailed = true
	}
	if !isGrokVideoUsageResult(result, nil) {
		ApplyOpenAIImageBillingResolution(result)
	}
	soleTurnRes, hasSoleTurnTier := resolveOpenAITurnUsageServiceTiers(billingAccount, result)
	if hasSoleTurnTier {
		logServiceTierBillingDowngrade("service.openai_gateway", account, result.RequestID, soleTurnRes)
		if soleTurnRes.Billing != "" {
			soleTier := soleTurnRes.Billing
			result.ServiceTier = &soleTier
		} else {
			result.ServiceTier = nil
		}
	} else {
		logServiceTierBillingDowngrade("service.openai_gateway", account, result.RequestID, ApplyOpenAIServiceTierBillingResolution(billingAccount, result))
	}

	// OpenAI input_tokens 是总输入，包含缓存读取和缓存写入明细。
	// 将三类 token 拆成互斥桶，避免缓存写入同时按普通输入和 cache_write 重复计费。
	tokens := result.Usage.billingUsageTokens()
	actualInputTokens := tokens.InputTokens

	if result.ImageEndpoint || result.ImageCount > 0 || result.VideoCount > 0 || result.AudioUsage != nil || result.FrozenVideoQuote != nil {
		if s.billingService.forRequest(ctx).exactCatalogRow(result.Model).explicitMode() || s.billingService.forRequest(ctx).exactCatalogRow(result.BillingModel).explicitMode() || s.billingService.forRequest(ctx).exactCatalogRow(result.UpstreamModel).explicitMode() {
			apiKey = s.apiKeyWithFreshGroupMediaPricing(ctx, apiKey)
		}
	}
	// Get rate multiplier
	multiplier := 1.0
	if s.cfg != nil {
		multiplier = s.cfg.Default.RateMultiplier
	}
	if apiKey.GroupID != nil && apiKey.Group != nil {
		multiplier = s.ResolveUserGroupRateMultiplier(ctx, user.ID, *apiKey.GroupID, apiKey.Group.RateMultiplier)
	}
	// token 倍率叠加高峰因子；独立生图倍率和图片按次倍率不受影响。
	// 高峰因子按请求级 PricingAt 现算（与利润门 D 同源同刻，跨峰谷请求不中途
	// 变价）；未装配 PricingAt 的路径回退记录时刻，保持既有行为。不并入上面的
	// Resolve，以免污染 user:group 倍率缓存。
	baseMultiplier := multiplier
	pricingAt := requestCatalogAt(ctx, openAIUsagePricingAt(input))
	multiplier, imageMultiplier := computePeakAwareMultipliers(apiKey, baseMultiplier, pricingAt)
	videoMultiplier := resolveVideoRateMultiplier(apiKey, baseMultiplier)

	requestID := resolveUsageBillingRequestID(ctx, result.RequestID)
	if result.OpenAIWSMode {
		if upstreamRequestID := strings.TrimSpace(result.RequestID); upstreamRequestID != "" {
			requestID = upstreamRequestID
		}
	}
	// Async Grok video: always use the stable task id for dedup (status + content polls
	// share one bill). Context-local client/local IDs would otherwise create a new row
	// per poll if Redis claim is lost.
	if result.VideoCount > 0 || strings.HasPrefix(result.ResponseID, "seedance:") || strings.HasPrefix(result.ResponseID, "compat-video:") {
		if stable := StableGrokVideoBillingRequestID(firstNonEmpty(
			strings.TrimPrefix(strings.TrimSpace(result.RequestID), "grok-video:"),
			strings.TrimSpace(result.ResponseID),
			strings.TrimPrefix(strings.TrimSpace(requestID), "grok-video:"),
		)); stable != "" {
			requestID = stable
		}
	}

	var cost *CostBreakdown
	billingModels := s.openAIBillingModelsForResult(ctx, apiKey, account, result, input.ChannelUsageFields)
	serviceTier := ""
	if result.ServiceTier != nil {
		serviceTier = strings.TrimSpace(*result.ServiceTier)
	}
	longContextBillingGate := openAILongContextBillingGate(billingAccount)
	modelLongContextExempt := openAISubscriptionLongContextExempt(billingAccount, result)
	recordTariffIssue := func(err error) error {
		// Synthetic create-time unit probes have no settled usage to preserve.
		if ctx.Value(videoPreparedUsageKey{}) != nil {
			return err
		}
		evidence := tariffUsageEvidence{
			RequestID: requestID, PricingAt: pricingAt, Tokens: tokens, RateMultiplier: multiplier, SearchCount: result.SearchCount,
			RequestedModel: firstNonEmpty(input.OriginalModel, result.Model), UpstreamModel: result.UpstreamModel, SubscriptionID: optionalSubscriptionID(subscription), ChannelID: input.ChannelID,
			ServiceTier: serviceTier, ReasoningEffort: optionalStringValue(result.ReasoningEffort),
			PayloadHash: resolveUsageBillingPayloadFingerprint(ctx, input.RequestPayloadHash), QuotaPlatform: input.QuotaPlatform,
		}
		if toolSKU != "" {
			evidence.DeepSeekToolUnits = result.DeepSeekToolUnits
			evidence.RateMultiplier = deepSeekToolRate(apiKey.Group, baseMultiplier)
		}
		var mediaIssue *mediaCardTariffIssue
		if errors.As(err, &mediaIssue) {
			u := result.catalogUsage()
			evidence.Media, evidence.ImageCount, evidence.VideoCount = result.MediaUsage, u.images, result.VideoCount
			if len(result.MediaUsage.Images) > 0 {
				evidence.ImageCount = len(result.MediaUsage.Images)
			}
			evidence.ProviderBillableSeconds, evidence.RateMultiplier = u.seconds, mediaIssue.rate
			evidence.PriceTrace = RequestCatalogFromContext(ctx).trace(&CostBreakdown{priceBasis: mediaIssue.basis}, mediaIssue.Model, apiKey.Group)
		}
		return recordTariffUsageIssue(ctx, s.usageLogRepo, err, user, apiKey, account, evidence)
	}
	isVideoUsage := isGrokVideoUsageResult(result, billingModels)
	missingInputWithCache := result.Usage.InputTokens == 0 && (tokens.CacheReadTokens > 0 || tokens.CacheCreationTokens > 0) &&
		len(result.TurnUsages) == 0 && result.Usage.hostedSnapshot == nil && toolSKU == "" &&
		!result.ImageEndpoint && result.MediaUsage == nil && result.FrozenVideoQuote == nil &&
		result.Usage.ImageInputTokens == 0 && result.Usage.ImageOutputTokens == 0 &&
		usageIncompleteWithMissingInput(result, isVideoUsage, nil)
	if invalid, reason := result.invalidTokenUsage(missingInputWithCache); reason != "" {
		// Preserve the provider counts before cache subtraction; ordinary usage
		// rows and monetary deduplication keys are reserved for settled usage.
		tokens = invalid.billingUsageTokens()
		tokens.InputTokens = invalid.InputTokens
		tokens.ImageInputTokens = invalid.ImageInputTokens
		tokens.CacheCreationTokens = invalid.CacheCreationInputTokens
		return recordTariffIssue(&TariffPriceIssue{Model: firstUsageBillingModel(billingModels), Reason: reason})
	}
	cost, err = s.calculateOpenAIRecordUsageCost(
		ctx,
		result,
		apiKey,
		billingModels,
		multiplier,
		imageMultiplier,
		videoMultiplier,
		baseMultiplier,
		tokens,
		serviceTier,
		longContextBillingGate,
		modelLongContextExempt,
		pricingAt,
	)
	if err != nil {
		if isTariffPriceIssue(err) {
			return recordTariffIssue(err)
		}
		if !isUsagePricingUnavailableError(err) || ctx.Value(videoPreparedUsageKey{}) != nil {
			return err
		}
		// 定价缺失回到既有的全平台 fail-open 设计：零成本落账 + Warn 告警。
		// ollama_cloud 的请求期拒绝已前移到上游 I/O 之前的定价预检（见
		// openai_gateway_ollama_cloud_pricing_preflight.go）；记账阶段拒绝会在
		// 上游已调用、响应已写给客户端之后连 usage 记录一起丢掉，比零成本记录
		// 更难发现，故不再在此拒绝——本告警是「预检漏放」的观测依据。
		logger.L().With(
			zap.String("component", "service.openai_gateway"),
			zap.Strings("billing_models", billingModels),
			zap.String("requested_model", input.OriginalModel),
			zap.String("mapped_model", input.ChannelMappedModel),
			zap.String("upstream_model", result.UpstreamModel),
			zap.Int64("api_key_id", apiKey.ID),
			zap.Int64("account_id", account.ID),
		).Warn("openai_usage.pricing_missing_record_zero_cost", zap.Error(err))
		cost = &CostBreakdown{BillingMode: string(BillingModeToken)}
	}
	// response_model：按上游成功响应自报的模型计费（渠道显式开启才生效）。
	// 采纳条件见 responseModelBillingDeclaration + hasIdentifiedOpenAIResponsePricing
	// + responseModelBillingAdoptable。任一条件不满足都静默回落基线，即开启本模式前的
	// 既有行为。响应模型与基线同名时直接跳过：重算必然同价，白跑一次定价解析。
	baselineBillingModel := firstUsageBillingModel(billingModels)
	if responseModel := responseModelBillingDeclaration(
		input.BillingModelSource,
		result.UpstreamResponseModel,
		result.UpstreamResponseModelConflict,
		result.ImageCount > 0 || result.VideoCount > 0 || result.WebSearchCalls > 0 ||
			result.AudioUsage != nil || result.SearchCount > 0 || (cost != nil && cost.BillingMode != "" && cost.BillingMode != string(BillingModeToken)),
	); responseModel != "" && !strings.EqualFold(responseModel, baselineBillingModel) {
		if identified, responseChannelPriced := s.hasIdentifiedOpenAIResponsePricing(ctx, responseModel, apiKey); identified &&
			responseModelCurrencyAdoptable(s.billingService.forRequest(ctx), baselineBillingModel, responseModel, func() *ResolvedPricing {
				return s.resolveOpenAIChannelPricing(ctx, responseModel, apiKey)
			}, tokens, longContextBillingGate) {
			responseModels := s.filterCNProviderBillingModelCandidates(ctx, account, apiKey, usageBillingModelCandidates(responseModel))
			responseCost, responseErr := s.calculateOpenAIRecordUsageCost(
				ctx, result, apiKey, responseModels, multiplier, imageMultiplier,
				videoMultiplier, baseMultiplier, tokens, serviceTier, longContextBillingGate, modelLongContextExempt, pricingAt,
			)
			// 基线定价源以 baselineBillingModel 为准：它正是 calculateOpenAIRecordUsageCost
			// 内部做渠道定价判断时使用的模型，且"首候选有渠道价"必然意味着首候选就是实际
			// 定价基准（有渠道价就一定能算出价，循环不会落到后续候选）。
			baselineChannelPriced := s.resolveOpenAIChannelPricing(ctx, baselineBillingModel, apiKey) != nil
			if responseErr == nil && responseModelBillingAdoptable(cost, responseCost, baselineChannelPriced, responseChannelPriced) {
				logResponseModelBillingApplied("service.openai_gateway", account, result.RequestID,
					baselineBillingModel, responseModel, cost, responseCost)
				billingModels = responseModels
				cost = responseCost
			}
		}
	}

	// Free Fast changes only the customer charge. Keep priority TotalCost and
	// service_tier for upstream accounting, but evaluate ActualCost once more at
	// the Standard tier using the same channel, peak, and long-context policy.
	if resultBillsOpenAIFastAtStandard(apiKey, billingAccount, result, serviceTier) {
		standardCost, standardErr := s.calculateOpenAIRecordUsageCost(
			withCapOpenAIFastTurnTierToStandard(ctx),
			result,
			apiKey,
			billingModels,
			multiplier,
			imageMultiplier,
			videoMultiplier,
			baseMultiplier,
			tokens,
			"",
			longContextBillingGate,
			modelLongContextExempt,
			pricingAt,
		)
		if isTariffPriceIssue(standardErr) {
			return recordTariffIssue(standardErr)
		}
		if standardErr != nil && !isUsagePricingUnavailableError(standardErr) {
			return standardErr
		}
		// Missing pricing already fell back to a zero-cost log above; keep that
		// usage row instead of dropping it on the Standard re-evaluation.
		if standardErr == nil && cost != nil && standardCost != nil {
			cost.ActualCost = standardCost.ActualCost
		}
	}

	if missingInputWithCache {
		// Keep the observed counters for reconciliation, but never apply a
		// partial quote to the wallet, quota, account stats or billing dedup.
		if cost != nil && !usageIncompleteWithMissingInput(result, isVideoUsage, &cost.BillingMode) {
			return recordTariffIssue(&TariffPriceIssue{Model: firstUsageBillingModel(billingModels), Reason: cacheExceedsInputReason})
		}
		cost = &CostBreakdown{BillingMode: string(BillingModeToken)}
	}

	// Determine billing type
	isSubscriptionBilling := subscription != nil && apiKey.Group != nil && apiKey.Group.IsSubscriptionType()
	billingType := BillingTypeBalance
	if isSubscriptionBilling {
		billingType = BillingTypeSubscription
	}

	// Create usage log
	durationMs := int(result.Duration.Milliseconds())
	accountRateMultiplier := account.BillingRateMultiplier()

	// 确定 RequestedModel（渠道映射前的原始模型）
	requestedModel := result.Model
	if input.OriginalModel != "" {
		requestedModel = input.OriginalModel
	}
	sentModel := upstreamSentModel(result.Model, result.UpstreamModel)
	if result.UpstreamResponseModelConflict {
		logger.L().Warn("upstream_response_model_conflict",
			zap.String("platform", account.Platform),
			zap.Int64("account_id", account.ID),
			zap.String("request_id", requestID),
			zap.String("sent_model", sentModel),
			zap.String("selected_response_model", strings.TrimSpace(result.UpstreamResponseModel)),
		)
	}

	imageSizeBreakdown := cloneImageSizeBreakdown(result.ImageSizeBreakdown)
	if result.Usage.ImageCacheReadTokens > 0 {
		if imageSizeBreakdown == nil {
			imageSizeBreakdown = make(map[string]int)
		}
		// Keep the image cache split in the existing usage_logs JSONB payload.
		imageSizeBreakdown["image_cache_read_tokens"] = result.Usage.ImageCacheReadTokens
	}
	usageLog := &UsageLog{
		UserID:                   user.ID,
		APIKeyID:                 apiKey.ID,
		AccountID:                account.ID,
		RequestID:                requestID,
		UpstreamRequestID:        usageUpstreamRequestIDPtr(account, result.UpstreamHeaders, result.OpenAIWSMode),
		Model:                    result.Model,
		RequestedModel:           requestedModel,
		UpstreamModel:            optionalTrimmedStringPtr(result.UpstreamModel),
		UpstreamResponseModel:    optionalTrimmedStringPtr(result.UpstreamResponseModel),
		UpstreamModelMismatch:    upstreamModelMismatch(sentModel, result.UpstreamResponseModel),
		ServiceTier:              result.ServiceTier,
		ReasoningEffort:          result.ReasoningEffort,
		RequestedReasoningEffort: coalesceRequestedReasoningEffort(result.RequestedReasoningEffort, result.ReasoningEffort),
		InboundEndpoint:          optionalTrimmedStringPtr(input.InboundEndpoint),
		UpstreamEndpoint:         optionalTrimmedStringPtr(input.UpstreamEndpoint),
		UsageEstimated:           result.UsageEstimated,
		InputTokens:              actualInputTokens,
		OutputTokens:             result.Usage.OutputTokens,
		CacheCreationTokens:      result.Usage.CacheCreationInputTokens,
		CacheCreation5mTokens:    result.Usage.CacheCreation5mTokens,
		CacheCreation1hTokens:    result.Usage.CacheCreation1hTokens,
		CacheCreation30mTokens:   result.Usage.CacheCreation30mInputTokens,
		CacheCreation12hTokens:   result.Usage.CacheCreation12hInputTokens,
		CacheReadTokens:          result.Usage.CacheReadInputTokens,
		ImageInputTokens:         result.Usage.ImageInputTokens,
		ImageOutputTokens:        result.Usage.ImageOutputTokens,
		ImageCount:               result.ImageCount,
		ImageSize:                optionalTrimmedStringPtr(result.ImageSize),
		ImageInputSize:           optionalTrimmedStringPtr(result.ImageInputSize),
		ImageOutputSize:          optionalTrimmedStringPtr(result.ImageOutputSize),
		ImageSizeSource:          optionalTrimmedStringPtr(result.ImageSizeSource),
		ImageSizeBreakdown:       imageSizeBreakdown,
		NativeCompactionV2:       input.NativeCompactionV2,
	}
	if isVideoUsage {
		usageLog.VideoCount = result.VideoCount
		usageLog.VideoResolution = optionalTrimmedStringPtr(NormalizeVideoBillingResolutionOrDefault(result.VideoResolution))
		videoDurationSeconds := NormalizeVideoBillingDurationSecondsOrDefault(result.VideoDurationSeconds)
		usageLog.VideoDurationSeconds = &videoDurationSeconds
	}
	if cost != nil {
		usageLog.InputCost = cost.InputCost
		usageLog.ImageInputCost = cost.ImageInputCost
		usageLog.OutputCost = cost.OutputCost
		usageLog.ImageOutputCost = cost.ImageOutputCost
		usageLog.CacheCreationCost = cost.CacheCreationCost
		usageLog.CacheReadCost = cost.CacheReadCost
		usageLog.TotalCost = cost.TotalCost
		usageLog.ActualCost = cost.ActualCost
		usageLog.LongContextBillingApplied = cost.LongContextBillingApplied
	}
	if cost != nil && cost.catalogUnitMode.isCatalogUnit() {
		usageLog.RateMultiplier = cost.catalogUnitMultiplier
		usageLog.ImageCount = result.catalogUsage().images
		usageLog.BillingUnits = mediaCopyPtr(&cost.catalogUnits)
		if isVideoUsage {
			usageLog.VideoDurationSeconds = wholeProviderSeconds(result.ProviderBillableSeconds)
		}
	} else if (isVideoUsage || strings.HasPrefix(result.ResponseID, "seedance:") || strings.HasPrefix(result.ResponseID, "compat-video:")) && (cost == nil || cost.BillingMode != string(BillingModeToken)) {
		usageLog.RateMultiplier = videoMultiplier
	} else if result.ImageCount > 0 {
		usageLog.RateMultiplier = imageUsageRateMultiplier(apiKey, cost, multiplier, imageMultiplier)
	} else {
		usageLog.RateMultiplier = multiplier
	}
	usageLog.AccountRateMultiplier = &accountRateMultiplier
	usageLog.BillingType = billingType
	usageLog.Stream = result.Stream
	if input.CyberBlocked {
		usageLog.RequestType = RequestTypeCyberBlocked
	}
	usageLog.OpenAIWSMode = result.OpenAIWSMode
	usageLog.DurationMs = &durationMs
	usageLog.FirstTokenMs = result.FirstTokenMs
	usageLog.PricingAt = &pricingAt
	usageLog.CreatedAt = time.Now()
	// 设置渠道信息
	usageLog.ChannelID = optionalInt64Ptr(input.ChannelID)
	usageLog.ModelMappingChain = optionalTrimmedStringPtr(input.ModelMappingChain)
	// 设置计费模式
	if cost != nil && cost.BillingMode != "" {
		billingMode := cost.BillingMode
		usageLog.BillingMode = &billingMode
	} else if isVideoUsage {
		billingMode := string(BillingModeVideo)
		usageLog.BillingMode = &billingMode
	} else if result.ImageCount > 0 {
		billingMode := string(BillingModeImage)
		usageLog.BillingMode = &billingMode
	} else {
		billingMode := string(BillingModeToken)
		usageLog.BillingMode = &billingMode
	}
	// 添加 UserAgent / IPAddress。取副本地址：指向 input 字段会让整个 input（含 Result
	// 及其引用的请求体）随异步写入的 usageLog 一直存活。
	if userAgent := input.UserAgent; userAgent != "" {
		usageLog.UserAgent = &userAgent
	}
	if ipAddress := input.IPAddress; ipAddress != "" {
		usageLog.IPAddress = &ipAddress
	}

	// 添加 SessionID（客户端显式会话标识；缺失/无效时保持 nil）
	usageLog.SessionID = optionalTrimmedStringPtr(input.SessionID)

	if apiKey.GroupID != nil {
		usageLog.GroupID = apiKey.GroupID
	}
	if subscription != nil {
		usageLog.SubscriptionID = &subscription.ID
	}

	if cost != nil && cost.catalogUnitMode.isCatalogUnit() && recordFailedCatalogAttempt(ctx, s.usageLogRepo, usageLog, cost, result.catalogUsage().success, "service.openai_gateway") {
		return nil
	}
	// 「上游已计费、本站一个 token 都没读到」的收尾（客户端断开后尾部 usage 再也
	// 读不到，或非流式响应体被取消读取）：显式标记 billing_mode=usage_incomplete，
	// 让这条请求在 usage_logs 里有行可对账，而不是静默变成 0/0/0 或整条消失。
	// token 列保持真实零值，不估算、不伪造；对账侧按 upstream_request_id 回填。
	// A video quote probes a single output unit before the provider has sent any input usage.
	if ctx.Value(videoPreparedUsageKey{}) == nil &&
		(usageIncompleteWithoutAnyUsage(result, isVideoUsage, usageLog.BillingMode) ||
			usageIncompleteWithMissingInput(result, isVideoUsage, usageLog.BillingMode)) {
		incompleteMode := string(BillingModeUsageIncomplete)
		usageLog.BillingMode = &incompleteMode
		if missingInputWithCache {
			writeUsageLogBestEffort(ctx, s.usageLogRepo, usageLog, "service.openai_gateway")
			s.deferredService.ScheduleLastUsedUpdate(account.ID)
			return nil
		}
	}

	// 计算账号统计定价费用（使用最终上游模型匹配自定义规则）
	var statsErr error
	if apiKey.GroupID != nil {
		longContextStatsEnabled := accountStatsLongContextPricingEnabled(longContextBillingGate) && !modelLongContextExempt
		switch {
		case toolSKU != "":
			usageLog.AccountStatsCost, statsErr = deepSeekAccountStatsCost(ctx, s.channelService.forRequestPricing(ctx), s.billingService.forRequest(ctx), account.ID, *apiKey.GroupID, toolSKU, float64(result.DeepSeekToolUnits), cost.TotalCost)
		case len(result.TurnUsages) > 0:
			// 多轮服务端循环（如 video_read）按轮计账号统计成本，避免聚合 token
			// 跨越长上下文档位；单轮及以下仍走 applyAccountStatsCost。
			statsErr = applyAccountStatsCostWithTurns(ctx, usageLog, s.channelService, s.billingService,
				account.ID, *apiKey.GroupID, result.UpstreamModel, result.Model,
				tokens, result.TurnUsages, cost.TotalCost, pricingAt,
				longContextStatsEnabled, 1,
			)
		default:
			statsErr = applyAccountStatsCost(ctx, usageLog, s.channelService, s.billingService,
				account.ID, *apiKey.GroupID, result.UpstreamModel, result.Model,
				tokens, cost.TotalCost, pricingAt,
				longContextStatsEnabled, 1,
				result.MediaUsage,
			)
		}
		if statsErr != nil && ctx.Value(videoPreparedUsageKey{}) != nil {
			return statsErr // A quote probe is not a completed request.
		}
	}

	if quote := result.FrozenVideoQuote; quote != nil {
		// A legacy frozen scalar is still billable, but has no provable create revision.
		usageLog.PriceTrace = quote.PriceTrace
	} else if result.BillingClaimOwner == "" {
		// A leased legacy poll without a frozen quote has no creation trace either.
		usageLog.PriceTrace = RequestCatalogFromContext(ctx).trace(cost, firstUsageBillingModel(billingModels), apiKey.Group)
	}
	simpleModeKeyRateLimitOnly := simpleModeKeyRateLimitBillingEnabled(s.cfg, apiKey)
	if captureVideoPreparedUsage(ctx, usageLog, input, cost, accountRateMultiplier, isSubscriptionBilling, s.cfg) {
		return nil
	}
	if s.cfg != nil && s.cfg.RunMode == config.RunModeSimple && !simpleModeKeyRateLimitOnly {
		writeUsageLogBestEffort(ctx, s.usageLogRepo, usageLog, "service.openai_gateway")
		recordAccountStatsIssue(ctx, s.usageLogRepo, statsErr, usageLog, account.Platform, pricingAt, tokens, result.MediaUsage)
		logger.LegacyPrintf("service.openai_gateway", "[SIMPLE MODE] Usage recorded (not billed): user=%d, tokens=%d", usageLog.UserID, usageLog.TotalTokens())
		s.deferredService.ScheduleLastUsedUpdate(account.ID)
		return nil
	}

	applied, billingErr := applyUsageBilling(ctx, requestID, usageLog, &postUsageBillingParams{
		Cost:                       cost,
		User:                       user,
		APIKey:                     apiKey,
		Account:                    account,
		Subscription:               subscription,
		RequestPayloadHash:         resolveUsageBillingPayloadFingerprint(ctx, input.RequestPayloadHash),
		IsSubscriptionBill:         isSubscriptionBilling && !simpleModeKeyRateLimitOnly,
		AccountRateMultiplier:      accountRateMultiplier,
		APIKeyService:              input.APIKeyService,
		Platform:                   quotaPlatform,
		SimpleModeKeyRateLimitOnly: simpleModeKeyRateLimitOnly,
	}, s.billingDeps(), s.usageBillingRepo)

	if billingErr != nil {
		// A leased async video can be retried by a later poll. Do not let an
		// unsettled log occupy usage_logs' unique task key before that retry:
		// its successful log would otherwise be ignored by ON CONFLICT.
		if strings.TrimSpace(result.BillingClaimOwner) != "" {
			return billingErr
		}
		usageLog.ActualCost = 0
		writeUsageLogBestEffort(ctx, s.usageLogRepo, usageLog, "service.openai_gateway")
		return billingErr
	}
	writeUsageLogBestEffort(ctx, s.usageLogRepo, usageLog, "service.openai_gateway")
	if applied {
		recordAccountStatsIssue(ctx, s.usageLogRepo, statsErr, usageLog, account.Platform, pricingAt, tokens, result.MediaUsage)
	}

	return nil
}

// hasIdentifiedOpenAIResponsePricing 判断上游自报的响应模型是否可以作为计费基准，
// 并回传它是否解析到了渠道级定价（供 responseModelBillingAdoptable 的跨定价源守卫使用，
// 避免为此再解析一次）。
// 只接受管理员为该模型显式配置的渠道定价，或价格表中能被确定性识别的条目；
// 刻意不接受按子串猜出来的系列兜底价，否则上游随便编一个含 "haiku" 的名字就能把
// 计费拉到最便宜的系列价上。详见 responseModelBillingDeclaration。
func (s *OpenAIGatewayService) hasIdentifiedOpenAIResponsePricing(ctx context.Context, model string, apiKey *APIKey) (identified bool, channelPriced bool) {
	model = strings.TrimSpace(model)
	if model == "" {
		return false, false
	}
	if s.resolveOpenAIChannelPricing(ctx, model, apiKey) != nil {
		return true, true
	}
	billing := s.billingService.forRequest(ctx)
	return billing.exactCatalogUnit(model) == nil && billing.HasIdentifiedTokenPricing(model), false
}

// openAILongContextBillingGate returns the per-account long-context opt-in.
// The flag is an OpenAI-only account setting, so other platforms (Grok) return
// nil — "no per-account gate" — and are governed by the group toggle alone.
// Returning a hardcoded false for them would veto the official model ladders
// (e.g. the Grok >=200k 2x card) that no account setting can ever re-enable.
func openAILongContextBillingGate(account *Account) *bool {
	if account == nil || !account.IsOpenAI() {
		return nil
	}
	enabled := account.IsOpenAILongContextBillingEnabled()
	return &enabled
}

// openAISubscriptionLongContextExempt 按实际凭据和最终发送模型判断订阅豁免。
// GPT-6.1 / GPT-6.2 / GPT-6.3 的订阅请求不再收取模型长上下文附加费；API Key 仍使用 API 价卡。
// 使用发送模型，避免客户别名、渠道计费模型或响应模型计费切换改变上游订阅规则。
func openAISubscriptionLongContextExempt(account *Account, result *OpenAIForwardResult) bool {
	if !account.IsOpenAIOAuthLike() || result == nil {
		return false
	}
	model := strings.TrimSpace(result.UpstreamModel)
	if model == "" {
		model = result.Model
	}
	return openai.GPT63ModelID(model) != "" || openai.GPT62ModelID(model) != "" || openai.IsGPT61SolModelSpelling(model) || openai.IsGPT61TerraModelSpelling(model)
}

// A completed commercial-card request can lack an observed pricing dimension.
// Keep both error identities and the actual selling basis, not a catalog fallback.
type mediaCardTariffIssue struct {
	*TariffPriceIssue
	cause error
	basis priceBasis
	rate  float64
}

func (e *mediaCardTariffIssue) Unwrap() []error { return []error{e.TariffPriceIssue, e.cause} }

func (s *OpenAIGatewayService) calculateOpenAIRecordUsageCost(
	ctx context.Context,
	result *OpenAIForwardResult,
	apiKey *APIKey,
	billingModels []string,
	multiplier float64,
	imageMultiplier float64,
	videoMultiplier float64,
	webSearchMultiplier float64,
	tokens UsageTokens,
	serviceTier string,
	longContextBillingGate *bool,
	modelLongContextExempt bool,
	pricingAt time.Time,
) (*CostBreakdown, error) {
	billingModel := firstUsageBillingModel(billingModels)
	if sku := result.deepSeekToolSKU(); sku != "" {
		return s.deepSeekToolCost(ctx, apiKey, sku, result.DeepSeekToolUnits, webSearchMultiplier)
	}
	if result != nil && result.FrozenVideoQuote != nil {
		quote := result.FrozenVideoQuote
		return result.catalogUsage().cost(&ResolvedPricing{Mode: quote.Mode, catalogUnitPrice: &quote.Price, Source: PricingSourceLiteLLM}, quote.Multiplier)
	}
	if result != nil && result.WebSearchCalls == 0 {
		if row := s.billingService.forRequest(ctx).exactCatalogRow(billingModel); row.explicitMode() && s.resolveOpenAIChannelPricing(ctx, billingModel, apiKey) == nil {
			video := result.VideoCount > 0 || strings.HasPrefix(result.ResponseID, "compat-video:") || strings.HasPrefix(result.ResponseID, "seedance:")
			image := result.ImageEndpoint || result.ImageCount > 0
			if !catalogMediaOverride(apiKey, billingModel, result.ImageSize, result.VideoResolution, image, video, result.AudioUsage) && (!imageCountBillingApplies(apiKey, result.ImageEndpoint) || row.GloryBillingMode == BillingModePerImage) {
				if row.GloryBillingMode.isCatalogUnit() {
					rate := webSearchMultiplier
					if video {
						rate = videoMultiplier
					} else if image {
						rate = imageMultiplier
					}
					resolved := row.resolvedCatalogUnit()
					cost, err := result.catalogUsage().cost(resolved, rate)
					if err == nil && result.SearchCount > 0 {
						extra := s.billingService.CalculateSearchCost(result.SearchCount, groupSearchPricePer1kFromAPIKey(apiKey), webSearchMultiplier)
						cost.TotalCost += extra.TotalCost
						cost.ActualCost += extra.ActualCost
					}
					return cost, err
				}
				// Explicit global token pricing also applies on media endpoints.
				if strings.HasPrefix(result.ResponseID, "compat-video:") && tokens.OutputTokens <= 0 {
					return nil, fmt.Errorf("%w: compatible video completion is missing token usage", ErrMediaUsageIncomplete)
				}
				if image || video || result.AudioUsage != nil {
					return s.calculateOpenAIRecordUsageTokenCost(
						ctx, apiKey, billingModel, multiplier, pricingAt, tokens,
						result.ImageCount, result.ImageCountUnmeasured, serviceTier,
						optionalStringValue(result.ReasoningEffort), longContextBillingGate, modelLongContextExempt,
					)
				}
			}
		}
	}
	if result != nil && strings.HasPrefix(result.ResponseID, "compat-video:") {
		resolved := s.resolveOpenAIChannelPricing(ctx, billingModel, apiKey)
		if resolved == nil {
			return nil, fmt.Errorf("compatible video requires configured pricing for %s", billingModel)
		}
		if resolved.Mode == BillingModeToken && tokens.OutputTokens <= 0 {
			return nil, fmt.Errorf("compatible video completion is missing token usage for %s", billingModel)
		}
		// This new protocol has no Grok default tier or eight-second fallback.
		// Preserve exact usage even for an existing scalar configured card.
		if resolved.channelPricing == nil || resolved.channelPricing.MediaPricing == nil {
			if result.MediaUsage == nil {
				return nil, fmt.Errorf("compatible video completion is missing media usage")
			}
			media := result.MediaUsage
			units := float64(media.Count)
			mediaMultiplier := videoMultiplier
			if resolved.Mode == BillingModeVideo {
				if media.DurationSeconds <= 0 {
					return nil, fmt.Errorf("compatible video completion is missing duration")
				}
				units *= media.DurationSeconds
			}
			if resolved.Mode == BillingModeToken {
				mediaMultiplier = multiplier
			}
			return s.billingService.CalculateCostUnified(CostInput{
				Ctx: ctx, Model: billingModel, GroupID: apiKey.GroupID, Group: apiKey.Group,
				Tokens: tokens, MediaUsage: media, RequestCount: media.Count, UsageUnits: units, SizeTier: media.Resolution,
				RateMultiplier: mediaMultiplier, PricingAt: pricingAt, Resolver: s.resolver, Resolved: resolved,
			})
		}
	}
	// Explicit multidimensional cards must reach the unified engine before
	// scalar image/video shortcuts. Missing dimensions must return its error,
	// never fall through to a cheaper legacy rate.
	if result != nil {
		if resolved := s.resolveOpenAIChannelPricing(ctx, billingModel, apiKey); resolved != nil &&
			resolved.channelPricing != nil && resolved.channelPricing.MediaPricing != nil {
			mediaMultiplier := multiplier
			if resolved.Mode != BillingModeToken {
				if result.VideoCount > 0 || strings.HasPrefix(result.ResponseID, "seedance:") || strings.HasPrefix(result.ResponseID, "compat-video:") {
					mediaMultiplier = videoMultiplier
				} else if result.ImageEndpoint || result.ImageCount > 0 {
					mediaMultiplier = imageMultiplier
				}
			}
			cost, err := s.billingService.CalculateCostUnified(CostInput{
				Ctx: ctx, Model: billingModel, GroupID: apiKey.GroupID, Group: apiKey.Group,
				Tokens: tokens, MediaUsage: result.MediaUsage, RequestCount: 1,
				RateMultiplier: mediaMultiplier, PricingAt: pricingAt, ServiceTier: serviceTier,
				ReasoningEffort: optionalStringValue(result.ReasoningEffort),
				Resolver:        s.resolver, Resolved: resolved,
				LongContextBillingEnabled:      longContextBillingGate,
				DisableModelLongContextPricing: modelLongContextExempt,
			})
			if media := result.MediaUsage; errors.Is(err, ErrMediaUsageIncomplete) && media != nil && (media.Count > 0 || len(media.Images) > 0) &&
				!result.UnitRequestFailed && result.SucceededForScheduling() && ctx.Value(videoPreparedUsageKey{}) == nil {
				issue := &mediaCardTariffIssue{TariffPriceIssue: &TariffPriceIssue{billingModel, err.Error()}, cause: err, rate: mediaMultiplier}
				issue.basis.set(billingModel, resolved.Source, resolved.channelPricing)
				return nil, issue
			}
			return cost, err
		}
		if result.ImageEndpoint && result.MediaUsage != nil && result.MediaUsage.Count == 0 {
			return &CostBreakdown{BillingMode: string(BillingModeImage)}, nil
		}
	}
	if result != nil && result.WebSearchCalls > 0 {
		// Codex alpha/search 网页搜索按次计费：上游不返回 usage/token 字段，单价只取
		// 分组覆盖价（nil 时默认 0.01 = 官方 $10/1000 次），不参与渠道级模型定价。
		// 倍率与 image/video 按次口径一致：使用不含高峰因子的基础倍率
		//（用户专属 > 分组 rate_multiplier > 系统默认），与分组表单的价格预览承诺一致。
		return s.billingService.CalculateWebSearchCost(result.WebSearchCalls, webSearchPricePerCallFromAPIKey(apiKey), webSearchMultiplier), nil
	}
	if isGrokVideoUsageResult(result, billingModels) {
		if resolved := s.resolveOpenAIChannelPricing(ctx, billingModel, apiKey); resolved == nil || resolved.Mode != BillingModeToken {
			return s.calculateOpenAIVideoCost(ctx, billingModel, apiKey, result, videoMultiplier)
		}
	}
	if result != nil && result.AudioUsage != nil {
		if resolved := s.resolveOpenAIChannelPricing(ctx, billingModel, apiKey); resolved != nil &&
			(resolved.Mode == BillingModePerRequest) {
			gid := apiKey.Group.ID
			return s.billingService.CalculateCostUnified(CostInput{
				Ctx: ctx, Model: billingModel, GroupID: &gid, Group: apiKey.Group,
				UsageUnits: result.AudioUsage.DurationOrUnits, SizeTier: result.AudioUsage.Mode,
				RateMultiplier: webSearchMultiplier, Resolver: s.resolver, Resolved: resolved,
				ReasoningEffort: optionalStringValue(result.ReasoningEffort),
			})
		}
		cfg := groupAudioPriceConfigFromAPIKey(apiKey)
		if issue := s.billingService.NativeCurrencyPricingIssue(ctx, billingModel); issue != nil {
			if _, source, ok := mediaMeterAdmissiblePrice(s.billingService.forRequest(ctx), PriceCheckInput{Model: billingModel, Group: apiKey.Group, MediaMeter: MediaMeterAudio, SizeTier: result.AudioUsage.Mode}); !ok || source != PricingSourceGroup {
				return nil, nativeCurrencyPricingError(issue)
			}
		}
		return s.billingService.CalculateAudioCost(result.AudioUsage.Mode, result.AudioUsage.DurationOrUnits, cfg, webSearchMultiplier), nil
	}

	if result != nil && result.ImageCount > 0 {
		// 分组显式开启按张计费且来自图片端点时强制走图片计费；否则渠道 token 定价优先。
		// 混合的 Responses/Chat/WS 请求即使产出了图片，也不能因开关丢失文本 token 费用。
		if imageCountBillingApplies(apiKey, result.ImageEndpoint) {
			return s.calculateOpenAIImageCost(ctx, billingModel, apiKey, result, imageMultiplier)
		}
		if resolved := s.resolveOpenAIChannelPricing(ctx, billingModel, apiKey); resolved == nil || resolved.Mode != BillingModeToken {
			return s.calculateOpenAIImageCost(ctx, billingModel, apiKey, result, imageMultiplier)
		}
	}

	// Token path (optional search surcharge is additive — never replaces token cost).
	var tokenCost *CostBreakdown
	var lastErr error
	if len(billingModels) > 0 && billingModel != "" {
		for _, candidate := range billingModels {
			candidate = strings.TrimSpace(candidate)
			if candidate == "" || (candidate != billingModel && s.billingService.forRequest(ctx).exactCatalogUnit(candidate) != nil) {
				continue
			}
			cost, err := s.calculateOpenAIRecordUsageTokenCostForResult(
				ctx,
				result,
				apiKey,
				candidate,
				multiplier,
				pricingAt,
				tokens,
				serviceTier,
				optionalStringValue(result.ReasoningEffort),
				longContextBillingGate,
				modelLongContextExempt,
			)
			if err == nil {
				cost.priceBasis.Model = candidate
				tokenCost = cost
				break
			}
			if isTariffPriceIssue(err) {
				return nil, err
			} // SKU is known: a sibling cannot supply its missing component.
			lastErr = err
		}
	}
	if result != nil && result.ImageCount > 0 {
		applyIndependentImageTokenRate(apiKey, tokenCost, multiplier, imageMultiplier)
	}
	// Search surcharge is additive. Never let a zero/default search cost mask a
	// real token-pricing failure for requests that attempted token billing.
	searchCost := (*CostBreakdown)(nil)
	if result != nil && result.SearchCount > 0 {
		price := groupSearchPricePer1kFromAPIKey(apiKey)
		if price != nil && *price == 0 {
			logger.L().Info("openai_usage.search_price_per_1k_explicit_free",
				zap.Int("search_count", result.SearchCount),
				zap.String("model", billingModel),
				zap.Int64("api_key_id", apiKey.ID),
				zap.Any("group_id", apiKey.GroupID),
			)
		}
		searchCost = s.billingService.CalculateSearchCost(result.SearchCount, price, webSearchMultiplier)
	}

	tokenBillingAttempted := len(billingModels) > 0 && billingModel != ""
	if tokenCost == nil {
		if tokenBillingAttempted {
			if lastErr == nil {
				lastErr = fmt.Errorf("%w: no non-empty billing model candidates", ErrModelPricingUnavailable)
			}
			return nil, fmt.Errorf("calculate OpenAI usage cost failed for billing models %s: %w", strings.Join(billingModels, ","), lastErr)
		}
		// Search-only (no model / pure tool path): allow search billing alone.
		if searchCost != nil {
			return searchCost, nil
		}
		// 空候选按「无价可循」处理并携带 ErrModelPricingUnavailable：上层据此走
		// 零成本+告警落账，而不是丢弃整条 usage 记录。CN 账号的 claude-* 候选被
		// filterCNProviderBillingModelCandidates 全数过滤后即落到这里。
		if lastErr == nil {
			lastErr = fmt.Errorf("%w: openai usage billing model is empty", ErrModelPricingUnavailable)
		}
		return nil, fmt.Errorf("calculate OpenAI usage cost failed for billing models %s: %w", strings.Join(billingModels, ","), lastErr)
	}
	if searchCost == nil || (searchCost.TotalCost == 0 && searchCost.ActualCost == 0) {
		return tokenCost, nil
	}
	// Additive: tokens + search surcharge.
	tokenCost.TotalCost += searchCost.TotalCost
	tokenCost.ActualCost += searchCost.ActualCost
	return tokenCost, nil
}

func isGrokVideoBillingModel(model string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), "grok-imagine-video")
}

func (s *OpenAIGatewayService) openAIBillingModelsForResult(ctx context.Context, apiKey *APIKey, account *Account, result *OpenAIForwardResult, fields ChannelUsageFields) []string {
	billing := s.billingService.forRequest(ctx)
	concreteBillingModel := forwardResultBillingModel(result.Model, result.UpstreamModel)
	if result.BillingModel != "" {
		concreteBillingModel = strings.TrimSpace(result.BillingModel)
	}
	if result.ImageEndpoint && result.BillingModel == "" && strings.TrimSpace(result.UpstreamModel) != "" {
		// The image forwarder leaves the display model on the result. Its
		// selected account's mapped model owns the price unless a commercial
		// card covers the display model or the channel pins another identity.
		if s.resolveOpenAIChannelPricing(ctx, result.Model, apiKey) == nil {
			concreteBillingModel = strings.TrimSpace(result.UpstreamModel)
		}
	}
	if apiKey != nil && apiKey.Group != nil && apiKey.Group.Platform == PlatformComposite &&
		strings.TrimSpace(result.UpstreamModel) != "" &&
		strings.EqualFold(concreteBillingModel, strings.TrimSpace(result.Model)) &&
		!strings.EqualFold(strings.TrimSpace(result.Model), strings.TrimSpace(result.UpstreamModel)) &&
		!billing.usesNativeCurrencyPricing(result.Model) && !billing.HasIdentifiedPositiveTokenPricing(result.Model) {
		concreteBillingModel = strings.TrimSpace(result.UpstreamModel)
	}
	billingModel := concreteBillingModel
	if fields.BillingModelSource == BillingModelSourceChannelMapped && fields.ChannelMappedModel != "" && fields.ChannelMappedModel != fields.OriginalModel {
		billingModel = fields.ChannelMappedModel
	}
	if fields.BillingModelSource == BillingModelSourceRequested && fields.OriginalModel != "" {
		billingModel = fields.OriginalModel
	}
	if model := nativeCurrencyBillingModel(billing, account, billingModel, result.Model, result.UpstreamModel, fields, func(model string) *ResolvedPricing {
		return s.resolveOpenAIChannelPricing(ctx, model, apiKey)
	}); model != "" {
		return []string{model}
	}
	if apiKey != nil && apiKey.Group != nil && apiKey.Group.Platform == PlatformComposite &&
		concreteBillingModel != "" && billingModel != concreteBillingModel &&
		!compositeAliasHasExplicitChannelPrice(s.resolveOpenAIChannelPricing(ctx, billingModel, apiKey), billingModel) {
		billingModel = concreteBillingModel
	}
	billingModel = billing.catalogBillingModel(ctx, s.resolver, apiKey, billingModel, result.UpstreamModel, fields)
	// Some protocol adapters already set BillingModel to the vendor SKU. A new catalog
	// quote must not bypass an existing commercial card on the selected public name.
	if billing.exactCatalogUnit(billingModel) != nil && (fields.BillingModelSource == "" || (fields.BillingModelSource == BillingModelSourceChannelMapped && fields.ChannelMappedModel == fields.OriginalModel)) && result.Model != billingModel && s.resolveOpenAIChannelPricing(ctx, result.Model, apiKey) != nil {
		billingModel = result.Model
	}
	billingModels := usageBillingModelCandidates(
		billingModel,
		concreteBillingModel,
		result.BillingModel,
		fields.ChannelMappedModel,
		fields.OriginalModel,
		result.UpstreamModel,
		result.Model,
	)
	if result.OpenAIWSMode && account != nil {
		// A passthrough route can forward a channel alias while an account
		// mapping supplies an existing non-native pricing alias.
		seen := make(map[string]struct{}, len(billingModels))
		for _, name := range billingModels {
			seen[strings.ToLower(name)] = struct{}{}
		}
		for _, name := range []string{result.UpstreamModel, fields.ChannelMappedModel, fields.OriginalModel} {
			if mapped, ok := account.ResolveMappedModel(name); ok && !billing.usesNativeCurrencyPricing(mapped) {
				billingModels = appendUsageBillingModelCandidate(billingModels, seen, mapped)
			}
		}
	}
	return s.filterCNProviderBillingModelCandidates(ctx, account, apiKey, billingModels)
}

func isGrokVideoUsageResult(result *OpenAIForwardResult, billingModels []string) bool {
	if result == nil || result.VideoCount <= 0 {
		return false
	}
	// VideoCount alone is authoritative for async video completion billing.
	// Prefer model-family match when present; never drop video mode on rename/mapping.
	candidates := append([]string{}, billingModels...)
	candidates = append(candidates, result.BillingModel, result.Model, result.UpstreamModel)
	for _, candidate := range candidates {
		if isGrokVideoBillingModel(candidate) {
			return true
		}
	}
	return true
}

func isUsagePricingUnavailableError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrModelPricingUnavailable) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no pricing available") || strings.Contains(msg, "pricing not found")
}

func (s *OpenAIGatewayService) calculateOpenAIRecordUsageTokenCostForResult(
	ctx context.Context,
	result *OpenAIForwardResult,
	apiKey *APIKey,
	billingModel string,
	multiplier float64,
	pricingAt time.Time,
	tokens UsageTokens,
	serviceTier string,
	reasoningEffort string,
	longContextBillingGate *bool,
	modelLongContextExempt bool,
) (*CostBreakdown, error) {
	imageCount := 0
	imageCountUnmeasured := false
	if result != nil {
		imageCount = result.ImageCount
		imageCountUnmeasured = result.ImageCountUnmeasured
	}
	if result == nil || len(result.TurnUsages) == 0 {
		return s.calculateOpenAIRecordUsageTokenCost(
			ctx,
			apiKey,
			billingModel,
			multiplier,
			pricingAt,
			tokens,
			imageCount,
			imageCountUnmeasured,
			serviceTier,
			reasoningEffort,
			longContextBillingGate,
			modelLongContextExempt,
		)
	}
	capFastToStandard := capOpenAIFastTurnTierToStandardFromContext(ctx)
	var combined CostBreakdown
	for i, turnUsage := range result.TurnUsages {
		turnTokens := turnUsage.billingUsageTokens()
		turnTier := resolveTurnBillingServiceTier(turnUsage, serviceTier, capFastToStandard)
		turnCost, err := s.calculateOpenAIRecordUsageTokenCost(
			ctx,
			apiKey,
			billingModel,
			multiplier,
			pricingAt,
			turnTokens,
			imageCount,
			imageCountUnmeasured,
			turnTier,
			reasoningEffort,
			longContextBillingGate,
			modelLongContextExempt,
		)
		if err != nil {
			return nil, err
		}
		if i == 0 && turnCost.BillingMode != "" && turnCost.BillingMode != string(BillingModeToken) {
			bestTokens, bestTier := maxContextTurnUsageTokensAndTier(result.TurnUsages, tokens, serviceTier, capFastToStandard)
			return s.calculateOpenAIRecordUsageTokenCost(
				ctx,
				apiKey,
				billingModel,
				multiplier,
				pricingAt,
				bestTokens,
				imageCount,
				imageCountUnmeasured,
				bestTier,
				reasoningEffort,
				longContextBillingGate,
				modelLongContextExempt,
			)
		}
		if i == 0 {
			combined.BillingMode = turnCost.BillingMode
		}
		combined.InputCost += turnCost.InputCost
		combined.ImageInputCost += turnCost.ImageInputCost
		combined.OutputCost += turnCost.OutputCost
		combined.ImageOutputCost += turnCost.ImageOutputCost
		combined.CacheCreationCost += turnCost.CacheCreationCost
		combined.CacheReadCost += turnCost.CacheReadCost
		combined.TotalCost += turnCost.TotalCost
		combined.ActualCost += turnCost.ActualCost
		if turnCost.LongContextBillingApplied {
			combined.LongContextBillingApplied = true
		}
	}
	return &combined, nil
}

type capOpenAIFastTurnTierCtxKey struct{}

func withCapOpenAIFastTurnTierToStandard(ctx context.Context) context.Context {
	return context.WithValue(ctx, capOpenAIFastTurnTierCtxKey{}, true)
}

func capOpenAIFastTurnTierToStandardFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(capOpenAIFastTurnTierCtxKey{}).(bool)
	return v
}

func resolveOpenAITurnUsageServiceTiers(account *Account, result *OpenAIForwardResult) (ServiceTierBillingResolution, bool) {
	if result == nil {
		return ServiceTierBillingResolution{}, false
	}
	var lastTurnRes ServiceTierBillingResolution
	hasExplicitTurnTier := false
	for i := range result.TurnUsages {
		tu := &result.TurnUsages[i]
		if tu.HasBillingServiceTier {
			if tu.HasTurnServiceTier || tu.RequestedServiceTier != "" || tu.ObservedServiceTier != "" || tu.BillingServiceTier != "" {
				lastTurnRes = ServiceTierBillingResolution{Billing: tu.BillingServiceTier}
				hasExplicitTurnTier = true
			}
			continue
		}
		if tu.HasTurnServiceTier || tu.RequestedServiceTier != "" || tu.ObservedServiceTier != "" {
			res := ResolveOpenAIServiceTierBilling(account, tu.RequestedServiceTier, tu.ObservedServiceTier)
			tu.BillingServiceTier = res.Billing
			tu.HasBillingServiceTier = true
			if lastTurnRes.Downgraded && !res.Downgraded {
				lastTurnRes = ServiceTierBillingResolution{
					Requested:  lastTurnRes.Requested,
					Observed:   lastTurnRes.Observed,
					Billing:    res.Billing,
					Downgraded: true,
				}
			} else {
				lastTurnRes = res
			}
			hasExplicitTurnTier = true
			continue
		}
		res := ResolveOpenAIServiceTierBilling(account, optionalStringValue(result.ServiceTier), result.UpstreamResponseServiceTier)
		tu.BillingServiceTier = res.Billing
		tu.HasBillingServiceTier = true
	}
	return lastTurnRes, hasExplicitTurnTier
}

func resultBillsOpenAIFastAtStandard(apiKey *APIKey, account *Account, result *OpenAIForwardResult, serviceTier string) bool {
	if result != nil && len(result.TurnUsages) > 0 {
		for _, tu := range result.TurnUsages {
			tier := serviceTier
			if tu.HasBillingServiceTier {
				tier = tu.BillingServiceTier
			}
			if groupBillsOpenAIFastAtStandard(apiKey, account, tier) {
				return true
			}
		}
		return false
	}
	return groupBillsOpenAIFastAtStandard(apiKey, account, serviceTier)
}

func resolveTurnBillingServiceTier(turnUsage OpenAIUsage, defaultTier string, capFastToStandard bool) string {
	tier := defaultTier
	if turnUsage.HasBillingServiceTier {
		tier = turnUsage.BillingServiceTier
	}
	if capFastToStandard {
		switch normalizeBillingServiceTier(tier) {
		case "priority", "fast":
			return ""
		}
	}
	return tier
}

func maxContextTurnUsageTokensAndTier(turnUsages []OpenAIUsage, fallback UsageTokens, defaultTier string, capFastToStandard bool) (UsageTokens, string) {
	best := fallback
	bestTier := defaultTier
	bestContext := -1
	for _, u := range turnUsages {
		t := u.billingUsageTokens()
		ctxTokens := t.InputTokens + t.CacheCreationTokens + t.CacheReadTokens
		if ctxTokens > bestContext {
			bestContext = ctxTokens
			best = t
			bestTier = resolveTurnBillingServiceTier(u, defaultTier, capFastToStandard)
		}
	}
	return best, bestTier
}

func (s *OpenAIGatewayService) calculateOpenAIRecordUsageTokenCost(
	ctx context.Context,
	apiKey *APIKey,
	billingModel string,
	multiplier float64,
	pricingAt time.Time,
	tokens UsageTokens,
	imageCount int,
	imageCountUnmeasured bool,
	serviceTier string,
	reasoningEffort string,
	longContextBillingGate *bool,
	modelLongContextExempt bool,
) (*CostBreakdown, error) {
	input := CostInput{
		Ctx: ctx, Model: billingModel, Tokens: tokens, RequestCount: 1, RateMultiplier: multiplier,
		PricingAt: pricingAt, ServiceTier: serviceTier, LongContextBillingEnabled: longContextBillingGate,
		DisableModelLongContextPricing: modelLongContextExempt,
	}
	if s.resolver != nil && apiKey.Group != nil {
		input.GroupID = &apiKey.Group.ID
		input.Group = apiKey.Group
		input.ReasoningEffort = reasoningEffort
		input.Resolver = s.resolver
		input.Resolved = s.resolver.Resolve(ctx, PricingInput{Model: billingModel, GroupID: input.GroupID, Group: input.Group})
		if imageCount == 0 && !imageCountUnmeasured && tokens.ImageOutputTokens == 0 && input.Resolved.Mode == BillingModeImage {
			return &CostBreakdown{BillingMode: string(BillingModeImage)}, nil
		}
	}
	return s.billingService.CalculateCostUnified(input)
}

func (s *OpenAIGatewayService) calculateOpenAIImageCost(
	ctx context.Context,
	billingModel string,
	apiKey *APIKey,
	result *OpenAIForwardResult,
	multiplier float64,
) (*CostBreakdown, error) {
	sizeTier := NormalizeImageBillingTierOrDefault(result.ImageSize)
	resolved := s.resolveOpenAIChannelPricing(ctx, billingModel, apiKey)
	if resolved != nil && resolved.Source == PricingSourceGroup &&
		(resolved.Mode == BillingModePerRequest || resolved.Mode == BillingModeImage) {
		gid := apiKey.Group.ID
		cost, err := s.billingService.CalculateCostUnified(CostInput{
			Ctx: ctx, Model: billingModel, GroupID: &gid, Group: apiKey.Group,
			RequestCount: result.ImageCount, SizeTier: sizeTier,
			RateMultiplier: multiplier, Resolver: s.resolver, Resolved: resolved,
			ReasoningEffort: optionalStringValue(result.ReasoningEffort),
		})
		if err == nil {
			return cost, nil
		}
		// GC320 F03/F04: a group price card in a unit-priced mode owns the
		// customer price for this request. A missing size tier must fail closed
		// here (the same ResolvedPricing.resolveRequestUnitPrice decision
		// admission uses) instead of falling through to the flat columns or the
		// built-in model defaults, which would charge a price nobody configured.
		if !resolved.usesMediaPricing() {
			return nil, err
		}
	}
	groupConfig := imagePriceConfigFromAPIKey(apiKey)
	if apiKeyHasConfiguredImagePrice(apiKey, sizeTier) {
		return s.billingService.forRequest(ctx).CalculateImageCost(billingModel, sizeTier, result.ImageCount, groupConfig, multiplier), nil
	}
	if refreshed := s.apiKeyWithFreshGroupMediaPricing(ctx, apiKey); refreshed != apiKey {
		apiKey = refreshed
		groupConfig = imagePriceConfigFromAPIKey(apiKey)
		if apiKeyHasConfiguredImagePrice(apiKey, sizeTier) {
			return s.billingService.forRequest(ctx).CalculateImageCost(billingModel, sizeTier, result.ImageCount, groupConfig, multiplier), nil
		}
	}
	if resolved != nil && resolved.Source == PricingSourceChannel &&
		(resolved.Mode == BillingModePerRequest || resolved.Mode == BillingModeImage) {
		gid := apiKey.Group.ID
		cost, err := s.billingService.CalculateCostUnified(CostInput{
			Ctx:             ctx,
			Model:           billingModel,
			GroupID:         &gid,
			Group:           apiKey.Group,
			RequestCount:    result.ImageCount,
			SizeTier:        sizeTier,
			ReasoningEffort: optionalStringValue(result.ReasoningEffort),
			RateMultiplier:  multiplier,
			Resolver:        s.resolver,
			Resolved:        resolved,
		})
		if err == nil {
			return cost, nil
		}
		if !resolved.usesMediaPricing() {
			return nil, err
		}
		logger.LegacyPrintf("service.openai_gateway", "Calculate image channel cost failed: %v", err)
	}

	if issue := s.billingService.NativeCurrencyPricingIssue(ctx, billingModel); issue != nil {
		return nil, nativeCurrencyPricingError(issue)
	}
	return s.billingService.forRequest(ctx).CalculateImageCost(billingModel, sizeTier, result.ImageCount, groupConfig, multiplier), nil
}

func (s *OpenAIGatewayService) calculateOpenAIVideoCost(
	ctx context.Context,
	billingModel string,
	apiKey *APIKey,
	result *OpenAIForwardResult,
	multiplier float64,
) (*CostBreakdown, error) {
	videoCount := result.VideoCount
	if videoCount <= 0 {
		videoCount = 1
	}
	resolution := NormalizeVideoBillingResolutionOrDefault(result.VideoResolution)
	durationSeconds := NormalizeVideoBillingDurationSecondsOrDefault(result.VideoDurationSeconds)
	resolved := s.resolveOpenAIChannelPricing(ctx, billingModel, apiKey)
	// 分组价卡的计费口径必须被尊重：
	//   - video：管理员为每个分辨率配了按秒价，用量 = 次数 × 时长；
	//   - per_request / image：管理员配的是按次价，用量 = 次数，不乘时长。
	// 早期版本只接受 video，导致 per_request 卡被静默跳过、落到下面的
	// CalculateVideoCost（分组 video_model_prices 或代码默认按秒价），
	// 表现为「价卡按次 0.2 却按秒扣费」。
	if resolved != nil && resolved.Source == PricingSourceGroup &&
		(resolved.Mode == BillingModeVideo || resolved.Mode == BillingModePerRequest || resolved.Mode == BillingModeImage) {
		gid := apiKey.Group.ID
		input := CostInput{
			Ctx: ctx, Model: billingModel, GroupID: &gid, Group: apiKey.Group,
			RequestCount: videoCount, SizeTier: resolution,
			RateMultiplier: multiplier, Resolver: s.resolver, Resolved: resolved,
			ReasoningEffort: optionalStringValue(result.ReasoningEffort),
		}
		if resolved.Mode == BillingModeVideo {
			input.UsageUnits = float64(videoCount * durationSeconds)
		}
		cost, err := s.billingService.CalculateCostUnified(input)
		if err == nil {
			return cost, nil
		}
		// A group card in a unit-priced mode owns the tier decision: a missing
		// resolution tier fails closed here instead of falling through to the
		// built-in per-second defaults.
		if !resolved.usesMediaPricing() {
			return nil, err
		}
	}
	groupConfig := videoPriceConfigFromAPIKey(apiKey)
	if apiKeyHasConfiguredVideoPrice(apiKey, billingModel, resolution) {
		return s.billingService.forRequest(ctx).CalculateVideoCost(billingModel, resolution, videoCount, durationSeconds, groupConfig, multiplier), nil
	}
	if refreshed := s.apiKeyWithFreshGroupMediaPricing(ctx, apiKey); refreshed != apiKey {
		apiKey = refreshed
		groupConfig = videoPriceConfigFromAPIKey(apiKey)
		if apiKeyHasConfiguredVideoPrice(apiKey, billingModel, resolution) {
			return s.billingService.forRequest(ctx).CalculateVideoCost(billingModel, resolution, videoCount, durationSeconds, groupConfig, multiplier), nil
		}
	}
	if resolved != nil && resolved.Source == PricingSourceChannel &&
		(resolved.Mode == BillingModePerRequest || resolved.Mode == BillingModeImage || resolved.Mode == BillingModeVideo) {
		// 渠道 per_request/image 定价保持"按请求次数"口径（价格由管理员按次配置），不乘视频时长。
		gid := apiKey.Group.ID
		units := float64(videoCount)
		if resolved.Mode == BillingModeVideo {
			units = float64(videoCount * durationSeconds)
		}
		cost, err := s.billingService.CalculateCostUnified(CostInput{
			Ctx:             ctx,
			Model:           billingModel,
			GroupID:         &gid,
			Group:           apiKey.Group,
			RequestCount:    videoCount,
			UsageUnits:      units,
			SizeTier:        resolution,
			ReasoningEffort: optionalStringValue(result.ReasoningEffort),
			RateMultiplier:  multiplier,
			Resolver:        s.resolver,
			Resolved:        resolved,
		})
		if err == nil {
			cost.BillingMode = string(BillingModeVideo)
			return cost, nil
		}
		if !resolved.usesMediaPricing() {
			return nil, err
		}
		logger.LegacyPrintf("service.openai_gateway", "Calculate video channel cost failed: %v", err)
	}

	if issue := s.billingService.NativeCurrencyPricingIssue(ctx, billingModel); issue != nil {
		return nil, nativeCurrencyPricingError(issue)
	}
	return s.billingService.forRequest(ctx).CalculateVideoCost(billingModel, resolution, videoCount, durationSeconds, groupConfig, multiplier), nil
}

func (s *OpenAIGatewayService) apiKeyWithFreshGroupMediaPricing(ctx context.Context, apiKey *APIKey) *APIKey {
	if apiKey == nil || apiKey.GroupID == nil || *apiKey.GroupID <= 0 {
		return apiKey
	}
	if !groupMediaPricingLooksIncomplete(apiKey.Group) {
		return apiKey
	}
	if s == nil || s.channelService == nil || s.channelService.groupRepo == nil {
		return apiKey
	}
	group, err := s.channelService.groupRepo.GetByIDLite(ctx, *apiKey.GroupID)
	if err != nil || group == nil {
		return apiKey
	}
	clone := *apiKey
	clone.Group = group
	return &clone
}

// groupMediaPricingLooksIncomplete 判断分组对象是否可能缺失媒体/搜索/语音计费字段
// （例如由不含这些字段的旧快照或手工构造的上下文对象生成）。image/video 独立倍率在
// 数据库中的默认值均为 1.0；正常加载的分组不可能两个倍率同时为 0 且未开启独立倍率、
// 全部媒体/搜索/语音价为 nil——只有这种情况才回源查库，避免对未配置覆盖价的分组每条
// 用量都多打一次 DB 查询。
//
// 注意：apiKeyAuthSnapshotVersion 升级会强制刷新存量快照；本函数是热路径上的二次兜底，
// 不能仅凭 legacy video_price_* 判定完整而跳过 VideoModelPrices/search/audio 的回源。
func groupMediaPricingLooksIncomplete(group *Group) bool {
	if group == nil {
		return true
	}
	if group.ImageRateIndependent || group.VideoRateIndependent {
		return false
	}
	if group.ImageRateMultiplier != 0 || group.VideoRateMultiplier != 0 {
		return false
	}
	// Any first-class pricing field present means the projection is not a blank shell.
	if len(group.VideoModelPrices) > 0 {
		return false
	}
	if len(group.ModelPricing) > 0 || group.LongContextPricingEnabled {
		return false
	}
	if group.SearchPricePer1k != nil ||
		group.AudioRealtimePricePerMin != nil ||
		group.AudioTTSPricePerMillionChars != nil ||
		group.AudioSTTPricePerHour != nil ||
		group.WebSearchPricePerCall != nil {
		return false
	}
	return group.ImagePrice1K == nil && group.ImagePrice2K == nil && group.ImagePrice4K == nil && group.ImagePrice8K == nil &&
		group.VideoPrice480P == nil && group.VideoPrice720P == nil && group.VideoPrice1080P == nil
}

// filterCNProviderBillingModelCandidates 过滤 CN/类 CN 平台（kimi/zhipu/deepseek/
// opencode_go/ollama_cloud）账号的计费候选模型名：claude-* 候选仅在运营者显式
// 配置了分组/渠道定价时保留。
//
// 背景：候选链的兜底候选含客户端请求的原始模型名。CN 上游的 Anthropic 兼容端点
// 接受 claude-* 模型名但从不真正服务 Claude 模型；若放行，目录里的 Claude 价卡
// 与 getFallbackPricing 的 "claude"→Sonnet 统一兜底会把 CN 流量按 Claude 原价
// （数倍～数十倍）静默误计，且 usage 日志显示的正是 claude-* 名，无从察觉。
// ollama_cloud 同理：它服务的是自家托管模型（qwen3.5/gpt-oss/nemotron 等），
// 请求里的 claude-* 名不会真的被 Claude 服务，放行即按 Anthropic 价误计。
// 候选全部落空时走既有的零成本+告警路径（openai_usage.pricing_missing_record_
// zero_cost；ollama_cloud 已由 B2-④ 收窄为显式拒绝），与定价层「未知型号不回退
// 以避免误计价」的既有设计意图一致；运营者的修复手段是配置账号级 model_mapping
// （映射到已定价的 CN/ollama 模型）或分组/渠道显式定价。
func (s *OpenAIGatewayService) filterCNProviderBillingModelCandidates(ctx context.Context, account *Account, apiKey *APIKey, candidates []string) []string {
	if !accountServesHostedModels(account) {
		return candidates
	}
	return dropUnpricedClaudeBillingCandidates(candidates, func(model string) bool {
		return hasExplicitChannelOrGroupRate(s.resolveOpenAIChannelPricing(ctx, model, apiKey))
	})
}

// accountServesHostedModels 报告账号上游是否只服务自家托管模型（CN 供应商 /
// OpenCode Go / Ollama Cloud）：请求里的 claude-* 等名字只是入站别名，计费须按
// 实际转发的模型，不能按请求名。
func accountServesHostedModels(account *Account) bool {
	return account != nil && (account.IsCNProvider() || account.IsOpenCodeGo() || account.IsOllamaCloud() || account.Platform == PlatformQwen)
}

// dropUnpricedClaudeBillingCandidates 剔除未显式配置分组/渠道定价的 claude-* 候选。
func dropUnpricedClaudeBillingCandidates(candidates []string, channelPriced func(model string) bool) []string {
	out := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		trimmed := strings.TrimSpace(candidate)
		if trimmed == "" {
			continue
		}
		if strings.Contains(strings.ToLower(trimmed), "claude") && !channelPriced(trimmed) {
			continue
		}
		out = append(out, candidate)
	}
	return out
}

func (s *OpenAIGatewayService) resolveOpenAIChannelPricing(ctx context.Context, billingModel string, apiKey *APIKey) *ResolvedPricing {
	if s.resolver == nil || apiKey == nil || apiKey.Group == nil {
		return nil
	}
	gid := apiKey.Group.ID
	resolved := s.resolver.Resolve(ctx, PricingInput{Model: billingModel, GroupID: &gid, Group: apiKey.Group})
	if resolved.Source == PricingSourceGroup || resolved.Source == PricingSourceChannel {
		return resolved
	}
	return nil
}

// ParseCodexRateLimitHeaders extracts Codex usage limits from response headers.
// Exported for use in ratelimit_service when handling OpenAI 429 responses.
func ParseCodexRateLimitHeaders(headers http.Header) *OpenAICodexUsageSnapshot {
	snapshot := &OpenAICodexUsageSnapshot{}
	hasData := false

	// Helper to parse float64 from header
	parseFloat := func(key string) *float64 {
		if v := headers.Get(key); v != "" {
			if f, err := strconv.ParseFloat(v, 64); err == nil {
				return &f
			}
		}
		return nil
	}

	// Helper to parse int from header
	parseInt := func(key string) *int {
		if v := headers.Get(key); v != "" {
			if i, err := strconv.Atoi(v); err == nil {
				return &i
			}
		}
		return nil
	}

	// Primary (weekly) limits
	if v := parseFloat("x-codex-primary-used-percent"); v != nil {
		snapshot.PrimaryUsedPercent = v
		hasData = true
	}
	if v := parseInt("x-codex-primary-reset-after-seconds"); v != nil {
		snapshot.PrimaryResetAfterSeconds = v
		hasData = true
	}
	if v := parseInt("x-codex-primary-window-minutes"); v != nil {
		snapshot.PrimaryWindowMinutes = v
		hasData = true
	}

	// Secondary (5h) limits
	if v := parseFloat("x-codex-secondary-used-percent"); v != nil {
		snapshot.SecondaryUsedPercent = v
		hasData = true
	}
	if v := parseInt("x-codex-secondary-reset-after-seconds"); v != nil {
		snapshot.SecondaryResetAfterSeconds = v
		hasData = true
	}
	if v := parseInt("x-codex-secondary-window-minutes"); v != nil {
		snapshot.SecondaryWindowMinutes = v
		hasData = true
	}

	// Overflow ratio
	if v := parseFloat("x-codex-primary-over-secondary-limit-percent"); v != nil {
		snapshot.PrimaryOverSecondaryPercent = v
		hasData = true
	}

	if !hasData {
		return nil
	}

	snapshot.UpdatedAt = time.Now().Format(time.RFC3339)
	return snapshot
}

func codexSnapshotBaseTime(snapshot *OpenAICodexUsageSnapshot, fallback time.Time) time.Time {
	if snapshot == nil {
		return fallback
	}
	if snapshot.UpdatedAt == "" {
		return fallback
	}
	base, err := time.Parse(time.RFC3339, snapshot.UpdatedAt)
	if err != nil {
		return fallback
	}
	return base
}

func codexResetAtRFC3339(base time.Time, resetAfterSeconds *int) *string {
	if resetAfterSeconds == nil {
		return nil
	}
	sec := *resetAfterSeconds
	if sec < 0 {
		sec = 0
	}
	resetAt := base.Add(time.Duration(sec) * time.Second).Format(time.RFC3339)
	return &resetAt
}

func buildCodexUsageExtraUpdates(snapshot *OpenAICodexUsageSnapshot, fallbackNow time.Time) map[string]any {
	if snapshot == nil {
		return nil
	}

	baseTime := codexSnapshotBaseTime(snapshot, fallbackNow)
	updates := make(map[string]any)

	// 保存原始 primary/secondary 字段，便于排查问题
	if snapshot.PrimaryUsedPercent != nil {
		updates["codex_primary_used_percent"] = *snapshot.PrimaryUsedPercent
	}
	if snapshot.PrimaryResetAfterSeconds != nil {
		updates["codex_primary_reset_after_seconds"] = *snapshot.PrimaryResetAfterSeconds
	}
	if snapshot.PrimaryWindowMinutes != nil {
		updates["codex_primary_window_minutes"] = *snapshot.PrimaryWindowMinutes
	}
	if snapshot.SecondaryUsedPercent != nil {
		updates["codex_secondary_used_percent"] = *snapshot.SecondaryUsedPercent
	}
	if snapshot.SecondaryResetAfterSeconds != nil {
		updates["codex_secondary_reset_after_seconds"] = *snapshot.SecondaryResetAfterSeconds
	}
	if snapshot.SecondaryWindowMinutes != nil {
		updates["codex_secondary_window_minutes"] = *snapshot.SecondaryWindowMinutes
	}
	if snapshot.PrimaryOverSecondaryPercent != nil {
		updates["codex_primary_over_secondary_percent"] = *snapshot.PrimaryOverSecondaryPercent
	}
	updates["codex_usage_updated_at"] = baseTime.Format(time.RFC3339)

	// 归一化到 5h/7d 规范字段
	if normalized := snapshot.Normalize(); normalized != nil {
		if normalized.Used5hPercent != nil {
			updates["codex_5h_used_percent"] = *normalized.Used5hPercent
		}
		if normalized.Reset5hSeconds != nil {
			updates["codex_5h_reset_after_seconds"] = *normalized.Reset5hSeconds
		}
		if normalized.Window5hMinutes != nil {
			updates["codex_5h_window_minutes"] = *normalized.Window5hMinutes
		}
		if normalized.Used7dPercent != nil {
			updates["codex_7d_used_percent"] = *normalized.Used7dPercent
		}
		if normalized.Reset7dSeconds != nil {
			updates["codex_7d_reset_after_seconds"] = *normalized.Reset7dSeconds
		}
		if normalized.Window7dMinutes != nil {
			updates["codex_7d_window_minutes"] = *normalized.Window7dMinutes
		}
		if reset5hAt := codexResetAtRFC3339(baseTime, normalized.Reset5hSeconds); reset5hAt != nil {
			updates["codex_5h_reset_at"] = *reset5hAt
		}
		if reset7dAt := codexResetAtRFC3339(baseTime, normalized.Reset7dSeconds); reset7dAt != nil {
			updates["codex_7d_reset_at"] = *reset7dAt
		}
	}

	return updates
}

// updateCodexUsageSnapshot saves the Codex usage snapshot to account's Extra field
// updateCodexUsageSnapshot 把 /responses 的 x-codex-* 全局头快照写入账号 codex_* Extra。
// ⚠️ 调用方必须排除 spark 影子账号(account.IsShadow()):影子的 codex_* 仅由 QueryUsage
// (/wham/usage bengalfox 道)更新,不能被全局头口径污染(外审第7轮 P1)。本函数仅持 accountID,
// 无法在此自检影子,故守卫前置到各调用点。
func (s *OpenAIGatewayService) updateCodexUsageSnapshot(ctx context.Context, accountID int64, snapshot *OpenAICodexUsageSnapshot) {
	if snapshot == nil {
		return
	}
	if s == nil || s.accountRepo == nil {
		return
	}

	now := time.Now()
	updates := buildCodexUsageExtraUpdates(snapshot, now)
	if len(updates) == 0 {
		return
	}
	if !s.getCodexSnapshotThrottle().Allow(accountID, now) {
		return
	}

	go func() {
		updateCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.accountRepo.UpdateExtra(updateCtx, accountID, updates); err == nil {
			notifyOpenAIAutoReset(accountID)
		}
	}()
}

func (s *OpenAIGatewayService) UpdateCodexUsageSnapshotFromHeaders(ctx context.Context, accountID int64, headers http.Header) {
	if accountID <= 0 || headers == nil {
		return
	}
	if snapshot := ParseCodexRateLimitHeaders(headers); snapshot != nil {
		s.updateCodexUsageSnapshot(ctx, accountID, snapshot)
	}
}

func cloneImageSizeBreakdown(input map[string]int) map[string]int {
	if len(input) == 0 {
		return nil
	}
	output := make(map[string]int, len(input))
	for key, value := range input {
		output[key] = value
	}
	return output
}

// usageIncompleteWithoutAnyUsage 判断这条收尾是否「上游已计费但本站一个 token 都
// 没读到」：无 token、无生图/视频/搜索/语音等按次或按媒体计费的用量，且最终计费
// 模式仍是 token 口径。此类收尾必须显式标记 usage_incomplete，让对账能把它与正常
// 零用量请求区分开；token 列保持真实零值，不做估算也不伪造。
//
// 按次 / 图片 / 视频 / per_second 等模式不参与：那些请求本来就以「次数/媒体单位」
// 而非 token 计量，标成 incomplete 会把正常计费行误判成待回填行。
func usageIncompleteWithoutAnyUsage(result *OpenAIForwardResult, isVideoUsage bool, resolvedBillingMode *string) bool {
	if result == nil || isVideoUsage {
		return false
	}
	if result.Usage.hasBillableTokens() {
		return false
	}
	if result.ImageCount > 0 || result.SearchCount > 0 || result.WebSearchCalls > 0 || result.AudioUsage != nil {
		return false
	}
	if resolvedBillingMode != nil {
		switch BillingMode(strings.TrimSpace(*resolvedBillingMode)) {
		case "", BillingModeToken:
			// token 口径才可能有「本该有 token 但一个都没读到」的缺口。
		default:
			return false
		}
	}
	return true
}

// usageIncompleteWithMissingInput 判断这条收尾是否「输出读到了、输入一个都没读到」：
// output > 0 而 input == 0。输入 token 只在上游的 terminal usage 帧（流式）或整包
// 响应体的 usage.prompt_tokens（非流式）里出现；流在 terminal 帧前被切断、或响应体
// 只带回了部分 usage 字段时，输出可以从增量累计，输入永远拿不到，落库就是 0 输入
// 的非零输出行。这类行同样标记 usage_incomplete 供对账按 upstream_request_id 回填，
// token 列仍保持真实值，不估算。
func usageIncompleteWithMissingInput(result *OpenAIForwardResult, isVideoUsage bool, resolvedBillingMode *string) bool {
	if result == nil || isVideoUsage {
		return false
	}
	if result.Usage.InputTokens > 0 || result.Usage.OutputTokens <= 0 {
		return false
	}
	if result.ImageCount > 0 || result.SearchCount > 0 || result.WebSearchCalls > 0 || result.AudioUsage != nil {
		return false
	}
	if resolvedBillingMode != nil {
		switch BillingMode(strings.TrimSpace(*resolvedBillingMode)) {
		case "", BillingModeToken:
		default:
			return false
		}
	}
	return true
}
