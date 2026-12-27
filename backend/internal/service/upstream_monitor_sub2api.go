package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// upMonSub2APIConnector 读取 Sub2API 风格上游站点（0.3.19 生产代码已核实的接口）。
type upMonSub2APIConnector struct{}

func (c *upMonSub2APIConnector) Type() UpMonChannelType { return UpMonTypeSub2API }

const (
	upMonDefaultHTTPTimeout = 30 * time.Second
	upMonDefaultUA          = "GloryCode-UpstreamMonitor/0.3.20"
	upMonMaxResponseBytes   = 4 * 1024 * 1024
)

func upMonHTTPClient(cfg *UpMonChannelConfig) *http.Client {
	if cfg != nil && cfg.HTTPClient != nil {
		return cfg.HTTPClient
	}
	return &http.Client{Timeout: upMonDefaultHTTPTimeout}
}

// upMonSub2Envelope 是 Sub2API 统一响应壳 {code, message, reason, metadata, data}，code 0 = 成功。
type upMonSub2Envelope struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Reason  string          `json:"reason"`
	Data    json.RawMessage `json:"data"`
}

func upMonSub2DecodeEnvelope(body []byte) (*upMonSub2Envelope, *UpMonError) {
	var env upMonSub2Envelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, newUpMonError(UpMonErrInvalidResponse, 0, "sub2api response is not a JSON envelope: "+err.Error())
	}
	if env.Code != 0 {
		msg := env.Message
		if msg == "" {
			msg = env.Reason
		}
		if msg == "" {
			msg = "upstream code " + strconv.Itoa(env.Code)
		}
		kind := UpMonErrUnknown
		switch {
		case env.Code == http.StatusUnauthorized:
			kind = UpMonErrSessionInvalid
		case env.Code == http.StatusForbidden:
			kind = UpMonErrForbidden
		case env.Code == http.StatusNotFound:
			kind = UpMonErrNotFound
		case env.Code == http.StatusTooManyRequests:
			kind = UpMonErrRateLimited
		case env.Code >= 500:
			kind = UpMonErrUpstream5xx
		}
		return nil, newUpMonError(kind, 0, msg)
	}
	return &env, nil
}

// upMonDoJSON 执行一次 HTTP 请求并按需解析响应壳。返回 data 字段（JSON）。
// ctx 下发到 http.NewRequestWithContext，取消/超时立即中断在途请求。
// 日志/错误中绝不拼接请求头或密码。
func upMonDoJSON(ctx context.Context, httpClient *http.Client, method, rawURL string, headers map[string]string, body any) ([]byte, *UpMonError) {
	if err := upMonCtxErr(ctx); err != nil {
		return nil, err
	}
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, newUpMonError(UpMonErrUnknown, 0, "encode request: "+err.Error())
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, reader)
	if err != nil {
		return nil, newUpMonError(UpMonErrUnknown, 0, "build request: "+err.Error())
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
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, upMonTransportError(ctx, "", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, upMonMaxResponseBytes))
		_ = resp.Body.Close()
	}()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, upMonMaxResponseBytes))
	if readErr != nil {
		return nil, upMonTransportError(ctx, "read response: ", readErr)
	}
	if resp.StatusCode >= 400 {
		// 非 2xx：以 HTTP 状态归类，文案取上游 message/error 字段（可读但不含凭据）。
		return nil, upMonHTTPStatusError(resp.StatusCode, raw)
	}
	return raw, nil
}

// upMonCtxErr 在发请求前先查 ctx，已取消立即返回 network 类错误（不发请求）。
func upMonCtxErr(ctx context.Context) *UpMonError {
	if ctx == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return newUpMonError(UpMonErrNetwork, 0, "request canceled before send: "+err.Error())
	}
	return nil
}

func upMonSub2Get(ctx context.Context, httpClient *http.Client, site, path string, session *UpMonSession) ([]byte, *UpMonError) {
	headers := map[string]string{}
	if session != nil && strings.TrimSpace(session.AccessToken) != "" {
		headers["Authorization"] = "Bearer " + session.AccessToken
	}
	raw, err := upMonDoJSON(ctx, httpClient, http.MethodGet, site+path, headers, nil)
	if err != nil {
		return nil, err
	}
	env, envErr := upMonSub2DecodeEnvelope(raw)
	if envErr != nil {
		return nil, envErr
	}
	return env.Data, nil
}

