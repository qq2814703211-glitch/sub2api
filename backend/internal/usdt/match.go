package usdt

import (
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"
)

// MatchStatus is the automatic-matching verdict for one payment order.
type MatchStatus string

const (
	// MatchWaiting means the order can still be paid; either nothing has
	// arrived yet or a candidate transfer is not final yet.
	MatchWaiting MatchStatus = "waiting"
	// MatchUnique means exactly one final, exact-amount, in-window transfer
	// event is attributable to this order.
	MatchUnique MatchStatus = "unique"
	// MatchConflict means the evidence cannot be auto-credited (under/over
	// amount, ambiguous multiple events, wrong order state, unowned event).
	MatchConflict MatchStatus = "conflict"
)

// Stable reason codes emitted by the matcher.
const (
	ReasonNoTransfer       = "no_transfer_yet"
	ReasonAwaitingFinality = "awaiting_finality"
	ReasonMatched          = "matched_unique"
	ReasonUnderAmount      = "under_amount"
	ReasonOverAmount       = "over_amount"
	ReasonWrongNetwork     = "wrong_network"
	ReasonWrongAsset       = "wrong_asset"
	ReasonWrongRecipient   = "wrong_recipient"
	ReasonOutOfWindow      = "out_of_window"
	ReasonBeforeOrder      = "transfer_before_order"
	ReasonOrderNotPayable  = "order_not_payable"
	ReasonOrderCancelled   = "order_cancelled"
	ReasonOrderExpired     = "order_expired"
	ReasonAmbiguousEvents  = "ambiguous_multiple_events"
	ReasonAmbiguousOrders  = "ambiguous_multiple_orders"
	ReasonAlreadyClaimed   = "event_already_claimed"
	ReasonEventReorged     = "event_reorged"
)

// MatchInput is one payment order intent plus the observed transfers to test
// against it. It is deliberately independent of the order repository: the
// observation and matching layers do not share table structs.
type MatchInput struct {
	OrderID       string
	NetworkKey    string
	ChainIdentity string
	AssetContract string
	AssetDecimals int
	// PayToAddress must already be the canonical receive address form for
	// the network (EVM lowercase 0x, TRON 41-hex or T-address, Solana owner).
	PayToAddress string
	// ExpectedAmountRaw is the exact minimal-unit amount for this order.
	ExpectedAmountRaw *big.Int
	// OrderCreatedAt opens the accepted on-chain time window; PaysUntil is
	// the payment deadline. Both inclusive at the second boundary.
	OrderCreatedAt time.Time
	PaysUntil      time.Time
	// Now is evaluation time (injected for tests).
	Now time.Time
	// Payable is false once the order is cancelled/expired/paid elsewhere.
	Payable bool
	// CancelReason distinguishes cancelled vs expired for reporting.
	CancelReason string
	// ClaimedEvents are event keys already attributed to some order. An
	// event whose key is listed here is never auto-credited again.
	ClaimedEvents map[EventKey]bool
	// Observations are candidate transfers observed on any network.
	Observations []Observation
}

// MatchResult is the matcher's decision for one order.
type MatchResult struct {
	OrderID string
	Status  MatchStatus
	Reason  string
	Detail  string
	// Matched is set only when Status == MatchUnique.
	Matched *Observation
	// Candidates lists near misses with their rejection reason, for review.
	Candidates []CandidateRejection
}

// CandidateRejection records why one observation did not become the match.
type CandidateRejection struct {
	Observation Observation
	Reason      string
	Detail      string
}

func canonAddressFor(identity, address string) string {
	kind, _, err := splitChainIdentity(identity)
	if err != nil {
		return strings.TrimSpace(address)
	}
	switch kind {
	case KindEVM:
		return strings.ToLower(strings.TrimSpace(address))
	case KindTron:
		if h, e := tronAddressHex(address); e == nil {
			return h
		}
	default:
		return strings.TrimSpace(address)
	}
	return strings.TrimSpace(address)
}

