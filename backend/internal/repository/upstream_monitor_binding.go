package repository

// Upstream binding persistence (GloryCode 0.3.20, lane up-bind).
//
// Everything here runs inside the account-edit transaction opened by
// updateAccount, through the ent client that is already bound to that
// transaction, so the binding, its base rate and the account row commit or roll
// back together. Reads outside a transaction go through the caller's client.
//
// The binding row is the durable record of "which remote group priced this
// account, and from when": upmon_bindings keeps one open interval per account,
// the previous manual rate (prior_rate_multiplier) for an explicit unbind, and
// the group/rate source that produced the interval.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
	"github.com/shopspring/decimal"
)

// upmonBindingTarget is the locked group row a binding resolves against.
type upmonBindingTarget struct {
	GroupID            int64
	ChannelID          int64
	Name               string
	StableKey          string
	ChannelRevision    int64
	Status             string
	Revision           int64
	BaseRatio          sql.NullString
	RateSource         string
	RawRateMatchesBase bool
	RechargeMultiplier sql.NullString
	RechargeMode       string
}

type upmonBindingKey struct {
	ID        int64
	MaskedRef string
	Source    string
	GroupKey  string
}

// Empty group metadata from older or limited upstreams and a dynamic NewAPI
// group require an explicit choice. A known static group must match the key.
func upmonKeyMatchesGroup(keyGroup, stableKey string) bool {
	return keyGroup == "" || keyGroup == "name:auto" || keyGroup == stableKey
}

var errUpmonProbeBindingInvalid = infraerrors.BadRequest(
	"UPSTREAM_MONITOR_PROBE_BINDING_INVALID",
	"upstream billing probe binding requires a verified key and group for this account on the same Sub2API site",
)

var errUpmonBindingBusy = infraerrors.Conflict(
	"UPSTREAM_MONITOR_BINDING_BUSY",
	"upstream monitor binding or group is changing; retry the account edit",
)

func upmonBindingLockError(err error) error {
	var pgErr interface{ SQLState() string }
	if errors.As(err, &pgErr) && pgErr.SQLState() == "55P03" {
		return errUpmonBindingBusy
	}
	return err
}

type upmonActiveBinding struct {
	ID              int64
	GroupID         int64
	RemoteKeyID     sql.NullInt64
	PriorRate       sql.NullString
	PriorRateSource string
	BaseRateSource  string
}

// upmonSingleRow reads at most one row through the ent client, which routes to
// the transaction bound to ctx (the account edit inside updateAccount) or to the
// caller's connection otherwise. ent exposes ExecContext/QueryContext only, so a
// single row is read through QueryContext and the cursor closed on Scan.
type upmonSingleRow struct {
	rows *sql.Rows
	err  error
}

func upmonQuerySingleRow(ctx context.Context, client *dbent.Client, query string, args ...any) *upmonSingleRow {
	rows, err := client.QueryContext(ctx, query, args...)
	if err != nil {
		return &upmonSingleRow{err: err}
	}
	return &upmonSingleRow{rows: rows}
}

func (r *upmonSingleRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	defer func() { _ = r.rows.Close() }()
	if !r.rows.Next() {
		if err := r.rows.Err(); err != nil {
			return err
		}
		return sql.ErrNoRows
	}
	if err := r.rows.Scan(dest...); err != nil {
		return err
	}
	return r.rows.Err()
}

func lockUpmonBindingGroup(ctx context.Context, client *dbent.Client, groupID int64) (*upmonBindingTarget, error) {
	var out upmonBindingTarget
	// Account edits already hold the account row. A refresh holds the channel
	// and group first, so waiting on either here can deadlock with that refresh.
	err := upmonQuerySingleRow(ctx, client, `
		SELECT g.id, g.channel_id, g.name, g.stable_key, c.revision, g.status, g.revision, g.effective_base_ratio::text, g.rate_source,
		       COALESCE(g.raw_ratio = g.effective_base_ratio, false), c.recharge_multiplier::text, c.recharge_multiplier_mode
		FROM upmon_groups g JOIN upmon_channels c ON c.id = g.channel_id WHERE g.id = $1
		FOR UPDATE OF g NOWAIT FOR SHARE OF c NOWAIT
	`, groupID).Scan(&out.GroupID, &out.ChannelID, &out.Name, &out.StableKey, &out.ChannelRevision, &out.Status,
		&out.Revision, &out.BaseRatio, &out.RateSource, &out.RawRateMatchesBase, &out.RechargeMultiplier, &out.RechargeMode)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: group %d does not exist", service.ErrUpstreamMonitorGroupNotBindable, groupID)
	}
	if err != nil {
		return nil, upmonBindingLockError(err)
	}
	return &out, nil
}

const upmonBindingRestoreRateMax = 999999.9999

func upmonBindingRestoreRate(prior sql.NullString) *float64 {
	if !prior.Valid {
		return nil
	}
	// The saved manual value comes from accounts.rate_multiplier (DECIMAL(10,4)).
	// Manual rates can be zero or exceed the automatic write-back limit of 100.
	rate, err := strconv.ParseFloat(prior.String, 64)
	if err != nil || !(rate >= 0 && rate <= upmonBindingRestoreRateMax) {
		return nil
	}
	return &rate
}

