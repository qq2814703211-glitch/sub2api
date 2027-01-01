//go:build integration

package repository

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

type keyProbeTestFixture struct {
	ctx    context.Context
	repo   *accountRepository
	upmon  *UpstreamMonitorRepository
	at     time.Time
	name   string
	apiKey string
	site   string
	ids    service.UpMonProbeTarget
}

func newKeyProbeTestFixture(t *testing.T) *keyProbeTestFixture {
	t.Helper()
	f := &keyProbeTestFixture{
		ctx: context.Background(), repo: newAccountRepositoryWithSQL(testEntClient(t), integrationDB, nil),
		upmon: NewUpstreamMonitorRepository(integrationDB), at: time.Date(2026, 12, 27, 17, 30, 0, 0, time.UTC),
		name: fmt.Sprintf("key-probe-%d", time.Now().UnixNano()), apiKey: "synthetic-key-for-billing-测试",
		site: "https://key-probe.example.test",
	}
	f.ids.SiteURL = f.site
	f.ids.GroupName = "Chat 主组"
	f.ids.Timezone = "Asia/Shanghai"
	f.ids.Rate = decimal.RequireFromString("0.43212345")
	f.ids.ChannelRevision = 1
	f.ids.KeySource = service.UpMonProbeKeySource(f.apiKey)

	require.NoError(t, integrationDB.QueryRowContext(f.ctx, `
		INSERT INTO upmon_channels (stable_key, name, type, site_url, timezone, currency, refresh_interval_seconds)
		VALUES ($1,$1,'sub2api',$2,$3,'USD',120) RETURNING id`,
		f.name, f.site, f.ids.Timezone).Scan(&f.ids.ChannelID))
	t.Cleanup(func() { f.exec(t, `DELETE FROM upmon_channels WHERE id=$1`, f.ids.ChannelID) })
	require.NoError(t, integrationDB.QueryRowContext(f.ctx, `
		INSERT INTO upmon_groups (channel_id, stable_key, name, pinned, effective_base_ratio, rate_source)
		VALUES ($1,'name:' || $2,$2,true,$3,$4) RETURNING id`,
		f.ids.ChannelID, f.ids.GroupName, f.ids.Rate, service.UpMonProbeSource).Scan(&f.ids.GroupID))
	f.ids.KeyID = f.addKey(t, f.ids.KeySource)
	f.ids.AccountID, f.ids.BindingID = f.bind(t, f.ids.KeyID, f.apiKey, f.site+"/v1/", "main")
	return f
}

func (f *keyProbeTestFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	_, err := integrationDB.ExecContext(f.ctx, query, args...)
	require.NoError(t, err)
}

func (f *keyProbeTestFixture) setRecharge(t *testing.T, multiplier *decimal.Decimal, mode string) {
	t.Helper()
	channel, err := f.upmon.UpdateChannel(f.ctx, f.ids.ChannelID, f.ids.ChannelRevision, UpmonChannelPatch{
		RechargeMultiplier: &multiplier, RechargeMultiplierMode: &mode,
	})
	require.NoError(t, err)
	f.ids.ChannelRevision = channel.Revision
}

func (f *keyProbeTestFixture) addKey(t *testing.T, source string) int64 {
	t.Helper()
	var keyID int64
	require.NoError(t, integrationDB.QueryRowContext(f.ctx, `
		INSERT INTO upmon_remote_keys (channel_id, name, source_key, masked_ref)
		VALUES ($1,$2,$3,'Key · #lead') RETURNING id`, f.ids.ChannelID, f.ids.GroupName, source).Scan(&keyID))
	return keyID
}

