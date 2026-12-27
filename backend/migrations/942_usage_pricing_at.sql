-- Preserve the request-time attribution of streams finishing after a rebind.
-- Existing rows keep their original created_at attribution without a backfill.
ALTER TABLE usage_logs ADD COLUMN IF NOT EXISTS pricing_at TIMESTAMPTZ;
