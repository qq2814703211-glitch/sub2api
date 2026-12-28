//go:build integration

package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

func TestUpmonDayClose(t *testing.T) {
	ctx := context.Background()
	repo := NewUpstreamMonitorRepository(integrationDB)
	store := NewUpMonRefreshStore(repo, nil, nil)
	lease := NewUpMonRepoLease(repo)
	const timezone = "America/New_York"
	const yesterday, today = "2026-03-08", "2026-03-09"
	// The day being closed is 23 hours long.
	start := time.Date(2026, 3, 8, 5, 0, 0, 0, time.UTC)
	midnight := time.Date(2026, 3, 9, 4, 0, 0, 0, time.UTC)
	firstCheck := midnight.Add(30 * time.Minute)
	channel, err := repo.CreateChannel(ctx, UpmonChannelInput{
		Name: t.Name(), SiteURL: fmt.Sprintf("https://close-%d.example.invalid", time.Now().UnixNano()),
		Type: string(service.UpMonTypeSub2API), Timezone: timezone, Currency: "USD", MonitorEnabled: true,
		RefreshIntervalSeconds: new(120),
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, repo.DeleteChannel(ctx, channel.ID)) })
	group := upmonBindingTestGroup(t, repo, channel.ID, "close", "1", false)
	account := upmonBindingTestAccount(t, testEntClient(t), t.Name(), 1, nil)
	addKey := func(remote int64, source string) int64 {
		t.Helper()
		key, err := repo.UpsertRemoteKey(ctx, UpmonRemoteKeyInput{
			ChannelID: channel.ID, RemoteKeyID: fmt.Sprint(remote), SourceKey: source, Status: "removed",
		})
		require.NoError(t, err)
		return key.ID
	}
	bind := func(keyID int64, from time.Time, to *time.Time) {
		t.Helper()
		_, err := integrationDB.ExecContext(ctx, `INSERT INTO upmon_bindings (account_id, channel_id, group_id, remote_key_id, started_at, ended_at)
			VALUES ($1,$2,$3,$4,$5,$6)`, account.ID, channel.ID, group.ID, keyID, from, to)
		require.NoError(t, err)
	}
	closedKey := addKey(41, "remote:41")
	beforeMidnight := midnight.Add(-time.Hour)
	bind(closedKey, start, &beforeMidnight)
	bind(closedKey, beforeMidnight, &midnight)
	newKey := addKey(42, "remote:42")
	bind(newKey, midnight, nil)
	probeKey := addKey(43, service.UpMonProbeSource+":synthetic")
	bind(probeKey, start, &midnight)
	emptyBindingKey := addKey(44, "remote:44")
	bind(emptyBindingKey, beforeMidnight, &beforeMidnight)
	legacyKey := addKey(45, "remote:45")
	bind(legacyKey, start, &midnight)
	missingRawKey := addKey(46, "remote:46")
	bind(missingRawKey, start, &midnight)
	oldConfigKey := addKey(47, "remote:47")
	bind(oldConfigKey, start, &midnight)

	const owner = "day-close-integration"
	resultAt := func(at time.Time) *service.UpMonRefreshResult {
		return &service.UpMonRefreshResult{
			ChannelID: uint(channel.ID), ChannelRevision: channel.Revision, ChannelType: channel.Type, LeaseOwner: owner, AttemptedAt: at,
		}
	}
	persist := func(result *service.UpMonRefreshResult) {
		t.Helper()
		gen, ok, err := lease.Acquire(ctx, uint(channel.ID), owner, time.Minute)
		require.NoError(t, err)
		require.True(t, ok)
		defer func() { require.NoError(t, lease.Release(ctx, uint(channel.ID), owner)) }()
		ok, _, err = store.PersistRefresh(ctx, result, gen)
		require.NoError(t, err)
		require.True(t, ok)
	}
	load := func(at time.Time, dueOnly bool) *service.UpMonRefreshChannel {
		t.Helper()
		target, err := store.LoadRefreshChannelAt(ctx, uint(channel.ID), dueOnly, at)
		require.NoError(t, err)
		return target
	}
	readBasis := func(keyID *int64) *service.UpMonDebitBasis {
		t.Helper()
		var encoded []byte
		err := integrationDB.QueryRowContext(ctx, `SELECT debit_basis FROM upmon_daily
			WHERE channel_id=$1 AND business_day=$2::date AND timezone=$3 AND remote_key_id IS NOT DISTINCT FROM $4`,
			channel.ID, yesterday, timezone, keyID).Scan(&encoded)
		require.NoError(t, err)
		if encoded == nil {
			return nil
		}
		var basis service.UpMonDebitBasis
		require.NoError(t, json.Unmarshal(encoded, &basis))
		return &basis
	}

	conversion := &service.UpMonCostConversion{Multiplier: decimal.NewFromInt(2), Mode: "divide"}
	result := resultAt(beforeMidnight)
	result.Costs = &service.UpMonCostResult{
		TodayCost: new(5.0), TodayCostDecimal: decPtr(t, "5"), TodayRaw: decPtr(t, "10"),
		TotalCost: new(20.0), Currency: "USD", Conversion: conversion,
	}
	result.Balance = &service.UpMonBalanceResult{Balance: new(60.0), Currency: "USD"}
	for _, id := range []int64{41, 42, 43, 44, 45, 46, 47} {
		result.KeyDebits = append(result.KeyDebits, &service.UpMonKeyDebit{
			RemoteKeyID: id, StartDate: yesterday, EndDate: yesterday, Timezone: timezone, Currency: "USD",
			Amount: new(3.0), AmountDecimal: decPtr(t, "3"), RawAmount: decPtr(t, "6"), Conversion: conversion,
		})
	}
	persist(result)
	accountBasis := readBasis(nil)
	keyBasis := readBasis(&closedKey)
	require.NotNil(t, accountBasis)
	require.NotNil(t, keyBasis)
	require.True(t, accountBasis.ValidFor(channel.Type, channel.Revision, false, decimal.NewFromInt(5)))
	require.True(t, keyBasis.ValidFor(channel.Type, channel.Revision, true, decimal.NewFromInt(3)))

	// Balance and missing key readings leave the adopted daily conversion intact.
	balanceOnly := resultAt(beforeMidnight.Add(time.Minute))
	balanceOnly.Balance = &service.UpMonBalanceResult{Balance: new(58.0), Currency: "USD"}
	balanceOnly.KeyDebits = []*service.UpMonKeyDebit{{RemoteKeyID: 41, StartDate: yesterday}}
	persist(balanceOnly)
	require.Equal(t, accountBasis, readBasis(nil))
	require.Equal(t, keyBasis, readBasis(&closedKey))

	// Populate a former probe (no receipt from ordinary persistence) and a
	// legacy/replaced daily amount. An adopted replacement clears the receipt.
	enc, err := marshalUpmonDebitBasis(keyBasis)
	require.NoError(t, err)
	_, err = integrationDB.ExecContext(ctx, `INSERT INTO upmon_daily
		(channel_id, scope, remote_key_id, business_day, timezone, currency, latest_value, source, debit_basis)
		VALUES ($1,'remote_key',$2,$3,$4,'USD',3,$5,$6)`, channel.ID, probeKey, yesterday, timezone, UpmonDailySourceRefreshNormalized, enc)
	require.NoError(t, err)
	_, err = repo.RecordDaily(ctx, UpmonDailyInput{
		ChannelID: channel.ID, RemoteKeyID: &legacyKey, BusinessDay: yesterday, Timezone: timezone, Currency: "USD",
		LatestValue: decPtr(t, "3"), FinalValue: decPtr(t, "3"), ObservedThrough: &beforeMidnight, Source: service.UpMonProbeSource,
	})
	require.NoError(t, err)
	require.Nil(t, readBasis(&legacyKey))
	require.NotNil(t, readBasis(&emptyBindingKey))
	_, err = integrationDB.ExecContext(ctx, `UPDATE upmon_daily SET latest_value=0, final_value=0,
		debit_basis=debit_basis-'raw' WHERE remote_key_id=$1`, missingRawKey)
	require.NoError(t, err)
	_, err = integrationDB.ExecContext(ctx, `UPDATE upmon_daily SET debit_basis=jsonb_set(debit_basis, '{channel_revision}', '999')
		WHERE remote_key_id=$1`, oldConfigKey)
	require.NoError(t, err)
	require.Empty(t, load(firstCheck.Add(-time.Second), true).DayChecks)
	require.Empty(t, load(firstCheck, false).DayChecks)
	target := load(firstCheck, true)
	require.Equal(t, []int64{42}, target.BoundRemoteIDs)
	require.Len(t, target.DayChecks, 2)
	accountCheck, keyCheck := target.DayChecks[0], target.DayChecks[1]
	require.Zero(t, accountCheck.RemoteKeyID)
	require.EqualValues(t, 41, keyCheck.RemoteKeyID)
	require.Equal(t, yesterday, keyCheck.Day)
	readCheckedAt := func(id int64) sql.NullTime {
		t.Helper()
		var checked sql.NullTime
		require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT debit_checked_at FROM upmon_daily WHERE id=$1`, id).Scan(&checked))
		return checked
	}

	// An older result must not close a revised day. The channel row is still
	// eligible and can close in the same transaction as today's normal values.
	_, err = integrationDB.ExecContext(ctx, `UPDATE upmon_daily SET revision=revision+1 WHERE id=$1`, keyCheck.ID)
	require.NoError(t, err)
	closeResult := resultAt(firstCheck)
	closeResult.DayCheckIDs = []int64{accountCheck.ID, keyCheck.ID}
	closeResult.Costs = &service.UpMonCostResult{TodayCost: new(2.0), TotalCost: new(22.0), Currency: "USD"}
	closeResult.ClosedDebits = []service.UpMonClosedDebit{
		{Check: accountCheck, Raw: decimal.NewFromInt(14), Amount: decimal.NewFromInt(7)},
		{Check: keyCheck, Raw: decimal.NewFromInt(8), Amount: decimal.NewFromInt(4)},
	}
	gen, ok, err := lease.Acquire(ctx, uint(channel.ID), owner, time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	ok, _, err = store.PersistRefresh(ctx, closeResult, gen-1)
	require.NoError(t, err)
	require.False(t, ok)
	require.NoError(t, lease.Release(ctx, uint(channel.ID), owner))
	require.Equal(t, accountBasis, readBasis(nil))
	require.False(t, readCheckedAt(accountCheck.ID).Valid)
	require.False(t, readCheckedAt(keyCheck.ID).Valid)
	persist(closeResult)
	rows, err := repo.ListDailyByChannel(ctx, channel.ID, yesterday, today, timezone)
	require.NoError(t, err)
	byID := make(map[int64]UpmonDaily, len(rows))
	for _, row := range rows {
		byID[row.ID] = row
		if row.BusinessDay == today {
			require.Equal(t, "2", row.LatestValue.String())
			require.Equal(t, "22", row.CumulativeValue.String())
			require.Equal(t, UpmonDailyCompletenessPartial, row.Completeness)
		}
	}
	accountDay := byID[accountCheck.ID]
	require.Equal(t, "7", accountDay.LatestValue.String())
	require.Equal(t, "7", accountDay.FinalValue.String())
	require.Equal(t, "20", accountDay.CumulativeValue.String())
	require.Equal(t, "58", accountDay.ClosingBalance.String())
	require.Equal(t, UpmonDailyCompletenessComplete, accountDay.Completeness)
	require.Equal(t, midnight, accountDay.ObservedThrough.UTC())
	require.Equal(t, firstCheck, accountDay.FinalizedAt.UTC())
	require.Equal(t, firstCheck, readCheckedAt(accountCheck.ID).Time.UTC())
	require.Equal(t, firstCheck, readCheckedAt(keyCheck.ID).Time.UTC())
	require.Equal(t, accountCheck.Revision+1, accountDay.Revision)
	require.Equal(t, "14", readBasis(nil).Raw.String())
	require.Equal(t, UpmonDailyCompletenessPartial, byID[keyCheck.ID].Completeness)
	require.Equal(t, keyCheck.Revision+1, byID[keyCheck.ID].Revision, "recording a planned check does not change revision")
	require.Equal(t, "6", readBasis(&closedKey).Raw.String())
	current, err := repo.GetChannel(ctx, channel.ID)
	require.NoError(t, err)
	require.Equal(t, "2", current.LastTodayCost.String())
	require.Equal(t, "22", current.LastTotalCost.String())
	require.Equal(t, "58", current.LastBalance.String())

	require.Nil(t, load(firstCheck.Add(time.Minute), true), "channel interval still controls the regular refresh")
	require.Empty(t, load(firstCheck.Add(59*time.Minute), true).DayChecks)
	secondCheck := firstCheck.Add(time.Hour)
	target = load(secondCheck, true)
	require.Len(t, target.DayChecks, 1)
	require.Equal(t, keyCheck.ID, target.DayChecks[0].ID)
	// A manual refresh consumes the channel interval, but leaves this row eligible in that window.
	persist(resultAt(secondCheck))
	failedAttempt := secondCheck.Add(5 * time.Minute)
	target = load(failedAttempt, true)
	require.Len(t, target.DayChecks, 1)
	failed := resultAt(failedAttempt)
	failed.DayCheckIDs = []int64{target.DayChecks[0].ID}
	failed.SessionStageFailed = true
	failed.SessionErrorKind = service.UpMonErrNetwork
	failed.SessionError = "upstream network"
	persist(failed)
	require.Equal(t, failedAttempt, readCheckedAt(keyCheck.ID).Time.UTC())
	require.Empty(t, load(failedAttempt.Add(5*time.Minute), true).DayChecks)
	thirdCheck := secondCheck.Add(time.Hour)
	target = load(thirdCheck, true)
	require.Len(t, target.DayChecks, 1)
	require.Equal(t, keyCheck.Revision+1, target.DayChecks[0].Revision)
	closeKey := resultAt(thirdCheck)
	closeKey.ClosedDebits = []service.UpMonClosedDebit{{Check: target.DayChecks[0], Raw: decimal.NewFromInt(8), Amount: decimal.NewFromInt(4)}}
	persist(closeKey)
	require.Equal(t, "8", readBasis(&closedKey).Raw.String())
	require.Equal(t, thirdCheck, readCheckedAt(keyCheck.ID).Time.UTC())
	require.Empty(t, load(thirdCheck.Add(time.Hour), true).DayChecks)

	// Verify the retained partial row for a key bound only today never closed.
	var state string
	var finalized sql.NullTime
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT completeness, finalized_at FROM upmon_daily
		WHERE remote_key_id=$1 AND business_day=$2::date`, newKey, yesterday).Scan(&state, &finalized))
	require.Equal(t, UpmonDailyCompletenessPartial, state)
	require.False(t, finalized.Valid)
}

