package service

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestUpstreamRateLimitRetryAfterSeconds_Header(t *testing.T) {
	seconds, ok := UpstreamRateLimitRetryAfterSeconds(
		http.StatusTooManyRequests,
		http.Header{"Retry-After": []string{"17"}},
		nil,
		300,
	)
	require.True(t, ok)
	require.Equal(t, 17, seconds)
}

func TestUpstreamRateLimitRetryAfterSeconds_VendorMillisecondsAloneIsNotForwarded(t *testing.T) {
	// 裁决 A 的下游写头只认标准 Retry-After。Retry-After-Ms 是厂商扩展，仍然
	// 供内部冷却（openAIRequestScopedRetryDelay）使用，但缺 Retry-After 时不得
	// 据它给客户端补写头。
	seconds, ok := UpstreamRateLimitRetryAfterSeconds(
		http.StatusTooManyRequests,
		http.Header{"Retry-After-Ms": []string{"1500"}},
		nil,
		300,
	)
	require.False(t, ok, "vendor Retry-After-Ms must not reach the downstream header")
	require.Zero(t, seconds)
}

func TestUpstreamRateLimitRetryAfterSeconds_StandardHeaderWinsOverVendorMilliseconds(t *testing.T) {
	// 标准头合法时优先用它：Retry-After: 7 + Retry-After-Ms: 1500 → 7。
	seconds, ok := UpstreamRateLimitRetryAfterSeconds(
		http.StatusTooManyRequests,
		http.Header{"Retry-After": []string{"7"}, "Retry-After-Ms": []string{"1500"}},
		nil,
		300,
	)
	require.True(t, ok)
	require.Equal(t, 7, seconds)
}

func TestUpstreamRateLimitRetryAfterSeconds_IllegalHeaderIsNotRescuedByVendorMilliseconds(t *testing.T) {
	// Retry-After 非法（超过 7 天）时整条判非法，不得由合法的 Retry-After-Ms 兜底。
	seconds, ok := UpstreamRateLimitRetryAfterSeconds(
		http.StatusTooManyRequests,
		http.Header{"Retry-After": []string{"604801"}, "Retry-After-Ms": []string{"1500"}},
		nil,
		300,
	)
	require.False(t, ok, "an illegal Retry-After is not rescued by the vendor millisecond hint")
	require.Zero(t, seconds)
}

func TestUpstreamRateLimitRetryAfterSeconds_BodyMilliseconds(t *testing.T) {
	// 裁决 A 只认上游响应头；body 里的 retry-after-ms 不是响应头，不写下游头。
	body := []byte(`{"error":{"headers":{"retry-after-ms":"1500"}}}`)

	seconds, ok := UpstreamRateLimitRetryAfterSeconds(http.StatusTooManyRequests, nil, body, 300)
	require.False(t, ok, "body retry-after-ms hints are not upstream response headers")
	require.Zero(t, seconds)
}

func TestUpstreamRateLimitRetryAfterSeconds_BodySeconds(t *testing.T) {
	// 同上：缺头时即使 body 带 retry-after 也不写。
	body := []byte(`{"response":{"error":{"headers":{"retry-after":"12"}}}}`)

	seconds, ok := UpstreamRateLimitRetryAfterSeconds(http.StatusTooManyRequests, nil, body, 300)
	require.False(t, ok, "body retry-after hints are not upstream response headers")
	require.Zero(t, seconds)
}

func TestUpstreamRateLimitRetryAfterSeconds_HeaderMillisecondsBeyondSevenDays(t *testing.T) {
	// 厂商毫秒头本身不参与下游写头判定，超 7 天更不可能写。
	seconds, ok := UpstreamRateLimitRetryAfterSeconds(
		http.StatusTooManyRequests,
		http.Header{"Retry-After-Ms": []string{"604800001"}},
		nil,
		300,
	)
	require.False(t, ok, "vendor millisecond hints never reach the downstream header")
	require.Zero(t, seconds)
}

func TestUpstreamRateLimitRetryAfterSeconds_RejectsFractionalDeltaSeconds(t *testing.T) {
	seconds, ok := UpstreamRateLimitRetryAfterSeconds(
		http.StatusTooManyRequests,
		http.Header{"Retry-After": []string{"1.2"}},
		nil,
		300,
	)
	require.False(t, ok, "RFC delta-seconds must be an integer; fractional values are illegal")
	require.Zero(t, seconds)
}

func TestUpstreamRateLimitRetryAfterSeconds_RejectsHintsBeyondSevenDays(t *testing.T) {
	header := http.Header{"Retry-After": []string{time.Now().Add(8 * 24 * time.Hour).UTC().Format(http.TimeFormat)}}

	seconds, ok := UpstreamRateLimitRetryAfterSeconds(http.StatusTooManyRequests, header, nil, 300)
	require.False(t, ok, "http dates beyond seven days are rejected, not clamped")
	require.Zero(t, seconds)
}

func TestUpstreamRateLimitRetryAfterSeconds_SevenDaysExactlyIsCapped(t *testing.T) {
	seconds, ok := UpstreamRateLimitRetryAfterSeconds(
		http.StatusTooManyRequests,
		http.Header{"Retry-After": []string{"604800"}},
		nil,
		300,
	)
	require.True(t, ok, "seven days exactly is still a legal hint")
	require.Equal(t, 300, seconds, "the downstream cap still applies")
}

func TestUpstreamRateLimitRetryAfterSeconds_CapsAtConfiguredMaximum(t *testing.T) {
	seconds, ok := UpstreamRateLimitRetryAfterSeconds(
		http.StatusTooManyRequests,
		http.Header{"Retry-After": []string{"600"}},
		nil,
		300,
	)
	require.True(t, ok)
	require.Equal(t, 300, seconds)
}

