package repository

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// UpMonAdminRepositoryAdapter adapts the upstream-monitor repository (plus the
// account repository for local cost) to service.UpMonAdminRepository.
//
// It is the only place that knows both sides' types: the HTTP layer speaks
// service types, the storage layer speaks its own rows. Keeping the adapter
// here lets the service package stay free of storage structs and the handler
// free of SQL.
//
// Two repositories are involved on purpose: the monitor repository owns what the
// upstream reported, the account repository owns this site's cost. Neither
// figure is ever derived from the other.
type UpMonAdminRepositoryAdapter struct {
	Upmon *UpstreamMonitorRepository
	// Account is the local-cost contract, not the concrete repository: the
	// admin composition (and its HTTP tests) injects the real account
	// repository through NewUpMonAccountCostSource without naming an
	// unexported type from another package.
	Account      UpMonLocalCostSource
	profitSpends upmonProfitSpendCache
}

// NewUpMonAdminRepositoryAdapter builds the adapter used by the admin routes.
func NewUpMonAdminRepositoryAdapter(upmon *UpstreamMonitorRepository, account UpMonLocalCostSource) *UpMonAdminRepositoryAdapter {
	return &UpMonAdminRepositoryAdapter{Upmon: upmon, Account: account}
}

func (a *UpMonAdminRepositoryAdapter) ListChannels(ctx context.Context) ([]service.UpMonAdminChannel, error) {
	channels, err := a.Upmon.ListChannels(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]service.UpMonAdminChannel, 0, len(channels))
	for _, ch := range channels {
		out = append(out, upMonAdminChannelFromRow(ch))
	}
	return out, nil
}

func (a *UpMonAdminRepositoryAdapter) GetChannel(ctx context.Context, id int64) (*service.UpMonAdminChannel, error) {
	ch, err := a.Upmon.GetChannel(ctx, id)
	if err != nil {
		return nil, upMonAdminError(err, "channel")
	}
	if ch == nil {
		return nil, upMonAdminNotFound("channel")
	}
	converted := upMonAdminChannelFromRow(*ch)
	return &converted, nil
}

func (a *UpMonAdminRepositoryAdapter) CreateChannel(ctx context.Context, in service.UpMonAdminChannelInput) (*service.UpMonAdminChannel, error) {
	created, err := a.Upmon.CreateChannel(ctx, UpmonChannelInput{
		Name:                       in.Name,
		DisplayName:                in.DisplayName,
		Type:                       in.Type,
		SiteURL:                    in.SiteURL,
		Username:                   in.Username,
		CredentialMode:             in.CredentialMode,
		Timezone:                   in.Timezone,
		Currency:                   in.Currency,
		SortOrder:                  in.SortOrder,
		MonitorEnabled:             in.MonitorEnabled,
		RefreshIntervalSeconds:     in.RefreshIntervalSeconds,
		Notes:                      in.Notes,
		Tags:                       in.Tags,
		BalanceThreshold:           in.BalanceThreshold,
		RechargeMultiplier:         in.RechargeMultiplier,
		RechargeMultiplierMode:     in.RechargeMultiplierMode,
		IgnoreAnnouncements:        in.IgnoreAnnouncements,
		OnlyCreatedKeyGroupsEnable: in.OnlyCreatedKeyGroupsEnable,
		SubscriptionEnabled:        in.SubscriptionEnabled,
	})
	if err != nil {
		return nil, upMonAdminError(err, "channel")
	}
	converted := upMonAdminChannelFromRow(*created)
	return &converted, nil
}

func (a *UpMonAdminRepositoryAdapter) UpdateChannel(ctx context.Context, id int64, expectedRevision int64, patch service.UpMonAdminChannelPatch) (*service.UpMonAdminChannel, error) {
	updated, err := a.Upmon.UpdateChannel(ctx, id, expectedRevision, UpmonChannelPatch{
		Name:     patch.Name,
		SiteURL:  patch.SiteURL,
		Username: patch.Username,
		Notes:    patch.Notes,
		Timezone: patch.Timezone, Currency: patch.Currency,
		SortOrder:                  patch.SortOrder,
		MonitorEnabled:             patch.MonitorEnabled,
		RefreshIntervalSeconds:     patch.RefreshIntervalSeconds,
		BalanceThreshold:           patch.BalanceThreshold,
		RechargeMultiplier:         patch.RechargeMultiplier,
		RechargeMultiplierMode:     patch.RechargeMultiplierMode,
		Tags:                       patch.Tags,
		SubscriptionEnabled:        patch.SubscriptionEnabled,
		OnlyCreatedKeyGroupsEnable: patch.OnlyCreatedKeyGroupsEnable,
		IgnoreAnnouncements:        patch.IgnoreAnnouncements,
	})
	if err != nil {
		return nil, upMonAdminError(err, "channel")
	}
	converted := upMonAdminChannelFromRow(*updated)
	return &converted, nil
}

