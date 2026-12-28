package service

import (
	"context"
	"encoding/json"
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

func (r *dailyProfitReaderStub) ReadDailyProfit(_ context.Context, start, end time.Time) (*UpMonDailyProfitData, error) {
	r.start, r.end = start, end
	return &UpMonDailyProfitData{}, nil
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
			{BindingID: 3, Amount: d("1.0000000001")}, {BindingID: 4, Amount: d("4")},
			{BindingID: 5, Amount: d("2")}, {Amount: d("0.125")},
		},
		Costs: []UpMonProfitCost{
			{ChannelID: 1, KeyID: 101, Amount: d("0.4200000005"), Currency: "USD", Source: UpMonProbeSource},
			{ChannelID: 1, KeyID: 102, Amount: d("0.00004"), Currency: "USD", Source: UpMonProbeSource},
			{ChannelID: 2, KeyID: 103, Amount: d("2.5"), Currency: "USD", Source: "upstream_refresh"},
			{ChannelID: 2, Amount: d("3.2"), Currency: "USD", Source: "upstream_refresh"},
		},
	}
	r := data.aggregate()
	require.Equal(t, "12.2250000001", r.Total.SiteSpend.String())
	require.Equal(t, "0.125", r.UnattributedSpend.String())
	require.Equal(t, "3.6200400005", r.Total.UpstreamCost.String())
	require.Equal(t, "8.6049599996", r.Total.Profit.String())
	require.True(t, r.Total.Partial)
	require.False(t, r.Total.Inferred)
	require.False(t, r.Total.CostEstimated)
	require.Equal(t, "mixed", r.Total.CostSource)
	require.Equal(t, 2, r.ObservedChannels)
	require.Equal(t, 1, r.KeyOnlyChannels)
	require.True(t, r.Channels[1].KeyOnly)
	require.True(t, r.Channels[1].Inferred)
	require.Equal(t, "api_key", r.Channels[1].CostSource)
	require.False(t, r.Channels[1].CostEstimated)
	require.True(t, r.Groups[10].KeyOnly)
	require.True(t, r.Groups[10].Inferred)
	require.Equal(t, "9.6799599996", r.Groups[10].Profit.String())
	require.Equal(t, "-0.5", r.Groups[20].Profit.String())
	require.Equal(t, "-1.2", r.Channels[2].Profit.String())
	require.Equal(t, "2", r.Bindings[1].AccountSpend.String())
	require.Equal(t, "5.1", r.Bindings[2].AccountSpend.String())
	require.Equal(t, "1.0000000001", r.Bindings[3].AccountSpend.String())
	// Only account 71's active row includes the spend before the first binding.
	require.False(t, r.Bindings[1].AccountInferred)
	require.True(t, r.Bindings[2].AccountInferred)
	require.False(t, r.Bindings[3].AccountInferred)
	for _, id := range []int64{1, 2, 3} {
		require.True(t, r.Bindings[id].Shared)
		require.True(t, r.Bindings[id].Inferred)
		require.False(t, r.Bindings[id].CostEstimated)
		require.Equal(t, "6.1000000001", r.Bindings[id].SiteSpend.String())
		require.Equal(t, "5.6799999996", r.Bindings[id].Profit.String())
	}
	// A panel bill, including a real zero, always takes precedence.
	data.Costs = append(data.Costs, UpMonProfitCost{ChannelID: 1, Amount: decimal.Zero, Currency: "USD", Source: "upstream_refresh_normalized"})
	r = data.aggregate()
	require.Zero(t, r.KeyOnlyChannels)
	require.Equal(t, "3.2", r.Total.UpstreamCost.String())
	require.False(t, r.Channels[1].KeyOnly)
	require.Equal(t, "account", r.Channels[1].CostSource)
	require.Equal(t, "account", r.Total.CostSource)
	require.Equal(t, "0", r.Channels[1].UpstreamCost.String())
}

