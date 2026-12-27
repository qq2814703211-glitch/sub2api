//go:build integration

package repository

import (
	"fmt"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestChannelMonitorV2QwenErrorTaxonomyPostgres(t *testing.T) {
	db, client := newIsolatedIntegrationDB(t)
	ctx := t.Context()
	repo := NewChannelMonitorV2Repository(db, nil)
	group := mustCreateGroup(t, client, &service.Group{Name: "taxonomy-composite", Platform: service.PlatformComposite, RateMultiplier: 1})
	qwen := mustCreateAccount(t, client, &service.Account{Name: "taxonomy-qwen", Type: service.AccountTypeAPIKey, Platform: service.PlatformQwen})
	openai := mustCreateAccount(t, client, &service.Account{Name: "taxonomy-openai", Type: service.AccountTypeAPIKey, Platform: service.PlatformOpenAI})
	cfg := service.ChannelMonitorV2Config{Platforms: []service.ChannelMonitorV2PlatformConfig{
		{Platform: service.PlatformQwen, Enabled: true},
		{Platform: service.PlatformOpenAI, Enabled: true},
	}}
	const (
		model          = "taxonomy-model"
		contentMessage = "Input data may contain inappropriate content."
		modelMessage   = "The provided model was not found."
		quotaMessage   = "Access denied, please make sure your account is in good standing."
	)
	cases := []struct {
		name, rawPlatform, platform string
		code, message, category     string
		upstreamStatus              int
		groupID, accountID          *int64
	}{
		{
			name: "camel_case_content", rawPlatform: "qwen", platform: "qwen",
			code: "DataInspectionFailed", message: contentMessage, category: "content_policy", upstreamStatus: 400,
		},
		{
			name: "snake_case_content", rawPlatform: "qwen", platform: "qwen",
			code: "data_inspection_failed", message: contentMessage, category: "content_policy", upstreamStatus: 400,
		},
		{
			name: "camel_case_model", rawPlatform: "qwen", platform: "qwen",
			code: "ModelNotFound", message: modelMessage, category: "model_unsupported", upstreamStatus: 404,
		},
		{
			name: "snake_case_model", rawPlatform: "qwen", platform: "qwen",
			code: "model_not_found", message: modelMessage, category: "model_unsupported", upstreamStatus: 404,
		},
		{
			// A competing content-policy message makes this test depend on the vendor code, not a status/text fallback.
			name: "snake_case_auth", rawPlatform: "qwen", platform: "qwen",
			code: "invalid_api_key", message: "content policy", category: "authentication", upstreamStatus: 401,
		},
		{
			name: "throttling_429", rawPlatform: "qwen", platform: "qwen",
			code: "Throttling", message: "Requests throttling triggered.", category: "rate_or_capacity", upstreamStatus: 429,
		},
		{
			name: "403_account_balance", rawPlatform: "qwen", platform: "qwen",
			code: "Forbidden", message: "Insufficient account balance", category: "quota_or_balance", upstreamStatus: 403,
		},
		{
			name: "403_takes_precedence_over_auth", rawPlatform: "qwen", platform: "qwen",
			code: "invalid_api_key", message: "Invalid API key", category: "upstream_forbidden", upstreamStatus: 403,
		},
		{
			name: "429_takes_precedence", rawPlatform: "qwen", platform: "qwen",
			code: "data_inspection_failed", message: contentMessage, category: "rate_or_capacity", upstreamStatus: 429,
		},
		{
			name: "529_takes_precedence", rawPlatform: "qwen", platform: "qwen",
			code: "DataInspectionFailed", message: contentMessage, category: "upstream_5xx", upstreamStatus: 529,
		},
		{
			name: "composite_already_resolved", rawPlatform: "qwen", platform: "qwen",
			code: "Arrearage", message: quotaMessage, category: "quota_or_balance", upstreamStatus: 400,
			groupID: &group.ID, accountID: &qwen.ID,
		},
		{
			name: "composite_qwen_account_fallback", rawPlatform: "composite", platform: "qwen",
			code: "Arrearage", message: quotaMessage, category: "quota_or_balance", upstreamStatus: 400,
			groupID: &group.ID, accountID: &qwen.ID,
		},
		{
			name: "non_qwen_content_code", rawPlatform: "openai", platform: "openai",
			code: "data_inspection_failed", message: contentMessage, category: "upstream_5xx", upstreamStatus: 400,
		},
		{
			name: "non_qwen_model_code", rawPlatform: "openai", platform: "openai",
			code: "model_not_found", message: modelMessage, category: "not_found", upstreamStatus: 404,
		},
		{
			name: "composite_non_qwen_account_overrides_raw_qwen", rawPlatform: "qwen", platform: "openai",
			code: "data_inspection_failed", message: contentMessage, category: "upstream_5xx", upstreamStatus: 400,
			groupID: &group.ID, accountID: &openai.ID,
		},
	}
	start := time.Now().UTC().Truncate(time.Minute).Add(-time.Duration(len(cases)+1) * time.Minute)
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			at := start.Add(time.Duration(i) * time.Minute)
			end := at.Add(time.Minute)
			payload := fmt.Sprintf(`{"error":{"message":%q,"code":%q,"type":%q}}`, tc.message, tc.code, tc.code)
			_, err := db.ExecContext(ctx, `
				INSERT INTO ops_error_logs (created_at, platform, group_id, account_id, model,
					error_phase, error_type, error_owner, status_code, upstream_status_code,
					error_body, upstream_error_detail, upstream_error_message, error_message)
				VALUES ($1, $2, $3, $4, $5, 'upstream', 'upstream_error', 'provider', 502, $6,
					'{"error":{"type":"upstream_error","message":"Upstream request failed"}}', $7, $8, 'Upstream request failed')`,
				at, tc.rawPlatform, tc.groupID, tc.accountID, model, tc.upstreamStatus, payload, tc.message)
			require.NoError(t, err)
			require.NoError(t, repo.RecomputeRange(ctx, at, end))

			var platform, category string
			var count int64
			require.NoError(t, db.QueryRowContext(ctx, `
				SELECT platform, error_category, error_requests FROM channel_monitor_v2_error_metrics_1m
				WHERE bucket_start = $1 AND model = $2`, at, model).Scan(&platform, &category, &count))
			require.Equal(t, tc.platform, platform)
			require.Equal(t, tc.category, category)
			require.EqualValues(t, 1, count)

			filter := service.ChannelMonitorV2Filter{Start: at, End: end, Bucket: time.Minute, Platforms: []string{tc.platform}}
			if tc.groupID != nil {
				filter.GroupIDs = []int64{*tc.groupID}
			}
			result, err := repo.GetErrors(ctx, filter, cfg, true)
			require.NoError(t, err)
			require.Len(t, result.Items, 1)
			row := result.Items[0]
			require.Equal(t, tc.category, row.Category)
			require.EqualValues(t, 1, row.Count)
			require.Equal(t, []service.ChannelMonitorV2ErrorDetail{{
				Platform: tc.platform, Model: model, ErrorType: "upstream_error", StatusCode: 502,
				UpstreamStatusCode: tc.upstreamStatus, Message: tc.message, Count: 1,
			}}, row.Details)
		})
	}
}
