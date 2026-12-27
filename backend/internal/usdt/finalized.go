package usdt

import (
	"context"
	"fmt"
	"time"
)

// BlockPoint identifies a produced block, including on chains with skipped slots.
type BlockPoint struct {
	Number uint64
	Hash   string
	Time   time.Time
}

func (s *ChainSource) evmPoint(ctx context.Context, tag string) (BlockPoint, error) {
	var header evmBlockHeader
	if err := s.rpc.Call(ctx, "eth_getBlockByNumber", []any{tag, false}, &header); err != nil {
		return BlockPoint{}, err
	}
	n, numberErr := evmHexUint(header.Number)
	stamp, timeErr := evmHexUint(header.Timestamp)
	if numberErr != nil || timeErr != nil || stamp == 0 || !evmValidHash(header.Hash) {
		return BlockPoint{}, Reject("evm_canonical_block_missing", "invalid canonical header %s", tag)
	}
	return BlockPoint{Number: n, Hash: header.Hash, Time: time.Unix(int64(stamp), 0).UTC()}, nil
}

func (s *ChainSource) tronPoint(ctx context.Context, method string, params map[string]any) (BlockPoint, error) {
	var block tronBlock
	if err := s.rpc.RESTPost(ctx, method, params, &block); err != nil {
		return BlockPoint{}, err
	}
	data := block.BlockHeader.RawData
	if block.BlockID == "" || data.Timestamp <= 0 {
		return BlockPoint{}, Reject("tron_canonical_block_missing", "missing solid block")
	}
	return BlockPoint{Number: data.Number, Hash: block.BlockID, Time: time.UnixMilli(data.Timestamp).UTC()}, nil
}

// pointAt returns the requested header, or the next produced Solana slot. A
// numeric header for a different height cannot certify the end of a page.
func (s *ChainSource) pointAt(ctx context.Context, n, ceiling uint64) (BlockPoint, error) {
	var point BlockPoint
	var err error
	switch a := s.scanner.(type) {
	case *EVMAdapter:
		point, err = s.evmPoint(ctx, fmt.Sprintf("0x%x", n))
	case *TronAdapter:
		point, err = s.tronPoint(ctx, "/walletsolidity/getblockbynum", map[string]any{"num": n})
	case *SolanaAdapter:
		var slots []uint64
		if err := s.rpc.Call(ctx, "getBlocksWithLimit", []any{n, 1, map[string]any{"commitment": "finalized"}}, &slots); err != nil {
			return BlockPoint{}, err
		}
		if len(slots) != 1 || slots[0] < n || slots[0] > ceiling {
			return BlockPoint{}, Reject("solana_block_missing", "missing produced slot")
		}
		n = slots[0]
		block, e := a.solanaFinalizedBlock(ctx, n, false)
		if e != nil {
			return BlockPoint{}, e
		}
		if block.BlockTime == nil || *block.BlockTime <= 0 {
			return BlockPoint{}, Reject("solana_block_missing", "missing slot time")
		}
		point = BlockPoint{Number: n, Hash: block.Blockhash, Time: time.Unix(*block.BlockTime, 0).UTC()}
	default:
		return BlockPoint{}, fmt.Errorf("unsupported chain %s", s.profile.Kind)
	}
	if err != nil {
		return BlockPoint{}, err
	}
	if point.Number != n || n > ceiling {
		return BlockPoint{}, fmt.Errorf("unexpected canonical height")
	}
	return point, nil
}

