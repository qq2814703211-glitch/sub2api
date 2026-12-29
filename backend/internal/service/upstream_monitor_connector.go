package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/shopspring/decimal"
)

// UpMon* 是本卡（gc320 up-connect）上游监控服务层的公共类型：
// 只拥有远端读取（登录/余额/消费/分组倍率/公告/订阅/逐 Key 消费）与刷新合并，
// 不直接落库；持久化由 up-store 的仓储实现，通过最小接口与本包对接。

type UpMonChannelType string

const (
	UpMonTypeSub2API UpMonChannelType = "sub2api"
	UpMonTypeNewAPI  UpMonChannelType = "newapi"
)

// UpMonChannelConfig 是已解密的渠道连接配置。调用方负责保护凭据引用，
// 本包不记录 Password / TurnstileToken / 会话明文。
type UpMonChannelConfig struct {
	ID                        uint
	Type                      UpMonChannelType
	SiteURL                   string
	Username                  string
	Password                  string
	CredentialMode            string
	LoginExtraParams          map[string]any
	TurnstileToken            string
	RechargeMultiplier        *float64
	RechargeMultiplierDecimal *decimal.Decimal // Exact configured value for cost normalization.
	RechargeMultiplierMode    string
	// Timezone 是渠道声明的业务时区名（IANA）；为空表示按上游默认/站点时区。
	Timezone    string
	BusinessDay string // A refresh pins the same natural day for channel and key reads.
	// HTTPClient 允许测试注入；生产为空时由连接器按默认超时构造。
	HTTPClient *http.Client
	// Now 允许测试固定时间；为空时使用 time.Now。
	Now func() time.Time
}

// Login validates a provided credential. Only the refresh worker can rotate it
// because a successful rotation must be saved even when data reads later fail.
func (c *UpMonChannelConfig) checkToken(ctx context.Context, conn UpMonConnector) (*UpMonSession, error) {
	session, err := c.providedTokenSession()
	if err != nil {
		return nil, err
	}
	if err := conn.CheckAuth(ctx, c, session); err != nil {
		return nil, err
	}
	return session, nil
}

func (c *UpMonChannelConfig) providedTokenSession() (*UpMonSession, error) {
	raw := strings.TrimSpace(c.Password)
	if strings.HasPrefix(raw, "{") {
		return upMonParseTokenCredential(c.Type, raw)
	}
	// Existing GloryCode credentials store the access token directly. For
	// NewAPI these credentials may carry the user ID in the username field.
	if !upMonValidAccessToken(raw) {
		return nil, newUpMonError(UpMonErrLoginFailed, 0, "missing or invalid access token")
	}
	session := &UpMonSession{AccessToken: raw}
	if c.Type == UpMonTypeNewAPI {
		session.UserID = strings.TrimSpace(c.Username)
		if strings.IndexFunc(session.UserID, unicode.IsControl) >= 0 {
			return nil, newUpMonError(UpMonErrLoginFailed, 0, "invalid NewAPI user ID")
		}
	}
	return session, nil
}

// ValidateUpMonTokenCredential validates the structured token stored by
// UpstreamOps. Its error messages contain neither input nor decoder errors.
func ValidateUpMonTokenCredential(channelType UpMonChannelType, credential string) error {
	_, err := upMonParseTokenCredential(channelType, credential)
	return err
}

func upMonParseTokenCredential(channelType UpMonChannelType, credential string) (*UpMonSession, error) {
	var raw struct {
		AccessToken  string          `json:"access_token"`
		RefreshToken string          `json:"refresh_token"`
		Cookie       string          `json:"cookie"`
		UserID       json.RawMessage `json:"user_id"`
	}
	if !strings.HasPrefix(strings.TrimSpace(credential), "{") || json.Unmarshal([]byte(credential), &raw) != nil {
		return nil, newUpMonError(UpMonErrLoginFailed, 0, "invalid token credential JSON")
	}
	session := &UpMonSession{
		AccessToken:  strings.TrimSpace(raw.AccessToken),
		RefreshToken: strings.TrimSpace(raw.RefreshToken),
		Cookie:       strings.TrimSpace(raw.Cookie),
	}
	switch channelType {
	case UpMonTypeNewAPI:
		if (session.AccessToken == "") == (session.Cookie == "") || session.RefreshToken != "" {
			return nil, newUpMonError(UpMonErrLoginFailed, 0, "NewAPI requires one access token or cookie and a user ID")
		}
		session.UserID = upMonUserID(raw.UserID)
		if session.UserID == "" {
			return nil, newUpMonError(UpMonErrLoginFailed, 0, "invalid NewAPI user ID")
		}
		if strings.IndexFunc(session.Cookie, unicode.IsControl) >= 0 || (session.AccessToken != "" && !upMonValidAccessToken(session.AccessToken)) {
			return nil, newUpMonError(UpMonErrLoginFailed, 0, "invalid NewAPI access token or cookie")
		}
	case UpMonTypeSub2API:
		if !upMonValidAccessToken(session.AccessToken) || session.Cookie != "" || (session.RefreshToken != "" && !upMonValidAccessToken(session.RefreshToken)) {
			return nil, newUpMonError(UpMonErrLoginFailed, 0, "invalid Sub2API access or refresh token")
		}
	default:
		return nil, newUpMonError(UpMonErrLoginFailed, 0, "unsupported token credential type")
	}
	return session, nil
}

func upMonValidAccessToken(value string) bool {
	return value != "" && strings.IndexFunc(value, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r) || strings.ContainsRune("{}[]\"", r)
	}) < 0
}

func upMonUserID(raw json.RawMessage) string {
	var value string
	if json.Unmarshal(raw, &value) != nil {
		value = string(raw)
	}
	id, err := strconv.ParseUint(strings.TrimSpace(value), 10, 63)
	if err != nil || id == 0 {
		return ""
	}
	return strconv.FormatUint(id, 10)
}

