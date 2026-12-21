//go:build unit

package service

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

// newPlazaService 构造 ListGroups 测试用的 ModelPlazaService（不接计费服务：展示定价原样透传）。
func newPlazaService(channels []Channel, groups []Group, pricing *PricingService) *ModelPlazaService {
	repo := &mockChannelRepository{
		listAllFn: func(ctx context.Context) ([]Channel, error) { return channels, nil },
	}
	return NewModelPlazaService(repo, &stubGroupRepoForAvailable{activeGroups: groups}, pricing, nil, nil)
}

func plazaPricedChannel(id int64, name string, groupIDs []int64, platform string, models ...string) Channel {
	return Channel{
		ID:       id,
		Name:     name,
		Status:   StatusActive,
		GroupIDs: groupIDs,
		ModelPricing: []ChannelModelPricing{{
			Platform:    platform,
			Models:      models,
			BillingMode: BillingModeToken,
			InputPrice:  testPtrFloat64(3e-6),
			OutputPrice: testPtrFloat64(1.5e-5),
		}},
	}
}

func TestListPlazaGroups_GroupCentricAggregation(t *testing.T) {
	// 两个渠道挂同一分组:模型并入同一 PlazaGroup;无模型的分组不返回。
	channels := []Channel{
		plazaPricedChannel(1, "chA", []int64{10}, "anthropic", "claude-sonnet"),
		plazaPricedChannel(2, "chB", []int64{10}, "anthropic", "claude-opus"),
	}
	groups := []Group{
		{ID: 10, Name: "g-main", Description: "desc", Platform: "anthropic", RateMultiplier: 1},
		{ID: 20, Name: "g-empty", Platform: "anthropic", RateMultiplier: 0.5},
	}
	svc := newPlazaService(channels, groups, nil)
	out, err := svc.ListGroups(context.Background())
	require.NoError(t, err)
	require.Len(t, out, 1, "无模型的分组不应返回")
	require.Equal(t, int64(10), out[0].ID)
	require.Equal(t, "desc", out[0].Description)
	require.Len(t, out[0].Models, 2)
	// 组内模型按名称排序
	require.Equal(t, "claude-opus", out[0].Models[0].Name)
	require.Equal(t, "claude-sonnet", out[0].Models[1].Name)
}

func TestListPlazaGroups_Fable51HasNoImplicitReasoningMultiplier(t *testing.T) {
	ch := plazaPricedChannel(1, "ch", []int64{10}, "anthropic", "claude-fable-5-1")
	svc := newPlazaService([]Channel{ch}, []Group{{ID: 10, Platform: "anthropic"}}, nil)
	groups, err := svc.ListGroups(context.Background())
	require.NoError(t, err)
	require.Len(t, groups, 1)
	require.Len(t, groups[0].Models, 1)
	require.Empty(t, groups[0].Models[0].Pricing.ReasoningEffortMultipliers)
}

func TestListPlazaGroups_DedupFirstWinsWithPricingUpgrade(t *testing.T) {
	// 同名模型:先见者胜;仅当已存条目无定价而新条目有定价时升级替换。
	unpriced := Channel{
		ID: 1, Name: "alpha", Status: StatusActive, GroupIDs: []int64{10},
		// mapping-only → SupportedModels 产出无定价条目
		ModelMapping: map[string]map[string]string{
			"anthropic": {"claude-sonnet": "claude-sonnet"},
		},
	}
	priced := plazaPricedChannel(2, "beta", []int64{10}, "anthropic", "claude-sonnet")
	groups := []Group{{ID: 10, Name: "g", Platform: "anthropic", RateMultiplier: 1}}

	// alpha(无价)按名称序先于 beta(有价):先见者无价,应被有价条目升级。
	svc := newPlazaService([]Channel{priced, unpriced}, groups, nil)
	out, err := svc.ListGroups(context.Background())
	require.NoError(t, err)
	require.Len(t, out, 1)
	require.Len(t, out[0].Models, 1)
	require.NotNil(t, out[0].Models[0].Pricing, "无价条目应被有价条目升级")
	require.NotNil(t, out[0].Models[0].Pricing.InputPrice)
}

func TestListPlazaGroups_PlatformIsolation(t *testing.T) {
	// 渠道同时有 anthropic/openai 定价,anthropic 分组只应看到 anthropic 模型。
	ch := Channel{
		ID: 1, Name: "multi", Status: StatusActive, GroupIDs: []int64{10, 20},
		ModelPricing: []ChannelModelPricing{
			{Platform: "anthropic", Models: []string{"claude-sonnet"}, InputPrice: testPtrFloat64(3e-6)},
			{Platform: "openai", Models: []string{"gpt-5"}, InputPrice: testPtrFloat64(2e-6)},
		},
	}
	groups := []Group{
		{ID: 10, Name: "g-claude", Platform: "anthropic", RateMultiplier: 1},
		{ID: 20, Name: "g-gpt", Platform: "openai", RateMultiplier: 1},
	}
	svc := newPlazaService([]Channel{ch}, groups, nil)
	out, err := svc.ListGroups(context.Background())
	require.NoError(t, err)
	require.Len(t, out, 2)
	byName := map[string][]PlazaModel{}
	for _, g := range out {
		byName[g.Name] = g.Models
	}
	require.Len(t, byName["g-claude"], 1)
	require.Equal(t, "claude-sonnet", byName["g-claude"][0].Name)
	require.Len(t, byName["g-gpt"], 1)
	require.Equal(t, "gpt-5", byName["g-gpt"][0].Name)
}

func TestListPlazaGroups_CompositeIncludesConfiguredConcretePlatforms(t *testing.T) {
	anthropicPrice := 3e-6
	openAIPrice := 2e-6
	ch := Channel{
		ID: 1, Name: "multi", Status: StatusActive, GroupIDs: []int64{10},
		ModelPricing: []ChannelModelPricing{
			{Platform: PlatformAnthropic, Models: []string{"shared-model"}, InputPrice: &anthropicPrice},
			{Platform: PlatformOpenAI, Models: []string{"shared-model"}, InputPrice: &openAIPrice},
			{Platform: "", Models: []string{"empty-platform"}},
			{Platform: PlatformComposite, Models: []string{"nested-composite"}},
			{Platform: "unknown-platform", Models: []string{"unknown-platform"}},
		},
	}
	groups := []Group{{ID: 10, Name: "composite", Platform: PlatformComposite, RateMultiplier: 1}}

	out, err := newPlazaService([]Channel{ch}, groups, nil).ListGroups(context.Background())

	require.NoError(t, err)
	require.Len(t, out, 1)
	require.Len(t, out[0].Models, 2, "only concrete platforms are included and same-named models remain distinct")
	require.Equal(t, PlatformAnthropic, out[0].Models[0].Platform)
	require.Equal(t, PlatformOpenAI, out[0].Models[1].Platform)
	require.InDelta(t, anthropicPrice, *out[0].Models[0].Pricing.InputPrice, 1e-12)
	require.InDelta(t, openAIPrice, *out[0].Models[1].Pricing.InputPrice, 1e-12)
}

