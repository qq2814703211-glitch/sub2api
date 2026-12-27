package usdt

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"
)

const (
	// tronUSDTContractHex is the 21-byte 41-prefixed payload of
	// TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t (TRON mainnet USDT).
	tronUSDTContractHex = "41a614f803b6fd780986a42c78ec9c7f77e6ded13c"
	// TRON mainnet genesis block id witness of the network identity.
	tronMainnetGenesis = "00000000000000001ebf88508a03865c71d452e25f4d51194196a1d22b6653dc"
)

// tronAddressHex normalises a TRON address (base58check T-address or 41-hex)
// to lowercase 41-prefixed hex. Two encodings of one address collapse to one.
func tronAddressHex(raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", errors.New("tron: empty address")
	}
	lower := strings.ToLower(value)
	if strings.HasPrefix(lower, "0x") {
		lower = lower[2:]
	}
	if len(lower) == 42 && strings.HasPrefix(lower, "41") && obIsHexString(lower) {
		return lower, nil
	}
	// TronGrid logs and event payloads carry the bare 20-byte address without
	// the 0x41 prefix; normalise it to the 21-byte form.
	if len(lower) == 40 && obIsHexString(lower) {
		return "41" + lower, nil
	}
	// Base58Check: payload is 21 bytes starting with 0x41.
	decoded, err := tronBase58CheckDecode(value)
	if err != nil {
		return "", fmt.Errorf("tron address %q: %w", raw, err)
	}
	if len(decoded) != 21 || decoded[0] != 0x41 {
		return "", fmt.Errorf("tron address %q is not a mainnet 41-prefixed address", raw)
	}
	return hex.EncodeToString(decoded), nil
}

// tronAddressBase58 converts a 21-byte hex payload back to the base58check
// T-address form for display.
func tronAddressBase58(hexPayload string) (string, error) {
	h, err := tronAddressHex(hexPayload)
	if err != nil {
		return "", err
	}
	raw, err := hex.DecodeString(h)
	if err != nil {
		return "", err
	}
	first := sha256.Sum256(raw)
	second := sha256.Sum256(first[:])
	return tronBase58Encode(append(raw, second[:4]...)), nil
}

const tronBase58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

func tronBase58CheckDecode(value string) ([]byte, error) {
	decoded, err := tronBase58Decode(value)
	if err != nil {
		return nil, err
	}
	if len(decoded) < 5 {
		return nil, errors.New("decoded too short")
	}
	payload := decoded[:len(decoded)-4]
	first := sha256.Sum256(payload)
	second := sha256.Sum256(first[:])
	if hex.EncodeToString(second[:4]) != hex.EncodeToString(decoded[len(decoded)-4:]) {
		return nil, errors.New("checksum mismatch")
	}
	return payload, nil
}

func tronBase58Decode(value string) ([]byte, error) {
	result := []byte{}
	for _, ch := range value {
		idx := strings.IndexRune(tronBase58Alphabet, ch)
		if idx < 0 {
			return nil, fmt.Errorf("invalid base58 character %q", ch)
		}
		carry := idx
		i := len(result) - 1
		for ; i >= 0; i-- {
			carry += int(result[i]) * 58
			result[i] = byte(carry & 0xff)
			carry >>= 8
		}
		for carry > 0 {
			result = append([]byte{byte(carry & 0xff)}, result...)
			carry >>= 8
		}
	}
	zeros := 0
	for zeros < len(value) && value[zeros] == '1' {
		zeros++
	}
	out := make([]byte, zeros+len(result))
	copy(out[zeros:], result)
	return out, nil
}

func tronBase58Encode(input []byte) string {
	x := new(big.Int).SetBytes(input)
	base := big.NewInt(58)
	var encoded []byte
	for x.Sign() > 0 {
		mod := new(big.Int)
		x.QuoRem(x, base, mod)
		encoded = append(encoded, tronBase58Alphabet[mod.Int64()])
	}
	// Leading zero bytes map to '1'.
	zeros := 0
	for zeros < len(input) && input[zeros] == 0 {
		zeros++
	}
	for i := 0; i < zeros; i++ {
		encoded = append(encoded, '1')
	}
	for i, j := 0, len(encoded)-1; i < j; i, j = i+1, j-1 {
		encoded[i], encoded[j] = encoded[j], encoded[i]
	}
	return string(encoded)
}

