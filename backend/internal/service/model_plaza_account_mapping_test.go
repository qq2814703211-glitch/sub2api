//go:build unit

package service

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// accountMappingGroupRepo 是第四层模型来源（账号 model_mapping 兜底）测试专用的
// GroupRepository 替身：在 ListAvailable 用的 stub 上叠加可选能力
// ListAccountMappingModelsByGroup，并记录调用次数。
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

// 三层来源全空 + 绑定账号声明了 model_mapping → 分组进入广场，模型取自映射键名，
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
	require.Equal(t, 1, repo.mappingCalls, "三层全空时应当询问账号映射")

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

// 对照：账号侧没有任何 model_mapping → 分组仍按原逻辑被跳过。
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

// 对照：分组有自己的价卡 → 不调用账号映射（计数断言），模型集以价卡为准。
func TestListPlazaGroupsAccountMappingSkippedWhenGroupHasCards(t *testing.T) {
	price := 0.5
	repo := &accountMappingGroupRepo{
		stubGroupRepoForAvailable: stubGroupRepoForAvailable{activeGroups: []Group{{
			ID: 145, Name: "Qwen官转", Platform: "qwen", RateMultiplier: 1,
			ModelPlazaEnabled: true,
			ModelPricing: []ChannelModelPricing{{
				Platform: "qwen", Models: []string{"qwen3.8-max"},
				BillingMode: BillingModePerRequest, PerRequestPrice: &price,
			}},
		}}},
		mappingModels: []string{"should-not-appear"},
	}
	out, err := newAccountMappingPlazaService(repo).ListGroups(context.Background())
	require.NoError(t, err)
	require.Equal(t, 0, repo.mappingCalls, "价卡已给出模型时不得访问账号映射")

	require.Len(t, out, 1)
	require.Len(t, out[0].Models, 1)
	require.Equal(t, "qwen3.8-max", out[0].Models[0].Name)
}

// 对照：groupRepo 不实现可选能力（旧 mock 类型）→ 编译通过、行为与现状一致。
func TestListPlazaGroupsAccountMappingNotImplemented(t *testing.T) {
	repo := &legacyGroupRepo{stubGroupRepoForAvailable: stubGroupRepoForAvailable{activeGroups: []Group{
		{ID: 145, Name: "Qwen官转", Platform: "qwen", RateMultiplier: 1, ModelPlazaEnabled: true},
		{ID: 134, Name: "GLM 官转", Platform: "zhipu", RateMultiplier: 1, ModelPlazaEnabled: true},
	}}}
	out, err := newAccountMappingPlazaService(repo).ListGroups(context.Background())
	require.NoError(t, err)
	require.Empty(t, out, "没有可选能力的仓储退回三层来源的既有行为")
}

// 已由价卡/白名单给出模型的分组，模型集不受账号映射影响：这里用白名单
// （enabled=true、无价卡）构造，映射里的额外模型不得混进来。
func TestListPlazaGroupsAccountMappingDoesNotLeakIntoAllowlistedGroup(t *testing.T) {
	groupPrice := 0.2
	repo := &accountMappingGroupRepo{
		stubGroupRepoForAvailable: stubGroupRepoForAvailable{activeGroups: []Group{{
			ID: 134, Name: "GLM 官转", Platform: "zhipu", RateMultiplier: 1,
			ModelPlazaEnabled: true,
			ModelPricing: []ChannelModelPricing{{
				Platform: "zhipu", Models: []string{"glm-4.6"},
				BillingMode: BillingModePerRequest, PerRequestPrice: &groupPrice,
			}},
			ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: []string{"glm-4.6"}},
		}}},
		mappingModels: []string{"glm-5-leak"},
	}
	out, err := newAccountMappingPlazaService(repo).ListGroups(context.Background())
	require.NoError(t, err)
	require.Equal(t, 0, repo.mappingCalls)
	require.Len(t, out, 1)
	require.Len(t, out[0].Models, 1)
	require.Equal(t, "glm-4.6", out[0].Models[0].Name)
}

// 编译期断言放在 repository 包（见 group_account_mapping_repo_test.go）：
// 那里才能对真实 *groupRepository 断言可选能力接口，方法被删/改名时直接编译失败。

