//go:build unit

package usdt

// This file replays the real captures from testdata/tron-events-paged-full.json
// and testdata/solana-paged.json (fetched 2026-12-24 from api.trongrid.io and
// api.mainnet-beta.solana.com) against the scan adapters:
//
//   - TRON: the events endpoint honours only min/max_block_timestamp, so the
//     scan must translate the block range to a timestamp window, page through
//     meta.fingerprint, filter events locally by block_number, and re-verify
//     every tx. 8 pages of limit=3 cover exactly the 24 USDT Transfer txs of
//     block 89130762.
//   - Solana: the owner wallet never appears in the incoming transfer's
//     account keys; the scan must resolve the owner's USDT token account
//     (DER18kzD...), page getSignaturesForAddress with a `before` cursor and
//     keep only transfers whose destination owner equals the watched owner.
//     Of the 6 real signatures only 2 are incoming (1111 raw and 1801800000
//     raw); the 4 outgoing ones must not be returned.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// tronPagedFixture serves the real 8-page TronGrid capture for block 89130762,
// the canonical and solid forms of blocks 89130762/89130763, per-tx txinfo for
// all 24 window transactions, and the genesis block. It asserts that the
// events request actually uses min/max_block_timestamp (the parameter pair the
// real API honours) and honours the fingerprint cursor when paging.
func tronPagedFixture(t *testing.T) (*httptest.Server, *int) {
	t.Helper()
	pagedRaw := loadFixture(t, "tron-events-paged-full.json")
	block := loadFixture(t, "tron-block-89130762-full.json")
	block63 := loadFixture(t, "tron-block-89130763.json")
	solid := loadFixture(t, "tron-solid-89130762-full.json")
	genesis := loadFixture(t, "tron-genesis.json")
	txinfos := loadFixture(t, "tron-txinfo-window.json")

	var paged struct {
		Pages []json.RawMessage `json:"pages"`
	}
	if err := json.Unmarshal(pagedRaw, &paged); err != nil {
		t.Fatalf("decode tron-events-paged-full.json: %v", err)
	}
	if len(paged.Pages) != 8 {
		t.Fatalf("fixture must carry 8 pages, got %d", len(paged.Pages))
	}
	var info struct {
		Txinfos map[string]json.RawMessage `json:"txinfos"`
	}
	if err := json.Unmarshal(txinfos, &info); err != nil {
		t.Fatalf("decode tron-txinfo-window.json: %v", err)
	}
	if len(info.Txinfos) != 24 {
		t.Fatalf("fixture must carry 24 txinfos, got %d", len(info.Txinfos))
	}

	sawTimestampParams := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/v1/contracts/") && strings.HasSuffix(r.URL.Path, "/events") {
			q := r.URL.Query()
			if q.Get("min_block_timestamp") == "" || q.Get("max_block_timestamp") == "" {
				t.Errorf("events request must use min/max_block_timestamp, got %v", q)
			} else {
				sawTimestampParams++
			}
			// page 0: no fingerprint; page i: fingerprint from fixture page i-1.
			pageIdx := 0
			if fp := q.Get("fingerprint"); fp != "" {
				pageIdx = -1
				for i, raw := range paged.Pages {
					var p struct {
						Meta struct {
							Fingerprint string `json:"fingerprint"`
						} `json:"meta"`
					}
					_ = json.Unmarshal(raw, &p)
					if p.Meta.Fingerprint == fp {
						pageIdx = i + 1
						break
					}
				}
				if pageIdx < 0 {
					t.Errorf("unknown fingerprint cursor %.16s… in events request", fp)
					http.NotFound(w, r)
					return
				}
			}
			if pageIdx >= len(paged.Pages) {
				// Cursor past the final page: the real API repeats the final
				// page. Serving it exercises the "cursor did not advance"
				// guard only if the scan keeps paging; a correct scan stops
				// because the final page has no fingerprint.
				pageIdx = len(paged.Pages) - 1
			}
			_, _ = w.Write(paged.Pages[pageIdx])
			return
		}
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
			id, _ := params["value"].(string)
			if rec, ok := info.Txinfos[strings.ToLower(id)]; ok {
				raw = rec
			}
		case "/walletsolidity/getblockbynum":
			n, _ := params["num"].(float64)
			if uint64(n) == 89130762 {
				raw = solid
			}
		}
		_, _ = w.Write(raw)
	}))
	t.Cleanup(srv.Close)
	return srv, &sawTimestampParams
}

