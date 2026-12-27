-- 939_native_usdt_scan_state.sql — scan retry window for the in-site native USDT
-- scanner (provider_key=native_usdt).
--
-- Scope: adds the bounded retry/incomplete window columns to usdt_cursors so a
-- scan that hit a transiently unavailable receipt (pending transaction not yet
-- indexed, load-balanced node missing a block) can be re-run over the exact
-- same [from,to] range without advancing the head cursor. Nothing here alters
-- 936 tables' existing columns or the legacy EPUSDT claim tables.
--
-- All statements are idempotent (IF NOT EXISTS) so the migration remains
-- re-runnable in test fixtures and in production re-entry.

SET LOCAL lock_timeout = '5s';

ALTER TABLE usdt_cursors ADD COLUMN IF NOT EXISTS retry_from_block BIGINT NOT NULL DEFAULT 0;
ALTER TABLE usdt_cursors ADD COLUMN IF NOT EXISTS retry_to_block BIGINT NOT NULL DEFAULT 0;
ALTER TABLE usdt_cursors ADD COLUMN IF NOT EXISTS incomplete_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE usdt_cursors ADD COLUMN IF NOT EXISTS incomplete_at TIMESTAMPTZ;
ALTER TABLE usdt_cursors ADD COLUMN IF NOT EXISTS last_scanned_block_hash TEXT NOT NULL DEFAULT '';
