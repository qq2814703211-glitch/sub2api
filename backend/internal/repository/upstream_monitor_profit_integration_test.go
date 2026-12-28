//go:build integration

package repository

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

func TestUpmonReadDailyProfit(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	upmon := NewUpstreamMonitorRepository(integrationDB)
	adapter := NewUpMonAdminRepositoryAdapter(upmon, nil)
	loc, err := time.LoadLocation("Asia/Shanghai")
	require.NoError(t, err)
	start := time.Date(2026, time.April, 23, 0, 0, 0, 0, loc)
	end := start.AddDate(0, 0, 1)
	at := func(hour int) time.Time { return start.Add(time.Duration(hour) * time.Hour) }
	suffix := fmt.Sprintf("profit-%d", time.Now().UnixNano())

	channel := upmonBindingTestChannel(t, upmon, suffix)
	disabled := upmonBindingTestChannel(t, upmon, suffix+"-disabled")
	_, err = integrationDB.ExecContext(ctx, "UPDATE upmon_channels SET monitor_enabled=FALSE WHERE id=$1", disabled.ID)
	require.NoError(t, err)
	groupA := upmonBindingTestGroup(t, upmon, channel.ID, "a", "0.25", true)
	groupB := upmonBindingTestGroup(t, upmon, channel.ID, "b", "0.75", true)
	groupC := upmonBindingTestGroup(t, upmon, disabled.ID, "c", "1", true)
	remoteKey, err := upmon.UpsertRemoteKey(ctx, UpmonRemoteKeyInput{
		ChannelID: channel.ID, SourceKey: "remote:500000", RemoteKeyID: "500000", Name: "daily-profit-key",
	})
	require.NoError(t, err)

	account := upmonBindingTestAccount(t, client, suffix+"-main", 1, nil)
	oldAccount := upmonBindingTestAccount(t, client, suffix+"-old", 1, nil)
	futureAccount := upmonBindingTestAccount(t, client, suffix+"-future", 1, nil)
	unbound := upmonBindingTestAccount(t, client, suffix+"-unbound", 1, nil)
	quiet := upmonBindingTestAccount(t, client, suffix+"-quiet", 1, nil)
	bind := func(accountID int64, group *UpmonGroup, keyID *int64, started time.Time, ended *time.Time) int64 {
		t.Helper()
		var id int64
		require.NoError(t, integrationDB.QueryRowContext(ctx, `
			INSERT INTO upmon_bindings (account_id, channel_id, group_id, remote_key_id, started_at, ended_at)
			VALUES ($1,$2,$3,$4,$5,$6) RETURNING id
		`, accountID, group.ChannelID, group.ID, keyID, started, ended).Scan(&id))
		return id
	}
	oldEnd, overlapEnd, priorEnd, emptyEnd := at(6), at(13), at(-1), at(16)
	emptyFirstAt := at(1).Add(30 * time.Minute)
	emptyFirst := bind(account.ID, groupB, nil, emptyFirstAt, &emptyFirstAt)
	first := bind(account.ID, groupA, &remoteKey.ID, at(2), &oldEnd)
	current := bind(account.ID, groupB, nil, at(8), nil)
	overlap := bind(account.ID, groupA, &remoteKey.ID, at(11), &overlapEnd)
	empty := bind(account.ID, groupA, &remoteKey.ID, emptyEnd, &emptyEnd)
	priorDay := bind(oldAccount.ID, groupC, nil, at(-4), &priorEnd)
	matchingActive := bind(oldAccount.ID, groupC, nil, at(25), nil)
	future := bind(futureAccount.ID, groupC, nil, at(25), nil)
	unrelatedActive := bind(quiet.ID, groupC, nil, at(25), nil)
	emptyOnly := bind(unbound.ID, groupC, nil, emptyEnd, &emptyEnd)

	user := mustCreateUser(t, client, &service.User{Email: suffix + "@test.local"})
	salesGroup := mustCreateGroup(t, client, &service.Group{Name: suffix})
	t.Cleanup(func() {
		_, err := integrationDB.ExecContext(ctx, "DELETE FROM users WHERE id=$1", user.ID)
		require.NoError(t, err)
		_, err = integrationDB.ExecContext(ctx, "DELETE FROM groups WHERE id=$1", salesGroup.ID)
		require.NoError(t, err)
	})
	key := mustCreateAPIKey(t, user.ID, salesGroup.ID)
	logUsage := func(accountID int64, actualCost string, created time.Time, priced *time.Time) {
		t.Helper()
		_, err := integrationDB.ExecContext(ctx, `
			INSERT INTO usage_logs (user_id, api_key_id, account_id, request_id, model,
			                        actual_cost, total_cost, account_stats_cost, account_rate_multiplier, created_at, pricing_at)
			VALUES ($1,$2,$3,$4,'daily-profit-model',$5,999,700,0.5,$6,$7)
		`, user.ID, key, accountID, suffix+"-"+actualCost, actualCost, created, priced)
		require.NoError(t, err)
	}
	pricedEarly, pricedPriorDay := at(4), at(-2)
	logUsage(account.ID, "1.01", at(1), nil)                // Before the first known binding.
	logUsage(account.ID, "2.02", at(2), nil)                // Start is inclusive.
	logUsage(account.ID, "3.03", at(10), &pricedEarly)      // Stream priced under the old binding.
	logUsage(account.ID, "4.04", oldEnd, nil)               // End is exclusive and a gap follows.
	logUsage(account.ID, "5.05", at(8), nil)                // New binding starts.
	logUsage(unbound.ID, "6.06", at(12), nil)               // Only a zero-length binding is known.
	logUsage(oldAccount.ID, "7.07", start, &pricedPriorDay) // Day start and binding from previous day.
	logUsage(account.ID, "8.08", end, nil)                  // End of day is exclusive.
	logUsage(account.ID, "9.09", at(-1), nil)               // Created before the day.
	logUsage(account.ID, "10.10", overlapEnd, nil)          // Overlap ended, the older binding is still open.
	logUsage(account.ID, "11.11", at(12), nil)              // Resolve overlapping legacy rows once.
	logUsage(futureAccount.ID, "12.12", at(12), nil)        // Earliest binding to infer starts tomorrow.
	logUsage(oldAccount.ID, "13.13", at(12), nil)           // Usage after the last unbind is unassigned.
	logUsage(account.ID, "0.0000000001", emptyEnd, nil)     // Zero-length binding cannot win attribution.

	day := start.Format(upmonDayLayout)
	latest := decimal.RequireFromString("8.25")
	final := decimal.RequireFromString("4.25")
	keyDebit := decimal.RequireFromString("2.5")
	for _, row := range []UpmonDailyInput{
		{ChannelID: channel.ID, BusinessDay: day, Timezone: loc.String(), Currency: "USD", LatestValue: &latest, FinalValue: &final, Completeness: "complete", Source: "upstream_ops_snapshots"},
		{ChannelID: channel.ID, RemoteKeyID: &remoteKey.ID, BusinessDay: day, Timezone: loc.String(), Currency: "USD", LatestValue: &keyDebit, Completeness: "partial", Source: "upstream_refresh"},
		{ChannelID: channel.ID, BusinessDay: day, Timezone: "UTC", Currency: "USD", LatestValue: &latest, Completeness: "complete"},
		{ChannelID: channel.ID, BusinessDay: end.Format(upmonDayLayout), Timezone: loc.String(), Currency: "USD", LatestValue: &latest, Completeness: "complete"},
		{ChannelID: disabled.ID, BusinessDay: day, Timezone: loc.String(), CumulativeValue: &latest, Completeness: "unknown"},
	} {
		_, err := upmon.RecordDaily(ctx, row)
		require.NoError(t, err)
	}

	var previousRetention time.Time
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT retained_from FROM usage_key_daily_state WHERE id=1").Scan(&previousRetention))
	setRetention := func(watermark time.Time) {
		t.Helper()
		_, err := integrationDB.ExecContext(ctx, "UPDATE usage_key_daily_state SET retained_from=$1 WHERE id=1", watermark)
		require.NoError(t, err)
	}
	t.Cleanup(func() { setRetention(previousRetention) })
	setRetention(start)
	data, err := adapter.ReadDailyProfit(ctx, start, end)
	require.NoError(t, err)
	require.False(t, data.HistoryUnavailable)
	require.Contains(t, data.Channels, service.UpMonProfitChannel{ID: channel.ID, Kind: "sub2api"})
	require.Contains(t, data.Channels, service.UpMonProfitChannel{ID: disabled.ID, Kind: "sub2api"})
	for _, group := range []*UpmonGroup{groupA, groupB, groupC} {
		require.Contains(t, data.Groups, service.UpMonProfitGroup{ID: group.ID, ChannelID: group.ChannelID})
	}
	require.Contains(t, data.Bindings, service.UpMonProfitBinding{ID: first, AccountID: account.ID, ChannelID: channel.ID, GroupID: groupA.ID, KeyID: remoteKey.ID})
	require.Contains(t, data.Bindings, service.UpMonProfitBinding{ID: current, AccountID: account.ID, ChannelID: channel.ID, GroupID: groupB.ID, Active: true})
	require.Contains(t, data.Bindings, service.UpMonProfitBinding{ID: priorDay, AccountID: oldAccount.ID, ChannelID: disabled.ID, GroupID: groupC.ID})
	require.Contains(t, data.Bindings, service.UpMonProfitBinding{ID: matchingActive, AccountID: oldAccount.ID, ChannelID: disabled.ID, GroupID: groupC.ID, Active: true})
	require.Contains(t, data.Bindings, service.UpMonProfitBinding{ID: future, AccountID: futureAccount.ID, ChannelID: disabled.ID, GroupID: groupC.ID, Active: true})
	for _, binding := range data.Bindings {
		require.NotEqual(t, empty, binding.ID)
		require.NotEqual(t, emptyFirst, binding.ID)
		require.NotEqual(t, emptyOnly, binding.ID)
		require.NotEqual(t, unrelatedActive, binding.ID)
	}

	type spendKey struct {
		bindingID int64
		inferred  bool
	}
	spends := map[spendKey]string{}
	total := decimal.Zero
	for _, spend := range data.Spends {
		key := spendKey{spend.BindingID, spend.Inferred}
		require.NotContains(t, spends, key)
		spends[key] = spend.Amount.String()
		total = total.Add(spend.Amount)
	}
	require.Equal(t, "1.01", spends[spendKey{first, true}])
	require.Equal(t, "5.05", spends[spendKey{first, false}])
	require.Equal(t, "15.1500000001", spends[spendKey{current, false}])
	require.Equal(t, "11.11", spends[spendKey{overlap, false}])
	require.Equal(t, "7.07", spends[spendKey{priorDay, false}])
	require.Equal(t, "12.12", spends[spendKey{future, true}])
	var siteDebit decimal.Decimal
	require.NoError(t, integrationDB.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(actual_cost), 0) FROM usage_logs WHERE created_at >= $1 AND created_at < $2
	`, start, end).Scan(&siteDebit))
	require.True(t, siteDebit.Equal(total), "site actual_cost=%s, grouped actual_cost=%s", siteDebit, total)
	require.Equal(t, "23.23", spends[spendKey{0, false}])

	var costs []service.UpMonProfitCost
	for _, cost := range data.Costs {
		if cost.ChannelID == channel.ID || cost.ChannelID == disabled.ID {
			costs = append(costs, cost)
		}
	}
	require.Len(t, costs, 2)
	require.Equal(t, service.UpMonProfitCost{ChannelID: channel.ID, Amount: final, Currency: "USD", Source: "upstream_ops_snapshots"}, costs[0])
	require.Equal(t, service.UpMonProfitCost{ChannelID: channel.ID, KeyID: remoteKey.ID, Amount: keyDebit, Currency: "USD", Source: "upstream_refresh", Partial: true}, costs[1])

	tomorrow := end.Format(upmonDayLayout)
	rangeEnd := end.AddDate(0, 0, 1)
	rangeData, err := adapter.ReadDailyProfitRange(ctx, start, rangeEnd)
	require.NoError(t, err)
	require.Len(t, rangeData, 2)
	require.Equal(t, data, rangeData[day])
	nextData, err := adapter.ReadDailyProfit(ctx, end, rangeEnd)
	require.NoError(t, err)
	require.Equal(t, nextData, rangeData[tomorrow])
	require.Contains(t, rangeData[tomorrow].Spends, service.UpMonProfitSpend{BindingID: current, Amount: decimal.RequireFromString("8.0800000000")})

	setRetention(at(1))
	data, err = adapter.ReadDailyProfit(ctx, start, end)
	require.NoError(t, err)
	require.True(t, data.HistoryUnavailable, "a partially retained day must be marked unavailable")
	require.NotEmpty(t, data.Spends)

	var firstLog time.Time
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT created_at FROM usage_logs ORDER BY created_at LIMIT 1`).Scan(&firstLog))
	firstYear, firstMonth, firstDay := firstLog.In(loc).Date()
	firstDayStart := time.Date(firstYear, firstMonth, firstDay, 0, 0, 0, 0, loc)
	prehistory := firstDayStart.AddDate(0, 0, -1)
	setRetention(prehistory)
	data, err = adapter.ReadDailyProfit(ctx, prehistory, firstDayStart)
	require.NoError(t, err)
	require.True(t, data.HistoryUnavailable, "a day older than every raw log must be marked unavailable")
	require.Empty(t, data.Spends)

	t.Run("historical changes invalidate cached spends while bills remain live", func(t *testing.T) {
		var previousClosed, previousZone string
		var previousEnabled bool
		err := integrationDB.QueryRowContext(ctx, "SELECT closed_before::text, timezone_name, enabled FROM usage_key_daily_state WHERE id=1").Scan(&previousClosed, &previousZone, &previousEnabled)
		require.NoError(t, err)
		t.Cleanup(func() {
			_, err := integrationDB.ExecContext(ctx, "UPDATE usage_key_daily_state SET closed_before=$1::date, timezone_name=$2, enabled=$3 WHERE id=1", previousClosed, previousZone, previousEnabled)
			require.NoError(t, err)
		})
		setRetention(start)
		closeDay := func() {
			t.Helper()
			_, err := integrationDB.ExecContext(ctx, "UPDATE usage_key_daily_state SET closed_before=$1::date, timezone_name=$2, enabled=true WHERE id=1", tomorrow, loc.String())
			require.NoError(t, err)
		}
		read := func() *service.UpMonDailyProfitData {
			t.Helper()
			rangeData, err := adapter.ReadDailyProfitRange(ctx, start, rangeEnd)
			require.NoError(t, err)
			return rangeData[day]
		}
		amount := func(data *service.UpMonDailyProfitData, bindingID int64) string {
			t.Helper()
			for _, row := range data.Spends {
				if row.BindingID == bindingID && !row.Inferred {
					return row.Amount.String()
				}
			}
			t.Fatalf("binding %d has no spend", bindingID)
			return ""
		}
		closeDay()
		cacheDay := upmonProfitDay{label: day, start: start.UTC(), end: end.UTC()}
		// The at(-1) log predates the cutoff. A single update may span it
		// and the closed day without advancing the rollup epoch.
		require.Equal(t, "5.05", amount(read(), first))
		require.NotContains(t, adapter.profitSpends.days, cacheDay)
		setRetention(prehistory)
		warm := read()
		entry, ok := adapter.profitSpends.days[cacheDay]
		require.True(t, ok, "published day should be cached")
		require.Equal(t, "5.05", amount(warm, first))

		// The async closing path can change only the upstream daily data.
		_, err = integrationDB.ExecContext(ctx, `UPDATE upmon_daily SET final_value=55.5 WHERE business_day=$1::date AND timezone=$2 AND channel_id=$3 AND scope='channel'`, day, loc.String(), channel.ID)
		require.NoError(t, err)
		corrected := read()
		require.Contains(t, corrected.Costs, service.UpMonProfitCost{ChannelID: channel.ID, Amount: decimal.RequireFromString("55.5"), Currency: "USD", Source: "upstream_ops_snapshots"})
		require.Equal(t, entry.expires, adapter.profitSpends.days[cacheDay].expires, "upstream corrections should not force a usage scan")

		// Pricing attribution changes even when the request's business day stays the same.
		_, err = integrationDB.ExecContext(ctx, `UPDATE upmon_bindings SET ended_at=$1 WHERE id=$2`, at(3), first)
		require.NoError(t, err)
		require.Equal(t, "2.02", amount(read(), first))

		// A late historical insert rolls the usage watermark back through the real trigger.
		logUsage(account.ID, "7.77", at(2).Add(30*time.Minute), nil)
		require.Equal(t, "9.79", amount(read(), first))
		var closed string
		require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT closed_before::text FROM usage_key_daily_state WHERE id=1").Scan(&closed))
		require.Equal(t, day, closed)
	})
}

