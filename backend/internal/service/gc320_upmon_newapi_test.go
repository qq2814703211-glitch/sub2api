//go:build unit

package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// ---- 受控 NewAPI 假站点（真 HTTP 往返） ----

type gc320KNewAPIServer struct {
	mu sync.Mutex

	quotaPerUnit  float64
	price         float64
	selfQuota     *float64
	selfUsed      *float64
	groups        map[string]any // ratio may be number or string
	statQuota     *float64
	statStatus    int
	statMessage   string
	statLastQuery string
	statErrText   string
	tokens        []map[string]any
	tokenByID     map[string]map[string]any
	announcements []map[string]any
	noticeText    string
	loginStatus   int
	loginEnvelope map[string]any
}

func (s *gc320KNewAPIServer) handler(t *testing.T) http.Handler {
	t.Helper()
	mux := http.NewServeMux()
	ok := func(w http.ResponseWriter, data any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "message": "", "data": data})
	}
	fail := func(w http.ResponseWriter, status int, msg string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "message": msg})
	}
	mux.HandleFunc("/api/user/login", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		status := s.loginStatus
		env := s.loginEnvelope
		s.mu.Unlock()
		if status >= 400 {
			fail(w, status, "用户名或密码错误")
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "new_api_refresh", Value: "rt-newapi", Path: "/"})
		if env != nil {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(env)
			return
		}
		ok(w, map[string]any{
			"id":                9,
			"access_token":      "newapi-at",
			"access_expires_at": time.Now().Add(time.Hour).Unix(),
			"user":              map[string]any{"id": 9},
		})
	})
	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		qpu := s.quotaPerUnit
		price := s.price
		ann := s.announcements
		s.mu.Unlock()
		ok(w, map[string]any{
			"quota_per_unit": qpu,
			"price":          price,
			"announcements":  ann,
		})
	})
	mux.HandleFunc("/api/user/self", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		quota := s.selfQuota
		used := s.selfUsed
		s.mu.Unlock()
		payload := map[string]any{"id": 9, "username": "monitor"}
		if quota != nil {
			payload["quota"] = *quota
		}
		if used != nil {
			payload["used_quota"] = *used
		}
		ok(w, payload)
	})
	mux.HandleFunc("/api/user/self/groups", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		g := s.groups
		s.mu.Unlock()
		ok(w, g)
	})
	mux.HandleFunc("/api/log/self/stat", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.statLastQuery = r.URL.RawQuery
		status := s.statStatus
		msg := s.statMessage
		q := s.statQuota
		s.mu.Unlock()
		if status >= 400 {
			fail(w, status, msg)
			return
		}
		var v float64
		if q != nil {
			v = *q
		}
		ok(w, map[string]any{"quota": v, "rpm": 0, "tpm": 0})
	})
	mux.HandleFunc("/api/token/", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		byID := s.tokenByID
		items := s.tokens
		s.mu.Unlock()
		if strings.TrimPrefix(r.URL.Path, "/api/token/") == "" {
			ok(w, map[string]any{"items": items, "total": len(items)})
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/api/token/")
		tok, found := byID[id]
		if !found {
			fail(w, http.StatusNotFound, "令牌不存在")
			return
		}
		ok(w, tok)
	})
	mux.HandleFunc("/api/notice", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		text := s.noticeText
		s.mu.Unlock()
		ok(w, text)
	})
	return mux
}

func gc320KNewAPICfg(srv *httptest.Server) *UpMonChannelConfig {
	return &UpMonChannelConfig{
		ID:         2,
		Type:       UpMonTypeNewAPI,
		SiteURL:    srv.URL,
		Username:   "monitor",
		Password:   "test-password-not-secret",
		Timezone:   "Asia/Shanghai",
		HTTPClient: &http.Client{Timeout: 2 * time.Second},
	}
}

