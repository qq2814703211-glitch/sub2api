package service

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// upMonNewAPIConnector 读取 NewAPI 风格上游站点。
// 逐 Key 能力边界（已核实 new-api @ 4193734a2）：
//   - 无逐 Key 自然日分桶接口（log/self/stat 仅按 token_name 汇总 quota）；
//   - log/self/stat 受 log_setting.max_range_days（默认 365）限制；
//   - log/self/stat 的 token_name 过滤不是唯一键（同名 token 会串计），
//     因此必须先核对 token 名称在该账号下唯一，否则返回 null + 原因。
type upMonNewAPIConnector struct{}

func (c *upMonNewAPIConnector) Type() UpMonChannelType { return UpMonTypeNewAPI }

const upMonNewAPIRefreshCookieName = "new_api_refresh"

func upMonNewAPIDecode(resp *upMonHTTPResponse, authKind UpMonErrorKind) ([]byte, *UpMonError) {
	if resp.Status >= 400 {
		return nil, upMonAuthStageStatusError(resp.Status, resp.Body, authKind)
	}
	var env struct {
		Success *bool           `json:"success"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(resp.Body, &env); err != nil || env.Success == nil {
		return nil, newUpMonError(UpMonErrInvalidResponse, resp.Status, "invalid NewAPI response envelope")
	}
	if !*env.Success {
		return nil, upMonAuthStageStatusError(resp.Status, resp.Body, authKind)
	}
	return env.Data, nil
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
	target := site + path
	fetch := func() ([]byte, *UpMonError) {
		resp, err := upMonDoRequest(ctx, httpClient, http.MethodGet, target, upMonNewAPIAuthHeaders(session), nil)
		if err != nil {
			return nil, err
		}
		return upMonNewAPIDecode(resp, "")
	}
	switch path {
	case "/api/user/self":
		return upMonSharedRead(ctx, httpClient, target, session, false, fetch)
	case "/api/status":
		return upMonSharedRead(ctx, httpClient, target, session, true, fetch)
	}
	return fetch()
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
	if strings.TrimSpace(cfg.Password) == "" || (strings.TrimSpace(cfg.Username) == "" && cfg.LoginExtraParams["username"] == nil) {
		return nil, newUpMonError(UpMonErrLoginFailed, 0, "missing NewAPI login credential")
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
	raw, err := upMonDoRequest(ctx, upMonHTTPClient(cfg), http.MethodPost, target, headers, body)
	if err != nil {
		return nil, err
	}
	payload, err := upMonNewAPIDecode(raw, UpMonErrLoginFailed)
	if err != nil {
		return nil, err
	}
	var data struct {
		Require2FA      bool   `json:"require_2fa"`
		RequireVerify   bool   `json:"require_verification"`
		ID              int64  `json:"id"`
		AccessToken     string `json:"access_token"`
		AccessExpiresAt int64  `json:"access_expires_at"`
		User            struct {
			ID int64 `json:"id"`
		} `json:"user"`
	}
	if err := json.Unmarshal(payload, &data); err != nil {
		return nil, newUpMonError(UpMonErrInvalidResponse, raw.Status, "invalid NewAPI login data")
	}
	if data.Require2FA || data.RequireVerify {
		return nil, newUpMonError(UpMonErrTwoFactorRequired, 0, "newapi account requires 2FA")
	}
	now := cfg.now()
	if token := strings.TrimSpace(data.AccessToken); token != "" {
		if data.User.ID <= 0 || !upMonValidAccessToken(token) {
			return nil, newUpMonError(UpMonErrInvalidResponse, raw.Status, "invalid NewAPI login token or user ID")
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
		return nil, newUpMonError(UpMonErrInvalidResponse, raw.Status, "NewAPI login did not return a session cookie")
	}
	if data.ID <= 0 {
		return nil, newUpMonError(UpMonErrInvalidResponse, raw.Status, "NewAPI login did not return a user ID")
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
	raw, err := upMonDoRequest(ctx, upMonHTTPClient(cfg), http.MethodPost, site+"/api/user/auth/refresh", headers, nil)
	if err != nil {
		return nil, err
	}
	payload, err := upMonNewAPIDecode(raw, UpMonErrSessionInvalid)
	if err != nil {
		return nil, err
	}
	var data struct {
		AccessToken     string `json:"access_token"`
		AccessExpiresAt int64  `json:"access_expires_at"`
		User            struct {
			ID int64 `json:"id"`
		} `json:"user"`
	}
	if err := json.Unmarshal(payload, &data); err != nil {
		return nil, newUpMonError(UpMonErrInvalidResponse, raw.Status, "invalid NewAPI refresh data")
	}
	if !upMonValidAccessToken(strings.TrimSpace(data.AccessToken)) || data.User.ID <= 0 {
		return nil, newUpMonError(UpMonErrInvalidResponse, raw.Status, "invalid NewAPI refresh token or user ID")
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
	data, err := upMonNewAPIGetJSON(ctx, upMonHTTPClient(cfg), cfg.siteURL(), "/api/user/self", session)
	if err != nil {
		return err
	}
	var account struct {
		ID json.RawMessage `json:"id"`
	}
	if json.Unmarshal(data, &account) != nil {
		return newUpMonError(UpMonErrInvalidResponse, 0, "invalid NewAPI account data")
	}
	if upMonUserID(account.ID) == "" {
		return newUpMonError(UpMonErrInvalidResponse, 0, "NewAPI account data has no user ID")
	}
	return nil
}

type upMonNewAPIStatus struct {
	QuotaPerUnit      float64
	Price             float64
	quotaPerUnitExact *decimal.Decimal
	priceExact        *decimal.Decimal
}

func upMonNewAPIFetchStatus(ctx context.Context, httpClient *http.Client, site string) (*upMonNewAPIStatus, *UpMonError) {
	if reads := upMonRequestReads(ctx, httpClient); reads != nil {
		key := newUpMonReadKey(httpClient, site+"/api/status", nil)
		return reads.newAPIStatus.read(ctx, key, true, func() (*upMonNewAPIStatus, *UpMonError) {
			return upMonNewAPIReadStatus(ctx, httpClient, site)
		})
	}
	return upMonNewAPIReadStatus(ctx, httpClient, site)
}

func upMonNewAPIReadStatus(ctx context.Context, httpClient *http.Client, site string) (*upMonNewAPIStatus, *UpMonError) {
	data, err := upMonNewAPIGetJSON(ctx, httpClient, site, "/api/status", nil)
	if err != nil {
		return nil, err
	}
	fields, parseErr := upMonReadAmounts(data)
	if parseErr != nil {
		return nil, parseErr
	}
	status := &upMonNewAPIStatus{}
	if value, err := upMonReadDecimalAmount(fields["quota_per_unit"], "quota_per_unit"); err == nil {
		status.quotaPerUnitExact = value
		status.QuotaPerUnit, _ = value.Float64()
	}
	if value, err := upMonReadDecimalAmount(fields["price"], "price"); err == nil {
		status.priceExact = value
		status.Price, _ = value.Float64()
	}
	return status, nil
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

func (s *upMonNewAPIStatus) currency() string {
	if s.QuotaPerUnit <= 0 {
		return "quota"
	}
	return "USD"
}

func (s *upMonNewAPIStatus) convert(quota float64, cfg *UpMonChannelConfig) (*float64, *UpMonError) {
	if s.QuotaPerUnit <= 0 {
		return &quota, nil
	}
	amount := UpMonApplyRechargeMultiplier(quota/s.QuotaPerUnit, upMonNewAPIMultiplier(cfg, s.Price), cfg.RechargeMultiplierMode)
	return upMonFiniteAmount(amount)
}

func (s *upMonNewAPIStatus) costConversion(cfg *UpMonChannelConfig) *UpMonCostConversion {
	if s.currency() == "quota" {
		return nil
	}
	conversion := &UpMonCostConversion{
		Multiplier:   decimal.NewFromInt(1),
		Mode:         upMonNormalizeRechargeMultiplierMode(cfg.RechargeMultiplierMode),
		QuotaPerUnit: s.quotaPerUnitExact,
	}
	if multiplier := cfg.configuredCostMultiplier(); multiplier != nil {
		conversion.Multiplier = *multiplier
	} else if s.Price > 0 {
		// The automatic multiplier is 1/price. Reverse the operation to keep price exact.
		conversion.Multiplier = *s.priceExact
		if conversion.Mode == upMonRechargeMultiplierModeMultiply {
			conversion.Mode = upMonRechargeMultiplierModeDivide
		} else {
			conversion.Mode = upMonRechargeMultiplierModeMultiply
		}
	}
	return conversion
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
	res := &UpMonBalanceResult{Currency: status.currency()}
	res.Balance, err = status.readAmount(data, "quota", cfg)
	if err != nil {
		res.Kind = err.Kind
		res.Reason = err.Error()
	} else {
		res.SampledAt = cfg.now()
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
	start := UpMonBusinessDayStart(now.In(loc), loc).Unix()
	end := now.Unix()

	quotaToday, statErr := c.selfStatQuota(ctx, httpClient, site, session, 0, start, end, "")
	res := &UpMonCostResult{Currency: status.currency(), TodayRaw: quotaToday, Conversion: status.costConversion(cfg)}
	res.TodayCostDecimal = res.Conversion.Normalize(res.TodayRaw)
	res.setToday(upMonSub2CostFloat(res.TodayCostDecimal, statErr))

	data, selfErr := upMonNewAPIGetJSON(ctx, httpClient, site, "/api/user/self", session)
	if selfErr != nil {
		if UpMonIsLoginFailure(selfErr) && UpMonIsLoginFailure(statErr) {
			return nil, selfErr
		}
		res.setTotal(nil, selfErr)
		return res, nil
	}
	fields, totalErr := upMonReadAmounts(data)
	if totalErr != nil {
		res.setTotal(nil, totalErr)
		return res, nil
	}
	res.TotalRaw, totalErr = upMonReadDecimalAmount(fields["used_quota"], "used_quota")
	res.TotalCostDecimal = res.Conversion.Normalize(res.TotalRaw)
	res.setTotal(upMonSub2CostFloat(res.TotalCostDecimal, totalErr))
	return res, nil
}

// RawDayCost reads one complete business day in the original quota units.
func (c *upMonNewAPIConnector) RawDayCost(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession, day string) (*decimal.Decimal, error) {
	start, end, err := upMonNewAPIDayBounds(day, cfg.Timezone)
	if err != nil {
		return nil, err
	}
	amount, statErr := c.selfStatQuota(ctx, upMonHTTPClient(cfg), cfg.siteURL(), session, 0, start, end, "")
	if statErr != nil {
		return nil, statErr
	}
	return amount, nil
}

func upMonNewAPIDayBounds(day, timezone string) (int64, int64, *UpMonError) {
	date, err := time.Parse(time.DateOnly, day)
	if err != nil {
		return 0, 0, newUpMonError(UpMonErrOutOfRange, 0, "invalid business day (want YYYY-MM-DD)")
	}
	loc := upMonLocation(timezone)
	start := UpMonBusinessDayStart(date, loc)
	next := UpMonBusinessDayStart(date.AddDate(0, 0, 1), loc)
	if !next.After(start) {
		return 0, 0, newUpMonError(UpMonErrOutOfRange, 0, "business day does not exist in the configured timezone")
	}
	return start.Unix(), next.Unix() - 1, nil
}

func (s *upMonNewAPIStatus) readAmount(data []byte, field string, cfg *UpMonChannelConfig) (*float64, *UpMonError) {
	fields, err := upMonReadAmounts(data)
	if err != nil {
		return nil, err
	}
	amount, err := upMonReadAmount(fields[field], field)
	if err != nil {
		return nil, err
	}
	return s.convert(*amount, cfg)
}

// selfStatQuota 调 GET /api/log/self/stat?type=&token_name=&start_timestamp=&end_timestamp=&group=
// 被非管理员调用时上游按 log_setting.max_range_days 强制时间窗；超限会返回 out_of_range。
func (c *upMonNewAPIConnector) selfStatQuota(ctx context.Context, httpClient *http.Client, site string, session *UpMonSession, logType int, startUnix, endUnix int64, tokenName string) (*decimal.Decimal, *UpMonError) {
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
		return nil, err
	}
	fields, err := upMonReadAmounts(data)
	if err != nil {
		return nil, err
	}
	return upMonReadDecimalAmount(fields["quota"], "quota")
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
				Reason:      "newapi group ratio is not numeric",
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
	data, statusErr := upMonNewAPIGetJSON(ctx, httpClient, site, "/api/status", nil)
	if statusErr != nil && statusErr.Kind == UpMonErrRateLimited {
		return nil, statusErr
	}
	if statusErr == nil {
		var status *struct {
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
		if err := json.Unmarshal(data, &status); err == nil && status != nil {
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
		} else {
			statusErr = newUpMonError(UpMonErrInvalidResponse, 0, "invalid NewAPI announcement status data")
		}
	}
	// /api/notice 返回纯文本公告。
	noticeData, noticeErr := upMonNewAPIGetJSON(ctx, httpClient, site, "/api/notice", nil)
	if noticeErr == nil && len(noticeData) > 0 {
		var notice string
		if err := json.Unmarshal(noticeData, &notice); err != nil {
			noticeErr = newUpMonError(UpMonErrInvalidResponse, 0, "invalid NewAPI notice data")
		} else if text := strings.Trim(strings.TrimSpace(notice), "\""); text != "" {
			out = append(out, UpMonAnnouncement{
				SourceKey: "newapi-notice-" + upMonHashAnnouncementKey("notice", text),
				Title:     "公告",
				Content:   text,
			})
		}
	}
	if statusErr == nil || noticeErr == nil {
		return out, nil
	}
	for _, err := range []*UpMonError{statusErr, noticeErr} {
		if !upMonAnnouncementEndpointAbsent(err) {
			return nil, err
		}
	}
	return nil, nil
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

type upMonNewAPIKeyIndex struct {
	refs   []UpMonKeyReference
	byID   map[int64]string
	byName map[string]int
}

func upMonNewAPIReadKeyIndex(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession) (*upMonNewAPIKeyIndex, *UpMonError) {
	if session == nil || (strings.TrimSpace(session.AccessToken) == "" && strings.TrimSpace(session.Cookie) == "") {
		return nil, newUpMonError(UpMonErrSessionInvalid, 0, "missing newapi credential")
	}
	// NewAPI lists the current user's tokens under the same api_key:read
	// permission as the detail route. Only index a complete enumeration.
	fetch := func() (*upMonNewAPIKeyIndex, *UpMonError) {
		listCfg := *cfg
		listCfg.Type = UpMonTypeNewAPI
		refs, err := readUpMonKeyReferences(ctx, &listCfg, session)
		if err != nil {
			return nil, UpMonErrorOf(err)
		}
		index := &upMonNewAPIKeyIndex{
			refs:   refs,
			byID:   make(map[int64]string, len(refs)),
			byName: make(map[string]int, len(refs)),
		}
		for _, ref := range refs {
			index.byID[ref.ID] = ref.Name
			index.byName[ref.Name]++
		}
		return index, nil
	}
	client := upMonHTTPClient(cfg)
	if reads := upMonRequestReads(ctx, client); reads != nil {
		key := newUpMonReadKey(client, cfg.siteURL()+"/api/token/", session)
		return reads.newAPIKeys.read(ctx, key, true, fetch)
	}
	return fetch()
}

// GetKeyDebit 取单个 NewAPI token 在 [startDate, endDate] 的实扣（quota 消耗换算）。
// 由于 NewAPI 没有按 token id 的日志过滤，先从完整账号列表确认名称再按 token_name 汇总；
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
	loc := upMonLocation(timezone)
	startUnix := UpMonBusinessDayStart(startT, loc).Unix()
	endUnix := UpMonBusinessDayStart(endT.AddDate(0, 0, 1), loc).Unix() - 1
	if cfg.BusinessDay == endDate && cfg.Timezone == timezone {
		// A refresh counts account and key usage through the same instant.
		endUnix = min(endUnix, cfg.now().Unix())
	}
	if endUnix < startUnix {
		out.Reason = "date range does not exist in the configured timezone"
		return out, nil
	}

	quota, name, rawErr := c.rawKeyQuota(ctx, cfg, session, remoteKeyID, startUnix, endUnix, "")
	if rawErr != nil {
		if upMonKeyReadFailed(rawErr.Kind, cfg.BusinessDay != "") {
			return nil, rawErr
		}
		out.Reason = rawErr.Error()
		return out, nil
	}
	out.RawAmount = quota
	out.TokenName = name
	status, statusErr := upMonNewAPIFetchStatus(ctx, upMonHTTPClient(cfg), cfg.siteURL())
	if statusErr != nil {
		if upMonKeyReadTransient(statusErr.Kind) {
			return nil, statusErr
		}
		out.Reason = "newapi status unavailable for quota unit conversion: " + statusErr.Error()
		return out, nil
	}
	out.Currency = status.currency()
	out.Conversion = status.costConversion(cfg)
	converted := out.Conversion.Normalize(quota)
	amount, amountErr := upMonSub2CostFloat(converted, nil)
	if amountErr != nil {
		out.Reason = amountErr.Error()
		return out, nil
	}
	out.Amount = amount
	out.AmountDecimal = converted
	if out.Currency == "quota" {
		out.Note = strings.TrimSpace(out.Note + " 缺 quota_per_unit 换算依据，金额以原单位 quota 表示")
	}
	return out, nil
}

func (c *upMonNewAPIConnector) rawKeyQuota(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession, remoteKeyID, startUnix, endUnix int64, nameHash string) (*decimal.Decimal, string, *UpMonError) {
	index, err := upMonNewAPIReadKeyIndex(ctx, cfg, session)
	if err != nil {
		return nil, "", newUpMonError(err.Kind, err.Status, "cannot verify token name uniqueness: "+err.Message)
	}
	name, exists := index.byID[remoteKeyID]
	switch {
	case !exists:
		return nil, "", newUpMonError(UpMonErrNotFound, 0, "newapi token not owned by monitoring account or missing")
	case strings.TrimSpace(name) == "":
		return nil, "", newUpMonError(UpMonErrMissingField, 0, "newapi token has empty name")
	case index.byName[name] != 1:
		return nil, "", newUpMonError(UpMonErrInvalidResponse, 0, "newapi token_name is not unique in this account; per-key debit would conflate same-named tokens")
	case nameHash != "" && upMonSHA256Hex(name) != nameHash:
		return nil, "", nil
	}
	quota, err := c.selfStatQuota(ctx, upMonHTTPClient(cfg), cfg.siteURL(), session, 2 /* LogTypeConsume */, startUnix, endUnix, name)
	if err != nil {
		return nil, "", newUpMonError(err.Kind, err.Status, "newapi per-key stat rejected or out of allowed range: "+err.Message)
	}
	return quota, name, nil
}

func (c *upMonNewAPIConnector) rawKeyDayCost(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession, check UpMonDayCheck) (*decimal.Decimal, *UpMonError) {
	if check.Basis.TokenNameHash == "" {
		return nil, nil
	}
	start, end, err := upMonNewAPIDayBounds(check.Day, cfg.Timezone)
	if err != nil {
		return nil, err
	}
	raw, _, err := c.rawKeyQuota(ctx, cfg, session, check.RemoteKeyID, start, end, check.Basis.TokenNameHash)
	return raw, err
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
	ctx = withUpMonReads(ctx)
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
	index, err := upMonNewAPIReadKeyIndex(ctx, cfg, session)
	if err != nil {
		return nil, err
	}
	return slices.Clone(index.refs), nil
}