func TestUpMonDailyProfitCostSources(t *testing.T) {
	for _, tc := range []struct {
		source, kind, account, key string
		estimated                  bool
	}{
		{"upstream_refresh_normalized", "sub2api", "account", "account_key", false},
		{"upstream_refresh", "newapi", "account", "newapi_key", false},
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
			r := data.aggregate()
			for _, m := range []UpMonProfitMetric{r.Total, r.Channels[1], r.Groups[10], r.Keys[101], r.Bindings[1]} {
				require.True(t, m.Partial)
				require.False(t, m.Inferred)
				require.False(t, m.AccountInferred)
				require.Equal(t, tc.estimated, m.CostEstimated)
			}
			require.Equal(t, tc.account, r.Total.CostSource)
			require.Equal(t, tc.key, r.Groups[10].CostSource)
			require.Equal(t, "-3", r.Channels[1].Profit.String())
			require.Equal(t, "-2", r.Bindings[1].Profit.String())
			data.Costs[0].Amount = decimal.Zero
			data.Costs[1].Amount = decimal.Zero
			r = data.aggregate()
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
	r := data.aggregate()
	require.False(t, r.Keys[101].CostEstimated)
	require.True(t, r.Bindings[2].CostEstimated)
	for _, m := range []UpMonProfitMetric{r.Total, r.Channels[1], r.Groups[10]} {
		require.Equal(t, "mixed", m.CostSource)
		require.Equal(t, "3", m.UpstreamCost.String())
		require.True(t, m.CostEstimated)
	}
	// A direct account bill displaces the estimate at channel and site level.
	data.Costs = append(data.Costs, UpMonProfitCost{ChannelID: 1, Amount: decimal.NewFromInt(4), Currency: "USD", Source: "upstream_refresh_normalized"})
	r = data.aggregate()
	require.True(t, r.Total.Partial) // No bill from channel 2.
	require.False(t, r.Total.CostEstimated)
	require.False(t, r.Channels[1].CostEstimated)
	require.True(t, r.Groups[10].CostEstimated)
	require.Equal(t, "4", r.Total.UpstreamCost.String())
	data.Costs = append(data.Costs, UpMonProfitCost{ChannelID: 2, Amount: decimal.NewFromInt(5), Source: "upstream_ops_snapshots"})
	r = data.aggregate()
	require.True(t, r.Total.CostEstimated)
	require.Equal(t, "snapshot", r.Channels[2].CostSource)
	require.Nil(t, r.Channels[2].Profit)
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
	r := data.aggregate()
	require.Equal(t, "2", r.Groups[10].UpstreamCost.String())
	require.False(t, r.Bindings[2].MissingCosts)
	require.Nil(t, r.Keys[102].Profit)
	for _, m := range []UpMonProfitMetric{r.Total, r.Channels[1], r.Groups[10]} {
		require.True(t, m.MissingCosts)
		require.False(t, m.CostEstimated)
		require.Equal(t, "5", m.Profit.String())
	}
	data.Costs = append(data.Costs, UpMonProfitCost{ChannelID: 1, KeyID: 102, Amount: decimal.NewFromInt(1), Currency: "USD", Source: UpMonProbeHistoricalRate})
	r = data.aggregate()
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
	r := data.aggregate()
	for _, id := range []int64{10, 11} {
		require.Equal(t, "shared_group", r.Groups[id].Reason)
		require.Nil(t, r.Groups[id].Profit)
	}
	require.Equal(t, "-4", r.Total.Profit.String())
	require.Equal(t, "no_binding", r.Channels[2].Reason)
	require.Nil(t, r.Groups[20].SiteSpend)
	data.HistoryUnavailable = true
	r = data.aggregate()
	require.Nil(t, r.UnattributedSpend)
	require.Nil(t, r.Total.Profit)
	require.Nil(t, r.Bindings[1].AccountSpend)
	require.Nil(t, r.Keys[101].SiteSpend)
	require.Equal(t, "history_unavailable", r.Total.Reason)
	require.Equal(t, "4", r.Total.UpstreamCost.String())
	data.HistoryUnavailable = false
	data.Bindings = data.Bindings[:1]
	for _, tc := range []struct{ source, unit, want string }{
		{"upstream_refresh", "USD", "unverified_cost"},
		{"upstream_refresh_unverified", "quota", "unverified_rate"},
		{"upstream_refresh_normalized", "CNY", "currency_mismatch"},
	} {
		data.Costs[0].Source, data.Costs[0].Currency = tc.source, tc.unit
		r = data.aggregate()
		require.Equal(t, tc.want, r.Bindings[1].Reason)
		require.Nil(t, r.Total.UpstreamCost)
		require.Nil(t, r.Total.Profit)
		require.Zero(t, r.ObservedChannels)
	}
	data.Costs[0].Currency = "USD"
	data.MismatchedChannels = map[int64]bool{1: true}
	r = data.aggregate()
	require.Nil(t, r.Total.UpstreamCost)
	require.Equal(t, "timezone_mismatch", r.Groups[10].Reason)
	data.MismatchedChannels = nil
	data.Costs = nil
	r = data.aggregate()
	require.Equal(t, "missing_cost", r.Bindings[1].Reason)
	data.Bindings[0].KeyID = 0
	r = data.aggregate()
	require.Equal(t, "no_key", r.Groups[10].Reason)
	encoded, err := json.Marshal(r.Bindings[1])
	require.NoError(t, err)
	require.JSONEq(t, `{"site_spend":"0","account_spend":"0","upstream_cost":null,"profit":null,"reason":"no_key"}`, string(encoded))
}
