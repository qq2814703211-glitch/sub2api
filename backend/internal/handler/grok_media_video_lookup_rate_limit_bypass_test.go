//go:build unit

package handler

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// rateLimitGrok (openai_gateway_grok.go) writes both a persisted RateLimitResetAt
// and an in-process BlockAccountScheduling(..., "429"). The persisted field was
// already ignored by the task-owner lookup; the in-process block still refused
// the poll, so a single upstream 429 on a healthy, same-group OAuth owner turned
// every later status poll into 503 with zero upstream calls.
//
// A rate-limit window paces new traffic. It says nothing about whether the
// account can still read its own billed task, which is exactly the precedent
// pollVideoBillingJob already follows.
func TestGrokVideoLookupOAuthOwnerIgnoresRateLimitRuntimeBlock(t *testing.T) {
	for _, tc := range []struct {
		name         string
		runtimeBlock bool
	}{
		{name: "persisted rate limit only", runtimeBlock: false},
		{name: "persisted rate limit plus its in-process block", runtimeBlock: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			until := time.Now().Add(20 * time.Minute)
			var owner *service.Account
			h, slots, bindings, upstream := newGrokMediaSlotHandlerWithAccounts(t, true, false,
				func(accounts []service.Account) {
					owner = &accounts[0]
					owner.Schedulable = false
					owner.RateLimitResetAt = &until
				})
			if tc.runtimeBlock {
				h.gatewayService.BlockAccountScheduling(owner, until, "429")
			}
			original := upstream.call
			upstream.call = func(req *http.Request, id int64) (*http.Response, error) {
				require.EqualValues(t, owner.ID, id)
				require.Equal(t, http.MethodGet, req.Method)
				require.Equal(t, "Bearer test-token", req.Header.Get("Authorization"))
				return original(req, id)
			}
			c, w := grokMediaSlotContext(context.Background(), false)

			h.GrokVideoStatus(c)

			slots.assertReleased(t)
			require.Zero(t, bindings.writes, "the lookup must not rewrite the video ownership binding")
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			require.Equal(t, 1, upstream.calls, "the owner's own credential must reach the upstream")
		})
	}
}

// Negative control for the same path: a credential defect still refuses the
// owner, and it is the durable row that does the refusing. Round 4 removed the
// process-local block from this decision entirely (it is a fast path for the
// persisted state, not an authority), so the block is installed here on purpose
// and the row is the thing that is broken: the lookup must stay retryable with
// zero upstream calls, proving the credential gate was not traded away for the
// bypass.
func TestGrokVideoLookupOAuthOwnerRefusedByDurableCredentialDefectDespiteInProcessBlock(t *testing.T) {
	until := time.Now().Add(20 * time.Minute)
	flip := &taskOwnerRowFlipRepo{}
	h, slots, _, upstream := newGrokMediaSlotHandlerWithWrappedRepo(t, true, false,
		func(accounts []service.Account) {
			accounts[0].Schedulable = false
			flip.bad = accounts[0]
			flip.bad.Status = service.StatusDisabled
		},
		func(repo service.AccountRepository) service.AccountRepository {
			return &taskOwnerRowFlipRepo{AccountRepository: repo, bad: flip.bad}
		})
	// The in-process block is still present; it must not be what decides.
	h.gatewayService.BlockAccountScheduling(&flip.bad, until, string(service.GrokCredentialReasonRevoked))
	c, w := grokMediaSlotContext(context.Background(), false)

	h.GrokVideoStatus(c)

	require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
	require.Equal(t, "5", w.Header().Get("Retry-After"))
	require.Zero(t, upstream.calls, "a credential-defective owner must not reach any upstream")
	slots.assertReleased(t)
}

// The load-time checks cannot speak for a row that changes afterwards. This is
// the handler-level half of the same-version gap: admission succeeds on the row
// read for the task binding, then the credential-layer read (the one carrying
// the task-owner marker) observes a bad row with the SAME _token_version,
// because account_repo.go writes those state changes without bumping it. The
// lookup must answer a retryable 503 and never poll the upstream with a
// credential whose owner is off.
func TestGrokVideoLookupOAuthOwnerRefusedWhenCredentialReadSeesBadRow(t *testing.T) {
	past := time.Now().Add(-time.Hour)
	future := time.Now().Add(time.Hour)
	for _, tc := range []struct {
		name   string
		mutate func(*service.Account)
	}{
		{name: "disabled", mutate: func(a *service.Account) { a.Status = service.StatusDisabled }},
		{name: "credential expired", mutate: func(a *service.Account) {
			a.AutoPauseOnExpired = true
			a.ExpiresAt = &past
		}},
		{name: "temp cooldown", mutate: func(a *service.Account) { a.TempUnschedulableUntil = &future }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flip := &taskOwnerRowFlipRepo{}
			h, slots, bindings, upstream := newGrokMediaSlotHandlerWithWrappedRepo(t, true, false,
				func(accounts []service.Account) {
					accounts[0].Schedulable = false
					flip.bad = accounts[0]
					tc.mutate(&flip.bad)
				},
				func(repo service.AccountRepository) service.AccountRepository {
					return &taskOwnerRowFlipRepo{AccountRepository: repo, bad: flip.bad}
				})
			c, w := grokMediaSlotContext(context.Background(), false)

			h.GrokVideoStatus(c)

			require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
			require.Equal(t, "5", w.Header().Get("Retry-After"))
			require.Zero(t, upstream.calls, "a credential-defective owner must not reach any upstream")
			require.Zero(t, bindings.writes, "the refused lookup must not rewrite the video ownership binding")
			slots.assertReleased(t)
		})
	}
}

// taskOwnerRowFlipRepo hands the task-owner credential read a divergent durable
// row while every other read keeps the fixture's admission row. The same
// _token_version is carried over, which is what makes this the same-version
// gap: no rotation happens, only the account state moves.
type taskOwnerRowFlipRepo struct {
	service.AccountRepository
	bad service.Account
}

func (r *taskOwnerRowFlipRepo) GetByID(ctx context.Context, id int64) (*service.Account, error) {
	if service.IsTaskOwnerCredentialOnly(ctx) && id == r.bad.ID {
		row := r.bad
		return &row, nil
	}
	return r.AccountRepository.GetByID(ctx, id)
}
