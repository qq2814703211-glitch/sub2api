package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

// 需求 B：主动同步「指定模型 / 站内全部模型」。
//
// 三条关键约束，任何一条失守都会让按钮变成生产事故：
//   - B3 范围隔离：范围外模型的 Auto / Effective / Issue / entries 逐字段不改；
//   - B4 站内清单：渠道模型 ∪ ModelMapping 键 ∪ 已发布键；
//   - B5 无来源报价：允许保留该行、写明原因、不 withheld、不影响计费。

// manualSyncFixture 造一个可主动同步的服务：人民币策略开启、collector 可注入。
func manualSyncFixture(t *testing.T) (*ModelPricingSyncService, *BillingService, *PricingService) {
	t.Helper()
	c := &config.Config{}
	c.Pricing.DataDir = t.TempDir()
	c.Pricing.OverrideFile = filepath.Join(c.Pricing.DataDir, "projection.json")
	catalog := `{
		"MiniMax-M2.1": {"input_cost_per_token": 0.000002, "output_cost_per_token": 0.000009},
		"GLM-5.3-Prime": {"cost_per_request": 0.42, "glory_billing_mode": "per_request"},
		"control-sku": {"input_cost_per_token": 0.003}
	}`
	catalogPath := filepath.Join(c.Pricing.DataDir, "model_pricing.json")
	require.NoError(t, os.WriteFile(catalogPath, []byte(catalog), 0o600))
	p := NewPricingService(c, nil)
	require.NoError(t, p.loadPricingData(catalogPath))
	svc := NewModelPricingSyncService(&ModelPricingSyncConfig{
		OverrideFile:       c.Pricing.OverrideFile,
		LegacyOverrideFile: filepath.Join(c.Pricing.DataDir, "v1.json"),
		Store:              &publishTestStore{},
	}, p, nil, nil)
	return svc, NewBillingService(c, p), p
}

// syncSupply 注入一轮采集结果：quotes 是模型 → 输出价（元/百万 token）。
func syncSupply(s *ModelPricingSyncService, quotes map[string]float64) {
	s.cfg.Collector = func(context.Context, modelPricingSyncFetcher, string, *CNYOfficialPricingSettings) (PriceSyncCollection, error) {
		out := PriceSyncCollection{
			Quotes:       map[string]PriceSyncQuote{},
			NativeModels: map[string]bool{},
			Problems:     map[string]string{},
			SourceErrors: map[string]string{},
		}
		for model, price := range quotes {
			out.Quotes[model] = publishQuote(model, price, price, "verified-"+model)
			out.NativeModels[model] = true
		}
		return out, nil
	}
}

func enableCNY(t *testing.T, s *ModelPricingSyncService) {
	t.Helper()
	cfg := publishConfig(t, s)
	cfg.Enabled = true
	publishSet(t, s, cfg)
}

