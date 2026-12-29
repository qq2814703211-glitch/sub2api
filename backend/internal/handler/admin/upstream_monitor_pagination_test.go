//go:build unit

package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

type upstreamPaginationRepo struct {
	service.UpMonAdminRepository
	service.UpMonAdminOpsRepository
	channels []service.UpMonAdminChannel
}

func (r *upstreamPaginationRepo) ListChannels(context.Context) ([]service.UpMonAdminChannel, error) {
	return r.channels, nil
}

func (*upstreamPaginationRepo) ChannelBalances(context.Context, []int64) (map[int64]service.UpMonChannelBalanceValue, error) {
	return nil, nil
}

func (*upstreamPaginationRepo) ChannelsDailyStats(context.Context, []int64, string, string, string) (map[int64]*service.UpMonAdminDailyStats, error) {
	return nil, nil
}

func (*upstreamPaginationRepo) ListGroupsByChannels(context.Context, []int64) (map[int64][]service.UpMonAdminGroup, error) {
	return nil, nil
}

func (*upstreamPaginationRepo) ListGlobalAnnouncementEvents(context.Context, int, int) ([]service.UpMonAdminAnnouncement, int, error) {
	return nil, 0, nil
}

func (*upstreamPaginationRepo) ListGlobalRateChangeEvents(context.Context, int, int) ([]service.UpMonAdminRateChange, int, error) {
	return nil, 0, nil
}

func TestUpstreamMonitorChannelPagination(t *testing.T) {
	const channelCount = 1001
	repo := &upstreamPaginationRepo{channels: make([]service.UpMonAdminChannel, channelCount)}
	for i := range repo.channels {
		repo.channels[i].ID = int64(i + 1)
	}
	gin.SetMode(gin.TestMode)
	router := gin.New()
	RegisterUpstreamMonitorRoutes(router.Group("/api/v1/admin"), NewUpstreamMonitorHandler(&service.UpMonAdminService{Repo: repo, Ops: repo}))

	for _, tc := range []struct {
		name, query                  string
		page, size, pages, itemCount int
		firstID                      int64
	}{
		{"no pagination", "", 1, channelCount, 1, channelCount, 1},
		{"single-item page", "?page=2&page_size=1", 2, 1, channelCount, 1, 2},
		{"configured page size", "?page=2&page_size=500", 2, 500, 3, 500, 501},
		{"maximum page size", "?page=2&page_size=1000", 2, 1000, 2, 1, 1001},
		{"over maximum", "?page_size=1001", 1, 1000, 2, 1000, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/admin/upstream-monitor/channels"+tc.query, nil))
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var result struct {
				Data service.UpMonChannelPage
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
			require.Equal(t, channelCount, result.Data.Total)
			require.Equal(t, tc.page, result.Data.Page)
			require.Equal(t, tc.size, result.Data.PageSize)
			require.Equal(t, tc.pages, result.Data.Pages)
			require.Len(t, result.Data.Items, tc.itemCount)
			require.Equal(t, tc.firstID, result.Data.Items[0].ID)
			require.Equal(t, tc.firstID+int64(tc.itemCount-1), result.Data.Items[tc.itemCount-1].ID)
		})
	}

	for _, list := range []string{"announcements", "rate-changes"} {
		t.Run(list+" retain 100 cap", func(t *testing.T) {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/admin/upstream-monitor/"+list+"?page_size=500", nil))
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var result struct {
				Data struct {
					PageSize int `json:"page_size"`
				}
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
			require.Equal(t, 100, result.Data.PageSize)
		})
	}
}
