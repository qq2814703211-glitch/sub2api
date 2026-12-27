package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/payment"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/usdt"
	"github.com/shopspring/decimal"
)

// NativeUsdtCreateOrderRequest carries the inputs for the in-site USDT order.
// Only site-side fields exist: the browser never supplies amounts to pay,
// receive address, confirmations or a user id.
type NativeUsdtCreateOrderRequest struct {
	UserID         int64
	Amount         float64 // fiat recharge amount entered by the user
	OrderType      string
	NetworkKey     string
	IdempotencyKey string
	ClientIP       string
	SrcHost        string
	SrcURL         string
	ReturnURL      string
	PaymentSource  string
	Locale         string
	Now            time.Time
}

// NativeUsdtOrderResult is the frozen order instruction shown to the user.
type NativeUsdtOrderResult struct {
	OrderID               int64          `json:"order_id"`
	IntentID              int64          `json:"intent_id"`
	OutTradeNo            string         `json:"out_trade_no"`
	Status                string         `json:"status"`
	PaymentType           string         `json:"payment_type"`
	Currency              string         `json:"currency"`
	BaseAmount            string         `json:"base_amount"`
	PayAmount             string         `json:"pay_amount"`
	CreditAmount          string         `json:"credit_amount"`
	Network               string         `json:"network"`
	NetworkDisplayName    string         `json:"network_display_name"`
	ChainIdentity         string         `json:"chain_identity"`
	AssetSymbol           string         `json:"asset"`
	AssetContract         string         `json:"asset_contract"`
	AssetDecimals         int            `json:"asset_decimals"`
	ReceiveAddress        string         `json:"receive_address"`
	PayableUSDT           string         `json:"payable_usdt"`
	PayableRawUnits       string         `json:"payable_raw_units"`
	RequiredConfirmations int            `json:"required_confirmations"`
	QuoteSource           string         `json:"quote_source"`
	QuoteExpiresAt        string         `json:"quote_expires_at"`
	PaymentDeadline       string         `json:"payment_deadline"`
	ConfigVersion         int64          `json:"config_version"`
	OrderAmount           float64        `json:"order_amount"`
	OrderPayAmount        float64        `json:"order_pay_amount"`
	OrderFeeRate          float64        `json:"order_fee_rate"`
	OrderExpiresAt        time.Time      `json:"order_expires_at"`
	IdempotencyReplayed   bool           `json:"-"`
	ProviderSnapshot      map[string]any `json:"-"`
}

// CreateNativeUsdtOrder validates inputs, reserves a payable slot and inserts
// the payment_orders row, the usdt_intents row, the usdt_amount_slots row and
// the idempotency bind in one transaction. The request never leaves the site:
// no old EPUSDT gateway is contacted for native_usdt orders.
func (s *PaymentService) CreateNativeUsdtOrder(ctx context.Context, req NativeUsdtCreateOrderRequest) (*NativeUsdtOrderResult, error) {
	return s.createNativeUsdtOrder(ctx, req, false)
}

