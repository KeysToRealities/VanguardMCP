package store

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func openTemp(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, path
}

func count(t *testing.T, s *Store, where string, args ...any) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM logs WHERE `+where, args...).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	return n
}

// SCRUM-9: every row has time, severity, source and message, and none of
// them can be left empty at the database level.
func TestSchemaRequiresCoreFields(t *testing.T) {
	s, _ := openTemp(t)
	rows, err := s.db.Query(`SELECT name, "notnull" FROM pragma_table_info('logs')`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	notNull := map[string]bool{}
	for rows.Next() {
		var name string
		var nn bool
		if err := rows.Scan(&name, &nn); err != nil {
			t.Fatal(err)
		}
		notNull[name] = nn
	}
	for _, col := range []string{"time", "severity", "source", "message", "unit"} {
		if !notNull[col] {
			t.Errorf("column %q missing or nullable", col)
		}
	}
}

func TestInsertBatchRoundTrip(t *testing.T) {
	s, _ := openTemp(t)
	now := time.Now().Truncate(time.Microsecond)
	in := []LogEntry{
		{Time: now.Add(-3 * time.Minute), Severity: 6, Source: "journald", Unit: "a.service", Message: "oldest"},
		{Time: now.Add(-2 * time.Minute), Severity: 3, Source: "journald", Unit: "b.service", Message: "error"},
		{Time: now.Add(-1 * time.Minute), Severity: 6, Source: "journald", Unit: "a.service", Message: "newest"},
	}
	if err := s.InsertBatch(in, "cursor", "c3"); err != nil {
		t.Fatalf("InsertBatch: %v", err)
	}

	got, err := s.Query(now.Add(-time.Hour), now, 7, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].Message != "newest" || got[2].Message != "oldest" {
		t.Fatalf("want 3 rows newest first, got %+v", got)
	}
	e := got[1]
	if !e.Time.Equal(in[1].Time) || e.Severity != 3 || e.Source != "journald" || e.Unit != "b.service" {
		t.Errorf("fields not preserved: %+v", e)
	}

	cursor, found, err := s.GetState("cursor")
	if err != nil || !found || cursor != "c3" {
		t.Errorf("cursor saved with batch: got %q found=%v err=%v", cursor, found, err)
	}
}

func TestQueryFilters(t *testing.T) {
	s, _ := openTemp(t)
	now := time.Now()
	var batch []LogEntry
	for i := 0; i < 40; i++ {
		batch = append(batch, LogEntry{
			Time:     now.Add(-time.Duration(i) * time.Minute),
			Severity: i % 8,
			Source:   "journald",
			Unit:     []string{"a.service", "b.service"}[i%2],
			Message:  fmt.Sprintf("m%d", i),
		})
	}
	if err := s.InsertBatch(batch, "cursor", "x"); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name        string
		since       time.Duration
		maxSeverity int
		unit        string
		limit       int
		want        int
	}{
		{"time range", 10 * time.Minute, 7, "", 100, 11}, // minutes 0..10
		{"severity <= 3", time.Hour, 3, "", 100, 20},
		{"unit", time.Hour, 7, "a.service", 100, 20},
		{"severity and unit", time.Hour, 3, "b.service", 100, 10},
		{"limit", time.Hour, 7, "", 5, 5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := s.Query(now.Add(-tt.since), now, tt.maxSeverity, tt.unit, tt.limit)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != tt.want {
				t.Fatalf("got %d rows, want %d", len(got), tt.want)
			}
			for i, e := range got {
				if e.Severity > tt.maxSeverity || (tt.unit != "" && e.Unit != tt.unit) {
					t.Errorf("row %d breaks filter: %+v", i, e)
				}
				if i > 0 && e.Time.After(got[i-1].Time) {
					t.Errorf("row %d not newest-first", i)
				}
			}
		})
	}
}

// SCRUM-10: the common searches are answered from an index rather than by
// scanning the whole table. Timing-based checks would be flaky in CI, so this
// asserts on SQLite's plan for the per-severity query Query runs. No "TEMP
// B-TREE" means rows come out of the index already in time order, so LIMIT
// can stop early instead of reading every match first.
func TestCommonSearchesUseIndexes(t *testing.T) {
	s, _ := openTemp(t)
	tests := []struct {
		name  string
		sql   string
		args  []any
		index string
	}{
		{"by time and severity", querySQL(false), []any{2, 1, 2, 10}, "idx_logs_severity_time"},
		{"by unit", querySQL(true), []any{2, 1, 2, "a.service", 10}, "idx_logs_unit_severity_time"},
	}
	for _, tt := range tests {
		var plan []string
		rows, err := s.db.Query(`EXPLAIN QUERY PLAN `+tt.sql, tt.args...)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		_ = rows.Close()
		joined := strings.Join(plan, " | ")
		if !strings.Contains(joined, "USING INDEX "+tt.index+" ") || strings.Contains(joined, "SCAN logs") ||
			strings.Contains(joined, "TEMP B-TREE") {
			t.Errorf("%s: want an ordered search on %s, got plan %q", tt.name, tt.index, joined)
		}
	}
}

// Query merges the per-severity results: newest first across levels, limit
// applied to the total, and rare severities found among many common ones.
func TestQueryMergesSeverities(t *testing.T) {
	s, _ := openTemp(t)
	now := time.Now()
	var batch []LogEntry
	for i := 0; i < 500; i++ {
		batch = append(batch, LogEntry{Time: now.Add(-time.Duration(i) * time.Second), Severity: 6, Source: "t", Message: "info"})
	}
	batch = append(batch,
		LogEntry{Time: now.Add(-100 * time.Second), Severity: 2, Source: "t", Message: "crit-newer"},
		LogEntry{Time: now.Add(-400 * time.Second), Severity: 0, Source: "t", Message: "emerg-older"},
	)
	if err := s.InsertBatch(batch, "cursor", "x"); err != nil {
		t.Fatal(err)
	}

	got, err := s.Query(now.Add(-time.Hour), now, 2, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Message != "crit-newer" || got[1].Message != "emerg-older" {
		t.Fatalf("rare severities: got %+v", got)
	}

	got, err = s.Query(now.Add(-time.Hour), now, 7, "", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 5 {
		t.Fatalf("limit across levels: got %d rows, want 5", len(got))
	}
	for i := 1; i < len(got); i++ {
		if got[i].Time.After(got[i-1].Time) {
			t.Errorf("row %d not newest-first after merge", i)
		}
	}

	if got, err := s.Query(now.Add(-time.Hour), now, -1, "", 10); err != nil || len(got) != 0 {
		t.Errorf("maxSeverity -1: got %d rows, err %v", len(got), err)
	}
}

// A database created by an earlier version (here, before the unit column and
// with the old update trigger) is upgraded in place without losing rows:
// new columns and indexes appear, kernel rows move to source 'kernel', and
// the update trigger stops rewriting the full-text index for tag changes.
func TestOpenMigratesOldSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(`
		CREATE TABLE logs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			time INTEGER NOT NULL, severity INTEGER NOT NULL,
			source TEXT NOT NULL, message TEXT NOT NULL);
		CREATE VIRTUAL TABLE logs_fts USING fts5(message, content='logs', content_rowid='id');
		CREATE TRIGGER logs_au AFTER UPDATE ON logs BEGIN
			INSERT INTO logs_fts(logs_fts, rowid, message) VALUES('delete', old.id, old.message);
			INSERT INTO logs_fts(rowid, message) VALUES (new.id, new.message);
		END;
		INSERT INTO logs (time, severity, source, message) VALUES (1, 6, 'journald', 'kept');
		INSERT INTO logs (time, severity, source, message) VALUES (2, 3, 'journald', 'kernel: Out of memory: Killed process 7 (x)');
	`); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open old schema: %v", err)
	}
	defer func() { _ = s.Close() }()

	if n := count(t, s, `message = 'kept' AND unit = '' AND pattern = '' AND details = '' AND source = 'journald'`); n != 1 {
		t.Errorf("ordinary old row after migration: got %d, want 1", n)
	}
	if n := count(t, s, `message LIKE 'kernel: %' AND source = 'kernel'`); n != 1 {
		t.Errorf("old kernel row not moved to source 'kernel'")
	}
	for _, name := range []string{"idx_logs_unit_severity_time", "idx_logs_pattern_time"} {
		var idx int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM pragma_index_list('logs') WHERE name = ?`, name).Scan(&idx); err != nil {
			t.Fatalf("look up index %s: %v", name, err)
		}
		if idx != 1 {
			t.Errorf("%s not created", name)
		}
	}
	var trigger string
	if err := s.db.QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'trigger' AND name = 'logs_au'`).Scan(&trigger); err != nil {
		t.Fatalf("read logs_au trigger: %v", err)
	}
	if !strings.Contains(trigger, "UPDATE OF message") {
		t.Errorf("logs_au not replaced: %s", trigger)
	}
	var version int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatalf("read user_version: %v", err)
	}
	if version != schemaVersion {
		t.Errorf("user_version = %d, want %d", version, schemaVersion)
	}

	// Opening again must be a no-op, not a second ALTER TABLE.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if s2, err := Open(path); err != nil {
		t.Errorf("reopen after migration: %v", err)
	} else {
		_ = s2.Close()
	}
}

// SCRUM-12 (store side): rows older than the cutoff go, newer rows stay, and
// a backlog larger than one batch is fully removed.
func TestDeleteOlderThan(t *testing.T) {
	s, _ := openTemp(t)
	now := time.Now()
	var batch []LogEntry
	for i := 0; i < 25; i++ {
		batch = append(batch, LogEntry{Time: now.Add(-48 * time.Hour), Severity: 6, Source: "t", Message: "old"})
	}
	batch = append(batch, LogEntry{Time: now.Add(-time.Hour), Severity: 6, Source: "t", Message: "new"})
	if err := s.InsertBatch(batch, "cursor", "x"); err != nil {
		t.Fatal(err)
	}

	n, err := s.DeleteOlderThan(now.Add(-24*time.Hour), 10)
	if err != nil {
		t.Fatal(err)
	}
	if n != 25 {
		t.Errorf("deleted %d, want 25", n)
	}
	if got := count(t, s, `message = 'old'`); got != 0 {
		t.Errorf("%d old rows remain", got)
	}
	if got := count(t, s, `message = 'new'`); got != 1 {
		t.Errorf("new row deleted")
	}
}

// SCRUM-13: a separate reader (as the MCP server will be) keeps working,
// without errors, while cleanup deletes a large backlog.
func TestReadsDuringCleanup(t *testing.T) {
	s, path := openTemp(t)
	now := time.Now()
	var batch []LogEntry
	for i := 0; i < 20000; i++ {
		batch = append(batch, LogEntry{Time: now.Add(-48 * time.Hour), Severity: 6, Source: "t", Message: "old"})
	}
	if err := s.InsertBatch(batch, "cursor", "x"); err != nil {
		t.Fatal(err)
	}

	reader, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()

	done := make(chan struct{})
	var wg sync.WaitGroup
	var reads int
	var readErr error
	var slowest time.Duration
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			default:
			}
			start := time.Now()
			var n int
			if err := reader.QueryRow(`SELECT COUNT(*) FROM logs WHERE time >= ?`, now.Add(-time.Hour).UnixMicro()).Scan(&n); err != nil {
				readErr = err
				return
			}
			slowest = max(slowest, time.Since(start))
			reads++
		}
	}()

	if _, err := s.DeleteOlderThan(now.Add(-24*time.Hour), 500); err != nil {
		t.Fatal(err)
	}
	close(done)
	wg.Wait()

	if readErr != nil {
		t.Fatalf("read failed during cleanup: %v", readErr)
	}
	if reads == 0 {
		t.Fatal("no reads completed during cleanup")
	}
	if slowest > time.Second {
		t.Errorf("slowest read during cleanup took %v", slowest)
	}
}

func TestPatternRoundTripAndQuery(t *testing.T) {
	s, _ := openTemp(t)
	now := time.Now().Truncate(time.Microsecond)
	if err := s.InsertBatch([]LogEntry{
		{Time: now.Add(-3 * time.Minute), Severity: 3, Source: "kernel", Message: "kernel: oom",
			Pattern: "oom_kill", Details: map[string]string{"pid": "7", "process": "x"}},
		{Time: now.Add(-2 * time.Minute), Severity: 6, Source: "journald", Message: "plain"},
		{Time: now.Add(-1 * time.Minute), Severity: 4, Source: "journald", Message: "systemd: a.service: Failed",
			Pattern: "service_failed", Details: map[string]string{"unit": "a.service"}},
	}, "cursor", "x"); err != nil {
		t.Fatal(err)
	}

	got, err := s.QueryPattern(now.Add(-time.Hour), now, "oom_kill", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Details["pid"] != "7" || got[0].Details["process"] != "x" || got[0].Source != "kernel" {
		t.Fatalf("by name: got %+v", got)
	}

	got, err = s.QueryPattern(now.Add(-time.Hour), now, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Pattern != "service_failed" || got[1].Pattern != "oom_kill" {
		t.Fatalf("any pattern, newest first: got %+v", got)
	}

	// Untagged rows store '' for details, not '{}' or 'null'.
	if n := count(t, s, `message = 'plain' AND pattern = '' AND details = ''`); n != 1 {
		t.Error("untagged row stored non-empty pattern or details")
	}
	plain, _ := s.Query(now.Add(-time.Hour), now, 7, "", 10)
	for _, e := range plain {
		if e.Message == "plain" && e.Details != nil {
			t.Errorf("untagged row read back with details %v", e.Details)
		}
	}
}

func TestPatternQueriesUseIndex(t *testing.T) {
	s, _ := openTemp(t)
	for _, byName := range []bool{true, false} {
		args := patternArgs(time.UnixMicro(1), time.UnixMicro(2), map[bool]string{true: "oom_kill", false: ""}[byName], 10)
		var plan []string
		rows, err := s.db.Query(`EXPLAIN QUERY PLAN `+patternSQL(byName), args...)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		_ = rows.Close()
		joined := strings.Join(plan, " | ")
		if !strings.Contains(joined, "USING INDEX idx_logs_pattern_time") || strings.Contains(joined, "SCAN logs") {
			t.Errorf("byName=%v: want idx_logs_pattern_time, got %q", byName, joined)
		}
	}
}

func TestRetagPatterns(t *testing.T) {
	s, _ := openTemp(t)
	now := time.Now()
	var batch []LogEntry
	for i := 0; i < 4500; i++ { // more than one chunk
		batch = append(batch, LogEntry{Time: now, Severity: 6, Source: "journald", Message: fmt.Sprintf("line %d", i)})
	}
	batch = append(batch, LogEntry{Time: now, Severity: 3, Source: "journald", Message: "BOOM"})
	if err := s.InsertBatch(batch, "cursor", "x"); err != nil {
		t.Fatal(err)
	}

	calls := 0
	v1 := func(source, unit, message string) (string, map[string]string) {
		calls++
		if message == "BOOM" {
			return "boom", map[string]string{"k": "v"}
		}
		return "", nil
	}
	n, err := s.RetagPatterns("1", v1)
	if err != nil || n != 1 {
		t.Fatalf("first run: changed %d, err %v; want 1", n, err)
	}
	if calls != 4501 {
		t.Errorf("detector saw %d rows, want 4501", calls)
	}
	if got := count(t, s, `pattern = 'boom' AND details = '{"k":"v"}'`); got != 1 {
		t.Error("row not tagged")
	}

	calls = 0
	if n, err := s.RetagPatterns("1", v1); err != nil || n != 0 || calls != 0 {
		t.Errorf("same version should be skipped: changed %d, calls %d, err %v", n, calls, err)
	}

	// New rules that no longer match clear the old tag.
	none := func(string, string, string) (string, map[string]string) { return "", nil }
	if n, err := s.RetagPatterns("2", none); err != nil || n != 1 {
		t.Errorf("version 2: changed %d, err %v; want 1", n, err)
	}
	if got := count(t, s, `pattern != '' OR details != ''`); got != 0 {
		t.Errorf("%d rows still tagged", got)
	}
}

func TestNewestTime(t *testing.T) {
	s, _ := openTemp(t)
	if _, found, err := s.NewestTime(); err != nil || found {
		t.Fatalf("empty table: found=%v err=%v", found, err)
	}
	now := time.Now().Truncate(time.Microsecond)
	if err := s.InsertBatch([]LogEntry{
		{Time: now.Add(-time.Hour), Severity: 6, Source: "t", Message: "a"},
		{Time: now, Severity: 6, Source: "t", Message: "b"},
	}, "cursor", "x"); err != nil {
		t.Fatal(err)
	}
	if got, found, err := s.NewestTime(); err != nil || !found || !got.Equal(now) {
		t.Errorf("got %v found=%v err=%v, want %v", got, found, err, now)
	}
}
