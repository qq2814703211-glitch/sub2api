//go:build unit

package service

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// accountMappingGroupRepo 是账号映射模型来源测试专用的 GroupRepository 替身：
// 在 ListAvailable 用的 stub 上叠加可选能力 ListAccountMappingModelsByGroup，
// 并记录调用次数。
type accountMappingGroupRepo struct {
	stubGroupRepoForAvailable
	mappingModels []string
	mappingErr    error
	mappingCalls  int
}

func (r *accountMappingGroupRepo) ListAccountMappingModelsByGroup(ctx context.Context, groupID int64) ([]string, error) {
	r.mappingCalls++
	if r.mappingErr != nil {
		return nil, r.mappingErr
	}
	return r.mappingModels, nil
}

// legacyGroupRepo 是「旧 mock 类型」：只实现 GroupRepository，不实现
// ListAccountMappingModelsByGroup。它存在的作用是证明可选能力接口不会波及
// 既有测试替身——本文件能编译通过本身就是断言。
type legacyGroupRepo struct {
	stubGroupRepoForAvailable
}

func newAccountMappingPlazaService(repo GroupRepository) *ModelPlazaService {
	return NewModelPlazaService(
		&mockChannelRepository{listAllFn: func(ctx context.Context) ([]Channel, error) { return nil, nil }},
		repo, nil, nil, nil,
	)
}

// 账号映射是常规来源：所有来源都为空时分组仍进入广场，模型取自映射键名，
// 平台归到分组自身平台（前端 chip 按这个字段聚合）。
func TestListPlazaGroupsAccountMappingFallback(t *testing.T) {
	repo := &accountMappingGroupRepo{
		stubGroupRepoForAvailable: stubGroupRepoForAvailable{activeGroups: []Group{{
			ID: 145, Name: "Qwen官转", Platform: "qwen", RateMultiplier: 1,
			ModelPlazaEnabled: true,
		}}},
		mappingModels: []string{"qwen3.8-flash", "qwen4-max"},
	}
	out, err := newAccountMappingPlazaService(repo).ListGroups(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, repo.mappingCalls, "分组可用模型口径下账号映射是无条件来源")

	require.Len(t, out, 1)
	require.Equal(t, int64(145), out[0].ID)
	require.Len(t, out[0].Models, 2)
	require.Equal(t, "qwen3.8-flash", out[0].Models[0].Name)
	require.Equal(t, "qwen4-max", out[0].Models[1].Name)
	for _, m := range out[0].Models {
		require.Equal(t, "qwen", m.Platform, "推导模型必须用分组自身平台")
	}
}

// 同一分组：映射里有重复与空白条目时去重、去空，且保持稳定排序。
func TestListPlazaGroupsAccountMappingDedupesAndTrims(t *testing.T) {
	repo := &accountMappingGroupRepo{
		stubGroupRepoForAvailable: stubGroupRepoForAvailable{activeGroups: []Group{{
			ID: 145, Name: "Qwen官转", Platform: "qwen", RateMultiplier: 1,
			ModelPlazaEnabled: true,
		}}},
		mappingModels: []string{" qwen4-max ", "qwen4-max", "", "   ", "qwen3.8-flash"},
	}
	out, err := newAccountMappingPlazaService(repo).ListGroups(context.Background())
	require.NoError(t, err)
	require.Len(t, out, 1)
	names := make([]string, 0, len(out[0].Models))
	for _, m := range out[0].Models {
		names = append(names, m.Name)
	}
	require.Equal(t, []string{"qwen3.8-flash", "qwen4-max"}, names)
}

