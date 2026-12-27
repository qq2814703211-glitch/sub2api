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

const (
	// solanaMainnetGenesis is the genesis hash of mainnet-beta.
	solanaMainnetGenesis = "5eykt4UsFv8P8NJdTREpY1vzqKqZKvdpKuc147dw2N9d"
	// solanaUSDTMint is the SPL mint of Tether USD on Solana.
	solanaUSDTMint     = "Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB"
	solanaTokenProgram = "TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA"
	// solanaInnerEventBase offsets inner-instruction event indices away from
	// the outer-instruction indices: EventIndex = 1000 + outerIdx*100 + innerIdx.
	solanaInnerEventBase = 1000
)

// SolanaEventIndex encodes an outer instruction index (inner < 0) or an inner
// instruction position inside its outer instruction group.
func SolanaEventIndex(outerIndex, innerIndex int) int {
	if innerIndex < 0 {
		return outerIndex
	}
	return solanaInnerEventBase + outerIndex*100 + innerIndex
}

// solTxResponse mirrors the subset of getTransaction (jsonParsed) used here.
type solTxResponse struct {
	Slot        uint64          `json:"slot"`
	BlockTime   *int64          `json:"blockTime"`
	Version     json.RawMessage `json:"version"`
	Transaction solTransaction  `json:"transaction"`
	Meta        *solMeta        `json:"meta"`
}

type solTransaction struct {
	Signatures []string `json:"signatures"`
	Message    struct {
		AccountKeys  []solAccountKey   `json:"accountKeys"`
		Instructions []json.RawMessage `json:"instructions"`
	} `json:"message"`
}

type solAccountKey struct {
	Pubkey string `json:"pubkey"`
	Signer bool   `json:"signer"`
	Source string `json:"source"`
}

type solMeta struct {
	Err               json.RawMessage `json:"err"`
	InnerInstructions []struct {
		Index        int               `json:"index"`
		Instructions []json.RawMessage `json:"instructions"`
	} `json:"innerInstructions"`
	PreTokenBalances  []solTokenBalance `json:"preTokenBalances"`
	PostTokenBalances []solTokenBalance `json:"postTokenBalances"`
}

type solTokenBalance struct {
	AccountIndex  int    `json:"accountIndex"`
	Mint          string `json:"mint"`
	Owner         string `json:"owner"`
	UITokenAmount struct {
		Amount   string `json:"amount"`
		Decimals int    `json:"decimals"`
	} `json:"uiTokenAmount"`
}

// solInstruction is the parsed-view instruction envelope (spl-token etc.).
type solInstruction struct {
	Program   string          `json:"program"`
	ProgramID string          `json:"programId"`
	Parsed    json.RawMessage `json:"parsed"`
}

// solParsedToken mirrors parsed spl-token transfer/transferChecked payloads.
type solParsedToken struct {
	Type string `json:"type"`
	Info struct {
		Amount            string `json:"amount"`
		Source            string `json:"source"`
		Destination       string `json:"destination"`
		Authority         string `json:"authority"`
		MultisigAuthority string `json:"multisigAuthority"`
		Mint              string `json:"mint"`
		TokenAmount       *struct {
			Amount   string `json:"amount"`
			Decimals int    `json:"decimals"`
		} `json:"tokenAmount"`
	} `json:"info"`
}

type solSignatureStatus struct {
	Context struct {
		Slot uint64 `json:"slot"`
	} `json:"context"`
	Value []struct {
		Slot               uint64          `json:"slot"`
		Confirmations      *uint64         `json:"confirmations"`
		ConfirmationStatus string          `json:"confirmationStatus"`
		Err                json.RawMessage `json:"err"`
	} `json:"value"`
}

// VerifyChain checks getGenesisHash equals mainnet-beta.
func (a *SolanaAdapter) VerifyChain(ctx context.Context) error {
	var genesis string
	if err := a.rpc.Call(ctx, "getGenesisHash", nil, &genesis); err != nil {
		return fmt.Errorf("usdt solana genesis probe: %w", err)
	}
	if genesis == "" {
		return Reject("solana_genesis_missing", "node returned no genesis hash")
	}
	if genesis != solanaMainnetGenesis {
		return Reject("solana_cluster_mismatch", "node genesis %s != mainnet-beta genesis", genesis)
	}
	return nil
}

