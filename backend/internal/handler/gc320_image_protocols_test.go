//go:build unit

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type gc320ImageProtocolAccountRepo struct {
	service.AccountRepository
	byGroup map[int64][]service.Account
	count   int
	err     error
}

func (s *gc320ImageProtocolAccountRepo) ListSchedulableByGroupID(_ context.Context, groupID int64) ([]service.Account, error) {
	s.count++
	if s.err != nil {
		return nil, s.err
	}
	return s.byGroup[groupID], nil
}

func (s *gc320ImageProtocolAccountRepo) ListByGroup(_ context.Context, groupID int64) ([]service.Account, error) {
	s.count++
	if s.err != nil {
		return nil, s.err
	}
	return s.byGroup[groupID], nil
}

func (s *gc320ImageProtocolAccountRepo) ListModelAvailabilityCandidates(_ context.Context, groupID *int64, _ []string, _ bool) ([]service.Account, error) {
	s.count++
	if s.err != nil {
		return nil, s.err
	}
	if groupID == nil {
		return nil, nil
	}
	return s.byGroup[*groupID], nil
}

type gc320ImageProtocolRouteRepo struct {
	service.CompositeModelRouteRepository
	routes []service.CompositeModelRoute
	count  int
}

func (s *gc320ImageProtocolRouteRepo) ListByGroup(_ context.Context, _ int64, _ bool) ([]service.CompositeModelRoute, error) {
	s.count++
	return s.routes, nil
}

type gc320ImageProtocolItem struct {
	ID                      string   `json:"id"`
	ImageProtocols          []string `json:"image_protocols"`
	ImageProtocolsPresent   bool     `json:"-"`
	ImageProtocolsIsArray   bool     `json:"-"`
	PreferredImageProtocol  string   `json:"preferred_image_protocol"`
	PreferredPresent        bool     `json:"-"`
	PreferredIsJSONNull     bool     `json:"-"`
	ReasoningEffortsPresent bool     `json:"-"`
}

