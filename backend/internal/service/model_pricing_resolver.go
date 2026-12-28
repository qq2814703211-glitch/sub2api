package service

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"strings"
)

// PricingSource 定价来源标识
const (
	PricingSourceGroup    = "group"
	PricingSourceChannel  = "channel"
	PricingSourceLiteLLM  = "litellm"
	PricingSourceFallback = "fallback"
)

// ResolvedPricing 统一定价解析结果
type ResolvedPricing struct {
	// Mode 计费模式
	Mode BillingMode

	// Token 模式：基础定价（来自 LiteLLM 或 fallback）
	BasePricing *ModelPricing

	// Token 模式：区间定价列表（如有，覆盖 BasePricing 中的对应字段）
	Intervals []PricingInterval

	// 按次/图片模式：分层定价
	RequestTiers []PricingInterval

	// 按次/图片模式：默认价格（未命中层级时使用）
	DefaultPerRequestPrice float64

	// 按次/图片模式：卡上是否显式写了 PerRequestPrice（含显式 0 免费）。
	// 与 DefaultPerRequestPrice 分开放，用来区分「显式 0 免费」与「卡上没有默认价」。
	defaultPerRequestPriceSet bool

	// 来源标识
	Source string // "channel", "litellm", "fallback"

	// 是否支持缓存细分
	SupportsCacheBreakdown bool

	// 渠道定价原始配置（用于区间模式下获取 ImageOutputPrice）
	channelPricing *ChannelModelPricing

	longContextPricingEnabled bool
	catalogUnitPrice          *float64
	catalogUnitIdentity       catalogRowIdentity
	nativeCurrencyIssue       *TariffPriceIssue
}

// ModelPricingResolver 统一模型定价解析器。
// 解析链：Group → Channel → LiteLLM → Fallback。
type ModelPricingResolver struct {
	channelService *ChannelService
	billingService *BillingService
}

// NewModelPricingResolver 创建定价解析器实例
func NewModelPricingResolver(channelService *ChannelService, billingService *BillingService) *ModelPricingResolver {
	return &ModelPricingResolver{
		channelService: channelService,
		billingService: billingService,
	}
}

// PricingInput 定价解析输入
type PricingInput struct {
	Model   string
	GroupID *int64 // nil 表示不检查渠道
	Group   *Group
}

// Resolve 解析模型定价。
// 1. 获取基础定价（LiteLLM → Fallback）
// 2. 如果指定了 GroupID，查找渠道定价并覆盖
func (r *ModelPricingResolver) Resolve(ctx context.Context, input PricingInput) *ResolvedPricing {
	if RequestCatalogFromContext(ctx) != nil {
		r = &ModelPricingResolver{channelService: r.channelService.forRequestPricing(ctx), billingService: r.billingService.forRequest(ctx)}
	}
	longContextPricingEnabled := input.Group == nil || input.Group.LongContextPricingEnabled
	if groupPricing := matchGroupModelPricing(input.Group, input.Model); groupPricing != nil {
		// Group token cards only override the first-tier / flat rates.
		// Long-context ladders come from official presets, gated by the checkbox.
		if groupPricing.BillingMode == "" || groupPricing.BillingMode == BillingModeToken {
			stripped := groupPricing.Clone()
			stripped.Intervals = nil
			groupPricing = &stripped
		}
		resolved := r.resolveConfiguredPricing(groupPricing, input.Model, PricingSourceGroup)
		resolved.longContextPricingEnabled = longContextPricingEnabled
		return resolved
	}

	var chPricing *ChannelModelPricing
	if input.GroupID != nil && r.channelService != nil {
		chPricing = r.lookupChannelPricingNormalized(ctx, *input.GroupID, input.Model)
		if chPricing != nil {
			mode := chPricing.BillingMode
			if mode == "" {
				mode = BillingModeToken
			}
			if chPricing.MediaPricing != nil || mode == BillingModePerRequest || mode == BillingModeImage || mode == BillingModeVideo {
				resolved := &ResolvedPricing{
					Mode:           mode,
					Source:         PricingSourceChannel,
					channelPricing: chPricing,
				}
				resolved.longContextPricingEnabled = longContextPricingEnabled
				r.applyRequestTierOverrides(chPricing, resolved)
				return resolved
			}
		}
	}

	if chPricing == nil {
		if unit := r.billingService.exactCatalogUnit(input.Model); unit != nil {
			return unit
		}
	}

	// 1. 获取基础定价
	basePricing, source, issue := r.resolveBasePricing(input.Model)

	resolved := &ResolvedPricing{
		Mode:                   BillingModeToken,
		BasePricing:            basePricing,
		Source:                 source,
		SupportsCacheBreakdown: basePricing != nil && basePricing.SupportsCacheBreakdown,
		nativeCurrencyIssue:    issue,
	}
	resolved.longContextPricingEnabled = longContextPricingEnabled

	// 2. 如果有 GroupID，尝试渠道覆盖
	if chPricing != nil {
		resolved.Source = PricingSourceChannel
		resolved.channelPricing = chPricing
		r.applyTokenOverrides(chPricing, resolved)
	} else if input.GroupID != nil && r.channelService != nil {
		r.applyChannelOverrides(ctx, *input.GroupID, input.Model, resolved)
	}

	return resolved
}

