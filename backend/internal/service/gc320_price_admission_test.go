//go:build unit

package service

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/config"
)

func priceCheckPtr(v float64) *float64 { return &v }

// GC320E01：组卡自带完整 token 价、全局目录无该模型时仍可售；只有倍率型通配、
// 没有任何单价的「残缺卡」不得被凭空补完。
func TestGC320E01(t *testing.T) {
	bs := NewBillingService(&config.Config{}, newStubPricingServiceFromJSON(t, `{"unrelated-placeholder": {"litellm_provider": "acme", "mode": "chat", "input_cost_per_token": 1.0e-06, "output_cost_per_token": 2.0e-06}}`))
	resolver := NewModelPricingResolver(nil, bs)
	ctx := context.Background()

	complete := &Group{ID: 10, Platform: PlatformOpenAI, RateMultiplier: 1, ModelPricing: []ChannelModelPricing{{
		Models: []string{"solo-token-model"}, BillingMode: BillingModeToken,
		InputPrice: priceCheckPtr(2e-6), OutputPrice: priceCheckPtr(8e-6),
	}}}
	chk, err := CheckRequestPrice(ctx, resolver, bs, PriceCheckInput{
		Model: "solo-token-model", Group: complete,
		Tokens: UsageTokens{InputTokens: 1000, OutputTokens: 200},
	})
	require.NoError(t, err, "独立完整组卡必须可售")
	require.NotNil(t, chk)
	require.Equal(t, PricingSourceGroup, chk.Source)
	require.Equal(t, BillingModeToken, chk.Mode)

	// 残缺卡：只配了通配倍率，没有任何单价 → 不得当成已定价。
	incomplete := &Group{ID: 11, Platform: PlatformOpenAI, RateMultiplier: 1, ModelPricing: []ChannelModelPricing{{
		Models: []string{"*"}, BillingMode: BillingModeToken, FastMultiplier: priceCheckPtr(1.2),
	}}}
	_, err = CheckRequestPrice(ctx, resolver, bs, PriceCheckInput{
		Model: "unlisted-model", Group: incomplete, Tokens: UsageTokens{InputTokens: 10},
	})
	require.ErrorIs(t, err, ErrModelPricingUnavailable, "残缺卡不得凭空补完价格")
}

// GC320E02：按次固定单价不必伪造 token 价；准入与结算用同一身份同一金额。
func TestGC320E02(t *testing.T) {
	bs := NewBillingService(&config.Config{}, newStubPricingServiceFromJSON(t, `{"unrelated-placeholder": {"litellm_provider": "acme", "mode": "chat", "input_cost_per_token": 1.0e-06, "output_cost_per_token": 2.0e-06}}`))
	resolver := NewModelPricingResolver(nil, bs)
	ctx := context.Background()
	group := &Group{ID: 12, Platform: PlatformOpenAI, RateMultiplier: 1, ModelPricing: []ChannelModelPricing{{
		Models: []string{"solo-req-model"}, BillingMode: BillingModePerRequest,
		PerRequestPrice: priceCheckPtr(0.07),
	}}}

	chk, err := CheckRequestPrice(ctx, resolver, bs, PriceCheckInput{
		Model: "solo-req-model", Group: group, RequestCount: 1,
	})
	require.NoError(t, err, "固定按次单价无须 token 价即可售")
	require.Equal(t, BillingModePerRequest, chk.Mode)

	resolved := resolver.Resolve(ctx, PricingInput{Model: "solo-req-model", Group: group})
	cost, err := bs.CalculateCostUnified(CostInput{
		Ctx: ctx, Model: "solo-req-model", Group: group, GroupID: nil,
		Tokens: UsageTokens{InputTokens: 900}, RequestCount: 2,
		RateMultiplier: 1, Resolver: resolver, Resolved: resolved,
	})
	require.NoError(t, err)
	require.InDelta(t, 0.14, cost.TotalCost, 1e-10, "2 × 0.07")
	require.Equal(t, string(BillingModePerRequest), cost.BillingMode)
}

