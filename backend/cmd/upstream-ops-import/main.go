// Import an upstream-ops SQLite snapshot into the GloryCode upmon_* store.
//
// The source is opened read-only (mode=ro + query_only) and is never written.
// Dry-run is the default: it reports the source/target mapping, unmappable
// tables and the per-table plan without writing anything. Apply is opt-in and
// re-wraps credentials inside this process only when the source app secret and
// the host encryption key are both supplied.
// The separate -restore-configured-tokens mode verifies and recovers only
// selected token-mode channels from a completed import of the same snapshot.
//
// Connect to the target with libpq PG* settings (PGHOST/PGPORT/PGUSER/...).
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/cleanup"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	_ "github.com/lib/pq"
)

func main() {
	source := flag.String("source", "", "path to the upstream-ops SQLite copy (read-only)")
	apply := flag.Bool("apply", false, "write to the target; default is a dry-run")
	incremental := flag.Bool("incremental", false, "only import source rows newer than the last completed batch")
	sourceSecret := flag.String("source-app-secret", "", "APP_SECRET for standard import; token restore reads UPSTREAM_OPS_APP_SECRET from the environment")
	hostKey := flag.String("totp-encryption-key", "", "host AES key for standard import; token restore reads TOTP_ENCRYPTION_KEY from the environment")
	dumpKey := flag.String("dump-key", "", "write the full JSON report to this file")
	restoreTokens := flag.Bool("restore-configured-tokens", false, "verify or restore only explicit legacy channel tokens")
	sourceBatch := flag.Int64("source-batch", 0, "completed apply batch for the original SQLite snapshot (token restore only)")
	sourceChannels := flag.String("source-channel-ids", "", "comma-separated source channel IDs to recover (token restore only)")
	flag.Parse()

	if *source == "" {
		log.Fatal("-source is required")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	if *restoreTokens {
		if *incremental || *dumpKey != "" || *sourceSecret != "" || *hostKey != "" {
			log.Fatal("token restore accepts secrets only through the environment and writes its report to stdout; omit -incremental and -dump-key")
		}
		ids, err := parseSourceChannelIDs(*sourceChannels)
		if err != nil {
			log.Fatal(err)
		}
		if err := runTokenRestore(ctx, *source, *sourceBatch, ids, *apply); err != nil {
			log.Fatal(err)
		}
		return
	}
	if *sourceBatch != 0 || *sourceChannels != "" {
		log.Fatal("-source-batch and -source-channel-ids require -restore-configured-tokens")
	}
	if _, err := os.Stat(*source); err != nil {
		log.Fatal(err)
	}
	if *sourceSecret == "" && *apply {
		log.Print("no source app secret: password channels will be marked needs_reauth")
	} else if *sourceSecret != "" && !*apply {
		log.Print("standard dry-run ignores -source-app-secret")
	}

	opts := repository.UpstreamOpsImportOptions{
		SourcePath:      *source,
		Apply:           *apply,
		Incremental:     *incremental,
		SourceAppSecret: *sourceSecret,
		Now:             time.Now().UTC(),
	}
	if *apply && *hostKey != "" {
		enc, err := hostEncryptor(*hostKey)
		if err != nil {
			log.Fatal(err)
		}
		opts.Encryptor = enc
	}

	if err := run(ctx, opts, *dumpKey); err != nil {
		log.Fatal(err)
	}
}

func hostEncryptor(key string) (repository.SecretCipher, error) {
	cfg := &config.Config{}
	cfg.Totp.EncryptionKey = key
	enc, err := repository.NewAESEncryptor(cfg)
	if err != nil {
		return nil, fmt.Errorf("host encryption key must be 64 hexadecimal characters")
	}
	return enc, nil
}

func targetDatabase() (*sql.DB, error) {
	if os.Getenv("PGDATABASE") == "" {
		return nil, fmt.Errorf("set PGDATABASE to the target database (plus PGHOST/PGPORT/PGUSER as needed)")
	}
	return sql.Open("postgres", "")
}

func parseSourceChannelIDs(raw string) ([]int64, error) {
	var ids []int64
	seen := map[int64]bool{}
	for _, part := range strings.Split(raw, ",") {
		id, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64)
		if err != nil || id <= 0 || seen[id] {
			return nil, fmt.Errorf("-source-channel-ids requires a comma-separated list of unique positive IDs")
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids, nil
}

func runTokenRestore(ctx context.Context, source string, sourceBatch int64, ids []int64, apply bool) (retErr error) {
	secret := os.Getenv("UPSTREAM_OPS_APP_SECRET")
	if sourceBatch <= 0 || secret == "" {
		return fmt.Errorf("token restore requires -source-batch and UPSTREAM_OPS_APP_SECRET")
	}
	opts := repository.UpstreamOpsTokenRestoreOptions{
		SourcePath: source, SourceBatchID: sourceBatch, SourceChannelIDs: ids, SourceAppSecret: secret, Apply: apply,
	}
	if apply {
		enc, err := hostEncryptor(os.Getenv("TOTP_ENCRYPTION_KEY"))
		if err != nil {
			return err
		}
		opts.Encryptor = enc
	}
	db, err := targetDatabase()
	if err != nil {
		return err
	}
	defer cleanup.Close(&retErr, db)
	report, err := repository.NewUpstreamMonitorRepository(db).RestoreUpstreamOpsTokens(ctx, opts)
	if report != nil {
		if writeErr := json.NewEncoder(os.Stdout).Encode(report); writeErr != nil {
			return errors.Join(err, fmt.Errorf("write token restore report: %w", writeErr))
		}
	}
	return err
}

func run(ctx context.Context, opts repository.UpstreamOpsImportOptions, dumpKey string) (retErr error) {
	db, err := targetDatabase()
	if err != nil {
		return err
	}
	defer cleanup.Close(&retErr, db)

	repo := repository.NewUpstreamMonitorRepository(db)
	rep, err := repo.ImportUpstreamOps(ctx, opts)
	if err != nil {
		// Keep the partial report on disk: a failed apply is resumable, and the
		// operator needs the batch id and the error to do so.
		if rep != nil {
			log.Printf("batch=%d mode=%s previous_batch=%d", rep.BatchID, rep.Mode, rep.PreviousBatchID)
			dumpReport(rep, dumpKey)
		}
		return err
	}

	dumpReport(rep, dumpKey)
	log.Printf("mode=%s batch=%d previous_batch=%d fingerprint=%s ledger_complete=%v",
		rep.Mode, rep.BatchID, rep.PreviousBatchID, rep.SourceFingerprint, rep.LedgerComplete)
	if !rep.LedgerComplete {
		return fmt.Errorf("ledger incomplete, missing rows: %v", rep.LedgerMissing)
	}
	for _, tbl := range sortedKeys(rep.Counts) {
		c := rep.Counts[tbl]
		log.Printf("%-24s source=%-6d inserted=%-6d updated=%-5d unchanged=%-5d conflict=%-4d skipped=%-4d unmapped=%-4d needs_reauth=%d",
			tbl, c.SourceRows, c.Inserted, c.Updated, c.Unchanged, c.Conflict, c.Skipped, c.Unmapped, c.NeedsReauth)
	}
	for _, u := range rep.Unmapped {
		log.Printf("unmapped %-24s rows=%-6d %s", u.SourceTable, u.Rows, u.Reason)
	}
	for _, c := range rep.Conflicts {
		log.Printf("conflict %s/%s -> %s/%s field=%s %s", c.SourceTable, c.SourceID, c.TargetTable, c.TargetID, c.Field, c.Detail)
	}
	return nil
}

func dumpReport(rep *repository.UpstreamOpsImportReport, path string) {
	if path == "" {
		return
	}
	b, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		log.Printf("report marshal failed: %v", err)
		return
	}
	if err := os.WriteFile(path, append(b, '\n'), 0o600); err != nil {
		log.Printf("report write failed: %v", err)
		return
	}
	log.Printf("report written to %s", path)
}

func sortedKeys(m map[string]repository.UpmonImportTableCount) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}
