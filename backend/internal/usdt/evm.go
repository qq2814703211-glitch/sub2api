package usdt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"
)

// EVM Transfer(address,address,uint256) topic0.
const evmTransferTopic = "0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef"

// EVM chain profiles observed in production (binance=BNB Smart Chain 56,
// polygon=137, ethereum=1, plasma=9745). "binance" and "bsc" are one chain.
var evmProfiles = map[string]ChainProfile{
	"binance": {
		NetworkKey:       "binance",
		Kind:             KindEVM,
		ChainID:          "56",
		AssetContract:    "0x55d398326f99059ff775485246999027b3197955",
		AssetDecimals:    18,
		MinConfirmations: 3,
		Aliases:          []string{"bsc", "bnb", "bep20"},
	},
	"polygon": {
		NetworkKey:       "polygon",
		Kind:             KindEVM,
		ChainID:          "137",
		AssetContract:    "0xc2132d05d31c914a87c6611c10748aeb04b58e8f",
		AssetDecimals:    6,
		MinConfirmations: 3,
		Aliases:          []string{"polygon-pos", "matic", "pos"},
	},
	"ethereum": {
		NetworkKey:       "ethereum",
		Kind:             KindEVM,
		ChainID:          "1",
		AssetContract:    "0xdac17f958d2ee523a2206206994597c13d831ec7",
		AssetDecimals:    6,
		MinConfirmations: 3,
		Aliases:          []string{"eth", "erc20", "mainnet"},
	},
	"plasma": {
		NetworkKey:       "plasma",
		Kind:             KindEVM,
		ChainID:          "9745",
		AssetContract:    "0xb8ce59fc3717ada4c02eadf9682a9e934f625ebb",
		AssetDecimals:    6,
		MinConfirmations: 1,
		Aliases:          []string{"plasma-mainnet"},
	},
}

// EVMProfile returns the frozen profile for a site key or alias.
func EVMProfile(raw string) (ChainProfile, error) {
	label := strings.ToLower(strings.TrimSpace(raw))
	for _, p := range evmProfiles {
		if p.NetworkKey == label {
			return p, nil
		}
		for _, a := range p.Aliases {
			if a == label {
				return p, nil
			}
		}
	}
	return ChainProfile{}, fmt.Errorf("usdt evm: unknown network %q", raw)
}

// EVMAdapter reads one EVM chain. One adapter instance is bound to one chain
// identity; it refuses to serve a node whose eth_chainId differs.
type EVMAdapter struct {
	profile ChainProfile
	rpc     *RPCClient
	// PageBlocks is the max inclusive block span per eth_getLogs call.
	PageBlocks uint64
	// MaxLogsPerPage rejects a page that looks truncated by a node cap.
	MaxLogsPerPage int
	// scanGaps collects candidate transfers the scan could not yet decide
	// (pending receipt, non-canonical block): the window must be retried.
	scanGaps []ScanGap
}

// NewEVMAdapter builds an adapter for a known EVM network.
func NewEVMAdapter(network string, rpc *RPCClient) (*EVMAdapter, error) {
	profile, err := EVMProfile(network)
	if err != nil {
		return nil, err
	}
	return &EVMAdapter{profile: profile, rpc: rpc, PageBlocks: 50, MaxLogsPerPage: 4000}, nil
}

// Profile returns the frozen chain/asset profile.
func (a *EVMAdapter) Profile() ChainProfile { return a.profile }

// VerifyChain checks eth_chainId matches the bound profile chain id.
func (a *EVMAdapter) VerifyChain(ctx context.Context) error {
	var raw string
	if err := a.rpc.Call(ctx, "eth_chainId", nil, &raw); err != nil {
		return err
	}
	got, err := evmHexUint(raw)
	if err != nil {
		return Reject("evm_chain_id_invalid", "eth_chainId answered %q", raw)
	}
	want, err := parseUint(a.profile.ChainID)
	if err != nil {
		return err
	}
	if got != want {
		return Reject("evm_chain_mismatch", "node chain id %d != configured %d for %s", got, want, a.profile.NetworkKey)
	}
	return nil
}

// evmReceipt is the subset of eth_getTransactionReceipt this adapter needs.
type evmReceipt struct {
	TransactionHash string   `json:"transactionHash"`
	BlockNumber     string   `json:"blockNumber"`
	BlockHash       string   `json:"blockHash"`
	Status          string   `json:"status"`
	Logs            []evmLog `json:"logs"`
}

