package service

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"
)

func (s *ModelPricingSyncService) syncPublished(ctx context.Context) (applied int, err error) {
	applied, _, _, err = s.syncPublishedScope(ctx, nil)
	return applied, err
}

// priceSyncHasRelevantSourceErrors 报告本轮采集是否有来源故障需要写进修订诊断。
// 只有已知来源标签算数：未知标签不代表任何一次真实抓取失败。
func priceSyncHasRelevantSourceErrors(sourceErrors map[string]string) bool {
	for label := range sourceErrors {
		if label == "models.dev" || label == "basellm" {
			return true
		}
	}
	return false
}

// priceSyncUnavailableMessagePrefix 标记「相关来源本轮读不到，无法确认该模型报价」。
// 它必须与「来源确认没有这个型号」区分开：前者是临时故障，不能当成撤价证据。
const priceSyncUnavailableMessagePrefix = "来源不可用，无法确认该模型报价："

// priceSyncSourceOutageDiagnosis 报告一段诊断里是否带着「相关来源本轮读不到」的记录。
//
// 故障原因可能接在既有诊断之后（见 priceSyncMergeSourceOutage）。
func priceSyncSourceOutageDiagnosis(issue string) bool {
	return strings.Contains(issue, priceSyncUnavailableMessagePrefix)
}

// priceSyncMergeSourceOutage 用本轮故障替换上一轮的故障，保留原诊断文本。
func priceSyncMergeSourceOutage(previous, outage string) string {
	base := previous
	if i := strings.Index(base, priceSyncUnavailableMessagePrefix); i >= 0 {
		base = strings.TrimRight(strings.TrimSpace(base[:i]), "；;，, ")
	}
	if outage == "" {
		return base
	}
	if base == "" {
		return outage
	}
	return base + "；" + outage
}

// priceSyncUnavailableForModel 返回相关来源本轮不可用的诊断，没有时返回空串。
//
// 「相关」按归属判定，避免一次无关来源的故障把整轮模型都写成失败：
//   - 原生人民币型号（阿里/字节/智谱/月之暗面等）由 basellm 目录定价，
//     models.dev 的美元行本就不参与发布；
//   - 其它型号只由 models.dev 提供。
//
// 一手文档页（http* 标签）只做补充核对，其读取失败不足以断言「没有这个价」，
// 不计入相关性判定——否则一次文档抓取的临时故障会把确定缺价误报成失败。
func priceSyncUnavailableForModel(model string, collection PriceSyncCollection) string {
	if len(collection.SourceErrors) == 0 {
		return ""
	}
	// 型号写法大小写不敏感（A4）：品牌前缀表是小写 ASCII，请求名常带原始大小写
	// （Qwen-Brand-New-Review），必须折叠后再归类，否则原生型号会被判成非原生。
	folded := priceSyncFoldedModelKey(model)
	native := priceSyncV2ReservedNativeOwner(folded) != "" || collection.NativeModels[model]
	for key, isNative := range collection.NativeModels {
		if isNative && priceSyncFoldedModelKey(key) == folded {
			native = true
			break
		}
	}
	labels := make([]string, 0, len(collection.SourceErrors))
	for label := range collection.SourceErrors {
		switch label {
		case "models.dev":
			if !native {
				labels = append(labels, label)
			}
		case "basellm":
			if native {
				labels = append(labels, label)
			}
		}
	}
	if len(labels) == 0 {
		return ""
	}
	sort.Strings(labels)
	details := make([]string, 0, len(labels))
	for _, label := range labels {
		details = append(details, label+": "+collection.SourceErrors[label])
	}
	return priceSyncUnavailableMessagePrefix + strings.Join(details, "; ")
}

// priceSyncRunScope 限定一轮同步只发布哪些模型。nil 表示不限定（现有定时任务
// 行为一字不变）；非 nil 时范围外的 Auto / Effective / Issue / entries 一律不动。
type priceSyncRunScope struct {
	// folded 是范围内模型的折叠键集合。判定按折叠键进行，`MiniMax-M2.1` 与
	// `minimax-m2.1` 算同一个模型。
	folded map[string]bool
	// names 是范围内模型请求时的原始写法，用于给「无来源报价」的占位行选一个
	// 稳定写法（修订里已有该身份时以修订写法为准）。
	names []string
	// scope 是回写响应用的范围标记（site / models）。
	scope string
}

