-- Preserve the conversion observed alongside a login-based daily debit.
-- Older and independently probed rows have no such receipt.
ALTER TABLE upmon_daily
    ADD COLUMN IF NOT EXISTS debit_basis JSONB,
    ADD COLUMN IF NOT EXISTS debit_checked_at TIMESTAMPTZ;
