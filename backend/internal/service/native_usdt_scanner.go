package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/ent/paymentauditlog"
	"github.com/Wei-Shaw/sub2api/ent/paymentorder"
	"github.com/Wei-Shaw/sub2api/internal/payment"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/usdt"
	"github.com/shopspring/decimal"
)

// NativeUsdtScanResult reports one scan pass for a network.
type NativeUsdtScanResult struct {
	NetworkKey     string
	FromBlock      uint64
	ToBlock        uint64
	Head           uint64
	EventsStored   int
	EventsMatched  int
	Credits        int
	Reviews        int
	Incomplete     bool
	IncompleteNote string
	LeaseSkipped   bool
	// Reorged counts claims paused because the chain no longer supports their
	// event (the credited wallet is never reversed: plan L481).
	// ReorgReviewed counts operator-review audit rows recorded for those
	// reorged credits.
	Reorged       int
	ReorgReviewed int
}

// reorgGapCode reports whether a scan gap means the previously stored receipt
// is no longer on the canonical chain, i.e. an earlier final observation was
// reorged: its claim is paused and queued for operator review (the wallet is
// never reversed automatically, plan L481).
func reorgGapCode(code string) bool {
	return code == "evm_non_canonical_block" ||
		code == "tron_tx_not_in_canonical_block"
}

const nativeUsdtScanLeaseSeconds = 120
const nativeUsdtScanWindowPages = 500

func (s *PaymentService) nativeUsdtChainSource(ctx context.Context, profile usdt.ChainProfile, version int64) (*usdt.ChainSource, error) {
	cfg, err := s.configService.GetNativeUsdtConfig(ctx)
	if err != nil {
		return nil, err
	}
	return s.nativeUsdtChainSourceForConfig(cfg, profile, version)
}

func (s *PaymentService) nativeUsdtChainSourceForConfig(cfg *NativeUsdtConfig, profile usdt.ChainProfile, version int64) (*usdt.ChainSource, error) {
	url := cfg.nativeUsdtRPCURL(profile.NetworkKey, version)
	if url == "" {
		return nil, fmt.Errorf("native usdt rpc endpoint not configured for %s", profile.NetworkKey)
	}
	endpoint, err := s.configService.decryptNativeUsdtSettingValue(url)
	if err != nil {
		return nil, fmt.Errorf("decrypt native usdt rpc endpoint for %s: %w", profile.NetworkKey, err)
	}
	client := &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	return usdt.NewChainSource(profile, &usdt.RPCClient{URL: endpoint, HTTP: client})
}

// nativeUsdtNodeError keeps credential-bearing URLs and remote response
// messages out of user responses, admin scan state, and application logs.
func nativeUsdtNodeError(err error) error {
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	if code := usdt.RejectionCode(err); code != "" {
		return infraerrors.ServiceUnavailable("NATIVE_USDT_NODE_UNAVAILABLE", "USDT node verification failed").
			WithMetadata(map[string]string{"reason": code})
	}
	return infraerrors.ServiceUnavailable("NATIVE_USDT_NODE_UNAVAILABLE", "USDT node is temporarily unavailable")
}

func profileForNetworkKey(key string) (usdt.ChainProfile, bool) {
	for _, p := range usdt.AllProfiles() {
		if p.NetworkKey == key {
			return p, true
		}
	}
	return usdt.ChainProfile{}, false
}

func nativeUsdtIsPG(client *dbent.Client) bool {
	if client == nil || client.Driver() == nil {
		return true
	}
	return client.Driver().Dialect() == dialect.Postgres
}

// ---------- cursor + lease ----------

type nativeUsdtCursor struct {
	chainIdentity string
	owner         string
	generation    int64
	LastBlock     uint64
	LastHash      string
	RetryFrom     uint64
	RetryTo       uint64
	Incomplete    string
}

