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
	t.Cleanup(func() { s.Close() })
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
	defer rows.Close()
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
// asserts on SQLite's query plan instead.
func TestCommonSearchesUseIndexes(t *testing.T) {
	s, _ := openTemp(t)
	queries := map[string]string{
		"by time and severity": `SELECT * FROM logs WHERE time >= 1 AND time <= 2 AND severity <= 3 ORDER BY time DESC LIMIT 10`,
		"by unit":              `SELECT * FROM logs WHERE time >= 1 AND time <= 2 AND severity <= 7 AND unit = 'a' ORDER BY time DESC LIMIT 10`,
	}
	for name, q := range queries {
		var plan []string
		rows, err := s.db.Query(`EXPLAIN QUERY PLAN ` + q)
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
		rows.Close()
		joined := strings.Join(plan, " | ")
		if !strings.Contains(joined, "USING INDEX") || strings.Contains(joined, "SCAN logs") {
			t.Errorf("%s: want an index search, got plan %q", name, joined)
		}
	}
}

// A database created before the unit column existed is upgraded in place
// without losing rows.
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
		INSERT INTO logs (time, severity, source, message) VALUES (1, 6, 'journald', 'kept');
	`); err != nil {
		t.Fatal(err)
	}
	old.Close()

	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open old schema: %v", err)
	}
	defer s.Close()
	if n := count(t, s, `message = 'kept' AND unit = ''`); n != 1 {
		t.Errorf("old row after migration: got %d, want 1", n)
	}
	var idx int
	s.db.QueryRow(`SELECT COUNT(*) FROM pragma_index_list('logs') WHERE name = 'idx_logs_unit_time'`).Scan(&idx)
	if idx != 1 {
		t.Error("idx_logs_unit_time not created")
	}
	// Opening again must be a no-op, not a second ALTER TABLE.
	s.Close()
	if s2, err := Open(path); err != nil {
		t.Errorf("reopen after migration: %v", err)
	} else {
		s2.Close()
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
	defer reader.Close()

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
