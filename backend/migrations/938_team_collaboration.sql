-- 团队协作核心表（GloryCode 0.3.20 / gc320-team 938）
-- 对照参考：kiss-kedaya/sub2api 2.5.33 @ 8847cdeb 的 373_teams_core_tables.sql、374（api_keys.team_id + 认证缓存失效触发器）。
-- 本机差异（不猜、按实际 schema 适配）：
--   1. 本机无 subsites 表、users 无 subsite_id → 不建 teams.subsite_id 与 subsite 不可变触发器，
--      不建 374 里 subsite 维度的分支（参考的 TEAM_SITE_MISMATCH 无对应物）。
--   2. 本机 api_keys 无 key_hash 列（已核对 001+全部 ALTER）→ 认证缓存失效统一由
--      api_keys.key 明文计算 SHA-256 hex 入 auth_cache_invalidation_outbox（复用 184 的
--      enqueue_auth_cache_invalidation(raw_key)）。
--   3. 本机无 billing_balance_settlements / live_team_balance_adjustment_outbox（参考 377/378/380/382）
--      → 本迁移不依赖这两张表；未结算判定留待计费阶段按本机 usage_billing_dedup 语义单独定案。
-- 团队是独立钱包：teams.balance / frozen_balance 独立于 users.balance，不触碰老用户资金。

-- 1) teams：团队主体、独立钱包、预算窗口
CREATE TABLE IF NOT EXISTS teams (
    id BIGSERIAL PRIMARY KEY,
    name VARCHAR(100) NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    owner_user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    status VARCHAR(20) NOT NULL DEFAULT 'active'
        CHECK (status IN ('active', 'disabled')),
    balance NUMERIC(20,8) NOT NULL DEFAULT 0,
    frozen_balance NUMERIC(20,8) NOT NULL DEFAULT 0
        CHECK (frozen_balance >= 0),
    max_members INTEGER NOT NULL DEFAULT 20
        CHECK (max_members >= 1 AND max_members <= 10000),
    max_api_keys INTEGER NOT NULL DEFAULT 50
        CHECK (max_api_keys >= 1 AND max_api_keys <= 10000),
    allow_member_key_creation BOOLEAN NOT NULL DEFAULT TRUE,
    daily_limit_usd NUMERIC(20,8) NULL
        CHECK (daily_limit_usd IS NULL OR daily_limit_usd >= 0),
    daily_usage_usd NUMERIC(20,8) NOT NULL DEFAULT 0
        CHECK (daily_usage_usd >= 0),
    daily_window_start TIMESTAMPTZ NULL,
    monthly_limit_usd NUMERIC(20,8) NULL
        CHECK (monthly_limit_usd IS NULL OR monthly_limit_usd >= 0),
    monthly_usage_usd NUMERIC(20,8) NOT NULL DEFAULT 0
        CHECK (monthly_usage_usd >= 0),
    monthly_window_start TIMESTAMPTZ NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    deleted_at TIMESTAMPTZ NULL
);

CREATE INDEX IF NOT EXISTS idx_teams_owner_user_id
    ON teams (owner_user_id)
    WHERE deleted_at IS NULL;

-- 2) team_members：角色 owner/admin/member、状态、个人配额
CREATE TABLE IF NOT EXISTS team_members (
    id BIGSERIAL PRIMARY KEY,
    team_id BIGINT NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
    user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    role VARCHAR(20) NOT NULL DEFAULT 'member'
        CHECK (role IN ('owner', 'admin', 'member')),
    status VARCHAR(20) NOT NULL DEFAULT 'active'
        CHECK (status IN ('active', 'suspended', 'removed')),
    quota_limit NUMERIC(20,8) NOT NULL DEFAULT 0
        CHECK (quota_limit >= 0),
    quota_used NUMERIC(20,8) NOT NULL DEFAULT 0
        CHECK (quota_used >= 0),
    invited_by BIGINT NULL REFERENCES users(id) ON DELETE SET NULL,
    joined_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    deleted_at TIMESTAMPTZ NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_team_members_active_pair
    ON team_members (team_id, user_id)
    WHERE deleted_at IS NULL;

CREATE UNIQUE INDEX IF NOT EXISTS uq_team_members_owner
    ON team_members (team_id)
    WHERE role = 'owner' AND status = 'active' AND deleted_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_team_members_user_status
    ON team_members (user_id, status)
    WHERE deleted_at IS NULL;

-- 3) team_invitations：直邀/链接邀请，令牌仅存 SHA-256 哈希与前缀
CREATE TABLE IF NOT EXISTS team_invitations (
    id BIGSERIAL PRIMARY KEY,
    team_id BIGINT NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
    inviter_user_id BIGINT NULL REFERENCES users(id) ON DELETE SET NULL,
    invitee_user_id BIGINT NULL REFERENCES users(id) ON DELETE CASCADE,
    invitee_email VARCHAR(255) NOT NULL DEFAULT '',
    invite_type VARCHAR(16) NOT NULL
        CHECK (invite_type IN ('direct', 'link')),
    role VARCHAR(20) NOT NULL DEFAULT 'member'
        CHECK (role IN ('admin', 'member')),
    token_hash CHAR(64) NOT NULL UNIQUE,
    token_prefix VARCHAR(16) NOT NULL,
    max_uses INTEGER NOT NULL DEFAULT 1
        CHECK (max_uses >= 1),
    used_count INTEGER NOT NULL DEFAULT 0
        CHECK (used_count >= 0),
    status VARCHAR(20) NOT NULL DEFAULT 'pending'
        CHECK (status IN ('pending', 'accepted', 'declined', 'revoked', 'expired')),
    expires_at TIMESTAMPTZ NOT NULL,
    accepted_by BIGINT NULL REFERENCES users(id) ON DELETE SET NULL,
    accepted_at TIMESTAMPTZ NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_team_invitations_team_status
    ON team_invitations (team_id, status, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_team_invitations_invitee_user
    ON team_invitations (invitee_user_id, status)
    WHERE invitee_user_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_team_invitations_invitee_email
    ON team_invitations (LOWER(invitee_email), status)
    WHERE invitee_email <> '';

-- 4) team_wallet_ledger：幂等团队钱包划转账本
CREATE TABLE IF NOT EXISTS team_wallet_ledger (
    id BIGSERIAL PRIMARY KEY,
    team_id BIGINT NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
    actor_user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    action VARCHAR(32) NOT NULL
        CHECK (action IN ('deposit', 'withdraw', 'admin_adjust')),
    amount NUMERIC(20,8) NOT NULL,
    team_balance_after NUMERIC(20,8) NOT NULL,
    user_balance_after NUMERIC(20,8) NULL,
    ref_id VARCHAR(128) NOT NULL,
    note TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_team_wallet_ledger_ref UNIQUE (team_id, ref_id)
);

CREATE INDEX IF NOT EXISTS idx_team_wallet_ledger_team_created
    ON team_wallet_ledger (team_id, created_at DESC, id DESC);

-- 5) team_usage_daily：按成员日维度用量汇总（原生 PG，不依赖 billing_balance_settlements）
CREATE TABLE IF NOT EXISTS team_usage_daily (
    team_id BIGINT NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
    user_id BIGINT NOT NULL,
    bucket_date DATE NOT NULL,
    requests BIGINT NOT NULL DEFAULT 0,
    input_tokens BIGINT NOT NULL DEFAULT 0,
    output_tokens BIGINT NOT NULL DEFAULT 0,
    cache_tokens BIGINT NOT NULL DEFAULT 0,
    total_cost NUMERIC(20,8) NOT NULL DEFAULT 0,
    actual_cost NUMERIC(20,8) NOT NULL DEFAULT 0,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (team_id, user_id, bucket_date)
);

