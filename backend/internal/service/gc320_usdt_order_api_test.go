//go:build integration

package service

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/payment"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/stretchr/testify/require"
)

// R08: the generic POST /payment/orders path routes native_usdt into the
// in-site channel: no provider instance is selected, no upstream call is made,
// and the response carries the exact payable instruction.
func gc320R03OrderAPI(t *testing.T) {
	client, db, ctx := gc320Postgres(t)
	userID := gc320SeedUser(t, db, ctx)
	settings := gc320NativeSettings("binance", gc320BinanceAddress)
	repo := &gc320SettingRepo{values: settings}
	now := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	cfgSvc := &PaymentConfigService{entClient: client, settingRepo: repo}
	cfgSvc.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
		return gc320QuoteFixture(now, "7"), nil
	}
	svc := &PaymentService{entClient: client, configService: cfgSvc, userRepo: &gc320UserRepo{db: db}}

	resp, err := svc.CreateOrder(ctx, CreateOrderRequest{
		UserID: userID, Amount: 70, PaymentType: payment.TypeNativeUsdt,
		RequestedNetwork: "binance", OrderType: payment.OrderTypeBalance,
		IdempotencyKey: "api-1", ClientIP: "203.0.113.7", SrcHost: "ai.glorycode.best",
	})
	require.NoError(t, err)
	require.Equal(t, payment.TypeNativeUsdt, resp.PaymentType)
	require.Equal(t, "native_usdt", resp.PaymentMode)
	require.Equal(t, "CNY", resp.Currency)
	require.False(t, resp.ExpiresAt.IsZero())
	require.NotNil(t, resp.NativeUsdt)
	require.Equal(t, "10.0001", resp.NativeUsdt.PayableUSDT)
	require.Equal(t, "70.00", resp.NativeUsdt.CreditAmount)
	require.Equal(t, "0x1111111111111111111111111111111111111111", resp.NativeUsdt.ReceiveAddress)
	require.NotEmpty(t, resp.NativeUsdt.PayableRawUnits)
	require.Equal(t, 18, resp.NativeUsdt.AssetDecimals)
	require.Empty(t, resp.PayURL, "no gateway pay url")
	require.Empty(t, resp.QRCode, "no gateway qr code")

	var instanceID *string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT provider_instance_id FROM payment_orders WHERE id=$1`, resp.OrderID).Scan(&instanceID))
	require.Nil(t, instanceID, "native_usdt must not bind a provider instance")

	// missing network is refused, never guessed
	_, err = svc.CreateOrder(ctx, CreateOrderRequest{
		UserID: userID, Amount: 70, PaymentType: payment.TypeNativeUsdt, OrderType: payment.OrderTypeBalance,
		IdempotencyKey: "api-2",
	})
	require.Error(t, err)
	require.Equal(t, "NATIVE_USDT_NETWORK_REQUIRED", infraerrors.Reason(err))

	// subscription orders are out of scope for the channel
	_, err = svc.CreateOrder(ctx, CreateOrderRequest{
		UserID: userID, Amount: 70, PaymentType: payment.TypeNativeUsdt,
		RequestedNetwork: "binance", OrderType: payment.OrderTypeSubscription, IdempotencyKey: "api-3",
	})
	require.Error(t, err)
	require.Equal(t, "UNSUPPORTED_ORDER_TYPE", infraerrors.Reason(err))

	// disabled channel refuses before any order is created
	settings[SettingNativeUsdtEnabled] = "false"
	_, err = svc.CreateOrder(ctx, CreateOrderRequest{
		UserID: userID, Amount: 70, PaymentType: payment.TypeNativeUsdt,
		RequestedNetwork: "binance", OrderType: payment.OrderTypeBalance, IdempotencyKey: "api-4",
	})
	require.Error(t, err)
	require.Equal(t, "NATIVE_USDT_DISABLED", infraerrors.Reason(err))
	var orderCount int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM payment_orders WHERE payment_type='native_usdt'`).Scan(&orderCount))
	require.Equal(t, 1, orderCount)
}