// K03：NewAPI 按 quota 单位与组比例折算；非 1 样本对齐；缺换算依据标原单位不猜美元。
func TestGC320K03NewAPIQuotaUnits(t *testing.T) {
	state := &gc320KNewAPIServer{
		quotaPerUnit: 500000,
		price:        1,
		selfQuota:    upMonFloat(2500000), // 5 USD
		selfUsed:     upMonFloat(1000000), // 2 USD
		groups: map[string]any{
			"default": map[string]any{"ratio": 1.5, "desc": "默认"},
			"auto":    map[string]any{"ratio": "自动", "desc": "自动分组"},
			"vip":     map[string]any{"ratio": 0.8, "desc": "VIP"},
		},
		statQuota: upMonFloat(150000), // 0.3 USD
	}
	srv := httptest.NewServer(state.handler(t))
	defer srv.Close()
	conn, err := UpMonConnectorFor(UpMonTypeNewAPI)
	require.NoError(t, err)
	cfg := gc320KNewAPICfg(srv)
	ctx := context.Background()

	sess, err := conn.Login(ctx, cfg)
	require.NoError(t, err)
	require.Equal(t, "newapi-at", sess.AccessToken)
	require.Equal(t, "rt-newapi", sess.RefreshToken, "刷新令牌必须来自 Set-Cookie new_api_refresh")
	require.Equal(t, "9", sess.UserID)

	bal, err := conn.GetBalance(ctx, cfg, sess)
	require.NoError(t, err)
	require.NotNil(t, bal.Balance)
	require.Equal(t, 5.0, *bal.Balance, "2500000/500000 = 5 USD")
	require.Equal(t, "USD", bal.Currency)

	costs, err := conn.GetCosts(ctx, cfg, sess)
	require.NoError(t, err)
	require.NotNil(t, costs.TodayCost)
	require.Equal(t, 0.3, *costs.TodayCost, "150000/500000 = 0.3 USD")
	require.NotNil(t, costs.TotalCost)
	require.Equal(t, 2.0, *costs.TotalCost, "used_quota 1000000/500000 = 2 USD")
	require.Contains(t, state.statLastQuery, "type=0")
	require.Contains(t, state.statLastQuery, "token_name=")

	// 组比例：数字 ratio 直接生效；非数字 "自动" 标 invalid_ratio 且不伪造 0
	rates, err := conn.GetGroupRates(ctx, cfg, sess, nil)
	require.NoError(t, err)
	require.Equal(t, UpMonOverrideFreshEmpty, rates.OverrideState)
	byName := map[string]UpMonGroupRate{}
	for _, g := range rates.Groups {
		byName[g.Name] = g
	}
	require.Equal(t, 1.5, *byName["default"].EffectiveRate)
	require.Equal(t, 0.8, *byName["vip"].EffectiveRate)
	auto := byName["auto"]
	require.Nil(t, auto.EffectiveRate, "非数字 ratio 不得伪造 0 倍率")
	require.Nil(t, auto.BaseRate)
	require.Equal(t, UpMonRateSourceRatioInvalid, auto.RateSource)
	require.Contains(t, auto.Reason, "not numeric")

	// 非 1 充值折算：price=0.5 → 1/price = 2，divide → 余额减半
	state.mu.Lock()
	state.price = 0.5
	state.mu.Unlock()
	balScaled, err := conn.GetBalance(ctx, cfg, sess)
	require.NoError(t, err)
	require.NotNil(t, balScaled.Balance)
	require.Equal(t, 2.5, *balScaled.Balance, "5 / (1/0.5=2) = 2.5")

	// 缺 quota_per_unit → 标原单位 quota，不猜美元
	state.mu.Lock()
	state.quotaPerUnit = 0
	state.mu.Unlock()
	balQuota, err := conn.GetBalance(ctx, cfg, sess)
	require.NoError(t, err)
	require.NotNil(t, balQuota.Balance)
	require.Equal(t, "quota", balQuota.Currency, "缺换算依据时必须标原单位")

	// 缺 quota 字段 → nil + 原因，不得当 0
	state.mu.Lock()
	state.quotaPerUnit = 500000
	state.selfQuota = nil
	state.mu.Unlock()
	balMissing, err := conn.GetBalance(ctx, cfg, sess)
	require.NoError(t, err)
	require.Nil(t, balMissing.Balance)
	require.Contains(t, balMissing.Reason, "missing quota")
}

