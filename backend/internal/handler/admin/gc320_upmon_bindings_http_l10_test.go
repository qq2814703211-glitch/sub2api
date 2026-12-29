//go:build integration

package admin

// L10 acceptance (GloryCode 0.3.20, lane up-bind-fix): the admin bindings
// picture seen through the real handler, with the real account repository
// injected through the exported cost contract (not a stub returning amounts).
//
// Previously the admin harness constructed NewAccountRepository(...) and then
// discarded it (accountRepo left nil at the adapter), so an HTTP response for a
// non-empty binding always had null local costs and could not show a same-day
// rebind mis-attribution. This test wires the real constructor and asserts the
// amounts read back over HTTP.
//
// Run:
//   go test -tags=integration -p 1 -count=1 -v -run '^TestGC320M07' ./internal/handler/admin

import (
	"context"
	"database/sql"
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

func TestGC320M07BindingsHTTPReadsRealLocalCosts(t *testing.T) {
	h := mTestHarness(t)
	ctx := context.Background()
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())

	upmon := repository.NewUpstreamMonitorRepository(h.db)
	client := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, h.db)))
	accounts := repository.NewAdminAccountRepository(client, h.db, nil)
	require.NotNil(t, accounts, "the real account repository must be constructible")
	costSource := repository.NewUpMonAccountCostSource(client, h.db, nil)
	require.NotNil(t, costSource)

	anchor := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	day := "2026-06-10"

	adapter := repository.NewUpMonAdminRepositoryAdapter(upmon, costSource)
	// The handler's "today" is pinned to the scenario day so the today column
	// and the selected day describe the same scenario consistently.
	svc := &service.UpMonAdminService{Repo: adapter, Now: func() time.Time { return anchor.Add(2 * time.Hour) }}
	gin.SetMode(gin.TestMode)
	router := gin.New()
	group := router.Group("/api/v1/admin")
	RegisterUpstreamMonitorRoutes(group, NewUpstreamMonitorHandler(svc))
	do := func(method, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	channelID := h.mCreateChannel(t, "m07-"+suffix)
	channel, err := upmon.GetChannel(ctx, channelID)
	require.NoError(t, err)
	groupA := l10CreateGroup(t, upmon, channelID, "m07-a-"+suffix, "0.25")
	groupB := l10CreateGroup(t, upmon, channelID, "m07-b-"+suffix, "0.75")
	accountID := l10CreateAccount(t, client, "m07-acct-"+suffix)

	// users / groups / api_keys rows for a real usage_logs row
	var userID int64
	require.NoError(t, h.db.QueryRowContext(ctx,
		`INSERT INTO users (email, password_hash) VALUES ($1, 'x') RETURNING id`, "m07-"+suffix+"@test.local").Scan(&userID))
	var usageGroupID int64
	require.NoError(t, h.db.QueryRowContext(ctx,
		`INSERT INTO groups (name) VALUES ($1) RETURNING id`, "m07-g-"+suffix).Scan(&usageGroupID))
	var apiKeyID int64
	require.NoError(t, h.db.QueryRowContext(ctx,
		`INSERT INTO api_keys (user_id, key, name, group_id) VALUES ($1, $2, 'm07', $3) RETURNING id`,
		userID, "sk-m07-"+suffix, usageGroupID).Scan(&apiKeyID))

	// bind to A, move its interval to 10:00-12:00, record 0.50
	repoAdapterAccount := accounts
	loaded := l10LoadAccount(t, repoAdapterAccount, accountID)
	require.NoError(t, repoAdapterAccount.UpdateWithAccountBillingSettings(ctx, loaded, service.AccountBillingSettingsUpdate{
		Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{
			GroupID: groupA.ID, Revision: groupA.Revision,
		}},
	}))
	aBindingID, aGroupID := l10ActiveBinding(t, h.db, accountID)
	require.Equal(t, groupA.ID, aGroupID)
	_, err = h.db.ExecContext(ctx, `UPDATE upmon_bindings SET started_at=$2 WHERE id=$1`, aBindingID, anchor.Add(-2*time.Hour))
	require.NoError(t, err)
	l10InsertUsage(t, h.db, userID, apiKeyID, accountID, "m07-a-"+suffix, 0.25, anchor.Add(-1*time.Hour))

	// rebind to B at 12:00, record 1.50
	loaded = l10LoadAccount(t, repoAdapterAccount, accountID)
	require.NoError(t, repoAdapterAccount.UpdateWithAccountBillingSettings(ctx, loaded, service.AccountBillingSettingsUpdate{
		Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{
			GroupID: groupB.ID, Revision: groupB.Revision,
		}},
	}))
	bBindingID, bGroupID := l10ActiveBinding(t, h.db, accountID)
	require.Equal(t, groupB.ID, bGroupID)
	_, err = h.db.ExecContext(ctx, `UPDATE upmon_bindings SET ended_at=$2 WHERE id=$1`, aBindingID, anchor)
	require.NoError(t, err)
	_, err = h.db.ExecContext(ctx, `UPDATE upmon_bindings SET started_at=$2 WHERE id=$1`, bBindingID, anchor)
	require.NoError(t, err)
	l10InsertUsage(t, h.db, userID, apiKeyID, accountID, "m07-b-"+suffix, 0.75, anchor.Add(1*time.Hour))

	// Over HTTP, read the bindings picture for that day with the default account history.
	path := fmt.Sprintf("/api/v1/admin/upstream-monitor/channels/%d/bindings?day=%s&timezone=UTC", channel.ID, day)
	rec := do(http.MethodGet, path)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	payload := mDecode(t, rec)
	data, _ := payload["data"].(map[string]any)
	rows, _ := data["rows"].([]any)
	require.Len(t, rows, 1, "one active binding (group B): %s", rec.Body.String())
	row, _ := rows[0].(map[string]any)
	require.EqualValues(t, groupB.ID, row["group_id"])
	require.Equal(t, "1.5", l10Num(t, row["today_local_cost"]), "today cost of B must be only B's 1.50")
	require.Equal(t, "1.5", l10Num(t, row["selected_local_cost"]), "selected-day cost of B must be only B's 1.50")
	require.Equal(t, "1.5", l10Num(t, row["total_local_cost"]), "total cost of B is its own interval")
	require.Equal(t, "2026-06-10", data["selected_day"])

	history, _ := data["history"].([]any)
	require.Len(t, history, 1, "history must carry the closed A interval: %s", rec.Body.String())
	hist, _ := history[0].(map[string]any)
	require.EqualValues(t, groupA.ID, hist["group_id"])
	require.Equal(t, "0.5", l10Num(t, hist["local_cost"]), "closed A keeps its own 0.50")
	require.NotContains(t, data, "account_history_omitted")
	require.Equal(t, "2", l10Num(t, row["account_total_cost"]))

	t.Run("account_history=true", func(t *testing.T) {
		rec := do(http.MethodGet, path+"&account_history=true")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, data, mDecode(t, rec)["data"])
	})
	t.Run("account_history=false", func(t *testing.T) {
		rec := do(http.MethodGet, path+"&account_history=false")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		limited := mDecode(t, rec)["data"].(map[string]any)
		require.Equal(t, true, limited["account_history_omitted"])
		limitedRows := limited["rows"].([]any)
		require.Len(t, limitedRows, 1)
		limitedRow := limitedRows[0].(map[string]any)
		require.Contains(t, limitedRow, "account_total_cost")
		require.Nil(t, limitedRow["account_total_cost"])
		require.NotContains(t, limitedRow, "account_total_null_reason")

		delete(limited, "account_history_omitted")
		limitedRow["account_total_cost"] = row["account_total_cost"]
		require.Equal(t, data, limited)
	})
	t.Run("invalid account_history", func(t *testing.T) {
		rec := do(http.MethodGet, path+"&account_history=invalid")
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		require.Equal(t, "invalid account_history", mDecode(t, rec)["message"])
	})

	// A window with no requests is null with a reason, never 0.
	rec = do(http.MethodGet, fmt.Sprintf("/api/v1/admin/upstream-monitor/channels/%d/bindings?day=%s&timezone=UTC", channel.ID, "2026-06-11"))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	empty := mDecode(t, rec)
	emptyData, _ := empty["data"].(map[string]any)
	emptyRows, _ := emptyData["rows"].([]any)
	require.Len(t, emptyRows, 1)
	emptyRow, _ := emptyRows[0].(map[string]any)
	// Today is pinned to 2026-06-10 in this test, so today still reports B's
	// 1.50 while the selected day (2026-06-11) has no requests at all and must
	// be null with a reason rather than 0.
	require.Nil(t, emptyRow["selected_local_cost"], "a selected day with no requests is null, not 0: %s", rec.Body.String())
	require.Equal(t, "1.5", l10Num(t, emptyRow["today_local_cost"]))
	require.NotEmpty(t, emptyRow["local_null_reason"])
}