func gc320ImageProtocolsListOrdered(t *testing.T, h *GatewayHandler, group *service.Group, query string) (map[string]gc320ImageProtocolItem, []string) {
	t.Helper()
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/models"+query, nil)
	c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{GroupID: &group.ID, Group: group})
	h.Models(c)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var raw struct {
		Object string                       `json:"object"`
		Data   []map[string]json.RawMessage `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
	out := make(map[string]gc320ImageProtocolItem, len(raw.Data))
	order := make([]string, 0, len(raw.Data))
	for _, entry := range raw.Data {
		var id string
		require.NoError(t, json.Unmarshal(entry["id"], &id))
		order = append(order, id)
		item := gc320ImageProtocolItem{ID: id}
		if protocols, ok := entry["image_protocols"]; ok {
			item.ImageProtocolsPresent = true
			require.NotEqual(t, "null", string(protocols), "image_protocols must never be JSON null (%s)", id)
			require.Equal(t, byte('['), protocols[0], "image_protocols must be an array (%s)", id)
			item.ImageProtocolsIsArray = true
			require.NoError(t, json.Unmarshal(protocols, &item.ImageProtocols))
		}
		if preferred, ok := entry["preferred_image_protocol"]; ok {
			item.PreferredPresent = true
			item.PreferredIsJSONNull = string(preferred) == "null"
			require.False(t, item.PreferredIsJSONNull, "preferred_image_protocol must be omitted, not null (%s)", id)
			require.NoError(t, json.Unmarshal(preferred, &item.PreferredImageProtocol))
		}
		if _, ok := entry["reasoningEfforts"]; ok {
			item.ReasoningEffortsPresent = true
		}
		out[id] = item
	}
	return out, order
}

func gc320ImageProtocolsList(t *testing.T, h *GatewayHandler, group *service.Group, query string) map[string]gc320ImageProtocolItem {
	t.Helper()
	items, _ := gc320ImageProtocolsListOrdered(t, h, group, query)
	return items
}

func gc320CompositeRouteRepo() *gc320ImageProtocolRouteRepo {
	return &gc320ImageProtocolRouteRepo{routes: []service.CompositeModelRoute{
		{ID: 1, GroupID: 9001, PublicModel: "gemini-3-pro-image", MatchType: service.CompositeRouteMatchExact, TargetPlatform: service.PlatformGemini, UpstreamModel: "gemini-3-pro-image", Endpoint: service.CompositeRouteEndpointGemini, Enabled: true},
	}}
}

func gc320CompositeAccounts() []service.Account {
	return []service.Account{
		{ID: 1, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true,
			Credentials: map[string]any{"api_key": "openai-fixture-key", "model_mapping": map[string]any{"*": "*"}}},
		{ID: 2, Platform: service.PlatformGemini, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true,
			Credentials: map[string]any{"api_key": "gemini-fixture-key"}},
	}
}

func gc320ImageGroup(groupID int64) *service.Group {
	return &service.Group{ID: groupID, Platform: service.PlatformComposite, AllowImageGeneration: true}
}

// A01 · 列+协: only the explicit discovery request grows optional image fields;
// the plain listing keeps its exact legacy shape and allowlisted-out models
// never appear in either response. Missing field (unknown / non-image model),
// empty array (proven unavailable) and real candidates stay distinguishable.
func TestGC320A01(t *testing.T) {
	t.Run("discovery_fields_and_plain_regression", func(t *testing.T) { gc320A01DiscoveryFieldsAndPlainRegression(t) })
}

func gc320A01DiscoveryFieldsAndPlainRegression(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const groupID int64 = 9001
	accounts := &gc320ImageProtocolAccountRepo{byGroup: map[int64][]service.Account{groupID: gc320CompositeAccounts()}}
	routes := gc320CompositeRouteRepo()
	h := newGatewayModelsHandlerForTest(accounts, routes)
	group := gc320ImageGroup(groupID)
	plain, plainOrder := gc320ImageProtocolsListOrdered(t, h, group, "")
	for id, item := range plain {
		require.False(t, item.ImageProtocolsPresent, "plain list must not add image_protocols for %s", id)
		require.False(t, item.PreferredPresent, "plain list must not add preferred_image_protocol for %s", id)
	}
	require.Contains(t, plain, "gemini-3-pro-image")
	require.Contains(t, plain, "gemini-nano-banana-3")

	discovery, discoveryOrder := gc320ImageProtocolsListOrdered(t, h, group, "?include=image_protocols")
	require.Equal(t, plainOrder, discoveryOrder, "discovery must not change the visible model set or order")

	// Recognized image models carry real candidates.
	explicit := discovery["gemini-3-pro-image"]
	require.True(t, explicit.ImageProtocolsPresent)
	require.Equal(t, []string{"gemini"}, explicit.ImageProtocols)
	require.Equal(t, "gemini", explicit.PreferredImageProtocol)

	preview := discovery["gemini-3.1-flash-image-preview"]
	require.True(t, preview.ImageProtocolsPresent)
	require.Equal(t, []string{"gemini"}, preview.ImageProtocols)
	require.Equal(t, "gemini", preview.PreferredImageProtocol)

	// Non-image models and wildcard-invented IDs stay metadata-less: the field
	// is absent, never an empty array disguised as a denial.
	for _, id := range []string{"*", "gemini-3-flash", "gemini-3.1-pro-preview"} {
		item, visible := discovery[id]
		require.True(t, visible, "%s must stay in the visible list", id)
		require.False(t, item.ImageProtocolsPresent, "non-image/unknown %s must omit image_protocols", id)
		require.False(t, item.PreferredPresent, "non-image/unknown %s must omit preferred_image_protocol", id)
	}
	require.NotContains(t, discovery, "gemini-3-pro-image-hidden")

	allowlisted := &service.Group{ID: groupID, Platform: service.PlatformComposite, AllowImageGeneration: true,
		ModelAllowlist: service.GroupModelAllowlist{Enabled: true, Models: []string{"gemini-nano-banana-3"}}}
	filtered := gc320ImageProtocolsList(t, h, allowlisted, "?include=image_protocols")
	require.Equal(t, []string{"gemini-nano-banana-3"}, mapKeys(filtered))
	require.Equal(t, []string{"gemini"}, filtered["gemini-nano-banana-3"].ImageProtocols)

	// include 别名不被识别：非 image_protocols 的 include 保持旧响应。
	otherInclude, otherOrder := gc320ImageProtocolsListOrdered(t, h, group, "?include=reasoning")
	for id, item := range otherInclude {
		require.False(t, item.ImageProtocolsPresent, "unrelated include must not add image_protocols for %s", id)
	}
	require.Equal(t, plainOrder, otherOrder)
}

// A02 · 协+池: explicit Gemini routing and the un-routed nano-banana alias both
// resolve to native Gemini, a wildcard OpenAI account cannot steal Gemini, an
// alias follows its effective route family, and an unknown alias without any
// metadata is left unencoded (field absent, user hand-selects) instead of [].
func TestGC320A02(t *testing.T) {
	t.Run("gemini_routing_and_unknown_alias", func(t *testing.T) { gc320A02GeminiRoutingAndUnknownAlias(t) })
}

func gc320A02GeminiRoutingAndUnknownAlias(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const groupID int64 = 9001
	accounts := &gc320ImageProtocolAccountRepo{byGroup: map[int64][]service.Account{groupID: gc320CompositeAccounts()}}
	routes := gc320CompositeRouteRepo()
	h := newGatewayModelsHandlerForTest(accounts, routes)
	group := gc320ImageGroup(groupID)
	discovery := gc320ImageProtocolsList(t, h, group, "?include=image_protocols")

	explicit := discovery["gemini-3-pro-image"]
	require.True(t, explicit.ImageProtocolsPresent)
	require.Equal(t, []string{"gemini"}, explicit.ImageProtocols)
	require.Equal(t, "gemini", explicit.PreferredImageProtocol)

	banana := discovery["gemini-nano-banana-3"]
	require.True(t, banana.ImageProtocolsPresent)
	require.Equal(t, []string{"gemini"}, banana.ImageProtocols)
	require.Equal(t, "gemini", banana.PreferredImageProtocol)

	// An explicit OpenAI route for an aliased public name must advertise the
	// effective route's family, not the alias spelling.
	unknownRoutes := &gc320ImageProtocolRouteRepo{routes: []service.CompositeModelRoute{
		{ID: 2, GroupID: groupID, PublicModel: "gemini-alias-to-openai", MatchType: service.CompositeRouteMatchExact, TargetPlatform: service.PlatformOpenAI, UpstreamModel: "gpt-image-2", Endpoint: service.CompositeRouteEndpointImages, Enabled: true},
	}}
	accounts2 := &gc320ImageProtocolAccountRepo{byGroup: map[int64][]service.Account{groupID: {
		{ID: 1, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true,
			Credentials: map[string]any{"api_key": "openai-fixture-key", "model_mapping": map[string]any{"gemini-alias-to-openai": "gpt-image-2", "unknown-alias-xyz": "unknown-alias-xyz"}}},
	}}}
	h2 := newGatewayModelsHandlerForTest(accounts2, unknownRoutes)
	group2 := gc320ImageGroup(groupID)
	found := gc320ImageProtocolsList(t, h2, group2, "?include=image_protocols")
	alias, present := found["gemini-alias-to-openai"]
	require.True(t, present, "alias must be visible before its protocol is judged")
	require.True(t, alias.ImageProtocolsPresent)
	require.Equal(t, []string{"openai"}, alias.ImageProtocols, "alias must follow the effective route family")
	require.Equal(t, "openai", alias.PreferredImageProtocol)

	unknown, present := found["unknown-alias-xyz"]
	require.True(t, present, "unknown alias must be visible before its protocol is judged")
	require.False(t, unknown.ImageProtocolsPresent, "unknown alias has no metadata: omit image_protocols instead of encoding []")
	require.False(t, unknown.PreferredPresent)
}

func mapKeys(m map[string]gc320ImageProtocolItem) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
