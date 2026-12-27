package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/usdt"
)

// NativeUsdtSettingsPatch is the admin-facing partial update of the in-site
// USDT channel. Nil fields keep their stored value; ExpectedVersion is the
// optimistic lock on the versioned network document and is compared against
// the version read before the update.
type NativeUsdtSettingsPatch struct {
	QuoteURL          *string
	ClearQuoteURL     bool
	QuoteTTLSeconds   *int
	ExpectedVersion   *int64
	Enabled           *bool
	BalanceMultiplier *float64
	FeeRate           *float64
	MinAmount         *float64
	MaxAmount         *float64
	DailyLimit        *float64
	GraceMinutes      *int
	Step              *string
	MaxTailSteps      *int
	CooldownMinutes   *int
	Networks          map[string]NativeUsdtNetworkUpdate
}

type nativeUsdtSettingsCAS interface {
	CompareAndSetNativeUsdtSettings(context.Context, string, map[string]string) (bool, error)
}

// UpdateNativeUsdtSettings writes the scalar settings and/or the versioned
// network document. Only the fields supplied are written; a version mismatch
// returns 409 so a concurrent admin edit is never silently overwritten.
func (s *PaymentConfigService) UpdateNativeUsdtSettings(ctx context.Context, patch NativeUsdtSettingsPatch, actor string) (*NativeUsdtConfig, error) {
	current, err := s.GetNativeUsdtConfig(ctx)
	if err != nil {
		return nil, err
	}
	if patch.ExpectedVersion != nil && *patch.ExpectedVersion != current.NetworksVersion {
		return nil, infraerrors.Conflict("NATIVE_USDT_VERSION_CONFLICT",
			"native usdt settings were changed by someone else, reload and retry").
			WithMetadata(map[string]string{
				"expected_version": fmt.Sprintf("%d", *patch.ExpectedVersion),
				"current_version":  fmt.Sprintf("%d", current.NetworksVersion),
			})
	}
	next := *current
	if patch.Enabled != nil {
		next.Enabled = *patch.Enabled
	}
	if patch.BalanceMultiplier != nil {
		next.BalanceMultiplier = *patch.BalanceMultiplier
	}
	if patch.FeeRate != nil {
		next.FeeRate = *patch.FeeRate
	}
	if patch.MinAmount != nil {
		next.MinAmount = *patch.MinAmount
	}
	if patch.MaxAmount != nil {
		next.MaxAmount = *patch.MaxAmount
	}
	if patch.DailyLimit != nil {
		next.DailyLimit = *patch.DailyLimit
	}
	if patch.GraceMinutes != nil {
		next.GraceMinutes = *patch.GraceMinutes
	}
	if patch.Step != nil {
		next.Step = strings.TrimSpace(*patch.Step)
	}
	if patch.MaxTailSteps != nil {
		next.MaxTailSteps = *patch.MaxTailSteps
	}
	if patch.CooldownMinutes != nil {
		next.CooldownMinutes = *patch.CooldownMinutes
	}
	if patch.ClearQuoteURL {
		next.QuoteURL = ""
	} else if patch.QuoteURL != nil && strings.TrimSpace(*patch.QuoteURL) != "" {
		endpoint, err := nativeUsdtQuoteURL(*patch.QuoteURL)
		if err != nil {
			return nil, infraerrors.BadRequest("INVALID_NATIVE_USDT_QUOTE_URL", err.Error())
		}
		next.QuoteURL = endpoint
	}
	if patch.QuoteTTLSeconds != nil {
		if *patch.QuoteTTLSeconds < 1 || *patch.QuoteTTLSeconds > 86400 {
			return nil, infraerrors.BadRequest("INVALID_NATIVE_USDT_QUOTE_TTL", "quote ttl must be between 1 and 86400 seconds")
		}
		next.QuoteTTLSeconds = *patch.QuoteTTLSeconds
	}
	if err := validateNativeUsdtSettings(&next); err != nil {
		return nil, err
	}

	updates := map[string]string{}
	if patch.Enabled != nil {
		updates[SettingNativeUsdtEnabled] = fmt.Sprintf("%t", next.Enabled)
	}
	if patch.BalanceMultiplier != nil {
		updates[SettingNativeUsdtBalanceMultiplier] = strconv.FormatFloat(next.BalanceMultiplier, 'f', -1, 64)
	}
	if patch.FeeRate != nil {
		updates[SettingNativeUsdtFeeRate] = strconv.FormatFloat(next.FeeRate, 'f', -1, 64)
	}
	if patch.MinAmount != nil {
		updates[SettingNativeUsdtMinAmount] = strconv.FormatFloat(next.MinAmount, 'f', -1, 64)
	}
	if patch.MaxAmount != nil {
		updates[SettingNativeUsdtMaxAmount] = strconv.FormatFloat(next.MaxAmount, 'f', -1, 64)
	}
	if patch.DailyLimit != nil {
		updates[SettingNativeUsdtDailyLimit] = strconv.FormatFloat(next.DailyLimit, 'f', -1, 64)
	}
	if patch.GraceMinutes != nil {
		updates[SettingNativeUsdtGraceMinutes] = fmt.Sprintf("%d", next.GraceMinutes)
	}
	if patch.Step != nil {
		updates[SettingNativeUsdtStep] = next.Step
	}
	if patch.MaxTailSteps != nil {
		updates[SettingNativeUsdtMaxTailSteps] = fmt.Sprintf("%d", next.MaxTailSteps)
	}
	if patch.CooldownMinutes != nil {
		updates[SettingNativeUsdtCooldownMinutes] = fmt.Sprintf("%d", next.CooldownMinutes)
	}
	if patch.ClearQuoteURL {
		updates[SettingNativeUsdtQuoteURL] = ""
	} else if patch.QuoteURL != nil && strings.TrimSpace(*patch.QuoteURL) != "" {
		encrypted, err := s.encryptNativeUsdtSettingValue(next.QuoteURL)
		if err != nil {
			return nil, fmt.Errorf("encrypt native usdt quote url: %w", err)
		}
		updates[SettingNativeUsdtQuoteURL] = encrypted
	}
	if patch.QuoteTTLSeconds != nil {
		updates[SettingNativeUsdtQuoteTTLSeconds] = fmt.Sprintf("%d", next.QuoteTTLSeconds)
	}
	if len(updates) > 0 || len(patch.Networks) > 0 {
		encodedNetworks, networkVersion, err := patchNativeUsdtNetworksDocument(current.RawNetworksSetting, patch.Networks, actor)
		if err != nil {
			return nil, err
		}
		updates[SettingNativeUsdtNetworks] = encodedNetworks
		rpcURLs := make(map[string]string, len(current.rpcURLs)+len(patch.Networks))
		for key, value := range current.rpcURLs {
			rpcURLs[key] = value
		}
		for rawKey, networkUpdate := range patch.Networks {
			network, err := usdt.Resolve(rawKey)
			if err != nil {
				continue // patchNativeUsdtNetworksDocument reports the validation error above.
			}
			if networkUpdate.ClearRPCURL {
				rpcURLs[network.Key] = nativeUsdtRPCDisabledValue
				continue
			}
			if networkUpdate.RPCURL == nil || strings.TrimSpace(*networkUpdate.RPCURL) == "" {
				continue
			}
			encrypted, err := s.encryptNativeUsdtSettingValue(strings.TrimSpace(*networkUpdate.RPCURL))
			if err != nil {
				return nil, fmt.Errorf("encrypt native usdt rpc url: %w", err)
			}
			rpcURLs[network.Key] = encrypted
		}
		// Archive both sides of the update. Existing orders can carry the
		// previous version even when the previous setting was a legacy wildcard.
		archiveNativeUsdtRPCURLs(rpcURLs, current.rpcURLs, current.NetworksVersion)
		archiveNativeUsdtRPCURLs(rpcURLs, rpcURLs, networkVersion)
		for key, value := range rpcURLs {
			if value == "" || value == nativeUsdtRPCDisabledValue || strings.HasPrefix(value, nativeUsdtEncryptedValuePrefix) || s.nativeUsdtEncryptor == nil {
				continue
			}
			encrypted, err := s.encryptNativeUsdtSettingValue(value)
			if err != nil {
				return nil, fmt.Errorf("encrypt native usdt rpc url: %w", err)
			}
			rpcURLs[key] = encrypted
		}
		encodedRPC, err := json.Marshal(rpcURLs)
		if err != nil {
			return nil, fmt.Errorf("encode native usdt rpc settings: %w", err)
		}
		updates[SettingNativeUsdtRPC] = string(encodedRPC)
	}
	if len(updates) > 0 {
		if store, ok := s.settingRepo.(nativeUsdtSettingsCAS); ok {
			saved, err := store.CompareAndSetNativeUsdtSettings(ctx, current.RawNetworksSetting, updates)
			if err != nil {
				return nil, fmt.Errorf("save native usdt settings: %w", err)
			}
			if !saved {
				return nil, infraerrors.Conflict("NATIVE_USDT_VERSION_CONFLICT", "native usdt settings were changed by someone else, reload and retry")
			}
		} else if err := s.settingRepo.SetMultiple(ctx, updates); err != nil {
			return nil, fmt.Errorf("save native usdt settings: %w", err)
		}
	}
	return s.GetNativeUsdtConfig(ctx)
}

