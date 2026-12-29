//go:build integration

package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestUpstreamBillingRatesProjectsAccountPage(t *testing.T) {
	h := mTestHarness(t)
	ctx := context.Background()
	var sqlLog []string
	client := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, h.db)), dbent.Debug(), dbent.Log(func(args ...any) {
		sqlLog = append(sqlLog, fmt.Sprint(args...))
	}))
	accountRepo := repository.NewAdminAccountRepository(client, h.db, nil)
	groupRepo := repository.NewAdminGroupRepository(client, h.db)
	adminSvc := service.NewAdminService(&config.Config{RunMode: config.RunModeSimple}, nil, groupRepo, accountRepo, nil, nil, nil, nil, nil,
		nil, nil, nil, nil, client, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	handler := NewAccountHandler(adminSvc, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	const path = "/api/v1/admin/accounts/upstream-billing-rates"
	router := gin.New()
	router.GET(path, handler.GetUpstreamBillingRates)

	prefix := fmt.Sprintf("rate-page-%d-", time.Now().UnixNano())
	proxy, err := client.Proxy.Create().SetName(prefix).SetProtocol("http").SetHost("127.0.0.1").SetPort(8080).Save(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = h.db.ExecContext(ctx, "DELETE FROM proxies WHERE id = $1", proxy.ID) })
	group, err := client.Group.Create().SetName(prefix).Save(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = h.db.ExecContext(ctx, "DELETE FROM groups WHERE id = $1", group.ID) })
	accountA := l10CreateAccount(t, client, prefix+"b")
	accountB := l10CreateAccount(t, client, prefix+"b")
	accountC := l10CreateAccount(t, client, prefix+"a")
	deleted := l10CreateAccount(t, client, prefix+"c")
	require.NoError(t, client.Account.UpdateOneID(deleted).SetDeletedAt(time.Now()).Exec(ctx))
	declaration := map[string]any{
		"status":                 "ok",
		"data":                   map[string]any{"effective_rate_multiplier": 0.35, "future_field": []any{"preserved", 12.5}},
		"synced_rate_multiplier": 0.35,
	}
	require.NoError(t, client.Account.UpdateOneID(accountA).SetProxyID(proxy.ID).SetExtra(map[string]any{
		"privacy_mode": "blocked", "quota_used": 123, service.UpstreamBillingProbeExtraKey: declaration,
	}).SetRateMultiplier(0.35).Exec(ctx))
	require.NoError(t, client.Account.UpdateOneID(accountB).SetExtra(map[string]any{
		"privacy_mode": "blocked", service.UpstreamBillingProbeExtraKey: "malformed",
	}).SetRateMultiplier(0).Exec(ctx))
	require.NoError(t, client.Account.UpdateOneID(accountC).SetType(service.AccountTypeOAuth).SetPriority(10).Exec(ctx))
	for _, id := range []int64{accountA, accountB} {
		require.NoError(t, client.AccountGroup.Create().SetGroupID(group.ID).SetAccountID(id).Exec(ctx))
	}

	call := func(query url.Values, etag string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, path+"?"+query.Encode(), nil)
		request.Header.Set("If-None-Match", etag)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, request)
		return rec
	}
	for _, tc := range []struct {
		name, sortBy, sortOrder, accountType, privacyMode string
		groupID                                           int64
		page, pageSize                                    int
		wantTotal                                         int64
		wantIDs                                           []int64
	}{
		{"declarations", "upstream_billing_rate", "desc", service.AccountTypeAPIKey, "blocked", group.ID, 1, 2, 2, []int64{accountA, accountB}},
		{"name tie across pages", "name", "asc", "", "", 0, 2, 2, 3, []int64{accountB}},
		{"unselected priority", "priority", "asc", "", "", 0, 1, 3, 3, []int64{accountC, accountA, accountB}},
		{"ungrouped OAuth", "name", "asc", service.AccountTypeOAuth, service.AccountPrivacyModeUnsetFilter, service.AccountListGroupUngrouped, 1, 2, 1, []int64{accountC}},
		{"empty page with total", "rate_multiplier", "asc", "", "", 0, 3, 2, 3, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := url.Values{
				"page": {strconv.Itoa(tc.page)}, "page_size": {strconv.Itoa(tc.pageSize)},
				"platform": {service.PlatformAnthropic}, "type": {tc.accountType}, "status": {service.StatusActive},
				"search": {" " + strings.ToUpper(prefix) + " "}, "privacy_mode": {tc.privacyMode},
				"sort_by": {tc.sortBy}, "sort_order": {tc.sortOrder},
			}
			switch {
			case tc.groupID == service.AccountListGroupUngrouped:
				query.Set("group", accountListGroupUngroupedQueryValue)
			case tc.groupID > 0:
				query.Set("group", strconv.FormatInt(tc.groupID, 10))
			}
			full, total, err := adminSvc.ListAccounts(ctx, tc.page, tc.pageSize, service.PlatformAnthropic, tc.accountType,
				service.StatusActive, strings.ToUpper(prefix), tc.groupID, tc.privacyMode, tc.sortBy, tc.sortOrder)
			require.NoError(t, err)
			require.Equal(t, tc.wantTotal, total)
			want := upstreamBillingRatesResponse{Items: buildUpstreamBillingRateItems(full), Total: total, Page: tc.page, PageSize: tc.pageSize}

			sqlLog = nil
			first := call(query, "")
			require.Equal(t, http.StatusOK, first.Code, first.Body.String())
			var got struct{ Data upstreamBillingRatesResponse }
			require.NoError(t, json.Unmarshal(first.Body.Bytes(), &got))
			require.Equal(t, want, got.Data)
			require.Len(t, got.Data.Items, len(tc.wantIDs))
			for i, id := range tc.wantIDs {
				require.Equal(t, id, got.Data.Items[i].AccountID)
			}
			queries := strings.Join(sqlLog, "\n")
			require.Contains(t, queries, "jsonb_build_object")
			require.NotContains(t, queries, "credentials")
			require.NotContains(t, queries, "FROM \"proxies\"")
			require.NotContains(t, queries, "query=SELECT \"account_groups\".")
			etag := first.Header().Get("ETag")
			require.Equal(t, buildUpstreamBillingRatesETag(want), etag)
			conditional := call(query, etag)
			require.Equal(t, http.StatusNotModified, conditional.Code)
			require.Empty(t, conditional.Body.String())
		})
	}
	badGroup := call(url.Values{"group": {"9223372036854775807"}}, "")
	require.Equal(t, http.StatusNotFound, badGroup.Code, badGroup.Body.String())
}
