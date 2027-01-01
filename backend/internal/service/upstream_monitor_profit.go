package service

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// UpMonDailyProfitData is one consistent snapshot of the two ledgers. IDs here
// and in the response are local monitor IDs, including the remote key row ID.
type UpMonDailyProfitData struct {
	HistoryUnavailable bool
	Closed             bool
	MismatchedChannels map[int64]bool
	Channels           []UpMonProfitChannel
	Groups             []UpMonProfitGroup
	Bindings           []UpMonProfitBinding
	Costs              []UpMonProfitCost
	Spends             []UpMonProfitSpend
}

type UpMonProfitChannel struct {
	ID   int64
	Kind string
}

type UpMonProfitGroup struct {
	ID, ChannelID int64
}

type UpMonProfitBinding struct {
	ID, AccountID, ChannelID, GroupID, KeyID int64
	Active, NonKeyAccount                    bool
}

type UpMonProfitCost struct {
	ChannelID, KeyID    int64
	Amount              decimal.Decimal
	Currency, Source    string
	Partial, Unverified bool
}

type UpMonProfitSpend struct {
	BindingID int64
	Amount    decimal.Decimal
	Inferred  bool
}

type upMonDailyProfitReader interface {
	ReadDailyProfit(ctx context.Context, start, end time.Time) (*UpMonDailyProfit, error)
}

// UpMonBillingMaxDays bounds one billing history request.
const UpMonBillingMaxDays = 366
const upMonBillingOverviewMaxDays = 7

type upMonDailyProfitRangeReader interface {
	ReadDailyProfitRange(ctx context.Context, start, end time.Time) ([]UpMonBillingSeriesPoint, error)
}

type upMonDailyProfitOverviewRangeReader interface {
	ReadDailyProfitRangeWithOverview(ctx context.Context, start, end time.Time) ([]UpMonBillingSeriesPoint, map[string]UpMonDailyProfitOverview, error)
}

type UpMonProfitMetric struct {
	SiteSpend    *decimal.Decimal `json:"site_spend"`
	UpstreamCost *decimal.Decimal `json:"upstream_cost"`
	Profit       *decimal.Decimal `json:"profit"`
	Reason       string           `json:"reason,omitempty"`
	// Partial describes time or key coverage. Direct debits can have partial coverage.
	Partial       bool   `json:"partial,omitempty"`
	CostSource    string `json:"cost_source,omitempty"`
	CostEstimated bool   `json:"cost_estimated,omitempty"`
	MissingCosts  bool   `json:"missing_costs,omitempty"`
	Inferred      bool   `json:"inferred,omitempty"`
	KeyOnly       bool   `json:"key_only,omitempty"`
	// Binding rows retain the account fields as aliases for API compatibility.
	AccountSpend    *decimal.Decimal `json:"account_spend,omitempty"`
	AccountInferred bool             `json:"account_inferred,omitempty"`
	// Retained for consumers of older snapshots.
	Shared bool `json:"shared,omitempty"`
}

type UpMonBillingSeriesPoint struct {
	Day               string            `json:"day"`
	SnapshotAt        *time.Time        `json:"snapshot_at,omitempty"`
	ExpiresAt         *time.Time        `json:"expires_at,omitempty"`
	Total             UpMonProfitMetric `json:"total"`
	ObservedChannels  int               `json:"observed_channels"`
	KeyOnlyChannels   int               `json:"key_only_channels"`
	TotalChannels     int               `json:"total_channels"`
	UnattributedSpend *decimal.Decimal  `json:"unattributed_spend"`
	UnresolvedSpend   *decimal.Decimal  `json:"unresolved_spend"`
	PartialCosts      bool              `json:"partial_costs"`
}

type UpMonDailyProfitOverview struct {
	Channels map[int64]UpMonProfitMetric `json:"channels"`
	Groups   map[int64]UpMonProfitMetric `json:"groups"`
}