func newPriceSyncRunScope(scope string, models []string) *priceSyncRunScope {
	run := &priceSyncRunScope{folded: make(map[string]bool, len(models)), scope: scope}
	for _, model := range models {
		key := priceSyncFoldedModelKey(model)
		if key == "" {
			continue
		}
		run.folded[key] = true
		run.names = append(run.names, strings.TrimSpace(model))
	}
	return run
}

// includes 报告某个模型是否在本轮范围内。nil scope 表示全量，一律包含。
func (s *priceSyncRunScope) includes(model string) bool {
	if s == nil {
		return true
	}
	return s.folded[priceSyncFoldedModelKey(model)]
}

// syncPublishedScope 采集一次并只发布 scope 范围内的模型。
//
// 范围隔离是这张卡的关键约束：范围外模型的 Auto / Effective / Issue / entries
// 必须逐字段相等。做法不是「先算全量再过滤」，而是让每个写入点都先问
// scope.includes —— 缺一条就会把范围外模型打成「本轮缺少可信同型号报价」，
// 或触发 withheld 删除。
func (s *ModelPricingSyncService) syncPublishedScope(ctx context.Context, scope *priceSyncRunScope) (applied int, head *priceSyncRevision, models []string, err error) {
	defer func() { s.recordRun(err, applied) }()
	start, err := s.PublishedSettings(ctx)
	if err != nil {
		return 0, nil, nil, err
	}
	c := s.cfg.Collector
	if c == nil {
		return 0, nil, nil, fmt.Errorf("no price collector configured")
	}
	collection, fetchErr := c(ctx, s.fetcher, s.cfg.RegistryURL, start)
	if fetchErr != nil {
		return 0, nil, nil, fetchErr
	} // offline: preserve the original verification time
	head, err = s.publish(ctx, func(h *priceSyncRevision) (bool, error) {
		if h.Revision != start.Revision {
			return false, ErrPriceSyncConflict
		} // never replay a late response
		// 历史修订里同一身份可能有两个写法（旧版本按小写写手配、旧覆盖文件按上游
		// 写法写条目）。先折叠成唯一一行，后面所有「按身份命中」的判定才有唯一答案。
		var dedupeScope func(string) bool
		if scope != nil {
			dedupeScope = scope.includes
		}
		changed := dedupePriceSyncSpellings(h, dedupeScope)
		// 采集按折叠键产出，修订里可能存着上游真实写法。先对齐，避免同一模型
		// 因为大小写不同长出第二行（A6），也避免范围判定因键名对不上而失效。
		//
		// 范围请求自己的写法也要先登记进索引：首轮同步时修订里还没有这个身份，
		// 采集侧只给 `minimax-m2.1`，若不登记请求写法 `MiniMax-M2.1`，采集键
		// 会被原样保留成小写、与范围判定（按请求写法）对不上，被误判为无报价。
		index := priceSyncKeyIndex(h)
		if scope != nil {
			for _, name := range scope.names {
				index.addSpelling(name)
			}
		}
		canonicalizePriceSyncCollection(&collection, index)
		var deepSeekVersion *PriceSyncQuote
		if collection.SourceErrors[officialDeepSeekURL] == "" {
			deepSeekVersion = officialDeepSeekCurrentVersion(collection.Quotes)
		}
		// 范围里的模型名同样对齐到修订既有写法（或请求写法）：`minimax-m2.1`
		// 落到已存在的 `MiniMax-M2.1` 那一行，而不是新起一行。没有既有写法时用
		// 请求里的原始写法（保留运营敲的那一串），并显式登记到 keys 里，让
		// 「范围内但无报价」的占位行走下面 B5 的分支。
		inScope := map[string]bool{}
		if scope != nil {
			// 只按请求里的原始写法建集合：折叠键只用于「是否在范围内」的判定，
			// 不能拿来当写入键 —— 否则同一身份会同时生出两个写法的行（A6）。
			for _, name := range scope.names {
				inScope[index.canonical(name)] = true
			}
		}
		now := time.Now().UTC()
		// 范围同步不碰修订级的来源错误：那是上一次全量采集的诊断，范围同步
		// 既不改写它，也不拿它当本轮结果。
		if scope == nil {
			sourceErrors := collection.SourceErrors
			if len(sourceErrors) == 0 {
				sourceErrors = nil
			}
			changed = changed || !priceSyncEqual(sourceErrors, h.SourceErrors)
			h.SourceErrors = sourceErrors
		} else if priceSyncHasRelevantSourceErrors(collection.SourceErrors) {
			// 范围同步不整体改写修订级诊断（那是全量采集的结论），但本轮确有来源
			// 不可用时必须让运营在 status 里看到原因，不能静默当成「没这个型号」。
			// 合并而不是覆盖：只补充本轮故障的源，保留上一次全量采集的其它诊断。
			merged := map[string]string{}
			for k, v := range h.SourceErrors {
				merged[k] = v
			}
			for k, v := range collection.SourceErrors {
				merged[k] = v
			}
			changed = changed || !priceSyncEqual(merged, h.SourceErrors)
			h.SourceErrors = merged
		}
		// reconcileLegacyPrices 读的是 h.Entries 全表，会把范围外的手工/历史行
		// 一并重新诊断。范围同步不碰范围外的行，所以只在全量同步时跑。
		if scope == nil {
			legacyChanged, err := s.reconcileLegacyPrices(ctx, h, &collection)
			if err != nil {
				return false, err
			}
			changed = changed || legacyChanged
		}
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
		// B5：范围内但所有来源都没报价的站内模型，允许新增（或保留）该行并明确
		// 写「来源未提供该模型报价」。不删除、不 withheld、不影响保存与计费，
		// 运营随后可以在 manual_overrides 手工补价。
		for k := range inScope {
			keys[k] = true
		}
		for _, k := range sortedStrings(keys) {
			if scope != nil && !inScope[k] {
				continue
			}
			m := h.Models[k]
			withheldBefore := priceSyncWithheldModel(h, k, m)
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
			if superseded := priceSyncDeepSeekVersionSuperseded(m.Auto, deepSeekVersion); !ok && superseded != "" {
				issue = superseded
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
			if ok && issue == "" && m.Mode == "manual" && !m.External && m.Effective != nil && m.Effective.BillingMode == q.BillingMode {
				if e := priceSyncValid(k, &q, m.Effective, now); e != nil {
					issue = e.Error()
				}
			}
			if !ok || issue != "" {
				// Keep the recorded contradiction until a verified replacement
				// is available. An outage can accompany it in the same Issue.
				if !officialContradictedTariff(issue) && officialContradictedTariff(m.Issue) {
					issue = m.Issue
				}
				authority := officialContradictedTariff(issue)
				sourceUnavailable := priceSyncUnavailableForModel(k, collection)
				switch {
				case m.LegacyQuarantine != nil || (m.External && m.Issue != ""):
					// Preserve the diagnosis attached to an imported row.
					issue = m.Issue
				case authority:
					issue = priceSyncMergeSourceOutage(issue, sourceUnavailable)
					if m.External || m.LegacyAuto {
						break
					}
					if m.ScopeNoQuote || m.Auto != nil || m.PreserveRestoreProjection {
						m.ScopeNoQuote = false
						m.Auto = nil
						m.PreserveRestoreProjection = false
						changed = true
					}
					// An operator card keeps billing at its own price. Retire
					// the contradicted Auto even while that card is active.
					if _, manual := priceSyncManualOverride(h.Settings.ManualOverrides, k); manual || m.Mode == "manual" {
						break
					}
					if m.Effective != nil || m.Mode != "auto" {
						m.Effective = nil
						m.Mode = "auto"
						changed = true
					}
					if _, projected := h.Entries[k]; projected {
						delete(h.Entries, k)
						applied++
						changed = true
					}
				case sourceUnavailable != "":
					if issue == "" {
						issue = m.Issue
					}
					issue = priceSyncMergeSourceOutage(issue, sourceUnavailable)
				case !ok:
					if issue == "" {
						issue = "本轮缺少可信同型号报价"
						if scope != nil {
							issue = priceSyncMessageNoQuote
						}
					}
					if !withheldBefore && !m.ScopeNoQuote {
						m.ScopeNoQuote = true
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
			// A verified quote republishes the row, so neither the durable
			// withholding tombstone nor the "no source quote" placeholder
			// flag still describes the revision.
			if m.ScopeNoQuote {
				m.ScopeNoQuote = false
				changed = true
			}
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
				if e := h.restorePriceSync(k, now, p, priceSyncRestoreAutomatic); e != nil {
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
		return 0, nil, nil, err
	}
	if head != nil {
		models = make([]string, 0, len(head.Models))
		for model := range head.Models {
			models = append(models, model)
		}
	}
	return applied, head, models, nil
}

func samePriceSyncRow(a, b json.RawMessage) bool {
	if priceSyncEqual(a, b) {
		return true
	}
	var x, y map[string]any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}
