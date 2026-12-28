package service

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"
)

// The stable local error code for "this model has no trustworthy complete price".
// It is a configuration-side rejection: callers must surface it with each
// protocol's own error envelope, must not retry another account, and must not
// settle the request from a partial sum.
const PriceCheckUnavailableCode = "model_price_unavailable"

// PriceCheckError is the request-level pricing admission failure. It unwraps to
// ErrModelPricingUnavailable so existing billing gates keep working, while
// Code() gives handlers one stable machine-readable token.
type PriceCheckError struct {
	Model  string
	Reason string
}

func (e *PriceCheckError) Error() string {
	if e == nil {
		return PriceCheckUnavailableCode
	}
	return fmt.Sprintf("%s: model %s has no trustworthy complete price (%s)", PriceCheckUnavailableCode, e.Model, e.Reason)
}

// Code returns the stable local error code (never an upstream error string).
func (e *PriceCheckError) Code() string { return PriceCheckUnavailableCode }

func (e *PriceCheckError) Unwrap() error { return ErrModelPricingUnavailable }

// PriceCheck is the reusable, request-scoped pricing identity produced before a
// request is admitted. Settlement must use the same resolved identity; nothing
// here may be recomputed from a newer catalog revision.
type PriceCheck struct {
	Model    string
	Mode     BillingMode
	Source   string
	Identity catalogRowIdentity
	Tariff   *priceSyncTariff
	Resolved *ResolvedPricing
	Pricing  *ModelPricing
	// UnitPrice is the per_request/per_image/per_second scalar, nil otherwise.
	UnitPrice *float64
}

// MediaMeter names the settlement meter used by media-generation endpoints.
// Those endpoints settle through CalculateImageCost/CalculateVideoCost, whose
// customer price comes from a group card, a catalog image price, or a
// model-specific built-in default — never from the token resolver ladder.
type MediaMeter string

const (
	MediaMeterImage MediaMeter = "image"
	MediaMeterVideo MediaMeter = "video"
	// MediaMeterAudio covers Grok voice/realtime (tts/stt/realtime). Settlement
	// reads the group audio columns (GroupAudioPriceConfigFromAPIKey) and falls
	// back to the per-mode built-in defaults inside CalculateAudioCost.
	MediaMeterAudio MediaMeter = "audio"
	// MediaMeterSearch covers Grok standalone /v1/web_search and /v1/x_search.
	// Settlement reads Group.GetSearchPricePer1k() through CalculateSearchCost.
	MediaMeterSearch MediaMeter = "search"
	// MediaMeterWebSearch covers Codex alpha/search WebSearchCalls. Settlement
	// reads Group.WebSearchPricePerCall through CalculateWebSearchCost.
	MediaMeterWebSearch MediaMeter = "websearch"
)

// PriceCheckInput carries the dimensions the protocol already knows before
// contacting an upstream: the requested model, the chosen group, the group id
// used for channel cards, and whatever usage shape selects the tier.
type PriceCheckInput struct {
	Model         string
	GroupID       *int64
	Group         *Group
	Tokens        UsageTokens
	RequestCount  int
	UsageUnits    float64
	SizeTier      string
	MediaUsage    *MediaUsage
	ServiceTier   string
	ReasoningTier string
	// MediaMeter opts the request into the media price ladder settlement uses
	// for image/video generation. Empty means token/unit admission only.
	MediaMeter MediaMeter
	// PricingAt selects the tariff window; zero falls back to the request
	// catalog's pinned moment so admission and settlement read one clock.
	PricingAt      time.Time
	LongContextSet *bool
}