// TestSyncModelsSiteScopeLeavesOutOfScopeRowsUntouched B3 核心对照测试。
//
// 范围同步的关键不是「结果看起来对」，而是范围外那一行在同步前后**逐字段相等**。
// 这里同时钉住 models 与 entries 两份数据，以及计费侧读到的价格。
func TestSyncModelsSiteScopeLeavesOutOfScopeRowsUntouched(t *testing.T) {
	ctx := context.Background()
	s, billing, _ := manualSyncFixture(t)
	enableCNY(t, s)

	// 第一轮全量同步：让两个站内模型进修订。
	syncSupply(s, map[string]float64{"MiniMax-M2.1": 26, "GLM-5.3-Prime": 42})
	_, err := s.Sync(ctx)
	require.NoError(t, err)
	// 再加一个与采集无关的手工行作为范围外对照（运营手配，不受来源影响）。
	cfg := publishConfig(t, s)
	cfg.ManualOverrides["control-sku"] = publishManual(t, `{"input":3,"output":12}`)
	publishSet(t, s, cfg)

	outside := "control-sku"
	require.Contains(t, s.active.Models, outside, "对照行必须先存在")
	beforeModel := mustPriceSyncJSON(t, s.active.Models[outside])
	beforeEntry := append([]byte(nil), s.active.Entries[outside]...)
	beforeCost, err := billing.CalculateCost(outside, UsageTokens{InputTokens: 1_000_000}, 1)
	require.NoError(t, err)

	// 第二轮只同步 MiniMax：采集里完全没有 control-sku，也未给 GLM 报价。
	syncSupply(s, map[string]float64{"minimax-m2.1": 31})
	report, err := s.SyncModels(ctx, &PriceSyncRequest{Models: []string{"MiniMax-M2.1"}})
	require.NoError(t, err)
	require.Equal(t, priceSyncScopeModels, report.Scope)

	// 范围内：新价落到既有写法上（A5/A6）。
	require.InDelta(t, 31.0, s.active.Models["MiniMax-M2.1"].Auto.Rates["output_cost_per_token"]*1e6, 1e-6)

	// 范围外：逐字段相等，且没有被写成「缺少报价」。
	require.JSONEq(t, string(beforeModel), string(mustPriceSyncJSON(t, s.active.Models[outside])),
		"范围外模型的 Auto/Effective/Issue 必须逐字段相等")
	require.JSONEq(t, string(beforeEntry), string(s.active.Entries[outside]),
		"范围外模型的 entries 必须逐字段相等")
	require.Empty(t, s.active.Models[outside].Issue, "不得给范围外模型写缺价诊断")
	require.NotContains(t, s.active.CatalogWithheld, outside, "不得 withheld 范围外模型")
	afterCost, err := billing.CalculateCost(outside, UsageTokens{InputTokens: 1_000_000}, 1)
	require.NoError(t, err)
	require.InDelta(t, beforeCost.ActualCost, afterCost.ActualCost, 1e-12, "范围外计费不受影响")
}

// TestSyncModelsReportsPerModelResults B6：响应结构与 status 取值。
func TestSyncModelsReportsPerModelResults(t *testing.T) {
	ctx := context.Background()
	s, _, _ := manualSyncFixture(t)
	enableCNY(t, s)
	syncSupply(s, map[string]float64{"MiniMax-M2.1": 26})
	report, err := s.SyncModels(ctx, &PriceSyncRequest{Models: []string{"MiniMax-M2.1"}})
	require.NoError(t, err)
	require.NotEmpty(t, report.Revision)
	require.Equal(t, 1, report.ModelCount)
	require.Len(t, report.Results, 1)
	require.Equal(t, "MiniMax-M2.1", report.Results[0].Model)
	require.Equal(t, priceSyncStatusAdded, report.Results[0].Status)
	require.Equal(t, "CNY", report.Results[0].Currency)
	require.Equal(t, 1, report.Totals.Added)
	require.Equal(t, 0, report.Totals.Failed)

	// 同一份采集再跑一次：行内容不变 → unchanged，且不产生新修订。
	first := report.Revision
	report, err = s.SyncModels(ctx, &PriceSyncRequest{Models: []string{"minimax-m2.1"}})
	require.NoError(t, err)
	require.Equal(t, priceSyncStatusUnchanged, report.Results[0].Status)
	require.False(t, report.Changed)
	require.Equal(t, first, report.Revision, "无变化不产生新修订")
}

