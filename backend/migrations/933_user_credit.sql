ALTER TABLE users ADD COLUMN IF NOT EXISTS credit_enabled BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE users ADD COLUMN IF NOT EXISTS credit_limit NUMERIC(20, 8) NOT NULL DEFAULT 0;
ALTER TABLE users DROP CONSTRAINT IF EXISTS users_credit_limit_check;
ALTER TABLE users ADD CONSTRAINT users_credit_limit_check CHECK (credit_limit >= 0);

-- Existing V3 channel monitor probe accounts become unlimited-credit accounts.
-- The role stays unchanged here so the old 0.3.15 container (which still
-- requires role='admin' for the probe binding) keeps working during rollout.
UPDATE users SET credit_enabled = TRUE, credit_limit = 0 WHERE signup_source = 'channel_monitor_v3';