// CheckRequestPrice is the single request-level "can this be priced at all?"
// decision. It resolves pricing through the same resolver and the same request
// catalog snapshot that settlement uses, so a missing price stops the request
// before any upstream call, quota reservation, or partial settlement.
//
// It deliberately does not consult the inflight-reservation switch, subscription
// state, balance, or retry budget: no admission path may skip the price check.
func CheckRequestPrice(ctx context.Context, resolver *ModelPricingResolver, billing *BillingService, input PriceCheckInput) (*PriceCheck, error) {
	chk, err := checkRequestPriceViaResolver(ctx, resolver, billing, input)
	// Audio (CalculateAudioCost), standalone search (CalculateSearchCost) and
	// alpha web search (CalculateWebSearchCost) settle exclusively through their
	// own meter: the token ladder is never read for them, so its price must not
	// admit a request whose meter has no price (nor revive a withdrawn SKU).
	// The meter owns the decision unless a group/channel card owns it instead.
	if input.MediaMeter != "" && billing != nil && mediaMeterOwnsSettlement(input.MediaMeter) &&
		(!mediaMeterAllowsCard(input.MediaMeter) || !mediaCardOwnsPriceDecision(ctx, resolver, billing.forRequest(ctx), input)) {
		if price, source, ok := mediaMeterAdmissiblePrice(billing.forRequest(ctx), input); ok {
			v := price
			return &PriceCheck{Model: input.Model, Mode: mediaMeterBillingMode(input.MediaMeter), Source: source, UnitPrice: &v}, nil
		}
		if isTariffPriceIssue(err) {
			return nil, err
		}
		return nil, &PriceCheckError{Model: input.Model, Reason: string(input.MediaMeter) + " price missing"}
	}
	if err == nil {
		return chk, nil
	}
	// Media-generation endpoints settle through CalculateImageCost /
	// CalculateVideoCost, which read a customer price from a group card, a
	// catalog image price or a model-specific built-in default — sources the
	// token resolver never sees. Admission must accept exactly those and still
	// reject a model with no customer price anywhere.
	if input.MediaMeter != "" && billing != nil && !mediaCardOwnsPriceDecision(ctx, resolver, billing.forRequest(ctx), input) {
		if price, source, ok := mediaMeterAdmissiblePrice(billing.forRequest(ctx), input); ok {
			v := price
			return &PriceCheck{Model: input.Model, Mode: mediaMeterBillingMode(input.MediaMeter), Source: source, UnitPrice: &v}, nil
		}
	}
	return nil, err
}

// mediaMeterOwnsSettlement reports whether settlement for this meter reads only
// the meter's own customer price source (group column / built-in default for
// that meter), never the model's token rates.
func mediaMeterOwnsSettlement(m MediaMeter) bool {
	switch m {
	case MediaMeterAudio, MediaMeterSearch, MediaMeterWebSearch:
		return true
	}
	return false
}

// mediaMeterAllowsCard reports whether settlement for this meter reads a
// per-request group/channel card before its own column. Audio settlement does
// (recordUsageCost -> CalculateCostUnified when the resolved card is
// per_request); search and alpha web search settle straight through
// CalculateSearchCost / CalculateWebSearchCost on the group column, so a card
// never owns their decision.
func mediaMeterAllowsCard(m MediaMeter) bool {
	return m == MediaMeterAudio
}

// mediaCardOwnsPriceDecision reports whether a group card or a channel card in a
// unit-priced mode (per_request / per_image / per_second / video) already owns
// the tier decision for this request. Settlement prefers that card over the
// catalog image price and the built-in model defaults (calculateOpenAIImageCost /
// calculateOpenAIVideoCost), so a missing tier on such a card must reject here
// too and never be backfilled by mediaMeterAdmissiblePrice.
func mediaCardOwnsPriceDecision(ctx context.Context, resolver *ModelPricingResolver, billing *BillingService, input PriceCheckInput) bool {
	if billing == nil || strings.TrimSpace(input.Model) == "" {
		return false
	}
	var channelService *ChannelService
	if resolver != nil {
		channelService = resolver.channelService
	}
	r := NewModelPricingResolver(channelService, billing)
	resolved := r.Resolve(ctx, PricingInput{Model: input.Model, GroupID: input.GroupID, Group: input.Group})
	if resolved == nil {
		return false
	}
	if resolved.usesMediaPricing() {
		return true
	}
	if resolved.Source != PricingSourceGroup && resolved.Source != PricingSourceChannel {
		return false
	}
	return resolved.Mode == BillingModePerRequest || resolved.Mode == BillingModeImage ||
		resolved.Mode == BillingModeVideo || resolved.Mode == BillingModePerSecond
}

func mediaMeterBillingMode(m MediaMeter) BillingMode {
	switch m {
	case MediaMeterVideo:
		return BillingModeVideo
	case MediaMeterAudio, MediaMeterSearch, MediaMeterWebSearch:
		// CalculateAudioCost / CalculateSearchCost / CalculateWebSearchCost all
		// report BillingModePerRequest for their CostBreakdown.
		return BillingModePerRequest
	}
	return BillingModeImage
}

