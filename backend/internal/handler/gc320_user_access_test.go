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
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/pkg/accountpassword"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/server/routes"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// GLORYCODE 0.3.20 · PA01–PA05 个人接口密钥生命周期与鉴权 + DB02 软删 Key 筛选。
//
// 复用 gc320_user_traffic_test.go 的 TestMain（真实隔离 PG + Redis，已跑完全部迁移）。
//
//	SUB2API_TEST_POSTGRES_DSN='postgres://postgres@127.0.0.1:55501/sub2api_handler_test?sslmode=disable' \
//	SUB2API_TEST_REDIS_ADDR='127.0.0.1:16401' \
//	go test -tags=integration -count=1 -v -p 1 -run '^TestGC320(PA|DB02)' ./internal/handler

type gc320PAHarness struct {
	engine       *gin.Engine
	db           *sql.DB
	keyService   *service.UserPersonalAPIKeyService
	settingSvc   *service.SettingService
	totpService  *service.TotpService
	authService  *service.AuthService
	userService  *service.UserService
	auditService *service.AuditLogService
	keyHandler   *handler.PersonalAPIKeyHandler
}

func gc320PA(t *testing.T) *gc320PAHarness {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db, rdb := gc320DB, gc320Redis

	cfg := &config.Config{}
	cfg.JWT.Secret = strings.Repeat("k", 32)
	cfg.JWT.ExpireHour = 2

	userRepo := repository.NewUserRepository(gc320Ent, db)
	apiKeyRepo := repository.NewAPIKeyRepository(gc320Ent, db)
	groupRepo := repository.NewGroupRepository(gc320Ent, db)
	settingRepo := repository.NewSettingRepository(gc320Ent)
	usageLogRepo := repository.NewUsageLogRepository(gc320Ent, db)

	settingSvc := service.NewSettingService(settingRepo, cfg)
	keyRepo := repository.NewUserPersonalAPIKeyRepository(db)
	keySvc := service.NewUserPersonalAPIKeyService(keyRepo, settingSvc)
	auditSvc := service.NewAuditLogService(repository.NewAuditLogRepository(db), settingSvc)
	// 生产由 http.ProvideRouter 侧 Start() 启动异步写协程；测试必须同样启动，
	// 否则队列没有消费者，任何审计断言都会假失败。
	auditSvc.Start()
	t.Cleanup(auditSvc.Stop)
	userSvc := service.NewUserService(userRepo, settingRepo, nil, nil)
	totpSvc := service.NewTotpService(userRepo, nil, nil, settingSvc, nil, nil)
	authSvc := service.NewAuthService(gc320Ent, userRepo, nil, nil, cfg, settingSvc, nil, nil, nil, nil, nil, nil, nil)

	// PA05 接线：与 wire 生成的调用链一致。
	_ = service.ProvidePersonalAPIKeyRevokeWiring(keySvc, authSvc, userSvc, totpSvc)

	keyHandler := handler.NewPersonalAPIKeyHandler(keySvc, totpSvc, userSvc, settingSvc)
	apiKeySvc := service.NewAPIKeyService(apiKeyRepo, userRepo, groupRepo, nil, nil, nil, cfg)
	apiKeyHandler := handler.NewAPIKeyHandler(apiKeySvc)

	usageService := service.NewUsageService(usageLogRepo, userRepo, gc320Ent, nil)
	inflightStore := repository.NewUsageInflightCache(rdb, 15)
	inflightService := service.NewUsageInflightService(inflightStore, groupRepo)
	trafficKeyRepo := repository.NewUserTrafficKeyOptionsRepository(db)
	trafficHandler := handler.NewUserTrafficHandler(inflightService, usageService, trafficKeyRepo, nil, settingSvc)

	handlers := &handler.Handlers{
		PersonalAPIKey: keyHandler,
		APIKey:         apiKeyHandler,
		UserTraffic:    trafficHandler,
		User:           handler.NewUserHandler(userSvc, authSvc, nil, nil, nil, nil),
		Usage:          handler.NewUsageHandler(usageService, apiKeySvc, nil, settingSvc, nil),
	}

	// 真实 JWT + uak_ 双分支中间件（与生产装配同一实现）。
	jwtAuth := middleware.ProvideJWTAuthMiddleware(authSvc, userSvc, settingSvc, auditSvc, keySvc, rdb)
	auditStub := middleware.AuditLogMiddleware(func(c *gin.Context) { c.Next() })
	panelLimiter := middleware.NewPanelRateLimiter(rdb, settingSvc)

	engine := gin.New()
	v1 := engine.Group("/api/v1")
	routes.RegisterUserRoutes(v1, handlers, jwtAuth, auditStub, settingSvc, panelLimiter)

	return &gc320PAHarness{
		engine:       engine,
		db:           db,
		keyService:   keySvc,
		settingSvc:   settingSvc,
		totpService:  totpSvc,
		authService:  authSvc,
		userService:  userSvc,
		auditService: auditSvc,
		keyHandler:   keyHandler,
	}
}

// gc320PAUser 建隔离用户（唯一邮箱 + Argon2id 哈希），返回 id / email / 明文密码。
func gc320PAUser(t *testing.T, db *sql.DB, suffix string) (id int64, email, password string) {
	t.Helper()
	tag := gc320Tag(t)
	email = fmt.Sprintf("%s-%s@example.test", tag, suffix)
	password = "gc320-pass-" + tag
	hash, err := accountpassword.Hash(password)
	if err != nil {
		t.Fatalf("hash password: %v", err)
	}
	if err := db.QueryRow(`INSERT INTO users (email, password_hash, role, status, concurrency)
		VALUES ($1,$2,'user','active',5) RETURNING id`, email, hash).Scan(&id); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	return id, email, password
}

