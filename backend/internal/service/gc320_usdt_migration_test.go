//go:build integration

package service

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// R01: the 936 migration builds all five tables, is re-runnable, and enforces
// the real uniqueness keys with a PostgreSQL unique constraint instead of
// application-only checks.
func TestGC320R01(t *testing.T) {
	client, db, ctx := gc320Postgres(t)
	_ = client

	// the harness already ran 936 twice; assert every object exists in this schema
	wantTables := []string{"usdt_intents", "usdt_amount_slots", "usdt_events", "usdt_claims", "usdt_cursors", "usdt_idempotency_binds"}
	for _, table := range wantTables {
		var reg *string
		require.NoError(t, db.QueryRowContext(ctx, `SELECT to_regclass($1)::text`, table).Scan(&reg), "table %s", table)
		require.NotNil(t, reg, "table %s missing", table)
	}
	var idxCount int
	require.NoError(t, db.QueryRowContext(ctx, `
		SELECT count(*) FROM pg_indexes
		WHERE schemaname = current_schema()
		  AND tablename LIKE 'usdt_%'`).Scan(&idxCount))
	require.GreaterOrEqual(t, idxCount, 20, "expected unique and lookup indexes on usdt_* tables")
	var pks int
	require.NoError(t, db.QueryRowContext(ctx, `
		SELECT count(*) FROM pg_constraint c
		JOIN pg_class t ON t.oid = c.conrelid
		JOIN pg_namespace n ON n.oid = t.relnamespace
		WHERE n.nspname = current_schema() AND c.contype = 'p' AND t.relname LIKE 'usdt_%'`).Scan(&pks))
	require.GreaterOrEqual(t, pks, 5, "each usdt_* table must carry a primary key")

	// usdt_intents: one order can only carry one intent
	userID := gc320SeedUser(t, db, ctx)
	var orderID int64
	require.NoError(t, db.QueryRowContext(ctx, `INSERT INTO payment_orders
		(user_id, user_email, user_name, user_notes, amount, pay_amount, fee_rate, bonus_amount, recharge_code, order_type, status, payment_type, out_trade_no, payment_trade_no, client_ip, src_host, src_url, expires_at, created_at, updated_at, provider_snapshot)
		VALUES ($1, 'gc320@example.test', 'gc320', '', 70, 70, 0, 0, 'PAY-R01-1', 'balance', 'PENDING', 'native_usdt', 'r01-order-1', '', '127.0.0.1', 'localhost', '/', NOW(), NOW(), NOW(), '{}'::jsonb) RETURNING id`, userID).Scan(&orderID))

	insertIntent := func(order int64, outTradeNo, status string) error {
		_, err := db.ExecContext(ctx, `INSERT INTO usdt_intents
			(order_id, user_id, out_trade_no, status, network_key, chain_identity, chain_family, asset_symbol, asset_contract, asset_decimals,
			 receive_address, receive_address_canonical, currency, base_amount, payable_amount, payable_raw_units, quote_source, quote_trade_type, quote_cny_per_usdt, quote_fetched_at, quote_expires_at,
			 credit_base_amount, credit_multiplier, expected_credit, required_confirmations, grace_minutes, payment_deadline, config_version, snapshot_version)
			VALUES ($1, $2, $3, $4, 'binance', 'evm:56', 'evm', 'USDT', '0x55d398326f99059ff775485246999027b3197955', 18,
			 '0x1111111111111111111111111111111111111111', '0x1111111111111111111111111111111111111111', 'CNY',
			 70, 10.0001, 10000100000000000000, 'binance-p2p', 'BUY', 7, NOW(), NOW(), 70, 1, 70, 3, 30, NOW(), 1, 3)`,
			order, userID, outTradeNo, status)
		return err
	}
	require.NoError(t, insertIntent(orderID, "r01-intent-a", "awaiting_payment"))
	err := insertIntent(orderID, "r01-intent-b", "awaiting_payment")
	require.Error(t, err, "second intent for the same order must be rejected")
	require.Contains(t, strings.ToLower(err.Error()), "usdt_intents")

	// usdt_claims: same event cannot be claimed twice, and one intent can only
	// have one active claim.
	var intentID int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT id FROM usdt_intents WHERE order_id=$1`, orderID).Scan(&intentID))
	var evID int64
	require.NoError(t, db.QueryRowContext(ctx, `INSERT INTO usdt_events
		(chain_identity, network_key, tx_hash, event_index, block_number, block_hash, block_timestamp, from_address, to_address, to_address_canonical, asset_contract, asset_decimals, amount_raw_units, finality, source)
		VALUES ('evm:56', 'binance', '0xabc', 0, 100, '0xblock', NOW(), '0xfrom', '0x1111111111111111111111111111111111111111', '0x1111111111111111111111111111111111111111', '0x55d398326f99059ff775485246999027b3197955', 18, 10000100000000000000, 'final', 'scan')
		RETURNING id`).Scan(&evID))
	_, err = db.ExecContext(ctx, `INSERT INTO usdt_claims (event_id, intent_id, order_id, network_key, tx_hash, event_index, payable_raw_units, status)
		VALUES ($1, $2, $3, 'binance', '0xabc', 0, 10000100000000000000, 'active')`, evID, intentID, orderID)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO usdt_claims (event_id, intent_id, order_id, network_key, tx_hash, event_index, payable_raw_units, status)
		VALUES ($1, $2, $3, 'binance', '0xabc', 0, 10000100000000000000, 'active')`, evID, intentID, orderID)
	require.Error(t, err, "same event must not be claimable twice")
	require.Contains(t, strings.ToLower(err.Error()), "usdt_claims")
}
