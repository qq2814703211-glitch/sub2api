//go:build integration

package handler_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/server/routes"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// GLORYCODE 0.3.20 · DB03 存量行口径（xiao 纠偏补证）。
//
// TestGC320DB03 与 db03_live.py 覆盖的是**真实新写路径**：网关落账时
// usage_logs.model = requested_model = 客户端书写模型（public-view），
// 实际执行模型单独落 upstream_model（internal-sample）。那 22 项正控保留。
//
// 但它不覆盖历史存量行：旧记录里 model 被写成**解析后/上游模型**，而
// requested_model 保存客户端书写模型（即 model != requested_model）。
// 这批行的表现与 jinxiu 在实站隔离夹具复现一致：
//
//	/usage?model=public-view             → 23/23 全是公开名（走 RequestedModel 优先）
//	/usage/traffic?state=settled&model=public-view → 首批 20 行并非全部公开名
//	PG                                    → 23/23 requested_model != model
//
// 本用例专门补这两种存量行，按【同一 request_id】同时核：
//  1. 普通列表   GET /api/v1/usage?model=public-view
//  2. 已结算分桶 GET /api/v1/usage/traffic?state=settled&model=public-view
//  3. 模型筛选   GET /api/v1/usage/traffic?state=settled&model=<解析后模型名>（必须 0 行，
//     因为筛选口径就是 requested；若返回条目则说明筛选与展示口径分叉）
//  4. PG 真值对照（requested_model / model 两列都回读，断言不放宽）
//
// 修复原则：最小投影修正——traffic 的 settled 展示名改成与筛选同源
// （RequestedModel 非空优先、空再回退 Model，与 dto/mappers.go:738-748 一致），
// 不改历史数据、不让前端补名、不改筛选语义。
//
//	SUB2API_TEST_POSTGRES_DSN='postgres://postgres@127.0.0.1:55511/sub2api_handler_test?sslmode=disable' \
//	SUB2API_TEST_REDIS_ADDR='127.0.0.1:16411' \
//	go test -tags=integration -count=1 -p 1 -v -run '^TestGC320DB03Legacy' ./internal/handler

const (
	gc320LegacyRequestedModel = "public-view"     // 客户端书写模型（存量行 requested_model）
	gc320LegacyResolvedModel  = "internal-sample" // 存量行被写进 model 的解析后/上游名
)

// gc320LegacyRouter 装配同时挂 /usage 与 /usage/traffic 的用户路由。
// 复用 gc320Router 的鉴权桩与依赖，只是补上 UsageHandler（gc320Router 只挂了
// UserTraffic，命中 /api/v1/usage 会因 h.Usage 为 nil 而空指针）。
func gc320LegacyRouter(t *testing.T) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db, rdb := gc320DB, gc320Redis

	cfg := &config.Config{}
	userRepo := repository.NewUserRepository(gc320Ent, db)
	usageLogRepo := repository.NewUsageLogRepository(gc320Ent, db)
	groupRepo := repository.NewGroupRepository(gc320Ent, db)
	settingRepo := repository.NewSettingRepository(gc320Ent)
	apiKeyRepo := repository.NewAPIKeyRepository(gc320Ent, db)

	settingService := service.NewSettingService(settingRepo, cfg)
	usageService := service.NewUsageService(usageLogRepo, userRepo, gc320Ent, nil)
	inflightStore := repository.NewUsageInflightCache(rdb, 15)
	inflightService := service.NewUsageInflightService(inflightStore, groupRepo)
	apiKeyService := service.NewAPIKeyService(apiKeyRepo, userRepo, groupRepo, nil, nil, nil, cfg)

	trafficKeyRepo := repository.NewUserTrafficKeyOptionsRepository(db)
	handlers := &handler.Handlers{
		UserTraffic: handler.NewUserTrafficHandler(inflightService, usageService, trafficKeyRepo, nil, settingService),
		Usage:       handler.NewUsageHandler(usageService, apiKeyService, nil, settingService, nil),
	}

	jwtStub := middleware.JWTAuthMiddleware(func(c *gin.Context) {
		raw := strings.TrimSpace(c.GetHeader("X-Test-User"))
		var uid int64
		if raw == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"code": 401, "message": "missing X-Test-User"})
			return
		}
		if _, err := fmt.Sscanf(raw, "%d", &uid); err != nil || uid <= 0 {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"code": 401, "message": "bad X-Test-User"})
			return
		}
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: uid, Concurrency: 5})
		c.Set(string(middleware.ContextKeyUserRole), "user")
		c.Next()
	})
	auditStub := middleware.AuditLogMiddleware(func(c *gin.Context) { c.Next() })
	panelLimiter := middleware.NewPanelRateLimiter(rdb, settingService)

	engine := gin.New()
	v1 := engine.Group("/api/v1")
	routes.RegisterUserRoutes(v1, handlers, jwtStub, auditStub, settingService, panelLimiter)
	return engine
}

// gc320LegacyReqID 造一个短 request_id：usage_logs.request_id 是 varchar(64)，
// gc320Tag 生成的名字（含测试名 + UnixNano）会超出列宽。
func gc320LegacyReqID(prefix string) string {
	return prefix + "-" + strconv.FormatInt(time.Now().UnixNano()%1_000_000_000, 10)
}

