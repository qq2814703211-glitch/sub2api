package repository

import (
	"context"
	"database/sql/driver"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestUpMonBindingHistoryCostCache(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	key := upmonBindingCostCacheKey{channelID: 23, closed: true}
	from := time.Date(2026, 3, 10, 2, 0, 0, 0, time.UTC)
	to := from.Add(time.Hour)
	spans := []upmonBindingCostSpan{{id: 1, accountID: 7, startedAt: from, from: from, to: to}}
	policy := upmonBindingCostCachePolicy{ttl: time.Minute, closedBefore: from.AddDate(0, 0, 1)}
	const query = "SELECT cost.* FROM unnest"
	var cache upmonBindingCostCache
	expect := func(amount string) {
		mock.ExpectQuery(query).WillReturnRows(sqlmock.NewRows([]string{"bound", "account", "bound_count", "account_count"}).AddRow(amount, amount, 1, 1))
	}
	read := func() string {
		amounts, err := cache.load(ctx, db, key, spans, policy)
		require.NoError(t, err)
		require.Len(t, amounts, 1)
		return amounts[0].bound.String()
	}

	expect("1.25")
	require.Equal(t, "1.25", read())
	require.Equal(t, "1.25", read())

	// The same binding ID must miss when the effective end changes, as can
	// happen when interpreting a soft deletion from an older node.
	spans = []upmonBindingCostSpan{{id: 1, accountID: 7, startedAt: from, from: from, to: to.Add(time.Minute)}}
	mock.ExpectQuery(query).WillReturnError(errors.New("database unavailable"))
	_, err = cache.load(ctx, db, key, spans, policy)
	require.ErrorContains(t, err, "database unavailable")
	expect("2.75")
	require.Equal(t, "2.75", read())

	// Retention or a covered mutation invalidates a still fresh total.
	policy.usageEpoch++
	expect("3")
	require.Equal(t, "3", read())

	// Moving the closed-through boundary invalidates the prior aggregate.
	policy.closedBefore = policy.closedBefore.AddDate(0, 0, 1)
	expect("4")
	require.Equal(t, "4", read())
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestUpMonBindingHistoryCostCacheCoalescesReads(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	queryStarted := make(chan struct{})
	mock.ExpectQuery("SELECT cost.* FROM unnest").WithArgs(bindingCostQueryStart{queryStarted}, sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillDelayFor(40 * time.Millisecond).
		WillReturnRows(sqlmock.NewRows([]string{"bound", "account", "bound_count", "account_count"}).AddRow("4", "4", 1, 1))
	spans := []upmonBindingCostSpan{{id: 1, accountID: 7, to: time.Now().UTC()}}
	key := upmonBindingCostCacheKey{channelID: 23}
	policy := upmonBindingCostCachePolicy{ttl: time.Minute}
	var cache upmonBindingCostCache
	caller := make(chan error, 1)
	go func() {
		_, err := cache.load(context.Background(), db, key, spans, policy)
		caller <- err
	}()
	select {
	case <-queryStarted:
	case <-time.After(time.Second):
		t.Fatal("shared cost query did not start")
	}
	amounts, err := cache.load(context.Background(), db, key, spans, policy)
	require.NoError(t, err)
	require.NoError(t, <-caller)
	require.Len(t, amounts, 1)
	require.Equal(t, "4", amounts[0].bound.String())
	require.NoError(t, mock.ExpectationsWereMet())
}

type bindingCostQueryStart struct{ started chan struct{} }

func (s bindingCostQueryStart) Match(driver.Value) bool {
	close(s.started)
	return true
}
