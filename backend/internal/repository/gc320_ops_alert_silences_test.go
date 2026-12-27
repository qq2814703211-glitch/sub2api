//go:build integration

package repository

import (
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestGC320DD05AlertSilenceExactScope(t *testing.T) {
	repo := NewOpsRepository(integrationDB)
	now := time.Now().UTC()
	groupID := int64(17)
	region := "local"
	for _, scope := range []service.OpsAlertSilence{
		{RuleID: 12201, Until: now.Add(time.Hour)},
		{RuleID: 12202, Platform: "openai", GroupID: &groupID, Region: &region, Until: now.Add(time.Hour)},
	} {
		created, err := repo.CreateAlertSilence(t.Context(), &scope)
		require.NoError(t, err)
		t.Cleanup(func() {
			_, err := integrationDB.Exec("DELETE FROM ops_alert_silences WHERE id = $1", created.ID)
			require.NoError(t, err)
		})
		check := func(want bool, platform string, group *int64, region *string, at time.Time) {
			t.Helper()
			active, err := repo.IsAlertSilenced(t.Context(), scope.RuleID, platform, group, region, at)
			require.NoError(t, err)
			require.Equal(t, want, active)
		}
		check(true, scope.Platform, scope.GroupID, scope.Region, now)
		check(false, "anthropic", scope.GroupID, scope.Region, now)
		check(false, scope.Platform, scope.GroupID, scope.Region, now.Add(2*time.Hour))
	}
}