func TestListPlazaGroups_CompositeAndOrdinaryGroupsDoNotLeakPlatforms(t *testing.T) {
	ch := Channel{
		ID: 1, Name: "multi", Status: StatusActive, GroupIDs: []int64{10, 20},
		ModelPricing: []ChannelModelPricing{
			{Platform: PlatformAnthropic, Models: []string{"claude-sonnet"}, InputPrice: testPtrFloat64(3e-6)},
			{Platform: PlatformOpenAI, Models: []string{"gpt-5"}, InputPrice: testPtrFloat64(2e-6)},
		},
	}
	groups := []Group{
		{ID: 10, Name: "anthropic-only", Platform: PlatformAnthropic, RateMultiplier: 1},
		{ID: 20, Name: "composite", Platform: PlatformComposite, RateMultiplier: 1},
	}

	out, err := newPlazaService([]Channel{ch}, groups, nil).ListGroups(context.Background())

	require.NoError(t, err)
	require.Len(t, out, 2)
	byName := map[string]PlazaGroup{}
	for _, group := range out {
		byName[group.Name] = group
	}
	require.Len(t, byName["anthropic-only"].Models, 1)
	require.Equal(t, []PlazaModel{{
		Name: "claude-sonnet", Platform: PlatformAnthropic, Pricing: byName["anthropic-only"].Models[0].Pricing,
	}}, byName["anthropic-only"].Models)
	require.Len(t, byName["composite"].Models, 2)
	require.Equal(t, []string{"claude-sonnet", "gpt-5"}, []string{
		byName["composite"].Models[0].Name,
		byName["composite"].Models[1].Name,
	})
	require.Equal(t, []string{PlatformAnthropic, PlatformOpenAI}, []string{
		byName["composite"].Models[0].Platform,
		byName["composite"].Models[1].Platform,
	})
}

func TestListPlazaGroups_InactiveChannelSkipped(t *testing.T) {
	inactive := plazaPricedChannel(1, "off", []int64{10}, "anthropic", "claude-sonnet")
	inactive.Status = "inactive"
	groups := []Group{{ID: 10, Name: "g", Platform: "anthropic", RateMultiplier: 1}}
	svc := newPlazaService([]Channel{inactive}, groups, nil)
	out, err := svc.ListGroups(context.Background())
	require.NoError(t, err)
	require.Empty(t, out)
}

func TestListPlazaGroups_SortedByRateMultiplierAsc(t *testing.T) {
	channels := []Channel{
		plazaPricedChannel(1, "ch", []int64{10, 20, 30}, "anthropic", "claude-sonnet"),
	}
	groups := []Group{
		{ID: 10, Name: "b-standard", Platform: "anthropic", RateMultiplier: 1},
		{ID: 20, Name: "a-standard", Platform: "anthropic", RateMultiplier: 1},
		{ID: 30, Name: "cheap", Platform: "anthropic", RateMultiplier: 0.5},
	}
	svc := newPlazaService(channels, groups, nil)
	out, err := svc.ListGroups(context.Background())
	require.NoError(t, err)
	require.Len(t, out, 3)
	require.Equal(t, "cheap", out[0].Name, "倍率低者在前")
	require.Equal(t, "a-standard", out[1].Name, "同倍率按名称")
	require.Equal(t, "b-standard", out[2].Name)
}

func TestListPlazaGroups_OfficialPricingFill(t *testing.T) {
	pricingSvc := newStubPricingServiceFromMap(map[string]*LiteLLMModelPricing{
		"claude-sonnet": {
			Mode:                                "chat",
			InputCostPerToken:                   3e-6,
			OutputCostPerToken:                  1.5e-5,
			CacheCreationInputTokenCost:         3.75e-6,
			CacheCreationInputTokenCostAbove1hr: 6e-6,
			CacheReadInputTokenCost:             3e-7,
		},
		"token-absent": {Mode: "image_generation", TokenPricingAbsent: true, OutputCostPerImage: 0.04},
	})
	channels := []Channel{
		plazaPricedChannel(1, "ch", []int64{10}, "anthropic", "claude-sonnet", "unknown-model", "token-absent"),
	}
	groups := []Group{{ID: 10, Name: "g", Platform: "anthropic", RateMultiplier: 1}}
	svc := newPlazaService(channels, groups, pricingSvc)
	// 官方价与计费同源：需要计费服务与解析器（官方参考不查渠道，解析器无需渠道服务）。
	svc.billingService = NewBillingService(&config.Config{}, pricingSvc)
	svc.resolver = NewModelPricingResolver(nil, svc.billingService)
	out, err := svc.ListGroups(context.Background())
	require.NoError(t, err)
	require.Len(t, out, 1)
	require.Len(t, out[0].Models, 3)

	byName := map[string]PlazaModel{}
	for _, m := range out[0].Models {
		byName[m.Name] = m
	}
	// 命中:填充完整官方价(含 1h 缓存写入)
	official := byName["claude-sonnet"].OfficialPricing
	require.NotNil(t, official)
	require.InDelta(t, 3e-6, *official.InputPrice, 1e-12)
	require.InDelta(t, 6e-6, *official.CacheWrite1hPrice, 1e-12)
	require.InDelta(t, 3e-7, *official.CacheReadPrice, 1e-12)
	// 未命中:nil(GetModelPricing 的 claude 系列模糊匹配对非 claude 名不生效)
	require.Nil(t, byName["unknown-model"].OfficialPricing)
	// TokenPricingAbsent 条目不作为官方 token 价展示
	require.Nil(t, byName["token-absent"].OfficialPricing)
}