func (f *keyProbeTestFixture) bind(t *testing.T, keyID int64, apiKey, baseURL, suffix string) (int64, int64) {
	t.Helper()
	var accountID, bindingID int64
	require.NoError(t, integrationDB.QueryRowContext(f.ctx, `
		INSERT INTO accounts (name, platform, type, status, credentials, extra, rate_multiplier)
		VALUES ($1,'openai','apikey','active',jsonb_build_object('api_key',$2::text,'base_url',$3::text),
			'{"upstream_billing_probe_enabled":true}'::jsonb, round($4::numeric,4)) RETURNING id`,
		f.name+"-"+suffix, apiKey, baseURL, f.ids.Rate).Scan(&accountID))
	t.Cleanup(func() { f.exec(t, `DELETE FROM accounts WHERE id=$1`, accountID) })
	require.NoError(t, integrationDB.QueryRowContext(f.ctx, `
		INSERT INTO upmon_bindings (account_id, channel_id, group_id, remote_key_id, base_rate_source, started_at)
		VALUES ($1,$2,$3,$4,$5,$6) RETURNING id`,
		accountID, f.ids.ChannelID, f.ids.GroupID, keyID, service.UpMonProbeSource, f.at.Add(-24*time.Hour)).Scan(&bindingID))
	return accountID, bindingID
}

func TestUpmonKeyProbeDueSelection(t *testing.T) {
	f := newKeyProbeTestFixture(t)
	f.bind(t, f.ids.KeyID, f.apiKey, f.site, "duplicate")
	secondAPIKey := "synthetic-second-key"
	secondKey := f.addKey(t, service.UpMonProbeKeySource(secondAPIKey))
	f.bind(t, secondKey, secondAPIKey, f.site, "second")

	cases := []struct {
		name   string
		mutate string
		row    string
	}{
		{"inactive-account", `UPDATE accounts SET status='inactive' WHERE id=$1`, "account"},
		{"deleted-account", `UPDATE accounts SET deleted_at=NOW() WHERE id=$1`, "account"},
		{"disabled-probe", `UPDATE accounts SET extra='{}'::jsonb WHERE id=$1`, "account"},
		{"wrong-account-rate", `UPDATE accounts SET rate_multiplier=1 WHERE id=$1`, "account"},
		{"removed-key", `UPDATE upmon_remote_keys SET status='removed' WHERE id=$1`, "key"},
		{"real-remote-id", `UPDATE upmon_remote_keys SET remote_key_id='123' WHERE id=$1`, "key"},
		{"wrong-key-group", `UPDATE upmon_remote_keys SET name='Chat wrong' WHERE id=$1`, "key"},
		{"ordinary-binding", `UPDATE upmon_bindings SET base_rate_source='base_default' WHERE id=$1`, "binding"},
		{"closed-binding", `UPDATE upmon_bindings SET ended_at=NOW() WHERE id=$1`, "binding"},
	}
	for _, tc := range cases {
		apiKey := f.apiKey + ":" + tc.name
		kid := f.addKey(t, service.UpMonProbeKeySource(apiKey))
		aid, bid := f.bind(t, kid, apiKey, f.site, tc.name)
		f.exec(t, tc.mutate, map[string]int64{"account": aid, "binding": bid, "key": kid}[tc.row])
	}
	badSites := []string{f.site + ".evil.example", f.site + "/api/v1", f.site + "/v1?x=y", "https://user@key-probe.example.test"}
	for i, site := range badSites {
		apiKey := fmt.Sprintf("%s:bad-site:%d", f.apiKey, i)
		kid := f.addKey(t, service.UpMonProbeKeySource(apiKey))
		f.bind(t, kid, apiKey, site, fmt.Sprintf("bad-site-%d", i))
	}
	mismatchedKey := f.addKey(t, service.UpMonProbeKeySource("different-key"))
	f.bind(t, mismatchedKey, f.apiKey, f.site, "credential-mismatch")

	targets, err := f.repo.ListDueUpMonKeyProbes(f.ctx, f.at, 20)
	require.NoError(t, err)
	require.Len(t, targets, 2)
	accountsByKey := map[int64]int64{}
	for _, target := range targets {
		accountsByKey[target.KeyID] = target.AccountID
	}
	require.Equal(t, f.ids.AccountID, accountsByKey[f.ids.KeyID])
	require.Contains(t, accountsByKey, secondKey)

	first, err := f.repo.ListDueUpMonKeyProbes(f.ctx, f.at, 1)
	require.NoError(t, err)
	next, err := f.repo.ListDueUpMonKeyProbes(f.ctx, f.at.Add(time.Minute), 1)
	require.NoError(t, err)
	require.Len(t, first, 1)
	require.Len(t, next, 1)
	require.NotEqual(t, first[0].KeyID, next[0].KeyID)

	f.exec(t, `UPDATE upmon_remote_keys SET last_seen_at=$2 WHERE id=$1`, f.ids.KeyID, f.at)
	targets, err = f.repo.ListDueUpMonKeyProbes(f.ctx, f.at.Add(119*time.Second), 20)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.Equal(t, secondKey, targets[0].KeyID)
	targets, err = f.repo.ListDueUpMonKeyProbes(f.ctx, f.at.Add(120*time.Second), 20)
	require.NoError(t, err)
	require.Len(t, targets, 2)

	f.exec(t, `UPDATE upmon_channels SET monitor_enabled=false WHERE id=$1`, f.ids.ChannelID)
	targets, err = f.repo.ListDueUpMonKeyProbes(f.ctx, f.at.Add(120*time.Second), 20)
	require.NoError(t, err)
	require.Empty(t, targets)
}

