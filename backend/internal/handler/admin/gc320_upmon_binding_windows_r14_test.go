//go:build integration

package admin

// R14 acceptance (GloryCode 0.3.20, lane monitor-api-gap, t_a078a4f0): the two
// remaining blockers of mingjing round 1 (#2478).
//
//  1. Three windows + shared remote key on GET /channels/:id/bindings.
//     Every row must carry today / selected natural day / covered-range total
//     for BOTH the local cost and the real upstream debit, with currency,
//     timezone, coverage and per-window null reasons. Two accounts bound to the
//     same remote key must be marked shared and must never double count the
//     same key debit in the summary.
//  2. Day boundary write/read unified to the CHANNEL timezone. A refresh that
//     writes its daily row under America/New_York must be readable when the
//     browser sends its own timezone (Asia/Shanghai): the request timezone can
//     no longer turn an existing observation into no_data.
//
// Run:
//   GOMAXPROCS=2 go test -tags=integration -p 1 -count=1 -v -run '^TestGC320R14' ./internal/handler/admin

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	_ "github.com/Wei-Shaw/sub2api/ent/runtime"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

func r14Dec(v string) *decimal.Decimal {
	d := decimal.RequireFromString(v)
	return &d
}

func r14Router(t *testing.T, svc *service.UpMonAdminService) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	router := gin.New()
	RegisterUpstreamMonitorRoutes(router.Group("/api/v1/admin"), NewUpstreamMonitorHandler(svc))
	return router
}

func r14Get(t *testing.T, router *gin.Engine, path string) map[string]any {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	payload := mDecode(t, rec)
	data, _ := payload["data"].(map[string]any)
	require.NotNil(t, data, "data payload: %s", rec.Body.String())
	return data
}

