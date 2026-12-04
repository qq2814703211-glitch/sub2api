//go:build unit

package service

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Round-4 contract: the in-process scheduling block is a fast path for the
// persisted account state, never an authority of its own. isOpenAIAccountRequestRuntimeBlocked
// already drops a local block when the persisted cooldown fields are empty
// (openai_account_runtime_block_fastpath.go), so a leftover process-local entry
// — a short 429, a rolled-back credential block, or a reason nobody classified
// — cannot be the reason a task owner is refused. The task-owner path forces a
// durable read of the account row and applies IsCredentialUsableForShadow() to
// that row; the row is the only thing that decides.
//
// Every reason below must therefore be invisible to the marked path while the
// unmarked path keeps seeing the block.
func TestTaskOwnerCredentialGateIgnoresInProcessRuntimeBlock(t *testing.T) {
	until := time.Now().Add(20 * time.Minute)
	for _, reason := range []string{
		"429",
		"429_fallback",
		"account_scheduling_threshold",
		"custom_error_code",
		string(GrokCredentialReasonRevoked),
		string(GrokCredentialReasonMissing),
		"transport_error",
		"some_future_block_reason",
	} {
		t.Run(reason, func(t *testing.T) {
			svc := &OpenAIGatewayService{}
			owner := taskOwnerOAuthRow(t)
			svc.BlockAccountScheduling(owner, until, reason)

			require.True(t, svc.isOpenAIAccountRuntimeBlockedForContext(context.Background(), owner),
				"an unmarked request must still see the block")
			require.False(t, svc.isOpenAIAccountRuntimeBlockedForContext(
				WithTaskOwnerCredentialOnly(context.Background()), owner),
				"the task-owner path reads the durable row, never this process-local block")
		})
	}
}

// taskOwnerRuntimeBlockService wires the credential layer a task-owner lookup
// actually uses: the grok token provider over a repository that serves the
// durable rows.
func taskOwnerRuntimeBlockService(rows ...*Account) (*OpenAIGatewayService, *taskOwnerRowSequenceRepo) {
	repo := &taskOwnerRowSequenceRepo{rows: rows}
	provider := NewGrokTokenProvider(repo, nil)
	return &OpenAIGatewayService{accountRepo: repo, grokTokenProvider: provider}, repo
}

// Required case 1: an in-memory 429 block with a clean durable row must let the
// owner's credential through, and the very same account's unmarked request must
// keep the retryable 503 that block exists for.
func TestTaskOwnerCredentialGateServesOwnerThroughInProcessBlockWithCleanRow(t *testing.T) {
	svc, repo := taskOwnerRuntimeBlockService(taskOwnerOAuthRow(t))
	owner := taskOwnerOAuthRow(t)
	svc.BlockAccountScheduling(owner, time.Now().Add(20*time.Minute), "429")

	token, kind, err := svc.getRequestCredential(WithTaskOwnerCredentialOnly(context.Background()), nil, owner)

	require.NoError(t, err)
	require.Equal(t, owner.GetGrokAccessToken(), token)
	require.Equal(t, "oauth", kind)
	require.Equal(t, 1, repo.reads, "the owner path reads the durable row exactly once and never consults the in-process block")

	// Same account, same block, no marker: unchanged behaviour, retryable 503.
	unmarkedToken, _, unmarkedErr := svc.getRequestCredential(context.Background(), nil, owner)
	var failoverErr *UpstreamFailoverError
	require.ErrorAs(t, unmarkedErr, &failoverErr)
	require.Equal(t, http.StatusServiceUnavailable, failoverErr.ClientStatusCode)
	require.Equal(t, GatewayFailureScopeAccount, failoverErr.Scope)
	require.Empty(t, unmarkedToken)
}

// Required case 2: ignoring the in-process block must not bypass the credential
// gate. With the block installed, a durable row that is disabled, auto-paused
// on an expired credential, or inside a live temp-unschedulable window still
// refuses the lookup — the reread row is what stops it.
func TestTaskOwnerCredentialGateRefusesDefectiveRowDespiteInProcessBlock(t *testing.T) {
	future := time.Now().Add(time.Hour)
	past := time.Now().Add(-time.Hour)

	for _, tc := range []struct {
		name   string
		mutate func(*Account)
	}{
		{name: "disabled", mutate: func(a *Account) { a.Status = StatusDisabled }},
		{name: "auto pause expired credential", mutate: func(a *Account) {
			a.AutoPauseOnExpired = true
			a.ExpiresAt = &past
		}},
		{name: "temp unschedulable in the future", mutate: func(a *Account) { a.TempUnschedulableUntil = &future }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := taskOwnerOAuthRow(t)
			tc.mutate(row)
			svc, repo := taskOwnerRuntimeBlockService(row)
			owner := taskOwnerOAuthRow(t)
			svc.BlockAccountScheduling(owner, future, "429")

			token, _, err := svc.getRequestCredential(WithTaskOwnerCredentialOnly(context.Background()), nil, owner)

			var failoverErr *UpstreamFailoverError
			require.ErrorAs(t, err, &failoverErr)
			require.Equal(t, http.StatusServiceUnavailable, failoverErr.ClientStatusCode)
			require.Empty(t, token, "a refused owner must not be served a token")
			require.Equal(t, 1, repo.reads)
		})
	}
}

// Required case 3 / unmarked control: the process-local block keeps its original
// meaning for ordinary traffic, whatever the reason and independently of the
// durable row (which ordinary traffic never consults here).
func TestRuntimeBlockStillRefusesUnmarkedRequest(t *testing.T) {
	for _, reason := range []string{"429", string(GrokCredentialReasonRevoked), "some_future_block_reason"} {
		t.Run(reason, func(t *testing.T) {
			svc, _ := taskOwnerRuntimeBlockService(taskOwnerOAuthRow(t))
			owner := taskOwnerOAuthRow(t)
			svc.BlockAccountScheduling(owner, time.Now().Add(20*time.Minute), reason)

			require.True(t, svc.isOpenAIAccountRuntimeBlockedForContext(context.Background(), owner))

			token, _, err := svc.getRequestCredential(context.Background(), nil, owner)
			var failoverErr *UpstreamFailoverError
			require.ErrorAs(t, err, &failoverErr)
			require.Equal(t, http.StatusServiceUnavailable, failoverErr.ClientStatusCode)
			require.Empty(t, token)
		})
	}
}