// ---------------------------------------------------------------------------
// L10 fixtures
// ---------------------------------------------------------------------------

func l10CreateGroup(t *testing.T, repo *repository.UpstreamMonitorRepository, channelID int64, name, ratio string) *repository.UpmonGroup {
	t.Helper()
	ctx := context.Background()
	d := decimalRequire(t, ratio)
	remoteID := time.Now().UnixNano()
	g, err := repo.UpsertRemoteGroup(ctx, repository.UpmonGroupUpsert{
		ChannelID: channelID, RemoteGroupID: &remoteID, Name: name, Description: name,
		RawRatio: &d, EffectiveBaseRatio: &d, RateSource: repository.UpmonRateSourceImportSnapshot,
		ObservedAt: time.Now().UTC(), SourceSystem: "upstream_ops",
	})
	require.NoError(t, err)
	g, err = repo.SetGroupPinned(ctx, g.ID, true, nil)
	require.NoError(t, err)
	return g
}

func l10CreateAccount(t *testing.T, client *dbent.Client, name string) int64 {
	t.Helper()
	created, err := client.Account.Create().
		SetName(name).
		SetPlatform(service.PlatformAnthropic).
		SetType(service.AccountTypeAPIKey).
		SetStatus(service.StatusActive).
		SetSchedulable(true).
		SetConcurrency(3).
		SetPriority(50).
		SetRateMultiplier(1.0).
		SetCredentials(map[string]any{"api_key": "sk-m07-" + name, "base_url": "https://relay.example.test"}).
		Save(context.Background())
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = mShared.db.ExecContext(context.Background(), "DELETE FROM scheduler_outbox WHERE account_id = $1", created.ID)
		_, _ = mShared.db.ExecContext(context.Background(), "DELETE FROM accounts WHERE id = $1", created.ID)
	})
	return created.ID
}

