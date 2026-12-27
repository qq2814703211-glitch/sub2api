package middleware

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// NewJWTAuthMiddleware 创建 JWT 认证中间件（兼容旧签名：不启用 uak_ 分支）。
// uak_（用户个人接口密钥）鉴权由 ProvideJWTAuthMiddleware 装配启用。
func NewJWTAuthMiddleware(
	authService *service.AuthService,
	userService *service.UserService,
	settingService *service.SettingService,
	auditService *service.AuditLogService,
) JWTAuthMiddleware {
	return JWTAuthMiddleware(jwtAuthWithPersonalKey(authService, userService, userService, settingService, auditService, nil, nil))
}

// ProvideJWTAuthMiddleware 创建带 uak_ 分支的 JWT 认证中间件（wire 生产装配入口）。
// personalKeyService 为 nil 时行为与 NewJWTAuthMiddleware 完全一致（uak_ 拒绝）。
func ProvideJWTAuthMiddleware(
	authService *service.AuthService,
	userService *service.UserService,
	settingService *service.SettingService,
	auditService *service.AuditLogService,
	personalKeyService *service.UserPersonalAPIKeyService,
	redisClient *redis.Client,
) JWTAuthMiddleware {
	return JWTAuthMiddleware(jwtAuthWithPersonalKey(authService, userService, userService, settingService, auditService, personalKeyService, redisClient))
}

type jwtUserReader interface {
	GetByID(ctx context.Context, id int64) (*service.User, error)
}

type userActivityToucher interface {
	TouchLastActiveForUser(ctx context.Context, user *service.User)
}

// jwtAuthWithPersonalKey JWT + 个人接口密钥（uak_）双分支认证。
//
// 分流规则：请求头带 uak_ 前缀凭证时走个人密钥分支；其余（含普通 JWT）走原有 JWT 流程。
// uak_ 分支完成：格式校验 → 防爆破封禁检查 → 哈希查库比对 → 用户状态检查 →
// 方法×资源权限矩阵 → 写入上下文（用户、写权限标志、脱敏前缀）。
func jwtAuthWithPersonalKey(
	authService *service.AuthService,
	userService jwtUserReader,
	activityToucher userActivityToucher,
	settingService *service.SettingService,
	auditService *service.AuditLogService,
	personalKeyService *service.UserPersonalAPIKeyService,
	redisClient *redis.Client,
) gin.HandlerFunc {
	jwtOnly := jwtAuth(authService, userService, activityToucher, settingService, auditService)
	if personalKeyService == nil {
		return jwtOnly
	}
	guard := newPersonalKeyGuard(redisClient)

	return func(c *gin.Context) {
		rawKey, present, isPersonal := extractPersonalAPIKeyFromRequest(c)
		if !present || !isPersonal {
			// 普通 JWT / 其他凭证走原有流程（拒绝逻辑不变）。
			jwtOnly(c)
			return
		}

		// Bearer 与 X-API-Key 同时存在且不同：凭据冲突，拒绝。
		if hasConflictingPersonalAPIKeyHeaders(c) {
			AbortWithError(c, 401, "INVALID_AUTH_HEADER", "Conflicting Authorization and X-API-Key headers")
			return
		}

		clientIP := personalKeyGuardIP(SecurityClientIP(c))

		// 封禁检查（多实例共享 Redis；异常 fail-open 由 IsBlocked 内部处理）。
		if guard != nil && guard.IsBlocked(c.Request.Context(), clientIP) {
			AbortWithError(c, http.StatusTooManyRequests, "PERSONAL_API_KEY_RATE_LIMITED",
				"Too many invalid personal API key attempts, please retry later")
			return
		}

		// 格式不合法：零 DB 成本拒绝 + 记畸形尝试。
		if !service.IsUserPersonalAPIKeyFormat(rawKey) {
			if guard != nil {
				guard.RecordBadFormat(c.Request.Context(), clientIP)
			}
			AbortWithError(c, 401, "INVALID_PERSONAL_API_KEY", "Invalid personal API key")
			return
		}

		record, err := personalKeyService.Authenticate(c.Request.Context(), rawKey, clientIP)
		if err != nil {
			switch {
			case errors.Is(err, service.ErrUserPersonalAPIKeyInvalid):
				if guard != nil {
					guard.RecordInvalid(c.Request.Context(), clientIP)
				}
				AbortWithError(c, 401, "INVALID_PERSONAL_API_KEY", "Invalid personal API key")
			case errors.Is(err, service.ErrUserPersonalAPIKeyDisabled):
				AbortWithError(c, http.StatusForbidden, "PERSONAL_API_KEY_DISABLED", "Personal API key feature is disabled")
			case errors.Is(err, service.ErrUserPersonalAPIKeyUnavailable):
				AbortWithError(c, http.StatusServiceUnavailable, "PERSONAL_API_KEY_UNAVAILABLE", "Personal API key service is unavailable")
			default:
				AbortWithError(c, 500, "INTERNAL_ERROR", "Failed to authenticate personal API key")
			}
			return
		}

		// 加载用户本体并做与 JWT 分支一致的状态检查（禁用/系统账号立即失效）。
		user, err := userService.GetByID(c.Request.Context(), record.UserID)
		if err != nil {
			if errors.Is(err, service.ErrUserNotFound) {
				AbortWithError(c, 401, "USER_NOT_FOUND", "User not found")
			} else {
				AbortWithError(c, 500, "INTERNAL_ERROR", "Failed to load user")
			}
			return
		}
		if !user.IsActive() || user.IsChannelMonitorV3SystemAccount() {
			AbortWithError(c, 401, "USER_INACTIVE", "User account is not active")
			return
		}

		// 方法×资源权限矩阵（PA04/#1909）。
		fullPath := c.FullPath()
		rawPath := rawRequestPath(c)
		forbidden, denyReason, message := checkPersonalAPIKeyRouteAccess(c.Request.Method, fullPath, rawPath, record.AllowAPIKeyWrite)
		if forbidden {
			recordPersonalAPIKeyForbiddenAudit(c, auditService, user, record.KeyPrefix, denyReason)
			AbortWithError(c, http.StatusForbidden, "PERSONAL_API_KEY_FORBIDDEN", message)
			return
		}

		// 写入上下文：用户身份（与 JWT 分支同键，handler 无需区分）、
		// 鉴权方式（审计/step-up 用）、写权限标志、脱敏前缀。
		// 先做每 Key 分档限流（复用本站固定窗口原语 + panel 限流配置）。
		if allowed, retryAfter := personalAPIKeyRateLimit(c.Request.Context(), redisClient, settingService, record.KeyPrefix, c.Request.Method); !allowed {
			if retryAfter <= 0 {
				retryAfter = time.Minute
			}
			c.Header("Retry-After", strconv.FormatInt(int64(retryAfter/time.Second)+1, 10))
			AbortWithError(c, http.StatusTooManyRequests, "RATE_LIMITED", "Too many requests, please slow down and try again later")
			return
		}

		c.Set("auth_method", service.AuditAuthMethodUserAPIKey)
		c.Set(string(ContextKeyUser), AuthSubject{UserID: user.ID})
		c.Set(string(ContextKeyUserRole), user.Role)
		c.Set(ContextKeyAuthEmail, user.Email)
		c.Set(ContextKeyPersonalAPIKeyPrefix, record.KeyPrefix)
		c.Set(ContextKeyPersonalAPIKeyAllowWrite, record.AllowAPIKeyWrite)
		if activityToucher != nil {
			activityToucher.TouchLastActiveForUser(c.Request.Context(), user)
		}

		c.Next()
	}
}

