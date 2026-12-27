package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/ent/paymentauditlog"
)

// nativeUsdtTxHashVariants compares EVM and TRON 64-hex hashes with or
// without a prefix. Case-sensitive chain identifiers remain byte-for-byte.
func nativeUsdtTxHashVariants(raw string) []string {
	h := strings.TrimSpace(raw)
	if h == "" {
		return nil
	}
	bare := strings.TrimPrefix(strings.TrimPrefix(h, "0x"), "0X")
	if len(bare) != 64 || !isHexString(bare) {
		return []string{h}
	}
	bare = strings.ToLower(bare)
	return []string{bare, "0x" + bare}
}

func nativeUsdtTxHashesEqual(left, right string) bool {
	return paymentEvidenceLockKey(left) != "" && paymentEvidenceLockKey(left) == paymentEvidenceLockKey(right)
}

// nativeUsdtTableExists reports whether a raw-SQL table is present in the
// current schema. Checking first (instead of issuing the query and tolerating
// the error) matters on PostgreSQL: a failed statement aborts the surrounding
// transaction, so an optional cross-check against a table that a partially
// migrated deployment does not have would poison the credit transaction.
func nativeUsdtTableExists(ctx context.Context, client *dbent.Client, table string) (bool, error) {
	var n int
	if nativeUsdtIsPG(client) {
		if err := queryFirstInt64Scan(ctx, client, `SELECT (to_regclass($1) IS NOT NULL)::int`, &n, table); err != nil {
			return false, err
		}
		return n == 1, nil
	}
	if err := queryFirstInt64Scan(ctx, client, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`, &n, table); err != nil {
		return false, err
	}
	return n > 0, nil
}

// queryFirstInt64Scan scans the first column of the first row into dst.
func queryFirstInt64Scan(ctx context.Context, client *dbent.Client, q string, dst *int, args ...any) error {
	rows, err := client.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	if rows.Next() {
		return rows.Scan(dst)
	}
	return rows.Err()
}

// nativeUsdtLegacyClaimOwner looks for an EPUSDT-era evidence claim (the
// durable claim tables and the historical manual-review audits keyed by the
// same tx hash) that already belongs to a DIFFERENT order. Any hit means the
// native_usdt event cannot be auto-credited: a gateway receipt and an on-chain
// receipt for one transfer must never fund two orders.
func nativeUsdtLegacyClaimOwner(ctx context.Context, client *dbent.Client, txHash string, orderID int64) (int64, error) {
	variants := nativeUsdtTxHashVariants(txHash)
	if len(variants) == 0 {
		return 0, nil
	}
	pg := nativeUsdtIsPG(client)
	place := func(i int) string {
		if pg {
			return fmt.Sprintf("$%d", i)
		}
		return "?"
	}
	for _, table := range []string{"epusdt_payment_claims", "epusdt_payment_trade_claims"} {
		present, terr := nativeUsdtTableExists(ctx, client, table)
		if terr != nil {
			return 0, terr
		}
		if !present {
			continue
		}
		column := "block_transaction_id"
		if len(variants) > 1 {
			column = "lower(block_transaction_id)"
		}
		q := fmt.Sprintf("SELECT order_id FROM %s WHERE %s IN (%s,%s) AND order_id<>%s LIMIT 1", table, column, place(1), place(2), place(3))
		owner, err := queryFirstInt64(ctx, client, q, variants[0], variantAt(variants, 1), orderID)
		if err != nil {
			return 0, err
		}
		if owner != 0 {
			return owner, nil
		}
	}
	return 0, nil
}

func variantAt(v []string, i int) string {
	if i < len(v) {
		return v[i]
	}
	return v[0]
}

func queryFirstInt64(ctx context.Context, client *dbent.Client, q string, args ...any) (int64, error) {
	rows, err := client.QueryContext(ctx, q, args...)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	if rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			return 0, err
		}
		return v, nil
	}
	return 0, rows.Err()
}

// nativeUsdtLegacyAuditOwner bridges pre-claim-table EPUSDT manual reviews that
// only recorded the tx hash in the audit detail.
func nativeUsdtLegacyAuditOwner(ctx context.Context, client *dbent.Client, txHash string, orderID int64) (int64, error) {
	variants := map[string]bool{}
	for _, v := range nativeUsdtTxHashVariants(txHash) {
		variants[v] = true
	}
	logs, err := client.PaymentAuditLog.Query().Where(
		paymentauditlog.ActionIn(PaymentManualReviewAction, PaymentManualApprovedAction),
	).All(ctx)
	if err != nil {
		return 0, err
	}
	for _, log := range logs {
		var detail map[string]any
		if json.Unmarshal([]byte(log.Detail), &detail) != nil {
			continue
		}
		block, _ := detail["blockTransactionID"].(string)
		if block == "" {
			continue
		}
		matched := false
		for _, v := range nativeUsdtTxHashVariants(block) {
			if variants[v] {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		oid, perr := strconv.ParseInt(strings.TrimSpace(log.OrderID), 10, 64)
		if perr != nil || oid == 0 {
			continue
		}
		if oid != orderID {
			return oid, nil
		}
	}
	return 0, nil
}

// nativeUsdtClaimConflict reports whether the tx hash is already claimed by a
// native_usdt order different from orderID (the new->old direction of the
// interlock: an EPUSDT receipt reusing a hash a native claim already owns is
// refused for the other order).
func nativeUsdtClaimConflict(ctx context.Context, client *dbent.Client, txHash string, orderID int64) (int64, error) {
	variants := nativeUsdtTxHashVariants(txHash)
	if len(variants) == 0 {
		return 0, nil
	}
	pg := nativeUsdtIsPG(client)
	place := func(i int) string {
		if pg {
			return fmt.Sprintf("$%d", i)
		}
		return "?"
	}
	column := "tx_hash"
	if len(variants) > 1 {
		column = "lower(tx_hash)"
	}
	q := fmt.Sprintf("SELECT order_id FROM usdt_claims WHERE %s IN (%s,%s) AND order_id<>%s LIMIT 1", column, place(1), place(2), place(3))
	owner, err := queryFirstInt64(ctx, client, q, variants[0], variantAt(variants, 1), orderID)
	if err != nil && nativeUsdtTableMissing(err) {
		// Legacy/partial schemas (older unit fixtures) may not have the
		// native claim table yet: absence is not a conflict.
		return 0, nil
	}
	return owner, err
}

// nativeUsdtTableMissing reports whether err is a missing-table error from
// either PostgreSQL or SQLite, so optional cross-checks degrade to no-op on
// schemas that predate the native tables.
func nativeUsdtTableMissing(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no such table") ||
		strings.Contains(msg, "does not exist") ||
		strings.Contains(msg, "undefined table")
}
