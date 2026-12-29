package service

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/stretchr/testify/require"
)

type upMonBillingWarmCall struct {
	from, to string
	at       time.Time
}

type upMonBillingWarmRefreshStore struct{ UpMonRefreshStore }

func (upMonBillingWarmRefreshStore) ListDueForRefresh(context.Context) ([]UpMonRefreshChannel, error) {
	return nil, nil
}

type upMonBillingWarmStub struct {
	seconds     atomic.Int32
	settings    atomic.Int32
	buildReport func(context.Context) (*UpMonBillingHistory, error)
	mu          sync.Mutex
	calls       []upMonBillingWarmCall
}

func newUpMonBillingWarmStub(seconds int32) *upMonBillingWarmStub {
	warmer := &upMonBillingWarmStub{}
	warmer.seconds.Store(seconds)
	return warmer
}

func (w *upMonBillingWarmStub) BillingHistory(ctx context.Context, from, to string) (*UpMonBillingHistory, error) {
	w.mu.Lock()
	w.calls = append(w.calls, upMonBillingWarmCall{from: from, to: to, at: time.Now()})
	w.mu.Unlock()
	if w.buildReport != nil {
		return w.buildReport(ctx)
	}
	expiry := time.Now().Add(time.Duration(w.seconds.Load()) * time.Second)
	return &UpMonBillingHistory{BillingSeries: []UpMonBillingSeriesPoint{{Day: to, TotalChannels: 1, ExpiresAt: &expiry}}}, nil
}

func (w *upMonBillingWarmStub) defaultRefreshInterval(context.Context) (int, error) {
	w.settings.Add(1)
	return int(w.seconds.Load()), nil
}

func (w *upMonBillingWarmStub) recordedCalls() []upMonBillingWarmCall {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.calls)
}

func TestUpMonSchedulerBillingWarmExpiryAndDayRollover(t *testing.T) {
	previous := timezone.Name()
	require.NoError(t, timezone.Init("America/Santiago"))
	t.Cleanup(func() { require.NoError(t, timezone.Init(previous)) })

	synctest.Test(t, func(t *testing.T) {
		nextDayStart := upMonBillingNextDayStart(time.Now())
		time.Sleep(time.Until(nextDayStart.Add(-130 * time.Second)))
		start := time.Now()
		yesterday := GroupUsageDate(GroupUsageYesterdayStart(start))
		today, tomorrow := GroupUsageDate(start), GroupUsageDate(nextDayStart)
		warmer := newUpMonBillingWarmStub(90)
		scheduler := &UpMonScheduler{Refresh: &UpMonRefreshService{Store: upMonBillingWarmRefreshStore{}}, Interval: time.Hour, billing: warmer}
		scheduler.Start(context.Background())
		defer scheduler.Stop()
		synctest.Wait()
		require.Equal(t, []upMonBillingWarmCall{{yesterday, today, start}}, warmer.recordedCalls())

		time.Sleep(89 * time.Second)
		synctest.Wait()
		require.Len(t, warmer.recordedCalls(), 1)
		time.Sleep(time.Second)
		synctest.Wait()
		calls := warmer.recordedCalls()
		require.Len(t, calls, 2)
		require.Equal(t, upMonBillingWarmCall{today, today, start.Add(90 * time.Second)}, calls[1])

		time.Sleep(time.Until(nextDayStart))
		synctest.Wait()
		calls = warmer.recordedCalls()
		require.Len(t, calls, 3)
		require.Equal(t, upMonBillingWarmCall{today, tomorrow, time.Now()}, calls[2])
		require.Equal(t, int32(3), warmer.settings.Load())
	})

	// Chile advanced from 23:59:59 to 01:00 at the start of this date.
	before := time.Date(2026, 9, 6, 2, 0, 0, 0, time.UTC)
	start := upMonBillingNextDayStart(before)
	require.True(t, start.Equal(time.Date(2026, 9, 6, 4, 0, 0, 0, time.UTC)))
	require.Equal(t, 23*time.Hour, upMonBillingNextDayStart(start).Sub(start))
}

