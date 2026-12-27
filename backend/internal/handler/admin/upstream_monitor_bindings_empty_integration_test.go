//go:build integration

package admin

import (
	"context"
	"fmt"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// Any cost query other than a listed closed interval fails the test.
type closedBindingCosts struct {
	repository.UpMonLocalCostSource
	t         *testing.T
	channelID int64
	bindingID int64
}

func (s *closedBindingCosts) ClosedBindingCosts(_ context.Context, channelID int64) (map[int64]*decimal.Decimal, error) {
	s.t.Helper()
	require.Equal(s.t, s.channelID, channelID)
	require.NotZero(s.t, s.bindingID, "an empty channel must skip closed cost queries")
	cost := decimal.NewFromInt(2)
	return map[int64]*decimal.Decimal{s.bindingID: &cost}, nil
}

func TestUpstreamMonitorBindingsEmptyRows(t *testing.T) {
	h := mTestHarness(t)
	name := fmt.Sprintf("bindings-empty-%d", time.Now().UnixNano())
	channelID := h.mCreateChannel(t, name)
	ctx := context.Background()
	t.Cleanup(func() {
		_, err := h.db.ExecContext(ctx, "DELETE FROM upmon_channels WHERE id = $1", channelID)
		require.NoError(t, err)
	})
	upmon := repository.NewUpstreamMonitorRepository(h.db)
	costs := &closedBindingCosts{t: t, channelID: channelID}
	adapter := repository.NewUpMonAdminRepositoryAdapter(upmon, costs)
	svc := &service.UpMonAdminService{Repo: adapter}
	router := r14Router(t, svc)
	path := fmt.Sprintf("/api/v1/admin/upstream-monitor/channels/%d/bindings", channelID)
	readEmptyRows := func() map[string]any {
		t.Helper()
		data := r14Get(t, router, path)
		require.EqualValues(t, 0, data["active_account_count"])
		require.Equal(t, []any{}, data["rows"], "empty bindings must serialize as a JSON array")
		return data
	}
	require.NotContains(t, readEmptyRows(), "history")

	client := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, h.db)))
	accountID := l10CreateAccount(t, client, name)
	group := l10CreateGroup(t, upmon, channelID, name, "1")
	require.NoError(t, h.db.QueryRowContext(ctx,
		`INSERT INTO upmon_bindings (channel_id, group_id, account_id, started_at, ended_at)
		VALUES ($1, $2, $3, NOW() - INTERVAL '1 day', NOW()) RETURNING id`,
		channelID, group.ID, accountID).Scan(&costs.bindingID))
	history, ok := readEmptyRows()["history"].([]any)
	require.True(t, ok)
	require.Len(t, history, 1)
	row := history[0].(map[string]any)
	require.EqualValues(t, costs.bindingID, row["binding_id"])
	require.Equal(t, "2", l10Num(t, row["local_cost"]))
}