func nativeUsdtAcquireLease(ctx context.Context, client *dbent.Client, networkKey, chainIdentity, configVersion, owner string) (nativeUsdtCursor, bool, error) {
	cur := nativeUsdtCursor{chainIdentity: chainIdentity, owner: owner}
	pg := nativeUsdtIsPG(client)
	if pg {
		if _, err := client.ExecContext(ctx,
			`INSERT INTO usdt_cursors (network_key, chain_identity, cursor_kind, config_version) VALUES ($1,$2,'head',$3::bigint)
			 ON CONFLICT (chain_identity, cursor_kind) DO NOTHING`, networkKey, chainIdentity, configVersion); err != nil {
			return cur, false, err
		}
		rows, err := client.QueryContext(ctx,
			`UPDATE usdt_cursors SET lease_generation=lease_generation+1, lease_owner=$2, lease_until=clock_timestamp() + ($3::int * interval '1 second'), updated_at=NOW()
			 WHERE chain_identity=$1 AND cursor_kind='head' AND (lease_until IS NULL OR lease_until <= NOW())
			 RETURNING lease_generation, last_block_number, COALESCE(last_block_hash,''), retry_from_block, retry_to_block, COALESCE(incomplete_reason,'')`,
			chainIdentity, owner, nativeUsdtScanLeaseSeconds)
		if err != nil {
			return cur, false, err
		}
		defer func() { _ = rows.Close() }()
		if !rows.Next() {
			return cur, false, rows.Err()
		}
		if err := cur.scan(rows); err != nil {
			return cur, false, err
		}
		return cur, true, nil
	}
	if _, err := client.ExecContext(ctx,
		`INSERT INTO usdt_cursors (network_key, chain_identity, cursor_kind, config_version) VALUES (?, ?, 'head', ?)
		 ON CONFLICT (chain_identity, cursor_kind) DO NOTHING`, networkKey, chainIdentity, configVersion); err != nil {
		return cur, false, err
	}
	now := time.Now().UTC()
	if _, err := client.ExecContext(ctx,
		`UPDATE usdt_cursors SET lease_owner=?, lease_until=?, updated_at=CURRENT_TIMESTAMP
		 WHERE chain_identity=? AND cursor_kind='head' AND (lease_until IS NULL OR lease_until <= ?)`,
		owner, now.Add(nativeUsdtScanLeaseSeconds*time.Second), chainIdentity, now); err != nil {
		return cur, false, err
	}
	rows, err := client.QueryContext(ctx,
		`SELECT last_block_number, COALESCE(last_block_hash,''), retry_from_block, retry_to_block, COALESCE(incomplete_reason,''),
		        COALESCE(lease_owner,'')
		 FROM usdt_cursors WHERE chain_identity=? AND cursor_kind='head'`, chainIdentity)
	if err != nil {
		return cur, false, err
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		return cur, false, rows.Err()
	}
	var lb, rf, rt int64
	var lh, note, lease string
	if err := rows.Scan(&lb, &lh, &rf, &rt, &note, &lease); err != nil {
		return cur, false, err
	}
	if lease != owner {
		return cur, false, nil
	}
	if lb > 0 {
		cur.LastBlock = uint64(lb)
	}
	if rf > 0 {
		cur.RetryFrom = uint64(rf)
	}
	if rt > 0 {
		cur.RetryTo = uint64(rt)
	}
	cur.LastHash = lh
	cur.Incomplete = note
	return cur, true, nil
}

func (c *nativeUsdtCursor) scan(rows interface{ Scan(...any) error }) error {
	var lb, rf, rt int64
	var lh, note string
	if err := rows.Scan(&c.generation, &lb, &lh, &rf, &rt, &note); err != nil {
		return err
	}
	if lb > 0 {
		c.LastBlock = uint64(lb)
	}
	if rf > 0 {
		c.RetryFrom = uint64(rf)
	}
	if rt > 0 {
		c.RetryTo = uint64(rt)
	}
	c.LastHash = lh
	c.Incomplete = note
	return nil
}