// GC320E03：显式 0 是「免费」，不是「缺失」；不得因此判为不可计价。
func TestGC320E03(t *testing.T) {
	catalog := `{
		"free-tier-model": {"litellm_provider": "openai", "mode": "chat",
			"input_cost_per_token": 0.0, "output_cost_per_token": 0.0}
	}`
	bs := NewBillingService(&config.Config{}, newStubPricingServiceFromJSON(t, catalog))
	resolver := NewModelPricingResolver(nil, bs)
	ctx := context.Background()

	chk, err := CheckRequestPrice(ctx, resolver, bs, PriceCheckInput{
		Model: "free-tier-model", Tokens: UsageTokens{InputTokens: 1000, OutputTokens: 200},
	})
	require.NoError(t, err, "显式 0 是已定价的免费档")
	require.NotNil(t, chk)

	cost, err := bs.CalculateCostUnified(CostInput{
		Ctx: ctx, Model: "free-tier-model",
		Tokens:         UsageTokens{InputTokens: 1000, OutputTokens: 200},
		RateMultiplier: 1, Resolver: resolver,
	})
	require.NoError(t, err)
	require.InDelta(t, 0.0, cost.TotalCost, 1e-12)
	require.NotEmpty(t, chk.Identity.SKU, "显式 0 也必须留下可追溯身份")
}

// GC320E04：准入判定的身份必须与实际扣费身份一致（同一行、同一来源）。
func TestGC320E04(t *testing.T) {
	catalog := `{
		"gpt-image-2": {"litellm_provider": "openai", "mode": "image_generation",
			"input_cost_per_token": 3.0e-06, "output_cost_per_token": 9.0e-06,
			"output_cost_per_image_token": 3.0e-05, "output_cost_per_image": 0.1}
	}`
	bs := NewBillingService(&config.Config{}, newStubPricingServiceFromJSON(t, catalog))
	resolver := NewModelPricingResolver(nil, bs)
	ctx := context.Background()

	chk, err := CheckRequestPrice(ctx, resolver, bs, PriceCheckInput{
		Model: "gpt-image-2", Tokens: UsageTokens{InputTokens: 1000, OutputTokens: 100},
	})
	require.NoError(t, err)
	require.NotEmpty(t, chk.Identity.SKU)

	cost, err := bs.CalculateCostUnified(CostInput{
		Ctx: ctx, Model: "gpt-image-2",
		Tokens:         UsageTokens{InputTokens: 1000, OutputTokens: 100},
		RateMultiplier: 1, Resolver: resolver,
	})
	require.NoError(t, err)
	require.Equal(t, chk.Identity, cost.priceBasis.Row, "准入身份与扣费身份必须是同一行")
	require.Equal(t, chk.Model, cost.priceBasis.Model)

	// 未授权型号：准入拒绝，且不产生任何部分金额。
	_, err = CheckRequestPrice(ctx, resolver, bs, PriceCheckInput{
		Model: "gpt-image-3", Tokens: UsageTokens{InputTokens: 1000},
	})
	require.ErrorIs(t, err, ErrModelPricingUnavailable)
	_, err = bs.CalculateCostUnified(CostInput{
		Ctx: ctx, Model: "gpt-image-3", Tokens: UsageTokens{InputTokens: 1000},
		RateMultiplier: 1, Resolver: resolver,
	})
	require.ErrorIs(t, err, ErrModelPricingUnavailable)
}

// GC320E05：可计价性判定不依赖余额在途预留开关，缺价一律在请求快照上拒绝，
// 并给出稳定的本地错误码 model_price_unavailable（不得触发自动换号）。
func TestGC320E05(t *testing.T) {
	bs := NewBillingService(&config.Config{}, newStubPricingServiceFromJSON(t, `{"unrelated-placeholder": {"litellm_provider": "acme", "mode": "chat", "input_cost_per_token": 1.0e-06, "output_cost_per_token": 2.0e-06}}`))
	resolver := NewModelPricingResolver(nil, bs)
	ctx := pinRequestCatalog(context.Background(), bs, nil, false)
	require.NotNil(t, RequestCatalogFromContext(ctx))

	for _, cfgReservation := range []bool{false, true} {
		cfg := &config.Config{}
		if cfgReservation {
			cfg.Billing.InflightReservation.Enabled = true
		}
		scoped := NewBillingService(cfg, bs.pricingService)
		_, err := CheckRequestPrice(ctx, resolver, scoped, PriceCheckInput{
			Model: "never-priced-model", Tokens: UsageTokens{InputTokens: 10},
		})
		require.ErrorIs(t, err, ErrModelPricingUnavailable,
			"预留开关=%v 时缺价仍必须拒绝", cfgReservation)
		var priceErr *PriceCheckError
		require.True(t, errors.As(err, &priceErr), "必须是可识别的本地缺价错误")
		require.Equal(t, "model_price_unavailable", priceErr.Code())
		require.Equal(t, "never-priced-model", priceErr.Model)
	}
}