func archiveNativeUsdtRPCURLs(archived, active map[string]string, version int64) {
	for key, value := range active {
		if value == "" || strings.Contains(key, "@") {
			continue
		}
		snapshotKey := fmt.Sprintf("%s@%d", key, version)
		if _, exists := archived[snapshotKey]; !exists {
			archived[snapshotKey] = value
		}
	}
}

// NativeUsdtScanStatusRow is one network's cursor/lease/retry state.
type NativeUsdtScanStatusRow struct {
	NetworkKey       string     `json:"network_key"`
	ChainIdentity    string     `json:"chain_identity"`
	CursorKind       string     `json:"cursor_kind"`
	LastBlockNumber  int64      `json:"last_block_number"`
	LastBlockHash    string     `json:"last_block_hash"`
	RetryFromBlock   int64      `json:"retry_from_block"`
	RetryToBlock     int64      `json:"retry_to_block"`
	IncompleteReason string     `json:"incomplete_reason,omitempty"`
	IncompleteAt     *time.Time `json:"incomplete_at,omitempty"`
	LeaseOwner       string     `json:"lease_owner,omitempty"`
	LeaseUntil       *time.Time `json:"lease_until,omitempty"`
	LastScannedAt    *time.Time `json:"last_scanned_at,omitempty"`
	ConfigVersion    int64      `json:"config_version"`
}

