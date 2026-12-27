-- 936_native_usdt.sql — in-site native USDT payment tables (provider_key=native_usdt).
--
-- Scope of this migration: immutable order instructions, globally unique payable
-- slots, canonical chain events, evidence claims and scan cursors. Nothing here
-- alters existing payment_orders rows or the legacy EPUSDT claim tables; old
-- orders keep reading their own snapshots.
--
-- Amounts are stored twice: exact decimal for presentation and the integer
-- minimal-unit (raw) value used for matching. raw units use NUMERIC(78,0)
-- because 18-decimal chains exceed int64 for ordinary amounts
-- (10.0001 USDT at 18 decimals = 10000100000000000000).
--
-- All statements are idempotent (IF NOT EXISTS) so the migration remains
-- re-runnable in test fixtures.

SET LOCAL lock_timeout = '5s';

-- One immutable instruction per native_usdt order. Written in the same
-- transaction as the payment_orders row and the slot reservation.
CREATE TABLE IF NOT EXISTS usdt_intents (
    id BIGSERIAL PRIMARY KEY,
    order_id BIGINT NOT NULL UNIQUE REFERENCES payment_orders(id),
    user_id BIGINT NOT NULL,
    out_trade_no VARCHAR(64) NOT NULL UNIQUE,
    status TEXT NOT NULL DEFAULT 'awaiting_payment'
        CHECK (status IN ('awaiting_payment', 'awaiting_confirmation', 'verified', 'needs_review')),

    -- Chain identity (frozen from the network registry at creation time).
    network_key TEXT NOT NULL,
    chain_identity TEXT NOT NULL,
    chain_family TEXT NOT NULL,
    chain_id TEXT NOT NULL DEFAULT '',
    cluster TEXT NOT NULL DEFAULT '',

    -- Asset identity (frozen; never re-read from settings for an existing order).
    asset_symbol TEXT NOT NULL DEFAULT 'USDT',
    asset_contract TEXT NOT NULL,
    asset_decimals INTEGER NOT NULL CHECK (asset_decimals >= 0 AND asset_decimals <= 18),

    -- Receive address (raw display form + canonical uniqueness form).
    receive_address TEXT NOT NULL,
    receive_address_canonical TEXT NOT NULL,

    -- Fiat pricing and the exact on-chain quantity to pay.
    currency VARCHAR(3) NOT NULL,
    base_amount NUMERIC(38,18) NOT NULL CHECK (base_amount > 0),
    payable_amount NUMERIC(38,18) NOT NULL CHECK (payable_amount > 0),
    payable_raw_units NUMERIC(78,0) NOT NULL CHECK (payable_raw_units > 0),

    -- Frozen quote (direction preserved for audit).
    quote_source TEXT NOT NULL,
    quote_trade_type TEXT NOT NULL,
    quote_cny_per_usdt NUMERIC(38,18) NOT NULL CHECK (quote_cny_per_usdt > 0),
    quote_fetched_at TIMESTAMPTZ NOT NULL,
    quote_expires_at TIMESTAMPTZ NOT NULL,

    -- Balance credit plan, independent of the payable tail.
    credit_base_amount NUMERIC(20,2) NOT NULL,
    credit_multiplier NUMERIC(20,8) NOT NULL,
    expected_credit NUMERIC(20,2) NOT NULL,

    -- Confirmation floor and payment window.
    required_confirmations INTEGER NOT NULL CHECK (required_confirmations > 0),
    grace_minutes INTEGER NOT NULL DEFAULT 0 CHECK (grace_minutes >= 0),
    -- Cooldown frozen at creation time: the slot of a cancelled/expired order
    -- keeps its old amount locked for this many minutes, independent of the
    -- grace window (which only extends the payment deadline).
    cooldown_minutes INTEGER NOT NULL DEFAULT 15 CHECK (cooldown_minutes >= 0),
    payment_deadline TIMESTAMPTZ NOT NULL,

    -- Settings version this instruction was frozen against.
    config_version BIGINT NOT NULL DEFAULT 1,
    snapshot_version INTEGER NOT NULL DEFAULT 1,
    idempotency_key TEXT NOT NULL DEFAULT '',

    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Re-runnable upgrade for schemas created before cooldown_minutes existed.
ALTER TABLE usdt_intents ADD COLUMN IF NOT EXISTS cooldown_minutes INTEGER NOT NULL DEFAULT 15 CHECK (cooldown_minutes >= 0);

-- Idempotency bind: one (user, key) pair maps to exactly one out_trade_no.
-- Inserted in the same transaction as the order row.
CREATE TABLE IF NOT EXISTS usdt_idempotency_binds (
    id BIGSERIAL PRIMARY KEY,
    user_id BIGINT NOT NULL,
    idempotency_key TEXT NOT NULL,
    out_trade_no VARCHAR(64) NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_usdt_idempotency_binds_user_key
    ON usdt_idempotency_binds (user_id, idempotency_key);

CREATE INDEX IF NOT EXISTS idx_usdt_intents_user_created
    ON usdt_intents (user_id, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_usdt_intents_network_status
    ON usdt_intents (network_key, status);

CREATE INDEX IF NOT EXISTS idx_usdt_intents_slot_lookup
    ON usdt_intents (chain_identity, asset_contract, receive_address_canonical, payable_raw_units);

-- Payable slot reservation. Uniqueness is global per
-- (chain identity, asset contract, canonical receive address, final raw units);
-- it is NOT bucketed by the base quote, so two base prices that collide on the
-- same payable amount contend on the same constraint.
--
-- Cancelled/expired orders move the slot to 'cooldown' rather than releasing it
-- immediately: late transfers must not match a newer order. Only after
-- cooldown_until passes may the row become 'released' and free the amount.
CREATE TABLE IF NOT EXISTS usdt_amount_slots (
    id BIGSERIAL PRIMARY KEY,
    intent_id BIGINT NOT NULL REFERENCES usdt_intents(id),
    order_id BIGINT NOT NULL REFERENCES payment_orders(id),
    network_key TEXT NOT NULL,
    chain_identity TEXT NOT NULL,
    asset_contract TEXT NOT NULL,
    receive_address_canonical TEXT NOT NULL,
    payable_raw_units NUMERIC(78,0) NOT NULL CHECK (payable_raw_units > 0),
    base_raw_units NUMERIC(78,0) NOT NULL CHECK (base_raw_units > 0),
    slot_offset INTEGER NOT NULL DEFAULT 0 CHECK (slot_offset >= 0),
    slot_step NUMERIC(38,18) NOT NULL CHECK (slot_step > 0),
    status TEXT NOT NULL DEFAULT 'active'
        CHECK (status IN ('active', 'cooldown', 'released')),
    cooldown_until TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_usdt_amount_slots_in_use
    ON usdt_amount_slots (chain_identity, asset_contract, receive_address_canonical, payable_raw_units)
    WHERE status IN ('active', 'cooldown');

CREATE INDEX IF NOT EXISTS idx_usdt_amount_slots_intent
    ON usdt_amount_slots (intent_id);

CREATE INDEX IF NOT EXISTS idx_usdt_amount_slots_status_cooldown
    ON usdt_amount_slots (status, cooldown_until);

-- Canonical chain transfer events. Keyed by (chain identity, normalized tx
-- hash, event index) so one transaction with several transfers yields several
-- independently claimable events, while the same event scanned twice is one row.
CREATE TABLE IF NOT EXISTS usdt_events (
    id BIGSERIAL PRIMARY KEY,
    chain_identity TEXT NOT NULL,
    network_key TEXT NOT NULL,
    tx_hash TEXT NOT NULL,
    event_index INTEGER NOT NULL CHECK (event_index >= 0),
    block_number BIGINT NOT NULL DEFAULT 0,
    block_hash TEXT NOT NULL DEFAULT '',
    block_timestamp TIMESTAMPTZ,
    from_address TEXT NOT NULL DEFAULT '',
    to_address TEXT NOT NULL DEFAULT '',
    to_address_canonical TEXT NOT NULL,
    asset_contract TEXT NOT NULL,
    asset_decimals INTEGER NOT NULL CHECK (asset_decimals >= 0 AND asset_decimals <= 18),
    amount_raw_units NUMERIC(78,0) NOT NULL CHECK (amount_raw_units > 0),
    finality TEXT NOT NULL DEFAULT 'pending'
        CHECK (finality IN ('pending', 'final', 'reorged')),
    confirmations INTEGER NOT NULL DEFAULT 0 CHECK (confirmations >= 0),
    source TEXT NOT NULL DEFAULT 'scan' CHECK (source IN ('scan', 'manual_tx')),
    first_seen_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_seen_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_usdt_events_chain_tx_index
    ON usdt_events (chain_identity, tx_hash, event_index);

CREATE INDEX IF NOT EXISTS idx_usdt_events_match
    ON usdt_events (chain_identity, to_address_canonical, amount_raw_units);

CREATE INDEX IF NOT EXISTS idx_usdt_events_tx_hash
    ON usdt_events (chain_identity, tx_hash);

-- Evidence claim linking one chain event to one order/intent.
-- event_id is unique (an event can never credit twice, across orders), and the
-- partial unique on intent_id keeps at most one active claim per order.
CREATE TABLE IF NOT EXISTS usdt_claims (
    id BIGSERIAL PRIMARY KEY,
    intent_id BIGINT NOT NULL REFERENCES usdt_intents(id),
    order_id BIGINT NOT NULL REFERENCES payment_orders(id),
    event_id BIGINT NOT NULL REFERENCES usdt_events(id),
    network_key TEXT NOT NULL,
    tx_hash TEXT NOT NULL,
    event_index INTEGER NOT NULL CHECK (event_index >= 0),
    payable_raw_units NUMERIC(78,0) NOT NULL CHECK (payable_raw_units > 0),
    status TEXT NOT NULL DEFAULT 'active'
        CHECK (status IN ('active', 'superseded', 'reorg_paused')),
    claimed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_usdt_claims_event
    ON usdt_claims (event_id);

CREATE UNIQUE INDEX IF NOT EXISTS uq_usdt_claims_active_intent
    ON usdt_claims (intent_id)
    WHERE status = 'active';

CREATE INDEX IF NOT EXISTS idx_usdt_claims_order
    ON usdt_claims (order_id);

-- Per-network scan/backfill cursors with single-writer lease.
CREATE TABLE IF NOT EXISTS usdt_cursors (
    id BIGSERIAL PRIMARY KEY,
    network_key TEXT NOT NULL,
    chain_identity TEXT NOT NULL,
    cursor_kind TEXT NOT NULL DEFAULT 'head' CHECK (cursor_kind IN ('head', 'backfill')),
    config_version BIGINT NOT NULL DEFAULT 0,
    last_block_number BIGINT NOT NULL DEFAULT 0,
    last_block_hash TEXT NOT NULL DEFAULT '',
    last_scanned_at TIMESTAMPTZ,
    lease_owner TEXT NOT NULL DEFAULT '',
    lease_until TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_usdt_cursors_chain_kind
    ON usdt_cursors (chain_identity, cursor_kind);