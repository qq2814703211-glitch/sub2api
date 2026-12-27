package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// upMonNewAPIConnector 读取 NewAPI 风格上游站点。
// 逐 Key 能力边界（已核实 new-api @ 4193734a2）：
//   - 无逐 Key 自然日分桶接口（log/self/stat 仅按 token_name 汇总 quota）；
//   - log/self/stat 受 log_setting.max_range_days（默认 365）限制；
//   - log/self/stat 的 token_name 过滤不是唯一键（同名 token 会串计），
//     因此必须先核对 token 名称在该账号下唯一，否则返回 null + 原因。
type upMonNewAPIConnector struct{}

func (c *upMonNewAPIConnector) Type() UpMonChannelType { return UpMonTypeNewAPI }

const (
	upMonNewAPIRefreshCookieName   = "new_api_refresh"
	upMonNewAPIDefaultQuotaPerUnit = 500000.0
	upMonNewAPIMaxTokenPages       = 50
	upMonNewAPITokenPageSize       = 100
)

type upMonNewAPIEnvelope struct {
	Success bool            `json:"success"`
	Message string          `json:"message"`
	Code    string          `json:"code"`
	Data    json.RawMessage `json:"data"`
}

type upMonNewAPIRawResponse struct {
	Status  int
	Body    []byte
	Cookies []*http.Cookie
	Header  http.Header
}

func upMonNewAPIDo(ctx context.Context, httpClient *http.Client, method, rawURL string, headers map[string]string, body any) (*upMonNewAPIRawResponse, *UpMonError) {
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
	defer func() { _ = resp.Body.Close() }()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, upMonMaxResponseBytes))
	if readErr != nil {
		return nil, upMonTransportError(ctx, "read response: ", readErr)
	}
	return &upMonNewAPIRawResponse{Status: resp.StatusCode, Body: raw, Cookies: resp.Cookies(), Header: resp.Header}, nil
}

// upMonNewAPIMessage 解析 NewAPI 错误壳 {success:false, message, code}。
func upMonNewAPIMessage(body []byte) (message string, code string) {
	var env struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
		Code    string `json:"code"`
	}
	if err := json.Unmarshal(body, &env); err == nil {
		return strings.TrimSpace(env.Message), strings.TrimSpace(env.Code)
	}
	return UpMonSummarizeHTTPErrorBody(body), ""
}

func upMonNewAPIClassify(status int, body []byte) *UpMonError {
	msg, code := upMonNewAPIMessage(body)
	lower := strings.ToLower(msg)
	if strings.Contains(lower, "time range cannot exceed") {
		return newUpMonError(UpMonErrOutOfRange, status, msg)
	}
	if status == http.StatusUnauthorized {
		if strings.Contains(code, "ACCESS_TOKEN") || strings.Contains(lower, "token") || strings.Contains(lower, "session") {
			return newUpMonError(UpMonErrSessionInvalid, status, msg)
		}
		return newUpMonError(UpMonErrSessionInvalid, status, msg)
	}
	if status >= 400 {
		return upMonHTTPStatusError(status, body)
	}
	return newUpMonError(UpMonErrUnknown, status, msg)
}

func upMonNewAPIAuthHeaders(session *UpMonSession) map[string]string {
	headers := map[string]string{}
	if session == nil {
		return headers
	}
	if token := strings.TrimSpace(session.AccessToken); token != "" {
		headers["Authorization"] = "Bearer " + token
	} else if cookie := strings.TrimSpace(session.Cookie); cookie != "" {
		headers["Cookie"] = cookie
	}
	if strings.TrimSpace(session.UserID) != "" {
		headers["New-Api-User"] = session.UserID
	}
	return headers
}

// upMonNewAPIGetJSON 返回 data 字段；HTTP 非 2xx 或 success=false 转为 UpMonError。
func upMonNewAPIGetJSON(ctx context.Context, httpClient *http.Client, site, path string, session *UpMonSession) ([]byte, *UpMonError) {
	raw, err := upMonNewAPIDo(ctx, httpClient, http.MethodGet, site+path, upMonNewAPIAuthHeaders(session), nil)
	if err != nil {
		return nil, err
	}
	if raw.Status >= 400 {
		return nil, upMonNewAPIClassify(raw.Status, raw.Body)
	}
	var env upMonNewAPIEnvelope
	if err := json.Unmarshal(raw.Body, &env); err != nil {
		return nil, newUpMonError(UpMonErrInvalidResponse, raw.Status, "newapi response is not a JSON envelope: "+err.Error())
	}
	if !env.Success {
		msg := env.Message
		if msg == "" {
			msg = "newapi returned success=false"
		}
		lower := strings.ToLower(msg)
		if strings.Contains(lower, "time range cannot exceed") {
			return nil, newUpMonError(UpMonErrOutOfRange, raw.Status, msg)
		}
		if strings.Contains(lower, "无权") || strings.Contains(lower, "forbidden") || strings.Contains(lower, "permission") {
			return nil, newUpMonError(UpMonErrForbidden, raw.Status, msg)
		}
		if strings.Contains(lower, "未登录") || strings.Contains(lower, "unauthorized") || strings.Contains(lower, "session") || strings.Contains(lower, "过期") || strings.Contains(lower, "token") {
			return nil, newUpMonError(UpMonErrSessionInvalid, raw.Status, msg)
		}
		return nil, newUpMonError(UpMonErrUnknown, raw.Status, msg)
	}
	return env.Data, nil
}