type evmLog struct {
	Address     string   `json:"address"`
	Topics      []string `json:"topics"`
	Data        string   `json:"data"`
	BlockNumber string   `json:"blockNumber"`
	BlockHash   string   `json:"blockHash"`
	TxHash      string   `json:"transactionHash"`
	LogIndex    string   `json:"logIndex"`
	Removed     bool     `json:"removed"`
}

type evmBlockHeader struct {
	Number    string `json:"number"`
	Hash      string `json:"hash"`
	Timestamp string `json:"timestamp"`
}

// VerifyTransaction reads the receipt for txHash, verifies chain-bound
// identity, execution success, canonical block (header hash equals receipt
// block hash) and finality, then extracts every qualifying USDT Transfer log.
func (a *EVMAdapter) VerifyTransaction(ctx context.Context, txHash string, source ObservationSource) ([]Observation, error) {
	tx, err := evmNormalizeTxHash(txHash)
	if err != nil {
		return nil, err
	}
	if err := a.VerifyChain(ctx); err != nil {
		return nil, err
	}
	var receipt evmReceipt
	if err := a.rpc.Call(ctx, "eth_getTransactionReceipt", []any{tx}, &receipt); err != nil {
		return nil, err
	}
	if receipt.TransactionHash == "" {
		return nil, Reject("evm_tx_pending", "receipt not available yet for %s", tx)
	}
	return a.verifyReceipt(ctx, receipt, tx, source)
}

func (a *EVMAdapter) verifyReceipt(ctx context.Context, receipt evmReceipt, wantTx string, source ObservationSource) ([]Observation, error) {
	if !strings.EqualFold(receipt.TransactionHash, wantTx) {
		return nil, Reject("evm_receipt_tx_mismatch", "receipt tx %s != requested %s", receipt.TransactionHash, wantTx)
	}
	status, err := evmHexUint(receipt.Status)
	if err != nil {
		return nil, Reject("evm_receipt_status_invalid", "status %q", receipt.Status)
	}
	if status != 1 {
		return nil, Reject("evm_tx_reverted", "transaction %s execution status %d", wantTx, status)
	}
	blockNum, err := evmHexUint(receipt.BlockNumber)
	if err != nil {
		return nil, Reject("evm_receipt_block_invalid", "blockNumber %q", receipt.BlockNumber)
	}
	if !evmValidHash(receipt.BlockHash) {
		return nil, Reject("evm_receipt_block_hash_invalid", "blockHash %q", receipt.BlockHash)
	}

	// Canonical block: the header fetched by number must carry the same hash
	// the receipt claims. A reorged/out-of-canonical receipt fails here.
	var header evmBlockHeader
	if err := a.rpc.Call(ctx, "eth_getBlockByNumber", []any{fmt.Sprintf("0x%x", blockNum), false}, &header); err != nil {
		return nil, fmt.Errorf("usdt evm canonical block: %w", err)
	}
	if header.Hash == "" {
		return nil, Reject("evm_canonical_block_missing", "block %d header not found", blockNum)
	}
	if !strings.EqualFold(header.Hash, receipt.BlockHash) {
		return nil, Reject("evm_non_canonical_block", "receipt block %d hash %s is not canonical %s", blockNum, receipt.BlockHash, header.Hash)
	}
	tsSec, err := evmHexUint(header.Timestamp)
	if err != nil {
		return nil, Reject("evm_block_timestamp_invalid", "timestamp %q", header.Timestamp)
	}
	blockTime := time.Unix(int64(tsSec), 0).UTC()

	// Finality: finalized tag (strongest) then safe; absent tag means pending.
	finalAnchor, anchorTag, err := a.finalizedHeight(ctx)
	if err != nil {
		return nil, err
	}
	var head uint64
	if err := a.rpc.Call(ctx, "eth_blockNumber", nil, (*evmQuantity)(&head)); err != nil {
		// Some nodes answer a bare hex string; fall back to raw decoding.
		var raw string
		if err2 := a.rpc.Call(ctx, "eth_blockNumber", nil, &raw); err2 != nil {
			return nil, fmt.Errorf("usdt evm head: %w", err)
		}
		parsed, perr := evmHexUint(raw)
		if perr != nil {
			return nil, Reject("evm_head_invalid", "eth_blockNumber answered %q", raw)
		}
		head = parsed
	}
	confirmations := uint64(0)
	if head >= blockNum {
		confirmations = head - blockNum
	}
	finality := FinalityPending
	if anchorTag != "" && finalAnchor >= blockNum && confirmations >= a.profile.MinConfirmations {
		finality = FinalityFinal
	}

	var out []Observation
	for _, log := range receipt.Logs {
		obs, ok, reason := a.transferFromLog(log, receipt, blockNum, blockTime)
		if !ok {
			continue
		}
		_ = reason
		obs.Finality = finality
		obs.Confirmations = confirmations
		obs.Source = source
		out = append(out, obs)
	}
	if len(out) == 0 {
		return nil, Reject("evm_no_usdt_transfer", "transaction %s has no qualifying %s Transfer log", wantTx, a.profile.NetworkKey)
	}
	return out, nil
}