func (s *PaymentService) createNativeUsdtOrder(ctx context.Context, req NativeUsdtCreateOrderRequest, checkSitePayment bool) (*NativeUsdtOrderResult, error) {
	if req.Now.IsZero() {
		req.Now = time.Now()
	}
	if req.OrderType == "" {
		req.OrderType = payment.OrderTypeBalance
	}
	if req.OrderType != payment.OrderTypeBalance {
		return nil, infraerrors.BadRequest("UNSUPPORTED_ORDER_TYPE", "native_usdt only supports balance recharge")
	}
	if s == nil || s.entClient == nil || s.configService == nil {
		return nil, infraerrors.ServiceUnavailable("NATIVE_USDT_UNAVAILABLE", "native usdt is unavailable")
	}
	network, err := usdt.Resolve(req.NetworkKey)
	if err != nil {
		return nil, infraerrors.BadRequest("UNKNOWN_USDT_NETWORK", "unknown usdt network")
	}
	// The same idempotency key may only produce one order. The unique bind is
	// inserted in the same transaction as the order row; an existing order is
	// returned unchanged with IdempotencyReplayed=true — but only when the
	// request is the same one the key was bound to.
	if normalizedKey := strings.TrimSpace(req.IdempotencyKey); normalizedKey != "" {
		existing, lookupErr := s.lookupNativeUsdtByIdempotency(ctx, req.UserID, normalizedKey)
		if lookupErr != nil {
			return nil, lookupErr
		}
		if existing != nil {
			if !nativeUsdtReplayMatchesRequest(existing, req, network) {
				return nil, nativeUsdtIdempotencyConflict()
			}
			existing.IdempotencyReplayed = true
			return existing, nil
		}
	}

	if checkSitePayment {
		cfg, err := s.configService.GetPaymentConfig(ctx)
		if err != nil {
			return nil, fmt.Errorf("get payment config: %w", err)
		}
		if !cfg.Enabled {
			return nil, infraerrors.Forbidden("PAYMENT_DISABLED", "payment system is disabled")
		}
		if !cfg.NativeUsdtEnabled {
			return nil, infraerrors.Forbidden("NATIVE_USDT_DISABLED", "in-site USDT recharge is disabled")
		}
		if cfg.BalanceDisabled {
			return nil, infraerrors.Forbidden("BALANCE_PAYMENT_DISABLED", "balance recharge has been disabled")
		}
		if err := s.checkCancelRateLimit(ctx, req.UserID, cfg); err != nil {
			return nil, err
		}
	}
	cfg, err := s.configService.GetNativeUsdtConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("get native usdt config: %w", err)
	}
	if !cfg.Enabled {
		return nil, infraerrors.Forbidden("NATIVE_USDT_DISABLED", "in-site USDT recharge is disabled")
	}
	if err := validateNativeUsdtSettings(cfg); err != nil {
		return nil, err
	}
	state, err := s.nativeUsdtNetworkState(cfg, network.Key)
	if err != nil {
		return nil, err
	}
	if state.Status != NativeUsdtStatusAvailable {
		return nil, infraerrors.BadRequest("NATIVE_USDT_NETWORK_UNAVAILABLE", "network is not available for new orders").
			WithMetadata(map[string]string{"network": network.Key, "status": state.Status})
	}
	if _, err := network.CanonicalAddress(state.ReceiveAddress); err != nil {
		return nil, infraerrors.BadRequest("NATIVE_USDT_NETWORK_UNAVAILABLE", "network is not available for new orders").
			WithMetadata(map[string]string{"network": network.Key, "status": NativeUsdtStatusNoAddress})
	}

	// Amount validation follows the existing balance-recharge rules.
	if err := validateNativeUsdtAmount(req.Amount, cfg); err != nil {
		return nil, err
	}

	user, err := s.userRepo.GetByID(ctx, req.UserID)
	if err != nil {
		return nil, fmt.Errorf("get user: %w", err)
	}
	if user.Status != payment.EntityStatusActive {
		return nil, infraerrors.Forbidden("USER_INACTIVE", "user account is disabled")
	}

	// Quote is fetched before the transaction: an expired quote never creates
	// a new order, and an existing order is never re-priced afterwards.
	quote, err := s.configService.GetNativeUsdtQuote(ctx, cfg)
	if err != nil {
		return nil, err
	}
	cnyPerUSDT, usdtPerCNY, err := nativeUsdtQuoteExactDirections(quote, req.Now)
	if err != nil {
		return nil, err
	}

	// Fiat pricing reuses the existing balance rules: fee applies to the fiat
	// payable and the credit is computed from the base amount.
	orderAmount := calculateCreditedBalance(req.Amount, cfg.BalanceMultiplier)
	payAmountStr, _, err := calculateCreateOrderPayAmount(req.Amount, cfg.FeeRate, payment.DefaultPaymentCurrency)
	if err != nil {
		return nil, err
	}
	creditBaseStr := decimal.NewFromFloat(req.Amount).StringFixed(2)
	expectedCreditStr := decimal.NewFromFloat(orderAmount).StringFixed(2)

	amounts, err := calculateNativeUsdtAmounts(nativeUsdtAmountInput{
		Currency:         payment.DefaultPaymentCurrency,
		BaseAmountFiat:   creditBaseStr,
		PayAmountFiat:    payAmountStr,
		CreditBaseAmount: creditBaseStr,
		ExpectedCredit:   expectedCreditStr,
		CNYPerUSDT:       cnyPerUSDT,
		USDTPerCNY:       usdtPerCNY,
		Step:             cfg.Step,
		MaxTailSteps:     cfg.MaxTailSteps,
		AssetDecimals:    network.AssetDecimals,
		QuoteSource:      quote.Source,
		QuoteTradeType:   quote.TradeType,
		QuoteFetchedAt:   quote.FetchedAt.UTC().Format(time.RFC3339Nano),
		QuoteExpiresAt:   quote.ExpiresAt.UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		return nil, err
	}

	return s.createNativeUsdtOrderInTx(ctx, req, cfg, user, network, state, quote, amounts, orderAmount, payAmountStr)
}