func upMonNewAPIPickCookie(cookies []*http.Cookie, name string) string {
	for _, ck := range cookies {
		if ck.Name == name {
			return ck.Value
		}
	}
	return ""
}

func upMonNewAPIJoinCookies(cookies []*http.Cookie) string {
	parts := make([]string, 0, len(cookies))
	for _, ck := range cookies {
		parts = append(parts, ck.Name+"="+ck.Value)
	}
	return strings.Join(parts, "; ")
}

// upMonNewAPIOrigin 取站点 scheme://host 作为 Origin/Referer。
func upMonNewAPIOrigin(site string) string {
	u, err := url.Parse(site)
	if err != nil || u.Host == "" {
		return site
	}
	return u.Scheme + "://" + u.Host
}

func (c *upMonNewAPIConnector) Login(ctx context.Context, cfg *UpMonChannelConfig) (*UpMonSession, error) {
	if cfg.CredentialMode == "token" {
		return cfg.checkToken(ctx, c)
	}
	site := cfg.siteURL()
	origin := upMonNewAPIOrigin(site)
	body := map[string]any{
		"username": cfg.Username,
		"password": cfg.Password,
	}
	for k, v := range cfg.LoginExtraParams {
		body[k] = v
	}
	target := site + "/api/user/login"
	if cfg.TurnstileToken != "" {
		q := url.Values{}
		q.Set("turnstile", cfg.TurnstileToken)
		target += "?" + q.Encode()
	}
	headers := map[string]string{"Origin": origin, "Referer": origin + "/"}
	raw, err := upMonNewAPIDo(ctx, upMonHTTPClient(cfg), http.MethodPost, target, headers, body)
	if err != nil {
		return nil, err
	}
	if raw.Status >= 400 {
		// 429 限流、5xx 上游故障原样保留（不得冒充登录失败）；
		// 仅 401/403 或响应体含明确凭据/令牌/登录文案才归 login_failed。
		return nil, upMonAuthStageStatusError(raw.Status, raw.Body, UpMonErrLoginFailed)
	}
	var env upMonNewAPIEnvelope
	if err := json.Unmarshal(raw.Body, &env); err != nil {
		return nil, newUpMonError(UpMonErrInvalidResponse, raw.Status, "newapi login decode: "+err.Error())
	}
	if !env.Success {
		lower := strings.ToLower(env.Message)
		// 上游以 HTTP 200 返回业务失败时，先识别限流/上游故障文案，避免误判成凭据错误。
		if strings.Contains(lower, "too many requests") || strings.Contains(lower, "rate limit") ||
			strings.Contains(lower, "频繁") || strings.Contains(lower, "稍后重试") {
			return nil, newUpMonError(UpMonErrRateLimited, raw.Status, env.Message)
		}
		if strings.Contains(lower, "server error") || strings.Contains(lower, "internal error") ||
			strings.Contains(lower, "服务不可用") || strings.Contains(lower, "upstream busy") {
			return nil, newUpMonError(UpMonErrUpstream5xx, raw.Status, env.Message)
		}
		// 只按「验证码/captcha/turnstile」判验证码；裸「验证」会误伤 "2FA 验证" 等普通提示。
		if strings.Contains(lower, "turnstile") || strings.Contains(lower, "captcha") || strings.Contains(lower, "验证码") {
			return nil, newUpMonError(UpMonErrCaptchaRequired, raw.Status, env.Message)
		}
		if strings.Contains(lower, "2fa") || strings.Contains(lower, "two-factor") || strings.Contains(lower, "两步") || strings.Contains(lower, "二次验证") {
			return nil, newUpMonError(UpMonErrTwoFactorRequired, raw.Status, env.Message)
		}
		return nil, newUpMonError(UpMonErrLoginFailed, raw.Status, env.Message)
	}
	var data struct {
		Require2FA      bool   `json:"require_2fa"`
		ID              int64  `json:"id"`
		AccessToken     string `json:"access_token"`
		AccessExpiresAt int64  `json:"access_expires_at"`
		User            struct {
			ID int64 `json:"id"`
		} `json:"user"`
	}
	_ = json.Unmarshal(env.Data, &data)
	if data.Require2FA {
		return nil, newUpMonError(UpMonErrTwoFactorRequired, 0, "newapi account requires 2FA")
	}
	now := cfg.now()
	if token := strings.TrimSpace(data.AccessToken); token != "" {
		if data.User.ID == 0 {
			return nil, newUpMonError(UpMonErrLoginFailed, 0, "newapi login: missing user id")
		}
		expires := now.Add(14 * time.Minute)
		if data.AccessExpiresAt > 0 {
			expires = time.Unix(data.AccessExpiresAt, 0)
		}
		return &UpMonSession{
			UserID:       strconv.FormatInt(data.User.ID, 10),
			AccessToken:  token,
			RefreshToken: upMonNewAPIPickCookie(raw.Cookies, upMonNewAPIRefreshCookieName),
			ExpiresAt:    expires,
		}, nil
	}
	cookie := upMonNewAPIJoinCookies(raw.Cookies)
	if cookie == "" {
		return nil, newUpMonError(UpMonErrLoginFailed, 0, "newapi login: no session cookie returned")
	}
	if data.ID == 0 {
		return nil, newUpMonError(UpMonErrLoginFailed, 0, "newapi login: missing user id")
	}
	return &UpMonSession{
		UserID:    strconv.FormatInt(data.ID, 10),
		Cookie:    cookie,
		ExpiresAt: now.Add(7 * 24 * time.Hour),
	}, nil
}

