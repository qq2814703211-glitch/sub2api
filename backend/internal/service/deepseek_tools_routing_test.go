package service

import (
	"github.com/stretchr/testify/require"
	"testing"
)

func TestDeepSeekToolsRouteCandidatesExcludeOtherPlatforms(t *testing.T) {
	groups := &routeTestGroups{groups: map[int64]*Group{1: {ID: 1, Platform: PlatformDeepseek, Status: StatusActive, ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: []string{"custom-public"}}}, 2: {ID: 2, Platform: PlatformOpenAI, Status: StatusActive}}}
	key := &APIKey{Group: groups.groups[1], GroupID: &groups.groups[1].ID, RouteGroupIDs: []int64{1, 2}, User: &User{ID: 9, Status: StatusActive}}
	repo := &routeTestAccounts{byGroup: map[int64][]Account{1: {{Platform: PlatformDeepseek, Type: AccountTypeAPIKey, Credentials: map[string]any{"model_mapping": map[string]any{"custom-public": "alias"}}}}, 2: {{Platform: PlatformOpenAI}}}}
	gateway := &OpenAIGatewayService{accountRepo: repo}
	ctx, models, err := gateway.PrepareDeepSeekToolsRouting(t.Context(), key, "", []string{"default"})
	require.NoError(t, err)
	require.Equal(t, []string{"custom-public"}, models)
	resolver := keyRouteResolver{groups: groups.GetByIDLite, accounts: repo}
	routes, err := resolver.candidates(ctx, key, models[0], PlatformOpenAI)
	require.NoError(t, err)
	require.Len(t, routes, 1)
	require.Equal(t, PlatformDeepseek, routes[0].key.Group.Platform)
	// A compatible OpenAI fallback is still forbidden when the DeepSeek pool empties.
	repo.byGroup[1] = nil
	_, err = resolver.candidates(ctx, key, models[0], PlatformOpenAI)
	require.ErrorIs(t, err, ErrNoAvailableAccounts)
}
func TestDeepSeekToolReservationUsesSelectedGroupAndNativeSKU(t *testing.T) {
	price := 30.0
	g := &Group{ID: 41, Platform: PlatformDeepseek, RateMultiplier: 2, OCRPricePer1kPages: &price}
	k := &APIKey{Group: g, GroupID: &g.ID, User: &User{ID: 42}}
	gateway := &OpenAIGatewayService{}
	other := *g
	other.ID = 43
	base := (&RequestCatalog{}).WithPricingGroup(&other).Context(t.Context())
	cost, ok := gateway.EstimateInflightReservation(base, k, InflightEstimateRequest{Model: "custom-chat-model", NativeToolSKU: "deepseek-tools-ocr", Units: 3})
	require.True(t, ok)
	require.InDelta(t, 0.18, cost, 1e-12)
}