type singleChannelRefreshStore struct {
	*UpMonRefreshStore
	id uint
}

func (s singleChannelRefreshStore) ListDueForRefresh(ctx context.Context) ([]service.UpMonRefreshChannel, error) {
	channels, err := s.UpMonRefreshStore.ListDueForRefresh(ctx)
	for _, channel := range channels {
		if channel.Config.ID == s.id {
			return []service.UpMonRefreshChannel{channel}, err
		}
	}
	return nil, err
}

func TestUpmonDayCloseScheduledRefresh(t *testing.T) {
	const yesterday, today, timezone = "2026-03-08", "2026-03-09", "America/New_York"
	var nextDay atomic.Bool
	var yesterdayReads atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data string
		switch r.URL.Path {
		case "/api/v1/auth/login":
			data = `{"access_token":"fixture-access","expires_in":14400}`
		case "/api/v1/auth/me":
			data = `{"id":1,"balance":60}`
		case "/api/v1/payment/checkout-info":
			data = `{"balance_recharge_multiplier":2}`
			if nextDay.Load() {
				data = `{"balance_recharge_multiplier":4}`
			}
		case "/api/v1/usage/dashboard/stats":
			data = `{"total_actual_cost":80}`
		case "/api/v1/keys":
			data = `{"total":1,"items":[{"id":41,"name":"fixture key","status":"active"}]}`
		case "/api/v1/usage/stats":
			q := r.URL.Query()
			day, key := q.Get("start_date"), q.Get("api_key_id")
			if q.Get("end_date") != day || q.Get("timezone") != timezone || (key != "" && key != "41") {
				t.Error("unexpected account or key range")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var accountRaw, keyRaw int
			switch {
			case day == yesterday && !nextDay.Load():
				accountRaw, keyRaw = 10, 6
			case day == yesterday && nextDay.Load():
				yesterdayReads.Add(1)
				accountRaw, keyRaw = 14, 8
			case day == today && nextDay.Load():
				accountRaw, keyRaw = 8, 0
			default:
				t.Error("unexpected business day")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if key == "" {
				data = fmt.Sprintf(`{"total_actual_cost":%d}`, accountRaw)
			} else {
				data = fmt.Sprintf(`{"total_actual_cost":%d}`, keyRaw)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"code":0,"data":%s}`, data)
	}))
	t.Cleanup(upstream.Close)
	ctx := context.Background()
	repo := NewUpstreamMonitorRepository(integrationDB)
	encryptor, err := NewAESEncryptor(&config.Config{Totp: config.TotpConfig{EncryptionKey: strings.Repeat("34", 32)}})
	require.NoError(t, err)
	channel, err := repo.CreateChannel(ctx, UpmonChannelInput{
		Name: t.Name(), SiteURL: upstream.URL, Username: "fixture-user", Type: "sub2api",
		Timezone: timezone, Currency: "USD", MonitorEnabled: true, IgnoreAnnouncements: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, repo.DeleteChannel(ctx, channel.ID)) })
	_, err = NewUpMonAdminOpsAdapter(repo, encryptor).StoreCredential(ctx, channel.ID, "password", "fixture-password")
	require.NoError(t, err)
	key, err := repo.UpsertRemoteKey(ctx, UpmonRemoteKeyInput{ChannelID: channel.ID, RemoteKeyID: "41", SourceKey: "remote:41"})
	require.NoError(t, err)
	account := upmonBindingTestAccount(t, testEntClient(t), t.Name(), 1, nil)
	group := upmonBindingTestGroup(t, repo, channel.ID, "close", "1", false)
	midnight := time.Date(2026, 3, 9, 4, 0, 0, 0, time.UTC)
	_, err = integrationDB.ExecContext(ctx, `INSERT INTO upmon_bindings (account_id, channel_id, group_id, remote_key_id, started_at, ended_at)
		VALUES ($1,$2,$3,$4,$5,$6)`, account.ID, channel.ID, group.ID, key.ID, midnight.Add(-23*time.Hour), midnight)
	require.NoError(t, err)
	refresh := &service.UpMonRefreshService{
		Store: singleChannelRefreshStore{UpMonRefreshStore: NewUpMonRefreshStore(repo, nil, encryptor), id: uint(channel.ID)},
		Lease: NewUpMonRepoLease(repo), Now: func() time.Time { return midnight.Add(-time.Hour) },
	}
	first, acquired, err := refresh.RefreshChannel(ctx, uint(channel.ID))
	require.NoError(t, err)
	require.True(t, acquired)
	require.True(t, first.Applied)
	require.NotNil(t, first.ChannelDebitBasis())
	require.Len(t, first.KeyDebits, 1)
	require.NotNil(t, first.KeyDebitBasis(first.KeyDebits[0]))

	nextDay.Store(true)
	refresh.Now = func() time.Time { return midnight.Add(30 * time.Minute) }
	cycles := make(chan []*service.UpMonRefreshResult, 1)
	scheduler := &service.UpMonScheduler{Refresh: refresh, Interval: 10 * time.Millisecond, OnCycle: func(_ context.Context, results []*service.UpMonRefreshResult) {
		select {
		case cycles <- results:
		default:
		}
	}}
	scheduler.Start(ctx)
	defer scheduler.Stop()
	select {
	case results := <-cycles:
		scheduler.Stop()
		require.Len(t, results, 1)
		require.True(t, results[0].Applied)
		require.Len(t, results[0].ClosedDebits, 2)
	case <-time.After(10 * time.Second):
		t.Fatal("scheduled close did not complete")
	}
	require.EqualValues(t, 2, yesterdayReads.Load())
	rows, err := repo.ListDailyByChannel(ctx, channel.ID, yesterday, today, timezone)
	require.NoError(t, err)
	require.Len(t, rows, 3)
	for _, row := range rows {
		if row.BusinessDay == today {
			require.Equal(t, "2", row.LatestValue.String())
			require.Equal(t, UpmonDailyCompletenessPartial, row.Completeness)
			continue
		}
		require.Equal(t, midnight, row.ObservedThrough.UTC())
		require.Equal(t, UpmonDailyCompletenessComplete, row.Completeness)
		if row.Scope == "channel" {
			require.Equal(t, "7", row.FinalValue.String())
		} else {
			require.Equal(t, "4", row.FinalValue.String())
		}
	}
}

func TestUpmonDayCloseNewAPIKeyRenameAndPartialValues(t *testing.T) {
	ctx := context.Background()
	repo := NewUpstreamMonitorRepository(integrationDB)
	store := NewUpMonRefreshStore(repo, nil, nil)
	lease := NewUpMonRepoLease(repo)
	channel, err := repo.CreateChannel(ctx, UpmonChannelInput{
		Name: t.Name(), SiteURL: fmt.Sprintf("https://newapi-close-%d.example.invalid", time.Now().UnixNano()),
		Type: string(service.UpMonTypeNewAPI), Timezone: "UTC", Currency: "USD", MonitorEnabled: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, repo.DeleteChannel(ctx, channel.ID)) })
	group := upmonBindingTestGroup(t, repo, channel.ID, "close", "1", false)
	account := upmonBindingTestAccount(t, testEntClient(t), t.Name(), 1, nil)
	const firstDay, secondDay = "2026-03-08", "2026-03-09"
	start := time.Date(2026, 3, 8, 0, 0, 0, 0, time.UTC)
	next := start.AddDate(0, 0, 1)
	keys := map[int64]int64{}
	for _, remote := range []int64{41, 42, 43} {
		key, err := repo.UpsertRemoteKey(ctx, UpmonRemoteKeyInput{
			ChannelID: channel.ID, RemoteKeyID: fmt.Sprint(remote), SourceKey: fmt.Sprintf("remote:%d", remote),
		})
		require.NoError(t, err)
		keys[remote] = key.ID
		_, err = integrationDB.ExecContext(ctx, `INSERT INTO upmon_bindings (account_id, channel_id, group_id, remote_key_id, started_at, ended_at)
			VALUES ($1,$2,$3,$4,$5,$6)`, account.ID, channel.ID, group.ID, key.ID, start, next.AddDate(0, 0, 1))
		require.NoError(t, err)
	}
	conversion := &service.UpMonCostConversion{Multiplier: decimal.NewFromInt(1), Mode: "divide", QuotaPerUnit: decPtr(t, "2")}
	debit := func(remote int64, name, currency string, amount int64) *service.UpMonKeyDebit {
		value := decimal.NewFromInt(amount)
		raw := value.Mul(decimal.NewFromInt(2))
		out := &service.UpMonKeyDebit{
			RemoteKeyID: remote, TokenName: name, Timezone: "UTC", Currency: currency, Amount: new(float64(amount)),
			AmountDecimal: &value, RawAmount: &raw, Conversion: conversion,
		}
		if currency == "quota" {
			out.Conversion = nil
			out.RawAmount = &value
		}
		return out
	}
	persist := func(at time.Time, refs []service.UpMonKeyReference, debits ...*service.UpMonKeyDebit) {
		t.Helper()
		const owner = "newapi-close-integration"
		for _, d := range debits {
			d.StartDate, d.EndDate = at.Format(time.DateOnly), at.Format(time.DateOnly)
		}
		generation, ok, err := lease.Acquire(ctx, uint(channel.ID), owner, time.Minute)
		require.NoError(t, err)
		require.True(t, ok)
		defer func() { require.NoError(t, lease.Release(ctx, uint(channel.ID), owner)) }()
		ok, _, err = store.PersistRefresh(ctx, &service.UpMonRefreshResult{
			ChannelID: uint(channel.ID), ChannelRevision: channel.Revision, ChannelType: channel.Type, LeaseOwner: owner,
			AttemptedAt: at, KeyReferences: refs, KeyDebits: debits,
		}, generation)
		require.NoError(t, err)
		require.True(t, ok)
	}
	read := func(remote int64, day string) UpmonDaily {
		t.Helper()
		row, err := scanUpmonDaily(integrationDB.QueryRowContext(ctx, `SELECT `+upmonDailyColumns+` FROM upmon_daily
			WHERE channel_id=$1 AND remote_key_id=$2 AND business_day=$3::date`, channel.ID, keys[remote], day))
		require.NoError(t, err)
		return *row
	}
	first := start.Add(time.Hour)
	persist(first, nil, debit(41, "A", "USD", 5), debit(43, "A", "USD", 6))
	day := read(41, firstDay)
	require.Equal(t, "5", day.LatestValue.String())
	require.Nil(t, day.FinalValue)
	require.True(t, day.hasTokenNameBasis)

	// A partial final written before the fix stays in USD until a newer USD debit is adopted.
	legacyKey := keys[42]
	_, err = repo.RecordDaily(ctx, UpmonDailyInput{
		ChannelID: channel.ID, RemoteKeyID: &legacyKey, BusinessDay: firstDay, Timezone: "UTC", Currency: "USD",
		LatestValue: decPtr(t, "9"), FinalValue: decPtr(t, "9"), ObservedThrough: &first, Source: upmonRefreshSource,
	})
	require.NoError(t, err)
	persist(first.Add(time.Hour), nil, debit(41, "A", "quota", 80), debit(42, "steady", "quota", 90))
	require.Equal(t, day.Revision, read(41, firstDay).Revision)
	require.Equal(t, "USD", read(42, firstDay).Currency)
	require.Equal(t, "9", read(42, firstDay).FinalValue.String())
	persist(first.Add(2*time.Hour), nil, debit(42, "steady", "USD", 0))
	steady := read(42, firstDay)
	require.Equal(t, "USD", steady.Currency)
	require.True(t, steady.LatestValue.IsZero())
	require.Nil(t, steady.FinalValue)

	// The successful catalog read can detect a rename even when no debit is returned.
	persist(first.Add(3*time.Hour), []service.UpMonKeyReference{{ID: 41, Name: "B", Status: "active"}})
	renamed := read(41, firstDay)
	require.True(t, renamed.tokenNameChanged)
	require.Equal(t, day.Revision+1, renamed.Revision)
	require.Equal(t, "5", renamed.LatestValue.String())
	require.Equal(t, day.ObservedThrough, renamed.ObservedThrough)
	require.Equal(t, "USD", renamed.Currency)
	require.True(t, renamed.hasTokenNameBasis)
	persist(first.Add(4*time.Hour), nil, debit(41, "B", "USD", 2))
	persist(first.Add(5*time.Hour), nil, debit(41, "A", "USD", 7))
	require.Equal(t, renamed, read(41, firstDay))
	// The token detail can also report a rename while conversion is unavailable.
	persist(first.Add(6*time.Hour), nil, debit(43, "B", "quota", 13))
	quotaRename := read(43, firstDay)
	require.True(t, quotaRename.tokenNameChanged)
	require.Equal(t, "6", quotaRename.LatestValue.String())
	require.Equal(t, "USD", quotaRename.Currency)

	checks, err := store.loadDayChecks(ctx, channel, "UTC", firstDay, start, next, next.Add(30*time.Minute))
	require.NoError(t, err)
	require.Len(t, checks, 1)
	require.EqualValues(t, 42, checks[0].RemoteKeyID)
	persist(next.Add(time.Hour), nil, debit(41, "A", "USD", 1))
	fresh := read(41, secondDay)
	require.Equal(t, "1", fresh.LatestValue.String())
	require.Nil(t, fresh.FinalValue)
	require.False(t, fresh.tokenNameChanged)
	checks, err = store.loadDayChecks(ctx, channel, "UTC", secondDay, next, next.AddDate(0, 0, 1), next.AddDate(0, 0, 1).Add(30*time.Minute))
	require.NoError(t, err)
	require.Len(t, checks, 1)
	require.EqualValues(t, 41, checks[0].RemoteKeyID)
}