func resolveUpmonBindingRemoteKey(ctx context.Context, client *dbent.Client, channelID int64, ref string) (*upmonBindingKey, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, nil
	}
	var key upmonBindingKey
	// A reference may be the local id, the remote key id or its masked display
	// value; all three are resolved inside the group's channel only.
	err := upmonQuerySingleRow(ctx, client, `
		SELECT MIN(id), MIN(masked_ref), MIN(source_key), MIN(group_stable_key)
        FROM upmon_remote_keys
        WHERE channel_id = $1 AND status='active'
          AND CASE WHEN $2 LIKE 'local:%' THEN 'local:' || id::text = $2
              ELSE id::text = $2 OR remote_key_id = $2 OR (masked_ref <> '' AND masked_ref = $2) END
        HAVING COUNT(*)=1
	`, channelID, ref).Scan(&key.ID, &key.MaskedRef, &key.Source, &key.GroupKey)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: remote key %q", service.ErrUpstreamMonitorRemoteKeyForeign, ref)
	}
	if err != nil {
		return nil, err
	}
	return &key, nil
}

func validateUpmonProbeBinding(ctx context.Context, client *dbent.Client, account *service.Account, group *upmonBindingTarget, key *upmonBindingKey, rateAnomaly string) error {
	probeGroup := group.RateSource == service.UpMonProbeSource
	probeKey := key != nil && strings.HasPrefix(key.Source, service.UpMonProbeSource+":")
	if !probeGroup && !probeKey {
		return nil
	}
	if !probeGroup || !probeKey || group.StableKey != "name:"+group.Name ||
		strings.TrimSpace(group.Name) == "" || !group.RawRateMatchesBase || rateAnomaly != "" {
		return errUpmonProbeBindingInvalid
	}

	var site string
	var current service.Account
	var credentials []byte
	var enabled bool
	// The caller already holds the account and group locks. Acquire the other
	// locks without waiting because channel refresh takes the channel lock first.
	err := upmonQuerySingleRow(ctx, client, `
		SELECT c.site_url, a.platform, a.type, a.status, a.credentials,
		       COALESCE(a.extra -> 'upstream_billing_probe_enabled' = 'true'::jsonb, false)
		FROM accounts a
		JOIN upmon_channels c ON c.id = $2
		JOIN upmon_remote_keys k ON k.channel_id = c.id AND k.id = $3
		WHERE a.id = $1 AND a.deleted_at IS NULL AND c.type = 'sub2api' AND c.monitor_enabled
		  AND k.status = 'active' AND k.source_key = $4 AND k.name = $5 AND k.remote_key_id = ''
		FOR SHARE OF c, k NOWAIT
	`, account.ID, group.ChannelID, key.ID, key.Source, group.Name).Scan(
		&site, &current.Platform, &current.Type, &current.Status, &credentials, &enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return errUpmonProbeBindingInvalid
	}
	var pgErr *pq.Error
	if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
		return infraerrors.Conflict("UPSTREAM_MONITOR_PROBE_BINDING_BUSY", "upstream monitor channel or key is changing; retry the binding")
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(credentials, &current.Credentials); err != nil {
		return err
	}
	current.Extra = map[string]any{service.UpstreamBillingProbeEnabledExtraKey: enabled}
	if !service.UpMonProbeAccountMatches(&current, site, key.Source) ||
		!service.UpMonProbeAccountMatches(account, site, key.Source) {
		return errUpmonProbeBindingInvalid
	}
	return nil
}

func hasActiveUpmonBinding(ctx context.Context, q sqlQueryer, accountIDs []int64) (bool, error) {
	var bound bool
	err := scanSingleRow(ctx, q, `
		SELECT EXISTS (SELECT 1 FROM upmon_bindings WHERE account_id = ANY($1) AND ended_at IS NULL)
	`, []any{pq.Array(accountIDs)}, &bound)
	return bound, err
}

const upmonBindingDeclarationSourceSQL = `extra #>> '{upstream_billing_probe,source}'`
const upmonBindingDeclarationSourceValueSQL = `'` + service.UpMonBindingRateSourceBinding + `'`

// Read the declaration's source from the account row being updated. After a
// row-lock wait, PostgreSQL can see a new declaration on that row before a
// subquery can see the new binding in the UPDATE's statement snapshot.
func preserveUpmonBindingDeclarationSQL(nextExtra string) string {
	return `CASE WHEN ` + upmonBindingDeclarationSourceSQL + ` = ` + upmonBindingDeclarationSourceValueSQL + `
		THEN jsonb_set(` + nextExtra + `, '{upstream_billing_probe}', extra -> 'upstream_billing_probe')
		ELSE ` + nextExtra + ` END`
}

const upmonProbeBindingJoin = `
	JOIN upmon_bindings b ON b.account_id = a.id AND b.ended_at IS NULL
	LEFT JOIN upmon_remote_keys k ON k.id = b.remote_key_id AND k.channel_id = b.channel_id
`

const upmonProbeBindingCondition = `(b.base_rate_source = $2 OR starts_with(k.source_key, $2 || ':'))`

var errUpmonProbeBindingIdentityChanged = infraerrors.Conflict(
	"UPSTREAM_MONITOR_PROBE_BINDING_IDENTITY_CHANGED",
	"unbind or replace the upstream billing probe binding before changing the account key or base URL",
)

