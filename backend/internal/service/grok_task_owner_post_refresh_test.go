//go:build unit

package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// taskOwnerPostRefreshRow builds one durable row for the post-refresh reread
// scenarios. Same ID and same _token_version either way: the account state moves
// without any token rotation, which is exactly the case a version-number gate
// cannot see.
func taskOwnerPostRefreshRow(t *testing.T, token string, version int64, status string, ttl time.Duration) *Account {
	t.Helper()
	expires := time.Now().Add(ttl)
	return &Account{
		ID: 504, Platform: PlatformGrok, Type: AccountTypeOAuth,
		Status: status, Schedulable: false, AutoPauseOnExpired: true, ExpiresAt: &expires,
		GroupIDs: []int64{24},
		Credentials: map[string]any{
			"access_token":   token,
			"refresh_token":  "task-owner-refresh",
			"expires_at":     expires.Format(time.RFC3339),
			"_token_version": version,
		},
	}
}

// The refresh path ends by reading the durable row again. Round 4 requires the
// marked path to gate that final row unconditionally: a refresh that returns a
// usable row must not publish a token for an owner whose durable row is
// disabled, auto-paused on an expired credential, or inside a live
// temp-unschedulable window — regardless of whether _token_version moved and
// regardless of the fact that this round already reread a row at entry.
func TestTaskOwnerPostRefreshRereadGatesSameVersionRow(t *testing.T) {
	// Entry row is inside the refresh skew, so the provider really refreshes.
	entryRow := func() *Account {
		row := taskOwnerPostRefreshRow(t, "entry-access", 1, StatusActive, 30*time.Minute)
		return row
	}
	// The row the refresh path itself reads under the lock: usable.
	refreshRow := func() *Account {
		return taskOwnerPostRefreshRow(t, "post-refresh-access", 1, StatusActive, 6*time.Hour)
	}

	for _, tc := range []struct {
		name   string
		mutate func(*Account)
	}{
		{name: "final row active", mutate: func(*Account) {}},
		{name: "final row disabled", mutate: func(a *Account) { a.Status = StatusDisabled }},
		{name: "final row credential expired", mutate: func(a *Account) {
			expired := time.Now().Add(-time.Hour)
			a.ExpiresAt = &expired
		}},
		{name: "final row in temp cooldown", mutate: func(a *Account) {
			blocked := time.Now().Add(time.Hour)
			a.TempUnschedulableUntil = &blocked
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			finalRow := refreshRow()
			finalRow.Credentials["_token_version"] = int64(1) // same version as the refresh row
			tc.mutate(finalRow)
			repo := &taskOwnerRowSequenceRepo{rows: []*Account{entryRow(), refreshRow(), finalRow}}
			cache := &grokTokenCacheForProviderTest{}
			provider := NewGrokTokenProvider(repo, cache)
			executor := &refreshAPIExecutorStub{needsRefresh: false}
			provider.SetRefreshAPI(NewOAuthRefreshAPI(repo, nil), executor)

			token, err := provider.GetAccessToken(WithTaskOwnerCredentialOnly(context.Background()), entryRow())

			require.Equal(t, 3, repo.reads, "entry reread, refresh reread, final same-version reread")
			require.Zero(t, executor.refreshCalls)
			switch tc.name {
			case "final row active":
				require.NoError(t, err)
				require.Equal(t, "post-refresh-access", token)
				require.NotEmpty(t, cache.setKey)
			default:
				require.ErrorIs(t, err, errOAuthRefreshAccountStateChanged)
				require.Empty(t, token, "a refused owner must not be handed the refreshed token")
				require.Empty(t, cache.setKey, "the refused row must not be published into the token cache")
			}
		})
	}
}

// Unmarked control for the same fixture: ordinary traffic keeps the original
// isStale gate, so a same-version row is not reread-gated and the refreshed
// token is still published. Nothing about the unmarked path changed.
func TestPostRefreshRereadUnchangedWithoutTaskOwnerMarker(t *testing.T) {
	selected := taskOwnerPostRefreshRow(t, "entry-access", 1, StatusActive, 30*time.Minute)
	selected.Schedulable = true
	refreshRow := taskOwnerPostRefreshRow(t, "post-refresh-access", 1, StatusActive, 6*time.Hour)
	refreshRow.Schedulable = true
	finalRow := taskOwnerPostRefreshRow(t, "post-refresh-access", 1, StatusDisabled, 6*time.Hour)
	finalRow.Schedulable = true
	repo := &taskOwnerRowSequenceRepo{rows: []*Account{refreshRow, finalRow}}
	cache := &grokTokenCacheForProviderTest{}
	provider := NewGrokTokenProvider(repo, cache)
	provider.SetRefreshAPI(NewOAuthRefreshAPI(repo, nil), &refreshAPIExecutorStub{needsRefresh: false})

	token, err := provider.GetAccessToken(context.Background(), selected)

	require.NoError(t, err)
	require.Equal(t, "post-refresh-access", token)
	require.NotEmpty(t, cache.setKey)
	require.Equal(t, 2, repo.reads, "refresh reread plus the version check; no entry reread without the marker")
}