func (s *PaymentService) nativeUsdtNetworkState(cfg *NativeUsdtConfig, key string) (NativeUsdtNetworkSource, error) {
	for _, st := range s.configService.NativeUsdtNetworkStates(cfg) {
		if st.Network.Key == key {
			return st, nil
		}
	}
	return NativeUsdtNetworkSource{}, infraerrors.BadRequest("UNKNOWN_USDT_NETWORK", "unknown usdt network")
}

func validateNativeUsdtAmount(amount float64, cfg *NativeUsdtConfig) error {
	if amount <= 0 || amount != amount || amount > 1e15 {
		return infraerrors.BadRequest("INVALID_AMOUNT", "amount must be a positive number")
	}
	if cfg.MinAmount > 0 && amount < cfg.MinAmount {
		return infraerrors.BadRequest("INVALID_AMOUNT", "amount out of range").
			WithMetadata(map[string]string{"min": fmt.Sprintf("%.2f", cfg.MinAmount), "max": fmt.Sprintf("%.2f", cfg.MaxAmount)})
	}
	if cfg.MaxAmount > 0 && amount > cfg.MaxAmount {
		return infraerrors.BadRequest("INVALID_AMOUNT", "amount out of range").
			WithMetadata(map[string]string{"min": fmt.Sprintf("%.2f", cfg.MinAmount), "max": fmt.Sprintf("%.2f", cfg.MaxAmount)})
	}
	if amount != decimal.NewFromFloat(amount).Round(2).InexactFloat64() {
		return infraerrors.BadRequest("INVALID_AMOUNT", "amount exceeds currency precision")
	}
	return nil
}

// nativeUsdtReplayMatchesRequest reports whether a stored order may be returned
// for a replay of this request. A key is bound to one concrete intent: the same
// fiat amount and the same chain identity (aliases such as bsc/binance resolve
// to the same identity). Anything else is a different request and must be
// refused instead of silently handing out the old order.
func nativeUsdtReplayMatchesRequest(existing *NativeUsdtOrderResult, req NativeUsdtCreateOrderRequest, network usdt.Network) bool {
	if existing == nil || req.Amount <= 0 || req.Amount != req.Amount || req.Amount > 1e15 {
		return false
	}
	requested := decimal.NewFromFloat(req.Amount)
	stored, err := decimal.NewFromString(strings.TrimSpace(existing.BaseAmount))
	if err != nil || !stored.Equal(requested) {
		return false
	}
	if strings.TrimSpace(existing.ChainIdentity) != network.Identity() {
		return false
	}
	return true
}

func nativeUsdtIdempotencyConflict() error {
	return infraerrors.Conflict("IDEMPOTENCY_CONFLICT",
		"idempotency key already used for a different request").
		WithMetadata(map[string]string{"parameter": "idempotency_key"})
}

