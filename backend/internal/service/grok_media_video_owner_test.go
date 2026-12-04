package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

// videoOwnerFixedRowRepo answers GetByID with one durable row. It lives in this
// untagged test file so the untagged build keeps compiling: the richer
// sequence fake in grok_task_owner_credential_test.go is unit-tagged.
type videoOwnerFixedRowRepo struct {
	AccountRepository
	row *Account
}

func (r *videoOwnerFixedRowRepo) GetByID(context.Context, int64) (*Account, error) {
	return r.row, nil
}

// videoOwnerLookupRepo counts GetByID calls so a test can prove the scheduler's
// normal path never reaches the credential-only fallback.
type videoOwnerLookupRepo struct {
	AccountRepository
	accounts []Account
	reads    int
}

func (r *videoOwnerLookupRepo) GetByID(_ context.Context, id int64) (*Account, error) {
	r.reads++
	for i := range r.accounts {
		if r.accounts[i].ID == id {
			return &r.accounts[i], nil
		}
	}
	return nil, errors.New("account not found")
}

func (r *videoOwnerLookupRepo) ListSchedulableByGroupIDAndPlatform(_ context.Context, _ int64, platform string) ([]Account, error) {
	var result []Account
	for _, acc := range r.accounts {
		if acc.Platform == platform {
			result = append(result, acc)
		}
	}
	return result, nil
}

// newVideoOwnerLookupService builds the fixture the video lookup path uses: the
// sticky binding for the task owner is written before use, and the concurrency
// service answers the slot request the scheduler performs.
func newVideoOwnerLookupService(t *testing.T, accounts []Account, full bool) (*OpenAIGatewayService, *videoOwnerLookupRepo, int64) {
	t.Helper()
	groupID := int64(24)
	cfg := &config.Config{}
	cfg.Gateway.OpenAIScheduler.StickyEscapeEnabled = true
	cfg.Gateway.Scheduling.StickySessionWaitTimeout = 2 * time.Second
	cfg.Gateway.Scheduling.StickySessionMaxWaiting = 7
	repo := &videoOwnerLookupRepo{accounts: accounts}
	acquireResults := make(map[int64]bool, len(accounts))
	for _, acc := range accounts {
		acquireResults[acc.ID] = !full
	}
	svc := &OpenAIGatewayService{
		accountRepo:        repo,
		cache:              &schedulerTestGatewayCache{},
		cfg:                cfg,
		concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{acquireResults: acquireResults}),
		// Grok OAuth accounts read their token through this provider; without it
		// getRequestCredential reports the provider as unavailable. tokenCache is
		// nil so the provider reads the account row directly, exactly like the
		// production build does when the cache is cold.
		grokTokenProvider: NewGrokTokenProvider(repo, nil),
	}
	return svc, repo, groupID
}

func videoOwnerAccount(groupID int64) Account {
	return Account{ID: 504, Platform: PlatformGrok, Type: AccountTypeAPIKey,
		Status: StatusActive, Schedulable: false, Concurrency: 50, GroupIDs: []int64{groupID},
		Credentials: map[string]any{"api_key": "test-key"}}
}

// TestLoadVideoRequestBoundAccountAdmitsUnschedulableOwner is the regression this
// card exists for: production account 504 is status=active, schedulable=false,
// holds no cooldown windows, and still owns a done+billed video task.
func TestLoadVideoRequestBoundAccountAdmitsUnschedulableOwner(t *testing.T) {
	owner := videoOwnerAccount(24)
	svc, _, groupID := newVideoOwnerLookupService(t, []Account{owner}, false)

	acc, err := svc.LoadVideoRequestBoundAccount(context.Background(), owner.ID, &groupID, PlatformGrok)

	require.NoError(t, err)
	require.NotNil(t, acc)
	require.EqualValues(t, 504, acc.ID)
}

