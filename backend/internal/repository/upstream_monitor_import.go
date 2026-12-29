package repository

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"
	_ "modernc.org/sqlite"
)

// Read-only SQLite (upstream-ops v0.0.12 consistent copy) -> PostgreSQL
// controlled importer for the upmon_* store.
//
// Guarantees:
//   - The source database is opened read-only (mode=ro + query_only); nothing
//     is written to it.
//   - Credentials are never printed or logged. Source password-mode ciphertext
//     can be re-wrapped with the host encryptor inside this process. The standard
//     import marks explicit tokens as needs_reauth and skips auth_sessions.
//   - Unknown is NULL, never 0. No inner join drops channels that lack
//     snapshots; missing snapshots produce no rows and explicit history gaps.
//   - Dry-run performs zero writes to PostgreSQL.
//   - Idempotent: source row identity -> target stable key / sample key / dedup
//     key; re-runs keep local IDs and do not overwrite locally edited rows
//     (conflicts are listed instead).

const (
	upmonImportSourceSystem = UpmonSourceUpstreamOps

	// Tables enumerated per row into the import ledger.
	upmonSrcChannels      = "channels"
	upmonSrcRateSnapshots = "rate_snapshots"
	upmonSrcRateChanges   = "rate_change_logs"
	upmonSrcBalance       = "balance_snapshots"
	upmonSrcCost          = "cost_snapshots"
	upmonSrcAnnouncements = "upstream_announcements"
	upmonSrcNotifyChans   = "notification_channels"
	upmonSrcChannelCreds  = "channel_credentials"

	upmonImportBatchRows     = 500
	upmonImportFinishTimeout = 5 * time.Second
	upmonImportLockName      = "upmon:upstream_ops:apply"
)

// upmonFloorTables are the per-row tables whose read boundary is frozen at run
// start (see importRunState.startFloor).
var upmonFloorTables = []string{
	upmonSrcChannels, upmonSrcRateSnapshots, upmonSrcRateChanges,
	upmonSrcBalance, upmonSrcCost, upmonSrcAnnouncements, upmonSrcNotifyChans,
}

// tables excluded from migration, with explicit reasons (not silently dropped).
var upmonExcludedTables = []struct {
	name   string
	reason string
}{
	{"auth_sessions", "login sessions are not migrated; re-login handled by the refresh worker"},
	{"notification_logs", "Telegram/Webhook delivery history; GloryCode uses its own SMTP mail outbox"},
	{"notification_cooldowns", "Telegram/Webhook cooldown control plane; not part of the mail outbox"},
	{"monitor_logs", "upstream-ops per-job scan log; refresh status lives on upmon_refresh_leases/channels"},
	{"captcha_configs", "captcha solver configuration; third-party integration not migrated (credentials)"},
	{"gateway_groups", "upstream-ops request gateway; not part of GloryCode"},
	{"gateway_keys", "upstream-ops request gateway; not part of GloryCode"},
	{"gateway_providers", "upstream-ops request gateway; not part of GloryCode"},
	{"gateway_routes", "upstream-ops request gateway; not part of GloryCode"},
	{"gateway_usage_logs", "upstream-ops request gateway; not part of GloryCode"},
	{"model_eval_cases", "model testing module is not migrated"},
	{"model_eval_plans", "model testing module is not migrated"},
	{"model_eval_results", "model testing module is not migrated"},
	{"model_eval_runs", "model testing module is not migrated"},
	{"model_eval_series_states", "model testing module is not migrated"},
	{"model_eval_settings", "model testing module is not migrated"},
	{"model_price_overrides", "upstream-ops price override module; GloryCode pricing is separate"},
}

type upmonSource struct {
	db *sql.DB
}

func (s *upmonSource) tableExists(ctx context.Context, name string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, name).Scan(&n)
	return n > 0, err
}

func (s *upmonSource) scalarInt(ctx context.Context, query string, args ...any) (int64, error) {
	var v sql.NullInt64
	if err := s.db.QueryRowContext(ctx, query, args...).Scan(&v); err != nil {
		return 0, err
	}
	return v.Int64, nil
}

func (s *upmonSource) scalarDecimal(ctx context.Context, query string, args ...any) (*decimal.Decimal, error) {
	var v sql.NullFloat64
	if err := s.db.QueryRowContext(ctx, query, args...).Scan(&v); err != nil {
		return nil, err
	}
	if !v.Valid {
		return nil, nil
	}
	d := decimal.NewFromFloat(v.Float64)
	return &d, nil
}

func openUpstreamOpsReadOnly(path string) (*sql.DB, error) {
	return openUpstreamOpsSQLite(path, false)
}

func openUpstreamOpsSQLite(path string, immutable bool) (*sql.DB, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("upmon import: source path is required")
	}
	st, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("upmon import: stat source: %w", err)
	}
	if st.IsDir() {
		return nil, errors.New("upmon import: source is a directory")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("upmon import: resolve source path: %w", err)
	}
	dsn := url.URL{Scheme: "file", Path: absolute, RawQuery: "mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(5000)"}
	if immutable {
		dsn.RawQuery += "&immutable=1"
	}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, fmt.Errorf("upmon import: open source: %w", err)
	}
	// mode=ro rejects writes; query_only is a second guard inside the engine.
	if _, err := db.ExecContext(context.Background(), `PRAGMA query_only = ON`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("upmon import: enable query_only: %w", err)
	}
	return db, nil
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := ioCopy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func sha256String(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// upstream-ops decrypt (AES-256-GCM, key = sha256(APP_SECRET), base64(nonce||ct)).
// Mirrors gc320-ref-ops/backend/crypto/cipher.go for re-wrapping only. The
// source plaintext is never printed or persisted; it is re-encrypted with the
// host encryptor in the same process.
func decryptUpstreamOpsCipher(appSecret, cipherText string) (string, error) {
	if appSecret == "" {
		return "", errors.New("APP_SECRET is empty")
	}
	if cipherText == "" {
		return "", nil
	}
	sum := sha256.Sum256([]byte(appSecret))
	block, err := aes.NewCipher(sum[:])
	if err != nil {
		return "", err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	raw, err := base64.StdEncoding.DecodeString(cipherText)
	if err != nil {
		return "", err
	}
	ns := aead.NonceSize()
	if len(raw) < ns {
		return "", errors.New("ciphertext too short")
	}
	plain, err := aead.Open(nil, raw[:ns], raw[ns:], nil)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

// parseSourceTime parses upstream-ops SQLite timestamp strings. SQLite rows
// written under TZ=Asia/Shanghai carry a +08:00 offset; naive values fall back
// to the source location (default Asia/Shanghai).
func parseSourceTime(raw string, loc *time.Location) (*time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "NULL" {
		return nil, nil
	}
	if loc == nil {
		loc = defaultSourceLocation()
	}
	layouts := []string{
		time.RFC3339Nano,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05-07:00",
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02T15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			tt := t.UTC()
			return &tt, nil
		}
	}
	return nil, fmt.Errorf("unrecognized source timestamp %q", s)
}

func defaultSourceLocation() *time.Location {
	if loc, err := time.LoadLocation("Asia/Shanghai"); err == nil {
		return loc
	}
	return time.FixedZone("CST", 8*3600)
}

func parseSourceNullFloat(v sql.NullFloat64) *decimal.Decimal {
	if !v.Valid {
		return nil
	}
	d := decimal.NewFromFloat(v.Float64)
	return &d
}

func parseSourceTags(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return []string{}
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return normalizeUpmonTags(out)
}

func sqliteBool(v sql.NullInt64) bool { return v.Valid && v.Int64 != 0 }

// sourceChannelRow is the columns read from upstream-ops channels (no secret
// plaintext is fetched beyond the cipher column needed for re-wrapping).
type sourceChannelRow struct {
	id                         int64
	name                       string
	typ                        string
	siteURL                    string
	username                   string
	sortOrder                  int
	passwordCipher             string
	credentialMode             string
	loginExtraParams           string
	turnstileEnabled           bool
	ignoreAnnouncements        bool
	subscriptionEnabled        bool
	proxyEnabled               bool
	captchaConfigID            sql.NullInt64
	balanceThreshold           sql.NullFloat64
	rechargeMultiplier         sql.NullFloat64
	rechargeMultiplierMode     string
	monitorEnabled             bool
	onlyCreatedKeyGroupsEnable bool
	tags                       string
	notes                      string
	lastBalance                sql.NullFloat64
	lastBalanceAtRaw           sql.NullString
	todayCost                  sql.NullFloat64
	todayCostAtRaw             sql.NullString
	totalCost                  sql.NullFloat64
	lastError                  string
	createdAtRaw               sql.NullString
	updatedAtRaw               sql.NullString
}

// UpstreamOpsImportOptions / report types live in upstream_monitor_repo.go.

type importRunState struct {
	repo            *UpstreamMonitorRepository
	opts            UpstreamOpsImportOptions
	src             *upmonSource
	report          *UpstreamOpsImportReport
	batchID         int64
	now             time.Time
	loc             *time.Location
	rowBudget       int
	rowsDone        int
	channelBySrc    map[int64]int64
	summaryBySource map[int64]*UpmonImportChannelSummary
	plannedChannels map[int64]bool
	groupBySrcKey   map[string]int64
	plannedLedger   map[string]map[int64]string
	checkpoint      map[string]int64
	// startFloor is the read boundary fixed when the run starts (resume
	// checkpoint or incremental watermark). It never moves during the run, so
	// "did this run begin at row 0 / with a partial view" stays knowable after
	// the per-row advancing checkpoint has moved on.
	startFloor       map[string]int64
	pendingEmailRows []upmonImportEmailRow
}

type upmonImportEmailRow struct {
	id      int64
	name    string
	config  string
	subs    string
	enabled bool
}

// ImportUpstreamOps runs a dry-run or apply import from a read-only consistent
// SQLite copy of upstream-ops into the upmon_* store.
func (r *UpstreamMonitorRepository) ImportUpstreamOps(ctx context.Context, opts UpstreamOpsImportOptions) (_ *UpstreamOpsImportReport, retErr error) {
	if opts.Now.IsZero() {
		opts.Now = time.Now().UTC()
	}
	loc := defaultSourceLocation()
	srcDB, err := openUpstreamOpsReadOnly(opts.SourcePath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = srcDB.Close() }()
	fingerprint, err := sha256File(opts.SourcePath)
	if err != nil {
		return nil, fmt.Errorf("upmon import: fingerprint source: %w", err)
	}
	st, _ := os.Stat(opts.SourcePath)
	mode := "dry_run"
	if opts.Apply {
		mode = "apply"
	}
	rep := &UpstreamOpsImportReport{
		Mode:              mode,
		SourceFingerprint: fingerprint,
		Incremental:       opts.Incremental,
		Counts:            map[string]UpmonImportTableCount{},
		TargetRows:        map[string]int64{},
		SourceTotals:      map[string]string{},
		TargetTotals:      map[string]string{},
		CredentialKinds:   map[string]int64{},
		Unmapped:          []UpmonImportUnmapped{},
		Conflicts:         []UpmonImportConflict{},
		HistoryGaps:       []UpmonImportGap{},
		SourceChannels:    []UpmonImportChannelSummary{},
		Watermark:         map[string]int64{},
		DeployDiffs:       []string{},
	}
	if st != nil {
		rep.DeployDiffs = append(rep.DeployDiffs, fmt.Sprintf("source file mode=%04o size=%d mtime=%s; opened read-only (mode=ro + query_only)", st.Mode().Perm(), st.Size(), st.ModTime().UTC().Format(time.RFC3339)))
	}
	rep.PinnedSource = "none_in_source: upstream-ops v0.0.12 (89c2e156) has no persistent pin in DB columns, API or localStorage; upmon_groups.pinned is a new GloryCode capability and old rows import unpinned"
	rep.DeployDiffs = append(rep.DeployDiffs,
		"source records no currency column: upmon_channels.currency and normalized_currency stay empty (unknown), never guessed as USD",
		"source balance/cost snapshots hold only the display value after recharge divisor: raw amount/unit stays NULL, normalized value equals the stored value and is flagged",
		"rate_snapshots.model_name carries the group name (NewAPI groups without a remote id, Sub2API groups with id); no separate group table exists in source",
		"source has no per-key daily consumption (no gateway_usage_logs rows): upmon_daily per remote key has no historic rows to import",
		"source timestamps are written with +08:00 under TZ=Asia/Shanghai; converted to UTC TIMESTAMPTZ, channel timezone defaults to Asia/Shanghai",
		"incremental runs advance by source rowid watermark and import only rows with id > watermark: an update made in place by upstream-ops (rates.Upsert keeps the same rate_snapshots.id and rewrites ratio/completion_ratio/remote_group_id/description/last_seen_at; a group rename/delete removes or re-creates rows) is NOT picked up by incremental. Run a full apply to reconcile existing rows; incremental is append-only by design",
		"incremental runs observe only newly appended rows, so they never judge groups stale/missing; an upstream deletion is flagged on the next full apply (full scan = complete observation set)",
	)

	src := &upmonSource{db: srcDB}
	rs := &importRunState{
		repo:            r,
		opts:            opts,
		src:             src,
		report:          rep,
		now:             opts.Now,
		loc:             loc,
		rowBudget:       opts.failAfterRows,
		channelBySrc:    map[int64]int64{},
		plannedChannels: map[int64]bool{},
		groupBySrcKey:   map[string]int64{},
		plannedLedger:   map[string]map[int64]string{},
		checkpoint:      map[string]int64{},
		startFloor:      map[string]int64{},
	}

	var applyConn *sql.Conn
	var applyDB *sql.DB
	if opts.Apply {
		var ok bool
		applyDB, ok = r.db.(*sql.DB)
		if !ok || applyDB == nil {
			return nil, errors.New("upmon import: apply requires a dedicated database session")
		}
		applyConn, err = applyDB.Conn(ctx)
		if err != nil {
			return nil, err
		}
		defer func() {
			if applyConn != nil {
				retErr = errors.Join(retErr, releaseUpmonImportConn(ctx, applyConn))
			}
		}()
		if _, err := applyConn.ExecContext(ctx, `SELECT pg_advisory_lock(hashtextextended($1, 0))`, upmonImportLockName); err != nil {
			return nil, fmt.Errorf("upmon import: acquire apply lock: %w", err)
		}
		// Keep every write on the owning session. If that session is lost,
		// another runner can recover its last committed checkpoint safely.
		rs.repo = r.withDB(applyConn)
		if err := rs.startBatch(ctx); err != nil {
			return nil, err
		}
	}

	// Freeze the read boundary for every per-row table before any row is read.
	// resumeFloor() consults the advancing checkpoint first, so it must be
	// sampled once here, not re-derived mid-run.
	for _, tbl := range upmonFloorTables {
		rs.startFloor[tbl] = rs.resumeFloor(tbl)
	}

	runErr := rs.run(ctx)
	if !opts.Apply {
		if runErr == nil {
			rs.finalizeDryRunReport()
		}
		return rep, runErr
	}
	if runErr == nil {
		rs.finalizeApplyReport(ctx)
		if !rep.LedgerComplete {
			runErr = errors.New("upmon import: incomplete source ledger")
		}
	}
	if ctx.Err() != nil && !errors.Is(runErr, ctx.Err()) {
		runErr = errors.Join(runErr, ctx.Err())
	}

	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), upmonImportFinishTimeout)
	defer cancel()
	finishErr := rs.finishBatch(finishCtx, runErr)
	if errors.Is(finishErr, sql.ErrConnDone) || errors.Is(finishErr, driver.ErrBadConn) {
		// A cancelled PostgreSQL statement can invalidate the lock session.
		// Use a fresh connection; the conditional update leaves any recovery
		// already performed by another runner intact.
		_ = applyConn.Close()
		applyConn = nil
		rs.repo = r.withDB(applyDB)
		finishErr = rs.finishBatch(finishCtx, runErr)
	}
	return rep, errors.Join(runErr, finishErr)
}

