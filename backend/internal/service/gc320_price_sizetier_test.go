//go:build unit

package service

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/config"
)

// gc320EntryResult 是 CalculateCostUnified 一条入口的实测结果。
type gc320EntryResult struct {
	entry string
	cost  *CostBreakdown
	err   error
}

func (r gc320EntryResult) String() string {
	total := "nil"
	if r.cost != nil {
		total = fmt.Sprintf("%.6f", r.cost.TotalCost)
	}
	return fmt.Sprintf("%s: total=%s err=%v", r.entry, total, r.err)
}

// gc320CalculateEntries 用同一输入跑 CalculateCostUnified 的三条入口：普通 / 预解析 /
// 无 resolver。E07 要求三入口对同一请求给出同一结论（同金额，或同一种缺价错误）。
func gc320CalculateEntries(ctx context.Context, bs *BillingService, resolver *ModelPricingResolver, model string, group *Group, sizeTier string) []gc320EntryResult {
	pre := resolver.Resolve(ctx, PricingInput{Model: model, Group: group})
	inputs := []struct {
		entry string
		in    CostInput
	}{
		{"普通", CostInput{Ctx: ctx, Model: model, Group: group, RequestCount: 1, SizeTier: sizeTier, RateMultiplier: 1, Resolver: resolver}},
		{"预解析", CostInput{Ctx: ctx, Model: model, Group: group, RequestCount: 1, SizeTier: sizeTier, RateMultiplier: 1, Resolver: resolver, Resolved: pre}},
		{"无resolver", CostInput{Ctx: ctx, Model: model, Group: group, RequestCount: 1, SizeTier: sizeTier, RateMultiplier: 1}},
	}
	out := make([]gc320EntryResult, 0, len(inputs))
	for _, item := range inputs {
		cost, err := bs.CalculateCostUnified(item.in)
		out = append(out, gc320EntryResult{entry: item.entry, cost: cost, err: err})
	}
	return out
}

func gc320ImageGroup(id int64, intervals []PricingInterval, defaultPerRequest *float64) *Group {
	return &Group{ID: id, Platform: PlatformOpenAI, RateMultiplier: 1, ModelPricing: []ChannelModelPricing{{
		Models:          []string{"gpt-image-2"},
		BillingMode:     BillingModeImage,
		PerRequestPrice: defaultPerRequest,
		Intervals:       intervals,
	}}}
}

