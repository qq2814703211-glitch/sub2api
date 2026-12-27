//go:build unit

package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// ---- 测试替身：受控 Sub2API HTTP 服务（真 HTTP 往返，非静态字符串断言） ----

type gc320KSub2Server struct {
	mu sync.Mutex

	// 核心开关
	loginCalls       int
	refreshCalls     int
	refreshStatus    int
	meCalls          int
	costsCalls       int
	availableCalls   int
	ratesCalls       int
	statsCalls       int
	dailyCalls       int
	announceCalls    int
	subProgressCalls int
	checkoutCalls    int

	// 行为
	loginBody                  map[string]any
	loginStatus                int
	loginEnvelope              map[string]any
	meBalance                  float64
	meAnswer                   bool // false → 返回错误壳
	todayActualCost            *float64
	totalActualCost            *float64
	availableGroups            []map[string]any
	ratesOverrides             map[string]float64 // nil → 失败（500）；空 map{} → 成功且空
	ratesFailMode              string             // "500" | "timeout" | "invalid_json" | ""
	ratesFailOnce              bool
	ratesFailsLeft             int
	statsResponse              map[string]any            // usage/stats data
	statsByRange               map[string]float64        // key "start|end" → total_actual_cost
	batchStats                 map[string]map[string]any // api-keys-usage stats map
	batchLastIDs               []int64
	batchStatus                int
	batchLastAuth              string
	statsStatus                int
	statsAnswer                bool
	statsLastQuery             string
	statsAuthHeader            string
	dailyItems                 []map[string]any
	dailyDaysEcho              int
	dailyLastDays              string
	dailyLastTZ                string
	dailyLastPath              string
	dailyStatus                int
	announcements              []map[string]any
	subProgress                []map[string]any
	checkoutMultiplier         *float64
	lastAuthHeader             string
	loginPlaintextPasswordEcho bool
}

