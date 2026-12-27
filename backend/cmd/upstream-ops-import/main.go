// Import an upstream-ops SQLite snapshot into the GloryCode upmon_* store.
//
// The source is opened read-only (mode=ro + query_only) and is never written.
// Dry-run is the default: it reports the source/target mapping, unmappable
// tables and the per-table plan without writing anything. Apply is opt-in and
// re-wraps credentials inside this process only when the source app secret and
// the host encryption key are both supplied.
//
// Connect to the target with libpq PG* settings (PGHOST/PGPORT/PGUSER/...).
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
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
	sourceSecret := flag.String("source-app-secret", "", "upstream-ops APP_SECRET used to open password ciphertext (never printed)")
	hostKey := flag.String("totp-encryption-key", "", "host AES key (hex, 64 chars) used to re-wrap credentials")
	dumpKey := flag.String("dump-key", "", "write the full JSON report to this file")
	flag.Parse()

	if *source == "" {
		log.Fatal("-source is required")
	}
	if _, err := os.Stat(*source); err != nil {
		log.Fatal(err)
	}
	if *sourceSecret == "" && *apply {
		log.Print("no -source-app-secret: password channels will be marked needs_reauth, not re-wrapped")
	} else if *sourceSecret != "" && !*apply {
		log.Print("dry-run never opens ciphertext; -source-app-secret is ignored")
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	opts := repository.UpstreamOpsImportOptions{
		SourcePath:      *source,
		Apply:           *apply,
		Incremental:     *incremental,
		SourceAppSecret: *sourceSecret,
		Now:             time.Now().UTC(),
	}
	if *apply && *hostKey != "" {
		cfg := &config.Config{}
		cfg.Totp.EncryptionKey = *hostKey
		enc, err := repository.NewAESEncryptor(cfg)
		if err != nil {
			log.Fatal(err)
		}
		opts.Encryptor = enc
	}

	if err := run(ctx, opts, *dumpKey); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, opts repository.UpstreamOpsImportOptions, dumpKey string) (retErr error) {
	if os.Getenv("PGDATABASE") == "" {
		return fmt.Errorf("set PGDATABASE to the target database (plus PGHOST/PGPORT/PGUSER as needed)")
	}
	db, err := sql.Open("postgres", "")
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
