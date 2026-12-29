//go:build unit

package service

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// recordingSink is an error-returning sink: the shape the composition root
// adapts the mail line's (UpMonNotifyCycleSummary, error) method into.
type recordingSink struct {
	mu       sync.Mutex
	failNext int
	batches  [][]*UpMonRefreshResult
}

func (s *recordingSink) OnRefreshResults(_ context.Context, results []*UpMonRefreshResult) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failNext > 0 {
		s.failNext--
		return errors.New("outbox transaction failed")
	}
	s.batches = append(s.batches, results)
	return nil
}

func (s *recordingSink) delivered() [][]*UpMonRefreshResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([][]*UpMonRefreshResult, len(s.batches))
	copy(out, s.batches)
	return out
}

// adoptedResult builds a result the way refreshWithLease fills it after a
// successful persist.
func adoptedResult(channelID uint, generation int64, at time.Time) *UpMonRefreshResult {
	return &UpMonRefreshResult{
		ChannelID:        channelID,
		Generation:       generation,
		StoredGeneration: generation,
		AttemptedAt:      at,
		Applied:          true,
	}
}

// TestGC320Mail01NoDoubleDeliveryAcrossThreePaths proves the single post-commit
// hook de-duplicates a result that both the cycle bookkeeping and a manual
// caller would otherwise announce, and that each of the three entry paths
// (scheduler cycle, TriggerOnce, manual single channel) ends up notifying once.
func TestGC320Mail01NoDoubleDeliveryAcrossThreePaths(t *testing.T) {
	ctx := context.Background()
	sink := &recordingSink{}
	hook := NewUpMonRefreshResultsHook(sink)
	at := time.Now().UTC()
	result := adoptedResult(7, 3, at)

	// 1) the refresh service delivers after persist
	svc := &UpMonRefreshService{Results: hook}
	svc.deliverResults(ctx, []*UpMonRefreshResult{result})
	// 2) the scheduler's OnCycle path announces the same result
	accepted, err := hook.Deliver(ctx, []*UpMonRefreshResult{result})
	require.NoError(t, err)
	require.Nil(t, accepted)
	// 3) a manual caller that echoes the result back to the hook
	_, err = hook.Deliver(ctx, []*UpMonRefreshResult{result})
	require.NoError(t, err)

	batches := sink.delivered()
	require.Len(t, batches, 1, "one adopted result must be announced exactly once")
	require.Len(t, batches[0], 1)
	require.Equal(t, uint(7), batches[0][0].ChannelID)
}

// TestGC320Mail02DroppedResultsNeverNotify proves canceled, unpersisted,
// unapplied and superseded results are dropped before the sink sees them.
func TestGC320Mail02DroppedResultsNeverNotify(t *testing.T) {
	ctx := context.Background()
	sink := &recordingSink{}
	hook := NewUpMonRefreshResultsHook(sink)
	at := time.Now().UTC()

	cases := map[string]*UpMonRefreshResult{
		"canceled": func() *UpMonRefreshResult {
			r := adoptedResult(1, 1, at)
			r.Canceled = true
			r.Applied = false
			return r
		}(),
		"persist_failed": func() *UpMonRefreshResult {
			r := adoptedResult(2, 1, at)
			r.PersistError = "store unavailable"
			return r
		}(),
		"merged_not_applied": func() *UpMonRefreshResult {
			r := adoptedResult(3, 1, at)
			r.Applied = false
			return r
		}(),
		"superseded_generation": func() *UpMonRefreshResult {
			r := adoptedResult(4, 1, at)
			r.StoredGeneration = 2
			return r
		}(),
	}
	for name, result := range cases {
		t.Run(name, func(t *testing.T) {
			accepted, err := hook.Deliver(ctx, []*UpMonRefreshResult{result})
			require.NoError(t, err)
			require.Empty(t, accepted, "%s must not be announced", name)
		})
	}
	require.Empty(t, sink.delivered(), "no dropped result may reach the mail sink")
}

