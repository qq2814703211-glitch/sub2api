package service

import (
	"context"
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

type UpMonProfitMetric struct {
	SiteSpend    *decimal.Decimal `json:"site_spend"`
	UpstreamCost *decimal.Decimal `json:"upstream_cost"`
	Profit       *decimal.Decimal `json:"profit"`
	AccountSpend *decimal.Decimal `json:"account_spend,omitempty"`
	Reason       string           `json:"reason,omitempty"`
	Partial      bool             `json:"partial,omitempty"`
	Inferred     bool             `json:"inferred,omitempty"`
	Shared       bool             `json:"shared,omitempty"`
	KeyOnly      bool             `json:"key_only,omitempty"`
}

type UpMonDailyProfit struct {
	Day               string                      `json:"day"`
	Today             string                      `json:"today"`
	Timezone          string                      `json:"timezone"`
	AsOf              time.Time                   `json:"as_of"`
	Currency          string                      `json:"currency"`
	Total             UpMonProfitMetric           `json:"total"`
	ObservedChannels  int                         `json:"observed_channels"`
	KeyOnlyChannels   int                         `json:"key_only_channels"`
	TotalChannels     int                         `json:"total_channels"`
	UnattributedSpend *decimal.Decimal            `json:"unattributed_spend"`
	Channels          map[int64]UpMonProfitMetric `json:"channels"`
	Groups            map[int64]UpMonProfitMetric `json:"groups"`
	Bindings          map[int64]UpMonProfitMetric `json:"bindings"`
	Keys              map[int64]UpMonProfitMetric `json:"keys"`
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
	inferred, partial, keyOnly bool
	reason                     string
}

func (b *upMonProfitBucket) addSpend(spend UpMonProfitSpend) {
	b.spend = b.spend.Add(spend.Amount)
	b.inferred = b.inferred || spend.Inferred
}

func (b *upMonProfitBucket) setCost(row UpMonProfitCost, kind string) {
	// The imported monitor kept only converted amounts and the last sample
	// may predate midnight. Keep those snapshots visibly estimated.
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
		b.keyOnly = row.Source == UpMonProbeSource
		b.partial = row.Partial || imported || b.keyOnly
	}
}

func (b *upMonProfitBucket) addCost(item *upMonProfitBucket) {
	if item.cost == nil {
		b.partial = true
		if b.reason == "" {
			b.reason = item.reason
		}
		return
	}
	sum := *item.cost
	if b.cost != nil {
		sum = b.cost.Add(sum)
	}
	b.cost = &sum
	b.keyOnly = b.keyOnly || item.keyOnly
	b.partial = b.partial || item.partial
}

func (b *upMonProfitBucket) metric(historyUnavailable bool) UpMonProfitMetric {
	m := UpMonProfitMetric{
		UpstreamCost: b.cost, Reason: b.reason, Partial: b.partial, Inferred: b.inferred, KeyOnly: b.keyOnly,
	}
	if historyUnavailable {
		m.Reason = "history_unavailable"
		return m
	}
	if b.reason == "no_binding" {
		return m
	}
	m.SiteSpend = &b.spend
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
	kind      string
	keyDebits upMonProfitBucket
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
		} else if key := l.keys[row.KeyID]; key != nil && key.channelID == row.ChannelID {
			key.setCost(row, channel.kind)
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
		return
	}
	key := l.keys[b.KeyID]
	if key == nil {
		l.keys[b.KeyID] = &upMonProfitKey{channelID: b.ChannelID, groupID: b.GroupID}
		return
	}
	key.shared = true
	if key.groupID != b.GroupID {
		l.groups[key.groupID].reason, group.reason = "shared_group", "shared_group"
	}
}

func (l *upMonProfitLedger) addSpend(row UpMonProfitSpend) {
	l.total.addSpend(row)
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
		Currency: "USD", TotalChannels: len(d.Channels),
		Channels: make(map[int64]UpMonProfitMetric, len(d.Channels)),
		Groups:   make(map[int64]UpMonProfitMetric, len(d.Groups)),
		Bindings: make(map[int64]UpMonProfitMetric, len(d.Bindings)),
		Keys:     make(map[int64]UpMonProfitMetric, len(l.keys)),
	}
	if !d.HistoryUnavailable {
		report.UnattributedSpend = &l.unattributed
	}
	for id, key := range l.keys {
		if d.MismatchedChannels[key.channelID] {
			key.reason = "timezone_mismatch"
		}
		group := l.groups[key.groupID]
		if group.reason != "shared_group" {
			group.addCost(&key.upMonProfitBucket)
		}
		l.channels[key.channelID].keyDebits.addCost(&key.upMonProfitBucket)
		metric := key.metric(d.HistoryUnavailable)
		metric.Shared = key.shared
		report.Keys[id] = metric
	}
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
		}
		report.Bindings[id] = m
	}
	l.writeTotals(report, d)
	return report
}

func (l *upMonProfitLedger) writeTotals(report *UpMonDailyProfit, data *UpMonDailyProfitData) {
	l.total.partial = !l.unattributed.IsZero()
	for id, channel := range l.channels {
		if data.MismatchedChannels[id] && channel.reason != "no_binding" {
			channel.reason = "timezone_mismatch"
		} else if channel.cost == nil && channel.keyDebits.cost != nil {
			channel.cost = channel.keyDebits.cost
			channel.partial, channel.keyOnly = true, true
			report.KeyOnlyChannels++
		}
		if channel.cost != nil {
			report.ObservedChannels++
		}
		l.total.addCost(&channel.upMonProfitBucket)
		report.Channels[id] = channel.metric(data.HistoryUnavailable)
	}
	// Coverage counts describe the mixture of full bills and key debits.
	l.total.reason, l.total.keyOnly = "", false
	report.Total = l.total.metric(data.HistoryUnavailable)
}
