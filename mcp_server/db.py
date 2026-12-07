"""Read-only access to the collector's SQLite database.

The MCP server never writes: every connection is opened with mode=ro, so
even a bug can't change what the collector stored. WAL mode means these
reads never wait on the collector's writes.
"""

from __future__ import annotations

import os
import sqlite3
from dataclasses import dataclass
from datetime import UTC, datetime, timedelta
from pathlib import Path

# The collector sets PRAGMA user_version once its migrations have run.
# Version 3 has logs, incidents, the full-text index and collector_state.
MIN_SCHEMA_VERSION = 3

# The collector writes a heartbeat every 30s; older than this means it has
# stopped or is stuck.
HEARTBEAT_STALE = timedelta(minutes=2)

# Kernel messages are rarer than service logs, so only a long silence while
# other entries keep arriving is suspicious.
KERNEL_SILENCE = timedelta(hours=24)
RECENT_ACTIVITY = timedelta(hours=1)

# Keys in collector_state written by the collector's WriteHeartbeat
# (collector/internal/store/store.go). Values are unix microseconds or "".
HEARTBEAT_KEY = "heartbeat_at"
NEWEST_ENTRY_KEY = "newest_entry_at"
LAST_KERNEL_KEY = "last_kernel_at"

SETUP_HINT = (
    "Start it with `systemctl --user start vanguard-collector` "
    "(see the README for first-time setup)."
)


class DatabaseUnavailable(Exception):
    """The database can't be used; the message says why and how to fix it."""


def default_db_path() -> Path:
    """VANGUARD_DB if set, else where the collector's user service writes."""
    if env := os.environ.get("VANGUARD_DB"):
        return Path(env).expanduser()
    state = os.environ.get("XDG_STATE_HOME") or Path.home() / ".local" / "state"
    return Path(state) / "vanguard" / "sentinel.db"


def connect(path: Path | None = None) -> sqlite3.Connection:
    """Open the database read-only and check it's new enough to query."""
    path = path or default_db_path()
    if not path.exists():
        raise DatabaseUnavailable(
            f"No VanGuardMCP database at {path}. The collector hasn't run yet "
            f"on this machine, or VANGUARD_DB points to the wrong file. {SETUP_HINT}"
        )
    try:
        conn = sqlite3.connect(f"{path.resolve().as_uri()}?mode=ro", uri=True)
        version = conn.execute("PRAGMA user_version").fetchone()[0]
    except sqlite3.Error as e:
        raise DatabaseUnavailable(f"Can't read the VanGuardMCP database at {path}: {e}") from e
    if version < MIN_SCHEMA_VERSION:
        conn.close()
        raise DatabaseUnavailable(
            f"The database at {path} was made by an older collector (schema "
            f"version {version}, need {MIN_SCHEMA_VERSION}). Rebuild and restart "
            "the collector; it upgrades the database on start."
        )
    conn.row_factory = sqlite3.Row
    return conn


def _state_time(conn: sqlite3.Connection, key: str) -> tuple[bool, datetime | None]:
    """(found, time) for a heartbeat key; time is None when stored as ""."""
    row = conn.execute("SELECT value FROM collector_state WHERE key = ?", (key,)).fetchone()
    if row is None:
        return False, None
    if row[0] == "":
        return True, None
    return True, datetime.fromtimestamp(int(row[0]) / 1e6, tz=UTC)


def describe_time(t: datetime, now: datetime) -> str:
    """Local time plus how long ago, e.g. "Dec 7 14:02 (3 min ago)"."""
    local = t.astimezone()
    return f"{local:%b} {local.day} {local:%H:%M} ({ago(now - t)})"


def ago(d: timedelta) -> str:
    s = max(int(d.total_seconds()), 0)
    if s < 60:
        return "just now"
    if s < 3600:
        return f"{s // 60} min ago"
    if s < 86400:
        return f"{s // 3600} h ago"
    days = s // 86400
    return f"{days} day{'s' if days != 1 else ''} ago"


@dataclass
class Freshness:
    warnings: list[str]


def freshness(conn: sqlite3.Connection, now: datetime | None = None) -> Freshness:
    """Warnings the tools add to every answer when the data may be incomplete."""
    now = now or datetime.now(UTC)
    warnings: list[str] = []

    found, beat = _state_time(conn, HEARTBEAT_KEY)
    if not found or beat is None:
        warnings.append(
            "Warning: the collector has never recorded a heartbeat, so it may be "
            "an older version or not running. Results may be out of date. "
            "Rebuild and restart the collector."
        )
    elif now - beat > HEARTBEAT_STALE:
        warnings.append(
            f"Warning: the collector last ran {describe_time(beat, now)}. "
            f"Nothing after that is recorded. {SETUP_HINT}"
        )

    _, newest = _state_time(conn, NEWEST_ENTRY_KEY)
    _, kernel = _state_time(conn, LAST_KERNEL_KEY)
    other_entries_arriving = newest is not None and now - newest <= RECENT_ACTIVITY
    if other_entries_arriving and (kernel is None or now - kernel > KERNEL_SILENCE):
        when = "ever" if kernel is None else f"since {describe_time(kernel, now)}"
        warnings.append(
            f"Warning: no kernel messages have been stored {when}, while other "
            "entries keep arriving. Kernel failures (OOM kills, segfaults) may be "
            "missing, for example if the collector's user can't read the system "
            "journal (add it to the systemd-journal group)."
        )
    return Freshness(warnings)
