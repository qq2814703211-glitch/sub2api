package service

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

// An explicit manual deletion removes the card and its projection, but the base
// catalog still ships a same-named row. Deleting the model entry as well made
// the earlier withholding decision unreadable — withholding was rebuilt from
// h.Models — so the next catalog install put the qwen-flash row back and a
// million input tokens billed at the catalog rate with err=nil. The decision
// therefore has to live on the revision itself, outside Models.
func TestPriceSyncDeletedManualKeepsCatalogWithheld(t *testing.T) {
	ctx := context.Background()
	const sku = "qwen-flash"
	// Same-named base catalog rows for the SKU under test, the untouchable
	// control, and the two industry rows that carry verified CNY quotes.
	const catalogJSON = `{"qwen-flash":{"mode":"chat","litellm_provider":"dashscope","input_cost_per_token":0.000079},` +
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
	f := &officialFixtureFetcher{count: map[string]int{}, bodies: map[string][]byte{
		modelPricingSyncRegistryURL: officialFixture(t, "../price_sync_v2_models-dev.json"),
		cnyOfficialDefaultSourceURL: officialFixture(t, "../llm-metadata-all.json"),
		officialAliyunURL:           officialFixture(t, "aliyun-current.mdx"),
		officialAliyunCacheURL:      officialFixture(t, "aliyun-context-cache.mdx"),
	}}
	store := &publishTestStore{}
	s, billing, pricing := newNode(store)
	cfg := publishConfig(t, s)
	cfg.Enabled = true
	cfg.ManualOverrides["manual-kept"] = publishManual(t, `{"input":13,"output":68}`)
	publishSet(t, s, cfg)
	s.cfg.Collector, s.fetcher = collectPriceSyncV2, f
	_, err := s.Sync(ctx)
	require.NoError(t, err)

	// qwen-flash documents both an explicit 10% and an implicit 20% hit price,
	// so the sync publishes no managed quote for it. That state is the first
	// withholding: the same-named catalog row must not bill.
	m := s.active.Models[sku]
	require.True(t, m.NativeCNY)
	require.Nil(t, m.Auto)
	require.Nil(t, m.Effective)
	require.Contains(t, m.Issue, "explicit hit 10%")
	require.NotContains(t, s.active.CatalogWithheld, sku, "a model row that still exists is withheld by the row predicate, not a tombstone")
	require.Nil(t, pricing.GetModelPricing(sku))
	for _, usage := range []UsageTokens{
		{InputTokens: 1_000_000},
		{OutputTokens: 1_000_000},
		{CacheReadTokens: 1_000_000},
	} {
		cost, billErr := billing.CalculateCost(sku, usage, 1)
		require.Error(t, billErr, "billing must fail closed for %+v", usage)
		require.Nil(t, cost)
	}

	// An operator card is an independent selling price and outranks the
	// withholding: it bills 17/41 per million while the tombstone stays.
	cfg = publishConfig(t, s)
	cfg.ManualOverrides[sku] = publishManual(t, `{"input":17,"output":41,"cache_read":2,"cache_write":3}`)
	publishSet(t, s, cfg)
	require.NotContains(t, s.active.CatalogWithheld, sku, "a card is not a withholding, so no tombstone is written")
	manual, manualErr := billing.CalculateCost(sku, UsageTokens{InputTokens: 1_000_000, OutputTokens: 1_000_000}, 1)
	require.NoError(t, manualErr)
	require.InDelta(t, 58.0, manual.ActualCost, 1e-9)

	// Explicit deletion: the card and its projection go, and because the SKU
	// has no verified automatic quote the catalog row must not come back.
	cfg = publishConfig(t, s)
	delete(cfg.ManualOverrides, sku)
	deleted, err := s.SavePublishedSettingsWithDeletions(ctx, cfg, []string{sku})
	require.NoError(t, err)
	require.NotContains(t, deleted.ManualOverrides, sku)
	require.NotContains(t, s.active.Models, sku)
	require.NotContains(t, s.active.Entries, sku)
	require.Equal(t, priceSyncCatalogWithheldReason, s.active.CatalogWithheld[sku], "the tombstone outlives the model row")
	require.Nil(t, pricing.GetModelPricing(sku), "the catalog row must not be reinstalled")
	for _, usage := range []UsageTokens{
		{InputTokens: 1_000_000},
		{OutputTokens: 1_000_000},
		{CacheReadTokens: 1_000_000},
	} {
		cost, billErr := billing.CalculateCost(sku, usage, 1)
		require.Error(t, billErr, "deletion must not restore the catalog row for %+v", usage)
		require.Nil(t, cost)
	}

	// Positive controls: the unrelated catalog SKU and the surviving manual
	// card keep their own prices.
	control, err := billing.CalculateCost("ledger-control", UsageTokens{InputTokens: 1_000_000}, 1)
	require.NoError(t, err)
	require.InDelta(t, 3000.0, control.ActualCost, 1e-9)
	kept, err := billing.CalculateCost("manual-kept", UsageTokens{InputTokens: 1_000_000, OutputTokens: 1_000_000}, 1)
	require.NoError(t, err)
	require.InDelta(t, 81.0, kept.ActualCost, 1e-9)

	// A fresh node replaying the committed revision reaches the same verdict
	// without refetching anything.
	peer, peerBilling, peerPricing := newNode(store)
	peer.cfg.Collector = func(context.Context, modelPricingSyncFetcher, string, *CNYOfficialPricingSettings) (PriceSyncCollection, error) {
		t.Fatal("a fresh node replaying a committed revision must not re-collect")
		return PriceSyncCollection{}, nil
	}
	peerCfg, err := peer.PublishedSettings(ctx)
	require.NoError(t, err)
	require.Equal(t, deleted.Revision, peerCfg.Revision)
	require.Equal(t, priceSyncCatalogWithheldReason, peer.active.CatalogWithheld[sku])
	require.Nil(t, peerPricing.GetModelPricing(sku))
	peerCost, peerErr := peerBilling.CalculateCost(sku, UsageTokens{InputTokens: 1_000_000}, 1)
	require.Error(t, peerErr, "a fresh node must not bill the catalog row after the deletion")
	require.Nil(t, peerCost)

	// A verified automatic quote releases the withholding: publishing the
	// explicit-only cache document republishes qwen-flash at the documented
	// 0.15/1.5 per million token with a 0.015 hit rate.
	verified := publishQuote(sku, 41, 26, "verified-after-deletion")
	publishSupply(s, verified)
	_, err = s.Sync(ctx)
	require.NoError(t, err)
	_, stillWithheld := s.active.CatalogWithheld[sku]
	require.False(t, stillWithheld, "a verified quote clears the tombstone")
	require.NotNil(t, s.active.Models[sku].Auto)
	require.NotNil(t, pricing.GetModelPricing(sku))
	restored, err := billing.CalculateCost(sku, UsageTokens{InputTokens: 1_000_000}, 1)
	require.NoError(t, err)
	require.InDelta(t, 26.0, restored.ActualCost, 1e-9)
}

