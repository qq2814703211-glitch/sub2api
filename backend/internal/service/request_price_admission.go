package service

import (
	"context"
	"errors"
	"strings"
)

// CheckRequestPrice is the gateway-level admission entry. It resolves the
// request price through the same resolver, billing service and pinned request
// catalog snapshot that settlement later reads, so a missing or incomplete
// price is rejected before any reservation, upstream call or queued task.
//
// The handler only knows the API key (group + group id); the model must already
// be the mapped billing model chosen by the protocol handler.
func (s *GatewayService) CheckRequestPrice(ctx context.Context, apiKey *APIKey, input PriceCheckInput) (*PriceCheck, error) {
	apiKey = RequestCatalogFromContext(ctx).groupFor(apiKey)
	if apiKey != nil {
		if input.GroupID == nil {
			input.GroupID = apiKey.GroupID
		}
		if input.Group == nil {
			input.Group = apiKey.Group
		}
	}
	if s == nil {
		return CheckRequestPrice(ctx, nil, nil, input)
	}
	return CheckRequestPrice(ctx, s.resolver, s.billingService, input)
}

// CheckRequestPrice is the OpenAI gateway admission entry; see GatewayService.
func (s *OpenAIGatewayService) CheckRequestPrice(ctx context.Context, apiKey *APIKey, input PriceCheckInput) (*PriceCheck, error) {
	apiKey = RequestCatalogFromContext(ctx).groupFor(apiKey)
	if apiKey != nil {
		if input.GroupID == nil {
			input.GroupID = apiKey.GroupID
		}
		if input.Group == nil {
			input.Group = apiKey.Group
		}
	}
	if s == nil {
		return CheckRequestPrice(ctx, nil, nil, input)
	}
	return CheckRequestPrice(ctx, s.resolver, s.billingService, input)
}

// nativeCurrencyBillingModel preserves a known pricing identity before the
// composite and catalog fallback paths can substitute another model. Only a
// configured price or the mapping of the selected account can change it.
func nativeCurrencyBillingModel(billing *BillingService, account *Account, selected, forward, upstream string, fields ChannelUsageFields, priced func(string) *ResolvedPricing) string {
	selected = strings.TrimSpace(selected)
	forward = strings.TrimSpace(forward)
	upstream = strings.TrimSpace(upstream)
	nativeSelected := billing.usesNativeCurrencyPricing(selected)
	nativeForward := billing.usesNativeCurrencyPricing(forward)
	nativeUpstream := billing.usesNativeCurrencyPricing(upstream)
	if !nativeSelected && !nativeForward && !nativeUpstream {
		return ""
	}
	if fields.BillingModelSource == BillingModelSourceUpstream && nativeUpstream {
		return upstream
	}
	explicitRequested := fields.BillingModelSource == BillingModelSourceRequested && strings.EqualFold(selected, fields.OriginalModel)
	explicitChannel := fields.BillingModelSource == BillingModelSourceChannelMapped && !strings.EqualFold(fields.ChannelMappedModel, fields.OriginalModel) && strings.EqualFold(selected, fields.ChannelMappedModel)
	if (nativeSelected && (explicitRequested || explicitChannel)) ||
		hasExplicitChannelOrGroupRate(priced(selected)) {
		return selected
	}
	if account != nil && upstream != "" && !strings.EqualFold(upstream, forward) {
		if mapped, ok := account.ResolveMappedModel(forward); ok &&
			(strings.EqualFold(mapped, upstream) || strings.EqualFold(normalizeOpenAIModelForUpstream(account, mapped), upstream)) {
			return upstream
		}
		if account.Platform == PlatformDeepseek && strings.EqualFold(normalizeClaudeCodeLongContextModel(forward), upstream) {
			return upstream
		}
	}
	if nativeForward && !nativeSelected {
		return forward
	}
	if nativeSelected {
		return selected
	}
	return upstream
}

