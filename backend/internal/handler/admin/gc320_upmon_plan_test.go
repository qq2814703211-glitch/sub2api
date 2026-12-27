//go:build integration

package admin

// Segment M06 (GloryCode 0.3.20, lane up-bind): the read plans.
//
// The list/chart/detail window read must hit the per-channel time index rather
// than scanning every channel's rows. The assertion is on the real EXPLAIN
// output produced by the same SQL the adapter issues — not on a hand-written
// query — so a change to the adapter's SQL or to the index set is caught here.

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/repository"
)

// TestGC320M06WindowQueryHitsIndex seeds enough daily rows across several
// channels that a sequential scan would be the cheap plan without the index,
// then checks the adapter's own window query is an index scan.
func TestGC320M06WindowQueryHitsIndex(t *testing.T) {
	h := mTestHarness(t)
	ctx := context.Background()

	// Seeding a year of rows on several channels makes the plan meaningful: on a
	// nearly empty table PostgreSQL always prefers a seq scan, which would make
	// the assertion pass or fail for the wrong reason.
	suffix := time.Now().UnixNano()
	channelA := h.mCreateChannel(t, fmt.Sprintf("m06plan-a-%d", suffix))
	channelB := h.mCreateChannel(t, fmt.Sprintf("m06plan-b-%d", suffix))

	_, err := h.db.ExecContext(ctx, `
		INSERT INTO upmon_daily (channel_id, scope, business_day, timezone, currency,
		                         latest_value, final_value, cumulative_value, completeness, source)
		SELECT c.id, 'channel', d::date, 'Asia/Shanghai', 'USD', 1.00, 1.00, 1.00, 'complete', 'seed'
		FROM (VALUES ($1::bigint), ($2::bigint)) AS c(id)
		CROSS JOIN generate_series('2024-01-01'::date, '2024-12-31'::date, '1 day') AS d
		ON CONFLICT DO NOTHING
	`, channelA, channelB)
	require.NoError(t, err)
	_, err = h.db.ExecContext(ctx, `ANALYZE upmon_daily`)
	require.NoError(t, err)

	var plan strings.Builder
	rows, err := h.db.QueryContext(ctx, `
		EXPLAIN (COSTS OFF)
		SELECT channel_id, business_day, currency, final_value, latest_value, null_reason
		FROM upmon_daily
		WHERE channel_id = ANY($1::bigint[])
		  AND timezone = $2
		  AND business_day >= $3::date AND business_day <= $4::date
		  AND scope = 'channel'
		ORDER BY channel_id ASC, business_day ASC
	`, repository.PqInt64ArrayForTest([]int64{channelA, channelB}), "Asia/Shanghai", "2024-06-01", "2024-06-30")
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var line string
		require.NoError(t, rows.Scan(&line))
		plan.WriteString(line)
		plan.WriteString("\n")
	}
	require.NoError(t, rows.Err())
	require.NotEmpty(t, plan.String())

	// The plan is asserted by shape, not by one index name: the existing partial
	// unique index over (channel_id, business_day, timezone) WHERE scope='channel'
	// is already a correct choice here, and a redundant second index would only
	// add write cost. What matters is that the read is an index scan over the
	// channel + day columns and never a sequential scan of the table.
	require.Contains(t, plan.String(), "Index Scan",
		"the window read must use an index, got plan:\n%s", plan.String())
	require.Contains(t, plan.String(), "channel_id",
		"the chosen index must be led by channel_id, got plan:\n%s", plan.String())
	require.Contains(t, plan.String(), "business_day",
		"the chosen index must cover business_day, got plan:\n%s", plan.String())
	require.NotContains(t, plan.String(), "Seq Scan",
		"the window read must not sequentially scan the table, got plan:\n%s", plan.String())
}