func TestListPlazaGroups_GroupImagePriceOverridesChannelPricing(t *testing.T) {
	// 图片计费模型:档位价按实收口径合成(分组图片价 > 渠道档位价 > 渠道默认按次价),
	// 分组独立倍率字段透传;未配图片价的分组保持渠道定价原样。
	perReq := 0.2
	tier4K := 0.3
	imgPrice := 0.02
	channels := []Channel{{
		ID: 1, Name: "img-ch", Status: StatusActive, GroupIDs: []int64{10, 20},
		ModelPricing: []ChannelModelPricing{{
			Platform:        "openai",
			Models:          []string{"gpt-image-2"},
			BillingMode:     BillingModeImage,
			PerRequestPrice: &perReq,
			Intervals:       []PricingInterval{{TierLabel: "4K", PerRequestPrice: &tier4K}},
		}},
	}}
	groups := []Group{
		{ID: 10, Name: "g-media", Platform: "openai", RateMultiplier: 1,
			ImagePrice1K: &imgPrice, ImageRateIndependent: true, ImageRateMultiplier: 1,
			VideoRateIndependent: true, VideoRateMultiplier: 0.7},
		{ID: 20, Name: "g-plain", Platform: "openai", RateMultiplier: 0.1},
	}
	svc := newPlazaService(channels, groups, nil)
	out, err := svc.ListGroups(context.Background())
	require.NoError(t, err)
	require.Len(t, out, 2)
	byName := map[string]PlazaGroup{}
	for _, g := range out {
		byName[g.Name] = g
	}

	media := byName["g-media"]
	require.True(t, media.ImageRateIndependent)
	require.True(t, media.VideoRateIndependent)
	require.InDelta(t, 0.7, media.VideoRateMultiplier, 1e-9)
	require.InDelta(t, 1.0, media.ImageRateMultiplier, 1e-9)
	require.Len(t, media.Models, 1)
	p := media.Models[0].Pricing
	require.NotNil(t, p)
	require.Len(t, p.Intervals, 3)
	tierPrices := map[string]float64{}
	for _, iv := range p.Intervals {
		require.NotNil(t, iv.PerRequestPrice)
		tierPrices[iv.TierLabel] = *iv.PerRequestPrice
	}
	require.InDelta(t, 0.02, tierPrices["1K"], 1e-9, "1K 用分组图片价")
	require.InDelta(t, 0.2, tierPrices["2K"], 1e-9, "2K 分组未配,回落渠道默认按次价")
	require.InDelta(t, 0.3, tierPrices["4K"], 1e-9, "4K 分组未配,回落渠道档位价")

	plain := byName["g-plain"]
	require.False(t, plain.ImageRateIndependent)
	require.False(t, plain.VideoRateIndependent)
	require.Len(t, plain.Models, 1)
	pp := plain.Models[0].Pricing
	require.NotNil(t, pp)
	require.Len(t, pp.Intervals, 1, "未配分组图片价:渠道定价原样")
	require.InDelta(t, 0.2, *pp.PerRequestPrice, 1e-9)

	// 合成为克隆,渠道原始定价不被修改
	require.Len(t, channels[0].ModelPricing[0].Intervals, 1)
}

func TestListPlazaGroups_GroupModelImagePricingWinsOverGroupImageTiers(t *testing.T) {
	groupImage1K, groupImage2K, groupImage4K := 0.05, 0.055, 0.06
	model1K, model2K, model4K := 0.05, 0.075, 0.1
	channels := []Channel{{
		ID: 1, Name: "img-ch", Status: StatusActive, GroupIDs: []int64{10},
		ModelPricing: []ChannelModelPricing{{
			Platform:        "openai",
			Models:          []string{"yeahzi-image"},
			BillingMode:     BillingModeImage,
			PerRequestPrice: testPtrFloat64(0.2),
		}},
	}}
	groups := []Group{{
		ID: 10, Name: "g", Platform: "openai", RateMultiplier: 1,
		ImagePrice1K: &groupImage1K, ImagePrice2K: &groupImage2K, ImagePrice4K: &groupImage4K,
		ModelPricing: []ChannelModelPricing{{
			Platform:        "openai",
			Models:          []string{"yeahzi-image"},
			BillingMode:     BillingModeImage,
			PerRequestPrice: testPtrFloat64(0.1),
			Intervals: []PricingInterval{
				{TierLabel: "1K", PerRequestPrice: &model1K},
				{TierLabel: "2K", PerRequestPrice: &model2K},
				{TierLabel: "4K", PerRequestPrice: &model4K},
			},
		}},
	}}

	out, err := newPlazaService(channels, groups, nil).ListGroups(context.Background())
	require.NoError(t, err)
	require.Len(t, out, 1)
	require.Len(t, out[0].Models, 1)
	p := out[0].Models[0].Pricing
	require.Equal(t, BillingModeImage, p.BillingMode)
	require.Len(t, p.Intervals, 3)
	tierPrices := map[string]float64{}
	for _, iv := range p.Intervals {
		require.NotNil(t, iv.PerRequestPrice)
		tierPrices[iv.TierLabel] = *iv.PerRequestPrice
	}
	require.InDelta(t, 0.05, tierPrices["1K"], 1e-9)
	require.InDelta(t, 0.075, tierPrices["2K"], 1e-9)
	require.InDelta(t, 0.1, tierPrices["4K"], 1e-9)
}

func TestListPlazaGroups_GroupModelFlatImagePriceWinsOverGroupImageTiers(t *testing.T) {
	groupPrice := 0.2
	channels := []Channel{{
		ID: 1, Name: "img-ch", Status: StatusActive, GroupIDs: []int64{10},
		ModelPricing: []ChannelModelPricing{{
			Platform: "openai", Models: []string{"gemini-3.1-flash-lite-image"},
			BillingMode: BillingModeImage, PerRequestPrice: testPtrFloat64(0.2),
		}},
	}}
	groups := []Group{{
		ID: 10, Name: "g", Platform: "openai", RateMultiplier: 1,
		ImagePrice1K: &groupPrice,
		ModelPricing: []ChannelModelPricing{{
			Platform: "openai", Models: []string{"gemini-3.1-flash-lite-image"},
			BillingMode: BillingModeImage, PerRequestPrice: testPtrFloat64(0.1),
		}},
	}}

	out, err := newPlazaService(channels, groups, nil).ListGroups(context.Background())
	require.NoError(t, err)
	require.Len(t, out, 1)
	p := out[0].Models[0].Pricing
	require.Equal(t, BillingModeImage, p.BillingMode)
	require.NotNil(t, p.PerRequestPrice)
	require.InDelta(t, 0.1, *p.PerRequestPrice, 1e-9)
	require.Empty(t, p.Intervals, "模型级固定价不应被分组图片档位覆盖")
}

func TestListPlazaGroups_GroupImagePriceIgnoredForNonImageModes(t *testing.T) {
	// token 模式定价不受分组图片价影响。
	imgPrice := 0.02
	channels := []Channel{plazaPricedChannel(1, "ch", []int64{10}, "openai", "gpt-5")}
	groups := []Group{{ID: 10, Name: "g", Platform: "openai", RateMultiplier: 1, ImagePrice1K: &imgPrice}}
	svc := newPlazaService(channels, groups, nil)
	out, err := svc.ListGroups(context.Background())
	require.NoError(t, err)
	require.Len(t, out, 1)
	p := out[0].Models[0].Pricing
	require.NotNil(t, p)
	require.Empty(t, p.Intervals)
	require.NotNil(t, p.InputPrice)
	require.Nil(t, p.PerRequestPrice)
}