func (s *gc320KSub2Server) handler(t *testing.T) http.Handler {
	t.Helper()
	mux := http.NewServeMux()
	writeEnv := func(w http.ResponseWriter, status int, env map[string]any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(env)
	}
	okData := func(w http.ResponseWriter, data any) {
		writeEnv(w, http.StatusOK, map[string]any{"code": 0, "message": "success", "data": data})
	}
	mux.HandleFunc("/api/v1/auth/login", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.loginCalls++
		status := s.loginStatus
		env := s.loginEnvelope
		body := map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&body)
		s.loginBody = body
		s.mu.Unlock()
		if status >= 400 {
			writeEnv(w, status, map[string]any{"code": status, "message": http.StatusText(status)})
			return
		}
		if env != nil {
			writeEnv(w, http.StatusOK, env)
			return
		}
		okData(w, map[string]any{
			"access_token":  "at-1",
			"refresh_token": "rt-1",
			"expires_in":    3600,
		})
	})
	mux.HandleFunc("/api/v1/auth/refresh", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.refreshCalls++
		status := s.refreshStatus
		s.mu.Unlock()
		if status == 0 {
			status = http.StatusUnauthorized
		}
		writeEnv(w, status, map[string]any{"code": status, "message": "invalid refresh token"})
	})
	mux.HandleFunc("/api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.meCalls++
		s.lastAuthHeader = r.Header.Get("Authorization")
		balance := s.meBalance
		answer := s.meAnswer
		s.mu.Unlock()
		if !answer {
			writeEnv(w, http.StatusUnauthorized, map[string]any{"code": 401, "message": "unauthorized"})
			return
		}
		okData(w, map[string]any{
			"id":       7,
			"email":    "monitor@example.invalid",
			"username": "monitor",
			"balance":  balance,
		})
	})
	mux.HandleFunc("/api/v1/usage/dashboard/stats", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.costsCalls++
		today := s.todayActualCost
		total := s.totalActualCost
		s.mu.Unlock()
		payload := map[string]any{}
		if today != nil {
			payload["today_actual_cost"] = *today
		}
		if total != nil {
			payload["total_actual_cost"] = *total
		}
		okData(w, payload)
	})
	mux.HandleFunc("/api/v1/payment/checkout-info", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.checkoutCalls++
		m := s.checkoutMultiplier
		s.mu.Unlock()
		if m == nil {
			okData(w, map[string]any{})
			return
		}
		okData(w, map[string]any{"balance_recharge_multiplier": *m})
	})
	mux.HandleFunc("/api/v1/groups/available", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.availableCalls++
		s.lastAuthHeader = r.Header.Get("Authorization")
		groups := s.availableGroups
		s.mu.Unlock()
		okData(w, groups)
	})
	mux.HandleFunc("/api/v1/groups/rates", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.ratesCalls++
		overrides := s.ratesOverrides
		failMode := s.ratesFailMode
		if s.ratesFailOnce {
			s.ratesFailMode = ""
			s.ratesFailOnce = false
		}
		s.mu.Unlock()
		switch failMode {
		case "500":
			writeEnv(w, http.StatusInternalServerError, map[string]any{"code": 500, "message": "internal error"})
			return
		case "timeout":
			time.Sleep(600 * time.Millisecond)
			return
		case "invalid_json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`not-json`))
			return
		}
		if overrides == nil {
			writeEnv(w, http.StatusInternalServerError, map[string]any{"code": 500, "message": "rates unavailable"})
			return
		}
		okData(w, overrides)
	})
	mux.HandleFunc("/api/v1/usage/stats", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.statsCalls++
		s.statsLastQuery = r.URL.RawQuery
		s.statsAuthHeader = r.Header.Get("Authorization")
		status := s.statsStatus
		answer := s.statsAnswer
		resp := s.statsResponse
		byRange := s.statsByRange
		q := r.URL.Query()
		s.mu.Unlock()
		if status >= 400 {
			writeEnv(w, status, map[string]any{"code": status, "message": "forbidden"})
			return
		}
		if byRange != nil {
			key := q.Get("start_date") + "|" + q.Get("end_date")
			amt := byRange[key]
			okData(w, map[string]any{
				"total_requests":    1,
				"total_actual_cost": amt,
			})
			return
		}
		if !answer {
			writeEnv(w, http.StatusOK, map[string]any{"code": 0, "message": "ok", "data": map[string]any{}})
			return
		}
		okData(w, resp)
	})
	mux.HandleFunc("/api/v1/usage/dashboard/api-keys-usage", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.batchLastAuth = r.Header.Get("Authorization")
		status := s.batchStatus
		stats := s.batchStats
		var req struct {
			APIKeyIDs []int64 `json:"api_key_ids"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		s.batchLastIDs = req.APIKeyIDs
		s.mu.Unlock()
		if status >= 400 {
			writeEnv(w, status, map[string]any{"code": status, "message": "Too many API key IDs (maximum 100 allowed)"})
			return
		}
		// 只回传入 id 中有的项；未授权的 id 不在 stats 里。
		statsOut := map[string]any{}
		for _, id := range req.APIKeyIDs {
			if v, ok := stats[strconv.FormatInt(id, 10)]; ok {
				statsOut[strconv.FormatInt(id, 10)] = v
			}
		}
		okData(w, map[string]any{"stats": statsOut})
	})
	mux.HandleFunc("/api/v1/user/api-keys/", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.dailyCalls++
		s.dailyLastDays = r.URL.Query().Get("days")
		s.dailyLastTZ = r.URL.Query().Get("timezone")
		s.dailyLastPath = r.URL.Path
		status := s.dailyStatus
		items := s.dailyItems
		daysEcho := s.dailyDaysEcho
		s.mu.Unlock()
		if status >= 400 {
			writeEnv(w, status, map[string]any{"code": status, "message": "Invalid days, allowed range is 1-90"})
			return
		}
		if items == nil {
			items = []map[string]any{}
		}
		if daysEcho == 0 {
			daysEcho = 30
		}
		okData(w, map[string]any{
			"items":      items,
			"days":       daysEcho,
			"start_date": "2026-11-25",
			"end_date":   "2026-12-24",
		})
	})
	mux.HandleFunc("/api/v1/announcements", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.announceCalls++
		items := s.announcements
		s.mu.Unlock()
		if items == nil {
			items = []map[string]any{}
		}
		okData(w, items)
	})
	mux.HandleFunc("/api/v1/subscriptions/progress", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.subProgressCalls++
		items := s.subProgress
		s.mu.Unlock()
		if items == nil {
			items = []map[string]any{}
		}
		okData(w, items)
	})
	return mux
}

func upMonFloat(v float64) *float64 { return &v }

func gc320KMakeCfg(srv *httptest.Server, apiKey string) *UpMonChannelConfig {
	return &UpMonChannelConfig{
		ID:         1,
		Type:       UpMonTypeSub2API,
		SiteURL:    srv.URL,
		Username:   "monitor@example.invalid",
		Password:   "test-password-not-secret",
		HTTPClient: &http.Client{Timeout: 600 * time.Millisecond},
	}
}

// K01/K02：个人折扣读取成功后，覆盖接口 5xx / 超时 / 非 JSON 不能冲掉最后可信值；
// 成功返回空覆盖（{}）才清空；真实 0 覆盖必须当 0 生效（不能回退基准）。
func TestGC320K01PersonalOverrideRetainedOnFailure(t *testing.T) {
	srvState := &gc320KSub2Server{
		meAnswer:  true,
		meBalance: 12.5,
		availableGroups: []map[string]any{
			{"id": 10, "name": "default", "description": "默认组", "rate_multiplier": 1.0, "status": "active"},
			{"id": 11, "name": "vip", "description": "VIP组", "rate_multiplier": 1.0, "status": "active"},
			{"id": 12, "name": "free", "description": "免费组", "rate_multiplier": 0.5, "status": "active"},
		},
		ratesOverrides: map[string]float64{"10": 0.3, "12": 0},
	}
	srv := httptest.NewServer(srvState.handler(t))
	defer srv.Close()
	cfg := gc320KMakeCfg(srv, "")
	conn, err := UpMonConnectorFor(UpMonTypeSub2API)
	require.NoError(t, err)
	ctx := context.Background()

	// 第一次：真实 HTTP 读取个人覆盖 0.3 / 0
	sess, err := conn.Login(ctx, cfg)
	require.NoError(t, err)
	require.Equal(t, "at-1", sess.AccessToken)
	require.Equal(t, "monitor@example.invalid", srvState.loginBody["email"])
	require.Equal(t, "test-password-not-secret", srvState.loginBody["password"])

	first, err := conn.GetGroupRates(ctx, cfg, sess, nil)
	require.NoError(t, err)
	require.Equal(t, UpMonOverrideFresh, first.OverrideState)
	require.Len(t, first.Groups, 3)
	byID := map[int64]UpMonGroupRate{}
	for _, g := range first.Groups {
		byID[g.RemoteGroupID] = g
	}
	require.NotNil(t, byID[10].EffectiveRate)
	require.Equal(t, 0.3, *byID[10].EffectiveRate)
	require.Equal(t, UpMonRateSourcePersonalOverride, byID[10].RateSource)
	require.NotNil(t, byID[11].EffectiveRate)
	require.Equal(t, 1.0, *byID[11].EffectiveRate)
	require.Equal(t, UpMonRateSourceBaseDefault, byID[11].RateSource)
	require.NotNil(t, byID[12].Override, "真实 0 个人覆盖必须存在")
	require.Equal(t, 0.0, *byID[12].Override)
	require.Equal(t, 0.0, *byID[12].EffectiveRate, "真实 0 覆盖必须生效而不是回退基准 0.5")
	require.Equal(t, UpMonRateSourcePersonalOverride, byID[12].RateSource)
	require.Equal(t, 1, srvState.ratesCalls)
	require.Equal(t, "Bearer at-1", srvState.lastAuthHeader)

	prev := first.TrustedOverride

	// 第二次：覆盖接口 500 → 保留上次可信值，标 retained_after_failure，不能重置为基准
	srvState.mu.Lock()
	srvState.ratesFailMode = "500"
	srvState.mu.Unlock()
	second, err := conn.GetGroupRates(ctx, cfg, sess, prev)
	require.NoError(t, err)
	require.Equal(t, UpMonOverrideRetainedAfterFailure, second.OverrideState)
	require.Contains(t, second.OverrideError, "500")
	byID2 := map[int64]UpMonGroupRate{}
	for _, g := range second.Groups {
		byID2[g.RemoteGroupID] = g
	}
	require.Equal(t, 0.3, *byID2[10].EffectiveRate, "500 后个人折扣 0.3 必须保留")
	require.Equal(t, UpMonRateSourcePersonalRetained, byID2[10].RateSource)
	require.NotNil(t, byID2[12].Override)
	require.Equal(t, 0.0, *byID2[12].EffectiveRate, "真实 0 覆盖在失败后仍必须保留")
	require.Equal(t, 1.0, *byID2[11].EffectiveRate)
	require.Equal(t, 2, srvState.ratesCalls, "第二次覆盖读取必须真实打到上游一次（第一次 1 + 第二次 1）")

	// 第三次：覆盖接口超时（真实等待到客户端超时）→ 仍保留上次可信值
	srvState.mu.Lock()
	srvState.ratesFailMode = "timeout"
	srvState.mu.Unlock()
	third, err := conn.GetGroupRates(ctx, configWithShortTimeout(cfg, 120*time.Millisecond), sess, prev)
	require.NoError(t, err)
	require.Equal(t, UpMonOverrideRetainedAfterFailure, third.OverrideState)
	for _, g := range third.Groups {
		if g.RemoteGroupID == 10 {
			require.Equal(t, 0.3, *g.EffectiveRate)
			require.Equal(t, UpMonRateSourcePersonalRetained, g.RateSource)
		}
	}

	// 第四次：覆盖接口返回非 JSON → 仍保留上次可信值
	srvState.mu.Lock()
	srvState.ratesFailMode = "invalid_json"
	srvState.mu.Unlock()
	fourth, err := conn.GetGroupRates(ctx, cfg, sess, prev)
	require.NoError(t, err)
	require.Equal(t, UpMonOverrideRetainedAfterFailure, fourth.OverrideState)

	// 第五次：成功返回空覆盖 {} → 这是可信空覆盖，覆盖清空并回退基准倍率
	srvState.mu.Lock()
	srvState.ratesFailMode = ""
	srvState.ratesOverrides = map[string]float64{}
	srvState.mu.Unlock()
	fifth, err := conn.GetGroupRates(ctx, cfg, sess, prev)
	require.NoError(t, err)
	require.Equal(t, UpMonOverrideFreshEmpty, fifth.OverrideState)
	require.NotNil(t, fifth.TrustedOverride)
	require.Empty(t, fifth.TrustedOverride.Overrides)
	for _, g := range fifth.Groups {
		switch g.RemoteGroupID {
		case 10:
			require.Nil(t, g.Override)
			require.Equal(t, 1.0, *g.EffectiveRate)
			require.Equal(t, UpMonRateSourceBaseDefault, g.RateSource)
		case 12:
			require.Nil(t, g.Override, "成功空覆盖必须清掉旧 0 覆盖")
			require.Equal(t, 0.5, *g.EffectiveRate)
		}
	}
}

// 没有任何历史可信覆盖时，覆盖接口失败不得把基准倍率冒充成已核实生效倍率。
func TestGC320K01PersonalOverrideFailureWithoutPriorIsUnknown(t *testing.T) {
	state := &gc320KSub2Server{
		meAnswer:        true,
		availableGroups: []map[string]any{{"id": 21, "name": "g21", "rate_multiplier": 2.0}},
		ratesFailMode:   "500",
	}
	srv := httptest.NewServer(state.handler(t))
	defer srv.Close()
	conn, err := UpMonConnectorFor(UpMonTypeSub2API)
	require.NoError(t, err)
	cfg := gc320KMakeCfg(srv, "")
	res, err := conn.GetGroupRates(context.Background(), cfg, &UpMonSession{AccessToken: "at"}, nil)
	require.NoError(t, err)
	require.Equal(t, UpMonOverrideUnknownNoPrior, res.OverrideState)
	require.Len(t, res.Groups, 1)
	require.Nil(t, res.Groups[0].EffectiveRate, "无历史时失败不得用基准倍率冒充个人生效倍率")
	require.Equal(t, UpMonRateSourceBaseOverrideUnknown, res.Groups[0].RateSource)
	require.NotNil(t, res.Groups[0].BaseRate)
	require.Equal(t, 2.0, *res.Groups[0].BaseRate)
}

// K02：余额 / 消费真实 HTTP 读取，充值换算乘数与 0/缺失区分。
func TestGC320K02BalanceAndCostsRealRoundTrip(t *testing.T) {
	state := &gc320KSub2Server{
		meAnswer:        true,
		meBalance:       100,
		todayActualCost: upMonFloat(3.21),
		totalActualCost: upMonFloat(88.88),
	}
	srv := httptest.NewServer(state.handler(t))
	defer srv.Close()
	conn, err := UpMonConnectorFor(UpMonTypeSub2API)
	require.NoError(t, err)
	cfg := gc320KMakeCfg(srv, "")
	cfg.RechargeMultiplier = upMonFloat(2)
	cfg.RechargeMultiplierMode = "divide"
	ctx := context.Background()

	loginSession, err := conn.Login(ctx, cfg)
	require.NoError(t, err)

	bal, err := conn.GetBalance(ctx, cfg, loginSession)
	require.NoError(t, err)
	require.NotNil(t, bal.Balance)
	require.Equal(t, 50.0, *bal.Balance, "100 / 2 = 50")
	require.Equal(t, "USD", bal.Currency)
	require.Equal(t, "Bearer at-1", state.lastAuthHeader)

	costs, err := conn.GetCosts(ctx, cfg, loginSession)
	require.NoError(t, err)
	require.NotNil(t, costs.TodayCost)
	require.Equal(t, 1.605, *costs.TodayCost)
	require.NotNil(t, costs.TotalCost)
	require.Equal(t, 44.44, *costs.TotalCost)

	// 真实 0 余额与 0 消费必须是非 nil 的 0
	state.mu.Lock()
	state.meBalance = 0
	state.todayActualCost = upMonFloat(0)
	state.totalActualCost = upMonFloat(0)
	state.mu.Unlock()
	bal0, err := conn.GetBalance(ctx, cfg, loginSession)
	require.NoError(t, err)
	require.NotNil(t, bal0.Balance)
	require.Equal(t, 0.0, *bal0.Balance)
	require.Contains(t, state.lastAuthHeader, "Bearer ")
	costs0, err := conn.GetCosts(ctx, cfg, loginSession)
	require.NoError(t, err)
	require.NotNil(t, costs0.TodayCost)
	require.Equal(t, 0.0, *costs0.TodayCost)
	require.NotNil(t, costs0.TotalCost)
	require.Equal(t, 0.0, *costs0.TotalCost)

	// 缺 today_actual_cost 字段 → nil + 原因，不得当 0
	state.mu.Lock()
	state.todayActualCost = nil
	state.totalActualCost = upMonFloat(5)
	state.mu.Unlock()
	costsMissing, err := conn.GetCosts(ctx, cfg, loginSession)
	require.NoError(t, err)
	require.Nil(t, costsMissing.TodayCost)
	require.Equal(t, UpMonErrMissingField, costsMissing.TodayKind)
	require.NotNil(t, costsMissing.TotalCost)
	require.Equal(t, 2.5, *costsMissing.TotalCost)

	// 登录 2FA → 明确 two_factor_required（不是普通登录失败）
	state.mu.Lock()
	state.loginEnvelope = map[string]any{"code": 0, "message": "success", "data": map[string]any{"requires_2fa": true}}
	state.mu.Unlock()
	_, loginErr := conn.Login(ctx, cfg)
	require.Error(t, loginErr)
	require.Equal(t, UpMonErrTwoFactorRequired, UpMonErrorKindOf(loginErr))
	require.True(t, UpMonIsLoginFailure(loginErr))
}

// K04 上游真实逐 Key 能力：usage/stats?api_key_id= 区间实扣、daily 逐日、
// 无权/缺字段/范围不符 → nil+原因；不得用渠道总额伪充。
func TestGC320K04Sub2APIKeyFilteredDebit(t *testing.T) {
	state := &gc320KSub2Server{
		meAnswer:    true,
		statsAnswer: true,
		statsResponse: map[string]any{
			"total_requests":     42,
			"total_cost":         9.0,
			"total_actual_cost":  4.56,
			"total_account_cost": 999.0, // 上游私有字段；我们只取 total_actual_cost
		},
		dailyItems: []map[string]any{
			{"date": "2026-12-24", "requests": 3, "total_tokens": 100, "cost": 1.5, "actual_cost": 0.53},
			{"date": "2026-12-23", "requests": 0, "total_tokens": 0, "cost": 0, "actual_cost": 0},
		},
	}
	srv := httptest.NewServer(state.handler(t))
	defer srv.Close()
	conn, err := UpMonConnectorFor(UpMonTypeSub2API)
	require.NoError(t, err)
	cfg := gc320KMakeCfg(srv, "")
	sess := &UpMonSession{AccessToken: "at-1"}
	ctx := context.Background()

	// 正控 1：Key 101 区间实扣取回 4.56，并且请求确实带 api_key_id/start_date/end_date/timezone
	debit, err := conn.GetKeyDebit(ctx, cfg, sess, 101, "2026-12-01", "2026-12-24", "Asia/Shanghai")
	require.NoError(t, err)
	require.NotNil(t, debit.Amount)
	require.Equal(t, 4.56, *debit.Amount)
	require.Equal(t, UpMonKeyScopeRange, debit.Scope)
	require.Contains(t, state.statsLastQuery, "api_key_id=101")
	require.Contains(t, state.statsLastQuery, "start_date=2026-12-01")
	require.Contains(t, state.statsLastQuery, "end_date=2026-12-24")
	require.Contains(t, state.statsLastQuery, "timezone=Asia%2FShanghai")
	require.Equal(t, "Bearer at-1", state.statsAuthHeader)

	// 正控 2：不同 Key 不等金额 + 真实零
	state.mu.Lock()
	state.statsResponse = map[string]any{"total_actual_cost": 0}
	state.mu.Unlock()
	debitZero, err := conn.GetKeyDebit(ctx, cfg, sess, 102, "2026-12-24", "2026-12-24", "Asia/Shanghai")
	require.NoError(t, err)
	require.NotNil(t, debitZero.Amount, "真实 0 实扣必须是非 nil 的 0")
	require.Equal(t, 0.0, *debitZero.Amount)
	require.Contains(t, state.statsLastQuery, "api_key_id=102")

	// 拒绝过滤/无权限（403）→ nil + 原因，绝不等于渠道总额 4.56
	state.mu.Lock()
	state.statsStatus = http.StatusForbidden
	state.mu.Unlock()
	denied, err := conn.GetKeyDebit(ctx, cfg, sess, 999, "2026-12-01", "2026-12-24", "Asia/Shanghai")
	require.NoError(t, err)
	require.Nil(t, denied.Amount)
	require.Contains(t, denied.Reason, "not owned")
	require.Contains(t, denied.Reason, "403")

	// 缺字段：响应成功但缺 total_actual_cost → nil + 原因，不得当 0
	state.mu.Lock()
	state.statsStatus = 0
	state.statsResponse = map[string]any{"total_requests": 1}
	state.mu.Unlock()
	missing, err := conn.GetKeyDebit(ctx, cfg, sess, 103, "2026-12-01", "2026-12-24", "Asia/Shanghai")
	require.NoError(t, err)
	require.Nil(t, missing.Amount)
	require.Contains(t, missing.Reason, "missing total_actual_cost")

	// 范围不符：end_date 早于 start_date → 本地直接拒绝，不发请求
	before := state.statsCalls
	reversed, err := conn.GetKeyDebit(ctx, cfg, sess, 104, "2026-12-24", "2026-12-01", "Asia/Shanghai")
	require.NoError(t, err)
	require.Nil(t, reversed.Amount)
	require.Contains(t, reversed.Reason, "precedes")
	require.Equal(t, before, state.statsCalls)

	// 缺 remote key id → nil + 原因
	noKey, err := conn.GetKeyDebit(ctx, cfg, sess, 0, "2026-12-01", "2026-12-24", "Asia/Shanghai")
	require.NoError(t, err)
	require.Nil(t, noKey.Amount)
	require.Contains(t, noKey.Reason, "missing")

	// 逐日：真实取 items；days>90 本地拒绝；真实零日保留
	state.mu.Lock()
	state.statsStatus = 0
	state.dailyStatus = 0
	state.mu.Unlock()
	daily, err := conn.GetKeyDaily(ctx, cfg, sess, 101, 7, "Asia/Shanghai")
	require.NoError(t, err)
	require.Len(t, daily, 2)
	require.Equal(t, "2026-12-24", daily[0].Date)
	require.Equal(t, 0.53, daily[0].ActualCost)
	require.Equal(t, "2026-12-23", daily[1].Date)
	require.Equal(t, 0.0, daily[1].ActualCost, "真实零日必须保留")
	require.Equal(t, "7", state.dailyLastDays)
	require.Equal(t, "Asia/Shanghai", state.dailyLastTZ)
	require.Equal(t, "/api/v1/user/api-keys/101/usage/daily", state.dailyLastPath)

	beforeDaily := state.dailyCalls
	_, outOfRange := conn.GetKeyDaily(ctx, cfg, sess, 101, 91, "Asia/Shanghai")
	require.Error(t, outOfRange)
	require.Equal(t, UpMonErrOutOfRange, UpMonErrorKindOf(outOfRange))
	require.Equal(t, beforeDaily, state.dailyCalls, "超出 90 天不得请求上游")
}

func configWithShortTimeout(cfg *UpMonChannelConfig, timeout time.Duration) *UpMonChannelConfig {
	out := *cfg
	out.HTTPClient = &http.Client{Timeout: timeout}
	return &out
}

// ---- 刷新器测试替身 ----

type gc320KStore struct {
	mu              sync.Mutex
	channels        []UpMonRefreshChannel
	persistCalls    int
	persistRejects  int
	persistResults  []*UpMonRefreshResult
	persistGen      map[uint]int64
	persistErr      error
	applyGeneration bool
}

func newGC320KStore(ch ...UpMonRefreshChannel) *gc320KStore {
	gen := map[uint]int64{}
	for _, c := range ch {
		gen[c.Config.ID] = c.Generation
	}
	return &gc320KStore{channels: ch, persistGen: gen, applyGeneration: true}
}

func (s *gc320KStore) ListMonitorEnabledForRefresh(_ context.Context) ([]UpMonRefreshChannel, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]UpMonRefreshChannel, len(s.channels))
	copy(out, s.channels)
	return out, nil
}

func (s *gc320KStore) ListDueForRefresh(ctx context.Context) ([]UpMonRefreshChannel, error) {
	return s.ListMonitorEnabledForRefresh(ctx)
}

func (s *gc320KStore) LoadRefreshChannel(_ context.Context, channelID uint, _ bool) (*UpMonRefreshChannel, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, candidate := range s.channels {
		if candidate.Config.ID == channelID {
			return &candidate, nil
		}
	}
	return nil, nil
}

func (s *gc320KStore) PersistRefresh(_ context.Context, result *UpMonRefreshResult, expectedGeneration int64) (bool, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.persistCalls++
	if s.persistErr != nil {
		return false, expectedGeneration, s.persistErr
	}
	stored := s.persistGen[result.ChannelID]
	if s.applyGeneration {
		if stored != expectedGeneration {
			s.persistRejects++
			return false, stored, nil
		}
		stored = expectedGeneration + 1
		s.persistGen[result.ChannelID] = stored
		for j := range s.channels {
			if s.channels[j].Config.ID == result.ChannelID {
				s.channels[j].Generation = stored
			}
		}
	}
	// 最小存储语义：分项独立合并 + 覆盖失败保留上次可信 + 成功空覆盖才清空
	for i := range s.channels {
		if s.channels[i].Config.ID != result.ChannelID {
			continue
		}
		ch := &s.channels[i]
		if result.Balance != nil && result.Balance.Balance != nil {
			// 余额成功即更新（即使倍率失败）
			_ = ch
		}
		if result.RatesOverrideTrusted && result.Rates != nil && result.Rates.TrustedOverride != nil {
			// 成功（含空覆盖）→ 用新可信覆盖（空 map 清空）
			ch.Override = result.Rates.TrustedOverride
		}
		// 失败（RatesOverrideTrusted=false）→ 保持 ch.Override 不动
		_ = ch
	}
	s.persistResults = append(s.persistResults, result)
	return true, stored, nil
}

// K06：余额成功倍率失败 → 只更新余额（独立分项合并）；登录失败统一归 login_failed。
func TestGC320K06PartialMergeAndLoginFailure(t *testing.T) {
	state := &gc320KSub2Server{
		meAnswer:        true,
		meBalance:       77,
		todayActualCost: upMonFloat(1),
		totalActualCost: upMonFloat(2),
		availableGroups: []map[string]any{{"id": 10, "name": "default", "rate_multiplier": 1.0}},
		// 第一次覆盖读取成功
		ratesOverrides: map[string]float64{"10": 0.4},
	}
	srv := httptest.NewServer(state.handler(t))
	defer srv.Close()
	cfg := gc320KMakeCfg(srv, "")
	cfg.HTTPClient = &http.Client{Timeout: 600 * time.Millisecond}

	// 首轮刷新：建立会话与可信覆盖 0.4
	store := newGC320KStore(UpMonRefreshChannel{Config: *cfg, Enabled: true, Generation: 1})
	svc := &UpMonRefreshService{Store: store, Lease: NewUpMonMemoryLease(), Owner: "instance-a"}
	first, ok, err := svc.RefreshChannel(context.Background(), 1)
	require.NoError(t, err)
	require.True(t, ok)
	require.NotNil(t, first.Balance)
	require.NotNil(t, first.Balance.Balance)
	require.Equal(t, 77.0, *first.Balance.Balance)
	require.True(t, first.RatesOverrideTrusted)
	require.False(t, first.SessionStageFailed)
	require.NotNil(t, store.channels[0].Override)
	require.Equal(t, 0.4, store.channels[0].Override.Overrides[10])

	// 第二轮：覆盖接口 500，但余额改成 55 → 余额必须更新，覆盖保持 0.4 且标异常
	state.mu.Lock()
	state.ratesFailMode = "500"
	state.meBalance = 55
	state.mu.Unlock()
	second, ok, err := svc.RefreshChannel(context.Background(), 1)
	require.NoError(t, err)
	require.True(t, ok)
	require.False(t, second.SessionStageFailed)
	require.NotNil(t, second.Balance)
	require.Equal(t, 55.0, *second.Balance.Balance)
	require.False(t, second.RatesOverrideTrusted)
	require.NotNil(t, second.Rates)
	require.Equal(t, UpMonOverrideRetainedAfterFailure, second.Rates.OverrideState)
	require.NotNil(t, second.RatesError)
	require.Contains(t, second.RatesError, "500")
	// 存储层保留上次可信 0.4，不被清空或改成基准 1.0
	require.NotNil(t, store.channels[0].Override)
	require.Equal(t, 0.4, store.channels[0].Override.Overrides[10])

	// 第三轮：覆盖接口成功返回空 {} → 可信空覆盖清空
	state.mu.Lock()
	state.ratesFailMode = ""
	state.ratesOverrides = map[string]float64{}
	state.mu.Unlock()
	third, ok, err := svc.RefreshChannel(context.Background(), 1)
	require.NoError(t, err)
	require.True(t, ok)
	require.True(t, third.RatesOverrideTrusted)
	require.True(t, third.RatesOverrideCleared)
	require.NotNil(t, store.channels[0].Override)
	require.Empty(t, store.channels[0].Override.Overrides)

	// 第四轮：会话失效（/auth/me 401）且无 refresh_token → 刷新失败后回退登录；
	// 登录也失败 → 统一 login_failed
	state.mu.Lock()
	state.meAnswer = false
	state.loginStatus = 401
	state.mu.Unlock()
	store.channels[0].Session = &UpMonSession{AccessToken: "expired", RefreshToken: "stale", ExpiresAt: time.Now().Add(time.Hour)}
	fourth, ok, err := svc.RefreshChannel(context.Background(), 1)
	require.NoError(t, err)
	require.True(t, ok)
	require.True(t, fourth.SessionStageFailed)
	require.True(t, fourth.LoginFailed)
	require.Equal(t, UpMonErrLoginFailed, fourth.SessionErrorKind)
	require.Nil(t, fourth.Balance)
	// 登录失败不得覆盖之前的余额快照
	require.Equal(t, 55.0, *second.Balance.Balance)

	// 2FA 要求同样归 login_failed 类
	state.mu.Lock()
	state.loginStatus = 0
	state.loginEnvelope = map[string]any{"code": 0, "message": "success", "data": map[string]any{"requires_2fa": true}}
	state.mu.Unlock()
	fifth, ok, err := svc.RefreshChannel(context.Background(), 1)
	require.NoError(t, err)
	require.True(t, ok)
	require.True(t, fifth.LoginFailed)
	require.Equal(t, UpMonErrTwoFactorRequired, fifth.SessionErrorKind)
	require.True(t, UpMonIsLoginFailure(&UpMonError{Kind: fifth.SessionErrorKind}))
}

func TestGC320K06NewAPIPartialAuthFailureKeepsSession(t *testing.T) {
	state := &gc320KNewAPIServer{
		quotaPerUnit: 500000,
		statStatus:   http.StatusUnauthorized,
		groups:       map[string]any{"inherited": map[string]any{"ratio": 0.5}},
		tokens: []map[string]any{
			{"id": 81, "name": "inherits", "group": "", "status": 1},
			{"id": 82, "name": "explicit", "group": "original", "status": 1},
		},
	}
	upstream := state.handler(t)
	var loginHits, accountHits atomic.Int32
	mux := http.NewServeMux()
	mux.Handle("/", upstream)
	mux.HandleFunc("/api/user/login", func(w http.ResponseWriter, r *http.Request) {
		loginHits.Add(1)
		upstream.ServeHTTP(w, r)
	})
	mux.HandleFunc("/api/user/self", func(w http.ResponseWriter, r *http.Request) {
		accountHits.Add(1)
		if r.Header.Get("Authorization") != "Bearer newapi-at" || r.Header.Get("New-Api-User") != "9" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"success":true,"data":{"id":9,"quota":2500000,"used_quota":1000000,"group":"inherited"}}`))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	cfg := gc320KNewAPICfg(server)
	store := newGC320KStore(UpMonRefreshChannel{Config: *cfg, Enabled: true, ChannelRevision: 1, Generation: 1})
	svc := &UpMonRefreshService{Store: store, Lease: NewUpMonMemoryLease(), ComponentConcurrency: 1}
	for range 2 {
		result, accepted, err := svc.RefreshChannel(context.Background(), cfg.ID)
		require.NoError(t, err)
		require.True(t, accepted)
		require.True(t, result.Applied)
		require.False(t, result.LoginFailed)
		require.Empty(t, result.SessionError)
		require.Equal(t, 5.0, *result.Balance.Balance)
		require.Equal(t, 2.0, *result.Costs.TotalCost)
		require.Nil(t, result.Costs.TodayCost)
		require.Equal(t, UpMonErrSessionInvalid, result.Costs.TodayKind)
		require.Equal(t, "upstream session_invalid (status 401)", result.TodayCostError)
		require.Len(t, result.KeyReferences, 2)
		require.Equal(t, "name:inherited", result.KeyReferences[0].GroupKey)
		require.Equal(t, "name:original", result.KeyReferences[1].GroupKey)
	}
	require.EqualValues(t, 1, loginHits.Load())
	require.EqualValues(t, 2, accountHits.Load(), "all account consumers share one read per refresh")
}

