package service

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
)

const maxPriceSyncManualWindows = 24

// CNYOfficialManualTimeWindow applies a multiplier to the configured token
// rates. Weekdays follow time.Weekday and refer to the start of the window.
type CNYOfficialManualTimeWindow struct {
	Timezone          string  `json:"timezone"`
	Weekdays          []int   `json:"weekdays,omitempty"`
	Start             string  `json:"start"`
	End               string  `json:"end"`
	ExcludeCNHolidays bool    `json:"exclude_cn_holidays,omitempty"`
	Multiplier        float64 `json:"multiplier"`
}

type priceSyncManualWindowsJSON []CNYOfficialManualTimeWindow

func (w *priceSyncManualWindowsJSON) UnmarshalJSON(raw []byte) error {
	if *w != nil {
		return fmt.Errorf("duplicate time_windows")
	}
	var list []CNYOfficialManualTimeWindow
	if err := json.Unmarshal(raw, &list); err != nil {
		return fmt.Errorf("time_windows: %w", err)
	}
	if list == nil {
		return fmt.Errorf("time_windows must be an array")
	}
	*w = list
	return nil
}

func (w *CNYOfficialManualTimeWindow) UnmarshalJSON(raw []byte) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	if token, err := d.Token(); err != nil || token != json.Delim('{') {
		return fmt.Errorf("price window must be an object")
	}
	var parsed CNYOfficialManualTimeWindow
	var days tariffWeekdays
	var holiday tariffBool
	seen := make(map[string]bool, 6)
	for d.More() {
		token, err := d.Token()
		if err != nil {
			return err
		}
		key, ok := token.(string)
		if !ok {
			return fmt.Errorf("price window field name must be a string")
		}
		if seen[key] {
			return fmt.Errorf("duplicate price window field %q", key)
		}
		seen[key] = true
		var field any
		switch key {
		case "timezone":
			field = &parsed.Timezone
		case "weekdays":
			field = &days
		case "start":
			field = &parsed.Start
		case "end":
			field = &parsed.End
		case "exclude_cn_holidays":
			field = &holiday
		case "multiplier":
			field = &parsed.Multiplier
		default:
			return fmt.Errorf("unknown price window field %q", key)
		}
		if err := d.Decode(field); err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
	}
	if _, err := d.Token(); err != nil {
		return err
	}
	parsed.Weekdays, parsed.ExcludeCNHolidays = days, bool(holiday)
	*w = parsed
	return nil
}

func validatePriceSyncManualWindows(p CNYOfficialManualPrice) error {
	windows := p.TimeWindows
	if len(windows) == 0 {
		return nil
	}
	if p.BillingMode != "" && p.BillingMode != "token" {
		return fmt.Errorf("time_windows requires token billing")
	}
	if cnyOfficialManualLongContext(p) != nil {
		return fmt.Errorf("time_windows cannot be combined with long context pricing")
	}
	if len(windows) > maxPriceSyncManualWindows {
		return fmt.Errorf("time_windows supports at most %d windows", maxPriceSyncManualWindows)
	}
	if _, err := loadChannelTimePricingLocation(windows[0].Timezone); err != nil {
		return fmt.Errorf("time_windows timezone: %w", err)
	}

	// Compare the repeating local week before holiday exclusions. Each minute
	// records its window number, including overnight ranges that wrap Sunday.
	const minutesPerDay = 24 * 60
	var occupied [7 * minutesPerDay]uint8
	for i, w := range windows {
		if w.Timezone != windows[0].Timezone {
			return fmt.Errorf("time_windows[%d] must use the same timezone as the first window", i)
		}
		if w.Multiplier <= 0 || !priceSyncFinite(w.Multiplier) {
			return fmt.Errorf("time_windows[%d].multiplier must be finite and greater than zero", i)
		}
		start, startOK := tariffMinute(w.Start, false)
		end, endOK := tariffMinute(w.End, true)
		if !startOK || !endOK || start == end {
			return fmt.Errorf("time_windows[%d] requires distinct HH:MM bounds, allowing 24:00 only as the end", i)
		}
		if end < start {
			end += minutesPerDay
		}
		if w.Weekdays != nil && len(w.Weekdays) == 0 {
			return fmt.Errorf("time_windows[%d].weekdays must be a non-empty list when supplied", i)
		}
		var days uint8
		for _, d := range w.Weekdays {
			if d < 0 || d > 6 || days&(1<<d) != 0 {
				return fmt.Errorf("time_windows[%d] has an invalid or duplicate weekday", i)
			}
			days |= 1 << d
		}
		for day := 0; day < 7; day++ {
			if days != 0 && days&(1<<day) == 0 {
				continue
			}
			for minute := day*minutesPerDay + start; minute < day*minutesPerDay+end; minute++ {
				idx := minute % len(occupied)
				if prev := occupied[idx]; prev != 0 {
					return fmt.Errorf("time_windows[%d] overlaps time_windows[%d]", i, prev-1)
				}
				occupied[idx] = uint8(i + 1)
			}
		}
	}
	return nil
}

func priceSyncManualWindows(windows []CNYOfficialManualTimeWindow, base map[string]float64) ([]PriceSyncWindow, error) {
	out := make([]PriceSyncWindow, 0, len(windows))
	for i, w := range windows {
		rates := make(map[string]float64, len(base))
		for k, v := range base {
			if !tariffTokenField(k) {
				continue
			}
			value := v * w.Multiplier
			if !priceSyncFinite(value) || (v > 0 && value == 0) {
				return nil, fmt.Errorf("time_windows[%d] produces an unrepresentable rate for %s", i, k)
			}
			rates[k] = value
		}
		out = append(out, PriceSyncWindow{
			Timezone: w.Timezone, Weekdays: slices.Clone(w.Weekdays), Start: w.Start, End: w.End,
			ExcludeCNHolidays: w.ExcludeCNHolidays, Rates: rates,
		})
	}
	return out, nil
}

func mergePriceSyncManualWindows(cards, previous map[string]CNYOfficialManualPrice) {
	for key, p := range cards {
		if p.TimeWindows == nil {
			if prior, found := priceSyncManualOverride(previous, key); found {
				p.TimeWindows = prior.TimeWindows
			}
		}
		if len(p.TimeWindows) == 0 {
			p.TimeWindows = nil
		}
		cards[key] = p
	}
}
