package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func newMiniMaxAlignTestService() (*OpenAIGatewayService, *httpUpstreamRecorder) {
	const completed = `{"type":"response.completed","response":{"id":"resp_mm","model":"MiniMax-M4","status":"completed","output":[],"usage":{"input_tokens":10,"output_tokens":5}}}`
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader("data: " + completed + "\n\n")),
	}}
	usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
	billingRepo := &openAIRecordUsageBillingRepoStub{result: &UsageBillingApplyResult{Applied: true}}
	svc := newOpenAIRecordUsageServiceWithBillingRepoForTest(usageRepo, billingRepo, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
	svc.cfg.Default.RateMultiplier = 1
	svc.httpUpstream = upstream
	return svc, upstream
}

func forwardMiniMaxAlignBody(t *testing.T, svc *OpenAIGatewayService, account *Account, body string) {
	t.Helper()
	ctx := context.Background()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
	_, err := svc.Forward(ctx, c, account, []byte(body))
	require.NoError(t, err)
}

// 需求 1：MiniMax /v1/responses 必须原样保留 max_output_tokens。
func TestMiniMaxResponsesPreservesMaxOutputTokens(t *testing.T) {
	svc, upstream := newMiniMaxAlignTestService()
	account := &Account{
		ID:       11,
		Platform: PlatformMiniMax,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"account_mode": AccountModePayG,
			"api_protocol": APIProtocolResponses,
			"api_key":      "test-key",
		},
	}
	forwardMiniMaxAlignBody(t, svc, account, `{"model":"MiniMax-M4","input":"hello","stream":true,"max_output_tokens":1}`)

	got := gjson.GetBytes(upstream.lastBody, "max_output_tokens")
	require.True(t, got.Exists(), "MiniMax 出站必须保留 max_output_tokens，body=%s", string(upstream.lastBody))
	require.Equal(t, int64(1), got.Int())
}

// 需求 1 回归：其它平台（Kimi）仍按原逻辑删除 max_output_tokens。
func TestKimiResponsesStillDeletesMaxOutputTokens(t *testing.T) {
	svc, upstream := newMiniMaxAlignTestService()
	account := &Account{
		ID:       12,
		Platform: PlatformKimi,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"account_mode": AccountModePayG,
			"api_protocol": APIProtocolResponses,
			"api_key":      "test-key",
		},
	}
	forwardMiniMaxAlignBody(t, svc, account, `{"model":"kimi-k3","input":"hello","stream":true,"max_output_tokens":1}`)

	require.False(t, gjson.GetBytes(upstream.lastBody, "max_output_tokens").Exists(),
		"Kimi 出站应保持原逻辑删除 max_output_tokens，body=%s", string(upstream.lastBody))
}

// 需求 3：MiniMax 出站必须删除 previous_response_id（即使上游是 API-key 账号）。
func TestMiniMaxResponsesDeletesPreviousResponseID(t *testing.T) {
	svc, upstream := newMiniMaxAlignTestService()
	account := &Account{
		ID:       13,
		Platform: PlatformMiniMax,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"account_mode": AccountModePayG,
			"api_protocol": APIProtocolResponses,
			"api_key":      "test-key",
		},
	}
	forwardMiniMaxAlignBody(t, svc, account, `{"model":"MiniMax-M4","input":"hello","stream":true,"previous_response_id":"resp_doesnotexist123"}`)

	require.False(t, gjson.GetBytes(upstream.lastBody, "previous_response_id").Exists(),
		"MiniMax 出站必须删除 previous_response_id，body=%s", string(upstream.lastBody))
}

// 需求 3 回归：OpenAI API-key 账号仍原样携带 previous_response_id。
func TestOpenAIResponsesKeepsPreviousResponseIDForAPIKeyAccount(t *testing.T) {
	svc, upstream := newMiniMaxAlignTestService()
	account := &Account{
		ID:       14,
		Platform: PlatformOpenAI,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":      "test-key",
			"base_url":     "https://openai.example/v1",
			"api_protocol": APIProtocolResponses,
		},
	}
	forwardMiniMaxAlignBody(t, svc, account, `{"model":"gpt-5.1","input":"hello","stream":true,"previous_response_id":"resp_123456"}`)

	require.Equal(t, "resp_123456", gjson.GetBytes(upstream.lastBody, "previous_response_id").String(),
		"OpenAI API-key 账号应保留 previous_response_id，body=%s", string(upstream.lastBody))
}

