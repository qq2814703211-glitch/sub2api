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
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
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
// untouched, stale revisions are rejected even on unpinned groups.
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

	// Unpinning changes the sort order and bumps the group revision.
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
	require.ErrorIs(t, err, service.ErrUpstreamMonitorRevisionConflict)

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

func TestUpmonBindingRestoresManualRate(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
	upmon := NewUpstreamMonitorRepository(integrationDB)
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	channel := upmonBindingTestChannel(t, upmon, suffix)
	group := upmonBindingTestGroup(t, upmon, channel.ID, "primary", "0.4", true)
	for _, rate := range []struct {
		name  string
		value float64
	}{
		{"zero", 0},
		{"above-automatic-limit", 250.1234},
		{"column-maximum", 999999.9999},
	} {
		t.Run(rate.name, func(t *testing.T) {
			account := upmonBindingTestAccount(t, client, "bind-restore-"+rate.name+"-"+suffix, rate.value, nil)
			loaded := upmonLoadAccountForEdit(t, repo, account.ID)
			require.NoError(t, repo.UpdateWithAccountBillingSettings(ctx, loaded, service.AccountBillingSettingsUpdate{
				Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{
					GroupID: group.ID, Revision: group.Revision,
				}},
			}))
			loaded = upmonLoadAccountForEdit(t, repo, account.ID)
			require.NotNil(t, loaded.UpstreamMonitorBinding)
			require.NotNil(t, loaded.UpstreamMonitorBinding.PriorRate)
			require.Equal(t, rate.value, *loaded.UpstreamMonitorBinding.PriorRate)
			require.Equal(t, 0.4, upmonReadAccountRate(t, account.ID))
			require.NoError(t, repo.UpdateWithAccountBillingSettings(ctx, loaded, service.AccountBillingSettingsUpdate{
				Binding: &service.UpstreamMonitorBindingUpdate{Unbind: true},
			}))
			require.Equal(t, rate.value, upmonReadAccountRate(t, account.ID))
			require.Nil(t, upmonLoadAccountForEdit(t, repo, account.ID).UpstreamMonitorBinding)
		})
	}
}

func TestUpmonBindingKeepsIntervalForSameTarget(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
	upmon := NewUpstreamMonitorRepository(integrationDB)
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	channel := upmonBindingTestChannel(t, upmon, suffix)
	group := upmonBindingTestGroup(t, upmon, channel.ID, "primary", "0.4", true)
	key, err := upmon.UpsertRemoteKey(ctx, UpmonRemoteKeyInput{
		ChannelID: channel.ID, SourceKey: "remote:77", RemoteKeyID: "77", Name: "key", MaskedRef: "***7777",
	})
	require.NoError(t, err)
	account := upmonBindingTestAccount(t, client, "bind-repeat-"+suffix, 1.2, nil)
	bind := func(revision int64, keyRef string) error {
		return repo.UpdateWithAccountBillingSettings(ctx, upmonLoadAccountForEdit(t, repo, account.ID), service.AccountBillingSettingsUpdate{
			Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{
				GroupID: group.ID, Revision: revision, RemoteKeyRef: keyRef,
			}},
		})
	}
	require.NoError(t, bind(group.Revision, fmt.Sprintf("local:%d", key.ID)))
	first, err := upmon.GetActiveBinding(ctx, account.ID)
	require.NoError(t, err)
	require.NotNil(t, first)
	require.NoError(t, bind(group.Revision, key.MaskedRef))
	same, err := upmon.GetActiveBinding(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, first, same)
	require.Equal(t, 1, upmonCountBindings(t, account.ID))

	_, err = integrationDB.ExecContext(ctx, `UPDATE upmon_groups SET effective_base_ratio=0.6, revision=revision+1 WHERE id=$1`, group.ID)
	require.NoError(t, err)
	require.ErrorIs(t, bind(group.Revision, key.MaskedRef), service.ErrUpstreamMonitorRevisionConflict)
	require.NoError(t, bind(group.Revision+1, key.MaskedRef))
	repriced, err := upmon.GetActiveBinding(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, first.ID, repriced.ID)
	require.Equal(t, first.Revision+1, repriced.Revision)
	require.Equal(t, 0.6, upmonReadAccountRate(t, account.ID))
	require.Equal(t, 1, upmonCountBindings(t, account.ID))

	require.NoError(t, bind(group.Revision+1, ""))
	withoutKey, err := upmon.GetActiveBinding(ctx, account.ID)
	require.NoError(t, err)
	require.NotEqual(t, first.ID, withoutKey.ID)
	require.Nil(t, withoutKey.RemoteKeyID)
	require.Equal(t, 2, upmonCountBindings(t, account.ID))
}

