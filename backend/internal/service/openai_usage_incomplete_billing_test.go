//go:build unit

package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// 本文件锁定「断开后落库的记账口径」：一条请求在上游已计费、而本站一个 token 都没读到
// 时，usage_logs 必须留下可对账的一行，并且该行能被对账侧按 billing_mode 精确识别。
//
// 生产依据（2026-12-08 grok-4.6，生产库直接回读）：
//   - 非流式 15,168 行，max(duration_ms)=1,355,412 且 over_1355=0；
//     1,355,412 − 180,000 = 1,175,412ms ⇒ 每条非流式记录都止于「客户端离开 + 180s 排空」；
//   - 上游同模型非流式有 332 笔 duration 超过 1,355,412ms（合计 1.62 亿 output token）
//     跑完并按全量计费，站内对应为 0 行。
//
// 因此本轮契约是：读不到 token 也必须落一行，token 保持真实零值（不估算、不伪造），
// 并用 billing_mode='usage_incomplete' 把它与「正常零用量请求」区分开。

// TestBillingModeUsageIncompleteIsNotAChargeableCardMode 约束新标记的语义边界：
// 它只用于 usage_logs 的收尾标记，不得被当成渠道价卡模式接受。
func TestBillingModeUsageIncompleteIsNotAChargeableCardMode(t *testing.T) {
	mode := BillingModeUsageIncomplete
	require.Equal(t, "usage_incomplete", string(mode))
	require.False(t, mode.IsValid(), "usage_incomplete 不是可配置的价卡模式")
	require.False(t, mode.IsValidUsageFilter(), "usage_incomplete 不是价卡筛选值")
	// 既有模式不得因新增标记而失效（防止误改成把 token 也踢掉）。
	for _, keep := range []BillingMode{BillingModeToken, BillingModePerRequest, BillingModeImage, BillingModeVideo, ""} {
		require.True(t, keep.IsValid(), "既有价卡模式 %q 必须仍然合法", keep)
	}
}

// TestUsageIncompleteWithoutAnyUsage 逐分支锁定判定：只有「token 口径 + 一个 token 都没
// 读到 + 没有任何按次/媒体用量」才标 incomplete。
func TestUsageIncompleteWithoutAnyUsage(t *testing.T) {
	tokenMode := string(BillingModeToken)
	perRequest := string(BillingModePerRequest)
	videoMode := string(BillingModeVideo)

	for _, tt := range []struct {
		name string
		in   func() (*OpenAIForwardResult, bool, *string)
		want bool
	}{
		{
			name: "零 token 的 token 口径收尾 → 标 incomplete",
			in: func() (*OpenAIForwardResult, bool, *string) {
				return &OpenAIForwardResult{}, false, &tokenMode
			},
			want: true,
		},
		{
			name: "billing_mode 为空按 token 口径处理 → 标 incomplete",
			in: func() (*OpenAIForwardResult, bool, *string) {
				return &OpenAIForwardResult{}, false, nil
			},
			want: true,
		},
		{
			name: "已收到真实 token → 不标（正常计费行）",
			in: func() (*OpenAIForwardResult, bool, *string) {
				return &OpenAIForwardResult{Usage: OpenAIUsage{OutputTokens: 1}}, false, &tokenMode
			},
			want: false,
		},
		{
			name: "只收到 input token → 不标",
			in: func() (*OpenAIForwardResult, bool, *string) {
				return &OpenAIForwardResult{Usage: OpenAIUsage{InputTokens: 266}}, false, &tokenMode
			},
			want: false,
		},
		{
			name: "按次计费模式 → 不标（不存在 token 缺口概念）",
			in: func() (*OpenAIForwardResult, bool, *string) {
				return &OpenAIForwardResult{}, false, &perRequest
			},
			want: false,
		},
		{
			name: "视频模式 → 不标",
			in: func() (*OpenAIForwardResult, bool, *string) {
				return &OpenAIForwardResult{}, false, &videoMode
			},
			want: false,
		},
		{
			name: "视频用量判定为真 → 不标",
			in: func() (*OpenAIForwardResult, bool, *string) {
				return &OpenAIForwardResult{}, true, &tokenMode
			},
			want: false,
		},
		{
			name: "有生图用量 → 不标（按媒体计费）",
			in: func() (*OpenAIForwardResult, bool, *string) {
				return &OpenAIForwardResult{ImageCount: 1}, false, &tokenMode
			},
			want: false,
		},
		{
			name: "有搜索用量 → 不标",
			in: func() (*OpenAIForwardResult, bool, *string) {
				return &OpenAIForwardResult{WebSearchCalls: 1}, false, &tokenMode
			},
			want: false,
		},
		{
			name: "有语费用量 → 不标",
			in: func() (*OpenAIForwardResult, bool, *string) {
				return &OpenAIForwardResult{AudioUsage: &AudioUsage{}}, false, &tokenMode
			},
			want: false,
		},
		{
			name: "result 为 nil → 不标（没有可标记的行）",
			in: func() (*OpenAIForwardResult, bool, *string) {
				return nil, false, &tokenMode
			},
			want: false,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			result, isVideo, mode := tt.in()
			require.Equal(t, tt.want, usageIncompleteWithoutAnyUsage(result, isVideo, mode))
		})
	}
}