type UpMonBillingHistory struct {
	BillingSeries  []UpMonBillingSeriesPoint           `json:"billing_series"`
	DailyOverviews map[string]UpMonDailyProfitOverview `json:"daily_overviews,omitempty"`
	Timezone       string                              `json:"timezone"`
	AsOf           time.Time                           `json:"as_of"`
}

type UpMonDailyProfit struct {
	UpMonBillingSeriesPoint
	Today    string                      `json:"today"`
	Timezone string                      `json:"timezone"`
	AsOf     time.Time                   `json:"as_of"`
	Currency string                      `json:"currency"`
	Channels map[int64]UpMonProfitMetric `json:"channels"`
	Groups   map[int64]UpMonProfitMetric `json:"groups"`
	Bindings map[int64]UpMonProfitMetric `json:"bindings"`
	Keys     map[int64]UpMonProfitMetric `json:"keys"`
}

func (s *UpMonAdminService) DailyProfit(ctx context.Context, day string) (*UpMonDailyProfit, error) {
	if s == nil {
		return nil, UpMonAdminError(UpMonAdminErrUnavailable, "upstream monitor is not configured")
	}
	reader, ok := s.Repo.(upMonDailyProfitReader)
	if !ok {
		return nil, UpMonAdminError(UpMonAdminErrUnavailable, "daily profit is unavailable")
	}
	now := s.now()
	tz, today := GroupUsageTimezoneName(), GroupUsageDate(now)
	day = strings.TrimSpace(day)
	if day == "" {
		day = today
	}
	start, err := ParseGroupUsageDate(day)
	if err != nil || start.Year() < 1 || GroupUsageDate(start) != day || day > today {
		return nil, UpMonAdminError(UpMonAdminErrInvalid, "day must be a valid site date through today (YYYY-MM-DD)")
	}
	end := groupUsageDayStart(start.Year(), start.Month(), start.Day()+1)
	result, err := reader.ReadDailyProfit(ctx, start, end)
	if err != nil {
		return nil, err
	}
	result.Day, result.Today, result.Timezone, result.AsOf = day, today, tz, now.UTC()
	return result, nil
}

// BillingHistory reads an inclusive date range on the site accounting calendar.
func (s *UpMonAdminService) BillingHistory(ctx context.Context, fromDay, toDay string) (*UpMonBillingHistory, error) {
	return s.billingHistory(ctx, fromDay, toDay, false)
}

// BillingHistoryWithOverview also returns channel and group metrics for a short range.
func (s *UpMonAdminService) BillingHistoryWithOverview(ctx context.Context, fromDay, toDay string) (*UpMonBillingHistory, error) {
	return s.billingHistory(ctx, fromDay, toDay, true)
}

func (s *UpMonAdminService) billingHistory(ctx context.Context, fromDay, toDay string, includeOverview bool) (*UpMonBillingHistory, error) {
	if s == nil {
		return nil, UpMonAdminError(UpMonAdminErrUnavailable, "upstream monitor is not configured")
	}
	reader, ok := s.Repo.(upMonDailyProfitRangeReader)
	if !ok {
		return nil, UpMonAdminError(UpMonAdminErrUnavailable, "billing history is unavailable")
	}
	fromDay, toDay = strings.TrimSpace(fromDay), strings.TrimSpace(toDay)
	first, err := parseBillingHistoryDate(fromDay)
	if err != nil {
		return nil, err
	}
	last, err := parseBillingHistoryDate(toDay)
	if err != nil {
		return nil, err
	}
	if last.Before(first) {
		return nil, UpMonAdminError(UpMonAdminErrInvalid, "billing history to day must be on or after from day")
	}
	if last.After(first.AddDate(0, 0, UpMonBillingMaxDays-1)) {
		return nil, UpMonAdminError(UpMonAdminErrInvalid, fmt.Sprintf("billing history supports up to %d days per request", UpMonBillingMaxDays))
	}
	includeOverview = includeOverview && !last.After(first.AddDate(0, 0, upMonBillingOverviewMaxDays-1))
	now := s.now()
	result := &UpMonBillingHistory{BillingSeries: []UpMonBillingSeriesPoint{}, Timezone: GroupUsageTimezoneName(), AsOf: now.UTC()}
	today := GroupUsageDate(now)
	if fromDay > today {
		return result, nil
	}
	if toDay > today {
		last, err = ParseGroupUsageDate(today)
		if err != nil {
			return nil, err
		}
	}
	start := groupUsageDayStart(first.Year(), first.Month(), first.Day())
	end := groupUsageDayStart(last.Year(), last.Month(), last.Day()+1)
	if overviewReader, ok := s.Repo.(upMonDailyProfitOverviewRangeReader); includeOverview && ok {
		result.BillingSeries, result.DailyOverviews, err = overviewReader.ReadDailyProfitRangeWithOverview(ctx, start, end)
	} else {
		result.BillingSeries, err = reader.ReadDailyProfitRange(ctx, start, end)
	}
	if err != nil {
		return nil, err
	}
	return result, nil
}

