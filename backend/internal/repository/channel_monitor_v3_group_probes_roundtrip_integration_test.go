//go:build integration

package repository

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// 保存路径要证明：分组探针真的落到 groups jsonb 并能读回，根级 probe 保持空，
// 旧实例试图写回共享探针时会被 CHECK 约束拦下。
func TestChannelMonitorV3UpdateConfigPersistsPerGroupProbes(t *testing.T) {
	ctx := context.Background()

	_, err := integrationDB.Exec(`UPDATE channel_monitor_v3_config
		SET probe = '{}'::jsonb, groups = '[]'::jsonb, version = 1, enabled = false WHERE id = 1`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = integrationDB.Exec(`UPDATE channel_monitor_v3_config
			SET probe = '{}'::jsonb, groups = '[]'::jsonb WHERE id = 1`)
	})

	repo := NewChannelMonitorV3Repository(integrationDB)
	cfg := service.ChannelMonitorV3Config{
		Enabled:                 true,
		CacheAverageWindowDays:  7,
		CacheAverageWindowValue: 7,
		CacheAverageWindowUnit:  "day",
		Groups: []service.ChannelMonitorV3Group{
			{
				GroupID:      41,
				Enabled:      true,
				ProbeEnabled: true,
				Probe: service.ChannelMonitorV3Probe{
					Endpoint:        "https://group-41.example",
					APIKeyEncrypted: "cipher-41",
					Provider:        "openai",
					PrimaryModel:    "gpt-5",
					IntervalSeconds: 60,
				},
			},
			{GroupID: 42, Enabled: true},
		},
	}

	saved, err := repo.UpdateConfig(ctx, cfg, 1)
	require.NoError(t, err)
	require.Equal(t, 2, saved.Version)

	got, err := repo.GetConfig(ctx)
	require.NoError(t, err)
	require.Len(t, got.Groups, 2)
	require.Equal(t, int64(41), got.Groups[0].GroupID)
	require.Equal(t, "https://group-41.example", got.Groups[0].Probe.Endpoint)
	require.Equal(t, "cipher-41", got.Groups[0].Probe.APIKeyEncrypted)
	require.Equal(t, "gpt-5", got.Groups[0].Probe.PrimaryModel)
	require.True(t, got.Groups[0].HasOwnProbe())
	require.False(t, got.Groups[1].HasOwnProbe())

	var rootProbe string
	require.NoError(t, integrationDB.QueryRow(
		`SELECT probe::text FROM channel_monitor_v3_config WHERE id = 1`).Scan(&rootProbe))
	require.JSONEq(t, `{}`, rootProbe)

	_, err = integrationDB.Exec(`UPDATE channel_monitor_v3_config
		SET probe = '{"endpoint":"https://legacy.example","primary_model":"legacy"}'::jsonb WHERE id = 1`)
	require.Error(t, err, "shared probe must be rejected by the CHECK constraint")
}

func TestChannelMonitorV3OrganicTrafficMatchesBoardRequests(t *testing.T) {
	db, client := newIsolatedIntegrationDB(t)
	ctx := t.Context()
	group := mustCreateGroup(t, client, &service.Group{Name: t.Name(), Platform: service.PlatformOpenAI})
	user := mustCreateUser(t, client, &service.User{})
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID, GroupID: &group.ID})
	account := mustCreateAccount(t, client, &service.Account{Name: t.Name(), Platform: group.Platform})
	repo := NewChannelMonitorV3Repository(db)
	start := time.Date(2026, 11, 8, 10, 0, 0, 0, time.UTC)
	observedAt := start.Add(4 * time.Minute)
	addError := func(at time.Time, agent string) {
		t.Helper()
		_, err := db.ExecContext(ctx, `INSERT INTO ops_error_logs
			(created_at, platform, group_id, error_phase, error_type, error_owner, status_code, user_agent)
			VALUES ($1, 'openai', $2, 'upstream', 'api_error', 'provider', 502, $3)`, at, group.ID, agent)
		require.NoError(t, err)
	}
	addUsage := func(at time.Time, id, agent string, cost int, requestType service.RequestType) {
		t.Helper()
		_, err := db.ExecContext(ctx, `INSERT INTO usage_logs
			(created_at, user_id, api_key_id, account_id, group_id, request_id, model, user_agent, actual_cost, request_type)
			VALUES ($1, $2, $3, $4, $5, $6, 'fixture-model', $7, $8, $9)`,
			at, user.ID, key.ID, account.ID, group.ID, id, agent, cost, requestType)
		require.NoError(t, err)
	}
	addError(start.Add(-time.Second), "ordinary-client")
	addError(start.Add(time.Second), service.ProbeUserAgent)
	addError(observedAt.Add(time.Second), "ordinary-client")
	addUsage(start, "probe-usage", service.ProbeUserAgent, 1, service.RequestTypeStream)
	addUsage(start, "placeholder", "ordinary-client", 0, service.RequestTypeSync)
	addUsage(start, "policy-billing", "ordinary-client", 1, service.RequestTypeCyberBlocked)
	addUsage(observedAt, "future-usage", "ordinary-client", 1, service.RequestTypeStream)
	busy, err := repo.GroupHasOrganicTraffic(ctx, group.ID, start, observedAt)
	require.NoError(t, err)
	require.False(t, busy, "excluded usage rows must not suppress a probe")

	addError(start, "ordinary-client")
	busy, err = repo.GroupHasOrganicTraffic(ctx, group.ID, start, observedAt)
	require.NoError(t, err)
	require.True(t, busy, "a recorded real request failure is still real traffic")

	start = observedAt
	observedAt = start.Add(time.Second)
	busy, err = repo.GroupHasOrganicTraffic(ctx, group.ID, start, observedAt)
	require.NoError(t, err)
	require.True(t, busy, "a recorded real request success suppresses a probe")
}
