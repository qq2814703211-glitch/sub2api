//go:build integration

package repository

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestUpmonBindingBulkRateConflictIsAtomic(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
	upmon := NewUpstreamMonitorRepository(integrationDB)
	suffix := fmt.Sprint(time.Now().UnixNano())
	channel := upmonBindingTestChannel(t, upmon, suffix)
	group := upmonBindingTestGroup(t, upmon, channel.ID, "primary", "0.4", true)
	bound := upmonBindingTestAccount(t, client, "bound-"+suffix, 1.2, nil)
	manual := upmonBindingTestAccount(t, client, "manual-"+suffix, 1.3, nil)

	// Hold a new binding uncommitted so the bulk request reaches the locked account.
	tx, err := client.Tx(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	require.NoError(t, repo.UpdateWithAccountBillingSettings(dbent.NewTxContext(ctx, tx), upmonLoadAccountForEdit(t, repo, bound.ID), service.AccountBillingSettingsUpdate{
		Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{GroupID: group.ID, Revision: group.Revision}},
	}))
	rate := 2.0
	updates := service.AccountBulkUpdate{Name: new("changed"), RateMultiplier: &rate}
	ids := []int64{manual.ID, bound.ID}
	_, err = repo.BulkUpdate(ctx, ids, updates)
	require.ErrorIs(t, err, errUpmonBindingBusy)
	require.NoError(t, tx.Commit())
	_, err = repo.BulkUpdate(ctx, ids, updates)
	require.ErrorIs(t, err, service.ErrUpstreamMonitorBindingRateConflict)
	require.Equal(t, 0.4, upmonReadAccountRate(t, bound.ID))
	require.Equal(t, 1.3, upmonReadAccountRate(t, manual.ID))
	require.Equal(t, manual.Name, upmonLoadAccountForEdit(t, repo, manual.ID).Name)

	_, err = repo.BulkUpdate(ctx, []int64{manual.ID}, updates)
	require.NoError(t, err)
	require.Equal(t, 2.0, upmonReadAccountRate(t, manual.ID))
}

func TestUpmonBindingDeclarationSurvivesAccountEdits(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
	upmon := NewUpstreamMonitorRepository(integrationDB)
	suffix := fmt.Sprint(time.Now().UnixNano())
	channel := upmonBindingTestChannel(t, upmon, suffix)
	group := upmonBindingTestGroup(t, upmon, channel.ID, "primary", "0.4", true)
	account := upmonBindingTestAccount(t, client, "declaration-"+suffix, 1.2, upmonBindingProbeExtra(true, false))
	require.NoError(t, repo.UpdateWithAccountBillingSettings(ctx, upmonLoadAccountForEdit(t, repo, account.ID), service.AccountBillingSettingsUpdate{
		Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{GroupID: group.ID, Revision: group.Revision}},
	}))
	loaded := upmonLoadAccountForEdit(t, repo, account.ID)
	declaration := loaded.Extra[service.UpstreamBillingProbeExtraKey]
	require.NotNil(t, declaration)
	assertDeclaration := func() {
		t.Helper()
		current := upmonLoadAccountForEdit(t, repo, account.ID)
		require.Equal(t, declaration, current.Extra[service.UpstreamBillingProbeExtraKey])
		require.Equal(t, 0.4, current.BillingRateMultiplier())
	}
	loaded.Credentials["base_url"] = "https://new-relay.example.test"
	require.NoError(t, repo.UpdateWithAccountBillingSettings(ctx, loaded, service.AccountBillingSettingsUpdate{ProbeEnabled: new(false)}))
	assertDeclaration()

	credentials := upmonLoadAccountForEdit(t, repo, account.ID).Credentials
	credentials["base_url"] = "https://rotated-relay.example.test"
	require.NoError(t, repo.UpdateCredentials(ctx, account.ID, credentials))
	assertDeclaration()
	_, err := repo.BulkUpdate(ctx, []int64{account.ID}, service.AccountBulkUpdate{
		Extra: map[string]any{service.UpstreamBillingProbeExtraKey: nil, "bulk_edit_fixture": true},
	})
	require.NoError(t, err)
	assertDeclaration()
	require.Equal(t, true, upmonLoadAccountForEdit(t, repo, account.ID).Extra["bulk_edit_fixture"])
	require.NoError(t, repo.UpdateExtra(ctx, account.ID, map[string]any{service.UpstreamBillingProbeExtraKey: nil}))
	assertDeclaration()

	require.NoError(t, repo.UpdateWithAccountBillingSettings(ctx, upmonLoadAccountForEdit(t, repo, account.ID), service.AccountBillingSettingsUpdate{
		Binding: &service.UpstreamMonitorBindingUpdate{Unbind: true},
	}))
	loaded = upmonLoadAccountForEdit(t, repo, account.ID)
	require.NotContains(t, loaded.Extra, service.UpstreamBillingProbeExtraKey)
	require.Equal(t, 1.2, loaded.BillingRateMultiplier())
}

