//go:build unit

package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// GC320 SLA 终因分类（计划 G01–G04）。
//
// 断言的是最终写入 ops 错误记录的 SLA 终因（saved.SLAOutcome / saved.SLACounted），
// 即 OpsService.prepareErrorLogInput 合并最终上游字段后写进仓储的落库行；
// 不是 HTTP 状态码粗分，也不是 is_business_limited 这个展示用标签。
//
// 链路：gin 中间件（真实拒绝点）→ OpsErrorLoggerMiddleware → async queue（测试队列）
// → flushOpsErrorLogBatch → OpsService.RecordErrorBatch → prepareErrorLogInput
// → gc320RecordingOpsRepo 捕获入参。

type gc320RecordingOpsRepo struct {
	service.OpsRepository
	entries []*service.OpsInsertErrorLogInput
}

func (r *gc320RecordingOpsRepo) InsertErrorLog(_ context.Context, in *service.OpsInsertErrorLogInput) (int64, error) {
	clone := *in
	r.entries = append(r.entries, &clone)
	return int64(len(r.entries)), nil
}

func (r *gc320RecordingOpsRepo) BatchInsertErrorLogs(_ context.Context, ins []*service.OpsInsertErrorLogInput) (int64, error) {
	for _, in := range ins {
		clone := *in
		r.entries = append(r.entries, &clone)
	}
	return int64(len(r.entries)), nil
}

