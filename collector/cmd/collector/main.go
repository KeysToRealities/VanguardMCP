// Command collector is VanGuardMCP's Stage 1: it runs continuously in the
// background, independent of whether an agent is connected, streaming
// journald (including kernel messages) into the SQLite store, tagging
// recognized failures, and sweeping expired rows on a timer.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"vanguard/collector/internal/cleanup"
	"vanguard/collector/internal/journald"
	"vanguard/collector/internal/patterns"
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
	defer func() { _ = s.Close() }()

	// Tag rows stored before these pattern rules existed (or under older
	// ones). Runs before streaming starts, and only when the rules changed.
	if n, err := s.RetagPatterns(patterns.Version, patterns.Detect); err != nil {
		log.Printf("patterns: re-tagging stored rows failed: %v", err)
	} else if n > 0 {
		log.Printf("patterns: updated %d stored rows to rules v%s", n, patterns.Version)
	}

	backfillBoots(ctx, s)

	go cleanup.Run(ctx, s, *retention, *cleanupInterval, 500)

	runJournald(ctx, s)
	log.Println("collector shut down")
}

// backfillBoots tags rows stored before boot tracking with their boot. It
// runs before streaming, does nothing once every row is tagged, and only
// logs on failure: rows stay untagged and the next start tries again.
func backfillBoots(ctx context.Context, s *store.Store) {
	boots, err := journald.ListBoots(ctx)
	if err != nil {
		log.Printf("boots: can't list boots, older rows stay untagged for now: %v", err)
		return
	}
	ranges := make([]store.BootRange, len(boots))
	for i, b := range boots {
		ranges[i] = store.BootRange{ID: b.ID, First: b.First, Last: b.Last}
	}
	if n, err := s.BackfillBoots(ranges); err != nil {
		log.Printf("boots: tagging older rows failed, will retry on next start: %v", err)
	} else if n > 0 {
		log.Printf("boots: tagged %d older rows with their boot", n)
	}
	judgeEndedBoots(ctx, s)
}

// bootEndingLines is how many of an ended boot's last lines are read from
// journald to judge it; an unclean one keeps them as its incident's report.
const bootEndingLines = 20

// judgeEndedBoots decides how each boot that has ended (a later one has
// started) finished, from journald's record of its last lines. A boot whose
// lines can't be read right now stays unjudged and is retried next time.
func judgeEndedBoots(ctx context.Context, s *store.Store) {
	ids, err := s.EndedBoots()
	if err != nil {
		log.Printf("boots: can't list ended boots: %v", err)
		return
	}
	for _, id := range ids {
		entries, err := journald.BootEnding(ctx, id, bootEndingLines)
		if err != nil && !errors.Is(err, journald.ErrBootGone) {
			log.Printf("boots: can't read how boot %s ended, will retry: %v", id, err)
			continue
		}
		ending := make([]store.EndingLine, len(entries))
		for i, e := range entries {
			ending[i] = store.EndingLine{Time: e.Time, Unit: e.Unit, Message: e.Message}
		}
		if err := s.JudgeBoot(id, ending); err != nil {
			log.Printf("boots: recording how boot %s ended failed, will retry: %v", id, err)
		}
	}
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

// heartbeatInterval is how often the collector records that it's alive. The
// MCP server warns when the heartbeat is over 2 minutes old, so this leaves
// room for a few slow or failed writes before a running collector looks down.
const heartbeatInterval = 30 * time.Second

// loadLastKernel returns the newest stored kernel entry's time, as saved by
// the last heartbeat. When none is saved (the first start after upgrading to
// a collector with heartbeats, which saved it as "never"), it is read from
// the stored rows instead; otherwise the MCP server would warn that kernel
// messages are missing until the next one arrives, which can take hours on a
// quiet machine. The scan only repeats on starts while no kernel row exists.
func loadLastKernel(s *store.Store) (time.Time, error) {
	t, err := s.ReadTimeState(store.LastKernelKey)
	if err != nil || !t.IsZero() {
		return t, err
	}
	return s.NewestKernelTime()
}

// kernelTracker remembers the time of the newest kernel entry that has been
// committed to the store. Entries count only once their batch is written: a
// batch abandoned at shutdown is read again on the next start, so the
// heartbeat must not claim it was stored.
type kernelTracker struct {
	pending   time.Time // newest kernel entry in the batch being built
	committed time.Time // newest kernel entry known to be stored
}

func (k *kernelTracker) see(source string, t time.Time) {
	if source == "kernel" && t.After(k.pending) {
		k.pending = t
	}
}

// batchCommitted is called after a successful write of the current batch.
func (k *kernelTracker) batchCommitted() {
	if k.pending.After(k.committed) {
		k.committed = k.pending
	}
	k.pending = time.Time{}
}

// incidentSettle is how far incident linking runs behind the writer. The
// kernel and systemd log all the lines of one failure within a fraction of
// a second, so after this long they're all stored and can be grouped.
const incidentSettle = 3 * time.Second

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
	go followJournald(ctx, s, cursor, entries)
	writeJournaldBatches(ctx, s, entries)
}

