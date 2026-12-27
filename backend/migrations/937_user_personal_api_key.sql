-- 用户个人接口密钥（Personal API Key / uak_）——GLORYCODE 0.3.20、计划 PA01。
--
-- 语义：给**本人程序**访问本站「用户面」接口的长期凭证，前缀 uak_（68 = "uak_" + 64 hex），
-- 与网关推理 Key（sk-）和管理员密钥彻底隔离。它不是第二种登录，也不是管理员权限。
--
-- 安全设计：
--   * 库内只存不可逆 SHA-256 摘要（key_hash）与脱敏展示前缀（key_prefix），绝不落明文；
--   * 每位用户最多一把生效中的密钥（user_id 主键），重建即原子覆盖旧哈希，旧值当场失效；
--   * 新增 revoke_epoch：轮换 / 撤销时递增。鉴权热路径比对 epoch，使多实例部署下
--     旧值在**所有实例**立刻失效，而不只依赖删行可见性；
--   * key_hash 唯一索引支撑鉴权热路径 O(1) 查找；
--   * allow_api_key_write 默认 FALSE（最小权限）：未显式开启时该密钥严格只读，
--     即便库里有历史行也不会静默提权；
--   * 外键 ON DELETE CASCADE 在建表瞬间需要对 users 拿 SHARE ROW EXCLUSIVE 锁，
--     故显式限定 SET LOCAL lock_timeout（与本仓既有迁移一致）。
SET LOCAL lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS user_personal_api_keys (
    user_id            BIGINT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    key_prefix         VARCHAR(32) NOT NULL,
    key_hash           CHAR(64) NOT NULL UNIQUE,
    allow_api_key_write BOOLEAN NOT NULL DEFAULT FALSE,
    revoke_epoch       BIGINT NOT NULL DEFAULT 1,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_used_at       TIMESTAMPTZ,
    last_used_ip       VARCHAR(64) NOT NULL DEFAULT ''
);

-- 用于审计/排查「某前缀来自哪个用户」；不含明文、不参与鉴权。
CREATE INDEX IF NOT EXISTS idx_user_personal_api_keys_prefix
    ON user_personal_api_keys(key_prefix);
