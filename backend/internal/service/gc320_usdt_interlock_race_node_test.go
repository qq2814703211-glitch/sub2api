//go:build integration

package service

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// gc320RaceNode is a minimal mutable EVM JSON-RPC node used by the interlock
// race: every registered tx hash answers with one USDT Transfer log whose
// amount and block time are set per iteration, so one node can serve many
// independently created native orders.
type gc320RaceNode struct {
	mu      sync.Mutex
	head    uint64
	final   uint64
	block   uint64
	hash    string
	btime   uint64
	amounts map[string]string
	btimes  map[string]uint64
}

func (n *gc320RaceNode) set(hash, amountHex string, blockTime uint64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	key := strings.ToLower(hash)
	n.amounts[key] = amountHex
	n.btimes[key] = blockTime
}

func (n *gc320RaceNode) server(t *testing.T) *httptest.Server {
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
		n.mu.Lock()
		defer n.mu.Unlock()
		switch req.Method {
		case "eth_chainId":
			write("0x38")
		case "eth_blockNumber":
			write(gc320Hex(n.head))
		case "eth_getTransactionReceipt":
			var params []string
			_ = json.Unmarshal(req.Params, &params)
			if len(params) == 0 {
				write(nil)
				return
			}
			key := strings.ToLower(params[0])
			amt, ok := n.amounts[key]
			if !ok {
				write(nil)
				return
			}
			write(map[string]any{
				"transactionHash": key,
				"blockNumber":     gc320Hex(n.block),
				"blockHash":       n.hash,
				"status":          "0x1",
				"logs": []map[string]any{{
					"address":         "0x55d398326f99059ff775485246999027b3197955",
					"topics":          []string{gc320TransferTopic, gc320PadTopic("0x3333333333333333333333333333333333333333"), gc320PadTopic(gc320BinanceAddress)},
					"data":            amt,
					"blockNumber":     gc320Hex(n.block),
					"blockHash":       n.hash,
					"transactionHash": key,
					"logIndex":        "0x1",
					"removed":         false,
				}},
			})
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
				write(map[string]string{"number": gc320Hex(n.final), "hash": "0x" + strings.Repeat("f", 64), "timestamp": gc320Hex(n.btime)})
			case "safe":
				fail(-32000, "safe block not found")
			default:
				write(map[string]string{"number": gc320Hex(n.block), "hash": n.hash, "timestamp": gc320Hex(n.btime)})
			}
		case "eth_getLogs":
			write([]any{})
		default:
			fail(-32601, "method not found")
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}
