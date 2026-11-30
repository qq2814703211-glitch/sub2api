//go:build integration

package pricing_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

const (
	qwenLedgerRoute  = "/api/v1/admin/model-pricing-sync/cny-official"
	qwenLedgerDB     = "qwen_ledger_test"
	qwenLedgerPort   = 55433
	qwenLedgerAuto   = "qwen3.6-plus"
	qwenLedgerManual = "qwen-flash"
	qwenLedgerPrice  = "https://help.aliyun.com/zh/model-studio/model-pricing.md?mode=pure"
	qwenLedgerCache  = "https://help.aliyun.com/zh/model-studio/context-cache.md?mode=pure"
	qwenLedgerCNY    = "https://raw.githubusercontent.com/basellm/llm-metadata/main/dist/api/all.json"
	// The base catalog carries the same-named rows qwen-flash, qwen-doc-turbo
	// and qwen3-max. qwen-flash documents two conflicting cache hit rates,
	// qwen-doc-turbo contradicts its single cache_read rate and qwen3-max never
	// appears in the Beijing tables, so the published revision must keep all
	// three out of the installed catalog entirely — including after an explicit
	// manual deletion removes qwen-flash's card and model row.
	qwenLedgerCatalog = `{"qwen-flash":{"mode":"chat","litellm_provider":"dashscope","input_cost_per_token":0.000079},"ledger-control":{"input_cost_per_token":0.003},"qwen3-max":{"mode":"chat","litellm_provider":"dashscope","input_cost_per_token":0.000083},"qwen-doc-turbo":{"mode":"chat","litellm_provider":"dashscope","input_cost_per_token":0.000081,"output_cost_per_token":0.000091,"cache_read_input_token_cost":0.000071}}`
)

type qwenLedgerSources struct {
	documents map[string][]byte
	calls     atomic.Int64
}

func (s *qwenLedgerSources) FetchPricingJSON(_ context.Context, endpoint string) ([]byte, error) {
	s.calls.Add(1)
	if b, ok := s.documents[endpoint]; ok {
		return b, nil
	}
	return nil, fmt.Errorf("offline Qwen fixture: no document for %s", endpoint)
}

func (*qwenLedgerSources) FetchHashText(context.Context, string) (string, error) {
	return "", fmt.Errorf("offline Qwen fixture: remote catalog disabled")
}

type qwenLedgerModel struct {
	Mode      string                  `json:"mode"`
	NativeCNY bool                    `json:"native_cny"`
	Auto      *service.PriceSyncQuote `json:"auto"`
	Effective *service.PriceSyncQuote `json:"effective"`
	Issue     string                  `json:"issue"`
}

type qwenLedgerSnapshot struct {
	Revision        string                             `json:"revision"`
	Parent          string                             `json:"parent"`
	Settings        service.CNYOfficialPricingSettings `json:"settings"`
	Models          map[string]qwenLedgerModel         `json:"models"`
	Entries         map[string]json.RawMessage         `json:"entries"`
	SourceErrors    map[string]string                  `json:"source_errors"`
	CatalogWithheld map[string]string                  `json:"catalog_withheld"`
}