// checkUpmonProbeBindingIdentity runs under the account lock, before the edit
// can change either the account or its binding. Probe settings and unrelated
// credentials are independent of the Key and site that the binding verified.
func checkUpmonProbeBindingIdentity(ctx context.Context, client *dbent.Client, account *service.Account) error {
	var current service.Account
	var credentials []byte
	err := upmonQuerySingleRow(ctx, client, `
		SELECT a.platform, a.type, a.credentials
		FROM accounts a`+upmonProbeBindingJoin+`
		WHERE a.id = $1 AND `+upmonProbeBindingCondition+`
	`, account.ID, service.UpMonProbeSource).Scan(&current.Platform, &current.Type, &credentials)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(credentials, &current.Credentials); err != nil {
		return err
	}
	if !service.UpMonProbeBindingIdentityMatches(&current, account) {
		return errUpmonProbeBindingIdentityChanged
	}
	return nil
}

func upmonProbeCredentialsMayChange(credentials map[string]any) bool {
	for _, field := range []string{"api_key", "base_url", "api_base_urls", "api_protocol", "account_mode"} {
		if _, present := credentials[field]; present {
			return true
		}
	}
	return false
}

func lockBulkUpmonAccounts(ctx context.Context, exec sqlExecutor, ids []int64) error {
	// Lock every target before reading bindings in a separate statement. An
	// initially unbound target may have gained a binding before we locked it.
	// A refresh can lock accounts across groups in a different order.
	rows, err := exec.QueryContext(ctx, `
		SELECT id FROM accounts WHERE id = ANY($1) AND deleted_at IS NULL ORDER BY id FOR NO KEY UPDATE NOWAIT
	`, pq.Array(ids))
	if err != nil {
		return upmonBindingLockError(err)
	}
	for rows.Next() {
		// Drain the result to acquire each row lock.
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return upmonBindingLockError(err)
	}
	return rows.Close()
}

func checkBulkUpmonProbeBindingIdentity(ctx context.Context, exec sqlExecutor, ids []int64, credentials map[string]any, payload []byte) error {
	rows, err := exec.QueryContext(ctx, `
		SELECT a.id, a.platform, a.type, a.credentials, `+bulkAccountCredentialsSQL(credentials, "$3")+`
		FROM accounts a`+upmonProbeBindingJoin+`
		WHERE a.id = ANY($1) AND a.deleted_at IS NULL AND `+upmonProbeBindingCondition+`
		ORDER BY a.id
	`, pq.Array(ids), service.UpMonProbeSource, payload)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var current service.Account
		var previous, next []byte
		if err := rows.Scan(&current.ID, &current.Platform, &current.Type, &previous, &next); err != nil {
			return err
		}
		edited := current
		if err := json.Unmarshal(previous, &current.Credentials); err != nil {
			return err
		}
		if err := json.Unmarshal(next, &edited.Credentials); err != nil {
			return err
		}
		if !service.UpMonProbeBindingIdentityMatches(&current, &edited) {
			return errUpmonProbeBindingIdentityChanged.WithMetadata(map[string]string{"account_id": strconv.FormatInt(current.ID, 10)})
		}
	}
	return rows.Err()
}

func lockUpmonActiveBindingDetail(ctx context.Context, client *dbent.Client, accountID int64) (*upmonActiveBinding, error) {
	// A concurrent binding writer may already hold the interval.
	var active upmonActiveBinding
	err := upmonQuerySingleRow(ctx, client, `
		SELECT id, group_id, remote_key_id, prior_rate_multiplier::text, prior_rate_source, base_rate_source
		FROM upmon_bindings
		WHERE account_id = $1 AND ended_at IS NULL
		FOR UPDATE NOWAIT
	`, accountID).Scan(&active.ID, &active.GroupID, &active.RemoteKeyID, &active.PriorRate, &active.PriorRateSource, &active.BaseRateSource)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, upmonBindingLockError(err)
	}
	return &active, nil
}

// An active binding owns the account's rate and declaration. A probe that
// started before an unbind is also stale, even when no binding remains active.
func upmonBindingSupersedesProbe(ctx context.Context, client *dbent.Client, accountID int64, attemptAt time.Time) (bool, error) {
	var cutoff *time.Time
	if !attemptAt.IsZero() {
		cutoff = &attemptAt
	}
	var superseded bool
	err := upmonQuerySingleRow(ctx, client, `
		SELECT EXISTS (
			SELECT 1 FROM upmon_bindings
			WHERE account_id = $1 AND (ended_at IS NULL OR ended_at >= $2)
		)
	`, accountID, cutoff).Scan(&superseded)
	return superseded, err
}

func lockUpmonAccountRate(ctx context.Context, client *dbent.Client, accountID int64) (float64, error) {
	var rate float64
	err := upmonQuerySingleRow(ctx, client, `
		SELECT rate_multiplier::float8 FROM accounts WHERE id = $1 AND deleted_at IS NULL
		FOR NO KEY UPDATE
	`, accountID).Scan(&rate)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, service.ErrAccountNotFound
	}
	return rate, err
}

// applyUpstreamMonitorBinding resolves the tri-state binding intent of an
// account edit inside the caller's transaction. It returns the rate the account
// row must carry afterwards (nil = leave the column alone) together with the
// relation in force.
//
// Unbind and rebind are separate operations: an unbind restores the value the
// account had before the binding, a rebind carries the original pre-binding
// value forward so repeated rebinds never adopt the bound rate as "manual".
func (r *accountRepository) applyUpstreamMonitorBinding(
	ctx context.Context,
	client *dbent.Client,
	account *service.Account,
	settings service.AccountBillingSettingsUpdate,
) (*float64, *service.UpstreamMonitorBindingState, error) {
	if settings.Binding == nil {
		return nil, nil, nil
	}
	if settings.Binding.Target != nil && settings.RateMultiplier != nil {
		// The binding is the single writer of the rate: a request that both
		// binds and sets a manual rate is ambiguous and must be refused rather
		// than silently dropping one of the two values.
		return nil, nil, service.ErrUpstreamMonitorBindingRateConflict
	}
	if settings.Binding.Unbind {
		return r.unbindUpstreamMonitorBinding(ctx, client, account)
	}
	target := settings.Binding.Target
	if target == nil || target.GroupID <= 0 {
		return nil, nil, service.ErrUpstreamMonitorBindingInvalid
	}
	return r.bindUpstreamMonitorGroup(ctx, client, account, target)
}

