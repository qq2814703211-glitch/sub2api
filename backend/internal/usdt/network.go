// Package usdt holds the canonical network identities used by the in-site
// native USDT payment flow (provider_key=native_usdt).
//
// This file is deliberately limited to pure network identity data and
// validation helpers: no RPC calls, no scanner state, no wallet/key material.
// Values are taken from the production survey (t_0aa6baa9) and public chain
// specifications; the site key follows the operator-facing names
// (binance/polygon/ethereum/plasma/tron/solana) while aliases such as "bsc",
// "trc20", "erc20" and "spl" resolve to the same identity so a network can
// never be registered twice under two labels.
package usdt

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// ChainFamily identifies the address/event model. TRON and Solana must never be
// treated as EVM clones.
type ChainFamily string

const (
	FamilyEVM    ChainFamily = "evm"
	FamilyTron   ChainFamily = "tron"
	FamilySolana ChainFamily = "solana"
)

// Network is one canonical chain identity plus the USDT asset it carries.
type Network struct {
	// Key is the site-facing network key stored in orders and settings
	// (binance, polygon, ethereum, plasma, tron, solana).
	Key string
	// DisplayName is the operator-visible label.
	DisplayName string
	// Family selects the address format and event adapter.
	Family ChainFamily
	// ChainID is the numeric chain identity (EVM chain id, TRON mainnet id),
	// or empty when the cluster identity is what names the chain (Solana).
	ChainID string
	// Cluster is the cluster/genesis identity for non-EVM chains whose
	// identity is not a numeric chain id ("mainnet-beta" for Solana).
	Cluster string
	// AssetSymbol is the settleable token symbol. Only USDT is accepted.
	AssetSymbol string
	// AssetContract is the canonical token contract (lowercase 0x-hex for
	// EVM, base58 mint/contract for TRON and Solana).
	AssetContract string
	// AssetDecimals is the token precision stored on-chain.
	AssetDecimals int
	// DefaultMinConfirmations is the observed production confirmation floor;
	// operators may raise it per network but every settled transfer still
	// needs finality under that network's adapter.
	DefaultMinConfirmations int
	// Aliases are legacy labels that resolve to this network (e.g. bsc for
	// binance, trc20 for tron). They exist so two labels cannot create two
	// distinct slots for the same chain.
	Aliases []string
}

// networkRegistry is the frozen list of chains this site supports. Order is
// deterministic for exposition (checkout-info, settings round-trips).
var networkRegistry = []Network{
	{
		Key:                     "binance",
		DisplayName:             "BSC",
		Family:                  FamilyEVM,
		ChainID:                 "56",
		AssetSymbol:             "USDT",
		AssetContract:           "0x55d398326f99059ff775485246999027b3197955",
		AssetDecimals:           18,
		DefaultMinConfirmations: 3,
		Aliases:                 []string{"bsc", "bnb", "bep20"},
	},
	{
		Key:                     "polygon",
		DisplayName:             "Polygon",
		Family:                  FamilyEVM,
		ChainID:                 "137",
		AssetSymbol:             "USDT",
		AssetContract:           "0xc2132d05d31c914a87c6611c10748aeb04b58e8f",
		AssetDecimals:           6,
		DefaultMinConfirmations: 3,
		Aliases:                 []string{"polygon-pos", "matic", "pos"},
	},
	{
		Key:                     "ethereum",
		DisplayName:             "Ethereum",
		Family:                  FamilyEVM,
		ChainID:                 "1",
		AssetSymbol:             "USDT",
		AssetContract:           "0xdac17f958d2ee523a2206206994597c13d831ec7",
		AssetDecimals:           6,
		DefaultMinConfirmations: 3,
		Aliases:                 []string{"eth", "erc20", "mainnet"},
	},
	{
		Key:                     "plasma",
		DisplayName:             "Plasma",
		Family:                  FamilyEVM,
		ChainID:                 "9745",
		AssetSymbol:             "USDT",
		AssetContract:           "0xb8ce59fc3717ada4c02eadf9682a9e934f625ebb",
		AssetDecimals:           6,
		DefaultMinConfirmations: 1,
		Aliases:                 []string{"plasma-mainnet"},
	},
	{
		Key:                     "tron",
		DisplayName:             "TRON",
		Family:                  FamilyTron,
		ChainID:                 "728126428",
		AssetSymbol:             "USDT",
		AssetContract:           "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t",
		AssetDecimals:           6,
		DefaultMinConfirmations: 1,
		Aliases:                 []string{"trc20", "tron-mainnet"},
	},
	{
		Key:                     "solana",
		DisplayName:             "Solana",
		Family:                  FamilySolana,
		Cluster:                 "mainnet-beta",
		AssetSymbol:             "USDT",
		AssetContract:           "Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB",
		AssetDecimals:           6,
		DefaultMinConfirmations: 1,
		Aliases:                 []string{"sol", "spl"},
	},
}

// All returns a copy of the supported network registry in deterministic order.
func All() []Network {
	out := make([]Network, len(networkRegistry))
	copy(out, networkRegistry)
	return out
}

