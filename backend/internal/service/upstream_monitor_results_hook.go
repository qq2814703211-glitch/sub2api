package service

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// UpMonRefreshResultsSink is the post-commit consumer of refresh results
// (GloryCode 0.3.20, lane up-bind).
//
// The mail line owns the real implementation:
//
//	(*service.UpMonNotifyService).OnRefreshResults(ctx, []*UpMonRefreshResult) (UpMonNotifyCycleSummary, error)
//
// That method returns a summary AND an error, so in Go it cannot be assigned to
// a method declared here directly: the sink below is deliberately the
// error-reporting half of that contract. The composition root supplies the
// thin one-line adapter:
//
//	service.UpMonRefreshResultsSinkFunc(func(ctx context.Context, rs []*service.UpMonRefreshResult) error {
//		_, err := notify.OnRefreshResults(ctx, rs)
//		return err
//	})
//
// Keeping the summary out of this interface means this tree neither copies the
// mail line's types nor swallows its error: a failed event/outbox write is
// reported back to the hook, which forgets the delivery so the same result can
// be retried instead of being silently treated as announced.
type UpMonRefreshResultsSink interface {
	OnRefreshResults(ctx context.Context, results []*UpMonRefreshResult) error
}

// UpMonRefreshResultsSinkFunc adapts a plain function to UpMonRefreshResultsSink.
// It is the hook up-bind offers the composition root for the mail service's
// (summary, error) method, without naming the mail line's types here.
type UpMonRefreshResultsSinkFunc func(ctx context.Context, results []*UpMonRefreshResult) error

// OnRefreshResults implements UpMonRefreshResultsSink.
func (f UpMonRefreshResultsSinkFunc) OnRefreshResults(ctx context.Context, results []*UpMonRefreshResult) error {
	if f == nil {
		return nil
	}
	return f(ctx, results)
}

// UpMonRefreshResultsHook is the single post-commit attachment point for
// refresh results (GloryCode 0.3.20, lane up-bind).
//
// Why one hook instead of three: a refresh can be started from three places
// and only one of them used to notify anyone —
//
//	UpMonScheduler.loop        -> RefreshAll      -> scheduler OnCycle fires
//	UpMonScheduler.TriggerOnce -> RefreshAll      -> no callback at all
//	UpMonRefreshService.RefreshChannel -> single    -> no callback at all
//
// Wiring the notification on top of those three call sites would mean a
// channel refreshed by a manual cycle reaches the sink twice (once from the
// cycle bookkeeping, once from the manual path). The hook therefore hangs off
// the one place every path must pass through — after persist — and it
// de-duplicates by the result identity, so a double wiring stays a single
// delivery instead of becoming a duplicate mail.
//
// Two delivery states are tracked separately, because "being delivered right
// now" and "already delivered" are not the same thing:
//
//   - in-flight: another caller is delivering this identity; a concurrent
//     duplicate skips (it must not run a second outbox transaction);
//   - delivered: the sink accepted the cohort without error; the same identity
//     is suppressed until the window expires;
//   - failed: the sink reported an error (e.g. the outbox transaction failed);
//     the identity is forgotten so a later call with the same result retries.
//     A failed notification never rolls back the already-persisted refresh.
//
// It also enforces what may be delivered at all: only a result that was
// actually adopted may notify. Canceled, not-persisted, failed-to-persist and
// superseded (stale generation) results are dropped here rather than being
// left to every caller.
type UpMonRefreshResultsHook struct {
	Sink UpMonRefreshResultsSink
	// Now is injectable for tests; defaults to time.Now.
	Now func() time.Time
	// DedupWindow bounds how long a successfully delivered identity is
	// remembered. Zero means one hour.
	DedupWindow time.Duration

	mu        sync.Mutex
	delivered map[string]time.Time
	inFlight  map[string]struct{}
	nextSweep time.Time
}

// NewUpMonRefreshResultsHook wires a sink into the hook.
func NewUpMonRefreshResultsHook(sink UpMonRefreshResultsSink) *UpMonRefreshResultsHook {
	return &UpMonRefreshResultsHook{Sink: sink}
}