// GC320E06：客户售价与上游报告成本分开——缺报告成本不影响客户可计价性，
// 缺客户价则拒绝且不按部分总和结算。
func TestGC320E06(t *testing.T) {
	catalog := `{
		"no-tariff-model": {"litellm_provider": "acme", "mode": "chat",
			"input_cost_per_token": 2.0e-06, "output_cost_per_token": 8.0e-06}
	}`
	bs := NewBillingService(&config.Config{}, newStubPricingServiceFromJSON(t, catalog))
	resolver := NewModelPricingResolver(nil, bs)
	ctx := context.Background()

	chk, err := CheckRequestPrice(ctx, resolver, bs, PriceCheckInput{
		Model: "no-tariff-model", Tokens: UsageTokens{InputTokens: 1000, OutputTokens: 200},
	})
	require.NoError(t, err, "上游未报告成本不影响客户售价")
	require.Nil(t, chk.Tariff, "无托管成本档即为「成本未知」，不是客户无价")

	cost, err := bs.CalculateCostUnified(CostInput{
		Ctx: ctx, Model: "no-tariff-model",
		Tokens:         UsageTokens{InputTokens: 1000, OutputTokens: 200},
		RateMultiplier: 1, Resolver: resolver,
	})
	require.NoError(t, err)
	require.InDelta(t, 1000*2e-6+200*8e-6, cost.TotalCost, 1e-10, "照常收取正确客户售价")

	// 只有图像 token 价、没有文本 token 价的条目不得按部分总和结算。
	partial := `{
		"img-only-model": {"litellm_provider": "acme", "mode": "image_generation",
			"output_cost_per_image_token": 3.0e-05}
	}`
	bs2 := NewBillingService(&config.Config{}, newStubPricingServiceFromJSON(t, partial))
	resolver2 := NewModelPricingResolver(nil, bs2)
	_, err = CheckRequestPrice(ctx, resolver2, bs2, PriceCheckInput{
		Model: "img-only-model", Tokens: UsageTokens{InputTokens: 1000},
	})
	require.ErrorIs(t, err, ErrModelPricingUnavailable, "缺文本 token 价不得按部分总和放行")
	cost, err = bs2.CalculateCostUnified(CostInput{
		Ctx: ctx, Model: "img-only-model", Tokens: UsageTokens{InputTokens: 1000},
		RateMultiplier: 1, Resolver: resolver2,
	})
	require.ErrorIs(t, err, ErrModelPricingUnavailable)
	require.Nil(t, cost, "拒绝时不得返回任何部分金额")
}