// R09: a network that is not offered (or has no address) cannot create orders,
// while a stored disabled network keeps its state visible for audit.
func gc320R05UnavailableNetwork(t *testing.T) {
	client, db, ctx := gc320Postgres(t)
	userID := gc320SeedUser(t, db, ctx)
	settings := gc320NativeSettings("binance", gc320BinanceAddress)
	settings[SettingNativeUsdtNetworks] = fmt.Sprintf(
		`{"schema_version":1,"version":7,"networks":[{"key":"binance","enabled":true,"receive_address":%q},{"key":"tron","enabled":true,"receive_address":""},{"key":"polygon","enabled":false,"receive_address":%q},{"key":"ethereum","enabled":false,"receive_address":""}]}`,
		gc320BinanceAddress, gc320PolygonAddress)
	repo := &gc320SettingRepo{values: settings}
	now := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	cfgSvc := &PaymentConfigService{entClient: client, settingRepo: repo}
	cfgSvc.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
		return gc320QuoteFixture(now, "7"), nil
	}
	svc := &PaymentService{entClient: client, configService: cfgSvc, userRepo: &gc320UserRepo{db: db}}

	cfg, err := cfgSvc.GetNativeUsdtConfig(ctx)
	require.NoError(t, err)
	states := map[string]string{}
	for _, st := range cfgSvc.NativeUsdtNetworkStates(cfg) {
		states[st.Network.Key] = st.Status
	}
	require.Equal(t, NativeUsdtStatusAvailable, states["binance"])
	require.Equal(t, NativeUsdtStatusNoAddress, states["tron"])
	require.Equal(t, NativeUsdtStatusDisabled, states["polygon"])
	require.Equal(t, NativeUsdtStatusDisabled, states["ethereum"])
	require.Equal(t, NativeUsdtStatusNotConfigured, states["solana"])
	require.Equal(t, NativeUsdtStatusNotConfigured, states["plasma"], "plasma stays out of the selectable set")

	// exposure lists only binance
	limit := cfgSvc.NativeUsdtMethodLimits(cfg)
	require.NotNil(t, limit)
	require.Equal(t, []string{"binance"}, limit.Networks)

	for _, network := range []string{"tron", "polygon", "ethereum", "solana", "plasma", "ton"} {
		_, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
			UserID: userID, Amount: 70, NetworkKey: network, IdempotencyKey: "un-" + network, Now: now,
		})
		require.Error(t, err, "network %s must not create an order", network)
		reason := infraerrors.Reason(err)
		require.Contains(t, []string{"UNKNOWN_USDT_NETWORK", "NATIVE_USDT_NETWORK_UNAVAILABLE"}, reason, "network %s reason %s", network, reason)
	}
	var orderCount, slotCount int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM payment_orders WHERE payment_type='native_usdt'`).Scan(&orderCount))
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usdt_amount_slots`).Scan(&slotCount))
	require.Equal(t, 0, orderCount)
	require.Equal(t, 0, slotCount)
}