func l10LoadAccount(t *testing.T, repo interface {
	GetByID(context.Context, int64) (*service.Account, error)
}, accountID int64) *service.Account {
	t.Helper()
	acc, err := repo.GetByID(context.Background(), accountID)
	require.NoError(t, err)
	require.NotNil(t, acc)
	return acc
}

func l10ActiveBinding(t *testing.T, db *sql.DB, accountID int64) (int64, int64) {
	t.Helper()
	var bindingID, groupID int64
	require.NoError(t, db.QueryRowContext(context.Background(),
		`SELECT id, group_id FROM upmon_bindings WHERE account_id=$1 AND ended_at IS NULL`, accountID).
		Scan(&bindingID, &groupID))
	return bindingID, groupID
}

func l10InsertUsage(t *testing.T, db *sql.DB, userID, apiKeyID, accountID int64, requestID string, rate float64, at time.Time) {
	t.Helper()
	_, err := db.ExecContext(context.Background(), `
		INSERT INTO usage_logs (user_id, api_key_id, account_id, request_id, model, input_tokens, output_tokens,
			total_cost, actual_cost, rate_multiplier, account_rate_multiplier, account_stats_cost, created_at)
		VALUES ($1,$2,$3,$4,'claude-sonnet',1000,1000, 2, 2, 1, $5, 2, $6)
	`, userID, apiKeyID, accountID, requestID, rate, at)
	require.NoError(t, err)
}

func decimalRequire(t *testing.T, raw string) decimal.Decimal {
	t.Helper()
	d, err := decimal.NewFromString(raw)
	require.NoError(t, err)
	return d
}

func l10Num(t *testing.T, v any) string {
	t.Helper()
	switch typed := v.(type) {
	case string:
		return typed
	case float64:
		return fmt.Sprintf("%g", typed)
	default:
		t.Fatalf("unexpected numeric JSON value %T=%v", v, v)
		return ""
	}
}