func (c *UpMonChannelConfig) now() time.Time {
	if c != nil && c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *UpMonChannelConfig) siteURL() string {
	if c == nil {
		return ""
	}
	site := strings.TrimRight(strings.TrimSpace(c.SiteURL), "/")
	u, err := url.Parse(site)
	if err != nil || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return ""
	}
	return site
}

const (
	upMonDefaultHTTPTimeout = 30 * time.Second
	upMonDefaultUA          = "GloryCode-UpstreamMonitor/0.3.20"
	upMonMaxResponseBytes   = 4 * 1024 * 1024
)

var upMonDefaultHTTPClient = &http.Client{Timeout: upMonDefaultHTTPTimeout}

func upMonHTTPClient(cfg *UpMonChannelConfig) *http.Client {
	if cfg != nil && cfg.HTTPClient != nil {
		return cfg.HTTPClient
	}
	return upMonDefaultHTTPClient
}

type upMonHTTPResponse struct {
	Status  int
	Body    []byte
	Cookies []*http.Cookie
}

func upMonDoRequest(ctx context.Context, client *http.Client, method, target string, headers map[string]string, body any) (*upMonHTTPResponse, *UpMonError) {
	if err := ctx.Err(); err != nil {
		return nil, upMonTransportError(ctx, "", err)
	}
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, newUpMonError(UpMonErrInvalidResponse, 0, "cannot encode upstream request")
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil || req.URL.Host == "" || req.URL.User != nil || (req.URL.Scheme != "https" && req.URL.Scheme != "http") {
		return nil, newUpMonError(UpMonErrUnavailable, 0, "invalid upstream URL")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", upMonDefaultUA)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	// Keep authorization headers and bodies at the configured origin, even
	// when a provider responds with a body-preserving redirect.
	safeClient := *client
	safeClient.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if next.URL.Scheme != req.URL.Scheme || !strings.EqualFold(next.URL.Host, req.URL.Host) || next.URL.User != nil {
			return http.ErrUseLastResponse
		}
		if client.CheckRedirect != nil {
			return client.CheckRedirect(next, via)
		}
		if len(via) >= 10 {
			return http.ErrUseLastResponse
		}
		return nil
	}
	resp, err := safeClient.Do(req)
	if err != nil {
		return nil, upMonTransportError(ctx, "", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return nil, newUpMonError(UpMonErrUnavailable, resp.StatusCode, "upstream redirect was not followed")
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, upMonMaxResponseBytes+1))
	if err != nil {
		return nil, upMonTransportError(ctx, "read response: ", err)
	}
	if len(raw) > upMonMaxResponseBytes {
		if resp.StatusCode < 400 {
			return nil, newUpMonError(UpMonErrInvalidResponse, resp.StatusCode, "upstream response exceeds size limit")
		}
		raw = raw[:upMonMaxResponseBytes]
	}
	return &upMonHTTPResponse{Status: resp.StatusCode, Body: raw, Cookies: resp.Cookies()}, nil
}

type upMonReadsKey struct{}

type upMonReadKey struct {
	client    *http.Client
	target    string
	auth      string
	refresh   string
	userID    string
	cookie    string
	expiresAt time.Time
}

type upMonRead[T any] struct {
	done     chan struct{}
	data     T
	err      *UpMonError
	canceled bool
}

type upMonReadCache[T any] struct {
	mu      sync.Mutex
	entries map[upMonReadKey]*upMonRead[T]
}

type upMonReads struct {
	responses    upMonReadCache[[]byte]
	newAPIKeys   upMonReadCache[*upMonNewAPIKeyIndex]
	newAPIStatus upMonReadCache[*upMonNewAPIStatus]
}

// withUpMonReads shares repeated GETs within one refresh attempt.
func withUpMonReads(ctx context.Context) context.Context {
	return context.WithValue(ctx, upMonReadsKey{}, &upMonReads{})
}

func upMonSharedRead(ctx context.Context, client *http.Client, target string, session *UpMonSession, retainFailure bool, fetch func() ([]byte, *UpMonError)) ([]byte, *UpMonError) {
	reads := upMonRequestReads(ctx, client)
	if reads == nil {
		return fetch()
	}
	return reads.responses.read(ctx, newUpMonReadKey(client, target, session), retainFailure, fetch)
}

func upMonRequestReads(ctx context.Context, client *http.Client) *upMonReads {
	// A cookie jar can change the authentication headers between requests.
	if client.Jar != nil {
		return nil
	}
	reads, _ := ctx.Value(upMonReadsKey{}).(*upMonReads)
	return reads
}

func (cache *upMonReadCache[T]) read(ctx context.Context, key upMonReadKey, retainFailure bool, fetch func() (T, *UpMonError)) (T, *UpMonError) {
	var zero T
	for ctx.Err() == nil {
		cache.mu.Lock()
		if existing := cache.entries[key]; existing != nil {
			cache.mu.Unlock()
			select {
			case <-existing.done:
				if ctx.Err() == nil && !existing.canceled {
					return existing.data, existing.err
				}
			case <-ctx.Done():
			}
			continue
		}
		entry := &upMonRead[T]{done: make(chan struct{})}
		if cache.entries == nil {
			cache.entries = make(map[upMonReadKey]*upMonRead[T])
		}
		cache.entries[key] = entry
		cache.mu.Unlock()

		entry.data, entry.err = fetch()
		entry.canceled = ctx.Err() != nil
		cache.mu.Lock()
		if entry.canceled || (entry.err != nil && !retainFailure && entry.err.Kind != UpMonErrRateLimited) {
			delete(cache.entries, key)
		}
		close(entry.done)
		cache.mu.Unlock()
		if !entry.canceled {
			return entry.data, entry.err
		}
	}
	return zero, upMonTransportError(ctx, "", ctx.Err())
}

