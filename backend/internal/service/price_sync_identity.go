package service

import (
	"sort"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
)

// 模型身份大小写不敏感，展示/存储写法稳定。
//
// 价格目录（pricingData）、发布修订（priceSyncRevision）与运营手配
// （manual_overrides）三处都按「精确优先、折叠兜底」查找：请求名先按原样命中，
// 命不到再按折叠键（去空白 + 全小写）命中。这样上游真实写法 `MiniMax-M2.1`
// 与全小写 `minimax-m2.1` 命中同一行价格，而存储里只留一个写法。
//
// 折叠只用于**身份比较**，绝不用于改写存储：把键写成全小写正是本卡要修的缺陷。

// priceSyncFoldedModelKey 返回模型名的身份键：去首尾空白后全小写。
// 空名折叠后仍是空串，调用方需自行判空。
func priceSyncFoldedModelKey(model string) string {
	return strings.ToLower(strings.TrimSpace(model))
}

// priceSyncFoldCatalogKeys 为价格目录建立 折叠键 → 目录真实键 的索引。
//
// 同一个折叠键出现多个目录键时（目录本身就有 `Foo` 与 `foo` 两行），按排序取
// 第一个，保证索引确定。精确命中永远优先，所以这只是在精确未命中时的兜底选择。
func priceSyncFoldCatalogKeys(data map[string]*LiteLLMModelPricing) map[string]string {
	if len(data) == 0 {
		return nil
	}
	keys := make([]string, 0, len(data))
	for key := range data {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	fold := make(map[string]string, len(keys))
	for _, key := range keys {
		folded := priceSyncFoldedModelKey(key)
		if folded == "" {
			continue
		}
		if _, exists := fold[folded]; exists {
			continue
		}
		fold[folded] = key
	}
	return fold
}

// lookupCatalogLocked 按「精确优先、折叠兜底」查目录行。调用方必须持有 s.mu。
//
// 精确命中必须排在折叠之前：目录里可以同时存在 `MiniMax-M2.1`（上游真实写法）
// 与 `minimax-m2.1`（历史小写行），此时请求 `minimax-m2.1` 必须拿到它自己那一行。
func (s *PricingService) lookupCatalogLocked(model string) (*LiteLLMModelPricing, bool) {
	if s == nil || len(s.pricingData) == 0 {
		return nil, false
	}
	name := strings.TrimSpace(model)
	if name == "" {
		return nil, false
	}
	if pricing, ok := s.pricingData[name]; ok {
		return pricing, true
	}
	if len(s.pricingFold) == 0 {
		return nil, false
	}
	key, ok := s.pricingFold[priceSyncFoldedModelKey(name)]
	if !ok {
		return nil, false
	}
	if pricing, ok := s.pricingData[key]; ok {
		return pricing, true
	}
	return nil, false
}

// installCatalogLocked 安装新的分层价格目录，并同步重建折叠索引。
// 两个字段必须一起换：只换 pricingData 会让兜底索引指向上一个目录的键。
// 调用方必须持有 s.mu。
//
// 安装前先把「仅大小写不同」的目录行折叠成唯一一行（A6）：同一模型只允许一条
// 价格。折叠发生在安装点而不是查找点，是为了让精确命中与折叠兜底必然返回同一行
// —— 否则请求写法本身就能决定拿到哪一条互相竞争的价格。
func (s *PricingService) installCatalogLocked(data map[string]*LiteLLMModelPricing) {
	data = collapseCaseOnlyCatalogRows(data)
	s.pricingData = data
	s.pricingFold = priceSyncFoldCatalogKeys(data)
}

// collapseCaseOnlyCatalogRows 把折叠身份相同的目录行合并成唯一一行。
//
// 生产上同一身份出现两行通常来自「覆盖层按另一种写法另起一条」的历史数据。合并
// 规则固定、与 map 遍历顺序无关：带托管价目（tariff 或显式计费模式）的行优先，
// 其次按字典序取第一个键。被合并掉的键不保留副本：它们的字段只在胜出行缺字段时
// 补进去。
func collapseCaseOnlyCatalogRows(data map[string]*LiteLLMModelPricing) map[string]*LiteLLMModelPricing {
	if len(data) == 0 {
		return data
	}
	groups := map[string][]string{}
	for key := range data {
		folded := priceSyncFoldedModelKey(key)
		if folded == "" {
			continue
		}
		groups[folded] = append(groups[folded], key)
	}
	duplicates := false
	for _, keys := range groups {
		if len(keys) > 1 {
			duplicates = true
			break
		}
	}
	if !duplicates {
		return data
	}
	for _, keys := range groups {
		if len(keys) < 2 {
			continue
		}
		sort.Strings(keys)
		winner := keys[0]
		for _, key := range keys {
			row := data[key]
			if row == nil {
				continue
			}
			if row.tariff != nil || row.explicitMode() || row.unitPrice != nil {
				winner = key
				break
			}
		}
		winnerRow := data[winner]
		for _, key := range keys {
			if key == winner {
				continue
			}
			mergeCatalogRowFields(winnerRow, data[key])
			delete(data, key)
		}
	}
	return data
}

// mergeCatalogRowFields 只把目标缺失（零值）的字段从源行补过来。
func mergeCatalogRowFields(dst, src *LiteLLMModelPricing) {
	if dst == nil || src == nil {
		return
	}
	if dst.LiteLLMProvider == "" {
		dst.LiteLLMProvider = src.LiteLLMProvider
	}
	if dst.Mode == "" {
		dst.Mode = src.Mode
	}
	if dst.GloryBillingMode == "" {
		dst.GloryBillingMode = src.GloryBillingMode
	}
	if dst.unitPrice == nil {
		dst.unitPrice = src.unitPrice
	}
	if dst.tariff == nil {
		dst.tariff = src.tariff
	}
	if !dst.TokenPricingAbsent && (dst.InputCostPerToken == 0 && dst.OutputCostPerToken == 0) {
		dst.InputCostPerToken = src.InputCostPerToken
		dst.OutputCostPerToken = src.OutputCostPerToken
	}
	if dst.OutputCostPerImage == 0 {
		dst.OutputCostPerImage = src.OutputCostPerImage
	}
	if dst.priceOverrides == (tokenPriceOverrides{}) {
		dst.priceOverrides = src.priceOverrides
	}
}

// priceSyncRevisionKeys 汇总修订里出现过的全部模型键及其来源优先级。
//
// 同一个身份（折叠键）在修订里可能同时有多个写法：运营手配条目
// （manual_overrides）是显式的运营写法，优先级最高；其余按 Models / Entries /
// CatalogWithheld 的顺序取第一个出现者。调用方用它决定「这一轮该更新哪个写法」。
type priceSyncRevisionKeyIndex struct {
	// byIdentity 是 折叠键 → 修订里的稳定写法。
	byIdentity map[string]string
	// exact 记录修订里真实存在的写法，用于精确命中。
	exact map[string]bool
}

func (x *priceSyncRevisionKeyIndex) canonical(model string) string {
	if x == nil {
		return model
	}
	name := strings.TrimSpace(model)
	if name == "" {
		return model
	}
	if x.exact[name] {
		return name
	}
	if key, ok := x.byIdentity[priceSyncFoldedModelKey(name)]; ok {
		return key
	}
	return name
}

// addSpelling 登记一个「本轮范围的写法」，只在该身份还没有代表写法时生效。
//
// 用途：主动同步的请求（或站内清单）给了 `MiniMax-M2.1`，而修订里还没有这个
// 身份——采集侧按小写产出 `minimax-m2.1`。把请求写法先登记进来，采集结果就会
// 对齐到请求写法，而不是因为键名对不上被判成「无报价」（首轮主动同步漏价的
// 根因）。修订里已有写法时它优先，保持已发布行的显示名稳定（A5）。
func (x *priceSyncRevisionKeyIndex) addSpelling(key string) {
	if x == nil {
		return
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return
	}
	if x.exact[key] {
		return
	}
	folded := priceSyncFoldedModelKey(key)
	if folded != "" {
		if _, exists := x.byIdentity[folded]; exists {
			// 这个身份在修订里已有稳定写法：只登记「它属于范围内」，绝不因
			// 请求/站内清单用了另一种写法就把 identity 指到新写法上。否则
			// `minimax-m2.1` 会把已有的 `MiniMax-M2.1` 行劈成第二条（A6）。
			return
		}
		x.byIdentity[folded] = key
	}
	x.exact[key] = true
}

// priceSyncKeyIndex 建立修订范围的写法索引。调用方不持有锁：修订是不可变快照。
func priceSyncKeyIndex(h *priceSyncRevision) *priceSyncRevisionKeyIndex {
	index := &priceSyncRevisionKeyIndex{byIdentity: map[string]string{}, exact: map[string]bool{}}
	if h == nil {
		return index
	}
	add := func(key string) {
		key = strings.TrimSpace(key)
		if key == "" {
			return
		}
		index.exact[key] = true
		folded := priceSyncFoldedModelKey(key)
		if folded == "" {
			return
		}
		if _, exists := index.byIdentity[folded]; exists {
			return
		}
		index.byIdentity[folded] = key
	}
	// 运营写法优先：manual_overrides 的键就是运营敲进去的那一串。
	for _, key := range sortedStrings(h.Settings.ManualOverrides) {
		add(key)
	}
	for _, key := range sortedStrings(h.Models) {
		add(key)
	}
	for _, key := range sortedStrings(h.Entries) {
		add(key)
	}
	for _, key := range sortedStrings(h.CatalogWithheld) {
		add(key)
	}
	return index
}

// renamePriceSyncKey 把修订里的一个模型键整体改写成另一个写法。
// 用于「运营在 manual_overrides 里显式改写大小写」与「来源首次以不同大小写出现」：
// 原地改名、保留其余字段，绝不新建一条仅大小写不同的第二行。
//
// 目标写法已被占用时（历史数据里同一身份存了两个写法）按身份合并到目标：
// 保留目标自己的行，源行里目标缺失的字段（Auto / Effective / 手配卡片 / 拒售
// 墓碑）补过去。只搬 map 键会留下目标处那份旧行、源行那份新价，两条都算数。
func (h *priceSyncRevision) renamePriceSyncKey(from, to string) bool {
	if h == nil {
		return false
	}
	from, to = strings.TrimSpace(from), strings.TrimSpace(to)
	if from == "" || to == "" || from == to {
		return false
	}
	if priceSyncFoldedModelKey(from) != priceSyncFoldedModelKey(to) {
		// 不同身份之间不叫改名：那是两条模型，不能互相覆盖。
		return false
	}
	return h.mergePriceSyncSpelling(from, to)
}

// mergePriceSyncSpelling 把写法 from 的整条行合并进写法 to，并删除 from。
//
// 合并规则固定（不依赖 map 遍历顺序）：
//   - Models：目标行缺失的 Auto / Effective / 标志位从源行补；两边都有时保留目标行。
//   - Entries：目标缺失时搬过去；都有时保留目标（目标写法是运营选定的写法）。
//   - CatalogWithheld：目标缺失理由时搬过去。
//   - Settings.ManualOverrides：目标缺失卡片时搬过去。
//   - 搬过去的报价里 Auto.Model / Effective.Model 跟着改写成本身份的新写法（同一
//     身份才改，身份不符是采集侧真实错误，不能洗白）。
func (h *priceSyncRevision) mergePriceSyncSpelling(from, to string) bool {
	if h == nil {
		return false
	}
	from, to = strings.TrimSpace(from), strings.TrimSpace(to)
	if from == "" || to == "" || from == to {
		return false
	}
	folded := priceSyncFoldedModelKey(from)
	if folded == "" || folded != priceSyncFoldedModelKey(to) {
		return false
	}
	changed := false
	if src, ok := h.Models[from]; ok {
		dst := h.Models[to]
		if dst == nil {
			src.rewriteOwnQuoteModel(to)
			h.Models[to] = src
		} else if mergePriceSyncModelRow(dst, src) {
			dst.rewriteOwnQuoteModel(to)
		} else {
			dst.rewriteOwnQuoteModel(to)
		}
		delete(h.Models, from)
		changed = true
	}
	if raw, ok := h.Entries[from]; ok {
		if _, occupied := h.Entries[to]; !occupied {
			h.Entries[to] = raw
		}
		delete(h.Entries, from)
		changed = true
	}
	if reason, ok := h.CatalogWithheld[from]; ok {
		if h.CatalogWithheld == nil {
			h.CatalogWithheld = map[string]string{}
		}
		if _, occupied := h.CatalogWithheld[to]; !occupied {
			h.CatalogWithheld[to] = reason
		}
		delete(h.CatalogWithheld, from)
		if len(h.CatalogWithheld) == 0 {
			h.CatalogWithheld = nil
		}
		changed = true
	}
	if h.Settings.ManualOverrides != nil {
		if card, ok := h.Settings.ManualOverrides[from]; ok {
			if _, occupied := h.Settings.ManualOverrides[to]; !occupied {
				h.Settings.ManualOverrides[to] = card
			}
			delete(h.Settings.ManualOverrides, from)
			changed = true
		}
	}
	return changed
}

// rewriteOwnQuoteModel 把本行报价自称的模型改成 rowKey：只在本行报价的 Model 与
// 行键是同一身份时改写（采集侧身份错误不能被改名洗白）。
func (m *priceSyncModel) rewriteOwnQuoteModel(rowKey string) {
	if m == nil {
		return
	}
	folded := priceSyncFoldedModelKey(rowKey)
	for _, q := range []*PriceSyncQuote{m.Auto, m.Effective} {
		if q == nil || q.Model == "" || folded == "" {
			continue
		}
		if priceSyncFoldedModelKey(q.Model) == folded {
			q.Model = rowKey
		}
	}
}

// mergePriceSyncModelRow 把源行里目标缺失的字段补进目标行。
func mergePriceSyncModelRow(dst, src *priceSyncModel) bool {
	if dst == nil || src == nil {
		return false
	}
	changed := false
	if dst.Auto == nil && src.Auto != nil {
		dst.Auto = src.Auto
		changed = true
	}
	if dst.Effective == nil && src.Effective != nil {
		dst.Effective = src.Effective
		changed = true
	}
	if src.NativeCNY && !dst.NativeCNY {
		dst.NativeCNY = true
		changed = true
	}
	if src.External && !dst.External {
		dst.External = true
		changed = true
	}
	if src.LegacyAuto && !dst.LegacyAuto {
		dst.LegacyAuto = true
		changed = true
	}
	if dst.LegacyQuarantine == nil && src.LegacyQuarantine != nil {
		dst.LegacyQuarantine = src.LegacyQuarantine
		changed = true
	}
	if dst.ManualEvidence == "" && src.ManualEvidence != "" {
		dst.ManualEvidence = src.ManualEvidence
		changed = true
	}
	if src.Issue != "" && (dst.Issue == "" || (officialContradictedTariff(src.Issue) && !officialContradictedTariff(dst.Issue))) {
		dst.Issue = src.Issue
		changed = true
	}
	if src.PreserveRestoreProjection && !dst.PreserveRestoreProjection {
		dst.PreserveRestoreProjection = true
		changed = true
	}
	if src.ScopeNoQuote && !dst.ScopeNoQuote {
		dst.ScopeNoQuote = true
		changed = true
	}
	return changed
}

// dedupePriceSyncSpellings 把修订里仅大小写不同的多写法折叠成唯一一行（A6）。
//
// 生产路径不该出现这种情况（保存与采集都按身份对齐），但历史修订可能有：旧版本
// 按小写写手配、旧覆盖文件按上游写法写条目，升级后就并存。只在发布时折叠，规则
// 固定：手配卡片 > 有 Auto/Effective 的行 > 有条目的行，同级按字典序取第一个。
//
// inScope 非 nil 时只折叠范围内的身份。范围同步绝不能借「顺手清理历史重复写法」
// 的名义删掉范围外的行——那是一次发布把范围外账本改掉（B3 禁止）。全表清理属于
// 有权修改这些行的入口（全量同步与保存路径）。
func dedupePriceSyncSpellings(h *priceSyncRevision, inScope func(string) bool) bool {
	if h == nil {
		return false
	}
	seen := map[string][]string{}
	add := func(key string) {
		key = strings.TrimSpace(key)
		if key == "" {
			return
		}
		if inScope != nil && !inScope(key) {
			return
		}
		folded := priceSyncFoldedModelKey(key)
		if folded == "" {
			return
		}
		for _, existing := range seen[folded] {
			if existing == key {
				return
			}
		}
		seen[folded] = append(seen[folded], key)
	}
	for _, key := range sortedStrings(h.Models) {
		add(key)
	}
	for _, key := range sortedStrings(h.Entries) {
		add(key)
	}
	for _, key := range sortedStrings(h.CatalogWithheld) {
		add(key)
	}
	for _, key := range sortedStrings(h.Settings.ManualOverrides) {
		add(key)
	}
	foldedKeys := make([]string, 0, len(seen))
	for folded := range seen {
		foldedKeys = append(foldedKeys, folded)
	}
	sort.Strings(foldedKeys)
	changed := false
	for _, folded := range foldedKeys {
		keys := seen[folded]
		if len(keys) < 2 {
			continue
		}
		winner := pickPriceSyncSpelling(h, keys)
		for _, key := range keys {
			if key == winner {
				continue
			}
			// 墓碑在合并目标缺失时搬过去，所以先合并再判断：目标已有的墓碑不被覆盖。
			if h.mergePriceSyncSpelling(key, winner) {
				changed = true
			}
		}
		logger.LegacyPrintf("service.pricing", "[Pricing] Collapsed case-only duplicate rows for %q: kept %q, merged %s", folded, winner, strings.Join(keys, ","))
	}
	return changed
}

// pickPriceSyncSpelling 在同一身份的多个写法里挑唯一代表，规则固定：
// 带手配卡片的（权重 4）> 有 Auto/Effective 的（权重 2）> 有条目的（权重 1），
// 同级按字典序取第一个。字典序排序保证结果与 map 遍历顺序无关。
func pickPriceSyncSpelling(h *priceSyncRevision, keys []string) string {
	sorted := append([]string(nil), keys...)
	sort.Strings(sorted)
	best, bestScore := sorted[0], -1
	for _, key := range sorted {
		score := 0
		if _, ok := h.Settings.ManualOverrides[key]; ok {
			score += 4
		}
		if m := h.Models[key]; m != nil {
			if m.Auto != nil || m.Effective != nil {
				score += 2
			}
		}
		if _, ok := h.Entries[key]; ok {
			score++
		}
		if score > bestScore {
			best, bestScore = key, score
		}
	}
	return best
}

// priceSyncRevisionDuplicateIdentities 返回修订里「仅大小写不同」的多写法身份。
// A6 要求发布数据里不得出现这种行；生产路径不该出现，出现即数据缺陷，供测试与
// 诊断使用。
func priceSyncRevisionDuplicateIdentities(h *priceSyncRevision) map[string][]string {
	out := map[string][]string{}
	if h == nil {
		return out
	}
	seen := map[string][]string{}
	for key := range h.Models {
		folded := priceSyncFoldedModelKey(key)
		if folded != "" {
			seen[folded] = append(seen[folded], key)
		}
	}
	for _, key := range sortedStrings(h.Entries) {
		folded := priceSyncFoldedModelKey(key)
		if folded == "" {
			continue
		}
		if _, inModels := h.Models[key]; inModels {
			continue
		}
		seen[folded] = append(seen[folded], key)
	}
	for folded, keys := range seen {
		if len(keys) > 1 {
			sort.Strings(keys)
			out[folded] = keys
		}
	}
	return out
}

// canonicalizePriceSyncCollection 把本轮采集结果的模型键对齐到修订里既有的写法。
//
// 采集侧（models.dev / basellm / 一手文档）统一按折叠键（全小写）产出，而修订
// 里可能存着上游真实写法（`MiniMax-M2.1`）。不做这层对齐，同一模型会因为大小写
// 不同长成第二条行（A6 禁止），并且范围同步的「范围外一字不改」也会因为键名
// 对不上而误判。
//
// 只改键、不改值；采集结果里同一身份出现多个写法时按排序取第一个，保证确定。
func canonicalizePriceSyncCollection(c *PriceSyncCollection, index *priceSyncRevisionKeyIndex) {
	if c == nil || index == nil {
		return
	}
	c.Quotes = canonicalizePriceSyncQuotes(c.Quotes, index)
	c.NativeModels = canonicalizePriceSyncFlags(c.NativeModels, index)
	c.Problems = canonicalizePriceSyncStrings(c.Problems, index)
	c.LegacyUSDEstimates = canonicalizePriceSyncStrings(c.LegacyUSDEstimates, index)
}

func canonicalizePriceSyncQuotes(in map[string]PriceSyncQuote, index *priceSyncRevisionKeyIndex) map[string]PriceSyncQuote {
	if len(in) == 0 {
		return in
	}
	out := make(map[string]PriceSyncQuote, len(in))
	for _, key := range sortedStrings(in) {
		quote := in[key]
		canonical := index.canonical(key)
		if _, exists := out[canonical]; exists {
			continue
		}
		// 只对齐「报价自称的模型与它的键是同一个身份」这一种情况。键与
		// quote.Model 折叠后不一致，是采集侧真实的身份错误（priceSyncValid 会
		// 据此拒绝），改掉 quote.Model 会把这个错误洗白成合法报价。
		if quote.Model == "" || priceSyncFoldedModelKey(quote.Model) == priceSyncFoldedModelKey(key) {
			quote.Model = canonical
		}
		out[canonical] = quote
	}
	return out
}

func canonicalizePriceSyncFlags(in map[string]bool, index *priceSyncRevisionKeyIndex) map[string]bool {
	if len(in) == 0 {
		return in
	}
	out := make(map[string]bool, len(in))
	for _, key := range sortedStrings(in) {
		canonical := index.canonical(key)
		if _, exists := out[canonical]; exists {
			continue
		}
		out[canonical] = in[key]
	}
	return out
}

func canonicalizePriceSyncStrings(in map[string]string, index *priceSyncRevisionKeyIndex) map[string]string {
	if len(in) == 0 {
		return in
	}
	out := make(map[string]string, len(in))
	for _, key := range sortedStrings(in) {
		canonical := index.canonical(key)
		if _, exists := out[canonical]; exists {
			continue
		}
		out[canonical] = in[key]
	}
	return out
}