// followJournald sends journal entries to out until ctx is cancelled,
// reconnecting with a short backoff if journalctl ever exits on its own (e.g.
// journald restarting). It closes out when it returns. On reconnect it
// resumes after the last entry it sent, not the last one saved, since
// entries already sent will still be written.
//
// If journalctl rejects the cursor outright (a corrupted value, as opposed to
// an old one), retrying it would fail forever and collect nothing. Instead it
// resumes from the time of the newest stored row and skips entries at or
// before that time, so nothing already stored is written twice.
func followJournald(ctx context.Context, s *store.Store, cursor string, out chan<- journald.Entry) {
	defer close(out)
	pos := journald.Position{Cursor: cursor}
	var skipThrough time.Time // after a fallback: these entries are already stored
	for {
		err := journald.Stream(ctx, pos, func(e journald.Entry) error {
			if !skipThrough.IsZero() && !e.Time.After(skipThrough) {
				pos = journald.Position{Cursor: e.Cursor}
				return nil
			}
			select {
			case out <- e:
				pos = journald.Position{Cursor: e.Cursor}
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})

		if ctx.Err() != nil {
			return // normal shutdown (signal received)
		}
		if errors.Is(err, journald.ErrInvalidCursor) {
			newest, found, nerr := s.NewestTime()
			switch {
			case nerr != nil:
				log.Printf("journald: %v; can't read newest stored entry (%v), starting from the current tail", err, nerr)
				pos = journald.Position{}
			case found:
				log.Printf("journald: %v; resuming after the newest stored entry (%s)", err, newest.Format(time.RFC3339Nano))
				pos, skipThrough = journald.Position{Since: newest}, newest
			default:
				log.Printf("journald: %v; nothing stored yet, starting from the current tail", err)
				pos = journald.Position{}
			}
			continue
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

	// Incident linking only looks at rows stored at least incidentSettle ago.
	// marks remembers the newest row id after each write and when it was
	// written; the first mark covers rows stored before a restart.
	type mark struct {
		at time.Time
		id int64
	}
	var marks []mark
	markStored := func() {
		if id, err := s.MaxID(); err == nil && id > 0 {
			marks = append(marks, mark{time.Now(), id})
		}
	}
	linkSettled := func() {
		cutoff := time.Now().Add(-incidentSettle)
		var upTo int64
		i := 0
		for ; i < len(marks) && !marks[i].at.After(cutoff); i++ {
			upTo = marks[i].id
		}
		marks = marks[i:]
		if upTo == 0 {
			return
		}
		if n, err := s.LinkIncidents(upTo); err != nil {
			log.Printf("incidents: linking failed, will retry: %v", err)
		} else if n > 0 {
			log.Printf("incidents: recorded %d", n)
		}
	}
	markStored()

	// The heartbeat is written from this loop, not its own goroutine, so a
	// writer stuck retrying a failed batch also stops the heartbeat and the
	// MCP server sees the data is going stale.
	// A new boot ID in the stream means the previous boot has ended; it is
	// judged on the next tick, after the batch holding the new boot is stored.
	var bootID string
	var seenBoots, lastJudged int

	var kernel kernelTracker
	if t, err := loadLastKernel(s); err != nil {
		log.Printf("heartbeat: can't read last kernel entry time, starting fresh: %v", err)
	} else {
		kernel.committed = t // so a restart doesn't reset it to "never"
	}
	beat := func() {
		if err := s.WriteHeartbeat(time.Now(), kernel.committed); err != nil {
			log.Printf("heartbeat: write failed: %v", err)
		}
	}
	beat()
	hb := time.NewTicker(heartbeatInterval)
	defer hb.Stop()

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
				kernel.batchCommitted()
				markStored()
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
			le := store.LogEntry{
				Time:     e.Time,
				Severity: e.Severity,
				Source:   e.Source,
				Unit:     e.Unit,
				Message:  e.Message,
				BootID:   e.BootID,
			}
			le.Pattern, le.Details = patterns.Detect(le.Source, le.Unit, le.Message)
			batch = append(batch, le)
			kernel.see(e.Source, e.Time)
			if e.BootID != "" && e.BootID != bootID {
				bootID = e.BootID
				seenBoots++
			}
			cursor = e.Cursor
			if len(batch) >= journaldBatchSize {
				flush()
			}
		case <-ticker.C:
			flush()
			linkSettled()
			if seenBoots != lastJudged && len(batch) == 0 { // the new boot is stored
				judgeEndedBoots(ctx, s)
				lastJudged = seenBoots
			}
		case <-hb.C:
			beat()
		}
	}
}
