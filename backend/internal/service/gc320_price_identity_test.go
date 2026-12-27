//go:build unit

package service

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/config"
)

// GC320D01: request snapshot must keep the withheld set of the same read lock as
// pricingData/pricingFold/revision. Baseline copies only the two maps, so a
// snapshot resurrects a withheld SKU.
func TestGC320D01(t *testing.T) {
	live := newWithheldPricingFixture(t, []string{withheldFixtureModel})
	require.False(t, live.HasIdentifiedTokenPricing(withheldFixtureModel))
	ctx := pinRequestCatalog(context.Background(), live, nil, false)
	require.NotNil(t, RequestCatalogFromContext(ctx))
	snap := live.forRequest(ctx)
	require.False(t, snap.HasIdentifiedTokenPricing(withheldFixtureModel))
	_, err := snap.GetModelPricing(withheldFixtureModel)
	require.ErrorIs(t, err, ErrModelPricingUnavailable)
}

// GC320D02: 混合大小写同名必须指向唯一记录（正控，基线已绿）。
func TestGC320D02(t *testing.T) {
	catalog := `{
		"MiniMax-M2.1": {"litellm_provider": "minimax", "mode": "chat",
			"input_cost_per_token": 3.0e-06, "output_cost_per_token": 12e-06},
		"gpt-5.6": {"litellm_provider": "openai", "mode": "chat",
			"input_cost_per_token": 5e-06, "output_cost_per_token": 30e-06}
	}`
	bs := NewBillingService(&config.Config{}, newStubPricingServiceFromJSON(t, catalog))

	p, err := bs.GetModelPricing("minimax-m2.1")
	require.NoError(t, err)
	require.InDelta(t, 3.0e-6, p.InputPricePerToken, 1e-12)

	p2, err := bs.GetModelPricing("GPT-5.6")
	require.NoError(t, err)
	require.InDelta(t, 5e-6, p2.InputPricePerToken, 1e-12)
}

// GC320D03：同基础名的两条日期记录不得随机收费；未配置名称无价。
func TestGC320D03(t *testing.T) {
	catalog := `{
		"acme-ldm-20251101": {"litellm_provider": "acme", "mode": "chat",
			"input_cost_per_token": 1.0e-06, "output_cost_per_token": 4e-06},
		"acme-ldm-20260201": {"litellm_provider": "acme", "mode": "chat",
			"input_cost_per_token": 9.0e-06, "output_cost_per_token": 36e-06}
	}`
	bs := NewBillingService(&config.Config{}, newStubPricingServiceFromJSON(t, catalog))

	// 基名本身没有自己的行：两条日期兄弟记录价不同，基名请求不得随机落到其一。
	_, err := bs.GetModelPricing("acme-ldm")
	require.ErrorIs(t, err, ErrModelPricingUnavailable, "同基础名不同价的日期兄弟不得随机计费")

	// 未配置名称无价。
	_, err = bs.GetModelPricing("acme-ldm-99990101")
	require.ErrorIs(t, err, ErrModelPricingUnavailable)

	// 正控：精确日期记录仍各自可计费。
	pa, err := bs.GetModelPricing("acme-ldm-20251101")
	require.NoError(t, err)
	require.InDelta(t, 1.0e-6, pa.InputPricePerToken, 1e-12)
	pb, err := bs.GetModelPricing("acme-ldm-20260201")
	require.NoError(t, err)
	require.InDelta(t, 9.0e-6, pb.InputPricePerToken, 1e-12)

	// GC320D03 补齐：基础价相同但长上下文/priority/缓存分档不同的兄弟记录，
	// 也不是同一份报价；基名请求不得随机命中其一。
	subCases := []struct {
		name   string
		suffix string
	}{
		{"long-context threshold+multiplier", `"long_context_input_token_threshold": 200000, "long_context_input_cost_multiplier": 2, "long_context_output_cost_multiplier": 1.5`},
		{"long-context threshold only", `"long_context_input_token_threshold": 272000, "long_context_input_cost_multiplier": 3, "long_context_output_cost_multiplier": 2`},
		{"priority input rate", `"input_cost_per_token_priority": 2e-06, "output_cost_per_token_priority": 8e-06`},
		{"cache creation 1hr", `"cache_creation_input_token_cost": 1e-06, "cache_creation_input_token_cost_above_1hr": 2e-06`},
		{"cache creation 30m/12h", `"cache_creation_input_token_cost_30m": 1e-06, "cache_creation_input_token_cost_12h": 3e-06`},
		{"image token cache read", `"cache_read_input_image_token_cost": 2e-06`},
		{"service tier", `"supports_service_tier": true`},
		{"cache storage", `"cache_storage_cost_per_token_per_hour": 5e-07`},
	}
	for _, sc := range subCases {
		t.Run("sibling differs: "+sc.name, func(t *testing.T) {
			c := `{
				"acme-d3-20250101": {"litellm_provider": "acme", "mode": "chat",
					"input_cost_per_token": 1.0e-06, "output_cost_per_token": 4e-06},
				"acme-d3-20260101": {"litellm_provider": "acme", "mode": "chat",
					"input_cost_per_token": 1.0e-06, "output_cost_per_token": 4e-06, ` + sc.suffix + `}
			}`
			b := NewBillingService(&config.Config{}, newStubPricingServiceFromJSON(t, c))
			_, err := b.GetModelPricing("acme-d3")
			require.ErrorIs(t, err, ErrModelPricingUnavailable,
				"same base name, base rate equal but %s differs: must not pick one at random", sc.name)
		})
	}

	// 正控：基础价与全部分档都相同的兄弟记录可复用（既有可继承路径不变）。
	t.Run("siblings fully identical stay inheritable", func(t *testing.T) {
		c := `{
			"acme-d3-same-20250101": {"litellm_provider": "acme", "mode": "chat",
				"input_cost_per_token": 1.0e-06, "output_cost_per_token": 4e-06,
				"long_context_input_token_threshold": 200000, "long_context_input_cost_multiplier": 2, "long_context_output_cost_multiplier": 1.5},
			"acme-d3-same-20260101": {"litellm_provider": "acme", "mode": "chat",
				"input_cost_per_token": 1.0e-06, "output_cost_per_token": 4e-06,
				"long_context_input_token_threshold": 200000, "long_context_input_cost_multiplier": 2, "long_context_output_cost_multiplier": 1.5}
		}`
		b := NewBillingService(&config.Config{}, newStubPricingServiceFromJSON(t, c))
		p, err := b.GetModelPricing("acme-d3-same")
		require.NoError(t, err)
		require.InDelta(t, 1.0e-6, p.InputPricePerToken, 1e-12)
		require.Equal(t, 200000, p.LongContextInputThreshold)
	})
}

