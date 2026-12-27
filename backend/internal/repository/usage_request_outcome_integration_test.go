//go:build integration

package repository

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestUsageHistorySeparatesRequestsBeforePaging(t *testing.T) {
	ctx := context.Background()
	tx := testEntTx(t)
	client := tx.Client()
	repo := newUsageLogRepositoryWithSQL(client, tx)
	owner := mustCreateUser(t, client, &service.User{Email: "usage-history@example.invalid"})
	other := mustCreateUser(t, client, &service.User{Email: "usage-history-other@example.invalid"})
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: owner.ID, Key: "sk-history", Name: "mine"})
	secondKey := mustCreateApiKey(t, client, &service.APIKey{UserID: owner.ID, Key: "sk-history-two", Name: "second"})
	otherKey := mustCreateApiKey(t, client, &service.APIKey{UserID: other.ID, Key: "sk-history-other", Name: "other"})
	account := mustCreateAccount(t, client, &service.Account{Name: "usage-history", Platform: service.PlatformGrok})
	start := time.Date(2026, 10, 20, 23, 0, 0, 0, time.UTC)
	incomplete := string(service.BillingModeUsageIncomplete)
	unit := string(service.BillingModePerRequest)
	addUsage := func(log service.UsageLog) int64 {
		t.Helper()
		log.UserID, log.APIKeyID, log.AccountID = owner.ID, key.ID, account.ID
		log.Model, log.RequestedModel = "upstream-model", "model-client"
		if log.CreatedAt.IsZero() {
			log.CreatedAt = start.Add(time.Minute)
		}
		inserted, err := repo.Create(ctx, &log)
		require.NoError(t, err)
		require.True(t, inserted)
		return log.ID
	}
	refusal := addUsage(service.UsageLog{RequestID: "client:refusal", BillingMode: &incomplete})
	partial := addUsage(service.UsageLog{RequestID: "client:partial", BillingMode: &incomplete, Stream: true, OutputTokens: 6, ActualCost: .55})
	failed := addUsage(service.UsageLog{RequestID: "local:explicit-failure", InputTokens: 8, OutputTokens: 1})
	unitFailed := addUsage(service.UsageLog{RequestID: "unit-attempt:7b10032a78e99cfd04c290ba69c0a31ecf34b33f9da49960", BillingMode: &unit})
	cyber := addUsage(service.UsageLog{RequestID: "client:cyber", RequestType: service.RequestTypeCyberBlocked})
	recovered := addUsage(service.UsageLog{RequestID: "client:recovered", InputTokens: 3, OutputTokens: 4})
	zero := addUsage(service.UsageLog{RequestID: "client:zero", BillingMode: &unit})
	estimated := addUsage(service.UsageLog{RequestID: "client:estimate", InputTokens: 2, OutputTokens: 1, UsageEstimated: true})
	ws := addUsage(service.UsageLog{RequestID: "client:ws", OpenAIWSMode: true, InputTokens: 10})
	wsBridge := addUsage(service.UsageLog{RequestID: "client:ws-bridge", OpenAIWSMode: true, InputTokens: 10})
	legacy := addUsage(service.UsageLog{RequestID: "old-usage", CreatedAt: start.Add(-2 * time.Hour)})
	addUsage(service.UsageLog{RequestID: "client:outside", BillingMode: &incomplete, CreatedAt: start.Add(time.Hour)})

	addOps := func(userID, keyID int64, requestID, clientID, phase, kind string, status, upstream, requestType int, probe bool, at time.Time) int64 {
		t.Helper()
		var id int64
		err := scanSingleRow(ctx, tx, `INSERT INTO ops_error_logs (
			user_id, api_key_id, account_id, request_id, client_request_id, model, requested_model, platform,
			error_phase, error_type, status_code, upstream_status_code, request_type, is_count_tokens,
			created_at, error_message, error_body, api_key_prefix)
			VALUES ($1,$2,$3,$4,$5,'model-client','', 'grok',$6,$7,$8,$9,$10,$11,$12,'message','body','sk-redact-me')
			RETURNING id`, []any{userID, keyID, account.ID, requestID, clientID, phase, kind, status, upstream, requestType, probe, at}, &id)
		require.NoError(t, err)
		return id
	}
	first := start.Add(5 * time.Minute)
	oldRefusal := addOps(owner.ID, key.ID, "gateway-a", "refusal", "upstream", "upstream_error", 502, 502, 1, false, first)
	realRefusal := addOps(owner.ID, key.ID, "gateway-a", "refusal", "upstream", "upstream_error", 403, 403, 1, false, first)
	localError := addOps(owner.ID, key.ID, "explicit-failure", "", "request", "invalid_request_error", 400, 400, 1, false, first)
	addOps(other.ID, otherKey.ID, "external", "partial", "upstream", "upstream_error", 403, 403, 1, false, first)
	secondKeyError := addOps(owner.ID, secondKey.ID, "external", "partial", "upstream", "upstream_error", 403, 403, 1, false, first)
	recoveredError := addOps(owner.ID, key.ID, "", "recovered", "upstream", "upstream_error", 200, 403, 1, false, first)
	probeError := addOps(owner.ID, key.ID, "", "zero", "upstream", "upstream_error", 403, 403, 1, true, first)
	cyberError := addOps(owner.ID, key.ID, "", "cyber", "request", "cyber_policy", 200, 200, 4, false, first)
	ws1 := addOps(owner.ID, key.ID, "socket", "ws", "upstream", "upstream_error", 502, 502, 3, false, first)
	ws2 := addOps(owner.ID, key.ID, "socket", "ws", "upstream", "upstream_error", 502, 502, 3, false, first)
	wsBridgeError := addOps(owner.ID, key.ID, "http-bridge", "ws-bridge", "upstream", "upstream_error", 502, 502, 1, false, first)
	newErrorWithReusedID := addOps(owner.ID, key.ID, "old-usage", "", "upstream", "upstream_error", 403, 403, 1, false, first)
	end := start.Add(time.Hour)
	usageFilter := UsageLogFilters{UserID: owner.ID, APIKeyID: key.ID, StartTime: &start, EndTime: &end, SuccessfulOnly: true}
	for page, want := range [][]int64{{ws, estimated}, {zero, recovered}, {}} {
		logs, result, err := repo.ListWithFilters(ctx, pagination.PaginationParams{Page: page + 1, PageSize: 2}, usageFilter)
		require.NoError(t, err)
		require.EqualValues(t, 4, result.Total)
		got := make([]int64, 0, len(logs))
		for _, log := range logs {
			got = append(got, log.ID)
		}
		require.Equal(t, want, got)
	}
	for _, id := range []int64{refusal, partial, failed, unitFailed, cyber, wsBridge} {
		_, err := repo.GetSuccessfulByID(ctx, owner.ID, id)
		require.ErrorIs(t, err, service.ErrUsageLogNotFound)
	}
	for _, id := range []int64{recovered, zero, estimated, ws, legacy} {
		_, err := repo.GetSuccessfulByID(ctx, owner.ID, id)
		require.NoError(t, err)
	}
	_, err := repo.GetSuccessfulByID(ctx, other.ID, zero)
	require.ErrorIs(t, err, service.ErrUsageLogNotFound)
	stored, err := repo.GetByID(ctx, partial)
	require.NoError(t, err)
	require.Equal(t, .55, stored.ActualCost)
	usageFilter.SuccessfulOnly = false
	_, auditPage, err := repo.ListWithFilters(ctx, pagination.PaginationParams{Page: 1, PageSize: 20}, usageFilter)
	require.NoError(t, err)
	require.EqualValues(t, 10, auditPage.Total)

	filter := service.OpsErrorLogFilter{UserID: &owner.ID, APIKeyID: &key.ID, StartTime: &start, EndTime: &end,
		UsageRequests: true, View: "all", SortBy: "status_code", SortOrder: "asc", PageSize: 2}
	var ids []int64
	for page := 1; page <= 5; page++ {
		filter.Page = page
		list, err := listOpsErrorLogs(ctx, tx, &filter)
		require.NoError(t, err)
		require.Equal(t, 9, list.Total)
		for _, row := range list.Errors {
			ids = append(ids, row.ID)
		}
	}
	require.ElementsMatch(t, []int64{-partial, -unitFailed, localError, cyberError, realRefusal, ws1, ws2, wsBridgeError, newErrorWithReusedID}, ids)
	require.Equal(t, []int64{-unitFailed, -partial}, ids[:2])
	filter.Page, filter.PageSize = 1, 20
	filter.StatusCodes = []int{403}
	filter.Model = "model-client"
	filter.AccountID = &account.ID
	result, err := listOpsErrorLogs(ctx, tx, &filter)
	require.NoError(t, err)
	require.Equal(t, 2, result.Total)
	require.ElementsMatch(t, []int64{realRefusal, newErrorWithReusedID}, []int64{result.Errors[0].ID, result.Errors[1].ID})
	filter.APIKeyID = &otherKey.ID
	result, err = listOpsErrorLogs(ctx, tx, &filter)
	require.NoError(t, err)
	require.Empty(t, result.Errors)
	filter.APIKeyID, filter.AccountID = nil, nil
	result, err = listOpsErrorLogs(ctx, tx, &filter)
	require.NoError(t, err)
	require.Equal(t, 3, result.Total)
	filter.UserID = nil
	result, err = listOpsErrorLogs(ctx, tx, &filter)
	require.NoError(t, err)
	require.GreaterOrEqual(t, result.Total, 4)
	filter.UserID = &owner.ID
	filter.APIKeyID = &secondKey.ID
	result, err = listOpsErrorLogs(ctx, tx, &filter)
	require.NoError(t, err)
	require.Len(t, result.Errors, 1)
	require.Equal(t, secondKeyError, result.Errors[0].ID)
	filter.StatusCodes = []int{0}
	filter.APIKeyID = &key.ID
	filter.SetUsageCategory("usage_incomplete")
	result, err = listOpsErrorLogs(ctx, tx, &filter)
	require.NoError(t, err)
	require.Len(t, result.Errors, 1)
	require.Equal(t, -partial, result.Errors[0].ID)
	filter.SetUsageCategory("internal")
	result, err = listOpsErrorLogs(ctx, tx, &filter)
	require.NoError(t, err)
	require.Len(t, result.Errors, 1)
	require.Equal(t, -unitFailed, result.Errors[0].ID)

	synthetic, err := getUsageRequestError(ctx, tx, -partial, &owner.ID)
	require.NoError(t, err)
	require.Equal(t, -partial, synthetic.ID)
	require.Equal(t, "mine", synthetic.APIKeyName)
	require.Equal(t, "grok", synthetic.Platform)
	require.Zero(t, synthetic.StatusCode)
	require.Empty(t, synthetic.ErrorBody)
	require.Empty(t, synthetic.APIKeyPrefix)
	public := service.ToUserErrorRequestDetail(synthetic)
	require.Equal(t, "usage_incomplete", public.Category)
	require.Equal(t, "model-client", public.Model)
	for _, id := range []int64{-refusal, -zero, oldRefusal, recoveredError, probeError} {
		_, err := getUsageRequestError(ctx, tx, id, &owner.ID)
		require.ErrorIs(t, err, sql.ErrNoRows)
	}
	for _, id := range []int64{-partial, realRefusal} {
		_, err := getUsageRequestError(ctx, tx, id, &other.ID)
		require.ErrorIs(t, err, sql.ErrNoRows)
	}
	real, err := getUsageRequestError(ctx, tx, realRefusal, &owner.ID)
	require.NoError(t, err)
	require.Equal(t, 403, real.StatusCode)
	require.Equal(t, "body", real.ErrorBody)
	mismatchedKey := addOps(owner.ID, otherKey.ID, "bad-key-reference", "", "request", "invalid_request_error", 400, 400, 1, false, first)
	list, err := listOpsErrorLogs(ctx, tx, &service.OpsErrorLogFilter{
		UsageRequests: true, View: "all", UserID: &owner.ID, APIKeyID: &otherKey.ID,
	})
	require.NoError(t, err)
	require.Len(t, list.Errors, 1)
	require.Equal(t, mismatchedKey, list.Errors[0].ID)
	require.Empty(t, list.Errors[0].APIKeyName)
	redactedKey, err := getUsageRequestError(ctx, tx, mismatchedKey, &owner.ID)
	require.NoError(t, err)
	require.Empty(t, redactedKey.APIKeyName)
	// Raw Ops audit keeps every original error row, including a superseded event.
	old, err := getOpsErrorLogDetail(ctx, tx, "e.id = $1", oldRefusal)
	require.NoError(t, err)
	require.Equal(t, 502, old.StatusCode)

	// The latest error wins even when it falls outside the list window or status filter.
	addUsage(service.UsageLog{RequestID: "client:cross-window", BillingMode: &incomplete})
	addOps(owner.ID, key.ID, "cross-in", "cross-window", "upstream", "upstream_error", 502, 502, 1, false, first)
	addOps(owner.ID, key.ID, "cross-out", "cross-window", "upstream", "upstream_error", 403, 403, 1, false, end)
	addUsage(service.UsageLog{RequestID: "client:outside-only-error", BillingMode: &incomplete})
	addOps(owner.ID, key.ID, "outside-only-error", "outside-only-error", "upstream", "upstream_error", 403, 403, 1, false, end)
	// Matching a different user must not suppress either the in-window Ops row or the ledger-only row.
	boundaryError := addOps(owner.ID, key.ID, "boundary", "boundary", "upstream", "upstream_error", 500, 403, 1, false, start)
	addOps(other.ID, key.ID, "boundary-other", "boundary", "upstream", "upstream_error", 403, 403, 1, false, end)
	addOps(other.ID, key.ID, "partial-other", "partial", "upstream", "upstream_error", 403, 403, 1, false, end)

	_, err = tx.ExecContext(ctx,
		"UPDATE ops_error_logs SET model = 'z-provider', requested_model = 'a-requested' WHERE id = $1", boundaryError)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx,
		"UPDATE ops_error_logs SET model = 'a-provider', requested_model = 'z-requested' WHERE id = $1", realRefusal)
	require.NoError(t, err)

	for _, tc := range []struct {
		name      string
		sortBy    string
		sortOrder string
		status    []int
		model     string
		pageSize  int
		want      []int64
	}{
		{
			name: "date descending with a full last page", sortBy: "created_at", sortOrder: "desc", pageSize: 2,
			want: []int64{newErrorWithReusedID, wsBridgeError, ws2, ws1, cyberError, localError, realRefusal, -partial, -unitFailed, boundaryError},
		},
		{
			name: "status ascending with a short last page", sortBy: "status_code", sortOrder: "asc", pageSize: 3,
			want: []int64{-unitFailed, -partial, cyberError, localError, realRefusal, newErrorWithReusedID, boundaryError, ws1, ws2, wsBridgeError},
		},
		{
			name: "status filter uses upstream status", sortBy: "status_code", sortOrder: "desc", status: []int{403}, pageSize: 2,
			want: []int64{boundaryError, newErrorWithReusedID, realRefusal},
		},
		{
			name: "model ascending uses requested model", sortBy: "model", sortOrder: "asc", pageSize: 3,
			want: []int64{boundaryError, -unitFailed, -partial, localError, cyberError, ws1, ws2, wsBridgeError, newErrorWithReusedID, realRefusal},
		},
		{
			name: "model filter uses requested model", sortBy: "model", sortOrder: "desc", model: "a-requested", pageSize: 2,
			want: []int64{boundaryError},
		},
		{
			name: "empty filtered result", sortBy: "created_at", sortOrder: "desc", status: []int{403}, model: "z-provider", pageSize: 2,
			want: []int64{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			filter := service.OpsErrorLogFilter{
				UserID: &owner.ID, APIKeyID: &key.ID, StartTime: &start, EndTime: &end,
				UsageRequests: true, View: "all", SortBy: tc.sortBy, SortOrder: tc.sortOrder,
				StatusCodes: tc.status, Model: tc.model, PageSize: tc.pageSize,
			}
			lastPage := max(1, (len(tc.want)+tc.pageSize-1)/tc.pageSize)
			checkPage := func(page int) {
				t.Helper()
				filter.Page = page
				filter.AllowPartialTotal = false
				exact, err := listOpsErrorLogs(ctx, tx, &filter)
				require.NoError(t, err, "exact page %d", page)
				filter.AllowPartialTotal = true
				partial, err := listOpsErrorLogs(ctx, tx, &filter)
				require.NoError(t, err, "partial page %d", page)
				require.Equal(t, page, partial.Page)
				require.Equal(t, tc.pageSize, partial.PageSize)
				require.Equal(t, exact.Errors, partial.Errors, "page %d", page)
				require.Equal(t, len(tc.want), exact.Total, "exact page %d", page)
				require.False(t, exact.TotalIsLowerBound, "exact page %d", page)

				offset := (page - 1) * tc.pageSize
				limit := offset + tc.pageSize
				got := make([]int64, 0, len(partial.Errors))
				for _, row := range partial.Errors {
					got = append(got, row.ID)
				}
				require.Equal(t, tc.want[min(offset, len(tc.want)):min(limit, len(tc.want))], got, "page %d", page)
				if limit < len(tc.want) {
					require.True(t, partial.TotalIsLowerBound, "page %d", page)
					require.Equal(t, limit+1, partial.Total, "page %d", page)
				} else {
					require.False(t, partial.TotalIsLowerBound, "page %d", page)
					require.Equal(t, exact.Total, partial.Total, "page %d", page)
				}
			}
			for page := 1; page <= lastPage+1; page++ {
				checkPage(page)
			}
			// Return from the empty page to a populated page and then to its predecessor.
			checkPage(lastPage)
			checkPage(max(1, lastPage-1))
		})
	}
}
