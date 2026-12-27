//go:build integration

package repository

// Lease atomicity (GloryCode 0.3.20, lane up-bind, operator #2172).
//
// The old implementation ran `SELECT ... FOR UPDATE` and then a separate
// `UPDATE`. A bare SELECT ... FOR UPDATE outside an explicit transaction holds
// no lock — every statement is its own transaction — so two instances could
// both read generation N and both acquire the channel, refreshing it twice
// concurrently and stamping both results with the same generation.
//
// These tests use *two separate connection pools* against the same database,
// which is exactly the multi-instance case the lease exists for.
//
// Run:
//   go test -tags=integration -p 1 -count=1 -v -run '^TestGC320Lease' ./internal/repository

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

// newSecondPool opens an independent pool on the same database as the harness,
// so the two racers share no connections and no session state.
func newSecondPool(t *testing.T) *sql.DB {
	t.Helper()
	dsn := integrationDSN
	if dsn == "" {
		t.Skip("integration DSN not configured")
	}
	if parsed, err := pq.ParseURL(dsn); err == nil {
		dsn = parsed
	}
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, db.Ping())
	return db
}

func TestGC320Lease01ConcurrentAcquireAcrossTwoPools(t *testing.T) {
	ctx := context.Background()
	poolA := integrationDB
	poolB := newSecondPool(t)
	repoA := NewUpstreamMonitorRepository(poolA)
	repoB := NewUpstreamMonitorRepository(poolB)

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	channel := upmonBindingTestChannel(t, repoA, suffix)

	var (
		wg      sync.WaitGroup
		start   = make(chan struct{})
		results = make([]struct {
			gen int64
			ok  bool
			err error
		}, 2)
	)
	racers := []*UpstreamMonitorRepository{repoA, repoB}
	owners := []string{"owner-a", "owner-b"}
	for i := range racers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			gen, ok, err := racers[idx].AcquireRefreshLease(ctx, channel.ID, owners[idx], time.Minute)
			results[idx] = struct {
				gen int64
				ok  bool
				err error
			}{gen, ok, err}
		}(i)
	}
	close(start)
	wg.Wait()

	for i, r := range results {
		require.NoError(t, r.err, "racer %d must not error", i)
	}
	acquired := 0
	for _, r := range results {
		if r.ok {
			acquired++
		}
	}
	require.Equal(t, 1, acquired, "exactly one of two independent pools may own the channel")

	final, err := repoA.CurrentRefreshGeneration(ctx, channel.ID)
	require.NoError(t, err)
	require.EqualValues(t, 1, final, "a single successful acquire advances the generation exactly once")
}

// TestGC320Lease02ExpiredLeaseIsTakenOver proves a crashed holder cannot wedge a
// channel: once its lease expires, another pool acquires and the generation
// advances.
func TestGC320Lease02ExpiredLeaseIsTakenOver(t *testing.T) {
	ctx := context.Background()
	poolB := newSecondPool(t)
	repoA := NewUpstreamMonitorRepository(integrationDB)
	repoB := NewUpstreamMonitorRepository(poolB)

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	channel := upmonBindingTestChannel(t, repoA, suffix)

	gen, ok, err := repoA.AcquireRefreshLease(ctx, channel.ID, "owner-a", 50*time.Millisecond)
	require.NoError(t, err)
	require.True(t, ok)
	require.EqualValues(t, 1, gen)

	// While it is live, the other pool is refused.
	_, ok, err = repoB.AcquireRefreshLease(ctx, channel.ID, "owner-b", time.Minute)
	require.NoError(t, err)
	require.False(t, ok, "a live lease must refuse the second pool")

	time.Sleep(120 * time.Millisecond)

	genB, ok, err := repoB.AcquireRefreshLease(ctx, channel.ID, "owner-b", time.Minute)
	require.NoError(t, err)
	require.True(t, ok, "an expired lease must be takeable")
	require.EqualValues(t, 2, genB, "the takeover advances the generation so the old holder is stale")
}

// TestGC320Lease03StaleReleaseIsRejected proves a holder whose generation has
// moved on cannot release (and therefore cannot make its result look current).
func TestGC320Lease03StaleReleaseIsRejected(t *testing.T) {
	ctx := context.Background()
	poolB := newSecondPool(t)
	repoA := NewUpstreamMonitorRepository(integrationDB)
	repoB := NewUpstreamMonitorRepository(poolB)

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	channel := upmonBindingTestChannel(t, repoA, suffix)

	genOld, ok, err := repoA.AcquireRefreshLease(ctx, channel.ID, "owner-a", 50*time.Millisecond)
	require.NoError(t, err)
	require.True(t, ok)

	time.Sleep(120 * time.Millisecond)
	genNew, ok, err := repoB.AcquireRefreshLease(ctx, channel.ID, "owner-b", time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	require.Greater(t, genNew, genOld)

	require.ErrorIs(t, repoA.ReleaseRefreshLease(ctx, channel.ID, "owner-a", genOld), ErrUpmonStaleGeneration,
		"a superseded holder must not be able to release the newer lease")
	require.NoError(t, repoB.ReleaseRefreshLease(ctx, channel.ID, "owner-b", genNew))
}