// GC320D04：未授权 gpt-image-3 的收费入口与广场查询都不能借 gpt-image-2 的价；
// 目录构造复用 pricing_service_test.go:968–980（gpt-image-2 有价，gpt-image-3 无价），
// 并保留明确同款 gpt-image-2 作正控。
func TestGC320D04(t *testing.T) {
	imagePricing := &LiteLLMModelPricing{
		GloryBillingMode:        BillingModeToken,
		InputCostPerToken:       3e-6,
		OutputCostPerToken:      9e-6,
		OutputCostPerImage:      0.1,
		OutputCostPerImageToken: 3e-5,
	}
	textPricing := &LiteLLMModelPricing{GloryBillingMode: BillingModeToken, InputCostPerToken: 9e-6}
	pricing := &PricingService{pricingData: map[string]*LiteLLMModelPricing{
		"gpt-image-2": imagePricing,
		"gpt-5.4":     textPricing,
	}}
	pricing.pricingFold = priceSyncFoldCatalogKeys(pricing.pricingData)
	bs := NewBillingService(&config.Config{}, pricing)

	// 收费入口：未授权的 gpt-image-3 必须缺价拒绝，不得按 gpt-image-2 结算。
	_, err := bs.GetModelPricing("gpt-image-3")
	require.ErrorIs(t, err, ErrModelPricingUnavailable, "收费入口不得借 gpt-image-2 的 token 价")
	require.False(t, bs.HasIdentifiedTokenPricing("gpt-image-3"),
		"未授权图像型号不得被判为可计价")

	// 族探测层同样不得借价（GetModelPricing 的模糊/族兜底）。
	require.Nil(t, pricing.GetModelPricing("gpt-image-3"), "族探测不得返回 gpt-image-2 的行")

	// 按张单价入口不得借 gpt-image-2 的每张价。
	require.Zero(t, pricing.GetImagePrice("gpt-image-3"), "按张取价不得借 gpt-image-2 单价")

	// 广场参考价不得展示 gpt-image-2 的价当 gpt-image-3 的价。
	plaza := NewModelPlazaService(nil, nil, pricing, bs, nil)
	require.Nil(t, plaza.lookupOfficialPricing(context.Background(), "gpt-image-3", map[string]*PlazaOfficialPricing{}),
		"广场参考价不得给未授权图像型号借用 gpt-image-2 的价")

	// 正控：明确同款 gpt-image-2 仍按自己的价可售。
	mine, err := bs.GetModelPricing("gpt-image-2")
	require.NoError(t, err)
	require.InDelta(t, 3e-6, mine.InputPricePerToken, 1e-12)
	require.InDelta(t, 3e-5, mine.ImageOutputPricePerToken, 1e-12)
	require.InDelta(t, 0.1, pricing.GetImagePrice("gpt-image-2"), 1e-12)
	ref := plaza.lookupOfficialPricing(context.Background(), "gpt-image-2", map[string]*PlazaOfficialPricing{})
	require.NotNil(t, ref, "同款有价必须在广场有参考价")
	require.InDelta(t, 3e-6, *ref.InputPrice, 1e-12)

	// 正控：gpt-5.4 在本目录精确命中自己的行（不经过任何回退）。
	exactDefault, err := bs.GetModelPricing("gpt-5.4")
	require.NoError(t, err)
	require.InDelta(t, 9e-6, exactDefault.InputPricePerToken, 1e-12)

	// gpt-4o 本目录没有自己的行：不得借 gpt-5.4（DefaultTestModel）的价卡。
	_, err = bs.GetModelPricing("gpt-4o")
	require.ErrorIs(t, err, ErrModelPricingUnavailable, "gpt-4o 不得借 gpt-5.4 的价卡")
	require.Nil(t, pricing.GetModelPricing("gpt-4o"), "族探测不得把 gpt-4o 落到 gpt-5.4 上行")
	require.False(t, bs.HasIdentifiedTokenPricing("gpt-4o"))

	// 正控：gpt-4o 有独立不同价的自己的行时必须命中自身价，且不污染 gpt-5.4。
	catalogWith := `{
		"gpt-image-2": {"glory_billing_mode": "token", "input_cost_per_token": 3e-6,
			"output_cost_per_token": 9e-6, "output_cost_per_image_token": 3e-5, "output_cost_per_image": 0.1},
		"gpt-4o": {"litellm_provider": "openai", "mode": "chat",
			"input_cost_per_token": 4e-6, "output_cost_per_token": 1.2e-5},
		"gpt-5.4": {"litellm_provider": "openai", "mode": "chat",
			"input_cost_per_token": 9e-6, "output_cost_per_token": 2.7e-5}
	}`
	bsWith := NewBillingService(&config.Config{}, newStubPricingServiceFromJSON(t, catalogWith))
	own4o, err := bsWith.GetModelPricing("gpt-4o")
	require.NoError(t, err, "gpt-4o 有自己的独立价卡时必须命中自身")
	require.InDelta(t, 4e-6, own4o.InputPricePerToken, 1e-12)
	require.InDelta(t, 1.2e-5, own4o.OutputPricePerToken, 1e-12)
	still54, err := bsWith.GetModelPricing("gpt-5.4")
	require.NoError(t, err)
	require.InDelta(t, 9e-6, still54.InputPricePerToken, 1e-12)

	// 未知 gpt 家族（不在已登记家族前缀内）不得借 DefaultTestModel 的价卡。
	// 目录里 gpt-5.4 有价，正是旧实现在此位置静默命中的那张卡。
	_, err = bs.GetModelPricing("gpt-9-priority")
	require.ErrorIs(t, err, ErrModelPricingUnavailable, "未知 gpt 型号不得借默认测试型号 gpt-5.4 的价卡")
	require.Nil(t, pricing.GetModelPricing("gpt-9-priority"), "族探测不得返回 gpt-5.4 的行")

	// 已知前缀下的未知成员同样不得借 gpt-5.4 的价卡（子用例逐个断言，不靠前缀放行）。
	t.Run("unknown gpt under known prefixes", func(t *testing.T) {
		for _, model := range []string{"gpt-5.7-nonexistent", "gpt-5.9-turbo", "gpt-6.9-unknown", "gpt-4o-future", "gpt-4.2-new"} {
			_, err := bs.GetModelPricing(model)
			require.ErrorIs(t, err, ErrModelPricingUnavailable, "model %s 不得借 gpt-5.4 的价卡", model)
			require.False(t, bs.HasIdentifiedTokenPricing(model), "model %s 不得被判为可计价", model)
			require.Nil(t, pricing.GetModelPricing(model), "族探测不得给 model %s 返回 gpt-5.4 的行", model)
		}
	})

	// 正控：已知家族中在当前目录确实有自己行的型号仍按自己行计费（gpt-image-2 已在上方验证）。
	t.Run("known model with own row stays billable", func(t *testing.T) {
		p, err := bs.GetModelPricing("gpt-image-2")
		require.NoError(t, err)
		require.InDelta(t, 3e-6, p.InputPricePerToken, 1e-12)
		require.InDelta(t, 3e-5, p.ImageOutputPricePerToken, 1e-12)
	})

	// xiao 17:41 点名的更靠前分支：matchOpenAIModel 里 HasPrefix 直返静态行
	// （pricing_service.go:2372/2378/2384/2390 一带），以及 :1719 的 gpt- 入口。
	// 用例目录刻意缺这些静态行，走的正是静态兜底路径。逐名给四个出口：
	// 收费入口 GetModelPricing、准入 CheckRequestPrice、实际结算 CalculateCost、广场参考价。
	// 四个出口先全部实际跑到再统一断言（不复用 require 的 fail-fast），
	// 以便任一入口违规时都能看到其余三个入口的实际值。
	t.Run("HasPrefix static fallback branches fail closed for unknown members", func(t *testing.T) {
		// 目录只放 gpt-5.4 自己的精确行（9e-6）与 gpt-image-2；静态表里则是 $2.5/$15 等。
		// 9e-6 是目录 gpt-5.4 行的哨兵：任何返回 9e-6 都说明命中了别人的行。
		type probe struct {
			model       string
			pickErr     error
			pickInput   float64
			identified  bool
			familyIsNil bool
			checkErr    error
			costErr     error
			costAmount  float64
			plazaPrice  *float64
		}
		var probes []probe
		for _, model := range []string{"gpt-5.4-nonexistent", "gpt-5.4-mini-future", "gpt-5.5-madeup", "gpt-5.6-sol-future", "gpt-5.6-terra-future", "gpt-5.6-luna-future", "gpt-5.3-codex-future"} {
			p := probe{model: model}
			mp, err := bs.GetModelPricing(model)
			p.pickErr = err
			if mp != nil {
				p.pickInput = mp.InputPricePerToken
			}
			p.identified = bs.HasIdentifiedTokenPricing(model)
			p.familyIsNil = pricing.GetModelPricing(model) == nil

			chk, chkErr := CheckRequestPrice(context.Background(), nil, bs, PriceCheckInput{Model: model})
			p.checkErr = chkErr
			if chk != nil {
				p.checkErr = fmt.Errorf("CheckRequestPrice 意外放行: %+v", *chk)
			}

			cost, costErr := bs.CalculateCost(model, UsageTokens{InputTokens: 1000, OutputTokens: 200}, 1)
			p.costErr = costErr
			if cost != nil {
				p.costAmount = cost.ActualCost
			}

			plaza := NewModelPlazaService(nil, nil, pricing, bs, nil)
			if ref := plaza.lookupOfficialPricing(context.Background(), model, map[string]*PlazaOfficialPricing{}); ref != nil {
				p.plazaPrice = ref.InputPrice
			}
			probes = append(probes, p)
		}
		for _, p := range probes {
			t.Logf("%s: GetModelPricing(输入价=%.6g err=%v) HasIdentifiedTokenPricing=%v 族探测为nil=%v CheckRequestPrice err=%v CalculateCost(金额=%.9f err=%v) 广场参考输入价=%v",
				p.model, p.pickInput, p.pickErr, p.identified, p.familyIsNil, p.checkErr, p.costAmount, p.costErr, p.plazaPrice)
			require.ErrorIs(t, p.pickErr, ErrModelPricingUnavailable, "model %s 不得命中任何静态/目录回退", p.model)
			require.InDelta(t, 0.0, p.pickInput, 1e-12, "model %s 不得返回任何价", p.model)
			require.False(t, p.identified, "model %s 不得被判为可计价", p.model)
			require.True(t, p.familyIsNil, "族探测不得给 model %s 返回陌生价", p.model)
			require.ErrorIs(t, p.checkErr, ErrModelPricingUnavailable, "CheckRequestPrice 不得放行 model %s", p.model)
			require.ErrorIs(t, p.costErr, ErrModelPricingUnavailable, "CalculateCost 不得对 model %s 结算", p.model)
			require.InDelta(t, 0.0, p.costAmount, 1e-12, "model %s 不得产生结算金额", p.model)
			require.Nil(t, p.plazaPrice, "广场参考价不得给 model %s 展示陌生价", p.model)
		}
	})

	// 正控：已批准的合法后缀仍可在静态分支命中（这些是登记过的拼写，不是任意尾部）。
	t.Run("approved suffix spellings keep hitting", func(t *testing.T) {
		okCases := []struct {
			model string
			want  float64
		}{
			{"gpt-5.5", 5e-6},            // gpt-5.5 有自己的内置价（$5/$30），不借 5.4 的 9e-6
			{"gpt-5.4-high", 9e-6},       // 登记过的推理档后缀
			{"gpt-5.4-medium", 9e-6},     // 同上
			{"gpt-5.4-2026-03-05", 9e-6}, // 登记过的日期拼写（日期兄弟可继承）
		}
		for _, oc := range okCases {
			p, err := bs.GetModelPricing(oc.model)
			require.NoError(t, err, "approved spelling %s must still resolve", oc.model)
			require.InDelta(t, oc.want, p.InputPricePerToken, 1e-12, "approved spelling %s", oc.model)
		}
	})
}

