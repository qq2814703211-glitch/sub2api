//go:build unit

package usdt

// Negative replays for the TRON finality gate, built from the real captured
// blocks 89130762/89130763:
//
//  1. The solid node reports a block at the same height but with a DIFFERENT
//     blockID (a competing branch). The tx must NOT be promoted to final: the
//     observation stays pending.
//  2. The canonical full node's block does not list the transaction (it was
//     reorged away) even though the solid node has a matching blockID at that
//     height. The tx must be rejected as not-in-canonical-block, never final.
//  3. The solid node's block at that height lists a different transaction set
//     (the tx absent) while the blockIDs agree: the tx stays pending because
//     inclusion is not proven on the solidified branch.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const tronTargetTxID = "3249783ef77e4c9c244d2f23f21da863fd323e6ad8d7372e416494910677128e"

// tronGateServer serves the real 89130762/63 block fixtures, with hooks to
// rewrite the canonical block, the solid block, or the txinfo document.
func tronGateServer(t *testing.T, mutateBlock, mutateSolid, mutateTxInfo func(map[string]any)) *httptest.Server {
	t.Helper()
	blockRaw := loadFixture(t, "tron-block-89130762-full.json")
	block63Raw := loadFixture(t, "tron-block-89130763.json")
	solidRaw := loadFixture(t, "tron-solid-89130762-full.json")
	genesis := loadFixture(t, "tron-genesis.json")
	txinfo := loadFixture(t, "tron-txinfo.json")

	rewrite := func(raw []byte, mutate func(map[string]any)) []byte {
		if mutate == nil {
			return raw
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("decode fixture: %v", err)
		}
		mutate(doc)
		out, _ := json.Marshal(doc)
		return out
	}
	block := rewrite(blockRaw, mutateBlock)
	block63 := rewrite(block63Raw, nil)
	solid := rewrite(solidRaw, mutateSolid)
	info := rewrite(txinfo, mutateTxInfo)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var params map[string]interface{}
		_ = json.Unmarshal(body, &params)
		raw := []byte("null")
		switch r.URL.Path {
		case "/wallet/getblockbynum":
			n, _ := params["num"].(float64)
			switch uint64(n) {
			case 0:
				raw = genesis
			case 89130762:
				raw = block
			case 89130763:
				raw = block63
			}
		case "/wallet/gettransactioninfobyid":
			raw = info
		case "/walletsolidity/getblockbynum":
			raw = solid
		}
		_, _ = w.Write(raw)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func firstTronObservation(t *testing.T, srv *httptest.Server) (Observation, error) {
	t.Helper()
	adapter := NewTronAdapter(&RPCClient{URL: srv.URL})
	obs, err := adapter.VerifyTransaction(context.Background(), tronTargetTxID, SourceManualTx)
	if err != nil {
		return Observation{}, err
	}
	if len(obs) == 0 {
		t.Fatal("VerifyTransaction returned no observations")
	}
	return obs[0], nil
}

// TestGC320S04_TronFinalitySolidBlockIDMismatch: the solid node answers at the
// same height with a different blockID. That is a competing branch, so the tx
// can only be pending — never final.
func TestGC320S04_TronFinalitySolidBlockIDMismatch(t *testing.T) {
	srv := tronGateServer(t, nil, func(doc map[string]any) {
		doc["blockID"] = "000000000550070bffffffffffffffffffffffffffffffffffffffffffffffff"
	}, nil)
	obs, err := firstTronObservation(t, srv)
	if err != nil {
		t.Fatalf("solid blockID mismatch: %v", err)
	}
	if obs.Finality != FinalityPending {
		t.Fatalf("solid block with a different blockID must stay pending, got %q", obs.Finality)
	}
}

// TestGC320S04_TronFinalityTxNotInCanonicalBlock: the canonical block does not
// list the tx (it is an orphan), so the tx must be rejected outright even
// though the solid node agrees on the blockID.
func TestGC320S04_TronFinalityTxNotInCanonicalBlock(t *testing.T) {
	srv := tronGateServer(t, func(doc map[string]any) {
		txs, _ := doc["transactions"].([]any)
		kept := []any{}
		for _, raw := range txs {
			tx, _ := raw.(map[string]any)
			id, _ := tx["txID"].(string)
			if strings.EqualFold(id, tronTargetTxID) {
				continue
			}
			kept = append(kept, raw)
		}
		doc["transactions"] = kept
	}, nil, nil)
	adapter := NewTronAdapter(&RPCClient{URL: srv.URL})
	_, err := adapter.VerifyTransaction(context.Background(), tronTargetTxID, SourceManualTx)
	if !isReject(err, "tron_tx_not_in_canonical_block") {
		t.Fatalf("tx absent from the canonical block must reject with tron_tx_not_in_canonical_block, got %v", err)
	}
}

// TestGC320S04_TronFinalitySolidBlockLacksTx: blockIDs agree but the solid
// block lists other transactions (the tx is absent from the solidified
// branch). Inclusion is not proven there, so the tx stays pending.
func TestGC320S04_TronFinalitySolidBlockLacksTx(t *testing.T) {
	srv := tronGateServer(t, nil, func(doc map[string]any) {
		txs, _ := doc["transactions"].([]any)
		kept := []any{}
		for _, raw := range txs {
			tx, _ := raw.(map[string]any)
			id, _ := tx["txID"].(string)
			if strings.EqualFold(id, tronTargetTxID) {
				continue
			}
			kept = append(kept, raw)
		}
		doc["transactions"] = kept
	}, nil)
	obs, err := firstTronObservation(t, srv)
	if err != nil {
		t.Fatalf("solid block without the tx: %v", err)
	}
	if obs.Finality != FinalityPending {
		t.Fatalf("tx absent from the solid block's transaction list must stay pending, got %q", obs.Finality)
	}
}