// 平台过滤（卡面测试要求 4）：普通分组只展示与自身平台相同的模型。
// openai 分组：映射里的 claude-*（DetectModelPlatform 识别为 anthropic）必须跳过；
// 未识别的私有别名（qwen3.8-* / extra-openai）保留并挂分组平台。
func TestListPlazaGroupsAccountMappingSkipsDetectedForeignPlatform(t *testing.T) {
	repo := &accountMappingGroupRepo{
		stubGroupRepoForAvailable: stubGroupRepoForAvailable{activeGroups: []Group{{
			ID: 7, Name: "GPT", Platform: PlatformOpenAI, RateMultiplier: 1,
			ModelPlazaEnabled: true,
		}}},
		mappingModels: []string{
			"gpt-6",
			"claude-opus-5-5", // 识别为 anthropic → 必须跳过
			"claude-sonnet-4-5",
			"gemini-3-pro",  // 识别为 gemini → 必须跳过
			"qwen3.8-flash", // 未识别 → 保留
			"extra-openai",  // 未识别 → 保留
		},
	}
	out, err := newAccountMappingPlazaService(repo).ListGroups(context.Background())
	require.NoError(t, err)
	require.Len(t, out, 1)

	require.Equal(t, []string{"7/extra-openai@openai", "7/gpt-6@openai", "7/qwen3.8-flash@openai"},
		plazaModelSet(out), "异平台（已识别）模型不得以 openai 标签展示；未识别名保留")
	require.Len(t, out[0].Models, 3)
	for _, m := range out[0].Models {
		require.Equal(t, PlatformOpenAI, m.Platform)
	}
}

// 平台过滤：composite 分组不按名字过滤，全部保留 composite 平台标记
// （目标平台由 composite 路由决定，展示侧不改 platform chip）。
func TestListPlazaGroupsAccountMappingCompositeKeepsAllPlatforms(t *testing.T) {
	repo := &accountMappingGroupRepo{
		stubGroupRepoForAvailable: stubGroupRepoForAvailable{activeGroups: []Group{{
			ID: 30, Name: "视频分组", Platform: PlatformComposite, RateMultiplier: 1,
			ModelPlazaEnabled: true,
		}}},
		mappingModels: []string{"gpt-6", "claude-opus-5-5", "gemini-3-pro", "qwen3.8-flash"},
	}
	out, err := newAccountMappingPlazaService(repo).ListGroups(context.Background())
	require.NoError(t, err)
	require.Len(t, out, 1)
	require.Len(t, out[0].Models, 4, "composite 分组不过滤映射模型")
	for _, m := range out[0].Models {
		require.Equal(t, PlatformComposite, m.Platform, "composite 分组的 mapping 模型沿用 composite 标记")
	}
}

// 阴性对照：账号映射为空，且价卡/白名单/渠道全空 →
// 没有任何可用模型来源，分组必须隐藏（不能凭空造模型）。
func TestListPlazaGroupsAccountMappingEmptyKeepsGroupHidden(t *testing.T) {
	repo := &accountMappingGroupRepo{
		stubGroupRepoForAvailable: stubGroupRepoForAvailable{activeGroups: []Group{{
			ID: 145, Name: "Qwen官转", Platform: "qwen", RateMultiplier: 1,
			ModelPlazaEnabled: true,
		}}},
		mappingModels: nil,
	}
	out, err := newAccountMappingPlazaService(repo).ListGroups(context.Background())
	require.NoError(t, err)
	require.Empty(t, out, "账号映射为空时分组不得进入广场")
	require.Equal(t, 1, repo.mappingCalls)
}

// 对照：账号映射查询报错 → 静默降级，接口仍返回 200 语义（无 error），
// 分组按原逻辑跳过，不把展示层故障升级成 5xx。
func TestListPlazaGroupsAccountMappingErrorIsSilent(t *testing.T) {
	repo := &accountMappingGroupRepo{
		stubGroupRepoForAvailable: stubGroupRepoForAvailable{activeGroups: []Group{{
			ID: 145, Name: "Qwen官转", Platform: "qwen", RateMultiplier: 1,
			ModelPlazaEnabled: true,
		}}},
		mappingErr: context.DeadlineExceeded,
	}
	out, err := newAccountMappingPlazaService(repo).ListGroups(context.Background())
	require.NoError(t, err)
	require.Empty(t, out)
}

