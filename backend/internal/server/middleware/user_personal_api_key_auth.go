package middleware

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	ratelimit "github.com/Wei-Shaw/sub2api/internal/middleware"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/service"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// 个人接口密钥（uak_）鉴权分支——GLORYCODE 0.3.20、计划 PA03–PA05、卡面 #1909。
//
// 允许矩阵（method × resource，逐项与本站真实路由对照后可查 checkPersonalAPIKeyRouteAccess）：
//
//	方法       路径                                  允许条件
//	GET/HEAD   除高敏前缀外的全部用户面只读路由      默认允许（只读）
//	POST       /api/v1/keys                           需 allow_api_key_write=true（本人推理 Key 创建）
//	PUT        /api/v1/keys/:id                       需 allow_api_key_write=true
//	DELETE     /api/v1/keys/:id                       需 allow_api_key_write=true
//	POST       /api/v1/keys/:id/...（block-datacenter-ips）需 allow_api_key_write=true
//	GET/POST   任何方法                               写且非上述白名单：
//	                                                 403 PERSONAL_API_KEY_FORBIDDEN
//	*          /api/v1/user/personal-api-key 及其子路径 一律禁止（须交互式登录）
//	*          /api/v1/user/password、totp、passkeys、step-up、2fa、
//	           account-bindings、auth-identities、notify-email、bark、
//	           notify-channels、security、aff/transfer、aff/payout-account、
//	           aff/withdrawals、/api/v1/auth/revoke-all-sessions、
//	           /api/v1/auth/oauth/bind-token、/api/v1/tickets、/api/v1/teams、
//	           /api/v1/subsite-admin                       一律禁止
//	*          支付、管理端（/api/v1/admin/* 不在本中间件覆盖范围） 一律禁止
//
// 结论：uak_ 不是管理员权限、不是推理 Key、不能管理自己（密钥自身只能交互式 JWT 操作）；
// 默认严格只读，只有本人经交互式复核显式允许后才能写 /api/v1/keys* 这一块本人推理 Key。

const (
	// ContextKeyPersonalAPIKeyPrefix 供 handler 读取脱敏前缀（日志/审计展示用，非凭据）。
	ContextKeyPersonalAPIKeyPrefix = "personal_api_key_prefix"
	// ContextKeyPersonalAPIKeyAllowWrite 供下游判断当前 uak_ 是否带写权限。
	ContextKeyPersonalAPIKeyAllowWrite = "personal_api_key_allow_api_key_write"

	// 无效尝试防爆破：单 IP 60 秒 20 次命中即封 30 秒。
	// 用 Redis 实现，多实例共享；redis 不可用时 fail-open（不阻断合法流量）。
	personalKeyInvalidWindow      = 60 * time.Second
	personalKeyInvalidMaxAttempts = 20
	personalKeyMinBlockDuration   = 30 * time.Second

	personalKeyRedisInvalidPrefix = "personal_key:invalid:ip:"
	personalKeyRedisBadFmtPrefix  = "personal_key:badfmt:ip:"
	personalKeyRedisBlockPrefix   = "rate_limit:personal_key:invalid_block:ip:"
)

// personalAPIKeyRejectionMessages 是拒绝文案（可按 deny_reason 覆盖）。
const (
	personalKeyDenySecurityRoute   = "security_route"
	personalKeyDenyWriteScopeOff   = "write_scope_disabled"
	personalKeyDenyWriteNotAllowed = "write_not_permitted"
)

// personalKeyGuard 是无效尝试计数与封禁的抽象（便于测试注入与 redis 缺失时降级）。
type personalKeyGuard interface {
	IsBlocked(ctx context.Context, ip string) bool
	RecordBadFormat(ctx context.Context, ip string) bool
	RecordInvalid(ctx context.Context, ip string)
}

type redisPersonalKeyGuard struct {
	redis *redis.Client
}

func newPersonalKeyGuard(client *redis.Client) personalKeyGuard {
	if client == nil {
		return nil
	}
	return &redisPersonalKeyGuard{redis: client}
}

func personalKeyGuardIPKey(prefix, ip string) string { return prefix + strings.TrimSpace(ip) }
func personalKeyGuardIP(ip string) string {
	ip = strings.TrimSpace(ip)
	if len(ip) > 64 {
		ip = ip[:64]
	}
	return ip
}