// tronTxInfo mirrors the subset of /wallet/gettransactioninfobyid used here.
type tronTxInfo struct {
	ID             string `json:"id"`
	BlockNumber    uint64 `json:"blockNumber"`
	BlockTimeStamp int64  `json:"blockTimeStamp"`
	Receipt        struct {
		Result string `json:"result"`
	} `json:"receipt"`
	Log []tronLog `json:"log"`
	// ContractResult[0] is the SELFDESTRUCT/DOOMED flag ("FAILURE" etc.) in
	// newer nodes; an empty/zero payload means success.
	ContractResult []string `json:"contractResult"`
	Result         string   `json:"result"` // "FAILED" when present
}

type tronLog struct {
	Address string   `json:"address"`
	Topics  []string `json:"topics"`
	Data    string   `json:"data"`
}

// tronBlock mirrors the subset of /wallet/getblockbynum used for canonicality.
type tronBlock struct {
	BlockID     string `json:"blockID"`
	BlockHeader struct {
		RawData struct {
			Number     uint64 `json:"number"`
			Timestamp  int64  `json:"timestamp"`
			ParentHash string `json:"parentHash"`
		} `json:"raw_data"`
	} `json:"block_header"`
	Transactions []tronBlockTx `json:"transactions"`
}

type tronBlockTx struct {
	TxID string `json:"txID"`
	Ret  []struct {
		ContractRet string `json:"contractRet"`
	} `json:"ret"`
	RawData struct {
		Contract []struct {
			Type      string `json:"type"`
			Parameter struct {
				Value struct {
					ContractAddress string `json:"contract_address"`
				} `json:"value"`
			} `json:"parameter"`
		} `json:"contract"`
	} `json:"raw_data"`
}

// tronEventAPI is one record from TronGrid v1 /contracts/{addr}/events.
type tronEventAPI struct {
	BlockNumber    uint64                 `json:"block_number"`
	BlockTimestamp int64                  `json:"block_timestamp"`
	TransactionID  string                 `json:"transaction_id"`
	EventIndex     int                    `json:"event_index"`
	EventName      string                 `json:"event_name"`
	ContractAddr   string                 `json:"contract_address"`
	Result         map[string]interface{} `json:"result"`
	Unconfirmed    bool                   `json:"_unconfirmed"`
}

// VerifyChain checks the node serves TRON mainnet: the genesis block id must
// equal the known mainnet genesis hash. (TRON has no EVM chain id.)
func (a *TronAdapter) VerifyChain(ctx context.Context) error {
	var block tronBlock
	if err := a.api.RESTPost(ctx, "/wallet/getblockbynum", map[string]any{"num": 0}, &block); err != nil {
		return fmt.Errorf("usdt tron genesis probe: %w", err)
	}
	if block.BlockID == "" {
		return Reject("tron_genesis_missing", "node returned no genesis block id")
	}
	if block.BlockID != tronMainnetGenesis {
		return Reject("tron_chain_mismatch", "node genesis %s != TRON mainnet genesis", block.BlockID)
	}
	return nil
}

