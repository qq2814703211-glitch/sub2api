//go:build integration

package handler_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	adminhandler "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/pkg/accountpassword"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/server/routes"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// GLORYCODE 0.3.20 · PA07 个人接口密钥总开关的 **HTTP 读回** 专项。
//
// 为什么需要这个文件：PA06 只调 settingSvc.UpdateSettings 断言库内值，没有经过管理员
// HTTP 入口，因此「DTO 声明了 personal_api_key_enabled、服务层也映射了，但两个 GET
// 响应构造字面量没有赋值」这类读回缺口完全测不出来。本用例一律走真实路由：
//
//	GET  /api/v1/settings/public      （公开首屏，routes.RegisterAuthRoutes 注册）
//	GET  /api/v1/admin/settings       （管理员设置页读回，routes.RegisterAdminRoutes 注册）
//	PUT  /api/v1/admin/settings       （管理员正常写入口）
//
// 并对照 PG 实际值、embed 注入 payload、以及用户开关的真实行为。
//
//	SUB2API_TEST_POSTGRES_DSN='postgres://postgres@127.0.0.1:55511/sub2api_handler_test?sslmode=disable' \
//	SUB2API_TEST_REDIS_ADDR='127.0.0.1:16411' \
//	go test -tags=integration -count=1 -p 1 -v -run '^TestGC320PA07' ./internal/handler

const gc320SettingKeyPersonalAPIKeyEnabled = "personal_api_key_enabled"

type gc320SettingHarness struct {
	engine     *gin.Engine
	db         *sql.DB
	settingSvc *service.SettingService
	adminToken string
	adminID    int64
}

// gc320SettingRouter 装配真实路由表：admin 侧用 routes.RegisterAdminRoutes（含真实
// AdminAuth + AdminComplianceGuard + PanelRateLimiter），公开侧用 routes.RegisterAuthRoutes
// （真实 /settings/public 挂载点与 PublicIP 限流）。
func gc320SettingRouter(t *testing.T, db *sql.DB) *gc320SettingHarness {
	t.Helper()
	gin.SetMode(gin.TestMode)

	cfg := &config.Config{}
	cfg.JWT.Secret = strings.Repeat("s", 32)
	cfg.JWT.ExpireHour = 2

	userRepo := repository.NewUserRepository(gc320Ent, db)
	settingRepo := repository.NewSettingRepository(gc320Ent)
	settingSvc := service.NewSettingService(settingRepo, cfg)
	auditSvc := service.NewAuditLogService(repository.NewAuditLogRepository(db), settingSvc)
	auditSvc.Start()
	t.Cleanup(auditSvc.Stop)
	userSvc := service.NewUserService(userRepo, settingRepo, nil, nil)
	authSvc := service.NewAuthService(gc320Ent, userRepo, nil, nil, cfg, settingSvc, nil, nil, nil, nil, nil, nil, nil)

	adminSettingHandler := adminhandler.NewSettingHandler(settingSvc, nil, nil, nil, nil, nil, nil)
	publicSettingHandler := handler.NewSettingHandler(settingSvc, "gc320-pa07")

	handlers := &handler.Handlers{
		Setting: publicSettingHandler,
		Admin: &handler.AdminHandlers{
			Setting: adminSettingHandler,
		},
	}

	adminAuth := middleware.NewAdminAuthMiddleware(authSvc, userSvc, settingSvc, auditSvc)
	auditStub := middleware.AuditLogMiddleware(func(c *gin.Context) { c.Next() })
	stepUpStub := middleware.StepUpAuthMiddleware(func(c *gin.Context) { c.Next() })
	panelLimiter := middleware.NewPanelRateLimiter(gc320Redis, settingSvc)
	jwtStub := middleware.JWTAuthMiddleware(func(c *gin.Context) {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"code": 401, "message": "unauthorized"})
	})

	engine := gin.New()
	v1 := engine.Group("/api/v1")
	routes.RegisterAdminRoutes(v1, handlers, adminAuth, auditStub, stepUpStub, settingSvc, panelLimiter)
	routes.RegisterAuthRoutes(v1, handlers, jwtStub, auditStub, gc320Redis, settingSvc, panelLimiter)

	// 建一名隔离管理员并签发真实 JWT（管理员 HTTP 入口必须真鉴权，不能打桩）。
	tag := gc320Tag(t)
	email := tag + "-admin@example.test"
	password := "gc320-admin-" + tag
	hash, err := accountpassword.Hash(password)
	if err != nil {
		t.Fatalf("PA07 hash admin password: %v", err)
	}
	var adminID int64
	if err := db.QueryRow(`INSERT INTO users (email, password_hash, role, status, concurrency)
		VALUES ($1,$2,'admin','active',5) RETURNING id`, email, hash).Scan(&adminID); err != nil {
		t.Fatalf("PA07 insert admin: %v", err)
	}
	adminUser, err := userSvc.GetByID(context.Background(), adminID)
	if err != nil {
		t.Fatalf("PA07 load admin: %v", err)
	}
	token, err := authSvc.GenerateToken(context.Background(), adminUser)
	if err != nil {
		t.Fatalf("PA07 admin token: %v", err)
	}

	// 管理员合规确认是生产前置（AdminComplianceGuard），用真实服务做一次确认，
	// 不是为了绕过守卫，而是让管理员正常进入 /admin/settings。
	if _, err := settingSvc.AcceptAdminCompliance(context.Background(), service.AdminComplianceAcceptInput{
		AdminUserID: adminID,
		Phrase:      service.AdminComplianceAckPhraseZH,
		Language:    "zh",
	}); err != nil {
		t.Fatalf("PA07 admin compliance accept: %v", err)
	}

	return &gc320SettingHarness{engine: engine, db: db, settingSvc: settingSvc, adminToken: token, adminID: adminID}
}

