-- Migration: 928_usage_key_model_daily_rollups
--
-- Per-API-key per-model per-local-day usage rollup.
--
-- Why: the /v1/usage response includes the per-model breakdown for the last 30
-- days (GetAPIKeyModelStats -> GetModelStatsWithFilters, grouped by
-- COALESCE(NULLIF(TRIM(requested_model), ''), model)). On production that query
-- reads and re-aggregates every row the key wrote in the window: measured
-- 25,469 ms over 5,166,514 rows for a 9.2M-row key, and it runs after the
-- lifetime aggregate in the same request, so it is the second half of the same
-- 10 s overrun.
--
-- usage_key_daily cannot serve it: that table has no model dimension, so a
-- per-model breakdown cannot be reconstructed from it. This table adds exactly
-- that dimension and keeps the same semantics as usage_key_daily:
--
--   1. The day bucket is the local calendar day of the configured server
--      timezone, written explicitly as AT TIME ZONE '<name>' so the bucket
--      cannot drift if the session GUC changes.
--   2. Whole-day recompute, not accumulation. Late-arriving rows (retries,
--      backfills) would be double counted by requests = requests + EXCLUDED,
--      so the upsert overwrites.
--   3. Only closed days are published (day < closed_before). Today, and any day
--      whose bucket had to be invalidated, is served from usage_logs by the read
--      path.
--
-- The model column stores the *requested* model dimension, matching
-- usagestats.ModelSourceRequested (the default used by GetAPIKeyModelStats).
-- The expression is materialised at write time because the read path must group
-- by it; storing the raw requested_model would not let the read path reproduce
-- COALESCE(NULLIF(TRIM(...), ''), model) without re-reading every row.
--
-- account_cost is stored because ModelStat carries it and it cannot be derived
-- from the other columns:
--   SUM(COALESCE(account_stats_cost, total_cost) * COALESCE(account_rate_multiplier, 1))
--
-- account_cost is deliberately declared as bare NUMERIC, not NUMERIC(20,10).
-- The per-row product of account_stats_cost NUMERIC(20,10) and
-- account_rate_multiplier DECIMAL(10,4) has scale 14; storing it in a scale-10
-- column rounds it at write time and the error survives the SUM. Measured with
-- account_stats_cost = 0.1234567891 and multiplier 0.3333:
--   exact product            0.04114814780703
--   NUMERIC(20,10) column    0.04114814780000
-- The rollup must reproduce the raw aggregation to the last digit, so this
-- column keeps the full product. SUM() over NUMERIC is exact (arbitrary
-- precision), so the aggregate is exact too.
--
-- total_tokens is stored for a subtler reason: the raw query sums the row-level
-- expression
--   SUM(input_tokens + output_tokens + cache_creation_tokens + cache_read_tokens)
-- Rebuilding it on the read path from four separately-summed columns happens to
-- be equal today, but only because all four token columns are NOT NULL DEFAULT
-- 0 (verified via pg_attribute.attnotnull). The two forms diverge the moment one
-- of them becomes nullable: SUM(row expr) would drop the whole row, while the
-- four-column sum would keep the other three. Storing the row-level sum keeps
-- the read path correct across that change instead of silently drifting.
--
-- This is derived data. usage_logs stays the single source of truth and the
-- table can be dropped and rebuilt from it at any time.
CREATE TABLE IF NOT EXISTS usage_key_model_daily (
    api_key_id              BIGINT         NOT NULL,
    day                     DATE           NOT NULL,
    model                   TEXT           NOT NULL,
    requests                BIGINT         NOT NULL DEFAULT 0,
    input_tokens            BIGINT         NOT NULL DEFAULT 0,
    output_tokens           BIGINT         NOT NULL DEFAULT 0,
    cache_creation_tokens   BIGINT         NOT NULL DEFAULT 0,
    cache_read_tokens       BIGINT         NOT NULL DEFAULT 0,
    total_tokens            BIGINT         NOT NULL DEFAULT 0,
    total_cost              NUMERIC(20,10) NOT NULL DEFAULT 0,
    actual_cost             NUMERIC(20,10) NOT NULL DEFAULT 0,
    account_cost            NUMERIC        NOT NULL DEFAULT 0,
    computed_at             TIMESTAMPTZ    NOT NULL DEFAULT now(),
    PRIMARY KEY (api_key_id, day, model)
);

-- Idempotent re-typing for any database that already ran an earlier draft of
-- this migration with account_cost NUMERIC(20,10). ALTER COLUMN TYPE to the same
-- type is a no-op, so this is safe on a fresh database and cheap on a large one
-- only when the type actually has to change (the table is empty at that point).
ALTER TABLE usage_key_model_daily
    ALTER COLUMN account_cost TYPE NUMERIC;

-- Serves "one key, day range" (the /v1/usage shape): the PK prefix already
-- covers api_key_id, so this index only has to make the day range cheap.
CREATE INDEX IF NOT EXISTS idx_usage_key_model_daily_key_day
    ON usage_key_model_daily (api_key_id, day);

-- Watermark, mirroring usage_key_daily_state. closed_before is the first local
-- day whose rollup is NOT final: every day in [retained date, closed_before) is
-- complete. backfilled_from records the first local day actually published, so
-- the read path can prove the table covers the key's whole window instead of
-- guessing from closed_before alone. retained_from is advanced by the usage_logs
-- retention cleanup: rows older than it are gone from usage_logs, so day buckets
-- before it must not be read either, or the rollup would report history that the
-- original query can no longer see.
CREATE TABLE IF NOT EXISTS usage_key_model_daily_state (
    id              SMALLINT    NOT NULL PRIMARY KEY,
    closed_before   DATE        NOT NULL DEFAULT '1970-01-01',
    backfilled_from DATE        NOT NULL DEFAULT '9999-12-31',
    retained_from   TIMESTAMPTZ NOT NULL DEFAULT TIMESTAMPTZ '1970-01-01 00:00:00+00',
    timezone_name   TEXT        NOT NULL DEFAULT 'Asia/Shanghai',
    enabled         BOOLEAN     NOT NULL DEFAULT TRUE,
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT usage_key_model_daily_state_id_check CHECK (id = 1)
);

INSERT INTO usage_key_model_daily_state (id) VALUES (1) ON CONFLICT (id) DO NOTHING;

COMMENT ON TABLE usage_key_model_daily IS
    'Derived per-key per-model per-local-day usage rollup; rebuildable from usage_logs at any time.';
COMMENT ON COLUMN usage_key_model_daily.model IS
    'Requested-model dimension: COALESCE(NULLIF(TRIM(requested_model), ''''), model). Matches usagestats.ModelSourceRequested.';
COMMENT ON COLUMN usage_key_model_daily_state.closed_before IS
    'Exclusive upper bound of published local days: every day in [retained_from date, closed_before) is final.';
COMMENT ON COLUMN usage_key_model_daily_state.retained_from IS
    'usage_logs before this instant are deleted by retention cleanup; day buckets before it are not readable.';
