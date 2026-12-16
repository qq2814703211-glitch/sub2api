package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
)

const (
	channelMonitorV3ProbeBucket       = 5 * time.Minute
	channelMonitorV3ProbeDeadline     = probeFirstTokenTimeout + 10*time.Second
	channelMonitorV3ProbeWriteTimeout = 5 * time.Second
)

// ChannelMonitorV3ProbeRunner schedules probes from the independent V3 config.
type ChannelMonitorV3ProbeRunner struct {
	service *ChannelMonitorV3Service
	probe   ChannelMonitorV3Prober
	locks   LeaderLockCache
	now     func() time.Time

	lifecycle sync.Mutex
	cancel    context.CancelFunc
	workers   sync.WaitGroup
}

type ChannelMonitorV3Prober interface {
	ProbeGroup(ctx context.Context, credential ChannelMonitorV3ProbeCredential, model string) (*int, error)
}

func NewChannelMonitorV3ProbeRunner(svc *ChannelMonitorV3Service, prober ChannelMonitorV3Prober, locks LeaderLockCache) *ChannelMonitorV3ProbeRunner {
	return &ChannelMonitorV3ProbeRunner{service: svc, probe: prober, locks: locks, now: time.Now}
}

func (r *ChannelMonitorV3ProbeRunner) Start() {
	r.lifecycle.Lock()
	defer r.lifecycle.Unlock()
	if r.cancel != nil || r.service == nil || r.probe == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	r.workers.Go(func() { r.loop(ctx) })
}

func (r *ChannelMonitorV3ProbeRunner) Stop() {
	r.lifecycle.Lock()
	defer r.lifecycle.Unlock()
	if r.cancel != nil {
		r.cancel()
		r.workers.Wait()
		r.cancel = nil
	}
}

