//go:build integration

package admin

// M02 acceptance (GloryCode 0.3.20, lane up-bind-fix): the overview / channel
// list over HTTP with two channels of different currency.
//
//  - no request timezone -> the site timezone decides the business day; it is
//    never the first channel's own timezone;
//  - a day's spend is never summed across currencies: the series carries one
//    point per (day, currency) and lists the currencies;
//  - current balance is the latest valid observation independent of the chart
//    window: a real 0 stays 0, no observation stays null with a reason.
//
// Run:
//   go test -tags=integration -p 1 -count=1 -v -run '^TestGC320M08' ./internal/handler/admin

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

func TestGC320M08OverviewTwoCurrenciesAndBalances(t *testing.T) {
	h := mTestHarness(t)
	ctx := context.Background()
	upmon := repository.NewUpstreamMonitorRepository(h.db)

	anchor := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	day := "2026-07-10"
	costSource := repository.NewUpMonAccountCostSource(nil, h.db, nil)
	adapter := repository.NewUpMonAdminRepositoryAdapter(upmon, costSource)
	svc := &service.UpMonAdminService{Repo: adapter, Now: func() time.Time { return anchor }}
	gin.SetMode(gin.TestMode)
	router := gin.New()
	RegisterUpstreamMonitorRoutes(router.Group("/api/v1/admin"), NewUpstreamMonitorHandler(svc))
	do := func(path string) map[string]any {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		payload := mDecode(t, rec)
		data, _ := payload["data"].(map[string]any)
		return data
	}

	// The overview lists every channel in the database, so each run starts from
	// its own clean set of m08 channels instead of accumulating previous runs.
	for _, table := range []string{"upmon_daily", "upmon_samples", "upmon_bindings"} {
		_, err := h.db.ExecContext(ctx, fmt.Sprintf(
			"DELETE FROM %s WHERE channel_id IN (SELECT id FROM upmon_channels WHERE name LIKE 'm08-%%')", table))
		require.NoError(t, err)
	}
	_, err := h.db.ExecContext(ctx, "DELETE FROM upmon_channels WHERE name LIKE 'm08-%'")
	require.NoError(t, err)

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	usdID := h.mCreateChannel(t, "m08-usd-"+suffix)
	cnyID := h.mCreateChannel(t, "m08-cny-"+suffix)
	// Channel timezones differ from each other and from the site timezone so a
	// fallback to the first channel's timezone would be visible.
	_, err = h.db.ExecContext(ctx, `UPDATE upmon_channels SET timezone='America/New_York', currency='USD' WHERE id=$1`, usdID)
	require.NoError(t, err)
	_, err = h.db.ExecContext(ctx, `UPDATE upmon_channels SET timezone='Asia/Tokyo', currency='CNY' WHERE id=$1`, cnyID)
	require.NoError(t, err)

	dec := func(v string) *decimal.Decimal {
		d := decimal.RequireFromString(v)
		return &d
	}
	// Each channel reports its own spend on the same business day, written
	// under the channel's own configured timezone (the same boundary the
	// refresh writer and every reader now use).
	for _, seed := range []struct {
		id     int64
		tz     string
		cur    string
		amount string
		source string
	}{{usdID, "America/New_York", "USD", "2.00", "newapi_closed_day_estimate"}, {cnyID, "Asia/Tokyo", "CNY", "9.00", "upstream_refresh"}} {
		_, err := upmon.RecordDaily(ctx, repository.UpmonDailyInput{
			ChannelID: seed.id, BusinessDay: day, Timezone: seed.tz, Currency: seed.cur,
			CumulativeValue: dec(seed.amount), LatestValue: dec(seed.amount), FinalValue: dec(seed.amount),
			Completeness: "complete", Source: seed.source,
		})
		require.NoError(t, err)
	}
	stats, err := adapter.ChannelDailyStats(ctx, usdID, "America/New_York", day, day)
	require.NoError(t, err)
	require.True(t, stats.EstimatedByDay[day])
	// Balances: USD is a real 0, CNY has an observation older than the window.
	sampled := anchor.Add(-72 * time.Hour)
	_, err = h.db.ExecContext(ctx, `
		INSERT INTO upmon_samples (channel_id, sample_key, kind, sampled_at, balance_normalized, normalized_currency)
		VALUES ($1, $2, 'balance', $3, 0, 'USD'), ($4, $5, 'balance', $3, 55.5, 'CNY')
	`, usdID, "m08-usd-bal-"+suffix, sampled, cnyID, "m08-cny-bal-"+suffix)
	require.NoError(t, err)

	// The service resolver with no request timezone must use the site timezone
	// (UTC here), never "America/New_York" from the first channel. The HTTP
	// route requires an explicit timezone, so this contract is asserted at the
	// service boundary where the default is applied.
	svcOverview, err := svc.Overview(ctx, "", "", "", day)
	require.NoError(t, err)
	require.Equal(t, service.GroupUsageTimezoneName(), svcOverview.Timezone,
		"no request timezone must fall back to the configured site timezone")
	require.NotEqual(t, "America/New_York", svcOverview.Timezone,
		"no request timezone must never use the first channel's timezone")

	overview := do(fmt.Sprintf("/api/v1/admin/upstream-monitor/overview?day=%s&timezone=UTC", day))
	require.Equal(t, day, overview["selected_day"])
	require.Equal(t, "UTC", overview["timezone"])

	series, _ := overview["series"].([]any)
	require.Len(t, series, 2, "one point per (day, currency), never one summed point: %v", series)
	byCur := map[string]string{}
	for _, item := range series {
		point, _ := item.(map[string]any)
		amount, _ := point["amount"].(map[string]any)
		cur, _ := point["currency"].(string)
		require.Equal(t, day, point["day"])
		require.Equal(t, cur, amount["currency"])
		if cur == "USD" {
			require.Equal(t, true, amount["estimated"])
		} else {
			require.NotContains(t, amount, "estimated")
		}
		byCur[cur] = l10Num(t, amount["value"])
	}
	require.Equal(t, "2", byCur["USD"], "USD spend is its own 2.00, not mixed with CNY")
	require.Equal(t, "9", byCur["CNY"], "CNY spend is its own 9.00, not mixed with USD")
	require.Len(t, overview["currencies"].([]any), 2)
	for _, raw := range overview["selected_spend"].([]any) {
		row := raw.(map[string]any)
		spent := row["spent"].(map[string]any)
		switch int64(row["channel_id"].(float64)) {
		case usdID:
			require.Equal(t, true, spent["estimated"])
		case cnyID:
			require.NotContains(t, spent, "estimated")
		}
	}

	// Current balances: real 0 is 0; an observation outside the chart window
	// still answers; a channel with no observation is null with a reason.
	// The overview lists every channel in the database (other tests leave rows
	// behind), so the two channels created here are looked up by id.
	balances, _ := overview["current_balances"].([]any)
	got := map[int64]map[string]any{}
	for _, item := range balances {
		row, _ := item.(map[string]any)
		id := int64(row["channel_id"].(float64))
		got[id] = row
	}
	require.Contains(t, got, usdID)
	require.Contains(t, got, cnyID)
	usdBal, _ := got[usdID]["balance"].(map[string]any)
	require.NotNil(t, usdBal["value"], "a real zero balance is 0, not null: %v", usdBal)
	require.Equal(t, "0", l10Num(t, usdBal["value"]))
	require.Equal(t, "USD", usdBal["currency"])
	require.NotContains(t, usdBal, "estimated")
	cnyBal, _ := got[cnyID]["balance"].(map[string]any)
	require.Equal(t, "55.5", l10Num(t, cnyBal["value"]), "balance is the latest valid observation, independent of the window")
	require.Equal(t, "CNY", cnyBal["currency"])

	// The channel list answers the same balance and the same day for both,
	// each read under its OWN configured business timezone (the boundary the
	// refresh writer uses); the requested calendar day keeps its meaning.
	svcList, err := svc.ListChannels(ctx, "", day)
	require.NoError(t, err)
	wantTZ := map[int64]string{usdID: "America/New_York", cnyID: "Asia/Tokyo"}
	for _, row := range svcList {
		if tz, ok := wantTZ[row.ID]; ok {
			require.Equal(t, tz, row.Timezone,
				"list rows read their channel's own business timezone")
		}
	}
	list := do(fmt.Sprintf("/api/v1/admin/upstream-monitor/channels?day=%s&timezone=UTC", day))
	items, _ := list["items"].([]any)
	require.NotEmpty(t, items)
	for _, item := range items {
		row, _ := item.(map[string]any)
		id := int64(row["id"].(float64))
		bal, _ := row["balance"].(map[string]any)
		if tz, ok := wantTZ[id]; ok {
			require.Equal(t, tz, row["timezone"])
			spent, _ := row["today_spent"].(map[string]any)
			require.NotNil(t, spent["value"], "the channel-tz row must be read even for a UTC request: %v", row)
		}
		if id == usdID {
			require.Equal(t, "0", l10Num(t, bal["value"]))
			require.Equal(t, true, row["today_spent"].(map[string]any)["estimated"])
		}
		if id == cnyID {
			require.Equal(t, "55.5", l10Num(t, bal["value"]))
			require.NotContains(t, row["today_spent"].(map[string]any), "estimated")
		}
	}

	// A third channel with no observation at all: balance is null with a reason.
	noneID := h.mCreateChannel(t, "m08-none-"+suffix)
	noneList := do(fmt.Sprintf("/api/v1/admin/upstream-monitor/channels?day=%s&timezone=UTC", day))
	for _, item := range noneList["items"].([]any) {
		row, _ := item.(map[string]any)
		if int64(row["id"].(float64)) != noneID {
			continue
		}
		bal, _ := row["balance"].(map[string]any)
		require.Nil(t, bal["value"], "no observation is null, never 0")
		require.NotEmpty(t, bal["reason"])
	}
}