func TestGC320K03NewAPIRefreshPreservesSmallQuotaCosts(t *testing.T) {
	key := map[string]any{"id": 501, "name": "key-a", "status": 1}
	state := &gc320KNewAPIServer{
		selfQuota: upMonFloat(1), selfUsed: upMonFloat(1), statQuota: upMonFloat(1),
		tokens: []map[string]any{key}, tokenByID: map[string]map[string]any{"501": key},
	}
	srv := httptest.NewServer(state.handler(t))
	defer srv.Close()

	for _, tt := range []struct {
		name       string
		unit       float64
		price      float64
		multiplier *float64
		mode       string
		currency   string
		want       string
	}{
		{name: "one quota", unit: 500000, price: 1, currency: "USD", want: "0.000002"},
		{name: "price divide", unit: 500000, price: 0.5, currency: "USD", want: "0.000001"},
		{name: "price multiply", unit: 500000, price: 0.5, mode: "multiply", currency: "USD", want: "0.000004"},
		{name: "configured override", unit: 500000, price: 0.5, multiplier: upMonFloat(4), currency: "USD", want: "0.0000005"},
		{name: "no price", unit: 500000, currency: "USD", want: "0.000002"},
		{name: "no divisor", price: 0.5, currency: "quota", want: "1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			state.mu.Lock()
			state.quotaPerUnit, state.price = tt.unit, tt.price
			state.mu.Unlock()

			cfg := gc320KNewAPICfg(srv)
			cfg.RechargeMultiplier, cfg.RechargeMultiplierMode = tt.multiplier, tt.mode
			refresh := UpMonRefreshService{Now: func() time.Time { return time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC) }}
			result := refresh.collect(context.Background(), &UpMonRefreshChannel{
				Config: *cfg, BoundRemoteIDs: []int64{501}, IgnoreAnnouncements: true,
			}, "")
			require.NotNil(t, result.Costs)
			require.Equal(t, tt.currency, result.Costs.Currency)
			require.NotNil(t, result.Costs.TodayCostDecimal)
			require.NotNil(t, result.Costs.TotalCostDecimal)
			require.Equal(t, tt.want, result.Costs.TodayCostDecimal.String())
			require.Equal(t, tt.want, result.Costs.TotalCostDecimal.String())
			require.Len(t, result.KeyDebits, 1)
			require.Equal(t, tt.currency, result.KeyDebits[0].Currency)
			require.NotNil(t, result.KeyDebits[0].AmountDecimal)
			require.Equal(t, tt.want, result.KeyDebits[0].AmountDecimal.String())
			if tt.name == "one quota" {
				require.Equal(t, upMonFloat(0), result.Balance.Balance)
			}
		})
	}
}