func TestUpmonBindingDeclarationSurvivesConcurrentExtraUpdate(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := testEntClient(t)
	repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
	upmon := NewUpstreamMonitorRepository(integrationDB)
	suffix := fmt.Sprint(time.Now().UnixNano())
	channel := upmonBindingTestChannel(t, upmon, suffix)
	group := upmonBindingTestGroup(t, upmon, channel.ID, "concurrent-bind", "0.4", true)
	fixture := upmonBindingTestAccount(t, client, "concurrent-bind-"+suffix, 1.2, nil)
	account := upmonLoadAccountForEdit(t, repo, fixture.ID)

	bindTx := testEntTx(t)
	bindCtx := dbent.NewTxContext(ctx, bindTx)
	require.NoError(t, repo.UpdateWithAccountBillingSettings(bindCtx, account, service.AccountBillingSettingsUpdate{
		Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{GroupID: group.ID, Revision: group.Revision}},
	}))
	declaration := account.Extra[service.UpstreamBillingProbeExtraKey]
	require.NotNil(t, declaration)

	editTx := testEntTx(t)
	editCtx := dbent.NewTxContext(ctx, editTx)
	var editPID int
	require.NoError(t, scanSingleRow(ctx, editTx, "SELECT pg_backend_pid()", nil, &editPID))
	updated := make(chan error, 1)
	go func() {
		updated <- repo.UpdateExtra(editCtx, account.ID, map[string]any{service.UpstreamBillingProbeEnabledExtraKey: false})
	}()
	require.Eventually(t, func() bool {
		var blocked bool
		err := integrationDB.QueryRowContext(ctx, "SELECT cardinality(pg_blocking_pids($1)) > 0", editPID).Scan(&blocked)
		return err == nil && blocked
	}, 5*time.Second, 10*time.Millisecond, "probe edit must be waiting on the account bind")
	require.NoError(t, bindTx.Commit())
	require.NoError(t, <-updated)
	require.NoError(t, editTx.Commit())

	after := upmonLoadAccountForEdit(t, repo, account.ID)
	require.NotNil(t, after.UpstreamMonitorBinding)
	require.Equal(t, 0.4, after.BillingRateMultiplier())
	require.EqualValues(t, false, after.Extra[service.UpstreamBillingProbeEnabledExtraKey])
	require.Equal(t, declaration, after.Extra[service.UpstreamBillingProbeExtraKey])
}