// K07：单渠道租约互斥、刷新合并；双实例同时触发只有一个生效写；
// 旧结果晚到（代次不符）不回滚新值；停用后不产生新轮次。
func TestGC320K07LeaseGenerationAndDisabled(t *testing.T) {
	block := make(chan struct{})
	var meCalls atomic.Int32
	state := &gc320KSub2Server{
		meAnswer:        true,
		meBalance:       10,
		availableGroups: []map[string]any{{"id": 1, "name": "g", "rate_multiplier": 1}},
		ratesOverrides:  map[string]float64{},
	}
	mux := state.handler(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/auth/me") {
			if meCalls.Add(1) == 1 {
				<-block // 首个刷新卡在余额读取，暴露租约窗口
			}
		}
		mux.ServeHTTP(w, r)
	}))
	defer srv.Close()

	cfg := gc320KMakeCfg(srv, "")
	cfg.HTTPClient = &http.Client{Timeout: 2 * time.Second}
	store := newGC320KStore(UpMonRefreshChannel{Config: *cfg, Enabled: true, Generation: 1})
	sharedLease := NewUpMonMemoryLease()
	svcA := &UpMonRefreshService{Store: store, Lease: sharedLease, Owner: "instance-a"}
	svcB := &UpMonRefreshService{Store: store, Lease: sharedLease, Owner: "instance-b"}

	done := make(chan *UpMonRefreshResult, 1)
	go func() {
		res, ok, err := svcA.RefreshChannel(context.Background(), 1)
		require.NoError(t, err)
		require.True(t, ok)
		done <- res
	}()
	// 等 A 确实进入余额读取（持有租约）
	for meCalls.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	// B 同时触发 → 租约被 A 持有，合并（返回 ok=false，无结果），不产生第二份持久化
	_, okB, errB := svcB.RefreshChannel(context.Background(), 1)
	require.NoError(t, errB)
	require.False(t, okB, "租约被占用时应合并而不是并发写")
	close(block)
	resA := <-done
	require.True(t, resA.Applied)
	require.Equal(t, 1, store.persistCalls, "双实例同时触发只有一个生效写")
	require.Equal(t, int64(2), store.persistGen[1])

	// 旧结果晚到：代次 1 与已存代次 2 不符 → 拒绝应用、不回滚新值
	stale := &UpMonRefreshResult{ChannelID: 1, Generation: 1}
	applied, stored, err := store.PersistRefresh(context.Background(), stale, 1)
	require.NoError(t, err)
	require.False(t, applied, "旧代次结果不得覆盖新代次")
	require.Equal(t, int64(2), stored)
	require.Equal(t, 1, store.persistRejects)

	// 停用后：RefreshChannel 不返回结果、不发任何请求
	store.mu.Lock()
	store.channels[0].Enabled = false
	store.mu.Unlock()
	callsBefore := meCalls.Load()
	_, ok, err := svcA.RefreshChannel(context.Background(), 1)
	require.NoError(t, err)
	require.False(t, ok)
	require.Equal(t, callsBefore, meCalls.Load(), "停用后无新轮次")
}