// Deleting an operator card is not the same as deleting the SKU's only price:
// when the SKU still has a verified automatic quote, the automatic tariff takes
// over in the same revision. Only the SKUs left with no managed price at all
// are withheld from the base catalog.
func TestPriceSyncDeletedManualFallsBackToVerifiedAutoQuote(t *testing.T) {
	ctx := context.Background()
	s, billing := publishFixture(t, &publishTestStore{})
	cfg := publishConfig(t, s)
	cfg.Enabled = true
	publishSet(t, s, cfg)
	publishSupply(s, publishQuote(publishModel, 120, 52, "verified"))
	_, err := s.Sync(ctx)
	require.NoError(t, err)
	require.NotNil(t, s.active.Models[publishModel].Auto)

	cfg = publishConfig(t, s)
	cfg.ManualOverrides[publishModel] = publishManual(t, `{"input":13,"output":68,"cache_read":1.3,"cache_write":13,"cache_write_1h":26}`)
	cfg = publishSet(t, s, cfg)
	require.Equal(t, "manual", s.active.Models[publishModel].Mode)
	publishMeasure(t, billing, publishModel, 68, 26)

	delete(cfg.ManualOverrides, publishModel)
	saved, err := s.SavePublishedSettingsWithDeletions(ctx, cfg, []string{publishModel})
	require.NoError(t, err)
	require.NotContains(t, saved.ManualOverrides, publishModel)
	_, withheld := s.active.CatalogWithheld[publishModel]
	require.False(t, withheld, "a verified auto quote keeps the SKU billable")
	m := s.active.Models[publishModel]
	require.Equal(t, "auto", m.Mode)
	require.NotNil(t, m.Auto, "the deletion falls back to the verified automatic quote")
	require.NotNil(t, m.Effective)
	require.NotEmpty(t, s.active.Entries[publishModel])
	require.NotNil(t, s.pricing.GetModelPricing(publishModel))
	publishMeasure(t, billing, publishModel, 120, 52)
}

