package service

import (
	"context"
	"strings"
)

// Only the native adapter sets these endpoints. A public chat alias may have
// the same name as a tool SKU, but it does not carry its native usage meter.
func (r *OpenAIForwardResult) deepSeekToolSKU() string {
	if r != nil {
		if tool, ok := strings.CutPrefix(r.UpstreamEndpoint, "/v1/tools/"); ok {
			sku := "deepseek-tools-" + tool
			if _, known := deepSeekMeter(sku, nil); known {
				return sku
			}
		}
	}
	return ""
}

// Tool cards use calls, pages, millions of billable characters, or hours. The
// durable usage meter always keeps the native quantity, including on free calls.
type deepSeekToolMeter struct {
	groupPrice   *float64
	groupDivisor float64 // native units per group column price
	cardDivisor  float64 // native units per per_request card price
}

func deepSeekMeter(model string, g *Group) (deepSeekToolMeter, bool) {
	if g == nil {
		g = &Group{}
	}
	switch model {
	case "deepseek-tools-search":
		return deepSeekToolMeter{g.SearchPricePer1k, 1000, 1}, true
	case "deepseek-tools-fetch":
		return deepSeekToolMeter{g.FetchPricePer1k, 1000, 1}, true
	case "deepseek-tools-ocr":
		return deepSeekToolMeter{g.OCRPricePer1kPages, 1000, 1}, true
	case "deepseek-tools-asr":
		return deepSeekToolMeter{g.AudioSTTPricePerHour, 3600, 3600}, true
	case "deepseek-tools-tts":
		return deepSeekToolMeter{g.AudioTTSPricePerMillionChars, 1_000_000, 1_000_000}, true
	default:
		return deepSeekToolMeter{}, false
	}
}

func deepSeekToolRate(group *Group, base float64) float64 {
	if group != nil && group.ToolRateIndependent {
		return group.ToolRateMultiplier
	}
	return base
}

// A wildcard cannot specify whether its price is per call, page, hour or million characters.
func exactDeepSeekToolCard(card *ChannelModelPricing, sku string) bool {
	if card == nil || card.BillingMode != BillingModePerRequest || !validDeepSeekToolPrice(card.PerRequestPrice) {
		return false
	}
	for _, name := range card.Models {
		if normalizeChannelPricingModelName(name) == sku {
			return true
		}
	}
	return false
}

func validDeepSeekToolPrice(price *float64) bool {
	return price != nil && *price >= 0 && mediaFinite(*price)
}

func (s *OpenAIGatewayService) deepSeekToolCost(ctx context.Context, key *APIKey, model string, raw int, baseRate float64) (*CostBreakdown, error) {
	var group *Group
	if key != nil {
		group = key.Group
	}
	_, ok := deepSeekMeter(model, group)
	if !ok {
		return nil, &TariffPriceIssue{model, "unknown native tool meter"}
	}
	rate := deepSeekToolRate(group, baseRate)
	if raw < 0 || !mediaFinite(rate) || rate < 0 {
		return nil, &TariffPriceIssue{model, "invalid tool usage or multiplier"}
	}
	// Resolve each SKU at group card, group column, then channel scope. Fetch
	// inherits the search overrides only after exhausting its own overrides.
	billing := s.billingService.forRequest(ctx)
	models := []string{model}
	if model == "deepseek-tools-fetch" {
		models = append(models, "deepseek-tools-search")
	}
	resolvedCost := func(sku string, price *float64, divisor float64, mode BillingMode, basis priceBasis) (*CostBreakdown, error) {
		r := ResolvedPricing{Mode: mode, catalogUnitPrice: price}
		cost, err := r.catalogUnitCost(float64(raw)/divisor, rate)
		if err != nil {
			return nil, &TariffPriceIssue{sku, err.Error()}
		}
		cost.catalogUnits = float64(raw)
		cost.priceBasis = basis
		return cost, nil
	}
	for _, sku := range models {
		m, _ := deepSeekMeter(sku, group)
		cardCost := func(card *ChannelModelPricing, scope string) (*CostBreakdown, error) {
			var basis priceBasis
			basis.set(sku, scope, card)
			return resolvedCost(sku, card.PerRequestPrice, m.cardDivisor, BillingModePerRequest, basis)
		}
		if group != nil {
			for i := range group.ModelPricing {
				if card := &group.ModelPricing[i]; exactDeepSeekToolCard(card, sku) {
					return cardCost(card, PricingSourceGroup)
				}
			}
		}
		if validDeepSeekToolPrice(m.groupPrice) {
			return resolvedCost(sku, m.groupPrice, m.groupDivisor, BillingModePerRequest, priceBasis{Model: sku, Scope: PricingSourceGroup})
		}
		if key != nil && key.GroupID != nil && s.resolver != nil {
			if channels := s.resolver.channelService.forRequestPricing(ctx); channels != nil {
				if card := channels.GetChannelModelPricing(ctx, *key.GroupID, sku); exactDeepSeekToolCard(card, sku) {
					return cardCost(card, PricingSourceChannel)
				}
			}
		}
	}
	for _, sku := range models {
		if r, divisor := deepSeekCatalogUnit(billing, sku); r != nil {
			return resolvedCost(sku, r.catalogUnitPrice, divisor, r.Mode, priceBasis{Model: sku, Scope: "catalog", Row: r.catalogUnitIdentity})
		}
	}
	return nil, &TariffPriceIssue{model, "no configured price for native tool usage"}
}

func deepSeekCatalogUnit(b *BillingService, sku string) (*ResolvedPricing, float64) {
	r := b.exactCatalogUnit(sku)
	if r != nil {
		switch r.Mode {
		case BillingModePerRequest:
			m, ok := deepSeekMeter(sku, nil)
			if ok {
				return r, m.cardDivisor
			}
		case BillingModePerSecond:
			if sku == "deepseek-tools-asr" {
				return r, 1
			}
		}
	}
	return nil, 0
}

// Account statistics use the existing rule → selling cost → catalog order,
// but per-request ASR and TTS cards quote hours and millions of characters.
func deepSeekAccountStatsCost(ctx context.Context, cs *ChannelService, bs *BillingService, accountID, groupID int64, sku string, raw, selling float64) (*float64, error) {
	if cs == nil {
		return nil, nil
	}
	ch, err := cs.GetChannelForGroup(ctx, groupID)
	if err != nil || ch == nil {
		return nil, nil
	}
	platform := cs.GetGroupPlatform(ctx, groupID)
	meter, _ := deepSeekMeter(sku, nil)
	for _, rule := range ch.AccountStatsPricingRules {
		if !matchAccountStatsRule(&rule, accountID, groupID) {
			continue
		}
		for i := range rule.Pricing {
			p := &rule.Pricing[i]
			if !isPlatformMatch(platform, p.Platform) || !exactDeepSeekToolCard(p, sku) {
				continue
			}
			r := ResolvedPricing{Mode: p.BillingMode, catalogUnitPrice: p.PerRequestPrice}
			c, err := r.catalogUnitCost(raw/meter.cardDivisor, 1)
			if err != nil {
				return nil, err
			}
			return &c.TotalCost, nil
		}
	}
	if ch.ApplyPricingToAccountStats {
		return &selling, nil
	}
	if r, divisor := deepSeekCatalogUnit(bs, sku); r != nil {
		c, err := r.catalogUnitCost(raw/divisor, 1)
		if err != nil {
			return nil, err
		}
		return &c.TotalCost, nil
	}
	return nil, nil
}