// Refusals that are about the owner's identity or credential must stay refusals.
func TestLoadVideoRequestBoundAccountRejectsBrokenOwners(t *testing.T) {
	future := time.Now().Add(30 * time.Minute)
	past := time.Now().Add(-30 * time.Minute)

	for _, tc := range []struct {
		name   string
		mutate func(*Account)
	}{
		{name: "status not active", mutate: func(a *Account) { a.Status = StatusDisabled }},
		{name: "status error", mutate: func(a *Account) { a.Status = StatusError }},
		{name: "group does not contain groupID", mutate: func(a *Account) { a.GroupIDs = []int64{25} }},
		{name: "platform mismatch", mutate: func(a *Account) { a.Platform = PlatformOpenAI }},
		{name: "temp unschedulable in the future", mutate: func(a *Account) { a.TempUnschedulableUntil = &future }},
		{name: "credential expired with auto pause", mutate: func(a *Account) {
			a.AutoPauseOnExpired = true
			a.ExpiresAt = &past
		}},
		{name: "credential missing", mutate: func(a *Account) { a.Credentials = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner := videoOwnerAccount(24)
			tc.mutate(&owner)
			svc, _, groupID := newVideoOwnerLookupService(t, []Account{owner}, false)

			acc, err := svc.LoadVideoRequestBoundAccount(context.Background(), owner.ID, &groupID, PlatformGrok)

			require.ErrorIs(t, err, ErrNoAvailableAccounts)
			require.Nil(t, acc)
		})
	}
}

// Production account 504 is platform=grok, type=oauth, schedulable=false. The
// credential path for Grok OAuth re-checks scheduling eligibility inside
// GrokTokenProvider.GetAccessToken, so the fallback must still return the owner:
// otherwise the whole bypass is unreachable for the accounts it exists for.
func TestLoadVideoRequestBoundAccountAdmitsUnschedulableOAuthOwner(t *testing.T) {
	groupID := int64(24)
	expires := time.Now().Add(6 * time.Hour)
	owner := Account{ID: 504, Platform: PlatformGrok, Type: AccountTypeOAuth,
		Status: StatusActive, Schedulable: false, Concurrency: 50, GroupIDs: []int64{groupID},
		AutoPauseOnExpired: true, ExpiresAt: &expires,
		Credentials: map[string]any{
			"access_token":  "test-access-token",
			"refresh_token": "test-refresh-token",
			"expires_at":    expires.Format(time.RFC3339),
		}}
	svc, _, _ := newVideoOwnerLookupService(t, []Account{owner}, false)

	acc, err := svc.LoadVideoRequestBoundAccount(context.Background(), owner.ID, &groupID, PlatformGrok)

	require.NoError(t, err)
	require.NotNil(t, acc)
	require.EqualValues(t, 504, acc.ID)
}

// The bypass is scoped to the credential-only path: an ordinary request-path
// token read must still refuse a Grok OAuth account whose scheduling flags are
// off, or this change would silently reopen admission for all traffic.
//
// The marker does not hand out credentials blindly either: it reads the durable
// row first, so the fixture provides one.
func TestGrokOAuthRequestEligibilityStaysGatedOutsideTaskOwnerLookup(t *testing.T) {
	expires := time.Now().Add(6 * time.Hour)
	owner := Account{ID: 504, Platform: PlatformGrok, Type: AccountTypeOAuth,
		Status: StatusActive, Schedulable: false, GroupIDs: []int64{24},
		Credentials: map[string]any{
			"access_token":  "test-access-token",
			"refresh_token": "test-refresh-token",
			"expires_at":    expires.Format(time.RFC3339),
		}}
	durable := owner
	provider := NewGrokTokenProvider(&videoOwnerFixedRowRepo{row: &durable}, nil)

	_, err := provider.GetAccessToken(context.Background(), &owner)
	require.ErrorIs(t, err, errOAuthRefreshAccountStateChanged,
		"an unmarked request path must still refuse an unschedulable Grok OAuth account")

	_, err = provider.GetAccessToken(WithTaskOwnerCredentialOnly(context.Background()), &owner)
	require.NoError(t, err, "the task-owner marker is what unlocks the credential read")
}

// An expired temp-unschedulable window is history, not a current credential defect.
func TestLoadVideoRequestBoundAccountAdmitsOwnerAfterWindowExpired(t *testing.T) {
	expired := time.Now().Add(-time.Minute)
	owner := videoOwnerAccount(24)
	owner.TempUnschedulableUntil = &expired
	svc, _, groupID := newVideoOwnerLookupService(t, []Account{owner}, false)

	acc, err := svc.LoadVideoRequestBoundAccount(context.Background(), owner.ID, &groupID, PlatformGrok)

	require.NoError(t, err)
	require.EqualValues(t, 504, acc.ID)
}

// The admission gates the card names must not be consulted: rate-limit and
// overload windows on an otherwise healthy owner are shaping for new traffic.
func TestLoadVideoRequestBoundAccountIgnoresTrafficShapingWindows(t *testing.T) {
	until := time.Now().Add(45 * time.Minute)
	owner := videoOwnerAccount(24)
	owner.RateLimitResetAt = &until
	owner.OverloadUntil = &until
	svc, _, groupID := newVideoOwnerLookupService(t, []Account{owner}, false)

	acc, err := svc.LoadVideoRequestBoundAccount(context.Background(), owner.ID, &groupID, PlatformGrok)

	require.NoError(t, err)
	require.EqualValues(t, 504, acc.ID)
}

