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
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

type upmonRefreshTestCache struct {
	service.SchedulerCache
	mu       sync.Mutex
	accounts map[int64]*service.Account
}

func (r *UpstreamMonitorRepository) getRemoteKeyByID(ctx context.Context, id int64) (*UpmonRemoteKey, error) {
	return scanUpmonRemoteKey(r.db.QueryRowContext(ctx, `SELECT `+upmonRemoteKeyColumns+` FROM upmon_remote_keys WHERE id=$1`, id))
}

func TestGC320L09AutomaticPauseAndRecovery(t *testing.T) {
	ctx := context.Background()
	repo := NewUpstreamMonitorRepository(integrationDB)
	store := NewUpMonRefreshStore(repo, nil, nil)
	lease := NewUpMonRepoLease(repo)
	channel, err := repo.CreateChannel(ctx, UpmonChannelInput{Name: t.Name(), Type: "sub2api", SiteURL: "https://pause-" + fmt.Sprint(time.Now().UnixNano()) + ".example.invalid", MonitorEnabled: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = repo.DeleteChannel(ctx, channel.ID) })
	id := uint(channel.ID)
	loaded, err := store.LoadRefreshChannel(ctx, id, true)
	require.NoError(t, err)
	require.NotNil(t, loaded, "a fresh channel is due immediately")

	const owner = "pause-test"
	gen, acquired, err := lease.Acquire(ctx, id, owner, time.Minute)
	require.NoError(t, err)
	require.True(t, acquired)
	applied, _, err := store.PersistRefresh(ctx, &service.UpMonRefreshResult{
		ChannelID: id, ChannelRevision: channel.Revision, LeaseOwner: owner, AttemptedAt: time.Now().Add(-time.Hour),
		SessionStageFailed: true, LoginFailed: true, SessionErrorKind: service.UpMonErrCaptchaRequired,
		SessionError: "upstream captcha_required (status 400)",
	}, gen)
	require.NoError(t, err)
	require.True(t, applied)
	require.NoError(t, lease.Release(ctx, id, owner))

	due, err := store.ListDueForRefresh(ctx)
	require.NoError(t, err)
	for _, candidate := range due {
		require.NotEqual(t, id, candidate.Config.ID)
	}
	loaded, err = store.LoadRefreshChannel(ctx, id, true)
	require.NoError(t, err)
	require.Nil(t, loaded, "stale due lists also respect the pause")
	loaded, err = store.LoadRefreshChannel(ctx, id, false)
	require.NoError(t, err)
	require.NotNil(t, loaded, "manual refresh remains available")
	admin := &service.UpMonAdminService{Repo: NewUpMonAdminRepositoryAdapter(repo, nil)}
	detail, err := admin.GetChannel(ctx, channel.ID)
	require.NoError(t, err)
	require.True(t, detail.AutoRefreshPaused)
	require.Nil(t, detail.NextRefreshAt)
	require.Equal(t, "failed", detail.RefreshStatus)

	name := "Reconfigured " + channel.Name
	_, err = repo.UpdateChannel(ctx, channel.ID, channel.Revision, UpmonChannelPatch{Name: &name})
	require.NoError(t, err)
	loaded, err = store.LoadRefreshChannel(ctx, id, true)
	require.NoError(t, err)
	require.NotNil(t, loaded, "the new configuration can be refreshed automatically")
	gen, acquired, err = lease.Acquire(ctx, id, owner, time.Minute)
	require.NoError(t, err)
	require.True(t, acquired)
	applied, _, err = store.PersistRefresh(ctx, &service.UpMonRefreshResult{
		ChannelID: id, ChannelRevision: loaded.ChannelRevision, LeaseOwner: owner, AttemptedAt: time.Now(),
		Balance: &service.UpMonBalanceResult{Balance: new(float64), Currency: "USD"},
	}, gen)
	require.NoError(t, err)
	require.True(t, applied)
	require.NoError(t, lease.Release(ctx, id, owner))
	loaded, err = store.LoadRefreshChannel(ctx, id, true)
	require.NoError(t, err)
	require.Nil(t, loaded, "the last attempt is within the configured interval")
}

