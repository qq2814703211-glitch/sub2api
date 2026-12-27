package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strings"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/usdt"
)

// Settings for the in-site native USDT channel (provider_key=native_usdt).
// They are isolated from PAYMENT_EPUSDT_* so enabling the new channel never
// changes the legacy EPUSDT provider or its existing orders.
const (
	SettingNativeUsdtEnabled           = "PAYMENT_NATIVE_USDT_ENABLED"
	SettingNativeUsdtBalanceMultiplier = "PAYMENT_NATIVE_USDT_BALANCE_MULTIPLIER"
	SettingNativeUsdtFeeRate           = "PAYMENT_NATIVE_USDT_FEE_RATE"
	SettingNativeUsdtMinAmount         = "PAYMENT_NATIVE_USDT_MIN_AMOUNT"
	SettingNativeUsdtMaxAmount         = "PAYMENT_NATIVE_USDT_MAX_AMOUNT"
	SettingNativeUsdtDailyLimit        = "PAYMENT_NATIVE_USDT_DAILY_LIMIT"
	SettingNativeUsdtGraceMinutes      = "PAYMENT_NATIVE_USDT_GRACE_MINUTES"
	SettingNativeUsdtStep              = "PAYMENT_NATIVE_USDT_STEP"
	SettingNativeUsdtMaxTailSteps      = "PAYMENT_NATIVE_USDT_MAX_TAIL_STEPS"
	SettingNativeUsdtCooldownMinutes   = "PAYMENT_NATIVE_USDT_COOLDOWN_MINUTES"
	SettingNativeUsdtNetworks          = "PAYMENT_NATIVE_USDT_NETWORKS"
	SettingNativeUsdtRPC               = "PAYMENT_NATIVE_USDT_RPC"
	SettingNativeUsdtQuoteURL          = "PAYMENT_NATIVE_USDT_QUOTE_URL"
	SettingNativeUsdtQuoteTTLSeconds   = "PAYMENT_NATIVE_USDT_QUOTE_TTL_SECONDS"
)

const (
	defaultNativeUsdtStep            = "0.0001"
	defaultNativeUsdtMaxTailSteps    = 100
	defaultNativeUsdtCooldownMinutes = 15
	defaultNativeUsdtGraceMinutes    = 30
	nativeUsdtConfigSchemaVersion    = 1
)

// NativeUsdtNetworkConfig is the per-network operator configuration. Absent
// entries stay absent; a disabled entry keeps its address for audit; an empty
// address is a valid state that simply yields "no address" exposure.
type NativeUsdtNetworkConfig struct {
	Key              string `json:"key"`
	Enabled          bool   `json:"enabled"`
	ReceiveAddress   string `json:"receive_address"`
	MinConfirmations int    `json:"min_confirmations,omitempty"`
	UpdatedAt        string `json:"updated_at,omitempty"`
	UpdatedBy        string `json:"updated_by,omitempty"`
}

// NativeUsdtNetworkSource distinguishes registry capability from operator
// configuration and live address availability. The checkout/limits API only
// ever exposes networks whose status is "available"; the other states are
// reported to admins so "no usable address" is explicit and never silently
// treated as enabled.
type NativeUsdtNetworkSource struct {
	Network          usdt.Network
	Status           string // available | disabled | no_address | not_configured | unsupported
	AdapterSupport   bool
	Configured       bool
	Enabled          bool
	RPCURLConfigured bool
	AddressOK        bool
	ReceiveAddress   string
	MinConfirmations int
	Step             string
	MaxTailSteps     int
	CooldownMinutes  int
}

const (
	NativeUsdtStatusAvailable     = "available"
	NativeUsdtStatusDisabled      = "disabled"
	NativeUsdtStatusNoAddress     = "no_address"
	NativeUsdtStatusNotConfigured = "not_configured"
	NativeUsdtStatusUnsupported   = "unsupported"
)

