package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 受控 fixture：需求清单 L121–125 的真实上游原文（NewAPI 中转返回给 Glory 的报错）。
const (
	openAIChatGoUnmarshalFixture      = `json: cannot unmarshal string into Go struct field GeneralOpenAIRequest.max_tokens of type uint (request id: 20261226-chat-rid)`
	openAIMessagesGoUnmarshalFixture  = `json: cannot unmarshal string into Go struct field .requestFields.max_tokens of type uint (request id: 20261226-msg-rid)`
	openAIResponsesGoUnmarshalFixture = `json: cannot unmarshal string into Go struct field OpenAIResponsesRequest.max_output_tokens of type uint (request id: 20261226-resp-rid)`
	openAIMaxTokensLimitFixture       = `invalid params, model[MiniMax-M4] does not support max tokens > 262144 (2013) (request id: 20261226-limit-rid)`
)

func TestWriteOpenAIUpstreamClientError_NormalizesGoUnmarshal(t *testing.T) {
	cases := []struct {
		name        string
		msg         string
		wantParam   string
		wantReqID   string
		wantMessage string
	}{
		{
			name:        "chat_completions",
			msg:         openAIChatGoUnmarshalFixture,
			wantParam:   "max_tokens",
			wantReqID:   "20261226-chat-rid",
			wantMessage: "Invalid type for 'max_tokens': expected integer.",
		},
		{
			name:        "messages",
			msg:         openAIMessagesGoUnmarshalFixture,
			wantParam:   "max_tokens",
			wantReqID:   "20261226-msg-rid",
			wantMessage: "Invalid type for 'max_tokens': expected integer.",
		},
		{
			name:        "responses",
			msg:         openAIResponsesGoUnmarshalFixture,
			wantParam:   "max_output_tokens",
			wantReqID:   "20261226-resp-rid",
			wantMessage: "Invalid type for 'max_output_tokens': expected integer.",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, rec := newOpenAIUpstreamErrorTestContext(t)
			c.Writer.Header().Set("X-Request-Id", "gateway-req-keep")

			WriteOpenAIUpstreamClientError(c, http.StatusBadRequest, nil, tc.msg, nil)

			require.Equal(t, http.StatusBadRequest, rec.Code)
			body := rec.Body.String()
			require.Equal(t, "invalid_request_error", gjson.Get(body, "error.type").String())
			require.Equal(t, tc.wantParam, gjson.Get(body, "error.param").String())
			require.Equal(t, "invalid_type", gjson.Get(body, "error.code").String())
			require.Equal(t, tc.wantMessage, gjson.Get(body, "error.message").String())
			require.NotContains(t, body, "json: cannot unmarshal")
			require.NotContains(t, body, "Go struct field")
			require.NotContains(t, body, "request id")
			require.NotContains(t, body, "GeneralOpenAIRequest")
			require.NotContains(t, body, "OpenAIResponsesRequest")
			require.NotContains(t, body, "requestFields")

			require.Equal(t, tc.wantReqID, rec.Header().Get("X-Upstream-Request-Id"))
			require.Equal(t, "gateway-req-keep", rec.Header().Get("X-Request-Id"),
				"不得覆盖网关自己的 X-Request-Id")
		})
	}
}

func TestWriteOpenAIUpstreamClientError_StripsRequestIDKeepsBody(t *testing.T) {
	c, rec := newOpenAIUpstreamErrorTestContext(t)
	c.Writer.Header().Set("X-Request-Id", "gateway-req-keep")

	WriteOpenAIUpstreamClientError(c, http.StatusBadRequest, nil, openAIMaxTokensLimitFixture, nil)

	body := rec.Body.String()
	require.Equal(t, "invalid_request_error", gjson.Get(body, "error.type").String())
	require.Equal(t, "invalid params, model[MiniMax-M4] does not support max tokens > 262144 (2013)",
		gjson.Get(body, "error.message").String())
	require.NotContains(t, body, "request id")
	require.NotContains(t, body, "20261226-limit-rid")
	require.False(t, gjson.Get(body, "error.param").Exists())
	require.False(t, gjson.Get(body, "error.code").Exists())
	require.Equal(t, "20261226-limit-rid", rec.Header().Get("X-Upstream-Request-Id"))
	require.Equal(t, "gateway-req-keep", rec.Header().Get("X-Request-Id"))
}

