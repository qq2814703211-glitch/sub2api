package handler

import (
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"

	"github.com/gin-gonic/gin"
)

// 用户个人接口密钥（uak_）管理接口——GLORYCODE 0.3.20、计划 PA02、卡面 #1909。
//
// 路由（GET/POST/PUT/DELETE /api/v1/user/personal-api-key，参考
// gc320-ref-kiss backend/internal/server/routes/user.go:115-118，PUT 不可漏）：
//
//	GET    查看状态（永不含明文，只含脱敏前缀与元信息）
//	POST   创建或重置（轮换）；明文**只在本次响应出现一次**
//	PUT    切换 allow_api_key_write（提权需二次校验，降权免校验）
//	DELETE 撤销（立即删行，多实例即时失效）
//
// 安全边界：
//   - 这四条路由只接受**交互式登录**。uak_ 请求在认证中间件层就已被
//     matchPersonalAPIKeyForbiddenPath 拦成 403 PERSONAL_API_KEY_FORBIDDEN，
//     所以密钥不能用自己管理自己（也无法自我提权）。
//   - POST/PUT 提权需要提交交互式身份凭据（TOTP 验证码，或开启邮箱验证时的邮箱验证码，
//     否则登录密码）——复用本站 TotpService.verifyIdentity 的既有判定，不新造校验通道。
//   - 审计只记脱敏前缀、是否重置、写权限前后值；清文与请求体不入库。

const createPersonalAPIKeyBodyMaxBytes = 8 << 10

// createPersonalAPIKeyRequest 是 POST 的请求体。
// verification 为本人的交互式身份凭据（复检），不是密钥本身。
type createPersonalAPIKeyRequest struct {
	AllowAPIKeyWrite bool                        `json:"allow_api_key_write"`
	Verification     *personalAPIKeyVerification `json:"verification"`
}

// updatePersonalAPIKeyPermissionsRequest 是 PUT 的请求体。
// AllowAPIKeyWrite 用指针区分「未提供」与「显式 false」。
type updatePersonalAPIKeyPermissionsRequest struct {
	AllowAPIKeyWrite *bool                       `json:"allow_api_key_write"`
	Verification     *personalAPIKeyVerification `json:"verification"`
}

// personalAPIKeyVerification 是一次身份复检的凭据。
// 与本站既有 verifyIdentity 口径一致：邮箱验证开启时用邮箱验证码，否则用登录密码。
// totp_code 供已启用 TOTP 的账号做 step-up。
type personalAPIKeyVerification struct {
	TotpCode  string `json:"totp_code"`
	EmailCode string `json:"email_code"`
	Password  string `json:"password"`
}

type createPersonalAPIKeyResponse struct {
	Key         string                            `json:"key"`
	Regenerated bool                              `json:"regenerated"`
	Status      *service.UserPersonalAPIKeyStatus `json:"status"`
}

// PersonalAPIKeyHandler 管理本人个人接口密钥。
type PersonalAPIKeyHandler struct {
	keyService     *service.UserPersonalAPIKeyService
	totpService    *service.TotpService
	userService    *service.UserService
	settingService *service.SettingService
}

// NewPersonalAPIKeyHandler 构造个人接口密钥 handler。
// 依赖保持最小：签发/状态/权限/撤销走 keyService，身份复检复用 totpService 的既有判定。
func NewPersonalAPIKeyHandler(
	keyService *service.UserPersonalAPIKeyService,
	totpService *service.TotpService,
	userService *service.UserService,
	settingService *service.SettingService,
) *PersonalAPIKeyHandler {
	return &PersonalAPIKeyHandler{
		keyService:     keyService,
		totpService:    totpService,
		userService:    userService,
		settingService: settingService,
	}
}

func (h *PersonalAPIKeyHandler) requireKeyService(c *gin.Context) *service.UserPersonalAPIKeyService {
	if h == nil || h.keyService == nil {
		response.ErrorFrom(c, service.ErrUserPersonalAPIKeyUnavailable)
		return nil
	}
	return h.keyService
}

