-- Upstream monitor data model (GloryCode 0.3.20, lane up-store).
--
-- All tables use the upmon_ prefix. "Unknown" is SQL NULL with no default
-- value: monetary, ratio, balance and cost columns are nullable NUMERIC with
-- no scale so missing data is never coerced to 0.
--
-- Source model reference: bejix/upstream-ops v0.0.12 (revision
-- 89c2e15603ac8db5f67258ab2c1b9985389e0412), read-only, never imported as a
-- whole process or database.

-- ---------------------------------------------------------------------------
-- Channels: one row per monitored upstream site login.
-- Identity: stable_key is unique; same site_url with two different logins are
-- two distinct channels, and a channel id is never re-assigned on re-import.
-- ---------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS upmon_channels (
    id                                BIGSERIAL PRIMARY KEY,
    stable_key                        TEXT NOT NULL UNIQUE,
    source_system                     TEXT NOT NULL DEFAULT 'local' CHECK (source_system IN ('local', 'upstream_ops')),
    source_id                         TEXT,
    name                              TEXT NOT NULL,
    display_name                      TEXT NOT NULL DEFAULT '',
    type                              TEXT NOT NULL CHECK (type IN ('sub2api', 'newapi')),
    site_url                          TEXT NOT NULL,
    username                          TEXT NOT NULL DEFAULT '',
    credential_ref                    TEXT NOT NULL DEFAULT '',
    credential_mode                   TEXT NOT NULL DEFAULT 'password' CHECK (credential_mode IN ('password', 'token')),
    login_extra_params                TEXT NOT NULL DEFAULT '',
    timezone                          TEXT NOT NULL DEFAULT 'Asia/Shanghai',
    currency                          TEXT NOT NULL DEFAULT '',
    sort_order                        INTEGER NOT NULL DEFAULT 1,
    monitor_enabled                   BOOLEAN NOT NULL DEFAULT TRUE,
    refresh_interval_seconds          INTEGER,
    subscription_enabled              BOOLEAN NOT NULL DEFAULT FALSE,
    only_created_key_groups_enabled   BOOLEAN NOT NULL DEFAULT FALSE,
    ignore_announcements              BOOLEAN NOT NULL DEFAULT FALSE,
    balance_threshold                 NUMERIC,
    recharge_multiplier               NUMERIC,
    recharge_multiplier_mode          TEXT NOT NULL DEFAULT 'divide' CHECK (recharge_multiplier_mode IN ('divide', 'multiply')),
    tags                              JSONB NOT NULL DEFAULT '[]'::jsonb,
    notes                             TEXT NOT NULL DEFAULT '',
    last_balance                      NUMERIC,
    last_balance_at                   TIMESTAMPTZ,
    last_today_cost                   NUMERIC,
    last_today_cost_at                TIMESTAMPTZ,
    last_total_cost                   NUMERIC,
    last_error                        TEXT NOT NULL DEFAULT '',
    last_checked_at                   TIMESTAMPTZ,
    last_success_at                   TIMESTAMPTZ,
    revision                          BIGINT NOT NULL DEFAULT 1,
    import_fingerprint                TEXT NOT NULL DEFAULT '',
    imported_at                       TIMESTAMPTZ,
    local_modified_at                 TIMESTAMPTZ,
    created_at                        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at                        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (source_system <> 'upstream_ops' OR source_id IS NOT NULL)
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_upmon_channels_source
    ON upmon_channels (source_system, source_id)
    WHERE source_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_upmon_channels_type ON upmon_channels (type);
CREATE INDEX IF NOT EXISTS idx_upmon_channels_site ON upmon_channels (site_url);

-- ---------------------------------------------------------------------------
-- Protected connection configuration. Only ciphertext produced by the host
-- encryptor is stored; source ciphertext is never copied verbatim and plaintext
-- secrets are never persisted. Login sessions (cookies/tokens) are not stored.
-- ---------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS upmon_credentials (
    id                 BIGSERIAL PRIMARY KEY,
    channel_id         BIGINT NOT NULL REFERENCES upmon_channels(id) ON DELETE CASCADE,
    ref                TEXT NOT NULL UNIQUE,
    credential_mode    TEXT NOT NULL CHECK (credential_mode IN ('password', 'token')),
    cipher_text        TEXT NOT NULL DEFAULT '',
    cipher_format      TEXT NOT NULL DEFAULT 'aes256gcm_b64_v1',
    source_cipher_sha256 TEXT NOT NULL DEFAULT '',
    state              TEXT NOT NULL CHECK (state IN ('wrapped', 'needs_reauth', 'missing')),
    wrapped_at         TIMESTAMPTZ,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (state <> 'wrapped' OR cipher_text <> '')
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_upmon_credentials_channel ON upmon_credentials (channel_id);

-- ---------------------------------------------------------------------------
-- Remote groups. Stable key within a channel:
--   rid:<remote_group_id>  when the upstream exposes a stable group id
--   name:<exact name>      when the remote id is absent (NewAPI groups)
-- Renames with an existing remote id keep the row; a name-keyed group that
-- disappears is flagged by the caller as missing / needs_review, never rebound
-- by name to a different group.
-- ---------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS upmon_groups (
    id                    BIGSERIAL PRIMARY KEY,
    channel_id            BIGINT NOT NULL REFERENCES upmon_channels(id) ON DELETE CASCADE,
    remote_group_id       BIGINT,
    stable_key            TEXT NOT NULL,
    name                  TEXT NOT NULL,
    description           TEXT NOT NULL DEFAULT '',
    pinned                BOOLEAN NOT NULL DEFAULT FALSE,
    pinned_source         TEXT NOT NULL DEFAULT '',
    pinned_updated_at     TIMESTAMPTZ,
    status                TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'missing', 'needs_review')),
    status_reason         TEXT NOT NULL DEFAULT '',
    raw_ratio             NUMERIC,
    raw_completion_ratio  NUMERIC,
    effective_base_ratio  NUMERIC,
    rate_source           TEXT NOT NULL DEFAULT '',
    rate_observed_at      TIMESTAMPTZ,
    first_seen_at         TIMESTAMPTZ,
    last_seen_at          TIMESTAMPTZ,
    revision              BIGINT NOT NULL DEFAULT 1,
    import_fingerprint    TEXT NOT NULL DEFAULT '',
    imported_at           TIMESTAMPTZ,
    local_modified_at     TIMESTAMPTZ,
    created_at            TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at            TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (id, channel_id),
    UNIQUE (channel_id, stable_key),
    CHECK (
        (remote_group_id IS NOT NULL AND stable_key = 'rid:' || remote_group_id::text)
        OR (remote_group_id IS NULL AND stable_key LIKE 'name:%')
    )
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_upmon_groups_channel_remote_id
    ON upmon_groups (channel_id, remote_group_id)
    WHERE remote_group_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_upmon_groups_channel_pinned
    ON upmon_groups (channel_id, pinned)
    WHERE pinned;

-- ---------------------------------------------------------------------------
-- Remote API keys (belong to exactly one channel). masked_ref only holds a
-- non-reversible reference, never the key value.
-- ---------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS upmon_remote_keys (
    id             BIGSERIAL PRIMARY KEY,
    channel_id     BIGINT NOT NULL REFERENCES upmon_channels(id) ON DELETE CASCADE,
    source_key     TEXT NOT NULL,
    remote_key_id  TEXT NOT NULL DEFAULT '',
    name           TEXT NOT NULL,
    masked_ref     TEXT NOT NULL DEFAULT '',
    status         TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'removed')),
    first_seen_at  TIMESTAMPTZ,
    last_seen_at   TIMESTAMPTZ,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (id, channel_id),
    UNIQUE (channel_id, source_key)
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_upmon_remote_keys_channel_remote_id
    ON upmon_remote_keys (channel_id, remote_key_id)
    WHERE remote_key_id <> '';

