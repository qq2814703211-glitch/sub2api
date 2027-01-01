package service

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

type dailyProfitReaderStub struct {
	UpMonAdminRepository
	start, end time.Time
}

func (r *dailyProfitReaderStub) ReadDailyProfit(_ context.Context, start, end time.Time) (*UpMonDailyProfit, error) {
	r.start, r.end = start, end
	return (&UpMonDailyProfitData{}).BuildReport(), nil
}

func TestUpMonDailyProfitSiteDay(t *testing.T) {
	previous := timezone.Name()
	require.NoError(t, timezone.Init("America/Santiago"))
	t.Cleanup(func() { require.NoError(t, timezone.Init(previous)) })
	reader := &dailyProfitReaderStub{}
	now := time.Date(2026, 9, 7, 1, 0, 0, 0, time.UTC)
	svc := UpMonAdminService{Repo: reader, Now: func() time.Time { return now }}
	report, err := svc.DailyProfit(context.Background(), "")
	require.NoError(t, err)
	require.Equal(t, "2026-09-06", report.Day)
	require.Equal(t, report.Day, report.Today)
	require.Equal(t, "America/Santiago", report.Timezone)
	require.Equal(t, 23*time.Hour, reader.end.Sub(reader.start))
	require.Equal(t, 1, reader.start.Hour())
	require.Equal(t, 0, reader.end.Hour())
	prior, err := svc.DailyProfit(context.Background(), "2026-09-05")
	require.NoError(t, err)
	require.Equal(t, "2026-09-05", prior.Day)
	require.Equal(t, report.Today, prior.Today)
	for _, invalid := range []string{"2026-09-07", "2026-02-29", "2026-9-5", "0000-01-01"} {
		_, err = svc.DailyProfit(context.Background(), invalid)
		require.Error(t, err, invalid)
	}
}

type overviewProfitReaderStub struct {
	UpMonAdminRepository
	days                   map[string]*UpMonDailyProfitData
	start, end             time.Time
	rangeReads, dailyReads int
}

func (r *overviewProfitReaderStub) ListChannels(context.Context) ([]UpMonAdminChannel, error) {
	return nil, nil
}

func (r *overviewProfitReaderStub) ReadDailyProfitRange(_ context.Context, start, end time.Time) ([]UpMonBillingSeriesPoint, error) {
	r.start, r.end = start, end
	r.rangeReads++
	points := make([]UpMonBillingSeriesPoint, 0, len(r.days))
	for _, day := range slices.Sorted(maps.Keys(r.days)) {
		point := r.days[day].BuildReport().UpMonBillingSeriesPoint
		point.Day = day
		points = append(points, point)
	}
	return points, nil
}

func (r *overviewProfitReaderStub) ReadDailyProfit(_ context.Context, start, _ time.Time) (*UpMonDailyProfit, error) {
	r.dailyReads++
	return r.days[GroupUsageDate(start)].BuildReport(), nil
}

