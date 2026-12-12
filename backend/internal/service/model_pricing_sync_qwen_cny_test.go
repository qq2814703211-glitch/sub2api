//go:build unit

package service

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

var qwenCNYSnapshotModels = []string{
	"qwen-flash",
	"qwen-long",
	"qwen3-max",
	"qwen3.5-397b-a17b",
	"qwen3.5-flash",
	"qwen3.5-plus",
	"qwen3.6-flash",
	"qwen3.6-max-preview",
	"qwen3.6-plus",
	"qwen3.7-flash",
	"qwen3.7-max",
	"qwen3.7-plus",
	"qwen3.8-flash",
	"qwen3.8-max",
	"qwen3.8-omni-flash",
}

func qwenCNYRealSnapshots(t *testing.T) map[string][]byte {
	t.Helper()
	return map[string][]byte{
		modelPricingSyncRegistryURL: []byte(readTestdata(t, "testdata/price_sync_v2_models-dev.json")),
		cnyOfficialDefaultSourceURL: []byte(readTestdata(t, "testdata/llm-metadata-all.json")),
	}
}

func TestModelPricingSyncQwenCNYDatasetRequiresModelCurrency(t *testing.T) {
	registry := mustParseCNYRegistry(t, readTestdata(t, "testdata/llm-metadata-all.json"))
	dataset := buildCNYOfficialDataset(registry, &CNYOfficialPricingSettings{Enabled: true}, cnyOfficialDefaultSourceURL)

	provider, ok := registry["alibaba-cn"]
	require.True(t, ok)
	for _, model := range qwenCNYSnapshotModels {
		row, exists := provider.Models[model]
		require.True(t, exists, "model is expected in the tracked basellm snapshot: %s", model)
		require.NotNil(t, row.Cost, model)
		require.Empty(t, row.Cost.Currency, "provider currency does not establish model tariff currency: %s", model)
		_, hasCNYBranch := cnyOfficialCurrencyOptionForCNY(row.Cost.CurrencyOptions)
		require.False(t, hasCNYBranch, model)
		require.True(t, dataset.isNationalModel(model), "native ownership is separate from a usable CNY quote: %s", model)
		require.NotContains(t, dataset.Pricing, model, "no model-level CNY evidence: %s", model)
		require.Contains(t, dataset.Report.SkippedNoCNY, model)
	}
}

func TestModelPricingSyncQwenCNYQualifiedDataset(t *testing.T) {
	// Positive controls mutate only the model cost in memory; these are not vendor prices.
	registry := mustParseCNYRegistry(t, readTestdata(t, "testdata/llm-metadata-all.json"))
	provider := registry["alibaba-cn"]
	for i, id := range qwenCNYSnapshotModels {
		row := provider.Models[id]
		in, out := float64(i+1), float64(i+20)
		if i%2 == 0 {
			row.Cost = &cnyOfficialCostBlob{Currency: "USD", CurrencyOptions: map[string]cnyOfficialCurrencyOption{"CNY": {Input: &in, Output: &out}}}
		} else {
			row.Cost = &cnyOfficialCostBlob{Currency: "CNY", Input: &in, Output: &out}
		}
		provider.Models[id] = row
	}
	data := buildCNYOfficialDataset(map[string]cnyOfficialRegistryProvider{"alibaba-cn": provider}, &CNYOfficialPricingSettings{Enabled: true}, cnyOfficialDefaultSourceURL)
	for i, id := range qwenCNYSnapshotModels {
		require.True(t, data.isNationalModel(id), id)
		q := data.Pricing[id]
		require.NotNil(t, q, id)
		require.Equal(t, "alibaba-cn", q.Provider)
		require.InDelta(t, float64(i+1)/1e6, q.PerToken[officialInput], 1e-18, id)
		require.InDelta(t, float64(i+20)/1e6, q.PerToken[officialOutput], 1e-18, id)
	}
}

