package repository

import (
	"context"
	"database/sql"
	"math"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
	"github.com/shopspring/decimal"
)

// Match requested days to the account's binding intervals, then look up each
// distinct Key once per account and day. Keep missing Key rows in the result
// so a day can fall back when any of its Keys is missing a debit.
const accountDailyKeyCostsSQL = `
WITH bindings AS MATERIALIZED (
	SELECT b.account_id, b.channel_id, b.remote_key_id, b.started_at, b.ended_at,
	       c.type, btrim(c.timezone) AS channel_timezone, k.status AS key_status
	FROM upmon_bindings b
	JOIN accounts a ON a.id = b.account_id AND a.deleted_at IS NULL AND a.type IN ($7, $8)
	JOIN upmon_channels c ON c.id = b.channel_id
	LEFT JOIN upmon_remote_keys k ON k.id = b.remote_key_id AND k.channel_id = b.channel_id
	WHERE b.account_id = ANY($1::bigint[]) AND b.remote_key_id IS NOT NULL
	  AND b.started_at < LEAST($3::timestamptz, $6::timestamptz)
	  AND (b.ended_at IS NULL OR (b.ended_at > $2::timestamptz AND b.ended_at > b.started_at))
), key_days AS (
	SELECT b.account_id, b.channel_id, b.remote_key_id, b.type, b.channel_timezone, r.business_day,
	       BOOL_AND(r.day_end <= $6 OR COALESCE(b.key_status = 'active', false) OR b.ended_at IS NOT NULL) AS key_available
	FROM unnest($4::date[], $5::timestamptz[], $9::timestamptz[]) AS r(business_day, day_start, day_end)
	JOIN bindings b ON b.started_at < LEAST(r.day_end, $6)
	  AND (b.ended_at IS NULL OR b.ended_at > r.day_start)
	WHERE r.day_start >= COALESCE((SELECT retained_from FROM usage_key_daily_state WHERE id = 1), '-infinity')
	GROUP BY b.account_id, b.channel_id, b.remote_key_id, b.type, b.channel_timezone, r.business_day
)
SELECT kd.account_id, TO_CHAR(kd.business_day, 'YYYY-MM-DD'), kd.channel_timezone, kd.type,
       COALESCE(kd.remote_key_id, 0), d.currency, d.source, COALESCE(d.final_value, d.latest_value)::text
FROM key_days kd
LEFT JOIN LATERAL (
	SELECT currency, source, final_value, latest_value
	FROM upmon_daily d
	WHERE kd.key_available AND d.channel_id = kd.channel_id AND d.scope = 'remote_key'
	  AND d.remote_key_id = kd.remote_key_id AND d.business_day = kd.business_day
	  AND d.timezone = kd.channel_timezone AND d.completeness IN ('complete', 'partial') AND btrim(d.null_reason) = ''
	LIMIT 1
) d ON true
`

type accountKeyCostDay struct {
	start, end time.Time
}

// accountKeyCostDays only admits a range with complete site calendar-day
// boundaries. It passes exact instants to the binding query across DST.
func accountKeyCostDays(start, end, now time.Time) ([]string, []time.Time, []time.Time) {
	loc := timezone.Location()
	date, err := time.Parse(time.DateOnly, service.GroupUsageDate(start))
	if err != nil || !start.Before(end) || !start.Before(now) {
		return nil, nil, nil
	}
	endDate, err := time.Parse(time.DateOnly, service.GroupUsageDate(end))
	if err != nil || !start.Equal(service.UpMonBusinessDayStart(date, loc)) || !end.Equal(service.UpMonBusinessDayStart(endDate, loc)) {
		return nil, nil, nil
	}
	var days []string
	var starts, ends []time.Time
	for day := date; day.Before(endDate); day = day.AddDate(0, 0, 1) {
		dayStart := service.UpMonBusinessDayStart(day, loc)
		if !dayStart.Before(now) {
			break
		}
		dayEnd := service.UpMonBusinessDayStart(day.AddDate(0, 0, 1), loc)
		if !dayStart.Before(dayEnd) {
			continue
		}
		days = append(days, day.Format(time.DateOnly))
		starts = append(starts, dayStart)
		ends = append(ends, dayEnd)
	}
	return days, starts, ends
}

