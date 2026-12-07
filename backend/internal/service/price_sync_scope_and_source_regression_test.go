package service

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// scopeRegressionFetcher 是本文件自带的离线传输层：只回放给定 URL 的响应，
// 其它 URL 一律报错。自带而不复用 unit 构建标签下的测试夹具，是为了让本文件
// 在默认（不带 -tags unit）与 unit 两种构建下都能编译运行。
type scopeRegressionFetcher struct{ body map[string][]byte }

func (f scopeRegressionFetcher) FetchPricingJSON(_ context.Context, endpoint string) ([]byte, error) {
	if body, ok := f.body[endpoint]; ok {
		return body, nil
	}
	return nil, fmt.Errorf("no fixture for %s", endpoint)
}

func requireScopeRegressionStore(t *testing.T, s *ModelPricingSyncService) *publishTestStore {
	t.Helper()
	store, ok := s.cfg.Store.(*publishTestStore)
	require.True(t, ok, "expected *publishTestStore, got %T", s.cfg.Store)
	return store
}

// 需求 B 的三条边界回归：范围同步的删除边界、来源故障与缺价的分界、无报价占位
// 的失效条件。三条都是「看起来同步成功、实际改了不该改的东西」这一类缺陷，必须
// 用真实发布链与真实计费断言钉住，不能只验响应结构。

// TestPriceSyncScopedRunKeepsHistoricalOutsideCaseRows：范围同步不得清理范围外的
// 历史重复写法（B3）。历史修订里可能同时存在 `Outside-SKU` 与 `outside-sku` 两行
// （旧版本按小写写手配、旧覆盖文件按上游写法写条目），它们各有自己的诊断与报价。
// 只请求 `MiniMax-M2.1` 时，这两行必须逐字段保留——折叠只能作用于本次范围。
func TestPriceSyncScopedRunKeepsHistoricalOutsideCaseRows(t *testing.T) {
	ctx := context.Background()
	s, _, _ := manualSyncFixture(t)
	enableCNY(t, s)
	store := requireScopeRegressionStore(t, s)
	var legacy priceSyncRevision
	require.NoError(t, json.Unmarshal(store.raw, &legacy))
	legacy.Revision = "legacy-with-distinct-case-rows"
	legacy.Models["Outside-SKU"] = &priceSyncModel{Mode: "auto", Issue: "historical upper diagnostic"}
	legacy.Models["outside-sku"] = &priceSyncModel{Mode: "auto", Issue: "historical lower diagnostic"}
	legacy.Entries["Outside-SKU"] = json.RawMessage(`{"input_cost_per_token":0.000007}`)
	legacy.Entries["outside-sku"] = json.RawMessage(`{"input_cost_per_token":0.000009}`)
	raw, err := json.Marshal(&legacy)
	require.NoError(t, err)
	store.raw = raw

	syncSupply(s, map[string]float64{"minimax-m2.1": 26})
	report, err := s.SyncModels(ctx, &PriceSyncRequest{Models: []string{"MiniMax-M2.1"}})
	require.NoError(t, err)
	require.Equal(t, 1, report.Totals.Added+report.Totals.Updated, "范围内的 MiniMax-M2.1 必须照常入账")

	var got priceSyncRevision
	require.NoError(t, json.Unmarshal(store.raw, &got))
	for _, key := range []string{"Outside-SKU", "outside-sku"} {
		require.Equal(t, legacy.Models[key], got.Models[key], "范围外的账本行 %s 必须逐字段保留", key)
		require.Equal(t, legacy.Entries[key], got.Entries[key], "范围外的条目 %s 必须逐字段保留", key)
	}
	// 范围内仍然只落一行（A6）：采集给小写、请求给原始写法，合到请求写法上。
	require.Contains(t, got.Models, "MiniMax-M2.1")
	require.NotContains(t, got.Models, "minimax-m2.1")

	// 范围内新价已落库（真实渲染的条目，不是只有一条诊断）。
	entry := got.Entries["MiniMax-M2.1"]
	require.NotNil(t, entry)
	var rendered map[string]any
	require.NoError(t, json.Unmarshal(entry, &rendered))
	rate, ok := rendered["input_cost_per_token"].(float64)
	require.True(t, ok, "渲染条目必须带 input_cost_per_token：%s", string(entry))
	require.InDelta(t, 26e-6, rate, 1e-12)
}

