package usdt

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// ScanGap records one candidate transaction a range scan could not yet turn
// into an observation because the node had not caught up (missing receipt,
// unfinalised block, a block that was replaced by a reorg). A window that
// produced gaps is NOT complete: the scanner must re-scan the same [from,to]
// range later instead of advancing the cursor past it.
type ScanGap struct {
	TxHash  string
	Code    string
	Message string
}

// transientGapCodes are the rejection codes that mean "not decided yet, retry
// the same window later". Definitive rejections (wrong asset, reverted
// transaction, mismatched hash) are never recorded as gaps: those transactions
// can never become a credit.
var transientGapCodes = map[string]bool{
	"evm_tx_pending":                     true,
	"evm_canonical_block_missing":        true,
	"evm_non_canonical_block":            true,
	"evm_head_invalid":                   true,
	"tron_tx_pending":                    true,
	"tron_canonical_block_missing":       true,
	"tron_tx_not_in_canonical_block":     true,
	"tron_range_block_missing":           true,
	"tron_range_block_timestamp_missing": true,
	"solana_tx_not_found":                true,
	"solana_not_finalized":               true,
	"solana_block_missing":               true,
}

// IsTransientRejection reports whether a rejection means the chain has not
// (yet) decided the transaction and the same window must be retried.
func IsTransientRejection(err error) bool {
	if err == nil {
		return false
	}
	var rej *RejectionError
	if errors.As(err, &rej) {
		return transientGapCodes[rej.Code]
	}
	return false
}

// RejectionCode returns the stable rejection code of an error, or "".
func RejectionCode(err error) string {
	var rej *RejectionError
	if errors.As(err, &rej) {
		return rej.Code
	}
	return ""
}

func recordScanGap(adapter interface{ addScanGap(ScanGap) }, txHash string, err error) {
	code := RejectionCode(err)
	if !transientGapCodes[code] {
		return
	}
	adapter.addScanGap(ScanGap{TxHash: txHash, Code: code, Message: err.Error()})
}

// GapReporter is implemented by every adapter that scans ranges: the gaps it
// swallowed while scanning are what tells the scanner a window is incomplete.
type GapReporter interface {
	ScanGaps() []ScanGap
	ResetScanGaps()
}

// ChainSource is one network's read surface for the native USDT payment
// pipeline: hash verification, window scanning and the chain head, all bound
// to the frozen ChainProfile. One instance is opened per scan/verify call.
type ChainSource struct {
	profile  ChainProfile
	observer TransactionObserver
	scanner  any // RangeScanner or AddressScanner
	rpc      *RPCClient
}

// NewChainSource builds the adapter for a profile and RPC endpoint.
func NewChainSource(profile ChainProfile, rpc *RPCClient) (*ChainSource, error) {
	if rpc == nil || strings.TrimSpace(rpc.URL) == "" {
		return nil, fmt.Errorf("usdt: chain source for %s needs an RPC endpoint", profile.NetworkKey)
	}
	switch profile.Kind {
	case KindEVM:
		a, err := NewEVMAdapter(profile.NetworkKey, rpc)
		if err != nil {
			return nil, err
		}
		return &ChainSource{profile: a.Profile(), observer: a, scanner: a, rpc: rpc}, nil
	case KindTron:
		a := NewTronAdapter(rpc)
		return &ChainSource{profile: a.Profile(), observer: a, scanner: a, rpc: rpc}, nil
	case KindSolana:
		a := NewSolanaAdapter(rpc)
		return &ChainSource{profile: a.Profile(), observer: a, scanner: a, rpc: rpc}, nil
	default:
		return nil, Reject("unknown_network", "no chain source for %q", profile.NetworkKey)
	}
}

// Profile returns the frozen chain profile the source is bound to.
func (s *ChainSource) Profile() ChainProfile { return s.profile }

// Identity returns the chain identity string for EventKeys.
func (s *ChainSource) Identity() string { return s.profile.Identity() }

// VerifyChain confirms the node serves the bound chain.
func (s *ChainSource) VerifyChain(ctx context.Context) error {
	return s.observer.VerifyChain(ctx)
}