func newUpMonReadKey(client *http.Client, target string, session *UpMonSession) upMonReadKey {
	key := upMonReadKey{client: client, target: target}
	if session != nil {
		key.auth = session.AccessToken
		key.refresh = session.RefreshToken
		key.userID = session.UserID
		key.cookie = session.Cookie
		key.expiresAt = session.ExpiresAt
	}
	return key
}

func upMonObservedRead(ctx context.Context, key upMonReadKey) []byte {
	reads := upMonRequestReads(ctx, key.client)
	if reads == nil || ctx.Err() != nil {
		return nil
	}
	cache := &reads.responses
	cache.mu.Lock()
	entry := cache.entries[key]
	cache.mu.Unlock()
	if entry == nil {
		return nil
	}
	select {
	case <-entry.done:
		if entry.err == nil && !entry.canceled {
			return entry.data
		}
	default:
	}
	return nil
}

const (
	upMonRechargeMultiplierModeDivide   = "divide"
	upMonRechargeMultiplierModeMultiply = "multiply"
)

func upMonNormalizeRechargeMultiplierMode(mode string) string {
	if strings.TrimSpace(mode) == upMonRechargeMultiplierModeMultiply {
		return upMonRechargeMultiplierModeMultiply
	}
	return upMonRechargeMultiplierModeDivide
}

func upMonRound4(v float64) float64 {
	return math.Round(v*10000) / 10000
}

// UpMonApplyRechargeMultiplier 与 upstream-ops connector.ApplyRechargeMultiplier 同口径：
// 乘数 <= 0 或缺省视为不换算；默认 divide。
func UpMonApplyRechargeMultiplier(value float64, multiplier *float64, mode string) float64 {
	if multiplier == nil || *multiplier <= 0 {
		return value
	}
	if upMonNormalizeRechargeMultiplierMode(mode) == upMonRechargeMultiplierModeMultiply {
		return upMonRound4(value * *multiplier)
	}
	return upMonRound4(value / *multiplier)
}

// UpMonSession 是一次登录会话的明文凭据（落库加密由调用方负责）。
type UpMonSession struct {
	UserID       string
	AccessToken  string
	RefreshToken string
	Cookie       string
	ExpiresAt    time.Time
}

// UpMonErrorKind 区分 0/缺失、过期、登录失败、无权限、范围不符等分项语义。
type UpMonErrorKind string

const (
	UpMonErrLoginFailed       UpMonErrorKind = "login_failed"
	UpMonErrTwoFactorRequired UpMonErrorKind = "two_factor_required"
	UpMonErrCaptchaRequired   UpMonErrorKind = "captcha_required"
	UpMonErrSessionInvalid    UpMonErrorKind = "session_invalid"
	UpMonErrSessionLimit      UpMonErrorKind = "session_limit"
	UpMonErrForbidden         UpMonErrorKind = "forbidden"
	UpMonErrNotFound          UpMonErrorKind = "not_found"
	UpMonErrRateLimited       UpMonErrorKind = "rate_limited"
	UpMonErrNetwork           UpMonErrorKind = "network"
	UpMonErrUpstream5xx       UpMonErrorKind = "upstream_5xx"
	UpMonErrInvalidResponse   UpMonErrorKind = "invalid_response"
	UpMonErrMissingField      UpMonErrorKind = "missing_field"
	UpMonErrOutOfRange        UpMonErrorKind = "out_of_range"
	UpMonErrUnavailable       UpMonErrorKind = "unavailable"
	UpMonErrUnknown           UpMonErrorKind = "unknown"
)

type UpMonError struct {
	Kind    UpMonErrorKind
	Status  int
	Message string
}

func (e *UpMonError) Error() string {
	if e == nil {
		return ""
	}
	prefix := string(e.Kind)
	if prefix == "" {
		prefix = string(UpMonErrUnknown)
	}
	if e.Status > 0 {
		if e.Message == "" {
			return fmt.Sprintf("upstream %s (status %d)", prefix, e.Status)
		}
		return fmt.Sprintf("upstream %s (status %d): %s", prefix, e.Status, e.Message)
	}
	if e.Message == "" {
		return "upstream " + prefix
	}
	return fmt.Sprintf("upstream %s: %s", prefix, e.Message)
}

func newUpMonError(kind UpMonErrorKind, status int, msg string) *UpMonError {
	return &UpMonError{Kind: kind, Status: status, Message: upMonSanitizeMessage(msg)}
}

// UpMonErrorOf 返回错误中的 *UpMonError；非本包错误按未知归类。
func UpMonErrorOf(err error) *UpMonError {
	if err == nil {
		return nil
	}
	var e *UpMonError
	if errors.As(err, &e) && e != nil {
		return e
	}
	return &UpMonError{Kind: UpMonErrUnknown}
}

// Persist only stable status information. A provider may echo the submitted
// password, session or API key anywhere in an otherwise valid error envelope.
func upMonPublicError(err error) string {
	e := UpMonErrorOf(err)
	if e == nil {
		return ""
	}
	safe := &UpMonError{Kind: e.Kind, Status: e.Status}
	if e.Kind == UpMonErrNetwork {
		if strings.Contains(e.Message, context.DeadlineExceeded.Error()) {
			safe.Message = context.DeadlineExceeded.Error()
		} else if strings.Contains(e.Message, context.Canceled.Error()) {
			safe.Message = context.Canceled.Error()
		}
	}
	return safe.Error()
}

// UpMonErrorKindOf 返回错误分类；nil 返回空串。
func UpMonErrorKindOf(err error) UpMonErrorKind {
	e := UpMonErrorOf(err)
	if e == nil {
		return ""
	}
	return e.Kind
}

// UpMonIsLoginFailure 判断该错误是否属于登录阶段/刷新鉴权失效，
// 供 Notify 统一触发 login_failed 事件（K06/N03）。
func UpMonIsLoginFailure(err error) bool {
	return upMonIsLoginFailure(UpMonErrorKindOf(err))
}

