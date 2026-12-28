package service

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// UpMonDailyProfitData is one consistent snapshot of the two ledgers. IDs here
// and in the response are local monitor IDs, including the remote key row ID.
type UpMonDailyProfitData struct {
	HistoryUnavailable bool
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
	Active                                   bool
}

type UpMonProfitCost struct {
	ChannelID, KeyID int64
	Amount           decimal.Decimal
	Currency, Source string
	Partial          bool
}

type UpMonProfitSpend struct {
	BindingID int64
	Amount    decimal.Decimal
	Inferred  bool
}

type upMonDailyProfitReader interface {
	ReadDailyProfit(ctx context.Context, start, end time.Time) (*UpMonDailyProfitData, error)
}

// UpMonBillingMaxDays bounds one billing history request.
const UpMonBillingMaxDays = 366

type upMonDailyProfitRangeReader interface {
	ReadDailyProfitRange(ctx context.Context, start, end time.Time) (map[string]*UpMonDailyProfitData, error)
}

type UpMonProfitMetric struct {
	SiteSpend    *decimal.Decimal `json:"site_spend"`
	UpstreamCost *decimal.Decimal `json:"upstream_cost"`
	Profit       *decimal.Decimal `json:"profit"`
	AccountSpend *decimal.Decimal `json:"account_spend,omitempty"`
	Reason       string           `json:"reason,omitempty"`
	// Partial describes time or key coverage. Direct debits can have partial coverage.
	Partial         bool   `json:"partial,omitempty"`
	CostSource      string `json:"cost_source,omitempty"`
	CostEstimated   bool   `json:"cost_estimated,omitempty"`
	MissingCosts    bool   `json:"missing_costs,omitempty"`
	Inferred        bool   `json:"inferred,omitempty"`
	AccountInferred bool   `json:"account_inferred,omitempty"`
	Shared          bool   `json:"shared,omitempty"`
	KeyOnly         bool   `json:"key_only,omitempty"`
}

type UpMonBillingSeriesPoint struct {
	Day               string            `json:"day"`
	Total             UpMonProfitMetric `json:"total"`
	ObservedChannels  int               `json:"observed_channels"`
	KeyOnlyChannels   int               `json:"key_only_channels"`
	TotalChannels     int               `json:"total_channels"`
	UnattributedSpend *decimal.Decimal  `json:"unattributed_spend"`
	UnresolvedSpend   *decimal.Decimal  `json:"unresolved_spend"`
	PartialCosts      bool              `json:"partial_costs"`
}

type UpMonBillingHistory struct {
	BillingSeries []UpMonBillingSeriesPoint `json:"billing_series"`
	Timezone      string                    `json:"timezone"`
	AsOf          time.Time                 `json:"as_of"`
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
	data, err := reader.ReadDailyProfit(ctx, start, end)
	if err != nil {
		return nil, err
	}
	result := data.aggregate()
	result.Day, result.Today, result.Timezone, result.AsOf = day, today, tz, now.UTC()
	return result, nil
}