func releaseUpmonImportConn(ctx context.Context, conn *sql.Conn) error {
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), upmonImportFinishTimeout)
	defer cancel()
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, upmonImportLockName); err != nil {
		// Discard the session if the unlock could not be confirmed.
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		if !errors.Is(err, sql.ErrConnDone) && !errors.Is(err, driver.ErrBadConn) {
			return fmt.Errorf("upmon import: release apply lock: %w", err)
		}
	}
	return nil
}

func (rs *importRunState) startBatch(ctx context.Context) error {
	if _, err := rs.repo.db.ExecContext(ctx, `UPDATE upmon_import_batches
		SET status='failed', error_text='apply session interrupted', updated_at=NOW()
		WHERE mode='apply' AND status='applying'`); err != nil {
		return fmt.Errorf("upmon import: recover interrupted batches: %w", err)
	}
	// Resume the current snapshot before falling back to an incremental
	// watermark. A completed batch supersedes older failed checkpoints.
	var previousID int64
	var status string
	var checkpoint, watermark []byte
	err := rs.repo.db.QueryRowContext(ctx, `SELECT id, status, checkpoint, watermark
		FROM upmon_import_batches
		WHERE mode='apply' AND ((status='completed' AND ($2 OR source_fingerprint=$1))
			OR (status='failed' AND source_fingerprint=$1))
		ORDER BY id DESC LIMIT 1`, rs.report.SourceFingerprint, rs.opts.Incremental).Scan(&previousID, &status, &checkpoint, &watermark)
	var previousArg any
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return err
	case status == "failed":
		if err := json.Unmarshal(checkpoint, &rs.checkpoint); err != nil {
			return err
		}
		previousArg = previousID
	case rs.opts.Incremental:
		if err := json.Unmarshal(watermark, &rs.checkpoint); err != nil {
			return err
		}
		previousArg = previousID
	}
	if previousArg != nil {
		rs.report.PreviousBatchID = previousID
	}
	rs.report.Watermark = rs.checkpointCopy()
	initial, _ := json.Marshal(rs.checkpoint)
	if err := rs.repo.db.QueryRowContext(ctx, `INSERT INTO upmon_import_batches
		(mode, source_fingerprint, source_path, status, previous_batch_id, checkpoint, watermark)
		VALUES ('apply', $1, $2, 'applying', $3, $4::jsonb, $4::jsonb) RETURNING id`,
		rs.report.SourceFingerprint, rs.opts.SourcePath, previousArg, string(initial)).Scan(&rs.batchID); err != nil {
		return err
	}
	rs.report.BatchID = rs.batchID
	return nil
}

