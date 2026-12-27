package service

import (
	"context"
	"errors"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/usdt"
	"github.com/lib/pq"
)

// Initial live scans must reach current blocks on established chains. On a new
// cursor, include the earliest outstanding instruction and a full overlap page.
func (s *PaymentService) initialNativeUsdtBlock(ctx context.Context, profile usdt.ChainProfile, source *usdt.ChainSource, head uint64) (uint64, error) {
	start := head - nativeUsdtScanWindowPages + 1
	rows, err := s.entClient.QueryContext(ctx, `SELECT i.created_at FROM usdt_intents i
		JOIN usdt_amount_slots s ON s.intent_id=i.id
		WHERE i.chain_identity=$1 AND s.status IN ('active','cooldown') ORDER BY i.created_at LIMIT 1`, profile.Identity())
	if err != nil {
		return 0, err
	}
	var created time.Time
	if rows.Next() {
		err = rows.Scan(&created)
	} else {
		err = rows.Err()
	}
	_ = rows.Close()
	if err != nil {
		return 0, err
	}
	if created.IsZero() {
		return start, nil
	}
	first, err := source.StartBlock(ctx, head, created)
	if err != nil {
		return 0, nativeUsdtNodeError(err)
	}
	return min(start, first), nil
}

// Slots can share a page only when both their frozen RPC version and the
// entire previous checkpoint are identical. The initial page spans the oldest
// opening in the batch. A newly created slot never inherits prior coverage.
type nativeUsdtBackfill struct {
	ids           []int64
	watch         []string
	version       int64
	confirmations uint64
	created       time.Time
	start         uint64
	through       uint64
	hash          string
}

func (s *PaymentService) dueNativeUsdtSlots(ctx context.Context, chain string) (nativeUsdtBackfill, error) {
	var batch nativeUsdtBackfill
	rows, err := s.entClient.QueryContext(ctx, `SELECT s.id,i.receive_address_canonical,i.created_at,i.required_confirmations,
		CASE WHEN i.snapshot_version=1 THEN COALESCE((o.provider_snapshot->>'networks_version')::bigint,i.config_version)
		     ELSE i.config_version END,
		COALESCE(s.scan_from_block,0),COALESCE(s.scan_through_block,0),COALESCE(s.scan_block_hash,'')
		FROM usdt_amount_slots s JOIN usdt_intents i ON i.id=s.intent_id
		JOIN payment_orders o ON o.id=i.order_id AND s.order_id=o.id
		WHERE s.chain_identity=$1 AND s.status='cooldown' AND i.chain_identity=s.chain_identity
		AND s.cooldown_until<=NOW() AND i.payment_deadline<NOW()
		AND (o.status IN ('CANCELLED','EXPIRED') OR (o.status='COMPLETED' AND i.status='verified'
		  AND EXISTS (SELECT 1 FROM usdt_claims c JOIN usdt_events e ON e.id=c.event_id
		   WHERE c.intent_id=i.id AND c.order_id=o.id AND c.status='active' AND e.finality='final'
		     AND e.confirmations>=i.required_confirmations)))
		ORDER BY s.updated_at,s.id LIMIT 128`, chain)
	if err != nil {
		return batch, err
	}
	defer func() { _ = rows.Close() }()
	seen := map[string]bool{}
	for rows.Next() {
		var id, version int64
		var addr, hash string
		var created time.Time
		var confirmations, start, through uint64
		if err := rows.Scan(&id, &addr, &created, &confirmations, &version, &start, &through, &hash); err != nil {
			return batch, err
		}
		if len(batch.ids) == 0 {
			batch.version, batch.start, batch.through, batch.hash = version, start, through, hash
			batch.created = created
		}
		if version != batch.version || start != batch.start || through != batch.through || hash != batch.hash {
			continue
		}
		batch.ids = append(batch.ids, id)
		if created.Before(batch.created) {
			batch.created = created
		}
		if confirmations > batch.confirmations {
			batch.confirmations = confirmations
		}
		if !seen[addr] {
			batch.watch = append(batch.watch, addr)
			seen[addr] = true
		}
	}
	return batch, rows.Err()
}

func (s *PaymentService) backfillNativeUsdtSlots(ctx context.Context, cfg *NativeUsdtConfig, profile usdt.ChainProfile, cursor nativeUsdtCursor, res *NativeUsdtScanResult) error {
	if !nativeUsdtIsPG(s.entClient) {
		return nil
	}
	batch, err := s.dueNativeUsdtSlots(ctx, profile.Identity())
	if err != nil || len(batch.ids) == 0 {
		return err
	}
	// Rotate the attempted batch before doing I/O. A stalled archive must not
	// prevent other frozen endpoints on this chain from taking their turns.
	touched, err := s.entClient.ExecContext(ctx, `UPDATE usdt_amount_slots SET updated_at=clock_timestamp()
		WHERE id=ANY($1::bigint[]) AND status='cooldown' AND EXISTS (
		 SELECT 1 FROM usdt_cursors WHERE chain_identity=$2 AND cursor_kind='head'
		 AND lease_owner=$3 AND lease_generation=$4 AND lease_until>clock_timestamp() FOR UPDATE)`,
		pq.Array(batch.ids), cursor.chainIdentity, cursor.owner, cursor.generation)
	if err != nil {
		return err
	}
	if n, err := touched.RowsAffected(); err != nil || n == 0 {
		return errors.New("usdt backfill lease lost")
	}
	incomplete := func(cause error) error {
		res.Incomplete = true
		res.IncompleteNote = "finalized_backfill_incomplete"
		return nativeUsdtNodeError(cause)
	}
	source, err := s.nativeUsdtChainSourceForConfig(cfg, profile, batch.version)
	if err != nil {
		return incomplete(err)
	}
	head, err := source.FinalizedHead(ctx, batch.confirmations)
	if err != nil {
		return incomplete(err)
	}
	if head.Number <= batch.through || head.Time.Before(batch.created) {
		return nil
	}
	from := batch.through + 1
	if batch.through == 0 {
		from, err = source.StartBlock(ctx, head.Number, batch.created)
		if err != nil {
			return incomplete(err)
		}
		batch.start = from
	}
	obs, end, err := source.FinalizedPage(ctx, head, from, batch.hash, batch.watch)
	if err != nil {
		return incomplete(err)
	}
	// Check the previously settled events against this page *before* any
	// upsert. An empty page must not silently certify a missing payment.
	if err := s.checkNativeUsdtSettlements(ctx, batch, from, end.Number, obs); err != nil {
		return incomplete(err)
	}
	if err := s.processNativeUsdtObservations(ctx, obs, res); err != nil || res.Incomplete {
		return err
	}
	return s.saveNativeUsdtCoverage(ctx, cursor, batch, end)
}