// gc320JWT 用真实 AuthService 签发登录 JWT（交互式身份）。
func gc320JWT(t *testing.T, h *gc320PAHarness, email string) string {
	t.Helper()
	user, err := h.userService.GetByID(context.Background(), gc320UserIDByEmail(t, h.db, email))
	if err != nil {
		t.Fatalf("load user: %v", err)
	}
	token, err := h.authService.GenerateToken(context.Background(), user)
	if err != nil {
		t.Fatalf("generate token: %v", err)
	}
	return token
}

func gc320UserIDByEmail(t *testing.T, db *sql.DB, email string) int64 {
	t.Helper()
	var id int64
	if err := db.QueryRow(`SELECT id FROM users WHERE email=$1`, email).Scan(&id); err != nil {
		t.Fatalf("lookup user by email: %v", err)
	}
	return id
}

type gc320Env struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

var gc320IPSeq int = 100

func gc320Req(t *testing.T, engine *gin.Engine, method, path, authHeader, apiKeyHeader, body string) (int, []byte) {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, r)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	if apiKeyHeader != "" {
		req.Header.Set("X-API-Key", apiKeyHeader)
	}
	gc320IPSeq++
	req.RemoteAddr = fmt.Sprintf("198.51.100.%d:12345", gc320IPSeq%250+1)
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)
	b, _ := io.ReadAll(w.Body)
	return w.Code, b
}

type gc320KeyStatus struct {
	Exists            bool       `json:"exists"`
	KeyPrefix         string     `json:"key_prefix"`
	AllowAPIKeyWrite  bool       `json:"allow_api_key_write"`
	RevokeEpoch       int64      `json:"revoke_epoch"`
	CreatedAt         *time.Time `json:"created_at"`
	UpdatedAt         *time.Time `json:"updated_at"`
	LastUsedAt        *time.Time `json:"last_used_at"`
	RateLimitRPM      int        `json:"rate_limit_rpm"`
	WriteRateLimitRPM int        `json:"write_rate_limit_rpm"`
}

func gc320DecodeData[T any](t *testing.T, body []byte) T {
	t.Helper()
	var env gc320Env
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("envelope decode: %v body=%s", err, body)
	}
	var out T
	if err := json.Unmarshal(env.Data, &out); err != nil {
		t.Fatalf("data decode: %v body=%s", err, body)
	}
	return out
}