// GetPersonalAPIKey 返回本人密钥状态（脱敏前缀与元信息，永不返回明文）。
// GET /api/v1/user/personal-api-key
func (h *PersonalAPIKeyHandler) GetPersonalAPIKey(c *gin.Context) {
	subject, ok := middleware2.GetAuthSubjectFromContext(c)
	if !ok {
		response.Unauthorized(c, "User not authenticated")
		return
	}
	svc := h.requireKeyService(c)
	if svc == nil {
		return
	}
	status, err := svc.GetStatus(c.Request.Context(), subject.UserID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	response.Success(c, status)
}

// CreateOrRegeneratePersonalAPIKey 生成或重置本人个人接口密钥。
// POST /api/v1/user/personal-api-key
//
// 明文只在本次响应出现一次；库内只落 SHA-256 摘要与脱敏前缀。
func (h *PersonalAPIKeyHandler) CreateOrRegeneratePersonalAPIKey(c *gin.Context) {
	subject, ok := middleware2.GetAuthSubjectFromContext(c)
	if !ok {
		response.Unauthorized(c, "User not authenticated")
		return
	}
	svc := h.requireKeyService(c)
	if svc == nil {
		return
	}
	if err := svc.EnsureEnabled(c.Request.Context()); err != nil {
		response.ErrorFrom(c, err)
		return
	}

	var req createPersonalAPIKeyRequest
	if c.Request != nil && c.Request.Body != nil && c.Request.Body != http.NoBody {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, createPersonalAPIKeyBodyMaxBytes)
		if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
			response.BadRequest(c, "Invalid request")
			return
		}
	}

	// 本人复核：账号存在可校验因子时必须先证明身份。
	if !h.verifyOwnerIdentity(c, subject.UserID, req.Verification) {
		return
	}

	plaintext, status, regenerated, err := svc.CreateOrRegenerate(c.Request.Context(), subject.UserID, req.AllowAPIKeyWrite)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	if regenerated {
		middleware2.SetAuditAction(c, service.AuditActionUserPersonalAPIKeyRegenerate)
	} else {
		middleware2.SetAuditAction(c, service.AuditActionUserPersonalAPIKeyCreate)
	}
	prefix := ""
	allowWrite := req.AllowAPIKeyWrite
	if status != nil {
		prefix = status.KeyPrefix
		allowWrite = status.AllowAPIKeyWrite
	}
	middleware2.SetAuditExtra(c, map[string]any{
		"personal_api_key_prefix":              prefix,
		"personal_api_key_regenerated":         regenerated,
		"personal_api_key_allow_api_key_write": allowWrite,
	})

	c.Header("Cache-Control", "no-store")
	response.Success(c, createPersonalAPIKeyResponse{
		Key:         plaintext,
		Regenerated: regenerated,
		Status:      status,
	})
}

