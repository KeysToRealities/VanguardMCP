// Command collector is SentinelMCP's Stage 1: it runs continuously in the
// background, independent of whether an agent is connected, streaming
// journald into the SQLite store and sweeping expired rows on a timer.
package main

import (
	"context"
	"flag"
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

// runJournald streams journald into the store, resuming from the last saved
// cursor on startup and reconnecting with a short backoff if journalctl ever
// exits on its own (e.g. journald restarting).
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

	for {
		err := journald.Stream(ctx, cursor, func(e journald.Entry) error {
			if err := s.Insert(store.LogEntry{
				Time:     e.Time,
				Severity: e.Severity,
				Source:   e.Source,
				Message:  e.Message,
			}); err != nil {
				return err
			}
			cursor = e.Cursor
			return s.SetState(journaldCursorKey, cursor)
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
