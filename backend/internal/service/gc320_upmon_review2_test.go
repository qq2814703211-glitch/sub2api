//go:build unit

package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// ---- 第 2 轮评审阻断的回归用例（R2） ----
// R2-1 取消：ctx 必须下发到上游 HTTP 请求，已取消不发请求、在途取消提前结束、
//      信号量闸门可中断、Stop 后可再次正常刷新。
// R2-2 分类：429/5xx 不得被改写成 login_failed / session_invalid，也不得触发额外登录。
// R2-3 覆盖：RatesKind 必须反映真实失败类别（network / upstream_5xx），并保留上次可信值。

// R2-1a 在途取消：慢上游 + 150ms ctx，总耗时必须远小于上游处理时长，且上游观察到连接提前结束。
func TestGC320R2CancelInFlightHTTP(t *testing.T) {
	state := &gc320KSub2Server{meAnswer: true, meBalance: 3}
	mux := state.handler(t)
	var hit atomic.Int32
	upstreamCanceled := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/auth/me") {
			hit.Add(1)
			select {
			case <-r.Context().Done():
				select {
				case upstreamCanceled <- struct{}{}:
				default:
				}
				return
			case <-time.After(2 * time.Second):
			}
			return
		}
		mux.ServeHTTP(w, r)
	}))
	defer srv.Close()

	conn, err := UpMonConnectorFor(UpMonTypeSub2API)
	require.NoError(t, err)
	cfg := gc320KMakeCfg(srv, "")
	cfg.HTTPClient = &http.Client{Timeout: 5 * time.Second}

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	bal, err := conn.GetBalance(ctx, cfg, &UpMonSession{AccessToken: "at-1"})
	elapsed := time.Since(start)

	require.Less(t, elapsed, 300*time.Millisecond, "取消必须中断在途上游请求，不能等回包")
	require.Error(t, err)
	require.Equal(t, UpMonErrNetwork, UpMonErrorKindOf(err))
	require.Nil(t, bal)
	require.Contains(t, err.Error(), "context deadline exceeded")
	require.Equal(t, int32(1), hit.Load())
	select {
	case <-upstreamCanceled:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("上游处理函数未观察到连接提前结束")
	}
}

