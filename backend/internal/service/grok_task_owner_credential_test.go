//go:build unit

package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// taskOwnerRowSequenceRepo serves successive account rows so a test can prove
// the credential layer revalidates each row it actually reads (DB reread after
// a token version bump, the row returned by a refresh, the row observed while
// waiting for another worker's refresh) instead of trusting the snapshot the
// selection started from.
type taskOwnerRowSequenceRepo struct {
	AccountRepository
	rows  []*Account
	reads int
}

func (r *taskOwnerRowSequenceRepo) GetByID(context.Context, int64) (*Account, error) {
	r.reads++
	if len(r.rows) == 0 {
		return nil, errors.New("no rows configured")
	}
	index := r.reads - 1
	if index >= len(r.rows) {
		index = len(r.rows) - 1
	}
	return r.rows[index], nil
}

func (r *taskOwnerRowSequenceRepo) UpdateGrokOAuthCredentialsIfUnchanged(
	context.Context, int64, map[string]any, *int64, map[string]any,
) (bool, error) {
	return true, nil
}

// taskOwnerOAuthRow is the production shape of account 504: a Grok OAuth owner
// that is active and unexpired but paused for new traffic (Schedulable=false).
func taskOwnerOAuthRow(t *testing.T) *Account {
	t.Helper()
	return taskOwnerOAuthRowExpiring(t, 6*time.Hour)
}

// taskOwnerOAuthRowExpiring builds the same owner with a chosen access-token
// lifetime. A lifetime inside grokTokenRefreshSkew forces the provider into its
// refresh path so a test can drive the rows that refresh actually reads.
func taskOwnerOAuthRowExpiring(t *testing.T, ttl time.Duration) *Account {
	t.Helper()
	expires := time.Now().Add(ttl)
	return &Account{
		ID: 504, Platform: PlatformGrok, Type: AccountTypeOAuth,
		Status: StatusActive, Schedulable: false, AutoPauseOnExpired: true, ExpiresAt: &expires,
		GroupIDs: []int64{24},
		Credentials: map[string]any{
			"access_token":   "task-owner-access",
			"refresh_token":  "task-owner-refresh",
			"expires_at":     expires.Format(time.RFC3339),
			"_token_version": int64(1),
		},
	}
}