-- ---------------------------------------------------------------------------
-- Bindings: this site's account -> remote group (and optional remote key).
-- At most one active (ended_at IS NULL) binding per account; history keeps
-- closed intervals. The composite foreign keys make it impossible to bind a
-- group or a remote key that belongs to a different channel.
-- ---------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS upmon_bindings (
    id                     BIGSERIAL PRIMARY KEY,
    account_id             BIGINT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    channel_id             BIGINT NOT NULL REFERENCES upmon_channels(id) ON DELETE CASCADE,
    group_id               BIGINT NOT NULL,
    remote_key_id          BIGINT,
    started_at             TIMESTAMPTZ NOT NULL,
    ended_at               TIMESTAMPTZ,
    revision               BIGINT NOT NULL DEFAULT 1,
    prior_rate_multiplier  NUMERIC,
    prior_rate_source      TEXT NOT NULL DEFAULT '',
    base_rate_source       TEXT NOT NULL DEFAULT '',
    bound_by               TEXT NOT NULL DEFAULT '',
    created_at             TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at             TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    FOREIGN KEY (group_id, channel_id) REFERENCES upmon_groups (id, channel_id) ON DELETE CASCADE,
    FOREIGN KEY (remote_key_id, channel_id) REFERENCES upmon_remote_keys (id, channel_id) ON DELETE SET NULL (remote_key_id),
    CHECK (ended_at IS NULL OR ended_at >= started_at)
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_upmon_bindings_active_account
    ON upmon_bindings (account_id)
    WHERE ended_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_upmon_bindings_account_history
    ON upmon_bindings (account_id, started_at DESC);

CREATE INDEX IF NOT EXISTS idx_upmon_bindings_group_active
    ON upmon_bindings (group_id)
    WHERE ended_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_upmon_bindings_channel_interval
    ON upmon_bindings (channel_id, started_at, ended_at);

CREATE INDEX IF NOT EXISTS idx_upmon_bindings_remote_key
    ON upmon_bindings (remote_key_id)
    WHERE remote_key_id IS NOT NULL;

-- ---------------------------------------------------------------------------
-- Refresh lease and generation per channel. Acquiring the lease bumps the
-- generation atomically; stale generations may not write results.
-- ---------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS upmon_refresh_leases (
    channel_id      BIGINT PRIMARY KEY REFERENCES upmon_channels(id) ON DELETE CASCADE,
    generation      BIGINT NOT NULL DEFAULT 0,
    lease_owner     TEXT NOT NULL DEFAULT '',
    lease_until     TIMESTAMPTZ,
    last_started_at TIMESTAMPTZ,
    last_finished_at TIMESTAMPTZ,
    last_result     TEXT NOT NULL DEFAULT '',
    last_error      TEXT NOT NULL DEFAULT '',
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- ---------------------------------------------------------------------------
-- Samples: successful observations of balance and/or today's cumulative cost.
-- Raw amount, raw unit and normalized value are independent columns; absent
-- parts stay NULL. sample_key is the idempotency key.
-- ---------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS upmon_samples (
    id                       BIGSERIAL PRIMARY KEY,
    channel_id               BIGINT NOT NULL REFERENCES upmon_channels(id) ON DELETE CASCADE,
    sample_key               TEXT NOT NULL UNIQUE,
    kind                     TEXT NOT NULL CHECK (kind IN ('balance', 'cost')),
    sampled_at               TIMESTAMPTZ NOT NULL,
    balance_raw              NUMERIC,
    balance_raw_unit         TEXT NOT NULL DEFAULT '',
    balance_normalized       NUMERIC,
    normalized_currency      TEXT NOT NULL DEFAULT '',
    today_cost_raw           NUMERIC,
    today_cost_raw_unit      TEXT NOT NULL DEFAULT '',
    today_cost_normalized    NUMERIC,
    total_cost_raw           NUMERIC,
    total_cost_normalized    NUMERIC,
    recharge_multiplier      NUMERIC,
    recharge_multiplier_mode TEXT NOT NULL DEFAULT 'divide' CHECK (recharge_multiplier_mode IN ('divide', 'multiply')),
    refresh_generation       BIGINT NOT NULL DEFAULT 0,
    source_table             TEXT NOT NULL DEFAULT '',
    source_row_id            BIGINT,
    created_at               TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_upmon_samples_channel_time
    ON upmon_samples (channel_id, sampled_at DESC);

CREATE INDEX IF NOT EXISTS idx_upmon_samples_channel_kind_time
    ON upmon_samples (channel_id, kind, sampled_at DESC);

-- ---------------------------------------------------------------------------
-- Daily records. Channel-level totals (scope='channel', remote_key_id NULL)
-- and per-remote-key values (scope='remote_key', remote_key_id set) live in
-- separate rows and are never summed together: each has its own uniqueness.
-- "final" is the last valid cumulative value of the day; "latest" is the most
-- recent valid observation; missing days produce no row.
-- ---------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS upmon_daily (
    id                BIGSERIAL PRIMARY KEY,
    channel_id        BIGINT NOT NULL REFERENCES upmon_channels(id) ON DELETE CASCADE,
    scope             TEXT NOT NULL CHECK (scope IN ('channel', 'remote_key')),
    remote_key_id     BIGINT,
    business_day      DATE NOT NULL,
    timezone          TEXT NOT NULL,
    currency          TEXT NOT NULL DEFAULT '',
    latest_value      NUMERIC,
    final_value       NUMERIC,
    cumulative_value  NUMERIC,
    closing_balance   NUMERIC,
    completeness      TEXT NOT NULL DEFAULT 'partial' CHECK (completeness IN ('complete', 'partial', 'missing', 'unknown')),
    null_reason       TEXT NOT NULL DEFAULT '',
    observed_through  TIMESTAMPTZ,
    finalized_at      TIMESTAMPTZ,
    source            TEXT NOT NULL DEFAULT '',
    revision          BIGINT NOT NULL DEFAULT 1,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    FOREIGN KEY (remote_key_id, channel_id) REFERENCES upmon_remote_keys (id, channel_id) ON DELETE CASCADE,
    CHECK ((scope = 'channel' AND remote_key_id IS NULL) OR (scope = 'remote_key' AND remote_key_id IS NOT NULL))
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_upmon_daily_channel_day
    ON upmon_daily (channel_id, business_day, timezone)
    WHERE scope = 'channel';

CREATE UNIQUE INDEX IF NOT EXISTS uq_upmon_daily_remote_key_day
    ON upmon_daily (channel_id, remote_key_id, business_day, timezone)
    WHERE scope = 'remote_key';

CREATE INDEX IF NOT EXISTS idx_upmon_daily_day ON upmon_daily (business_day);
CREATE INDEX IF NOT EXISTS idx_upmon_daily_remote_key_day ON upmon_daily (remote_key_id, business_day);

-- ---------------------------------------------------------------------------
-- Deduplicated events: rate changes, announcements, anomalies.
-- ---------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS upmon_events (
    id              BIGSERIAL PRIMARY KEY,
    channel_id      BIGINT NOT NULL REFERENCES upmon_channels(id) ON DELETE CASCADE,
    dedup_key       TEXT NOT NULL,
    event_type      TEXT NOT NULL,
    source_key      TEXT NOT NULL DEFAULT '',
    group_id        BIGINT REFERENCES upmon_groups(id) ON DELETE SET NULL,
    occurred_at     TIMESTAMPTZ NOT NULL,
    summary         TEXT NOT NULL DEFAULT '',
    payload         JSONB NOT NULL DEFAULT '{}'::jsonb,
    severity        TEXT NOT NULL DEFAULT 'info',
    source          TEXT NOT NULL DEFAULT '',
    source_table    TEXT NOT NULL DEFAULT '',
    source_row_id   BIGINT,
    acknowledged_at TIMESTAMPTZ,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (channel_id, dedup_key)
);

CREATE INDEX IF NOT EXISTS idx_upmon_events_channel_time
    ON upmon_events (channel_id, occurred_at DESC);
CREATE INDEX IF NOT EXISTS idx_upmon_events_type_time
    ON upmon_events (event_type, occurred_at DESC);

-- ---------------------------------------------------------------------------
-- Email rules merged from existing GloryCode notification settings and from
-- upstream-ops email notification channel subscriptions (Telegram/Webhook are
-- not migrated). Source rows are merged, never duplicated.
-- ---------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS upmon_email_rules (
    id                BIGSERIAL PRIMARY KEY,
    name              TEXT NOT NULL,
    recipients        JSONB NOT NULL DEFAULT '[]'::jsonb,
    mode              TEXT NOT NULL DEFAULT 'all' CHECK (mode IN ('all', 'groups')),
    groups            JSONB NOT NULL DEFAULT '[]'::jsonb,
    events            JSONB NOT NULL DEFAULT '[]'::jsonb,
    thresholds        JSONB NOT NULL DEFAULT '{}'::jsonb,
    enabled           BOOLEAN NOT NULL DEFAULT TRUE,
    channel_ids       JSONB NOT NULL DEFAULT '[]'::jsonb,
    merged_existing   BOOLEAN NOT NULL DEFAULT FALSE,
    source            TEXT NOT NULL DEFAULT 'local',
    source_key        TEXT NOT NULL DEFAULT '',
    revision          BIGINT NOT NULL DEFAULT 1,
    import_fingerprint TEXT NOT NULL DEFAULT '',
    imported_at       TIMESTAMPTZ,
    local_modified_at TIMESTAMPTZ,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_upmon_email_rules_source
    ON upmon_email_rules (source, source_key)
    WHERE source_key <> '';

-- ---------------------------------------------------------------------------
-- Mail outbox: pending delivery state only. Template vars are sanitized at
-- enqueue time and never contain credentials, cookies or raw keys.
-- ---------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS upmon_mail_outbox (
    id              BIGSERIAL PRIMARY KEY,
    dedup_key       TEXT NOT NULL UNIQUE,
    event_id        BIGINT REFERENCES upmon_events(id) ON DELETE SET NULL,
    channel_id      BIGINT REFERENCES upmon_channels(id) ON DELETE SET NULL,
    recipient       TEXT NOT NULL,
    mail_type       TEXT NOT NULL,
    template_key    TEXT NOT NULL,
    template_vars   JSONB NOT NULL DEFAULT '{}'::jsonb,
    status          TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'sent', 'dead')),
    attempt_count   INTEGER NOT NULL DEFAULT 0,
    max_attempts    INTEGER NOT NULL DEFAULT 5,
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_attempt_at TIMESTAMPTZ,
    sent_at         TIMESTAMPTZ,
    last_error      TEXT NOT NULL DEFAULT '',
    lease_owner     TEXT NOT NULL DEFAULT '',
    lease_until     TIMESTAMPTZ,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (attempt_count >= 0 AND max_attempts >= 1)
);

CREATE INDEX IF NOT EXISTS idx_upmon_mail_outbox_due
    ON upmon_mail_outbox (next_attempt_at, id)
    WHERE status = 'pending';
CREATE INDEX IF NOT EXISTS idx_upmon_mail_outbox_status
    ON upmon_mail_outbox (status);

-- ---------------------------------------------------------------------------
-- Import batches and per-record ledger. The ledger gives every enumerated
-- source record a final destination (or an explicit unmapped/conflict/skip
-- outcome), and carries the resume watermark for interrupted runs.
-- ---------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS upmon_import_batches (
    id                 BIGSERIAL PRIMARY KEY,
    mode               TEXT NOT NULL CHECK (mode IN ('dry_run', 'apply')),
    source_fingerprint TEXT NOT NULL,
    source_path        TEXT NOT NULL DEFAULT '',
    status             TEXT NOT NULL DEFAULT 'planning' CHECK (status IN ('planning', 'applying', 'completed', 'failed', 'dry_run')),
    checkpoint         JSONB NOT NULL DEFAULT '{}'::jsonb,
    watermark          JSONB NOT NULL DEFAULT '{}'::jsonb,
    report             JSONB NOT NULL DEFAULT '{}'::jsonb,
    error_text         TEXT NOT NULL DEFAULT '',
    previous_batch_id  BIGINT REFERENCES upmon_import_batches(id) ON DELETE SET NULL,
    started_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    finished_at        TIMESTAMPTZ,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_upmon_import_batches_fingerprint
    ON upmon_import_batches (source_fingerprint, status);

CREATE TABLE IF NOT EXISTS upmon_import_map (
    id            BIGSERIAL PRIMARY KEY,
    batch_id      BIGINT NOT NULL REFERENCES upmon_import_batches(id) ON DELETE CASCADE,
    source_table  TEXT NOT NULL,
    source_rowid  BIGINT NOT NULL,
    source_key    TEXT NOT NULL DEFAULT '',
    target_table  TEXT NOT NULL DEFAULT '',
    target_id     TEXT NOT NULL DEFAULT '',
    outcome       TEXT NOT NULL CHECK (outcome IN ('inserted', 'updated', 'unchanged', 'conflict', 'skipped', 'needs_reauth', 'unmapped')),
    note          TEXT NOT NULL DEFAULT '',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (batch_id, source_table, source_rowid)
);

CREATE INDEX IF NOT EXISTS idx_upmon_import_map_batch_table
    ON upmon_import_map (batch_id, source_table);
CREATE INDEX IF NOT EXISTS idx_upmon_import_map_row
    ON upmon_import_map (source_table, source_rowid);