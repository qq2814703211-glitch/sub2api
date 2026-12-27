package repository

// Production persistence for the upstream-monitor refresh loop (GloryCode
// 0.3.20, lane up-bind-fix).
//
// Before this file the refresh service only had a test double for
// UpMonRefreshStore: a real refresh could never persist a balance, a rate or a
// generation, and SyncBoundGroupRates was never called outside tests. This is
// the store the service is wired to in production:
//
//	UpstreamMonitorRepository (postgres)
//	  -> UpMonRefreshStore.ListMonitorEnabledForRefresh / PersistRefresh
//	  -> SyncBoundGroupRates                       (accounts get the new rate)
//	  -> scheduler outbox + scheduler cache sync   (next request sees it)
//
// PersistRefresh runs everything in one transaction first, and only after the
// commit pushes the new group rate to bound accounts and refreshes the
// scheduler snapshot so the next real request uses the new multiplier.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"

	"github.com/lib/pq"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// UpMonLocalCostSource is the read side of this site's cost that the admin
// adapter needs. *accountRepository implements it; exposing the contract lets
// other packages (and the admin HTTP harness) inject the real repository
// without naming the unexported concrete type.
type UpMonLocalCostSource interface {
	BindingLocalCost(ctx context.Context, accountID int64, start, end time.Time) (*decimal.Decimal, int64, error)
	BindingLocalCostInBindingInterval(ctx context.Context, accountID, bindingID int64) (*decimal.Decimal, int64, error)
	// Batched reads: the channel bindings table needs today / selected day /
	// binding-interval for every row and every closed interval for the history
	// block. One statement per batch.
	BindingWindowCosts(ctx context.Context, channelID int64, todayStart, todayEnd, dayStart, dayEnd, now time.Time) (map[int64]UpmonBindingWindowCost, error)
	ClosedBindingCosts(ctx context.Context, channelID int64) (map[int64]*decimal.Decimal, error)
}

// NewUpMonAccountCostSource builds the real local-cost source over a database
// connection pool. It is the constructor the admin composition uses.
func NewUpMonAccountCostSource(client *dbent.Client, sqlDB *sql.DB, schedulerCache service.SchedulerCache) UpMonLocalCostSource {
	return newAccountRepositoryWithSQL(client, sqlDB, schedulerCache)
}

// UpMonRefreshStore is the production UpMonRefreshStore. It also owns the
// channel-lease adapter so a refresh runs against the same generation column
// the store compares on persist.
type UpMonRefreshStore struct {
	repo *UpstreamMonitorRepository
	// accounts is the account repository built with the scheduler cache. It
	// is typed as the exported interface so callers outside this package can
	// construct the store from NewAccountRepository(...); the cache push is
	// performed through accountSyncer (implemented by *accountRepository).
	accounts service.AccountRepository
	// decrypt opens the credential ciphertext stored by PutChannelCredential.
	decrypt service.SecretEncryptor
	now     func() time.Time
}

// accountSchedulerSnapshotSyncer is the unexported cache sync hook on
// *accountRepository. It stays optional: repositories without a scheduler
// cache (or test doubles) simply skip it, and the DB value still stands.
type accountSchedulerSnapshotSyncer interface {
	syncSchedulerAccountSnapshots(ctx context.Context, accountIDs []int64)
}

// NewUpMonRefreshStore wires the production refresh store.
//
// accounts is a service.AccountRepository built with the real scheduler cache
// (repository.NewAccountRepository(entClient, sqlDB, schedulerCache)); when its
// concrete type is *accountRepository the post-commit push rewrites the cached
// scheduler snapshot for every bound account whose rate changed.
func NewUpMonRefreshStore(repo *UpstreamMonitorRepository, accounts service.AccountRepository, encryptor service.SecretEncryptor) *UpMonRefreshStore {
	return &UpMonRefreshStore{repo: repo, accounts: accounts, decrypt: encryptor, now: time.Now}
}

