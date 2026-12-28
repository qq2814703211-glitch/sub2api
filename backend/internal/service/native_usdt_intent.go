package service

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/usdt"
	"github.com/lib/pq"
	"github.com/shopspring/decimal"
)

// NativeUsdtIntentRecord is one immutable usdt_intents row.
type NativeUsdtIntentRecord struct {
	ID                      int64
	OrderID                 int64
	UserID                  int64
	OutTradeNo              string
	Status                  string
	NetworkKey              string
	ChainIdentity           string
	ChainFamily             string
	ChainID                 string
	Cluster                 string
	AssetSymbol             string
	AssetContract           string
	AssetDecimals           int
	ReceiveAddress          string
	ReceiveAddressCanonical string
	Currency                string
	BaseAmount              string
	PayableAmount           string
	PayableRawUnits         string
	QuoteSource             string
	QuoteTradeType          string
	QuoteCNYPerUSDT         string
	QuoteFetchedAt          time.Time
	QuoteExpiresAt          time.Time
	CreditBaseAmount        string
	CreditMultiplier        string
	ExpectedCredit          string
	RequiredConfirmations   int
	GraceMinutes            int
	CooldownMinutes         int
	PaymentDeadline         time.Time
	ConfigVersion           int64
	SnapshotVersion         int
	IdempotencyKey          string
	CreatedAt               time.Time
}

type nativeUsdtSlotRecord struct {
	ID                      int64
	IntentID                int64
	OrderID                 int64
	NetworkKey              string
	ChainIdentity           string
	AssetContract           string
	ReceiveAddressCanonical string
	PayableRawUnits         string
	BaseRawUnits            string
	SlotOffset              int
	SlotStep                string
	Status                  string
	CooldownUntil           time.Time
}

type nativeUsdtSlotKey struct {
	ChainIdentity           string
	AssetContract           string
	ReceiveAddressCanonical string
}

type nativeUsdtSlotReservation struct {
	IntentID                int64
	OrderID                 int64
	NetworkKey              string
	ChainIdentity           string
	AssetContract           string
	ReceiveAddressCanonical string
	BaseRawUnits            string
	StepRawUnits            string
	MaxPayableRawUnits      decimal.Decimal
	MaxSteps                int
	CooldownMinutes         int
	Now                     time.Time
}

func nativeUsdtDialect(client *dbent.Client) string {
	if client == nil || client.Driver() == nil {
		return dialect.Postgres
	}
	return client.Driver().Dialect()
}

func nativeUsdtPG(client *dbent.Client) bool {
	return nativeUsdtDialect(client) == dialect.Postgres
}

// insertNativeUsdtIdempotencyBind stores the (user, key, out_trade_no) bind in
// the same transaction as the order. The unique partial index (user_id,
// idempotency_key) is the arbiter for concurrent duplicates.
func insertNativeUsdtIdempotencyBind(ctx context.Context, client *dbent.Client, userID int64, key, outTradeNo string) error {
	if client == nil {
		return fmt.Errorf("nil client")
	}
	var query string
	args := []any{userID, strings.TrimSpace(key), strings.TrimSpace(outTradeNo)}
	if nativeUsdtPG(client) {
		query = `INSERT INTO usdt_idempotency_binds (user_id, idempotency_key, out_trade_no, created_at)
			VALUES ($1, $2, $3, NOW())`
	} else {
		query = `INSERT INTO usdt_idempotency_binds (user_id, idempotency_key, out_trade_no, created_at)
			VALUES (?, ?, ?, CURRENT_TIMESTAMP)`
	}
	if _, err := client.ExecContext(ctx, query, args...); err != nil {
		return err
	}
	return nil
}