// TestPriceSyncUnavailableSourceIsNotAbsence：相关来源读不到时必须是 failed 并带
// 原因，不能写成「来源未提供该模型报价」（B5/B6）。真缺价与本轮故障是两种结果，
// 运营据此判断该不该手工补价。
func TestPriceSyncUnavailableSourceIsNotAbsence(t *testing.T) {
	for _, basellmAvailable := range []bool{true, false} {
		name := "basellm_unavailable"
		if basellmAvailable {
			name = "basellm_confirmed_absence"
		}
		t.Run(name, func(t *testing.T) {
			s, _, _ := manualSyncFixture(t)
			enableCNY(t, s)
			fetcher := scopeRegressionFetcher{body: map[string][]byte{
				modelPricingSyncRegistryURL: []byte(`{"openai":{"id":"openai","models":{"ordinary":{"id":"ordinary","cost":{"input":2,"output":3}}}}}`),
			}}
			if basellmAvailable {
				fetcher.body[cnyOfficialDefaultSourceURL] = []byte(`{"alibaba-cn":{"id":"alibaba-cn","models":{"qwen-other":{"id":"qwen-other","cost":{"currency":"CNY","input":1,"output":4}}}}}`)
			}
			s.cfg.Collector = func(ctx context.Context, _ modelPricingSyncFetcher, url string, cfg *CNYOfficialPricingSettings) (PriceSyncCollection, error) {
				collection, err := collectPriceSyncV2(ctx, fetcher, url, cfg)
				require.Equal(t, !basellmAvailable, collection.SourceErrors["basellm"] != "")
				require.Equal(t, "ordinary", collection.Quotes["ordinary"].Model, "健康的 models.dev 报价不受 basellm 故障影响")
				return collection, err
			}
			report, err := s.SyncModels(context.Background(), &PriceSyncRequest{Models: []string{"Qwen-Brand-New-Review"}})
			require.NoError(t, err)
			require.Len(t, report.Results, 1)
			if basellmAvailable {
				require.Equal(t, priceSyncStatusNoQuote, report.Results[0].Status, "来源确实没有该型号时才是 no_quote")
				require.Equal(t, priceSyncMessageNoQuote, report.Results[0].Message)
				return
			}
			require.Equal(t, priceSyncStatusFailed, report.Results[0].Status, "相关来源不可用时必须报 failed，不能报缺价")
			require.Contains(t, report.Results[0].Message, "basellm", "失败原因要点名是哪个来源读不到")
			row := s.active.Models["Qwen-Brand-New-Review"]
			require.NotNil(t, row)
			require.False(t, row.ScopeNoQuote, "故障不能写成确认缺价，否则占位会拿到免死金牌")
			require.Empty(t, priceSyncWithheldCatalogRows(s.active), "故障轮不得写 withheld")
		})
	}
}

// TestPriceSyncNoQuotePlaceholderDoesNotMaskContradiction：无报价占位不是免死金牌
// （B5/B9）。先由主动同步留下一行 `ScopeNoQuote` 占位，随后定时同步带来第一方条款
// 冲突——冲突轮必须撤掉占位、写入 withheld，并对基础目录价停止结算。
func TestPriceSyncNoQuotePlaceholderDoesNotMaskContradiction(t *testing.T) {
	ctx := context.Background()
	for _, placeholderFirst := range []bool{false, true} {
		name := "plain_scheduled"
		if placeholderFirst {
			name = "after_scoped_no_quote"
		}
		t.Run(name, func(t *testing.T) {
			s, billing, p := manualSyncFixture(t)
			enableCNY(t, s)
			model := "fresh-review-sku"
			require.NoError(t, os.WriteFile(p.getPricingFilePath(), []byte(`{"fresh-review-sku":{"input_cost_per_token":0.000007,"output_cost_per_token":0.000009}}`), 0o600))
			require.NoError(t, p.loadPricingData(p.getPricingFilePath()))
			initial, err := billing.CalculateCost(model, UsageTokens{InputTokens: 1_000_000}, 1)
			require.NoError(t, err)
			require.InDelta(t, 7, initial.ActualCost, 1e-8)

			if placeholderFirst {
				syncSupply(s, nil)
				report, err := s.SyncModels(ctx, &PriceSyncRequest{Models: []string{model}})
				require.NoError(t, err)
				require.Equal(t, 1, report.Totals.NoQuote)
				kept, err := billing.CalculateCost(model, UsageTokens{InputTokens: 1_000_000}, 1)
				require.NoError(t, err)
				require.InDelta(t, 7, kept.ActualCost, 1e-8, "普通缺价占位不得改变基础目录价结算")
			}

			s.cfg.Collector = func(context.Context, modelPricingSyncFetcher, string, *CNYOfficialPricingSettings) (PriceSyncCollection, error) {
				return PriceSyncCollection{
					NativeModels: map[string]bool{model: true},
					Problems:     map[string]string{model: "expected gap: tier cannot be expressed; verified CNY/MTok: input 2"},
				}, nil
			}
			_, err = s.Sync(ctx)
			require.NoError(t, err)

			row := s.active.Models[model]
			require.NotNil(t, row)
			require.False(t, row.ScopeNoQuote, "冲突轮必须撤掉缺价占位")
			require.Contains(t, row.Issue, "expected gap:", "冲突的诊断要落库")
			require.Contains(t, priceSyncWithheldCatalogRows(s.active), priceSyncFoldedModelKey(model), "冲突轮必须写 withheld")
			_, billErr := billing.CalculateCost(model, UsageTokens{InputTokens: 1_000_000}, 1)
			require.Error(t, billErr, "冲突轮之后不得再按基础目录价结算")
			require.Contains(t, billErr.Error(), "pricing not found")
		})
	}
}

