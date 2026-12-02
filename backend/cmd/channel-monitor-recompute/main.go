// Rebuild channel monitoring facts for a bounded window. Connect using libpq PG* settings.
package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/cleanup"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	_ "github.com/lib/pq"
)

func main() {
	from := flag.String("from", "", "inclusive RFC3339 minute")
	to := flag.String("to", "", "exclusive RFC3339 minute")
	flag.Parse()
	start, err := time.Parse(time.RFC3339, *from)
	if err != nil {
		log.Fatal(err)
	}
	end, err := time.Parse(time.RFC3339, *to)
	if err != nil {
		log.Fatal(err)
	}
	if !start.Equal(start.Truncate(time.Minute)) || !end.Equal(end.Truncate(time.Minute)) || !start.Before(end) || end.After(time.Now()) {
		log.Fatal("expected an increasing window of completed minutes")
	}
	if os.Getenv("PGDATABASE") == "" {
		log.Fatal("set PGDATABASE to the target database")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := recompute(ctx, start, end); err != nil {
		log.Fatal(err)
	}
}

func recompute(ctx context.Context, start, end time.Time) (retErr error) {
	db, err := sql.Open("postgres", "")
	if err != nil {
		return err
	}
	defer cleanup.Close(&retErr, db)
	r := repository.NewChannelMonitorV2Repository(db, nil)
	if err := r.RecomputeRange(ctx, start, end); err != nil {
		return err
	}
	w, err := r.GetAggregationWatermark(ctx)
	if err != nil {
		return err
	}
	if w == nil {
		return fmt.Errorf("missing watermark after recompute")
	}
	log.Printf("window=[%s,%s) backfill_cursor=%v data_through=%v", start.UTC(), end.UTC(), w.BackfillCursor, w.DataThrough)
	return nil
}