// The fallback must hand the handler a servable selection: an unschedulable
// owner plus an empty WaitPlan would be rejected with 503 before any upstream.
func TestSelectMediaVideoRequestAccountFallsBackToTaskOwnerCredential(t *testing.T) {
	owner := videoOwnerAccount(24)
	svc, _, groupID := newVideoOwnerLookupService(t, []Account{owner}, false)
	require.NoError(t, svc.BindGrokMediaVideoRequestAccount(context.Background(), &groupID, "task", 10, 20, owner.ID))
	sessionHash := GrokMediaVideoRequestSessionHash("task", 10, 20)

	selection, decision, err := svc.SelectMediaVideoRequestAccount(
		context.Background(), &groupID, sessionHash, owner.ID, "", PlatformGrok)

	require.NoError(t, err)
	require.NotNil(t, selection)
	require.NotNil(t, selection.Account)
	require.EqualValues(t, 504, selection.Account.ID)
	require.False(t, selection.Acquired, "a credential-only lookup must not claim a concurrency slot eagerly")
	require.Equal(t, OpenAIScheduleLayerTaskOwnerCredentialOnly, decision.Layer)
	require.Equal(t, "task_owner_credential_only", decision.Layer)
	require.True(t, decision.StickySessionHit)
	require.EqualValues(t, 504, decision.SelectedAccountID)
	require.NotNil(t, selection.WaitPlan, "handler answers 503 when WaitPlan is nil")
	require.EqualValues(t, 504, selection.WaitPlan.AccountID)
	require.Equal(t, owner.Concurrency, selection.WaitPlan.MaxConcurrency)
	require.Equal(t, 2*time.Second, selection.WaitPlan.Timeout)
	require.Equal(t, 7, selection.WaitPlan.MaxWaiting)
}

// When the scheduler serves the owner normally, the credential-only fallback must
// not run at all. Two independent witnesses: the schedule layer stays the
// scheduler's own (the fallback overwrites it), and the account is read fewer
// times than the fallback path — which needs its own GetByID on top of whatever
// the scheduler already did.
func TestSelectMediaVideoRequestAccountSchedulerHitSkipsFallback(t *testing.T) {
	healthy := videoOwnerAccount(24)
	healthy.Schedulable = true
	svc, hitRepo, groupID := newVideoOwnerLookupService(t, []Account{healthy}, false)
	require.NoError(t, svc.BindGrokMediaVideoRequestAccount(context.Background(), &groupID, "task", 10, 20, healthy.ID))
	sessionHash := GrokMediaVideoRequestSessionHash("task", 10, 20)
	hitRepo.reads = 0

	selection, decision, err := svc.SelectMediaVideoRequestAccount(
		context.Background(), &groupID, sessionHash, healthy.ID, "", PlatformGrok)

	require.NoError(t, err)
	require.NotNil(t, selection)
	require.EqualValues(t, 504, selection.Account.ID)
	require.True(t, selection.Acquired)
	require.Equal(t, openAIAccountScheduleLayerSessionSticky, decision.Layer)
	hitReads := hitRepo.reads
	require.Positive(t, hitReads, "the scheduler's own recheck reads the account from the DB")

	// Same fixture, owner refused by the scheduler: the fallback adds its own read.
	refused := videoOwnerAccount(24)
	svcFallback, fallbackRepo, groupIDFallback := newVideoOwnerLookupService(t, []Account{refused}, false)
	require.NoError(t, svcFallback.BindGrokMediaVideoRequestAccount(context.Background(), &groupIDFallback, "task", 10, 20, refused.ID))
	fallbackRepo.reads = 0

	_, fallbackDecision, err := svcFallback.SelectMediaVideoRequestAccount(
		context.Background(), &groupIDFallback, sessionHash, refused.ID, "", PlatformGrok)

	require.NoError(t, err)
	require.Equal(t, OpenAIScheduleLayerTaskOwnerCredentialOnly, fallbackDecision.Layer)
	require.Greater(t, fallbackRepo.reads, hitReads,
		"the fallback path must read the account through LoadVideoRequestBoundAccount on top of the scheduler attempt")
	require.Equal(t, 1, hitReads, "a scheduler hit performs exactly the recheck read and nothing else")
}