// K04：NewAPI 逐 Key 只能按 token_name 汇总；同名不唯一 → null+原因；
// 逐日不可用明确 unavailable；不得用 tokens.used_quota 冒充区间实扣。
func TestGC320K04NewAPIKeyFilteredDebit(t *testing.T) {
	state := &gc320KNewAPIServer{
		quotaPerUnit: 500000,
		price:        1,
		selfQuota:    upMonFloat(1000000),
		selfUsed:     upMonFloat(500000),
		groups:       map[string]any{"default": map[string]any{"ratio": 1}},
		statQuota:    upMonFloat(250000), // 0.5 USD
		tokens: []map[string]any{
			{"id": 501, "name": "key-a ", "used_quota": 999999},
			{"id": 502, "name": "key-b", "used_quota": 0},
			{"id": 503, "name": "dup", "used_quota": 1},
			{"id": 504, "name": "dup", "used_quota": 2},
		},
		tokenByID: map[string]map[string]any{
			"501": {"id": 501, "name": "key-a ", "used_quota": 999999},
			"502": {"id": 502, "name": "key-b", "used_quota": 0},
			"503": {"id": 503, "name": "dup", "used_quota": 1},
			"504": {"id": 504, "name": "dup", "used_quota": 2},
		},
	}
	srv := httptest.NewServer(state.handler(t))
	defer srv.Close()
	conn, err := UpMonConnectorFor(UpMonTypeNewAPI)
	require.NoError(t, err)
	cfg := gc320KNewAPICfg(srv)
	sess := &UpMonSession{AccessToken: "newapi-at", UserID: "9"}
	ctx := context.Background()

	// 唯一名称 → 按 token_name 汇总 quota 换美元（0.25/0.5=0.5 USD），不是 used_quota
	debit, err := conn.GetKeyDebit(ctx, cfg, sess, 501, "2026-12-01", "2026-12-24", "Asia/Shanghai")
	require.NoError(t, err)
	require.NotNil(t, debit.Amount)
	require.Equal(t, 0.5, *debit.Amount)
	require.False(t, debit.Cumulative)
	require.Contains(t, debit.WindowLabel, "2026-12-01..2026-12-24")
	require.Contains(t, state.statLastQuery, "token_name=key-a+")
	require.NotContains(t, state.statLastQuery, "api_key_id")

	// 真实零：stat quota = 0 → 非 nil 的 0
	state.mu.Lock()
	state.statQuota = upMonFloat(0)
	state.mu.Unlock()
	zero, err := conn.GetKeyDebit(ctx, cfg, sess, 502, "2026-12-24", "2026-12-24", "Asia/Shanghai")
	require.NoError(t, err)
	require.NotNil(t, zero.Amount)
	require.Equal(t, 0.0, *zero.Amount)

	// 同名不唯一 → nil + 原因（不得串计）
	dup, err := conn.GetKeyDebit(ctx, cfg, sess, 503, "2026-12-01", "2026-12-24", "Asia/Shanghai")
	require.NoError(t, err)
	require.Nil(t, dup.Amount)
	require.Contains(t, dup.Reason, "not unique")

	// 无权限（403 stat）→ nil + 原因，不退化 0
	state.mu.Lock()
	state.statQuota = upMonFloat(1)
	state.statStatus = http.StatusForbidden
	state.statMessage = "无权访问"
	state.mu.Unlock()
	denied, err := conn.GetKeyDebit(ctx, cfg, sess, 501, "2026-12-01", "2026-12-24", "Asia/Shanghai")
	require.NoError(t, err)
	require.Nil(t, denied.Amount)
	require.Contains(t, denied.Reason, "rejected or out of allowed range")

	// 超时间窗（max_range_days）→ out_of_range 归类，仍 nil + 原因
	state.mu.Lock()
	state.statStatus = http.StatusBadRequest
	state.statMessage = "The time range cannot exceed 365 days"
	state.mu.Unlock()
	outOfRange, err := conn.GetKeyDebit(ctx, cfg, sess, 501, "2020-01-01", "2026-12-24", "Asia/Shanghai")
	require.NoError(t, err)
	require.Nil(t, outOfRange.Amount)
	require.Contains(t, outOfRange.Reason, "rejected or out of allowed range")

	// 逐日不可用 → unavailable（不得虚构 0 序列）
	_, dailyErr := conn.GetKeyDaily(ctx, cfg, sess, 501, 7, "Asia/Shanghai")
	require.Error(t, dailyErr)
	require.Equal(t, UpMonErrUnavailable, UpMonErrorKindOf(dailyErr))

	// 30 天窗口：显式区间实扣 + 标 rolling_30d 非累计
	state.mu.Lock()
	state.statStatus = 0
	state.statMessage = ""
	state.statQuota = upMonFloat(500000) // 1 USD
	state.mu.Unlock()
	cfg.Now = func() time.Time { return time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC) }
	rolling, err := conn.GetKeysRolling30d(ctx, cfg, sess, []int64{501}, "Asia/Shanghai")
	require.NoError(t, err)
	require.Len(t, rolling, 1)
	require.Equal(t, UpMonKeyScopeRolling30d, rolling[0].Scope)
	require.False(t, rolling[0].Cumulative)
	require.Contains(t, rolling[0].WindowLabel, "30 天")
	require.NotNil(t, rolling[0].Amount)
	require.Equal(t, 1.0, *rolling[0].Amount)

	// 订阅接口不可用 → unavailable
	_, subErr := conn.GetSubscriptionUsage(ctx, cfg, sess)
	require.Error(t, subErr)
	require.Equal(t, UpMonErrUnavailable, UpMonErrorKindOf(subErr))
}