func upMonSub2Post(ctx context.Context, httpClient *http.Client, site, path string, session *UpMonSession, body any) ([]byte, *UpMonError) {
	headers := map[string]string{}
	if session != nil && strings.TrimSpace(session.AccessToken) != "" {
		headers["Authorization"] = "Bearer " + session.AccessToken
	}
	raw, err := upMonDoJSON(ctx, httpClient, http.MethodPost, site+path, headers, body)
	if err != nil {
		return nil, err
	}
	env, envErr := upMonSub2DecodeEnvelope(raw)
	if envErr != nil {
		return nil, envErr
	}
	return env.Data, nil
}

func (c *upMonSub2APIConnector) Login(ctx context.Context, cfg *UpMonChannelConfig) (*UpMonSession, error) {
	if cfg.CredentialMode == "token" {
		return cfg.checkToken(ctx, c)
	}
	site := cfg.siteURL()
	body := map[string]any{
		"email":    cfg.Username,
		"password": cfg.Password,
	}
	for k, v := range cfg.LoginExtraParams {
		body[k] = v
	}
	if cfg.TurnstileToken != "" {
		body["turnstile_token"] = cfg.TurnstileToken
	}
	httpClient := upMonHTTPClient(cfg)
	raw, err := upMonDoJSON(ctx, httpClient, http.MethodPost, site+"/api/v1/auth/login", nil, body)
	if err != nil {
		// 429/5xx/network 原样保留；仅 401/403 或明确凭据文案归 login_failed。
		switch err.Kind {
		case UpMonErrNetwork, UpMonErrRateLimited, UpMonErrUpstream5xx:
			return nil, err
		}
		if err.Status >= 400 || err.Kind == UpMonErrUnknown {
			return nil, upMonAuthStageStatusError(err.Status, []byte(err.Message), UpMonErrLoginFailed)
		}
		return nil, err
	}
	env, envErr := upMonSub2DecodeEnvelope(raw)
	if envErr != nil {
		// 2xx 但业务壳 code!=0：按壳里真实类别归类，限流/5xx 不得改写成登录失败。
		switch envErr.Kind {
		case UpMonErrRateLimited, UpMonErrUpstream5xx, UpMonErrNetwork, UpMonErrInvalidResponse:
			return nil, envErr
		}
		lower := strings.ToLower(envErr.Message)
		if strings.Contains(lower, "turnstile") || strings.Contains(lower, "captcha") || strings.Contains(lower, "验证码") {
			return nil, newUpMonError(UpMonErrCaptchaRequired, 0, envErr.Message)
		}
		if strings.Contains(lower, "2fa") || strings.Contains(lower, "two-factor") || strings.Contains(lower, "两步") {
			return nil, newUpMonError(UpMonErrTwoFactorRequired, 0, envErr.Message)
		}
		return nil, newUpMonError(UpMonErrLoginFailed, 0, envErr.Message)
	}
	var data struct {
		Requires2FA  bool   `json:"requires_2fa"`
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(env.Data, &data); err != nil {
		return nil, newUpMonError(UpMonErrInvalidResponse, 0, "sub2api login data decode: "+err.Error())
	}
	if data.Requires2FA {
		return nil, newUpMonError(UpMonErrTwoFactorRequired, 0, "sub2api account requires 2FA")
	}
	if strings.TrimSpace(data.AccessToken) == "" {
		return nil, newUpMonError(UpMonErrLoginFailed, 0, "sub2api login returned empty access_token")
	}
	now := cfg.now()
	expires := now.Add(time.Duration(data.ExpiresIn) * time.Second)
	if data.ExpiresIn <= 0 {
		expires = now.Add(time.Hour)
	}
	return &UpMonSession{
		AccessToken:  data.AccessToken,
		RefreshToken: data.RefreshToken,
		ExpiresAt:    expires,
	}, nil
}

func (c *upMonSub2APIConnector) RefreshSession(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession) (*UpMonSession, error) {
	if session == nil || strings.TrimSpace(session.RefreshToken) == "" {
		return nil, newUpMonError(UpMonErrSessionInvalid, 0, "sub2api refresh: missing refresh_token")
	}
	httpClient := upMonHTTPClient(cfg)
	raw, err := upMonDoJSON(ctx, httpClient, http.MethodPost, cfg.siteURL()+"/api/v1/auth/refresh", nil, map[string]any{
		"refresh_token": session.RefreshToken,
	})
	if err != nil {
		if err.Kind == UpMonErrSessionInvalid || err.Kind == UpMonErrForbidden {
			return nil, newUpMonError(UpMonErrSessionInvalid, err.Status, err.Message)
		}
		return nil, err
	}
	env, envErr := upMonSub2DecodeEnvelope(raw)
	if envErr != nil {
		// 2xx 但响应体不可解析：是上游响应异常，不是会话失效。
		return nil, newUpMonError(UpMonErrInvalidResponse, 0, "sub2api refresh envelope: "+envErr.Message)
	}
	var data struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(env.Data, &data); err != nil {
		return nil, newUpMonError(UpMonErrInvalidResponse, 0, "sub2api refresh data decode: "+err.Error())
	}
	if strings.TrimSpace(data.AccessToken) == "" {
		return nil, newUpMonError(UpMonErrSessionInvalid, 0, "sub2api refresh returned empty access_token")
	}
	now := cfg.now()
	expires := now.Add(time.Duration(data.ExpiresIn) * time.Second)
	if data.ExpiresIn <= 0 {
		expires = now.Add(time.Hour)
	}
	refreshed := *session
	refreshed.AccessToken = data.AccessToken
	if data.RefreshToken != "" {
		refreshed.RefreshToken = data.RefreshToken
	}
	refreshed.ExpiresAt = expires
	return &refreshed, nil
}

func (c *upMonSub2APIConnector) CheckAuth(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession) error {
	if session == nil || strings.TrimSpace(session.AccessToken) == "" {
		return newUpMonError(UpMonErrSessionInvalid, 0, "missing sub2api access_token")
	}
	if _, err := upMonSub2Get(ctx, upMonHTTPClient(cfg), cfg.siteURL(), "/api/v1/auth/me", session); err != nil {
		return err
	}
	return nil
}

// upMonSub2Me 对应 GET /api/v1/auth/me 的 data（response.Success 直接输出 dto.User + run_mode）。
type upMonSub2Me struct {
	ID      int64   `json:"id"`
	Email   string  `json:"email"`
	Role    string  `json:"role"`
	Status  string  `json:"status"`
	Balance float64 `json:"balance"`
}

func (c *upMonSub2APIConnector) fetchMe(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession) (*upMonSub2Me, *UpMonError) {
	data, err := upMonSub2Get(ctx, upMonHTTPClient(cfg), cfg.siteURL(), "/api/v1/auth/me", session)
	if err != nil {
		return nil, err
	}
	var me upMonSub2Me
	if err := json.Unmarshal(data, &me); err != nil {
		return nil, newUpMonError(UpMonErrInvalidResponse, 0, "sub2api me decode: "+err.Error())
	}
	// 缺字段判定：用户体必须至少带 id 或 email，否则不是合法的 /auth/me 载荷。
	if me.ID == 0 && strings.TrimSpace(me.Email) == "" {
		return nil, newUpMonError(UpMonErrMissingField, 0, "sub2api me response missing user fields")
	}
	return &me, nil
}

func (c *upMonSub2APIConnector) rechargeMultiplier(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession) *float64 {
	if cfg.RechargeMultiplier != nil && *cfg.RechargeMultiplier > 0 {
		return cfg.RechargeMultiplier
	}
	data, err := upMonSub2Get(ctx, upMonHTTPClient(cfg), cfg.siteURL(), "/api/v1/payment/checkout-info", session)
	if err != nil {
		return nil
	}
	var raw struct {
		BalanceRechargeMultiplier float64 `json:"balance_recharge_multiplier"`
	}
	if err := json.Unmarshal(data, &raw); err != nil || raw.BalanceRechargeMultiplier <= 0 {
		return nil
	}
	return &raw.BalanceRechargeMultiplier
}

func (c *upMonSub2APIConnector) GetBalance(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession) (*UpMonBalanceResult, error) {
	me, err := c.fetchMe(ctx, cfg, session)
	if err != nil {
		return nil, err
	}
	multiplier := c.rechargeMultiplier(ctx, cfg, session)
	balance := UpMonApplyRechargeMultiplier(me.Balance, multiplier, cfg.RechargeMultiplierMode)
	res := &UpMonBalanceResult{
		Balance:   &balance,
		Currency:  "USD",
		SampledAt: cfg.now(),
	}
	return res, nil
}

func (c *upMonSub2APIConnector) GetCosts(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession) (*UpMonCostResult, error) {
	data, err := upMonSub2Get(ctx, upMonHTTPClient(cfg), cfg.siteURL(), "/api/v1/usage/dashboard/stats", session)
	if err != nil {
		return nil, err
	}
	// 字段存在性单独核：缺 today_actual_cost / total_actual_cost 键时不得当成 0。
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, newUpMonError(UpMonErrInvalidResponse, 0, "sub2api dashboard stats decode: "+err.Error())
	}
	res := &UpMonCostResult{Currency: "USD"}
	multiplier := c.rechargeMultiplier(ctx, cfg, session)

	readNum := func(key string) (*float64, string) {
		value, ok := raw[key]
		if !ok || string(bytes.TrimSpace(value)) == "null" {
			return nil, "sub2api dashboard stats missing field: " + key
		}
		var v float64
		if err := json.Unmarshal(value, &v); err != nil {
			return nil, "sub2api dashboard stats field " + key + " is not a number"
		}
		converted := UpMonApplyRechargeMultiplier(v, multiplier, cfg.RechargeMultiplierMode)
		return &converted, ""
	}
	res.TotalCost, res.TotalReason = readNum("total_actual_cost")
	if cfg.BusinessDay == "" {
		res.TodayCost, res.TodayReason = readNum("today_actual_cost")
		return res, nil
	}
	// The dashboard's today follows the provider's timezone. Only a bounded
	// response can be recorded as spending on the channel's business day.
	q := url.Values{"start_date": {cfg.BusinessDay}, "end_date": {cfg.BusinessDay}, "timezone": {cfg.Timezone}}
	daily, dayErr := upMonSub2Get(ctx, upMonHTTPClient(cfg), cfg.siteURL(), "/api/v1/usage/stats?"+q.Encode(), session)
	if dayErr != nil {
		if UpMonIsLoginFailure(dayErr) {
			return nil, dayErr
		}
		res.TodayReason = upMonPublicError(dayErr)
		return res, nil
	}
	var day struct {
		Total *float64 `json:"total_actual_cost"`
	}
	if json.Unmarshal(daily, &day) != nil || day.Total == nil {
		res.TodayReason = "sub2api daily usage stats missing total_actual_cost"
		return res, nil
	}
	amount := UpMonApplyRechargeMultiplier(*day.Total, multiplier, cfg.RechargeMultiplierMode)
	res.TodayCost = &amount
	return res, nil
}