func TestGC320L09RefreshActivityEvents(t *testing.T) {
	ctx := context.Background()
	repo := NewUpstreamMonitorRepository(integrationDB)
	store := NewUpMonRefreshStore(repo, nil, nil)
	lease := NewUpMonRepoLease(repo)
	channel, err := repo.CreateChannel(ctx, UpmonChannelInput{Name: t.Name(), Type: "sub2api", SiteURL: "https://activity-" + fmt.Sprint(time.Now().UnixNano()) + ".example.invalid", MonitorEnabled: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = repo.DeleteChannel(ctx, channel.ID) })
	published := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	version := published.Add(30 * time.Minute)
	rowID := int64(92)
	importedID, _, err := repo.UpsertEvent(ctx, UpmonEventInput{
		ChannelID: channel.ID, DedupKey: "announcement:7", EventType: "announcement", SourceKey: "7",
		OccurredAt: published, Summary: "original", Source: upmonImportSourceSystem, SourceTable: "upstream_announcements", SourceRowID: &rowID,
		Payload: map[string]any{"source_key": "7", "title": "original", "content": "original", "published_at": published, "link": "https://example.invalid", "delivery_status": "enqueued"},
	})
	require.NoError(t, err)

	const owner = "activity-test"
	for i, rate := range []float64{0.5, 0.75, 0.75, 0.5} {
		gen, acquired, err := lease.Acquire(ctx, uint(channel.ID), owner, time.Minute)
		require.NoError(t, err)
		require.True(t, acquired)
		result := &service.UpMonRefreshResult{
			ChannelID: uint(channel.ID), ChannelRevision: channel.Revision, LeaseOwner: owner,
			Rates:         &service.UpMonGroupRatesResult{Groups: []service.UpMonGroupRate{{Name: "Standard", BaseRate: &rate, EffectiveRate: &rate}}},
			Announcements: []service.UpMonAnnouncement{{SourceKey: "8", Title: "new", Content: "new"}},
		}
		title, updated := "stale", &published
		if i == 1 {
			title, updated = "revised", &version
		} else if i == 3 {
			updated = nil
		}
		result.Announcements = append(result.Announcements, service.UpMonAnnouncement{SourceKey: "7", Title: title, Content: title, SourceUpdatedAt: updated})
		applied, _, err := store.PersistRefresh(ctx, result, gen)
		require.NoError(t, err)
		require.True(t, applied)
		require.NoError(t, lease.Release(ctx, uint(channel.ID), owner))
	}
	events, err := repo.ListEventsByChannel(ctx, channel.ID, 20)
	require.NoError(t, err)
	require.Len(t, events, 4)
	var changes [][2]float64
	for _, event := range events {
		if event.ID == importedID {
			require.True(t, published.Equal(event.OccurredAt))
			require.Equal(t, upmonImportSourceSystem, event.Source)
			require.Equal(t, &rowID, event.SourceRowID)
			require.Equal(t, "revised", event.Summary)
			require.JSONEq(t, fmt.Sprintf(`{"source_key":"7","title":"revised","content":"revised","type":"","published_at":%q,"source_updated_at":%q,"link":"https://example.invalid","delivery_status":"enqueued"}`, published.Format(time.RFC3339), version.Format(time.RFC3339)), string(event.Payload))
		} else if event.EventType == "rate_changed" {
			require.NotNil(t, event.GroupID)
			require.Equal(t, "upstream_refresh", event.Source)
			var rate struct {
				ModelName string  `json:"model_name"`
				OldRatio  float64 `json:"old_ratio"`
				NewRatio  float64 `json:"new_ratio"`
			}
			require.NoError(t, json.Unmarshal(event.Payload, &rate))
			require.Equal(t, "Standard", rate.ModelName)
			changes = append(changes, [2]float64{rate.OldRatio, rate.NewRatio})
		} else {
			require.Equal(t, "announcement:8", event.DedupKey)
			require.Equal(t, "new", event.Summary)
		}
	}
	require.ElementsMatch(t, [][2]float64{{0.5, 0.75}, {0.75, 0.5}}, changes)
}

