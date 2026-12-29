//go:build integration

package admin

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestGC320UpmonRefreshIntervalAPI(t *testing.T) {
	h := mTestHarness(t)
	ctx := context.Background()
	const base = "/api/v1/admin/upstream-monitor"
	const key = "default_refresh_interval_seconds"
	const settingKey = "upstream_monitor_default_refresh_interval_seconds"
	_, err := h.db.ExecContext(ctx, `DELETE FROM settings WHERE key=$1`, settingKey)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := h.db.ExecContext(ctx, `DELETE FROM settings WHERE key=$1`, settingKey)
		require.NoError(t, err)
	})
	readOverview := func(want int) {
		t.Helper()
		rec := h.mDo(t, http.MethodGet, base+"/overview?day=2026-12-28&timezone=UTC", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.EqualValues(t, want, mDecode(t, rec)["data"].(map[string]any)[key])
	}
	readOverview(300)

	for _, body := range []any{
		map[string]any{}, map[string]any{key: nil}, map[string]any{key: 0}, map[string]any{key: -1},
		map[string]any{key: 1.5}, map[string]any{key: "45"}, map[string]any{key: int64(2147483648)},
	} {
		rec := h.mDo(t, http.MethodPut, base+"/refresh-interval", body)
		require.Equal(t, http.StatusBadRequest, rec.Code, "body %v: %s", body, rec.Body.String())
		require.Equal(t, string(service.UpMonAdminErrInvalid), mDecode(t, rec)["error"])
	}
	readOverview(300)

	for _, seconds := range []int{1, 2147483647, 75} {
		rec := h.mDo(t, http.MethodPut, base+"/refresh-interval", map[string]any{key: seconds})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, map[string]any{key: float64(seconds)}, mDecode(t, rec)["data"])
		readOverview(seconds)
	}

	upmon := repository.NewUpstreamMonitorRepository(h.db)
	checkedAt := time.Now().UTC().Truncate(time.Microsecond)
	channels := []struct {
		name       string
		configured *int
		want       int
	}{
		{name: "interval-api-inherited", want: 75},
		{name: "interval-api-configured", configured: new(10), want: 10},
	}
	for _, tc := range channels {
		ch, err := upmon.CreateChannel(ctx, repository.UpmonChannelInput{
			Name: tc.name, Type: "newapi", SiteURL: "https://" + tc.name + ".example.test",
			MonitorEnabled: true, RefreshIntervalSeconds: tc.configured,
		})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, upmon.DeleteChannel(ctx, ch.ID)) })
		_, err = h.db.ExecContext(ctx, `UPDATE upmon_channels SET last_checked_at=$2 WHERE id=$1`, ch.ID, checkedAt)
		require.NoError(t, err)

		detail := h.mDo(t, http.MethodGet, fmt.Sprintf("%s/channels/%d", base, ch.ID), nil)
		require.Equal(t, http.StatusOK, detail.Code, detail.Body.String())
		data := mDecode(t, detail)["data"].(map[string]any)
		require.EqualValues(t, tc.want, data["EffectiveRefreshIntervalSeconds"])
		require.Equal(t, checkedAt.Add(time.Duration(tc.want)*time.Second).Format(time.RFC3339Nano), data["NextRefreshAt"])
		if tc.configured == nil {
			require.Nil(t, data["RefreshIntervalSeconds"])
		}

		list := h.mDo(t, http.MethodGet, base+"/channels?day=2026-12-28&timezone=UTC&search="+tc.name, nil)
		require.Equal(t, http.StatusOK, list.Code, list.Body.String())
		items := mDecode(t, list)["data"].(map[string]any)["items"].([]any)
		require.Len(t, items, 1)
		row := items[0].(map[string]any)
		require.EqualValues(t, tc.want, row["refresh_interval_seconds"])
		require.Equal(t, data["NextRefreshAt"], row["next_refresh_at"])
	}
}