func (a *UpMonAdminRepositoryAdapter) DeleteChannel(ctx context.Context, id int64) error {
	return upMonAdminError(a.Upmon.DeleteChannel(ctx, id), "channel")
}

func (a *UpMonAdminRepositoryAdapter) ListGroupsByChannel(ctx context.Context, channelID int64) ([]service.UpMonAdminGroup, error) {
	groupsByChannel, err := a.ListGroupsByChannels(ctx, []int64{channelID})
	return groupsByChannel[channelID], err
}

func (a *UpMonAdminRepositoryAdapter) ListGroupsByChannels(ctx context.Context, channelIDs []int64) (map[int64][]service.UpMonAdminGroup, error) {
	out := make(map[int64][]service.UpMonAdminGroup, len(channelIDs))
	if len(channelIDs) == 0 {
		return out, nil
	}
	groups, err := a.Upmon.listVisibleGroups(ctx, channelIDs)
	if err != nil {
		return nil, err
	}
	for _, id := range channelIDs {
		out[id] = []service.UpMonAdminGroup{}
	}
	for _, group := range groups {
		out[group.ChannelID] = append(out[group.ChannelID], upMonAdminGroupFromRow(group))
	}
	return out, nil
}

func (a *UpMonAdminRepositoryAdapter) GetGroup(ctx context.Context, id int64) (*service.UpMonAdminGroup, error) {
	group, err := a.Upmon.GetGroup(ctx, id)
	if err != nil {
		return nil, upMonAdminError(err, "group")
	}
	if group == nil {
		return nil, upMonAdminNotFound("group")
	}
	converted := upMonAdminGroupFromRow(*group)
	return &converted, nil
}

func (a *UpMonAdminRepositoryAdapter) SetGroupPinned(ctx context.Context, groupID int64, pinned bool, expectedRevision *int64) (*service.UpMonAdminGroup, error) {
	group, err := a.Upmon.SetGroupPinned(ctx, groupID, pinned, expectedRevision)
	if err != nil {
		return nil, upMonAdminError(err, "group")
	}
	converted := upMonAdminGroupFromRow(*group)
	return &converted, nil
}

func (a *UpMonAdminRepositoryAdapter) ChannelDailyStats(ctx context.Context, channelID int64, timezoneName, fromDay, toDay string) (*service.UpMonAdminDailyStats, error) {
	stats, err := a.Upmon.ChannelDailyStats(ctx, channelID, timezoneName, fromDay, toDay)
	if err != nil {
		return nil, err
	}
	return &service.UpMonAdminDailyStats{
		ChannelID:      stats.ChannelID,
		Currency:       stats.Currency,
		Timezone:       stats.Timezone,
		FromDay:        stats.FromDay,
		ToDay:          stats.ToDay,
		SpentByDay:     stats.SpentByDay,
		EstimatedByDay: stats.EstimatedByDay,
		NullReasonBy:   stats.NullReasonBy,
		CoverageStart:  stats.CoverageStart,
		CoverageEnd:    stats.CoverageEnd,
	}, nil
}

// ChannelBalances compares the latest sample with the channel's last_balance.
// UpstreamOps may update last_balance without appending a sample. Prefer an
// observation with an explicit currency when their timestamps match.
func (a *UpMonAdminRepositoryAdapter) ChannelBalances(ctx context.Context, channelIDs []int64) (map[int64]service.UpMonChannelBalanceValue, error) {
	out := map[int64]service.UpMonChannelBalanceValue{}
	if len(channelIDs) == 0 {
		return out, nil
	}
	rows, err := a.Upmon.db.QueryContext(ctx, `
		SELECT channel.id,
		       CASE WHEN snapshot.latest THEN sample.balance_normalized ELSE channel.last_balance END,
		       CASE WHEN snapshot.latest THEN COALESCE(NULLIF(sample.normalized_currency, ''),
		                 CASE WHEN channel.source_system=$2 AND sample.source_table=$3 THEN 'USD' END, channel.currency)
		            ELSE COALESCE(NULLIF(channel.currency, ''), CASE WHEN channel.source_system=$2 THEN 'USD' ELSE '' END) END,
		       CASE WHEN snapshot.latest THEN sample.sampled_at ELSE channel.last_balance_at END
		FROM upmon_channels channel
		LEFT JOIN LATERAL (
			SELECT balance_normalized, normalized_currency, sampled_at, source_table
			FROM upmon_samples
			WHERE channel_id=channel.id AND kind='balance' AND balance_normalized IS NOT NULL
			ORDER BY sampled_at DESC, (normalized_currency <> '') DESC, id DESC LIMIT 1
		) sample ON TRUE
		CROSS JOIN LATERAL (
			SELECT sample.sampled_at IS NOT NULL AND
			       (channel.last_balance IS NULL OR channel.last_balance_at IS NULL OR sample.sampled_at > channel.last_balance_at OR
			        (sample.sampled_at = channel.last_balance_at AND (sample.normalized_currency <> '' OR channel.currency = ''))) AS latest
		) snapshot
		WHERE channel.id=ANY($1::bigint[]) AND (channel.last_balance IS NOT NULL OR sample.balance_normalized IS NOT NULL)
	`, pqInt64Array(channelIDs), UpmonSourceUpstreamOps, upmonSrcBalance)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			channelID int64
			value     *decimal.Decimal
			currency  string
			sampledAt *time.Time
		)
		if scanErr := rows.Scan(&channelID, &value, &currency, &sampledAt); scanErr != nil {
			return nil, scanErr
		}
		out[channelID] = service.UpMonChannelBalanceValue{Value: value, Currency: currency, SampledAt: sampledAt}
	}
	return out, rows.Err()
}

