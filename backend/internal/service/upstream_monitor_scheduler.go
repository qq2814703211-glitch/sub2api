package service

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// UpMonScheduler 周期刷新到期渠道（K07）。手动/全量/周期共用同一个
// UpMonRefreshService.refreshAll，因此共享同一套租约、代次比较与有界并发。
type UpMonScheduler struct {
	Refresh      *UpMonRefreshService
	Interval     time.Duration
	InitialDelay time.Duration
	OnCycle      func(ctx context.Context, results []*UpMonRefreshResult)
	OnCycleError func(ctx context.Context, err error)

	locks   LeaderLockCache
	mu      sync.Mutex
	running bool
	cancel  context.CancelFunc
	done    chan struct{}
}

func (s *UpMonScheduler) interval() time.Duration {
	if s != nil && s.Interval > 0 {
		return s.Interval
	}
	return 5 * time.Minute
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
	defer close(done)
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
	for {
		select {
		case <-ctx.Done():
			return
		case tick := <-ticker.C:
			if ctx.Err() != nil {
				return
			}
			acquired, lockErr := claimScheduledWindow(ctx, s.locks, "upmon:refresh", s.Refresh.owner(), tick, s.interval())
			if lockErr != nil {
				slog.Warn("upstream_monitor_scheduler_lock_failed", "err", lockErr)
			}
			if !acquired {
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
	s.running = false
	s.cancel = nil
	s.done = nil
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