func gc320NewOpsService(repo service.OpsRepository) *service.OpsService {
	// 直接装配的测试服务不读库：IsMonitoringEnabled 冷启动快照为 true（fail-open），
	// 只有 cfg.Ops.Enabled=false 才硬关。
	return service.NewOpsService(repo, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
}

// gc320PopJob 取出测试队列里唯一一条待写 job（尚未 prepare，尚未落库）。
// 队列长度计数只由 worker 递减，这里手工同步计数，避免残留值让断言失效。
func gc320PopJob(t *testing.T) opsErrorLogJob {
	t.Helper()
	require.Equal(t, int64(1), OpsErrorLogQueueLength(), "应恰好入队一条 ops 错误记录")
	job := <-opsErrorLogQueue
	opsErrorLogQueueLen.Add(-1)
	require.NotNil(t, job.entry)
	return job
}

// gc320FlushJob 把已取出的 job 送进真实 OpsService 落库链路（prepare → 仓储）。
func gc320FlushJob(t *testing.T, job opsErrorLogJob) {
	t.Helper()
	flushOpsErrorLogBatch([]opsErrorLogJob{job})
}

// gc320DrainQueue 弹出队列里全部已入队 job 并逐一落库。
func gc320DrainQueue(t *testing.T) {
	t.Helper()
	for OpsErrorLogQueueLength() > 0 {
		gc320FlushJob(t, gc320PopJob(t))
	}
}

func gc320Serve(t *testing.T, router *gin.Engine, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

// gc320StubAPIKeyRepo 只实现鉴权查询路径，其余方法经嵌入接口保持编译期可核。
type gc320StubAPIKeyRepo struct {
	service.APIKeyRepository
	key *service.APIKey
}

func (r *gc320StubAPIKeyRepo) GetByKey(_ context.Context, key string) (*service.APIKey, error) {
	if r.key == nil || key != r.key.Key {
		return nil, service.ErrAPIKeyNotFound
	}
	clone := *r.key
	if r.key.User != nil {
		userClone := *r.key.User
		clone.User = &userClone
	}
	if r.key.Group != nil {
		groupClone := *r.key.Group
		clone.Group = &groupClone
	}
	return &clone, nil
}

func (r *gc320StubAPIKeyRepo) GetByKeyForAuth(ctx context.Context, key string) (*service.APIKey, error) {
	return r.GetByKey(ctx, key)
}

func (r *gc320StubAPIKeyRepo) UpdateLastUsed(context.Context, int64, time.Time) error { return nil }

// gc320StubSubscriptionRepo 只实现“查询活动订阅”路径；查不到时返回未找到，
// 与真实仓储在无订阅时的错误语义一致。
type gc320StubSubscriptionRepo struct {
	service.UserSubscriptionRepository
	sub *service.UserSubscription
	err error
}

func (r *gc320StubSubscriptionRepo) GetActiveByUserIDAndGroupID(context.Context, int64, int64) (*service.UserSubscription, error) {
	if r.err != nil {
		return nil, r.err
	}
	if r.sub == nil {
		return nil, service.ErrSubscriptionNotFound
	}
	return r.sub, nil
}

// ── G01 · 键+谷+源 ────────────────────────────────────────────────────────────
// 余额、订阅、鉴权和用户额度拒绝源设置结构化终因；普通和 Google 错误壳、
// 无英文错误文案也一致排除。

func TestGC320G01BalanceRejectionExcludedWithStructuredOutcome(t *testing.T) {
	gin.SetMode(gin.TestMode)
	setupOpsErrorLogTestQueue(t, 4)

	repo := &gc320RecordingOpsRepo{}
	ops := gc320NewOpsService(repo)
	cfg := &config.Config{RunMode: config.RunModeStandard}
	key := &service.APIKey{
		ID: 201, UserID: 21, Key: "gc320-zero-balance", Status: service.StatusActive,
		User: &service.User{ID: 21, Role: service.RoleUser, Status: service.StatusActive, Balance: 0, Concurrency: 3},
	}
	apiKeys := service.NewAPIKeyService(&gc320StubAPIKeyRepo{key: key}, nil, nil, nil, nil, nil, cfg)

	router := gin.New()
	router.Use(OpsErrorLoggerMiddleware(ops))
	router.Use(gin.HandlerFunc(middleware.NewAPIKeyAuthMiddleware(apiKeys, nil, cfg)))
	router.POST("/v1/messages", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	req.Header.Set("x-api-key", key.Key)
	resp := gc320Serve(t, router, req)

	require.Equal(t, http.StatusForbidden, resp.Code)
	require.JSONEq(t, `{"code":"INSUFFICIENT_BALANCE","message":"Insufficient account balance"}`, resp.Body.String())

	job := gc320PopJob(t)
	queued := job.entry
	require.Equal(t, service.OpsSLAOutcomeClientBalance, queued.SLAOutcome,
		"余额拒绝点应显式登记 client_insufficient_balance，而不是留空让状态码猜")
	gc320FlushJob(t, job)
	require.Len(t, repo.entries, 1)
	saved := repo.entries[0]
	require.Equal(t, service.OpsSLAOutcomeClientBalance, saved.SLAOutcome)
	require.NotNil(t, saved.SLACounted)
	require.False(t, *saved.SLACounted)
	require.Equal(t, http.StatusForbidden, saved.StatusCode)
}

func TestGC320G01QuotaAndSubscriptionRejectionsExcluded(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{RunMode: config.RunModeStandard}
	ops := gc320NewOpsService(&gc320RecordingOpsRepo{})

	t.Run("api_key_quota_exhausted", func(t *testing.T) {
		setupOpsErrorLogTestQueue(t, 4)
		repo := &gc320RecordingOpsRepo{}
		ops := gc320NewOpsService(repo)
		user := &service.User{ID: 22, Role: service.RoleUser, Status: service.StatusActive, Balance: 10}
		key := &service.APIKey{ID: 202, UserID: user.ID, Key: "gc320-quota-exhausted", Status: service.StatusAPIKeyQuotaExhausted, User: user}
		apiKeys := service.NewAPIKeyService(&gc320StubAPIKeyRepo{key: key}, nil, nil, nil, nil, nil, cfg)
		router := gin.New()
		router.Use(OpsErrorLoggerMiddleware(ops))
		router.Use(gin.HandlerFunc(middleware.NewAPIKeyAuthMiddleware(apiKeys, nil, cfg)))
		router.POST("/v1/messages", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })

		req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		req.Header.Set("x-api-key", key.Key)
		resp := gc320Serve(t, router, req)
		require.Equal(t, http.StatusTooManyRequests, resp.Code)

		job := gc320PopJob(t)
		queued := job.entry
		require.Equal(t, service.OpsSLAOutcomeClientQuota, queued.SLAOutcome,
			"用户 Key 额度耗尽属于用户限额，不能因为 HTTP 429 就与真实上游容量 429 混为一谈")
		gc320FlushJob(t, job)
		require.Len(t, repo.entries, 1)
		require.Equal(t, service.OpsSLAOutcomeClientQuota, repo.entries[0].SLAOutcome)
		require.NotNil(t, repo.entries[0].SLACounted)
		require.False(t, *repo.entries[0].SLACounted)
	})

	t.Run("subscription_missing", func(t *testing.T) {
		setupOpsErrorLogTestQueue(t, 4)
		repo := &gc320RecordingOpsRepo{}
		ops := gc320NewOpsService(repo)
		group := &service.Group{ID: 31, Platform: service.PlatformAnthropic, Status: service.StatusActive, SubscriptionType: service.SubscriptionTypeSubscription}
		user := &service.User{ID: 23, Role: service.RoleUser, Status: service.StatusActive, Balance: 10}
		key := &service.APIKey{ID: 203, UserID: user.ID, Key: "gc320-sub-missing", Status: service.StatusActive, User: user, Group: group, GroupID: &group.ID}
		apiKeys := service.NewAPIKeyService(&gc320StubAPIKeyRepo{key: key}, nil, nil, nil, nil, nil, cfg)
		subs := service.NewSubscriptionService(nil, &gc320StubSubscriptionRepo{}, nil, nil, cfg)
		router := gin.New()
		router.Use(OpsErrorLoggerMiddleware(ops))
		router.Use(gin.HandlerFunc(middleware.NewAPIKeyAuthMiddleware(apiKeys, subs, cfg)))
		router.POST("/v1/messages", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })

		req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		req.Header.Set("x-api-key", key.Key)
		resp := gc320Serve(t, router, req)
		require.Equal(t, http.StatusForbidden, resp.Code)

		job := gc320PopJob(t)
		queued := job.entry
		require.Equal(t, service.OpsSLAOutcomeClientSubscription, queued.SLAOutcome)
		gc320FlushJob(t, job)
		require.Len(t, repo.entries, 1)
		require.Equal(t, service.OpsSLAOutcomeClientSubscription, repo.entries[0].SLAOutcome)
		require.NotNil(t, repo.entries[0].SLACounted)
		require.False(t, *repo.entries[0].SLACounted)
	})
	_ = ops
}

// ── G02 · 错+因 ───────────────────────────────────────────────────────────────
// 在最终上游字段合并后计算 SLA 归属，拆开 policy 与无条件 403：
// 同 HTTP 码不同来源，真实上游账号错误计入、用户限制排除。

func TestGC320G02Upstream403AccountAuthIsCountedPolicy403IsExcluded(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("upstream_account_403_counts", func(t *testing.T) {
		setupOpsErrorLogTestQueue(t, 4)
		repo := &gc320RecordingOpsRepo{}
		ops := gc320NewOpsService(repo)
		router := gin.New()
		router.Use(OpsErrorLoggerMiddleware(ops))
		router.POST("/v1/messages", func(c *gin.Context) {
			c.Set(service.OpsUpstreamStatusCodeKey, http.StatusForbidden)
			c.Set(service.OpsUpstreamErrorMessageKey, "Invalid API key provided for upstream account")
			c.JSON(http.StatusBadGateway, gin.H{"code": "upstream_error", "message": "Upstream request failed"})
		})

		resp := gc320Serve(t, router, httptest.NewRequest(http.MethodPost, "/v1/messages", nil))
		require.Equal(t, http.StatusBadGateway, resp.Code)

		job := gc320PopJob(t)
		queued := job.entry
		// 旧兜底会把任何 upstream_status_code=403 一律置成 business_limited；
		// 现在只有文本/策略证据才这么判，账号失效 403 保留为真实失败。
		require.False(t, queued.IsBusinessLimited, "上游账号失效 403 不应被无条件当成业务限制")
		require.NotNil(t, queued.UpstreamStatusCode)
		require.Equal(t, http.StatusForbidden, *queued.UpstreamStatusCode)

		gc320FlushJob(t, job)
		require.Len(t, repo.entries, 1)
		saved := repo.entries[0]
		require.Equal(t, service.OpsSLAOutcomeUpstreamAccountAuth, saved.SLAOutcome)
		require.NotNil(t, saved.SLACounted)
		require.True(t, *saved.SLACounted, "上游账号鉴权失败必须进入 SLA 失败分子")
	})

	t.Run("content_policy_403_excluded_but_kept", func(t *testing.T) {
		setupOpsErrorLogTestQueue(t, 4)
		repo := &gc320RecordingOpsRepo{}
		ops := gc320NewOpsService(repo)
		router := gin.New()
		router.Use(OpsErrorLoggerMiddleware(ops))
		router.POST("/v1/messages", func(c *gin.Context) {
			c.JSON(http.StatusForbidden, gin.H{"code": "content_policy_violation", "message": "Request blocked by content policy"})
		})

		resp := gc320Serve(t, router, httptest.NewRequest(http.MethodPost, "/v1/messages", nil))
		require.Equal(t, http.StatusForbidden, resp.Code)

		job := gc320PopJob(t)
		queued := job.entry
		require.True(t, queued.IsBusinessLimited, "内容策略 403 仍保留原有业务限制展示标签")
		gc320FlushJob(t, job)
		require.Len(t, repo.entries, 1)
		saved := repo.entries[0]
		require.Equal(t, service.OpsSLAOutcomeContentPolicyRejected, saved.SLAOutcome)
		require.NotNil(t, saved.SLACounted)
		require.False(t, *saved.SLACounted)
		require.NotEmpty(t, saved.ErrorMessage, "排除 SLA 不等于丢弃错误明细")
	})

	t.Run("client_request_400_excluded", func(t *testing.T) {
		setupOpsErrorLogTestQueue(t, 4)
		repo := &gc320RecordingOpsRepo{}
		ops := gc320NewOpsService(repo)
		router := gin.New()
		router.Use(OpsErrorLoggerMiddleware(ops))
		router.POST("/v1/messages", func(c *gin.Context) {
			c.JSON(http.StatusBadRequest, gin.H{"code": "invalid_request_error", "message": "invalid request: missing model field"})
		})

		resp := gc320Serve(t, router, httptest.NewRequest(http.MethodPost, "/v1/messages", nil))
		require.Equal(t, http.StatusBadRequest, resp.Code)

		job := gc320PopJob(t)
		queued := job.entry
		require.False(t, queued.IsBusinessLimited)
		gc320FlushJob(t, job)
		require.Len(t, repo.entries, 1)
		saved := repo.entries[0]
		require.False(t, saved.SLAOutcome.Counted(),
			"用户请求参数错误（400）不应再因“非业务限制”进入 SLA 失败分子；终因=%q", saved.SLAOutcome)
		require.NotNil(t, saved.SLACounted)
		require.False(t, *saved.SLACounted)
	})
}

// ── G03 · 错+开 ──────────────────────────────────────────────────────────────
// 普通响应、流错误、局部直写和重试记录共用终因：成功后旧尝试不污染；
// 被上游断流与客户端取消结果相反。

func TestGC320G03RecoveredAttemptVsStreamFailureVsClientCancel(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("recovered_attempt_not_counted", func(t *testing.T) {
		setupOpsErrorLogTestQueue(t, 4)
		repo := &gc320RecordingOpsRepo{}
		ops := gc320NewOpsService(repo)
		router := gin.New()
		router.Use(OpsErrorLoggerMiddleware(ops))
		router.POST("/v1/responses", func(c *gin.Context) {
			c.Set(service.OpsUpstreamErrorsKey, []*service.OpsUpstreamErrorEvent{{
				UpstreamStatusCode: http.StatusTooManyRequests,
				Message:            "earlier attempt was rate limited",
			}})
			c.JSON(http.StatusOK, gin.H{"status": "completed"})
		})

		resp := gc320Serve(t, router, httptest.NewRequest(http.MethodPost, "/v1/responses", nil))
		require.Equal(t, http.StatusOK, resp.Code)

		job := gc320PopJob(t)
		queued := job.entry
		require.Equal(t, service.OpsSLAOutcomeRecoveredAttempt, queued.SLAOutcome,
			"重试后成功的旧尝试必须显式标成 recovered_attempt")
		gc320FlushJob(t, job)
		require.Len(t, repo.entries, 1)
		require.Equal(t, service.OpsSLAOutcomeRecoveredAttempt, repo.entries[0].SLAOutcome)
		require.NotNil(t, repo.entries[0].SLACounted)
		require.False(t, *repo.entries[0].SLACounted, "已成功请求的旧尝试不能记一次 SLA 失败")
	})

	t.Run("upstream_stream_broken_counts", func(t *testing.T) {
		setupOpsErrorLogTestQueue(t, 4)
		repo := &gc320RecordingOpsRepo{}
		ops := gc320NewOpsService(repo)
		router := gin.New()
		router.Use(OpsErrorLoggerMiddleware(ops))
		router.POST("/v1/messages", func(c *gin.Context) {
			c.Set(opsStreamKey, true)
			service.MarkOpsStreamFailure(c, "upstream_error", "upstream_stream_broken", "Upstream stream ended before completion", http.StatusBadGateway)
			c.JSON(http.StatusOK, gin.H{"ok": true})
		})

		resp := gc320Serve(t, router, httptest.NewRequest(http.MethodPost, "/v1/messages", nil))
		require.Equal(t, http.StatusOK, resp.Code)

		gc320FlushJob(t, gc320PopJob(t))
		require.NotEmpty(t, repo.entries)
		saved := repo.entries[len(repo.entries)-1]
		require.True(t, saved.SLAOutcome.Counted(),
			"2xx 内的上游断流是真实服务失败，必须计入；终因=%q", saved.SLAOutcome)
		require.NotNil(t, saved.SLACounted)
		require.True(t, *saved.SLACounted)
	})

	t.Run("client_cancel_excluded", func(t *testing.T) {
		setupOpsErrorLogTestQueue(t, 4)
		repo := &gc320RecordingOpsRepo{}
		ops := gc320NewOpsService(repo)
		router := gin.New()
		router.Use(OpsErrorLoggerMiddleware(ops))
		router.POST("/v1/messages", func(c *gin.Context) {
			c.Set(opsStreamKey, true)
			service.MarkOpsStreamFailure(c, "api_error", "client_cancelled", "Client cancelled the request", 499)
			c.JSON(http.StatusOK, gin.H{"ok": true})
		})

		resp := gc320Serve(t, router, httptest.NewRequest(http.MethodPost, "/v1/messages", nil))
		require.Equal(t, http.StatusOK, resp.Code)

		gc320FlushJob(t, gc320PopJob(t))
		require.NotEmpty(t, repo.entries)
		saved := repo.entries[len(repo.entries)-1]
		require.False(t, saved.SLAOutcome.Counted(),
			"明确客户端主动取消与上游断流结果相反：不计 SLA 失败；终因=%q", saved.SLAOutcome)
		require.NotNil(t, saved.SLACounted)
		require.False(t, *saved.SLACounted)
	})
}

// ── G04 · 源+因 ──────────────────────────────────────────────────────────────
// 缺价、本地模型策略、路由器崩溃和可核实的上游容量分别覆盖：
// 前两者不计，真实服务不可用计，未知单列。

func TestGC320G04PriceMissingLocalConfigGatewayCrashUpstreamCapacity(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("model_price_unavailable_excluded", func(t *testing.T) {
		setupOpsErrorLogTestQueue(t, 4)
		repo := &gc320RecordingOpsRepo{}
		ops := gc320NewOpsService(repo)
		router := gin.New()
		router.Use(OpsErrorLoggerMiddleware(ops))
		router.POST("/v1/responses", func(c *gin.Context) {
			c.JSON(http.StatusBadRequest, gin.H{"code": "model_price_unavailable", "message": "Model price unavailable"})
		})

		resp := gc320Serve(t, router, httptest.NewRequest(http.MethodPost, "/v1/responses", nil))
		require.Equal(t, http.StatusBadRequest, resp.Code)

		gc320FlushJob(t, gc320PopJob(t))
		require.Len(t, repo.entries, 1)
		saved := repo.entries[0]
		require.Equal(t, service.OpsSLAOutcomeModelPriceUnavailable, saved.SLAOutcome)
		require.NotNil(t, saved.SLACounted)
		require.False(t, *saved.SLACounted)
		require.NotEmpty(t, saved.ErrorMessage)
	})

	t.Run("local_model_configuration_excluded", func(t *testing.T) {
		setupOpsErrorLogTestQueue(t, 4)
		repo := &gc320RecordingOpsRepo{}
		ops := gc320NewOpsService(repo)
		router := gin.New()
		router.Use(OpsErrorLoggerMiddleware(ops))
		router.POST("/v1/responses", func(c *gin.Context) {
			service.MarkOpsClientBusinessLimited(c, service.OpsClientBusinessLimitedReasonLocalModelConfiguration)
			c.JSON(http.StatusNotFound, gin.H{"code": "model_not_found", "message": "Model not configured"})
		})

		resp := gc320Serve(t, router, httptest.NewRequest(http.MethodPost, "/v1/responses", nil))
		require.Equal(t, http.StatusNotFound, resp.Code)

		gc320FlushJob(t, gc320PopJob(t))
		require.Len(t, repo.entries, 1)
		saved := repo.entries[0]
		require.Equal(t, service.OpsSLAOutcomeLocalModelConfig, saved.SLAOutcome)
		require.NotNil(t, saved.SLACounted)
		require.False(t, *saved.SLACounted)
	})

	t.Run("gateway_internal_failure_counts", func(t *testing.T) {
		setupOpsErrorLogTestQueue(t, 4)
		repo := &gc320RecordingOpsRepo{}
		ops := gc320NewOpsService(repo)
		router := gin.New()
		router.Use(OpsErrorLoggerMiddleware(ops))
		router.POST("/v1/responses", func(c *gin.Context) {
			c.JSON(http.StatusInternalServerError, gin.H{"code": "api_error", "message": "internal gateway error"})
		})

		resp := gc320Serve(t, router, httptest.NewRequest(http.MethodPost, "/v1/responses", nil))
		require.Equal(t, http.StatusInternalServerError, resp.Code)

		gc320FlushJob(t, gc320PopJob(t))
		require.Len(t, repo.entries, 1)
		saved := repo.entries[0]
		require.True(t, saved.SLAOutcome.Counted(), "网关内部 500 必须计入真实服务失败；终因=%q", saved.SLAOutcome)
		require.NotNil(t, saved.SLACounted)
		require.True(t, *saved.SLACounted)
	})

	t.Run("verified_upstream_capacity_429_counts", func(t *testing.T) {
		setupOpsErrorLogTestQueue(t, 4)
		repo := &gc320RecordingOpsRepo{}
		ops := gc320NewOpsService(repo)
		router := gin.New()
		router.Use(OpsErrorLoggerMiddleware(ops))
		router.POST("/v1/messages", func(c *gin.Context) {
			c.Set(service.OpsUpstreamStatusCodeKey, http.StatusTooManyRequests)
			c.Set(service.OpsUpstreamErrorMessageKey, "Rate limit exceeded for provider account")
			c.JSON(http.StatusTooManyRequests, gin.H{"code": "rate_limit_error", "message": "Upstream rate limited"})
		})

		resp := gc320Serve(t, router, httptest.NewRequest(http.MethodPost, "/v1/messages", nil))
		require.Equal(t, http.StatusTooManyRequests, resp.Code)

		gc320FlushJob(t, gc320PopJob(t))
		require.Len(t, repo.entries, 1)
		saved := repo.entries[0]
		require.Equal(t, service.OpsSLAOutcomeUpstreamCapacity, saved.SLAOutcome)
		require.NotNil(t, saved.SLACounted)
		require.True(t, *saved.SLACounted, "真实上游容量 429 造成服务失败应计入")
	})

	t.Run("gateway_502_without_upstream_evidence_counts", func(t *testing.T) {
		setupOpsErrorLogTestQueue(t, 4)
		repo := &gc320RecordingOpsRepo{}
		ops := gc320NewOpsService(repo)
		router := gin.New()
		router.Use(OpsErrorLoggerMiddleware(ops))
		router.POST("/v1/responses", func(c *gin.Context) {
			// 无上游证据，但记录本身由网关以 502 终结：属“网关异常”，计入。
			c.JSON(http.StatusBadGateway, gin.H{"type": "error", "error": gin.H{"type": "api_error", "message": "gateway failed to serve"}})
		})

		resp := gc320Serve(t, router, httptest.NewRequest(http.MethodPost, "/v1/responses", nil))
		require.Equal(t, http.StatusBadGateway, resp.Code)

		gc320FlushJob(t, gc320PopJob(t))
		require.Len(t, repo.entries, 1)
		saved := repo.entries[0]
		require.Equal(t, service.OpsSLAOutcomeGatewayError, saved.SLAOutcome,
			"网关自身以 5xx 终结的请求是真实服务不可用，不能因为“没看到上游错误”就漏计")
		require.NotNil(t, saved.SLACounted)
		require.True(t, *saved.SLACounted)
	})
}

// TestGC320G04UnknownStaysUnknown 直接校验终因复核：归属不明（无 owner、无上游证据、
// 无本地标记）的行必须落到 unknown，既不冒充真实失败也不冒充业务拒绝。
func TestGC320G04UnknownStaysUnknown(t *testing.T) {
	outcome := service.FinalizeOpsSLAOutcome(&service.OpsInsertErrorLogInput{
		StatusCode: http.StatusBadGateway,
		ErrorType:  "mystery_error",
		ErrorPhase: "",
		ErrorOwner: "",
	})
	require.Equal(t, service.OpsSLAOutcomeUnknown, outcome,
		"归属不足应单列 unknown，而不是冒充真实失败")
	require.False(t, outcome.Counted())
	require.False(t, outcome.Known())

	// 可核实的上游证据才把同一状态码归为真实失败。
	counted := service.FinalizeOpsSLAOutcome(&service.OpsInsertErrorLogInput{
		StatusCode: http.StatusBadGateway,
		ErrorType:  "upstream_error",
		ErrorOwner: "provider",
		UpstreamStatusCode: func() *int {
			status := http.StatusBadGateway
			return &status
		}(),
	})
	require.Equal(t, service.OpsSLAOutcomeUpstreamFailure, counted)
	require.True(t, counted.Counted())
}

// TestGC320G04UnknownQuantifiable 确保 unknown 终因可被单独计数，
// 且不会出现在 Counted() 列表中。
func TestGC320G04UnknownQuantifiable(t *testing.T) {
	require.False(t, service.OpsSLAOutcomeUnknown.Counted())
	names := service.OpsSLACountedOutcomeNames()
	for _, name := range names {
		require.NotEqual(t, string(service.OpsSLAOutcomeUnknown), name)
	}
	require.Contains(t, names, string(service.OpsSLAOutcomeUpstreamFailure))
	require.Contains(t, names, string(service.OpsSLAOutcomeUpstreamAccountAuth))
	require.Contains(t, names, string(service.OpsSLAOutcomeUpstreamCapacity))
}

// TestGC320G01GoogleShellExcludesSameOutcome 覆盖 Google 错误壳：无英文错误文案、
// 无 OpenAI/Anthropic 错误体结构，也必须在拒绝源登记终因并一致排除。
func TestGC320G01GoogleShellExcludesSameOutcome(t *testing.T) {
	gin.SetMode(gin.TestMode)
	setupOpsErrorLogTestQueue(t, 4)

	repo := &gc320RecordingOpsRepo{}
	ops := gc320NewOpsService(repo)
	router := gin.New()
	router.Use(OpsErrorLoggerMiddleware(ops))
	router.POST("/v1beta/models/gemini:generateContent", func(c *gin.Context) {
		service.MarkOpsSLAOutcome(c, service.OpsSLAOutcomeClientBalance)
		middleware.GoogleErrorWriter(c, http.StatusForbidden, "余额不足") // 文案非英文
		c.Abort()
	})

	resp := gc320Serve(t, router, httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini:generateContent", nil))
	require.Equal(t, http.StatusForbidden, resp.Code)

	job := gc320PopJob(t)
	queued := job.entry
	require.Equal(t, service.OpsSLAOutcomeClientBalance, queued.SLAOutcome)
	gc320FlushJob(t, job)
	require.Len(t, repo.entries, 1)
	saved := repo.entries[0]
	require.Equal(t, service.OpsSLAOutcomeClientBalance, saved.SLAOutcome,
		"非英文文案 + Google 壳也必须靠显式终因排除")
	require.False(t, *saved.SLACounted)
}

// TestGC320G01GoogleAuthMiddlewareRegistersOutcome ∎ 真实 Google 中间件路径上的余额拒绝。
func TestGC320G01GoogleAuthMiddlewareRegistersOutcome(t *testing.T) {
	gin.SetMode(gin.TestMode)
	setupOpsErrorLogTestQueue(t, 4)

	repo := &gc320RecordingOpsRepo{}
	ops := gc320NewOpsService(repo)
	cfg := &config.Config{RunMode: config.RunModeStandard}
	key := &service.APIKey{
		ID: 210, UserID: 31, Key: "gc320-google-zero", Status: service.StatusActive,
		User: &service.User{ID: 31, Role: service.RoleUser, Status: service.StatusActive, Balance: 0, Concurrency: 3},
	}
	apiKeys := service.NewAPIKeyService(&gc320StubAPIKeyRepo{key: key}, nil, nil, nil, nil, nil, cfg)
	router := gin.New()
	router.Use(OpsErrorLoggerMiddleware(ops))
	router.Use(middleware.APIKeyAuthWithSubscriptionGoogle(apiKeys, nil, cfg))
	router.POST("/v1beta/models/gemini:generateContent", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })

	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini:generateContent", nil)
	req.Header.Set("x-goog-api-key", key.Key)
	resp := gc320Serve(t, router, req)
	require.Equal(t, http.StatusForbidden, resp.Code)

	job := gc320PopJob(t)
	queued := job.entry
	require.Equal(t, service.OpsSLAOutcomeClientBalance, queued.SLAOutcome)
	gc320FlushJob(t, job)
	require.Len(t, repo.entries, 1)
	require.Equal(t, service.OpsSLAOutcomeClientBalance, repo.entries[0].SLAOutcome)
	require.False(t, *repo.entries[0].SLACounted)
}