func (r *accountRepository) bindUpstreamMonitorGroup(
	ctx context.Context,
	client *dbent.Client,
	account *service.Account,
	target *service.UpstreamMonitorBindingTarget,
) (*float64, *service.UpstreamMonitorBindingState, error) {
	if target.OnlyIfUnbound {
		// updateLockedAccount already holds the account row lock. A read is
		// enough here because this path never updates an existing binding.
		bound, err := hasActiveUpmonBinding(ctx, client, []int64{account.ID})
		if err != nil {
			return nil, nil, err
		}
		if bound {
			return nil, nil, service.ErrUpstreamMonitorAccountAlreadyBound
		}
	}

	group, err := lockUpmonBindingGroup(ctx, client, target.GroupID)
	if err != nil {
		return nil, nil, err
	}
	if target.ChannelRevision > 0 && group.ChannelRevision != target.ChannelRevision {
		return nil, nil, service.ErrUpstreamMonitorRevisionConflict
	}
	if group.Status != UpmonGroupStatusActive {
		return nil, nil, fmt.Errorf("%w: group %q status is %s", service.ErrUpstreamMonitorGroupNotBindable, group.Name, group.Status)
	}
	if target.Revision > 0 && target.Revision != group.Revision {
		return nil, nil, fmt.Errorf("%w: group %q revision %d, submitted %d",
			service.ErrUpstreamMonitorRevisionConflict, group.Name, group.Revision, target.Revision)
	}

	remoteKey, err := resolveUpmonBindingRemoteKey(ctx, client, group.ChannelID, target.RemoteKeyRef)
	if err != nil {
		return nil, nil, err
	}
	if remoteKey != nil && !upmonKeyMatchesGroup(remoteKey.GroupKey, group.StableKey) {
		return nil, nil, service.ErrUpstreamMonitorRevisionConflict
	}
	groupRate := upmonBindingGroupRate(group.BaseRatio, group.RateSource, group.RechargeMultiplier, group.RechargeMode)
	rate, anomaly := groupRate.applied, groupRate.anomaly
	if err := validateUpmonProbeBinding(ctx, client, account, group, remoteKey, anomaly); err != nil {
		return nil, nil, err
	}
	var remoteKeyID *int64
	var masked string
	if remoteKey != nil {
		remoteKeyID = &remoteKey.ID
		masked = remoteKey.MaskedRef
	}

	currentRate, err := lockUpmonAccountRate(ctx, client, account.ID)
	if err != nil {
		return nil, nil, err
	}

	var active *upmonActiveBinding
	if !target.OnlyIfUnbound {
		active, err = lockUpmonActiveBindingDetail(ctx, client, account.ID)
		if err != nil {
			return nil, nil, err
		}
	}

	baseSource := group.RateSource
	if baseSource == "" {
		baseSource = service.UpMonBindingRateSourceBinding
	}
	state := &service.UpstreamMonitorBindingState{
		GroupID:         group.GroupID,
		ChannelID:       group.ChannelID,
		RemoteKeyID:     remoteKeyID,
		RemoteKeyMasked: masked,
		GroupName:       group.Name,
		GroupStatus:     group.Status,
		RateApplied:     &currentRate,
		Anomaly:         anomaly,
		BaseRateSource:  baseSource,
	}
	previous, _ := account.Extra[service.UpstreamBillingProbeExtraKey].(map[string]any)
	price := groupRate.batchPrice()
	canUpdate := anomaly == "" || price != nil
	if canUpdate {
		if anomaly != "" {
			rate = currentRate
		}
		if price == nil {
			price = new(previousUpmonBatchPrice(previous, currentRate))
		}
		state.RateDeclared = &groupRate.declared
	}

	key := sql.NullInt64{}
	if remoteKeyID != nil {
		key = sql.NullInt64{Int64: *remoteKeyID, Valid: true}
	}
	if active != nil && active.GroupID == group.GroupID && active.RemoteKeyID == key {
		state.BindingID = active.ID
		state.PriorRate = upmonBindingRestoreRate(active.PriorRate)
		data, _ := previous["data"].(map[string]any)
		if !canUpdate || (rate == currentRate && baseSource == active.BaseRateSource &&
			data["resolved_rate_multiplier"] == groupRate.declared && data["batch_image_price_multiplier"] == *price) {
			state.BaseRateSource = active.BaseRateSource
			return nil, state, nil
		}
		// A newly observed rate can be applied to the existing interval.
		if _, err := client.ExecContext(ctx, `
			UPDATE upmon_bindings SET base_rate_source = $2, revision = revision + 1, updated_at = NOW()
			WHERE id = $1
		`, active.ID, baseSource); err != nil {
			return nil, nil, err
		}
		state.RateApplied = &rate
		account.Extra[service.UpstreamBillingProbeExtraKey] = bindingDeclarationSnapshot(groupRate.declared, rate, *price, group.Name, time.Now().UTC())
		return &rate, state, nil
	}

	priorRate := sql.NullString{String: strconv.FormatFloat(currentRate, 'f', -1, 64), Valid: true}
	priorSource := service.UpMonBindingRateSourceManual
	if active != nil {
		// Carry the original manual value forward when changing targets, and close
		// the outgoing interval at the same instant the new one opens.
		priorRate = active.PriorRate
		if active.PriorRateSource != "" {
			priorSource = active.PriorRateSource
		}
		if _, err := client.ExecContext(ctx, `
			UPDATE upmon_bindings SET ended_at = NOW(), revision = revision + 1, updated_at = NOW()
			WHERE id = $1 AND ended_at IS NULL
		`, active.ID); err != nil {
			return nil, nil, err
		}
	}

	insert := `
		INSERT INTO upmon_bindings
			(account_id, channel_id, group_id, remote_key_id, started_at, prior_rate_multiplier, prior_rate_source, base_rate_source, bound_by)
		VALUES ($1,$2,$3,$4,NOW(),$5::numeric,$6,$7,'admin_account_edit')
	`
	if target.OnlyIfUnbound {
		// The partial unique index also protects against writers that use a
		// different lock, including UpstreamMonitorRepository.BindAccount.
		insert += `ON CONFLICT (account_id) WHERE ended_at IS NULL DO NOTHING`
	}
	err = upmonQuerySingleRow(ctx, client, insert+` RETURNING id`,
		account.ID, group.ChannelID, group.GroupID, remoteKeyID, priorRate, priorSource, baseSource).Scan(&state.BindingID)
	if target.OnlyIfUnbound && errors.Is(err, sql.ErrNoRows) {
		return nil, nil, service.ErrUpstreamMonitorAccountAlreadyBound
	}
	if err != nil {
		return nil, nil, err
	}
	state.PriorRate = upmonBindingRestoreRate(priorRate)
	if !canUpdate {
		return nil, state, nil
	}
	state.RateApplied = &rate
	account.Extra[service.UpstreamBillingProbeExtraKey] = bindingDeclarationSnapshot(groupRate.declared, rate, *price, group.Name, time.Now().UTC())
	return &rate, state, nil
}