func TestQwenPriceSyncLedgerPostgres(t *testing.T) {
	db, dbConfig := openQwenLedgerPostgres(t)
	t.Setenv("BACKGROUND_JOBS_ENABLED", "false")
	sources := &qwenLedgerSources{documents: make(map[string][]byte)}
	for endpoint, file := range map[string]string{
		"https://models.dev/api.json": "price_sync_v2_models-dev.json",
		qwenLedgerCNY:                 "llm-metadata-all.json",
		qwenLedgerPrice:               "price_sync_official/aliyun-current.mdx",
		qwenLedgerCache:               "price_sync_official/aliyun-context-cache.mdx",
	} {
		body, err := os.ReadFile(filepath.Join("../../service/testdata", file))
		require.NoError(t, err)
		sources.documents[endpoint] = body
	}

	newNode := func() (*gin.Engine, *service.ModelPricingSyncService, *service.BillingService, string) {
		t.Helper()
		dir := t.TempDir()
		cfg := &config.Config{Database: dbConfig}
		cfg.Pricing.DataDir = dir
		cfg.Pricing.OverrideFile = filepath.Join(dir, "legacy.json")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "model_pricing.json"), []byte(qwenLedgerCatalog), 0600))
		catalog, err := service.ProvidePricingService(cfg, nil)
		require.NoError(t, err)
		t.Cleanup(catalog.Stop)
		history := repository.NewModelPricingSyncHistoryRepository(db)
		publisher, err := service.ProvideModelPricingSyncService(cfg, catalog, history, sources, nil, repository.ProvidePriceSyncPublishStore(db, cfg))
		require.NoError(t, err)
		h := admin.NewModelPricingSyncHandler(publisher, history)
		router := gin.New()
		router.GET(qwenLedgerRoute, h.GetCNYOfficialConfig)
		router.PUT(qwenLedgerRoute, h.UpdateCNYOfficialConfig)
		router.GET("/api/v1/admin/channels/pricing/sync-models", admin.NewChannelHandler(nil, nil, catalog).SyncPricingModels)
		projection, ok := publisher.Status()["override_file"].(string)
		require.True(t, ok)
		require.NotEmpty(t, projection)
		require.NotEqual(t, cfg.Pricing.OverrideFile, projection)
		return router, publisher, service.NewBillingService(cfg, catalog), projection
	}
	call := func(router *gin.Engine, label, method, body string, status int) service.CNYOfficialPricingSettings {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), method, qwenLedgerRoute, bytes.NewBufferString(body))
		if method == http.MethodPut {
			req.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		t.Logf("%s HTTP %d raw=%s", label, w.Code, w.Body.Bytes())
		require.Equal(t, status, w.Code, w.Body.String())
		var response struct {
			Code    int                                `json:"code"`
			Message string                             `json:"message"`
			Data    service.CNYOfficialPricingSettings `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
		if status == http.StatusOK {
			require.Zero(t, response.Code)
			require.Equal(t, "success", response.Message)
			require.NotEmpty(t, response.Data.Revision)
			require.Equal(t, response.Data.Revision, response.Data.ActiveRevision)
		} else {
			require.Equal(t, status, response.Code)
			require.Contains(t, response.Message, qwenLedgerManual)
			require.Contains(t, response.Message, "cache tariff")
		}
		return response.Data
	}
	readHead := func(label string, cfg service.CNYOfficialPricingSettings, parent, projection string, count int) qwenLedgerSnapshot {
		t.Helper()
		var seq, n int
		var revision string
		var snapshot, qwenModels, qwenEntries, manualOverrides []byte
		err := db.QueryRowContext(t.Context(), `SELECT seq, revision, snapshot,
			(SELECT jsonb_object_agg(key, value) FROM jsonb_each(snapshot->'models') WHERE key IN ($1, $2)),
			(SELECT jsonb_object_agg(key, value) FROM jsonb_each(snapshot->'entries') WHERE key IN ($1, $2)),
			snapshot->'settings'->'manual_overrides', (SELECT count(*) FROM price_sync_revisions)
			FROM price_sync_revisions ORDER BY seq DESC LIMIT 1`, qwenLedgerAuto, qwenLedgerManual).
			Scan(&seq, &revision, &snapshot, &qwenModels, &qwenEntries, &manualOverrides, &n)
		require.NoError(t, err)
		t.Logf("%s PostgreSQL seq=%d rows=%d revision=%s models=%s entries=%s manual_overrides=%s", label, seq, n, revision, qwenModels, qwenEntries, manualOverrides)
		require.Equal(t, count, n)
		require.Equal(t, cfg.Revision, revision)
		var head qwenLedgerSnapshot
		require.NoError(t, json.Unmarshal(snapshot, &head))
		require.Equal(t, revision, head.Revision)
		require.Equal(t, parent, head.Parent)
		require.Equal(t, cfg.Enabled, head.Settings.Enabled)
		require.Equal(t, cfg.SourceURL, head.Settings.SourceURL)
		require.Equal(t, cfg.ManualOverrides, head.Settings.ManualOverrides)

		override, err := os.ReadFile(projection)
		require.NoError(t, err)
		var rows map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(override, &rows))
		require.Len(t, rows, len(head.Entries))
		for sku, entry := range head.Entries {
			require.JSONEq(t, string(entry), string(rows[sku]), sku)
		}
		t.Logf("%s override qwen3.6-plus=%s qwen-flash=%s", label, rows[qwenLedgerAuto], rows[qwenLedgerManual])
		if dir := os.Getenv("QWEN_LEDGER_EVIDENCE_DIR"); dir != "" {
			require.NoError(t, os.WriteFile(filepath.Join(dir, label+"-snapshot.json"), snapshot, 0600))
			require.NoError(t, os.WriteFile(filepath.Join(dir, label+"-override.json"), override, 0600))
		}
		return head
	}
	assertRates := func(want, got map[string]float64) {
		t.Helper()
		require.Len(t, got, len(want))
		for field, rate := range want {
			require.Contains(t, got, field)
			require.InDelta(t, rate, got[field], 1e-18, field)
		}
	}
	assertEntry := func(raw json.RawMessage, quote *service.PriceSyncQuote) {
		t.Helper()
		var fields map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(raw, &fields))
		for field, want := range quote.Rates {
			var got float64
			require.NoError(t, json.Unmarshal(fields[field], &got), field)
			require.InDelta(t, want, got, 1e-18, field)
		}
		require.JSONEq(t, "true", string(fields["cny_official"]))
		require.Equal(t, strconv.Quote(quote.BillingMode), string(fields["glory_billing_mode"]))
		var source struct{ Currency, Provider, URL, Evidence string }
		require.NoError(t, json.Unmarshal(fields["glory_price_source"], &source))
		require.Equal(t, quote.Currency, source.Currency)
		require.Equal(t, quote.Provider, source.Provider)
		require.Equal(t, quote.SourceURL, source.URL)
		require.Equal(t, quote.Evidence, source.Evidence)
		if len(quote.Tiers) == 0 {
			require.NotContains(t, fields, "glory_price_tiers")
			return
		}
		var tiers []service.PriceSyncTier
		require.NoError(t, json.Unmarshal(fields["glory_price_tiers"], &tiers))
		require.Equal(t, quote.Tiers, tiers)
	}

	router, publisher, billing, projection := newNode()
	initial := call(router, "initial GET", http.MethodGet, "", 200)
	require.False(t, initial.Enabled)
	require.Empty(t, initial.ManualOverrides)
	require.Equal(t, qwenLedgerCNY, initial.SourceURL)
	enabled := call(router, "enable PUT", http.MethodPut, fmt.Sprintf(`{"revision":%q,"enabled":true,"source_url":%q,"manual_overrides":{}}`, initial.Revision, qwenLedgerCNY), 200)
	require.True(t, enabled.Enabled)
	require.NotEqual(t, initial.Revision, enabled.Revision)
	require.Zero(t, sources.calls.Load())
	n, err := publisher.Sync(t.Context())
	require.NoError(t, err)
	require.Positive(t, n)
	auto := call(router, "auto GET", http.MethodGet, "", 200)
	require.NotEqual(t, enabled.Revision, auto.Revision)
	autoHead := readHead("auto", auto, enabled.Revision, projection, 3)
	require.Empty(t, autoHead.Settings.ManualOverrides)
	require.NotContains(t, autoHead.SourceErrors, qwenLedgerPrice)
	modelsResponse := httptest.NewRecorder()
	router.ServeHTTP(modelsResponse, httptest.NewRequest(http.MethodGet, "/api/v1/admin/channels/pricing/sync-models?platform=qwen", nil))
	require.Equal(t, http.StatusOK, modelsResponse.Code)
	var names struct {
		Data struct {
			Models []string `json:"models"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(modelsResponse.Body.Bytes(), &names))
	require.Contains(t, names.Data.Models, qwenLedgerAuto)
	require.NotContains(t, names.Data.Models, "ledger-control")
	t.Logf("platform=qwen models=%v", names.Data.Models)
	t.Run("initial-gap-catalog-row", func(t *testing.T) {
		// The Beijing text tables never publish a qwen3-max row and the CNY
		// snapshot has no model-level price for it, so the first sync leaves
		// Auto/Effective/Entries empty. That state is a persisted decision, not
		// a transient diagnosis: the same-named base catalog row must not bill
		// input, output or cache hits while no supported CNY tariff exists.
		const sku = "qwen3-max"
		m, ok := autoHead.Models[sku]
		require.True(t, ok)
		t.Logf("sku=%s native=%v mode=%s issue=%q auto=false effective=false entry=false", sku, m.NativeCNY, m.Mode, m.Issue)
		require.True(t, m.NativeCNY)
		require.Nil(t, m.Auto)
		require.Nil(t, m.Effective)
		require.Empty(t, autoHead.Entries[sku])
		require.Contains(t, qwenLedgerCatalog, `"qwen3-max"`)
		require.NotContains(t, names.Data.Models, sku, "an unpriced native SKU must not be offered for price sync")
		for _, usage := range []service.UsageTokens{
			{InputTokens: 1_000_000},
			{OutputTokens: 1_000_000},
			{CacheReadTokens: 1_000_000},
		} {
			rowCost, rowErr := billing.CalculateCost(sku, usage, 1)
			t.Logf("%s %+v cost=%+v err=%v", sku, usage, rowCost, rowErr)
			require.Error(t, rowErr, "the base catalog row must not bill %+v", usage)
			require.Nil(t, rowCost)
		}
	})
	t.Run("industry-cache-rows", func(t *testing.T) {
		// 数据挖掘 advertises both an explicit 10% and an implicit 20% hit
		// price. One cache_read field cannot bill both, so the SKU must carry a
		// contradiction diagnostic instead of publishing the explicit rate as
		// if it covered every cached token.
		const sku = "qwen-doc-turbo"
		m := autoHead.Models[sku]
		cost, billErr := billing.CalculateCost(sku, service.UsageTokens{CacheReadTokens: 1_000_000}, 1)
		t.Logf("%s auto=%v effective=%v issue=%q billing=%+v err=%v", sku, m.Auto != nil, m.Effective != nil, m.Issue, cost, billErr)
		require.Nil(t, m.Auto, "the explicit-only cache rate contradicts the documented implicit discount")
		require.Nil(t, m.Effective)
		require.Empty(t, autoHead.Entries[sku], "a contradicted cache tariff must not stay projected")
		require.Contains(t, m.Issue, "explicit hit 10%")
		require.Contains(t, m.Issue, "implicit hit 20%")
		require.Error(t, billErr, "an unverified cache tariff must fail closed")
		// The base catalog ships the same-named row. Dropping only the
		// override projection left it billing 0.000071/token, so the row must
		// be gone from the installed catalog as well. The platform=qwen list is
		// a public read of that catalog, so it must not offer the SKU either.
		require.Contains(t, qwenLedgerCatalog, `"qwen-doc-turbo"`)
		require.NotContains(t, names.Data.Models, sku, "a withheld catalog row must not be offered for price sync")
		for _, usage := range []service.UsageTokens{
			{CacheReadTokens: 1_000_000},
			{InputTokens: 1_000, OutputTokens: 1_000},
		} {
			rowCost, rowErr := billing.CalculateCost(sku, usage, 1)
			require.Error(t, rowErr, "catalog fallback must not bill %+v", usage)
			require.Nil(t, rowCost)
		}
		// Unrelated catalog rows keep billing at their own rate.
		control, controlErr := billing.CalculateCost("ledger-control", service.UsageTokens{InputTokens: 1_000_000}, 1)
		require.NoError(t, controlErr)
		require.NotNil(t, control)
		require.InDelta(t, 3000.0, control.ActualCost, 1e-9)
		for sku, want := range map[string]float64{"tongyi-xiaomi-analysis-pro": 0.2, "tongyi-xiaomi-analysis-flash": 0.04} {
			m := autoHead.Models[sku]
			cost, billErr := billing.CalculateCost(sku, service.UsageTokens{CacheReadTokens: 1_000_000}, 1)
			t.Logf("%s issue=%q cost=%+v err=%v", sku, m.Issue, cost, billErr)
			require.Empty(t, m.Issue, sku)
			require.NotNil(t, m.Effective, sku)
			require.NotEmpty(t, autoHead.Entries[sku], sku)
			require.NoError(t, billErr, sku)
			require.NotNil(t, cost, sku)
			require.InDelta(t, want, cost.ActualCost, 1e-12, sku)
		}
	})
	t.Run("industry-catalog", func(t *testing.T) {
		// Alibaba's industry SKUs carry no qwen/qvq/qwq prefix. A verified
		// published rate must still surface under platform=qwen, otherwise the
		// channel price-sync dialog would silently drop them.
		for _, sku := range []string{"gui-plus", "gui-plus-2026-02-26", "tongyi-intent-detect-v3"} {
			require.NotNil(t, autoHead.Models[sku].Effective, sku)
			require.Contains(t, names.Data.Models, sku, "%s is published but missing from platform=qwen", sku)
		}
		// Vendor boundary: other vendors in the same cache tables are not
		// Alibaba's catalogue.
		for _, foreign := range []string{"kimi-k2.5", "glm-5.1"} {
			require.NotContains(t, names.Data.Models, foreign)
		}
	})
	model := autoHead.Models[qwenLedgerAuto]
	require.True(t, model.NativeCNY)
	require.Equal(t, "auto", model.Mode)
	require.Empty(t, model.Issue)
	require.NotNil(t, model.Auto)
	require.Equal(t, model.Auto, model.Effective)
	require.Equal(t, qwenLedgerAuto, model.Auto.Model)
	require.Equal(t, "alibaba", model.Auto.Provider)
	require.Equal(t, "CNY", model.Auto.Currency)
	require.Equal(t, "token", model.Auto.BillingMode)
	require.Equal(t, qwenLedgerPrice, model.Auto.SourceURL)
	require.Contains(t, model.Auto.Evidence, fmt.Sprintf("region=CN-Beijing; sha256:%x", sha256.Sum256(sources.documents[qwenLedgerPrice])))
	require.Contains(t, model.Auto.Evidence, fmt.Sprintf("%s sha256:%x", qwenLedgerCache, sha256.Sum256(sources.documents[qwenLedgerCache])))
	assertRates(map[string]float64{"input_cost_per_token": 2e-6, "output_cost_per_token": 12e-6,
		"cache_read_input_token_cost": .2e-6, "cache_creation_input_token_cost": 2.5e-6}, model.Auto.Rates)
	require.Len(t, model.Auto.Tiers, 1)
	require.Equal(t, 256_000, model.Auto.Tiers[0].Threshold)
	require.False(t, model.Auto.Tiers[0].Inclusive)
	assertRates(map[string]float64{"input_cost_per_token": 8e-6, "output_cost_per_token": 48e-6,
		"cache_read_input_token_cost": .8e-6, "cache_creation_input_token_cost": 10e-6}, model.Auto.Tiers[0].Rates)
	assertEntry(autoHead.Entries[qwenLedgerAuto], model.Auto)
	gap := autoHead.Models[qwenLedgerManual]
	require.True(t, gap.NativeCNY)
	require.Contains(t, gap.Issue, "cache")
	require.Nil(t, gap.Auto)
	require.Nil(t, gap.Effective)
	require.NotContains(t, autoHead.Entries, qwenLedgerManual)
	// The base catalog ships a same-named qwen-flash row at 0.000079/token.
	// This SKU has no managed CNY quote at all (two conflicting hit rates), so
	// the catalog row must never bill — not on the first sync, not after a
	// manual card is added, and not after that card is deleted.
	require.Contains(t, qwenLedgerCatalog, `"qwen-flash"`)
	for _, usage := range []service.UsageTokens{
		{InputTokens: 1_000_000},
		{OutputTokens: 1_000_000},
		{CacheReadTokens: 1_000_000},
	} {
		cost, err := billing.CalculateCost(qwenLedgerManual, usage, 1)
		t.Logf("%s before manual %+v cost=%+v err=%v", qwenLedgerManual, usage, cost, err)
		require.Error(t, err, "the catalog row must not bill %+v", usage)
		require.Nil(t, cost)
	}

	fetches := sources.calls.Load()
	const manualJSON = `{"input":17,"output":41,"cache_read":2,"cache_write":3}`
	saved := call(router, "manual PUT", http.MethodPut, fmt.Sprintf(`{"revision":%q,"enabled":true,"source_url":%q,"manual_overrides":{"qwen-flash":%s}}`, auto.Revision, auto.SourceURL, manualJSON), 200)
	require.NotEqual(t, auto.Revision, saved.Revision)
	reopened := call(router, "manual GET", http.MethodGet, "", 200)
	require.Equal(t, saved, reopened)
	manual, err := json.Marshal(reopened.ManualOverrides[qwenLedgerManual])
	require.NoError(t, err)
	require.JSONEq(t, manualJSON, string(manual))
	manualHead := readHead("manual", reopened, auto.Revision, projection, 4)
	m := manualHead.Models[qwenLedgerManual]
	require.True(t, m.NativeCNY)
	require.Equal(t, "manual", m.Mode)
	require.Nil(t, m.Auto)
	require.NotNil(t, m.Effective)
	require.Equal(t, qwenLedgerManual, m.Effective.Model)
	require.Equal(t, "SITE", m.Effective.Currency)
	require.Equal(t, "operator", m.Effective.Provider)
	require.Equal(t, "settings:pricing.cny_official", m.Effective.SourceURL)
	wantManual := map[string]float64{"input_cost_per_token": 17e-6, "output_cost_per_token": 41e-6,
		"cache_read_input_token_cost": 2e-6, "cache_creation_input_token_cost": 3e-6}
	assertRates(wantManual, m.Effective.Rates)
	assertEntry(manualHead.Entries[qwenLedgerManual], m.Effective)
	require.JSONEq(t, string(autoHead.Entries[qwenLedgerAuto]), string(manualHead.Entries[qwenLedgerAuto]))
	usage := service.UsageTokens{InputTokens: 1_000_000, OutputTokens: 1_000_000}
	cost, err := billing.CalculateCost(qwenLedgerManual, usage, 1)
	require.NoError(t, err)
	require.InDelta(t, 58.0, cost.ActualCost, 1e-9)

	// A fresh node has its own base catalog and an empty private projection.
	peerRouter, _, peerBilling, peerProjection := newNode()
	require.NotEqual(t, projection, peerProjection)
	peerRead := call(peerRouter, "fresh node GET", http.MethodGet, "", 200)
	require.Equal(t, saved, peerRead)
	readHead("fresh-node", peerRead, auto.Revision, peerProjection, 4)
	peerCost, err := peerBilling.CalculateCost(qwenLedgerManual, usage, 1)
	require.NoError(t, err)
	require.InDelta(t, cost.ActualCost, peerCost.ActualCost, 1e-9)
	// A node that only replays the committed revision reaches the same
	// fail-closed verdict for the contradicted SKU without refetching.
	peerCacheCost, peerCacheErr := peerBilling.CalculateCost("qwen-doc-turbo", service.UsageTokens{CacheReadTokens: 1_000_000}, 1)
	require.Error(t, peerCacheErr, "a fresh node must not bill the contradicted catalog row")
	require.Nil(t, peerCacheCost)
	// qwen-flash is still billed by its operator card at this point.
	peerManualCost, peerManualErr := peerBilling.CalculateCost(qwenLedgerManual, usage, 1)
	require.NoError(t, peerManualErr)
	require.InDelta(t, 58.0, peerManualCost.ActualCost, 1e-9)
	t.Logf("qwen-flash fixture cost: publisher=%g fresh-node=%g", cost.ActualCost, peerCost.ActualCost)

	call(router, "unsafe restore PUT", http.MethodPut, fmt.Sprintf(`{"revision":%q,"enabled":true,"source_url":%q,"manual_overrides":{}}`, saved.Revision, saved.SourceURL), 409)
	require.Equal(t, manualHead, readHead("restore-rejected", saved, auto.Revision, projection, 4))
	deleted := call(router, "delete PUT", http.MethodPut, fmt.Sprintf(`{"revision":%q,"enabled":true,"source_url":%q,"manual_overrides":{},"deleted_overrides":["qwen-flash"]}`, saved.Revision, saved.SourceURL), 200)
	require.NotEqual(t, saved.Revision, deleted.Revision)
	require.Empty(t, deleted.ManualOverrides)
	require.Equal(t, deleted, call(router, "delete GET", http.MethodGet, "", 200))
	deletedHead := readHead("deleted", deleted, saved.Revision, projection, 5)
	require.NotContains(t, deletedHead.Models, qwenLedgerManual)
	require.NotContains(t, deletedHead.Entries, qwenLedgerManual)
	require.JSONEq(t, string(autoHead.Entries[qwenLedgerAuto]), string(deletedHead.Entries[qwenLedgerAuto]))
	// The deletion itself must stop the same-named catalog row: the model row
	// is gone, so the decision is carried by the revision's catalog_withheld
	// set, which a fresh node reads back from PG without any refetch.
	require.Contains(t, deletedHead.CatalogWithheld, qwenLedgerManual,
		"an explicit deletion of the only managed price must persist a withholding tombstone")
	deleteRouter, _, deleteBilling, _ := newNode()
	require.Equal(t, deleted, call(deleteRouter, "after-delete fresh GET", http.MethodGet, "", 200))
	for _, node := range []struct {
		name string
		b    *service.BillingService
	}{{"publisher", billing}, {"fresh", deleteBilling}} {
		for _, u := range []service.UsageTokens{
			{InputTokens: 1_000_000},
			{OutputTokens: 1_000_000},
			{CacheReadTokens: 1_000_000},
		} {
			cost, billErr := node.b.CalculateCost(qwenLedgerManual, u, 1)
			t.Logf("%s after-delete %+v cost=%+v err=%v", node.name, u, cost, billErr)
			require.Error(t, billErr, "%s must fail closed for %+v once the card is deleted", node.name, u)
			require.Nil(t, cost)
		}
		// Positive controls survive the tombstone.
		control, controlErr := node.b.CalculateCost("ledger-control", service.UsageTokens{InputTokens: 1_000_000}, 1)
		require.NoError(t, controlErr, node.name)
		require.InDelta(t, 3000.0, control.ActualCost, 1e-9, node.name)
		// The independently verified tiered quote still bills.
		autoCost, autoErr := node.b.CalculateCost(qwenLedgerAuto, service.UsageTokens{InputTokens: 1_000_000}, 1)
		require.NoError(t, autoErr, node.name)
		require.NotNil(t, autoCost, node.name)
		t.Logf("%s %s tiered input cost=%g", node.name, qwenLedgerAuto, autoCost.ActualCost)
	}
	require.Equal(t, fetches, sources.calls.Load(), "admin writes and reads must not fetch upstream documents")
}