func (a *UpMonAdminRepositoryAdapter) RemoteKeyDailyStats(ctx context.Context, channelID, remoteKeyID int64, timezoneName, day string) (*decimal.Decimal, string, error) {
	return a.Upmon.RemoteKeyDailyStats(ctx, channelID, remoteKeyID, timezoneName, day)
}

// ChannelBindingStats joins the monitor's active bindings with this site's cost.
// The binding rows come from the monitor repository; the local cost comes from
// the account repository inside each binding's own interval (or the selected day
// and today), so a rate change never re-prices an earlier interval. The upstream
// debit only appears when the remote key has its own same-day observation.
func (a *UpMonAdminRepositoryAdapter) ChannelBindingStats(ctx context.Context, channelID int64, timezoneName, day string, today time.Time) (*service.UpMonAdminBindingStats, error) {
	// Read the same business day and timezone bucket that PersistRefresh writes.
	businessTZ, tzErr := a.ChannelTimezone(ctx, channelID)
	if tzErr != nil {
		if !errors.Is(tzErr, sql.ErrNoRows) {
			return nil, tzErr
		}
		// A missing channel has no business configuration and returns empty stats.
		businessTZ = timezoneName
	}
	businessTZ, loc := service.UpMonChannelBusinessTimezone(businessTZ)
	timezoneName = businessTZ

	stats, err := a.Upmon.ChannelBindingStats(ctx, channelID, timezoneName, day, today)
	if err != nil {
		return nil, err
	}
	dayStart, parseErr := time.ParseInLocation(upmonDayLayout, stats.SelectedDay, loc)
	if parseErr != nil {
		return nil, parseErr
	}
	dayEnd := dayStart.AddDate(0, 0, 1)
	todayDay := naturalDayIn(today, loc)
	todayStart, parseErr := time.ParseInLocation(upmonDayLayout, todayDay, loc)
	if parseErr != nil {
		return nil, parseErr
	}
	todayEnd := todayStart.AddDate(0, 0, 1)

	out := &service.UpMonAdminBindingStats{
		ChannelID:          stats.ChannelID,
		ActiveAccountCount: stats.ActiveAccountCount,
		AccountsByGroup:    stats.AccountsByGroup,
		Rows:               make([]service.UpMonAdminBindingRow, 0, len(stats.Rows)),
		Currency:           stats.Currency,
		Timezone:           stats.Timezone,
		BusinessTimezone:   businessTZ,
		SelectedDay:        stats.SelectedDay,
		CoverageStart:      stats.CoverageStart,
		CoverageEnd:        stats.CoverageEnd,
	}
	var windowCosts map[int64]UpmonBindingWindowCost
	var windowCostErr error
	if a.Account != nil && len(stats.Rows) > 0 {
		windowCosts, windowCostErr = a.Account.BindingWindowCosts(ctx, channelID, todayStart, todayEnd, dayStart, dayEnd, today)
	}

	// Count how many active bindings point at each remote key so a shared key
	// is flagged on every row and counted once in the summary.
	keyUsers := map[int64]int{}
	for _, row := range stats.Rows {
		if row.RemoteKeyID != nil {
			keyUsers[*row.RemoteKeyID]++
		}
	}
	// Remote-key daily rows supply the selected day, today and the covered range.
	var keyDaily map[int64]map[string]service.UpMonAdminRemoteKeyDay
	if len(keyUsers) > 0 {
		if daily, dailyErr := a.ChannelRemoteKeyDaily(ctx, channelID, timezoneName); dailyErr == nil {
			keyDaily = daily
		}
	}
	for _, row := range stats.Rows {
		mapped := service.UpMonAdminBindingRow{
			BindingID:           row.BindingID,
			AccountID:           row.AccountID,
			AccountName:         row.AccountName,
			GroupID:             row.GroupID,
			GroupName:           row.GroupName,
			RemoteKeyID:         row.RemoteKeyID,
			UpstreamRemoteKeyID: row.RemoteKeyID,
			RemoteKeyMasked:     row.RemoteKeyMasked,
			StartedAt:           row.StartedAt,
			Currency:            stats.Currency,
			UpstreamCurrency:    stats.Currency,
			Timezone:            businessTZ,
			LocalCoverageStart:  row.CoverageStart,
			LocalCoverageEnd:    row.CoverageEnd,
			UpstreamScope:       "remote_key_daily",
			UpstreamTotalScope:  "covered_range",
		}
		costs, ok := windowCosts[row.BindingID]
		unavailable := service.UpMonMoneyNoData
		if a.Account != nil && (windowCostErr != nil || !ok) {
			// The active list and the cost batch are separate reads. A rebind
			// between them can remove this ID from the second snapshot.
			costs = UpmonBindingWindowCost{}
			unavailable = upmonLocalCostQueryFailed
		}
		mapped.TodayLocalCost, mapped.TodayLocalNullReason = costs.Today, localCostNullReason(costs.Today, costs.TodayNullReason, unavailable)
		mapped.SelectedLocalCost, mapped.SelectedLocalNullReason = costs.Selected, localCostNullReason(costs.Selected, costs.SelectedNullReason, unavailable)
		mapped.TotalLocalCost, mapped.TotalLocalNullReason = costs.Total, localCostNullReason(costs.Total, costs.TotalNullReason, unavailable)
		mapped.AccountTotalCost, mapped.AccountTotalNullReason = costs.AccountTotal, localCostNullReason(costs.AccountTotal, costs.AccountTotalNullReason, unavailable)
		if costs.Unsettled {
			mapped.LocalNullReason = upmonLocalCostUnsettled
		} else if mapped.TodayLocalCost == nil || mapped.SelectedLocalCost == nil || mapped.TotalLocalCost == nil {
			mapped.LocalNullReason = service.UpMonMoneyNoData
		}
		if row.RemoteKeyID != nil {
			keyID := *row.RemoteKeyID
			if keyUsers[keyID] > 1 {
				mapped.UpstreamShared = true
				mapped.UpstreamSharedAccountCount = keyUsers[keyID]
			}
			days := keyDaily[keyID]
			mapped.UpstreamSelectedDebit, mapped.UpstreamSelectedNullReason, mapped.UpstreamSelectedEstimated = keyDayCell(days[stats.SelectedDay])
			mapped.UpstreamDebit = mapped.UpstreamSelectedDebit
			mapped.UpstreamNullReason = mapped.UpstreamSelectedNullReason
			mapped.UpstreamTodayDebit, mapped.UpstreamTodayNullReason, mapped.UpstreamTodayEstimated = keyDayCell(days[todayDay])
			mapped.UpstreamSelectedCurrency = days[stats.SelectedDay].Currency
			mapped.UpstreamTodayCurrency = days[todayDay].Currency
			total, reason, from, to, unit, estimated := keyRangeSum(days)
			mapped.UpstreamTotalCurrency = unit
			for _, currency := range []string{mapped.UpstreamSelectedCurrency, mapped.UpstreamTodayCurrency, unit} {
				if currency != "" {
					mapped.UpstreamCurrency = currency
					break
				}
			}
			mapped.UpstreamTotalDebit = total
			mapped.UpstreamTotalNullReason = reason
			mapped.UpstreamTotalEstimated = estimated
			mapped.UpstreamCoverageFrom = from
			mapped.UpstreamCoverageTo = to
			if from != "" {
				if parsed, parseRetErr := time.ParseInLocation(upmonDayLayout, from, loc); parseRetErr == nil {
					mapped.UpstreamCoverageStart = &parsed
				}
			}
			if to != "" {
				if parsed, parseRetErr := time.ParseInLocation(upmonDayLayout, to, loc); parseRetErr == nil {
					end := parsed.AddDate(0, 0, 1)
					mapped.UpstreamCoverageEnd = &end
				}
			}
		} else {
			mapped.UpstreamNullReason = service.UpMonMoneyNoData
			mapped.UpstreamSelectedNullReason = service.UpMonMoneyNoData
			mapped.UpstreamTodayNullReason = service.UpMonMoneyNoData
			mapped.UpstreamTotalNullReason = service.UpMonMoneyScopeMismatch
		}
		out.Rows = append(out.Rows, mapped)
	}
	out.UpstreamSummary = buildUpStreamSummary(out.Rows, businessTZ, stats.Currency, keyUsers)
	history, err := a.bindingHistory(ctx, channelID)
	if err != nil {
		return nil, err
	}
	out.History = history
	return out, nil
}

