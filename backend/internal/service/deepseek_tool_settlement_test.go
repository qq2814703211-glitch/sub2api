package service

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDeepSeekToolSettlementNativeUnits(t *testing.T) {
	search, fetch, ocr, tts, asr, zero := 13., 23., 43., 510., 6., 0.
	for _, tc := range []struct {
		name, tool  string
		raw         int
		group       Group
		total, rate float64
	}{
		{"calls", "search", 3, Group{SearchPricePer1k: &search}, .039, 2},
		{"fetch", "fetch", 4, Group{FetchPricePer1k: &fetch, SearchPricePer1k: &search}, .092, 2},
		{"fetch inherits search", "fetch", 4, Group{SearchPricePer1k: &search}, .052, 2},
		{"fetch explicit free", "fetch", 4, Group{FetchPricePer1k: &zero, SearchPricePer1k: &search}, 0, 2},
		{"pages independent rate", "ocr", 10, Group{OCRPricePer1kPages: &ocr, ToolRateIndependent: true, ToolRateMultiplier: .5}, .43, .5},
		{"characters", "tts", 1500, Group{AudioTTSPricePerMillionChars: &tts}, .765, 2},
		{"seconds", "asr", 90, Group{AudioSTTPricePerHour: &asr}, .15, 2},
		{"zero independent rate", "asr", 90, Group{AudioSTTPricePerHour: &asr, ToolRateIndependent: true}, .15, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs, ledger := &openAIRecordUsageLogRepoStub{inserted: true}, &openAIRecordUsageBillingRepoStub{}
			svc := newOpenAIRecordUsageServiceWithBillingRepoForTest(logs, ledger, nil, nil, nil)
			g := tc.group
			g.ID, g.Platform, g.RateMultiplier = 17, PlatformDeepseek, 2
			model := "deepseek-tools-" + tc.tool
			err := svc.RecordUsage(t.Context(), &OpenAIRecordUsageInput{Result: &OpenAIForwardResult{RequestID: "meter-test", Model: model, UpstreamEndpoint: "/v1/tools/" + tc.tool, DeepSeekToolUnits: tc.raw}, APIKey: &APIKey{ID: 7, GroupID: &g.ID, Group: &g}, User: &User{ID: 1}, Account: &Account{ID: 3, Platform: PlatformDeepseek, Type: AccountTypeAPIKey}})
			require.NoError(t, err)
			require.NotNil(t, logs.lastLog)
			u := logs.lastLog
			require.NotNil(t, u.BillingUnits)
			require.Equal(t, float64(tc.raw), *u.BillingUnits)
			require.Equal(t, string(BillingModePerRequest), *u.BillingMode)
			require.Equal(t, tc.rate, u.RateMultiplier)
			require.InDelta(t, tc.total, u.TotalCost, 1e-10)
			require.InDelta(t, tc.total*tc.rate, u.ActualCost, 1e-10)
			if u.ActualCost > 0 {
				require.NotNil(t, ledger.lastCmd)
				require.InDelta(t, u.ActualCost, ledger.lastCmd.BalanceCost, 1e-10)
			}
		})
	}
}

func TestDeepSeekToolEmptyOrFailedResultNeverDebits(t *testing.T) {
	for _, tc := range []struct {
		units  int
		failed bool
	}{{0, false}, {4, true}} {
		logs, ledger := &openAIRecordUsageLogRepoStub{}, &openAIRecordUsageBillingRepoStub{}
		s := newOpenAIRecordUsageServiceWithBillingRepoForTest(logs, ledger, nil, nil, nil)
		g := &Group{ID: 22, Platform: PlatformDeepseek, SearchPricePer1k: float64Ptr(90), RateMultiplier: 2}
		k := &APIKey{ID: 7, Group: g, GroupID: &g.ID}
		require.NoError(t, s.RecordUsage(t.Context(), &OpenAIRecordUsageInput{Result: &OpenAIForwardResult{RequestID: "empty", Model: "deepseek-tools-search", UpstreamEndpoint: "/v1/tools/search", DeepSeekToolUnits: tc.units, UnitRequestFailed: tc.failed}, APIKey: k, User: &User{ID: 1}, Account: &Account{ID: 3, Platform: PlatformDeepseek, Type: AccountTypeAPIKey}}))
		require.Zero(t, ledger.calls)
	}
}

