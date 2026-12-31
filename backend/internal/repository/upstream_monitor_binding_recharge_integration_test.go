//go:build integration

package repository

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestUpmonBindingUsesGroupRateDespiteLegacyChannelSettings(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	client := testEntClient(t)
	accounts := newAccountRepositoryWithSQL(client, integrationDB, nil)
	upmon := NewUpstreamMonitorRepository(integrationDB)
	store := NewUpMonRefreshStore(upmon, accounts, nil)
	suffix := fmt.Sprint(time.Now().UnixNano())
	channel := upmonBindingTestChannel(t, upmon, suffix)
	channel, err := upmon.UpdateChannel(ctx, channel.ID, channel.Revision, UpmonChannelPatch{
		MonitorEnabled: new(true),
	})
	require.NoError(t, err)
	_, err = integrationDB.ExecContext(ctx, `UPDATE upmon_channels SET recharge_multiplier=10 WHERE id=$1`, channel.ID)
	require.NoError(t, err)
	group := upmonBindingTestGroup(t, upmon, channel.ID, "primary", "0.4", true)
	bound := upmonBindingTestAccount(t, client, "bound-"+suffix, 1.2, nil)
	manual := upmonBindingTestAccount(t, client, "manual-"+suffix, 1.3, nil)
	bind := service.AccountBillingSettingsUpdate{Binding: &service.UpstreamMonitorBindingUpdate{
		Target: &service.UpstreamMonitorBindingTarget{GroupID: group.ID, Revision: group.Revision},
	}}
	require.NoError(t, accounts.UpdateWithAccountBillingSettings(ctx, upmonLoadAccountForEdit(t, accounts, bound.ID), bind))

	assertRate := func(declared, applied float64, source string) {
		t.Helper()
		loaded := upmonLoadAccountForEdit(t, accounts, bound.ID)
		require.Equal(t, applied, loaded.BillingRateMultiplier())
		require.NotNil(t, loaded.UpstreamMonitorBinding)
		require.Equal(t, source, loaded.UpstreamMonitorBinding.BaseRateSource)
		require.Equal(t, applied, *loaded.UpstreamMonitorBinding.RateApplied)
		require.Equal(t, 1.2, *loaded.UpstreamMonitorBinding.PriorRate)
		items := service.BuildUpstreamBillingRateSnapshotItems([]service.Account{*loaded})
		require.NotNil(t, items[0].Snapshot)
		require.Equal(t, declared, items[0].Snapshot.Data["resolved_rate_multiplier"])
		require.Equal(t, applied, *items[0].Snapshot.SyncedRateMultiplier)
		require.Equal(t, 1.3, upmonReadAccountRate(t, manual.ID))
	}
	outboxCount := func(clear bool) int {
		t.Helper()
		var count int
		require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT count(*) FROM scheduler_outbox
			WHERE account_id=$1 AND event_type=$2`, bound.ID, service.SchedulerOutboxEventAccountChanged).Scan(&count))
		if clear {
			_, err := integrationDB.ExecContext(ctx, "DELETE FROM scheduler_outbox WHERE account_id=$1", bound.ID)
			require.NoError(t, err)
		}
		return count
	}
	assertRate(0.4, 0.4, UpmonRateSourceImportSnapshot)
	require.Equal(t, 1, outboxCount(true))

	// A competing channel write holds the lock that protects the recharge basis.
	tx := testEntTx(t)
	_, err = tx.ExecContext(ctx, `UPDATE upmon_channels SET recharge_multiplier=20 WHERE id=$1`, channel.ID)
	require.NoError(t, err)
	require.ErrorIs(t, accounts.UpdateWithAccountBillingSettings(ctx, upmonLoadAccountForEdit(t, accounts, bound.ID), bind), errUpmonBindingBusy)
	require.NoError(t, tx.Rollback())

	const owner = "binding-recharge-regression"
	lease := NewUpMonRepoLease(upmon)
	gen, acquired, err := lease.Acquire(ctx, uint(channel.ID), owner, time.Minute)
	require.NoError(t, err)
	require.True(t, acquired)
	t.Cleanup(func() { _ = lease.Release(context.Background(), uint(channel.ID), owner) })
	refresh := func() {
		t.Helper()
		result := &service.UpMonRefreshResult{
			ChannelID: uint(channel.ID), ChannelType: channel.Type, ChannelRevision: channel.Revision,
			LeaseOwner: owner, AttemptedAt: time.Now().UTC(),
			Rates: &service.UpMonGroupRatesResult{Groups: []service.UpMonGroupRate{{
				RemoteGroupID: *group.RemoteGroupID, Name: group.Name, BaseRate: new(0.5), EffectiveRate: new(0.6),
				RateSource: service.UpMonRateSourcePersonalOverride,
			}}},
		}
		applied, next, err := store.PersistRefresh(ctx, result, gen)
		require.NoError(t, err)
		require.True(t, applied)
		gen = next
	}
	refresh()
	assertRate(0.6, 0.6, service.UpMonRateSourcePersonalOverride)
	require.Equal(t, 1, outboxCount(true))
	observed, err := upmon.GetGroup(ctx, group.ID)
	require.NoError(t, err)
	require.Equal(t, "0.5", observed.RawRatio.String())
	require.Equal(t, "0.6", observed.EffectiveBaseRatio.String())

	before, err := upmon.GetActiveBinding(ctx, bound.ID)
	require.NoError(t, err)
	refresh()
	after, err := upmon.GetActiveBinding(ctx, bound.ID)
	require.NoError(t, err)
	require.Equal(t, before.Revision, after.Revision)
	require.Equal(t, 0, outboxCount(false))
	require.NoError(t, lease.Release(ctx, uint(channel.ID), owner))

	require.NoError(t, accounts.UpdateWithAccountBillingSettings(ctx, upmonLoadAccountForEdit(t, accounts, bound.ID),
		service.AccountBillingSettingsUpdate{Binding: &service.UpstreamMonitorBindingUpdate{Unbind: true}}))
	require.Equal(t, 1.2, upmonReadAccountRate(t, bound.ID))
}

func TestUpmonExistingRechargeBindings(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	repo := NewUpstreamMonitorRepository(integrationDB)
	client := testEntClient(t)
	accounts := newAccountRepositoryWithSQL(client, integrationDB, nil)
	suffix := fmt.Sprint(time.Now().UnixNano())
	channel := upmonBindingTestChannel(t, repo, suffix)
	group := upmonBindingTestGroup(t, repo, channel.ID, "business", "6.5", true)
	acct := upmonBindingTestAccount(t, client, "existing-"+suffix, 1.1, nil)
	require.NoError(t, accounts.UpdateWithAccountBillingSettings(ctx, upmonLoadAccountForEdit(t, accounts, acct.ID), service.AccountBillingSettingsUpdate{
		Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{GroupID: group.ID, Revision: group.Revision}},
	}))
	before, err := repo.GetActiveBinding(ctx, acct.ID)
	require.NoError(t, err)
	// Simulate the pre-upgrade account and its declaration, with automatic
	// refresh disabled. Both processes see the same existing interval.
	_, err = integrationDB.ExecContext(ctx, `UPDATE upmon_channels SET recharge_multiplier=10, monitor_enabled=false WHERE id=$1`, channel.ID)
	require.NoError(t, err)
	_, err = integrationDB.ExecContext(ctx, `UPDATE accounts SET rate_multiplier=0.65 WHERE id=$1`, acct.ID)
	require.NoError(t, err)
	require.Equal(t, 0.65, upmonReadAccountRate(t, acct.ID))
	finished := make(chan error, 2)
	for range 2 {
		go func() { finished <- repo.restoreLegacyBindingRates(ctx) }()
	}
	for range 2 {
		require.NoError(t, <-finished)
	}
	loaded := upmonLoadAccountForEdit(t, accounts, acct.ID)
	require.Equal(t, 6.5, loaded.BillingRateMultiplier())
	require.Equal(t, 6.5, *loaded.UpstreamMonitorBinding.RateDeclared)
	require.Equal(t, 1.1, *loaded.UpstreamMonitorBinding.PriorRate)
	after, err := repo.GetActiveBinding(ctx, acct.ID)
	require.NoError(t, err)
	require.Equal(t, before.ID, after.ID)
	require.Equal(t, before.Revision+1, after.Revision)

	_, err = repo.SetGroupPinned(ctx, group.ID, false, nil)
	require.NoError(t, err)
	_, err = repo.SetGroupPinned(ctx, group.ID, true, nil)
	require.NoError(t, err)
	require.Equal(t, 6.5, upmonReadAccountRate(t, acct.ID))
}

func TestUpmonImportRechargeRateOnBoundChannel(t *testing.T) {
	upmonReset(t)
	ctx := context.Background()
	f := newUpstreamOpsFixture(t)
	repo := upmonRepo(t)
	_, err := repo.ImportUpstreamOps(ctx, upmonImportOptions(t, f, true))
	require.NoError(t, err)
	ch, err := repo.GetChannelBySource(ctx, UpmonSourceUpstreamOps, "1")
	require.NoError(t, err)
	group := upmonBindingTestGroup(t, repo, ch.ID, "existing", "0.6", true)
	client := testEntClient(t)
	acct := upmonBindingTestAccount(t, client, fmt.Sprintf("import-%d", time.Now().UnixNano()), 1, nil)
	accounts := newAccountRepositoryWithSQL(client, integrationDB, nil)
	require.NoError(t, accounts.UpdateWithAccountBillingSettings(ctx, upmonLoadAccountForEdit(t, accounts, acct.ID), service.AccountBillingSettingsUpdate{
		Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{GroupID: group.ID, Revision: group.Revision}},
	}))
	require.Equal(t, 0.6, upmonReadAccountRate(t, acct.ID))
	f.exec(t, `UPDATE channels SET recharge_multiplier=10 WHERE id=1`)
	_, err = repo.ImportUpstreamOps(ctx, upmonImportOptions(t, f, true))
	require.NoError(t, err)
	require.Equal(t, 0.6, upmonReadAccountRate(t, acct.ID))
}
