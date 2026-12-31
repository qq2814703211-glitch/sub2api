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
	require.Equal(t, "0.05", unknown.Total.UpstreamCost.String())
	require.Equal(t, "2.000000000002", point.Total.SiteSpend.String())
	require.Equal(t, "2.420000000004", point.Total.UpstreamCost.String())
	require.Equal(t, "-0.420000000002", point.Total.Profit.String())
	require.Equal(t, "0.700000000001", point.UnattributedSpend.String())
	require.Equal(t, "0", point.UnresolvedSpend.String())
	require.True(t, point.PartialCosts)
	require.False(t, point.Total.CostEstimated)
	require.Equal(t, 2, point.KeyOnlyChannels)
	require.Equal(t, 3, point.TotalChannels)
	require.Equal(t, 3, point.ObservedChannels)
	encoded, err := json.Marshal(point)
	require.NoError(t, err)
	require.JSONEq(t, `{
		"day":"2026-09-06",
		"total":{"site_spend":"2.000000000002","upstream_cost":"2.420000000004","profit":"-0.420000000002","partial":true,"cost_source":"mixed"},
		"observed_channels":3,"total_channels":3,"key_only_channels":2,"unattributed_spend":"0.700000000001",
		"unresolved_spend":"0","partial_costs":true
	}`, string(encoded))
	report, err := svc.DailyProfit(ctx, today)
	require.NoError(t, err)
	require.Equal(t, "1.420000000002", report.Groups[10].UpstreamCost.String())
	require.Equal(t, "0", report.Channels[2].SiteSpend.String())
	require.Equal(t, "-1.000000000002", report.Channels[2].Profit.String())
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

func TestUpMonDailyProfitSeparatesMissingUpstreamCosts(t *testing.T) {
	d := decimal.RequireFromString
	data := UpMonDailyProfitData{
		Channels: []UpMonProfitChannel{{ID: 1, Kind: "sub2api"}, {ID: 2, Kind: "sub2api"}},
		Groups:   []UpMonProfitGroup{{ID: 10, ChannelID: 1}, {ID: 20, ChannelID: 2}},
		Bindings: []UpMonProfitBinding{
			{ID: 1, ChannelID: 1, GroupID: 10, KeyID: 101, Active: true},
			{ID: 2, ChannelID: 2, GroupID: 20, KeyID: 201, Active: true},
		},
		Spends: []UpMonProfitSpend{{BindingID: 1, Amount: d("10")}, {BindingID: 2, Amount: d("100")}},
		Costs:  []UpMonProfitCost{{ChannelID: 1, Amount: d("12"), Currency: "USD", Source: "upstream_refresh_normalized"}},
	}
	report := data.BuildReport()
	require.Equal(t, "110", report.Total.SiteSpend.String())
	require.Equal(t, "12", report.Total.UpstreamCost.String())
	require.Equal(t, "98", report.Total.Profit.String())
	require.Equal(t, "0", report.UnattributedSpend.String())
	require.Equal(t, "100", report.UnresolvedSpend.String())
	coveredSales := report.Total.SiteSpend.Sub(*report.UnresolvedSpend).Sub(*report.UnattributedSpend)
	require.Equal(t, "10", coveredSales.String())
	require.Equal(t, "-2", coveredSales.Sub(*report.Total.UpstreamCost).String())
	require.True(t, report.PartialCosts)
	require.False(t, report.Total.CostEstimated)

	data.Spends = append(data.Spends, UpMonProfitSpend{Amount: d("3.25")})
	report = data.BuildReport()
	require.Equal(t, "3.25", report.UnattributedSpend.String())
	require.Equal(t, "100", report.UnresolvedSpend.String())
	require.True(t, report.PartialCosts)

	data.Costs = append(data.Costs, UpMonProfitCost{ChannelID: 2, KeyID: 201, Amount: d("0"), Currency: "USD", Source: UpMonProbeSource})
	report = data.BuildReport()
	require.Equal(t, "0", report.UnresolvedSpend.String())
	require.True(t, report.PartialCosts)
	require.False(t, report.Total.CostEstimated)

	data.Costs[1].KeyID, data.Costs[1].Source = 0, "upstream_refresh_normalized"
	report = data.BuildReport()
	require.True(t, report.Total.Partial)
	require.False(t, report.PartialCosts)
	require.Equal(t, "0", report.UnresolvedSpend.String())

	data.Costs[0].Source = "upstream_ops_snapshots"
	report = data.BuildReport()
	require.True(t, report.PartialCosts)
	require.True(t, report.Total.CostEstimated)
	require.Equal(t, "0", report.UnresolvedSpend.String())
}