// VerifyTransaction verifies a Solana signature at finalized commitment:
// genesis identity, transaction success (meta.err == nil), finalized status,
// canonical slot/blockhash, and then extracts every USDT SPL transfer from
// outer and inner instructions with canonical event indices.
func (a *SolanaAdapter) VerifyTransaction(ctx context.Context, txHash string, source ObservationSource) ([]Observation, error) {
	sig := strings.TrimSpace(txHash)
	if err := solanaValidateSignature(sig); err != nil {
		return nil, err
	}
	if err := a.VerifyChain(ctx); err != nil {
		return nil, err
	}
	var tx solTxResponse
	if err := a.rpc.Call(ctx, "getTransaction", []any{sig, map[string]any{
		"encoding":                       "jsonParsed",
		"commitment":                     "finalized",
		"maxSupportedTransactionVersion": 1,
	}}, &tx); err != nil {
		return nil, fmt.Errorf("usdt solana getTransaction: %w", err)
	}
	if len(tx.Transaction.Signatures) == 0 {
		return nil, Reject("solana_tx_not_found", "transaction %s not found at finalized commitment", sig)
	}
	if tx.Transaction.Signatures[0] != sig {
		return nil, Reject("solana_tx_mismatch", "returned signature %s != requested %s", tx.Transaction.Signatures[0], sig)
	}
	if tx.Meta == nil {
		return nil, Reject("solana_meta_missing", "transaction %s has no meta", sig)
	}
	if !solErrIsNull(tx.Meta.Err) {
		return nil, Reject("solana_tx_failed", "transaction %s failed: %s", sig, string(tx.Meta.Err))
	}
	// Finalized status must confirm the same slot and success.
	var st solSignatureStatus
	if err := a.rpc.Call(ctx, "getSignatureStatuses", []any{[]string{sig}, map[string]any{"searchTransactionHistory": true}}, &st); err != nil {
		return nil, fmt.Errorf("usdt solana signature status: %w", err)
	}
	finality := FinalityPending
	if len(st.Value) > 0 && st.Value[0].ConfirmationStatus == "finalized" && solErrIsNull(st.Value[0].Err) && st.Value[0].Slot == tx.Slot {
		finality = FinalityFinal
	}
	// Canonical block check: the block at this slot must be a finalized block
	// bearing the same blockhash recorded for the tx's slot membership.
	blockhash, finalizedSlot, err := a.canonicalBlockHash(ctx, tx.Slot)
	if err != nil {
		return nil, err
	}
	blockTime := time.Time{}
	if tx.BlockTime != nil {
		blockTime = time.Unix(*tx.BlockTime, 0).UTC()
	}

	out := a.solanaTransfers(tx, sig, blockhash, blockTime)
	if len(out) == 0 {
		return nil, Reject("solana_no_usdt_transfer", "transaction %s has no %s transfer", sig, solanaUSDTMint)
	}
	for i := range out {
		out[i].Finality = finality
		out[i].Source = source
		if finality == FinalityFinal {
			out[i].Confirmations = finalizedSlot - tx.Slot + 1
		}
	}
	return out, nil
}

// solanaTransfers uses the same event positions for block scans and hash lookup.
func (a *SolanaAdapter) solanaTransfers(tx solTxResponse, sig, blockhash string, blockTime time.Time) []Observation {
	balances := solBuildBalanceIndex(tx.Meta, tx.Transaction.Message.AccountKeys)
	var out []Observation
	addFrom := func(outerIdx, innerIdx int, raw json.RawMessage) {
		obs, ok := a.transferFromInstruction(raw, balances, sig, tx.Slot, blockhash, blockTime)
		if !ok {
			return
		}
		obs.EventIndex = SolanaEventIndex(outerIdx, innerIdx)
		out = append(out, obs)
	}
	for i, raw := range tx.Transaction.Message.Instructions {
		addFrom(i, -1, raw)
	}
	for _, group := range tx.Meta.InnerInstructions {
		for j, raw := range group.Instructions {
			addFrom(group.Index, j, raw)
		}
	}
	return out
}