// R2-1b 已取消的 ctx 不得发出任何上游请求（零命中）。
func TestGC320R2CanceledCtxSendsNoRequest(t *testing.T) {
	state := &gc320KSub2Server{meAnswer: true, meBalance: 3}
	mux := state.handler(t)
	var hit atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit.Add(1)
		mux.ServeHTTP(w, r)
	}))
	defer srv.Close()

	conn, err := UpMonConnectorFor(UpMonTypeSub2API)
	require.NoError(t, err)
	cfg := gc320KMakeCfg(srv, "")
	cfg.HTTPClient = &http.Client{Timeout: 5 * time.Second}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	_, balErr := conn.GetBalance(ctx, cfg, &UpMonSession{AccessToken: "at-1"})
	require.Less(t, time.Since(start), 100*time.Millisecond)
	require.Error(t, balErr)
	require.Equal(t, UpMonErrNetwork, UpMonErrorKindOf(balErr))
	require.Equal(t, int32(0), hit.Load(), "已取消的 ctx 不得发出上游请求")

	// NewAPI 同样零命中
	nconn, err := UpMonConnectorFor(UpMonTypeNewAPI)
	require.NoError(t, err)
	var nhit atomic.Int32
	nsrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nhit.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"data":{}}`))
	}))
	defer nsrv.Close()
	ncfg := gc320KNewAPICfg(nsrv)
	ncfg.HTTPClient = &http.Client{Timeout: 5 * time.Second}
	_, nerr := nconn.GetBalance(ctx, ncfg, &UpMonSession{AccessToken: "at", UserID: "9"})
	require.Error(t, nerr)
	require.Equal(t, UpMonErrNetwork, UpMonErrorKindOf(nerr))
	require.Equal(t, int32(0), nhit.Load())
}

// R2-1c RefreshAll 在途取消：提前返回，不再为排队渠道发请求，不写库，且不卡死（wg 不漏 Done）。
func TestGC320R2RefreshAllCancelGate(t *testing.T) {
	var hitsA, hitsB, hitsC atomic.Int32
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsA.Add(1)
		select {
		case <-r.Context().Done():
			return
		case <-time.After(2 * time.Second):
		}
	}))
	defer slow.Close()
	queued := func(counter *atomic.Int32) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			counter.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
		}))
	}
	srvB := queued(&hitsB)
	defer srvB.Close()
	srvC := queued(&hitsC)
	defer srvC.Close()

	mkCfg := func(id uint, url string) UpMonChannelConfig {
		return UpMonChannelConfig{
			ID:         id,
			Type:       UpMonTypeSub2API,
			SiteURL:    url,
			Username:   "monitor@example.invalid",
			Password:   "test-password-not-secret",
			HTTPClient: &http.Client{Timeout: 10 * time.Second},
		}
	}
	store := newGC320KStore(
		UpMonRefreshChannel{Config: mkCfg(1, slow.URL), Enabled: true, Generation: 1, Session: &UpMonSession{AccessToken: "a", ExpiresAt: time.Now().Add(time.Hour)}},
		UpMonRefreshChannel{Config: mkCfg(2, srvB.URL), Enabled: true, Generation: 1, Session: &UpMonSession{AccessToken: "b", ExpiresAt: time.Now().Add(time.Hour)}},
		UpMonRefreshChannel{Config: mkCfg(3, srvC.URL), Enabled: true, Generation: 1, Session: &UpMonSession{AccessToken: "c", ExpiresAt: time.Now().Add(time.Hour)}},
	)
	lease := NewUpMonMemoryLease()
	svc := &UpMonRefreshService{Store: store, Lease: lease, Owner: "r2", Concurrency: 1}

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	start := time.Now()
	results, err := svc.RefreshAll(ctx)
	elapsed := time.Since(start)

	require.NoError(t, err)
	require.Less(t, elapsed, 400*time.Millisecond, "取消必须让 RefreshAll 提前返回，不能等满上游")
	require.Empty(t, results, "取消的轮次不得产出结果")
	require.Equal(t, int32(1), hitsA.Load())
	require.Equal(t, int32(0), hitsB.Load(), "取消后排队渠道不得再发请求")
	require.Equal(t, int32(0), hitsC.Load(), "取消后排队渠道不得再发请求")
	require.Equal(t, 0, store.persistCalls, "取消的轮次不得写库")

	// 取消不得泄漏租约：否则该渠道后续手动刷新会被永久合并掉。
	memLease, okType := lease.(*upMonMemoryLease)
	require.True(t, okType)
	memLease.mu.Lock()
	held := len(memLease.holders)
	memLease.mu.Unlock()
	require.Equal(t, 0, held, "取消后必须释放渠道租约")

	// 取消后同一渠道仍可正常刷新（换一个快返回的上游）
	fast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/auth/me":
			_, _ = w.Write([]byte(`{"code":0,"data":{"id":7,"email":"m@example.invalid","balance":4}}`))
		case "/api/v1/groups/available":
			_, _ = w.Write([]byte(`{"code":0,"data":[]}`))
		case "/api/v1/groups/rates":
			_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
		case "/api/v1/usage/dashboard/stats":
			_, _ = w.Write([]byte(`{"code":0,"data":{"today_actual_cost":0,"total_actual_cost":0}}`))
		default:
			_, _ = w.Write([]byte(`{"code":0,"data":[]}`))
		}
	}))
	defer fast.Close()
	store.mu.Lock()
	store.channels[0].Config.SiteURL = fast.URL
	store.channels[0].Config.HTTPClient = &http.Client{Timeout: time.Second}
	store.channels[0].Session = &UpMonSession{AccessToken: "a", ExpiresAt: time.Now().Add(time.Hour)}
	store.mu.Unlock()
	res, okAfter, errAfter := svc.RefreshChannel(context.Background(), 1)
	require.NoError(t, errAfter)
	require.True(t, okAfter, "取消后原渠道必须还能刷新")
	require.NotNil(t, res)
	require.False(t, res.Canceled)
	require.True(t, res.Applied)
}

// R2-1d Stop 后可再次正常刷新同一渠道（租约已释放），且 Stop 后无新轮次。
func TestGC320R2StopThenRefreshStillWorks(t *testing.T) {
	state := &gc320KSub2Server{
		meAnswer:        true,
		meBalance:       9,
		availableGroups: []map[string]any{{"id": 10, "name": "default", "rate_multiplier": 1}},
		ratesOverrides:  map[string]float64{"10": 0.5},
	}
	srv := httptest.NewServer(state.handler(t))
	defer srv.Close()
	cfg := gc320KMakeCfg(srv, "")
	cfg.HTTPClient = &http.Client{Timeout: time.Second}
	store := newGC320KStore(UpMonRefreshChannel{Config: *cfg, Enabled: true, Generation: 1})
	refresh := &UpMonRefreshService{Store: store, Lease: NewUpMonMemoryLease(), Owner: "sched-r2"}

	var cycles atomic.Int32
	cycleDone := make(chan struct{}, 8)
	sched := &UpMonScheduler{
		Refresh:  refresh,
		Interval: 25 * time.Millisecond,
		OnCycle: func(_ context.Context, _ []*UpMonRefreshResult) {
			cycles.Add(1)
			select {
			case cycleDone <- struct{}{}:
			default:
			}
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sched.Start(ctx)
	select {
	case <-cycleDone:
	case <-time.After(2 * time.Second):
		t.Fatal("调度器未在 2s 内跑出周期轮次")
	}
	sched.Stop()
	require.False(t, sched.Running())
	n := cycles.Load()
	time.Sleep(120 * time.Millisecond)
	require.Equal(t, n, cycles.Load(), "Stop 后不得有新轮次")

	// 租约必须已释放：同一渠道手动刷新仍能成功并写库
	res, ok, err := refresh.RefreshChannel(context.Background(), 1)
	require.NoError(t, err)
	require.True(t, ok, "Stop 后同渠道手动刷新必须可用（租约不得残留）")
	require.NotNil(t, res)
	require.True(t, res.Applied)
	require.Equal(t, "", res.PersistError)
	require.NotNil(t, res.Balance.Balance)
	require.Equal(t, 9.0, *res.Balance.Balance)
}

// ---- R2-2：登录/刷新端点的 429 / 5xx 分类与是否额外登录 ----

// countingSub2 在受控 Sub2API 服务上计数 /api/v1/auth/login 命中与刷新状态。
func countingSub2(t *testing.T, state *gc320KSub2Server, loginHits, refreshHits *atomic.Int32) *httptest.Server {
	t.Helper()
	mux := state.handler(t)
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/auth/login":
			loginHits.Add(1)
		case "/api/v1/auth/refresh":
			refreshHits.Add(1)
		}
		mux.ServeHTTP(w, r)
	}))
}

func TestGC320R2Sub2LoginRateLimitAnd5xx(t *testing.T) {
	var loginHits, refreshHits atomic.Int32
	state := &gc320KSub2Server{meAnswer: true}
	srv := countingSub2(t, state, &loginHits, &refreshHits)
	defer srv.Close()
	conn, err := UpMonConnectorFor(UpMonTypeSub2API)
	require.NoError(t, err)
	cfg := gc320KMakeCfg(srv, "")

	state.mu.Lock()
	state.loginStatus = http.StatusTooManyRequests
	state.mu.Unlock()
	_, err429 := conn.Login(context.Background(), cfg)
	require.Error(t, err429)
	require.Equal(t, UpMonErrRateLimited, UpMonErrorKindOf(err429), "登录 429 必须归 rate_limited")
	require.False(t, UpMonIsLoginFailure(err429), "登录 429 不得算登录失败")
	require.Equal(t, "429", extractStatusText(err429))

	state.mu.Lock()
	state.loginStatus = http.StatusServiceUnavailable
	state.mu.Unlock()
	_, err503 := conn.Login(context.Background(), cfg)
	require.Error(t, err503)
	require.Equal(t, UpMonErrUpstream5xx, UpMonErrorKindOf(err503), "登录 503 必须归 upstream_5xx")
	require.False(t, UpMonIsLoginFailure(err503))

	// 正控：真实凭据错误（401）才落 login_failed
	state.mu.Lock()
	state.loginStatus = http.StatusUnauthorized
	state.mu.Unlock()
	_, err401 := conn.Login(context.Background(), cfg)
	require.Error(t, err401)
	require.Equal(t, UpMonErrLoginFailed, UpMonErrorKindOf(err401))
	require.True(t, UpMonIsLoginFailure(err401))
	require.Equal(t, int32(3), loginHits.Load())
}

// extractStatusText 只取错误串里的状态码片段，避免对整段文案做脆弱断言。
func extractStatusText(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	open := strings.Index(msg, "(status ")
	if open < 0 {
		return ""
	}
	rest := msg[open+len("(status "):]
	end := strings.Index(rest, ")")
	if end < 0 {
		return ""
	}
	return rest[:end]
}

// R2-2b Sub2API 刷新阶段 503 不得回退密码登录；401 才回退（正控）。
func TestGC320R2Sub2RefreshDoesNotReloginOn5xx(t *testing.T) {
	var loginHits, refreshHits atomic.Int32
	state := &gc320KSub2Server{meAnswer: true, meBalance: 1, availableGroups: []map[string]any{}, ratesOverrides: map[string]float64{}}
	srv := countingSub2(t, state, &loginHits, &refreshHits)
	defer srv.Close()
	cfg := gc320KMakeCfg(srv, "")
	cfg.HTTPClient = &http.Client{Timeout: time.Second}

	store := newGC320KStore(UpMonRefreshChannel{Config: *cfg, Enabled: true, Generation: 1})
	store.channels[0].Session = &UpMonSession{
		AccessToken:  "at-old",
		RefreshToken: "rt-old",
		ExpiresAt:    time.Now().Add(-time.Hour), // 已过期 → 走 refresh
	}
	svc := &UpMonRefreshService{Store: store, Lease: NewUpMonMemoryLease(), Owner: "r2"}

	state.mu.Lock()
	state.refreshStatus = http.StatusServiceUnavailable
	state.mu.Unlock()
	res503, ok, err := svc.RefreshChannel(context.Background(), 1)
	require.NoError(t, err)
	require.True(t, ok)
	require.True(t, res503.SessionStageFailed)
	require.Equal(t, UpMonErrUpstream5xx, res503.SessionErrorKind)
	require.False(t, res503.LoginFailed, "刷新 503 不得置 LoginFailed（避免误发报警邮件）")
	require.Equal(t, int32(0), loginHits.Load(), "刷新 503 不得额外打一次密码登录")
	require.Equal(t, int32(1), refreshHits.Load())

	// 正控：刷新 401（refresh_token 失效）→ 回退密码登录一次
	state.mu.Lock()
	state.refreshStatus = http.StatusUnauthorized
	state.mu.Unlock()
	res401, ok, err := svc.RefreshChannel(context.Background(), 1)
	require.NoError(t, err)
	require.True(t, ok)
	require.False(t, res401.SessionStageFailed, "401 后回退登录成功，不应停在会话失败")
	require.NotNil(t, res401.Session)
	require.Equal(t, int32(1), loginHits.Load(), "真实鉴权失效必须回退登录一次")
}

// R2-2c NewAPI 刷新 503 不得额外登录；401 才回退（正控）。
func TestGC320R2NewAPIRefreshDoesNotReloginOn5xx(t *testing.T) {
	var loginHits, refreshHits atomic.Int32
	state := &gc320KNewAPIServer{quotaPerUnit: 500000, price: 1, selfQuota: upMonFloat(1000), groups: map[string]any{}}
	mux := state.handler(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/user/login":
			loginHits.Add(1)
		case "/api/user/auth/refresh":
			refreshHits.Add(1)
		}
		mux.ServeHTTP(w, r)
	}))
	defer srv.Close()

	cfg := gc320KNewAPICfg(srv)
	cfg.HTTPClient = &http.Client{Timeout: time.Second}
	store := newGC320KStore(UpMonRefreshChannel{Config: *cfg, Enabled: true, Generation: 1})
	store.channels[0].Session = &UpMonSession{
		UserID:       "9",
		AccessToken:  "at-old",
		RefreshToken: "rt-newapi",
		ExpiresAt:    time.Now().Add(-time.Hour),
	}
	svc := &UpMonRefreshService{Store: store, Lease: NewUpMonMemoryLease(), Owner: "r2"}

	// 用自定义路由注入 refresh 状态：先把服务端 refresh 路径接管为 503
	srv503 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/user/auth/refresh" {
			refreshHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"success":false,"message":"upstream busy"}`))
			return
		}
		if r.URL.Path == "/api/user/login" {
			loginHits.Add(1)
		}
		mux.ServeHTTP(w, r)
	}))
	defer srv503.Close()
	cfg503 := gc320KNewAPICfg(srv503)
	cfg503.HTTPClient = &http.Client{Timeout: time.Second}
	store.mu.Lock()
	store.channels[0].Config = *cfg503
	store.mu.Unlock()

	res, ok, err := svc.RefreshChannel(context.Background(), 2)
	require.NoError(t, err)
	require.True(t, ok)
	require.True(t, res.SessionStageFailed)
	require.Equal(t, UpMonErrUpstream5xx, res.SessionErrorKind, "NewAPI 刷新 503 必须是 upstream_5xx")
	require.False(t, res.LoginFailed, "NewAPI 刷新 503 不得置 LoginFailed")
	require.Equal(t, int32(0), loginHits.Load(), "NewAPI 刷新 503 不得额外登录")
	require.Equal(t, int32(1), refreshHits.Load())

	// 正控：refresh 返回 401 → session_invalid → 回退登录一次
	loginHits.Store(0)
	refreshHits.Store(0)
	srv401 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/user/auth/refresh" {
			refreshHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"success":false,"message":"无效的刷新令牌"}`))
			return
		}
		if r.URL.Path == "/api/user/login" {
			loginHits.Add(1)
		}
		mux.ServeHTTP(w, r)
	}))
	defer srv401.Close()
	cfg401 := gc320KNewAPICfg(srv401)
	cfg401.HTTPClient = &http.Client{Timeout: time.Second}
	store.mu.Lock()
	store.channels[0].Config = *cfg401
	store.channels[0].Session = &UpMonSession{
		UserID:       "9",
		AccessToken:  "at-old",
		RefreshToken: "rt-newapi",
		ExpiresAt:    time.Now().Add(-time.Hour),
	}
	store.mu.Unlock()

	res401, ok, err := svc.RefreshChannel(context.Background(), 2)
	require.NoError(t, err)
	require.True(t, ok)
	require.False(t, res401.SessionStageFailed, "401 后应回退登录成功")
	require.Equal(t, int32(1), loginHits.Load(), "真实鉴权失效必须回退登录一次")
}

// R2-2d NewAPI 登录 429/503 分类（受控站点）。
func TestGC320R2NewAPILoginRateLimitAnd5xx(t *testing.T) {
	var loginHits atomic.Int32
	state := &gc320KNewAPIServer{}
	mux := state.handler(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/user/login" {
			loginHits.Add(1)
		}
		mux.ServeHTTP(w, r)
	}))
	defer srv.Close()
	conn, err := UpMonConnectorFor(UpMonTypeNewAPI)
	require.NoError(t, err)
	cfg := gc320KNewAPICfg(srv)

	state.mu.Lock()
	state.loginStatus = http.StatusTooManyRequests
	state.mu.Unlock()
	_, err429 := conn.Login(context.Background(), cfg)
	require.Error(t, err429)
	require.Equal(t, UpMonErrRateLimited, UpMonErrorKindOf(err429), "NewAPI 登录 429 必须归 rate_limited")
	require.False(t, UpMonIsLoginFailure(err429))

	state.mu.Lock()
	state.loginStatus = http.StatusServiceUnavailable
	state.mu.Unlock()
	_, err503 := conn.Login(context.Background(), cfg)
	require.Error(t, err503)
	require.Equal(t, UpMonErrUpstream5xx, UpMonErrorKindOf(err503), "NewAPI 登录 503 必须归 upstream_5xx")
	require.False(t, UpMonIsLoginFailure(err503))

	// 正控：401 才是登录失败
	state.mu.Lock()
	state.loginStatus = http.StatusUnauthorized
	state.mu.Unlock()
	_, err401 := conn.Login(context.Background(), cfg)
	require.Error(t, err401)
	require.Equal(t, UpMonErrLoginFailed, UpMonErrorKindOf(err401))
	require.Equal(t, int32(3), loginHits.Load())
}

// ---- R2-3：覆盖失败的真实类别 ----

// R2-3a 覆盖超时 → RatesKind=network，且保留上次可信 0.4。
func TestGC320R2RatesTimeoutKindIsNetwork(t *testing.T) {
	state := &gc320KSub2Server{
		meAnswer:        true,
		meBalance:       5,
		availableGroups: []map[string]any{{"id": 10, "name": "default", "rate_multiplier": 1.0}},
		ratesOverrides:  map[string]float64{"10": 0.4},
	}
	srv := httptest.NewServer(state.handler(t))
	defer srv.Close()
	cfg := gc320KMakeCfg(srv, "")
	cfg.HTTPClient = &http.Client{Timeout: 5 * time.Second}
	store := newGC320KStore(UpMonRefreshChannel{Config: *cfg, Enabled: true, Generation: 1})
	svc := &UpMonRefreshService{Store: store, Lease: NewUpMonMemoryLease(), Owner: "r2"}

	first, ok, err := svc.RefreshChannel(context.Background(), 1)
	require.NoError(t, err)
	require.True(t, ok)
	require.True(t, first.RatesOverrideTrusted)
	require.Equal(t, 0.4, store.channels[0].Override.Overrides[10])

	// 换成 120ms 客户端超时，覆盖接口真实挂 600ms
	slowCfg := *cfg
	slowCfg.HTTPClient = &http.Client{Timeout: 120 * time.Millisecond}
	store.mu.Lock()
	store.channels[0].Config = slowCfg
	state.mu.Lock()
	state.ratesFailMode = "timeout"
	state.mu.Unlock()
	store.mu.Unlock()

	second, ok, err := svc.RefreshChannel(context.Background(), 1)
	require.NoError(t, err)
	require.True(t, ok)
	require.NotNil(t, second.Rates)
	require.Equal(t, UpMonOverrideRetainedAfterFailure, second.Rates.OverrideState)
	require.Equal(t, UpMonErrNetwork, second.RatesKind, "覆盖超时必须落 network，不得标 5xx")
	require.Contains(t, second.RatesError, "context deadline exceeded")
	require.False(t, second.RatesOverrideTrusted)
	// 上次可信值必须保留
	require.Equal(t, 0.4, store.channels[0].Override.Overrides[10])
}

// R2-3b 覆盖 500 → RatesKind=upstream_5xx，且保留上次可信 0.4。
func TestGC320R2Rates500KindIs5xx(t *testing.T) {
	state := &gc320KSub2Server{
		meAnswer:        true,
		meBalance:       5,
		availableGroups: []map[string]any{{"id": 10, "name": "default", "rate_multiplier": 1.0}},
		ratesOverrides:  map[string]float64{"10": 0.4},
	}
	srv := httptest.NewServer(state.handler(t))
	defer srv.Close()
	cfg := gc320KMakeCfg(srv, "")
	cfg.HTTPClient = &http.Client{Timeout: time.Second}
	store := newGC320KStore(UpMonRefreshChannel{Config: *cfg, Enabled: true, Generation: 1})
	svc := &UpMonRefreshService{Store: store, Lease: NewUpMonMemoryLease(), Owner: "r2"}

	first, ok, err := svc.RefreshChannel(context.Background(), 1)
	require.NoError(t, err)
	require.True(t, ok)
	require.True(t, first.RatesOverrideTrusted)

	state.mu.Lock()
	state.ratesFailMode = "500"
	state.mu.Unlock()
	second, ok, err := svc.RefreshChannel(context.Background(), 1)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, UpMonOverrideRetainedAfterFailure, second.Rates.OverrideState)
	require.Equal(t, UpMonErrUpstream5xx, second.RatesKind, "覆盖 500 必须落 upstream_5xx")
	require.Contains(t, second.RatesError, "500")
	require.Equal(t, 0.4, store.channels[0].Override.Overrides[10])
}

// jsonUnused 防止将来删掉 json 依赖时编译报警（测试内保留一处显式使用）。
var _ = json.Marshal