func (r *ModelPricingResolver) resolveConfiguredPricing(config *ChannelModelPricing, model, source string) *ResolvedPricing {
	mode := config.BillingMode
	if mode == "" {
		mode = BillingModeToken
	}
	resolved := &ResolvedPricing{Mode: mode, Source: source, channelPricing: config}
	if config.MediaPricing != nil {
		return resolved
	}
	if mode == BillingModePerRequest || mode == BillingModeImage || mode == BillingModeVideo {
		r.applyRequestTierOverrides(config, resolved)
		return resolved
	}
	resolved.BasePricing, _, resolved.nativeCurrencyIssue = r.resolveBasePricing(model)
	resolved.SupportsCacheBreakdown = resolved.BasePricing != nil && resolved.BasePricing.SupportsCacheBreakdown
	r.applyTokenOverrides(config, resolved)
	return resolved
}

// normalizePricingModelNameForLookup 返回模型名的第二级查价备选：剥掉最后一个
// ":tag" 后缀（如 "deepseek-v4-flash:0731" → "deepseek-v4-flash"）。ok=false 表示
// 没有可用备选（不含 ":"、":" 在首/末位或剥后为空）。
//
// 只作字面名 miss 后的第二级 fallback，调用方必须先完成字面查找；严禁把本函数
// 接入 normalizeChannelPricingModelName 之类的 cache key 归一化——bedrock 的
// canonical key（如 us.anthropic.claude-sonnet-4-5-20250929-v1:0）本身含 ":0"，
// 字面名与剥 tag 名塌缩成同一 cache key 会静默互覆渠道定价。
func normalizePricingModelNameForLookup(model string) (string, bool) {
	trimmed := strings.TrimSpace(model)
	idx := strings.LastIndex(trimmed, ":")
	if idx <= 0 || idx == len(trimmed)-1 {
		return "", false
	}
	return trimmed[:idx], true
}

func matchGroupModelPricing(group *Group, model string) *ChannelModelPricing {
	if group == nil {
		return nil
	}
	if cp := matchGroupModelPricingOnce(group, model); cp != nil {
		return cp
	}
	// 字面名（含 ":tag"）未命中时按剥 tag 名再跑一轮。通配 "prefix*" 本就能
	// 前缀命中带 tag 名，仅 exact 需要补；字面优先，配置名本身带 tag（如
	// bedrock 的 "-v1:0"）时字面即命中，不会走到这里。
	if stripped, ok := normalizePricingModelNameForLookup(model); ok {
		return matchGroupModelPricingOnce(group, stripped)
	}
	return nil
}

