// Package usdt implements chain observation for the in-site native USDT
// payment flow: canonical network identities, per-family adapters (EVM, TRON,
// Solana, plus the extra TON/Aptos adapters), canonical event keys shared by
// scan and hash-verification paths, and exact minimal-unit order matching.
//
// The DTOs in this file are self-contained so this module compiles without the
// sibling network registry (backend/internal/usdt/network.go is owned by the
// usdt-order lane). ChainIdentity values produced here use exactly the same
// string form as that registry's Network.Identity():
//
//	evm:<chain id>      binance=evm:56, polygon=evm:137, ethereum=evm:1, plasma=evm:9745
//	tron:<chain id>     tron=tron:728126428
//	solana:<cluster>    solana=solana:mainnet-beta
//	ton:<global id>     ton=ton:-239
//	aptos:<chain id>    aptos=aptos:1
//
// No wallet key material, no sweeping and no transaction signing live here.
package usdt

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"
)

// ChainKind identifies the address/event model of a network. TRON and Solana
// are never treated as EVM clones.
type ChainKind string

const (
	KindEVM    ChainKind = "evm"
	KindTron   ChainKind = "tron"
	KindSolana ChainKind = "solana"
	KindTON    ChainKind = "ton"
	KindAptos  ChainKind = "aptos"
)

// FinalityState is the settlement maturity of an observed transfer.
type FinalityState string

const (
	FinalityPending FinalityState = "pending"
	FinalityFinal   FinalityState = "final"
	FinalityReorged FinalityState = "reorged"
)

// ObservationSource records which read path produced an observation. Both
// paths must yield the same canonical EventKey for the same on-chain transfer.
type ObservationSource string

const (
	SourceScan     ObservationSource = "scan"
	SourceManualTx ObservationSource = "manual_tx"
)

// Observation is one USDT transfer event read from a chain. Only a real,
// successful transfer event may become an Observation: never a balance delta,
// a transaction hash existence check, or a browser-supplied amount.
type Observation struct {
	ChainIdentity string
	NetworkKey    string
	TxHash        string
	// EventIndex is the canonical event position inside the transaction, in
	// the family's natural event model:
	//   EVM: logIndex (hex quantity from the receipt)
	//   TRON: zero-based index of the qualifying log entry inside txInfo.log
	//   Solana: see solanaEventIndex (outer/inner instruction position)
	//   TON: index of the matching jetton transfer record in the account list
	//   Aptos: event_index of the FungibleAsset Deposit activity
	EventIndex    int
	BlockNumber   uint64
	BlockHash     string
	BlockTime     time.Time
	FromAddress   string
	ToAddress     string
	AssetContract string
	AssetDecimals int
	AmountRaw     *big.Int
	Finality      FinalityState
	Confirmations uint64
	Source        ObservationSource
}

// EventKey is the canonical identity of a chain event:
// (chain identity, canonical tx hash, event index). Re-scanning the same range
// or querying the same tx hash must produce the identical key.
type EventKey struct {
	ChainIdentity string
	TxHash        string
	EventIndex    int
}

// Key returns the canonical event key of an observation.
func (o Observation) Key() EventKey {
	return EventKey{
		ChainIdentity: o.ChainIdentity,
		TxHash:        o.TxHash,
		EventIndex:    o.EventIndex,
	}
}

// String renders the key as "identity:txhash:index" for logs and tests.
func (k EventKey) String() string {
	return fmt.Sprintf("%s:%s:%d", k.ChainIdentity, k.TxHash, k.EventIndex)
}

// CanonicalEventKey builds an EventKey with the tx hash normalised for the
// family named by chainIdentity. EVM and Aptos hashes are lowercased 0x-hex;
// TRON tx ids are lowercased hex without prefix; Solana signatures and TON
// base64 hashes keep their exact casing/encoding.
func CanonicalEventKey(chainIdentity, txHash string, eventIndex int) (EventKey, error) {
	identity := strings.TrimSpace(chainIdentity)
	if identity == "" {
		return EventKey{}, errors.New("usdt: chain identity is required")
	}
	if eventIndex < 0 {
		return EventKey{}, errors.New("usdt: event index must be >= 0")
	}
	kind, _, err := splitChainIdentity(identity)
	if err != nil {
		return EventKey{}, err
	}
	hash := strings.TrimSpace(txHash)
	switch kind {
	case KindEVM, KindAptos:
		lower := strings.ToLower(hash)
		if !strings.HasPrefix(lower, "0x") || len(lower) != 66 || !obIsHexString(lower[2:]) {
			return EventKey{}, fmt.Errorf("usdt: %s tx hash %q is not a 32-byte 0x hash", kind, txHash)
		}
		hash = lower
	case KindTron:
		lower := strings.ToLower(strings.TrimPrefix(strings.TrimPrefix(hash, "0x"), "0X"))
		if len(lower) != 64 || !obIsHexString(lower) {
			return EventKey{}, fmt.Errorf("usdt: tron tx id %q is not a 32-byte hex id", txHash)
		}
		hash = lower
	case KindSolana:
		// Base58 signatures are case-sensitive; do not alter them.
		if hash == "" {
			return EventKey{}, errors.New("usdt: solana signature is required")
		}
	case KindTON:
		// Base64 transaction hashes are case-sensitive; do not alter them.
		if hash == "" {
			return EventKey{}, errors.New("usdt: ton transaction hash is required")
		}
	default:
		return EventKey{}, fmt.Errorf("usdt: unsupported chain identity %q", identity)
	}
	return EventKey{ChainIdentity: identity, TxHash: hash, EventIndex: eventIndex}, nil
}