func TestGC320R14BindingsThreeWindowsAndSharedKey(t *testing.T) {
	h := mTestHarness(t)
	ctx := context.Background()
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())

	upmon := repository.NewUpstreamMonitorRepository(h.db)
	client := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, h.db)))
	adminAccounts := repository.NewAdminAccountRepository(client, h.db, nil)
	costSource := repository.NewUpMonAccountCostSource(client, h.db, nil)

	anchor := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	adapter := repository.NewUpMonAdminRepositoryAdapter(upmon, costSource)
	svc := &service.UpMonAdminService{Repo: adapter, Now: func() time.Time { return anchor }}
	router := r14Router(t, svc)

	chID := h.mCreateChannel(t, "r14-shared-"+suffix)
	// Channel keeps New York business days; the admin browser will query with
	// its own Asia/Shanghai timezone.
	_, err := h.db.ExecContext(ctx, `UPDATE upmon_channels SET timezone='America/New_York', currency='USD' WHERE id=$1`, chID)
	require.NoError(t, err)

	group := l10CreateGroup(t, upmon, chID, "r14-gold-"+suffix, "0.25")
	key, err := upmon.UpsertRemoteKey(ctx, repository.UpmonRemoteKeyInput{
		ChannelID:   chID,
		SourceKey:   "r14-key-" + suffix,
		RemoteKeyID: "501",
		Name:        "r14-shared-key",
		MaskedRef:   "sk-r14-***-" + suffix[len(suffix)-4:],
		Status:      "active",
	})
	require.NoError(t, err)

	bindAccount := func(name string) int64 {
		accountID := l10CreateAccount(t, client, name)
		loaded := l10LoadAccount(t, adminAccounts, accountID)
		require.NoError(t, adminAccounts.UpdateWithAccountBillingSettings(ctx, loaded, service.AccountBillingSettingsUpdate{
			Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{
				GroupID: group.ID, Revision: group.Revision, RemoteKeyRef: key.MaskedRef,
			}},
		}))
		return accountID
	}
	archived := bindAccount("r14-acct-a-" + suffix)
	_ = bindAccount("r14-acct-b-" + suffix)

	// Two remote-key daily rows written in the CHANNEL timezone (New York):
	// 2026-06-09 -> 0.11 (selected day), 2026-06-10 -> 0.53 (today).
	for _, seed := range []struct {
		day    string
		amount string
	}{{"2026-06-09", "0.11"}, {"2026-06-10", "0.53"}} {
		_, err := upmon.RecordDaily(ctx, repository.UpmonDailyInput{
			ChannelID:       chID,
			RemoteKeyID:     &key.ID,
			BusinessDay:     seed.day,
			Timezone:        "America/New_York",
			Currency:        "USD",
			LatestValue:     r14Dec(seed.amount),
			FinalValue:      r14Dec(seed.amount),
			CumulativeValue: r14Dec(seed.amount),
			Completeness:    "complete",
			Source:          "r14-test",
		})
		require.NoError(t, err)
	}

	// Query with the browser timezone: reads must still resolve the channel's
	// New York business days.
	data := r14Get(t, router, fmt.Sprintf(
		"/api/v1/admin/upstream-monitor/channels/%d/bindings?day=2026-06-09&timezone=Asia/Shanghai", chID))
	rows, _ := data["rows"].([]any)
	require.Len(t, rows, 2, "both accounts are bound to the shared key: %v", data)

	require.Equal(t, "America/New_York", data["business_timezone"], "response must carry the channel business timezone")
	for _, raw := range rows {
		row, _ := raw.(map[string]any)
		require.Equal(t, "America/New_York", row["timezone"], "row timezone is the channel business timezone")
		require.Equal(t, "USD", row["currency"])
		require.NotNil(t, row["upstream_remote_key_id"], "row must expose the remote key reference")

		require.Equal(t, "0.53", l10Num(t, row["upstream_today_debit"]), "today upstream debit: %v", row)
		require.Equal(t, "0.11", l10Num(t, row["upstream_selected_debit"]), "selected day upstream debit: %v", row)
		require.Equal(t, "0.64", l10Num(t, row["upstream_total_debit"]), "covered-range upstream total: %v", row)
		require.NotEmpty(t, row["upstream_coverage_start"])
		require.NotEmpty(t, row["upstream_coverage_end"])
		require.Equal(t, true, row["upstream_shared"], "two accounts on the same remote key must be marked shared")
		require.EqualValues(t, 2, row["upstream_shared_account_count"])
		require.Equal(t, "0.11", l10Num(t, row["upstream_debit"]), "legacy upstream_debit keeps the selected-day value")
	}

	// Summary must dedupe the shared key: one debit of 0.64, never 1.28.
	sum, _ := data["upstream_summary"].(map[string]any)
	require.NotNil(t, sum, "bindings response must carry a deduplicated upstream summary: %v", data)
	require.Equal(t, "0.64", l10Num(t, sum["total"]), "shared key debit must be counted once in the summary")
	require.Equal(t, "0.11", l10Num(t, sum["selected"]))
	require.Equal(t, "0.53", l10Num(t, sum["today"]))
	require.EqualValues(t, 1, sum["shared_key_count"])

	// A window with a real zero stays 0; an unobserved day is null with a reason.
	data = r14Get(t, router, fmt.Sprintf(
		"/api/v1/admin/upstream-monitor/channels/%d/bindings?day=2026-06-01&timezone=Asia/Shanghai", chID))
	rows, _ = data["rows"].([]any)
	require.Len(t, rows, 2)
	first, _ := rows[0].(map[string]any)
	require.Nil(t, first["upstream_selected_debit"], "unobserved selected day upstream debit is null, never 0")
	require.NotEmpty(t, first["upstream_selected_null_reason"])
	require.Equal(t, "0.53", l10Num(t, first["upstream_today_debit"]), "today stays the anchor day in channel tz")

	// An archived account is historical. Its interval and the remaining
	// user's share count must agree after the actual soft-delete path.
	require.NoError(t, adminAccounts.Delete(ctx, archived))
	checkArchive := func() {
		t.Helper()
		view := r14Get(t, router, fmt.Sprintf("/api/v1/admin/upstream-monitor/channels/%d/bindings?day=2026-06-09&timezone=UTC", chID))
		require.EqualValues(t, 1, view["active_account_count"])
		require.EqualValues(t, 1, view["accounts_by_group"].(map[string]any)[fmt.Sprint(group.ID)])
		active := view["rows"].([]any)
		require.Len(t, active, 1)
		require.Equal(t, false, active[0].(map[string]any)["upstream_shared"])
		history := view["history"].([]any)
		require.Len(t, history, 1)
		require.EqualValues(t, archived, history[0].(map[string]any)["account_id"])
	}
	checkArchive()
	var ended time.Time
	require.NoError(t, h.db.QueryRowContext(ctx, "SELECT ended_at FROM upmon_bindings WHERE account_id=$1", archived).Scan(&ended))
	// A pre-upgrade node can also archive an account without closing its binding.
	_, err = h.db.ExecContext(ctx, "UPDATE upmon_bindings SET ended_at=NULL WHERE account_id=$1", archived)
	require.NoError(t, err)
	checkArchive()
}

