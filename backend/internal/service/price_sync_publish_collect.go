package service

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"time"
)

func (s *ModelPricingSyncService) syncPublished(ctx context.Context) (applied int, err error) {
	defer func() { s.recordRun(err, applied) }()
	start, err := s.PublishedSettings(ctx)
	if err != nil {
		return 0, err
	}
	c := s.cfg.Collector
	if c == nil {
		return 0, fmt.Errorf("no price collector configured")
	}
	collection, fetchErr := c(ctx, s.fetcher, s.cfg.RegistryURL, start)
	if fetchErr != nil {
		return 0, fetchErr
	} // offline: preserve the original verification time
	_, err = s.publish(ctx, func(h *priceSyncRevision) (bool, error) {
		if h.Revision != start.Revision {
			return false, ErrPriceSyncConflict
		} // never replay a late response
		now := time.Now().UTC()
		if len(collection.SourceErrors) == 0 {
			collection.SourceErrors = nil
		}
		changed := !priceSyncEqual(collection.SourceErrors, h.SourceErrors)
		h.SourceErrors = collection.SourceErrors
		legacyChanged, err := s.reconcileLegacyPrices(ctx, h, &collection)
		if err != nil {
			return false, err
		}
		changed = changed || legacyChanged
		keys := map[string]bool{}
		for k := range h.Models {
			keys[k] = true
		}
		for k := range collection.Quotes {
			keys[k] = true
		}
		for k := range collection.Problems {
			keys[k] = true
		}
		for k := range collection.NativeModels {
			keys[k] = true
		}
		for _, k := range sortedStrings(keys) {
			m := h.Models[k]
			if m == nil {
				m = &priceSyncModel{Mode: "auto"}
				h.Models[k] = m
				changed = true
			}
			if collection.NativeModels[k] && !m.NativeCNY {
				m.NativeCNY = true
				changed = true
			}
			q, ok := collection.Quotes[k]
			issue := collection.Problems[k]
			if !ok && issue == "" {
				issue = "本轮缺少可信同型号报价"
			}
			// An external file row has no V2 ownership. Keep its original
			// ownership/pending diagnosis instead of replacing it with a
			// transient per-run source message.
			if m.External && m.Issue != "" && issue != "" {
				issue = m.Issue
			}
			if ok && issue == "" {
				if prev := m.Auto; prev != nil && prev.Evidence == q.Evidence {
					candidate := q
					candidate.VerifiedAt = prev.VerifiedAt
					if !priceSyncEqual(candidate, prev) {
						issue = "同一来源证据对应不同报价"
					} else if q.VerifiedAt.After(prev.VerifiedAt) && q.VerifiedAt.Sub(prev.VerifiedAt) < priceSyncMaxAge/2 {
						// Do not append a whole revision every tick for the same evidence.
						q.VerifiedAt = prev.VerifiedAt
					}
				}
				if (m.NativeCNY && q.Currency != "CNY") || (!h.Settings.Enabled && q.Currency == "CNY") {
					issue = "人民币策略与报价不符"
				} else if e := priceSyncValid(k, &q, m.Auto, now); e != nil {
					issue = e.Error()
				} else if m.Auto != nil && (q.VerifiedAt.Before(m.Auto.VerifiedAt) || (q.VerifiedAt.Equal(m.Auto.VerifiedAt) && !priceSyncEqual(q, m.Auto))) {
					issue = "旧报价或同一核验时间的冲突报价"
				}
			}
			if issue == "" && m.Mode == "manual" && !m.External && m.Effective != nil && m.Effective.BillingMode == q.BillingMode {
				if e := priceSyncValid(k, &q, m.Effective, now); e != nil {
					issue = e.Error()
				}
			}
			if issue != "" {
				if m.LegacyQuarantine != nil {
					issue = m.Issue
				}
				// A first-party document that proves this exact SKU carries a
				// meter the managed tariff cannot express contradicts the
				// projection the previous revision billed from, and it refutes
				// the automatic quote itself. Stop using it rather than keep
				// settling cache hits at the stale rate. This holds for the
				// first contradictory sync too, where no prior Auto exists: the
				// same-named base catalog row must not bill either, so its
				// projection is retired as well.
				//
				// It also holds while an operator card is selling the SKU. The
				// card is an independent selling price and keeps billing, but
				// leaving the disproved Auto in the revision let a later card
				// deletion restore it: the row would fall back to a tariff a
				// first-party document already disproved. Only a new verified
				// quote may republish the automatic price.
				if !m.External && m.LegacyQuarantine == nil && !m.LegacyAuto && officialContradictedTariff(issue) {
					_, manual := h.Settings.ManualOverrides[k]
					if m.Auto != nil {
						m.Auto = nil
						changed = true
					}
					m.PreserveRestoreProjection = false
					if !manual {
						if m.Effective != nil || m.Mode != "auto" {
							m.Effective = nil
							m.Mode = "auto"
							changed = true
						}
					}
				}
				// Whatever the diagnosis says, a native CNY automatic SKU that
				// ends this round without a billable quote may not keep a
				// projection either: the retired rate, the unlisted row and the
				// unavailable sub-source are all "no supported tariff", and the
				// leftover override layer would bill a rate no document stands
				// behind. A verified quote republishes the row on a later round;
				// a manual card is excluded by the predicate itself.
				if priceSyncWithheldModel(h, k, m) {
					m.PreserveRestoreProjection = false
					if _, projected := h.Entries[k]; projected {
						delete(h.Entries, k)
						applied++
						changed = true
					}
				}
				if m.Issue != issue {
					m.Issue = issue
					changed = true
				}
				continue
			}
			if !m.External && m.Issue != "" {
				m.Issue = ""
				changed = true
			}
			// A verified quote republishes the row, so the durable withholding
			// tombstone for this SKU no longer describes the revision.
			if h.releaseWithheld(k) {
				changed = true
			}
			keepRestoreProjection := m.Mode == "auto" && m.PreserveRestoreProjection && samePriceSyncTariff(m.Auto, &q)
			if !priceSyncEqual(m.Auto, q) {
				m.Auto = &q
				changed = true
			}
			if q.Currency == "CNY" && !m.NativeCNY {
				m.NativeCNY = true
				changed = true
			}
			if m.External {
				continue
			}
			if p, manual := h.Settings.ManualOverrides[k]; manual {
				if !p.AutoRestore {
					continue
				}
				if e := restorePriceSync(k, m, now, h.Entries[k], p); e != nil {
					continue
				}
				delete(h.Settings.ManualOverrides, k)
				changed = true
			} else {
				m.Mode = "auto"
				if keepRestoreProjection {
					effective := *m.Auto
					effective.Rates, effective.Tiers = m.Effective.Rates, m.Effective.Tiers
					m.Effective = &effective
				} else {
					m.Effective = m.Auto
					m.PreserveRestoreProjection = false
				}
			}
			// A verified quote replaces the whole row, including a prior legacy
			// quarantine marker. Clear the policy state in the same revision.
			if m.LegacyAuto || m.LegacyQuarantine != nil {
				m.LegacyAuto = false
				m.LegacyQuarantine = nil
				changed = true
			}
			if m.preserveLegacyRestoreEntry(h.Entries[k]) {
				continue
			}
			row, e := priceSyncRender(h.Entries[k], m.Effective, nil, m.NativeCNY)
			if e != nil {
				return false, e
			}
			if !samePriceSyncRow(h.Entries[k], row) {
				applied++
				h.Entries[k] = row
				changed = true
			}
		}
		return changed, nil
	})
	if err != nil {
		return 0, err
	}
	return applied, nil
}

func samePriceSyncRow(a, b json.RawMessage) bool {
	if priceSyncEqual(a, b) {
		return true
	}
	var x, y map[string]any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}