// Keys returns the canonical keys in registry order.
func Keys() []string {
	out := make([]string, 0, len(networkRegistry))
	for _, n := range networkRegistry {
		out = append(out, n.Key)
	}
	return out
}

// ErrUnknownNetwork reports a label that resolves to no supported chain.
var ErrUnknownNetwork = errors.New("unknown usdt network")

// Resolve maps a site key or alias to its canonical network.
// Matching is case-insensitive and whitespace-trimmed; an alias never maps to
// two networks (registry build asserts that in tests).
func Resolve(raw string) (Network, error) {
	label := strings.ToLower(strings.TrimSpace(raw))
	if label == "" {
		return Network{}, ErrUnknownNetwork
	}
	for _, n := range networkRegistry {
		if n.Key == label {
			return n, nil
		}
		for _, alias := range n.Aliases {
			if alias == label {
				return n, nil
			}
		}
	}
	return Network{}, fmt.Errorf("%w: %q", ErrUnknownNetwork, raw)
}

// MustResolve returns the network for key or panics. Only for constant labels
// compiled into the binary; never for user input.
func MustResolve(key string) Network {
	n, err := Resolve(key)
	if err != nil {
		panic(err)
	}
	return n
}

// Identity returns the chain identity string used in uniqueness keys:
// "evm:<chain id>", "tron:<chain id>", "solana:<cluster>".
func (n Network) Identity() string {
	switch n.Family {
	case FamilyEVM, FamilyTron:
		return string(n.Family) + ":" + n.ChainID
	case FamilySolana:
		return string(n.Family) + ":" + n.Cluster
	default:
		return string(n.Family)
	}
}

// Supports reports whether the network's adapter can observe its chain. All
// registered networks are expected to be supported; an unsupported family
// must be rejected instead of silently mapped onto EVM.
func (n Network) Supports() bool {
	switch n.Family {
	case FamilyEVM, FamilyTron, FamilySolana:
		return n.Key != "" && n.AssetContract != "" && n.AssetDecimals > 0
	default:
		return false
	}
}

// ValidateAsset verifies a configured asset against the canonical registry.
// A wrong symbol, a contract of the same name on another chain, or a wrong
// precision is rejected rather than coerced.
func (n Network) ValidateAsset(symbol, contract string, decimals int) error {
	if !strings.EqualFold(strings.TrimSpace(symbol), n.AssetSymbol) {
		return fmt.Errorf("usdt network %s: asset symbol %q is not %s", n.Key, symbol, n.AssetSymbol)
	}
	canonical, err := n.CanonicalContract(contract)
	if err != nil {
		return err
	}
	if canonical == "" {
		// Empty asset contract is not a valid "don't care" value: the USDT
		// contract/mint must always be confirmed explicitly.
		return fmt.Errorf("usdt network %s: asset contract is required", n.Key)
	}
	registered, err := n.CanonicalContract(n.AssetContract)
	if err != nil || canonical != registered {
		return fmt.Errorf("usdt network %s: asset contract %s is not the canonical %s", n.Key, canonical, n.AssetContract)
	}
	if decimals != n.AssetDecimals {
		return fmt.Errorf("usdt network %s: asset decimals %d != %d", n.Key, decimals, n.AssetDecimals)
	}
	return nil
}

// CanonicalContract normalises a configured token contract/mint and validates
// its shape. EVM addresses are 0x + 40 hex (lowercased); TRON contracts are
// base58check T-addresses; Solana mints are base58 32-byte keys (case-sensitive).
func (n Network) CanonicalContract(raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", nil
	}
	switch n.Family {
	case FamilyEVM:
		lower := strings.ToLower(value)
		if !isHexAddress(lower) {
			return "", fmt.Errorf("usdt network %s: contract %q is not an EVM address", n.Key, raw)
		}
		return lower, nil
	case FamilyTron:
		return CanonicalTronAddress(value)
	case FamilySolana:
		if _, err := decodeBase58(value); err != nil || len(mustBase58(value)) != 32 {
			return "", fmt.Errorf("usdt network %s: mint %q is not a Solana address", n.Key, raw)
		}
		return value, nil
	default:
		return "", fmt.Errorf("usdt network %s: unsupported family", n.Key)
	}
}

// ValidateCluster rejects a cluster that does not match the network identity.
// EVM and TRON have no cluster: only an empty value is accepted. Solana
// requires exactly mainnet-beta.
func (n Network) ValidateCluster(cluster string) error {
	value := strings.TrimSpace(cluster)
	switch n.Family {
	case FamilySolana:
		if value != n.Cluster {
			return fmt.Errorf("usdt network %s: cluster %q must be %q", n.Key, cluster, n.Cluster)
		}
		return nil
	default:
		if value != "" {
			return fmt.Errorf("usdt network %s: unexpected cluster %q", n.Key, cluster)
		}
		return nil
	}
}