// NativeUsdtScanStatus reports the persisted scan state, optionally filtered
// to one network. It never exposes RPC URLs or credentials.
func (s *PaymentService) NativeUsdtScanStatus(ctx context.Context, networkKey string) ([]NativeUsdtScanStatusRow, error) {
	if s == nil || s.entClient == nil {
		return nil, fmt.Errorf("native usdt scanner unavailable")
	}
	pg := nativeUsdtIsPG(s.entClient)
	args := []any{}
	where := ""
	if strings.TrimSpace(networkKey) != "" {
		where = " WHERE network_key=$1"
		args = append(args, strings.ToLower(strings.TrimSpace(networkKey)))
	}
	q := `SELECT network_key, chain_identity, cursor_kind, last_block_number, last_block_hash,
		retry_from_block, retry_to_block, incomplete_reason, incomplete_at,
		lease_owner, lease_until, last_scanned_at, config_version
		FROM usdt_cursors` + where + ` ORDER BY network_key, cursor_kind`
	if !pg {
		q = strings.ReplaceAll(q, "$1", "?")
	}
	rows, err := s.entClient.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("read usdt cursors: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]NativeUsdtScanStatusRow, 0, 8)
	for rows.Next() {
		var r NativeUsdtScanStatusRow
		var reason sql.NullString
		var incompleteAt, leaseUntil, lastScanned sql.NullTime
		if err := rows.Scan(&r.NetworkKey, &r.ChainIdentity, &r.CursorKind, &r.LastBlockNumber,
			&r.LastBlockHash, &r.RetryFromBlock, &r.RetryToBlock, &reason, &incompleteAt,
			&r.LeaseOwner, &leaseUntil, &lastScanned, &r.ConfigVersion); err != nil {
			return nil, err
		}
		r.IncompleteReason = reason.String
		if incompleteAt.Valid {
			t := incompleteAt.Time
			r.IncompleteAt = &t
		}
		if leaseUntil.Valid {
			t := leaseUntil.Time
			r.LeaseUntil = &t
		}
		if lastScanned.Valid {
			t := lastScanned.Time
			r.LastScannedAt = &t
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// NativeUsdtEventEvidence is one chain event seen for an order.
type NativeUsdtEventEvidence struct {
	EventID       int64  `json:"event_id"`
	ChainIdentity string `json:"chain_identity"`
	TxHash        string `json:"tx_hash"`
	EventIndex    int    `json:"event_index"`
	BlockNumber   int64  `json:"block_number"`
	BlockHash     string `json:"block_hash"`
	FromAddress   string `json:"from_address"`
	ToAddress     string `json:"to_address"`
	AssetContract string `json:"asset_contract"`
	AmountRaw     string `json:"amount_raw_units"`
	Finality      string `json:"finality"`
	Confirmations int    `json:"confirmations"`
	Source        string `json:"source"`
}

// NativeUsdtClaimEvidence is one claim linking an event to the order.
type NativeUsdtClaimEvidence struct {
	ClaimID    int64  `json:"claim_id"`
	EventID    int64  `json:"event_id"`
	IntentID   int64  `json:"intent_id"`
	TxHash     string `json:"tx_hash"`
	EventIndex int    `json:"event_index"`
	PayableRaw string `json:"payable_raw_units"`
	Status     string `json:"status"`
	ClaimedAt  string `json:"claimed_at"`
}

// NativeUsdtOrderEvidenceView is the admin-facing chain evidence bundle for
// one order: the frozen intent, every event that touched it, every claim and
// the latest manual-review reason.
type NativeUsdtOrderEvidenceView struct {
	OrderID            int64                     `json:"order_id"`
	OutTradeNo         string                    `json:"out_trade_no"`
	OrderStatus        string                    `json:"order_status"`
	PaymentType        string                    `json:"payment_type"`
	Network            string                    `json:"network"`
	NetworkDisplayName string                    `json:"network_display_name,omitempty"`
	ChainIdentity      string                    `json:"chain_identity"`
	ReceiveAddress     string                    `json:"receive_address"`
	PayableUSDT        string                    `json:"payable_usdt"`
	PayableRawUnits    string                    `json:"payable_raw_units"`
	ExpectedCredit     string                    `json:"expected_credit"`
	RequiredConfs      int                       `json:"required_confirmations"`
	IntentStatus       string                    `json:"intent_status"`
	PaymentDeadline    string                    `json:"payment_deadline"`
	Events             []NativeUsdtEventEvidence `json:"events"`
	Claims             []NativeUsdtClaimEvidence `json:"claims"`
	ReviewReason       string                    `json:"review_reason,omitempty"`
	FulfillmentLease   string                    `json:"fulfillment_lease,omitempty"`
}

// NativeUsdtOrderEvidence returns the stored chain evidence for one order.
// It never calls an RPC endpoint: everything shown is what the site already
// persisted, so the admin sees exactly what the matcher saw.
func (s *PaymentService) NativeUsdtOrderEvidence(ctx context.Context, orderID int64) (*NativeUsdtOrderEvidenceView, error) {
	if s == nil || s.entClient == nil {
		return nil, fmt.Errorf("native usdt evidence unavailable")
	}
	order, err := s.entClient.PaymentOrder.Get(ctx, orderID)
	if err != nil {
		return nil, err
	}
	if !isNativeUsdtOrder(order) {
		return nil, infraerrors.BadRequest("INVALID_PAYMENT_TYPE", "order is not a native_usdt order")
	}
	intent, err := getNativeUsdtIntent(ctx, s.entClient, orderID)
	if err != nil {
		return nil, fmt.Errorf("load native usdt intent: %w", err)
	}
	view := &NativeUsdtOrderEvidenceView{
		OrderID:         order.ID,
		OutTradeNo:      order.OutTradeNo,
		OrderStatus:     order.Status,
		PaymentType:     order.PaymentType,
		Network:         intent.NetworkKey,
		ChainIdentity:   intent.ChainIdentity,
		ReceiveAddress:  intent.ReceiveAddress,
		PayableUSDT:     intent.PayableAmount,
		PayableRawUnits: intent.PayableRawUnits,
		ExpectedCredit:  intent.ExpectedCredit,
		RequiredConfs:   intent.RequiredConfirmations,
		IntentStatus:    intent.Status,
		PaymentDeadline: intent.PaymentDeadline.UTC().Format(time.RFC3339),
		Events:          []NativeUsdtEventEvidence{},
		Claims:          []NativeUsdtClaimEvidence{},
	}
	if network, err := usdt.Resolve(intent.NetworkKey); err == nil {
		view.NetworkDisplayName = network.DisplayName
	}
	pg := nativeUsdtIsPG(s.entClient)
	claimQ := `SELECT c.id, c.event_id, c.intent_id, c.tx_hash, c.event_index, c.payable_raw_units, c.status, c.claimed_at,
			e.chain_identity, e.block_number, e.block_hash, e.from_address, e.to_address,
			e.asset_contract, e.amount_raw_units, e.finality, e.confirmations, e.source
		FROM usdt_claims c JOIN usdt_events e ON e.id = c.event_id
		WHERE c.order_id=$1 ORDER BY c.id`
	if !pg {
		claimQ = strings.ReplaceAll(claimQ, "$1", "?")
	}
	rows, err := s.entClient.QueryContext(ctx, claimQ, orderID)
	if err != nil {
		return nil, fmt.Errorf("read usdt claims: %w", err)
	}
	defer func() { _ = rows.Close() }()
	seen := map[int64]bool{}
	for rows.Next() {
		var c NativeUsdtClaimEvidence
		var ev NativeUsdtEventEvidence
		var claimedAt time.Time
		if err := rows.Scan(&c.ClaimID, &c.EventID, &c.IntentID, &c.TxHash, &c.EventIndex,
			&c.PayableRaw, &c.Status, &claimedAt, &ev.ChainIdentity, &ev.BlockNumber,
			&ev.BlockHash, &ev.FromAddress, &ev.ToAddress, &ev.AssetContract,
			&ev.AmountRaw, &ev.Finality, &ev.Confirmations, &ev.Source); err != nil {
			return nil, err
		}
		c.ClaimedAt = claimedAt.UTC().Format(time.RFC3339)
		ev.EventID = c.EventID
		ev.TxHash = c.TxHash
		ev.EventIndex = c.EventIndex
		view.Claims = append(view.Claims, c)
		if !seen[ev.EventID] {
			seen[ev.EventID] = true
			view.Events = append(view.Events, ev)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Also list events that touched the order's receive address and payable
	// amount but were never claimed (e.g. awaiting finality or ambiguous), so
	// a reviewer sees what the matcher rejected.
	evQ := `SELECT id, chain_identity, tx_hash, event_index, block_number, block_hash,
			from_address, to_address, asset_contract, amount_raw_units, finality, confirmations, source
		FROM usdt_events
		WHERE chain_identity=$1 AND to_address_canonical=$2 AND amount_raw_units=$3
		ORDER BY id`
	if !pg {
		evQ = strings.NewReplacer("$1", "?", "$2", "?", "$3", "?").Replace(evQ)
	}
	evRows, err := s.entClient.QueryContext(ctx, evQ, intent.ChainIdentity, intent.ReceiveAddressCanonical, intent.PayableRawUnits)
	if err != nil {
		return nil, fmt.Errorf("read usdt events: %w", err)
	}
	defer func() { _ = evRows.Close() }()
	for evRows.Next() {
		var ev NativeUsdtEventEvidence
		if err := evRows.Scan(&ev.EventID, &ev.ChainIdentity, &ev.TxHash, &ev.EventIndex,
			&ev.BlockNumber, &ev.BlockHash, &ev.FromAddress, &ev.ToAddress, &ev.AssetContract,
			&ev.AmountRaw, &ev.Finality, &ev.Confirmations, &ev.Source); err != nil {
			return nil, err
		}
		if !seen[ev.EventID] {
			seen[ev.EventID] = true
			view.Events = append(view.Events, ev)
		}
	}
	if err := evRows.Err(); err != nil {
		return nil, err
	}
	// Latest manual review reason recorded for this order, if any. The reason
	// lives inside the audit row's detail JSON (payment_audit_logs has no
	// reason column), so read the detail and decode it.
	reviewQ := `SELECT detail FROM payment_audit_logs WHERE order_id=$1 AND action=$2 ORDER BY id DESC LIMIT 1`
	if !pg {
		reviewQ = strings.NewReplacer("$1", "?", "$2", "?").Replace(reviewQ)
	}
	var detailJSON string
	if qerr := queryFirstStringScan(ctx, s.entClient, reviewQ, &detailJSON, fmt.Sprintf("%d", orderID), PaymentManualReviewAction); qerr == nil {
		var detail map[string]any
		if json.Unmarshal([]byte(detailJSON), &detail) == nil {
			if r, ok := detail["reason"].(string); ok {
				view.ReviewReason = r
			}
		}
	}
	return view, nil
}

func queryFirstStringScan(ctx context.Context, client *dbent.Client, q string, dst *string, args ...any) error {
	rows, err := client.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	if rows.Next() {
		return rows.Scan(dst)
	}
	return rows.Err()
}

var _ = usdt.FinalityReorged