func TestModelPricingSyncQwenCatalogProvider(t *testing.T) {
	for _, tc := range []struct {
		model, provider, currency, explicit string
		native, want                        bool
	}{
		{"qwen-long", "alibaba", "CNY", "", true, true},
		{"qwen3-max", "alibaba-cn", "CNY", "", true, true},
		{"qwen-flash", "operator", "SITE", "", true, true},
		{"qwen-flash", "operator", "SITE", "", false, false},
		{"qwen-long", "alibaba", "CNY", "opencode-go", true, false},
		{"qwen-long", "openrouter", "CNY", "", true, false},
		{"qwen-alias/example", "alibaba-cn", "CNY", "", true, false},
		{"wan2.6-t2i", "alibaba", "CNY", "", true, false},
	} {
		t.Run(tc.model+"/"+tc.provider+"/"+tc.explicit, func(t *testing.T) {
			q := officialQuote(tc.model, tc.provider, tc.currency, "token", map[string]float64{officialInput: 1e-6, officialOutput: 2e-6})
			var raw json.RawMessage
			if tc.explicit != "" {
				var err error
				raw, err = json.Marshal(map[string]string{"litellm_provider": tc.explicit})
				require.NoError(t, err)
			}
			row, err := priceSyncRender(raw, &q, nil, tc.native)
			require.NoError(t, err)
			body, err := json.Marshal(map[string]json.RawMessage{tc.model: row})
			require.NoError(t, err)
			catalog := newStubPricingServiceFromJSON(t, string(body))
			if tc.want {
				require.Contains(t, catalogNamesForProvider(t, catalog, "dashscope"), tc.model)
			} else {
				require.NotContains(t, catalogNamesForProvider(t, catalog, "dashscope"), tc.model)
			}
			if tc.explicit != "" {
				require.Contains(t, catalogNamesForProvider(t, catalog, tc.explicit), tc.model)
			}
		})
	}
}

func TestModelPricingSyncQwenCNYV2BlocksUSDFallback(t *testing.T) {
	settings := &CNYOfficialPricingSettings{Enabled: true, SourceURL: cnyOfficialDefaultSourceURL}
	got, err := collectPriceSyncV2(context.Background(), priceSyncV2TestFetcher{body: qwenCNYRealSnapshots(t)}, "", settings)
	require.NoError(t, err)

	for _, model := range qwenCNYSnapshotModels {
		require.True(t, got.NativeModels[model], "missing native-currency policy for %s", model)
		require.NotContains(t, got.Quotes, model, "unqualified basellm costs must not become CNY quotes: %s", model)
		require.NotEmpty(t, got.Problems[model], "expected a diagnostic instead of a USD fallback for %s", model)
	}
	require.Contains(t, got.Quotes, "glm-5.3", "independent explicit-CNY rows in the same snapshot remain publishable")
	require.Equal(t, "CNY", got.Quotes["glm-5.3"].Currency)
}