func TestUpMonDailyProfitStandaloneKeyDebitWithoutSiteSales(t *testing.T) {
	d := decimal.RequireFromString
	data := UpMonDailyProfitData{
		Channels: []UpMonProfitChannel{{ID: 1, Kind: "sub2api"}},
		Costs: []UpMonProfitCost{
			{ChannelID: 1, KeyID: 101, Amount: d("0.125"), Currency: "USD", Source: UpMonProbeSource},
			{ChannelID: 1, KeyID: 101, Amount: d("0.125"), Currency: "USD", Source: UpMonProbeSource},
			{ChannelID: 1, KeyID: 102, Amount: d("50"), Currency: "USD", Source: "upstream_refresh_unverified"},
			{ChannelID: 1, KeyID: 103, Amount: d("40"), Currency: "USD", Source: "upstream_refresh"},
			{ChannelID: 1, KeyID: 104, Amount: d("30"), Currency: "CNY", Source: UpMonProbeSource},
		},
	}
	report := data.BuildReport()
	require.Equal(t, "0", report.Total.SiteSpend.String())
	require.Equal(t, "0.125", report.Total.UpstreamCost.String())
	require.Equal(t, "-0.125", report.Total.Profit.String())
	require.True(t, report.Total.MissingCosts)
	require.False(t, report.Total.CostEstimated)
	require.Equal(t, 1, report.ObservedChannels)
	require.Equal(t, 1, report.KeyOnlyChannels)
	require.Empty(t, report.Keys)
	data.Costs = data.Costs[2:]
	report = data.BuildReport()
	require.Nil(t, report.Total.UpstreamCost)
	require.Nil(t, report.Total.Profit)
	require.Zero(t, report.ObservedChannels)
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
	require.Equal(t, "1.5900000001", report.Total.SiteSpend.String())
	require.Equal(t, "0.05", report.UnattributedSpend.String())
	require.Equal(t, "1.24", report.UnresolvedSpend.String())
	require.Equal(t, "0.02", report.Total.UpstreamCost.String())
	covered := report.Total.SiteSpend.Sub(*report.UnattributedSpend).Sub(*report.UnresolvedSpend)
	require.Equal(t, "0.2800000001", covered.Sub(*report.Total.UpstreamCost).String())

	data.Costs = append(data.Costs, UpMonProfitCost{ChannelID: 1, Amount: d("2.5"), Currency: "USD", Source: "upstream_refresh_normalized"})
	report = data.BuildReport()
	require.Equal(t, "0", report.UnresolvedSpend.String())
	require.Equal(t, "2.5", report.Total.UpstreamCost.String())
	require.Equal(t, "-0.9099999999", report.Total.Profit.String())
}

