//go:build unit

package service

import (
	"context"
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