func (c *upMonNewAPIConnector) RefreshSession(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession) (*UpMonSession, error) {
	if session == nil || strings.TrimSpace(session.RefreshToken) == "" {
		return nil, newUpMonError(UpMonErrSessionInvalid, 0, "newapi refresh: missing refresh token")
	}
	site := cfg.siteURL()
	origin := upMonNewAPIOrigin(site)
	headers := map[string]string{
		"Origin":  origin,
		"Referer": origin + "/",
		"Cookie":  upMonNewAPIRefreshCookieName + "=" + strings.TrimSpace(session.RefreshToken),
	}
	if strings.TrimSpace(session.UserID) != "" {
		headers["New-Api-User"] = session.UserID
	}
	raw, err := upMonNewAPIDo(ctx, upMonHTTPClient(cfg), http.MethodPost, site+"/api/user/auth/refresh", headers, nil)
	if err != nil {
		return nil, err
	}
	if raw.Status >= 400 {
		// 429/5xx 是上游限流/故障，不当作会话失效，也绝不因此多打一次密码登录；
		// 仅 401/403 或明确鉴权文案才落 session_invalid。
		return nil, upMonAuthStageStatusError(raw.Status, raw.Body, UpMonErrSessionInvalid)
	}
	var env upMonNewAPIEnvelope
	if err := json.Unmarshal(raw.Body, &env); err != nil {
		return nil, newUpMonError(UpMonErrInvalidResponse, raw.Status, "newapi refresh decode: "+err.Error())
	}
	if !env.Success {
		lower := strings.ToLower(env.Message)
		if strings.Contains(lower, "too many requests") || strings.Contains(lower, "rate limit") ||
			strings.Contains(lower, "频繁") || strings.Contains(lower, "稍后重试") {
			return nil, newUpMonError(UpMonErrRateLimited, raw.Status, env.Message)
		}
		if strings.Contains(lower, "server error") || strings.Contains(lower, "internal error") ||
			strings.Contains(lower, "服务不可用") || strings.Contains(lower, "upstream busy") {
			return nil, newUpMonError(UpMonErrUpstream5xx, raw.Status, env.Message)
		}
		return nil, newUpMonError(UpMonErrSessionInvalid, raw.Status, env.Message)
	}
	var data struct {
		AccessToken     string `json:"access_token"`
		AccessExpiresAt int64  `json:"access_expires_at"`
		User            struct {
			ID int64 `json:"id"`
		} `json:"user"`
	}
	if err := json.Unmarshal(env.Data, &data); err != nil {
		return nil, newUpMonError(UpMonErrInvalidResponse, 0, "newapi refresh data decode: "+err.Error())
	}
	if strings.TrimSpace(data.AccessToken) == "" || data.User.ID == 0 {
		return nil, newUpMonError(UpMonErrSessionInvalid, 0, "newapi refresh: missing access_token or user id")
	}
	now := cfg.now()
	expires := now.Add(14 * time.Minute)
	if data.AccessExpiresAt > 0 {
		expires = time.Unix(data.AccessExpiresAt, 0)
	}
	refreshed := *session
	refreshed.AccessToken = strings.TrimSpace(data.AccessToken)
	if rotated := upMonNewAPIPickCookie(raw.Cookies, upMonNewAPIRefreshCookieName); rotated != "" {
		refreshed.RefreshToken = rotated
	}
	refreshed.ExpiresAt = expires
	refreshed.UserID = strconv.FormatInt(data.User.ID, 10)
	refreshed.Cookie = ""
	return &refreshed, nil
}