// 原样保留既有 envelope 信息：上游已给 type/code/param 且不是 Go 原文时只剥 request id。
func TestWriteOpenAIUpstreamClientError_KeepsExistingEnvelopeOnPlainMessage(t *testing.T) {
	c, rec := newOpenAIUpstreamErrorTestContext(t)
	body := []byte(`{"error":{"type":"invalid_request_error","code":"invalid_value","param":"top_p","message":"x (request id: rid-1)"}}`)

	WriteOpenAIUpstreamClientError(c, http.StatusBadRequest, body, "top_p must be within [0,1] (request id: rid-1)", nil)

	out := rec.Body.String()
	require.Equal(t, "invalid_request_error", gjson.Get(out, "error.type").String())
	require.Equal(t, "invalid_value", gjson.Get(out, "error.code").String())
	require.Equal(t, "top_p", gjson.Get(out, "error.param").String())
	require.Equal(t, "top_p must be within [0,1]", gjson.Get(out, "error.message").String())
	require.Equal(t, "rid-1", rec.Header().Get("X-Upstream-Request-Id"))
}

func TestOpenAIUpstreamErrorNormalize_ResponsesCleansUnmarshalAndKeepsOpsRaw(t *testing.T) {
	c, rec := newOpenAIUpstreamErrorTestContext(t)
	c.Writer.Header().Set("X-Request-Id", "gateway-req-keep")
	svc := &OpenAIGatewayService{cfg: &config.Config{}}
	upstreamBody := `{"error":{"message":"` + openAIResponsesGoUnmarshalFixture + `","type":"upstream_error"}}`

	_, err := svc.handleErrorResponse(
		context.Background(),
		newOpenAIUpstreamErrorResponse(http.StatusBadRequest, upstreamBody),
		c, newOpenAIUpstreamErrorTestAccount(), nil,
	)
	require.Error(t, err)

	out := rec.Body.String()
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Equal(t, "invalid_request_error", gjson.Get(out, "error.type").String())
	require.Equal(t, "max_output_tokens", gjson.Get(out, "error.param").String())
	require.Equal(t, "invalid_type", gjson.Get(out, "error.code").String())
	require.Equal(t, "Invalid type for 'max_output_tokens': expected integer.", gjson.Get(out, "error.message").String())
	require.NotContains(t, out, "request id")
	require.NotContains(t, out, "Go struct field")
	require.Equal(t, "20261226-resp-rid", rec.Header().Get("X-Upstream-Request-Id"))
	require.Equal(t, "gateway-req-keep", rec.Header().Get("X-Request-Id"))

	// ops 保留原始上游消息（含 Go 原文与 request id）。
	opsMsg, _ := c.Get(OpsUpstreamErrorMessageKey)
	require.Equal(t, openAIResponsesGoUnmarshalFixture, opsMsg)
}

