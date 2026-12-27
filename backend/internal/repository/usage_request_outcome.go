package repository

import "strings"

// These ledger markers describe specific incomplete or failed attempts. Zero
// tokens, zero cost and estimated usage are all valid on successful requests.
const usageLedgerErrorSQL = `(
    ul.billing_mode = 'usage_incomplete'
    OR ul.request_type = 4
    OR ul.request_id LIKE 'unit-attempt:%'
)`

// The usage page follows the client-facing Ops status, including explicitly
// blocked streams. A 2xx that recovered from an upstream error is still a success.
func usageVisibleErrorSQL(alias string) string {
	return strings.ReplaceAll(`(
    (@.status_code >= 400 OR @.error_type IN ('cyber_policy', 'claude_safeguard'))
    AND NOT @.is_count_tokens
    AND @.sla_outcome IS DISTINCT FROM 'recovered_attempt'
)`, "@", alias)
}

// This is a history filter only. Usage accounting and the SLA have their own
// views of the ledger and do not treat all incomplete usage as request failure.
var usageHistorySuccessSQL = `(CASE
    WHEN ` + usageLedgerErrorSQL + ` THEN FALSE
    ELSE ` + usageLedgerHasNoOpsErrorSQL + `
END)`

// The gateway-issued client id identifies one HTTP/SSE request. Native WS
// turns can share the connection id, so only a per-turn exact id can match.
// Historical raw/local request ids may repeat and use a bounded time window.
var usageLedgerHasNoOpsErrorSQL = `(CASE
    WHEN ul.request_id IS NULL OR ul.request_id IN ('', 'client:', 'local:') THEN TRUE
    WHEN ul.request_id LIKE 'client:%' THEN ` + noUsageOpsMatchSQL(
	`e.client_request_id = substr(ul.request_id, 8) AND e.request_type IS DISTINCT FROM 3`) + `
    ELSE ` + noUsageOpsMatchSQL(`e.request_id = CASE WHEN ul.request_id LIKE 'local:%' THEN substr(ul.request_id, 7) ELSE ul.request_id END
        AND e.created_at BETWEEN ul.created_at - INTERVAL '1 hour' AND ul.created_at + INTERVAL '1 hour'`) + `
END)`

// Use one indexed point lookup per request, including for an exact total.
func noUsageOpsMatchSQL(identity string) string {
	return `NOT COALESCE((
    SELECT TRUE FROM ops_error_logs e
    WHERE ` + identity + ` AND e.user_id = ul.user_id AND e.api_key_id = ul.api_key_id
      AND ` + usageVisibleErrorSQL("e") + `
    LIMIT 1
), FALSE)`
}

// Different WebSocket turns can write identical connection IDs to Ops. Keep
// those rows independent. For HTTP/SSE the latest visible event is canonical.
// Do this independently of date/phase/status filters so a discarded event
// cannot reappear on a later page or under a different status filter.
var usageCanonicalErrorSQL = `(CASE
    WHEN e.request_type = 3 OR e.user_id IS NULL OR e.api_key_id IS NULL THEN TRUE
    WHEN NULLIF(e.client_request_id, '') IS NOT NULL THEN ` + noNewerUsageErrorSQL("newer.client_request_id = e.client_request_id") + `
    WHEN NULLIF(e.request_id, '') IS NOT NULL THEN ` + noNewerUsageErrorSQL(`newer.request_id = e.request_id
        AND NULLIF(newer.client_request_id, '') IS NULL
        AND newer.created_at <= e.created_at + INTERVAL '1 hour'`) + `
    ELSE TRUE
END)`

func noNewerUsageErrorSQL(identity string) string {
	return `NOT COALESCE((
    SELECT TRUE FROM ops_error_logs newer
    WHERE ` + identity + ` AND newer.user_id = e.user_id AND newer.api_key_id = e.api_key_id
      AND newer.request_type IS DISTINCT FROM 3
      AND (newer.created_at, newer.id) > (e.created_at, e.id)
      AND ` + usageVisibleErrorSQL("newer") + `
    LIMIT 1
), FALSE)`
}
