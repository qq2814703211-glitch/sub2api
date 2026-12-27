//go:build unit

package usdt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// ---------- fixture helpers (real captured chain data only) ----------

func loadFixture(t *testing.T, name string) []byte {
	t.Helper()
	p := filepath.Join("testdata", name)
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return raw
}

type evmChainFixture struct {
	ChainID   string  `json:"chainId"`
	Head      string  `json:"head"`
	Finalized string  `json:"finalized"`
	Safe      *string `json:"safe"`
	Block     struct {
		Number    string `json:"number"`
		Hash      string `json:"hash"`
		Timestamp string `json:"timestamp"`
	} `json:"block"`
	Receipt evmReceipt `json:"receipt"`
}

func mustBig(t *testing.T, hex string) *big.Int {
	t.Helper()
	v, ok := new(big.Int).SetString(strings.TrimPrefix(hex, "0x"), 16)
	if !ok {
		t.Fatalf("bad hex %q", hex)
	}
	return v
}

func mustDecimal(t *testing.T, dec string) *big.Int {
	t.Helper()
	v, ok := new(big.Int).SetString(dec, 10)
	if !ok {
		t.Fatalf("bad decimal %q", dec)
	}
	return v
}

// fakeEVMNode serves the fixture's receipt/block/finality responses and counts
// eth_chainId calls so tests can detect verification.
type fakeEVMNode struct {
	fixture     evmChainFixture
	chainID     string
	head        string
	finalized   string
	safe        *string
	receipt     *evmReceipt
	blockHeader *evmBlockHeader
	logsPage    []evmLog
	logsGuard   int
	chainCalls  int32
	blockNumber int32
	// overrides
	dropFinalized bool
	failEVMChain  bool
}