func TestPriceSyncOutageTextCannotBecomeTariffEvidence(t *testing.T) {
	ctx := context.Background()
	s, billing := publishFixture(t, &publishTestStore{})
	enableCNY(t, s)
	publishSupply(s, publishQuote(publishModel, 120, 52, "verified"))
	_, err := s.Sync(ctx)
	require.NoError(t, err)
	publishMeasure(t, billing, publishModel, 120, 52)
	before := s.active.Models[publishModel]
	entry := s.active.Entries[publishModel]

	const diagnostic = "expected gap: document has no exact tariff row"
	const failure = "fixture fetch timeout after reading heading verified CNY/MTok:"
	s.cfg.Collector = func(context.Context, modelPricingSyncFetcher, string, *CNYOfficialPricingSettings) (PriceSyncCollection, error) {
		return PriceSyncCollection{
			Problems:     map[string]string{publishModel: diagnostic},
			SourceErrors: map[string]string{"basellm": failure},
		}, nil
	}
	report, err := s.SyncModels(ctx, &PriceSyncRequest{Models: []string{publishModel}})
	require.NoError(t, err)
	require.Len(t, report.Results, 1)
	require.Equal(t, priceSyncStatusFailed, report.Results[0].Status)
	require.Equal(t, 1, report.Totals.Failed)
	require.Contains(t, report.Results[0].Message, diagnostic)
	require.Contains(t, report.Results[0].Message, "basellm: "+failure)
	publishMeasure(t, billing, publishModel, 120, 52)

	peer, peerBilling := publishFixture(t, s.cfg.Store)
	require.Equal(t, s.active.Revision, publishConfig(t, peer).Revision)
	require.Equal(t, before.Auto, peer.active.Models[publishModel].Auto)
	require.Equal(t, before.Effective, peer.active.Models[publishModel].Effective)
	require.Equal(t, entry, peer.active.Entries[publishModel])
	require.Empty(t, peer.active.CatalogWithheld)
	publishMeasure(t, peerBilling, publishModel, 120, 52)
}

func TestPriceSyncReplaysAndRetiresRecordedAuthority(t *testing.T) {
	ctx := context.Background()
	const model = "qwen-doc-turbo"
	const mixed = "Qwen-Doc-Turbo"
	const authority = "expected gap: incompatible cache rates; verified CNY/MTok: input 2"
	s, billing, _ := manualSyncFixture(t)
	enableCNY(t, s)
	publishSupply(s, publishQuote(model, 21, 16, "prior published tariff"))
	_, err := s.SyncModels(ctx, &PriceSyncRequest{Models: []string{model}})
	require.NoError(t, err)
	initial, err := billing.CalculateCost(model, UsageTokens{InputTokens: 1_000_000}, 1)
	require.NoError(t, err)
	require.InDelta(t, 26, initial.ActualCost, 1e-9)

	// A historical revision can carry a contradiction beside an old projection.
	// Its case variant must also survive folding into the priced row.
	store := requireScopeRegressionStore(t, s)
	var history priceSyncRevision
	require.NoError(t, json.Unmarshal(store.raw, &history))
	history.Revision = "recorded-authority-with-old-projection"
	history.Models[model].Issue = priceSyncMessageNoQuote
	history.Models[mixed] = &priceSyncModel{
		Mode:  "auto",
		Issue: authority + "；" + priceSyncUnavailableMessagePrefix + "basellm: old timeout",
	}
	store.raw, err = json.Marshal(&history)
	require.NoError(t, err)
	_, err = s.PublishedSettings(ctx)
	require.NoError(t, err)
	for _, spelling := range []string{model, mixed} {
		_, err := billing.CalculateCost(spelling, UsageTokens{InputTokens: 1_000_000}, 1)
		require.ErrorContains(t, err, "pricing not found")
	}

	syncSupply(s, nil)
	report, err := s.SyncModels(ctx, &PriceSyncRequest{Models: []string{mixed}})
	require.NoError(t, err)
	var stored priceSyncRevision
	require.NoError(t, json.Unmarshal(store.raw, &stored))
	require.NotContains(t, stored.Models, mixed)
	require.Equal(t, authority, stored.Models[model].Issue)
	require.Nil(t, stored.Models[model].Auto)
	require.Nil(t, stored.Models[model].Effective)
	require.NotContains(t, stored.Entries, model)
	require.Zero(t, report.Totals.Failed, "the earlier outage has cleared")
	for _, spelling := range []string{model, mixed} {
		_, err := billing.CalculateCost(spelling, UsageTokens{InputTokens: 1_000_000}, 1)
		require.ErrorContains(t, err, "pricing not found")
	}
}

