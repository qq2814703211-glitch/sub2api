//go:build unit

package service

import (
	"context"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

type upMonChannelFilterRepo struct {
	UpMonAdminRepository
	channels   []UpMonAdminChannel
	readIDs    []int64
	dailyReads [][]int64
	groupReads [][]int64
	balances   map[int64]UpMonChannelBalanceValue
	groups     map[int64][]UpMonAdminGroup
	dailyStats map[int64]*UpMonAdminDailyStats
}

func (r *upMonChannelFilterRepo) ListChannels(context.Context) ([]UpMonAdminChannel, error) {
	return r.channels, nil
}

func (r *upMonChannelFilterRepo) ChannelsDailyStats(_ context.Context, ids []int64, _, _, _ string) (map[int64]*UpMonAdminDailyStats, error) {
	r.dailyReads = append(r.dailyReads, ids)
	return r.dailyStats, nil
}

func (r *upMonChannelFilterRepo) ChannelBalances(_ context.Context, ids []int64) (map[int64]UpMonChannelBalanceValue, error) {
	r.readIDs = ids
	return r.balances, nil
}

func (r *upMonChannelFilterRepo) ListGroupsByChannels(_ context.Context, ids []int64) (map[int64][]UpMonAdminGroup, error) {
	r.groupReads = append(r.groupReads, ids)
	return r.groups, nil
}

func TestUpMonChannelPageFailureFilters(t *testing.T) {
	now := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	repo := &upMonChannelFilterRepo{channels: []UpMonAdminChannel{
		{ID: 1, Name: "Other", MonitorEnabled: true},
		{ID: 2, Name: "North", MonitorEnabled: true, LastCheckedAt: &now, LastSuccessAt: &now, LastError: "costs: upstream forbidden (status 403); rates: upstream network: context deadline exceeded; announcements: upstream forbidden"},
		{ID: 3, Name: "West", MonitorEnabled: true, LastCheckedAt: &now, LastError: "upstream network"},
		{ID: 4, Name: "South", LastCheckedAt: &now, LastError: "balance: upstream forbidden"},
		{ID: 5, Name: "East", MonitorEnabled: true, LastCheckedAt: &now},
		{ID: 6, Name: "Central", MonitorEnabled: true, LastError: "historical error includes sensitive details"},
		{ID: 7, Name: "Coast", MonitorEnabled: true, LastError: "sub2api login: status 401: upstream body contains sensitive details"},
		{ID: 8, Name: "Alpine", MonitorEnabled: true, LastError: "upstream forbidden_suffix"},
	}}
	s := &UpMonAdminService{Repo: repo, Now: func() time.Time { return now }}
	for _, tc := range []struct {
		name  string
		query UpMonChannelQuery
		ids   []int64
		total int
		pages int
	}{
		{"all stored failures including paused and partial", UpMonChannelQuery{Status: "failed"}, []int64{2, 3, 4, 5, 6, 7, 8}, 7, 1},
		{"typed filter applies before pagination", UpMonChannelQuery{FailureKind: "forbidden", Page: 2, PageSize: 1}, []int64{4}, 2, 2},
		{"type combines with monitoring status", UpMonChannelQuery{Status: "enabled", FailureKind: "forbidden"}, []int64{2}, 1, 1},
		{"type combines with search and sort", UpMonChannelQuery{Status: "failed", Search: "north", Sort: "name", FailureKind: "timeout"}, []int64{2}, 1, 1},
		{"timeout and network are distinct", UpMonChannelQuery{FailureKind: "network"}, []int64{3}, 1, 1},
		{"legacy connector error has recognized type", UpMonChannelQuery{FailureKind: "login_failed"}, []int64{7}, 1, 1},
		{"missing diagnostic and untyped failures", UpMonChannelQuery{FailureKind: "unknown"}, []int64{5, 6, 8}, 3, 1},
		{"unmatched page is empty", UpMonChannelQuery{FailureKind: "timeout", Page: 2, PageSize: 1}, []int64{}, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo.readIDs = nil
			repo.groupReads = nil
			result, err := s.ChannelPage(context.Background(), tc.query)
			require.NoError(t, err)
			require.Equal(t, tc.total, result.Total)
			require.Equal(t, tc.pages, result.Pages)
			ids := make([]int64, 0, len(result.Items))
			for _, item := range result.Items {
				ids = append(ids, item.ID)
				require.Equal(t, []UpMonAdminGroup{}, item.Groups)
				require.NotContains(t, item.LastError, "sensitive details")
				if item.ID == 2 {
					require.Equal(t, "partial", item.RefreshStatus)
					require.Equal(t, []string{"forbidden", "timeout"}, item.RefreshFailureKinds)
				}
			}
			require.Equal(t, tc.ids, ids)
			require.ElementsMatch(t, tc.ids, repo.readIDs)
			if len(tc.ids) == 0 {
				require.Empty(t, repo.groupReads)
			} else {
				require.Equal(t, [][]int64{tc.ids}, repo.groupReads)
			}
		})
	}
}

