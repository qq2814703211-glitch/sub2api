//go:build integration

package repository

// L-segment acceptance for pinned-group binding, the single rate writer and
// binding-version cost attribution (GloryCode 0.3.20, lane up-bind).
//
// Run:
//   SUB2API_TEST_POSTGRES_DSN=... SUB2API_TEST_REDIS_ADDR=... \
//   GOMAXPROCS=2 go test -tags=integration -p 1 -count=1 -v -run '^TestGC320L[0-9]+$' ./internal/repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// ---------------------------------------------------------------------------
// fixtures
// ---------------------------------------------------------------------------

func upmonBindingTestChannel(t *testing.T, repo *UpstreamMonitorRepository, suffix string) *UpmonChannel {
	t.Helper()
	ch, err := repo.CreateChannel(context.Background(), UpmonChannelInput{
		Type:     "sub2api",
		Name:     fmt.Sprintf("bind-channel-%s", suffix),
		SiteURL:  fmt.Sprintf("https://bind-%s.example.test", suffix),
		Username: "ops-" + suffix,
		Timezone: "Asia/Shanghai",
		Currency: "USD",
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = integrationDB.ExecContext(context.Background(), "DELETE FROM upmon_channels WHERE id = $1", ch.ID)
	})
	return ch
}

func upmonBindingTestGroup(t *testing.T, repo *UpstreamMonitorRepository, channelID int64, name, ratio string, pinned bool) *UpmonGroup {
	t.Helper()
	ctx := context.Background()
	base, err := decimal.NewFromString(ratio)
	require.NoError(t, err)
	remoteID := time.Now().UnixNano()
	g, err := repo.UpsertRemoteGroup(ctx, UpmonGroupUpsert{
		ChannelID:          channelID,
		RemoteGroupID:      &remoteID,
		Name:               name,
		Description:        name + " group",
		RawRatio:           &base,
		EffectiveBaseRatio: &base,
		RateSource:         UpmonRateSourceImportSnapshot,
		ObservedAt:         time.Now().UTC(),
		SourceSystem:       upmonImportSourceSystem,
	})
	require.NoError(t, err)
	if pinned {
		g, err = repo.SetGroupPinned(ctx, g.ID, true, nil)
		require.NoError(t, err)
		require.True(t, g.Pinned)
	}
	return g
}

func upmonBindingTestAccount(t *testing.T, client *dbent.Client, name string, rate float64, extra map[string]any) *service.Account {
	t.Helper()
	ctx := context.Background()
	create := client.Account.Create().
		SetName(name).
		SetPlatform(service.PlatformAnthropic).
		SetType(service.AccountTypeAPIKey).
		SetStatus(service.StatusActive).
		SetSchedulable(true).
		SetConcurrency(3).
		SetPriority(50).
		SetRateMultiplier(rate).
		SetCredentials(map[string]any{"api_key": "sk-synthetic-" + name, "base_url": "https://relay.example.test"}).
		SetExtra(extra)
	created, err := create.Save(ctx)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = integrationDB.ExecContext(context.Background(), "DELETE FROM scheduler_outbox WHERE account_id = $1", created.ID)
		_, _ = integrationDB.ExecContext(context.Background(), "DELETE FROM accounts WHERE id = $1", created.ID)
	})
	return &service.Account{ID: created.ID, Name: created.Name}
}

func upmonBindingProbeExtra(enabled, rateSync bool) map[string]any {
	return map[string]any{
		service.UpstreamBillingProbeEnabledExtraKey:    enabled,
		service.UpstreamBillingRateSyncEnabledExtraKey: rateSync,
	}
}

func upmonReadAccountRate(t *testing.T, accountID int64) float64 {
	t.Helper()
	var rate float64
	require.NoError(t, integrationDB.QueryRowContext(context.Background(),
		`SELECT rate_multiplier::float8 FROM accounts WHERE id = $1`, accountID).Scan(&rate))
	return rate
}

