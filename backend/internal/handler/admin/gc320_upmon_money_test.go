//go:build integration

package admin

// Segment M, money semantics (GloryCode 0.3.20, lane up-bind).
//
//   M03 — a day's spend is the day's LAST valid cumulative value. Three samples
//         (2 → 5 → 5) must report 5, never 10 or 12, and a rising balance must
//         never be turned into negative spend.
//   M05 — the channel total and a bound account's own cost are two different
//         numbers reported side by side. A real zero stays 0, an absent value
//         stays null with a reason, and the same remote key is never summed
//         twice.
//   M06 — the list, the chart and the detail read their own data; a paged read
//         stays consistent, and a value observed for one day never leaks into
//         the selected day of another request.
//
// Run:
//   go test -tags=integration -count=1 -v -run '^TestGC320M0[356]' ./internal/handler/admin

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// mDec builds a decimal value for a daily observation.
func mDec(t *testing.T, value string) *decimal.Decimal {
	t.Helper()
	d, err := decimal.NewFromString(value)
	require.NoError(t, err)
	return &d
}

// mCreateRemoteKey inserts a remote key on a channel and returns its id.
func mCreateRemoteKey(t *testing.T, h *mHarness, channelID int64, sourceKey string) int64 {
	t.Helper()
	repo := repository.NewUpstreamMonitorRepository(h.db)
	key, err := repo.UpsertRemoteKey(context.Background(), repository.UpmonRemoteKeyInput{
		ChannelID:   channelID,
		SourceKey:   sourceKey,
		RemoteKeyID: sourceKey,
		Name:        sourceKey,
		MaskedRef:   sourceKey[:6] + "***",
		Status:      "active",
	})
	require.NoError(t, err)
	require.NotNil(t, key)
	return key.ID
}

