package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/lib/pq"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

type upmonProfitDay struct {
	label      string
	start, end time.Time
}

type upmonProfitBindingRow struct {
	service.UpMonProfitBinding
	start time.Time
	end   sql.NullTime
}

type upmonProfitChannelRow struct {
	service.UpMonProfitChannel
	timezone string
}

func upmonProfitDays(start, end time.Time) ([]upmonProfitDay, error) {
	loc := start.Location()
	year, month, day := start.Date()
	date := time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
	var days []upmonProfitDay
	for first := start; first.Before(end); {
		nextDate := date.AddDate(0, 0, 1)
		next := service.UpMonBusinessDayStart(nextDate, loc).In(loc)
		if next.After(end) || len(days) >= service.UpMonBillingMaxDays {
			return nil, errors.New("upmon daily profit: invalid day range")
		}
		// An offset change can skip an entire civil date.
		if first.Before(next) {
			days = append(days, upmonProfitDay{label: date.Format(upmonDayLayout), start: first, end: next})
		}
		date, first = nextDate, next
	}
	return days, nil
}

// readUpmonProfitInputs reads only the days being published, under the same
// snapshot used to check the usage revisions and bill versions. A correction
// to the upstream bill can reuse the site's attributed daily totals.
func readUpmonProfitInputs(ctx context.Context, tx *sql.Tx, days []upmonProfitDay, out map[string]*service.UpMonDailyProfitData, missing []upmonProfitDay) error {
	var bindings []upmonProfitBindingRow
	if err := readUpmonProfitRows(ctx, tx, &bindings, "bindings", upmonDailyProfitBindingsSQL, func(rows *sql.Rows, row *upmonProfitBindingRow) error {
		if err := rows.Scan(&row.ID, &row.AccountID, &row.ChannelID, &row.GroupID, &row.KeyID, &row.Active, &row.start, &row.end, &row.NonKeyAccount); err != nil {
			return err
		}
		row.start, row.end.Time = row.start.UTC(), row.end.Time.UTC()
		return nil
	}); err != nil {
		return err
	}
	// Sparse misses must not scan the intervening cached days.
	for len(missing) != 0 {
		n := 1
		for n < len(missing) && missing[n-1].end.Equal(missing[n].start) {
			n++
		}
		if err := readUpmonProfitSpends(ctx, tx, missing[:n], out); err != nil {
			return err
		}
		missing = missing[n:]
	}
	for _, day := range days {
		data := out[day.label]
		data.Bindings = upmonProfitBindingsForDay(bindings, day, data.Spends)
	}
	return readUpmonProfitCosts(ctx, tx, days, out)
}