// run processes tables in dependency order.
func (rs *importRunState) run(ctx context.Context) error {
	steps := []struct {
		table string
		fn    func(context.Context) error
	}{
		{upmonSrcChannels, rs.processChannels},
		{upmonSrcRateSnapshots, rs.processRateSnapshots},
		{upmonSrcRateChanges, rs.processRateChangeLogs},
		{upmonSrcBalance, rs.processBalanceSnapshots},
		{upmonSrcCost, rs.processCostSnapshots},
		{upmonSrcAnnouncements, rs.processAnnouncements},
		{upmonSrcNotifyChans, rs.processNotificationChannels},
	}
	for _, step := range steps {
		exists, err := rs.src.tableExists(ctx, step.table)
		if err != nil {
			return err
		}
		if !exists {
			rs.report.DeployDiffs = append(rs.report.DeployDiffs, fmt.Sprintf("source table %s missing in snapshot; treated as 0 rows", step.table))
			rs.report.Counts[step.table] = UpmonImportTableCount{SourceTable: step.table}
			continue
		}
		if err := step.fn(ctx); err != nil {
			return err
		}
		if step.table == upmonSrcChannels {
			// The slice is complete now. Each snapshot can update its channel in the existing pass.
			rs.summaryBySource = make(map[int64]*UpmonImportChannelSummary, len(rs.report.SourceChannels))
			for i := range rs.report.SourceChannels {
				channel := &rs.report.SourceChannels[i]
				rs.summaryBySource[channel.SourceID] = channel
			}
		}
	}
	rs.reportHistoryGaps()
	if err := rs.processExcludedTables(ctx); err != nil {
		return err
	}
	if rs.opts.Apply {
		if err := rs.deriveDaily(ctx); err != nil {
			return err
		}
		if err := rs.mergeExistingNotificationEmails(ctx); err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// ledger + batch helpers
// ---------------------------------------------------------------------------

func (rs *importRunState) addCount(table, outcome string) {
	c := rs.report.Counts[table]
	c.SourceTable = table
	switch outcome {
	case "inserted":
		c.Inserted++
	case "updated":
		c.Updated++
	case "unchanged":
		c.Unchanged++
	case "conflict":
		c.Conflict++
	case "skipped":
		c.Skipped++
	case "needs_reauth":
		c.NeedsReauth++
	case "unmapped":
		c.Unmapped++
	default:
		c.Skipped++
	}
	c.SourceRows++
	rs.report.Counts[table] = c
}

// budgetTick consumes one row of the fault-injection budget (test seam).
func (rs *importRunState) budgetTick() error {
	if rs.rowBudget > 0 {
		if rs.rowsDone >= rs.rowBudget {
			return fmt.Errorf("upmon import: simulated interruption after %d rows", rs.rowBudget)
		}
	}
	rs.rowsDone++
	return nil
}

func (rs *importRunState) recordLedger(ctx context.Context, table string, rowid int64, sourceKey, targetTable, targetID, outcome, note string) error {
	if !rs.opts.Apply {
		if rs.plannedLedger[table] == nil {
			rs.plannedLedger[table] = map[int64]string{}
		}
		rs.plannedLedger[table][rowid] = outcome
		rs.addCount(table, outcome)
		return nil
	}
	_, err := rs.repo.db.ExecContext(ctx, `INSERT INTO upmon_import_map
		(batch_id, source_table, source_rowid, source_key, target_table, target_id, outcome, note)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
		ON CONFLICT (batch_id, source_table, source_rowid) DO UPDATE SET
			target_table=EXCLUDED.target_table, target_id=EXCLUDED.target_id, outcome=EXCLUDED.outcome, note=EXCLUDED.note`,
		rs.batchID, table, rowid, sourceKey, targetTable, targetID, outcome, note)
	if err != nil {
		return err
	}
	rs.addCount(table, outcome)
	return nil
}

func (rs *importRunState) updateCheckpoint(ctx context.Context, table string, lastID int64) error {
	checkpoint := rs.checkpointCopy()
	checkpoint[table] = lastID
	if rs.opts.Apply {
		encoded, _ := json.Marshal(checkpoint)
		if _, err := rs.repo.db.ExecContext(ctx, `UPDATE upmon_import_batches
			SET checkpoint=$2::jsonb, watermark=$2::jsonb, updated_at=NOW() WHERE id=$1`,
			rs.batchID, string(encoded)); err != nil {
			return err
		}
	}
	rs.checkpoint[table] = lastID
	rs.report.Watermark = checkpoint
	return nil
}

func (rs *importRunState) checkpointCopy() map[string]int64 {
	out := map[string]int64{}
	for k, v := range rs.checkpoint {
		out[k] = v
	}
	return out
}

// resumeFloor returns the fixed read boundary for a table: the source rowid
// this run starts after (resume checkpoint of an interrupted batch, else the
// incremental watermark, else 0 = read the whole table). It is frozen into
// startFloor when the run starts, so per-row checkpoint advances do not change
// it.
func (rs *importRunState) resumeFloor(table string) int64 {
	if v, ok := rs.startFloor[table]; ok {
		return v
	}
	if v, ok := rs.checkpoint[table]; ok && v > 0 {
		return v
	}
	return 0
}

// fullScan reports whether this run reads a table from row 0, i.e. its
// observation is complete for that table.
func (rs *importRunState) fullScan(table string) bool {
	return rs.resumeFloor(table) == 0
}

// ---------------------------------------------------------------------------
// channels
// ---------------------------------------------------------------------------

const upmonSourceChannelColumns = `id, name, type, site_url, username, sort_order, password_cipher,
		credential_mode, login_extra_params, turnstile_enabled, ignore_announcements, subscription_enabled,
		proxy_enabled, captcha_config_id, balance_threshold, recharge_multiplier, recharge_multiplier_mode,
		monitor_enabled, only_created_key_groups_enabled, tags, notes, last_balance, last_balance_at,
		today_cost, today_cost_at, total_cost, last_error, created_at, updated_at`

func scanSourceChannel(scan func(...any) error) (sourceChannelRow, error) {
	var r sourceChannelRow
	var ts, ie sql.NullInt64
	var loginExtra sql.NullString
	err := scan(&r.id, &r.name, &r.typ, &r.siteURL, &r.username, &r.sortOrder, &r.passwordCipher,
		&r.credentialMode, &loginExtra, &ts, &ie, &r.subscriptionEnabled, &r.proxyEnabled, &r.captchaConfigID,
		&r.balanceThreshold, &r.rechargeMultiplier, &r.rechargeMultiplierMode, &r.monitorEnabled,
		&r.onlyCreatedKeyGroupsEnable, &r.tags, &r.notes, &r.lastBalance, &r.lastBalanceAtRaw,
		&r.todayCost, &r.todayCostAtRaw, &r.totalCost, &r.lastError, &r.createdAtRaw, &r.updatedAtRaw)
	r.loginExtraParams = loginExtra.String
	r.turnstileEnabled = sqliteBool(ts)
	r.ignoreAnnouncements = sqliteBool(ie)
	return r, err
}

func (rs *importRunState) processChannels(ctx context.Context) error {
	rows, err := rs.src.db.QueryContext(ctx, `SELECT `+upmonSourceChannelColumns+` FROM channels ORDER BY id ASC`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		r, err := scanSourceChannel(rows.Scan)
		if err != nil {
			return err
		}
		if rs.resumeFloor(upmonSrcChannels) > 0 && r.id <= rs.resumeFloor(upmonSrcChannels) {
			// Already handled in an earlier (failed, same-fingerprint) batch. Its
			// ledger entries live in that batch's upmon_import_map rows, so the
			// ledger check across batches still covers it; only the source-id ->
			// target-id mapping is rebuilt here so later tables can resolve it.
			if err := rs.recordChannelMapping(ctx, r); err != nil {
				return err
			}
			continue
		}
		if err := rs.budgetTick(); err != nil {
			return err
		}
		if err := rs.importOneChannel(ctx, r); err != nil {
			return err
		}
		if err := rs.updateCheckpoint(ctx, upmonSrcChannels, r.id); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (rs *importRunState) recordChannelMapping(ctx context.Context, r sourceChannelRow) error {
	if !rs.opts.Apply {
		return nil
	}
	var targetID int64
	var state string
	err := rs.repo.db.QueryRowContext(ctx, `SELECT ch.id, COALESCE(cred.state,'missing')
  FROM upmon_channels ch LEFT JOIN upmon_credentials cred ON cred.channel_id=ch.id
  WHERE ch.source_system=$1 AND ch.source_id=$2`, upmonImportSourceSystem, fmt.Sprint(r.id)).Scan(&targetID, &state)
	if err != nil {
		return fmt.Errorf("resume source channel %d: %w", r.id, err)
	}
	rs.channelBySrc[r.id] = targetID
	rs.addChannelSummary(r, targetID, state)
	return nil
}

func (r sourceChannelRow) importValues(loc *time.Location) (UpmonChannelInput, map[string]any, error) {
	lastBalAt, err := parseSourceTime(r.lastBalanceAtRaw.String, loc)
	if err != nil {
		return UpmonChannelInput{}, nil, err
	}
	lastCostAt, err := parseSourceTime(r.todayCostAtRaw.String, loc)
	if err != nil {
		return UpmonChannelInput{}, nil, err
	}
	in := UpmonChannelInput{
		StableKey:                  fmt.Sprintf("upstream_ops:%d", r.id),
		SourceSystem:               upmonImportSourceSystem,
		SourceID:                   fmt.Sprint(r.id),
		Name:                       r.name,
		DisplayName:                strings.TrimSpace(r.name),
		Type:                       r.typ,
		SiteURL:                    r.siteURL,
		Username:                   r.username,
		CredentialMode:             r.credentialMode,
		LoginExtraParams:           r.loginExtraParams,
		Timezone:                   "Asia/Shanghai",
		Currency:                   "",
		SortOrder:                  r.sortOrder,
		MonitorEnabled:             r.monitorEnabled,
		SubscriptionEnabled:        r.subscriptionEnabled,
		OnlyCreatedKeyGroupsEnable: r.onlyCreatedKeyGroupsEnable,
		IgnoreAnnouncements:        r.ignoreAnnouncements,
		BalanceThreshold:           parseSourceNullFloat(r.balanceThreshold),
		RechargeMultiplier:         parseSourceNullFloat(r.rechargeMultiplier),
		RechargeMultiplierMode:     r.rechargeMultiplierMode,
		Tags:                       parseSourceTags(r.tags),
		Notes:                      r.notes,
	}
	if in.RechargeMultiplierMode == "" {
		in.RechargeMultiplierMode = "divide"
	}
	lastBal := parseSourceNullFloat(r.lastBalance)
	lastCost := parseSourceNullFloat(r.todayCost)
	lastTotal := parseSourceNullFloat(r.totalCost)
	// Unknown is NULL, never 0: a missing source value passes nil through to
	// the nullable NUMERIC column.
	status := map[string]any{
		"last_balance":       nullableDecimal(lastBal),
		"last_balance_at":    lastBalAt,
		"last_today_cost":    nullableDecimal(lastCost),
		"last_today_cost_at": lastCostAt,
		"last_total_cost":    nullableDecimal(lastTotal),
		"last_error":         r.lastError,
		"last_checked_at":    maxTimePtr(lastBalAt, lastCostAt),
		"last_success_at":    maxTimePtr(lastBalAt, lastCostAt),
	}
	return in, status, nil
}

func (rs *importRunState) importOneChannel(ctx context.Context, r sourceChannelRow) error {
	in, status, err := r.importValues(rs.loc)
	if err != nil {
		return err
	}
	createdAt, err := parseSourceTime(r.createdAtRaw.String, rs.loc)
	if err != nil {
		return err
	}
	updatedAt, err := parseSourceTime(r.updatedAtRaw.String, rs.loc)
	if err != nil {
		return err
	}

	// Credential handling: hash the source cipher for traceability only; never
	// copy source ciphertext or emit plaintext.
	cipherHash := ""
	if r.passwordCipher != "" {
		cipherHash = sha256String(r.passwordCipher)
	}
	fingerprint := channelFingerprint(in, cipherHash, status)

	var targetID int64
	var outcome, credState, credOutcome string
	var diffs []string
	importChannel := func(repo *UpstreamMonitorRepository) error {
		var err error
		targetID, outcome, diffs, err = rs.importChannelWithFingerprint(ctx, repo, in, fingerprint, status, createdAt, updatedAt)
		if err != nil {
			return err
		}
		var ch *UpmonChannel
		if targetID > 0 {
			ch, err = repo.GetChannel(ctx, targetID)
			if err != nil {
				return err
			}
		}
		credState, credOutcome, err = rs.reconcileChannelCredential(ctx, repo, ch, r, cipherHash)
		return err
	}
	if rs.opts.Apply {
		if err := rs.withTx(ctx, func(tx *sql.Tx) error { return importChannel(rs.repo.withDB(tx)) }); err != nil {
			return err
		}
	} else if err := importChannel(rs.repo); err != nil {
		return err
	}
	rs.channelBySrc[r.id] = targetID

	if credOutcome == "" {
		credOutcome = "skipped"
	}
	if credOutcome == "conflict" {
		rs.report.Conflicts = append(rs.report.Conflicts, UpmonImportConflict{
			SourceTable: upmonSrcChannelCreds, SourceID: fmt.Sprint(r.id),
			TargetTable: "upmon_credentials", TargetID: fmt.Sprint(targetID),
			Field: "credential", Detail: "local credential or login configuration preserved",
		})
	}
	if err := rs.recordLedger(ctx, upmonSrcChannelCreds, r.id, fmt.Sprintf("channel_credential:%d", r.id), "upmon_credentials", fmt.Sprint(targetID), credOutcome, credState); err != nil {
		return err
	}
	if outcome == "conflict" {
		rs.report.Conflicts = append(rs.report.Conflicts, UpmonImportConflict{
			SourceTable: upmonSrcChannels, SourceID: fmt.Sprint(r.id),
			TargetTable: "upmon_channels", TargetID: fmt.Sprint(targetID),
			Field: strings.Join(diffs, ", "),
			// Incoming source values per changed field, so an operator can decide
			// what to keep without re-reading the source.
			Detail: "target channel was edited locally; source values kept out: " + channelIncomingValues(in, diffs),
		})
	}
	if err := rs.recordLedger(ctx, upmonSrcChannels, r.id, fmt.Sprintf("channel:%d", r.id), "upmon_channels", fmt.Sprint(targetID), outcome, strings.Join(diffs, ",")); err != nil {
		return err
	}
	rs.addChannelSummary(r, targetID, credState)
	return nil
}

func (rs *importRunState) addChannelSummary(r sourceChannelRow, targetID int64, credState string) {
	credKind := fmt.Sprintf("%s/%s", r.typ, r.credentialMode)
	rs.report.CredentialKinds[credKind]++
	rs.report.SourceChannels = append(rs.report.SourceChannels, UpmonImportChannelSummary{
		SourceID: r.id, Name: r.name, Type: r.typ, CredentialMode: r.credentialMode,
		CredentialKind: credKind, CredentialState: credState, HasBalance: r.lastBalance.Valid,
		HasTodayCost: r.todayCost.Valid, TargetID: targetID,
	})
}

// Report all source snapshots, including rows below a resume or incremental watermark.
func (rs *importRunState) reportHistoryGaps() {
	for _, channel := range rs.report.SourceChannels {
		for _, kind := range []struct {
			count int64
			gap   string
		}{
			{channel.BalanceRows, "no balance snapshots"},
			{channel.CostRows, "no cost snapshots"},
		} {
			if kind.count == 0 {
				rs.report.HistoryGaps = append(rs.report.HistoryGaps, UpmonImportGap{
					ChannelSourceID: channel.SourceID, ChannelName: channel.Name, Gap: kind.gap,
				})
			}
		}
	}
}

func maxTimePtr(a, b *time.Time) *time.Time {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	if b.After(*a) {
		return b
	}
	return a
}

func channelFingerprint(in UpmonChannelInput, cipherHash string, status map[string]any) string {
	canon := map[string]any{
		"name": in.Name, "type": in.Type, "site_url": in.SiteURL, "username": in.Username,
		"credential_mode": in.CredentialMode, "login_extra_params": in.LoginExtraParams,
		"currency": in.Currency, "sort_order": in.SortOrder, "monitor_enabled": in.MonitorEnabled,
		"subscription_enabled": in.SubscriptionEnabled, "only_created_key_groups_enabled": in.OnlyCreatedKeyGroupsEnable,
		"ignore_announcements": in.IgnoreAnnouncements, "tags": in.Tags, "notes": in.Notes,
		"balance_threshold": ptrDecString(in.BalanceThreshold), "recharge_multiplier": ptrDecString(in.RechargeMultiplier),
		"recharge_multiplier_mode": in.RechargeMultiplierMode, "cipher_hash": cipherHash, "status": status,
	}
	b, _ := json.Marshal(canon)
	return sha256String(string(b))
}

func ptrDecString(d *decimal.Decimal) string {
	if d == nil {
		return ""
	}
	return d.String()
}

func (rs *importRunState) importChannelWithFingerprint(ctx context.Context, repo *UpstreamMonitorRepository, in UpmonChannelInput, fingerprint string, status map[string]any, createdAt, updatedAt *time.Time) (int64, string, []string, error) {
	query := `SELECT ` + upmonChannelColumns + ` FROM upmon_channels WHERE source_system=$1 AND source_id=$2`
	if rs.opts.Apply {
		// Both import and admin writes take the channel lock before writing a
		// credential. Commit the URL, login settings, and credential together.
		query += ` FOR UPDATE`
	}
	existing, err := scanUpmonChannel(repo.db.QueryRowContext(ctx, query, in.SourceSystem, in.SourceID))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, "", nil, err
	}
	if existing == nil {
		if !rs.opts.Apply {
			// Dry-run: compute planned identity without writing. Mark the source
			// channel as planned so snapshot rows map to it (planned rows have
			// target id 0 but are still counted per source channel).
			rs.plannedChannels[atoiSafe(in.SourceID)] = true
			return 0, "inserted", nil, nil
		}
		targetID, err := repo.insertImportedChannel(ctx, in, fingerprint, status, rs.now)
		if err != nil {
			return 0, "", nil, err
		}
		if _, err := repo.db.ExecContext(ctx, `UPDATE upmon_channels SET created_at=COALESCE($2, NOW()), updated_at=COALESCE($3, NOW()) WHERE id=$1`,
			targetID, createdAt, updatedAt); err != nil {
			return 0, "", nil, err
		}
		return targetID, "inserted", nil, nil
	}
	diffs := channelFieldDiffs(existing, in)
	if len(diffs) == 0 && existing.ImportFingerprint == fingerprint {
		return existing.ID, "unchanged", nil, nil
	}
	// Any locally modified field means the source must not overwrite it.
	if existing.LocalModifiedAt != nil {
		return existing.ID, "conflict", diffs, nil
	}
	if !rs.opts.Apply {
		return existing.ID, "updated", diffs, nil
	}
	_, err = repo.db.ExecContext(ctx, `UPDATE upmon_channels SET
		name=$2, display_name=$3, type=$4, site_url=$5, username=$6, credential_mode=$7, login_extra_params=$8,
		currency=$9, sort_order=$10, monitor_enabled=$11, subscription_enabled=$12,
		only_created_key_groups_enabled=$13, ignore_announcements=$14, balance_threshold=$15,
		recharge_multiplier=$16, recharge_multiplier_mode=$17, tags=$18, notes=$19,
		last_balance=$20, last_balance_at=$21, last_today_cost=$22, last_today_cost_at=$23, last_total_cost=$24,
		last_error=$25, last_checked_at=$26, last_success_at=$27,
		revision=revision+1, import_fingerprint=$28, imported_at=$29, updated_at=NOW()
		WHERE id=$1 AND local_modified_at IS NULL`,
		existing.ID, in.Name, in.DisplayName, in.Type, in.SiteURL, in.Username, in.CredentialMode, in.LoginExtraParams,
		in.Currency, in.SortOrder, in.MonitorEnabled, in.SubscriptionEnabled,
		existing.OnlyCreatedKeyGroupsEnable, existing.IgnoreAnnouncements, nullableDecimal(in.BalanceThreshold),
		nullableDecimal(in.RechargeMultiplier), in.RechargeMultiplierMode, marshalJSONStringSlice(normalizeUpmonTags(in.Tags)), in.Notes,
		status["last_balance"], status["last_balance_at"], status["last_today_cost"], status["last_today_cost_at"],
		status["last_total_cost"], status["last_error"], status["last_checked_at"], status["last_success_at"],
		fingerprint, rs.now)
	if err != nil {
		return existing.ID, "", nil, err
	}
	if !equalDecimalPtr(existing.RechargeMultiplier, in.RechargeMultiplier) || existing.RechargeMultiplierMode != in.RechargeMultiplierMode {
		if err := repo.syncChannelBindingRates(ctx, existing.ID); err != nil {
			return existing.ID, "", nil, err
		}
	}
	return existing.ID, "updated", diffs, nil
}

func channelFieldDiffs(existing *UpmonChannel, in UpmonChannelInput) []string {
	var diffs []string
	add := func(name string, changed bool) {
		if changed {
			diffs = append(diffs, name)
		}
	}
	add("name", existing.Name != in.Name)
	add("type", existing.Type != in.Type)
	add("site_url", existing.SiteURL != in.SiteURL)
	add("username", existing.Username != in.Username)
	add("sort_order", existing.SortOrder != in.SortOrder)
	add("monitor_enabled", existing.MonitorEnabled != in.MonitorEnabled)
	add("subscription_enabled", existing.SubscriptionEnabled != in.SubscriptionEnabled)
	add("only_created_key_groups_enabled", existing.OnlyCreatedKeyGroupsEnable != in.OnlyCreatedKeyGroupsEnable)
	add("ignore_announcements", existing.IgnoreAnnouncements != in.IgnoreAnnouncements)
	add("credential_mode", existing.CredentialMode != in.CredentialMode)
	add("login_extra_params", existing.LoginExtraParams != in.LoginExtraParams)
	add("currency", existing.Currency != in.Currency)
	add("balance_threshold", !equalDecimalPtr(existing.BalanceThreshold, in.BalanceThreshold))
	add("recharge_multiplier", !equalDecimalPtr(existing.RechargeMultiplier, in.RechargeMultiplier))
	add("recharge_multiplier_mode", existing.RechargeMultiplierMode != in.RechargeMultiplierMode)
	add("notes", existing.Notes != in.Notes)
	add("tags", !equalStrings(existing.Tags, normalizeUpmonTags(in.Tags)))
	return diffs
}

// channelIncomingValues renders "field=incoming" for every conflicting field.
func channelIncomingValues(in UpmonChannelInput, fields []string) string {
	val := map[string]string{
		"name":                            in.Name,
		"type":                            in.Type,
		"site_url":                        "[redacted]",
		"username":                        "[redacted]",
		"sort_order":                      fmt.Sprint(in.SortOrder),
		"monitor_enabled":                 fmt.Sprint(in.MonitorEnabled),
		"subscription_enabled":            fmt.Sprint(in.SubscriptionEnabled),
		"only_created_key_groups_enabled": fmt.Sprint(in.OnlyCreatedKeyGroupsEnable),
		"ignore_announcements":            fmt.Sprint(in.IgnoreAnnouncements),
		"credential_mode":                 in.CredentialMode,
		"login_extra_params":              "[redacted]",
		"currency":                        in.Currency,
		"balance_threshold":               decimalPtrString(in.BalanceThreshold),
		"recharge_multiplier":             decimalPtrString(in.RechargeMultiplier),
		"recharge_multiplier_mode":        in.RechargeMultiplierMode,
		"notes":                           in.Notes,
		"tags":                            strings.Join(normalizeUpmonTags(in.Tags), ","),
	}
	parts := make([]string, 0, len(fields))
	for _, f := range fields {
		parts = append(parts, f+"="+val[f])
	}
	return strings.Join(parts, "; ")
}

func decimalPtrString(d *decimal.Decimal) string {
	if d == nil {
		return "NULL"
	}
	return d.String()
}

// reconcileChannelCredential re-wraps password-mode source ciphertext in the host
// encryptor. The standard import marks explicit tokens as needs_reauth and
// leaves automatic login sessions out of the target. Without the source secret
// or the host encryptor, password-mode channels also need reauthorization.
func (rs *importRunState) reconcileChannelCredential(ctx context.Context, repo *UpstreamMonitorRepository, ch *UpmonChannel, r sourceChannelRow, cipherHash string) (string, string, error) {
	var existing *UpmonCredential
	if ch != nil {
		var err error
		existing, err = repo.GetChannelCredential(ctx, ch.ID)
		if err != nil && !errors.Is(err, ErrUpmonNotFound) {
			return "", "", err
		}
	}
	if existing != nil {
		// The admin store records the hash of its host ciphertext. The import
		// records the hash of the upstream ciphertext before re-wrapping it.
		// A recovered token retains source provenance and is now owned by the
		// target. A different source snapshot cannot replace that credential.
		locallyWrapped := existing.State == "wrapped" && (existing.SourceCipherSHA256 == sha256String(existing.CipherText) ||
			(existing.CredentialMode == "token" && ch.LocalModifiedAt != nil && existing.SourceCipherSHA256 != cipherHash))
		// Token clear stores a missing row with an empty hash, like a source
		// row without a token. Preserve that ambiguous state after local edits.
		locallyCleared := ch.LocalModifiedAt != nil && existing.CredentialMode == "token" &&
			existing.State == "missing" && existing.SourceCipherSHA256 == "" && cipherHash != ""
		if locallyWrapped || locallyCleared {
			return existing.State, "conflict", nil
		}
	}
	if ch != nil && ch.LocalModifiedAt != nil && (ch.Type != r.typ || ch.SiteURL != r.siteURL ||
		ch.Username != r.username || ch.CredentialMode != r.credentialMode || ch.LoginExtraParams != r.loginExtraParams) {
		state := "missing"
		if existing != nil {
			state = existing.State
		}
		return state, "conflict", nil
	}

	state := "missing"
	outcome := "inserted"
	if existing != nil {
		outcome = "updated"
	}
	cipherText := ""
	if r.passwordCipher != "" {
		if existing != nil && existing.State == "wrapped" && existing.SourceCipherSHA256 == cipherHash && existing.CredentialMode == r.credentialMode {
			return existing.State, "unchanged", nil
		}
		state = "needs_reauth"
		if r.credentialMode != "token" && rs.opts.SourceAppSecret != "" && rs.opts.Encryptor != nil {
			if plain, err := decryptUpstreamOpsCipher(rs.opts.SourceAppSecret, r.passwordCipher); err == nil {
				state = "wrapped"
				if rs.opts.Apply {
					var encErr error
					cipherText, encErr = rs.opts.Encryptor.Encrypt(plain)
					if encErr != nil {
						return "", "", errors.New("upmon import: host credential encryption failed")
					}
				}
			}
		}
	}
	switch state {
	case "needs_reauth":
		outcome = "needs_reauth"
	case "missing":
		outcome = "skipped"
	}
	if !rs.opts.Apply || (existing != nil && existing.State == state && existing.SourceCipherSHA256 == cipherHash && existing.CredentialMode == r.credentialMode) {
		return state, outcome, nil
	}
	if _, err := repo.PutChannelCredential(ctx, ch.ID, r.credentialMode, cipherText, "aes256gcm_b64_v1", cipherHash, state); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return "", "", err
		}
		return "", "", errors.New("upmon import: credential write failed: " + upmonImportFailureReason(err))
	}
	return state, outcome, nil
}

func (rs *importRunState) withTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := upmonBeginTx(ctx, rs.repo.db)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// ---------------------------------------------------------------------------
// rate_snapshots -> upmon_groups
// ---------------------------------------------------------------------------

func (rs *importRunState) processRateSnapshots(ctx context.Context) error {
	rows, err := rs.src.db.QueryContext(ctx, `SELECT id, channel_id, remote_group_id, model_name, description, ratio,
		completion_ratio, first_seen_at, last_seen_at FROM rate_snapshots ORDER BY id ASC`)
	// Ordered by source id only: the read boundary (resume checkpoint /
	// incremental watermark) is an id watermark, so the scan order must be
	// id-ascending or a resume would skip rows whose id sits below an
	// already-advanced cursor (e.g. a low id from another channel read
	// after a high id). Channel grouping is done via seenByChannel.
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	seenByChannel := map[int64][]string{}
	for rows.Next() {
		var id, chID int64
		var remoteID sql.NullInt64
		var modelName, desc string
		var ratio, comp sql.NullFloat64
		var firstRaw, lastRaw sql.NullString
		if err := rows.Scan(&id, &chID, &remoteID, &modelName, &desc, &ratio, &comp, &firstRaw, &lastRaw); err != nil {
			return err
		}
		if channel := rs.summaryBySource[chID]; channel != nil {
			channel.RateGroupRows++
			if remoteID.Valid {
				channel.GroupsWithID++
			} else {
				channel.GroupsNoID++
			}
		}
		if rs.resumeFloor(upmonSrcRateSnapshots) > 0 && id <= rs.resumeFloor(upmonSrcRateSnapshots) {
			rs.loadResumedGroup(ctx, chID, remoteID, modelName)
			continue
		}
		if err := rs.budgetTick(); err != nil {
			return err
		}
		targetCh, ok := rs.channelForSource(ctx, chID)
		if !ok {
			rs.addCount(upmonSrcRateSnapshots, "skipped")
			if err := rs.recordLedger(ctx, upmonSrcRateSnapshots, id, fmt.Sprintf("rate_snapshot:%d", id), "", "", "skipped", "source channel not imported"); err != nil {
				return err
			}
			continue
		}
		var remotePtr *int64
		if remoteID.Valid {
			v := remoteID.Int64
			remotePtr = &v
		}
		stableKey := upmonGroupStableKey(remotePtr, modelName)
		seenByChannel[chID] = append(seenByChannel[chID], stableKey)
		firstSeen, err := parseSourceTime(firstRaw.String, rs.loc)
		if err != nil {
			return err
		}
		lastSeen, err := parseSourceTime(lastRaw.String, rs.loc)
		if err != nil {
			return err
		}
		if lastSeen == nil {
			lastSeen = firstSeen
		}
		rawRatio := parseSourceNullFloat(ratio)
		rawComp := parseSourceNullFloat(comp)
		// Effective base ratio: group-declared/personal-override factor as
		// reported by source; recharge multiplier is NOT folded into it.
		effective := rawRatio
		up := UpmonGroupUpsert{
			ChannelID: targetCh, RemoteGroupID: remotePtr, Name: modelName, Description: desc,
			RawRatio: rawRatio, RawCompletionRatio: rawComp, EffectiveBaseRatio: effective,
			RateSource: UpmonRateSourceImportSnapshot, ObservedAt: derefTime(lastSeen, rs.now),
			SourceSystem: upmonImportSourceSystem,
		}
		fp := groupFingerprint(up)
		outcome, targetID, diffs, err := rs.importGroup(ctx, targetCh, stableKey, up, fp, firstSeen, lastSeen)
		if err != nil {
			return err
		}
		rs.groupBySrcKey[fmt.Sprintf("%d|%s", chID, stableKey)] = targetID
		if outcome == "conflict" {
			rs.report.Conflicts = append(rs.report.Conflicts, UpmonImportConflict{
				SourceTable: upmonSrcRateSnapshots, SourceID: fmt.Sprint(id),
				TargetTable: "upmon_groups", TargetID: fmt.Sprint(targetID),
				Field: strings.Join(diffs, ","), Detail: "target group was pinned/edited locally; source values kept out",
			})
		}
		keyDesc := fmt.Sprintf("%d|%s", chID, stableKey)
		if err := rs.recordLedger(ctx, upmonSrcRateSnapshots, id, keyDesc, "upmon_groups", fmt.Sprint(targetID), outcome, strings.Join(diffs, ",")); err != nil {
			return err
		}
		if err := rs.updateCheckpoint(ctx, upmonSrcRateSnapshots, id); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	// Flag groups that disappeared from this channel's source snapshot.
	//
	// MarkStaleGroups needs a COMPLETE observation set — the keys of every
	// group the source currently has for that channel. Only a full scan
	// provides it: every processed row appends its stable key to
	// seenByChannel. An incremental run (watermark) or a resume of an
	// interrupted batch skips rows at/below its floor (loadResumedGroup, which
	// does not append), so its key set is a partial view and must never drive a
	// stale judgement — otherwise groups that are still upstream get flagged as
	// gone. An upstream deletion is therefore picked up on the next full scan.
	for chID, keys := range seenByChannel {
		if !rs.opts.Apply {
			continue
		}
		if !rs.fullScan(upmonSrcRateSnapshots) {
			continue
		}
		targetCh, ok := rs.channelForSource(ctx, chID)
		if !ok {
			continue
		}
		if _, err := rs.repo.MarkStaleGroups(ctx, targetCh, keys, rs.now); err != nil {
			return err
		}
	}
	return nil
}

func (rs *importRunState) loadResumedGroup(ctx context.Context, chID int64, remoteID sql.NullInt64, modelName string) {
	var remotePtr *int64
	if remoteID.Valid {
		v := remoteID.Int64
		remotePtr = &v
	}
	stable := upmonGroupStableKey(remotePtr, modelName)
	if rs.opts.Apply {
		targetCh, ok := rs.channelForSource(ctx, chID)
		if !ok {
			return
		}
		var id int64
		if err := rs.repo.db.QueryRowContext(ctx, `SELECT id FROM upmon_groups WHERE channel_id=$1 AND stable_key=$2`, targetCh, stable).Scan(&id); err == nil {
			rs.groupBySrcKey[fmt.Sprintf("%d|%s", chID, stable)] = id
		}
	}
}

func groupFingerprint(up UpmonGroupUpsert) string {
	canon := map[string]any{
		"name": up.Name, "description": up.Description, "raw_ratio": ptrDecString(up.RawRatio),
		"raw_completion_ratio": ptrDecString(up.RawCompletionRatio),
		"effective_base_ratio": ptrDecString(up.EffectiveBaseRatio), "rate_source": up.RateSource,
		"observed_at": up.ObservedAt.UTC().Format(time.RFC3339Nano),
	}
	b, _ := json.Marshal(canon)
	return sha256String(string(b))
}

func (rs *importRunState) importGroup(ctx context.Context, targetCh int64, stableKey string, up UpmonGroupUpsert, fp string, firstSeen, lastSeen *time.Time) (outcome string, targetID int64, diffs []string, err error) {
	var existing *UpmonGroup
	if rs.opts.Apply {
		row := rs.repo.db.QueryRowContext(ctx, `SELECT `+upmonGroupColumns+` FROM upmon_groups WHERE channel_id=$1 AND stable_key=$2`, targetCh, stableKey)
		g, gerr := scanUpmonGroup(row)
		if gerr == nil {
			existing = g
		} else if !errors.Is(gerr, sql.ErrNoRows) {
			return "", 0, nil, gerr
		}
	}
	// Dry-run idempotency check is best-effort read-only: query target as-is.
	if existing == nil {
		if !rs.opts.Apply {
			// Read-only existence check still allowed (SELECT only).
			row := rs.repo.db.QueryRowContext(ctx, `SELECT `+upmonGroupColumns+` FROM upmon_groups WHERE channel_id=$1 AND stable_key=$2`, targetCh, stableKey)
			if g, gerr := scanUpmonGroup(row); gerr == nil {
				existing = g
			}
		}
	}
	if existing == nil {
		if !rs.opts.Apply {
			return "inserted", 0, nil, nil
		}
		var id int64
		err := rs.withTx(ctx, func(tx *sql.Tx) error {
			if err := tx.QueryRowContext(ctx, `INSERT INTO upmon_groups
				(channel_id, remote_group_id, stable_key, name, description, pinned, pinned_source, raw_ratio,
				 raw_completion_ratio, effective_base_ratio, rate_source, rate_observed_at, first_seen_at, last_seen_at,
				 status, import_fingerprint, imported_at)
				VALUES ($1,$2,$3,$4,$5,FALSE,$6,$7,$8,$9,$10,$11,$12,$13,'active',$14,$15) RETURNING id`,
				targetCh, up.RemoteGroupID, stableKey, up.Name, up.Description, UpmonPinnedSourceNone,
				nullableDecimal(up.RawRatio), nullableDecimal(up.RawCompletionRatio), nullableDecimal(up.EffectiveBaseRatio),
				up.RateSource, up.ObservedAt, firstSeen, lastSeen, fp, rs.now).Scan(&id); err != nil {
				return err
			}
			return nil
		})
		return "inserted", id, nil, err
	}
	diffs = groupDiffs(existing, up)
	// A group that is re-observed in the source is alive: if an earlier run
	// flagged it missing / needs_review and nothing was edited locally, the
	// status must return to active. Without this the stale flag would be
	// permanent, because a re-observation usually changes nothing else and the
	// unchanged short-circuit below would skip the status repair forever.
	statusRepair := existing.Status != UpmonGroupStatusActive && existing.LocalModifiedAt == nil
	if len(diffs) == 0 && existing.ImportFingerprint == fp && !statusRepair {
		return "unchanged", existing.ID, nil, nil
	}
	if existing.LocalModifiedAt != nil {
		// Pinned/edited locally: never overwrite locally owned fields (pinned,
		// name, description, ratios); report the divergence.
		return "conflict", existing.ID, diffs, nil
	}
	if !rs.opts.Apply {
		return "updated", existing.ID, diffs, nil
	}
	if len(diffs) == 0 {
		// Repair-only: the source values already match, only the stale status
		// is cleared (status_reason reset, revision bumped).
		if err := rs.withTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE upmon_groups SET status='active', status_reason='',
				revision=revision+1, updated_at=NOW() WHERE id=$1 AND local_modified_at IS NULL`, existing.ID)
			return err
		}); err != nil {
			return "", existing.ID, nil, err
		}
		return "updated", existing.ID, nil, nil
	}
	if err := rs.withTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE upmon_groups SET
			name=$2, description=$3, raw_ratio=$4, raw_completion_ratio=$5, effective_base_ratio=$6,
			rate_source=$7, rate_observed_at=GREATEST(rate_observed_at, $8), first_seen_at=LEAST(first_seen_at, $9),
			last_seen_at=GREATEST(last_seen_at, $10), status='active', status_reason='',
			import_fingerprint=$11, imported_at=$12, revision=revision+1, updated_at=NOW()
			WHERE id=$1 AND local_modified_at IS NULL`,
			existing.ID, up.Name, up.Description, nullableDecimal(up.RawRatio), nullableDecimal(up.RawCompletionRatio),
			nullableDecimal(up.EffectiveBaseRatio), up.RateSource, up.ObservedAt, firstSeen, lastSeen, fp, rs.now)
		return err
	}); err != nil {
		return "", existing.ID, nil, err
	}
	return "updated", existing.ID, diffs, nil
}

