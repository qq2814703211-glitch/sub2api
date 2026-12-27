//go:build integration

package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestGC320T01 proves the scan cursor contract: a single writer lease, no head
// advancement when the window hit a transient gap, and a re-scan of exactly the
// same [from,to] window afterwards that then advances.
func TestGC320T01(t *testing.T) {
	t.Run("lease_is_single_writer", func(t *testing.T) {
		f := gc320T04Setup(t)
		// First scanner holds the lease and completes its window.
		first, err := f.svcScan.ScanNativeUsdtOnce(f.ctx, "binance", "owner-a")
		require.NoError(t, err)
		require.False(t, first.LeaseSkipped)
		require.Equal(t, uint64(110), first.ToBlock)
		var status string
		require.NoError(t, f.db.QueryRowContext(f.ctx, `SELECT status FROM usdt_amount_slots WHERE order_id=$1`, f.order.OrderID).Scan(&status))
		require.Equal(t, "cooldown", status, "settled payments cannot hold active slots indefinitely")

		// Hold the lease manually, as a still-running scanner would.
		require.NoError(t, f.db.QueryRowContext(f.ctx, `SELECT 1`).Scan(new(int)))
		_, err = f.db.ExecContext(f.ctx,
			`UPDATE usdt_cursors SET lease_owner='holder', lease_until=NOW() + interval '120 seconds' WHERE chain_identity='evm:56' AND cursor_kind='head'`)
		require.NoError(t, err)

		second, err := f.svcScan.ScanNativeUsdtOnce(f.ctx, "binance", "owner-b")
		require.NoError(t, err)
		t.Logf("second scanner: %+v", *second)
		require.True(t, second.LeaseSkipped, "a second scanner must not scan while the lease is held")
		require.Zero(t, second.EventsStored)
	})

	t.Run("transient_gap_holds_cursor_then_rescans_same_window", func(t *testing.T) {
		f := gc320T04Setup(t)
		// A pending receipt: the chain has the block but not the tx result yet.
		f.node.mu.Lock()
		f.node.dropReceipt = true
		f.node.mu.Unlock()

		first, err := f.svcScan.ScanNativeUsdtOnce(f.ctx, "binance", "gap-a")
		require.NoError(t, err)
		t.Logf("scan with missing receipt: %+v", *first)
		require.True(t, first.Incomplete, "a transient receipt miss must mark the window incomplete")
		require.Zero(t, first.Credits)
		require.Equal(t, uint64(1), first.FromBlock)

		var lastBlock, retryFrom, retryTo int64
		var reason string
		require.NoError(t, f.db.QueryRowContext(f.ctx,
			`SELECT last_block_number, retry_from_block, retry_to_block, incomplete_reason FROM usdt_cursors WHERE chain_identity='evm:56' AND cursor_kind='head'`).
			Scan(&lastBlock, &retryFrom, &retryTo, &reason))
		require.Zero(t, lastBlock, "the head cursor must not advance on an incomplete window")
		require.Equal(t, int64(first.FromBlock), retryFrom)
		require.Equal(t, int64(first.ToBlock), retryTo)
		require.Contains(t, reason, "evm_tx_pending")

		// The receipt becomes available: the re-scan must use the SAME window,
		// not cursor+1 (which would skip the missed block).
		f.node.mu.Lock()
		f.node.dropReceipt = false
		f.node.mu.Unlock()

		second, err := f.svcScan.ScanNativeUsdtOnce(f.ctx, "binance", "gap-b")
		require.NoError(t, err)
		t.Logf("retry scan: %+v", *second)
		require.Equal(t, uint64(1), second.FromBlock)
		require.Equal(t, first.ToBlock, second.ToBlock, "the retry must cover exactly the missed window")
		require.False(t, second.Incomplete)
		require.Equal(t, 1, second.Credits)

		require.NoError(t, f.db.QueryRowContext(f.ctx,
			`SELECT last_block_number, retry_from_block, retry_to_block, incomplete_reason FROM usdt_cursors WHERE chain_identity='evm:56' AND cursor_kind='head'`).
			Scan(&lastBlock, &retryFrom, &retryTo, &reason))
		require.Equal(t, int64(second.ToBlock), lastBlock, "a complete window advances the cursor to its end")
		require.Zero(t, retryFrom)
		require.Zero(t, retryTo)
		require.Empty(t, reason)

		f.assertCreditedOnce(t)
	})

	t.Run("reacquiring_same_owner_fences_stale_generation", func(t *testing.T) {
		f := gc320T04Setup(t)
		acquire := func() nativeUsdtCursor {
			c, got, err := nativeUsdtAcquireLease(f.ctx, f.svcScan.entClient, "binance", "evm:56", "7", "same-runner")
			require.NoError(t, err)
			require.True(t, got)
			return c
		}
		first := acquire()
		_, err := f.db.ExecContext(f.ctx, "UPDATE usdt_cursors SET lease_until=NOW()-interval '1 second' WHERE chain_identity='evm:56'")
		require.NoError(t, err)
		second := acquire()
		require.Greater(t, second.generation, first.generation)
		require.Error(t, first.saveWindow(f.ctx, f.svcScan.entClient, 1, 99, ""))
		require.Error(t, first.saveWindow(f.ctx, f.svcScan.entClient, 1, 100, "old"))
		first.release(f.ctx, f.svcScan.entClient)
		require.NoError(t, second.saveWindow(f.ctx, f.svcScan.entClient, 1, 110, ""))
		second.release(f.ctx, f.svcScan.entClient)
	})

	t.Run("interrupted_scan_recovers_without_double_credit", func(t *testing.T) {
		f := gc320T04Setup(t)
		// A scanner that died mid-window leaves the lease behind; the next run
		// after expiry must still credit exactly once.
		_, err := f.db.ExecContext(f.ctx,
			`INSERT INTO usdt_cursors (network_key, chain_identity, cursor_kind, config_version, lease_owner, lease_until)
			 VALUES ('binance','evm:56','head',7,'dead-scanner',NOW() - interval '1 second')
			 ON CONFLICT (chain_identity, cursor_kind) DO UPDATE SET lease_owner='dead-scanner', lease_until=NOW() - interval '1 second'`)
		require.NoError(t, err)

		res, err := f.svcScan.ScanNativeUsdtOnce(f.ctx, "binance", "recovered")
		require.NoError(t, err)
		t.Logf("recovered scan: %+v", *res)
		require.False(t, res.LeaseSkipped, "an expired lease must be reclaimable")
		require.Equal(t, 1, res.Credits)

		// The recovered scanner released the lease, so a following run only
		// walks new blocks and never re-credits.
		next, err := f.svcScan.ScanNativeUsdtOnce(f.ctx, "binance", "after-recovery")
		require.NoError(t, err)
		t.Logf("next scan: %+v", *next)
		require.Equal(t, uint64(res.ToBlock)+1, next.FromBlock)
		require.Zero(t, next.Credits)

		f.assertCreditedOnce(t)
	})
}
