package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestUsageUnrestrictedIncludesWeeklyWindowStart(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/usage", nil)

	weeklyWindowStart := time.Date(2026, time.July, 13, 0, 30, 0, 0, time.FixedZone("UTC+8", 8*60*60))
	c.Set(string(middleware.ContextKeySubscription), &service.UserSubscription{
		WeeklyWindowStart: &weeklyWindowStart,
	})

	handler := &GatewayHandler{}
	handler.usageUnrestricted(
		c,
		&service.APIKey{Group: &service.Group{
			Name:             "Weekly plan",
			SubscriptionType: service.SubscriptionTypeSubscription,
		}},
		0,
		nil,
		nil,
		nil,
	)

	require.Equal(t, http.StatusOK, recorder.Code)
	var response struct {
		Subscription struct {
			WeeklyWindowStart *time.Time `json:"weekly_window_start"`
		} `json:"subscription"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	require.NotNil(t, response.Subscription.WeeklyWindowStart)
	require.True(t, weeklyWindowStart.Equal(*response.Subscription.WeeklyWindowStart))
}

type usageWalletRepo struct{ service.UserRepository }

func (usageWalletRepo) GetByID(_ context.Context, id int64) (*service.User, error) {
	return &service.User{ID: id, Balance: 12.5}, nil
}

func (usageWalletRepo) GetUserAvatar(context.Context, int64) (*service.UserAvatar, error) {
	return nil, errors.New("profile read unavailable")
}

type failedUsageSummaryRepo struct {
	service.UsageLogRepository
	hasDeadline bool
}

func (r *failedUsageSummaryRepo) GetAPIKeyDashboardStats(ctx context.Context, _ int64) (*usagestats.UserDashboardStats, error) {
	_, r.hasDeadline = ctx.Deadline()
	return nil, context.DeadlineExceeded
}

func (r *failedUsageSummaryRepo) GetUsageTrendWithFilters(context.Context, time.Time, time.Time, string, int64, int64, int64, int64, string, *int16, *bool, *int8) ([]usagestats.TrendDataPoint, error) {
	return nil, context.DeadlineExceeded
}

func (r *failedUsageSummaryRepo) GetModelStatsWithFilters(context.Context, time.Time, time.Time, int64, int64, int64, int64, *int16, *bool, *int8) ([]usagestats.ModelStat, error) {
	return nil, context.DeadlineExceeded
}

func TestGatewayUsageReturnsWalletWhenOptionalStatsFail(t *testing.T) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/usage", nil)
	c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{ID: 7})
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 42})
	wallet := usageWalletRepo{}
	stats := &failedUsageSummaryRepo{}
	h := &GatewayHandler{userService: service.NewUserService(wallet, nil, nil, nil), usageService: service.NewUsageService(stats, wallet, nil, nil)}
	h.Usage(c)

	require.True(t, stats.hasDeadline)
	require.Equal(t, http.StatusOK, recorder.Code)
	var body map[string]any
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
	require.Equal(t, 12.5, body["balance"])
	require.Equal(t, 12.5, body["remaining"])
	require.NotContains(t, body, "usage")
}