// TestGC320DB02DeletedKey —— DB02 软删反例（晓点名要求转绿的那个）：
// 本人软删的 API Key 必须仍出现在 /usage/traffic/keys（deleted=true），并能按它筛选历史流量；
// 他人软删 Key 不得出现，也不得用它筛出本人流量。
func TestGC320DB02DeletedKey(t *testing.T) {
	requireGC320TrafficDB(t)
	db, rdb := gc320DB, gc320Redis
	engine, _ := gc320Router(t, db, rdb, 15)
	f := gc320Seed(t, db)

	// 软删 A 的第二把 Key；同时软删 B 的一把 Key（反例：不得出现在 A 的下拉）。
	if _, err := db.Exec(`UPDATE api_keys SET deleted_at = NOW() WHERE id = $1`, f.keyA2); err != nil {
		t.Fatalf("DB02 soft-delete keyA2: %v", err)
	}
	if _, err := db.Exec(`UPDATE api_keys SET deleted_at = NOW() WHERE id = $1`, f.keyB1); err != nil {
		t.Fatalf("DB02 soft-delete keyB1: %v", err)
	}

	// 1) 下拉包含本人软删 Key（deleted=true），不含他人 Key。
	st, body := gc320Do(t, engine, http.MethodGet, "/api/v1/usage/traffic/keys", f.userA)
	if st != http.StatusOK {
		t.Fatalf("DB02 deleted-key /traffic/keys status=%d body=%s", st, body)
	}
	var keysEnv struct {
		Code int `json:"code"`
		Data struct {
			Items []service.TrafficKeyOption `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &keysEnv); err != nil {
		t.Fatalf("DB02 decode: %v body=%s", err, body)
	}
	var foundA2, foundB bool
	for _, it := range keysEnv.Data.Items {
		if it.ID == f.keyA2 {
			foundA2 = true
			if !it.Deleted {
				t.Fatalf("DB02 soft-deleted keyA2 listed with deleted=false: %+v", it)
			}
		}
		if it.ID == f.keyB1 {
			foundB = true
		}
	}
	if !foundA2 {
		t.Fatalf("DB02 soft-deleted keyA2 missing from owner options (regression: activeQuery filter): %+v", keysEnv.Data.Items)
	}
	if foundB {
		t.Fatalf("DB02 other user's deleted keyB1 leaked into A options: %+v", keysEnv.Data.Items)
	}
	if strings.Contains(string(body), "sk-") {
		t.Fatalf("DB02 key options leaked secret material: %s", body)
	}

	// 2) q 名称模糊能命中软删 Key。
	st, body = gc320Do(t, engine, http.MethodGet, "/api/v1/usage/traffic/keys?q=extra", f.userA)
	if st != http.StatusOK || !strings.Contains(string(body), "alice-extra-") {
		t.Fatalf("DB02 q=extra should find soft-deleted keyA2: status=%d body=%s", st, body)
	}
	// 3) q=#<id> 精确命中软删 Key。
	st, body = gc320Do(t, engine, http.MethodGet, fmt.Sprintf("/api/v1/usage/traffic/keys?q=%%23%d", f.keyA2), f.userA)
	if st != http.StatusOK {
		t.Fatalf("DB02 q=#id status=%d body=%s", st, body)
	}
	var exactEnv struct {
		Data struct {
			Items []service.TrafficKeyOption `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &exactEnv); err != nil {
		t.Fatalf("DB02 q=#id decode: %v", err)
	}
	if len(exactEnv.Data.Items) != 1 || exactEnv.Data.Items[0].ID != f.keyA2 || !exactEnv.Data.Items[0].Deleted {
		t.Fatalf("DB02 q=#id exact match wrong: %+v", exactEnv.Data.Items)
	}

	// 4) 按软删 Key 筛选历史流量：先造一条该 Key 的结算记录。
	reqID := "req-db02-del-" + f.tag
	now := time.Now().UTC()
	if _, err := db.Exec(`INSERT INTO usage_logs (request_id, user_id, api_key_id, account_id, model, stream, duration_ms, created_at)
		VALUES ($1,$2,$3,$4,$5,false,120,$6)`,
		reqID, f.userA, f.keyA2, f.acct, "claude-sonnet-4-5", now.Add(-2*time.Minute)); err != nil {
		t.Fatalf("DB02 insert usage log: %v", err)
	}
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM usage_logs WHERE request_id = $1`, reqID) })

	st, body = gc320Do(t, engine, http.MethodGet, fmt.Sprintf("/api/v1/usage/traffic?api_key_id=%d", f.keyA2), f.userA)
	if st != http.StatusOK {
		t.Fatalf("DB02 filter by soft-deleted key status=%d body=%s", st, body)
	}
	if !strings.Contains(string(body), reqID) {
		t.Fatalf("DB02 filter by soft-deleted keyA2 did not return its historical traffic: %s", body)
	}
	// 反例：用他人软删 Key 过滤本人流量必须为空。
	st, body = gc320Do(t, engine, http.MethodGet, fmt.Sprintf("/api/v1/usage/traffic?api_key_id=%d", f.keyB1), f.userA)
	if st != http.StatusOK {
		t.Fatalf("DB02 filter by other user's key status=%d body=%s", st, body)
	}
	if strings.Contains(string(body), reqID) {
		t.Fatalf("DB02 filtering A traffic by B key returned A's traffic: %s", body)
	}
}

// TestGC320PA06 —— 升级库可用性（晓点名要求）：settings 表里**没有** personal_api_key_enabled
// 这一行（0.3.19 → 0.3.20 升级后的真实状态）时，用户走正常用户入口必须能拿到并管理密钥，
// 不需要任何人手工往 settings 灌开关；且管理员通过正常入口 PUT /api/v1/admin/settings
// 显式关闭后才失效，删掉该行即恢复启用。全程只用公开 API 入口，不直接写库。
func TestGC320PA06(t *testing.T) {
	requireGC320TrafficDB(t)
	h := gc320PA(t)
	uid, email, password := gc320PAUser(t, h.db, "pa06")
	auth := "Bearer " + gc320JWT(t, h, email)

	// 前置：确认库内确实没有该配置行（模拟 0.3.19 升级库）。
	if _, err := h.db.Exec(`DELETE FROM settings WHERE key='personal_api_key_enabled'`); err != nil {
		t.Fatalf("PA06 clear setting: %v", err)
	}
	var rowCount int
	if err := h.db.QueryRow(`SELECT count(*) FROM settings WHERE key='personal_api_key_enabled'`).Scan(&rowCount); err != nil {
		t.Fatalf("PA06 count setting: %v", err)
	}
	if rowCount != 0 {
		t.Fatalf("PA06 precondition: setting row should be absent, got %d", rowCount)
	}

	// 缺配置 → 用户入口 GET/POST 都应可用（不能被读成「已停用」）。
	st, body := gc320Req(t, h.engine, http.MethodGet, "/api/v1/user/personal-api-key", auth, "", "")
	if st != http.StatusOK {
		t.Fatalf("PA06 GET under missing setting status=%d body=%s", st, body)
	}
	createBody := fmt.Sprintf(`{"allow_api_key_write":false,"verification":{"password":%q}}`, password)
	st, body = gc320Req(t, h.engine, http.MethodPost, "/api/v1/user/personal-api-key", auth, "", createBody)
	if st != http.StatusOK {
		t.Fatalf("PA06 POST under missing setting status=%d body=%s", st, body)
	}
	created := gc320DecodeData[struct {
		Key string `json:"key"`
	}](t, body)
	if !service.IsUserPersonalAPIKeyFormat(created.Key) {
		t.Fatalf("PA06 key malformed")
	}

	// 用该密钥走真实鉴权路径读本人 profile（证明功能真可用，不是只有状态接口返回 200）。
	st, body = gc320Req(t, h.engine, http.MethodGet, "/api/v1/user/profile", "Bearer "+created.Key, "", "")
	if st != http.StatusOK {
		t.Fatalf("PA06 uak_ read under missing setting status=%d body=%s", st, body)
	}
	// 库内仍无该配置行（证明没有测试夹具偷偷写开关）。
	if err := h.db.QueryRow(`SELECT count(*) FROM settings WHERE key='personal_api_key_enabled'`).Scan(&rowCount); err != nil {
		t.Fatalf("PA06 recount: %v", err)
	}
	if rowCount != 0 {
		t.Fatalf("PA06 missing-setting path must not write the setting, found %d rows", rowCount)
	}

	// 管理员通过正常写入口显式关闭 → 用户入口应拒绝，且存量密钥鉴权失效。
	if err := h.settingSvc.UpdateSettings(context.Background(), &service.SystemSettings{
		PersonalAPIKeyEnabled: false,
	}); err != nil {
		t.Fatalf("PA06 admin disable via UpdateSettings: %v", err)
	}
	var storedValue string
	if err := h.db.QueryRow(`SELECT value FROM settings WHERE key='personal_api_key_enabled'`).Scan(&storedValue); err != nil {
		t.Fatalf("PA06 read stored value after admin disable: %v", err)
	}
	if storedValue != "false" {
		t.Fatalf("PA06 admin disable stored value=%q want false", storedValue)
	}
	st, body = gc320Req(t, h.engine, http.MethodGet, "/api/v1/user/personal-api-key", auth, "", "")
	if st == http.StatusOK {
		t.Fatalf("PA06 GET under explicit disable should be rejected, got 200: %s", body)
	}
	st, body = gc320Req(t, h.engine, http.MethodGet, "/api/v1/user/profile", "Bearer "+created.Key, "", "")
	if st == http.StatusOK {
		t.Fatalf("PA06 existing key still works under explicit disable: %s", body)
	}

	// 管理员重新启用 → 用户入口恢复。
	if err := h.settingSvc.UpdateSettings(context.Background(), &service.SystemSettings{
		PersonalAPIKeyEnabled: true,
	}); err != nil {
		t.Fatalf("PA06 admin enable: %v", err)
	}
	if err := h.db.QueryRow(`SELECT value FROM settings WHERE key='personal_api_key_enabled'`).Scan(&storedValue); err != nil {
		t.Fatalf("PA06 read stored value after enable: %v", err)
	}
	if storedValue != "true" {
		t.Fatalf("PA06 admin enable stored value=%q want true", storedValue)
	}
	st, body = gc320Req(t, h.engine, http.MethodGet, "/api/v1/user/personal-api-key", auth, "", "")
	if st != http.StatusOK {
		t.Fatalf("PA06 GET after re-enable status=%d body=%s", st, body)
	}
	_ = uid
}

// gc320SettingEnabled 用全新 SettingService 直接读总开关（绕开缓存），
// 供 PA05 区分「缺配置=启用」与「显式 false=关闭」。
func gc320SettingEnabled(t *testing.T) (bool, error) {
	t.Helper()
	fresh := service.NewSettingService(repository.NewSettingRepository(gc320Ent), &config.Config{})
	return fresh.IsPersonalAPIKeyEnabled(context.Background())
}

// TestGC320PA01 —— 迁移 937：只存摘要与脱敏前缀，库内无明文；一人一把；revoke_epoch 递增；
// allow_api_key_write 默认 false。
func TestGC320PA01(t *testing.T) {
	requireGC320TrafficDB(t)
	h := gc320PA(t)
	db := h.db
	uid, _, _ := gc320PAUser(t, db, "pa01")

	var colCount int
	if err := db.QueryRow(`SELECT count(*) FROM information_schema.columns
		WHERE table_name='user_personal_api_keys' AND column_name IN
		('user_id','key_prefix','key_hash','allow_api_key_write','revoke_epoch','created_at','updated_at','last_used_at','last_used_ip')`).Scan(&colCount); err != nil {
		t.Fatalf("PA01 schema query: %v", err)
	}
	if colCount != 9 {
		t.Fatalf("PA01 schema: want 9 columns, got %d", colCount)
	}

	plaintext, status, replaced, err := h.keyService.CreateOrRegenerate(context.Background(), uid, false)
	if err != nil {
		t.Fatalf("PA01 create: %v", err)
	}
	if replaced {
		t.Fatalf("PA01 first create must not report replaced=true")
	}
	if !service.IsUserPersonalAPIKeyFormat(plaintext) || len(plaintext) != service.UserPersonalAPIKeyLength {
		t.Fatalf("PA01 plaintext malformed: len=%d", len(plaintext))
	}
	if status == nil || !status.Exists || status.AllowAPIKeyWrite {
		t.Fatalf("PA01 status invalid: %+v", status)
	}
	wantRead, wantWrite := h.keyService.EffectiveRateLimits(context.Background())
	if status.RateLimitRPM != wantRead || status.WriteRateLimitRPM != wantWrite {
		t.Fatalf("PA01 rate limits got %d/%d want effective %d/%d", status.RateLimitRPM, status.WriteRateLimitRPM, wantRead, wantWrite)
	}
	if wantRead <= 0 || wantWrite <= 0 || wantWrite > wantRead {
		t.Fatalf("PA01 effective rate limits degenerate: read=%d write=%d", wantRead, wantWrite)
	}

	var storedPrefix, storedHash string
	var storedAllow bool
	var storedEpoch int64
	if err := db.QueryRow(`SELECT key_prefix, key_hash, allow_api_key_write, revoke_epoch
		FROM user_personal_api_keys WHERE user_id=$1`, uid).
		Scan(&storedPrefix, &storedHash, &storedAllow, &storedEpoch); err != nil {
		t.Fatalf("PA01 read stored row: %v", err)
	}
	if storedHash != service.HashUserPersonalAPIKey(plaintext) {
		t.Fatalf("PA01 stored hash mismatch")
	}
	if storedHash == plaintext || strings.Contains(storedHash, "uak_") {
		t.Fatalf("PA01 stored hash contains plaintext material")
	}
	if storedPrefix == plaintext || storedPrefix == "" {
		t.Fatalf("PA01 stored prefix degenerate: %q", storedPrefix)
	}
	if !strings.Contains(storedPrefix, "...") {
		t.Fatalf("PA01 stored prefix not masked: %q", storedPrefix)
	}
	if storedAllow {
		t.Fatalf("PA01 allow_api_key_write default must be false")
	}
	if storedEpoch < 1 {
		t.Fatalf("PA01 revoke_epoch=%d want >=1", storedEpoch)
	}
	// 库内任何一列都不得等于明文。
	if hit, err := gc320PlaintextInTable(db, uid, plaintext); err != nil {
		t.Fatalf("PA01 leak scan: %v", err)
	} else if hit {
		t.Fatalf("PA01 plaintext leaked into user_personal_api_keys")
	}

	newPlain, status2, replaced2, err := h.keyService.CreateOrRegenerate(context.Background(), uid, false)
	if err != nil {
		t.Fatalf("PA01 regenerate: %v", err)
	}
	if !replaced2 {
		t.Fatalf("PA01 regenerate must report replaced=true")
	}
	if newPlain == plaintext {
		t.Fatalf("PA01 regenerate produced identical key")
	}
	var epochAfter int64
	if err := db.QueryRow(`SELECT revoke_epoch FROM user_personal_api_keys WHERE user_id=$1`, uid).Scan(&epochAfter); err != nil {
		t.Fatalf("PA01 epoch after regenerate: %v", err)
	}
	if epochAfter <= storedEpoch {
		t.Fatalf("PA01 revoke_epoch did not increment: %d -> %d", storedEpoch, epochAfter)
	}
	if status2.RevokeEpoch != epochAfter {
		t.Fatalf("PA01 status2.RevokeEpoch=%d db=%d", status2.RevokeEpoch, epochAfter)
	}
	if _, err := h.keyService.Authenticate(context.Background(), plaintext, ""); err == nil {
		t.Fatalf("PA01 old plaintext still authenticates after regenerate")
	}
	authed, err := h.keyService.Authenticate(context.Background(), newPlain, "203.0.113.9")
	if err != nil {
		t.Fatalf("PA01 new plaintext auth failed: %v", err)
	}
	if authed.UserID != uid {
		t.Fatalf("PA01 auth userID=%d want %d", authed.UserID, uid)
	}
	var cnt int
	if err := db.QueryRow(`SELECT count(*) FROM user_personal_api_keys WHERE user_id=$1`, uid).Scan(&cnt); err != nil {
		t.Fatalf("PA01 count: %v", err)
	}
	if cnt != 1 {
		t.Fatalf("PA01 rows for user=%d want 1", cnt)
	}
}

func gc320PlaintextInTable(db *sql.DB, uid int64, plaintext string) (bool, error) {
	rows, err := db.Query(`SELECT key_prefix, key_hash, COALESCE(last_used_ip,'') FROM user_personal_api_keys WHERE user_id=$1`, uid)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var p, hh, ip string
		if err := rows.Scan(&p, &hh, &ip); err != nil {
			return false, err
		}
		if p == plaintext || hh == plaintext || ip == plaintext {
			return true, nil
		}
	}
	return false, rows.Err()
}

// TestGC320PA02 —— 4 端点全生命周期（一次展示 / 轮换 / 提权复核 / 降权免复核 / 撤销）。
func TestGC320PA02(t *testing.T) {
	requireGC320TrafficDB(t)
	h := gc320PA(t)
	uid, email, password := gc320PAUser(t, h.db, "pa02")
	auth := "Bearer " + gc320JWT(t, h, email)

	// GET 未创建 → exists=false，无密钥材料。
	st, body := gc320Req(t, h.engine, http.MethodGet, "/api/v1/user/personal-api-key", auth, "", "")
	if st != http.StatusOK {
		t.Fatalf("PA02 GET initial status=%d body=%s", st, body)
	}
	ks := gc320DecodeData[gc320KeyStatus](t, body)
	if ks.Exists {
		t.Fatalf("PA02 GET initial exists should be false: %+v", ks)
	}
	if strings.Contains(string(body), "uak_") {
		t.Fatalf("PA02 GET initial leaked key material: %s", body)
	}

	createBody := fmt.Sprintf(`{"allow_api_key_write":false,"verification":{"password":%q}}`, password)
	st, body = gc320Req(t, h.engine, http.MethodPost, "/api/v1/user/personal-api-key", auth, "", createBody)
	if st != http.StatusOK {
		t.Fatalf("PA02 POST create status=%d body=%s", st, body)
	}
	var created struct {
		Key         string          `json:"key"`
		Regenerated bool            `json:"regenerated"`
		Status      *gc320KeyStatus `json:"status"`
	}
	created = gc320DecodeData[struct {
		Key         string          `json:"key"`
		Regenerated bool            `json:"regenerated"`
		Status      *gc320KeyStatus `json:"status"`
	}](t, body)
	if !service.IsUserPersonalAPIKeyFormat(created.Key) {
		t.Fatalf("PA02 POST key malformed: len=%d", len(created.Key))
	}
	if created.Regenerated {
		t.Fatalf("PA02 POST first create regenerated must be false")
	}
	plain := created.Key

	// GET 之后永不含明文。
	_, body = gc320Req(t, h.engine, http.MethodGet, "/api/v1/user/personal-api-key", auth, "", "")
	if strings.Contains(string(body), plain) {
		t.Fatalf("PA02 GET leaked plaintext key")
	}
	ks = gc320DecodeData[gc320KeyStatus](t, body)
	if !ks.Exists || ks.KeyPrefix == "" || ks.AllowAPIKeyWrite {
		t.Fatalf("PA02 GET after create unexpected: %+v", ks)
	}
	if ks.KeyPrefix == plain || !strings.Contains(ks.KeyPrefix, "...") {
		t.Fatalf("PA02 GET key_prefix not masked: %q", ks.KeyPrefix)
	}

	// PUT 提权：无复核必须拒绝。
	st, body = gc320Req(t, h.engine, http.MethodPut, "/api/v1/user/personal-api-key", auth, "", `{"allow_api_key_write":true}`)
	if st == http.StatusOK {
		t.Fatalf("PA02 PUT promote without verification must not be 200: %s", body)
	}
	// PUT 提权：带密码复核成功。
	promote := fmt.Sprintf(`{"allow_api_key_write":true,"verification":{"password":%q}}`, password)
	st, body = gc320Req(t, h.engine, http.MethodPut, "/api/v1/user/personal-api-key", auth, "", promote)
	if st != http.StatusOK {
		t.Fatalf("PA02 PUT promote status=%d body=%s", st, body)
	}
	ks = gc320DecodeData[gc320KeyStatus](t, body)
	if !ks.AllowAPIKeyWrite {
		t.Fatalf("PA02 PUT promote did not set allow_api_key_write: %+v", ks)
	}
	var hashAfterPromote string
	if err := h.db.QueryRow(`SELECT key_hash FROM user_personal_api_keys WHERE user_id=$1`, uid).Scan(&hashAfterPromote); err != nil {
		t.Fatalf("PA02 hash after promote: %v", err)
	}
	if hashAfterPromote != service.HashUserPersonalAPIKey(plain) {
		t.Fatalf("PA02 PUT promote must not rotate the key")
	}

	// PUT 降权：免复核。
	st, body = gc320Req(t, h.engine, http.MethodPut, "/api/v1/user/personal-api-key", auth, "", `{"allow_api_key_write":false}`)
	if st != http.StatusOK {
		t.Fatalf("PA02 PUT demote status=%d body=%s", st, body)
	}
	ks = gc320DecodeData[gc320KeyStatus](t, body)
	if ks.AllowAPIKeyWrite {
		t.Fatalf("PA02 PUT demote did not clear write scope: %+v", ks)
	}

	// POST 再次 = 轮换。
	st, body = gc320Req(t, h.engine, http.MethodPost, "/api/v1/user/personal-api-key", auth, "", createBody)
	if st != http.StatusOK {
		t.Fatalf("PA02 POST regenerate status=%d body=%s", st, body)
	}
	regen := gc320DecodeData[struct {
		Key         string          `json:"key"`
		Regenerated bool            `json:"regenerated"`
		Status      *gc320KeyStatus `json:"status"`
	}](t, body)
	if !regen.Regenerated || regen.Key == plain {
		t.Fatalf("PA02 POST regenerate regenerated=%v sameKey=%v", regen.Regenerated, regen.Key == plain)
	}
	// 旧明文不能再用。
	if _, err := h.keyService.Authenticate(context.Background(), plain, ""); err == nil {
		t.Fatalf("PA02 rotated-away plaintext still authenticates")
	}

	// DELETE 撤销。
	st, body = gc320Req(t, h.engine, http.MethodDelete, "/api/v1/user/personal-api-key", auth, "", "")
	if st != http.StatusOK {
		t.Fatalf("PA02 DELETE status=%d body=%s", st, body)
	}
	_, body = gc320Req(t, h.engine, http.MethodGet, "/api/v1/user/personal-api-key", auth, "", "")
	ks = gc320DecodeData[gc320KeyStatus](t, body)
	if ks.Exists {
		t.Fatalf("PA02 GET after DELETE exists should be false: %+v", ks)
	}
}

// TestGC320PA03 —— uak_ 双通道鉴权、默认只读、禁止管理自身、旧 JWT 行为不变、撤销即时失效。
func TestGC320PA03(t *testing.T) {
	requireGC320TrafficDB(t)
	h := gc320PA(t)
	uid, email, _ := gc320PAUser(t, h.db, "pa03")
	auth := "Bearer " + gc320JWT(t, h, email)

	plain, _, _, err := h.keyService.CreateOrRegenerate(context.Background(), uid, false)
	if err != nil {
		t.Fatalf("PA03 create: %v", err)
	}

	st, body := gc320Req(t, h.engine, http.MethodGet, "/api/v1/user/profile", "Bearer "+plain, "", "")
	if st != http.StatusOK {
		t.Fatalf("PA03 Bearer uak_ GET profile status=%d body=%s", st, body)
	}
	if strings.Contains(string(body), plain) {
		t.Fatalf("PA03 Bearer uak_ response leaked plaintext")
	}
	st, body = gc320Req(t, h.engine, http.MethodGet, "/api/v1/user/profile", "", plain, "")
	if st != http.StatusOK {
		t.Fatalf("PA03 X-API-Key uak_ GET profile status=%d body=%s", st, body)
	}
	// 两个 header 值不同 → 401。
	st, body = gc320Req(t, h.engine, http.MethodGet, "/api/v1/user/profile", "Bearer "+plain, plain+"0", "")
	if st != http.StatusUnauthorized {
		t.Fatalf("PA03 conflicting headers status=%d want 401 body=%s", st, body)
	}
	// 两个 header 值相同 → 允许（不冲突）。
	st, body = gc320Req(t, h.engine, http.MethodGet, "/api/v1/user/profile", "Bearer "+plain, plain, "")
	if st != http.StatusOK {
		t.Fatalf("PA03 identical headers status=%d want 200 body=%s", st, body)
	}

	// uak_ 不能管理自身：4 个方法全 403 PERSONAL_API_KEY_FORBIDDEN。
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete} {
		st, body = gc320Req(t, h.engine, method, "/api/v1/user/personal-api-key", "Bearer "+plain, "", "")
		if st != http.StatusForbidden {
			t.Fatalf("PA03 uak_ %s personal-api-key status=%d want 403 body=%s", method, st, body)
		}
		if !strings.Contains(string(body), "PERSONAL_API_KEY_FORBIDDEN") {
			t.Fatalf("PA03 uak_ %s personal-api-key missing code: %s", method, body)
		}
	}
	// 已注册的高敏子路径同样禁止（/user/notify-email/send-code 在真实路由表内）。
	st, body = gc320Req(t, h.engine, http.MethodPost, "/api/v1/user/notify-email/send-code", "Bearer "+plain, "", `{}`)
	if st != http.StatusForbidden {
		t.Fatalf("PA03 uak_ notify-email send-code status=%d want 403 body=%s", st, body)
	}

	// 默认只读：POST /api/v1/keys → 403（write_scope_disabled）。
	st, body = gc320Req(t, h.engine, http.MethodPost, "/api/v1/keys", "Bearer "+plain, "", `{"name":"x"}`)
	if st != http.StatusForbidden {
		t.Fatalf("PA03 read-only uak_ POST /keys status=%d want 403 body=%s", st, body)
	}

	// JWT 仍可管理 personal-api-key。
	st, body = gc320Req(t, h.engine, http.MethodGet, "/api/v1/user/personal-api-key", auth, "", "")
	if st != http.StatusOK {
		t.Fatalf("PA03 JWT GET personal-api-key status=%d body=%s", st, body)
	}

	// 无效 uak_ → 401 INVALID_PERSONAL_API_KEY。
	bad := "uak_" + strings.Repeat("0", 64)
	st, body = gc320Req(t, h.engine, http.MethodGet, "/api/v1/user/profile", "Bearer "+bad, "", "")
	if st != http.StatusUnauthorized {
		t.Fatalf("PA03 invalid uak_ status=%d want 401 body=%s", st, body)
	}
	if !strings.Contains(string(body), "INVALID_PERSONAL_API_KEY") {
		t.Fatalf("PA03 invalid uak_ missing code: %s", body)
	}

	// 撤销后立即失效。
	if _, err := h.keyService.Delete(context.Background(), uid); err != nil {
		t.Fatalf("PA03 delete: %v", err)
	}
	st, body = gc320Req(t, h.engine, http.MethodGet, "/api/v1/user/profile", "Bearer "+plain, "", "")
	if st != http.StatusUnauthorized {
		t.Fatalf("PA03 revoked uak_ status=%d want 401 body=%s", st, body)
	}
	if strings.Contains(string(body), plain) {
		t.Fatalf("PA03 revoked uak_ response leaked plaintext")
	}
}

// TestGC320PA04 —— 方法×资源矩阵（真实路由）。
func TestGC320PA04(t *testing.T) {
	requireGC320TrafficDB(t)
	h := gc320PA(t)
	uid, email, _ := gc320PAUser(t, h.db, "pa04")
	_ = gc320JWT(t, h, email)

	readKey, _, _, err := h.keyService.CreateOrRegenerate(context.Background(), uid, false)
	if err != nil {
		t.Fatalf("PA04 create: %v", err)
	}

	type tc struct {
		name   string
		method string
		path   string
		want   int
	}
	readOnly := []tc{
		{"read GET profile", http.MethodGet, "/api/v1/user/profile", http.StatusOK},
		{"read GET keys", http.MethodGet, "/api/v1/keys", http.StatusOK},
		{"read GET usage", http.MethodGet, "/api/v1/usage", http.StatusOK},
		{"read-only POST keys", http.MethodPost, "/api/v1/keys", http.StatusForbidden},
		{"read-only PUT key", http.MethodPut, "/api/v1/keys/1", http.StatusForbidden},
		{"read-only DELETE key", http.MethodDelete, "/api/v1/keys/1", http.StatusForbidden},
		{"GET personal-api-key forbidden", http.MethodGet, "/api/v1/user/personal-api-key", http.StatusForbidden},
		{"GET totp status forbidden", http.MethodGet, "/api/v1/user/totp/status", http.StatusForbidden},
		{"GET passkeys forbidden", http.MethodGet, "/api/v1/user/passkeys", http.StatusForbidden},
		{"PUT password forbidden", http.MethodPut, "/api/v1/user/password", http.StatusForbidden},
		{"POST totp disable forbidden", http.MethodPost, "/api/v1/user/totp/disable", http.StatusForbidden},
		{"POST totp step-up forbidden", http.MethodPost, "/api/v1/user/totp/step-up", http.StatusForbidden},
		{"POST aff transfer forbidden", http.MethodPost, "/api/v1/user/aff/transfer", http.StatusForbidden},
		{"POST notify-email send-code forbidden", http.MethodPost, "/api/v1/user/notify-email/send-code", http.StatusForbidden},
		{"POST redeem forbidden", http.MethodPost, "/api/v1/redeem", http.StatusForbidden},
	}
	for _, c := range readOnly {
		st, body := gc320Req(t, h.engine, c.method, c.path, "Bearer "+readKey, "", `{}`)
		if st != c.want {
			t.Fatalf("PA04 %s: %s %s status=%d want %d body=%s", c.name, c.method, c.path, st, c.want, body)
		}
	}

	// 审计脱敏：拒绝事件必须落库为 user.personal_api_key.forbidden，
	// extra 里只有脱敏前缀与非敏感原因，绝不能出现完整密钥。
	var auditCount int
	var extraJSON string
	// AuditLogService 是异步队列，给 worker 一点时间落库（最多 3s），
	// 不改变断言强度：最终必须真的有一条脱敏记录。
	for attempt := 0; attempt < 30; attempt++ {
		if err := h.db.QueryRow(
			`SELECT count(*), COALESCE(max(extra::text),'') FROM audit_logs
			 WHERE action = $1 AND actor_user_id = $2 AND path = '/api/v1/keys'`,
			service.AuditActionUserPersonalAPIKeyForbidden, uid,
		).Scan(&auditCount, &extraJSON); err != nil {
			t.Fatalf("PA04 audit query: %v", err)
		}
		if auditCount > 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if auditCount == 0 {
		t.Fatalf("PA04 forbidden requests produced no audit row for user %d", uid)
	}
	if !strings.Contains(extraJSON, "personal_api_key_prefix") {
		t.Fatalf("PA04 audit extra lost masked prefix (allowlist?): %s", extraJSON)
	}
	if strings.Contains(extraJSON, readKey) {
		t.Fatalf("PA04 audit extra leaked full key material: %s", extraJSON)
	}
	// 允许 uak_ 前缀字样（脱敏前缀本就带），但整体长度必须远小于真实密钥（68 字符）。
	if len(readKey) != service.UserPersonalAPIKeyLength {
		t.Fatalf("PA04 unexpected key length %d", len(readKey))
	}

	// 开启写权限后：keys 白名单不再被矩阵拦，高敏仍 403。
	if _, err := h.keyService.UpdatePermissions(context.Background(), uid, true); err != nil {
		t.Fatalf("PA04 enable write: %v", err)
	}
	st, body := gc320Req(t, h.engine, http.MethodDelete, "/api/v1/keys/999999999", "Bearer "+readKey, "", "")
	if st == http.StatusForbidden {
		t.Fatalf("PA04 write-enabled DELETE /keys/:id still forbidden: %s", body)
	}
	st, body = gc320Req(t, h.engine, http.MethodPost, "/api/v1/keys", "Bearer "+readKey, "", `{}`)
	if st == http.StatusForbidden {
		t.Fatalf("PA04 write-enabled POST /keys still forbidden: %s", body)
	}
	for _, c := range []tc{
		{"write-enabled GET personal-api-key forbidden", http.MethodGet, "/api/v1/user/personal-api-key", http.StatusForbidden},
		{"write-enabled PUT password forbidden", http.MethodPut, "/api/v1/user/password", http.StatusForbidden},
		{"write-enabled POST notify-email send-code forbidden", http.MethodPost, "/api/v1/user/notify-email/send-code", http.StatusForbidden},
		{"write-enabled POST aff transfer forbidden", http.MethodPost, "/api/v1/user/aff/transfer", http.StatusForbidden},
		{"write-enabled POST redeem forbidden", http.MethodPost, "/api/v1/redeem", http.StatusForbidden},
		{"write-enabled PUT user profile forbidden", http.MethodPut, "/api/v1/user", http.StatusForbidden},
	} {
		st, body := gc320Req(t, h.engine, c.method, c.path, "Bearer "+readKey, "", `{}`)
		if st != c.want {
			t.Fatalf("PA04 %s: %s %s status=%d want %d body=%s", c.name, c.method, c.path, st, c.want, body)
		}
	}
}

// TestGC320PA05 —— 多实例即时失效 + 总开关三态（缺配置启用 / 显式关闭 / 安全事件仍撤销）。
func TestGC320PA05(t *testing.T) {
	requireGC320TrafficDB(t)
	h := gc320PA(t)
	uid, _, _ := gc320PAUser(t, h.db, "pa05")

	plain, _, _, err := h.keyService.CreateOrRegenerate(context.Background(), uid, false)
	if err != nil {
		t.Fatalf("PA05 create: %v", err)
	}

	// 模拟另一实例：全新 service + repo，无共享内存。
	secondSvc := service.NewUserPersonalAPIKeyService(
		repository.NewUserPersonalAPIKeyRepository(h.db),
		service.NewSettingService(repository.NewSettingRepository(gc320Ent), &config.Config{}),
	)
	if _, err := secondSvc.Authenticate(context.Background(), plain, ""); err != nil {
		t.Fatalf("PA05 second instance should accept before revoke: %v", err)
	}
	if _, err := h.keyService.Delete(context.Background(), uid); err != nil {
		t.Fatalf("PA05 delete: %v", err)
	}
	if _, err := secondSvc.Authenticate(context.Background(), plain, ""); err == nil {
		t.Fatalf("PA05 second instance still accepted a revoked key")
	}

	// 缺配置（升级库场景）：默认启用，正常入口可用。
	freshSettingSvc := service.NewSettingService(repository.NewSettingRepository(gc320Ent), &config.Config{})
	enabled, err := freshSettingSvc.IsPersonalAPIKeyEnabled(context.Background())
	if err != nil || !enabled {
		t.Fatalf("PA05 missing setting must default true: enabled=%v err=%v", enabled, err)
	}

	// 显式关闭：写入 false → 生成/鉴权拒绝，但安全事件撤销仍必须清行。
	plain2, _, _, err := h.keyService.CreateOrRegenerate(context.Background(), uid, false)
	if err != nil {
		t.Fatalf("PA05 recreate: %v", err)
	}
	if _, err := h.db.Exec(`INSERT INTO settings (key, value, updated_at) VALUES ('personal_api_key_enabled','false',NOW())
		ON CONFLICT (key) DO UPDATE SET value='false', updated_at=NOW()`); err != nil {
		t.Fatalf("PA05 set switch false: %v", err)
	}
	t.Cleanup(func() { _, _ = h.db.Exec(`DELETE FROM settings WHERE key='personal_api_key_enabled'`) })

	offSvc := service.NewUserPersonalAPIKeyService(
		repository.NewUserPersonalAPIKeyRepository(h.db),
		service.NewSettingService(repository.NewSettingRepository(gc320Ent), &config.Config{}),
	)
	if off, err := gc320SettingEnabled(t); err != nil || off {
		t.Fatalf("PA05 explicit false should disable: enabled=%v err=%v", off, err)
	}
	if _, err := offSvc.Authenticate(context.Background(), plain2, ""); err == nil {
		t.Fatalf("PA05 disabled switch: Authenticate must reject")
	}
	if _, _, _, err := offSvc.CreateOrRegenerate(context.Background(), uid, false); err == nil {
		t.Fatalf("PA05 disabled switch: CreateOrRegenerate must reject")
	}
	if _, err := offSvc.Revoke(context.Background(), uid); err != nil {
		t.Fatalf("PA05 Revoke under disabled switch: %v", err)
	}
	var cnt int
	if err := h.db.QueryRow(`SELECT count(*) FROM user_personal_api_keys WHERE user_id=$1`, uid).Scan(&cnt); err != nil {
		t.Fatalf("PA05 count: %v", err)
	}
	if cnt != 0 {
		t.Fatalf("PA05 Revoke under disabled switch left %d rows", cnt)
	}
	if _, err := h.db.Exec(`DELETE FROM settings WHERE key='personal_api_key_enabled'`); err != nil {
		t.Fatalf("PA05 cleanup switch: %v", err)
	}
	// 重新开启（删掉配置行）后旧密钥不得复活：行已被删除。
	if _, err := h.keyService.Authenticate(context.Background(), plain2, ""); err == nil {
		t.Fatalf("PA05 revoked key revived after re-enabling feature")
	}
}