// The task-owner marker only skips admission windows. Every account-state
// defect that IsSchedulable() also covers must survive on this path: a disabled
// account, an auto-paused expired credential, and a live temp-unschedulable
// window are credential defects, not traffic shaping.
func TestTaskOwnerCredentialGateKeepsAccountStateChecks(t *testing.T) {
	future := time.Now().Add(30 * time.Minute)
	past := time.Now().Add(-30 * time.Minute)

	for _, tc := range []struct {
		name    string
		mutate  func(*Account)
		wantErr bool
	}{
		{name: "only schedulable paused stays admitted", mutate: func(*Account) {}},
		{name: "rate limit window stays admitted", mutate: func(a *Account) { a.RateLimitResetAt = &future }},
		{name: "overload window stays admitted", mutate: func(a *Account) { a.OverloadUntil = &future }},
		{name: "status disabled", mutate: func(a *Account) { a.Status = StatusDisabled }, wantErr: true},
		{name: "status error", mutate: func(a *Account) { a.Status = StatusError }, wantErr: true},
		{name: "auto pause expired credential", mutate: func(a *Account) { a.ExpiresAt = &past }, wantErr: true},
		{name: "temp unschedulable in the future", mutate: func(a *Account) {
			a.TempUnschedulableUntil = &future
		}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner := taskOwnerOAuthRow(t)
			tc.mutate(owner)

			err := grokOAuthRequestAccountEligibilityErrorCtx(WithTaskOwnerCredentialOnly(context.Background()), owner)
			if tc.wantErr {
				require.ErrorIs(t, err, errOAuthRefreshAccountStateChanged)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// Control that keeps the marker honest: an unmarked request path still applies
// the full IsSchedulable() gate, so the bypass cannot leak into ordinary traffic.
func TestTaskOwnerCredentialGateStaysClosedWithoutMarker(t *testing.T) {
	owner := taskOwnerOAuthRow(t)

	require.ErrorIs(t, grokOAuthRequestAccountEligibilityErrorCtx(context.Background(), owner),
		errOAuthRefreshAccountStateChanged,
		"an unmarked request path must keep refusing an unschedulable owner")

	require.NoError(t, grokOAuthRequestAccountEligibilityErrorCtx(WithTaskOwnerCredentialOnly(context.Background()), owner),
		"the marker still admits an active owner that is only paused for new traffic")
}

// The DB reread after a token version bump returns a new row that the selection
// never saw. It must pass the same three account-state hard gates.
func TestTaskOwnerCredentialGateRevalidatesTokenVersionReread(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mutate  func(*Account)
		wantErr bool
	}{
		{name: "latest row still active and paused", mutate: func(*Account) {}},
		{name: "latest row disabled", mutate: func(a *Account) { a.Status = StatusDisabled }, wantErr: true},
		{name: "latest row credential expired", mutate: func(a *Account) {
			expired := time.Now().Add(-time.Hour)
			a.ExpiresAt = &expired
		}, wantErr: true},
		{name: "latest row in temp cooldown", mutate: func(a *Account) {
			blocked := time.Now().Add(time.Hour)
			a.TempUnschedulableUntil = &blocked
		}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selected := *taskOwnerOAuthRow(t)
			latest := *taskOwnerOAuthRow(t)
			latest.Credentials = map[string]any{
				"access_token":   "rotated-access",
				"refresh_token":  "task-owner-refresh",
				"expires_at":     selected.GetCredential("expires_at"),
				"_token_version": int64(2),
			}
			tc.mutate(&latest)
			repo := &taskOwnerRowSequenceRepo{rows: []*Account{&latest}}
			provider := NewGrokTokenProvider(repo, &grokTokenCacheForProviderTest{})

			token, err := provider.GetAccessToken(WithTaskOwnerCredentialOnly(context.Background()), &selected)

			require.Equal(t, 1, repo.reads, "the version check must observe exactly one durable row")
			if tc.wantErr {
				require.ErrorIs(t, err, errOAuthRefreshAccountStateChanged)
				require.Empty(t, token)
			} else {
				require.NoError(t, err)
				require.Equal(t, "rotated-access", token)
			}
		})
	}
}

// The row handed back by a real refresh is a new durable read as well. When it
// comes back disabled the refresh must fail instead of publishing its token.
func TestTaskOwnerCredentialGateRevalidatesRefreshedRow(t *testing.T) {
	// Inside the refresh skew so the provider really refreshes.
	selected := taskOwnerOAuthRowExpiring(t, 30*time.Minute)
	rotatedCredentials := func() map[string]any {
		return map[string]any{
			"access_token":   "post-refresh-access",
			"refresh_token":  "task-owner-refresh",
			"expires_at":     time.Now().Add(6 * time.Hour).Format(time.RFC3339),
			"_token_version": int64(2),
		}
	}

	// Positive control first: the ordinary "active but paused" owner keeps
	// refreshing, so the gate is not simply refusing every refresh.
	t.Run("active paused owner refreshes", func(t *testing.T) {
		refreshed := taskOwnerOAuthRow(t)
		refreshed.Credentials = rotatedCredentials()
		repo := &taskOwnerRowSequenceRepo{rows: []*Account{selected, refreshed}}
		provider := NewGrokTokenProvider(repo, nil)
		provider.SetRefreshAPI(NewOAuthRefreshAPI(repo, nil), &refreshAPIExecutorStub{
			needsRefresh: true,
			credentials:  rotatedCredentials(),
		})

		token, err := provider.GetAccessToken(WithTaskOwnerCredentialOnly(context.Background()), selected)

		require.NoError(t, err)
		require.Equal(t, "post-refresh-access", token)
	})

	t.Run("refresh returns a disabled row", func(t *testing.T) {
		disabled := taskOwnerOAuthRow(t)
		disabled.Status = StatusDisabled
		disabled.Credentials = rotatedCredentials()
		repo := &taskOwnerRowSequenceRepo{rows: []*Account{selected, disabled}}
		provider := NewGrokTokenProvider(repo, nil)
		provider.SetRefreshAPI(NewOAuthRefreshAPI(repo, nil), &refreshAPIExecutorStub{
			needsRefresh: true,
			credentials:  rotatedCredentials(),
		})

		token, err := provider.GetAccessToken(WithTaskOwnerCredentialOnly(context.Background()), selected)

		require.ErrorIs(t, err, errOAuthRefreshAccountStateChanged)
		require.Empty(t, token)
	})

	t.Run("refresh returns an expired row", func(t *testing.T) {
		expired := taskOwnerOAuthRow(t)
		past := time.Now().Add(-time.Hour)
		expired.ExpiresAt = &past
		expired.Credentials = rotatedCredentials()
		repo := &taskOwnerRowSequenceRepo{rows: []*Account{selected, expired}}
		provider := NewGrokTokenProvider(repo, nil)
		provider.SetRefreshAPI(NewOAuthRefreshAPI(repo, nil), &refreshAPIExecutorStub{
			needsRefresh: true,
			credentials:  rotatedCredentials(),
		})

		token, err := provider.GetAccessToken(WithTaskOwnerCredentialOnly(context.Background()), selected)

		require.ErrorIs(t, err, errOAuthRefreshAccountStateChanged)
		require.Empty(t, token)
	})

	t.Run("refresh returns a cooling down row", func(t *testing.T) {
		cooling := taskOwnerOAuthRow(t)
		blocked := time.Now().Add(time.Hour)
		cooling.TempUnschedulableUntil = &blocked
		cooling.Credentials = rotatedCredentials()
		repo := &taskOwnerRowSequenceRepo{rows: []*Account{selected, cooling}}
		provider := NewGrokTokenProvider(repo, nil)
		provider.SetRefreshAPI(NewOAuthRefreshAPI(repo, nil), &refreshAPIExecutorStub{
			needsRefresh: true,
			credentials:  rotatedCredentials(),
		})

		token, err := provider.GetAccessToken(WithTaskOwnerCredentialOnly(context.Background()), selected)

		require.ErrorIs(t, err, errOAuthRefreshAccountStateChanged)
		require.Empty(t, token)
	})
}

// While another worker holds the refresh lock the provider polls the durable
// row. That row is part of the same hard-gate contract.
func TestTaskOwnerCredentialGateRevalidatesWaitedRow(t *testing.T) {
	waitedCredentials := func() map[string]any {
		return map[string]any{
			"access_token":   "waiting-worker-access",
			"refresh_token":  "task-owner-refresh",
			"expires_at":     time.Now().Add(6 * time.Hour).Format(time.RFC3339),
			"_token_version": int64(2),
		}
	}

	t.Run("waited row active and paused", func(t *testing.T) {
		selected := taskOwnerOAuthRowExpiring(t, 30*time.Minute)
		rotated := taskOwnerOAuthRow(t)
		rotated.Credentials = waitedCredentials()
		repo := &taskOwnerRowSequenceRepo{rows: []*Account{rotated}}
		provider := NewGrokTokenProvider(repo, &grokTokenCacheForProviderTest{lockResult: false})
		provider.SetRefreshAPI(NewOAuthRefreshAPI(repo, &refreshAPICacheStub{lockResult: false}),
			&refreshAPIExecutorStub{needsRefresh: true})

		token, err := provider.GetAccessToken(WithTaskOwnerCredentialOnly(context.Background()), selected)

		require.NoError(t, err)
		require.Equal(t, "waiting-worker-access", token)
	})

	t.Run("waited row disabled", func(t *testing.T) {
		selected := taskOwnerOAuthRowExpiring(t, 30*time.Minute)
		blocked := taskOwnerOAuthRow(t)
		blocked.Status = StatusDisabled
		blocked.Credentials = waitedCredentials()
		repo := &taskOwnerRowSequenceRepo{rows: []*Account{blocked}}
		provider := NewGrokTokenProvider(repo, &grokTokenCacheForProviderTest{lockResult: false})
		provider.SetRefreshAPI(NewOAuthRefreshAPI(repo, &refreshAPICacheStub{lockResult: false}),
			&refreshAPIExecutorStub{needsRefresh: true})

		token, err := provider.GetAccessToken(WithTaskOwnerCredentialOnly(context.Background()), selected)

		require.ErrorIs(t, err, errOAuthRefreshAccountStateChanged)
		require.Empty(t, token)
	})

	t.Run("waited row cooling down", func(t *testing.T) {
		selected := taskOwnerOAuthRowExpiring(t, 30*time.Minute)
		cooling := taskOwnerOAuthRow(t)
		blocked := time.Now().Add(time.Hour)
		cooling.TempUnschedulableUntil = &blocked
		cooling.Credentials = waitedCredentials()
		repo := &taskOwnerRowSequenceRepo{rows: []*Account{cooling}}
		provider := NewGrokTokenProvider(repo, &grokTokenCacheForProviderTest{lockResult: false})
		provider.SetRefreshAPI(NewOAuthRefreshAPI(repo, &refreshAPICacheStub{lockResult: false}),
			&refreshAPIExecutorStub{needsRefresh: true})

		token, err := provider.GetAccessToken(WithTaskOwnerCredentialOnly(context.Background()), selected)

		require.ErrorIs(t, err, errOAuthRefreshAccountStateChanged)
		require.Empty(t, token)
	})

	t.Run("waited row credential expired", func(t *testing.T) {
		selected := taskOwnerOAuthRowExpiring(t, 30*time.Minute)
		expired := taskOwnerOAuthRow(t)
		past := time.Now().Add(-time.Hour)
		expired.ExpiresAt = &past
		expired.Credentials = waitedCredentials()
		repo := &taskOwnerRowSequenceRepo{rows: []*Account{expired}}
		provider := NewGrokTokenProvider(repo, &grokTokenCacheForProviderTest{lockResult: false})
		provider.SetRefreshAPI(NewOAuthRefreshAPI(repo, &refreshAPICacheStub{lockResult: false}),
			&refreshAPIExecutorStub{needsRefresh: true})

		token, err := provider.GetAccessToken(WithTaskOwnerCredentialOnly(context.Background()), selected)

		require.ErrorIs(t, err, errOAuthRefreshAccountStateChanged)
		require.Empty(t, token)
	})
}

// The first durable read inside the refresh lock is gated too: a disabled row
// must stop the refresh before the provider is called at all, so no upstream
// token-refresh request is spent on an account that has been switched off.
func TestTaskOwnerCredentialGateRejectsBeforeRefresh(t *testing.T) {
	selected := taskOwnerOAuthRowExpiring(t, 30*time.Minute)

	for _, tc := range []struct {
		name   string
		mutate func(*Account)
	}{
		{name: "disabled", mutate: func(a *Account) { a.Status = StatusDisabled }},
		{name: "credential expired", mutate: func(a *Account) {
			expired := time.Now().Add(-time.Hour)
			a.ExpiresAt = &expired
		}},
		{name: "temp cooldown", mutate: func(a *Account) {
			blocked := time.Now().Add(time.Hour)
			a.TempUnschedulableUntil = &blocked
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := taskOwnerOAuthRowExpiring(t, 30*time.Minute)
			tc.mutate(row)
			repo := &taskOwnerRowSequenceRepo{rows: []*Account{row}}
			executor := &refreshAPIExecutorStub{needsRefresh: true, credentials: map[string]any{
				"access_token": "must-not-be-issued", "refresh_token": "task-owner-refresh",
			}}
			provider := NewGrokTokenProvider(repo, nil)
			provider.SetRefreshAPI(NewOAuthRefreshAPI(repo, nil), executor)

			token, err := provider.GetAccessToken(WithTaskOwnerCredentialOnly(context.Background()), selected)

			require.ErrorIs(t, err, errOAuthRefreshAccountStateChanged)
			require.Empty(t, token)
			require.Zero(t, executor.refreshCalls, "a refused owner must not trigger a token refresh upstream")
		})
	}
}
