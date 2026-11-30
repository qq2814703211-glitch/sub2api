//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// An explicit manual deletion must keep the baseline removal semantics for a
// model the managed CNY policy does not own. The fallback to a verified
// automatic quote was introduced for native CNY SKUs whose card is deleted;
// applying it to every structurally valid Auto republished a USD price under a
// CNY policy revision. mistral-large-latest is collected from the registry with
// NativeCNY=false and a USD automatic quote, so deleting its card must leave no
// model row, no projection and no billable price on either node — exactly what
// the pre-card revision did. A native CNY row collected in the same revision is
// the positive control: its verified automatic quote must still take over.
func TestPriceSyncNonNativeUSDDeletionKeepsBaselineRemoval(t *testing.T) {
	ctx := context.Background()
	const (
		usd    = "mistral-large-latest"
		native = "glm-5.3"
	)
	store := &publishTestStore{}
	s, billing := publishFixture(t, store)
	cfg := publishConfig(t, s)
	cfg.Enabled = true
	publishSet(t, s, cfg)
	s.cfg.Collector = collectPriceSyncV2
	s.fetcher = &priceSyncV2TestFetcher{body: map[string][]byte{
		modelPricingSyncRegistryURL: []byte(readTestdata(t, "testdata/price_sync_v2_models-dev.json")),
		cnyOfficialDefaultSourceURL: []byte(readTestdata(t, "testdata/price_sync_v2_basellm.json")),
	}}
	_, err := s.Sync(ctx)
	require.NoError(t, err)

	row := s.active.Models[usd]
	require.NotNil(t, row, "the fixture must collect the USD model")
	require.NotNil(t, row.Auto)
	require.Equal(t, "USD", row.Auto.Currency)
	require.False(t, row.NativeCNY, "a foreign model carries no native CNY identity")
	require.False(t, priceSyncNativePolicySKU(usd), "the native policy must not claim a foreign name")

	// The native CNY row is collected by the same sync and keeps its own quote.
	nativeRow := s.active.Models[native]
	require.NotNil(t, nativeRow, "the fixture must collect a native CNY model")
	require.True(t, nativeRow.NativeCNY)
	require.NotNil(t, nativeRow.Auto)
	require.Equal(t, "CNY", nativeRow.Auto.Currency)

	// A card is the only reason the USD model bills at all.
	cfg = publishConfig(t, s)
	cfg.ManualOverrides[usd] = publishManual(t, `{"input":17,"output":41}`)
	publishSet(t, s, cfg)
	card, err := billing.CalculateCost(usd, UsageTokens{InputTokens: 1_000_000}, 1)
	require.NoError(t, err)
	require.InDelta(t, 17.0, card.ActualCost, 1e-9)

	// Explicit deletion, no re-save and no sync.
	cfg = publishConfig(t, s)
	delete(cfg.ManualOverrides, usd)
	deleted, err := s.SavePublishedSettingsWithDeletions(ctx, cfg, []string{usd})
	require.NoError(t, err)
	require.NotContains(t, deleted.ManualOverrides, usd)
	require.NotContains(t, s.active.Models, usd, "a non-native deletion removes the model row")
	require.NotContains(t, s.active.Entries, usd, "and its projection")
	_, withheld := s.active.CatalogWithheld[usd]
	require.False(t, withheld, "no native tombstone is written for a foreign model")

	peer, peerBilling := publishFixture(t, store)
	peerCfg, err := peer.PublishedSettings(ctx)
	require.NoError(t, err)
	require.Equal(t, deleted.Revision, peerCfg.Revision)
	for name, node := range map[string]*BillingService{"publisher": billing, "fresh": peerBilling} {
		cost, billErr := node.CalculateCost(usd, UsageTokens{InputTokens: 1_000_000}, 1)
		require.Error(t, billErr, "%s must not republish the USD automatic price", name)
		require.Nil(t, cost, name)
	}

	// Native control: the same deletion hands the SKU to its verified CNY
	// automatic quote instead of removing it.
	cfg = publishConfig(t, s)
	cfg.ManualOverrides[native] = publishManual(t, `{"input":13,"output":68}`)
	publishSet(t, s, cfg)
	cfg = publishConfig(t, s)
	delete(cfg.ManualOverrides, native)
	_, err = s.SavePublishedSettingsWithDeletions(ctx, cfg, []string{native})
	require.NoError(t, err)
	keptRow := s.active.Models[native]
	require.NotNil(t, keptRow, "a native CNY SKU keeps its row")
	require.Equal(t, "auto", keptRow.Mode)
	require.NotNil(t, keptRow.Auto)
	require.NotNil(t, keptRow.Effective)
	require.NotEmpty(t, s.active.Entries[native])
	_, nativeWithheld := s.active.CatalogWithheld[native]
	require.False(t, nativeWithheld, "a verified automatic quote keeps the SKU billable")
	nativeCost, err := billing.CalculateCost(native, UsageTokens{InputTokens: 1_000_000}, 1)
	require.NoError(t, err)
	require.InDelta(t, keptRow.Auto.Rates["input_cost_per_token"]*1e6, nativeCost.ActualCost, 1e-6)
}