func TestUpMonBillingHistoryMatchesSiteDailyProfit(t *testing.T) {
	previous := timezone.Name()
	require.NoError(t, timezone.Init("America/Santiago"))
	t.Cleanup(func() { require.NoError(t, timezone.Init(previous)) })
	const yesterday = "2026-09-05"
	const today = "2026-09-06"
	d := decimal.RequireFromString
	repo := &overviewProfitReaderStub{days: map[string]*UpMonDailyProfitData{
		today: {
			Channels: []UpMonProfitChannel{{ID: 1, Kind: "sub2api"}, {ID: 2, Kind: "newapi"}, {ID: 3, Kind: "newapi"}},
			Groups:   []UpMonProfitGroup{{ID: 10, ChannelID: 1}},
			Bindings: []UpMonProfitBinding{
				{ID: 1, AccountID: 71, ChannelID: 1, GroupID: 10, KeyID: 101},
				{ID: 2, AccountID: 72, ChannelID: 1, GroupID: 10, KeyID: 101, Active: true},
			},
			Spends: []UpMonProfitSpend{{BindingID: 1, Amount: d("1.300000000001")}, {Amount: d("0.700000000001")}},
			Costs: []UpMonProfitCost{
				{ChannelID: 1, KeyID: 101, Amount: d("1.420000000002"), Currency: "USD", Source: UpMonProbeSource},
				{ChannelID: 1, KeyID: 102, Amount: d("0.000000000003"), Currency: "USD", Source: UpMonProbeHistoricalRate},
				{ChannelID: 2, KeyID: 201, Amount: d("1.000000000002"), Currency: "USD", Source: "upstream_refresh"},
				{ChannelID: 3, KeyID: 301, Amount: d("100"), Currency: "USD", Source: "newapi_closed_day_estimate"},
				{ChannelID: 3, Amount: decimal.Zero, Currency: "USD", Source: "upstream_refresh"},
			},
		},
		yesterday: {
			HistoryUnavailable: true,
			Channels:           []UpMonProfitChannel{{ID: 1, Kind: "sub2api"}},
			Costs:              []UpMonProfitCost{{ChannelID: 1, Amount: d("0.05"), Currency: "USD", Source: "upstream_refresh_normalized"}},
		},
	}}
	svc := &UpMonAdminService{Repo: repo, Now: func() time.Time { return time.Date(2026, 9, 7, 1, 0, 0, 0, time.UTC) }}
	ctx := context.Background()
	history, err := svc.BillingHistory(ctx, yesterday, "2026-09-07")
	require.NoError(t, err)
	require.Equal(t, 1, repo.rangeReads)
	require.Zero(t, repo.dailyReads)
	require.Equal(t, "America/Santiago", repo.start.Location().String())
	require.Equal(t, "2026-09-05T04:00:00Z", repo.start.UTC().Format(time.RFC3339))
	require.Equal(t, "2026-09-07T03:00:00Z", repo.end.UTC().Format(time.RFC3339))
	require.Equal(t, "America/Santiago", history.Timezone)
	require.Equal(t, time.Date(2026, 9, 7, 1, 0, 0, 0, time.UTC), history.AsOf)
	require.Len(t, history.BillingSeries, 2)
	require.Equal(t, yesterday, history.BillingSeries[0].Day)
	require.Equal(t, today, history.BillingSeries[1].Day)
	for _, point := range history.BillingSeries {
		report, err := svc.DailyProfit(ctx, point.Day)
		require.NoError(t, err)
		require.Equal(t, report.UpMonBillingSeriesPoint, point)
	}
	unknown, point := history.BillingSeries[0], history.BillingSeries[1]
	require.Nil(t, unknown.UnattributedSpend)
	require.Nil(t, unknown.UnresolvedSpend)
	require.Nil(t, unknown.Total.SiteSpend)
	require.Nil(t, unknown.Total.Profit)
	require.Nil(t, unknown.Total.UpstreamCost)
	require.Equal(t, "1.300000000001", point.Total.SiteSpend.String())
	require.Equal(t, "1.420000000002", point.Total.UpstreamCost.String())
	require.Equal(t, "-0.120000000001", point.Total.Profit.String())
	require.Equal(t, "0.700000000001", point.UnattributedSpend.String())
	require.Equal(t, "0", point.UnresolvedSpend.String())
	require.True(t, point.PartialCosts)
	require.False(t, point.Total.CostEstimated)
	require.Equal(t, 1, point.KeyOnlyChannels)
	require.Equal(t, 3, point.TotalChannels)
	require.Equal(t, 1, point.ObservedChannels)
	encoded, err := json.Marshal(point)
	require.NoError(t, err)
	require.JSONEq(t, `{
		"day":"2026-09-06",
		"total":{"site_spend":"1.300000000001","upstream_cost":"1.420000000002","profit":"-0.120000000001","partial":true,"cost_source":"api_key"},
		"observed_channels":1,"total_channels":3,"key_only_channels":1,"unattributed_spend":"0.700000000001",
		"unresolved_spend":"0","partial_costs":true
	}`, string(encoded))
	report, err := svc.DailyProfit(ctx, today)
	require.NoError(t, err)
	require.Equal(t, "1.420000000002", report.Groups[10].UpstreamCost.String())
	require.Nil(t, report.Channels[2].SiteSpend)
	require.Nil(t, report.Channels[2].Profit)
	require.False(t, report.Channels[3].CostEstimated)
	require.NotContains(t, report.Keys, int64(102))
}