func gc320SettingDo(t *testing.T, h *gc320SettingHarness, method, path, bearer, body string) (int, []byte) {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, r)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	req.RemoteAddr = "198.51.100.77:12345"
	w := httptest.NewRecorder()
	h.engine.ServeHTTP(w, req)
	b, _ := io.ReadAll(w.Body)
	return w.Code, b
}

// gc320PublicFlagFromHTTP 读 GET /api/v1/settings/public 的 personal_api_key_enabled，
// 并用「键是否存在」区分「返回了 false」与「根本没返回该字段」——后者正是本次缺口。
func gc320PublicFlagFromHTTP(t *testing.T, h *gc320SettingHarness) (bool, bool, []byte) {
	t.Helper()
	st, body := gc320SettingDo(t, h, http.MethodGet, "/api/v1/settings/public", "", "")
	if st != http.StatusOK {
		t.Fatalf("PA07 GET /api/v1/settings/public status=%d body=%s", st, body)
	}
	var env struct {
		Code int                        `json:"code"`
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("PA07 public decode: %v body=%s", err, body)
	}
	if env.Code != 0 {
		t.Fatalf("PA07 public envelope code=%d body=%s", env.Code, body)
	}
	raw, present := env.Data[gc320SettingKeyPersonalAPIKeyEnabled]
	if !present || len(raw) == 0 {
		return false, false, body
	}
	var v bool
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("PA07 public flag decode %s: %v", raw, err)
	}
	return v, true, body
}

// gc320AdminFlagFromHTTP 读 GET /api/v1/admin/settings（管理员设置页真实读回）。
func gc320AdminFlagFromHTTP(t *testing.T, h *gc320SettingHarness) (bool, bool, []byte) {
	t.Helper()
	st, body := gc320SettingDo(t, h, http.MethodGet, "/api/v1/admin/settings", h.adminToken, "")
	if st != http.StatusOK {
		t.Fatalf("PA07 GET /api/v1/admin/settings status=%d body=%s", st, body)
	}
	var env struct {
		Code int                        `json:"code"`
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("PA07 admin decode: %v body=%s", err, body)
	}
	raw, present := env.Data[gc320SettingKeyPersonalAPIKeyEnabled]
	if !present || len(raw) == 0 {
		return false, false, body
	}
	var v bool
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("PA07 admin flag decode %s: %v", raw, err)
	}
	return v, true, body
}

// gc320PGFlag 直接读 PG 里 settings 表的值（true/false/absent）。
func gc320PGFlag(t *testing.T, db *sql.DB) (string, bool) {
	t.Helper()
	var value string
	err := db.QueryRow(`SELECT value FROM settings WHERE key=$1`, gc320SettingKeyPersonalAPIKeyEnabled).Scan(&value)
	if err == sql.ErrNoRows {
		return "", false
	}
	if err != nil {
		t.Fatalf("PA07 read settings row: %v", err)
	}
	return value, true
}