// One acquisition is one generation, including when the next owner has the
// same runner ID. Stale workers cannot clear a retry or release a newer lease.
func (c nativeUsdtCursor) saveWindow(ctx context.Context, client *dbent.Client, from, to uint64, incomplete string) error {
	pg := nativeUsdtIsPG(client)
	var q string
	var args []any
	if incomplete != "" {
		q = `UPDATE usdt_cursors SET retry_from_block=$1, retry_to_block=$2, incomplete_reason=$3,
			incomplete_at=CURRENT_TIMESTAMP, last_scanned_at=CURRENT_TIMESTAMP, updated_at=CURRENT_TIMESTAMP
			WHERE chain_identity=$4 AND cursor_kind='head' AND lease_owner=$5`
		args = []any{int64(from), int64(to), incomplete, c.chainIdentity, c.owner}
	} else {
		q = `UPDATE usdt_cursors SET last_block_number=$1, last_block_hash='', last_scanned_block_hash='',
			retry_from_block=0, retry_to_block=0, incomplete_reason='', incomplete_at=NULL,
			last_scanned_at=CURRENT_TIMESTAMP, updated_at=CURRENT_TIMESTAMP
			WHERE chain_identity=$2 AND cursor_kind='head' AND lease_owner=$3`
		args = []any{int64(to), c.chainIdentity, c.owner}
	}
	if pg {
		args = append(args, c.generation)
		q += fmt.Sprintf(" AND lease_generation=$%d AND lease_until>clock_timestamp()", len(args))
	} else {
		q += " AND lease_until>CURRENT_TIMESTAMP"
	}
	result, err := client.ExecContext(ctx, q, args...)
	if err != nil {
		return fmt.Errorf("save usdt cursor: %w", err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errors.New("usdt cursor lease lost")
	}
	return nil
}

func (c nativeUsdtCursor) release(ctx context.Context, client *dbent.Client) {
	q := `UPDATE usdt_cursors SET lease_owner='', lease_until=NULL, updated_at=CURRENT_TIMESTAMP
		WHERE chain_identity=$1 AND cursor_kind='head' AND lease_owner=$2`
	args := []any{c.chainIdentity, c.owner}
	if nativeUsdtIsPG(client) {
		q += " AND lease_generation=$3"
		args = append(args, c.generation)
	}
	_, _ = client.ExecContext(ctx, q, args...)
}

// ---------- event upsert ----------

func canonicalNativeUsdtAddress(chainIdentity, address string) (string, error) {
	if strings.HasPrefix(chainIdentity, "evm:") {
		return strings.ToLower(strings.TrimSpace(address)), nil
	}
	if strings.HasPrefix(chainIdentity, "tron:") {
		return usdt.CanonicalTronAddress(address)
	}
	if strings.HasPrefix(chainIdentity, "solana:") {
		return strings.TrimSpace(address), nil
	}
	return strings.TrimSpace(address), nil
}

func nativeUsdtUpsertEvent(ctx context.Context, client *dbent.Client, obs usdt.Observation) (int64, error) {
	if obs.AmountRaw == nil || obs.AmountRaw.Sign() <= 0 {
		return 0, errors.New("usdt event without a positive amount")
	}
	toCanonical, err := canonicalNativeUsdtAddress(obs.ChainIdentity, obs.ToAddress)
	if err != nil {
		return 0, err
	}
	amount := decimal.NewFromBigInt(obs.AmountRaw, 0).String()
	var bt *time.Time
	if !obs.BlockTime.IsZero() {
		t := obs.BlockTime.UTC()
		bt = &t
	}
	pg := nativeUsdtIsPG(client)
	args := []any{obs.ChainIdentity, obs.NetworkKey, obs.TxHash, obs.EventIndex, int64(obs.BlockNumber), obs.BlockHash, bt,
		obs.FromAddress, obs.ToAddress, toCanonical, obs.AssetContract, obs.AssetDecimals,
		amount, string(obs.Finality), int64(obs.Confirmations), string(obs.Source)}
	if pg {
		q := `INSERT INTO usdt_events (chain_identity, network_key, tx_hash, event_index, block_number, block_hash, block_timestamp,
			from_address, to_address, to_address_canonical, asset_contract, asset_decimals, amount_raw_units,
			finality, confirmations, source, first_seen_at, last_seen_at, created_at, updated_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13::numeric,$14,$15,$16,NOW(),NOW(),NOW(),NOW())
			ON CONFLICT (chain_identity, tx_hash, event_index) DO UPDATE SET
				asset_contract = EXCLUDED.asset_contract, finality = EXCLUDED.finality, confirmations = EXCLUDED.confirmations,
				block_hash = EXCLUDED.block_hash, block_number = EXCLUDED.block_number,
				block_timestamp = COALESCE(EXCLUDED.block_timestamp, usdt_events.block_timestamp),
				last_seen_at = NOW(), updated_at = NOW()
			RETURNING id`
		rows, qerr := client.QueryContext(ctx, q, args...)
		if qerr != nil {
			return 0, fmt.Errorf("upsert usdt event: %w", qerr)
		}
		defer func() { _ = rows.Close() }()
		if !rows.Next() {
			if err := rows.Err(); err != nil {
				return 0, err
			}
			return 0, errors.New("upsert usdt event returned no id")
		}
		var id int64
		if err := rows.Scan(&id); err != nil {
			return 0, err
		}
		return id, nil
	}
	q := `INSERT INTO usdt_events (chain_identity, network_key, tx_hash, event_index, block_number, block_hash, block_timestamp,
		from_address, to_address, to_address_canonical, asset_contract, asset_decimals, amount_raw_units,
		finality, confirmations, source, first_seen_at, last_seen_at, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)
		ON CONFLICT (chain_identity, tx_hash, event_index) DO UPDATE SET
			finality = excluded.finality, confirmations = excluded.confirmations,
			block_hash = excluded.block_hash, block_number = excluded.block_number,
			last_seen_at = CURRENT_TIMESTAMP, updated_at = CURRENT_TIMESTAMP`
	if _, err := client.ExecContext(ctx, q, args...); err != nil {
		return 0, fmt.Errorf("upsert usdt event: %w", err)
	}
	rows, qerr := client.QueryContext(ctx,
		`SELECT id FROM usdt_events WHERE chain_identity=? AND tx_hash=? AND event_index=?`, obs.ChainIdentity, obs.TxHash, obs.EventIndex)
	if qerr != nil {
		return 0, qerr
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		return 0, errors.New("usdt event row missing after upsert")
	}
	var id int64
	if err := rows.Scan(&id); err != nil {
		return 0, err
	}
	return id, nil
}

// ---------- claim + credit in one transaction ----------

type nativeUsdtCreditDecision struct {
	Credited      bool
	ReviewNeeded  bool
	Reason        string
	OrderID       int64
	TxHash        string
	Confirmations uint64
	Observation   *usdt.Observation
	// ReviewDetail carries extra fields persisted in the manual-review audit
	// row when the automatic scan path records a ReviewNeeded decision.
	ReviewDetail map[string]any
}

// storeNativeUsdtObservations stores all transfers before a match can make
// any single event payable. Event keys preserve receipt event identity.
func (s *PaymentService) storeNativeUsdtObservations(ctx context.Context, observations []usdt.Observation) (map[usdt.EventKey]int64, error) {
	ids := make(map[usdt.EventKey]int64, len(observations))
	for _, obs := range observations {
		id, err := nativeUsdtUpsertEvent(ctx, s.entClient, obs)
		if err != nil {
			return nil, err
		}
		ids[obs.Key()] = id
	}
	return ids, nil
}

// All receipt observations enter the same matcher before any event can be
// claimed. Expired orders can still be paid by an in-window block. A cancelled
// order requires an explicit operator approval as well as valid chain evidence.
func (s *PaymentService) claimAndCreditNativeUsdtTransaction(ctx context.Context, intent *NativeUsdtIntentRecord, observations []usdt.Observation, eventIDs map[usdt.EventKey]int64, allowRecover bool) (*nativeUsdtCreditDecision, error) {
	decision := &nativeUsdtCreditDecision{OrderID: intent.OrderID}
	if len(observations) == 0 {
		decision.Reason = usdt.ReasonNoTransfer
		return decision, nil
	}
	decision.TxHash = observations[0].TxHash
	tx, err := s.entClient.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin usdt credit tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	txClient := tx.Client()
	// Same tx-hash advisory lock the EPUSDT-era claim path takes: the two
	// channels must never both pass their cross-table lookups for one transfer.
	if err := lockPaymentEvidenceTx(ctx, txClient, decision.TxHash); err != nil {
		return nil, err
	}

	order, err := txClient.PaymentOrder.Get(ctx, intent.OrderID)
	if err != nil {
		return nil, fmt.Errorf("load usdt order: %w", err)
	}
	if payment.GetBasePaymentType(order.PaymentType) != payment.TypeNativeUsdt {
		return decision, nil
	}
	switch order.Status {
	case OrderStatusCompleted, OrderStatusPaid, OrderStatusRecharging:
		decision.Reason = "order_already_paid"
		return decision, nil
	case OrderStatusPending, OrderStatusExpired:
	case OrderStatusCancelled:
		if !allowRecover {
			decision.Reason = "order_not_payable"
			return decision, nil
		}
	default:
		decision.Reason = "order_not_payable"
		return decision, nil
	}

	raw, ok := new(big.Int).SetString(intent.PayableRawUnits, 10)
	if !ok {
		return nil, fmt.Errorf("invalid payable raw units %q", intent.PayableRawUnits)
	}
	// The adapter establishes canonical chain finality. A frozen order may
	// also require more confirmations than the adapter's network minimum.
	observations = append([]usdt.Observation(nil), observations...)
	for i := range observations {
		obs := &observations[i]
		if obs.Finality == usdt.FinalityFinal && obs.Confirmations < uint64(intent.RequiredConfirmations) {
			obs.Finality = usdt.FinalityPending
		}
	}
	res := usdt.MatchOrder(usdt.MatchInput{
		OrderID:           intent.OutTradeNo,
		NetworkKey:        intent.NetworkKey,
		ChainIdentity:     intent.ChainIdentity,
		AssetContract:     intent.AssetContract,
		AssetDecimals:     intent.AssetDecimals,
		PayToAddress:      intent.ReceiveAddressCanonical,
		ExpectedAmountRaw: raw,
		OrderCreatedAt:    intent.CreatedAt,
		PaysUntil:         intent.PaymentDeadline,
		Now:               time.Now().UTC(),
		Payable:           true,
		Observations:      observations,
	})
	if res.Status != usdt.MatchUnique {
		decision.Reason = res.Reason
		decision.ReviewNeeded = res.Status == usdt.MatchConflict
		if len(res.Candidates) > 0 {
			candidate := res.Candidates[0].Observation
			decision.Confirmations = candidate.Confirmations
			decision.ReviewDetail = map[string]any{"eventIndex": candidate.EventIndex}
			if candidate.AmountRaw != nil {
				decision.ReviewDetail["amountRaw"] = candidate.AmountRaw.String()
			}
		}
		if res.Reason == usdt.ReasonAmbiguousEvents {
			decision.ReviewDetail = map[string]any{"match": res.Detail}
		}
		return decision, nil
	}

	obs := *res.Matched
	decision.Confirmations = obs.Confirmations
	decision.Observation = &obs
	// Bidirectional interlock with the EPUSDT era: a tx hash already bound to
	// another order by epusdt_payment_claims / epusdt_payment_trade_claims or
	// a historical manual-review audit must never be auto-credited again.
	if legacyOwner, lerr := nativeUsdtLegacyClaimOwner(ctx, txClient, obs.TxHash, intent.OrderID); lerr != nil {
		return nil, fmt.Errorf("check legacy usdt claim: %w", lerr)
	} else if legacyOwner != 0 {
		decision.Reason = "legacy_claim_conflict"
		decision.ReviewNeeded = true
		return decision, nil
	}
	if legacyOwner, lerr := nativeUsdtLegacyAuditOwner(ctx, txClient, obs.TxHash, intent.OrderID); lerr != nil {
		return nil, fmt.Errorf("check legacy usdt audit claim: %w", lerr)
	} else if legacyOwner != 0 {
		decision.Reason = "legacy_claim_conflict"
		decision.ReviewNeeded = true
		return decision, nil
	}
	if !allowRecover {
		// A previous unresolved instruction for the same amount can make a
		// later transfer ambiguous once that amount has been reused.
		q := "SELECT 1 FROM usdt_intents i JOIN payment_orders o ON o.id=i.order_id"
		if nativeUsdtIsPG(txClient) {
			q += " WHERE i.chain_identity=$1 AND i.asset_contract=$2 AND i.receive_address_canonical=$3 AND i.payable_raw_units=$4::numeric AND (i.created_at,i.id)<($5,$6) AND o.status IN ($7,$8,$9)"
		} else {
			q += " WHERE i.chain_identity=? AND i.asset_contract=? AND i.receive_address_canonical=? AND i.payable_raw_units=? AND (i.created_at,i.id)<(?,?) AND o.status IN (?,?,?)"
		}
		rows, err := txClient.QueryContext(ctx, q+" LIMIT 1", intent.ChainIdentity, intent.AssetContract, intent.ReceiveAddressCanonical,
			intent.PayableRawUnits, intent.CreatedAt, intent.ID, OrderStatusCancelled, OrderStatusExpired, OrderStatusPending)
		if err != nil {
			return nil, fmt.Errorf("check prior usdt instructions: %w", err)
		}
		prior := rows.Next()
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, err
		}
		if prior {
			decision.Reason = usdt.ReasonAmbiguousOrders
			decision.ReviewNeeded = true
			return decision, nil
		}
	}
	eventID, stored := eventIDs[obs.Key()]
	if !stored {
		return nil, fmt.Errorf("matched usdt event was not persisted")
	}

	rawAmount := obs.AmountRaw.String()
	pg := nativeUsdtIsPG(txClient)
	var claimID int64
	claimedNow := false
	if pg {
		rows, qerr := txClient.QueryContext(ctx,
			`INSERT INTO usdt_claims (intent_id, order_id, event_id, network_key, tx_hash, event_index, payable_raw_units, status)
			 VALUES ($1,$2,$3,$4,$5,$6,$7::numeric,'active')
			 ON CONFLICT DO NOTHING
			 RETURNING id`,
			intent.ID, intent.OrderID, eventID, intent.NetworkKey, obs.TxHash, obs.EventIndex, rawAmount)
		if qerr != nil {
			return nil, fmt.Errorf("claim usdt event: %w", qerr)
		}
		if rows.Next() {
			if err := rows.Scan(&claimID); err != nil {
				_ = rows.Close()
				return nil, err
			}
			claimedNow = true
		}
		_ = rows.Close()
	} else {
		execRes, eerr := txClient.ExecContext(ctx,
			`INSERT INTO usdt_claims (intent_id, order_id, event_id, network_key, tx_hash, event_index, payable_raw_units, status)
			 VALUES (?,?,?,?,?,?,?,'active')
			 ON CONFLICT DO NOTHING`,
			intent.ID, intent.OrderID, eventID, intent.NetworkKey, obs.TxHash, obs.EventIndex, rawAmount)
		if eerr != nil {
			return nil, fmt.Errorf("claim usdt event: %w", eerr)
		}
		if n, _ := execRes.RowsAffected(); n > 0 {
			claimedNow = true
		}
	}
	if !claimedNow {
		decision.Reason = usdt.ReasonAlreadyClaimed
		decision.ReviewNeeded = true
		return decision, nil
	}

	now := time.Now().UTC()
	payableStatuses := []string{OrderStatusPending, OrderStatusExpired}
	if allowRecover {
		payableStatuses = append(payableStatuses, OrderStatusCancelled)
	}
	updated, err := txClient.PaymentOrder.Update().
		Where(paymentorder.IDEQ(intent.OrderID), paymentorder.StatusIn(payableStatuses...)).
		SetStatus(OrderStatusPaid).
		SetPaidAt(now).
		SetPaymentTradeNo(obs.TxHash).
		Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("mark usdt order paid: %w", err)
	}
	if updated == 0 {
		decision.Reason = "order_state_changed"
		return decision, nil
	}
	intentQ := "UPDATE usdt_intents SET status='verified', updated_at=CURRENT_TIMESTAMP WHERE id=?"
	if pg {
		intentQ = "UPDATE usdt_intents SET status='verified', updated_at=NOW() WHERE id=$1"
	}
	if _, err := txClient.ExecContext(ctx, intentQ, intent.ID); err != nil {
		return nil, fmt.Errorf("mark usdt intent verified: %w", err)
	}
	until := now.Add(time.Duration(intent.CooldownMinutes) * time.Minute)
	if _, err := moveNativeUsdtSlotToCooldown(ctx, txClient, intent.OrderID, until); err != nil {
		return nil, err
	}
	if err := writePaymentAuditLogErr(ctx, txClient, intent.OrderID, "ORDER_PAID", payment.TypeNativeUsdt, map[string]any{
		"tradeNo":       obs.TxHash,
		"eventIndex":    obs.EventIndex,
		"blockNumber":   obs.BlockNumber,
		"amountRaw":     rawAmount,
		"network":       intent.NetworkKey,
		"chainIdentity": intent.ChainIdentity,
		"claimedBy":     "native_usdt",
		"source":        string(obs.Source),
	}); err != nil {
		return nil, fmt.Errorf("write usdt paid audit: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit usdt credit: %w", err)
	}
	decision.Credited = true
	decision.Reason = usdt.ReasonMatched
	if err := s.executeFulfillment(ctx, intent.OrderID); err != nil {
		return decision, err
	}
	return decision, nil
}