func readUpmonProfitSpends(ctx context.Context, tx *sql.Tx, days []upmonProfitDay, out map[string]*service.UpMonDailyProfitData) error {
	bounds := make([]string, len(days))
	for i, day := range days {
		bounds[i] = day.start.UTC().Format(time.RFC3339Nano)
	}
	rows, err := tx.QueryContext(ctx, upmonDailyProfitSpendSQL, days[0].start, days[len(days)-1].end, pq.Array(bounds))
	if err != nil {
		return fmt.Errorf("upmon daily profit: query usage: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var i int
		var row service.UpMonProfitSpend
		if err := rows.Scan(&i, &row.BindingID, &row.Inferred, &row.Amount); err != nil {
			return fmt.Errorf("upmon daily profit: scan usage: %w", err)
		}
		data := out[days[i-1].label]
		data.Spends = append(data.Spends, row)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("upmon daily profit: read usage: %w", err)
	}
	// Sort the small set of bucket totals after PostgreSQL aggregates the logs.
	for _, day := range days {
		spends := out[day.label].Spends
		sort.Slice(spends, func(i, j int) bool {
			if spends[i].BindingID == spends[j].BindingID {
				return !spends[i].Inferred && spends[j].Inferred
			}
			return spends[i].BindingID < spends[j].BindingID
		})
	}
	return nil
}

// Keep intersecting bindings and those referenced by the day's charges. An
// active binding with the same dimensions can also display referenced history.
func upmonProfitBindingsForDay(bindings []upmonProfitBindingRow, day upmonProfitDay, spends []service.UpMonProfitSpend) []service.UpMonProfitBinding {
	type attribution struct{ account, channel, group, key int64 }
	used := make(map[int64]bool, len(spends))
	for _, spend := range spends {
		used[spend.BindingID] = true
	}
	successors := make(map[attribution]bool)
	for _, b := range bindings {
		if used[b.ID] {
			successors[attribution{b.AccountID, b.ChannelID, b.GroupID, b.KeyID}] = true
		}
	}
	var out []service.UpMonProfitBinding
	for _, b := range bindings {
		overlaps := b.start.Before(day.end) && (!b.end.Valid || (b.end.Time.After(day.start) && b.end.Time.After(b.start)))
		if overlaps || used[b.ID] || (b.Active && successors[attribution{b.AccountID, b.ChannelID, b.GroupID, b.KeyID}]) {
			out = append(out, b.UpMonProfitBinding)
		}
	}
	return out
}

func readUpmonProfitCosts(ctx context.Context, tx *sql.Tx, days []upmonProfitDay, out map[string]*service.UpMonDailyProfitData) error {
	var channelRows []upmonProfitChannelRow
	if err := readUpmonProfitRows(ctx, tx, &channelRows, "channels", "SELECT id, type, timezone FROM upmon_channels ORDER BY id", func(rows *sql.Rows, row *upmonProfitChannelRow) error {
		return rows.Scan(&row.ID, &row.Kind, &row.timezone)
	}); err != nil {
		return err
	}
	var groups []service.UpMonProfitGroup
	if err := readUpmonProfitRows(ctx, tx, &groups, "groups", "SELECT id, channel_id FROM upmon_groups ORDER BY id", func(rows *sql.Rows, row *service.UpMonProfitGroup) error {
		return rows.Scan(&row.ID, &row.ChannelID)
	}); err != nil {
		return err
	}
	var eligibleDays []string
	var eligibleChannels []int64
	var currentTimezones, legacyChannelTimezones, legacyKeyTimezones []string
	var channels []service.UpMonProfitChannel
	for _, row := range channelRows {
		channels = append(channels, row.UpMonProfitChannel)
		current, loc := service.UpMonChannelBusinessTimezone(row.timezone)
		for _, day := range days {
			legacyChannel, legacyKey, matches := upmonDailyProfitCostTimezones(day.label, row.timezone, current, loc, day.start, day.end)
			if !matches {
				out[day.label].MismatchedChannels[row.ID] = true
				continue
			}
			eligibleDays = append(eligibleDays, day.label)
			eligibleChannels = append(eligibleChannels, row.ID)
			currentTimezones = append(currentTimezones, current)
			legacyChannelTimezones = append(legacyChannelTimezones, legacyChannel)
			legacyKeyTimezones = append(legacyKeyTimezones, legacyKey)
		}
	}
	for _, data := range out {
		data.Channels, data.Groups = channels, groups
	}
	if len(eligibleDays) == 0 {
		return nil
	}
	rows, err := tx.QueryContext(ctx, upmonDailyProfitCostSQL,
		days[0].label, days[len(days)-1].label, pq.Array(eligibleDays), pq.Array(eligibleChannels), pq.Array(currentTimezones),
		pq.Array(legacyChannelTimezones), pq.Array(legacyKeyTimezones), UpmonDailySourceRefreshUnverified)
	if err != nil {
		return fmt.Errorf("upmon daily profit: query upstream cost: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var day string
		var row service.UpMonProfitCost
		if err := rows.Scan(&day, &row.ChannelID, &row.KeyID, &row.Amount, &row.Currency, &row.Source, &row.Partial, &row.Unverified); err != nil {
			return fmt.Errorf("upmon daily profit: scan upstream cost: %w", err)
		}
		data := out[day]
		data.Costs = append(data.Costs, row)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("upmon daily profit: read upstream cost: %w", err)
	}
	return nil
}
