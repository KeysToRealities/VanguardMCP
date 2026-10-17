// Command collector is VanGuardMCP's Stage 1: it runs continuously in the
// background, independent of whether an agent is connected, streaming
// journald into the SQLite store and sweeping expired rows on a timer.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"vanguard/collector/internal/cleanup"
	"vanguard/collector/internal/journald"
	"vanguard/collector/internal/store"
)

const journaldCursorKey = "journald_cursor"

func main() {
	dbPath := flag.String("db", "sentinel.db", "path to the SQLite database file")
	retention := flag.Duration("retention", 7*24*time.Hour, "how long to keep log rows before cleanup deletes them")
	cleanupInterval := flag.Duration("cleanup-interval", 1*time.Hour, "how often to sweep for expired rows")
	flag.Parse()

	if err := validateFlags(*retention, *cleanupInterval); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2) // matches the flag package's own usage errors
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	s, err := store.Open(*dbPath)
	if err != nil {
		log.Fatalf("open store: %v", err)
	}
	defer s.Close()

	go cleanup.Run(ctx, s, *retention, *cleanupInterval, 500)

	runJournald(ctx, s)
	log.Println("collector shut down")
}

// validateFlags rejects non-positive durations before the database is
// touched: a zero or negative retention puts the cleanup cutoff at or after
// now, which would delete every stored row, and a non-positive interval makes
// the cleanup ticker panic.
func validateFlags(retention, cleanupInterval time.Duration) error {
	if retention <= 0 {
		return fmt.Errorf("invalid -retention %v: must be greater than 0 (e.g. 168h)", retention)
	}
	if cleanupInterval <= 0 {
		return fmt.Errorf("invalid -cleanup-interval %v: must be greater than 0 (e.g. 1h)", cleanupInterval)
	}
	return nil
}

// Writes are grouped: a batch is committed once it reaches journaldBatchSize
// entries or journaldFlushInterval passes, whichever comes first. The size cap
// bounds memory and transaction length under a burst; the interval keeps
// entries showing up promptly for the MCP server when the journal is quiet.
const (
	journaldBatchSize     = 256
	journaldFlushInterval = time.Second
)

// runJournald streams journald into the store, resuming from the last saved
// cursor on startup. Reading and writing run separately: one goroutine
// follows journalctl and hands entries over a channel, and this goroutine
// batches them into the store. It returns after shutdown, once every entry
// already read has been written.
func runJournald(ctx context.Context, s *store.Store) {
	cursor, found, err := s.GetState(journaldCursorKey)
	if err != nil {
		log.Fatalf("load journald cursor: %v", err)
	}
	if found {
		log.Println("journald: resuming from saved cursor")
	} else {
		log.Println("journald: no saved cursor, starting from the current tail")
	}

	entries := make(chan journald.Entry, journaldBatchSize)
	go followJournald(ctx, cursor, entries)
	writeJournaldBatches(ctx, s, entries)
}

// followJournald sends journal entries to out until ctx is cancelled,
// reconnecting with a short backoff if journalctl ever exits on its own (e.g.
// journald restarting). It closes out when it returns. On reconnect it
// resumes after the last entry it sent, not the last one saved, since
// entries already sent will still be written.
func followJournald(ctx context.Context, cursor string, out chan<- journald.Entry) {
	defer close(out)
	for {
		err := journald.Stream(ctx, cursor, func(e journald.Entry) error {
			select {
			case out <- e:
				cursor = e.Cursor
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})

		if ctx.Err() != nil {
			return // normal shutdown (signal received)
		}
		if err != nil {
			log.Printf("journald: stream error, retrying in 5s: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

// writeJournaldBatches commits entries from in to the store in batches,
// saving the cursor of each batch's last entry in the same transaction. It
// returns once in is closed and the final batch is written.
func writeJournaldBatches(ctx context.Context, s *store.Store, in <-chan journald.Entry) {
	ticker := time.NewTicker(journaldFlushInterval)
	defer ticker.Stop()

	batch := make([]store.LogEntry, 0, journaldBatchSize)
	var cursor string

	// flush retries a failed write rather than dropping the batch. While it
	// retries, nothing drains in, so followJournald blocks and journalctl
	// pauses: memory stays bounded and no entries are skipped. If shutdown
	// comes first, the batch is abandoned, but its cursor was never saved,
	// so the next start reads those entries again.
	flush := func() {
		for len(batch) > 0 {
			err := s.InsertBatch(batch, journaldCursorKey, cursor)
			if err == nil {
				batch = batch[:0]
				return
			}
			if ctx.Err() != nil {
				log.Printf("journald: final write of %d entries failed, they will be re-read on next start: %v", len(batch), err)
				return
			}
			log.Printf("journald: write of %d entries failed, retrying in 5s: %v", len(batch), err)
			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
			}
		}
	}

	for {
		select {
		case e, ok := <-in:
			if !ok {
				flush()
				return
			}
			batch = append(batch, store.LogEntry{
				Time:     e.Time,
				Severity: e.Severity,
				Source:   e.Source,
				Unit:     e.Unit,
				Message:  e.Message,
			})
			cursor = e.Cursor
			if len(batch) >= journaldBatchSize {
				flush()
			}
		case <-ticker.C:
			flush()
		}
	}
}