func TestOpenAIUpstreamErrorNormalize_CompatCleansUnmarshalForChatAndMessages(t *testing.T) {
	t.Run("chat_completions", func(t *testing.T) {
		c, rec := newOpenAIUpstreamErrorTestContext(t)
		c.Writer.Header().Set("X-Request-Id", "gateway-req-keep")
		svc := &OpenAIGatewayService{cfg: &config.Config{}}
		upstreamBody := `{"error":{"message":"` + openAIChatGoUnmarshalFixture + `","type":"upstream_error"}}`

		_, err := svc.handleCompatErrorResponse(
			newOpenAIUpstreamErrorResponse(http.StatusBadRequest, upstreamBody),
			c, newOpenAIUpstreamErrorTestAccount(), writeChatCompletionsErrorWithCode,
		)
		require.Error(t, err)

		out := rec.Body.String()
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.Equal(t, "invalid_request_error", gjson.Get(out, "error.type").String())
		require.Equal(t, "invalid_type", gjson.Get(out, "error.code").String())
		require.Equal(t, "max_tokens", gjson.Get(out, "error.param").String())
		require.Equal(t, "Invalid type for 'max_tokens': expected integer.", gjson.Get(out, "error.message").String())
		require.NotContains(t, out, "request id")
		require.NotContains(t, out, "Go struct field")
		require.Equal(t, "20261226-chat-rid", rec.Header().Get("X-Upstream-Request-Id"))
		require.Equal(t, "gateway-req-keep", rec.Header().Get("X-Request-Id"))
		opsMsg, _ := c.Get(OpsUpstreamErrorMessageKey)
		require.Equal(t, openAIChatGoUnmarshalFixture, opsMsg)
	})

	t.Run("messages", func(t *testing.T) {
		c, rec := newOpenAIUpstreamErrorTestContext(t)
		c.Writer.Header().Set("X-Request-Id", "gateway-req-keep")
		svc := &OpenAIGatewayService{cfg: &config.Config{}}
		upstreamBody := `{"error":{"message":"` + openAIMessagesGoUnmarshalFixture + `","type":"upstream_error"}}`
		account := &Account{ID: 2, Platform: PlatformMiniMax, Type: AccountTypeAPIKey, Name: "mm"}

		_, err := svc.handleCompatErrorResponse(
			newOpenAIUpstreamErrorResponse(http.StatusBadRequest, upstreamBody),
			c, account, writeAnthropicErrorWithCode,
		)
		require.Error(t, err)

		out := rec.Body.String()
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.Equal(t, "error", gjson.Get(out, "type").String())
		require.Equal(t, "invalid_request_error", gjson.Get(out, "error.type").String())
		require.Equal(t, "invalid_type", gjson.Get(out, "error.code").String())
		require.Equal(t, "max_tokens", gjson.Get(out, "error.param").String())
		require.Equal(t, "Invalid type for 'max_tokens': expected integer.", gjson.Get(out, "error.message").String())
		require.NotContains(t, out, "request id")
		require.NotContains(t, out, "Go struct field")
		require.NotContains(t, out, "requestFields")
		require.Equal(t, "20261226-msg-rid", rec.Header().Get("X-Upstream-Request-Id"))
		require.Equal(t, "gateway-req-keep", rec.Header().Get("X-Request-Id"))
		opsMsg, _ := c.Get(OpsUpstreamErrorMessageKey)
		require.Equal(t, openAIMessagesGoUnmarshalFixture, opsMsg)
	})
}

func TestOpenAIUpstreamErrorNormalize_CompatPlainLimitMessageStripsRequestID(t *testing.T) {
	c, rec := newOpenAIUpstreamErrorTestContext(t)
	svc := &OpenAIGatewayService{cfg: &config.Config{}}
	account := &Account{ID: 3, Platform: PlatformMiniMax, Type: AccountTypeAPIKey, Name: "mm"}
	upstreamBody := `{"error":{"message":"` + openAIMaxTokensLimitFixture + `","type":"invalid_request_error"}}`

	_, err := svc.handleCompatErrorResponse(
		newOpenAIUpstreamErrorResponse(http.StatusBadRequest, upstreamBody),
		c, account, writeAnthropicErrorWithCode,
	)
	require.Error(t, err)

	out := rec.Body.String()
	require.Equal(t, "invalid_request_error", gjson.Get(out, "error.type").String())
	require.Equal(t, "invalid params, model[MiniMax-M4] does not support max tokens > 262144 (2013)",
		gjson.Get(out, "error.message").String())
	require.NotContains(t, out, "request id")
	require.Equal(t, "20261226-limit-rid", rec.Header().Get("X-Upstream-Request-Id"))
	require.False(t, gjson.Get(out, "error.param").Exists())
	opsMsg, _ := c.Get(OpsUpstreamErrorMessageKey)
	require.Equal(t, openAIMaxTokensLimitFixture, opsMsg)
}