func groupDiffs(existing *UpmonGroup, up UpmonGroupUpsert) []string {
	var diffs []string
	if existing.Name != up.Name {
		diffs = append(diffs, "name")
	}
	if existing.Description != up.Description {
		diffs = append(diffs, "description")
	}
	if !equalDecimalPtr(existing.RawRatio, up.RawRatio) {
		diffs = append(diffs, "raw_ratio")
	}
	if !equalDecimalPtr(existing.RawCompletionRatio, up.RawCompletionRatio) {
		diffs = append(diffs, "raw_completion_ratio")
	}
	if !equalDecimalPtr(existing.EffectiveBaseRatio, up.EffectiveBaseRatio) {
		diffs = append(diffs, "effective_base_ratio")
	}
	if existing.RateSource != up.RateSource {
		diffs = append(diffs, "rate_source")
	}
	return diffs
}

func (rs *importRunState) channelForSource(ctx context.Context, sourceChID int64) (int64, bool) {
	if id, ok := rs.channelBySrc[sourceChID]; ok && id > 0 {
		return id, true
	}
	if !rs.opts.Apply && rs.plannedChannels[sourceChID] {
		return 0, true
	}
	if !rs.opts.Apply {
		// Dry-run can only resolve channels that already exist in target.
		var id int64
		if err := rs.repo.db.QueryRowContext(ctx, `SELECT id FROM upmon_channels WHERE source_system=$1 AND source_id=$2`,
			upmonImportSourceSystem, fmt.Sprint(sourceChID)).Scan(&id); err == nil {
			rs.channelBySrc[sourceChID] = id
			return id, true
		}
		return 0, false
	}
	var id int64
	if err := rs.repo.db.QueryRowContext(ctx, `SELECT id FROM upmon_channels WHERE source_system=$1 AND source_id=$2`,
		upmonImportSourceSystem, fmt.Sprint(sourceChID)).Scan(&id); err == nil {
		rs.channelBySrc[sourceChID] = id
		return id, true
	}
	return 0, false
}

