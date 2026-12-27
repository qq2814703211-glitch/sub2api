package service

import (
	"context"
	"fmt"
	"strings"

	"entgo.io/ent/dialect"
	dbent "github.com/Wei-Shaw/sub2api/ent"
)

// paymentEvidenceLockKey canonicalises a chain tx hash into the single key
// both claim channels (native_usdt and the EPUSDT-era claim tables) lock on:
// 64-hex hashes compare without their 0x prefix and in lower case (the same
// form nativeUsdtTxHashVariants / normalizeEpusdtBlockTransactionID use), while
// non-hex ids (Solana signatures, TON hashes) keep their exact casing.
func paymentEvidenceLockKey(txHash string) string {
	h := strings.TrimSpace(txHash)
	if h == "" {
		return ""
	}
	bare := strings.TrimPrefix(strings.TrimPrefix(h, "0x"), "0X")
	if len(bare) == 64 && isHexString(bare) {
		return "tx:" + strings.ToLower(bare)
	}
	return "hash:" + h
}

func isHexString(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'f', c >= 'A' && c <= 'F':
		default:
			return false
		}
	}
	return len(s) > 0
}

// lockPaymentEvidenceTx is the ONE shared serialisation point between the
// native_usdt claim path and the EPUSDT-era claim path (payment_fulfillment.go
// claimEpusdtBlockTransactionForCurrency). Before checking or inserting any
// claim row, the caller's transaction takes a transaction-scoped advisory lock
// on the canonical tx hash, so two independent processes racing for the same
// on-chain transfer are serialised on the database: the winner's claim is
// committed before the loser runs its cross-table lookups, and the loser sees
// the committed row and refuses.
//
// The lock is released automatically at COMMIT/ROLLBACK (pg_advisory_xact_lock).
// Non-PostgreSQL drivers (SQLite fixtures) have a single writer and keep the
// previous check-then-insert behaviour.
func lockPaymentEvidenceTx(ctx context.Context, client *dbent.Client, txHash string) error {
	if client == nil || client.Driver() == nil || client.Driver().Dialect() != dialect.Postgres {
		return nil
	}
	key := paymentEvidenceLockKey(txHash)
	if key == "" {
		return nil
	}
	if _, err := client.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, key); err != nil {
		return fmt.Errorf("lock payment evidence %s: %w", key, err)
	}
	return nil
}