// jwtAuth JWT认证中间件实现（原有流程，未动）。
func jwtAuth(
	authService *service.AuthService,
	userService jwtUserReader,
	activityToucher userActivityToucher,
	settingService *service.SettingService,
	auditService *service.AuditLogService,
) gin.HandlerFunc {
	return func(c *gin.Context) {
		// 从Authorization header中提取token
		authHeader := c.GetHeader("Authorization")
		if authHeader == "" {
			AbortWithError(c, 401, "UNAUTHORIZED", "Authorization header is required")
			return
		}

		// 验证Bearer scheme
		parts := strings.SplitN(authHeader, " ", 2)
		if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
			AbortWithError(c, 401, "INVALID_AUTH_HEADER", "Authorization header format must be 'Bearer {token}'")
			return
		}

		tokenString := strings.TrimSpace(parts[1])
		if tokenString == "" {
			AbortWithError(c, 401, "EMPTY_TOKEN", "Token cannot be empty")
			return
		}

		// 验证token
		claims, err := authService.ValidateToken(tokenString)
		if err != nil {
			if errors.Is(err, service.ErrTokenExpired) {
				AbortWithError(c, 401, "TOKEN_EXPIRED", "Token has expired")
				return
			}
			AbortWithError(c, 401, "INVALID_TOKEN", "Invalid token")
			return
		}

		// 从数据库获取最新的用户信息
		user, err := userService.GetByID(c.Request.Context(), claims.UserID)
		if err != nil {
			if errors.Is(err, service.ErrUserNotFound) {
				AbortWithError(c, 401, "USER_NOT_FOUND", "User not found")
			} else {
				AbortWithError(c, 500, "INTERNAL_ERROR", "Failed to load user")
			}
			return
		}

		// 检查用户状态
		if !user.IsActive() || user.IsChannelMonitorV3SystemAccount() {
			AbortWithError(c, 401, "USER_INACTIVE", "User account is not active")
			return
		}

		// Security: Validate TokenVersion to ensure token hasn't been invalidated
		// This check ensures tokens issued before a password change are rejected
		if claims.TokenVersion != user.TokenVersion {
			AbortWithError(c, 401, "TOKEN_REVOKED", "Token has been revoked (password changed)")
			return
		}

		// 会话绑定校验：IP/UA 任一变化即撤销会话（功能可在系统设置中关闭）
		if !enforceSessionBinding(c, authService, settingService, auditService, claims) {
			return
		}

		c.Set("auth_method", service.AuditAuthMethodJWT)

		c.Set(string(ContextKeyUser), AuthSubject{
			UserID:      user.ID,
			Concurrency: user.Concurrency,
		})
		c.Set(string(ContextKeyUserRole), user.Role)
		c.Set(ContextKeyAuthEmail, user.Email)
		c.Set(ContextKeySessionID, claims.SessionID)
		if activityToucher != nil {
			activityToucher.TouchLastActiveForUser(c.Request.Context(), user)
		}

		c.Next()
	}
}