func TestUpstreamBillingRateProjectionKeepsBindingSnapshot(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := testEntClient(t)
	writer := newAccountRepositoryWithSQL(client, integrationDB, nil)
	upmon := NewUpstreamMonitorRepository(integrationDB)
	suffix := fmt.Sprint(time.Now().UnixNano())
	channel := upmonBindingTestChannel(t, upmon, suffix)
	group := upmonBindingTestGroup(t, upmon, channel.ID, "projection", "0.4", true)
	fixture := upmonBindingTestAccount(t, client, "projection-"+suffix, 1.2, nil)
	loaded := upmonLoadAccountForEdit(t, writer, fixture.ID)
	tx := testEntTx(t)
	require.NoError(t, writer.UpdateWithAccountBillingSettings(dbent.NewTxContext(ctx, tx), loaded, service.AccountBillingSettingsUpdate{
		Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{GroupID: group.ID, Revision: group.Revision}},
	}))

	// Commit immediately before the binding SELECT, after the account page ran.
	var readBinding bool
	readerClient := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, integrationDB)), dbent.Debug(), dbent.Log(func(args ...any) {
		if !readBinding && strings.Contains(fmt.Sprint(args...), "FROM upmon_bindings b") {
			readBinding = true
			require.NoError(t, tx.Commit())
		}
	}))
	reader := newAccountRepositoryWithSQL(readerClient, integrationDB, nil)
	read := func() service.Account {
		t.Helper()
		rows, page, err := reader.ListWithFilters(service.WithUpstreamBillingRatesProjection(ctx), pagination.PaginationParams{Page: 1, PageSize: 10},
			"", "", "", fixture.Name, 0, "")
		require.NoError(t, err)
		require.EqualValues(t, 1, page.Total)
		require.Len(t, rows, 1)
		return rows[0]
	}
	before := read()
	require.True(t, readBinding)
	require.Equal(t, 1.2, before.BillingRateMultiplier())
	require.Nil(t, before.UpstreamMonitorBinding)
	after := read()
	require.Equal(t, 0.4, after.BillingRateMultiplier())
	require.NotNil(t, after.UpstreamMonitorBinding)
	require.NotNil(t, after.Extra[service.UpstreamBillingProbeExtraKey])
}

func TestUpmonDeleteChannelRestoresLiveBindingRates(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := testEntClient(t)
	repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
	upmon := NewUpstreamMonitorRepository(integrationDB)
	suffix := fmt.Sprint(time.Now().UnixNano())
	removed := upmonBindingTestChannel(t, upmon, "removed-"+suffix)
	other := upmonBindingTestChannel(t, upmon, "other-"+suffix)
	removedGroup := upmonBindingTestGroup(t, upmon, removed.ID, "removed", "0.4", true)
	otherGroup := upmonBindingTestGroup(t, upmon, other.ID, "other", "0.6", true)
	fixture := upmonBindingTestAccount(t, client, "restore-"+suffix, 0, nil)
	moved := upmonBindingTestAccount(t, client, "moved-"+suffix, 1.2, nil)
	legacy := upmonBindingTestAccount(t, client, "unknown-"+suffix, 1.2, nil)
	bind := func(id int64, group *UpmonGroup) {
		t.Helper()
		require.NoError(t, repo.UpdateWithAccountBillingSettings(ctx, upmonLoadAccountForEdit(t, repo, id), service.AccountBillingSettingsUpdate{
			Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{GroupID: group.ID, Revision: group.Revision}},
		}))
	}
	bind(fixture.ID, removedGroup)
	bind(legacy.ID, removedGroup)
	bind(moved.ID, removedGroup)
	bind(moved.ID, otherGroup)
	_, err := integrationDB.ExecContext(ctx, "UPDATE upmon_bindings SET prior_rate_multiplier=NULL WHERE account_id=$1", legacy.ID)
	require.NoError(t, err)
	_, err = integrationDB.ExecContext(ctx, "DELETE FROM scheduler_outbox WHERE account_id=ANY(ARRAY[$1,$2]::bigint[])", fixture.ID, legacy.ID)
	require.NoError(t, err)
	_, acquired, err := upmon.AcquireRefreshLease(ctx, removed.ID, "delete-channel-fixture", time.Minute)
	require.NoError(t, err)
	require.True(t, acquired)
	leaseTx := testEntTx(t)
	_, err = leaseTx.ExecContext(ctx, "SELECT channel_id FROM upmon_refresh_leases WHERE channel_id=$1 FOR UPDATE", removed.ID)
	require.NoError(t, err)
	require.ErrorIs(t, upmon.DeleteChannel(ctx, removed.ID), errUpmonBindingBusy)
	require.NoError(t, leaseTx.Rollback())

	tx := testEntTx(t)
	_, err = tx.ExecContext(ctx, "SELECT id FROM accounts WHERE id=$1 FOR NO KEY UPDATE", fixture.ID)
	require.NoError(t, err)
	require.ErrorIs(t, upmon.DeleteChannel(ctx, removed.ID), errUpmonBindingBusy)
	require.Equal(t, 0.4, upmonReadAccountRate(t, fixture.ID))
	require.NoError(t, tx.Rollback())
	require.NoError(t, upmon.DeleteChannel(ctx, removed.ID))
	require.ErrorIs(t, upmon.DeleteChannel(ctx, removed.ID), ErrUpmonNotFound)

	restored := upmonLoadAccountForEdit(t, repo, fixture.ID)
	require.Equal(t, 0.0, restored.BillingRateMultiplier())
	require.Nil(t, restored.UpstreamMonitorBinding)
	require.NotContains(t, restored.Extra, service.UpstreamBillingProbeExtraKey)
	unknown := upmonLoadAccountForEdit(t, repo, legacy.ID)
	require.Equal(t, 0.4, unknown.BillingRateMultiplier())
	require.NotContains(t, unknown.Extra, service.UpstreamBillingProbeExtraKey)
	stillBound := upmonLoadAccountForEdit(t, repo, moved.ID)
	require.Equal(t, 0.6, stillBound.BillingRateMultiplier())
	require.NotNil(t, stillBound.UpstreamMonitorBinding)
	require.Equal(t, other.ID, stillBound.UpstreamMonitorBinding.ChannelID)
	var outboxCount int
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT count(*) FROM scheduler_outbox WHERE event_type=$1 AND account_id=ANY(ARRAY[$2,$3]::bigint[])",
		service.SchedulerOutboxEventAccountChanged, fixture.ID, legacy.ID).Scan(&outboxCount))
	require.Equal(t, 2, outboxCount)
}