// upMonSub2AvailableGroup 对应 GET /api/v1/groups/available 的 dto.Group 子集。
type upMonSub2AvailableGroup struct {
	ID             int64   `json:"id"`
	Name           string  `json:"name"`
	Description    string  `json:"description"`
	Platform       string  `json:"platform"`
	RateMultiplier float64 `json:"rate_multiplier"`
	Status         string  `json:"status"`
}

// GetGroupRates 读取 /groups/available 与 /groups/rates 个人覆盖。
// 覆盖接口失败（超时、5xx、无权限、响应不可解析）时保留 prev 中最后可信覆盖并标
// retained_after_failure；只有成功返回的空映射（例如 {}）才清空覆盖。
func (c *upMonSub2APIConnector) GetGroupRates(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession, prev *UpMonOverrideSnapshot) (*UpMonGroupRatesResult, error) {
	httpClient := upMonHTTPClient(cfg)
	availRaw, availErr := upMonSub2Get(ctx, httpClient, cfg.siteURL(), "/api/v1/groups/available", session)
	if availErr != nil {
		return nil, availErr
	}
	var available []upMonSub2AvailableGroup
	if err := json.Unmarshal(availRaw, &available); err != nil || available == nil {
		return nil, newUpMonError(UpMonErrInvalidResponse, 0, "sub2api group list missing")
	}

	result := &UpMonGroupRatesResult{}
	overrides := map[int64]float64{}
	ratesRaw, ratesErr := upMonSub2Get(ctx, httpClient, cfg.siteURL(), "/api/v1/groups/rates", session)
	if ratesErr == nil {
		var rawOverrides map[string]float64
		if err := json.Unmarshal(ratesRaw, &rawOverrides); err != nil {
			ratesErr = newUpMonError(UpMonErrInvalidResponse, 0, "sub2api groups rates decode: "+err.Error())
		} else {
			for k, v := range rawOverrides {
				id, parseErr := strconv.ParseInt(strings.TrimSpace(k), 10, 64)
				if parseErr != nil {
					// 无法映射到分组 ID 的键不能盲用；记下原因但不清空其它可信项。
					continue
				}
				overrides[id] = v
			}
		}
	}

	now := cfg.now()
	switch {
	case ratesErr == nil && len(overrides) > 0:
		result.OverrideState = UpMonOverrideFresh
		result.TrustedOverride = &UpMonOverrideSnapshot{Overrides: overrides, TrustedAt: now, ChannelID: cfg.ID}
	case ratesErr == nil && len(overrides) == 0:
		// 成功且空覆盖：这是可信的空，清空上次覆盖。
		result.OverrideState = UpMonOverrideFreshEmpty
		result.TrustedOverride = &UpMonOverrideSnapshot{Overrides: map[int64]float64{}, TrustedAt: now, ChannelID: cfg.ID}
	case prev != nil && prev.Overrides != nil:
		result.OverrideState = UpMonOverrideRetainedAfterFailure
		result.OverrideError = upMonPublicError(ratesErr)
		result.OverrideKind = ratesErr.Kind
		result.TrustedOverride = prev.clone()
	default:
		result.OverrideState = UpMonOverrideUnknownNoPrior
		result.OverrideError = upMonPublicError(ratesErr)
		result.OverrideKind = ratesErr.Kind
	}

	groups := make([]UpMonGroupRate, 0, len(available))
	for _, g := range available {
		base := g.RateMultiplier
		basePtr := &base
		item := UpMonGroupRate{
			RemoteGroupID: g.ID,
			Name:          g.Name,
			Description:   g.Description,
			BaseRate:      basePtr,
		}
		switch result.OverrideState {
		case UpMonOverrideFresh, UpMonOverrideRetainedAfterFailure:
			if v, ok := result.TrustedOverride.Overrides[g.ID]; ok {
				ov := v
				eff := v
				item.Override = &ov
				item.EffectiveRate = &eff
				if result.OverrideState == UpMonOverrideRetainedAfterFailure {
					item.RateSource = UpMonRateSourcePersonalRetained
					item.Reason = "个人覆盖接口本次失败，沿用上次可信个人覆盖: " + result.OverrideError
				} else {
					item.RateSource = UpMonRateSourcePersonalOverride
				}
			} else {
				eff := g.RateMultiplier
				item.EffectiveRate = &eff
				item.RateSource = UpMonRateSourceBaseDefault
			}
		case UpMonOverrideFreshEmpty:
			eff := g.RateMultiplier
			item.EffectiveRate = &eff
			item.RateSource = UpMonRateSourceBaseDefault
		default:
			// 无可信覆盖且无历史：不得把基准倍率冒充为已核实生效倍率。
			item.RateSource = UpMonRateSourceBaseOverrideUnknown
			item.Reason = "个人覆盖接口失败且无历史可信值: " + result.OverrideError
		}
		groups = append(groups, item)
	}
	result.Groups = groups
	return result, nil
}

