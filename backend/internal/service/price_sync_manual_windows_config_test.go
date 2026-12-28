package service

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const testManualWindow = `{"timezone":"Asia/Shanghai","weekdays":[1],"start":"23:00","end":"02:00","exclude_cn_holidays":true,"multiplier":1.5}`

func TestPriceSyncManualWindowsRejectInvalid(t *testing.T) {
	valid := `[{"timezone":"UTC","start":"01:00","end":"02:00","multiplier":1.25}]`
	for _, tc := range []struct{ name, windows, extra string }{
		{name: "null-list", windows: `null`},
		{name: "null-window", windows: `[null]`},
		{name: "non-array", windows: `{}`},
		{name: "unknown-field", windows: strings.Replace(valid, `"end"`, `"ends"`, 1)},
		{name: "duplicate-field", windows: strings.Replace(valid, `"end"`, `"end":"12:00","end"`, 1)},
		{name: "duplicate-list", windows: `[],"time_windows":[]`},
		{name: "invalid-zone", windows: strings.Replace(valid, `UTC`, `Missing/Timezone`, 1)},
		{name: "local-zone", windows: strings.Replace(valid, `UTC`, `Local`, 1)},
		{name: "null-zone", windows: strings.Replace(valid, `"UTC"`, `null`, 1)},
		{name: "different-zones", windows: valid[:len(valid)-1] + `,{"timezone":"Asia/Shanghai","start":"03:00","end":"04:00","multiplier":2}]`},
		{name: "null-clock", windows: strings.Replace(valid, `"01:00"`, `null`, 1)},
		{name: "wrong-clock-format", windows: strings.Replace(valid, `01:00`, `1:00`, 1)},
		{name: "hour-24-at-start", windows: strings.Replace(valid, `01:00`, `24:00`, 1)},
		{name: "hour-24-with-minute", windows: strings.Replace(valid, `02:00`, `24:01`, 1)},
		{name: "equal-bounds", windows: strings.Replace(valid, `02:00`, `01:00`, 1)},
		{name: "missing-multiplier", windows: strings.Replace(valid, `,"multiplier":1.25`, ``, 1)},
		{name: "null-multiplier", windows: strings.Replace(valid, `1.25`, `null`, 1)},
		{name: "negative-multiplier", windows: strings.Replace(valid, `1.25`, `-1`, 1)},
		{name: "non-finite-multiplier", windows: strings.Replace(valid, `1.25`, `1e309`, 1)},
		{name: "zero-multiplier", windows: strings.Replace(valid, `1.25`, `0`, 1)},
		{name: "null-weekdays", windows: strings.Replace(valid, `"end"`, `"weekdays":null,"end"`, 1)},
		{name: "empty-weekdays", windows: strings.Replace(valid, `"end"`, `"weekdays":[],"end"`, 1)},
		{name: "null-weekday", windows: strings.Replace(valid, `"end"`, `"weekdays":[null],"end"`, 1)},
		{name: "invalid-weekday", windows: strings.Replace(valid, `"end"`, `"weekdays":[7],"end"`, 1)},
		{name: "duplicate-weekday", windows: strings.Replace(valid, `"end"`, `"weekdays":[0,0],"end"`, 1)},
		{name: "null-holiday-policy", windows: strings.Replace(valid, `"end"`, `"exclude_cn_holidays":null,"end"`, 1)},
		{name: "too-many-windows", windows: `[` + strings.Repeat(valid[1:len(valid)-1]+`,`, maxPriceSyncManualWindows) + valid[1:]},
		{name: "fixed-unit", windows: valid, extra: `,"billing_mode":"per_request","per_request_price":3`},
		{name: "long-context", windows: valid, extra: `,"long_context_threshold":1000,"long_context_input_multiplier":2`},
		{name: "duplicate-window", windows: valid[:len(valid)-1] + `,` + valid[1:]},
		{name: "overnight-week-wrap", windows: `[{"timezone":"UTC","weekdays":[6],"start":"23:30","end":"02:00","multiplier":1.25},{"timezone":"UTC","weekdays":[0],"start":"01:00","end":"03:00","multiplier":0.5}]`},
		{name: "overnight-no-weekdays", windows: `[{"timezone":"UTC","start":"23:30","end":"02:00","multiplier":1.25},{"timezone":"UTC","weekdays":[1],"start":"01:00","end":"03:00","multiplier":0.5}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cfg CNYOfficialPricingSettings
			err := json.Unmarshal([]byte(`{"manual_overrides":{"scheduled":{"input":2,"output":3,"time_windows":`+tc.windows+tc.extra+`}}}`), &cfg)
			require.Error(t, err)
		})
	}
}

func TestPriceSyncManualWindowsQuoteComponents(t *testing.T) {
	card := publishManual(t, `{"input":2,"output":3,"cache_read":0,"cache_write":4,"cache_write_1h":5,"cache_write_30m":6,"cache_write_12h":0,`+
		`"input_priority":7,"output_priority":8,"cache_read_priority":0,"cache_write_priority":10,"image_input":11,"image_cache_read":12,"image_output_token":0,`+
		`"image_output_per_image":15,"cache_storage_per_hour":16,"time_windows":[`+testManualWindow+`]}`)
	q, err := priceSyncManualQuote("scheduled", card, time.Now().UTC())
	require.NoError(t, err)
	require.Len(t, q.Rates, 16)
	require.Len(t, q.Windows, 1)
	window := q.Windows[0]
	require.Len(t, window.Rates, 14)
	for k, amount := range q.Rates {
		if tariffTokenField(k) {
			require.Contains(t, window.Rates, k)
			require.Equal(t, amount*1.5, window.Rates[k], k)
		} else {
			require.NotContains(t, window.Rates, k)
		}
	}
	s := &publishTestStore{}
	sync, _ := publishFixture(t, s)
	cfg := publishConfig(t, sync)
	cfg.ManualOverrides["scheduled"] = card
	publishSet(t, sync, cfg)
	require.Equal(t, q.Windows, sync.active.Models["scheduled"].Effective.Windows)

	cfg = publishConfig(t, sync)
	card.TimeWindows[0].Multiplier = math.MaxFloat64
	card.ImageOutputToken = 2e9
	cfg.ManualOverrides["scheduled"] = card
	_, err = sync.SavePublishedSettings(t.Context(), cfg)
	require.ErrorIs(t, err, ErrPriceSyncInvalid)
	require.ErrorContains(t, err, "unrepresentable rate")
	require.Equal(t, cfg.Revision, publishConfig(t, sync).Revision)
}

func TestPriceSyncManualWindowsOldHeadAndFollow(t *testing.T) {
	ctx := t.Context()
	const model = "scheduled-model"
	const oldHead = `{"revision":"v23","settings":{"enabled":true,"source_url":%q,"manual_overrides":{"scheduled-model":{"input":2,"output":3,"cache_read":0},"other":{"input":5,"output":7}}},
"models":{"scheduled-model":{"mode":"manual","effective":{"model":"scheduled-model","provider":"operator","currency":"SITE","billing_mode":"token","rates":{"input_cost_per_token":0.000002,"output_cost_per_token":0.000003,"cache_read_input_token_cost":0},"source_url":"settings:pricing.cny_official","evidence":"sha256:e5a34f3eaa6229ea0ed675afa4a5ca9d78e46627a326d0e9455c81228c4ea77c","verified_at":"2026-11-08T20:00:00Z"}}},
"entries":{"scheduled-model":{"glory_billing_mode":"token","input_cost_per_token":0.000002,"output_cost_per_token":0.000003,"cache_read_input_token_cost":0,"glory_price_source":{"provider":"operator","currency":"SITE","url":"settings:pricing.cny_official","evidence":"sha256:e5a34f3eaa6229ea0ed675afa4a5ca9d78e46627a326d0e9455c81228c4ea77c"}},"other":{"input_cost_per_token":0.000005,"output_cost_per_token":0.000007}}}`
	store := &publishTestStore{raw: fmt.Appendf(nil, oldHead, cnyOfficialDefaultSourceURL)}
	var oldCard, otherCard CNYOfficialManualPrice
	var parsed priceSyncRevision
	require.NoError(t, json.Unmarshal(store.raw, &parsed))
	oldCard, otherCard = parsed.Settings.ManualOverrides[model], parsed.Settings.ManualOverrides["other"]
	evidence, err := priceSyncManualQuote(model, oldCard, time.Time{})
	require.NoError(t, err)
	require.Equal(t, "sha256:e5a34f3eaa6229ea0ed675afa4a5ca9d78e46627a326d0e9455c81228c4ea77c", evidence.Evidence)

	writer, billing := publishFixture(t, store)
	peer, peerBilling := publishFixture(t, store)
	old := string(store.raw)
	cfg := publishConfig(t, writer)
	require.Equal(t, "v23", publishConfig(t, peer).Revision)
	require.Equal(t, "v23", cfg.Revision)
	require.Equal(t, evidence.Evidence, writer.active.Models[model].Effective.Evidence)
	require.Empty(t, writer.active.Models[model].Effective.Windows)
	require.JSONEq(t, old, string(store.raw), "following an old head must leave the stored revision unchanged")
	card := publishManual(t, `{"input":2,"output":3,"cache_read":0,"time_windows":[`+testManualWindow+`,{"timezone":"Asia/Shanghai","weekdays":[2],"start":"02:00","end":"24:00","multiplier":0.5}]}`)
	cfg.ManualOverrides[model] = card
	saved := publishSet(t, writer, cfg)
	require.Equal(t, otherCard, saved.ManualOverrides["other"])
	after, err := peer.reconcilePriceHead(ctx)
	require.NoError(t, err)
	require.True(t, after)
	require.Equal(t, saved.Revision, peer.activeRevision())
	for _, b := range []*BillingService{billing, peerBilling} {
		for _, tc := range []struct {
			at   string
			want float64
		}{
			{"2026-11-09T22:59:59+08:00", 5},
			{"2026-11-09T23:00:00+08:00", 7.5},
			{"2026-11-10T01:59:59+08:00", 7.5},
			{"2026-11-10T02:00:00+08:00", 2.5},
			{"2026-11-11T00:00:00+08:00", 5},
			{"2026-10-05T23:30:00+08:00", 5},
			{"2028-03-06T23:30:00+08:00", 5},
			{"2026-11-16T01:00:00+08:00", 5},
		} {
			at, err := time.Parse(time.RFC3339, tc.at)
			require.NoError(t, err)
			cost, err := b.CalculateCostUnified(CostInput{Ctx: ctx, Model: model, Tokens: UsageTokens{InputTokens: 1e6, OutputTokens: 1e6, CacheReadTokens: 1e6}, RateMultiplier: 1, PricingAt: at})
			require.NoError(t, err)
			require.InDelta(t, tc.want, cost.ActualCost, 1e-12, tc.at)
		}
	}
	// A .23 client sends the full card with no time_windows field. Apply its
	// edited base rates to the previously published schedule.
	cfg = publishConfig(t, writer)
	delete(cfg.ManualOverrides, model)
	const renamed = "Scheduled-Model"
	cfg.ManualOverrides[renamed] = publishManual(t, `{"input":4,"output":6,"cache_read":0}`)
	saved = publishSet(t, writer, cfg)
	require.NotContains(t, saved.ManualOverrides, model)
	require.Equal(t, card.TimeWindows, saved.ManualOverrides[renamed].TimeWindows)
	require.Equal(t, 9e-6, writer.active.Models[renamed].Effective.Windows[0].Rates[officialOutput])
	// A legacy mode change is rejected when it would invalidate the schedule.
	cfg = publishConfig(t, writer)
	cfg.ManualOverrides[renamed] = publishManual(t, `{"billing_mode":"per_request","per_request_price":1}`)
	_, err = writer.SavePublishedSettings(ctx, cfg)
	require.ErrorIs(t, err, ErrPriceSyncInvalid)
	require.Equal(t, saved.Revision, publishConfig(t, writer).Revision)
	// New clients can explicitly remove just the window. The normalized
	// stored card returns to the legacy JSON representation.
	cfg.ManualOverrides[renamed] = publishManual(t, `{"input":4,"output":6,"cache_read":0,"time_windows":[]}`)
	sent, err := json.Marshal(cfg)
	require.NoError(t, err)
	require.Contains(t, string(sent), `"time_windows":[]`)
	cleared := publishSet(t, writer, cfg)
	require.Nil(t, cleared.ManualOverrides[renamed].TimeWindows)
	require.Empty(t, writer.active.Models[renamed].Effective.Windows)
	require.NotContains(t, string(writer.active.Entries[renamed]), "glory_price_windows")
	require.Equal(t, otherCard, cleared.ManualOverrides["other"])
}

func TestPriceSyncManualWindowsBootstrapAndRestore(t *testing.T) {
	ctx := t.Context()
	const model = "scheduled-model"
	svc, _ := publishFixture(t, &publishTestStore{})
	svc.settings = publishLegacyReader(`{"enabled":true,"manual_overrides":{"scheduled-model":{"input":2,"output":3,"cache_read":0,"auto_restore":true,"time_windows":[` + testManualWindow + `]}}}`)
	require.NoError(t, os.WriteFile(svc.cfg.LegacyOverrideFile, []byte(`{"scheduled-model":{"input_cost_per_token":0.1,"output_cost_per_token":0.2,"meta":"retain"}}`), 0600))
	started := publishConfig(t, svc)
	require.Equal(t, 2e-6, svc.active.Models[model].Effective.Rates[officialInput])
	require.Contains(t, string(svc.active.Entries[model]), `"meta":"retain"`)
	require.Contains(t, string(svc.active.Entries[model]), `"glory_price_windows"`)
	projection := string(svc.active.Entries[model])
	q := publishQuote(model, 17, 3, "fresh-flat-source")
	q.Rates = maps.Clone(svc.active.Models[model].Effective.Rates)
	q.Rates[officialOutput] = 17e-6
	publishSupply(svc, q)
	applied, err := svc.Sync(ctx)
	require.NoError(t, err)
	require.Zero(t, applied)
	require.Equal(t, &q, svc.active.Models[model].Auto)
	require.Equal(t, "manual", svc.active.Models[model].Mode)
	require.Equal(t, projection, string(svc.active.Entries[model]))
	settings := publishConfig(t, svc)
	require.Equal(t, started.ManualOverrides, settings.ManualOverrides)
	delete(settings.ManualOverrides, model)
	saved, err := svc.SavePublishedSettings(ctx, settings)
	require.NoError(t, err)
	require.NotContains(t, saved.ManualOverrides, model)
	require.Equal(t, "auto", svc.active.Models[model].Mode)
	require.Equal(t, &q, svc.active.Models[model].Effective)
	require.NotContains(t, string(svc.active.Entries[model]), `"glory_price_windows"`)
}

func TestPriceSyncManualWindowsRestoreEvidence(t *testing.T) {
	const model = "scheduled-model"
	manual := publishManual(t, `{"input":2,"output":3,"cache_read":0,"auto_restore":true,"time_windows":[`+testManualWindow+`]}`)
	prior, err := priceSyncManualQuote(model, manual, time.Now().UTC().Add(-time.Minute))
	require.NoError(t, err)
	for _, tc := range []struct {
		name string
		edit func(*priceSyncModel)
		want string
	}{
		{name: "new-window-with-new-evidence", edit: func(m *priceSyncModel) { m.Auto.VerifiedAt = m.Auto.VerifiedAt.Add(time.Second) }},
		{name: "new-window-without-new-evidence", want: "尚无纠错后的新核验证据"},
		{name: "same-old-evidence-verified-again", want: "尚无纠错后的新核验证据", edit: func(m *priceSyncModel) {
			m.Auto.VerifiedAt = m.Auto.VerifiedAt.Add(time.Second)
			m.ManualEvidence = m.Auto.Evidence
		}},
		{name: "same-tariff-and-verification-time", edit: func(m *priceSyncModel) { m.Auto.Windows = m.Effective.Windows }},
		{name: "missing-quote", want: "缺少可信自动报价", edit: func(m *priceSyncModel) { m.Auto = nil }},
		{name: "missing-explicit-cache-rate", want: "缺少 cache_read_input_token_cost", edit: func(m *priceSyncModel) {
			m.Auto.VerifiedAt = m.Auto.VerifiedAt.Add(time.Second)
			delete(m.Auto.Rates, officialCacheRead)
		}},
		{name: "unsupported-currency", want: "模型、币种或来源证据不足", edit: func(m *priceSyncModel) {
			m.Auto.VerifiedAt = m.Auto.VerifiedAt.Add(time.Second)
			m.Auto.Currency = "SITE"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auto := prior
			auto.Rates = maps.Clone(prior.Rates)
			auto.Windows = []PriceSyncWindow{{Timezone: "UTC", Start: "08:00", End: "10:00", Rates: maps.Clone(prior.Rates)}}
			auto.Currency, auto.Provider, auto.SourceURL, auto.Evidence = "USD", "vendor", "https://vendor.invalid/price", "automatic-evidence"
			record := priceSyncModel{Mode: "manual", Auto: &auto, Effective: &prior, ManualEvidence: "earlier-evidence"}
			if tc.edit != nil {
				tc.edit(&record)
			}
			entry, err := priceSyncRender(nil, &prior, &manual, false)
			require.NoError(t, err)
			svc, _ := priceSyncRestoreWithEntry(t, manual, record, entry)
			cfg := publishConfig(t, svc)
			delete(cfg.ManualOverrides, model)
			saved, err := svc.SavePublishedSettings(t.Context(), cfg)
			if tc.want != "" {
				require.ErrorIs(t, err, ErrPriceSyncConflict)
				require.ErrorContains(t, err, tc.want)
				require.Equal(t, cfg.Revision, publishConfig(t, svc).Revision)
				require.Equal(t, &prior, svc.active.Models[model].Effective)
				return
			}
			require.NoError(t, err)
			require.NotContains(t, saved.ManualOverrides, model)
			require.Equal(t, &auto, svc.active.Models[model].Effective)
		})
	}
}

func TestPriceSyncManualWindowsAutomaticRestoreSameSchedule(t *testing.T) {
	const model = "scheduled-model"
	manual := publishManual(t, `{"input":2,"output":3,"cache_read":0,"auto_restore":true,"time_windows":[`+testManualWindow+`]}`)
	prior, err := priceSyncManualQuote(model, manual, time.Now().UTC().Add(-time.Minute))
	require.NoError(t, err)
	auto := prior
	auto.Currency, auto.Provider, auto.SourceURL, auto.Evidence = "CNY", "vendor", "https://vendor.invalid/price", "prior-scheduled-source"
	svc, _ := priceSyncRestoreFixture(t, manual, &auto, &prior, true)
	auto.Evidence = "fresh-scheduled-source"
	auto.VerifiedAt = time.Now().UTC()
	publishSupply(svc, auto)
	applied, err := svc.Sync(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, applied)
	require.NotContains(t, publishConfig(t, svc).ManualOverrides, model)
	require.Equal(t, "auto", svc.active.Models[model].Mode)
	require.Equal(t, auto.Windows, svc.active.Models[model].Effective.Windows)
}