// NativeUsdtConfig is the full native USDT channel configuration, versioned so
// an existing order can prove which configuration produced it.
type NativeUsdtConfig struct {
	Enabled            bool
	BalanceMultiplier  float64
	FeeRate            float64
	MinAmount          float64
	MaxAmount          float64
	DailyLimit         float64
	OrderTimeoutMin    int
	MaxPendingOrders   int
	GraceMinutes       int
	Step               string // minimal payable increment in USDT
	MaxTailSteps       int
	CooldownMinutes    int
	QuoteURL           string `json:"-"`
	rpcURLs            map[string]string
	QuoteTTLSeconds    int
	Networks           []NativeUsdtNetworkConfig
	NetworksVersion    int64
	RawNetworksSetting string `json:"-"`
}

// nativeUsdtNetworksDocument is the persisted versioned document.
type nativeUsdtNetworksDocument struct {
	SchemaVersion int                       `json:"schema_version"`
	Version       int64                     `json:"version"`
	Networks      []NativeUsdtNetworkConfig `json:"networks"`
}

func defaultNativeUsdtConfig() *NativeUsdtConfig {
	return &NativeUsdtConfig{
		BalanceMultiplier: 1,
		FeeRate:           0,
		OrderTimeoutMin:   defaultOrderTimeoutMin,
		MaxPendingOrders:  defaultMaxPendingOrders,
		GraceMinutes:      defaultNativeUsdtGraceMinutes,
		Step:              defaultNativeUsdtStep,
		MaxTailSteps:      defaultNativeUsdtMaxTailSteps,
		CooldownMinutes:   defaultNativeUsdtCooldownMinutes,
		QuoteTTLSeconds:   60,
		NetworksVersion:   0,
	}
}

// GetNativeUsdtConfig reads the native USDT settings. A missing setting keeps
// the feature disabled and never alters the rest of the site.
func (s *PaymentConfigService) GetNativeUsdtConfig(ctx context.Context) (*NativeUsdtConfig, error) {
	keys := []string{
		SettingNativeUsdtEnabled, SettingNativeUsdtBalanceMultiplier,
		SettingNativeUsdtFeeRate, SettingNativeUsdtMinAmount, SettingNativeUsdtMaxAmount,
		SettingNativeUsdtDailyLimit, SettingNativeUsdtGraceMinutes,
		SettingNativeUsdtStep, SettingNativeUsdtMaxTailSteps, SettingNativeUsdtCooldownMinutes,
		SettingNativeUsdtNetworks, SettingNativeUsdtRPC, SettingNativeUsdtQuoteURL,
		SettingNativeUsdtQuoteTTLSeconds, SettingOrderTimeoutMinutes, SettingMaxPendingOrders,
	}
	vals, err := s.settingRepo.GetMultiple(ctx, keys)
	if err != nil {
		return nil, fmt.Errorf("get native usdt settings: %w", err)
	}
	cfg := defaultNativeUsdtConfig()
	cfg.Enabled = vals[SettingNativeUsdtEnabled] == "true"
	cfg.BalanceMultiplier = pcParseFloat(vals[SettingNativeUsdtBalanceMultiplier], 1)
	cfg.FeeRate = pcParseFloat(vals[SettingNativeUsdtFeeRate], 0)
	cfg.MinAmount = pcParseFloat(vals[SettingNativeUsdtMinAmount], 0)
	cfg.MaxAmount = pcParseFloat(vals[SettingNativeUsdtMaxAmount], 0)
	cfg.DailyLimit = pcParseFloat(vals[SettingNativeUsdtDailyLimit], 0)
	cfg.OrderTimeoutMin = pcParseInt(vals[SettingOrderTimeoutMinutes], defaultOrderTimeoutMin)
	cfg.MaxPendingOrders = pcParseInt(vals[SettingMaxPendingOrders], defaultMaxPendingOrders)
	cfg.GraceMinutes = pcParseInt(vals[SettingNativeUsdtGraceMinutes], defaultNativeUsdtGraceMinutes)
	cfg.Step = strings.TrimSpace(vals[SettingNativeUsdtStep])
	cfg.MaxTailSteps = pcParseInt(vals[SettingNativeUsdtMaxTailSteps], defaultNativeUsdtMaxTailSteps)
	cfg.CooldownMinutes = pcParseInt(vals[SettingNativeUsdtCooldownMinutes], defaultNativeUsdtCooldownMinutes)
	cfg.QuoteURL, err = s.decryptNativeUsdtSettingValue(vals[SettingNativeUsdtQuoteURL])
	if err != nil {
		return nil, fmt.Errorf("decrypt native usdt quote url: %w", err)
	}
	cfg.QuoteURL = strings.TrimSpace(cfg.QuoteURL)
	cfg.QuoteTTLSeconds = pcParseInt(vals[SettingNativeUsdtQuoteTTLSeconds], 60)
	cfg.RawNetworksSetting = vals[SettingNativeUsdtNetworks]
	cfg.rpcURLs, err = parseNativeUsdtRPCURLs(vals[SettingNativeUsdtRPC])
	if err != nil {
		return nil, fmt.Errorf("parse native usdt rpc setting: %w", err)
	}
	networks, version, err := parseNativeUsdtNetworksDocument(cfg.RawNetworksSetting)
	if err != nil {
		return nil, err
	}
	cfg.Networks = networks
	cfg.NetworksVersion = version
	return cfg, nil
}