func (s *UpMonRefreshStore) nowTime() time.Time {
	if s != nil && s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

// ListMonitorEnabledForRefresh returns every channel (enabled flag carried, not
// filtered) with its decrypted login config, the last trusted personal
// override reconstructed from stored groups, and the current generation.
func (s *UpMonRefreshStore) ListMonitorEnabledForRefresh(ctx context.Context) ([]service.UpMonRefreshChannel, error) {
	return s.listForRefresh(ctx, false)
}

func (s *UpMonRefreshStore) ListDueForRefresh(ctx context.Context) ([]service.UpMonRefreshChannel, error) {
	return s.listForRefresh(ctx, true)
}

func (s *UpMonRefreshStore) listForRefresh(ctx context.Context, dueOnly bool) ([]service.UpMonRefreshChannel, error) {
	channels, err := s.repo.listChannels(ctx, dueOnly)
	if err != nil || len(channels) == 0 {
		return nil, err
	}
	// A shared key is queried once per channel and natural day.
	rows, err := s.repo.db.QueryContext(ctx, `SELECT DISTINCT k.channel_id, k.remote_key_id
  FROM upmon_remote_keys k
  JOIN upmon_bindings b ON b.remote_key_id=k.id AND b.channel_id=k.channel_id
  WHERE b.ended_at IS NULL AND k.status='active'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	bound := map[int64][]int64{}
	for rows.Next() {
		var channel int64
		var remote string
		if err := rows.Scan(&channel, &remote); err != nil {
			return nil, err
		}
		if id, err := strconv.ParseInt(remote, 10, 64); err == nil && id > 0 {
			bound[channel] = append(bound[channel], id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]service.UpMonRefreshChannel, 0, len(channels))
	for i := range channels {
		ch := channels[i]
		cfg, cfgErr := s.channelConfig(ctx, &ch)
		if cfgErr != nil {
			return nil, cfgErr
		}
		gen, genErr := s.repo.CurrentRefreshGeneration(ctx, ch.ID)
		if genErr != nil {
			return nil, genErr
		}
		override, ovErr := s.loadOverrideSnapshot(ctx, &ch)
		if ovErr != nil {
			return nil, ovErr
		}
		out = append(out, service.UpMonRefreshChannel{
			Config:              *cfg,
			BoundRemoteIDs:      bound[ch.ID],
			IgnoreAnnouncements: ch.IgnoreAnnouncements,
			SubscriptionEnabled: ch.SubscriptionEnabled,
			Override:            override,
			Generation:          gen,
			ChannelRevision:     ch.Revision,
			Enabled:             ch.MonitorEnabled,
		})
	}
	return out, nil
}

func (s *UpMonRefreshStore) channelConfig(ctx context.Context, ch *UpmonChannel) (*service.UpMonChannelConfig, error) {
	cfg := &service.UpMonChannelConfig{
		ID:                     uint(ch.ID),
		Type:                   service.UpMonChannelType(ch.Type),
		SiteURL:                ch.SiteURL,
		Username:               ch.Username,
		CredentialMode:         ch.CredentialMode,
		Timezone:               ch.Timezone,
		RechargeMultiplierMode: ch.RechargeMultiplierMode,
	}
	if ch.RechargeMultiplier != nil {
		v, _ := ch.RechargeMultiplier.Float64()
		cfg.RechargeMultiplier = &v
	}
	if strings.TrimSpace(ch.LoginExtraParams) != "" {
		extra := map[string]any{}
		if err := json.Unmarshal([]byte(ch.LoginExtraParams), &extra); err == nil {
			cfg.LoginExtraParams = extra
		}
	}
	// The login secret is only readable while the credential is wrapped; a
	// channel without a usable credential is still returned so the refresh
	// stage reports login_failed instead of the channel silently disappearing.
	cred, err := s.repo.GetChannelCredential(ctx, ch.ID)
	if err != nil {
		if errors.Is(err, ErrUpmonNotFound) {
			return cfg, nil
		}
		return nil, err
	}
	if cred == nil || cred.State != "wrapped" || strings.TrimSpace(cred.CipherText) == "" {
		return cfg, nil
	}
	if s.decrypt == nil {
		return cfg, nil
	}
	plain, decErr := s.decrypt.Decrypt(cred.CipherText)
	if decErr != nil {
		return cfg, nil
	}
	cfg.CredentialMode = cred.CredentialMode
	cfg.Password = plain
	return cfg, nil
}

// loadOverrideSnapshot rebuilds the last trusted personal-override map from the
// groups whose effective rate was stored as a personal override. Only rows that
// actually came from a personal override participate; a plain base rate is not
// an override.
func (s *UpMonRefreshStore) loadOverrideSnapshot(ctx context.Context, ch *UpmonChannel) (*service.UpMonOverrideSnapshot, error) {
	groups, err := s.repo.ListGroupsByChannel(ctx, ch.ID)
	if err != nil {
		return nil, err
	}
	overrides := map[int64]float64{}
	var trustedAt time.Time
	for i := range groups {
		g := groups[i]
		if g.RemoteGroupID == nil || g.EffectiveBaseRatio == nil {
			continue
		}
		if g.RateSource != service.UpMonRateSourcePersonalOverride && g.RateSource != service.UpMonRateSourcePersonalRetained {
			continue
		}
		v, _ := g.EffectiveBaseRatio.Float64()
		overrides[*g.RemoteGroupID] = v
		if g.RateObservedAt != nil && g.RateObservedAt.After(trustedAt) {
			trustedAt = *g.RateObservedAt
		}
	}
	if len(overrides) == 0 {
		return nil, nil
	}
	return &service.UpMonOverrideSnapshot{Overrides: overrides, TrustedAt: trustedAt, ChannelID: uint(ch.ID)}, nil
}

// ---------------------------------------------------------------------------
// Lease adapter (DB-backed, multi-instance)
// ---------------------------------------------------------------------------

// UpMonRepoLease implements service.UpMonLease over upmon_refresh_leases so the
// refresh service's lease is the same row the generation lives in.
type UpMonRepoLease struct {
	repo *UpstreamMonitorRepository
}

// NewUpMonRepoLease builds the DB-backed lease adapter.
func NewUpMonRepoLease(repo *UpstreamMonitorRepository) *UpMonRepoLease {
	return &UpMonRepoLease{repo: repo}
}

func (l *UpMonRepoLease) Acquire(ctx context.Context, channelID uint, owner string, ttl time.Duration) (int64, bool, error) {
	return l.repo.AcquireRefreshLease(ctx, int64(channelID), owner, ttl)
}

// Release clears the lease by owner, not by the generation captured at acquire:
// a successful PersistRefresh advances the generation, so matching it here
// would leave the lease held until it expires.
func (l *UpMonRepoLease) Release(ctx context.Context, channelID uint, owner string) error {

	_, err := l.repo.db.ExecContext(ctx, `UPDATE upmon_refresh_leases
		SET lease_owner = '', lease_until = NULL, last_finished_at = NOW(), updated_at = NOW()
		WHERE channel_id = $1 AND lease_owner = $2`, int64(channelID), owner)
	return err
}

// ---------------------------------------------------------------------------
// PersistRefresh
// ---------------------------------------------------------------------------

// PersistRefresh applies an adopted refresh result with generation compare.
//
// The database assigns the fencing token at acquisition. The channel list may
// predate another completed refresh. A claim must still be live at commit.
func (s *UpMonRefreshStore) PersistRefresh(ctx context.Context, result *service.UpMonRefreshResult, expectedGeneration int64) (bool, int64, error) {
	if result == nil {
		return false, 0, errors.New("upmon: refresh result is required")
	}
	if result.Canceled {
		gen, _ := s.repo.CurrentRefreshGeneration(ctx, int64(result.ChannelID))
		return false, gen, nil
	}
	channelID := int64(result.ChannelID)

	tx, err := s.repo.db.(interface {
		BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
	}).BeginTx(ctx, nil)
	if err != nil {
		return false, 0, err
	}
	defer func() { _ = tx.Rollback() }()

	var storedGen int64
	var owned bool
	if err := tx.QueryRowContext(ctx, `SELECT generation,
		lease_owner <> '' AND lease_owner=$2 AND COALESCE(lease_until>clock_timestamp(),false)
		FROM upmon_refresh_leases WHERE channel_id=$1 FOR UPDATE`, channelID, result.LeaseOwner).Scan(&storedGen, &owned); err != nil {
		return false, 0, err
	}
	if !owned || storedGen != expectedGeneration {
		return false, storedGen, nil
	}

	if result.ChannelRevision > 0 {
		var enabled bool
		var revision int64
		if err := tx.QueryRowContext(ctx, "SELECT monitor_enabled,revision FROM upmon_channels WHERE id=$1 FOR UPDATE", channelID).Scan(&enabled, &revision); err != nil {
			return false, storedGen, err
		}
		if !enabled || revision != result.ChannelRevision {
			return false, storedGen, nil
		}
	}
	attempted := result.AttemptedAt.UTC()
	if attempted.IsZero() {
		attempted = s.nowTime()
	}

	// 1) Channel status fields: each component merges independently.
	if err := applyRefreshChannelFields(ctx, tx, channelID, result, attempted); err != nil {
		return false, storedGen, err
	}

	// 1b) Persist the observation itself: one sample per successful component
	// and the channel-scope daily record the overview/channels reads spend from.
	// Without this a successful refresh updated only last_balance/last_today_cost
	// and left upmon_samples/upmon_daily empty, so /channels reported unknown
	// today_spent forever (t_a078a4f0 #2456).
	if err := recordRefreshObservationTx(ctx, tx, channelID, storedGen, result, attempted); err != nil {
		return false, storedGen, err
	}

	txRepo := s.repo.withDB(tx)
	if result.KeyReferences != nil {
		if err := txRepo.recordKeyObservations(ctx, channelID, result, attempted); err != nil {
			return false, storedGen, err
		}
	}
	if len(result.Announcements) > 0 && result.AnnouncementsError == "" {
		if _, err := NewUpMonAdminOpsAdapter(txRepo, nil).RecordAnnouncements(ctx, channelID, result.Announcements); err != nil {
			return false, storedGen, err
		}
	}

	// 2) Groups observed in this refresh. Only a complete, successful group
	// list may mark a previously known group as disappeared.
	var syncGroups []int64
	if result.Rates != nil && result.RatesError == "" && result.Rates.Groups != nil {
		// Keep connector-owned snapshots immutable when attaching the previous rate.
		result.Rates.Groups = append([]service.UpMonGroupRate{}, result.Rates.Groups...)
		seenKeys := make([]string, 0, len(result.Rates.Groups))
		for i := range result.Rates.Groups {
			gr := &result.Rates.Groups[i]
			observed, upsertErr := applyObservedGroupTx(ctx, tx, channelID, gr, attempted)
			if upsertErr != nil {
				return false, storedGen, upsertErr
			}
			seenKeys = append(seenKeys, observed)
		}
		// Which pinned, active groups should push their rate to bound accounts?
		rows, qErr := tx.QueryContext(ctx, `
			SELECT id FROM upmon_groups
			WHERE channel_id = $1 AND stable_key = ANY($2) AND pinned = TRUE AND status = 'active'
			ORDER BY id ASC
		`, channelID, pqTextArray(seenKeys))
		if qErr != nil {
			return false, storedGen, qErr
		}
		for rows.Next() {
			var gid int64
			if scanErr := rows.Scan(&gid); scanErr != nil {
				_ = rows.Close()
				return false, storedGen, scanErr
			}
			syncGroups = append(syncGroups, gid)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return false, storedGen, err
		}
		_ = rows.Close()
		if _, err := txRepo.MarkStaleGroups(ctx, channelID, seenKeys, attempted); err != nil {
			return false, storedGen, err
		}
	}

	// Commit group prices, declarations and the recovery outbox atomically.
	var synced []int64
	for _, groupID := range syncGroups {
		affected, err := txRepo.syncBoundGroupRates(ctx, groupID)
		if err != nil {
			return false, storedGen, fmt.Errorf("upmon: sync bound group %d: %w", groupID, err)
		}
		for _, id := range affected {
			if err := enqueueSchedulerOutbox(ctx, tx, service.SchedulerOutboxEventAccountChanged, &id, nil, nil); err != nil {
				return false, storedGen, err
			}
		}
		synced = append(synced, affected...)
	}
	lastResult := "ok"
	lastError := refreshErrorMessage(result)
	if lastError != "" {
		lastResult = "error"
	}
	var committed int64
	err = tx.QueryRowContext(ctx, `UPDATE upmon_refresh_leases SET
		generation=generation+1, last_finished_at=NOW(), last_result=$2, last_error=$3, updated_at=NOW()
		WHERE channel_id=$1 AND generation=$4 AND lease_owner=$5 AND lease_until>clock_timestamp()
		RETURNING generation`, channelID, lastResult, lastError, storedGen, result.LeaseOwner).Scan(&committed)
	if errors.Is(err, sql.ErrNoRows) {
		return false, storedGen, nil
	}
	if err != nil {
		return false, storedGen, err
	}
	if err := tx.Commit(); err != nil {
		return false, storedGen, err
	}
	if syncer, ok := s.accounts.(accountSchedulerSnapshotSyncer); ok && len(synced) > 0 {
		syncer.syncSchedulerAccountSnapshots(ctx, synced)
	}
	return true, committed, nil
}

func refreshErrorMessage(result *service.UpMonRefreshResult) string {
	if result.SessionStageFailed {
		return upmonTruncate(result.SessionError)
	}
	parts := []string{}
	if result.BalanceError != "" {
		parts = append(parts, "balance: "+result.BalanceError)
	}
	if result.CostsError != "" {
		parts = append(parts, "costs: "+result.CostsError)
	}
	if result.RatesError != "" {
		parts = append(parts, "rates: "+result.RatesError)
	}
	if result.AnnouncementsError != "" {
		parts = append(parts, "announcements: "+result.AnnouncementsError)
	}
	if result.SubscriptionsError != "" {
		parts = append(parts, "subscriptions: "+result.SubscriptionsError)
	}
	return upmonTruncate(strings.Join(parts, "; "))
}

func upmonTruncate(s string) string {
	s = strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	if len(s) > 300 {
		return s[:300] + "…"
	}
	return s
}

func floatPtr(f *float64) *decimal.Decimal {
	if f == nil {
		return nil
	}
	d := decimal.NewFromFloat(*f)
	return &d
}

func applyRefreshChannelFields(ctx context.Context, tx *sql.Tx, channelID int64, result *service.UpMonRefreshResult, attempted time.Time) error {
	// Current values are read so a component that failed keeps its previous
	// trusted number untouched.
	var (
		lastBalance, lastToday, lastTotal *decimal.Decimal
		lastBalanceAt, lastTodayAt        *time.Time
	)
	if err := tx.QueryRowContext(ctx, `SELECT last_balance, last_today_cost, last_total_cost, last_balance_at, last_today_cost_at
		FROM upmon_channels WHERE id = $1 FOR UPDATE`, channelID).Scan(&lastBalance, &lastToday, &lastTotal, &lastBalanceAt, &lastTodayAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrUpmonNotFound
		}
		return err
	}

	newBalance, newBalanceAt := lastBalance, lastBalanceAt
	newToday, newTodayAt := lastToday, lastTodayAt
	newTotal := lastTotal

	if result.Balance != nil && result.BalanceError == "" && result.Balance.Balance != nil {
		v := decimal.NewFromFloat(*result.Balance.Balance)
		newBalance = &v
		at := result.Balance.SampledAt.UTC()
		if at.IsZero() {
			at = attempted
		}
		newBalanceAt = &at
	}
	if result.Costs != nil && result.CostsError == "" {
		if result.Costs.TodayCost != nil {
			v := decimal.NewFromFloat(*result.Costs.TodayCost)
			newToday = &v
			at := attempted
			newTodayAt = &at
		}
		if result.Costs.TotalCost != nil {
			v := decimal.NewFromFloat(*result.Costs.TotalCost)
			newTotal = &v
		}
	}
	lastError := refreshErrorMessage(result)
	var lastSuccessAt any
	if result.HasAnySuccess() {
		lastSuccessAt = attempted
	}
	_, err := tx.ExecContext(ctx, `UPDATE upmon_channels SET
		last_balance = $2, last_balance_at = $3,
		last_today_cost = $4, last_today_cost_at = $5, last_total_cost = $6,
		last_error = $7,
		last_checked_at = $8,
		last_success_at = COALESCE($9, last_success_at),
		updated_at = updated_at
		WHERE id = $1`,
		channelID,
		nullableDecimal(newBalance), newBalanceAt,
		nullableDecimal(newToday), newTodayAt, nullableDecimal(newTotal),
		lastError, attempted, lastSuccessAt)
	return err
}

// Use the channel-local key row for all daily data. A missing or incomplete
// upstream page cannot invalidate the last successful list.
func (r *UpstreamMonitorRepository) recordKeyObservations(ctx context.Context, channelID int64, result *service.UpMonRefreshResult, at time.Time) error {
	rows, err := r.db.QueryContext(ctx, "SELECT remote_key_id,source_key FROM upmon_remote_keys WHERE channel_id=$1", channelID)
	if err != nil {
		return err
	}
	defer rows.Close()
	sources := map[string]string{}
	for rows.Next() {
		var remote, source string
		if err := rows.Scan(&remote, &source); err != nil {
			return err
		}
		sources[remote] = source
	}
	if err := rows.Err(); err != nil {
		return err
	}
	groupKeys := make([]string, 0, len(result.KeyReferences))
	for key := range result.KeyGroupSet() {
		groupKeys = append(groupKeys, key)
	}
	sort.Strings(groupKeys)
	if _, err := r.db.ExecContext(ctx, "UPDATE upmon_channels SET key_group_keys=$2 WHERE id=$1", channelID, pq.Array(groupKeys)); err != nil {
		return err
	}
	localIDs := map[int64]int64{}
	for _, ref := range result.KeyReferences {
		remote := strconv.FormatInt(ref.ID, 10)
		source := sources[remote]
		if source == "" {
			source = "remote:" + remote
		}
		key, err := r.UpsertRemoteKey(ctx, UpmonRemoteKeyInput{
			ChannelID: channelID, RemoteKeyID: remote, SourceKey: source,
			Name: ref.Name, MaskedRef: ref.MaskedRef, Status: ref.Status, ObservedAt: &at,
		})
		if err != nil {
			return err
		}
		localIDs[ref.ID] = key.ID
	}
	if _, err := r.db.ExecContext(ctx, "UPDATE upmon_remote_keys SET status='removed',updated_at=NOW() WHERE channel_id=$1 AND status='active' AND source_key LIKE 'remote:%' AND last_seen_at<$2", channelID, at); err != nil {
		return err
	}
	for _, debit := range result.KeyDebits {
		local, ok := localIDs[debit.RemoteKeyID]
		if !ok {
			continue
		}
		if _, err := r.recordDaily(ctx, UpmonDailyInput{
			ChannelID: channelID, RemoteKeyID: &local, BusinessDay: debit.StartDate, Timezone: debit.Timezone,
			Currency: debit.Currency, LatestValue: floatPtr(debit.Amount), ObservedThrough: &at, Source: "upstream_refresh",
		}); err != nil {
			return err
		}
	}
	return nil
}

// applyObservedGroupTx upserts one observed remote group inside tx and returns
// its stable key. Rate fields are always refreshed from the observation (even
// when the operator pinned the group locally, which sets local_modified_at);
// name/description only move while the row has no local edit. Pin state is
// never touched here.
func applyObservedGroupTx(ctx context.Context, tx *sql.Tx, channelID int64, gr *service.UpMonGroupRate, observedAt time.Time) (string, error) {
	var remoteID *int64
	if gr.RemoteGroupID != 0 {
		id := gr.RemoteGroupID
		remoteID = &id
	}
	name := strings.TrimSpace(gr.Name)
	stableKey := upmonGroupStableKey(remoteID, name)
	rateSource := gr.RateSource
	if rateSource == "" {
		rateSource = UpmonRateSourceImportSnapshot
	}
	rawRatio := floatPtr(gr.BaseRate)
	effective := floatPtr(gr.EffectiveRate)
	description := gr.Description
	// Read the previous rate before the upsert. The post-commit mail hook will
	// only see the new rate in the database, so carry both values on the result.
	gr.PreviousEffectiveRate = nil
	gr.ChangeDedupKey = ""
	if effective != nil {
		var groupID, revision int64
		var previous *decimal.Decimal
		err := tx.QueryRowContext(ctx, "SELECT id,revision,effective_base_ratio FROM upmon_groups WHERE channel_id=$1 AND stable_key=$2 FOR UPDATE", channelID, stableKey).Scan(&groupID, &revision, &previous)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
		if previous != nil && !previous.Equal(*effective) {
			old, _ := previous.Float64()
			gr.PreviousEffectiveRate = &old
			gr.ChangeDedupKey = fmt.Sprintf("rate_changed:%s:revision:%d", stableKey, revision+1)
			repo := &UpstreamMonitorRepository{db: tx}
			if _, _, err := repo.UpsertEvent(ctx, UpmonEventInput{ChannelID: channelID, GroupID: &groupID, SourceKey: stableKey,
				EventType: "rate_changed", DedupKey: gr.ChangeDedupKey, OccurredAt: observedAt, Source: "upstream_refresh", Severity: "warning", Summary: name,
				Payload: map[string]any{"model_name": name, "old_ratio": old, "new_ratio": *gr.EffectiveRate},
			}); err != nil {
				return "", err
			}
		}
	}

	if _, err := tx.ExecContext(ctx, `INSERT INTO upmon_groups
		(channel_id, remote_group_id, stable_key, name, description, pinned, pinned_source, raw_ratio,
		 effective_base_ratio, rate_source, rate_observed_at, first_seen_at, last_seen_at, status, status_reason)
		VALUES ($1,$2,$3,$4,$5,FALSE,$6,$7,$8,$9,$10,$10,$10,'active','')
		ON CONFLICT (channel_id, stable_key) DO UPDATE SET
			name = CASE WHEN upmon_groups.local_modified_at IS NULL THEN EXCLUDED.name ELSE upmon_groups.name END,
			description = CASE WHEN upmon_groups.local_modified_at IS NULL THEN EXCLUDED.description ELSE upmon_groups.description END,
			status = CASE WHEN upmon_groups.status = 'missing' THEN 'active' ELSE upmon_groups.status END,
   status_reason = CASE WHEN upmon_groups.status = 'missing' THEN '' ELSE upmon_groups.status_reason END,
   raw_ratio = EXCLUDED.raw_ratio,
			effective_base_ratio = CASE
				WHEN EXCLUDED.effective_base_ratio IS NULL THEN upmon_groups.effective_base_ratio
				ELSE EXCLUDED.effective_base_ratio END,
			rate_source = EXCLUDED.rate_source,
			rate_observed_at = GREATEST(COALESCE(upmon_groups.rate_observed_at, EXCLUDED.rate_observed_at), EXCLUDED.rate_observed_at),
			last_seen_at = EXCLUDED.last_seen_at,
			revision = upmon_groups.revision + 1,
			updated_at = NOW()`,
		channelID, remoteID, stableKey, name, description, UpmonPinnedSourceNone,
		nullableDecimal(rawRatio), nullableDecimal(effective), rateSource, observedAt); err != nil {
		return "", err
	}
	return stableKey, nil
}

// pqTextArray renders a text[] literal for ANY($n::text[]).
func pqTextArray(values []string) string {
	escaped := make([]string, 0, len(values))
	for _, v := range values {
		v = strings.ReplaceAll(v, `\`, `\\`)
		v = strings.ReplaceAll(v, `"`, `\"`)
		escaped = append(escaped, `"`+v+`"`)
	}
	return "{" + strings.Join(escaped, ",") + "}"
}

// logRefreshError is a tiny indirection so tests can keep the store quiet.
var logRefreshError = func(msg string, channelID, accountID int64, err error) {
	_ = msg
	_ = channelID
	_ = accountID
	_ = err
}

// recordRefreshObservationTx writes the refresh observation into upmon_samples
// and the channel-scope upmon_daily row in the same transaction that moves the
// channel's last_* fields. Both are keyed by the refresh generation so a
// duplicate result cannot double-write, and the daily row is keyed by the
// channel's own timezone natural day (never the server's).
func recordRefreshObservationTx(ctx context.Context, tx *sql.Tx, channelID, generation int64, result *service.UpMonRefreshResult, attempted time.Time) error {
	var timezoneName, currency string
	if err := tx.QueryRowContext(ctx, `SELECT timezone, currency FROM upmon_channels WHERE id = $1`, channelID).Scan(&timezoneName, &currency); err != nil {
		return err
	}
	loc, locErr := time.LoadLocation(strings.TrimSpace(timezoneName))
	if locErr != nil || timezoneName == "" {
		loc = time.UTC
	}
	businessDay := attempted.In(loc).Format("2006-01-02")
	bizTZ := strings.TrimSpace(timezoneName)
	if bizTZ == "" {
		bizTZ = "UTC"
	}

	balanceOK := result.Balance != nil && result.BalanceError == "" && result.Balance.Balance != nil
	costsOK := result.Costs != nil && result.CostsError == "" && (result.Costs.TodayCost != nil || result.Costs.TotalCost != nil)
	if !balanceOK && !costsOK {
		// A failed refresh must not create a fake zero sample or an empty day
		// row; the last trusted values stay untouched.
		return nil
	}

	obsCurrency := currency
	if result.Balance != nil && result.Balance.Currency != "" {
		obsCurrency = result.Balance.Currency
	} else if result.Costs != nil && result.Costs.Currency != "" {
		obsCurrency = result.Costs.Currency
	}

	if balanceOK {
		bal := decimal.NewFromFloat(*result.Balance.Balance)
		sampledAt := result.Balance.SampledAt.UTC()
		if sampledAt.IsZero() {
			sampledAt = attempted
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO upmon_samples
			(channel_id, sample_key, kind, sampled_at, balance_normalized, normalized_currency, refresh_generation, source_table)
			VALUES ($1,$2,'balance',$3,$4,$5,$6,'upstream_refresh')
			ON CONFLICT (sample_key) DO NOTHING`,
			channelID, fmt.Sprintf("upstream_refresh:balance:%d:%d", channelID, generation), sampledAt,
			nullableDecimal(&bal), obsCurrency, generation); err != nil {
			return err
		}
	}

	var todayCost, totalCost *decimal.Decimal
	if costsOK {
		if result.Costs.TodayCost != nil {
			v := decimal.NewFromFloat(*result.Costs.TodayCost)
			todayCost = &v
		}
		if result.Costs.TotalCost != nil {
			v := decimal.NewFromFloat(*result.Costs.TotalCost)
			totalCost = &v
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO upmon_samples
			(channel_id, sample_key, kind, sampled_at, today_cost_normalized, total_cost_normalized, normalized_currency, refresh_generation, source_table)
			VALUES ($1,$2,'cost',$3,$4,$5,$6,$7,'upstream_refresh')
			ON CONFLICT (sample_key) DO NOTHING`,
			channelID, fmt.Sprintf("upstream_refresh:cost:%d:%d", channelID, generation), attempted,
			nullableDecimal(todayCost), nullableDecimal(totalCost), obsCurrency, generation); err != nil {
			return err
		}
	}

	var closing *decimal.Decimal
	if balanceOK {
		v := decimal.NewFromFloat(*result.Balance.Balance)
		closing = &v
	}
	observedThrough := attempted
	nullReason := ""
	if todayCost == nil {
		nullReason = "no cost snapshot for the day; closing balance only"
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO upmon_daily
		(channel_id, scope, remote_key_id, business_day, timezone, currency, latest_value, final_value,
		 cumulative_value, closing_balance, completeness, null_reason, observed_through, source)
		VALUES ($1,'channel',NULL,$2::date,$3,$4,$5,$6,$7,$8,'partial',$9,$10,'upstream_refresh')
		ON CONFLICT (channel_id, business_day, timezone) WHERE scope = 'channel' DO UPDATE SET
			currency = CASE WHEN EXCLUDED.currency <> '' THEN EXCLUDED.currency ELSE upmon_daily.currency END,
			latest_value = COALESCE(EXCLUDED.latest_value, upmon_daily.latest_value),
			final_value = COALESCE(EXCLUDED.final_value, upmon_daily.final_value),
			cumulative_value = COALESCE(EXCLUDED.cumulative_value, upmon_daily.cumulative_value),
			closing_balance = COALESCE(EXCLUDED.closing_balance, upmon_daily.closing_balance),
			null_reason = CASE WHEN EXCLUDED.null_reason <> '' THEN EXCLUDED.null_reason ELSE upmon_daily.null_reason END,
			observed_through = GREATEST(COALESCE(upmon_daily.observed_through, EXCLUDED.observed_through), EXCLUDED.observed_through),
			revision = upmon_daily.revision + 1,
			updated_at = NOW()
		WHERE upmon_daily.observed_through IS NULL OR EXCLUDED.observed_through >= upmon_daily.observed_through`,
		channelID, businessDay, bizTZ, obsCurrency,
		nullableDecimal(todayCost), nullableDecimal(todayCost), nullableDecimal(totalCost),
		nullableDecimal(closing), nullReason, observedThrough); err != nil {
		return err
	}
	return nil
}