func TestUpmonBindingReadbackReportsRateAndKeyAnomalies(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
	upmon := NewUpstreamMonitorRepository(integrationDB)
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	channel := upmonBindingTestChannel(t, upmon, suffix)
	group := upmonBindingTestGroup(t, upmon, channel.ID, "primary", "0.4", true)
	key, err := upmon.UpsertRemoteKey(ctx, UpmonRemoteKeyInput{
		ChannelID: channel.ID, SourceKey: "remote:90", RemoteKeyID: "90", Name: "key", MaskedRef: "***0090",
	})
	require.NoError(t, err)
	account := upmonBindingTestAccount(t, client, "bind-anomaly-"+suffix, 1.2, nil)
	loaded := upmonLoadAccountForEdit(t, repo, account.ID)
	require.NoError(t, repo.UpdateWithAccountBillingSettings(ctx, loaded, service.AccountBillingSettingsUpdate{
		Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{
			GroupID: group.ID, Revision: group.Revision, RemoteKeyRef: fmt.Sprintf("local:%d", key.ID),
		}},
	}))
	assertAnomaly := func(want string) {
		t.Helper()
		states, err := upmon.ListActiveBindingStates(ctx, []int64{account.ID})
		require.NoError(t, err)
		state, ok := states[account.ID]
		require.True(t, ok)
		require.Equal(t, want, state.Anomaly)
		require.NotNil(t, state.RateApplied)
		require.Equal(t, 0.4, *state.RateApplied)
		require.Equal(t, &state, upmonLoadAccountForEdit(t, repo, account.ID).UpstreamMonitorBinding)
	}
	assertAnomaly("")
	for _, tc := range []struct {
		ratio  *string
		source string
		want   string
	}{
		{nil, UpmonRateSourceImportSnapshot, service.UpMonBindingAnomalyRateMissing},
		{new("100.0001"), UpmonRateSourceImportSnapshot, service.UpMonBindingAnomalyRateOutOfRange},
		{new("NaN"), UpmonRateSourceImportSnapshot, service.UpMonBindingAnomalyRateOutOfRange},
		{new("0.4"), service.UpMonRateSourceRatioInvalid, service.UpMonBindingAnomalyRateOutOfRange},
		{new("0.4"), service.UpMonRateSourceBaseOverrideUnknown, service.UpMonBindingAnomalyRateMissing},
		{new("0.4"), UpmonRateSourceImportSnapshot, ""},
	} {
		_, err = integrationDB.ExecContext(ctx, `UPDATE upmon_groups SET effective_base_ratio = $2::numeric, rate_source=$3 WHERE id=$1`, group.ID, tc.ratio, tc.source)
		require.NoError(t, err)
		assertAnomaly(tc.want)
	}
	_, err = integrationDB.ExecContext(ctx, `UPDATE upmon_remote_keys SET status='removed' WHERE id=$1`, key.ID)
	require.NoError(t, err)
	assertAnomaly(service.UpMonBindingAnomalyRemoteKeyMissing)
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
	probeSettings := upmonBindingProbeExtra(true, true)
	probeSettings[service.UpstreamBillingGroupSyncEnabledExtraKey] = true
	bound := upmonBindingTestAccount(t, client, "bind-l04-bound-"+suffix, 1.0, probeSettings)
	free := upmonBindingTestAccount(t, client, "bind-l04-free-"+suffix, 1.0, probeSettings)
	loadedForProbe := upmonLoadAccountForEdit(t, repo, bound.ID)
	attemptAt := time.Now().UTC()

	loaded := upmonLoadAccountForEdit(t, repo, bound.ID)
	require.NoError(t, repo.UpdateWithAccountBillingSettings(ctx, loaded, service.AccountBillingSettingsUpdate{
		Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{GroupID: group.ID, Revision: group.Revision}},
	}))
	require.InDelta(t, 0.4, upmonReadAccountRate(t, bound.ID), 1e-9)

	// The old probe and group sync settings remain enabled while the binding
	// owns the rate, declaration, and protection from probe-driven renames.
	probeRate := 0.9
	probeGroup := service.BillingGroupInfo{Name: "Probed group", Description: "Probed description"}
	loadedBound := upmonLoadAccountForEdit(t, repo, bound.ID)
	for k, v := range probeSettings {
		require.Equal(t, v, loadedBound.Extra[k])
	}
	boundExtra := upmonReadAccountExtra(t, bound.ID)
	for _, attempt := range []struct {
		account *service.Account
		at      time.Time
	}{
		{loadedForProbe, attemptAt},
		{loadedBound, time.Now().UTC()},
	} {
		require.NoError(t, repo.UpdateUpstreamBillingProbeSnapshot(ctx, attempt.account,
			&service.UpstreamBillingProbeSnapshot{Status: service.UpstreamBillingProbeStatusOK, LastAttemptAt: attempt.at},
			&probeRate, probeGroup))
	}
	stillBound := upmonLoadAccountForEdit(t, repo, bound.ID)
	require.InDelta(t, 0.4, stillBound.BillingRateMultiplier(), 1e-9)
	require.Equal(t, boundExtra, upmonReadAccountExtra(t, bound.ID))
	require.Equal(t, bound.Name, stillBound.Name)
	require.Equal(t, loadedBound.Notes, stillBound.Notes)

	// Unbound accounts keep exactly the previous write-back behaviour.
	loadedFree := upmonLoadAccountForEdit(t, repo, free.ID)
	require.NoError(t, repo.UpdateUpstreamBillingProbeSnapshot(ctx, loadedFree,
		&service.UpstreamBillingProbeSnapshot{Status: service.UpstreamBillingProbeStatusOK, LastAttemptAt: time.Now().UTC()},
		&probeRate, probeGroup))
	updatedFree := upmonLoadAccountForEdit(t, repo, free.ID)
	require.InDelta(t, 0.9, updatedFree.BillingRateMultiplier(), 1e-9)
	require.Equal(t, probeGroup.Name, updatedFree.Name)
	require.NotNil(t, updatedFree.Notes)
	require.Equal(t, probeGroup.Description, *updatedFree.Notes)
}