// 来源不可用（临时故障）与「来源确认没有这个型号」是两种证据：前者不能撤价、
// 不能取消占位豁免、不能写 withheld。下面两条回归钉住 review 1057 的两个阻断：
//   - #1 一次 basellm 抖动曾把仍可按基础目录价结算的占位型号移出结算目录；
//   - #2 有旧 Auto 的占位行曾把故障回执吞成 unchanged + 空 message + totals.failed=0。

// scopeRegressionOutageFixture 造一份「同一型号、同一初态，只切换 basellm 取件
// 成败」的采集链：models.dev 先给无关型号，再回放一条同型号的美元参考行
// （reference only，只用来把该身份标成原生人民币型号，不产生报价），basellm
// 则按测试用例给「健康但无该型号」或「整份读不到」。
type scopeRegressionOutageFixture struct {
	fetcher      scopeRegressionFetcher
	usdOther     string
	usdReference string
	basellmErr   string
	problem      string
}

func newScopeRegressionOutageFixture() *scopeRegressionOutageFixture {
	const usdOther = `{"openai":{"id":"openai","models":{"ordinary":{"id":"ordinary","cost":{"input":2,"output":3}}}}}`
	const usdReference = `{"openai":{"id":"openai","models":{"ordinary":{"id":"ordinary","cost":{"input":2,"output":3}},"qwen-brand-new-review":{"id":"qwen-brand-new-review","cost":{"input":1,"output":2}}}}}`
	f := &scopeRegressionOutageFixture{
		usdOther:     usdOther,
		usdReference: usdReference,
		fetcher: scopeRegressionFetcher{body: map[string][]byte{
			modelPricingSyncRegistryURL: []byte(usdOther),
			cnyOfficialDefaultSourceURL: []byte(`{"alibaba-cn":{"id":"alibaba-cn","models":{"qwen-other":{"id":"qwen-other","cost":{"currency":"CNY","input":1,"output":4}}}}}`),
		}},
	}
	return f
}

func (f *scopeRegressionOutageFixture) collect(t *testing.T, cnyBody string, withBasellm bool) func(context.Context, modelPricingSyncFetcher, string, *CNYOfficialPricingSettings) (PriceSyncCollection, error) {
	return func(ctx context.Context, _ modelPricingSyncFetcher, url string, cfg *CNYOfficialPricingSettings) (PriceSyncCollection, error) {
		if withBasellm {
			f.fetcher.body[cnyOfficialDefaultSourceURL] = []byte(cnyBody)
		} else {
			delete(f.fetcher.body, cnyOfficialDefaultSourceURL)
		}
		got, err := collectPriceSyncV2(ctx, f.fetcher, url, cfg)
		if err != nil {
			return got, err
		}
		f.basellmErr = got.SourceErrors["basellm"]
		f.problem = got.Problems[priceSyncFoldedModelKey("Qwen-Brand-New-Review")]
		return got, nil
	}
}

