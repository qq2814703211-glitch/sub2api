package repository

import (
	"database/sql"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestUpmonProfitSnapshotExpiry(t *testing.T) {
	start := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	day := upmonProfitDay{label: "2026-12-25", start: start, end: start.AddDate(0, 0, 1)}
	row := upmonProfitSnapshot{day: day, interval: 5 * time.Minute, snapshotAt: sql.NullTime{Time: start, Valid: true}}
	var point service.UpMonBillingSeriesPoint
	row.stamp(&point)
	require.Equal(t, start.Add(5*time.Minute), *point.ExpiresAt)
	row.snapshotAt.Time = day.end.Add(-time.Minute)
	row.stamp(&point)
	require.Equal(t, day.end, *point.ExpiresAt)
	row.closed = true
	var history service.UpMonBillingSeriesPoint
	row.stamp(&history)
	require.Equal(t, row.snapshotAt.Time, *history.SnapshotAt)
	require.Nil(t, history.ExpiresAt)
}
