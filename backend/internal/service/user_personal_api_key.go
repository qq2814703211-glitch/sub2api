package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

// 用户个人接口密钥（Personal API Key / uak_）——GLORYCODE 0.3.20、计划 PA01–PA05。
//
// 定位（不可越界，见计划 L643 段与 #1909 原文）：
//   - 这是给**本人程序**访问本站「用户面」的长期凭证；
//   - **不是**网关推理 Key（sk-）：不可用于 /v1/* 推理；
//   - **不是**管理员权限：永不授予 admin 路由；
//   - **不能**代替交互式登录去管理密钥自身、改密码、绑账号、开关 2FA、提现、团队与分站；
//   - 默认严格只读；仅当本人经交互式复核显式开启后，才可对本人的推理 API Key
//     （/api/v1/keys*）做受限写操作。
const (
	// UserPersonalAPIKeyPrefix 是个人接口密钥的固定前缀（User Access Key）。
	// 与推理密钥（sk-）彻底分离，避免跨通道误配。
	UserPersonalAPIKeyPrefix = "uak_"
	// userPersonalAPIKeyRandomBytes 为 256-bit CSPRNG 随机熵。
	userPersonalAPIKeyRandomBytes = 32
	// UserPersonalAPIKeyLength 是合法密钥的固定长度（"uak_" + 64 hex = 68）。
	UserPersonalAPIKeyLength = len(UserPersonalAPIKeyPrefix) + userPersonalAPIKeyRandomBytes*2

	// UserPersonalAPIKeyFallbackReadRPM / WriteRPM：全局面板限流关闭时的强制兜底。
	// 个人接口密钥是自动化入口，必须始终处于限流保护下。
	UserPersonalAPIKeyFallbackReadRPM  = 120
	UserPersonalAPIKeyFallbackWriteRPM = 30

	// UserPersonalAPIKeyInvalidIPMaxAttempts 是单客户端 IP 在滚动窗口内允许的无效尝试次数。
	UserPersonalAPIKeyInvalidIPMaxAttempts = 20
	// UserPersonalAPIKeyInvalidIPWindow 是无效尝试的滚动窗口。
	UserPersonalAPIKeyInvalidIPWindow = 60 * time.Second

	userPersonalAPIKeyTouchInterval = time.Minute
	userPersonalAPIKeyMaxIPLen      = 64
)

var (
	// ErrUserPersonalAPIKeyNotFound 表示该用户尚未生成个人接口密钥。
	ErrUserPersonalAPIKeyNotFound = infraerrors.NotFound("PERSONAL_API_KEY_NOT_FOUND", "Personal API key not found")
	// ErrUserPersonalAPIKeyInvalid 表示密钥无效或已吊销（统一 401，不区分不存在与错误，
	// 避免成为存在性探测通道）。
	ErrUserPersonalAPIKeyInvalid = infraerrors.Unauthorized("INVALID_PERSONAL_API_KEY", "Invalid personal API key")
	// ErrUserPersonalAPIKeyUnavailable 表示存储未装配或暂时不可用。
	ErrUserPersonalAPIKeyUnavailable = infraerrors.ServiceUnavailable("PERSONAL_API_KEY_UNAVAILABLE", "Personal API key service is unavailable")
	// ErrUserPersonalAPIKeyForbidden 表示该密钥试图访问仅限交互式会话的账户安全/凭证管理接口。
	ErrUserPersonalAPIKeyForbidden = infraerrors.Forbidden("PERSONAL_API_KEY_FORBIDDEN", "Personal API key cannot access account security or credential management endpoints")
	// ErrUserPersonalAPIKeyWriteDisabled 表示写权限未开启（默认只读）。
	ErrUserPersonalAPIKeyWriteDisabled = infraerrors.Forbidden("PERSONAL_API_KEY_READ_ONLY", "Personal API key is read-only; enable API key write permission with an interactive session first")
	// ErrUserPersonalAPIKeyDisabled 表示管理员已关闭个人接口密钥功能。
	ErrUserPersonalAPIKeyDisabled = infraerrors.Forbidden("PERSONAL_API_KEY_DISABLED", "Personal API key feature is disabled")
)

