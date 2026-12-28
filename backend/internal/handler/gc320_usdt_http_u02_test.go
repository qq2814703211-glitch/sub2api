//go:build integration

package handler_test

import (
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/payment"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// HTTP driving helpers: the tests below go through the real gin handlers, the
// real PaymentService and the isolated schema — no hand-built JSON.
// ---------------------------------------------------------------------------

func gc320HTTPDo(t *testing.T, h *handler.PaymentHandler, method, path, body string, userID int64, params gin.Params) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = gc320HTTPJSONRequest(method, path, body)
	c.Params = params
	if userID > 0 {
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: userID})
	}
	switch method {
	case http.MethodPost:
		switch {
		case path == "/orders":
			h.CreateOrder(c)
		case strings.HasSuffix(path, "/verify-tx"):
			h.VerifyNativeUsdtTx(c)
		}
	}
	return rec
}

func gc320HTTPGetOrder(t *testing.T, h *handler.PaymentHandler, orderID, userID int64) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = gc320HTTPJSONRequest(http.MethodGet, "/orders/1", "")
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", orderID)}}
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: userID})
	h.GetOrder(c)
	return rec
}

// gc320HTTPCreated mirrors the create-order response the public POST /orders
// returns for a native_usdt order.
type gc320HTTPCreated struct {
	OrderID     int64   `json:"order_id"`
	Status      string  `json:"status"`
	PaymentMode string  `json:"payment_mode"`
	PaymentType string  `json:"payment_type"`
	OutTradeNo  string  `json:"out_trade_no"`
	PayAmount   float64 `json:"pay_amount"`
	Amount      float64 `json:"amount"`
	NativeUsdt  *struct {
		IntentID              int64  `json:"intent_id"`
		Network               string `json:"network"`
		ChainIdentity         string `json:"chain_identity"`
		AssetContract         string `json:"asset_contract"`
		AssetDecimals         int    `json:"asset_decimals"`
		ReceiveAddress        string `json:"receive_address"`
		PayableUSDT           string `json:"payable_usdt"`
		PayableRawUnits       string `json:"payable_raw_units"`
		CreditAmount          string `json:"credit_amount"`
		RequiredConfirmations int    `json:"required_confirmations"`
		IdempotencyReplayed   bool   `json:"idempotency_replayed"`
	} `json:"native_usdt"`
}

