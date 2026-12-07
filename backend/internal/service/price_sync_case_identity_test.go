package service

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

// 需求 A：模型身份大小写不敏感，展示/存储写法稳定。
//
// 这一组测试钉住三条彼此独立的行为，任何一条回退都会让运营按上游真实大小写
// （如 `MiniMax-M2.1`）配置的条目在生产上失效：
//   - 保存侧只去空白，不改写大小写（A1）；
//   - 重复判定按折叠键，错误点名两个原始写法（A2）；
//   - 删除名单大小写不敏感匹配（A3）。

func TestPriceSyncSettingsKeepsOperatorModelCase(t *testing.T) {
	svc, _ := newCNYSettingsService()
	ctx := context.Background()

	// 上游真实写法必须原样落库、原样回读。
	saved, err := svc.SetCNYOfficialPricingSettings(ctx, &CNYOfficialPricingSettings{
		Enabled: true,
		ManualOverrides: map[string]CNYOfficialManualPrice{
			"MiniMax-M2.1": {Input: 2, Output: 8},
		},
	})
	require.NoError(t, err)
	require.Contains(t, saved.ManualOverrides, "MiniMax-M2.1")
	require.NotContains(t, saved.ManualOverrides, "minimax-m2.1",
		"不得额外落一条小写键")
	require.Contains(t, string(mustPriceSyncJSON(t, saved)), `"MiniMax-M2.1"`,
		"落库 JSON 必须保留运营写法")
}

func TestPriceSyncSettingsRejectsCaseOnlyDuplicate(t *testing.T) {
	svc, _ := newCNYSettingsService()
	_, err := svc.SetCNYOfficialPricingSettings(context.Background(), &CNYOfficialPricingSettings{
		Enabled: true,
		ManualOverrides: map[string]CNYOfficialManualPrice{
			"MiniMax-M2.1": {Input: 2},
			"minimax-m2.1": {Input: 3},
		},
	})
	require.Error(t, err, "同一模型（大小写不敏感）只允许一个条目")
	require.Contains(t, err.Error(), "MiniMax-M2.1")
	require.Contains(t, err.Error(), "minimax-m2.1")
}

// TestPriceSyncDeletedOverridesMatchesCaseInsensitively A3：删除名单按折叠键匹配。
func TestPriceSyncDeletedOverridesMatchesCaseInsensitively(t *testing.T) {
	s, _ := publishFixture(t, &publishTestStore{})
	cfg := publishConfig(t, s)
	// 运营先按上游写法配一条手配价。
	cfg.ManualOverrides["MiniMax-M2.1"] = publishManual(t, `{"input":2,"output":8}`)
	cfg = publishSet(t, s, cfg)
	require.Contains(t, s.active.Models, "MiniMax-M2.1")

	// 删除时用另一种大小写：必须命中同一条。
	delete(cfg.ManualOverrides, "MiniMax-M2.1")
	saved, err := s.SavePublishedSettingsWithDeletions(context.Background(), cfg, []string{"minimax-m2.1"})
	require.NoError(t, err, "deleted_overrides 必须大小写不敏感匹配现有条目")
	require.NotContains(t, saved.ManualOverrides, "MiniMax-M2.1")
	require.NotContains(t, s.active.Models, "MiniMax-M2.1")
	require.NotContains(t, s.active.Entries, "MiniMax-M2.1")
}

// TestPriceSyncDeletedOverridesRejectsCaseOnlyOverlap A3：同键（大小写不同）仍报 400。
func TestPriceSyncDeletedOverridesRejectsCaseOnlyOverlap(t *testing.T) {
	s, _ := publishFixture(t, &publishTestStore{})
	cfg := publishConfig(t, s)
	cfg.ManualOverrides["MiniMax-M2.1"] = publishManual(t, `{"input":2,"output":8}`)
	_, err := s.SavePublishedSettingsWithDeletions(context.Background(), cfg, []string{"minimax-m2.1"})
	require.ErrorIs(t, err, ErrPriceSyncInvalid)
	require.Contains(t, err.Error(), "MiniMax-M2.1", "错误信息应点名 manual_overrides 里的原始写法")
}

