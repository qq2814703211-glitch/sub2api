//go:build unit

package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/payment"
	"github.com/Wei-Shaw/sub2api/internal/payment/provider"
	"github.com/stretchr/testify/require"
)

func TestEpusdtCNYHistoricalOrderSignedCallbackCreditsOnce(t *testing.T) {
	for _, gatewaySelection := range []bool{false, true} {
		name := "legacy_concrete_order"
		if gatewaySelection {
			name = "unified_gateway_selection"
		}
		t.Run(name, func(t *testing.T) {
			testEpusdtCNYHistoricalOrderSignedCallback(t, gatewaySelection)
		})
	}
}

func testEpusdtCNYHistoricalOrderSignedCallback(t *testing.T, gatewaySelection bool) {
	ctx := context.Background()
	client := newPaymentConfigServiceTestClient(t)
	ensureEpusdtPaymentClaimsTable(t, ctx, client)
	order := createEpusdtManualReviewOrder(t, ctx, client, "sub2_cny_historical", "cny-integration-trade")
	fetched := time.Now().UTC().Add(-time.Hour)
	snapshot := map[string]any{
		"schema_version": 2, "provider_key": payment.TypeEpusdt,
		"merchant_id": "1000", "asset": "USDT", "currency": "CNY",
		"balance_multiplier": 1, "grace_minutes": 5,
		"auto_credit_deadline": time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano),
		"quote_source":         "binance-p2p", "usdt_per_unit": 1.0 / 6.7,
		"fetched_at": fetched.Format(time.RFC3339Nano),
		"expires_at": fetched.Add(5 * time.Minute).Format(time.RFC3339Nano),
	}
	if gatewaySelection {
		snapshot["gateway_checkout_mode"] = "select_network"
		snapshot["gateway_created_trade_no"] = "cny-integration-trade"
	} else {
		snapshot["requested_network"] = "tron"
		snapshot["gateway_expected_usdt"] = 10.0
	}
	order, err := client.PaymentOrder.UpdateOneID(order.ID).
		SetAmount(67).SetPayAmount(67).SetProviderSnapshot(snapshot).Save(ctx)
	require.NoError(t, err)
	require.Equal(t, "CNY", PaymentOrderCurrency(order))
	credited := 0.0
	userRepo := &mockUserRepo{getByIDUser: &User{ID: order.UserID}}
	userRepo.updateBalanceFn = func(_ context.Context, _ int64, amount float64) error { credited += amount; return nil }
	redeem := NewRedeemService(&paymentFulfillmentRedeemRepo{}, userRepo, nil, &paymentFulfillmentRedeemCacheStub{}, nil, client, nil, nil)
	svc := &PaymentService{entClient: client, redeemService: redeem, userRepo: userRepo}
	cfg := map[string]string{"pid": "1000", "secretKey": "local-test-only-key", "apiBase": "https://gateway.example.test", "currency": "CNY"}
	gateway, err := provider.NewEPUSDT("cny-test", cfg)
	require.NoError(t, err)
	values := map[string]any{"pid": "1000", "order_id": order.OutTradeNo, "trade_id": "cny-integration-trade", "amount": 67, "actual_amount": 10, "token": "USDT", "status": 2, "block_transaction_id": "test-cny-block"}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, key+"="+fmt.Sprint(values[key]))
	}
	mac := hmac.New(sha256.New, []byte(cfg["secretKey"]))
	mac.Write([]byte(strings.Join(parts, "&")))
	values["signature"] = hex.EncodeToString(mac.Sum(nil))
	body, err := json.Marshal(values)
	require.NoError(t, err)
	notification, err := gateway.VerifyNotification(ctx, string(body), nil)
	require.NoError(t, err)
	require.Equal(t, payment.NotificationStatusSuccess, notification.Status)
	for i := 0; i < 3; i++ {
		require.NoError(t, svc.HandlePaymentNotification(ctx, notification, payment.TypeEpusdt))
	}
	require.Equal(t, 67.0, credited)
	require.Equal(t, OrderStatusCompleted, mustGetPaymentOrder(t, ctx, client, order.ID).Status)
}
