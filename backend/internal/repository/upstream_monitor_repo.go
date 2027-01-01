package repository

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lib/pq"
	"github.com/shopspring/decimal"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// Upstream monitor store (GloryCode 0.3.20, lane up-store).
//
// The upmon_* tables are owned by migration 935_upstream_monitor.sql. All
// monetary and ratio columns are nullable NUMERIC: "unknown" is SQL NULL and
// is never coerced to 0.

var (
	ErrUpmonNotFound         = errors.New("upmon: not found")
	ErrUpmonRevisionConflict = errors.New("upmon: revision conflict")
	ErrUpmonGroupNotBindable = errors.New("upmon: group is not bindable")
	ErrUpmonStaleGeneration  = errors.New("upmon: stale refresh generation")
	ErrUpmonChannelExists    = errors.New("upmon: channel identity already exists")
	ErrUpmonRemoteKeyForeign = errors.New("upmon: remote key belongs to another channel")
	ErrUpmonMailLeaseLost    = errors.New("upmon: mail outbox lease lost")
	ErrUpmonNotImplemented   = errors.New("upmon: not implemented")
)

const (
	UpmonSourceLocal       = "local"
	UpmonSourceUpstreamOps = "upstream_ops"

	UpmonGroupStatusActive      = "active"
	UpmonGroupStatusMissing     = "missing"
	UpmonGroupStatusNeedsReview = "needs_review"

	UpmonRateSourceImportSnapshot = "upstream_ops_rate_snapshot"
	UpmonPinnedSourceNone         = "none_in_source"
	UpmonPinnedSourceLocal        = "local"

	UpmonDailyCompletenessComplete = "complete"
	UpmonDailyCompletenessPartial  = "partial"
	UpmonDailyCompletenessMissing  = "missing"
	UpmonDailyCompletenessUnknown  = "unknown"

	UpmonDailySourceRefreshNormalized = "upstream_refresh_normalized"
)

type upmonDBTX interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type upmonBeginner interface {
	BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error)
}

// upmonBeginTx starts a transaction on either a pool or an existing
// transaction. Both concrete types stored in upmonDBTX implement BeginTx;
// a non-transactional driver value is reported as an error instead of
// panicking on an unchecked assertion.
func upmonBeginTx(ctx context.Context, db upmonDBTX) (*sql.Tx, error) {
	beginner, ok := db.(upmonBeginner)
	if !ok {
		return nil, errors.New("upmon: database does not support transactions")
	}
	return beginner.BeginTx(ctx, nil)
}

type UpstreamMonitorRepository struct {
	db     upmonDBTX
	syncer accountSchedulerSnapshotSyncer
	// Only transaction-scoped repositories collect IDs. Publish after the outer commit.
	changedAccountIDs []int64
}

func NewUpstreamMonitorRepository(db *sql.DB) *UpstreamMonitorRepository {
	return &UpstreamMonitorRepository{db: db}
}

func (r *UpstreamMonitorRepository) withDB(db upmonDBTX) *UpstreamMonitorRepository {
	return &UpstreamMonitorRepository{db: db}
}

// ---------------------------------------------------------------------------
// Types
// ---------------------------------------------------------------------------

type UpmonChannel struct {
	ID                         int64
	StableKey                  string
	SourceSystem               string
	SourceID                   string
	Name                       string
	DisplayName                string
	Type                       string
	SiteURL                    string
	Username                   string
	CredentialRef              string
	CredentialMode             string
	LoginExtraParams           string
	Timezone                   string
	Currency                   string
	SortOrder                  int
	MonitorEnabled             bool
	RefreshIntervalSeconds     *int
	SubscriptionEnabled        bool
	OnlyCreatedKeyGroupsEnable bool
	IgnoreAnnouncements        bool
	BalanceThreshold           *decimal.Decimal
	RechargeMultiplier         *decimal.Decimal
	RechargeMultiplierMode     string
	Tags                       []string
	Notes                      string
	LastBalance                *decimal.Decimal
	LastBalanceAt              *time.Time
	LastTodayCost              *decimal.Decimal
	LastTodayCostAt            *time.Time
	LastTotalCost              *decimal.Decimal
	LastError                  string
	LastCheckedAt              *time.Time
	LastSuccessAt              *time.Time
	AutoRefreshPaused          bool
	Revision                   int64
	ImportFingerprint          string
	ImportedAt                 *time.Time
	LocalModifiedAt            *time.Time
	CreatedAt                  time.Time
	UpdatedAt                  time.Time
}

type UpmonChannelInput struct {
	StableKey                  string
	SourceSystem               string
	SourceID                   string
	Name                       string
	DisplayName                string
	Type                       string
	SiteURL                    string
	Username                   string
	CredentialMode             string
	LoginExtraParams           string
	Timezone                   string
	Currency                   string
	SortOrder                  int
	MonitorEnabled             bool
	RefreshIntervalSeconds     *int
	SubscriptionEnabled        bool
	OnlyCreatedKeyGroupsEnable bool
	IgnoreAnnouncements        bool
	BalanceThreshold           *decimal.Decimal
	RechargeMultiplier         *decimal.Decimal
	RechargeMultiplierMode     string
	Tags                       []string
	Notes                      string
}

// UpmonChannelPatch is a partial update; nil means "keep", and the explicit
// ** pointers allow clearing nullable numeric settings to NULL.
type UpmonChannelPatch struct {
	Name                       *string
	SiteURL                    *string
	Username                   *string
	Notes                      *string
	SortOrder                  *int
	MonitorEnabled             *bool
	RefreshIntervalSeconds     **int
	Timezone                   *string
	Currency                   *string
	BalanceThreshold           **decimal.Decimal
	RechargeMultiplier         **decimal.Decimal
	RechargeMultiplierMode     *string
	Tags                       *[]string
	SubscriptionEnabled        *bool
	OnlyCreatedKeyGroupsEnable *bool
	IgnoreAnnouncements        *bool
	ClearLoginExtraParams      bool
}