func TestUpMonSchedulerBillingWarmRechecksChangedInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		yesterday := GroupUsageDate(GroupUsageYesterdayStart(time.Now()))
		today := GroupUsageDate(time.Now())
		start := time.Now()
		warmer := newUpMonBillingWarmStub(300)
		scheduler := &UpMonScheduler{Refresh: &UpMonRefreshService{Store: upMonBillingWarmRefreshStore{}}, Interval: time.Hour, billing: warmer}
		scheduler.Start(context.Background())
		defer scheduler.Stop()
		synctest.Wait()
		require.Equal(t, []upMonBillingWarmCall{{yesterday, today, start}}, warmer.recordedCalls())

		time.Sleep(10 * time.Second)
		warmer.seconds.Store(15)
		time.Sleep(49 * time.Second)
		synctest.Wait()
		require.Len(t, warmer.recordedCalls(), 1)
		require.Equal(t, int32(1), warmer.settings.Load())
		time.Sleep(time.Second)
		synctest.Wait()
		calls := warmer.recordedCalls()
		require.Len(t, calls, 2)
		require.Equal(t, upMonBillingWarmCall{today, today, start.Add(time.Minute)}, calls[1])
		time.Sleep(15 * time.Second)
		synctest.Wait()
		calls = warmer.recordedCalls()
		require.Len(t, calls, 3)
		require.Equal(t, upMonBillingWarmCall{today, today, start.Add(75 * time.Second)}, calls[2])
		require.Equal(t, int32(2), warmer.settings.Load())
	})
}

func TestUpMonSchedulerBillingWarmBacksOffAndSlowsEmptyReports(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		warmer := newUpMonBillingWarmStub(1)
		warmer.buildReport = func(context.Context) (*UpMonBillingHistory, error) {
			if len(warmer.recordedCalls()) <= 2 {
				return nil, errors.New("fixture billing error")
			}
			expiry := time.Now().Add(time.Second)
			return &UpMonBillingHistory{BillingSeries: []UpMonBillingSeriesPoint{{Day: GroupUsageDate(time.Now()), ExpiresAt: &expiry}}}, nil
		}
		scheduler := &UpMonScheduler{Refresh: &UpMonRefreshService{Store: upMonBillingWarmRefreshStore{}}, Interval: time.Hour, billing: warmer}
		scheduler.Start(context.Background())
		defer scheduler.Stop()
		time.Sleep(389 * time.Second)
		synctest.Wait()
		calls := warmer.recordedCalls()
		require.Len(t, calls, 3)
		require.Equal(t, 30*time.Second, calls[1].at.Sub(start))
		require.Equal(t, 90*time.Second, calls[2].at.Sub(start))
		require.Equal(t, calls[0].from, calls[2].from)
		time.Sleep(time.Second)
		synctest.Wait()
		calls = warmer.recordedCalls()
		require.Len(t, calls, 4)
		require.Equal(t, calls[0].to, calls[3].from)
	})
}

func TestUpMonSchedulerBillingWarmDoesNotBlockCollectionAndWaitsOnStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		canceled, release := make(chan struct{}), make(chan struct{})
		warmer := newUpMonBillingWarmStub(1)
		warmer.buildReport = func(ctx context.Context) (*UpMonBillingHistory, error) {
			<-ctx.Done()
			close(canceled)
			<-release
			return nil, ctx.Err()
		}
		var cycles atomic.Int32
		scheduler := &UpMonScheduler{
			Refresh: &UpMonRefreshService{Store: upMonBillingWarmRefreshStore{}},
			billing: warmer,
			OnCycle: func(context.Context, []*UpMonRefreshResult) { cycles.Add(1) },
		}
		scheduler.Start(context.Background())
		time.Sleep(3 * time.Second)
		synctest.Wait()
		require.GreaterOrEqual(t, cycles.Load(), int32(2))
		require.Len(t, warmer.recordedCalls(), 1)

		stopped := make(chan struct{})
		go func() {
			scheduler.Stop()
			close(stopped)
		}()
		<-canceled
		synctest.Wait()
		require.True(t, scheduler.Running())
		close(release)
		<-stopped
		require.False(t, scheduler.Running())
		require.Len(t, warmer.recordedCalls(), 1)
	})
}