// TestGC320M07CrossChannelRebind covers the same account rebinding from channel
// A to channel B on the same day. Both channels are real rows and both are read
// back over HTTP: A must have no active row and keep its closed history at
// 0.50, B must carry only its own 1.50 for today / selected day / total, and a
// day without requests must be null with a reason rather than 0. Binding
// windows come from the database clock (the production bind path), not from a
// manual UPDATE of started_at/ended_at.
func TestGC320M07CrossChannelRebind(t *testing.T) {
	h := mTestHarness(t)
	ctx := context.Background()
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())

	upmon := repository.NewUpstreamMonitorRepository(h.db)
	client := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, h.db)))
	accounts := repository.NewAdminAccountRepository(client, h.db, nil)
	costSource := repository.NewUpMonAccountCostSource(client, h.db, nil)
	require.NotNil(t, costSource)

	adapter := repository.NewUpMonAdminRepositoryAdapter(upmon, costSource)
	svc := &service.UpMonAdminService{Repo: adapter, Now: time.Now}
	gin.SetMode(gin.TestMode)
	router := gin.New()
	group := router.Group("/api/v1/admin")
	RegisterUpstreamMonitorRoutes(group, NewUpstreamMonitorHandler(svc))
	do := func(method, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	channelA := h.mCreateChannel(t, "m07chA-"+suffix)
	channelB := h.mCreateChannel(t, "m07chB-"+suffix)
	groupA := l10CreateGroup(t, upmon, channelA, "m07-shared-"+suffix, "0.25")
	groupB := l10CreateGroup(t, upmon, channelB, "m07-shared-"+suffix, "0.75")
	accountID := l10CreateAccount(t, client, "m07-xacct-"+suffix)

	var userID int64
	require.NoError(t, h.db.QueryRowContext(ctx,
		`INSERT INTO users (email, password_hash) VALUES ($1, 'x') RETURNING id`, "m07-x-"+suffix+"@test.local").Scan(&userID))
	var usageGroupID int64
	require.NoError(t, h.db.QueryRowContext(ctx,
		`INSERT INTO groups (name) VALUES ($1) RETURNING id`, "m07-xg-"+suffix).Scan(&usageGroupID))
	var apiKeyID int64
	require.NoError(t, h.db.QueryRowContext(ctx,
		`INSERT INTO api_keys (user_id, key, name, group_id) VALUES ($1, $2, 'm07x', $3) RETURNING id`,
		userID, "sk-m07x-"+suffix, usageGroupID).Scan(&apiKeyID))

	// 1) Bind to channel A's group; the account rate becomes 0.25.
	loaded := l10LoadAccount(t, accounts, accountID)
	require.NoError(t, accounts.UpdateWithAccountBillingSettings(ctx, loaded, service.AccountBillingSettingsUpdate{
		Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{
			GroupID: groupA.ID, Revision: groupA.Revision,
		}},
	}))
	aBindingID, aGroupID := l10ActiveBinding(t, h.db, accountID)
	require.Equal(t, groupA.ID, aGroupID)

	// A request priced while bound to A: base 2 x 0.25 = 0.50, created by the
	// database clock so it sits inside A's own [started_at, ended_at) window.
	l10InsertUsageDBClock(t, h.db, userID, apiKeyID, accountID, "m07x-a-"+suffix, 0.25)

	// 2) Rebind the same account to channel B's group (production path closes A).
	loaded = l10LoadAccount(t, accounts, accountID)
	require.NoError(t, accounts.UpdateWithAccountBillingSettings(ctx, loaded, service.AccountBillingSettingsUpdate{
		Binding: &service.UpstreamMonitorBindingUpdate{Target: &service.UpstreamMonitorBindingTarget{
			GroupID: groupB.ID, Revision: groupB.Revision,
		}},
	}))
	bBindingID, bGroupID := l10ActiveBinding(t, h.db, accountID)
	require.Equal(t, groupB.ID, bGroupID)
	require.NotEqual(t, aBindingID, bBindingID)

	// A request priced while bound to B: base 2 x 0.75 = 1.50.
	l10InsertUsageDBClock(t, h.db, userID, apiKeyID, accountID, "m07x-b-"+suffix, 0.75)

	// Both mCreateChannel fixtures use Asia/Shanghai business days. UTC in
	// the HTTP query describes the caller, not the day that contains the request.
	channel, err := upmon.GetChannel(ctx, channelB)
	require.NoError(t, err)
	loc, err := time.LoadLocation(channel.Timezone)
	require.NoError(t, err)
	now := time.Now().In(loc)
	day := now.Format("2006-01-02")
	otherDay := now.AddDate(0, 0, -3).Format("2006-01-02")

	// 3) Channel A: no active binding, closed history keeps its own 0.50.
	recA := do(http.MethodGet, fmt.Sprintf("/api/v1/admin/upstream-monitor/channels/%d/bindings?day=%s&timezone=UTC", channelA, day))
	require.Equal(t, http.StatusOK, recA.Code, recA.Body.String())
	payloadA := mDecode(t, recA)
	dataA, _ := payloadA["data"].(map[string]any)
	rowsA, _ := dataA["rows"].([]any)
	require.Empty(t, rowsA, "channel A must have no active binding after the rebind: %s", recA.Body.String())
	historyA, _ := dataA["history"].([]any)
	require.Len(t, historyA, 1, "channel A must keep exactly one closed interval: %s", recA.Body.String())
	histA, _ := historyA[0].(map[string]any)
	require.EqualValues(t, groupA.ID, histA["group_id"])
	require.Equal(t, "0.5", l10Num(t, histA["local_cost"]), "closed A keeps its own 0.50")
	require.NotEmpty(t, histA["ended_at"], "closed A interval must carry an ended_at")

	// 4) Channel B: one active row for group B, only B's own 1.50.
	recB := do(http.MethodGet, fmt.Sprintf("/api/v1/admin/upstream-monitor/channels/%d/bindings?day=%s&timezone=UTC", channelB, day))
	require.Equal(t, http.StatusOK, recB.Code, recB.Body.String())
	payloadB := mDecode(t, recB)
	dataB, _ := payloadB["data"].(map[string]any)
	rowsB, _ := dataB["rows"].([]any)
	require.Len(t, rowsB, 1, "channel B must have one active binding: %s", recB.Body.String())
	rowB, _ := rowsB[0].(map[string]any)
	require.EqualValues(t, groupB.ID, rowB["group_id"])
	require.Equal(t, "1.5", l10Num(t, rowB["today_local_cost"]), "B today must not include A's 0.50")
	require.Equal(t, "1.5", l10Num(t, rowB["selected_local_cost"]), "B selected day must not include A's 0.50")
	require.Equal(t, "1.5", l10Num(t, rowB["total_local_cost"]), "B total is its own interval only")

	// 5) A day without requests on B: null + reason, never 0.
	recOther := do(http.MethodGet, fmt.Sprintf("/api/v1/admin/upstream-monitor/channels/%d/bindings?day=%s&timezone=UTC", channelB, otherDay))
	require.Equal(t, http.StatusOK, recOther.Code, recOther.Body.String())
	otherData, _ := mDecode(t, recOther)["data"].(map[string]any)
	otherRows, _ := otherData["rows"].([]any)
	require.Len(t, otherRows, 1)
	otherRow, _ := otherRows[0].(map[string]any)
	require.Nil(t, otherRow["selected_local_cost"], "a day without requests is null, not 0: %s", recOther.Body.String())
	require.NotEmpty(t, otherRow["local_null_reason"])
}

// l10InsertUsageDBClock writes one usage row stamped by the database clock so it
// lands inside the binding interval the production bind path opened.
func l10InsertUsageDBClock(t *testing.T, db *sql.DB, userID, apiKeyID, accountID int64, requestID string, rate float64) {
	t.Helper()
	_, err := db.ExecContext(context.Background(), `
		INSERT INTO usage_logs (user_id, api_key_id, account_id, request_id, model, input_tokens, output_tokens,
			total_cost, actual_cost, rate_multiplier, account_rate_multiplier, account_stats_cost, created_at)
		VALUES ($1,$2,$3,$4,'claude-sonnet',1000,1000, 2, 2, 1, $5, 2, NOW())
	`, userID, apiKeyID, accountID, requestID, rate)
	require.NoError(t, err)
}
