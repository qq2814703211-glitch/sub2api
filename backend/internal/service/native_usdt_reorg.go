package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/ent/paymentauditlog"
	"github.com/Wei-Shaw/sub2api/internal/payment"
	"github.com/Wei-Shaw/sub2api/internal/usdt"
)

// NativeUsdtReorgResult reports the outcome of demoting one observation that
// the chain no longer supports. It is deliberately explicit per step so an
// operator can see whether the claim was paused, whether a manual-review row
// was recorded and whether the credited wallet was left untouched.
type NativeUsdtReorgResult struct {
	OrderID        int64  `json:"order_id"`
	TxHash         string `json:"tx_hash"`
	EventID        int64  `json:"event_id"`
	Finality       string `json:"finality"`
	OrderStatus    string `json:"order_status,omitempty"`
	ClaimPaused    bool   `json:"claim_paused"`
	ReviewNeeded   bool   `json:"review_needed"`
	ReviewRecorded bool   `json:"review_recorded"`
	Reason         string `json:"reason"`
}

const (
	// nativeUsdtReorgAfterCreditReason marks a reorg seen after the transfer
	// had already been final and the order credited. Plan L481: pause the
	// event from being credited again and record operator review - the user
	// wallet is NEVER reversed automatically.
	nativeUsdtReorgAfterCreditReason = "event_reorged_after_final_credit"
	// nativeUsdtReorgBeforeCreditReason marks a reorg seen while the claim
	// existed but the order was not in a credited state.
	nativeUsdtReorgBeforeCreditReason = "event_reorged_before_credit"
)

// nativeUsdtEventReorged demotes ONE precise chain event (chain identity, tx
// hash, event index - index 0 is a real position, not "unknown"). It is the
// same single place the scan path uses for an observation the chain reported
// as FinalityReorged.
func (s *PaymentService) nativeUsdtEventReorged(ctx context.Context, obs usdt.Observation) (*NativeUsdtReorgResult, error) {
	return s.nativeUsdtReorg(ctx, obs, true)
}

// nativeUsdtTxReorged demotes every stored event of one transaction. It is the
// conservative form used when a scan gap only knows the tx hash (a receipt is
// no longer on the canonical chain): every event of that tx is paused.
func (s *PaymentService) nativeUsdtTxReorged(ctx context.Context, chainIdentity, networkKey, txHash string) (*NativeUsdtReorgResult, error) {
	return s.nativeUsdtReorg(ctx, usdt.Observation{
		ChainIdentity: chainIdentity,
		NetworkKey:    networkKey,
		TxHash:        normalizeNativeUsdtTxHash(networkKey, txHash),
	}, false)
}