func TestUpmonKeyProbeUsesBindingAccountRate(t *testing.T) {
	const today = "2026-12-28"
	for _, tc := range []struct {
		name, declaration, multiplier, wantRate, wrongRate, wantCost string
	}{
		{"divide below a tie", "1.23449999999999999999", "10", "0.1234", "0.1235", "0.3"},
		{"empty preset retains legacy rounding", "1.23444999999999999999", "", "1.2345", "1.2344", "3"},
		{"NaN preset retains legacy rounding", "1.23444999999999999999", "NaN", "1.2345", "1.2344", "3"},
		{"infinite preset retains legacy rounding", "1.23444999999999999999", "Infinity", "1.2345", "1.2344", "3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newKeyProbeTestFixture(t)
			f.ids.Rate = decimal.RequireFromString(tc.declaration)
			f.exec(t, `UPDATE upmon_groups SET effective_base_ratio=$2 WHERE id=$1`, f.ids.GroupID, f.ids.Rate)

			correctAccount, correctBinding := f.bind(t, f.ids.KeyID, f.apiKey, f.site, "matching-rate")
			alsoCorrect, _ := f.bind(t, f.ids.KeyID, f.apiKey, f.site, "matching-rate-duplicate")
			if tc.multiplier == "10" {
				f.setRecharge(t, decPtr(t, tc.multiplier), "divide")
				require.Equal(t, 0.1234, upmonReadAccountRate(t, correctAccount))
			} else {
				f.exec(t, `UPDATE upmon_channels SET recharge_multiplier=nullif($2, '')::numeric WHERE id=$1`, f.ids.ChannelID, tc.multiplier)
				f.exec(t, `UPDATE accounts SET rate_multiplier=$2 WHERE id IN ($1,$3)`, correctAccount, tc.wantRate, alsoCorrect)
			}
			f.exec(t, `UPDATE upmon_groups SET pinned=false WHERE id=$1`, f.ids.GroupID)
			f.exec(t, `UPDATE accounts SET rate_multiplier=$2 WHERE id=$1`, f.ids.AccountID, tc.wrongRate)

			targets, err := f.repo.ListDueUpMonKeyProbes(f.ctx, f.at, 1)
			require.NoError(t, err)
			require.Len(t, targets, 1)
			require.Equal(t, correctAccount, targets[0].AccountID)
			require.Equal(t, correctBinding, targets[0].BindingID)
			require.Equal(t, f.ids.KeyID, targets[0].KeyID)
			require.True(t, f.ids.Rate.Equal(targets[0].Rate), "billing proof must retain the exact remote declaration")

			days := map[string]decimal.Decimal{today: decimal.NewFromInt(3)}
			require.ErrorIs(t, f.repo.RecordUpMonKeyProbe(f.ctx, f.ids, f.at, days), errUpmonKeyProbeChanged)
			adjusted := targets[0]
			adjusted.Rate = decimal.RequireFromString(tc.wantRate)
			require.ErrorIs(t, f.repo.RecordUpMonKeyProbe(f.ctx, adjusted, f.at, days), errUpmonKeyProbeChanged)
			f.exec(t, `UPDATE accounts SET rate_multiplier=$2 WHERE id=$1`, correctAccount, tc.wrongRate)
			require.ErrorIs(t, f.repo.RecordUpMonKeyProbe(f.ctx, targets[0], f.at, days), errUpmonKeyProbeChanged)
			f.exec(t, `UPDATE accounts SET rate_multiplier=$2 WHERE id=$1`, correctAccount, tc.wantRate)
			require.NoError(t, f.repo.RecordUpMonKeyProbe(f.ctx, targets[0], f.at, days))
			rows, err := f.upmon.ListDailyByChannel(f.ctx, f.ids.ChannelID, today, today, f.ids.Timezone)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.Equal(t, tc.wantCost, rows[0].LatestValue.String())
		})
	}
}