func TestGC320L09RotateCredentialMatchesLeaseAndConfiguration(t *testing.T) {
	ctx := context.Background()
	repo := NewUpstreamMonitorRepository(integrationDB)
	encryptor, err := NewAESEncryptor(&config.Config{Totp: config.TotpConfig{EncryptionKey: strings.Repeat("12", 32)}})
	require.NoError(t, err)
	store := NewUpMonRefreshStore(repo, nil, encryptor)
	lease := NewUpMonRepoLease(repo)
	channel, err := repo.CreateChannel(ctx, UpmonChannelInput{Name: t.Name(), Type: "sub2api", SiteURL: "https://rotation-" + fmt.Sprint(time.Now().UnixNano()) + ".example.invalid", MonitorEnabled: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = repo.DeleteChannel(ctx, channel.ID) })
	ops := NewUpMonAdminOpsAdapter(repo, encryptor)
	const original = `{"access_token":"test-access-before","refresh_token":"test-refresh-before"}`
	_, err = ops.StoreCredential(ctx, channel.ID, "token", original)
	require.NoError(t, err)
	id := uint(channel.ID)
	const owner = "rotation-test"
	gen, acquired, err := lease.Acquire(ctx, id, owner, time.Minute)
	require.NoError(t, err)
	require.True(t, acquired)
	target, err := store.LoadRefreshChannel(ctx, id, false)
	require.NoError(t, err)
	require.NotNil(t, target)
	target.Generation = gen

	for _, check := range []struct {
		name   string
		change func(*service.UpMonRefreshChannel)
	}{
		{"lease fenced", func(ch *service.UpMonRefreshChannel) { ch.Generation++ }},
		{"configuration edited", func(ch *service.UpMonRefreshChannel) { ch.ChannelRevision-- }},
		{"credential replaced", func(ch *service.UpMonRefreshChannel) { ch.Config.Password = "previous-fixture" }},
	} {
		t.Run(check.name, func(t *testing.T) {
			old := *target
			check.change(&old)
			_, err := store.RotateRefreshCredential(ctx, &old, owner, func(context.Context) (*service.UpMonSession, error) {
				t.Fatal("a superseded attempt must not contact the provider")
				return nil, nil
			})
			require.Error(t, err)
		})
	}

	requestCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	updated, err := store.RotateRefreshCredential(requestCtx, target, owner, func(rotateCtx context.Context) (*service.UpMonSession, error) {
		cancel()
		require.NoError(t, rotateCtx.Err(), "the rotation can finish once the provider has invalidated the old credential")
		return &service.UpMonSession{AccessToken: "test-access-after", RefreshToken: "test-refresh-after"}, nil
	})
	require.NoError(t, err)
	require.NotNil(t, updated)
	credential, err := repo.GetChannelCredential(ctx, channel.ID)
	require.NoError(t, err)
	plain, err := encryptor.Decrypt(credential.CipherText)
	require.NoError(t, err)
	require.JSONEq(t, `{"access_token":"test-access-after","refresh_token":"test-refresh-after"}`, plain)
	stored, err := repo.GetChannel(ctx, channel.ID)
	require.NoError(t, err)
	require.Equal(t, target.ChannelRevision, stored.Revision)
	require.Nil(t, stored.LastCheckedAt, "credentials become durable before writing a refresh observation")
	require.NoError(t, lease.Release(ctx, id, owner))
}