// MatchOrder evaluates one order against its candidate observations and
// returns waiting / unique / conflict with a stable reason. Matching is exact:
// chain identity, asset contract, decimals, canonical recipient, exact raw
// amount and the on-chain time window must all agree, and the transfer must be
// final and not already claimed.
func MatchOrder(in MatchInput) MatchResult {
	res := MatchResult{OrderID: in.OrderID}
	if !in.Payable {
		reason := in.CancelReason
		if reason == "" {
			reason = ReasonOrderNotPayable
		}
		res.Status = MatchConflict
		res.Reason = reason
		if in.CancelReason == ReasonOrderCancelled || in.CancelReason == ReasonOrderExpired {
			// A cancelled/expired order still surfaces transfers for review
			// rather than silently ignoring them.
			res.Candidates = collectCandidateRejections(in, ReasonOrderNotPayable, "order is not payable")
		}
		return res
	}
	if in.ExpectedAmountRaw == nil || in.ExpectedAmountRaw.Sign() <= 0 {
		res.Status = MatchConflict
		res.Reason = ReasonOrderNotPayable
		res.Detail = "expected amount is not positive"
		return res
	}

	wantTo := canonAddressFor(in.ChainIdentity, in.PayToAddress)
	var exact []Observation
	sawPending := false
	for _, obs := range in.Observations {
		reason, detail, skip := classifyCandidate(in, wantTo, obs)
		if skip {
			continue
		}
		if reason == "" {
			if obs.Finality == FinalityFinal {
				exact = append(exact, obs)
			} else {
				sawPending = true
				res.Candidates = append(res.Candidates, CandidateRejection{Observation: obs, Reason: ReasonAwaitingFinality, Detail: detail})
			}
			continue
		}
		res.Candidates = append(res.Candidates, CandidateRejection{Observation: obs, Reason: reason, Detail: detail})
	}

	if len(exact) > 1 {
		res.Status = MatchConflict
		res.Reason = ReasonAmbiguousEvents
		res.Detail = fmt.Sprintf("%d exact candidate events", len(exact))
		return res
	}
	if len(exact) == 1 {
		match := exact[0]
		res.Status = MatchUnique
		res.Reason = ReasonMatched
		res.Matched = &match
		return res
	}
	if sawPending {
		res.Status = MatchWaiting
		res.Reason = ReasonAwaitingFinality
		return res
	}
	// A recorded near miss (wrong chain/asset/amount/window/claim) is a real
	// conflict: auto-crediting is refused and an operator must review.
	for _, c := range res.Candidates {
		if c.Reason == ReasonAwaitingFinality {
			continue
		}
		res.Status = MatchConflict
		res.Reason = c.Reason
		res.Detail = c.Detail
		return res
	}
	res.Status = MatchWaiting
	res.Reason = ReasonNoTransfer
	return res
}

