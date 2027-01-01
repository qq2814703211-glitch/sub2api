package service

import (
	"context"
	"encoding/json"
	"math"
	"strings"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/shopspring/decimal"
)

// Upstream monitor binding contract (GloryCode 0.3.20, lane up-bind).
//
// A binding ties one local account to one active remote group (optionally one
// remote key of the same channel) of an upstream-monitor channel. While a
// binding is active it is the single writer of accounts.rate_multiplier: the
// admin edit path applies the verified base rate inside the same transaction,
// and every other writer (periodic probe, manual/bulk edit, duplicate, late
// asynchronous settlement) has to fall back to the last trusted value instead
// of overwriting it.
//
// Failure, remote deletion and an unusable rate leave the last trusted
// value in place and flag the relation as anomalous.

var (
	// ErrUpstreamMonitorGroupNotBindable rejects a binding target that is
	// missing or inactive.
	ErrUpstreamMonitorGroupNotBindable = infraerrors.BadRequest(
		"UPSTREAM_MONITOR_GROUP_NOT_BINDABLE",
		"upstream monitor group is not available for binding",
	)
	// ErrUpstreamMonitorRemoteKeyForeign rejects a remote key of another channel.
	ErrUpstreamMonitorRemoteKeyForeign = infraerrors.BadRequest(
		"UPSTREAM_MONITOR_REMOTE_KEY_FOREIGN",
		"remote key belongs to another upstream monitor channel",
	)
	// ErrUpstreamMonitorRevisionConflict rejects stale channel, key or group data.
	ErrUpstreamMonitorRevisionConflict = infraerrors.Conflict(
		"UPSTREAM_MONITOR_REVISION_CONFLICT",
		"upstream monitor channel, key or group changed, reload and retry",
	)
	// ErrUpstreamMonitorAccountAlreadyBound rejects an only-if-unbound request.
	ErrUpstreamMonitorAccountAlreadyBound = infraerrors.Conflict(
		"UPSTREAM_MONITOR_ACCOUNT_ALREADY_BOUND",
		"account already has an active upstream monitor binding",
	)
	// ErrUpstreamMonitorBindingRateConflict rejects a manual rate edited in the
	// same request that sets a binding: the binding owns the rate.
	ErrUpstreamMonitorBindingRateConflict = infraerrors.Conflict(
		"UPSTREAM_MONITOR_BINDING_RATE_CONFLICT",
		"account rate multiplier is owned by the upstream monitor binding; unbind first to set it manually",
	)
	// ErrUpstreamMonitorBindingInvalid rejects a syntactically unusable payload.
	ErrUpstreamMonitorBindingInvalid = infraerrors.BadRequest(
		"UPSTREAM_MONITOR_BINDING_INVALID",
		"upstream monitor binding requires a group_id",
	)
	// ErrUpstreamMonitorBindingUnavailable reports a missing persistence layer.
	ErrUpstreamMonitorBindingUnavailable = infraerrors.ServiceUnavailable(
		"UPSTREAM_MONITOR_BINDING_UNAVAILABLE",
		"upstream monitor binding store is unavailable",
	)
)

// Binding anomaly/reason vocabulary shared by the write path, the read path and
// the API projection. Absence and failure are different from an explicit value.
const (
	UpMonBindingAnomalyGroupMissing      = "group_missing"
	UpMonBindingAnomalyGroupNeedsReview  = "group_needs_review"
	UpMonBindingAnomalyKeyGroupMismatch  = "key_group_mismatch"
	UpMonBindingAnomalyRateMissing       = "rate_missing"
	UpMonBindingAnomalyRateOutOfRange    = "rate_out_of_range"
	UpMonBindingAnomalyRemoteKeyMissing  = "remote_key_missing"
	UpMonBindingRateSourceBinding        = "upstream_monitor_binding"
	UpMonBindingRateSourceManualRestored = "upstream_monitor_binding_unbound_restore"
	// UpMonBindingRateSourceManual marks the pre-binding manual value so an
	// explicit unbind restores exactly what the operator had configured.
	UpMonBindingRateSourceManual = "manual"
)

// UpstreamMonitorBindingBaseRate converts a verified group base ratio into the
// value a binding may write back into accounts.rate_multiplier. It reuses the
// automatic write-back precision and range so a bound rate is never a value the
// periodic probe would itself refuse. The second return value is the anomaly
// reason, empty on success.
func UpstreamMonitorBindingBaseRate(raw *decimal.Decimal) (float64, string) {
	return upstreamMonitorBindingRate(raw)
}

