//go:build integration

package repository

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestUpmonRefreshIntervalScheduling(t *testing.T) {
	ctx := context.Background()
	writer := NewUpMonAdminRepositoryAdapter(NewUpstreamMonitorRepository(integrationDB), nil)
	reader, err := sql.Open("postgres", integrationDSN)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	repo := NewUpstreamMonitorRepository(reader)
	store := NewUpMonRefreshStore(repo, nil, nil)
	lease := NewUpMonRepoLease(repo)
	_, err = integrationDB.ExecContext(ctx, `DELETE FROM settings WHERE key=$1`, upmonRefreshIntervalSettingKey)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := integrationDB.ExecContext(ctx, `DELETE FROM settings WHERE key=$1`, upmonRefreshIntervalSettingKey)
		require.NoError(t, err)
	})
	seconds, err := readUpmonRefreshInterval(ctx, reader)
	require.NoError(t, err)
	require.Equal(t, service.UpMonDefaultRefreshIntervalSeconds, seconds)

	checkedAt := time.Now().UTC().Truncate(time.Microsecond).Add(-2 * time.Minute)
	create := func(name string, interval *int) uint {
		ch, err := repo.CreateChannel(ctx, UpmonChannelInput{
			Name: name, Type: "newapi", SiteURL: "https://" + name + ".example.test",
			MonitorEnabled: true, RefreshIntervalSeconds: interval,
		})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, repo.DeleteChannel(ctx, ch.ID)) })
		_, err = reader.ExecContext(ctx, `UPDATE upmon_channels SET last_checked_at=$2 WHERE id=$1`, ch.ID, checkedAt)
		require.NoError(t, err)
		return uint(ch.ID)
	}
	inherited := create("refresh-interval-inherited", nil)
	configured := create("refresh-interval-configured", new(60))
	verifyDue := func(wantInherited bool) {
		t.Helper()
		candidates, err := store.ListDueForRefresh(ctx)
		require.NoError(t, err)
		due := make(map[uint]bool, len(candidates))
		for _, candidate := range candidates {
			due[candidate.Config.ID] = true
		}
		require.Equal(t, wantInherited, due[inherited])
		require.True(t, due[configured])
	}
	verifyDue(false)
	require.NoError(t, writer.SetDefaultRefreshInterval(ctx, 90))
	verifyDue(true)
	_, acquired, err := lease.Acquire(ctx, inherited, "refresh-interval", time.Minute)
	require.NoError(t, err)
	require.True(t, acquired)
	t.Cleanup(func() { require.NoError(t, lease.Release(ctx, inherited, "refresh-interval")) })

	checkAt := checkedAt.Add(120 * time.Second)
	require.NoError(t, writer.SetDefaultRefreshInterval(ctx, 240))
	loaded, err := store.LoadRefreshChannelAt(ctx, inherited, true, checkAt)
	require.NoError(t, err)
	require.Nil(t, loaded, "the lease recheck reads the interval that changed after candidate selection")
	loaded, err = store.LoadRefreshChannelAt(ctx, configured, true, checkAt)
	require.NoError(t, err)
	require.NotNil(t, loaded)
	loaded, err = store.LoadRefreshChannelAt(ctx, inherited, false, checkAt)
	require.NoError(t, err)
	require.NotNil(t, loaded, "manual refresh ignores elapsed time")

	for _, value := range []string{"2147483648", "not a number", "0"} {
		_, err := integrationDB.ExecContext(ctx, `UPDATE settings SET value=$2 WHERE key=$1`, upmonRefreshIntervalSettingKey, value)
		require.NoError(t, err)
		seconds, err := readUpmonRefreshInterval(ctx, reader)
		require.NoError(t, err)
		require.Equal(t, service.UpMonDefaultRefreshIntervalSeconds, seconds)
	}
}

func TestUpmonRefreshIntervalKeyProbe(t *testing.T) {
	f := newKeyProbeTestFixture(t)
	writer := NewUpMonAdminRepositoryAdapter(f.upmon, nil)
	t.Cleanup(func() { f.exec(t, `DELETE FROM settings WHERE key=$1`, upmonRefreshIntervalSettingKey) })
	f.exec(t, `UPDATE upmon_remote_keys SET last_seen_at=$2 WHERE id=$1`, f.ids.KeyID, f.at)

	require.NoError(t, writer.SetDefaultRefreshInterval(f.ctx, 30))
	checkAt := f.at.Add(45 * time.Second)
	targets, err := f.repo.ListDueUpMonKeyProbes(f.ctx, checkAt, 20)
	require.NoError(t, err)
	require.Empty(t, targets, "an explicit 120-second interval wins")

	f.exec(t, `UPDATE upmon_channels SET refresh_interval_seconds=NULL WHERE id=$1`, f.ids.ChannelID)
	targets, err = f.repo.ListDueUpMonKeyProbes(f.ctx, checkAt, 20)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.Equal(t, f.ids.KeyID, targets[0].KeyID)

	require.NoError(t, writer.SetDefaultRefreshInterval(f.ctx, 60))
	targets, err = f.repo.ListDueUpMonKeyProbes(f.ctx, checkAt, 20)
	require.NoError(t, err)
	require.Empty(t, targets)
}
