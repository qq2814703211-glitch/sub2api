//go:build integration

package repository

// L09 acceptance (GloryCode 0.3.20, lane up-bind-fix): the production refresh
// store. Before this there was only a test double, so a real refresh could
// never persist a channel, advance a generation or push a new group ratio to
// the bound account. This test drives the real repository + PostgreSQL:
//
//	acquire lease -> PersistRefresh -> group rate stored -> SyncBoundGroupRates
//	-> accounts.rate_multiplier updated -> scheduler outbox + cache snapshot
//
// and proves a superseded generation and a cancelled result change nothing.
//
// Run:
//   go test -tags=integration -p 1 -count=1 -v -run '^TestGC320L09' ./internal/repository

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

type upmonRefreshTestCache struct {
	service.SchedulerCache
	mu       sync.Mutex
	accounts map[int64]*service.Account
}

func (c *upmonRefreshTestCache) SetAccount(_ context.Context, account *service.Account) error {
	if account == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.accounts == nil {
		c.accounts = make(map[int64]*service.Account)
	}
	cloned := *account
	c.accounts[account.ID] = &cloned
	return nil
}

func TestGC320L09ProductionRefreshPersistsSyncsAndInvalidates(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	cache := &upmonRefreshTestCache{}
	accounts := newAccountRepositoryWithSQL(client, integrationDB, cache)
	upmon := NewUpstreamMonitorRepository(integrationDB)
	store := NewUpMonRefreshStore(upmon, accounts, nil)
	lease := NewUpMonRepoLease(upmon)
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())

	channel := upmonBindingTestChannel(t, upmon, suffix)
	monitorOn := true
	_, err := upmon.UpdateChannel(ctx, channel.ID, channel.Revision, UpmonChannelPatch{MonitorEnabled: &monitorOn})
	require.NoError(t, err)
	group := upmonBindingTestGroup(t, upmon, channel.ID, "refresh-group-"+suffix, "0.50", true)
	require.NotNil(t, group.RemoteGroupID, "fixture group must carry a remote id")

	// Bind an account so it is priced by this group (rate 0.50).
	account := upmonBindingTestAccount(t, client, "bind-l09-"+suffix, 1.0, nil)
	loaded := upmonLoadAccountForEdit(t, accounts, account.ID)
	require.NoError(t, accounts.UpdateWithAccountBillingSettings(ctx, loaded, service.AccountBillingSettingsUpdate{
		Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{
			GroupID: group.ID, Revision: group.Revision,
		}},
	}))
	require.InDelta(t, 0.50, upmonReadAccountRate(t, account.ID), 1e-9)

	// The channel is listed for refresh with its current generation.
	before, err := store.ListMonitorEnabledForRefresh(ctx)
	require.NoError(t, err)
	var listed *service.UpMonRefreshChannel
	for i := range before {
		if before[i].Config.ID == uint(channel.ID) {
			listed = &before[i]
			break
		}
	}
	require.NotNil(t, listed, "the new channel must be listed for refresh")
	require.True(t, listed.Enabled, "a created channel defaults to monitor enabled")
	require.EqualValues(t, 0, listed.Generation)

	// A manual refresh acquires the lease (generation 0 -> 1).
	owner := "l09-owner"
	leaseGen, acquired, err := lease.Acquire(ctx, uint(channel.ID), owner, time.Minute)
	require.NoError(t, err)
	require.True(t, acquired)
	genLease, err := upmon.CurrentRefreshGeneration(ctx, channel.ID)
	require.NoError(t, err)
	require.EqualValues(t, 1, genLease)

	newRate := 0.90
	balance := 12.34
	result := &service.UpMonRefreshResult{
		ChannelID:   uint(channel.ID),
		ChannelType: "sub2api",
		Generation:  leaseGen, LeaseOwner: owner,
		AttemptedAt: time.Now().UTC(),
		Balance:     &service.UpMonBalanceResult{Balance: &balance, Currency: "USD", SampledAt: time.Now().UTC()},
		Rates: &service.UpMonGroupRatesResult{
			OverrideState: service.UpMonOverrideFreshEmpty,
			Groups: []service.UpMonGroupRate{{
				RemoteGroupID: *group.RemoteGroupID,
				Name:          group.Name,
				BaseRate:      &newRate,
				EffectiveRate: &newRate,
				RateSource:    service.UpMonRateSourceBaseDefault,
			}},
		},
		RatesOverrideFresh:   true,
		RatesOverrideTrusted: true,
	}

	applied, storedGen, err := store.PersistRefresh(ctx, result, leaseGen)
	require.NoError(t, err)
	require.True(t, applied, "the result matching the leased generation must be applied")
	require.EqualValues(t, leaseGen+1, storedGen)

	// 1) Channel row kept the balance and the success timestamp.
	var (
		lastBalance     decimal.NullDecimal
		lastSuccessAt   *time.Time
		lastCheckedAt   *time.Time
		lastError       string
		leaseAfterRow   int64
		leaseOwnerAfter string
	)
	require.NoError(t, integrationDB.QueryRowContext(ctx,
		`SELECT last_balance, last_success_at, last_checked_at, last_error FROM upmon_channels WHERE id=$1`,
		channel.ID).Scan(&lastBalance, &lastSuccessAt, &lastCheckedAt, &lastError))
	require.True(t, lastBalance.Valid && lastBalance.Decimal.Equal(decimal.RequireFromString("12.34")))
	require.NotNil(t, lastSuccessAt)
	require.NotNil(t, lastCheckedAt)
	require.Empty(t, lastError)
	firstSuccessAt := *lastSuccessAt

	// 2) The group's effective ratio moved to 0.90 and its revision advanced.
	afterGroup, err := upmon.GetGroup(ctx, group.ID)
	require.NoError(t, err)
	require.NotNil(t, afterGroup.EffectiveBaseRatio)
	require.True(t, afterGroup.EffectiveBaseRatio.Equal(decimal.RequireFromString("0.9")))

	// 3) The bound account's rate_multiplier is now 0.90 (single writer path).
	require.InDelta(t, 0.90, upmonReadAccountRate(t, account.ID), 1e-9,
		"the bound account must pick up the newly observed group ratio")

	// 4) Scheduler outbox has one account_changed event and the cache snapshot
	//    carries the new 0.90 multiplier.
	var outboxCount int
	require.NoError(t, integrationDB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM scheduler_outbox WHERE event_type = 'account_changed' AND account_id = $1`,
		account.ID).Scan(&outboxCount))
	require.GreaterOrEqual(t, outboxCount, 1, "a rate change must enqueue a scheduler outbox event")
	cache.mu.Lock()
	cached := cache.accounts[account.ID]
	cache.mu.Unlock()
	require.NotNil(t, cached, "the scheduler cache snapshot must be rewritten after the sync")
	require.NotNil(t, cached.RateMultiplier)
	require.InDelta(t, 0.90, *cached.RateMultiplier, 1e-9)

	// 5) Generation advanced to 2 and a stale duplicate is rejected without
	//    touching the stored state.
	require.NoError(t, integrationDB.QueryRowContext(ctx,
		`SELECT generation, lease_owner FROM upmon_refresh_leases WHERE channel_id=$1`,
		channel.ID).Scan(&leaseAfterRow, &leaseOwnerAfter))
	require.EqualValues(t, 2, leaseAfterRow)
	require.Equal(t, owner, leaseOwnerAfter, "persist must not clear the holder's lease")

	newRate2 := 0.11
	stale := &service.UpMonRefreshResult{
		ChannelID:  uint(channel.ID),
		LeaseOwner: owner, Generation: leaseGen,
		AttemptedAt: time.Now().UTC(),
		Rates: &service.UpMonGroupRatesResult{
			OverrideState: service.UpMonOverrideFreshEmpty,
			Groups: []service.UpMonGroupRate{{
				RemoteGroupID: *group.RemoteGroupID,
				Name:          group.Name,
				BaseRate:      &newRate2,
				EffectiveRate: &newRate2,
				RateSource:    service.UpMonRateSourceBaseDefault,
			}},
		},
		RatesOverrideFresh:   true,
		RatesOverrideTrusted: true,
	}
	appliedStale, storedStale, err := store.PersistRefresh(ctx, stale, leaseGen)
	require.NoError(t, err)
	require.False(t, appliedStale, "a superseded generation must not overwrite the newer state")
	require.EqualValues(t, 2, storedStale)
	require.InDelta(t, 0.90, upmonReadAccountRate(t, account.ID), 1e-9)
	afterStaleGroup, err := upmon.GetGroup(ctx, group.ID)
	require.NoError(t, err)
	require.True(t, afterStaleGroup.EffectiveBaseRatio.Equal(decimal.RequireFromString("0.9")),
		"a rejected result must not write the group ratio")

	// 6) A failed rate read keeps the last trusted ratio and records the error.
	require.NoError(t, lease.Release(ctx, uint(channel.ID), owner))
	gen, acquired, err := lease.Acquire(ctx, uint(channel.ID), owner, time.Minute)
	require.NoError(t, err)
	require.True(t, acquired)
	failResult := &service.UpMonRefreshResult{ChannelID: uint(channel.ID), Generation: gen, LeaseOwner: "other-owner", AttemptedAt: time.Now().UTC(), RatesError: "rates: upstream 503"}
	applied, _, err = store.PersistRefresh(ctx, failResult, gen)
	require.NoError(t, err)
	require.False(t, applied, "only the holder may persist")
	failResult.LeaseOwner = owner
	applied, _, err = store.PersistRefresh(ctx, failResult, gen)
	require.NoError(t, err)
	require.True(t, applied)
	afterFailGroup, err := upmon.GetGroup(ctx, group.ID)
	require.NoError(t, err)
	require.True(t, afterFailGroup.EffectiveBaseRatio.Equal(decimal.RequireFromString("0.9")),
		"a failed rates read must retain the last trusted ratio")
	var lastSuccessAfterFail *time.Time
	var lastErrorAfterFail string
	require.NoError(t, integrationDB.QueryRowContext(ctx,
		`SELECT last_success_at, last_error FROM upmon_channels WHERE id=$1`, channel.ID).
		Scan(&lastSuccessAfterFail, &lastErrorAfterFail))
	require.NotNil(t, lastSuccessAfterFail)
	require.True(t, lastSuccessAfterFail.Equal(firstSuccessAt),
		"a failed refresh must keep the previous last_success_at (%s != %s)", lastSuccessAfterFail, firstSuccessAt)
	require.Contains(t, lastErrorAfterFail, "rates")

	// 7) A cancelled result writes nothing and does not advance the generation.
	var genBeforeCancel int64
	require.NoError(t, integrationDB.QueryRowContext(ctx,
		`SELECT generation FROM upmon_refresh_leases WHERE channel_id=$1`, channel.ID).Scan(&genBeforeCancel))
	canceled := &service.UpMonRefreshResult{ChannelID: uint(channel.ID), Canceled: true}
	appliedCanceled, _, err := store.PersistRefresh(ctx, canceled, 1)
	require.NoError(t, err)
	require.False(t, appliedCanceled)
	var genAfterCancel int64
	require.NoError(t, integrationDB.QueryRowContext(ctx,
		`SELECT generation FROM upmon_refresh_leases WHERE channel_id=$1`, channel.ID).Scan(&genAfterCancel))
	require.Equal(t, genBeforeCancel, genAfterCancel, "a cancelled result must not advance the generation")

	// 8) Releasing the lease clears the holder without needing the old generation.
	require.NoError(t, lease.Release(ctx, uint(channel.ID), owner))
	var releasedOwner string
	require.NoError(t, integrationDB.QueryRowContext(ctx,
		`SELECT lease_owner FROM upmon_refresh_leases WHERE channel_id=$1`, channel.ID).Scan(&releasedOwner))
	require.Empty(t, releasedOwner)
}