func TestListPlazaGroups_Image8KTierShownOnlyWhenExplicitlyPriced(t *testing.T) {
	p1K, p2K, p4K, p8K := 0.03, 0.05, 0.11, 0.34
	ch8K := 0.35

	t.Run("hides 8K when neither group nor channel configures 8K", func(t *testing.T) {
		channels := []Channel{{
			ID: 1, Name: "img-ch", Status: StatusActive, GroupIDs: []int64{10},
			ModelPricing: []ChannelModelPricing{{
				Platform:        PlatformGemini,
				Models:          []string{"gemini-3-pro-image"},
				BillingMode:     BillingModeImage,
				PerRequestPrice: testPtrFloat64(0.134),
			}},
		}}
		groups := []Group{{
			ID: 10, Name: "g", Platform: PlatformGemini, RateMultiplier: 1,
			ImagePrice1K: &p1K, ImagePrice2K: &p2K, ImagePrice4K: &p4K,
		}}

		out, err := newPlazaService(channels, groups, nil).ListGroups(context.Background())
		require.NoError(t, err)
		require.Len(t, out, 1)
		p := out[0].Models[0].Pricing
		require.Len(t, p.Intervals, 3)
		labels := []string{p.Intervals[0].TierLabel, p.Intervals[1].TierLabel, p.Intervals[2].TierLabel}
		require.Equal(t, []string{"1K", "2K", "4K"}, labels)
	})

	t.Run("shows 8K when group configures ImagePrice8K", func(t *testing.T) {
		channels := []Channel{{
			ID: 1, Name: "img-ch", Status: StatusActive, GroupIDs: []int64{10},
			ModelPricing: []ChannelModelPricing{{
				Platform:        PlatformGemini,
				Models:          []string{"gemini-nano-banana-3"},
				BillingMode:     BillingModeImage,
				PerRequestPrice: testPtrFloat64(0.05),
			}},
		}}
		groups := []Group{{
			ID: 10, Name: "g", Platform: PlatformGemini, RateMultiplier: 1,
			ImagePrice1K: &p1K, ImagePrice2K: &p2K, ImagePrice4K: &p4K, ImagePrice8K: &p8K,
		}}

		out, err := newPlazaService(channels, groups, nil).ListGroups(context.Background())
		require.NoError(t, err)
		p := out[0].Models[0].Pricing
		require.Len(t, p.Intervals, 4)
		require.Equal(t, "8K", p.Intervals[3].TierLabel)
		require.InDelta(t, 0.34, *p.Intervals[3].PerRequestPrice, 1e-9)
	})

	t.Run("shows channel 8K when channel interval configures 8K and group overrides it when set", func(t *testing.T) {
		channels := []Channel{{
			ID: 1, Name: "img-ch", Status: StatusActive, GroupIDs: []int64{10, 11},
			ModelPricing: []ChannelModelPricing{{
				Platform:        PlatformGemini,
				Models:          []string{"gemini-nano-banana-3"},
				BillingMode:     BillingModeImage,
				PerRequestPrice: testPtrFloat64(0.05),
				Intervals: []PricingInterval{
					{TierLabel: "8K", PerRequestPrice: &ch8K},
				},
			}},
		}}
		groups := []Group{
			{ID: 10, Name: "g-channel-8k", Platform: PlatformGemini, RateMultiplier: 1, ImagePrice1K: &p1K},
			{ID: 11, Name: "g-group-8k", Platform: PlatformGemini, RateMultiplier: 1, ImagePrice1K: &p1K, ImagePrice8K: &p8K},
		}

		out, err := newPlazaService(channels, groups, nil).ListGroups(context.Background())
		require.NoError(t, err)
		require.Len(t, out, 2)
		byName := map[string]*ChannelModelPricing{}
		for _, g := range out {
			byName[g.Name] = g.Models[0].Pricing
		}
		require.Len(t, byName["g-channel-8k"].Intervals, 4)
		require.Equal(t, "8K", byName["g-channel-8k"].Intervals[3].TierLabel)
		require.InDelta(t, 0.35, *byName["g-channel-8k"].Intervals[3].PerRequestPrice, 1e-9)

		require.Len(t, byName["g-group-8k"].Intervals, 4)
		require.Equal(t, "8K", byName["g-group-8k"].Intervals[3].TierLabel)
		require.InDelta(t, 0.34, *byName["g-group-8k"].Intervals[3].PerRequestPrice, 1e-9)
	})
}

func TestListPlazaGroups_RepoErrorsPropagate(t *testing.T) {
	sentinel := errors.New("boom")
	repo := &mockChannelRepository{
		listAllFn: func(ctx context.Context) ([]Channel, error) { return nil, sentinel },
	}
	svc := NewModelPlazaService(repo, &stubGroupRepoForAvailable{}, nil, nil, nil)
	out, err := svc.ListGroups(context.Background())
	require.Nil(t, out)
	require.ErrorIs(t, err, sentinel)

	svc2 := NewModelPlazaService(
		&mockChannelRepository{listAllFn: func(ctx context.Context) ([]Channel, error) { return nil, nil }},
		&stubGroupRepoForAvailable{listActiveErr: sentinel},
		nil, nil, nil,
	)
	out2, err2 := svc2.ListGroups(context.Background())
	require.Nil(t, out2)
	require.ErrorIs(t, err2, sentinel)
}

// newPlazaServiceWithBilling 构造接入计费服务与解析器的广场服务：解析器的渠道服务与广场共用同一份渠道数据。
func newPlazaServiceWithBilling(channels []Channel, groups []Group, groupPlatforms map[int64]string, catalog *PricingService) *ModelPlazaService {
	repo := &mockChannelRepository{
		listAllFn: func(ctx context.Context) ([]Channel, error) { return channels, nil },
		getGroupPlatformsFn: func(ctx context.Context, _ []int64) (map[int64]string, error) {
			return groupPlatforms, nil
		},
	}
	cs := NewChannelService(repo, nil, nil, nil, nil)
	bs := NewBillingService(&config.Config{}, catalog)
	return NewModelPlazaService(repo, &stubGroupRepoForAvailable{activeGroups: groups}, catalog, bs, NewModelPricingResolver(cs, bs))
}

func plazaModelsByName(models []PlazaModel) map[string]PlazaModel {
	out := make(map[string]PlazaModel, len(models))
	for _, m := range models {
		out[m.Name] = m
	}
	return out
}

func TestListGroups_TokenLadderFollowsGroupToggle(t *testing.T) {
	// 同一渠道挂开启/关闭阶梯的两个分组：实付档位随分组开关，官方阶梯不受影响。
	channels := []Channel{{
		ID: 1, Name: "ch", Status: StatusActive, GroupIDs: []int64{10, 20},
		ModelPricing: []ChannelModelPricing{{Platform: PlatformOpenAI, Models: []string{"gpt-5.4"}, BillingMode: BillingModeToken}},
	}}
	groups := []Group{
		{ID: 10, Name: "on", Platform: PlatformOpenAI, RateMultiplier: 1, LongContextPricingEnabled: true},
		{ID: 20, Name: "off", Platform: PlatformOpenAI, RateMultiplier: 2, LongContextPricingEnabled: false},
	}
	svc := newPlazaServiceWithBilling(channels, groups, map[int64]string{10: PlatformOpenAI, 20: PlatformOpenAI},
		newStubPricingServiceFromJSON(t, openAILadderCatalogJSON))
	out, err := svc.ListGroups(context.Background())
	require.NoError(t, err)
	require.Len(t, out, 2)

	on, off := out[0], out[1]
	require.True(t, on.LongContextPricingEnabled)
	require.False(t, off.LongContextPricingEnabled)

	onModel := on.Models[0]
	require.Equal(t, ContextPricingBasisWholeRequest, onModel.LongContextBasis)
	require.Len(t, onModel.Pricing.Intervals, 2)
	require.Equal(t, "≤272K", onModel.Pricing.Intervals[0].TierLabel)
	require.Equal(t, ">272K", onModel.Pricing.Intervals[1].TierLabel)
	require.InDelta(t, 2.5e-6, *onModel.Pricing.InputPrice, 1e-15)
	require.InDelta(t, 5e-6, *onModel.Pricing.Intervals[1].InputPrice, 1e-15)
	require.InDelta(t, 22.5e-6, *onModel.Pricing.Intervals[1].OutputPrice, 1e-15)
	require.InDelta(t, 5e-6, *onModel.Pricing.Intervals[1].CacheWritePrice, 1e-15)
	require.InDelta(t, 0.5e-6, *onModel.Pricing.Intervals[1].CacheReadPrice, 1e-15)

	offModel := off.Models[0]
	require.Empty(t, offModel.LongContextBasis)
	require.Empty(t, offModel.Pricing.Intervals)
	require.InDelta(t, 2.5e-6, *offModel.Pricing.InputPrice, 1e-15)

	for _, m := range []PlazaModel{onModel, offModel} {
		require.NotNil(t, m.OfficialPricing)
		require.Len(t, m.OfficialPricing.Intervals, 2, "官方阶梯不受分组开关影响")
		require.InDelta(t, 5e-6, *m.OfficialPricing.Intervals[1].InputPrice, 1e-15)
		require.InDelta(t, 2.5e-6, *m.OfficialPricing.InputPrice, 1e-15)
	}
}