func TestUpmonKeyProbeRecordDaily(t *testing.T) {
	f := newKeyProbeTestFixture(t)
	const yesterday, today = "2026-12-27", "2026-12-28"
	days := map[string]decimal.Decimal{yesterday: decimal.Zero, today: decimal.RequireFromString("0.62525")}
	f.setRecharge(t, decPtr(t, "2"), "divide")
	require.Equal(t, 0.2161, upmonReadAccountRate(t, f.ids.AccountID))
	f.exec(t, `INSERT INTO upmon_daily (channel_id,scope,business_day,timezone,latest_value,source)
		VALUES ($1,'channel',$2::date,$3,42,'upstream_refresh')`, f.ids.ChannelID, today, f.ids.Timezone)

	require.ErrorIs(t, f.repo.RecordUpMonKeyProbe(f.ctx, f.ids, f.at, map[string]decimal.Decimal{yesterday: days[yesterday]}), errUpmonKeyProbeDays)
	require.NoError(t, f.repo.RecordUpMonKeyProbe(f.ctx, f.ids, f.at, days))
	require.ErrorIs(t, f.repo.RecordUpMonKeyProbe(f.ctx, f.ids, f.at.Add(-time.Second), days), errUpmonKeyProbeStale)
	rows, err := f.upmon.ListDailyByChannel(f.ctx, f.ids.ChannelID, yesterday, today, f.ids.Timezone)
	require.NoError(t, err)
	require.Len(t, rows, 3)
	for _, row := range rows {
		if row.Scope == "channel" {
			require.Equal(t, "42", row.LatestValue.String())
			require.Equal(t, "upstream_refresh", row.Source)
			continue
		}
		require.Equal(t, f.ids.KeyID, *row.RemoteKeyID)
		require.Equal(t, "USD", row.Currency)
		require.Equal(t, UpmonDailyCompletenessPartial, row.Completeness)
		require.Equal(t, service.UpMonProbeSource, row.Source)
		require.True(t, f.at.Equal(*row.ObservedThrough))
		require.Nil(t, row.FinalValue)
		want := map[string]string{yesterday: "0", today: "0.312625"}
		require.Equal(t, want[row.BusinessDay], row.LatestValue.String())
	}
	var lastSeen time.Time
	require.NoError(t, integrationDB.QueryRowContext(f.ctx, `SELECT last_seen_at FROM upmon_remote_keys WHERE id=$1`, f.ids.KeyID).Scan(&lastSeen))
	require.True(t, f.at.Equal(lastSeen))

	f.exec(t, `UPDATE upmon_daily SET completeness='complete',final_value=7,source='upstream_refresh_normalized'
		WHERE remote_key_id=$1 AND business_day=$2::date`, f.ids.KeyID, yesterday)
	f.setRecharge(t, nil, "divide")
	require.Equal(t, 0.4321, upmonReadAccountRate(t, f.ids.AccountID))
	require.NoError(t, f.repo.RecordUpMonKeyProbe(f.ctx, f.ids, f.at.Add(time.Minute), days))
	rows, err = f.upmon.ListDailyByChannel(f.ctx, f.ids.ChannelID, yesterday, today, f.ids.Timezone)
	require.NoError(t, err)
	require.Equal(t, UpmonDailyCompletenessComplete, rows[0].Completeness)
	require.Equal(t, "upstream_refresh_normalized", rows[0].Source)
	require.Equal(t, "7", rows[0].FinalValue.String())
	require.Equal(t, "0.62525", rows[2].LatestValue.String())

	// A newer observation on the second date must roll back the first write.
	f.exec(t, `UPDATE upmon_daily SET completeness='partial',final_value=NULL WHERE remote_key_id=$1 AND business_day=$2::date`,
		f.ids.KeyID, yesterday)
	f.exec(t, `UPDATE upmon_daily SET observed_through=$3 WHERE remote_key_id=$1 AND business_day=$2::date`,
		f.ids.KeyID, today, f.at.Add(10*time.Minute))
	days[yesterday] = decimal.NewFromInt(123)
	require.ErrorIs(t, f.repo.RecordUpMonKeyProbe(f.ctx, f.ids, f.at.Add(5*time.Minute), days), errUpmonKeyProbeStale)
	rows, err = f.upmon.ListDailyByChannel(f.ctx, f.ids.ChannelID, yesterday, today, f.ids.Timezone)
	require.NoError(t, err)
	require.Equal(t, "0", rows[0].LatestValue.String())
}

