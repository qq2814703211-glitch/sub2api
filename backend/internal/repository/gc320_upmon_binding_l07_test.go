//go:build integration

package repository

// L07 acceptance: the request-time account rate snapshot is what history is
// attributed with; changing the account rate later never re-prices an earlier
// request, and the customer-facing charge (actual_cost) does not depend on it.
// Also checks the full and batched INSERT column orders round-trip the snapshot.
//
// Run:
//   go test -tags=integration -p 1 -count=1 -v -run '^TestGC320L07$' ./internal/repository

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

func TestGC320L07(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	accounts := newAccountRepositoryWithSQL(client, integrationDB, nil)
	upmon := NewUpstreamMonitorRepository(integrationDB)
	usageRepo := newUsageLogRepositoryWithSQL(client, integrationDB)
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())

	channel := upmonBindingTestChannel(t, upmon, suffix)
	group := upmonBindingTestGroup(t, upmon, channel.ID, "primary", "0.4", true)

	account := upmonBindingTestAccount(t, client, "bind-l07-"+suffix, 0.25, upmonBindingProbeExtra(true, true))
	user := mustCreateUser(t, client, &service.User{Email: "l07-" + suffix + "@test.local"})
	usageGroup := mustCreateGroup(t, client, &service.Group{Name: "l07-group-" + suffix})
	t.Cleanup(func() {
		_, err := integrationDB.ExecContext(ctx, `UPDATE groups SET deleted_at = NOW() WHERE id = $1`, usageGroup.ID)
		require.NoError(t, err)
	})
	key1 := mustCreateAPIKey(t, user.ID, usageGroup.ID)
	key2 := mustCreateAPIKey(t, user.ID, usageGroup.ID)
	key3 := mustCreateAPIKey(t, user.ID, usageGroup.ID)
	key4 := mustCreateAPIKey(t, user.ID, usageGroup.ID)

	// The account's request-time multiplier is the snapshot stored on the log.
	rateBefore := *mustAccountRate(t, accounts, account.ID)

	// Request 1 was priced while the account rate was 0.25 (base cost 2 -> 0.50).
	oldLog := &service.UsageLog{
		UserID: user.ID, APIKeyID: key1, AccountID: account.ID,
		Model: "claude-sonnet", InputTokens: 1000, OutputTokens: 1000,
		TotalCost: 2, ActualCost: 2, RateMultiplier: 1,
		AccountRateMultiplier: &rateBefore,
		// Anchored to the start of today rather than "one hour ago": the
		// suite runs under timezone.Init("UTC"), so during the first hour
		// after UTC midnight "one hour ago" was yesterday and this request
		// dropped out of GetAccountTodayStats, making the expected 1.3 flaky.
		CreatedAt: timezone.Today().Add(time.Second),
	}
	_, err := usageRepo.Create(ctx, oldLog)
	require.NoError(t, err)

	// The admin binds the account to the pinned group (baseline 0.4).
	loaded := upmonLoadAccountForEdit(t, accounts, account.ID)
	require.NoError(t, accounts.UpdateWithAccountBillingSettings(ctx, loaded, service.AccountBillingSettingsUpdate{
		Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{
			GroupID: group.ID, Revision: group.Revision,
		}},
	}))
	require.InDelta(t, 0.4, upmonReadAccountRate(t, account.ID), 1e-9)

	// Request 2 was priced at the new rate (0.4): snapshot 0.4.
	rateAfter := 0.4
	newLog := &service.UsageLog{
		UserID: user.ID, APIKeyID: key2, AccountID: account.ID,
		Model: "claude-sonnet", InputTokens: 1000, OutputTokens: 1000,
		TotalCost: 2, ActualCost: 2, RateMultiplier: 1,
		AccountRateMultiplier: &rateAfter,
		CreatedAt:             time.Now().UTC(),
	}
	_, err = usageRepo.Create(ctx, newLog)
	require.NoError(t, err)

	// History is attributed by each request's own snapshot: 2×0.25 + 2×0.4 = 1.3.
	stats, err := usageRepo.GetAccountTodayStats(ctx, account.ID)
	require.NoError(t, err)
	require.InDelta(t, 2*0.25+2*0.4, stats.Cost, 1e-9,
		"each request is priced at its own request-time snapshot, not the account's current rate")
	require.InDelta(t, 4.0, stats.StandardCost, 1e-9, "total_cost is unchanged by the account rate")
	require.InDelta(t, 4.0, stats.UserCost, 1e-9, "the customer-facing charge does not depend on the account rate")

	// Round-trip through the batched insert path as well: the account rate
	// snapshot must survive regardless of which insert path wrote the row.
	batched := &service.UsageLog{
		UserID: user.ID, APIKeyID: key3, AccountID: account.ID, RequestID: "l07-batched-" + suffix,
		Model: "claude-sonnet", InputTokens: 10, OutputTokens: 10,
		TotalCost: 1, ActualCost: 1, RateMultiplier: 1,
		AccountRateMultiplier: &rateBefore,
		CreatedAt:             time.Now().UTC(),
	}
	_, err = usageRepo.Create(ctx, batched)
	require.NoError(t, err)
	require.NoError(t, usageRepo.CreateBestEffort(ctx, &service.UsageLog{
		UserID: user.ID, APIKeyID: key4, AccountID: account.ID, RequestID: "l07-besteffort-" + suffix,
		Model: "claude-sonnet", InputTokens: 10, OutputTokens: 10,
		TotalCost: 1, ActualCost: 1, RateMultiplier: 1,
		AccountRateMultiplier: &rateAfter,
		CreatedAt:             time.Now().UTC(),
	}))

	var rates []float64
	rows, err := integrationDB.QueryContext(ctx,
		`SELECT account_rate_multiplier::float8 FROM usage_logs WHERE account_id = $1 ORDER BY id ASC`, account.ID)
	require.NoError(t, err)
	for rows.Next() {
		var r float64
		require.NoError(t, rows.Scan(&r))
		rates = append(rates, r)
	}
	require.NoError(t, rows.Err())
	_ = rows.Close()
	require.Len(t, rates, 4)
	require.InDelta(t, 0.25, rates[0], 1e-9)
	require.InDelta(t, 0.4, rates[1], 1e-9)
	require.InDelta(t, 0.25, rates[2], 1e-9, "batched insert keeps the snapshot column in order")
	require.InDelta(t, 0.4, rates[3], 1e-9, "best-effort batched insert keeps the snapshot column in order")
}

func mustAccountRate(t *testing.T, repo *accountRepository, id int64) *float64 {
	t.Helper()
	acct, err := repo.GetByID(context.Background(), id)
	require.NoError(t, err)
	require.NotNil(t, acct.RateMultiplier)
	return acct.RateMultiplier
}
