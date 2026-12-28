package service

import (
	"context"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// UpMonBusinessDayStart finds the first instant on or after the requested local date.
// Midnight itself can be skipped or repeated when a zone changes offset.
func UpMonBusinessDayStart(day time.Time, loc *time.Location) time.Time {
	midnight := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.UTC)
	for cursor := midnight.Add(-24 * time.Hour).In(loc); ; {
		_, offset := cursor.Zone()
		_, zoneEnd := cursor.ZoneBounds()
		start := midnight.Add(-time.Duration(offset) * time.Second)
		if start.Before(cursor) {
			return cursor
		}
		if zoneEnd.IsZero() || start.Before(zoneEnd) {
			return start
		}
		cursor = zoneEnd
	}
}

// UpMonDebitBasis captures the units and the exact rate used on the observed day.
// Only a digest of the name used by NewAPI's historical filter is retained.
type UpMonDebitBasis struct {
	ChannelRevision int64               `json:"channel_revision"`
	Raw             decimal.Decimal     `json:"raw"`
	Conversion      UpMonCostConversion `json:"conversion"`
	TokenNameHash   string              `json:"token_name_hash,omitempty"`
}

// ValidFor verifies that the saved receipt reproduces the row before a subsequent
// query can advance it. A new configuration or a changed unit invalidates it.
func (b UpMonDebitBasis) ValidFor(channelType string, channelRevision int64, isKey bool, amount decimal.Decimal) bool {
	c := b.Conversion
	if channelRevision <= 0 || b.ChannelRevision != channelRevision || b.Raw.IsNegative() || !c.Multiplier.IsPositive() {
		return false
	}
	if c.Mode != upMonRechargeMultiplierModeDivide && c.Mode != upMonRechargeMultiplierModeMultiply {
		return false
	}
	switch UpMonChannelType(channelType) {
	case UpMonTypeSub2API:
		if c.QuotaPerUnit != nil || b.TokenNameHash != "" {
			return false
		}
	case UpMonTypeNewAPI:
		if c.QuotaPerUnit == nil || !c.QuotaPerUnit.IsPositive() || isKey != (b.TokenNameHash != "") {
			return false
		}
	default:
		return false
	}
	return c.Normalize(&b.Raw).Equal(amount)
}

func (r *UpMonRefreshResult) ChannelDebitBasis() *UpMonDebitBasis {
	c := r.Costs
	if c == nil || c.Currency != "USD" || c.Unverified || !upMonValidAmount(c.TodayCost) || c.TodayRaw == nil || c.Conversion == nil || c.TodayCostDecimal == nil {
		return nil
	}
	basis := UpMonDebitBasis{ChannelRevision: r.ChannelRevision, Raw: *c.TodayRaw, Conversion: *c.Conversion}
	if !basis.ValidFor(r.ChannelType, r.ChannelRevision, false, *c.TodayCostDecimal) {
		return nil
	}
	return &basis
}

func (r *UpMonRefreshResult) KeyDebitBasis(d *UpMonKeyDebit) *UpMonDebitBasis {
	if d == nil || d.Currency != "USD" || d.Unverified || !upMonValidAmount(d.Amount) || d.RawAmount == nil || d.Conversion == nil || d.AmountDecimal == nil {
		return nil
	}
	basis := UpMonDebitBasis{ChannelRevision: r.ChannelRevision, Raw: *d.RawAmount, Conversion: *d.Conversion}
	if strings.TrimSpace(d.TokenName) != "" {
		basis.TokenNameHash = upMonSHA256Hex(d.TokenName)
	}
	if !basis.ValidFor(r.ChannelType, r.ChannelRevision, true, *d.AmountDecimal) {
		return nil
	}
	return &basis
}

func (d *UpMonKeyDebit) matchesDay(id int64, day, timezone string) bool {
	return d != nil && upMonValidAmount(d.Amount) && d.RemoteKeyID == id && d.Scope == UpMonKeyScopeRange &&
		!d.Cumulative && strings.TrimSpace(d.Currency) != "" && d.StartDate == day && d.EndDate == day && d.Timezone == timezone
}

// UpMonDayCheck identifies an incomplete account or key row. RemoteKeyID is the
// upstream key ID, zero for an account. ID and Revision protect the local row.
type UpMonDayCheck struct {
	ID, Revision, RemoteKeyID int64
	Day                       string
	Basis                     UpMonDebitBasis
}

type UpMonClosedDebit struct {
	Check       UpMonDayCheck
	Raw, Amount decimal.Decimal
}