func TestGC320L09BalanceAndSpendKeepTheirObservedUnits(t *testing.T) {
	ctx := context.Background()
	repo := NewUpstreamMonitorRepository(integrationDB)
	store := NewUpMonRefreshStore(repo, nil, nil)
	lease := NewUpMonRepoLease(repo)
	suffix := fmt.Sprint(time.Now().UnixNano())
	channel, err := repo.CreateChannel(ctx, UpmonChannelInput{
		Name: t.Name(), Type: "sub2api", Timezone: "UTC", SiteURL: "https://currency-" + suffix + ".example.invalid", MonitorEnabled: true,
		SourceSystem: UpmonSourceUpstreamOps, SourceID: suffix,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = repo.DeleteChannel(ctx, channel.ID) })
	adapter := NewUpMonAdminRepositoryAdapter(repo, nil)
	dayAnchor := time.Now().UTC()
	checked := time.Date(dayAnchor.Year(), dayAnchor.Month(), dayAnchor.Day(), 15, 0, 0, 0, time.UTC).AddDate(0, 0, -1)
	legacy := decimal.NewFromFloat(4.25)
	_, err = repo.RecordSample(ctx, UpmonSampleInput{ChannelID: channel.ID, Kind: "balance", SampleKey: "legacy-test:" + suffix,
		SampledAt: checked.Add(-time.Hour), BalanceNormalized: &legacy, SourceTable: upmonSrcBalance})
	require.NoError(t, err)
	balances, err := adapter.ChannelBalances(ctx, []int64{channel.ID})
	require.NoError(t, err)
	require.Equal(t, "USD", balances[channel.ID].Currency)
	require.True(t, legacy.Equal(*balances[channel.ID].Value))
	admin := &service.UpMonAdminService{Repo: adapter, Now: func() time.Time { return checked.Add(time.Minute) }}
	detail, err := admin.GetChannel(ctx, channel.ID)
	require.NoError(t, err)
	require.True(t, legacy.Equal(*detail.LastBalance))
	require.Equal(t, checked.Add(-time.Hour), detail.BalanceObservedAt.UTC())

	_, err = integrationDB.ExecContext(ctx, "UPDATE upmon_channels SET last_balance=0,last_balance_at=$2 WHERE id=$1", channel.ID, checked.Add(-time.Minute))
	require.NoError(t, err)
	balances, err = adapter.ChannelBalances(ctx, []int64{channel.ID})
	require.NoError(t, err)
	require.Equal(t, "USD", balances[channel.ID].Currency)
	require.True(t, balances[channel.ID].Value.IsZero(), "the newer channel observation is a real zero")

	persist := func(result *service.UpMonRefreshResult) {
		t.Helper()
		id := uint(channel.ID)
		gen, acquired, err := lease.Acquire(ctx, id, "currency-test", time.Minute)
		require.NoError(t, err)
		require.True(t, acquired)
		result.ChannelID, result.ChannelRevision, result.LeaseOwner = id, channel.Revision, "currency-test"
		applied, _, err := store.PersistRefresh(ctx, result, gen)
		require.NoError(t, err)
		require.True(t, applied)
		require.NoError(t, lease.Release(ctx, id, "currency-test"))
	}
	today, total, balance := 1.25, 10.0, 20.0
	persist(&service.UpMonRefreshResult{
		AttemptedAt: checked,
		Balance:     &service.UpMonBalanceResult{Balance: &balance, Currency: "quota"},
		Costs:       &service.UpMonCostResult{TodayCost: &today, TotalCost: &total, Currency: "USD"},
	})
	balance = 21.0
	persist(&service.UpMonRefreshResult{
		AttemptedAt:    checked.Add(time.Minute),
		Balance:        &service.UpMonBalanceResult{Balance: &balance, Currency: "quota"},
		TodayCostError: "upstream not_found (status 404)",
	})
	_, err = repo.RecordSample(ctx, UpmonSampleInput{ChannelID: channel.ID, Kind: "balance", SampleKey: "legacy-tie:" + suffix,
		SampledAt: checked.Add(time.Minute), BalanceNormalized: &legacy, SourceTable: upmonSrcBalance})
	require.NoError(t, err)
	day := checked.Format("2006-01-02")
	page, err := admin.ChannelPage(ctx, service.UpMonChannelQuery{Day: day, Search: t.Name()})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	item := page.Items[0]
	require.Equal(t, "quota", item.Balance.Currency)
	require.Equal(t, "21", item.Balance.Value.String())
	require.Equal(t, "USD", item.TodaySpent.Currency)
	require.Equal(t, "1.25", item.TodaySpent.Value.String())
	require.Equal(t, checked.Add(time.Minute), item.BalanceObservedAt.UTC())
	require.Equal(t, "today_cost: upstream not_found (status 404)", item.LastError)
	require.Equal(t, "partial", item.RefreshStatus)
	require.Equal(t, checked.Add(6*time.Minute), item.NextRefreshAt.UTC())
}