// VerifyTransaction reads /wallet/gettransactioninfobyid for a TRON tx id,
// verifies execution success, canonical (solid) block inclusion and finality,
// then returns every USDT TRC20 Transfer log with its event index.
func (a *TronAdapter) VerifyTransaction(ctx context.Context, txHash string, source ObservationSource) ([]Observation, error) {
	txID, err := tronNormalizeTxID(txHash)
	if err != nil {
		return nil, err
	}
	if err := a.VerifyChain(ctx); err != nil {
		return nil, err
	}
	var info tronTxInfo
	if err := a.api.RESTPost(ctx, "/wallet/gettransactioninfobyid", map[string]any{"value": txID}, &info); err != nil {
		// A missing tx info is an empty object with no id on TronGrid.
		if isTronEmptyObject(err) {
			return nil, Reject("tron_tx_pending", "transaction info not available yet for %s", txID)
		}
		return nil, fmt.Errorf("usdt tron txinfo: %w", err)
	}
	if info.ID == "" {
		return nil, Reject("tron_tx_pending", "transaction info not available yet for %s", txID)
	}
	if strings.ToLower(info.ID) != txID {
		return nil, Reject("tron_txinfo_mismatch", "txinfo id %s != requested %s", info.ID, txID)
	}
	if info.Result == "FAILED" || (info.Receipt.Result != "" && info.Receipt.Result != "SUCCESS") {
		return nil, Reject("tron_tx_failed", "transaction %s receipt result %q", txID, info.Receipt.Result)
	}
	// Canonical block from the full node: its identity is the reference the
	// solid node must agree with, and the tx must actually be listed in it.
	// A tx that the canonical block does not contain is an orphan (reorged
	// away) and is never promoted to final, no matter what the solid node
	// reports at the same height.
	var block tronBlock
	if err := a.api.RESTPost(ctx, "/wallet/getblockbynum", map[string]any{"num": info.BlockNumber}, &block); err != nil {
		return nil, fmt.Errorf("usdt tron canonical block: %w", err)
	}
	if block.BlockID == "" || block.BlockHeader.RawData.Number != info.BlockNumber {
		return nil, Reject("tron_canonical_block_missing", "block %d not found", info.BlockNumber)
	}
	txRet, inCanonical := tronBlockFindTx(block, txID)
	if !inCanonical {
		return nil, Reject("tron_tx_not_in_canonical_block",
			"transaction %s is not listed in canonical block %d (%s)", txID, info.BlockNumber, block.BlockID)
	}
	if txRet != "" && txRet != "SUCCESS" {
		return nil, Reject("tron_tx_failed", "transaction %s block contractRet %q", txID, txRet)
	}
	// SOLIDIFIED inclusion requires the solid node to have solidified the
	// SAME block: equal blockID at the same height. A solid block at that
	// height carrying a different blockID is a competing branch, so the tx
	// stays pending. When the solid block also lists transactions, the tx
	// must be among them.
	finality := FinalityPending
	var solidAtTx tronBlock
	if err := a.api.RESTPost(ctx, "/walletsolidity/getblockbynum", map[string]any{"num": info.BlockNumber}, &solidAtTx); err == nil &&
		solidAtTx.BlockID != "" &&
		solidAtTx.BlockHeader.RawData.Number == info.BlockNumber &&
		strings.EqualFold(solidAtTx.BlockID, block.BlockID) {
		if _, solidHasTx := tronBlockFindTx(solidAtTx, txID); solidHasTx || len(solidAtTx.Transactions) == 0 {
			finality = FinalityFinal
		}
	}
	// Canonical block time is authoritative; the txinfo timestamp is the
	// same value on TronGrid but is only a fallback.
	blockTime := time.UnixMilli(block.BlockHeader.RawData.Timestamp).UTC()
	if block.BlockHeader.RawData.Timestamp == 0 && info.BlockTimeStamp > 0 {
		blockTime = time.UnixMilli(info.BlockTimeStamp).UTC()
	}
	out, err := a.transfersFromLogs(info.Log, txID, info.BlockNumber, block.BlockID, blockTime)
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, Reject("tron_no_usdt_transfer", "transaction %s has no %s Transfer log", txID, tronUSDTContractHex)
	}
	var confirmations uint64
	if finality == FinalityFinal {
		confirmations = 1
		var solidHead tronBlock
		if err := a.api.RESTPost(ctx, "/walletsolidity/getnowblock", map[string]any{}, &solidHead); err == nil &&
			solidHead.BlockID != "" && solidHead.BlockHeader.RawData.Number >= info.BlockNumber {
			confirmations = solidHead.BlockHeader.RawData.Number - info.BlockNumber + 1
		}
	}
	for i := range out {
		out[i].Finality = finality
		out[i].Source = source
		out[i].Confirmations = confirmations
	}
	return out, nil
}

// tronTopicHex normalises a TRON log topic (0x-prefixed hex or bare hex).
func tronTopicHex(topic string) string {
	return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(topic), "0x"))
}