// message 里没有 (request id) 时，回退透传上游响应头 x-request-id；仍不改网关自身 X-Request-Id。
func TestOpenAIUpstreamErrorNormalize_FallsBackToUpstreamResponseHeader(t *testing.T) {
	c, rec := newOpenAIUpstreamErrorTestContext(t)
	c.Writer.Header().Set("X-Request-Id", "gateway-req-keep")
	svc := &OpenAIGatewayService{cfg: &config.Config{}}
	resp := newOpenAIUpstreamErrorResponse(http.StatusBadRequest, `{"error":{"message":"top_p must be within [0,1]"}}`)
	resp.Header.Set("X-Request-Id", "upstream-header-rid")

	_, err := svc.handleCompatErrorResponse(resp, c, newOpenAIUpstreamErrorTestAccount(), writeChatCompletionsErrorWithCode)
	require.Error(t, err)

	out := rec.Body.String()
	require.Equal(t, "top_p must be within [0,1]", gjson.Get(out, "error.message").String())
	require.Equal(t, "upstream-header-rid", rec.Header().Get("X-Upstream-Request-Id"))
	require.Equal(t, "gateway-req-keep", rec.Header().Get("X-Request-Id"))
}

// 归一后的 param 是一次性的：随后同请求再写一条普通错误时不得带上旧的 error.param。
func TestOpenAIUpstreamErrorNormalize_NormalizedParamDoesNotLeakToNextWrite(t *testing.T) {
	c, rec := newOpenAIUpstreamErrorTestContext(t)
	svc := &OpenAIGatewayService{cfg: &config.Config{}}
	upstreamBody := `{"error":{"message":"` + openAIChatGoUnmarshalFixture + `","type":"upstream_error"}}`

	_, _ = svc.handleCompatErrorResponse(
		newOpenAIUpstreamErrorResponse(http.StatusBadRequest, upstreamBody),
		c, newOpenAIUpstreamErrorTestAccount(), writeChatCompletionsErrorWithCode,
	)
	require.Equal(t, "max_tokens", gjson.Get(rec.Body.String(), "error.param").String())

	rec2 := httptest.NewRecorder()
	c2, _ := gin.CreateTestContext(rec2)
	c2.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	c2.Set(openAIUpstreamErrorParamContextKey, "max_tokens")
	writeOpenAIErrorWithCode(c2, http.StatusBadRequest, "invalid_request_error", "first", "")
	require.Equal(t, "max_tokens", gjson.Get(rec2.Body.String(), "error.param").String())

	rec3 := httptest.NewRecorder()
	c3, _ := gin.CreateTestContext(rec3)
	c3.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	writeOpenAIErrorWithCode(c3, http.StatusBadRequest, "invalid_request_error", "second", "")
	require.False(t, gjson.Get(rec3.Body.String(), "error.param").Exists())
}

// 4A passthrough 收尾：handleErrorResponse / handleCompatErrorResponse 的
// error_passthrough_rules 命中分支里，errMsg 若来自上游提取器（passthrough_body=true
// 或未配置 CustomMessage），必须走同一套 4A egress 归一（剥尾部 request id + 写
// X-Upstream-Request-Id + Go unmarshal 原文改写）；CustomMessage 是管理员自定义
// 文案，原样输出、不解析、不把字面 request-id 搬进 header。
func newOpenAIUpstreamErrorNormalizePassthroughRule(passthroughBody bool, customMessage *string, responseCode *int) *model.ErrorPassthroughRule {
	return &model.ErrorPassthroughRule{
		ID:              1,
		Name:            "normalize-passthrough",
		Enabled:         true,
		Priority:        1,
		ErrorCodes:      []int{http.StatusBadRequest},
		MatchMode:       model.MatchModeAny,
		PassthroughBody: passthroughBody,
		ResponseCode:    responseCode,
		CustomMessage:   customMessage,
	}
}

func bindOpenAIUpstreamErrorNormalizePassthroughRule(t *testing.T, c *gin.Context, rule *model.ErrorPassthroughRule) {
	t.Helper()
	ruleSvc := &ErrorPassthroughService{}
	ruleSvc.setLocalCache([]*model.ErrorPassthroughRule{rule})
	BindErrorPassthroughService(c, ruleSvc)
}