// GC320D04-grok：Grok 未知文本型号不得冒用已知卡（旧实现把 grok-5 等落到 grok-4.6）。
func TestGC320D04Grok(t *testing.T) {
	bs := newTestBillingService()

	// 正控：已知 Grok 型号仍按自己的卡计价。
	known, err := bs.GetModelPricing("grok-4.6")
	require.NoError(t, err)
	require.NotZero(t, known.InputPricePerToken)
	build, err := bs.GetModelPricing("grok-build-0.1")
	require.NoError(t, err)
	require.InDelta(t, 1e-6, build.InputPricePerToken, 1e-12)

	// 未知 Grok 型号不得冒用 grok-4.6 卡。
	for _, model := range []string{"grok-5", "grok-99-unknown", "grok-4.9-preview", "grok-5-latest", "x-ai/grok-7", "grok-4.7-beta"} {
		_, err := bs.GetModelPricing(model)
		require.ErrorIs(t, err, ErrModelPricingUnavailable, "model %s 不得冒用已知 Grok 卡", model)
		require.False(t, bs.HasIdentifiedTokenPricing(model), "model %s 不得被判为可计价", model)
	}
}

// GC320 D05：真同款图像单价、图像输出 token 单价与按张价各用不同数字仍准确（正控，基线已绿）。
func TestGC320D05(t *testing.T) {
	catalog := `{
		"quill-image-1": {"litellm_provider": "quill", "mode": "image_generation",
			"input_cost_per_token": 2.0e-06, "output_cost_per_token": 8.0e-06,
			"output_cost_per_image_token": 4.0e-05, "output_cost_per_image": 0.07,
			"cache_read_input_token_cost": 0.5e-06}
	}`
	bs := NewBillingService(&config.Config{}, newStubPricingServiceFromJSON(t, catalog))

	p, err := bs.GetModelPricing("quill-image-1")
	require.NoError(t, err)

	require.InDelta(t, 2.0e-6, p.InputPricePerToken, 1e-12, "文本输入 token 单价")
	require.InDelta(t, 8.0e-6, p.OutputPricePerToken, 1e-12, "文本输出 token 单价")
	require.InDelta(t, 4.0e-05, p.ImageOutputPricePerToken, 1e-12, "图像输出 token 单价")
	// 按张单价经 GetImagePrice 同源读取（与计费同源）。
	require.InDelta(t, 0.07, bs.pricingService.GetImagePrice("quill-image-1"), 1e-12, "按张单价")
}

