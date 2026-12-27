//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestGC320PersistentReasoningEffortBillingChain 锁定 persistent 日志语义进入
// 计费链（InflightEstimateRequest.ReasoningEffort → useUnifiedTurnPricing/evalEffort
// 与 CalculateCostUnified）后倍率仍为 1×，且固定档倍率正控照常生效。
// 期望值来自 #2483 探针实测：inflight_token ""=0.03 / persistent=0.03 /
// medium=0.0375 / high=0.045；multiturn ""=0.07256 / persistent=0.07256 /
// high=0.10884；unified actual ""=0.014 / persistent=0.014 / medium=0.0175 /
// high=0.021。
func TestGC320PersistentReasoningEffortBillingChain(t *testing.T) {
	svc := newInflightEstimateGateway(t, nil)
	gid := int64(9)
	in, out := 1e-5, 2e-5
	group := &Group{
		ID: gid, Platform: PlatformOpenAI, RateMultiplier: 1,
		ModelPricing: []ChannelModelPricing{{
			Models: []string{"gpt-6.3-astra"}, BillingMode: BillingModeToken,
			InputPrice: &in, OutputPrice: &out,
			ReasoningEffortMultipliers: map[string]float64{"medium": 1.25, "high": 1.5, "max": 3},
		}},
	}
	apiKey := &APIKey{ID: 1, UserID: 1, GroupID: &gid, Group: group, User: &User{ID: 1, Status: StatusActive, Balance: 100}}
	ctx := context.Background()

	inflightToken := func(eff string) float64 {
		cost, ok := svc.EstimateInflightReservation(ctx, apiKey, InflightEstimateRequest{
			Model: "gpt-6.3-astra", BodyBytes: 4000, MaxTokens: 1000, ReasoningEffort: eff,
		})
		require.True(t, ok, "inflight token estimate must be priced for effort=%q", eff)
		return cost
	}
	base := inflightToken("")
	require.InDelta(t, 0.03, base, 1e-12)
	require.InDelta(t, base, inflightToken("persistent"), 1e-12,
		"persistent must not change the inflight estimate (1x)")
	require.InDelta(t, 0.0375, inflightToken("medium"), 1e-12, "fixed tier multiplier must apply")
	require.InDelta(t, 0.045, inflightToken("high"), 1e-12, "fixed tier multiplier must apply")
	require.Greater(t, inflightToken("high"), inflightToken("persistent"))

	inflightMulti := func(eff string) float64 {
		cost, ok := svc.EstimateInflightReservation(ctx, apiKey, InflightEstimateRequest{
			Model: "gpt-6.3-astra", BodyBytes: 4000, MaxTokens: 0, Turns: 2, ExtraTurnBodyBytes: 1024, ReasoningEffort: eff,
		})
		require.True(t, ok, "multiturn inflight estimate must be priced for effort=%q", eff)
		return cost
	}
	multiBase := inflightMulti("")
	require.InDelta(t, 0.07256, multiBase, 1e-12)
	require.InDelta(t, multiBase, inflightMulti("persistent"), 1e-12,
		"persistent must not change the multiturn unified estimate (1x)")
	require.InDelta(t, 0.10884, inflightMulti("high"), 1e-12)
	require.Greater(t, inflightMulti("high"), inflightMulti("persistent"))

	billing := svc.billingService
	unified := func(eff string) float64 {
		b, err := billing.CalculateCostUnified(CostInput{
			Ctx: ctx, Model: "gpt-6.3-astra", GroupID: &gid, Group: group,
			Tokens: UsageTokens{InputTokens: 1000, OutputTokens: 200}, RequestCount: 1,
			RateMultiplier: 1, ReasoningEffort: eff,
		})
		require.NoError(t, err, "CalculateCostUnified effort=%q", eff)
		require.NotNil(t, b)
		return b.ActualCost
	}
	unifiedBase := unified("")
	require.InDelta(t, 0.014, unifiedBase, 1e-12)
	require.InDelta(t, unifiedBase, unified("persistent"), 1e-12,
		"persistent must bill the same as no effort at equal usage (1x)")
	require.InDelta(t, 0.0175, unified("medium"), 1e-12)
	require.InDelta(t, 0.021, unified("high"), 1e-12)
}