// GC320E07：CalculateCostUnified 的三条入口（无 resolver / 预解析 / 普通）同输入
// 同金额；不可计价时返回同一种缺价错误。
func TestGC320E07(t *testing.T) {
	catalog := `{
		"m1": {"litellm_provider": "acme", "mode": "chat",
			"input_cost_per_token": 2.0e-06, "output_cost_per_token": 8.0e-06}
	}`
	bs := NewBillingService(&config.Config{}, newStubPricingServiceFromJSON(t, catalog))
	resolver := NewModelPricingResolver(nil, bs)
	ctx := context.Background()
	tokens := UsageTokens{InputTokens: 1000, OutputTokens: 200}

	legacy, err := bs.CalculateCostUnified(CostInput{Ctx: ctx, Model: "m1", Tokens: tokens, RateMultiplier: 1})
	require.NoError(t, err, "无 resolver 走旧路径")
	normal, err := bs.CalculateCostUnified(CostInput{
		Ctx: ctx, Model: "m1", Tokens: tokens, RateMultiplier: 1, Resolver: resolver,
	})
	require.NoError(t, err)
	preResolved := resolver.Resolve(ctx, PricingInput{Model: "m1"})
	pre, err := bs.CalculateCostUnified(CostInput{
		Ctx: ctx, Model: "m1", Tokens: tokens, RateMultiplier: 1, Resolver: resolver, Resolved: preResolved,
	})
	require.NoError(t, err)
	require.InDelta(t, legacy.TotalCost, normal.TotalCost, 1e-12)
	require.InDelta(t, legacy.TotalCost, pre.TotalCost, 1e-12)
	require.InDelta(t, 1000*2e-6+200*8e-6, legacy.TotalCost, 1e-12)

	for name, input := range map[string]CostInput{
		"legacy": {Ctx: ctx, Model: "absent-model", Tokens: tokens, RateMultiplier: 1},
		"normal": {Ctx: ctx, Model: "absent-model", Tokens: tokens, RateMultiplier: 1, Resolver: resolver},
		"pre-parsed": {Ctx: ctx, Model: "absent-model", Tokens: tokens, RateMultiplier: 1, Resolver: resolver,
			Resolved: resolver.Resolve(ctx, PricingInput{Model: "absent-model"})},
	} {
		_, err := bs.CalculateCostUnified(input)
		require.ErrorIs(t, err, ErrModelPricingUnavailable, "入口 %s 必须返回同一种缺价错误", name)
	}

	// 按张/图像模式：分档卡缺请求档位时，准入与三条结算入口必须同错，
	// 不得出现「准入 model_price_unavailable、结算 0 元成功」的分叉。
	p1k := 0.04
	imgGroup := &Group{ID: 219, Platform: PlatformOpenAI, RateMultiplier: 1, ModelPricing: []ChannelModelPricing{{
		Models:          []string{"gpt-image-2"},
		BillingMode:     BillingModeImage,
		PerRequestPrice: nil,
		Intervals:       []PricingInterval{{TierLabel: "1K", PerRequestPrice: &p1k}},
	}}}
	_, err = CheckRequestPrice(ctx, resolver, bs, PriceCheckInput{
		Model: "gpt-image-2", Group: imgGroup, RequestCount: 1, SizeTier: "4K",
	})
	require.ErrorIs(t, err, ErrModelPricingUnavailable, "按张缺档准入必须拒绝")
	require.Contains(t, err.Error(), "size tier 4K rate missing")
	for _, res := range gc320CalculateEntries(ctx, bs, resolver, "gpt-image-2", imgGroup, "4K") {
		require.ErrorIsf(t, res.err, ErrModelPricingUnavailable, "按张缺档结算必须同错 %s", res)
		require.Nilf(t, res.cost, "按张缺档拒绝时不得返回金额 %s", res)
	}
}

// GC320E03b：分时/长上下文/缓存 TTL 边界的准入与结算必须同源取价，且不把显式 0
// 当成缺失；计量项需要而托管档未报价时进待核价证据路径，绝不按部分总和结算。
func TestGC320E03b(t *testing.T) {
	const windowed = `{"win-model":{
 "glory_price_source":{"currency":"CNY","provider":"deepseek"},"glory_billing_mode":"token","cny_official":true,
 "input_cost_per_token":2,"output_cost_per_token":3,"cache_read_input_token_cost":4,
 "glory_price_windows":[{"timezone":"Asia/Shanghai","weekdays":[1,2,3,4,5],"start":"09:00","end":"12:00",
 "rates":{"input_cost_per_token":7,"output_cost_per_token":0,"cache_read_input_token_cost":9}}]}}`
	bs := NewBillingService(&config.Config{}, newStubPricingServiceFromJSON(t, windowed))
	resolver := NewModelPricingResolver(nil, bs)
	tokens := UsageTokens{InputTokens: 2, OutputTokens: 3, CacheReadTokens: 1}
	for _, at := range []string{"2026-11-09T00:59:59Z", "2026-11-09T01:00:00Z", "2026-11-09T04:00:00Z"} {
		parsed, err := time.Parse(time.RFC3339, at)
		require.NoError(t, err)
		chk, err := CheckRequestPrice(context.Background(), resolver, bs, PriceCheckInput{
			Model: "win-model", Tokens: tokens, PricingAt: parsed,
		})
		require.NoError(t, err, "分时窗口两侧都必须可计价：%s", at)
		require.NotNil(t, chk.Tariff, "托管档必须带上阶梯/窗口身份")

		cost, err := bs.CalculateCostUnified(CostInput{
			Ctx: context.Background(), Model: "win-model", PricingAt: parsed,
			Tokens: tokens, RateMultiplier: 1, Resolver: resolver,
		})
		require.NoError(t, err)
		// 窗口内 output 显式 0 是免费，不是缺失：必须真的算出 0 而不是拒绝。
		if at == "2026-11-09T01:00:00Z" {
			require.InDelta(t, 0.0, cost.OutputCost, 1e-12, "窗口内显式 0 输出价必须生效")
			require.InDelta(t, 14+0+9, cost.TotalCost, 1e-12)
		}
	}

	// 需要缓存读价而托管档没有报该字段：进待核价证据路径，不按部分总和结算。
	const noCache = `{"win-model2":{
 "input_cost_per_token":2,"output_cost_per_token":3,
 "glory_price_tiers":[{"threshold":10,"rates":{"input_cost_per_token":5,"output_cost_per_token":6}}]}}`
	bs2 := NewBillingService(&config.Config{}, newStubPricingServiceFromJSON(t, noCache))
	resolver2 := NewModelPricingResolver(nil, bs2)
	_, err := bs2.CalculateCostUnified(CostInput{
		Ctx: context.Background(), Model: "win-model2",
		Tokens:         UsageTokens{InputTokens: 20, OutputTokens: 5, CacheReadTokens: 4},
		RateMultiplier: 1, Resolver: resolver2,
	})
	require.Error(t, err, "缺缓存读报价必须留证而不是部分结算")
	issue := &TariffPriceIssue{}
	require.ErrorAs(t, err, &issue)
	require.Contains(t, issue.Reason, "cache_read_input_token_cost")
}