func TestUpMonDailyProfitSharedKeysAndRebinding(t *testing.T) {
	d := decimal.RequireFromString
	data := UpMonDailyProfitData{
		Channels: []UpMonProfitChannel{{ID: 1, Kind: "sub2api"}, {ID: 2, Kind: "newapi"}},
		Groups:   []UpMonProfitGroup{{ID: 10, ChannelID: 1}, {ID: 20, ChannelID: 2}},
		Bindings: []UpMonProfitBinding{
			{ID: 1, AccountID: 71, GroupID: 10, ChannelID: 1, KeyID: 101},
			{ID: 2, AccountID: 71, GroupID: 10, ChannelID: 1, KeyID: 101, Active: true},
			{ID: 3, AccountID: 72, GroupID: 10, ChannelID: 1, KeyID: 101, Active: true},
			{ID: 4, AccountID: 73, GroupID: 10, ChannelID: 1, KeyID: 102, Active: true},
			{ID: 5, AccountID: 74, GroupID: 20, ChannelID: 2, KeyID: 103, Active: true},
		},
		Spends: []UpMonProfitSpend{
			{BindingID: 1, Amount: d("0.1"), Inferred: true},
			{BindingID: 1, Amount: d("2")}, {BindingID: 2, Amount: d("3")},
			{BindingID: 3, Amount: d("0.1000000001")}, {BindingID: 4, Amount: d("0.00004")},
			{BindingID: 5, Amount: d("2")}, {Amount: d("0.125")},
		},
		Costs: []UpMonProfitCost{
			{ChannelID: 1, KeyID: 101, Amount: d("0.4200000005"), Currency: "USD", Source: UpMonProbeSource, Partial: true},
			{ChannelID: 1, KeyID: 102, Amount: d("0.00004"), Currency: "USD", Source: UpMonProbeSource},
			{ChannelID: 2, KeyID: 103, Amount: d("2.5"), Currency: "USD", Source: "upstream_refresh"},
			{ChannelID: 2, Amount: d("3.2"), Currency: "USD", Source: "upstream_refresh"},
		},
	}
	r := data.BuildReport()
	require.Equal(t, "7.3250400001", r.Total.SiteSpend.String())
	require.Equal(t, "0.125", r.UnattributedSpend.String())
	require.Equal(t, "2.9200400005", r.Total.UpstreamCost.String())
	require.Equal(t, "4.4049999996", r.Total.Profit.String())
	require.True(t, r.Total.Partial)
	require.False(t, r.Total.Inferred)
	require.False(t, r.Total.CostEstimated)
	require.Equal(t, "mixed", r.Total.CostSource)
	require.Equal(t, 2, r.ObservedChannels)
	require.Equal(t, 2, r.KeyOnlyChannels)
	require.True(t, r.Channels[1].KeyOnly)
	require.True(t, r.Channels[1].Inferred)
	require.Equal(t, "api_key", r.Channels[1].CostSource)
	require.False(t, r.Channels[1].CostEstimated)
	require.True(t, r.Groups[10].KeyOnly)
	require.True(t, r.Groups[10].Inferred)
	require.Equal(t, "4.7799999996", r.Groups[10].Profit.String())
	require.Equal(t, "-0.5", r.Groups[20].Profit.String())
	require.Equal(t, "-0.5", r.Channels[2].Profit.String())
	require.Len(t, r.Keys, 3)
	require.Equal(t, "5.2000000001", r.Keys[101].SiteSpend.String())
	require.Equal(t, "0.4200000005", r.Keys[101].UpstreamCost.String())
	require.Equal(t, "4.7799999996", r.Keys[101].Profit.String())
	require.True(t, r.Keys[101].Inferred)
	closed := r.Bindings[1]
	require.Equal(t, "2", closed.SiteSpend.String())
	require.Nil(t, closed.UpstreamCost)
	require.Nil(t, closed.Profit)
	require.Empty(t, closed.Reason)
	require.False(t, closed.Inferred)
	for _, tc := range []struct {
		id                  int64
		spend, cost, profit string
		inferred, partial   bool
	}{
		{2, "5.1", "0.4200000005", "4.6799999995", true, true},
		{3, "0.1000000001", "0.4200000005", "-0.3200000004", false, true},
		{4, "0.00004", "0.00004", "0", false, false},
	} {
		m := r.Bindings[tc.id]
		require.Equal(t, tc.spend, m.SiteSpend.String())
		require.Equal(t, tc.cost, m.UpstreamCost.String())
		require.Equal(t, tc.profit, m.Profit.String())
		require.Equal(t, "api_key", m.CostSource)
		require.Equal(t, tc.inferred, m.Inferred)
		require.Equal(t, tc.partial, m.Partial)
		require.False(t, m.CostEstimated)
		require.False(t, m.KeyOnly)
	}
	for _, m := range r.Bindings {
		require.Equal(t, m.SiteSpend, m.AccountSpend)
		require.Equal(t, m.Inferred, m.AccountInferred)
		require.False(t, m.Shared)
	}
	// Complete bound-key coverage takes precedence over the panel total.
	data.Costs = append(data.Costs, UpMonProfitCost{ChannelID: 1, Amount: decimal.Zero, Currency: "USD", Source: "upstream_refresh_normalized"})
	r = data.BuildReport()
	require.Equal(t, 2, r.KeyOnlyChannels)
	require.Equal(t, "2.9200400005", r.Total.UpstreamCost.String())
	require.True(t, r.Channels[1].KeyOnly)
	require.Equal(t, "api_key", r.Channels[1].CostSource)
	require.Equal(t, "mixed", r.Total.CostSource)
	require.Equal(t, "0.4200400005", r.Channels[1].UpstreamCost.String())
	require.Equal(t, "0.4200000005", r.Bindings[2].UpstreamCost.String())
}