func TestPriceSyncManualRemovalUsesVerifiedQuoteAndWithholding(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		explicit bool
		withheld bool
	}{
		{name: "delete-after-outage", explicit: true},
		{name: "restore-after-outage"},
		{name: "delete-with-tombstone", explicit: true, withheld: true},
		{name: "restore-with-tombstone", withheld: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &publishTestStore{}
			s, billing := publishFixture(t, store)
			cfg := publishConfig(t, s)
			cfg.Enabled = true
			cfg.ManualOverrides[publishModel] = publishManual(t, `{"input":13,"output":68,"cache_write_1h":26}`)
			publishSet(t, s, cfg)
			publishSupply(s, publishQuote(publishModel, 120, 52, "verified after manual card"))
			_, err := s.Sync(ctx)
			require.NoError(t, err)
			before := s.active.Models[publishModel]
			require.NotNil(t, before.Auto)
			publishMeasure(t, billing, publishModel, 68, 26)

			if tc.withheld {
				_, err = s.publish(ctx, func(h *priceSyncRevision) (bool, error) {
					return h.withhold("Kimi-K3.1-Pro-HighSpeed"), nil
				})
				require.NoError(t, err)
			} else {
				s.cfg.Collector = func(context.Context, modelPricingSyncFetcher, string, *CNYOfficialPricingSettings) (PriceSyncCollection, error) {
					return PriceSyncCollection{SourceErrors: map[string]string{"basellm": "fixture fetch timeout"}}, nil
				}
				report, err := s.SyncModels(ctx, &PriceSyncRequest{Models: []string{publishModel}})
				require.NoError(t, err)
				require.Len(t, report.Results, 1)
				require.Equal(t, priceSyncStatusFailed, report.Results[0].Status)
				require.Equal(t, 1, report.Totals.Failed)
				require.Contains(t, report.Results[0].Message, "basellm: fixture fetch timeout")
				require.Equal(t, before.Auto, s.active.Models[publishModel].Auto)
				require.Equal(t, before.Effective, s.active.Models[publishModel].Effective)
				publishMeasure(t, billing, publishModel, 68, 26)
			}

			cfg = publishConfig(t, s)
			delete(cfg.ManualOverrides, publishModel)
			var deleted []string
			if tc.explicit {
				deleted = []string{publishModel}
			}
			saved, err := s.SavePublishedSettingsWithDeletions(ctx, cfg, deleted)
			if tc.withheld && !tc.explicit {
				require.ErrorIs(t, err, ErrPriceSyncConflict)
				require.Equal(t, cfg.Revision, publishConfig(t, s).Revision)
				publishMeasure(t, billing, publishModel, 68, 26)
				return
			}
			require.NoError(t, err)
			require.NotContains(t, saved.ManualOverrides, publishModel)
			peer, peerBilling := publishFixture(t, store)
			require.Equal(t, saved.Revision, publishConfig(t, peer).Revision)
			if tc.withheld {
				require.Equal(t, map[string]string{"Kimi-K3.1-Pro-HighSpeed": priceSyncCatalogWithheldReason}, peer.active.CatalogWithheld)
				require.NotContains(t, peer.active.Entries, publishModel)
				for _, node := range []*BillingService{billing, peerBilling} {
					_, err = node.CalculateCost(publishModel, UsageTokens{OutputTokens: 1_000_000}, 1)
					require.ErrorContains(t, err, "pricing not found")
				}
				return
			}
			require.Empty(t, peer.active.CatalogWithheld)
			publishMeasure(t, billing, publishModel, 120, 52)
			publishMeasure(t, peerBilling, publishModel, 120, 52)
		})
	}
}