func matchGroupModelPricingOnce(group *Group, model string) *ChannelModelPricing {
	model = normalizeChannelPricingModelName(model)
	var wildcard *ChannelModelPricing
	for i := range group.ModelPricing {
		entry := &group.ModelPricing[i]
		for _, pattern := range entry.Models {
			normalized := normalizeChannelPricingModelName(pattern)
			if normalized == model {
				cp := entry.Clone()
				return &cp
			}
			if strings.HasSuffix(normalized, "*") && strings.HasPrefix(model, strings.TrimSuffix(normalized, "*")) && wildcard == nil {
				cp := entry.Clone()
				wildcard = &cp
			}
		}
	}
	return wildcard
}

// resolveBasePricing 从 LiteLLM 或 Fallback 获取基础定价
func (r *ModelPricingResolver) resolveBasePricing(model string) (*ModelPricing, string, *TariffPriceIssue) {
	pricing, err := r.billingService.GetModelPricing(model)
	if err != nil {
		var issue *TariffPriceIssue
		if errors.As(err, &issue) {
			return nil, PricingSourceFallback, issue
		}
		slog.Debug("failed to get model pricing from LiteLLM, using fallback",
			"model", model, "error", err)
		return nil, PricingSourceFallback, nil
	}
	return pricing, PricingSourceLiteLLM, nil
}

// lookupChannelPricingNormalized 查找渠道定价：先用字面模型名做精确/通配匹配，
// 未命中时用与官方兜底价一致的归一化模型名再查一次。
//
// 官方兜底价对 OpenAI/Codex 族会把 gpt-5.6-luna-high 这类变体名归一化到基名
// （billing_service.go 的 normalizeKnownOpenAICodexModel 分支），而渠道定价此前
// 只认字面名。两者不对称导致：管理员只配基名、请求模型带 effort 后缀时，渠道定价
// 未命中而官方兜底命中，计费候选循环首个成功即返回，渠道定价永远轮不到（issue #5256）。
//
// 字面名优先，保证管理员对具体变体的显式配价不被基名覆盖；非 OpenAI 模型
// normalizeKnownOpenAICodexModel 返回空串，此处天然 no-op。
//
// 重试顺序钉死为：字面 → Codex 归一 → 剥 ":tag"。Codex 归一是官方兜底价已
// 承认的变体名形状，优先级高于剥 tag；剥 tag 只作最后一级（ollama 的
// /v1/models 返回名可带 tag，如 deepseek-v4-flash:0731）。字面命中时绝不剥：
// bedrock canonical key（us.anthropic.…-v1:0）本身含 ":0"，字面第一步即返回。
func (r *ModelPricingResolver) lookupChannelPricingNormalized(ctx context.Context, groupID int64, model string) *ChannelModelPricing {
	if r.channelService == nil {
		return nil
	}
	if pricing := r.channelService.GetChannelModelPricing(ctx, groupID, model); pricing != nil {
		return pricing
	}
	// 第二级：OpenAI/Codex 归一重试（issue #5256，行为不变）。
	normalized := normalizeKnownOpenAICodexModel(model)
	if normalized != "" && !strings.EqualFold(normalized, strings.TrimSpace(model)) {
		if pricing := r.channelService.GetChannelModelPricing(ctx, groupID, normalized); pricing != nil {
			return pricing
		}
	}
	// 第三级：剥 ":tag" 重试（剥后名必与字面名不同，无需再去重）。
	if stripped, ok := normalizePricingModelNameForLookup(model); ok {
		return r.channelService.GetChannelModelPricing(ctx, groupID, stripped)
	}
	return nil
}

// applyChannelOverrides 应用渠道定价覆盖
func (r *ModelPricingResolver) applyChannelOverrides(ctx context.Context, groupID int64, model string, resolved *ResolvedPricing) {
	chPricing := r.lookupChannelPricingNormalized(ctx, groupID, model)
	if chPricing == nil {
		return
	}

	resolved.Source = PricingSourceChannel
	resolved.channelPricing = chPricing
	resolved.Mode = chPricing.BillingMode
	if resolved.Mode == "" {
		resolved.Mode = BillingModeToken
	}

	switch resolved.Mode {
	case BillingModeToken:
		r.applyTokenOverrides(chPricing, resolved)
	case BillingModePerRequest, BillingModeImage, BillingModeVideo:
		r.applyRequestTierOverrides(chPricing, resolved)
	}
}