func (c *upMonSub2APIConnector) GetAnnouncements(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession) ([]UpMonAnnouncement, error) {
	data, err := upMonSub2Get(ctx, upMonHTTPClient(cfg), cfg.siteURL(), "/api/v1/announcements", session)
	if err != nil {
		return nil, err
	}
	var raw []struct {
		ID         int64  `json:"id"`
		Title      string `json:"title"`
		Content    string `json:"content"`
		NotifyMode string `json:"notify_mode"`
		StartsAt   string `json:"starts_at"`
		CreatedAt  string `json:"created_at"`
		UpdatedAt  string `json:"updated_at"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, newUpMonError(UpMonErrInvalidResponse, 0, "sub2api announcements decode: "+err.Error())
	}
	out := make([]UpMonAnnouncement, 0, len(raw))
	for _, a := range raw {
		if a.ID == 0 && strings.TrimSpace(a.Title) == "" && strings.TrimSpace(a.Content) == "" {
			continue
		}
		published := upMonParseFlexibleTime(a.StartsAt)
		if published == nil {
			published = upMonParseFlexibleTime(a.CreatedAt)
		}
		updated := upMonParseFlexibleTime(a.UpdatedAt)
		key := strconv.FormatInt(a.ID, 10)
		if a.ID == 0 {
			key = upMonHashAnnouncementKey(a.Title, a.Content, a.CreatedAt, a.UpdatedAt)
		}
		out = append(out, UpMonAnnouncement{
			SourceKey:       key,
			Title:           strings.TrimSpace(a.Title),
			Content:         strings.TrimSpace(a.Content),
			Type:            strings.TrimSpace(a.NotifyMode),
			PublishedAt:     published,
			SourceUpdatedAt: updated,
		})
	}
	return out, nil
}

func upMonParseFlexibleTime(raw string) *time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02", "2006/01/02"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return &t
		}
	}
	return nil
}

// upMonHashAnnouncementKey 为无 ID 公告生成稳定键（sha256 前 16 字节十六进制）。
func upMonHashAnnouncementKey(parts ...string) string {
	return upMonSHA256Hex(strings.Join(parts, "\x1f"))[:32]
}

func upMonSHA256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// upMonSub2SubscriptionProgress 对应 GET /api/v1/subscriptions/progress 的 data 元素：
// {subscription:{...}, progress:{id,group_name,expires_at,expires_in_days,daily,weekly,monthly,status...}}
type upMonSub2UsageWindow struct {
	LimitUSD        float64    `json:"limit_usd"`
	UsedUSD         float64    `json:"used_usd"`
	RemainingUSD    float64    `json:"remaining_usd"`
	Percentage      float64    `json:"percentage"`
	WindowStart     *time.Time `json:"window_start"`
	ResetsAt        *time.Time `json:"resets_at"`
	ResetsInSeconds int64      `json:"resets_in_seconds"`
}

type upMonSub2SubscriptionProgressItem struct {
	Subscription struct {
		ID        int64      `json:"id"`
		GroupID   int64      `json:"group_id"`
		Status    string     `json:"status"`
		StartsAt  *time.Time `json:"starts_at"`
		ExpiresAt *time.Time `json:"expires_at"`
	} `json:"subscription"`
	Progress struct {
		ID            int64                 `json:"id"`
		GroupName     string                `json:"group_name"`
		ExpiresAt     *time.Time            `json:"expires_at"`
		ExpiresInDays int                   `json:"expires_in_days"`
		Status        string                `json:"status"`
		Daily         *upMonSub2UsageWindow `json:"daily"`
		Weekly        *upMonSub2UsageWindow `json:"weekly"`
		Monthly       *upMonSub2UsageWindow `json:"monthly"`
	} `json:"progress"`
	// 旧版本地展开字段
	ID            int64                 `json:"id"`
	GroupID       int64                 `json:"group_id"`
	Status        string                `json:"status"`
	StartsAt      *time.Time            `json:"starts_at"`
	ExpiresAt     *time.Time            `json:"expires_at"`
	GroupName     string                `json:"group_name"`
	ExpiresInDays int                   `json:"expires_in_days"`
	Daily         *upMonSub2UsageWindow `json:"daily"`
	Weekly        *upMonSub2UsageWindow `json:"weekly"`
	Monthly       *upMonSub2UsageWindow `json:"monthly"`
}

func upMonConvertSubscriptionWindow(w *upMonSub2UsageWindow) *UpMonSubscriptionWindow {
	if w == nil {
		return nil
	}
	return &UpMonSubscriptionWindow{
		LimitUSD:        w.LimitUSD,
		UsedUSD:         w.UsedUSD,
		RemainingUSD:    w.RemainingUSD,
		Percentage:      w.Percentage,
		WindowStart:     w.WindowStart,
		ResetsAt:        w.ResetsAt,
		ResetsInSeconds: w.ResetsInSeconds,
	}
}

func (c *upMonSub2APIConnector) GetSubscriptionUsage(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession) ([]UpMonSubscriptionUsage, error) {
	data, err := upMonSub2Get(ctx, upMonHTTPClient(cfg), cfg.siteURL(), "/api/v1/subscriptions/progress", session)
	if err != nil {
		return nil, err
	}
	var raw []upMonSub2SubscriptionProgressItem
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, newUpMonError(UpMonErrInvalidResponse, 0, "sub2api subscriptions progress decode: "+err.Error())
	}
	out := make([]UpMonSubscriptionUsage, 0, len(raw))
	for _, item := range raw {
		progress := item.Progress
		sub := item.Subscription
		id := progress.ID
		if id == 0 {
			id = sub.ID
		}
		if id == 0 {
			id = item.ID
		}
		groupID := sub.GroupID
		if groupID == 0 {
			groupID = item.GroupID
		}
		name := progress.GroupName
		if name == "" {
			name = item.GroupName
		}
		status := sub.Status
		if status == "" {
			status = progress.Status
		}
		if status == "" {
			status = item.Status
		}
		expiresAt := progress.ExpiresAt
		if expiresAt == nil {
			expiresAt = sub.ExpiresAt
		}
		if expiresAt == nil {
			expiresAt = item.ExpiresAt
		}
		startsAt := sub.StartsAt
		if startsAt == nil {
			startsAt = item.StartsAt
		}
		expiresIn := progress.ExpiresInDays
		if expiresIn == 0 {
			expiresIn = item.ExpiresInDays
		}
		daily := progress.Daily
		if daily == nil {
			daily = item.Daily
		}
		weekly := progress.Weekly
		if weekly == nil {
			weekly = item.Weekly
		}
		monthly := progress.Monthly
		if monthly == nil {
			monthly = item.Monthly
		}
		out = append(out, UpMonSubscriptionUsage{
			ID:            id,
			GroupID:       groupID,
			GroupName:     name,
			Status:        status,
			StartsAt:      startsAt,
			ExpiresAt:     expiresAt,
			ExpiresInDays: expiresIn,
			Daily:         upMonConvertSubscriptionWindow(daily),
			Weekly:        upMonConvertSubscriptionWindow(weekly),
			Monthly:       upMonConvertSubscriptionWindow(monthly),
		})
	}
	return out, nil
}

// GetKeyDebit 取单个远端 Key 在明确日期区间 [startDate, endDate] 的实际扣除（actual_cost）。
// 走 0.3.19 GET /api/v1/usage/stats?api_key_id=&start_date=&end_date=&timezone=，
// 返回壳 data 为 UsageStats（含 total_actual_cost）。权限/过滤/缺字段/范围不符一律
// 返回分项 nil + 原因（通过 UpMonKeyDebit.Amount=nil, Reason 填充）。
func (c *upMonSub2APIConnector) GetKeyDebit(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession, remoteKeyID int64, startDate, endDate, timezone string) (*UpMonKeyDebit, error) {
	out := &UpMonKeyDebit{
		RemoteKeyID: remoteKeyID,
		Scope:       UpMonKeyScopeRange,
		StartDate:   startDate,
		EndDate:     endDate,
		Timezone:    timezone,
		Currency:    "USD",
		Cumulative:  false,
		WindowLabel: "指定区间 " + startDate + ".." + endDate,
	}
	if remoteKeyID <= 0 {
		out.Reason = "remote key id is missing"
		return out, nil
	}
	if strings.TrimSpace(startDate) == "" || strings.TrimSpace(endDate) == "" {
		out.Reason = "start_date/end_date required for per-key range debit"
		return out, nil
	}
	if _, err := time.Parse("2006-01-02", startDate); err != nil {
		out.Reason = "invalid start_date (want YYYY-MM-DD)"
		return out, nil
	}
	if _, err := time.Parse("2006-01-02", endDate); err != nil {
		out.Reason = "invalid end_date (want YYYY-MM-DD)"
		return out, nil
	}
	if endDate < startDate {
		out.Reason = "end_date precedes start_date"
		return out, nil
	}
	query := url.Values{}
	query.Set("api_key_id", strconv.FormatInt(remoteKeyID, 10))
	query.Set("start_date", startDate)
	query.Set("end_date", endDate)
	if strings.TrimSpace(timezone) != "" {
		query.Set("timezone", timezone)
	}
	data, err := upMonSub2Get(ctx, upMonHTTPClient(cfg), cfg.siteURL(), "/api/v1/usage/stats?"+query.Encode(), session)
	if err != nil {
		switch err.Kind {
		case UpMonErrForbidden:
			out.Reason = "key filter rejected or not owned by monitoring account: " + err.Error()
		case UpMonErrSessionInvalid:
			out.Reason = "monitoring account not authorized: " + err.Error()
		case UpMonErrNetwork, UpMonErrRateLimited, UpMonErrUpstream5xx:
			return nil, err
		default:
			out.Reason = "upstream range stats rejected: " + err.Error()
		}
		return out, nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		out.Reason = "sub2api usage stats decode: " + err.Error()
		return out, nil
	}
	value, ok := raw["total_actual_cost"]
	if !ok || string(bytes.TrimSpace(value)) == "null" {
		out.Reason = "sub2api usage stats missing total_actual_cost"
		return out, nil
	}
	var total float64
	if err := json.Unmarshal(value, &total); err != nil {
		out.Reason = "sub2api usage stats total_actual_cost is not a number"
		return out, nil
	}
	out.Amount = &total
	return out, nil
}

// GetKeyDaily 取逐 Key 自然日实扣：GET /api/v1/user/api-keys/:id/usage/daily?days=&timezone=。
// 0.3.19 限制 days 1–90（越界 400），这里先在本地拒绝，不放大范围。
func (c *upMonSub2APIConnector) GetKeyDaily(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession, remoteKeyID int64, days int, timezone string) ([]UpMonKeyDailyPoint, error) {
	if remoteKeyID <= 0 {
		return nil, newUpMonError(UpMonErrMissingField, 0, "remote key id is missing")
	}
	if days <= 0 {
		days = 30
	}
	if days > 90 {
		return nil, newUpMonError(UpMonErrOutOfRange, 0, "days exceeds upstream maximum 90")
	}
	query := url.Values{}
	query.Set("days", strconv.Itoa(days))
	if strings.TrimSpace(timezone) != "" {
		query.Set("timezone", timezone)
	}
	path := "/api/v1/user/api-keys/" + strconv.FormatInt(remoteKeyID, 10) + "/usage/daily?" + query.Encode()
	data, err := upMonSub2Get(ctx, upMonHTTPClient(cfg), cfg.siteURL(), path, session)
	if err != nil {
		if err.Kind == UpMonErrForbidden {
			return nil, newUpMonError(UpMonErrForbidden, err.Status, "key not owned by monitoring account: "+err.Message)
		}
		return nil, err
	}
	var payload struct {
		Items []struct {
			Date        string  `json:"date"`
			Requests    int64   `json:"requests"`
			TotalTokens int64   `json:"total_tokens"`
			Cost        float64 `json:"cost"`
			ActualCost  float64 `json:"actual_cost"`
		} `json:"items"`
		Days      int    `json:"days"`
		StartDate string `json:"start_date"`
		EndDate   string `json:"end_date"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, newUpMonError(UpMonErrInvalidResponse, 0, "sub2api key daily usage decode: "+err.Error())
	}
	out := make([]UpMonKeyDailyPoint, 0, len(payload.Items))
	for _, it := range payload.Items {
		out = append(out, UpMonKeyDailyPoint{
			Date:        it.Date,
			Requests:    it.Requests,
			TotalTokens: it.TotalTokens,
			Cost:        it.Cost,
			ActualCost:  it.ActualCost,
		})
	}
	return out, nil
}