func TestGC320L09Sub2APIRefreshReplacesLegacyKeyDailyObservation(t *testing.T) {
	ctx := context.Background()
	repo := NewUpstreamMonitorRepository(integrationDB)
	store := NewUpMonRefreshStore(repo, nil, nil)
	lease := NewUpMonRepoLease(repo)
	channel, err := repo.CreateChannel(ctx, UpmonChannelInput{
		Name: t.Name(), Type: "sub2api", Timezone: "UTC", MonitorEnabled: true,
		SiteURL: "https://key-daily-" + fmt.Sprint(time.Now().UnixNano()) + ".example.invalid",
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = repo.DeleteChannel(ctx, channel.ID) })
	key, err := repo.UpsertRemoteKey(ctx, UpmonRemoteKeyInput{ChannelID: channel.ID, RemoteKeyID: "42", SourceKey: "remote:42", Status: "active"})
	require.NoError(t, err)

	const today, yesterday = "2026-12-28", "2026-12-27"
	at := time.Date(2026, 12, 28, 10, 0, 0, 111, time.UTC)
	legacyAmount := decimal.NewFromFloat(4.2)
	for _, day := range []string{yesterday, today} {
		checked, err := time.Parse("2006-01-02", day)
		require.NoError(t, err)
		input := UpmonDailyInput{
			ChannelID: channel.ID, BusinessDay: day, Timezone: "UTC", Currency: "USD",
			LatestValue: &legacyAmount, ObservedThrough: &checked, Source: "upstream_refresh",
		}
		_, err = repo.RecordDaily(ctx, input)
		require.NoError(t, err)
		input.RemoteKeyID = &key.ID
		_, err = repo.RecordDaily(ctx, input)
		require.NoError(t, err)
	}
	persist := func(observed time.Time, cost string, unverified bool) (UpmonDaily, UpmonDaily) {
		t.Helper()
		exact, err := decimal.NewFromString(cost)
		require.NoError(t, err)
		amount, _ := exact.Float64()
		currency := "USD"
		if unverified {
			currency = "quota"
		}
		const owner = "key-daily-test"
		gen, acquired, err := lease.Acquire(ctx, uint(channel.ID), owner, time.Minute)
		require.NoError(t, err)
		require.True(t, acquired)
		applied, _, err := store.PersistRefresh(ctx, &service.UpMonRefreshResult{
			ChannelID: uint(channel.ID), ChannelType: string(service.UpMonTypeSub2API), ChannelRevision: channel.Revision,
			LeaseOwner: owner, AttemptedAt: observed,
			Costs: &service.UpMonCostResult{TodayCost: &amount, TodayCostDecimal: &exact, Currency: currency, Unverified: unverified},
			KeyDebits: []*service.UpMonKeyDebit{{
				RemoteKeyID: 42, StartDate: today, Timezone: "UTC", Currency: currency, Amount: &amount, AmountDecimal: &exact, Unverified: unverified,
			}},
		}, gen)
		require.NoError(t, err)
		require.True(t, applied)
		require.NoError(t, lease.Release(ctx, uint(channel.ID), owner))
		rows, err := repo.ListDailyByChannel(ctx, channel.ID, yesterday, today, "UTC")
		require.NoError(t, err)
		require.Len(t, rows, 4)
		for _, row := range rows[:2] {
			require.Equal(t, yesterday, row.BusinessDay)
			require.Equal(t, "upstream_refresh", row.Source)
			require.Equal(t, "4.2", row.LatestValue.String())
		}
		return rows[2], rows[3]
	}

	rawChannel, rawKey := persist(at, "4.2", true)
	for _, row := range []UpmonDaily{rawChannel, rawKey} {
		require.Equal(t, UpmonDailySourceRefreshUnverified, row.Source)
		require.Equal(t, "quota", row.Currency)
		require.Equal(t, "unverified_cost", row.NullReason)
		require.Equal(t, at.Round(time.Microsecond), row.ObservedThrough.UTC())
	}
	const normalizedCost = "0.000040000000000123456"
	convertedChannel, convertedKey := persist(at.Add(time.Minute), normalizedCost, false)
	for _, row := range []UpmonDaily{convertedChannel, convertedKey} {
		require.Equal(t, UpmonDailySourceRefreshNormalized, row.Source)
		require.Equal(t, today, row.BusinessDay)
		require.Equal(t, "USD", row.Currency)
		require.Equal(t, normalizedCost, row.FinalValue.String())
	}
	newer := at.Add(2 * time.Minute)
	retainedChannel, retainedKey := persist(newer, "9.2", true)
	for _, row := range []UpmonDaily{retainedChannel, retainedKey} {
		require.Equal(t, UpmonDailySourceRefreshNormalized, row.Source)
		require.Equal(t, normalizedCost, row.FinalValue.String())
		require.Equal(t, at.Add(time.Minute).Round(time.Microsecond), row.ObservedThrough.UTC())
	}
	storedChannel, err := repo.GetChannel(ctx, channel.ID)
	require.NoError(t, err)
	require.Equal(t, normalizedCost, storedChannel.LastTodayCost.String())
	var latestRaw, latestNormalized *decimal.Decimal
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT today_cost_raw, today_cost_normalized
		FROM upmon_samples WHERE channel_id=$1 AND source_table=$2 ORDER BY sampled_at DESC LIMIT 1`,
		channel.ID, UpmonDailySourceRefreshUnverified).Scan(&latestRaw, &latestNormalized))
	require.Equal(t, "9.2", latestRaw.String())
	require.Nil(t, latestNormalized)

	_, sameAmount := persist(newer, normalizedCost, false)
	require.Equal(t, convertedKey.ID, sameAmount.ID)
	require.Equal(t, newer.Round(time.Microsecond), sameAmount.ObservedThrough.UTC())
	_, retry := persist(newer, normalizedCost, false)
	require.Equal(t, sameAmount.Revision, retry.Revision)
	clearedChannel, clearedKey := persist(newer.Add(time.Minute), "0", false)
	require.True(t, clearedChannel.FinalValue.IsZero())
	require.True(t, clearedKey.FinalValue.IsZero())
}

func TestGC320L09RefreshLoadsKeysOverlappingBusinessDay(t *testing.T) {
	ctx := context.Background()
	repo := NewUpstreamMonitorRepository(integrationDB)
	store := NewUpMonRefreshStore(repo, nil, nil)
	suffix := fmt.Sprint(time.Now().UnixNano())
	channel, err := repo.CreateChannel(ctx, UpmonChannelInput{
		Name: t.Name(), Type: "sub2api", Timezone: "America/New_York", MonitorEnabled: true,
		SiteURL: "https://key-window-" + suffix + ".example.invalid",
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = repo.DeleteChannel(ctx, channel.ID) })
	group := upmonBindingTestGroup(t, repo, channel.ID, "key-window-"+suffix, "1", false)
	account := upmonBindingTestAccount(t, testEntClient(t), "key-window-"+suffix, 1, nil)

	// The DST spring transition makes this business day 23 hours long.
	start := time.Date(2026, 3, 8, 5, 0, 0, 0, time.UTC)
	end := time.Date(2026, 3, 9, 4, 0, 0, 0, time.UTC)
	addBinding := func(remoteID, status string, from time.Time, to *time.Time) {
		t.Helper()
		key, err := repo.UpsertRemoteKey(ctx, UpmonRemoteKeyInput{
			ChannelID: channel.ID, RemoteKeyID: remoteID, SourceKey: "remote:" + remoteID, Status: status,
		})
		require.NoError(t, err)
		_, err = integrationDB.ExecContext(ctx, `INSERT INTO upmon_bindings
			(account_id, channel_id, group_id, remote_key_id, started_at, ended_at)
			VALUES ($1,$2,$3,$4,$5,$6)`, account.ID, channel.ID, group.ID, key.ID, from, to)
		require.NoError(t, err)
	}
	morning, afternoon := start.Add(time.Hour), start.Add(3*time.Hour)
	addBinding("11", "active", start.Add(-time.Hour), &start)
	addBinding("12", "removed", start.Add(-time.Hour), &morning)
	addBinding("12", "removed", morning, &afternoon)
	addBinding("13", "active", morning, &morning)
	addBinding("14", "active", end, &end)
	afterEnd := end.Add(time.Hour)
	addBinding("15", "active", end, &afterEnd)
	addBinding("16", "active", afternoon, nil)
	target, err := store.LoadRefreshChannelAt(ctx, uint(channel.ID), false, morning)
	require.NoError(t, err)
	require.Equal(t, []int64{12, 16}, target.BoundRemoteIDs)
}

func TestGC320L09PanelRefreshPreservesBillingProbeBinding(t *testing.T) {
	f := newKeyProbeTestFixture(t)
	f.exec(t, `UPDATE upmon_channels SET only_created_key_groups_enabled=true WHERE id=$1`, f.ids.ChannelID)
	stale := upmonBindingTestGroup(t, f.upmon, f.ids.ChannelID, f.name+"-stale", "1", false)
	staleKey, err := f.upmon.UpsertRemoteKey(f.ctx, UpmonRemoteKeyInput{
		ChannelID: f.ids.ChannelID, RemoteKeyID: "99", SourceKey: "remote:99", ObservedAt: &f.at,
	})
	require.NoError(t, err)
	store := NewUpMonRefreshStore(f.upmon, nil, nil)
	lease := NewUpMonRepoLease(f.upmon)
	channelID := uint(f.ids.ChannelID)
	today := "2026-12-28"
	days := map[string]decimal.Decimal{"2026-12-27": decimal.Zero, today: decimal.RequireFromString("0.62525")}
	require.NoError(t, f.repo.RecordUpMonKeyProbe(f.ctx, f.ids, f.at, days))

	persist := func(at time.Time, groupID int64, keyID int64) {
		t.Helper()
		const owner = "probe-catalog-test"
		gen, acquired, err := lease.Acquire(f.ctx, channelID, owner, time.Minute)
		require.NoError(t, err)
		require.True(t, acquired)
		rate, cost := 0.9, 99.0
		result := &service.UpMonRefreshResult{
			ChannelID: channelID, ChannelType: string(service.UpMonTypeSub2API), ChannelRevision: f.ids.ChannelRevision,
			LeaseOwner: owner, AttemptedAt: at,
			Rates: &service.UpMonGroupRatesResult{Groups: []service.UpMonGroupRate{{
				RemoteGroupID: groupID, Name: f.ids.GroupName, BaseRate: &rate, EffectiveRate: &rate,
				RateSource: service.UpMonRateSourceBaseDefault,
			}}},
			KeyReferences: []service.UpMonKeyReference{{ID: keyID, Name: "panel key", MaskedRef: "***panel", Status: "active", GroupKey: "rid:7"}},
			KeyDebits:     []*service.UpMonKeyDebit{{RemoteKeyID: keyID, Currency: "USD", Timezone: f.ids.Timezone, StartDate: today, Amount: &cost}},
		}
		applied, _, err := store.PersistRefresh(f.ctx, result, gen)
		require.NoError(t, err)
		require.True(t, applied)
		require.Empty(t, result.Rates.Groups[0].ChangeDedupKey)
		require.NoError(t, lease.Release(f.ctx, channelID, owner))
	}

	// A real remote group may share the display name and still has its own stable ID.
	persist(f.at.Add(time.Minute), 7, 88)
	probe, err := f.upmon.GetGroup(f.ctx, f.ids.GroupID)
	require.NoError(t, err)
	require.Equal(t, UpmonGroupStatusActive, probe.Status)
	require.Equal(t, service.UpMonProbeSource, probe.RateSource)
	require.True(t, f.ids.Rate.Equal(*probe.EffectiveBaseRatio))
	visible, err := f.upmon.listVisibleGroups(f.ctx, []int64{f.ids.ChannelID})
	require.NoError(t, err)
	require.Len(t, visible, 2)
	require.Equal(t, probe.ID, visible[0].ID)
	require.Equal(t, "rid:7", visible[1].StableKey)
	missing, err := f.upmon.GetGroup(f.ctx, stale.ID)
	require.NoError(t, err)
	require.Equal(t, UpmonGroupStatusMissing, missing.Status)
	removed, err := f.upmon.getRemoteKeyByID(f.ctx, staleKey.ID)
	require.NoError(t, err)
	require.Equal(t, "removed", removed.Status)
	require.NoError(t, f.repo.RecordUpMonKeyProbe(f.ctx, f.ids, f.at.Add(2*time.Minute), days))

	// A colliding numeric ID on the probe key must never let panel costs or references adopt it.
	f.exec(t, `UPDATE upmon_remote_keys SET remote_key_id='87' WHERE id=$1`, f.ids.KeyID)
	persist(f.at.Add(3*time.Minute), 7, 87)
	target, err := store.LoadRefreshChannelAt(f.ctx, channelID, false, f.at.Add(4*time.Minute))
	require.NoError(t, err)
	require.Empty(t, target.BoundRemoteIDs)
	key, err := f.upmon.getRemoteKeyByID(f.ctx, f.ids.KeyID)
	require.NoError(t, err)
	require.Equal(t, f.ids.KeySource, key.SourceKey)
	require.Equal(t, f.ids.GroupName, key.Name)
	require.Equal(t, "Key · #lead", key.MaskedRef)
	require.Equal(t, "active", key.Status)
	amount, _, err := f.upmon.RemoteKeyDailyStats(f.ctx, f.ids.ChannelID, f.ids.KeyID, f.ids.Timezone, today)
	require.NoError(t, err)
	require.True(t, days[today].Equal(*amount))

	// An actual stable-key collision requires review and stops future probes.
	f.exec(t, `UPDATE upmon_remote_keys SET remote_key_id='' WHERE id=$1`, f.ids.KeyID)
	persist(f.at.Add(5*time.Minute), 0, 88)
	conflict, err := f.upmon.GetGroup(f.ctx, f.ids.GroupID)
	require.NoError(t, err)
	require.Equal(t, UpmonGroupStatusNeedsReview, conflict.Status)
	require.Equal(t, service.UpMonProbeSource, conflict.RateSource)
	require.True(t, f.ids.Rate.Equal(*conflict.EffectiveBaseRatio))
	require.ErrorIs(t, f.repo.RecordUpMonKeyProbe(f.ctx, f.ids, f.at.Add(6*time.Minute), days), errUpmonKeyProbeChanged)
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

	// The channel is listed as a refresh candidate.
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