// UpdatePersonalAPIKeyPermissions 在不轮换密钥的前提下切换权限范围。
// PUT /api/v1/user/personal-api-key
//
// 提权（false→true）必须先通过本人复核；降权（true→false）立即生效、不需复检。
// 目标状态与当前一致时不写库，避免并发提权竞态。
func (h *PersonalAPIKeyHandler) UpdatePersonalAPIKeyPermissions(c *gin.Context) {
	subject, ok := middleware2.GetAuthSubjectFromContext(c)
	if !ok {
		response.Unauthorized(c, "User not authenticated")
		return
	}
	svc := h.requireKeyService(c)
	if svc == nil {
		return
	}
	if err := svc.EnsureEnabled(c.Request.Context()); err != nil {
		response.ErrorFrom(c, err)
		return
	}

	var req updatePersonalAPIKeyPermissionsRequest
	if c.Request == nil || c.Request.Body == nil || c.Request.Body == http.NoBody {
		response.BadRequest(c, "Invalid request")
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, createPersonalAPIKeyBodyMaxBytes)
	if err := c.ShouldBindJSON(&req); err != nil || req.AllowAPIKeyWrite == nil {
		response.BadRequest(c, "Invalid request")
		return
	}

	current, err := svc.GetStatus(c.Request.Context(), subject.UserID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	if current == nil || !current.Exists {
		response.ErrorFrom(c, service.ErrUserPersonalAPIKeyNotFound)
		return
	}

	desired := *req.AllowAPIKeyWrite
	if desired == current.AllowAPIKeyWrite {
		// 幂等：目标与现状一致，不写库也不消耗复核额度。
		c.Header("Cache-Control", "no-store")
		response.Success(c, current)
		return
	}

	// 只有提权需要复检；降权立即生效，避免用户被锁在危险权限里。
	if desired && !h.verifyOwnerIdentity(c, subject.UserID, req.Verification) {
		return
	}

	updated, err := svc.UpdatePermissions(c.Request.Context(), subject.UserID, desired)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	middleware2.SetAuditAction(c, service.AuditActionUserPersonalAPIKeyUpdate)
	prefix := ""
	if updated != nil {
		prefix = updated.KeyPrefix
	}
	middleware2.SetAuditExtra(c, map[string]any{
		"personal_api_key_prefix":              prefix,
		"personal_api_key_allow_api_key_write": desired,
		"previous_allow_api_key_write":         current.AllowAPIKeyWrite,
	})

	c.Header("Cache-Control", "no-store")
	response.Success(c, updated)
}

// DeletePersonalAPIKey 撤销本人个人接口密钥。
// DELETE /api/v1/user/personal-api-key
func (h *PersonalAPIKeyHandler) DeletePersonalAPIKey(c *gin.Context) {
	subject, ok := middleware2.GetAuthSubjectFromContext(c)
	if !ok {
		response.Unauthorized(c, "User not authenticated")
		return
	}
	svc := h.requireKeyService(c)
	if svc == nil {
		return
	}
	deleted, err := svc.Delete(c.Request.Context(), subject.UserID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	middleware2.SetAuditAction(c, service.AuditActionUserPersonalAPIKeyDelete)
	response.Success(c, gin.H{
		"deleted": deleted,
		"message": "Personal API key deleted successfully",
	})
}

// verifyOwnerIdentity 对本人做一次交互式身份复核。
//
// 判定顺序与本站既有 verifyIdentity 一致（TotpService.usesEmailVerification）：
//   - 已启用 TOTP：校验 TOTP 验证码（6 位）；
//   - 开启邮箱验证：校验邮箱验证码；
//   - 否则：校验登录密码。
//
// 账号完全没有可校验因子（无 TOTP、无密码、无邮箱验证）时不阻断（参考实现
// VerifyStrict 的 factors.Available() 语义）；正常账号一律存在密码或 TOTP。
func (h *PersonalAPIKeyHandler) verifyOwnerIdentity(
	c *gin.Context, userID int64, verification *personalAPIKeyVerification,
) bool {
	if h.totpService == nil || h.userService == nil || verification == nil {
		// 未提交复核凭据：交给服务层守卫按「无因子」处理；有因子时下面会拒绝。
		if h.needsOwnerVerification(c, userID) {
			response.Forbidden(c, "Identity verification is required to manage personal API key write permission")
			return false
		}
		return true
	}
	if !h.needsOwnerVerification(c, userID) {
		return true
	}
	if code := strings.TrimSpace(verification.TotpCode); code != "" {
		if err := h.totpService.VerifyCode(c.Request.Context(), userID, code); err != nil {
			response.ErrorFrom(c, err)
			return false
		}
		return true
	}
	if emailCode := strings.TrimSpace(verification.EmailCode); emailCode != "" {
		err := h.totpService.VerifyOwnerEmailCode(c.Request.Context(), userID, emailCode)
		if err != nil {
			response.ErrorFrom(c, err)
			return false
		}
		return true
	}
	if password := verification.Password; password != "" {
		err := h.totpService.VerifyOwnerPassword(c.Request.Context(), userID, password)
		if err != nil {
			response.ErrorFrom(c, err)
			return false
		}
		return true
	}
	response.Forbidden(c, "Identity verification is required to manage personal API key write permission")
	return false
}

// needsOwnerVerification 判断该账号是否存在可校验因子（有则必须复核）。
func (h *PersonalAPIKeyHandler) needsOwnerVerification(c *gin.Context, userID int64) bool {
	return h.totpService.HasOwnerVerificationFactor(c.Request.Context(), userID)
}

// user_api_key_write_allowed 判定 uak_ 是否可写本人推理 Key（供 /keys* 路由使用）。
func userPersonalAPIKeyWriteAllowed(c *gin.Context) bool {
	return middleware2.IsPersonalAPIKeyWriteAllowed(c)
}

var _ = userPersonalAPIKeyWriteAllowed
