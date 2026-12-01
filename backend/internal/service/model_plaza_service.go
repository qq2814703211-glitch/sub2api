package service

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// PlazaOfficialPricing 模型广场展示用的全局目录参考价，按计费目录口径返回，不做币种换算。
// Token 价格按每 token 返回，其他单价按 BillingMode 对应的计费单位返回。
// 与计费同源：
// LiteLLM → 内置兜底价卡 → 模型策略。字段为 nil 表示该项缺失；30m/12h 支持显式 0。
type PlazaOfficialPricing struct {
	BillingMode        BillingMode
	UnitPrice          *float64
	PriceWindows       []PriceSyncWindow
	InputPrice         *float64
	OutputPrice        *float64
	CacheWritePrice    *float64 // 5m 缓存写入（= LiteLLM cache_creation）
	CacheWrite1hPrice  *float64 // 1h 缓存写入，仅计费会区分 5m/1h 时给出
	CacheWrite30mPrice *float64 // OpenAI 30m cache-write price
	CacheWrite12hPrice *float64 // OpenAI 12h cache-write price
	CacheReadPrice     *float64
	// Intervals 官方长上下文阶梯（多档时给出），不受分组开关影响。
	Intervals []PlazaOfficialPricingInterval
}

// PlazaOfficialPricingInterval adds catalog-only 30m prices without changing operator cards.
type PlazaOfficialPricingInterval struct {
	PricingInterval
	CacheWrite30mPrice *float64
}

// PlazaCacheWrite30m 是广场实收（分组售价）的 30m 缓存写入价只读投影：
// Base 为首档，Intervals 与 Pricing.intervals 逐档对齐（无阶梯时为 nil）。
//
// 它刻意放在 ChannelModelPricing / PricingInterval 之外：那两个结构是持久化的
// 渠道/分组可写商业卡，展示需求不得借机给它们加列或改 SQL。nil 表示该档确实
// 没有 30m 价（缺项），绝不回退成全局参考价。
type PlazaCacheWrite30m struct {
	Base      *float64
	Intervals []*float64
}

// PlazaModel 模型广场中单个模型条目：按实收口径合成的展示定价 + 官方参考价。
type PlazaModel struct {
	catalogModel    string
	PriceWindows    []PriceSyncWindow
	Name            string
	Platform        string
	Pricing         *ChannelModelPricing
	OfficialPricing *PlazaOfficialPricing
	// CacheWrite30m 是本条目实收口径的 30m 缓存写价只读投影；整条无 30m 价时为 nil。
	CacheWrite30m *PlazaCacheWrite30m
	// LongContextBasis 多档时的计价基准（整单 / 仅超出部分），单档为空。
	LongContextBasis ContextPricingBasis
	// TimePricing 计费会生效的分时倍率时段；无分时为 nil。
	TimePricing *TimePricingSchedule
}

// PlazaGroup 模型广场中以分组为顶层的条目。
//
// 与 AvailableGroupRef 相比多了 Description 与 Models；Models 来自该分组关联渠道的
// 支持模型（普通分组按分组平台隔离，Composite 分组展开关联渠道已配置的
// 具体平台），与「可用渠道」页口径一致。
type PlazaGroup struct {
	ID                 int64
	Name               string
	Description        string
	I18n               GroupI18n
	Platform           string
	SubscriptionType   string
	RateMultiplier     float64
	PeakRateEnabled    bool
	PeakStart          string
	PeakEnd            string
	PeakRateMultiplier float64
	IsExclusive        bool
	// 图片按次实付倍率：ImageRateIndependent 为 true 时，图片计费模型的实付
	// = 档位价 × ImageRateMultiplier，不乘分组/用户专属倍率（与计费口径一致）。
	ImageRateIndependent bool
	ImageRateMultiplier  float64
	// 视频独立倍率与图片独立倍率分别配置，开启时覆盖分组/用户专属倍率。
	VideoRateIndependent bool
	VideoRateMultiplier  float64
	ToolRateIndependent  bool
	ToolRateMultiplier   float64
	// LongContextPricingEnabled 分组是否按上下文长度应用阶梯价；关闭时模型展示的是最低档。
	LongContextPricingEnabled bool
	Models                    []PlazaModel
}

// accountMappingLister 是 GroupRepository 的可选能力：按分组枚举其绑定账号
// 声明的上游模型名。实现方返回 nil,nil 表示该分组没有可用账号映射。
//
// 刻意定义为私有可选接口而不是往 GroupRepository 里加方法：现有 GroupRepository
// 有大量测试替身，加方法会波及所有 mock；而这条能力只有模型广场的展示兜底用得上，
// 用类型断言探测即可，没有实现的仓储自动退回三层来源的既有行为。
type accountMappingLister interface {
	ListAccountMappingModelsByGroup(ctx context.Context, groupID int64) ([]string, error)
}

