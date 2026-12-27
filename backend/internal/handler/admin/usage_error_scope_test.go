package admin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type adminUsageErrorRepo struct {
	service.OpsRepository
	filter           *service.OpsErrorLogFilter
	returnLowerBound bool
}

func (r *adminUsageErrorRepo) ListErrorLogs(_ context.Context, filter *service.OpsErrorLogFilter) (*service.OpsErrorLogList, error) {
	r.filter = filter
	list := &service.OpsErrorLogList{
		Errors: []*service.OpsErrorLog{{ID: 11}}, Total: 9, Page: filter.Page, PageSize: filter.PageSize,
	}
	if filter.AllowPartialTotal && r.returnLowerBound {
		list.Total = 3
		list.TotalIsLowerBound = true
	}
	return list, nil
}

func (r *adminUsageErrorRepo) GetUsageRequestError(_ context.Context, id int64, _ *int64) (*service.OpsErrorLogDetail, error) {
	return &service.OpsErrorLogDetail{OpsErrorLog: service.OpsErrorLog{ID: id, Type: "usage_incomplete"}}, nil
}

func TestAdminUsageErrorScopeFromHTTP(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := &adminUsageErrorRepo{}
	cfg := &config.Config{}
	cfg.Ops.Enabled = true
	ops := service.NewOpsService(repo, nil, cfg, nil, nil, nil, nil, nil, nil, nil, nil)
	h := NewOpsHandler(ops)
	router := gin.New()
	router.GET("/admin/ops/request-errors", h.ListRequestErrors)
	router.GET("/admin/ops/request-errors/:id", h.GetRequestError)
	router.GET("/admin/ops/errors/:id", h.GetErrorLogByID)
	call := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}
	base := "/admin/ops/request-errors"
	query := "?start_time=2026-10-30T04:00:00Z&end_time=2026-11-29T05:00:00Z&view=all&user_id=42&api_key_id=7&group_id=11&account_id=19&model=m&status_codes=0&category=usage_incomplete&sort_by=status_code&sort_order=asc"
	require.Equal(t, http.StatusBadRequest, call(base+query).Code)
	require.Equal(t, http.StatusOK, call(base+query+"&request_scope=usage").Code)
	f := repo.filter
	require.True(t, f.UsageRequests)
	require.True(t, f.ExcludeCountTokens)
	require.False(t, f.AllowPartialTotal)
	require.EqualValues(t, 42, *f.UserID)
	require.EqualValues(t, 7, *f.APIKeyID)
	require.EqualValues(t, 11, *f.GroupID)
	require.EqualValues(t, 19, *f.AccountID)
	require.Equal(t, "m", f.Model)
	require.Equal(t, []int{0}, f.StatusCodes)
	require.Equal(t, []string{"usage_incomplete"}, f.ErrorTypesAny)
	require.Equal(t, "status_code", f.SortBy)
	require.Equal(t, "asc", f.SortOrder)
	require.Equal(t, "2026-11-29 05:00:00 +0000 UTC", f.EndTime.String())
	require.Equal(t, http.StatusBadRequest, call(base+"?request_scope=usage&user_id=-1").Code)
	require.Equal(t, http.StatusBadRequest, call(base+"?request_scope=usage&api_key_id=0").Code)
	for _, tc := range []struct {
		name         string
		query        string
		allowPartial bool
		lower        bool
	}{
		{name: "usage default", query: "&request_scope=usage"},
		{name: "usage partial", query: "&request_scope=usage&exact_total=false", allowPartial: true, lower: true},
		{name: "usage partial with exact result", query: "&request_scope=usage&exact_total=false", allowPartial: true},
		{name: "usage exact", query: "&request_scope=usage&exact_total=true"},
		{name: "ordinary ops", query: "&exact_total=false"},
		{name: "sla terminal", query: "&request_scope=sla_terminal&exact_total=invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo.returnLowerBound = tc.lower
			rec := call(base + "?page=2&page_size=1" + tc.query)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Equal(t, tc.allowPartial, repo.filter.AllowPartialTotal)
			data := gjson.Get(rec.Body.String(), "data")
			flag := data.Get("total_is_lower_bound")
			require.Equal(t, tc.lower, flag.Exists())
			require.Equal(t, tc.lower, flag.Bool())
			total := int64(9)
			if tc.lower {
				total = 3
			}
			require.Equal(t, total, data.Get("total").Int())
			require.Equal(t, total, data.Get("pages").Int())
			require.EqualValues(t, 2, data.Get("page").Int())
			require.EqualValues(t, 1, data.Get("page_size").Int())
			require.EqualValues(t, 11, data.Get("items.0.id").Int())
		})
	}
	f = repo.filter
	require.Equal(t, http.StatusBadRequest, call(base+"?request_scope=usage&exact_total=invalid").Code)
	require.Same(t, f, repo.filter)
	rec := call(base + "/-11")
	require.Equal(t, http.StatusOK, rec.Code)
	require.EqualValues(t, -11, gjson.Get(rec.Body.String(), "data.id").Int())
	require.Equal(t, http.StatusBadRequest, call("/admin/ops/errors/-11").Code)
}
