//go:build unit

package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 生产向量（2026-12-08，grok-4.6 / account 554 / api_key 1001338）：客户端断开后
// 上游按全量计费，站内 usage_logs 落 0/0/0 且 Ops 无任何记录，缺口无法对账。
// 修复后该形态必须落进 ops_error_logs，并带上上游请求标识与 usage_missing 类型，
// 使「已收到却丢了」的每一笔都可按上游 usage 逐条回填。
func TestOpsErrorLogger_PersistsStreamUsageMissingEvent(t *testing.T) {
	setupOpsErrorLogTestQueue(t, 2)
	gin.SetMode(gin.TestMode)

	repo := &ingressRejectOpsRepo{}
	ops := service.NewOpsService(repo, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	router := gin.New()
	router.Use(OpsErrorLoggerMiddleware(ops))
	router.POST("/v1/chat/completions", func(c *gin.Context) {
		// 上游 200、客户端已断开、尾部 usage 没拿到：正是修复后要留痕的形态。
		c.Set(service.OpsUpstreamErrorsKey, []*service.OpsUpstreamErrorEvent{{
			Platform:           service.PlatformGrok,
			AccountID:          554,
			AccountName:        "grok-own",
			UpstreamStatusCode: http.StatusOK,
			UpstreamRequestID:  "req_xai_b3f19d",
			Kind:               "usage_missing",
			Message:            "Upstream Chat Completions stream ended without usage after client disconnect for grok-4.6",
		}})
		c.JSON(http.StatusOK, gin.H{"id": "chatcmpl_1"})
	})

	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))

	require.Equal(t, http.StatusOK, recorder.Code)
	require.Equal(t, int64(1), OpsErrorLogQueueLength())
	job := <-opsErrorLogQueue
	require.Nil(t, job.entry.UpstreamErrors, "raw attempts must be released before async queueing")
	require.NotNil(t, job.entry.UpstreamErrorsJSON)

	flushOpsErrorLogBatch([]opsErrorLogJob{job})
	require.Equal(t, 1, repo.insertCalls)
	require.Len(t, repo.entries, 1)
	persisted := repo.entries[0]
	require.NotNil(t, persisted.AccountID)
	require.Equal(t, int64(554), *persisted.AccountID)
	require.NotNil(t, persisted.UpstreamErrorsJSON)

	events, err := service.ParseOpsUpstreamErrors(*persisted.UpstreamErrorsJSON)
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.Equal(t, "usage_missing", events[0].Kind)
	require.Equal(t, "req_xai_b3f19d", events[0].UpstreamRequestID)
	require.Equal(t, int64(554), events[0].AccountID)
	require.Equal(t, service.PlatformGrok, events[0].Platform)
}
