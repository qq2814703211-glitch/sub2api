package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
	"github.com/stretchr/testify/require"
)

type adminUsageKeyCostRepo struct {
	UsageLogRepository
	stats   *usagestats.UsageStats
	daily   map[int64]map[string]usagestats.AccountDayKeyCost
	readErr error
	reads   int
}

func (r *adminUsageKeyCostRepo) GetStatsWithFilters(context.Context, usagestats.UsageLogFilters) (*usagestats.UsageStats, error) {
	return r.stats, nil
}

func (r *adminUsageKeyCostRepo) GetAccountDailyKeyCostsBatch(context.Context, []int64, time.Time, time.Time) (map[int64]map[string]usagestats.AccountDayKeyCost, error) {
	r.reads++
	return r.daily, r.readErr
}

func TestAdminUsageAccountCostSource(t *testing.T) {
	const accountID int64 = 19
	localDate := time.Date(2025, 2, 9, 12, 0, 0, 0, timezone.Location())
	start := GroupUsageTodayStart(localDate)
	end := GroupUsageTodayStart(localDate.AddDate(0, 0, 2))
	rollingEnd := end.Add(-time.Nanosecond)
	base := usagestats.UsageLogFilters{AccountID: accountID, StartTime: &start, EndTime: &end}
	falseFilter := false
	type cost = usagestats.AccountDayKeyCost
	for _, tt := range []struct {
		name    string
		filter  func(*usagestats.UsageLogFilters)
		first   *cost
		second  *cost
		readErr error
		reads   int
		want    float64
		source  string
	}{
		{name: "direct", first: &cost{Amount: 2}, second: &cost{Amount: 3}, reads: 1, want: 5, source: usagestats.AccountCostSourceUpstreamKey},
		{name: "recorded zero", first: &cost{}, second: &cost{}, reads: 1, source: usagestats.AccountCostSourceUpstreamKey},
		{name: "estimated day", first: &cost{Amount: 2}, second: &cost{Amount: 3, Estimated: true}, reads: 1, want: 5, source: usagestats.AccountCostSourceUpstreamKeyEstimated},
		{name: "missing day", first: &cost{Amount: 2}, reads: 1, want: 9, source: usagestats.AccountCostSourceRequestSnapshot},
		{name: "missing account", reads: 1, want: 9, source: usagestats.AccountCostSourceRequestSnapshot},
		{name: "reader error", readErr: errors.New("key costs unavailable"), reads: 1, want: 9, source: usagestats.AccountCostSourceRequestSnapshot},
		{name: "all accounts", filter: func(f *usagestats.UsageLogFilters) { f.AccountID = 0 }, want: 9, source: usagestats.AccountCostSourceRequestSnapshot},
		{name: "rolling range", filter: func(f *usagestats.UsageLogFilters) { f.EndTime = &rollingEnd }, want: 9, source: usagestats.AccountCostSourceRequestSnapshot},
		{name: "false narrowing filter", filter: func(f *usagestats.UsageLogFilters) { f.UpstreamModelMismatch = &falseFilter }, want: 9, source: usagestats.AccountCostSourceRequestSnapshot},
		{name: "request subset", filter: func(f *usagestats.UsageLogFilters) { f.RequestID = "request" }, want: 9, source: usagestats.AccountCostSourceRequestSnapshot},
	} {
		t.Run(tt.name, func(t *testing.T) {
			localTotal := 9.0
			stats := &usagestats.UsageStats{
				TotalAccountCost: &localTotal,
				TotalCost:        7,
				TotalActualCost:  8,
				Endpoints:        []usagestats.EndpointStat{{Endpoint: "chat", AccountCost: 9}},
			}
			daily := map[string]cost{}
			if tt.first != nil {
				daily[GroupUsageDate(start)] = *tt.first
			}
			if tt.second != nil {
				daily[GroupUsageDate(localDate.AddDate(0, 0, 1))] = *tt.second
			}
			repo := &adminUsageKeyCostRepo{stats: stats, daily: map[int64]map[string]cost{accountID: daily}, readErr: tt.readErr}
			filters := base
			if tt.filter != nil {
				tt.filter(&filters)
			}
			svc := NewUsageService(repo, nil, nil, nil)
			result, err := svc.GetAdminStatsWithFilters(context.Background(), filters)
			require.NoError(t, err)
			require.Equal(t, tt.want, *result.TotalAccountCost)
			require.Equal(t, tt.source, result.CostSource)
			require.Equal(t, tt.reads, repo.reads)
			require.Equal(t, 9.0, *stats.TotalAccountCost)
			require.Equal(t, stats.TotalCost, result.TotalCost)
			require.Equal(t, stats.TotalActualCost, result.TotalActualCost)
			require.Equal(t, stats.Endpoints, result.Endpoints)
		})
	}
}