-- 6) api_keys.team_id：团队 API Key 归属（NULL = 个人 Key，行为完全不变）
ALTER TABLE api_keys ADD COLUMN IF NOT EXISTS team_id BIGINT NULL REFERENCES teams(id) ON DELETE SET NULL;

CREATE INDEX IF NOT EXISTS idx_api_keys_team_id
    ON api_keys (team_id)
    WHERE team_id IS NOT NULL;

-- 7) 认证缓存失效：team 维度（去 subsite 维度）
--    本机 api_keys 无 key_hash，统一从 api_keys.key 现算 SHA-256 hex。
CREATE OR REPLACE FUNCTION enqueue_team_auth_cache_invalidation(raw_team_id BIGINT)
RETURNS VOID
LANGUAGE plpgsql
AS $$
DECLARE
    rec RECORD;
BEGIN
    IF raw_team_id IS NULL THEN
        RETURN;
    END IF;
    FOR rec IN
        SELECT key FROM api_keys
         WHERE team_id = raw_team_id
           AND key IS NOT NULL AND key <> ''
    LOOP
        PERFORM enqueue_auth_cache_invalidation(rec.key);
    END LOOP;
END;
$$;

CREATE OR REPLACE FUNCTION enqueue_team_member_auth_cache_invalidation(raw_team_id BIGINT, raw_user_id BIGINT)
RETURNS VOID
LANGUAGE plpgsql
AS $$
DECLARE
    rec RECORD;
BEGIN
    IF raw_team_id IS NULL OR raw_user_id IS NULL THEN
        RETURN;
    END IF;
    FOR rec IN
        SELECT key FROM api_keys
         WHERE team_id = raw_team_id
           AND user_id = raw_user_id
           AND key IS NOT NULL AND key <> ''
    LOOP
        PERFORM enqueue_auth_cache_invalidation(rec.key);
    END LOOP;
END;
$$;

CREATE OR REPLACE FUNCTION trg_fn_teams_auth_cache_invalidation()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        PERFORM enqueue_team_auth_cache_invalidation(OLD.id);
        RETURN OLD;
    END IF;
    IF OLD.status IS DISTINCT FROM NEW.status
       OR OLD.deleted_at IS DISTINCT FROM NEW.deleted_at
       OR OLD.daily_limit_usd IS DISTINCT FROM NEW.daily_limit_usd
       OR OLD.monthly_limit_usd IS DISTINCT FROM NEW.monthly_limit_usd THEN
        PERFORM enqueue_team_auth_cache_invalidation(NEW.id);
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_teams_auth_cache_invalidation ON teams;
CREATE TRIGGER trg_teams_auth_cache_invalidation
AFTER UPDATE OR DELETE ON teams
FOR EACH ROW EXECUTE FUNCTION trg_fn_teams_auth_cache_invalidation();

CREATE OR REPLACE FUNCTION trg_fn_team_members_auth_cache_invalidation()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        PERFORM enqueue_team_member_auth_cache_invalidation(OLD.team_id, OLD.user_id);
        RETURN OLD;
    END IF;
    IF OLD.status IS DISTINCT FROM NEW.status
       OR OLD.role IS DISTINCT FROM NEW.role
       OR OLD.quota_limit IS DISTINCT FROM NEW.quota_limit
       OR OLD.deleted_at IS DISTINCT FROM NEW.deleted_at THEN
        PERFORM enqueue_team_member_auth_cache_invalidation(NEW.team_id, NEW.user_id);
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_team_members_auth_cache_invalidation ON team_members;
CREATE TRIGGER trg_team_members_auth_cache_invalidation
AFTER UPDATE OR DELETE ON team_members
FOR EACH ROW EXECUTE FUNCTION trg_fn_team_members_auth_cache_invalidation();