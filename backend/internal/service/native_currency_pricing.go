package service

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

const nativeCurrencyUnavailableReason = "原币策略已启用，缺少可结算的同型号人民币报价"

// The committed revision owns the eligible prices. Keep them independent of
// the base catalog so a refresh cannot change the currency or fill an omitted
// meter, and let requests keep this immutable view through settlement.
type nativeCurrencyPricing struct {
	models map[string]*priceSyncModel
	prices map[string]*LiteLLMModelPricing
}

func newNativeCurrencyPricing(head *priceSyncRevision) (*nativeCurrencyPricing, error) {
	if head == nil || !head.Settings.Enabled {
		return nil, nil
	}
	policy := &nativeCurrencyPricing{models: make(map[string]*priceSyncModel), prices: make(map[string]*LiteLLMModelPricing)}
	index := priceSyncKeyIndex(head)
	entries := make(map[string]json.RawMessage)
	for identity, model := range index.byIdentity {
		row := head.Models[model]
		if !nativeCurrencyOwnsRow(head, model, row) {
			continue
		}
		policy.models[identity] = row
		if !nativeCurrencyQuoteAllowed(head, model, row) {
			continue
		}
		if raw, ok := head.Entries[model]; ok {
			entries[model] = raw
		}
	}
	if len(entries) == 0 {
		return policy, nil
	}
	raw, err := json.Marshal(entries)
	if err != nil {
		return nil, err
	}
	// Parse the committed catalog rows with the normal decoder, without an
	// override file or fallback catalog. Legacy published manual cards can
	// lack V2 source metadata, so metadata alone cannot establish ownership.
	prices, err := (&PricingService{}).parsePricingData(raw)
	if err != nil {
		return nil, err
	}
	for model, row := range prices {
		if row.aliasTarget == "" && (!row.TokenPricingAbsent || row.unitPrice != nil) {
			if !row.GloryBillingMode.isCatalogUnit() {
				if row.tariff == nil {
					var entry LiteLLMRawEntry
					if err := json.Unmarshal(entries[model], &entry); err != nil {
						return nil, err
					}
					row.tariff, err = newPriceSyncTariff(model, entry, entries[model])
					if err != nil {
						return nil, err
					}
				}
				row.tariff.nativeCurrency = true
			}
			row.CNYOfficial = true
			policy.prices[priceSyncFoldedModelKey(model)] = row
		}
	}
	return policy, nil
}

func nativeCurrencyOwnsRow(head *priceSyncRevision, model string, row *priceSyncModel) bool {
	identity := priceSyncFoldedModelKey(model)
	_, manual := head.Settings.ManualOverrides[model]
	return (row != nil && row.NativeCNY) || head.priceSyncWithheld(model) || isNativeCurrencyIdentity(identity) ||
		(manual && isNativeCurrencyIdentity(pricingTransportModel(identity)))
}

func nativeCurrencyQuoteAllowed(head *priceSyncRevision, model string, row *priceSyncModel) bool {
	if row == nil || row.LegacyQuarantine != nil || len(head.Entries[model]) == 0 {
		return false
	}
	if _, manual := priceSyncManualOverride(head.Settings.ManualOverrides, model); manual {
		return true
	}
	if row.External {
		// The importer protects independently declared V1 rates while their
		// writer is unclear. Keep the committed declaration without applying
		// it when the snapshot actually identifies a foreign-currency source.
		var source struct {
			PriceSource struct{ Currency string } `json:"glory_price_source"`
		}
		return row.Effective == nil && json.Unmarshal(head.Entries[model], &source) == nil && source.PriceSource.Currency == ""
	}
	// Publishing already validates source evidence and freshness. A failed or
	// incomplete collection retains the last published quote until it is
	// replaced or contradicted, so startup and reload use the same decision.
	q := row.Effective
	return !row.LegacyAuto && !priceSyncWithheldModel(head, model, row) &&
		q != nil && q.Currency == "CNY" && priceSyncFoldedModelKey(q.Model) == priceSyncFoldedModelKey(model)
}

func (p *nativeCurrencyPricing) owns(identity string) bool {
	_, known := p.models[identity]
	return known || isNativeCurrencyIdentity(identity)
}

