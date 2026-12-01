//go:build integration

package repository

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// 端到端复现生产症状并验证修复：ModelPlazaService 接真实仓储（真 PG + 真迁移），
// 分组三层模型来源全空（model_pricing=[]、白名单关闭、无渠道绑定），
// 账号绑定 + credentials.model_mapping 存在 → 分组必须进入广场。
//
// 这条用例的价值在于它跑的是「真仓储 + 真服务」的组合：service 层的 mock 测试
// 只能证明分支逻辑，这里证明 *groupRepository 确实能被 ModelPlazaService 的
// 类型断言识别（可选能力接口的实现契约没对上，广场在生产就会静默失效）。
func TestModelPlazaListGroupsUsesAccountMappingOnRealRepos(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	groupRepo := newGroupRepositoryWithSQL(client, integrationDB)
	channelRepo := NewChannelRepository(integrationDB)

	// 目标分组：与生产 145 Qwen官转 同构——platform=qwen、active、
	// model_plaza_enabled=true、三层模型来源全空。
	groups := []*service.Group{
		{
			Name: "plaza-e2e-qwen", Platform: "qwen", RateMultiplier: 1,
			Status: service.StatusActive, SubscriptionType: service.SubscriptionTypeStandard,
			ModelPlazaEnabled: true,
		},
		// 对照分组：同平台但既无价卡也无账号映射——必须继续被跳过。
		{
			Name: "plaza-e2e-qwen-empty", Platform: "qwen", RateMultiplier: 1,
			Status: service.StatusActive, SubscriptionType: service.SubscriptionTypeStandard,
			ModelPlazaEnabled: true,
		},
	}
	for _, g := range groups {
		require.NoError(t, groupRepo.Create(ctx, g))
	}

	var accountID int64
	require.NoError(t, scanSingleRow(
		ctx, integrationDB,
		`INSERT INTO accounts (name, platform, type, status, credentials)
		 VALUES ('plaza-e2e-account', 'qwen', 'apikey', 'active', $1::jsonb) RETURNING id`,
		[]any{`{"api_key":"k","model_mapping":{"qwen3.8-flash":"up-a","qwen4-max":"up-b"}}`},
		&accountID,
	))
	_, err := integrationDB.ExecContext(
		ctx,
		"INSERT INTO account_groups (account_id, group_id, priority, created_at) VALUES ($1, $2, 50, NOW())",
		accountID, groups[0].ID,
	)
	require.NoError(t, err)

	plaza := service.NewModelPlazaService(channelRepo, groupRepo, nil, nil, nil)
	out, err := plaza.ListGroups(ctx)
	require.NoError(t, err)

	byID := make(map[int64]service.PlazaGroup, len(out))
	for _, g := range out {
		byID[g.ID] = g
	}

	got, ok := byID[groups[0].ID]
	require.True(t, ok, "三层全空但有账号 model_mapping 的分组必须进入广场（生产 145 Qwen官转 的症状）")
	names := make([]string, 0, len(got.Models))
	for _, m := range got.Models {
		require.Equal(t, "qwen", m.Platform, "推导模型的平台取自分组自身平台")
		names = append(names, m.Name)
	}
	require.Equal(t, []string{"qwen3.8-flash", "qwen4-max"}, names)

	_, emptyShown := byID[groups[1].ID]
	require.False(t, emptyShown, "既无价卡也无账号映射的分组必须继续被跳过")
}