// ---------------------------------------------------------------------------
// rate_change_logs -> upmon_events
// ---------------------------------------------------------------------------

func (rs *importRunState) processRateChangeLogs(ctx context.Context) error {
	rows, err := rs.src.db.QueryContext(ctx, `SELECT id, channel_id, model_name, old_ratio, new_ratio,
		old_completion_ratio, new_completion_ratio, changed_at FROM rate_change_logs ORDER BY id ASC`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id, chID int64
		var modelName, changedRaw string
		var oldRatio, newRatio, oldComp, newComp sql.NullFloat64
		if err := rows.Scan(&id, &chID, &modelName, &oldRatio, &newRatio, &oldComp, &newComp, &changedRaw); err != nil {
			return err
		}
		if floor := rs.resumeFloor(upmonSrcRateChanges); floor > 0 && id <= floor {
			continue
		}
		if err := rs.budgetTick(); err != nil {
			return err
		}
		targetCh, ok := rs.channelForSource(ctx, chID)
		if !ok {
			if err := rs.recordLedger(ctx, upmonSrcRateChanges, id, fmt.Sprintf("rate_change:%d", id), "", "", "skipped", "source channel not imported"); err != nil {
				return err
			}
			continue
		}
		changedAt, err := parseSourceTime(changedRaw, rs.loc)
		if err != nil {
			return err
		}
		payload := map[string]any{
			"model_name": modelName, "old_ratio": decAny(parseSourceNullFloat(oldRatio)),
			"new_ratio":                 decAny(parseSourceNullFloat(newRatio)),
			"old_completion_ratio":      decAny(parseSourceNullFloat(oldComp)),
			"new_completion_ratio":      decAny(parseSourceNullFloat(newComp)),
			"source_rate_change_log_id": id,
		}
		in := UpmonEventInput{
			ChannelID: targetCh, DedupKey: fmt.Sprintf("rate_change_log:%d", id), EventType: "rate_changed",
			SourceKey:  fmt.Sprintf("channel:%d:model:%s:at:%s", chID, modelName, changedRaw),
			OccurredAt: derefTime(changedAt, rs.now), Summary: fmt.Sprintf("rate changed for %s", modelName),
			Payload: payload, Severity: "warning", Source: upmonImportSourceSystem,
			SourceTable: upmonSrcRateChanges, SourceRowID: &id,
		}
		if err := rs.importEvent(ctx, upmonSrcRateChanges, id, in); err != nil {
			return err
		}
		if err := rs.updateCheckpoint(ctx, upmonSrcRateChanges, id); err != nil {
			return err
		}
	}
	return rows.Err()
}

func decAny(d *decimal.Decimal) any {
	if d == nil {
		return nil
	}
	f, _ := d.Float64()
	return f
}

func derefTime(t *time.Time, fallback time.Time) time.Time {
	if t == nil {
		return fallback
	}
	return *t
}

func (rs *importRunState) importEvent(ctx context.Context, table string, sourceRowID int64, in UpmonEventInput) error {
	if !rs.opts.Apply {
		// Read-only dedup check.
		var existingID int64
		err := rs.repo.db.QueryRowContext(ctx, `SELECT id FROM upmon_events WHERE channel_id=$1 AND dedup_key=$2`, in.ChannelID, in.DedupKey).Scan(&existingID)
		if err == nil {
			return rs.recordLedger(ctx, table, sourceRowID, in.DedupKey, "upmon_events", fmt.Sprint(existingID), "unchanged", "")
		}
		return rs.recordLedger(ctx, table, sourceRowID, in.DedupKey, "upmon_events", "", "inserted", "")
	}
	id, inserted, err := rs.repo.UpsertEvent(ctx, in)
	if err != nil {
		return err
	}
	outcome := "unchanged"
	if inserted {
		outcome = "inserted"
	}
	return rs.recordLedger(ctx, table, sourceRowID, in.DedupKey, "upmon_events", fmt.Sprint(id), outcome, "")
}