func parseNativeUsdtNetworksDocument(raw string) ([]NativeUsdtNetworkConfig, int64, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, 0, nil
	}
	var doc nativeUsdtNetworksDocument
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return nil, 0, fmt.Errorf("parse native usdt networks: %w", err)
	}
	seen := map[string]bool{}
	out := make([]NativeUsdtNetworkConfig, 0, len(doc.Networks))
	for _, entry := range doc.Networks {
		key := strings.ToLower(strings.TrimSpace(entry.Key))
		if key == "" || seen[key] {
			return nil, 0, fmt.Errorf("native usdt networks: duplicate or empty network key %q", entry.Key)
		}
		seen[key] = true
		entry.Key = key
		out = append(out, entry)
	}
	return out, doc.Version, nil
}

// NativeUsdtNetworkStates resolves every registry network to its exposure
// status, keeping "adapter can do it", "operator configured it" and "a usable
// address exists" strictly separate.
func (s *PaymentConfigService) NativeUsdtNetworkStates(cfg *NativeUsdtConfig) []NativeUsdtNetworkSource {
	if cfg == nil {
		cfg = defaultNativeUsdtConfig()
	}
	byKey := make(map[string]NativeUsdtNetworkConfig, len(cfg.Networks))
	for _, entry := range cfg.Networks {
		byKey[strings.ToLower(strings.TrimSpace(entry.Key))] = entry
	}
	states := make([]NativeUsdtNetworkSource, 0, len(usdt.All()))
	for _, network := range usdt.All() {
		st := NativeUsdtNetworkSource{Network: network, AdapterSupport: network.Supports()}
		st.Step = cfg.Step
		if st.Step == "" {
			st.Step = defaultNativeUsdtStep
		}
		st.MaxTailSteps = cfg.MaxTailSteps
		if st.MaxTailSteps <= 0 {
			st.MaxTailSteps = defaultNativeUsdtMaxTailSteps
		}
		st.CooldownMinutes = cfg.CooldownMinutes
		if st.CooldownMinutes <= 0 {
			st.CooldownMinutes = defaultNativeUsdtCooldownMinutes
		}
		st.MinConfirmations = network.DefaultMinConfirmations
		entry, ok := byKey[network.Key]
		st.Configured = ok
		st.RPCURLConfigured = cfg.nativeUsdtRPCURL(network.Key, cfg.NetworksVersion) != ""
		if ok {
			st.Enabled = entry.Enabled
			st.ReceiveAddress = strings.TrimSpace(entry.ReceiveAddress)
			if entry.MinConfirmations > 0 {
				st.MinConfirmations = entry.MinConfirmations
			}
			st.AddressOK = st.ReceiveAddress != "" && isValidNativeUsdtReceiveAddress(network, st.ReceiveAddress)
		}
		switch {
		case !st.AdapterSupport:
			st.Status = NativeUsdtStatusUnsupported
		case !st.Configured:
			st.Status = NativeUsdtStatusNotConfigured
		case !st.Enabled:
			st.Status = NativeUsdtStatusDisabled
		case !st.AddressOK:
			st.Status = NativeUsdtStatusNoAddress
		default:
			st.Status = NativeUsdtStatusAvailable
		}
		states = append(states, st)
	}
	return states
}

