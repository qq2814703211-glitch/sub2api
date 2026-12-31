//go:build integration

package repository

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/migrations"
	"github.com/stretchr/testify/require"
)

func TestUpmonRestoreReportedDebitsMigration(t *testing.T) {
	ctx := context.Background()
	tx, err := integrationDB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx,
		`INSERT INTO upmon_channels (stable_key, name, type, site_url, recharge_multiplier)
		VALUES ('legacy-debit-sub2api','Sub2API','sub2api','https://fixture.invalid',10),
		       ('legacy-debit-newapi','NewAPI','newapi','https://fixture.invalid',NULL)`)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx,
		`INSERT INTO upmon_daily (channel_id, scope, timezone, business_day, source, currency, latest_value, final_value, debit_basis)
		SELECT c.id, 'channel', 'UTC', v.day::date, v.source, 'USD', v.amount, v.amount, v.basis::jsonb
		FROM upmon_channels c JOIN (VALUES
		    ('sub2api','2026-12-29','upstream_refresh_normalized',0.25,'{"raw":"2.500000000000000001","channel_revision":2,"conversion":{"multiplier":"10","mode":"divide"}}'),
		    ('newapi','2026-12-29','upstream_refresh',0.6666666666666667,'{"raw":"1","channel_revision":1,"conversion":{"multiplier":"2","mode":"multiply","quota_per_unit":"3"}}'),
		    ('sub2api','2026-12-30','upstream_refresh_normalized',7,NULL),
		    ('sub2api','2026-12-31','upstream_refresh_normalized',0,NULL)
		) v(type, day, source, amount, basis) ON c.type = v.type WHERE c.stable_key = 'legacy-debit-' || v.type`)
	require.NoError(t, err)
	migration, err := migrations.FS.ReadFile("953_upstream_monitor_restore_reported_debits.sql")
	require.NoError(t, err)
	for range 2 {
		_, err = tx.ExecContext(ctx, string(migration))
		require.NoError(t, err)
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT trim_scale(d.final_value)::text, d.source, d.revision
		FROM upmon_daily d JOIN upmon_channels c ON c.id = d.channel_id
		WHERE c.stable_key LIKE 'legacy-debit-%' ORDER BY c.type, d.business_day`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	for _, want := range []struct {
		value, source string
		revision      int64
	}{
		{"0.3333333333333333", "upstream_refresh", 2},
		{"2.500000000000000001", "upstream_refresh_normalized", 2},
		{"7", "sub2api_closed_day_estimate", 2},
		{"0", "upstream_refresh_normalized", 1},
	} {
		require.True(t, rows.Next())
		var value, source string
		var revision int64
		require.NoError(t, rows.Scan(&value, &source, &revision))
		require.Equal(t, want.value, value)
		require.Equal(t, want.source, source)
		require.Equal(t, want.revision, revision)
	}
	require.False(t, rows.Next())
	require.NoError(t, rows.Err())
}