func TestUpmonBindingProtectsAgainstConcurrentLegacyProbe(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := testEntClient(t)
	repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
	upmon := NewUpstreamMonitorRepository(integrationDB)
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	channel := upmonBindingTestChannel(t, upmon, suffix)
	group := upmonBindingTestGroup(t, upmon, channel.ID, "missing verified rate", "0", true)
	settings := upmonBindingProbeExtra(true, true)
	settings[service.UpstreamBillingGroupSyncEnabledExtraKey] = true
	account := upmonBindingTestAccount(t, client, "bind-race-"+suffix, 1.0, settings)
	loaded := upmonLoadAccountForEdit(t, repo, account.ID)
	probe := upmonLoadAccountForEdit(t, repo, account.ID)
	attemptAt := time.Now().UTC()

	tx, err := client.Tx(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	var bindingPID int64
	require.NoError(t, upmonQuerySingleRow(ctx, tx.Client(), "SELECT pg_backend_pid()").Scan(&bindingPID))
	require.NoError(t, repo.UpdateWithAccountBillingSettings(dbent.NewTxContext(ctx, tx), loaded, service.AccountBillingSettingsUpdate{
		Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{GroupID: group.ID, Revision: group.Revision}},
	}))
	// The binding has no usable rate, so it leaves the declaration untouched.
	// Hold its transaction open until the in-flight probe waits on the account.
	done := make(chan error, 1)
	go func() {
		rate := 0.9
		done <- repo.UpdateUpstreamBillingProbeSnapshot(ctx, probe, &service.UpstreamBillingProbeSnapshot{
			Status: service.UpstreamBillingProbeStatusOK, LastAttemptAt: attemptAt,
		}, &rate, service.BillingGroupInfo{Name: "stale probe name", Description: "stale probe description"})
	}()
	require.Eventually(t, func() bool {
		var waiting bool
		err := integrationDB.QueryRowContext(ctx, `
			SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1::integer = ANY(pg_blocking_pids(pid)))
		`, bindingPID).Scan(&waiting)
		return err == nil && waiting
	}, 5*time.Second, 10*time.Millisecond, "probe must meet the edit at the account lock")
	require.NoError(t, tx.Commit())
	require.NoError(t, <-done)

	got := upmonLoadAccountForEdit(t, repo, account.ID)
	require.NotNil(t, got.UpstreamMonitorBinding)
	require.Equal(t, service.UpMonBindingAnomalyRateOutOfRange, got.UpstreamMonitorBinding.Anomaly)
	require.Equal(t, 1.0, got.BillingRateMultiplier())
	require.Equal(t, account.Name, got.Name)
	require.Nil(t, got.Notes)
	require.NotContains(t, got.Extra, service.UpstreamBillingProbeExtraKey)
}

