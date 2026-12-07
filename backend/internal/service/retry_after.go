package service

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// retryAfter parses the Retry-After response header (delta-seconds or HTTP
// date) into a non-negative delay measured from now. Zero means "not given or
// already elapsed", which callers treat as "no hint".
func retryAfter(header http.Header, now time.Time) time.Duration {
	value := strings.TrimSpace(header.Get("Retry-After"))
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil {
		if delay := at.Sub(now); delay > 0 {
			return delay
		}
	}
	return 0
}

// defaultRetryAfterMaxSeconds is the safe default for the downstream
// Retry-After header. Upstream cooldown windows can be hours long; a client
// that sleeps that long after a transient failure is effectively down.
const defaultRetryAfterMaxSeconds = 300

// upstreamRetryAfterMaxSeconds 是上游 Retry-After 提示的合法上限（7 天）。
// 超过它的值整条判非法、不写下游头——不是截断成 maxSeconds。这与 0.3.3 基线
// 的 isSafeRetryAfter 口径一致：一周以上的冷却窗口不可能是可信的客户端提示。
const upstreamRetryAfterMaxSeconds = 7 * 24 * 60 * 60

// DownstreamRetryAfterMaxSeconds resolves the configured Retry-After cap,
// falling back to the built-in default when the config is missing or invalid.
func DownstreamRetryAfterMaxSeconds(cfg *config.Config) int {
	if cfg != nil && cfg.Gateway.RetryAfterMaxSeconds > 0 {
		return cfg.Gateway.RetryAfterMaxSeconds
	}
	return defaultRetryAfterMaxSeconds
}

// UpstreamRateLimitRetryAfterSeconds derives an integer Retry-After value from
// an explicit upstream rate-limit response (HTTP 429). The value is rounded up
// to whole seconds and capped at maxSeconds.
//
// The policy is deliberately narrow: only a 429 that is not capacity shedding
// qualifies. Providers advertise multi-minute retry windows for
// server_is_overloaded / capacity-shed responses, and clients that honor them
// sleep through what is usually a short blip (#8560, #8938). Generic 5xx
// responses are ignored for the same reason.
//
// The hint itself must come from the upstream Retry-After response header (RFC
// delta-seconds or an HTTP date) and must stay within seven days. Anything else
// — fractional seconds, body hints, the Retry-After-Ms vendor extension, hints
// further out than a week — is rejected outright instead of being clamped: an
// out-of-range value is not a hint we should shorten and pass on.
// Retry-After-Ms is still honored by the internal cooldown paths
// (openAIRequestScopedRetryDelay); it just never reaches the client.
func UpstreamRateLimitRetryAfterSeconds(statusCode int, headers http.Header, body []byte, maxSeconds int) (int, bool) {
	if statusCode != http.StatusTooManyRequests {
		return 0, false
	}
	if isOpenAIRequestScopedCapacityShed(ExtractUpstreamErrorMessage(body), body) {
		return 0, false
	}
	delay, ok := parseUpstreamRetryAfterHeader(headers)
	if !ok || delay <= 0 {
		return 0, false
	}
	if maxSeconds <= 0 {
		maxSeconds = defaultRetryAfterMaxSeconds
	}
	seconds := int(math.Ceil(delay.Seconds()))
	if seconds < 1 {
		seconds = 1
	}
	if seconds > maxSeconds {
		seconds = maxSeconds
	}
	return seconds, true
}

// SetUpstreamRateLimitRetryAfter mirrors an upstream rate-limit hint onto the
// downstream response headers. It is a no-op for non-rate-limit statuses and
// for capacity-shed responses.
func SetUpstreamRateLimitRetryAfter(c *gin.Context, statusCode int, headers http.Header, body []byte, cfg *config.Config) {
	if c == nil {
		return
	}
	if seconds, ok := UpstreamRateLimitRetryAfterSeconds(statusCode, headers, body, DownstreamRetryAfterMaxSeconds(cfg)); ok {
		c.Header("Retry-After", strconv.Itoa(seconds))
	}
}