func insertNativeUsdtIntentRow(ctx context.Context, client *dbent.Client, in *NativeUsdtIntentRecord) (int64, error) {
	if client == nil {
		return 0, fmt.Errorf("nil client")
	}
	var query string
	args := []any{
		in.OrderID, in.UserID, in.OutTradeNo, in.Status, in.NetworkKey, in.ChainIdentity, in.ChainFamily, in.ChainID, in.Cluster,
		in.AssetSymbol, in.AssetContract, in.AssetDecimals, in.ReceiveAddress, in.ReceiveAddressCanonical,
		in.Currency, in.BaseAmount, in.PayableAmount, in.PayableRawUnits,
		in.QuoteSource, in.QuoteTradeType, in.QuoteCNYPerUSDT, in.QuoteFetchedAt, in.QuoteExpiresAt,
		in.CreditBaseAmount, in.CreditMultiplier, in.ExpectedCredit,
		in.RequiredConfirmations, in.GraceMinutes, in.PaymentDeadline, in.ConfigVersion, in.SnapshotVersion, in.IdempotencyKey,
		in.CooldownMinutes,
	}
	if nativeUsdtPG(client) {
		query = `INSERT INTO usdt_intents
			(order_id, user_id, out_trade_no, status, network_key, chain_identity, chain_family, chain_id, cluster,
			 asset_symbol, asset_contract, asset_decimals, receive_address, receive_address_canonical,
			 currency, base_amount, payable_amount, payable_raw_units,
			 quote_source, quote_trade_type, quote_cny_per_usdt, quote_fetched_at, quote_expires_at,
			 credit_base_amount, credit_multiplier, expected_credit,
			 required_confirmations, grace_minutes, payment_deadline, config_version, snapshot_version, idempotency_key,
			 cooldown_minutes, created_at, updated_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16::numeric,$17::numeric,$18::numeric,
			        $19,$20,$21::numeric,$22,$23,$24::numeric,$25::numeric,$26::numeric,
			        $27,$28,$29,$30,$31,$32,$33,NOW(),NOW())
			RETURNING id`
		rows, err := client.QueryContext(ctx, query, args...)
		if err != nil {
			return 0, fmt.Errorf("insert usdt intent: %w", err)
		}
		defer func() { _ = rows.Close() }()
		if !rows.Next() {
			if err := rows.Err(); err != nil {
				return 0, err
			}
			return 0, fmt.Errorf("insert usdt intent returned no id")
		}
		var id int64
		if err := rows.Scan(&id); err != nil {
			return 0, err
		}
		_ = rows.Close()
		return id, nil
	}
	query = `INSERT INTO usdt_intents
		(order_id, user_id, out_trade_no, status, network_key, chain_identity, chain_family, chain_id, cluster,
		 asset_symbol, asset_contract, asset_decimals, receive_address, receive_address_canonical,
		 currency, base_amount, payable_amount, payable_raw_units,
		 quote_source, quote_trade_type, quote_cny_per_usdt, quote_fetched_at, quote_expires_at,
		 credit_base_amount, credit_multiplier, expected_credit,
		 required_confirmations, grace_minutes, payment_deadline, config_version, snapshot_version, idempotency_key,
		 cooldown_minutes, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`
	res, err := client.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, fmt.Errorf("insert usdt intent: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	return id, nil
}

func updateNativeUsdtIntentAmounts(ctx context.Context, client *dbent.Client, intentID int64, payableAmount, payableRawUnits string) error {
	if client == nil {
		return fmt.Errorf("nil client")
	}
	var query string
	args := []any{payableAmount, payableRawUnits, intentID}
	if nativeUsdtPG(client) {
		query = `UPDATE usdt_intents SET payable_amount = $1::numeric, payable_raw_units = $2::numeric, updated_at = NOW() WHERE id = $3`
	} else {
		query = `UPDATE usdt_intents SET payable_amount = ?, payable_raw_units = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`
	}
	if _, err := client.ExecContext(ctx, query, args...); err != nil {
		return fmt.Errorf("update usdt intent amounts: %w", err)
	}
	return nil
}

// The scanner treats an earlier unresolved instruction for the same raw
// amount as ambiguous, even after the slot's finalized scan has released it.
func listOccupiedNativeUsdtSlots(ctx context.Context, client *dbent.Client, key nativeUsdtSlotKey, intentID int64, firstRaw, lastRaw string) (map[string]bool, error) {
	var query string
	args := []any{key.ChainIdentity, key.AssetContract, key.ReceiveAddressCanonical, firstRaw, lastRaw}
	if nativeUsdtPG(client) {
		query = `SELECT payable_raw_units::text FROM usdt_amount_slots
			WHERE chain_identity = $1 AND asset_contract = $2 AND receive_address_canonical = $3
			  AND payable_raw_units BETWEEN $4::numeric AND $5::numeric AND status IN ('active','cooldown')
			UNION ALL
			SELECT i.payable_raw_units::text FROM usdt_intents i JOIN payment_orders o ON o.id = i.order_id
			WHERE i.chain_identity = $1 AND i.asset_contract = $2 AND i.receive_address_canonical = $3
			  AND i.payable_raw_units BETWEEN $4::numeric AND $5::numeric AND i.id <> $6
			  AND o.status IN ($7, $8, $9)`
	} else {
		query = `SELECT CAST(payable_raw_units AS TEXT) FROM usdt_amount_slots
			WHERE chain_identity = ? AND asset_contract = ? AND receive_address_canonical = ?
			  AND payable_raw_units BETWEEN ? AND ? AND status IN ('active','cooldown')
			UNION ALL
			SELECT CAST(i.payable_raw_units AS TEXT) FROM usdt_intents i JOIN payment_orders o ON o.id = i.order_id
			WHERE i.chain_identity = ? AND i.asset_contract = ? AND i.receive_address_canonical = ?
			  AND i.payable_raw_units BETWEEN ? AND ? AND i.id <> ?
			  AND o.status IN (?, ?, ?)`
		args = append(args, key.ChainIdentity, key.AssetContract, key.ReceiveAddressCanonical, firstRaw, lastRaw)
	}
	args = append(args, intentID, OrderStatusCancelled, OrderStatusExpired, OrderStatusPending)
	rows, err := client.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list occupied usdt slots: %w", err)
	}
	defer func() { _ = rows.Close() }()
	occupied := map[string]bool{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("scan occupied usdt slot: %w", err)
		}
		occupied[trimIntegerPadding(raw)] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate occupied usdt slots: %w", err)
	}
	return occupied, nil
}