func isNativeCurrencyIdentity(identity string) bool {
	return !strings.Contains(identity, "/") && (priceSyncV2ReservedNativeOwner(identity) != "" ||
		slices.Contains(officialAliyunModels, identity) || slices.Contains(officialKimiModels, identity))
}

func nativeCurrencyReason(row *priceSyncModel) string {
	if row != nil && row.Issue != "" {
		return nativeCurrencyUnavailableReason + "，" + row.Issue
	}
	return nativeCurrencyUnavailableReason
}

// Find the native identity without deriving a quote from a sibling model or
// from the last path segment of an arbitrary reseller. A reseller may settle
// with its own complete catalog row. Documented transport spellings of the
// same model may use the committed quote for that exact identity.
// Caller holds s.mu.
func (s *PricingService) nativeCurrencyCatalogRowLocked(model string) (*LiteLLMModelPricing, bool, *TariffPriceIssue) {
	p := s.nativeCurrency
	if p == nil {
		return nil, false, nil
	}
	identity := priceSyncFoldedModelKey(model)
	base := pricingTransportModel(identity)
	exact, _ := s.lookupCatalogLocked(model)
	if !p.owns(identity) {
		if strings.Contains(base, "/") {
			segment := lastSegment(base)
			if exact != nil && exact.aliasTarget == "" {
				return nil, false, nil
			}
			if p.owns(segment) || (exact != nil && p.owns(priceSyncFoldedModelKey(exact.aliasTarget))) {
				return nil, true, &TariffPriceIssue{Model: model, Reason: "该转售模型缺少独立价卡"}
			}
			return nil, false, nil
		}
		identity = base
		if !p.owns(identity) {
			if stripped, tagged := normalizePricingModelNameForLookup(identity); tagged && p.owns(stripped) && exact == nil {
				return nil, true, &TariffPriceIssue{Model: model, Reason: nativeCurrencyUnavailableReason}
			}
			if exact == nil || !p.owns(priceSyncFoldedModelKey(exact.aliasTarget)) {
				return nil, false, nil
			}
			return nil, true, &TariffPriceIssue{Model: model, Reason: nativeCurrencyUnavailableReason}
		}
	}
	if !s.withheldRowLocked(identity) {
		if row := p.prices[identity]; row != nil {
			return row, true, nil
		}
	}
	reason := nativeCurrencyReason(p.models[identity])
	if exact != nil && exact.legacyQuarantine != "" {
		reason = exact.legacyQuarantine
	}
	return nil, true, &TariffPriceIssue{Model: model, Reason: reason}
}

// NativeCurrencyPricingIssue checks the global quote in the request's pinned
// catalog. A group or channel can still supply a complete commercial card.
func (s *BillingService) NativeCurrencyPricingIssue(ctx context.Context, model string) *TariffPriceIssue {
	s = s.forRequest(ctx)
	if s == nil || s.pricingService == nil {
		return nil
	}
	p := s.pricingService
	p.mu.RLock()
	defer p.mu.RUnlock()
	_, _, issue := p.nativeCurrencyCatalogRowLocked(model)
	return issue
}

func (s *BillingService) usesNativeCurrencyPricing(model string) bool {
	if s == nil || s.pricingService == nil {
		return false
	}
	p := s.pricingService
	p.mu.RLock()
	defer p.mu.RUnlock()
	_, applies, _ := p.nativeCurrencyCatalogRowLocked(model)
	return applies
}

func nativeCurrencyPricingError(issue *TariffPriceIssue) error {
	return fmt.Errorf("%w: %w", ErrModelPricingUnavailable, issue)
}

func (s *BillingService) calculateNativeCurrencyCommercialCost(pricing *ModelPricing, input CostInput, issue *TariffPriceIssue) (*CostBreakdown, error) {
	if pricing == nil || pricing.commercialRates == 0 {
		return nil, nativeCurrencyPricingError(issue)
	}
	commercial := *pricing
	commercial.legacyQuarantineModel = issue.Model
	commercial.legacyQuarantineReason = issue.Reason
	cost, err := s.computeQuarantinedTokenCost(&commercial, input, false)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrModelPricingUnavailable, err)
	}
	return cost, nil
}
