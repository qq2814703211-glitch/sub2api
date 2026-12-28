package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// upMonSub2APIConnector 读取 Sub2API 风格上游站点（0.3.19 生产代码已核实的接口）。
type upMonSub2APIConnector struct{}

func (c *upMonSub2APIConnector) Type() UpMonChannelType { return UpMonTypeSub2API }

const upMonSub2CheckoutInfoPath = "/api/v1/payment/checkout-info"

// upMonSub2Envelope 是 Sub2API 统一响应壳 {code, message, reason, metadata, data}，code 0 = 成功。
type upMonSub2Envelope struct {
	Code    *int            `json:"code"`
	Message string          `json:"message"`
	Reason  string          `json:"reason"`
	Data    json.RawMessage `json:"data"`
}

func upMonSub2DecodeEnvelope(body []byte, status int, authKind UpMonErrorKind) (*upMonSub2Envelope, *UpMonError) {
	if status >= 400 {
		return nil, upMonAuthStageStatusError(status, body, authKind)
	}
	var env upMonSub2Envelope
	if err := json.Unmarshal(body, &env); err != nil || env.Code == nil {
		return nil, newUpMonError(UpMonErrInvalidResponse, status, "invalid Sub2API response envelope")
	}
	if *env.Code != 0 {
		if *env.Code >= 400 && *env.Code <= 599 {
			status = *env.Code
		}
		return nil, upMonClassifyFailure(status, env.Reason, env.Message, authKind)
	}
	return &env, nil
}

func upMonSub2AuthHeaders(session *UpMonSession) map[string]string {
	if session != nil && strings.TrimSpace(session.AccessToken) != "" {
		return map[string]string{"Authorization": "Bearer " + session.AccessToken}
	}
	return nil
}

func upMonSub2Get(ctx context.Context, httpClient *http.Client, site, path string, session *UpMonSession) ([]byte, *UpMonError) {
	target := site + path
	fetch := func() ([]byte, *UpMonError) {
		resp, err := upMonDoRequest(ctx, httpClient, http.MethodGet, target, upMonSub2AuthHeaders(session), nil)
		if err != nil {
			return nil, err
		}
		env, err := upMonSub2DecodeEnvelope(resp.Body, resp.Status, "")
		if err != nil {
			return nil, err
		}
		return env.Data, nil
	}
	switch path {
	case "/api/v1/auth/me":
		return upMonReadOnce(ctx, httpClient, target, session, fetch)
	case upMonSub2CheckoutInfoPath:
		// A failed multiplier lookup must yield the same fallback for every amount in this refresh.
		return upMonSharedRead(ctx, httpClient, target, session, true, fetch)
	default:
		return fetch()
	}
}