// nativeUsdtReorg is the single place where a chain observation is demoted.
// It is idempotent: an event already 'reorged' with no active claim is a
// no-op, and every follow-up step keys off the persisted claim status.
//
// Contract (plan L481, L543): a reorg detected AFTER a transfer became final
// and credited must only
//   - demote the event row to finality='reorged',
//   - pause its claim (status='reorg_paused') so the event can never credit
//     again,
//   - move the intent to needs_review and write ONE operator-review audit row
//     carrying the tx hash, event index and claim id,
//
// and must NOT reverse the user's wallet: balance, total_recharged, the used
// redeem code, the completed order, its payment_trade_no and the original
// RECHARGE_SUCCESS audit all stay exactly as they were.
func (s *PaymentService) nativeUsdtReorg(ctx context.Context, obs usdt.Observation, precise bool) (*NativeUsdtReorgResult, error) {
	if s == nil || s.entClient == nil {
		return nil, errors.New("native usdt reorg handler unavailable")
	}
	txHash := normalizeNativeUsdtTxHash(obs.NetworkKey, obs.TxHash)
	res := &NativeUsdtReorgResult{TxHash: txHash, Finality: string(usdt.FinalityReorged), Reason: "event_reorged"}
	if txHash == "" || strings.TrimSpace(obs.ChainIdentity) == "" {
		return nil, errors.New("native usdt reorg needs a chain identity and a tx hash")
	}

	tx, err := s.entClient.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin reorg tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	txClient := tx.Client()
	if err := lockPaymentEvidenceTx(ctx, txClient, txHash); err != nil {
		return nil, err
	}

	// Demote the stored event(s) and read back the id. A precise observation
	// targets exactly (chain, tx, event_index); a gap-driven call only knows
	// the tx hash and conservatively demotes every event of that tx.
	pg := nativeUsdtIsPG(txClient)
	where := `WHERE chain_identity=$1 AND tx_hash=$2`
	args := []any{obs.ChainIdentity, txHash}
	if precise {
		where += ` AND event_index=$3`
		args = append(args, obs.EventIndex)
	}
	var eventIDs []int64
	if pg {
		rows, qerr := txClient.QueryContext(ctx,
			`UPDATE usdt_events SET finality='reorged', confirmations=0, updated_at=NOW() `+where+` RETURNING id`, args...)
		if qerr != nil {
			return nil, fmt.Errorf("demote usdt event: %w", qerr)
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return nil, err
			}
			eventIDs = append(eventIDs, id)
		}
		_ = rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	} else {
		if _, qerr := txClient.ExecContext(ctx,
			`UPDATE usdt_events SET finality='reorged', confirmations=0, updated_at=CURRENT_TIMESTAMP `+where, args...); qerr != nil {
			return nil, fmt.Errorf("demote usdt event: %w", qerr)
		}
		selQ := `SELECT id FROM usdt_events ` + where + ` ORDER BY id`
		rows, qerr := txClient.QueryContext(ctx, selQ, args...)
		if qerr != nil {
			return nil, qerr
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return nil, err
			}
			eventIDs = append(eventIDs, id)
		}
		_ = rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	if len(eventIDs) == 0 {
		// Nothing was ever stored for this observation: there is no claim and
		// no credit to review, so the demotion is complete.
		res.Reason = "event_not_stored"
		return res, nil
	}
	res.EventID = eventIDs[0]

	// Pause every active claim of these events and collect what they point
	// at. Claims already paused/superseded are left alone.
	var claimID, orderID, intentID int64
	for _, eventID := range eventIDs {
		var cid, oid, iid int64
		if pg {
			rows, qerr := txClient.QueryContext(ctx,
				`UPDATE usdt_claims SET status='reorg_paused', updated_at=NOW()
				 WHERE event_id=$1 AND status='active'
				 RETURNING id, order_id, intent_id`, eventID)
			if qerr != nil {
				return nil, fmt.Errorf("pause usdt claim: %w", qerr)
			}
			if rows.Next() {
				if err := rows.Scan(&cid, &oid, &iid); err != nil {
					_ = rows.Close()
					return nil, err
				}
			}
			_ = rows.Close()
			if err := rows.Err(); err != nil {
				return nil, err
			}
		} else {
			rows, qerr := txClient.QueryContext(ctx,
				`SELECT id, order_id, intent_id FROM usdt_claims WHERE event_id=? AND status='active'`, eventID)
			if qerr != nil {
				return nil, fmt.Errorf("pause usdt claim: %w", qerr)
			}
			if rows.Next() {
				if err := rows.Scan(&cid, &oid, &iid); err != nil {
					_ = rows.Close()
					return nil, err
				}
			}
			_ = rows.Close()
			if err := rows.Err(); err != nil {
				return nil, err
			}
			if cid != 0 {
				if _, qerr := txClient.ExecContext(ctx,
					`UPDATE usdt_claims SET status='reorg_paused', updated_at=CURRENT_TIMESTAMP WHERE id=?`, cid); qerr != nil {
					return nil, fmt.Errorf("pause usdt claim: %w", qerr)
				}
			}
		}
		if cid != 0 && claimID == 0 {
			claimID, orderID, intentID = cid, oid, iid
		}
	}
	if claimID == 0 {
		// No active claim: the event was observed but never funded an order
		// (or its claim was already paused on an earlier sighting). The event
		// demotion itself is already applied in this transaction and MUST be
		// committed before reporting Finality=reorged; rolling back here would
		// silently leave usdt_events.finality='final' while the receipt claims
		// the demotion succeeded (review R1).
		res.Reason = "no_active_claim"
		return res, commitReorg(ctx, tx, res)
	}
	res.ClaimPaused = true
	res.OrderID = orderID
	res.ReviewNeeded = true

	orderStatus := ""
	if order, oerr := txClient.PaymentOrder.Get(ctx, orderID); oerr == nil {
		orderStatus = order.Status
		res.OrderStatus = orderStatus
	} else if !dbent.IsNotFound(oerr) {
		return nil, fmt.Errorf("load reorged order: %w", oerr)
	}

	// STOP HERE: never touch users.balance, total_recharged, redeem_codes or
	// the paid/completed order. A final credit is not clawed back by code.

	// Move the intent to needs_review so the order shows up for operators.
	if _, qerr := txClient.ExecContext(ctx, reorgIntentUpdateQuery(txClient), fmt.Sprintf("%d", intentID)); qerr != nil {
		return nil, fmt.Errorf("pause reorged intent: %w", qerr)
	}

	// Write exactly ONE manual-review audit row per reorged claim. The row
	// carries the tx hash + event index so the admin evidence view and the
	// legacy-audit interlock can both see which transfer was demoted.
	switch orderStatus {
	case OrderStatusCompleted, OrderStatusPaid, OrderStatusRecharging:
		res.Reason = nativeUsdtReorgAfterCreditReason
	default:
		res.Reason = nativeUsdtReorgBeforeCreditReason
	}
	recorded, rerr := recordNativeUsdtReorgReview(ctx, txClient, orderID, res, claimID)
	if rerr != nil {
		return nil, rerr
	}
	res.ReviewRecorded = recorded
	return res, commitReorg(ctx, tx, res)
}