func TestUpMonBillingHistoryBounds(t *testing.T) {
	repo := &overviewProfitReaderStub{}
	svc := &UpMonAdminService{Repo: repo, Now: func() time.Time { return time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC) }}
	ctx := context.Background()
	for _, bounds := range [][2]string{{"", ""}, {"2026-12-28", ""}, {"", "2026-12-28"}, {"2026-12-28", "2026-12-27"}, {"2026-2-28", "2026-12-28"}, {"2026-12-28", "2026-12-32"}} {
		_, err := svc.BillingHistory(ctx, bounds[0], bounds[1])
		require.Error(t, err, bounds)
		status, reason, _ := UpMonAdminErrorStatus(err)
		require.Equal(t, 400, status, bounds)
		require.Equal(t, "UPSTREAM_MONITOR_INVALID", reason, bounds)
	}
	_, err := svc.BillingHistory(ctx, "2025-12-27", "2026-12-28")
	require.ErrorContains(t, err, "billing history supports up to 366 days per request")
	require.Zero(t, repo.rangeReads)
	history, err := svc.BillingHistory(ctx, "2026-12-29", "2026-12-30")
	require.NoError(t, err)
	require.Equal(t, []UpMonBillingSeriesPoint{}, history.BillingSeries)
	require.Zero(t, repo.rangeReads)
	_, err = svc.BillingHistory(ctx, "2025-12-28", "2026-12-28")
	require.NoError(t, err)
	require.Equal(t, 1, repo.rangeReads)
	overview, err := svc.Overview(ctx, "UTC", "2025-12-27", "2026-12-28", "")
	require.NoError(t, err)
	require.Len(t, overview.Series, UpMonBillingMaxDays+1)
	require.Equal(t, 1, repo.rangeReads)
	encoded, err := json.Marshal(overview)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), `"billing_series"`)
}

func TestUpMonDailyProfitSeparatesUncertainSales(t *testing.T) {
	d := decimal.RequireFromString
	data := UpMonDailyProfitData{
		Closed:   true,
		Channels: []UpMonProfitChannel{{ID: 1, Kind: "sub2api"}},
		Groups:   []UpMonProfitGroup{{ID: 10, ChannelID: 1}},
		Bindings: []UpMonProfitBinding{
			{ID: 1, AccountID: 1, ChannelID: 1, GroupID: 10, KeyID: 101},
			{ID: 2, AccountID: 2, ChannelID: 1, GroupID: 10, KeyID: 101},
			{ID: 3, AccountID: 3, ChannelID: 1, GroupID: 10, KeyID: 102},
			{ID: 4, AccountID: 4, ChannelID: 1, GroupID: 10, KeyID: 103, NonKeyAccount: true},
			{ID: 5, AccountID: 5, ChannelID: 1, GroupID: 10, KeyID: 104},
			{ID: 6, AccountID: 6, ChannelID: 1, GroupID: 10, KeyID: 105},
		},
		Spends: []UpMonProfitSpend{
			{BindingID: 1, Amount: d("4")}, {BindingID: 2, Amount: d("6")},
			{BindingID: 3, Amount: d("40")}, {BindingID: 4, Amount: d("20")},
			{BindingID: 5, Amount: d("10"), Inferred: true}, {BindingID: 6, Amount: d("30")},
			{Amount: d("3.25")},
		},
		Costs: []UpMonProfitCost{
			{ChannelID: 1, KeyID: 101, Amount: d("12"), Currency: "USD", Source: "upstream_refresh_normalized"},
			{ChannelID: 1, KeyID: 102, Amount: d("4"), Currency: "USD", Source: UpMonProbeHistoricalRate},
			{ChannelID: 1, KeyID: 103, Amount: d("2"), Currency: "USD", Source: UpMonProbeSource},
			{ChannelID: 1, KeyID: 104, Amount: d("1"), Currency: "USD", Source: UpMonProbeSource},
			{ChannelID: 1, KeyID: 105, Amount: d("3"), Currency: "USD", Source: "upstream_refresh_normalized", Partial: true},
			{ChannelID: 1, KeyID: 106, Amount: d("6"), Currency: "USD", Source: UpMonProbeSource},
			{ChannelID: 1, Amount: d("1000"), Currency: "USD", Source: "upstream_refresh_normalized"},
		},
	}
	r := data.BuildReport()
	for _, m := range []UpMonProfitMetric{r.Total, r.Channels[1], r.Groups[10], r.Keys[101]} {
		require.Equal(t, "10", m.SiteSpend.String())
		require.Equal(t, "12", m.UpstreamCost.String())
		require.Equal(t, "-2", m.Profit.String())
	}
	require.Equal(t, "100", r.UnresolvedSpend.String())
	require.Equal(t, "3.25", r.UnattributedSpend.String())
	require.True(t, r.PartialCosts)
	for _, id := range []int64{1, 2, 3, 4, 5, 6} {
		require.Nil(t, r.Bindings[id].Profit)
	}
	require.Equal(t, "shared_key", r.Bindings[1].Reason)
	require.Equal(t, "incomplete_cost", r.Bindings[6].Reason)
	require.NotContains(t, r.Keys, int64(106))

	data.Closed = false
	r = data.BuildReport()
	require.Equal(t, "40", r.Total.SiteSpend.String())
	require.Equal(t, "15", r.Total.UpstreamCost.String())
	require.Equal(t, "25", r.Total.Profit.String())
	require.Equal(t, "70", r.UnresolvedSpend.String())
}