type UpmonCredential struct {
	ID                 int64
	ChannelID          int64
	Ref                string
	CredentialMode     string
	CipherText         string
	CipherFormat       string
	SourceCipherSHA256 string
	State              string
	WrappedAt          *time.Time
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

type UpmonGroup struct {
	ID                 int64
	ChannelID          int64
	RemoteGroupID      *int64
	StableKey          string
	Name               string
	Description        string
	Pinned             bool
	PinnedSource       string
	PinnedUpdatedAt    *time.Time
	Status             string
	StatusReason       string
	RawRatio           *decimal.Decimal
	RawCompletionRatio *decimal.Decimal
	EffectiveBaseRatio *decimal.Decimal
	RateSource         string
	RateObservedAt     *time.Time
	FirstSeenAt        *time.Time
	LastSeenAt         *time.Time
	Revision           int64
	ImportFingerprint  string
	ImportedAt         *time.Time
	LocalModifiedAt    *time.Time
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

type UpmonGroupUpsert struct {
	ChannelID          int64
	RemoteGroupID      *int64
	Name               string
	Description        string
	RawRatio           *decimal.Decimal
	RawCompletionRatio *decimal.Decimal
	EffectiveBaseRatio *decimal.Decimal
	RateSource         string
	ObservedAt         time.Time
	Fingerprint        string
	SourceSystem       string
}

type UpmonRemoteKey struct {
	ID             int64
	ChannelID      int64
	SourceKey      string
	RemoteKeyID    string
	GroupStableKey string
	Name           string
	MaskedRef      string
	Status         string
	FirstSeenAt    *time.Time
	LastSeenAt     *time.Time
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

type UpmonRemoteKeyInput struct {
	ChannelID      int64
	SourceKey      string
	RemoteKeyID    string
	GroupStableKey string
	Name           string
	MaskedRef      string
	Status         string
	ObservedAt     *time.Time
}

type UpmonBinding struct {
	ID                  int64
	AccountID           int64
	ChannelID           int64
	GroupID             int64
	RemoteKeyID         *int64
	StartedAt           time.Time
	EndedAt             *time.Time
	Revision            int64
	PriorRateMultiplier *decimal.Decimal
	PriorRateSource     string
	BaseRateSource      string
	BoundBy             string
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

type UpmonBindInput struct {
	AccountID           int64
	GroupID             int64
	RemoteKeyID         *int64
	BoundBy             string
	PriorRateMultiplier *decimal.Decimal
	PriorRateSource     string
	BaseRateSource      string
	Now                 time.Time
}

type UpmonSampleInput struct {
	ChannelID              int64
	SampleKey              string
	Kind                   string // balance | cost
	SampledAt              time.Time
	BalanceRaw             *decimal.Decimal
	BalanceRawUnit         string
	BalanceNormalized      *decimal.Decimal
	NormalizedCurrency     string
	TodayCostRaw           *decimal.Decimal
	TodayCostRawUnit       string
	TodayCostNormalized    *decimal.Decimal
	TotalCostRaw           *decimal.Decimal
	TotalCostNormalized    *decimal.Decimal
	RechargeMultiplier     *decimal.Decimal
	RechargeMultiplierMode string
	RefreshGeneration      int64
	SourceTable            string
	SourceRowID            *int64
}

type UpmonDailyInput struct {
	ChannelID       int64
	RemoteKeyID     *int64
	BusinessDay     string // YYYY-MM-DD in channel timezone
	Timezone        string
	Currency        string
	LatestValue     *decimal.Decimal
	FinalValue      *decimal.Decimal
	CumulativeValue *decimal.Decimal
	ClosingBalance  *decimal.Decimal
	Completeness    string
	NullReason      string
	ObservedThrough *time.Time
	FinalizedAt     *time.Time
	Source          string
	debitBasis      *string // JSON from an adopted login refresh's daily debit.
	newAPIKey       bool
}

type UpmonDaily struct {
	ID                int64
	ChannelID         int64
	Scope             string
	RemoteKeyID       *int64
	BusinessDay       string
	Timezone          string
	Currency          string
	LatestValue       *decimal.Decimal
	FinalValue        *decimal.Decimal
	CumulativeValue   *decimal.Decimal
	ClosingBalance    *decimal.Decimal
	Completeness      string
	NullReason        string
	ObservedThrough   *time.Time
	FinalizedAt       *time.Time
	Source            string
	Revision          int64
	CreatedAt         time.Time
	UpdatedAt         time.Time
	tokenNameChanged  bool
	hasTokenNameBasis bool
}

type UpmonEventInput struct {
	ChannelID   int64
	DedupKey    string
	EventType   string
	SourceKey   string
	GroupID     *int64
	OccurredAt  time.Time
	Summary     string
	Payload     any
	Severity    string
	Source      string
	SourceTable string
	SourceRowID *int64
}

type UpmonEvent struct {
	ID             int64
	ChannelID      int64
	DedupKey       string
	EventType      string
	SourceKey      string
	GroupID        *int64
	OccurredAt     time.Time
	Summary        string
	Payload        []byte
	Severity       string
	Source         string
	SourceTable    string
	SourceRowID    *int64
	AcknowledgedAt *time.Time
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

type UpmonEmailRule struct {
	ID                int64
	Name              string
	Recipients        []string
	Mode              string
	Groups            []string
	Events            []string
	Thresholds        []byte
	Enabled           bool
	ChannelIDs        []int64
	MergedExisting    bool
	Source            string
	SourceKey         string
	Revision          int64
	ImportFingerprint string
	ImportedAt        *time.Time
	LocalModifiedAt   *time.Time
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

type UpmonEmailRuleInput struct {
	Name           string
	Recipients     []string
	Mode           string
	Groups         []string
	Events         []string
	Thresholds     any
	Enabled        bool
	ChannelIDs     []int64
	MergedExisting bool
	Source         string
	SourceKey      string
}

type UpmonEmailRulePatch struct {
	Name       *string
	Recipients *[]string
	Mode       *string
	Groups     *[]string
	Events     *[]string
	Thresholds *any
	Enabled    *bool
	ChannelIDs *[]int64
}

type UpmonMailOutbox struct {
	ID            int64
	DedupKey      string
	EventID       *int64
	ChannelID     *int64
	Recipient     string
	MailType      string
	TemplateKey   string
	TemplateVars  []byte
	Status        string
	AttemptCount  int
	MaxAttempts   int
	NextAttemptAt time.Time
	LastAttemptAt *time.Time
	SentAt        *time.Time
	LastError     string
	LeaseOwner    string
	LeaseUntil    *time.Time
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

type UpmonMailInput struct {
	DedupKey      string
	EventID       *int64
	ChannelID     *int64
	Recipient     string
	MailType      string
	TemplateKey   string
	TemplateVars  map[string]any
	MaxAttempts   int
	NextAttemptAt *time.Time
}

// UpstreamOpsImportOptions controls the read-only SQLite -> PostgreSQL import.
// Apply=false is a dry run that performs no writes at all.
type UpstreamOpsImportOptions struct {
	SourcePath      string
	Apply           bool
	SourceAppSecret string
	Encryptor       SecretCipher
	Now             time.Time
	Incremental     bool

	// failAfterRows is a test seam: the apply run fails after writing this many
	// source rows (fault injection for the interrupt/resume test).
	failAfterRows int
}

// SecretCipher mirrors service.SecretEncryptor without importing service.
type SecretCipher interface {
	Encrypt(plaintext string) (string, error)
	Decrypt(ciphertext string) (string, error)
}

type UpmonImportUnmapped struct {
	SourceTable string `json:"source_table"`
	Rows        int64  `json:"rows"`
	Reason      string `json:"reason"`
}

type UpmonImportConflict struct {
	SourceTable string `json:"source_table"`
	SourceID    string `json:"source_id"`
	TargetTable string `json:"target_table"`
	TargetID    string `json:"target_id"`
	Field       string `json:"field"`
	Detail      string `json:"detail"`
}

type UpmonImportTableCount struct {
	SourceTable string `json:"source_table"`
	SourceRows  int64  `json:"source_rows"`
	Inserted    int64  `json:"inserted"`
	Updated     int64  `json:"updated"`
	Unchanged   int64  `json:"unchanged"`
	Conflict    int64  `json:"conflict"`
	Skipped     int64  `json:"skipped"`
	Unmapped    int64  `json:"unmapped"`
	NeedsReauth int64  `json:"needs_reauth"`
}

type UpmonImportGap struct {
	ChannelSourceID int64  `json:"channel_source_id"`
	ChannelName     string `json:"channel_name"`
	Gap             string `json:"gap"`
}

type UpstreamOpsImportReport struct {
	Mode              string                           `json:"mode"`
	BatchID           int64                            `json:"batch_id,omitempty"`
	PreviousBatchID   int64                            `json:"previous_batch_id,omitempty"`
	SourceFingerprint string                           `json:"source_fingerprint"`
	Incremental       bool                             `json:"incremental"`
	Counts            map[string]UpmonImportTableCount `json:"counts"`
	TargetRows        map[string]int64                 `json:"target_rows"`
	SourceTotals      map[string]string                `json:"source_totals"`
	TargetTotals      map[string]string                `json:"target_totals"`
	CredentialKinds   map[string]int64                 `json:"credential_kinds"`
	Unmapped          []UpmonImportUnmapped            `json:"unmapped"`
	Conflicts         []UpmonImportConflict            `json:"conflicts"`
	HistoryGaps       []UpmonImportGap                 `json:"history_gaps"`
	PinnedSource      string                           `json:"pinned_source"`
	SourceChannels    []UpmonImportChannelSummary      `json:"source_channels"`
	Watermark         map[string]int64                 `json:"watermark"`
	LedgerComplete    bool                             `json:"ledger_complete"`
	LedgerMissing     []string                         `json:"ledger_missing,omitempty"`
	DeployDiffs       []string                         `json:"deploy_diffs"`
}

type UpmonImportChannelSummary struct {
	SourceID        int64  `json:"source_id"`
	Name            string `json:"name"`
	Type            string `json:"type"`
	CredentialMode  string `json:"credential_mode"`
	CredentialKind  string `json:"credential_kind"`
	CredentialState string `json:"credential_state"`
	HasBalance      bool   `json:"has_balance"`
	HasTodayCost    bool   `json:"has_today_cost"`
	RateGroupRows   int64  `json:"rate_group_rows"`
	GroupsWithID    int64  `json:"groups_with_remote_id"`
	GroupsNoID      int64  `json:"groups_without_remote_id"`
	BalanceRows     int64  `json:"balance_rows"`
	CostRows        int64  `json:"cost_rows"`
	TargetID        int64  `json:"target_id,omitempty"`
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func upmonErrNoRows(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrUpmonNotFound
	}
	return err
}

func nullableDecimal(d *decimal.Decimal) any {
	if d == nil {
		return nil
	}
	return *d
}

func decimalPtrFromNull(nd decimal.NullDecimal) *decimal.Decimal {
	if !nd.Valid {
		return nil
	}
	v := nd.Decimal
	return &v
}

func normalizeSiteKey(raw string) string {
	v := strings.ToLower(strings.TrimSpace(raw))
	v = strings.TrimRight(v, "/")
	return v
}

func normalizeUpmonTags(tags []string) []string {
	out := make([]string, 0, len(tags))
	seen := map[string]struct{}{}
	for _, raw := range tags {
		for _, part := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == '，' }) {
			tag := strings.TrimSpace(part)
			if tag == "" {
				continue
			}
			k := strings.ToLower(tag)
			if _, ok := seen[k]; ok {
				continue
			}
			seen[k] = struct{}{}
			out = append(out, tag)
		}
	}
	return out
}

func marshalJSONStringSlice(v []string) string {
	if v == nil {
		v = []string{}
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func marshalJSONInt64Slice(v []int64) string {
	if v == nil {
		v = []int64{}
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func unmarshalStringSlice(raw []byte) []string {
	out := []string{}
	if len(raw) == 0 {
		return out
	}
	_ = json.Unmarshal(raw, &out)
	if out == nil {
		out = []string{}
	}
	return out
}

func unmarshalInt64Slice(raw []byte) []int64 {
	out := []int64{}
	if len(raw) == 0 {
		return out
	}
	_ = json.Unmarshal(raw, &out)
	if out == nil {
		out = []int64{}
	}
	return out
}

func credentialRefFor(channelID int64, cipherText string, at time.Time) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d|%s|%d", channelID, cipherText, at.UnixNano())))
	return "upmon_cred_" + hex.EncodeToString(sum[:8])
}

// ---------------------------------------------------------------------------
// Channels
// ---------------------------------------------------------------------------

const upmonAutoRefreshPaused = `EXISTS (SELECT 1 FROM upmon_refresh_leases lease
	WHERE lease.channel_id=upmon_channels.id AND lease.last_result='blocked:' || upmon_channels.revision::text)`

const upmonChannelColumns = `id, stable_key, source_system, COALESCE(source_id, ''), name, display_name, type, site_url, username,
	credential_ref, credential_mode, login_extra_params, timezone, currency, sort_order, monitor_enabled,
	refresh_interval_seconds, subscription_enabled, only_created_key_groups_enabled, ignore_announcements,
	balance_threshold, recharge_multiplier, recharge_multiplier_mode, tags, notes,
	last_balance, last_balance_at, last_today_cost, last_today_cost_at, last_total_cost, last_error,
	last_checked_at, last_success_at, revision, import_fingerprint, imported_at, local_modified_at, created_at, updated_at, ` + upmonAutoRefreshPaused

func scanUpmonChannel(sc interface{ Scan(dest ...any) error }) (*UpmonChannel, error) {
	var c UpmonChannel
	var tagsRaw []byte
	var thresh, mult, lastBal, lastToday, lastTotal decimal.NullDecimal
	var refresh *int
	var lastBalAt, lastTodayAt, lastCheckedAt, lastSuccessAt, importedAt, localModifiedAt sql.NullTime
	err := sc.Scan(
		&c.ID, &c.StableKey, &c.SourceSystem, &c.SourceID, &c.Name, &c.DisplayName, &c.Type, &c.SiteURL, &c.Username,
		&c.CredentialRef, &c.CredentialMode, &c.LoginExtraParams, &c.Timezone, &c.Currency, &c.SortOrder, &c.MonitorEnabled,
		&refresh, &c.SubscriptionEnabled, &c.OnlyCreatedKeyGroupsEnable, &c.IgnoreAnnouncements,
		&thresh, &mult, &c.RechargeMultiplierMode, &tagsRaw, &c.Notes,
		&lastBal, &lastBalAt, &lastToday, &lastTodayAt, &lastTotal, &c.LastError,
		&lastCheckedAt, &lastSuccessAt, &c.Revision, &c.ImportFingerprint, &importedAt, &localModifiedAt, &c.CreatedAt, &c.UpdatedAt, &c.AutoRefreshPaused,
	)
	if err != nil {
		return nil, err
	}
	c.Tags = unmarshalStringSlice(tagsRaw)
	if refresh != nil {
		c.RefreshIntervalSeconds = refresh
	}
	c.BalanceThreshold = decimalPtrFromNull(thresh)
	c.RechargeMultiplier = decimalPtrFromNull(mult)
	c.LastBalance = decimalPtrFromNull(lastBal)
	c.LastTodayCost = decimalPtrFromNull(lastToday)
	c.LastTotalCost = decimalPtrFromNull(lastTotal)
	if lastBalAt.Valid {
		t := lastBalAt.Time
		c.LastBalanceAt = &t
	}
	if lastTodayAt.Valid {
		t := lastTodayAt.Time
		c.LastTodayCostAt = &t
	}
	if lastCheckedAt.Valid {
		t := lastCheckedAt.Time
		c.LastCheckedAt = &t
	}
	if lastSuccessAt.Valid {
		t := lastSuccessAt.Time
		c.LastSuccessAt = &t
	}
	if importedAt.Valid {
		t := importedAt.Time
		c.ImportedAt = &t
	}
	if localModifiedAt.Valid {
		t := localModifiedAt.Time
		c.LocalModifiedAt = &t
	}
	return &c, nil
}

func (r *UpstreamMonitorRepository) CreateChannel(ctx context.Context, in UpmonChannelInput) (*UpmonChannel, error) {
	if in.Type != "sub2api" && in.Type != "newapi" {
		return nil, fmt.Errorf("upmon: invalid channel type %q", in.Type)
	}
	if strings.TrimSpace(in.Name) == "" || strings.TrimSpace(in.SiteURL) == "" {
		return nil, errors.New("upmon: channel name and site_url are required")
	}
	if in.SourceSystem == "" {
		in.SourceSystem = UpmonSourceLocal
	}
	if in.CredentialMode == "" {
		in.CredentialMode = "password"
	}
	if in.Timezone == "" {
		in.Timezone = "Asia/Shanghai"
	}
	if in.RechargeMultiplierMode == "" {
		in.RechargeMultiplierMode = "divide"
	}
	stableKey := in.StableKey
	if stableKey == "" {
		stableKey = fmt.Sprintf("local:%s:%s:%s", in.Type, normalizeSiteKey(in.SiteURL), strings.TrimSpace(in.Username))
	}
	if in.SortOrder == 0 {
		in.SortOrder = 1
	}
	displayName := in.DisplayName
	if displayName == "" {
		displayName = strings.TrimSpace(in.Name)
	}
	var id int64
	err := r.db.QueryRowContext(ctx, `INSERT INTO upmon_channels
		(stable_key, source_system, source_id, name, display_name, type, site_url, username, credential_mode,
		 login_extra_params, timezone, currency, sort_order, monitor_enabled, refresh_interval_seconds,
		 subscription_enabled, balance_threshold, recharge_multiplier, recharge_multiplier_mode, tags, notes, ignore_announcements, only_created_key_groups_enabled)
		VALUES ($1,$2,NULLIF($3,''),$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23)
		RETURNING id`,
		stableKey, in.SourceSystem, in.SourceID, in.Name, displayName, in.Type, in.SiteURL, in.Username, in.CredentialMode,
		in.LoginExtraParams, in.Timezone, in.Currency, in.SortOrder, in.MonitorEnabled, in.RefreshIntervalSeconds,
		in.SubscriptionEnabled, nullableDecimal(in.BalanceThreshold), nullableDecimal(in.RechargeMultiplier),
		in.RechargeMultiplierMode, marshalJSONStringSlice(normalizeUpmonTags(in.Tags)), in.Notes, in.IgnoreAnnouncements, in.OnlyCreatedKeyGroupsEnable,
	).Scan(&id)
	if err != nil {
		if strings.Contains(err.Error(), "duplicate key") || strings.Contains(err.Error(), "23505") {
			return nil, ErrUpmonChannelExists
		}
		return nil, err
	}
	return r.GetChannel(ctx, id)
}

func (r *UpstreamMonitorRepository) GetChannel(ctx context.Context, id int64) (*UpmonChannel, error) {
	row := r.db.QueryRowContext(ctx, `SELECT `+upmonChannelColumns+` FROM upmon_channels WHERE id = $1`, id)
	c, err := scanUpmonChannel(row)
	if err != nil {
		return nil, upmonErrNoRows(err)
	}
	return c, nil
}

func (r *UpstreamMonitorRepository) GetChannelBySource(ctx context.Context, sourceSystem, sourceID string) (*UpmonChannel, error) {
	row := r.db.QueryRowContext(ctx, `SELECT `+upmonChannelColumns+` FROM upmon_channels WHERE source_system = $1 AND source_id = $2`, sourceSystem, sourceID)
	c, err := scanUpmonChannel(row)
	if err != nil {
		return nil, upmonErrNoRows(err)
	}
	return c, nil
}

func (r *UpstreamMonitorRepository) ListChannels(ctx context.Context) ([]UpmonChannel, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+upmonChannelColumns+` FROM upmon_channels ORDER BY sort_order DESC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []UpmonChannel{}
	for rows.Next() {
		c, err := scanUpmonChannel(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

func (r *UpstreamMonitorRepository) channelTransaction(ctx context.Context, write func(*UpstreamMonitorRepository) error) error {
	if _, ok := r.db.(*sql.Tx); ok {
		return write(r)
	}
	db, ok := r.db.(*sql.DB)
	if !ok {
		return errors.New("upmon: database does not support transactions")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	scoped := r.withDB(tx)
	if err := write(scoped); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	scoped.syncCommittedAccounts(ctx, r.syncer)
	return nil
}

func (r *UpstreamMonitorRepository) syncCommittedAccounts(ctx context.Context, syncer accountSchedulerSnapshotSyncer) {
	if syncer == nil || len(r.changedAccountIDs) == 0 {
		return
	}
	// The request may have ended while the commit was in flight. The outbox
	// remains the recovery path if the cache is unavailable.
	propagationCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	syncer.syncSchedulerAccountSnapshots(propagationCtx, r.changedAccountIDs)
}

func (r *UpstreamMonitorRepository) UpdateChannel(ctx context.Context, id int64, expectedRevision int64, patch UpmonChannelPatch) (*UpmonChannel, error) {
	var updated *UpmonChannel
	err := r.channelTransaction(ctx, func(repo *UpstreamMonitorRepository) error {
		var err error
		updated, err = repo.updateChannel(ctx, id, expectedRevision, patch)
		return err
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

func (r *UpstreamMonitorRepository) updateChannel(ctx context.Context, id, expectedRevision int64, patch UpmonChannelPatch) (*UpmonChannel, error) {
	tx := r.db
	var cur UpmonChannel
	{
		row := tx.QueryRowContext(ctx, `SELECT `+upmonChannelColumns+` FROM upmon_channels WHERE id = $1 FOR UPDATE`, id)
		c, err := scanUpmonChannel(row)
		if err != nil {
			return nil, upmonErrNoRows(err)
		}
		cur = *c
	}
	if expectedRevision > 0 && cur.Revision != expectedRevision {
		return nil, ErrUpmonRevisionConflict
	}
	if patch.Name != nil {
		cur.Name = *patch.Name
		cur.DisplayName = strings.TrimSpace(*patch.Name)
	}
	if patch.SiteURL != nil {
		cur.SiteURL = *patch.SiteURL
	}
	if patch.Username != nil {
		cur.Username = *patch.Username
	}
	if patch.Notes != nil {
		cur.Notes = *patch.Notes
	}
	if patch.SortOrder != nil {
		cur.SortOrder = *patch.SortOrder
	}
	if patch.MonitorEnabled != nil {
		cur.MonitorEnabled = *patch.MonitorEnabled
	}
	if patch.Timezone != nil {
		cur.Timezone = *patch.Timezone
	}
	if patch.Currency != nil {
		cur.Currency = *patch.Currency
	}
	if patch.RefreshIntervalSeconds != nil {
		if *patch.RefreshIntervalSeconds != nil && **patch.RefreshIntervalSeconds <= 0 {
			return nil, errors.New("upmon: refresh_interval_seconds must be positive or NULL")
		}
		cur.RefreshIntervalSeconds = *patch.RefreshIntervalSeconds
	}
	if patch.BalanceThreshold != nil {
		cur.BalanceThreshold = *patch.BalanceThreshold
	}
	rechargeChanged := patch.RechargeMultiplier != nil && !equalDecimalPtr(cur.RechargeMultiplier, *patch.RechargeMultiplier) ||
		patch.RechargeMultiplierMode != nil && cur.RechargeMultiplierMode != *patch.RechargeMultiplierMode
	if patch.RechargeMultiplier != nil {
		cur.RechargeMultiplier = *patch.RechargeMultiplier
	}
	if patch.RechargeMultiplierMode != nil {
		cur.RechargeMultiplierMode = *patch.RechargeMultiplierMode
	}
	if patch.Tags != nil {
		cur.Tags = normalizeUpmonTags(*patch.Tags)
	}
	if patch.SubscriptionEnabled != nil {
		cur.SubscriptionEnabled = *patch.SubscriptionEnabled
	}
	if patch.OnlyCreatedKeyGroupsEnable != nil {
		cur.OnlyCreatedKeyGroupsEnable = *patch.OnlyCreatedKeyGroupsEnable
	}
	if patch.IgnoreAnnouncements != nil {
		cur.IgnoreAnnouncements = *patch.IgnoreAnnouncements
	}
	if patch.ClearLoginExtraParams {
		cur.LoginExtraParams = ""
	}
	res, err := tx.ExecContext(ctx, `UPDATE upmon_channels SET
		name=$2, display_name=$3, site_url=$4, username=$5, notes=$6, sort_order=$7, monitor_enabled=$8,
		refresh_interval_seconds=$9, balance_threshold=$10, recharge_multiplier=$11, recharge_multiplier_mode=$12,
		tags=$13, subscription_enabled=$14, only_created_key_groups_enabled=$15, ignore_announcements=$16,
		login_extra_params=$17, timezone=$19, currency=$20, revision=revision+1, local_modified_at=NOW(), updated_at=NOW()
		WHERE id=$1 AND revision=$18`,
		id, cur.Name, cur.DisplayName, cur.SiteURL, cur.Username, cur.Notes, cur.SortOrder, cur.MonitorEnabled,
		cur.RefreshIntervalSeconds, nullableDecimal(cur.BalanceThreshold), nullableDecimal(cur.RechargeMultiplier),
		cur.RechargeMultiplierMode, marshalJSONStringSlice(cur.Tags), cur.SubscriptionEnabled, cur.OnlyCreatedKeyGroupsEnable,
		cur.IgnoreAnnouncements, cur.LoginExtraParams, cur.Revision, cur.Timezone, cur.Currency)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrUpmonRevisionConflict
	}
	if rechargeChanged {
		if err := r.syncChannelBindingRates(ctx, id); err != nil {
			return nil, err
		}
	}
	return r.GetChannel(ctx, id)
}

func (r *UpstreamMonitorRepository) DeleteChannel(ctx context.Context, id int64) error {
	return r.channelTransaction(ctx, func(repo *UpstreamMonitorRepository) error {
		// Refresh writers lock the lease before the channel. Refuse a busy lease
		// before deleting the channel, whose cascade also deletes that lease.
		var leaseID int64
		const lockLease = `SELECT channel_id FROM upmon_refresh_leases WHERE channel_id = $1 FOR UPDATE NOWAIT`
		err := repo.db.QueryRowContext(ctx, lockLease, id).Scan(&leaseID)
		leaseMissing := errors.Is(err, sql.ErrNoRows)
		if err != nil && !leaseMissing {
			return upmonBindingLockError(err)
		}
		var lockedID int64
		if err := repo.db.QueryRowContext(ctx, `SELECT id FROM upmon_channels WHERE id = $1 FOR UPDATE NOWAIT`, id).Scan(&lockedID); err != nil {
			return upmonBindingLockError(upmonErrNoRows(err))
		}
		if leaseMissing {
			// A first refresh could have inserted its lease before the channel lock.
			if err := repo.db.QueryRowContext(ctx, lockLease, id).Scan(&leaseID); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return upmonBindingLockError(err)
			}
		}
		if err := repo.restoreDeletedChannelBindingRates(ctx, lockedID); err != nil {
			return err
		}
		_, err = repo.db.ExecContext(ctx, `DELETE FROM upmon_channels WHERE id = $1`, lockedID)
		return err
	})
}

func (r *UpstreamMonitorRepository) insertImportedChannel(ctx context.Context, in UpmonChannelInput, fingerprint string, st map[string]any, now time.Time) (int64, error) {
	var id int64
	err := r.db.QueryRowContext(ctx, `INSERT INTO upmon_channels
		(stable_key, source_system, source_id, name, display_name, type, site_url, username, credential_mode,
		 login_extra_params, timezone, currency, sort_order, monitor_enabled, subscription_enabled,
		 only_created_key_groups_enabled, ignore_announcements, balance_threshold, recharge_multiplier,
		 recharge_multiplier_mode, tags, notes,
		 last_balance, last_balance_at, last_today_cost, last_today_cost_at, last_total_cost, last_error,
		 last_checked_at, last_success_at, import_fingerprint, imported_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$29,$30,$31,$32)
		RETURNING id`,
		in.StableKey, in.SourceSystem, in.SourceID, in.Name, in.DisplayName, in.Type, in.SiteURL, in.Username, in.CredentialMode,
		in.LoginExtraParams, in.Timezone, in.Currency, in.SortOrder, in.MonitorEnabled, in.SubscriptionEnabled,
		in.OnlyCreatedKeyGroupsEnable, in.IgnoreAnnouncements, nullableDecimal(in.BalanceThreshold), nullableDecimal(in.RechargeMultiplier),
		in.RechargeMultiplierMode, marshalJSONStringSlice(normalizeUpmonTags(in.Tags)), in.Notes,
		st["last_balance"], st["last_balance_at"], st["last_today_cost"], st["last_today_cost_at"], st["last_total_cost"], st["last_error"],
		st["last_checked_at"], st["last_success_at"], fingerprint, now,
	).Scan(&id)
	return id, err
}

func equalDecimalPtr(a, b *decimal.Decimal) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

func equalStrings(a, b []string) bool {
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

func (r *UpstreamMonitorRepository) PutChannelCredential(ctx context.Context, channelID int64, mode, cipherText, cipherFormat, sourceSHA, state string) (string, error) {
	if state != "wrapped" && state != "needs_reauth" && state != "missing" {
		return "", fmt.Errorf("upmon: invalid credential state %q", state)
	}
	if cipherFormat == "" {
		cipherFormat = "aes256gcm_b64_v1"
	}
	now := time.Now().UTC()
	ref := credentialRefFor(channelID, cipherText, now)
	var wrappedAt any
	if state == "wrapped" {
		wrappedAt = now
	}
	var existingID int64
	var existingRef string
	err := r.db.QueryRowContext(ctx, `SELECT id, ref FROM upmon_credentials WHERE channel_id = $1`, channelID).Scan(&existingID, &existingRef)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		_, err = r.db.ExecContext(ctx, `INSERT INTO upmon_credentials
			(channel_id, ref, credential_mode, cipher_text, cipher_format, source_cipher_sha256, state, wrapped_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
			channelID, ref, mode, cipherText, cipherFormat, sourceSHA, state, wrappedAt)
		if err != nil {
			return "", err
		}
	case err != nil:
		return "", err
	default:
		ref = existingRef
		_, err = r.db.ExecContext(ctx, `UPDATE upmon_credentials SET
			credential_mode=$2, cipher_text=$3, cipher_format=$4, source_cipher_sha256=$5, state=$6, wrapped_at=$7, updated_at=NOW()
			WHERE channel_id=$1`,
			channelID, mode, cipherText, cipherFormat, sourceSHA, state, wrappedAt)
		if err != nil {
			return "", err
		}
	}
	// Only a wrapped credential is referenced by the channel; needs_reauth and
	// missing rows carry no cipher, so the channel points at no credential.
	channelRef := ""
	if state == "wrapped" {
		channelRef = ref
	}
	if _, err := r.db.ExecContext(ctx, `UPDATE upmon_channels SET credential_ref=$2, credential_mode=$3, updated_at=updated_at WHERE id=$1`, channelID, channelRef, mode); err != nil {
		return "", err
	}
	return channelRef, nil
}

func (r *UpstreamMonitorRepository) GetChannelCredential(ctx context.Context, channelID int64) (*UpmonCredential, error) {
	var cred UpmonCredential
	var wrappedAt sql.NullTime
	err := r.db.QueryRowContext(ctx, `SELECT id, channel_id, ref, credential_mode, cipher_text, cipher_format,
		source_cipher_sha256, state, wrapped_at, created_at, updated_at
		FROM upmon_credentials WHERE channel_id=$1`, channelID).Scan(
		&cred.ID, &cred.ChannelID, &cred.Ref, &cred.CredentialMode, &cred.CipherText, &cred.CipherFormat,
		&cred.SourceCipherSHA256, &cred.State, &wrappedAt, &cred.CreatedAt, &cred.UpdatedAt)
	if err != nil {
		return nil, upmonErrNoRows(err)
	}
	if wrappedAt.Valid {
		t := wrappedAt.Time
		cred.WrappedAt = &t
	}
	return &cred, nil
}

// ---------------------------------------------------------------------------
// Groups
// ---------------------------------------------------------------------------

const upmonGroupColumns = `id, channel_id, remote_group_id, stable_key, name, description, pinned, pinned_source,
	pinned_updated_at, status, status_reason, raw_ratio, raw_completion_ratio, effective_base_ratio, rate_source,
	rate_observed_at, first_seen_at, last_seen_at, revision, import_fingerprint, imported_at, local_modified_at,
	created_at, updated_at`

func scanUpmonGroup(sc interface{ Scan(dest ...any) error }) (*UpmonGroup, error) {
	var g UpmonGroup
	var rawRatio, rawComp, effRatio decimal.NullDecimal
	var pinnedAt, rateObservedAt, firstSeenAt, lastSeenAt, importedAt, localModifiedAt sql.NullTime
	err := sc.Scan(&g.ID, &g.ChannelID, &g.RemoteGroupID, &g.StableKey, &g.Name, &g.Description, &g.Pinned, &g.PinnedSource,
		&pinnedAt, &g.Status, &g.StatusReason, &rawRatio, &rawComp, &effRatio, &g.RateSource,
		&rateObservedAt, &firstSeenAt, &lastSeenAt, &g.Revision, &g.ImportFingerprint, &importedAt, &localModifiedAt,
		&g.CreatedAt, &g.UpdatedAt)
	if err != nil {
		return nil, err
	}
	g.RawRatio = decimalPtrFromNull(rawRatio)
	g.RawCompletionRatio = decimalPtrFromNull(rawComp)
	g.EffectiveBaseRatio = decimalPtrFromNull(effRatio)
	setTime := func(nt sql.NullTime, dst **time.Time) {
		if nt.Valid {
			t := nt.Time
			*dst = &t
		}
	}
	setTime(pinnedAt, &g.PinnedUpdatedAt)
	setTime(rateObservedAt, &g.RateObservedAt)
	setTime(firstSeenAt, &g.FirstSeenAt)
	setTime(lastSeenAt, &g.LastSeenAt)
	setTime(importedAt, &g.ImportedAt)
	setTime(localModifiedAt, &g.LocalModifiedAt)
	return &g, nil
}

func upmonGroupStableKey(remoteGroupID *int64, name string) string {
	if remoteGroupID != nil {
		return fmt.Sprintf("rid:%d", *remoteGroupID)
	}
	return "name:" + name
}

func (r *UpstreamMonitorRepository) UpsertRemoteGroup(ctx context.Context, in UpmonGroupUpsert) (*UpmonGroup, error) {
	observed := in.ObservedAt
	if observed.IsZero() {
		observed = time.Now().UTC()
	}
	stableKey := upmonGroupStableKey(in.RemoteGroupID, in.Name)
	rateSource := in.RateSource
	if rateSource == "" {
		rateSource = UpmonRateSourceImportSnapshot
	}
	var id int64
	err := r.db.QueryRowContext(ctx, `INSERT INTO upmon_groups
		(channel_id, remote_group_id, stable_key, name, description, pinned, pinned_source, raw_ratio,
		 raw_completion_ratio, effective_base_ratio, rate_source, rate_observed_at, first_seen_at, last_seen_at,
		 status, import_fingerprint)
		VALUES ($1,$2,$3,$4,$5,FALSE,$6,$7,$8,$9,$10,$11,$11,$11,'active',$12)
		ON CONFLICT (channel_id, stable_key) DO UPDATE SET
			name = EXCLUDED.name,
			description = EXCLUDED.description,
			raw_ratio = EXCLUDED.raw_ratio,
			raw_completion_ratio = EXCLUDED.raw_completion_ratio,
			effective_base_ratio = EXCLUDED.effective_base_ratio,
			rate_source = EXCLUDED.rate_source,
			rate_observed_at = GREATEST(upmon_groups.rate_observed_at, EXCLUDED.rate_observed_at),
			last_seen_at = EXCLUDED.last_seen_at,
			status = 'active',
			status_reason = '',
			import_fingerprint = EXCLUDED.import_fingerprint,
			revision = upmon_groups.revision + 1,
			updated_at = NOW()
		WHERE upmon_groups.local_modified_at IS NULL
		RETURNING id`,
		in.ChannelID, in.RemoteGroupID, stableKey, in.Name, in.Description, UpmonPinnedSourceNone,
		nullableDecimal(in.RawRatio), nullableDecimal(in.RawCompletionRatio), nullableDecimal(in.EffectiveBaseRatio),
		rateSource, observed, in.Fingerprint,
	).Scan(&id)
	if err != nil {
		// Conflict without update (locally modified): fetch existing id.
		row := r.db.QueryRowContext(ctx, `SELECT `+upmonGroupColumns+` FROM upmon_groups WHERE channel_id=$1 AND stable_key=$2`, in.ChannelID, stableKey)
		g, err2 := scanUpmonGroup(row)
		if err2 != nil {
			return nil, err
		}
		return g, nil
	}
	return r.GetGroup(ctx, id)
}

func (r *UpstreamMonitorRepository) GetGroup(ctx context.Context, id int64) (*UpmonGroup, error) {
	row := r.db.QueryRowContext(ctx, `SELECT `+upmonGroupColumns+` FROM upmon_groups WHERE id=$1`, id)
	g, err := scanUpmonGroup(row)
	if err != nil {
		return nil, upmonErrNoRows(err)
	}
	return g, nil
}

func (r *UpstreamMonitorRepository) ListGroupsByChannel(ctx context.Context, channelID int64) ([]UpmonGroup, error) {
	return r.queryGroups(ctx, `SELECT `+upmonGroupColumns+` FROM upmon_groups WHERE channel_id=$1 ORDER BY pinned DESC, id ASC`, channelID)
}

func (r *UpstreamMonitorRepository) listVisibleGroups(ctx context.Context, channelIDs []int64) ([]UpmonGroup, error) {
	return r.queryGroups(ctx, `SELECT `+upmonGroupColumns+` FROM upmon_groups
		WHERE channel_id=ANY($1::bigint[]) AND EXISTS (
			SELECT 1 FROM upmon_channels c WHERE c.id=upmon_groups.channel_id AND
			(NOT c.only_created_key_groups_enabled OR c.key_group_keys IS NULL OR upmon_groups.stable_key=ANY(c.key_group_keys) OR
			 (upmon_groups.rate_source=$2 AND EXISTS (SELECT 1 FROM upmon_bindings b
			  WHERE b.channel_id=c.id AND b.group_id=upmon_groups.id AND b.ended_at IS NULL AND b.base_rate_source=$2))))
		ORDER BY channel_id, pinned DESC, id ASC`, pqInt64Array(channelIDs), service.UpMonProbeSource)
}

func (r *UpstreamMonitorRepository) queryGroups(ctx context.Context, query string, args ...any) ([]UpmonGroup, error) {
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []UpmonGroup{}
	for rows.Next() {
		g, err := scanUpmonGroup(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *g)
	}
	return out, rows.Err()
}

func (r *UpstreamMonitorRepository) SetGroupPinned(ctx context.Context, groupID int64, pinned bool, expectedRevision *int64) (*UpmonGroup, error) {
	cur, err := r.GetGroup(ctx, groupID)
	if err != nil {
		return nil, err
	}
	if expectedRevision != nil && *expectedRevision != cur.Revision {
		return nil, ErrUpmonRevisionConflict
	}
	if pinned && cur.Status != UpmonGroupStatusActive {
		return nil, ErrUpmonGroupNotBindable
	}
	res, err := r.db.ExecContext(ctx, `UPDATE upmon_groups SET pinned=$2, pinned_source=$3,
		pinned_updated_at=CASE WHEN $2 THEN NOW() ELSE NULL END,
		revision=revision+1, local_modified_at=NOW(), updated_at=NOW()
		WHERE id=$1 AND revision=$4`,
		groupID, pinned, UpmonPinnedSourceLocal, cur.Revision)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrUpmonRevisionConflict
	}
	return r.GetGroup(ctx, groupID)
}

// MarkStaleGroups flags name-keyed groups that disappeared from a fresh
// observation as needs_review (never auto-rebound by name), and marks
// previously seen id-keyed rows as missing. Local billing probe groups do not
// depend on a remote catalog for their presence.
func (r *UpstreamMonitorRepository) MarkStaleGroups(ctx context.Context, channelID int64, seenStableKeys []string, now time.Time) (int, error) {
	if seenStableKeys == nil {
		seenStableKeys = []string{}
	}
	res, err := r.db.ExecContext(ctx, `UPDATE upmon_groups SET
		status = CASE WHEN remote_group_id IS NULL THEN 'needs_review' ELSE 'missing' END,
		status_reason = 'not present in latest remote observation',
		revision = revision + 1, updated_at = NOW()
		WHERE channel_id = $1 AND NOT (stable_key = ANY($2)) AND status <> 'missing'
		  AND rate_source <> $3
		  AND NOT (remote_group_id IS NULL AND status = 'needs_review')`,
		channelID, pq.Array(seenStableKeys), service.UpMonProbeSource)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// ---------------------------------------------------------------------------
// Remote keys
// ---------------------------------------------------------------------------

func (r *UpstreamMonitorRepository) UpsertRemoteKey(ctx context.Context, in UpmonRemoteKeyInput) (*UpmonRemoteKey, error) {
	if in.Status == "" {
		in.Status = "active"
	}
	observed := in.ObservedAt
	if observed == nil {
		t := time.Now().UTC()
		observed = &t
	}
	row := r.db.QueryRowContext(ctx, `INSERT INTO upmon_remote_keys
		(channel_id, source_key, remote_key_id, name, masked_ref, status, first_seen_at, last_seen_at, group_stable_key)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$7,$8)
		ON CONFLICT (channel_id, source_key) DO UPDATE SET
			remote_key_id = EXCLUDED.remote_key_id, name = EXCLUDED.name, masked_ref = EXCLUDED.masked_ref,
			group_stable_key = EXCLUDED.group_stable_key,
			status = EXCLUDED.status, last_seen_at = GREATEST(upmon_remote_keys.last_seen_at, EXCLUDED.last_seen_at),
			updated_at = NOW()
		RETURNING `+upmonRemoteKeyColumns,
		in.ChannelID, in.SourceKey, in.RemoteKeyID, in.Name, in.MaskedRef, in.Status, observed, in.GroupStableKey)
	return scanUpmonRemoteKey(row)
}

const upmonRemoteKeyColumns = `id, channel_id, source_key, remote_key_id, name, masked_ref, status,
	group_stable_key, first_seen_at, last_seen_at, created_at, updated_at`

func scanUpmonRemoteKey(row interface{ Scan(...any) error }) (*UpmonRemoteKey, error) {
	var k UpmonRemoteKey
	err := row.Scan(&k.ID, &k.ChannelID, &k.SourceKey, &k.RemoteKeyID, &k.Name, &k.MaskedRef, &k.Status,
		&k.GroupStableKey, &k.FirstSeenAt, &k.LastSeenAt, &k.CreatedAt, &k.UpdatedAt)
	if err != nil {
		return nil, upmonErrNoRows(err)
	}
	return &k, nil
}

func (r *UpstreamMonitorRepository) ListRemoteKeysByChannel(ctx context.Context, channelID int64) ([]UpmonRemoteKey, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+upmonRemoteKeyColumns+` FROM upmon_remote_keys WHERE channel_id=$1 ORDER BY id`, channelID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []UpmonRemoteKey
	for rows.Next() {
		key, err := scanUpmonRemoteKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *key)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------------
// Bindings
// ---------------------------------------------------------------------------

const upmonBindingColumns = `id, account_id, channel_id, group_id, remote_key_id, started_at, ended_at,
	revision, prior_rate_multiplier, prior_rate_source, base_rate_source, bound_by, created_at, updated_at`

func scanUpmonBinding(sc interface{ Scan(dest ...any) error }) (*UpmonBinding, error) {
	var b UpmonBinding
	var prior decimal.NullDecimal
	var ended sql.NullTime
	err := sc.Scan(&b.ID, &b.AccountID, &b.ChannelID, &b.GroupID, &b.RemoteKeyID, &b.StartedAt, &ended,
		&b.Revision, &prior, &b.PriorRateSource, &b.BaseRateSource, &b.BoundBy, &b.CreatedAt, &b.UpdatedAt)
	if err != nil {
		return nil, err
	}
	b.PriorRateMultiplier = decimalPtrFromNull(prior)
	if ended.Valid {
		t := ended.Time
		b.EndedAt = &t
	}
	return &b, nil
}

// BindAccount binds an account to an active remote group. Only one
// active binding per account is ever kept: the previous active interval is
// closed at Now inside the same transaction, serialized per account with an
// advisory lock, and backed by the partial unique index.
func (r *UpstreamMonitorRepository) BindAccount(ctx context.Context, in UpmonBindInput) (*UpmonBinding, error) {
	now := in.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	tx, err := upmonBeginTx(ctx, r.db)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	txRepo := r.withDB(tx)

	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1, $2)`, int32(0x55504d4f), int32(in.AccountID)); err != nil {
		return nil, err
	}

	groupRow := tx.QueryRowContext(ctx, `SELECT `+upmonGroupColumns+` FROM upmon_groups WHERE id=$1 FOR UPDATE`, in.GroupID)
	group, err := scanUpmonGroup(groupRow)
	if err != nil {
		return nil, upmonErrNoRows(err)
	}
	if group.Status != UpmonGroupStatusActive {
		return nil, fmt.Errorf("%w: group status is %s", ErrUpmonGroupNotBindable, group.Status)
	}
	if in.RemoteKeyID != nil {
		var keyChannel int64
		var keyGroup string
		err := tx.QueryRowContext(ctx, `SELECT channel_id, group_stable_key FROM upmon_remote_keys
			WHERE id=$1 AND status='active' FOR SHARE`, *in.RemoteKeyID).Scan(&keyChannel, &keyGroup)
		if err != nil {
			return nil, fmt.Errorf("%w: remote key %d", ErrUpmonRemoteKeyForeign, *in.RemoteKeyID)
		}
		if !upmonKeyMatchesGroup(keyGroup, group.StableKey) {
			return nil, ErrUpmonGroupNotBindable
		}
		if keyChannel != group.ChannelID {
			return nil, fmt.Errorf("%w: remote key %d belongs to channel %d, group channel is %d", ErrUpmonRemoteKeyForeign, *in.RemoteKeyID, keyChannel, group.ChannelID)
		}
	}

	var activeID int64
	var activeStart time.Time
	err = tx.QueryRowContext(ctx, `SELECT id, started_at FROM upmon_bindings
		WHERE account_id=$1 AND ended_at IS NULL FOR UPDATE`, in.AccountID).Scan(&activeID, &activeStart)
	if err == nil {
		endedAt := now
		if endedAt.Before(activeStart) {
			endedAt = activeStart
		}
		if _, err := tx.ExecContext(ctx, `UPDATE upmon_bindings SET ended_at=$2, revision=revision+1, updated_at=NOW()
			WHERE id=$1 AND ended_at IS NULL`, activeID, endedAt); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	_ = txRepo

	baseSource := in.BaseRateSource
	if baseSource == "" {
		baseSource = group.RateSource
	}
	var newID int64
	err = tx.QueryRowContext(ctx, `INSERT INTO upmon_bindings
		(account_id, channel_id, group_id, remote_key_id, started_at, prior_rate_multiplier, prior_rate_source, base_rate_source, bound_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) RETURNING id`,
		in.AccountID, group.ChannelID, group.ID, in.RemoteKeyID, now,
		nullableDecimal(in.PriorRateMultiplier), in.PriorRateSource, baseSource, in.BoundBy).Scan(&newID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return r.GetActiveBinding(ctx, in.AccountID)
}

func (r *UpstreamMonitorRepository) GetActiveBinding(ctx context.Context, accountID int64) (*UpmonBinding, error) {
	row := r.db.QueryRowContext(ctx, `SELECT `+upmonBindingColumns+` FROM upmon_bindings WHERE account_id=$1 AND ended_at IS NULL`, accountID)
	b, err := scanUpmonBinding(row)
	if err != nil {
		return nil, upmonErrNoRows(err)
	}
	return b, nil
}

func (r *UpstreamMonitorRepository) ListBindingHistory(ctx context.Context, accountID int64) ([]UpmonBinding, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+upmonBindingColumns+` FROM upmon_bindings WHERE account_id=$1 ORDER BY started_at DESC, id DESC`, accountID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []UpmonBinding{}
	for rows.Next() {
		b, err := scanUpmonBinding(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *b)
	}
	return out, rows.Err()
}

func (r *UpstreamMonitorRepository) ListActiveBindingsByGroup(ctx context.Context, groupID int64) ([]UpmonBinding, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+upmonBindingColumns+` FROM upmon_bindings WHERE group_id=$1 AND ended_at IS NULL ORDER BY id ASC`, groupID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []UpmonBinding{}
	for rows.Next() {
		b, err := scanUpmonBinding(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *b)
	}
	return out, rows.Err()
}

// UnbindAccount closes the active binding of the account at now.
func (r *UpstreamMonitorRepository) UnbindAccount(ctx context.Context, accountID int64, now time.Time) (*UpmonBinding, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	tx, err := upmonBeginTx(ctx, r.db)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1, $2)`, int32(0x55504d4f), int32(accountID)); err != nil {
		return nil, err
	}
	var id int64
	var started time.Time
	err = tx.QueryRowContext(ctx, `SELECT id, started_at FROM upmon_bindings WHERE account_id=$1 AND ended_at IS NULL FOR UPDATE`, accountID).Scan(&id, &started)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrUpmonNotFound
	}
	if err != nil {
		return nil, err
	}
	if now.Before(started) {
		now = started
	}
	if _, err := tx.ExecContext(ctx, `UPDATE upmon_bindings SET ended_at=$2, revision=revision+1, updated_at=NOW() WHERE id=$1 AND ended_at IS NULL`, id, now); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	row := r.db.QueryRowContext(ctx, `SELECT `+upmonBindingColumns+` FROM upmon_bindings WHERE id=$1`, id)
	b, err := scanUpmonBinding(row)
	if err != nil {
		return nil, upmonErrNoRows(err)
	}
	return b, nil
}

// ---------------------------------------------------------------------------
// Refresh lease / generation
// ---------------------------------------------------------------------------

func (r *UpstreamMonitorRepository) AcquireRefreshLease(ctx context.Context, channelID int64, owner string, ttl time.Duration) (int64, bool, error) {
	if owner == "" {
		return 0, false, errors.New("upmon: lease owner is required")
	}
	if ttl <= 0 {
		return 0, false, errors.New("upmon: lease ttl must be positive")
	}
	if _, err := r.db.ExecContext(ctx, `INSERT INTO upmon_refresh_leases (channel_id) VALUES ($1) ON CONFLICT (channel_id) DO NOTHING`, channelID); err != nil {
		return 0, false, err
	}
	// One atomic statement, not SELECT ... FOR UPDATE followed by UPDATE.
	// A bare SELECT ... FOR UPDATE outside an explicit transaction does not
	// hold any lock (each statement is its own transaction), so two connections
	// could both read generation=N, both compute N+1 and both acquire: the
	// channel would be refreshed twice concurrently and both results would
	// claim the same generation. The conditional UPDATE below is the lock:
	// only the row that is free (no owner, or the lease expired) is claimed,
	// and RETURNING tells the caller which generation it now holds.
	var generation int64
	err := r.db.QueryRowContext(ctx, `
		UPDATE upmon_refresh_leases
		SET generation = generation + 1,
		    lease_owner = $2,
		    lease_until = clock_timestamp() + $3 * interval '1 microsecond',
		    last_started_at = clock_timestamp(),
		    updated_at = NOW()
		WHERE channel_id = $1
		  AND (lease_owner = '' OR lease_until IS NULL OR lease_until <= clock_timestamp())
		RETURNING generation
	`, channelID, owner, ttl.Microseconds()).Scan(&generation)
	if err == nil {
		return generation, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, false, err
	}
	// Already held by another owner: report the generation it is working on so
	// the caller can log/skip without a second round trip.
	if cur, curErr := r.CurrentRefreshGeneration(ctx, channelID); curErr == nil {
		return cur, false, nil
	}
	return 0, false, nil
}

func (r *UpstreamMonitorRepository) ReleaseRefreshLease(ctx context.Context, channelID int64, owner string, generation int64) error {
	res, err := r.db.ExecContext(ctx, `UPDATE upmon_refresh_leases SET lease_owner='', lease_until=NULL,
		last_finished_at=NOW(), updated_at=NOW()
		WHERE channel_id=$1 AND generation=$2 AND lease_owner=$3`, channelID, generation, owner)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrUpmonStaleGeneration
	}
	return nil
}

func (r *UpstreamMonitorRepository) CurrentRefreshGeneration(ctx context.Context, channelID int64) (int64, error) {
	var gen int64
	err := r.db.QueryRowContext(ctx, `SELECT generation FROM upmon_refresh_leases WHERE channel_id=$1`, channelID).Scan(&gen)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return gen, err
}

// ---------------------------------------------------------------------------
// Samples
// ---------------------------------------------------------------------------

func (r *UpstreamMonitorRepository) RecordSample(ctx context.Context, in UpmonSampleInput) (bool, error) {
	if in.SampleKey == "" {
		return false, errors.New("upmon: sample_key is required")
	}
	if in.Kind != "balance" && in.Kind != "cost" {
		return false, fmt.Errorf("upmon: invalid sample kind %q", in.Kind)
	}
	if in.RefreshGeneration > 0 {
		cur, err := r.CurrentRefreshGeneration(ctx, in.ChannelID)
		if err != nil {
			return false, err
		}
		if in.RefreshGeneration < cur {
			return false, ErrUpmonStaleGeneration
		}
	}
	mode := in.RechargeMultiplierMode
	if mode == "" {
		mode = "divide"
	}
	res, err := r.db.ExecContext(ctx, `INSERT INTO upmon_samples
		(channel_id, sample_key, kind, sampled_at, balance_raw, balance_raw_unit, balance_normalized, normalized_currency,
		 today_cost_raw, today_cost_raw_unit, today_cost_normalized, total_cost_raw, total_cost_normalized,
		 recharge_multiplier, recharge_multiplier_mode, refresh_generation, source_table, source_row_id)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18)
		ON CONFLICT (sample_key) DO NOTHING`,
		in.ChannelID, in.SampleKey, in.Kind, in.SampledAt, nullableDecimal(in.BalanceRaw), in.BalanceRawUnit,
		nullableDecimal(in.BalanceNormalized), in.NormalizedCurrency, nullableDecimal(in.TodayCostRaw), in.TodayCostRawUnit,
		nullableDecimal(in.TodayCostNormalized), nullableDecimal(in.TotalCostRaw), nullableDecimal(in.TotalCostNormalized),
		nullableDecimal(in.RechargeMultiplier), mode, in.RefreshGeneration, in.SourceTable, in.SourceRowID)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ---------------------------------------------------------------------------
// Daily records
// ---------------------------------------------------------------------------

const upmonDailyColumns = `id, channel_id, scope, remote_key_id, business_day, timezone, currency, latest_value,
	final_value, cumulative_value, closing_balance, completeness, null_reason, observed_through, finalized_at,
	source, revision, created_at, updated_at, debit_basis->'token_name_changed' IS NOT DISTINCT FROM 'true'::jsonb,
	debit_basis->>'token_name_hash' IS NOT NULL`

func scanUpmonDaily(sc interface{ Scan(dest ...any) error }) (*UpmonDaily, error) {
	var d UpmonDaily
	var day time.Time
	var latest, final, cum, closing decimal.NullDecimal
	var observedThrough, finalizedAt sql.NullTime
	err := sc.Scan(&d.ID, &d.ChannelID, &d.Scope, &d.RemoteKeyID, &day, &d.Timezone, &d.Currency, &latest,
		&final, &cum, &closing, &d.Completeness, &d.NullReason, &observedThrough, &finalizedAt,
		&d.Source, &d.Revision, &d.CreatedAt, &d.UpdatedAt, &d.tokenNameChanged, &d.hasTokenNameBasis)
	if err != nil {
		return nil, err
	}
	d.BusinessDay = day.Format("2006-01-02")
	d.LatestValue = decimalPtrFromNull(latest)
	d.FinalValue = decimalPtrFromNull(final)
	d.CumulativeValue = decimalPtrFromNull(cum)
	d.ClosingBalance = decimalPtrFromNull(closing)
	if observedThrough.Valid {
		t := observedThrough.Time
		d.ObservedThrough = &t
	}
	if finalizedAt.Valid {
		t := finalizedAt.Time
		d.FinalizedAt = &t
	}
	return &d, nil
}

// RecordDaily upserts the single row for a channel (or channel+remote key) on
// one business day in one timezone. Repeating the same day updates in place;
// an observation older than the stored one never overwrites newer values.
func (r *UpstreamMonitorRepository) RecordDaily(ctx context.Context, in UpmonDailyInput) (*UpmonDaily, error) {
	var daily *UpmonDaily
	err := r.channelTransaction(ctx, func(repo *UpstreamMonitorRepository) error {
		var err error
		daily, err = repo.recordDaily(ctx, in)
		return err
	})
	if err != nil {
		return nil, err
	}
	return daily, nil
}

func (r *UpstreamMonitorRepository) recordDaily(ctx context.Context, in UpmonDailyInput) (*UpmonDaily, error) {
	if in.BusinessDay == "" || in.Timezone == "" {
		return nil, errors.New("upmon: business_day and timezone are required")
	}
	if in.ObservedThrough != nil {
		// Compare at PostgreSQL's timestamp precision so retrying the same observation is idempotent.
		observed := in.ObservedThrough.Round(time.Microsecond)
		in.ObservedThrough = &observed
	}
	completeness := in.Completeness
	if completeness == "" {
		completeness = UpmonDailyCompletenessPartial
	}
	tx := r.db
	scope := "channel"
	var whereArgs []any
	if in.RemoteKeyID != nil {
		scope = "remote_key"
	}
	findSQL := `SELECT ` + upmonDailyColumns + ` FROM upmon_daily WHERE channel_id=$1 AND business_day=$2::date AND timezone=$3 AND scope=$4`
	whereArgs = []any{in.ChannelID, in.BusinessDay, in.Timezone, scope}
	if in.RemoteKeyID != nil {
		findSQL += ` AND remote_key_id=$5`
		whereArgs = append(whereArgs, *in.RemoteKeyID)
	}
	row := tx.QueryRowContext(ctx, findSQL+` FOR UPDATE`, whereArgs...)
	existing, err := scanUpmonDaily(row)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	var id int64
	switch existing {
	case nil:
		err = tx.QueryRowContext(ctx, `INSERT INTO upmon_daily
			(channel_id, scope, remote_key_id, business_day, timezone, currency, latest_value, final_value,
			 cumulative_value, closing_balance, completeness, null_reason, observed_through, finalized_at, source, debit_basis)
			VALUES ($1,$2,$3,$4::date,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16) RETURNING id`,
			in.ChannelID, scope, in.RemoteKeyID, in.BusinessDay, in.Timezone, in.Currency,
			nullableDecimal(in.LatestValue), nullableDecimal(in.FinalValue), nullableDecimal(in.CumulativeValue),
			nullableDecimal(in.ClosingBalance), completeness, in.NullReason, in.ObservedThrough, in.FinalizedAt, in.Source, in.debitBasis).Scan(&id)
		if err != nil {
			return nil, err
		}
	default:
		id = existing.ID
		accept := true
		if existing.ObservedThrough != nil && in.ObservedThrough != nil && in.ObservedThrough.Before(*existing.ObservedThrough) {
			accept = false
		}
		if in.Source == UpmonDailySourceRefreshUnverified && existing.Source != UpmonDailySourceRefreshUnverified && existing.Source != upmonRefreshSource &&
			(existing.LatestValue != nil || existing.FinalValue != nil) {
			// An observation without a verified multiplier cannot replace a trusted debit.
			accept = false
		}
		if in.newAPIKey && (existing.FinalizedAt != nil || existing.Completeness == UpmonDailyCompletenessComplete ||
			(existing.Currency == "USD" && in.Currency == "quota" && (existing.FinalValue != nil || existing.hasTokenNameBasis))) {
			// The raw quota cannot replace an established payable amount or relabel its unit.
			accept = false
		}
		if existing.tokenNameChanged {
			// The retained debit is the last trustworthy observation before a detected rename.
			accept = false
		}
		if accept {
			newLatest := pickDailyValue(existing.LatestValue, in.LatestValue)
			newFinal := pickDailyValue(existing.FinalValue, in.FinalValue)
			if in.newAPIKey && in.LatestValue != nil {
				// Partial NewAPI observations always use latest_value, including after a rollout that wrote final_value.
				newFinal = nil
			}
			newCum := pickDailyValue(existing.CumulativeValue, in.CumulativeValue)
			newClosing := pickDailyValue(existing.ClosingBalance, in.ClosingBalance)
			obs := existing.ObservedThrough
			observationAdvanced := in.ObservedThrough != nil && (obs == nil || in.ObservedThrough.After(*obs))
			if observationAdvanced {
				obs = in.ObservedThrough
			}
			cur := in.Currency
			if cur == "" {
				cur = existing.Currency
			}
			changed := !equalDecimalPtr(existing.LatestValue, newLatest) || !equalDecimalPtr(existing.FinalValue, newFinal) ||
				!equalDecimalPtr(existing.CumulativeValue, newCum) || !equalDecimalPtr(existing.ClosingBalance, newClosing) ||
				existing.Completeness != completeness || existing.Currency != cur || existing.NullReason != in.NullReason || observationAdvanced ||
				(existing.FinalizedAt == nil && in.FinalizedAt != nil) || existing.Source != in.Source
			replacesAmount := in.LatestValue != nil || in.FinalValue != nil
			if changed || replacesAmount {
				_, err = tx.ExecContext(ctx, `UPDATE upmon_daily SET
					currency=$2, latest_value=$3, final_value=$4, cumulative_value=$5, closing_balance=$6,
					completeness=$7, null_reason=$8, observed_through=$9, finalized_at=COALESCE($10, finalized_at),
					source=$11, debit_basis=CASE WHEN $13 THEN $12::jsonb ELSE debit_basis END,
					revision=revision+1, updated_at=NOW()
					WHERE id=$1 AND ($14 OR ($13 AND debit_basis IS DISTINCT FROM $12::jsonb))`,
					id, cur, nullableDecimal(newLatest), nullableDecimal(newFinal), nullableDecimal(newCum), nullableDecimal(newClosing),
					completeness, in.NullReason, obs, in.FinalizedAt, in.Source, in.debitBasis, replacesAmount, changed)
				if err != nil {
					return nil, err
				}
			}
		}
	}
	row = r.db.QueryRowContext(ctx, `SELECT `+upmonDailyColumns+` FROM upmon_daily WHERE id=$1`, id)
	d, err := scanUpmonDaily(row)
	if err != nil {
		return nil, err
	}
	return d, nil
}

// pickDailyValue: a newer observation with a real value replaces the old one;
// a newer observation with NULL keeps the last known value (unknown never
// erases a known value, and NULL never becomes 0).
func pickDailyValue(existing, incoming *decimal.Decimal) *decimal.Decimal {
	if incoming != nil {
		return incoming
	}
	return existing
}

func (r *UpstreamMonitorRepository) ListDailyByChannel(ctx context.Context, channelID int64, fromDay, toDay, timezone string) ([]UpmonDaily, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+upmonDailyColumns+` FROM upmon_daily
		WHERE channel_id=$1 AND timezone=$2 AND business_day >= $3::date AND business_day <= $4::date
		ORDER BY business_day ASC, scope ASC, remote_key_id ASC`, channelID, timezone, fromDay, toDay)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []UpmonDaily{}
	for rows.Next() {
		d, err := scanUpmonDaily(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------------
// Events
// ---------------------------------------------------------------------------

func (r *UpstreamMonitorRepository) UpsertEvent(ctx context.Context, in UpmonEventInput) (int64, bool, error) {
	if in.DedupKey == "" {
		return 0, false, errors.New("upmon: event dedup_key is required")
	}
	payload, err := json.Marshal(in.Payload)
	if err != nil {
		return 0, false, err
	}
	if in.Payload == nil {
		payload = []byte("{}")
	}
	if in.Severity == "" {
		in.Severity = "info"
	}
	var id int64
	err = r.db.QueryRowContext(ctx, `INSERT INTO upmon_events
		(channel_id, dedup_key, event_type, source_key, group_id, occurred_at, summary, payload, severity, source, source_table, source_row_id)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8::jsonb,$9,$10,$11,$12)
		ON CONFLICT (channel_id, dedup_key) DO NOTHING RETURNING id`,
		in.ChannelID, in.DedupKey, in.EventType, in.SourceKey, in.GroupID, in.OccurredAt, in.Summary,
		string(payload), in.Severity, in.Source, in.SourceTable, in.SourceRowID).Scan(&id)
	if err == nil {
		return id, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, false, err
	}
	if err := r.db.QueryRowContext(ctx, `SELECT id FROM upmon_events WHERE channel_id=$1 AND dedup_key=$2`, in.ChannelID, in.DedupKey).Scan(&id); err != nil {
		return 0, false, err
	}
	return id, false, nil
}

func (r *UpstreamMonitorRepository) ListEventsByChannel(ctx context.Context, channelID int64, limit int) ([]UpmonEvent, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := r.db.QueryContext(ctx, `SELECT id, channel_id, dedup_key, event_type, source_key, group_id,
		occurred_at, summary, payload, severity, source, source_table, source_row_id, acknowledged_at, created_at, updated_at
		FROM upmon_events WHERE channel_id=$1 ORDER BY occurred_at DESC, id DESC LIMIT $2`, channelID, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []UpmonEvent{}
	for rows.Next() {
		var e UpmonEvent
		var ack sql.NullTime
		if err := rows.Scan(&e.ID, &e.ChannelID, &e.DedupKey, &e.EventType, &e.SourceKey, &e.GroupID,
			&e.OccurredAt, &e.Summary, &e.Payload, &e.Severity, &e.Source, &e.SourceTable, &e.SourceRowID,
			&ack, &e.CreatedAt, &e.UpdatedAt); err != nil {
			return nil, err
		}
		if ack.Valid {
			t := ack.Time
			e.AcknowledgedAt = &t
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------------
// Email rules
// ---------------------------------------------------------------------------

const upmonEmailRuleColumns = `id, name, recipients, mode, groups, events, thresholds, enabled, channel_ids,
	merged_existing, source, source_key, revision, import_fingerprint, imported_at, local_modified_at, created_at, updated_at`

func scanUpmonEmailRule(sc interface{ Scan(dest ...any) error }) (*UpmonEmailRule, error) {
	var e UpmonEmailRule
	var recipients, groups, events, channelIDs, thresholds []byte
	var importedAt, localModifiedAt sql.NullTime
	err := sc.Scan(&e.ID, &e.Name, &recipients, &e.Mode, &groups, &events, &thresholds, &e.Enabled, &channelIDs,
		&e.MergedExisting, &e.Source, &e.SourceKey, &e.Revision, &e.ImportFingerprint, &importedAt, &localModifiedAt, &e.CreatedAt, &e.UpdatedAt)
	if err != nil {
		return nil, err
	}
	e.Recipients = unmarshalStringSlice(recipients)
	e.Groups = unmarshalStringSlice(groups)
	e.Events = unmarshalStringSlice(events)
	e.ChannelIDs = unmarshalInt64Slice(channelIDs)
	e.Thresholds = thresholds
	if importedAt.Valid {
		t := importedAt.Time
		e.ImportedAt = &t
	}
	if localModifiedAt.Valid {
		t := localModifiedAt.Time
		e.LocalModifiedAt = &t
	}
	return &e, nil
}

func (r *UpstreamMonitorRepository) CreateEmailRule(ctx context.Context, in UpmonEmailRuleInput) (*UpmonEmailRule, error) {
	if strings.TrimSpace(in.Name) == "" {
		return nil, errors.New("upmon: email rule name is required")
	}
	if in.Mode == "" {
		in.Mode = "all"
	}
	if in.Source == "" {
		in.Source = "local"
	}
	thresholds := []byte("{}")
	if in.Thresholds != nil {
		b, err := json.Marshal(in.Thresholds)
		if err != nil {
			return nil, err
		}
		thresholds = b
	}
	var id int64
	err := r.db.QueryRowContext(ctx, `INSERT INTO upmon_email_rules
		(name, recipients, mode, groups, events, thresholds, enabled, channel_ids, merged_existing, source, source_key)
		VALUES ($1,$2::jsonb,$3,$4::jsonb,$5::jsonb,$6::jsonb,$7,$8::jsonb,$9,$10,$11) RETURNING id`,
		in.Name, marshalJSONStringSlice(dedupeStrings(in.Recipients)), in.Mode, marshalJSONStringSlice(in.Groups),
		marshalJSONStringSlice(dedupeStrings(in.Events)), string(thresholds), in.Enabled, marshalJSONInt64Slice(in.ChannelIDs),
		in.MergedExisting, in.Source, in.SourceKey).Scan(&id)
	if err != nil {
		if strings.Contains(err.Error(), "duplicate key") || strings.Contains(err.Error(), "23505") {
			return nil, ErrUpmonRevisionConflict
		}
		return nil, err
	}
	return r.getEmailRule(ctx, id)
}

func (r *UpstreamMonitorRepository) getEmailRule(ctx context.Context, id int64) (*UpmonEmailRule, error) {
	row := r.db.QueryRowContext(ctx, `SELECT `+upmonEmailRuleColumns+` FROM upmon_email_rules WHERE id=$1`, id)
	e, err := scanUpmonEmailRule(row)
	if err != nil {
		return nil, upmonErrNoRows(err)
	}
	return e, nil
}

func (r *UpstreamMonitorRepository) UpdateEmailRule(ctx context.Context, id int64, expectedRevision int64, patch UpmonEmailRulePatch) (*UpmonEmailRule, error) {
	cur, err := r.getEmailRule(ctx, id)
	if err != nil {
		return nil, err
	}
	if expectedRevision > 0 && cur.Revision != expectedRevision {
		return nil, ErrUpmonRevisionConflict
	}
	if patch.Name != nil {
		cur.Name = *patch.Name
	}
	if patch.Recipients != nil {
		cur.Recipients = dedupeStrings(*patch.Recipients)
	}
	if patch.Mode != nil {
		cur.Mode = *patch.Mode
	}
	if patch.Groups != nil {
		cur.Groups = *patch.Groups
	}
	if patch.Events != nil {
		cur.Events = dedupeStrings(*patch.Events)
	}
	if patch.Thresholds != nil {
		b, err := json.Marshal(*patch.Thresholds)
		if err != nil {
			return nil, err
		}
		cur.Thresholds = b
	}
	if patch.Enabled != nil {
		cur.Enabled = *patch.Enabled
	}
	if patch.ChannelIDs != nil {
		cur.ChannelIDs = *patch.ChannelIDs
	}
	res, err := r.db.ExecContext(ctx, `UPDATE upmon_email_rules SET
		name=$2, recipients=$3::jsonb, mode=$4, groups=$5::jsonb, events=$6::jsonb, thresholds=$7::jsonb,
		enabled=$8, channel_ids=$9::jsonb, revision=revision+1, local_modified_at=NOW(), updated_at=NOW()
		WHERE id=$1 AND revision=$10`,
		id, cur.Name, marshalJSONStringSlice(cur.Recipients), cur.Mode, marshalJSONStringSlice(cur.Groups),
		marshalJSONStringSlice(cur.Events), string(cur.Thresholds), cur.Enabled, marshalJSONInt64Slice(cur.ChannelIDs), cur.Revision)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrUpmonRevisionConflict
	}
	return r.getEmailRule(ctx, id)
}

func (r *UpstreamMonitorRepository) ListEmailRules(ctx context.Context) ([]UpmonEmailRule, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+upmonEmailRuleColumns+` FROM upmon_email_rules ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []UpmonEmailRule{}
	for rows.Next() {
		e, err := scanUpmonEmailRule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *e)
	}
	return out, rows.Err()
}

func dedupeStrings(in []string) []string {
	out := make([]string, 0, len(in))
	seen := map[string]struct{}{}
	for _, v := range in {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

// ---------------------------------------------------------------------------
// Mail outbox
// ---------------------------------------------------------------------------

var upmonMailForbiddenKeys = map[string]struct{}{
	"password": {}, "passwd": {}, "secret": {}, "token": {}, "access_token": {}, "refresh_token": {},
	"cookie": {}, "authorization": {}, "api_key": {}, "apikey": {}, "key": {}, "credential": {},
	"credentials": {}, "password_cipher": {}, "csrf": {}, "csrf_token": {}, "session": {},
}

// sanitizeTemplateVars keeps only display-safe scalars/arrays and drops any
// credential-looking key at any depth, so mail rows never persist secrets.
func sanitizeTemplateVars(in map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range in {
		if _, bad := upmonMailForbiddenKeys[strings.ToLower(k)]; bad {
			continue
		}
		out[k] = sanitizeVarValue(v)
	}
	return out
}

func sanitizeVarValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		return sanitizeTemplateVars(t)
	case []any:
		arr := make([]any, 0, len(t))
		for _, e := range t {
			arr = append(arr, sanitizeVarValue(e))
		}
		return arr
	default:
		return v
	}
}

const upmonMailColumns = `id, dedup_key, event_id, channel_id, recipient, mail_type, template_key, template_vars,
	status, attempt_count, max_attempts, next_attempt_at, last_attempt_at, sent_at, last_error, lease_owner, lease_until,
	created_at, updated_at`

func scanUpmonMail(sc interface{ Scan(dest ...any) error }) (*UpmonMailOutbox, error) {
	var m UpmonMailOutbox
	var lastAttempt, sent, leaseUntil sql.NullTime
	err := sc.Scan(&m.ID, &m.DedupKey, &m.EventID, &m.ChannelID, &m.Recipient, &m.MailType, &m.TemplateKey, &m.TemplateVars,
		&m.Status, &m.AttemptCount, &m.MaxAttempts, &m.NextAttemptAt, &lastAttempt, &sent, &m.LastError, &m.LeaseOwner, &leaseUntil,
		&m.CreatedAt, &m.UpdatedAt)
	if err != nil {
		return nil, err
	}
	if lastAttempt.Valid {
		t := lastAttempt.Time
		m.LastAttemptAt = &t
	}
	if sent.Valid {
		t := sent.Time
		m.SentAt = &t
	}
	if leaseUntil.Valid {
		t := leaseUntil.Time
		m.LeaseUntil = &t
	}
	return &m, nil
}

func (r *UpstreamMonitorRepository) EnqueueMail(ctx context.Context, in UpmonMailInput) (int64, bool, error) {
	if in.DedupKey == "" || strings.TrimSpace(in.Recipient) == "" || in.MailType == "" || in.TemplateKey == "" {
		return 0, false, errors.New("upmon: dedup_key, recipient, mail_type and template_key are required")
	}
	maxAttempts := in.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 5
	}
	next := time.Now().UTC()
	if in.NextAttemptAt != nil {
		next = *in.NextAttemptAt
	}
	vars, err := json.Marshal(sanitizeTemplateVars(in.TemplateVars))
	if err != nil {
		return 0, false, err
	}
	var id int64
	err = r.db.QueryRowContext(ctx, `INSERT INTO upmon_mail_outbox
		(dedup_key, event_id, channel_id, recipient, mail_type, template_key, template_vars, status, max_attempts, next_attempt_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7::jsonb,'pending',$8,$9)
		ON CONFLICT (dedup_key) DO NOTHING RETURNING id`,
		in.DedupKey, in.EventID, in.ChannelID, in.Recipient, in.MailType, in.TemplateKey, string(vars), maxAttempts, next).Scan(&id)
	if err == nil {
		return id, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, false, err
	}
	if err := r.db.QueryRowContext(ctx, `SELECT id FROM upmon_mail_outbox WHERE dedup_key=$1`, in.DedupKey).Scan(&id); err != nil {
		return 0, false, err
	}
	return id, false, nil
}

// ClaimDueMail leases due pending rows with SKIP LOCKED and increments
// attempt_count for the attempt that is about to be made.
func (r *UpstreamMonitorRepository) ClaimDueMail(ctx context.Context, owner string, limit int, leaseTTL time.Duration, now time.Time) ([]UpmonMailOutbox, error) {
	return r.claimDueMail(ctx, owner, limit, leaseTTL, now, now)
}

func (r *UpstreamMonitorRepository) claimDueMail(ctx context.Context, owner string, limit int, leaseTTL time.Duration, dueAt, now time.Time) ([]UpmonMailOutbox, error) {
	if owner == "" {
		return nil, errors.New("upmon: mail lease owner is required")
	}
	if limit <= 0 {
		limit = 20
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if dueAt.IsZero() {
		dueAt = now
	}
	rows, err := r.db.QueryContext(ctx, `WITH due AS (
			SELECT id FROM upmon_mail_outbox
			WHERE status='pending' AND next_attempt_at <= $5
			  AND (lease_until IS NULL OR lease_until < $2 OR lease_owner = '')
			ORDER BY next_attempt_at ASC, id ASC
			LIMIT $3
			FOR UPDATE SKIP LOCKED
		)
		UPDATE upmon_mail_outbox o SET lease_owner=$1, lease_until=$4, last_attempt_at=$2,
			attempt_count=o.attempt_count+1, updated_at=NOW()
		FROM due WHERE o.id = due.id
		RETURNING o.id, o.dedup_key, o.event_id, o.channel_id, o.recipient, o.mail_type, o.template_key, o.template_vars,
			o.status, o.attempt_count, o.max_attempts, o.next_attempt_at, o.last_attempt_at, o.sent_at, o.last_error,
			o.lease_owner, o.lease_until, o.created_at, o.updated_at`,
		owner, now, limit, now.Add(leaseTTL), dueAt)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []UpmonMailOutbox{}
	for rows.Next() {
		m, err := scanUpmonMail(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *m)
	}
	return out, rows.Err()
}

func (r *UpstreamMonitorRepository) MarkMailResult(ctx context.Context, id int64, owner string, success bool, errText string, nextAttemptAt *time.Time) error {
	now := time.Now().UTC()
	var res sql.Result
	var err error
	if success {
		res, err = r.db.ExecContext(ctx, `UPDATE upmon_mail_outbox SET status='sent', sent_at=$3, last_error='',
			lease_owner='', lease_until=NULL, updated_at=NOW()
			WHERE id=$1 AND lease_owner=$2 AND status='pending'`, id, owner, now)
	} else if nextAttemptAt == nil {
		res, err = r.db.ExecContext(ctx, `UPDATE upmon_mail_outbox SET
			status = CASE WHEN attempt_count >= max_attempts THEN 'dead' ELSE 'pending' END,
			next_attempt_at = CASE WHEN attempt_count >= max_attempts THEN next_attempt_at ELSE $3 END,
			last_error=$4, lease_owner='', lease_until=NULL, updated_at=NOW()
			WHERE id=$1 AND lease_owner=$2 AND status='pending'`, id, owner, now.Add(5*time.Minute), errText)
	} else {
		res, err = r.db.ExecContext(ctx, `UPDATE upmon_mail_outbox SET
			status = CASE WHEN attempt_count >= max_attempts THEN 'dead' ELSE 'pending' END,
			next_attempt_at = CASE WHEN attempt_count >= max_attempts THEN next_attempt_at ELSE $3 END,
			last_error=$4, lease_owner='', lease_until=NULL, updated_at=NOW()
			WHERE id=$1 AND lease_owner=$2 AND status='pending'`, id, owner, *nextAttemptAt, errText)
	}
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrUpmonMailLeaseLost
	}
	return nil
}

func (r *UpstreamMonitorRepository) ListMailOutbox(ctx context.Context, status string) ([]UpmonMailOutbox, error) {
	query := `SELECT ` + upmonMailColumns + ` FROM upmon_mail_outbox`
	var args []any
	if status != "" {
		query += ` WHERE status=$1`
		args = append(args, status)
	}
	query += ` ORDER BY id ASC`
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []UpmonMailOutbox{}
	for rows.Next() {
		m, err := scanUpmonMail(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *m)
	}
	return out, rows.Err()
}
