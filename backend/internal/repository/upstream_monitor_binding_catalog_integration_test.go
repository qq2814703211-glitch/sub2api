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

func TestUpmonBindingCatalogValidatesKeyGroupAndKeepsLastTrustedRate(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	client := testEntClient(t)
	accounts := newAccountRepositoryWithSQL(client, integrationDB, nil)
	upmon := NewUpstreamMonitorRepository(integrationDB)
	store := NewUpMonRefreshStore(upmon, accounts, nil)
	adapter := NewUpMonAdminRepositoryAdapter(upmon, nil)
	suffix := fmt.Sprint(time.Now().UnixNano())
	channel := upmonBindingTestChannel(t, upmon, suffix)
	group := upmonBindingTestGroup(t, upmon, channel.ID, "standard", "0.8", false)
	other := upmonBindingTestGroup(t, upmon, channel.ID, "priority", "1.8", false)
	account := upmonBindingTestAccount(t, client, "binding-key-group-"+suffix, 1.2, nil)
	channelID := uint(channel.ID)
	const owner = "binding-key-group"
	lease := NewUpMonRepoLease(upmon)
	generation, acquired, err := lease.Acquire(ctx, channelID, owner, time.Minute)
	require.NoError(t, err)
	require.True(t, acquired)
	t.Cleanup(func() { _ = lease.Release(context.Background(), channelID, owner) })
	at := time.Now().UTC().Truncate(time.Second)
	keyRef := service.UpMonKeyReference{ID: 42, Name: "application key", MaskedRef: "Key · #42", Status: "active", GroupKey: group.StableKey}
	require.NoError(t, store.PersistBindingKeys(ctx, channelID, channel.Revision, owner, []service.UpMonKeyReference{keyRef}, at))
	catalog, err := adapter.ReadBindingCatalog(ctx, channel.ID)
	require.NoError(t, err)
	require.Len(t, catalog.Keys, 1)
	key := catalog.Keys[0]
	require.Equal(t, group.ID, key.GroupID)
	require.False(t, group.Pinned)
	require.Equal(t, UpmonGroupStatusActive, group.Status)

	bind := func(target *UpmonGroup, revision int64) error {
		t.Helper()
		return accounts.UpdateWithAccountBillingSettings(ctx, upmonLoadAccountForEdit(t, accounts, account.ID), service.AccountBillingSettingsUpdate{
			Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{
				GroupID: target.ID, Revision: target.Revision, ChannelRevision: revision,
				RemoteKeyRef: fmt.Sprintf("local:%d", key.ID),
			}},
		})
	}
	require.ErrorIs(t, bind(other, catalog.ChannelRevision), service.ErrUpstreamMonitorRevisionConflict)
	two := decPtr(t, "2")
	channel, err = upmon.UpdateChannel(ctx, channel.ID, channel.Revision, UpmonChannelPatch{
		MonitorEnabled: new(true), RechargeMultiplier: &two, RechargeMultiplierMode: new("divide"),
	})
	require.NoError(t, err)
	require.ErrorIs(t, bind(group, catalog.ChannelRevision), service.ErrUpstreamMonitorRevisionConflict)
	require.Zero(t, upmonCountBindings(t, account.ID))
	require.Equal(t, 1.2, upmonReadAccountRate(t, account.ID))

	require.NoError(t, bind(group, channel.Revision))
	bindingID, boundGroup, bound := upmonReadActiveBinding(t, account.ID)
	require.True(t, bound)
	require.Equal(t, group.ID, boundGroup)
	assertBinding := func(wantRate float64, anomaly string) {
		t.Helper()
		loaded := upmonLoadAccountForEdit(t, accounts, account.ID)
		state := loaded.UpstreamMonitorBinding
		require.NotNil(t, state)
		require.Equal(t, bindingID, state.BindingID)
		require.Equal(t, group.ID, state.GroupID)
		require.Equal(t, &key.ID, state.RemoteKeyID)
		require.Equal(t, anomaly, state.Anomaly)
		require.Equal(t, &wantRate, state.RateApplied)
		require.Equal(t, wantRate, upmonReadAccountRate(t, account.ID))
	}
	assertBinding(0.4, "")

	refresh := func(groupRate float64, keys []service.UpMonKeyReference) {
		t.Helper()
		at = at.Add(time.Second)
		otherRate := 1.8
		applied, next, err := store.PersistRefresh(ctx, &service.UpMonRefreshResult{
			ChannelID: channelID, ChannelRevision: channel.Revision, ChannelType: channel.Type,
			LeaseOwner: owner, AttemptedAt: at, KeyReferences: keys,
			Rates: &service.UpMonGroupRatesResult{Groups: []service.UpMonGroupRate{
				{RemoteGroupID: *group.RemoteGroupID, Name: group.Name, BaseRate: &groupRate, EffectiveRate: &groupRate, RateSource: service.UpMonRateSourceBaseDefault},
				{RemoteGroupID: *other.RemoteGroupID, Name: other.Name, BaseRate: &otherRate, EffectiveRate: &otherRate, RateSource: service.UpMonRateSourceBaseDefault},
			}},
		}, generation)
		require.NoError(t, err)
		require.True(t, applied)
		generation = next
	}
	pinned, err := upmon.SetGroupPinned(ctx, group.ID, true, nil)
	require.NoError(t, err)
	require.True(t, pinned.Pinned)
	assertBinding(0.4, "")
	refresh(1, nil)
	assertBinding(0.5, "")
	unpinned, err := upmon.SetGroupPinned(ctx, group.ID, false, nil)
	require.NoError(t, err)
	require.False(t, unpinned.Pinned)
	assertBinding(0.5, "")
	refresh(1.2, nil)
	assertBinding(0.6, "")
	lastTrusted, err := upmon.GetActiveBinding(ctx, account.ID)
	require.NoError(t, err)
	lastTrustedExtra := upmonReadAccountExtra(t, account.ID)

	// The scheduler sees the key move and the old group's new rate in one refresh.
	keyRef.GroupKey = other.StableKey
	refresh(1.6, []service.UpMonKeyReference{keyRef})
	assertBinding(0.6, service.UpMonBindingAnomalyKeyGroupMismatch)
	refresh(2, nil)
	updatedGroup, err := upmon.GetGroup(ctx, group.ID)
	require.NoError(t, err)
	require.Equal(t, "2", updatedGroup.EffectiveBaseRatio.String())
	assertBinding(0.6, service.UpMonBindingAnomalyKeyGroupMismatch)
	unchanged, err := upmon.GetActiveBinding(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, lastTrusted, unchanged)
	require.Equal(t, lastTrustedExtra, upmonReadAccountExtra(t, account.ID))
	require.Equal(t, 1, upmonCountBindings(t, account.ID))

	catalog, err = adapter.ReadBindingCatalog(ctx, channel.ID)
	require.NoError(t, err)
	require.Len(t, catalog.Keys, 1)
	require.Equal(t, key.ID, catalog.Keys[0].ID)
	require.Equal(t, other.ID, catalog.Keys[0].GroupID)
}