// FinalizedHead requires both the frozen confirmation floor and the network's
// finality signal. Safe or pending blocks cannot release an amount reservation.
func (s *ChainSource) FinalizedHead(ctx context.Context, required uint64) (BlockPoint, error) {
	if err := s.VerifyChain(ctx); err != nil {
		return BlockPoint{}, err
	}
	floor := max(required, s.profile.MinConfirmations)
	var head uint64
	var err error
	switch s.profile.Kind {
	case KindEVM:
		head, err = s.Head(ctx)
		if err != nil {
			return BlockPoint{}, err
		}
		finalized, e := s.evmPoint(ctx, "finalized")
		if e != nil {
			return BlockPoint{}, e
		}
		if finalized.Number > head || head <= floor {
			return BlockPoint{}, fmt.Errorf("invalid finalized head")
		}
		if finalized.Number <= head-floor {
			return finalized, nil
		}
		return s.pointAt(ctx, head-floor, head)
	case KindTron:
		solid, e := s.tronPoint(ctx, "/walletsolidity/getnowblock", map[string]any{})
		if e != nil {
			return BlockPoint{}, e
		}
		if floor == 1 {
			return solid, nil
		}
		head = solid.Number
	case KindSolana:
		head, err = s.Head(ctx)
		if err != nil {
			return BlockPoint{}, err
		}
	default:
		return BlockPoint{}, fmt.Errorf("unsupported chain %s", s.profile.Kind)
	}
	if head < floor {
		return BlockPoint{}, fmt.Errorf("insufficient finalized history")
	}
	limit := head - floor + 1
	if s.profile.Kind == KindSolana && floor > 1 {
		// Choose a produced slot at or below the confirmation bound.
		var slots []uint64
		if err := s.rpc.Call(ctx, "getBlocks", []any{max(limit, 64) - 64, limit, map[string]any{"commitment": "finalized"}}, &slots); err != nil {
			return BlockPoint{}, err
		}
		if len(slots) == 0 || slots[len(slots)-1] > limit {
			return BlockPoint{}, fmt.Errorf("missing finalized slot")
		}
		limit = slots[len(slots)-1]
	}
	return s.pointAt(ctx, limit, limit)
}

// StartBlock searches back to a canonical header strictly before the first
// possible payment second. An unavailable archive cannot prove coverage.
func (s *ChainSource) StartBlock(ctx context.Context, head uint64, created time.Time) (uint64, error) {
	cutoff := created.UTC().Truncate(time.Second)
	for step := uint64(64); ; step *= 2 {
		low := uint64(1)
		if head > step {
			low = head - step
		}
		point, err := s.pointAt(ctx, low, head)
		if err != nil {
			return 0, err
		}
		if point.Time.Before(cutoff) {
			return point.Number, nil
		}
		if low == 1 {
			return 0, fmt.Errorf("archive does not cover payment opening")
		}
	}
}

type finalizedRangeScanner interface {
	ScanFinalizedRange(context.Context, uint64, uint64, []string) ([]Observation, error)
}

// FinalizedPage only certifies a contiguous page. The saved previous tip and
// the new tip are pinned to canonical hashes across all RPCs in this pass.
func (s *ChainSource) FinalizedPage(ctx context.Context, head BlockPoint, from uint64, previousHash string, watch []string) ([]Observation, BlockPoint, error) {
	scanner, ok := s.scanner.(finalizedRangeScanner)
	if !ok || len(watch) == 0 || from == 0 || from > head.Number {
		return nil, BlockPoint{}, fmt.Errorf("invalid finalized scan range")
	}
	if previousHash != "" {
		previous, err := s.pointAt(ctx, from-1, from-1)
		if err != nil {
			return nil, BlockPoint{}, err
		}
		if previous.Hash != previousHash {
			return nil, BlockPoint{}, fmt.Errorf("finalized checkpoint changed")
		}
	}
	blocks := uint64(500)
	if s.profile.Kind != KindEVM {
		blocks = 48
	}
	end := head
	if head.Number-from >= blocks {
		var err error
		end, err = s.pointAt(ctx, from+blocks-1, head.Number)
		if err != nil {
			return nil, BlockPoint{}, err
		}
	}
	obs, err := scanner.ScanFinalizedRange(ctx, from, end.Number, watch)
	if err != nil {
		return nil, BlockPoint{}, err
	}
	for _, o := range obs {
		if o.Finality != FinalityFinal || o.BlockNumber < from || o.BlockNumber > end.Number || o.ChainIdentity != s.profile.Identity() {
			return nil, BlockPoint{}, fmt.Errorf("invalid finalized event")
		}
	}
	confirm, err := s.pointAt(ctx, end.Number, end.Number)
	if err != nil {
		return nil, BlockPoint{}, err
	}
	if confirm.Hash != end.Hash || !confirm.Time.Equal(end.Time) {
		return nil, BlockPoint{}, fmt.Errorf("finalized endpoint changed")
	}
	return obs, end, nil
}