// TestPriceSyncSourceOutageKeepsBillablePlaceholder：review 1057 #1。
//
// 同一型号、同一初态，唯一变量是 basellm 取件成功但无该型号 vs 取件失败。
// 成功那组本来就按基础目录价 7 结算；故障那组曾把该型号从实际结算目录删掉
// （installed withholding 有、持久墓碑为空），两种写法都变成 pricing not found。
// 来源不可用是临时状态：它只能写诊断并让回执报 failed，不得撤价、不得 withheld。
func TestPriceSyncSourceOutageKeepsBillablePlaceholder(t *testing.T) {
	ctx := context.Background()
	const model = "Qwen-Brand-New-Review"
	const folded = "qwen-brand-new-review"
	const cnyOther = `{"alibaba-cn":{"id":"alibaba-cn","models":{"qwen-other":{"id":"qwen-other","cost":{"currency":"CNY","input":1,"output":4}}}}}`
	for _, fault := range []string{"confirmed_absence", "registry_outage"} {
		t.Run(fault, func(t *testing.T) {
			s, billing, p := manualSyncFixture(t)
			enableCNY(t, s)
			require.NoError(t, os.WriteFile(p.getPricingFilePath(), []byte(`{"qwen-brand-new-review":{"input_cost_per_token":0.000007,"output_cost_per_token":0.000009}}`), 0o600))
			require.NoError(t, p.loadPricingData(p.getPricingFilePath()))
			baseline, err := billing.CalculateCost(folded, UsageTokens{InputTokens: 1_000_000}, 1)
			require.NoError(t, err)
			require.InDelta(t, 7, baseline.ActualCost, 1e-8, "初态必须按基础目录价结算")

			f := newScopeRegressionOutageFixture()
			s.cfg.Collector = f.collect(t, cnyOther, true)
			req := &PriceSyncRequest{Models: []string{model}}
			first, err := s.SyncModels(ctx, req)
			require.NoError(t, err)
			require.Equal(t, priceSyncStatusNoQuote, first.Results[0].Status)
			require.True(t, s.active.Models[model].ScopeNoQuote)

			// 回放一条同型号的美元参考行，把该身份标成原生人民币型号。
			f.fetcher.body[modelPricingSyncRegistryURL] = []byte(f.usdReference)
			second, err := s.SyncModels(ctx, req)
			require.NoError(t, err)
			require.Equal(t, priceSyncStatusNoQuote, second.Results[0].Status)
			require.Contains(t, f.problem, "reference only")
			require.True(t, s.active.Models[model].NativeCNY)
			require.True(t, s.active.Models[model].ScopeNoQuote)
			require.Empty(t, priceSyncWithheldCatalogRows(s.active), "参考行不得触发 withheld")
			before, err := billing.CalculateCost(folded, UsageTokens{InputTokens: 1_000_000}, 1)
			require.NoError(t, err)
			require.InDelta(t, 7, before.ActualCost, 1e-8)

			// 唯一变量：basellm 健康但无该型号 / 整份读不到。
			f.fetcher.body[modelPricingSyncRegistryURL] = []byte(f.usdOther)
			s.cfg.Collector = f.collect(t, cnyOther, fault == "confirmed_absence")
			third, err := s.SyncModels(ctx, req)
			require.NoError(t, err)
			require.Empty(t, f.problem)

			var persisted priceSyncRevision
			require.NoError(t, json.Unmarshal(requireScopeRegressionStore(t, s).raw, &persisted))
			row := persisted.Models[model]
			require.NotNil(t, row)
			if fault == "registry_outage" {
				require.NotEmpty(t, f.basellmErr, "故障组必须真的读到 basellm 故障")
				require.Equal(t, priceSyncStatusFailed, third.Results[0].Status, "故障轮回执必须报 failed")
				require.Contains(t, third.Results[0].Message, "basellm")
			} else {
				require.Empty(t, f.basellmErr)
				require.Equal(t, priceSyncStatusNoQuote, third.Results[0].Status)
			}
			// 关键断言：故障轮不得把仍可结算的型号移出结算目录。
			require.Empty(t, priceSyncWithheldCatalogRows(&persisted), "来源故障不得写 withheld")
			require.Empty(t, persisted.CatalogWithheld, "来源故障不得写持久墓碑")
			require.True(t, row.ScopeNoQuote, "故障轮不得撤掉普通缺价占位")
			for _, spelling := range []string{model, folded} {
				billed, err := billing.CalculateCost(spelling, UsageTokens{InputTokens: 1_000_000}, 1)
				require.NoError(t, err, "来源故障期间 %s 必须继续按原价结算", spelling)
				require.InDelta(t, 7, billed.ActualCost, 1e-8)
			}
		})
	}
}