// TestPriceSyncManualCaseRewriteRenamesRowInPlace A5：运营显式改写大小写 → 原地改名。
func TestPriceSyncManualCaseRewriteRenamesRowInPlace(t *testing.T) {
	s, _ := publishFixture(t, &publishTestStore{})
	cfg := publishConfig(t, s)
	// 先用全小写配置（历史上被强制小写的现场就是这样）。
	cfg.ManualOverrides["minimax-m2.1"] = publishManual(t, `{"input":2,"output":8}`)
	cfg = publishSet(t, s, cfg)
	beforeRow := string(s.active.Entries["minimax-m2.1"])
	require.NotEmpty(t, beforeRow)

	// 运营把写法改成上游真实大小写：同一行，只改显示名。
	delete(cfg.ManualOverrides, "minimax-m2.1")
	cfg.ManualOverrides["MiniMax-M2.1"] = publishManual(t, `{"input":2,"output":8}`)
	cfg = publishSet(t, s, cfg)

	require.Contains(t, s.active.Models, "MiniMax-M2.1", "应以运营写法存在")
	require.NotContains(t, s.active.Models, "minimax-m2.1",
		"不得留下仅大小写不同的第二行（A6）")
	require.JSONEq(t, beforeRow, string(s.active.Entries["MiniMax-M2.1"]),
		"原地改名，其余字段逐字节保留")
	require.Empty(t, priceSyncRevisionDuplicateIdentities(s.active),
		"发布数据里不得出现仅大小写不同的两行")
}

// TestPriceSyncCollectionCanonicalizesToRevisionSpelling A5/A6：
// 来源用另一种大小写更新已存在的行 → 更新同一行，不新建第二行。
func TestPriceSyncCollectionCanonicalizesToRevisionSpelling(t *testing.T) {
	s, billing := publishFixture(t, &publishTestStore{})
	// 报价是人民币口径，采集设置必须开启人民币策略，否则会被判「币种与策略不符」。
	cfg := publishConfig(t, s)
	cfg.Enabled = true
	publishSet(t, s, cfg)
	// 第一轮：修订将以混合写法存下这一行（历史版本按原始写法落库的现场）。
	publishSupply(s, publishQuote("MiniMax-M2.1", 26, 26, "verified-mixed-case"))
	_, err := s.Sync(context.Background())
	require.NoError(t, err)
	require.Contains(t, s.active.Models, "MiniMax-M2.1")
	require.NotEmpty(t, s.active.Models["MiniMax-M2.1"].Auto)

	// 第二轮：采集侧按折叠键（全小写）产出同一模型的新价。
	publishSupply(s, publishQuote("minimax-m2.1", 31, 31, "verified-lowercase"))
	_, err = s.Sync(context.Background())
	require.NoError(t, err)

	require.Contains(t, s.active.Models, "MiniMax-M2.1", "更新落到既有写法上")
	require.NotContains(t, s.active.Models, "minimax-m2.1",
		"不得新建仅大小写不同的第二行")
	require.Empty(t, priceSyncRevisionDuplicateIdentities(s.active))
	require.InDelta(t, 31.0, s.active.Models["MiniMax-M2.1"].Auto.Rates["output_cost_per_token"]*1e6, 1e-6,
		"新价必须写进同一行")
	// 计费侧：两种写法都命中同一行。
	for _, name := range []string{"MiniMax-M2.1", "minimax-m2.1"} {
		cost, costErr := billing.CalculateCost(name, UsageTokens{OutputTokens: 1_000_000}, 1)
		require.NoError(t, costErr, name)
		require.InDelta(t, 31.0, cost.ActualCost, 1e-9, name)
	}
}

