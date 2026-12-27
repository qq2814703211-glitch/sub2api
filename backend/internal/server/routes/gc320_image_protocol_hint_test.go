//go:build unit

package routes

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	servermiddleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type gc320HintAccounts struct {
	service.AccountRepository
	accounts []service.Account
}

func (r gc320HintAccounts) ListModelAvailabilityCandidates(context.Context, *int64, []string, bool) ([]service.Account, error) {
	return r.accounts, nil
}

func (r gc320HintAccounts) ListSchedulableByGroupID(context.Context, int64) ([]service.Account, error) {
	return r.accounts, nil
}

func (r gc320HintAccounts) ListByGroup(context.Context, int64) ([]service.Account, error) {
	return r.accounts, nil
}

func gc320HintGateway(accounts []service.Account, routes []service.CompositeModelRoute, ownership func(context.Context, int64, string) (service.CompositeModelOwnership, error)) (*handler.GatewayHandler, *service.CompositeRouteResolver) {
	resolver := service.NewCompositeRouteResolver(compositeRouteRepoStub{routes: routes})
	resolver.SetModelOwnershipResolver(ownership)
	gatewayService := service.NewGatewayService(
		gc320HintAccounts{accounts: accounts},
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
		nil, nil, nil, nil, nil, nil, nil, nil, nil,
		nil, nil, resolver, nil, nil,
	)
	gateway := handler.NewGatewayHandler(
		gatewayService,
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
		&config.Config{}, nil,
	)
	return gateway, resolver
}

// A04 · 路+池: X-Image-Protocol 提示只能在合法候选内收窄，实达对应处理器；
// 越权/未知/冲突提示必须明确报错且不改路由；无提示的旧调用完全不变；
// 该私有提示绝不转发给上游。
func TestGC320A04ImageProtocolHintRoutesToRealHandler(t *testing.T) {
	t.Run("explicit_route_beats_hint_and_hint_is_private", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		groupID := int64(9101)
		gateway, resolver := gc320HintGateway(
			[]service.Account{{ID: 1, Platform: service.PlatformGrok, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true,
				Credentials: map[string]any{"api_key": "grok-fixture-key"}}},
			[]service.CompositeModelRoute{{ID: 1, GroupID: groupID, PublicModel: "grok-image-alias", MatchType: service.CompositeRouteMatchExact,
				TargetPlatform: service.PlatformGrok, UpstreamModel: "grok-imagine-image", Endpoint: service.CompositeRouteEndpointImages, Enabled: true}},
			nil,
		)
		router := gin.New()
		router.Use(func(c *gin.Context) {
			c.Set(string(servermiddleware.ContextKeyAPIKey), &service.APIKey{ID: 11, GroupID: &groupID,
				Group: &service.Group{ID: groupID, Platform: service.PlatformComposite, AllowImageGeneration: true}})
			c.Next()
		})
		router.Use(compositeTargetPlatformMiddleware(resolver))
		var reached []string
		var upstreamSawHint string
		openAIStub := func(c *gin.Context) { reached = append(reached, "openai") }
		grokStub := func(c *gin.Context) {
			reached = append(reached, "grok")
			upstreamSawHint = c.Request.Header.Get(service.ImageProtocolHintHeader)
		}
		router.POST("/v1/images/generations", func(c *gin.Context) {
			dispatchImagesHandler(c, gateway, openAIStub, grokStub)
		})
		call := func(hint string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPost, "/v1/images/generations",
				strings.NewReader(`{"model":"grok-image-alias","prompt":"draw","n":1}`))
			req.Header.Set("Content-Type", "application/json")
			if hint != "" {
				req.Header.Set(service.ImageProtocolHintHeader, hint)
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			return rec
		}

		// 无提示：旧调用完全不变。
		require.Equal(t, http.StatusOK, call("").Code)
		require.Equal(t, []string{"grok"}, reached)

		// 与显式路由同族的提示：仍然实达 Grok，且提示不出网。
		reached, upstreamSawHint = nil, "unset"
		require.Equal(t, http.StatusOK, call("grok").Code)
		require.Equal(t, []string{"grok"}, reached)
		require.Empty(t, upstreamSawHint, "the private hint must never reach the upstream request")

		// 与显式路由冲突的提示：明确报错，不改路由，不再实达任何处理器。
		reached = nil
		rec := call("openai")
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), "invalid_request_error")
		require.Contains(t, rec.Body.String(), "grok-image-alias")
		require.Contains(t, rec.Body.String(), "openai")
		require.Contains(t, rec.Body.String(), "available: grok", "the explicit route decides the only legal protocol")
		require.Empty(t, reached, "a rejected hint must not reach any upstream handler")

		// Gemini 只能走原生 v1beta 路径，不接受同名提示。
		reached = nil
		rec = call("gemini")
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), "/v1beta")
		require.Empty(t, reached)

		// 未知取值：明确报错。
		rec = call("dall-e")
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		require.Empty(t, reached)
	})

	t.Run("pool_is_narrowed_only_within_legal_candidates", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		groupID := int64(9102)
		accounts := []service.Account{
			{ID: 1, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true,
				Credentials: map[string]any{"api_key": "openai-fixture-key", "model_mapping": map[string]any{"shared-image": "gpt-image-2"}}},
			{ID: 2, Platform: service.PlatformGrok, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true,
				Credentials: map[string]any{"api_key": "grok-fixture-key", "model_mapping": map[string]any{"shared-image": "grok-imagine-image"}}},
		}
		gateway, resolver := gc320HintGateway(accounts, nil,
			func(context.Context, int64, string) (service.CompositeModelOwnership, error) {
				return service.CompositeModelOwnership{Matched: true,
					CandidatePlatforms: []string{service.PlatformGrok, service.PlatformOpenAI}}, nil
			})
		router := gin.New()
		router.Use(func(c *gin.Context) {
			c.Set(string(servermiddleware.ContextKeyAPIKey), &service.APIKey{ID: 12, GroupID: &groupID,
				Group: &service.Group{ID: groupID, Platform: service.PlatformComposite, AllowImageGeneration: true}})
			c.Next()
		})
		router.Use(compositeTargetPlatformMiddleware(resolver))
		var reached []string
		openAIStub := func(c *gin.Context) { reached = append(reached, "openai") }
		grokStub := func(c *gin.Context) { reached = append(reached, "grok") }
		router.POST("/v1/images/generations", func(c *gin.Context) {
			dispatchImagesHandler(c, gateway, openAIStub, grokStub)
		})
		call := func(model, hint string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPost, "/v1/images/generations",
				strings.NewReader(`{"model":"`+model+`","prompt":"draw","n":1}`))
			req.Header.Set("Content-Type", "application/json")
			if hint != "" {
				req.Header.Set(service.ImageProtocolHintHeader, hint)
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			return rec
		}

		require.Equal(t, http.StatusOK, call("shared-image", "grok").Code)
		require.Equal(t, []string{"grok"}, reached, "a legal hint must select the Grok handler for the same path")

		reached = nil
		require.Equal(t, http.StatusOK, call("shared-image", "openai").Code)
		require.Equal(t, []string{"openai"}, reached)

		// 该模型在本组没有 gemini 账号：提示不能扩权。
		reached = nil
		rec := call("shared-image", "gemini")
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		require.Empty(t, reached)
	})
}