// TestGC320Mail03DedupWindowExpires keeps memory bounded: the same identity can
// be announced again after the window, and a different attempt is a new event.
func TestGC320Mail03DedupWindowExpires(t *testing.T) {
	ctx := context.Background()
	sink := &recordingSink{}
	now := time.Now().UTC()
	hook := &UpMonRefreshResultsHook{Sink: sink, Now: func() time.Time { return now }, DedupWindow: time.Minute}

	first := adoptedResult(9, 5, now)
	_, err := hook.Deliver(ctx, []*UpMonRefreshResult{first})
	require.NoError(t, err)
	_, err = hook.Deliver(ctx, []*UpMonRefreshResult{first})
	require.NoError(t, err)
	require.Len(t, sink.delivered(), 1)

	// Same channel/generation but a new attempt at a later time is a new event.
	later := adoptedResult(9, 5, now.Add(30*time.Second))
	_, err = hook.Deliver(ctx, []*UpMonRefreshResult{later})
	require.NoError(t, err)
	require.Len(t, sink.delivered(), 2)

	// After the window even the same attempt may be announced again.
	now = now.Add(2 * time.Minute)
	_, err = hook.Deliver(ctx, []*UpMonRefreshResult{first})
	require.NoError(t, err)
	require.Len(t, sink.delivered(), 3)
}

// TestGC320Mail04NilSinkIsANoop keeps wiring optional: no sink means the
// monitor still refreshes and nothing panics.
func TestGC320Mail04NilSinkIsANoop(t *testing.T) {
	ctx := context.Background()
	svc := &UpMonRefreshService{}
	require.NotPanics(t, func() { svc.deliverResults(ctx, []*UpMonRefreshResult{adoptedResult(1, 1, time.Now())}) })

	hook := NewUpMonRefreshResultsHook(nil)
	accepted, err := hook.Deliver(ctx, []*UpMonRefreshResult{adoptedResult(1, 1, time.Now())})
	require.NoError(t, err)
	require.Empty(t, accepted)
}

// TestGC320Mail05FailedDeliveryIsRetryable proves the delivery state machine
// the mail line's (summary, error) method requires: a failed outbox write is
// reported back, the identity is NOT remembered as delivered, the same result
// retries and succeeds, and a repeated call after success is suppressed.
func TestGC320Mail05FailedDeliveryIsRetryable(t *testing.T) {
	ctx := context.Background()
	sink := &recordingSink{failNext: 2}
	hook := NewUpMonRefreshResultsHook(sink)
	at := time.Now().UTC()
	result := adoptedResult(11, 4, at)

	for attempt := 1; attempt <= 2; attempt++ {
		accepted, err := hook.Deliver(ctx, []*UpMonRefreshResult{result})
		require.Error(t, err, "attempt %d must surface the sink error", attempt)
		require.Empty(t, accepted, "a failed delivery is not an accepted delivery")
		require.Empty(t, sink.delivered(), "a failed outbox write delivers nothing")
	}

	accepted, err := hook.Deliver(ctx, []*UpMonRefreshResult{result})
	require.NoError(t, err, "the same result becomes deliverable again after the failures")
	require.Len(t, accepted, 1)
	require.Len(t, sink.delivered(), 1)

	// Success is now remembered: the repeat is suppressed, no second outbox write.
	accepted, err = hook.Deliver(ctx, []*UpMonRefreshResult{result})
	require.NoError(t, err)
	require.Empty(t, accepted)
	require.Len(t, sink.delivered(), 1, "an already delivered result is never delivered again")
}

func TestUpMonResultsHookReleasesIdentityAfterSinkPanic(t *testing.T) {
	ctx := context.Background()
	calls := 0
	hook := NewUpMonRefreshResultsHook(UpMonRefreshResultsSinkFunc(func(context.Context, []*UpMonRefreshResult) error {
		calls++
		if calls == 1 {
			panic("notification sink failed")
		}
		return nil
	}))
	result := adoptedResult(11, 4, time.Now())
	require.Panics(t, func() { _, _ = hook.Deliver(ctx, []*UpMonRefreshResult{result}) })
	accepted, err := hook.Deliver(ctx, []*UpMonRefreshResult{result})
	require.NoError(t, err)
	require.Equal(t, []*UpMonRefreshResult{result}, accepted)
	require.Equal(t, 2, calls)
}