func TestListGroups_GeminiCatalogLadderShownWholeRequest(t *testing.T) {
	channels := []Channel{{
		ID: 1, Name: "ch", Status: StatusActive, GroupIDs: []int64{10},
		ModelMapping: map[string]map[string]string{PlatformGemini: {"gemini-2.5-pro": "gemini-2.5-pro"}},
	}}
	groups := []Group{{ID: 10, Name: "g", Platform: PlatformGemini, RateMultiplier: 1, LongContextPricingEnabled: true}}
	svc := newPlazaServiceWithBilling(channels, groups, map[int64]string{10: PlatformGemini},
		newStubPricingServiceFromJSON(t, geminiLadderCatalogJSON))
	out, err := svc.ListGroups(context.Background())
	require.NoError(t, err)
	require.Len(t, out, 1)
	m := out[0].Models[0]
	require.Equal(t, ContextPricingBasisWholeRequest, m.LongContextBasis)
	require.Len(t, m.Pricing.Intervals, 2)
	require.Equal(t, "≤200K", m.Pricing.Intervals[0].TierLabel)
	require.Equal(t, ">200K", m.Pricing.Intervals[1].TierLabel)
	require.InDelta(t, 2.5e-6, *m.Pricing.Intervals[1].InputPrice, 1e-15)
	require.InDelta(t, 15e-6, *m.Pricing.Intervals[1].OutputPrice, 1e-15)
	// 官方参考价与实付同源：都来自目录数据的阶梯字段
	require.NotNil(t, m.OfficialPricing)
	require.Len(t, m.OfficialPricing.Intervals, 2)
}

func TestListGroups_GroupTokenCardOverridesChannelPricing(t *testing.T) {
	channels := []Channel{plazaPricedChannel(1, "ch", []int64{10}, PlatformAnthropic, "claude-sonnet-4")}
	groups := []Group{{
		ID: 10, Name: "g", Platform: PlatformAnthropic, RateMultiplier: 1, LongContextPricingEnabled: true,
		ModelPricing: []ChannelModelPricing{{Models: []string{"claude-sonnet-*"}, BillingMode: BillingModeToken, InputPrice: testPtrFloat64(1e-6)}},
	}}
	svc := newPlazaServiceWithBilling(channels, groups, map[int64]string{10: PlatformAnthropic}, nil)
	out, err := svc.ListGroups(context.Background())
	require.NoError(t, err)
	m := out[0].Models[0]
	require.InDelta(t, 1e-6, *m.Pricing.InputPrice, 1e-15, "分组价卡优先于渠道平价")
	require.InDelta(t, 15e-6, *m.Pricing.OutputPrice, 1e-15, "卡未配置的项回落目录价")
	require.Empty(t, m.Pricing.Intervals)
}

func TestListGroups_ImageModelKeepsTierSynthesisWithBilling(t *testing.T) {
	channels := []Channel{{
		ID: 1, Name: "ch", Status: StatusActive, GroupIDs: []int64{10},
		ModelPricing: []ChannelModelPricing{{
			Platform: PlatformOpenAI, Models: []string{"gpt-image-2"}, BillingMode: BillingModeImage,
			PerRequestPrice: testPtrFloat64(0.04),
		}},
	}}
	groups := []Group{{
		ID: 10, Name: "g", Platform: PlatformOpenAI, RateMultiplier: 1, LongContextPricingEnabled: true,
		ImagePrice1K: testPtrFloat64(0.02),
	}}
	svc := newPlazaServiceWithBilling(channels, groups, map[int64]string{10: PlatformOpenAI}, nil)
	out, err := svc.ListGroups(context.Background())
	require.NoError(t, err)
	m := out[0].Models[0]
	require.Equal(t, BillingModeImage, m.Pricing.BillingMode)
	require.Empty(t, m.LongContextBasis)
	require.Len(t, m.Pricing.Intervals, 3)
	require.InDelta(t, 0.02, *m.Pricing.Intervals[0].PerRequestPrice, 1e-12)
	require.InDelta(t, 0.04, *m.Pricing.Intervals[1].PerRequestPrice, 1e-12)
}

func TestListGroups_CatalogMissingStillShowsChannelFlatPricing(t *testing.T) {
	// 目录查不到的模型：计费按渠道平价（未配置项 $0），广场单档展示渠道平价，官方价为空。
	channels := []Channel{plazaPricedChannel(1, "ch", []int64{10}, PlatformAnthropic, "unknown-model-xyz")}
	groups := []Group{{ID: 10, Name: "g", Platform: PlatformAnthropic, RateMultiplier: 1, LongContextPricingEnabled: true}}
	svc := newPlazaServiceWithBilling(channels, groups, map[int64]string{10: PlatformAnthropic}, nil)
	out, err := svc.ListGroups(context.Background())
	require.NoError(t, err)
	m := out[0].Models[0]
	require.NotNil(t, m.Pricing)
	require.InDelta(t, 3e-6, *m.Pricing.InputPrice, 1e-15)
	require.Empty(t, m.Pricing.Intervals)
	require.Nil(t, m.Pricing.CacheWritePrice, "目录无价且渠道未配置 → 无价")
	require.Nil(t, m.OfficialPricing)
}