// 有价卡 + 账号映射：价卡 8 个、账号映射 10 个、含 2 个重叠 →
// 展示并集 16 个（不是 18），且价卡模型的价格仍来自价卡。
func TestListPlazaGroupsAccountMappingUnionsWithGroupCards(t *testing.T) {
	price := 0.5
	cards := []string{"card-1", "card-2", "card-3", "card-4", "card-5", "card-6", "card-7", "card-8"}
	// 映射 10 个，其中 card-1 / card-2 与价卡重叠。
	mapping := []string{"card-1", "card-2", "map-1", "map-2", "map-3", "map-4", "map-5", "map-6", "map-7", "map-8"}

	repo := &accountMappingGroupRepo{
		stubGroupRepoForAvailable: stubGroupRepoForAvailable{activeGroups: []Group{{
			ID: 7, Name: "GPT", Platform: PlatformOpenAI, RateMultiplier: 1,
			ModelPlazaEnabled: true,
			ModelPricing: []ChannelModelPricing{{
				Platform: PlatformOpenAI, Models: cards,
				BillingMode: BillingModePerRequest, PerRequestPrice: &price,
			}},
		}}},
		mappingModels: mapping,
	}
	out, err := newAccountMappingPlazaService(repo).ListGroups(context.Background())
	require.NoError(t, err)

	require.Len(t, out, 1)
	require.Len(t, out[0].Models, 16, "价卡 8 ∪ 映射 10 - 重叠 2 = 16")

	names := make([]string, 0, len(out[0].Models))
	for _, m := range out[0].Models {
		names = append(names, m.Name)
	}
	for _, want := range cards {
		require.Contains(t, names, want, "价卡模型必须展示")
	}
	for _, want := range []string{"map-1", "map-2", "map-3", "map-4", "map-5", "map-6", "map-7", "map-8"} {
		require.Contains(t, names, want, "账号映射模型必须展示")
	}
	// 重叠条目不得重复。
	require.Equal(t, len(names), len(uniqueStrings(names)), "模型集不得有重复名")

	// 价卡模型价格来自价卡；映射独有模型没有价卡，价格为空。
	byName := plazaModelsByName(out[0].Models)
	for _, card := range cards {
		require.NotNil(t, byName[card].Pricing, "价卡模型必须有价格")
		require.Equal(t, testPtrFloat64(0.5), byName[card].Pricing.PerRequestPrice)
	}
	for _, mapped := range []string{"map-1", "map-8"} {
		require.Nil(t, byName[mapped].Pricing, "无价卡的映射模型价格应为空")
	}
}

// 生产分组 85「特惠GPT（不降智）」形态：价卡 0、白名单关闭、渠道枚举空、
// 绑定账号映射 12 个 → 展示 12 个，分组不消失。
func TestListPlazaGroupsAccountMappingRescuesUnpricedGroup(t *testing.T) {
	mapping := []string{
		"gpt-6.3-astra", "gpt-6.3", "gpt-6", "gpt-5.4", "gpt-5.3-codex",
		"gpt-5.2", "gpt-5.1", "gpt-5", "gpt-5-mini", "o4", "o3", "gpt-4.1",
	}
	repo := &accountMappingGroupRepo{
		stubGroupRepoForAvailable: stubGroupRepoForAvailable{activeGroups: []Group{{
			ID: 85, Name: "特惠GPT（不降智）", Platform: PlatformOpenAI, RateMultiplier: 1,
			ModelPlazaEnabled: true,
			// 生产实测：白名单 enabled=false（16:37 关闭），残留条目不属于来源。
			ModelAllowlist: GroupModelAllowlist{Enabled: false, Models: []string{"claude-sonnet-4-5"}},
		}}},
		mappingModels: mapping,
	}
	out, err := newAccountMappingPlazaService(repo).ListGroups(context.Background())
	require.NoError(t, err)

	require.Len(t, out, 1, "价卡为空的 85 分组不得从广场消失")
	require.Equal(t, int64(85), out[0].ID)
	require.Len(t, out[0].Models, 12, "展示集合等于账号映射条目数")
	for _, m := range out[0].Models {
		require.Equal(t, PlatformOpenAI, m.Platform)
	}
}

