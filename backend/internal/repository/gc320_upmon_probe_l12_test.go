//go:build integration

package repository

// L12 (GloryCode 0.3.20, lane up-bind-fix): the remaining seam of a late
// billing-probe result that crosses a binding generation.
//
// The probe's write path already excludes a bound account twice: an active
// binding makes the write a no-op, and the UPDATE carries NOT EXISTS over
// upmon_bindings(ended_at IS NULL). What that does not cover is a probe that
// resolved before a full bind -> unbind cycle: at write time there is no active
// binding again, and an account that had no probe snapshot before the cycle has
// its extra restored to the same bytes, so the snapshot CAS cannot see the
// cycle. The stale probe's rate must still not land.
//
// Run:
//   go test -tags=integration -p 1 -count=1 -v -run '^TestGC320L12' ./internal/repository

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

func TestGC320L12LateProbeAcrossBindUnbindCycle(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
	upmon := NewUpstreamMonitorRepository(integrationDB)
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())

	channel := upmonBindingTestChannel(t, upmon, suffix)
	group := upmonBindingTestGroup(t, upmon, channel.ID, "primary", "0.4", true)

	// A never-probed account: probe + rate sync enabled, no probe snapshot yet.
	account := upmonBindingTestAccount(t, client, "bind-l12-"+suffix, 1.0, map[string]any{
		service.UpstreamBillingProbeEnabledExtraKey:    true,
		service.UpstreamBillingRateSyncEnabledExtraKey: true,
	})

	// The probe loads the account and stamps its attempt time, then its network
	// round-trip is long. probeLoadedAccount takes that timestamp before the
	// fetch, so it is what the snapshot carries when the result lands.
	loadedForProbe := upmonLoadAccountForEdit(t, repo, account.ID)
	attemptAt := time.Now().UTC()

	// During that round-trip the operator binds and unbinds the account.
	bound := upmonLoadAccountForEdit(t, repo, account.ID)
	require.NoError(t, repo.UpdateWithAccountBillingSettings(ctx, bound, service.AccountBillingSettingsUpdate{
		Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{
			GroupID: group.ID, Revision: group.Revision,
		}},
	}))
	unbound := upmonLoadAccountForEdit(t, repo, account.ID)
	require.NoError(t, repo.UpdateWithAccountBillingSettings(ctx, unbound, service.AccountBillingSettingsUpdate{
		Binding: &service.UpstreamMonitorBindingUpdate{Unbind: true},
	}))
	require.InDelta(t, 1.0, upmonReadAccountRate(t, account.ID), 1e-9, "unbind restores the pre-binding rate")

	// Now the stale probe lands with the pre-binding rate it computed.
	stale := 0.9
	err := repo.UpdateUpstreamBillingProbeSnapshot(ctx, loadedForProbe,
		&service.UpstreamBillingProbeSnapshot{
			Status:        service.UpstreamBillingProbeStatusOK,
			LastAttemptAt: attemptAt,
		},
		&stale, service.BillingGroupInfo{})
	require.NoError(t, err)
	require.InDelta(t, 1.0, upmonReadAccountRate(t, account.ID), 1e-9,
		"a probe that resolved before a bind->unbind cycle must not write its rate afterwards")

	// A new attempt after unbinding can use the preserved legacy settings.
	freshAccount := upmonLoadAccountForEdit(t, repo, account.ID)
	require.NoError(t, repo.UpdateUpstreamBillingProbeSnapshot(ctx, freshAccount, &service.UpstreamBillingProbeSnapshot{
		Status:        service.UpstreamBillingProbeStatusOK,
		LastAttemptAt: time.Now().UTC(),
	}, &stale, service.BillingGroupInfo{}))
	require.InDelta(t, 0.9, upmonReadAccountRate(t, account.ID), 1e-9)
}
