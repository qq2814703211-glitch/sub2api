//go:build integration

package repository

import (
	"context"
	"fmt"
	"testing"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

type bindingSnapshotRecorder struct{ ids []int64 }

func (r *bindingSnapshotRecorder) syncSchedulerAccountSnapshots(_ context.Context, ids []int64) {
	r.ids = append(r.ids, ids...)
}

func TestUpmonBindingAppliesChannelRechargeRate(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	client := testEntClient(t)
	accounts := newAccountRepositoryWithSQL(client, integrationDB, nil)
	upmon := NewUpstreamMonitorRepository(integrationDB)
	store := NewUpMonRefreshStore(upmon, accounts, nil)
	suffix := fmt.Sprint(time.Now().UnixNano())
	channel := upmonBindingTestChannel(t, upmon, suffix)
	ten := decPtr(t, "10")
	channel, err := upmon.UpdateChannel(ctx, channel.ID, channel.Revision, UpmonChannelPatch{
		MonitorEnabled: new(true), RechargeMultiplier: &ten,
	})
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
	assertRate(0.4, 0.04, UpmonRateSourceImportSnapshot)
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
	assertRate(0.6, 0.06, service.UpMonRateSourcePersonalOverride)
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

	// A nested update must never publish an uncommitted rate to the scheduler.
	recorder := &bindingSnapshotRecorder{}
	upmon.syncer = recorder
	err = upmon.channelTransaction(ctx, func(scoped *UpstreamMonitorRepository) error {
		_, err := scoped.UpdateChannel(ctx, channel.ID, channel.Revision, UpmonChannelPatch{RechargeMultiplierMode: new("multiply")})
		require.NoError(t, err)
		require.Empty(t, recorder.ids)
		return context.Canceled
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, recorder.ids)
	assertRate(0.6, 0.06, service.UpMonRateSourcePersonalOverride)

	// Change the mode only, then clear the multiplier. Neither edit needs a refresh.
	channel, err = upmon.UpdateChannel(ctx, channel.ID, channel.Revision, UpmonChannelPatch{RechargeMultiplierMode: new("multiply")})
	require.NoError(t, err)
	require.Equal(t, []int64{bound.ID}, recorder.ids)
	assertRate(0.6, 6, service.UpMonRateSourcePersonalOverride)
	require.Equal(t, 1, outboxCount(true))
	var clear *decimal.Decimal
	channel, err = upmon.UpdateChannel(ctx, channel.ID, channel.Revision, UpmonChannelPatch{RechargeMultiplier: &clear})
	require.NoError(t, err)
	assertRate(0.6, 0.6, service.UpMonRateSourcePersonalOverride)
	require.Equal(t, 1, outboxCount(true))

	// A channel edit queued behind an account lock must yield to unbind, then
	// recheck the interval before applying the new multiplier.
	loaded := upmonLoadAccountForEdit(t, accounts, bound.ID)
	unbindTx := testEntTx(t)
	var unbindPID int
	require.NoError(t, scanSingleRow(ctx, unbindTx, "SELECT pg_backend_pid()", nil, &unbindPID))
	_, err = unbindTx.ExecContext(ctx, "SELECT id FROM accounts WHERE id=$1 FOR NO KEY UPDATE", bound.ID)
	require.NoError(t, err)
	edited := make(chan error, 1)
	go func() {
		_, err := upmon.UpdateChannel(ctx, channel.ID, channel.Revision, UpmonChannelPatch{RechargeMultiplier: &ten})
		edited <- err
	}()
	require.Eventually(t, func() bool {
		var waiting bool
		err := integrationDB.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))
		)`, unbindPID).Scan(&waiting)
		return err == nil && waiting
	}, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, accounts.UpdateWithAccountBillingSettings(dbent.NewTxContext(ctx, unbindTx), loaded, service.AccountBillingSettingsUpdate{
		Binding: &service.UpstreamMonitorBindingUpdate{Unbind: true},
	}))
	require.NoError(t, unbindTx.Commit())
	require.NoError(t, <-edited)
	loaded = upmonLoadAccountForEdit(t, accounts, bound.ID)
	require.Nil(t, loaded.UpstreamMonitorBinding)
	require.NotContains(t, loaded.Extra, service.UpstreamBillingProbeExtraKey)
	require.Equal(t, 1.2, loaded.BillingRateMultiplier())
	require.Equal(t, 1, outboxCount(false))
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
	require.Equal(t, 6.5, upmonReadAccountRate(t, acct.ID))
	finished := make(chan error, 2)
	for range 2 {
		go func() { finished <- repo.reconcileRechargeRates(ctx) }()
	}
	for range 2 {
		require.NoError(t, <-finished)
	}
	loaded := upmonLoadAccountForEdit(t, accounts, acct.ID)
	require.Equal(t, 0.65, loaded.BillingRateMultiplier())
	require.Equal(t, 6.5, *loaded.UpstreamMonitorBinding.RateDeclared)
	require.Equal(t, 1.1, *loaded.UpstreamMonitorBinding.PriorRate)
	after, err := repo.GetActiveBinding(ctx, acct.ID)
	require.NoError(t, err)
	require.Equal(t, before.ID, after.ID)
	require.Equal(t, before.Revision+1, after.Revision)

	_, err = repo.SetGroupPinned(ctx, group.ID, false, nil)
	require.NoError(t, err)
	five := decPtr(t, "5")
	_, err = repo.UpdateChannel(ctx, channel.ID, channel.Revision, UpmonChannelPatch{RechargeMultiplier: &five})
	require.NoError(t, err)
	require.Equal(t, 1.3, upmonReadAccountRate(t, acct.ID), "unpinning must not suspend the binding")
	_, err = repo.SetGroupPinned(ctx, group.ID, true, nil)
	require.NoError(t, err)
	require.Equal(t, 1.3, upmonReadAccountRate(t, acct.ID))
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
	require.Equal(t, 0.5, upmonReadAccountRate(t, acct.ID))
	f.exec(t, `UPDATE channels SET recharge_multiplier=10 WHERE id=1`)
	_, err = repo.ImportUpstreamOps(ctx, upmonImportOptions(t, f, true))
	require.NoError(t, err)
	require.Equal(t, 0.06, upmonReadAccountRate(t, acct.ID))
}