// 白名单开启（生产分组 7 改前形态）：白名单 7 个、价卡 8 个、映射 15 个 →
// 白名单优先，最终正好 7 个且全部属于白名单。
func TestListPlazaGroupsAllowlistWinsOverAllOtherSources(t *testing.T) {
	price := 0.3
	cards := []string{"gpt-6", "gpt-6-mini", "gpt-5.4", "gpt-5.3", "gpt-5.2", "gpt-5.1", "gpt-5", "o4"}
	allow := []string{"gpt-6", "gpt-5.4", "gpt-5.3", "gpt-5.2", "gpt-5.1", "gpt-5", "o4"}
	mapping := append([]string{}, cards...)
	mapping = append(mapping,
		"gpt-6.3-astra", "gpt-6.3", "o3", "gpt-4.1", "gpt-4o", "gpt-5-mini", "gpt-5-codex")

	repo := &accountMappingGroupRepo{
		stubGroupRepoForAvailable: stubGroupRepoForAvailable{activeGroups: []Group{{
			ID: 7, Name: "GPT", Platform: PlatformOpenAI, RateMultiplier: 1,
			ModelPlazaEnabled: true,
			ModelPricing: []ChannelModelPricing{{
				Platform: PlatformOpenAI, Models: cards,
				BillingMode: BillingModeToken,
				InputPrice:  testPtrFloat64(1e-6),
				OutputPrice: testPtrFloat64(2e-6),
			}},
			ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: allow},
		}}},
		mappingModels: mapping,
	}
	_ = price
	out, err := newAccountMappingPlazaService(repo).ListGroups(context.Background())
	require.NoError(t, err)

	require.Len(t, out, 1)
	names := make([]string, 0, len(out[0].Models))
	for _, m := range out[0].Models {
		names = append(names, m.Name)
	}
	require.ElementsMatch(t, allow, names, "白名单开启时最终集合必须等于白名单条目")
	require.NotContains(t, names, "gpt-6-mini", "价卡里但白名单外的模型必须被裁掉")
	require.NotContains(t, names, "gpt-6.3-astra", "映射里但白名单外的模型必须被裁掉")
	require.NotContains(t, names, "gpt-4o", "映射里但白名单外的模型必须被裁掉")
}

// 对照：groupRepo 不实现可选能力（旧 mock 类型）→ 编译通过、行为与现状一致。
func TestListPlazaGroupsAccountMappingNotImplemented(t *testing.T) {
	repo := &legacyGroupRepo{stubGroupRepoForAvailable: stubGroupRepoForAvailable{activeGroups: []Group{
		{ID: 145, Name: "Qwen官转", Platform: "qwen", RateMultiplier: 1, ModelPlazaEnabled: true},
		{ID: 134, Name: "GLM 官转", Platform: "zhipu", RateMultiplier: 1, ModelPlazaEnabled: true},
	}}}
	out, err := newAccountMappingPlazaService(repo).ListGroups(context.Background())
	require.NoError(t, err)
	require.Empty(t, out, "没有可选能力的仓储只有三层来源，全空时分组隐藏")
}

// 白名单开启 + 价卡 + 映射：白名单条目本身不在价卡/映射里也必须展示
// （appendAllowlistedModels 的补充语义），不能被误判成泄漏。
func TestListPlazaGroupsAllowlistEntryNotInCardsOrMapping(t *testing.T) {
	price := 0.2
	repo := &accountMappingGroupRepo{
		stubGroupRepoForAvailable: stubGroupRepoForAvailable{activeGroups: []Group{{
			ID: 134, Name: "GLM 官转", Platform: "zhipu", RateMultiplier: 1,
			ModelPlazaEnabled: true,
			ModelPricing: []ChannelModelPricing{{
				Platform: "zhipu", Models: []string{"glm-4.6"},
				BillingMode: BillingModePerRequest, PerRequestPrice: &price,
			}},
			ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: []string{"glm-4.6", "glm-5-only-allowlisted"}},
		}}},
		mappingModels: []string{"glm-5-leak"},
	}
	out, err := newAccountMappingPlazaService(repo).ListGroups(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, repo.mappingCalls, "账号映射是无条件来源")

	require.Len(t, out, 1)
	require.Len(t, out[0].Models, 2)
	names := make([]string, 0, len(out[0].Models))
	for _, m := range out[0].Models {
		names = append(names, m.Name)
	}
	require.ElementsMatch(t, []string{"glm-4.6", "glm-5-only-allowlisted"}, names,
		"白名单条目即使价卡/映射都没有也必须展示")
	require.NotContains(t, names, "glm-5-leak", "白名单外的映射模型必须被裁掉")
}

// 编译期断言放在 repository 包（见 group_account_mapping_repo_test.go）：
// 那里才能对真实 *groupRepository 断言可选能力接口，方法被删/改名时直接编译失败。