func (r *accountRepository) unbindUpstreamMonitorBinding(
	ctx context.Context,
	client *dbent.Client,
	account *service.Account,
) (*float64, *service.UpstreamMonitorBindingState, error) {
	active, err := lockUpmonActiveBindingDetail(ctx, client, account.ID)
	if err != nil {
		return nil, nil, err
	}
	if active == nil {
		// Unbinding an account that is not bound is a no-op, not an error: the
		// end state the caller asked for is already true.
		return nil, nil, nil
	}
	if _, err := client.ExecContext(ctx, `
		UPDATE upmon_bindings SET ended_at = NOW(), revision = revision + 1, updated_at = NOW()
		WHERE id = $1 AND ended_at IS NULL
	`, active.ID); err != nil {
		return nil, nil, err
	}
	// An unknown or invalid legacy rate leaves the account's current value in place.
	restored := upmonBindingRestoreRate(active.PriorRate)
	return restored, &service.UpstreamMonitorBindingState{BindingID: active.ID, RateApplied: restored}, nil
}

// Channel deletion cascades its intervals. Restore the account half of an
// explicit unbind before deleting them. Lock accounts first and recheck their
// active channel after acquiring the locks, as an account may have moved.
func (r *UpstreamMonitorRepository) restoreDeletedChannelBindingRates(ctx context.Context, channelID int64) error {
	rows, err := r.db.QueryContext(ctx, `
		SELECT a.id FROM upmon_bindings b JOIN accounts a ON a.id = b.account_id
		WHERE b.channel_id = $1 AND b.ended_at IS NULL AND a.deleted_at IS NULL
		ORDER BY a.id FOR NO KEY UPDATE OF a NOWAIT`, channelID)
	if err != nil {
		return upmonBindingLockError(err)
	}
	ids, err := scanIDs(rows)
	if err != nil {
		return upmonBindingLockError(err)
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err = r.db.QueryContext(ctx, `
		UPDATE accounts a
		SET rate_multiplier = CASE WHEN b.prior_rate_multiplier BETWEEN 0 AND $3
			THEN b.prior_rate_multiplier ELSE a.rate_multiplier END,
			extra = a.extra - 'upstream_billing_probe', updated_at = NOW()
		FROM upmon_bindings b
		WHERE a.id = ANY($2::bigint[]) AND b.account_id = a.id AND b.channel_id = $1 AND b.ended_at IS NULL
		RETURNING a.id`, channelID, pq.Array(ids), upmonBindingRestoreRateMax)
	if err != nil {
		return err
	}
	idUpdates, err := scanIDs(rows)
	if err != nil {
		return err
	}
	r.changedAccountIDs = append(r.changedAccountIDs, idUpdates...)
	for _, id := range idUpdates {
		if err := enqueueSchedulerOutbox(ctx, r.db, service.SchedulerOutboxEventAccountChanged, &id, nil, nil); err != nil {
			return err
		}
	}
	return nil
}

// ListActiveBindingStates projects the relation in force for the given
// accounts. The account list and the rate quick-refresh share this single
// source, so both report the same effective origin.
func (r *UpstreamMonitorRepository) ListActiveBindingStates(ctx context.Context, accountIDs []int64) (map[int64]service.UpstreamMonitorBindingState, error) {
	return listActiveUpmonBindingStates(ctx, r.db, accountIDs)
}

func listActiveUpmonBindingStates(ctx context.Context, queryer sqlQueryer, accountIDs []int64) (map[int64]service.UpstreamMonitorBindingState, error) {
	out := make(map[int64]service.UpstreamMonitorBindingState, len(accountIDs))
	if len(accountIDs) == 0 {
		return out, nil
	}
	rows, err := queryer.QueryContext(ctx, `
		SELECT b.account_id, b.id, b.group_id, b.channel_id, b.remote_key_id, COALESCE(k.masked_ref, ''),
		       c.display_name, c.name,
		       g.name, g.status, COALESCE(k.group_stable_key NOT IN ('', 'name:auto', g.stable_key), false), b.base_rate_source, b.prior_rate_multiplier::text,
		       COALESCE(g.rate_observed_at, b.started_at), COALESCE(a.rate_multiplier::text, ''),
		       g.effective_base_ratio::text, g.rate_source, COALESCE(k.status = 'active', false),
		       c.recharge_multiplier::text, c.recharge_multiplier_mode
		FROM upmon_bindings b
		JOIN upmon_channels c ON c.id = b.channel_id
		JOIN upmon_groups g ON g.id = b.group_id AND g.channel_id = b.channel_id
		LEFT JOIN upmon_remote_keys k ON k.id = b.remote_key_id AND k.channel_id = b.channel_id
		LEFT JOIN accounts a ON a.id = b.account_id AND a.deleted_at IS NULL
		WHERE b.ended_at IS NULL AND b.account_id = ANY($1)
	`, pq.Array(accountIDs))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		accountID, state, err := scanActiveBindingState(rows)
		if err != nil {
			return nil, err
		}
		out[accountID] = state
	}
	return out, rows.Err()
}

