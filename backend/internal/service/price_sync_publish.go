package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

var ErrPriceSyncConflict = errors.New("价格修订已变更，请重新读取后保存")
var ErrPriceSyncInvalid = errors.New("无效价格配置")

// A nil returned payload means reconcile/read only. A non-nil payload appends
// an immutable head. Implementations must serialize callbacks across instances.
type PriceSyncPublishStore interface {
	WithPriceSyncHead(context.Context, func([]byte) (string, []byte, error)) error
}

type priceSyncModel struct {
	NativeCNY      bool            `json:"native_cny,omitempty"`
	Mode           string          `json:"mode"`
	Auto           *PriceSyncQuote `json:"auto,omitempty"`
	Effective      *PriceSyncQuote `json:"effective,omitempty"`
	Issue          string          `json:"issue,omitempty"`
	External       bool            `json:"external,omitempty"`
	ManualEvidence string          `json:"manual_baseline_evidence,omitempty"`
	// Re-verification of the same tariff must retain the projection that made
	// an equivalent restore safe, including the previous cache-write meters.
	PreserveRestoreProjection bool `json:"preserve_restore_projection,omitempty"`
	// LegacyAuto marks a V1 automatic CNY row whose current values still equal
	// the last cny-official sync write. LegacyQuarantine carries the proven
	// currency mismatch and the billing block status.
	LegacyAuto       bool                   `json:"legacy_auto,omitempty"`
	LegacyQuarantine *priceSyncLegacyStatus `json:"legacy_quarantine,omitempty"`
	// ScopeNoQuote records a completed collection without a publishable quote.
	// The row can still carry a previous Auto, Effective and catalog projection.
	ScopeNoQuote bool `json:"scope_no_quote,omitempty"`
}

type priceSyncRevision struct {
	Revision     string                     `json:"revision"`
	Parent       string                     `json:"parent,omitempty"`
	Settings     CNYOfficialPricingSettings `json:"settings"`
	Models       map[string]*priceSyncModel `json:"models"`
	Entries      map[string]json.RawMessage `json:"entries"`
	SourceErrors map[string]string          `json:"source_errors,omitempty"`
	// CatalogWithheld records the SKUs this revision proved carry no usable
	// managed CNY tariff, keyed by SKU with the reason the decision was taken.
	// It lives outside Models because an explicit manual deletion removes the
	// model row itself: the withholding has to outlive that removal, every
	// later catalog rebuild and any fresh node replaying the revision. A new
	// verified quote clears the tombstone. An operator card masks it while active.
	CatalogWithheld map[string]string `json:"catalog_withheld,omitempty"`
}