func localCostNullReason(amount *decimal.Decimal, reason, fallback string) string {
	if amount != nil {
		return ""
	}
	if reason == "" {
		return fallback
	}
	return reason
}

// keyDayCell returns the debit or the reason it is unavailable.
func keyDayCell(cell service.UpMonAdminRemoteKeyDay) (*decimal.Decimal, string, bool) {
	if cell.Value == nil {
		reason := cell.Reason
		if reason == "" {
			reason = service.UpMonMoneyNoData
		}
		return nil, reason, false
	}
	copied := *cell.Value
	return &copied, "", cell.Estimated
}

// keyRangeSum sums a key's own daily cells over every natural day that has a
// row, and reports the covered range (first and last day).
func keyRangeSum(days map[string]service.UpMonAdminRemoteKeyDay) (*decimal.Decimal, string, string, string, string, bool) {
	var sum upmonMoneySum
	first, last := "", ""
	for day, cell := range days {
		if cell.Value == nil {
			continue
		}
		sum.add(cell.Value, cell.Currency, "", cell.Estimated)
		if first == "" || day < first {
			first = day
		}
		if last == "" || day > last {
			last = day
		}
	}
	value, reason, unit, estimated := sum.result()
	return value, reason, first, last, unit, estimated
}

// A missing conversion factor can change a NewAPI observation from USD to
// raw quota. Never combine these, even for a single key across several days.
type upmonMoneySum struct {
	value     decimal.Decimal
	currency  string
	mixed     bool
	estimated bool
}