func TestDeepSeekToolNameAsChatAlias(t *testing.T) {
	const alias = "deepseek-tools-asr"
	logs, ledger := &openAIRecordUsageLogRepoStub{inserted: true}, &openAIRecordUsageBillingRepoStub{}
	s := newOpenAIRecordUsageServiceWithBillingRepoForTest(logs, ledger, nil, nil, nil)
	g := &Group{ID: 22, Platform: PlatformOpenAI, RateMultiplier: 1}
	cards := []ChannelModelPricing{{Platform: PlatformOpenAI, Models: []string{alias}, BillingMode: BillingModeToken, InputPrice: float64Ptr(.47e-6)}}
	cs := &ChannelService{fixedPricingCache: populateChannelCache([]Channel{{ID: 9, Status: StatusActive, GroupIDs: []int64{g.ID}, ModelPricing: cards}}, map[int64]string{g.ID: g.Platform})}
	s.resolver = NewModelPricingResolver(cs, s.billingService)
	err := s.RecordUsage(t.Context(), &OpenAIRecordUsageInput{
		Result: &OpenAIForwardResult{RequestID: "chat-alias", Model: alias, UpstreamEndpoint: "/v1/chat/completions", Usage: OpenAIUsage{InputTokens: 1_000_000}},
		APIKey: &APIKey{ID: 7, GroupID: &g.ID, Group: g}, User: &User{ID: 1}, Account: &Account{ID: 3, Platform: g.Platform},
	})
	require.NoError(t, err)
	require.NotNil(t, logs.lastLog)
	require.Equal(t, string(BillingModeToken), *logs.lastLog.BillingMode)
	require.NotNil(t, ledger.lastCmd)
	require.InDelta(t, .47, ledger.lastCmd.BalanceCost, 1e-12)
}