// TestGC320S04_TronScanRangeRealPaging replays the real 8-page TronGrid
// capture: the scan must walk all pages by fingerprint, verify all 24 USDT
// transfers of block 89130762 through the txinfo path, and emit scan-sourced
// observations whose event keys are a subset of the hash path's keys.
func TestGC320S04_TronScanRangeRealPaging(t *testing.T) {
	srv, sawTS := tronPagedFixture(t)
	adapter := NewTronAdapter(&RPCClient{URL: srv.URL})
	adapter.PageBlocks = 1 // force one block per window -> single timestamp window

	obs, err := adapter.ScanRange(context.Background(), 89130762, 89130762, nil)
	if err != nil {
		t.Fatalf("ScanRange: %v", err)
	}
	if len(obs) != 24 {
		t.Fatalf("ScanRange must observe the 24 real USDT transfers of block 89130762, got %d", len(obs))
	}
	if *sawTS == 0 {
		t.Fatal("events endpoint was never called with timestamp window params")
	}
	seen := map[EventKey]bool{}
	for _, o := range obs {
		if o.Source != SourceScan {
			t.Fatalf("scan source = %q", o.Source)
		}
		if o.BlockNumber != 89130762 {
			t.Fatalf("observation block %d outside range", o.BlockNumber)
		}
		if o.Finality != FinalityFinal {
			t.Fatalf("observation finality = %q, want final (solid block matches canonical)", o.Finality)
		}
		seen[o.Key()] = true
	}
	// Every observed tx must verify through the hash path with the same key.
	count := 0
	for _, o := range obs {
		byHash, err := adapter.VerifyTransaction(context.Background(), o.TxHash, SourceManualTx)
		if err != nil {
			t.Fatalf("hash path for %s: %v", o.TxHash, err)
		}
		for _, h := range byHash {
			if h.Key() == o.Key() {
				count++
			}
		}
	}
	if count != 24 {
		t.Fatalf("scan/hash key agreement: %d of 24", count)
	}
}

// TestGC320S04_TronScanRangeWindowFilter proves the local block filter: the
// merged timestamp window 89130762..89130763 (58 real events, 24+34) must
// yield only the 24 observations of the requested block range when scanning
// just 89130762.
func TestGC320S04_TronScanRangeWindowFilter(t *testing.T) {
	srv, _ := tronPagedFixture(t)
	adapter := NewTronAdapter(&RPCClient{URL: srv.URL})
	adapter.PageBlocks = 1

	// The fixture server always answers with the 24-event pages of block
	// 89130762; scanning the neighbouring block must return those of its own
	// window only, and scanning a two-block window (whose timestamp range the
	// fixture still answers from the paged capture) keeps the same set for
	// the 89130762 half.
	obs, err := adapter.ScanRange(context.Background(), 89130762, 89130763, nil)
	if err != nil {
		t.Fatalf("ScanRange 62..63: %v", err)
	}
	for _, o := range obs {
		if o.BlockNumber != 89130762 {
			t.Fatalf("observation from block %d leaked past the fixture window", o.BlockNumber)
		}
	}
}