// BillingHistory reads an inclusive date range on the site accounting calendar.
func (s *UpMonAdminService) BillingHistory(ctx context.Context, fromDay, toDay string) (*UpMonBillingHistory, error) {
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
	days, err := reader.ReadDailyProfitRange(ctx, start, end)
	if err != nil {
		return nil, err
	}
	result.BillingSeries = make([]UpMonBillingSeriesPoint, 0, len(days))
	for _, day := range slices.Sorted(maps.Keys(days)) {
		data := days[day]
		ledger := data.ledger()
		ledger.addKeyDebits(data, nil)
		point := ledger.billingPoint(data, nil)
		point.Day = day
		result.BillingSeries = append(result.BillingSeries, point)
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

// Sum all intervals of an account on the same group and key for the selected day.
type upMonProfitAccount struct {
	account, group, key int64
}

func (b UpMonProfitBinding) accountKey() upMonProfitAccount {
	return upMonProfitAccount{b.AccountID, b.GroupID, b.KeyID}
}

type upMonProfitBucket struct {
	spend                      decimal.Decimal
	cost                       *decimal.Decimal
	costSource                 string
	costEstimated              bool
	missingCosts               bool
	inferred, partial, keyOnly bool
	reason                     string
}

func (b *upMonProfitBucket) addSpend(spend UpMonProfitSpend) {
	b.spend = b.spend.Add(spend.Amount)
	if spend.Inferred && !spend.Amount.IsZero() {
		b.inferred = true
	}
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
	case row.Amount.IsNegative():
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
		b.partial = row.Partial || imported || b.keyOnly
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
	if b.reason == "no_binding" && b.cost == nil {
		return m
	}
	m.SiteSpend = &b.spend
	m.Inferred = b.inferred
	if m.UpstreamCost != nil {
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
	channelID, groupID int64
	shared             bool
}

type upMonProfitChannel struct {
	upMonProfitBucket
	kind            string
	keyDebits       upMonProfitBucket
	coveredKeySpend decimal.Decimal
}

// A key belongs to one channel. It may pay for several accounts, or move
// between groups during a day, while upstream exposes only one daily debit.
type upMonProfitLedger struct {
	channels     map[int64]*upMonProfitChannel
	groups       map[int64]*upMonProfitBucket
	keys         map[int64]*upMonProfitKey
	bindings     map[int64]UpMonProfitBinding
	accounts     map[upMonProfitAccount]*upMonProfitBucket
	intervals    map[int64]*upMonProfitBucket
	total        upMonProfitBucket
	unattributed decimal.Decimal
}

func (d *UpMonDailyProfitData) ledger() *upMonProfitLedger {
	l := &upMonProfitLedger{
		channels:  make(map[int64]*upMonProfitChannel, len(d.Channels)),
		groups:    make(map[int64]*upMonProfitBucket, len(d.Groups)),
		keys:      make(map[int64]*upMonProfitKey),
		bindings:  make(map[int64]UpMonProfitBinding, len(d.Bindings)),
		accounts:  make(map[upMonProfitAccount]*upMonProfitBucket),
		intervals: make(map[int64]*upMonProfitBucket),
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
	for _, row := range d.Spends {
		l.addSpend(row)
	}
	for _, row := range d.Costs {
		channel := l.channels[row.ChannelID]
		if channel == nil || d.MismatchedChannels[row.ChannelID] {
			continue
		}
		if row.KeyID == 0 {
			channel.setCost(row, channel.kind)
		} else if key := l.keys[row.KeyID]; key != nil {
			if key.channelID == row.ChannelID {
				key.setCost(row, channel.kind)
			}
		} else {
			// A recorded key debit survives rebinding or removal of the last binding.
			// It belongs to the channel, with no group or account attribution.
			var debit upMonProfitBucket
			debit.setCost(row, channel.kind)
			channel.keyDebits.addCost(&debit)
		}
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
	l.accounts[b.accountKey()] = &upMonProfitBucket{}
	if !b.Active {
		l.intervals[b.ID] = &upMonProfitBucket{}
	}
	if b.KeyID == 0 {
		if group.reason == "" {
			group.reason = "no_key"
		}
		group.partial = true
		group.missingCosts = true
		channel.keyDebits.missingCosts = true
		return
	}
	key := l.keys[b.KeyID]
	if key == nil {
		l.keys[b.KeyID] = &upMonProfitKey{channelID: b.ChannelID, groupID: b.GroupID}
		return
	}
	// One daily debit can cover multiple binding intervals of the same account.
	key.shared = true
	if key.groupID != b.GroupID {
		l.groups[key.groupID].reason, group.reason = "shared_group", "shared_group"
	}
}

func (l *upMonProfitLedger) addSpend(row UpMonProfitSpend) {
	// Reconstructing which channel a debit belongs to never changes site revenue.
	l.total.spend = l.total.spend.Add(row.Amount)
	b, ok := l.bindings[row.BindingID]
	if !ok {
		l.unattributed = l.unattributed.Add(row.Amount)
		return
	}
	l.accounts[b.accountKey()].addSpend(row)
	if !b.Active && !row.Inferred {
		l.intervals[b.ID].addSpend(row)
	}
	l.channels[b.ChannelID].addSpend(row)
	l.groups[b.GroupID].addSpend(row)
	if key := l.keys[b.KeyID]; key != nil {
		key.addSpend(row)
	}
}

// Count each key once per group. Always prefer the full channel bill to
// partial coverage from the subset of upstream keys used by this site.
func (d *UpMonDailyProfitData) aggregate() *UpMonDailyProfit {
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
		own := l.accounts[b.accountKey()]
		if !b.Active {
			own = l.intervals[id]
		}
		m := report.Keys[b.KeyID]
		if b.KeyID == 0 {
			own.reason = "no_key"
			m = own.metric(d.HistoryUnavailable)
		}
		if !d.HistoryUnavailable {
			m.AccountSpend = &own.spend
			m.AccountInferred = own.inferred
		}
		report.Bindings[id] = m
	}
	report.UpMonBillingSeriesPoint = l.billingPoint(d, report.Channels)
	return report
}

func (l *upMonProfitLedger) addKeyDebits(data *UpMonDailyProfitData, keys map[int64]UpMonProfitMetric) {
	for id, key := range l.keys {
		if data.MismatchedChannels[key.channelID] {
			key.reason = "timezone_mismatch"
		}
		channel := l.channels[key.channelID]
		channel.keyDebits.addCost(&key.upMonProfitBucket)
		if key.cost != nil {
			channel.coveredKeySpend = channel.coveredKeySpend.Add(key.spend)
		}
		if keys == nil {
			continue
		}
		group := l.groups[key.groupID]
		if group.reason != "shared_group" {
			group.addCost(&key.upMonProfitBucket)
		}
		metric := key.metric(data.HistoryUnavailable)
		metric.Shared = key.shared
		keys[id] = metric
	}
}

func (l *upMonProfitLedger) billingPoint(data *UpMonDailyProfitData, channels map[int64]UpMonProfitMetric) UpMonBillingSeriesPoint {
	point := UpMonBillingSeriesPoint{TotalChannels: len(data.Channels)}
	unresolved := decimal.Zero
	if !data.HistoryUnavailable {
		point.UnattributedSpend = &l.unattributed
		point.UnresolvedSpend = &unresolved
	}
	l.total.partial = !l.unattributed.IsZero()
	for id, channel := range l.channels {
		if data.MismatchedChannels[id] && channel.reason != "no_binding" {
			channel.reason = "timezone_mismatch"
		} else if channel.cost == nil && channel.keyDebits.cost != nil {
			channel.addCost(&channel.keyDebits)
			channel.partial, channel.keyOnly = true, true
			point.KeyOnlyChannels++
			unresolved = unresolved.Add(channel.spend.Sub(channel.coveredKeySpend))
		}
		if channel.cost != nil {
			point.ObservedChannels++
		} else {
			unresolved = unresolved.Add(channel.spend)
		}
		point.PartialCosts = point.PartialCosts || channel.cost == nil || channel.partial
		l.total.addCost(&channel.upMonProfitBucket)
		if channels != nil {
			channels[id] = channel.metric(data.HistoryUnavailable)
		}
	}
	// Coverage counts describe the mixture of full bills and key debits.
	l.total.reason, l.total.keyOnly = "", false
	point.Total = l.total.metric(data.HistoryUnavailable)
	return point
}