// reserveNativeUsdtSlot tries the base and then advances by one cent per
// conflicting amount, inserting with ON CONFLICT DO NOTHING on the global
// unique index. A concurrent insert on the same amount is observed as zero
// rows affected and the allocator moves to the next step; exhaustion returns
// NATIVE_USDT_SLOTS_EXHAUSTED without ever raising the tail budget.
func reserveNativeUsdtSlot(ctx context.Context, client *dbent.Client, input nativeUsdtSlotReservation) (*nativeUsdtSlotRecord, error) {
	if client == nil {
		return nil, fmt.Errorf("reserve usdt slot: nil client")
	}
	if input.MaxSteps <= 0 {
		input.MaxSteps = nativeUsdtMaxTailSteps
	}
	now := input.Now.UTC()
	key := nativeUsdtSlotKey{
		ChainIdentity:           strings.TrimSpace(input.ChainIdentity),
		AssetContract:           strings.TrimSpace(input.AssetContract),
		ReceiveAddressCanonical: strings.TrimSpace(input.ReceiveAddressCanonical),
	}
	baseRaw, err := decimal.NewFromString(input.BaseRawUnits)
	if err != nil {
		return nil, fmt.Errorf("parse base raw units: %w", err)
	}
	stepRaw, err := decimal.NewFromString(input.StepRawUnits)
	if err != nil {
		return nil, fmt.Errorf("parse step raw units: %w", err)
	}
	lastRaw := decimal.Min(baseRaw.Add(stepRaw.Mul(decimal.NewFromInt(int64(input.MaxSteps-1)))), input.MaxPayableRawUnits)
	occupied, err := listOccupiedNativeUsdtSlots(ctx, client, key, input.IntentID, baseRaw.String(), lastRaw.String())
	if err != nil {
		return nil, err
	}
	cooldownUntil := now.Add(time.Duration(input.CooldownMinutes) * time.Minute)
	for offset := 0; offset < input.MaxSteps; offset++ {
		candidate := baseRaw.Add(stepRaw.Mul(decimal.NewFromInt(int64(offset))))
		if candidate.GreaterThan(lastRaw) {
			break
		}
		rawKey := candidate.String()
		if occupied[rawKey] {
			continue
		}
		var insert string
		args := []any{input.IntentID, input.OrderID, input.NetworkKey, key.ChainIdentity, key.AssetContract,
			key.ReceiveAddressCanonical, rawKey, input.BaseRawUnits, offset, input.StepRawUnits, cooldownUntil}
		if nativeUsdtPG(client) {
			insert = `INSERT INTO usdt_amount_slots
				(intent_id, order_id, network_key, chain_identity, asset_contract, receive_address_canonical,
				 payable_raw_units, base_raw_units, slot_offset, slot_step, status, cooldown_until, created_at, updated_at)
				VALUES ($1,$2,$3,$4,$5,$6,$7::numeric,$8::numeric,$9,$10::numeric,'active',$11,NOW(),NOW())
				ON CONFLICT (chain_identity, asset_contract, receive_address_canonical, payable_raw_units)
				WHERE status IN ('active', 'cooldown') DO NOTHING`
		} else {
			insert = `INSERT INTO usdt_amount_slots
				(intent_id, order_id, network_key, chain_identity, asset_contract, receive_address_canonical,
				 payable_raw_units, base_raw_units, slot_offset, slot_step, status, cooldown_until, created_at, updated_at)
				VALUES (?,?,?,?,?,?,?,?,?,?,'active',?,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)
				ON CONFLICT (chain_identity, asset_contract, receive_address_canonical, payable_raw_units)
				WHERE status IN ('active', 'cooldown') DO NOTHING`
		}
		result, execErr := client.ExecContext(ctx, insert, args...)
		if execErr != nil {
			return nil, fmt.Errorf("insert usdt slot: %w", execErr)
		}
		affected, rowsErr := result.RowsAffected()
		if rowsErr != nil {
			return nil, fmt.Errorf("usdt slot rows affected: %w", rowsErr)
		}
		if affected == 0 {
			continue
		}
		return &nativeUsdtSlotRecord{
			IntentID: input.IntentID, OrderID: input.OrderID, NetworkKey: input.NetworkKey,
			ChainIdentity: key.ChainIdentity, AssetContract: key.AssetContract,
			ReceiveAddressCanonical: key.ReceiveAddressCanonical, PayableRawUnits: rawKey,
			BaseRawUnits: input.BaseRawUnits, SlotOffset: offset, SlotStep: input.StepRawUnits,
			Status: "active", CooldownUntil: cooldownUntil,
		}, nil
	}
	return nil, infraerrors.TooManyRequests("NATIVE_USDT_SLOTS_EXHAUSTED", "no free payment amount is available right now")
}