func TestUpMonDailyProfitKeepsCostForHistoricalKeyWithoutActiveBinding(t *testing.T) {
	d := decimal.RequireFromString
	data := UpMonDailyProfitData{
		Channels: []UpMonProfitChannel{{ID: 1, Kind: "newapi"}},
		Groups:   []UpMonProfitGroup{{ID: 10, ChannelID: 1}},
		Bindings: []UpMonProfitBinding{
			{ID: 2, AccountID: 71, GroupID: 10, ChannelID: 1, KeyID: 101},
			{ID: 1, AccountID: 71, GroupID: 10, ChannelID: 1, KeyID: 101},
			{ID: 3, AccountID: 71, GroupID: 10, ChannelID: 1, KeyID: 102, Active: true},
		},
		Spends: []UpMonProfitSpend{
			{BindingID: 1, Amount: d("0.75"), Inferred: true},
			{BindingID: 1, Amount: d("1")},
			{BindingID: 2, Amount: d("2")},
			{BindingID: 3, Amount: d("3")},
		},
		Costs: []UpMonProfitCost{
			{ChannelID: 1, KeyID: 101, Amount: d("7"), Currency: "USD", Source: "upstream_refresh"},
			{ChannelID: 1, KeyID: 102, Amount: decimal.Zero, Currency: "USD", Source: "upstream_refresh"},
		},
	}
	r := data.BuildReport()
	require.Equal(t, "1", r.Bindings[1].SiteSpend.String())
	require.False(t, r.Bindings[1].Inferred)
	require.Nil(t, r.Bindings[1].UpstreamCost)
	require.Nil(t, r.Bindings[1].Profit)
	require.Equal(t, "2", r.Bindings[2].SiteSpend.String())
	require.Equal(t, "7", r.Bindings[2].UpstreamCost.String())
	require.Equal(t, "newapi_key", r.Bindings[2].CostSource)
	require.Equal(t, "-5", r.Bindings[2].Profit.String())
	require.Equal(t, "3", r.Bindings[3].SiteSpend.String())
	require.Equal(t, "0", r.Bindings[3].UpstreamCost.String())
	require.Equal(t, "3", r.Bindings[3].Profit.String())
	require.Equal(t, "3.75", r.Keys[101].SiteSpend.String())
	require.True(t, r.Keys[101].Inferred)
	for _, m := range []UpMonProfitMetric{r.Channels[1], r.Groups[10], r.Total} {
		require.Equal(t, "6.75", m.SiteSpend.String())
		require.Equal(t, "7", m.UpstreamCost.String())
		require.Equal(t, "-0.25", m.Profit.String())
	}
}