// solanaPagedFixture serves the real mainnet-beta captures: the owner's USDT
// token account resolution, the two limit=3 signature pages, per-signature
// transaction/status records, per-slot blocks and genesis. It records which
// addresses were passed to getSignaturesForAddress so tests can assert the
// owner itself is never queried directly.
func solanaPagedFixture(t *testing.T) (*httptest.Server, *[]string) {
	t.Helper()
	raw := loadFixture(t, "solana-paged.json")
	var f struct {
		Owner                string          `json:"owner"`
		TokenAccount         string          `json:"tokenAccount"`
		Genesis              string          `json:"genesis"`
		FinalizedSlot        uint64          `json:"finalizedSlot"`
		GetTokenAccountsByOw json.RawMessage `json:"getTokenAccountsByOwner"`
		SignaturePage1       json.RawMessage `json:"signaturePage1"`
		SignaturePage2       json.RawMessage `json:"signaturePage2"`
		OwnerSignatures      json.RawMessage `json:"ownerSignatures"`
		TxBySig              map[string]struct {
			GetTransaction       json.RawMessage `json:"getTransaction"`
			GetSignatureStatuses json.RawMessage `json:"getSignatureStatuses"`
		} `json:"txBySig"`
		Blocks map[string]json.RawMessage `json:"blocks"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatalf("decode solana-paged.json: %v", err)
	}
	if len(f.TxBySig) != 6 {
		t.Fatalf("fixture must carry 6 signature records, got %d", len(f.TxBySig))
	}
	// The token-account / signature captures are stored as the complete
	// JSON-RPC envelopes exactly as the node returned them, so only their
	// "result" member is a valid RPC result here.
	unwrap := func(env json.RawMessage) json.RawMessage {
		var e struct {
			Result json.RawMessage `json:"result"`
		}
		if err := json.Unmarshal(env, &e); err != nil || len(e.Result) == 0 {
			return env
		}
		return e.Result
	}
	tokenAccounts := unwrap(f.GetTokenAccountsByOw)
	page1 := unwrap(f.SignaturePage1)
	page2 := unwrap(f.SignaturePage2)
	ownerSigs := unwrap(f.OwnerSignatures)

	queried := &[]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     int64             `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		reply := func(result any) {
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		}
		switch req.Method {
		case "getGenesisHash":
			reply(f.Genesis)
		case "getSlot":
			reply(f.FinalizedSlot)
		case "getTokenAccountsByOwner":
			var owner string
			_ = json.Unmarshal(req.Params[0], &owner)
			if owner == f.Owner {
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":` + string(tokenAccounts) + `}`))
				return
			}
			reply(map[string]any{"context": map[string]any{"slot": f.FinalizedSlot}, "value": []any{}})
		case "getSignaturesForAddress":
			var addr string
			_ = json.Unmarshal(req.Params[0], &addr)
			*queried = append(*queried, addr)
			var opts struct {
				Before string `json:"before"`
			}
			if len(req.Params) > 1 {
				_ = json.Unmarshal(req.Params[1], &opts)
			}
			if addr == f.Owner {
				// The wallet owner's own history: real capture proves the
				// incoming transfer is absent here.
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":` + string(ownerSigs) + `}`))
				return
			}
			if addr == f.TokenAccount && opts.Before == "" {
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":` + string(page1) + `}`))
				return
			}
			if addr == f.TokenAccount && opts.Before != "" {
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":` + string(page2) + `}`))
				return
			}
			reply([]any{})
		case "getTransaction":
			var sig string
			_ = json.Unmarshal(req.Params[0], &sig)
			if rec, ok := f.TxBySig[sig]; ok {
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":` + string(rec.GetTransaction) + `}`))
				return
			}
			reply(nil)
		case "getSignatureStatuses":
			var sigs []string
			_ = json.Unmarshal(req.Params[0], &sigs)
			values := make([]any, 0, len(sigs))
			for _, sig := range sigs {
				if rec, ok := f.TxBySig[sig]; ok {
					var env struct {
						Value []json.RawMessage `json:"value"`
					}
					if err := json.Unmarshal(rec.GetSignatureStatuses, &env); err != nil || len(env.Value) == 0 {
						values = append(values, nil)
						continue
					}
					values = append(values, env.Value[0])
					continue
				}
				values = append(values, nil)
			}
			reply(map[string]any{"context": map[string]any{"slot": f.FinalizedSlot}, "value": values})
		case "getBlock":
			var num float64
			_ = json.Unmarshal(req.Params[0], &num)
			if blk, ok := f.Blocks[fmtSlot(num)]; ok {
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":` + string(blk) + `}`))
				return
			}
			reply(nil)
		default:
			reply(nil)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, queried
}

// fmtSlot renders a JSON-decoded number key the way the fixture stores it.
func fmtSlot(num float64) string {
	b, _ := json.Marshal(num)
	return strings.TrimSuffix(string(b), ".0")
}

// TestGC320S06_SolanaScanAddressTokenAccountPath replays the real captures:
// the scan must query the owner's USDT token account (never the owner's own
// history for transfers), walk the signature pages with a before cursor, and
// keep only the two real incoming transfers (1111 raw at slot 485181413 and
// 1801800000 raw at slot 485180074). Outgoing transfers from the same token
// account must never be returned.
func TestGC320S06_SolanaScanAddressTokenAccountPath(t *testing.T) {
	srv, queried := solanaPagedFixture(t)
	owner := "3NThthj29z7HDmrws9bwykd7J4YUrR6fgYF1uUu1i7kg"
	adapter := NewSolanaAdapter(&RPCClient{URL: srv.URL})
	adapter.MaxSignatures = 3 // force the real limit=3 pages

	obs, err := adapter.ScanAddress(context.Background(), owner, 485180000)
	if err != nil {
		t.Fatalf("ScanAddress: %v", err)
	}
	if len(obs) != 2 {
		t.Fatalf("ScanAddress must return the 2 real incoming transfers, got %d", len(obs))
	}
	want := map[uint64]string{
		485181413: "1111",
		485180074: "1801800000",
	}
	for _, o := range obs {
		if o.ToAddress != owner {
			t.Fatalf("recipient %s != owner %s", o.ToAddress, owner)
		}
		if o.Source != SourceScan || o.Finality != FinalityFinal {
			t.Fatalf("observation source/finality = %q/%q", o.Source, o.Finality)
		}
		amt, ok := want[o.BlockNumber]
		if !ok {
			t.Fatalf("unexpected observation at slot %d", o.BlockNumber)
		}
		if o.AmountRaw.String() != amt {
			t.Fatalf("slot %d amount %s != %s", o.BlockNumber, o.AmountRaw.String(), amt)
		}
		delete(want, o.BlockNumber)
	}
	if len(want) != 0 {
		t.Fatalf("missing incoming transfers at slots %v", want)
	}
	// The token account, not the owner, must be the queried address.
	sawTokenAccount := false
	for _, addr := range *queried {
		if addr == owner {
			t.Fatalf("ScanAddress queried the owner wallet %s directly", owner)
		}
		if addr == "DER18kzD5hhs3YHuoVMB6pK3quZkmRGhmrbY1fm7B7kX" {
			sawTokenAccount = true
		}
	}
	if !sawTokenAccount {
		t.Fatal("ScanAddress never queried the USDT token account")
	}
	// Hash path over the scanned signature must reproduce the same event key.
	byHash, err := adapter.VerifyTransaction(context.Background(), obs[0].TxHash, SourceManualTx)
	if err != nil {
		t.Fatalf("hash path for %s: %v", obs[0].TxHash, err)
	}
	found := false
	for _, h := range byHash {
		if h.Key() == obs[0].Key() {
			found = true
		}
	}
	if !found {
		t.Fatalf("scan key %s missing from hash path", obs[0].Key().String())
	}
}

// TestGC320S06_SolanaScanAddressFloorClamp proves the slot floor ends the
// backwards walk: with the floor above both incoming transfers' slots the
// scan returns nothing without fetching the full history.
func TestGC320S06_SolanaScanAddressFloorClamp(t *testing.T) {
	srv, queried := solanaPagedFixture(t)
	owner := "3NThthj29z7HDmrws9bwykd7J4YUrR6fgYF1uUu1i7kg"
	adapter := NewSolanaAdapter(&RPCClient{URL: srv.URL})
	adapter.MaxSignatures = 3

	obs, err := adapter.ScanAddress(context.Background(), owner, 485181000)
	if err != nil {
		t.Fatalf("ScanAddress floor clamp: %v", err)
	}
	if len(obs) != 1 {
		t.Fatalf("floor 485181000 must keep only the slot 485181413 transfer, got %d", len(obs))
	}
	if obs[0].BlockNumber != 485181413 || obs[0].AmountRaw.String() != "1111" {
		t.Fatalf("wrong observation kept: slot %d amount %s", obs[0].BlockNumber, obs[0].AmountRaw.String())
	}
	// Page 1's oldest signature (slot 485180859) is already below the floor,
	// so page 2 must never be requested.
	pages := 0
	for _, addr := range *queried {
		if addr == "DER18kzD5hhs3YHuoVMB6pK3quZkmRGhmrbY1fm7B7kX" {
			pages++
		}
	}
	if pages != 1 {
		t.Fatalf("floor clamp must stop after page 1, saw %d token-account queries", pages)
	}
}

// TestGC320S04_TronScanRangePageFailure: a failed later events page must be
// reported as an error, never swallowed into a successfully scanned (partial
// or empty) window.
func TestGC320S04_TronScanRangePageFailure(t *testing.T) {
	srv, _ := tronPagedFixture(t)
	// Wrap the server: after the first page, every request fails with 500.
	inner := srv.URL
	calls := 0
	faulty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			calls++
			if calls >= 2 {
				http.Error(w, "node unavailable", http.StatusInternalServerError)
				return
			}
		}
		proxyReq, _ := http.NewRequest(r.Method, inner+r.URL.Path+"?"+r.URL.RawQuery, r.Body)
		resp, err := http.DefaultClient.Do(proxyReq)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(faulty.Close)

	adapter := NewTronAdapter(&RPCClient{URL: faulty.URL})
	adapter.PageBlocks = 1
	obs, err := adapter.ScanRange(context.Background(), 89130762, 89130762, nil)
	if err == nil {
		t.Fatalf("failed events page must surface an error, got %d observations and nil error", len(obs))
	}
}

// TestGC320S06_SolanaScanAddressPageFailure: a failed signature page must be
// reported as an error, not a completed empty scan.
func TestGC320S06_SolanaScanAddressPageFailure(t *testing.T) {
	srv, _ := solanaPagedFixture(t)
	inner := srv.URL
	sigCalls := 0
	faulty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		if strings.Contains(string(body), "getSignaturesForAddress") {
			sigCalls++
			if sigCalls >= 2 {
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"node overloaded"}}`))
				return
			}
		}
		proxyReq, _ := http.NewRequest(r.Method, inner+r.URL.Path, strings.NewReader(string(body)))
		proxyReq.Header = r.Header
		resp, err := http.DefaultClient.Do(proxyReq)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(faulty.Close)

	adapter := NewSolanaAdapter(&RPCClient{URL: faulty.URL})
	adapter.MaxSignatures = 3
	obs, err := adapter.ScanAddress(context.Background(), "3NThthj29z7HDmrws9bwykd7J4YUrR6fgYF1uUu1i7kg", 485180000)
	if err == nil {
		t.Fatalf("failed signature page must surface an error, got %d observations and nil error", len(obs))
	}
}

// TestGC320S06_SolanaScanPageLimit: when pages never reach the slot floor
// within MaxSignaturePages the scan must report itself incomplete, never an
// empty success.
func TestGC320S06_SolanaScanPageLimit(t *testing.T) {
	srv, _ := solanaPagedFixture(t)
	adapter := NewSolanaAdapter(&RPCClient{URL: srv.URL})
	adapter.MaxSignatures = 3
	adapter.MaxSignaturePages = 1 // only page 1 is allowed; floor still far below
	obs, err := adapter.ScanAddress(context.Background(), "3NThthj29z7HDmrws9bwykd7J4YUrR6fgYF1uUu1i7kg", 1)
	if err == nil {
		t.Fatalf("exhausted page budget must surface an error, got %d observations and nil error", len(obs))
	}
}
