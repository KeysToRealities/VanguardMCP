"""Temporary databases with the collector's exact schema, built from schema.sql."""

from __future__ import annotations

import itertools
import json
import sqlite3
from collections.abc import Callable
from datetime import UTC, datetime
from pathlib import Path

import pytest

NOW = datetime(2026, 12, 7, 14, 0, tzinfo=UTC)

# The collector's real schema, generated from Go by
# collector/internal/store/schema_file_test.go (which fails if it drifts).
SCHEMA = (Path(__file__).parent / "schema.sql").read_text()


def micros(t: datetime | None) -> str:
    return "" if t is None else str(int(t.timestamp() * 1_000_000))


@pytest.fixture
def make_db(tmp_path: Path) -> Callable[..., Path]:
    """make_db(version=3, state={key: time}, incidents=[{...}], logs=[{...}]) -> path."""

    made = itertools.count(1)

    def make(
        version: int = 3,
        state: dict | None = None,
        incidents: list[dict] | None = None,
        logs: list[dict] | None = None,
        boots: list[dict] | None = None,
    ) -> Path:
        path = tmp_path / f"sentinel-{next(made)}.db"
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
                "INSERT INTO incidents (start_time, end_time, kind, unit, summary, details, report)"
                " VALUES (?, ?, ?, ?, ?, ?, ?)",
                (
                    at,
                    at,
                    inc["kind"],
                    inc.get("unit", ""),
                    inc["summary"],
                    json.dumps(inc["details"]) if inc.get("details") else "",
                    inc.get("report", ""),
                ),
            )
        for line in logs or []:
            conn.execute(
                "INSERT INTO logs (time, severity, source, unit, message, incident_id)"
                " VALUES (?, ?, ?, ?, ?, ?)",
                (
                    micros(line["at"]),
                    line.get("severity", 6),
                    line.get("source", "journald"),
                    line.get("unit", ""),
                    line["message"],
                    line.get("incident", 0),
                ),
            )
        for b in boots or []:
            conn.execute(
                "INSERT INTO boots (boot_id, first_time, last_time, state) VALUES (?, ?, ?, ?)",
                (b["id"], micros(b["first"]), micros(b["last"]), b.get("state", "")),
            )
        conn.commit()
        conn.close()
        return path

    return make