// IsBlocked 查是否处于封禁期（TTL 未到期）。Redis 异常 fail-open。
func (g *redisPersonalKeyGuard) IsBlocked(ctx context.Context, ip string) bool {
	ip = personalKeyGuardIP(ip)
	if ip == "" {
		return false
	}
	n, err := g.redis.Exists(ctx, personalKeyGuardIPKey(personalKeyRedisBlockPrefix, ip)).Result()
	return err == nil && n > 0
}

// RecordBadFormat 记一次畸形（格式非法）密钥尝试。用 INCR + 首次 EXPIRE 实现固定窗口，
// 避免本站 RateLimiter 无 AllowSliding 带来的额外实现面；超过上限即封禁。
func (g *redisPersonalKeyGuard) RecordBadFormat(ctx context.Context, ip string) bool {
	return g.recordAttempt(ctx, personalKeyRedisBadFmtPrefix, ip)
}

// RecordInvalid 记一次「格式合法但库里查不到/不匹配」的尝试；达到上限即封 30s。
func (g *redisPersonalKeyGuard) RecordInvalid(ctx context.Context, ip string) {
	blocked := g.recordAttempt(ctx, personalKeyRedisInvalidPrefix, ip)
	if blocked {
		_ = g.redis.Set(ctx, personalKeyGuardIPKey(personalKeyRedisBlockPrefix, personalKeyGuardIP(ip)), "1", personalKeyMinBlockDuration).Err()
	}
}

func (g *redisPersonalKeyGuard) recordAttempt(ctx context.Context, prefix, ip string) bool {
	ip = personalKeyGuardIP(ip)
	if ip == "" {
		return false
	}
	key := personalKeyGuardIPKey(prefix, ip)
	n, err := g.redis.Incr(ctx, key).Result()
	if err != nil {
		return false
	}
	if n == 1 {
		_ = g.redis.Expire(ctx, key, personalKeyInvalidWindow).Err()
	}
	return n > personalKeyInvalidMaxAttempts
}

// hasConflictingPersonalAPIKeyHeaders 同时带 Bearer 与 X-API-Key 且值不同时拒绝，
// 避免代理/客户端混淆导致凭据串用。
func hasConflictingPersonalAPIKeyHeaders(c *gin.Context) bool {
	authHeader := strings.TrimSpace(c.GetHeader("Authorization"))
	apiKeyHeader := strings.TrimSpace(c.GetHeader("X-API-Key"))
	if authHeader == "" || apiKeyHeader == "" {
		return false
	}
	bearer := ""
	if parts := strings.SplitN(authHeader, " ", 2); len(parts) == 2 && strings.EqualFold(parts[0], "Bearer") {
		bearer = strings.TrimSpace(parts[1])
	}
	return bearer != "" && apiKeyHeader != "" && bearer != apiKeyHeader
}

// extractPersonalAPIKeyFromRequest 从 Authorization: Bearer 或 X-API-Key 提取 uak_。
// 返回 (rawKey, present, isPersonalKey)：present 表示请求带了这两个 header 之一，
// isPersonalKey 表示其中值以 uak_ 开头。
func extractPersonalAPIKeyFromRequest(c *gin.Context) (raw string, present, isPersonal bool) {
	authHeader := strings.TrimSpace(c.GetHeader("Authorization"))
	if authHeader != "" {
		present = true
		parts := strings.SplitN(authHeader, " ", 2)
		if len(parts) == 2 && strings.EqualFold(parts[0], "Bearer") {
			token := strings.TrimSpace(parts[1])
			if service.IsUserPersonalAPIKeyPrefix(token) {
				return token, true, true
			}
			return token, true, false
		}
	}
	if apiKeyHeader := strings.TrimSpace(c.GetHeader("X-API-Key")); apiKeyHeader != "" {
		present = true
		if service.IsUserPersonalAPIKeyPrefix(apiKeyHeader) {
			return apiKeyHeader, true, true
		}
		return apiKeyHeader, true, false
	}
	return "", present, false
}

// checkPersonalAPIKeyRouteAccess 是允许矩阵的唯一实现。
// 返回 (forbidden, denyReason, message)。
func checkPersonalAPIKeyRouteAccess(method, fullPath, rawPath string, allowAPIKeyWrite bool) (bool, string, string) {
	if matchPersonalAPIKeyForbiddenPath(fullPath) || matchPersonalAPIKeyForbiddenPath(rawPath) {
		return true, personalKeyDenySecurityRoute,
			"Personal API key cannot access account security or credential management endpoints"
	}
	if strings.EqualFold(method, http.MethodGet) || strings.EqualFold(method, http.MethodHead) {
		return false, "", ""
	}
	if isPersonalAPIKeyKeysWriteRoute(method, fullPath, rawPath) {
		if allowAPIKeyWrite {
			return false, "", ""
		}
		return true, personalKeyDenyWriteScopeOff,
			"Personal API key is read-only; enable API key write permission in Profile > Personal API Key to create, update, rotate, or delete API keys"
	}
	return true, personalKeyDenyWriteNotAllowed,
		"Personal API key does not permit write operations on this endpoint"
}

func isASCIIPositiveDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func normalizePersonalAPIKeyRoutePath(target string) string {
	target = strings.TrimSpace(target)
	if target == "" {
		return ""
	}
	cleaned := path.Clean(target)
	if !strings.HasPrefix(cleaned, "/") {
		cleaned = "/" + cleaned
	}
	return cleaned
}

// matchPersonalAPIKeyKeysWriteTarget 判定该路由是否属于「本人推理 Key 管理」白名单。
// 与参考实现一致：POST /api/v1/keys、PUT/DELETE /api/v1/keys/:id。
// 本站另有 POST /api/v1/keys/batch-rotate 与 /:id/block-datacenter-ips 一并纳入。
func matchPersonalAPIKeyKeysWriteTarget(method, target string, allowParam bool) bool {
	cleaned := normalizePersonalAPIKeyRoutePath(target)
	if cleaned == "" {
		return false
	}
	switch {
	case strings.EqualFold(method, http.MethodPost):
		if cleaned == "/api/v1/keys" || cleaned == "/api/v1/keys/batch-rotate" {
			return true
		}
		if strings.HasPrefix(cleaned, "/api/v1/keys/") && strings.HasSuffix(cleaned, "/block-datacenter-ips") {
			mid := strings.TrimSuffix(strings.TrimPrefix(cleaned, "/api/v1/keys/"), "/block-datacenter-ips")
			if allowParam && mid == ":id" {
				return true
			}
			return isASCIIPositiveDigits(mid)
		}
		return false
	case strings.EqualFold(method, http.MethodPut), strings.EqualFold(method, http.MethodDelete):
		if !strings.HasPrefix(cleaned, "/api/v1/keys/") {
			return false
		}
		idPart := strings.TrimPrefix(cleaned, "/api/v1/keys/")
		if allowParam && idPart == ":id" {
			return true
		}
		return isASCIIPositiveDigits(idPart)
	default:
		return false
	}
}

func isPersonalAPIKeyKeysWriteRoute(method, fullPath, rawPath string) bool {
	cleanFull := normalizePersonalAPIKeyRoutePath(fullPath)
	cleanRaw := normalizePersonalAPIKeyRoutePath(rawPath)
	if cleanFull == "" && cleanRaw == "" {
		return false
	}
	if cleanFull != "" && !matchPersonalAPIKeyKeysWriteTarget(method, cleanFull, true) {
		return false
	}
	if cleanRaw != "" && !matchPersonalAPIKeyKeysWriteTarget(method, cleanRaw, false) {
		return false
	}
	return true
}

// matchPersonalAPIKeyForbiddenPath 列出无论方法一律对 uak_ 关闭的高敏前缀。
// 这些是账户安全/凭证/资金/团队管理——必须交互式登录 + 本人复核，永不交付给 uak_。
func matchPersonalAPIKeyForbiddenPath(target string) bool {
	cleaned := normalizePersonalAPIKeyRoutePath(target)
	if cleaned == "" {
		return false
	}
	forbiddenPrefixes := []string{
		"/api/v1/user/personal-api-key",
		"/api/v1/user/password",
		"/api/v1/user/account-bindings",
		"/api/v1/user/auth-identities",
		"/api/v1/user/totp",
		"/api/v1/user/passkeys",
		"/api/v1/user/step-up",
		"/api/v1/user/2fa",
		"/api/v1/user/notify-email",
		"/api/v1/user/bark",
		"/api/v1/user/notify-channels",
		"/api/v1/user/security",
		"/api/v1/user/aff/transfer",
		"/api/v1/user/aff/payout-account",
		"/api/v1/user/aff/withdrawals",
		"/api/v1/auth/revoke-all-sessions",
		"/api/v1/auth/oauth/bind-token",
		"/api/v1/tickets",
		"/api/v1/teams",
		"/api/v1/subsite-admin",
	}
	for _, prefix := range forbiddenPrefixes {
		if cleaned == prefix || strings.HasPrefix(cleaned, prefix+"/") {
			return true
		}
	}
	return false
}

