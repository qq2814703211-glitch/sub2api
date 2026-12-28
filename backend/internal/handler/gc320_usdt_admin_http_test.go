//go:build integration

package handler_test

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/redis/go-redis/v9"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/handler"
	adminhandler "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/payment"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/server/routes"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// gc320AdminUserRepo adds GetFirstAdmin (used by Admin API Key auth) on top of
// the isolated-schema user repo.
type gc320AdminUserRepo struct {
	*gc320HTTPUsers
	admin *service.User
}

func (r *gc320AdminUserRepo) GetFirstAdmin(context.Context) (*service.User, error) {
	return r.admin, nil
}

// TestGC320B04AdminRoutes drives the four admin native_usdt endpoints through
// the real middleware chain registered in routes/payment.go:132-138:
//
//	POST /api/v1/admin/payment/native-usdt/scan        -> ScanOnce
//	GET  /api/v1/admin/payment/native-usdt/scan-status -> ScanStatus
//	GET  /api/v1/admin/payment/native-usdt/orders/:id/evidence -> OrderChainEvidence
//	POST /api/v1/admin/payment/native-usdt/orders/:id/retry    -> RetryFulfillment
//
// Authentication is the real admin_auth middleware (x-api-key path), the real
// compliance guard and the real audit middleware. No handler is called
// directly; everything is an HTTP round trip through gin.
func TestGC320B04AdminRoutes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	f := gc320HTTPOpen(t)
	quote := gc320HTTPSQuoteServer(t)
	rawUnits, _ := new(big.Int).SetString("10000000000000000000", 10)
	txHash := "0x" + strings.Repeat("e", 64)
	node := gc320HTTPNewNode(t, txHash,
		"0x55d398326f99059ff775485246999027b3197955",
		"0x2222222222222222222222222222222222222222",
		"0x1111111111111111111111111111111111111111",
		rawUnits, 100, time.Now().Add(2*time.Second))
	gc320HTTPWire(t, f, node.server(t).URL, quote.URL)

	const adminKey = "adm_gc320_b04_test_key_0123456789"
	f.repo.values[service.SettingKeyAdminAPIKey] = adminKey
	f.repo.values[fmt.Sprintf("admin_compliance_acknowledgement:%d", f.adminID)] = fmt.Sprintf(`{"version":%q}`, service.AdminComplianceVersion)
	admin := &service.User{ID: f.adminID, Email: "gc320admin@example.test", Role: service.RoleAdmin, Status: service.StatusActive}
	users := &gc320AdminUserRepo{gc320HTTPUsers: f.users, admin: admin}
	settingSvc := service.NewSettingService(f.repo, nil)
	userSvc := service.NewUserService(users, nil, nil, nil)
	authMW := middleware.NewAdminAuthMiddleware(nil, userSvc, settingSvc, nil)
	adminPayment := adminhandler.NewPaymentHandler(f.svc, f.cfgSvc)

	r := gin.New()
	v1 := r.Group("/api/v1")
	routes.RegisterPaymentRoutes(v1, f.handler, handler.NewPaymentWebhookHandler(f.svc, payment.NewRegistry()), adminPayment, f.adminH,
		middleware.NewJWTAuthMiddleware(nil, userSvc, settingSvc, nil), authMW, middleware.NewAuditLogMiddleware(nil),
		settingSvc, middleware.NewPanelRateLimiter(nil, settingSvc), nil)

	do := func(method, path, body, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if key != "" {
			req.Header.Set("x-api-key", key)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	// --- auth gate: no key -> 401, wrong key -> 401 -------------------------
	require.Equal(t, http.StatusUnauthorized, do("GET", "/api/v1/admin/payment/native-usdt/scan-status", "", "").Code)
	require.Equal(t, http.StatusUnauthorized, do("GET", "/api/v1/admin/payment/native-usdt/scan-status", "", "adm_wrong_key").Code)
	require.Equal(t, http.StatusNotFound, do("GET", "/api/v1/payment/epusdt/rate", "", "").Code)

	// --- open one native order ------------------------------------------------
	created, _ := gc320HTTPCreate(t, f.handler, f.userID,
		`{"payment_type":"native_usdt","network":"binance","amount":70}`)
	require.Equal(t, "PENDING", created.Status)
	require.Equal(t, "10", created.NativeUsdt.PayableUSDT)

	// --- 1) scan-status before any scan: 200, empty list ----------------------
	w := do("GET", "/api/v1/admin/payment/native-usdt/scan-status", "", adminKey)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var statusEnv struct {
		Code int `json:"code"`
		Data struct {
			Items []service.NativeUsdtScanStatusRow `json:"items"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &statusEnv))
	require.Empty(t, statusEnv.Data.Items)

	// --- 2) POST scan: discovers the event, credits once ----------------------
	w = do("POST", "/api/v1/admin/payment/native-usdt/scan", `{"network":"binance"}`, adminKey)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var scanEnv struct {
		Code int `json:"code"`
		Data struct {
			NetworkKey   string `json:"NetworkKey"`
			Credits      int    `json:"Credits"`
			EventsStored int    `json:"EventsStored"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &scanEnv))
	require.Equal(t, 1, scanEnv.Data.Credits, w.Body.String())
	require.GreaterOrEqual(t, scanEnv.Data.EventsStored, 1)
	bal, recharged := gc320HTTPBalance(t, f, f.userID)
	require.InDelta(t, 170.0, bal, 1e-6)
	require.InDelta(t, 70.0, recharged, 1e-6)

	// --- 3) scan-status after scan: cursor persisted --------------------------
	w = do("GET", "/api/v1/admin/payment/native-usdt/scan-status?network=binance", "", adminKey)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	statusEnv.Data.Items = nil
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &statusEnv))
	require.Len(t, statusEnv.Data.Items, 1)
	require.Equal(t, "binance", statusEnv.Data.Items[0].NetworkKey)
	require.GreaterOrEqual(t, statusEnv.Data.Items[0].LastBlockNumber, int64(100))

	// --- 4) evidence: stored chain evidence for the order ---------------------
	w = do("GET", fmt.Sprintf("/api/v1/admin/payment/native-usdt/orders/%d/evidence", created.OrderID), "", adminKey)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var evEnv struct {
		Code int `json:"code"`
		Data struct {
			OrderID      int64                             `json:"order_id"`
			OrderStatus  string                            `json:"order_status"`
			PaymentType  string                            `json:"payment_type"`
			Network      string                            `json:"network"`
			PayableUSDT  string                            `json:"payable_usdt"`
			ReviewReason string                            `json:"review_reason"`
			Events       []service.NativeUsdtEventEvidence `json:"events"`
			Claims       []service.NativeUsdtClaimEvidence `json:"claims"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &evEnv))
	require.Equal(t, created.OrderID, evEnv.Data.OrderID)
	require.Equal(t, "native_usdt", evEnv.Data.PaymentType)
	require.Equal(t, "binance", evEnv.Data.Network)
	require.Equal(t, "10", evEnv.Data.PayableUSDT)
	require.Len(t, evEnv.Data.Events, 1)
	require.Equal(t, txHash, evEnv.Data.Events[0].TxHash)
	require.Len(t, evEnv.Data.Claims, 1)
	require.Equal(t, txHash, evEnv.Data.Claims[0].TxHash)
	require.Equal(t, "active", evEnv.Data.Claims[0].Status)
	require.Equal(t, "COMPLETED", evEnv.Data.OrderStatus)

	// Not a native_usdt order -> 400 from the evidence endpoint.
	w = do("GET", "/api/v1/admin/payment/native-usdt/orders/999999/evidence", "", adminKey)
	require.NotEqual(t, http.StatusOK, w.Code)

	// --- 5) retry on a COMPLETED order: refused, no double credit -----------
	w = do("POST", fmt.Sprintf("/api/v1/admin/payment/native-usdt/orders/%d/retry", created.OrderID), "", adminKey)
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), "INVALID_STATUS")
	bal2, _ := gc320HTTPBalance(t, f, f.userID)
	require.InDelta(t, 170.0, bal2, 1e-6)

	// --- 6) retry finishes a paid-but-unfulfilled order exactly once ---------
	// Simulate the crash-after-Paid state: claim exists, order PAID with
	// paid_at set, wallet and redeem code never landed.
	_, err := f.db.ExecContext(f.ctx, `UPDATE users SET balance=100, total_recharged=0 WHERE id=$1`, f.userID)
	require.NoError(t, err)
	_, err = f.db.ExecContext(f.ctx, `DELETE FROM redeem_codes WHERE used_by=$1`, f.userID)
	require.NoError(t, err)
	_, err = f.db.ExecContext(f.ctx, `UPDATE payment_orders SET status='PAID', completed_at=NULL WHERE id=$1`, created.OrderID)
	require.NoError(t, err)
	_, err = f.db.ExecContext(f.ctx, `DELETE FROM payment_audit_logs WHERE order_id=$1 AND action='RECHARGE_SUCCESS'`,
		fmt.Sprintf("%d", created.OrderID))
	require.NoError(t, err)

	w = do("POST", fmt.Sprintf("/api/v1/admin/payment/native-usdt/orders/%d/retry", created.OrderID), "", adminKey)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), "fulfillment retried")
	bal3, rech3 := gc320HTTPBalance(t, f, f.userID)
	require.InDelta(t, 170.0, bal3, 1e-6)
	require.InDelta(t, 70.0, rech3, 1e-6)
	var successAudits int
	require.NoError(t, f.db.QueryRowContext(f.ctx,
		`SELECT count(*) FROM payment_audit_logs WHERE order_id=$1 AND action='RECHARGE_SUCCESS'`,
		fmt.Sprintf("%d", created.OrderID)).Scan(&successAudits))
	require.Equal(t, 1, successAudits)

	// Second retry after completion: refused, still one credit.
	w = do("POST", fmt.Sprintf("/api/v1/admin/payment/native-usdt/orders/%d/retry", created.OrderID), "", adminKey)
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	bal4, _ := gc320HTTPBalance(t, f, f.userID)
	require.InDelta(t, 170.0, bal4, 1e-6)
}

// Exercise the registered payment routes with PG-backed repositories and
// signed user/admin tokens. Only the chain and quote endpoints are local fixtures.
type gc320PaymentHTTP struct {
	server                *httptest.Server
	userToken, adminToken string
}

func gc320PaymentServer(t *testing.T, f *gc320HTTPFixture) *gc320PaymentHTTP {
	t.Helper()
	gin.SetMode(gin.TestMode)
	users := repository.NewUserRepository(f.client, f.db)
	settings := repository.NewSettingRepository(f.client)
	require.NoError(t, settings.Set(f.ctx, fmt.Sprintf("admin_compliance_acknowledgement:%d", f.adminID), fmt.Sprintf(`{"version":%q}`, service.AdminComplianceVersion)))
	cfg := &config.Config{}
	cfg.JWT.Secret = strings.Repeat("g", 48)
	cfg.JWT.ExpireHour = 1
	settingSvc := service.NewSettingService(settings, cfg)
	userSvc := service.NewUserService(users, settings, nil, nil)
	auth := service.NewAuthService(f.client, users, nil, nil, cfg, settingSvc, nil, nil, nil, nil, nil, nil, nil)
	token := func(id int64) string {
		u, err := users.GetByID(f.ctx, id)
		require.NoError(t, err)
		value, err := auth.GenerateToken(f.ctx, u)
		require.NoError(t, err)
		return value
	}
	addr := os.Getenv("GC320_TEST_REDIS_ADDR")
	require.NotEmpty(t, addr)
	rdb := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { _ = rdb.Close() })
	require.NoError(t, rdb.Ping(f.ctx).Err())
	reg := payment.NewRegistry()
	cfg.Totp.EncryptionKey = strings.Repeat("74", 32)
	cfg.Totp.EncryptionKeyConfigured = true
	encryptor, err := repository.NewAESEncryptor(cfg)
	require.NoError(t, err)
	key, err := payment.ProvideEncryptionKey(cfg)
	require.NoError(t, err)
	pc := service.ProvidePaymentConfigService(f.client, settings, key, encryptor)
	redeem := service.NewRedeemService(repository.NewRedeemCodeRepository(f.client), users, nil, repository.NewRedeemCache(rdb), nil, f.client, nil, nil)
	pay := service.NewPaymentService(f.client, reg, nil, redeem, nil, pc, users, nil, nil)
	native := adminhandler.NewNativeUsdtHandler(pay, pc)
	admin := adminhandler.NewPaymentHandler(pay, pc)
	authMW := middleware.NewAdminAuthMiddleware(auth, userSvc, settingSvc, nil)
	audit := middleware.NewAuditLogMiddleware(nil)
	limiter := middleware.NewPanelRateLimiter(rdb, settingSvc)
	r := gin.New()
	v1 := r.Group("/api/v1")
	routes.RegisterPaymentRoutes(v1, handler.NewPaymentHandler(pay, pc), handler.NewPaymentWebhookHandler(pay, reg), admin, native,
		middleware.NewJWTAuthMiddleware(auth, userSvc, settingSvc, nil), authMW, audit, settingSvc, limiter, rdb)
	handlers := &handler.Handlers{Admin: &handler.AdminHandlers{NativeUsdt: native, Payment: admin}}
	routes.RegisterAdminRoutes(v1, handlers, authMW, audit, middleware.StepUpAuthMiddleware(func(c *gin.Context) { c.Next() }), settingSvc, limiter)
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return &gc320PaymentHTTP{server: srv, userToken: token(f.userID), adminToken: token(f.adminID)}
}

func (s *gc320PaymentHTTP) request(t *testing.T, method, path, token, body string, want int, out any) {
	t.Helper()
	req, err := http.NewRequest(method, s.server.URL+"/api/v1"+path, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := s.server.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	payload, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NotContains(t, string(payload), "key-that-must-stay-private")
	require.NotContains(t, string(payload), "/rates/cny.json")
	require.Equal(t, want, resp.StatusCode, string(payload))
	var envelope struct {
		Code int             `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	if out != nil {
		require.NoError(t, json.Unmarshal(payload, &envelope))
		require.Zero(t, envelope.Code)
		require.NoError(t, json.Unmarshal(envelope.Data, out))
	}
	t.Logf("%s %s HTTP %d", method, path, resp.StatusCode)
}

func TestGC320B06ScanAdminReadback(t *testing.T) {
	for _, late := range []bool{true, false} {
		t.Run(fmt.Sprintf("late_%t", late), func(t *testing.T) {
			f := gc320HTTPOpen(t)
			raw, ok := new(big.Int).SetString("10000000000000000000", 10)
			require.True(t, ok)
			txHash := "0x" + strings.Repeat("e", 64)
			block := time.Now().UTC().Truncate(time.Second)
			node := gc320HTTPNewNode(t, txHash, "0x55d398326f99059ff775485246999027b3197955", "0x2222222222222222222222222222222222222222", "0x1111111111111111111111111111111111111111", raw, 100, block)
			gc320HTTPWire(t, f, node.server(t).URL, gc320HTTPSQuoteServer(t).URL)
			require.NoError(t, repository.NewSettingRepository(f.client).SetMultiple(f.ctx, f.settings))
			api := gc320PaymentServer(t, f)
			var order gc320HTTPCreated
			api.request(t, "POST", "/payment/orders", api.userToken, `{"payment_type":"native_usdt","network":"binance","amount":70,"idempotency_key":"screen-1"}`, 200, &order)
			require.Equal(t, raw.String(), order.NativeUsdt.PayableRawUnits)
			deadline := block.Add(time.Minute)
			if late {
				deadline = block.Add(-time.Minute)
			}
			_, err := f.db.ExecContext(f.ctx, `UPDATE usdt_intents SET created_at=$1,payment_deadline=$2 WHERE order_id=$3`, block.Add(-2*time.Minute), deadline, order.OrderID)
			require.NoError(t, err)
			const admin = "/admin/payment"
			const scan = admin + "/native-usdt/scan"
			const reviews = admin + "/orders/manual-reviews"
			evidence := fmt.Sprintf("%s/native-usdt/orders/%d/evidence", admin, order.OrderID)
			api.request(t, "GET", reviews, "", "", 401, nil)
			api.request(t, "GET", evidence, api.userToken, "", 403, nil)
			var first, second service.NativeUsdtScanResult
			api.request(t, "POST", scan, api.adminToken, `{"network":"binance"}`, 200, &first)
			require.Equal(t, 1, first.EventsStored)
			api.request(t, "POST", scan, api.adminToken, `{"network":"binance"}`, 200, &second)
			require.Zero(t, second.Credits)
			var queue service.PaymentManualReviewPage
			api.request(t, "GET", reviews, api.adminToken, "", 200, &queue)
			var view service.NativeUsdtOrderEvidenceView
			api.request(t, "GET", evidence, api.adminToken, "", 200, &view)
			require.Equal(t, order.OrderID, view.OrderID)
			require.Equal(t, "BSC", view.NetworkDisplayName)
			require.Len(t, view.Events, 1)
			require.Equal(t, "scan", view.Events[0].Source)
			require.Equal(t, txHash, view.Events[0].TxHash)
			require.Equal(t, "final", view.Events[0].Finality)
			require.Zero(t, f.count(t, `SELECT count(*) FROM payment_audit_logs WHERE action='NATIVE_USDT_TX_LOOKUP'`))
			bal, total := gc320HTTPBalance(t, f, f.userID)
			audits := f.count(t, `SELECT count(*) FROM payment_audit_logs WHERE action=$1 AND order_id=$2`, service.PaymentManualReviewAction, fmt.Sprint(order.OrderID))
			t.Logf("PG order=%s intent=%s audit=%d balance=%g total=%g; HTTP queue=%d reason=%q claims=%d", view.OrderStatus, view.IntentStatus, audits, bal, total, queue.Total, view.ReviewReason, len(view.Claims))
			if late {
				require.Zero(t, first.Credits)
				require.Equal(t, 1, audits)
				require.Equal(t, 1, queue.Total)
				require.Len(t, queue.Items, 1)
				require.Equal(t, order.OrderID, queue.Items[0].OrderID)
				var detail map[string]any
				require.NoError(t, json.Unmarshal([]byte(queue.Items[0].Detail), &detail))
				require.Equal(t, txHash, detail["blockTransactionID"])
				require.Equal(t, "out_of_window", detail["reason"])
				require.Equal(t, "out_of_window", view.ReviewReason)
				require.Equal(t, "needs_review", view.IntentStatus)
				require.Equal(t, "PENDING", view.OrderStatus)
				require.Empty(t, view.Claims)
				require.Equal(t, 100.0, bal)
				require.Zero(t, total)
				require.Zero(t, f.count(t, `SELECT count(*) FROM redeem_codes`))
				return
			}
			require.Equal(t, 1, first.Credits)
			require.Zero(t, audits)
			require.Zero(t, queue.Total)
			require.Empty(t, view.ReviewReason)
			require.Equal(t, "verified", view.IntentStatus)
			require.Equal(t, "COMPLETED", view.OrderStatus)
			require.Len(t, view.Claims, 1)
			require.Equal(t, "active", view.Claims[0].Status)
			require.Equal(t, 170.0, bal)
			require.Equal(t, 70.0, total)
			require.Equal(t, 1, f.count(t, `SELECT count(*) FROM payment_audit_logs WHERE action='RECHARGE_SUCCESS'`))
		})
	}
}

func TestGC320V01SettingsConcurrentFirstSave(t *testing.T) {
	f := gc320HTTPOpen(t)
	api := gc320PaymentServer(t, f)
	const path = "/api/v1/admin/settings/native-usdt"
	start := make(chan struct{})
	results := make(chan int, 2)
	for _, body := range []string{`{"expected_version":0,"fee_rate":1}`, `{"expected_version":0,"balance_multiplier":2}`} {
		go func() {
			<-start
			req, err := http.NewRequest(http.MethodPut, api.server.URL+path, strings.NewReader(body))
			if err != nil {
				results <- 0
				return
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+api.adminToken)
			resp, err := api.server.Client().Do(req)
			if err != nil {
				results <- 0
				return
			}
			_ = resp.Body.Close()
			results <- resp.StatusCode
		}()
	}
	close(start)
	require.ElementsMatch(t, []int{http.StatusOK, http.StatusConflict}, []int{<-results, <-results})
	rows := f.count(t, "SELECT count(*) FROM settings WHERE key IN ($1,$2)", service.SettingNativeUsdtFeeRate, service.SettingNativeUsdtBalanceMultiplier)
	require.Equal(t, 1, rows)
}

func TestGC320V01SettingsToFrozenOrder(t *testing.T) {
	f := gc320HTTPOpen(t)
	raw, ok := new(big.Int).SetString("10000000000000000000", 10)
	require.True(t, ok)
	txHash := "0x" + strings.Repeat("f", 64)
	const address = "0x1111111111111111111111111111111111111111"
	node := gc320HTTPNewNode(t, txHash, "0x55d398326f99059ff775485246999027b3197955", "0x2222222222222222222222222222222222222222", address, raw, 100, time.Now().UTC())
	rpc := node.server(t).URL + "/rpc/key-that-must-stay-private"
	quote := gc320HTTPSQuoteServer(t).URL + "/rates/cny.json"
	settings := repository.NewSettingRepository(f.client)
	require.NoError(t, settings.Set(f.ctx, service.SettingPaymentEnabled, "true"))
	api := gc320PaymentServer(t, f)
	const path = "/admin/settings/native-usdt"
	var view struct {
		Version  int64  `json:"networks_version"`
		TTL      int    `json:"quote_ttl_seconds"`
		Quoted   bool   `json:"quote_url_configured"`
		Step     string `json:"step"`
		Networks []struct {
			Key string `json:"key"`
			RPC bool   `json:"rpc_url_configured"`
		} `json:"networks"`
	}
	hasRPC := func(key string) bool {
		for _, n := range view.Networks {
			if n.Key == key {
				return n.RPC
			}
		}
		t.Fatalf("missing network %s", key)
		return false
	}
	api.request(t, "GET", path, api.userToken, "", 403, nil)
	api.request(t, "PUT", path, api.adminToken, fmt.Sprintf(`{"enabled":true,"expected_version":0,"step":"0.0001","quote_url":%q,"quote_ttl_seconds":45,"balance_multiplier":1.5,"networks":{"binance":{"enabled":true,"receive_address":%q,"rpc_url":%q}}}`, quote, address, rpc), 200, &view)
	require.True(t, view.Quoted)
	require.True(t, hasRPC("binance"))
	require.Equal(t, 45, view.TTL)
	require.Equal(t, "0.01", view.Step)
	require.Equal(t, int64(1), view.Version)
	api.request(t, "PUT", path, api.adminToken, `{"expected_version":1,"quote_ttl_seconds":30,"networks":{"binance":{"rpc_url":"bad"}}}`, 400, nil)
	api.request(t, "PUT", path, api.adminToken, `{"expected_version":1,"quote_url":"  ","networks":{"binance":{"rpc_url":null},"polygon":{"rpc_url":"https://rpc.example.test/private"}}}`, 200, &view)
	api.request(t, "PUT", path, api.adminToken, `{"expected_version":1,"enabled":false}`, 409, nil)
	api.request(t, "GET", path, api.adminToken, "", 200, &view)
	require.Equal(t, int64(2), view.Version)
	require.Equal(t, 45, view.TTL)
	require.True(t, view.Quoted)
	require.True(t, hasRPC("binance"))
	require.True(t, hasRPC("polygon"))
	var secrets int
	require.NoError(t, f.db.QueryRowContext(f.ctx, `SELECT count(*) FROM settings WHERE value LIKE '%key-that-must-stay-private%' OR value LIKE '%rpc.example.test%' OR value LIKE '%/rates/cny.json%'`).Scan(&secrets))
	require.Zero(t, secrets)
	var checkout struct {
		Multiplier float64 `json:"native_usdt_balance_multiplier"`
	}
	api.request(t, "GET", "/payment/checkout-info", api.userToken, "", 200, &checkout)
	require.Equal(t, 1.5, checkout.Multiplier)
	var order gc320HTTPCreated
	const create = `{"payment_type":"native_usdt","network":"binance","amount":70,"idempotency_key":"frozen-1"}`
	api.request(t, "POST", "/payment/orders", api.userToken, create, 200, &order)
	require.Equal(t, "10", order.NativeUsdt.PayableUSDT)
	require.Equal(t, "105.00", order.NativeUsdt.CreditAmount)
	require.Equal(t, address, order.NativeUsdt.ReceiveAddress)
	node.blockTime = time.Now().UTC().Add(time.Second)
	api.request(t, "PUT", path, api.adminToken, `{"expected_version":2,"clear_quote_url":true,"networks":{"binance":{"enabled":false,"clear_rpc_url":true,"receive_address":"0x9999999999999999999999999999999999999999"}}}`, 200, &view)
	require.False(t, view.Quoted)
	require.False(t, hasRPC("binance"))
	require.True(t, hasRPC("polygon"))
	api.request(t, "POST", "/payment/orders", api.userToken, strings.Replace(create, "frozen-1", "frozen-2", 1), 400, nil)
	detail := fmt.Sprintf("/payment/orders/%d", order.OrderID)
	var reopened handler.PaymentOrderResult
	api.request(t, "GET", detail, api.userToken, "", 200, &reopened)
	require.Equal(t, "PENDING", reopened.Status)
	require.Equal(t, address, reopened.NativeUsdt.ReceiveAddress)
	require.Equal(t, "binance", reopened.NativeUsdt.Network)
	require.Equal(t, raw.String(), reopened.NativeUsdt.PayableRawUnits)
	require.Equal(t, "10", reopened.NativeUsdt.PayableUSDT)
	var verify service.NativeUsdtVerifyResult
	api.request(t, "POST", detail+"/verify-tx", api.userToken, fmt.Sprintf(`{"tx_hash":%q}`, txHash), 200, &verify)
	require.True(t, verify.Credited)
	api.request(t, "GET", detail, api.userToken, "", 200, &reopened)
	require.Equal(t, "COMPLETED", reopened.Status)
	require.Equal(t, "verified", reopened.NativeUsdtIntentStatus)
	balance, total := gc320HTTPBalance(t, f, f.userID)
	require.Equal(t, 205.0, balance)
	require.Equal(t, 105.0, total)
	t.Logf("PG plaintext endpoints=%d TTL=%d frozen %s %s %s status=%s balance=%g total=%g", secrets, view.TTL, reopened.NativeUsdt.Network, reopened.NativeUsdt.PayableUSDT, reopened.NativeUsdt.ReceiveAddress, reopened.Status, balance, total)
}