func TestOpenAIUpstreamErrorNormalize_PassthroughBodyResponsesCleansUnmarshal(t *testing.T) {
	c, rec := newOpenAIUpstreamErrorTestContext(t)
	c.Writer.Header().Set("X-Request-Id", "gateway-req-keep")
	bindOpenAIUpstreamErrorNormalizePassthroughRule(t, c, newOpenAIUpstreamErrorNormalizePassthroughRule(true, nil, nil))
	svc := &OpenAIGatewayService{cfg: &config.Config{}}
	upstreamBody := `{"error":{"message":"` + openAIResponsesGoUnmarshalFixture + `","type":"upstream_error"}}`

	_, err := svc.handleErrorResponse(
		context.Background(),
		newOpenAIUpstreamErrorResponse(http.StatusBadRequest, upstreamBody),
		c, newOpenAIUpstreamErrorTestAccount(), nil,
	)
	require.Error(t, err)

	out := rec.Body.String()
	require.Equal(t, http.StatusBadRequest, rec.Code, "命中规则时 status 保持原值")
	require.Equal(t, "invalid_request_error", gjson.Get(out, "error.type").String())
	require.Equal(t, "invalid_type", gjson.Get(out, "error.code").String())
	require.Equal(t, "max_output_tokens", gjson.Get(out, "error.param").String())
	require.Equal(t, "Invalid type for 'max_output_tokens': expected integer.", gjson.Get(out, "error.message").String())
	require.NotContains(t, out, "request id")
	require.NotContains(t, out, "Go struct field")
	require.Equal(t, "20261226-resp-rid", rec.Header().Get("X-Upstream-Request-Id"))
	require.Equal(t, "gateway-req-keep", rec.Header().Get("X-Request-Id"))

	opsMsg, _ := c.Get(OpsUpstreamErrorMessageKey)
	require.Equal(t, openAIResponsesGoUnmarshalFixture, opsMsg, "ops 必须保留未清洗的上游原文")
}

func TestOpenAIUpstreamErrorNormalize_PassthroughBodyCompatCleansUnmarshal(t *testing.T) {
	t.Run("chat_completions", func(t *testing.T) {
		c, rec := newOpenAIUpstreamErrorTestContext(t)
		c.Writer.Header().Set("X-Request-Id", "gateway-req-keep")
		bindOpenAIUpstreamErrorNormalizePassthroughRule(t, c, newOpenAIUpstreamErrorNormalizePassthroughRule(true, nil, nil))
		svc := &OpenAIGatewayService{cfg: &config.Config{}}
		upstreamBody := `{"error":{"message":"` + openAIChatGoUnmarshalFixture + `","type":"upstream_error"}}`

		_, err := svc.handleCompatErrorResponse(
			newOpenAIUpstreamErrorResponse(http.StatusBadRequest, upstreamBody),
			c, newOpenAIUpstreamErrorTestAccount(), writeChatCompletionsErrorWithCode,
		)
		require.Error(t, err)

		out := rec.Body.String()
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.Equal(t, "invalid_request_error", gjson.Get(out, "error.type").String())
		require.Equal(t, "invalid_type", gjson.Get(out, "error.code").String())
		require.Equal(t, "max_tokens", gjson.Get(out, "error.param").String())
		require.Equal(t, "Invalid type for 'max_tokens': expected integer.", gjson.Get(out, "error.message").String())
		require.NotContains(t, out, "request id")
		require.NotContains(t, out, "Go struct field")
		require.NotContains(t, out, "GeneralOpenAIRequest")
		require.Equal(t, "20261226-chat-rid", rec.Header().Get("X-Upstream-Request-Id"))
		require.Equal(t, "gateway-req-keep", rec.Header().Get("X-Request-Id"))

		opsMsg, _ := c.Get(OpsUpstreamErrorMessageKey)
		require.Equal(t, openAIChatGoUnmarshalFixture, opsMsg)
	})

	t.Run("messages", func(t *testing.T) {
		c, rec := newOpenAIUpstreamErrorTestContext(t)
		c.Writer.Header().Set("X-Request-Id", "gateway-req-keep")
		bindOpenAIUpstreamErrorNormalizePassthroughRule(t, c, newOpenAIUpstreamErrorNormalizePassthroughRule(true, nil, nil))
		svc := &OpenAIGatewayService{cfg: &config.Config{}}
		upstreamBody := `{"error":{"message":"` + openAIMessagesGoUnmarshalFixture + `","type":"upstream_error"}}`
		account := &Account{ID: 2, Platform: PlatformMiniMax, Type: AccountTypeAPIKey, Name: "mm"}

		_, err := svc.handleCompatErrorResponse(
			newOpenAIUpstreamErrorResponse(http.StatusBadRequest, upstreamBody),
			c, account, writeAnthropicErrorWithCode,
		)
		require.Error(t, err)

		out := rec.Body.String()
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.Equal(t, "error", gjson.Get(out, "type").String())
		require.Equal(t, "invalid_request_error", gjson.Get(out, "error.type").String())
		require.Equal(t, "invalid_type", gjson.Get(out, "error.code").String())
		require.Equal(t, "max_tokens", gjson.Get(out, "error.param").String())
		require.Equal(t, "Invalid type for 'max_tokens': expected integer.", gjson.Get(out, "error.message").String())
		require.NotContains(t, out, "request id")
		require.NotContains(t, out, "Go struct field")
		require.NotContains(t, out, "requestFields")
		require.Equal(t, "20261226-msg-rid", rec.Header().Get("X-Upstream-Request-Id"))
		require.Equal(t, "gateway-req-keep", rec.Header().Get("X-Request-Id"))

		opsMsg, _ := c.Get(OpsUpstreamErrorMessageKey)
		require.Equal(t, openAIMessagesGoUnmarshalFixture, opsMsg)
	})
}