func TestUpmonBindingRateSyncSkipsAnomalousTargets(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
	upmon := NewUpstreamMonitorRepository(integrationDB)
	suffix := fmt.Sprint(time.Now().UnixNano())
	channel := upmonBindingTestChannel(t, upmon, suffix)
	group := upmonBindingTestGroup(t, upmon, channel.ID, "primary", "0.4", true)
	key, err := upmon.UpsertRemoteKey(ctx, UpmonRemoteKeyInput{
		ChannelID: channel.ID, SourceKey: "remote:27", RemoteKeyID: "27", Status: "active",
	})
	require.NoError(t, err)
	bind := func(name, keyRef string) *service.Account {
		t.Helper()
		account := upmonBindingTestAccount(t, client, name+"-"+suffix, 1.0, nil)
		require.NoError(t, repo.UpdateWithAccountBillingSettings(ctx, upmonLoadAccountForEdit(t, repo, account.ID), service.AccountBillingSettingsUpdate{
			Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{
				GroupID: group.ID, Revision: group.Revision, RemoteKeyRef: keyRef,
			}},
		}))
		return upmonLoadAccountForEdit(t, repo, account.ID)
	}
	withKey := bind("with-key", fmt.Sprintf("local:%d", key.ID))
	withoutKey := bind("without-key", "")

	for _, source := range []string{service.UpMonRateSourceRatioInvalid, service.UpMonRateSourceBaseOverrideUnknown} {
		_, err = integrationDB.ExecContext(ctx, "UPDATE upmon_groups SET rate_source=$2, effective_base_ratio=0.6 WHERE id=$1", group.ID, source)
		require.NoError(t, err)
		synced, err := upmon.SyncBoundGroupRates(ctx, group.ID)
		require.NoError(t, err)
		require.Empty(t, synced)
		current := upmonLoadAccountForEdit(t, repo, withoutKey.ID)
		require.Equal(t, 0.4, current.BillingRateMultiplier())
		require.Equal(t, withoutKey.UpstreamMonitorBinding.BaseRateSource, current.UpstreamMonitorBinding.BaseRateSource)
		require.Equal(t, withoutKey.Extra[service.UpstreamBillingProbeExtraKey], current.Extra[service.UpstreamBillingProbeExtraKey])
	}
	_, err = integrationDB.ExecContext(ctx, "UPDATE upmon_remote_keys SET status='removed' WHERE id=$1", key.ID)
	require.NoError(t, err)
	_, err = integrationDB.ExecContext(ctx, "UPDATE upmon_groups SET rate_source=$2, effective_base_ratio=0.7 WHERE id=$1", group.ID, service.UpMonRateSourceBaseDefault)
	require.NoError(t, err)
	synced, err := upmon.SyncBoundGroupRates(ctx, group.ID)
	require.NoError(t, err)
	require.Equal(t, []int64{withoutKey.ID}, synced)
	require.Equal(t, 0.7, upmonReadAccountRate(t, withoutKey.ID))
	current := upmonLoadAccountForEdit(t, repo, withKey.ID)
	require.Equal(t, 0.4, current.BillingRateMultiplier())
	require.Equal(t, service.UpMonBindingAnomalyRemoteKeyMissing, current.UpstreamMonitorBinding.Anomaly)
	require.Equal(t, withKey.Extra[service.UpstreamBillingProbeExtraKey], current.Extra[service.UpstreamBillingProbeExtraKey])

	_, err = integrationDB.ExecContext(ctx, "UPDATE upmon_remote_keys SET status='active' WHERE id=$1", key.ID)
	require.NoError(t, err)
	synced, err = upmon.SyncBoundGroupRates(ctx, group.ID)
	require.NoError(t, err)
	require.Equal(t, []int64{withKey.ID}, synced)
	require.Equal(t, 0.7, upmonReadAccountRate(t, withKey.ID))
}