func TestListGroups_TimePricingPassthrough(t *testing.T) {
	channels := []Channel{{
		ID: 1, Name: "ch", Status: StatusActive, GroupIDs: []int64{10},
		ModelPricing: []ChannelModelPricing{{
			Platform: PlatformDeepseek, Models: []string{"deepseek-chat"}, BillingMode: BillingModeToken,
			InputPrice: testPtrFloat64(0.28e-6), OutputPrice: testPtrFloat64(0.42e-6),
			TimePricing: &ChannelTimePricing{Timezone: "Asia/Shanghai", Periods: []ChannelTimePricingPeriod{
				{StartTime: "00:30", EndTime: "08:30", Multiplier: 0.5},
			}},
		}},
	}}
	groups := []Group{{ID: 10, Name: "cn", Platform: PlatformDeepseek, RateMultiplier: 1, LongContextPricingEnabled: true}}
	svc := newPlazaServiceWithBilling(channels, groups, map[int64]string{10: PlatformDeepseek}, nil)
	out, err := svc.ListGroups(context.Background())
	require.NoError(t, err)
	m := out[0].Models[0]
	require.NotNil(t, m.TimePricing)
	require.Equal(t, "Asia/Shanghai", m.TimePricing.Timezone)
	require.Len(t, m.TimePricing.Periods, 1)
	require.InDelta(t, 0.5, m.TimePricing.Periods[0].Multiplier, 1e-12)
	// 展示单价为标准时段价
	require.InDelta(t, 0.28e-6, *m.Pricing.InputPrice, 1e-15)
}

// TestListPlazaGroups_GroupCardsBoundModelSet 钉死本次口径：白名单关闭时，
// 同一渠道绑定的多个分组各自展示「本分组可用模型」的并集（价卡 ∪ 渠道枚举），
// 不再被价卡裁剪，也互不影响。
//
// 白名单开关打开的分组走白名单优先（见 allowlist 系列用例），本用例只覆盖
// 白名单关闭的默认形态。
func TestListPlazaGroups_GroupCardsBoundModelSet(t *testing.T) {
	for _, switchOn := range []bool{true, false} {
		ch := Channel{
			ID: 1, Name: "shared", Status: StatusActive, GroupIDs: []int64{10, 20},
			ModelPricing: []ChannelModelPricing{{
				Platform:    PlatformOpenAI,
				Models:      []string{"gpt-6", "grok-4.7", "glm-5.3", "kimi-k3"},
				BillingMode: BillingModeToken,
				InputPrice:  testPtrFloat64(1e-6),
				OutputPrice: testPtrFloat64(2e-6),
			}},
		}
		cnGroup := Group{
			ID: 20, Name: "cn", Platform: PlatformOpenAI, RateMultiplier: 0.15,
			ModelPlazaEnabled: switchOn,
			ModelPricing: []ChannelModelPricing{{
				Platform:    PlatformOpenAI,
				Models:      []string{"glm-5.3", "kimi-k3"},
				BillingMode: BillingModeToken,
				InputPrice:  testPtrFloat64(0.1e-6),
				OutputPrice: testPtrFloat64(0.2e-6),
			}},
			// 白名单关闭：历史残留条目不再是裁剪依据。
			ModelAllowlist: GroupModelAllowlist{
				Enabled: false,
				Models:  []string{"glm-5.3", "kimi-k3"},
			},
		}
		usGroup := Group{
			ID: 10, Name: "us", Platform: PlatformOpenAI, RateMultiplier: 1,
			ModelPlazaEnabled: switchOn,
			ModelPricing: []ChannelModelPricing{{
				Platform:    PlatformOpenAI,
				Models:      []string{"gpt-6", "grok-4.7"},
				BillingMode: BillingModeToken,
				InputPrice:  testPtrFloat64(1e-6),
				OutputPrice: testPtrFloat64(2e-6),
			}},
		}

		svc := newPlazaService([]Channel{ch}, []Group{cnGroup, usGroup}, nil)
		out, err := svc.ListGroups(context.Background())
		require.NoError(t, err)

		got := map[string][]string{}
		for _, g := range out {
			names := make([]string, 0, len(g.Models))
			for _, m := range g.Models {
				names = append(names, m.Name)
			}
			got[g.Name] = names
		}

		// 价卡 ∪ 渠道枚举：两个分组都拿到渠道的四个模型，价卡声明的模型
		// （price 更优）也在其中，集合相同。
		require.ElementsMatch(t, []string{"gpt-6", "grok-4.7", "glm-5.3", "kimi-k3"}, got["cn"],
			"switch=%v: 白名单关闭时展示价卡 ∪ 渠道枚举", switchOn)
		require.ElementsMatch(t, []string{"gpt-6", "grok-4.7", "glm-5.3", "kimi-k3"}, got["us"],
			"switch=%v: 同一渠道绑定的分组各自并集", switchOn)
	}
}

// TestListPlazaGroups_AllowlistOnlyWhenNoCards 验证白名单在两种价卡形态下的行为：
// 白名单开启时它就是权威清单，价卡与渠道枚举多出来的模型都被收敛掉；
// 没有价卡的分组也不会因为「没定价」而从广场消失。
func TestListPlazaGroups_AllowlistOnlyWhenNoCards(t *testing.T) {
	channels := []Channel{{
		ID: 1, Name: "ch", Status: StatusActive, GroupIDs: []int64{10, 20},
		ModelPricing: []ChannelModelPricing{{
			Platform: PlatformOpenAI, Models: []string{"gpt-6"},
			BillingMode: BillingModeToken, InputPrice: testPtrFloat64(1e-6),
		}},
	}}
	groups := []Group{
		{
			// 有价卡：白名单里的 other-model 不得出现。
			ID: 10, Name: "priced", Platform: PlatformOpenAI, RateMultiplier: 1,
			ModelPlazaEnabled: true,
			ModelPricing: []ChannelModelPricing{{
				Platform: PlatformOpenAI, Models: []string{"gpt-6"},
				BillingMode: BillingModeToken, InputPrice: testPtrFloat64(1e-6),
			}},
			ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: []string{"other-model"}},
		},
		{
			// 无价卡：白名单是唯一声明，应保留，避免分组从广场消失。
			ID: 20, Name: "unpriced", Platform: PlatformOpenAI, RateMultiplier: 2,
			ModelPlazaEnabled: true,
			ModelAllowlist:    GroupModelAllowlist{Enabled: true, Models: []string{"only-model"}},
		},
	}

	out, err := newPlazaService(channels, groups, nil).ListGroups(context.Background())
	require.NoError(t, err)
	require.Len(t, out, 2)

	for _, g := range out {
		names := make([]string, 0, len(g.Models))
		for _, m := range g.Models {
			names = append(names, m.Name)
		}
		switch g.Name {
		case "priced":
			// 白名单是售卖清单：other-model 没配价也要展示，价卡里的 gpt-6
			// 因为不在白名单里而被收敛掉。
			require.ElementsMatch(t, []string{"other-model"}, names,
				"白名单开启时以白名单为准，价卡外的模型不展示")
		case "unpriced":
			require.ElementsMatch(t, []string{"only-model"}, names,
				"白名单开启时渠道枚举的多余模型一并收敛掉")
		}
	}
}