// TestGC320Mail06ConcurrentSameResultDeliversOnce proves two goroutines handing
// the same result to the hook at the same time do not run the sink twice: one
// delivers, the other sees it in flight (or already done) and skips.
func TestGC320Mail06ConcurrentSameResultDeliversOnce(t *testing.T) {
	ctx := context.Background()
	blockEnter := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	var once sync.Once
	sink := UpMonRefreshResultsSinkFunc(func(_ context.Context, _ []*UpMonRefreshResult) error {
		calls.Add(1)
		once.Do(func() { close(blockEnter) })
		<-release
		return nil
	})
	hook := NewUpMonRefreshResultsHook(sink)
	at := time.Now().UTC()
	result := adoptedResult(12, 1, at)

	firstDone := make(chan error, 1)
	go func() {
		_, err := hook.Deliver(ctx, []*UpMonRefreshResult{result})
		firstDone <- err
	}()
	<-blockEnter

	// While the first delivery is in flight, a duplicate must skip, not call
	// the sink a second time.
	secondAccepted, secondErr := hook.Deliver(ctx, []*UpMonRefreshResult{result})
	require.NoError(t, secondErr)
	require.Empty(t, secondAccepted, "an in-flight identity is not delivered twice")
	require.Equal(t, int32(1), calls.Load())

	close(release)
	require.NoError(t, <-firstDone)
	require.Equal(t, int32(1), calls.Load(), "the sink ran exactly once for one identity")

	// And once finished, the identity is remembered as delivered.
	thirdAccepted, thirdErr := hook.Deliver(ctx, []*UpMonRefreshResult{result})
	require.NoError(t, thirdErr)
	require.Empty(t, thirdAccepted)
	require.Equal(t, int32(1), calls.Load())
}

// TestGC320Mail07RefreshNotRolledBackBySinkFailure proves a notification failure
// cannot undo a persisted refresh: deliverResults swallows the sink error (with
// a log), the result stays Applied and the hook keeps it retryable.
func TestGC320Mail07RefreshNotRolledBackBySinkFailure(t *testing.T) {
	ctx := context.Background()
	sink := &recordingSink{failNext: 1}
	hook := NewUpMonRefreshResultsHook(sink)
	svc := &UpMonRefreshService{Results: hook}
	result := adoptedResult(13, 2, time.Now().UTC())

	require.NotPanics(t, func() { svc.deliverResults(ctx, []*UpMonRefreshResult{result}) })
	require.True(t, result.Applied, "a failed notification must not roll back the persisted refresh")
	require.Empty(t, sink.delivered())

	// The same result is retried and accepted once the outbox recovers.
	accepted, err := hook.Deliver(ctx, []*UpMonRefreshResult{result})
	require.NoError(t, err)
	require.Len(t, accepted, 1)
	require.Len(t, sink.delivered(), 1)
}

// TestGC320Mail08SinkFuncAdapterIsThin proves the adapter handed to the
// composition root satisfies the sink interface and forwards the error.
func TestGC320Mail08SinkFuncAdapterIsThin(t *testing.T) {
	ctx := context.Background()
	called := 0
	var sink UpMonRefreshResultsSink = UpMonRefreshResultsSinkFunc(func(_ context.Context, rs []*UpMonRefreshResult) error {
		called += len(rs)
		return errors.New("mail store down")
	})
	err := sink.OnRefreshResults(ctx, []*UpMonRefreshResult{adoptedResult(1, 1, time.Now())})
	require.Error(t, err)
	require.Equal(t, 1, called)

	var nilSink UpMonRefreshResultsSink = UpMonRefreshResultsSinkFunc(nil)
	require.NoError(t, nilSink.OnRefreshResults(ctx, nil))
}
