//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/config"
)

// 拒售墓碑（`CatalogWithheld`）是「这个 SKU 不得被计费」的耐久决定，价格服务在
// 查表入口已经 fail-closed（`GetIdentifiedModelPricing` → nil）。但
// `HasIdentifiedTokenPricing` / `HasIdentifiedPositiveTokenPricing` 在查表未命中后
// 还会退回 `fallbackPrices` 硬编码价，于是被拒售的 SKU 仍被判「可识别」——
// 上游自报模型计费、composite 平台取价这两条链路会因此继续按拒售价结算。
//
// 本组用例把墓碑门禁钉在识别层：withheld → 不可识别（负控）；常规模型不受影响（正控）。
const withheldFixtureModel = "claude-sonnet-4"

// newWithheldPricingFixture 构造一个「目录行已装好 + 墓碑可选」的价格服务，
// 并绑定到计费服务，使 HasIdentified* 走真实的两段式判定
// （价格目录 → fallbackPrices），而不是只测其中一段。
func newWithheldPricingFixture(t *testing.T, withheld []string) *BillingService {
	t.Helper()
	c := &config.Config{}
	c.Pricing.DataDir = t.TempDir()
	pricing := NewPricingService(c, nil)
	t.Cleanup(pricing.Stop)

	pricing.mu.Lock()
	pricing.pricingData = map[string]*LiteLLMModelPricing{
		withheldFixtureModel: {
			GloryBillingMode:        BillingModeToken,
			InputCostPerToken:       3e-6,
			OutputCostPerToken:      15e-6,
			CacheReadInputTokenCost: 0.3e-6,
		},
		// 常规模型对照：目录里没有行，只有硬编码兜底价，用于证明门禁没有顺带
		// 把整条 fallback 路径关掉。
	}
	pricing.pricingFold = priceSyncFoldCatalogKeys(pricing.pricingData)
	if len(withheld) > 0 {
		set := make(map[string]bool, len(withheld))
		for _, k := range withheld {
			set[k] = true
		}
		pricing.withheldCatalogRows = set
	}
	pricing.mu.Unlock()

	return NewBillingService(c, pricing)
}

// 负控：被拒售的 SKU 在识别层必须不可识别，哪怕它同时存在硬编码兜底价。
func TestBillingServiceWithheldModelIsNotIdentified(t *testing.T) {
	t.Parallel()
	// 前置断言：没有墓碑时该模型是可识别的，否则本用例测不到任何东西。
	clean := newWithheldPricingFixture(t, nil)
	require.True(t, clean.HasIdentifiedTokenPricing(withheldFixtureModel),
		"fixture %s 必须在无墓碑时可识别", withheldFixtureModel)
	require.True(t, clean.HasIdentifiedPositiveTokenPricing(withheldFixtureModel),
		"fixture %s 必须在无墓碑时具备正 token 单价", withheldFixtureModel)

	withheld := newWithheldPricingFixture(t, []string{withheldFixtureModel})
	require.False(t, withheld.HasIdentifiedTokenPricing(withheldFixtureModel),
		"被拒售的 SKU 不得被判为可识别（fallbackPrices 兜底必须被墓碑截断）")
	require.False(t, withheld.HasIdentifiedPositiveTokenPricing(withheldFixtureModel),
		"被拒售的 SKU 不得被判为可识别且具备正单价")

	// 大小写/空白变体按 SKU 身份同样被拒：否则换一种写法请求就能拿回拒售价。
	for _, variant := range []string{"CLAUDE-SONNET-4", "  Claude-Sonnet-4  "} {
		require.False(t, withheld.HasIdentifiedTokenPricing(variant),
			"墓碑按身份生效，变体 %q 同样不可识别", variant)
		require.False(t, withheld.HasIdentifiedPositiveTokenPricing(variant),
			"墓碑按身份生效，变体 %q 同样不可识别", variant)
	}
}

// 正控：墓碑只作用于被拒售的 SKU，其他模型的识别行为一字不变。
func TestBillingServiceWithheldModelDoesNotLeakToOtherModels(t *testing.T) {
	t.Parallel()
	withheld := newWithheldPricingFixture(t, []string{withheldFixtureModel})

	// 硬编码兜底路径的常规模型不受影响（这正是墓碑门禁最容易误伤的路径）。
	const fallbackOnlyModel = "claude-opus-4.5"
	require.True(t, withheld.HasIdentifiedTokenPricing(fallbackOnlyModel),
		"未被拒售的常规模型必须保持可识别")
	require.True(t, withheld.HasIdentifiedPositiveTokenPricing(fallbackOnlyModel),
		"未被拒售的常规模型必须保持可识别且具备正单价")

	// 未定价/不存在的模型照旧不可识别（门禁没有把整条路径放宽）。
	require.False(t, withheld.HasIdentifiedTokenPricing("zz-unpriced-withheld-control"))
	require.False(t, withheld.HasIdentifiedPositiveTokenPricing("zz-unpriced-withheld-control"))
	require.False(t, withheld.HasIdentifiedTokenPricing(""))
	require.False(t, withheld.HasIdentifiedPositiveTokenPricing(""))
}

// 调用点收敛：上游自报模型的准入判定必须以识别层为准，
// withheld 模型在两个网关的同名判定里都必须收敛成「不可作为计费基准」。
func TestResponseModelBillingRejectsWithheldModel(t *testing.T) {
	t.Parallel()
	withheld := newWithheldPricingFixture(t, []string{withheldFixtureModel})

	gateway := newGatewayRecordUsageServiceForTest(
		&openAIRecordUsageLogRepoStub{}, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{},
	)
	gateway.billingService = withheld

	apiKey := &APIKey{}
	identified, channelPriced := gateway.hasIdentifiedResponseModelPricing(context.Background(), withheldFixtureModel, apiKey)
	require.False(t, identified, "anthropic 侧：withheld 模型不得作为响应模型计费基准")
	require.False(t, channelPriced)

	openAI := &OpenAIGatewayService{billingService: withheld}
	identified, channelPriced = openAI.hasIdentifiedOpenAIResponsePricing(context.Background(), withheldFixtureModel, apiKey)
	require.False(t, identified, "openai 侧：withheld 模型不得作为响应模型计费基准")
	require.False(t, channelPriced)
}
