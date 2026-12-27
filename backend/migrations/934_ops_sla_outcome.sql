-- 934 · SLA 结构化终因与聚合口径版本
--
-- 背景：旧 SLA 用 `status_code >= 400 AND NOT is_business_limited` 计失败分子，
-- 而 is_business_limited 只是展示用的业务标签。上游账号 403 失效、内容策略 403、
-- 用户余额 403 在同一个 HTTP 码下会被同一套启发式摇摆，导致既把真实上游故障
-- 排除在外，也把与业务限制无关的客户端拒绝算成服务失败。
--
-- 本迁移只加列，不改写历史行：
--   * ops_error_logs.sla_outcome          结构化终因（可空；旧行为 NULL）
--   * ops_error_logs.sla_counted          该终因是否计入失败分子的落库快照（可空）
--   * ops_error_logs.sla_outcome_version  登记该行终因时的口径版本（可空）
--   * ops_metrics_hourly/daily.sla_outcome_version  桶的构建口径版本
--   * ops_metrics_hourly/daily.sla_unknown_count    该桶归属不足的行数（单列量化）
--   * ops_metrics_hourly/daily.sla_attempt_failure_count
--       该桶「尝试级」非业务失败原始行数（status_code>=400 AND NOT is_business_limited）。
--       只用于上游错误率（排除 429/529）的分母，沿用基线 66879ea 的独立口径，
--       不参与 SLA 的逻辑请求终态分子/分母。
--
-- 旧行（sla_outcome IS NULL）继续由旧二进制写入，读取侧按可证明的 owner/业务标志
-- 兼容，不把历史数据全量认定为真实失败，也不伪造纠正后的历史数值。
--
-- 幂等，可重复执行。

SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '10min';

ALTER TABLE ops_error_logs
    ADD COLUMN IF NOT EXISTS sla_outcome VARCHAR(32),
    ADD COLUMN IF NOT EXISTS sla_counted BOOLEAN,
    ADD COLUMN IF NOT EXISTS sla_outcome_version SMALLINT;

COMMENT ON COLUMN ops_error_logs.sla_outcome IS
    'Structured SLA terminal outcome (gateway_error/upstream_failure/client_insufficient_balance/...). NULL = row written before the outcome column existed.';
COMMENT ON COLUMN ops_error_logs.sla_counted IS
    'Snapshot of whether sla_outcome counts into the SLA failure numerator. NULL = legacy row; readers fall back to owner/business-limit evidence.';
COMMENT ON COLUMN ops_error_logs.sla_outcome_version IS
    'Version of the SLA outcome rules used when this row was classified.';

-- 终因分布与未知量化的定点检索。部分索引只覆盖已登记终因的行（新行），
-- 旧行（NULL）不进索引。
CREATE INDEX IF NOT EXISTS idx_ops_error_logs_sla_outcome
    ON ops_error_logs (created_at DESC, sla_outcome)
    WHERE sla_outcome IS NOT NULL;

-- 失败分子谓词会同时读 status_code/sla_counted/error_owner；已存在的
-- idx_ops_error_logs_created_at 覆盖时间范围，这里补一个只含需判定行的部分索引。
CREATE INDEX IF NOT EXISTS idx_ops_error_logs_sla_counted
    ON ops_error_logs (created_at DESC)
    WHERE sla_counted IS TRUE;

ALTER TABLE ops_metrics_hourly
    ADD COLUMN IF NOT EXISTS sla_outcome_version SMALLINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS sla_unknown_count BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS sla_attempt_failure_count BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS sla_build_token BIGINT NOT NULL DEFAULT 0;

ALTER TABLE ops_metrics_daily
    ADD COLUMN IF NOT EXISTS sla_outcome_version SMALLINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS sla_unknown_count BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS sla_attempt_failure_count BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS sla_build_token BIGINT NOT NULL DEFAULT 0;

CREATE SEQUENCE IF NOT EXISTS ops_sla_bucket_build_seq;

COMMENT ON COLUMN ops_metrics_hourly.sla_outcome_version IS
    'SLA outcome rules version used to build this bucket. 0 = built before versioning (legacy口径, must not be recomputed silently).';
COMMENT ON COLUMN ops_metrics_hourly.sla_unknown_count IS
    'Errors in this bucket whose SLA outcome could not be attributed (evidence insufficient). Quantified separately from real failures.';
COMMENT ON COLUMN ops_metrics_daily.sla_outcome_version IS
    'SLA outcome rules version used to build this bucket. 0 = built before versioning.';
COMMENT ON COLUMN ops_metrics_daily.sla_unknown_count IS
    'Errors in this bucket whose SLA outcome could not be attributed.';

COMMENT ON COLUMN ops_metrics_hourly.sla_build_token IS
    'Monotonic build token advanced only by version-aware writers (nextval ops_sla_bucket_build_seq). Used by the guard trigger to detect version-unaware overwrites.';
COMMENT ON COLUMN ops_metrics_daily.sla_build_token IS
    'Monotonic build token advanced only by version-aware writers.';

-- 防旧节点混写（H04）：基线版本（66879ea1）的 UpsertHourlyMetrics/UpsertDailyMetrics
-- 在 ON CONFLICT ... DO UPDATE 里不写 sla_outcome_version / sla_unknown_count /
-- sla_build_token。若不拦截，旧二进制覆盖同键桶后，新口径数字被替换成旧口径值，而
-- 桶上的版本号仍保留为新版（DEFAULT 0 只能挡旧 INSERT，挡不住旧 UPDATE）。
--
-- 这里用「构建令牌」做确定性识别：只有会写版本列的新写入者才会推进
-- sla_build_token（nextval 严格递增）。UPDATE 语句若没有推进令牌，说明它不是
-- 版本感知的写入者，把桶的 sla_outcome_version 归 0（历史口径）：读取侧随后按
-- 「明细可证才重建、否则保留并标 legacy」处理，绝不沿用旧值却声称当前版本。
CREATE OR REPLACE FUNCTION ops_sla_bucket_version_guard() RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF NEW.sla_build_token IS NOT DISTINCT FROM OLD.sla_build_token THEN
        NEW.sla_outcome_version := 0;
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS ops_metrics_hourly_sla_version_guard ON ops_metrics_hourly;
CREATE TRIGGER ops_metrics_hourly_sla_version_guard
BEFORE UPDATE ON ops_metrics_hourly
FOR EACH ROW EXECUTE FUNCTION ops_sla_bucket_version_guard();

DROP TRIGGER IF EXISTS ops_metrics_daily_sla_version_guard ON ops_metrics_daily;
CREATE TRIGGER ops_metrics_daily_sla_version_guard
BEFORE UPDATE ON ops_metrics_daily
FOR EACH ROW EXECUTE FUNCTION ops_sla_bucket_version_guard();
