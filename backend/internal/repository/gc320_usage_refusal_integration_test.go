//go:build integration

package repository

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestGC320UsageRefusalScopeAndEstimates(t *testing.T) {
	ctx := context.Background()
	tx := testEntTx(t)
	client := tx.Client()
	repo := newUsageLogRepositoryWithSQL(client, tx)
	owner := mustCreateUser(t, client, &service.User{Email: "usage-refusal@example.invalid"})
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: owner.ID, Key: "sk-usage-refusal", Name: "k"})
	account := mustCreateAccount(t, client, &service.Account{Name: "usage-refusal", Platform: service.PlatformGrok})
	incomplete := string(service.BillingModeUsageIncomplete)
	token := string(service.BillingModeToken)
	for _, row := range []*service.UsageLog{
		{RequestID: "client:refusal", BillingMode: &incomplete},
		{RequestID: "client:other-user", BillingMode: &incomplete},
		{RequestID: "client:other-key", BillingMode: &incomplete},
		{RequestID: "client:other-status", BillingMode: &incomplete},
		{RequestID: "client:estimated", BillingMode: &token, InputTokens: 10, OutputTokens: 4, UsageEstimated: true},
		{RequestID: "client:missing-input", BillingMode: &incomplete, OutputTokens: 8},
		{RequestID: "client:local", BillingMode: &incomplete},
	} {
		row.UserID, row.APIKeyID, row.AccountID, row.Model = owner.ID, key.ID, account.ID, "grok-4.7"
		inserted, err := repo.Create(ctx, row)
		require.NoError(t, err)
		require.True(t, inserted)
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO ops_error_logs
		(client_request_id,user_id,api_key_id,error_phase,error_type,status_code,upstream_status_code,error_message)
		VALUES ('refusal',$1,$2,'upstream','invalid_request_error',403,403,'old'),
		       ('refusal',$1,$2,'upstream','invalid_request_error',403,403,'refused'),
		       ('other-user',$1+1,$2,'upstream','invalid_request_error',403,403,'private'),
		       ('other-key',$1,$2+1,'upstream','invalid_request_error',403,403,'private'),
		       ('other-status',$1,$2,'upstream','invalid_request_error',429,429,'rate limited'),
		       ('estimated',$1,$2,'upstream','invalid_request_error',403,403,'other'),
		       ('missing-input',$1,$2,'upstream','invalid_request_error',403,403,'other'),
		       ('local',$1,$2,'auth','invalid_request_error',403,NULL,'local')`, owner.ID, key.ID)
	require.NoError(t, err)
	// Only one of seven rows is a refused request. Multiple events, local
	// policies, partial usage and another tenant's errors must not affect it.
	rows, err := tx.QueryContext(ctx, `SELECT ul.request_id FROM usage_logs ul
		WHERE ul.user_id = $1 AND NOT `+service.OpsUsageSuccessSQL, owner.ID)
	require.NoError(t, err)
	var refused []string
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		refused = append(refused, id)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	require.Equal(t, []string{"client:refusal"}, refused)
	logs, page, err := repo.ListWithFilters(ctx, pagination.PaginationParams{Page: 1, PageSize: 20}, UsageLogFilters{UserID: owner.ID})
	require.NoError(t, err)
	require.EqualValues(t, 7, page.Total)
	require.Len(t, logs, 7)
	for _, log := range logs {
		require.Equal(t, log.RequestID == "client:estimated", log.UsageEstimated)
		if log.RequestID != "client:refusal" {
			require.Nil(t, log.RequestError, log.RequestID)
			continue
		}
		require.NotNil(t, log.RequestError)
		require.Equal(t, 403, log.RequestError.StatusCode)
		require.Equal(t, "refused", log.RequestError.Message)
		got, err := repo.GetByID(ctx, log.ID)
		require.NoError(t, err)
		require.Equal(t, log.RequestError, got.RequestError)
	}
}
