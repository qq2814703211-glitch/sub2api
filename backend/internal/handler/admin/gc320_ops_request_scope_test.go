//go:build unit

package admin

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestGC320OpsRequestScope(t *testing.T) {
	db := gc320SLANewIsolatedDB(t, gc320SLAHTTPDSN(t))
	u, k, a, g := gc320SLAFixtures(t, db, "drill")
	u2, k2, _, g2 := gc320SLAFixtures(t, db, "other")
	_, err := db.Exec(`INSERT INTO ops_error_logs
 (created_at,user_id,api_key_id,group_id,platform,request_id,error_phase,error_type,error_owner,status_code,is_business_limited,is_count_tokens,sla_counted,error_message)
 SELECT '2026-12-20T13:01:00Z'::timestamptz + n * interval '1 second',
 CASE WHEN n=10 THEN $5::bigint ELSE $1::bigint END, CASE WHEN n=10 THEN $6::bigint ELSE $2::bigint END,
 CASE WHEN n=13 THEN $4::bigint ELSE $3::bigint END, CASE WHEN n=14 THEN 'openai' ELSE 'anthropic' END,
 rid,'upstream','upstream_error','provider',code,n=4,n=8,counted,CASE WHEN n=5 THEN 'earlier' ELSE 'fixture' END
 FROM (VALUES
 (1,'failure',502,true),(2,'limit',429,true),(3,'capacity',529,true),(4,'business',429,false),
 (5,'dup',502,true),(6,'dup',502,true),(7,'retry',502,true),(8,'probe',502,true),
 (9,'shared',502,true),(10,'shared',502,true),(11,'',502,true),(12,'',502,true),
 (13,'other-group',502,true),(14,'other-platform',502,true),(15,'unknown',502,false),
 (16,'legacy',503,NULL),(17,'recovered',200,true)
 ) AS f(n,rid,code,counted) ORDER BY n`, u, k, g, g2, u2, k2)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO usage_logs (user_id,api_key_id,account_id,group_id,request_id,model,created_at)
 VALUES ($1,$2,$3,$4,'local:retry','fixture','2026-12-20T13:02:01Z')`, u, k, a, g)
	require.NoError(t, err)
	cfg := &config.Config{}
	cfg.Ops.Enabled = true
	h := NewOpsHandler(service.NewOpsService(repository.NewOpsRepository(db), nil, cfg, nil, nil, nil, nil, nil, nil, nil, nil))
	router := gin.New()
	router.GET("/request-errors", h.ListRequestErrors)
	router.GET("/error-trend", h.GetDashboardErrorTrend)
	get := func(path, query string, status int) gjson.Result {
		t.Helper()
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path+"?start_time=2026-12-20T13:01:00Z&end_time=2026-12-20T13:02:00Z&platform=anthropic&group_id="+strconv.FormatInt(g, 10)+query, nil))
		require.Equal(t, status, w.Code, w.Body.String())
		return gjson.Get(w.Body.String(), "data")
	}
	trend := get("/error-trend", "&mode=raw", http.StatusOK)
	require.EqualValues(t, 9, trend.Get("points.0.error_count_sla").Int())
	const scope = "&request_scope=sla_terminal"
	for _, tc := range []struct {
		query string
		total int
		ids   string
	}{
		{"", 13, "[16,15,12,11,10,9,8,7,6,5,3,2,1]"},
		{"&view=excluded", 1, "[4]"},
		{scope, 9, "[16,12,11,10,9,6,3,2,1]"},
		{scope + "&page_size=5&page=2", 9, "[6,3,2,1]"},
		{scope + "&q=earlier", 0, "[]"},
		{scope + "&q=dup", 1, "[6]"},
		{scope + "&q=retry", 0, "[]"},
		{scope + "&status_codes=429,529", 2, "[3,2]"},
	} {
		t.Run("list"+tc.query, func(t *testing.T) {
			data := get("/request-errors", tc.query, http.StatusOK)
			require.EqualValues(t, tc.total, data.Get("total").Int())
			require.JSONEq(t, tc.ids, data.Get("items.#.id").Raw)
		})
	}
	get("/request-errors", "&request_scope=typo", http.StatusBadRequest)
}