// A response declaration can keep the same native SKU or use an independent
// selling card whose actual usage is entirely covered by explicit rates.
func responseModelCurrencyAdoptable(billing *BillingService, baseline, response string, resolve func() *ResolvedPricing, tokens UsageTokens, longContext *bool) bool {
	if !billing.usesNativeCurrencyPricing(baseline) {
		return true
	}
	baseline = pricingTransportModel(priceSyncFoldedModelKey(baseline))
	identity := pricingTransportModel(priceSyncFoldedModelKey(response))
	if baseline == identity && billing.usesNativeCurrencyPricing(response) {
		return true
	}
	if resolve == nil {
		return false
	}
	resolved := resolve()
	if !hasExplicitChannelOrGroupRate(resolved) {
		return false
	}
	if resolved.Mode != BillingModeToken {
		return true
	}
	// Rebuild the configured card without its catalog base. A partial card
	// inherits prices in the normal resolver and cannot authorize this change.
	operator := &ResolvedPricing{Mode: BillingModeToken, channelPricing: resolved.channelPricing, longContextPricingEnabled: resolved.longContextPricingEnabled}
	resolver := NewModelPricingResolver(nil, billing)
	resolver.applyTokenOverrides(resolved.channelPricing, operator)
	input := PriceCheckInput{Model: response, Tokens: tokens, LongContextSet: longContext}
	pricing := resolver.GetIntervalPricing(operator, priceCheckContext(operator, input))
	operator.nativeCurrencyIssue = &TariffPriceIssue{Model: response, Reason: nativeCurrencyUnavailableReason}
	return checkNativeCurrencyTokenPrice(context.Background(), resolver, billing, input, operator, pricing) == nil
}

// OpenAIBillingIdentityForAccount returns the billing model settlement will use
// for a request once the scheduler has selected this account: the selected
// account's mapped model (account.GetMappedModel) is applied, then the same
// catalog unit override that RecordUsage applies (BillingService.catalogBillingModel)
// decides whether the catalog's explicit unit row on the mapped upstream model
// supersedes the requested/mapped name. Admission for a request must run on this
// identity — never on a sibling account's mapping.
func (s *OpenAIGatewayService) OpenAIBillingIdentityForAccount(ctx context.Context, apiKey *APIKey, account *Account, routingModel string) (string, string) {
	selected := strings.TrimSpace(routingModel)
	upstream := selected
	if account != nil && selected != "" {
		if mapped := strings.TrimSpace(account.GetMappedModel(selected)); mapped != "" {
			upstream = mapped
		}
	}
	if s == nil || s.billingService == nil || selected == "" {
		return selected, upstream
	}
	billing := s.billingService.forRequest(ctx)
	if model := nativeCurrencyBillingModel(billing, account, selected, selected, upstream, ChannelUsageFields{}, func(model string) *ResolvedPricing {
		return s.resolveOpenAIChannelPricing(ctx, model, apiKey)
	}); model != "" {
		return model, upstream
	}
	billingModel := billing.catalogBillingModel(ctx, s.resolver, apiKey, selected, upstream, ChannelUsageFields{})
	return billingModel, upstream
}

// OpenAIAttemptBillingModels resolves the same pricing candidates as usage
// settlement using the model that this selected account will receive.
func (s *OpenAIGatewayService) OpenAIAttemptBillingModels(ctx context.Context, apiKey *APIKey, account *Account, forwardModel, defaultMappedModel string, fields ChannelUsageFields, imageEndpoint bool) []string {
	billingModel := resolveOpenAIForwardModel(account, forwardModel, defaultMappedModel)
	upstreamModel := normalizeOpenAIModelForUpstream(account, billingModel)
	if imageEndpoint {
		upstreamModel = billingModel
		billingModel = ""
	}
	return s.openAIForwardBillingModels(ctx, apiKey, account, &OpenAIForwardResult{Model: forwardModel, BillingModel: billingModel, UpstreamModel: upstreamModel, ImageEndpoint: imageEndpoint}, fields)
}

