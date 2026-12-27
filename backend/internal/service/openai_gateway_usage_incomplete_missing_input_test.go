//go:build unit

package service

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// 本文件锁定两类「上游已计费、本站却没记全」的收尾：
//  1. output 读到了、input 一个都没读到（流在 terminal usage 帧前被切断）；
//  2. 整条请求以错误收尾但上游已按 prompt 计费（grok 内容策略拦截）。
//
// 生产依据（2026-12-10 02:09–02:33 全窗口对账）：input −4.74%、cache_read −3.13%，
// 差口集中在 22 条 input=0 / output>0 的行；另有 02:25:54 一条上游 i=112,671、o=21
// 的请求在本站 usage_logs 里一行都没有。

func TestUsageIncompleteWithMissingInput(t *testing.T) {
	tokenMode := string(BillingModeToken)
	perRequest := string(BillingModePerRequest)
	videoMode := string(BillingModeVideo)

	for _, tt := range []struct {
		name string
		in   func() (*OpenAIForwardResult, bool, *string)
		want bool
	}{
		{
			name: "output>0 且 input=0 的 token 口径 → 标 incomplete",
			in: func() (*OpenAIForwardResult, bool, *string) {
				return &OpenAIForwardResult{Usage: OpenAIUsage{OutputTokens: 378, CacheReadInputTokens: 166}}, false, &tokenMode
			},
			want: true,
		},
		{
			name: "billing_mode 为空按 token 口径处理 → 标 incomplete",
			in: func() (*OpenAIForwardResult, bool, *string) {
				return &OpenAIForwardResult{Usage: OpenAIUsage{OutputTokens: 1}}, false, nil
			},
			want: true,
		},
		{
			name: "input 与 output 都在 → 不标（正常计费行）",
			in: func() (*OpenAIForwardResult, bool, *string) {
				return &OpenAIForwardResult{Usage: OpenAIUsage{InputTokens: 266, OutputTokens: 1}}, false, &tokenMode
			},
			want: false,
		},
		{
			name: "只有 input 没有 output → 不标（此处不判断该形态）",
			in: func() (*OpenAIForwardResult, bool, *string) {
				return &OpenAIForwardResult{Usage: OpenAIUsage{InputTokens: 266}}, false, &tokenMode
			},
			want: false,
		},
		{
			name: "零 token 交 usageIncompleteWithoutAnyUsage 处理 → 不重复标",
			in: func() (*OpenAIForwardResult, bool, *string) {
				return &OpenAIForwardResult{}, false, &tokenMode
			},
			want: false,
		},
		{
			name: "按次计费模式 → 不标",
			in: func() (*OpenAIForwardResult, bool, *string) {
				return &OpenAIForwardResult{Usage: OpenAIUsage{OutputTokens: 10}}, false, &perRequest
			},
			want: false,
		},
		{
			name: "视频口径 → 不标",
			in: func() (*OpenAIForwardResult, bool, *string) {
				return &OpenAIForwardResult{Usage: OpenAIUsage{OutputTokens: 10}}, true, &videoMode
			},
			want: false,
		},
		{
			name: "带生图/搜索用量 → 不标（按次或按媒体计费）",
			in: func() (*OpenAIForwardResult, bool, *string) {
				return &OpenAIForwardResult{Usage: OpenAIUsage{OutputTokens: 10}, ImageCount: 1}, false, &tokenMode
			},
			want: false,
		},
		{
			name: "nil result → 不标",
			in: func() (*OpenAIForwardResult, bool, *string) {
				return nil, false, &tokenMode
			},
			want: false,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			result, isVideo, mode := tt.in()
			require.Equal(t, tt.want, usageIncompleteWithMissingInput(result, isVideo, mode))
		})
	}
}

// TestGrokContentPolicy403ReturnsUsageResult 锁定「错误收尾也要落一行」：
// handleChatCompletionsErrorResponse 在 grok 内容策略分支必须返回非 nil result，
// 且该 result 会被计费链标成 usage_incomplete（token 真实零值，不估算）。
func TestGrokContentPolicy403ReturnsUsageResult(t *testing.T) {
	svc := &OpenAIGatewayService{}
	svc.settingService = NewSettingService(newMockSettingRepo(), nil)
	svc.usageBillingRepo = &grokFeeCaptureBillingRepo{}

	c, recorder := newGrokFeeErrorContext(t)
	account := &Account{ID: 9010, Platform: PlatformGrok, Type: AccountTypeOAuth}

	result, err := svc.handleChatCompletionsErrorResponse(
		newGrokFeeUpstreamResponse(grokFeeMarkerUpstreamBody),
		c,
		account,
		"grok-4.5",
	)
	require.Error(t, err)
	require.Equal(t, http.StatusForbidden, recorder.Code)
	require.NotNil(t, result, "上游已计费的错误收尾必须回 result，否则 usage_logs 整条消失")
	require.Equal(t, "grok-4.5", result.Model)
	require.Equal(t, "grok-4.5", result.BillingModel)
	require.Zero(t, result.Usage.InputTokens)
	require.Zero(t, result.Usage.OutputTokens)
	require.True(t, usageIncompleteWithoutAnyUsage(result, false, nil),
		"空用量 result 必须被识别为 usage_incomplete，供对账回填")
}

// TestRecordUsage_MarksIncompleteWhenInputMissing 端到端锁定第二类缺口的落库：
// 一条 output 已读到、input 一个都没读到的收尾（流在 terminal usage 帧前被切断），
// 写进 usage_logs 的行必须以 usage_incomplete 落库，token 列保持真实值。
func TestRecordUsage_MarksIncompleteWhenInputMissing(t *testing.T) {
	usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
	ledger := &openAIRecordUsageBillingRepoStub{result: &UsageBillingApplyResult{Applied: true}}
	svc := newOpenAIRecordUsageServiceWithBillingRepoForTest(usageRepo, ledger, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
	apiKey := openAIRecordUsageAPIKeyWithGroup(svc, 1, false)
	apiKey.GroupID = i64p(1)

	err := svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
		Result: &OpenAIForwardResult{
			RequestID: "req_gc0311_input_missing_554",
			Model:     "grok-4.5",
			Duration:  27 * time.Second,
			// 生产形态：output 与 cache_read 有值，input 缺 0（terminal usage 帧没到）。
			Usage:  OpenAIUsage{OutputTokens: 378, CacheReadInputTokens: 166},
			Stream: false,
		},
		APIKey:  apiKey,
		User:    &User{ID: 2},
		Account: &Account{ID: 554, Platform: PlatformGrok, Type: AccountTypeAPIKey},
	})
	require.NoError(t, err)
	require.NotNil(t, usageRepo.lastLog, "input 缺失的收尾也必须落一行")
	log := usageRepo.lastLog
	require.NotNil(t, log.BillingMode)
	require.Equal(t, string(BillingModeUsageIncomplete), *log.BillingMode,
		"input=0 且 output>0 的 token 口径行必须标 usage_incomplete，供对账回填")
	require.Equal(t, 0, log.InputTokens)
	require.Equal(t, 378, log.OutputTokens, "已读到的 output 必须原样保留，不重算")
	require.Equal(t, 166, log.CacheReadTokens)
	require.Zero(t, log.TotalCost)
	require.Zero(t, log.ActualCost)
	require.Zero(t, ledger.calls, "待回填的计量不能占用扣款去重键")
}
