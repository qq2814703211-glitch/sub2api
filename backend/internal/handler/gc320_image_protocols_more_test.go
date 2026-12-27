//go:build unit

package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// A03 · 协+模: 具体平台分组（OpenAI / Grok）只公布本组真实可用的协议，
// reasoning 等既有字段原样保留，响应里不出现账号、内部映射模型或 Key。
func TestGC320A03ConcreteGroupProtocols(t *testing.T) {
	t.Run("openai_group_admits_only_openai_family", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		groupID := int64(9201)
		accounts := &gc320ImageProtocolAccountRepo{byGroup: map[int64][]service.Account{groupID: {
			{ID: 11, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true,
				Credentials: map[string]any{"api_key": "openai-fixture-key", "base_url": "https://compatible.example/v1",
					"model_mapping": map[string]any{
						"public-image": "gpt-image-2",
						"gpt-image-2":  "gpt-image-2",
						// OpenAI 兼容 Images 入口（validateCompatibleImagesModel）实际接受
						// 这些族：gemini 兼容族、seedream 族、grok 族。它们在无提示时确实
						// 200 出网，因此本组的合法协议就是 openai（不是 gemini，也不是省略）。
						"gemini-3.1-flash-image": "gemini-3.1-flash-image",
						"gemini-nano-banana-3":   "gemini-nano-banana-3",
						"seedream-3.0":           "seedream-3.0",
						"grok-imagine-image":     "grok-imagine-image",
					}}},
		}}}
		h := newGatewayModelsHandlerForTest(accounts)
		group := &service.Group{ID: groupID, Platform: service.PlatformOpenAI, AllowImageGeneration: true}
		found := gc320ImageProtocolsList(t, h, group, "?include=image_protocols")
		rec := gc320CaptureRawList(t, h, group, "?include=image_protocols")

		require.Equal(t, []string{"openai"}, found["gpt-image-2"].ImageProtocols)
		require.Equal(t, "openai", found["gpt-image-2"].PreferredImageProtocol)
		// 未知族别名（public-image → gpt-image-2 的映射只有账号配置知道）：
		// 与 composite 的未知别名同规——省略字段，交用户手选，不凭映射猜族。
		require.Contains(t, found, "public-image")
		require.False(t, found["public-image"].ImageProtocolsPresent,
			"an alias with no model-name family evidence must be omitted, not guessed from the account mapping")

		// 本组入口实际能服务的兼容族模型：发现必须给出 openai，且不能是 gemini 或字段缺失。
		for _, model := range []string{"gemini-3.1-flash-image", "gemini-nano-banana-3", "seedream-3.0", "grok-imagine-image"} {
			require.Contains(t, found, model, "%s must be in the visible list before its protocol is judged", model)
			require.True(t, found[model].ImageProtocolsPresent,
				"an OpenAI-compatible group serves %s through /v1/images; discovery must not omit the field", model)
			require.Equal(t, []string{"openai"}, found[model].ImageProtocols, model)
			require.Equal(t, "openai", found[model].PreferredImageProtocol, model)
		}

		// 不泄露账号、内部映射目标与 Key。
		for _, secret := range []string{"openai-fixture-key", "compatible.example", "\"account_id\"", "\"accountID\""} {
			require.NotContains(t, rec, secret)
		}
	})

	t.Run("grok_group_admits_only_grok_family", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		groupID := int64(9202)
		accounts := &gc320ImageProtocolAccountRepo{byGroup: map[int64][]service.Account{groupID: {
			{ID: 21, Platform: service.PlatformGrok, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true,
				Credentials: map[string]any{"api_key": "grok-fixture-key",
					"model_mapping": map[string]any{
						"grok-imagine-image-2.0": "grok-imagine-image-2.0",
						// Grok 媒体入口没有模型族谓词：gpt-image-2 在无提示时确实 200 出网，
						// 因此本组给出的协议是 grok；文本/视频模型不得从名称猜成可用。
						"gpt-image-2":        "gpt-image-2",
						"grok-4.7":           "grok-4.7",
						"grok-imagine-video": "grok-imagine-video",
						"gpp-image-alias":    "gpt-image-2",
					}}},
		}}}
		h := newGatewayModelsHandlerForTest(accounts)
		group := &service.Group{ID: groupID, Platform: service.PlatformGrok, AllowImageGeneration: true}
		found := gc320ImageProtocolsList(t, h, group, "?include=image_protocols")
		rec := gc320CaptureRawList(t, h, group, "?include=image_protocols")

		item := found["grok-imagine-image-2.0"]
		require.True(t, item.ImageProtocolsPresent)
		require.Equal(t, []string{"grok"}, item.ImageProtocols)
		require.Equal(t, "grok", item.PreferredImageProtocol)

		require.Contains(t, found, "gpt-image-2")
		require.True(t, found["gpt-image-2"].ImageProtocolsPresent,
			"the Grok images entry serves gpt-image-2; discovery must report grok instead of omitting it")
		require.Equal(t, []string{"grok"}, found["gpt-image-2"].ImageProtocols)
		require.Equal(t, "grok", found["gpt-image-2"].PreferredImageProtocol)

		require.Contains(t, found, "gpp-image-alias")
		require.False(t, found["gpp-image-alias"].ImageProtocolsPresent,
			"a Grok group must not advertise a protocol for an alias with no family evidence")
		for _, model := range []string{"grok-4.7", "grok-imagine-video"} {
			require.Contains(t, found, model)
			require.False(t, found[model].ImageProtocolsPresent,
				"a text/video model must not be guessed image-capable from its name (%s)", model)
		}
		require.NotContains(t, rec, "grok-fixture-key")
	})

	t.Run("reasoning_fields_survive_the_decoration", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		groupID := int64(9203)
		accounts := &gc320ImageProtocolAccountRepo{byGroup: map[int64][]service.Account{groupID: {
			{ID: 31, Platform: service.PlatformGrok, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true,
				Credentials: map[string]any{"api_key": "grok-fixture-key",
					"model_mapping": map[string]any{"grok-4.7": "grok-4.7", "grok-imagine-image": "grok-imagine-image"}}},
		}}}
		h := newGatewayModelsHandlerForTest(accounts)
		group := &service.Group{ID: groupID, Platform: service.PlatformGrok, AllowImageGeneration: true}
		found := gc320ImageProtocolsList(t, h, group, "?include=image_protocols")
		require.True(t, found["grok-4.7"].ReasoningEffortsPresent,
			"reasoningEfforts must be preserved on the discovery response")
		require.False(t, found["grok-4.7"].ImageProtocolsPresent, "a text model still carries no image protocol")
		require.Equal(t, []string{"grok"}, found["grok-imagine-image"].ImageProtocols)
	})
}