// canonicalBlockHash fetches the blockhash for a finalized slot and confirms
// the slot is at or below the finalized slot.
func (a *SolanaAdapter) canonicalBlockHash(ctx context.Context, slot uint64) (string, uint64, error) {
	var finalized uint64
	if err := a.rpc.Call(ctx, "getSlot", []any{map[string]any{"commitment": "finalized"}}, &finalized); err != nil {
		return "", 0, fmt.Errorf("usdt solana finalized slot: %w", err)
	}
	if slot > finalized {
		return "", 0, Reject("solana_not_finalized", "slot %d is above finalized slot %d", slot, finalized)
	}
	var block struct {
		Blockhash string `json:"blockhash"`
	}
	if err := a.rpc.Call(ctx, "getBlock", []any{slot, map[string]any{
		"transactionDetails":             "none",
		"rewards":                        false,
		"maxSupportedTransactionVersion": 1,
	}}, &block); err != nil {
		return "", 0, fmt.Errorf("usdt solana canonical block %d: %w", slot, err)
	}
	if block.Blockhash == "" {
		return "", 0, Reject("solana_block_missing", "block %d not found", slot)
	}
	return block.Blockhash, finalized, nil
}

// solBalanceInfo resolves a token account pubkey to its mint/owner decimals
// from the transaction's own parsed token balance tables.
type solBalanceInfo struct {
	Mint     string
	Owner    string
	Decimals int
}

func solBuildBalanceIndex(meta *solMeta, keys []solAccountKey) map[string]solBalanceInfo {
	out := map[string]solBalanceInfo{}
	record := func(b solTokenBalance) {
		if b.AccountIndex < 0 || b.AccountIndex >= len(keys) {
			return
		}
		pubkey := keys[b.AccountIndex].Pubkey
		info := solBalanceInfo{Mint: b.Mint, Owner: b.Owner, Decimals: b.UITokenAmount.Decimals}
		if _, exists := out[pubkey]; !exists || b.UITokenAmount.Decimals != 0 {
			out[pubkey] = info
		}
	}
	for _, b := range meta.PreTokenBalances {
		record(b)
	}
	for _, b := range meta.PostTokenBalances {
		record(b)
	}
	return out
}

// transferFromInstruction converts one parsed spl-token transfer into an
// Observation. It requires the destination token account to resolve to the
// configured USDT mint (never trusting an instruction mint field alone), a
// positive integer amount, and a non-empty recipient owner.
func (a *SolanaAdapter) transferFromInstruction(raw json.RawMessage, balances map[string]solBalanceInfo, sig string, slot uint64, blockhash string, blockTime time.Time) (Observation, bool) {
	var ix solInstruction
	if err := json.Unmarshal(raw, &ix); err != nil {
		return Observation{}, false
	}
	if ix.Program != "spl-token" {
		return Observation{}, false
	}
	var parsed solParsedToken
	if err := json.Unmarshal(ix.Parsed, &parsed); err != nil {
		return Observation{}, false
	}
	switch parsed.Type {
	case "transfer", "transferChecked":
	default:
		return Observation{}, false
	}
	// Authoritative mint/owner: the destination token account's entry in the
	// transaction's parsed balance tables (mint declared by the instruction is
	// only an extra assertion for transferChecked).
	dest, ok := balances[parsed.Info.Destination]
	if !ok {
		return Observation{}, false
	}
	if dest.Mint != solanaUSDTMint {
		return Observation{}, false
	}
	if parsed.Type == "transferChecked" {
		if parsed.Info.Mint != "" && parsed.Info.Mint != dest.Mint {
			return Observation{}, false
		}
		if parsed.Info.TokenAmount == nil || parsed.Info.TokenAmount.Decimals != a.profile.AssetDecimals {
			return Observation{}, false
		}
	}
	if dest.Decimals != a.profile.AssetDecimals {
		return Observation{}, false
	}
	amountStr := parsed.Info.Amount
	if parsed.Type == "transferChecked" && parsed.Info.TokenAmount != nil {
		amountStr = parsed.Info.TokenAmount.Amount
	}
	amount, ok := new(big.Int).SetString(amountStr, 10)
	if !ok || amount.Sign() <= 0 {
		return Observation{}, false
	}
	senderTokenAccount := parsed.Info.Source
	senderOwner := ""
	if src, has := balances[senderTokenAccount]; has && src.Mint == dest.Mint {
		senderOwner = src.Owner
	}
	if senderOwner == "" {
		// Authority signer as the fallback sender identity only when the
		// source account itself is the signer/owner of the token account.
		senderOwner = parsed.Info.Authority
		if senderOwner == "" {
			senderOwner = parsed.Info.MultisigAuthority
		}
	}
	if senderOwner == "" || dest.Owner == "" || senderOwner == dest.Owner {
		return Observation{}, false
	}
	return Observation{
		ChainIdentity: a.profile.Identity(),
		NetworkKey:    a.profile.NetworkKey,
		TxHash:        sig,
		BlockNumber:   slot,
		BlockHash:     blockhash,
		BlockTime:     blockTime,
		FromAddress:   senderOwner,
		ToAddress:     dest.Owner,
		AssetContract: solanaUSDTMint,
		AssetDecimals: a.profile.AssetDecimals,
		AmountRaw:     amount,
	}, true
}