// mediaMeterAdmissiblePrice mirrors the customer price sources settlement uses
// for image/video generation, in settlement order:
//   - group card price for the requested tier (Group.GetImagePrice /
//     Group.GetVideoPriceForModel, same helpers apiKeyHasConfigured*Price use);
//   - the catalog's per-image price for that exact model;
//   - the model-specific built-in defaults (Grok Imagine, Gemini Nano Banana 3).
//
// The generic 0.134 fallback in getDefaultImagePrice is deliberately excluded:
// it is the shared "borrow another model's price" default that D04 forbids, so
// a model with no explicit price stays unpriced and is rejected.
func mediaMeterAdmissiblePrice(billing *BillingService, input PriceCheckInput) (float64, string, bool) {
	if billing == nil {
		return 0, "", false
	}
	model := strings.TrimSpace(input.Model)
	if model == "" {
		return 0, "", false
	}
	allowDefaults := billing.NativeCurrencyPricingIssue(context.Background(), model) == nil &&
		(billing.pricingService == nil || !billing.pricingService.IsModelWithheld(model))
	switch input.MediaMeter {
	case MediaMeterImage:
		tier := NormalizeImageBillingTierOrDefault(input.SizeTier)
		if input.Group != nil {
			if p := input.Group.GetImagePrice(tier); p != nil && mediaFinite(*p) && *p >= 0 {
				return *p, PricingSourceGroup, true
			}
		}
		if allowDefaults && billing.pricingService != nil {
			if p := billing.pricingService.GetImagePrice(model); p > 0 && mediaFinite(p) {
				return p, PricingSourceLiteLLM, true
			}
		}
		// A withdrawn catalog price is fail-closed: the built-in model default is
		// the catalog row's own price and must not revive it (only an independent
		// group card above may still sell it).
		if !allowDefaults {
			return 0, "", false
		}
		if p, ok := getDefaultGrokImagineImagePrice(model, tier); ok && mediaFinite(p) && p >= 0 {
			return p, "builtin_model_default", true
		}
		if p, ok := getDefaultGeminiNanoBanana3ImagePrice(model, tier); ok && mediaFinite(p) && p >= 0 {
			return p, "builtin_model_default", true
		}
	case MediaMeterVideo:
		if input.Group != nil {
			if p := input.Group.GetVideoPriceForModel(model, input.SizeTier); p != nil && mediaFinite(*p) && *p >= 0 {
				return *p, PricingSourceGroup, true
			}
		}
		if !allowDefaults {
			return 0, "", false
		}
		if p, ok := getDefaultGrokImagineVideoPrice(model, input.SizeTier); ok && mediaFinite(p) && p >= 0 {
			return p, "builtin_model_default", true
		}
	case MediaMeterAudio:
		// Settlement: CalculateAudioCost(mode, units, groupAudioPriceConfigFromAPIKey(apiKey), mult)
		// picks the group column for that mode (explicit 0 = free), else the
		// per-mode built-in default (billing_service.go:2908-2931).
		mode := strings.ToLower(strings.TrimSpace(input.SizeTier))
		if mode != "realtime" && mode != "tts" && mode != "stt" {
			return 0, "", false
		}
		if input.Group != nil {
			var configured *float64
			switch mode {
			case "realtime":
				configured = input.Group.AudioRealtimePricePerMin
			case "tts":
				configured = input.Group.AudioTTSPricePerMillionChars
			case "stt":
				configured = input.Group.AudioSTTPricePerHour
			}
			if configured != nil && mediaFinite(*configured) && *configured >= 0 {
				return *configured, PricingSourceGroup, true
			}
		}
		if !allowDefaults {
			return 0, "", false
		}
		switch mode {
		case "realtime":
			return defaultAudioRealtimePricePerMin, "builtin_model_default", true
		case "tts":
			return defaultAudioTTSPricePerMillionChars, "builtin_model_default", true
		case "stt":
			return defaultAudioSTTPricePerHour, "builtin_model_default", true
		}
	case MediaMeterSearch:
		// Settlement: CalculateSearchCost(SearchCount, groupSearchPricePer1kFromAPIKey(apiKey), mult)
		// reads Group.SearchPricePer1k; nil falls back to defaultSearchPricePer1k (5.0/1k),
		// explicit 0 is free (billing_service.go:2874-2897).
		if input.Group != nil {
			if p := input.Group.GetSearchPricePer1k(); p != nil && mediaFinite(*p) && *p >= 0 {
				return *p, PricingSourceGroup, true
			}
		}
		if !allowDefaults {
			return 0, "", false
		}
		return defaultSearchPricePer1k, "builtin_model_default", true
	case MediaMeterWebSearch:
		// Settlement: CalculateWebSearchCost(WebSearchCalls, webSearchPricePerCallFromAPIKey(apiKey), mult)
		// reads Group.WebSearchPricePerCall; nil falls back to defaultWebSearchPricePerCall (0.01/call),
		// explicit 0 is free (billing_service.go:2851-2870).
		if input.Group != nil {
			if p := input.Group.WebSearchPricePerCall; p != nil && mediaFinite(*p) && *p >= 0 {
				return *p, PricingSourceGroup, true
			}
		}
		if !allowDefaults {
			return 0, "", false
		}
		return defaultWebSearchPricePerCall, "builtin_model_default", true
	}
	return 0, "", false
}