// 规则未配置 CustomMessage（passthrough_body=false 也走上游提取文案）时，两个写回出口
// 都要做同样的 egress 归一：剥尾部 request id 写 X-Upstream-Request-Id，正文其余保留。
func TestOpenAIUpstreamErrorNormalize_PassthroughDefaultUpstreamMessageStripsRequestID(t *testing.T) {
	t.Run("responses", func(t *testing.T) {
		c, rec := newOpenAIUpstreamErrorTestContext(t)
		c.Writer.Header().Set("X-Request-Id", "gateway-req-keep")
		bindOpenAIUpstreamErrorNormalizePassthroughRule(t, c, newOpenAIUpstreamErrorNormalizePassthroughRule(false, nil, nil))
		svc := &OpenAIGatewayService{cfg: &config.Config{}}
		upstreamBody := `{"error":{"message":"` + openAIMaxTokensLimitFixture + `","type":"invalid_request_error"}}`

		_, err := svc.handleErrorResponse(
			context.Background(),
			newOpenAIUpstreamErrorResponse(http.StatusBadRequest, upstreamBody),
			c, newOpenAIUpstreamErrorTestAccount(), nil,
		)
		require.Error(t, err)

		out := rec.Body.String()
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.Equal(t, "upstream_error", gjson.Get(out, "error.type").String(), "规则命中时 type 保持原值")
		require.Equal(t, "invalid params, model[MiniMax-M4] does not support max tokens > 262144 (2013)",
			gjson.Get(out, "error.message").String())
		require.NotContains(t, out, "request id")
		require.False(t, gjson.Get(out, "error.param").Exists())
		require.Equal(t, "20261226-limit-rid", rec.Header().Get("X-Upstream-Request-Id"))
		require.Equal(t, "gateway-req-keep", rec.Header().Get("X-Request-Id"))
		opsMsg, _ := c.Get(OpsUpstreamErrorMessageKey)
		require.Equal(t, openAIMaxTokensLimitFixture, opsMsg)
	})

	t.Run("chat_completions", func(t *testing.T) {
		c, rec := newOpenAIUpstreamErrorTestContext(t)
		c.Writer.Header().Set("X-Request-Id", "gateway-req-keep")
		bindOpenAIUpstreamErrorNormalizePassthroughRule(t, c, newOpenAIUpstreamErrorNormalizePassthroughRule(false, nil, nil))
		svc := &OpenAIGatewayService{cfg: &config.Config{}}
		upstreamBody := `{"error":{"message":"` + openAIMaxTokensLimitFixture + `","type":"invalid_request_error"}}`

		_, err := svc.handleCompatErrorResponse(
			newOpenAIUpstreamErrorResponse(http.StatusBadRequest, upstreamBody),
			c, newOpenAIUpstreamErrorTestAccount(), writeChatCompletionsErrorWithCode,
		)
		require.Error(t, err)

		out := rec.Body.String()
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.Equal(t, "upstream_error", gjson.Get(out, "error.type").String())
		require.Equal(t, "invalid params, model[MiniMax-M4] does not support max tokens > 262144 (2013)",
			gjson.Get(out, "error.message").String())
		require.NotContains(t, out, "request id")
		require.Equal(t, "20261226-limit-rid", rec.Header().Get("X-Upstream-Request-Id"))
		require.Equal(t, "gateway-req-keep", rec.Header().Get("X-Request-Id"))
		opsMsg, _ := c.Get(OpsUpstreamErrorMessageKey)
		require.Equal(t, openAIMaxTokensLimitFixture, opsMsg)
	})
}