func parseBillingHistoryDate(day string) (time.Time, error) {
	date, err := time.Parse(groupUsageDateFormat, day)
	if err != nil || date.Year() < 1 || date.Format(groupUsageDateFormat) != day || GroupUsageDate(groupUsageDayStart(date.Year(), date.Month(), date.Day())) != day {
		return time.Time{}, UpMonAdminError(UpMonAdminErrInvalid, "billing history requires valid from and to site dates (YYYY-MM-DD)")
	}
	return date, nil
}

// Match closed intervals to an active binding with the same attribution.
type upMonProfitAccountGroup struct {
	account, channel, group, key int64
}

func (b UpMonProfitBinding) accountGroup() upMonProfitAccountGroup {
	return upMonProfitAccountGroup{b.AccountID, b.ChannelID, b.GroupID, b.KeyID}
}

// A local key ID uniquely identifies a key within the ledger.
type upMonProfitAccountKey struct {
	account, key int64
}

func (b UpMonProfitBinding) accountKey() upMonProfitAccountKey {
	return upMonProfitAccountKey{b.AccountID, b.KeyID}
}

type upMonProfitBucket struct {
	spend            decimal.Decimal
	cost             *decimal.Decimal
	costSource       string
	costEstimated    bool
	missingCosts     bool
	partial, keyOnly bool
	reason           string
}

func (b *upMonProfitBucket) addSpend(spend UpMonProfitSpend) {
	b.spend = b.spend.Add(spend.Amount)
}

// UpMonProbeHistoricalRate marks a prior day's debit converted using a later rate.
const UpMonProbeHistoricalRate = "billing_probe_historical_rate"

// CostBasis describes the debit for both the daily report and the binding table.
func (row UpMonProfitCost) CostBasis() (source string, estimated bool) {
	switch row.Source {
	case UpMonProbeSource:
		return "api_key", false
	case UpMonProbeHistoricalRate:
		return "api_key", !row.Amount.IsZero()
	case "upstream_ops_snapshots":
		// The final sample stands in for the day's bill in the imported ledger.
		return "snapshot", true
	case "sub2api_closed_day_estimate", "newapi_closed_day_estimate":
		// Backfills used the multiplier at recovery time. Zero debits are
		// independent of that multiplier and are confirmed by the upstream.
		if !row.Amount.IsZero() {
			return "historical_rate", true
		}
		fallthrough
	case "upstream_refresh", "upstream_refresh_normalized":
		if row.KeyID == 0 {
			return "account", false
		}
		return "account_key", false
	}
	return "", false
}