// GetAccountDailyKeyCostsBatch supplies the admin account report only. An
// absent account/day keeps the historical per-request cost, while zero is a
// recorded Key debit. Costs sum in decimal before converting to the API type.
func (r *usageLogRepository) GetAccountDailyKeyCostsBatch(ctx context.Context, accountIDs []int64, start, end time.Time) (map[int64]map[string]usagestats.AccountDayKeyCost, error) {
	result := make(map[int64]map[string]usagestats.AccountDayKeyCost)
	if len(accountIDs) == 0 {
		return result, nil
	}
	now := time.Now()
	days, starts, ends := accountKeyCostDays(start, end, now)
	if len(days) == 0 {
		return result, nil
	}
	ranges := make(map[string]accountKeyCostDay, len(days))
	for i, day := range days {
		ranges[day] = accountKeyCostDay{start: starts[i], end: ends[i]}
	}
	rows, err := r.sql.QueryContext(ctx, accountDailyKeyCostsSQL, pq.Array(accountIDs), start, end,
		pq.Array(days), pq.Array(starts), now, service.AccountTypeAPIKey, service.AccountTypeUpstream, pq.Array(ends))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	type accountDay struct {
		accountID int64
		day       string
	}
	type aggregate struct {
		amount    decimal.Decimal
		estimated bool
		missing   bool
	}
	totals := make(map[accountDay]aggregate)
	locations := make(map[string]*time.Location)
	for rows.Next() {
		var id accountDay
		var keyID int64
		var tzName, channelType string
		var currency, source, amount sql.NullString
		if err := rows.Scan(&id.accountID, &id.day, &tzName, &channelType, &keyID, &currency, &source, &amount); err != nil {
			return nil, err
		}
		total := totals[id]
		if total.missing {
			continue
		}
		loc, known := locations[tzName]
		if !known {
			// Local is host-dependent and cannot prove the upstream day boundary.
			if tzName != "Local" {
				loc, _ = loadUpmonLocation(tzName)
			}
			locations[tzName] = loc
		}
		value, estimated, valid := accountDailyKeyDebit(keyID, channelType, currency.String, source.String, amount.String)
		day := ranges[id.day]
		if !valid || loc == nil || !upmonProfitMatchesNaturalDay(id.day, loc, day.start, day.end) {
			total.missing = true
		} else {
			total.amount = total.amount.Add(value)
			total.estimated = total.estimated || estimated
		}
		totals[id] = total
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	for id, total := range totals {
		if total.missing {
			continue
		}
		value := total.amount.InexactFloat64()
		if math.IsInf(value, 0) {
			continue
		}
		if result[id.accountID] == nil {
			result[id.accountID] = make(map[string]usagestats.AccountDayKeyCost)
		}
		result[id.accountID][id.day] = usagestats.AccountDayKeyCost{Amount: value, Estimated: total.estimated}
	}
	return result, nil
}

func accountDailyKeyDebit(keyID int64, channelType, currency, source, amount string) (decimal.Decimal, bool, bool) {
	if keyID <= 0 || !strings.EqualFold(currency, "USD") || source == UpmonDailySourceRefreshUnverified ||
		(channelType == string(service.UpMonTypeSub2API) && source == upmonRefreshSource) {
		return decimal.Zero, false, false
	}
	value, err := decimal.NewFromString(amount)
	if err != nil || value.IsNegative() {
		return decimal.Zero, false, false
	}
	basis, estimated := (service.UpMonProfitCost{KeyID: keyID, Amount: value, Source: source}).CostBasis()
	return value, estimated, basis != ""
}