func channelModelPricingHasTopLevelTokenRate(chPricing *ChannelModelPricing) bool {
	if chPricing == nil {
		return false
	}
	return chPricing.InputPrice != nil ||
		chPricing.OutputPrice != nil ||
		chPricing.CacheWritePrice != nil ||
		chPricing.CacheWrite1hPrice != nil ||
		chPricing.CacheWrite12hPrice != nil ||
		chPricing.CacheReadPrice != nil ||
		chPricing.ImageInputPrice != nil ||
		chPricing.ImageOutputPrice != nil
}

func intervalHasConcreteTokenRate(iv *PricingInterval) bool {
	if iv == nil {
		return false
	}
	return iv.InputPrice != nil ||
		iv.OutputPrice != nil ||
		iv.CacheWritePrice != nil ||
		iv.CacheWrite1hPrice != nil ||
		iv.CacheWrite12hPrice != nil ||
		iv.CacheReadPrice != nil
}

// applyTokenOverrides 应用 token 模式的渠道覆盖
func (r *ModelPricingResolver) applyTokenOverrides(chPricing *ChannelModelPricing, resolved *ResolvedPricing) {
	if chPricing.CacheWrite1hPrice != nil {
		resolved.SupportsCacheBreakdown = true
	}
	for i := range chPricing.Intervals {
		if chPricing.Intervals[i].CacheWrite1hPrice != nil {
			resolved.SupportsCacheBreakdown = true
			break
		}
	}
	resolved.Intervals = filterValidIntervals(chPricing.Intervals)

	if resolved.BasePricing == nil {
		// 基础目录无价且渠道/分组卡片未显式填写任何顶层单价（例如仅配置 "*" 峰谷或推理倍率）时，
		// 保持 BasePricing 为 nil，避免把未定价模型伪装成 $0 已定价条目绕过预检与缺价告警。
		if !channelModelPricingHasTopLevelTokenRate(chPricing) {
			return
		}
		resolved.BasePricing = &ModelPricing{}
	} else {
		// 防止修改 fallbackPrices 中的共享指针
		cloned := *resolved.BasePricing
		resolved.BasePricing = &cloned
	}

	applyChannelTokenPriceOverrides(resolved.BasePricing, chPricing)
	if resolved.SupportsCacheBreakdown {
		resolved.BasePricing.SupportsCacheBreakdown = true
	}
	resolved.BasePricing.FastMultiplier = chPricing.FastMultiplier
	resolved.BasePricing.FlexMultiplier = chPricing.FlexMultiplier
	resolved.BasePricing.UltrafastMultiplierOverride = chPricing.UltrafastMultiplier
	resolved.BasePricing.ReasoningEffortMultipliers = maps.Clone(chPricing.ReasoningEffortMultipliers)
	applyChannelImagePriceOverrides(chPricing, resolved.BasePricing)
}

// applyChannelImagePriceOverrides 应用渠道图片输入/输出价，规则与其他 token 字段一致：
//   - 渠道填写了（含 0）：覆盖目录价。图片输出价同时标记 ImageOutputPriceExplicit，
//     显式 0 表示图片输出免费，computeTokenBreakdown 不再回退文本输出价。
//   - 渠道留空（nil）：沿用目录价（LiteLLM 价格表或内置兜底价）。目录也没有图片价时，
//     computeTokenBreakdown 分别回退文本输入/输出价。
//
// 此前留空会被归零，图片输出还被标成显式 0：只建了空价卡的图片模型，图片输出
// 一律按 0 计费，图片输入按文本价计费。
func applyChannelImagePriceOverrides(chPricing *ChannelModelPricing, pricing *ModelPricing) {
	if chPricing == nil || pricing == nil {
		return
	}
	if chPricing.ImageOutputPrice != nil {
		pricing.commercialRates |= commercialImageOutput
		pricing.ImageOutputPricePerToken = *chPricing.ImageOutputPrice
		pricing.ImageOutputPriceExplicit = true
	}
	if chPricing.ImageInputPrice != nil {
		pricing.commercialRates |= commercialImageInput
		pricing.ImageInputPricePerToken = *chPricing.ImageInputPrice
	}
}