func recordNativeUsdtReviewWithClient(ctx context.Context, client *dbent.Client, orderID int64, reason, txHash string, detail map[string]any) error {
	if detail == nil {
		detail = map[string]any{}
	}
	detail["reason"] = reason
	if txHash != "" {
		detail["blockTransactionID"] = txHash
	}
	detail["source"] = "native_usdt"
	return writePaymentAuditLogErr(ctx, client, orderID, PaymentManualReviewAction, payment.TypeNativeUsdt, detail)
}

func nativeUsdtIntentReviewQuery(pg bool) string {
	if pg {
		return `UPDATE usdt_intents SET status='needs_review', updated_at=NOW() WHERE order_id=$1 AND status IN ('awaiting_payment','awaiting_confirmation')`
	}
	return `UPDATE usdt_intents SET status='needs_review', updated_at=CURRENT_TIMESTAMP WHERE order_id=? AND status IN ('awaiting_payment','awaiting_confirmation')`
}

// recordNativeUsdtScanReview persists a conflict the automatic scan refused to
// auto-credit, in ONE transaction: a deduplicated PAYMENT_MANUAL_NETWORK_REVIEW
// audit row (same reason + tx hash already stored for this order is a no-op)
// and the candidate intents moved to needs_review so the order leaves the
// automatic matching window and shows up in the operator review queue. It
// reuses recordNativeUsdtReviewWithClient for the audit row and the
// needs_review transition used by the cancel path.
func (s *PaymentService) recordNativeUsdtScanReview(ctx context.Context, orderID int64, reason, txHash string, detail map[string]any) (bool, error) {
	if s == nil || s.entClient == nil || orderID == 0 || strings.TrimSpace(reason) == "" {
		return false, nil
	}
	tx, err := s.entClient.Tx(ctx)
	if err != nil {
		return false, fmt.Errorf("begin usdt scan review tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	txCtx := dbent.NewTxContext(ctx, tx)
	client := tx.Client()

	if err := lockPaymentEvidenceTx(txCtx, client, txHash); err != nil {
		return false, err
	}

	existing, qerr := client.PaymentAuditLog.Query().Where(
		paymentauditlog.OrderIDEQ(strconv.FormatInt(orderID, 10)),
		paymentauditlog.ActionEQ(PaymentManualReviewAction),
	).All(txCtx)
	if qerr != nil {
		return false, fmt.Errorf("check existing usdt scan review: %w", qerr)
	}
	recorded := false
	for _, log := range existing {
		var stored map[string]any
		if json.Unmarshal([]byte(log.Detail), &stored) != nil {
			continue
		}
		if r, _ := stored["reason"].(string); r != reason {
			continue
		}
		if h, _ := stored["blockTransactionID"].(string); !nativeUsdtTxHashesEqual(h, txHash) {
			continue
		}
		recorded = false
		goto intent
	}
	if werr := recordNativeUsdtReviewWithClient(txCtx, client, orderID, reason, txHash, detail); werr != nil {
		return false, fmt.Errorf("write usdt scan review audit: %w", werr)
	}
	recorded = true

intent:
	q := nativeUsdtIntentReviewQuery(nativeUsdtIsPG(client))
	if _, err := client.ExecContext(txCtx, q, orderID); err != nil {
		return false, fmt.Errorf("move usdt intent to needs_review: %w", err)
	}
	if cerr := tx.Commit(); cerr != nil {
		return false, fmt.Errorf("commit usdt scan review: %w", cerr)
	}
	return recorded, nil
}

// ScanNativeUsdtOnce scans one bounded window for a single network: acquire
// the single-writer lease, read the chain range, persist events, match/claim
// and advance the cursor only after the whole window is stored.
func (s *PaymentService) ScanNativeUsdtOnce(ctx context.Context, networkKey, leaseOwner string) (*NativeUsdtScanResult, error) {
	res := &NativeUsdtScanResult{NetworkKey: networkKey}
	if s == nil || s.entClient == nil || s.configService == nil {
		return nil, errors.New("native usdt scanner unavailable")
	}
	network, err := usdt.Resolve(networkKey)
	if err != nil {
		return nil, err
	}
	profile, ok := profileForNetworkKey(network.Key)
	if !ok {
		return nil, fmt.Errorf("native usdt: no chain profile for %s", network.Key)
	}
	cfg, err := s.configService.GetNativeUsdtConfig(ctx)
	if err != nil {
		return nil, err
	}
	version := cfg.NetworksVersion
	if cfg.nativeUsdtRPCURL(network.Key, version) == "" {
		outstanding, err := s.nativeUsdtOpenScanNetworks(ctx)
		if err != nil {
			return nil, err
		}
		if frozenVersion, ok := outstanding[network.Key]; ok {
			version = frozenVersion
		}
	}
	source, err := s.nativeUsdtChainSourceForConfig(cfg, profile, version)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(leaseOwner) == "" {
		leaseOwner = fmt.Sprintf("scanner-%d", time.Now().UnixNano())
	}
	cur, got, err := nativeUsdtAcquireLease(ctx, s.entClient, network.Key, profile.Identity(), fmt.Sprintf("%d", version), leaseOwner)
	if err != nil {
		return nil, err
	}
	if !got {
		res.LeaseSkipped = true
		return res, nil
	}
	defer cur.release(context.Background(), s.entClient)

	if err := source.VerifyChain(ctx); err != nil {
		return nil, nativeUsdtNodeError(err)
	}
	head, err := source.Head(ctx)
	if err != nil {
		return nil, nativeUsdtNodeError(err)
	}
	res.Head = head
	var from, to uint64
	if cur.RetryFrom > 0 && cur.RetryTo >= cur.RetryFrom {
		from, to = cur.RetryFrom, cur.RetryTo
	} else {
		from = cur.LastBlock + 1
		if cur.LastBlock == 0 && head > nativeUsdtScanWindowPages {
			from, err = s.initialNativeUsdtBlock(ctx, profile, source, head)
			if err != nil {
				return nil, err
			}
		}
		if from > head {
			res.FromBlock, res.ToBlock = from, head
			return res, s.backfillNativeUsdtSlots(ctx, cfg, profile, cur, res)
		}
		to = from + uint64(nativeUsdtScanWindowPages) - 1
		if to > head {
			to = head
		}
	}
	res.FromBlock, res.ToBlock = from, to

	watch := s.nativeUsdtWatchAddresses(ctx, cfg, network.Key)
	obs, gaps, scanErr := source.ScanWindow(ctx, from, to, watch)
	if scanErr != nil {
		res.Incomplete = true
		res.IncompleteNote = "scan_error"
		if code := usdt.RejectionCode(scanErr); code != "" {
			res.IncompleteNote += ": " + code
		}
		if rerr := cur.saveWindow(ctx, s.entClient, from, to, res.IncompleteNote); rerr != nil {
			return res, rerr
		}
		return res, nativeUsdtNodeError(scanErr)
	}
	if len(gaps) > 0 {
		res.Incomplete = true
		notes := make([]string, 0, len(gaps))
		for _, g := range gaps {
			notes = append(notes, g.Code+":"+g.TxHash)
			// A gap that says the stored receipt is no longer on the canonical
			// chain is proof an earlier final observation was reorged: pause
			// its claim and record operator review now, not on the next retry.
			// The gap only knows the tx hash, so every event of that tx is
			// demoted conservatively.
			if reorgGapCode(g.Code) {
				reorg, rerr := s.nativeUsdtTxReorged(ctx, profile.Identity(), network.Key, g.TxHash)
				if rerr != nil {
					return res, rerr
				}
				if reorg != nil && reorg.ClaimPaused {
					res.Reorged++
				}
				if reorg != nil && reorg.ReviewRecorded {
					res.ReorgReviewed++
				}
			}
		}
		res.IncompleteNote = strings.Join(notes, ",")

	}

	if err := s.processNativeUsdtObservations(ctx, obs, res); err != nil {
		return res, err
	}
	if err := cur.saveWindow(ctx, s.entClient, from, to, res.IncompleteNote); err != nil {
		return res, err
	}
	if res.Incomplete {
		return res, nil
	}
	return res, s.backfillNativeUsdtSlots(ctx, cfg, profile, cur, res)
}

func (s *PaymentService) processNativeUsdtObservations(ctx context.Context, obs []usdt.Observation, res *NativeUsdtScanResult) error {
	transactionObservations := make(map[string][]usdt.Observation)
	for _, o := range obs {
		transactionObservations[o.TxHash] = append(transactionObservations[o.TxHash], o)
	}
	eventIDs, err := s.storeNativeUsdtObservations(ctx, obs)
	if err != nil {
		return err
	}
	res.EventsStored += len(eventIDs)
	for _, o := range obs {
		// A receipt the chain no longer honours must never match again: its
		// claim is paused (only once), operator review is recorded, and the
		// credited wallet is left untouched. Keyed off the persisted claim, so
		// a repeated sighting is a no-op.
		if o.Finality == usdt.FinalityReorged {
			reorg, rerr := s.nativeUsdtEventReorged(ctx, o)
			if rerr != nil {
				return rerr
			}
			if reorg != nil && reorg.ClaimPaused {
				res.Reorged++
			}
			if reorg != nil && reorg.ReviewRecorded {
				res.ReorgReviewed++
			}
			continue
		}
		decision, derr := s.matchNativeUsdtObservation(ctx, o, transactionObservations[o.TxHash], eventIDs)
		if derr != nil {
			return derr
		}
		if decision == nil {
			continue
		}
		if decision.Reason == usdt.ReasonAwaitingFinality {
			res.Incomplete = true
			if res.IncompleteNote == "" {
				res.IncompleteNote = usdt.ReasonAwaitingFinality
			}
		}
		if decision.Credited {
			res.EventsMatched++
			res.Credits++
		}
		if decision.ReviewNeeded {
			res.Reviews++
			// Persist the conflict: ONE deduplicated manual-review audit row
			// plus the intent moved to needs_review, so a pure scan (no user
			// verify-tx) leaves the order readable in the admin review queue
			// and the evidence view.
			reviewDetail := map[string]any{
				"eventIndex":  o.EventIndex,
				"network":     o.NetworkKey,
				"blockNumber": o.BlockNumber,
			}
			if o.AmountRaw != nil {
				reviewDetail["amountRaw"] = o.AmountRaw.String()
			}
			for k, v := range decision.ReviewDetail {
				reviewDetail[k] = v
			}
			if _, rerr := s.recordNativeUsdtScanReview(ctx, decision.OrderID, decision.Reason, o.TxHash, reviewDetail); rerr != nil {
				return rerr
			}
		}
	}
	return nil
}

// nativeUsdtOpenScanNetworks retains unfulfilled orders and slots due for a
// final backfill. A settled slot still cooling down needs no RPC on its own.
// The newest such order supplies a frozen endpoint when the current endpoint
// was cleared. Chain identity is checked before either endpoint is used.
func (s *PaymentService) nativeUsdtOpenScanNetworks(ctx context.Context) (map[string]int64, error) {
	version := "config_version"
	if nativeUsdtIsPG(s.entClient) {
		version = `CASE WHEN snapshot_version = 1 THEN COALESCE((provider_snapshot->>'networks_version')::bigint, config_version) ELSE config_version END`
	}
	rows, err := s.entClient.QueryContext(ctx, `SELECT network_key, MAX(`+version+`) FROM usdt_intents
		JOIN payment_orders ON payment_orders.id = usdt_intents.order_id
		WHERE usdt_intents.status IN ('awaiting_payment','awaiting_confirmation')
        OR EXISTS (
            SELECT 1 FROM usdt_amount_slots s WHERE s.intent_id=usdt_intents.id
            AND (s.status='active' OR (s.status='cooldown' AND s.cooldown_until<=CURRENT_TIMESTAMP
                AND usdt_intents.payment_deadline<CURRENT_TIMESTAMP))
        )
        GROUP BY network_key`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	networks := map[string]int64{}
	for rows.Next() {
		var key string
		var version int64
		if err := rows.Scan(&key, &version); err != nil {
			return nil, err
		}
		networks[key] = version
	}
	return networks, rows.Err()
}

// nativeUsdtWatchAddresses returns the canonical receive addresses to watch:
// every enabled configured address plus the address of any open intent for
// the network (so disabling a network never hides an already-issued order).
func (s *PaymentService) nativeUsdtWatchAddresses(ctx context.Context, cfg *NativeUsdtConfig, networkKey string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(a string) {
		a = strings.TrimSpace(a)
		if a == "" || seen[a] {
			return
		}
		seen[a] = true
		out = append(out, a)
	}
	for _, st := range s.configService.NativeUsdtNetworkStates(cfg) {
		if st.Network.Key != networkKey {
			continue
		}
		if st.AddressOK {
			if c, err := st.Network.CanonicalAddress(st.ReceiveAddress); err == nil {
				add(c)
			}
		}
	}
	q := `SELECT DISTINCT receive_address_canonical FROM usdt_intents WHERE network_key = ? AND status IN ('awaiting_payment','awaiting_confirmation','needs_review')`
	if nativeUsdtIsPG(s.entClient) {
		q = `SELECT DISTINCT receive_address_canonical FROM usdt_intents WHERE network_key = $1 AND status IN ('awaiting_payment','awaiting_confirmation','needs_review')`
	}
	if rows, err := s.entClient.QueryContext(ctx, q, networkKey); err == nil {
		for rows.Next() {
			var a string
			if rows.Scan(&a) == nil {
				add(a)
			}
		}
		_ = rows.Close()
	}
	return out
}

// matchNativeUsdtObservation looks up the single open intent this observation
// could belong to and, when the shared matcher says unique, claims + credits.
func (s *PaymentService) matchNativeUsdtObservation(ctx context.Context, obs usdt.Observation, observations []usdt.Observation, eventIDs map[usdt.EventKey]int64) (*nativeUsdtCreditDecision, error) {
	if obs.AmountRaw == nil {
		return nil, nil
	}
	toCanonical, err := canonicalNativeUsdtAddress(obs.ChainIdentity, obs.ToAddress)
	if err != nil {
		return nil, nil
	}
	network, err := usdt.Resolve(obs.NetworkKey)
	if err != nil || network.Identity() != obs.ChainIdentity || network.ValidateAsset("USDT", obs.AssetContract, obs.AssetDecimals) != nil {
		return nil, nil
	}
	raw := obs.AmountRaw.String()
	args := []any{obs.ChainIdentity, network.AssetContract, toCanonical, raw, obs.BlockTime.Truncate(time.Second).Add(time.Second), OrderStatusPending, OrderStatusExpired}
	// Look up the newest instruction that existed at the block time. The
	// claim path checks its payment window and earlier unresolved orders.
	q := "SELECT i.order_id FROM usdt_intents i JOIN payment_orders o ON o.id=i.order_id"
	if nativeUsdtIsPG(s.entClient) {
		q += " WHERE i.chain_identity=$1 AND i.asset_contract=$2 AND i.receive_address_canonical=$3 AND i.payable_raw_units=$4::numeric AND i.created_at < $5 AND o.status IN ($6,$7)"
	} else {
		q += " WHERE i.chain_identity=? AND i.asset_contract=? AND i.receive_address_canonical=? AND i.payable_raw_units=? AND i.created_at < ? AND o.status IN (?,?)"
	}
	q += " ORDER BY i.created_at DESC, i.id DESC LIMIT 1"
	rows, err := s.entClient.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("find usdt intent for event: %w", err)
	}
	var orderID int64
	if !rows.Next() {
		err := rows.Err()
		_ = rows.Close()
		return nil, err
	}
	err = rows.Scan(&orderID)
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	intent, err := getNativeUsdtIntent(ctx, s.entClient, orderID)
	if err != nil {
		return nil, err
	}
	return s.claimAndCreditNativeUsdtTransaction(ctx, intent, observations, eventIDs, false)
}