func checkRequestPriceViaResolver(ctx context.Context, resolver *ModelPricingResolver, billing *BillingService, input PriceCheckInput) (*PriceCheck, error) {
	billing = billing.forRequest(ctx)
	if billing == nil {
		return nil, &PriceCheckError{Model: input.Model, Reason: "billing service unavailable"}
	}
	if resolver == nil {
		resolver = NewModelPricingResolver(nil, billing)
	}
	resolved := resolver.Resolve(ctx, PricingInput{Model: input.Model, GroupID: input.GroupID, Group: input.Group})
	if resolved == nil {
		return nil, &PriceCheckError{Model: input.Model, Reason: "no pricing resolved"}
	}
	chk := &PriceCheck{Model: input.Model, Source: resolved.Source, Resolved: resolved}

	// MediaPricing cards (channel/group rule cards) settle through
	// CalculateMediaPricingCost, not through the per-request tier ladder. The
	// card itself is the customer price source; the rule match depends on
	// measured usage that only exists after the upstream call.
	if resolved.usesMediaPricing() {
		chk.Mode = resolved.Mode
		return chk, nil
	}

	// Unit-priced modes: the price must be an explicit scalar on the same
	// identity that settlement will use. Zero is a valid free price.
	if resolved.Mode.isCatalogUnit() || resolved.Mode == BillingModePerRequest ||
		resolved.Mode == BillingModeImage || resolved.Mode == BillingModeVideo {
		if !resolved.hasAdmissibleUnitPrice() {
			return nil, &PriceCheckError{Model: input.Model, Reason: string(resolved.Mode) + " rate missing"}
		}
		// One source of truth for the unit price: resolveRequestUnitPrice is the
		// exact function calculatePerRequestCost settles with, so admission and
		// settlement cannot disagree (absent tier → reject, explicit 0 → free,
		// priced → ok). Cards settled by CalculateMediaPricingCost (MediaPricing)
		// and catalog unit rows do not use the per-request tier ladder.
		if !resolved.isCatalogUnit() && !resolved.usesMediaPricing() {
			totalContext := input.Tokens.InputTokens + input.Tokens.CacheCreationTokens + input.Tokens.CacheReadTokens
			unitPrice, ok := resolved.resolveRequestUnitPrice(input.SizeTier, totalContext)
			if ok {
				v := unitPrice
				chk.UnitPrice = &v
			}
			if !ok {
				if input.SizeTier != "" {
					return nil, &PriceCheckError{Model: input.Model, Reason: "size tier " + input.SizeTier + " rate missing"}
				}
				return nil, &PriceCheckError{Model: input.Model, Reason: string(resolved.Mode) + " rate missing"}
			}
		}
		chk.Mode = resolved.Mode
		if resolved.isCatalogUnit() {
			chk.Identity = resolved.catalogUnitIdentity
			if resolved.catalogUnitPrice != nil {
				v := *resolved.catalogUnitPrice
				chk.UnitPrice = &v
			}
		}
		return chk, nil
	}

	// Token mode: select the same interval pricing settlement would select, then
	// require at least one genuine text-token rate (a positive rate, an explicit
	// zero from the source row, an operator card, or a managed tariff).
	pricing := resolver.GetIntervalPricing(resolved, priceCheckContext(resolved, input))
	if resolved.nativeCurrencyIssue != nil || (pricing != nil && pricing.tariff != nil && pricing.tariff.nativeCurrency) {
		if err := checkNativeCurrencyTokenPrice(ctx, resolver, billing, input, resolved, pricing); err != nil {
			return nil, err
		}
	}
	if pricing == nil || !hasAdmissibleTokenRate(pricing) {
		return nil, &PriceCheckError{Model: input.Model, Reason: "token rate missing"}
	}
	chk.Mode = BillingModeToken
	chk.Pricing = pricing
	chk.Tariff = pricing.tariff
	chk.Identity = pricing.rowIdentity
	return chk, nil
}