// GetKeysRolling30d 调 POST /api/v1/usage/dashboard/api-keys-usage（api_key_ids）。
// 0.3.19 调用处（usage_handler.go:701）传零起止 → repo（usage_log_repo_stats.go:626–643）
// 把 total 限制在最近 30 天滚动窗；因此这里一律标 Scope=rolling_30d、Cumulative=false，
// 绝不称累计。today 是 [服务端本地今日零点, +∞) 的 actual_cost（上游服务端时区），
// 不是请求时区日界，用 Note 明示。批量接口上限 100 个 ID（>100 → 400）。
func (c *upMonSub2APIConnector) GetKeysRolling30d(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession, remoteKeyIDs []int64, timezone string) ([]*UpMonKeyDebit, error) {
	ids := make([]int64, 0, len(remoteKeyIDs))
	seen := map[int64]bool{}
	for _, id := range remoteKeyIDs {
		if id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil, newUpMonError(UpMonErrMissingField, 0, "remote key ids are empty")
	}
	if len(ids) > 100 {
		return nil, newUpMonError(UpMonErrOutOfRange, 0, "sub2api batch api-keys-usage accepts at most 100 key ids")
	}
	headers := map[string]string{}
	if session != nil && strings.TrimSpace(session.AccessToken) != "" {
		headers["Authorization"] = "Bearer " + session.AccessToken
	}
	raw, err := upMonDoJSON(ctx, upMonHTTPClient(cfg), http.MethodPost, cfg.siteURL()+"/api/v1/usage/dashboard/api-keys-usage", headers, map[string]any{"api_key_ids": ids})
	if err != nil {
		if err.Kind == UpMonErrForbidden {
			return nil, newUpMonError(UpMonErrForbidden, err.Status, "batch usage rejected or keys not owned by monitoring account: "+err.Message)
		}
		return nil, err
	}
	env, envErr := upMonSub2DecodeEnvelope(raw)
	if envErr != nil {
		return nil, envErr
	}
	var payload struct {
		Stats map[string]struct {
			APIKeyID        int64   `json:"api_key_id"`
			TodayActualCost float64 `json:"today_actual_cost"`
			TotalActualCost float64 `json:"total_actual_cost"`
		} `json:"stats"`
	}
	if err := json.Unmarshal(env.Data, &payload); err != nil {
		return nil, newUpMonError(UpMonErrInvalidResponse, 0, "sub2api batch api-keys-usage decode: "+err.Error())
	}
	out := make([]*UpMonKeyDebit, 0, len(ids))
	now := cfg.now()
	for _, id := range ids {
		item := &UpMonKeyDebit{
			RemoteKeyID: id,
			Scope:       UpMonKeyScopeRolling30d,
			StartDate:   now.AddDate(0, 0, -30).Format("2006-01-02"),
			EndDate:     now.Format("2006-01-02"),
			Timezone:    "server-local",
			Currency:    "USD",
			Cumulative:  false,
			WindowLabel: "最近 30 天滚动窗（上游批量接口 total_actual_cost）",
			Note:        "today 为上游服务端本地日界 [今日零点,+∞) 的 actual_cost，非请求时区",
		}
		stat, ok := payload.Stats[strconv.FormatInt(id, 10)]
		if !ok {
			item.Reason = "remote key id not present in batch stats (not owned or no usage in window)"
			out = append(out, item)
			continue
		}
		total := stat.TotalActualCost
		item.Amount = &total
		out = append(out, item)
	}
	return out, nil
}

var _ UpMonConnector = (*upMonSub2APIConnector)(nil)
var _ = fmt.Sprintf

func (c *upMonSub2APIConnector) listKeyReferences(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession) ([]UpMonKeyReference, error) {
	return readUpMonKeyReferences(ctx, cfg, session)
}
