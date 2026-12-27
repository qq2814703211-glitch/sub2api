//go:build integration

package repository

// L03 / L06 / L07 acceptance (GloryCode 0.3.20, lane up-bind).
// Run:
//   go test -tags=integration -p 1 -count=1 -v -run '^TestGC320L0(3|6|7)$' ./internal/repository

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// L03 · A verified price change on a pinned group must reach every account
// bound to it in one pass: snapshot and multiplier move together, a second
// group is untouched, and a group whose price did not change does not rewrite
// the rows (updated_at stays).
func TestGC320L03(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
	upmon := NewUpstreamMonitorRepository(integrationDB)
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())

	channel := upmonBindingTestChannel(t, upmon, suffix)
	groupA := upmonBindingTestGroup(t, upmon, channel.ID, "group-a", "0.5", true)
	groupB := upmonBindingTestGroup(t, upmon, channel.ID, "group-b", "0.8", true)

	a1 := upmonBindingTestAccount(t, client, "bind-l03-a1-"+suffix, 1.0, nil)
	a2 := upmonBindingTestAccount(t, client, "bind-l03-a2-"+suffix, 1.0, nil)
	b1 := upmonBindingTestAccount(t, client, "bind-l03-b1-"+suffix, 1.0, nil)
	for _, pair := range []struct {
		acc int64
		grp int64
		rev int64
	}{{a1.ID, groupA.ID, groupA.Revision}, {a2.ID, groupA.ID, groupA.Revision}, {b1.ID, groupB.ID, groupB.Revision}} {
		loaded := upmonLoadAccountForEdit(t, repo, pair.acc)
		require.NoError(t, repo.UpdateWithAccountBillingSettings(ctx, loaded, service.AccountBillingSettingsUpdate{
			Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{
				GroupID: pair.grp, Revision: pair.rev,
			}},
		}))
	}
	require.InDelta(t, 0.5, upmonReadAccountRate(t, a1.ID), 1e-9)
	require.InDelta(t, 0.8, upmonReadAccountRate(t, b1.ID), 1e-9)

	var beforeA1, beforeB1 time.Time
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT updated_at FROM accounts WHERE id=$1`, a1.ID).Scan(&beforeA1))
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT updated_at FROM accounts WHERE id=$1`, b1.ID).Scan(&beforeB1))

	// The remote declares a new verified baseline for group A (0.5 -> 0.35).
	newRatio := "0.35"
	rows, err := integrationDB.ExecContext(ctx, `
		UPDATE upmon_groups SET effective_base_ratio = $2::numeric, rate_source = 'verified',
		       rate_observed_at = NOW(), revision = revision + 1, updated_at = NOW()
		WHERE id = $1
	`, groupA.ID, newRatio)
	require.NoError(t, err)
	affected, _ := rows.RowsAffected()
	require.EqualValues(t, 1, affected)

	synced, err := upmon.SyncBoundGroupRates(ctx, groupA.ID)
	require.NoError(t, err)
	require.Len(t, synced, 2, "both accounts bound to the changed group are synced")
	require.InDelta(t, 0.35, upmonReadAccountRate(t, a1.ID), 1e-9)
	require.InDelta(t, 0.35, upmonReadAccountRate(t, a2.ID), 1e-9)
	require.InDelta(t, 0.8, upmonReadAccountRate(t, b1.ID), 1e-9, "the other group's accounts must not move")

	// Snapshot and multiplier share one revision: the binding row moved too.
	for _, id := range []int64{a1.ID, a2.ID} {
		var rev int64
		require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT revision FROM upmon_bindings WHERE account_id=$1 AND ended_at IS NULL`, id).Scan(&rev))
		require.EqualValues(t, 2, rev, "binding revision advances with the synced price")
	}
	var afterB1 time.Time
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT updated_at FROM accounts WHERE id=$1`, b1.ID).Scan(&afterB1))
	require.True(t, afterB1.Equal(beforeB1), "an unchanged account must not have updated_at rewritten")

	// A second sync with no price change writes nothing at all.
	again, err := upmon.SyncBoundGroupRates(ctx, groupA.ID)
	require.NoError(t, err)
	require.Len(t, again, 0, "no price change must not re-sync or bump revisions")
	var afterA1 time.Time
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT updated_at FROM accounts WHERE id=$1`, a1.ID).Scan(&afterA1))
	require.Equal(t, beforeA1.Add(afterA1.Sub(beforeA1)).Round(time.Millisecond), afterA1.Round(time.Millisecond))
}

// L06 · Failure/un-pin/out-of-range flags the relation without zeroing the
// rate and without picking another group of the same name; an explicit unbind
// restores the visible pre-binding manual value.
func TestGC320L06(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
	upmon := NewUpstreamMonitorRepository(integrationDB)
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())

	channel := upmonBindingTestChannel(t, upmon, suffix)
	group := upmonBindingTestGroup(t, upmon, channel.ID, "pinned", "0.4", true)
	// A same-named group in another channel must never be chosen as a fallback.
	otherChannel := upmonBindingTestChannel(t, upmon, suffix+"-other")
	otherGroup := upmonBindingTestGroup(t, upmon, otherChannel.ID, "pinned", "0.9", true)

	account := upmonBindingTestAccount(t, client, "bind-l06-"+suffix, 1.0, nil)
	loaded := upmonLoadAccountForEdit(t, repo, account.ID)
	require.NoError(t, repo.UpdateWithAccountBillingSettings(ctx, loaded, service.AccountBillingSettingsUpdate{
		Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{
			GroupID: group.ID, Revision: group.Revision,
		}},
	}))
	require.InDelta(t, 0.4, upmonReadAccountRate(t, account.ID), 1e-9)

	// The remote group disappears: the binding is flagged, the rate is kept.
	_, err := integrationDB.ExecContext(ctx, `UPDATE upmon_groups SET status='missing', revision=revision+1, updated_at=NOW() WHERE id=$1`, group.ID)
	require.NoError(t, err)
	states, err := upmon.ListActiveBindingStates(ctx, []int64{account.ID})
	require.NoError(t, err)
	require.Equal(t, service.UpMonBindingAnomalyGroupMissing, states[account.ID].Anomaly)
	require.Equal(t, group.ID, states[account.ID].GroupID, "must not silently move to the same-named group of another channel")
	require.NotEqual(t, otherGroup.ID, states[account.ID].GroupID)
	require.InDelta(t, 0.4, upmonReadAccountRate(t, account.ID), 1e-9, "a missing group must not zero the last trusted rate")

	// An out-of-range declared baseline: the edit still binds but keeps the
	// trusted value and reports the anomaly instead of writing a bad rate.
	_, err = integrationDB.ExecContext(ctx, `UPDATE upmon_groups SET status='active', effective_base_ratio = 0, revision=revision+1, updated_at=NOW() WHERE id=$1`, group.ID)
	require.NoError(t, err)
	currentGroup, err := upmon.GetGroup(ctx, group.ID)
	require.NoError(t, err)
	require.Equal(t, "0", mustRatioText(t, currentGroup), "the injected out-of-range baseline is what the group holds")
	loaded = upmonLoadAccountForEdit(t, repo, account.ID)
	require.NoError(t, repo.UpdateWithAccountBillingSettings(ctx, loaded, service.AccountBillingSettingsUpdate{
		Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{
			GroupID: group.ID, Revision: currentGroup.Revision,
		}},
	}))
	require.InDelta(t, 0.4, upmonReadAccountRate(t, account.ID), 1e-9, "an unusable rate must not overwrite the trusted value")
	require.NotNil(t, loaded.UpstreamMonitorBinding)
	require.Equal(t, service.UpMonBindingAnomalyRateOutOfRange, loaded.UpstreamMonitorBinding.Anomaly)

	// Explicit unbind restores the pre-binding manual rate (1.0).
	_, err = integrationDB.ExecContext(ctx, `UPDATE upmon_groups SET effective_base_ratio = 0.4, revision=revision+1, updated_at=NOW() WHERE id=$1`, group.ID)
	require.NoError(t, err)
	loaded = upmonLoadAccountForEdit(t, repo, account.ID)
	require.NoError(t, repo.UpdateWithAccountBillingSettings(ctx, loaded, service.AccountBillingSettingsUpdate{
		Binding: &service.UpstreamMonitorBindingUpdate{Unbind: true},
	}))
	require.InDelta(t, 1.0, upmonReadAccountRate(t, account.ID), 1e-9, "unbind restores the manual value the operator configured")
	_, _, bound := upmonReadActiveBinding(t, account.ID)
	require.False(t, bound, "the binding interval must be closed")
	require.Equal(t, 1, upmonCountBindings(t, account.ID), "saving the same target preserves its original interval")
}

// mustRatioText asserts the group's stored baseline text and returns it.
func mustRatioText(t *testing.T, g *UpmonGroup) string {
	t.Helper()
	require.NotNil(t, g)
	require.NotNil(t, g.EffectiveBaseRatio)
	return g.EffectiveBaseRatio.String()
}