// An operator card created before the first automatic collection has no
// collected identity: the revision builds its model row from the card alone, so
// nothing marked the SKU as native CNY. Removing that card then deleted the row
// without a tombstone, and the same-named base catalog row (a foreign-currency
// price a CNY policy must never settle) billed input, output and cache hits
// again — with no sync involved, so waiting for the next round would not have
// helped. The native policy is a property of the SKU, not of the collection.
func TestPriceSyncManualCardBeforeFirstSyncKeepsCatalogWithheld(t *testing.T) {
	ctx := context.Background()
	const sku = "qwen-flash"
	// The catalog row is what used to bill: input 79, output 47 and cache read
	// 71 per million tokens are this fixture's identifying values, not prices.
	const catalogJSON = `{"qwen-flash":{"mode":"chat","litellm_provider":"dashscope","input_cost_per_token":0.000079,"output_cost_per_token":0.000047,"cache_read_input_token_cost":0.000071},` +
		`"qwen-hosted/foreign-route":{"input_cost_per_token":0.000011},` +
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
	store := &publishTestStore{}
	s, billing, pricing := newNode(store)

	// The card is the first thing this service ever sees; no Sync has run.
	cfg := publishConfig(t, s)
	cfg.Enabled = true
	cfg.ManualOverrides[sku] = publishManual(t, `{"input":17,"output":41,"cache_read":2,"cache_write":3}`)
	cfg.ManualOverrides["qwen-hosted/foreign-route"] = publishManual(t, `{"input":9,"output":19}`)
	publishSet(t, s, cfg)
	require.True(t, s.active.Models[sku].NativeCNY, "a documented Beijing SKU is native CNY before any collection")
	require.False(t, s.active.Models["qwen-hosted/foreign-route"].NativeCNY, "a namespaced resale route is not Alibaba's own SKU")
	manual, err := billing.CalculateCost(sku, UsageTokens{InputTokens: 1_000_000, OutputTokens: 1_000_000}, 1)
	require.NoError(t, err)
	require.InDelta(t, 58.0, manual.ActualCost, 1e-9)

	// Explicit deletion: no verified automatic quote exists, so the decision is
	// the withholding tombstone, not a fallback to the catalog row.
	cfg = publishConfig(t, s)
	delete(cfg.ManualOverrides, sku)
	deleted, err := s.SavePublishedSettingsWithDeletions(ctx, cfg, []string{sku})
	require.NoError(t, err)
	require.NotContains(t, deleted.ManualOverrides, sku)
	require.NotContains(t, s.active.Models, sku)
	require.NotContains(t, s.active.Entries, sku)
	require.Equal(t, priceSyncCatalogWithheldReason, s.active.CatalogWithheld[sku])
	require.Nil(t, pricing.GetModelPricing(sku), "the catalog row must not stay installed")
	peer, peerBilling, peerPricing := newNode(store)
	peerCfg, err := peer.PublishedSettings(ctx)
	require.NoError(t, err)
	require.Equal(t, deleted.Revision, peerCfg.Revision, "a fresh node must replay the same revision")

	for name, node := range map[string]*struct {
		billing *BillingService
		pricing *PricingService
	}{"publisher": {billing, pricing}, "fresh": {peerBilling, peerPricing}} {
		require.Nil(t, node.pricing.GetModelPricing(sku), name)
		for _, usage := range []UsageTokens{
			{InputTokens: 1_000_000},
			{OutputTokens: 1_000_000},
			{CacheReadTokens: 1_000_000},
		} {
			cost, billErr := node.billing.CalculateCost(sku, usage, 1)
			require.Error(t, billErr, "%s must fail closed for %+v", name, usage)
			require.Nil(t, cost, name)
		}
	}

	// Positive controls: the unrelated catalog SKU and a foreign resale card
	// keep their own prices.
	control, err := billing.CalculateCost("ledger-control", UsageTokens{InputTokens: 1_000_000}, 1)
	require.NoError(t, err)
	require.InDelta(t, 3000.0, control.ActualCost, 1e-9)
	foreign, err := billing.CalculateCost("qwen-hosted/foreign-route", UsageTokens{InputTokens: 1_000_000, OutputTokens: 1_000_000}, 1)
	require.NoError(t, err)
	require.InDelta(t, 28.0, foreign.ActualCost, 1e-9)

	// Only a verified automatic quote may release the tombstone.
	publishSupply(s, publishQuote(sku, 41, 26, "verified-after-manual-before-sync"))
	_, err = s.Sync(ctx)
	require.NoError(t, err)
	_, stillWithheld := s.active.CatalogWithheld[sku]
	require.False(t, stillWithheld)
	require.NotNil(t, s.active.Models[sku].Auto)
	recovered, err := billing.CalculateCost(sku, UsageTokens{InputTokens: 1_000_000}, 1)
	require.NoError(t, err)
	require.InDelta(t, 26.0, recovered.ActualCost, 1e-9)
}