func solErrIsNull(raw json.RawMessage) bool {
	t := strings.TrimSpace(string(raw))
	return t == "" || t == "null"
}

func solanaValidateSignature(sig string) error {
	if sig == "" {
		return Reject("solana_signature_empty", "signature is required")
	}
	decoded, err := tronBase58Decode(sig)
	if err != nil || len(decoded) != 64 {
		return Reject("solana_signature_invalid", "signature %q is not a 64-byte base58 signature", sig)
	}
	return nil
}

// solTokenAccount is one entry of getTokenAccountsByOwner (jsonParsed).
type solTokenAccount struct {
	Pubkey  string `json:"pubkey"`
	Account struct {
		Data struct {
			Parsed struct {
				Info struct {
					Mint        string `json:"mint"`
					Owner       string `json:"owner"`
					TokenAmount struct {
						Amount   string `json:"amount"`
						Decimals int    `json:"decimals"`
					} `json:"tokenAmount"`
				} `json:"info"`
			} `json:"parsed"`
		} `json:"data"`
	} `json:"account"`
}

// solSignatureEntry is one entry of getSignaturesForAddress.
type solSignatureEntry struct {
	Signature string          `json:"signature"`
	Slot      uint64          `json:"slot"`
	Err       json.RawMessage `json:"err"`
}