// 渠道枚举 + 账号映射：渠道给出本平台模型，映射再补上渠道没有的模型 →
// 两者并集展示（不再因为「渠道已给出模型」而跳过映射）。
func TestListPlazaGroupsAccountMappingUnionsWithChannels(t *testing.T) {
	repo := &accountMappingGroupRepo{
		stubGroupRepoForAvailable: stubGroupRepoForAvailable{activeGroups: []Group{
			{ID: 5, Name: "国产之光", Platform: PlatformOpenAI, RateMultiplier: 1},
			{ID: 14, Name: "Claude 官转", Platform: PlatformAnthropic, RateMultiplier: 1},
		}},
		mappingModels: []string{"extra-openai"},
	}
	channels := []Channel{
		plazaPricedChannel(1, "chA", []int64{5}, "openai", "gpt-5"),
		plazaPricedChannel(2, "chB", []int64{14}, "anthropic", "claude-sonnet"),
	}
	svc := NewModelPlazaService(
		&mockChannelRepository{listAllFn: func(ctx context.Context) ([]Channel, error) { return channels, nil }},
		repo, nil, nil, nil,
	)
	out, err := svc.ListGroups(context.Background())
	require.NoError(t, err)
	require.Equal(t, 2, repo.mappingCalls, "每个分组都要并入账号映射")

	require.Len(t, out, 2)
	byName := map[string][]string{}
	for _, g := range out {
		names := make([]string, 0, len(g.Models))
		for _, m := range g.Models {
			names = append(names, m.Name)
		}
		byName[g.Name] = names
	}
	require.ElementsMatch(t, []string{"gpt-5", "extra-openai"}, byName["国产之光"])
	// 分组 14 是 anthropic，映射模型按分组平台标记后同样并入。
	require.ElementsMatch(t, []string{"claude-sonnet", "extra-openai"}, byName["Claude 官转"])
}

// ---- 来源并集矩阵 ----
//
// 展示口径：白名单关闭时，价卡/渠道/账号映射三种来源无条件并入，不做裁剪。
// 下面用「旧仓储替身（不实现可选能力）」的输出作为仅三层来源的基准，
// 断言接入账号映射后集合只增不减，且新增的正好是映射独有条目。

// plazaLegacyVsMapping 用同一组输入分别跑旧替身与支持账号映射的替身，
// 返回两次广场输出与映射调用次数。channelsFn 每次返回一份新构造的渠道，
// 避免第一次运行对渠道做的规范化影响第二次运行。
func plazaLegacyVsMapping(t *testing.T, channelsFn func() []Channel, groups []Group, mappingModels []string) (legacy, current []PlazaGroup, mappingCalls int) {
	t.Helper()
	newChannelRepo := func() ChannelRepository {
		return &mockChannelRepository{listAllFn: func(ctx context.Context) ([]Channel, error) {
			if channelsFn == nil {
				return nil, nil
			}
			return channelsFn(), nil
		}}
	}
	legacy, err := NewModelPlazaService(
		newChannelRepo(),
		&legacyGroupRepo{stubGroupRepoForAvailable{activeGroups: append([]Group(nil), groups...)}},
		nil, nil, nil,
	).ListGroups(context.Background())
	require.NoError(t, err)

	repo := &accountMappingGroupRepo{
		stubGroupRepoForAvailable: stubGroupRepoForAvailable{activeGroups: append([]Group(nil), groups...)},
		mappingModels:             mappingModels,
	}
	current, err = NewModelPlazaService(newChannelRepo(), repo, nil, nil, nil).ListGroups(context.Background())
	require.NoError(t, err)
	return legacy, current, repo.mappingCalls
}

// plazaModelSet 把广场输出压平成 "groupId/name@platform" 序列，用于集合比对。
func plazaModelSet(groups []PlazaGroup) []string {
	out := make([]string, 0, len(groups))
	for _, g := range groups {
		for _, m := range g.Models {
			out = append(out, fmt.Sprintf("%d/%s@%s", g.ID, m.Name, m.Platform))
		}
	}
	return out
}

