//go:build unit

package handler

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// /v1/responses + 顶层 tools + 「工具调用只能用 Responses」的模型，必须在选号
// 阶段就要求 OpenAIEndpointCapabilityResponses：否则会选到 chat-only 账号，
// 转发层降级到 Chat Completions 后被守卫 400（组 149「对公不降智GPT」21:57:54
// 用户 1058 的 gpt-6.2-sol 请求打到账号 252 的现场）。

func TestOpenAIRequestBodyRequiresResponsesForTools(t *testing.T) {
	const toolsBody = `{"model":"gpt-6.2-sol","input":"hello","tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]}`
	const functionsBody = `{"model":"gpt-6.2-sol","input":"hello","functions":[{"name":"lookup","parameters":{"type":"object"}}]}`
	const noToolsBody = `{"model":"gpt-6.2-sol","input":"hello"}`

	for _, tc := range []struct {
		name  string
		body  string
		model string
		want  bool
	}{
		{"gpt-6.2-sol + tools 需要 Responses", toolsBody, "gpt-6.2-sol", true},
		{"gpt-6.2-sol + legacy functions 需要 Responses", functionsBody, "gpt-6.2-sol", true},
		{"effort 后缀拼写同样命中", toolsBody, "gpt-6.2-sol-high", true},
		{"带厂商前缀的拼写同样命中", toolsBody, "openai/gpt-6.2-sol", true},
		{"gpt-6.1-sol + tools 需要 Responses", toolsBody, "gpt-6.1-sol", true},
		{"gpt-6.1-terra + tools 需要 Responses", toolsBody, "gpt-6.1-terra", true},
		{"gpt-6.2-sol 无 tools 不要求 Responses", noToolsBody, "gpt-6.2-sol", false},
		{"gpt-5.x + tools 不要求 Responses", toolsBody, "gpt-5.6-luna", false},
		// 路由模型取 channel mapping 之后的名字：映射后不再是 Sol 家族时不要求
		// Responses，映射后才变成 Sol 家族时要求 Responses。
		{"channel 映射到非 Sol 模型时不要求 Responses", toolsBody, "gpt-5.6-luna", false},
		{"channel 映射到 Sol 家族时要求 Responses", noToolsBody, "gpt-6.2-sol", false},
		{"空模型不要求 Responses", toolsBody, "", false},
		{"空 body 不要求 Responses", "", "gpt-6.2-sol", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, openAIRequestBodyRequiresResponsesForTools([]byte(tc.body), tc.model))
		})
	}
}

func TestOpenAIRequestBodyHasToolDefinitions(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want bool
	}{
		{"tools 数组非空", `{"tools":[{"type":"function","name":"lookup"}]}`, true},
		{"functions 数组非空", `{"functions":[{"name":"lookup"}]}`, true},
		{"tools 空数组", `{"tools":[]}`, false},
		{"tools 为 null", `{"tools":null}`, false},
		{"tools 类型错误（对象）", `{"tools":{"type":"function"}}`, false},
		{"无工具字段", `{"input":"hello"}`, false},
		{"空 body", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, openAIRequestBodyHasToolDefinitions([]byte(tc.body)))
		})
	}
}

// TestResponsesSolToolsCapabilityRequirement 断言能力判定的组合语义：
// 图片意图与 compact 路径保持现状，只有新增的 tools 条件按模型分流。
func TestResponsesSolToolsCapabilityRequirement(t *testing.T) {
	for _, tc := range []struct {
		name         string
		imageIntent  bool
		needsRespons bool
		platform     string
		want         service.OpenAIEndpointCapability
	}{
		{"tools 条件成立 → Responses", false, true, service.PlatformOpenAI, service.OpenAIEndpointCapabilityResponses},
		{"tools 条件成立但 Grok 平台 → 保持 chat", false, true, service.PlatformGrok, service.OpenAIEndpointCapabilityChatCompletions},
		{"无 tools 且无图片意图 → chat", false, false, service.PlatformOpenAI, service.OpenAIEndpointCapabilityChatCompletions},
		{"图片意图 → Responses（现状不变）", true, false, service.PlatformOpenAI, service.OpenAIEndpointCapabilityResponses},
		{"compact → Responses（现状不变）", false, true, service.PlatformOpenAI, service.OpenAIEndpointCapabilityResponses},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, openAIResponsesRequiredCapabilityForRequest(tc.imageIntent, tc.needsRespons, tc.platform))
		})
	}
}