// TestListPlazaGroups_AllowlistFiltersCards 钉死本次口径：白名单开启时
// 价卡里有、但没勾选的模型不展示（Grok Ultra 只勾 4 个，grok-4.3 不显示）。
func TestListPlazaGroups_AllowlistFiltersCards(t *testing.T) {
	channels := []Channel{{
		ID: 1, Name: "grok", Status: StatusActive, GroupIDs: []int64{17},
		ModelPricing: []ChannelModelPricing{{
			Platform:    PlatformGrok,
			Models:      []string{"grok-4.3", "grok-4.5", "grok-4.6", "grok-4.7", "grok-4.7-build-fast"},
			BillingMode: BillingModeToken, InputPrice: testPtrFloat64(2e-6),
		}},
	}}
	groups := []Group{{
		ID: 17, Name: "Grok Ultra", Platform: PlatformGrok, RateMultiplier: 1,
		ModelPlazaEnabled: true,
		ModelPricing: []ChannelModelPricing{{
			Platform:    PlatformGrok,
			Models:      []string{"grok-4.3", "grok-4.5", "grok-4.6", "grok-4.7", "grok-4.7-build-fast"},
			BillingMode: BillingModeToken, InputPrice: testPtrFloat64(1e-6),
		}},
		ModelAllowlist: GroupModelAllowlist{
			Enabled: true,
			Models:  []string{"grok-4.5", "grok-4.6", "grok-4.7", "grok-4.7-build-fast"},
		},
	}}

	out, err := newPlazaService(channels, groups, nil).ListGroups(context.Background())
	require.NoError(t, err)
	require.Len(t, out, 1)

	names := make([]string, 0, len(out[0].Models))
	for _, m := range out[0].Models {
		names = append(names, m.Name)
	}
	require.ElementsMatch(t, []string{"grok-4.5", "grok-4.6", "grok-4.7", "grok-4.7-build-fast"}, names,
		"只展示白名单勾选的模型，未勾选的 grok-4.3 不得出现")
}

// TestListPlazaGroups_AllowlistWildcardStillFilters 确认通配白名单同样生效：
// claude-* 只放行 claude 系，价卡里的其它模型被收敛掉。
func TestListPlazaGroups_AllowlistWildcardStillFilters(t *testing.T) {
	channels := []Channel{{
		ID: 1, Name: "mix", Status: StatusActive, GroupIDs: []int64{5},
		ModelPricing: []ChannelModelPricing{{
			Platform: PlatformAnthropic, Models: []string{"claude-opus-5", "gpt-6"},
			BillingMode: BillingModeToken, InputPrice: testPtrFloat64(1e-6),
		}},
	}}
	groups := []Group{{
		ID: 5, Name: "Claude", Platform: PlatformAnthropic, RateMultiplier: 1,
		ModelPlazaEnabled: true,
		ModelAllowlist:    GroupModelAllowlist{Enabled: true, Models: []string{"claude-*"}},
	}}

	out, err := newPlazaService(channels, groups, nil).ListGroups(context.Background())
	require.NoError(t, err)
	require.Len(t, out, 1)
	names := make([]string, 0, len(out[0].Models))
	for _, m := range out[0].Models {
		names = append(names, m.Name)
	}
	require.Equal(t, []string{"claude-opus-5"}, names, "通配白名单只放行匹配的模型")
}

// 白名单字面收敛：准入语义会把 claude-opus-5-5-thinking 归一化成
// claude-opus-5-5 而放行，展示层必须只认字面——白名单里没写 -thinking 变体，
// 它就不能出现在广场上。生产分组 140 / 5 / 129 / 144 就是靠这条收敛，
// 否则白名单开启分组的展示数会超过白名单条目数。
func TestListPlazaGroupsAllowlistPrunesThinkingVariants(t *testing.T) {
	channels := []Channel{{
		ID: 1, Name: "claude", Status: StatusActive, GroupIDs: []int64{140},
		ModelPricing: []ChannelModelPricing{{
			Platform: PlatformAnthropic,
			Models: []string{
				"claude-opus-5-5", "claude-opus-5-5-thinking",
				"claude-sonnet-5-5", "claude-sonnet-5-5-thinking",
			},
			BillingMode: BillingModeToken,
			InputPrice:  testPtrFloat64(1e-6),
		}},
	}}
	groups := []Group{{
		ID: 140, Name: "Claude_Cursor", Platform: PlatformAnthropic, RateMultiplier: 1,
		ModelPlazaEnabled: true,
		ModelAllowlist:    GroupModelAllowlist{Enabled: true, Models: []string{"claude-opus-5-5", "claude-sonnet-5-5"}},
	}}

	out, err := newPlazaService(channels, groups, nil).ListGroups(context.Background())
	require.NoError(t, err)
	require.Len(t, out, 1)
	names := make([]string, 0, len(out[0].Models))
	for _, m := range out[0].Models {
		names = append(names, m.Name)
	}
	require.ElementsMatch(t, []string{"claude-opus-5-5", "claude-sonnet-5-5"}, names,
		"白名单开启时展示集合必须等于白名单条目，-thinking 变体不得被准入归一化放行")
}

// 白名单字面收敛对通配同样生效：claude-* 放行所有 claude 系（含 -thinking），
// 因为通配条目本身就覆盖了它们。
func TestListPlazaGroupsAllowlistWildcardKeepsThinkingVariants(t *testing.T) {
	channels := []Channel{{
		ID: 1, Name: "claude", Status: StatusActive, GroupIDs: []int64{140},
		ModelPricing: []ChannelModelPricing{{
			Platform:    PlatformAnthropic,
			Models:      []string{"claude-opus-5-5", "claude-opus-5-5-thinking"},
			BillingMode: BillingModeToken, InputPrice: testPtrFloat64(1e-6),
		}},
	}}
	groups := []Group{{
		ID: 140, Name: "Claude_Cursor", Platform: PlatformAnthropic, RateMultiplier: 1,
		ModelPlazaEnabled: true,
		ModelAllowlist:    GroupModelAllowlist{Enabled: true, Models: []string{"claude-*"}},
	}}

	out, err := newPlazaService(channels, groups, nil).ListGroups(context.Background())
	require.NoError(t, err)
	require.Len(t, out, 1)
	require.Len(t, out[0].Models, 2, "通配条目覆盖的变体必须保留")
}

// DeepSeek 工具 SKU 不受白名单裁剪：deepseek-tools-* 不是对话模型，
// 永远不在白名单里，必须在白名单收敛之后追加。生产分组 133 白名单 4 条
// 但展示 9 条（4 个对话模型 + 5 个工具 SKU），改动前后一致。
func TestListPlazaGroupsDeepSeekToolSKUsSurviveAllowlist(t *testing.T) {
	groups := []Group{{
		ID: 133, Name: "DeepSeek", Platform: PlatformDeepseek, RateMultiplier: 1,
		ModelPlazaEnabled: true,
		ModelAllowlist: GroupModelAllowlist{
			Enabled: true,
			Models:  []string{"deepseek-chat", "deepseek-reasoner"},
		},
	}}
	channels := []Channel{plazaPricedChannel(1, "ds", []int64{133}, PlatformDeepseek, "deepseek-chat", "deepseek-reasoner")}

	out, err := newPlazaService(channels, groups, nil).ListGroups(context.Background())
	require.NoError(t, err)
	require.Len(t, out, 1)

	names := make([]string, 0, len(out[0].Models))
	for _, m := range out[0].Models {
		names = append(names, m.Name)
	}
	require.Contains(t, names, "deepseek-chat")
	require.Contains(t, names, "deepseek-reasoner")
	for _, tool := range []string{"deepseek-tools-search", "deepseek-tools-fetch", "deepseek-tools-ocr", "deepseek-tools-asr", "deepseek-tools-tts"} {
		require.Contains(t, names, tool, "工具 SKU 必须在白名单收敛之后保留")
	}
	require.Len(t, names, 7, "2 个白名单对话模型 + 5 个工具 SKU")
}