func (c *upMonNewAPIConnector) CheckAuth(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession) error {
	if session == nil || (strings.TrimSpace(session.AccessToken) == "" && strings.TrimSpace(session.Cookie) == "") {
		return newUpMonError(UpMonErrSessionInvalid, 0, "missing newapi credential")
	}
	if _, err := upMonNewAPIGetJSON(ctx, upMonHTTPClient(cfg), cfg.siteURL(), "/api/user/self", session); err != nil {
		return err
	}
	return nil
}

type upMonNewAPIStatus struct {
	QuotaPerUnit       float64 `json:"quota_per_unit"`
	QuotaPerUnitHasVal bool    `json:"-"`
	Price              float64 `json:"price"`
}

func upMonNewAPIFetchStatus(ctx context.Context, httpClient *http.Client, site string) (*upMonNewAPIStatus, *UpMonError) {
	data, err := upMonNewAPIGetJSON(ctx, httpClient, site, "/api/status", nil)
	if err != nil {
		return nil, err
	}
	var status upMonNewAPIStatus
	if err := json.Unmarshal(data, &status); err != nil {
		return nil, newUpMonError(UpMonErrInvalidResponse, 0, "newapi status decode: "+err.Error())
	}
	// 记录是否真的有换算依据；缺失时不猜美元，由调用方标原单位 quota。
	status.QuotaPerUnitHasVal = status.QuotaPerUnit > 0
	return &status, nil
}

func upMonNewAPINormalizeQuotaStatus(s *upMonNewAPIStatus) *upMonNewAPIStatus {
	if s == nil {
		return nil
	}
	if s.QuotaPerUnit <= 0 {
		s.QuotaPerUnit = upMonNewAPIDefaultQuotaPerUnit
	}
	return s
}

// upMonNewAPIQuotaPerUnit 返回可用于换算的 quota_per_unit；缺换算依据时返回 0
// （严禁把默认 500000 当成上游声明的换算依据）。
func upMonNewAPIQuotaPerUnit(s *upMonNewAPIStatus) float64 {
	if s == nil || !s.QuotaPerUnitHasVal {
		return 0
	}
	return s.QuotaPerUnit
}

// upMonNewAPIMultiplier 与 upstream-ops newAPIRechargeMultiplier 同口径：
// 渠道显式配置优先；否则 price>0 时取 1/price；都没有则不换算。
func upMonNewAPIMultiplier(cfg *UpMonChannelConfig, price float64) *float64 {
	if cfg.RechargeMultiplier != nil && *cfg.RechargeMultiplier > 0 {
		return cfg.RechargeMultiplier
	}
	if price <= 0 {
		return nil
	}
	m := 1 / price
	return &m
}

func upMonNewAPIQuotaToUSD(quota, quotaPerUnit float64) float64 {
	if quotaPerUnit <= 0 {
		return quota
	}
	return quota / quotaPerUnit
}

func (c *upMonNewAPIConnector) GetBalance(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession) (*UpMonBalanceResult, error) {
	httpClient := upMonHTTPClient(cfg)
	site := cfg.siteURL()
	status, err := upMonNewAPIFetchStatus(ctx, httpClient, site)
	if err != nil {
		return nil, err
	}
	data, selfErr := upMonNewAPIGetJSON(ctx, httpClient, site, "/api/user/self", session)
	if selfErr != nil {
		return nil, selfErr
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return &UpMonBalanceResult{Reason: "newapi self decode: " + err.Error()}, nil
	}
	quotaVal, ok := raw["quota"]
	if !ok || string(bytes.TrimSpace(quotaVal)) == "null" {
		return &UpMonBalanceResult{Reason: "newapi self missing quota field", Currency: "USD"}, nil
	}
	var quota float64
	if err := json.Unmarshal(quotaVal, &quota); err != nil {
		return &UpMonBalanceResult{Reason: "newapi self quota is not a number", Currency: "USD"}, nil
	}
	balance := upMonNewAPIQuotaToUSD(quota, upMonNewAPIQuotaPerUnit(status))
	multiplier := upMonNewAPIMultiplier(cfg, status.Price)
	balance = UpMonApplyRechargeMultiplier(balance, multiplier, cfg.RechargeMultiplierMode)
	res := &UpMonBalanceResult{
		Balance:   &balance,
		Currency:  "USD",
		SampledAt: cfg.now(),
	}
	// 缺换算依据时标注原单位，不猜美元。
	if status.QuotaPerUnit <= 0 {
		res.Currency = "quota"
	}
	return res, nil
}