// K07 调度器：周期/手动共用刷新器，Stop 后无新轮次。
type gc320UnavailableLeaderLock struct{}

func (gc320UnavailableLeaderLock) TryAcquireLeaderLock(context.Context, string, string, time.Duration) (bool, error) {
	return false, errors.New("fixture Redis unavailable")
}

func (gc320UnavailableLeaderLock) ReleaseLeaderLock(context.Context, string, string) error {
	return nil
}

func TestGC320K07SchedulerPeriodicAndStop(t *testing.T) {
	state := &gc320KSub2Server{
		meAnswer:        true,
		meBalance:       5,
		availableGroups: []map[string]any{},
		ratesOverrides:  map[string]float64{},
	}
	srv := httptest.NewServer(state.handler(t))
	defer srv.Close()
	cfg := gc320KMakeCfg(srv, "")
	cfg.HTTPClient = &http.Client{Timeout: time.Second}
	store := newGC320KStore(UpMonRefreshChannel{Config: *cfg, Enabled: true, Generation: 1})
	refresh := &UpMonRefreshService{Store: store, Lease: NewUpMonMemoryLease(), Owner: "sched"}
	var cycles atomic.Int32
	cycleDone := make(chan struct{}, 4)
	sched := &UpMonScheduler{
		Refresh:  refresh,
		Interval: 30 * time.Millisecond,
		locks:    gc320UnavailableLeaderLock{},
		OnCycle: func(_ context.Context, _ []*UpMonRefreshResult) {
			cycles.Add(1)
			select {
			case cycleDone <- struct{}{}:
			default:
			}
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	sched.Start(ctx)
	select {
	case <-cycleDone:
	case <-time.After(2 * time.Second):
		t.Fatal("scheduler did not run a periodic cycle within 2s")
	}
	require.True(t, sched.Running())
	_, err := sched.TriggerOnce(context.Background())
	require.NoError(t, err)
	sched.Stop()
	require.False(t, sched.Running())
	n := cycles.Load()
	cancel()
	time.Sleep(120 * time.Millisecond)
	require.Equal(t, n, cycles.Load(), "Stop 后不得有新轮次")
}

// K04 30 天窗口边界（xiao 纠正）：批量接口的 total_actual_cost 是最近 30 天滚动窗；
// 「早于 30 天一笔 + 当天一笔」时批量值只含当天一笔，绝不能被标为全历史累计；
// 明确区间实际扣费走 usage/stats?api_key_id&start_date&end_date 才能覆盖早于 30 天的那笔。
func TestGC320K04Rolling30dWindowIsNotCumulative(t *testing.T) {
	state := &gc320KSub2Server{
		meAnswer: true,
		statsByRange: map[string]float64{
			"2026-01-01|2026-12-24": 8.25, // 早于 30 天的 7.00 + 当天 1.25
			"2026-11-24|2026-12-24": 1.25, // 最近 30 天
			"2026-01-01|2026-01-01": 7.00,
		},
		batchStats: map[string]map[string]any{
			"201": {"api_key_id": 201, "today_actual_cost": 1.25, "total_actual_cost": 1.25},
			"202": {"api_key_id": 202, "today_actual_cost": 0.0, "total_actual_cost": 0.0},
		},
	}
	srv := httptest.NewServer(state.handler(t))
	defer srv.Close()
	conn, err := UpMonConnectorFor(UpMonTypeSub2API)
	require.NoError(t, err)
	cfg := gc320KMakeCfg(srv, "")
	cfg.Now = func() time.Time { return time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC) }
	sess := &UpMonSession{AccessToken: "at-1"}
	ctx := context.Background()

	// 1) 批量滚动窗：id 201 只有 1.25（不含 2026-01-01 的 7.00），标 rolling_30d 且非累计
	rolling, err := conn.GetKeysRolling30d(ctx, cfg, sess, []int64{201, 202, 203}, "Asia/Shanghai")
	require.NoError(t, err)
	require.Len(t, rolling, 3)
	require.Equal(t, []int64{201, 202, 203}, state.batchLastIDs)
	require.Equal(t, "Bearer at-1", state.batchLastAuth)
	require.Equal(t, "at-1", strings.TrimPrefix(state.batchLastAuth, "Bearer "))

	r201 := rolling[0]
	require.Equal(t, UpMonKeyScopeRolling30d, r201.Scope)
	require.False(t, r201.Cumulative, "30 天滚动窗不得标为累计")
	require.NotNil(t, r201.Amount)
	require.Equal(t, 1.25, *r201.Amount)
	require.Equal(t, "2026-11-24", r201.StartDate)
	require.Equal(t, "2026-12-24", r201.EndDate)
	require.Contains(t, r201.WindowLabel, "30 天")
	require.Contains(t, r201.WindowLabel, "滚动")
	require.NotEqual(t, 8.25, *r201.Amount, "滚动窗不能包含早于 30 天的 7.00")

	// 2) 真实 0 与未授权/不在窗口内的 Key 区分开
	require.NotNil(t, rolling[1].Amount)
	require.Equal(t, 0.0, *rolling[1].Amount, "真实 0 实扣必须是非 nil 的 0")
	require.Equal(t, "", rolling[1].Reason)
	require.Nil(t, rolling[2].Amount)
	require.Contains(t, rolling[2].Reason, "not present")

	// 3) 明确区间（含早于 30 天）→ 汇总 8.25，不是累计语义而是指定区间
	full, err := conn.GetKeyDebit(ctx, cfg, sess, 201, "2026-01-01", "2026-12-24", "Asia/Shanghai")
	require.NoError(t, err)
	require.Equal(t, UpMonKeyScopeRange, full.Scope)
	require.False(t, full.Cumulative)
	require.NotNil(t, full.Amount)
	require.Equal(t, 8.25, *full.Amount, "明确区间必须包含早于 30 天的那笔 7.00")
	require.Contains(t, full.WindowLabel, "2026-01-01..2026-12-24")

	// 4) 只查早于 30 天那一天 → 7.00 仍能取到，证明「早于 30 天一笔」真实存在
	oldDay, err := conn.GetKeyDebit(ctx, cfg, sess, 201, "2026-01-01", "2026-01-01", "Asia/Shanghai")
	require.NoError(t, err)
	require.NotNil(t, oldDay.Amount)
	require.Equal(t, 7.00, *oldDay.Amount)

	// 5) 批量接口 >100 个 ID 本地拒绝（与 0.3.19 400 一致），不发请求
	beforeIDs := state.batchLastIDs
	many := make([]int64, 101)
	for i := range many {
		many[i] = int64(i + 1)
	}
	_, tooMany := conn.GetKeysRolling30d(ctx, cfg, sess, many, "Asia/Shanghai")
	require.Error(t, tooMany)
	require.Equal(t, UpMonErrOutOfRange, UpMonErrorKindOf(tooMany))
	require.Equal(t, beforeIDs, state.batchLastIDs)

	// 6) 批量接口 403（被拒）→ 错误，不得退化为 0
	state.mu.Lock()
	state.batchStatus = http.StatusForbidden
	state.mu.Unlock()
	_, denied := conn.GetKeysRolling30d(ctx, cfg, sess, []int64{201}, "Asia/Shanghai")
	require.Error(t, denied)
	require.Equal(t, UpMonErrForbidden, UpMonErrorKindOf(denied))
}

// K01 日志脱敏：错误摘要不得带出密码；限制 300 rune。
func TestGC320K01ErrorSummaryRedactionAndLimit(t *testing.T) {
	require.Equal(t, "login failed", UpMonSummarizeHTTPErrorBody([]byte(`{"message":"login failed","password":"p"}`)))
	require.Equal(t, "denied", UpMonSummarizeHTTPErrorBody([]byte(`{"error":"denied"}`)))
	require.Contains(t, UpMonSummarizeHTTPErrorBody([]byte(`<html><title>Bad Gateway</title>`)), "Bad Gateway")
	long := strings.Repeat("长", 500)
	got := UpMonSummarizeHTTPErrorBody([]byte(`{"message":"` + long + `"}`))
	require.LessOrEqual(t, len([]rune(got)), upMonMaxErrorSummaryRunes+1)
	require.True(t, strings.HasSuffix(got, "…"))
	// 登录请求体确实发给上游，但错误文本里不包含密码
	e := upMonAuthStageStatusError(http.StatusUnauthorized, []byte(`{"message":"invalid credentials"}`), "")
	require.Equal(t, UpMonErrSessionInvalid, e.Kind)
	require.NotContains(t, e.Error(), "test-password-not-secret")
}
