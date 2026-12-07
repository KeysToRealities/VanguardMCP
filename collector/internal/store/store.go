// Package store owns the SQLite database that backs VanGuardMCP: schema,
// writes, and the queries the MCP server (and this collector) need. WAL mode
// is enabled so the Python MCP server can read concurrently while this
// process keeps writing, without either side blocking the other.
package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"time"

	_ "modernc.org/sqlite"
)

// LogEntry is one normalized record. Severity follows syslog convention: 0
// (emerg) is most severe, 7 (debug) is least. Source is "kernel" for kernel
// messages and "journald" for everything else in the journal. Unit is the
// systemd unit that emitted the entry (e.g. "nginx.service"), or empty for
// entries with no unit, such as kernel messages. Pattern names a recognized
// failure ("oom_kill", "service_failed", ...) or is empty, and Details holds
// what was extracted from the message for it (pid, process, unit, port...).
type LogEntry struct {
	ID       int64
	Time     time.Time
	Severity int
	Source   string
	Unit     string
	Message  string
	Pattern  string
	Details  map[string]string
	BootID   string // journald's _BOOT_ID; '' when written without one
	// IncidentID links the row to the incident it's part of (0 if none).
	IncidentID int64
}

type Store struct {
	db *sql.DB
}

const schema = `
CREATE TABLE IF NOT EXISTS logs (
	id       INTEGER PRIMARY KEY AUTOINCREMENT,
	time     INTEGER NOT NULL, -- unix microseconds, UTC
	severity INTEGER NOT NULL, -- syslog priority, 0-7
	source   TEXT NOT NULL,    -- 'kernel' or 'journald'
	unit     TEXT NOT NULL DEFAULT '', -- systemd unit, '' if none
	message  TEXT NOT NULL,
	pattern  TEXT NOT NULL DEFAULT '', -- recognized failure, '' if none
	details  TEXT NOT NULL DEFAULT '', -- JSON object of extracted fields, '' if none
	incident_id INTEGER NOT NULL DEFAULT 0, -- incidents.id, 0 if none
	boot_id  TEXT NOT NULL DEFAULT '' -- journald _BOOT_ID; 'unknown' if it couldn't be matched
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
` + updateTrigger + `

` + incidentsSchema + bootsSchema + `
-- Small key/value table for collector bookkeeping: the journald resume
-- cursor, the version of the pattern rules rows were tagged with, and how
-- far incident linking has got.
CREATE TABLE IF NOT EXISTS collector_state (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
`

// updateTrigger re-indexes a row's text only when its message changes, so
// tagging rows with a pattern doesn't rewrite the full-text index.
const updateTrigger = `
CREATE TRIGGER IF NOT EXISTS logs_au AFTER UPDATE OF message ON logs BEGIN
	INSERT INTO logs_fts(logs_fts, rowid, message) VALUES('delete', old.id, old.message);
	INSERT INTO logs_fts(rowid, message) VALUES (new.id, new.message);
END;`

// schemaVersion is stored in PRAGMA user_version once every migration up to
// it has run.
const schemaVersion = 4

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
		_ = db.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	if err := migrate(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}
	return &Store{db: db}, nil
}

// migrate upgrades databases created by earlier versions. CREATE TABLE IF NOT
// EXISTS leaves an existing table untouched, so new columns have to be added
// here, and the indexes over them created afterwards, since they would fail
// against a table still missing the column. Each step is safe to re-run, and
// a fresh database passes through them as no-ops.
func migrate(db *sql.DB) error {
	var version int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	if version >= schemaVersion {
		return nil
	}

	// v1: unit column. Query looks up one (unit, severity) pair at a time, so
	// the unit index leads with both; the older (unit, time) index left SQLite
	// filtering severity row by row.
	if err := addColumn(db, "unit", `TEXT NOT NULL DEFAULT ''`); err != nil {
		return err
	}
	if _, err := db.Exec(`
		CREATE INDEX IF NOT EXISTS idx_logs_unit_severity_time ON logs(unit, severity, time);
		DROP INDEX IF EXISTS idx_logs_unit_time;
	`); err != nil {
		return err
	}

	// v2: recognized failure patterns, and kernel messages stored under their
	// own source instead of "journald".
	if err := addColumn(db, "pattern", `TEXT NOT NULL DEFAULT ''`); err != nil {
		return err
	}
	if err := addColumn(db, "details", `TEXT NOT NULL DEFAULT ''`); err != nil {
		return err
	}
	if _, err := db.Exec(`
		CREATE INDEX IF NOT EXISTS idx_logs_pattern_time ON logs(pattern, time);
		DROP TRIGGER IF EXISTS logs_au;
	` + updateTrigger + `
		UPDATE logs SET source = 'kernel'
		 WHERE source = 'journald' AND unit = '' AND message LIKE 'kernel: %';
	`); err != nil {
		return err
	}

	// v3: incidents. The table itself is in the schema; rows gain a link.
	if err := addColumn(db, "incident_id", `INTEGER NOT NULL DEFAULT 0`); err != nil {
		return err
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_logs_incident ON logs(incident_id)`); err != nil {
		return err
	}

	// v4: boot tracking. The boots table is in the schema; rows gain their
	// boot, filled in for older rows by BackfillBoots.
	if err := addColumn(db, "boot_id", `TEXT NOT NULL DEFAULT ''`); err != nil {
		return err
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_logs_boot_time ON logs(boot_id, time)`); err != nil {
		return err
	}

	_, err := db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, schemaVersion))
	return err
}