func (c *upMonNewAPIConnector) GetCosts(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession) (*UpMonCostResult, error) {
	httpClient := upMonHTTPClient(cfg)
	site := cfg.siteURL()
	status, err := upMonNewAPIFetchStatus(ctx, httpClient, site)
	if err != nil {
		return nil, err
	}
	now := cfg.now()
	loc := upMonLocation(cfg.Timezone)
	localNow := now.In(loc)
	start := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 0, 0, 0, 0, loc).Unix()
	end := now.Unix()

	quotaToday, statErr := c.selfStatQuota(ctx, httpClient, site, session, 0, start, end, "")
	res := &UpMonCostResult{Currency: "USD"}
	// 缺换算依据时标原单位 quota，不猜美元；单位转换后仍是同一口径。
	if upMonNewAPIQuotaPerUnit(status) <= 0 {
		res.Currency = "quota"
	}
	multiplier := upMonNewAPIMultiplier(cfg, status.Price)
	if statErr != nil {
		res.TodayReason = statErr.Error()
	} else {
		v := upMonNewAPIQuotaToUSD(quotaToday, upMonNewAPIQuotaPerUnit(status))
		v = UpMonApplyRechargeMultiplier(v, multiplier, cfg.RechargeMultiplierMode)
		res.TodayCost = &v
	}

	data, selfErr := upMonNewAPIGetJSON(ctx, httpClient, site, "/api/user/self", session)
	if selfErr != nil {
		res.TotalReason = selfErr.Error()
		return res, nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		res.TotalReason = "newapi self decode: " + err.Error()
		return res, nil
	}
	usedVal, ok := raw["used_quota"]
	if !ok || string(bytes.TrimSpace(usedVal)) == "null" {
		res.TotalReason = "newapi self missing used_quota field"
		return res, nil
	}
	var used float64
	if err := json.Unmarshal(usedVal, &used); err != nil {
		res.TotalReason = "newapi self used_quota is not a number"
		return res, nil
	}
	total := upMonNewAPIQuotaToUSD(used, upMonNewAPIQuotaPerUnit(status))
	total = UpMonApplyRechargeMultiplier(total, multiplier, cfg.RechargeMultiplierMode)
	res.TotalCost = &total
	return res, nil
}

// selfStatQuota 调 GET /api/log/self/stat?type=&token_name=&start_timestamp=&end_timestamp=&group=
// 被非管理员调用时上游按 log_setting.max_range_days 强制时间窗；超限会返回 out_of_range。
func (c *upMonNewAPIConnector) selfStatQuota(ctx context.Context, httpClient *http.Client, site string, session *UpMonSession, logType int, startUnix, endUnix int64, tokenName string) (float64, *UpMonError) {
	q := url.Values{}
	q.Set("type", strconv.Itoa(logType))
	q.Set("token_name", tokenName)
	q.Set("model_name", "")
	q.Set("channel", "0")
	q.Set("group", "")
	q.Set("start_timestamp", strconv.FormatInt(startUnix, 10))
	q.Set("end_timestamp", strconv.FormatInt(endUnix, 10))
	data, err := upMonNewAPIGetJSON(ctx, httpClient, site, "/api/log/self/stat?"+q.Encode(), session)
	if err != nil {
		return 0, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return 0, newUpMonError(UpMonErrInvalidResponse, 0, "newapi log stat decode: "+err.Error())
	}
	val, ok := raw["quota"]
	if !ok || string(bytes.TrimSpace(val)) == "null" {
		return 0, newUpMonError(UpMonErrMissingField, 0, "newapi log stat missing quota field")
	}
	var quota float64
	if err := json.Unmarshal(val, &quota); err != nil {
		return 0, newUpMonError(UpMonErrInvalidResponse, 0, "newapi log stat quota is not a number")
	}
	return quota, nil
}