func TestDeepSeekToolNameAsOrdinaryPerRequestAccountStats(t *testing.T) {
	const alias = "deepseek-tools-asr"
	logs, ledger := &openAIRecordUsageLogRepoStub{inserted: true}, &openAIRecordUsageBillingRepoStub{}
	s := newOpenAIRecordUsageServiceWithBillingRepoForTest(logs, ledger, nil, nil, nil)
	p := NewPricingService(s.cfg, nil)
	path := filepath.Join(t.TempDir(), "prices.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"deepseek-tools-asr":{"glory_billing_mode":"per_request","cost_per_request":0.84}}`), 0600))
	require.NoError(t, p.loadPricingData(path))
	s.billingService = NewBillingService(s.cfg, p)
	g := &Group{ID: 22, Platform: PlatformDeepseek, RateMultiplier: 1, AudioSTTPricePerHour: float64Ptr(1000)}
	rules := []AccountStatsPricingRule{{GroupIDs: []int64{g.ID}, Pricing: []ChannelModelPricing{{Models: []string{alias}, Platform: g.Platform, BillingMode: BillingModePerRequest, PerRequestPrice: float64Ptr(7)}}}}
	s.channelService = &ChannelService{fixedPricingCache: populateChannelCache([]Channel{{ID: 9, Status: StatusActive, GroupIDs: []int64{g.ID}, AccountStatsPricingRules: rules}}, map[int64]string{g.ID: g.Platform})}
	err := s.RecordUsage(t.Context(), &OpenAIRecordUsageInput{
		Result: &OpenAIForwardResult{RequestID: "unit-chat-alias", Model: alias, UpstreamEndpoint: "/v1/chat/completions"},
		APIKey: &APIKey{ID: 7, GroupID: &g.ID, Group: g}, User: &User{ID: 1}, Account: &Account{ID: 3, Platform: g.Platform},
	})
	require.NoError(t, err)
	require.NotNil(t, logs.lastLog)
	require.Equal(t, float64Ptr(1), logs.lastLog.BillingUnits)
	require.Equal(t, float64Ptr(7), logs.lastLog.AccountStatsCost)
	require.NotNil(t, ledger.lastCmd)
	require.InDelta(t, .84, ledger.lastCmd.BalanceCost, 1e-12)
}

func TestDeepSeekToolAccountStatsUseNativeQuantity(t *testing.T) {
	model := "deepseek-tools-asr"
	g := &Group{ID: 22, Platform: PlatformDeepseek, AudioSTTPricePerHour: float64Ptr(12), RateMultiplier: 2}
	k := &APIKey{ID: 7, Group: g, GroupID: &g.ID}
	logs, ledger := &openAIRecordUsageLogRepoStub{}, &openAIRecordUsageBillingRepoStub{}
	s := newOpenAIRecordUsageServiceWithBillingRepoForTest(logs, ledger, nil, nil, nil)
	s.channelService = &ChannelService{fixedPricingCache: populateChannelCache([]Channel{{ID: 9, Status: StatusActive, GroupIDs: []int64{22}, AccountStatsPricingRules: []AccountStatsPricingRule{{GroupIDs: []int64{22}, Pricing: []ChannelModelPricing{{Models: []string{model}, Platform: PlatformDeepseek, BillingMode: BillingModePerRequest, PerRequestPrice: float64Ptr(7)}}}}}}, map[int64]string{22: PlatformDeepseek})}
	require.NoError(t, s.RecordUsage(t.Context(), &OpenAIRecordUsageInput{Result: &OpenAIForwardResult{RequestID: "stats", Model: "display-alias", UpstreamEndpoint: "/v1/tools/asr", DeepSeekToolUnits: 90}, APIKey: k, User: &User{ID: 1}, Account: &Account{ID: 3, Platform: PlatformDeepseek, Type: AccountTypeAPIKey}}))
	require.NotNil(t, logs.lastLog.AccountStatsCost)
	require.InDelta(t, .175, *logs.lastLog.AccountStatsCost, 1e-12)
}

func TestDeepSeekToolCardsAndPricePin(t *testing.T) {
	logs, ledger := &openAIRecordUsageLogRepoStub{inserted: true}, &openAIRecordUsageBillingRepoStub{}
	userRate := .5
	s := newOpenAIRecordUsageServiceWithBillingRepoForTest(logs, ledger, nil, nil, &openAIUserGroupRateRepoStub{rate: &userRate})
	p := NewPricingService(s.cfg, nil)
	s.billingService = NewBillingService(s.cfg, p)
	path := filepath.Join(t.TempDir(), "prices.json")
	load := func(rows string) {
		require.NoError(t, os.WriteFile(path, []byte(rows), 0600))
		require.NoError(t, p.loadPricingData(path))
	}
	load(`{"deepseek-tools-asr":{"glory_billing_mode":"per_second","cost_per_second":0.25},"deepseek-tools-search":{"glory_billing_mode":"per_request","cost_per_request":0.9}}`)
	ctx := s.WithRequestCatalog(t.Context())
	load(`{"deepseek-tools-asr":{"glory_billing_mode":"per_second","cost_per_second":99}}`)
	g := &Group{ID: 22, Platform: PlatformDeepseek, RateMultiplier: 3}
	k := &APIKey{ID: 7, Group: g, GroupID: &g.ID}
	invoke := func(model string, units int, total float64, mode BillingMode, scope string) {
		t.Helper()
		err := s.RecordUsage(ctx, &OpenAIRecordUsageInput{Result: &OpenAIForwardResult{RequestID: t.Name() + model, Model: model, UpstreamEndpoint: "/v1/tools/" + strings.TrimPrefix(model, "deepseek-tools-"), DeepSeekToolUnits: units}, APIKey: k, User: &User{ID: 1}, Account: &Account{ID: 3, Platform: PlatformDeepseek, Type: AccountTypeAPIKey}})
		require.NoError(t, err)
		u := logs.lastLog
		require.NotNil(t, u)
		require.NotNil(t, u.BillingUnits)
		require.Equal(t, float64(units), *u.BillingUnits)
		require.Equal(t, string(mode), *u.BillingMode)
		require.InDelta(t, total, u.TotalCost, 1e-12)
		require.InDelta(t, total*.5, u.ActualCost, 1e-12)
		require.Equal(t, .5, u.RateMultiplier)
		require.Equal(t, scope, u.PriceTrace.Basis.Scope)
	}
	invoke("deepseek-tools-asr", 4, 1, BillingModePerSecond, "catalog")
	invoke("deepseek-tools-fetch", 3, 2.7, BillingModePerRequest, "catalog")
	g.AudioSTTPricePerHour = float64Ptr(12)
	invoke("deepseek-tools-asr", 360, 1.2, BillingModePerRequest, "group")
	// Commercial per_request ASR cards are per hour; the meter still records seconds.
	g.ModelPricing = []ChannelModelPricing{{Models: []string{"deepseek-tools-asr"}, BillingMode: BillingModePerRequest, PerRequestPrice: float64Ptr(3)}}
	invoke("deepseek-tools-asr", 360, .3, BillingModePerRequest, "group")
	g.ModelPricing[0].PerRequestPrice = float64Ptr(0)
	invoke("deepseek-tools-asr", 360, 0, BillingModePerRequest, "group")
	cs := &ChannelService{fixedPricingCache: populateChannelCache([]Channel{{ID: 9, Status: StatusActive, GroupIDs: []int64{22}, ModelPricing: []ChannelModelPricing{{Models: []string{"deepseek-tools-tts"}, Platform: PlatformDeepseek, BillingMode: BillingModePerRequest, PerRequestPrice: float64Ptr(160)}}}}, map[int64]string{22: PlatformDeepseek})}
	s.resolver = NewModelPricingResolver(cs, s.billingService)
	invoke("deepseek-tools-tts", 2500, .4, BillingModePerRequest, "channel")
	g.AudioTTSPricePerMillionChars = float64Ptr(0)
	invoke("deepseek-tools-tts", 2500, 0, BillingModePerRequest, "group")
	g.AudioTTSPricePerMillionChars = nil
	g.ModelPricing[0].Models = []string{"deepseek-*"}
	invoke("deepseek-tools-tts", 2500, .4, BillingModePerRequest, "channel")
	cs = &ChannelService{fixedPricingCache: populateChannelCache([]Channel{{ID: 9, Status: StatusActive, GroupIDs: []int64{22}, ModelPricing: []ChannelModelPricing{{Models: []string{"deepseek-tools-*"}, Platform: PlatformDeepseek, BillingMode: BillingModePerRequest, PerRequestPrice: float64Ptr(42)}}}}, map[int64]string{22: PlatformDeepseek})}
	s.resolver = NewModelPricingResolver(cs, s.billingService)
	invoke("deepseek-tools-search", 3, 2.7, BillingModePerRequest, "catalog")
}

type deepSeekToolAudit struct {
	openAIRecordUsageLogRepoStub
	issue *OpsInsertErrorLogInput
}

func (a *deepSeekToolAudit) RecordTariffIssue(_ context.Context, in *OpsInsertErrorLogInput) error {
	a.issue = in
	return nil
}
func TestDeepSeekToolMissingPriceRetainsMeterWithoutDebit(t *testing.T) {
	audit, ledger := &deepSeekToolAudit{}, &openAIRecordUsageBillingRepoStub{}
	s := newOpenAIRecordUsageServiceWithBillingRepoForTest(audit, ledger, nil, nil, nil)
	err := s.RecordUsage(t.Context(), &OpenAIRecordUsageInput{Result: &OpenAIForwardResult{RequestID: "missing", Model: "deepseek-tools-tts", UpstreamEndpoint: "/v1/tools/tts", DeepSeekToolUnits: 15}, APIKey: &APIKey{ID: 7}, User: &User{ID: 1}, Account: &Account{ID: 3, Platform: PlatformDeepseek, Type: AccountTypeAPIKey}})
	require.Error(t, err)
	require.Zero(t, ledger.calls)
	require.Zero(t, audit.calls)
	require.NotNil(t, audit.issue)
	var evidence tariffUsageEvidence
	require.NoError(t, json.Unmarshal([]byte(audit.issue.ErrorBody), &evidence))
	require.Equal(t, 15, evidence.DeepSeekToolUnits)
	require.Equal(t, "deepseek-tools-tts", evidence.BillingModel)
}