// GC320 D06：组卡有价而全局无价时，售价在、参考为空；显式 0 能展示。
func TestGC320D06(t *testing.T) {
	channels := []Channel{plazaPricedChannel(1, "ch", []int64{10}, "openai", "solo-model")}
	groups := []Group{{ID: 10, Name: "g", Platform: "openai", RateMultiplier: 1}}

	// 全局目录为空（catalog 为 nil）：参考价必须为空，售价照常在。
	svc := newPlazaService(channels, groups, nil)
	out, err := svc.ListGroups(context.Background())
	require.NoError(t, err)
	require.Len(t, out, 1)
	m := plazaModelsByName(out[0].Models)["solo-model"]
	require.NotNil(t, m)
	require.NotNil(t, m.Pricing, "组卡有价：售价必须在")
	require.Nil(t, m.OfficialPricing, "全局无价：参考价必须为空")

	// 显式 0 的全局 token 价必须能展示为 0，而不是被吞成 nil。
	zeroCatalog := `{
		"free-model": {"litellm_provider": "openai", "mode": "chat",
			"input_cost_per_token": 0.0, "output_cost_per_token": 0.0}
	}`
	channels2 := []Channel{plazaPricedChannel(1, "ch", []int64{10}, "openai", "free-model")}
	svc2 := newPlazaServiceWithBilling(channels2, groups, map[int64]string{10: "openai"},
		newStubPricingServiceFromJSON(t, zeroCatalog))
	out2, err := svc2.ListGroups(context.Background())
	require.NoError(t, err)
	require.Len(t, out2, 1)
	m2 := plazaModelsByName(out2[0].Models)["free-model"]
	require.NotNil(t, m2)
	require.NotNil(t, m2.OfficialPricing, "显式 0 的全局价必须能展示")
	require.NotNil(t, m2.OfficialPricing.InputPrice, "显式 0 的输入价必须能展示")
	require.InDelta(t, 0.0, *m2.OfficialPricing.InputPrice, 1e-12)
}