func TestUpmonKeyProbeHistoricalRateSource(t *testing.T) {
	const yesterday, today = "2026-12-27", "2026-12-28"
	for _, tc := range []struct {
		name, multiplier, mode, debit, want string
		estimated                           bool
	}{
		{"divide", "2", "divide", "3", "1.5", true},
		{"wallet credits", "10", "divide", "6.5", "0.65", true},
		{"multiply", "2", "multiply", "3", "6", true},
		{"unit multiplier", "1.00", "divide", "3", "3", false},
		{"rounded to zero", "2", "divide", "0.00000000000000001", "0", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newKeyProbeTestFixture(t)
			f.setRecharge(t, decPtr(t, tc.multiplier), tc.mode)
			debit := decimal.RequireFromString(tc.debit)
			days := map[string]decimal.Decimal{yesterday: debit, today: debit}
			require.NoError(t, f.repo.RecordUpMonKeyProbe(f.ctx, f.ids, f.at, days))

			nextAt := f.at.Add(2 * time.Minute)
			targets, err := f.repo.ListDueUpMonKeyProbes(f.ctx, nextAt, 20)
			require.NoError(t, err)
			require.Len(t, targets, 1)
			require.Equal(t, f.ids.KeyID, targets[0].KeyID)
			require.True(t, f.ids.Rate.Equal(targets[0].Rate), "verify the original group rate against the upstream")
			require.NoError(t, f.repo.RecordUpMonKeyProbe(f.ctx, targets[0], nextAt, days))

			rows, err := f.upmon.ListDailyByChannel(f.ctx, f.ids.ChannelID, yesterday, today, f.ids.Timezone)
			require.NoError(t, err)
			require.Len(t, rows, 2)
			for _, row := range rows {
				require.Equal(t, tc.want, row.LatestValue.String())
				require.True(t, nextAt.Equal(*row.ObservedThrough))
				estimated := row.BusinessDay == yesterday && tc.estimated
				wantSource := service.UpMonProbeSource
				if estimated {
					wantSource = service.UpMonProbeHistoricalRate
				}
				require.Equal(t, wantSource, row.Source)
				basis, isEstimate := (service.UpMonProfitCost{Amount: *row.LatestValue, Source: row.Source}).CostBasis()
				require.Equal(t, "api_key", basis)
				require.Equal(t, estimated, isEstimate)
			}
		})
	}
}