func upMonIsLoginFailure(kind UpMonErrorKind) bool {
	return kind == UpMonErrLoginFailed || kind == UpMonErrTwoFactorRequired ||
		kind == UpMonErrCaptchaRequired || kind == UpMonErrSessionInvalid
}

func upMonRetryLimited(kind UpMonErrorKind) bool {
	return kind == UpMonErrRateLimited || kind == UpMonErrSessionLimit
}

func upMonKeyReadStopsBatch(kind UpMonErrorKind) bool {
	return upMonRetryLimited(kind) || upMonIsLoginFailure(kind)
}

func upMonKeyReadFailed(kind UpMonErrorKind, refreshing bool) bool {
	return upMonKeyReadTransient(kind) || (refreshing && upMonIsLoginFailure(kind))
}

func upMonKeyReadTransient(kind UpMonErrorKind) bool {
	return kind == UpMonErrNetwork || kind == UpMonErrUpstream5xx || upMonRetryLimited(kind)
}

func upMonTransportError(ctx context.Context, prefix string, err error) *UpMonError {
	if ctx != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return newUpMonError(UpMonErrNetwork, 0, prefix+"request canceled: "+ctxErr.Error())
		}
	}
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		return newUpMonError(UpMonErrNetwork, 0, prefix+context.DeadlineExceeded.Error())
	}
	return newUpMonError(UpMonErrNetwork, 0, prefix+"upstream request failed")
}

const upMonMaxErrorSummaryRunes = 300

func upMonSanitizeMessage(msg string) string {
	msg = strings.Join(strings.Fields(strings.TrimSpace(msg)), " ")
	if msg == "" {
		return ""
	}
	if utf8.RuneCountInString(msg) <= upMonMaxErrorSummaryRunes {
		return msg
	}
	runes := []rune(msg)
	return string(runes[:upMonMaxErrorSummaryRunes]) + "…"
}