// TestPriceSyncExistingAutoReportsSourceOutage：review 1057 #2。
//
// 先由 basellm 发布自动价（实际结算 16），再「成功取源但无该型号」留下
// ScopeNoQuote 占位（保留 Auto 与 entry），最后只令 basellm 失败。价格与投影必须
// 保持 16，但回执必须报 failed、带 basellm 原因、计入 totals.failed——否则运营看到
// 的是 unchanged + 空 message + totals.failed=0，等于把临时故障当成正常同步。
func TestPriceSyncExistingAutoReportsSourceOutage(t *testing.T) {
	ctx := context.Background()
	const model = "Qwen-Brand-New-Review"
	const folded = "qwen-brand-new-review"
	const cnyTarget = `{"alibaba-cn":{"id":"alibaba-cn","models":{"qwen-brand-new-review":{"id":"qwen-brand-new-review","cost":{"currency":"CNY","input":16,"output":21}}}}}`
	const cnyOther = `{"alibaba-cn":{"id":"alibaba-cn","models":{"qwen-other":{"id":"qwen-other","cost":{"currency":"CNY","input":1,"output":4}}}}}`
	for _, fault := range []string{"confirmed_absence", "registry_outage"} {
		t.Run(fault, func(t *testing.T) {
			s, billing, _ := manualSyncFixture(t)
			enableCNY(t, s)
			f := newScopeRegressionOutageFixture()
			s.cfg.Collector = f.collect(t, cnyTarget, true)
			req := &PriceSyncRequest{Models: []string{model}}

			first, err := s.SyncModels(ctx, req)
			require.NoError(t, err)
			require.Equal(t, priceSyncStatusAdded, first.Results[0].Status)
			initial, err := billing.CalculateCost(folded, UsageTokens{InputTokens: 1_000_000}, 1)
			require.NoError(t, err)
			require.InDelta(t, 16, initial.ActualCost, 1e-8)

			// 成功取源但无该型号：保留 Auto 与 entry，写普通缺价占位。
			s.cfg.Collector = f.collect(t, cnyOther, true)
			second, err := s.SyncModels(ctx, req)
			require.NoError(t, err)
			require.Len(t, second.Results, 1)
			require.Equal(t, priceSyncStatusNoQuote, second.Results[0].Status)
			require.Empty(t, f.basellmErr)
			require.True(t, s.active.Models[model].ScopeNoQuote)
			require.NotNil(t, s.active.Models[model].Auto)
			beforeEntry := string(s.active.Entries[model])
			require.NotEmpty(t, beforeEntry)

			// 唯一变量：basellm 取件失败。
			s.cfg.Collector = f.collect(t, cnyOther, fault == "confirmed_absence")
			third, err := s.SyncModels(ctx, req)
			require.NoError(t, err)
			require.Len(t, third.Results, 1)

			var readback priceSyncRevision
			require.NoError(t, json.Unmarshal(requireScopeRegressionStore(t, s).raw, &readback))
			row := readback.Models[model]
			require.NotNil(t, row)
			require.NotNil(t, row.Auto, "故障轮不得清掉旧 Auto")
			require.JSONEq(t, beforeEntry, string(readback.Entries[model]), "故障轮不得改投影")
			final, err := billing.CalculateCost(model, UsageTokens{InputTokens: 1_000_000}, 1)
			require.NoError(t, err)
			require.InDelta(t, 16, final.ActualCost, 1e-8, "故障轮必须继续按旧价结算")

			if fault == "registry_outage" {
				require.NotEmpty(t, f.basellmErr)
				require.Equal(t, priceSyncStatusFailed, third.Results[0].Status, "有旧 Auto 也必须报 failed")
				require.Contains(t, third.Results[0].Message, "basellm", "回执要带实际故障来源")
				require.Equal(t, 1, third.Totals.Failed, "必须计入 totals.failed")
				require.Contains(t, row.Issue, "basellm", "账本诊断与回执要一致")
			} else {
				require.Empty(t, f.basellmErr)
				require.NotEqual(t, priceSyncStatusFailed, third.Results[0].Status)
				require.Equal(t, 0, third.Totals.Failed)
			}
		})
	}
}

// 下面两条是明镜第 4 轮（评论 1066）打回的两条阻断，钉的是「首次同步不能停掉本来
// 可结算的目录价」与「有旧 Auto 时也要报来源故障」。两条都必须对**同型号两种写法**
// 生效：目录里存小写、请求用原始大小写，是生产上真实的写法差异。