// CustomMessage 是管理员自行配置的用户文案：包含字面 request-id 字符时原样输出，
// 不解析、不把字面 id 写进 header；仅当上游响应头带 x-request-id 时按既有规则回填
// X-Upstream-Request-Id。规则 status 与 type 保持原样。
func TestOpenAIUpstreamErrorNormalize_PassthroughCustomMessageKeepsLiteralRequestID(t *testing.T) {
	custom := "管理员自定义文案：请求被拦截 (request id: admin-literal-rid)"
	teapot := http.StatusTeapot
	newRule := func() *model.ErrorPassthroughRule {
		return newOpenAIUpstreamErrorNormalizePassthroughRule(false, &custom, &teapot)
	}
	upstreamBody := `{"error":{"message":"` + openAIResponsesGoUnmarshalFixture + `","type":"upstream_error"}}`

	t.Run("responses", func(t *testing.T) {
		c, rec := newOpenAIUpstreamErrorTestContext(t)
		c.Writer.Header().Set("X-Request-Id", "gateway-req-keep")
		bindOpenAIUpstreamErrorNormalizePassthroughRule(t, c, newRule())
		svc := &OpenAIGatewayService{cfg: &config.Config{}}
		resp := newOpenAIUpstreamErrorResponse(http.StatusBadRequest, upstreamBody)
		resp.Header.Set("X-Request-Id", "upstream-header-rid")

		_, err := svc.handleErrorResponse(context.Background(), resp, c, newOpenAIUpstreamErrorTestAccount(), nil)
		require.Error(t, err)

		out := rec.Body.String()
		require.Equal(t, http.StatusTeapot, rec.Code, "规则 status 不变")
		require.Equal(t, "upstream_error", gjson.Get(out, "error.type").String())
		require.Equal(t, custom, gjson.Get(out, "error.message").String(), "CustomMessage 原字节输出")
		require.False(t, gjson.Get(out, "error.param").Exists())
		require.False(t, gjson.Get(out, "error.code").Exists())
		require.Equal(t, "upstream-header-rid", rec.Header().Get("X-Upstream-Request-Id"),
			"只按上游响应头回填，不取 CustomMessage 里的字面 request-id")
		require.Equal(t, "gateway-req-keep", rec.Header().Get("X-Request-Id"))
		opsMsg, _ := c.Get(OpsUpstreamErrorMessageKey)
		require.Equal(t, openAIResponsesGoUnmarshalFixture, opsMsg)
	})

	t.Run("chat_completions", func(t *testing.T) {
		c, rec := newOpenAIUpstreamErrorTestContext(t)
		bindOpenAIUpstreamErrorNormalizePassthroughRule(t, c, newRule())
		svc := &OpenAIGatewayService{cfg: &config.Config{}}

		// 无上游 x-request-id 响应头时不得写出 X-Upstream-Request-Id，更不得搬用字面 id。
		_, err := svc.handleCompatErrorResponse(
			newOpenAIUpstreamErrorResponse(http.StatusBadRequest, upstreamBody),
			c, newOpenAIUpstreamErrorTestAccount(), writeChatCompletionsErrorWithCode,
		)
		require.Error(t, err)

		out := rec.Body.String()
		require.Equal(t, http.StatusTeapot, rec.Code)
		require.Equal(t, "upstream_error", gjson.Get(out, "error.type").String())
		require.Equal(t, custom, gjson.Get(out, "error.message").String())
		require.False(t, gjson.Get(out, "error.param").Exists())
		require.False(t, gjson.Get(out, "error.code").Exists())
		require.Empty(t, rec.Header().Get("X-Upstream-Request-Id"))
		require.NotContains(t, rec.Header().Get("X-Upstream-Request-Id"), "admin-literal-rid")
	})

	t.Run("messages", func(t *testing.T) {
		c, rec := newOpenAIUpstreamErrorTestContext(t)
		bindOpenAIUpstreamErrorNormalizePassthroughRule(t, c, newRule())
		svc := &OpenAIGatewayService{cfg: &config.Config{}}
		resp := newOpenAIUpstreamErrorResponse(http.StatusBadRequest, upstreamBody)
		resp.Header.Set("X-Request-Id", "upstream-header-rid")

		_, err := svc.handleCompatErrorResponse(resp, c, newOpenAIUpstreamErrorTestAccount(), writeAnthropicErrorWithCode)
		require.Error(t, err)

		out := rec.Body.String()
		require.Equal(t, http.StatusTeapot, rec.Code)
		require.Equal(t, "error", gjson.Get(out, "type").String())
		require.Equal(t, "upstream_error", gjson.Get(out, "error.type").String())
		require.Equal(t, custom, gjson.Get(out, "error.message").String())
		require.Equal(t, "upstream-header-rid", rec.Header().Get("X-Upstream-Request-Id"))
	})
}

