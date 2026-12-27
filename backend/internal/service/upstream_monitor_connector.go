package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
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
	ID                     uint
	Type                   UpMonChannelType
	SiteURL                string
	Username               string
	Password               string
	CredentialMode         string
	LoginExtraParams       map[string]any
	TurnstileToken         string
	RechargeMultiplier     *float64
	RechargeMultiplierMode string
	// Timezone 是渠道声明的业务时区名（IANA）；为空表示按上游默认/站点时区。
	Timezone    string
	BusinessDay string // A refresh pins the same natural day for channel and key reads.
	// HTTPClient 允许测试注入；生产为空时由连接器按默认超时构造。
	HTTPClient *http.Client
	// Now 允许测试固定时间；为空时使用 time.Now。
	Now func() time.Time
}

// A supplied access token is validated by the account endpoint. Never send it
// to the password login endpoint or exchange it for a persistent session.
func (c *UpMonChannelConfig) checkToken(ctx context.Context, conn UpMonConnector) (*UpMonSession, error) {
	session := &UpMonSession{AccessToken: strings.TrimSpace(c.Password)}
	if c.Type == UpMonTypeNewAPI {
		session.UserID = c.Username
	}
	if err := conn.CheckAuth(ctx, c, session); err != nil {
		return nil, err
	}
	return session, nil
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
	return strings.TrimRight(strings.TrimSpace(c.SiteURL), "/")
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
	return &UpMonError{Kind: UpMonErrUnknown, Message: upMonSanitizeMessage(err.Error())}
}

// Persist only stable status information. A provider may echo the submitted
// password, session or API key anywhere in an otherwise valid error envelope.
func upMonPublicError(err error) string {
	e := UpMonErrorOf(err)
	if e == nil {
		return ""
	}
	safe := &UpMonError{Kind: e.Kind, Status: e.Status}
	if e.Kind == UpMonErrNetwork && strings.Contains(e.Message, context.DeadlineExceeded.Error()) {
		safe.Message = context.DeadlineExceeded.Error()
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
	kind := UpMonErrorKindOf(err)
	return kind == UpMonErrLoginFailed || kind == UpMonErrTwoFactorRequired ||
		kind == UpMonErrCaptchaRequired || kind == UpMonErrSessionInvalid
}

// upMonTransportError 归类传输层错误：ctx 取消/超时归 network 并保留原文，
// 其余一律 network —— 绝不把网络/取消错误写成登录失败或上游 5xx。
func upMonTransportError(ctx context.Context, prefix string, err error) *UpMonError {
	if ctx != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return newUpMonError(UpMonErrNetwork, 0, prefix+"request canceled: "+ctxErr.Error())
		}
	}
	if err == nil {
		return newUpMonError(UpMonErrNetwork, 0, prefix+"unknown transport error")
	}
	return newUpMonError(UpMonErrNetwork, 0, prefix+err.Error())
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

// UpMonSummarizeHTTPErrorBody 从错误响应体提取一段可读原因（不超过 300 rune），
// 绝不包含请求凭据。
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

// upMonIsAuthText 判断错误文案是否明确属于凭据/鉴权（密码、账号、令牌、会话、登录被拒）。
// 只在登录/刷新端点上使用，用于把「明确鉴权文案」与普通 4xx 区分开。
func upMonIsAuthText(msg string) bool {
	lower := strings.ToLower(msg)
	if lower == "" {
		return false
	}
	for _, token := range []string{
		"password", "credential", "unauthorized", "invalid token", "refresh token",
		"session", "login", "forbidden", "not logged in",
		"密码", "账号", "登录", "凭证", "令牌", "无权", "未授权",
	} {
		if strings.Contains(lower, token) {
			return true
		}
	}
	return false
}

