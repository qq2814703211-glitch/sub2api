//go:build integration

package repository

// L05 acceptance: the declaration snapshot written by a binding is the same
// source the quick-refresh projection (BuildUpstreamBillingRateSnapshotItems)
// reads; a bound account of a non-API-key type still carries it (the old
// "API-key only" limit must not erase it); the declared value matches the
// applied rate, so sort order and ETag built on the list payload move with it;
// and a stale probe can no longer overwrite a bound account's snapshot or rate.
//
// Run:
//   go test -tags=integration -p 1 -count=1 -v -run '^TestGC320L05$' ./internal/repository

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

func TestGC320L05(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
	upmon := NewUpstreamMonitorRepository(integrationDB)
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())

	channel := upmonBindingTestChannel(t, upmon, suffix)
	group := upmonBindingTestGroup(t, upmon, channel.ID, "primary", "0.4", true)

	// Bind an API-key account and a non-API-key (oauth) account: the new read
	// path must apply to every bindable local upstream account, not only keys.
	apiKeyAccount := upmonBindingTestAccount(t, client, "bind-l05-key-"+suffix, 1.0, nil)
	oauthAccount := upmonBindingTestAccountWithType(t, client, "bind-l05-oauth-"+suffix, service.AccountTypeOAuth, 1.0, nil)

	for _, id := range []int64{apiKeyAccount.ID, oauthAccount.ID} {
		loaded := upmonLoadAccountForEdit(t, repo, id)
		require.NoError(t, repo.UpdateWithAccountBillingSettings(ctx, loaded, service.AccountBillingSettingsUpdate{
			Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{
				GroupID: group.ID, Revision: group.Revision,
			}},
		}))
		require.InDelta(t, 0.4, upmonReadAccountRate(t, id), 1e-9)
	}

	accounts, _, err := repo.ListWithFilters(ctx,
		pagination.PaginationParams{Page: 1, PageSize: 50, SortBy: "name", SortOrder: "asc"},
		"", "", "", "bind-l05-", 0, "")
	require.NoError(t, err)
	require.NotEmpty(t, accounts)

	items := service.BuildUpstreamBillingRateSnapshotItems(accounts)
	byID := make(map[int64]*service.UpstreamBillingProbeSnapshot, len(items))
	for _, item := range items {
		byID[item.AccountID] = item.Snapshot
	}
	for _, id := range []int64{apiKeyAccount.ID, oauthAccount.ID} {
		snapshot := byID[id]
		require.NotNil(t, snapshot, "a bound non-API-key account must still carry its declaration snapshot")
		declared, ok := snapshot.Data["resolved_rate_multiplier"].(float64)
		require.True(t, ok, "declared multiplier is readable from the same source")
		require.InDelta(t, 0.4, declared, 1e-9)
		require.Equal(t, service.UpstreamBillingProbeStatusOK, snapshot.Status)
	}

	// The quick-refresh payload is deterministic for unchanged data (so the
	// ETag built on it is stable).
	first, err := json.Marshal(items)
	require.NoError(t, err)
	again, err := json.Marshal(service.BuildUpstreamBillingRateSnapshotItems(accounts))
	require.NoError(t, err)
	require.JSONEq(t, string(first), string(again))

	// A stale probe must not overwrite a bound account's snapshot or rate.
	probeSnapshot := &service.UpstreamBillingProbeSnapshot{
		Status: service.UpstreamBillingProbeStatusOK,
		Data: map[string]any{
			"billing_scope":            "token",
			"resolved_rate_multiplier": 9.0,
			"peak_rate_enabled":        false,
		},
		LastAttemptAt: time.Now().UTC(),
		NextProbeAt:   time.Now().UTC().Add(time.Hour),
	}
	loaded := upmonLoadAccountForEdit(t, repo, apiKeyAccount.ID)
	require.NoError(t, repo.UpdateUpstreamBillingProbeSnapshot(ctx, loaded, probeSnapshot, ptrFloat(9.0), service.BillingGroupInfo{}),
		"a stale probe is a no-op, not a retryable failure")
	require.InDelta(t, 0.4, upmonReadAccountRate(t, apiKeyAccount.ID), 1e-9,
		"the stale probe value never lands on the bound account")
	refreshed, _, err := repo.ListWithFilters(ctx,
		pagination.PaginationParams{Page: 1, PageSize: 50, SortBy: "name", SortOrder: "asc"},
		"", "", "", "bind-l05-", 0, "")
	require.NoError(t, err)
	for _, item := range service.BuildUpstreamBillingRateSnapshotItems(refreshed) {
		if item.AccountID != apiKeyAccount.ID {
			continue
		}
		require.NotNil(t, item.Snapshot)
		declared, ok := item.Snapshot.Data["resolved_rate_multiplier"].(float64)
		require.True(t, ok)
		require.InDelta(t, 0.4, declared, 1e-9, "the declaration snapshot still reports the binding baseline, not the stale probe")
	}
}

func upmonBindingTestAccountWithType(t *testing.T, client *dbent.Client, name, accountType string, rate float64, extra map[string]any) *service.Account {
	t.Helper()
	ctx := context.Background()
	created, err := client.Account.Create().
		SetName(name).
		SetPlatform(service.PlatformAnthropic).
		SetType(accountType).
		SetStatus(service.StatusActive).
		SetSchedulable(true).
		SetConcurrency(3).
		SetPriority(50).
		SetRateMultiplier(rate).
		SetCredentials(map[string]any{"access_token": "***" + name}).
		SetExtra(extra).
		Save(ctx)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = integrationDB.ExecContext(context.Background(), "DELETE FROM scheduler_outbox WHERE account_id = $1", created.ID)
		_, _ = integrationDB.ExecContext(context.Background(), "DELETE FROM accounts WHERE id = $1", created.ID)
	})
	return &service.Account{ID: created.ID, Name: created.Name}
}

func ptrFloat(v float64) *float64 { return &v }
