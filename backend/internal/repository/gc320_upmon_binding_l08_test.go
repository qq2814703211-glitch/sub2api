//go:build integration

package repository

// L08 acceptance (GloryCode 0.3.20, lane up-bind-fix): rebinding on the same
// natural day must attribute each request to the binding interval that priced
// it. Account rate 0.25 -> 0.75, base cost 2 -> old request 0.50 (group A),
// new request 1.50 (group B). The current binding of B must never absorb A's
// 0.50 in the today/selected-day columns.
//
// Run:
//   go test -tags=integration -p 1 -count=1 -v -run '^TestGC320L08SameDayRebindAttribution$' ./internal/repository

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

func TestGC320L08SameDayRebindAttribution(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	accounts := newAccountRepositoryWithSQL(client, integrationDB, nil)
	upmon := NewUpstreamMonitorRepository(integrationDB)
	usageRepo := newUsageLogRepositoryWithSQL(client, integrationDB)
	adapter := NewUpMonAdminRepositoryAdapter(upmon, accounts)
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())

	channel := upmonBindingTestChannel(t, upmon, suffix)
	groupA := upmonBindingTestGroup(t, upmon, channel.ID, "group-a", "0.25", true)
	groupB := upmonBindingTestGroup(t, upmon, channel.ID, "group-b", "0.75", true)

	account := upmonBindingTestAccount(t, client, "bind-l08-"+suffix, 1.0, nil)
	user := mustCreateUser(t, client, &service.User{Email: "l08-" + suffix + "@test.local"})
	usageGroup := mustCreateGroup(t, client, &service.Group{Name: "l08-group-" + suffix})
	t.Cleanup(func() {
		_, err := integrationDB.ExecContext(ctx, `UPDATE groups SET deleted_at = NOW() WHERE id = $1`, usageGroup.ID)
		require.NoError(t, err)
	})
	key := mustCreateAPIKey(t, user.ID, usageGroup.ID)

	// Anchor the whole scenario in one UTC natural day in the past (12:00 UTC),
	// so the rebind's NOW() timestamps are moved back explicitly and the
	// same-day attribution never depends on the wall clock.
	anchor := time.Date(2026, 3, 15, 12, 0, 0, 0, time.UTC)
	day := "2026-03-15"

	// 1) Bind to A (rate 0.25), then move the interval back to 10:00-12:00.
	loaded := upmonLoadAccountForEdit(t, accounts, account.ID)
	require.NoError(t, accounts.UpdateWithAccountBillingSettings(ctx, loaded, service.AccountBillingSettingsUpdate{
		Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{
			GroupID: groupA.ID, Revision: groupA.Revision,
		}},
	}))
	require.InDelta(t, 0.25, upmonReadAccountRate(t, account.ID), 1e-9)
	aBindingID, aGroupID, ok := upmonReadActiveBinding(t, account.ID)
	require.True(t, ok)
	require.Equal(t, groupA.ID, aGroupID)
	_, err := integrationDB.ExecContext(ctx,
		`UPDATE upmon_bindings SET started_at = $2 WHERE id = $1`, aBindingID, anchor.Add(-2*time.Hour))
	require.NoError(t, err)

	// Request 1 priced while bound to A: base 2 x 0.25 = 0.50.
	rateA := 0.25
	pricedA := anchor.Add(-time.Hour)
	_, err = usageRepo.Create(ctx, &service.UsageLog{
		UserID: user.ID, APIKeyID: key, AccountID: account.ID, RequestID: "l08-a-" + suffix,
		Model: "claude-sonnet", InputTokens: 1000, OutputTokens: 1000,
		TotalCost: 2, ActualCost: 2, RateMultiplier: 1,
		AccountRateMultiplier: &rateA,
		PricingAt:             &pricedA,
		CreatedAt:             anchor.Add(30 * time.Minute), // Stream finishes after rebind.
	})
	require.NoError(t, err)

	// 2) Rebind to B (rate 0.75); A closes at 12:00, B opens at 12:00.
	loaded = upmonLoadAccountForEdit(t, accounts, account.ID)
	require.NoError(t, accounts.UpdateWithAccountBillingSettings(ctx, loaded, service.AccountBillingSettingsUpdate{
		Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{
			GroupID: groupB.ID, Revision: groupB.Revision,
		}},
	}))
	require.InDelta(t, 0.75, upmonReadAccountRate(t, account.ID), 1e-9)
	bBindingID, bGroupID, ok := upmonReadActiveBinding(t, account.ID)
	require.True(t, ok)
	require.Equal(t, groupB.ID, bGroupID)
	_, err = integrationDB.ExecContext(ctx,
		`UPDATE upmon_bindings SET ended_at = $2 WHERE id = $1`, aBindingID, anchor)
	require.NoError(t, err)
	_, err = integrationDB.ExecContext(ctx,
		`UPDATE upmon_bindings SET started_at = $2 WHERE id = $1`, bBindingID, anchor)
	require.NoError(t, err)

	// The account has a request today, but it belongs to the earlier binding.
	before, err := adapter.ChannelBindingStats(ctx, channel.ID, "UTC", day, anchor.Add(time.Minute))
	require.NoError(t, err)
	require.Len(t, before.Rows, 1)
	require.Nil(t, before.Rows[0].TodayLocalCost)
	require.Equal(t, "before_binding", before.Rows[0].TodayLocalNullReason)
	require.Equal(t, "before_binding", before.Rows[0].SelectedLocalNullReason)
	require.Equal(t, "no_requests", before.Rows[0].TotalLocalNullReason)
	require.Equal(t, "0.5", before.Rows[0].AccountTotalCost.String())
	priorDay, err := adapter.ChannelBindingStats(ctx, channel.ID, "UTC", "2026-03-14", anchor.Add(time.Minute))
	require.NoError(t, err)
	require.Len(t, priorDay.Rows, 1)
	require.Equal(t, "before_binding", priorDay.Rows[0].SelectedLocalNullReason)

	// Request 2 priced while bound to B: base 2 x 0.75 = 1.50.
	rateB := 0.75
	_, err = usageRepo.Create(ctx, &service.UsageLog{
		UserID: user.ID, APIKeyID: key, AccountID: account.ID, RequestID: "l08-b-" + suffix,
		Model: "claude-sonnet", InputTokens: 1000, OutputTokens: 1000,
		TotalCost: 2, ActualCost: 2, RateMultiplier: 1,
		AccountRateMultiplier: &rateB,
		CreatedAt:             anchor.Add(1 * time.Hour),
	})
	require.NoError(t, err)

	// 3) Read the bindings picture for the channel on that day.
	stats, err := adapter.ChannelBindingStats(ctx, channel.ID, "UTC", day, anchor.Add(2*time.Hour))
	require.NoError(t, err)
	require.Equal(t, 1, stats.ActiveAccountCount, "only the current binding counts as active")
	require.Len(t, stats.Rows, 1)
	row := stats.Rows[0]
	require.Equal(t, groupB.ID, row.GroupID, "the active row must be group B, not the closed group A")

	// Red assertion: the current binding's today/selected-day cost must be only
	// the 1.50 priced inside B, never A's 0.50 from the same account and day.
	require.NotNil(t, row.TodayLocalCost)
	require.InDelta(t, 1.50, row.TodayLocalCost.InexactFloat64(), 1e-9,
		"today cost of group B must not include old group A's 0.50 (got %s)", row.TodayLocalCost.String())
	require.NotNil(t, row.SelectedLocalCost)
	require.InDelta(t, 1.50, row.SelectedLocalCost.InexactFloat64(), 1e-9,
		"selected-day cost of group B must not include old group A's 0.50 (got %s)", row.SelectedLocalCost.String())
	require.NotNil(t, row.TotalLocalCost)
	require.InDelta(t, 1.50, row.TotalLocalCost.InexactFloat64(), 1e-9,
		"total cost of group B must be its own interval total")
	require.False(t, row.StartedAt.IsZero(), "the active row must carry its interval start")

	// The closed A interval stays visible in history with its own 0.50.
	var sawA, sawB bool
	for _, hr := range stats.History {
		if hr.GroupID == groupA.ID {
			sawA = true
			require.NotNil(t, hr.LocalCost)
			require.InDelta(t, 0.50, hr.LocalCost.InexactFloat64(), 1e-9,
				"closed group A keeps its own 0.50, not re-priced as B")
			require.False(t, hr.StartedAt.IsZero())
			require.False(t, hr.EndedAt.IsZero())
		}
		if hr.GroupID == groupB.ID {
			sawB = true
		}
	}
	require.True(t, sawA, "history must include the closed A interval (got %+v)", stats.History)
	require.False(t, sawB, "the open B interval must not also appear as history")
	require.NotNil(t, row.AccountTotalCost)
	require.Equal(t, "2", row.AccountTotalCost.String())

	// Begin just before the channel’s Asia/Shanghai midnight and finish on the next business day.
	loc, err := time.LoadLocation(channel.Timezone)
	require.NoError(t, err)
	midnight := time.Date(2026, 3, 16, 0, 0, 0, 0, loc)
	started := midnight.Add(-time.Minute)
	stream := &service.UsageLog{
		UserID: user.ID, APIKeyID: key, AccountID: account.ID, RequestID: "l08-midnight-" + suffix,
		Model: "claude-sonnet", TotalCost: 4, ActualCost: 4, RateMultiplier: 1, AccountRateMultiplier: &rateB,
		PricingAt: &started, CreatedAt: midnight.Add(time.Minute),
	}
	_, err = usageRepo.Create(ctx, stream)
	require.NoError(t, err)
	stored, err := usageRepo.GetByID(ctx, stream.ID)
	require.NoError(t, err)
	require.NotNil(t, stored.PricingAt)
	require.True(t, stored.PricingAt.Equal(started))
	require.True(t, stored.CreatedAt.Equal(midnight.Add(time.Minute)))
	read := func() service.UpMonAdminBindingRow {
		t.Helper()
		snapshot, err := adapter.ChannelBindingStats(ctx, channel.ID, "UTC", day, midnight.Add(time.Hour))
		require.NoError(t, err)
		require.Len(t, snapshot.Rows, 1)
		return snapshot.Rows[0]
	}
	next := read()
	require.Nil(t, next.TodayLocalCost)
	require.Equal(t, "no_requests", next.TodayLocalNullReason)
	require.NotNil(t, next.SelectedLocalCost)
	require.Equal(t, "4.5", next.SelectedLocalCost.String())
	err = usageRepo.RecordTariffIssue(ctx, &service.OpsInsertErrorLogInput{
		RequestID: stream.RequestID, UserID: &user.ID, APIKeyID: &key, AccountID: &account.ID, ErrorPhase: "internal",
		ErrorType: "account_stats_unsettled", Severity: "P2", CreatedAt: stream.CreatedAt,
	})
	require.NoError(t, err)
	pending := read()
	require.Nil(t, pending.SelectedLocalCost)
	require.Nil(t, pending.TotalLocalCost)
	require.Nil(t, pending.AccountTotalCost)
	require.Equal(t, "no_requests", pending.TodayLocalNullReason)
	require.Equal(t, "account_stats_unsettled", pending.SelectedLocalNullReason)
	require.Equal(t, "account_stats_unsettled", pending.TotalLocalNullReason)
	require.Equal(t, "account_stats_unsettled", pending.AccountTotalNullReason)
	require.Equal(t, "account_stats_unsettled", pending.LocalNullReason)
	_, err = integrationDB.ExecContext(ctx, "UPDATE ops_error_logs SET resolved=true WHERE request_id=$1", stream.RequestID)
	require.NoError(t, err)
	require.Equal(t, "4.5", read().SelectedLocalCost.String())

	_, err = usageRepo.Create(ctx, &service.UsageLog{
		UserID: user.ID, APIKeyID: key, AccountID: account.ID, RequestID: "l08-free-" + suffix,
		Model: "claude-sonnet", RateMultiplier: 1, AccountRateMultiplier: &rateB,
		CreatedAt: midnight.Add(2 * time.Minute),
	})
	require.NoError(t, err)
	free := read()
	require.NotNil(t, free.TodayLocalCost)
	require.True(t, free.TodayLocalCost.IsZero())
	require.Empty(t, free.TodayLocalNullReason)
}

