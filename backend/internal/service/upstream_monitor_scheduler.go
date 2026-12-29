package service

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
)

type upMonBillingWarmer interface {
	BillingHistory(ctx context.Context, fromDay, toDay string) (*UpMonBillingHistory, error)
	defaultRefreshInterval(ctx context.Context) (int, error)
}

// UpMonScheduler 周期刷新到期渠道（K07）。手动/全量/周期共用同一个
// UpMonRefreshService.refreshAll，因此共享同一套租约、代次比较与有界并发。
type UpMonScheduler struct {
	Refresh      *UpMonRefreshService
	Interval     time.Duration
	InitialDelay time.Duration
	OnCycle      func(ctx context.Context, results []*UpMonRefreshResult)
	OnCycleError func(ctx context.Context, err error)

	locks   LeaderLockCache
	billing upMonBillingWarmer
	mu      sync.Mutex
	running bool
	cancel  context.CancelFunc
	done    chan struct{}
}

func (s *UpMonScheduler) interval() time.Duration {
	if s != nil && s.Interval > 0 {
		return s.Interval
	}
	return time.Second
}

// Start 启动周期循环；重复调用无副作用。
func (s *UpMonScheduler) Start(parent context.Context) {
	if s == nil || s.Refresh == nil {
		return
	}
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(parent)
	s.cancel = cancel
	s.running = true
	done := make(chan struct{})
	s.done = done
	s.mu.Unlock()

	go s.loop(ctx, done)
}

func (s *UpMonScheduler) loop(ctx context.Context, done chan struct{}) {
	var workers sync.WaitGroup
	defer func() {
		workers.Wait()
		s.mu.Lock()
		s.running = false
		s.cancel = nil
		s.done = nil
		close(done)
		s.mu.Unlock()
	}()
	if s.billing != nil {
		workers.Go(func() { s.warmBilling(ctx) })
	}
	if delay := s.InitialDelay; delay > 0 {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
	ticker := time.NewTicker(s.interval())
	defer ticker.Stop()
	lockDown := false
	for {
		select {
		case <-ctx.Done():
			return
		case tick := <-ticker.C:
			if ctx.Err() != nil {
				return
			}
			lockCtx, cancel := context.WithTimeout(ctx, time.Second)
			acquired, lockErr := claimScheduledWindow(lockCtx, s.locks, "upmon:refresh", s.Refresh.owner(), tick, s.interval())
			cancel()
			if lockErr != nil {
				// The database still serializes each channel and re-checks when it
				// is due after acquisition, including when Redis is unavailable.
				if !lockDown {
					slog.Warn("upstream_monitor_scheduler_lock_failed")
				}
				lockDown = true
			} else {
				lockDown = false
			}
			if !acquired && lockErr == nil {
				continue
			}
			results, err := s.Refresh.refreshAll(ctx, true)
			if err != nil {
				slog.Warn("upstream_monitor_scheduler_cycle_failed", "err", upMonSanitizeMessage(err.Error()))
				if s.OnCycleError != nil {
					s.OnCycleError(ctx, err)
				}
				continue
			}
			if s.OnCycle != nil {
				s.OnCycle(ctx, results)
			}
		}
	}
}

const (
	upMonBillingSettingsPoll = time.Minute
	upMonBillingEmptyPoll    = 5 * time.Minute
	upMonBillingMinBackoff   = 30 * time.Second
	upMonBillingMaxBackoff   = 5 * time.Minute
)

// warmBilling uses a single worker so a slow report never delays channel collection
// and a new report cannot start until the previous request has returned.
func (s *UpMonScheduler) warmBilling(ctx context.Context) {
	var day, fromDay string
	var refreshAt, settingsAt, nextDayStart time.Time
	var interval int
	var backoff time.Duration
	timer := time.NewTimer(0)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			if ctx.Err() != nil {
				return
			}
		}
		now := time.Now()
		if !now.Before(settingsAt) {
			seconds, err := s.billing.defaultRefreshInterval(ctx)
			now = time.Now()
			settingsAt = now.Add(upMonBillingSettingsPoll)
			if ctx.Err() != nil {
				return
			}
			if err == nil && interval != seconds {
				interval = seconds
				if backoff == 0 {
					refreshAt = now
				}
			}
		}
		if today := GroupUsageDate(now); day != today {
			day, fromDay = today, GroupUsageDate(GroupUsageYesterdayStart(now))
			nextDayStart = upMonBillingNextDayStart(now)
			refreshAt, backoff = now, 0
		}
		if !now.Before(refreshAt) {
			report, err := s.billing.BillingHistory(ctx, fromDay, day)
			if ctx.Err() != nil {
				return
			}
			completed := time.Now()
			if err != nil {
				if backoff == 0 {
					backoff = upMonBillingMinBackoff
				} else {
					backoff = min(2*backoff, upMonBillingMaxBackoff)
				}
				refreshAt = completed.Add(backoff)
				slog.Warn("upstream_monitor_billing_warm_failed", "err", upMonSanitizeMessage(err.Error()))
			} else {
				fromDay, backoff = day, 0
				refreshAt = upMonBillingNextRefresh(report, day, completed)
			}
		}
		wakeAt := refreshAt
		if settingsAt.Before(wakeAt) {
			wakeAt = settingsAt
		}
		if nextDayStart.Before(wakeAt) {
			wakeAt = nextDayStart
		}
		timer.Reset(time.Until(wakeAt))
	}
}

func upMonBillingNextDayStart(now time.Time) time.Time {
	year, month, day := now.In(timezone.Location()).Date()
	return groupUsageDayStart(year, month, day+1)
}

func upMonBillingNextRefresh(report *UpMonBillingHistory, day string, completed time.Time) time.Time {
	for _, point := range report.BillingSeries {
		if point.Day == day && point.TotalChannels > 0 && point.ExpiresAt != nil {
			if point.ExpiresAt.After(completed) {
				return *point.ExpiresAt
			}
			// A short-lived point can expire while the range request is still running.
			return completed.Add(time.Second)
		}
	}
	return completed.Add(upMonBillingEmptyPoll)
}

// Stop 停止周期循环并等待当前轮次退出。
func (s *UpMonScheduler) Stop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if !s.running {
		s.mu.Unlock()
		return
	}
	cancel := s.cancel
	done := s.done
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

// Running 返回循环是否在跑。
func (s *UpMonScheduler) Running() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running
}

// TriggerOnce 手动触发一轮全量刷新（与周期共用刷新器）；停用后不会再启动新轮次。
func (s *UpMonScheduler) TriggerOnce(ctx context.Context) ([]*UpMonRefreshResult, error) {
	if s == nil || s.Refresh == nil {
		return nil, newUpMonError(UpMonErrUnavailable, 0, "scheduler refresh service is not configured")
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return s.Refresh.RefreshAll(ctx)
}
