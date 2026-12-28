package repository

import (
	"context"
	"errors"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"

	dbent "github.com/Wei-Shaw/sub2api/ent"
)

func TestUpMonBindingCostQueryFailure(t *testing.T) {
	for _, missing := range []bool{false, true} {
		name := "batch fails"
		if missing {
			name = "active row disappears before cost query"
		}
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			client := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, db)))
			adapter := NewUpMonAdminRepositoryAdapter(NewUpstreamMonitorRepository(db), newAccountRepositoryWithSQL(client, db, nil))
			now := time.Date(2026, 3, 15, 12, 0, 0, 0, time.UTC)
			startedAt := now.Add(-time.Hour)
			batchErr := errors.New("batch failed")
			bindingColumns := []string{"id", "account_id", "account", "group_id", "group", "key_id", "masked", "started_at", "ended_at"}

			mock.ExpectQuery("SELECT COALESCE[(]timezone").WillReturnRows(sqlmock.NewRows([]string{"timezone"}).AddRow("UTC"))
			mock.ExpectQuery("SELECT COALESCE[(]currency").WillReturnRows(sqlmock.NewRows([]string{"currency"}).AddRow("USD"))
			mock.ExpectQuery("ORDER BY b.account_id ASC").WillReturnRows(sqlmock.NewRows(bindingColumns).
				AddRow(1, 2, "account", 3, "group", nil, "", startedAt, nil))
			costs := mock.ExpectQuery("SELECT b.id, b.started_at, cost")
			if missing {
				costs.WillReturnRows(sqlmock.NewRows([]string{"id"}))
			} else {
				costs.WillReturnError(batchErr)
			}
			mock.ExpectQuery("ORDER BY b.started_at ASC").WillReturnRows(sqlmock.NewRows(bindingColumns).
				AddRow(4, 2, "account", 3, "group", nil, "", startedAt.Add(-time.Hour), startedAt))
			mock.ExpectQuery("COUNT[(]u.id[)]").WillReturnError(batchErr)

			stats, err := adapter.ChannelBindingStats(context.Background(), 5, "UTC", "2026-03-15", now)
			require.NoError(t, err)
			require.Len(t, stats.Rows, 1)
			row := stats.Rows[0]
			require.Nil(t, row.TodayLocalCost)
			require.Nil(t, row.SelectedLocalCost)
			require.Nil(t, row.TotalLocalCost)
			require.Nil(t, row.AccountTotalCost)
			require.Equal(t, "query_failed", row.TodayLocalNullReason)
			require.Equal(t, "query_failed", row.SelectedLocalNullReason)
			require.Equal(t, "query_failed", row.TotalLocalNullReason)
			require.Equal(t, "query_failed", row.AccountTotalNullReason)
			require.Equal(t, "no_data", row.LocalNullReason)
			require.Len(t, stats.History, 1)
			require.Nil(t, stats.History[0].LocalCost)
			require.Equal(t, "query_failed", stats.History[0].LocalNullReason)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}