func TestUpMonBindingUpstreamDebitEstimates(t *testing.T) {
	ctx := context.Background()
	upmon := NewUpstreamMonitorRepository(integrationDB)
	adapter := NewUpMonAdminRepositoryAdapter(upmon, nil)
	client := testEntClient(t)
	suffix := fmt.Sprintf("binding-estimates-%d", time.Now().UnixNano())
	channel := upmonBindingTestChannel(t, upmon, suffix)
	group := upmonBindingTestGroup(t, upmon, channel.ID, "group", "1", true)
	loc, err := time.LoadLocation(channel.Timezone)
	require.NoError(t, err)
	now := time.Date(2026, 3, 16, 1, 0, 0, 0, loc)

	makeKey := func(name string) int64 {
		t.Helper()
		key, err := upmon.UpsertRemoteKey(ctx, UpmonRemoteKeyInput{ChannelID: channel.ID, SourceKey: name, Name: name})
		require.NoError(t, err)
		return key.ID
	}
	sharedKey, zeroKey := makeKey("shared"), makeKey("zero")
	for i, keyID := range []int64{sharedKey, sharedKey, zeroKey} {
		account := upmonBindingTestAccount(t, client, fmt.Sprintf("%s-%d", suffix, i), 1, nil)
		_, err := integrationDB.ExecContext(ctx, `
			INSERT INTO upmon_bindings (account_id, channel_id, group_id, remote_key_id, started_at)
			VALUES ($1,$2,$3,$4,$5)`, account.ID, channel.ID, group.ID, keyID, now.AddDate(0, 0, -2))
		require.NoError(t, err)
	}
	amount := func(value int64) *decimal.Decimal {
		d := decimal.NewFromInt(value)
		return &d
	}
	record := func(keyID int64, day, source string, latest, final *decimal.Decimal, reason string) {
		t.Helper()
		_, err := upmon.RecordDaily(ctx, UpmonDailyInput{
			ChannelID: channel.ID, RemoteKeyID: &keyID, BusinessDay: day, Timezone: channel.Timezone, Currency: "USD",
			LatestValue: latest, FinalValue: final, Source: source, NullReason: reason,
		})
		require.NoError(t, err)
	}
	record(sharedKey, "2026-03-12", "sub2api_closed_day_estimate", nil, nil, "upstream_unavailable")
	record(sharedKey, "2026-03-13", service.UpMonProbeHistoricalRate, nil, amount(4), "")
	record(sharedKey, "2026-03-15", "sub2api_closed_day_estimate", amount(8), amount(2), "")
	record(sharedKey, "2026-03-16", UpmonDailySourceRefreshNormalized, amount(3), nil, "")
	record(zeroKey, "2026-03-15", "sub2api_closed_day_estimate", amount(8), amount(0), "")
	record(zeroKey, "2026-03-16", upmonRefreshSource, amount(11), nil, "")

	stats, err := adapter.ChannelBindingStats(ctx, channel.ID, "UTC", "2026-03-15", now)
	require.NoError(t, err)
	require.Len(t, stats.Rows, 3)
	for _, row := range stats.Rows[:2] {
		require.Equal(t, sharedKey, *row.RemoteKeyID)
		require.Equal(t, 2, row.UpstreamSharedAccountCount)
		require.Equal(t, "3", row.UpstreamTodayDebit.String())
		require.False(t, row.UpstreamTodayEstimated)
		require.Equal(t, "2", row.UpstreamSelectedDebit.String())
		require.True(t, row.UpstreamSelectedEstimated)
		require.Equal(t, "9", row.UpstreamTotalDebit.String())
		require.True(t, row.UpstreamTotalEstimated)
		require.Equal(t, "2026-03-13", row.UpstreamCoverageFrom)
		require.Equal(t, "2026-03-16", row.UpstreamCoverageTo)
	}
	zeroRow := stats.Rows[2]
	require.Equal(t, zeroKey, *zeroRow.RemoteKeyID)
	require.Equal(t, "0", zeroRow.UpstreamSelectedDebit.String())
	require.False(t, zeroRow.UpstreamSelectedEstimated)
	require.Nil(t, zeroRow.UpstreamTodayDebit)
	require.Equal(t, service.UpMonMoneyScopeMismatch, zeroRow.UpstreamTodayNullReason)
	require.False(t, zeroRow.UpstreamTodayEstimated)
	require.Equal(t, "0", zeroRow.UpstreamTotalDebit.String())
	require.False(t, zeroRow.UpstreamTotalEstimated)

	summary := stats.UpstreamSummary
	require.Equal(t, 2, summary.KeyCount)
	require.Equal(t, 1, summary.SharedKeyCount)
	require.Equal(t, "3", summary.Today.String())
	require.False(t, summary.TodayEstimated)
	require.Equal(t, "2", summary.Selected.String())
	require.True(t, summary.SelectedEstimated)
	require.Equal(t, "9", summary.Total.String())
	require.True(t, summary.TotalEstimated)
	require.Equal(t, "2026-03-13", summary.CoverageStart.In(loc).Format(upmonDayLayout))
	require.Equal(t, "2026-03-17", summary.CoverageEnd.In(loc).Format(upmonDayLayout))
	body, err := json.Marshal(stats)
	require.NoError(t, err)
	for _, field := range []string{"selected_estimated", "total_estimated", "upstream_selected_estimated", "upstream_total_estimated"} {
		require.Contains(t, string(body), fmt.Sprintf(`%q:true`, field))
	}
	require.NotContains(t, string(body), `"today_estimated"`)
	require.NotContains(t, string(body), `"upstream_today_estimated"`)

	prior, err := adapter.ChannelBindingStats(ctx, channel.ID, "UTC", "2026-03-12", now.AddDate(0, 0, -1))
	require.NoError(t, err)
	require.Nil(t, prior.Rows[0].UpstreamSelectedDebit)
	require.Equal(t, "upstream_unavailable", prior.Rows[0].UpstreamSelectedNullReason)
	require.False(t, prior.Rows[0].UpstreamSelectedEstimated)
	require.Nil(t, prior.UpstreamSummary.Selected)
	require.False(t, prior.UpstreamSummary.SelectedEstimated)
	body, err = json.Marshal(prior)
	require.NoError(t, err)
	require.Contains(t, string(body), `"upstream_today_estimated":true`)
	require.Contains(t, string(body), `"today_estimated":true`)
	require.NotContains(t, string(body), `"upstream_selected_estimated"`)
	require.NotContains(t, string(body), `"selected_estimated"`)
}

