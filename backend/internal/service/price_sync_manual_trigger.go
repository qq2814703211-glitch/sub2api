package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// 主动同步（需求 B）：「立即检测并同步指定模型 / 站内全部模型」。
//
// 定时任务（Start，默认 10 分钟）的行为一字不变，仍在 syncPublished 全量路径上。
// 这里新增的是一条**按范围**发布的口径：立即从现有全部来源重新采集
// （collectPriceSyncV2：models.dev + cny-official basellm + 一手文档），只对范围
// 内的模型发布修订，范围外模型的 Auto / Effective / Issue / entries 一字不改。

var (
	// ErrPriceSyncInProgress 表示同一时刻已有一轮同步在跑（含定时任务）。
	// 第二个请求直接 409，不排进队列：采集是重活，排队只会让按钮长时间假死。
	ErrPriceSyncInProgress = errors.New("价格同步正在进行，请稍后重试")
	// ErrPriceSyncScopeInvalid 表示同步请求的范围参数不合法。
	ErrPriceSyncScopeInvalid = errors.New("无效的同步范围")
)

const (
	// priceSyncScopeSite 是「站内全部模型」。
	priceSyncScopeSite = "site"
	// priceSyncScopeModels 是「指定模型」。
	priceSyncScopeModels = "models"
	// priceSyncRequestModelLimit 是单次指定模型的上限。
	priceSyncRequestModelLimit = 500

	// 结果行的 status 取值，前端直接消费（B6）。
	priceSyncStatusAdded     = "added"
	priceSyncStatusUpdated   = "updated"
	priceSyncStatusUnchanged = "unchanged"
	priceSyncStatusNoQuote   = "no_quote"
	priceSyncStatusFailed    = "failed"

	// priceSyncMessageNoQuote 是「所有来源都没有该模型报价」的固定文案（B5）。
	priceSyncMessageNoQuote = "来源未提供该模型报价"
)

// PriceSyncRequest 是 POST /admin/model-pricing-sync/sync 的请求体。
// scope 与 models 二选一。
type PriceSyncRequest struct {
	// Scope 取 "site"（站内全部模型）。
	Scope string `json:"scope,omitempty"`
	// Models 是显式指定的模型名清单，1..500 条，去重按大小写不敏感。
	Models []string `json:"models,omitempty"`
	// 键出现即算提供，包括显式 null、空数组和空字符串。
	modelsPresent bool
	scopePresent  bool
}

