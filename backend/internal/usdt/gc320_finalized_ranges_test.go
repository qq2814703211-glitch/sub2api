//go:build unit

package usdt

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestGC320S04TronFinalizedRangeCoverage(t *testing.T) {
	const height = 89130762
	genesis := json.RawMessage(loadFixture(t, "tron-genesis.json"))
	var block tronBlock
	if err := json.Unmarshal(loadFixture(t, "tron-block-89130762-full.json"), &block); err != nil {
		t.Fatal(err)
	}
	var fixtures struct {
		Txinfos map[string]tronTxInfo
	}
	if err := json.Unmarshal(loadFixture(t, "tron-txinfo-window.json"), &fixtures); err != nil {
		t.Fatal(err)
	}
	var receipt tronTxInfo
	var recipient string
	for _, r := range fixtures.Txinfos {
		for _, entry := range r.Log {
			if len(entry.Topics) == 3 && tronTopicHex(entry.Topics[0]) == strings.TrimPrefix(evmTransferTopic, "0x") {
				if address, err := tronAddressHex(entry.Address); err == nil && address == tronUSDTContractHex {
					receipt = r
					recipient, _ = tronTopicAddress(entry.Topics[2])
					break
				}
			}
		}
		if receipt.ID != "" {
			break
		}
	}
	if receipt.ID == "" || recipient == "" {
		t.Fatal("fixture does not carry a payable transfer")
	}
	var canonical []tronBlockTx
	for _, tx := range block.Transactions {
		if strings.EqualFold(tx.TxID, receipt.ID) {
			canonical = append(canonical, tx)
		}
	}
	if len(canonical) != 1 {
		t.Fatal("expected receipt transaction in canonical block fixture")
	}
	block.Transactions = canonical
	for _, mode := range []string{"event_and_empty_block", "missing_receipts", "missing_block"} {
		t.Run(mode, func(t *testing.T) {
			empty := block
			empty.BlockID = fmt.Sprintf("%064x", height+1)
			empty.BlockHeader.RawData.Number++
			empty.BlockHeader.RawData.Timestamp += 3000
			empty.BlockHeader.RawData.ParentHash = block.BlockID
			empty.Transactions = nil
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct{ Num uint64 }
				_ = json.NewDecoder(r.Body).Decode(&req)
				var result any
				switch r.URL.Path {
				case "/wallet/getblockbynum":
					result = genesis
				case "/walletsolidity/getnowblock":
					result = empty
				case "/walletsolidity/getblockbynum":
					if req.Num == height {
						result = block
					} else if mode != "missing_block" {
						result = empty
					}
				case "/walletsolidity/gettransactioninfobyblocknum":
					result = []tronTxInfo{}
					if req.Num == height && mode != "missing_receipts" {
						result = []tronTxInfo{receipt}
					}
				default:
					t.Errorf("unexpected RPC %q", r.URL.Path)
					http.NotFound(w, r)
					return
				}
				_ = json.NewEncoder(w).Encode(result)
			}))
			defer srv.Close()
			a := NewTronAdapter(&RPCClient{URL: srv.URL, HTTP: srv.Client()})
			obs, err := a.ScanFinalizedRange(context.Background(), height, height+1, []string{recipient})
			if mode != "event_and_empty_block" {
				if err == nil || len(obs) != 0 {
					t.Fatalf("incomplete window was accepted: obs=%d err=%v", len(obs), err)
				}
				return
			}
			if err != nil || len(obs) == 0 || obs[0].TxHash != receipt.ID || obs[0].Finality != FinalityFinal || obs[0].Confirmations != 2 {
				t.Fatalf("solid transfer missing: obs=%+v err=%v", obs, err)
			}
		})
	}
}

func TestGC320S05SolanaFinalizedRangeCoverage(t *testing.T) {
	var fixtures struct {
		Owner   string
		TxBySig map[string]struct{ GetTransaction solTxResponse }
	}
	if err := json.Unmarshal(loadFixture(t, "solana-paged.json"), &fixtures); err != nil {
		t.Fatal(err)
	}
	var tx solTxResponse
	adapter := NewSolanaAdapter(nil)
	for _, f := range fixtures.TxBySig {
		if f.GetTransaction.Meta == nil || len(f.GetTransaction.Transaction.Signatures) == 0 {
			continue
		}
		for _, obs := range adapter.solanaTransfers(f.GetTransaction, f.GetTransaction.Transaction.Signatures[0], "block", time.Time{}) {
			if obs.ToAddress == fixtures.Owner {
				tx = f.GetTransaction
				break
			}
		}
		if tx.Transaction.Signatures != nil {
			break
		}
	}
	if tx.BlockTime == nil {
		t.Fatal("fixture does not carry a watched transfer")
	}
	// The transfer predates the closure of its destination token account.
	// The historical block contains ownership evidence even when current discovery returns none.
	for _, mode := range []string{"closed_account_and_empty_block", "missed_middle_block", "missing_transactions", "skipped_empty_interval", "missing_trailing_block"} {
		t.Run(mode, func(t *testing.T) {
			start, end := tx.Slot, tx.Slot+2
			if mode == "skipped_empty_interval" || mode == "missing_trailing_block" {
				start = tx.Slot + 1
				end = tx.Slot + 1
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Method string
					Params []json.RawMessage
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				var result any
				switch req.Method {
				case "getGenesisHash":
					result = solanaMainnetGenesis
				case "getSlot":
					result = tx.Slot + 3
				case "getBlocks":
					result = []uint64{tx.Slot, tx.Slot + 2}
					if mode == "skipped_empty_interval" || mode == "missing_trailing_block" {
						result = []uint64{}
					}
				case "getBlocksWithLimit":
					result = []uint64{tx.Slot + 2}
				case "getBlock":
					var slot uint64
					_ = json.Unmarshal(req.Params[0], &slot)
					transactions := []solTxResponse{}
					parent := slot - 2
					if slot == tx.Slot {
						transactions = append(transactions, tx)
					} else if mode == "missed_middle_block" || mode == "missing_trailing_block" {
						parent++
					}
					block := solFinalizedBlock{Blockhash: "canonical-hash", ParentSlot: &parent,
						BlockTime: tx.BlockTime, Transactions: &transactions}
					if mode == "missing_transactions" {
						block.Transactions = nil
					}
					result = block
				case "getTokenAccountsByOwner":
					result = map[string]any{"value": []any{}}
				default:
					t.Errorf("unexpected RPC %q", req.Method)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": result})
			}))
			defer srv.Close()
			a := NewSolanaAdapter(&RPCClient{URL: srv.URL, HTTP: srv.Client()})
			obs, err := a.ScanFinalizedRange(context.Background(), start, end, []string{fixtures.Owner})
			switch mode {
			case "closed_account_and_empty_block":
				if err != nil || len(obs) == 0 || obs[0].TxHash != tx.Transaction.Signatures[0] || obs[0].Finality != FinalityFinal || obs[0].Confirmations != 4 {
					t.Fatalf("historical transfer missing: obs=%+v err=%v", obs, err)
				}
			case "skipped_empty_interval":
				if err != nil || len(obs) != 0 {
					t.Fatalf("proved skipped interval was not accepted: obs=%+v err=%v", obs, err)
				}
			default:
				if err == nil || len(obs) != 0 {
					t.Fatalf("incomplete window was accepted: obs=%d err=%v", len(obs), err)
				}
			}
		})
	}
}