// K05：公告合并 /api/status.announcements 与 /api/notice；同一内容不重复；空则空。
func TestGC320K05NewAPIAnnouncements(t *testing.T) {
	state := &gc320KNewAPIServer{
		quotaPerUnit: 500000,
		groups:       map[string]any{"default": map[string]any{"ratio": 1}},
		announcements: []map[string]any{
			{"id": 11, "title": "维护通知", "content": "今晚维护", "type": "warning", "publishDate": "2026-12-20"},
			{"id": 0, "title": "", "content": "", "type": ""},
		},
		noticeText: "充值通道已恢复",
	}
	srv := httptest.NewServer(state.handler(t))
	defer srv.Close()
	conn, err := UpMonConnectorFor(UpMonTypeNewAPI)
	require.NoError(t, err)
	cfg := gc320KNewAPICfg(srv)
	sess := &UpMonSession{AccessToken: "newapi-at", UserID: "9"}
	items, err := conn.GetAnnouncements(context.Background(), cfg, sess)
	require.NoError(t, err)
	require.Len(t, items, 2, "空标题空正文项必须跳过")
	require.Equal(t, "newapi-status-11", items[0].SourceKey)
	require.Equal(t, "维护通知", items[0].Title)
	require.NotNil(t, items[0].PublishedAt)
	require.Equal(t, "公告", items[1].Title)
	require.Equal(t, "充值通道已恢复", items[1].Content)
	require.True(t, strings.HasPrefix(items[1].SourceKey, "newapi-notice-"))

	// 站点无公告 → 空切片而非错误
	state.mu.Lock()
	state.announcements = nil
	state.noticeText = ""
	state.mu.Unlock()
	empty, err := conn.GetAnnouncements(context.Background(), cfg, sess)
	require.NoError(t, err)
	require.Empty(t, empty)
}

func TestGC320K05NewAPIAnnouncementAvailability(t *testing.T) {
	for _, tc := range []struct {
		name         string
		statusCode   int
		statusData   string
		noticeCode   int
		noticeData   string
		wantAbsent   bool
		wantError    UpMonErrorKind
		wantContents []string
	}{
		{name: "null notice", statusCode: 200, statusData: "{}", noticeCode: 200, noticeData: "null"},
		{name: "invalid notice", statusCode: 404, noticeCode: 200, noticeData: `{"unexpected":true}`, wantError: UpMonErrInvalidResponse},
		{name: "feature absent", statusCode: 404, noticeCode: 404, wantAbsent: true},
		{name: "failed reads", statusCode: 503, noticeCode: 404, wantError: UpMonErrUpstream5xx},
		{name: "notice only", statusCode: 404, noticeCode: 200, noticeData: `"upstream notice"`, wantContents: []string{"upstream notice"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				code, data := tc.statusCode, tc.statusData
				if r.URL.Path == "/api/notice" {
					code, data = tc.noticeCode, tc.noticeData
				}
				w.WriteHeader(code)
				if code == http.StatusOK {
					_, _ = w.Write([]byte(`{"success":true,"data":` + data + "}"))
				}
			}))
			defer srv.Close()
			items, err := (&upMonNewAPIConnector{}).GetAnnouncements(context.Background(), gc320KNewAPICfg(srv), nil)
			if tc.wantError != "" {
				require.Equal(t, tc.wantError, UpMonErrorKindOf(err))
				require.Nil(t, items)
				return
			}
			require.NoError(t, err)
			if tc.wantAbsent {
				require.Nil(t, items)
				return
			}
			require.NotNil(t, items)
			require.Len(t, items, len(tc.wantContents))
			for i, content := range tc.wantContents {
				require.Equal(t, content, items[i].Content)
			}
		})
	}
}