func uniqueStrings(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

// 正控：与生产 145 Qwen官转 同构（价卡空、白名单 Enabled=false 但残留条目、
// 零渠道绑定）→ 回退到账号映射，5 个模型全出、平台取分组平台。
func TestListPlazaGroupsAccountMappingFallbackOnTrulyEmptyGroup(t *testing.T) {
	groups := []Group{{
		ID: 145, Name: "Qwen官转", Platform: "qwen", RateMultiplier: 1,
		ModelPlazaEnabled: true,
		ModelAllowlist: GroupModelAllowlist{
			Enabled: false, // 禁用状态：残留条目不算「已配置」
			Models:  []string{"claude-sonnet-4-5", "claude-opus-4-1"},
		},
	}}
	mapping := []string{"qwen3.8-2.4t-a95b", "qwen3.8-27b", "qwen3.8-flash", "qwen3.8-max", "qwen4-max"}

	legacy, current, calls := plazaLegacyVsMapping(t, nil, groups, mapping)

	require.Empty(t, legacy, "改动前该分组是隐藏的（生产 145 的症状）")
	require.Equal(t, 1, calls)
	require.Len(t, current, 1)
	require.Equal(t, int64(145), current[0].ID)
	require.Len(t, current[0].Models, 5)
	names := make([]string, 0, 5)
	for _, m := range current[0].Models {
		require.Equal(t, "qwen", m.Platform, "推导模型的平台取自分组自身平台")
		names = append(names, m.Name)
	}
	require.Equal(t, []string{"qwen3.8-2.4t-a95b", "qwen3.8-27b", "qwen3.8-flash", "qwen3.8-max", "qwen4-max"}, names)
}

// 白名单启用 + 通配，映射条目全在名单内 → 并集后收敛到白名单匹配集合。
func TestListPlazaGroupsAllowlistWildcardConvergesMapping(t *testing.T) {
	groups := []Group{{
		ID: 145, Name: "Qwen官转", Platform: "qwen", RateMultiplier: 1,
		ModelPlazaEnabled: true,
		ModelAllowlist:    GroupModelAllowlist{Enabled: true, Models: []string{"qwen3*"}},
	}}
	legacy, current, calls := plazaLegacyVsMapping(t, nil, groups, []string{"qwen3.8-flash", "qwen4-max"})
	_ = legacy

	require.Equal(t, 1, calls)
	require.Equal(t, []string{"145/qwen3.8-flash@qwen"}, plazaModelSet(current),
		"名单外的 qwen4-max 必须被裁掉，名单内的 qwen3.8-flash 保留")
}

// 白名单启用 + 精确条目命中渠道模型 → 映射里的名单外模型被裁掉。
func TestListPlazaGroupsAllowlistKeepsChannelModelOnly(t *testing.T) {
	groups := []Group{{
		ID: 145, Name: "Qwen官转", Platform: "qwen", RateMultiplier: 1,
		ModelPlazaEnabled: true,
		ModelAllowlist:    GroupModelAllowlist{Enabled: true, Models: []string{"qwen3.8-flash"}},
	}}
	channelsFn := func() []Channel {
		return []Channel{plazaPricedChannel(1, "ch-qwen", []int64{145}, "qwen", "qwen3.8-flash", "qwen4-max")}
	}
	legacy, current, calls := plazaLegacyVsMapping(t, channelsFn, groups, []string{"qwen4-max"})

	require.Equal(t, 1, calls)
	require.Equal(t, []string{"145/qwen3.8-flash@qwen"}, plazaModelSet(legacy))
	require.Equal(t, plazaModelSet(legacy), plazaModelSet(current), "白名单开启时映射不得混入")
}

// 价卡 + 独立展示关闭 + 无渠道：价卡不参与展示（保留 ModelPlazaEnabled 开关
// 语义），账号映射照旧并入 → 分组由映射撑起。
func TestListPlazaGroupsAccountMappingUnionsWithCardsWhenPlazaFlagOff(t *testing.T) {
	flashPrice := 0.4
	groups := []Group{{
		ID: 145, Name: "Qwen官转", Platform: "qwen", RateMultiplier: 1,
		ModelPlazaEnabled: false,
		ModelPricing: []ChannelModelPricing{{
			Platform: "qwen", Models: []string{"qwen3.8-flash"},
			BillingMode: BillingModePerRequest, PerRequestPrice: &flashPrice,
		}},
	}}
	legacy, current, calls := plazaLegacyVsMapping(t, nil, groups, []string{"qwen4-max", "qwen3.8-max"})

	require.Equal(t, 1, calls, "账号映射无条件并入")
	require.Empty(t, legacy,
		"独立展示关闭时价卡不参与展示，渠道与映射都空，改动前该分组隐藏")
	require.ElementsMatch(t,
		[]string{"145/qwen4-max@qwen", "145/qwen3.8-max@qwen"},
		plazaModelSet(current), "映射并入后分组可见（价卡在开关关闭时不参与展示）")
}

// 价卡被平台过滤到空（价卡声明 openai 模型，分组是 qwen）→ 映射并入后
// 分组进入广场（并集口径下不隐藏）。
func TestListPlazaGroupsAccountMappingRescuesCardsFilteredToEmpty(t *testing.T) {
	price := 0.4
	groups := []Group{{
		ID: 145, Name: "Qwen官转", Platform: "qwen", RateMultiplier: 1,
		ModelPlazaEnabled: true,
		ModelPricing: []ChannelModelPricing{{
			Platform: "openai", Models: []string{"gpt-5"},
			BillingMode: BillingModePerRequest, PerRequestPrice: &price,
		}},
	}}
	legacy, current, calls := plazaLegacyVsMapping(t, nil, groups, []string{"qwen4-max"})

	require.Equal(t, 1, calls)
	require.Empty(t, legacy, "价卡模型被平台过滤，改动前是隐藏的")
	require.Equal(t, []string{"145/qwen4-max@qwen"}, plazaModelSet(current),
		"并集口径下映射模型让分组重新可见")
}

// 渠道绑定但只枚举到别平台模型（被平台过滤）→ 映射并入后分组可见。
func TestListPlazaGroupsAccountMappingRescuesChannelBoundOtherPlatform(t *testing.T) {
	groups := []Group{{ID: 145, Name: "Qwen官转", Platform: "qwen", RateMultiplier: 1, ModelPlazaEnabled: true}}
	channelsFn := func() []Channel {
		return []Channel{plazaPricedChannel(1, "ch-openai", []int64{145}, "openai", "gpt-5")}
	}
	legacy, current, calls := plazaLegacyVsMapping(t, channelsFn, groups, []string{"qwen4-max"})

	require.Equal(t, 1, calls)
	require.Empty(t, legacy, "渠道只枚举到别平台模型，改动前是隐藏的")
	require.Equal(t, []string{"145/qwen4-max@qwen"}, plazaModelSet(current))
}

// 渠道给出本平台模型 + 映射给出额外模型 → 并集展示。
func TestListPlazaGroupsAccountMappingUnionsWithChannelModelsOnBoundGroup(t *testing.T) {
	groups := []Group{{ID: 145, Name: "Qwen官转", Platform: "qwen", RateMultiplier: 1, ModelPlazaEnabled: true}}
	channelsFn := func() []Channel {
		return []Channel{plazaPricedChannel(1, "ch-qwen", []int64{145}, "qwen", "qwen3.8-flash")}
	}
	legacy, current, calls := plazaLegacyVsMapping(t, channelsFn, groups, []string{"qwen4-max"})

	require.Equal(t, 1, calls)
	require.Equal(t, []string{"145/qwen3.8-flash@qwen"}, plazaModelSet(legacy))
	require.ElementsMatch(t,
		[]string{"145/qwen3.8-flash@qwen", "145/qwen4-max@qwen"},
		plazaModelSet(current), "渠道 ∪ 映射")
}

// 重叠去重：渠道、价卡、映射三方给出同名模型 → 只出现一次。
func TestListPlazaGroupsAccountMappingDedupesAcrossSources(t *testing.T) {
	price := 0.3
	groups := []Group{{
		ID: 7, Name: "GPT", Platform: PlatformOpenAI, RateMultiplier: 1,
		ModelPlazaEnabled: true,
		ModelPricing: []ChannelModelPricing{{
			Platform: PlatformOpenAI, Models: []string{"gpt-6"},
			BillingMode: BillingModeToken,
			InputPrice:  testPtrFloat64(1e-6),
			OutputPrice: testPtrFloat64(2e-6),
		}},
	}}
	_ = price
	channelsFn := func() []Channel {
		return []Channel{plazaPricedChannel(1, "ch", []int64{7}, PlatformOpenAI, "gpt-6")}
	}
	legacy, current, calls := plazaLegacyVsMapping(t, channelsFn, groups, []string{"gpt-6", "gpt-5"})

	require.Equal(t, 1, calls)
	require.Equal(t, []string{"7/gpt-6@openai"}, plazaModelSet(legacy))
	require.ElementsMatch(t, []string{"7/gpt-6@openai", "7/gpt-5@openai"}, plazaModelSet(current))
	require.Len(t, current[0].Models, 2, "三方重叠的 gpt-6 只能出现一次")
}