// UserPersonalAPIKey 是 user_personal_api_keys 表的领域模型。
// KeyHash 永不进 JSON（`json:"-"`），避免任何序列化路径把摘要当成凭据外泄。
type UserPersonalAPIKey struct {
	UserID           int64      `json:"user_id"`
	KeyPrefix        string     `json:"key_prefix"`
	KeyHash          string     `json:"-"`
	AllowAPIKeyWrite bool       `json:"allow_api_key_write"`
	RevokeEpoch      int64      `json:"revoke_epoch"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
	LastUsedAt       *time.Time `json:"last_used_at,omitempty"`
	LastUsedIP       string     `json:"last_used_ip,omitempty"`
}

// UserPersonalAPIKeyStatus 是个人资料页展示的状态视图（永不含明文、永不含哈希）。
type UserPersonalAPIKeyStatus struct {
	Exists            bool       `json:"exists"`
	KeyPrefix         string     `json:"key_prefix,omitempty"`
	AllowAPIKeyWrite  bool       `json:"allow_api_key_write"`
	RevokeEpoch       int64      `json:"revoke_epoch"`
	CreatedAt         *time.Time `json:"created_at,omitempty"`
	UpdatedAt         *time.Time `json:"updated_at,omitempty"`
	LastUsedAt        *time.Time `json:"last_used_at,omitempty"`
	LastUsedIP        string     `json:"last_used_ip,omitempty"`
	RateLimitRPM      int        `json:"rate_limit_rpm"`
	WriteRateLimitRPM int        `json:"write_rate_limit_rpm"`
}

// UserPersonalAPIKeyRepository 定义个人接口密钥的持久化端口。
//
// RevokeEpoch 语义：轮换与撤销都必须递增它。鉴权路径比对 epoch，
// 使多实例部署下旧值在所有实例立即失效（不依赖单实例内存缓存是否过期）。
type UserPersonalAPIKeyRepository interface {
	GetByUserID(ctx context.Context, userID int64) (*UserPersonalAPIKey, error)
	GetByHash(ctx context.Context, keyHash string) (*UserPersonalAPIKey, error)
	// Upsert 创建或整体重置（轮换）：旧哈希被覆盖、revoke_epoch 递增。
	Upsert(ctx context.Context, key *UserPersonalAPIKey) (replaced bool, err error)
	UpdatePermissions(ctx context.Context, userID int64, allowAPIKeyWrite bool, updatedAt time.Time) (*UserPersonalAPIKey, error)
	// DeleteByUserID 撤销：删行 + 返回被删行数；不存在时 deleted=false。
	DeleteByUserID(ctx context.Context, userID int64) (deleted bool, err error)
	TouchLastUsed(ctx context.Context, userID int64, expectedHash, clientIP string, usedAt time.Time) error
}

// IsUserPersonalAPIKeyPrefix 判断字符串是否以个人接口密钥前缀开头（宽松，用于分流）。
func IsUserPersonalAPIKeyPrefix(raw string) bool {
	return strings.HasPrefix(strings.TrimSpace(raw), UserPersonalAPIKeyPrefix)
}

// IsUserPersonalAPIKeyFormat 严格校验格式（前缀 + 64 位小写十六进制）。
// 用于查库前零 DB 成本丢弃畸形探针，避免被当成合法失败尝试冲刷防爆破计数。
func IsUserPersonalAPIKeyFormat(raw string) bool {
	raw = strings.TrimSpace(raw)
	if len(raw) != UserPersonalAPIKeyLength || !strings.HasPrefix(raw, UserPersonalAPIKeyPrefix) {
		return false
	}
	body := raw[len(UserPersonalAPIKeyPrefix):]
	for i := 0; i < len(body); i++ {
		c := body[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// HashUserPersonalAPIKey 计算明文的 SHA-256 小写 hex 摘要（库内只存该值）。
func HashUserPersonalAPIKey(raw string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(raw)))
	return hex.EncodeToString(sum[:])
}

// MaskUserPersonalAPIKey 生成可安全展示的脱敏前缀（战略前 12 位 + 末 4 位）。
// 任何日志、审计、响应都只能用这个值，绝不能用明文。
func MaskUserPersonalAPIKey(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if len(raw) <= 16 {
		return UserPersonalAPIKeyPrefix + "****"
	}
	return raw[:12] + "..." + raw[len(raw)-4:]
}

// UserPersonalAPIKeySettingReader 抽象个人接口密钥相关设置的读取，
// 便于 server/middleware 装配时注入 SettingService 而不引入循环依赖。
type UserPersonalAPIKeySettingReader interface {
	// IsPersonalAPIKeyEnabled 全局功能开关。
	IsPersonalAPIKeyEnabled(ctx context.Context) (bool, error)
	// GetPanelRateLimitSettingsCached 读面板限流档位（读/写 RPM）。
	GetPanelRateLimitSettingsCached(ctx context.Context) PanelRateLimitSettings
}

// UserPersonalAPIKeyRevoker 是「安全事件后无条件撤销个人接口密钥」的端口。
//
// 与 Delete 的区别：Revoke 不受全局功能开关约束。即使管理员已关闭 uak_ 功能，
// 改密/重置密码/关闭二次验证等事件也必须清掉存量行——否则功能重新开启后
// 旧密钥会「复活」，等于让安全事件失效。
//
// *UserPersonalAPIKeyService 满足本接口。
type UserPersonalAPIKeyRevoker interface {
	Revoke(ctx context.Context, userID int64) (bool, error)
}

// UserPersonalAPIKeyService 管理个人接口密钥的生成、轮换、撤销、鉴权与最近使用记录。
type UserPersonalAPIKeyService struct {
	repo     UserPersonalAPIKeyRepository
	settings UserPersonalAPIKeySettingReader
}

// NewUserPersonalAPIKeyService 创建个人接口密钥服务。
// settings 可为 nil：此时全局开关按启用处理、限流取兜底值（兼容单元测试装配）。
func NewUserPersonalAPIKeyService(
	repo UserPersonalAPIKeyRepository,
	settings UserPersonalAPIKeySettingReader,
) *UserPersonalAPIKeyService {
	return &UserPersonalAPIKeyService{repo: repo, settings: settings}
}

// EffectiveRateLimits 返回当前生效的读/写每分钟限流值（永不低于兜底值）。
func (s *UserPersonalAPIKeyService) EffectiveRateLimits(ctx context.Context) (readRPM, writeRPM int) {
	readRPM = UserPersonalAPIKeyFallbackReadRPM
	writeRPM = UserPersonalAPIKeyFallbackWriteRPM
	if s != nil && s.settings != nil {
		settings := s.settings.GetPanelRateLimitSettingsCached(ctx)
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
	return readRPM, writeRPM
}

// EnsureEnabled 检查全局开关；未装配 settings 时按启用处理。
func (s *UserPersonalAPIKeyService) EnsureEnabled(ctx context.Context) error {
	if s == nil || s.settings == nil {
		return nil
	}
	enabled, err := s.settings.IsPersonalAPIKeyEnabled(ctx)
	if err != nil {
		return err
	}
	if !enabled {
		return ErrUserPersonalAPIKeyDisabled
	}
	return nil
}

// GetStatus 返回指定用户密钥状态（永不返回明文与哈希）。
func (s *UserPersonalAPIKeyService) GetStatus(ctx context.Context, userID int64) (*UserPersonalAPIKeyStatus, error) {
	if s == nil || s.repo == nil || userID <= 0 {
		return nil, ErrUserPersonalAPIKeyUnavailable
	}
	if err := s.EnsureEnabled(ctx); err != nil {
		return nil, err
	}
	readRPM, writeRPM := s.EffectiveRateLimits(ctx)
	record, err := s.repo.GetByUserID(ctx, userID)
	if err != nil {
		if errors.Is(err, ErrUserPersonalAPIKeyNotFound) {
			return &UserPersonalAPIKeyStatus{
				Exists:            false,
				RateLimitRPM:      readRPM,
				WriteRateLimitRPM: writeRPM,
			}, nil
		}
		return nil, fmt.Errorf("get user personal api key status: %w", err)
	}
	return statusFromPersonalAPIKey(record, readRPM, writeRPM), nil
}

// CreateOrRegenerate 创建或轮换（重置）用户个人接口密钥。
//
// 明文**只在本次返回值中出现一次**；库内只落 SHA-256 与脱敏前缀。
// 轮换即原子覆盖旧哈希并把 revoke_epoch +1，旧值立刻失效（含多实例）。
func (s *UserPersonalAPIKeyService) CreateOrRegenerate(
	ctx context.Context, userID int64, allowAPIKeyWrite bool,
) (plaintext string, status *UserPersonalAPIKeyStatus, replaced bool, err error) {
	if s == nil || s.repo == nil || userID <= 0 {
		return "", nil, false, ErrUserPersonalAPIKeyUnavailable
	}
	if err := s.EnsureEnabled(ctx); err != nil {
		return "", nil, false, err
	}
	rawBytes := make([]byte, userPersonalAPIKeyRandomBytes)
	if _, err := rand.Read(rawBytes); err != nil {
		return "", nil, false, fmt.Errorf("generate personal api key random bytes: %w", err)
	}
	plaintext = UserPersonalAPIKeyPrefix + hex.EncodeToString(rawBytes)
	now := time.Now().UTC()
	record := &UserPersonalAPIKey{
		UserID:           userID,
		KeyPrefix:        MaskUserPersonalAPIKey(plaintext),
		KeyHash:          HashUserPersonalAPIKey(plaintext),
		AllowAPIKeyWrite: allowAPIKeyWrite,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	replaced, err = s.repo.Upsert(ctx, record)
	if err != nil {
		return "", nil, false, fmt.Errorf("upsert user personal api key: %w", err)
	}
	readRPM, writeRPM := s.EffectiveRateLimits(ctx)
	return plaintext, statusFromPersonalAPIKey(record, readRPM, writeRPM), replaced, nil
}

// UpdatePermissions 原子切换权限范围（不轮换密钥本身）。
func (s *UserPersonalAPIKeyService) UpdatePermissions(
	ctx context.Context, userID int64, allowAPIKeyWrite bool,
) (*UserPersonalAPIKeyStatus, error) {
	if s == nil || s.repo == nil || userID <= 0 {
		return nil, ErrUserPersonalAPIKeyUnavailable
	}
	if err := s.EnsureEnabled(ctx); err != nil {
		return nil, err
	}
	record, err := s.repo.UpdatePermissions(ctx, userID, allowAPIKeyWrite, time.Now().UTC())
	if err != nil {
		if errors.Is(err, ErrUserPersonalAPIKeyNotFound) {
			return nil, ErrUserPersonalAPIKeyNotFound
		}
		return nil, fmt.Errorf("update user personal api key permissions: %w", err)
	}
	readRPM, writeRPM := s.EffectiveRateLimits(ctx)
	return statusFromPersonalAPIKey(record, readRPM, writeRPM), nil
}

// Delete 撤销（用户自助入口，受全局开关约束）。
func (s *UserPersonalAPIKeyService) Delete(ctx context.Context, userID int64) (bool, error) {
	if s == nil || s.repo == nil || userID <= 0 {
		return false, ErrUserPersonalAPIKeyUnavailable
	}
	if err := s.EnsureEnabled(ctx); err != nil {
		return false, err
	}
	return s.revokeWithoutFeatureGate(ctx, userID)
}

// Revoke 无条件撤销，供改密、重置密码、开关 2FA、删除 Passkey 等安全事件调用。
//
// 即使个人接口密钥功能当前被管理员关闭，也必须立即删除存量行：
// 否则功能重新开启后旧密钥会「复活」，等于让安全事件失效。
func (s *UserPersonalAPIKeyService) Revoke(ctx context.Context, userID int64) (bool, error) {
	if s == nil || s.repo == nil || userID <= 0 {
		return false, ErrUserPersonalAPIKeyUnavailable
	}
	return s.revokeWithoutFeatureGate(ctx, userID)
}

func (s *UserPersonalAPIKeyService) revokeWithoutFeatureGate(ctx context.Context, userID int64) (bool, error) {
	// 先删行（多实例可见），删除本身即让 GetByHash 在所有实例查不到。
	deleted, err := s.repo.DeleteByUserID(ctx, userID)
	if err != nil {
		return false, fmt.Errorf("delete user personal api key: %w", err)
	}
	return deleted, nil
}

// Authenticate 按 SHA-256 哈希查库并做常数时间比对。
//
// 校验通过后异步去抖更新 last_used_at / last_used_ip，不阻塞热路径。
// 比对用 subtle.ConstantTimeCompare，避免时序侧信道。
func (s *UserPersonalAPIKeyService) Authenticate(
	ctx context.Context, rawKey, clientIP string,
) (*UserPersonalAPIKey, error) {
	if s == nil || s.repo == nil {
		return nil, ErrUserPersonalAPIKeyUnavailable
	}
	if err := s.EnsureEnabled(ctx); err != nil {
		return nil, err
	}
	rawKey = strings.TrimSpace(rawKey)
	if !IsUserPersonalAPIKeyFormat(rawKey) {
		return nil, ErrUserPersonalAPIKeyInvalid
	}
	computedHash := HashUserPersonalAPIKey(rawKey)
	record, err := s.repo.GetByHash(ctx, computedHash)
	if err != nil {
		if errors.Is(err, ErrUserPersonalAPIKeyNotFound) {
			return nil, ErrUserPersonalAPIKeyInvalid
		}
		return nil, fmt.Errorf("authenticate user personal api key: %w", err)
	}
	if record == nil || subtle.ConstantTimeCompare([]byte(computedHash), []byte(strings.TrimSpace(record.KeyHash))) != 1 {
		return nil, ErrUserPersonalAPIKeyInvalid
	}
	s.touchLastUsedAsync(record.UserID, strings.TrimSpace(record.KeyHash), clientIP)
	return record, nil
}

// touchLastUsedAsync 异步更新最近使用（1 分钟去抖，避免高频请求写放大）。
// 用 expectedHash 作为条件，保证轮换后旧请求不会污染新行的 last_used。
func (s *UserPersonalAPIKeyService) touchLastUsedAsync(userID int64, expectedHash, clientIP string) {
	if s == nil || s.repo == nil || userID <= 0 || expectedHash == "" {
		return
	}
	ip := strings.TrimSpace(clientIP)
	if len(ip) > userPersonalAPIKeyMaxIPLen {
		ip = ip[:userPersonalAPIKeyMaxIPLen]
	}
	now := time.Now().UTC()
	go func() {
		touchCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.repo.TouchLastUsed(touchCtx, userID, expectedHash, ip, now)
	}()
}

func statusFromPersonalAPIKey(record *UserPersonalAPIKey, readRPM, writeRPM int) *UserPersonalAPIKeyStatus {
	if record == nil {
		return &UserPersonalAPIKeyStatus{
			Exists:            false,
			RateLimitRPM:      readRPM,
			WriteRateLimitRPM: writeRPM,
		}
	}
	createdAt := record.CreatedAt
	updatedAt := record.UpdatedAt
	return &UserPersonalAPIKeyStatus{
		Exists:            true,
		KeyPrefix:         record.KeyPrefix,
		AllowAPIKeyWrite:  record.AllowAPIKeyWrite,
		RevokeEpoch:       record.RevokeEpoch,
		CreatedAt:         &createdAt,
		UpdatedAt:         &updatedAt,
		LastUsedAt:        record.LastUsedAt,
		LastUsedIP:        record.LastUsedIP,
		RateLimitRPM:      readRPM,
		WriteRateLimitRPM: writeRPM,
	}
}