func splitChainIdentity(identity string) (ChainKind, string, error) {
	idx := strings.Index(identity, ":")
	if idx <= 0 || idx == len(identity)-1 {
		return "", "", fmt.Errorf("usdt: malformed chain identity %q", identity)
	}
	kind := ChainKind(identity[:idx])
	ref := identity[idx+1:]
	switch kind {
	case KindEVM, KindTron, KindSolana, KindTON, KindAptos:
		return kind, ref, nil
	default:
		return "", "", fmt.Errorf("usdt: unsupported chain identity %q", identity)
	}
}

// ChainProfile freezes the chain identity and the USDT asset identity for one
// configured network. Values follow the production survey (t_0aa6baa9) and
// the sibling network registry.
//
// NetworkKey is the site-facing canonical key from the payment network list
// (binance, polygon, ethereum, tron, solana, plus the historical plasma); it is
// what MatchInput.NetworkKey and an order's network field compare against, so
// it must stay exactly the canonical string — "bsc" is an accepted input alias
// that resolves to NetworkKey "binance", never a separate key. ChainIdentity
// (Kind:ChainID / Kind:Cluster) is the chain-level identity checked against the
// node so two networks sharing one address can never be confused by address or
// display amount alone.
type ChainProfile struct {
	NetworkKey string
	Kind       ChainKind
	// ChainID is the numeric chain identity for EVM/TRON/Aptos (TON uses
	// its global id), Cluster the Solana cluster name.
	ChainID string
	Cluster string
	// AssetContract is the canonical USDT contract/mint:
	//   EVM: lowercase 0x hex
	//   TRON: base58check T-address (canonicalised to 41-hex payload)
	//   Solana: base58 mint (no prefix)
	//   TON: "0:<64 hex upper>" jetton master
	//   Aptos: 0x+64 hex fungible asset metadata address
	AssetContract string
	AssetDecimals int
	// MinConfirmations is the confirmation floor; finality for a block also
	// needs the chain's own finality signal where the chain exposes one.
	MinConfirmations uint64
	Aliases          []string
}

// Identity returns the chain identity string used in EventKeys.
func (p ChainProfile) Identity() string {
	switch p.Kind {
	case KindEVM, KindTron, KindAptos, KindTON:
		if p.Kind == KindTON {
			return "ton:" + p.ChainID
		}
		return string(p.Kind) + ":" + p.ChainID
	case KindSolana:
		return "solana:" + p.Cluster
	default:
		return string(p.Kind)
	}
}

// ErrObservationBreak marks a read that cannot produce a valid observation:
// wrong chain, wrong asset, reverted tx, non-canonical block, missing log.
var ErrObservationBreak = errors.New("usdt observation rejected")

// RejectionError wraps the exact reason an observation was rejected.
type RejectionError struct {
	Code string
	Msg  string
}

func (e *RejectionError) Error() string { return e.Code + ": " + e.Msg }

// Unwrap lets errors.Is(err, ErrObservationBreak) match every rejection.
func (e *RejectionError) Unwrap() error { return ErrObservationBreak }

// Reject builds a rejection error with a stable code for tests and logs.
func Reject(code, format string, args ...any) error {
	return &RejectionError{Code: code, Msg: fmt.Sprintf(format, args...)}
}

// TransactionObserver is the hash-query surface shared by every family: given
// a user-supplied tx hash it must run the same verification and produce the
// same EventKeys as the scanner.
type TransactionObserver interface {
	Profile() ChainProfile
	VerifyChain(ctx context.Context) error
	VerifyTransaction(ctx context.Context, txHash string, source ObservationSource) ([]Observation, error)
}

// RangeScanner reads all qualifying USDT transfers in a block range for the
// watched addresses (EVM eth_getLogs; TRON contract event API).
type RangeScanner interface {
	ScanRange(ctx context.Context, fromBlock, toBlock uint64, watch []string) ([]Observation, error)
}

// AddressScanner reads transfers received by one canonical receive address
// starting from a block/slot floor (Solana signature+tx path, TON list path,
// Aptos activity path).
type AddressScanner interface {
	ScanAddress(ctx context.Context, address string, fromBlock uint64) ([]Observation, error)
}
