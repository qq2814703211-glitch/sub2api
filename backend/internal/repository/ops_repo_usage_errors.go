package repository

import (
	"context"
	"database/sql"
	"fmt"
	"math"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// A negative id keeps ledger entries addressable without colliding with Ops ids.
// Ledger-only entries have no HTTP status, upstream body or resolution.
const usageLedgerErrorSelect = `
SELECT -ul.id AS id, ul.created_at, ul.user_id, ul.api_key_id, ul.account_id, ul.group_id,
  CASE WHEN ul.billing_mode = 'usage_incomplete' THEN 'internal'
       WHEN ul.request_type = 4 THEN 'request' ELSE 'internal' END AS error_phase,
  CASE WHEN ul.billing_mode = 'usage_incomplete' THEN 'usage_incomplete'
       WHEN ul.request_type = 4 THEN 'cyber_policy' ELSE 'request_failed' END AS error_type,
  'platform' AS error_owner, 'gateway' AS error_source, 'P2' AS severity,
  0 AS status_code, NULL::integer AS upstream_status_code,
  ` + usageLogEffectivePlatformExpr + ` AS platform,
  ul.model, ul.requested_model, ul.upstream_model,
  FALSE AS resolved, NULL::timestamptz AS resolved_at, NULL::bigint AS resolved_by_user_id,
  CASE WHEN ul.request_id LIKE 'client:_%' THEN substr(ul.request_id, 8) END AS client_request_id,
  ul.request_id, NULL::text AS error_message,
  NULLIF(ul.ip_address, '') AS client_ip,
  ul.inbound_endpoint AS request_path, ul.stream, ul.inbound_endpoint, ul.upstream_endpoint, ul.user_agent,
  CASE WHEN ul.request_type <> 0 THEN ul.request_type
       WHEN ul.openai_ws_mode THEN 3 WHEN ul.stream THEN 2 ELSE 1 END::smallint AS request_type,
  FALSE AS is_business_limited, FALSE AS is_count_tokens, NULL::varchar AS sla_outcome
FROM usage_logs ul
LEFT JOIN groups g ON g.id = ul.group_id
LEFT JOIN accounts a ON a.id = ul.account_id`

var usageLedgerErrorWhere = " WHERE " + usageLedgerErrorSQL + " AND " + usageLedgerHasNoOpsErrorSQL

const usageErrorListColumns = `e.id, e.created_at, e.user_id, e.api_key_id, e.account_id, e.group_id,
  e.error_phase, e.error_type, e.error_owner, e.error_source, e.severity,
  e.status_code, e.upstream_status_code, e.platform, e.model, e.requested_model, e.upstream_model,
  e.resolved, e.resolved_at, e.resolved_by_user_id, e.client_request_id, e.request_id, e.error_message,
  e.request_path, e.stream, e.inbound_endpoint, e.upstream_endpoint, e.user_agent, e.request_type`

func usageErrorListCTE(where, column, keyOrder, idOrder, bound string) string {
	// Apply list filters before sorting, but check each request's identity
	// against all Ops events, even those outside the selected window.
	fields := "SELECT e.id, " + column + " AS sort_value, e.created_at, e.user_id, e.api_key_id, e.request_id"
	ops := fields + ", e.request_type, e.client_request_id FROM ops_error_logs e " + where + " AND " + usageVisibleErrorSQL("e")
	ledger := fields + " FROM (" + usageLedgerErrorSelect + " WHERE " + usageLedgerErrorSQL + ") e " + where
	ledgerOrder := keyOrder
	if column == opsStatusSortColumn {
		// Ledger-only errors all have status zero. Ordering by their signed
		// IDs alone avoids a second sort after the correlated lookup.
		ledgerOrder = idOrder
	}
	if bound != "" {
		// OFFSET 0 keeps the cheap candidate sort ahead of the indexed
		// identity checks. Never limit raw rows before deduplication.
		ops += " " + keyOrder + " OFFSET 0"
		ledger += " " + ledgerOrder + " OFFSET 0"
	}
	ops = "SELECT id, sort_value FROM (" + ops + ") e WHERE " + usageCanonicalErrorSQL
	ledger = "SELECT id, sort_value FROM (" + ledger + ") ul WHERE " + usageLedgerHasNoOpsErrorSQL
	merged := ops + " UNION ALL " + ledger
	if bound != "" {
		// The first K rows from each source cover the first K merged rows.
		// PostgreSQL can stop both time index scans as soon as it has K.
		merged = "((" + ops + " " + keyOrder + bound + ") UNION ALL (" + ledger + " " + ledgerOrder + bound + ")) " + keyOrder + bound
	}
	return "WITH usage_request_errors AS MATERIALIZED (" + merged + ")\n"
}

func usageErrorPageSource(pageSQL string) string {
	return `(SELECT COUNT(*) AS total FROM usage_request_errors) totals
LEFT JOIN LATERAL (
    WITH page AS MATERIALIZED (SELECT e.id FROM usage_request_errors e ` + pageSQL + `)
    SELECT ` + usageErrorListColumns + `, host(e.client_ip) AS client_ip
    FROM page p JOIN ops_error_logs e ON e.id = p.id
    WHERE p.id > 0
    UNION ALL
    SELECT ` + usageErrorListColumns + `, e.client_ip
    FROM page p JOIN LATERAL (` + usageLedgerErrorSelect + ` WHERE ul.id = -p.id) e ON p.id < 0
) e ON TRUE`
}

func (r *opsRepository) GetUsageRequestError(ctx context.Context, id int64, userID *int64) (*service.OpsErrorLogDetail, error) {
	if r == nil || r.db == nil {
		return nil, fmt.Errorf("nil ops repository")
	}
	return getUsageRequestError(ctx, r.db, id, userID)
}

func getUsageRequestError(ctx context.Context, db sqlExecutor, id int64, userID *int64) (*service.OpsErrorLogDetail, error) {
	// Negating MinInt64 would overflow. The data stores allocate positive ids.
	if id == 0 || id == math.MinInt64 {
		return nil, sql.ErrNoRows
	}
	if id > 0 {
		where := "e.id = $1 AND " + usageVisibleErrorSQL("e") + " AND " + usageCanonicalErrorSQL
		args := []any{id}
		if userID != nil {
			where += " AND e.user_id = $2"
			args = append(args, *userID)
		}
		return queryOpsErrorLogDetail(ctx, db, "ak.id = e.api_key_id AND ak.user_id = e.user_id", where, args...)
	}

	where := "ul.id = $1"
	args := []any{-id}
	if userID != nil {
		where += " AND ul.user_id = $2"
		args = append(args, *userID)
	}
	// Query the positive id on the indexed ledger column before projecting it.
	query := `
SELECT ` + usageErrorListColumns + `, e.client_ip, COALESCE(u.email, ''), COALESCE(a.name, ''),
       COALESCE(g.name, ''), COALESCE(ak.name, ''), ak.deleted_at IS NOT NULL
FROM (` + usageLedgerErrorSelect + usageLedgerErrorWhere + " AND " + where + `) e
LEFT JOIN users u ON u.id = e.user_id
LEFT JOIN accounts a ON a.id = e.account_id
LEFT JOIN groups g ON g.id = e.group_id
LEFT JOIN api_keys ak ON ak.id = e.api_key_id AND ak.user_id = e.user_id`
	return scanUsageLedgerErrorDetail(ctx, db, query, args)
}

func scanUsageLedgerErrorDetail(ctx context.Context, db sqlExecutor, query string, args []any) (*service.OpsErrorLogDetail, error) {
	var out service.OpsErrorLogDetail
	var (
		platform, requestedModel, upstreamModel, clientRequestID, requestID sql.NullString
		requestPath, inboundEndpoint, upstreamEndpoint, userAgent           sql.NullString
	)
	err := scanSingleRow(ctx, db, query, args,
		&out.ID, &out.CreatedAt, &out.UserID, &out.APIKeyID, &out.AccountID, &out.GroupID,
		&out.Phase, &out.Type, &out.Owner, &out.Source, &out.Severity,
		&out.StatusCode, &out.UpstreamStatusCode, &platform, &out.Model, &requestedModel, &upstreamModel,
		&out.Resolved, &out.ResolvedAt, &out.ResolvedByUserID, &clientRequestID, &requestID, new(sql.NullString),
		&requestPath, &out.Stream, &inboundEndpoint, &upstreamEndpoint, &userAgent, &out.RequestType, &out.ClientIP,
		&out.UserEmail, &out.AccountName, &out.GroupName, &out.APIKeyName, &out.APIKeyDeleted,
	)
	if err != nil {
		return nil, err
	}
	out.Platform, out.RequestedModel, out.UpstreamModel = platform.String, requestedModel.String, upstreamModel.String
	out.ClientRequestID, out.RequestID = clientRequestID.String, requestID.String
	out.RequestPath, out.InboundEndpoint, out.UpstreamEndpoint = requestPath.String, inboundEndpoint.String, upstreamEndpoint.String
	out.UserAgent = userAgent.String
	return &out, nil
}