// TestPricingLookupFoldsCaseForAllBillingModes A4：
// token / per_request / per_image / per_second 四种口径都要大小写不敏感命中同一行。
func TestPricingLookupFoldsCaseForAllBillingModes(t *testing.T) {
	cfg := &config.Config{}
	cfg.Pricing.DataDir = t.TempDir()
	cfg.Pricing.OverrideFile = filepath.Join(cfg.Pricing.DataDir, "projection.json")
	catalog := `{
		"Case-Token-Mix": {"input_cost_per_token": 0.000002, "output_cost_per_token": 0.000009},
		"Case-Request-Mix": {"cost_per_request": 0.42, "glory_billing_mode": "per_request"},
		"Case-Image-Mix": {"output_cost_per_image": 0.21, "glory_billing_mode": "per_image"},
		"Case-Second-Mix": {"cost_per_second": 0.031, "glory_billing_mode": "per_second"},
		"Twin-Model": {"cost_per_request": 1, "glory_billing_mode": "per_request"},
		"twin-model": {"cost_per_request": 2, "glory_billing_mode": "per_request"}
	}`
	catalogPath := filepath.Join(cfg.Pricing.DataDir, "model_pricing.json")
	require.NoError(t, os.WriteFile(catalogPath, []byte(catalog), 0o600))
	pricing := NewPricingService(cfg, nil)
	require.NoError(t, pricing.loadPricingData(catalogPath))
	require.NotEmpty(t, pricing.pricingFold, "折叠索引必须随目录一起建立")
	billing := NewBillingService(cfg, pricing)

	// token：两种写法同价。
	cost, err := billing.CalculateCost("Case-Token-Mix", UsageTokens{InputTokens: 1_000_000}, 1)
	require.NoError(t, err)
	require.InDelta(t, 2.0, cost.ActualCost, 1e-9)
	cost, err = billing.CalculateCost("case-token-mix", UsageTokens{InputTokens: 1_000_000}, 1)
	require.NoError(t, err)
	require.InDelta(t, 2.0, cost.ActualCost, 1e-9)

	// 三种按单位口径：exactCatalogUnit 只走 exactCatalogRow。
	for _, tc := range []struct {
		model string
		mode  BillingMode
		price float64
	}{
		{"Case-Request-Mix", BillingModePerRequest, 0.42},
		{"case-request-mix", BillingModePerRequest, 0.42},
		{"Case-Image-Mix", BillingModePerImage, 0.21},
		{"case-image-mix", BillingModePerImage, 0.21},
		{"Case-Second-Mix", BillingModePerSecond, 0.031},
		{"case-second-mix", BillingModePerSecond, 0.031},
	} {
		unit := billing.exactCatalogUnit(tc.model)
		require.NotNil(t, unit, "%s 必须命中目录行", tc.model)
		require.Equal(t, tc.mode, unit.Mode, tc.model)
		require.InDelta(t, tc.price, *unit.catalogUnitPrice, 1e-12, tc.model)
	}

	// 同一身份在目录里只剩一行（A6 / xiao 裁决 1）：目录层自己出现仅大小写不同的
	// 两行时，安装点折叠成唯一一行，两种写法都必须解析到**同一条**价格。
	// 胜出规则固定（带托管/显式计费模式的行优先，同级按字典序），不依赖 map 遍历
	// 顺序，也不允许「精确命中落到另一条竞争价格」。
	twinUpper := billing.exactCatalogUnit("Twin-Model")
	twinLower := billing.exactCatalogUnit("twin-model")
	require.NotNil(t, twinUpper)
	require.NotNil(t, twinLower)
	require.InDelta(t, *twinUpper.catalogUnitPrice, *twinLower.catalogUnitPrice, 1e-12,
		"同一身份的两种写法必须同价，不得各命中一条竞争目录行")
	require.InDelta(t, 1.0, *twinUpper.catalogUnitPrice, 1e-12, "折叠胜出者取字典序第一个（Twin-Model）")
}

func mustPriceSyncJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	return raw
}

// TestPriceSyncCaseOnlyRewriteIsNotAConflict 第 4 项：同一模型仅写法变化时，
// 已有有效报价按身份折叠后视为**同一行更新**，不得误判 conflict。
//
// 现场：运营保存时把手工卡从 `minimax-m2.1` 改成上游真实写法 `MiniMax-M2.1`
// （其余字段逐字节相同），自动报价仍在。旧行为会把它当成「旧写法条目被删 + 新写法
// 条目新增」，走到删除分支里与自动价较劲；要求是原地改名、只发一次成功修订。
func TestPriceSyncCaseOnlyRewriteIsNotAConflict(t *testing.T) {
	for _, prior := range []string{"minimax-m2.1", "MiniMax-M2.1"} {
		operator := "MiniMax-M2.1"
		if prior == operator {
			operator = "minimax-m2.1"
		}
		t.Run(prior+"->"+operator, func(t *testing.T) {
			s, billing := publishFixture(t, &publishTestStore{})
			cfg := publishConfig(t, s)
			cfg.Enabled = true
			// 先有一轮已验证的自动报价，行是有效状态。
			publishSet(t, s, cfg)
			publishSupply(s, publishQuote(prior, 26, 26, "verified-"+prior))
			_, err := s.Sync(context.Background())
			require.NoError(t, err)
			beforeAuto := s.active.Models[prior].Auto
			require.NotNil(t, beforeAuto, "前置：必须有已验证自动报价")

			// 运营加一条手配卡，再用另一种大小写改写它（同一身份、同一价格）。
			cfg = publishConfig(t, s)
			cfg.ManualOverrides[prior] = publishManual(t, `{"input":2,"output":8}`)
			cfg = publishSet(t, s, cfg)
			delete(cfg.ManualOverrides, prior)
			cfg.ManualOverrides[operator] = publishManual(t, `{"input":2,"output":8}`)
			saved, err := s.SavePublishedSettings(context.Background(), cfg)
			require.NoError(t, err, "仅改大小写不得判成冲突")
			require.NotEmpty(t, saved.Revision)

			// 同一行、以运营写法存在，自动报价原样保留。
			require.Contains(t, s.active.Models, operator)
			require.NotContains(t, s.active.Models, prior, "不得留下仅大小写不同的第二行")
			require.NotNil(t, s.active.Models[operator].Auto, "自动报价不得因为改名被清掉")
			require.Equal(t, beforeAuto.Rates, s.active.Models[operator].Auto.Rates)
			require.Empty(t, priceSyncRevisionDuplicateIdentities(s.active))
			// 计费：两种写法都命中同一行手配价。
			for _, name := range []string{prior, operator} {
				price, aerr := billing.CalculateCost(name, UsageTokens{InputTokens: 1_000_000}, 1)
				require.NoError(t, aerr, name)
				require.InDelta(t, 2.0, price.ActualCost, 1e-9, name)
			}
		})
	}
}