// createNativeUsdtOrderInTx performs the single transaction: slot reservation,
// order row, intent row, slot row, idempotency bind. Any failure rolls the
// whole set back; no orphan slot or order survives.
func (s *PaymentService) createNativeUsdtOrderInTx(ctx context.Context, req NativeUsdtCreateOrderRequest, cfg *NativeUsdtConfig, user *User, network usdt.Network, state NativeUsdtNetworkSource, quote *NativeUsdtQuote, amounts *NativeUsdtAmounts, orderAmount float64, payAmountStr string) (*NativeUsdtOrderResult, error) {
	tx, err := s.entClient.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin native usdt transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	txClient := tx.Client()

	// Serialize per user first, then re-decide idempotency: a concurrent request
	// with the same key that was waiting on this lock must observe the winner's
	// order and replay it, instead of being refused by the pending-order cap.
	idempotencyKey := strings.TrimSpace(req.IdempotencyKey)
	if err := lockPaymentOrderUser(ctx, txClient, req.UserID); err != nil {
		return nil, err
	}
	if idempotencyKey != "" {
		existing, lookupErr := lookupNativeUsdtByIdempotencyWithClient(ctx, txClient, req.UserID, idempotencyKey)
		if lookupErr != nil {
			return nil, lookupErr
		}
		if existing != nil {
			if !nativeUsdtReplayMatchesRequest(existing, req, network) {
				return nil, nativeUsdtIdempotencyConflict()
			}
			existing.IdempotencyReplayed = true
			_ = tx.Rollback()
			return existing, nil
		}
	}
	// Waiting on the per-user lock may have pushed this genuinely new order past
	// the quote's validity, so expiry is re-checked here against the trusted wall
	// clock — never the request-start clock and never the transaction-start NOW(),
	// which is frozen before the lock wait. Same-key replays returned above and
	// are not re-priced by an older quote.
	if err := nativeUsdtRequireFreshQuote(quote, time.Now()); err != nil {
		return nil, err
	}
	if err := s.checkPendingLimitLocked(ctx, tx, req.UserID, cfg.MaxPendingOrders); err != nil {
		return nil, err
	}
	if err := s.checkNativeUsdtDailyLimit(ctx, tx, req.UserID, req.Amount, cfg.DailyLimit); err != nil {
		return nil, err
	}

	tm := cfg.OrderTimeoutMin
	if tm <= 0 {
		tm = defaultOrderTimeoutMin
	}
	now := req.Now
	exp := now.Add(time.Duration(tm) * time.Minute)
	deadline := exp.Add(time.Duration(cfg.GraceMinutes) * time.Minute)
	outTradeNo, err := s.allocateOutTradeNo(ctx, tx)
	if err != nil {
		return nil, err
	}

	// Idempotency bind insert: the unique index (user_id, idempotency_key) is
	// still the final arbiter (e.g. a bind written by a non-locking writer).
	if idempotencyKey != "" {
		if err := insertNativeUsdtIdempotencyBind(ctx, txClient, req.UserID, idempotencyKey, outTradeNo); err != nil {
			if isNativeUsdtUniqueViolation(err) {
				// Another request won the same key; return its order.
				_ = tx.Rollback()
				if existing, lookupErr := s.lookupNativeUsdtByIdempotency(ctx, req.UserID, idempotencyKey); lookupErr == nil && existing != nil {
					if !nativeUsdtReplayMatchesRequest(existing, req, network) {
						return nil, nativeUsdtIdempotencyConflict()
					}
					existing.IdempotencyReplayed = true
					return existing, nil
				}
				return nil, nativeUsdtIdempotencyConflict()
			}
			return nil, fmt.Errorf("reserve native usdt idempotency: %w", err)
		}
	}

	canonicalAddress, err := network.CanonicalAddress(state.ReceiveAddress)
	if err != nil {
		return nil, err
	}
	slotStep, err := parseNativeUsdtStep(cfg.Step)
	if err != nil {
		return nil, err
	}
	stepRaw, err := decimalToRawUnits(slotStep, network.AssetDecimals)
	if err != nil {
		return nil, err
	}
	// Reserve the slot first against the still-pending intent id=0 (placeholder)
	// is impossible due to the FK, so the order and intent are inserted first
	// and then the slot reservation converges on a free amount; if it exhausts,
	// the transaction rolls back the order and intent too.
	order, err := s.insertNativeUsdtOrderRow(ctx, tx, req, user, cfg, now, exp, outTradeNo, orderAmount, payAmountStr)
	if err != nil {
		return nil, err
	}
	intent := &NativeUsdtIntentRecord{
		OrderID:                 order.ID,
		UserID:                  req.UserID,
		OutTradeNo:              outTradeNo,
		Status:                  "awaiting_payment",
		NetworkKey:              network.Key,
		ChainIdentity:           network.Identity(),
		ChainFamily:             string(network.Family),
		ChainID:                 network.ChainID,
		Cluster:                 network.Cluster,
		AssetSymbol:             "USDT",
		AssetContract:           network.AssetContract,
		AssetDecimals:           network.AssetDecimals,
		ReceiveAddress:          state.ReceiveAddress,
		ReceiveAddressCanonical: canonicalAddress,
		Currency:                amounts.Currency,
		BaseAmount:              amounts.BaseAmount,
		// Seeded with the tail-free base amount; the row is updated with the
		// final slot amount in the same transaction once the slot is reserved.
		PayableAmount:         trimDecimalPadding(amounts.BaseUSDT),
		PayableRawUnits:       amounts.BaseRawUnits,
		QuoteSource:           quote.Source,
		QuoteTradeType:        quote.TradeType,
		QuoteCNYPerUSDT:       amounts.QuoteCNYPerUSDT,
		QuoteFetchedAt:        quote.FetchedAt,
		QuoteExpiresAt:        quote.ExpiresAt,
		CreditBaseAmount:      amounts.CreditBaseAmount,
		CreditMultiplier:      decimal.NewFromFloat(cfg.BalanceMultiplier).String(),
		ExpectedCredit:        amounts.ExpectedCredit,
		RequiredConfirmations: state.MinConfirmations,
		GraceMinutes:          cfg.GraceMinutes,
		CooldownMinutes:       cfg.CooldownMinutes,
		PaymentDeadline:       deadline,
		ConfigVersion:         cfg.NetworksVersion,
		SnapshotVersion:       2,
	}
	intentID, err := insertNativeUsdtIntentRow(ctx, txClient, intent)
	if err != nil {
		return nil, err
	}
	intent.ID = intentID

	slot, err := reserveNativeUsdtSlot(ctx, txClient, nativeUsdtSlotReservation{
		IntentID:                intentID,
		OrderID:                 order.ID,
		NetworkKey:              network.Key,
		ChainIdentity:           network.Identity(),
		AssetContract:           network.AssetContract,
		ReceiveAddressCanonical: canonicalAddress,
		BaseRawUnits:            amounts.BaseRawUnits,
		StepRawUnits:            stepRaw.String(),
		MaxSteps:                cfg.MaxTailSteps,
		// Always start at offset 1 and take the FIRST free step: a hole freed by
		// an earlier released cooldown must be refilled before any higher offset,
		// so the payable amount never drifts upward just because an order id is
		// larger. The DB unique index still arbitrates concurrent claims.
		StartSeed:       0,
		CooldownMinutes: cfg.CooldownMinutes,
		Now:             now,
	})
	if err != nil {
		// Roll back order, intent and idempotency bind; no orphan slot.
		return nil, err
	}

	intent.PayableRawUnits = slot.PayableRawUnits
	intent.PayableAmount = slotPayableAmount(slot.PayableRawUnits, network.AssetDecimals)
	amounts.PayableRawUnits = slot.PayableRawUnits
	amounts.PayableUSDT = intent.PayableAmount
	amounts.TailSteps = slot.SlotOffset

	if err := updateNativeUsdtIntentAmounts(ctx, txClient, intentID, intent.PayableAmount, intent.PayableRawUnits); err != nil {
		return nil, err
	}

	snapshot := NativeUsdtIntentSnapshot(intent, network, amounts, cfg.NetworksVersion)
	if _, err := tx.PaymentOrder.UpdateOneID(order.ID).SetProviderSnapshot(snapshot).Save(ctx); err != nil {
		return nil, fmt.Errorf("set native usdt snapshot: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit native usdt order: %w", err)
	}
	s.writeAuditLog(ctx, order.ID, "ORDER_CREATED", fmt.Sprintf("user:%d", req.UserID), map[string]any{
		"paymentAmount":   req.Amount,
		"creditedAmount":  order.Amount,
		"payAmount":       order.PayAmount,
		"paymentType":     payment.TypeNativeUsdt,
		"orderType":       req.OrderType,
		"network":         network.Key,
		"payableRawUnits": intent.PayableRawUnits,
	})
	return nativeUsdtOrderResult(order, intent, slot, network, state, amounts, false), nil
}