// TestResponsesSolToolsSchedulingExcludesChatOnlyAccount 是本次修复的端到端
// 断言：chat-only 账号优先级更高（若门控失效必被优先选中），但必须在选号
// 阶段就被排除，请求落到支持 Responses 的账号上。
func TestResponsesSolToolsSchedulingExcludesChatOnlyAccount(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			upstream := newAstraProCapturedUpstream(responsesToolsAnswer(stream))
			accounts := responsesToolsScheduleAccounts(false, true)
			h, repo := newSolToolsFailoverHandler(t, accounts, upstream)
			c, rec := newAstraProFailoverContext(t, responsesToolsScheduleRequest(stream))

			h.Responses(c)

			urls, accountIDs, bodies := upstream.snapshot()
			require.Equal(t, []int64{2}, accountIDs,
				"chat-only 账号（openai_responses_supported=false）必须在选号阶段被排除")
			require.Equal(t, []string{"https://upstream.example/v1/responses"}, urls,
				"请求必须走 Responses 端点，不能被降级到 Chat Completions")
			require.Len(t, bodies, 1)
			require.Equal(t, "gpt-6.2-sol", gjson.GetBytes(bodies[0], "model").String())
			require.Equal(t, http.StatusOK, rec.Code)
			require.NotContains(t, rec.Body.String(), "only supports Chat Completions",
				"不应再由转发层生成 400 守卫文案")
			require.Equal(t, 1, repo.selectorCalls(),
				"chat-only 账号必须在选号阶段就被排除（selector 只调用一次）；"+
					"若降级到转发层再由 failover 换号，selector 会被调用两次")
			require.Empty(t, repo.errorIDs(), "选号排除不是账号故障")
			require.Empty(t, repo.rateLimitedAccountIDs())
		})
	}
}

// TestResponsesSolToolsSchedulingKeepsForceResponsesAccount 证明
// openai_responses_mode=force_responses 的账号不会被误伤。
func TestResponsesSolToolsSchedulingKeepsForceResponsesAccount(t *testing.T) {
	upstream := newAstraProCapturedUpstream(responsesToolsAnswer(false))
	forced := service.Account{
		ID: 1, Name: "force-responses-account",
		Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey,
		Status: service.StatusActive, Schedulable: true, Priority: 0,
		Credentials: map[string]any{
			"api_key": "test-key", "base_url": "https://upstream.example",
		},
		Extra: map[string]any{
			openai_compat.ExtraKeyResponsesMode: string(openai_compat.ResponsesSupportModeForceResponses),
			// 探测标记为 false：mode 必须优先，账号仍然可调度。
			openai_compat.ExtraKeyResponsesSupported: false,
		},
	}
	h, repo := newSolToolsFailoverHandler(t, []service.Account{forced}, upstream)
	c, rec := newAstraProFailoverContext(t, responsesToolsScheduleRequest(false))

	h.Responses(c)

	urls, accountIDs, _ := upstream.snapshot()
	require.Equal(t, []int64{1}, accountIDs, "force_responses 账号必须仍可被选中")
	require.Equal(t, []string{"https://upstream.example/v1/responses"}, urls)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Empty(t, repo.errorIDs())
}

// TestResponsesSolNoToolsSchedulingUnchanged 覆盖「不改变其他请求行为」：
// 无 tools 的 gpt-6.2-sol 请求仍可落到 chat-only 账号（保持现状）。
func TestResponsesSolNoToolsSchedulingUnchanged(t *testing.T) {
	upstream := newAstraProCapturedUpstream(chatCompletionsAnswer())
	accounts := responsesToolsScheduleAccounts(false)
	h, repo := newSolToolsFailoverHandler(t, accounts, upstream)
	c, rec := newAstraProFailoverContext(t,
		`{"model":"gpt-6.2-sol","input":"hello","stream":false}`)

	h.Responses(c)

	urls, accountIDs, _ := upstream.snapshot()
	require.Equal(t, []int64{1}, accountIDs,
		"无 tools 时不要求 Responses，chat-only 账号必须仍可被选中")
	require.Equal(t, []string{"https://upstream.example/v1/chat/completions"}, urls)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Empty(t, repo.errorIDs())
}

// TestResponsesLegacyToolsSchedulingUnchanged 覆盖「模型不要求 Responses」：
// gpt-5.x + tools 仍走 chat-only 账号，能力要求保持现状。
func TestResponsesLegacyToolsSchedulingUnchanged(t *testing.T) {
	upstream := newAstraProCapturedUpstream(chatCompletionsAnswer())
	accounts := responsesToolsScheduleAccounts(false)
	h, repo := newSolToolsFailoverHandler(t, accounts, upstream)
	c, rec := newAstraProFailoverContext(t, `{"model":"gpt-5.6-luna","input":"hello","stream":false,"tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]}`)

	h.Responses(c)

	_, accountIDs, _ := upstream.snapshot()
	require.Equal(t, []int64{1}, accountIDs, "gpt-5.x + tools 不要求 Responses，chat-only 账号保持可选")
	require.Equal(t, http.StatusOK, rec.Code)
	require.Empty(t, repo.errorIDs())
}