// TestSyncModelsKeepsSiteRowWhenNoSourceQuote B5：来源都没有报价的站内模型。
func TestSyncModelsKeepsSiteRowWhenNoSourceQuote(t *testing.T) {
	ctx := context.Background()
	s, billing, _ := manualSyncFixture(t)
	enableCNY(t, s)

	// 站内新上架的模型，所有来源都没有它的报价。
	syncSupply(s, map[string]float64{"MiniMax-M2.1": 26})
	report, err := s.SyncModels(ctx, &PriceSyncRequest{Models: []string{"brand-new-sku"}})
	require.NoError(t, err)
	require.Len(t, report.Results, 1)
	require.Equal(t, priceSyncStatusNoQuote, report.Results[0].Status)
	require.Equal(t, priceSyncMessageNoQuote, report.Results[0].Message)

	// 行被保留、写明原因、没有 Auto、没有被 withheld。
	row := s.active.Models["brand-new-sku"]
	require.NotNil(t, row, "无报价也允许新增该行")
	require.Nil(t, row.Auto)
	require.Equal(t, priceSyncMessageNoQuote, row.Issue)
	require.True(t, row.ScopeNoQuote)
	require.NotContains(t, s.active.CatalogWithheld, "brand-new-sku",
		"无报价的站内模型不得 withheld")

	// 不影响计费：该名字在目录里没有行，取价照旧失败而不是拿到别的价。
	_, err = billing.CalculateCost("brand-new-sku", UsageTokens{InputTokens: 1_000_000}, 1)
	require.Error(t, err, "无报价不应凭空产生价格")

	// 运营随后手工补价即可生效。
	cfg := publishConfig(t, s)
	cfg.ManualOverrides["brand-new-sku"] = publishManual(t, `{"input":5,"output":20}`)
	publishSet(t, s, cfg)
	cost, err := billing.CalculateCost("brand-new-sku", UsageTokens{InputTokens: 1_000_000}, 1)
	require.NoError(t, err)
	require.InDelta(t, 5.0, cost.ActualCost, 1e-9)

	// 下一轮有了可信报价：占位标记被清掉。
	syncSupply(s, map[string]float64{"brand-new-sku": 20})
	report, err = s.SyncModels(ctx, &PriceSyncRequest{Models: []string{"brand-new-sku"}})
	require.NoError(t, err)
	require.NotEqual(t, priceSyncStatusNoQuote, report.Results[0].Status)
	require.False(t, s.active.Models["brand-new-sku"].ScopeNoQuote)
}

// TestSiteModelNamesUnionsChannelsMappingsAndPublished B4：站内清单定义。
func TestSiteModelNamesUnionsChannelsMappingsAndPublished(t *testing.T) {
	ctx := context.Background()
	s, _, _ := manualSyncFixture(t)
	enableCNY(t, s)
	syncSupply(s, map[string]float64{"published-sku": 12})
	_, err := s.Sync(ctx)
	require.NoError(t, err)

	s.cfg.SiteModels = stubSiteModels{models: []string{
		"channel-sku", "Mapped-SKU", "Published-SKU", // Published-SKU 与已发布键同身份
	}}
	models, err := s.SiteModelNames(ctx)
	require.NoError(t, err)
	require.Contains(t, models, "channel-sku")
	require.Contains(t, models, "Mapped-SKU")
	require.Contains(t, models, "published-sku", "已发布键并入清单")
	// 大小写不敏感去重：只保留一个写法。
	count := 0
	for _, model := range models {
		if priceSyncFoldedModelKey(model) == "published-sku" {
			count++
		}
	}
	require.Equal(t, 1, count, "同一模型只出现一次")

	// 未注入 lister 时退化成只用已发布键，不能报错。
	s.cfg.SiteModels = nil
	models, err = s.SiteModelNames(ctx)
	require.NoError(t, err)
	require.Contains(t, models, "published-sku")
}

// stubSiteModels 是最小的站内清单替身（生产实现见 repository.ChannelSiteModelsProvider）。
type stubSiteModels struct{ models []string }

func (s stubSiteModels) SiteModels(context.Context, []string) ([]string, error) {
	return s.models, nil
}