func (s *upmonMoneySum) add(value *decimal.Decimal, currency, reason string, estimated bool) {
	if reason == "currency_mismatch" {
		s.mixed = true
	}
	if value == nil {
		return
	}
	if currency == "" || (s.currency != "" && currency != s.currency) {
		s.mixed = true
		return
	}
	s.currency = currency
	s.value = s.value.Add(*value)
	s.estimated = s.estimated || estimated
}
func (s *upmonMoneySum) result() (*decimal.Decimal, string, string, bool) {
	if s.mixed {
		return nil, "currency_mismatch", "", false
	}
	if s.currency == "" {
		return nil, service.UpMonMoneyNoData, "", false
	}
	return &s.value, "", s.currency, s.estimated
}

// buildUpStreamSummary dedupes the upstream debit by remote key: a key bound to
// several accounts is counted once in each window, and SharedKeyCount reports
// how many keys are shared.
func buildUpStreamSummary(rows []service.UpMonAdminBindingRow, timezoneName, currency string, keyUsers map[int64]int) *service.UpMonAdminBindingUpstreamSummary {
	summary := &service.UpMonAdminBindingUpstreamSummary{
		Currency:   currency,
		Timezone:   timezoneName,
		Scope:      "remote_key_daily",
		TotalScope: "covered_range",
		KeyCount:   len(keyUsers),
	}
	if len(keyUsers) == 0 {
		return summary
	}
	seen := map[int64]bool{}
	var today, selected, total upmonMoneySum
	for _, row := range rows {
		if row.RemoteKeyID == nil || seen[*row.RemoteKeyID] {
			continue
		}
		seen[*row.RemoteKeyID] = true
		if keyUsers[*row.RemoteKeyID] > 1 {
			summary.SharedKeyCount++
		}
		today.add(row.UpstreamTodayDebit, row.UpstreamTodayCurrency, row.UpstreamTodayNullReason, row.UpstreamTodayEstimated)
		selected.add(row.UpstreamSelectedDebit, row.UpstreamSelectedCurrency, row.UpstreamSelectedNullReason, row.UpstreamSelectedEstimated)
		total.add(row.UpstreamTotalDebit, row.UpstreamTotalCurrency, row.UpstreamTotalNullReason, row.UpstreamTotalEstimated)
		if row.UpstreamTotalDebit != nil {
			if row.UpstreamCoverageStart != nil && (summary.CoverageStart == nil || row.UpstreamCoverageStart.Before(*summary.CoverageStart)) {
				summary.CoverageStart = row.UpstreamCoverageStart
			}
			if row.UpstreamCoverageEnd != nil && (summary.CoverageEnd == nil || row.UpstreamCoverageEnd.After(*summary.CoverageEnd)) {
				summary.CoverageEnd = row.UpstreamCoverageEnd
			}
		}
	}
	summary.Today, summary.TodayReason, summary.TodayCurrency, summary.TodayEstimated = today.result()
	summary.Selected, summary.SelectedReason, summary.SelectedCurrency, summary.SelectedEstimated = selected.result()
	summary.Total, summary.TotalReason, summary.TotalCurrency, summary.TotalEstimated = total.result()
	for _, unit := range []string{summary.SelectedCurrency, summary.TodayCurrency, summary.TotalCurrency} {
		if unit != "" {
			summary.Currency = unit
			break
		}
	}
	return summary
}