func TestUpmonReadDailyProfitChannelTimezones(t *testing.T) {
	ctx := context.Background()
	upmon := NewUpstreamMonitorRepository(integrationDB)
	adapter := NewUpMonAdminRepositoryAdapter(upmon, nil)
	suffix := fmt.Sprintf("profit-zones-%d", time.Now().UnixNano())
	day := "2026-03-08"
	amount := decimal.RequireFromString("1.2")
	oldAmount := decimal.NewFromInt(9)

	channelWithZone := func(name, zone string) *UpmonChannel {
		t.Helper()
		channel := upmonBindingTestChannel(t, upmon, suffix+name)
		_, err := integrationDB.ExecContext(ctx, `UPDATE upmon_channels SET timezone=$2 WHERE id=$1`, channel.ID, zone)
		require.NoError(t, err)
		return channel
	}
	storeCost := func(channel *UpmonChannel, keyID *int64, zone string, value decimal.Decimal) {
		t.Helper()
		_, err := upmon.RecordDaily(ctx, UpmonDailyInput{
			ChannelID: channel.ID, RemoteKeyID: keyID, BusinessDay: day,
			Timezone: zone, Currency: "USD", FinalValue: &value, Completeness: "complete",
		})
		require.NoError(t, err)
	}
	checkRead := func(zone string, check func(*service.UpMonDailyProfitData)) {
		t.Helper()
		start, end, _, err := service.SharedUpMonDayRange(zone, day, day)
		require.NoError(t, err)
		data, err := adapter.ReadDailyProfit(ctx, start, end)
		require.NoError(t, err)
		check(data)
	}
	costsFor := func(data *service.UpMonDailyProfitData, channel *UpmonChannel) []service.UpMonProfitCost {
		var costs []service.UpMonProfitCost
		for _, cost := range data.Costs {
			if cost.ChannelID == channel.ID {
				costs = append(costs, cost)
			}
		}
		return costs
	}

	alias := channelWithZone("-alias", "Asia/Chongqing")
	utc := channelWithZone("-utc", "UTC")
	empty := channelWithZone("-empty", "")
	invalid := channelWithZone("-invalid", "Invalid/Zone")
	currentFallback := channelWithZone("-current-fallback", "Invalid/Zone")
	ny := channelWithZone("-dst", "America/New_York")
	key, err := upmon.UpsertRemoteKey(ctx, UpmonRemoteKeyInput{ChannelID: invalid.ID, SourceKey: "test-zone", Name: "test-zone"})
	require.NoError(t, err)

	storeCost(alias, nil, "Asia/Chongqing", amount)
	storeCost(alias, nil, "Asia/Shanghai", oldAmount)
	storeCost(utc, nil, "Asia/Shanghai", oldAmount)
	storeCost(empty, nil, "UTC", amount)
	storeCost(invalid, nil, "Invalid/Zone", amount)
	storeCost(invalid, nil, "UTC", oldAmount)
	storeCost(invalid, &key.ID, "UTC", amount)
	storeCost(currentFallback, nil, "UTC", amount)
	storeCost(ny, nil, "America/New_York", amount)

	checkRead("Asia/Shanghai", func(data *service.UpMonDailyProfitData) {
		require.False(t, data.MismatchedChannels[alias.ID])
		require.Equal(t, []service.UpMonProfitCost{{ChannelID: alias.ID, Amount: amount, Currency: "USD"}}, costsFor(data, alias))
		require.True(t, data.MismatchedChannels[utc.ID])
		require.Empty(t, costsFor(data, utc))
		require.True(t, data.MismatchedChannels[empty.ID])
		require.True(t, data.MismatchedChannels[invalid.ID])
		require.True(t, data.MismatchedChannels[currentFallback.ID])
	})
	checkRead("UTC", func(data *service.UpMonDailyProfitData) {
		require.False(t, data.MismatchedChannels[empty.ID])
		require.Equal(t, []service.UpMonProfitCost{{ChannelID: empty.ID, Amount: amount, Currency: "USD"}}, costsFor(data, empty))
		require.False(t, data.MismatchedChannels[invalid.ID])
		require.Equal(t, []service.UpMonProfitCost{
			{ChannelID: invalid.ID, Amount: amount, Currency: "USD"},
			{ChannelID: invalid.ID, KeyID: key.ID, Amount: amount, Currency: "USD"},
		}, costsFor(data, invalid))
		require.False(t, data.MismatchedChannels[currentFallback.ID])
		require.Equal(t, []service.UpMonProfitCost{{ChannelID: currentFallback.ID, Amount: amount, Currency: "USD"}}, costsFor(data, currentFallback))
	})
	checkRead("America/Bogota", func(data *service.UpMonDailyProfitData) {
		require.True(t, data.MismatchedChannels[ny.ID], "both instants must match, even when the day starts at the same UTC offset")
		require.Empty(t, costsFor(data, ny))
	})

	t.Run("midnight DST transition does not shift the next date", func(t *testing.T) {
		loc, err := time.LoadLocation("America/Santiago")
		require.NoError(t, err)
		start := time.Date(2026, time.September, 5, 0, 0, 0, 0, loc)
		transition := service.UpMonBusinessDayStart(time.Date(2026, time.September, 6, 0, 0, 0, 0, time.UTC), loc).In(loc)
		require.Equal(t, 1, transition.Hour())
		next := time.Date(2026, time.September, 7, 0, 0, 0, 0, loc)
		end := time.Date(2026, time.September, 8, 0, 0, 0, 0, loc)
		got, err := adapter.ReadDailyProfitRange(ctx, start, end)
		require.NoError(t, err)
		require.Len(t, got, 3)
		bounds := []time.Time{start, transition, next, end}
		for i, begin := range bounds[:len(bounds)-1] {
			want, err := adapter.ReadDailyProfit(ctx, begin, bounds[i+1])
			require.NoError(t, err)
			require.Equal(t, want, got[begin.Format(time.DateOnly)])
		}
	})
}