// TestPriceSyncWithheldSurvivesCaseVariantManualSync 是 xiao 裁决第 2 项点名的回归：
// 已拒售型号（`qwen-flash`）在任何大小写写法、任何 scope 的「无报价」同步下都不得
// 恢复基础目录价计费。
//
// 三个维度都覆盖：
//   - 墓碑写法（小写 / 混合大小写）与请求写法（小写 / 混合 / 全大写）交叉；
//   - scope=site 与 scope=models 两条入口；
//   - 本轮来源完全没有该模型的报价（B5 的「来源未提供该模型报价」占位不能
//     被当成「解除拒售」）。
func TestPriceSyncWithheldSurvivesCaseVariantManualSync(t *testing.T) {
	for _, tombstone := range []string{"qwen-flash", "Qwen-Flash"} {
		for _, scope := range []string{"models", "site"} {
			t.Run(tombstone+"/"+scope, func(t *testing.T) {
				s, billing, p := manualSyncFixture(t)
				enableCNY(t, s)
				// 基础目录里有一条同身份的小写行（真实目录的写法）：这正是必须被
				// 拒售挡住的那条「外币/基础目录价」。
				require.NoError(t, os.WriteFile(p.getPricingFilePath(), []byte(
					`{"qwen-flash":{"input_cost_per_token":0.000007,"output_cost_per_token":0.000009}}`), 0o600))
				// 第一轮定时同步记录第一方条款冲突，停用基础目录价。
				s.cfg.Collector = func(context.Context, modelPricingSyncFetcher, string, *CNYOfficialPricingSettings) (PriceSyncCollection, error) {
					return PriceSyncCollection{
						NativeModels: map[string]bool{"qwen-flash": true},
						Problems: map[string]string{
							"qwen-flash": "expected gap: incompatible cache rates; verified CNY/MTok: input 2",
						},
					}, nil
				}
				_, err := s.Sync(context.Background())
				require.NoError(t, err)
				_, err = billing.CalculateCost("qwen-flash", UsageTokens{InputTokens: 1_000_000}, 1)
				require.Error(t, err, "正控：定时同步必须已拒售基础目录行")

				// 墓碑以另一种大小写记下（历史版本 / 运营卡片写法）。
				if tombstone != "qwen-flash" {
					cfg := publishConfig(t, s)
					cfg.ManualOverrides[tombstone] = publishManual(t, `{"input":16,"output":23}`)
					publishSet(t, s, cfg)
					cfg = publishConfig(t, s)
					delete(cfg.ManualOverrides, tombstone)
					_, err = s.SavePublishedSettingsWithDeletions(context.Background(), cfg, []string{tombstone})
					require.NoError(t, err)
					require.True(t, s.active.priceSyncWithheld("qwen-flash"),
						"删除卡片后墓碑必须按身份命中：%s", tombstone)
				}

				// 主动同步以另一种写法请求同一型号，本轮只有普通缺价。
				syncSupply(s, nil)
				req := &PriceSyncRequest{Models: []string{"Qwen-Flash"}}
				if scope == "site" {
					s.cfg.SiteModels = stubSiteModels{models: []string{"QWEN-FLASH"}}
					req = &PriceSyncRequest{Scope: "site"}
				}
				report, err := s.SyncModels(context.Background(), req)
				require.NoError(t, err)
				t.Logf("tombstone=%s scope=%s results=%+v withheld=%v", tombstone, scope,
					report.Results, s.active.CatalogWithheld)
				// 任何写法都不得重新计费。
				for _, lookup := range []string{"qwen-flash", "Qwen-Flash", "QWEN-FLASH"} {
					cost, costErr := billing.CalculateCost(lookup, UsageTokens{InputTokens: 1_000_000}, 1)
					t.Logf("  lookup=%s cost=%+v err=%v", lookup, cost, costErr)
					require.Error(t, costErr, "已拒售型号不得因大小写写法或无报价同步恢复计费：%s", lookup)
				}
				// 拒售状态必须仍然成立：要么耐久墓碑还在，要么行本身仍然证明不可计费
				// （历史修订里墓碑可能只体现为行状态，两种载体都算数）。
				require.True(t,
					s.active.priceSyncWithheld("qwen-flash") ||
						priceSyncWithheldModel(s.active, "qwen-flash", s.active.Models["qwen-flash"]) ||
						priceSyncWithheldModel(s.active, "qwen-flash", s.active.Models["Qwen-Flash"]),
					"拒售状态必须仍在")
			})
		}
	}
}

// TestSyncModelsSiteScopeUsesSiteModelList B1/B2：scope=site 走站内清单。
func TestSyncModelsSiteScopeUsesSiteModelList(t *testing.T) {
	ctx := context.Background()
	s, _, _ := manualSyncFixture(t)
	enableCNY(t, s)
	s.cfg.SiteModels = stubSiteModels{models: []string{"MiniMax-M2.1"}}
	syncSupply(s, map[string]float64{"MiniMax-M2.1": 26, "not-on-site": 99})

	report, err := s.SyncModels(ctx, &PriceSyncRequest{Scope: "site"})
	require.NoError(t, err)
	require.Equal(t, priceSyncScopeSite, report.Scope)
	require.Contains(t, s.active.Models, "MiniMax-M2.1")
	require.NotContains(t, s.active.Models, "not-on-site",
		"不在站内清单里的模型即使来源有报价也不落库")
}

