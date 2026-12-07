-- Generated from the collector's store.Open by
-- collector/internal/store/schema_file_test.go. Do not edit by hand.

CREATE TABLE collector_state (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);

CREATE TABLE incidents (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	start_time INTEGER NOT NULL, -- unix microseconds, UTC
	end_time   INTEGER NOT NULL,
	kind       TEXT NOT NULL,
	unit       TEXT NOT NULL DEFAULT '',
	summary    TEXT NOT NULL,
	details    TEXT NOT NULL DEFAULT '', -- JSON object
	report     TEXT NOT NULL DEFAULT ''  -- folded raw lines
);

CREATE TABLE logs (
	id       INTEGER PRIMARY KEY AUTOINCREMENT,
	time     INTEGER NOT NULL, -- unix microseconds, UTC
	severity INTEGER NOT NULL, -- syslog priority, 0-7
	source   TEXT NOT NULL,    -- 'kernel' or 'journald'
	unit     TEXT NOT NULL DEFAULT '', -- systemd unit, '' if none
	message  TEXT NOT NULL,
	pattern  TEXT NOT NULL DEFAULT '', -- recognized failure, '' if none
	details  TEXT NOT NULL DEFAULT '', -- JSON object of extracted fields, '' if none
	incident_id INTEGER NOT NULL DEFAULT 0 -- incidents.id, 0 if none
);

CREATE VIRTUAL TABLE logs_fts USING fts5(
	message,
	content='logs',
	content_rowid='id'
);

CREATE INDEX idx_incidents_kind_time ON incidents(kind, start_time);

CREATE INDEX idx_incidents_time ON incidents(start_time);

CREATE INDEX idx_incidents_unit_time ON incidents(unit, start_time);

CREATE INDEX idx_logs_incident ON logs(incident_id);

CREATE INDEX idx_logs_pattern_time ON logs(pattern, time);

CREATE INDEX idx_logs_severity_time ON logs(severity, time);

CREATE INDEX idx_logs_time ON logs(time);

CREATE INDEX idx_logs_unit_severity_time ON logs(unit, severity, time);

CREATE TRIGGER logs_ad AFTER DELETE ON logs BEGIN
	INSERT INTO logs_fts(logs_fts, rowid, message) VALUES('delete', old.id, old.message);
END;

CREATE TRIGGER logs_ai AFTER INSERT ON logs BEGIN
	INSERT INTO logs_fts(rowid, message) VALUES (new.id, new.message);
END;

CREATE TRIGGER logs_au AFTER UPDATE OF message ON logs BEGIN
	INSERT INTO logs_fts(logs_fts, rowid, message) VALUES('delete', old.id, old.message);
	INSERT INTO logs_fts(rowid, message) VALUES (new.id, new.message);
END;

PRAGMA user_version = 3;
