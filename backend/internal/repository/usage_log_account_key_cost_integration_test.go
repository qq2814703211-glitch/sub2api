//go:build integration

package repository

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestAccountDailyKeyCostsAndManagementStats(t *testing.T) {
	ctx := context.Background()
	tx := testEntTx(t)
	client := tx.Client()
	repo := newUsageLogRepositoryWithSQL(client, tx)
	svc := service.NewAccountUsageService(nil, repo, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	today := timezone.Today()
	day := func(offset int) time.Time { return today.AddDate(0, 0, offset) }
	date := func(offset int) string { return day(offset).Format(time.DateOnly) }
	var channel, group, firstKey, secondKey int64
	unique := uuid.NewString()
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := tx.ExecContext(ctx, query, args...)
		require.NoError(t, err)
	}
	scanID := func(query string, out *int64, args ...any) {
		t.Helper()
		require.NoError(t, scanSingleRow(ctx, tx, query, args, out))
	}
	scanID(`INSERT INTO upmon_channels (stable_key, name, type, site_url, timezone)
		VALUES ($1, $1, 'sub2api', 'https://account-cost.example.test', 'UTC') RETURNING id`, &channel, unique)
	scanID(`INSERT INTO upmon_groups (channel_id, stable_key, name)
		VALUES ($1, 'name:cost', 'cost') RETURNING id`, &group, channel)
	scanID(`INSERT INTO upmon_remote_keys (channel_id, source_key, name, status)
		VALUES ($1, 'first', 'first', 'removed') RETURNING id`, &firstKey, channel)
	scanID(`INSERT INTO upmon_remote_keys (channel_id, source_key, name)
		VALUES ($1, 'second', 'second') RETURNING id`, &secondKey, channel)
	newAccount := func(name, accountType string) int64 {
		return mustCreateAccount(t, client, &service.Account{
			Name: name + unique, Platform: service.PlatformOpenAI, Type: accountType,
		}).ID
	}
	account := newAccount("main", service.AccountTypeAPIKey)
	shared := newAccount("shared", service.AccountTypeAPIKey)
	groupOnly := newAccount("group-only", service.AccountTypeAPIKey)
	oauth := newAccount("oauth", service.AccountTypeOAuth)
	bind := func(id int64, key any, from time.Time, to any) {
		exec(`INSERT INTO upmon_bindings (account_id, channel_id, group_id, remote_key_id, started_at, ended_at)
			VALUES ($1,$2,$3,$4,$5,$6)`, id, channel, group, key, from, to)
	}
	bind(account, firstKey, day(-6).Add(time.Hour), day(-6).Add(2*time.Hour))
	bind(account, nil, day(-5), day(-4).Add(time.Hour))
	bind(account, firstKey, day(-4).Add(time.Hour), day(-4).Add(2*time.Hour))
	bind(account, secondKey, day(-4).Add(2*time.Hour), day(-4).Add(3*time.Hour))
	bind(account, firstKey, day(-4).Add(3*time.Hour), day(-4).Add(4*time.Hour))
	bind(account, secondKey, day(-4).Add(4*time.Hour), nil)
	bind(shared, secondKey, day(-1), nil)
	bind(groupOnly, nil, day(-1), nil)
	bind(oauth, secondKey, day(-1), nil)

	record := func(key int64, offset int, source, currency, latest string, final any) {
		exec(`INSERT INTO upmon_daily (channel_id, scope, remote_key_id, business_day, timezone, currency,
			latest_value, final_value, source, completeness)
			VALUES ($1,'remote_key',$2,$3,'UTC',$4,$5,$6,$7,'partial')`, channel, key, date(offset), currency, latest, final, source)
	}
	record(firstKey, -6, service.UpMonProbeSource, "USD", "111", nil)
	record(firstKey, -5, service.UpMonProbeSource, "USD", "112", nil)
	record(firstKey, -4, service.UpMonProbeSource, "USD", "0.15", nil)
	record(secondKey, -4, UpmonDailySourceRefreshNormalized, "USD", "1.00", "0.35")
	record(secondKey, -3, service.UpMonProbeHistoricalRate, "USD", "1.25", nil)
	record(secondKey, -2, upmonRefreshSource, "USD", "113", nil)
	record(secondKey, -1, UpmonDailySourceRefreshNormalized, "USD", "2.25", nil)
	record(secondKey, 0, service.UpMonProbeSource, "USD", "114", "0")
	exec(`INSERT INTO upmon_daily (channel_id, scope, business_day, timezone, currency, latest_value, source)
		VALUES ($1, 'channel', $2, 'UTC', 'USD', 999, $3)`, channel, date(0), UpmonDailySourceRefreshNormalized)
	exec(`UPDATE usage_key_daily_state SET retained_from = $1 WHERE id = 1`, day(-5))

	user := mustCreateUser(t, client, &service.User{Email: unique + "@example.test"})
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID, Key: unique})
	for _, offset := range []int{-6, -5, -4, -3, -2, 0} {
		_, err := repo.Create(ctx, &service.UsageLog{
			RequestID: uuid.NewString(), AccountID: account, UserID: user.ID, APIKeyID: key.ID,
			Model: "test-model", InputTokens: 12, OutputTokens: 5, TotalCost: 8, ActualCost: 12,
			AccountStatsCost: new(3.0), AccountRateMultiplier: new(0.25),
			InboundEndpoint: new("/v1/chat/completions"), UpstreamEndpoint: new("/v1/responses"),
			CreatedAt: day(offset).Add(time.Second),
		})
		require.NoError(t, err)
	}
	// A request after site midnight belongs to that site day even when the
	// database session would group it with the previous day.
	exec(`SET LOCAL TIME ZONE 'America/Los_Angeles'`)

	ids := []int64{account, shared, groupOnly, oauth}
	costs, err := repo.GetAccountDailyKeyCostsBatch(ctx, ids, day(-6), day(1))
	require.NoError(t, err)
	require.Equal(t, map[string]usagestats.AccountDayKeyCost{
		date(-4): {Amount: 0.5},
		date(-3): {Amount: 1.25, Estimated: true},
		date(-1): {Amount: 2.25},
		date(0):  {Amount: 0},
	}, costs[account])
	require.Contains(t, costs[shared], date(0))
	require.NotContains(t, costs, groupOnly)
	require.NotContains(t, costs, oauth)

	stats, err := svc.GetTodayStats(ctx, account)
	require.NoError(t, err)
	require.Equal(t, &service.WindowStats{
		CostSource: usagestats.AccountCostSourceUpstreamKey, Requests: 1, Tokens: 17, StandardCost: 8, UserCost: 12,
	}, stats)
	batch, err := svc.GetTodayStatsBatch(ctx, append(ids, account, 0))
	require.NoError(t, err)
	require.Len(t, batch, len(ids))
	require.Equal(t, stats, batch[account])
	require.Equal(t, usagestats.AccountCostSourceUpstreamKey, batch[shared].CostSource)
	require.Equal(t, usagestats.AccountCostSourceRequestSnapshot, batch[groupOnly].CostSource)
	windows, err := repo.GetAccountWindowStatsBatch(ctx, ids, today)
	require.NoError(t, err)
	require.Equal(t, 0.75, windows[account].Cost)
	rawToday, err := repo.GetAccountTodayStats(ctx, account)
	require.NoError(t, err)
	require.Equal(t, 0.75, rawToday.Cost)

	history, err := svc.GetAccountUsageStats(ctx, account, day(-6), day(1))
	require.NoError(t, err)
	require.Len(t, history.History, 7)
	require.Equal(t, date(-1), history.History[5].Date)
	require.Equal(t, int64(0), history.History[5].Requests)
	require.Equal(t, usagestats.AccountCostSourceUpstreamKeyEstimated, history.History[3].CostSource)
	require.Equal(t, usagestats.AccountCostSourceRequestSnapshot, history.History[4].CostSource)
	require.Equal(t, 0.75, history.History[4].ActualCost)
	require.Equal(t, 6.25, history.Summary.TotalCost)
	require.Equal(t, 72.0, history.Summary.TotalUserCost)
	require.Equal(t, 48.0, history.Summary.TotalStandardCost)
	require.Equal(t, int64(6), history.Summary.TotalRequests)
	require.Equal(t, 6, history.Summary.ActualDaysUsed)
	require.Equal(t, 7, history.Summary.CostDaysUsed)
	require.Equal(t, 1.0, history.Summary.AvgDailyRequests)
	require.Equal(t, 12.0, history.Summary.AvgDailyUserCost)
	require.InDelta(t, 6.25/7, history.Summary.AvgDailyCost, 1e-9)
	require.Equal(t, usagestats.AccountCostSourceMixed, history.Summary.CostSource)
	require.True(t, history.Summary.CostEstimated)
	require.Zero(t, history.Summary.Today.Cost)
	require.Equal(t, usagestats.AccountCostSourceUpstreamKey, history.Summary.Today.CostSource)
	require.Equal(t, 2.25, history.Summary.HighestCostDay.Cost)
	require.Equal(t, usagestats.AccountCostSourceUpstreamKey, history.Summary.HighestCostDay.CostSource)
	require.Equal(t, date(-6), history.Summary.HighestRequestDay.Date)
	require.Len(t, history.Models, 1)
	require.Equal(t, 4.5, history.Models[0].AccountCost)
	require.Len(t, history.Endpoints, 1)
	require.Equal(t, 4.5, history.Endpoints[0].AccountCost)
	require.Len(t, history.UpstreamEndpoints, 1)
	require.Equal(t, 4.5, history.UpstreamEndpoints[0].AccountCost)

	partial, err := svc.GetAccountUsageStats(ctx, account, day(-4).Add(time.Second), day(1))
	require.NoError(t, err)
	require.Equal(t, usagestats.AccountCostSourceRequestSnapshot, partial.Summary.CostSource)
	require.Equal(t, 3.0, partial.Summary.TotalCost)

	exec(`UPDATE upmon_daily SET null_reason = 'missing' WHERE channel_id = $1 AND remote_key_id = $2 AND business_day = $3`, channel, secondKey, date(-4))
	missing, err := repo.GetAccountDailyKeyCostsBatch(ctx, ids, day(-4), day(-3))
	require.NoError(t, err)
	require.Empty(t, missing)

	for _, wrongTimezone := range []string{"Asia/Shanghai", "invalid/timezone"} {
		exec(`UPDATE upmon_channels SET timezone = $1 WHERE id = $2`, wrongTimezone, channel)
		exec(`UPDATE upmon_daily SET timezone = $1 WHERE channel_id = $2`, wrongTimezone, channel)
		mismatched, err := repo.GetAccountDailyKeyCostsBatch(ctx, ids, today, day(1))
		require.NoError(t, err)
		require.Empty(t, mismatched)
	}
}