// Malformed provider counters must never settle the remaining positive buckets.
func TestGC320E06InvalidProviderUsage(t *testing.T) {
	const model = "meter-control"
	cfg := &config.Config{}
	cfg.Default.RateMultiplier = 1
	billing := NewBillingService(cfg, newStubPricingServiceFromJSON(t, `{"meter-control":{"input_cost_per_token":0.000002,"output_cost_per_token":0.000008,"cache_read_input_token_cost":0.000001}}`))
	for _, tc := range []struct {
		name, body, reason string
	}{
		{"negative input", `{"prompt_tokens":-100,"completion_tokens":200,"total_tokens":100}`, "prompt_tokens"},
		{"negative output", `{"input_tokens":1000,"output_tokens":-100}`, "output_tokens"},
		{"negative cache", `{"prompt_tokens":1000,"completion_tokens":200,"prompt_tokens_details":{"cached_tokens":-100}}`, "cached_tokens"},
		{"cache exceeds input", `{"prompt_tokens":100,"completion_tokens":200,"prompt_tokens_details":{"cached_tokens":110}}`, "exceed"},
		{"explicit zero prompt with cache", `{"prompt_tokens":0,"completion_tokens":378,"prompt_tokens_details":{"cached_tokens":166}}`, "exceed"},
		{"explicit zero input with write", `{"input_tokens":0,"output_tokens":378,"input_tokens_details":{"cache_write_tokens":166}}`, "exceed"},
		{"combined cache exceeds input", `{"input_tokens":100,"output_tokens":200,"input_tokens_details":{"cache_write_tokens":50,"cached_tokens":60}}`, "exceed"},
		{"fractional count", `{"prompt_tokens":1.25,"completion_tokens":200}`, "prompt_tokens"},
		{"unrepresentable count", `{"prompt_tokens":2147483648,"completion_tokens":200}`, "prompt_tokens"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := &runtimeQAUsageAudit{}
			ledger := &openAIRecordUsageBillingRepoStub{result: &UsageBillingApplyResult{Applied: false}}
			s := &OpenAIGatewayService{cfg: cfg, billingService: billing, usageBillingRepo: ledger, usageLogRepo: logs, deferredService: &DeferredService{}}
			payload := `{"usage":` + tc.body + `}`
			usage, ok := extractOpenAIUsageFromJSONBytes([]byte(payload))
			require.True(t, ok)
			require.Equal(t, &usage, extractCCStreamUsage(payload))
			err := s.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
				Result: &OpenAIForwardResult{Model: model, RequestID: "unsettled-request", Usage: usage},
				User:   &User{ID: 1}, APIKey: &APIKey{ID: 2}, Account: &Account{ID: 3, Platform: PlatformOpenAI, Type: AccountTypeAPIKey},
			})
			require.Zero(t, ledger.calls)
			require.Zero(t, logs.calls)
			require.ErrorAs(t, err, new(*TariffPriceIssue))
			require.Len(t, logs.incidents, 1)
			event := logs.incidents[0]
			require.Equal(t, "tariff_unsettled", event.ErrorType)
			require.Equal(t, "unsettled-request", event.RequestID)
			require.Contains(t, event.ErrorMessage, tc.reason)
			var evidence tariffUsageEvidence
			require.NoError(t, json.Unmarshal([]byte(event.ErrorBody), &evidence))
			require.Equal(t, usage.InputTokens, evidence.Tokens.InputTokens)
			require.Equal(t, usage.OutputTokens, evidence.Tokens.OutputTokens)
			require.Equal(t, usage.CacheReadInputTokens, evidence.Tokens.CacheReadTokens)
		})
	}
}