type gc320LegacyRow struct {
	requestID string
	modelName string // usage_logs.model（解析后）
	requested string // usage_logs.requested_model（客户端书写）
	keyID     int64
}

// TestGC320DB03LegacyModelProjection —— 存量行（model != requested_model）在三处口径一致。
func TestGC320DB03LegacyModelProjection(t *testing.T) {
	requireGC320TrafficDB(t)
	engine := gc320LegacyRouter(t)
	f := gc320Seed(t, gc320DB)

	// 两种存量行都造：① 只有 requested_model 与 model 不同（最常见的旧记录）
	//                 ② requested_model 为空（极老记录）——回退 Model 不能崩、不能空
	now := time.Now().UTC()
	legacy := []gc320LegacyRow{
		{
			requestID: gc320LegacyReqID("legacy-a"),
			modelName: gc320LegacyResolvedModel,
			requested: gc320LegacyRequestedModel,
			keyID:     f.keyA1,
		},
		{
			requestID: gc320LegacyReqID("legacy-b"),
			modelName: gc320LegacyResolvedModel,
			requested: gc320LegacyRequestedModel,
			keyID:     f.keyA1,
		},
	}
	for _, row := range legacy {
		if _, err := gc320DB.Exec(`
			INSERT INTO usage_logs
				(user_id, api_key_id, account_id, request_id, model, requested_model,
				 input_tokens, output_tokens, total_cost, actual_cost, stream, duration_ms, created_at)
			VALUES ($1,$2,$3,$4,$5,$6,100,200,0.01,0.01,true,900,$7)`,
			f.userA, row.keyID, f.acct, row.requestID, row.modelName, row.requested, now); err != nil {
			t.Fatalf("DB03LEGACY insert %s: %v", row.requestID, err)
		}
	}
	t.Cleanup(func() {
		for _, row := range legacy {
			_, _ = gc320DB.Exec(`DELETE FROM usage_logs WHERE request_id = $1`, row.requestID)
		}
	})

	// 第 ③ 种：requested_model 为 NULL 的极老记录（回退分支）。
	nullReqID := gc320LegacyReqID("legacy-n")
	if _, err := gc320DB.Exec(`
		INSERT INTO usage_logs
			(user_id, api_key_id, account_id, request_id, model, requested_model,
			 input_tokens, output_tokens, total_cost, actual_cost, stream, duration_ms, created_at)
		VALUES ($1,$2,$3,$4,$5,NULL,50,60,0.005,0.005,false,400,$6)`,
		f.userA, f.keyA1, f.acct, nullReqID, gc320LegacyRequestedModel, now); err != nil {
		t.Fatalf("DB03LEGACY insert null-requested row: %v", err)
	}
	t.Cleanup(func() {
		_, _ = gc320DB.Exec(`DELETE FROM usage_logs WHERE request_id = $1`, nullReqID)
	})

	// ── PG 真值：确认造的确实是"存量形态"，不是把两边写成一样 ──────────────
	var pgModel, pgRequested string
	if err := gc320DB.QueryRow(`SELECT model, coalesce(requested_model,'') FROM usage_logs WHERE request_id=$1`,
		legacy[0].requestID).Scan(&pgModel, &pgRequested); err != nil {
		t.Fatalf("DB03LEGACY pg read: %v", err)
	}
	if pgModel != gc320LegacyResolvedModel || pgRequested != gc320LegacyRequestedModel {
		t.Fatalf("DB03LEGACY fixture wrong: model=%q requested_model=%q (want %q / %q)",
			pgModel, pgRequested, gc320LegacyResolvedModel, gc320LegacyRequestedModel)
	}
	t.Logf("DB03LEGACY PG truth: model=%q requested_model=%q (differ=%v)",
		pgModel, pgRequested, pgModel != pgRequested)

	// ── ① 普通列表 /api/v1/usage?model=public-view ─────────────────────────
	// 既有正确行为：走 usageLogFromServiceUser（RequestedModel 优先），必须全是公开名。
	st, body := gc320Do(t, engine, http.MethodGet,
		fmt.Sprintf("/api/v1/usage?model=%s&page_size=100", gc320LegacyRequestedModel), f.userA)
	if st != http.StatusOK {
		t.Fatalf("DB03LEGACY GET /usage status=%d body=%s", st, body)
	}
	var usageEnv gc320Envelope
	if err := json.Unmarshal(body, &usageEnv); err != nil || usageEnv.Code != 0 {
		t.Fatalf("DB03LEGACY /usage envelope err=%v code=%d body=%s", err, usageEnv.Code, body)
	}
	var usageData struct {
		Items []struct {
			RequestID string `json:"request_id"`
			Model     string `json:"model"`
		} `json:"items"`
	}
	if err := json.Unmarshal(usageEnv.Data, &usageData); err != nil {
		t.Fatalf("DB03LEGACY /usage data: %v", err)
	}
	usageByReq := map[string]string{}
	for _, it := range usageData.Items {
		usageByReq[it.RequestID] = it.Model
		if it.Model != gc320LegacyRequestedModel {
			t.Fatalf("DB03LEGACY /usage leaked resolved model for %s: %q (want %q)",
				it.RequestID, it.Model, gc320LegacyRequestedModel)
		}
	}
	for _, row := range legacy {
		if got, ok := usageByReq[row.requestID]; !ok || got != gc320LegacyRequestedModel {
			t.Fatalf("DB03LEGACY /usage missing/wrong row %s: got=%q ok=%v", row.requestID, got, ok)
		}
	}
	if got, ok := usageByReq[nullReqID]; !ok || got != gc320LegacyRequestedModel {
		t.Fatalf("DB03LEGACY /usage NULL-requested fallback row %s: got=%q ok=%v", nullReqID, got, ok)
	}
	t.Logf("DB03LEGACY /usage?model=%s: %d rows, all requested name (incl. legacy + NULL fallback)",
		gc320LegacyRequestedModel, len(usageData.Items))

	// ── ② 已结算分桶（同样按公开名筛选）────────────────────────────────────
	st, body = gc320Do(t, engine, http.MethodGet,
		fmt.Sprintf("/api/v1/usage/traffic?state=settled&page=1&page_size=100&model=%s", gc320LegacyRequestedModel), f.userA)
	if st != http.StatusOK {
		t.Fatalf("DB03LEGACY traffic settled status=%d body=%s", st, body)
	}
	var env gc320Envelope
	if err := json.Unmarshal(body, &env); err != nil || env.Code != 0 {
		t.Fatalf("DB03LEGACY traffic envelope err=%v code=%d body=%s", err, env.Code, body)
	}
	var rep struct {
		Settled struct {
			Items []struct {
				RequestID string `json:"request_id"`
				Model     string `json:"model"`
			} `json:"items"`
		} `json:"settled"`
		Summary struct {
			Settled int `json:"settled"`
		} `json:"summary"`
	}
	if err := json.Unmarshal(env.Data, &rep); err != nil {
		t.Fatalf("DB03LEGACY traffic data: %v", err)
	}
	settledByReq := map[string]string{}
	for _, it := range rep.Settled.Items {
		settledByReq[it.RequestID] = it.Model
		if it.Model != gc320LegacyRequestedModel {
			t.Fatalf("DB03LEGACY traffic settled leaked resolved model for %s: %q (want %q)",
				it.RequestID, it.Model, gc320LegacyRequestedModel)
		}
	}
	for _, row := range legacy {
		got, ok := settledByReq[row.requestID]
		if !ok {
			t.Fatalf("DB03LEGACY traffic settled missing legacy row %s (all=%v)", row.requestID, settledByReq)
		}
		if got != gc320LegacyRequestedModel {
			t.Fatalf("DB03LEGACY traffic settled row %s model=%q want %q",
				row.requestID, got, gc320LegacyRequestedModel)
		}
	}
	if rep.Summary.Settled < len(legacy) {
		t.Fatalf("DB03LEGACY traffic summary.settled=%d want >= %d", rep.Summary.Settled, len(legacy))
	}
	t.Logf("DB03LEGACY traffic settled: %d rows returned, summary.settled=%d, all requested name",
		len(rep.Settled.Items), rep.Summary.Settled)

	// ── ③ 反向筛选：用解析后模型名筛，必须 0 行 ─────────────────────────────
	// 筛选口径是 requested（ModelSourceRequested）。若这里能返回条目，
	// 说明筛选与展示已经分叉；若返回 0 行而②返回了条目，说明两处口径一致。
	st, body = gc320Do(t, engine, http.MethodGet,
		fmt.Sprintf("/api/v1/usage/traffic?state=settled&page=1&page_size=100&model=%s", gc320LegacyResolvedModel), f.userA)
	if st != http.StatusOK {
		t.Fatalf("DB03LEGACY reverse filter status=%d body=%s", st, body)
	}
	var revEnv gc320Envelope
	if err := json.Unmarshal(body, &revEnv); err != nil || revEnv.Code != 0 {
		t.Fatalf("DB03LEGACY reverse envelope err=%v code=%d body=%s", err, revEnv.Code, body)
	}
	var rev struct {
		Settled struct {
			Items []struct {
				RequestID string `json:"request_id"`
				Model     string `json:"model"`
			} `json:"items"`
		} `json:"settled"`
		Summary struct {
			Settled int `json:"settled"`
		} `json:"summary"`
	}
	if err := json.Unmarshal(revEnv.Data, &rev); err != nil {
		t.Fatalf("DB03LEGACY reverse data: %v", err)
	}
	for _, row := range legacy {
		if _, found := func() (string, bool) {
			for _, it := range rev.Settled.Items {
				if it.RequestID == row.requestID {
					return it.Model, true
				}
			}
			return "", false
		}(); found {
			t.Fatalf("DB03LEGACY filter by resolved model %q must not match requested-only row %s",
				gc320LegacyResolvedModel, row.requestID)
		}
	}
	t.Logf("DB03LEGACY filter by %q returned %d rows (must be 0 for these legacy rows)",
		gc320LegacyResolvedModel, len(rev.Settled.Items))
}