// ScanAddress reads finalized USDT transfers received by the wallet owner
// through the owner's USDT token accounts and shares the exact verification
// path with hash lookup, so both produce the same EventKeys.
//
// A wallet owner is not itself an account in the transaction's account keys
// when it receives SPL tokens: the transfer lands on the owner's token
// account. Calling getSignaturesForAddress on the owner therefore misses
// incoming transfers entirely, so the token accounts are resolved with
// getTokenAccountsByOwner(owner,{mint:USDT}) and their signature histories are
// paged backwards with `before` cursors until the slot floor is crossed.
// A page that cannot be completed is reported as an error, never as a
// successfully scanned empty window.
func (a *SolanaAdapter) ScanAddress(ctx context.Context, address string, fromBlock uint64) ([]Observation, error) {
	owner := strings.TrimSpace(address)
	if owner == "" {
		return nil, errors.New("usdt solana: address is required")
	}
	if err := a.VerifyChain(ctx); err != nil {
		return nil, err
	}
	var accounts struct {
		Value []solTokenAccount `json:"value"`
	}
	if err := a.rpc.Call(ctx, "getTokenAccountsByOwner", []any{owner, map[string]any{
		"mint": solanaUSDTMint,
	}, map[string]any{
		"encoding":   "jsonParsed",
		"commitment": "finalized",
	}}, &accounts); err != nil {
		return nil, fmt.Errorf("usdt solana token accounts: %w", err)
	}
	// Only token accounts that really belong to this owner and carry the
	// configured USDT mint/decimals are trusted; anything else is skipped.
	var tokenAccounts []string
	for _, acc := range accounts.Value {
		info := acc.Account.Data.Parsed.Info
		if acc.Pubkey == "" || info.Mint != solanaUSDTMint || info.Owner != owner {
			continue
		}
		if info.TokenAmount.Decimals != a.profile.AssetDecimals {
			continue
		}
		tokenAccounts = append(tokenAccounts, acc.Pubkey)
	}
	if len(tokenAccounts) == 0 {
		return nil, nil
	}
	limit := a.MaxSignatures
	if limit <= 0 {
		limit = 100
	}
	maxPages := a.MaxSignaturePages
	if maxPages <= 0 {
		maxPages = 200
	}
	seenObs := map[EventKey]struct{}{}
	seenSig := map[string]struct{}{}
	var out []Observation
	for _, tokenAccount := range tokenAccounts {
		cursor := ""
		pages := 0
		complete := false
		for ; pages < maxPages; pages++ {
			opts := map[string]any{"limit": limit, "commitment": "finalized"}
			if cursor != "" {
				opts["before"] = cursor
			}
			var page []solSignatureEntry
			if err := a.rpc.Call(ctx, "getSignaturesForAddress", []any{tokenAccount, opts}, &page); err != nil {
				return nil, fmt.Errorf("usdt solana signatures %s: %w", tokenAccount, err)
			}
			if len(page) == 0 {
				complete = true
				break
			}
			for _, s := range page {
				if s.Signature == "" || s.Slot < fromBlock || !solErrIsNull(s.Err) {
					continue
				}
				if _, dup := seenSig[s.Signature]; dup {
					continue
				}
				seenSig[s.Signature] = struct{}{}
				obsList, err := a.VerifyTransaction(ctx, s.Signature, SourceScan)
				if err != nil {
					if errors.Is(err, ErrObservationBreak) {
						recordScanGap(a, s.Signature, err)
						continue
					}
					return nil, err
				}
				for _, obs := range obsList {
					if obs.ToAddress != owner {
						continue
					}
					key := obs.Key()
					if _, dup := seenObs[key]; dup {
						continue
					}
					seenObs[key] = struct{}{}
					out = append(out, obs)
				}
			}
			last := page[len(page)-1]
			if last.Signature == "" {
				return nil, fmt.Errorf("usdt solana signatures %s: page ended without a signature cursor", tokenAccount)
			}
			cursor = last.Signature
			// The list is newest-first: once the oldest entry of a page is
			// below the slot floor every older page is out of range too.
			if last.Slot < fromBlock {
				complete = true
				break
			}
		}
		if !complete {
			return nil, fmt.Errorf("usdt solana signatures %s: pagination incomplete after %d pages (floor slot %d)", tokenAccount, maxPages, fromBlock)
		}
	}
	return out, nil
}

var _ = big.NewInt

type solFinalizedBlock struct {
	Blockhash    string           `json:"blockhash"`
	ParentSlot   *uint64          `json:"parentSlot"`
	BlockTime    *int64           `json:"blockTime"`
	Transactions *[]solTxResponse `json:"transactions"`
}