func TestGC320M05MixedUnits(t *testing.T) {
	money := decimal.NewFromInt(7)
	days := map[string]service.UpMonAdminRemoteKeyDay{
		"2026-12-28": {Value: &money, Currency: "quota"},
		"2026-12-29": {Value: &money, Currency: "USD", Estimated: true},
	}
	value, reason, _, _, _, estimated := keyRangeSum(days)
	require.Nil(t, value)
	require.Equal(t, "currency_mismatch", reason)
	require.False(t, estimated)
	first, second := int64(7), int64(8)
	rows := []service.UpMonAdminBindingRow{
		{RemoteKeyID: &first, UpstreamTodayDebit: &money, UpstreamTodayCurrency: "quota", UpstreamTotalNullReason: reason},
		{RemoteKeyID: &second, UpstreamTodayDebit: &money, UpstreamTodayCurrency: "USD", UpstreamTodayEstimated: true,
			UpstreamSelectedDebit: &money, UpstreamSelectedCurrency: "USD", UpstreamTotalDebit: &money, UpstreamTotalCurrency: "USD", UpstreamTotalEstimated: true},
	}
	totals := buildUpStreamSummary(rows, "UTC", "", map[int64]int{first: 1, second: 1})
	require.Nil(t, totals.Today)
	require.Equal(t, "currency_mismatch", totals.TodayReason)
	require.False(t, totals.TodayEstimated)
	require.Nil(t, totals.Total)
	require.Equal(t, "currency_mismatch", totals.TotalReason)
	require.False(t, totals.TotalEstimated)
	require.Equal(t, "USD", totals.SelectedCurrency)
	require.Equal(t, "7", totals.Selected.String())
	require.False(t, totals.SelectedEstimated)
}