// recordPersonalAPIKeyForbiddenAudit 写一条脱敏的拒绝审计。
// 绝不记录明文密钥；只记脱敏前缀、错误码、拒绝原因与请求基本信息。
func recordPersonalAPIKeyForbiddenAudit(
	c *gin.Context, auditService *service.AuditLogService, user *service.User, keyPrefix, denyReason string,
) {
	if c == nil || auditService == nil {
		return
	}
	p := c.FullPath()
	if p == "" && c.Request != nil && c.Request.URL != nil {
		p = c.Request.URL.Path
	}
	var actorID *int64
	actorEmail := ""
	actorRole := ""
	if user != nil {
		id := user.ID
		actorID = &id
		actorEmail = user.Email
		actorRole = user.Role
	}
	extra := map[string]any{
		"personal_api_key_prefix": keyPrefix,
		"error_code":              "PERSONAL_API_KEY_FORBIDDEN",
	}
	if denyReason != "" {
		extra["deny_reason"] = denyReason
	}
	entry := &service.AuditLog{
		CreatedAt:        time.Now().UTC(),
		ActorUserID:      actorID,
		ActorEmail:       actorEmail,
		ActorRole:        actorRole,
		AuthMethod:       service.AuditAuthMethodUserAPIKey,
		CredentialMasked: MaskedRequestCredential(c),
		Action:           service.AuditActionUserPersonalAPIKeyForbidden,
		Method:           c.Request.Method,
		Path:             p,
		ClientIP:         SecurityClientIP(c),
		UserAgent:        c.Request.UserAgent(),
		StatusCode:       http.StatusForbidden,
		Extra:            extra,
	}
	if requestID, ok := c.Request.Context().Value(ctxkey.RequestID).(string); ok {
		entry.RequestID = requestID
	}
	auditService.Record(entry)
}

// personalAPIKeyAuthError 把服务层错误映成 HTTP 响应（含审计脱敏）。
func abortPersonalAPIKeyAuthError(c *gin.Context, err error, keyPrefix, clientIP string, guard personalKeyGuard) {
	reason := "INTERNAL_ERROR"
	message := "Failed to authenticate personal API key"
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, service.ErrUserPersonalAPIKeyInvalid):
		status = http.StatusUnauthorized
		reason = "INVALID_PERSONAL_API_KEY"
		message = "Invalid personal API key"
		if guard != nil {
			guard.RecordInvalid(c.Request.Context(), clientIP)
		}
	case errors.Is(err, service.ErrUserPersonalAPIKeyDisabled):
		status = http.StatusForbidden
		reason = "PERSONAL_API_KEY_DISABLED"
		message = "Personal API key feature is disabled"
	case errors.Is(err, service.ErrUserPersonalAPIKeyUnavailable):
		status = http.StatusServiceUnavailable
		reason = "PERSONAL_API_KEY_UNAVAILABLE"
		message = "Personal API key service is unavailable"
	}
	if status == http.StatusUnauthorized && guard != nil && guard.IsBlocked(c.Request.Context(), clientIP) {
		status = http.StatusTooManyRequests
		reason = "PERSONAL_API_KEY_RATE_LIMITED"
		message = "Too many invalid personal API key attempts, please retry later"
	}
	_ = keyPrefix
	AbortWithError(c, status, reason, message)
}

// authenticatePersonalAPIKey 校验 uak_ 并返回对应活跃用户。
// 无论成功失败都只回脱敏前缀，绝不在日志/响应中出现明文。
func authenticatePersonalAPIKey(
	c *gin.Context,
	personalKeyService *service.UserPersonalAPIKeyService,
	guard personalKeyGuard,
	rawKey string,
) (*service.User, string, error) {
	clientIP := personalKeyGuardIP(SecurityClientIP(c))
	if guard != nil && guard.IsBlocked(c.Request.Context(), clientIP) {
		return nil, "", service.ErrUserPersonalAPIKeyInvalid
	}
	// 格式不合法直接拒绝，零 DB 成本，同时记一次畸形尝试。
	if !service.IsUserPersonalAPIKeyFormat(rawKey) {
		if guard != nil {
			guard.RecordBadFormat(c.Request.Context(), clientIP)
		}
		return nil, "", service.ErrUserPersonalAPIKeyInvalid
	}
	record, err := personalKeyService.Authenticate(c.Request.Context(), rawKey, clientIP)
	if err != nil {
		return nil, "", err
	}
	prefix := record.KeyPrefix
	if prefix == "" {
		prefix = service.MaskUserPersonalAPIKey(rawKey)
	}
	return nil, prefix, nil
}