func TestUpmonKeyProbeRejectsChangedTarget(t *testing.T) {
	const yesterday, today = "2026-12-27", "2026-12-28"
	days := map[string]decimal.Decimal{yesterday: decimal.Zero, today: decimal.NewFromInt(1)}
	for _, tc := range []struct {
		name   string
		mutate func(*testing.T, *keyProbeTestFixture)
	}{
		{"rotated credential", func(t *testing.T, f *keyProbeTestFixture) {
			f.exec(t, `UPDATE accounts SET credentials=jsonb_set(credentials,'{api_key}','"changed"') WHERE id=$1`, f.ids.AccountID)
		}},
		{"changed channel configuration", func(t *testing.T, f *keyProbeTestFixture) {
			f.exec(t, `UPDATE upmon_channels SET revision=revision+1,recharge_multiplier=2 WHERE id=$1`, f.ids.ChannelID)
		}},
		{"changed key group", func(t *testing.T, f *keyProbeTestFixture) {
			f.exec(t, `UPDATE upmon_remote_keys SET name='changed' WHERE id=$1`, f.ids.KeyID)
		}},
		{"cleared binding", func(t *testing.T, f *keyProbeTestFixture) {
			f.exec(t, `UPDATE upmon_bindings SET ended_at=$2 WHERE id=$1`, f.ids.BindingID, f.at)
		}},
		{"changed rate within account rounding precision", func(t *testing.T, f *keyProbeTestFixture) {
			f.exec(t, `UPDATE upmon_groups SET effective_base_ratio=0.43212346 WHERE id=$1`, f.ids.GroupID)
		}},
		{"changed adaptive API base", func(t *testing.T, f *keyProbeTestFixture) {
			f.exec(t, `UPDATE accounts SET platform='deepseek', credentials=credentials ||
				'{"api_protocol":"adaptive", "api_base_urls":{"chat_completions":"https://other.example.test"}}'::jsonb
				WHERE id=$1`, f.ids.AccountID)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newKeyProbeTestFixture(t)
			tc.mutate(t, f)
			require.ErrorIs(t, f.repo.RecordUpMonKeyProbe(f.ctx, f.ids, f.at, days), errUpmonKeyProbeChanged)
			rows, err := f.upmon.ListDailyByChannel(f.ctx, f.ids.ChannelID, yesterday, today, f.ids.Timezone)
			require.NoError(t, err)
			require.Empty(t, rows)
		})
	}
}

func TestUpmonKeyProbeRecordsTodayWithoutYesterday(t *testing.T) {
	f := newKeyProbeTestFixture(t)
	const earlier, yesterday, today = "2026-12-26", "2026-12-27", "2026-12-28"
	positive := decimal.RequireFromString("0.00123456789")
	zero := map[string]decimal.Decimal{today: decimal.Zero}
	require.ErrorIs(t, f.repo.RecordUpMonKeyProbe(f.ctx, f.ids, f.at,
		map[string]decimal.Decimal{today: positive, earlier: decimal.Zero}), errUpmonKeyProbeDays)
	require.NoError(t, f.repo.RecordUpMonKeyProbe(f.ctx, f.ids, f.at, map[string]decimal.Decimal{today: positive}))
	rows, err := f.upmon.ListDailyByChannel(f.ctx, f.ids.ChannelID, yesterday, today, f.ids.Timezone)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, today, rows[0].BusinessDay)
	require.Equal(t, positive.String(), rows[0].LatestValue.String())

	require.NoError(t, f.repo.RecordUpMonKeyProbe(f.ctx, f.ids, f.at.Add(time.Minute),
		map[string]decimal.Decimal{today: decimal.Zero, yesterday: decimal.NewFromInt(3)}))
	require.NoError(t, f.repo.RecordUpMonKeyProbe(f.ctx, f.ids, f.at.Add(2*time.Minute), zero))
	rows, err = f.upmon.ListDailyByChannel(f.ctx, f.ids.ChannelID, yesterday, today, f.ids.Timezone)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.Equal(t, yesterday, rows[0].BusinessDay)
	require.Equal(t, "3", rows[0].LatestValue.String())
	require.Equal(t, service.UpMonProbeSource, rows[0].Source)
	require.Equal(t, int64(1), rows[0].Revision)
}