// Completion, cancellation and expiry all retain the frozen cooling period.
// The slot remains reserved until a finalized backfill covers both deadlines.
func moveNativeUsdtSlotToCooldown(ctx context.Context, client *dbent.Client, orderID int64, until time.Time) (int64, error) {
	if client == nil {
		return 0, fmt.Errorf("nil client")
	}
	var query string
	args := []any{until.UTC(), orderID}
	if nativeUsdtPG(client) {
		query = `UPDATE usdt_amount_slots SET status = 'cooldown', cooldown_until = GREATEST(cooldown_until, $1), updated_at = NOW()
			WHERE order_id = $2 AND status IN ('active', 'cooldown')`
	} else {
		query = `UPDATE usdt_amount_slots SET status = 'cooldown', cooldown_until = MAX(cooldown_until, ?), updated_at = CURRENT_TIMESTAMP
			WHERE order_id = ? AND status IN ('active', 'cooldown')`
	}
	res, err := client.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, fmt.Errorf("cooldown usdt slot: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

func isNativeUsdtUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	for cur := err; cur != nil; {
		if pqErr, ok := cur.(*pq.Error); ok && pqErr.Code == "23505" {
			return true
		}
		unwrapper, ok := cur.(interface{ Unwrap() error })
		if !ok {
			break
		}
		cur = unwrapper.Unwrap()
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "unique constraint") || strings.Contains(text, "duplicate key") || strings.Contains(text, "23505")
}

// GetNativeUsdtIntent reads the instruction for an order.
func (s *PaymentService) GetNativeUsdtIntent(ctx context.Context, orderID int64) (*NativeUsdtIntentRecord, error) {
	if s == nil || s.entClient == nil {
		return nil, fmt.Errorf("get usdt intent: nil client")
	}
	return getNativeUsdtIntent(ctx, s.entClient, orderID)
}

func getNativeUsdtIntent(ctx context.Context, client *dbent.Client, orderID int64) (*NativeUsdtIntentRecord, error) {
	var query string
	if nativeUsdtPG(client) {
		query = `SELECT id, order_id, user_id, out_trade_no, status, network_key, chain_identity, chain_family,
			chain_id, cluster, asset_symbol, asset_contract, asset_decimals, receive_address, receive_address_canonical,
			currency, base_amount::text, payable_raw_units::text,
			quote_source, quote_trade_type, quote_cny_per_usdt::text, quote_fetched_at, quote_expires_at,
			credit_base_amount::text, credit_multiplier::text, expected_credit::text,
			required_confirmations, grace_minutes, cooldown_minutes, payment_deadline, config_version, snapshot_version, idempotency_key, created_at
			FROM usdt_intents WHERE order_id = $1`
	} else {
		query = `SELECT id, order_id, user_id, out_trade_no, status, network_key, chain_identity, chain_family,
			chain_id, cluster, asset_symbol, asset_contract, asset_decimals, receive_address, receive_address_canonical,
			currency, CAST(base_amount AS TEXT), CAST(payable_raw_units AS TEXT),
			quote_source, quote_trade_type, CAST(quote_cny_per_usdt AS TEXT), quote_fetched_at, quote_expires_at,
			CAST(credit_base_amount AS TEXT), CAST(credit_multiplier AS TEXT), CAST(expected_credit AS TEXT),
			required_confirmations, grace_minutes, cooldown_minutes, payment_deadline, config_version, snapshot_version, idempotency_key, created_at
			FROM usdt_intents WHERE order_id = ?`
	}
	rows, err := client.QueryContext(ctx, query, orderID)
	if err != nil {
		return nil, fmt.Errorf("get usdt intent: %w", err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, sql.ErrNoRows
	}
	rec := &NativeUsdtIntentRecord{}
	if err := rows.Scan(&rec.ID, &rec.OrderID, &rec.UserID, &rec.OutTradeNo, &rec.Status, &rec.NetworkKey, &rec.ChainIdentity,
		&rec.ChainFamily, &rec.ChainID, &rec.Cluster, &rec.AssetSymbol, &rec.AssetContract, &rec.AssetDecimals,
		&rec.ReceiveAddress, &rec.ReceiveAddressCanonical, &rec.Currency, &rec.BaseAmount,
		&rec.PayableRawUnits, &rec.QuoteSource, &rec.QuoteTradeType, &rec.QuoteCNYPerUSDT, &rec.QuoteFetchedAt,
		&rec.QuoteExpiresAt, &rec.CreditBaseAmount, &rec.CreditMultiplier, &rec.ExpectedCredit,
		&rec.RequiredConfirmations, &rec.GraceMinutes, &rec.CooldownMinutes, &rec.PaymentDeadline, &rec.ConfigVersion,
		&rec.SnapshotVersion, &rec.IdempotencyKey, &rec.CreatedAt); err != nil {
		return nil, fmt.Errorf("scan usdt intent: %w", err)
	}
	rec.BaseAmount = normalizeFiatAmountText(rec.BaseAmount)
	rec.QuoteCNYPerUSDT = trimDecimalPadding(rec.QuoteCNYPerUSDT)
	rec.CreditMultiplier = trimDecimalPadding(rec.CreditMultiplier)
	// Earlier instructions could lose trailing integer zeros in payable_amount.
	// The frozen raw units are also the amount the chain matcher expects.
	rec.PayableRawUnits = trimIntegerPadding(rec.PayableRawUnits)
	rec.PayableAmount = slotPayableAmount(rec.PayableRawUnits, rec.AssetDecimals)
	_ = rows.Close()
	return rec, nil
}

func (s *PaymentService) lookupNativeUsdtByIdempotency(ctx context.Context, userID int64, key string) (*NativeUsdtOrderResult, error) {
	if s == nil || s.entClient == nil {
		return nil, nil
	}
	return lookupNativeUsdtByIdempotencyWithClient(ctx, s.entClient, userID, key)
}

// lookupNativeUsdtByIdempotencyWithClient resolves a (user, key) bind to its
// stored order instruction using the given client, so the same lookup can run
// inside the order transaction under the per-user lock.
func lookupNativeUsdtByIdempotencyWithClient(ctx context.Context, client *dbent.Client, userID int64, key string) (*NativeUsdtOrderResult, error) {
	if client == nil {
		return nil, nil
	}
	var query string
	if nativeUsdtPG(client) {
		query = `SELECT out_trade_no FROM usdt_idempotency_binds WHERE user_id = $1 AND idempotency_key = $2`
	} else {
		query = `SELECT out_trade_no FROM usdt_idempotency_binds WHERE user_id = ? AND idempotency_key = ?`
	}
	rows, err := client.QueryContext(ctx, query, userID, strings.TrimSpace(key))
	if err != nil {
		return nil, fmt.Errorf("lookup usdt idempotency: %w", err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, nil
	}
	var outTradeNo string
	if err := rows.Scan(&outTradeNo); err != nil {
		return nil, err
	}
	_ = rows.Close()
	var orderQuery string
	if nativeUsdtPG(client) {
		orderQuery = `SELECT id FROM payment_orders WHERE out_trade_no = $1`
	} else {
		orderQuery = `SELECT id FROM payment_orders WHERE out_trade_no = ?`
	}
	orows, err := client.QueryContext(ctx, orderQuery, outTradeNo)
	if err != nil {
		return nil, err
	}
	defer func() { _ = orows.Close() }()
	if !orows.Next() {
		return nil, nil
	}
	var orderID int64
	if err := orows.Scan(&orderID); err != nil {
		return nil, err
	}
	_ = orows.Close()
	return loadNativeUsdtOrderResultWithClient(ctx, client, orderID)
}

func (s *PaymentService) loadNativeUsdtOrderResult(ctx context.Context, orderID int64) (*NativeUsdtOrderResult, error) {
	return loadNativeUsdtOrderResultWithClient(ctx, s.entClient, orderID)
}

func loadNativeUsdtOrderResultWithClient(ctx context.Context, client *dbent.Client, orderID int64) (*NativeUsdtOrderResult, error) {
	order, err := client.PaymentOrder.Get(ctx, orderID)
	if err != nil {
		return nil, err
	}
	intent, err := getNativeUsdtIntent(ctx, client, orderID)
	if err != nil {
		return nil, err
	}
	network, err := usdt.Resolve(intent.NetworkKey)
	if err != nil {
		return nil, err
	}
	slot, err := getNativeUsdtSlotByOrder(ctx, client, orderID)
	if err != nil {
		return nil, err
	}
	amounts := nativeUsdtAmountsFromRecords(order, intent, slot)
	state := NativeUsdtNetworkSource{Network: network, MinConfirmations: intent.RequiredConfirmations}
	return nativeUsdtOrderResult(order, intent, slot, network, state, amounts, false), nil
}

// nativeUsdtAmountsFromRecords rebuilds the frozen amount view from the stored
// intent + slot rows. No live setting or quote is read here.
func nativeUsdtAmountsFromRecords(order *dbent.PaymentOrder, intent *NativeUsdtIntentRecord, slot *nativeUsdtSlotRecord) *NativeUsdtAmounts {
	amounts := &NativeUsdtAmounts{
		Currency:         intent.Currency,
		BaseAmount:       intent.BaseAmount,
		PayAmount:        decimal.NewFromFloat(order.PayAmount).StringFixed(2),
		CreditBaseAmount: intent.CreditBaseAmount,
		ExpectedCredit:   intent.ExpectedCredit,
		BaseRawUnits:     intent.PayableRawUnits,
		PayableRawUnits:  intent.PayableRawUnits,
		PayableUSDT:      intent.PayableAmount,
		QuoteCNYPerUSDT:  intent.QuoteCNYPerUSDT,
		StepUSDT:         "",
		AssetDecimals:    intent.AssetDecimals,
		QuoteSource:      intent.QuoteSource,
		QuoteTradeType:   intent.QuoteTradeType,
		QuoteFetchedAt:   intent.QuoteFetchedAt.UTC().Format(time.RFC3339Nano),
		QuoteExpiresAt:   intent.QuoteExpiresAt.UTC().Format(time.RFC3339Nano),
	}
	if slot != nil {
		amounts.BaseRawUnits = slot.BaseRawUnits
		amounts.PayableRawUnits = slot.PayableRawUnits
		amounts.TailSteps = slot.SlotOffset
		amounts.StepUSDT = slotPayableAmount(slot.SlotStep, intent.AssetDecimals)
		baseRaw, baseErr := decimal.NewFromString(slot.BaseRawUnits)
		payableRaw, payErr := decimal.NewFromString(slot.PayableRawUnits)
		if baseErr == nil && payErr == nil {
			amounts.TailRawUnits = payableRaw.Sub(baseRaw).String()
		}
	}
	return amounts
}

func getNativeUsdtSlotByOrder(ctx context.Context, client *dbent.Client, orderID int64) (*nativeUsdtSlotRecord, error) {
	if client == nil {
		return nil, fmt.Errorf("nil client")
	}
	var query string
	if nativeUsdtPG(client) {
		query = `SELECT id, intent_id, order_id, network_key, chain_identity, asset_contract, receive_address_canonical,
			payable_raw_units::text, base_raw_units::text, slot_offset, slot_step::text, status, cooldown_until
			FROM usdt_amount_slots WHERE order_id = $1`
	} else {
		query = `SELECT id, intent_id, order_id, network_key, chain_identity, asset_contract, receive_address_canonical,
			CAST(payable_raw_units AS TEXT), CAST(base_raw_units AS TEXT), slot_offset, CAST(slot_step AS TEXT), status, cooldown_until
			FROM usdt_amount_slots WHERE order_id = ?`
	}
	rows, err := client.QueryContext(ctx, query, orderID)
	if err != nil {
		return nil, fmt.Errorf("get usdt slot: %w", err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, sql.ErrNoRows
	}
	rec := &nativeUsdtSlotRecord{}
	if err := rows.Scan(&rec.ID, &rec.IntentID, &rec.OrderID, &rec.NetworkKey, &rec.ChainIdentity, &rec.AssetContract,
		&rec.ReceiveAddressCanonical, &rec.PayableRawUnits, &rec.BaseRawUnits, &rec.SlotOffset, &rec.SlotStep,
		&rec.Status, &rec.CooldownUntil); err != nil {
		return nil, fmt.Errorf("scan usdt slot: %w", err)
	}
	_ = rows.Close()
	return rec, nil
}

// NativeUsdtIntentSnapshot builds the frozen provider_snapshot map for a
// native_usdt order so later config/quote/network changes cannot alter what an
// old order shows or verifies.
func NativeUsdtIntentSnapshot(intent *NativeUsdtIntentRecord, network usdt.Network, amounts *NativeUsdtAmounts, networksVersion int64) map[string]any {
	if intent == nil || amounts == nil {
		return nil
	}
	baseRaw, _ := decimal.NewFromString(amounts.BaseRawUnits)
	payableRaw, _ := decimal.NewFromString(intent.PayableRawUnits)
	tailRaw := payableRaw.Sub(baseRaw)
	return map[string]any{
		"schema_version":            3,
		"provider_key":              "native_usdt",
		"payment_mode":              "native_usdt",
		"currency":                  intent.Currency,
		"asset":                     intent.AssetSymbol,
		"requested_network":         intent.NetworkKey,
		"settled_network":           intent.NetworkKey,
		"chain_identity":            intent.ChainIdentity,
		"chain_family":              intent.ChainFamily,
		"chain_id":                  intent.ChainID,
		"cluster":                   intent.Cluster,
		"asset_contract":            intent.AssetContract,
		"asset_decimals":            intent.AssetDecimals,
		"receive_address":           intent.ReceiveAddress,
		"receive_address_canonical": intent.ReceiveAddressCanonical,
		"base_amount":               intent.BaseAmount,
		"payable_amount":            intent.PayableAmount,
		"payable_raw_units":         intent.PayableRawUnits,
		"base_payable_raw_units":    amounts.BaseRawUnits,
		"tail_raw_units":            tailRaw.String(),
		"tail_steps":                amounts.TailSteps,
		"step_usdt":                 amounts.StepUSDT,
		"quote_source":              intent.QuoteSource,
		"quote_trade_type":          intent.QuoteTradeType,
		"quote_cny_per_usdt":        intent.QuoteCNYPerUSDT,
		"quote_usdt_per_cny":        amounts.USDTPerCNY,
		"fetched_at":                intent.QuoteFetchedAt.UTC().Format(time.RFC3339Nano),
		"expires_at":                intent.QuoteExpiresAt.UTC().Format(time.RFC3339Nano),
		"credit_base_amount":        intent.CreditBaseAmount,
		"credit_multiplier":         intent.CreditMultiplier,
		"expected_credit":           intent.ExpectedCredit,
		"required_confirmations":    intent.RequiredConfirmations,
		"grace_minutes":             intent.GraceMinutes,
		"payment_deadline":          intent.PaymentDeadline.UTC().Format(time.RFC3339Nano),
		"config_version":            intent.ConfigVersion,
		"networks_version":          networksVersion,
		"snapshot_version":          intent.SnapshotVersion,
	}
}

// normalizeFiatAmountText renders a fiat NUMERIC(38,18) column in its fixed
// two-decimal display form (70.00), never rounding: the stored value is always
// a 2-decimal fiat amount. Values with more precision are left untouched so a
// bug cannot be hidden here.
func normalizeFiatAmountText(v string) string {
	v = strings.TrimSpace(v)
	raw, err := decimal.NewFromString(v)
	if err != nil {
		return v
	}
	if raw.Equal(raw.Round(2)) {
		return raw.StringFixed(2)
	}
	return v
}

// trimDecimalPadding removes the trailing zeros a NUMERIC(38,18) column adds
// when read as text; it never rounds or changes value.
func trimDecimalPadding(v string) string {
	v = strings.TrimSpace(v)
	if !strings.Contains(v, ".") {
		return v
	}
	v = strings.TrimRight(v, "0")
	v = strings.TrimRight(v, ".")
	if v == "" || v == "-" {
		return "0"
	}
	return v
}

// trimIntegerPadding removes a trailing decimal part a NUMERIC(78,0) column
// may render as text (e.g. "10000100.00").
func trimIntegerPadding(v string) string {
	v = strings.TrimSpace(v)
	if i := strings.Index(v, "."); i >= 0 {
		return v[:i]
	}
	return v
}