func isValidNativeUsdtReceiveAddress(network usdt.Network, address string) bool {
	recipient, err := network.CanonicalAddress(address)
	if err != nil {
		return false
	}
	contract, err := network.CanonicalContract(network.AssetContract)
	return err == nil && recipient != contract
}

// NativeUsdtAvailableNetworks returns only the networks that may create new
// orders right now: adapter capable, configured enabled, and holding a valid
// canonical receive address. A disabled network keeps its disabled state; a
// missing address is reported as no_address instead of being published with a
// stale or disabled EPUSDT address.
func (s *PaymentConfigService) NativeUsdtAvailableNetworks(cfg *NativeUsdtConfig) []NativeUsdtNetworkSource {
	out := make([]NativeUsdtNetworkSource, 0, len(usdt.All()))
	for _, st := range s.NativeUsdtNetworkStates(cfg) {
		if st.Status == NativeUsdtStatusAvailable {
			out = append(out, st)
		}
	}
	return out
}

// NativeUsdtAdminNetworkView is the redacted admin view: it carries no RPC
// credentials and no secret query parameters.
type NativeUsdtAdminNetworkView struct {
	Key              string `json:"key"`
	DisplayName      string `json:"display_name"`
	Family           string `json:"family"`
	ChainIdentity    string `json:"chain_identity"`
	AssetContract    string `json:"asset_contract"`
	AssetDecimals    int    `json:"asset_decimals"`
	Status           string `json:"status"`
	AdapterSupport   bool   `json:"adapter_support"`
	Configured       bool   `json:"configured"`
	Enabled          bool   `json:"enabled"`
	RPCURLConfigured bool   `json:"rpc_url_configured"`
	AddressOK        bool   `json:"address_ok"`
	ReceiveAddress   string `json:"receive_address,omitempty"`
	MinConfirmations int    `json:"min_confirmations"`
}

func (s *PaymentConfigService) NativeUsdtAdminNetworks(cfg *NativeUsdtConfig) []NativeUsdtAdminNetworkView {
	states := s.NativeUsdtNetworkStates(cfg)
	out := make([]NativeUsdtAdminNetworkView, 0, len(states))
	for _, st := range states {
		out = append(out, NativeUsdtAdminNetworkView{
			Key:              st.Network.Key,
			DisplayName:      st.Network.DisplayName,
			Family:           string(st.Network.Family),
			ChainIdentity:    st.Network.Identity(),
			AssetContract:    st.Network.AssetContract,
			AssetDecimals:    st.Network.AssetDecimals,
			Status:           st.Status,
			AdapterSupport:   st.AdapterSupport,
			Configured:       st.Configured,
			Enabled:          st.Enabled,
			RPCURLConfigured: st.RPCURLConfigured,
			AddressOK:        st.AddressOK,
			ReceiveAddress:   st.ReceiveAddress,
			MinConfirmations: st.MinConfirmations,
		})
	}
	return out
}

// NativeUsdtNetworkUpdate is a per-network patch. Nil fields mean "not
// provided" and leave the stored value untouched; an explicit empty address
// clears it; Enabled=false keeps the address but stops new orders.
type NativeUsdtNetworkUpdate struct {
	ReceiveAddress   *string `json:"receive_address"`
	Enabled          *bool   `json:"enabled"`
	MinConfirmations *int    `json:"min_confirmations"`
	RPCURL           *string `json:"rpc_url"`
	ClearRPCURL      bool    `json:"clear_rpc_url"`
}

// UpdateNativeUsdtNetworks updates only the specified network settings.
func (s *PaymentConfigService) UpdateNativeUsdtNetworks(ctx context.Context, patch map[string]NativeUsdtNetworkUpdate, actor string) (int64, error) {
	if len(patch) == 0 {
		return 0, infraerrors.BadRequest("INVALID_INPUT", "no network patch supplied")
	}
	cfg, err := s.UpdateNativeUsdtSettings(ctx, NativeUsdtSettingsPatch{Networks: patch}, actor)
	if err != nil {
		return 0, err
	}
	return cfg.NetworksVersion, nil
}