// UpMonSummarizeHTTPErrorBody extracts bounded text for error classification.
// Callers only expose the resulting classification, since the text is untrusted.
func UpMonSummarizeHTTPErrorBody(body []byte) string {
	text := strings.TrimSpace(string(body))
	if text == "" {
		return ""
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err == nil {
		for _, key := range []string{"message", "error", "detail", "msg"} {
			if value, ok := payload[key]; ok && value != nil {
				msg := strings.TrimSpace(fmt.Sprint(value))
				if msg != "" && msg != "<nil>" {
					return upMonSanitizeMessage(msg)
				}
			}
		}
	}
	if title := upMonHTMLTagText(text, "title"); title != "" {
		return upMonSanitizeMessage(title)
	}
	if h1 := upMonHTMLTagText(text, "h1"); h1 != "" {
		return upMonSanitizeMessage(h1)
	}
	return upMonSanitizeMessage(text)
}

func upMonHTMLTagText(text, tag string) string {
	lower := strings.ToLower(text)
	open := "<" + tag
	start := strings.Index(lower, open)
	if start < 0 {
		return ""
	}
	gt := strings.Index(lower[start:], ">")
	if gt < 0 {
		return ""
	}
	contentStart := start + gt + 1
	closeTag := "</" + tag + ">"
	end := strings.Index(lower[contentStart:], closeTag)
	if end < 0 {
		return ""
	}
	return strings.TrimSpace(text[contentStart : contentStart+end])
}

func upMonAuthStageStatusError(status int, body []byte, authKind UpMonErrorKind) *UpMonError {
	var env struct {
		Reason     string          `json:"reason"`
		Code       json.RawMessage `json:"code"`
		MessageKey string          `json:"message_key"`
	}
	_ = json.Unmarshal(body, &env)
	code := env.Reason
	if code == "" {
		_ = json.Unmarshal(env.Code, &code)
	}
	if status < 400 {
		var businessStatus int
		if json.Unmarshal(env.Code, &businessStatus) != nil {
			businessStatus, _ = strconv.Atoi(code)
		}
		if businessStatus >= 400 && businessStatus <= 599 {
			status = businessStatus
		}
	}
	return upMonClassifyFailure(status, code, UpMonSummarizeHTTPErrorBody(body)+" "+env.MessageKey, authKind)
}

// Upstreams sometimes report a business error with HTTP 200. Classify the
// envelope using stable codes and recognizable text, discarding remote text
// after classification because it can contain supplied credentials.
func upMonClassifyFailure(status int, code, message string, authKind UpMonErrorKind) *UpMonError {
	kind := upMonStatusKind(status)
	if kind == UpMonErrRateLimited || kind == UpMonErrUpstream5xx {
		return newUpMonError(kind, status, "")
	}
	code = strings.ToUpper(strings.TrimSpace(code))
	msg := strings.ToLower(message)
	contains := func(parts ...string) bool {
		for _, part := range parts {
			if strings.Contains(msg, part) {
				return true
			}
		}
		return false
	}
	switch {
	case code == "AUTH_SESSION_LIMIT":
		kind = UpMonErrSessionLimit
	case code == "AUTH_SESSION_ISSUANCE_LIMIT" || (kind == UpMonErrUnknown && contains("too many requests", "rate limit", "请求过于频繁", "操作过于频繁", "请求频繁", "访问过于频繁")):
		kind = UpMonErrRateLimited
	case code == "AUTH_INTERNAL_ERROR" || (kind == UpMonErrUnknown && contains("server error", "internal error", "数据库错误", "database error", "服务不可用", "upstream busy")):
		kind = UpMonErrUpstream5xx
	case code == "AUTH_REFRESH_RACE":
		kind = UpMonErrUnavailable
	case code == "AUTH_SESSION_MISMATCH" || code == "AUTH_SESSION_REQUIRED" || code == "AUTH_ORIGIN_FORBIDDEN" || strings.HasSuffix(code, "_DENIED") || strings.HasSuffix(code, "_FORBIDDEN"):
		kind = UpMonErrForbidden
	case authKind == UpMonErrLoginFailed && (strings.Contains(code, "2FA") || contains("2fa", "two-factor", "两步", "二次验证", "双重验证")):
		kind = UpMonErrTwoFactorRequired
	case authKind == UpMonErrLoginFailed && (strings.Contains(code, "CAPTCHA") || strings.Contains(code, "TURNSTILE") || strings.Contains(code, "GEETEST") || strings.Contains(code, "ALTCHA") || contains("turnstile", "captcha", "geetest", "altcha", "极验", "人机校验", "人机验证", "验证码")):
		kind = UpMonErrCaptchaRequired
	case contains("time range cannot exceed", "时间范围不能超过", "时间范围不能超出"):
		kind = UpMonErrOutOfRange
	case status == http.StatusForbidden && authKind == UpMonErrLoginFailed:
		kind = UpMonErrLoginFailed
	case kind == UpMonErrNotFound || (kind == UpMonErrUnknown && contains("token not found", "令牌不存在")):
		kind = UpMonErrNotFound
	case status == http.StatusUnauthorized || code == "INVALID_CREDENTIALS" || code == "AUTH_UNAUTHORIZED" || strings.HasSuffix(code, "_TOKEN_EXPIRED") || strings.HasSuffix(code, "_TOKEN_INVALID") || code == "REFRESH_TOKEN_REUSED" || code == "AUTH_SESSION_REVOKED" || code == "ACCESS_TOKEN_LEGACY_RETIRED" || contains("invalid credentials", "password is incorrect", "invalid email or password", "invalid access token", "invalid refresh token", "token has expired", "token expired", "not logged in", "未登录", "密码错误", "密码不正确", "令牌无效", "令牌已过期"):
		if authKind == UpMonErrLoginFailed {
			kind = UpMonErrLoginFailed
		} else {
			kind = UpMonErrSessionInvalid
		}
	case kind == UpMonErrUnknown && contains("forbidden", "insufficient privileges", "required permission", "无权", "权限不足"):
		kind = UpMonErrForbidden
	case kind == UpMonErrUnknown && contains("unauthorized", "未授权"):
		kind = UpMonErrSessionInvalid
	}
	return newUpMonError(kind, status, "")
}

func upMonStatusKind(status int) UpMonErrorKind {
	switch {
	case status == http.StatusUnauthorized:
		return UpMonErrSessionInvalid
	case status == http.StatusForbidden:
		return UpMonErrForbidden
	case status == http.StatusNotFound:
		return UpMonErrNotFound
	case status == http.StatusTooManyRequests:
		return UpMonErrRateLimited
	case status >= 500:
		return UpMonErrUpstream5xx
	default:
		return UpMonErrUnknown
	}
}

// UpMonBalanceResult 余额分项。Balance 为 nil 表示该项暂无可用数值（Reason 给原因），
// 0 是真实余额，两者严格区分。
type UpMonBalanceResult struct {
	Balance   *float64
	Currency  string
	SampledAt time.Time
	Kind      UpMonErrorKind
	Reason    string
}

// UpMonCostResult 渠道级（账号面板）消费分项。TodayCost/TotalCost 为 nil 时 Reason 说明原因。
type UpMonCostResult struct {
	TodayCost        *float64
	TotalCost        *float64
	TodayKind        UpMonErrorKind
	TotalKind        UpMonErrorKind
	TodayReason      string
	TotalReason      string
	Currency         string
	TodayCostDecimal *decimal.Decimal     `json:"-"`
	TotalCostDecimal *decimal.Decimal     `json:"-"`
	TodayRaw         *decimal.Decimal     `json:"-"`
	TotalRaw         *decimal.Decimal     `json:"-"`
	Conversion       *UpMonCostConversion `json:"-"`
	Unverified       bool                 `json:"-"` // Sub2API cost in wallet units without a verified multiplier.
}

// UpMonCostConversion captures the observed basis for converting raw upstream costs.
type UpMonCostConversion struct {
	Multiplier   decimal.Decimal  `json:"multiplier"`
	Mode         string           `json:"mode"`
	QuotaPerUnit *decimal.Decimal `json:"quota_per_unit,omitempty"`
}

// Normalize applies the recorded basis. A nil conversion preserves the upstream units.
func (c *UpMonCostConversion) Normalize(raw *decimal.Decimal) *decimal.Decimal {
	if c == nil || raw == nil {
		return raw
	}
	one := decimal.NewFromInt(1)
	denominator := one
	if c.QuotaPerUnit != nil && c.QuotaPerUnit.IsPositive() {
		denominator = *c.QuotaPerUnit
	}
	if c.Multiplier.IsPositive() && !c.Multiplier.Equal(one) {
		if upMonNormalizeRechargeMultiplierMode(c.Mode) == upMonRechargeMultiplierModeMultiply {
			product := raw.Mul(c.Multiplier)
			raw = &product
		} else {
			denominator = denominator.Mul(c.Multiplier)
		}
	}
	if denominator.Equal(one) {
		return raw
	}
	// Combine both factors before division to round only once.
	normalized := raw.DivRound(denominator, 16)
	return &normalized
}

func (c *UpMonChannelConfig) configuredCostMultiplier() *decimal.Decimal {
	if c.RechargeMultiplierDecimal != nil && c.RechargeMultiplierDecimal.IsPositive() {
		return c.RechargeMultiplierDecimal
	}
	if upMonValidAmount(c.RechargeMultiplier) && *c.RechargeMultiplier > 0 {
		multiplier := decimal.NewFromFloat(*c.RechargeMultiplier)
		return &multiplier
	}
	return nil
}

func upMonReadAmount(raw json.RawMessage, field string) (*float64, *UpMonError) {
	var amount *float64
	if len(raw) != 0 {
		if err := json.Unmarshal(raw, &amount); err != nil {
			return nil, newUpMonError(UpMonErrInvalidResponse, 0, field+" is not a number")
		}
	}
	if amount == nil {
		return nil, newUpMonError(UpMonErrMissingField, 0, "missing "+field+" field")
	}
	return amount, nil
}

func upMonReadDecimalAmount(raw json.RawMessage, field string) (*decimal.Decimal, *UpMonError) {
	// Keep the existing numeric input contract, then parse the original JSON to keep its precision.
	if _, err := upMonReadAmount(raw, field); err != nil {
		return nil, err
	}
	amount, err := decimal.NewFromString(string(raw))
	if err != nil {
		return nil, newUpMonError(UpMonErrInvalidResponse, 0, field+" is not a decimal number")
	}
	return &amount, nil
}

func upMonReadAmounts(data []byte) (map[string]json.RawMessage, *UpMonError) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil || fields == nil {
		return nil, newUpMonError(UpMonErrInvalidResponse, 0, "upstream data is not an object")
	}
	return fields, nil
}