// ChannelTimezone returns the channel's own configured business timezone.
func (a *UpMonAdminRepositoryAdapter) ChannelTimezone(ctx context.Context, channelID int64) (string, error) {
	var tz string
	err := a.Upmon.db.QueryRowContext(ctx, `SELECT COALESCE(timezone, '') FROM upmon_channels WHERE id = $1`, channelID).Scan(&tz)
	if err != nil {
		return "", upMonAdminError(err, "channel")
	}
	return strings.TrimSpace(tz), nil
}

// ChannelRemoteKeyDaily returns every remote-key-scope daily row of one channel
// written under timezoneName, keyed by remote key id then business day.
func (a *UpMonAdminRepositoryAdapter) ChannelRemoteKeyDaily(ctx context.Context, channelID int64, timezoneName string) (map[int64]map[string]service.UpMonAdminRemoteKeyDay, error) {
	out := map[int64]map[string]service.UpMonAdminRemoteKeyDay{}
	rows, err := a.Upmon.db.QueryContext(ctx, `
		SELECT d.remote_key_id, to_char(d.business_day, 'YYYY-MM-DD'), d.final_value, d.latest_value,
		       d.null_reason, COALESCE(d.currency, ''), COALESCE(d.completeness, ''), d.source,
		       d.source = $3 OR (c.type = 'sub2api' AND d.source = $4)
		FROM upmon_daily d JOIN upmon_channels c ON c.id = d.channel_id
		WHERE d.channel_id = $1 AND d.scope = 'remote_key' AND d.timezone = $2
		ORDER BY d.remote_key_id ASC, d.business_day ASC
	`, channelID, timezoneName, UpmonDailySourceRefreshUnverified, upmonRefreshSource)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			keyID       int64
			day         string
			finalValue  *decimal.Decimal
			latestValue *decimal.Decimal
			nullReason  string
			currency    string
			compliance  string
			source      string
			unverified  bool
		)
		if scanErr := rows.Scan(&keyID, &day, &finalValue, &latestValue, &nullReason, &currency, &compliance, &source, &unverified); scanErr != nil {
			return nil, scanErr
		}
		value := finalValue
		if value == nil {
			value = latestValue
		}
		// Keep legacy wallet units out of both dollar cells and the covered-range sum.
		if unverified {
			value, nullReason = nil, service.UpMonMoneyScopeMismatch
		}
		cell := service.UpMonAdminRemoteKeyDay{Value: value, Reason: nullReason, Currency: currency, Completeness: compliance}
		if value != nil {
			_, cell.Estimated = (service.UpMonProfitCost{Source: source, KeyID: keyID, Amount: *value}).CostBasis()
		}
		if out[keyID] == nil {
			out[keyID] = map[string]service.UpMonAdminRemoteKeyDay{}
		}
		out[keyID][day] = cell
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// bindingHistory lists the channel's closed intervals and loads their costs if
// there is any history to show.
func (a *UpMonAdminRepositoryAdapter) bindingHistory(ctx context.Context, channelID int64) ([]service.UpMonAdminBindingHistoryRow, error) {
	rows, err := a.Upmon.db.QueryContext(ctx, `
		SELECT b.id, b.account_id, COALESCE(acc.name, ''), b.group_id, COALESCE(g.name, ''),
		       b.remote_key_id, COALESCE(k.masked_ref, ''), b.started_at, COALESCE(b.ended_at,acc.deleted_at)
		FROM upmon_bindings b
		JOIN upmon_groups g ON g.id = b.group_id AND g.channel_id = b.channel_id
		LEFT JOIN upmon_remote_keys k ON k.id = b.remote_key_id AND k.channel_id = b.channel_id
		LEFT JOIN accounts acc ON acc.id = b.account_id
		WHERE b.channel_id = $1 AND COALESCE(b.ended_at,acc.deleted_at) IS NOT NULL
		ORDER BY b.started_at ASC, b.id ASC
	`, channelID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []service.UpMonAdminBindingHistoryRow{}
	for rows.Next() {
		var (
			row     service.UpMonAdminBindingHistoryRow
			endedAt *time.Time
		)
		if scanErr := rows.Scan(&row.BindingID, &row.AccountID, &row.AccountName, &row.GroupID, &row.GroupName,
			&row.RemoteKeyID, &row.RemoteKeyMasked, &row.StartedAt, &endedAt); scanErr != nil {
			return nil, scanErr
		}
		if endedAt != nil {
			row.EndedAt = *endedAt
		}
		row.LocalNullReason = service.UpMonMoneyNoData
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	_ = rows.Close()
	if a.Account == nil || len(out) == 0 {
		return out, nil
	}
	costs, err := a.Account.ClosedBindingCosts(ctx, channelID)
	for i := range out {
		row := &out[i]
		if err != nil {
			row.LocalNullReason = upmonLocalCostQueryFailed
			continue
		}
		value, ok := costs[row.BindingID]
		if !ok {
			continue
		}
		row.LocalCost = value
		row.LocalNullReason = ""
		if value == nil {
			row.LocalNullReason = upmonLocalCostUnsettled
		}
	}
	return out, nil
}

func upMonAdminChannelFromRow(ch UpmonChannel) service.UpMonAdminChannel {
	return service.UpMonAdminChannel{
		ID:                         ch.ID,
		Name:                       ch.Name,
		DisplayName:                ch.DisplayName,
		Type:                       ch.Type,
		SiteURL:                    ch.SiteURL,
		Timezone:                   ch.Timezone,
		Currency:                   ch.Currency,
		MonitorEnabled:             ch.MonitorEnabled,
		Revision:                   ch.Revision,
		RefreshIntervalSeconds:     ch.RefreshIntervalSeconds,
		LastBalance:                ch.LastBalance,
		LastTodayCost:              ch.LastTodayCost,
		LastCheckedAt:              ch.LastCheckedAt,
		LastSuccessAt:              ch.LastSuccessAt,
		LastError:                  ch.LastError,
		AutoRefreshPaused:          ch.AutoRefreshPaused,
		BalanceObservedAt:          ch.LastBalanceAt,
		OnlyCreatedKeyGroupsEnable: ch.OnlyCreatedKeyGroupsEnable,
		SubscriptionEnabled:        ch.SubscriptionEnabled,
		BalanceThreshold:           ch.BalanceThreshold,
		RechargeMultiplier:         ch.RechargeMultiplier,
		RechargeMultiplierMode:     ch.RechargeMultiplierMode,
		Tags:                       ch.Tags,
		IgnoreAnnouncements:        ch.IgnoreAnnouncements,
		Notes:                      ch.Notes,
	}
}

func upMonAdminGroupFromRow(group UpmonGroup) service.UpMonAdminGroup {
	return service.UpMonAdminGroup{
		ID:                 group.ID,
		ChannelID:          group.ChannelID,
		StableKey:          group.StableKey,
		Name:               group.Name,
		Status:             group.Status,
		Pinned:             group.Pinned,
		Revision:           group.Revision,
		PinnedAt:           group.PinnedUpdatedAt,
		RateSource:         group.RateSource,
		RateObservedAt:     group.RateObservedAt,
		EffectiveBaseRatio: group.EffectiveBaseRatio,
	}
}

// ListRemoteKeysByChannel projects the channel's remote keys for the account
// edit picker. Only the masked reference leaves the repository; the stored
// key material never does.
func (a *UpMonAdminRepositoryAdapter) ListRemoteKeysByChannel(ctx context.Context, channelID int64) ([]service.UpMonAdminRemoteKey, error) {
	keys, err := a.Upmon.ListRemoteKeysByChannel(ctx, channelID)
	if err != nil {
		return nil, err
	}
	out := make([]service.UpMonAdminRemoteKey, 0, len(keys))
	for _, k := range keys {
		out = append(out, service.UpMonAdminRemoteKey{
			ID:        k.ID,
			ChannelID: k.ChannelID,
			Name:      k.Name,
			MaskedRef: k.MaskedRef,
			Status:    k.Status,
		})
	}
	return out, nil
}

// upMonAdminError maps repository errors to service errors so the handler uses
// one error vocabulary regardless of which layer rejected the call.
func upMonAdminError(err error, kind string) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, ErrUpmonNotFound):
		return upMonAdminNotFound(kind)
	case errors.Is(err, ErrUpmonRevisionConflict):
		return service.UpMonAdminError(service.UpMonAdminErrRevisionConflict,
			kind+" changed since it was read; reload and retry")
	case errors.Is(err, ErrUpmonGroupNotBindable):
		return service.UpMonAdminError(service.UpMonAdminErrNotBindable,
			"group is not available for binding")
	case errors.Is(err, ErrUpmonRemoteKeyForeign):
		return service.UpMonAdminError(service.UpMonAdminErrRemoteKeyForeign,
			"remote key does not belong to this channel")
	}
	return err
}

