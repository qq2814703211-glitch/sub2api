package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

type UpstreamOpsTokenRestoreOptions struct {
	SourcePath       string
	SourceBatchID    int64
	SourceChannelIDs []int64
	SourceAppSecret  string
	Encryptor        SecretCipher
	Apply            bool
}

type UpstreamOpsTokenRestoreReport struct {
	SourceBatchID int64                         `json:"source_batch_id"`
	Mode          string                        `json:"mode"`
	Channels      []UpstreamOpsTokenRestoreItem `json:"channels"`
}

type UpstreamOpsTokenRestoreItem struct {
	SourceChannelID int64  `json:"source_channel_id"`
	TargetChannelID int64  `json:"target_channel_id,omitempty"`
	Type            string `json:"type,omitempty"`
	Status          string `json:"status"`
	Reason          string `json:"reason,omitempty"`
}

type upmonTokenRestorePlan struct {
	item        *UpstreamOpsTokenRestoreItem
	input       UpmonChannelInput
	fingerprint string
	cipherHash  string
	credential  string
}

// RestoreUpstreamOpsTokens only reads user-configured credentials from channels
// in the original SQLite snapshot. The selected target rows must match their
// original import ledger entries. Apply uses one transaction for the full set.
func (r *UpstreamMonitorRepository) RestoreUpstreamOpsTokens(ctx context.Context, opts UpstreamOpsTokenRestoreOptions) (*UpstreamOpsTokenRestoreReport, error) {
	if opts.SourceBatchID <= 0 || len(opts.SourceChannelIDs) == 0 || opts.SourceAppSecret == "" {
		return nil, errors.New("upmon token restore: source batch, source channel IDs and source app secret are required")
	}
	if opts.Apply && opts.Encryptor == nil {
		return nil, errors.New("upmon token restore: apply requires the host credential encryptor")
	}
	ids := append([]int64(nil), opts.SourceChannelIDs...)
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for i, id := range ids {
		if id <= 0 || (i > 0 && id == ids[i-1]) {
			return nil, errors.New("upmon token restore: source channel IDs must be positive and unique")
		}
	}

	target, ok := r.db.(*sql.DB)
	if !ok {
		return nil, errors.New("upmon token restore: a database connection pool is required")
	}
	report := &UpstreamOpsTokenRestoreReport{SourceBatchID: opts.SourceBatchID, Mode: "dry_run"}
	txOpts := &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead}
	if opts.Apply {
		report.Mode = "apply"
		txOpts = nil
	}
	tx, err := target.BeginTx(ctx, txOpts)
	if err != nil {
		return nil, upmonTokenRestoreError("begin target transaction", err)
	}
	defer func() { _ = tx.Rollback() }()
	if opts.Apply {
		// Also serializes against a standard import on a different connection.
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, upmonImportLockName); err != nil {
			return nil, upmonTokenRestoreError("lock import", err)
		}
	}
	var sourceFingerprint string
	err = tx.QueryRowContext(ctx, `SELECT source_fingerprint FROM upmon_import_batches
		WHERE id=$1 AND mode='apply' AND status='completed'`, opts.SourceBatchID).Scan(&sourceFingerprint)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errors.New("upmon token restore: source batch is not a completed import")
	}
	if err != nil {
		return nil, upmonTokenRestoreError("read original import batch", err)
	}
	sourcePath, err := filepath.EvalSymlinks(opts.SourcePath)
	if err != nil {
		return nil, upmonTokenRestoreError("resolve SQLite snapshot path", err)
	}
	if err := verifyUpmonTokenRestoreSnapshot(sourcePath, sourceFingerprint); err != nil {
		return nil, err
	}
	source, err := openUpstreamOpsSQLite(sourcePath, true)
	if err != nil {
		return nil, upmonTokenRestoreError("open SQLite snapshot read-only", err)
	}
	defer func() { _ = source.Close() }()

	report.Channels = make([]UpstreamOpsTokenRestoreItem, len(ids))
	plans := make([]upmonTokenRestorePlan, 0, len(ids))
	for i, id := range ids {
		item := &report.Channels[i]
		item.SourceChannelID = id
		item.Status = "unverified"
		plan := upmonTokenRestorePlan{item: item}
		if err := plan.prepare(ctx, source, tx, opts, sourceFingerprint); err != nil {
			return report, err
		}
		if item.Status == "unverified" {
			plans = append(plans, plan)
		}
	}
	if err := verifyUpmonTokenRestoreSnapshot(sourcePath, sourceFingerprint); err != nil {
		return nil, err
	}

	// Match the live refresh lock order: lease, channel, credential. Acquire
	// multiple channels in target ID order. Dry-run takes no row locks.
	sort.Slice(plans, func(i, j int) bool { return plans[i].item.TargetChannelID < plans[j].item.TargetChannelID })
	for i := range plans {
		if err := plans[i].checkTarget(ctx, tx, opts.Apply); err != nil {
			return report, err
		}
	}
	for _, item := range report.Channels {
		if item.Status == "blocked" {
			return report, errors.New("upmon token restore: selection failed validation")
		}
	}

	if opts.Apply {
		repo := r.withDB(tx)
		admin := &service.UpMonAdminService{Ops: NewUpMonAdminOpsAdapter(repo, opts.Encryptor)}
		for i := range plans {
			if plans[i].item.Status == "ready" {
				if err := plans[i].restore(ctx, repo, admin); err != nil {
					return report, err
				}
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return report, upmonTokenRestoreError("commit target transaction", err)
	}
	if opts.Apply {
		for i := range report.Channels {
			if report.Channels[i].Status == "ready" {
				report.Channels[i].Status = "restored"
			}
		}
	}
	return report, nil
}

func verifyUpmonTokenRestoreSnapshot(path, expected string) error {
	info, err := os.Stat(path)
	if err != nil {
		return upmonTokenRestoreError("check SQLite snapshot file", err)
	}
	if !info.Mode().IsRegular() {
		return errors.New("upmon token restore: source must be a regular SQLite snapshot file")
	}
	// The batch fingerprints only the main database file. Uncheckpointed
	// sidecars can change SQLite's view without changing that fingerprint.
	for _, suffix := range []string{"-wal", "-journal"} {
		if info, err := os.Stat(path + suffix); err == nil {
			if info.Size() > 0 {
				return errors.New("upmon token restore: source must be a standalone SQLite snapshot")
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return upmonTokenRestoreError("check SQLite snapshot sidecars", err)
		}
	}
	actual, err := sha256File(path)
	if err != nil {
		return upmonTokenRestoreError("fingerprint SQLite snapshot", err)
	}
	if actual != expected {
		return errors.New("upmon token restore: SQLite fingerprint differs from the original import batch")
	}
	return nil
}

func (p *upmonTokenRestorePlan) prepare(ctx context.Context, source, target upmonDBTX, opts UpstreamOpsTokenRestoreOptions, sourceFingerprint string) error {
	id := p.item.SourceChannelID
	row, err := scanSourceChannel(source.QueryRowContext(ctx, `SELECT `+upmonSourceChannelColumns+` FROM channels WHERE id=?`, id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		p.block("source channel is missing")
		return nil
	}
	if err != nil {
		return upmonTokenRestoreError("read SQLite channel", err)
	}
	if row.typ == "newapi" || row.typ == "sub2api" {
		p.item.Type = row.typ
	}
	if p.item.Type == "" || row.credentialMode != "token" || row.passwordCipher == "" {
		p.block("source channel has no supported configured token")
		return nil
	}
	if !upmonTokenRestoreSiteValid(row.siteURL) {
		p.block("source site URL is invalid")
		return nil
	}
	p.item.TargetChannelID, err = upmonTokenRestoreMapping(ctx, target, opts.SourceBatchID, sourceFingerprint, id)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && p.item.TargetChannelID == 0) {
		p.block("original channel and credential mappings do not match")
		return nil
	}
	if err != nil {
		return upmonTokenRestoreError("read original channel mapping", err)
	}

	input, status, err := row.importValues(defaultSourceLocation())
	if err != nil {
		p.block("source channel fingerprint cannot be reproduced")
		return nil
	}
	p.input = input
	p.cipherHash = sha256String(row.passwordCipher)
	p.fingerprint = channelFingerprint(input, p.cipherHash, status)
	plain, err := decryptUpstreamOpsCipher(opts.SourceAppSecret, row.passwordCipher)
	if err != nil {
		p.block("configured source token could not be decrypted")
		return nil
	}
	if service.ValidateUpMonTokenCredential(service.UpMonChannelType(row.typ), plain) != nil {
		p.block("configured source token has an invalid format")
		return nil
	}
	p.credential = plain
	return nil
}

func upmonTokenRestoreMapping(ctx context.Context, target upmonDBTX, batchID int64, fingerprint string, sourceID int64) (int64, error) {
	var channelKey, channelTable, channelTarget, channelOutcome string
	var credKey, credTable, credTarget, credOutcome string
	err := target.QueryRowContext(ctx, `WITH RECURSIVE batch_chain (id, previous_batch_id) AS (
		SELECT id, previous_batch_id FROM upmon_import_batches WHERE id=$1
		UNION ALL
		SELECT b.id, b.previous_batch_id FROM upmon_import_batches b
		JOIN batch_chain child ON child.previous_batch_id=b.id AND b.id<child.id
		WHERE b.mode='apply' AND b.status IN ('completed', 'failed') AND b.source_fingerprint=$2
	)
	SELECT COALESCE(ch.source_key,''), COALESCE(ch.target_table,''), COALESCE(ch.target_id,''), COALESCE(ch.outcome,''),
		COALESCE(cred.source_key,''), COALESCE(cred.target_table,''), COALESCE(cred.target_id,''), COALESCE(cred.outcome,'')
	FROM batch_chain batch
	LEFT JOIN upmon_import_map ch ON ch.batch_id=batch.id AND ch.source_table='channels' AND ch.source_rowid=$3
	LEFT JOIN upmon_import_map cred ON cred.batch_id=batch.id AND cred.source_table='channel_credentials' AND cred.source_rowid=$3
	WHERE ch.id IS NOT NULL OR cred.id IS NOT NULL
	ORDER BY batch.id DESC LIMIT 1`, batchID, fingerprint, sourceID).Scan(
		&channelKey, &channelTable, &channelTarget, &channelOutcome, &credKey, &credTable, &credTarget, &credOutcome)
	if err != nil {
		return 0, err
	}
	if channelKey != fmt.Sprintf("channel:%d", sourceID) || channelTable != "upmon_channels" ||
		credKey != fmt.Sprintf("channel_credential:%d", sourceID) || credTable != "upmon_credentials" ||
		channelTarget != credTarget || credOutcome != "needs_reauth" {
		return 0, nil
	}
	switch channelOutcome {
	case "inserted", "updated", "unchanged":
	default:
		return 0, nil
	}
	id, err := strconv.ParseInt(channelTarget, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != channelTarget {
		return 0, nil
	}
	return id, nil
}

func (p *upmonTokenRestorePlan) checkTarget(ctx context.Context, target upmonDBTX, lock bool) error {
	id := p.item.TargetChannelID
	var active bool
	leaseQuery := `SELECT lease_owner <> '' AND COALESCE(lease_until > clock_timestamp(), false)
		FROM upmon_refresh_leases WHERE channel_id=$1`
	channelQuery := `SELECT ` + upmonChannelColumns + ` FROM upmon_channels WHERE id=$1`
	credentialQuery := `SELECT credential_mode, state, ref, cipher_format, source_cipher_sha256, cipher_text <> '', wrapped_at IS NOT NULL
		FROM upmon_credentials WHERE channel_id=$1`
	if lock {
		leaseQuery += ` FOR UPDATE`
		channelQuery += ` FOR UPDATE`
		credentialQuery += ` FOR UPDATE`
	}
	leaseErr := target.QueryRowContext(ctx, leaseQuery, id).Scan(&active)
	if leaseErr != nil && !errors.Is(leaseErr, sql.ErrNoRows) {
		return upmonTokenRestoreError("read refresh lease", leaseErr)
	}
	ch, err := scanUpmonChannel(target.QueryRowContext(ctx, channelQuery, id))
	if errors.Is(err, sql.ErrNoRows) {
		p.block("target channel is missing")
		return nil
	}
	if err != nil {
		return upmonTokenRestoreError("read target channel", err)
	}
	if lock && errors.Is(leaseErr, sql.ErrNoRows) {
		// FOR UPDATE on the channel blocks a new lease's foreign key check.
		// If a lease appeared before that lock, only take it when it is
		// unlocked to avoid waiting in reverse lock order.
		err := target.QueryRowContext(ctx, leaseQuery+` NOWAIT`, id).Scan(&active)
		var pgErr interface{ SQLState() string }
		if errors.As(err, &pgErr) && pgErr.SQLState() == "55P03" {
			p.block("target refresh lease is locked")
			return errors.New("upmon token restore: a refresh lease changed during verification")
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return upmonTokenRestoreError("recheck refresh lease", err)
		}
	}
	if ch.StableKey != p.input.StableKey || ch.SourceSystem != p.input.SourceSystem || ch.SourceID != p.input.SourceID ||
		ch.Type != p.input.Type || ch.SiteURL != p.input.SiteURL || ch.Username != p.input.Username ||
		ch.CredentialMode != p.input.CredentialMode || ch.LoginExtraParams != p.input.LoginExtraParams || ch.ImportFingerprint != p.fingerprint {
		p.block("target channel identity or original fingerprint has changed")
		return nil
	}

	var mode, state, ref, format, hash string
	var hasCipher, hasWrappedAt bool
	err = target.QueryRowContext(ctx, credentialQuery, id).Scan(&mode, &state, &ref, &format, &hash, &hasCipher, &hasWrappedAt)
	if errors.Is(err, sql.ErrNoRows) {
		p.block("target credential is missing")
		return nil
	}
	if err != nil {
		return upmonTokenRestoreError("read target credential metadata", err)
	}
	if mode != "token" || format != "aes256gcm_b64_v1" || hash != p.cipherHash || ref == "" {
		p.block("target credential mode or original fingerprint has changed")
		return nil
	}
	switch {
	case state == "wrapped" && hasCipher && hasWrappedAt && ch.CredentialRef == ref:
		p.item.Status = "already_restored"
	case ch.LocalModifiedAt != nil:
		p.block("target channel has a local edit")
	case state != "needs_reauth" || hasCipher || hasWrappedAt || ch.CredentialRef != "":
		p.block("target credential is no longer an empty needs_reauth placeholder")
	case active:
		p.block("target channel has an active refresh lease")
	default:
		p.item.Status = "ready"
	}
	return nil
}

func (p *upmonTokenRestorePlan) restore(ctx context.Context, repo *UpstreamMonitorRepository, admin *service.UpMonAdminService) error {
	id := p.item.TargetChannelID
	mode := "token"
	if _, err := admin.UpdateChannelCredential(ctx, id, service.UpMonAdminCredentialInput{
		Credential: &p.credential, CredentialMode: &mode,
	}); err != nil {
		return upmonTokenRestoreError("store credential through application", err)
	}
	// StoreCredential uses the host ciphertext hash for ownership. Preserve the
	// original source hash after recovery so repeated restores recognize this row.
	_, err := repo.db.ExecContext(ctx, `UPDATE upmon_credentials SET source_cipher_sha256=$2 WHERE channel_id=$1`, id, p.cipherHash)
	if err != nil {
		return upmonTokenRestoreError("record credential source fingerprint", err)
	}
	return nil
}

func upmonTokenRestoreSiteValid(site string) bool {
	u, err := url.Parse(strings.TrimSpace(site))
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Hostname() != "" &&
		u.User == nil && u.RawQuery == "" && !u.ForceQuery && u.Fragment == ""
}

func (p *upmonTokenRestorePlan) block(reason string) {
	p.item.Status = "blocked"
	p.item.Reason = reason
}

func upmonTokenRestoreError(operation string, err error) error {
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	var pgErr interface{ SQLState() string }
	if errors.As(err, &pgErr) {
		return fmt.Errorf("upmon token restore: %s failed (SQLSTATE %s)", operation, pgErr.SQLState())
	}
	return fmt.Errorf("upmon token restore: %s failed", operation)
}