func (b *upMonProfitBucket) setCost(row UpMonProfitCost, kind string) {
	// The imported monitor kept only converted amounts without a currency label.
	imported := row.Source == "upstream_ops_snapshots" && row.KeyID == 0
	switch {
	case row.Source == "upstream_refresh_unverified":
		b.reason = "unverified_rate"
	case row.Unverified || row.Amount.IsNegative():
		b.reason = "unverified_cost"
	case !strings.EqualFold(row.Currency, "USD") && (row.Currency != "" || !imported):
		b.reason = "currency_mismatch"
	case row.KeyID != 0 && kind == string(UpMonTypeSub2API) && row.Source == "upstream_refresh":
		// Before normalization Sub2API key debits were wallet units, even if marked USD.
		b.reason = "unverified_cost"
	default:
		b.cost = &row.Amount
		b.costSource, b.costEstimated = row.CostBasis()
		if b.costSource == "account_key" && kind == string(UpMonTypeNewAPI) {
			b.costSource = "newapi_key"
		}
		b.keyOnly = b.costSource == "api_key"
		b.partial = row.Partial || imported
	}
}

func (b *upMonProfitBucket) addCost(item *upMonProfitBucket) {
	if item.cost == nil {
		b.partial = true
		b.missingCosts = true
		if b.reason == "" {
			b.reason = item.reason
		}
		return
	}
	sum := *item.cost
	if b.cost == nil {
		b.costSource = item.costSource
	} else {
		sum = b.cost.Add(sum)
		if b.costSource != item.costSource {
			b.costSource = "mixed"
		}
	}
	b.cost = &sum
	b.costEstimated = b.costEstimated || item.costEstimated
	b.missingCosts = b.missingCosts || item.missingCosts
	b.keyOnly = b.keyOnly || item.keyOnly
	b.partial = b.partial || item.partial
}

func (b *upMonProfitBucket) metric(historyUnavailable bool) UpMonProfitMetric {
	m := UpMonProfitMetric{
		UpstreamCost: b.cost, CostSource: b.costSource, CostEstimated: b.costEstimated,
		MissingCosts: b.missingCosts && b.cost != nil,
		Reason:       b.reason, Partial: b.partial, KeyOnly: b.keyOnly,
	}
	if historyUnavailable {
		m.Reason = "history_unavailable"
		return m
	}
	if m.UpstreamCost != nil {
		m.SiteSpend = &b.spend
		profit := b.spend.Sub(*m.UpstreamCost)
		m.Profit = &profit
		m.Reason = ""
	} else if m.Reason == "" {
		m.Reason = "missing_cost"
	}
	return m
}

type upMonProfitKey struct {
	upMonProfitBucket
	channelID int64
	groups    map[int64]struct{}
	accounts  map[int64]struct{}
}

type upMonProfitChannel struct {
	upMonProfitBucket
	kind string
}

// A key belongs to one channel. It may pay for several accounts, or move
// between groups during a day, while upstream exposes only one daily debit.
type upMonProfitLedger struct {
	channels       map[int64]*upMonProfitChannel
	groups         map[int64]*upMonProfitBucket
	keys           map[int64]*upMonProfitKey
	bindings       map[int64]UpMonProfitBinding
	activeSpends   map[upMonProfitAccountGroup]*upMonProfitBucket
	intervalSpends map[int64]*upMonProfitBucket
	debitBindings  map[upMonProfitAccountKey]UpMonProfitBinding
	total          upMonProfitBucket
	unattributed   decimal.Decimal
	unresolved     decimal.Decimal
}