func TestUpMonChannelPageReadsCompanionAmountAndGroupsAfterSort(t *testing.T) {
	const day = "2026-12-28"
	amount := decimal.NewFromInt(100)
	for _, tc := range []struct {
		sort     string
		balances []int64
		spends   []int64
	}{
		{sort: "balanceSort", balances: []int64{1, 2, 3}, spends: []int64{3}},
		{sort: "spendSort", balances: []int64{3}, spends: []int64{1, 2, 3}},
	} {
		t.Run(tc.sort, func(t *testing.T) {
			repo := &upMonChannelFilterRepo{
				channels: []UpMonAdminChannel{{ID: 1}, {ID: 2}, {ID: 3}},
				balances: map[int64]UpMonChannelBalanceValue{3: {Value: &amount}},
				dailyStats: map[int64]*UpMonAdminDailyStats{3: {
					SpentByDay: map[string]*decimal.Decimal{day: &amount},
				}},
				groups: map[int64][]UpMonAdminGroup{3: {{ID: 30, ChannelID: 3}}},
			}
			s := &UpMonAdminService{Repo: repo}
			result, err := s.ChannelPage(context.Background(), UpMonChannelQuery{Sort: tc.sort, Day: day, Page: 1, PageSize: 1})
			require.NoError(t, err)
			require.Equal(t, tc.balances, repo.readIDs)
			require.Equal(t, [][]int64{tc.spends}, repo.dailyReads)
			require.Equal(t, [][]int64{{3}}, repo.groupReads)
			require.Len(t, result.Items, 1)
			require.Equal(t, int64(3), result.Items[0].ID)
			require.Equal(t, repo.groups[3], result.Items[0].Groups)
			require.Equal(t, amount.String(), result.Items[0].TodaySpent.Value.String())
			require.Equal(t, amount.String(), result.Items[0].Balance.Value.String())
		})
	}

}

func TestUpMonListPinnedGroupsBatchesVisibleGroups(t *testing.T) {
	ratio := decimal.RequireFromString("6.5")
	multiplier := decimal.NewFromInt(10)
	applied := 0.65
	repo := &upMonChannelFilterRepo{
		channels: []UpMonAdminChannel{
			{ID: 4, Name: "Four"},
			{ID: 2, Name: "Two", RechargeMultiplier: &multiplier, RechargeMultiplierMode: "divide"},
			{ID: 1, Name: "One"},
		},
		groups: map[int64][]UpMonAdminGroup{
			4: {{ID: 42, Name: "B", Pinned: true, Status: "removed"}, {ID: 41, Name: "A", Pinned: true}},
			2: {{ID: 23, Pinned: false}, {ID: 21, Pinned: true, Status: "active", EffectiveBaseRatio: &ratio}},
		},
	}
	s := &UpMonAdminService{Repo: repo}
	result, err := s.ListPinnedGroups(context.Background())
	require.NoError(t, err)
	require.Equal(t, [][]int64{{4, 2, 1}}, repo.groupReads)
	require.Equal(t, []UpMonPinnedGroupView{
		{GroupID: 21, ChannelID: 2, ChannelName: "Two", Status: "active", EffectiveBaseRatio: &ratio, AccountRateMultiplier: &applied},
		{GroupID: 41, ChannelID: 4, ChannelName: "Four", Name: "A"},
		{GroupID: 42, ChannelID: 4, ChannelName: "Four", Name: "B", Status: "removed"},
	}, result)
}

func TestUpMonOverviewMarksOnlySpendWithAnEstimate(t *testing.T) {
	const selected = "2026-12-28"
	const next = "2026-12-29"
	const missing = "2026-12-30"
	zero := decimal.Zero
	actual := decimal.NewFromInt(3)
	estimate := decimal.NewFromInt(5)
	repo := &upMonChannelFilterRepo{
		channels: []UpMonAdminChannel{
			{ID: 1, Currency: "USD"}, {ID: 2, Currency: "USD"}, {ID: 3, Currency: "CNY"},
		},
		balances: map[int64]UpMonChannelBalanceValue{1: {Value: &zero, Currency: "USD"}},
		dailyStats: map[int64]*UpMonAdminDailyStats{
			1: {
				Currency:       "USD",
				SpentByDay:     map[string]*decimal.Decimal{selected: &estimate, next: &zero},
				EstimatedByDay: map[string]bool{selected: true, missing: true},
			},
			2: {Currency: "USD", SpentByDay: map[string]*decimal.Decimal{selected: &actual}},
			3: {Currency: "CNY", SpentByDay: map[string]*decimal.Decimal{selected: &zero}},
		},
	}
	svc := &UpMonAdminService{Repo: repo}
	ctx := context.Background()
	overview, err := svc.Overview(ctx, "UTC", " "+selected+" ", " "+missing+" ", selected)
	require.NoError(t, err)
	require.Equal(t, [][]int64{{1, 2, 3}}, repo.dailyReads, "reuse chart data for a selected day in its range")
	require.Equal(t, []string{"CNY", "USD"}, overview.Currencies)
	require.Len(t, overview.Series, 6)
	for _, point := range overview.Series {
		switch {
		case point.Currency == "USD" && point.Day == selected:
			require.True(t, point.Amount.Estimated)
			require.Equal(t, "8", point.Amount.Value.String())
		case point.Currency == "USD" && point.Day == next, point.Currency == "CNY" && point.Day == selected:
			require.False(t, point.Amount.Estimated)
			require.Equal(t, "0", point.Amount.Value.String())
		default:
			require.False(t, point.Amount.Estimated)
			require.Nil(t, point.Amount.Value)
			require.Equal(t, UpMonMoneyNoData, point.Amount.Reason)
		}
	}
	require.Len(t, overview.SelectedSpend, 3)
	for _, spend := range overview.SelectedSpend {
		require.Equal(t, spend.ChannelID == 1, spend.Spent.Estimated)
	}
	require.Len(t, overview.CurrentBalances, 3)
	for _, balance := range overview.CurrentBalances {
		require.False(t, balance.Balance.Estimated)
	}
	rows, err := svc.ListChannels(ctx, "UTC", selected)
	require.NoError(t, err)
	require.Len(t, rows, 3)
	for _, row := range rows {
		require.Equal(t, row.ID == 1, row.TodaySpent.Estimated)
		require.False(t, row.Balance.Estimated)
	}
}
