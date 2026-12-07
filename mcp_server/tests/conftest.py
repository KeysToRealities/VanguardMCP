"""A temporary database shaped like the collector's (schema version 3).

The Go collector owns the real schema (collector/internal/store); this copies
only what the server reads, so the Python tests run without Go.
"""

from __future__ import annotations

import json
import sqlite3
from collections.abc import Callable
from datetime import UTC, datetime
from pathlib import Path

import pytest

NOW = datetime(2026, 12, 7, 14, 0, tzinfo=UTC)

SCHEMA = """
CREATE TABLE logs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    time INTEGER NOT NULL, severity INTEGER NOT NULL, source TEXT NOT NULL,
    unit TEXT NOT NULL DEFAULT '', message TEXT NOT NULL,
    pattern TEXT NOT NULL DEFAULT '', details TEXT NOT NULL DEFAULT '',
    incident_id INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE collector_state (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE incidents (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    start_time INTEGER NOT NULL, end_time INTEGER NOT NULL,
    kind TEXT NOT NULL, unit TEXT NOT NULL DEFAULT '',
    summary TEXT NOT NULL, details TEXT NOT NULL DEFAULT '', report TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_incidents_time ON incidents(start_time);
CREATE INDEX idx_incidents_kind_time ON incidents(kind, start_time);
CREATE INDEX idx_incidents_unit_time ON incidents(unit, start_time);
"""


def micros(t: datetime | None) -> str:
    return "" if t is None else str(int(t.timestamp() * 1_000_000))


@pytest.fixture
def make_db(tmp_path: Path) -> Callable[..., Path]:
    """make_db(version=3, state={key: datetime|None|str}, incidents=[{...}]) -> path."""

    def make(
        version: int = 3, state: dict | None = None, incidents: list[dict] | None = None
    ) -> Path:
        path = tmp_path / "sentinel.db"
        conn = sqlite3.connect(path)
        conn.execute("PRAGMA journal_mode=WAL")
        conn.executescript(SCHEMA)
        conn.execute(f"PRAGMA user_version = {version}")
        for key, value in (state or {}).items():
            v = value if isinstance(value, str) else micros(value)
            conn.execute("INSERT INTO collector_state VALUES (?, ?)", (key, v))
        for inc in incidents or []:
            at = micros(inc["at"])
            conn.execute(
                "INSERT INTO incidents (start_time, end_time, kind, unit, summary, details)"
                " VALUES (?, ?, ?, ?, ?, ?)",
                (
                    at,
                    at,
                    inc["kind"],
                    inc.get("unit", ""),
                    inc["summary"],
                    json.dumps(inc["details"]) if inc.get("details") else "",
                ),
            )
        conn.commit()
        conn.close()
        return path

    return make