// priceSyncWithheldCatalogRows includes decisions recorded on model rows and
// tombstones whose model rows were deleted.
func priceSyncWithheldCatalogRows(h *priceSyncRevision) map[string]bool {
	if h == nil {
		return nil
	}
	out := map[string]bool{}
	for k, m := range h.Models {
		if priceSyncWithheldModel(h, k, m) {
			out[k] = true
		}
	}
	if len(h.CatalogWithheld) > 0 {
		index := priceSyncKeyIndex(h)
		for k := range h.CatalogWithheld {
			modelKey := index.byIdentity[priceSyncFoldedModelKey(k)]
			if priceSyncWithheldModel(h, k, h.Models[modelKey]) {
				out[k] = true
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// priceSyncCatalogWithheldReason is the stable, quotable reason stored with a
// tombstone. It is deliberately not the round's Issue text: that text changes
// with every outage or diagnosis rewrite and would churn revisions without any
// change of decision.
const priceSyncCatalogWithheldReason = "withheld: no verified managed CNY tariff for this native SKU"

// priceSyncNativePolicySKU reports whether the SKU belongs to the native CNY
// policy even before any automatic collection has run for it: Alibaba's own
// model families plus the exact SKUs the Beijing text catalogue documents.
// An operator card created before the first sync has no collected identity, so
// nothing else would mark the row as native — and a later deletion of that card
// would then let a same-named base catalog row (a foreign-currency price the CNY
// policy must never fall back to) bill the SKU again.
func priceSyncNativePolicySKU(model string) bool {
	// A namespaced ID is a resale route, not Alibaba's own SKU: the same rule
	// priceSyncV2Ownership applies, so never bind it to the native policy.
	if strings.Contains(model, "/") {
		return false
	}
	if priceSyncV2ReservedNativeOwner(model) == "alibaba" {
		return true
	}
	return slices.Contains(officialAliyunTextModels, model)
}

// manualOverrideFor 按身份返回手配卡片：`MiniMax-M2.1` 与 `minimax-m2.1` 是同一
// 模型，精确写法优先，否则折叠匹配。
func priceSyncManualOverride(manual map[string]CNYOfficialManualPrice, k string) (CNYOfficialManualPrice, bool) {
	if manual == nil {
		return CNYOfficialManualPrice{}, false
	}
	if card, ok := manual[k]; ok {
		return card, true
	}
	folded := priceSyncFoldedModelKey(k)
	if folded == "" {
		return CNYOfficialManualPrice{}, false
	}
	for key, card := range manual {
		if priceSyncFoldedModelKey(key) == folded {
			return card, true
		}
	}
	return CNYOfficialManualPrice{}, false
}

// withhold records the SKU in the revision's durable withholding set.
func (h *priceSyncRevision) withhold(k string) bool {
	if h == nil {
		return false
	}
	if h.CatalogWithheld == nil {
		h.CatalogWithheld = map[string]string{}
	}
	if prev, ok := h.CatalogWithheld[k]; ok && prev == priceSyncCatalogWithheldReason {
		return false
	}
	h.CatalogWithheld[k] = priceSyncCatalogWithheldReason
	return true
}

// priceSyncWithheld 按身份判断某个写法是否已被本修订拒售（大小写不敏感）。
func (h *priceSyncRevision) priceSyncWithheld(k string) bool {
	if h == nil || len(h.CatalogWithheld) == 0 {
		return false
	}
	k = strings.TrimSpace(k)
	if k == "" {
		return false
	}
	if _, ok := h.CatalogWithheld[k]; ok {
		return true
	}
	folded := priceSyncFoldedModelKey(k)
	if folded == "" {
		return false
	}
	for key := range h.CatalogWithheld {
		if priceSyncFoldedModelKey(key) == folded {
			return true
		}
	}
	return false
}

// releaseWithheld clears the SKU from the durable withholding set.
// 按身份清除：墓碑记的是 SKU，换一种大小写写法公布可信报价同样解除拒售。
func (h *priceSyncRevision) releaseWithheld(k string) bool {
	if h == nil || len(h.CatalogWithheld) == 0 {
		return false
	}
	folded := priceSyncFoldedModelKey(k)
	changed := false
	for key := range h.CatalogWithheld {
		if key == k || (folded != "" && priceSyncFoldedModelKey(key) == folded) {
			delete(h.CatalogWithheld, key)
			changed = true
		}
	}
	if !changed {
		return false
	}
	if len(h.CatalogWithheld) == 0 {
		h.CatalogWithheld = nil
	}
	return true
}

// priceSyncWithheldModel applies the same recorded decision during collection
// and catalog installation. Manual, external and legacy tariffs keep their
// own precedence.
func priceSyncWithheldModel(h *priceSyncRevision, k string, m *priceSyncModel) bool {
	if h == nil || (m != nil && (m.Mode == "manual" || m.External || m.LegacyQuarantine != nil || m.LegacyAuto)) {
		return false
	}
	withheld := h.priceSyncWithheld(k) || (m != nil && officialContradictedTariff(m.Issue))
	if !withheld {
		return false
	}
	_, manual := priceSyncManualOverride(h.Settings.ManualOverrides, k)
	return !manual
}

func priceSyncStatus(h *priceSyncRevision) map[string]any {
	if h == nil {
		return map[string]any{"active_revision": "", "models": map[string]any{}}
	}
	status := map[string]any{"active_revision": h.Revision, "models": h.Models, "source_errors": h.SourceErrors}
	if len(h.CatalogWithheld) != 0 {
		status["catalog_withheld"] = h.CatalogWithheld
	}
	if h.Settings.Enabled {
		unavailable := make(map[string]string)
		for _, model := range priceSyncKeyIndex(h).byIdentity {
			row := h.Models[model]
			if nativeCurrencyOwnsRow(h, model, row) && !nativeCurrencyQuoteAllowed(h, model, row) {
				unavailable[model] = nativeCurrencyReason(row)
			}
		}
		if len(unavailable) > 0 {
			status["native_currency_unavailable"] = unavailable
		}
	}
	return status
}

// Add installed catalog identities to the status of the same live revision.
// The ledger may have no record for a SKU ahead of its first collection.
func (s *PricingService) addNativeCurrencyCatalogIssues(status map[string]any, revision string, siteModels []string) {
	if s == nil {
		return
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.nativeCurrency == nil || s.catalogRevision != revision {
		return
	}
	unavailable, ok := status["native_currency_unavailable"].(map[string]string)
	if !ok {
		unavailable = make(map[string]string)
	}
	record := func(model string) {
		if _, found := unavailable[model]; found {
			return
		}
		if _, _, issue := s.nativeCurrencyCatalogRowLocked(model); issue != nil {
			unavailable[model] = issue.Reason
		}
	}
	for _, model := range siteModels {
		record(model)
	}
	for model := range s.pricingData {
		record(model)
	}
	if len(unavailable) > 0 {
		status["native_currency_unavailable"] = unavailable
	}
}

func (s *ModelPricingSyncService) bootstrapPriceSync(ctx context.Context) (*priceSyncRevision, error) {
	cfg, err := loadCNYOfficialPricingSettings(ctx, s.settings)
	if err != nil {
		return nil, err
	}
	if cfg == nil {
		cfg = &CNYOfficialPricingSettings{}
	}
	cfg, err = normalizePriceSyncSettings(cfg)
	if err != nil {
		return nil, err
	}
	mergePriceSyncManualWindows(cfg.ManualOverrides, nil)
	path := s.cfg.LegacyOverrideFile
	if path == "" {
		path = s.cfg.OverrideFile
	}
	legacy := ModelPricingSyncService{cfg: &ModelPricingSyncConfig{OverrideFile: path}}
	entries, err := legacy.loadOverrideEntries()
	if err != nil {
		return nil, err
	}
	h := &priceSyncRevision{Settings: *cfg, Entries: entries, Models: map[string]*priceSyncModel{}}

	for k, p := range cfg.ManualOverrides {
		q, err := priceSyncManualQuote(k, p, time.Now().UTC())
		if err != nil {
			return nil, err
		}
		// V1 marked even foreign manual rows cny_official. This is a billing
		// compatibility flag, not evidence of a SKU's currency policy.
		m := &priceSyncModel{Mode: "manual", Effective: &q}
		// Same reasoning as a card created through the API before the first
		// collection: a stored card carries no collected identity, so the
		// documented native SKU has to be recognized from its name alone.
		if priceSyncNativePolicySKU(k) {
			m.NativeCNY = true
		}
		h.Models[k] = m
		// Preserve imported V1 prices. A hand-configured schedule requires a
		// full projection, including all explicit zero rates, from day one.
		if raw, ok := entries[k]; ok && len(p.TimeWindows) == 0 {
			// V1 treated zero as unspecified. Report the actual importer row,
			// not an inferred free cache write from its four scalar DTO fields.
			q.Rates = map[string]float64{}
			for f, v := range decodeModelPricingSyncEntry(raw) {
				if priceSyncManagedRate(f) {
					q.Rates[f] = v
				}
			}
		} else {
			entries[k], err = priceSyncRender(raw, &q, &p, isDeepSeekModel(k))
			if err != nil {
				return nil, err
			}
		}
	}
	if _, err := s.reconcileLegacyPrices(ctx, h, nil); err != nil {
		return nil, err
	}
	return h, nil
}

type priceSyncMutation func(*priceSyncRevision) (bool, error)

// Prepare a private projection under the same mutex as ordinary catalog rebuilds.
// Publish the in-memory map only AFTER commit; a failed write/reload/commit
// leaves the previous live map untouched. A restart regenerates from PG.
func (s *ModelPricingSyncService) publish(ctx context.Context, mutate priceSyncMutation) (*priceSyncRevision, error) {
	if !s.SyncEnabled() || s.cfg.Store == nil || s.pricing == nil {
		return nil, errors.New("未配置持久发布仓储、结算目录或覆盖文件")
	}
	p := s.pricing
	p.buildMu.Lock()
	defer p.buildMu.Unlock()
	var head *priceSyncRevision
	var ready map[string]*LiteLLMModelPricing
	var withheld map[string]bool
	var nativeCurrency *nativeCurrencyPricing
	var fp, baseHash string
	var previous []byte
	var existed, written bool
	err := s.cfg.Store.WithPriceSyncHead(ctx, func(raw []byte) (string, []byte, error) {
		var err error
		if len(raw) == 0 {
			head, err = s.bootstrapPriceSync(ctx)
		} else {
			err = json.Unmarshal(raw, &head)
		}
		if err != nil {
			return "", nil, err
		}
		if head == nil || head.Entries == nil || head.Models == nil {
			return "", nil, errors.New("invalid price revision")
		}
		// The committed head is now known. It is recorded even when this
		// process already installed it, so `converged` keeps a fresh
		// verification time instead of an unbounded claim from startup.
		s.follow.recordHead(head.Revision, time.Now().UTC())
		changed := false
		if mutate != nil {
			changed, err = mutate(head)
			if err != nil {
				return "", nil, err
			}
		}
		var payload []byte
		if changed || len(raw) == 0 {
			head.Parent = head.Revision
			head.Revision = uuid.NewString()
			payload, err = json.Marshal(head)
			if err != nil {
				return "", nil, err
			}
		}
		s.mu.Lock()
		installed := s.active != nil && s.active.Revision == head.Revision
		s.mu.Unlock()
		if installed && !p.projectionFault {
			s.follow.recordProjectionOK()
			return head.Revision, payload, nil
		}
		previous, err = os.ReadFile(s.cfg.OverrideFile)
		existed = err == nil
		if err != nil && !os.IsNotExist(err) {
			return "", nil, err
		}
		err = s.writeOverrideFile(head.Entries)
		if err != nil {
			return "", nil, err
		}
		written = true
		if err = p.validateCustomPricingFiles(); err != nil {
			return "", nil, err
		}
		body, err := os.ReadFile(p.getPricingFilePath())
		if err != nil {
			return "", nil, err
		}
		baseHash = fmt.Sprintf("%x", sha256.Sum256(body))
		ready, fp, err = p.buildPricingData(body)
		if err != nil {
			return "", nil, err
		}
		if fp != p.customPricingFilesFingerprint() {
			return "", nil, errors.New("pricing layers changed during publish")
		}
		// A SKU this revision proves carries a meter the managed tariff cannot
		// express must not fall back to a same-named base catalog row: dropping
		// only the override projection left pricing_service's base row billing
		// the contradicted rate. Remove it from the installed view as well.
		withheld = priceSyncWithheldCatalogRows(head)
		var foldedWithheld map[string]bool
		if len(withheld) > 0 {
			// 按身份删除：墓碑写 `Qwen-Flash` 时目录里的小写行同样要删。
			foldedWithheld = make(map[string]bool, len(withheld))
			for model := range withheld {
				if folded := priceSyncFoldedModelKey(model); folded != "" {
					foldedWithheld[folded] = true
				}
			}
			for model := range ready {
				if withheld[model] || foldedWithheld[priceSyncFoldedModelKey(model)] {
					delete(ready, model)
				}
			}
		}
		// 价卡必须真的进了结算目录。按身份判定：目录按上游真实写法存放，运营手配
		// 可能写另一种大小写（`minimax-m2.1` 对目录 `MiniMax-M2.1`），精确键查不到
		// 不代表价卡没加载。
		readyFold := priceSyncFoldCatalogKeys(ready)
		for model, row := range head.Models {
			if row.Effective == nil || foldedWithheld[priceSyncFoldedModelKey(model)] {
				continue
			}
			if _, ok := ready[model]; ok {
				continue
			}
			if key, ok := readyFold[priceSyncFoldedModelKey(model)]; ok && ready[key] != nil {
				continue
			}
			return "", nil, fmt.Errorf("价卡未被结算目录加载: %s", model)
		}
		nativeCurrency, err = newNativeCurrencyPricing(head)
		if err != nil {
			return "", nil, err
		}
		return head.Revision, payload, nil
	})
	if err != nil {
		if written {
			var restore error
			if existed {
				restore = writePriceProjection(s.cfg.OverrideFile, previous)
			} else {
				restore = os.Remove(s.cfg.OverrideFile)
			}
			if restore != nil {
				p.projectionFault = true
				s.follow.recordProjectionFault()
				return nil, errors.Join(err, fmt.Errorf("restore previous projection: %w", restore))
			}
		}
		return nil, err
	}
	if ready != nil {
		p.projectionFault = false
		p.mu.Lock()
		p.installCatalogLocked(ready)
		p.catalogRevision = head.Revision
		p.catalogBaseHash = baseHash
		p.customFilesHash = fp
		p.setWithheldCatalogRows(withheld, p.pricingData)
		p.nativeCurrency = nativeCurrency
		p.mu.Unlock()
		// Same critical path as the map swap: before this line the process is
		// still billing the previous revision, so it must not be reported as
		// applied anywhere else either.
		s.follow.recordApplied(head.Revision, time.Now().UTC())
	}
	s.mu.Lock()
	s.active = head
	s.mu.Unlock()
	return head, nil
}

func publishedSettings(h *priceSyncRevision) (*CNYOfficialPricingSettings, error) {
	b, e := json.Marshal(h.Settings)
	if e != nil {
		return nil, e
	}
	var v CNYOfficialPricingSettings
	if e = json.Unmarshal(b, &v); e != nil {
		return nil, e
	}
	v.Revision = h.Revision
	v.ActiveRevision = h.Revision
	return &v, nil
}
func (s *ModelPricingSyncService) PublishedSettings(ctx context.Context) (*CNYOfficialPricingSettings, error) {
	if !s.SyncEnabled() {
		v, err := loadCNYOfficialPricingSettings(ctx, s.settings)
		if v == nil && err == nil {
			v = &CNYOfficialPricingSettings{SourceURL: cnyOfficialDefaultSourceURL}
		}
		return v, err
	}
	h, err := s.publish(ctx, nil)
	if err != nil {
		return nil, err
	}
	return publishedSettings(h)
}

func priceSyncEqual(a, b any) bool {
	x, e := json.Marshal(a)
	y, f := json.Marshal(b)
	return e == nil && f == nil && bytes.Equal(x, y)
}

func (s *ModelPricingSyncService) SavePublishedSettings(ctx context.Context, in *CNYOfficialPricingSettings) (*CNYOfficialPricingSettings, error) {
	return s.SavePublishedSettingsWithDeletions(ctx, in, nil)
}

func (s *ModelPricingSyncService) SavePublishedSettingsWithDeletions(ctx context.Context, in *CNYOfficialPricingSettings, deleted []string) (*CNYOfficialPricingSettings, error) {
	cfg, err := normalizePriceSyncSettings(in)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrPriceSyncInvalid, err)
	}
	deletedKeys := normalizeStringSet(deleted)
	deletedSet := make(map[string]struct{}, len(deletedKeys))
	for _, key := range deletedKeys {
		deletedSet[priceSyncFoldedModelKey(key)] = struct{}{}
	}
	h, err := s.publish(ctx, func(h *priceSyncRevision) (bool, error) {
		// Omitted manual_overrides is a settings-only request. An explicit {}
		// is the full replacement which can request restoration of every card.
		if in.ManualOverrides == nil {
			cfg.ManualOverrides = h.Settings.ManualOverrides
		} else {
			mergePriceSyncManualWindows(cfg.ManualOverrides, h.Settings.ManualOverrides)
		}
		// 删除名单按大小写不敏感匹配：`MiniMax-M2.1` 与 `minimax-m2.1` 是同一
		// 模型，因此「同时在 manual_overrides 与 deleted_overrides」这条 400 也
		// 必须折叠后判定，否则换个写法就能既保留又删除。
		keptFolded := make(map[string]string, len(cfg.ManualOverrides))
		for key := range cfg.ManualOverrides {
			keptFolded[priceSyncFoldedModelKey(key)] = key
		}
		for _, key := range deletedKeys {
			if kept, keep := keptFolded[priceSyncFoldedModelKey(key)]; keep {
				return false, fmt.Errorf("%w: %s 同时出现在 manual_overrides 和 deleted_overrides", ErrPriceSyncInvalid, kept)
			}
		}
		if priceSyncEqual(h.Settings, *cfg) {
			return false, nil
		} // idempotent replay, including old clients
		if in.Revision == "" || in.Revision != h.Revision {
			return false, ErrPriceSyncConflict
		}
		// A5：运营在 manual_overrides 里显式改写了大小写（同一身份、不同写法）
		// 时，以运营写法为准原地改名：整条行（Models / Entries / withheld /
		// 手配卡片）搬到运营写法，保留其余字段，绝不新建一条仅大小写不同的第二行
		// （A6）。必须排在下面的删除循环之前，否则旧写法会被当成「本条被删掉」。
		renamePriceSyncManualKeys(h, cfg.ManualOverrides)
		now := time.Now().UTC()
		if cfg.SourceURL != h.Settings.SourceURL || cfg.Enabled != h.Settings.Enabled {
			for _, m := range h.Models {
				if m.Auto != nil && m.Auto.Currency == "CNY" && !officialContradictedTariff(m.Issue) {
					m.Issue = "采集设置已变更，需重新核验"
				}
			}
		}
		for k, manual := range h.Settings.ManualOverrides {
			if _, keep := cfg.ManualOverrides[k]; !keep {
				if _, remove := deletedSet[priceSyncFoldedModelKey(k)]; remove {
					// Drop the card's projection. A verified native CNY quote
					// can take over while it has no recorded contradiction or
					// tombstone. Otherwise a managed native SKU needs a durable
					// tombstone to keep the base catalog from billing it.
					delete(h.Entries, k)
					m := h.Models[k]
					if m == nil {
						continue
					}
					withheld := h.priceSyncWithheld(k)
					validationTime := now
					if cfg.Enabled && m.Auto != nil && m.Auto.Currency == "CNY" && m.Auto.VerifiedAt.Before(now) {
						// The quote has already passed collection freshness checks.
						// A prolonged outage does not invalidate that tariff.
						validationTime = m.Auto.VerifiedAt
					}
					verifiedAuto := !withheld && !officialContradictedTariff(m.Issue) &&
						!m.External && m.LegacyQuarantine == nil && !m.LegacyAuto &&
						priceSyncValid(k, m.Auto, nil, validationTime) == nil
					// Only a managed native CNY SKU may fall back to its verified
					// automatic quote. A foreign model, and equally a native-looking
					// name carrying a USD automatic price, keeps the baseline
					// deletion semantics: the card and the row go, and neither the
					// published node nor a fresh replay republishes the automatic
					// price under a CNY policy revision. The managed identity is a
					// property of the SKU name, so a legacy card that predates the
					// native flag counts too.
					identity := priceSyncFoldedModelKey(k)
					aliyun := priceSyncNativePolicySKU(identity)
					native := m.NativeCNY || aliyun || isNativeCurrencyIdentity(identity)
					if native && verifiedAuto && m.Auto.Currency == "CNY" {
						m.Mode = "auto"
						m.Effective = m.Auto
						m.ManualEvidence = ""
						m.PreserveRestoreProjection = false

						row, renderErr := priceSyncRender(h.Entries[k], m.Effective, nil, m.NativeCNY)
						if renderErr != nil {
							return false, renderErr
						}
						h.Entries[k] = row
						continue
					}
					if native && (cfg.Enabled || m.NativeCNY) && !aliyun && !withheld && !officialContradictedTariff(m.Issue) &&
						!m.External && m.LegacyQuarantine == nil && !m.LegacyAuto {
						// Missing native evidence is reversible. Keep the SKU visible
						// in status without writing a withdrawal that survives the switch.
						m.NativeCNY = true
						m.Mode = "auto"
						m.Effective = nil
						m.ManualEvidence = ""
						m.PreserveRestoreProjection = false
						m.ScopeNoQuote = true
						if m.Issue == "" {
							m.Issue = priceSyncMessageNoQuote
						}
						continue
					}
					delete(h.Models, k)
					// A revision written before the native flag existed stores a
					// card without NativeCNY, so the flag alone would read that
					// legacy row as foreign and let the base catalog bill it once
					// the card is deleted. The SKU's identity is a property of the
					// name, not of the collection that wrote the row.
					if (m.NativeCNY || aliyun || officialContradictedTariff(m.Issue)) && !withheld && !m.External && m.LegacyQuarantine == nil && !m.LegacyAuto {
						h.withhold(k)
					}
					continue
				}
				if err := h.restorePriceSync(k, now, manual, priceSyncRestoreRequested); err != nil {
					return false, fmt.Errorf("%w: %v", ErrPriceSyncConflict, err)
				}
				if m := h.Models[k]; !m.preserveLegacyRestoreEntry(h.Entries[k]) {
					h.Entries[k], err = priceSyncRender(h.Entries[k], m.Effective, nil, m.NativeCNY)
					if err != nil {
						return false, err
					}
				}
			}
		}
		for k, p := range cfg.ManualOverrides {
			if prev, ok := h.Settings.ManualOverrides[k]; ok && priceSyncEqual(p, prev) {
				continue
			}
			q, e := priceSyncManualQuote(k, p, now)
			if e != nil {
				return false, fmt.Errorf("%w: %v", ErrPriceSyncInvalid, e)
			}
			m := h.Models[k]
			if m == nil {
				m = &priceSyncModel{}
				h.Models[k] = m
			}
			// An explicit operator edit takes ownership of the SKU's pricing.
			// Discard legacy ownership diagnostics. A manual price does not
			// resolve a verified contradiction in the automatic tariff.
			m.External = false
			if !officialContradictedTariff(m.Issue) {
				m.Issue = ""
			}
			m.Mode = "manual"
			m.PreserveRestoreProjection = false
			// A card created before the first automatic collection has no
			// collected identity. Mark a documented native CNY SKU now, so the
			// row is still governed by the currency policy when the card is
			// later removed; otherwise the deletion would un-withhold the SKU
			// and a same-named base catalog row would bill it.
			if !m.NativeCNY && priceSyncNativePolicySKU(k) {
				m.NativeCNY = true
			}
			m.Effective = &q
			m.ManualEvidence = ""
			// The card makes the row billable, but it is not a verified
			// managed tariff: a stored withholding tombstone stays recorded so
			// that removing this card re-arms it without waiting for a sync.
			if m.Auto != nil {
				m.ManualEvidence = m.Auto.Evidence
			}
			h.Entries[k], e = priceSyncRender(h.Entries[k], &q, &p, m.NativeCNY || isDeepSeekModel(k))
			if e != nil {
				return false, e
			}
			// An operator card is an independent selling price; it supersedes
			// any legacy catalog quarantine for this SKU.
			m.LegacyAuto = false
			m.LegacyQuarantine = nil
		}
		h.Settings = *cfg
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	return publishedSettings(h)
}

// renamePriceSyncManualKeys 把修订里与运营手配同身份、不同写法的行搬到运营写法。
//
// A5：运营在 `manual_overrides` 里显式改写大小写时，以运营写法为准（原地改名，
// 保留其余字段）；A6：不得因此留下仅大小写不同的第二行。
//
// `renamePriceSyncKey` 已经保证目标写法未被占用才搬（占用时说明现场已有两个写法，
// 那是更早就存在的数据缺陷，不能靠改名掩盖）。
func renamePriceSyncManualKeys(h *priceSyncRevision, manual map[string]CNYOfficialManualPrice) {
	if h == nil || len(manual) == 0 {
		return
	}
	index := priceSyncKeyIndex(h)
	for _, operatorKey := range sortedStrings(manual) {
		operatorKey = strings.TrimSpace(operatorKey)
		if operatorKey == "" {
			continue
		}
		folded := priceSyncFoldedModelKey(operatorKey)
		existing, ok := index.byIdentity[folded]
		if !ok || existing == operatorKey {
			continue
		}
		// 卡片本身也要跟着搬：否则改名后旧卡片会被当成「被删除的条目」。
		renamed := false
		if card, has := h.Settings.ManualOverrides[existing]; has {
			if _, occupied := h.Settings.ManualOverrides[operatorKey]; !occupied {
				delete(h.Settings.ManualOverrides, existing)
				h.Settings.ManualOverrides[operatorKey] = card
				renamed = true
			}
		}
		if h.renamePriceSyncKey(existing, operatorKey) {
			renamed = true
		}
		if renamed {
			index = priceSyncKeyIndex(h)
		}
	}
}

const priceSyncMaxAge = 24 * time.Hour

func priceSyncValid(model string, q *PriceSyncQuote, prior *PriceSyncQuote, now time.Time) error {
	if q == nil {
		return fmt.Errorf("%s 缺少可信自动报价", model)
	}
	if q.Model != model || strings.TrimSpace(q.Provider) == "" || strings.TrimSpace(q.SourceURL) == "" || strings.TrimSpace(q.Evidence) == "" || (q.Currency != "CNY" && q.Currency != "USD") {
		return fmt.Errorf("%s 模型、币种或来源证据不足", model)
	}
	if q.VerifiedAt.IsZero() || q.VerifiedAt.After(now) || now.Sub(q.VerifiedAt) > priceSyncMaxAge {
		return fmt.Errorf("%s 自动报价已过期或核验时间不合法", model)
	}
	required := []string{priceSyncUnitField[q.BillingMode]}
	if q.BillingMode == "token" {
		required = []string{"input_cost_per_token", "output_cost_per_token"}
	} else if required[0] == "" {
		return fmt.Errorf("%s: unknown billing mode", model)
	} else if len(q.Tiers) != 0 || len(q.Windows) != 0 {
		return fmt.Errorf("%s: quote tiers and windows require token billing (got %s)", model, q.BillingMode)
	}
	if prior != nil {
		if q.BillingMode != prior.BillingMode {
			return fmt.Errorf("%s 计费单位不符", model)
		}
		for _, k := range sortedStrings(prior.Rates) {
			if !priceSyncOfficialTTLNotApplicable(q, prior, k) {
				required = append(required, k)
			}
		}
		// An operator-defined time schedule is independent of the automatic
		// tariff. Refresh its source evidence even while the override is active.
		if len(q.Tiers) < len(prior.Tiers) || len(q.Windows) < len(prior.Windows) && !priceSyncOperatorQuote(prior) {
			return fmt.Errorf("%s 缺少阶梯或时窗", model)
		}
	}
	for _, k := range required {
		if _, ok := q.Rates[k]; !ok {
			return fmt.Errorf("%s 缺少 %s", model, k)
		}
	}
	check := func(r map[string]float64) error {
		if len(r) == 0 {
			return fmt.Errorf("%s: empty rates", model)
		}
		for k, v := range r {
			if !priceSyncManagedRate(k) || !priceSyncFinite(v) {
				return fmt.Errorf("%s: invalid %s", model, k)
			}
			if q.BillingMode != "token" && k != required[0] || q.BillingMode == "token" && (k == "cost_per_request" || k == "cost_per_second") {
				return fmt.Errorf("%s: incompatible %s", model, k)
			}
		}
		return nil
	}
	if err := check(q.Rates); err != nil {
		return err
	}
	last := 0
	for _, t := range q.Tiers {
		if t.Threshold <= last {
			return fmt.Errorf("%s: invalid tier threshold", model)
		}
		last = t.Threshold
		if err := check(t.Rates); err != nil {
			return err
		}
		for k := range q.Rates {
			if _, ok := t.Rates[k]; !ok {
				return fmt.Errorf("%s: tier %d missing %s", model, t.Threshold, k)
			}
		}
	}
	for _, w := range q.Windows {
		if _, err := time.LoadLocation(w.Timezone); err != nil || w.Timezone == "" {
			return fmt.Errorf("%s: invalid timezone", model)
		}
		if _, err := time.Parse("15:04", w.Start); err != nil {
			return err
		}
		if _, err := time.Parse("15:04", w.End); err != nil && w.End != "24:00" {
			return err
		}
		if err := check(w.Rates); err != nil {
			return err
		}
	}
	return nil
}

type priceSyncRestoreTrigger uint8

const (
	priceSyncRestoreAutomatic priceSyncRestoreTrigger = iota
	priceSyncRestoreRequested
)

func (h *priceSyncRevision) restorePriceSync(k string, now time.Time, manual CNYOfficialManualPrice, trigger priceSyncRestoreTrigger) error {
	m := h.Models[k]
	if m == nil || m.External {
		return fmt.Errorf("%s 没有可恢复的自动报价", k)
	}
	if officialContradictedTariff(m.Issue) {
		return fmt.Errorf("%s: %s", k, m.Issue)
	}
	if h.priceSyncWithheld(k) {
		return fmt.Errorf("%s: %s", k, priceSyncCatalogWithheldReason)
	}
	// Dimensions of a temporary manual unit are not requirements of a
	// different, independently verified automatic unit for the same exact SKU.
	required := m.Effective
	if required != nil && m.Auto != nil && required.BillingMode != m.Auto.BillingMode {
		required = nil
	}
	if err := priceSyncValid(k, m.Auto, required, now); err != nil {
		return err
	}
	prior := m.Effective
	if prior == nil {
		return fmt.Errorf("%s 尚无纠错后的新核验证据", k)
	}
	// A restore request explicitly replaces the operator card as a whole.
	// Background collection can only take it over without changing its schedule.
	if trigger == priceSyncRestoreAutomatic && len(manual.TimeWindows) != 0 && !samePriceSyncWindows(m.Auto.Windows, prior.Windows) {
		return fmt.Errorf("%s 自动报价的时窗与手工价不同", k)
	}
	freshCorrection := m.Auto.VerifiedAt.After(prior.VerifiedAt) && m.Auto.Evidence != m.ManualEvidence
	entry := h.Entries[k]
	var equivalent *PriceSyncQuote
	var preserve bool
	if m.Auto.VerifiedAt.Equal(prior.VerifiedAt) || (freshCorrection && !declaresTokenTariff(entry)) {
		equivalent, preserve = equivalentPriceSyncRestore(m, entry, manual)
	}
	if !freshCorrection && equivalent == nil {
		if m.Issue != "" {
			return fmt.Errorf("%s 尚无纠错后的新核验证据：%s", k, m.Issue)
		}
		return fmt.Errorf("%s 尚无纠错后的新核验证据", k)
	}
	m.Mode = "auto"
	m.Effective = m.Auto
	if equivalent != nil {
		m.Effective = equivalent
	}
	m.PreserveRestoreProjection = preserve
	m.ManualEvidence = ""
	return nil
}
