//go:build unit

package service

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/config"
)

// 常宁只读脱敏原始材料目录（快照 seq1856，修订 04fc39a1-653d-4ba5-8b80-67f2e53865a9）。
// 本用例只读这两个原文件的对应模型原行，不改写、不复制整份文件进库。
const (
	gc320RawDir            = "/Users/dearglory/Global-session/changning-20261224-gc320-price/raw"
	gc320RawModelPricing   = "model_pricing.json"
	gc320RawV2OverrideFile = "v2-override.json"
)

// loadGC320RawPricing 用真实加载管线（loadPricingData → parsePricingData →
// applyPricingOverrides 逐型号 rawData[key] 合并）吃常宁原文件原行：
// 折叠索引、价格来源、字段存在位、raw24 单位全部按真实配置生成。
func loadGC320RawPricing(t *testing.T) *PricingService {
	t.Helper()
	catalog := filepath.Join(gc320RawDir, gc320RawModelPricing)
	override := filepath.Join(gc320RawDir, gc320RawV2OverrideFile)
	if _, err := os.Stat(catalog); err != nil {
		t.Skipf("常宁原始目录不可用: %v", err)
	}
	cfg := &config.Config{}
	cfg.Pricing.OverrideFile = override
	svc := &PricingService{cfg: cfg}
	require.NoError(t, svc.loadPricingData(catalog))
	return svc
}

