//go:build integration

package repository

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

func TestUpMonBindingCostCacheBypassesTransaction(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	upmon := NewUpstreamMonitorRepository(integrationDB)
	adapter := NewUpMonAdminRepositoryAdapter(upmon, NewUpMonAccountCostSource(nil, integrationDB, nil))
	name := fmt.Sprintf("binding-cost-transaction-%d", time.Now().UnixNano())
	channel := upmonBindingTestChannel(t, upmon, name)
	group := upmonBindingTestGroup(t, upmon, channel.ID, name, "1", true)
	account := upmonBindingTestAccount(t, client, name, 1, nil)
	user := mustCreateUser(t, client, &service.User{Email: name + "@test.local"})
	usageGroup := mustCreateGroup(t, client, &service.Group{Name: name})
	key := mustCreateAPIKey(t, user.ID, usageGroup.ID)
	loc := mustLoadUpmonLocation(channel.Timezone)
	now := time.Date(2026, 4, 5, 12, 0, 0, 0, loc)
	startedAt := now.AddDate(0, 0, -2)
	_, err := integrationDB.ExecContext(ctx, `INSERT INTO upmon_bindings (account_id, channel_id, group_id, started_at) VALUES ($1,$2,$3,$4)`,
		account.ID, channel.ID, group.ID, startedAt)
	require.NoError(t, err)

	usage := newUsageLogRepositoryWithSQL(client, integrationDB)
	log := &service.UsageLog{
		UserID: user.ID, APIKeyID: key, AccountID: account.ID, RequestID: name, Model: "model",
		TotalCost: 2, ActualCost: 2, RateMultiplier: 1, CreatedAt: now.AddDate(0, 0, -1),
	}
	_, err = usage.Create(ctx, log)
	require.NoError(t, err)
	read := func(ctx context.Context, day string) service.UpMonAdminBindingRow {
		t.Helper()
		stats, err := adapter.ChannelBindingStats(ctx, channel.ID, "UTC", day, now)
		require.NoError(t, err)
		require.Len(t, stats.Rows, 1)
		return stats.Rows[0]
	}
	original := read(ctx, "2026-04-04")
	require.Equal(t, "2", original.TotalLocalCost.String())
	require.Equal(t, "2", original.SelectedLocalCost.String())

	tx := testEntTx(t)
	txCtx := dbent.NewTxContext(ctx, tx)
	_, err = tx.Client().ExecContext(ctx, `UPDATE usage_logs SET total_cost=7 WHERE id=$1`, log.ID)
	require.NoError(t, err)
	_, err = tx.Client().ExecContext(ctx, `UPDATE accounts SET name='binding-cost-transaction' WHERE id=$1`, account.ID)
	require.NoError(t, err)
	changed := read(txCtx, "2026-04-04")
	require.Equal(t, "7", changed.TotalLocalCost.String())
	require.Equal(t, "7", changed.SelectedLocalCost.String())
	require.Equal(t, "binding-cost-transaction", changed.AccountName)
	require.NoError(t, tx.Rollback())

	outside := read(ctx, "2026-04-03")
	require.Equal(t, "2", outside.TotalLocalCost.String())
	require.Nil(t, outside.SelectedLocalCost)
	require.Equal(t, upmonLocalCostNoRequests, outside.SelectedLocalNullReason)
	require.Equal(t, name, outside.AccountName)
}