func patchNativeUsdtNetworksDocument(raw string, patch map[string]NativeUsdtNetworkUpdate, actor string) (string, int64, error) {
	doc := nativeUsdtNetworksDocument{SchemaVersion: nativeUsdtConfigSchemaVersion}
	if strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &doc); err != nil {
			return "", 0, fmt.Errorf("parse native usdt networks: %w", err)
		}
	}
	index := map[string]int{}
	for i, entry := range doc.Networks {
		index[strings.ToLower(strings.TrimSpace(entry.Key))] = i
	}
	now := time.Now().UTC().Format(time.RFC3339)
	patched := make(map[string]bool, len(patch))
	for rawKey, update := range patch {
		key := strings.ToLower(strings.TrimSpace(rawKey))
		network, resolveErr := usdt.Resolve(key)
		if resolveErr != nil {
			return "", 0, infraerrors.BadRequest("UNKNOWN_USDT_NETWORK", "unknown usdt network").
				WithMetadata(map[string]string{"network": rawKey})
		}
		if patched[network.Key] {
			return "", 0, infraerrors.BadRequest("DUPLICATE_USDT_NETWORK", "network has multiple updates").
				WithMetadata(map[string]string{"network": network.Key})
		}
		patched[network.Key] = true
		if update.ReceiveAddress != nil {
			addr := strings.TrimSpace(*update.ReceiveAddress)
			if addr != "" && !isValidNativeUsdtReceiveAddress(network, addr) {
				return "", 0, infraerrors.BadRequest("INVALID_USDT_ADDRESS", "invalid receive address for "+network.Key).
					WithMetadata(map[string]string{"network": network.Key})
			}
		}
		if update.RPCURL != nil && strings.TrimSpace(*update.RPCURL) != "" {
			parsed, err := url.Parse(strings.TrimSpace(*update.RPCURL))
			if err != nil || parsed.Host == "" || parsed.Scheme != "http" && parsed.Scheme != "https" {
				return "", 0, infraerrors.BadRequest("INVALID_USDT_RPC_URL", "rpc_url must be an HTTP or HTTPS endpoint").
					WithMetadata(map[string]string{"network": network.Key})
			}
		}
		if update.MinConfirmations != nil && (*update.MinConfirmations < 1 || *update.MinConfirmations > 1000) {
			return "", 0, infraerrors.BadRequest("INVALID_CONFIRMATIONS", "min_confirmations must be between 1 and 1000")
		}
		i, exists := index[network.Key]
		if !exists {
			doc.Networks = append(doc.Networks, NativeUsdtNetworkConfig{Key: network.Key})
			i = len(doc.Networks) - 1
			index[network.Key] = i
		}
		entry := &doc.Networks[i]
		if update.ReceiveAddress != nil {
			entry.ReceiveAddress = strings.TrimSpace(*update.ReceiveAddress)
		}
		if update.Enabled != nil {
			entry.Enabled = *update.Enabled
		}
		if update.MinConfirmations != nil {
			entry.MinConfirmations = *update.MinConfirmations
		}
		entry.UpdatedAt = now
		entry.UpdatedBy = actor
	}
	doc.SchemaVersion = nativeUsdtConfigSchemaVersion
	doc.Version++
	encoded, err := json.Marshal(doc)
	if err != nil {
		return "", 0, fmt.Errorf("encode native usdt networks: %w", err)
	}
	return string(encoded), doc.Version, nil
}

const nativeUsdtEncryptedValuePrefix = "enc:v1:"
const nativeUsdtRPCDisabledValue = "disabled:v1"

func (s *PaymentConfigService) encryptNativeUsdtSettingValue(value string) (string, error) {
	if s.nativeUsdtEncryptor == nil {
		return "", errors.New("native usdt secret encryptor unavailable")
	}
	ciphertext, err := s.nativeUsdtEncryptor.Encrypt(value)
	if err != nil {
		return "", err
	}
	return nativeUsdtEncryptedValuePrefix + ciphertext, nil
}

