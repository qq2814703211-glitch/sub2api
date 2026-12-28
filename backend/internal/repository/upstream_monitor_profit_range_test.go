package repository

import (
	"database/sql"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

func TestUpmonProfitSpendCacheTracksLedgerInputs(t *testing.T) {
	var cache upmonProfitSpendCache
	start := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	day := upmonProfitDay{label: "2026-12-25", start: start, end: start.AddDate(0, 0, 1)}
	now := day.end.Add(time.Hour)
	history := upmonProfitHistory{
		retained:     sql.NullTime{Time: start, Valid: true},
		closedBefore: sql.NullString{String: "2026-12-26", Valid: true},
		timezone:     sql.NullString{String: "UTC", Valid: true},
		enabled:      sql.NullBool{Bool: true, Valid: true},
		epoch:        sql.NullInt64{Int64: 1, Valid: true},
	}
	bindings := []upmonProfitBindingRow{{UpMonProfitBinding: service.UpMonProfitBinding{ID: 1}}}
	spends := []service.UpMonProfitSpend{{BindingID: 1, Amount: decimal.NewFromInt(9)}}
	cache.store(history, bindings, map[upmonProfitDay][]service.UpMonProfitSpend{day: spends}, now)
	days := []upmonProfitDay{day}
	loaded := cache.load(history, bindings, days, now)
	require.Equal(t, spends, loaded[day])
	loaded[day][0].BindingID = 10
	require.Equal(t, spends, cache.load(history, bindings, days, now)[day])

	changed := history
	changed.epoch.Int64++
	require.Empty(t, cache.load(changed, bindings, days, now), "historical usage change")
	changed = history
	changed.retained.Time = start.Add(time.Nanosecond)
	require.Empty(t, cache.load(changed, bindings, days, now), "retention watermark moved")
	rebound := []upmonProfitBindingRow{{UpMonProfitBinding: service.UpMonProfitBinding{ID: 1, KeyID: 2}}}
	require.Empty(t, cache.load(history, rebound, days, now), "binding attribution changed")
	require.Empty(t, cache.load(history, bindings, days, now.Add(upmonProfitCacheTTL)), "expired entries require a fresh read")

	open := upmonProfitDay{label: "2026-12-26", start: day.end, end: day.end.AddDate(0, 0, 1)}
	out := map[string]*service.UpMonDailyProfitData{day.label: {}, open.label: {}}
	cacheable := cacheableUpmonProfitSpends(history, []upmonProfitDay{day, open}, nil, out, now)
	require.Contains(t, cacheable, day, "empty closed days are cached too")
	require.NotContains(t, cacheable, open, "unclosed days always use raw data")
	history.first = sql.NullTime{Time: start.Add(-time.Second), Valid: true}
	require.Empty(t, cacheableUpmonProfitSpends(history, days, nil, out, now), "a mixed batch could begin before the retention cutoff")
	history.first.Time = start
	require.Contains(t, cacheableUpmonProfitSpends(history, days, nil, out, now), day)
}