func TestUpmonProbeBindingRequiresMatchingKeyAndGroup(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
	upmon := NewUpstreamMonitorRepository(integrationDB)
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	channel := upmonBindingTestChannel(t, upmon, suffix)
	enabled := true
	enabledChannel, err := upmon.UpdateChannel(ctx, channel.ID, channel.Revision, UpmonChannelPatch{MonitorEnabled: &enabled})
	require.NoError(t, err)
	require.True(t, enabledChannel.MonitorEnabled)
	standard := upmonBindingTestGroup(t, upmon, channel.ID, "ordinary", "0.7", true)
	probeGroup := func(name string, rawRate, baseRate string) int64 {
		t.Helper()
		var id int64
		err := integrationDB.QueryRowContext(ctx, `
			INSERT INTO upmon_groups (channel_id, stable_key, name, pinned, raw_ratio, effective_base_ratio, rate_source)
			VALUES ($1, 'name:' || $2::text, $2, true, $3::numeric, $4::numeric, $5) RETURNING id
		`, channel.ID, name, rawRate, baseRate, service.UpMonProbeSource).Scan(&id)
		require.NoError(t, err)
		return id
	}
	confirmedID := probeGroup("confirmed", "0.25", "0.25")
	otherID := probeGroup("other", "0.5", "0.5")
	badRateID := probeGroup("bad rate", "0.25", "0.75")
	unusableRateID := probeGroup("unusable rate", "0", "0")
	name := "bind-probe-" + suffix
	apiKey := "sk-synthetic-" + name
	account := upmonBindingTestAccount(t, client, name, 1.4, upmonBindingProbeExtra(true, true))
	_, err = integrationDB.ExecContext(ctx, `UPDATE accounts SET credentials = jsonb_set(credentials, '{base_url}', to_jsonb($2::text)) WHERE id = $1`, account.ID, channel.SiteURL+"/v1")
	require.NoError(t, err)
	newKey := func(name, source, remoteID string) string {
		t.Helper()
		key, err := upmon.UpsertRemoteKey(ctx, UpmonRemoteKeyInput{
			ChannelID: channel.ID, Name: name, SourceKey: source, RemoteKeyID: remoteID,
		})
		require.NoError(t, err)
		return fmt.Sprintf("local:%d", key.ID)
	}
	correctSource := service.UpMonProbeKeySource(apiKey)
	probeKey := newKey("confirmed", correctSource, "")
	otherKey := newKey("confirmed", service.UpMonProbeKeySource("different-full-key"), "")
	standardKey := newKey("confirmed", "remote:77", "77")
	bind := func(edited *service.Account, groupID int64, ref string, probeEnabled *bool) error {
		return repo.UpdateWithAccountBillingSettings(ctx, edited, service.AccountBillingSettingsUpdate{
			ProbeEnabled: probeEnabled,
			Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{
				GroupID: groupID, RemoteKeyRef: ref,
			}},
		})
	}
	load := func() *service.Account { return upmonLoadAccountForEdit(t, repo, account.ID) }
	for _, tc := range []struct {
		name    string
		groupID int64
		keyRef  string
	}{
		{"missing key", confirmedID, ""},
		{"standard key with probe group", confirmedID, standardKey},
		{"probe key with standard group", standard.ID, probeKey},
		{"different full key", confirmedID, otherKey},
		{"different group", otherID, probeKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.ErrorIs(t, bind(load(), tc.groupID, tc.keyRef, nil), errUpmonProbeBindingInvalid)
		})
	}
	for _, rateCase := range []struct {
		groupID int64
		name    string
	}{{badRateID, "bad rate"}, {unusableRateID, "unusable rate"}} {
		_, err := integrationDB.ExecContext(ctx, `UPDATE upmon_remote_keys SET name = $1 WHERE channel_id = $2 AND source_key = $3`,
			rateCase.name, channel.ID, correctSource)
		require.NoError(t, err)
		require.ErrorIs(t, bind(load(), rateCase.groupID, probeKey, nil), errUpmonProbeBindingInvalid)
	}
	_, err = integrationDB.ExecContext(ctx, `UPDATE upmon_remote_keys SET name = 'confirmed' WHERE channel_id = $1 AND source_key = $2`,
		channel.ID, correctSource)
	require.NoError(t, err)

	badSite := load()
	badSite.Credentials["base_url"] = "https://another-site.example.test"
	require.ErrorIs(t, bind(badSite, confirmedID, probeKey, nil), errUpmonProbeBindingInvalid)
	badKey := load()
	badKey.Credentials["api_key"] = "another-key"
	require.ErrorIs(t, bind(badKey, confirmedID, probeKey, nil), errUpmonProbeBindingInvalid)
	disabled := false
	require.ErrorIs(t, bind(load(), confirmedID, probeKey, &disabled), errUpmonProbeBindingInvalid)
	stale := load()
	_, err = integrationDB.ExecContext(ctx, `UPDATE accounts SET credentials = jsonb_set(credentials, '{api_key}', '"rotated"'::jsonb) WHERE id = $1`,
		account.ID)
	require.NoError(t, err)
	require.ErrorIs(t, bind(stale, confirmedID, probeKey, nil), errUpmonProbeBindingInvalid)
	_, err = integrationDB.ExecContext(ctx, `UPDATE accounts SET credentials = jsonb_set(credentials, '{api_key}', to_jsonb($2::text)) WHERE id = $1`,
		account.ID, apiKey)
	require.NoError(t, err)
	require.Zero(t, upmonCountBindings(t, account.ID))
	require.Equal(t, 1.4, upmonReadAccountRate(t, account.ID))
	require.NoError(t, bind(load(), confirmedID, probeKey, nil))
	first, err := upmon.GetActiveBinding(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, confirmedID, first.GroupID)
	require.Equal(t, 0.25, upmonReadAccountRate(t, account.ID))

	// Re-submitting the same proven target is safe. An invalid rebind leaves its interval intact.
	require.NoError(t, bind(load(), confirmedID, probeKey, nil))
	require.ErrorIs(t, bind(load(), otherID, probeKey, nil), errUpmonProbeBindingInvalid)
	stillActive, err := upmon.GetActiveBinding(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, first, stillActive)
	require.Equal(t, 1, upmonCountBindings(t, account.ID))
	require.Equal(t, 0.25, upmonReadAccountRate(t, account.ID))

	// Account edits that omit the binding must keep its verified identity.
	for field, value := range map[string]string{"api_key": "rotated-key", "base_url": "https://another-site.example.test"} {
		t.Run("editing bound "+field, func(t *testing.T) {
			edited := load()
			edited.Credentials[field] = value
			err := repo.UpdateWithAccountBillingSettings(ctx, edited, service.AccountBillingSettingsUpdate{})
			require.Equal(t, "UPSTREAM_MONITOR_PROBE_BINDING_IDENTITY_CHANGED", infraerrors.Reason(err))
		})
	}
	edited := load()
	require.Equal(t, apiKey, edited.GetCredential("api_key"))
	require.Equal(t, channel.SiteURL+"/v1", edited.GetCredential("base_url"))
	edited.Name = "renamed-" + name
	edited.Credentials["base_url"] = channel.SiteURL
	edited.Credentials["model_mapping"] = map[string]any{"test": "test"}
	require.NoError(t, repo.UpdateWithAccountBillingSettings(ctx, edited, service.AccountBillingSettingsUpdate{SetName: true, ProbeEnabled: &disabled}))
	require.Equal(t, edited.Name, load().Name)
	require.Equal(t, false, load().Extra[service.UpstreamBillingProbeEnabledExtraKey])
	stillActive, err = upmon.GetActiveBinding(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, first, stillActive)
	require.Equal(t, 0.25, upmonReadAccountRate(t, account.ID))

	edited = load()
	edited.Credentials["api_key"] = "rotated-key"
	require.NoError(t, repo.UpdateWithAccountBillingSettings(ctx, edited, service.AccountBillingSettingsUpdate{
		Binding: &service.UpstreamMonitorBindingUpdate{Unbind: true},
	}))
	require.Equal(t, "rotated-key", load().GetCredential("api_key"))
	require.Nil(t, load().UpstreamMonitorBinding)
	require.Equal(t, 1.4, upmonReadAccountRate(t, account.ID))

	// Ordinary upstream-monitor bindings can still edit either credential.
	require.NoError(t, bind(load(), standard.ID, standardKey, nil))
	edited = load()
	edited.Credentials["api_key"] = "different-ordinary-key"
	edited.Credentials["base_url"] = "https://another-site.example.test"
	require.NoError(t, repo.UpdateWithAccountBillingSettings(ctx, edited, service.AccountBillingSettingsUpdate{}))
	require.Equal(t, standard.ID, load().UpstreamMonitorBinding.GroupID)
}