func TestUpmonBindingAccountEditYieldsToRefreshLocks(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client := testEntClient(t)
	repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
	upmon := NewUpstreamMonitorRepository(integrationDB)
	suffix := fmt.Sprint(time.Now().UnixNano())
	channel := upmonBindingTestChannel(t, upmon, suffix)
	group := upmonBindingTestGroup(t, upmon, channel.ID, "primary", "0.4", true)
	account := upmonBindingTestAccount(t, client, "binding-locks-"+suffix, 1.2, nil)
	bind := service.AccountBillingSettingsUpdate{Binding: &service.UpstreamMonitorBindingUpdate{
		Target: &service.UpstreamMonitorBindingTarget{GroupID: group.ID, Revision: group.Revision},
	}}

	withLock := func(query string, id int64, edit func()) {
		t.Helper()
		tx, err := integrationDB.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		_, err = tx.ExecContext(ctx, query, id)
		require.NoError(t, err)
		edit()
	}
	withLock("SELECT id FROM upmon_channels WHERE id=$1 FOR UPDATE", channel.ID, func() {
		require.ErrorIs(t, repo.UpdateWithAccountBillingSettings(ctx, upmonLoadAccountForEdit(t, repo, account.ID), bind), errUpmonBindingBusy)
	})
	withLock("SELECT id FROM upmon_groups WHERE id=$1 FOR UPDATE", group.ID, func() {
		require.ErrorIs(t, repo.UpdateWithAccountBillingSettings(ctx, upmonLoadAccountForEdit(t, repo, account.ID), bind), errUpmonBindingBusy)
	})
	require.NoError(t, repo.UpdateWithAccountBillingSettings(ctx, upmonLoadAccountForEdit(t, repo, account.ID), bind))
	loaded := upmonLoadAccountForEdit(t, repo, account.ID)
	unbind := service.AccountBillingSettingsUpdate{Binding: &service.UpstreamMonitorBindingUpdate{Unbind: true}}
	withLock("SELECT id FROM upmon_bindings WHERE id=$1 FOR UPDATE", loaded.UpstreamMonitorBinding.BindingID, func() {
		require.ErrorIs(t, repo.UpdateWithAccountBillingSettings(ctx, loaded, unbind), errUpmonBindingBusy)
	})
	require.Equal(t, 0.4, upmonReadAccountRate(t, account.ID))
}