func (n *fakeEVMNode) server(t *testing.T) *httptest.Server {
	t.Helper()
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     int64           `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", 400)
			return
		}
		write := func(result any) {
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		}
		fail := func(code int, msg string) {
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": code, "message": msg}})
		}
		switch req.Method {
		case "eth_chainId":
			atomic.AddInt32(&n.chainCalls, 1)
			write(n.chainID)
		case "eth_getTransactionReceipt":
			if n.receipt == nil {
				write(nil)
				return
			}
			write(n.receipt)
		case "eth_getBlockByNumber":
			var params []json.RawMessage
			if err := json.Unmarshal(req.Params, &params); err != nil || len(params) == 0 {
				fail(-32602, "bad params")
				return
			}
			var tag string
			_ = json.Unmarshal(params[0], &tag)
			switch tag {
			case "finalized":
				if n.dropFinalized || n.finalized == "" {
					fail(-32000, "finalized block not found")
					return
				}
				write(map[string]string{"number": n.finalized, "hash": "0x" + strings.Repeat("f", 64), "timestamp": "0x1"})
			case "safe":
				if n.safe == nil {
					fail(-32000, "safe block not found")
					return
				}
				write(map[string]string{"number": *n.safe, "hash": "0x" + strings.Repeat("e", 64), "timestamp": "0x1"})
			default:
				if n.blockHeader == nil {
					write(nil)
					return
				}
				// serve the fixture header only for the requested block number
				wantNum, _ := evmHexUint(tag)
				gotNum, _ := evmHexUint(n.blockHeader.Number)
				if wantNum != gotNum {
					write(nil)
					return
				}
				write(n.blockHeader)
			}
		case "eth_blockNumber":
			write(n.head)
		case "eth_getLogs":
			if n.logsPage == nil {
				write([]evmLog{})
				return
			}
			write(n.logsPage)
		default:
			fail(-32601, "method not found")
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newFakeEVM(t *testing.T, network, fixtureName string) (*EVMAdapter, *fakeEVMNode, *httptest.Server) {
	t.Helper()
	var fx evmChainFixture
	if err := json.Unmarshal(loadFixture(t, fixtureName), &fx); err != nil {
		t.Fatalf("decode fixture %s: %v", fixtureName, err)
	}
	node := &fakeEVMNode{
		fixture:     fx,
		chainID:     fx.ChainID,
		head:        fx.Head,
		finalized:   fx.Finalized,
		safe:        fx.Safe,
		blockHeader: &evmBlockHeader{Number: fx.Block.Number, Hash: fx.Block.Hash, Timestamp: fx.Block.Timestamp},
	}
	rc := &evmReceipt{}
	*rc = fx.Receipt
	node.receipt = rc
	srv := node.server(t)
	adapter, err := NewEVMAdapter(network, &RPCClient{URL: srv.URL})
	if err != nil {
		t.Fatalf("NewEVMAdapter: %v", err)
	}
	return adapter, node, srv
}

// TestGC320S01_DTOContract enforces the unified observation output contract:
// chain identity, canonical block hash, tx hash, event index, asset, recipient,
// raw amount, block time and finality are all present on a real transfer.
func TestGC320S01_DTOContract(t *testing.T) {
	adapter, _, _ := newFakeEVM(t, "ethereum", "ethereum-chain.json")
	obs, err := adapter.VerifyTransaction(context.Background(), "0xd6123325626be7e0bf1d73fafc04b1380c07b5efa5430cb499d391d2916f97c0", SourceManualTx)
	if err != nil {
		t.Fatalf("VerifyTransaction: %v", err)
	}
	if len(obs) != 130 {
		t.Fatalf("expected 130 USDT transfers in fixture tx, got %d", len(obs))
	}
	o := obs[0]
	if o.ChainIdentity != "evm:1" {
		t.Fatalf("chain identity = %q", o.ChainIdentity)
	}
	if o.NetworkKey != "ethereum" {
		t.Fatalf("network key = %q", o.NetworkKey)
	}
	if o.TxHash != "0xd6123325626be7e0bf1d73fafc04b1380c07b5efa5430cb499d391d2916f97c0" {
		t.Fatalf("tx hash = %q", o.TxHash)
	}
	if o.BlockNumber != 26696264 || !strings.HasPrefix(o.BlockHash, "0x") || len(o.BlockHash) != 66 {
		t.Fatalf("block number/hash = %d %q", o.BlockNumber, o.BlockHash)
	}
	if o.EventIndex != 0x84 {
		t.Fatalf("event index = %d, want %d (logIndex 0x84)", o.EventIndex, 0x84)
	}
	if o.AssetContract != "0xdac17f958d2ee523a2206206994597c13d831ec7" || o.AssetDecimals != 6 {
		t.Fatalf("asset = %s/%d", o.AssetContract, o.AssetDecimals)
	}
	if o.ToAddress != "0x781101215ec7b07d01a6be5ea5d1da25538fa9a0" {
		t.Fatalf("recipient = %q", o.ToAddress)
	}
	if o.AmountRaw == nil || o.AmountRaw.Cmp(big.NewInt(3440)) != 0 {
		t.Fatalf("amount raw = %v, want 3440", o.AmountRaw)
	}
	if o.Finality != FinalityFinal {
		t.Fatalf("finality = %q, want final", o.Finality)
	}
	if o.BlockTime.IsZero() {
		t.Fatalf("block time must be set")
	}
	if o.Source != SourceManualTx {
		t.Fatalf("source = %q", o.Source)
	}
	if o.Key().String() != "evm:1:0xd6123325626be7e0bf1d73fafc04b1380c07b5efa5430cb499d391d2916f97c0:132" {
		t.Fatalf("event key = %q", o.Key().String())
	}
}

// TestGC320S02_EVMNegatives covers wrong chain, reverted status, non-canonical
// block, wrong token contract, zero/removed logs, wrong recipient and missing
// finality (must stay pending, never final).
func TestGC320S02_EVMNegatives(t *testing.T) {
	// (a) wrong chain identity: node says 0x1 but adapter bound to binance 56.
	adapter, node, _ := newFakeEVM(t, "binance", "binance-chain.json")
	node.chainID = "0x1"
	_, err := adapter.VerifyTransaction(context.Background(), "0x565014b42c713f21cc3b15a0e9e8894357b0720eeed8235476d6ad13ae0911f4", SourceManualTx)
	if err == nil {
		t.Fatal("wrong chain must be rejected")
	}
	if !isReject(err, "evm_chain_mismatch") {
		t.Fatalf("expected evm_chain_mismatch, got %v", err)
	}

	// (b) reverted status 0x0.
	adapter, node, _ = newFakeEVM(t, "polygon", "polygon-chain.json")
	node.receipt.Status = "0x0"
	_, err = adapter.VerifyTransaction(context.Background(), "0x12fa34417f0cdda01534a81e19c8e4bdb603c4349808dca68f8de447fc4cd788", SourceManualTx)
	if !isReject(err, "evm_tx_reverted") {
		t.Fatalf("reverted tx must be rejected with evm_tx_reverted, got %v", err)
	}

	// (c) non-canonical block hash (reorg).
	adapter, node, _ = newFakeEVM(t, "ethereum", "ethereum-chain.json")
	other := "0x" + strings.Repeat("a", 64)
	node.blockHeader.Hash = other
	_, err = adapter.VerifyTransaction(context.Background(), "0xd6123325626be7e0bf1d73fafc04b1380c07b5efa5430cb499d391d2916f97c0", SourceManualTx)
	if !isReject(err, "evm_non_canonical_block") {
		t.Fatalf("non-canonical block must be rejected, got %v", err)
	}

	// (d) only a foreign token (USDC) log in the receipt -> no USDT transfer.
	adapter, node, _ = newFakeEVM(t, "polygon", "polygon-chain.json")
	node.receipt.Logs = []evmLog{{
		Address: "0x3c499c542cef5e3811e1192ce70d8cc03d5c3359", // USDC on polygon
		Topics:  []string{evmTransferTopic, "0x" + strings.Repeat("0", 24) + strings.Repeat("1", 40), "0x" + strings.Repeat("0", 24) + strings.Repeat("2", 40)},
		Data:    "0x" + strings.Repeat("0", 63) + "1",
		TxHash:  node.receipt.TransactionHash, BlockHash: node.receipt.BlockHash,
		BlockNumber: node.receipt.BlockNumber, LogIndex: "0x1",
	}}
	_, err = adapter.VerifyTransaction(context.Background(), "0x12fa34417f0cdda01534a81e19c8e4bdb603c4349808dca68f8de447fc4cd788", SourceManualTx)
	if !isReject(err, "evm_no_usdt_transfer") {
		t.Fatalf("foreign token must yield evm_no_usdt_transfer, got %v", err)
	}

	// (e) removed log and zero-amount log are ignored, leaving no transfers.
	adapter, node, _ = newFakeEVM(t, "ethereum", "ethereum-chain.json")
	removed := node.receipt.Logs[:1]
	removed[0].Removed = true
	node.receipt.Logs = removed
	_, err = adapter.VerifyTransaction(context.Background(), "0xd6123325626be7e0bf1d73fafc04b1380c07b5efa5430cb499d391d2916f97c0", SourceManualTx)
	if !isReject(err, "evm_no_usdt_transfer") {
		t.Fatalf("removed log must not be used, got %v", err)
	}

	// (f) no finality tag (polygon-like) -> finality stays pending.
	adapter, node, _ = newFakeEVM(t, "polygon", "polygon-chain.json")
	node.dropFinalized = true
	node.safe = nil
	obs, err := adapter.VerifyTransaction(context.Background(), "0x12fa34417f0cdda01534a81e19c8e4bdb603c4349808dca68f8de447fc4cd788", SourceManualTx)
	if err != nil {
		t.Fatalf("VerifyTransaction without finality tag: %v", err)
	}
	if obs[0].Finality != FinalityPending {
		t.Fatalf("missing finality tag must stay pending, got %q", obs[0].Finality)
	}
}

// TestGC320S02_SameAddressDifferentChain is the operator-requested two-way
// check: one EVM address used on both binance (18 decimals) and polygon
// (6 decimals) with the same displayed amount must be matched only by chain
// identity + asset + precision, never by address or display value.
func TestGC320S02_SameAddressDifferentChain(t *testing.T) {
	addr := "0x000000000000000000000000000000000000bEEF"
	bnAddr := strings.ToLower(addr)
	// Same display amount 10.0001: 18-dec binance raw vs 6-dec polygon raw.
	binanceAmount, _ := new(big.Int).SetString("10000100000000000000", 10)
	polygonAmount := big.NewInt(10000100)

	chainTime := time.Unix(1798067600, 0).UTC()
	mk := func(network, contract string, decimals int, amount *big.Int) Observation {
		prof, _ := EVMProfile(network)
		return Observation{
			ChainIdentity: prof.Identity(), NetworkKey: prof.NetworkKey,
			TxHash: "0x" + strings.Repeat("9", 64), EventIndex: 0, BlockNumber: 1,
			BlockHash: "0x" + strings.Repeat("8", 64), BlockTime: chainTime,
			FromAddress: "0x1111111111111111111111111111111111111111", ToAddress: bnAddr,
			AssetContract: contract, AssetDecimals: decimals, AmountRaw: amount, Finality: FinalityFinal,
		}
	}
	binanceObs := mk("binance", "0x55d398326f99059ff775485246999027b3197955", 18, binanceAmount)
	polygonObs := mk("polygon", "0xc2132d05d31c914a87c6611c10748aeb04b58e8f", 6, polygonAmount)

	windowStart := chainTime.Add(-time.Minute)
	windowEnd := chainTime.Add(time.Hour)

	// Order on binance expects the 18-dec raw. Polygon transfer of "same
	// displayed 10.0001" (6-dec raw) must be rejected as over_amount.
	binanceInput := MatchInput{
		OrderID: "o-binance", NetworkKey: "binance", ChainIdentity: "evm:56",
		AssetContract: "0x55d398326f99059ff775485246999027b3197955", AssetDecimals: 18,
		PayToAddress: bnAddr, ExpectedAmountRaw: binanceAmount,
		OrderCreatedAt: windowStart, PaysUntil: windowEnd, Payable: true,
		Observations: []Observation{polygonObs},
	}
	res := MatchOrder(binanceInput)
	if res.Status != MatchConflict || res.Reason != ReasonWrongNetwork {
		t.Fatalf("binance order must reject polygon event by chain identity, got %s/%s", res.Status, res.Reason)
	}

	// Polygon order expects the 6-dec raw. Binance 18-dec raw must be wrong net.
	polygonInput := MatchInput{
		OrderID: "o-polygon", NetworkKey: "polygon", ChainIdentity: "evm:137",
		AssetContract: "0xc2132d05d31c914a87c6611c10748aeb04b58e8f", AssetDecimals: 6,
		PayToAddress: addr, ExpectedAmountRaw: polygonAmount,
		OrderCreatedAt: windowStart, PaysUntil: windowEnd, Payable: true,
		Observations: []Observation{binanceObs},
	}
	res = MatchOrder(polygonInput)
	if res.Status != MatchConflict || res.Reason != ReasonWrongNetwork {
		t.Fatalf("polygon order must reject binance event by chain identity, got %s/%s", res.Status, res.Reason)
	}

	// If the chain identity were stripped and only asset/decimals compared,
	// wrong precision must still reject (defence in depth).
	res2 := MatchOrder(MatchInput{
		OrderID: "o-dec", NetworkKey: "binance", ChainIdentity: "evm:56",
		AssetContract: "0x55d398326f99059ff775485246999027b3197955", AssetDecimals: 18,
		PayToAddress: bnAddr, ExpectedAmountRaw: polygonAmount,
		OrderCreatedAt: windowStart, PaysUntil: windowEnd, Payable: true,
		Observations: []Observation{{
			ChainIdentity: "evm:56", NetworkKey: "binance",
			TxHash: "0xabc", BlockTime: chainTime, ToAddress: bnAddr,
			AssetContract: "0xc2132d05d31c914a87c6611c10748aeb04b58e8f", AssetDecimals: 6,
			AmountRaw: polygonAmount, Finality: FinalityFinal,
		}},
	})
	if res2.Status != MatchConflict || res2.Reason != ReasonWrongAsset {
		t.Fatalf("wrong chain asset/decimals must reject, got %s/%s", res2.Status, res2.Reason)
	}

	// Correct pairings still match uniquely in both directions.
	res = MatchOrder(MatchInput{
		OrderID: "o-binance-ok", NetworkKey: "binance", ChainIdentity: "evm:56",
		AssetContract: "0x55d398326f99059ff775485246999027b3197955", AssetDecimals: 18,
		PayToAddress: bnAddr, ExpectedAmountRaw: binanceAmount,
		OrderCreatedAt: windowStart, PaysUntil: windowEnd, Payable: true,
		Observations: []Observation{binanceObs},
	})
	if res.Status != MatchUnique {
		t.Fatalf("binance exact match expected, got %s/%s", res.Status, res.Reason)
	}
	res = MatchOrder(MatchInput{
		OrderID: "o-polygon-ok", NetworkKey: "polygon", ChainIdentity: "evm:137",
		AssetContract: "0xc2132d05d31c914a87c6611c10748aeb04b58e8f", AssetDecimals: 6,
		PayToAddress: bnAddr, ExpectedAmountRaw: polygonAmount,
		OrderCreatedAt: windowStart, PaysUntil: windowEnd, Payable: true,
		Observations: []Observation{polygonObs},
	})
	if res.Status != MatchUnique {
		t.Fatalf("polygon exact match expected, got %s/%s", res.Status, res.Reason)
	}
}

// TestGC320S03_ScanAndHashSameEventKey forces scanner and hash paths over the
// same receipt to return identical EventKeys, and proves several distinct logs
// within one tx stay distinct (not collapsed by tx hash).
func TestGC320S03_ScanAndHashSameEventKey(t *testing.T) {
	adapter, node, _ := newFakeEVM(t, "binance", "binance-chain.json")
	txHash := "0x565014b42c713f21cc3b15a0e9e8894357b0720eeed8235476d6ad13ae0911f4"

	// hash path
	byHash, err := adapter.VerifyTransaction(context.Background(), txHash, SourceManualTx)
	if err != nil {
		t.Fatalf("VerifyTransaction: %v", err)
	}
	if len(byHash) != 106 {
		t.Fatalf("expected 106 USDT transfers, got %d", len(byHash))
	}
	// Every event key distinct inside one tx (106 different logIndex values).
	seen := map[EventKey]bool{}
	for _, o := range byHash {
		if seen[o.Key()] {
			t.Fatalf("duplicate event key %s", o.Key().String())
		}
		seen[o.Key()] = true
	}

	// scan path: eth_getLogs lists the same tx's logs (plus one foreign).
	node.logsPage = node.receipt.Logs[:5]
	scanned, err := adapter.ScanRange(context.Background(), 141110589, 141110589, nil)
	if err != nil {
		t.Fatalf("ScanRange: %v", err)
	}
	byKey := map[EventKey]Observation{}
	for _, o := range byHash {
		byKey[o.Key()] = o
	}
	if len(scanned) == 0 {
		t.Fatal("ScanRange returned no events")
	}
	for _, o := range scanned {
		if o.Source != SourceScan {
			t.Fatalf("scan source = %q", o.Source)
		}
		hashObs, ok := byKey[o.Key()]
		if !ok {
			t.Fatalf("scan produced event key %s absent from hash path", o.Key().String())
		}
		if hashObs.AmountRaw.Cmp(o.AmountRaw) != 0 || hashObs.ToAddress != o.ToAddress || hashObs.EventIndex != o.EventIndex {
			t.Fatalf("scan/hash mismatch for %s", o.Key().String())
		}
	}
	// The scan path re-verifies the whole tx through the receipt, so it must
	// yield the same complete event set as the hash path (all 106 logs).
	if len(scanned) != 106 {
		t.Fatalf("expected 106 scanned events (same tx re-verified via receipt), got %d", len(scanned))
	}
	seenScanned := map[EventKey]bool{}
	for _, o := range scanned {
		seenScanned[o.Key()] = true
	}
	for _, o := range byHash {
		if !seenScanned[o.Key()] {
			t.Fatalf("hash-path key %s missing from scan output", o.Key().String())
		}
	}
}

func TestGC320S03FinalizedLogMissingFromReceipt(t *testing.T) {
	adapter, node, _ := newFakeEVM(t, "binance", "binance-chain.json")
	var transfers []evmLog
	for _, log := range node.receipt.Logs {
		if strings.EqualFold(log.Address, adapter.profile.AssetContract) && len(log.Topics) == 3 && strings.EqualFold(log.Topics[0], evmTransferTopic) {
			transfers = append(transfers, log)
		}
	}
	if len(transfers) < 2 {
		t.Fatal("expected multiple USDT transfers in fixture")
	}
	height, err := evmHexUint(node.receipt.BlockNumber)
	if err != nil {
		t.Fatal(err)
	}
	node.logsPage = append([]evmLog(nil), transfers[:2]...)
	if _, err := adapter.ScanFinalizedRange(context.Background(), height, height, nil); err != nil {
		t.Fatal(err)
	}
	node.logsPage[1].LogIndex = "0x7ffffffe"
	if _, err := adapter.ScanFinalizedRange(context.Background(), height, height, nil); !isReject(err, "evm_finalized_receipt_mismatch") {
		t.Fatalf("second index absent from receipt must hold watermark, got %v", err)
	}
}

// TestGC320S03_TruncationGuard refuses a getLogs page at the cap so silent
// truncation can never silently drop transfers.
func TestGC320S03_TruncationGuard(t *testing.T) {
	adapter, node, _ := newFakeEVM(t, "binance", "binance-chain.json")
	logs := make([]evmLog, node0Page)
	_ = logs
	node.logsPage = make([]evmLog, 4000)
	for i := range node.logsPage {
		node.logsPage[i] = evmLog{Removed: true}
	}
	_, err := adapter.ScanRange(context.Background(), 1, 1, nil)
	if err == nil || !isReject(err, "evm_get_logs_truncation_guard") {
		t.Fatalf("expected truncation guard rejection, got %v", err)
	}
}

const node0Page = 1

// TestGC320S04_TronRealReceipt validates the real TRON mainnet TRC20 fixture:
// genesis identity, solid block finality, txinfo success, log address
// normalization (41-hex vs T-address), event index and 6-decimal amount.
func TestGC320S04_TronRealReceipt(t *testing.T) {
	txinfo := loadFixture(t, "tron-txinfo.json")
	block := loadFixture(t, "tron-block.json")
	solid := loadFixture(t, "tron-solid-block.json")
	genesis := loadFixture(t, "tron-genesis.json")

	// TronGrid wallet endpoints are POST <path> with a JSON body (not JSON-RPC).
	blockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var params map[string]interface{}
		_ = json.Unmarshal(body, &params)
		raw := []byte("null")
		switch r.URL.Path {
		case "/wallet/getblockbynum":
			if n, _ := params["num"].(float64); n == 0 {
				raw = genesis
			} else {
				raw = block
			}
		case "/wallet/gettransactioninfobyid":
			raw = txinfo
		case "/walletsolidity/getblockbynum":
			raw = solid
		case "/walletsolidity/getnowblock":
			var head tronBlock
			if err := json.Unmarshal(solid, &head); err != nil {
				t.Error(err)
			} else {
				head.BlockHeader.RawData.Number += 4
				raw, _ = json.Marshal(head)
			}
		}
		_, _ = w.Write(raw)
	}))
	t.Cleanup(blockSrv.Close)

	adapter := NewTronAdapter(&RPCClient{URL: blockSrv.URL})
	obs, err := adapter.VerifyTransaction(context.Background(), "3249783ef77e4c9c244d2f23f21da863fd323e6ad8d7372e416494910677128e", SourceManualTx)
	if err != nil {
		t.Fatalf("tron VerifyTransaction: %v", err)
	}
	if len(obs) != 1 {
		t.Fatalf("expected 1 transfer, got %d", len(obs))
	}
	if obs[0].Confirmations != 5 {
		t.Fatalf("TRON confirmed depth = %d, want 5", obs[0].Confirmations)
	}
	o := obs[0]
	if o.ChainIdentity != "tron:728126428" || o.NetworkKey != "tron" {
		t.Fatalf("identity = %s/%s", o.ChainIdentity, o.NetworkKey)
	}
	if o.TxHash != "3249783ef77e4c9c244d2f23f21da863fd323e6ad8d7372e416494910677128e" {
		t.Fatalf("tx = %s", o.TxHash)
	}
	if o.BlockNumber != 89130762 || o.BlockHash != "000000000550070ae2892a0e1cd8b4e459a4b0ded1691f718ee0ea67c47f4ec7" {
		t.Fatalf("block = %d/%s", o.BlockNumber, o.BlockHash)
	}
	if o.EventIndex != 0 {
		t.Fatalf("event index = %d", o.EventIndex)
	}
	if o.AssetContract != "41a614f803b6fd780986a42c78ec9c7f77e6ded13c" || o.AssetDecimals != 6 {
		t.Fatalf("asset = %s/%d", o.AssetContract, o.AssetDecimals)
	}
	if o.AmountRaw.Cmp(big.NewInt(5000000000)) != 0 {
		t.Fatalf("amount = %s, want 5000000000", o.AmountRaw.String())
	}
	if o.ToAddress != "4142721965031b05c53228819328081a651aee83c8" {
		t.Fatalf("recipient hex = %s", o.ToAddress)
	}
	// T-address display round-trip must agree with the 41-hex form.
	taddr, err := tronAddressBase58(o.ToAddress)
	if err != nil {
		t.Fatalf("tronAddressBase58: %v", err)
	}
	back, err := tronAddressHex(taddr)
	if err != nil || back != o.ToAddress {
		t.Fatalf("address round trip failed: %s -> %s (%v)", taddr, back, err)
	}
	if !strings.HasPrefix(taddr, "T") {
		t.Fatalf("T-address prefix wrong: %s", taddr)
	}
	if o.Finality != FinalityFinal {
		t.Fatalf("solid block must give final, got %q", o.Finality)
	}
	if o.BlockTime.UnixMilli() != 1798067268000 {
		t.Fatalf("block time = %d", o.BlockTime.UnixMilli())
	}
}

func TestGC320S04_TronAddressEncoding(t *testing.T) {
	// The canonical USDT contract round-trips both encodings.
	hexForm, err := tronAddressHex("TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t")
	if err != nil {
		t.Fatalf("tronAddressHex(USDT): %v", err)
	}
	if hexForm != tronUSDTContractHex {
		t.Fatalf("USDT hex = %s, want %s", hexForm, tronUSDTContractHex)
	}
	back, err := tronAddressBase58(tronUSDTContractHex)
	if err != nil || back != "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t" {
		t.Fatalf("USDT base58 = %s (%v)", back, err)
	}
	// Bad checksum / wrong prefix rejected.
	if _, err := tronAddressHex("TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6x"); err == nil {
		t.Fatal("bad checksum must fail")
	}
	if _, err := tronAddressHex("0x" + strings.Repeat("a", 42)); err == nil {
		t.Fatal("non-41 hex address must fail")
	}
}

// TestGC320S04_TronNegatives covers wrong chain (genesis), non-solid (pending),
// failed tx, wrong contract, and txid broadcast-only (no txinfo).
func TestGC320S04_TronNegatives(t *testing.T) {
	txinfo := loadFixture(t, "tron-txinfo.json")
	block := loadFixture(t, "tron-block.json")
	solid := loadFixture(t, "tron-solid-block.json")
	genesis := loadFixture(t, "tron-genesis.json")
	makeSrv := func(genesisRaw, txinfoRaw, blockRaw, solidRaw []byte, solidErr bool) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			var params map[string]interface{}
			_ = json.Unmarshal(body, &params)
			switch r.URL.Path {
			case "/wallet/getblockbynum":
				if n, _ := params["num"].(float64); n == 0 {
					_, _ = w.Write(genesisRaw)
				} else {
					_, _ = w.Write(blockRaw)
				}
			case "/wallet/gettransactioninfobyid":
				_, _ = w.Write(txinfoRaw)
			case "/walletsolidity/getblockbynum":
				if solidErr {
					_, _ = w.Write([]byte("null"))
				} else {
					_, _ = w.Write(solidRaw)
				}
			default:
				_, _ = w.Write([]byte("null"))
			}
		}))
	}
	ctx := context.Background()
	txID := "3249783ef77e4c9c244d2f23f21da863fd323e6ad8d7372e416494910677128e"

	// wrong genesis -> chain mismatch
	wrongGenesis := []byte(`{"blockID":"0000000000000000aaaa88508a03865c71d452e25f4d51194196a1d22b6653dc"}`)
	srv := makeSrv(wrongGenesis, txinfo, block, solid, false)
	_, err := NewTronAdapter(&RPCClient{URL: srv.URL}).VerifyTransaction(ctx, txID, SourceManualTx)
	srv.Close()
	if !isReject(err, "tron_chain_mismatch") {
		t.Fatalf("wrong genesis must be tron_chain_mismatch, got %v", err)
	}

	// no solid answer -> stays pending (never final)
	srv = makeSrv(genesis, txinfo, block, solid, true)
	obs, err := NewTronAdapter(&RPCClient{URL: srv.URL}).VerifyTransaction(ctx, txID, SourceManualTx)
	srv.Close()
	if err != nil {
		t.Fatalf("non-solid tx should verify as pending: %v", err)
	}
	if obs[0].Finality != FinalityPending {
		t.Fatalf("no solid block must be pending, got %q", obs[0].Finality)
	}

	// failed receipt
	failed := strings.Replace(string(txinfo), `"result": "SUCCESS"`, `"result": "REVERT"`, 1)
	if failed == string(txinfo) {
		t.Fatalf("fixture replace failed for receipt result")
	}
	srv = makeSrv(genesis, []byte(failed), block, solid, false)
	_, err = NewTronAdapter(&RPCClient{URL: srv.URL}).VerifyTransaction(ctx, txID, SourceManualTx)
	srv.Close()
	if !isReject(err, "tron_tx_failed") {
		t.Fatalf("failed receipt must reject, got %v", err)
	}

	// tx broadcast but no on-chain info yet (empty object) -> pending
	srv = makeSrv(genesis, []byte(`{}`), block, solid, false)
	_, err = NewTronAdapter(&RPCClient{URL: srv.URL}).VerifyTransaction(ctx, txID, SourceManualTx)
	srv.Close()
	if !isReject(err, "tron_tx_pending") {
		t.Fatalf("missing txinfo must be tron_tx_pending, got %v", err)
	}

	// wrong contract address inside log -> no usdt transfer
	wrongTok := strings.Replace(string(txinfo), `"address": "a614f803b6fd780986a42c78ec9c7f77e6ded13c"`, `"address": "a614f803b6fd780986a42c78ec9c7f77e6ded13d"`, 1)
	if wrongTok == string(txinfo) {
		t.Fatalf("fixture replace failed (address field format changed)")
	}
	srv = makeSrv(genesis, []byte(wrongTok), block, solid, false)
	_, err = NewTronAdapter(&RPCClient{URL: srv.URL}).VerifyTransaction(ctx, txID, SourceManualTx)
	srv.Close()
	if !isReject(err, "tron_no_usdt_transfer") {
		t.Fatalf("wrong contract must yield tron_no_usdt_transfer, got %v", err)
	}
}

// TestGC320S05_SolanaRealFinalizedTx validates the real Solana fixture:
// genesis mainnet-beta, finalized status + slot match, err==nil, USDT mint via
// destination token account balance entry, outer instruction index, amount.
func TestGC320S05_SolanaRealFinalizedTx(t *testing.T) {
	srv := newFakeSolana(t, "solana-fixtures.json", nil)
	defer srv.Close()

	adapter := NewSolanaAdapter(&RPCClient{URL: srv.URL})
	fx, sig0, sig1, sigInner := loadSolanaFixture(t, "solana-fixtures.json")

	obs, err := adapter.VerifyTransaction(context.Background(), sig1, SourceManualTx)
	if err != nil {
		t.Fatalf("solana VerifyTransaction(sig1): %v", err)
	}
	if len(obs) != 1 {
		t.Fatalf("expected 1 USDT transfer, got %d", len(obs))
	}
	o := obs[0]
	if o.ChainIdentity != "solana:mainnet-beta" || o.NetworkKey != "solana" {
		t.Fatalf("identity = %s/%s", o.ChainIdentity, o.NetworkKey)
	}
	if o.TxHash != sig1 {
		t.Fatalf("tx sig = %s", o.TxHash)
	}
	if o.EventIndex != 0 {
		t.Fatalf("outer instruction index = %d, want 0", o.EventIndex)
	}
	if o.AssetContract != "Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB" || o.AssetDecimals != 6 {
		t.Fatalf("asset = %s/%d", o.AssetContract, o.AssetDecimals)
	}
	if o.AmountRaw.Cmp(big.NewInt(1801800000)) != 0 {
		t.Fatalf("amount = %s, want 1801800000", o.AmountRaw.String())
	}
	if o.Finality != FinalityFinal {
		t.Fatalf("finality = %q, want final", o.Finality)
	}
	var metadata struct {
		FinalizedSlot uint64 `json:"finalizedSlot"`
	}
	if err := json.Unmarshal(fx["_meta"], &metadata); err != nil {
		t.Fatal(err)
	}
	if want := metadata.FinalizedSlot - o.BlockNumber + 1; o.Confirmations != want {
		t.Fatalf("Solana finalized depth = %d, want %d", o.Confirmations, want)
	}
	if o.BlockTime.Unix() != 1798068124 {
		t.Fatalf("block time = %d", o.BlockTime.Unix())
	}
	if o.BlockHash != "Asq1XwemWJkh7coEbHCWYLH8tn8JRMbnSXe7PxB4CfdV" {
		t.Fatalf("blockhash = %s", o.BlockHash)
	}
	if o.ToAddress == "" || o.FromAddress == "" || o.FromAddress == o.ToAddress {
		t.Fatalf("sender/recipient resolve badly: %s -> %s", o.FromAddress, o.ToAddress)
	}

	// Sig 0 has a transferChecked with mint field; must also resolve USDT and
	// carry the transferChecked amount (150317911 raw), not the other fixture.
	obs0, err := adapter.VerifyTransaction(context.Background(), sig0, SourceManualTx)
	if err != nil {
		t.Fatalf("solana VerifyTransaction(sig0): %v", err)
	}
	if len(obs0) != 1 {
		t.Fatalf("sig0 must yield exactly 1 USDT transfer, got %d", len(obs0))
	}
	if obs0[0].EventIndex != 0 || obs0[0].AmountRaw.Cmp(big.NewInt(150317911)) != 0 {
		t.Fatalf("sig0 observation = idx %d amount %s, want idx 0 amount 150317911",
			obs0[0].EventIndex, obs0[0].AmountRaw.String())
	}
	if obs0[0].AssetContract != "Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB" || obs0[0].AssetDecimals != 6 {
		t.Fatalf("sig0 asset = %s/%d", obs0[0].AssetContract, obs0[0].AssetDecimals)
	}
	if obs0[0].BlockNumber != 485180074 {
		t.Fatalf("sig0 slot = %d, want 485180074", obs0[0].BlockNumber)
	}
	_ = fx

	// Inner-instruction USDT transfer must get a distinct inner event index
	// and not collapse onto the outer indexes. Real fixture: outer ix 2 has
	// inner j=1 (plain transfer 2926569574) and j=5 (transferChecked 533551051),
	// both into the same USDT destination token account -> 1201 and 1205.
	inner, err := adapter.VerifyTransaction(context.Background(), sigInner, SourceManualTx)
	if err != nil {
		t.Fatalf("solana VerifyTransaction(inner): %v", err)
	}
	seenIdx := map[int]*big.Int{}
	for _, x := range inner {
		if x.EventIndex >= solanaInnerEventBase {
			if x.AssetContract != "Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB" {
				t.Fatalf("inner asset = %s", x.AssetContract)
			}
			seenIdx[x.EventIndex] = x.AmountRaw
		}
	}
	wantInner := map[int]string{1201: "2926569574", 1205: "533551051"}
	for idx, want := range wantInner {
		got, ok := seenIdx[idx]
		if !ok {
			t.Fatalf("inner event index %d missing; got %v", idx, inner)
		}
		if got.Cmp(mustDecimal(t, want)) != 0 {
			t.Fatalf("inner event %d amount = %s, want %s", idx, got.String(), want)
		}
	}
	if len(seenIdx) != len(wantInner) {
		t.Fatalf("expected exactly %d inner USDT events, got %v", len(wantInner), inner)
	}
}

// TestGC320S05_SolanaNegatives: wrong genesis, failed tx, non-finalized,
// wrong mint, same-balance-delta non-instruction cannot be observed.
func TestGC320S05_SolanaNegatives(t *testing.T) {
	ctx := context.Background()
	_, _, sig1, _ := loadSolanaFixture(t, "solana-fixtures.json")

	// wrong genesis -> cluster mismatch
	srv := newFakeSolana(t, "solana-fixtures.json", func(p map[string]any) {
		p["genesis"] = "4uhcVJyU9pJkvQyS88uRDiswHXSCkY3zQawwpjk2NsNY"
	})
	_, err := NewSolanaAdapter(&RPCClient{URL: srv.URL}).VerifyTransaction(ctx, sig1, SourceManualTx)
	srv.Close()
	if !isReject(err, "solana_cluster_mismatch") {
		t.Fatalf("wrong genesis must reject, got %v", err)
	}

	// failed transaction (meta.err non-null)
	srv = newFakeSolana(t, "solana-fixtures.json", func(p map[string]any) {
		p["metaErr"] = map[string]any{"InstructionError": []any{0, "Custom"}}
	})
	_, err = NewSolanaAdapter(&RPCClient{URL: srv.URL}).VerifyTransaction(ctx, sig1, SourceManualTx)
	srv.Close()
	if !isReject(err, "solana_tx_failed") {
		t.Fatalf("failed tx must reject, got %v", err)
	}

	// not finalized: status confirmed instead of finalized
	srv = newFakeSolana(t, "solana-fixtures.json", func(p map[string]any) {
		p["status"] = "confirmed"
	})
	obs, err := NewSolanaAdapter(&RPCClient{URL: srv.URL}).VerifyTransaction(ctx, sig1, SourceManualTx)
	srv.Close()
	if err != nil {
		t.Fatalf("confirmed tx should verify pending: %v", err)
	}
	if len(obs) == 0 || obs[0].Finality != FinalityPending {
		t.Fatalf("confirmed status must stay pending, got %+v", obs)
	}

	// slot above finalized slot -> canonical block gate must reject; the
	// fixture's tx slot (485180074) sits above the lowered finalized slot.
	srv = newFakeSolana(t, "solana-fixtures.json", func(p map[string]any) {
		p["finalizedSlot"] = 485180000
	})
	_, err = NewSolanaAdapter(&RPCClient{URL: srv.URL}).VerifyTransaction(ctx, sig1, SourceManualTx)
	srv.Close()
	if !isReject(err, "solana_not_finalized") {
		t.Fatalf("slot above the finalized slot must reject with solana_not_finalized, got %v", err)
	}

	// wrong mint in destination balance table -> no USDT transfer
	srv = newFakeSolana(t, "solana-fixtures.json", func(p map[string]any) {
		p["mintOverride"] = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
	})
	_, err = NewSolanaAdapter(&RPCClient{URL: srv.URL}).VerifyTransaction(ctx, sig1, SourceManualTx)
	srv.Close()
	if !isReject(err, "solana_no_usdt_transfer") {
		t.Fatalf("wrong mint must reject, got %v", err)
	}

	// 64-byte signature validation
	_, err = NewSolanaAdapter(&RPCClient{URL: "http://127.0.0.1:1"}).VerifyTransaction(ctx, "not-a-signature", SourceManualTx)
	if !isReject(err, "solana_signature_invalid") {
		t.Fatalf("bad signature must reject, got %v", err)
	}
}

// TestGC320S06_MatchExactness covers exact/under/over/missing/cancelled/
// unknown-attribution and duplicate-event conflicts in minimal units.
func TestGC320S06_MatchExactness(t *testing.T) {
	now := time.Unix(1798067700, 0).UTC()
	created := now.Add(-2 * time.Minute)
	deadline := now.Add(28 * time.Minute)
	expected := big.NewInt(10000100) // 10.0001 at 6 decimals
	base := func() MatchInput {
		return MatchInput{
			OrderID: "o1", NetworkKey: "polygon", ChainIdentity: "evm:137",
			AssetContract: "0xc2132d05d31c914a87c6611c10748aeb04b58e8f", AssetDecimals: 6,
			PayToAddress: "0xAbCd000000000000000000000000000000000001", ExpectedAmountRaw: expected,
			OrderCreatedAt: created, PaysUntil: deadline, Now: now, Payable: true,
		}
	}
	obsAt := func(amount *big.Int, t time.Time) Observation {
		return Observation{
			ChainIdentity: "evm:137", NetworkKey: "polygon", TxHash: "0x" + strings.Repeat("a", 64),
			EventIndex: 1, BlockNumber: 100, BlockHash: "0x" + strings.Repeat("b", 64), BlockTime: t,
			FromAddress:   "0x1111111111111111111111111111111111111111",
			ToAddress:     "0xabcd000000000000000000000000000000000001",
			AssetContract: "0xc2132d05d31c914a87c6611c10748aeb04b58e8f", AssetDecimals: 6,
			AmountRaw: amount, Finality: FinalityFinal,
		}
	}

	// exact + final -> unique
	in := base()
	in.Observations = []Observation{obsAt(big.NewInt(10000100), now)}
	res := MatchOrder(in)
	if res.Status != MatchUnique || res.Reason != ReasonMatched || res.Matched == nil {
		t.Fatalf("exact match failed: %+v", res)
	}

	// one minimal unit short -> under_amount conflict
	in = base()
	in.Observations = []Observation{obsAt(big.NewInt(10000099), now)}
	res = MatchOrder(in)
	if res.Status != MatchConflict || res.Reason != ReasonUnderAmount {
		t.Fatalf("short by 1 must be under_amount, got %s/%s", res.Status, res.Reason)
	}

	// one minimal unit over -> over_amount conflict
	in = base()
	in.Observations = []Observation{obsAt(big.NewInt(10000101), now)}
	res = MatchOrder(in)
	if res.Status != MatchConflict || res.Reason != ReasonOverAmount {
		t.Fatalf("over by 1 must be over_amount, got %s/%s", res.Status, res.Reason)
	}

	// no transfer -> waiting
	in = base()
	res = MatchOrder(in)
	if res.Status != MatchWaiting || res.Reason != ReasonNoTransfer {
		t.Fatalf("no transfer must be waiting, got %s/%s", res.Status, res.Reason)
	}

	// candidate not final -> waiting awaiting_finality
	in = base()
	pendingObs := obsAt(big.NewInt(10000100), now)
	pendingObs.Finality = FinalityPending
	in.Observations = []Observation{pendingObs}
	res = MatchOrder(in)
	if res.Status != MatchWaiting || res.Reason != ReasonAwaitingFinality {
		t.Fatalf("pending must be awaiting_finality, got %s/%s", res.Status, res.Reason)
	}

	// cancelled / expired order -> conflict, never auto-credit
	for _, reason := range []string{ReasonOrderCancelled, ReasonOrderExpired} {
		in = base()
		in.Payable = false
		in.CancelReason = reason
		in.Observations = []Observation{obsAt(big.NewInt(10000100), now)}
		res = MatchOrder(in)
		if res.Status != MatchConflict || res.Reason != reason {
			t.Fatalf("%s must be conflict/%s, got %s/%s", reason, reason, res.Status, res.Reason)
		}
	}

	// already claimed event -> conflict
	in = base()
	o := obsAt(big.NewInt(10000100), now)
	in.Observations = []Observation{o}
	in.ClaimedEvents = map[EventKey]bool{o.Key(): true}
	res = MatchOrder(in)
	if res.Status != MatchConflict || res.Reason != ReasonAlreadyClaimed {
		t.Fatalf("claimed event must reject, got %s/%s", res.Status, res.Reason)
	}

	// transfer before order creation -> conflict; after deadline -> out_of_window
	in = base()
	in.Observations = []Observation{obsAt(big.NewInt(10000100), created.Add(-time.Second))}
	res = MatchOrder(in)
	if res.Status != MatchConflict || res.Reason != ReasonBeforeOrder {
		t.Fatalf("pre-order transfer must reject, got %s/%s", res.Status, res.Reason)
	}
	in = base()
	in.Observations = []Observation{obsAt(big.NewInt(10000100), deadline.Add(time.Second))}
	res = MatchOrder(in)
	if res.Status != MatchConflict || res.Reason != ReasonOutOfWindow {
		t.Fatalf("late transfer must reject out_of_window, got %s/%s", res.Status, res.Reason)
	}
	// In-window but late confirmation is still payable: window is on chain time.
	in = base()
	lateConfirm := obsAt(big.NewInt(10000100), deadline.Add(-time.Second))
	lateConfirm.Finality = FinalityPending
	in.Observations = []Observation{lateConfirm}
	res = MatchOrder(in)
	if res.Status != MatchWaiting || res.Reason != ReasonAwaitingFinality {
		t.Fatalf("in-window pending must wait, got %s/%s", res.Status, res.Reason)
	}

	// reorged observation must never match
	in = base()
	reorg := obsAt(big.NewInt(10000100), now)
	reorg.Finality = FinalityReorged
	in.Observations = []Observation{reorg}
	res = MatchOrder(in)
	if res.Status != MatchConflict || res.Reason != ReasonEventReorged {
		t.Fatalf("reorged must conflict, got %s/%s", res.Status, res.Reason)
	}

	// wrong recipient -> conflict wrong_recipient
	in = base()
	wrongTo := obsAt(big.NewInt(10000100), now)
	wrongTo.ToAddress = "0x9999999999999999999999999999999999999999"
	in.Observations = []Observation{wrongTo}
	res = MatchOrder(in)
	if res.Status != MatchConflict || res.Reason != ReasonWrongRecipient {
		t.Fatalf("wrong recipient must conflict, got %s/%s", res.Status, res.Reason)
	}

	// two exact events -> ambiguous conflict
	in = base()
	a := obsAt(big.NewInt(10000100), now)
	b := obsAt(big.NewInt(10000100), now.Add(time.Second))
	b.EventIndex = 2
	in.Observations = []Observation{a, b}
	res = MatchOrder(in)
	if res.Status != MatchConflict || res.Reason != ReasonAmbiguousEvents {
		t.Fatalf("two exact events must be ambiguous, got %s/%s", res.Status, res.Reason)
	}
}

// TestGC320S06_BatchAndUnowned: one event fitting two orders makes both
// conflict; transfers with no corresponding order remain unowned for review.
func TestGC320S06_BatchAndUnowned(t *testing.T) {
	now := time.Unix(1798067700, 0).UTC()
	amount := big.NewInt(10000200) // 10.0002
	event := Observation{
		ChainIdentity: "evm:137", NetworkKey: "polygon", TxHash: "0x" + strings.Repeat("c", 64),
		EventIndex: 1, BlockNumber: 100, BlockHash: "0x" + strings.Repeat("d", 64), BlockTime: now,
		ToAddress:     "0xabcd000000000000000000000000000000000001",
		AssetContract: "0xc2132d05d31c914a87c6611c10748aeb04b58e8f", AssetDecimals: 6,
		AmountRaw: amount, Finality: FinalityFinal,
	}
	mk := func(id string, exp *big.Int) MatchInput {
		return MatchInput{
			OrderID: id, NetworkKey: "polygon", ChainIdentity: "evm:137",
			AssetContract: event.AssetContract, AssetDecimals: 6,
			PayToAddress: event.ToAddress, ExpectedAmountRaw: exp,
			OrderCreatedAt: now.Add(-time.Minute), PaysUntil: now.Add(time.Hour),
			Now: now, Payable: true,
		}
	}
	// two identical-price orders (same exact amount) both see the same event
	inputs := []MatchInput{mk("a", amount), mk("b", amount)}
	results := BatchMatch(inputs, []Observation{event})
	for i, r := range results {
		if r.Status != MatchConflict || r.Reason != ReasonAmbiguousOrders {
			t.Fatalf("order %d must be ambiguous conflict, got %s/%s", i, r.Status, r.Reason)
		}
	}
	// distinct price -> only one order matches, the other stays waiting
	results = BatchMatch([]MatchInput{mk("a", amount), mk("b", big.NewInt(10000300))}, []Observation{event})
	if results[0].Status != MatchUnique || results[1].Status != MatchWaiting {
		t.Fatalf("distinct orders: a=%s/%s b=%s/%s", results[0].Status, results[0].Reason, results[1].Status, results[1].Reason)
	}
	// event with no order at all is unowned
	unowned := UnownedObservations(nil, []Observation{event}, nil)
	if len(unowned) != 1 {
		t.Fatalf("expected 1 unowned observation, got %d", len(unowned))
	}
}

// TestGC320S07_CoverageGap enforces that the production enabled/configured
// network set is fully covered by implemented adapters, with no gap.
func TestGC320S07_CoverageGap(t *testing.T) {
	// The five configured networks from the production survey (t_0aa6baa9)
	// plus the historically enabled plasma chain.
	configured := []string{"binance", "polygon", "ethereum", "tron", "solana", "plasma"}
	supported := SupportedNetworks()
	gap := CoverageGap(configured, supported)
	if len(gap) != 0 {
		t.Fatalf("coverage gap for configured networks: %v (supported=%v)", gap, supported)
	}
	for _, key := range configured {
		if !supported[key] {
			t.Fatalf("network %s not supported", key)
		}
	}
	// binance and bsc must not be two separate chains.
	p1, err := EVMProfile("binance")
	if err != nil {
		t.Fatalf("binance profile: %v", err)
	}
	p2, err := EVMProfile("bsc")
	if err != nil {
		t.Fatalf("bsc alias profile: %v", err)
	}
	if p1.NetworkKey != p2.NetworkKey || p1.ChainID != p2.ChainID || p1.Identity() != p2.Identity() {
		t.Fatalf("binance/bsc alias mismatch: %+v vs %+v", p1, p2)
	}
	// Each network must have its frozen chain identity and asset.
	for _, p := range AllProfiles() {
		if p.Identity() == "" || p.AssetContract == "" || p.AssetDecimals <= 0 {
			t.Fatalf("incomplete profile: %+v", p)
		}
		if !p.SupportsObservation() {
			t.Fatalf("profile %s not supported", p.NetworkKey)
		}
	}
	// Unknown network must error, not silently map to EVM.
	if _, err := EVMProfile("ton"); err == nil {
		t.Fatal("ton must not resolve as an EVM profile")
	}
	if _, err := AdapterFor("ton", nil); err == nil {
		t.Fatal("ton adapter must not exist in this version")
	}
}

// isReject reports whether err is a RejectionError with the given code.
func isReject(err error, code string) bool {
	var r *RejectionError
	if errors.As(err, &r) {
		return r.Code == code
	}
	return false
}

// --- fake Solana node ------------------------------------------------

func loadSolanaFixture(t *testing.T, name string) (map[string]json.RawMessage, string, string, string) {
	t.Helper()
	var all map[string]json.RawMessage
	if err := json.Unmarshal(loadFixture(t, name), &all); err != nil {
		t.Fatalf("decode %s: %v", name, err)
	}
	var f0, f1, fi struct {
		Signature string `json:"signature"`
	}
	_ = json.Unmarshal(all["solana-usdt-tx-0.json"], &f0)
	_ = json.Unmarshal(all["solana-usdt-tx-1.json"], &f1)
	_ = json.Unmarshal(all["solana-inner-tx.json"], &fi)
	if f0.Signature == "" || f1.Signature == "" || fi.Signature == "" {
		t.Fatalf("solana fixture missing signatures")
	}
	return all, f0.Signature, f1.Signature, fi.Signature
}

// newFakeSolana serves the three captured fixtures via JSON-RPC. The optional
// mutate callback overrides chosen fields for negative cases.
func newFakeSolana(t *testing.T, fixtureName string, mutate func(p map[string]any)) *httptest.Server {
	t.Helper()
	var all map[string]json.RawMessage
	if err := json.Unmarshal(loadFixture(t, fixtureName), &all); err != nil {
		t.Fatalf("decode %s: %v", fixtureName, err)
	}
	type solFixture struct {
		Signature            string          `json:"signature"`
		GetTransaction       json.RawMessage `json:"getTransaction"`
		GetBlock             json.RawMessage `json:"getBlock"`
		GetSignatureStatuses json.RawMessage `json:"getSignatureStatuses"`
	}
	bySig := map[string]solFixture{}
	for _, key := range []string{"solana-usdt-tx-0.json", "solana-usdt-tx-1.json", "solana-inner-tx.json"} {
		var f solFixture
		if err := json.Unmarshal(all[key], &f); err != nil {
			t.Fatalf("decode %s: %v", key, err)
		}
		bySig[f.Signature] = f
	}
	var meta struct {
		Genesis       string `json:"genesis"`
		FinalizedSlot uint64 `json:"finalizedSlot"`
	}
	_ = json.Unmarshal(all["_meta"], &meta)

	// Signatures recorded by getSignaturesForAddress for the scanned owner.
	var sigsFor struct {
		Owner  string `json:"owner"`
		Result []struct {
			Signature string `json:"signature"`
		} `json:"result"`
	}
	var sigList []string
	if raw, ok := all["_sigsForAddress"]; ok {
		if err := json.Unmarshal(raw, &sigsFor); err == nil {
			for _, s := range sigsFor.Result {
				sigList = append(sigList, s.Signature)
			}
		}
	}

	// slot -> blockhash for the three captured slots
	slotToBlock := map[uint64]string{}
	for _, f := range bySig {
		var gt struct {
			Slot      uint64 `json:"slot"`
			BlockTime int64  `json:"blockTime"`
		}
		_ = json.Unmarshal(f.GetTransaction, &gt)
		var blk struct {
			Blockhash string `json:"blockhash"`
			BlockTime int64  `json:"blockTime"`
		}
		_ = json.Unmarshal(f.GetBlock, &blk)
		slotToBlock[gt.Slot] = blk.Blockhash
	}

	params := map[string]any{"genesis": meta.Genesis, "finalizedSlot": meta.FinalizedSlot}
	if mutate != nil {
		mutate(params)
	}
	genesis, _ := params["genesis"].(string)
	finalizedSlot, _ := params["finalizedSlot"].(uint64)
	if f, ok := params["finalizedSlot"].(int); ok {
		finalizedSlot = uint64(f)
	}

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			reply(genesis)
		case "getSlot":
			reply(finalizedSlot)
		case "getTransaction":
			var sig string
			_ = json.Unmarshal(req.Params[0], &sig)
			f, ok := bySig[sig]
			if !ok {
				reply(nil)
				return
			}
			raw := f.GetTransaction
			if m, ok := params["metaErr"]; ok && m != nil {
				raw = patchJSONField(raw, "meta.err", m)
			}
			if m, ok := params["mintOverride"]; ok && m != nil {
				// replace USDT mint with the override everywhere in the tx JSON
				raw = []byte(strings.ReplaceAll(string(raw), "Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB", m.(string)))
			}
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":` + string(raw) + `}`))
		case "getSignatureStatuses":
			var sigs []string
			_ = json.Unmarshal(req.Params[0], &sigs)
			status := "finalized"
			if v, ok := params["status"].(string); ok {
				status = v
			}
			values := make([]any, 0, len(sigs))
			for _, sig := range sigs {
				f, ok := bySig[sig]
				if !ok {
					values = append(values, nil)
					continue
				}
				// The captured record is the full {context,value} envelope;
				// only its first value entry belongs to this signature.
				var env struct {
					Value []json.RawMessage `json:"value"`
				}
				if err := json.Unmarshal(f.GetSignatureStatuses, &env); err != nil || len(env.Value) == 0 {
					values = append(values, nil)
					continue
				}
				var entry map[string]any
				if err := json.Unmarshal(env.Value[0], &entry); err != nil {
					values = append(values, nil)
					continue
				}
				if status != "finalized" {
					entry["confirmationStatus"] = status
				}
				values = append(values, entry)
			}
			reply(map[string]any{"context": map[string]any{"slot": finalizedSlot}, "value": values})
		case "getSignaturesForAddress":
			var owner string
			if len(req.Params) > 0 {
				_ = json.Unmarshal(req.Params[0], &owner)
			}
			_ = owner
			var sigs []string
			if v, ok := params["sigsForAddress"]; ok {
				sigs, _ = v.([]string)
			} else {
				sigs = sigList
			}
			out := []any{}
			for _, sig := range sigs {
				if f, has := bySig[sig]; has {
					var gt struct {
						Slot int64 `json:"slot"`
					}
					_ = json.Unmarshal(f.GetTransaction, &gt)
					out = append(out, map[string]any{"signature": sig, "slot": gt.Slot, "err": nil, "confirmationStatus": "finalized"})
				}
			}
			reply(out)
		case "getBlock":
			var slot uint64
			_ = json.Unmarshal(req.Params[0], &slot)
			hash, ok := slotToBlock[slot]
			if !ok {
				reply(nil)
				return
			}
			reply(map[string]any{"blockhash": hash, "blockTime": 1})
		default:
			reply(nil)
		}
	}))
}