// ---------------------------------------------------------------------------
// balance_snapshots / cost_snapshots -> upmon_samples
// ---------------------------------------------------------------------------

func (rs *importRunState) processBalanceSnapshots(ctx context.Context) error {
	rows, err := rs.src.db.QueryContext(ctx, `SELECT id, channel_id, balance, sampled_at FROM balance_snapshots ORDER BY id ASC`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id, chID int64
		var bal sql.NullFloat64
		var sampledRaw string
		if err := rows.Scan(&id, &chID, &bal, &sampledRaw); err != nil {
			return err
		}
		if channel := rs.summaryBySource[chID]; channel != nil {
			channel.BalanceRows++
		}
		if floor := rs.resumeFloor(upmonSrcBalance); floor > 0 && id <= floor {
			continue
		}
		if err := rs.budgetTick(); err != nil {
			return err
		}
		targetCh, ok := rs.channelForSource(ctx, chID)
		if !ok {
			if err := rs.recordLedger(ctx, upmonSrcBalance, id, fmt.Sprintf("balance_snapshot:%d", id), "", "", "skipped", "source channel not imported"); err != nil {
				return err
			}
			continue
		}
		sampledAt, err := parseSourceTime(sampledRaw, rs.loc)
		if err != nil {
			return err
		}
		balDec := parseSourceNullFloat(bal)
		in := UpmonSampleInput{
			ChannelID: targetCh, SampleKey: fmt.Sprintf("balance_snapshot:%d", id), Kind: "balance",
			// The source stores only the display value already divided by the
			// recharge multiplier; the raw amount and its unit are unknown here,
			// so they stay NULL instead of echoing the normalized value.
			SampledAt: derefTime(sampledAt, rs.now), BalanceNormalized: balDec, NormalizedCurrency: "",
			SourceTable: upmonSrcBalance, SourceRowID: &id,
		}
		if err := rs.recordSampleAndLedger(ctx, upmonSrcBalance, id, in); err != nil {
			return err
		}
		if err := rs.updateCheckpoint(ctx, upmonSrcBalance, id); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (rs *importRunState) processCostSnapshots(ctx context.Context) error {
	rows, err := rs.src.db.QueryContext(ctx, `SELECT id, channel_id, today_cost, sampled_at FROM cost_snapshots ORDER BY id ASC`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id, chID int64
		var cost sql.NullFloat64
		var sampledRaw string
		if err := rows.Scan(&id, &chID, &cost, &sampledRaw); err != nil {
			return err
		}
		if channel := rs.summaryBySource[chID]; channel != nil {
			channel.CostRows++
		}
		if floor := rs.resumeFloor(upmonSrcCost); floor > 0 && id <= floor {
			continue
		}
		if err := rs.budgetTick(); err != nil {
			return err
		}
		targetCh, ok := rs.channelForSource(ctx, chID)
		if !ok {
			if err := rs.recordLedger(ctx, upmonSrcCost, id, fmt.Sprintf("cost_snapshot:%d", id), "", "", "skipped", "source channel not imported"); err != nil {
				return err
			}
			continue
		}
		sampledAt, err := parseSourceTime(sampledRaw, rs.loc)
		if err != nil {
			return err
		}
		costDec := parseSourceNullFloat(cost)
		in := UpmonSampleInput{
			ChannelID: targetCh, SampleKey: fmt.Sprintf("cost_snapshot:%d", id), Kind: "cost",
			// Same for today's cumulative cost: only the display value is known.
			SampledAt: derefTime(sampledAt, rs.now), TodayCostNormalized: costDec, NormalizedCurrency: "",
			SourceTable: upmonSrcCost, SourceRowID: &id,
		}
		if err := rs.recordSampleAndLedger(ctx, upmonSrcCost, id, in); err != nil {
			return err
		}
		if err := rs.updateCheckpoint(ctx, upmonSrcCost, id); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (rs *importRunState) recordSampleAndLedger(ctx context.Context, table string, sourceRowID int64, in UpmonSampleInput) error {
	if !rs.opts.Apply {
		// Dry-run read-only dedup check.
		var existing int
		err := rs.repo.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM upmon_samples WHERE sample_key=$1`, in.SampleKey).Scan(&existing)
		if err == nil && existing > 0 {
			return rs.recordLedger(ctx, table, sourceRowID, in.SampleKey, "upmon_samples", in.SampleKey, "unchanged", "")
		}
		return rs.recordLedger(ctx, table, sourceRowID, in.SampleKey, "upmon_samples", "", "inserted", "")
	}
	inserted, err := rs.repo.RecordSample(ctx, in)
	if err != nil {
		return err
	}
	outcome := "unchanged"
	if inserted {
		outcome = "inserted"
	}
	return rs.recordLedger(ctx, table, sourceRowID, in.SampleKey, "upmon_samples", in.SampleKey, outcome, "")
}

// ---------------------------------------------------------------------------
// upstream_announcements -> upmon_events
// ---------------------------------------------------------------------------

func (rs *importRunState) processAnnouncements(ctx context.Context) error {
	rows, err := rs.src.db.QueryContext(ctx, `SELECT id, channel_id, source_key, title, content, type, link,
		published_at, source_updated_at, first_seen_at FROM upstream_announcements ORDER BY id ASC`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id, chID int64
		var sourceKey, title, content, typ, link, firstSeenRaw string
		var pubRaw, srcUpdRaw sql.NullString
		if err := rows.Scan(&id, &chID, &sourceKey, &title, &content, &typ, &link, &pubRaw, &srcUpdRaw, &firstSeenRaw); err != nil {
			return err
		}
		if floor := rs.resumeFloor(upmonSrcAnnouncements); floor > 0 && id <= floor {
			continue
		}
		if err := rs.budgetTick(); err != nil {
			return err
		}
		targetCh, ok := rs.channelForSource(ctx, chID)
		if !ok {
			if err := rs.recordLedger(ctx, upmonSrcAnnouncements, id, fmt.Sprintf("announcement:%d", id), "", "", "skipped", "source channel not imported"); err != nil {
				return err
			}
			continue
		}
		pubAt, err := parseSourceTime(pubRaw.String, rs.loc)
		if err != nil {
			return err
		}
		srcUpd, err := parseSourceTime(srcUpdRaw.String, rs.loc)
		if err != nil {
			return err
		}
		firstSeen, err := parseSourceTime(firstSeenRaw, rs.loc)
		if err != nil {
			return err
		}
		occurred := pubAt
		if occurred == nil {
			occurred = firstSeen
		}
		payload := map[string]any{
			"source_key": sourceKey, "title": title, "content": content, "type": typ, "link": link,
			"published_at": fmtTimeAny(pubAt), "source_updated_at": fmtTimeAny(srcUpd), "source_announcement_id": id,
		}
		in := UpmonEventInput{
			ChannelID: targetCh, DedupKey: "announcement:" + sourceKey, EventType: "announcement",
			SourceKey: sourceKey, OccurredAt: derefTime(occurred, rs.now),
			Summary: title, Payload: payload, Severity: "info", Source: upmonImportSourceSystem,
			SourceTable: upmonSrcAnnouncements, SourceRowID: &id,
		}
		if err := rs.importEvent(ctx, upmonSrcAnnouncements, id, in); err != nil {
			return err
		}
		if err := rs.updateCheckpoint(ctx, upmonSrcAnnouncements, id); err != nil {
			return err
		}
	}
	return rows.Err()
}

func fmtTimeAny(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// ---------------------------------------------------------------------------
// notification_channels -> merged email rules (Telegram/others unmapped)
// ---------------------------------------------------------------------------

func (rs *importRunState) processNotificationChannels(ctx context.Context) error {
	rows, err := rs.src.db.QueryContext(ctx, `SELECT id, name, type, config_cipher, subscriptions, enabled, proxy_enabled FROM notification_channels ORDER BY id ASC`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var emails []upmonImportEmailRow
	for rows.Next() {
		var id int64
		var name, typ, cfgCipher, subs string
		var enabled, proxy sql.NullInt64
		if err := rows.Scan(&id, &name, &typ, &cfgCipher, &subs, &enabled, &proxy); err != nil {
			return err
		}
		enabledB := sqliteBool(enabled)
		_ = proxy
		if floor := rs.resumeFloor(upmonSrcNotifyChans); floor > 0 && id <= floor {
			if typ == "email" && enabledB {
				emails = append(emails, upmonImportEmailRow{id: id, name: name, config: cfgCipher, subs: subs, enabled: enabledB})
			}
			continue
		}
		if typ != "email" || !enabledB {
			reason := "notification driver is not migrated (GloryCode keeps only SMTP mail)"
			if typ == "email" && !enabledB {
				reason = "source email channel is disabled; not imported"
			}
			if !rs.opts.Apply {
				if err := rs.recordLedger(ctx, upmonSrcNotifyChans, id, fmt.Sprintf("notify_channel:%d", id), "", "", "unmapped", reason); err != nil {
					return err
				}
			} else {
				if err := rs.recordLedger(ctx, upmonSrcNotifyChans, id, fmt.Sprintf("notify_channel:%d", id), "", "", "unmapped", reason); err != nil {
					return err
				}
			}
			if err := rs.updateCheckpoint(ctx, upmonSrcNotifyChans, id); err != nil {
				return err
			}
			continue
		}
		if err := rs.budgetTick(); err != nil {
			return err
		}
		emails = append(emails, upmonImportEmailRow{id: id, name: name, config: cfgCipher, subs: subs, enabled: enabledB})
		if err := rs.updateCheckpoint(ctx, upmonSrcNotifyChans, id); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rs.pendingEmailRows = emails
	if !rs.opts.Apply {
		// Dry-run: a source email channel is planned as merged into one rule.
		for _, e := range emails {
			if err := rs.recordLedger(ctx, upmonSrcNotifyChans, e.id, fmt.Sprintf("notify_channel:%d", e.id), "upmon_email_rules", "", "inserted", "merged into upstream-monitor email rules"); err != nil {
				return err
			}
		}
		// Existing local notification emails also count towards the merge.
		local, err := rs.loadLocalNotifyEmails(ctx)
		if err != nil {
			return err
		}
		if len(local) > 0 {
			rs.report.DeployDiffs = append(rs.report.DeployDiffs, fmt.Sprintf("existing GloryCode account_quota_notify_emails has %d recipient(s); merged into the upstream-monitor email rule", len(local)))
		}
	}
	return nil
}

// mergeExistingNotificationEmails merges source email notification channels
// (recipients + subscriptions) with the existing GloryCode notification
// recipients into a single email rule; never duplicates on re-run.
func (rs *importRunState) mergeExistingNotificationEmails(ctx context.Context) error {
	local, err := rs.loadLocalNotifyEmails(ctx)
	if err != nil {
		return err
	}
	rows := rs.pendingEmailRows
	if len(rows) == 0 && len(local) == 0 {
		return nil
	}
	if len(rows) == 0 {
		// local only -> keep as merged_existing rule with source glorycode_existing
		in := UpmonEmailRuleInput{
			Name: "upstream-monitor merged email (existing GloryCode recipients)", Recipients: local,
			Mode: "all", Enabled: true, MergedExisting: true, Source: "glorycode_existing",
			SourceKey: "account_quota_notify_emails",
		}
		rule, err := rs.upsertSourceEmailRule(ctx, in)
		if err != nil {
			return err
		}
		rs.report.TargetRows["upmon_email_rules_merged"]++
		_ = rule
		return nil
	}
	recipients := append([]string{}, local...)
	var events []string
	eventsEmpty := false
	groups := []string{}
	groupMode := true
	var channelIDs []int64
	name := ""
	for _, e := range rows {
		if name == "" {
			name = e.name
		}
		var cfg map[string]any
		if e.config != "" && rs.opts.SourceAppSecret != "" {
			if plain, decErr := decryptUpstreamOpsCipher(rs.opts.SourceAppSecret, e.config); decErr == nil {
				_ = json.Unmarshal([]byte(plain), &cfg)
			}
		}
		var to []string
		if cfg != nil {
			switch tv := cfg["to"].(type) {
			case []any:
				for _, t := range tv {
					if s, ok := t.(string); ok && strings.TrimSpace(s) != "" {
						to = append(to, strings.TrimSpace(s))
					}
				}
			case string:
				if strings.TrimSpace(tv) != "" {
					to = append(to, strings.TrimSpace(tv))
				}
			}
		}
		if len(to) == 0 {
			// Cannot decrypt or no recipients: record needs_reauth instead of guessing.
			if err := rs.recordLedger(ctx, upmonSrcNotifyChans, e.id, fmt.Sprintf("notify_channel:%d", e.id), "upmon_email_rules", "", "needs_reauth", "source email config could not be decrypted (no APP_SECRET) or has no recipients"); err != nil {
				return err
			}
			continue
		}
		recipients = append(recipients, to...)
		var subs []map[string]any
		if strings.TrimSpace(e.subs) != "" && e.subs != "[]" && e.subs != "null" {
			_ = json.Unmarshal([]byte(e.subs), &subs)
		}
		if len(subs) == 0 {
			eventsEmpty = true
		}
		for _, sub := range subs {
			subEvents := toStringSlice(sub["events"])
			if len(subEvents) == 0 {
				eventsEmpty = true
			} else {
				events = append(events, subEvents...)
			}
			mode, _ := sub["mode"].(string)
			subGroups := toStringSlice(sub["groups"])
			if mode == "groups" && len(subGroups) > 0 {
				groups = append(groups, subGroups...)
			} else {
				groupMode = false
			}
			subChans := toInt64Slice(sub["channel_ids"])
			if len(subChans) == 0 {
				if one := toInt64Slice(sub["channel_id"]); len(one) > 0 {
					subChans = one
				}
			}
			for _, sc := range subChans {
				if target, ok := rs.channelForSource(ctx, sc); ok {
					channelIDs = append(channelIDs, target)
				}
			}
		}
	}
	if len(recipients) == 0 {
		return nil
	}
	events = dedupeStrings(events)
	if eventsEmpty {
		events = []string{}
	}
	mode := "all"
	if groupMode && len(groups) > 0 && len(rows) > 0 {
		mode = "groups"
	}
	in := UpmonEmailRuleInput{
		Name: name + " (merged)", Recipients: dedupeStrings(recipients), Mode: mode,
		Groups: dedupeStrings(groups), Events: events, Enabled: true,
		MergedExisting: len(local) > 0, Source: "upstream_ops", SourceKey: "merged_email_subscriptions",
		ChannelIDs: dedupeInt64(channelIDs),
	}
	rule, err := rs.upsertSourceEmailRule(ctx, in)
	if err != nil {
		return err
	}
	for _, e := range rows {
		if err := rs.recordLedger(ctx, upmonSrcNotifyChans, e.id, fmt.Sprintf("notify_channel:%d", e.id), "upmon_email_rules", fmt.Sprint(rule.ID), "inserted", "merged into email rule"); err != nil {
			return err
		}
	}
	rs.report.TargetRows["upmon_email_rules_merged"]++
	return nil
}

func toStringSlice(v any) []string {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := []string{}
	for _, e := range arr {
		if s, ok := e.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, strings.TrimSpace(s))
		}
	}
	return out
}

func toInt64Slice(v any) []int64 {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := []int64{}
	for _, e := range arr {
		switch t := e.(type) {
		case float64:
			out = append(out, int64(t))
		case int64:
			out = append(out, t)
		}
	}
	return out
}

func dedupeInt64(in []int64) []int64 {
	out := []int64{}
	seen := map[int64]struct{}{}
	for _, v := range in {
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

// loadLocalNotifyEmails reads the existing GloryCode notification recipient
// list (settings key account_quota_notify_emails), accepting both JSON formats.
func (rs *importRunState) loadLocalNotifyEmails(ctx context.Context) ([]string, error) {
	var raw string
	err := rs.repo.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key='account_quota_notify_emails'`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[]" {
		return nil, nil
	}
	var objects []struct {
		Email    string `json:"email"`
		Disabled bool   `json:"disabled"`
	}
	if err := json.Unmarshal([]byte(raw), &objects); err == nil && len(objects) > 0 && !strings.HasPrefix(strings.TrimSpace(raw), "[\"") {
		out := []string{}
		for _, o := range objects {
			if !o.Disabled && strings.TrimSpace(o.Email) != "" {
				out = append(out, strings.TrimSpace(o.Email))
			}
		}
		return dedupeStrings(out), nil
	}
	var plain []string
	if err := json.Unmarshal([]byte(raw), &plain); err == nil {
		return dedupeStrings(plain), nil
	}
	return nil, nil
}

func (rs *importRunState) upsertSourceEmailRule(ctx context.Context, in UpmonEmailRuleInput) (*UpmonEmailRule, error) {
	if in.SourceKey != "" {
		var existingID int64
		var localModified bool
		err := rs.repo.db.QueryRowContext(ctx, `SELECT id, local_modified_at IS NOT NULL FROM upmon_email_rules WHERE source=$1 AND source_key=$2`, in.Source, in.SourceKey).Scan(&existingID, &localModified)
		if err == nil {
			if localModified {
				rs.report.Conflicts = append(rs.report.Conflicts, UpmonImportConflict{
					SourceTable: upmonSrcNotifyChans, SourceID: in.SourceKey,
					TargetTable: "upmon_email_rules", TargetID: fmt.Sprint(existingID), Field: "merged",
					Detail: "target email rule edited locally; source kept out",
				})
				return rs.repo.getEmailRule(ctx, existingID)
			}
			cur, err := rs.repo.getEmailRule(ctx, existingID)
			if err != nil {
				return nil, err
			}
			if equalStrings(cur.Recipients, in.Recipients) && equalStrings(cur.Events, in.Events) &&
				equalStrings(cur.Groups, in.Groups) && cur.Mode == in.Mode && cur.Enabled == in.Enabled &&
				len(cur.ChannelIDs) == len(in.ChannelIDs) {
				return cur, nil
			}
			recips := in.Recipients
			events := in.Events
			groups := in.Groups
			mode := in.Mode
			enabled := in.Enabled
			chans := in.ChannelIDs
			return rs.repo.UpdateEmailRule(ctx, existingID, cur.Revision, UpmonEmailRulePatch{
				Recipients: &recips, Mode: &mode, Groups: &groups, Events: &events, Enabled: &enabled, ChannelIDs: &chans,
			})
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	return rs.repo.CreateEmailRule(ctx, in)
}

// ---------------------------------------------------------------------------
// excluded tables (aggregate ledger entry, no per-row copy)
// ---------------------------------------------------------------------------

func (rs *importRunState) processExcludedTables(ctx context.Context) error {
	for _, ex := range upmonExcludedTables {
		exists, err := rs.src.tableExists(ctx, ex.name)
		if err != nil {
			return err
		}
		if !exists {
			continue
		}
		n, err := rs.src.scalarInt(ctx, `SELECT COUNT(*) FROM `+ex.name)
		if err != nil {
			return err
		}
		if n == 0 {
			continue
		}
		rs.report.Unmapped = append(rs.report.Unmapped, UpmonImportUnmapped{SourceTable: ex.name, Rows: n, Reason: ex.reason})
		if rs.opts.Apply {
			if _, err := rs.repo.db.ExecContext(ctx, `INSERT INTO upmon_import_map
				(batch_id, source_table, source_rowid, source_key, target_table, target_id, outcome, note)
				VALUES ($1,$2,-1,$2,'','','unmapped',$3)
				ON CONFLICT (batch_id, source_table, source_rowid) DO UPDATE SET outcome='unmapped', note=EXCLUDED.note`,
				rs.batchID, ex.name, ex.reason); err != nil {
				return err
			}
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// daily derivation (apply mode)
// ---------------------------------------------------------------------------

type upmonDayKey struct {
	channelID int64
	day       string
}

// deriveDaily builds channel-level daily rows from imported snapshots:
//   - final_value = last valid today_cost sample of the business day (never
//     the sum of several samples), closing_balance = last balance of the day
//   - days without samples produce no row (history gaps are not manufactured)
//   - completeness: 'partial' for the last data day, 'complete' for earlier
//     closed days that had a sample
func (rs *importRunState) deriveDaily(ctx context.Context) error {
	loc := rs.loc
	type dayAgg struct {
		lastCostVal    *decimal.Decimal
		lastCostAt     time.Time
		lastCostRow    int64
		lastBalanceVal *decimal.Decimal
		lastBalanceAt  time.Time
		lastBalanceRow int64
		hasCost        bool
		hasBalance     bool
	}
	aggs := map[upmonDayKey]*dayAgg{}
	maxCostDay := ""
	maxBalDay := ""

	// Cost snapshots.
	rows, err := rs.src.db.QueryContext(ctx, `SELECT id, channel_id, today_cost, sampled_at FROM cost_snapshots`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id, chID int64
		var cost sql.NullFloat64
		var raw string
		if err := rows.Scan(&id, &chID, &cost, &raw); err != nil {
			_ = rows.Close()
			return err
		}
		t, err := parseSourceTime(raw, loc)
		if err != nil {
			_ = rows.Close()
			return err
		}
		if t == nil {
			continue
		}
		targetCh, ok := rs.channelForSource(ctx, chID)
		if !ok {
			continue
		}
		day := t.In(loc).Format("2006-01-02")
		k := upmonDayKey{channelID: targetCh, day: day}
		a := aggs[k]
		if a == nil {
			a = &dayAgg{}
			aggs[k] = a
		}
		if !a.hasCost || t.After(a.lastCostAt) || (t.Equal(a.lastCostAt) && id > a.lastCostRow) {
			a.hasCost = true
			a.lastCostAt = *t
			a.lastCostRow = id
			a.lastCostVal = parseSourceNullFloat(cost)
		}
		if day > maxCostDay {
			maxCostDay = day
		}
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	// Balance snapshots (for closing balance of the same day).
	rows, err = rs.src.db.QueryContext(ctx, `SELECT id, channel_id, balance, sampled_at FROM balance_snapshots`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id, chID int64
		var bal sql.NullFloat64
		var raw string
		if err := rows.Scan(&id, &chID, &bal, &raw); err != nil {
			_ = rows.Close()
			return err
		}
		t, err := parseSourceTime(raw, loc)
		if err != nil {
			_ = rows.Close()
			return err
		}
		if t == nil {
			continue
		}
		targetCh, ok := rs.channelForSource(ctx, chID)
		if !ok {
			continue
		}
		day := t.In(loc).Format("2006-01-02")
		k := upmonDayKey{channelID: targetCh, day: day}
		a := aggs[k]
		if a == nil {
			a = &dayAgg{}
			aggs[k] = a
		}
		if !a.hasBalance || t.After(a.lastBalanceAt) || (t.Equal(a.lastBalanceAt) && id > a.lastBalanceRow) {
			a.hasBalance = true
			a.lastBalanceAt = *t
			a.lastBalanceRow = id
			a.lastBalanceVal = parseSourceNullFloat(bal)
		}
		if day > maxBalDay {
			maxBalDay = day
		}
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	keys := make([]upmonDayKey, 0, len(aggs))
	for k := range aggs {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].day != keys[j].day {
			return keys[i].day < keys[j].day
		}
		return keys[i].channelID < keys[j].channelID
	})
	for _, k := range keys {
		a := aggs[k]
		if !a.hasCost && !a.hasBalance {
			continue
		}
		final := a.lastCostVal
		latest := a.lastCostVal
		closing := a.lastBalanceVal
		comp := UpmonDailyCompletenessPartial
		observed := a.lastCostAt
		if a.hasBalance && (observed.IsZero() || a.lastBalanceAt.After(observed)) {
			observed = a.lastBalanceAt
		}
		if k.day < maxCostDay && a.hasCost {
			comp = UpmonDailyCompletenessComplete
		}
		if !a.hasCost {
			comp = UpmonDailyCompletenessPartial
		}
		in := UpmonDailyInput{
			ChannelID: k.channelID, BusinessDay: k.day, Timezone: "Asia/Shanghai", Currency: "",
			LatestValue: latest, FinalValue: final, ClosingBalance: closing,
			Completeness: comp, NullReason: dailyNullReason(a.hasCost, a.hasBalance),
			ObservedThrough: &observed, Source: "upstream_ops_snapshots",
		}
		if err := rs.withTx(ctx, func(tx *sql.Tx) error {
			_, err := rs.repo.withDB(tx).recordDaily(ctx, in)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

func dailyNullReason(hasCost, hasBalance bool) string {
	switch {
	case !hasCost && hasBalance:
		return "no cost snapshot for the day; closing balance only"
	case hasCost && !hasBalance:
		return "no balance snapshot for the day"
	default:
		return ""
	}
}

// ---------------------------------------------------------------------------
// report finalization
// ---------------------------------------------------------------------------

// A PostgreSQL diagnostic can contain row data or trigger arguments. Keep the
// stable SQLSTATE with the batch and leave arbitrary diagnostic text out.
func upmonImportFailureReason(err error) string {
	if errors.Is(err, context.Canceled) {
		return "apply canceled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "apply deadline exceeded"
	}
	var pgErr interface{ SQLState() string }
	if errors.As(err, &pgErr) {
		return "apply database error (SQLSTATE " + pgErr.SQLState() + ")"
	}
	return "apply interrupted"
}

func (rs *importRunState) finishBatch(ctx context.Context, runErr error) error {
	status := "completed"
	errText := ""
	if runErr != nil {
		status = "failed"
		errText = upmonImportFailureReason(runErr)
	}
	report, err := json.Marshal(rs.report)
	if err != nil {
		return fmt.Errorf("upmon import: marshal batch report: %w", err)
	}
	result, err := rs.repo.db.ExecContext(ctx, `UPDATE upmon_import_batches
		SET status=$2, error_text=$3, report=$4::jsonb,
			finished_at=CASE WHEN $2='completed' THEN NOW() ELSE NULL END, updated_at=NOW()
		WHERE id=$1 AND status='applying'`, rs.batchID, status, errText, string(report))
	if err != nil {
		return fmt.Errorf("upmon import: finalize batch %d: %w", rs.batchID, err)
	}
	if n, err := result.RowsAffected(); err != nil {
		return fmt.Errorf("upmon import: verify batch %d finalization: %w", rs.batchID, err)
	} else if n != 1 && runErr == nil {
		return fmt.Errorf("upmon import: batch %d is no longer applying", rs.batchID)
	}
	return nil
}

func (rs *importRunState) finalizeDryRunReport() {
	// Source totals straight from SQLite; target totals only from committed
	// imported rows; dry-run does not plan amount changes.
	rs.fillSourceTotals(context.Background())
	rs.fillTargetCounts(context.Background())
	complete, missing := rs.checkDryRunLedger(context.Background())
	rs.report.LedgerComplete = complete
	rs.report.LedgerMissing = missing
}

func (rs *importRunState) finalizeApplyReport(ctx context.Context) {
	rs.fillSourceTotals(ctx)
	rs.fillTargetCounts(ctx)
	complete, missing := rs.checkApplyLedger(ctx)
	rs.report.LedgerComplete = complete
	rs.report.LedgerMissing = missing

}

func (rs *importRunState) fillSourceTotals(ctx context.Context) {
	if ok, _ := rs.src.tableExists(ctx, upmonSrcBalance); ok {
		n, _ := rs.src.scalarInt(ctx, `SELECT COUNT(*) FROM balance_snapshots`)
		rs.report.SourceTotals["balance_snapshots.count"] = fmt.Sprint(n)
		if d, err := rs.src.scalarDecimal(ctx, `SELECT SUM(balance) FROM balance_snapshots`); err == nil {
			rs.report.SourceTotals["balance_snapshots.sum"] = srcDecString(d)
		}
	}
	if ok, _ := rs.src.tableExists(ctx, upmonSrcCost); ok {
		n, _ := rs.src.scalarInt(ctx, `SELECT COUNT(*) FROM cost_snapshots`)
		rs.report.SourceTotals["cost_snapshots.count"] = fmt.Sprint(n)
		if d, err := rs.src.scalarDecimal(ctx, `SELECT SUM(today_cost) FROM cost_snapshots`); err == nil {
			rs.report.SourceTotals["cost_snapshots.sum"] = srcDecString(d)
		}
	}
	for _, tbl := range []string{upmonSrcChannels, upmonSrcRateSnapshots, upmonSrcRateChanges, upmonSrcAnnouncements} {
		if ok, _ := rs.src.tableExists(ctx, tbl); ok {
			n, _ := rs.src.scalarInt(ctx, `SELECT COUNT(*) FROM `+tbl)
			rs.report.SourceTotals[tbl+".count"] = fmt.Sprint(n)
		}
	}
	// Snapshots without channel rows cannot exist in production schema, but
	// record orphan counts explicitly (never silently dropped).
	for _, tbl := range []string{upmonSrcRateSnapshots, upmonSrcRateChanges, upmonSrcBalance, upmonSrcCost, upmonSrcAnnouncements} {
		if ok, _ := rs.src.tableExists(ctx, tbl); ok {
			n, _ := rs.src.scalarInt(ctx, `SELECT COUNT(*) FROM `+tbl+` WHERE channel_id NOT IN (SELECT id FROM channels)`)
			if n > 0 {
				rs.report.SourceTotals[tbl+".orphan_rows_without_channel"] = fmt.Sprint(n)
			}
		}
	}
}

func srcDecString(d *decimal.Decimal) string {
	if d == nil {
		return ""
	}
	return d.String()
}

func (rs *importRunState) fillTargetCounts(ctx context.Context) {
	db := rs.repo.db
	counts := map[string]string{
		"upmon_channels":            `SELECT COUNT(*) FROM upmon_channels WHERE source_system='upstream_ops'`,
		"upmon_credentials":         `SELECT COUNT(*) FROM upmon_credentials`,
		"upmon_groups":              `SELECT COUNT(*) FROM upmon_groups`,
		"upmon_samples_balance":     `SELECT COUNT(*) FROM upmon_samples WHERE source_table='balance_snapshots'`,
		"upmon_samples_cost":        `SELECT COUNT(*) FROM upmon_samples WHERE source_table='cost_snapshots'`,
		"upmon_daily":               `SELECT COUNT(*) FROM upmon_daily WHERE source='upstream_ops_snapshots'`,
		"upmon_events_rate_change":  `SELECT COUNT(*) FROM upmon_events WHERE source_table='rate_change_logs'`,
		"upmon_events_announcement": `SELECT COUNT(*) FROM upmon_events WHERE source_table='upstream_announcements'`,
		"upmon_email_rules":         `SELECT COUNT(*) FROM upmon_email_rules WHERE source IN ('upstream_ops','glorycode_existing')`,
	}
	for k, q := range counts {
		var n int64
		if err := db.QueryRowContext(ctx, q).Scan(&n); err == nil {
			rs.report.TargetRows[k] = n
		}
	}
	var balCount, costCount int64
	var balSum, costSum decimal.NullDecimal
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*), SUM(balance_normalized) FROM upmon_samples WHERE source_table='balance_snapshots'`).Scan(&balCount, &balSum); err == nil {
		rs.report.TargetTotals["balance_snapshots.count"] = fmt.Sprint(balCount)
		if balSum.Valid {
			rs.report.TargetTotals["balance_snapshots.sum"] = balSum.Decimal.String()
		}
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*), SUM(today_cost_normalized) FROM upmon_samples WHERE source_table='cost_snapshots'`).Scan(&costCount, &costSum); err == nil {
		rs.report.TargetTotals["cost_snapshots.count"] = fmt.Sprint(costCount)
		if costSum.Valid {
			rs.report.TargetTotals["cost_snapshots.sum"] = costSum.Decimal.String()
		}
	}
	// Dry-run never writes: report current target state as-is; cost totals
	// are already filled above.
}

// checkApplyLedger verifies that every source rowid in per-row enumerated
// tables has a ledger entry across all apply batches, using a temp table
// anti-join (exact, not sampled).
func (rs *importRunState) checkApplyLedger(ctx context.Context) (bool, []string) {
	missing := []string{}
	for _, tbl := range []string{upmonSrcChannels, upmonSrcRateSnapshots, upmonSrcRateChanges, upmonSrcBalance, upmonSrcCost, upmonSrcAnnouncements} {
		if ok, _ := rs.src.tableExists(ctx, tbl); !ok {
			continue
		}
		// Non-transactional connection: fall back to direct insert/delete.
		_, _ = rs.repo.db.ExecContext(ctx, `CREATE TEMP TABLE IF NOT EXISTS upmon_src_ids (table_name TEXT, rowid BIGINT) ON COMMIT DELETE ROWS`)
		if _, err := rs.repo.db.ExecContext(ctx, `DELETE FROM upmon_src_ids WHERE table_name=$1`, tbl); err != nil {
			return false, append(missing, "temp table unavailable")
		}
		// Stream source rowids into the temp table in batches.
		rows, err := rs.src.db.QueryContext(ctx, `SELECT id FROM `+tbl+` ORDER BY id ASC`)
		if err != nil {
			return false, append(missing, "source read failed for "+tbl)
		}
		var batch []int64
		flush := func() error {
			if len(batch) == 0 {
				return nil
			}
			tx, err := upmonBeginTx(ctx, rs.repo.db)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback() }()
			if _, err := tx.ExecContext(ctx, `DELETE FROM upmon_src_ids WHERE table_name=$1`, tbl); err != nil {
				return err
			}
			vals := make([]string, 0, len(batch))
			args := make([]any, 0, len(batch)+1)
			args = append(args, tbl)
			for i, id := range batch {
				vals = append(vals, fmt.Sprintf("($1,$%d)", i+2))
				args = append(args, id)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO upmon_src_ids (table_name, rowid) VALUES `+strings.Join(vals, ","), args...); err != nil {
				return err
			}
			var miss int64
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM upmon_src_ids s WHERE NOT EXISTS (
				SELECT 1 FROM upmon_import_map m WHERE m.source_table=$1 AND m.source_rowid = s.rowid AND m.outcome <> 'unmapped')`, tbl).Scan(&miss); err != nil {
				return err
			}
			if miss > 0 {
				rows2, err := tx.QueryContext(ctx, `SELECT s.rowid FROM upmon_src_ids s WHERE NOT EXISTS (
					SELECT 1 FROM upmon_import_map m WHERE m.source_table=$1 AND m.source_rowid = s.rowid AND m.outcome <> 'unmapped') ORDER BY s.rowid LIMIT 20`, tbl)
				if err != nil {
					return err
				}
				for rows2.Next() {
					var id int64
					_ = rows2.Scan(&id)
					missing = append(missing, fmt.Sprintf("%s#%d", tbl, id))
				}
				_ = rows2.Close()
			}
			return tx.Commit()
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return false, append(missing, "source row scan failed for "+tbl)
			}
			batch = append(batch, id)
			if len(batch) >= 1000 {
				if err := flush(); err != nil {
					_ = rows.Close()
					return false, append(missing, "ledger flush failed for "+tbl)
				}
				batch = batch[:0]
			}
		}
		_ = rows.Close()
		if err := rows.Err(); err != nil {
			return false, append(missing, "source row iteration failed for "+tbl)
		}
		if len(batch) > 0 {
			if err := flush(); err != nil {
				return false, append(missing, "ledger flush failed for "+tbl)
			}
		}
	}
	return len(missing) == 0, missing
}

// checkDryRunLedger compares planned per-row ledger entries against source
// counts; rows handled by earlier batches are counted from upmon_import_map.
func (rs *importRunState) checkDryRunLedger(ctx context.Context) (bool, []string) {
	missing := []string{}
	for _, tbl := range []string{upmonSrcChannels, upmonSrcRateSnapshots, upmonSrcRateChanges, upmonSrcBalance, upmonSrcCost, upmonSrcAnnouncements} {
		if ok, _ := rs.src.tableExists(ctx, tbl); !ok {
			continue
		}
		total, err := rs.src.scalarInt(ctx, `SELECT COUNT(*) FROM `+tbl)
		if err != nil {
			missing = append(missing, "source count failed for "+tbl)
			continue
		}
		planned := int64(0)
		for rowid := range rs.plannedLedger[tbl] {
			// Negative ids are companion credential ledger entries, not source
			// rows; only real source rowids count towards coverage.
			if rowid > 0 {
				planned++
			}
		}
		var ledgered int64
		if err := rs.repo.db.QueryRowContext(ctx, `SELECT COUNT(DISTINCT source_rowid) FROM upmon_import_map WHERE source_table=$1 AND source_rowid > 0`, tbl).Scan(&ledgered); err != nil {
			ledgered = 0
		}
		// In a dry-run over a fresh target ledgered is 0 and planned covers all
		// source rows (considered rows = total - skipped-by-watermark); rows
		// skipped due to an existing watermark must be covered by ledgered.
		skippedByWatermark := int64(0)
		if rs.opts.Incremental {
			skippedByWatermark = rs.startFloor[tbl]
		}
		if planned+ledgered < total-skippedByWatermark {
			missing = append(missing, fmt.Sprintf("%s: source=%d planned=%d ledgered=%d watermark_skipped=%d", tbl, total, planned, ledgered, skippedByWatermark))
		}
	}
	return len(missing) == 0, missing
}

// helpers ------------------------------------------------------------------

func atoiSafe(s string) int64 {
	var v int64
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0
		}
		v = v*10 + int64(c-'0')
	}
	return v
}

func ioCopy(dst interface{ Write([]byte) (int, error) }, src interface{ Read([]byte) (int, error) }) (int64, error) {
	buf := make([]byte, 64*1024)
	var written int64
	for {
		n, err := src.Read(buf)
		if n > 0 {
			m, werr := dst.Write(buf[:n])
			written += int64(m)
			if werr != nil {
				return written, werr
			}
		}
		if err != nil {
			if err.Error() == "EOF" {
				return written, nil
			}
			return written, err
		}
	}
}