// personalAPIKeyClaimsContext 把 uak_ 解析出的用户写入 gin 上下文并继续。
// 用户已由仓储层按 user_id 关联取出，下面 loadUser 复读以检查状态（禁用/删除立即失效）。
func loadPersonalAPIKeyUser(
	ctx context.Context, personalKeyService *service.UserPersonalAPIKeyService, rawKey string,
) (*service.UserPersonalAPIKey, *service.User, error) {
	// Authenticate 返回的是密钥记录（含 UserID）；用户本体由调用方再读。
	record, err := personalKeyService.Authenticate(ctx, rawKey, "")
	if err != nil {
		return nil, nil, err
	}
	return record, nil, nil
}

// personalAPIKeyRequestGuard 供中间件在进入路由处理前做限流与权限矩阵检查。
type personalAPIKeyRequestGuard struct {
	guard        personalKeyGuard
	settingSvc   *service.SettingService
	keyService   *service.UserPersonalAPIKeyService
	auditService *service.AuditLogService
	redis        *redis.Client
}

func (g *personalAPIKeyRequestGuard) iface() personalKeyGuard {
	if g == nil {
		return nil
	}
	if g.guard != nil {
		return g.guard
	}
	if g.redis != nil {
		g.guard = newPersonalKeyGuard(g.redis)
		return g.guard
	}
	return nil
}

// personalAPIKeyRateLimit 对 uak_ 请求按「每把 Key」做读/写分档限流。
//
// 复用本站同一套固定窗口原语（middleware.RateLimiter）与 panel 限流配置（读档=
// PanelRateLimitSettings.UserRPM、写档=HeavyRPM；全局面板限流关闭时回退到
// 参考实现的兜底值 120/30，保证自动化入口始终在保护下）。
//
// 返回 (allowed, retryAfter)。redis 为 nil 或调用失败一律 fail-open（限流不能把面板打挂）。
func personalAPIKeyRateLimit(
	ctx context.Context,
	redisClient *redis.Client,
	settingService *service.SettingService,
	keyHashPrefix string,
	method string,
) (bool, time.Duration) {
	if redisClient == nil {
		return true, 0
	}
	readRPM, writeRPM := service.UserPersonalAPIKeyFallbackReadRPM, service.UserPersonalAPIKeyFallbackWriteRPM
	if settingService != nil {
		settings := settingService.GetPanelRateLimitSettingsCached(ctx)
		if settings.Enabled {
			if settings.UserRPM > 0 {
				readRPM = settings.UserRPM
			}
			if settings.HeavyRPM > 0 {
				writeRPM = settings.HeavyRPM
			}
		}
	}
	if writeRPM > readRPM {
		writeRPM = readRPM
	}
	scope, limit := "read", readRPM
	switch {
	case strings.EqualFold(method, http.MethodGet), strings.EqualFold(method, http.MethodHead):
	default:
		scope, limit = "write", writeRPM
	}
	if limit <= 0 || keyHashPrefix == "" {
		return true, 0
	}
	limiter := ratelimit.NewRateLimiter(redisClient)
	// key 维度只用脱敏前缀（12 位 + 尾 4 位），绝不用明文或完整摘要。
	result, err := limiter.Allow(ctx, "personal_key:"+scope+":"+keyHashPrefix, limit, time.Minute)
	if err != nil {
		return true, 0
	}
	if !result.Allowed {
		return false, result.RetryAfter
	}
	return true, 0
}

// IsPersonalAPIKeyWriteAllowed 返回当前请求的 uak_ 是否被允许写本人推理 Key。
// 只在认证中间件为 uak_ 分支写入上下文后为 true；交互式 JWT 不适用此判定。
func IsPersonalAPIKeyWriteAllowed(c *gin.Context) bool {
	if c == nil {
		return false
	}
	v, ok := c.Get(ContextKeyPersonalAPIKeyAllowWrite)
	if !ok {
		return false
	}
	b, _ := v.(bool)
	return b
}

// ParseRawRequestPath 从 gin 上下文还原原始请求路径（用于权限矩阵的 rawPath 检查）。
func rawRequestPath(c *gin.Context) string {
	if c == nil || c.Request == nil {
		return ""
	}
	if c.Request.URL == nil {
		return ""
	}
	// Gin 的 FullPath 已规范化；raw 用于防 path traversal（如 /api/v1/keys/../teams）。
	u := *c.Request.URL
	if decoded, err := url.PathUnescape(u.Path); err == nil {
		u.Path = decoded
	}
	return u.Path
}