func TestAccountDailyKeyDebitValidation(t *testing.T) {
	for _, tt := range []struct {
		name, channelType, currency, source, amount string
		valid, estimated                            bool
	}{
		{"historical ratio", "sub2api", "USD", service.UpMonProbeHistoricalRate, "3.2", true, true},
		{"historical zero", "sub2api", "USD", service.UpMonProbeHistoricalRate, "0", true, false},
		{"NewAPI normalized refresh", "newapi", "usd", upmonRefreshSource, "3.1", true, false},
		{"old wallet units", "sub2api", "USD", upmonRefreshSource, "3.1", false, false},
		{"unverified", "sub2api", "USD", UpmonDailySourceRefreshUnverified, "3.1", false, false},
		{"raw quota", "newapi", "quota", upmonRefreshSource, "80", false, false},
		{"unknown source", "newapi", "USD", "", "5", false, false},
		{"non-finite", "sub2api", "USD", service.UpMonProbeSource, "NaN", false, false},
		{"negative", "sub2api", "USD", service.UpMonProbeSource, "-1", false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, estimated, valid := accountDailyKeyDebit(1, tt.channelType, tt.currency, tt.source, tt.amount)
			require.Equal(t, tt.valid, valid)
			require.Equal(t, tt.estimated, estimated)
		})
	}
}