func TestUpMonBindingCostsKeepSettlementSnapshot(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	client := testEntClient(t)
	upmon := NewUpstreamMonitorRepository(integrationDB)
	adapter := NewUpMonAdminRepositoryAdapter(upmon, NewUpMonAccountCostSource(client, integrationDB, nil))
	name := fmt.Sprintf("binding-cost-settlement-%d", time.Now().UnixNano())
	channel := upmonBindingTestChannel(t, upmon, name)
	group := upmonBindingTestGroup(t, upmon, channel.ID, name, "1", true)
	account := upmonBindingTestAccount(t, client, name, 1, nil)
	user := mustCreateUser(t, client, &service.User{Email: name + "@test.local"})
	usageGroup := mustCreateGroup(t, client, &service.Group{Name: name})
	key := mustCreateAPIKey(t, user.ID, usageGroup.ID)
	loc := mustLoadUpmonLocation(channel.Timezone)
	now := time.Date(2026, 4, 5, 12, 0, 0, 0, loc)
	dayStart := time.Date(2026, 4, 5, 0, 0, 0, 0, loc)
	pricingAt := dayStart.Add(-time.Minute)
	_, err := integrationDB.ExecContext(ctx, `INSERT INTO upmon_bindings (account_id, channel_id, group_id, started_at) VALUES ($1,$2,$3,$4)`,
		account.ID, channel.ID, group.ID, dayStart.AddDate(0, 0, -2))
	require.NoError(t, err)

	// Create a closed portion and a late-arriving request priced in the same window.
	usage := newUsageLogRepositoryWithSQL(client, integrationDB)
	create := func(suffix string, createdAt time.Time, amount float64) *service.UsageLog {
		t.Helper()
		log := &service.UsageLog{UserID: user.ID, APIKeyID: key, AccountID: account.ID, RequestID: name + suffix,
			Model: "model", TotalCost: amount, ActualCost: amount, RateMultiplier: 1, PricingAt: &pricingAt, CreatedAt: createdAt}
		_, err := usage.Create(ctx, log)
		require.NoError(t, err)
		return log
	}
	create("-closed", pricingAt, 1)
	late := create("-late", dayStart.Add(time.Minute), 2)
	var previousDay, previousTimezone string
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT closed_before::text, timezone_name FROM usage_key_daily_state WHERE id=1").Scan(&previousDay, &previousTimezone))
	_, err = integrationDB.ExecContext(ctx, `UPDATE usage_key_daily_state SET closed_before='2026-04-05', timezone_name=$1 WHERE id=1`, channel.Timezone)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = integrationDB.ExecContext(context.Background(), `UPDATE usage_key_daily_state SET closed_before=$1::date, timezone_name=$2 WHERE id=1`, previousDay, previousTimezone)
	})
	require.NoError(t, usage.RecordTariffIssue(ctx, &service.OpsInsertErrorLogInput{
		RequestID: late.RequestID, UserID: &user.ID, APIKeyID: &key, AccountID: &account.ID,
		ErrorPhase: "internal", ErrorType: "account_stats_unsettled", Severity: "P2", CreatedAt: late.CreatedAt,
	}))
	t.Cleanup(func() {
		_, _ = integrationDB.ExecContext(context.Background(), "DELETE FROM ops_error_logs WHERE request_id=$1", late.RequestID)
	})
	read := func(day string) (*service.UpMonAdminBindingStats, error) {
		return adapter.ChannelBindingStats(ctx, channel.ID, "UTC", day, now)
	}
	warm, err := read("2026-04-04")
	require.NoError(t, err)
	require.Len(t, warm.Rows, 1)
	require.Equal(t, upmonLocalCostUnsettled, warm.Rows[0].TotalLocalNullReason)
	cacheKey := upmonBindingCostCacheKey{channelID: channel.ID}
	entry := adapter.bindingCostCache.entries[cacheKey]
	require.Len(t, entry.amounts, 1)
	require.Equal(t, "1", entry.amounts[0].bound.String())

	writer, err := integrationDB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = writer.Rollback() }()
	// Block the incident SELECT after the reader opens its snapshot and starts reading costs.
	_, err = writer.ExecContext(ctx, "LOCK TABLE ops_error_logs IN ACCESS EXCLUSIVE MODE")
	require.NoError(t, err)
	var writerPID int
	require.NoError(t, writer.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&writerPID))
	result := make(chan struct {
		stats *service.UpMonAdminBindingStats
		err   error
	}, 1)
	go func() {
		stats, err := read("2026-04-03")
		result <- struct {
			stats *service.UpMonAdminBindingStats
			err   error
		}{stats, err}
	}()
	require.Eventually(t, func() bool {
		var blocked bool
		err := integrationDB.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_stat_activity WHERE wait_event_type='Lock'
			AND $1=ANY(pg_blocking_pids(pid)) AND query LIKE '%JOIN usage_logs u ON u.request_id%')`, writerPID).Scan(&blocked)
		return err == nil && blocked
	}, 5*time.Second, 10*time.Millisecond, "cost read must be waiting for the settlement write")
	_, err = writer.ExecContext(ctx, "UPDATE usage_logs SET account_stats_cost=7 WHERE id=$1", late.ID)
	require.NoError(t, err)
	_, err = writer.ExecContext(ctx, "UPDATE ops_error_logs SET resolved=true WHERE request_id=$1", late.RequestID)
	require.NoError(t, err)
	require.NoError(t, writer.Commit())

	old := <-result
	require.NoError(t, old.err)
	require.Nil(t, old.stats.Rows[0].TotalLocalCost)
	require.Equal(t, upmonLocalCostUnsettled, old.stats.Rows[0].TotalLocalNullReason)
	settled, err := read("2026-04-04")
	require.NoError(t, err)
	require.Equal(t, "8", settled.Rows[0].TotalLocalCost.String())
	require.Equal(t, "8", settled.Rows[0].SelectedLocalCost.String())
	require.Equal(t, entry.loadedAt, adapter.bindingCostCache.entries[cacheKey].loadedAt, "day changes and late writes reuse the closed amount")
}

func TestUpMonBindingCostOmitsAccountHistory(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	upmon := NewUpstreamMonitorRepository(integrationDB)
	adapter := NewUpMonAdminRepositoryAdapter(upmon, NewUpMonAccountCostSource(client, integrationDB, nil))
	name := fmt.Sprintf("binding-cost-scope-%d", time.Now().UnixNano())
	channel := upmonBindingTestChannel(t, upmon, name)
	group := upmonBindingTestGroup(t, upmon, channel.ID, name, "1", true)
	account := upmonBindingTestAccount(t, client, name, 1, nil)
	user := mustCreateUser(t, client, &service.User{Email: name + "@test.local"})
	usageGroup := mustCreateGroup(t, client, &service.Group{Name: name})
	key := mustCreateAPIKey(t, user.ID, usageGroup.ID)
	loc := mustLoadUpmonLocation(channel.Timezone)
	today := time.Date(2026, 4, 5, 0, 0, 0, 0, loc)
	now := today.Add(12 * time.Hour)
	startedAt := today.Add(-12 * time.Hour)
	closedAt := startedAt.Add(-2 * time.Hour)
	_, err := integrationDB.ExecContext(ctx, `
		INSERT INTO upmon_bindings (account_id, channel_id, group_id, started_at, ended_at)
		VALUES ($1, $2, $3, $4, $5), ($1, $2, $3, $6, NULL)
	`, account.ID, channel.ID, group.ID, closedAt.Add(-time.Hour), closedAt, startedAt)
	require.NoError(t, err)

	usage := newUsageLogRepositoryWithSQL(client, integrationDB)
	create := func(suffix string, priced, created time.Time, amount float64) {
		t.Helper()
		_, err := usage.Create(ctx, &service.UsageLog{
			UserID: user.ID, APIKeyID: key, AccountID: account.ID, RequestID: name + suffix, Model: "model",
			TotalCost: amount, RateMultiplier: 1, PricingAt: &priced, CreatedAt: created,
		})
		require.NoError(t, err)
	}
	create("-closed", closedAt.Add(-time.Minute), today, 3)
	create("-before", closedAt, closedAt, 13)
	create("-at-start", startedAt, today, 2)
	create("-today-zero", today, today, 0)
	create("-at-now", now, now, 17)

	var previousDay, previousTimezone string
	require.NoError(t, integrationDB.QueryRowContext(ctx, `
		SELECT closed_before::text, timezone_name FROM usage_key_daily_state WHERE id=1
	`).Scan(&previousDay, &previousTimezone))
	_, err = integrationDB.ExecContext(ctx, `
		UPDATE usage_key_daily_state SET closed_before=$1::date, timezone_name=$2 WHERE id=1
	`, today.Format(time.DateOnly), channel.Timezone)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = integrationDB.ExecContext(context.Background(), "UPDATE usage_key_daily_state SET closed_before=$1::date, timezone_name=$2 WHERE id=1", previousDay, previousTimezone)
	})

	selected := today.AddDate(0, 0, -1).Format(time.DateOnly)
	read := func(ctx context.Context, day string) *service.UpMonAdminBindingStats {
		t.Helper()
		stats, err := adapter.ChannelBindingStats(ctx, channel.ID, "UTC", day, now)
		require.NoError(t, err)
		require.Len(t, stats.Rows, 1)
		require.Len(t, stats.History, 1)
		return stats
	}
	amount := func(expected string, value *decimal.Decimal) {
		t.Helper()
		require.NotNil(t, value)
		require.Equal(t, expected, value.String())
	}
	scope := service.WithUpMonBindingAccountHistory(ctx, false)
	limited := read(scope, selected)
	amount("0", limited.Rows[0].TodayLocalCost)
	amount("2", limited.Rows[0].SelectedLocalCost)
	amount("2", limited.Rows[0].TotalLocalCost)
	amount("3", limited.History[0].LocalCost)
	require.Nil(t, limited.Rows[0].AccountTotalCost)
	require.Equal(t, upmonLocalCostBeforeBinding, read(scope, today.AddDate(0, 0, -2).Format(time.DateOnly)).Rows[0].SelectedLocalNullReason)
	full := read(ctx, selected)
	amount("18", full.Rows[0].AccountTotalCost)
	amount("2", full.Rows[0].TotalLocalCost)
	amount("3", full.History[0].LocalCost)
	require.Nil(t, read(scope, selected).Rows[0].AccountTotalCost)

	prebindingRequest := name + "-before"
	require.NoError(t, usage.RecordTariffIssue(ctx, &service.OpsInsertErrorLogInput{
		RequestID: prebindingRequest, UserID: &user.ID, APIKeyID: &key, AccountID: &account.ID,
		ErrorPhase: "internal", ErrorType: "account_stats_unsettled", Severity: "P2", CreatedAt: closedAt,
	}))
	t.Cleanup(func() {
		_, _ = integrationDB.ExecContext(context.Background(), "DELETE FROM ops_error_logs WHERE request_id=$1", prebindingRequest)
	})
	limited = read(scope, selected)
	amount("2", limited.Rows[0].SelectedLocalCost)
	amount("2", limited.Rows[0].TotalLocalCost)
	amount("3", limited.History[0].LocalCost)
	require.NotEqual(t, upmonLocalCostUnsettled, limited.Rows[0].LocalNullReason)
	full = read(ctx, selected)
	amount("2", full.Rows[0].TotalLocalCost)
	require.Nil(t, full.Rows[0].AccountTotalCost)
	require.Equal(t, upmonLocalCostUnsettled, full.Rows[0].AccountTotalNullReason)

	limitedKey := upmonBindingCostCacheKey{channelID: channel.ID, bindingHistoryOnly: true}
	fullKey := upmonBindingCostCacheKey{channelID: channel.ID}
	require.Equal(t, startedAt.UTC(), adapter.bindingCostCache.entries[limitedKey].spans[0].from)
	require.True(t, adapter.bindingCostCache.entries[fullKey].spans[0].from.IsZero())
}