// TestPriceSyncFirstScopedSyncKeepsBillableCatalogRate：review 1066 #1。
//
// 站内新上架的 `qwen-brand-new-review` 在修订里还没有任何行，基础目录价 7 本来
// 可以结算。首次指定同步它（来源健康但无该型号 / basellm 取件失败）时，本轮新建的
// 空行曾被 priceSyncWithheldModel 判成「既有拒售」，跳过保价分支后又被
// priceSyncWithheldCatalogRows 从结算目录删掉，两种写法都变成 pricing not found。
//
// 不变量：「既有拒售」只能来自耐久证据（墓碑，或开工前就存在的权威冲突行）。本轮
// 新建的空行、普通缺价占位、来源故障诊断都不得让 withheldBefore 为真。
func TestPriceSyncFirstScopedSyncKeepsBillableCatalogRate(t *testing.T) {
	ctx := context.Background()
	const folded = "qwen-brand-new-review"
	const mixed = "Qwen-Brand-New-Review"
	tokens := UsageTokens{InputTokens: 1_000_000}
	const cnyOther = `{"alibaba-cn":{"id":"alibaba-cn","models":{"qwen-other":{"id":"qwen-other","cost":{"currency":"CNY","input":1,"output":4}}}}}`
	for _, fault := range []string{"confirmed_absence", "registry_outage"} {
		t.Run(fault, func(t *testing.T) {
			s, billing, pricing := manualSyncFixture(t)
			enableCNY(t, s)
			require.NoError(t, os.WriteFile(pricing.getPricingFilePath(), []byte(
				`{"qwen-brand-new-review":{"input_cost_per_token":0.000007,"output_cost_per_token":0.000009},`+
					`"control-sku":{"input_cost_per_token":0.003}}`), 0o600))
			require.NoError(t, pricing.loadPricingData(pricing.getPricingFilePath()))
			// 初态：修订里没有这一行，基础目录价按两种写法都能结算 7。
			require.NotContains(t, s.active.Models, folded)
			require.Empty(t, priceSyncWithheldCatalogRows(s.active))
			for _, spelling := range []string{folded, mixed} {
				cost, err := billing.CalculateCost(spelling, tokens, 1)
				require.NoError(t, err)
				require.InDelta(t, 7, cost.ActualCost, 1e-8)
			}

			f := newScopeRegressionOutageFixture()
			s.cfg.Collector = f.collect(t, cnyOther, fault == "confirmed_absence")
			report, err := s.SyncModels(ctx, &PriceSyncRequest{Models: []string{folded}})
			require.NoError(t, err)
			require.Len(t, report.Results, 1)
			var persisted priceSyncRevision
			require.NoError(t, json.Unmarshal(requireScopeRegressionStore(t, s).raw, &persisted))

			if fault == "registry_outage" {
				require.NotEmpty(t, f.basellmErr, "故障组必须真的读到 basellm 故障")
				require.Equal(t, priceSyncStatusFailed, report.Results[0].Status)
				require.Contains(t, report.Results[0].Message, "basellm")
				require.Equal(t, 1, report.Totals.Failed)
			} else {
				require.Empty(t, f.basellmErr)
				require.Equal(t, priceSyncStatusNoQuote, report.Results[0].Status)
			}
			// 本轮新建的占位行不是拒售证据：不得写墓碑，也不得进实际撤价集合。
			require.Empty(t, persisted.CatalogWithheld, "首次同步不得写持久墓碑")
			require.Empty(t, priceSyncWithheldCatalogRows(&persisted), "首次同步不得把该型号移出结算目录")
			// 关键断言：两种写法都继续按 7 结算。
			for _, spelling := range []string{folded, mixed} {
				cost, err := billing.CalculateCost(spelling, tokens, 1)
				require.NoError(t, err, "首次同步后 %s 必须继续按基础目录价结算", spelling)
				require.InDelta(t, 7, cost.ActualCost, 1e-8)
			}
			// 正控：基础目录里另一条与本次同步无关的行不受影响。
			control, err := billing.CalculateCost("control-sku", tokens, 1)
			require.NoError(t, err)
			require.InDelta(t, 3000, control.ActualCost, 1e-9)
		})
	}
}