func (r *UpMonCostResult) setToday(amount *float64, err *UpMonError) {
	r.TodayCost = amount
	if err != nil {
		r.TodayKind = err.Kind
		r.TodayReason = err.Error()
	}
}

func (r *UpMonCostResult) setTotal(amount *float64, err *UpMonError) {
	r.TotalCost = amount
	if err != nil {
		r.TotalKind = err.Kind
		r.TotalReason = err.Error()
	}
}

func upMonFiniteAmount(amount float64) (*float64, *UpMonError) {
	if math.IsInf(amount, 0) || math.IsNaN(amount) {
		return nil, newUpMonError(UpMonErrInvalidResponse, 0, "amount conversion is out of range")
	}
	return &amount, nil
}

// UpMonOverrideState 描述个人覆盖（/groups/rates）本次读取的可信度。
type UpMonOverrideState string

const (
	// UpMonOverrideFresh 成功读到非空个人覆盖映射。
	UpMonOverrideFresh UpMonOverrideState = "fresh"
	// UpMonOverrideFreshEmpty 成功读到空覆盖映射（例如 {}），可清空上次覆盖。
	UpMonOverrideFreshEmpty UpMonOverrideState = "fresh_empty"
	// UpMonOverrideRetainedAfterFailure 覆盖接口失败，保留上次可信快照并标异常。
	UpMonOverrideRetainedAfterFailure UpMonOverrideState = "retained_after_failure"
	// UpMonOverrideUnknownNoPrior 覆盖接口失败且没有可信历史，无法判定个人覆盖。
	UpMonOverrideUnknownNoPrior UpMonOverrideState = "unknown_no_prior"
)

// UpMonOverrideSnapshot 是调用方（up-store）持久化的最后可信个人覆盖。
type UpMonOverrideSnapshot struct {
	Overrides map[int64]float64
	TrustedAt time.Time
	ChannelID uint
}

func (s *UpMonOverrideSnapshot) clone() *UpMonOverrideSnapshot {
	if s == nil {
		return nil
	}
	out := &UpMonOverrideSnapshot{TrustedAt: s.TrustedAt, ChannelID: s.ChannelID}
	if s.Overrides != nil {
		out.Overrides = make(map[int64]float64, len(s.Overrides))
		for k, v := range s.Overrides {
			out.Overrides[k] = v
		}
	}
	return out
}

const (
	UpMonRateSourcePersonalOverride    = "personal_override"
	UpMonRateSourcePersonalRetained    = "personal_override_retained"
	UpMonRateSourceBaseDefault         = "base_default"
	UpMonRateSourceBaseOverrideUnknown = "base_but_override_unknown"
	UpMonRateSourceRatioInvalid        = "invalid_ratio"
)

// UpMonGroupRate 一条可用分组及其基准/个人覆盖倍率。
type UpMonGroupRate struct {
	RemoteGroupID int64
	Name          string
	Description   string
	// BaseRate 来自 /groups/available 的分组基准倍率。
	BaseRate *float64
	// Override 是当前可信的个人覆盖（nil 表示无覆盖或未知）。
	Override *float64
	// EffectiveRate 是最终生效倍率；覆盖未知且无历史时可为 nil（不得用基准值冒充）。
	EffectiveRate *float64
	// Set only when a committed refresh changes an existing effective rate.
	PreviousEffectiveRate *float64
	ChangeDedupKey        string
	RateSource            string
	Reason                string
}

// UpMonGroupRatesResult 分组与倍率读取结果。
type UpMonGroupRatesResult struct {
	Groups        []UpMonGroupRate
	OverrideState UpMonOverrideState
	OverrideError string
	// OverrideKind 是覆盖接口本次失败的真实类别（network/rate_limited/upstream_5xx/…），
	// 供 refresh 层原样落库与告警，不得一律标 5xx。
	OverrideKind    UpMonErrorKind
	TrustedOverride *UpMonOverrideSnapshot
}

// UpMonAnnouncement 上游公告。
type UpMonAnnouncement struct {
	SourceKey       string
	Title           string
	Content         string
	Type            string
	PublishedAt     *time.Time
	SourceUpdatedAt *time.Time
}

// UpMonSubscriptionWindow 订阅窗口用量。
type UpMonSubscriptionWindow struct {
	LimitUSD        float64
	UsedUSD         float64
	RemainingUSD    float64
	Percentage      float64
	WindowStart     *time.Time
	ResetsAt        *time.Time
	ResetsInSeconds int64
}

// UpMonSubscriptionUsage 一条订阅用量。
type UpMonSubscriptionUsage struct {
	ID            int64
	GroupID       int64
	GroupName     string
	Status        string
	StartsAt      *time.Time
	ExpiresAt     *time.Time
	ExpiresInDays int
	Daily         *UpMonSubscriptionWindow
	Weekly        *UpMonSubscriptionWindow
	Monthly       *UpMonSubscriptionWindow
}

