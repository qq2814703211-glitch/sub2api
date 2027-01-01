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

func TestUpmonBindingPersistsAccountRateAndBatchImagePriceIndependently(t *testing.T) {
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
	group := upmonBindingTestGroup(t, upmon, channel.ID, "primary", "6.5", true)
	bound := upmonBindingTestAccount(t, client, "binding-price-"+suffix, 1.2, nil)
	bind := func(accountID int64, target *UpmonGroup) {
		t.Helper()
		require.NoError(t, accounts.UpdateWithAccountBillingSettings(ctx, upmonLoadAccountForEdit(t, accounts, accountID), service.AccountBillingSettingsUpdate{
			Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{
				GroupID: target.ID, Revision: target.Revision,
			}},
		}))
	}
	assertRates := func(accountID int64, accountRate, imagePrice float64, requirePriceField bool) {
		t.Helper()
		require.Equal(t, accountRate, upmonReadAccountRate(t, accountID))
		extra := upmonReadAccountExtra(t, accountID)
		probe, ok := extra[service.UpstreamBillingProbeExtraKey].(map[string]any)
		require.True(t, ok, "expected a persisted upstream billing probe")
		data, ok := probe["data"].(map[string]any)
		require.True(t, ok, "expected persisted probe data")
		price, exists := data["batch_image_price_multiplier"]
		if requirePriceField {
			require.True(t, exists, "the stored quote must be explicit when one multiplier is out of range")
		} else if !exists {
			price = data["resolved_rate_multiplier"]
		}
		require.Equal(t, imagePrice, price)
	}
	drainOutbox := func() int {
		t.Helper()
		// Drain events after each check so deduplication cannot hide an extra write.
		var count int
		require.NoError(t, integrationDB.QueryRowContext(ctx, `WITH removed AS (
			DELETE FROM scheduler_outbox WHERE account_id=$1 AND event_type=$2 RETURNING 1
		) SELECT count(*) FROM removed`, bound.ID, service.SchedulerOutboxEventAccountChanged).Scan(&count))
		return count
	}
	readBinding := func() *UpmonBinding {
		t.Helper()
		binding, err := upmon.GetActiveBinding(ctx, bound.ID)
		require.NoError(t, err)
		return binding
	}

	bind(bound.ID, group)
	assertRates(bound.ID, 0.65, 6.5, false)
	require.Equal(t, 1, drainOutbox())
	initialBinding := readBinding()

	const owner = "binding-price-regression"
	channelID := uint(channel.ID)
	lease := NewUpMonRepoLease(upmon)
	generation, acquired, err := lease.Acquire(ctx, channelID, owner, time.Minute)
	require.NoError(t, err)
	require.True(t, acquired)
	t.Cleanup(func() { _ = lease.Release(context.Background(), channelID, owner) })
	refresh := func(raw float64) {
		t.Helper()
		applied, next, err := store.PersistRefresh(ctx, &service.UpMonRefreshResult{
			ChannelID: channelID, ChannelType: channel.Type, ChannelRevision: channel.Revision,
			LeaseOwner: owner, AttemptedAt: time.Now().UTC(),
			Rates: &service.UpMonGroupRatesResult{Groups: []service.UpMonGroupRate{{
				RemoteGroupID: *group.RemoteGroupID, Name: group.Name,
				BaseRate: &raw, EffectiveRate: &raw, RateSource: service.UpMonRateSourceBaseDefault,
			}}},
		}, generation)
		require.NoError(t, err)
		require.True(t, applied)
		generation = next
	}
	assertRepeat := func(raw float64) {
		t.Helper()
		before := readBinding()
		refresh(raw)
		after := readBinding()
		require.Equal(t, before.ID, after.ID)
		require.Equal(t, before.Revision, after.Revision)
		require.Zero(t, drainOutbox())
	}

	refresh(150)
	assertRates(bound.ID, 15, 6.5, true)
	updatedBinding := readBinding()
	require.Equal(t, initialBinding.ID, updatedBinding.ID)
	require.Equal(t, initialBinding.Revision+1, updatedBinding.Revision)
	require.Equal(t, 1, drainOutbox())
	assertRepeat(150)
	assertRates(bound.ID, 15, 6.5, true)

	// With no previous quote, the first binding uses the manual rate for the quote.
	newAccount := upmonBindingTestAccount(t, client, "binding-price-first-"+suffix, 1.2, nil)
	currentGroup, err := upmon.GetGroup(ctx, group.ID)
	require.NoError(t, err)
	require.Equal(t, "150", currentGroup.EffectiveBaseRatio.String())
	bind(newAccount.ID, currentGroup)
	assertRates(newAccount.ID, 15, 1.2, true)
	require.NoError(t, accounts.UpdateWithAccountBillingSettings(ctx, upmonLoadAccountForEdit(t, accounts, newAccount.ID), service.AccountBillingSettingsUpdate{
		Binding: &service.UpstreamMonitorBindingUpdate{Unbind: true},
	}))
	require.Equal(t, 1.2, upmonReadAccountRate(t, newAccount.ID))
	require.NotContains(t, upmonReadAccountExtra(t, newAccount.ID), service.UpstreamBillingProbeExtraKey)
	require.Nil(t, upmonLoadAccountForEdit(t, accounts, newAccount.ID).UpstreamMonitorBinding)

	two := decPtr(t, "2")
	channel, err = upmon.UpdateChannel(ctx, channel.ID, channel.Revision, UpmonChannelPatch{
		RechargeMultiplier: &two, RechargeMultiplierMode: new("multiply"),
	})
	require.NoError(t, err)
	assertRates(bound.ID, 15, 6.5, true)
	drainOutbox()
	before := readBinding()
	refresh(60)
	assertRates(bound.ID, 15, 60, true)
	after := readBinding()
	require.Equal(t, before.ID, after.ID)
	require.Equal(t, before.Revision+1, after.Revision)
	require.Equal(t, 1, drainOutbox())
	assertRepeat(60)
	assertRates(bound.ID, 15, 60, true)
}