// patchJSONField sets a nested field like "meta.err" in a JSON document.
func patchJSONField(raw []byte, path string, value any) []byte {
	parts := strings.Split(path, ".")
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return raw
	}
	cur := doc
	for i, p := range parts {
		if i == len(parts)-1 {
			cur[p] = value
			break
		}
		next, ok := cur[p].(map[string]any)
		if !ok {
			next = map[string]any{}
			cur[p] = next
		}
		cur = next
	}
	out, _ := json.Marshal(doc)
	return out
}

// TestGC320S03_TronScanSameEventKey exercises the TRON REST contract-event
// scan path: 24 Transfer events in block 89130762 are each re-verified by
// txinfo, and only the tx that really carries a USDT log survives, with an
// event key identical to the hash path.
func TestGC320S03_TronScanSameEventKey(t *testing.T) {
	txinfo := loadFixture(t, "tron-txinfo.json")
	block := loadFixture(t, "tron-block.json")
	solid := loadFixture(t, "tron-solid-block.json")
	genesis := loadFixture(t, "tron-genesis.json")
	events := loadFixture(t, "tron-events-scan.json")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			if !strings.Contains(r.URL.Path, "/v1/contracts/") || !strings.HasSuffix(r.URL.Path, "/events") {
				http.NotFound(w, r)
				return
			}
			// Only the first page is offered; the fixture has no fingerprint.
			_, _ = w.Write(events)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var params map[string]interface{}
		_ = json.Unmarshal(body, &params)
		raw := []byte("null")
		switch r.URL.Path {
		case "/wallet/getblockbynum":
			if n, _ := params["num"].(float64); n == 0 {
				raw = genesis
			} else {
				raw = block
			}
		case "/wallet/gettransactioninfobyid":
			raw = txinfo
		case "/walletsolidity/getblockbynum":
			raw = solid
		}
		_, _ = w.Write(raw)
	}))
	t.Cleanup(srv.Close)

	adapter := NewTronAdapter(&RPCClient{URL: srv.URL})
	scanned, err := adapter.ScanRange(context.Background(), 89130762, 89130762, nil)
	if err != nil {
		t.Fatalf("tron ScanRange: %v", err)
	}
	if len(scanned) == 0 {
		t.Fatalf("tron ScanRange returned no observations")
	}
	byHash, err := adapter.VerifyTransaction(context.Background(), "3249783ef77e4c9c244d2f23f21da863fd323e6ad8d7372e416494910677128e", SourceManualTx)
	if err != nil {
		t.Fatalf("tron VerifyTransaction: %v", err)
	}
	hashKeys := map[EventKey]bool{}
	for _, o := range byHash {
		hashKeys[o.Key()] = true
	}
	for _, o := range scanned {
		if o.Source != SourceScan {
			t.Fatalf("scan source = %q", o.Source)
		}
		if !hashKeys[o.Key()] {
			t.Fatalf("scan key %s absent from hash path", o.Key().String())
		}
	}
}