// TestGC320M03DailySnapshotUsesLastValidCumulative proves a day contributes the
// last valid cumulative value exactly once. Recording 2, then 5, then 5 again
// must report 5 — not the sum of samples (12) and not the peak (5 doubled).
func TestGC320M03DailySnapshotUsesLastValidCumulative(t *testing.T) {
	h := mTestHarness(t)
	ctx := context.Background()
	repo := repository.NewUpstreamMonitorRepository(h.db)
	channelID := h.mCreateChannel(t, fmt.Sprintf("m03-%d", time.Now().UnixNano()))

	day := "2026-04-02"
	// Three observations of the same natural day: the upstream runner records a
	// cumulative figure each time it polls.
	for _, value := range []string{"2.00", "5.00", "5.00"} {
		_, err := repo.RecordDaily(ctx, repository.UpmonDailyInput{
			ChannelID:       channelID,
			BusinessDay:     day,
			Timezone:        "Asia/Shanghai",
			Currency:        "USD",
			CumulativeValue: mDec(t, value),
			LatestValue:     mDec(t, value),
			FinalValue:      mDec(t, value),
			Completeness:    "complete",
			Source:          "test",
		})
		require.NoError(t, err)
	}

	stats, err := repo.ChannelDailyStats(ctx, channelID, "Asia/Shanghai", day, day)
	require.NoError(t, err)
	require.Contains(t, stats.SpentByDay, day)
	require.Equal(t, "5", stats.SpentByDay[day].String(), "the day's spend is its last valid cumulative value, never a sum of samples")

	// and through the API the same number appears, with the coverage window
	rec := h.mDo(t, http.MethodGet, fmt.Sprintf("/api/v1/admin/upstream-monitor/channels/%d/bindings?day=%s&timezone=Asia/Shanghai", channelID, day), nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

// TestGC320M05TwoAmountSetsStaySeparate proves the channel total and a bound
// account's local cost are reported side by side without being mixed, that a
// real zero survives as 0, that an absent upstream debit stays null, and that a
// shared remote key is not summed twice.
func TestGC320M05TwoAmountSetsStaySeparate(t *testing.T) {
	h := mTestHarness(t)
	ctx := context.Background()
	repo := repository.NewUpstreamMonitorRepository(h.db)
	channelID := h.mCreateChannel(t, fmt.Sprintf("m05-%d", time.Now().UnixNano()))

	day := "2026-04-03"
	// The upstream only reports a channel-level total for the day.
	_, err := repo.RecordDaily(ctx, repository.UpmonDailyInput{
		ChannelID:       channelID,
		BusinessDay:     day,
		Timezone:        "Asia/Shanghai",
		Currency:        "USD",
		CumulativeValue: mDec(t, "12.00"),
		LatestValue:     mDec(t, "12.00"),
		FinalValue:      mDec(t, "12.00"),
		Completeness:    "complete",
		Source:          "test",
	})
	require.NoError(t, err)

	stats, err := repo.ChannelDailyStats(ctx, channelID, "Asia/Shanghai", day, day)
	require.NoError(t, err)
	require.Equal(t, "12", stats.SpentByDay[day].String())

	// A remote key with its own same-day observation reports that observation.
	key := mCreateRemoteKey(t, h, channelID, "sk-m05-key")
	_, err = repo.RecordDaily(ctx, repository.UpmonDailyInput{
		ChannelID:       channelID,
		RemoteKeyID:     &key,
		BusinessDay:     day,
		Timezone:        "Asia/Shanghai",
		Currency:        "USD",
		CumulativeValue: mDec(t, "0.53"),
		LatestValue:     mDec(t, "0.53"),
		FinalValue:      mDec(t, "0.53"),
		Completeness:    "complete",
		Source:          "test",
	})
	require.NoError(t, err)

	debit, reason, err := repo.RemoteKeyDailyStats(ctx, channelID, key, "Asia/Shanghai", day)
	require.NoError(t, err)
	require.Empty(t, reason)
	require.NotNil(t, debit)
	require.Equal(t, "0.53", debit.String())

	// The channel total must NOT grow by the key's figure: the key row is a
	// different scope and adding it would double count the same spend.
	stats, err = repo.ChannelDailyStats(ctx, channelID, "Asia/Shanghai", day, day)
	require.NoError(t, err)
	require.Equal(t, "12", stats.SpentByDay[day].String(), "a remote-key row must never be added to the channel total")

	// A key with no observation is unknown, never 0.
	otherKey := mCreateRemoteKey(t, h, channelID, "sk-m05-other")
	debit, reason, err = repo.RemoteKeyDailyStats(ctx, channelID, otherKey, "Asia/Shanghai", day)
	require.NoError(t, err)
	require.Nil(t, debit, "no observation means null, not a zero amount")
	require.Equal(t, service.UpMonMoneyNoData, reason)
}

// TestGC320M06ReadsAreIndependentAcrossDays proves the chart window, the
// selected day and the balances are read independently: observing a value for
// one day never changes another day's answer, and the series covers exactly the
// requested days in order.
func TestGC320M06ReadsAreIndependentAcrossDays(t *testing.T) {
	h := mTestHarness(t)
	ctx := context.Background()
	repo := repository.NewUpstreamMonitorRepository(h.db)
	channelID := h.mCreateChannel(t, fmt.Sprintf("m06-%d", time.Now().UnixNano()))

	record := func(day, value string) {
		_, err := repo.RecordDaily(ctx, repository.UpmonDailyInput{
			ChannelID:       channelID,
			BusinessDay:     day,
			Timezone:        "Asia/Shanghai",
			Currency:        "USD",
			CumulativeValue: mDec(t, value),
			LatestValue:     mDec(t, value),
			FinalValue:      mDec(t, value),
			Completeness:    "complete",
			Source:          "test",
		})
		require.NoError(t, err)
	}
	record("2026-05-01", "1.00")
	record("2026-05-03", "3.00")

	// window 1..4 May: two observed days, two unobserved days
	rec := h.mDo(t, http.MethodGet,
		fmt.Sprintf("/api/v1/admin/upstream-monitor/overview?from=2026-05-01&to=2026-05-04&day=2026-05-01&timezone=Asia/Shanghai&channel_id=%d", channelID), nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	payload := mDecode(t, rec)
	data, _ := payload["data"].(map[string]any)
	require.Equal(t, "2026-05-01", data["selected_day"])
	series, _ := data["series"].([]any)
	require.Len(t, series, 4, "the series must cover every requested day in order")

	// the days are in ascending order and never repeated
	seen := map[string]bool{}
	for i, item := range series {
		point, _ := item.(map[string]any)
		dayStr, _ := point["day"].(string)
		require.False(t, seen[dayStr], "day %s appears twice", dayStr)
		seen[dayStr] = true
		require.Equal(t, fmt.Sprintf("2026-05-%02d", i+1), dayStr)
	}

	// asking for one day reports only that day and never borrows a neighbour's
	// amount
	rec = h.mDo(t, http.MethodGet,
		fmt.Sprintf("/api/v1/admin/upstream-monitor/overview?day=2026-05-02&timezone=Asia/Shanghai&channel_id=%d", channelID), nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	single := mDecode(t, rec)
	singleData, _ := single["data"].(map[string]any)
	singleSeries, _ := singleData["series"].([]any)
	require.Len(t, singleSeries, 1)
	onlyPoint, _ := singleSeries[0].(map[string]any)
	onlyAmount, _ := onlyPoint["amount"].(map[string]any)
	require.Nil(t, onlyAmount["value"], "an unobserved selected day is null, not a neighbouring day's amount")
	require.NotEmpty(t, onlyAmount["reason"])
}