// 对照分组不回归：只要三层来源中任一层给出了模型，新分支就不得介入。
// 生产上 5/14/17/85/129/136/137/138/140 这些分组属于「渠道枚举给出模型」的类型，
// 这里用渠道绑定的分组构造，断言账号映射的调用计数为 0、模型集与改动前一致。
func TestListPlazaGroupsAccountMappingSkippedWhenChannelsProvideModels(t *testing.T) {
	repo := &accountMappingGroupRepo{
		stubGroupRepoForAvailable: stubGroupRepoForAvailable{activeGroups: []Group{
			{ID: 5, Name: "国产之光", Platform: "openai", RateMultiplier: 1},
			{ID: 14, Name: "Claude 官转", Platform: "anthropic", RateMultiplier: 1},
		}},
		mappingModels: []string{"must-not-appear"},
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
	require.Equal(t, 0, repo.mappingCalls, "渠道已给出模型时不得访问账号映射")

	require.Len(t, out, 2)
	byName := map[string][]PlazaModel{}
	for _, g := range out {
		byName[g.Name] = g.Models
	}
	require.Len(t, byName["国产之光"], 1)
	require.Equal(t, "gpt-5", byName["国产之光"][0].Name)
	require.Len(t, byName["Claude 官转"], 1)
	require.Equal(t, "claude-sonnet", byName["Claude 官转"][0].Name)
}

// ---- 来源配置存在性判据的回归矩阵（mingjing 第 2 轮评审） ----
//
// 第四层兜底的真实判据是「三层来源配置是否存在」，不是「模型集是否为空」。
// 下面用「旧仓储替身（不实现可选能力）」的输出作为改动前行为的基准，逐条断言
// 双条件：映射调用计数 == 0 **且** 模型集与改动前逐字一致。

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

// plazaModelSet 把广场输出压平成 "groupId/name@platform" 序列，用于「逐字一致」比对。
func plazaModelSet(groups []PlazaGroup) []string {
	out := make([]string, 0, len(groups))
	for _, g := range groups {
		for _, m := range g.Models {
			out = append(out, fmt.Sprintf("%d/%s@%s", g.ID, m.Name, m.Platform))
		}
	}
	return out
}

// 正控：与生产 145 Qwen官转 同构的三层全空分组（价卡空、白名单 Enabled=false
// 但残留条目、零渠道绑定）→ 必须回退到账号映射，5 个模型全出、平台取分组平台。
//
// 白名单里刻意放两条残留条目：145 生产上就是 Enabled=false 残留 16 条 claude-*。
// 若判据写成「白名单条目非空」这条会 FAIL —— 正是这个残留条目场景必须走兜底。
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
	require.Equal(t, 1, calls, "三层来源配置都不存在时必须询问账号映射")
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

// 反例·白名单：Enabled=true 只允许 qwen3*（通配），账号映射里的 qwen4-max
// 不在名单内 → 不得回退，分组沿用改动前的空结果（隐藏）。
func TestListPlazaGroupsAccountMappingSkippedWhenAllowlistFiltersToEmpty(t *testing.T) {
	groups := []Group{{
		ID: 145, Name: "Qwen官转", Platform: "qwen", RateMultiplier: 1,
		ModelPlazaEnabled: true,
		ModelAllowlist:    GroupModelAllowlist{Enabled: true, Models: []string{"qwen3*"}},
	}}
	legacy, current, calls := plazaLegacyVsMapping(t, nil, groups, []string{"qwen3.8-flash", "qwen4-max"})

	require.Equal(t, 0, calls, "白名单已启用就是权威清单，不得访问账号映射")
	require.Empty(t, legacy)
	require.Equal(t, plazaModelSet(legacy), plazaModelSet(current), "模型集必须与改动前逐字一致")
	require.Empty(t, current, "名单外的 qwen4-max 不得被兜底带出来")
}

// 反例·白名单：Enabled=true 且精确条目命中渠道模型 → 模型集保持白名单结果，
// 映射里的名单外模型（qwen4-max）不得混入。
func TestListPlazaGroupsAccountMappingSkippedWhenAllowlistKeepsModels(t *testing.T) {
	groups := []Group{{
		ID: 145, Name: "Qwen官转", Platform: "qwen", RateMultiplier: 1,
		ModelPlazaEnabled: true,
		ModelAllowlist:    GroupModelAllowlist{Enabled: true, Models: []string{"qwen3.8-flash"}},
	}}
	channelsFn := func() []Channel {
		return []Channel{plazaPricedChannel(1, "ch-qwen", []int64{145}, "qwen", "qwen3.8-flash", "qwen4-max")}
	}
	legacy, current, calls := plazaLegacyVsMapping(t, channelsFn, groups, []string{"qwen4-max"})

	require.Equal(t, 0, calls, "白名单已给出模型时不得访问账号映射")
	require.Equal(t, []string{"145/qwen3.8-flash@qwen"}, plazaModelSet(legacy))
	require.Equal(t, plazaModelSet(legacy), plazaModelSet(current), "模型集必须与改动前逐字一致")
}

// 反例·价卡：有 model_pricing（仅 qwen3.8-flash）、独立展示关闭、无渠道绑定。
// 价卡就是来源配置 → 不得回退；模型集必须与改动前逐字一致。
func TestListPlazaGroupsAccountMappingSkippedWhenCardsConfigured(t *testing.T) {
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

	require.Equal(t, 0, calls, "价卡已配置时不得访问账号映射")
	require.Equal(t, plazaModelSet(legacy), plazaModelSet(current), "模型集必须与改动前逐字一致")
	for _, name := range plazaModelSet(current) {
		require.NotContains(t, name, "qwen4-max", "价卡外的模型不得出现")
		require.NotContains(t, name, "qwen3.8-max", "价卡外的模型不得出现")
	}
}

// 反例·价卡被平台过滤到空：价卡声明的是 openai 平台模型，分组是 qwen →
// 原有逻辑把模型全部过滤掉。来源配置存在（有价卡）→ 必须保持隐藏。
func TestListPlazaGroupsAccountMappingSkippedWhenCardsFilteredToEmpty(t *testing.T) {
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

	require.Equal(t, 0, calls, "价卡已配置时不得访问账号映射")
	require.Empty(t, legacy, "价卡模型被平台过滤，改动前就是隐藏的")
	require.Equal(t, plazaModelSet(legacy), plazaModelSet(current), "模型集必须与改动前逐字一致")
}

// 反例·渠道：分组绑定了 active 渠道，但渠道枚举的模型全是别的平台（被平台过滤）。
// 「绑定过渠道」本身就是来源配置 → 不得回退，分组保持隐藏。
func TestListPlazaGroupsAccountMappingSkippedWhenChannelBound(t *testing.T) {
	groups := []Group{{ID: 145, Name: "Qwen官转", Platform: "qwen", RateMultiplier: 1, ModelPlazaEnabled: true}}
	channelsFn := func() []Channel {
		return []Channel{plazaPricedChannel(1, "ch-openai", []int64{145}, "openai", "gpt-5")}
	}
	legacy, current, calls := plazaLegacyVsMapping(t, channelsFn, groups, []string{"qwen4-max"})

	require.Equal(t, 0, calls, "分组绑定了渠道时不得访问账号映射")
	require.Empty(t, legacy, "渠道只枚举到别平台模型，改动前就是隐藏的")
	require.Equal(t, plazaModelSet(legacy), plazaModelSet(current), "模型集必须与改动前逐字一致")
}

// 反例·渠道（枚举非空）：渠道给出本平台模型 → 模型集照旧来自渠道，
// 映射里的额外模型不得混入。
func TestListPlazaGroupsAccountMappingSkippedWhenChannelProvidesModelsOnBoundGroup(t *testing.T) {
	groups := []Group{{ID: 145, Name: "Qwen官转", Platform: "qwen", RateMultiplier: 1, ModelPlazaEnabled: true}}
	channelsFn := func() []Channel {
		return []Channel{plazaPricedChannel(1, "ch-qwen", []int64{145}, "qwen", "qwen3.8-flash")}
	}
	legacy, current, calls := plazaLegacyVsMapping(t, channelsFn, groups, []string{"qwen4-max"})

	require.Equal(t, 0, calls, "渠道已给出模型时不得访问账号映射")
	require.Equal(t, []string{"145/qwen3.8-flash@qwen"}, plazaModelSet(legacy))
	require.Equal(t, plazaModelSet(legacy), plazaModelSet(current), "模型集必须与改动前逐字一致")
}
