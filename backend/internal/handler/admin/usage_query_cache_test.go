package admin

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestUsageStatsCacheKey_StableAndDistinct(t *testing.T) {
	start := time.Date(2026, 5, 29, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 5, 31, 0, 0, 0, 0, time.UTC)
	base := usagestats.UsageLogFilters{StartTime: &start, EndTime: &end, Model: "claude-3"}

	k1 := usageStatsCacheKey(base)
	k2 := usageStatsCacheKey(base)
	require.NotEmpty(t, k1)
	require.Equal(t, k1, k2, "same filters must produce same key")

	other := base
	other.Model = "gpt-4o"
	require.NotEqual(t, k1, usageStatsCacheKey(other), "different model must change key")

	withUser := base
	withUser.UserID = 7
	require.NotEqual(t, k1, usageStatsCacheKey(withUser), "different user must change key")

	requestSubset := base
	requestSubset.RequestID = "request"
	require.NotEqual(t, k1, usageStatsCacheKey(requestSubset))

	rolling := base
	fractionalEnd := end.Add(time.Nanosecond)
	rolling.EndTime = &fractionalEnd
	require.NotEqual(t, k1, usageStatsCacheKey(rolling))
}

type usageStatsKeyCostRepo struct {
	adminUsageRepoCapture
	amount float64
}

func (r *usageStatsKeyCostRepo) GetStatsWithFilters(context.Context, usagestats.UsageLogFilters) (*usagestats.UsageStats, error) {
	amount := 9.0
	return &usagestats.UsageStats{TotalAccountCost: &amount}, nil
}

func (r *usageStatsKeyCostRepo) GetAccountDailyKeyCostsBatch(_ context.Context, ids []int64, start, _ time.Time) (map[int64]map[string]usagestats.AccountDayKeyCost, error) {
	return map[int64]map[string]usagestats.AccountDayKeyCost{ids[0]: {service.GroupUsageDate(start): {Amount: r.amount}}}, nil
}

func TestAdminUsageStatsRefreshKeepsCachedKeyCost(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := &usageStatsKeyCostRepo{amount: 3}
	svc := service.NewUsageService(repo, nil, nil, nil)
	router := gin.New()
	router.GET("/admin/usage/stats", NewUsageHandler(svc, nil, nil, nil).Stats)
	date := time.Date(2025, 2, 9, 12, 0, 0, 0, timezone.Location()).Format(time.DateOnly)
	path := fmt.Sprintf("/admin/usage/stats?account_id=%d&start_date=%s&end_date=%s", time.Now().UnixNano(), date, date)

	request := func(query, status, source string, amount int) {
		t.Helper()
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path+query, nil))
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, status, rec.Header().Get("X-Usage-Stats-Cache"))
		require.Contains(t, rec.Body.String(), fmt.Sprintf(`"total_account_cost":%d`, amount))
		require.Contains(t, rec.Body.String(), `"cost_source":"`+source+`"`)
	}
	request("", "miss", usagestats.AccountCostSourceUpstreamKey, 3)
	repo.amount = 7
	request("&nocache=1", "bypass", usagestats.AccountCostSourceUpstreamKey, 7)
	request("", "hit", usagestats.AccountCostSourceUpstreamKey, 3)
	request("&request_scope=success", "miss", usagestats.AccountCostSourceRequestSnapshot, 9)
}