// TestSyncModelsConcurrentRunReturnsInProgress B7 进程内并发。
func TestSyncModelsConcurrentRunReturnsInProgress(t *testing.T) {
	ctx := context.Background()
	s, _, _ := manualSyncFixture(t)
	enableCNY(t, s)
	// 采集过程中再点一次按钮：必须立刻 409，而不是排队重跑。
	s.cfg.Collector = func(context.Context, modelPricingSyncFetcher, string, *CNYOfficialPricingSettings) (PriceSyncCollection, error) {
		_, err := s.SyncModels(ctx, &PriceSyncRequest{Models: []string{"MiniMax-M2.1"}})
		require.ErrorIs(t, err, ErrPriceSyncInProgress)
		return PriceSyncCollection{
			Quotes: map[string]PriceSyncQuote{"MiniMax-M2.1": publishQuote("MiniMax-M2.1", 26, 26, "verified")},
		}, nil
	}
	_, err := s.SyncModels(ctx, &PriceSyncRequest{Models: []string{"MiniMax-M2.1"}})
	require.NoError(t, err)
}

// TestSyncModelsRejectsConcurrentScheduledRun B7：定时任务与按钮共享同一把锁。
func TestSyncModelsRejectsConcurrentScheduledRun(t *testing.T) {
	s, _, _ := manualSyncFixture(t)
	enableCNY(t, s)
	require.True(t, s.syncGuard.tryAcquire(), "模拟定时任务正在采集")
	defer s.syncGuard.release()
	_, err := s.SyncModels(context.Background(), &PriceSyncRequest{Models: []string{"MiniMax-M2.1"}})
	require.ErrorIs(t, err, ErrPriceSyncInProgress)
}

// TestSyncModelsDoesNotCommitPartialRevisionOnCollectorFailure B7 采集失败不写半截。
func TestSyncModelsDoesNotCommitPartialRevisionOnCollectorFailure(t *testing.T) {
	ctx := context.Background()
	s, _, _ := manualSyncFixture(t)
	enableCNY(t, s)
	syncSupply(s, map[string]float64{"MiniMax-M2.1": 26})
	_, err := s.Sync(ctx)
	require.NoError(t, err)
	before := s.active.Revision

	s.cfg.Collector = func(context.Context, modelPricingSyncFetcher, string, *CNYOfficialPricingSettings) (PriceSyncCollection, error) {
		return PriceSyncCollection{}, errors.New("collector exploded")
	}
	_, err = s.SyncModels(ctx, &PriceSyncRequest{Models: []string{"MiniMax-M2.1"}})
	require.Error(t, err)
	require.Equal(t, before, s.active.Revision, "采集失败不得产生新修订")
}

// TestStatusReportsSiteModels B8：status 带 site_models / site_model_count。
func TestStatusReportsSiteModels(t *testing.T) {
	s, _, _ := manualSyncFixture(t)
	enableCNY(t, s)
	s.cfg.SiteModels = stubSiteModels{models: []string{"MiniMax-M2.1", "minimax-m2.1", "other-sku"}}
	status := s.Status()
	require.Contains(t, status, "site_models")
	require.Contains(t, status, "site_model_count")
	models, ok := status["site_models"].([]string)
	require.True(t, ok)
	require.Contains(t, models, "MiniMax-M2.1")
	require.Contains(t, models, "other-sku")
	require.Equal(t, len(models), status["site_model_count"])
}

// TestPriceSyncRunReportJSONShape B6：字段名照卡片，前端直接消费。
func TestPriceSyncRunReportJSONShape(t *testing.T) {
	report := PriceSyncRunReport{
		Revision:   "42",
		Changed:    true,
		Scope:      "site",
		ModelCount: 87,
		DurationMS: 3210,
		Results: []PriceSyncResult{
			{Model: "MiniMax-M2.1", Status: "updated", Source: "cny-official", Currency: "CNY", Message: ""},
		},
		Totals: PriceSyncTotals{Updated: 3, Unchanged: 80, NoQuote: 4},
	}
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(mustPriceSyncJSON(t, report), &decoded))
	for _, field := range []string{"revision", "changed", "scope", "model_count", "duration_ms", "results", "totals"} {
		require.Contains(t, decoded, field, field)
	}
	totals, ok := decoded["totals"].(map[string]any)
	require.True(t, ok)
	for _, field := range []string{"added", "updated", "unchanged", "no_quote", "failed"} {
		require.Contains(t, totals, field, field)
	}
}