func openQwenLedgerPostgres(t *testing.T) (*sql.DB, config.DatabaseConfig) {
	t.Helper()
	socket := os.Getenv("QWEN_LEDGER_TEST_SOCKET")
	if socket == "" {
		t.Skip("set QWEN_LEDGER_TEST_SOCKET to a disposable PostgreSQL 18 data/socket directory")
	}
	require.True(t, filepath.IsAbs(socket))
	socket, err := filepath.EvalSymlinks(socket)
	require.NoError(t, err)
	require.Equal(t, "pgdata", filepath.Base(socket))
	require.False(t, strings.ContainsAny(socket, " 	\r\n'\\,"), "socket path cannot require escaping in the production config DSN")
	endpoint, err := os.Stat(filepath.Join(socket, fmt.Sprintf(".s.PGSQL.%d", qwenLedgerPort)))
	require.NoError(t, err)
	require.NotZero(t, endpoint.Mode()&os.ModeSocket)
	dbConfig := config.DatabaseConfig{Host: socket, Port: qwenLedgerPort, User: qwenLedgerDB, DBName: qwenLedgerDB, SSLMode: "disable"}
	dsn := url.URL{Scheme: "postgres", User: url.User(qwenLedgerDB), Path: "/" + qwenLedgerDB, RawQuery: url.Values{
		"host": {socket}, "port": {strconv.Itoa(qwenLedgerPort)}, "sslmode": {"disable"}, "connect_timeout": {"5"},
	}.Encode()}
	root, err := sql.Open("postgres", dsn.String())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, root.Close()) })
	var dataDir, database, role, listeners string
	var version int
	var unixSocket bool
	require.NoError(t, root.QueryRowContext(t.Context(), `SELECT current_setting('data_directory'), current_database(), current_user,
		current_setting('listen_addresses'), current_setting('server_version_num')::int, inet_server_addr() IS NULL`).
		Scan(&dataDir, &database, &role, &listeners, &version, &unixSocket))
	require.Equal(t, socket, dataDir)
	require.Equal(t, qwenLedgerDB, database)
	require.Equal(t, qwenLedgerDB, role)
	require.Empty(t, listeners)
	require.True(t, unixSocket)
	require.Equal(t, 18, version/10000)
	id := uuid.New()
	schema := fmt.Sprintf("qwen_ledger_%x", id[:])
	ident := pq.QuoteIdentifier(schema)
	_, err = root.ExecContext(t.Context(), `CREATE SCHEMA `+ident)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := root.ExecContext(ctx, `DROP SCHEMA `+ident+` CASCADE`)
		require.NoError(t, err)
	})
	params := dsn.Query()
	params.Set("search_path", schema)
	dsn.RawQuery = params.Encode()
	db, err := sql.Open("postgres", dsn.String())
	require.NoError(t, err)
	db.SetMaxOpenConns(4)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	for _, name := range []string{"916_model_pricing_sync_history.sql", "921_price_sync_revisions.sql"} {
		ddl, err := os.ReadFile(filepath.Join("../../../migrations", name))
		require.NoError(t, err)
		_, err = db.ExecContext(t.Context(), string(ddl))
		require.NoError(t, err, name)
	}
	t.Logf("isolated PostgreSQL version_num=%d unix_socket=%t db=%s data_directory=%s schema=%s", version, unixSocket, database, dataDir, schema)
	return db, dbConfig
}