func (c *upMonSub2APIConnector) Login(ctx context.Context, cfg *UpMonChannelConfig) (*UpMonSession, error) {
	if cfg.CredentialMode == "token" {
		return cfg.checkToken(ctx, c)
	}
	if strings.TrimSpace(cfg.Password) == "" || (strings.TrimSpace(cfg.Username) == "" && cfg.LoginExtraParams["email"] == nil) {
		return nil, newUpMonError(UpMonErrLoginFailed, 0, "missing Sub2API login credential")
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
	resp, err := upMonDoRequest(ctx, upMonHTTPClient(cfg), http.MethodPost, site+"/api/v1/auth/login", nil, body)
	if err != nil {
		return nil, err
	}
	env, err := upMonSub2DecodeEnvelope(resp.Body, resp.Status, UpMonErrLoginFailed)
	if err != nil {
		return nil, err
	}
	var data struct {
		Requires2FA  bool   `json:"requires_2fa"`
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(env.Data, &data); err != nil {
		return nil, newUpMonError(UpMonErrInvalidResponse, 0, "invalid Sub2API login data")
	}
	if data.Requires2FA {
		return nil, newUpMonError(UpMonErrTwoFactorRequired, 0, "sub2api account requires 2FA")
	}
	if !upMonValidAccessToken(strings.TrimSpace(data.AccessToken)) {
		return nil, newUpMonError(UpMonErrInvalidResponse, 0, "Sub2API login returned an invalid access token")
	}
	now := cfg.now()
	expires := now.Add(time.Duration(data.ExpiresIn) * time.Second)
	if data.ExpiresIn <= 0 {
		expires = now.Add(time.Hour)
	}
	return &UpMonSession{
		AccessToken:  strings.TrimSpace(data.AccessToken),
		RefreshToken: strings.TrimSpace(data.RefreshToken),
		ExpiresAt:    expires,
	}, nil
}

func (c *upMonSub2APIConnector) RefreshSession(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession) (*UpMonSession, error) {
	if session == nil || !upMonValidAccessToken(strings.TrimSpace(session.RefreshToken)) {
		return nil, newUpMonError(UpMonErrSessionInvalid, 0, "sub2api refresh: missing refresh_token")
	}
	resp, err := upMonDoRequest(ctx, upMonHTTPClient(cfg), http.MethodPost, cfg.siteURL()+"/api/v1/auth/refresh", nil, map[string]string{
		"refresh_token": strings.TrimSpace(session.RefreshToken),
	})
	if err != nil {
		return nil, err
	}
	env, err := upMonSub2DecodeEnvelope(resp.Body, resp.Status, UpMonErrSessionInvalid)
	if err != nil {
		return nil, err
	}
	var data struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(env.Data, &data); err != nil {
		return nil, newUpMonError(UpMonErrInvalidResponse, 0, "invalid Sub2API refresh data")
	}
	accessToken := strings.TrimSpace(data.AccessToken)
	refreshToken := strings.TrimSpace(data.RefreshToken)
	if !upMonValidAccessToken(accessToken) || (refreshToken != "" && !upMonValidAccessToken(refreshToken)) {
		return nil, newUpMonError(UpMonErrInvalidResponse, 0, "Sub2API refresh returned invalid tokens")
	}
	now := cfg.now()
	expires := now.Add(time.Duration(data.ExpiresIn) * time.Second)
	if data.ExpiresIn <= 0 {
		expires = now.Add(time.Hour)
	}
	refreshed := *session
	refreshed.AccessToken = accessToken
	if refreshToken != "" {
		refreshed.RefreshToken = refreshToken
	}
	refreshed.ExpiresAt = expires
	return &refreshed, nil
}

func (c *upMonSub2APIConnector) CheckAuth(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession) error {
	if session == nil || strings.TrimSpace(session.AccessToken) == "" {
		return newUpMonError(UpMonErrSessionInvalid, 0, "missing sub2api access_token")
	}
	if _, err := c.fetchMe(ctx, cfg, session); err != nil {
		return err
	}
	return nil
}

// upMonSub2Me 对应 GET /api/v1/auth/me 的 data（response.Success 直接输出 dto.User + run_mode）。
type upMonSub2Me struct {
	ID      int64           `json:"id"`
	Email   string          `json:"email"`
	Balance json.RawMessage `json:"balance"`
}

func (c *upMonSub2APIConnector) fetchMe(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession) (*upMonSub2Me, *UpMonError) {
	data, err := upMonSub2Get(ctx, upMonHTTPClient(cfg), cfg.siteURL(), "/api/v1/auth/me", session)
	if err != nil {
		return nil, err
	}
	var me upMonSub2Me
	if err := json.Unmarshal(data, &me); err != nil {
		return nil, newUpMonError(UpMonErrInvalidResponse, 0, "invalid Sub2API account data")
	}
	// 缺字段判定：用户体必须至少带 id 或 email，否则不是合法的 /auth/me 载荷。
	if me.ID == 0 && strings.TrimSpace(me.Email) == "" {
		return nil, newUpMonError(UpMonErrMissingField, 0, "sub2api me response missing user fields")
	}
	return &me, nil
}

func upMonSub2RechargeMultiplier(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession) *float64 {
	if cfg.RechargeMultiplier != nil && *cfg.RechargeMultiplier > 0 {
		return cfg.RechargeMultiplier
	}
	data, err := upMonSub2Get(ctx, upMonHTTPClient(cfg), cfg.siteURL(), upMonSub2CheckoutInfoPath, session)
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

func upMonSub2CostMultiplier(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession) *decimal.Decimal {
	if multiplier := cfg.configuredCostMultiplier(); multiplier != nil {
		return multiplier
	}
	data, err := upMonSub2Get(ctx, upMonHTTPClient(cfg), cfg.siteURL(), upMonSub2CheckoutInfoPath, session)
	if err != nil {
		return nil
	}
	fields, err := upMonReadAmounts(data)
	if err != nil {
		return nil
	}
	multiplier, err := upMonReadDecimalAmount(fields["balance_recharge_multiplier"], "balance_recharge_multiplier")
	if err != nil || !multiplier.IsPositive() {
		return nil
	}
	return multiplier
}

// UpMonNormalizeSub2Cost converts a wallet amount with a verified positive multiplier.
// Without one, it returns the raw observation for callers to label as unverified.
func UpMonNormalizeSub2Cost(amount, multiplier *decimal.Decimal, mode string) *decimal.Decimal {
	if multiplier == nil {
		return amount
	}
	return (&UpMonCostConversion{Multiplier: *multiplier, Mode: mode}).Normalize(amount)
}

func upMonSub2CostFloat(amount *decimal.Decimal, err *UpMonError) (*float64, *UpMonError) {
	if amount == nil {
		return nil, err
	}
	value, _ := amount.Float64()
	return upMonFiniteAmount(value)
}

func (c *upMonSub2APIConnector) GetBalance(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession) (*UpMonBalanceResult, error) {
	me, err := c.fetchMe(ctx, cfg, session)
	if err != nil {
		return nil, err
	}
	result := &UpMonBalanceResult{Currency: "USD"}
	balance, err := upMonReadAmount(me.Balance, "balance")
	if err == nil {
		multiplier := upMonSub2RechargeMultiplier(ctx, cfg, session)
		result.Balance, err = upMonFiniteAmount(UpMonApplyRechargeMultiplier(*balance, multiplier, cfg.RechargeMultiplierMode))
	}
	if err != nil {
		result.Kind = err.Kind
		result.Reason = err.Error()
	} else {
		result.SampledAt = cfg.now()
	}
	return result, nil
}

func (c *upMonSub2APIConnector) GetCosts(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession) (*UpMonCostResult, error) {
	client, site := upMonHTTPClient(cfg), cfg.siteURL()
	data, dashboardErr := upMonSub2Get(ctx, client, site, "/api/v1/usage/dashboard/stats", session)
	if dashboardErr != nil && (cfg.BusinessDay == "" || UpMonIsLoginFailure(dashboardErr)) {
		return nil, dashboardErr
	}
	var dashboard map[string]json.RawMessage
	if dashboardErr == nil {
		dashboard, dashboardErr = upMonReadAmounts(data)
		if dashboardErr != nil && cfg.BusinessDay == "" {
			return nil, dashboardErr
		}
	}
	res := &UpMonCostResult{Currency: "USD"}
	if dashboardErr == nil {
		res.TotalRaw, dashboardErr = upMonReadDecimalAmount(dashboard["total_actual_cost"], "total_actual_cost")
	}
	var dayErr *UpMonError
	if cfg.BusinessDay == "" {
		res.TodayRaw, dayErr = upMonReadDecimalAmount(dashboard["today_actual_cost"], "today_actual_cost")
	} else {
		// Only a bounded response can be recorded against the channel's day.
		res.TodayRaw, dayErr = c.rawDayCost(ctx, cfg, session, cfg.BusinessDay)
		if dayErr != nil && UpMonIsLoginFailure(dayErr) && res.TotalRaw == nil {
			return nil, dayErr
		}
	}
	if res.TodayRaw != nil || res.TotalRaw != nil {
		multiplier := upMonSub2CostMultiplier(ctx, cfg, session)
		res.Unverified = multiplier == nil
		if res.Unverified {
			res.Currency = "quota"
		} else {
			res.Conversion = &UpMonCostConversion{Multiplier: *multiplier, Mode: upMonNormalizeRechargeMultiplierMode(cfg.RechargeMultiplierMode)}
		}
	}
	res.TodayCostDecimal = res.Conversion.Normalize(res.TodayRaw)
	res.TotalCostDecimal = res.Conversion.Normalize(res.TotalRaw)
	res.setToday(upMonSub2CostFloat(res.TodayCostDecimal, dayErr))
	res.setTotal(upMonSub2CostFloat(res.TotalCostDecimal, dashboardErr))
	return res, nil
}

// RawDayCost reads one business day in the original wallet units.
func (c *upMonSub2APIConnector) RawDayCost(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession, day string) (*decimal.Decimal, error) {
	amount, err := c.rawDayCost(ctx, cfg, session, day)
	if err != nil {
		return nil, err
	}
	return amount, nil
}

func (c *upMonSub2APIConnector) rawDayCost(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession, day string) (*decimal.Decimal, *UpMonError) {
	if _, err := time.Parse(time.DateOnly, day); err != nil {
		return nil, newUpMonError(UpMonErrOutOfRange, 0, "invalid business day (want YYYY-MM-DD)")
	}
	q := url.Values{"start_date": {day}, "end_date": {day}, "timezone": {cfg.Timezone}}
	data, err := upMonSub2Get(ctx, upMonHTTPClient(cfg), cfg.siteURL(), "/api/v1/usage/stats?"+q.Encode(), session)
	if err != nil {
		return nil, err
	}
	fields, err := upMonReadAmounts(data)
	if err != nil {
		return nil, err
	}
	return upMonReadDecimalAmount(fields["total_actual_cost"], "total_actual_cost")
}

// upMonSub2AvailableGroup 对应 GET /api/v1/groups/available 的 dto.Group 子集。
type upMonSub2AvailableGroup struct {
	ID             int64    `json:"id"`
	Name           string   `json:"name"`
	Description    string   `json:"description"`
	Platform       string   `json:"platform"`
	RateMultiplier *float64 `json:"rate_multiplier"`
	Status         string   `json:"status"`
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
		var rawOverrides map[string]*float64
		if err := json.Unmarshal(ratesRaw, &rawOverrides); err != nil || rawOverrides == nil {
			ratesErr = newUpMonError(UpMonErrInvalidResponse, 0, "invalid Sub2API personal group rates")
		} else {
			for k, v := range rawOverrides {
				id, parseErr := strconv.ParseInt(strings.TrimSpace(k), 10, 64)
				if parseErr != nil || id <= 0 || v == nil || *v < 0 {
					ratesErr = newUpMonError(UpMonErrInvalidResponse, 0, "invalid Sub2API personal group rate")
					break
				}
				overrides[id] = *v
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
		item := UpMonGroupRate{
			RemoteGroupID: g.ID,
			Name:          g.Name,
			Description:   g.Description,
		}
		if g.RateMultiplier != nil && *g.RateMultiplier >= 0 {
			item.BaseRate = g.RateMultiplier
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
				item.EffectiveRate = item.BaseRate
				item.RateSource = UpMonRateSourceBaseDefault
			}
		case UpMonOverrideFreshEmpty:
			item.EffectiveRate = item.BaseRate
			item.RateSource = UpMonRateSourceBaseDefault
		default:
			// 无可信覆盖且无历史：不得把基准倍率冒充为已核实生效倍率。
			item.RateSource = UpMonRateSourceBaseOverrideUnknown
			item.Reason = "个人覆盖接口失败且无历史可信值: " + result.OverrideError
		}
		if item.RateSource == UpMonRateSourceBaseDefault && item.EffectiveRate == nil {
			item.RateSource = UpMonRateSourceRatioInvalid
			item.Reason = "Sub2API base group rate is missing or invalid"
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
	fields, err := upMonReadAmounts(data)
	if err != nil {
		out.Reason = err.Error()
		return out, nil
	}
	out.RawAmount, err = upMonReadDecimalAmount(fields["total_actual_cost"], "total_actual_cost")
	out.AmountDecimal = out.RawAmount
	out.Amount, err = upMonSub2CostFloat(out.AmountDecimal, err)
	if err != nil {
		out.Reason = err.Error()
		return out, nil
	}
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
	resp, err := upMonDoRequest(ctx, upMonHTTPClient(cfg), http.MethodPost, cfg.siteURL()+"/api/v1/usage/dashboard/api-keys-usage", upMonSub2AuthHeaders(session), map[string]any{"api_key_ids": ids})
	if err != nil {
		return nil, err
	}
	env, envErr := upMonSub2DecodeEnvelope(resp.Body, resp.Status, "")
	if envErr != nil {
		if envErr.Kind == UpMonErrForbidden {
			return nil, newUpMonError(UpMonErrForbidden, envErr.Status, "batch usage rejected or keys not owned by monitoring account")
		}
		return nil, envErr
	}
	var payload struct {
		Stats map[string]struct {
			APIKeyID        int64           `json:"api_key_id"`
			TotalActualCost json.RawMessage `json:"total_actual_cost"`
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
		if stat.APIKeyID != 0 && stat.APIKeyID != id {
			item.Reason = "Sub2API batch stats returned another key ID"
		} else {
			amount, err := upMonReadAmount(stat.TotalActualCost, "total_actual_cost")
			item.Amount = amount
			if err != nil {
				item.Reason = err.Error()
			}
		}
		out = append(out, item)
	}
	return out, nil
}

var _ UpMonConnector = (*upMonSub2APIConnector)(nil)

func (c *upMonSub2APIConnector) listKeyReferences(ctx context.Context, cfg *UpMonChannelConfig, session *UpMonSession) ([]UpMonKeyReference, error) {
	return readUpMonKeyReferences(ctx, cfg, session)
}