// TestPriceSyncOfficialDiagnosticKeepsSourceOutageVisible：review 1066 #2。
//
// `Qwen-Flash` 已有一手文档诊断、旧 Auto 16 在计费。只让 basellm 取件失败时，故障
// 原因曾被 `issue == ""` 这个前置条件整条丢掉：账本只剩文档诊断，回执是
// unchanged / 空 message / totals.failed=0，运营看不到这次故障。
//
// 不变量：相关来源本轮不可用必须**合并**进既有诊断（保留原文，不覆盖）并持久化；
// 回执报 failed、message 含故障原因、计入 totals.failed；价格与 entry 逐字节不动。
func TestPriceSyncOfficialDiagnosticKeepsSourceOutageVisible(t *testing.T) {
	ctx := context.Background()
	const model = "Qwen-Flash"
	const folded = "qwen-flash"
	tokens := UsageTokens{InputTokens: 1_000_000}
	const usdOther = `{"openai":{"id":"openai","models":{"ordinary":{"id":"ordinary","cost":{"input":2,"output":3}}}}}`
	const cnyOther = `{"alibaba-cn":{"id":"alibaba-cn","models":{"qwen-other":{"id":"qwen-other","cost":{"currency":"CNY","input":1,"output":4}}}}}`
	for _, fault := range []string{"confirmed_absence", "registry_outage"} {
		t.Run(fault, func(t *testing.T) {
			s, billing, _ := manualSyncFixture(t)
			enableCNY(t, s)
			req := &PriceSyncRequest{Models: []string{model}}
			// 先用一条自动价把旧 Auto 16 发布进修订。
			quote := publishQuote(folded, 21, 16, "previous review tariff")
			quote.Rates["input_cost_per_token"] = 16e-6
			publishSupply(s, quote)
			first, err := s.SyncModels(ctx, req)
			require.NoError(t, err)
			require.Equal(t, priceSyncStatusAdded, first.Results[0].Status)
			// 再跑一轮普通缺价，留下旧 Auto 与 entry。
			syncSupply(s, nil)
			_, err = s.SyncModels(ctx, req)
			require.NoError(t, err)
			before := s.active.Models[model]
			require.True(t, before.ScopeNoQuote)
			require.NotNil(t, before.Auto)
			beforeEntry := append([]byte(nil), s.active.Entries[model]...)
			initial, err := billing.CalculateCost(model, tokens, 1)
			require.NoError(t, err)
			require.InDelta(t, 16, initial.ActualCost, 1e-8)

			// 唯一变量：basellm 健康但无该型号 / 整份读不到；models.dev 与一手
			// 文档两支都不提供该型号的可发布报价，于是这一行只带文档诊断。
			fetcher := scopeRegressionFetcher{body: map[string][]byte{
				modelPricingSyncRegistryURL: []byte(usdOther), cnyOfficialDefaultSourceURL: []byte(cnyOther),
			}}
			if fault == "registry_outage" {
				delete(fetcher.body, cnyOfficialDefaultSourceURL)
			}
			var officialDiagnostic, basellmErr string
			s.cfg.Collector = func(ctx context.Context, _ modelPricingSyncFetcher, url string, cfg *CNYOfficialPricingSettings) (PriceSyncCollection, error) {
				got, err := collectPriceSyncV2(ctx, fetcher, url, cfg)
				require.NoError(t, err)
				officialDiagnostic, basellmErr = got.Problems[folded], got.SourceErrors["basellm"]
				require.Contains(t, officialDiagnostic, "no complete CN-Beijing official quote")
				require.False(t, officialContradictedTariff(officialDiagnostic), "这份诊断不是权威冲突")
				return got, nil
			}
			report, err := s.SyncModels(ctx, req)
			require.NoError(t, err)
			require.Len(t, report.Results, 1)
			var stored priceSyncRevision
			require.NoError(t, json.Unmarshal(requireScopeRegressionStore(t, s).raw, &stored))
			row := stored.Models[model]
			require.NotNil(t, row)

			// 价格不动：旧 Auto、Effective 与 entry 逐字节保持。
			require.Equal(t, before.Auto, row.Auto)
			require.Equal(t, before.Effective, row.Effective)
			require.Equal(t, beforeEntry, []byte(stored.Entries[model]))
			for _, spelling := range []string{model, folded} {
				cost, err := billing.CalculateCost(spelling, tokens, 1)
				require.NoError(t, err)
				require.InDelta(t, 16, cost.ActualCost, 1e-8)
			}

			if fault == "registry_outage" {
				require.NotEmpty(t, basellmErr)
				// 故障原因合并进诊断：原文保留 + 点名 basellm。
				require.Contains(t, row.Issue, officialDiagnostic, "既有诊断文本必须保留")
				require.Contains(t, row.Issue, "basellm", "账本要记下实际故障来源")
				require.True(t, strings.Contains(row.Issue, "来源不可用，无法确认该模型报价："),
					"诊断里要带「来源不可用」标记")
				// 回执必须报 failed，不能退成 unchanged。
				require.Equal(t, priceSyncStatusFailed, report.Results[0].Status)
				require.Contains(t, report.Results[0].Message, "basellm")
				require.Equal(t, 1, report.Totals.Failed)
			} else {
				require.Empty(t, basellmErr)
				require.Equal(t, priceSyncStatusUnchanged, report.Results[0].Status)
				require.Zero(t, report.Totals.Failed)
				require.Equal(t, officialDiagnostic, row.Issue, "健康来源不得把故障写进诊断")
			}
		})
	}
}