// UpMonBindingAccountRate converts an upstream declaration to the local cost
// basis using the channel's configured recharge multiplier.
func UpMonBindingAccountRate(base *decimal.Decimal, source string, multiplier *decimal.Decimal, mode string) (float64, string) {
	switch source {
	case UpMonRateSourceRatioInvalid:
		return 0, UpMonBindingAnomalyRateOutOfRange
	case UpMonRateSourceBaseOverrideUnknown:
		return 0, UpMonBindingAnomalyRateMissing
	}
	if base == nil {
		return 0, UpMonBindingAnomalyRateMissing
	}
	if multiplier == nil || !multiplier.IsPositive() {
		return UpstreamMonitorBindingBaseRate(base)
	}
	var applied decimal.Decimal
	if upMonNormalizeRechargeMultiplierMode(mode) == upMonRechargeMultiplierModeMultiply {
		applied = base.Mul(*multiplier).Round(4)
	} else {
		applied = base.DivRound(*multiplier, 4)
	}
	return UpstreamMonitorBindingBaseRate(&applied)
}

// UpstreamMonitorBindingRate mirrors the automatic write-back range: the
// accounts.rate_multiplier column is DECIMAL(10,4) and the binding path must
// not admit a value the periodic probe would reject.
func upstreamMonitorBindingRate(raw *decimal.Decimal) (float64, string) {
	if raw == nil {
		return 0, UpMonBindingAnomalyRateMissing
	}
	value, _ := raw.Float64()
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, UpMonBindingAnomalyRateOutOfRange
	}
	rounded := math.Round(value*upstreamBillingProbeAccountRateScale) / upstreamBillingProbeAccountRateScale
	if rounded <= 0 || rounded > upstreamBillingRateSyncMaxMultiplier {
		return 0, UpMonBindingAnomalyRateOutOfRange
	}
	return rounded, ""
}

// UpstreamMonitorBindingField parses the tri-state API field.
//
// The HTTP contract distinguishes three cases that must never be collapsed:
//   - the key is absent  -> keep whatever relation is in force
//   - the key is null    -> explicit unbind
//   - the key is an object -> set/replace; only_if_unbound requires no active binding
//
// A present-but-empty payload is an error, not a silent unbind.
func UpstreamMonitorBindingField(raw json.RawMessage) (*UpstreamMonitorBindingUpdate, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil, nil
	}
	if trimmed == "null" {
		return &UpstreamMonitorBindingUpdate{Unbind: true}, nil
	}
	var payload struct {
		GroupID         int64  `json:"group_id"`
		RemoteKeyRef    string `json:"remote_key_ref"`
		Revision        int64  `json:"revision"`
		ChannelRevision int64  `json:"channel_revision"`
		OnlyIfUnbound   bool   `json:"only_if_unbound"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, ErrUpstreamMonitorBindingInvalid.WithCause(err)
	}
	if payload.GroupID <= 0 || payload.Revision < 0 || payload.ChannelRevision < 0 {
		return nil, ErrUpstreamMonitorBindingInvalid
	}
	return &UpstreamMonitorBindingUpdate{
		Target: &UpstreamMonitorBindingTarget{
			GroupID:         payload.GroupID,
			RemoteKeyRef:    strings.TrimSpace(payload.RemoteKeyRef),
			Revision:        payload.Revision,
			ChannelRevision: payload.ChannelRevision,
			OnlyIfUnbound:   payload.OnlyIfUnbound,
		},
	}, nil
}

// UpstreamMonitorBindingReader is the read side used by the account list and
// the rate quick-refresh, so both project the same effective source.
type UpstreamMonitorBindingReader interface {
	// ListActiveBindingStates returns the active binding state of the given
	// accounts, keyed by account id. Absent accounts have no binding.
	ListActiveBindingStates(ctx context.Context, accountIDs []int64) (map[int64]UpstreamMonitorBindingState, error)
}

// UpMonProbeBindingIdentityMatches compares the credentials that identify a
// bound probe. Compare both the declared and effective endpoint for adaptive
// accounts whose protocol settings may override the declared URL.
func UpMonProbeBindingIdentityMatches(current, edited *Account) bool {
	currentKey, _ := current.Credentials["api_key"].(string)
	editedKey, _ := edited.Credentials["api_key"].(string)
	sameSite := func(first, second string) bool {
		return first == second || UpMonProbeSiteMatches(first, second)
	}
	return currentKey == editedKey &&
		sameSite(current.GetCredential("base_url"), edited.GetCredential("base_url")) &&
		sameSite(upstreamBillingProbeBaseURL(current), upstreamBillingProbeBaseURL(edited))
}