// ModelPlazaService 聚合模型广场数据。
//
// 模型枚举来自渠道配置；token 模型的展示单价与阶梯由 BillingService 的阶梯表
// 查询给出（与扣费走同一条解析链与计费函数），图片/按次模型沿用渠道/分组档位价。
type ModelPlazaService struct {
	channelRepo    ChannelRepository
	groupRepo      GroupRepository
	pricingService *PricingService
	billingService *BillingService
	resolver       *ModelPricingResolver
}

// NewModelPlazaService 创建模型广场服务。
func NewModelPlazaService(
	channelRepo ChannelRepository,
	groupRepo GroupRepository,
	pricingService *PricingService,
	billingService *BillingService,
	resolver *ModelPricingResolver,
) *ModelPlazaService {
	return &ModelPlazaService{
		channelRepo:    channelRepo,
		groupRepo:      groupRepo,
		pricingService: pricingService,
		billingService: billingService,
		resolver:       resolver,
	}
}

// ListGroups 返回模型广场数据：每个活跃分组附带其可用模型与定价。
//
// 模型枚举口径与 ListAvailable 一致（Active 渠道、SupportedModels ∪ 全局定价回落、
// 平台隔离），仅把顶层从渠道换成分组：
//   - 渠道按 lower(name) 排序后遍历，保证同名模型去重结果确定；
//   - 同分组同名模型「先见者胜」，仅当已存条目无定价而新条目有定价时升级替换；
//   - token 模型的单价与阶梯按实收口径合成（见 ResolveContextPricingSchedule），
//     图片计费模型的档位价按实收口径合成（见 plazaImageDisplayPricing）；
//   - 每个模型附带官方参考价（查不到为 nil）；
//   - 只返回 Models 非空的分组；分组按 RateMultiplier 升序（同倍率按名称），
//     组内模型按名称排序。
//
// 可见性过滤（专属分组）不在此层做，由 handler 按登录态裁剪。
func (s *ModelPlazaService) ListGroups(ctx context.Context) ([]PlazaGroup, error) {
	channels, err := s.channelRepo.ListAll(ctx)
	if err != nil {
		return nil, fmt.Errorf("list channels: %w", err)
	}
	groups, err := s.groupRepo.ListActive(ctx)
	if err != nil {
		return nil, fmt.Errorf("list active groups: %w", err)
	}

	sort.SliceStable(channels, func(i, j int) bool {
		return strings.ToLower(channels[i].Name) < strings.ToLower(channels[j].Name)
	})

	byGroup := make(map[int64]*PlazaGroup, len(groups))
	groupEnt := make(map[int64]*Group, len(groups))
	order := make([]int64, 0, len(groups))
	for i := range groups {
		g := &groups[i]
		byGroup[g.ID] = &PlazaGroup{
			ID:                        g.ID,
			Name:                      g.Name,
			Description:               g.Description,
			I18n:                      g.I18n,
			Platform:                  g.Platform,
			SubscriptionType:          g.SubscriptionType,
			RateMultiplier:            g.RateMultiplier,
			PeakRateEnabled:           g.PeakRateEnabled,
			PeakStart:                 g.PeakStart,
			PeakEnd:                   g.PeakEnd,
			PeakRateMultiplier:        g.PeakRateMultiplier,
			IsExclusive:               g.IsExclusive,
			ImageRateIndependent:      g.ImageRateIndependent,
			ImageRateMultiplier:       g.ImageRateMultiplier,
			VideoRateIndependent:      g.VideoRateIndependent,
			VideoRateMultiplier:       g.VideoRateMultiplier,
			ToolRateIndependent:       g.ToolRateIndependent,
			ToolRateMultiplier:        g.ToolRateMultiplier,
			LongContextPricingEnabled: g.LongContextPricingEnabled,
		}
		groupEnt[g.ID] = g
		order = append(order, g.ID)
	}

	type modelKey struct {
		platform string
		name     string
	}
	// modelIdx[groupID][platform+modelName] = index into byGroup[groupID].Models
	modelIdx := make(map[int64]map[modelKey]int, len(groups))
	// channelBound 记录「该分组确实绑定了 active 渠道」。第四层兜底只认来源配置，
	// 而「绑定过渠道」本身就是一种来源配置：哪怕渠道枚举出来的模型被平台过滤到空，
	// 也不该拿账号映射去补 —— 那会把本平台以外的模型硬塞进这个分组。
	channelBound := make(map[int64]bool, len(order))
	for i := range channels {
		ch := &channels[i]
		if ch.Status != StatusActive {
			continue
		}
		ch.normalizeBillingModelSource()
		supported := ch.SupportedModels()
		fillGlobalPricingFallback(s.pricingService, supported)

		for _, gid := range ch.GroupIDs {
			pg, ok := byGroup[gid]
			if !ok {
				continue
			}
			channelBound[gid] = true
			idx := modelIdx[gid]
			if idx == nil {
				idx = make(map[modelKey]int, len(supported))
				modelIdx[gid] = idx
			}
			for j := range supported {
				m := supported[j]
				catalogModel := ""
				if m.catalogModel != "" && s.billingService.exactCatalogUnit(m.catalogModel) != nil {
					catalogModel = m.catalogModel
				}
				if pg.Platform == PlatformComposite {
					if !isConcreteRequestPlatform(m.Platform) {
						continue
					}
				} else if m.Platform != pg.Platform {
					continue
				}
				key := modelKey{platform: m.Platform, name: m.Name}
				if at, seen := idx[key]; seen {
					// 先见者胜；仅当已存条目无定价而新条目有定价时升级。
					if pg.Models[at].Pricing == nil && m.Pricing != nil {
						pg.Models[at].Pricing = m.Pricing
						pg.Models[at].catalogModel = catalogModel
					}
					continue
				}
				idx[key] = len(pg.Models)
				pg.Models = append(pg.Models, PlazaModel{
					Name:         m.Name,
					catalogModel: catalogModel,
					Platform:     m.Platform,
					Pricing:      m.Pricing,
				})
			}
		}
	}

	officialMemo := make(map[string]*PlazaOfficialPricing)
	out := make([]PlazaGroup, 0, len(order))
	for _, gid := range order {
		pg := byGroup[gid]
		// 分组开启「独立展示」后，用分组自身配置确定模型清单：
		//   * 已绑定渠道的分组：模型清单以分组价卡为准，渠道枚举只用来补价格；
		//   * 未绑定任何渠道的分组（视频 / Image 这类 composite 分组）：
		//     模型清单直接来自分组自己的 model_pricing。
		// 两种情况都不再需要渠道级价卡才能显示价格。
		g := groupEnt[gid]
		if g.ModelPlazaEnabled {
			appendSelfDeclaredModels(ctx, pg, g)
		}
		// 分组开启了模型白名单时，白名单就是「这个分组对外卖哪些模型」的权威清单：
		// 只有被勾选的模型才出现在广场上。未勾选的模型即使渠道支持、价卡里也有价，
		// 也不展示（典型：Grok Ultra 只勾了 4 个模型，价卡外的 grok-4.3 等不显示）。
		//
		// 白名单未开启的分组完全不受影响，仍按价卡/渠道枚举。
		if g.ModelAllowlist.Enabled {
			pruneToGroupAllowlist(pg, g)
			appendAllowlistedModels(pg, g)
		}
		// 关键（无条件生效，不受「独立展示」开关控制）：只要分组有自己的价卡，
		// 模型集就必须收敛到价卡本身。渠道枚举给出的是「渠道支持哪些模型」，
		// 不是「这个分组卖哪些模型」；把两者并集会让绑定了同一渠道的所有分组
		// 都显示该渠道的全部模型（典型：国产之光 混入 gpt-*/grok-*，
		// 视频分组的白名单把整套 claude/gemini 都显示出来）。
		//
		// 这条属于数据归属的不变量，不交给开关决定：否则管理员一旦关掉
		// 「独立展示」，串味立刻复发。开关只影响「没有价卡时是否用白名单兜底」。
		if countGroupCardModels(g) > 0 && !g.ModelAllowlist.Enabled {
			fromChannels := append([]PlazaModel(nil), pg.Models...)
			pruneToGroupCards(pg, g)
			if len(pg.Models) == 0 && len(fromChannels) > 0 {
				pg.Models = fromChannels
			}
		}
		// Native tool endpoints route through the group's allowed chat models;
		// the tool SKUs need not appear on those models' price cards or allowlist.
		if g.Platform == PlatformDeepseek {
			appendPlazaDeepSeekTools(pg)
		}
		// 第四层模型来源（兜底）：分组自身价卡、已启用的白名单、渠道绑定这三层
		// 「来源配置」一个都不存在时，从该分组绑定的 active 账号的
		// credentials.model_mapping 键名推导展示模型。
		//
		// 只影响展示：不写库、不参与计费与路由解析（Pricing 仍由 fillDisplayPricing
		// 按原有链路给出，查不到就为空，由官方参考价兜底）。错误静默跳过：
		// 展示层降级，不能让广场接口因此变成 5xx。
		//
		// 判据是「来源是否配置」，不是「结果是否为空」。这两者不等价：
		// 价卡 / 白名单 / 渠道枚举都可能给出非空来源、却被原有规则过滤成空
		// （白名单勾了但渠道没有、价卡模型被平台过滤、渠道只有别平台的模型），
		// 此时必须保留原有的空结果让分组隐藏，否则会把名单外 / 价卡外的模型
		// 泄漏到广场上。注意白名单只看 Enabled：生产 145 就是 Enabled=false
		// 却残留 16 条 claude-* 条目，若按「条目非空」判断，它永远走不到兜底。
		hasSourceConfig := countGroupCardModels(g) > 0 || g.ModelAllowlist.Enabled || channelBound[gid]
		if len(pg.Models) == 0 && !hasSourceConfig {
			if lister, ok := s.groupRepo.(accountMappingLister); ok {
				if names, err := lister.ListAccountMappingModelsByGroup(ctx, gid); err == nil {
					seen := make(map[string]struct{}, len(names))
					for _, name := range names {
						name = strings.TrimSpace(name)
						if name == "" {
							continue
						}
						if _, dup := seen[name]; dup {
							continue
						}
						seen[name] = struct{}{}
						pg.Models = append(pg.Models, PlazaModel{Name: name, Platform: g.Platform})
					}
				}
			}
		}
		if len(pg.Models) == 0 {
			continue
		}
		sort.SliceStable(pg.Models, func(i, j int) bool {
			if pg.Models[i].Name != pg.Models[j].Name {
				return pg.Models[i].Name < pg.Models[j].Name
			}
			return pg.Models[i].Platform < pg.Models[j].Platform
		})
		for j := range pg.Models {
			m := &pg.Models[j]
			if meter, ok := deepSeekMeter(m.Name, g); ok && g.Platform == PlatformDeepseek {
				s.fillPlazaToolPricing(ctx, m, g, meter)
				continue
			}
			s.fillDisplayPricing(ctx, &pg.Models[j], g)
			pg.Models[j].OfficialPricing = s.lookupOfficialPricing(ctx, firstNonEmpty(pg.Models[j].catalogModel, pg.Models[j].Name), officialMemo)
		}
		out = append(out, *pg)
	}

	sort.SliceStable(out, func(i, j int) bool {
		if out[i].RateMultiplier != out[j].RateMultiplier {
			return out[i].RateMultiplier < out[j].RateMultiplier
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

func appendPlazaDeepSeekTools(pg *PlazaGroup) {
	seen := make(map[string]bool, len(pg.Models))
	for _, m := range pg.Models {
		seen[m.Name] = true
	}
	for _, name := range []string{"deepseek-tools-search", "deepseek-tools-fetch", "deepseek-tools-ocr", "deepseek-tools-asr", "deepseek-tools-tts"} {
		if !seen[name] {
			pg.Models = append(pg.Models, PlazaModel{Name: name, Platform: PlatformDeepseek})
		}
	}
}

func (s *ModelPlazaService) fillPlazaToolPricing(ctx context.Context, m *PlazaModel, g *Group, meter deepSeekToolMeter) {
	// Price one display unit through the read-only settlement calculator. TotalCost
	// excludes the user/group/tool multiplier, which is applied by the UI once.
	quote := OpenAIGatewayService{billingService: s.billingService, resolver: s.resolver}
	cost, err := quote.deepSeekToolCost(ctx, &APIKey{Group: g, GroupID: &g.ID}, m.Name, int(meter.cardDivisor), 1)
	m.Pricing = nil
	if err == nil {
		m.Pricing = &ChannelModelPricing{BillingMode: BillingModePerRequest, PerRequestPrice: &cost.TotalCost}
	}
	// A reference is the exact SKU's catalog rate, in its own unit. Do not
	// substitute a similarly named chat model's token rate for an absent quote.
	if ref, _ := deepSeekCatalogUnit(s.billingService, m.Name); ref != nil {
		m.OfficialPricing = &PlazaOfficialPricing{BillingMode: ref.Mode, UnitPrice: mediaCopyPtr(ref.catalogUnitPrice)}
	}
}

// countGroupCardModels 返回分组价卡声明的模型名总数（去重后）。
// 大于 0 表示这个分组通过价卡显式声明了自己卖哪些模型，此时广场模型集
// 必须收敛到这份清单，不能掺入渠道额外支持的模型。
func countGroupCardModels(g *Group) int {
	if g == nil || len(g.ModelPricing) == 0 {
		return 0
	}
	seen := make(map[string]struct{})
	for i := range g.ModelPricing {
		for _, name := range g.ModelPricing[i].Models {
			name = strings.ToLower(strings.TrimSpace(name))
			if name != "" {
				seen[name] = struct{}{}
			}
		}
	}
	return len(seen)
}

// pruneToGroupCards 把 pg.Models 收敛到分组价卡声明的模型集合。
//
// 平台维度必须一起考虑：同名模型可能挂在别的平台下（composite 分组尤其如此），
// 因此允许的条件是「名字出现在价卡里」，同时保留原本通过平台过滤的条目——
// 平台过滤在上游 appendSelfDeclaredModels 的 add 里已经做过，这里只按名字裁剪。
func pruneToGroupCards(pg *PlazaGroup, g *Group) {
	if pg == nil || g == nil {
		return
	}
	allowed := make(map[string]struct{})
	for i := range g.ModelPricing {
		for _, name := range g.ModelPricing[i].Models {
			name = strings.ToLower(strings.TrimSpace(name))
			if name != "" {
				allowed[name] = struct{}{}
			}
		}
	}
	if len(allowed) == 0 {
		return
	}
	kept := pg.Models[:0]
	for _, m := range pg.Models {
		if _, ok := allowed[strings.ToLower(strings.TrimSpace(m.Name))]; ok {
			kept = append(kept, m)
		}
	}
	pg.Models = kept
}

// pruneToGroupAllowlist 把 pg.Models 收敛到分组白名单勾选的模型。
//
// 白名单条目支持通配（claude-*、gpt-*），用与服务端准入相同的匹配规则判定，
// 保证「广场看到的 = 实际能调的」。
func pruneToGroupAllowlist(pg *PlazaGroup, g *Group) {
	if pg == nil || g == nil || !g.ModelAllowlist.Enabled {
		return
	}
	if len(g.ModelAllowlist.Models) == 0 {
		// 开启但为空是脏数据（管理端已拒绝），此时不放行任何模型，
		// 与准入侧「看到什么 = 能调什么」保持一致。
		pg.Models = nil
		return
	}
	kept := pg.Models[:0]
	for _, m := range pg.Models {
		if g.ModelAllowlist.Allows(m.Name) {
			kept = append(kept, m)
		}
	}
	pg.Models = kept
}

// appendAllowlistedModels 把白名单勾选、但当前模型集里还没有的模型补进来。
//
// 白名单是售卖清单：勾了就代表对外提供，即使渠道枚举没列出、价卡也没写价，
// 也要出现在广场上（价格列可以为空，由官方参考价兜底展示）。这样 GLM、Kimi
// 这类「勾了但还没配价卡」的分组不会整个消失。
func appendAllowlistedModels(pg *PlazaGroup, g *Group) {
	if pg == nil || g == nil || !g.ModelAllowlist.Enabled {
		return
	}
	// 通配条目无法展开成具体模型名：它的实例只能来自渠道枚举与价卡，
	// 这两处已经处理过，这里只补精确条目。
	seen := make(map[string]struct{}, len(pg.Models))
	for i := range pg.Models {
		seen[strings.ToLower(strings.TrimSpace(pg.Models[i].Name))] = struct{}{}
	}
	for _, entry := range g.ModelAllowlist.Models {
		entry = strings.TrimSpace(entry)
		if entry == "" || strings.Contains(entry, "*") {
			continue
		}
		key := strings.ToLower(entry)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		pg.Models = append(pg.Models, PlazaModel{
			Name:     entry,
			Platform: plazaModelPlatformForKey(pg.Platform, g, entry),
		})
	}
}

// plazaModelPlatformForKey 决定白名单补入的模型挂在哪个平台。
//
// 价卡里对该模型声明了平台就沿用它（composite 分组的价卡记录目标平台），
// 否则普通分组退回分组平台、composite 分组保持 composite。
func plazaModelPlatformForKey(groupPlatform string, g *Group, name string) string {
	if g != nil {
		for i := range g.ModelPricing {
			card := &g.ModelPricing[i]
			for _, m := range card.Models {
				if strings.EqualFold(strings.TrimSpace(m), name) {
					if p := strings.TrimSpace(card.Platform); p != "" {
						return p
					}
				}
			}
		}
	}
	return groupPlatform
}

// appendSelfDeclaredModels 用分组自身配置确定该分组「拥有」的模型清单。
//
// 口径（重要）：广场展示的是「这个分组对外提供哪些模型」，不是「这个分组
// 允许请求哪些模型」。二者语义不同：
//   - model_pricing 的 models 是本分组真正对外售卖的模型清单 —— 唯一依据；
//   - model_allowlist 只是请求许可（gate），历史上被塞进大量跨分组的
//     「全家桶」条目（例如 Image / 视频分组的白名单里混着一百多个 gpt/
//     claude/grok 文本模型，国产之光的白名单里混着 grok-4.5/4.6/4.7），
//     若把白名单也当作模型清单，广场就会把别的分组的模型显示到这个分组下。
//     因此白名单不再参与广场模型枚举。
//
// 一个分组只有价卡、没有渠道时（视频 / Image 这类 composite 分组）同样
// 由价卡给出模型清单，所以这里不再依赖渠道是否绑定。
//
// 对于还没有价卡、但开启了白名单的分组，白名单是它唯一的模型声明，此时
// 退化为用白名单（这是历史行为，用于尚未定价的分组仍能在广场出现）。
func appendSelfDeclaredModels(ctx context.Context, pg *PlazaGroup, g *Group) {
	if pg == nil || g == nil {
		return
	}
	type selfKey struct {
		platform string
		name     string
	}
	seen := make(map[selfKey]struct{}, len(pg.Models))
	for i := range pg.Models {
		seen[selfKey{platform: pg.Models[i].Platform, name: strings.ToLower(pg.Models[i].Name)}] = struct{}{}
	}

	add := func(platform, name string) {
		platform = strings.TrimSpace(platform)
		name = strings.TrimSpace(name)
		if platform == "" || name == "" {
			return
		}
		// 与渠道枚举的过滤口径保持一致：composite 只接受具体可请求的平台，
		// 普通分组只接受与自身平台相同的模型。
		//
		// composite 价卡的 platform 常常就写成 "composite"（视频分组即如此，
		// 它的价卡不记录目标平台，目标平台在 composite_model_routes 里）。
		// 这种情况不能当作"平台不明"丢弃，否则视频分组的价一个都显示不出来；
		// 保留 composite 原值，让定价解析与计费按 composite 语义处理。
		if pg.Platform == PlatformComposite {
			if platform != PlatformComposite && !isConcreteRequestPlatform(platform) {
				return
			}
		} else if platform != pg.Platform {
			return
		}
		key := selfKey{platform: platform, name: strings.ToLower(name)}
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		pg.Models = append(pg.Models, PlazaModel{Name: name, Platform: platform})
	}

	// platformFor 决定模型归到哪个平台：
	//   * composite 分组：就用价卡自己声明的平台（它的价卡 platform 字段就是
	//     该模型实际请求的平台）；
	//   * 普通分组：价卡没写平台时退回分组平台；写了别的平台则原样返回，
	//     随后被 add 的平台过滤挡掉——否则会把其它平台的价挂到本分组上。
	platformFor := func(cardPlatform string) string {
		if cardPlatform == "" {
			return pg.Platform
		}
		return cardPlatform
	}

	// 1) 分组价卡：本分组对外提供的模型清单（唯一权威来源）。
	hasCards := false
	for i := range g.ModelPricing {
		card := &g.ModelPricing[i]
		for _, name := range card.Models {
			hasCards = true
			add(platformFor(card.Platform), name)
		}
	}

	// 2) 白名单：仅在该分组还没有任何价卡时作为退化的模型声明。
	//    有价卡的分组一律不信白名单——它是请求许可，不是售卖清单。
	if !hasCards && g.ModelAllowlist.Enabled {
		for _, name := range g.ModelAllowlist.Models {
			if strings.Contains(name, "*") {
				continue // 通配条目无法展开成具体模型名，交给价卡覆盖
			}
			add(platformFor(""), name)
		}
	}
}

// fillDisplayPricing 把模型的展示定价换成实收口径：
// token 模型取计费阶梯表（单价与档位均由真实计费函数得出），
// 图片/按次模型（或阶梯表不可用时）沿用渠道定价与分组图片档位价。
func (s *ModelPlazaService) fillDisplayPricing(ctx context.Context, m *PlazaModel, g *Group) {
	var groupCard bool
	if groupPricing := matchGroupModelPricing(g, m.Name); groupPricing != nil {
		groupCard = true
		m.Pricing = groupPricing
		// 分组模型级固定价就是实收价，不能再被分组图片兜底档位覆盖。
		// 否则模型广场会显示 image_price_1k/2k/4k，而实际按 model_pricing 扣费。
		if groupPricing.MediaPricing != nil || groupPricing.BillingMode == BillingModeImage || groupPricing.BillingMode == BillingModePerRequest {
			m.TimePricing = resolvedTimePricingSchedule(&ResolvedPricing{Source: PricingSourceGroup, channelPricing: groupPricing})
			return
		}
	}
	if m.Pricing != nil && m.Pricing.MediaPricing != nil {
		m.TimePricing = resolvedTimePricingSchedule(&ResolvedPricing{Source: PricingSourceChannel, channelPricing: m.Pricing})
		return
	}
	if !groupCard && (m.Pricing == nil || m.Pricing.CatalogUnitPrice != nil) {
		if unit := s.billingService.exactCatalogUnit(firstNonEmpty(m.catalogModel, m.Name)); unit != nil {
			m.Pricing = unit.plazaUnitPricing()
			return
		}
	}
	if s.billingService != nil && s.resolver != nil {
		sched, err := s.billingService.ResolveContextPricingSchedule(ctx, s.resolver, ContextPricingScheduleInput{
			Model:    m.Name,
			Group:    g,
			Platform: m.Platform,
		})
		if err == nil && sched != nil && len(sched.Tiers) > 0 {
			m.Pricing = plazaPricingFromSchedule(m.Pricing, sched)
			m.CacheWrite30m = plazaCacheWrite30mFromSchedule(sched)
			if len(sched.Tiers) > 1 {
				m.LongContextBasis = sched.Basis
			}
			m.PriceWindows = sched.PriceWindows
			m.TimePricing = sched.TimePricing
			return
		}
	}
	m.Pricing = plazaImageDisplayPricing(m.Pricing, g)
}

// plazaPricingFromSchedule 把阶梯表压成展示用的 ChannelModelPricing：
// 平价取首档单价，多档时 Intervals 逐档给出绝对单价；图片/按次字段沿用原始定价。
func plazaPricingFromSchedule(raw *ChannelModelPricing, sched *ContextPricingSchedule) *ChannelModelPricing {
	out := &ChannelModelPricing{BillingMode: BillingModeToken}
	if raw != nil {
		out.ImageInputPrice = raw.ImageInputPrice
		out.ImageOutputPrice = raw.ImageOutputPrice
		out.PerRequestPrice = raw.PerRequestPrice
		out.MediaPricing = raw.MediaPricing.Clone()
		out.ReasoningEffortMultipliers = reasoningEffortMultipliersFromPricing(raw)
	}
	first := sched.Tiers[0]
	out.InputPrice = first.Input
	out.OutputPrice = first.Output
	out.CacheWritePrice = first.CacheWrite
	out.CacheWrite1hPrice = first.CacheWrite1h
	out.CacheWrite12hPrice = first.CacheWrite12h
	out.CacheReadPrice = first.CacheRead
	if len(sched.Tiers) > 1 {
		out.Intervals = plazaIntervalsFromTiers(sched.Tiers)
	}
	return out
}

// plazaCacheWrite30mFromSchedule 把阶梯表里的 30m 缓存写价投影成广场只读结构。
// 逐档来自真实计费探针（含显式 0）；整表都没有 30m 价时返回 nil，让 HTTP 层
// 省略该字段——缺项保持缺项，不用全局参考价补。
func plazaCacheWrite30mFromSchedule(sched *ContextPricingSchedule) *PlazaCacheWrite30m {
	if sched == nil || len(sched.Tiers) == 0 {
		return nil
	}
	out := &PlazaCacheWrite30m{Base: sched.Tiers[0].CacheWrite30m}
	present := out.Base != nil
	if len(sched.Tiers) > 1 {
		out.Intervals = make([]*float64, len(sched.Tiers))
		for i := range sched.Tiers {
			out.Intervals[i] = sched.Tiers[i].CacheWrite30m
			if out.Intervals[i] != nil {
				present = true
			}
		}
	}
	if !present {
		return nil
	}
	return out
}

func plazaIntervalsFromTiers(tiers []ContextPricingTier) []PricingInterval {
	intervals := make([]PricingInterval, 0, len(tiers))
	for i, t := range tiers {
		intervals = append(intervals, PricingInterval{
			MinTokens:          t.MinTokens,
			MaxTokens:          t.MaxTokens,
			TierLabel:          t.Label,
			InputPrice:         t.Input,
			OutputPrice:        t.Output,
			CacheWritePrice:    t.CacheWrite,
			CacheWrite1hPrice:  t.CacheWrite1h,
			CacheWrite12hPrice: t.CacheWrite12h,
			CacheReadPrice:     t.CacheRead,
			SortOrder:          i,
		})
	}
	return intervals
}

// plazaImageDisplayPricing 为图片计费模型合成展示定价，使档位价与实收口径一致：
// 每档（1K/2K/4K）单价 = 分组图片价 > 渠道同档位价 > 渠道默认按次价，无价的档不展示。
// 分组未配任何图片价、或定价非图片模式时原样返回。返回克隆，不修改入参
// （渠道定价指针指向缓存共享数据）。
func plazaImageDisplayPricing(p *ChannelModelPricing, g *Group) *ChannelModelPricing {
	if p == nil || g == nil || p.MediaPricing != nil || p.BillingMode != BillingModeImage {
		return p
	}
	if g.ImagePrice1K == nil && g.ImagePrice2K == nil && g.ImagePrice4K == nil {
		return p
	}
	channelTierPrice := func(label string) *float64 {
		for i := range p.Intervals {
			if p.Intervals[i].TierLabel == label && p.Intervals[i].PerRequestPrice != nil {
				return p.Intervals[i].PerRequestPrice
			}
		}
		return p.PerRequestPrice
	}
	tiers := []struct {
		label      string
		groupPrice *float64
	}{
		{"1K", g.ImagePrice1K},
		{"2K", g.ImagePrice2K},
		{"4K", g.ImagePrice4K},
	}
	clone := *p
	clone.Intervals = make([]PricingInterval, 0, len(tiers))
	for i, t := range tiers {
		price := t.groupPrice
		if price == nil {
			price = channelTierPrice(t.label)
		}
		if price == nil {
			continue
		}
		v := *price
		clone.Intervals = append(clone.Intervals, PricingInterval{
			TierLabel:       t.label,
			PerRequestPrice: &v,
			SortOrder:       i,
		})
	}
	return &clone
}

// lookupOfficialPricing 查询模型的官方参考价（与计费同源：LiteLLM → 内置兜底 → 模型策略），
// 带 memo 避免同名模型重复解析。官方阶梯按无分组、无渠道的口径查阶梯表。
// billingService 为 nil（测试场景）或查不到时返回 nil。
func (s *ModelPlazaService) lookupOfficialPricing(ctx context.Context, modelName string, memo map[string]*PlazaOfficialPricing) *PlazaOfficialPricing {
	if s.billingService == nil {
		return nil
	}
	if cached, ok := memo[modelName]; ok {
		return cached
	}
	if unit := s.billingService.exactCatalogUnit(modelName); unit != nil {
		ref := &PlazaOfficialPricing{BillingMode: unit.Mode, UnitPrice: mediaCopyPtr(unit.catalogUnitPrice)}
		memo[modelName] = ref
		return ref
	}
	var result *PlazaOfficialPricing
	if mp, err := s.billingService.GetModelPricing(modelName); err == nil && mp != nil {
		result = &PlazaOfficialPricing{
			InputPrice:      nonZeroPtr(mp.InputPricePerToken),
			OutputPrice:     nonZeroPtr(mp.OutputPricePerToken),
			CacheWritePrice: nonZeroPtr(mp.CacheCreationPricePerToken),
			CacheReadPrice:  nonZeroPtr(mp.CacheReadPricePerToken),
		}
		// 计费只在支持 5m/1h 分档时使用 1h 价，其余情况 1h 价对用户无意义。
		if mp.SupportsCacheBreakdown {
			result.CacheWrite1hPrice = nonZeroPtr(mp.CacheCreation1hPrice)
		}
		result.CacheWrite30mPrice = mp.CacheCreation30mPricePerToken
		result.CacheWrite12hPrice = mp.CacheCreation12hPricePerToken
		if s.resolver != nil {
			sched, schedErr := s.billingService.ResolveContextPricingSchedule(ctx, s.resolver, ContextPricingScheduleInput{Model: modelName})
			if schedErr == nil && sched != nil && len(sched.Tiers) > 0 && mp.tariff != nil {
				base := sched.Tiers[0]
				result.InputPrice, result.OutputPrice = base.Input, base.Output
				result.CacheReadPrice, result.CacheWritePrice, result.CacheWrite1hPrice = base.CacheRead, base.CacheWrite, base.CacheWrite1h
				result.PriceWindows = sched.PriceWindows
			}
			if schedErr == nil && sched != nil && len(sched.Tiers) > 1 {
				for i, interval := range plazaIntervalsFromTiers(sched.Tiers) {
					result.Intervals = append(result.Intervals, PlazaOfficialPricingInterval{interval, sched.Tiers[i].CacheWrite30m})
				}
			}
		}
		if result.InputPrice == nil && result.OutputPrice == nil && result.CacheWritePrice == nil &&
			result.CacheWrite1hPrice == nil && result.CacheWrite30mPrice == nil && result.CacheWrite12hPrice == nil && result.CacheReadPrice == nil && len(result.Intervals) == 0 {
			result = nil
		}
	}
	memo[modelName] = result
	return result
}
