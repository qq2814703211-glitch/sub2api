package service

// SLA 终态归并（每一条终态最多贡献一次）在 SQL 层的单一来源。
//
// 总览、趋势、错误分布、预聚合与指标收集器都必须把 ops_error_logs 的原始行先归并成
// 「逻辑请求终态」再计数，否则同一条请求的重试行会被重复计入失败分子：
//   - 逻辑请求 = 租户（user_id + api_key_id 均非空）+ 非空请求标识（优先 request_id，
//     否则 client_request_id；按原值比较，不做前缀剥离）；
//   - 同一逻辑请求只保留最新的一行（created_at, id 倒序）作为终态；
//   - 空标识或缺少租户归属的行各自独立，绝不按空字符串合并不同请求，也不跨租户合并；
//   - 该请求已有成功 usage_logs 行时以最终成功为准，错误行不贡献失败分子；
//   - 成功关联只按既有身份来源（usage_logs.request_id 的 `local:` / `client:` 前缀
//     或原值相等），不做无差别剥前缀，避免合并无关请求。
//
// 跨小时/跨日边界：终态判定不以查询窗口或小时桶为界，而是以该行所在 UTC 小时桶 H 的
// 关联带 [H-1h, H+2h) 为界——前看 1 小时（覆盖 10:59:59→11:00:01 这类跨桶重试或成功）、
// 后看 1 小时（覆盖成功在前、失败在后）。逐行判定因此与查询窗口无关：总览合并窗口、
// 趋势分桶、预聚合小时/日桶与首尾碎片读到同一结论，不会因分桶把同一次请求算两次。
// 超过 1 小时跨度且复用同一请求标识的两条记录按两次独立请求计（显式声明边界）。
//
// 上游错误率（排除 429/529）仍按原始行统计，不经这里的归并。

// OpsUsageSuccessSQL applies to usage_logs aliased as ul. The gateway keeps a
// zero-token usage row for a refused request so its upstream cost is auditable.
// A missing terminal usage on a genuine 200 is still a successful request.
// Check only candidate rows and bind the error to the same tenant and request
// in the same UTC correlation window used for terminal errors.
const OpsUsageSuccessSQL = `(CASE WHEN ul.billing_mode = 'usage_incomplete'
    AND ul.input_tokens = 0 AND ul.output_tokens = 0 AND ul.request_id LIKE 'client:_%'
  THEN NOT EXISTS (
    SELECT 1 FROM ops_error_logs refusal
    WHERE refusal.client_request_id = substr(ul.request_id, 8)
      AND refusal.user_id = ul.user_id AND refusal.api_key_id = ul.api_key_id
      AND refusal.error_phase = 'upstream' AND refusal.status_code = 403
      AND (refusal.upstream_status_code IS NULL OR refusal.upstream_status_code = 403)
      AND refusal.is_count_tokens = FALSE
      AND refusal.created_at >= date_trunc('hour', ul.created_at AT TIME ZONE 'UTC') AT TIME ZONE 'UTC' - INTERVAL '1 hour'
      AND refusal.created_at < date_trunc('hour', ul.created_at AT TIME ZONE 'UTC') AT TIME ZONE 'UTC' + INTERVAL '2 hours'
  ) ELSE TRUE END)`

// OpsSLAHourBucketSQL 返回把时间列归到 UTC 整点的 SQL 表达式（timestamptz）。
func OpsSLAHourBucketSQL(tsExpr string) string {
	return "date_trunc('hour', " + tsExpr + " AT TIME ZONE 'UTC') AT TIME ZONE 'UTC'"
}

// OpsSLAErrorTerminalPredicateSQL 返回行别名 alias（ops_error_logs 行）是否为该逻辑
// 请求终态（可计入 SLA / 错误总数 / 业务限制 / 未知）的布尔 SQL 表达式。
// 别名所在表/CTE 必须提供 id、created_at、user_id、api_key_id、request_id、client_request_id。
func OpsSLAErrorTerminalPredicateSQL(alias string) string {
	a := alias
	tenantPresent := "(" + a + ".user_id IS NOT NULL AND " + a + ".api_key_id IS NOT NULL)"
	identityPresent := "(NULLIF(btrim(" + a + ".request_id), '') IS NOT NULL OR NULLIF(btrim(" + a + ".client_request_id), '') IS NOT NULL)"
	hour := OpsSLAHourBucketSQL(a + ".created_at")
	reqPresent := "NULLIF(btrim(" + a + ".request_id), '') IS NOT NULL"
	cridPresent := "NULLIF(btrim(" + a + ".client_request_id), '') IS NOT NULL"
	return `(
  NOT (` + tenantPresent + ` AND ` + identityPresent + `)
  OR (
    NOT EXISTS (
      SELECT 1 FROM ops_error_logs x
      WHERE x.user_id = ` + a + `.user_id
        AND x.api_key_id = ` + a + `.api_key_id
        AND x.is_count_tokens = FALSE
        AND (
          (` + reqPresent + ` AND x.request_id = ` + a + `.request_id)
          OR (NOT ` + reqPresent + ` AND ` + cridPresent + ` AND x.client_request_id = ` + a + `.client_request_id)
        )
        AND x.created_at >= ` + hour + ` - INTERVAL '1 hour'
        AND x.created_at < ` + hour + ` + INTERVAL '2 hours'
        AND (x.created_at > ` + a + `.created_at OR (x.created_at = ` + a + `.created_at AND x.id > ` + a + `.id))
    )
    AND NOT EXISTS (
      SELECT 1 FROM usage_logs ul
      WHERE ul.user_id = ` + a + `.user_id
        AND ` + OpsUsageSuccessSQL + `
        AND ul.api_key_id = ` + a + `.api_key_id
        AND ul.created_at >= ` + hour + ` - INTERVAL '1 hour'
        AND ul.created_at < ` + hour + ` + INTERVAL '2 hours'
        AND (
          (` + reqPresent + `
            AND ul.request_id IN ('local:' || btrim(` + a + `.request_id), btrim(` + a + `.request_id)))
          OR (` + cridPresent + `
            AND ul.request_id IN ('client:' || btrim(` + a + `.client_request_id), btrim(` + a + `.client_request_id)))
        )
    )
  )
)`
}

// OpsSLAErrorTerminalCTEsSQL 返回追加在调用方 CTE `sla_scoped_errors` 之后的
// CTE 片段（以逗号开头），产出：
//   - sla_terminal_errors：逻辑请求终态错误行（原表全部列）；
//   - sla_terminal_ids：终态行 id 集合，供需要「全部行 + 终态标记」同一趟聚合的调用方
//     LEFT JOIN 使用（上游错误率按全部原始行，其余计数只看终态）。
//
// 调用方的 `sla_scoped_errors` 必须提供 ops_error_logs 的 id、created_at、user_id、
// api_key_id、request_id、client_request_id 列（SELECT * 即可）。
func OpsSLAErrorTerminalCTEsSQL() string {
	return `,
sla_terminal_errors AS (
  SELECT e.*
  FROM sla_scoped_errors e
  WHERE ` + OpsSLAErrorTerminalPredicateSQL("e") + `
),
sla_terminal_ids AS (
  SELECT id FROM sla_terminal_errors
)`
}
