-- Preserve each instruction's coverage independently of the live head cursor.
ALTER TABLE usdt_amount_slots
    ADD COLUMN IF NOT EXISTS scan_from_block BIGINT,
    ADD COLUMN IF NOT EXISTS scan_through_block BIGINT,
    ADD COLUMN IF NOT EXISTS scan_block_hash TEXT,
    ADD COLUMN IF NOT EXISTS scan_through_time TIMESTAMPTZ;

-- A second lease by the same worker must fence the first lease as well.
ALTER TABLE usdt_cursors ADD COLUMN IF NOT EXISTS lease_generation BIGINT NOT NULL DEFAULT 0;

-- Older reservations lowercased case-sensitive mint and contract identifiers.
-- Restoring the frozen asset also preserves the global in-use uniqueness check.
UPDATE usdt_amount_slots s SET asset_contract = i.asset_contract, updated_at = NOW()
FROM usdt_intents i
WHERE s.intent_id = i.id AND s.network_key IN ('tron','solana')
  AND s.asset_contract = lower(i.asset_contract) AND s.asset_contract <> i.asset_contract;

-- Backfill pre-upgrade settlements conservatively. No amount is freed by SQL.
UPDATE usdt_amount_slots s
SET status = 'cooldown', updated_at = NOW(),
    cooldown_until = GREATEST(s.cooldown_until, COALESCE(o.paid_at, NOW()) + i.cooldown_minutes * INTERVAL '1 minute')
FROM usdt_intents i JOIN payment_orders o ON o.id = i.order_id
WHERE s.intent_id = i.id AND s.order_id = o.id AND s.status = 'active'
  AND i.status = 'verified' AND o.status IN ('PAID','RECHARGING','COMPLETED')
  AND EXISTS (SELECT 1 FROM usdt_claims c WHERE c.intent_id = i.id AND c.order_id = o.id AND c.status = 'active');