func TestUpMonDailyProfitKeyDebitsCoverOnlySalesOnObservedKeys(t *testing.T) {
	d := decimal.RequireFromString
	data := UpMonDailyProfitData{
		Channels: []UpMonProfitChannel{{ID: 1, Kind: "sub2api"}},
		Groups:   []UpMonProfitGroup{{ID: 10, ChannelID: 1}},
		Bindings: []UpMonProfitBinding{
			{ID: 1, AccountID: 71, ChannelID: 1, GroupID: 10, KeyID: 101},
			{ID: 2, AccountID: 72, ChannelID: 1, GroupID: 10, KeyID: 101},
			{ID: 3, AccountID: 73, ChannelID: 1, GroupID: 10, KeyID: 102},
			{ID: 4, AccountID: 74, ChannelID: 1, GroupID: 10},
		},
		Spends: []UpMonProfitSpend{
			{BindingID: 1, Amount: d("0.1000000001")}, {BindingID: 2, Amount: d("0.2")},
			{BindingID: 3, Amount: d("1.23")}, {BindingID: 4, Amount: d("0.01")}, {Amount: d("0.05")},
		},
		Costs: []UpMonProfitCost{
			{ChannelID: 1, KeyID: 101, Amount: d("0.02"), Currency: "USD", Source: UpMonProbeSource},
			{ChannelID: 1, KeyID: 103, Amount: d("0.4"), Currency: "USD", Source: UpMonProbeSource},
		},
	}
	report := data.BuildReport()
	require.Equal(t, "0.3000000001", report.Total.SiteSpend.String())
	require.Equal(t, "0.05", report.UnattributedSpend.String())
	require.Equal(t, "1.24", report.UnresolvedSpend.String())
	require.Equal(t, "0.02", report.Total.UpstreamCost.String())
	require.Equal(t, "0.2800000001", report.Total.Profit.String())

	data.Costs = append(data.Costs, UpMonProfitCost{ChannelID: 1, Amount: d("2.5"), Currency: "USD", Source: "upstream_refresh_normalized"})
	report = data.BuildReport()
	require.Equal(t, "1.24", report.UnresolvedSpend.String())
	require.Equal(t, "0.02", report.Total.UpstreamCost.String())
	require.Equal(t, "0.2800000001", report.Total.Profit.String())
}

func TestUpMonDailyProfitRebindingKeepsOneDailyKeyDebit(t *testing.T) {
	d := decimal.RequireFromString
	data := UpMonDailyProfitData{
		Channels: []UpMonProfitChannel{{ID: 1, Kind: "sub2api"}},
		Groups:   []UpMonProfitGroup{{ID: 10, ChannelID: 1}, {ID: 11, ChannelID: 1}},
		Bindings: []UpMonProfitBinding{
			{ID: 1, AccountID: 71, GroupID: 10, ChannelID: 1, KeyID: 101},
			{ID: 2, AccountID: 71, GroupID: 11, ChannelID: 1, KeyID: 101, Active: true},
		},
		Spends: []UpMonProfitSpend{{BindingID: 1, Amount: d("4.8000000001")}, {BindingID: 2, Amount: d("2")}},
		Costs:  []UpMonProfitCost{{ChannelID: 1, KeyID: 101, Amount: d("2.3"), Currency: "USD", Source: UpMonProbeSource}},
	}
	r := data.BuildReport()
	require.Equal(t, "6.8000000001", r.Total.SiteSpend.String())
	require.Equal(t, "4.5000000001", r.Total.Profit.String())
	require.Equal(t, "2.3", r.Keys[101].UpstreamCost.String())
	require.Equal(t, "4.8000000001", r.Bindings[1].AccountSpend.String())
	require.Equal(t, "2", r.Bindings[2].AccountSpend.String())
	for _, id := range []int64{1, 2} {
		require.Nil(t, r.Bindings[id].Profit)
	}
	for _, id := range []int64{10, 11} {
		require.Equal(t, "shared_group", r.Groups[id].Reason)
		require.Nil(t, r.Groups[id].Profit)
	}
}

