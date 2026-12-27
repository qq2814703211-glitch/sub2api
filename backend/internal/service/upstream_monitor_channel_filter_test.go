//go:build unit

package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type upMonChannelFilterRepo struct {
	UpMonAdminRepository
	channels []UpMonAdminChannel
	readIDs  []int64
}

func (r *upMonChannelFilterRepo) ListChannels(context.Context) ([]UpMonAdminChannel, error) {
	return r.channels, nil
}

func (r *upMonChannelFilterRepo) ChannelsDailyStats(context.Context, []int64, string, string, string) (map[int64]*UpMonAdminDailyStats, error) {
	return nil, nil
}

func (r *upMonChannelFilterRepo) ChannelBalances(_ context.Context, ids []int64) (map[int64]UpMonChannelBalanceValue, error) {
	r.readIDs = ids
	return nil, nil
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
			result, err := s.ChannelPage(context.Background(), tc.query)
			require.NoError(t, err)
			require.Equal(t, tc.total, result.Total)
			require.Equal(t, tc.pages, result.Pages)
			ids := make([]int64, 0, len(result.Items))
			for _, item := range result.Items {
				ids = append(ids, item.ID)
				require.NotContains(t, item.LastError, "sensitive details")
				if item.ID == 2 {
					require.Equal(t, "partial", item.RefreshStatus)
					require.Equal(t, []string{"forbidden", "timeout"}, item.RefreshFailureKinds)
				}
			}
			require.Equal(t, tc.ids, ids)
			require.ElementsMatch(t, tc.ids, repo.readIDs)
		})
	}
}
