package service

import "context"

// taskOwnerCredentialOnlyKey marks a request whose upstream account was chosen
// because it already owns a billed video task, not because it passed the
// scheduler. Such a request is not new traffic: the account is the only
// upstream that can answer the poll, so its credential is read directly.
type taskOwnerCredentialOnlyKey struct{}

// WithTaskOwnerCredentialOnly marks ctx as a video task-owner credential-only
// lookup. Credential acquisition may then skip the request-path scheduling
// eligibility gate (Account.Schedulable, rate-limit / overload /
// temp-unschedulable cooldowns), because those gates shape admission of new
// traffic and have no say over a task's own account answering for itself.
//
// Everything else about credential integrity still applies: the account must be
// a live Grok OAuth account on the expected platform, the configured-proxy check
// still runs, refresh-token presence and access-token expiry are still enforced,
// and the refresh lock protocol is unchanged.
//
// Used by the media handler for a lookup that LoadVideoRequestBoundAccount has
// already admitted, so the token it polled with is the same token the forward
// path will use.
func WithTaskOwnerCredentialOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, taskOwnerCredentialOnlyKey{}, true)
}

// IsTaskOwnerCredentialOnly reports whether ctx was marked by
// WithTaskOwnerCredentialOnly.
func IsTaskOwnerCredentialOnly(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	marked, _ := ctx.Value(taskOwnerCredentialOnlyKey{}).(bool)
	return marked
}

// grokOAuthCredentialStateError is the part of the request-path eligibility gate
// that is about the credential itself rather than about admission. A
// task-owner credential-only lookup keeps these checks and skips only the
// scheduling ones.
//
// IsSchedulable() mixes two different kinds of check, so it cannot simply be
// dropped on this path:
//
//   - credential/account state, which must still hold here: the account is
//     active, an auto-pause-on-expired credential has not expired, and the
//     account is not inside a live TempUnschedulableUntil window (401 / token
//     refresh exhaustion / transport faults park it there);
//   - admission windows, which are what this path is allowed to look past: the
//     manual Schedulable switch, RateLimitResetAt, OverloadUntil, and account
//     quota.
//
// IsCredentialUsableForShadow is exactly that split — active + auto-pause
// expiry + temp cooldown, deliberately exclusive of the admission windows — so
// the credential layer reuses it instead of re-deriving the same three checks.
func grokOAuthCredentialStateError(account *Account) error {
	if account == nil || !account.IsGrokOAuth() {
		return errOAuthRefreshAccountStateChanged
	}
	// The account-state hard gates stay: every row this path actually reads
	// (initial read, token-version reread, refresh result, lock-wait poll) is a
	// real account state and a disabled / expired / cooling-down owner must not
	// be served just because it owns the task.
	if !account.IsCredentialUsableForShadow() {
		return errOAuthRefreshAccountStateChanged
	}
	if account.ProxyID != nil && account.Proxy == nil {
		return errGrokOAuthConfiguredProxyMiss
	}
	return nil
}

// isOpenAIAccountRuntimeBlockedForContext applies the in-process scheduling
// block unless ctx is a task-owner credential-only lookup.
//
// The in-process block is a fast path for the persisted account state, never an
// authority of its own. The request path already treats it that way:
// isOpenAIAccountRequestRuntimeBlocked (openai_account_runtime_block_fastpath.go)
// drops a local block the moment the persisted cooldown fields are all empty,
// i.e. it fail-opens whenever the row says there is nothing to wait for. A
// task-owner lookup goes further in the same direction: it forces a durable read
// of the account row and applies IsCredentialUsableForShadow() to that row, so
// the persisted row — not a leftover sync.Map entry — is the only thing that can
// refuse it.
//
// That is why an allowlist of "shaping" reasons is neither needed nor wanted
// here. "A short 429 overwriting a long credential block", "a rolled-back block
// leaving its reason behind" and "two classifications overlapping" are all
// defects of tracking a reason per account; with the marker path never reading
// the block, none of them can exist. Admission shaping is skipped because the
// account already owns the billed task; credential integrity is enforced from
// the row read on the caller's side.
//
// The unmarked path is untouched: it keeps reading the block.
func (s *OpenAIGatewayService) isOpenAIAccountRuntimeBlockedForContext(ctx context.Context, account *Account) bool {
	if IsTaskOwnerCredentialOnly(ctx) {
		return false
	}
	return s.isOpenAIAccountRuntimeBlocked(account)
}

// grokOAuthRequestAccountEligibilityErrorCtx applies the scheduling eligibility
// gate unless ctx is a task-owner credential-only lookup, in which case only the
// credential-state checks apply.
func grokOAuthRequestAccountEligibilityErrorCtx(ctx context.Context, account *Account) error {
	if IsTaskOwnerCredentialOnly(ctx) {
		return grokOAuthCredentialStateError(account)
	}
	return grokOAuthRequestAccountEligibilityError(account)
}