func gc320HTTPCreate(t *testing.T, h *handler.PaymentHandler, userID int64, body string) (*gc320HTTPCreated, int) {
	t.Helper()
	rec := gc320HTTPDo(t, h, http.MethodPost, "/orders", body, userID, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var env struct {
		Code int              `json:"code"`
		Data gc320HTTPCreated `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
	require.Equal(t, 0, env.Code, rec.Body.String())
	return &env.Data, rec.Code
}

func gc320HTTPBalance(t *testing.T, f *gc320HTTPFixture, userID int64) (balance, recharged float64) {
	t.Helper()
	require.NoError(t, f.db.QueryRowContext(f.ctx,
		`SELECT balance, COALESCE(total_recharged,0) FROM users WHERE id=$1`, userID).Scan(&balance, &recharged))
	return balance, recharged
}

// gc320HTTPSeedUser inserts another active user in the isolated schema.
func gc320HTTPSeedUser(t *testing.T, f *gc320HTTPFixture, email string) int64 {
	t.Helper()
	var id int64
	require.NoError(t, f.db.QueryRowContext(f.ctx,
		`INSERT INTO users (username,email,password_hash,status,balance,role,created_at,updated_at)
		 VALUES ($1,$2,'x','active',0,'user',NOW(),NOW()) RETURNING id`, strings.Split(email, "@")[0], email).Scan(&id))
	return id
}

// ---------------------------------------------------------------------------
// U02 — GET /payment/checkout-info publishes only payable networks and never
// leaks RPC / quote credentials; a disabled or address-less network is absent.
// ---------------------------------------------------------------------------

func TestGC320U02(t *testing.T) {
	gin.SetMode(gin.TestMode)
	f := gc320HTTPOpen(t)
	quote := gc320HTTPSQuoteServer(t)
	rawU02, _ := new(big.Int).SetString("10000000000000000000", 10)
	node := gc320HTTPNewNode(t, "0x"+strings.Repeat("c", 64),
		"0x55d398326f99059ff775485246999027b3197955",
		"0x2222222222222222222222222222222222222222",
		"0x1111111111111111111111111111111111111111",
		rawU02, 100, time.Now().Add(5*time.Second))
	gc320HTTPWire(t, f, node.server(t).URL, quote.URL)
	f.settings[service.SettingNativeUsdtBalanceMultiplier] = "1.125"
	f.settings["PAYMENT_EPUSDT_ENABLED"] = "true"
	_, err := f.client.PaymentProviderInstance.Create().
		SetProviderKey(payment.TypeEpusdt).
		SetName("Historical EPUSDT").
		SetConfig(`{}`).
		SetSupportedTypes(payment.TypeEpusdt).
		SetEnabled(true).
		Save(f.ctx)
	require.NoError(t, err)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = gc320HTTPJSONRequest(http.MethodGet, "/api/v1/payment/checkout-info", "")
	f.handler.GetCheckoutInfo(c)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	body := rec.Body.String()
	require.NotContains(t, body, "127.0.0.1", "the rpc url must not leak to the browser")
	require.NotContains(t, body, quote.URL, "the quote url must not leak to the browser")
	require.NotContains(t, body, "PAYMENT_NATIVE_USDT_RPC")
	require.NotContains(t, body, "epusdt")

	var env struct {
		Data struct {
			Methods                     map[string]service.MethodLimits `json:"methods"`
			NativeUsdtEnabled           bool                            `json:"native_usdt_enabled"`
			NativeUsdtBalanceMultiplier float64                         `json:"native_usdt_balance_multiplier"`
			NativeUsdtNetworks          []struct {
				Key              string `json:"key"`
				ChainIdentity    string `json:"chain_identity"`
				AssetContract    string `json:"asset_contract"`
				AssetDecimals    int    `json:"asset_decimals"`
				MinConfirmations int    `json:"min_confirmations"`
				Step             string `json:"step"`
			} `json:"native_usdt_networks"`
			NativeUsdtStep string `json:"native_usdt_step"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
	require.Contains(t, env.Data.Methods, payment.TypeNativeUsdt)
	require.True(t, env.Data.NativeUsdtEnabled)
	require.Equal(t, 1.125, env.Data.NativeUsdtBalanceMultiplier)
	require.Equal(t, "0.01", env.Data.NativeUsdtStep)
	require.Len(t, env.Data.NativeUsdtNetworks, 2, "only the two configured networks are payable")
	keys := map[string]string{}
	for _, n := range env.Data.NativeUsdtNetworks {
		keys[n.Key] = n.ChainIdentity
		require.NotEmpty(t, n.AssetContract)
		require.Greater(t, n.AssetDecimals, 0)
		require.Greater(t, n.MinConfirmations, 0)
		require.Equal(t, "0.01", n.Step)
	}
	require.Equal(t, "evm:56", keys["binance"])
	require.Equal(t, "evm:137", keys["polygon"])

	// Disable binance and clear polygon's address: neither may be published,
	// and the network list must not fall back to the other chain.
	rec = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(rec)
	c.Request = gc320HTTPJSONRequest(http.MethodPut, "/api/v1/admin/settings/native-usdt",
		`{"expected_version":7,"networks":{"binance":{"enabled":false},"polygon":{"receive_address":""}}}`)
	f.adminH.UpdateSettings(c)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(rec)
	c.Request = gc320HTTPJSONRequest(http.MethodGet, "/api/v1/payment/checkout-info", "")
	f.handler.GetCheckoutInfo(c)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
	require.Empty(t, env.Data.NativeUsdtNetworks, "no payable network may be published with a stale address")

	f.settings[service.SettingNativeUsdtEnabled] = "false"
	rec = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(rec)
	c.Request = gc320HTTPJSONRequest(http.MethodGet, "/api/v1/payment/limits", "")
	f.handler.GetLimits(c)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var limits struct {
		Data service.MethodLimitsResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &limits))
	require.NotContains(t, limits.Data.Methods, payment.TypeEpusdt)
	require.NotContains(t, limits.Data.Methods, payment.TypeNativeUsdt)
}

// ---------------------------------------------------------------------------
// U03 — the user-facing verify-tx path: only the hash is accepted, ownership
// and amounts come from the frozen intent, a confirmed unique transfer credits
// once and the read-back endpoint shows the persisted state.
// ---------------------------------------------------------------------------

func TestGC320U03(t *testing.T) {
	gin.SetMode(gin.TestMode)
	f := gc320HTTPOpen(t)
	quote := gc320HTTPSQuoteServer(t)
	txHash := "0x" + strings.Repeat("d", 64)
	// binance is BSC: USDT there has 18 decimals, so 10 USDT is
	// 10000000000000000000 raw units (the polygon fixture would be 6).
	rawUnits, ok := new(big.Int).SetString("10000000000000000000", 10)
	require.True(t, ok)
	// The transfer must land on the frozen receive address (0x1111…) from an
	// arbitrary sender — a transfer to any other address is not this order's.
	node := gc320HTTPNewNode(t, txHash,
		"0x55d398326f99059ff775485246999027b3197955",
		"0x2222222222222222222222222222222222222222",
		"0x1111111111111111111111111111111111111111",
		rawUnits, 100, time.Now().Add(5*time.Second))
	gc320HTTPWire(t, f, node.server(t).URL, quote.URL)

	legacy := gc320HTTPDo(t, f.handler, http.MethodPost, "/orders",
		`{"payment_type":"native_usdt","requested_network":"binance","amount":70}`, f.userID, nil)
	require.Equal(t, http.StatusBadRequest, legacy.Code, legacy.Body.String())
	require.Contains(t, legacy.Body.String(), "NATIVE_USDT_NETWORK_REQUIRED")

	created, _ := gc320HTTPCreate(t, f.handler, f.userID,
		`{"payment_type":"native_usdt","network":"binance","amount":70}`)
	require.NotNil(t, created.NativeUsdt)
	require.Equal(t, "10", created.NativeUsdt.PayableUSDT)
	require.Equal(t, "10000000000000000000", created.NativeUsdt.PayableRawUnits)
	require.Equal(t, "70.00", created.NativeUsdt.CreditAmount)
	require.Equal(t, "PENDING", created.Status)
	before, beforeRecharged := gc320HTTPBalance(t, f, f.userID)

	// Reject a hash that is not 32..128 chars before touching the chain.
	rec := gc320HTTPDo(t, f.handler, http.MethodPost, "/orders/1/verify-tx", `{"tx_hash":"short"}`, f.userID,
		gin.Params{{Key: "id", Value: fmt.Sprintf("%d", created.OrderID)}})
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	// The hash belongs to another user's order: never leaks, never credits.
	otherID := gc320HTTPSeedUser(t, f, "other@example.test")
	rec = gc320HTTPDo(t, f.handler, http.MethodPost, "/orders/1/verify-tx",
		fmt.Sprintf(`{"tx_hash":%q}`, txHash), otherID,
		gin.Params{{Key: "id", Value: fmt.Sprintf("%d", created.OrderID)}})
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	afterForbidden, _ := gc320HTTPBalance(t, f, f.userID)
	require.Equal(t, before, afterForbidden)

	// Owner submits the real hash: matched + credited immediately in this call.
	rec = gc320HTTPDo(t, f.handler, http.MethodPost, "/orders/1/verify-tx",
		fmt.Sprintf(`{"tx_hash":%q}`, txHash), f.userID,
		gin.Params{{Key: "id", Value: fmt.Sprintf("%d", created.OrderID)}})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var vr struct {
		Data service.NativeUsdtVerifyResult `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &vr))
	t.Logf("verify result: %+v body=%s", vr.Data, rec.Body.String())
	require.True(t, vr.Data.Matched)
	require.True(t, vr.Data.Credited)
	require.Equal(t, "matched_unique", vr.Data.Reason)
	require.Equal(t, "COMPLETED", vr.Data.Status)
	require.Equal(t, "verified", vr.Data.IntentStatus)
	require.Equal(t, uint64(20), vr.Data.Confirmations)

	after, afterRecharged := gc320HTTPBalance(t, f, f.userID)
	require.InDelta(t, 70.0, after-before, 1e-9, "balance must grow by exactly the credit once")
	require.InDelta(t, 70.0, afterRecharged-beforeRecharged, 1e-9)

	// A second click on the same hash is idempotent: no second credit.
	rec = gc320HTTPDo(t, f.handler, http.MethodPost, "/orders/1/verify-tx",
		fmt.Sprintf(`{"tx_hash":%q}`, txHash), f.userID,
		gin.Params{{Key: "id", Value: fmt.Sprintf("%d", created.OrderID)}})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &vr))
	require.False(t, vr.Data.Credited, "a repeat lookup must not credit again")
	require.True(t, vr.Data.AlreadyCredited)
	require.Equal(t, "order_already_paid", vr.Data.Reason)
	again, _ := gc320HTTPBalance(t, f, f.userID)
	require.Equal(t, after, again)

	// GET /orders/:id returns the persisted instruction and the confirmation
	// progress; a non-COMPLETED order is never presented as credited.
	rec = gc320HTTPGetOrder(t, f.handler, created.OrderID, f.userID)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var got struct {
		Data struct {
			Status     string `json:"status"`
			NativeUsdt *struct {
				Network     string `json:"network"`
				PayableUSDT string `json:"payable_usdt"`
				PayableRaw  string `json:"payable_raw_units"`
				Credit      string `json:"credit_amount"`
			} `json:"native_usdt"`
			NativeUsdtConfirmations int    `json:"native_usdt_confirmations"`
			NativeUsdtIntentStatus  string `json:"native_usdt_intent_status"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	// The credit path advances PAID -> RECHARGING -> COMPLETED once the
	// fulfillment actually runs; the read-back must show the final state.
	require.Equal(t, "COMPLETED", got.Data.Status)
	require.NotNil(t, got.Data.NativeUsdt)
	require.Equal(t, "binance", got.Data.NativeUsdt.Network)
	require.Equal(t, "10", got.Data.NativeUsdt.PayableUSDT)
	require.Equal(t, "10000000000000000000", got.Data.NativeUsdt.PayableRaw)
	require.Equal(t, "70.00", got.Data.NativeUsdt.Credit)
	require.Equal(t, "verified", got.Data.NativeUsdtIntentStatus)
	require.Equal(t, 20, got.Data.NativeUsdtConfirmations)
}

// ---------------------------------------------------------------------------
// U04 — create-order idempotency over HTTP: the public `network` field is
// accepted, the same key replays the same order (never a second slot) and a
// different payload with the same key is refused.
// ---------------------------------------------------------------------------

func TestGC320U04(t *testing.T) {
	gin.SetMode(gin.TestMode)
	f := gc320HTTPOpen(t)
	quote := gc320HTTPSQuoteServer(t)
	rawU04, _ := new(big.Int).SetString("10010000000000000000", 10)
	node := gc320HTTPNewNode(t, "0x"+strings.Repeat("e", 64),
		"0x55d398326f99059ff775485246999027b3197955",
		"0x2222222222222222222222222222222222222222",
		"0x1111111111111111111111111111111111111111",
		rawU04, 100, time.Now().Add(5*time.Second))
	gc320HTTPWire(t, f, node.server(t).URL, quote.URL)

	first, _ := gc320HTTPCreate(t, f.handler, f.userID,
		`{"payment_type":"native_usdt","network":"binance","amount":70,"idempotency_key":"u04-key-1"}`)
	require.False(t, first.NativeUsdt.IdempotencyReplayed)
	require.Equal(t, "10", first.NativeUsdt.PayableUSDT)

	// Same key, same payload: same order, flagged as a replay, no new slot.
	replay, _ := gc320HTTPCreate(t, f.handler, f.userID,
		`{"payment_type":"native_usdt","network":"binance","amount":70,"idempotency_key":"u04-key-1"}`)
	require.Equal(t, first.OrderID, replay.OrderID)
	require.True(t, replay.NativeUsdt.IdempotencyReplayed)
	require.Equal(t, first.NativeUsdt.PayableRawUnits, replay.NativeUsdt.PayableRawUnits)
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM usdt_amount_slots`))
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM usdt_intents`))
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM payment_orders WHERE user_id=$1`, f.userID))

	// Same key, different amount: refused, no new order.
	rec := gc320HTTPDo(t, f.handler, http.MethodPost, "/orders",
		`{"payment_type":"native_usdt","network":"binance","amount":71,"idempotency_key":"u04-key-1"}`, f.userID, nil)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM payment_orders WHERE user_id=$1`, f.userID))

	// Same key, different network (same canonical address): refused.
	rec = gc320HTTPDo(t, f.handler, http.MethodPost, "/orders",
		`{"payment_type":"native_usdt","network":"polygon","amount":70,"idempotency_key":"u04-key-1"}`, f.userID, nil)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())

	// A different key allocates the next tail slot (10.01) instead of
	// reusing the first order's amount.
	second, _ := gc320HTTPCreate(t, f.handler, f.userID,
		`{"payment_type":"native_usdt","network":"binance","amount":70,"idempotency_key":"u04-key-2"}`)
	require.NotEqual(t, first.OrderID, second.OrderID)
	require.Equal(t, "10.01", second.NativeUsdt.PayableUSDT)
	require.Equal(t, "10010000000000000000", second.NativeUsdt.PayableRawUnits)
	require.Equal(t, 2, f.count(t, `SELECT count(*) FROM usdt_amount_slots`))

	// Changing current settings affects new requests only. Replays return the
	// frozen instruction, including when the native entry is globally paused.
	f.settings[service.SettingNativeUsdtNetworks] = "{\"schema_version\":1,\"version\":8,\"networks\":[{\"key\":\"binance\",\"enabled\":false}]}"
	f.settings[service.SettingNativeUsdtMinAmount] = "100"
	disabledReplay, _ := gc320HTTPCreate(t, f.handler, f.userID,
		"{\"payment_type\":\"native_usdt\",\"network\":\"bsc\",\"amount\":70,\"idempotency_key\":\"u04-key-1\"}")
	require.Equal(t, first.OrderID, disabledReplay.OrderID)
	require.Equal(t, first.NativeUsdt.PayableRawUnits, disabledReplay.NativeUsdt.PayableRawUnits)
	require.True(t, disabledReplay.NativeUsdt.IdempotencyReplayed)

	other := gc320HTTPSeedUser(t, f, "u04-other@example.test")
	rec = gc320HTTPDo(t, f.handler, http.MethodPost, "/orders",
		"{\"payment_type\":\"native_usdt\",\"network\":\"binance\",\"amount\":70,\"idempotency_key\":\"u04-key-1\"}", other, nil)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "NATIVE_USDT_NETWORK_UNAVAILABLE")
	require.Zero(t, f.count(t, "SELECT count(*) FROM payment_orders WHERE user_id=$1", other))

	f.settings[service.SettingNativeUsdtEnabled] = "false"
	pausedReplay, _ := gc320HTTPCreate(t, f.handler, f.userID,
		"{\"payment_type\":\"native_usdt\",\"network\":\"binance\",\"amount\":70,\"idempotency_key\":\"u04-key-1\"}")
	require.Equal(t, first.OrderID, pausedReplay.OrderID)
	require.True(t, pausedReplay.NativeUsdt.IdempotencyReplayed)
	rec = gc320HTTPDo(t, f.handler, http.MethodPost, "/orders",
		"{\"payment_type\":\"native_usdt\",\"network\":\"binance\",\"amount\":70.001,\"idempotency_key\":\"u04-key-1\"}", f.userID, nil)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	require.Equal(t, 2, f.count(t, "SELECT count(*) FROM usdt_amount_slots"))
}