// TestGC320S05_SolanaScanAddress: a wallet owner marked for observation has no
// incoming signature in its own getSignaturesForAddress history (the captured
// fixtures only list the SENDER's history), and a node that reports no USDT
// token account for the owner must yield an empty scan rather than silently
// falling back to the owner's own signature list. The positive token-account
// path is covered by TestGC320S06_SolanaScanAddressTokenAccountPath against the
// real capture.
func TestGC320S05_SolanaScanAddress(t *testing.T) {
	owner := "3NThthj29z7HDmrws9bwykd7J4YUrR6fgYF1uUu1i7kg"
	_, sig0, sig1, _ := loadSolanaFixture(t, "solana-fixtures.json")
	_ = sig0
	// The harness still lists both fixtures for every address; the scan must
	// NOT consume that owner-level list because no USDT token account is
	// reported for the owner.
	srv := newFakeSolana(t, "solana-fixtures.json", func(p map[string]any) {
		p["sigsForAddress"] = []string{sig1}
	})
	defer srv.Close()
	adapter := NewSolanaAdapter(&RPCClient{URL: srv.URL})
	obs, err := adapter.ScanAddress(context.Background(), owner, 485180000)
	if err != nil {
		t.Fatalf("solana ScanAddress: %v", err)
	}
	if len(obs) != 0 {
		t.Fatalf("owner-level signature list must not be used as a transfer source, got %d observations", len(obs))
	}
	// Hash path still resolves the transfer through the instruction itself.
	byHash, err := adapter.VerifyTransaction(context.Background(), sig1, SourceManualTx)
	if err != nil {
		t.Fatalf("hash path for sig1: %v", err)
	}
	if len(byHash) != 1 || byHash[0].ToAddress != owner {
		t.Fatalf("hash path must resolve the real recipient %s, got %+v", owner, byHash)
	}
}