func TestUpMonDailyProfitIncompleteLedgers(t *testing.T) {
	data := UpMonDailyProfitData{
		Channels: []UpMonProfitChannel{{ID: 1, Kind: "sub2api"}, {ID: 2, Kind: "newapi"}},
		Groups:   []UpMonProfitGroup{{ID: 10, ChannelID: 1}, {ID: 11, ChannelID: 1}, {ID: 20, ChannelID: 2}},
		Bindings: []UpMonProfitBinding{
			{ID: 1, AccountID: 71, GroupID: 10, ChannelID: 1, KeyID: 101, Active: true},
			{ID: 2, AccountID: 72, GroupID: 11, ChannelID: 1, KeyID: 101, Active: true},
		},
		Costs: []UpMonProfitCost{{ChannelID: 1, KeyID: 101, Amount: decimal.NewFromInt(4), Currency: "USD", Source: "upstream_refresh_normalized"}},
	}
	r := data.BuildReport()
	for _, id := range []int64{10, 11} {
		require.Equal(t, "shared_group", r.Groups[id].Reason)
		require.True(t, r.Groups[id].Partial)
		require.Nil(t, r.Groups[id].UpstreamCost)
		require.Nil(t, r.Groups[id].Profit)
	}
	require.Len(t, r.Keys, 1)
	require.Equal(t, "4", r.Keys[101].UpstreamCost.String())
	require.Nil(t, r.Bindings[1].Profit)
	require.Nil(t, r.Bindings[2].Profit)
	require.Equal(t, "-4", r.Total.Profit.String())
	require.Equal(t, "no_binding", r.Channels[2].Reason)
	require.Nil(t, r.Groups[20].SiteSpend)
	data.HistoryUnavailable = true
	r = data.BuildReport()
	require.Nil(t, r.UnattributedSpend)
	require.Nil(t, r.Total.Profit)
	require.Nil(t, r.Bindings[1].AccountSpend)
	require.Nil(t, r.Keys[101].SiteSpend)
	require.Equal(t, "history_unavailable", r.Total.Reason)
	require.Equal(t, "4", r.Total.UpstreamCost.String())
	data.HistoryUnavailable = false
	data.Bindings = append(data.Bindings, UpMonProfitBinding{ID: 3, AccountID: 73, GroupID: 10, ChannelID: 1, KeyID: 102, Active: true})
	data.Costs = append(data.Costs, UpMonProfitCost{ChannelID: 1, KeyID: 102, Amount: decimal.NewFromInt(3), Currency: "USD", Source: "upstream_refresh_normalized"})
	r = data.BuildReport()
	require.Equal(t, "3", r.Groups[10].UpstreamCost.String())
	require.Equal(t, "-3", r.Groups[10].Profit.String())
	require.True(t, r.Groups[10].MissingCosts)
	require.Nil(t, r.Groups[11].UpstreamCost)
	require.Equal(t, "7", r.Channels[1].UpstreamCost.String())
	require.Equal(t, "7", r.Total.UpstreamCost.String())
	data.Bindings = data.Bindings[:1]
	data.Costs = data.Costs[:1]
	for _, tc := range []struct{ source, unit, want string }{
		{"upstream_refresh", "USD", "unverified_cost"},
		{"upstream_refresh_unverified", "quota", "unverified_rate"},
		{"upstream_refresh_normalized", "CNY", "currency_mismatch"},
	} {
		data.Costs[0].Source, data.Costs[0].Currency = tc.source, tc.unit
		r = data.BuildReport()
		require.Equal(t, tc.want, r.Bindings[1].Reason)
		require.Nil(t, r.Total.UpstreamCost)
		require.Nil(t, r.Total.Profit)
		require.Zero(t, r.ObservedChannels)
	}
	data.Costs[0].Currency = "USD"
	data.MismatchedChannels = map[int64]bool{1: true}
	r = data.BuildReport()
	require.Nil(t, r.Total.UpstreamCost)
	require.Equal(t, "timezone_mismatch", r.Groups[10].Reason)
	data.MismatchedChannels = nil
	data.Costs = nil
	r = data.BuildReport()
	require.Equal(t, "missing_cost", r.Bindings[1].Reason)
	data.Bindings[0].KeyID = 0
	r = data.BuildReport()
	require.Equal(t, "no_key", r.Groups[10].Reason)
	encoded, err := json.Marshal(r.Bindings[1])
	require.NoError(t, err)
	require.JSONEq(t, `{"site_spend":null,"upstream_cost":null,"profit":null,"reason":"no_key"}`, string(encoded))
}