// UpMonKeyUsageScope 标明逐 Key 金额的时间口径：
// 批量接口 total_actual_cost 是最近 30 天滚动窗（0.3.19 usage_handler.go:701 +
// usage_log_repo_stats.go:626–643），永远不得当作全历史累计。
type UpMonKeyUsageScope string

const (
	UpMonKeyScopeRolling30d  UpMonKeyUsageScope = "rolling_30d"
	UpMonKeyScopeRange       UpMonKeyUsageScope = "range"
	UpMonKeyScopeDaily       UpMonKeyUsageScope = "daily"
	UpMonKeyScopeUnavailable UpMonKeyUsageScope = "unavailable"
)

// UpMonKeyReference contains only public metadata, never the remote key itself.
type UpMonKeyReference struct {
	GroupKey  string
	ID        int64
	Name      string
	MaskedRef string
	Status    string
}

type upMonKeyReader interface {
	listKeyReferences(context.Context, *UpMonChannelConfig, *UpMonSession) ([]UpMonKeyReference, error)
}

type upMonRemoteKey struct {
	ID      int64
	Name    string
	Key     string
	GroupID int64 `json:"group_id"`
	Group   json.RawMessage
	Status  json.RawMessage
}

type upMonKeyPage struct {
	Items []upMonRemoteKey
	Total *int
	Page  int
}

func readUpMonKeyReferences(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession) ([]UpMonKeyReference, error) {
	items, err := readUpMonKeyList(ctx, cfg, session)
	if err != nil {
		return nil, err
	}
	refs := make([]UpMonKeyReference, 0, len(items))
	for _, item := range items {
		refs = append(refs, item.reference(cfg.Type))
	}
	return refs, nil
}

// Current APIs return a 1-based page and total. Older NewAPI returns a bare
// array whose page number can start at zero. Probe p=0 only for that format;
// array-only forks that reject page zero keep their p=1 results.
func readUpMonKeyList(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession) ([]upMonRemoteKey, error) {
	data, err := readUpMonKeyPage(ctx, cfg, session, 1)
	if err != nil {
		return nil, err
	}
	page := 1
	if data.Total == nil {
		first, firstErr := readUpMonKeyPage(ctx, cfg, session, 0)
		switch {
		case firstErr == nil && first.Total != nil:
			return nil, newUpMonError(UpMonErrInvalidResponse, 0, "inconsistent key pagination format")
		case firstErr == nil && len(first.Items) != 0:
			page, data = 0, first
		case firstErr != nil && firstErr.Status != http.StatusBadRequest && firstErr.Status != http.StatusNotFound && firstErr.Status != http.StatusUnprocessableEntity:
			return nil, firstErr
		}
	}
	items := []upMonRemoteKey{}
	seen := map[int64]bool{}
	total := data.Total
	for count := 0; count < upMonMaxKeyPages; count++ {
		if (total == nil) != (data.Total == nil) || (total != nil && (*data.Total != *total || (data.Page != 0 && data.Page != page))) {
			break
		}
		if len(data.Items) > upMonKeyPageSize {
			break
		}
		for _, item := range data.Items {
			if item.ID <= 0 || seen[item.ID] {
				return nil, newUpMonError(UpMonErrInvalidResponse, 0, "invalid or repeated key identity")
			}
			seen[item.ID] = true
			items = append(items, item)
		}
		if total == nil {
			// A server can cap key pages below the requested page size. A
			// short page alone cannot prove that the remaining keys are gone.
			if len(data.Items) == 0 {
				return items, nil
			}
		} else {
			if len(items) == *total {
				return items, nil
			}
			if len(data.Items) == 0 || len(items) > *total {
				break
			}
		}
		if count+1 < upMonMaxKeyPages {
			page++
			data, err = readUpMonKeyPage(ctx, cfg, session, page)
			if err != nil {
				return nil, err
			}
		}
	}
	return nil, newUpMonError(UpMonErrInvalidResponse, 0, "incomplete key list")
}

const (
	upMonMaxKeyPages = 50
	upMonKeyPageSize = 100
)

func readUpMonKeyPage(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession, page int) (*upMonKeyPage, *UpMonError) {
	params := url.Values{"page_size": {strconv.Itoa(upMonKeyPageSize)}}
	client, site := upMonHTTPClient(cfg), cfg.siteURL()
	var raw []byte
	var err *UpMonError
	if cfg.Type == UpMonTypeNewAPI {
		params.Set("p", strconv.Itoa(page))
		params.Set("size", strconv.Itoa(upMonKeyPageSize))
		raw, err = upMonNewAPIGetJSON(ctx, client, site, "/api/token/?"+params.Encode(), session)
	} else {
		params.Set("page", strconv.Itoa(page))
		params.Set("sort_by", "created_at")
		params.Set("sort_order", "desc")
		raw, err = upMonSub2Get(ctx, client, site, "/api/v1/keys?"+params.Encode(), session)
	}
	if err != nil {
		return nil, err
	}
	var data upMonKeyPage
	if raw = bytes.TrimSpace(raw); len(raw) > 0 && raw[0] == '[' && cfg.Type == UpMonTypeNewAPI {
		if json.Unmarshal(raw, &data.Items) == nil {
			return &data, nil
		}
	} else if json.Unmarshal(raw, &data) == nil && data.Items != nil && data.Total != nil && *data.Total >= 0 {
		return &data, nil
	}
	return nil, newUpMonError(UpMonErrInvalidResponse, 0, "invalid key list page")
}