func addColumn(db *sql.DB, name, def string) error {
	var exists bool
	err := db.QueryRow(
		`SELECT COUNT(*) > 0 FROM pragma_table_info('logs') WHERE name = ?`, name,
	).Scan(&exists)
	if err != nil || exists {
		return err
	}
	_, err = db.Exec(`ALTER TABLE logs ADD COLUMN ` + name + ` ` + def)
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
	defer func() { _ = tx.Rollback() }() // no-op once committed

	stmt, err := tx.Prepare(
		`INSERT INTO logs (time, severity, source, unit, message, pattern, details, boot_id)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
	)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()

	for _, e := range entries {
		details, err := encodeDetails(e.Details)
		if err != nil {
			return err
		}
		if _, err := stmt.Exec(e.Time.UnixMicro(), e.Severity, e.Source, e.Unit, e.Message, e.Pattern, details, e.BootID); err != nil {
			return err
		}
	}
	if err := trackBoots(tx, entries); err != nil {
		return err
	}
	if _, err := tx.Exec(setStateSQL, stateKey, stateValue); err != nil {
		return err
	}
	return tx.Commit()
}

// encodeDetails stores no details as ” rather than '{}' or 'null', so
// "has details" is a plain empty-string check for readers.
func encodeDetails(d map[string]string) (string, error) {
	if len(d) == 0 {
		return "", nil
	}
	b, err := json.Marshal(d) // keys come out sorted, so equal maps encode equally
	return string(b), err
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

const selectColumns = `SELECT id, time, severity, source, unit, message, pattern, details, incident_id FROM logs`

// querySQL is the per-severity query Query runs, kept separate so tests can
// check its plan. Parameters: severity, since, until, [unit,] limit.
func querySQL(byUnit bool) string {
	if !byUnit {
		return selectColumns + `
		 WHERE severity = ? AND time >= ? AND time <= ?
		 ORDER BY time DESC LIMIT ?`
	}
	// Left to itself SQLite picks idx_logs_severity_time here and checks
	// unit row by row, which is slow for a quiet unit on a busy system.
	// migrate always creates this index, so naming it is safe.
	return selectColumns + `
		 INDEXED BY idx_logs_unit_severity_time
		 WHERE severity = ? AND time >= ? AND time <= ? AND unit = ?
		 ORDER BY time DESC LIMIT ?`
}

// QueryPattern returns rows in [since, until] tagged with pattern, newest
// first, or rows tagged with any pattern when pattern is "".
func (s *Store) QueryPattern(since, until time.Time, pattern string, limit int) ([]LogEntry, error) {
	var out []LogEntry
	err := s.queryInto(&out, patternSQL(pattern != ""), patternArgs(since, until, pattern, limit)...)
	return out, err
}

// patternSQL is QueryPattern's query, kept separate so tests can check its
// plan. Tagged rows are a tiny fraction of the table, so both forms read
// idx_logs_pattern_time; "any pattern" is the index range pattern > ”.
// Parameters: [pattern,] since, until, limit.
func patternSQL(byName bool) string {
	if byName {
		return selectColumns + `
		 WHERE pattern = ? AND time >= ? AND time <= ?
		 ORDER BY time DESC LIMIT ?`
	}
	return selectColumns + `
		 INDEXED BY idx_logs_pattern_time
		 WHERE pattern > '' AND time >= ? AND time <= ?
		 ORDER BY time DESC LIMIT ?`
}

func patternArgs(since, until time.Time, pattern string, limit int) []any {
	args := []any{since.UnixMicro(), until.UnixMicro(), limit}
	if pattern != "" {
		args = append([]any{pattern}, args...)
	}
	return args
}

func (s *Store) queryInto(out *[]LogEntry, q string, args ...any) error {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var e LogEntry
		var micros int64
		var details string
		if err := rows.Scan(&e.ID, &micros, &e.Severity, &e.Source, &e.Unit, &e.Message, &e.Pattern, &details, &e.IncidentID); err != nil {
			return err
		}
		e.Time = time.UnixMicro(micros)
		if details != "" {
			if err := json.Unmarshal([]byte(details), &e.Details); err != nil {
				return fmt.Errorf("row %d details: %w", e.ID, err)
			}
		}
		*out = append(*out, e)
	}
	return rows.Err()
}

// NewestTime returns the timestamp of the most recent stored row, or false
// when the table is empty.
func (s *Store) NewestTime() (time.Time, bool, error) {
	var micros sql.NullInt64
	if err := s.db.QueryRow(`SELECT MAX(time) FROM logs`).Scan(&micros); err != nil {
		return time.Time{}, false, err
	}
	if !micros.Valid {
		return time.Time{}, false, nil
	}
	return time.UnixMicro(micros.Int64), true, nil
}

// Detector names the failure pattern a row matches; see package patterns.
type Detector func(source, unit, message string) (string, map[string]string)

const patternsVersionKey = "patterns_version"

// RetagPatterns runs detect over every stored row and updates its pattern
// and details where they differ, then records version. It does nothing when
// rows were already tagged with this version, so it only costs time after
// the rules change or on a database from before patterns existed. Rows are
// processed in chunks, each in its own short transaction. It returns how
// many rows changed.
func (s *Store) RetagPatterns(version string, detect Detector) (int, error) {
	if cur, found, err := s.GetState(patternsVersionKey); err != nil || (found && cur == version) {
		return 0, err
	}

	type row struct {
		id                                      int64
		source, unit, message, pattern, details string
	}
	const chunk = 2000
	changed := 0
	var lastID int64
	for {
		rows, err := s.db.Query(
			`SELECT id, source, unit, message, pattern, details FROM logs
			 WHERE id > ? ORDER BY id LIMIT ?`, lastID, chunk,
		)
		if err != nil {
			return changed, err
		}
		var batch []row
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.id, &r.source, &r.unit, &r.message, &r.pattern, &r.details); err != nil {
				_ = rows.Close()
				return changed, err
			}
			batch = append(batch, r)
		}
		_ = rows.Close()
		if err := rows.Err(); err != nil {
			return changed, err
		}
		if len(batch) == 0 {
			break
		}
		lastID = batch[len(batch)-1].id

		tx, err := s.db.Begin()
		if err != nil {
			return changed, err
		}
		for _, r := range batch {
			pattern, d := detect(r.source, r.unit, r.message)
			details, err := encodeDetails(d)
			if err != nil {
				_ = tx.Rollback()
				return changed, err
			}
			if pattern == r.pattern && details == r.details {
				continue
			}
			if _, err := tx.Exec(`UPDATE logs SET pattern = ?, details = ? WHERE id = ?`, pattern, details, r.id); err != nil {
				_ = tx.Rollback()
				return changed, err
			}
			changed++
		}
		if err := tx.Commit(); err != nil {
			return changed, err
		}
	}
	return changed, s.SetState(patternsVersionKey, version)
}

// DeleteOlderThan removes rows past cutoff in batches of batchSize, then the
// incidents that ended before it. Batching keeps any single DELETE's
// write-lock hold time short and bounded, so a large backlog (e.g. after the
// collector was offline for a while) can never stall an in-progress insert
// or a reader for long. It returns how many log rows were removed.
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
			// Incidents and boots are few, so one statement each is enough.
			if _, err := s.db.Exec(`DELETE FROM incidents WHERE end_time < ?`, cutoff.UnixMicro()); err != nil {
				return total, err
			}
			_, err := s.db.Exec(`DELETE FROM boots WHERE last_time < ?`, cutoff.UnixMicro())
			return total, err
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

// Keys the heartbeat writes to collector_state, read by the MCP server.
// Values are unix microseconds (like logs.time), or "" for "never".
const (
	HeartbeatKey   = "heartbeat_at"
	NewestEntryKey = "newest_entry_at"
	LastKernelKey  = "last_kernel_at"
)

// WriteHeartbeat records that the collector is alive at now, together with
// the time of the newest stored row and of the newest stored kernel row
// (lastKernel; zero if none yet). The three values are written in one
// transaction so a reader never sees a mix of old and new ones.
func (s *Store) WriteHeartbeat(now, lastKernel time.Time) error {
	// Read before Begin: the pool has a single connection, so a query
	// outside the transaction while it's open would wait forever.
	newest, found, err := s.NewestTime()
	if err != nil {
		return fmt.Errorf("read newest entry: %w", err)
	}
	if !found {
		newest = time.Time{}
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op once committed

	for _, kv := range [...]struct {
		key string
		at  time.Time
	}{
		{HeartbeatKey, now},
		{NewestEntryKey, newest},
		{LastKernelKey, lastKernel},
	} {
		if _, err := tx.Exec(setStateSQL, kv.key, formatMicros(kv.at)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// NewestKernelTime returns the time of the newest stored kernel row, or the
// zero time if there is none. source has no index, so this scans the table:
// it's for seeding LastKernelKey once, not for every heartbeat.
func (s *Store) NewestKernelTime() (time.Time, error) {
	var micros sql.NullInt64
	err := s.db.QueryRow(`SELECT MAX(time) FROM logs WHERE source = 'kernel'`).Scan(&micros)
	if err != nil || !micros.Valid {
		return time.Time{}, err
	}
	return time.UnixMicro(micros.Int64), nil
}

// ReadTimeState returns a time saved by WriteHeartbeat, or the zero time when
// the key is missing or empty.
func (s *Store) ReadTimeState(key string) (time.Time, error) {
	v, found, err := s.GetState(key)
	if err != nil || !found || v == "" {
		return time.Time{}, err
	}
	micros, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse %s=%q: %w", key, v, err)
	}
	return time.UnixMicro(micros), nil
}

func formatMicros(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return strconv.FormatInt(t.UnixMicro(), 10)
}