func (s *PaymentService) insertNativeUsdtOrderRow(ctx context.Context, tx *dbent.Tx, req NativeUsdtCreateOrderRequest, user *User, cfg *NativeUsdtConfig, now, exp time.Time, outTradeNo string, orderAmount float64, payAmountStr string) (*dbent.PaymentOrder, error) {
	payAmount, err := decimal.NewFromString(payAmountStr)
	if err != nil {
		return nil, err
	}
	order, err := tx.PaymentOrder.Create().
		SetUserID(req.UserID).
		SetUserEmail(user.Email).
		SetUserName(user.Username).
		SetNillableUserNotes(psNilIfEmpty(user.Notes)).
		SetAmount(orderAmount).
		SetPayAmount(payAmount.InexactFloat64()).
		SetFeeRate(cfg.FeeRate).
		SetBonusAmount(0).
		SetRechargeCode("").
		SetOutTradeNo(outTradeNo).
		SetPaymentType(payment.TypeNativeUsdt).
		SetPaymentTradeNo("").
		SetOrderType(payment.OrderTypeBalance).
		SetStatus(OrderStatusPending).
		SetExpiresAt(exp).
		SetClientIP(req.ClientIP).
		SetSrcHost(req.SrcHost).
		SetProviderKey(payment.TypeNativeUsdt).
		Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("create native usdt order: %w", err)
	}
	code := fmt.Sprintf("PAY-%d-%d", order.ID, time.Now().UnixNano()%100000)
	order, err = tx.PaymentOrder.UpdateOneID(order.ID).SetRechargeCode(code).Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("set native usdt recharge code: %w", err)
	}
	return order, nil
}