// UnmarshalJSON 记录 scope / models 键是否出现，同时保持原有字段语义。
func (r *PriceSyncRequest) UnmarshalJSON(data []byte) error {
	var raw struct {
		Scope  json.RawMessage `json:"scope"`
		Models json.RawMessage `json:"models"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	type plain PriceSyncRequest
	var fields plain
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	*r = PriceSyncRequest(fields)
	r.modelsPresent = raw.Models != nil
	r.scopePresent = raw.Scope != nil
	return nil
}

// PriceSyncResult 是单个模型的同步结果。
type PriceSyncResult struct {
	Model    string `json:"model"`
	Status   string `json:"status"`
	Source   string `json:"source"`
	Currency string `json:"currency"`
	Message  string `json:"message"`
}

// PriceSyncTotals 是本轮结果的汇总计数。
type PriceSyncTotals struct {
	Added     int `json:"added"`
	Updated   int `json:"updated"`
	Unchanged int `json:"unchanged"`
	NoQuote   int `json:"no_quote"`
	Failed    int `json:"failed"`
}

// PriceSyncRunReport 是主动同步的响应体（B6 字段名照此，前端直接消费）。
type PriceSyncRunReport struct {
	Revision   string            `json:"revision"`
	Changed    bool              `json:"changed"`
	Scope      string            `json:"scope"`
	ModelCount int               `json:"model_count"`
	DurationMS int64             `json:"duration_ms"`
	Results    []PriceSyncResult `json:"results"`
	Totals     PriceSyncTotals   `json:"totals"`
	// SiteModelDefinition 是「站内模型」的定义原文（B4）：响应必须自带口径，
	// 运营不必去读代码才知道 site scope 覆盖哪些模型。
	SiteModelDefinition string `json:"site_model_definition"`
}

// PriceSyncSiteModelDefinition 是 B4 站内模型定义的原文，status 与主动同步响应
// 共用一份，避免两处措辞漂移。
const PriceSyncSiteModelDefinition = "所有渠道 ModelPricing[].Models ∪ 所有渠道 ModelMapping 的键 ∪ 当前 pricing_v2.models 键；按大小写不敏感去重"

// SiteModelLister 是「站内模型」的只读清单来源。
//
// 定义（B4）：所有渠道 ModelPricing[].Models ∪ 所有渠道 ModelMapping 的键 ∪
// 当前 pricing_v2.models 键；去重按大小写不敏感，保留一个稳定写法。生产实现见
// 仓库层的 repository.ChannelSiteModelsProvider；不注入时退化成只用 pricing_v2.models。
type SiteModelLister interface {
	SiteModels(ctx context.Context, published []string) ([]string, error)
}

// priceSyncRunGuard 让同一进程内只有一个同步在跑（含定时任务）。
//
// 跨实例的并发由发布修订的 CAS 兜住（别的实例已发新修订 → ErrPriceSyncConflict
// → 409）；进程内这把锁保证第二个按钮点击立刻 409，而不是白等一次完整采集。
type priceSyncRunGuard struct {
	mu   sync.Mutex
	held bool
}

// tryAcquire 尝试占位，已被占用时返回 false。
func (g *priceSyncRunGuard) tryAcquire() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.held {
		return false
	}
	g.held = true
	return true
}

func (g *priceSyncRunGuard) release() {
	g.mu.Lock()
	g.held = false
	g.mu.Unlock()
}

// validatePriceSyncRequest 把请求体规整成 (scope, 模型清单)。
//
// 两者同时出现或都为空都是 400，错误信息明确说明。指定模型的去重按大小写不敏感，
// 保留首个原始写法（稳定写法）。上限 500 条。
//
// 「出现」按 JSON 键判定，不按值长度：`{"scope":"site","models":[]}` 是两个字段
// 同时出现（显式空 models 也不能当没写），必须 400 而不是发布一轮 site 同步。
func validatePriceSyncRequest(req *PriceSyncRequest) (string, []string, error) {
	if req == nil {
		return "", nil, fmt.Errorf("%w: 请求体不能为空", ErrPriceSyncScopeInvalid)
	}
	scope := strings.ToLower(strings.TrimSpace(req.Scope))
	hasScope := req.scopePresent || scope != ""
	hasModels := req.modelsPresent || len(req.Models) > 0
	switch {
	case hasScope && hasModels:
		return "", nil, fmt.Errorf("%w: scope 与 models 只能二选一，不能同时出现（models 为空数组也算出现）", ErrPriceSyncScopeInvalid)
	case !hasScope && !hasModels:
		return "", nil, fmt.Errorf("%w: 必须提供 scope=\"site\"（站内全部模型）或 models（指定模型）", ErrPriceSyncScopeInvalid)
	}
	if hasScope {
		if scope != priceSyncScopeSite {
			return "", nil, fmt.Errorf("%w: scope 只支持 \"site\"，收到 %q；指定模型请用 models", ErrPriceSyncScopeInvalid, req.Scope)
		}
		return priceSyncScopeSite, nil, nil
	}
	models, err := normalizePriceSyncRequestModels(req.Models)
	if err != nil {
		return "", nil, err
	}
	return priceSyncScopeModels, models, nil
}

// normalizePriceSyncRequestModels 去空白、按大小写不敏感去重，保留首个原始写法。
func normalizePriceSyncRequestModels(in []string) ([]string, error) {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		key := strings.TrimSpace(raw)
		if key == "" {
			continue
		}
		folded := priceSyncFoldedModelKey(key)
		if _, dup := seen[folded]; dup {
			continue
		}
		seen[folded] = struct{}{}
		out = append(out, key)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: models 去空白后为空", ErrPriceSyncScopeInvalid)
	}
	if len(out) > priceSyncRequestModelLimit {
		return nil, fmt.Errorf("%w: models 上限 %d 条，收到 %d 条（去重后）", ErrPriceSyncScopeInvalid, priceSyncRequestModelLimit, len(out))
	}
	sort.Strings(out)
	return out, nil
}

// priceSyncModelBefore 是同步前某个范围模型的定价快照，用于判定 added/updated。
type priceSyncModelBefore struct {
	existed bool
	row     json.RawMessage
}

// SyncModels 立即同步指定范围的价格。
//
// scope 为 "site" 时按站内清单限定范围；为 "models" 时按请求里的模型限定。
// 返回的 report 即使部分模型失败也会带上逐模型结果；只有「整轮无法采集」
// 「站内清单读取失败」或「修订 CAS 失败」才返回 error。
func (s *ModelPricingSyncService) SyncModels(ctx context.Context, req *PriceSyncRequest) (*PriceSyncRunReport, error) {
	if s == nil {
		return nil, fmt.Errorf("price sync service is not configured")
	}
	if !s.SyncEnabled() {
		return nil, fmt.Errorf("model pricing sync requires pricing.override_file")
	}
	scopeName, models, err := validatePriceSyncRequest(req)
	if err != nil {
		return nil, err
	}
	if !s.syncGuard.tryAcquire() {
		return nil, ErrPriceSyncInProgress
	}
	defer s.syncGuard.release()

	started := time.Now()
	var scope *priceSyncRunScope
	switch scopeName {
	case priceSyncScopeModels:
		scope = newPriceSyncRunScope(scopeName, models)
	case priceSyncScopeSite:
		// 站内全部模型：先取站内清单，再按它限定范围。
		siteModels, listErr := s.SiteModelNames(ctx)
		if listErr != nil {
			return nil, listErr
		}
		models = siteModels
		// 空并集是「站内没有任何模型」，不是「同步全部来源」：把它当成全量
		// （scope=nil）会把范围外的价格一并发布出去，scope=site 就变成了
		// scope=all。空范围只能是空操作 —— 不采集、不发布、修订不动。
		if len(siteModels) == 0 {
			head, headErr := s.publish(ctx, nil)
			if headErr != nil {
				return nil, headErr
			}
			return newPriceSyncReport(scopeName, head, head.Revision, nil, time.Since(started)), nil
		}
		scope = newPriceSyncRunScope(scopeName, siteModels)
	}
	before, beforeRevision, err := s.snapshotSyncScope(ctx, scope, models)
	if err != nil {
		return nil, err
	}
	_, head, _, err := s.syncPublishedScope(ctx, scope)
	if err != nil {
		return nil, err
	}
	// 回执必须报本轮提交的修订：提交后重新读全局 head 会把紧随其后的另一节点
	// 发布写成我们的结果（reviewer 用受控时序复现过）。
	if head == nil {
		head, err = s.publish(ctx, nil)
		if err != nil {
			return nil, err
		}
	}
	report := newPriceSyncReport(scopeName, head, beforeRevision, before, time.Since(started))
	return report, nil
}

// newPriceSyncReport 用「发布前的行快照 + 本轮提交的修订」拼出逐模型结果。
func newPriceSyncReport(
	scopeName string,
	head *priceSyncRevision,
	beforeRevision string,
	before map[string]priceSyncModelBefore,
	duration time.Duration,
) *PriceSyncRunReport {
	report := &PriceSyncRunReport{
		Scope:               scopeName,
		ModelCount:          len(before),
		DurationMS:          duration.Milliseconds(),
		Results:             []PriceSyncResult{},
		SiteModelDefinition: PriceSyncSiteModelDefinition,
	}
	if head != nil {
		report.Revision = head.Revision
		report.Changed = head.Revision != beforeRevision
	}
	for _, model := range sortedStrings(before) {
		report.Results = append(report.Results, priceSyncResultOf(model, before[model], head))
	}
	for _, result := range report.Results {
		switch result.Status {
		case priceSyncStatusAdded:
			report.Totals.Added++
		case priceSyncStatusUpdated:
			report.Totals.Updated++
		case priceSyncStatusNoQuote:
			report.Totals.NoQuote++
		case priceSyncStatusFailed:
			report.Totals.Failed++
		default:
			report.Totals.Unchanged++
		}
	}
	return report
}

// priceSyncResultOf 用发布前后的行快照判定单个模型的结果。
//
// added   = 发布前没有这一行，发布后有了；
// updated = 发布前已有且行内容变了；
// no_quote = 本轮确认缺价，或发布后仍无自动报价；
// failed  = 相关来源故障，或有自动报价但诊断需要处理；
// unchanged = 其余（行内容逐字节相同）。
func priceSyncResultOf(model string, before priceSyncModelBefore, head *priceSyncRevision) PriceSyncResult {
	result := PriceSyncResult{Model: model, Status: priceSyncStatusUnchanged}
	if head == nil {
		return result
	}
	row := head.Models[model]
	manualCard := false
	if head.Settings.ManualOverrides != nil {
		_, manualCard = priceSyncManualOverride(head.Settings.ManualOverrides, model)
	}
	if row != nil {
		quote := row.Effective
		if quote == nil {
			quote = row.Auto
		}
		if quote != nil {
			result.Source = quote.Provider
			result.Currency = quote.Currency
		}
		if priceSyncSourceOutageDiagnosis(row.Issue) {
			result.Status = priceSyncStatusFailed
			result.Message = row.Issue
			return result
		}
	}
	// 「没有任何自动报价」优先于「有阻断性诊断」：B5 的站内占位行必须报 no_quote，
	// 否则前端会把「来源未提供该模型报价」渲染成失败。运营手配卡片同样没有自动
	// 报价，但它有自己的 Effective 在计费，属于正常状态而非执行失败。
	if row == nil || row.Auto == nil {
		if manualCard && (row == nil || row.Effective != nil) && (row == nil || row.Issue == "" || row.ScopeNoQuote) {
			// 手工价卡：没有自动报价是常态，结果按「有没有变成新行」归类。
			switch {
			case !before.existed && row != nil:
				result.Status = priceSyncStatusAdded
			case row != nil && row.ScopeNoQuote:
				result.Status = priceSyncStatusNoQuote
				result.Message = row.Issue
			}
			return result
		}

		result.Status = priceSyncStatusNoQuote
		if row != nil && row.Issue != "" {
			result.Message = row.Issue
		} else {
			result.Message = priceSyncMessageNoQuote
		}
		return result
	}
	// A confirmed absence can retain a previous Auto. A supplemental
	// diagnostic on an installed quote still uses the projection comparison.
	if row.ScopeNoQuote && row.Issue == priceSyncMessageNoQuote {
		result.Status = priceSyncStatusNoQuote
		result.Message = row.Issue
		return result
	}
	afterRaw, afterExists := head.Entries[model]
	switch {
	case !afterExists && !before.existed:
		result.Status = priceSyncStatusNoQuote
		result.Message = priceSyncMessageNoQuote
		if row.Issue != "" {
			result.Message = row.Issue
		}
		return result
	case !before.existed:
		result.Status = priceSyncStatusAdded
	case !priceSyncEqualRowRaw(before.row, afterRaw):
		result.Status = priceSyncStatusUpdated
	}
	if row.Issue != "" {
		result.Message = row.Issue
		if !row.ScopeNoQuote {
			result.Status = priceSyncStatusFailed
		}
	}
	return result
}

// priceSyncEqualRowRaw 比较两段 override 行，nil 与空串等价。
func priceSyncEqualRowRaw(a, b json.RawMessage) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	return samePriceSyncRow(a, b)
}

// snapshotSyncScope 记录本轮范围内每个模型在发布前的行与修订号。
//
// 范围为空（全量同步）时按「修订里已有的键 ∪ 传入的候选清单」取并集，
// 保证结果行覆盖到实际可能被改动的模型。
func (s *ModelPricingSyncService) snapshotSyncScope(ctx context.Context, scope *priceSyncRunScope, candidates []string) (map[string]priceSyncModelBefore, string, error) {
	h, err := s.publish(ctx, nil)
	if err != nil {
		return nil, "", err
	}
	out := map[string]priceSyncModelBefore{}
	index := priceSyncKeyIndex(h)
	add := func(model string) {
		key := index.canonical(model)
		if _, exists := out[key]; exists {
			return
		}
		out[key] = priceSyncModelBefore{existed: false, row: h.Entries[key]}
		if _, hadRow := h.Models[key]; hadRow {
			out[key] = priceSyncModelBefore{existed: true, row: h.Entries[key]}
			return
		}
		if raw, hadRow := h.Entries[key]; hadRow {
			out[key] = priceSyncModelBefore{existed: true, row: raw}
		}
	}
	for _, model := range candidates {
		if scope != nil && !scope.includes(model) {
			continue
		}
		add(model)
	}
	if scope != nil {
		for _, model := range sortedStrings(h.Models) {
			if scope.includes(model) {
				add(model)
			}
		}
		for _, model := range sortedStrings(h.Entries) {
			if scope.includes(model) {
				add(model)
			}
		}
		return out, h.Revision, nil
	}
	for _, model := range sortedStrings(h.Models) {
		add(model)
	}
	for _, model := range sortedStrings(h.Entries) {
		add(model)
	}
	return out, h.Revision, nil
}

// SiteModelNames 返回去重后的站内模型清单（B4 的定义）。
//
// 站内清单 = 所有渠道 ModelPricing[].Models ∪ 所有渠道 ModelMapping 的键 ∪
// 当前 pricing_v2.models 键。去重按大小写不敏感，保留一个稳定写法。
func (s *ModelPricingSyncService) SiteModelNames(ctx context.Context) ([]string, error) {
	if s == nil {
		return nil, nil
	}
	s.mu.Lock()
	// s.active 在还没发布过任何修订时是 nil，不能直接取 .Models。
	published := make([]string, 0)
	if s.active != nil {
		published = make([]string, 0, len(s.active.Models))
		for model := range s.active.Models {
			published = append(published, model)
		}
	}
	s.mu.Unlock()
	lister := s.cfg.SiteModels
	if lister == nil {
		return normalizeSiteModelNames(published), nil
	}
	models, err := lister.SiteModels(ctx, published)
	if err != nil {
		return nil, fmt.Errorf("list site models: %w", err)
	}
	// 已发布键优先入表：它们是运营在页面上看到的既有写法，不能被渠道清单里的
	// 另一种大小写顶掉。渠道侧返回的同身份写法随后被去重丢弃。
	return normalizeSiteModelNames(append(append([]string{}, published...), models...)), nil
}

// normalizeSiteModelNames 按大小写不敏感去重并稳定排序，保留首个原始写法。
func normalizeSiteModelNames(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		key := strings.TrimSpace(raw)
		if key == "" {
			continue
		}
		folded := priceSyncFoldedModelKey(key)
		if _, dup := seen[folded]; dup {
			continue
		}
		seen[folded] = struct{}{}
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}
