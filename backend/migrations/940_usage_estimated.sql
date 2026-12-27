-- Older gateways omit the column. Only locally estimated usage opts in.
ALTER TABLE usage_logs ADD COLUMN IF NOT EXISTS usage_estimated boolean NOT NULL DEFAULT false;