func (s *PaymentService) checkNativeUsdtDailyLimit(ctx context.Context, tx *dbent.Tx, userID int64, amount, limit float64) error {
	if limit <= 0 {
		return nil
	}
	return s.checkDailyLimit(ctx, tx, userID, payment.TypeNativeUsdt, payment.DefaultPaymentCurrency, amount, limit)
}

func slotPayableAmount(rawUnits string, decimals int) string {
	raw, err := decimal.NewFromString(strings.TrimSpace(rawUnits))
	if err != nil {
		return ""
	}
	// Trim the storage padding of NUMERIC(38,18) so 10.0001 does not come back
	// as 10.000100000000000000; never rounds.
	return strings.TrimRight(strings.TrimRight(raw.Shift(-int32(decimals)).String(), "0"), ".")
}

func nativeUsdtOrderResult(order *dbent.PaymentOrder, intent *NativeUsdtIntentRecord, slot *nativeUsdtSlotRecord, network usdt.Network, state NativeUsdtNetworkSource, amounts *NativeUsdtAmounts, replayed bool) *NativeUsdtOrderResult {
	res := &NativeUsdtOrderResult{
		OrderID:               order.ID,
		IntentID:              intent.ID,
		OutTradeNo:            order.OutTradeNo,
		Status:                order.Status,
		PaymentType:           payment.TypeNativeUsdt,
		Currency:              intent.Currency,
		BaseAmount:            intent.BaseAmount,
		PayAmount:             amounts.PayAmount,
		CreditAmount:          intent.ExpectedCredit,
		Network:               network.Key,
		NetworkDisplayName:    network.DisplayName,
		ChainIdentity:         network.Identity(),
		AssetSymbol:           intent.AssetSymbol,
		AssetContract:         network.AssetContract,
		AssetDecimals:         network.AssetDecimals,
		ReceiveAddress:        intent.ReceiveAddress,
		PayableUSDT:           intent.PayableAmount,
		PayableRawUnits:       intent.PayableRawUnits,
		RequiredConfirmations: state.MinConfirmations,
		QuoteSource:           quoteSourceOrDefault(intent),
		QuoteExpiresAt:        intent.QuoteExpiresAt.UTC().Format(time.RFC3339),
		PaymentDeadline:       intent.PaymentDeadline.UTC().Format(time.RFC3339),
		ConfigVersion:         intent.ConfigVersion,
		OrderAmount:           order.Amount,
		OrderPayAmount:        order.PayAmount,
		OrderFeeRate:          order.FeeRate,
		OrderExpiresAt:        order.ExpiresAt,
		IdempotencyReplayed:   replayed,
		ProviderSnapshot:      NativeUsdtIntentSnapshot(intent, network, amounts, intent.ConfigVersion),
	}
	_ = slot
	return res
}

func quoteSourceOrDefault(intent *NativeUsdtIntentRecord) string {
	if intent == nil {
		return ""
	}
	return intent.QuoteSource
}

func nativeUsdtRandomHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return strings.Repeat("0", n*2)
	}
	return hex.EncodeToString(buf)
}

func nativeUsdtDialectIsPostgres(client *dbent.Client) bool {
	return client != nil && client.Driver() != nil && client.Driver().Dialect() == dialect.Postgres
}