func (s *PaymentConfigService) decryptNativeUsdtSettingValue(value string) (string, error) {
	if !strings.HasPrefix(value, nativeUsdtEncryptedValuePrefix) {
		return value, nil
	}
	if s.nativeUsdtEncryptor == nil {
		return "", errors.New("native usdt secret decryptor unavailable")
	}
	return s.nativeUsdtEncryptor.Decrypt(strings.TrimPrefix(value, nativeUsdtEncryptedValuePrefix))
}

// parseNativeUsdtRPCURLs accepts legacy wildcard URLs and per-network maps.
// Encrypted entries stay opaque until their network is read.
func parseNativeUsdtRPCURLs(raw string) (map[string]string, error) {
	urls := map[string]string{}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return urls, nil
	}
	if !strings.HasPrefix(trimmed, "{") {
		return map[string]string{"*": trimmed}, nil
	}
	if err := json.Unmarshal([]byte(trimmed), &urls); err != nil {
		return nil, err
	}
	normalized := make(map[string]string, len(urls))
	for key, value := range urls {
		normalized[strings.ToLower(strings.TrimSpace(key))] = strings.TrimSpace(value)
	}
	return normalized, nil
}

func (cfg *NativeUsdtConfig) nativeUsdtRPCURL(networkKey string, version int64) string {
	urls := cfg.rpcURLs
	endpoint := urls[fmt.Sprintf("%s@%d", networkKey, version)]
	if endpoint == "" {
		endpoint = urls[fmt.Sprintf("*@%d", version)]
	}
	if endpoint == "" {
		endpoint = urls[networkKey]
	}
	if endpoint == "" {
		endpoint = urls["*"]
	}
	if endpoint == nativeUsdtRPCDisabledValue {
		return ""
	}
	return endpoint
}

// Legacy intents stored a fixed config_version and the actual network
// version in the order snapshot. Only the version is read from the snapshot.
func nativeUsdtIntentRPCVersion(intent *NativeUsdtIntentRecord, snapshot map[string]any) int64 {
	if intent.SnapshotVersion == 1 {
		switch version := snapshot["networks_version"].(type) {
		case float64:
			return int64(version)
		case int64:
			return version
		}
	}
	return intent.ConfigVersion
}

// validateNativeUsdtSettings validates the operator-editable scalar settings.
func validateNativeUsdtSettings(cfg *NativeUsdtConfig) error {
	if math.IsNaN(cfg.BalanceMultiplier) || math.IsInf(cfg.BalanceMultiplier, 0) || cfg.BalanceMultiplier <= 0 {
		return infraerrors.BadRequest("INVALID_NATIVE_USDT_BALANCE_MULTIPLIER", "balance multiplier must be greater than 0")
	}
	if cfg.FeeRate < 0 || cfg.FeeRate > 100 {
		return infraerrors.BadRequest("INVALID_NATIVE_USDT_FEE_RATE", "fee rate must be between 0 and 100")
	}
	if cfg.MinAmount < 0 || cfg.MaxAmount < 0 || cfg.DailyLimit < 0 {
		return infraerrors.BadRequest("INVALID_NATIVE_USDT_SETTING", "amount limits must be non-negative")
	}
	if cfg.MaxAmount > 0 && cfg.MinAmount > cfg.MaxAmount {
		return infraerrors.BadRequest("INVALID_NATIVE_USDT_SETTING", "minimum amount exceeds maximum")
	}
	if cfg.GraceMinutes < 0 || cfg.GraceMinutes > 1440 {
		return infraerrors.BadRequest("INVALID_NATIVE_USDT_GRACE_MINUTES", "grace must be between 0 and 1440 minutes")
	}
	if cfg.MaxTailSteps < 1 || cfg.MaxTailSteps > 10000 {
		return infraerrors.BadRequest("INVALID_NATIVE_USDT_MAX_TAIL_STEPS", "max tail steps must be between 1 and 10000")
	}
	if cfg.CooldownMinutes < 0 || cfg.CooldownMinutes > 1440 {
		return infraerrors.BadRequest("INVALID_NATIVE_USDT_COOLDOWN_MINUTES", "cooldown must be between 0 and 1440 minutes")
	}
	if _, err := parseNativeUsdtStep(cfg.Step); err != nil {
		return infraerrors.BadRequest("INVALID_NATIVE_USDT_STEP", "native usdt step is invalid")
	}
	return nil
}
