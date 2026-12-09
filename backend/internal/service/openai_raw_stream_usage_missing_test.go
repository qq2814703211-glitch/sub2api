//go:build unit

package service

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 生产向量（2026-12-08 grok-4.6 / account 554）：客户端在约 31 分钟断开后，
// 上游继续生成并按全量 usage 计费（in=64 / cache_read=3200 / output=496730 /
// duration=2715085ms），站内却只能落 0/0/0 且 Ops 侧完全无感。
// 这条契约保证「已收到却丢了」这件事一定在 ops_error_logs 留下带请求标识的记录，
// 供按 upstream usage 对账回填；同时禁止在此处发明任何 token 数值。
func TestRecordOpenAIRawStreamUsageMissing_LeavesAuditableOpsEvent(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	account := &Account{ID: 554, Name: "grok-own", Platform: PlatformGrok}

	recordOpenAIRawStreamUsageMissing(c, account, "req_xai_2715085", "grok-4.6", true, true)

	raw, ok := c.Get(OpsUpstreamErrorsKey)
	require.True(t, ok, "usage gap must be recorded on the ops context")
	events := raw.([]*OpsUpstreamErrorEvent)
	require.Len(t, events, 1)
	ev := events[0]
	require.Equal(t, "usage_missing", ev.Kind)
	require.Equal(t, http.StatusOK, ev.UpstreamStatusCode)
	require.Equal(t, "req_xai_2715085", ev.UpstreamRequestID)
	require.Equal(t, int64(554), ev.AccountID)
	require.Equal(t, PlatformGrok, ev.Platform)
	require.Equal(t, "Upstream Chat Completions stream ended without usage after client disconnect for grok-4.6", ev.Message)
}

func TestRecordOpenAIRawStreamUsageMissing_OmitsModelSuffixWhenUnknown(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	recordOpenAIRawStreamUsageMissing(c, nil, "req_no_model", "", false, true)

	raw, ok := c.Get(OpsUpstreamErrorsKey)
	require.True(t, ok)
	events := raw.([]*OpsUpstreamErrorEvent)
	require.Len(t, events, 1)
	require.Equal(t, openAIRawStreamUsageMissingMessage, events[0].Message)
}

// hasBillableTokens 的语义边界：只有 cache_read 也算可计费用量（上游确实按它计费），
// 而完全零值必须被判成「没有拿到 usage」，否则 0/0/0 行会被静默当成正常收尾。
func TestOpenAIUsageHasBillableTokens(t *testing.T) {
	cases := []struct {
		name string
		u    OpenAIUsage
		want bool
	}{
		{"production zero row", OpenAIUsage{}, false},
		{"grok long request widget", OpenAIUsage{InputTokens: 64, CacheReadInputTokens: 3200, OutputTokens: 496730}, true},
		{"cache read only is billable", OpenAIUsage{CacheReadInputTokens: 115200}, true},
		{"output only", OpenAIUsage{OutputTokens: 1}, true},
		{"image output only", OpenAIUsage{ImageOutputTokens: 1}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, tc.u.hasBillableTokens())
		})
	}
}