// A05 · 列+协: 一次请求只读一次分组路由与一次账号候选，不随可见模型数量增长；
// 账号读取失败时不伪造全可用（也不伪造无权）。
func TestGC320A05BatchSnapshotAndReadFailure(t *testing.T) {
	t.Run("one_snapshot_regardless_of_model_count", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		measure := func(models []string) (int, int) {
			groupID := int64(9301)
			mapping := make(map[string]any, len(models))
			for _, model := range models {
				mapping[model] = model
			}
			accounts := &gc320ImageProtocolAccountRepo{byGroup: map[int64][]service.Account{groupID: {
				{ID: 41, Platform: service.PlatformGemini, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true,
					Credentials: map[string]any{"api_key": "gemini-fixture-key", "model_mapping": mapping}},
			}}}
			routes := &gc320ImageProtocolRouteRepo{}
			h := newGatewayModelsHandlerForTest(accounts, routes)
			group := gc320ImageGroup(groupID)
			found := gc320ImageProtocolsList(t, h, group, "?include=image_protocols")
			require.Len(t, found, len(models))
			for _, model := range models {
				if _, ok := service.ImageProtocolPlatform(service.ImageProtocolGemini); !ok {
					t.Fatal("gemini protocol constant must map to a platform")
				}
				if isGeminiFamilyModelForSnapshotTest(model) {
					require.Equal(t, []string{"gemini"}, found[model].ImageProtocols, model)
				} else {
					require.False(t, found[model].ImageProtocolsPresent,
						"%s is not a Gemini image model; a Gemini-only group carries no protocol for it", model)
				}
			}
			return accounts.count, routes.count
		}
		smallAccountReads, smallRouteReads := measure([]string{"gemini-3-pro-image", "gemini-3.1-flash-image"})
		largeModels := []string{
			"gemini-3-pro-image", "gemini-3-pro-image-preview", "gemini-3.1-flash-image",
			"gemini-3.1-flash-image-preview", "gemini-3.1-flash-lite-image",
			"gemini-nano-banana-2.1", "gemini-nano-banana-3",
		}
		largeAccountReads, largeRouteReads := measure(largeModels)
		require.Equal(t, smallRouteReads, largeRouteReads,
			"the group route snapshot must be read once per request, not once per model")
		require.Equal(t, smallAccountReads, largeAccountReads,
			"the account candidate snapshot must be read once per request, not once per model")
	})
	t.Run("account_read_failure_never_fabricates_availability", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		groupID := int64(9302)
		accounts := &gc320ImageProtocolAccountRepo{err: fmt.Errorf("account repo unavailable"),
			byGroup: map[int64][]service.Account{groupID: gc320CompositeAccounts()}}
		routes := gc320CompositeRouteRepo()
		h := newGatewayModelsHandlerForTest(accounts, routes)
		group := gc320ImageGroup(groupID)
		found := gc320ImageProtocolsList(t, h, group, "?include=image_protocols")
		require.NotEmpty(t, found, "the visible model set itself is unchanged by the discovery fields")
		for id, item := range found {
			require.False(t, item.ImageProtocolsPresent,
				"a failed account read must omit image_protocols for %s instead of claiming availability", id)
			require.False(t, item.PreferredPresent, "no preferred protocol may be invented for %s", id)
		}
	})
}

func gc320CaptureRawList(t *testing.T, h *GatewayHandler, group *service.Group, query string) string {
	t.Helper()
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/models"+query, nil)
	c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{GroupID: &group.ID, Group: group})
	h.Models(c)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	return rec.Body.String()
}

var _ = context.Background
var _ = json.Marshal
var _ = strings.TrimSpace

// isGeminiFamilyModelForSnapshotTest 判断快照量测里哪些模型属于 Gemini 原生生图族。
func isGeminiFamilyModelForSnapshotTest(model string) bool {
	switch model {
	case "gemini-3-pro-image", "gemini-3-pro-image-preview", "gemini-3.1-flash-image",
		"gemini-3.1-flash-image-preview", "gemini-3.1-flash-lite-image",
		"gemini-nano-banana-2.1", "gemini-nano-banana-3":
		return true
	}
	return false
}