// transferFromLog accepts only a non-removed, chain-consistent ERC20 Transfer
// log emitted by the configured USDT contract with a positive 32-byte amount.
func (a *EVMAdapter) transferFromLog(log evmLog, receipt evmReceipt, blockNum uint64, blockTime time.Time) (Observation, bool, string) {
	if log.Removed {
		return Observation{}, false, "evm_log_removed"
	}
	if !strings.EqualFold(log.Address, a.profile.AssetContract) {
		return Observation{}, false, "evm_log_wrong_contract"
	}
	if len(log.Topics) != 3 || !strings.EqualFold(log.Topics[0], evmTransferTopic) {
		return Observation{}, false, "evm_log_not_transfer"
	}
	if !evmValidTopics32(log.Topics[1]) || !evmValidTopics32(log.Topics[2]) {
		return Observation{}, false, "evm_log_topic_shape"
	}
	if !strings.EqualFold(log.TxHash, receipt.TransactionHash) || !strings.EqualFold(log.BlockHash, receipt.BlockHash) {
		return Observation{}, false, "evm_log_identity_mismatch"
	}
	logBlock, err := evmHexUint(log.BlockNumber)
	if err != nil || logBlock != blockNum {
		return Observation{}, false, "evm_log_block_mismatch"
	}
	logIndex, err := evmHexUint(log.LogIndex)
	if err != nil {
		return Observation{}, false, "evm_log_index_invalid"
	}
	if !strings.HasPrefix(log.Data, "0x") || len(log.Data) != 66 || !obIsHexString(log.Data[2:]) {
		return Observation{}, false, "evm_log_data_shape"
	}
	amount, ok := new(big.Int).SetString(log.Data[2:], 16)
	if !ok || amount.Sign() <= 0 {
		return Observation{}, false, "evm_log_amount_nonpositive"
	}
	from := "0x" + strings.ToLower(log.Topics[1][len(log.Topics[1])-40:])
	to := "0x" + strings.ToLower(log.Topics[2][len(log.Topics[2])-40:])
	return Observation{
		ChainIdentity: a.profile.Identity(),
		NetworkKey:    a.profile.NetworkKey,
		TxHash:        strings.ToLower(receipt.TransactionHash),
		EventIndex:    int(logIndex),
		BlockNumber:   blockNum,
		BlockHash:     strings.ToLower(receipt.BlockHash),
		BlockTime:     blockTime,
		FromAddress:   from,
		ToAddress:     to,
		AssetContract: a.profile.AssetContract,
		AssetDecimals: a.profile.AssetDecimals,
		AmountRaw:     amount,
	}, true, ""
}

// finalizedHeight resolves the finality anchor: "finalized" first, then
// "safe"; an unavailable finality tag is not an implicit approval and yields
// an empty anchor so observations stay pending.
func (a *EVMAdapter) finalizedHeight(ctx context.Context) (uint64, string, error) {
	for _, tag := range []string{"finalized", "safe"} {
		var header evmBlockHeader
		err := a.rpc.Call(ctx, "eth_getBlockByNumber", []any{tag, false}, &header)
		if err == nil && header.Number != "" {
			n, perr := evmHexUint(header.Number)
			if perr == nil {
				return n, tag, nil
			}
		}
		// Missing tag (not-found method error or null result) is not fatal:
		// the observation simply stays pending until the chain exposes one.
		if err == nil {
			continue
		}
		var m *RPCMethodError
		if errors.As(err, &m) {
			continue
		}
		return 0, "", fmt.Errorf("usdt evm finality tag %s: %w", tag, err)
	}
	return 0, "", nil
}