func TestUpMonDailyProfitCostSources(t *testing.T) {
	for _, tc := range []struct {
		source, kind, account, key string
		estimated                  bool
	}{
		{"upstream_refresh_normalized", "sub2api", "account_key", "account_key", false},
		{"upstream_refresh", "newapi", "newapi_key", "newapi_key", false},
		{"sub2api_closed_day_estimate", "sub2api", "historical_rate", "historical_rate", true},
		{"newapi_closed_day_estimate", "newapi", "historical_rate", "historical_rate", true},
	} {
		t.Run(tc.source, func(t *testing.T) {
			data := UpMonDailyProfitData{
				Channels: []UpMonProfitChannel{{ID: 1, Kind: tc.kind}},
				Groups:   []UpMonProfitGroup{{ID: 10, ChannelID: 1}},
				Bindings: []UpMonProfitBinding{{ID: 1, AccountID: 71, GroupID: 10, ChannelID: 1, KeyID: 101, Active: true}},
				Spends:   []UpMonProfitSpend{{BindingID: 1, Inferred: true, Amount: decimal.Zero}},
				Costs: []UpMonProfitCost{
					{ChannelID: 1, KeyID: 101, Amount: decimal.NewFromInt(2), Currency: "USD", Source: tc.source, Partial: true},
					{ChannelID: 1, Amount: decimal.NewFromInt(3), Currency: "USD", Source: tc.source, Partial: true},
				},
			}
			r := data.BuildReport()
			for _, m := range []UpMonProfitMetric{r.Total, r.Channels[1], r.Groups[10], r.Keys[101], r.Bindings[1]} {
				require.True(t, m.Partial)
				require.False(t, m.Inferred)
				require.False(t, m.AccountInferred)
				require.Equal(t, tc.estimated, m.CostEstimated)
			}
			require.Equal(t, tc.account, r.Total.CostSource)
			require.Equal(t, tc.key, r.Groups[10].CostSource)
			wantProfit := "-2"
			if tc.estimated {
				wantProfit = "-3"
			}
			require.Equal(t, wantProfit, r.Channels[1].Profit.String())
			require.Equal(t, "-2", r.Bindings[1].Profit.String())
			data.Costs[0].Amount = decimal.Zero
			data.Costs[1].Amount = decimal.Zero
			r = data.BuildReport()
			require.False(t, r.Total.CostEstimated)
			require.False(t, r.Bindings[1].CostEstimated)
		})
	}
}

func TestUpMonDailyProfitEstimateFollowsSelectedBill(t *testing.T) {
	data := UpMonDailyProfitData{
		Channels: []UpMonProfitChannel{{ID: 1, Kind: "sub2api"}, {ID: 2, Kind: "newapi"}},
		Groups:   []UpMonProfitGroup{{ID: 10, ChannelID: 1}},
		Bindings: []UpMonProfitBinding{
			{ID: 1, AccountID: 71, GroupID: 10, ChannelID: 1, KeyID: 101, Active: true},
			{ID: 2, AccountID: 72, GroupID: 10, ChannelID: 1, KeyID: 102, Active: true},
		},
		Costs: []UpMonProfitCost{
			{ChannelID: 1, KeyID: 101, Amount: decimal.NewFromInt(2), Currency: "USD", Source: UpMonProbeSource},
			{ChannelID: 1, KeyID: 102, Amount: decimal.NewFromInt(1), Currency: "USD", Source: "sub2api_closed_day_estimate"},
		},
	}
	r := data.BuildReport()
	require.False(t, r.Keys[101].CostEstimated)
	require.True(t, r.Bindings[2].CostEstimated)
	for _, m := range []UpMonProfitMetric{r.Total, r.Channels[1], r.Groups[10]} {
		require.Equal(t, "mixed", m.CostSource)
		require.Equal(t, "3", m.UpstreamCost.String())
		require.True(t, m.CostEstimated)
	}
	// A direct account bill displaces the estimate at channel and site level.
	data.Costs = append(data.Costs, UpMonProfitCost{ChannelID: 1, Amount: decimal.NewFromInt(4), Currency: "USD", Source: "upstream_refresh_normalized"})
	r = data.BuildReport()
	require.True(t, r.Total.Partial) // No bill from channel 2.
	require.False(t, r.Total.CostEstimated)
	require.False(t, r.Channels[1].CostEstimated)
	require.True(t, r.Groups[10].CostEstimated)
	require.Equal(t, "4", r.Total.UpstreamCost.String())
	data.Costs = append(data.Costs, UpMonProfitCost{ChannelID: 2, Amount: decimal.NewFromInt(5), Source: "upstream_ops_snapshots"})
	r = data.BuildReport()
	require.True(t, r.Total.CostEstimated)
	require.Equal(t, "snapshot", r.Channels[2].CostSource)
	require.Equal(t, "-5", r.Channels[2].Profit.String())
	require.Equal(t, "9", r.Total.UpstreamCost.String())
}