// upMonAuthStageStatusError 是登录/刷新端点的 HTTP 状态归类：
// 429 限流、5xx 上游故障原样保留，绝不改写成登录失败或鉴权失效；
// 仅 401/403 或响应体含明确凭据/令牌/鉴权文案时才归 authKind。
func upMonAuthStageStatusError(status int, body []byte, authKind UpMonErrorKind) *UpMonError {
	msg := UpMonSummarizeHTTPErrorBody(body)
	switch {
	case status == http.StatusTooManyRequests:
		return newUpMonError(UpMonErrRateLimited, status, msg)
	case status >= 500:
		return newUpMonError(UpMonErrUpstream5xx, status, msg)
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return newUpMonError(authKind, status, msg)
	}
	if upMonIsAuthText(msg) {
		return newUpMonError(authKind, status, msg)
	}
	return newUpMonError(UpMonErrUnknown, status, msg)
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

func upMonHTTPStatusError(status int, body []byte) *UpMonError {
	return newUpMonError(upMonStatusKind(status), status, UpMonSummarizeHTTPErrorBody(body))
}

// UpMonBalanceResult 余额分项。Balance 为 nil 表示该项暂无可用数值（Reason 给原因），
// 0 是真实余额，两者严格区分。
type UpMonBalanceResult struct {
	Balance   *float64
	Currency  string
	SampledAt time.Time
	Reason    string
}

// UpMonCostResult 渠道级（账号面板）消费分项。TodayCost/TotalCost 为 nil 时 Reason 说明原因。
type UpMonCostResult struct {
	TodayCost   *float64
	TotalCost   *float64
	TodayReason string
	TotalReason string
	Currency    string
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

// Use upstream-ops ListAPIKeys pagination, keeping only the fields needed to
// identify a key for binding. An incomplete page set cannot prove a removal.
func readUpMonKeyReferences(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession) ([]UpMonKeyReference, error) {
	client := upMonHTTPClient(cfg)
	items := []UpMonKeyReference{}
	seen := map[int64]bool{}
	for page := 1; page <= upMonNewAPIMaxTokenPages; page++ {
		params := url.Values{}
		params.Set("page_size", strconv.Itoa(upMonNewAPITokenPageSize))
		var raw []byte
		var err *UpMonError
		if cfg.Type == UpMonTypeNewAPI {
			params.Set("p", strconv.Itoa(page))
			params.Set("size", strconv.Itoa(upMonNewAPITokenPageSize))
			raw, err = upMonNewAPIGetJSON(ctx, client, cfg.siteURL(), "/api/token/?"+params.Encode(), session)
		} else {
			params.Set("page", strconv.Itoa(page))
			params.Set("sort_by", "created_at")
			params.Set("sort_order", "desc")
			raw, err = upMonSub2Get(ctx, client, cfg.siteURL(), "/api/v1/keys?"+params.Encode(), session)
		}
		if err != nil {
			return nil, err
		}
		var data struct {
			Items []struct {
				ID      int64
				Name    string
				Key     string
				GroupID int64 `json:"group_id"`
				Group   json.RawMessage
				Status  json.RawMessage
			}
			Total *int
		}
		// NewAPI also serves classic bare-array pages (gc320-ref-kiss,
		// decodeNewAPITokenListData). A null or malformed payload is not a list.
		if json.Unmarshal(raw, &data) != nil && cfg.Type == UpMonTypeNewAPI {
			if json.Unmarshal(raw, &data.Items) != nil {
				return nil, newUpMonError(UpMonErrInvalidResponse, 0, "invalid key list")
			}
		}
		if data.Items == nil || (data.Total == nil && cfg.Type != UpMonTypeNewAPI) {
			return nil, newUpMonError(UpMonErrInvalidResponse, 0, "incomplete key list")
		}
		for _, item := range data.Items {
			if item.ID <= 0 || seen[item.ID] {
				return nil, newUpMonError(UpMonErrInvalidResponse, 0, "invalid key identity")
			}
			seen[item.ID] = true
			status := "removed"
			if string(item.Status) == "1" || string(item.Status) == "\"active\"" {
				status = "active"
			}
			mask := fmt.Sprintf("*** (#%d)", item.ID)
			if key := []rune(strings.TrimSpace(item.Key)); len(key) > 12 {
				mask = "***" + string(key[len(key)-4:])
			}
			groupKey := ""
			if cfg.Type == UpMonTypeSub2API && item.GroupID > 0 {
				groupKey = fmt.Sprintf("rid:%d", item.GroupID)
			}
			var group string
			if cfg.Type == UpMonTypeNewAPI && json.Unmarshal(item.Group, &group) == nil && strings.TrimSpace(group) != "" {
				groupKey = "name:" + strings.TrimSpace(group)
			}
			items = append(items, UpMonKeyReference{ID: item.ID, GroupKey: groupKey, Name: item.Name, MaskedRef: mask, Status: status})
		}
		if data.Total == nil {
			if len(data.Items) < upMonNewAPITokenPageSize {
				return items, nil
			}
			continue
		}
		if len(items) == *data.Total {
			return items, nil
		}
		if len(data.Items) == 0 || len(items) > *data.Total {
			break
		}
	}
	return nil, newUpMonError(UpMonErrInvalidResponse, 0, "incomplete key list")
}

// UpMonKeyDebit 某个远端 Key 在明确口径下的实扣金额（actual_cost）。
type UpMonKeyDebit struct {
	RemoteKeyID int64
	Scope       UpMonKeyUsageScope
	StartDate   string // YYYY-MM-DD（含）
	EndDate     string // YYYY-MM-DD（含）
	Timezone    string
	Currency    string
	Amount      *float64 // nil = 无数据/被拒，Reason 说明原因；真实 0 必须为非 nil 的 0
	Reason      string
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