func (d *UpMonDailyProfitData) ledger() *upMonProfitLedger {
	l := &upMonProfitLedger{
		channels:       make(map[int64]*upMonProfitChannel, len(d.Channels)),
		groups:         make(map[int64]*upMonProfitBucket, len(d.Groups)),
		keys:           make(map[int64]*upMonProfitKey),
		bindings:       make(map[int64]UpMonProfitBinding, len(d.Bindings)),
		activeSpends:   make(map[upMonProfitAccountGroup]*upMonProfitBucket),
		intervalSpends: make(map[int64]*upMonProfitBucket),
		debitBindings:  make(map[upMonProfitAccountKey]UpMonProfitBinding),
	}
	for _, row := range d.Channels {
		l.channels[row.ID] = &upMonProfitChannel{kind: row.Kind, upMonProfitBucket: upMonProfitBucket{reason: "no_binding"}}
	}
	for _, row := range d.Groups {
		l.groups[row.ID] = &upMonProfitBucket{reason: "no_binding"}
	}
	for _, b := range d.Bindings {
		l.bind(b)
	}
	for _, row := range d.Costs {
		channel := l.channels[row.ChannelID]
		if channel == nil || d.MismatchedChannels[row.ChannelID] {
			continue
		}
		key := l.keys[row.KeyID]
		if key == nil || key.channelID != row.ChannelID {
			continue
		}
		key.setCost(row, channel.kind)
		switch {
		case key.cost == nil:
		case key.costEstimated || key.costSource == "":
			key.cost, key.reason = nil, "unverified_cost"
		case d.Closed && key.partial:
			key.cost, key.reason = nil, "incomplete_cost"
		}
	}
	for _, row := range d.Spends {
		binding, ok := l.bindings[row.BindingID]
		if ok && (row.Inferred || binding.NonKeyAccount) && !row.Amount.IsZero() {
			if key := l.keys[binding.KeyID]; key != nil {
				key.cost, key.reason = nil, "unverified_attribution"
			}
		}
	}
	for _, row := range d.Spends {
		l.addSpend(row)
	}
	return l
}

func (l *upMonProfitLedger) bind(b UpMonProfitBinding) {
	channel, group := l.channels[b.ChannelID], l.groups[b.GroupID]
	if channel == nil || group == nil {
		return
	}
	channel.reason = ""
	if group.reason == "no_binding" {
		group.reason = ""
	}
	l.bindings[b.ID] = b
	if b.Active {
		l.activeSpends[b.accountGroup()] = &upMonProfitBucket{}
	} else {
		l.intervalSpends[b.ID] = &upMonProfitBucket{}
	}
	if b.KeyID == 0 || b.NonKeyAccount {
		if group.reason == "" {
			group.reason = "no_key"
		}
		group.partial, group.missingCosts = true, true
		channel.partial, channel.missingCosts = true, true
		return
	}
	key := l.keys[b.KeyID]
	if key == nil {
		key = &upMonProfitKey{channelID: b.ChannelID, groups: make(map[int64]struct{}), accounts: make(map[int64]struct{})}
		l.keys[b.KeyID] = key
	}
	key.groups[b.GroupID] = struct{}{}
	key.accounts[b.AccountID] = struct{}{}
	// Attach the account's day-long debit to one row even after rebinding.
	// Prefer the active binding, then the latest binding ID in history.
	accountKey := b.accountKey()
	owner, exists := l.debitBindings[accountKey]
	if !exists || (b.Active && !owner.Active) || (b.Active == owner.Active && b.ID > owner.ID) {
		l.debitBindings[accountKey] = b
	}
}

func (l *upMonProfitLedger) addSpend(row UpMonProfitSpend) {
	b, ok := l.bindings[row.BindingID]
	if !ok {
		l.unattributed = l.unattributed.Add(row.Amount)
		return
	}
	key := l.keys[b.KeyID]
	if b.NonKeyAccount || row.Inferred || key == nil || key.cost == nil {
		l.unresolved = l.unresolved.Add(row.Amount)
		return
	}
	if account := l.activeSpends[b.accountGroup()]; account != nil {
		account.addSpend(row)
	}
	if interval := l.intervalSpends[b.ID]; interval != nil {
		interval.addSpend(row)
	}
	key.addSpend(row)
	l.channels[b.ChannelID].addSpend(row)
	if len(key.groups) == 1 || key.cost.IsZero() {
		l.groups[b.GroupID].addSpend(row)
	}
}

