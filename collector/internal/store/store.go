// Package store owns the SQLite database that backs SentinelMCP: schema,
// writes, and the queries the MCP server (and this collector) need. WAL mode
// is enabled so the Python MCP server can read concurrently while this
// process keeps writing, without either side blocking the other.
package store

import (
	"database/sql"
	"fmt"
	"time"

	_ "modernc.org/sqlite"
)

// LogEntry is one normalized record, regardless of which collector produced
// it (journald today; kmsg and others later). Severity follows syslog
// convention: 0 (emerg) is most severe, 7 (debug) is least.
type LogEntry struct {
	ID       int64
	Time     time.Time
	Severity int
	Source   string
	Message  string
}

type Store struct {
	db *sql.DB
}

const schema = `
CREATE TABLE IF NOT EXISTS logs (
	id       INTEGER PRIMARY KEY AUTOINCREMENT,
	time     INTEGER NOT NULL, -- unix microseconds, UTC
	severity INTEGER NOT NULL, -- syslog priority, 0-7
	source   TEXT NOT NULL,
	message  TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_logs_time ON logs(time);
CREATE INDEX IF NOT EXISTS idx_logs_severity_time ON logs(severity, time);

-- External-content FTS index over message text, kept in sync by triggers so
-- search_logs (Sprint 2) can do full-text search without scanning logs.
CREATE VIRTUAL TABLE IF NOT EXISTS logs_fts USING fts5(
	message,
	content='logs',
	content_rowid='id'
);
CREATE TRIGGER IF NOT EXISTS logs_ai AFTER INSERT ON logs BEGIN
	INSERT INTO logs_fts(rowid, message) VALUES (new.id, new.message);
END;
CREATE TRIGGER IF NOT EXISTS logs_ad AFTER DELETE ON logs BEGIN
	INSERT INTO logs_fts(logs_fts, rowid, message) VALUES('delete', old.id, old.message);
END;
CREATE TRIGGER IF NOT EXISTS logs_au AFTER UPDATE ON logs BEGIN
	INSERT INTO logs_fts(logs_fts, rowid, message) VALUES('delete', old.id, old.message);
	INSERT INTO logs_fts(rowid, message) VALUES (new.id, new.message);
END;

-- Small key/value table for collector bookkeeping: the journald resume
-- cursor today, a liveness heartbeat later.
CREATE TABLE IF NOT EXISTS collector_state (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
`

// Open creates (or reuses) the SQLite file at path with WAL journaling and
// applies the schema. The connection pool is capped at 1: SQLite allows only
// one writer at a time, and letting database/sql hand out multiple
// connections to a writer process just produces SQLITE_BUSY errors against
// itself. The MCP server, as a separate process, gets its own connection and
// is unaffected by this.
func Open(path string) (*Store, error) {
	dsn := fmt.Sprintf(
		"file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)",
		path,
	)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	db.SetMaxOpenConns(1)

	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) Insert(e LogEntry) error {
	_, err := s.db.Exec(
		`INSERT INTO logs (time, severity, source, message) VALUES (?, ?, ?, ?)`,
		e.Time.UnixMicro(), e.Severity, e.Source, e.Message,
	)
	return err
}

// Query returns log rows in [since, until] with severity at least as severe
// as maxSeverity (i.e. severity <= maxSeverity), newest first. Both filters
// hit the idx_logs_severity_time index.
func (s *Store) Query(since, until time.Time, maxSeverity, limit int) ([]LogEntry, error) {
	rows, err := s.db.Query(
		`SELECT id, time, severity, source, message FROM logs
		 WHERE time >= ? AND time <= ? AND severity <= ?
		 ORDER BY time DESC LIMIT ?`,
		since.UnixMicro(), until.UnixMicro(), maxSeverity, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []LogEntry
	for rows.Next() {
		var e LogEntry
		var micros int64
		if err := rows.Scan(&e.ID, &micros, &e.Severity, &e.Source, &e.Message); err != nil {
			return nil, err
		}
		e.Time = time.UnixMicro(micros)
		out = append(out, e)
	}
	return out, rows.Err()
}

// DeleteOlderThan removes rows past cutoff in batches of batchSize. Batching
// keeps any single DELETE's write-lock hold time short and bounded, so a
// large backlog (e.g. after the collector was offline for a while) can never
// stall an in-progress insert or a reader for long.
func (s *Store) DeleteOlderThan(cutoff time.Time, batchSize int) (int64, error) {
	var total int64
	for {
		res, err := s.db.Exec(
			`DELETE FROM logs WHERE id IN (SELECT id FROM logs WHERE time < ? LIMIT ?)`,
			cutoff.UnixMicro(), batchSize,
		)
		if err != nil {
			return total, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, err
		}
		total += n
		if n < int64(batchSize) {
			return total, nil
		}
	}
}

// SetState and GetState persist small collector bookkeeping values (the
// journald cursor) across restarts.
func (s *Store) SetState(key, value string) error {
	_, err := s.db.Exec(
		`INSERT INTO collector_state (key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key, value,
	)
	return err
}

func (s *Store) GetState(key string) (string, bool, error) {
	var value string
	err := s.db.QueryRow(`SELECT value FROM collector_state WHERE key = ?`, key).Scan(&value)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return value, true, nil
}