func (item upMonRemoteKey) reference(channelType UpMonChannelType) UpMonKeyReference {
	status := "removed"
	if raw := string(item.Status); raw == "1" || raw == "\"1\"" || raw == "\"active\"" {
		status = "active"
	}
	mask := fmt.Sprintf("*** (#%d)", item.ID)
	if key := []rune(strings.TrimSpace(item.Key)); len(key) > 12 {
		mask = "***" + string(key[len(key)-4:])
	}
	groupKey := ""
	if channelType == UpMonTypeSub2API {
		groupID := item.GroupID
		if groupID <= 0 {
			var group struct{ ID int64 }
			if json.Unmarshal(item.Group, &group) == nil {
				groupID = group.ID
			}
		}
		if groupID > 0 {
			groupKey = fmt.Sprintf("rid:%d", groupID)
		}
	}
	var group string
	if channelType == UpMonTypeNewAPI && json.Unmarshal(item.Group, &group) == nil && strings.TrimSpace(group) != "" {
		groupKey = "name:" + strings.TrimSpace(group)
	}
	return UpMonKeyReference{ID: item.ID, GroupKey: groupKey, Name: item.Name, MaskedRef: mask, Status: status}
}

func inheritUpMonKeyGroups(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession, refs []UpMonKeyReference) {
	if cfg.Type != UpMonTypeNewAPI || len(refs) == 0 {
		return
	}
	key := newUpMonReadKey(upMonHTTPClient(cfg), cfg.siteURL()+"/api/user/self", session)
	applyUpMonNewAPIAccountGroup(refs, upMonObservedRead(ctx, key))
}

func applyUpMonNewAPIAccountGroup(refs []UpMonKeyReference, data []byte) bool {
	var account struct {
		ID    json.RawMessage `json:"id"`
		Group string          `json:"group"`
	}
	if json.Unmarshal(data, &account) != nil || upMonUserID(account.ID) == "" {
		return false
	}
	group := strings.TrimSpace(account.Group)
	if group == "" {
		return true
	}
	for i := range refs {
		if refs[i].GroupKey == "" {
			refs[i].GroupKey = "name:" + group
		}
	}
	return true
}

// UpMonKeyDebit 某个远端 Key 在明确口径下的实扣金额（actual_cost）。
type UpMonKeyDebit struct {
	RemoteKeyID   int64
	Scope         UpMonKeyUsageScope
	StartDate     string // YYYY-MM-DD（含）
	EndDate       string // YYYY-MM-DD（含）
	Timezone      string
	Currency      string
	Amount        *float64 // nil = 无数据/被拒，Reason 说明原因；真实 0 必须为非 nil 的 0
	Reason        string
	AmountDecimal *decimal.Decimal     `json:"-"`
	RawAmount     *decimal.Decimal     `json:"-"`
	Conversion    *UpMonCostConversion `json:"-"`
	TokenName     string               `json:"-"`
	Unverified    bool                 `json:"-"` // Refresh debit in Sub2API wallet units without a verified multiplier.
	// Cumulative 标明 Amount 是否为全历史累计；滚动窗口与指定区间均为 false，
	// 严禁把批量接口 total_actual_cost（最近 30 天滚动窗）标成累计。
	Cumulative bool
	// WindowLabel 是人类可读口径名，随结果一起落库/展示。
	WindowLabel string
	// Note 记录边界口径说明（例如 today 使用上游服务端时区、非请求时区）。
	Note string
}

// UpMonKeyDailyPoint 逐 Key 自然日实扣点（日期按请求时区）。
type UpMonKeyDailyPoint struct {
	Date        string
	Requests    int64
	TotalTokens int64
	Cost        float64 // 标准计费
	ActualCost  float64 // 实际扣除
}

// UpMonConnector 是远端站点读取器的最小接口。
type UpMonConnector interface {
	Type() UpMonChannelType
	Login(ctx context.Context, cfg *UpMonChannelConfig) (*UpMonSession, error)
	CheckAuth(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession) error
	RefreshSession(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession) (*UpMonSession, error)
	GetBalance(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession) (*UpMonBalanceResult, error)
	GetCosts(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession) (*UpMonCostResult, error)
	GetGroupRates(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession, prev *UpMonOverrideSnapshot) (*UpMonGroupRatesResult, error)
	GetAnnouncements(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession) ([]UpMonAnnouncement, error)
	GetSubscriptionUsage(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession) ([]UpMonSubscriptionUsage, error)
	// GetKeyDebit 取指定远端 Key 在明确区间/口径的实扣；不支持或无法核实时 Amount 为 nil 并给 Reason。
	// Sub2API 返回原始额度，刷新器将其换算后写入日表。
	GetKeyDebit(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession, remoteKeyID int64, startDate, endDate, timezone string) (*UpMonKeyDebit, error)
	// GetKeyDaily 取指定远端 Key 的逐自然日实扣点；站点不支持时返回 ErrUnavailable。
	GetKeyDaily(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession, remoteKeyID int64, days int, timezone string) ([]UpMonKeyDailyPoint, error)
	// GetKeysRolling30d 取批量接口对一组远端 Key 的 today/total 实扣。
	// 返回项的 Scope 固定为 UpMonKeyScopeRolling30d（最近 30 天滚动窗，非全历史累计）；
	// 站点无此能力时返回 ErrUnavailable。
	GetKeysRolling30d(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession, remoteKeyIDs []int64, timezone string) ([]*UpMonKeyDebit, error)
}

// UpMonConnectorFor 按渠道类型返回连接器（无持久化依赖，便于单测与复用）。
func UpMonConnectorFor(channelType UpMonChannelType) (UpMonConnector, error) {
	switch channelType {
	case UpMonTypeSub2API:
		return &upMonSub2APIConnector{}, nil
	case UpMonTypeNewAPI:
		return &upMonNewAPIConnector{}, nil
	default:
		return nil, newUpMonError(UpMonErrUnavailable, 0, "unsupported upstream monitor channel type: "+string(channelType))
	}
}