// classifyCandidate returns a non-empty reason when obs cannot be an exact
// match for the order. skip=true marks a transfer that is unrelated to this
// order and must not be surfaced as a near miss. A transfer that matches the
// order's chain, asset, exact amount and window but lands on a different
// address is kept as a wrong_recipient near miss: someone paid the right
// amount to the wrong place and that must be reviewed, never credited.
func classifyCandidate(in MatchInput, wantTo string, obs Observation) (reason, detail string, skip bool) {
	gotTo := canonAddressFor(in.ChainIdentity, obs.ToAddress)
	recipientMatches := gotTo == wantTo
	if obs.ChainIdentity != in.ChainIdentity || (in.NetworkKey != "" && obs.NetworkKey != in.NetworkKey) {
		if !recipientMatches {
			// Another chain, another address: unrelated to this order.
			return "", "", true
		}
		// Same address but a different chain identity: a real near miss the
		// operator must review (cross-network payment risk).
		return ReasonWrongNetwork, fmt.Sprintf("event chain %s/%s != order %s/%s", obs.NetworkKey, obs.ChainIdentity, in.NetworkKey, in.ChainIdentity), false
	}
	if canonAddressFor(in.ChainIdentity, obs.AssetContract) != canonAddressFor(in.ChainIdentity, in.AssetContract) || obs.AssetDecimals != in.AssetDecimals {
		return ReasonWrongAsset, fmt.Sprintf("event asset %s/%d != order %s/%d", obs.AssetContract, obs.AssetDecimals, in.AssetContract, in.AssetDecimals), false
	}
	if obs.Finality == FinalityReorged {
		return ReasonEventReorged, "event was reorged", false
	}
	if in.ClaimedEvents != nil && in.ClaimedEvents[obs.Key()] {
		return ReasonAlreadyClaimed, obs.Key().String(), false
	}
	if obs.AmountRaw == nil {
		if recipientMatches {
			return ReasonUnderAmount, "event amount missing", false
		}
		return "", "", true
	}
	if !recipientMatches {
		if in.ExpectedAmountRaw != nil && obs.AmountRaw.Cmp(in.ExpectedAmountRaw) == 0 {
			if in.ClaimedEvents == nil || !in.ClaimedEvents[obs.Key()] {
				if in.OrderCreatedAt.IsZero() || !obs.BlockTime.Before(in.OrderCreatedAt.Truncate(time.Second)) {
					if in.PaysUntil.IsZero() || !obs.BlockTime.After(in.PaysUntil) {
						return ReasonWrongRecipient, fmt.Sprintf("exact-amount transfer to %s, order address %s", gotTo, wantTo), false
					}
				}
			}
		}
		return "", "", true
	}
	if cmp := obs.AmountRaw.Cmp(in.ExpectedAmountRaw); cmp != 0 {
		if cmp < 0 {
			return ReasonUnderAmount, fmt.Sprintf("event raw %s < expected %s", obs.AmountRaw.String(), in.ExpectedAmountRaw.String()), false
		}
		return ReasonOverAmount, fmt.Sprintf("event raw %s > expected %s", obs.AmountRaw.String(), in.ExpectedAmountRaw.String()), false
	}
	t := obs.BlockTime
	if !in.OrderCreatedAt.IsZero() && t.Before(in.OrderCreatedAt.Truncate(time.Second)) {
		return ReasonBeforeOrder, fmt.Sprintf("block time %s < order time %s", t.UTC().Format(time.RFC3339), in.OrderCreatedAt.UTC().Format(time.RFC3339)), false
	}
	if !in.PaysUntil.IsZero() && t.After(in.PaysUntil) {
		return ReasonOutOfWindow, fmt.Sprintf("block time %s > pays-until %s", t.UTC().Format(time.RFC3339), in.PaysUntil.UTC().Format(time.RFC3339)), false
	}
	return "", "", false
}

// ExpectedAmountRaw is a tiny helper keeping comparison intent readable.
func (o Observation) ExpectedAmountRaw(want *big.Int) int {
	if o.AmountRaw == nil && want == nil {
		return 0
	}
	if o.AmountRaw == nil {
		return -1
	}
	if want == nil {
		return 1
	}
	return o.AmountRaw.Cmp(want)
}

func collectCandidateRejections(in MatchInput, reason, detail string) []CandidateRejection {
	wantTo := canonAddressFor(in.ChainIdentity, in.PayToAddress)
	out := make([]CandidateRejection, 0, len(in.Observations))
	for _, obs := range in.Observations {
		// Only transfers that actually hit this order's chain, asset and
		// recipient are worth surfacing on an unpaid/cancelled order.
		if obs.ChainIdentity != in.ChainIdentity || (in.NetworkKey != "" && obs.NetworkKey != in.NetworkKey) {
			continue
		}
		if wantTo != "" && canonAddressFor(in.ChainIdentity, obs.ToAddress) != wantTo {
			continue
		}
		if canonAddressFor(in.ChainIdentity, obs.AssetContract) != canonAddressFor(in.ChainIdentity, in.AssetContract) {
			continue
		}
		out = append(out, CandidateRejection{Observation: obs, Reason: reason, Detail: detail})
	}
	return out
}

