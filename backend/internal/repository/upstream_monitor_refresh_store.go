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
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lib/pq"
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
	accounts  service.AccountRepository
	encryptor service.SecretEncryptor
	now       func() time.Time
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
	return &UpMonRefreshStore{repo: repo, accounts: accounts, encryptor: encryptor, now: time.Now}
}

func (s *UpMonRefreshStore) nowTime() time.Time {
	if s != nil && s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

// The lists contain only candidate IDs. Each channel's current configuration
// is read independently after the refresh service acquires its lease.
func (s *UpMonRefreshStore) ListMonitorEnabledForRefresh(ctx context.Context) ([]service.UpMonRefreshChannel, error) {
	return s.listForRefresh(ctx, false)
}

func (s *UpMonRefreshStore) ListDueForRefresh(ctx context.Context) ([]service.UpMonRefreshChannel, error) {
	return s.listForRefresh(ctx, true)
}

var upmonDueForRefresh = `NOT (` + upmonAutoRefreshPaused + `) AND (last_checked_at IS NULL OR
	last_checked_at + COALESCE(NULLIF(GREATEST(refresh_interval_seconds, 0), 0), ` + upmonRefreshIntervalSQL + `) * INTERVAL '1 second' <= %s)`

func (s *UpMonRefreshStore) listForRefresh(ctx context.Context, dueOnly bool) ([]service.UpMonRefreshChannel, error) {
	query := `SELECT id FROM upmon_channels WHERE monitor_enabled`
	if dueOnly {
		query += ` AND ` + fmt.Sprintf(upmonDueForRefresh, "NOW()")
	}
	rows, err := s.repo.db.QueryContext(ctx, query+` ORDER BY sort_order DESC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []service.UpMonRefreshChannel
	for rows.Next() {
		var candidate service.UpMonRefreshChannel
		if err := rows.Scan(&candidate.Config.ID); err != nil {
			return nil, err
		}
		candidate.Enabled = true
		out = append(out, candidate)
	}
	return out, rows.Err()
}

// LoadBindingKeysChannel avoids loading usage windows, prices or historical
// debits when an administrator opens the upstream key selector.
func (s *UpMonRefreshStore) LoadBindingKeysChannel(ctx context.Context, channelID uint) (*service.UpMonRefreshChannel, error) {
	channel, err := s.repo.GetChannel(ctx, int64(channelID))
	if err != nil {
		return nil, err
	}
	target := &service.UpMonRefreshChannel{
		ChannelRevision:   channel.Revision,
		Enabled:           channel.MonitorEnabled,
		AutoRefreshPaused: channel.AutoRefreshPaused,
	}
	if channel.AutoRefreshPaused {
		return target, nil
	}
	cfg, state, err := s.channelConfig(ctx, channel)
	if err != nil {
		return nil, err
	}
	target.Config, target.CredentialState = *cfg, state
	return target, nil
}

// PersistBindingKeys uses the same lease and revision fence as a scheduled
// refresh. Updating just the directory must not move the billing or polling clock.
func (s *UpMonRefreshStore) PersistBindingKeys(ctx context.Context, channelID uint, revision int64, owner string, refs []service.UpMonKeyReference, observedAt time.Time) error {
	if owner == "" || refs == nil || observedAt.IsZero() {
		return ErrUpmonStaleGeneration
	}
	return s.repo.channelTransaction(ctx, func(repo *UpstreamMonitorRepository) error {
		var owns bool
		err := repo.db.QueryRowContext(ctx, `SELECT lease_owner=$2 AND COALESCE(lease_until>clock_timestamp(),false)
			FROM upmon_refresh_leases WHERE channel_id=$1 FOR UPDATE`, channelID, owner).Scan(&owns)
		if err != nil {
			return upmonErrNoRows(err)
		}
		if !owns {
			return ErrUpmonStaleGeneration
		}
		var kind, timezone string
		err = repo.db.QueryRowContext(ctx, `SELECT type, timezone FROM upmon_channels WHERE id=$1 AND revision=$2 FOR UPDATE`, channelID, revision).Scan(&kind, &timezone)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrUpmonRevisionConflict
		}
		if err != nil {
			return err
		}
		tz, loc := service.UpMonChannelBusinessTimezone(timezone)
		result := &service.UpMonRefreshResult{ChannelType: kind, KeyReferences: refs}
		return repo.recordKeyObservations(ctx, int64(channelID), result, observedAt.UTC(), tz, observedAt.In(loc).Format(time.DateOnly))
	})
}

func (s *UpMonRefreshStore) LoadRefreshChannel(ctx context.Context, channelID uint, dueOnly bool) (*service.UpMonRefreshChannel, error) {
	return s.LoadRefreshChannelAt(ctx, channelID, dueOnly, s.nowTime())
}

func (s *UpMonRefreshStore) LoadRefreshChannelAt(ctx context.Context, channelID uint, dueOnly bool, attemptedAt time.Time) (*service.UpMonRefreshChannel, error) {
	query := `SELECT ` + upmonChannelColumns + ` FROM upmon_channels WHERE id=$1 AND monitor_enabled AND (NOT $2::boolean OR (` +
		fmt.Sprintf(upmonDueForRefresh, "$3::timestamptz") + `))`
	ch, err := scanUpmonChannel(s.repo.db.QueryRowContext(ctx, query, channelID, dueOnly, attemptedAt))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	cfg, state, err := s.channelConfig(ctx, ch)
	if err != nil {
		return nil, err
	}
	override, err := s.loadOverrideSnapshot(ctx, ch)
	if err != nil {
		return nil, err
	}
	tz, loc := service.UpMonChannelBusinessTimezone(cfg.Timezone)
	day := attemptedAt.In(loc)
	calendarDay := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.UTC)
	start := service.UpMonBusinessDayStart(calendarDay, loc)
	end := service.UpMonBusinessDayStart(calendarDay.AddDate(0, 0, 1), loc)
	// A shared key is queried once if any of its bindings overlaps this business day.
	rows, err := s.repo.db.QueryContext(ctx, `SELECT DISTINCT k.remote_key_id
		FROM upmon_remote_keys k
		JOIN upmon_bindings b ON b.remote_key_id=k.id AND b.channel_id=k.channel_id
		WHERE k.channel_id=$1 AND b.started_at < $3
		  AND NOT starts_with(k.source_key, $4)
		  AND (b.ended_at IS NULL OR (b.ended_at > $2 AND b.ended_at > b.started_at))
		ORDER BY k.remote_key_id`, channelID, start, end, service.UpMonProbeSource+":")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var bound []int64
	for rows.Next() {
		var remote string
		if err := rows.Scan(&remote); err != nil {
			return nil, err
		}
		if id, err := strconv.ParseInt(remote, 10, 64); err == nil && id > 0 {
			bound = append(bound, id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var dayChecks []service.UpMonDayCheck
	if dueOnly && supportsUpmonDayClose(cfg.Timezone, tz) {
		firstCheck := start.Add(30 * time.Minute)
		if !attemptedAt.Before(firstCheck) {
			windowStart := firstCheck.Add(attemptedAt.Sub(firstCheck).Truncate(time.Hour))
			yesterday := calendarDay.AddDate(0, 0, -1)
			checkCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			dayChecks, err = s.loadDayChecks(checkCtx, ch, tz, yesterday.Format(time.DateOnly), service.UpMonBusinessDayStart(yesterday, loc), start, windowStart)
			cancel()
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				dayChecks = nil
				slog.Warn("upstream_monitor_day_checks_unavailable", "channel_id", ch.ID)
			}
		}
	}
	return &service.UpMonRefreshChannel{
		Config:              *cfg,
		CredentialState:     state,
		BoundRemoteIDs:      bound,
		DayChecks:           dayChecks,
		IgnoreAnnouncements: ch.IgnoreAnnouncements,
		SubscriptionEnabled: ch.SubscriptionEnabled,
		Override:            override,
		ChannelRevision:     ch.Revision,
		Enabled:             ch.MonitorEnabled,
	}, nil
}

func (s *UpMonRefreshStore) channelConfig(ctx context.Context, ch *UpmonChannel) (*service.UpMonChannelConfig, string, error) {
	cfg := &service.UpMonChannelConfig{
		ID:                     uint(ch.ID),
		RechargeMultiplier:     ch.RechargeMultiplier,
		RechargeMultiplierMode: ch.RechargeMultiplierMode,
		Type:                   service.UpMonChannelType(ch.Type),
		SiteURL:                ch.SiteURL,
		Username:               ch.Username,
		CredentialMode:         ch.CredentialMode,
		Timezone:               ch.Timezone,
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
			return cfg, "missing", nil
		}
		return nil, "", err
	}
	if cred.State != "wrapped" {
		return cfg, cred.State, nil
	}
	if s.encryptor == nil {
		return cfg, "needs_reauth", nil
	}
	plain, decErr := s.encryptor.Decrypt(cred.CipherText)
	if decErr != nil || strings.TrimSpace(plain) == "" {
		return cfg, "needs_reauth", nil
	}
	cfg.CredentialMode = cred.CredentialMode
	cfg.Password = plain
	return cfg, cred.State, nil
}

// RotateRefreshCredential serializes with administrative credential edits and
// imports. The exchange can invalidate the old token, so its replacement is
// committed separately from optional observations and survives request cancellation.
func (s *UpMonRefreshStore) RotateRefreshCredential(ctx context.Context, channel *service.UpMonRefreshChannel, owner string, rotate func(context.Context) (*service.UpMonSession, error)) (*service.UpMonSession, error) {
	const exchangeTimeout = 8 * time.Second
	const transactionTimeout = 12 * time.Second
	unavailable := service.UpMonAdminError(service.UpMonAdminErrUnavailable, "refresh credential unavailable")
	superseded := service.UpMonAdminError(service.UpMonAdminErrRevisionConflict, "refresh credential changed")
	if s.encryptor == nil || channel.ChannelRevision <= 0 || channel.Generation <= 0 || owner == "" {
		return nil, unavailable
	}
	id := channel.Config.ID
	txCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), transactionTimeout)
	defer cancel()
	tx, err := upmonBeginTx(txCtx, s.repo.db)
	if err != nil {
		return nil, unavailable
	}
	defer func() { _ = tx.Rollback() }()
	var current bool
	err = tx.QueryRowContext(txCtx, `SELECT generation=$2 AND lease_owner=$3 AND COALESCE(lease_until > clock_timestamp() + $4 * interval '1 second', FALSE)
		FROM upmon_refresh_leases WHERE channel_id=$1 FOR UPDATE`, id, channel.Generation, owner, transactionTimeout.Seconds()).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !current) {
		return nil, superseded
	}
	if err != nil {
		return nil, unavailable
	}
	err = tx.QueryRowContext(txCtx, `SELECT monitor_enabled AND revision=$2 AND type='sub2api' AND credential_mode='token'
		FROM upmon_channels WHERE id=$1 FOR UPDATE`, id, channel.ChannelRevision).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !current) {
		return nil, superseded
	}
	if err != nil {
		return nil, unavailable
	}
	var cipher string
	err = tx.QueryRowContext(txCtx, `SELECT cipher_text FROM upmon_credentials
		WHERE channel_id=$1 AND credential_mode='token' AND state='wrapped' FOR UPDATE`, id).Scan(&cipher)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, superseded
	}
	if err != nil {
		return nil, unavailable
	}
	plain, err := s.encryptor.Decrypt(cipher)
	if err != nil || plain != channel.Config.Password {
		return nil, superseded
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	exchangeCtx, cancelExchange := context.WithTimeout(txCtx, exchangeTimeout)
	session, err := rotate(exchangeCtx)
	cancelExchange()
	if err != nil {
		return nil, err
	}
	if session == nil || strings.TrimSpace(session.AccessToken) == "" || strings.TrimSpace(session.RefreshToken) == "" {
		return nil, &service.UpMonError{Kind: service.UpMonErrInvalidResponse}
	}
	// The official token pair is stored under the existing wrapped credential.
	// Source provenance and channel configuration revision stay intact.
	rotated, err := json.Marshal(map[string]string{
		"access_token":  session.AccessToken,
		"refresh_token": session.RefreshToken,
	})
	if err != nil {
		return nil, unavailable
	}
	cipher, err = s.encryptor.Encrypt(string(rotated))
	if err != nil {
		return nil, unavailable
	}
	_, err = tx.ExecContext(txCtx, `UPDATE upmon_credentials SET cipher_text=$2, wrapped_at=NOW(), updated_at=NOW() WHERE channel_id=$1`, id, cipher)
	if err != nil {
		return nil, unavailable
	}
	if err := tx.Commit(); err != nil {
		return nil, unavailable
	}
	return session, nil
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

	tx, err := upmonBeginTx(ctx, s.repo.db)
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
	var timezoneName, currency string
	if err := tx.QueryRowContext(ctx, `SELECT timezone, currency FROM upmon_channels WHERE id=$1`, channelID).Scan(&timezoneName, &currency); err != nil {
		return false, storedGen, err
	}
	bizTZ, loc := service.UpMonChannelBusinessTimezone(timezoneName)
	day := attempted.In(loc)
	if err := recordRefreshObservationTx(ctx, tx, channelID, storedGen, result, attempted, bizTZ, day.Format(time.DateOnly), currency); err != nil {
		return false, storedGen, err
	}

	txRepo := s.repo.withDB(tx)
	if result.KeyReferences != nil || len(result.KeyDebits) > 0 {
		if err := txRepo.recordKeyObservations(ctx, channelID, result, attempted, bizTZ, day.Format(time.DateOnly)); err != nil {
			return false, storedGen, err
		}
	}
	if (len(result.DayCheckIDs) > 0 || len(result.ClosedDebits) > 0) && result.ChannelRevision > 0 && supportsUpmonDayClose(timezoneName, bizTZ) {
		if err := txRepo.recordClosedDebits(ctx, channelID, result, attempted, bizTZ, loc); err != nil {
			return false, storedGen, err
		}
	}
	if len(result.Announcements) > 0 && result.AnnouncementsError == "" {
		if err := txRepo.recordObservedAnnouncements(ctx, channelID, result.Announcements, attempted); err != nil {
			return false, storedGen, err
		}
	}

	// A successful group catalog remains useful when only the personal
	// overrides fail. It cannot move any effective rate or retire a group.
	var syncGroups []int64
	if result.Rates != nil && result.Rates.Groups != nil {
		trustedRates := result.RatesError == ""
		// Keep connector-owned snapshots immutable when attaching the previous rate.
		result.Rates.Groups = append([]service.UpMonGroupRate{}, result.Rates.Groups...)
		seenKeys := make([]string, 0, len(result.Rates.Groups))
		for i := range result.Rates.Groups {
			gr := &result.Rates.Groups[i]
			observed, upsertErr := applyObservedGroupTx(ctx, tx, channelID, gr, attempted, trustedRates)
			if upsertErr != nil {
				return false, storedGen, upsertErr
			}
			if observed != "" {
				seenKeys = append(seenKeys, observed)
			}
		}
		if trustedRates {
			// Only observed groups with bindings need to propagate their prices.
			rows, qErr := tx.QueryContext(ctx, `
			SELECT id FROM upmon_groups
			WHERE channel_id = $1 AND stable_key = ANY($2) AND status = 'active' AND rate_source <> $3
			  AND EXISTS (SELECT 1 FROM upmon_bindings b WHERE b.group_id=upmon_groups.id AND b.ended_at IS NULL)
			ORDER BY id ASC
		`, channelID, pqTextArray(seenKeys), service.UpMonProbeSource)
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
	}

	// Commit group prices, declarations and the recovery outbox atomically.
	for _, groupID := range syncGroups {
		if _, err := txRepo.syncBoundGroupRates(ctx, groupID, true); err != nil {
			return false, storedGen, fmt.Errorf("upmon: sync bound group %d: %w", groupID, err)
		}
	}
	lastResult := "ok"
	lastError := refreshErrorMessage(result)
	if lastError != "" {
		lastResult = "error"
	}
	if result.BlocksAutomaticRefresh() && result.ChannelRevision > 0 {
		lastResult = "blocked:" + strconv.FormatInt(result.ChannelRevision, 10)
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
	syncer, _ := s.accounts.(accountSchedulerSnapshotSyncer)
	txRepo.syncCommittedAccounts(ctx, syncer)
	return true, committed, nil
}

func (r *UpstreamMonitorRepository) recordObservedAnnouncements(ctx context.Context, channelID int64, items []service.UpMonAnnouncement, observedAt time.Time) error {
	for _, item := range items {
		key := strings.TrimSpace(item.SourceKey)
		if key == "" {
			continue
		}
		occurredAt := observedAt
		if item.PublishedAt != nil {
			occurredAt = *item.PublishedAt
		} else if item.SourceUpdatedAt != nil {
			occurredAt = *item.SourceUpdatedAt
		}
		payload := map[string]any{
			"source_key": key, "title": item.Title, "content": item.Content, "type": item.Type,
			"published_at": timeAny(item.PublishedAt), "source_updated_at": timeAny(item.SourceUpdatedAt),
		}
		data, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		// Keep the event identity, original order, import provenance and mail metadata.
		// A revision must be newer than the stored upstream version. Older
		// notification rows with no content can also be filled in.
		if _, err := r.db.ExecContext(ctx, `INSERT INTO upmon_events
			(channel_id, dedup_key, event_type, source_key, occurred_at, summary, payload, source)
			VALUES ($1, $2, 'announcement', $3, $4, $5, $6::jsonb, 'upstream_refresh')
			ON CONFLICT (channel_id, dedup_key) DO UPDATE SET
				source_key=EXCLUDED.source_key, summary=EXCLUDED.summary,
				payload=upmon_events.payload || jsonb_strip_nulls(EXCLUDED.payload), updated_at=NOW()
			WHERE upmon_events.event_type='announcement' AND (
				upmon_events.payload->>'content' IS NULL OR
				$7::timestamptz > COALESCE((upmon_events.payload->>'source_updated_at')::timestamptz,
					(upmon_events.payload->>'published_at')::timestamptz, '-infinity'::timestamptz))`,
			channelID, "announcement:"+key, key, occurredAt, item.Title, string(data), item.SourceUpdatedAt); err != nil {
			return err
		}
	}
	return nil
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
	if result.TodayCostError != "" {
		parts = append(parts, "today_cost: "+result.TodayCostError)
	}
	if result.TotalCostError != "" {
		parts = append(parts, "total_cost: "+result.TotalCostError)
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
	if result.TimedOut {
		parts = append(parts, "refresh: upstream network: context deadline exceeded")
	}
	return strings.Join(parts, "; ")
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

const (
	UpmonDailySourceRefreshUnverified = "upstream_refresh_unverified"
	upmonRefreshSource                = "upstream_refresh"
	upmonUnverifiedCostReason         = "unverified_cost"
)

func upmonRefreshCostSource(channelType string, unverified bool) string {
	if unverified {
		return UpmonDailySourceRefreshUnverified
	}
	if channelType == string(service.UpMonTypeSub2API) {
		return UpmonDailySourceRefreshNormalized
	}
	return upmonRefreshSource
}

func upmonRefreshCostAmount(amount *float64, exact *decimal.Decimal) *decimal.Decimal {
	if exact != nil {
		return exact
	}
	return floatPtr(amount)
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
	if result.Costs != nil && result.CostsError == "" && !result.Costs.Unverified {
		if result.Costs.TodayCost != nil {
			newToday = upmonRefreshCostAmount(result.Costs.TodayCost, result.Costs.TodayCostDecimal)
			at := attempted
			newTodayAt = &at
		}
		if result.Costs.TotalCost != nil {
			newTotal = upmonRefreshCostAmount(result.Costs.TotalCost, result.Costs.TotalCostDecimal)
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
func (r *UpstreamMonitorRepository) recordKeyObservations(ctx context.Context, channelID int64, result *service.UpMonRefreshResult, at time.Time, bizTZ, businessDay string) error {
	newAPI := result.ChannelType == string(service.UpMonTypeNewAPI)
	var namedKeys []int64
	var observedHashes []string
	observeName := func(localID int64, name string) {
		if newAPI && strings.TrimSpace(name) != "" {
			namedKeys = append(namedKeys, localID)
			observedHashes = append(observedHashes, fmt.Sprintf("%x", sha256.Sum256([]byte(name))))
		}
	}
	rows, err := r.db.QueryContext(ctx, "SELECT id,remote_key_id,source_key FROM upmon_remote_keys WHERE channel_id=$1", channelID)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	sources := map[string]string{}
	localIDs := map[string]int64{}
	for rows.Next() {
		var id int64
		var remote, source string
		if err := rows.Scan(&id, &remote, &source); err != nil {
			return err
		}
		sources[remote] = source
		if !strings.HasPrefix(source, service.UpMonProbeSource+":") {
			localIDs[remote] = id
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if result.KeyReferences != nil {
		groupKeys := make([]string, 0, len(result.KeyReferences))
		for key := range result.KeyGroupSet() {
			groupKeys = append(groupKeys, key)
		}
		sort.Strings(groupKeys)
		if _, err := r.db.ExecContext(ctx, "UPDATE upmon_channels SET key_group_keys=$2 WHERE id=$1", channelID, pq.Array(groupKeys)); err != nil {
			return err
		}
		for _, ref := range result.KeyReferences {
			remote := strconv.FormatInt(ref.ID, 10)
			source := sources[remote]
			if strings.HasPrefix(source, service.UpMonProbeSource+":") {
				// The numeric ID conflicts with a local credential reference. Do not adopt it.
				continue
			}
			if source == "" {
				source = "remote:" + remote
			}
			key, err := r.UpsertRemoteKey(ctx, UpmonRemoteKeyInput{
				ChannelID: channelID, RemoteKeyID: remote, SourceKey: source, GroupStableKey: ref.GroupKey,
				Name: ref.Name, MaskedRef: ref.MaskedRef, Status: ref.Status, ObservedAt: &at,
			})
			if err != nil {
				return err
			}
			localIDs[remote] = key.ID
			observeName(key.ID, ref.Name)
		}
		if _, err := r.db.ExecContext(ctx, "UPDATE upmon_remote_keys SET status='removed',updated_at=NOW() WHERE channel_id=$1 AND status='active' AND starts_with(source_key, 'remote:') AND last_seen_at<$2", channelID, at); err != nil {
			return err
		}
	}
	if newAPI {
		for _, debit := range result.KeyDebits {
			if debit == nil || debit.StartDate != businessDay || debit.Timezone != bizTZ {
				continue
			}
			if local, ok := localIDs[strconv.FormatInt(debit.RemoteKeyID, 10)]; ok {
				observeName(local, debit.TokenName)
			}
		}
		if len(namedKeys) != 0 {
			// A name observed in the catalog can change even when the debit read fails.
			_, err := r.db.ExecContext(ctx, `UPDATE upmon_daily d
				SET debit_basis=jsonb_set(d.debit_basis, '{token_name_changed}', 'true'), revision=d.revision+1, updated_at=NOW()
				WHERE d.channel_id=$1 AND d.business_day=$2::date AND d.timezone=$3 AND d.scope='remote_key'
				  AND d.currency='USD' AND d.completeness='partial' AND d.finalized_at IS NULL
				  AND (d.observed_through IS NULL OR d.observed_through <= $4)
				  AND d.debit_basis->'token_name_changed' IS DISTINCT FROM 'true'::jsonb
				  AND EXISTS (SELECT 1 FROM unnest($5::bigint[], $6::text[]) AS observed(id, name_hash)
				    WHERE observed.id=d.remote_key_id AND observed.name_hash <> d.debit_basis->>'token_name_hash')`,
				channelID, businessDay, bizTZ, at.Round(time.Microsecond), pq.Array(namedKeys), pq.Array(observedHashes))
			if err != nil {
				return err
			}
		}
	}
	for _, debit := range result.KeyDebits {
		if debit == nil || debit.Amount == nil {
			continue
		}
		local, ok := localIDs[strconv.FormatInt(debit.RemoteKeyID, 10)]
		if !ok {
			continue
		}
		amount := upmonRefreshCostAmount(debit.Amount, debit.AmountDecimal)
		dailySource := upmonRefreshCostSource(result.ChannelType, debit.Unverified)
		nullReason := ""
		if debit.Unverified {
			nullReason = upmonUnverifiedCostReason
		}
		var basis *string
		if debit.StartDate == businessDay && debit.Timezone == bizTZ && debit.Currency == "USD" && !debit.Unverified {
			basis, err = marshalUpmonDebitBasis(result.KeyDebitBasis(debit))
			if err != nil {
				return err
			}
		}
		var final *decimal.Decimal
		if !newAPI && dailySource != upmonRefreshSource {
			// Daily readers prefer final_value when it is present.
			final = amount
		}
		if _, err := r.recordDaily(ctx, UpmonDailyInput{
			ChannelID: channelID, RemoteKeyID: &local, BusinessDay: debit.StartDate, Timezone: debit.Timezone,
			Currency: debit.Currency, LatestValue: amount, FinalValue: final, ObservedThrough: &at, Source: dailySource, NullReason: nullReason,
			debitBasis: basis, newAPIKey: newAPI,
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
// never touched here. A stable-key collision with a probe group leaves the
// local identity intact and prevents automatic binding or rate updates.
func applyObservedGroupTx(ctx context.Context, tx *sql.Tx, channelID int64, gr *service.UpMonGroupRate, observedAt time.Time, trusted bool) (string, error) {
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
	var rateObservedAt any = observedAt
	if !trusted {
		effective = nil
		rateObservedAt = nil
		rateSource = service.UpMonRateSourceBaseOverrideUnknown
	}
	var groupID, revision int64
	var previous *decimal.Decimal
	var existingSource string
	err := tx.QueryRowContext(ctx, "SELECT id,revision,effective_base_ratio,rate_source FROM upmon_groups WHERE channel_id=$1 AND stable_key=$2 FOR UPDATE", channelID, stableKey).Scan(&groupID, &revision, &previous, &existingSource)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if existingSource == service.UpMonProbeSource {
		if trusted {
			_, err := tx.ExecContext(ctx, `UPDATE upmon_groups SET status='needs_review',
				status_reason='remote group identity conflicts with local billing probe', revision=revision+1, updated_at=NOW()
				WHERE id=$1 AND status <> 'needs_review'`, groupID)
			return "", err
		}
		return "", nil
	}
	if effective != nil && previous != nil && !previous.Equal(*effective) {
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

	if _, err := tx.ExecContext(ctx, `INSERT INTO upmon_groups
		(channel_id, remote_group_id, stable_key, name, description, pinned, pinned_source, raw_ratio,
		 effective_base_ratio, rate_source, rate_observed_at, first_seen_at, last_seen_at, status, status_reason)
		VALUES ($1,$2,$3,$4,$5,FALSE,$6,$7,$8,$9,$10,$11,$11,'active','')
		ON CONFLICT (channel_id, stable_key) DO UPDATE SET
			name = CASE WHEN upmon_groups.local_modified_at IS NULL THEN EXCLUDED.name ELSE upmon_groups.name END,
			description = CASE WHEN upmon_groups.local_modified_at IS NULL THEN EXCLUDED.description ELSE upmon_groups.description END,
			status = CASE WHEN upmon_groups.status = 'missing' THEN 'active' ELSE upmon_groups.status END,
			status_reason = CASE WHEN upmon_groups.status = 'missing' THEN '' ELSE upmon_groups.status_reason END,
			raw_ratio = EXCLUDED.raw_ratio,
			effective_base_ratio = CASE
				WHEN EXCLUDED.effective_base_ratio IS NULL THEN upmon_groups.effective_base_ratio
				ELSE EXCLUDED.effective_base_ratio END,
			rate_source = CASE WHEN $12 THEN EXCLUDED.rate_source ELSE upmon_groups.rate_source END,
			rate_observed_at = GREATEST(COALESCE(upmon_groups.rate_observed_at, EXCLUDED.rate_observed_at), EXCLUDED.rate_observed_at),
			last_seen_at = EXCLUDED.last_seen_at,
			revision = upmon_groups.revision + 1,
			updated_at = NOW()
		WHERE upmon_groups.rate_source <> $13`,
		channelID, remoteID, stableKey, name, description, UpmonPinnedSourceNone,
		nullableDecimal(rawRatio), nullableDecimal(effective), rateSource, rateObservedAt, observedAt, trusted, service.UpMonProbeSource); err != nil {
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

// recordRefreshObservationTx writes the refresh observation into upmon_samples
// and the channel-scope upmon_daily row in the same transaction that moves the
// channel's last_* fields. Both are keyed by the refresh generation so a
// duplicate result cannot double-write, and the daily row is keyed by the
// channel's own timezone natural day (never the server's).
func recordRefreshObservationTx(ctx context.Context, tx *sql.Tx, channelID, generation int64, result *service.UpMonRefreshResult, attempted time.Time, bizTZ, businessDay, currency string) error {
	balanceOK := result.Balance != nil && result.BalanceError == "" && result.Balance.Balance != nil
	costsOK := result.Costs != nil && result.CostsError == "" && (result.Costs.TodayCost != nil || result.Costs.TotalCost != nil)
	if !balanceOK && !costsOK {
		// A failed refresh must not create a fake zero sample or an empty day
		// row; the last trusted values stay untouched.
		return nil
	}

	balanceCurrency, costCurrency := currency, currency
	if balanceOK && result.Balance.Currency != "" {
		balanceCurrency = result.Balance.Currency
	}
	if costsOK && result.Costs.Currency != "" {
		costCurrency = result.Costs.Currency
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
			nullableDecimal(&bal), balanceCurrency, generation); err != nil {
			return err
		}
	}

	var todayCost, totalCost *decimal.Decimal
	dailySource := upmonRefreshSource
	dailyUnverified := false
	if costsOK {
		todayCost = upmonRefreshCostAmount(result.Costs.TodayCost, result.Costs.TodayCostDecimal)
		totalCost = upmonRefreshCostAmount(result.Costs.TotalCost, result.Costs.TotalCostDecimal)
		dailySource = upmonRefreshCostSource(result.ChannelType, result.Costs.Unverified)
		dailyUnverified = result.Costs.Unverified
		todayRaw, totalRaw := result.Costs.TodayRaw, result.Costs.TotalRaw
		todayNormalized, totalNormalized := todayCost, totalCost
		normalizedCurrency, rawUnit := costCurrency, "wallet"
		if result.ChannelType == string(service.UpMonTypeNewAPI) {
			rawUnit = "quota"
		}
		conversion := result.Costs.Conversion
		var multiplier *decimal.Decimal
		mode := "divide"
		if conversion != nil {
			multiplier, mode = &conversion.Multiplier, conversion.Mode
		}
		if dailyUnverified {
			todayRaw, totalRaw = todayCost, totalCost
			todayNormalized, totalNormalized = nil, nil
			normalizedCurrency, rawUnit = "", "quota"
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO upmon_samples
			(channel_id, sample_key, kind, sampled_at, today_cost_raw, total_cost_raw, today_cost_raw_unit,
			 today_cost_normalized, total_cost_normalized, normalized_currency, refresh_generation, source_table,
			recharge_multiplier, recharge_multiplier_mode)
			VALUES ($1,$2,'cost',$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
			ON CONFLICT (sample_key) DO NOTHING`,
			channelID, fmt.Sprintf("upstream_refresh:cost:%d:%d", channelID, generation), attempted,
			nullableDecimal(todayRaw), nullableDecimal(totalRaw), rawUnit,
			nullableDecimal(todayNormalized), nullableDecimal(totalNormalized), normalizedCurrency, generation, dailySource, nullableDecimal(multiplier), mode); err != nil {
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
		nullReason = service.UpMonMoneyNoData
	}
	if dailyUnverified {
		nullReason = upmonUnverifiedCostReason
	}
	// This row's currency belongs to daily spending. A balance-only refresh
	// or a lifetime total cannot relabel a retained daily amount.
	dailyCurrency := costCurrency
	if todayCost == nil && totalCost == nil {
		dailyCurrency = ""
	}
	var basis *string
	if todayCost != nil && dailyCurrency == "USD" && !dailyUnverified {
		var err error
		basis, err = marshalUpmonDebitBasis(result.ChannelDebitBasis())
		if err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO upmon_daily
		(channel_id, scope, remote_key_id, business_day, timezone, currency, latest_value, final_value,
		 cumulative_value, closing_balance, completeness, null_reason, observed_through, source, debit_basis)
		VALUES ($1,'channel',NULL,$2::date,$3,$4,$5,$6,$7,$8,'partial',$9,$10,$11,$14)
		ON CONFLICT (channel_id, business_day, timezone) WHERE scope = 'channel' DO UPDATE SET
			(currency, latest_value, final_value, cumulative_value, closing_balance, null_reason, observed_through, source, debit_basis) = (
				SELECT
					CASE WHEN keep_daily THEN upmon_daily.currency
						WHEN EXCLUDED.latest_value IS NOT NULL OR (missing_day AND EXCLUDED.cumulative_value IS NOT NULL)
						THEN EXCLUDED.currency ELSE upmon_daily.currency END,
					CASE WHEN keep_daily THEN upmon_daily.latest_value ELSE COALESCE(EXCLUDED.latest_value, upmon_daily.latest_value) END,
					CASE WHEN keep_daily THEN upmon_daily.final_value ELSE COALESCE(EXCLUDED.final_value, upmon_daily.final_value) END,
					CASE WHEN keep_daily THEN upmon_daily.cumulative_value
						WHEN EXCLUDED.latest_value IS NOT NULL AND (EXCLUDED.currency IS DISTINCT FROM upmon_daily.currency OR
							(EXCLUDED.source = $12) <> (upmon_daily.source = $12)) THEN EXCLUDED.cumulative_value
						WHEN missing_day OR EXCLUDED.currency = upmon_daily.currency
						THEN COALESCE(EXCLUDED.cumulative_value, upmon_daily.cumulative_value) ELSE upmon_daily.cumulative_value END,
					COALESCE(EXCLUDED.closing_balance, upmon_daily.closing_balance),
					CASE WHEN keep_daily THEN upmon_daily.null_reason
						WHEN EXCLUDED.latest_value IS NOT NULL OR missing_day OR EXCLUDED.source = $12 THEN EXCLUDED.null_reason
						ELSE upmon_daily.null_reason END,
					CASE WHEN keep_daily THEN upmon_daily.observed_through ELSE GREATEST(upmon_daily.observed_through, EXCLUDED.observed_through) END,
					CASE WHEN keep_daily THEN upmon_daily.source
						WHEN EXCLUDED.latest_value IS NOT NULL OR EXCLUDED.source = $12 OR (missing_day AND EXCLUDED.cumulative_value IS NOT NULL)
						THEN EXCLUDED.source ELSE upmon_daily.source END,
					CASE WHEN keep_daily OR EXCLUDED.latest_value IS NULL THEN upmon_daily.debit_basis ELSE EXCLUDED.debit_basis END
				FROM (VALUES (upmon_daily.latest_value IS NULL AND upmon_daily.final_value IS NULL)) AS current_amount(missing_day)
				CROSS JOIN LATERAL (VALUES (EXCLUDED.source = $12 AND upmon_daily.source NOT IN ($12,$13) AND NOT missing_day)) AS decision(keep_daily)
			), revision = upmon_daily.revision + 1, updated_at = NOW()
		WHERE upmon_daily.observed_through IS NULL OR EXCLUDED.observed_through >= upmon_daily.observed_through`,
		channelID, businessDay, bizTZ, dailyCurrency,
		nullableDecimal(todayCost), nullableDecimal(todayCost), nullableDecimal(totalCost),
		nullableDecimal(closing), nullReason, observedThrough, dailySource, UpmonDailySourceRefreshUnverified, upmonRefreshSource, basis); err != nil {
		return err
	}
	return nil
}