func TestGC320R14TimezoneWriteReadUnified(t *testing.T) {
	h := mTestHarness(t)
	ctx := context.Background()
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	upmon := repository.NewUpstreamMonitorRepository(h.db)

	// 2026-06-10T02:00Z is 2026-06-09 22:00 in New York and 2026-06-10 10:00 in
	// Shanghai: the refresh's business day is the channel's (06-09), while the
	// browser will ask for its own local day.
	attempted := time.Date(2026, 6, 10, 2, 0, 0, 0, time.UTC)
	anchor := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	adapter := repository.NewUpMonAdminRepositoryAdapter(upmon, repository.NewUpMonAccountCostSource(nil, h.db, nil))
	svc := &service.UpMonAdminService{Repo: adapter, Now: func() time.Time { return anchor }}
	router := r14Router(t, svc)

	chID := h.mCreateChannel(t, "r14-tz-"+suffix)
	_, err := h.db.ExecContext(ctx, `UPDATE upmon_channels SET timezone='America/New_York', currency='USD' WHERE id=$1`, chID)
	require.NoError(t, err)

	store := repository.NewUpMonRefreshStore(upmon, repository.NewAccountRepository(nil, h.db, nil), nil)
	curGen, err := upmon.CurrentRefreshGeneration(ctx, chID)
	require.NoError(t, err)
	_, acquired, err := upmon.AcquireRefreshLease(ctx, chID, "r14-tz", time.Minute)
	require.NoError(t, err)
	require.True(t, acquired)
	balance, today, total := 12.5, 1.25, 9.75
	res := &service.UpMonRefreshResult{
		ChannelID: uint(chID), ChannelType: "sub2api", LeaseOwner: "r14-tz", Generation: curGen + 1, AttemptedAt: attempted,
		Balance: &service.UpMonBalanceResult{Balance: &balance, Currency: "USD", SampledAt: attempted},
		Costs:   &service.UpMonCostResult{TodayCost: &today, TotalCost: &total, Currency: "USD"},
	}
	applied, _, err := store.PersistRefresh(ctx, res, curGen+1)
	require.NoError(t, err)
	require.True(t, applied)

	// The stored row is keyed by the channel's New York business day.
	var day, tz string
	require.NoError(t, h.db.QueryRowContext(ctx, `
		SELECT to_char(business_day,'YYYY-MM-DD'), timezone FROM upmon_daily
		WHERE channel_id=$1 AND scope='channel' ORDER BY id DESC LIMIT 1`, chID).Scan(&day, &tz))
	require.Equal(t, "2026-06-09", day)
	require.Equal(t, "America/New_York", tz)

	// The browser sends its own timezone (Asia/Shanghai) and its own local day
	// for the same instant (2026-06-10) — and the June 9 value must still be
	// readable without the request timezone turning it into no_data.
	data := r14Get(t, router, fmt.Sprintf("/api/v1/admin/upstream-monitor/channels?day=2026-06-09&timezone=Asia/Shanghai"))
	items, _ := data["items"].([]any)
	var spent map[string]any
	for _, raw := range items {
		row, _ := raw.(map[string]any)
		if int64(row["id"].(float64)) == chID {
			spent, _ = row["today_spent"].(map[string]any)
			require.Equal(t, "America/New_York", row["business_timezone"])
		}
	}
	require.NotNil(t, spent, "channel %d missing from list", chID)
	require.NotNil(t, spent["value"], "a value written under New York must not become no_data for a Shanghai reader: %v", spent)
	require.Equal(t, "1.25", l10Num(t, spent["value"]))
	require.Equal(t, "USD", spent["currency"])
	require.Equal(t, "America/New_York", spent["timezone"])

	// Same contract on the overview: selected day 2026-06-09 read with Shanghai.
	ov := r14Get(t, router, "/api/v1/admin/upstream-monitor/overview?day=2026-06-09&timezone=Asia/Shanghai")
	spends, _ := ov["selected_spend"].([]any)
	found := false
	for _, raw := range spends {
		row, _ := raw.(map[string]any)
		if int64(row["channel_id"].(float64)) != chID {
			continue
		}
		found = true
		spent, _ := row["spent"].(map[string]any)
		require.NotNil(t, spent["value"], "overview selected day must resolve the channel-tz row: %v", spent)
		require.Equal(t, "1.25", l10Num(t, spent["value"]))
		require.Equal(t, "America/New_York", spent["timezone"])
	}
	require.True(t, found, "channel %d missing from overview selected_spend", chID)
}