// TestResponsesSolToolsSchedulingNoAvailableAccount 覆盖「所有候选都被排除」：
// 返回明确的 no available account 错误，而不是让转发层去生成 400 守卫文案。
func TestResponsesSolToolsSchedulingNoAvailableAccount(t *testing.T) {
	upstream := newAstraProCapturedUpstream()
	accounts := responsesToolsScheduleAccounts(false)
	h, repo := newSolToolsFailoverHandler(t, accounts, upstream)
	c, rec := newAstraProFailoverContext(t, responsesToolsScheduleRequest(false))

	h.Responses(c)

	_, accountIDs, _ := upstream.snapshot()
	require.Empty(t, accountIDs, "不支持 Responses 的账号不能被转发")
	require.NotEqual(t, http.StatusOK, rec.Code)
	require.NotContains(t, rec.Body.String(), "only supports Chat Completions",
		"排除发生在选号阶段，不应出现转发层守卫文案")
	require.NotContains(t, rec.Body.String(), "requires Responses for tool calls")
	require.Empty(t, repo.errorIDs(), "选号排除不是账号故障")
	require.Empty(t, repo.rateLimitedAccountIDs())
}

// TestResponsesSolToolsSchedulingOpsAttribution 把「排除原因可归因」钉在
// 选号错误本身：调度器返回的 ErrNoAvailableAccounts 必须携带
// capability_mismatch，且能通过 handler 的 no-available 判定——这正是
// markOpsRoutingCapacityLimitedIfNoAvailable 打 routing/capacity 归因的门槛。
//
// 这里不走完整 handler 请求：该测试脚手架的服务实例缺少 model-availability
// 诊断所需的配置，classifyNoAccountError 会在诊断缓存里空指针；选号层本身
// 不依赖这些，足以验证归因输入。
func TestResponsesSolToolsSchedulingOpsAttribution(t *testing.T) {
	h, _ := newSolToolsFailoverHandler(t, responsesToolsScheduleAccounts(false), newAstraProCapturedUpstream())
	groupID := int64(3132)
	apiKey := &service.APIKey{
		ID: 99, GroupID: &groupID,
		Group: &service.Group{ID: groupID, Platform: service.PlatformOpenAI},
	}

	_, _, _, err := h.gatewayService.SelectAccountWithSchedulerForCapabilityAlongKeyRoutes(
		context.Background(), apiKey, "", "", "gpt-6.2-sol", nil,
		service.OpenAIUpstreamTransportAny, service.OpenAIEndpointCapabilityResponses,
		false, false, true, service.PlatformOpenAI)

	require.Error(t, err)
	require.ErrorIs(t, err, service.ErrNoAvailableAccounts)
	require.Contains(t, err.Error(), "capability_mismatch",
		"排除原因必须出现在选号错误里，ops 才能按该原因归因")
	require.NotContains(t, err.Error(), "only supports Chat Completions",
		"选号错误里不该出现转发层守卫文案")
	require.True(t, isOpsNoAvailableAccountError(err),
		"该错误必须命中 no-available 判定，才会被标记为 routing capacity limited")
}

func responsesToolsScheduleRequest(stream bool) string {
	return fmt.Sprintf(`{"model":"gpt-6.2-sol","input":"hello","stream":%t,"tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]}`, stream)
}

// responsesToolsScheduleAccounts 每个 flag 生成一个 APIKey 账号，账号 ID 为
// index+1，priority 等于 index（先声明者优先被选中）。
func responsesToolsScheduleAccounts(supported ...bool) []service.Account {
	accounts := make([]service.Account, 0, len(supported))
	for i, value := range supported {
		accounts = append(accounts, service.Account{
			ID: int64(i + 1), Name: fmt.Sprintf("responses-tools-account-%d", i+1),
			Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey,
			Status: service.StatusActive, Schedulable: true, Priority: i,
			Credentials: map[string]any{
				"api_key": "test-key", "base_url": "https://upstream.example",
			},
			Extra: map[string]any{openai_compat.ExtraKeyResponsesSupported: value},
		})
	}
	return accounts
}

func responsesToolsAnswer(stream bool) *http.Response {
	if !stream {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(
				`{"id":"resp_tools","object":"response","model":"gpt-6.2-sol","status":"completed","output":[{"id":"fc_lookup","type":"function_call","call_id":"call_lookup","name":"lookup","arguments":"{}","status":"completed"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
		}
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body: io.NopCloser(strings.NewReader(
			"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_tools\",\"status\":\"in_progress\"}}\n\n" +
				"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_tools\",\"object\":\"response\",\"model\":\"gpt-6.2-sol\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n")),
	}
}

func chatCompletionsAnswer() *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(strings.NewReader(
			`{"id":"chat_sol","model":"gpt-6.2-sol","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)),
	}
}