// TestGC320PA07 —— 升级缺配置 → 关 → 开 → 重载 的四态读回对照。
//
// 每个状态同时核四处，任何一处不同步即失败：
//  1. PG 实际值（有没有那一行）
//  2. GET /api/v1/settings/public（公开首屏）
//  3. GET /api/v1/admin/settings（管理员设置页读回）
//  4. embed 注入 payload（GetPublicSettingsForInjection，SSR 首屏）
//
// 并要求 true 正控：只断言 false 侧会把「字段恒缺席」当成通过。
func TestGC320PA07(t *testing.T) {
	requireGC320TrafficDB(t)
	h := gc320SettingRouter(t, gc320DB)
	db := h.db

	// 起始状态：升级库形态——settings 表没有该行。
	if _, err := db.Exec(`DELETE FROM settings WHERE key=$1`, gc320SettingKeyPersonalAPIKeyEnabled); err != nil {
		t.Fatalf("PA07 clear setting: %v", err)
	}
	// 用全新 SettingService 读（等价于服务重启后的第一次读，绕开任何进程内缓存）。
	fresh := service.NewSettingService(repository.NewSettingRepository(gc320Ent), &config.Config{})

	assertAll := func(phase string, want bool) {
		t.Helper()

		pgValue, pgPresent := gc320PGFlag(t, db)
		t.Logf("PA07 [%s] PG: present=%v value=%q", phase, pgPresent, pgValue)

		publicFlag, publicPresent, publicBody := gc320PublicFlagFromHTTP(t, h)
		if !publicPresent {
			t.Fatalf("PA07 [%s] GET /api/v1/settings/public 响应里没有 personal_api_key_enabled 字段（DTO 声明了但响应构造未赋值）；body=%s",
				phase, truncateForLog(publicBody, 600))
		}
		if publicFlag != want {
			t.Fatalf("PA07 [%s] public personal_api_key_enabled=%v want %v; body=%s",
				phase, publicFlag, want, truncateForLog(publicBody, 600))
		}

		adminFlag, adminPresent, adminBody := gc320AdminFlagFromHTTP(t, h)
		if !adminPresent {
			t.Fatalf("PA07 [%s] GET /api/v1/admin/settings 响应里没有 personal_api_key_enabled 字段（管理员设置页读不回真实状态）；body=%s",
				phase, truncateForLog(adminBody, 600))
		}
		if adminFlag != want {
			t.Fatalf("PA07 [%s] admin personal_api_key_enabled=%v want %v; body=%s",
				phase, adminFlag, want, truncateForLog(adminBody, 600))
		}

		// embed：SSR 首屏注入必须与动态接口一致，否则刷新后面板会闪。
		injection, err := fresh.GetPublicSettingsForInjection(context.Background())
		if err != nil {
			t.Fatalf("PA07 [%s] embed injection: %v", phase, err)
		}
		raw, err := json.Marshal(injection)
		if err != nil {
			t.Fatalf("PA07 [%s] embed marshal: %v", phase, err)
		}
		var inj struct {
			PersonalAPIKeyEnabled *bool `json:"personal_api_key_enabled"`
		}
		if err := json.Unmarshal(raw, &inj); err != nil {
			t.Fatalf("PA07 [%s] embed decode: %v", phase, err)
		}
		if inj.PersonalAPIKeyEnabled == nil {
			t.Fatalf("PA07 [%s] embed payload 缺少 personal_api_key_enabled; payload=%s", phase, truncateForLog(raw, 600))
		}
		if *inj.PersonalAPIKeyEnabled != want {
			t.Fatalf("PA07 [%s] embed personal_api_key_enabled=%v want %v", phase, *inj.PersonalAPIKeyEnabled, want)
		}

		// 服务层口径也必须一致（封装错误 ≠ false）。
		svcValue, err := fresh.IsPersonalAPIKeyEnabled(context.Background())
		if err != nil {
			t.Fatalf("PA07 [%s] IsPersonalAPIKeyEnabled: %v", phase, err)
		}
		if svcValue != want {
			t.Fatalf("PA07 [%s] service IsPersonalAPIKeyEnabled=%v want %v", phase, svcValue, want)
		}
		t.Logf("PA07 [%s] OK: PG(present=%v)=%q public=%v admin=%v embed=%v service=%v",
			phase, pgPresent, pgValue, publicFlag, adminFlag, *inj.PersonalAPIKeyEnabled, svcValue)
	}

	// ① 升级缺配置：opt-out 缺省 = 启用（true 正控，证明不是靠「恒 false 露馅」通过）。
	assertAll("missing-upgraded-db", true)

	// ② 管理员经 HTTP 显式关闭 → PG 落 false，三处读回全部 false。
	st, body := gc320SettingDo(t, h, http.MethodPut, "/api/v1/admin/settings", h.adminToken,
		`{"personal_api_key_enabled":false}`)
	if st != http.StatusOK {
		t.Fatalf("PA07 admin PUT false status=%d body=%s", st, truncateForLog(body, 800))
	}
	if value, present := gc320PGFlag(t, db); !present || value != "false" {
		t.Fatalf("PA07 after PUT false PG: present=%v value=%q want false", present, value)
	}
	assertAll("explicit-off", false)

	// ③ 管理员经 HTTP 显式开启 → PG 落 true，三处读回全部 true（true 正控）。
	st, body = gc320SettingDo(t, h, http.MethodPut, "/api/v1/admin/settings", h.adminToken,
		`{"personal_api_key_enabled":true}`)
	if st != http.StatusOK {
		t.Fatalf("PA07 admin PUT true status=%d body=%s", st, truncateForLog(body, 800))
	}
	if value, present := gc320PGFlag(t, db); !present || value != "true" {
		t.Fatalf("PA07 after PUT true PG: present=%v value=%q want true", present, value)
	}
	assertAll("explicit-on", true)

	// ④ 重载：删掉那一行（模拟换库/回滚到升级形态）后，读回必须回到缺省 true，
	//    不得因为上一轮的 true/false 残留在任何进程内缓存里而漂移。
	if _, err := db.Exec(`DELETE FROM settings WHERE key=$1`, gc320SettingKeyPersonalAPIKeyEnabled); err != nil {
		t.Fatalf("PA07 reload clear: %v", err)
	}
	assertAll("reload-missing", true)
}