// BatchMatch evaluates multiple orders against one shared observation slice
// and enforces cross-order exclusivity: an event that exactly fits more than
// one order makes all of them conflict (ambiguous ownership), and an event
// already claimed is never reused. An event that uniquely belongs to one
// order must not be reported as a near miss (under/over amount) for another
// order paying the same address.
func BatchMatch(inputs []MatchInput, observations []Observation) []MatchResult {
	results := make([]MatchResult, len(inputs))
	for i, in := range inputs {
		clone := in
		if clone.ClaimedEvents == nil {
			clone.ClaimedEvents = map[EventKey]bool{}
		}
		clone.Observations = observations
		results[i] = MatchOrder(clone)
	}
	// Ambiguity across orders: count exact matches per event key.
	owners := map[EventKey][]int{}
	for i, res := range results {
		if res.Status == MatchUnique && res.Matched != nil {
			key := res.Matched.Key()
			owners[key] = append(owners[key], i)
		}
	}
	for key, idxs := range owners {
		if len(idxs) <= 1 {
			continue
		}
		sort.Ints(idxs)
		for _, i := range idxs {
			results[i].Status = MatchConflict
			results[i].Reason = ReasonAmbiguousOrders
			results[i].Detail = fmt.Sprintf("event %s fits %d orders", key.String(), len(idxs))
			results[i].Matched = nil
		}
	}
	// Exclusive events: an event uniquely matched to one order is consumed
	// there and cannot be a near miss for any other order.
	exclusive := map[EventKey]bool{}
	for _, res := range results {
		if res.Status == MatchUnique && res.Matched != nil {
			exclusive[res.Matched.Key()] = true
		}
	}
	if len(exclusive) > 0 {
		for i, in := range inputs {
			res := results[i]
			if res.Status != MatchConflict || len(res.Candidates) == 0 {
				continue
			}
			remaining := make([]CandidateRejection, 0, len(res.Candidates))
			for _, c := range res.Candidates {
				if !exclusive[c.Observation.Key()] {
					remaining = append(remaining, c)
				}
			}
			if len(remaining) == len(res.Candidates) {
				continue
			}
			clone := in
			clone.ClaimedEvents = map[EventKey]bool{}
			for k := range exclusive {
				clone.ClaimedEvents[k] = true
			}
			clone.Observations = observations
			reResult := MatchOrder(clone)
			if reResult.Status == MatchConflict && reResult.Reason == ReasonAlreadyClaimed {
				// All exact candidates belong to other orders -> waiting.
				reResult.Status = MatchWaiting
				reResult.Reason = ReasonNoTransfer
				reResult.Detail = ""
				reResult.Candidates = nil
			}
			results[i] = reResult
		}
	}
	return results
}

// UnownedObservations returns observations that no order matched uniquely and
// that were not rejected for order-state reasons — i.e. real on-chain USDT
// transfers the operator must review (wrong amount / wrong recipient / no
// corresponding order).
func UnownedObservations(inputs []MatchInput, observations []Observation, results []MatchResult) []Observation {
	claimed := map[EventKey]bool{}
	orderScope := map[EventKey]bool{}
	for i, res := range results {
		if res.Matched != nil {
			claimed[res.Matched.Key()] = true
		}
		for _, c := range res.Candidates {
			orderScope[c.Observation.Key()] = true
			_ = i
		}
	}
	var out []Observation
	for _, obs := range observations {
		key := obs.Key()
		if claimed[key] || orderScope[key] {
			continue
		}
		out = append(out, obs)
	}
	return out
}

// OrderAmountsEqual reports exact equality of two raw amounts.
func OrderAmountsEqual(a, b *big.Int) bool {
	if a == nil || b == nil {
		return false
	}
	return a.Cmp(b) == 0
}