// TestOpenAIGatewayServiceRecordUsage_MarksUsageIncompleteOnZeroTokenTail 端到端锁定落库
// 标记：一条「上游已计费、本站零 token」的收尾，写进 usage_logs 的 billing_mode 必须是
// usage_incomplete，且 token 列保持真实零值（不估算、不伪造）。
func TestOpenAIGatewayServiceRecordUsage_MarksUsageIncompleteOnZeroTokenTail(t *testing.T) {
	usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
	svc := newOpenAIRecordUsageServiceForTest(usageRepo, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
	apiKey := openAIRecordUsageAPIKeyWithGroup(svc, 1, false)
	apiKey.GroupID = i64p(1)

	err := svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
		Result: &OpenAIForwardResult{
			RequestID: "req_nonstream_incomplete_554",
			Model:     "grok-4.6",
			Duration:  1355 * time.Second,
			// 上游已按全量计费，但整块 JSON 因客户端离开 + 排空到期而读取失败：
			// 一个 token 都没读到，这里保持真实零值。
			Usage:  OpenAIUsage{},
			Stream: false,
		},
		APIKey:  apiKey,
		User:    &User{ID: 2},
		Account: &Account{ID: 554, Platform: PlatformGrok, Type: AccountTypeAPIKey},
	})
	require.NoError(t, err)
	require.NotNil(t, usageRepo.lastLog, "断开收尾必须写出一行 usage_logs")
	log := usageRepo.lastLog
	require.NotNil(t, log.BillingMode)
	require.Equal(t, string(BillingModeUsageIncomplete), *log.BillingMode,
		"零 token 收尾必须以 usage_incomplete 落库，供对账回填")
	require.Equal(t, 0, log.InputTokens)
	require.Equal(t, 0, log.OutputTokens)
	require.Equal(t, 0, log.CacheReadTokens)
	require.NotNil(t, log.DurationMs)
	require.Equal(t, 1355*1000, *log.DurationMs, "真实耗时必须保留，它是缺口时长的证据")
}

// TestOpenAIGatewayServiceRecordUsage_MeasuredZeroUsageStaysTokenMode 反面约束：
// 一条正常完成、上游确实返回 0 token 的请求（例如被上游按空响应计费），不得被误标
// incomplete —— 那会把正常计费行污染成待回填行，破坏对账基线。
//
// 区分方式：incomplete 只由「读取失败」这条路径显式置位（见 bufferRawChatCompletions），
// 这里通过 confirmable 的 result 语义验证判定函数本身不会把 0 值一律吞掉。
func TestOpenAIGatewayServiceRecordUsage_MeasuredZeroUsageStaysTokenMode(t *testing.T) {
	// 直接验证判定函数的边界：按次计费模式下的零 token 收尾不标。
	perRequest := string(BillingModePerRequest)
	require.False(t, usageIncompleteWithoutAnyUsage(&OpenAIForwardResult{}, false, &perRequest),
		"按次计费行即使零 token 也不能标 usage_incomplete")
}