func TestUpmonBindingCatalogPersistsCompleteKeysUnderLease(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	upmon := NewUpstreamMonitorRepository(integrationDB)
	store := NewUpMonRefreshStore(upmon, nil, nil)
	adapter := NewUpMonAdminRepositoryAdapter(upmon, nil)
	channel := upmonBindingTestChannel(t, upmon, fmt.Sprint(time.Now().UnixNano()))
	group := upmonBindingTestGroup(t, upmon, channel.ID, "standard", "6.5", false)
	other := upmonBindingTestGroup(t, upmon, channel.ID, "priority", "8", false)
	initialRevision := channel.Revision
	ten := decPtr(t, "10")
	channel, err := upmon.UpdateChannel(ctx, channel.ID, initialRevision, UpmonChannelPatch{
		RechargeMultiplier: &ten, RechargeMultiplierMode: new("divide"), OnlyCreatedKeyGroupsEnable: new(true),
	})
	require.NoError(t, err)
	at := time.Now().UTC().Truncate(time.Second)
	probeAt := at.Add(-time.Minute)
	// A legacy numeric ID can collide with the provider directory's key ID.
	probe, err := upmon.UpsertRemoteKey(ctx, UpmonRemoteKeyInput{
		ChannelID: channel.ID, SourceKey: service.UpMonProbeSource + ":local-fixture", RemoteKeyID: "77",
		Name: "local probe", MaskedRef: "Key · #local", ObservedAt: &probeAt,
	})
	require.NoError(t, err)

	channelID := uint(channel.ID)
	lease := NewUpMonRepoLease(upmon)
	const owner = "binding-key-catalog"
	generation, acquired, err := lease.Acquire(ctx, channelID, owner, time.Minute)
	require.NoError(t, err)
	require.True(t, acquired)
	t.Cleanup(func() { _ = lease.Release(context.Background(), channelID, owner) })
	primary := service.UpMonKeyReference{ID: 42, Name: "primary key", MaskedRef: "Key · #42", Status: "active", GroupKey: group.StableKey}
	require.NoError(t, store.PersistBindingKeys(ctx, channelID, channel.Revision, owner, []service.UpMonKeyReference{
		primary,
		{ID: 43, Name: "old key", MaskedRef: "Key · #43", Status: "active", GroupKey: group.StableKey},
		{ID: 77, Name: "remote collision", MaskedRef: "Key · #77", Status: "active", GroupKey: group.StableKey},
	}, at))

	read := func() *service.UpMonBindingOptions {
		t.Helper()
		options, err := adapter.ReadBindingCatalog(ctx, channel.ID)
		require.NoError(t, err)
		return options
	}
	first := read()
	require.Equal(t, channel.ID, first.ChannelID)
	require.Equal(t, channel.Revision, first.ChannelRevision)
	require.NotNil(t, first.ObservedAt)
	require.True(t, at.Equal(*first.ObservedAt))
	require.Len(t, first.Groups, 2)
	standard := first.Groups[0]
	require.Equal(t, group.ID, standard.GroupID)
	require.False(t, standard.Pinned)
	require.Equal(t, group.Revision, standard.Revision)
	require.Equal(t, "6.5", standard.EffectiveBaseRatio.String())
	require.Equal(t, new(0.65), standard.AccountRateMultiplier)
	keys := make(map[string]service.UpMonBindingKey, len(first.Keys))
	for _, key := range first.Keys {
		keys[key.Name] = key
	}
	require.Len(t, first.Keys, 3)
	require.Equal(t, group.ID, keys[primary.Name].GroupID)
	require.Equal(t, group.StableKey, keys[primary.Name].GroupKey)
	require.Equal(t, primary.MaskedRef, keys[primary.Name].MaskedRef)
	require.Equal(t, group.ID, keys["old key"].GroupID)
	require.Equal(t, probe.ID, keys[probe.Name].ID)
	protected, err := upmon.getRemoteKeyByID(ctx, probe.ID)
	require.NoError(t, err)
	require.Equal(t, probe, protected)

	last := at.Add(time.Minute)
	primary.GroupKey = other.StableKey
	primary.Name = "moved key"
	moved := []service.UpMonKeyReference{primary}
	require.ErrorIs(t, store.PersistBindingKeys(ctx, channelID, channel.Revision, "old-owner", moved, last), ErrUpmonStaleGeneration)
	require.ErrorIs(t, store.PersistBindingKeys(ctx, channelID, initialRevision, owner, moved, last), ErrUpmonRevisionConflict)
	_, err = integrationDB.ExecContext(ctx, `UPDATE upmon_refresh_leases SET lease_until=clock_timestamp() - interval '1 second' WHERE channel_id=$1`, channelID)
	require.NoError(t, err)
	require.ErrorIs(t, store.PersistBindingKeys(ctx, channelID, channel.Revision, owner, moved, last), ErrUpmonStaleGeneration)
	require.Equal(t, first, read())
	visible, err := adapter.ListGroupsByChannel(ctx, channel.ID)
	require.NoError(t, err)
	require.Len(t, visible, 1)
	require.Equal(t, group.ID, visible[0].ID)
	storedGeneration, err := upmon.CurrentRefreshGeneration(ctx, channel.ID)
	require.NoError(t, err)
	require.Equal(t, generation, storedGeneration)

	const newOwner = "binding-key-catalog-next"
	_, acquired, err = lease.Acquire(ctx, channelID, newOwner, time.Minute)
	require.NoError(t, err)
	require.True(t, acquired)
	t.Cleanup(func() { _ = lease.Release(context.Background(), channelID, newOwner) })
	require.NoError(t, store.PersistBindingKeys(ctx, channelID, channel.Revision, newOwner, moved, last))
	latest := read()
	require.NotNil(t, latest.ObservedAt)
	require.True(t, last.Equal(*latest.ObservedAt))
	require.Len(t, latest.Groups, 2)
	require.Len(t, latest.Keys, 2)
	for _, key := range latest.Keys {
		switch key.ID {
		case keys["primary key"].ID:
			require.Equal(t, primary.Name, key.Name)
			require.Equal(t, other.ID, key.GroupID)
			require.Equal(t, other.StableKey, key.GroupKey)
		case probe.ID:
			require.Equal(t, keys[probe.Name], key)
		default:
			t.Fatalf("unexpected key in latest catalog: %+v", key)
		}
	}
	visible, err = adapter.ListGroupsByChannel(ctx, channel.ID)
	require.NoError(t, err)
	require.Len(t, visible, 1)
	require.Equal(t, other.ID, visible[0].ID)
	current, err := upmon.GetChannel(ctx, channel.ID)
	require.NoError(t, err)
	require.Equal(t, channel.Revision, current.Revision)
	require.Equal(t, channel.LastCheckedAt, current.LastCheckedAt)
	require.Equal(t, channel.LastSuccessAt, current.LastSuccessAt)
}