// GetGroupRates 读取 /api/user/self/groups：map[groupName]{ratio, desc}。
// NewAPI 没有独立的个人覆盖接口，返回的 ratio 已是该账号的有效组倍率；
// ratio 为非数字（例如 "自动"）的组跳过并在原因里说明，不伪造 0。
func (c *upMonNewAPIConnector) GetGroupRates(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession, prev *UpMonOverrideSnapshot) (*UpMonGroupRatesResult, error) {
	_ = prev
	data, err := upMonNewAPIGetJSON(ctx, upMonHTTPClient(cfg), cfg.siteURL(), "/api/user/self/groups", session)
	if err != nil {
		return nil, err
	}
	raw := map[string]struct {
		Ratio json.RawMessage `json:"ratio"`
		Desc  string          `json:"desc"`
	}{}
	if err := json.Unmarshal(data, &raw); err != nil || raw == nil {
		return nil, newUpMonError(UpMonErrInvalidResponse, 0, "newapi group list missing")
	}
	names := make([]string, 0, len(raw))
	for name := range raw {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]UpMonGroupRate, 0, len(names))
	for _, name := range names {
		v := raw[name]
		var ratio float64
		if err := json.Unmarshal(v.Ratio, &ratio); err != nil || string(v.Ratio) == "null" {
			out = append(out, UpMonGroupRate{
				Name:        name,
				Description: v.Desc,
				RateSource:  UpMonRateSourceRatioInvalid,
				Reason:      "newapi group ratio is not numeric: " + strings.TrimSpace(string(v.Ratio)),
			})
			continue
		}
		r := ratio
		out = append(out, UpMonGroupRate{
			Name:          name,
			Description:   v.Desc,
			BaseRate:      &r,
			EffectiveRate: &r,
			RateSource:    UpMonRateSourceBaseDefault,
		})
	}
	return &UpMonGroupRatesResult{
		Groups:          out,
		OverrideState:   UpMonOverrideFreshEmpty,
		TrustedOverride: &UpMonOverrideSnapshot{Overrides: map[int64]float64{}, TrustedAt: cfg.now(), ChannelID: cfg.ID},
	}, nil
}

func (c *upMonNewAPIConnector) GetAnnouncements(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession) ([]UpMonAnnouncement, error) {
	httpClient := upMonHTTPClient(cfg)
	site := cfg.siteURL()
	out := make([]UpMonAnnouncement, 0)
	// /api/status 可匿名读取，携带 announcements 数组。
	if data, err := upMonNewAPIGetJSON(ctx, httpClient, site, "/api/status", nil); err == nil {
		var status struct {
			Announcements []struct {
				ID          any    `json:"id"`
				Title       string `json:"title"`
				Content     string `json:"content"`
				Type        string `json:"type"`
				Link        string `json:"link"`
				PublishDate string `json:"publishDate"`
				PublishedAt string `json:"published_at"`
				CreatedAt   string `json:"created_at"`
				UpdatedAt   string `json:"updated_at"`
			} `json:"announcements"`
		}
		if err := json.Unmarshal(data, &status); err == nil {
			for _, a := range status.Announcements {
				title := strings.TrimSpace(a.Title)
				content := strings.TrimSpace(a.Content)
				if title == "" && content == "" {
					continue
				}
				idText := ""
				if a.ID != nil {
					idText = strings.TrimSpace(stringifyAny(a.ID))
				}
				key := upMonHashAnnouncementKey("status", idText, title, content, a.Type, a.PublishDate, a.CreatedAt)
				if idText != "" && idText != "0" {
					key = "newapi-status-" + idText
				}
				published := upMonParseFlexibleTime(a.PublishDate)
				if published == nil {
					published = upMonParseFlexibleTime(a.PublishedAt)
				}
				if published == nil {
					published = upMonParseFlexibleTime(a.CreatedAt)
				}
				out = append(out, UpMonAnnouncement{
					SourceKey:       key,
					Title:           title,
					Content:         content,
					Type:            strings.TrimSpace(a.Type),
					PublishedAt:     published,
					SourceUpdatedAt: upMonParseFlexibleTime(a.UpdatedAt),
				})
			}
		}
	}
	// /api/notice 返回纯文本公告。
	if textData, err := upMonNewAPIGetJSON(ctx, httpClient, site, "/api/notice", nil); err == nil {
		text := strings.TrimSpace(stringifyAny(json.RawMessage(textData)))
		text = strings.Trim(text, "\"")
		if text != "" {
			out = append(out, UpMonAnnouncement{
				SourceKey: "newapi-notice-" + upMonHashAnnouncementKey("notice", text),
				Title:     "公告",
				Content:   text,
			})
		}
	}
	return out, nil
}

func stringifyAny(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case json.RawMessage:
		var s string
		if err := json.Unmarshal(x, &s); err == nil {
			return s
		}
		return string(x)
	case float64:
		if x == math.Trunc(x) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	default:
		return strings.TrimSpace(strings.Trim(strings.ReplaceAll(strings.TrimSpace(jsonText(v)), "\"", ""), "\n"))
	}
}