// parseUpstreamRetryAfterHeader reads the retry hint from the upstream response
// header only: Retry-After as RFC delta-seconds or an HTTP date. Body hints are
// intentionally ignored — the downstream policy mirrors an upstream rate-limit
// *header*, and a JSON body field is not that header (#8560, #8938).
//
// The Retry-After-Ms vendor extension is deliberately NOT consulted here. It
// feeds the internal cooldown paths (openAIRequestScopedRetryDelay), but per
// the downstream policy a missing or illegal Retry-After must leave the client
// header unset even when a valid millisecond hint is present.
//
// Values must be legitimate and no further out than upstreamRetryAfterMaxSeconds
// (7 days). Fractional delta-seconds ("1.2"), garbage, non-positive values and
// windows beyond a week are all rejected outright rather than clamped.
func parseUpstreamRetryAfterHeader(headers http.Header) (time.Duration, bool) {
	if headers == nil {
		return 0, false
	}
	return parseUpstreamRetryAfterSecondsHeader(headers.Get("Retry-After"))
}

// parseUpstreamRetryAfterSecondsHeader 解析 Retry-After：纯整数 delta-seconds
// 或 HTTP-date。小数（1.2）、正负号、科学计数法一律判非法——RFC 9110 的
// delta-seconds 只能是十进制整数。
func parseUpstreamRetryAfterSecondsHeader(raw string) (time.Duration, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	if seconds, ok := parseStrictNonNegativeInteger(raw); ok {
		if seconds > upstreamRetryAfterMaxSeconds {
			return 0, false
		}
		return time.Duration(seconds) * time.Second, true
	}
	resetAt, err := http.ParseTime(raw)
	if err != nil {
		return 0, false
	}
	delay := time.Until(resetAt)
	if delay <= 0 || delay > upstreamRetryAfterMaxSeconds*time.Second {
		return 0, false
	}
	return delay, true
}

// parseStrictNonNegativeInteger 只接受 ASCII 十进制非负整数，不接受任何符号、
// 小数点或指数（strconv.ParseUint 会拒绝 "+17"/"1e3"/"1.5"）。
func parseStrictNonNegativeInteger(raw string) (int64, bool) {
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, false
		}
	}
	value, err := strconv.ParseUint(raw, 10, 63)
	if err != nil {
		return 0, false
	}
	return int64(value), true
}

// parseUpstreamRetryAfterDelay reads the first usable retry hint from the
// response headers, then from the response body (some OpenAI-compatible
// upstreams only expose it there). Both second and millisecond variants are
// supported.
func parseUpstreamRetryAfterDelay(headers http.Header, body []byte) (time.Duration, bool) {
	type retryAfterValue struct {
		raw          string
		milliseconds bool
	}
	values := make([]retryAfterValue, 0, 6)
	if headers != nil {
		values = append(values,
			retryAfterValue{raw: headers.Get("Retry-After")},
			retryAfterValue{raw: headers.Get("Retry-After-Ms"), milliseconds: true},
		)
	}
	values = append(values,
		retryAfterValue{raw: gjson.GetBytes(body, "error.headers.retry-after").String()},
		retryAfterValue{raw: gjson.GetBytes(body, "response.error.headers.retry-after").String()},
		retryAfterValue{raw: gjson.GetBytes(body, "error.headers.retry-after-ms").String(), milliseconds: true},
		retryAfterValue{raw: gjson.GetBytes(body, "response.error.headers.retry-after-ms").String(), milliseconds: true},
	)
	for _, value := range values {
		raw := strings.TrimSpace(value.raw)
		if raw == "" {
			continue
		}
		if value.milliseconds {
			if millis, err := strconv.ParseFloat(raw, 64); err == nil && millis > 0 {
				return time.Duration(millis * float64(time.Millisecond)), true
			}
			continue
		}
		if seconds, err := strconv.ParseFloat(raw, 64); err == nil && seconds > 0 {
			return time.Duration(seconds * float64(time.Second)), true
		}
		if resetAt, err := http.ParseTime(raw); err == nil {
			if delay := time.Until(resetAt); delay > 0 {
				return delay, true
			}
		}
	}
	return 0, false
}

// ceilRetryAfterSeconds converts a recovery duration into whole seconds,
// applying the downstream cap. It returns 0 when the duration is unknown or
// already elapsed, so callers can omit the header instead of guessing.
func ceilRetryAfterSeconds(delay time.Duration, maxSeconds int) int {
	if delay <= 0 {
		return 0
	}
	if maxSeconds <= 0 {
		maxSeconds = defaultRetryAfterMaxSeconds
	}
	seconds := int(math.Ceil(delay.Seconds()))
	if seconds < 1 {
		seconds = 1
	}
	if seconds > maxSeconds {
		seconds = maxSeconds
	}
	return seconds
}
