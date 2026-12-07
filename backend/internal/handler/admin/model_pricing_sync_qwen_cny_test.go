//go:build unit

package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type qwenCNYHandlerStore struct {
	mu  sync.Mutex
	raw []byte
}

func (s *qwenCNYHandlerStore) WithPriceSyncHead(_ context.Context, f func([]byte) (string, []byte, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, next, err := f(append([]byte(nil), s.raw...))
	if err != nil {
		return err
	}
	if next != nil {
		s.raw = append([]byte(nil), next...)
	}
	return nil
}

func (s *qwenCNYHandlerStore) snapshot() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.raw...)
}

type qwenCNYHandlerSettingsReader struct{}

func (qwenCNYHandlerSettingsReader) GetRawSettings(context.Context, []string) (map[string]string, error) {
	return map[string]string{}, nil
}

type qwenCNYHandlerEnvelope struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func TestModelPricingSyncQwenCNYHandlerGETPUTRoundTrip(t *testing.T) {
	gin.SetMode(gin.TestMode)

	dataDir := t.TempDir()
	overridePath := filepath.Join(dataDir, "overrides.json")
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "model_pricing.json"), []byte(`{"sentinel":{"input_cost_per_token":0.003}}`), 0600))

	store := &qwenCNYHandlerStore{}
	pricingCfg := &config.Config{}
	pricingCfg.Pricing.DataDir = dataDir
	pricingCfg.Pricing.OverrideFile = overridePath
	pricing := service.NewPricingService(pricingCfg, nil)
	syncService := service.NewModelPricingSyncService(&service.ModelPricingSyncConfig{
		OverrideFile:       overridePath,
		LegacyOverrideFile: filepath.Join(dataDir, "v1.json"),
		Store:              store,
		SettingsReader:     qwenCNYHandlerSettingsReader{},
	}, pricing, nil, nil)
	handler := NewModelPricingSyncHandler(syncService, nil)

	router := gin.New()
	admin := router.Group("/api/v1/admin")
	admin.GET("/model-pricing-sync/cny-official", handler.GetCNYOfficialConfig)
	admin.PUT("/model-pricing-sync/cny-official", handler.UpdateCNYOfficialConfig)

	get := func() *service.CNYOfficialPricingSettings {
		t.Helper()
		res := httptest.NewRecorder()
		router.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/api/v1/admin/model-pricing-sync/cny-official", nil))
		require.Equal(t, http.StatusOK, res.Code, res.Body.String())
		var envelope qwenCNYHandlerEnvelope
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &envelope))
		require.Equal(t, 0, envelope.Code)
		require.Equal(t, "success", envelope.Message)
		var settings service.CNYOfficialPricingSettings
		require.NoError(t, json.Unmarshal(envelope.Data, &settings))
		return &settings
	}
	put := func(body []byte) *service.CNYOfficialPricingSettings {
		t.Helper()
		request := httptest.NewRequest(http.MethodPut, "/api/v1/admin/model-pricing-sync/cny-official", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		res := httptest.NewRecorder()
		router.ServeHTTP(res, request)
		require.Equal(t, http.StatusOK, res.Code, res.Body.String())
		var envelope qwenCNYHandlerEnvelope
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &envelope))
		require.Equal(t, 0, envelope.Code)
		require.Equal(t, "success", envelope.Message)
		var settings service.CNYOfficialPricingSettings
		require.NoError(t, json.Unmarshal(envelope.Data, &settings))
		return &settings
	}

	initial := get()
	require.False(t, initial.Enabled)
	require.Equal(t, "https://raw.githubusercontent.com/basellm/llm-metadata/main/dist/api/all.json", initial.SourceURL)
	require.Empty(t, initial.ManualOverrides)
	require.NotEmpty(t, initial.Revision)
	require.Equal(t, initial.Revision, initial.ActiveRevision)

	initial.Enabled = true
	initial.ManualOverrides = map[string]service.CNYOfficialManualPrice{
		" QWEN-FLASH ": {Input: 17, Output: 41, CacheRead: 2, CacheWrite: 3},
	}
	body, err := json.Marshal(initial)
	require.NoError(t, err)
	saved := put(body)
	require.True(t, saved.Enabled)
	require.Equal(t, initial.SourceURL, saved.SourceURL)
	// A1：键只做 TrimSpace，原样保留运营写法（这里是大写），不再折叠成小写。
	require.Contains(t, saved.ManualOverrides, "QWEN-FLASH")
	require.Equal(t, 17.0, saved.ManualOverrides["QWEN-FLASH"].Input)
	require.Equal(t, 41.0, saved.ManualOverrides["QWEN-FLASH"].Output)
	require.NotContains(t, saved.ManualOverrides, "qwen-flash", "不得出现全小写键")
	require.NotEqual(t, initial.Revision, saved.Revision)
	require.Equal(t, saved.Revision, saved.ActiveRevision)

	reopened := get()
	require.Equal(t, saved.Revision, reopened.Revision)
	require.Equal(t, saved.ActiveRevision, reopened.ActiveRevision)
	// A1：回读也必须保留运营原始写法（QWEN-FLASH），不得折叠成小写。
	require.JSONEq(t, `{"QWEN-FLASH":{"input":17,"output":41,"cache_read":2,"cache_write":3}}`, mustMarshalQwenCNY(t, reopened.ManualOverrides))

	deletePayload, err := json.Marshal(map[string]any{
		"enabled":          reopened.Enabled,
		"source_url":       reopened.SourceURL,
		"manual_overrides": map[string]any{},
		"revision":         reopened.Revision,
		// A3：删除名单按大小写不敏感匹配，用小写写法删掉大写行。
		"deleted_overrides": []string{"qwen-flash"},
	})
	require.NoError(t, err)
	deleted := put(deletePayload)
	require.Empty(t, deleted.ManualOverrides)
	require.NotEqual(t, reopened.Revision, deleted.Revision)
	require.Equal(t, deleted.Revision, deleted.ActiveRevision)
	require.Empty(t, get().ManualOverrides)

	var head struct {
		Revision string                             `json:"revision"`
		Settings service.CNYOfficialPricingSettings `json:"settings"`
		Models   map[string]json.RawMessage         `json:"models"`
		Entries  map[string]json.RawMessage         `json:"entries"`
	}
	require.NoError(t, json.Unmarshal(store.snapshot(), &head))
	require.Equal(t, deleted.Revision, head.Revision)
	require.NotContains(t, head.Settings.ManualOverrides, "qwen-flash")
	require.NotContains(t, head.Models, "qwen-flash")
	require.NotContains(t, head.Entries, "qwen-flash")
	overrides, err := os.ReadFile(overridePath)
	require.NoError(t, err)
	require.NotContains(t, string(overrides), "qwen-flash")
}

func mustMarshalQwenCNY(t *testing.T, value any) string {
	t.Helper()
	b, err := json.Marshal(value)
	require.NoError(t, err)
	return string(b)
}