func (r *ChannelMonitorV3ProbeRunner) loop(ctx context.Context) {
	active := make(map[int64]chan struct{})
	for ctx.Err() == nil {
		delay := r.schedule(ctx, active)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (r *ChannelMonitorV3ProbeRunner) schedule(ctx context.Context, active map[int64]chan struct{}) time.Duration {
	cfg, err := r.service.repo.GetConfig(ctx)
	if err != nil {
		slog.Warn("channel_monitor_v3: load config failed", "error", err)
	}
	if err != nil || cfg == nil || !cfg.Enabled {
		return ChannelMonitorV3DisabledIntervalFallback
	}
	groups := cfg.ProbeGroups()
	ids := make([]int64, 0, len(groups))
	for _, group := range groups {
		if group.HasOwnProbe() {
			ids = append(ids, group.GroupID)
		}
	}
	keys, err := r.service.repo.ProbeKeyGroups(ctx, ids)
	if err != nil {
		slog.Warn("channel_monitor_v3: list probe keys failed", "error", err)
		return ChannelMonitorV3DisabledIntervalFallback
	}
	now := r.now().UTC()
	bucket := now.Truncate(channelMonitorV3ProbeBucket)
	next := bucket.Add(channelMonitorV3ProbeBucket)
	for groupID, done := range active {
		select {
		case <-done:
			delete(active, groupID)
		default:
		}
	}
	for _, group := range groups {
		if !group.HasOwnProbe() {
			continue
		}
		interval := time.Duration(group.EffectiveIntervalSeconds()) * time.Second
		// Leave time for real traffic and for the probe to complete. Absolute
		// interval boundaries keep the phase stable across five-minute buckets.
		lead := min(channelMonitorV3ProbeDeadline, interval/2)
		nominal := now.Add(lead).Truncate(interval).Add(-lead)
		due := channelMonitorV3DueWithinBucket(nominal, lead)
		wake := due
		if !now.Before(due) {
			wake = channelMonitorV3DueWithinBucket(nominal.Add(interval), lead)
		}
		if wake.Before(next) {
			next = wake
		}
		ready := !now.Before(due) && !due.Before(bucket)
		provision := !keys[group.GroupID]
		if !ready && !provision {
			continue
		}
		if _, running := active[group.GroupID]; running {
			continue
		}
		done := make(chan struct{})
		active[group.GroupID] = done
		r.workers.Go(func() {
			defer close(done)
			var err error
			if ready {
				err = r.probeGroup(ctx, group, bucket, due, provision)
			} else {
				// Existing configs also need a key while waiting for their first due time.
				keyCtx, cancel := context.WithTimeout(ctx, channelMonitorV3ProbeWriteTimeout)
				defer cancel()
				_, err = r.service.repo.EnsureProbeKey(keyCtx, group.GroupID)
			}
			if err != nil && ctx.Err() == nil {
				slog.Warn("channel_monitor_v3: probe scheduling failed", "group_id", group.GroupID, "error", err)
			}
		})
	}
	// Config and enablement changes are observed within the existing recheck interval.
	delay := next.Sub(r.now())
	if delay < time.Millisecond {
		return time.Millisecond
	}
	return min(delay, ChannelMonitorV3DisabledIntervalFallback)
}

func channelMonitorV3DueWithinBucket(nominal time.Time, observation time.Duration) time.Time {
	earliest := nominal.Truncate(channelMonitorV3ProbeBucket).Add(observation)
	if nominal.Before(earliest) {
		return earliest
	}
	return nominal
}

func (r *ChannelMonitorV3ProbeRunner) probeGroup(ctx context.Context, group ChannelMonitorV3Group, bucket, due time.Time, provision bool) error {
	ctx, cancel := context.WithTimeout(ctx, channelMonitorV3ProbeDeadline)
	defer cancel()
	if r.locks != nil {
		lockKey := fmt.Sprintf("channel-monitor-v3:group:%d", group.GroupID)
		owner, err := randomHexString(16)
		if err != nil {
			return err
		}
		acquired, err := r.locks.TryAcquireLeaderLock(ctx, lockKey, owner, channelMonitorV3ProbeDeadline+10*time.Second)
		if err != nil || !acquired {
			return err
		}
		defer func() {
			releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			defer cancel()
			_ = r.locks.ReleaseLeaderLock(releaseCtx, lockKey, owner)
		}()
	}
	var credential ChannelMonitorV3ProbeCredential
	var probeErr error
	if provision {
		credential, probeErr = r.service.repo.EnsureProbeKey(ctx, group.GroupID)
	}
	end := bucket.Add(channelMonitorV3ProbeBucket)
	observedAt := r.now().UTC()
	if observedAt.Before(bucket) || !observedAt.Before(end) {
		return nil
	}
	busy, err := r.service.repo.GroupHasOrganicTraffic(ctx, group.GroupID, bucket, observedAt)
	if err != nil {
		return err
	}
	if busy {
		return probeErr
	}
	if !due.IsZero() {
		sampled, err := r.service.repo.GroupHasProbeSample(ctx, group.GroupID, due, end)
		if err != nil || sampled {
			return err
		}
	}
	model := strings.TrimSpace(group.Probe.PrimaryModel)
	if !provision {
		credential, probeErr = r.service.repo.EnsureProbeKey(ctx, group.GroupID)
	}
	checkedAt := r.now().UTC()
	if checkedAt.Before(bucket) || !checkedAt.Before(end) {
		return nil
	}
	sample := ChannelMonitorV3ProbeSample{GroupID: group.GroupID, Model: model, CheckedAt: checkedAt}
	if probeErr == nil {
		sample.TTFTMs, probeErr = r.probe.ProbeGroup(ctx, credential, model)
	}
	sample.Success = probeErr == nil
	if probeErr != nil {
		sample.TTFTMs = nil
		slog.Warn("channel_monitor_v3: probe failed", "group_id", group.GroupID, "model", model, "error", probeErr)
	}
	// Keep the result even when the inference request itself consumed its deadline.
	writeCtx, cancelWrite := context.WithTimeout(context.WithoutCancel(ctx), channelMonitorV3ProbeWriteTimeout)
	defer cancelWrite()
	return r.service.repo.InsertProbeSamples(writeCtx, []ChannelMonitorV3ProbeSample{sample})
}

var ErrChannelMonitorV3ProbeDisabled = errors.New("channel monitor v3 is disabled")

// ProbeOnce triggers each enabled group's primary model immediately, with the
// same real-traffic check as the scheduled path.
func (r *ChannelMonitorV3ProbeRunner) ProbeOnce(ctx context.Context) error {
	if r == nil || r.service == nil || r.probe == nil {
		return ErrChannelMonitorV3ProbeDisabled
	}
	cfg, err := r.service.repo.GetConfig(ctx)
	if err != nil {
		return err
	}
	if cfg == nil || !cfg.Enabled {
		return ErrChannelMonitorV3ProbeDisabled
	}
	bucket := r.now().UTC().Truncate(channelMonitorV3ProbeBucket)
	var wg sync.WaitGroup
	results := make(chan error, len(cfg.Groups))
	for _, group := range cfg.ProbeGroups() {
		if !group.HasOwnProbe() {
			continue
		}
		wg.Go(func() {
			if err := r.probeGroup(ctx, group, bucket, time.Time{}, false); err != nil {
				results <- fmt.Errorf("probe group %d: %w", group.GroupID, err)
			}
		})
	}
	wg.Wait()
	close(results)
	var errs []error
	for err := range results {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}