// scanActiveBindingState turns one joined upmon_bindings row into the read
// projection. RateApplied is the multiplier the account actually carries while
// the binding is in force: the binding is the single writer of
// accounts.rate_multiplier, so this is the effective value a caller (account
// list, account detail, rate quick-refresh) must show (P01/P03). A flagged
// relation keeps the last trusted value on the account and is never zeroed, so
// rate_applied stays readable while Anomaly explains why it was not refreshed.
func scanActiveBindingState(sc interface{ Scan(dest ...any) error }) (int64, service.UpstreamMonitorBindingState, error) {
	var (
		accountID   int64
		state       service.UpstreamMonitorBindingState
		displayName string
		channelName string
		keyMoved    bool
		baseSource  string
		priorText   sql.NullString
		observedAt  sql.NullTime
		appliedTxt  string
		baseRatio   sql.NullString
		rateSource  string
		keyActive   bool
		multiplier  sql.NullString
		mode        string
	)
	if err := sc.Scan(&accountID, &state.BindingID, &state.GroupID, &state.ChannelID, &state.RemoteKeyID,
		&state.RemoteKeyMasked, &displayName, &channelName, &state.GroupName, &state.GroupStatus, &keyMoved, &baseSource, &priorText,
		&observedAt, &appliedTxt, &baseRatio, &rateSource, &keyActive, &multiplier, &mode); err != nil {
		return 0, state, err
	}
	state.ChannelName = strings.TrimSpace(displayName)
	if state.ChannelName == "" {
		state.ChannelName = strings.TrimSpace(channelName)
	}
	state.BaseRateSource = baseSource
	state.PriorRate = upmonBindingRestoreRate(priorText)
	if observedAt.Valid {
		t := observedAt.Time
		state.LastSuccessAt = &t
	}
	if strings.TrimSpace(appliedTxt) != "" {
		if parsed, parseErr := decimal.NewFromString(strings.TrimSpace(appliedTxt)); parseErr == nil {
			value := parsed.InexactFloat64()
			state.RateApplied = &value
		}
	}
	switch {
	case state.GroupStatus == UpmonGroupStatusNeedsReview:
		state.Anomaly = service.UpMonBindingAnomalyGroupNeedsReview
	case state.GroupStatus != UpmonGroupStatusActive:
		state.Anomaly = service.UpMonBindingAnomalyGroupMissing
	case keyMoved:
		state.Anomaly = service.UpMonBindingAnomalyKeyGroupMismatch
	default:
		groupRate := upmonBindingGroupRate(baseRatio, rateSource, multiplier, mode)
		state.Anomaly = groupRate.anomaly
		if state.Anomaly == "" && state.RemoteKeyID != nil && !keyActive {
			state.Anomaly = service.UpMonBindingAnomalyRemoteKeyMissing
		}
		if state.Anomaly == "" {
			state.RateDeclared = &groupRate.declared
		}
	}
	return accountID, state, nil
}

// loadUpstreamMonitorBindingStates resolves the binding in force for the given
// accounts through the account repository's client, so a read inside a
// transaction sees the same relation the write in that transaction produced.
// The upmon_* tables live in the same database as accounts.
func (r *accountRepository) loadUpstreamMonitorBindingStates(ctx context.Context, accountIDs []int64) (map[int64]service.UpstreamMonitorBindingState, error) {
	return listActiveUpmonBindingStates(ctx, clientFromContext(ctx, r.client), uniquePositiveInt64s(accountIDs))
}

// Channel edits and refreshes lock the channel before the group. A share
// lock keeps the recharge settings stable through a binding write-back.
func (r *UpstreamMonitorRepository) lockGroupChannel(ctx context.Context, groupID int64) error {
	var channelID int64
	err := r.db.QueryRowContext(ctx, `
		SELECT c.id FROM upmon_channels c JOIN upmon_groups g ON g.channel_id = c.id
		WHERE g.id = $1 FOR SHARE OF c
	`, groupID).Scan(&channelID)
	return upmonErrNoRows(err)
}