// A first-party document that proves the managed single-rate tariff wrong also
// refutes the automatic quote it was derived from. While an operator card was
// selling the SKU that refutation only retired the projection, leaving Auto in
// place; deleting the card then restored the disproved price and cache hits
// settled at the stale rate again. The card keeps billing during the conflict,
// the automatic quote loses its restoration right, and only a new verified
// quote republishes it.
func TestPriceSyncContradictionDuringManualCardRetiresAuto(t *testing.T) {
	ctx := context.Background()
	const sku, sibling = "qwen3.7-plus", "qwen-long"
	original := string(officialFixture(t, "aliyun-context-cache.mdx"))
	// Offline positive control: publish a single implicit-only hit rate first by
	// removing this SKU from the explicit list.
	initial := strings.Replace(original, "千问 Plus：qwen3.7-plus、qwen3.7-plus-2026-05-26", "千问 Plus：qwen3.7-plus-2026-05-26", 1)
	require.NotEqual(t, original, initial)
	f := &officialFixtureFetcher{count: map[string]int{}, bodies: map[string][]byte{
		modelPricingSyncRegistryURL: officialFixture(t, "../price_sync_v2_models-dev.json"),
		cnyOfficialDefaultSourceURL: officialFixture(t, "../llm-metadata-all.json"),
		officialAliyunURL:           officialFixture(t, "aliyun-current.mdx"),
		officialAliyunCacheURL:      []byte(initial),
	}}
	store := &publishTestStore{}
	s, billing := publishFixture(t, store)
	cfg := publishConfig(t, s)
	cfg.Enabled = true
	publishSet(t, s, cfg)
	s.cfg.Collector, s.fetcher = collectPriceSyncV2, f
	_, err := s.Sync(ctx)
	require.NoError(t, err)
	require.NotNil(t, s.active.Models[sku].Auto)
	usage := UsageTokens{InputTokens: 1024, CacheReadTokens: 10000}
	before, err := billing.CalculateCost(sku, usage, 1)
	require.NoError(t, err)
	require.InDelta(t, .004, before.CacheReadCost, 1e-12)

	// The operator card supersedes the automatic quote for selling...
	cfg = publishConfig(t, s)
	cfg.ManualOverrides[sku] = publishManual(t, `{"input":17,"output":41,"cache_read":2,"cache_write":3}`)
	publishSet(t, s, cfg)
	require.Equal(t, "manual", s.active.Models[sku].Mode)

	// ...and the real document then disproves the automatic one underneath it.
	f.bodies[officialAliyunCacheURL] = []byte(original)
	_, err = s.Sync(ctx)
	require.NoError(t, err)
	m := s.active.Models[sku]
	require.Contains(t, m.Issue, "explicit hit 10%")
	require.Contains(t, m.Issue, "implicit hit 20%")
	require.Equal(t, "manual", m.Mode)
	require.Nil(t, m.Auto, "a disproved automatic quote may not wait for the card to be deleted")
	card, err := billing.CalculateCost(sku, usage, 1)
	require.NoError(t, err)
	require.InDelta(t, .02, card.CacheReadCost, 1e-12)
	require.NotEmpty(t, s.active.Entries[sibling], "an unrelated verified SKU keeps billing")

	// Deleting the card must not resurrect the refuted price.
	cfg = publishConfig(t, s)
	delete(cfg.ManualOverrides, sku)
	deleted, err := s.SavePublishedSettingsWithDeletions(ctx, cfg, []string{sku})
	require.NoError(t, err)
	require.NotContains(t, deleted.ManualOverrides, sku)
	require.Equal(t, priceSyncCatalogWithheldReason, s.active.CatalogWithheld[sku])
	peer, peerBilling := publishFixture(t, store)
	peerCfg, err := peer.PublishedSettings(ctx)
	require.NoError(t, err)
	require.Equal(t, deleted.Revision, peerCfg.Revision)
	for name, node := range map[string]*BillingService{"publisher": billing, "fresh": peerBilling} {
		for _, u := range []UsageTokens{{InputTokens: 1_000_000}, {OutputTokens: 1_000_000}, {CacheReadTokens: 1_000_000}} {
			cost, billErr := node.CalculateCost(sku, u, 1)
			require.Error(t, billErr, "%s must fail closed for %+v", name, u)
			require.Nil(t, cost, name)
		}
	}

	// A new verified quote is the only way back.
	publishSupply(s, publishQuote(sku, 41, 26, "verified-after-contradiction"))
	_, err = s.Sync(ctx)
	require.NoError(t, err)
	_, withheld := s.active.CatalogWithheld[sku]
	require.False(t, withheld, "a verified quote clears the tombstone")
	require.NotNil(t, s.active.Models[sku].Auto)
	recovered, err := billing.CalculateCost(sku, UsageTokens{InputTokens: 1_000_000}, 1)
	require.NoError(t, err)
	require.InDelta(t, 26.0, recovered.ActualCost, 1e-9)
}

