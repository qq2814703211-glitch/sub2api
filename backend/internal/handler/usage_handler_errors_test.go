package handler

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type usageErrorSettings struct {
	service.SettingRepository
	allowed string
}

func (s *usageErrorSettings) GetMultiple(_ context.Context, _ []string) (map[string]string, error) {
	return map[string]string{service.SettingKeyAllowUserViewErrorRequests: s.allowed}, nil
}

type usageErrorHandlerRepo struct {
	service.OpsRepository
	filter           *service.OpsErrorLogFilter
	caller           int64
	returnLowerBound bool
}

func (r *usageErrorHandlerRepo) ListErrorLogs(_ context.Context, f *service.OpsErrorLogFilter) (*service.OpsErrorLogList, error) {
	r.filter = f
	list := &service.OpsErrorLogList{
		Errors: []*service.OpsErrorLog{{ID: -20, Type: "usage_incomplete"}}, Total: 12, Page: f.Page, PageSize: f.PageSize,
	}
	if f.AllowPartialTotal && r.returnLowerBound {
		list.Total = 9
		list.TotalIsLowerBound = true
	}
	return list, nil
}

func (r *usageErrorHandlerRepo) GetUsageRequestError(_ context.Context, id int64, userID *int64) (*service.OpsErrorLogDetail, error) {
	r.caller = *userID
	if id != -20 {
		return nil, sql.ErrNoRows
	}
	return &service.OpsErrorLogDetail{
		OpsErrorLog: service.OpsErrorLog{
			ID: id, Phase: "internal", Type: "usage_incomplete", UserID: userID, Model: "model",
			UserEmail: "fixture@example.invalid", UpstreamEndpoint: "internal-endpoint", APIKeyID: userID,
		},
		APIKeyPrefix: "example-key-prefix",
	}, nil
}

func TestUserUsageErrorScopeRequiresVisibilityAndRedactsDetail(t *testing.T) {
	gin.SetMode(gin.TestMode)
	settings := &usageErrorSettings{allowed: "false"}
	repo := &usageErrorHandlerRepo{}
	cfg := &config.Config{}
	ops := service.NewOpsService(repo, nil, cfg, nil, nil, nil, nil, nil, nil, nil, nil)
	h := NewUsageHandler(nil, nil, ops, service.NewSettingService(settings, cfg), nil)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		if c.GetHeader("X-Test-Actor") != "" {
			c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 42})
		}
	})
	router.GET("/usage/errors", h.ListErrors)
	router.GET("/usage/errors/:id", h.GetErrorDetail)
	call := func(path string, authenticated bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if authenticated {
			req.Header.Set("X-Test-Actor", "yes")
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	list := "/usage/errors?api_key_id=11&category=usage_incomplete&status_code=0&page=8&page_size=1&user_id=99"
	detail := "/usage/errors/-20?user_id=99"
	for _, path := range []string{list, detail} {
		require.Equal(t, http.StatusUnauthorized, call(path, false).Code)
		require.Equal(t, http.StatusForbidden, call(path, true).Code)
	}
	require.Nil(t, repo.filter)
	require.Zero(t, repo.caller)
	settings.allowed = "true"
	require.Equal(t, http.StatusOK, call(list, true).Code)
	require.True(t, repo.filter.UsageRequests)
	require.EqualValues(t, 42, *repo.filter.UserID)
	require.EqualValues(t, 11, *repo.filter.APIKeyID)
	require.Equal(t, 8, repo.filter.Page)
	require.Equal(t, []int{0}, repo.filter.StatusCodes)
	require.Equal(t, []string{"usage_incomplete"}, repo.filter.ErrorTypesAny)
	for _, tc := range []struct {
		name         string
		query        string
		allowPartial bool
		lower        bool
	}{
		{name: "default"},
		{name: "partial", query: "&exact_total=%20false%20", allowPartial: true, lower: true},
		{name: "partial with exact result", query: "&exact_total=false", allowPartial: true},
		{name: "exact", query: "&exact_total=true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo.returnLowerBound = tc.lower
			rec := call(list+tc.query, true)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.True(t, repo.filter.UsageRequests)
			require.Equal(t, tc.allowPartial, repo.filter.AllowPartialTotal)
			data := gjson.Get(rec.Body.String(), "data")
			flag := data.Get("total_is_lower_bound")
			require.Equal(t, tc.lower, flag.Exists())
			require.Equal(t, tc.lower, flag.Bool())
			total := int64(12)
			if tc.lower {
				total = 9
			}
			require.Equal(t, total, data.Get("total").Int())
			require.Equal(t, total, data.Get("pages").Int())
			require.EqualValues(t, 8, data.Get("page").Int())
			require.EqualValues(t, 1, data.Get("page_size").Int())
			require.EqualValues(t, -20, data.Get("items.0.id").Int())
		})
	}
	f := repo.filter
	require.Equal(t, http.StatusBadRequest, call(list+"&exact_total=invalid", true).Code)
	require.Same(t, f, repo.filter)
	res := call(detail, true)
	require.Equal(t, http.StatusOK, res.Code)
	require.EqualValues(t, 42, repo.caller)
	var envelope struct {
		Data map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(res.Body.Bytes(), &envelope))
	require.EqualValues(t, -20, envelope.Data["id"])
	require.Equal(t, "usage_incomplete", envelope.Data["category"])
	require.EqualValues(t, 0, envelope.Data["status_code"])
	for _, field := range []string{"user_id", "api_key_id", "api_key_prefix", "user_email", "upstream_endpoint"} {
		require.NotContains(t, envelope.Data, field)
	}
	require.Equal(t, http.StatusNotFound, call("/usage/errors/-21", true).Code)
	require.Equal(t, http.StatusBadRequest, call("/usage/errors/0", true).Code)
}