// TestGC320PA07UserSwitchBehavior —— 读回之外的**真实行为**：开关只影响个人接口入口，
// 每把密钥自己的 allow_api_key_write 语义独立，普通推理 Key 不受影响。
func TestGC320PA07UserSwitchBehavior(t *testing.T) {
	requireGC320TrafficDB(t)
	h := gc320PA(t)
	uid, email, password := gc320PAUser(t, h.db, "pa07beh")
	auth := "Bearer " + gc320JWT(t, h, email)
	_ = uid

	// 缺配置：入口可用、能建 Key。
	if _, err := h.db.Exec(`DELETE FROM settings WHERE key=$1`, gc320SettingKeyPersonalAPIKeyEnabled); err != nil {
		t.Fatalf("PA07BEH clear setting: %v", err)
	}
	st, body := gc320Req(t, h.engine, http.MethodGet, "/api/v1/user/personal-api-key", auth, "", "")
	if st != http.StatusOK {
		t.Fatalf("PA07BEH GET under missing setting status=%d body=%s", st, body)
	}
	st, body = gc320Req(t, h.engine, http.MethodPost, "/api/v1/user/personal-api-key", auth, "",
		fmt.Sprintf(`{"allow_api_key_write":false,"verification":{"password":%q}}`, password))
	if st != http.StatusOK {
		t.Fatalf("PA07BEH POST under missing setting status=%d body=%s", st, body)
	}
	created := gc320DecodeData[struct {
		Key string `json:"key"`
	}](t, body)

	// allow_api_key_write 默认 false 且与总开关独立：总开关 true 时它仍是 false。
	statusView := gc320DecodeData[gc320KeyStatus](t, func() []byte {
		s, b := gc320Req(t, h.engine, http.MethodGet, "/api/v1/user/personal-api-key", auth, "", "")
		if s != http.StatusOK {
			t.Fatalf("PA07BEH status view under missing setting status=%d body=%s", s, b)
		}
		return b
	}())
	if statusView.AllowAPIKeyWrite {
		t.Fatalf("PA07BEH allow_api_key_write must default false, got %+v", statusView)
	}

	// uak_ 可用。
	if st, body = gc320Req(t, h.engine, http.MethodGet, "/api/v1/user/profile", "Bearer "+created.Key, "", ""); st != http.StatusOK {
		t.Fatalf("PA07BEH uak_ profile under missing setting status=%d body=%s", st, body)
	}

	// 管理员显式关闭 → 入口与存量密钥都失效（服务层写，行为侧已在 PA05 覆盖 HTTP 读回）。
	if err := h.settingSvc.UpdateSettings(context.Background(), &service.SystemSettings{PersonalAPIKeyEnabled: false}); err != nil {
		t.Fatalf("PA07BEH disable: %v", err)
	}
	if st, body = gc320Req(t, h.engine, http.MethodGet, "/api/v1/user/personal-api-key", auth, "", ""); st == http.StatusOK {
		t.Fatalf("PA07BEH GET under explicit disable should fail, got 200: %s", body)
	}
	if st, body = gc320Req(t, h.engine, http.MethodGet, "/api/v1/user/profile", "Bearer "+created.Key, "", ""); st == http.StatusOK {
		t.Fatalf("PA07BEH existing uak_ under explicit disable should fail, got 200: %s", body)
	}

	// 重新开启 → 入口恢复。
	if err := h.settingSvc.UpdateSettings(context.Background(), &service.SystemSettings{PersonalAPIKeyEnabled: true}); err != nil {
		t.Fatalf("PA07BEH enable: %v", err)
	}
	if st, body = gc320Req(t, h.engine, http.MethodGet, "/api/v1/user/personal-api-key", auth, "", ""); st != http.StatusOK {
		t.Fatalf("PA07BEH GET after re-enable status=%d body=%s", st, body)
	}

	// 普通推理 Key 不受总开关影响。本站既有口径：推理密钥（sk-）只走网关前缀 /v1/*，
	// 打面板路径 /api/v1/* 由 JWTAuth 拒绝（实测响应体 code=UNAUTHORIZED），与个人接口
	// 总开关无关。因此这里核两件事：① 普通 Key 仍能被 APIKeyService 解析（总开关不影响
	// 推理密钥本身）；② 面板路径的响应在开关开/关两态下逐字节相同（开关不改变普通 Key 行为）。
	plainKey := "sk-pa07beh-" + gc320Tag(t)
	apiKeyRepo := repository.NewAPIKeyRepository(gc320Ent, h.db)
	groupRepo := repository.NewGroupRepository(gc320Ent, h.db)
	apiKeySvc := service.NewAPIKeyService(apiKeyRepo, repository.NewUserRepository(gc320Ent, h.db), groupRepo, nil, nil, nil, &config.Config{})
	var plainID int64
	if err := h.db.QueryRow(`INSERT INTO api_keys (user_id, key, name, status) VALUES ($1,$2,$3,'active') RETURNING id`,
		uid, plainKey, "plain-"+plainKey).Scan(&plainID); err != nil {
		t.Fatalf("PA07BEH insert plain key: %v", err)
	}
	t.Cleanup(func() { _, _ = h.db.Exec(`DELETE FROM api_keys WHERE id = $1`, plainID) })

	// 关闭总开关时普通 Key 仍能通过服务层鉴权。
	if err := h.settingSvc.UpdateSettings(context.Background(), &service.SystemSettings{PersonalAPIKeyEnabled: false}); err != nil {
		t.Fatalf("PA07BEH disable again: %v", err)
	}
	if k, err := apiKeySvc.GetByKey(context.Background(), plainKey); err != nil || k == nil || k.ID != plainID {
		t.Fatalf("PA07BEH ordinary inference key must still resolve while personal switch is off: key=%v err=%v", k != nil, err)
	}
	st, body = gc320Req(t, h.engine, http.MethodGet, "/api/v1/user/profile", "", plainKey, "")
	if st != http.StatusUnauthorized {
		t.Fatalf("PA07BEH ordinary sk- on panel path must stay 401, got status=%d body=%s", st, body)
	}
	t.Logf("PA07BEH ordinary sk- on panel path while personal switch off: status=%d body=%s", st, body)
	// 开启后再核一遍，两次必须同口径（开关不改变普通 Key 在面板路径的结果）。
	if err := h.settingSvc.UpdateSettings(context.Background(), &service.SystemSettings{PersonalAPIKeyEnabled: true}); err != nil {
		t.Fatalf("PA07BEH enable again: %v", err)
	}
	if k, err := apiKeySvc.GetByKey(context.Background(), plainKey); err != nil || k == nil || k.ID != plainID {
		t.Fatalf("PA07BEH ordinary inference key must resolve while personal switch is on: key=%v err=%v", k != nil, err)
	}
	st2, body2 := gc320Req(t, h.engine, http.MethodGet, "/api/v1/user/profile", "", plainKey, "")
	if st2 != st || string(body2) != string(body) {
		t.Fatalf("PA07BEH personal switch changed ordinary sk- panel behavior: off=(%d,%s) on=(%d,%s)", st, body, st2, body2)
	}
	t.Logf("PA07BEH ordinary sk- on panel path while personal switch on: status=%d body=%s (identical to off)", st2, body2)
	// 收尾：恢复缺省形态，避免污染后续用例。
	if _, err := h.db.Exec(`DELETE FROM settings WHERE key=$1`, gc320SettingKeyPersonalAPIKeyEnabled); err != nil {
		t.Fatalf("PA07BEH cleanup: %v", err)
	}
}
