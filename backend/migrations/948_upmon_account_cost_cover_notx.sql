-- Binding costs use the pricing instant, falling back to creation time for older logs.
-- Include both inputs so PostgreSQL can use an index-only scan for the expression.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_usage_logs_upmon_account_cost_cover
    ON usage_logs (account_id, COALESCE(pricing_at, created_at))
    INCLUDE (id, created_at, pricing_at, request_id, api_key_id,
             account_stats_cost, total_cost, account_rate_multiplier);