func TestUpMonDailyProfitMissingKeyIsCoverageOnly(t *testing.T) {
	data := UpMonDailyProfitData{
		Channels: []UpMonProfitChannel{{ID: 1, Kind: "sub2api"}},
		Groups:   []UpMonProfitGroup{{ID: 10, ChannelID: 1}},
		Bindings: []UpMonProfitBinding{
			{ID: 1, AccountID: 71, GroupID: 10, ChannelID: 1, KeyID: 101},
			{ID: 2, AccountID: 71, GroupID: 10, ChannelID: 1, KeyID: 101, Active: true},
			{ID: 3, AccountID: 72, GroupID: 10, ChannelID: 1, KeyID: 102, Active: true},
		},
		Spends: []UpMonProfitSpend{{BindingID: 2, Amount: decimal.NewFromInt(7)}},
		Costs:  []UpMonProfitCost{{ChannelID: 1, KeyID: 101, Amount: decimal.NewFromInt(2), Currency: "USD", Source: UpMonProbeSource}},
	}
	r := data.BuildReport()
	require.Equal(t, "2", r.Groups[10].UpstreamCost.String())
	require.False(t, r.Bindings[2].MissingCosts)
	require.Nil(t, r.Keys[102].Profit)
	for _, m := range []UpMonProfitMetric{r.Total, r.Channels[1], r.Groups[10]} {
		require.True(t, m.MissingCosts)
		require.False(t, m.CostEstimated)
		require.Equal(t, "5", m.Profit.String())
	}
	data.Costs = append(data.Costs, UpMonProfitCost{ChannelID: 1, KeyID: 102, Amount: decimal.NewFromInt(1), Currency: "USD", Source: UpMonProbeHistoricalRate})
	r = data.BuildReport()
	require.False(t, r.Bindings[2].CostEstimated)
	for _, m := range []UpMonProfitMetric{r.Total, r.Channels[1], r.Groups[10], r.Bindings[3]} {
		require.False(t, m.MissingCosts)
		require.True(t, m.CostEstimated)
		require.Equal(t, "api_key", m.CostSource)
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
		require.Equal(t, "missing_cost", r.Groups[id].Reason)
		require.True(t, r.Groups[id].Partial)
		require.Nil(t, r.Groups[id].UpstreamCost)
		require.Nil(t, r.Groups[id].Profit)
	}
	require.Len(t, r.Keys, 1)
	require.Equal(t, "4", r.Keys[101].UpstreamCost.String())
	require.Equal(t, "-4", r.Bindings[1].Profit.String())
	require.Equal(t, "-4", r.Bindings[2].Profit.String())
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
	require.JSONEq(t, `{"site_spend":"0","account_spend":"0","upstream_cost":null,"profit":null,"reason":"no_key"}`, string(encoded))
}