// The caller holds the updated channel row in this transaction. Include
// local key-probe groups even when automatic channel refresh is paused.
func (r *UpstreamMonitorRepository) syncChannelBindingRates(ctx context.Context, channelID int64) error {
	rows, err := r.db.QueryContext(ctx, `
		SELECT g.id FROM upmon_groups g
		WHERE g.channel_id = $1 AND g.status = 'active'
		  AND EXISTS (SELECT 1 FROM upmon_bindings b WHERE b.group_id = g.id AND b.ended_at IS NULL)
		ORDER BY g.id
	`, channelID)
	if err != nil {
		return err
	}
	groups, err := scanIDs(rows)
	if err != nil {
		return err
	}
	for _, groupID := range groups {
		if _, err := r.syncBoundGroupRates(ctx, groupID, false); err != nil {
			return fmt.Errorf("upmon: sync bound group %d: %w", groupID, err)
		}
	}
	return nil
}

// Repair pre-upgrade bindings before the server loads account snapshots.
// Each group commits separately. A retry skips accounts already in sync.
func (r *UpstreamMonitorRepository) reconcileRechargeRates(ctx context.Context) error {
	rows, err := r.db.QueryContext(ctx, `
		SELECT g.id FROM upmon_groups g JOIN upmon_channels c ON c.id = g.channel_id
		WHERE c.recharge_multiplier > 0 AND g.status = 'active'
		  AND EXISTS (SELECT 1 FROM upmon_bindings b WHERE b.group_id = g.id AND b.ended_at IS NULL)
		ORDER BY g.channel_id, g.id
	`)
	if err != nil {
		return err
	}
	groups, err := scanIDs(rows)
	if err != nil {
		return err
	}
	for _, groupID := range groups {
		if _, err := r.propagateBoundGroupRates(ctx, groupID, false); err != nil && !errors.Is(err, ErrUpmonNotFound) {
			return fmt.Errorf("upmon: reconcile bound group %d: %w", groupID, err)
		}
	}
	return nil
}

// SyncBoundGroupRates pushes a verified price change of one active group to
// every account currently bound to it. Each account's rate_multiplier and the
// binding revision move in a single transaction (snapshot and multiplier share
// one revision), so a reader can never see the new rate under the old
// snapshot or vice versa. Accounts bound to other groups are never touched and
// an unchanged price writes nothing, so updated_at is not refreshed without a
// real change.
func (r *UpstreamMonitorRepository) SyncBoundGroupRates(ctx context.Context, groupID int64) ([]int64, error) {
	return r.propagateBoundGroupRates(ctx, groupID, true)
}

func (r *UpstreamMonitorRepository) propagateBoundGroupRates(ctx context.Context, groupID int64, updatePrice bool) ([]int64, error) {
	var synced []int64
	err := r.channelTransaction(ctx, func(repo *UpstreamMonitorRepository) error {
		if err := repo.lockGroupChannel(ctx, groupID); err != nil {
			return err
		}
		var err error
		synced, err = repo.syncBoundGroupRates(ctx, groupID, updatePrice)
		return err
	})
	if err != nil {
		return nil, err
	}
	return synced, nil
}