func checkNativeCurrencyTokenPrice(ctx context.Context, resolver *ModelPricingResolver, billing *BillingService, input PriceCheckInput, resolved *ResolvedPricing, pricing *ModelPricing) error {
	// Text requests can generate output and hit the cache even when admission
	// has no usage counters yet. Validate those meters before forwarding.
	tokens := input.Tokens
	tokens.InputTokens = max(tokens.InputTokens, tokens.ImageInputTokens+1)
	tokens.OutputTokens = max(tokens.OutputTokens, tokens.ImageOutputTokens+1)
	tokens.CacheReadTokens = max(tokens.CacheReadTokens, tokens.ImageCacheReadTokens+1)
	pricingAt := input.PricingAt
	if pricingAt.IsZero() {
		pricingAt = requestCatalogAt(ctx, pricingAt)
	}
	costInput := CostInput{Ctx: ctx, Model: input.Model, Tokens: tokens, RateMultiplier: 1, PricingAt: pricingAt, ServiceTier: input.ServiceTier}
	check := func(p *ModelPricing) error {
		if resolved.nativeCurrencyIssue != nil {
			_, err := billing.calculateNativeCurrencyCommercialCost(p, costInput, resolved.nativeCurrencyIssue)
			return err
		}
		if p != nil && p.tariff != nil && resolved.Source == PricingSourceLiteLLM && !groupOwnsTariffWindow(input.Group) {
			if _, err := p.tariff.windowAt(costInput.PricingAt); err != nil {
				return err
			}
		}
		return validateNativeCurrencyTokenUsage(p, costInput)
	}
	if err := check(pricing); err != nil {
		return err
	}
	if len(resolved.Intervals) == 0 || input.Tokens.InputTokens+input.Tokens.CacheReadTokens+input.Tokens.CacheCreationTokens > 0 ||
		(!resolved.longContextPricingEnabled && (input.LongContextSet == nil || !*input.LongContextSet)) {
		return nil
	}
	// With context length unknown, any reachable interval or gap can settle.
	// The selected price can change only just after an interval boundary.
	for _, interval := range resolved.Intervals {
		if interval.MinTokens < math.MaxInt {
			if err := check(resolver.GetIntervalPricing(resolved, interval.MinTokens+1)); err != nil {
				return err
			}
		}
		if interval.MaxTokens != nil && *interval.MaxTokens < math.MaxInt {
			if err := check(resolver.GetIntervalPricing(resolved, *interval.MaxTokens+1)); err != nil {
				return err
			}
		}
	}
	return nil
}

// priceCheckContext mirrors calculateTokenCost's interval selection so admission
// and settlement read the same tier.
func priceCheckContext(resolved *ResolvedPricing, input PriceCheckInput) int {
	enabled := resolved.longContextPricingEnabled
	if input.LongContextSet != nil && *input.LongContextSet {
		enabled = true
	}
	if !enabled {
		return 1
	}
	return input.Tokens.InputTokens + input.Tokens.CacheCreationTokens + input.Tokens.CacheReadTokens
}

// usesMediaPricing reports whether settlement for this resolution goes through
// CalculateMediaPricingCost (MediaPricing rules) instead of the per-request
// tier ladder in calculatePerRequestCost.
func (r *ResolvedPricing) usesMediaPricing() bool {
	return r != nil && r.channelPricing != nil && r.channelPricing.MediaPricing != nil
}

// hasAdmissibleUnitPrice reports whether a unit-priced resolution carries an
// explicit rate on the card or catalog row settlement will read. It must not
// treat "a wildcard card exists" as a price.
func (r *ResolvedPricing) hasAdmissibleUnitPrice() bool {
	if r == nil {
		return false
	}
	if r.isCatalogUnit() {
		return r.catalogUnitPrice != nil && *r.catalogUnitPrice >= 0 && mediaFinite(*r.catalogUnitPrice)
	}
	for _, tier := range r.RequestTiers {
		if tier.PerRequestPrice != nil {
			return true
		}
	}
	if r.channelPricing == nil {
		return false
	}
	return r.channelPricing.PerRequestPrice != nil || r.channelPricing.MediaPricing != nil
}

// hasAdmissibleTokenRate separates "priced" from "partially priced". A row that
// only quotes image tokens, cache reads, or a multiplier is not a complete price
// for text traffic and must not settle as a partial sum.
func hasAdmissibleTokenRate(p *ModelPricing) bool {
	if p == nil {
		return false
	}
	if p.tariff != nil {
		return true
	}
	if p.InputPricePerToken > 0 || p.OutputPricePerToken > 0 {
		return true
	}
	if p.commercialRates != 0 {
		return true
	}
	return p.ratePresence.has(presenceInputToken) || p.ratePresence.has(presenceOutputToken)
}