// applyRequestTierOverrides 应用按次/图片模式的渠道覆盖
func (r *ModelPricingResolver) applyRequestTierOverrides(chPricing *ChannelModelPricing, resolved *ResolvedPricing) {
	resolved.RequestTiers = filterValidIntervals(chPricing.Intervals)
	if chPricing.PerRequestPrice != nil {
		resolved.DefaultPerRequestPrice = *chPricing.PerRequestPrice
		resolved.defaultPerRequestPriceSet = true
	}
}

// filterValidIntervals 过滤掉所有价格字段都为空的无效 interval。
// 前端可能创建了只有 min/max 但无价格的空 interval。
func filterValidIntervals(intervals []PricingInterval) []PricingInterval {
	var valid []PricingInterval
	for _, iv := range intervals {
		if iv.InputPrice != nil || iv.OutputPrice != nil ||
			iv.CacheWritePrice != nil || iv.CacheWrite1hPrice != nil || iv.CacheWrite12hPrice != nil || iv.CacheReadPrice != nil ||
			iv.PerRequestPrice != nil || iv.InputMultiplier != nil ||
			iv.OutputMultiplier != nil || iv.CacheWriteMultiplier != nil ||
			iv.CacheReadMultiplier != nil {
			valid = append(valid, iv)
		}
	}
	return valid
}

// GetIntervalPricing 根据 context token 数获取区间定价。
// 如果有区间列表，找到匹配区间并构造 ModelPricing；否则直接返回 BasePricing。
func (r *ModelPricingResolver) GetIntervalPricing(resolved *ResolvedPricing, totalContextTokens int) *ModelPricing {
	if len(resolved.Intervals) == 0 {
		return resolved.BasePricing
	}

	iv := FindMatchingInterval(resolved.Intervals, totalContextTokens)
	if iv == nil {
		return resolved.BasePricing
	}
	if resolved.BasePricing == nil && !intervalHasConcreteTokenRate(iv) {
		return nil
	}

	pricing := intervalToModelPricing(iv, resolved.BasePricing, resolved.channelPricing)
	if resolved.BasePricing == nil && resolved.channelPricing != nil {
		pricing.FastMultiplier = resolved.channelPricing.FastMultiplier
		pricing.FlexMultiplier = resolved.channelPricing.FlexMultiplier
		pricing.UltrafastMultiplierOverride = resolved.channelPricing.UltrafastMultiplier
		pricing.ReasoningEffortMultipliers = maps.Clone(resolved.channelPricing.ReasoningEffortMultipliers)
	}
	// BasePricing 为 nil（仅配置区间）时拷贝不到该标志，从 resolved 回填，
	// 保证 computeCacheCreationCost 的 5m/1h 分档判断不被区间路径吞掉。
	pricing.SupportsCacheBreakdown = resolved.SupportsCacheBreakdown
	return pricing
}