// OpenAIResponsesAttemptBillingModels uses the model calculation of the
// Responses forwarder, including authentication-only passthrough and compact.
func (s *OpenAIGatewayService) OpenAIResponsesAttemptBillingModels(ctx context.Context, apiKey *APIKey, account *Account, forwardModel string, fields ChannelUsageFields, compact bool) []string {
	billingModel, upstreamModel := resolveOpenAIForwardMappedModels(account, forwardModel, compact)
	return s.openAIForwardBillingModels(ctx, apiKey, account, &OpenAIForwardResult{Model: forwardModel, BillingModel: billingModel, UpstreamModel: upstreamModel}, fields)
}

// OpenAIWSAttemptBillingModels uses the model actually sent by the selected
// ingress transport. Native and bridge ingress apply the account's mapping.
func (s *OpenAIGatewayService) OpenAIWSAttemptBillingModels(ctx context.Context, apiKey *APIKey, account *Account, forwardModel string, fields ChannelUsageFields, passthrough bool) []string {
	upstreamModel := forwardModel
	if !passthrough && account != nil {
		upstreamModel = normalizeOpenAIModelForUpstream(account, account.GetMappedModel(forwardModel))
	}
	return s.openAIForwardBillingModels(ctx, apiKey, account, &OpenAIForwardResult{Model: forwardModel, BillingModel: upstreamModel, UpstreamModel: upstreamModel, OpenAIWSMode: true}, fields)
}

// OpenAIWSUsesPassthrough reports whether ingress forwards the channel-mapped
// model directly, using the same first-frame bridge decision as the transport.
func (s *OpenAIGatewayService) OpenAIWSUsesPassthrough(account *Account, firstMessage []byte) bool {
	return s != nil && s.cfg != nil && s.cfg.Gateway.OpenAIWS.ModeRouterV2Enabled &&
		account != nil && account.Platform != PlatformGrok &&
		(s.pluginManager == nil || !s.pluginManager.ShouldRouteOpenAIOAuth(account)) &&
		account.ResolveOpenAIResponsesWebSocketV2Mode(s.cfg.Gateway.OpenAIWS.IngressModeDefault) == OpenAIWSIngressModePassthrough &&
		!s.shouldBridgeOpenAIWSPassthroughFirstMessage(account, firstMessage)
}

func (s *OpenAIGatewayService) openAIForwardBillingModels(ctx context.Context, apiKey *APIKey, account *Account, result *OpenAIForwardResult, fields ChannelUsageFields) []string {
	if s == nil || s.billingService == nil {
		return usageBillingModelCandidates(result.BillingModel, result.UpstreamModel, result.Model)
	}
	return s.openAIBillingModelsForResult(ctx, RequestCatalogFromContext(ctx).groupFor(apiKey), account, result, fields)
}

// CheckToolRequestPrice is the DeepSeek native tool admission entry. Those SKUs
// (deepseek-tools-*) settle through deepSeekToolCost (group card → group column
// → channel card → catalog unit), not through the model resolver, so admission
// calls the same function settlement calls. A TariffPriceIssue (no configured
// price for native tool usage / unknown meter) becomes the stable
// model_price_unavailable rejection.
func (s *OpenAIGatewayService) CheckToolRequestPrice(ctx context.Context, apiKey *APIKey, sku string, units int) error {
	if s == nil {
		return &PriceCheckError{Model: sku, Reason: "billing service unavailable"}
	}
	if units <= 0 {
		units = 1
	}
	_, err := s.deepSeekToolCost(ctx, apiKey, sku, units, 1)
	if err == nil {
		return nil
	}
	var issue *TariffPriceIssue
	if errors.As(err, &issue) {
		return &PriceCheckError{Model: sku, Reason: issue.Reason}
	}
	return &PriceCheckError{Model: sku, Reason: "tool price check failed"}
}