func (r *UpstreamMonitorRepository) syncBoundGroupRates(ctx context.Context, groupID int64, updatePrice bool) ([]int64, error) {
	tx := r.db
	var (
		groupChannel int64
		baseText     sql.NullString
		rateSource   string
		groupName    string
		groupState   string
		stableKey    string
		multiplier   sql.NullString
		mode         string
	)
	if err := tx.QueryRowContext(ctx, `
		SELECT g.channel_id, g.effective_base_ratio::text, g.rate_source, g.name, g.status, g.stable_key,
		       c.recharge_multiplier::text, c.recharge_multiplier_mode
		FROM upmon_groups g JOIN upmon_channels c ON c.id = g.channel_id WHERE g.id = $1
		FOR UPDATE OF g
	`, groupID).Scan(&groupChannel, &baseText, &rateSource, &groupName, &groupState, &stableKey, &multiplier, &mode); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrUpmonNotFound
		}
		return nil, err
	}
	if groupState != UpmonGroupStatusActive {
		// A missing group keeps its accounts on the
		// last trusted value; the relation is flagged by the read path.
		return []int64{}, nil
	}
	groupRate := upmonBindingGroupRate(baseText, rateSource, multiplier, mode)
	var price *float64
	if updatePrice {
		price = groupRate.batchPrice()
	}
	if groupRate.anomaly != "" && price == nil {
		return []int64{}, nil
	}
	// Only a live rate observation changes the customer quote. On a recharge
	// edit or upgrade, keep the prior quote from each locked account row.
	var applied *float64
	if groupRate.anomaly == "" {
		applied = &groupRate.applied
	}
	observedAt := time.Now().UTC()
	template := bindingDeclarationSnapshot(groupRate.declared, 0, 0, groupName, observedAt)
	delete(template, "synced_rate_multiplier")
	if data, ok := template["data"].(map[string]any); ok {
		delete(data, "batch_image_price_multiplier")
	}
	snapshot, err := json.Marshal(template)
	if err != nil {
		return nil, err
	}
	if rateSource == "" {
		rateSource = service.UpMonBindingRateSourceBinding
	}

	// Account deletion and unbind lock the account before closing its binding.
	// Lock only accounts needing a change, then recheck the binding after any
	// concurrent close completes.
	rows, err := tx.QueryContext(ctx, `
		SELECT a.id, a.rate_multiplier::float8, a.extra->$4::text
		FROM upmon_bindings b JOIN accounts a ON a.id = b.account_id
		WHERE b.group_id = $1 AND b.channel_id = $2 AND b.ended_at IS NULL
		  AND a.deleted_at IS NULL
		  AND (b.remote_key_id IS NULL OR EXISTS (
			  SELECT 1 FROM upmon_remote_keys k
			  WHERE k.id = b.remote_key_id AND k.channel_id = b.channel_id AND k.status = 'active'
			    AND k.group_stable_key IN ('', 'name:auto', $7)
		  ))
		  AND (a.rate_multiplier IS DISTINCT FROM COALESCE($3::numeric, a.rate_multiplier)
			   OR a.extra->$4::text->'synced_rate_multiplier' IS DISTINCT FROM to_jsonb(a.rate_multiplier)
			   OR jsonb_typeof(a.extra->$4::text #> '{data,batch_image_price_multiplier}') IS DISTINCT FROM 'number'
			   OR ($8::numeric IS NOT NULL AND a.extra->$4::text #> '{data,batch_image_price_multiplier}' IS DISTINCT FROM to_jsonb($8::numeric))
			   OR NOT COALESCE((a.extra->$4::text) @> ($5::jsonb - 'received_at' - 'last_attempt'), false)
			   OR b.base_rate_source IS DISTINCT FROM $6)
		ORDER BY a.id
		FOR NO KEY UPDATE OF a
	`, groupID, groupChannel, applied, service.UpstreamBillingProbeExtraKey, string(snapshot), rateSource, stableKey, price)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	type accountPricing struct {
		id          int64
		rate, price float64
	}
	var updates []accountPricing
	for rows.Next() {
		var update accountPricing
		var raw []byte
		if err := rows.Scan(&update.id, &update.rate, &raw); err != nil {
			return nil, err
		}
		if price != nil {
			update.price = *price
		} else {
			var previous map[string]any
			_ = json.Unmarshal(raw, &previous)
			update.price = previousUpmonBatchPrice(previous, update.rate)
		}
		if applied != nil {
			update.rate = *applied
		}
		updates = append(updates, update)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	synced := make([]int64, 0, len(updates))
	for _, update := range updates {
		accountID := update.id
		var bindingID int64
		err := tx.QueryRowContext(ctx, `
			SELECT b.id FROM upmon_bindings b
			WHERE b.account_id = $1 AND b.group_id = $2 AND b.channel_id = $3 AND b.ended_at IS NULL
			  AND (b.remote_key_id IS NULL OR EXISTS (
				  SELECT 1 FROM upmon_remote_keys k
				  WHERE k.id = b.remote_key_id AND k.channel_id = b.channel_id AND k.status = 'active'
				    AND k.group_stable_key IN ('', 'name:auto', $4)
			  ))
			FOR UPDATE OF b
		`, accountID, groupID, groupChannel, stableKey).Scan(&bindingID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		snapshot, err := json.Marshal(bindingDeclarationSnapshot(groupRate.declared, update.rate, update.price, groupName, observedAt))
		if err != nil {
			return nil, err
		}
		// Repair stale declarations left by an earlier sync, even if the numeric
		// multiplier has already converged. Preserve every unrelated extra key.
		if _, err := tx.ExecContext(ctx, `
			UPDATE accounts SET rate_multiplier=$2::numeric,
				extra = jsonb_set(COALESCE(extra,'{}'::jsonb),ARRAY[$3::text],$4::jsonb), updated_at=NOW()
			WHERE id=$1
		`, accountID, update.rate, service.UpstreamBillingProbeExtraKey, string(snapshot)); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE upmon_bindings SET revision = revision + 1, base_rate_source = $2, updated_at = NOW()
			WHERE id = $1
		`, bindingID, rateSource); err != nil {
			return nil, err
		}
		if err := enqueueSchedulerOutbox(ctx, tx, service.SchedulerOutboxEventAccountChanged, &accountID, nil, nil); err != nil {
			return nil, err
		}
		synced = append(synced, accountID)
	}
	r.changedAccountIDs = append(r.changedAccountIDs, synced...)
	return synced, nil
}

// bindingDeclarationSnapshot builds the sanitized declaration snapshot the
// account extra carries for a bound group, with the upstream declaration and
// the effective multiplier written to the account.
//
// The shape matches UpstreamBillingProbeSnapshot so the existing decode path
// accepts it unchanged.
func bindingDeclarationSnapshot(declared, applied, price float64, groupName string, observedAt time.Time) map[string]any {
	return map[string]any{
		"status":        service.UpstreamBillingProbeStatusOK,
		"received_at":   observedAt.UTC().Format(time.RFC3339),
		"last_attempt":  observedAt.UTC().Format(time.RFC3339),
		"source":        service.UpMonBindingRateSourceBinding,
		"group_name":    groupName,
		"billing_scope": "token",
		// synced_rate_multiplier is what this binding actually wrote into
		// accounts.rate_multiplier. The rate quick-refresh and the account
		// table read it to move the visible multiplier in step with the
		// declaration without a full reload.
		"synced_rate_multiplier": applied,
		"data": map[string]any{
			"billing_scope":                "token",
			"resolved_rate_multiplier":     declared,
			"batch_image_price_multiplier": price,
			"peak_rate_enabled":            false,
		},
	}
}