// The retirement above must not depend on which SKU carries the conflict. Both
// the 千问 Flash family row and the 千问 Doc / 数据挖掘 row document an explicit
// 10% hit and an implicit 20% hit, and an operator card can be in force for
// either one. A surviving Auto is what let a card deletion restore a refuted
// price, so each SKU has to lose it for the same reason.
//
// The list edits here are offline positive controls: dropping the SKU from the
// explicit list leaves the implicit 20% clause as the only documented rate, so
// the first sync publishes a quote. Restoring the untouched fixture reintroduces
// the second rate and turns the row into a documented conflict.
func TestPriceSyncContradictionDuringManualCardCoversDocumentedSKUs(t *testing.T) {
	original := string(officialFixture(t, "aliyun-context-cache.mdx"))
	for _, tc := range []struct {
		sku, explicitLine, withoutSKU string
	}{
		{
			sku:          "qwen-flash",
			explicitLine: "千问 Flash：qwen3.8-flash、qwen3.7-flash、qwen3.7-flash-2026-07-15、qwen3.6-flash、qwen3.5-flash、qwen-flash",
			withoutSKU:   "千问 Flash：qwen3.8-flash、qwen3.7-flash、qwen3.7-flash-2026-07-15、qwen3.6-flash、qwen3.5-flash",
		},
		{
			// The industry row is listed on a line of its own, so the whole
			// line goes: an empty 千问 Doc list is a malformed document.
			sku:          "qwen-doc-turbo",
			explicitLine: "    千问 Doc：qwen-doc-turbo\n",
			withoutSKU:   "",
		},
	} {
		t.Run(tc.sku, func(t *testing.T) {
			ctx := context.Background()
			initial := strings.Replace(original, tc.explicitLine, tc.withoutSKU, 1)
			require.NotEqual(t, original, initial, "the offline control must actually change the document")
			f := &officialFixtureFetcher{count: map[string]int{}, bodies: map[string][]byte{
				modelPricingSyncRegistryURL: officialFixture(t, "../price_sync_v2_models-dev.json"),
				cnyOfficialDefaultSourceURL: officialFixture(t, "../llm-metadata-all.json"),
				officialAliyunURL:           officialFixture(t, "aliyun-current.mdx"),
				officialAliyunCacheURL:      []byte(initial),
			}}
			store := &publishTestStore{}
			s, billing := publishFixture(t, store)
			cfg := publishConfig(t, s)
			cfg.Enabled = true
			publishSet(t, s, cfg)
			s.cfg.Collector, s.fetcher = collectPriceSyncV2, f
			_, err := s.Sync(ctx)
			require.NoError(t, err)

			// Precondition: the implicit-only document publishes one hit rate.
			m := s.active.Models[tc.sku]
			require.NotNil(t, m, "the control must publish an automatic quote for %s", tc.sku)
			require.NotNil(t, m.Auto, "%s: %s", tc.sku, m.Issue)
			require.Empty(t, m.Issue, tc.sku)
			usage := UsageTokens{InputTokens: 1024, CacheReadTokens: 10000}
			before, err := billing.CalculateCost(tc.sku, usage, 1)
			require.NoError(t, err)
			require.InDelta(t, m.Auto.Rates[officialCacheRead], before.CacheReadCost/10000, 1e-15, tc.sku)

			cfg = publishConfig(t, s)
			cfg.ManualOverrides[tc.sku] = publishManual(t, `{"input":17,"output":41,"cache_read":2,"cache_write":3}`)
			publishSet(t, s, cfg)

			// The untouched document contradicts the automatic quote while the
			// card is selling the SKU.
			f.bodies[officialAliyunCacheURL] = []byte(original)
			_, err = s.Sync(ctx)
			require.NoError(t, err)
			m = s.active.Models[tc.sku]
			require.Contains(t, m.Issue, "explicit hit 10%", tc.sku)
			require.Contains(t, m.Issue, "implicit hit 20%", tc.sku)
			require.Equal(t, "manual", m.Mode, "the card keeps selling")
			// Structure and evidence are separate assertions: the field is
			// gone, not merely stale, and nothing else prices the SKU.
			require.Nil(t, m.Auto, "%s: a disproved automatic quote may not survive the card", tc.sku)
			require.NotNil(t, m.Effective, "the card itself is the effective quote")
			card, err := billing.CalculateCost(tc.sku, usage, 1)
			require.NoError(t, err)
			require.InDelta(t, .02, card.CacheReadCost, 1e-12, tc.sku)

			// Deleting the card must withhold, not restore.
			cfg = publishConfig(t, s)
			delete(cfg.ManualOverrides, tc.sku)
			deleted, err := s.SavePublishedSettingsWithDeletions(ctx, cfg, []string{tc.sku})
			require.NoError(t, err)
			require.NotContains(t, deleted.ManualOverrides, tc.sku)
			require.Equal(t, priceSyncCatalogWithheldReason, s.active.CatalogWithheld[tc.sku], tc.sku)
			peer, peerBilling := publishFixture(t, store)
			peerCfg, err := peer.PublishedSettings(ctx)
			require.NoError(t, err)
			require.Equal(t, deleted.Revision, peerCfg.Revision)
			for name, node := range map[string]*BillingService{"publisher": billing, "fresh": peerBilling} {
				for _, u := range []UsageTokens{
					{InputTokens: 1_000_000},
					{OutputTokens: 1_000_000},
					{CacheReadTokens: 1_000_000},
				} {
					cost, billErr := node.CalculateCost(tc.sku, u, 1)
					require.Error(t, billErr, "%s/%s must fail closed for %+v", tc.sku, name, u)
					require.Nil(t, cost, "%s/%s", tc.sku, name)
				}
			}

			// A new verified quote republishes the row.
			publishSupply(s, publishQuote(tc.sku, 41, 26, "verified-after-"+tc.sku))
			_, err = s.Sync(ctx)
			require.NoError(t, err)
			_, withheld := s.active.CatalogWithheld[tc.sku]
			require.False(t, withheld, tc.sku)
			require.NotNil(t, s.active.Models[tc.sku].Auto, tc.sku)
			recovered, err := billing.CalculateCost(tc.sku, UsageTokens{InputTokens: 1_000_000}, 1)
			require.NoError(t, err)
			require.InDelta(t, 26.0, recovered.ActualCost, 1e-9, tc.sku)
		})
	}
}