// K06：NewAPI 登录失败/2FA/验证码分类清晰。
func TestGC320K06NewAPILoginFailures(t *testing.T) {
	state := &gc320KNewAPIServer{}
	srv := httptest.NewServer(state.handler(t))
	defer srv.Close()
	conn, err := UpMonConnectorFor(UpMonTypeNewAPI)
	require.NoError(t, err)
	cfg := gc320KNewAPICfg(srv)
	ctx := context.Background()

	state.mu.Lock()
	state.loginEnvelope = map[string]any{"success": false, "message": "需要 2FA 验证"}
	state.mu.Unlock()
	_, err2fa := conn.Login(ctx, cfg)
	require.Error(t, err2fa)
	require.Equal(t, UpMonErrTwoFactorRequired, UpMonErrorKindOf(err2fa), "2FA 提示必须归类 two_factor_required，不能被验证码吞掉")
	require.True(t, UpMonIsLoginFailure(err2fa))

	state.mu.Lock()
	state.loginEnvelope = map[string]any{"success": false, "message": "turnstile 校验失败"}
	state.mu.Unlock()
	_, errCaptcha := conn.Login(ctx, cfg)
	require.Error(t, errCaptcha)
	require.Equal(t, UpMonErrCaptchaRequired, UpMonErrorKindOf(errCaptcha))
	require.True(t, UpMonIsLoginFailure(errCaptcha))

	state.mu.Lock()
	state.loginEnvelope = map[string]any{"success": true, "data": map[string]any{"require_2fa": true}}
	state.mu.Unlock()
	_, errRequire2FA := conn.Login(ctx, cfg)
	require.Error(t, errRequire2FA)
	require.Equal(t, UpMonErrTwoFactorRequired, UpMonErrorKindOf(errRequire2FA))

	state.mu.Lock()
	state.loginEnvelope = nil
	state.loginStatus = http.StatusUnauthorized
	state.mu.Unlock()
	_, err401 := conn.Login(ctx, cfg)
	require.Error(t, err401)
	require.True(t, UpMonIsLoginFailure(err401))
	require.NotContains(t, err401.Error(), "test-password-not-secret")
}

func TestGC320R16NewAPIKeyListCompatibility(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/api/token/" || q.Get("size") != "100" || q.Get("page_size") != "100" {
			w.WriteHeader(400)
			return
		}
		var data []map[string]any
		switch q.Get("p") {
		case "0":
			data = []map[string]any{{"id": 42, "key": "sk-sensitive-5678", "status": 1, "name": "shared"}}
		case "1":
			data = []map[string]any{{"id": 45, "key": "x", "status": 2, "name": "inactive"}}
		case "2":
			data = []map[string]any{}
		default:
			w.WriteHeader(400)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": data})
	}))
	defer server.Close()
	refs, err := readUpMonKeyReferences(context.Background(), gc320KNewAPICfg(server), &UpMonSession{AccessToken: "mock"})
	require.NoError(t, err)
	require.Len(t, refs, 2)
	require.Equal(t, "***5678", refs[0].MaskedRef)
	require.Equal(t, "active", refs[0].Status)
	require.Equal(t, "removed", refs[1].Status)
	require.Equal(t, "*** (#45)", refs[1].MaskedRef)
}