// evmLogFilter is the eth_getLogs payload for one block range.
type evmLogFilter struct {
	FromBlock string `json:"fromBlock"`
	ToBlock   string `json:"toBlock"`
	Address   string `json:"address"`
	Topics    []any  `json:"topics"`
}

// ScanRange pages eth_getLogs across [fromBlock,toBlock], then verifies each
// hit transaction through the same receipt path used by hash verification so
// the EventKeys are identical. A page reaching MaxLogsPerPage is treated as a
// possible silent truncation and the range is split.
func (a *EVMAdapter) ScanRange(ctx context.Context, fromBlock, toBlock uint64, watch []string) ([]Observation, error) {
	return a.scanLogs(ctx, fromBlock, toBlock, watch, false)
}

// ScanFinalizedRange treats inconsistent or incomplete log pages as gaps.
func (a *EVMAdapter) ScanFinalizedRange(ctx context.Context, fromBlock, toBlock uint64, watch []string) ([]Observation, error) {
	return a.scanLogs(ctx, fromBlock, toBlock, watch, true)
}

func (a *EVMAdapter) scanLogs(ctx context.Context, fromBlock, toBlock uint64, watch []string, finalized bool) ([]Observation, error) {
	if fromBlock > toBlock {
		return nil, nil
	}
	if err := a.VerifyChain(ctx); err != nil {
		return nil, err
	}
	page := a.PageBlocks
	if page == 0 {
		page = 50
	}
	maxLogs := a.MaxLogsPerPage
	if maxLogs <= 0 {
		maxLogs = 4000
	}
	watchSet := make(map[string]struct{}, len(watch))
	var recipients []string
	for _, w := range watch {
		canon, err := evmCanonicalAddress(w)
		if err != nil {
			return nil, err
		}
		watchSet[canon] = struct{}{}
		recipients = append(recipients, "0x"+strings.Repeat("0", 24)+canon[2:])
	}
	seenTx := map[string]struct{}{}
	seenObs := map[EventKey]struct{}{}
	verified := map[EventKey]Observation{}
	var out []Observation
	for lo := fromBlock; lo <= toBlock; lo += page {
		hi := lo + page - 1
		if hi > toBlock {
			hi = toBlock
		}
		var logs []evmLog
		filter := evmLogFilter{
			FromBlock: fmt.Sprintf("0x%x", lo),
			ToBlock:   fmt.Sprintf("0x%x", hi),
			Address:   a.profile.AssetContract,
			Topics:    []any{evmTransferTopic},
		}
		if len(recipients) > 0 {
			filter.Topics = append(filter.Topics, nil, recipients)
		}
		if err := a.rpc.Call(ctx, "eth_getLogs", []any{filter}, &logs); err != nil {
			return nil, fmt.Errorf("usdt evm eth_getLogs %d-%d: %w", lo, hi, err)
		}
		if logs == nil {
			return nil, Reject("evm_logs_missing", "missing log page %d-%d", lo, hi)
		}
		if len(logs) >= maxLogs {
			return nil, Reject("evm_get_logs_truncation_guard", "eth_getLogs %d-%d returned %d logs >= guard %d", lo, hi, len(logs), maxLogs)
		}
		for _, log := range logs {
			if log.Removed || !evmValidHash(log.TxHash) {
				if finalized {
					return nil, Reject("evm_finalized_log_invalid", "invalid finalized log")
				}
				continue
			}
			txHash := strings.ToLower(log.TxHash)
			if _, done := seenTx[txHash]; done {
				if finalized && !a.matchesFinalizedLog(log, verified) {
					return nil, Reject("evm_finalized_receipt_mismatch", "log absent from canonical receipt")
				}
				continue
			}
			seenTx[txHash] = struct{}{}
			obsList, err := a.VerifyTransaction(ctx, txHash, SourceScan)
			if err != nil {
				// A log whose receipt has vanished or reverted must never be
				// promoted to an observation; keep scanning other logs. A
				// transient gap (pending receipt, non-canonical block) is
				// recorded so the window is retried rather than skipped.
				if !finalized && errors.Is(err, ErrObservationBreak) {
					recordScanGap(a, txHash, err)
					continue
				}
				return nil, err
			}
			if finalized {
				for _, obs := range obsList {
					verified[obs.Key()] = obs
				}
				if !a.matchesFinalizedLog(log, verified) {
					return nil, Reject("evm_finalized_receipt_mismatch", "log absent from canonical receipt")
				}
			}
			for _, obs := range obsList {
				// The watch list narrows what a scan records; an empty watch
				// list records every qualifying transfer in the range.
				if len(watchSet) > 0 {
					if _, ok := watchSet[obs.ToAddress]; !ok {
						continue
					}
				}
				key := obs.Key()
				if _, dup := seenObs[key]; dup {
					continue
				}
				seenObs[key] = struct{}{}
				out = append(out, obs)
			}
		}
	}
	return out, nil
}

