package service

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	// nativeUsdtScanRunnerInterval is how often the background runner sweeps
	// every enabled native USDT network. Each tick is a bounded ScanNativeUsdtOnce
	// pass (its own cursor lease + incomplete window hold), so a slow chain never
	// blocks the next tick for another network.
	nativeUsdtScanRunnerInterval = 15 * time.Second
	// nativeUsdtScanRunnerLeaderKey elects one instance for the sweep. The
	// per-network cursor lease inside ScanNativeUsdtOnce stays the hard
	// single-writer gate; the leader lock merely avoids N instances all polling
	// chain RPC heads.
	nativeUsdtScanRunnerLeaderKey = "payment:native:usdt:scan:leader"
	// nativeUsdtScanRunnerLeaderTTL must exceed one sweep timeout.
	nativeUsdtScanRunnerLeaderTTL = 2 * time.Minute
	// nativeUsdtScanRunnerTickTimeout bounds one network's scan on the
	// background path.
	nativeUsdtScanRunnerTickTimeout = 90 * time.Second
)

// NativeUsdtScanRunner periodically scans every enabled native USDT network so
// new orders are discovered, confirmed and credited without any admin click.
// It follows the PaymentOrderExpiryService pattern: started by the wire
// provider when BackgroundJobsEnabled() is true, stopped through appLifecycle,
// gated by a singleton leader lock, and the per-network cursor lease in
// ScanNativeUsdtOnce remains the authoritative single-writer lock.
type NativeUsdtScanRunner struct {
	paymentSvc *PaymentService
	interval   time.Duration
	stopCh     chan struct{}
	stopOnce   sync.Once
	wg         sync.WaitGroup

	lockCache  LeaderLockCache
	db         *sql.DB
	instanceID string
}

func NewNativeUsdtScanRunner(paymentSvc *PaymentService, interval time.Duration) *NativeUsdtScanRunner {
	return &NativeUsdtScanRunner{
		paymentSvc: paymentSvc,
		interval:   interval,
		stopCh:     make(chan struct{}),
		instanceID: uuid.NewString(),
	}
}

// SetLeaderLock injects the leader-lock cache and DB used to elect one
// instance per sweep. Both nil = run ungated (single-instance/tests).
func (r *NativeUsdtScanRunner) SetLeaderLock(lockCache LeaderLockCache, db *sql.DB) {
	if r == nil {
		return
	}
	r.lockCache = lockCache
	r.db = db
}

func (r *NativeUsdtScanRunner) Start() {
	if r == nil || r.paymentSvc == nil || r.interval <= 0 {
		return
	}
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		ticker := time.NewTicker(r.interval)
		defer ticker.Stop()
		r.runAt(time.Now())
		for {
			select {
			case tick := <-ticker.C:
				r.runAt(tick)
			case <-r.stopCh:
				return
			}
		}
	}()
}

func (r *NativeUsdtScanRunner) Stop() {
	if r == nil {
		return
	}
	r.stopOnce.Do(func() { close(r.stopCh) })
	r.wg.Wait()
}

// runAt scans both available networks and networks with unresolved orders.
func (r *NativeUsdtScanRunner) runAt(tick time.Time) {
	lockCtx, lockCancel := context.WithTimeout(context.Background(), 2*time.Second)
	claimed, claimErr := claimScheduledWindow(lockCtx, r.lockCache, nativeUsdtScanRunnerLeaderKey, r.instanceID, tick, r.interval)
	if claimErr == nil && !claimed {
		lockCancel()
		return
	}
	// Cache failure falls through to the singleton DB lock and durable network cursor.
	release, ok := tryAcquireSingletonLeaderLock(lockCtx, r.lockCache, r.db, nativeUsdtScanRunnerLeaderKey, r.instanceID, nativeUsdtScanRunnerLeaderTTL)
	lockCancel()
	if !ok {
		return
	}
	defer release()

	cfgCtx, cfgCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cfgCancel()
	cfg, err := r.paymentSvc.configService.GetNativeUsdtConfig(cfgCtx)
	if err != nil {
		slog.Warn("[NativeUsdtScanRunner] read config failed", "error", err)
		return
	}
	networks, err := r.paymentSvc.nativeUsdtOpenScanNetworks(cfgCtx)
	if err != nil {
		slog.Warn("[NativeUsdtScanRunner] read outstanding networks failed", "error", err)
		return
	}
	if cfg.Enabled {
		for _, st := range r.paymentSvc.configService.NativeUsdtAvailableNetworks(cfg) {
			networks[st.Network.Key] = cfg.NetworksVersion
		}
	}
	keys := make([]string, 0, len(networks))
	for key := range networks {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		// Stop requested between networks: leave the rest for the next start.
		select {
		case <-r.stopCh:
			return
		default:
		}
		scanCtx, scanCancel := context.WithTimeout(context.Background(), nativeUsdtScanRunnerTickTimeout)
		res, scanErr := r.paymentSvc.ScanNativeUsdtOnce(scanCtx, key, "runner:"+r.instanceID)
		scanCancel()
		if scanErr != nil {
			if !errors.Is(scanErr, context.Canceled) {
				slog.Warn("[NativeUsdtScanRunner] scan failed", "network", key, "error", scanErr)
			}
			continue
		}
		if res == nil {
			continue
		}
		if res.Credits > 0 || res.Reorged > 0 || res.Incomplete || res.LeaseSkipped {
			slog.Info("[NativeUsdtScanRunner] scan pass",
				"network", key,
				"credits", res.Credits,
				"reorged", res.Reorged,
				"incomplete", res.Incomplete,
				"lease_skipped", res.LeaseSkipped,
				"to_block", res.ToBlock)
		}
	}
}

// ProvideNativeUsdtScanRunner builds the runner with the production interval
// and starts it when background jobs are enabled. Exported for wire.
func ProvideNativeUsdtScanRunner(paymentSvc *PaymentService, lockCache LeaderLockCache, db *sql.DB) *NativeUsdtScanRunner {
	runner := NewNativeUsdtScanRunner(paymentSvc, nativeUsdtScanRunnerInterval)
	runner.SetLeaderLock(lockCache, db)
	if BackgroundJobsEnabled() {
		runner.Start()
	}
	return runner
}