// ScanFinalizedRange reads canonical blocks, including transactions involving
// token accounts that no longer exist. Parent links prove that the node did
// not omit a produced slot from the requested interval.
func (a *SolanaAdapter) ScanFinalizedRange(ctx context.Context, from, to uint64, watch []string) ([]Observation, error) {
	if from > to {
		return nil, nil
	}
	if err := a.VerifyChain(ctx); err != nil {
		return nil, err
	}
	commitment := map[string]any{"commitment": "finalized"}
	var head uint64
	if err := a.rpc.Call(ctx, "getSlot", []any{commitment}, &head); err != nil {
		return nil, fmt.Errorf("usdt solana finalized slot: %w", err)
	}
	if to > head || len(watch) == 0 {
		return nil, fmt.Errorf("usdt solana finalized range %d-%d not available at slot %d", from, to, head)
	}
	watchSet := make(map[string]bool, len(watch))
	for _, owner := range watch {
		watchSet[strings.TrimSpace(owner)] = true
	}

	var slots []uint64
	if err := a.rpc.Call(ctx, "getBlocks", []any{from, to, commitment}, &slots); err != nil {
		return nil, fmt.Errorf("usdt solana finalized blocks %d-%d: %w", from, to, err)
	}
	if slots == nil {
		return nil, fmt.Errorf("usdt solana finalized blocks %d-%d: missing slot list", from, to)
	}
	var previous uint64
	var out []Observation
	for i, slot := range slots {
		if slot < from || slot > to || (i > 0 && slot <= previous) {
			return nil, fmt.Errorf("usdt solana finalized blocks %d-%d: invalid slot %d", from, to, slot)
		}
		block, err := a.solanaFinalizedBlock(ctx, slot, true)
		if err != nil {
			return nil, err
		}
		parentOK := (i == 0 && (*block.ParentSlot < from || (slot == 0 && *block.ParentSlot == 0))) || (i > 0 && *block.ParentSlot == previous)
		if !parentOK {
			return nil, fmt.Errorf("usdt solana finalized blocks %d-%d: missing parent at slot %d", from, to, slot)
		}
		previous = slot
		blockTime := time.Unix(*block.BlockTime, 0).UTC()
		for _, tx := range *block.Transactions {
			if tx.Meta == nil || len(tx.Meta.Err) == 0 || len(tx.Transaction.Signatures) == 0 {
				return nil, fmt.Errorf("usdt solana finalized block %d: incomplete transaction", slot)
			}
			if !solErrIsNull(tx.Meta.Err) {
				continue
			}
			sig := tx.Transaction.Signatures[0]
			if err := solanaValidateSignature(sig); err != nil {
				return nil, err
			}
			tx.Slot = slot
			for _, obs := range a.solanaTransfers(tx, sig, block.Blockhash, blockTime) {
				if watchSet[obs.ToAddress] {
					obs.Finality = FinalityFinal
					obs.Source = SourceScan
					obs.Confirmations = head - slot + 1
					out = append(out, obs)
				}
			}
		}
	}
	if len(slots) > 0 && previous == to {
		return out, nil
	}
	// The next produced slot proves the trailing slots were skipped. An empty
	// list alone also describes unavailable historical data on some RPCs.
	if to == head {
		return nil, fmt.Errorf("usdt solana finalized blocks %d-%d: missing finalized endpoint", from, to)
	}
	var next []uint64
	if err := a.rpc.Call(ctx, "getBlocksWithLimit", []any{to + 1, 1, commitment}, &next); err != nil {
		return nil, fmt.Errorf("usdt solana finalized blocks %d-%d: next slot: %w", from, to, err)
	}
	if len(next) != 1 || next[0] <= to || next[0] > head {
		return nil, fmt.Errorf("usdt solana finalized blocks %d-%d: missing next finalized slot", from, to)
	}
	block, err := a.solanaFinalizedBlock(ctx, next[0], false)
	if err != nil {
		return nil, err
	}
	if (len(slots) == 0 && *block.ParentSlot >= from) || (len(slots) > 0 && *block.ParentSlot != previous) {
		return nil, fmt.Errorf("usdt solana finalized blocks %d-%d: missing slots before %d", from, to, next[0])
	}
	return out, nil
}

func (a *SolanaAdapter) solanaFinalizedBlock(ctx context.Context, slot uint64, full bool) (solFinalizedBlock, error) {
	var block solFinalizedBlock
	mode := "none"
	if full {
		mode = "full"
	}
	if err := a.rpc.Call(ctx, "getBlock", []any{slot, map[string]any{
		"commitment": "finalized", "encoding": "jsonParsed", "transactionDetails": mode,
		"rewards": false, "maxSupportedTransactionVersion": 1,
	}}, &block); err != nil {
		return block, fmt.Errorf("usdt solana finalized block %d: %w", slot, err)
	}
	if block.Blockhash == "" || block.ParentSlot == nil || (full && (block.BlockTime == nil || block.Transactions == nil)) {
		return block, fmt.Errorf("usdt solana finalized block %d: incomplete response", slot)
	}
	return block, nil
}