func (h *UpMonRefreshResultsHook) now() time.Time {
	if h != nil && h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

func (h *UpMonRefreshResultsHook) dedupWindow() time.Duration {
	if h != nil && h.DedupWindow > 0 {
		return h.DedupWindow
	}
	return time.Hour
}

// Deliver hands the deliverable subset of results to the sink at most once per
// result identity and reports whether the sink accepted them.
//
// It returns the accepted results only when the sink returned nil; when the
// sink fails it returns (nil, err), forgets those identities and leaves them
// retryable. A nil hook, nil sink or empty deliverable set is a no-op.
func (h *UpMonRefreshResultsHook) Deliver(ctx context.Context, results []*UpMonRefreshResult) ([]*UpMonRefreshResult, error) {
	if h == nil || h.Sink == nil || len(results) == 0 {
		return nil, nil
	}
	accepted := make([]*UpMonRefreshResult, 0, len(results))
	keys := make([]string, 0, len(results))
	h.mu.Lock()
	now := h.now()
	window := h.dedupWindow()
	if !now.Before(h.nextSweep) {
		for key, at := range h.delivered {
			if now.Sub(at) > window {
				delete(h.delivered, key)
			}
		}
		h.nextSweep = now.Add(window)
	}
	for _, result := range results {
		key, ok := UpMonRefreshResultDeliverable(result)
		if !ok {
			continue
		}
		if at, done := h.delivered[key]; done && now.Sub(at) <= window {
			continue
		}
		if _, busy := h.inFlight[key]; busy {
			// Another caller is delivering this exact identity right now.
			continue
		}
		if h.inFlight == nil {
			h.inFlight = map[string]struct{}{}
		}
		h.inFlight[key] = struct{}{}
		accepted = append(accepted, result)
		keys = append(keys, key)
	}
	h.mu.Unlock()

	if len(accepted) == 0 {
		return nil, nil
	}

	// The sink is called outside the lock: a mail/outbox transaction must never
	// block a concurrent refresh from reading the delivery state.
	delivered := false
	defer func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, key := range keys {
			delete(h.inFlight, key)
		}
		if delivered {
			if h.delivered == nil {
				h.delivered = make(map[string]time.Time)
			}
			finishedAt := h.now()
			for _, key := range keys {
				h.delivered[key] = finishedAt
			}
		}
	}()

	if err := h.Sink.OnRefreshResults(ctx, accepted); err != nil {
		// Not recorded as delivered: the same result stays retryable.
		return nil, err
	}
	delivered = true
	return accepted, nil
}

// UpMonRefreshResultDeliverable reports whether a refresh result may be
// announced, and its stable identity when it may.
//
// The identity must not include volatile fields: the same persisted result is
// reported both by the cycle bookkeeping and by the manual path, so the key is
// (channel, generation, attempt time) — the triple that identifies one采集.
func UpMonRefreshResultDeliverable(result *UpMonRefreshResult) (string, bool) {
	if result == nil {
		return "", false
	}
	switch {
	case result.Canceled:
		// A cancelled cycle must not announce a half-collected snapshot.
		return "", false
	case result.PersistError != "":
		// Nothing was committed, so there is nothing to notify about.
		return "", false
	case !result.Applied:
		// Merged with an in-flight refresh, or rejected by generation compare.
		return "", false
	case result.StoredGeneration > 0 && result.Generation != result.StoredGeneration:
		// The store moved on: this result was superseded, never announce it.
		return "", false
	}
	key := fmt.Sprintf("%d|%d|%d", result.ChannelID, result.Generation, result.AttemptedAt.UnixNano())
	return key, true
}

// LogDroppedUpMonResults records why results were not announced, so an operator
// can tell "nothing happened" from "the notification path ate it".
func LogDroppedUpMonResults(results []*UpMonRefreshResult) {
	for _, result := range results {
		if result == nil {
			continue
		}
		if _, ok := UpMonRefreshResultDeliverable(result); ok {
			continue
		}
		slog.Debug("upstream_monitor_refresh_result_not_delivered",
			"channel_id", result.ChannelID,
			"generation", result.Generation,
			"stored_generation", result.StoredGeneration,
			"applied", result.Applied,
			"canceled", result.Canceled,
			"persist_error", upMonSanitizeMessage(result.PersistError))
	}
}
