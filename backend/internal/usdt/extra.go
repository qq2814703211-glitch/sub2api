package usdt

import (
	"errors"
)

// ErrNotImplemented marks a skeleton adapter method. Removed as adapters land.
var ErrNotImplemented = errors.New("usdt: not implemented")

// TronAdapter reads the TRON mainnet USDT (TRC20) chain.
type TronAdapter struct {
	profile ChainProfile
	api     *RPCClient // TronGrid JSON-RPC base (https://api.trongrid.io)
	// PageBlocks bounds one contract-events scan page.
	PageBlocks uint64
	// scanGaps collects undecided candidate transfers for a window retry.
	scanGaps []ScanGap
}

// NewTronAdapter builds a TRON adapter bound to mainnet USDT.
func NewTronAdapter(api *RPCClient) *TronAdapter {
	return &TronAdapter{profile: tronProfile, api: api, PageBlocks: 200}
}

// Profile returns the TRON chain/asset profile.
func (a *TronAdapter) Profile() ChainProfile { return a.profile }

// SolanaAdapter reads Solana mainnet-beta USDT (SPL).
type SolanaAdapter struct {
	profile ChainProfile
	rpc     *RPCClient
	// MaxSignatures bounds one getSignaturesForAddress page size.
	MaxSignatures int
	// MaxSignaturePages bounds how many pages one token account may be
	// walked back before the scan reports itself incomplete.
	MaxSignaturePages int
	// scanGaps collects undecided candidate transfers for a window retry.
	scanGaps []ScanGap
}

// NewSolanaAdapter builds a Solana adapter bound to mainnet-beta USDT.
func NewSolanaAdapter(rpc *RPCClient) *SolanaAdapter {
	return &SolanaAdapter{profile: solanaProfile, rpc: rpc, MaxSignatures: 100, MaxSignaturePages: 200}
}

// Profile returns the Solana chain/asset profile.
func (a *SolanaAdapter) Profile() ChainProfile { return a.profile }

// Profiles for the non-EVM networks configured for in-site payment. TON and
// Aptos are NOT configured for checkout and carry no merchant wallet; they are
// intentionally outside this module's adapter set (only kept as reference
// notes in the lane evidence).
var (
	tronProfile = ChainProfile{
		NetworkKey:       "tron",
		Kind:             KindTron,
		ChainID:          "728126428",
		AssetContract:    "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t",
		AssetDecimals:    6,
		MinConfirmations: 1,
		Aliases:          []string{"trc20", "tron-mainnet"},
	}
	solanaProfile = ChainProfile{
		NetworkKey:       "solana",
		Kind:             KindSolana,
		Cluster:          "mainnet-beta",
		AssetContract:    "Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB",
		AssetDecimals:    6,
		MinConfirmations: 1,
		Aliases:          []string{"sol", "spl"},
	}
)

// AllProfiles returns every chain profile this module can observe: the five
// configured payment networks (binance, polygon, ethereum, tron, solana) plus
// the historically enabled plasma chain. Capability coverage is separate from
// whether a network is currently allowed to collect payments.
func AllProfiles() []ChainProfile {
	out := []ChainProfile{}
	for _, key := range []string{"binance", "polygon", "ethereum", "plasma"} {
		p, _ := EVMProfile(key)
		out = append(out, p)
	}
	out = append(out, tronProfile, solanaProfile)
	return out
}

// ExtraProfiles returns profiles outside EVM that get their own adapter
// (never generalised through the EVM path).
func ExtraProfiles() []ChainProfile {
	return []ChainProfile{tronProfile, solanaProfile}
}

// CoverageGap returns the configured keys that have no implemented adapter.
// supported reports which network keys the adapter layer can serve.
func CoverageGap(configured []string, supported map[string]bool) []string {
	gap := []string{}
	for _, c := range configured {
		key := c
		if p, err := EVMProfile(c); err == nil {
			key = p.NetworkKey
		}
		if !supported[key] {
			gap = append(gap, c)
		}
	}
	return gap
}

// SupportedNetworks reports which site keys the adapter layer implements.
func SupportedNetworks() map[string]bool {
	out := map[string]bool{}
	for _, p := range AllProfiles() {
		if p.SupportsObservation() {
			out[p.NetworkKey] = true
		}
	}
	return out
}

// SupportsObservation reports whether the adapter layer can observe this
// network's transfers (chain identity, asset contract and decimals frozen).
func (p ChainProfile) SupportsObservation() bool {
	if p.NetworkKey == "" || p.AssetContract == "" || p.AssetDecimals <= 0 {
		return false
	}
	switch p.Kind {
	case KindEVM, KindTron:
		return p.ChainID != ""
	case KindSolana:
		return p.Cluster == "mainnet-beta"
	default:
		return false
	}
}

// AdapterFor builds a TransactionObserver for a configured site key with its
// RPC client (one endpoint per chain).
func AdapterFor(network string, rpc *RPCClient) (TransactionObserver, error) {
	if p, err := EVMProfile(network); err == nil {
		return NewEVMAdapter(p.NetworkKey, rpc)
	}
	switch network {
	case "tron":
		return NewTronAdapter(rpc), nil
	case "solana":
		return NewSolanaAdapter(rpc), nil
	}
	return nil, Reject("unknown_network", "no adapter for network %q", network)
}