func TestPlazaCacheWrite30mFromSchedule(t *testing.T) {
	// 整表没有 30m 价：保持缺项，不合成 0。
	require.Nil(t, plazaCacheWrite30mFromSchedule(nil))
	require.Nil(t, plazaCacheWrite30mFromSchedule(&ContextPricingSchedule{
		Tiers: []ContextPricingTier{{Input: testPtrFloat64(1e-6)}},
	}))

	// 基础档显式 0，次档独立价：逐档投影，显式 0 不被吞掉。
	zero, second := 0.0, 5e-6
	out := plazaCacheWrite30mFromSchedule(&ContextPricingSchedule{
		Tiers: []ContextPricingTier{{CacheWrite30m: &zero}, {CacheWrite30m: &second}},
	})
	require.NotNil(t, out)
	require.Equal(t, &zero, out.Base)
	require.Len(t, out.Intervals, 2)
	require.Equal(t, &zero, out.Intervals[0])
	require.Equal(t, &second, out.Intervals[1])

	// 单档：不产生阶梯投影。
	single := plazaCacheWrite30mFromSchedule(&ContextPricingSchedule{
		Tiers: []ContextPricingTier{{CacheWrite30m: &zero}},
	})
	require.NotNil(t, single)
	require.Equal(t, &zero, single.Base)
	require.Nil(t, single.Intervals)

	// 首档缺项但后档有价：结构保留，首档仍为 nil（缺项不补）。
	mixed := plazaCacheWrite30mFromSchedule(&ContextPricingSchedule{
		Tiers: []ContextPricingTier{{CacheWrite30m: nil}, {CacheWrite30m: &second}},
	})
	require.NotNil(t, mixed)
	require.Nil(t, mixed.Base)
	require.Equal(t, &second, mixed.Intervals[1])
}

func TestListPlazaGroups_QwenConcreteCardsWithWildcardAllowlist(t *testing.T) {
	channels := []Channel{plazaPricedChannel(1, "qwen", []int64{10}, PlatformQwen, "qwen3-max", "other-model")}
	groups := []Group{{
		ID: 10, Name: "qwen-cny", Platform: PlatformQwen, RateMultiplier: 1, ModelPlazaEnabled: true,
		ModelPricing: []ChannelModelPricing{{
			Platform: PlatformQwen, Models: []string{"qwen3-max", "qwen3-coder-plus"}, BillingMode: BillingModeToken,
			InputPrice: testPtrFloat64(0.8e-6), OutputPrice: testPtrFloat64(3.2e-6),
		}},
		ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: []string{"qwen*"}},
	}}

	out, err := newPlazaService(channels, groups, nil).ListGroups(context.Background())
	require.NoError(t, err)
	require.Len(t, out, 1)
	require.Equal(t, PlatformQwen, out[0].Platform)
	require.Len(t, out[0].Models, 2)

	models := plazaModelsByName(out[0].Models)
	require.Contains(t, models, "qwen3-max")
	require.Contains(t, models, "qwen3-coder-plus")
	for _, model := range models {
		require.Equal(t, PlatformQwen, model.Platform)
		require.NotNil(t, model.Pricing)
		require.Equal(t, testPtrFloat64(0.8e-6), model.Pricing.InputPrice)
		require.Equal(t, testPtrFloat64(3.2e-6), model.Pricing.OutputPrice)
	}
}

func TestListPlazaGroups_QwenCNYCatalogReferenceIsSeparateFromSellingPrice(t *testing.T) {
	const model = "qwen3-max"
	channels := []Channel{plazaPricedChannel(1, "qwen", []int64{10}, PlatformQwen, model)}
	groups := []Group{{
		ID: 10, Name: "qwen-cny", Platform: PlatformQwen, RateMultiplier: 1, ModelPlazaEnabled: true,
		ModelPricing: []ChannelModelPricing{{
			Platform: PlatformQwen, Models: []string{model}, BillingMode: BillingModeToken,
			InputPrice: testPtrFloat64(0.8e-6), OutputPrice: testPtrFloat64(3.2e-6),
		}},
	}}
	row, err := priceSyncRender(nil, &PriceSyncQuote{
		Model: model, Provider: "alibaba-cn", Currency: "CNY", BillingMode: string(BillingModeToken),
		Rates: map[string]float64{"input_cost_per_token": 0.359e-6, "output_cost_per_token": 1.434e-6},
	}, nil, true)
	require.NoError(t, err)
	body, err := json.Marshal(map[string]json.RawMessage{model: row})
	require.NoError(t, err)
	catalog := newStubPricingServiceFromJSON(t, string(body))
	loaded := catalog.exactCatalogRow(model)
	require.NotNil(t, loaded)
	require.True(t, loaded.CNYOfficial)

	out, err := newPlazaServiceWithBilling(channels, groups, map[int64]string{10: PlatformQwen}, catalog).ListGroups(context.Background())
	require.NoError(t, err)
	require.Len(t, out, 1)
	require.Len(t, out[0].Models, 1)
	m := out[0].Models[0]
	require.Equal(t, model, m.Name)
	require.Equal(t, PlatformQwen, m.Platform)
	require.NotNil(t, m.Pricing)
	require.NotNil(t, m.Pricing.InputPrice)
	require.NotNil(t, m.Pricing.OutputPrice)
	require.InDelta(t, 0.8e-6, *m.Pricing.InputPrice, 1e-15)
	require.InDelta(t, 3.2e-6, *m.Pricing.OutputPrice, 1e-15)
	require.NotNil(t, m.OfficialPricing)
	require.Equal(t, testPtrFloat64(0.359e-6), m.OfficialPricing.InputPrice)
	require.Equal(t, testPtrFloat64(1.434e-6), m.OfficialPricing.OutputPrice)
}

func TestListPlazaGroups_AllowlistWildcardWithoutPriceOrChannelIsOmitted(t *testing.T) {
	groups := []Group{{
		ID: 10, Name: "qwen-cny", Platform: PlatformQwen, RateMultiplier: 1, ModelPlazaEnabled: true,
		ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: []string{"qwen*"}},
	}}

	out, err := newPlazaService(nil, groups, nil).ListGroups(context.Background())
	require.NoError(t, err)
	require.Empty(t, out, "只有 wildcard 白名单、没有具体价卡或渠道模型时不展示通配字面量")
}
