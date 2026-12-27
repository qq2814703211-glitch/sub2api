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
	chk, err := CheckRequestPrice(ctx, s.resolver, s.billingService, input)
	if err == nil {
		return chk, nil
	}
	// NOTE: admission must never borrow another account's price. The model passed
	// in is the identity the request is admitted under; an account-level mapping
	// only becomes the settlement identity once the scheduler has actually picked
	// that account. Re-running admission for every schedulable account's mapped
	// model (firstPricedAccountMappedModel) admitted a request whose selected
	// account had no price of its own by reusing a sibling account's price.
	// Consumers now resolve the selected account's own billing identity (and
	// re-check it) before reserve/upstream/queue; this entry stays a strict
	// decision on the model it is given.
	if isBillingUnavailable(err) {
		return nil, err
	}
	return nil, err
}

// CheckRequestPrice is the OpenAI gateway admission entry; see GatewayService.
func (s *OpenAIGatewayService) CheckRequestPrice(ctx context.Context, apiKey *APIKey, input PriceCheckInput) (*PriceCheck, error) {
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
	chk, err := CheckRequestPrice(ctx, s.resolver, s.billingService, input)
	if err == nil {
		return chk, nil
	}
	return nil, err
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
	billingModel := s.billingService.forRequest(ctx).catalogBillingModel(ctx, s.resolver, apiKey, selected, upstream, ChannelUsageFields{})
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
	if s == nil || s.billingService == nil {
		return usageBillingModelCandidates(billingModel, upstreamModel, forwardModel)
	}
	result := &OpenAIForwardResult{Model: forwardModel, BillingModel: billingModel, UpstreamModel: upstreamModel, ImageEndpoint: imageEndpoint}
	return s.openAIBillingModelsForResult(ctx, apiKey, account, result, fields)
}

func isBillingUnavailable(err error) bool {
	var priceErr *PriceCheckError
	return errors.As(err, &priceErr) && priceErr.Reason == "billing service unavailable"
}

// firstPricedAccountMappedModel and its OpenAIGatewayService twin were removed:
// they admitted a request by borrowing the price of an account-mapped model from a
// *different* schedulable account than the one the scheduler later selected.
// accountMappedModelCandidates lists the account-level mapped model names for
// the schedulable accounts that could serve this request, using the same
// scheduling source as account selection.
func (s *GatewayService) accountMappedModelCandidates(ctx context.Context, apiKey *APIKey, model string) []string {
	resolvedCtx, platform, forced, err := s.resolvePlatform(ctx, apiKey.GroupID, apiKey.Group, model)
	if err != nil || platform == "" {
		return nil
	}
	accounts, _, err := s.listSchedulableAccounts(resolvedCtx, apiKey.GroupID, platform, forced)
	if err != nil {
		return nil
	}
	return accountMappedModelsFrom(accounts, model)
}

func (s *OpenAIGatewayService) accountMappedModelCandidates(ctx context.Context, apiKey *APIKey, model string) []string {
	platform := PlatformOpenAI
	if apiKey.Group != nil && apiKey.Group.Platform != "" {
		platform = apiKey.Group.Platform
		if platform == PlatformComposite {
			if resolved, ok := ResolvedTargetPlatformFromContext(ctx); ok {
				platform = resolved
			}
		}
	}
	platform = NormalizeOpenAICompatiblePlatform(platform)
	accounts, err := s.listSchedulableAccounts(ctx, apiKey.GroupID, platform)
	if err != nil {
		return nil
	}
	return accountMappedModelsFrom(accounts, model)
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