// R10: cancelling a native_usdt order never queries an upstream provider (there
// is none) and moves the slot to cooldown; the intent is flagged for review.
func gc320R07CancelAPI(t *testing.T) {
	client, db, ctx := gc320Postgres(t)
	userID := gc320SeedUser(t, db, ctx)
	settings := gc320NativeSettings("binance", gc320BinanceAddress)
	repo := &gc320SettingRepo{values: settings}
	now := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	cfgSvc := &PaymentConfigService{entClient: client, settingRepo: repo}
	cfgSvc.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
		return gc320QuoteFixture(now, "7"), nil
	}
	svc := &PaymentService{entClient: client, configService: cfgSvc, userRepo: &gc320UserRepo{db: db}}
	res, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: "cx-1", Now: now,
	})
	require.NoError(t, err)

	outcome, err := svc.CancelOrder(ctx, res.OrderID, userID)
	require.NoError(t, err)
	require.Equal(t, checkPaidResultCancelled, outcome)

	var status, slotStatus, intentStatus string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT status FROM payment_orders WHERE id=$1`, res.OrderID).Scan(&status))
	require.Equal(t, OrderStatusCancelled, status)
	require.NoError(t, db.QueryRowContext(ctx, `SELECT status FROM usdt_amount_slots WHERE order_id=$1`, res.OrderID).Scan(&slotStatus))
	require.Equal(t, "cooldown", slotStatus)
	require.NoError(t, db.QueryRowContext(ctx, `SELECT status FROM usdt_intents WHERE order_id=$1`, res.OrderID).Scan(&intentStatus))
	require.Equal(t, "needs_review", intentStatus)

	// another user must not cancel it
	other := gc320SeedUser(t, db, ctx)
	_, err = svc.CancelOrder(ctx, res.OrderID, other)
	require.Error(t, err)

	// expiry path uses the same branch: no upstream query, cooldown, review flag.
	settings2 := gc320NativeSettings("binance", gc320BinanceAddress)
	repo2 := &gc320SettingRepo{values: settings2}
	cfgSvc2 := &PaymentConfigService{entClient: client, settingRepo: repo2}
	cfgSvc2.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
		return gc320QuoteFixture(now, "7"), nil
	}
	svc2 := &PaymentService{entClient: client, configService: cfgSvc2, userRepo: &gc320UserRepo{db: db}}
	res2, err := svc2.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: "cx-2", Now: now,
	})
	require.NoError(t, err)
	// force the order to look timed out
	_, err = db.ExecContext(ctx, `UPDATE payment_orders SET expires_at = NOW() - interval '1 hour' WHERE id=$1`, res2.OrderID)
	require.NoError(t, err)
	n, err := svc2.ExpireTimedOutOrders(ctx)
	require.NoError(t, err)
	require.GreaterOrEqual(t, n, 1)
	require.NoError(t, db.QueryRowContext(ctx, `SELECT status FROM payment_orders WHERE id=$1`, res2.OrderID).Scan(&status))
	require.Equal(t, OrderStatusExpired, status)
	require.NoError(t, db.QueryRowContext(ctx, `SELECT status FROM usdt_amount_slots WHERE order_id=$1`, res2.OrderID).Scan(&slotStatus))
	require.Equal(t, "cooldown", slotStatus)
}

// R07: cooldown and grace are separate windows frozen on the order's intent.
// Grace only extends the payment deadline; the slot cooldown frozen at creation
// is what CancelOrder / ExpireTimedOutOrders use. Both paths must keep the
// original payment deadline and order expiry untouched, flag the intent for
// review, and never pick up a later settings change for an existing order.
func gc320R07CooldownGraceWindow(t *testing.T) {
	client, db, ctx := gc320Postgres(t)
	userID := gc320SeedUser(t, db, ctx)
	settings := gc320NativeSettings("binance", gc320BinanceAddress)
	settings[SettingNativeUsdtGraceMinutes] = "30"
	settings[SettingNativeUsdtCooldownMinutes] = "15"
	settings[SettingNativeUsdtMaxTailSteps] = "20"
	settings[SettingMaxPendingOrders] = "50"
	repo := &gc320SettingRepo{values: settings}
	now := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	cfgSvc := &PaymentConfigService{entClient: client, settingRepo: repo}
	cfgSvc.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
		return gc320QuoteFixture(now, "7"), nil
	}
	svc := &PaymentService{entClient: client, configService: cfgSvc, userRepo: &gc320UserRepo{db: db}}
	res, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: "cg-1", Now: now,
	})
	require.NoError(t, err)

	// Read the frozen windows and the original deadlines straight from the DB.
	var grace, cooldown int
	var deadline, orderExpires time.Time
	require.NoError(t, db.QueryRowContext(ctx, `SELECT grace_minutes, cooldown_minutes, payment_deadline FROM usdt_intents WHERE order_id=$1`, res.OrderID).Scan(&grace, &cooldown, &deadline))
	require.Equal(t, 30, grace, "grace frozen on the intent")
	require.Equal(t, 15, cooldown, "cooldown frozen on the intent")
	require.NoError(t, db.QueryRowContext(ctx, `SELECT expires_at FROM payment_orders WHERE id=$1`, res.OrderID).Scan(&orderExpires))
	require.WithinDuration(t, orderExpires.Add(30*time.Minute), deadline, time.Second,
		"payment_deadline = order expiry + grace (30m)")
	t.Logf("order_id=%d payment_orders.expires_at=%s usdt_intents.payment_deadline=%s grace_minutes=%d cooldown_minutes=%d",
		res.OrderID, orderExpires.Format(time.RFC3339), deadline.Format(time.RFC3339), grace, cooldown)

	// A later settings change must not alter the existing order's instruction.
	settings[SettingNativeUsdtCooldownMinutes] = "45"
	settings[SettingNativeUsdtGraceMinutes] = "10"

	before := time.Now().UTC()
	outcome, err := svc.CancelOrder(ctx, res.OrderID, userID)
	after := time.Now().UTC()
	require.NoError(t, err)
	require.Equal(t, checkPaidResultCancelled, outcome)

	var slotStatus string
	var cooldownUntil time.Time
	require.NoError(t, db.QueryRowContext(ctx, `SELECT status, cooldown_until FROM usdt_amount_slots WHERE order_id=$1`, res.OrderID).Scan(&slotStatus, &cooldownUntil))
	require.Equal(t, "cooldown", slotStatus)
	require.False(t, cooldownUntil.Before(before.Add(15*time.Minute-time.Second)),
		"cooldown_until %s is shorter than the frozen 15m cooldown", cooldownUntil.Format(time.RFC3339))
	require.False(t, cooldownUntil.After(after.Add(15*time.Minute+time.Second)),
		"cooldown_until %s is longer than the frozen 15m cooldown (grace 30m / later 45m setting must not be used)", cooldownUntil.Format(time.RFC3339))

	var deadlineAfter, expiresAfter time.Time
	var intentStatus string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT status, payment_deadline FROM usdt_intents WHERE order_id=$1`, res.OrderID).Scan(&intentStatus, &deadlineAfter))
	require.Equal(t, "needs_review", intentStatus)
	require.WithinDuration(t, deadline, deadlineAfter, time.Millisecond, "cancel must not move the original payment deadline")
	require.NoError(t, db.QueryRowContext(ctx, `SELECT expires_at FROM payment_orders WHERE id=$1`, res.OrderID).Scan(&expiresAfter))
	require.WithinDuration(t, orderExpires, expiresAfter, time.Millisecond, "cancel must not move the original order expiry")

	// Restore the settings, then exercise the expiry path with its own order.
	settings[SettingNativeUsdtCooldownMinutes] = "15"
	settings[SettingNativeUsdtGraceMinutes] = "30"
	second, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: "cg-2", Now: now,
	})
	require.NoError(t, err)
	var deadline2, expires2 time.Time
	require.NoError(t, db.QueryRowContext(ctx, `SELECT payment_deadline FROM usdt_intents WHERE order_id=$1`, second.OrderID).Scan(&deadline2))
	require.NoError(t, db.QueryRowContext(ctx, `SELECT expires_at FROM payment_orders WHERE id=$1`, second.OrderID).Scan(&expires2))
	// Only the order expiry is moved into the past (simulates a timed-out
	// order); the frozen payment deadline must stay as created.
	_, err = db.ExecContext(ctx, `UPDATE payment_orders SET expires_at = NOW() - interval '1 hour' WHERE id=$1`, second.OrderID)
	require.NoError(t, err)

	before2 := time.Now().UTC()
	n, err := svc.ExpireTimedOutOrders(ctx)
	after2 := time.Now().UTC()
	require.NoError(t, err)
	require.Equal(t, 1, n, "exactly the timed-out order is expired")

	var st2, slot2, ist2 string
	var cu2, deadline2After time.Time
	require.NoError(t, db.QueryRowContext(ctx, `SELECT status FROM payment_orders WHERE id=$1`, second.OrderID).Scan(&st2))
	require.Equal(t, OrderStatusExpired, st2)
	require.NoError(t, db.QueryRowContext(ctx, `SELECT status, cooldown_until FROM usdt_amount_slots WHERE order_id=$1`, second.OrderID).Scan(&slot2, &cu2))
	require.Equal(t, "cooldown", slot2)
	require.False(t, cu2.Before(before2.Add(15*time.Minute-time.Second)),
		"expiry cooldown_until %s is shorter than the frozen 15m cooldown", cu2.Format(time.RFC3339))
	require.False(t, cu2.After(after2.Add(15*time.Minute+time.Second)),
		"expiry cooldown_until %s is longer than the frozen 15m cooldown", cu2.Format(time.RFC3339))
	require.NoError(t, db.QueryRowContext(ctx, `SELECT status, payment_deadline FROM usdt_intents WHERE order_id=$1`, second.OrderID).Scan(&ist2, &deadline2After))
	require.Equal(t, "needs_review", ist2)
	require.WithinDuration(t, deadline2, deadline2After, time.Millisecond, "expiry must not move the original payment deadline")
	gc320EvidenceDump(t, db, ctx)
}