// GC320 D07：被撤价不因自发重载、冷启动或旧配置镜像复活（正控，基线已绿）。
func TestGC320D07(t *testing.T) {
	live := newWithheldPricingFixture(t, []string{withheldFixtureModel})
	require.False(t, live.HasIdentifiedTokenPricing(withheldFixtureModel))

	// 模拟一次重载：用同一数据重新装目录（loadPricingData 走 dropWithheldCatalogRows）。
	live.pricingService.mu.Lock()
	base := map[string]*LiteLLMModelPricing{
		withheldFixtureModel: {
			GloryBillingMode:        BillingModeToken,
			InputCostPerToken:       3e-6,
			OutputCostPerToken:      15e-6,
			CacheReadInputTokenCost: 0.3e-6,
		},
	}
	live.pricingService.dropWithheldCatalogRows(base)
	live.pricingService.pricingData = base
	live.pricingService.pricingFold = priceSyncFoldCatalogKeys(base)
	live.pricingService.mu.Unlock()

	_, err := live.GetModelPricing(withheldFixtureModel)
	require.ErrorIs(t, err, ErrModelPricingUnavailable, "重载后撤销行不得复活")
}

func TestGC320E04NamespaceIdentity(t *testing.T) {
	billing, resolver := gc320LiveCatalog(t, `{
		"acme/x-7": {"litellm_provider":"acme","mode":"chat","input_cost_per_token":0.000011,"output_cost_per_token":0.00007},
		"x-7": {"litellm_provider":"acme","mode":"chat","input_cost_per_token":0.000002,"output_cost_per_token":0.000008}
	}`)
	ctx := pinRequestCatalog(context.Background(), billing, nil, false)
	units := UsageTokens{InputTokens: 1000, OutputTokens: 200}
	for _, name := range []string{"different/x-7", "different/models/x-7", "different/gpt-5.4", "different/claude-opus-5-6", "different/gemini-4-carbon", "different/grok-4.7-fast"} {
		t.Run(name, func(t *testing.T) {
			_, err := CheckRequestPrice(ctx, resolver, billing, PriceCheckInput{Model: name, Tokens: units})
			require.ErrorIs(t, err, ErrModelPricingUnavailable)
			cost, err := billing.CalculateCostUnified(CostInput{Ctx: ctx, Model: name, Tokens: units, RateMultiplier: 1, Resolver: resolver})
			require.ErrorIs(t, err, ErrModelPricingUnavailable)
			require.Nil(t, cost)
		})
	}
	for name, amount := range map[string]float64{"ACME/X-7": 0.025, "x-7": 0.0036, "models/x-7": 0.0036} {
		decision, err := CheckRequestPrice(ctx, resolver, billing, PriceCheckInput{Model: name, Tokens: units})
		require.NoError(t, err)
		cost, err := billing.CalculateCostUnified(CostInput{Ctx: ctx, Model: name, Tokens: units, RateMultiplier: 1, Resolver: resolver})
		require.NoError(t, err)
		require.InDelta(t, amount, cost.TotalCost, 1e-10)
		require.Equal(t, decision.Identity, cost.priceBasis.Row)
	}
}
