//go:build unit

package handler

import (
	"database/sql"
	"fmt"
	"github.com/tidwall/gjson"
	"net/http"
	"os"

	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestChannelMonitorQwenForwardedHTTPPostgres(t *testing.T) {
	ctx := t.Context()
	dsn := os.Getenv("QWEN_MONITOR_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("requires a dedicated fresh Qwen monitoring test database")
	}
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, repository.ApplyMigrations(ctx, db))
	ops := repository.NewOpsRepository(db)
	counts := map[string]int64{}
	var start, end time.Time
	for _, tc := range []struct {
		name, path, body, code, category string
		status                           int
	}{
		{"content_camel", qwenOpsRequestPath, qwenOpsPolicyBody, "DataInspectionFailed", "content_policy", http.StatusBadRequest},
		{"content_snake", qwenOpsRequestPath, `{"error":{"code":"data_inspection_failed","message":"Input data may contain inappropriate content."},"echo":"upstream-only-fixture"}`, "data_inspection_failed", "content_policy", http.StatusBadRequest},
		{"model_camel", qwenOpsRequestPath, `{"error":{"code":"ModelNotFound","message":"The provided model was not found."},"echo":"upstream-only-fixture"}`, "ModelNotFound", "model_unsupported", http.StatusNotFound},
		{"model_snake", qwenOpsRequestPath, `{"error":{"code":"model_not_found","message":"The provided model was not found."},"echo":"upstream-only-fixture"}`, "model_not_found", "model_unsupported", http.StatusNotFound},
		{"arrearage", qwenOpsRequestPath, `{"code":"Arrearage","message":"The request was rejected.","echo":"upstream-only-fixture"}`, "Arrearage", "quota_or_balance", http.StatusBadRequest},
		{"429", qwenOpsRequestPath, qwenOpsPolicyBody, "", "rate_or_capacity", http.StatusTooManyRequests},
		{"529", qwenOpsRequestPath, qwenOpsPolicyBody, "", "upstream_5xx", 529},
		{"native_messages", "/v1/messages", qwenOpsPolicyBody, "DataInspectionFailed", "content_policy", http.StatusBadRequest},
		{"auth_camel", qwenOpsRequestPath, qwenOpsAuthBody, "InvalidApiKey", "authentication", http.StatusUnauthorized},
		{"auth_snake", qwenOpsRequestPath, `{"error":{"type":"invalid_request_error","message":"Invalid API-key provided.","code":"invalid_api_key"},"echo":"upstream-only-fixture"}`, "invalid_api_key", "authentication", http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, entry, event := forwardQwenOpsHTTPError(t, tc.path, service.PlatformQwen, tc.status, tc.body, false)
			if tc.path == "/v1/messages" {
				require.Equal(t, http.StatusBadRequest, client.status)
				require.JSONEq(t, `{"type":"error","error":{"type":"invalid_request_error","message":"Input data may contain inappropriate content.","code":"DataInspectionFailed"}}`, client.body)
			}
			if tc.status == http.StatusUnauthorized {
				require.Equal(t, http.StatusBadGateway, client.status)
			}
			clientCode := gjson.Get(client.body, "error.code").String()
			require.Equal(t, tc.code, clientCode)
			if tc.code != "" {
				requireQwenOpsCodeOnly(t, entry, event, tc.code)
			}
			id, err := ops.InsertErrorLog(ctx, entry)
			require.NoError(t, err)
			var persistedDetail, attemptDetail, attemptBody sql.NullString
			var persistedClientBody string
			require.NoError(t, db.QueryRowContext(ctx, `SELECT upstream_error_detail, upstream_errors->0->>'detail', upstream_errors->0->>'upstream_response_body', error_body FROM ops_error_logs WHERE id=$1`, id).Scan(&persistedDetail, &attemptDetail, &attemptBody, &persistedClientBody))
			if tc.code == "" {
				require.False(t, persistedDetail.Valid)
			} else {
				require.True(t, persistedDetail.Valid)
				require.Equal(t, fmt.Sprintf(`{"error":{"code":%q}}`, tc.code), persistedDetail.String)
			}
			require.Equal(t, persistedDetail, attemptDetail)
			require.False(t, attemptBody.Valid)
			require.NotContains(t, persistedClientBody, "upstream-only-fixture")
			require.Equal(t, tc.code, gjson.Get(persistedClientBody, "error.code").String())
			t.Logf("ops_id=%d client_status=%d client_code=%q upstream_status=%d persisted_detail=%q attempt_detail=%q", id, client.status, clientCode, tc.status, persistedDetail.String, attemptDetail.String)
			counts[tc.category]++
			bucket := entry.CreatedAt.UTC().Truncate(time.Minute)
			if start.IsZero() || bucket.Before(start) {
				start = bucket
			}
			if after := bucket.Add(time.Minute); after.After(end) {
				end = after
			}
		})
	}
	monitor := repository.NewChannelMonitorV2Repository(db, nil)
	require.NoError(t, monitor.RecomputeRange(ctx, start, end))
	cfg, err := monitor.GetConfig(ctx)
	require.NoError(t, err)
	rows, err := db.QueryContext(ctx, `SELECT error_category, SUM(error_requests)::bigint FROM channel_monitor_v2_error_metrics_1m WHERE bucket_start >= $1 AND bucket_start < $2 AND platform='qwen' AND model=$3 GROUP BY error_category`, start, end, qwenOpsModel)
	require.NoError(t, err)
	defer rows.Close()
	storedCategories := map[string]int64{}
	for rows.Next() {
		var key string
		var count int64
		require.NoError(t, rows.Scan(&key, &count))
		storedCategories[key] = count
	}
	require.NoError(t, rows.Err())
	require.Equal(t, counts, storedCategories)
	view, err := monitor.GetErrors(ctx, service.ChannelMonitorV2Filter{Start: start, End: end, Bucket: time.Minute, Platforms: []string{service.PlatformQwen}}, *cfg, true)
	require.NoError(t, err)
	adminCategories := map[string]int64{}
	for _, item := range view.Items {
		adminCategories[item.Category] += item.Count
		var detailCount int64
		for _, detail := range item.Details {
			detailCount += detail.Count
		}
		require.Equal(t, item.Count, detailCount, "admin details group matching messages")
	}
	require.Equal(t, counts, adminCategories)
	t.Logf("minute=%v admin=%v", storedCategories, adminCategories)
}