func upMonAdminNotFound(kind string) error {
	return service.UpMonAdminError(service.UpMonAdminErrNotFound, kind+" not found")
}

// ChannelsDailyStats loads the same natural-day window for many channels in one
// query, using the (channel_id, timezone, business_day) index. The overview and
// the list both need every channel's window; issuing one read per channel would
// make the page slower with every upstream added.
func (a *UpMonAdminRepositoryAdapter) ChannelsDailyStats(ctx context.Context, channelIDs []int64, configuredTZ, fromDay, toDay string) (map[int64]*service.UpMonAdminDailyStats, error) {
	out := map[int64]*service.UpMonAdminDailyStats{}
	if len(channelIDs) == 0 {
		return out, nil
	}
	configuredTZ = strings.TrimSpace(configuredTZ)
	timezoneName, loc := service.UpMonChannelBusinessTimezone(configuredTZ)
	from, err := time.ParseInLocation(upmonDayLayout, fromDay, loc)
	if err != nil {
		return nil, err
	}
	to, err := time.ParseInLocation(upmonDayLayout, toDay, loc)
	if err != nil {
		return nil, err
	}
	if to.Before(from) {
		return nil, errUpmonRangeOrdered
	}
	rows, err := a.Upmon.db.QueryContext(ctx, `
		SELECT DISTINCT ON (channel_id, business_day) channel_id, to_char(business_day, 'YYYY-MM-DD'),
		       CASE WHEN currency='' AND source='upstream_ops_snapshots' THEN 'USD' ELSE currency END,
		       final_value, latest_value, null_reason, source
		FROM upmon_daily
		WHERE channel_id = ANY($1::bigint[])
		  AND timezone IN ($2, NULLIF($5, ''))
		  AND business_day >= $3::date AND business_day <= $4::date
		  AND scope = 'channel'
		ORDER BY channel_id ASC, business_day ASC,
		         (COALESCE(final_value, latest_value) IS NOT NULL) DESC,
		         (source = $6) ASC,
		         observed_through DESC NULLS LAST, (timezone = $5) DESC
	`, pqInt64Array(channelIDs), timezoneName, fromDay, toDay, configuredTZ, UpmonDailySourceRefreshUnverified)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			channelID   int64
			businessDay string
			currency    string
			finalValue  *decimal.Decimal
			latestValue *decimal.Decimal
			nullReason  string
			source      string
		)
		if scanErr := rows.Scan(&channelID, &businessDay, &currency, &finalValue, &latestValue, &nullReason, &source); scanErr != nil {
			return nil, scanErr
		}
		entry := out[channelID]
		if entry == nil {
			entry = &service.UpMonAdminDailyStats{
				ChannelID:      channelID,
				Currency:       currency,
				Timezone:       timezoneName,
				FromDay:        fromDay,
				ToDay:          toDay,
				SpentByDay:     map[string]*decimal.Decimal{},
				CurrencyByDay:  map[string]string{},
				EstimatedByDay: map[string]bool{},
				NullReasonBy:   map[string]string{},
				CoverageStart:  from,
				CoverageEnd:    to.AddDate(0, 0, 1),
			}
			out[channelID] = entry
		}
		entry.CurrencyByDay[businessDay] = currency
		value := finalValue
		if value == nil {
			value = latestValue
		}
		if value == nil {
			if nullReason == "" {
				nullReason = service.UpMonMoneyNoData
			}
			entry.NullReasonBy[businessDay] = nullReason
			continue
		}
		copied := *value
		entry.SpentByDay[businessDay] = &copied
		_, entry.EstimatedByDay[businessDay] = (service.UpMonProfitCost{Source: source, Amount: copied}).CostBasis()
	}
	return out, rows.Err()
}

var errUpmonRangeOrdered = errors.New("upmon stats: to day is before from day")

// PqInt64ArrayForTest exposes the bigint[] literal rendering so a test can run
// the adapter's own window query under EXPLAIN.
func PqInt64ArrayForTest(values []int64) string { return pqInt64Array(values) }

// pqInt64Array renders a bigint[] literal for ANY($1::bigint[]).
func pqInt64Array(values []int64) string {
	parts := make([]string, 0, len(values))
	for _, v := range values {
		parts = append(parts, strconvFormatInt(v))
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func strconvFormatInt(v int64) string {
	return strconv.FormatInt(v, 10)
}