func (a *TronAdapter) transfersFromLogs(logs []tronLog, txID string, blockNum uint64, blockID string, blockTime time.Time) ([]Observation, error) {
	var out []Observation
	for i, log := range logs {
		addr, err := tronAddressHex(log.Address)
		if err != nil || addr != tronUSDTContractHex {
			continue
		}
		if len(log.Topics) != 3 || tronTopicHex(log.Topics[0]) != strings.TrimPrefix(evmTransferTopic, "0x") {
			continue
		}
		from, err1 := tronTopicAddress(log.Topics[1])
		to, err2 := tronTopicAddress(log.Topics[2])
		if err1 != nil || err2 != nil {
			continue
		}
		if !obIsHexString(log.Data) || len(log.Data) == 0 || len(log.Data) > 64 {
			continue
		}
		amount, ok := new(big.Int).SetString(log.Data, 16)
		if !ok || amount.Sign() <= 0 {
			continue
		}
		canonTo, err := tronAddressHex(to)
		if err != nil {
			continue
		}
		out = append(out, Observation{
			ChainIdentity: a.profile.Identity(),
			NetworkKey:    a.profile.NetworkKey,
			TxHash:        txID,
			EventIndex:    i,
			BlockNumber:   blockNum,
			BlockHash:     blockID,
			BlockTime:     blockTime,
			FromAddress:   from,
			ToAddress:     canonTo,
			AssetContract: tronUSDTContractHex,
			AssetDecimals: a.profile.AssetDecimals,
			AmountRaw:     amount,
		})
	}
	return out, nil
}

// tronBlockFindTx reports whether txID is listed in the block's transactions
// and returns its contractRet (empty when the block carries no ret record).
func tronBlockFindTx(block tronBlock, txID string) (string, bool) {
	for _, tx := range block.Transactions {
		if strings.EqualFold(tx.TxID, txID) {
			ret := ""
			if len(tx.Ret) > 0 {
				ret = tx.Ret[0].ContractRet
			}
			return ret, true
		}
	}
	return "", false
}

func tronTopicAddress(topic string) (string, error) {
	t := strings.ToLower(strings.TrimPrefix(topic, "0x"))
	if len(t) != 64 || !obIsHexString(t) {
		return "", errors.New("bad topic address")
	}
	return "41" + t[24:], nil
}

func tronNormalizeTxID(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	v = strings.TrimPrefix(strings.TrimPrefix(v, "0x"), "0X")
	if len(v) != 64 || !obIsHexString(v) || strings.Trim(v, "0") == "" {
		return "", Reject("tron_tx_id_invalid", "tx id %q is not a 32-byte hex id", raw)
	}
	return v, nil
}

// isTronEmptyObject reports the TronGrid "{}" answer for an unknown tx id.
func isTronEmptyObject(err error) bool {
	var m *RPCMethodError
	if errors.As(err, &m) {
		return strings.Contains(m.Message, "empty")
	}
	return false
}

// tronRawCall decodes a TronGrid JSON-RPC result object directly, including
// the empty-object answer ("{}") which Call's null handling does not cover.
func (a *TronAdapter) tronCall(ctx context.Context, method string, params any, out any) error {
	return a.api.Call(ctx, method, params, out)
}

// tronBlockTimestamp reads the block header timestamp of one block for the
// event API window. TronGrid v1 /events ignores min_block_number /
// max_block_number and honours only min_block_timestamp / max_block_timestamp,
// so the block range has to be translated into timestamps here.
func (a *TronAdapter) tronBlockTimestamp(ctx context.Context, num uint64) (int64, error) {
	var block tronBlock
	if err := a.api.RESTPost(ctx, "/wallet/getblockbynum", map[string]any{"num": num}, &block); err != nil {
		return 0, fmt.Errorf("usdt tron block %d header: %w", num, err)
	}
	if block.BlockID == "" || block.BlockHeader.RawData.Number != num {
		return 0, Reject("tron_range_block_missing", "block %d is not available for a timestamp window", num)
	}
	if block.BlockHeader.RawData.Timestamp <= 0 {
		return 0, Reject("tron_range_block_timestamp_missing", "block %d has no timestamp", num)
	}
	return block.BlockHeader.RawData.Timestamp, nil
}