// recordNativeUsdtReorgReview stores the operator-review audit row for a
// reorged claim, deduplicated by (order, reason, tx hash, event index) so a
// repeated sighting of the same non-canonical block never stacks rows.
func recordNativeUsdtReorgReview(ctx context.Context, client *dbent.Client, orderID int64, res *NativeUsdtReorgResult, claimID int64) (bool, error) {
	existing, err := client.PaymentAuditLog.Query().Where(
		paymentauditlog.OrderIDEQ(strconv.FormatInt(orderID, 10)),
		paymentauditlog.ActionEQ(PaymentManualReviewAction),
	).All(ctx)
	if err != nil {
		return false, fmt.Errorf("check existing reorg review: %w", err)
	}
	for _, log := range existing {
		var detail map[string]any
		if json.Unmarshal([]byte(log.Detail), &detail) != nil {
			continue
		}
		reason, _ := detail["reason"].(string)
		if reason != nativeUsdtReorgAfterCreditReason && reason != nativeUsdtReorgBeforeCreditReason {
			continue
		}
		block, _ := detail["blockTransactionID"].(string)
		if !nativeUsdtTxHashesEqual(block, res.TxHash) {
			continue
		}
		if _, ok := detail["eventIndex"]; ok && res.EventID != 0 {
			// A different event of the same tx needs its own row; compare
			// the stored event id as well when both sides carry one.
			if storedID, ok3 := detail["eventID"].(float64); ok3 && int64(storedID) != 0 && int64(storedID) != res.EventID {
				continue
			}
		}
		return false, nil
	}
	detail := map[string]any{
		"reason":             res.Reason,
		"blockTransactionID": res.TxHash,
		"eventID":            res.EventID,
		"claimID":            claimID,
		"orderStatus":        res.OrderStatus,
		"source":             "native_usdt",
		"walletReversed":     false,
	}
	if err := writePaymentAuditLogErr(ctx, client, orderID, PaymentManualReviewAction, payment.TypeNativeUsdt, detail); err != nil {
		return false, fmt.Errorf("write reorg review audit: %w", err)
	}
	return true, nil
}

func commitReorg(ctx context.Context, tx *dbent.Tx, res *NativeUsdtReorgResult) error {
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit reorg tx: %w", err)
	}
	return nil
}

func reorgIntentUpdateQuery(client *dbent.Client) string {
	if nativeUsdtIsPG(client) {
		return `UPDATE usdt_intents SET status='needs_review', updated_at=NOW() WHERE id=$1::bigint`
	}
	return `UPDATE usdt_intents SET status='needs_review', updated_at=CURRENT_TIMESTAMP WHERE id=?`
}