// TestPriceSyncKeyIndexPrefersOperatorSpelling 钉住写法优先级：运营手配写法最高。
func TestPriceSyncKeyIndexPrefersOperatorSpelling(t *testing.T) {
	h := &priceSyncRevision{
		Settings: CNYOfficialPricingSettings{ManualOverrides: map[string]CNYOfficialManualPrice{"MiniMax-M2.1": {Input: 1}}},
		Models:   map[string]*priceSyncModel{"minimax-m2.1": {}},
		Entries:  map[string]json.RawMessage{"minimax-m2.1": json.RawMessage(`{}`)},
	}
	index := priceSyncKeyIndex(h)
	// 修订里真实存在的写法精确命中，原样返回。
	require.Equal(t, "minimax-m2.1", index.canonical("minimax-m2.1"))
	// 同一身份的其它写法折叠到修订里那个写法（这里运营写法在 manual_overrides）。
	require.Equal(t, "MiniMax-M2.1", index.canonical("MINIMAX-M2.1"))
	// 不在修订里的名字按原样透传（自己就是新写法）。
	require.Equal(t, "New-Model", index.canonical("New-Model"))
}

// TestValidatePriceSyncRequestScopes B1：scope / models 二选一与去重上限。
func TestValidatePriceSyncRequestScopes(t *testing.T) {
	scope, models, err := validatePriceSyncRequest(&PriceSyncRequest{Scope: "site"})
	require.NoError(t, err)
	require.Equal(t, priceSyncScopeSite, scope)
	require.Empty(t, models)

	scope, models, err = validatePriceSyncRequest(&PriceSyncRequest{
		Models: []string{"MiniMax-M2.1", " minimax-m2.1 ", "", "GLM-5.3-Prime"},
	})
	require.NoError(t, err)
	require.Equal(t, priceSyncScopeModels, scope)
	require.Equal(t, []string{"GLM-5.3-Prime", "MiniMax-M2.1"}, models,
		"按大小写不敏感去重，保留首个原始写法")

	_, _, err = validatePriceSyncRequest(&PriceSyncRequest{Scope: "site", Models: []string{"a"}})
	require.ErrorIs(t, err, ErrPriceSyncScopeInvalid)
	require.Contains(t, err.Error(), "二选一")

	_, _, err = validatePriceSyncRequest(&PriceSyncRequest{})
	require.ErrorIs(t, err, ErrPriceSyncScopeInvalid)
	require.Contains(t, err.Error(), "必须提供")

	_, _, err = validatePriceSyncRequest(&PriceSyncRequest{Scope: "all"})
	require.ErrorIs(t, err, ErrPriceSyncScopeInvalid)
	require.Contains(t, err.Error(), "只支持")

	tooMany := make([]string, 0, priceSyncRequestModelLimit+1)
	for i := 0; i <= priceSyncRequestModelLimit; i++ {
		tooMany = append(tooMany, fmt.Sprintf("model-%03d", i))
	}
	_, _, err = validatePriceSyncRequest(&PriceSyncRequest{Models: tooMany})
	require.ErrorIs(t, err, ErrPriceSyncScopeInvalid)
	require.Contains(t, err.Error(), "上限")
}

// TestPriceSyncGuardRejectsConcurrentRun B7：同一时刻只允许一个同步在跑。
func TestPriceSyncGuardRejectsConcurrentRun(t *testing.T) {
	var guard priceSyncRunGuard
	require.True(t, guard.tryAcquire())
	require.False(t, guard.tryAcquire(), "已被占用时必须立刻失败，不排队")
	guard.release()
	require.True(t, guard.tryAcquire(), "释放后可以再次占用")
	guard.release()
}