// R07: a failure to read the intent inside the cancel transaction must abort
// the whole cancel — no order row flipped to CANCELLED with its intent left
// awaiting_payment — and a later retry must succeed once the read works again.
func gc320R07CancelReadFailure(t *testing.T) {
	client, db, ctx := gc320Postgres(t)
	userID := gc320SeedUser(t, db, ctx)
	settings := gc320NativeSettings("binance", gc320BinanceAddress)
	settings[SettingNativeUsdtMaxTailSteps] = "20"
	settings[SettingMaxPendingOrders] = "50"
	repo := &gc320SettingRepo{values: settings}
	now := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	cfgSvc := &PaymentConfigService{entClient: client, settingRepo: repo}
	cfgSvc.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
		return gc320QuoteFixture(now, "7"), nil
	}
	svc := &PaymentService{entClient: client, configService: cfgSvc, userRepo: &gc320UserRepo{db: db}}
	res, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: "cr-1", Now: now,
	})
	require.NoError(t, err)

	// Make the intent lookup fail inside the cancel transaction.
	_, err = db.ExecContext(ctx, `ALTER TABLE usdt_intents RENAME TO usdt_intents_hidden`)
	require.NoError(t, err)
	outcome, cancelErr := svc.CancelOrder(ctx, res.OrderID, userID)
	_, restoreErr := db.ExecContext(ctx, `ALTER TABLE usdt_intents_hidden RENAME TO usdt_intents`)
	require.NoError(t, restoreErr)

	require.Error(t, cancelErr, "a failed intent read must surface as an error, never a silent success")
	require.Empty(t, outcome, "nothing may be reported as cancelled when the transaction rolled back")

	// Read back: every row of the order is still in its pre-cancel state.
	assertUntouched := func() {
		var oStatus, sStatus, iStatus string
		require.NoError(t, db.QueryRowContext(ctx, `SELECT status FROM payment_orders WHERE id=$1`, res.OrderID).Scan(&oStatus))
		require.Equal(t, OrderStatusPending, oStatus, "order must stay PENDING after a rolled-back cancel")
		require.NoError(t, db.QueryRowContext(ctx, `SELECT status FROM usdt_amount_slots WHERE order_id=$1`, res.OrderID).Scan(&sStatus))
		require.Equal(t, "active", sStatus, "slot must stay active after a rolled-back cancel")
		require.NoError(t, db.QueryRowContext(ctx, `SELECT status FROM usdt_intents WHERE order_id=$1`, res.OrderID).Scan(&iStatus))
		require.Equal(t, "awaiting_payment", iStatus, "intent must stay awaiting_payment after a rolled-back cancel")
	}
	assertUntouched()

	// Positive control: once the read works again the same cancel succeeds and
	// moves all three rows together.
	outcome2, err2 := svc.CancelOrder(ctx, res.OrderID, userID)
	require.NoError(t, err2)
	require.Equal(t, checkPaidResultCancelled, outcome2)
	var oStatus, sStatus, iStatus string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT status FROM payment_orders WHERE id=$1`, res.OrderID).Scan(&oStatus))
	require.Equal(t, OrderStatusCancelled, oStatus)
	require.NoError(t, db.QueryRowContext(ctx, `SELECT status FROM usdt_amount_slots WHERE order_id=$1`, res.OrderID).Scan(&sStatus))
	require.Equal(t, "cooldown", sStatus)
	require.NoError(t, db.QueryRowContext(ctx, `SELECT status FROM usdt_intents WHERE order_id=$1`, res.OrderID).Scan(&iStatus))
	require.Equal(t, "needs_review", iStatus)
}

// R07: the expiry batch must not swallow a cancel error. When the intent
// lookup fails, ExpireTimedOutOrders must return the error, must not count the
// order as expired, must leave it PENDING (no half-commit) and must be able to
// expire it on a later run once the read works again.
func gc320R07ExpireReadFailure(t *testing.T) {
	client, db, ctx := gc320Postgres(t)
	userID := gc320SeedUser(t, db, ctx)
	settings := gc320NativeSettings("binance", gc320BinanceAddress)
	settings[SettingNativeUsdtMaxTailSteps] = "20"
	settings[SettingMaxPendingOrders] = "50"
	repo := &gc320SettingRepo{values: settings}
	now := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	cfgSvc := &PaymentConfigService{entClient: client, settingRepo: repo}
	cfgSvc.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
		return gc320QuoteFixture(now, "7"), nil
	}
	svc := &PaymentService{entClient: client, configService: cfgSvc, userRepo: &gc320UserRepo{db: db}}
	res, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 70, NetworkKey: "binance", IdempotencyKey: "ex-1", Now: now,
	})
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE payment_orders SET expires_at = NOW() - interval '1 hour' WHERE id=$1`, res.OrderID)
	require.NoError(t, err)

	_, err = db.ExecContext(ctx, `ALTER TABLE usdt_intents RENAME TO usdt_intents_hidden`)
	require.NoError(t, err)
	n, expireErr := svc.ExpireTimedOutOrders(ctx)
	_, restoreErr := db.ExecContext(ctx, `ALTER TABLE usdt_intents_hidden RENAME TO usdt_intents`)
	require.NoError(t, restoreErr)

	require.Error(t, expireErr, "a failed cancel inside the expiry batch must be surfaced")
	require.Equal(t, 0, n, "an order whose cancel failed must not be counted as expired")

	var oStatus, sStatus, iStatus string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT status FROM payment_orders WHERE id=$1`, res.OrderID).Scan(&oStatus))
	require.Equal(t, OrderStatusPending, oStatus, "no half-commit: the order stays PENDING")
	require.NoError(t, db.QueryRowContext(ctx, `SELECT status FROM usdt_amount_slots WHERE order_id=$1`, res.OrderID).Scan(&sStatus))
	require.Equal(t, "active", sStatus)
	require.NoError(t, db.QueryRowContext(ctx, `SELECT status FROM usdt_intents WHERE order_id=$1`, res.OrderID).Scan(&iStatus))
	require.Equal(t, "awaiting_payment", iStatus)

	// Positive control: the next run works once the intent table is readable.
	n2, err2 := svc.ExpireTimedOutOrders(ctx)
	require.NoError(t, err2)
	require.Equal(t, 1, n2)
	require.NoError(t, db.QueryRowContext(ctx, `SELECT status FROM payment_orders WHERE id=$1`, res.OrderID).Scan(&oStatus))
	require.Equal(t, OrderStatusExpired, oStatus)
	require.NoError(t, db.QueryRowContext(ctx, `SELECT status FROM usdt_amount_slots WHERE order_id=$1`, res.OrderID).Scan(&sStatus))
	require.Equal(t, "cooldown", sStatus)
	require.NoError(t, db.QueryRowContext(ctx, `SELECT status FROM usdt_intents WHERE order_id=$1`, res.OrderID).Scan(&iStatus))
	require.Equal(t, "needs_review", iStatus)
}

// R11: the daily limit counts the channel's own currency and refuses the order
// before it is created.
func gc320R03DailyLimit(t *testing.T) {
	client, db, ctx := gc320Postgres(t)
	userID := gc320SeedUser(t, db, ctx)
	settings := gc320NativeSettings("binance", gc320BinanceAddress)
	settings[SettingNativeUsdtDailyLimit] = "100"
	repo := &gc320SettingRepo{values: settings}
	now := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	cfgSvc := &PaymentConfigService{entClient: client, settingRepo: repo}
	cfgSvc.nativeUsdtQuoteFunc = func(context.Context, *NativeUsdtConfig) (*NativeUsdtQuote, error) {
		return gc320QuoteFixture(now, "7"), nil
	}
	svc := &PaymentService{entClient: client, configService: cfgSvc, userRepo: &gc320UserRepo{db: db}}
	// Spend the window with a real order created through the channel, then mark
	// it completed+paid so the daily limit sees 63 CNY of spend today.
	// 63/7 = 9 terminates exactly; 90/7 does not (and is now refused rather
	// than silently truncated).
	seed, err := svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 63, NetworkKey: "binance", IdempotencyKey: "dl-seed", Now: now,
	})
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE payment_orders SET status='COMPLETED', paid_at=NOW() WHERE id=$1`, seed.OrderID)
	require.NoError(t, err)
	// the seeded order also occupies one slot; widen the tail budget so the next
	// refusal is caused by the daily limit, not by slot exhaustion.
	settings[SettingNativeUsdtMaxTailSteps] = "100"

	_, err = svc.CreateNativeUsdtOrder(ctx, NativeUsdtCreateOrderRequest{
		UserID: userID, Amount: 42, NetworkKey: "binance", IdempotencyKey: "dl-1", Now: now,
	})
	require.Error(t, err)
	require.Contains(t, []string{"DAILY_LIMIT_EXCEEDED", "DAILY_LIMIT_REACHED", "LIMIT_EXCEEDED"}, infraerrors.Reason(err), "reason: %s", infraerrors.Reason(err))
	var count int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM usdt_intents`).Scan(&count))
	require.Equal(t, 1, count, "only the seeded intent exists; the refused order created none")
}

// R03: native_usdt branches before provider selection, never calls an upstream
// gateway, enforces limits before creating the order and leaves other providers
// untouched.
func TestGC320R03(t *testing.T) {
	t.Run("order_api", gc320R03OrderAPI)
	t.Run("single_usdt_entry", gc320R03SingleUsdtEntry)
	t.Run("daily_limit", gc320R03DailyLimit)
	t.Run("order_row_shape", gc320R03OrderRowShape)
}

// R05: slot exhaustion, collision between adjacent base prices and reuse /
// cross-network protection; a network without a usable address cannot create
// orders while its stored disabled state is preserved.
func TestGC320R05(t *testing.T) {
	t.Run("first_free_slot", gc320R05FirstFreeSlot)
	t.Run("slot_exhaustion", gc320R05SlotExhaustion)
	t.Run("same_address_other_network", gc320R05SameAddressOtherNetwork)
	t.Run("unavailable_network", gc320R05UnavailableNetwork)
}

// R07: cancel and expiry never query EPUSDT, move the slot to cooldown, flag
// review; quote expiry blocks only new orders.
func TestGC320R07(t *testing.T) {
	t.Run("cancel_cooldown", gc320R07CancelCooldown)
	t.Run("cancel_api", gc320R07CancelAPI)
	t.Run("cooldown_grace_window", gc320R07CooldownGraceWindow)
	t.Run("cancel_read_failure", gc320R07CancelReadFailure)
	t.Run("expire_read_failure", gc320R07ExpireReadFailure)
	t.Run("quote_expiry_new_orders_only", gc320R07QuoteExpiry)
	t.Run("quote_transport", gc320R07QuoteTransport)
}