// intervalToModelPricing 将区间定价转换为 ModelPricing
func intervalToModelPricing(iv *PricingInterval, base *ModelPricing, chPricing *ChannelModelPricing) *ModelPricing {
	pricing := &ModelPricing{}
	if base != nil {
		*pricing = *base
	}
	applyMultiplier := func(value float64, multiplier *float64) float64 {
		if multiplier == nil {
			return value
		}
		return value * *multiplier
	}
	if iv.InputPrice != nil {
		pricing.commercialRates |= commercialInput
		pricing.InputPricePerTokenPriority = channelTierOverridePrice(pricing.InputPricePerToken, pricing.InputPricePerTokenPriority, *iv.InputPrice)
		pricing.InputPricePerToken = *iv.InputPrice
	} else if iv.InputMultiplier != nil {
		pricing.InputPricePerToken = applyMultiplier(pricing.InputPricePerToken, iv.InputMultiplier)
		pricing.InputPricePerTokenPriority = applyMultiplier(pricing.InputPricePerTokenPriority, iv.InputMultiplier)
	}
	if iv.OutputPrice != nil {
		pricing.commercialRates |= commercialOutput
		pricing.OutputPricePerTokenPriority = channelTierOverridePrice(pricing.OutputPricePerToken, pricing.OutputPricePerTokenPriority, *iv.OutputPrice)
		pricing.OutputPricePerToken = *iv.OutputPrice
	} else if iv.OutputMultiplier != nil {
		pricing.OutputPricePerToken = applyMultiplier(pricing.OutputPricePerToken, iv.OutputMultiplier)
		pricing.OutputPricePerTokenPriority = applyMultiplier(pricing.OutputPricePerTokenPriority, iv.OutputMultiplier)
	}
	if iv.CacheWritePrice != nil {
		pricing.commercialRates |= commercialCacheWrite | commercialCacheWrite1h | commercialCacheWrite12h
		pricing.CacheCreationPricePerTokenPriority = channelTierOverridePrice(pricing.CacheCreationPricePerToken, pricing.CacheCreationPricePerTokenPriority, *iv.CacheWritePrice)
		pricing.CacheCreationPricePerToken = *iv.CacheWritePrice
		pricing.CacheCreationPriceExplicit = true
		pricing.CacheCreation5mPrice = *iv.CacheWritePrice
		pricing.CacheCreation30mPricePerToken = nil
		if iv.CacheWrite1hPrice == nil {
			pricing.CacheCreation1hPrice = *iv.CacheWritePrice
		}
	} else if iv.CacheWriteMultiplier != nil {
		pricing.CacheCreationPricePerToken = applyMultiplier(pricing.CacheCreationPricePerToken, iv.CacheWriteMultiplier)
		pricing.CacheCreationPricePerTokenPriority = applyMultiplier(pricing.CacheCreationPricePerTokenPriority, iv.CacheWriteMultiplier)
		pricing.CacheCreation5mPrice = applyMultiplier(pricing.CacheCreation5mPrice, iv.CacheWriteMultiplier)
		pricing.CacheCreation1hPrice = applyMultiplier(pricing.CacheCreation1hPrice, iv.CacheWriteMultiplier)
		pricing.CacheCreation30mPricePerToken = scaleOptionalCacheWritePrice(pricing.CacheCreation30mPricePerToken, *iv.CacheWriteMultiplier)
		pricing.CacheCreation12hPricePerToken = scaleOptionalCacheWritePrice(pricing.CacheCreation12hPricePerToken, *iv.CacheWriteMultiplier)
	}
	if iv.CacheWrite12hPrice != nil {
		pricing.commercialRates |= commercialCacheWrite12h
		pricing.CacheCreation12hPricePerToken = iv.CacheWrite12hPrice
	} else if iv.CacheWritePrice != nil {
		pricing.CacheCreation12hPricePerToken = nil
	}
	if iv.CacheWrite1hPrice != nil {
		pricing.commercialRates |= commercialCacheWrite1h
		pricing.CacheCreation1hPrice = *iv.CacheWrite1hPrice
		pricing.SupportsCacheBreakdown = true
	}
	if iv.CacheReadPrice != nil {
		pricing.commercialRates |= commercialCacheRead
		pricing.CacheReadPricePerTokenPriority = channelTierOverridePrice(pricing.CacheReadPricePerToken, pricing.CacheReadPricePerTokenPriority, *iv.CacheReadPrice)
		pricing.CacheReadPricePerToken = *iv.CacheReadPrice
	} else if iv.CacheReadMultiplier != nil {
		pricing.CacheReadPricePerToken = applyMultiplier(pricing.CacheReadPricePerToken, iv.CacheReadMultiplier)
		pricing.CacheReadPricePerTokenPriority = applyMultiplier(pricing.CacheReadPricePerTokenPriority, iv.CacheReadMultiplier)
	}
	// 区间不携带图片价，沿用渠道级配置；渠道留空时保留基础价里的目录图片价。
	applyChannelImagePriceOverrides(chPricing, pricing)
	return pricing
}