// GC320E02b：按档位的按张卡（Image 组）——请求点名的 SizeTier 在卡上没有报价，
// 且卡也没有默认按次价时，准入与结算必须给同一结论（model_price_unavailable），
// 不得准入拒绝而结算静默算 0；显式 0 档是免费档，不得被默认按次价顶掉。
func TestGC320E02b(t *testing.T) {
	bs := NewBillingService(&config.Config{}, &PricingService{pricingData: map[string]*LiteLLMModelPricing{}})
	resolver := NewModelPricingResolver(nil, bs)
	ctx := context.Background()

	p1k := 0.04
	p4k := 0.16
	pZero := 0.0
	pFlat := 0.05
	pDefault := 0.07

	// ---------- 正控 1：卡上有 4K 报价 → 准入通过，三入口结算 0.16 ----------
	priced := gc320ImageGroup(200, []PricingInterval{
		{TierLabel: "1K", PerRequestPrice: &p1k},
		{TierLabel: "4K", PerRequestPrice: &p4k},
	}, nil)
	chk, err := CheckRequestPrice(ctx, resolver, bs, PriceCheckInput{
		Model: "gpt-image-2", Group: priced, RequestCount: 1, SizeTier: "4K",
	})
	require.NoError(t, err, "有报价的档位必须可售")
	require.Equal(t, BillingModeImage, chk.Mode)
	for _, res := range gc320CalculateEntries(ctx, bs, resolver, "gpt-image-2", priced, "4K") {
		require.NoErrorf(t, res.err, "正控 4K 有价 %s", res)
		require.NotNilf(t, res.cost, "正控 4K 有价 %s", res)
		require.InDeltaf(t, 0.16, res.cost.TotalCost, 1e-12, "正控 4K 有价 %s", res)
	}

	// ---------- 负控：卡只有 1K 档、无默认按次价，请求 4K ----------
	// 准入与三条结算入口必须同为 ErrModelPricingUnavailable，且 reason 同源
	// （size tier 4K rate missing），不得返回任何 0 元“成功”结果。
	missing := gc320ImageGroup(201, []PricingInterval{{TierLabel: "1K", PerRequestPrice: &p1k}}, nil)
	_, err = CheckRequestPrice(ctx, resolver, bs, PriceCheckInput{
		Model: "gpt-image-2", Group: missing, RequestCount: 1, SizeTier: "4K",
	})
	require.Error(t, err, "缺档不得放行")
	require.ErrorIs(t, err, ErrModelPricingUnavailable)
	require.Contains(t, err.Error(), "size tier 4K rate missing")
	for _, res := range gc320CalculateEntries(ctx, bs, resolver, "gpt-image-2", missing, "4K") {
		require.Errorf(t, res.err, "缺档结算必须拒绝 %s", res)
		require.ErrorIsf(t, res.err, ErrModelPricingUnavailable, "缺档结算必须包 ErrModelPricingUnavailable %s", res)
		require.Containsf(t, res.err.Error(), "size tier 4K rate missing", "缺档 reason 与准入同源 %s", res)
		require.Nilf(t, res.cost, "拒绝时不得返回任何金额 %s", res)
	}

	// ---------- 负控：4K 显式 0 免费档 + 非零默认按次价（0.07）----------
	// 显式 0 是免费不是缺失：准入通过，三入口都是 0 元，不得被默认价顶成 0.07。
	freeTier := gc320ImageGroup(203, []PricingInterval{
		{TierLabel: "1K", PerRequestPrice: &p1k},
		{TierLabel: "4K", PerRequestPrice: &pZero},
	}, &pDefault)
	chkFree, err := CheckRequestPrice(ctx, resolver, bs, PriceCheckInput{
		Model: "gpt-image-2", Group: freeTier, RequestCount: 1, SizeTier: "4K",
	})
	require.NoError(t, err, "显式 0 免费档必须可售")
	require.NotNil(t, chkFree)
	for _, res := range gc320CalculateEntries(ctx, bs, resolver, "gpt-image-2", freeTier, "4K") {
		require.NoErrorf(t, res.err, "免费档不得报错 %s", res)
		require.NotNilf(t, res.cost, "免费档必须有结果 %s", res)
		require.InDeltaf(t, 0, res.cost.TotalCost, 1e-12, "显式 0 免费档不得落默认按次价 %s", res)
	}

	// ---------- 负控：分档卡缺 4K 档，即使卡上有默认按次价 0.07 也必须拒绝 ----------
	// 默认按次价只是「卡上没有分档」时的兜底；卡已按档报价时，未列的档不得用
	// 默认价顶替，否则 4K 请求会按 1K 卡的默认价静默成交。
	defaultedTiered := gc320ImageGroup(205, []PricingInterval{{TierLabel: "1K", PerRequestPrice: &p1k}}, &pDefault)
	_, err = CheckRequestPrice(ctx, resolver, bs, PriceCheckInput{
		Model: "gpt-image-2", Group: defaultedTiered, RequestCount: 1, SizeTier: "4K",
	})
	require.Error(t, err, "分档卡缺档不得用默认价顶替")
	require.ErrorIs(t, err, ErrModelPricingUnavailable)
	require.Contains(t, err.Error(), "size tier 4K rate missing")
	for _, res := range gc320CalculateEntries(ctx, bs, resolver, "gpt-image-2", defaultedTiered, "4K") {
		require.ErrorIsf(t, res.err, ErrModelPricingUnavailable, "分档卡缺档结算必须同错 %s", res)
		require.Nilf(t, res.cost, "拒绝时不得返回任何金额 %s", res)
	}

	// ---------- 正控 2：无分档卡 + 显式默认按次价 0.07（默认价兜底仍生效）----------
	defaultedFlat := gc320ImageGroup(206, nil, &pDefault)
	_, err = CheckRequestPrice(ctx, resolver, bs, PriceCheckInput{
		Model: "gpt-image-2", Group: defaultedFlat, RequestCount: 1, SizeTier: "4K",
	})
	require.NoError(t, err, "无分档卡按默认按次价可售")
	for _, res := range gc320CalculateEntries(ctx, bs, resolver, "gpt-image-2", defaultedFlat, "4K") {
		require.NoErrorf(t, res.err, "默认按次价兜底 %s", res)
		require.NotNilf(t, res.cost, "默认按次价兜底 %s", res)
		require.InDeltaf(t, 0.07, res.cost.TotalCost, 1e-12, "默认按次价兜底 %s", res)
	}

	// ---------- 负控：卡既无分档也无任何按次价，只有别的档位标签 ----------
	// （卡上有 4K 档、请求 2K；卡不是按 2K 报价的，必须拒绝）
	noMatch := gc320ImageGroup(207, []PricingInterval{{TierLabel: "4K", PerRequestPrice: &p4k}}, nil)
	_, err = CheckRequestPrice(ctx, resolver, bs, PriceCheckInput{
		Model: "gpt-image-2", Group: noMatch, RequestCount: 1, SizeTier: "2K",
	})
	require.ErrorIs(t, err, ErrModelPricingUnavailable, "卡上无 2K 档必须拒绝")
	require.Contains(t, err.Error(), "size tier 2K rate missing")
	for _, res := range gc320CalculateEntries(ctx, bs, resolver, "gpt-image-2", noMatch, "2K") {
		require.ErrorIsf(t, res.err, ErrModelPricingUnavailable, "2K 缺档结算必须同错 %s", res)
		require.Nilf(t, res.cost, "拒绝时不得返回任何金额 %s", res)
	}

	// ---------- 正控 3：无分档卡，固定按次价 0.05（既有行为不破坏）----------
	flat := gc320ImageGroup(202, nil, &pFlat)
	_, err = CheckRequestPrice(ctx, resolver, bs, PriceCheckInput{
		Model: "gpt-image-2", Group: flat, RequestCount: 1, SizeTier: "4K",
	})
	require.NoError(t, err, "无分档卡的固定按次价不得被新判定拦住")
	for _, res := range gc320CalculateEntries(ctx, bs, resolver, "gpt-image-2", flat, "4K") {
		require.NoErrorf(t, res.err, "固定按次价 %s", res)
		require.NotNilf(t, res.cost, "固定按次价 %s", res)
		require.InDeltaf(t, 0.05, res.cost.TotalCost, 1e-12, "固定按次价 %s", res)
	}

	// ---------- 正控 4：纯免费卡（默认按次价显式 0、无分档）----------
	pureFree := gc320ImageGroup(204, nil, &pZero)
	_, err = CheckRequestPrice(ctx, resolver, bs, PriceCheckInput{
		Model: "gpt-image-2", Group: pureFree, RequestCount: 1, SizeTier: "4K",
	})
	require.NoError(t, err, "默认按次价显式 0 的纯免费卡必须可售")
	for _, res := range gc320CalculateEntries(ctx, bs, resolver, "gpt-image-2", pureFree, "4K") {
		require.NoErrorf(t, res.err, "纯免费卡 %s", res)
		require.NotNilf(t, res.cost, "纯免费卡 %s", res)
		require.InDeltaf(t, 0, res.cost.TotalCost, 1e-12, "纯免费卡 %s", res)
	}
}
