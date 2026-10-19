// Package store owns the SQLite database that backs VanGuardMCP: schema,
// writes, and the queries the MCP server (and this collector) need. WAL mode
// is enabled so the Python MCP server can read concurrently while this
// process keeps writing, without either side blocking the other.
package store

import (
	"database/sql"
	"fmt"
	"sort"
	"time"

	_ "modernc.org/sqlite"
)

// LogEntry is one normalized record, regardless of which collector produced
// it (journald today; kmsg and others later). Severity follows syslog
// convention: 0 (emerg) is most severe, 7 (debug) is least. Unit is the
// systemd unit that emitted the entry (e.g. "nginx.service"), or empty for
// entries with no unit, such as kernel messages.
type LogEntry struct {
	ID       int64
	Time     time.Time
	Severity int
	Source   string
	Unit     string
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
	unit     TEXT NOT NULL DEFAULT '', -- systemd unit, '' if none
	message  TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_logs_time ON logs(time);
CREATE INDEX IF NOT EXISTS idx_logs_severity_time ON logs(severity, time);

-- External-content FTS index over message text, kept in sync by triggers so
-- query_logs (Sprint 3) can do full-text search without scanning logs.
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
	if err := migrate(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}
	return &Store{db: db}, nil
}

// migrate upgrades databases created before a column existed. CREATE TABLE IF
// NOT EXISTS leaves an existing table untouched, so new columns have to be
// added here; the indexes over them are created afterwards for the same
// reason, since they would fail against a table still missing the column.
func migrate(db *sql.DB) error {
	var hasUnit bool
	err := db.QueryRow(
		`SELECT COUNT(*) > 0 FROM pragma_table_info('logs') WHERE name = 'unit'`,
	).Scan(&hasUnit)
	if err != nil {
		return err
	}
	if !hasUnit {
		if _, err := db.Exec(`ALTER TABLE logs ADD COLUMN unit TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	// Query looks up one (unit, severity) pair at a time, so the unit index
	// leads with both; (unit, time) left SQLite filtering severity row by row.
	// The old index is dropped once its replacement exists.
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_logs_unit_severity_time ON logs(unit, severity, time)`); err != nil {
		return err
	}
	_, err = db.Exec(`DROP INDEX IF EXISTS idx_logs_unit_time`)
	return err
}

func (s *Store) Close() error {
	return s.db.Close()
}

const setStateSQL = `INSERT INTO collector_state (key, value) VALUES (?, ?)
	ON CONFLICT(key) DO UPDATE SET value = excluded.value`

// InsertBatch writes entries and saves a collector state value (the journald
// resume cursor) in one transaction. Committing them together means a crash
// leaves either both or neither on disk, so a restart never replays rows that
// were already stored. One commit per batch instead of two per row is also
// what keeps write cost flat when the journal is busy.
func (s *Store) InsertBatch(entries []LogEntry, stateKey, stateValue string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() // no-op once committed

	stmt, err := tx.Prepare(
		`INSERT INTO logs (time, severity, source, unit, message) VALUES (?, ?, ?, ?, ?)`,
	)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, e := range entries {
		if _, err := stmt.Exec(e.Time.UnixMicro(), e.Severity, e.Source, e.Unit, e.Message); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(setStateSQL, stateKey, stateValue); err != nil {
		return err
	}
	return tx.Commit()
}

// Query returns log rows in [since, until] with severity at least as severe
// as maxSeverity (i.e. severity <= maxSeverity), newest first. A non-empty
// unit restricts results to that systemd unit.
//
// It runs one query per severity level and merges the results rather than
// a single "severity <= ?" query. With a range on severity, SQLite walks
// idx_logs_time and checks severity row by row, which is fast when matches
// are common but scans the whole time range when they're rare: a week of
// critical-only logs took ~1.8s at 1M rows. An equality on severity lets
// each query read idx_logs_severity_time already in time order and stop
// after limit rows, so every case stays in the low milliseconds. Severity
// is syslog 0-7, so this is at most 8 small queries.
func (s *Store) Query(since, until time.Time, maxSeverity int, unit string, limit int) ([]LogEntry, error) {
	maxSeverity = min(maxSeverity, 7)
	q := querySQL(unit != "")

	var out []LogEntry
	for sev := 0; sev <= maxSeverity; sev++ {
		args := []any{sev, since.UnixMicro(), until.UnixMicro()}
		if unit != "" {
			args = append(args, unit)
		}
		args = append(args, limit)
		if err := s.queryInto(&out, q, args...); err != nil {
			return nil, err
		}
	}

	// Each level is already newest-first; merge them and keep the newest
	// limit overall. id breaks ties so results are stable.
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Time.Equal(out[j].Time) {
			return out[i].Time.After(out[j].Time)
		}
		return out[i].ID > out[j].ID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// querySQL is the per-severity query Query runs, kept separate so tests can
// check its plan. Parameters: severity, since, until, [unit,] limit.
func querySQL(byUnit bool) string {
	if !byUnit {
		return `SELECT id, time, severity, source, unit, message FROM logs
		 WHERE severity = ? AND time >= ? AND time <= ?
		 ORDER BY time DESC LIMIT ?`
	}
	// Left to itself SQLite picks idx_logs_severity_time here and checks
	// unit row by row, which is slow for a quiet unit on a busy system.
	// migrate always creates this index, so naming it is safe.
	return `SELECT id, time, severity, source, unit, message FROM logs
		 INDEXED BY idx_logs_unit_severity_time
		 WHERE severity = ? AND time >= ? AND time <= ? AND unit = ?
		 ORDER BY time DESC LIMIT ?`
}

func (s *Store) queryInto(out *[]LogEntry, q string, args ...any) error {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var e LogEntry
		var micros int64
		if err := rows.Scan(&e.ID, &micros, &e.Severity, &e.Source, &e.Unit, &e.Message); err != nil {
			return err
		}
		e.Time = time.UnixMicro(micros)
		*out = append(*out, e)
	}
	return rows.Err()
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
	_, err := s.db.Exec(setStateSQL, key, value)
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