type upMonDayReader interface {
	UpMonConnector
	RawDayCost(context.Context, *UpMonChannelConfig, *UpMonSession, string) (*decimal.Decimal, error)
}

// A Sub2API server parses local midnight and adds a calendar day to it. Around
// zones that skip or repeat midnight this may include part of a different day.
func upMonCheckDay(cfg *UpMonChannelConfig) string {
	today, err := time.Parse(time.DateOnly, cfg.BusinessDay)
	loc, zoneErr := loadUpMonTimezone(cfg.Timezone)
	if err != nil || zoneErr != nil || cfg.Timezone == "Local" {
		return ""
	}
	yesterday := today.AddDate(0, 0, -1)
	day := yesterday.Format(time.DateOnly)
	begin, end := UpMonBusinessDayStart(yesterday, loc), UpMonBusinessDayStart(today, loc)
	if !end.After(begin) || begin.In(loc).Format(time.DateOnly) != day || end.Add(-time.Nanosecond).In(loc).Format(time.DateOnly) != day {
		return ""
	}
	// A rollback shortly after local midnight can split the date in two.
	for t := begin.Add(-24 * time.Hour); t.Before(end.Add(24 * time.Hour)); {
		_, next := t.In(loc).ZoneBounds()
		if next.IsZero() || !next.After(t) {
			break
		}
		inWindow := !next.Before(begin) && next.Before(end)
		if inWindow != (next.In(loc).Format(time.DateOnly) == day) {
			return ""
		}
		t = next
	}
	if cfg.Type == UpMonTypeSub2API {
		start, err := time.ParseInLocation(time.DateOnly, day, loc)
		if err != nil || !start.Equal(begin) || !start.AddDate(0, 0, 1).Equal(end) {
			return ""
		}
	}
	return day
}

func (r *UpMonRefreshResult) checkPreviousDay(ctx context.Context, conn UpMonConnector, cfg *UpMonChannelConfig, session *UpMonSession, checks []UpMonDayCheck) {
	reader, ok := conn.(upMonDayReader)
	if !ok || r.LoginFailed || r.Costs == nil || !upMonValidAmount(r.Costs.TodayCost) || ctx.Err() != nil {
		return
	}
	day := upMonCheckDay(cfg)
	if day == "" {
		return
	}
	// Keep a slow historical read inside the existing lease, after today's work.
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	for _, check := range checks {
		if ctx.Err() != nil {
			return
		}
		if check.Day != day || check.Basis.ChannelRevision != r.ChannelRevision || check.RemoteKeyID < 0 {
			continue
		}
		raw, err := check.read(ctx, reader, cfg, session)
		if err != nil {
			if upMonStopDayChecks(err) {
				return
			}
			continue
		}
		// An empty or truncated log can yield a successful zero response. Never
		// replace a larger observation or substitute this morning's conversion.
		if raw == nil || raw.IsNegative() || raw.LessThan(check.Basis.Raw) || ctx.Err() != nil {
			continue
		}
		amount := check.Basis.Conversion.Normalize(raw)
		if _, err := upMonSub2CostFloat(amount, nil); err != nil {
			continue
		}
		r.ClosedDebits = append(r.ClosedDebits, UpMonClosedDebit{Check: check, Raw: *raw, Amount: *amount})
	}
}

func (c UpMonDayCheck) read(ctx context.Context, reader upMonDayReader, cfg *UpMonChannelConfig, session *UpMonSession) (*decimal.Decimal, error) {
	if c.RemoteKeyID == 0 {
		return reader.RawDayCost(ctx, cfg, session, c.Day)
	}
	d, err := reader.GetKeyDebit(ctx, cfg, session, c.RemoteKeyID, c.Day, c.Day, cfg.Timezone)
	if err != nil || !d.matchesDay(c.RemoteKeyID, c.Day, cfg.Timezone) || d.Reason != "" {
		return nil, err
	}
	if cfg.Type == UpMonTypeNewAPI && (d.TokenName == "" || upMonSHA256Hex(d.TokenName) != c.Basis.TokenNameHash) {
		return nil, nil
	}
	return d.RawAmount, nil
}

func upMonStopDayChecks(err error) bool {
	switch UpMonErrorKindOf(err) {
	case UpMonErrRateLimited, UpMonErrSessionLimit, UpMonErrNetwork, UpMonErrUpstream5xx:
		return true
	}
	return UpMonIsLoginFailure(err)
}