// ScanRange pages TronGrid v1 contract Transfer events whose block lies in
// [fromBlock,toBlock] and verifies each hit transaction through
// VerifyTransaction so scan and hash-verification produce the same EventKeys.
//
// TronGrid v1 /events honours only min_block_timestamp/max_block_timestamp
// (min/max_block_number are silently ignored and return the newest block), so
// the range is translated to a timestamp window and every returned event is
// then filtered locally by its own block_number. Incomplete pagination or a
// failed page is returned as an error, never as a completed empty window.
func (a *TronAdapter) ScanRange(ctx context.Context, fromBlock, toBlock uint64, watch []string) ([]Observation, error) {
	if fromBlock > toBlock {
		return nil, nil
	}
	if err := a.VerifyChain(ctx); err != nil {
		return nil, err
	}
	watchSet := map[string]struct{}{}
	for _, w := range watch {
		canon, err := tronAddressHex(w)
		if err != nil {
			return nil, err
		}
		watchSet[canon] = struct{}{}
	}
	page := a.PageBlocks
	if page == 0 {
		page = 200
	}
	seenTx := map[string]struct{}{}
	seenObs := map[EventKey]struct{}{}
	var out []Observation
	for lo := fromBlock; lo <= toBlock; lo += page {
		hi := lo + page - 1
		if hi > toBlock {
			hi = toBlock
		}
		minTS, err := a.tronBlockTimestamp(ctx, lo)
		if err != nil {
			return nil, err
		}
		maxTS := minTS
		if hi != lo {
			maxTS, err = a.tronBlockTimestamp(ctx, hi)
			if err != nil {
				return nil, err
			}
		}
		fingerprint := ""
		finished := false
		for pages := 0; pages < 1000; pages++ {
			var pageResp struct {
				Data []tronEventAPI `json:"data"`
				Meta struct {
					Fingerprint string `json:"fingerprint"`
				} `json:"meta"`
				Success bool `json:"success"`
			}
			q := map[string]string{
				"event_name":          "Transfer",
				"only_confirmed":      "true",
				"min_block_timestamp": fmt.Sprintf("%d", minTS),
				"max_block_timestamp": fmt.Sprintf("%d", maxTS),
				"limit":               "200",
			}
			if fingerprint != "" {
				q["fingerprint"] = fingerprint
			}
			if err := a.api.RESTGet(ctx, "/v1/contracts/"+tronBase58Must(tronUSDTContractHex)+"/events", q, &pageResp); err != nil {
				return nil, fmt.Errorf("usdt tron events %d-%d: %w", lo, hi, err)
			}
			if !pageResp.Success {
				return nil, fmt.Errorf("usdt tron events %d-%d: page reported success=false", lo, hi)
			}
			for _, ev := range pageResp.Data {
				if ev.Unconfirmed || ev.EventName != "Transfer" || !strings.EqualFold(ev.ContractAddr, tronBase58Must(tronUSDTContractHex)) {
					continue
				}
				// Local block filter: the timestamp window may cover events
				// just outside the requested block range.
				if ev.BlockNumber < lo || ev.BlockNumber > hi {
					continue
				}
				txID, err := tronNormalizeTxID(ev.TransactionID)
				if err != nil {
					continue
				}
				if _, done := seenTx[txID]; done {
					continue
				}
				seenTx[txID] = struct{}{}
				obsList, err := a.VerifyTransaction(ctx, txID, SourceScan)
				if err != nil {
					if errors.Is(err, ErrObservationBreak) {
						recordScanGap(a, txID, err)
						continue
					}
					return nil, err
				}
				for _, obs := range obsList {
					if obs.BlockNumber < lo || obs.BlockNumber > hi {
						continue
					}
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
			if pageResp.Meta.Fingerprint == "" {
				finished = true
				break
			}
			if pageResp.Meta.Fingerprint == fingerprint {
				// A page that repeats the same cursor would loop forever.
				return nil, fmt.Errorf("usdt tron events %d-%d: pagination cursor did not advance", lo, hi)
			}
			fingerprint = pageResp.Meta.Fingerprint
		}
		if !finished {
			return nil, fmt.Errorf("usdt tron events %d-%d: pagination incomplete after 1000 pages", lo, hi)
		}
	}
	return out, nil
}

func tronBase58Must(hexPayload string) string {
	s, err := tronAddressBase58(hexPayload)
	if err != nil {
		return hexPayload
	}
	return s
}

var _ = json.Marshal
var _ = base64.StdEncoding

// ScanFinalizedRange reads the solid block and checks that receipt coverage
// exactly matches its canonical transaction list. It does not use the separate
// contract-event index, which may be behind the solid block head.
func (a *TronAdapter) ScanFinalizedRange(ctx context.Context, from, to uint64, watch []string) ([]Observation, error) {
	if from > to {
		return nil, nil
	}
	if err := a.VerifyChain(ctx); err != nil {
		return nil, err
	}
	var head tronBlock
	if err := a.api.RESTPost(ctx, "/walletsolidity/getnowblock", map[string]any{}, &head); err != nil {
		return nil, fmt.Errorf("usdt tron solid head: %w", err)
	}
	if head.BlockID == "" || head.BlockHeader.RawData.Number < to || len(watch) == 0 {
		return nil, fmt.Errorf("usdt tron solid range %d-%d is unavailable", from, to)
	}
	watchSet := make(map[string]bool, len(watch))
	for _, w := range watch {
		address, err := tronAddressHex(w)
		if err != nil {
			return nil, err
		}
		watchSet[address] = true
	}
	var out []Observation
	var previousHash string
	for number := from; ; number++ {
		var block tronBlock
		if err := a.api.RESTPost(ctx, "/walletsolidity/getblockbynum", map[string]any{"num": number}, &block); err != nil {
			return nil, fmt.Errorf("usdt tron solid block %d: %w", number, err)
		}
		if block.BlockID == "" || block.BlockHeader.RawData.Number != number || block.BlockHeader.RawData.Timestamp <= 0 {
			return nil, fmt.Errorf("usdt tron solid block %d: incomplete header", number)
		}
		if previousHash != "" && !strings.EqualFold(previousHash, block.BlockHeader.RawData.ParentHash) {
			return nil, fmt.Errorf("usdt tron solid block %d: inconsistent parent", number)
		}
		observations, err := a.tronSolidBlockTransfers(ctx, block, watchSet, head.BlockHeader.RawData.Number-number+1)
		if err != nil {
			return nil, err
		}
		out = append(out, observations...)
		previousHash = block.BlockID
		if number == to {
			return out, nil
		}
	}
}

func (a *TronAdapter) tronSolidBlockTransfers(ctx context.Context, block tronBlock, watch map[string]bool, confirmations uint64) ([]Observation, error) {
	number := block.BlockHeader.RawData.Number
	expected := make(map[string]string, len(block.Transactions))
	for _, tx := range block.Transactions {
		id, err := tronNormalizeTxID(tx.TxID)
		if err != nil {
			return nil, fmt.Errorf("usdt tron solid block %d: %w", number, err)
		}
		if _, duplicate := expected[id]; duplicate {
			return nil, fmt.Errorf("usdt tron solid block %d: duplicate transaction", number)
		}
		ret, _ := tronBlockFindTx(tronBlock{Transactions: []tronBlockTx{tx}}, id)
		expected[id] = ret
	}
	var receipts []tronTxInfo
	if err := a.api.RESTPost(ctx, "/walletsolidity/gettransactioninfobyblocknum", map[string]any{"num": number}, &receipts); err != nil {
		return nil, fmt.Errorf("usdt tron solid block %d receipts: %w", number, err)
	}
	if receipts == nil || len(receipts) != len(expected) {
		return nil, fmt.Errorf("usdt tron solid block %d: incomplete receipt list", number)
	}
	var out []Observation
	for _, info := range receipts {
		id, err := tronNormalizeTxID(info.ID)
		ret, ok := expected[id]
		if err != nil || !ok || info.BlockNumber != number {
			return nil, fmt.Errorf("usdt tron solid block %d: receipt missing canonical transaction", number)
		}
		delete(expected, id)
		if (ret != "" && ret != "SUCCESS") || info.Result == "FAILED" ||
			(info.Receipt.Result != "" && info.Receipt.Result != "SUCCESS") {
			continue
		}
		transfers, err := a.transfersFromLogs(info.Log, id, number, block.BlockID, time.UnixMilli(block.BlockHeader.RawData.Timestamp).UTC())
		if err != nil {
			return nil, err
		}
		for _, obs := range transfers {
			if watch[obs.ToAddress] {
				obs.Finality = FinalityFinal
				obs.Source = SourceScan
				obs.Confirmations = confirmations
				out = append(out, obs)
			}
		}
	}
	return out, nil
}