// BuildReport uses attributed sales and verified daily debits from the same bound keys.
func (d *UpMonDailyProfitData) BuildReport() *UpMonDailyProfit {
	l := d.ledger()
	report := &UpMonDailyProfit{
		Currency: "USD",
		Channels: make(map[int64]UpMonProfitMetric, len(d.Channels)),
		Groups:   make(map[int64]UpMonProfitMetric, len(d.Groups)),
		Bindings: make(map[int64]UpMonProfitMetric, len(d.Bindings)),
		Keys:     make(map[int64]UpMonProfitMetric, len(l.keys)),
	}
	l.addKeyDebits(d, report.Keys)
	for id, group := range l.groups {
		report.Groups[id] = group.metric(d.HistoryUnavailable)
	}
	for id, b := range l.bindings {
		report.Bindings[id] = l.bindingMetric(b, d.HistoryUnavailable)
	}
	report.UpMonBillingSeriesPoint = l.billingPoint(d, report.Channels)
	return report
}

func (l *upMonProfitLedger) bindingMetric(b UpMonProfitBinding, historyUnavailable bool) UpMonProfitMetric {
	if historyUnavailable {
		return UpMonProfitMetric{Reason: "history_unavailable"}
	}
	if b.KeyID == 0 || b.NonKeyAccount {
		return UpMonProfitMetric{Reason: "no_key"}
	}
	key := l.keys[b.KeyID]
	if key.cost == nil {
		return key.metric(false)
	}
	own := l.intervalSpends[b.ID]
	if b.Active {
		own = l.activeSpends[b.accountGroup()]
	}
	if len(key.accounts) > 1 || len(key.groups) > 1 {
		return UpMonProfitMetric{SiteSpend: &own.spend, AccountSpend: &own.spend, Reason: "shared_key"}
	}
	if l.debitBindings[b.accountKey()].ID != b.ID {
		return UpMonProfitMetric{SiteSpend: &own.spend, AccountSpend: &own.spend}
	}
	if !own.spend.Equal(key.spend) {
		return UpMonProfitMetric{SiteSpend: &own.spend, AccountSpend: &own.spend, Reason: "shared_key"}
	}
	row := key.upMonProfitBucket
	row.keyOnly = false
	metric := row.metric(false)
	metric.AccountSpend = metric.SiteSpend
	return metric
}

func (l *upMonProfitLedger) addKeyDebits(data *UpMonDailyProfitData, keys map[int64]UpMonProfitMetric) {
	for id, key := range l.keys {
		if data.MismatchedChannels[key.channelID] {
			key.reason = "timezone_mismatch"
		}
		l.channels[key.channelID].addCost(&key.upMonProfitBucket)
		debit := &key.upMonProfitBucket
		if len(key.groups) > 1 && key.cost != nil && !key.cost.IsZero() {
			debit = &upMonProfitBucket{reason: "shared_group"}
		}
		for groupID := range key.groups {
			l.groups[groupID].addCost(debit)
		}
		keys[id] = key.metric(data.HistoryUnavailable)
	}
}

func (l *upMonProfitLedger) billingPoint(data *UpMonDailyProfitData, channels map[int64]UpMonProfitMetric) UpMonBillingSeriesPoint {
	point := UpMonBillingSeriesPoint{TotalChannels: len(data.Channels)}
	if !data.HistoryUnavailable {
		point.UnattributedSpend = &l.unattributed
		point.UnresolvedSpend = &l.unresolved
	}
	point.PartialCosts = !l.unattributed.IsZero() || !l.unresolved.IsZero()
	for id, channel := range l.channels {
		if channel.cost != nil {
			point.ObservedChannels++
			point.KeyOnlyChannels++
			channel.keyOnly = true
			l.total.spend = l.total.spend.Add(channel.spend)
			l.total.addCost(&channel.upMonProfitBucket)
		} else if channel.reason != "no_binding" {
			l.total.addCost(&channel.upMonProfitBucket)
		}
		point.PartialCosts = point.PartialCosts || channel.partial
		channels[id] = channel.metric(data.HistoryUnavailable)
	}
	l.total.reason, l.total.keyOnly = "", false
	l.total.partial = point.PartialCosts
	point.Total = l.total.metric(data.HistoryUnavailable)
	return point
}