func TestModelPricingSyncQwenCNYV2ManualAndDeletedProjection(t *testing.T) {
	ctx := context.Background()
	store := &publishTestStore{}
	syncService, billing := publishFixture(t, store)
	settingsJSON, err := json.Marshal(CNYOfficialPricingSettings{
		Enabled:   true,
		SourceURL: cnyOfficialDefaultSourceURL,
	})
	require.NoError(t, err)
	syncService.settings = publishLegacyReader(settingsJSON)
	snapshots := qwenCNYRealSnapshots(t)
	collection, err := collectPriceSyncV2(ctx, priceSyncV2TestFetcher{body: snapshots}, "", &CNYOfficialPricingSettings{
		Enabled:   true,
		SourceURL: cnyOfficialDefaultSourceURL,
	})
	require.NoError(t, err)
	// The real V2 collection is asserted above. Keep this publication slice limited
	// to the exact native-policy rows under test so unrelated source quotes cannot
	// make the tiny billing fixture pretend to be a complete model catalog.
	qwenNative := make(map[string]bool, len(qwenCNYSnapshotModels))
	qwenProblems := make(map[string]string, len(qwenCNYSnapshotModels))
	for _, model := range qwenCNYSnapshotModels {
		qwenNative[model] = true
		qwenProblems[model] = collection.Problems[model]
		require.NotEmpty(t, qwenProblems[model], model)
	}
	syncService.cfg.Collector = func(context.Context, modelPricingSyncFetcher, string, *CNYOfficialPricingSettings) (PriceSyncCollection, error) {
		return PriceSyncCollection{NativeModels: qwenNative, Problems: qwenProblems}, nil
	}
	require.NoError(t, os.WriteFile(syncService.pricing.getPricingFilePath(), []byte(`{"sentinel":{"input_cost_per_token":0.003},"kimi-k3.1-pro-highspeed":{"input_cost_per_token":0.03,"output_cost_per_token":0.03},"qwen-flash":{"input_cost_per_token":0,"output_cost_per_token":0}}`), 0600))

	initial := publishConfig(t, syncService)
	require.True(t, initial.Enabled)
	_, err = syncService.Sync(ctx)
	require.NoError(t, err)

	for _, model := range qwenCNYSnapshotModels {
		state := syncService.active.Models[model]
		require.NotNil(t, state, "V2 models projection must retain currency-policy diagnostics for %s", model)
		require.True(t, state.NativeCNY, model)
		require.Nil(t, state.Auto, model)
		require.Nil(t, state.Effective, model)
		require.NotEmpty(t, state.Issue, model)
		require.NotContains(t, syncService.active.Entries, model, "no verified CNY quote must not project a USD row: %s", model)
	}

	readProjection := func() map[string]json.RawMessage {
		t.Helper()
		body, readErr := os.ReadFile(syncService.cfg.OverrideFile)
		require.NoError(t, readErr)
		var entries map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(body, &entries))
		return entries
	}
	projection := readProjection()
	for _, model := range qwenCNYSnapshotModels {
		require.NotContains(t, projection, model)
	}

	cfg := publishConfig(t, syncService)
	cfg.ManualOverrides["qwen-flash"] = publishManual(t, `{"input":17,"output":41,"cache_read":2,"cache_write":3}`)
	manual := publishSet(t, syncService, cfg)
	manualEntry := append(json.RawMessage(nil), syncService.active.Entries["qwen-flash"]...)
	require.Equal(t, "manual", syncService.active.Models["qwen-flash"].Mode)
	require.True(t, syncService.active.Models["qwen-flash"].NativeCNY)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(manualEntry, &fields))
	for field, value := range map[string]float64{
		"input_cost_per_token":            17e-6,
		"output_cost_per_token":           41e-6,
		"cache_read_input_token_cost":     2e-6,
		"cache_creation_input_token_cost": 3e-6,
	} {
		var got float64
		require.NoError(t, json.Unmarshal(fields[field], &got), field)
		require.InDelta(t, value, got, 1e-18, field)
	}
	var cnyMarker bool
	require.NoError(t, json.Unmarshal(fields["cny_official"], &cnyMarker))
	require.True(t, cnyMarker)
	var priceSource map[string]any
	require.NoError(t, json.Unmarshal(fields["glory_price_source"], &priceSource))
	require.Equal(t, "SITE", priceSource["currency"])
	cost, err := billing.CalculateCost("qwen-flash", UsageTokens{InputTokens: 1_000_000, OutputTokens: 1_000_000}, 1)
	require.NoError(t, err)
	require.InDelta(t, 58.0, cost.ActualCost, 1e-9)

	_, err = syncService.Sync(ctx)
	require.NoError(t, err)
	require.JSONEq(t, string(manualEntry), string(syncService.active.Entries["qwen-flash"]))
	require.Equal(t, "manual", syncService.active.Models["qwen-flash"].Mode)

	cfg = publishConfig(t, syncService)
	// The Sync above legitimately advanced the revision: the V2 collection
	// attached a no-quote diagnostic to models["qwen-flash"].issue, which is
	// part of the published revision on purpose (operators must see it).
	// Anchor this assertion to the revision the blocked save actually starts
	// from, otherwise it compares against a revision that predates that Sync.
	beforeWithdraw := cfg.Revision
	delete(cfg.ManualOverrides, "qwen-flash")
	_, err = syncService.SavePublishedSettings(ctx, cfg)
	require.ErrorIs(t, err, ErrPriceSyncConflict, "withdrawal without an exact safe CNY quote must be blocked")
	require.Contains(t, err.Error(), "qwen-flash")
	require.Equal(t, beforeWithdraw, publishConfig(t, syncService).Revision,
		"a blocked withdrawal must not advance the price revision")
	require.JSONEq(t, string(manualEntry), string(syncService.active.Entries["qwen-flash"]))

	deleted, err := syncService.SavePublishedSettingsWithDeletions(ctx, cfg, []string{" qwen-flash "})
	require.NoError(t, err)
	require.NotEqual(t, manual.Revision, deleted.Revision)
	require.NotContains(t, deleted.ManualOverrides, "qwen-flash")
	require.NotContains(t, syncService.active.Models, "qwen-flash")
	require.NotContains(t, syncService.active.Entries, "qwen-flash")
	projection = readProjection()
	require.NotContains(t, projection, "qwen-flash")

	var stored struct {
		Revision string                     `json:"revision"`
		Settings CNYOfficialPricingSettings `json:"settings"`
		Models   map[string]json.RawMessage `json:"models"`
		Entries  map[string]json.RawMessage `json:"entries"`
	}
	require.NoError(t, json.Unmarshal(store.raw, &stored))
	require.Equal(t, deleted.Revision, stored.Revision)
	require.NotContains(t, stored.Settings.ManualOverrides, "qwen-flash")
	require.NotContains(t, stored.Models, "qwen-flash")
	require.NotContains(t, stored.Entries, "qwen-flash")
}