// An operator card can be created before the first automatic collection ever
// runs. Nothing has marked the SKU as native CNY at that point — the row is
// built from the card alone — so deleting the card used to drop the model row
// without a withholding tombstone and the same-named base catalog row billed
// input, output and cache hits again, on both the publishing node and any node
// replaying the committed revision. The native policy is a property of the
// documented SKU, so the card carries it from the first write.
func TestQwenPriceSyncLedgerManualBeforeFirstSyncPostgres(t *testing.T) {
	db, dbConfig := openQwenLedgerPostgres(t)
	t.Setenv("BACKGROUND_JOBS_ENABLED", "false")
	newNode := func() (*gin.Engine, *service.ModelPricingSyncService, *service.BillingService) {
		t.Helper()
		dir := t.TempDir()
		cfg := &config.Config{Database: dbConfig}
		cfg.Pricing.DataDir = dir
		cfg.Pricing.OverrideFile = filepath.Join(dir, "legacy.json")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "model_pricing.json"), []byte(qwenLedgerCatalog), 0600))
		catalog, err := service.ProvidePricingService(cfg, nil)
		require.NoError(t, err)
		t.Cleanup(catalog.Stop)
		history := repository.NewModelPricingSyncHistoryRepository(db)
		publisher, err := service.ProvideModelPricingSyncService(cfg, catalog, history, nil, nil, repository.ProvidePriceSyncPublishStore(db, cfg))
		require.NoError(t, err)
		h := admin.NewModelPricingSyncHandler(publisher, history)
		router := gin.New()
		router.GET(qwenLedgerRoute, h.GetCNYOfficialConfig)
		router.PUT(qwenLedgerRoute, h.UpdateCNYOfficialConfig)
		return router, publisher, service.NewBillingService(cfg, catalog)
	}
	call := func(router *gin.Engine, label, method, body string, status int) service.CNYOfficialPricingSettings {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), method, qwenLedgerRoute, bytes.NewBufferString(body))
		if method == http.MethodPut {
			req.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		t.Logf("%s HTTP %d raw=%s", label, w.Code, w.Body.Bytes())
		require.Equal(t, status, w.Code, w.Body.String())
		var response struct {
			Code    int                                `json:"code"`
			Message string                             `json:"message"`
			Data    service.CNYOfficialPricingSettings `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
		require.Zero(t, response.Code)
		require.Equal(t, "success", response.Message)
		return response.Data
	}
	head := func(label string) qwenLedgerSnapshot {
		t.Helper()
		var snapshot []byte
		require.NoError(t, db.QueryRowContext(t.Context(),
			`SELECT snapshot FROM price_sync_revisions ORDER BY seq DESC LIMIT 1`).Scan(&snapshot))
		var got qwenLedgerSnapshot
		require.NoError(t, json.Unmarshal(snapshot, &got))
		if dir := os.Getenv("QWEN_LEDGER_EVIDENCE_DIR"); dir != "" {
			require.NoError(t, os.WriteFile(filepath.Join(dir, label+"-snapshot.json"), snapshot, 0600))
		}
		return got
	}

	router, publisher, billing := newNode()
	initial := call(router, "manual-first initial GET", http.MethodGet, "", 200)
	require.False(t, initial.Enabled)
	// The only write before any Sync: an operator card for a documented
	// Beijing SKU. Sync is never called in this test.
	saved := call(router, "manual-first card PUT", http.MethodPut,
		fmt.Sprintf(`{"revision":%q,"enabled":true,"source_url":%q,"manual_overrides":{%q:{"input":17,"output":41,"cache_read":2,"cache_write":3}}}`,
			initial.Revision, qwenLedgerCNY, qwenLedgerManual), 200)
	cardHead := head("manual-first-card")
	require.Contains(t, cardHead.Models, qwenLedgerManual)
	require.True(t, cardHead.Models[qwenLedgerManual].NativeCNY,
		"a documented Beijing SKU is native CNY before any collection runs")
	require.Equal(t, "manual", cardHead.Models[qwenLedgerManual].Mode)
	usage := service.UsageTokens{InputTokens: 1_000_000, OutputTokens: 1_000_000}
	cost, err := billing.CalculateCost(qwenLedgerManual, usage, 1)
	require.NoError(t, err)
	require.InDelta(t, 58.0, cost.ActualCost, 1e-9)
	t.Logf("manual card before first sync: native=%t cost=%g status=%s", cardHead.Models[qwenLedgerManual].NativeCNY, cost.ActualCost, publisher.Status()["active_revision"])

	deleted := call(router, "manual-first delete PUT", http.MethodPut,
		fmt.Sprintf(`{"revision":%q,"enabled":true,"source_url":%q,"manual_overrides":{},"deleted_overrides":[%q]}`,
			saved.Revision, qwenLedgerCNY, qwenLedgerManual), 200)
	require.NotContains(t, deleted.ManualOverrides, qwenLedgerManual)
	require.Equal(t, deleted, call(router, "manual-first delete GET", http.MethodGet, "", 200))
	deletedHead := head("manual-first-deleted")
	require.NotContains(t, deletedHead.Models, qwenLedgerManual)
	require.NotContains(t, deletedHead.Entries, qwenLedgerManual)
	require.Contains(t, deletedHead.CatalogWithheld, qwenLedgerManual,
		"deleting the only managed price must persist a withholding tombstone even without a prior sync")
	t.Logf("manual-first deleted: revision=%s tombstone=%q", deleted.Revision, deletedHead.CatalogWithheld[qwenLedgerManual])

	freshRouter, _, freshBilling := newNode()
	require.Equal(t, deleted, call(freshRouter, "manual-first fresh GET", http.MethodGet, "", 200))
	for _, node := range []struct {
		name string
		b    *service.BillingService
	}{{"publisher", billing}, {"fresh", freshBilling}} {
		for _, u := range []service.UsageTokens{
			{InputTokens: 1_000_000},
			{OutputTokens: 1_000_000},
			{CacheReadTokens: 1_000_000},
		} {
			got, billErr := node.b.CalculateCost(qwenLedgerManual, u, 1)
			t.Logf("%s manual-first %+v cost=%+v err=%v", node.name, u, got, billErr)
			require.Error(t, billErr, "%s must fail closed for %+v after the card deletion", node.name, u)
			require.Nil(t, got)
		}
		control, controlErr := node.b.CalculateCost("ledger-control", service.UsageTokens{InputTokens: 1_000_000}, 1)
		require.NoError(t, controlErr, node.name)
		require.InDelta(t, 3000.0, control.ActualCost, 1e-9, node.name)
	}
}

// A revision committed by an older build stores the operator card without any
// native marker: the flag did not exist yet. The first operation on the
// upgraded node is an explicit deletion of that card — no re-save, no Sync —
// so nothing has refreshed the row's identity. Reading only the stored
// NativeCNY would call the SKU foreign, drop the model row without a
// tombstone, and let the same-named base catalog row bill input, output and
// cache hits again on the publishing node and on any node replaying the
// committed revision. The identity has to come from the SKU name, which the
// native policy already recognizes.
func TestQwenPriceSyncLedgerLegacyCardUpgradePostgres(t *testing.T) {
	db, dbConfig := openQwenLedgerPostgres(t)
	t.Setenv("BACKGROUND_JOBS_ENABLED", "false")
	// The revision the older build wrote: a manual card, its projection, and
	// no native_cny / catalog_withheld anywhere.
	legacy := []byte(`{"revision":"legacy-upgrade-revision","settings":{"enabled":true,` +
		`"source_url":"https://raw.githubusercontent.com/basellm/llm-metadata/main/dist/api/all.json",` +
		`"manual_overrides":{"qwen-flash":{"input":17,"output":41,"cache_read":2,"cache_write":3}}},` +
		`"models":{"qwen-flash":{"mode":"manual","effective":{"model":"qwen-flash","provider":"operator",` +
		`"currency":"SITE","billing_mode":"token","rates":{"cache_creation_input_token_cost":0.000003,` +
		`"cache_read_input_token_cost":0.000002,"input_cost_per_token":0.000017,"output_cost_per_token":0.000041},` +
		`"source_url":"settings:pricing.cny_official","evidence":"sha256:legacy-operator-card",` +
		`"verified_at":"2026-11-30T01:55:33.581001Z"}}},` +
		`"entries":{"qwen-flash":{"cache_creation_input_token_cost":0.000003,"cache_read_input_token_cost":0.000002,` +
		`"glory_billing_mode":"token","glory_price_source":{"currency":"SITE","evidence":"sha256:legacy-operator-card",` +
		`"provider":"operator","url":"settings:pricing.cny_official"},"input_cost_per_token":0.000017,` +
		`"output_cost_per_token":0.000041}}}`)
	_, err := db.ExecContext(t.Context(), `INSERT INTO price_sync_revisions(revision,snapshot) VALUES ($1,$2::jsonb)`,
		"legacy-upgrade-revision", string(legacy))
	require.NoError(t, err)

	newNode := func() (*gin.Engine, *service.ModelPricingSyncService, *service.BillingService) {
		t.Helper()
		dir := t.TempDir()
		cfg := &config.Config{Database: dbConfig}
		cfg.Pricing.DataDir = dir
		cfg.Pricing.OverrideFile = filepath.Join(dir, "legacy.json")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "model_pricing.json"), []byte(qwenLedgerCatalog), 0600))
		catalog, err := service.ProvidePricingService(cfg, nil)
		require.NoError(t, err)
		t.Cleanup(catalog.Stop)
		history := repository.NewModelPricingSyncHistoryRepository(db)
		publisher, err := service.ProvideModelPricingSyncService(cfg, catalog, history, nil, nil, repository.ProvidePriceSyncPublishStore(db, cfg))
		require.NoError(t, err)
		h := admin.NewModelPricingSyncHandler(publisher, history)
		router := gin.New()
		router.GET(qwenLedgerRoute, h.GetCNYOfficialConfig)
		router.PUT(qwenLedgerRoute, h.UpdateCNYOfficialConfig)
		return router, publisher, service.NewBillingService(cfg, catalog)
	}
	call := func(router *gin.Engine, label, method, body string, status int) service.CNYOfficialPricingSettings {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), method, qwenLedgerRoute, bytes.NewBufferString(body))
		if method == http.MethodPut {
			req.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		t.Logf("%s HTTP %d raw=%s", label, w.Code, w.Body.Bytes())
		require.Equal(t, status, w.Code, w.Body.String())
		var response struct {
			Code    int                                `json:"code"`
			Message string                             `json:"message"`
			Data    service.CNYOfficialPricingSettings `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
		require.Zero(t, response.Code)
		require.Equal(t, "success", response.Message)
		return response.Data
	}
	head := func(label string) qwenLedgerSnapshot {
		t.Helper()
		var snapshot []byte
		require.NoError(t, db.QueryRowContext(t.Context(),
			`SELECT snapshot FROM price_sync_revisions ORDER BY seq DESC LIMIT 1`).Scan(&snapshot))
		var got qwenLedgerSnapshot
		require.NoError(t, json.Unmarshal(snapshot, &got))
		t.Logf("%s revision=%s models=%v entries=%v catalog_withheld=%v manual_overrides=%v",
			label, got.Revision, keysOf(got.Models), keysOf(got.Entries), got.CatalogWithheld, got.Settings.ManualOverrides)
		if dir := os.Getenv("QWEN_LEDGER_EVIDENCE_DIR"); dir != "" {
			require.NoError(t, os.WriteFile(filepath.Join(dir, label+"-snapshot.json"), snapshot, 0600))
		}
		return got
	}

	router, _, billing := newNode()
	read := call(router, "legacy upgrade GET", http.MethodGet, "", 200)
	require.Equal(t, "legacy-upgrade-revision", read.ActiveRevision)
	require.Contains(t, read.ManualOverrides, qwenLedgerManual)
	stored := head("legacy-upgrade-read")
	require.False(t, stored.Models[qwenLedgerManual].NativeCNY,
		"the fixture must reproduce a stored row without the native marker")
	require.Empty(t, stored.CatalogWithheld)
	usage := service.UsageTokens{InputTokens: 1_000_000, OutputTokens: 1_000_000}
	cardCost, err := billing.CalculateCost(qwenLedgerManual, usage, 1)
	require.NoError(t, err)
	require.InDelta(t, 58.0, cardCost.ActualCost, 1e-9)

	// The very first operation on the upgraded node is the deletion.
	deleted := call(router, "legacy upgrade delete PUT", http.MethodPut,
		fmt.Sprintf(`{"revision":%q,"enabled":true,"source_url":%q,"manual_overrides":{},"deleted_overrides":[%q]}`,
			read.ActiveRevision, read.SourceURL, qwenLedgerManual), 200)
	require.NotContains(t, deleted.ManualOverrides, qwenLedgerManual)
	require.Equal(t, deleted, call(router, "legacy upgrade delete GET", http.MethodGet, "", 200))
	deletedHead := head("legacy-upgrade-deleted")
	require.NotContains(t, deletedHead.Models, qwenLedgerManual)
	require.NotContains(t, deletedHead.Entries, qwenLedgerManual)
	require.Contains(t, deletedHead.CatalogWithheld, qwenLedgerManual,
		"a legacy card without the native marker must still withhold the catalog row on deletion")

	freshRouter, _, freshBilling := newNode()
	require.Equal(t, deleted, call(freshRouter, "legacy upgrade fresh GET", http.MethodGet, "", 200))
	for _, node := range []struct {
		name string
		b    *service.BillingService
	}{{"publisher", billing}, {"fresh", freshBilling}} {
		for _, u := range []service.UsageTokens{
			{InputTokens: 1_000_000},
			{OutputTokens: 1_000_000},
			{CacheReadTokens: 1_000_000},
		} {
			got, billErr := node.b.CalculateCost(qwenLedgerManual, u, 1)
			t.Logf("%s legacy-upgrade %+v cost=%+v err=%v", node.name, u, got, billErr)
			require.Error(t, billErr, "%s must fail closed for %+v after the legacy card deletion", node.name, u)
			require.Nil(t, got)
		}
		control, controlErr := node.b.CalculateCost("ledger-control", service.UsageTokens{InputTokens: 1_000_000}, 1)
		require.NoError(t, controlErr, node.name)
		require.InDelta(t, 3000.0, control.ActualCost, 1e-9, node.name)
	}
}

func keysOf[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
