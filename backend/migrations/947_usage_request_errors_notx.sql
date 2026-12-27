-- Restrict the usage history error lookup to explicit incomplete or failed attempts.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_usage_logs_request_error_created_at
    ON usage_logs (created_at DESC)
    WHERE billing_mode = 'usage_incomplete' OR request_type = 4 OR request_id LIKE 'unit-attempt:%';