// hasDefaultPerRequestPrice reports whether a default per-request price exists
// on this resolution. The unexported flag is the authoritative signal for an
// explicit 0 free default set from a card; a non-zero scalar also counts so
// hand-constructed ResolvedPricing values (pre-resolved callers/tests) keep
// their default instead of being read as "no price".
func (r *ResolvedPricing) hasDefaultPerRequestPrice() bool {
	return r != nil && (r.defaultPerRequestPriceSet || r.DefaultPerRequestPrice != 0)
}

// resolveRequestUnitPrice 是按次/图片/视频模式唯一的档位取价函数（准入与结算同源）。
// 它按结算顺序解析：① 请求点名的 SizeTier → ② 命中 context 区间档 → ③ 卡上显式默认按次价。
// 返回 (price, ok)：ok=false 表示这一请求在卡上没有任何可信售价（必须按缺价拒绝）；
// ok=true 且 price==0 是显式 0 免费，不得再落到默认按次价。
// 若卡是按命名尺寸档报价的（存在带 TierLabel 的档），请求点名的档不在卡上时必须
// 拒绝，不得用 context 区间或默认价顶替（那正是 0.000000 静默漏收的来源）；
// 只按 token 上下文分档的卡（所有档 TierLabel 为空）仍按上下文取档。
func (r *ResolvedPricing) resolveRequestUnitPrice(tierLabel string, totalContextTokens int) (float64, bool) {
	if r == nil {
		return 0, false
	}
	tierLabel = strings.TrimSpace(tierLabel)
	if tierLabel != "" {
		for _, tier := range r.RequestTiers {
			if strings.EqualFold(strings.TrimSpace(tier.TierLabel), tierLabel) && tier.PerRequestPrice != nil {
				return *tier.PerRequestPrice, true
			}
		}
		if r.hasLabeledRequestTiers() {
			return 0, false
		}
	}
	if iv := FindMatchingInterval(r.RequestTiers, totalContextTokens); iv != nil && iv.PerRequestPrice != nil {
		return *iv.PerRequestPrice, true
	}
	if r.hasDefaultPerRequestPrice() {
		return r.DefaultPerRequestPrice, true
	}
	return 0, false
}

// hasLabeledRequestTiers reports whether the card prices by named size tier.
func (r *ResolvedPricing) hasLabeledRequestTiers() bool {
	for _, tier := range r.RequestTiers {
		if strings.TrimSpace(tier.TierLabel) != "" {
			return true
		}
	}
	return false
}

// GetRequestTierPrice 根据层级标签获取按次价格。
//
// Deprecated: 仅保留给既有测试与兼容调用；返回 0 无法区分「缺档」与「显式 0 免费」。
// 准入（CheckRequestPrice）与结算（calculatePerRequestCost）一律走
// ResolvedPricing.resolveRequestUnitPrice 的 (price, ok) 三态，不要再用本函数取价。
func (r *ModelPricingResolver) GetRequestTierPrice(resolved *ResolvedPricing, tierLabel string) float64 {
	for _, tier := range resolved.RequestTiers {
		if tier.TierLabel == tierLabel && tier.PerRequestPrice != nil {
			return *tier.PerRequestPrice
		}
	}
	return 0
}

// GetRequestTierPriceByContext 根据 context token 数获取按次价格。
//
// Deprecated: 同 GetRequestTierPrice，缺档与显式 0 不可区分；准入与结算统一走
// ResolvedPricing.resolveRequestUnitPrice。
func (r *ModelPricingResolver) GetRequestTierPriceByContext(resolved *ResolvedPricing, totalContextTokens int) float64 {
	iv := FindMatchingInterval(resolved.RequestTiers, totalContextTokens)
	if iv != nil && iv.PerRequestPrice != nil {
		return *iv.PerRequestPrice
	}
	return 0
}
