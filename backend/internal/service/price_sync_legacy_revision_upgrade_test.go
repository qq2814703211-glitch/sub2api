package service

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

// A revision committed by an older build stores an operator card without the
// native marker (the flag simply did not exist yet). Upgrading and then
// deleting that card in one step is a normal operation — no re-save of the
// card, no automatic sync — so the identity of the SKU cannot be read from the
// flag alone: the same-named base catalog row (a foreign-currency price the
// managed CNY policy must never settle) would bill input, output and cache hits
// again with err=nil. The delete branch and the withholding predicate both fall
// back to the SKU's own name, while resale routes and rows with a verified
// automatic quote keep their own precedence.
func TestPriceSyncLegacyCardWithoutNativeFlagKeepsCatalogWithheld(t *testing.T) {
	ctx := context.Background()
	const (
		sku        = "qwen-flash"
		verified   = "qwen-long"
		resale     = "openrouter/qwen-flash"
		partner    = "partner/Qwen-Flash"
		externally = "external-route"
	)
	// Same-named base catalog rows: the SKU under test (79/47/71 per million
	// are this fixture's identifying values, not prices), a resale route and an
	// unrelated control. Every one of them is a foreign-currency row the CNY
	// policy may not fall back to. The dated row carries the SKU's base name, so
	// the fuzzy lookup step would resolve "qwen-flash" through it once the exact
	// row is withheld — that is the second half of the same hole.
	//
	// The resale route shares the SKU's last path segment on purpose: a full
	// model key with its own row is a distinct identity (it carries its own
	// operator card here), so deleting the native card must not take it down.
	// The mixed-case route covers the same rule for a catalog key whose
	// spelling the catalog stores verbatim: billing looks the request key up as
	// given, so the withholding check must not fold it before deciding whether
	// the key owns a row.
	const catalogJSON = `{"qwen-flash":{"mode":"chat","litellm_provider":"dashscope","input_cost_per_token":0.000079,"output_cost_per_token":0.000047,"cache_read_input_token_cost":0.000071},` +
		`"qwen-flash-20250728":{"mode":"chat","litellm_provider":"dashscope","input_cost_per_token":0.000017,"output_cost_per_token":0.000031,"cache_read_input_token_cost":0.000037},` +
		`"openrouter/qwen-flash":{"input_cost_per_token":0.000011},` +
		`"partner/Qwen-Flash":{"glory_billing_mode":"token","input_cost_per_token":0.000023},` +
		`"ledger-control":{"input_cost_per_token":0.003}}`
	newNode := func(store PriceSyncPublishStore) (*ModelPricingSyncService, *BillingService, *PricingService) {
		t.Helper()
		c := &config.Config{}
		c.Pricing.DataDir = t.TempDir()
		c.Pricing.OverrideFile = filepath.Join(c.Pricing.DataDir, "projection.json")
		require.NoError(t, os.WriteFile(filepath.Join(c.Pricing.DataDir, "model_pricing.json"), []byte(catalogJSON), 0600))
		p := NewPricingService(c, nil)
		t.Cleanup(p.Stop)
		svc := NewModelPricingSyncService(&ModelPricingSyncConfig{OverrideFile: c.Pricing.OverrideFile, LegacyOverrideFile: filepath.Join(c.Pricing.DataDir, "v1.json"), Store: store}, p, nil, nil)
		return svc, NewBillingService(c, p), p
	}

	// The revision an older build wrote: manual cards only, no native_cny
	// marker anywhere, and no catalog_withheld map.
	rates := func(in, out, read, write float64) map[string]float64 {
		return map[string]float64{
			"input_cost_per_token":            in,
			"output_cost_per_token":           out,
			"cache_read_input_token_cost":     read,
			"cache_creation_input_token_cost": write,
		}
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	card := PriceSyncQuote{Provider: "operator", Currency: "SITE", BillingMode: "token", SourceURL: "settings:pricing.cny_official", VerifiedAt: func() time.Time {
		v, err := time.Parse(time.RFC3339Nano, now)
		require.NoError(t, err)
		return v
	}()}
	quote := func(model string, in, out, read, write float64) PriceSyncQuote {
		q := card
		q.Model = model
		q.Rates = rates(in, out, read, write)
		q.Evidence = fmt.Sprintf("sha256:%064x", len(model))
		return q
	}
	entry := func(q PriceSyncQuote) map[string]any {
		row := map[string]any{"glory_billing_mode": q.BillingMode, "cny_official": true,
			"glory_price_source": map[string]any{"currency": q.Currency, "provider": q.Provider, "url": q.SourceURL, "evidence": q.Evidence}}
		for k, v := range q.Rates {
			row[k] = v
		}
		return row
	}
	verifiedQuote := PriceSyncQuote{Model: verified, Provider: "vendor", Currency: "CNY", BillingMode: "token",
		SourceURL: "https://vendor.invalid/cn", Evidence: "sha256:verified-legacy", VerifiedAt: card.VerifiedAt,
		Rates: rates(26e-6, 120e-6, 1.3e-6, 26e-6)}
	externalQuote := PriceSyncQuote{Model: externally, Provider: "external-file", Currency: "SITE", BillingMode: "token",
		SourceURL: "file:pricing.json", Evidence: "sha256:external-legacy", VerifiedAt: card.VerifiedAt,
		Rates: rates(9e-6, 19e-6, 9e-6, 9e-6)}
	legacy := map[string]any{
		"revision": "legacy-upgrade-revision",
		"settings": map[string]any{
			"enabled":    true,
			"source_url": cnyOfficialDefaultSourceURL,
			"manual_overrides": map[string]any{
				sku:      map[string]any{"input": 17, "output": 41, "cache_read": 2, "cache_write": 3},
				verified: map[string]any{"input": 17, "output": 41, "cache_read": 2, "cache_write": 3},
				resale:   map[string]any{"input": 9, "output": 19},
			},
		},
		"models": map[string]any{
			sku:        map[string]any{"mode": "manual", "effective": quote(sku, 17e-6, 41e-6, 2e-6, 3e-6)},
			verified:   map[string]any{"mode": "manual", "effective": quote(verified, 17e-6, 41e-6, 2e-6, 3e-6), "auto": verifiedQuote},
			resale:     map[string]any{"mode": "manual", "effective": quote(resale, 9e-6, 19e-6, 0, 0)},
			externally: map[string]any{"mode": "auto", "external": true, "effective": externalQuote},
		},
		"entries": map[string]any{
			sku:        entry(quote(sku, 17e-6, 41e-6, 2e-6, 3e-6)),
			verified:   entry(quote(verified, 17e-6, 41e-6, 2e-6, 3e-6)),
			resale:     entry(quote(resale, 9e-6, 19e-6, 0, 0)),
			externally: entry(externalQuote),
		},
	}
	raw, err := json.Marshal(legacy)
	require.NoError(t, err)
	store := &publishTestStore{raw: raw}

	s, billing, pricing := newNode(store)
	require.NoError(t, json.Unmarshal(store.raw, new(priceSyncRevision)))
	cfg := publishConfig(t, s)
	require.False(t, s.active.Models[sku].NativeCNY, "the fixture must reproduce a revision without the native marker")
	require.Nil(t, s.active.Models[sku].Auto)
	require.Empty(t, s.active.CatalogWithheld)
	before, err := billing.CalculateCost(sku, UsageTokens{InputTokens: 1_000_000, OutputTokens: 1_000_000}, 1)
	require.NoError(t, err)
	require.InDelta(t, 58.0, before.ActualCost, 1e-9, "the legacy card bills while it is in force")
	// A mixed-case namespaced key with its own catalog row is its own SKU
	// before the delete as well as after it.
	beforePartner, err := billing.CalculateCost(partner, UsageTokens{InputTokens: 1_000_000}, 1)
	require.NoError(t, err)
	require.InDelta(t, 23.0, beforePartner.ActualCost, 1e-9, "a mixed-case route bills its own row")

	// Upgrade + delete in one step. Nothing else touches the revision first.
	delete(cfg.ManualOverrides, sku)
	deleted, err := s.SavePublishedSettingsWithDeletions(ctx, cfg, []string{sku})
	require.NoError(t, err)
	require.NotContains(t, deleted.ManualOverrides, sku)
	require.NotContains(t, s.active.Models, sku)
	require.NotContains(t, s.active.Entries, sku)
	require.Equal(t, priceSyncCatalogWithheldReason, s.active.CatalogWithheld[sku],
		"a legacy card without the native marker still withholds on deletion")
	require.Nil(t, pricing.GetModelPricing(sku), "the same-named catalog row must not stay installed")
	require.Nil(t, pricing.GetIdentifiedModelPricing(sku),
		"the deterministic lookup must not resolve the withheld SKU through its dated sibling row")

	// The sibling SKU is a different identity and keeps its own price: only the
	// withheld request name is refused, not the whole base name's family.
	sibling, siblingErr := billing.CalculateCost("qwen-flash-20250728",
		UsageTokens{InputTokens: 1_000_000, OutputTokens: 1_000_000, CacheReadTokens: 1_000_000}, 1)
	require.NoError(t, siblingErr, "a sibling row must keep billing under its own name")
	require.InDelta(t, 85.0, sibling.ActualCost, 1e-9)

	// An explicit group card is an operator price, not a catalog row: the
	// withholding only refuses the managed catalog lookup, so the group card
	// keeps selling the SKU.
	groupIn, groupOut := 0.00005, 0.00007
	group := &Group{ID: 7, Name: "qwen-flash-group", Platform: "qwen", RateMultiplier: 1,
		ModelPricing: []ChannelModelPricing{{Models: []string{sku}, InputPrice: &groupIn, OutputPrice: &groupOut}}}
	resolver := NewModelPricingResolver(nil, billing)
	resolved := resolver.Resolve(ctx, PricingInput{Model: sku, Group: group})
	require.Equal(t, PricingSourceGroup, resolved.Source)
	groupCost, err := billing.CalculateCostUnified(CostInput{
		Ctx: ctx, Model: sku, Group: group, Tokens: UsageTokens{InputTokens: 1_000_000, OutputTokens: 1_000_000},
		RequestCount: 1, RateMultiplier: 1, Resolver: resolver, Resolved: resolved,
	})
	require.NoError(t, err, "an explicit group card is not a catalog row and keeps pricing")
	require.InDelta(t, 120.0, groupCost.ActualCost, 1e-9)

	peer, peerBilling, peerPricing := newNode(store)
	peerCfg, err := peer.PublishedSettings(ctx)
	require.NoError(t, err)
	require.Equal(t, deleted.Revision, peerCfg.Revision, "a fresh node replays the same revision")
	for name, node := range map[string]*struct {
		billing *BillingService
		pricing *PricingService
	}{"publisher": {billing, pricing}, "fresh": {peerBilling, peerPricing}} {
		require.Nil(t, node.pricing.GetModelPricing(sku), name)
		require.Nil(t, node.pricing.GetIdentifiedModelPricing(sku), name)
		// The transport-prefixed form of the same SKU keeps failing closed: the
		// prefix is not a different identity, only a `models/` spelling.
		require.Nil(t, node.pricing.GetModelPricing("models/"+sku), name)
		require.Nil(t, node.pricing.GetIdentifiedModelPricing("models/"+sku), name)
		// A resale route that shares the base name but carries its own operator
		// card is a separate SKU and must keep billing from that card.
		require.NotNil(t, node.pricing.GetModelPricing(resale), name)
		require.NotNil(t, node.pricing.GetIdentifiedModelPricing(resale), name)
		resaleCost, resaleErr := node.billing.CalculateCost(resale, UsageTokens{InputTokens: 1_000_000}, 1)
		require.NoError(t, resaleErr, "%s must keep the resale route's own operator card billable", name)
		require.InDelta(t, 9.0, resaleCost.ActualCost, 1e-9, name)
		// The mixed-case route stores its own catalog row verbatim; folding the
		// request key before checking ownership would refuse a SKU the catalog
		// still sells.
		require.NotNil(t, node.pricing.GetModelPricing(partner), name)
		require.NotNil(t, node.pricing.GetIdentifiedModelPricing(partner), name)
		partnerCost, partnerErr := node.billing.CalculateCost(partner, UsageTokens{InputTokens: 1_000_000}, 1)
		require.NoError(t, partnerErr, "%s must keep the mixed-case route's own row billable", name)
		require.InDelta(t, 23.0, partnerCost.ActualCost, 1e-9, name)
		for _, usage := range []UsageTokens{
			{InputTokens: 1_000_000},
			{OutputTokens: 1_000_000},
			{CacheReadTokens: 1_000_000},
		} {
			cost, billErr := node.billing.CalculateCost(sku, usage, 1)
			require.Error(t, billErr, "%s must fail closed for %+v", name, usage)
			require.Nil(t, cost, name)
			prefixedCost, prefixedErr := node.billing.CalculateCost("models/"+sku, usage, 1)
			require.Error(t, prefixedErr, "%s must fail closed for models/%s %+v", name, sku, usage)
			require.Nil(t, prefixedCost, name)
		}
	}

	// A legacy card whose SKU still has a verified automatic quote hands the
	// SKU to that quote instead of withholding it.
	cfg = publishConfig(t, s)
	delete(cfg.ManualOverrides, verified)
	_, err = s.SavePublishedSettingsWithDeletions(ctx, cfg, []string{verified})
	require.NoError(t, err)
	_, withheld := s.active.CatalogWithheld[verified]
	require.False(t, withheld, "a verified automatic quote keeps the SKU billable")
	require.NotNil(t, s.active.Models[verified].Auto)
	fallback, err := billing.CalculateCost(verified, UsageTokens{InputTokens: 1_000_000}, 1)
	require.NoError(t, err)
	require.InDelta(t, 26.0, fallback.ActualCost, 1e-9)

	// A resale route is not Alibaba's own SKU: the delete branch must not bind
	// it to the native policy, so its own catalog row keeps billing.
	cfg = publishConfig(t, s)
	delete(cfg.ManualOverrides, resale)
	_, err = s.SavePublishedSettingsWithDeletions(ctx, cfg, []string{resale})
	require.NoError(t, err)
	_, withheld = s.active.CatalogWithheld[resale]
	require.False(t, withheld, "a namespaced resale route is not a native CNY SKU")
	resaleCost, err := billing.CalculateCost(resale, UsageTokens{InputTokens: 1_000_000}, 1)
	require.NoError(t, err, "a resale route keeps its own catalog row billable")
	require.InDelta(t, 11.0, resaleCost.ActualCost, 1e-9)

	// Unrelated controls: the external row and the untouched catalog SKU.
	external, err := billing.CalculateCost(externally, UsageTokens{InputTokens: 1_000_000}, 1)
	require.NoError(t, err)
	require.InDelta(t, 9.0, external.ActualCost, 1e-9)
	control, err := billing.CalculateCost("ledger-control", UsageTokens{InputTokens: 1_000_000}, 1)
	require.NoError(t, err)
	require.InDelta(t, 3000.0, control.ActualCost, 1e-9)

	// Only a new verified quote releases the tombstone.
	publishSupply(s, publishQuote(sku, 41, 26, "verified-after-legacy-deletion"))
	_, err = s.Sync(ctx)
	require.NoError(t, err)
	_, stillWithheld := s.active.CatalogWithheld[sku]
	require.False(t, stillWithheld, "a verified quote clears the tombstone")
	require.NotNil(t, s.active.Models[sku].Auto)
	recovered, err := billing.CalculateCost(sku, UsageTokens{InputTokens: 1_000_000}, 1)
	require.NoError(t, err)
	require.InDelta(t, 26.0, recovered.ActualCost, 1e-9)
}

// The withholding predicate reads the same identity. A revision written before
// the native flag existed can store an automatic row (Mode=auto) with no quote
// and no marker at all — the row a collected sync leaves when the document had
// no exact tariff. Without the name fallback the predicate would call it
// foreign and a catalog rebuild would bill the same-named row again.
func TestPriceSyncWithheldModelRecognizesLegacyAutoRowWithoutNativeFlag(t *testing.T) {
	h := &priceSyncRevision{Settings: CNYOfficialPricingSettings{ManualOverrides: map[string]CNYOfficialManualPrice{}},
		Models: map[string]*priceSyncModel{
			"qwen-flash":                {Mode: "auto"},
			"qwen-doc-turbo":            {Mode: "auto"},
			"qwen-hosted/foreign-route": {Mode: "auto"},
			"unknown-vendor-model":      {Mode: "auto"},
			"qwen-max":                  {Mode: "auto", NativeCNY: true},
			"qwen-long":                 {Mode: "manual", Effective: &PriceSyncQuote{Model: "qwen-long"}},
			"external-route":            {Mode: "auto", External: true},
			"legacy-qwen-route":         {Mode: "auto", LegacyAuto: true},
		}}
	withheld := priceSyncWithheldCatalogRows(h)
	require.True(t, withheld["qwen-flash"], "a documented Beijing SKU is native by name")
	require.True(t, withheld["qwen-doc-turbo"], "an industry SKU in the captured catalogue is native by name")
	require.True(t, withheld["qwen-max"], "an explicitly marked native row keeps its own decision")
	require.False(t, withheld["qwen-hosted/foreign-route"], "a namespaced resale route is not native")
	require.False(t, withheld["unknown-vendor-model"], "an unknown name is not bound to the native policy")
	require.False(t, withheld["qwen-long"], "a row with an effective price stays billable")
	require.False(t, withheld["external-route"], "an external row keeps its own precedence")
	require.False(t, withheld["legacy-qwen-route"], "a legacy-quarantined row keeps its import projection")
}

// The lookup side of the same identity rule. Withholding is keyed on the SKU's
// own name, so a namespaced resale key that carries its own row must still
// price, while the native name and its transport prefix stay fail-closed even
// when a dated sibling row is installed.
func TestPriceSyncWithheldLookupKeepsNamespacedResaleKey(t *testing.T) {
	c := &config.Config{}
	c.Pricing.DataDir = t.TempDir()
	p := NewPricingService(c, nil)
	t.Cleanup(p.Stop)
	p.mu.Lock()
	p.pricingData = map[string]*LiteLLMModelPricing{
		"qwen-flash":            {InputCostPerToken: 0.000079, OutputCostPerToken: 0.000047, CacheReadInputTokenCost: 0.000071},
		"qwen-flash-20250728":   {InputCostPerToken: 0.000017, OutputCostPerToken: 0.000031, CacheReadInputTokenCost: 0.000037},
		"openrouter/qwen-flash": {InputCostPerToken: 0.000011},
		"partner/Qwen-Flash":    {GloryBillingMode: BillingModeToken, InputCostPerToken: 0.000023},
	}
	p.withheldCatalogRows = map[string]bool{"qwen-flash": true}
	p.mu.Unlock()

	// The withheld native name and its transport prefix resolve to nothing: the
	// dated sibling carries the same base name and must not be lent out.
	require.Nil(t, p.GetModelPricing("qwen-flash"))
	require.Nil(t, p.GetIdentifiedModelPricing("qwen-flash"))
	require.Nil(t, p.GetModelPricing("models/qwen-flash"))
	require.Nil(t, p.GetIdentifiedModelPricing("models/qwen-flash"))

	// A distinct SKU that happens to share the base name keeps its own row.
	resale := p.GetModelPricing("openrouter/qwen-flash")
	require.NotNil(t, resale, "a namespaced resale key with its own row keeps pricing")
	require.InDelta(t, 0.000011, resale.InputCostPerToken, 1e-12)
	require.NotNil(t, p.GetIdentifiedModelPricing("openrouter/qwen-flash"))

	// Without a row of its own the same namespaced key has no price to fall
	// back to: its last segment is the withheld native SKU, so the lookup must
	// not lend it the dated sibling's tariff.
	p.mu.Lock()
	delete(p.pricingData, "openrouter/qwen-flash")
	p.mu.Unlock()
	require.Nil(t, p.GetModelPricing("openrouter/qwen-flash"),
		"a resale key without its own row must not borrow the withheld native SKU's sibling")
	require.Nil(t, p.GetIdentifiedModelPricing("openrouter/qwen-flash"))

	// An unrelated sibling keeps billing under its own name.
	sibling := p.GetModelPricing("qwen-flash-20250728")
	require.NotNil(t, sibling)
	require.InDelta(t, 0.000017, sibling.InputCostPerToken, 1e-12)

	// Ownership is decided on the request key as the catalog stores it. A row
	// published under `partner/Qwen-Flash` is this key's own price; folding the
	// name before the check would report "no own row" and withhold it.
	mixed := p.GetModelPricing("partner/Qwen-Flash")
	require.NotNil(t, mixed, "a mixed-case namespaced key with its own row keeps pricing")
	require.InDelta(t, 0.000023, mixed.InputCostPerToken, 1e-12)
	require.NotNil(t, p.GetIdentifiedModelPricing("partner/Qwen-Flash"))

	// The `models/` spelling is still a transport prefix, not an identity, and
	// mixed case does not change that.
	require.Nil(t, p.GetModelPricing("models/partner/Qwen-Flash"))
	require.Nil(t, p.GetIdentifiedModelPricing("models/partner/Qwen-Flash"))

	// Ownership also accepts the folded spelling: a catalog that publishes the
	// route in lower case must still answer a mixed-case request for it.
	p.mu.Lock()
	delete(p.pricingData, "partner/Qwen-Flash")
	p.pricingData["partner/qwen-flash"] = &LiteLLMModelPricing{GloryBillingMode: BillingModeToken, InputCostPerToken: 0.000023}
	p.mu.Unlock()
	folded := p.GetModelPricing("partner/Qwen-Flash")
	require.NotNil(t, folded, "a row stored in lower case still belongs to the mixed-case key")
	require.InDelta(t, 0.000023, folded.InputCostPerToken, 1e-12)
	require.NotNil(t, p.GetIdentifiedModelPricing("partner/Qwen-Flash"))

	// Without a row under either spelling the mixed-case key binds to the
	// withheld native SKU through its last segment and stays fail-closed.
	p.mu.Lock()
	delete(p.pricingData, "partner/qwen-flash")
	p.mu.Unlock()
	require.Nil(t, p.GetModelPricing("partner/Qwen-Flash"),
		"a mixed-case key without its own row must not borrow the withheld sibling")
	require.Nil(t, p.GetIdentifiedModelPricing("partner/Qwen-Flash"))
}
