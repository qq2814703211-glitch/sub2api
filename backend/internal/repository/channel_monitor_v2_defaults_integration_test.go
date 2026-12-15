//go:build integration

package repository

import (
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	dbmigrations "github.com/Wei-Shaw/sub2api/migrations"
	"github.com/stretchr/testify/require"
)

func TestChannelMonitorV2QwenAggregationAndPersistencePostgres(t *testing.T) {
	db, client := newIsolatedIntegrationDB(t)
	ctx := t.Context()
	r := NewChannelMonitorV2Repository(db, nil)

	// 造两条真实流量：grok 分组与 qwen 分组各一条成功请求。
	u := mustCreateUser(t, client, &service.User{Email: "v2-defaults@example.invalid", PasswordHash: "fixture"})
	grok := mustCreateGroup(t, client, &service.Group{Name: "defaults-grok", Platform: service.PlatformGrok, RateMultiplier: 1})
	qwen := mustCreateGroup(t, client, &service.Group{Name: "defaults-qwen", Platform: service.PlatformQwen, RateMultiplier: 1})
	k := mustCreateApiKey(t, client, &service.APIKey{Name: "fixture", Key: "v2-defaults-fixture", UserID: u.ID})
	grokAccount := mustCreateAccount(t, client, &service.Account{Name: "grok-acc", Type: service.AccountTypeAPIKey, Platform: service.PlatformGrok})
	qwenAccount := mustCreateAccount(t, client, &service.Account{Name: "qwen-acc", Type: service.AccountTypeAPIKey, Platform: service.PlatformQwen})

	at := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Minute)
	insertUsage := func(groupID, accountID int64, model string) {
		t.Helper()
		_, err := db.ExecContext(ctx, `
			INSERT INTO usage_logs (user_id, api_key_id, account_id, group_id, model, requested_model,
			                        created_at, actual_cost, first_token_ms, duration_ms)
			VALUES ($1, $2, $3, $4, $5, $5, $6, 1, 800, 1200)`,
			u.ID, k.ID, accountID, groupID, model, at)
		require.NoError(t, err)
	}
	insertUsage(grok.ID, grokAccount.ID, "grok-4.5")
	insertUsage(qwen.ID, qwenAccount.ID, "qwen3.6-plus")

	_, err := db.ExecContext(ctx, `INSERT INTO ops_error_logs(created_at,platform,group_id,model,error_phase,error_type,error_owner,status_code,error_body,error_message) VALUES($1,'qwen',$2,'qwen3.6-plus','upstream','api_error','provider',400,'{"error":{"code":"Arrearage"}}','provider rejected request')`, at, qwen.ID)
	require.NoError(t, err)
	require.NoError(t, r.RecomputeRange(ctx, at.Add(-time.Minute), at.Add(2*time.Minute)))

	filter := service.ChannelMonitorV2Filter{
		Start: at.Add(-time.Minute), End: at.Add(time.Minute), Bucket: time.Minute,
	}

	svc := service.NewChannelMonitorV2Service(r)
	factory, err := svc.GetConfig(ctx)
	require.NoError(t, err)
	require.Contains(t, factory.Platforms, service.ChannelMonitorV2PlatformConfig{Platform: "qwen", Enabled: true, Models: []string{}})
	filter.Platforms = []string{"qwen"}
	view, err := r.GetSnapshot(ctx, filter, *factory, true)
	require.NoError(t, err)
	require.EqualValues(t, 1, view.Metrics.SuccessRequests)
	errors, err := r.GetErrors(ctx, filter, *factory, true)
	require.NoError(t, err)
	require.Len(t, errors.Items, 1)
	require.Equal(t, "quota_or_balance", errors.Items[0].Category)
	require.Len(t, errors.Items[0].Details, 1)
	factory.Platforms = []service.ChannelMonitorV2PlatformConfig{{Platform: "qwen", Enabled: true, Models: []string{"qwen3.6-plus"}}}
	_, err = svc.UpdateConfig(ctx, *factory, factory.Version, u.ID)
	require.NoError(t, err)
	got, err := svc.GetConfig(ctx)
	require.NoError(t, err)
	require.Equal(t, factory.Platforms, got.Platforms)
	filter.Platforms = []string{"grok"}
	view, err = r.GetSnapshot(ctx, filter, *got, true)
	require.NoError(t, err)
	require.Zero(t, view.Metrics.RequestCount)
}
func TestChannelMonitorV2QwenMigrationPreservesCustomPlatforms(t *testing.T) {
	db, _ := newIsolatedIntegrationDB(t)
	migration, err := dbmigrations.FS.ReadFile("925_channel_monitor_qwen_provider_v2_defaults.sql")
	require.NoError(t, err)
	// Reset through the database factory value, then remove Qwen to reproduce 194.
	_, err = db.Exec(`UPDATE channel_monitor_v2_config SET platforms=DEFAULT`)
	require.NoError(t, err)
	_, err = db.Exec(`UPDATE channel_monitor_v2_config SET platforms=platforms - 6`)
	require.NoError(t, err)
	var original string
	require.NoError(t, db.QueryRow(`SELECT platforms::text FROM channel_monitor_v2_config`).Scan(&original))
	for _, tc := range []struct {
		name, change string
		upgraded     bool
	}{{"factory", "platforms", true}, {"changed model list", `jsonb_set(platforms,'{0,models}','["custom"]')`, false}, {"reordered", "(platforms - 0) || jsonb_build_array(platforms->0)", false}, {"extra field", `jsonb_set(platforms,'{1,custom}','true')`, false}} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := db.Exec(`UPDATE channel_monitor_v2_config SET platforms=$1::jsonb`, original)
			require.NoError(t, err)
			_, err = db.Exec(`UPDATE channel_monitor_v2_config SET platforms=` + tc.change)
			require.NoError(t, err)
			var before, after string
			var version int
			require.NoError(t, db.QueryRow(`SELECT platforms::text,version FROM channel_monitor_v2_config`).Scan(&before, &version))
			for i := 0; i < 2; i++ {
				_, err = db.Exec(string(migration))
				require.NoError(t, err)
			}
			var actualVersion int
			var hasQwen bool
			require.NoError(t, db.QueryRow(`SELECT platforms::text,version,platforms @> '[{"platform":"qwen","enabled":true}]'::jsonb FROM channel_monitor_v2_config`).Scan(&after, &actualVersion, &hasQwen))
			require.Equal(t, tc.upgraded, hasQwen)
			if tc.upgraded {
				require.Equal(t, version+1, actualVersion)
			} else {
				require.Equal(t, before, after)
				require.Equal(t, version, actualVersion)
			}
		})
	}
}
func TestChannelMonitorV3QwenProbePersistencePostgres(t *testing.T) {
	db, client := newIsolatedIntegrationDB(t)
	repo := NewChannelMonitorV3Repository(db)
	svc := service.NewChannelMonitorV3Service(repo)
	ctx := t.Context()
	cfg, err := svc.GetConfig(ctx)
	require.NoError(t, err)
	group := mustCreateGroup(t, client, &service.Group{Name: "v3-qwen", Platform: service.PlatformQwen, RateMultiplier: 1})
	cfg.Enabled = true
	cfg.Groups = []service.ChannelMonitorV3Group{{GroupID: group.ID, Enabled: true, ProbeEnabled: true, Probe: service.ChannelMonitorV3Probe{Provider: "qwen", Endpoint: "https://coding.dashscope.aliyuncs.com/v1", PrimaryModel: "qwen-plus", IntervalSeconds: 120}}}
	_, err = svc.UpdateConfig(ctx, *cfg, cfg.Version, 1)
	require.NoError(t, err)
	got, err := svc.GetConfig(ctx)
	require.NoError(t, err)
	require.Len(t, got.Groups, 1)
	g := got.Groups[0]
	require.Empty(t, g.Probe.Provider)
	require.Equal(t, service.PlatformQwen, g.Platform)
	require.Equal(t, "qwen-plus", g.Probe.PrimaryModel)
	require.True(t, g.APIKeySet)
	require.Empty(t, g.Probe.APIKeyEncrypted)
}