func TestUpstreamRateLimitRetryAfterSeconds_DefaultCapWhenUnset(t *testing.T) {
	seconds, ok := UpstreamRateLimitRetryAfterSeconds(
		http.StatusTooManyRequests,
		http.Header{"Retry-After": []string{"3600"}},
		nil,
		0,
	)
	require.True(t, ok)
	require.Equal(t, defaultRetryAfterMaxSeconds, seconds)
}

func TestUpstreamRateLimitRetryAfterSeconds_RejectsCapacityShed(t *testing.T) {
	body := []byte(`{"error":{"type":"server_error","code":"server_is_overloaded","message":"Our servers are currently overloaded. Please try again later.","headers":{"retry-after":"480"}}}`)

	seconds, ok := UpstreamRateLimitRetryAfterSeconds(http.StatusTooManyRequests, nil, body, 300)
	require.False(t, ok, "capacity-shed windows are intentionally not forwarded (#8560, #8938)")
	require.Zero(t, seconds)
}

func TestUpstreamRateLimitRetryAfterSeconds_IgnoresNonRateLimitStatuses(t *testing.T) {
	for _, status := range []int{
		http.StatusOK,
		http.StatusBadRequest,
		http.StatusServiceUnavailable,
		http.StatusBadGateway,
		http.StatusGatewayTimeout,
		529,
	} {
		seconds, ok := UpstreamRateLimitRetryAfterSeconds(
			status,
			http.Header{"Retry-After": []string{"30"}},
			nil,
			300,
		)
		require.False(t, ok, "status %d must not forward Retry-After", status)
		require.Zero(t, seconds)
	}
}

func TestUpstreamRateLimitRetryAfterSeconds_NoHint(t *testing.T) {
	seconds, ok := UpstreamRateLimitRetryAfterSeconds(
		http.StatusTooManyRequests,
		http.Header{},
		[]byte(`{"error":{"message":"rate limit exceeded"}}`),
		300,
	)
	require.False(t, ok, "unknown recovery time must not be invented")
	require.Zero(t, seconds)
}

func TestUpstreamRateLimitRetryAfterSeconds_HTTPDate(t *testing.T) {
	header := http.Header{"Retry-After": []string{time.Now().Add(30 * time.Second).UTC().Format(http.TimeFormat)}}

	seconds, ok := UpstreamRateLimitRetryAfterSeconds(http.StatusTooManyRequests, header, nil, 300)
	require.True(t, ok)
	require.GreaterOrEqual(t, seconds, 27)
	require.LessOrEqual(t, seconds, 30)
}

func TestCeilRetryAfterSeconds(t *testing.T) {
	require.Zero(t, ceilRetryAfterSeconds(0, 300))
	require.Zero(t, ceilRetryAfterSeconds(-time.Second, 300))
	require.Equal(t, 1, ceilRetryAfterSeconds(200*time.Millisecond, 300))
	require.Equal(t, 2, ceilRetryAfterSeconds(1500*time.Millisecond, 300))
	require.Equal(t, 300, ceilRetryAfterSeconds(10*time.Minute, 300))
}

func TestAccountCooldownRemaining_OverlappingWindowsUseLatestEnd(t *testing.T) {
	now := time.Now()
	rateLimitResetAt := now.Add(30 * time.Second)
	tempUnschedulableUntil := now.Add(90 * time.Second)
	account := &Account{
		RateLimitResetAt:       &rateLimitResetAt,
		TempUnschedulableUntil: &tempUnschedulableUntil,
	}

	remaining := accountCooldownRemaining(context.Background(), account, "gpt-5")
	require.GreaterOrEqual(t, remaining, 89*time.Second)
	require.LessOrEqual(t, remaining, 90*time.Second)
}

func TestAccountCooldownRemaining_ModelRateLimit(t *testing.T) {
	resetAt := time.Now().Add(2 * time.Minute).UTC().Format(time.RFC3339)
	account := &Account{
		Extra: map[string]any{
			modelRateLimitsKey: map[string]any{
				"gpt-5": map[string]any{"rate_limit_reset_at": resetAt},
			},
		},
	}

	remaining := accountCooldownRemaining(context.Background(), account, "gpt-5")
	require.GreaterOrEqual(t, remaining, 119*time.Second)
	require.LessOrEqual(t, remaining, 120*time.Second)
}

func TestAccountCooldownRemaining_NoCooldown(t *testing.T) {
	require.Zero(t, accountCooldownRemaining(context.Background(), nil, "gpt-5"))
	require.Zero(t, accountCooldownRemaining(context.Background(), &Account{}, "gpt-5"))
}

func TestDownstreamRetryAfterMaxSeconds(t *testing.T) {
	require.Equal(t, 300, DownstreamRetryAfterMaxSeconds(nil))
	require.Equal(t, 300, DownstreamRetryAfterMaxSeconds(&config.Config{}))

	cfg := &config.Config{Gateway: config.GatewayConfig{RetryAfterMaxSeconds: 60}}
	require.Equal(t, 60, DownstreamRetryAfterMaxSeconds(cfg))

	seconds, ok := UpstreamRateLimitRetryAfterSeconds(
		http.StatusTooManyRequests,
		http.Header{"Retry-After": []string{"600"}},
		nil,
		DownstreamRetryAfterMaxSeconds(cfg),
	)
	require.True(t, ok)
	require.Equal(t, 60, seconds)
}