// 需求 4B：ValidateOpenAIRequestIntegerFields 纯 parser 表。
// 三个字段都覆盖：缺省/null/0/正整数放行；string/bool/object/array → invalid_type；
// 负数/小数 → invalid_value。另加 262145 与超 int64 大整数正控：不做网关上限。
func TestValidateOpenAIRequestIntegerFields(t *testing.T) {
	fields := []string{"max_output_tokens", "max_tokens", "max_completion_tokens"}
	valid := []string{
		``,
		`null`,
		`0`,
		`1`,
		`40`,
		`262144`,
		`262145`,
		`18446744073709551616`,
	}
	invalidType := []string{
		`"abc"`,
		`""`,
		`true`,
		`false`,
		`{}`,
		`{"a":1}`,
		`[]`,
		`[1,2]`,
	}
	invalidValue := []string{
		`-1`,
		`-262145`,
		`1.5`,
		`0.0`,
		`1e3`,
		`1E3`,
	}

	for _, field := range fields {
		for _, raw := range valid {
			body := `{"model":"MiniMax-M4","input":"hello"}`
			if raw != "" {
				body = fmt.Sprintf(`{"model":"MiniMax-M4","input":"hello",%q:%s}`, field, raw)
			}
			require.NoError(t, ValidateOpenAIRequestIntegerFields([]byte(body), field),
				"field=%s raw=%s 应放行（含缺省/null/整数/超 int64 大整数）", field, raw)
		}
		for _, raw := range invalidType {
			body := fmt.Sprintf(`{"model":"MiniMax-M4","input":"hello",%q:%s}`, field, raw)
			err := ValidateOpenAIRequestIntegerFields([]byte(body), field)
			require.Error(t, err, "field=%s raw=%s 应拒绝", field, raw)
			var fieldErr *ErrInvalidOpenAIRequestIntegerField
			require.ErrorAs(t, err, &fieldErr)
			require.Equal(t, field, fieldErr.Field, "field=%s raw=%s", field, raw)
			require.Equal(t, "invalid_type", fieldErr.Code, "field=%s raw=%s", field, raw)
			require.Equal(t, fmt.Sprintf("Invalid type for '%s': expected a non-negative integer.", field), fieldErr.Message)
		}
		for _, raw := range invalidValue {
			body := fmt.Sprintf(`{"model":"MiniMax-M4","input":"hello",%q:%s}`, field, raw)
			err := ValidateOpenAIRequestIntegerFields([]byte(body), field)
			require.Error(t, err, "field=%s raw=%s 应拒绝", field, raw)
			var fieldErr *ErrInvalidOpenAIRequestIntegerField
			require.ErrorAs(t, err, &fieldErr)
			require.Equal(t, field, fieldErr.Field, "field=%s raw=%s", field, raw)
			require.Equal(t, "invalid_value", fieldErr.Code, "field=%s raw=%s", field, raw)
			require.Equal(t, fmt.Sprintf("Invalid value for '%s': expected a non-negative integer.", field), fieldErr.Message)
		}
	}

	// 多字段同扫：一个合法字段 + 一个非法字段，应报出非法字段。
	err := ValidateOpenAIRequestIntegerFields(
		[]byte(`{"model":"MiniMax-M4","max_output_tokens":40,"max_tokens":"abc","max_completion_tokens":null}`),
		fields...,
	)
	var fieldErr *ErrInvalidOpenAIRequestIntegerField
	require.ErrorAs(t, err, &fieldErr)
	require.Equal(t, "max_tokens", fieldErr.Field)
	require.Equal(t, "invalid_type", fieldErr.Code)

	// 空 body / 无字段参数直接放行。
	require.NoError(t, ValidateOpenAIRequestIntegerFields(nil, fields...))
	require.NoError(t, ValidateOpenAIRequestIntegerFields([]byte(`{"max_tokens":"abc"}`)))
}
