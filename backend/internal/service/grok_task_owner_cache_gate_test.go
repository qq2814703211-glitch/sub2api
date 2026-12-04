//go:build unit

package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The token cache fast path returns before the durable row is ever consulted.
// A task-owner lookup must not inherit that blind spot: the owner it was
// admitted for can be switched off, auto-pause on an expired credential, or
// enter a temp-unschedulable window while the cached token is still fresh.
//
// Every row below carries the SAME _token_version as the snapshot, which is
// what makes this a distinct gap from the version-bump reread: the account
// state can move without any token rotation.
func TestTaskOwnerCredentialGateRevalidatesSameVersionBeforeCacheHit(t *testing.T) {
	future := time.Now().Add(time.Hour)
	past := time.Now().Add(-time.Hour)

	for _, tc := range []struct {
		name    string
		mutate  func(*Account)
		wantErr bool
	}{
		{name: "same version owner only paused for admission", mutate: func(*Account) {}},
		{name: "same version owner disabled", mutate: func(a *Account) { a.Status = StatusDisabled }, wantErr: true},
		{name: "same version owner credential expired", mutate: func(a *Account) {
			a.AutoPauseOnExpired = true
			a.ExpiresAt = &past
		}, wantErr: true},
		{name: "same version owner in temp cooldown", mutate: func(a *Account) {
			a.TempUnschedulableUntil = &future
		}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selected := taskOwnerOAuthRow(t)
			latest := taskOwnerOAuthRow(t)
			// Same version, different state: no rotation happened.
			latest.Credentials["_token_version"] = selected.GetCredentialAsInt64("_token_version")
			tc.mutate(latest)
			repo := &taskOwnerRowSequenceRepo{rows: []*Account{latest}}
			// A cache entry that would short-circuit the whole read if the
			// provider trusted it: the token matches and is far from expiry.
			cache := &grokTokenCacheForProviderTest{token: selected.GetGrokAccessToken()}
			provider := NewGrokTokenProvider(repo, cache)

			token, err := provider.GetAccessToken(WithTaskOwnerCredentialOnly(context.Background()), selected)

			require.Equal(t, 1, repo.reads, "the durable row must be read once before the cache is trusted")
			if tc.wantErr {
				require.ErrorIs(t, err, errOAuthRefreshAccountStateChanged)
				require.Empty(t, token, "a refused owner must not be served the cached token")
			} else {
				require.NoError(t, err)
				require.Equal(t, selected.GetGrokAccessToken(), token)
			}
		})
	}
}

// Fail closed: the marker path reads the durable row and refuses to proceed
// when that read fails. Falling back to the snapshot would mean polling with a
// credential whose current state nobody observed.
func TestTaskOwnerCredentialGateFailsClosedWhenDurableRowIsUnreadable(t *testing.T) {
	for _, tc := range []struct {
		name string
		repo AccountRepository
	}{
		{name: "repository missing", repo: nil},
		{name: "repository returns nil row", repo: &taskOwnerRowSequenceRepo{rows: []*Account{nil}}},
		{name: "repository returns no rows", repo: &taskOwnerRowSequenceRepo{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selected := taskOwnerOAuthRow(t)
			cache := &grokTokenCacheForProviderTest{token: selected.GetGrokAccessToken()}
			provider := NewGrokTokenProvider(tc.repo, cache)

			token, err := provider.GetAccessToken(WithTaskOwnerCredentialOnly(context.Background()), selected)

			require.ErrorIs(t, err, errOAuthRefreshAccountRereadFailed)
			require.Empty(t, token, "an unreadable owner state must never fall back to the snapshot token")
		})
	}
}

// The scope guard for gap 1: an unmarked request whose token version did not
// move keeps the original behaviour exactly. A fresh cached token is still
// returned without a durable revalidation, because nothing about ordinary
// traffic changed.
func TestTokenCacheFastPathUnchangedWithoutTaskOwnerMarker(t *testing.T) {
	selected := taskOwnerOAuthRow(t)
	selected.Schedulable = true
	// The row on disk says the account was disabled, and the version did not
	// move. Ordinary traffic never looks, so the cached token still wins.
	latest := taskOwnerOAuthRow(t)
	latest.Status = StatusDisabled
	repo := &taskOwnerRowSequenceRepo{rows: []*Account{latest}}
	cache := &grokTokenCacheForProviderTest{token: selected.GetGrokAccessToken()}
	provider := NewGrokTokenProvider(repo, cache)

	token, err := provider.GetAccessToken(context.Background(), selected)

	require.NoError(t, err)
	require.Equal(t, selected.GetGrokAccessToken(), token)
	require.Zero(t, repo.reads, "unmarked requests keep the cache fast path and read nothing")
}