func upmonReadAccountExtra(t *testing.T, accountID int64) map[string]any {
	t.Helper()
	var raw []byte
	require.NoError(t, integrationDB.QueryRowContext(context.Background(),
		`SELECT COALESCE(extra, '{}'::jsonb) FROM accounts WHERE id = $1`, accountID).Scan(&raw))
	out := map[string]any{}
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

func upmonReadActiveBinding(t *testing.T, accountID int64) (id int64, groupID int64, ok bool) {
	t.Helper()
	err := integrationDB.QueryRowContext(context.Background(),
		`SELECT id, group_id FROM upmon_bindings WHERE account_id = $1 AND ended_at IS NULL`, accountID).Scan(&id, &groupID)
	if err == sql.ErrNoRows {
		return 0, 0, false
	}
	require.NoError(t, err)
	return id, groupID, true
}

func upmonCountBindings(t *testing.T, accountID int64) int {
	t.Helper()
	var n int
	require.NoError(t, integrationDB.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM upmon_bindings WHERE account_id = $1`, accountID).Scan(&n))
	return n
}

func upmonLoadAccountForEdit(t *testing.T, repo *accountRepository, accountID int64) *service.Account {
	t.Helper()
	loaded, err := repo.GetByID(context.Background(), accountID)
	require.NoError(t, err)
	return loaded
}

// ---------------------------------------------------------------------------
// L01 · 表+户 — tri-state field, pre-commit re-validation, unrelated accounts
// untouched, un-pinned group refuses a new binding.
// ---------------------------------------------------------------------------

func TestGC320L01(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
	upmon := NewUpstreamMonitorRepository(integrationDB)
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())

	channel := upmonBindingTestChannel(t, upmon, suffix)
	group := upmonBindingTestGroup(t, upmon, channel.ID, "primary", "0.4", true)
	account := upmonBindingTestAccount(t, client, "bind-l01-"+suffix, 1.0, upmonBindingProbeExtra(true, true))
	bystander := upmonBindingTestAccount(t, client, "bind-l01-bystander-"+suffix, 1.0, nil)

	// Effective pinned group can be bound; the binding and the verified base rate
	// land in the same account-edit transaction.
	loaded := upmonLoadAccountForEdit(t, repo, account.ID)
	err := repo.UpdateWithAccountBillingSettings(ctx, loaded, service.AccountBillingSettingsUpdate{
		Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{
			GroupID: group.ID, Revision: group.Revision,
		}},
	})
	require.NoError(t, err, "binding an active pinned group must succeed")

	bindingID, boundGroup, bound := upmonReadActiveBinding(t, account.ID)
	require.True(t, bound, "an active binding row must exist after the edit")
	require.Equal(t, group.ID, boundGroup)
	require.InDelta(t, 0.4, upmonReadAccountRate(t, account.ID), 1e-9, "bound account takes the verified base rate")

	// Un-pinning bumps the group revision and removes it from the add list.
	_, err = upmon.SetGroupPinned(ctx, group.ID, false, nil)
	require.NoError(t, err)

	// Submitting the new binding with the revision read before the un-pin must be
	// rejected, and nothing may move: the account rate keeps its last trusted
	// value and the existing binding stays open on the same group.
	loaded = upmonLoadAccountForEdit(t, repo, account.ID)
	err = repo.UpdateWithAccountBillingSettings(ctx, loaded, service.AccountBillingSettingsUpdate{
		Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{
			GroupID: group.ID, Revision: group.Revision - 1,
		}},
	})
	require.Error(t, err, "a stale revision against an un-pinned group must be refused")
	require.ErrorIs(t, err, service.ErrUpstreamMonitorGroupNotBindable)

	afterID, afterGroup, stillBound := upmonReadActiveBinding(t, account.ID)
	require.True(t, stillBound, "the existing binding must survive a rejected edit")
	require.Equal(t, bindingID, afterID, "the rejected edit must not replace the binding row")
	require.Equal(t, group.ID, afterGroup)
	require.InDelta(t, 0.4, upmonReadAccountRate(t, account.ID), 1e-9, "a rejected edit must not touch the account rate")
	require.Equal(t, 1, upmonCountBindings(t, account.ID), "a rejected edit must not append binding history")

	// An unrelated account is never re-validated or re-priced by this edit.
	require.InDelta(t, 1.0, upmonReadAccountRate(t, bystander.ID), 1e-9)
	_, _, bystanderBound := upmonReadActiveBinding(t, bystander.ID)
	require.False(t, bystanderBound, "unrelated accounts must not gain a binding")
}

// ---------------------------------------------------------------------------
// L02 · 原+绑 — binding and base rate commit once; a mid-transaction failure
// leaves neither behind, and the previous manual value stays readable for an
// explicit later unbind.
// ---------------------------------------------------------------------------

func TestGC320L02(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
	upmon := NewUpstreamMonitorRepository(integrationDB)
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())

	channel := upmonBindingTestChannel(t, upmon, suffix)
	group := upmonBindingTestGroup(t, upmon, channel.ID, "primary", "0.4", true)
	foreignChannel := upmonBindingTestChannel(t, upmon, suffix+"-foreign")
	foreignKey, err := upmon.UpsertRemoteKey(ctx, UpmonRemoteKeyInput{
		ChannelID:   foreignChannel.ID,
		SourceKey:   "fk-" + suffix,
		RemoteKeyID: "77",
		Name:        "foreign",
		MaskedRef:   "sk-***77",
	})
	require.NoError(t, err)

	account := upmonBindingTestAccount(t, client, "bind-l02-"+suffix, 1.0, upmonBindingProbeExtra(true, true))

	// A remote key that belongs to another channel fails validation after the
	// binding was resolved but before anything is written.
	loaded := upmonLoadAccountForEdit(t, repo, account.ID)
	err = repo.UpdateWithAccountBillingSettings(ctx, loaded, service.AccountBillingSettingsUpdate{
		Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{
			GroupID:      group.ID,
			RemoteKeyRef: fmt.Sprintf("%d", foreignKey.ID),
			Revision:     group.Revision,
		}},
	})
	require.Error(t, err)
	require.ErrorIs(t, err, service.ErrUpstreamMonitorRemoteKeyForeign)

	require.InDelta(t, 1.0, upmonReadAccountRate(t, account.ID), 1e-9, "failed edit must not write the binding rate")
	require.Equal(t, 0, upmonCountBindings(t, account.ID), "failed edit must not persist a binding row")
	_, _, bound := upmonReadActiveBinding(t, account.ID)
	require.False(t, bound)

	// The successful edit records the previous manual value so an explicit
	// unbind can restore exactly what the operator had configured.
	loaded = upmonLoadAccountForEdit(t, repo, account.ID)
	require.NoError(t, repo.UpdateWithAccountBillingSettings(ctx, loaded, service.AccountBillingSettingsUpdate{
		Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{GroupID: group.ID, Revision: group.Revision}},
	}))
	require.InDelta(t, 0.4, upmonReadAccountRate(t, account.ID), 1e-9)

	var prior float64
	var priorSource string
	require.NoError(t, integrationDB.QueryRowContext(ctx,
		`SELECT prior_rate_multiplier::float8, prior_rate_source FROM upmon_bindings
		 WHERE account_id = $1 AND ended_at IS NULL`, account.ID).Scan(&prior, &priorSource))
	require.InDelta(t, 1.0, prior, 1e-9, "the pre-binding manual rate is kept for an explicit unbind")
	require.NotEmpty(t, priorSource)

	// Omitting the field keeps the current binding rather than silently
	// treating an absent field as an unbind.
	loaded = upmonLoadAccountForEdit(t, repo, account.ID)
	require.NoError(t, repo.UpdateWithAccountBillingSettings(ctx, loaded, service.AccountBillingSettingsUpdate{SetNotes: true}))
	bindingID, _, stillBound := upmonReadActiveBinding(t, account.ID)
	require.True(t, stillBound, "an edit without the binding field must keep the binding")
	require.NotZero(t, bindingID)
	require.InDelta(t, 0.4, upmonReadAccountRate(t, account.ID), 1e-9)
}

// ---------------------------------------------------------------------------
// L04 · 原+探 — an old probe may not write the rate of a bound account;
// unbound accounts keep the previous behaviour.
// ---------------------------------------------------------------------------

func TestGC320L04(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
	upmon := NewUpstreamMonitorRepository(integrationDB)
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())

	channel := upmonBindingTestChannel(t, upmon, suffix)
	group := upmonBindingTestGroup(t, upmon, channel.ID, "primary", "0.4", true)
	bound := upmonBindingTestAccount(t, client, "bind-l04-bound-"+suffix, 1.0, upmonBindingProbeExtra(true, true))
	free := upmonBindingTestAccount(t, client, "bind-l04-free-"+suffix, 1.0, upmonBindingProbeExtra(true, true))

	loaded := upmonLoadAccountForEdit(t, repo, bound.ID)
	require.NoError(t, repo.UpdateWithAccountBillingSettings(ctx, loaded, service.AccountBillingSettingsUpdate{
		Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{GroupID: group.ID, Revision: group.Revision}},
	}))
	require.InDelta(t, 0.4, upmonReadAccountRate(t, bound.ID), 1e-9)

	// A probe that resolved before the rebind carries a stale rate. It may store
	// its observation, but the binding remains the only writer of the account
	// rate, so the stale value must not land.
	stale := 0.9
	loadedBound := upmonLoadAccountForEdit(t, repo, bound.ID)
	require.NoError(t, repo.UpdateUpstreamBillingProbeSnapshot(ctx, loadedBound,
		&service.UpstreamBillingProbeSnapshot{Status: service.UpstreamBillingProbeStatusOK, LastAttemptAt: time.Now().UTC()},
		&stale, service.BillingGroupInfo{}))
	require.InDelta(t, 0.4, upmonReadAccountRate(t, bound.ID), 1e-9, "a bound account's rate is owned by the binding")
	require.NotNil(t, upmonReadAccountExtra(t, bound.ID)[service.UpstreamBillingProbeExtraKey],
		"the binding's declaration snapshot stays the only content")

	// Unbound accounts keep exactly the previous write-back behaviour.
	loadedFree := upmonLoadAccountForEdit(t, repo, free.ID)
	require.NoError(t, repo.UpdateUpstreamBillingProbeSnapshot(ctx, loadedFree,
		&service.UpstreamBillingProbeSnapshot{Status: service.UpstreamBillingProbeStatusOK, LastAttemptAt: time.Now().UTC()},
		&stale, service.BillingGroupInfo{}))
	require.InDelta(t, 0.9, upmonReadAccountRate(t, free.ID), 1e-9, "unbound accounts keep the automatic write-back")
}