// TestGC320S02_FinalityPolicy pins the confirmation strategy: a finality tag
// (finalized, falling back to safe) must have reached the tx's block AND the
// head must be at least MinConfirmations past it. A node that supports neither
// tag never yields final; a node whose safe tag lags the block stays pending.
func TestGC320S02_FinalityPolicy(t *testing.T) {
	tx := "0x12fa34417f0cdda01534a81e19c8e4bdb603c4349808dca68f8de447fc4cd788"

	// (a) finalized unsupported, safe available and past the block -> final,
	// but only because the safe anchor is actually above the block.
	adapter, node, _ := newFakeEVM(t, "polygon", "polygon-chain.json")
	node.dropFinalized = true
	safeVal := node.finalized
	node.safe = &safeVal
	obs, err := adapter.VerifyTransaction(context.Background(), tx, SourceManualTx)
	if err != nil {
		t.Fatalf("safe fallback: %v", err)
	}
	if obs[0].Finality != FinalityFinal {
		t.Fatalf("safe anchor past block must be final, got %q", obs[0].Finality)
	}

	// (b) safe tag exists but lags the tx block -> pending, never final.
	adapter, node, _ = newFakeEVM(t, "polygon", "polygon-chain.json")
	node.dropFinalized = true
	lag := "0x5ef5c17" // block 99574696 is 0x5ef5c28; anchor one below
	node.safe = &lag
	obs, err = adapter.VerifyTransaction(context.Background(), tx, SourceManualTx)
	if err != nil {
		t.Fatalf("lagging safe anchor: %v", err)
	}
	if obs[0].Finality != FinalityPending {
		t.Fatalf("anchor below block must stay pending, got %q", obs[0].Finality)
	}

	// (c) anchor far past the block yet head too close: confirmations below
	// MinConfirmations keeps the observation pending.
	adapter, node, _ = newFakeEVM(t, "polygon", "polygon-chain.json")
	blockNum, _ := evmHexUint(node.blockHeader.Number)
	node.head = fmt.Sprintf("0x%x", blockNum+1) // less than MinConfirmations(3)
	obs, err = adapter.VerifyTransaction(context.Background(), tx, SourceManualTx)
	if err != nil {
		t.Fatalf("thin confirmations: %v", err)
	}
	if obs[0].Finality != FinalityPending || obs[0].Confirmations != 1 {
		t.Fatalf("thin confirmations must stay pending, got finality=%q confirmations=%d", obs[0].Finality, obs[0].Confirmations)
	}
}