// VerifyTransaction runs the same hash verification the scanner uses.
func (s *ChainSource) VerifyTransaction(ctx context.Context, txHash string, source ObservationSource) ([]Observation, error) {
	return s.observer.VerifyTransaction(ctx, txHash, source)
}

// Head returns the current chain height (EVM block number, TRON block number,
// Solana finalised slot).
func (s *ChainSource) Head(ctx context.Context) (uint64, error) {
	switch s.profile.Kind {
	case KindEVM:
		var raw string
		if err := s.rpc.Call(ctx, "eth_blockNumber", nil, &raw); err != nil {
			return 0, fmt.Errorf("usdt evm head: %w", err)
		}
		n, err := evmHexUint(raw)
		if err != nil {
			return 0, Reject("evm_head_invalid", "eth_blockNumber answered %q", raw)
		}
		return n, nil
	case KindTron:
		var block tronBlock
		if err := s.rpc.RESTPost(ctx, "/wallet/getnowblock", map[string]any{}, &block); err != nil {
			return 0, fmt.Errorf("usdt tron head: %w", err)
		}
		if block.BlockID == "" {
			return 0, Reject("tron_range_block_missing", "getnowblock returned no block id")
		}
		return block.BlockHeader.RawData.Number, nil
	case KindSolana:
		var slot uint64
		if err := s.rpc.Call(ctx, "getSlot", []any{map[string]any{"commitment": "finalized"}}, &slot); err != nil {
			return 0, fmt.Errorf("usdt solana head: %w", err)
		}
		return slot, nil
	default:
		return 0, fmt.Errorf("usdt: no head reader for %q", s.profile.Kind)
	}
}

// ScanWindow reads all qualifying USDT transfers in [fromBlock,toBlock] for
// the watched canonical addresses. It also returns the transient gaps the
// adapter swallowed; a non-empty gap list means the window is incomplete and
// must be retried (never advanced past).
func (s *ChainSource) ScanWindow(ctx context.Context, fromBlock, toBlock uint64, watch []string) ([]Observation, []ScanGap, error) {
	if fromBlock > toBlock {
		return nil, nil, nil
	}
	var obs []Observation
	var err error
	switch sc := s.scanner.(type) {
	case RangeScanner:
		obs, err = sc.ScanRange(ctx, fromBlock, toBlock, watch)
	case AddressScanner:
		if len(watch) == 0 {
			return nil, nil, fmt.Errorf("usdt: %s scan needs a watch address", s.profile.NetworkKey)
		}
		seen := map[EventKey]struct{}{}
		for _, addr := range watch {
			part, scanErr := sc.ScanAddress(ctx, addr, fromBlock)
			if scanErr != nil {
				err = scanErr
				break
			}
			for _, o := range part {
				if o.BlockNumber < fromBlock || o.BlockNumber > toBlock {
					continue
				}
				if _, dup := seen[o.Key()]; dup {
					continue
				}
				seen[o.Key()] = struct{}{}
				obs = append(obs, o)
			}
		}
	default:
		return nil, nil, fmt.Errorf("usdt: %s has no scanner", s.profile.NetworkKey)
	}
	var gaps []ScanGap
	if rep, ok := s.scanner.(GapReporter); ok {
		gaps = rep.ScanGaps()
	}
	return obs, gaps, err
}

// Add helper method names on adapters, delegating to a shared slice mutator.
func (a *EVMAdapter) ScanGaps() []ScanGap  { return a.scanGaps }
func (a *EVMAdapter) ResetScanGaps()       { a.scanGaps = nil }
func (a *EVMAdapter) addScanGap(g ScanGap) { a.scanGaps = append(a.scanGaps, g) }

func (a *TronAdapter) ScanGaps() []ScanGap  { return a.scanGaps }
func (a *TronAdapter) ResetScanGaps()       { a.scanGaps = nil }
func (a *TronAdapter) addScanGap(g ScanGap) { a.scanGaps = append(a.scanGaps, g) }

func (a *SolanaAdapter) ScanGaps() []ScanGap  { return a.scanGaps }
func (a *SolanaAdapter) ResetScanGaps()       { a.scanGaps = nil }
func (a *SolanaAdapter) addScanGap(g ScanGap) { a.scanGaps = append(a.scanGaps, g) }
