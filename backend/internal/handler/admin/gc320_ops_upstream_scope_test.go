//go:build unit

package admin

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// Use the SLA suite's ephemeral, migrated database (GC320_SLA_TEST_POSTGRES_DSN).
func TestGC320OpsUpstreamScope(t *testing.T) {
	db := gc320SLANewIsolatedDB(t, gc320SLAHTTPDSN(t))
	_, err := db.Exec(`INSERT INTO ops_error_logs
 (created_at, request_id, error_phase, error_type, error_owner, status_code, upstream_status_code, is_business_limited, is_count_tokens, error_message)
SELECT '2026-12-20T13:01:00Z'::timestamptz + n * interval '1 second', rid, phase, 'api_error', owner, code, upstream, biz, probe, 'fixture'
FROM (VALUES
 (1,'dup','upstream','provider',429,502,false,false),
 (2,'limit','upstream','provider',502,429,false,false),
 (3,'overload','upstream','provider',529,NULL,false,false),
 (4,'dup','upstream','provider',502,502,false,false),
 (5,'probe','upstream','provider',502,503,false,true),
 (6,'client','request','client',429,NULL,true,false),
 (7,'recovered','account_auth','provider',200,503,false,false),
 (8,'business','upstream','provider',502,503,true,false),
 (9,'network','network','provider',502,NULL,false,false)
) AS f(n,rid,phase,owner,code,upstream,biz,probe) ORDER BY n`)
	require.NoError(t, err)
	cfg := &config.Config{}
	cfg.Ops.Enabled = true
	h := NewOpsHandler(service.NewOpsService(repository.NewOpsRepository(db), nil, cfg, nil, nil, nil, nil, nil, nil, nil, nil))
	router := gin.New()
	router.GET("/upstream-errors", h.ListUpstreamErrors)
	router.GET("/error-trend", h.GetDashboardErrorTrend)
	get := func(path, query string, status int) gjson.Result {
		t.Helper()
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path+"?start_time=2026-12-20T13:01:00Z&end_time=2026-12-20T13:02:00Z"+query, nil))
		require.Equal(t, status, w.Code, w.Body.String())
		return gjson.Get(w.Body.String(), "data")
	}
	trend := get("/error-trend", "&mode=raw", http.StatusOK)
	require.EqualValues(t, 4, trend.Get("points.0.upstream_error_count_excl_429_529").Int())
	const scope = "&upstream_scope=excl_rate_limit"
	for _, tc := range []struct {
		query string
		total int
		ids   string
	}{
		{"", 6, "[7,5,4,3,2,1]"},
		{scope, 4, "[9,7,4,1]"},
		{scope + "&page_size=2&page=2", 4, "[4,1]"},
		{scope + "&q=dup", 2, "[4,1]"},
		{scope + "&view=all&status_codes=503", 1, "[7]"},
		{scope + "&status_codes=429,529", 0, "[]"},
		{"&status_codes=429,529", 2, "[3,2]"},
	} {
		t.Run("list"+tc.query, func(t *testing.T) {
			data := get("/upstream-errors", tc.query, http.StatusOK)
			require.EqualValues(t, tc.total, data.Get("total").Int())
			require.JSONEq(t, tc.ids, data.Get("items.#.id").Raw)
		})
	}
	get("/upstream-errors", "&upstream_scope=typo", http.StatusBadRequest)
}