// GC320 回放：常宁 cases.json revision 1856 的三条 legacy_auto 遗留投影
// （gpt-image-2 / gpt-image-2.5-flare / gpt-image-2.5-sunburst）在真实加载后
// 的展示、计价、参考价与实扣分项；同时给 gpt-5.6、gpt-5.6-sol 真实修订正控。
func TestGC320LegacyProjectionReplay(t *testing.T) {
	svc := loadGC320RawPricing(t)
	bs := NewBillingService(&config.Config{}, svc)
	ctx := context.Background()

	// 1) 三条遗留投影：静态行有图像列（8e-6 / 3e-5，无按张价），修订只补三列文本价。
	for _, model := range []string{"gpt-image-2", "gpt-image-2.5-flare", "gpt-image-2.5-sunburst"} {
		row, ok := svc.pricingData[model]
		require.True(t, ok, "%s 必须存在", model)
		require.Equal(t, "image_generation", row.Mode)
		require.InDelta(t, 5e-6, row.InputCostPerToken, 1e-15, "%s 文本输入 5/百万", model)
		require.InDelta(t, 3e-5, row.OutputCostPerToken, 1e-15, "%s 修订文本输出 30/百万", model)
		require.InDelta(t, 1.25e-6, row.CacheReadInputTokenCost, 1e-15, "%s 缓存读 1.25/百万", model)
		require.InDelta(t, 8e-6, row.InputCostPerImageToken, 1e-15, "%s 静态图像输入列必须保留（8e-6）", model)
		require.InDelta(t, 3e-5, row.OutputCostPerImageToken, 1e-15, "%s 静态图像输出列必须保留（3e-5）", model)
		require.Zero(t, row.OutputCostPerImage, "%s 静态无按张价（逐张卡是独立售价）", model)

		// 收费入口与准入同源。
		mp, err := bs.GetModelPricing(model)
		require.NoError(t, err, "%s 必须可计价", model)
		require.InDelta(t, 5e-6, mp.InputPricePerToken, 1e-15)
		require.InDelta(t, 3e-5, mp.OutputPricePerToken, 1e-15)
		require.InDelta(t, 3e-5, mp.ImageOutputPricePerToken, 1e-15)
		chk, err := CheckRequestPrice(ctx, nil, bs, PriceCheckInput{
			Model:  model,
			Tokens: UsageTokens{InputTokens: 5, OutputTokens: 1056, ImageOutputTokens: 1056},
		})
		require.NoError(t, err, "%s 请求级准入必须放行", model)
		require.Equal(t, BillingModeToken, chk.Mode)

		// raw24 形态：输入 5 tokens、总输出 1056 全为图像输出、倍率 1。
		cost, err := bs.CalculateCost(model, UsageTokens{InputTokens: 5, OutputTokens: 1056, ImageOutputTokens: 1056}, 1)
		require.NoError(t, err)
		require.InDelta(t, 0.031705, cost.TotalCost, 1e-12, "%s raw24 实扣 0.031705", model)
		require.InDelta(t, 5*5e-6, cost.InputCost, 1e-12)
		require.InDelta(t, 1056*3e-5, cost.ImageOutputCost, 1e-12, "图像输出必须走图像输出列")
		require.Zero(t, cost.OutputCost, "纯图像负载的文本输出分项为 0")

		// 组卡独立按张价 0.05（Image 组 127 口径）与目录按张空值互不干扰。
		group := &Group{ID: 127, Platform: PlatformOpenAI, RateMultiplier: 1, ModelPricing: []ChannelModelPricing{{
			Models: []string{model}, BillingMode: BillingModeImage, PerRequestPrice: priceCheckPtr(0.05),
		}}}
		resolver := NewModelPricingResolver(nil, bs)
		imgChk, err := CheckRequestPrice(ctx, resolver, bs, PriceCheckInput{Model: model, Group: group, RequestCount: 1})
		require.NoError(t, err, "%s 组卡 0.05 按张独立价必须可售", model)
		require.Equal(t, BillingModeImage, imgChk.Mode)
		imgCost, err := bs.CalculateCostUnified(CostInput{
			Ctx: ctx, Model: model, Group: group,
			Tokens:       UsageTokens{InputTokens: 5, OutputTokens: 1056, ImageOutputTokens: 1056},
			RequestCount: 2, RateMultiplier: 1, Resolver: resolver,
		})
		require.NoError(t, err)
		require.InDelta(t, 0.10, imgCost.TotalCost, 1e-12, "%s 组卡按张 2×0.05", model)
		require.Equal(t, imgChk.Identity, imgCost.priceBasis.Row, "准入与扣费必须同一身份")

		// 广场参考价：全局有价 → 有参考价。
		plaza := NewModelPlazaService(nil, nil, svc, bs, nil)
		ref := plaza.lookupOfficialPricing(ctx, model, map[string]*PlazaOfficialPricing{})
		require.NotNil(t, ref, "%s 全局可计价必须有参考价", model)
		require.NotNil(t, ref.InputPrice)
		require.InDelta(t, 5e-6, *ref.InputPrice, 1e-15)
		t.Logf("%s 回放：文本 %.6g/%.6g 缓存读 %.6g 图像 %.6g/%.6g raw24=%.9f 按张卡2张=%.4f 参考输入=%v",
			model, row.InputCostPerToken, row.OutputCostPerToken, row.CacheReadInputTokenCost,
			row.InputCostPerImageToken, row.OutputCostPerImageToken, cost.TotalCost,
			imgCost.TotalCost, sfv(ref.InputPrice))
	}

	// 2) 真实正控：gpt-5.6 与 gpt-5.6-sol 各自修订行（5/30/0.5 与 4/20/0.4）。
	for _, want := range []struct {
		model string
		in    float64
		out   float64
		cr    float64
	}{
		{"gpt-5.6", 5e-6, 3e-5, 5e-7},
		{"gpt-5.6-sol", 4e-6, 2e-5, 4e-7},
	} {
		mp, err := bs.GetModelPricing(want.model)
		require.NoError(t, err, "%s 真实修订行必须可计价", want.model)
		require.InDelta(t, want.in, mp.InputPricePerToken, 1e-15)
		require.InDelta(t, want.out, mp.OutputPricePerToken, 1e-15)
		require.InDelta(t, want.cr, mp.CacheReadPricePerToken, 1e-15)
		t.Logf("%s 正控：%.6g/%.6g 缓存读 %.6g", want.model, mp.InputPricePerToken, mp.OutputPricePerToken, mp.CacheReadPricePerToken)
	}

	// 3) 单变量合成对照（与历史样本分开）：只改文本输出，纯图像负载金额不变；
	// 只改图像输出，金额随图像列变化 —— 证明 raw24 由图像输出列决定，而非两列同为 30/百万的巧合。
	base := map[string]*LiteLLMModelPricing{}
	raw, err := json.Marshal(svc.pricingData["gpt-image-2.5-flare"])
	require.NoError(t, err)
	var copyRow LiteLLMModelPricing
	require.NoError(t, json.Unmarshal(raw, &copyRow))
	base["solo-img"] = &copyRow
	textMoved := copyRow
	textMoved.OutputCostPerToken = 1e-4
	bsTextMoved := NewBillingService(&config.Config{}, &PricingService{pricingData: map[string]*LiteLLMModelPricing{"solo-img": &textMoved}})
	cText, err := bsTextMoved.CalculateCost("solo-img", UsageTokens{InputTokens: 5, OutputTokens: 1056, ImageOutputTokens: 1056}, 1)
	require.NoError(t, err)
	require.InDelta(t, 0.031705, cText.TotalCost, 1e-12, "只改文本输出列，纯图像负载金额不得变化")

	imageMoved := copyRow
	imageMoved.OutputCostPerImageToken = 6e-5
	bsImageMoved := NewBillingService(&config.Config{}, &PricingService{pricingData: map[string]*LiteLLMModelPricing{"solo-img": &imageMoved}})
	cImage, err := bsImageMoved.CalculateCost("solo-img", UsageTokens{InputTokens: 5, OutputTokens: 1056, ImageOutputTokens: 1056}, 1)
	require.NoError(t, err)
	require.InDelta(t, 5*5e-6+1056*6e-5, cImage.TotalCost, 1e-12, "只改图像输出列，金额必须随图像列变化")
	t.Logf("单变量对照：改文本输出 → %.9f；改图像输出 → %.9f", cText.TotalCost, cImage.TotalCost)

	// 4) 缺键 / 显式 null / 数值 0 三输入分开断言（真实配置加载路径）。
	dir := t.TempDir()
	catalogPath := filepath.Join(dir, "catalog.json")
	overridePath := filepath.Join(dir, "override.json")
	require.NoError(t, os.WriteFile(catalogPath, []byte(`{
		"tri-key":   {"litellm_provider": "openai", "mode": "chat", "input_cost_per_token": 5e-06, "output_cost_per_token": 3e-05},
		"tri-null":  {"litellm_provider": "openai", "mode": "chat", "input_cost_per_token": 5e-06, "output_cost_per_token": 3e-05, "cache_read_input_token_cost": 1.25e-06},
		"tri-zero":  {"litellm_provider": "openai", "mode": "chat", "input_cost_per_token": 5e-06, "output_cost_per_token": 3e-05}
	}`), 0o644))
	require.NoError(t, os.WriteFile(overridePath, []byte(`{
		"tri-null": {"cache_read_input_token_cost": null},
		"tri-zero": {"output_cost_per_token": 0}
	}`), 0o644))
	cfg := &config.Config{}
	cfg.Pricing.OverrideFile = overridePath
	tri := &PricingService{cfg: cfg}
	require.NoError(t, tri.loadPricingData(catalogPath))

	ck := tri.pricingData["tri-key"]
	require.False(t, ck.ratePresence.has(presenceCacheRead), "缺键：源字段没出现，不得打 presence")
	tn := tri.pricingData["tri-null"]
	require.Zero(t, tn.CacheReadInputTokenCost, "显式 null 删除该字段")
	require.False(t, tn.ratePresence.has(presenceCacheRead), "显式 null 删除后不得留有 presence")
	tz := tri.pricingData["tri-zero"]
	require.Zero(t, tz.OutputCostPerToken, "数值 0 保留为 0")
	require.True(t, tz.ratePresence.has(presenceOutputToken), "数值 0 必须留有来源存在位")
	t.Logf("三输入：缺键 cacheRead=%.6g presence=%v；null cacheRead=%.6g presence=%v；零 output=%.6g presence=%v",
		ck.CacheReadInputTokenCost, ck.ratePresence.has(presenceCacheRead),
		tn.CacheReadInputTokenCost, tn.ratePresence.has(presenceCacheRead),
		tz.OutputCostPerToken, tz.ratePresence.has(presenceOutputToken))
}

func sfv(p *float64) float64 {
	if p == nil {
		return -1
	}
	return *p
}