// A transaction can contain many transfers. A valid receipt for its first
// index cannot prove the other entries in a finalized log page.
func (a *EVMAdapter) matchesFinalizedLog(log evmLog, verified map[EventKey]Observation) bool {
	index, err := evmHexUint(log.LogIndex)
	if err != nil {
		return false
	}
	o, ok := verified[EventKey{ChainIdentity: a.profile.Identity(), TxHash: strings.ToLower(log.TxHash), EventIndex: int(index)}]
	if !ok || o.Finality != FinalityFinal {
		return false
	}
	receipt := evmReceipt{TransactionHash: o.TxHash, BlockHash: o.BlockHash}
	listed, valid, _ := a.transferFromLog(log, receipt, o.BlockNumber, o.BlockTime)
	return valid && listed.FromAddress == o.FromAddress && listed.ToAddress == o.ToAddress && listed.AmountRaw.Cmp(o.AmountRaw) == 0
}

func evmNormalizeTxHash(raw string) (string, error) {
	h := strings.ToLower(strings.TrimSpace(raw))
	if !strings.HasPrefix(h, "0x") || len(h) != 66 || !obIsHexString(h[2:]) {
		return "", Reject("evm_tx_hash_invalid", "tx hash %q is not a 32-byte 0x hash", raw)
	}
	if strings.Trim(h[2:], "0") == "" {
		return "", Reject("evm_tx_hash_zero", "tx hash %q is all zeroes", raw)
	}
	return h, nil
}

func evmCanonicalAddress(raw string) (string, error) {
	a := strings.ToLower(strings.TrimSpace(raw))
	if !strings.HasPrefix(a, "0x") || len(a) != 42 || !obIsHexString(a[2:]) {
		return "", fmt.Errorf("usdt evm: %q is not an EVM address", raw)
	}
	return a, nil
}

func evmValidHash(value string) bool {
	return strings.HasPrefix(value, "0x") && len(value) == 66 && obIsHexString(value[2:]) && strings.Trim(value[2:], "0") != ""
}

func evmValidTopics32(value string) bool {
	return strings.HasPrefix(value, "0x") && len(value) == 66 && obIsHexString(value[2:])
}

func evmHexUint(value string) (uint64, error) {
	v := strings.TrimSpace(value)
	if !strings.HasPrefix(v, "0x") || len(v) <= 2 {
		return 0, errors.New("not a hex quantity")
	}
	return parseUintHex(v[2:])
}

// evmQuantity implements json.Unmarshaler for bare hex quantities.
type evmQuantity uint64

func (q *evmQuantity) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	v, err := evmHexUint(s)
	if err != nil {
		return err
	}
	*q = evmQuantity(v)
	return nil
}

func parseUint(s string) (uint64, error) {
	var v uint64
	if s == "" {
		return 0, errors.New("empty uint")
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("invalid uint %q", s)
		}
		v = v*10 + uint64(c-'0')
	}
	return v, nil
}

func parseUintHex(s string) (uint64, error) {
	if s == "" {
		return 0, errors.New("empty hex")
	}
	var v uint64
	for i := 0; i < len(s); i++ {
		c := s[i]
		var d byte
		switch {
		case c >= '0' && c <= '9':
			d = c - '0'
		case c >= 'a' && c <= 'f':
			d = c - 'a' + 10
		case c >= 'A' && c <= 'F':
			d = c - 'A' + 10
		default:
			return 0, fmt.Errorf("invalid hex %q", s)
		}
		v = v<<4 | uint64(d)
	}
	return v, nil
}