// 直接对 normalize helper 断言解析出的 RequestID/Param/Message/Code，锁定真实 failure fixture。
func TestOpenAIUpstreamErrorNormalize_HelperParsesFixtures(t *testing.T) {
	cases := []struct {
		name        string
		msg         string
		wantMessage string
		wantParam   string
		wantCode    string
		wantReqID   string
		wantRewrite bool
	}{
		{
			name:        "chat",
			msg:         openAIChatGoUnmarshalFixture,
			wantMessage: "Invalid type for 'max_tokens': expected integer.",
			wantParam:   "max_tokens",
			wantCode:    "invalid_type",
			wantReqID:   "20261226-chat-rid",
			wantRewrite: true,
		},
		{
			name:        "messages_leading_dot_struct",
			msg:         openAIMessagesGoUnmarshalFixture,
			wantMessage: "Invalid type for 'max_tokens': expected integer.",
			wantParam:   "max_tokens",
			wantCode:    "invalid_type",
			wantReqID:   "20261226-msg-rid",
			wantRewrite: true,
		},
		{
			name:        "responses",
			msg:         openAIResponsesGoUnmarshalFixture,
			wantMessage: "Invalid type for 'max_output_tokens': expected integer.",
			wantParam:   "max_output_tokens",
			wantCode:    "invalid_type",
			wantReqID:   "20261226-resp-rid",
			wantRewrite: true,
		},
		{
			name:        "plain_limit_message",
			msg:         openAIMaxTokensLimitFixture,
			wantMessage: "invalid params, model[MiniMax-M4] does not support max tokens > 262144 (2013)",
			wantReqID:   "20261226-limit-rid",
			wantRewrite: false,
		},
		{
			name:        "no_request_id",
			msg:         "top_p must be within [0,1]",
			wantMessage: "top_p must be within [0,1]",
			wantRewrite: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			view := normalizeOpenAIUpstreamErrorClientMessage(tc.msg)
			require.Equal(t, tc.wantMessage, view.Message)
			require.Equal(t, tc.wantParam, view.Param)
			require.Equal(t, tc.wantCode, view.Code)
			require.Equal(t, tc.wantReqID, view.RequestID)
			require.Equal(t, tc.wantRewrite, view.Rewritten)
		})
	}
}