func jsonText(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

// GetSubscriptionUsage NewAPI 没有订阅用量接口，明确返回 unavailable。
func (c *upMonNewAPIConnector) GetSubscriptionUsage(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession) ([]UpMonSubscriptionUsage, error) {
	return nil, newUpMonError(UpMonErrUnavailable, 0, "newapi has no subscription usage endpoint")
}

// upMonNewAPIToken 是 NewAPI /api/token 返回的脱敏 token 项（buildMaskedTokenResponse）。
type upMonNewAPIToken struct {
	ID             int64  `json:"id"`
	Name           string `json:"name"`
	Status         int    `json:"status"`
	Group          string `json:"group"`
	AutoGroups     any    `json:"auto_groups"`
	RemainQuota    int64  `json:"remain_quota"`
	UnlimitedQuota bool   `json:"unlimited_quota"`
	UsedQuota      int64  `json:"used_quota"`
}

func upMonNewAPITokenNameByID(ctx context.Context, httpClient *http.Client, site string, session *UpMonSession, tokenID int64) (string, *UpMonError) {
	data, err := upMonNewAPIGetJSON(ctx, httpClient, site, "/api/token/"+strconv.FormatInt(tokenID, 10), session)
	if err != nil {
		if err.Kind == UpMonErrNotFound || err.Kind == UpMonErrForbidden {
			return "", newUpMonError(err.Kind, err.Status, "newapi token not owned by monitoring account or missing: "+err.Message)
		}
		return "", err
	}
	var tok upMonNewAPIToken
	if err := json.Unmarshal(data, &tok); err != nil {
		return "", newUpMonError(UpMonErrInvalidResponse, 0, "newapi token decode: "+err.Error())
	}
	name := strings.TrimSpace(tok.Name)
	if name == "" {
		return "", newUpMonError(UpMonErrMissingField, 0, "newapi token has empty name")
	}
	return name, nil
}

// upMonNewAPITokenNameUnique 检查 token 名称在该账号下是否唯一。
// NewAPI 的 /api/log/self/stat 只能按 token_name 过滤，同名 token 会串计，
// 所以只有名称唯一时才允许用它作为逐 Key 口径；否则必须返回 null + 原因。
func upMonNewAPITokenNameUnique(ctx context.Context, httpClient *http.Client, site string, session *UpMonSession, tokenID int64, name string) (bool, *UpMonError) {
	cfg := &UpMonChannelConfig{Type: UpMonTypeNewAPI, SiteURL: site, HTTPClient: httpClient}
	refs, err := readUpMonKeyReferences(ctx, cfg, session)
	if err != nil {
		return false, UpMonErrorOf(err)
	}
	found := false
	for _, ref := range refs {
		if strings.TrimSpace(ref.Name) != name {
			continue
		}
		if ref.ID != tokenID {
			return false, nil
		}
		found = true
	}
	return found, nil
}

// GetKeyDebit 取单个 NewAPI token 在 [startDate, endDate] 的实扣（quota 消耗换算）。
// 由于 NewAPI 没有按 token id 的日志过滤，只能先按 id 取名称再按 token_name 汇总；
// 若名称不唯一、无权限、缺字段或超出 log_setting.max_range_days，返回 Amount=nil + Reason。
func (c *upMonNewAPIConnector) GetKeyDebit(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession, remoteKeyID int64, startDate, endDate, timezone string) (*UpMonKeyDebit, error) {
	out := &UpMonKeyDebit{
		RemoteKeyID: remoteKeyID,
		Scope:       UpMonKeyScopeRange,
		StartDate:   startDate,
		EndDate:     endDate,
		Timezone:    timezone,
		Currency:    "USD",
		Cumulative:  false,
		WindowLabel: "指定区间 " + startDate + ".." + endDate + "（NewAPI token_name 汇总 quota）",
		Note:        "NewAPI 只能按 token_name 过滤日志，受 log_setting.max_range_days 限制；非管理员超限会被上游拒绝",
	}
	if remoteKeyID <= 0 {
		out.Reason = "remote key id is missing"
		return out, nil
	}
	startT, err := time.Parse("2006-01-02", startDate)
	if err != nil {
		out.Reason = "invalid start_date (want YYYY-MM-DD)"
		return out, nil
	}
	endT, err := time.Parse("2006-01-02", endDate)
	if err != nil {
		out.Reason = "invalid end_date (want YYYY-MM-DD)"
		return out, nil
	}
	if endDate < startDate {
		out.Reason = "end_date precedes start_date"
		return out, nil
	}
	httpClient := upMonHTTPClient(cfg)
	site := cfg.siteURL()
	loc := upMonLocation(timezone)
	startUnix := time.Date(startT.Year(), startT.Month(), startT.Day(), 0, 0, 0, 0, loc).Unix()
	endUnix := time.Date(endT.Year(), endT.Month(), endT.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, 1).Add(-time.Second).Unix()

	name, nameErr := upMonNewAPITokenNameByID(ctx, httpClient, site, session, remoteKeyID)
	if nameErr != nil {
		if nameErr.Kind == UpMonErrNetwork || nameErr.Kind == UpMonErrRateLimited || nameErr.Kind == UpMonErrUpstream5xx {
			return nil, nameErr
		}
		out.Reason = nameErr.Error()
		return out, nil
	}
	unique, uniqErr := upMonNewAPITokenNameUnique(ctx, httpClient, site, session, remoteKeyID, name)
	if uniqErr != nil {
		if uniqErr.Kind == UpMonErrNetwork || uniqErr.Kind == UpMonErrRateLimited || uniqErr.Kind == UpMonErrUpstream5xx {
			return nil, uniqErr
		}
		out.Reason = "cannot verify token name uniqueness: " + uniqErr.Error()
		return out, nil
	}
	if !unique {
		out.Reason = "newapi token_name is not unique in this account; per-key debit would conflate same-named tokens"
		return out, nil
	}
	quota, statErr := c.selfStatQuota(ctx, httpClient, site, session, 2 /* LogTypeConsume */, startUnix, endUnix, name)
	if statErr != nil {
		if statErr.Kind == UpMonErrNetwork || statErr.Kind == UpMonErrRateLimited || statErr.Kind == UpMonErrUpstream5xx {
			return nil, statErr
		}
		out.Reason = "newapi per-key stat rejected or out of allowed range: " + statErr.Error()
		return out, nil
	}
	status, statusErr := upMonNewAPIFetchStatus(ctx, httpClient, site)
	if statusErr != nil {
		if statusErr.Kind == UpMonErrNetwork || statusErr.Kind == UpMonErrRateLimited || statusErr.Kind == UpMonErrUpstream5xx {
			return nil, statusErr
		}
		out.Reason = "newapi status unavailable for quota unit conversion: " + statusErr.Error()
		return out, nil
	}
	amount := upMonNewAPIQuotaToUSD(quota, upMonNewAPIQuotaPerUnit(status))
	multiplier := upMonNewAPIMultiplier(cfg, status.Price)
	amount = UpMonApplyRechargeMultiplier(amount, multiplier, cfg.RechargeMultiplierMode)
	out.Amount = &amount
	if upMonNewAPIQuotaPerUnit(status) <= 0 {
		out.Currency = "quota"
		out.Note = strings.TrimSpace(out.Note + " 缺 quota_per_unit 换算依据，金额以原单位 quota 表示")
	}
	return out, nil
}

// GetKeyDaily NewAPI 没有逐 Key 自然日接口 → unavailable（不得返回虚构 0）。
func (c *upMonNewAPIConnector) GetKeyDaily(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession, remoteKeyID int64, days int, timezone string) ([]UpMonKeyDailyPoint, error) {
	return nil, newUpMonError(UpMonErrUnavailable, 0, "newapi has no per-key daily usage endpoint; use range debit with explicit dates")
}

// GetKeysRolling30d NewAPI 无批量逐 Key 接口；这里逐 Key 用显式的最近 30 天起止区间实扣，
// 并明确标 Scope=rolling_30d、Cumulative=false（不能称全历史累计）。
func (c *upMonNewAPIConnector) GetKeysRolling30d(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession, remoteKeyIDs []int64, timezone string) ([]*UpMonKeyDebit, error) {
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
	now := cfg.now()
	loc := upMonLocation(timezone)
	inLoc := now.In(loc)
	endDate := inLoc.Format("2006-01-02")
	startDate := inLoc.AddDate(0, 0, -30).Format("2006-01-02")
	out := make([]*UpMonKeyDebit, 0, len(ids))
	for _, id := range ids {
		item, err := c.GetKeyDebit(ctx, cfg, session, id, startDate, endDate, timezone)
		if err != nil {
			return nil, err
		}
		item.Scope = UpMonKeyScopeRolling30d
		item.Cumulative = false
		item.WindowLabel = "最近 30 天（NewAPI 分 Key 区间实扣）"
		out = append(out, item)
	}
	return out, nil
}

func upMonLocation(name string) *time.Location {
	name = strings.TrimSpace(name)
	if name == "" {
		return time.Local
	}
	if loc, err := time.LoadLocation(name); err == nil {
		return loc
	}
	return time.Local
}

var _ UpMonConnector = (*upMonNewAPIConnector)(nil)

func (c *upMonNewAPIConnector) listKeyReferences(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession) ([]UpMonKeyReference, error) {
	return readUpMonKeyReferences(ctx, cfg, session)
}
