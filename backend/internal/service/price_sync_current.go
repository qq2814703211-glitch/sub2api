package service

import (
	"maps"
	"slices"
	"time"
)

type priceSyncCurrentPrice struct {
	WindowIndex int                `json:"window_index"`
	Rates       map[string]float64 `json:"rates"`
	ValidUntil  string             `json:"valid_until,omitempty"`
	Error       string             `json:"error,omitempty"`
}

func (s *PricingService) addPriceSyncCurrentPrices(status map[string]any, head *priceSyncRevision) {
	if head == nil || s == nil {
		return
	}
	unavailable, _ := status["native_currency_unavailable"].(map[string]string)
	rows, at := s.priceSyncCurrentRows(head, unavailable)
	if len(rows) == 0 {
		return
	}
	current := make(map[string]priceSyncCurrentPrice, len(rows))
	for model, row := range rows {
		current[model] = row.currentPriceAt(at)
	}
	status["evaluated_at"] = at.Format(time.RFC3339Nano)
	status["current_prices"] = current
}

func (s *PricingService) priceSyncCurrentRows(head *priceSyncRevision, unavailable map[string]string) (map[string]*LiteLLMModelPricing, time.Time) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	// During publication, the billing catalog can advance before the status
	// revision. A base catalog refresh may clear the revision marker, so also
	// check that the live windows still have the effective card's order and times.
	if s.catalogRevision != "" && s.catalogRevision != head.Revision {
		return nil, time.Time{}
	}
	var rows map[string]*LiteLLMModelPricing
	for model, row := range head.Models {
		if row == nil || row.Effective == nil || len(row.Effective.Windows) == 0 || unavailable[model] != "" || row.LegacyQuarantine != nil {
			continue
		}
		price, err := s.catalogPriceLocked(model, true, true)
		if err != nil || price == nil || price.legacyQuarantine != "" || price.TokenPricingAbsent || price.GloryBillingMode.isCatalogUnit() {
			continue
		}
		if !price.tariff.hasWindowOrder(row.Effective.Windows) {
			continue
		}
		if rows == nil {
			rows = make(map[string]*LiteLLMModelPricing)
		}
		rows[model] = price
	}
	return rows, time.Now().UTC()
}

func (t *priceSyncTariff) hasWindowOrder(windows []PriceSyncWindow) bool {
	return t != nil && slices.EqualFunc(t.windows, windows, func(window tariffWindow, effective PriceSyncWindow) bool {
		rule := window.rule
		return rule.Timezone == effective.Timezone && rule.Start == effective.Start && rule.End == effective.End &&
			rule.ExcludeCNHolidays == effective.ExcludeCNHolidays && slices.Equal(rule.Weekdays, effective.Weekdays)
	})
}

func (row *LiteLLMModelPricing) currentPriceAt(at time.Time) priceSyncCurrentPrice {
	t := row.tariff
	index, err := t.windowIndexAt(at)
	if err != nil {
		return priceSyncCurrentPrice{WindowIndex: -1, Rates: map[string]float64{}, ValidUntil: nextPriceSyncMinute(at).Format(time.RFC3339), Error: err.Error()}
	}
	var rates map[string]float64
	if index >= 0 {
		rates = maps.Clone(t.windows[index].rule.Rates)
	} else {
		// Billing takes the default rates from the installed row. Case-folded
		// catalog merges can have populated these two fields after parsing.
		rates = maps.Clone(t.base)
		rates[officialInput] = row.InputCostPerToken
		rates[officialOutput] = row.OutputCostPerToken
	}
	quote := priceSyncCurrentPrice{WindowIndex: index, Rates: rates}
	if next := t.nextWindowChange(at, index); !next.IsZero() {
		quote.ValidUntil = next.UTC().Format(time.RFC3339)
	}
	return quote
}

func nextPriceSyncMinute(at time.Time) time.Time {
	return at.UTC().Truncate(time.Minute).Add(time.Minute)
}

// Enumerate possible changes and ask the billing selector about each. Zone
// transitions are events themselves so skipped and repeated wall times work
// without assuming that a local clock reading identifies a unique instant.
func (t *priceSyncTariff) nextWindowChange(at time.Time, index int) time.Time {
	if len(t.windows) == 1 {
		w := t.windows[0]
		if w.start == 0 && w.end == 24*60 && w.days == 0 && !w.rule.ExcludeCNHolidays {
			return time.Time{}
		}
	}
	horizon := at.Add(14 * 24 * time.Hour)
	for cursor := at; cursor.Before(horizon); {
		var next time.Time
		add := func(candidate time.Time) {
			if candidate.After(cursor) && (next.IsZero() || candidate.Before(next)) {
				next = candidate
			}
		}
		for _, window := range t.windows {
			local := cursor.In(window.zone)
			add(nextTariffWallClock(local, window.start))
			add(nextTariffWallClock(local, window.end))
			_, zoneChange := local.ZoneBounds()
			add(zoneChange)
			if window.rule.ExcludeCNHolidays {
				add(nextTariffWallClock(cursor.In(tariffBeijing), 0))
			}
		}
		if next.IsZero() || next.After(horizon) {
			break
		}
		if selected, err := t.windowIndexAt(next); err != nil || selected != index {
			return next
		}
		cursor = next
	}
	// The actual next change can be beyond the bounded search. The response
	// gives the client a short recheck deadline in that case.
	return nextPriceSyncMinute(at)
}

// Advance to a clock reading assuming the current zone offset. The caller
// re-evaluates at any intervening offset change before using that result.
func nextTariffWallClock(local time.Time, minute int) time.Time {
	const daySeconds = 24 * 60 * 60
	currentSecond := local.Hour()*60*60 + local.Minute()*60 + local.Second()
	delta := (minute*60 - currentSecond + daySeconds) % daySeconds
	if delta == 0 {
		delta = daySeconds
	}
	return local.Add(time.Duration(delta)*time.Second - time.Duration(local.Nanosecond()))
}