func (s *PaymentService) checkNativeUsdtSettlements(ctx context.Context, batch nativeUsdtBackfill, from, to uint64, obs []usdt.Observation) error {
	rows, err := s.entClient.QueryContext(ctx, `SELECT e.chain_identity,e.tx_hash,e.event_index,e.block_number,e.block_hash,
		e.amount_raw_units::text,e.to_address_canonical
		FROM usdt_amount_slots s JOIN usdt_claims c ON c.intent_id=s.intent_id AND c.order_id=s.order_id
		JOIN usdt_events e ON e.id=c.event_id WHERE s.id=ANY($1::bigint[]) AND c.status='active'
		AND e.block_number BETWEEN $2 AND $3`, pq.Array(batch.ids), int64(from), int64(to))
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	byKey := make(map[usdt.EventKey]usdt.Observation, len(obs))
	for _, o := range obs {
		byKey[o.Key()] = o
	}
	for rows.Next() {
		var key usdt.EventKey
		var height uint64
		var hash, raw, recipient string
		if err := rows.Scan(&key.ChainIdentity, &key.TxHash, &key.EventIndex, &height, &hash, &raw, &recipient); err != nil {
			return err
		}
		o, ok := byKey[key]
		if !ok || o.BlockNumber != height || o.BlockHash != hash || o.AmountRaw == nil || o.AmountRaw.String() != raw {
			return errors.New("finalized payment event missing or changed")
		}
		addr, err := canonicalNativeUsdtAddress(o.ChainIdentity, o.ToAddress)
		if err != nil || addr != recipient {
			return errors.New("finalized payment recipient changed")
		}
	}
	return rows.Err()
}

// Event persistence and fulfillment are idempotent. Only after they succeed
// do we atomically fence the owner, advance the per-slot coverage and decide
// release. A concurrent recovery may have moved an expired order back to PAID.
func (s *PaymentService) saveNativeUsdtCoverage(ctx context.Context, c nativeUsdtCursor, batch nativeUsdtBackfill, end usdt.BlockPoint) error {
	result, err := s.entClient.ExecContext(ctx, `WITH lease AS (
		SELECT id FROM usdt_cursors WHERE chain_identity=$1 AND cursor_kind='head'
		 AND lease_owner=$2 AND lease_generation=$3 AND lease_until>clock_timestamp() FOR UPDATE
	)
	UPDATE usdt_amount_slots s SET scan_from_block=$4,scan_through_block=$5,scan_block_hash=$6,
		scan_through_time=$7,updated_at=clock_timestamp(),status=CASE
		WHEN $7::timestamptz>GREATEST(i.payment_deadline,s.cooldown_until)
		 AND GREATEST(i.payment_deadline,s.cooldown_until)<clock_timestamp()
		 AND (o.status IN ('CANCELLED','EXPIRED') OR (o.status='COMPLETED' AND i.status='verified' AND EXISTS (
			SELECT 1 FROM usdt_claims c JOIN usdt_events e ON e.id=c.event_id
			WHERE c.intent_id=i.id AND c.order_id=o.id AND c.status='active' AND e.finality='final'
			 AND e.confirmations>=i.required_confirmations AND e.chain_identity=i.chain_identity
			 AND e.block_number BETWEEN $4 AND $5 AND e.amount_raw_units=i.payable_raw_units
			 AND e.to_address_canonical=i.receive_address_canonical)))
		THEN 'released' ELSE s.status END
	FROM usdt_intents i JOIN payment_orders o ON o.id=i.order_id
	WHERE s.id=ANY($8::bigint[]) AND s.intent_id=i.id AND s.order_id=o.id
	 AND s.chain_identity=$1 AND s.status='cooldown' AND EXISTS (SELECT 1 FROM lease)
	 AND COALESCE(s.scan_through_block,0)=$9 AND COALESCE(s.scan_block_hash,'')=$10`,
		c.chainIdentity, c.owner, c.generation, int64(batch.start), int64(end.Number), end.Hash, end.Time, pq.Array(batch.ids), int64(batch.through), batch.hash)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return errors.New("usdt finalized checkpoint or lease changed")
	}
	return nil
}