// ValidateChainID rejects a chain id that does not match the canonical
// identity. An empty value is allowed (identity is supplied by the registry);
// a wrong value is rejected so a mis-pointed RPC cannot be saved.
func (n Network) ValidateChainID(chainID string) error {
	value := strings.TrimSpace(chainID)
	if value == "" {
		return nil
	}
	if n.ChainID == "" || value != n.ChainID {
		return fmt.Errorf("usdt network %s: chain_id %q must be %q", n.Key, chainID, n.ChainID)
	}
	return nil
}

// CanonicalAddress normalises a receive address into the canonical form used
// in uniqueness keys and stored on the intent. It is encoding-agnostic per
// family:
//   - EVM: lowercase 0x-hex (checksum casing is dropped)
//   - TRON: lowercase hex of the 21-byte payload (41-prefixed), so the
//     base58 T-address and the raw hex form normalise to one value
//   - Solana: the base58 string itself (case-sensitive; never lowercased)
func (n Network) CanonicalAddress(raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", fmt.Errorf("usdt network %s: receive address is required", n.Key)
	}
	switch n.Family {
	case FamilyEVM:
		lower := strings.ToLower(value)
		if !isHexAddress(lower) {
			return "", fmt.Errorf("usdt network %s: %q is not an EVM address", n.Key, raw)
		}
		return lower, nil
	case FamilyTron:
		return CanonicalTronAddress(value)
	case FamilySolana:
		decoded, err := decodeBase58(value)
		if err != nil || len(decoded) != 32 {
			return "", fmt.Errorf("usdt network %s: %q is not a Solana address", n.Key, raw)
		}
		return value, nil
	default:
		return "", fmt.Errorf("usdt network %s: unsupported family", n.Key)
	}
}

// CanonicalTronAddress accepts a base58check T-address or a 21-byte 41-prefixed
// hex address and returns the lowercase 41-prefixed hex payload.
func CanonicalTronAddress(raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", errors.New("tron address is required")
	}
	if strings.HasPrefix(strings.ToLower(value), "0x") || isHexString(value) {
		hexPart := strings.TrimPrefix(strings.TrimPrefix(value, "0x"), "0X")
		if len(hexPart) != 42 || !isHexString(hexPart) {
			return "", fmt.Errorf("tron address %q is not a 21-byte hex address", raw)
		}
		lower := strings.ToLower(hexPart)
		if !strings.HasPrefix(lower, "41") {
			return "", fmt.Errorf("tron address %q must start with 41", raw)
		}
		return lower, nil
	}
	decoded, err := decodeBase58Check(value)
	if err != nil {
		return "", fmt.Errorf("tron address %q: %w", raw, err)
	}
	if len(decoded) != 21 || decoded[0] != 0x41 {
		return "", fmt.Errorf("tron address %q is not a mainnet T-address", raw)
	}
	return hex.EncodeToString(decoded), nil
}

func isHexAddress(value string) bool {
	if len(value) != 42 || !strings.HasPrefix(value, "0x") {
		return false
	}
	return isHexString(value[2:])
}

func isHexString(value string) bool {
	if value == "" {
		return false
	}
	for _, ch := range value {
		switch {
		case ch >= '0' && ch <= '9', ch >= 'a' && ch <= 'f', ch >= 'A' && ch <= 'F':
		default:
			return false
		}
	}
	return true
}

const base58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

// decodeBase58 decodes a base58 string (Bitcoin alphabet).
func decodeBase58(value string) ([]byte, error) {
	if value == "" {
		return nil, errors.New("empty base58 value")
	}
	result := []byte{}
	for _, ch := range value {
		idx := strings.IndexRune(base58Alphabet, ch)
		if idx < 0 {
			return nil, fmt.Errorf("invalid base58 character %q", ch)
		}
		carry := idx
		for i := len(result) - 1; i >= 0; i-- {
			carry += int(result[i]) * 58
			result[i] = byte(carry & 0xff)
			carry >>= 8
		}
		for carry > 0 {
			result = append([]byte{byte(carry & 0xff)}, result...)
			carry >>= 8
		}
	}
	// Leading '1's encode leading zero bytes.
	zeros := 0
	for zeros < len(value) && value[zeros] == '1' {
		zeros++
	}
	out := make([]byte, zeros+len(result))
	copy(out[zeros:], result)
	return out, nil
}

func mustBase58(value string) []byte {
	decoded, _ := decodeBase58(value)
	return decoded
}

// decodeBase58Check decodes and verifies a 4-byte double-SHA256 checksum.
func decodeBase58Check(value string) ([]byte, error) {
	decoded, err := decodeBase58(value)
	if err != nil {
		return nil, err
	}
	if len(decoded) < 5 {
		return nil, errors.New("decoded value too short")
	}
	payload := decoded[:len(decoded)-4]
	checksum := decoded[len(decoded)-4:]
	first := sha256.Sum256(payload)
	second := sha256.Sum256(first[:])
	if !equalBytes(checksum, second[:4]) {
		return nil, errors.New("checksum mismatch")
	}
	return payload, nil
}

func equalBytes(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
