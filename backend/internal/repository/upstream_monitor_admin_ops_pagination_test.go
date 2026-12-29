package repository

import (
	"context"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestUpMonChannelEventPagesSkipListWhenPastLastPage(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	a := NewUpMonAdminOpsAdapter(NewUpstreamMonitorRepository(db), nil)
	ctx := context.Background()
	const channelID int64 = 42

	countEvents := regexp.QuoteMeta("SELECT COUNT(*)") + `.*upmon_events.*`
	mock.ExpectQuery(countEvents + `'announcement'`).
		WithArgs(channelID).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(2))
	announcements, total, err := a.ListAnnouncementEvents(ctx, channelID, 3, 1)
	require.NoError(t, err)
	require.Equal(t, 2, total)
	require.Empty(t, announcements)

	mock.ExpectQuery(countEvents + `'rate_changed'.*IS DISTINCT FROM`).
		WithArgs(channelID).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	changes, total, err := a.ListRateChangeEvents(ctx, channelID, 1, 1, true)
	require.NoError(t, err)
	require.Zero(t, total)
	require.Empty(t, changes)
	require.NoError(t, mock.ExpectationsWereMet())
}
