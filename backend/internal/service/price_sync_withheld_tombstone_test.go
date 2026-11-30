package service

import (
	"context"
	"os"
	"path/filepath"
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
	cfg = publishSet(t, s, cfg)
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
