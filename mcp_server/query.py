"""query_logs: find what went wrong, incidents first.

Pure functions over a read-only connection, so tests can call them with a
fixed "now" and a temporary database. server.py wraps them as MCP tools.
"""

from __future__ import annotations

import json
import re
import sqlite3
from dataclasses import dataclass, field
from datetime import UTC, datetime, timedelta

from mcp_server.db import ago, describe_time

KINDS = ("oom_kill", "segfault", "core_dump", "service_failed")

DEFAULT_LIMIT = 20
MAX_LIMIT = 200
SUMMARY_MAX = 300
DETAIL_MAX = 120

# Details already shown elsewhere in the answer, or only useful to the collector.
HIDDEN_DETAILS = {"unit", "last_output", "context_lines"}


class BadQuery(ValueError):
    """An argument the agent can fix; the message says how."""


# --- time windows ----------------------------------------------------------

_RELATIVE = re.compile(r"^\s*(\d+)\s*(m|min|h|d|w)\s*$", re.IGNORECASE)
_UNITS = {"m": "minutes", "min": "minutes", "h": "hours", "d": "days", "w": "weeks"}
_ABSOLUTE = ("%Y-%m-%d %H:%M:%S", "%Y-%m-%d %H:%M", "%Y-%m-%dT%H:%M", "%Y-%m-%d")


def parse_time(value: str, now: datetime) -> datetime:
    """ "30m", "6h", "2d", "1w" back from now, or a local date/time.

    Absolute times are read in the machine's local time zone, which is how a
    developer reads the clock.
    """
    value = value.strip()
    if m := _RELATIVE.match(value):
        return now - timedelta(**{_UNITS[m.group(2).lower()]: int(m.group(1))})
    if value.lower() == "boot":
        raise BadQuery(
            'since="boot" needs boot tracking, which the collector doesn\'t record yet. '
            'Use a time window such as "6h" instead.'
        )
    for fmt in _ABSOLUTE:
        try:
            return datetime.strptime(value, fmt).astimezone()
        except ValueError:
            continue
    raise BadQuery(
        f'Can\'t read the time "{value}". Use a window back from now ("30m", "6h", "2d", '
        '"1w") or a local date and time ("2026-12-07 14:00" or "2026-12-07").'
    )


def window(since: str, until: str, now: datetime) -> tuple[datetime, datetime]:
    start = parse_time(since, now)
    end = parse_time(until, now) if until.strip() else now
    if start >= end:
        raise BadQuery(f'since ("{since}") must be before until ("{until or "now"}").')
    return start, end


# --- incidents -------------------------------------------------------------


@dataclass
class Incident:
    id: int
    start: datetime
    kind: str
    unit: str
    summary: str
    details: dict[str, str] = field(default_factory=dict)


def _micros(t: datetime) -> int:
    return int(t.timestamp() * 1_000_000)


def _from_micros(us: int) -> datetime:
    return datetime.fromtimestamp(us / 1e6, tz=UTC)


def unit_names(service: str) -> list[str]:
    """Match "myapp" as well as "myapp.service", as developers type both."""
    service = service.strip()
    if not service:
        return []
    if "." in service:
        return [service]
    return [service, f"{service}.service"]


def find_incidents(
    conn: sqlite3.Connection,
    start: datetime,
    end: datetime,
    service: str = "",
    kind: str = "",
    limit: int = DEFAULT_LIMIT,
) -> tuple[list[Incident], int]:
    """Newest first, at most limit, plus how many matched in total.

    Every filter uses an index on incidents (time, kind+time or unit+time).
    """
    where = ["start_time >= ?", "start_time <= ?"]
    args: list[object] = [_micros(start), _micros(end)]
    if units := unit_names(service):
        where.append(f"unit IN ({','.join('?' * len(units))})")
        args += units
    if kind:
        where.append("kind = ?")
        args.append(kind)
    cond = " AND ".join(where)

    total = conn.execute(f"SELECT COUNT(*) FROM incidents WHERE {cond}", args).fetchone()[0]
    rows = conn.execute(
        f"SELECT id, start_time, kind, unit, summary, details FROM incidents "
        f"WHERE {cond} ORDER BY start_time DESC, id DESC LIMIT ?",
        [*args, limit],
    ).fetchall()
    out = []
    for r in rows:
        try:
            details = json.loads(r[5]) if r[5] else {}
        except json.JSONDecodeError:
            details = {}
        out.append(Incident(r[0], _from_micros(r[1]), r[2], r[3], r[4], details))
    return out, total


# --- formatting ------------------------------------------------------------


def _shorten(text: str, limit: int) -> tuple[str, bool]:
    text = " ".join(text.split())
    if len(text) <= limit:
        return text, False
    return text[: limit - 1].rstrip() + "…", True


def _details_line(details: dict[str, str], summary: str) -> tuple[str, bool]:
    """Facts the summary doesn't already state, e.g. the exact memory numbers."""
    parts, cut = [], False
    for key in sorted(details):
        if key in HIDDEN_DETAILS or str(details[key]) in summary:
            continue
        value, was_cut = _shorten(str(details[key]), DETAIL_MAX)
        cut |= was_cut
        parts.append(f"{key.replace('_', ' ')} {value}")
    return ", ".join(parts), cut


def _group(incidents: list[Incident]) -> list[list[Incident]]:
    """Group repeats of the same failure (kind and unit), newest group first.

    A service that fails every five minutes is one finding, not twenty lines.
    """
    groups: dict[tuple[str, str], list[Incident]] = {}
    for inc in incidents:  # newest first, so each group's [0] is its latest
        groups.setdefault((inc.kind, inc.unit), []).append(inc)
    return list(groups.values())


def _every(group: list[Incident]) -> str:
    """ "every ~5 min" for a repeating failure, from its average gap."""
    if len(group) < 3:
        return ""
    span = group[0].start - group[-1].start
    gap = span / (len(group) - 1)
    if gap < timedelta(minutes=1):
        return ", under a minute apart"
    return f", every ~{ago(gap).removesuffix(' ago')}"


def format_incidents(incidents: list[Incident], total: int, start: datetime, now: datetime) -> str:
    lines: list[str] = []
    shown = len(incidents)
    head = f"{total} incident{'s' if total != 1 else ''} since {describe_time(start, now)}"
    if shown < total:
        head += f"; showing the newest {shown} (raise limit, or narrow the time or service)"
    lines.append(head + ".")

    any_cut = False
    for group in _group(incidents):
        latest = group[0]
        unit = latest.unit or "no unit"
        lines.append("")
        if len(group) == 1:
            lines.append(
                f"Incident #{latest.id} · {latest.kind} · {unit} · "
                f"{describe_time(latest.start, now)}"
            )
        else:
            ids = ", ".join(f"#{i.id}" for i in group)
            lines.append(
                f"{len(group)} incidents · {latest.kind} · {unit} · latest "
                f"{describe_time(latest.start, now)}{_every(group)} ({ids})"
            )
        summary, cut = _shorten(latest.summary, SUMMARY_MAX)
        lines.append(summary)
        details, dcut = _details_line(latest.details, latest.summary)
        if details:
            lines.append(f"Details: {details}")
        any_cut |= cut or dcut
        if len(group) > 1 and any(i.summary != latest.summary for i in group[1:]):
            lines.append("(Earlier ones differ in detail; narrow the time window to see them.)")

    if any_cut:
        lines.append("")
        lines.append("Some long text was shortened (…).")
    return "\n".join(lines)


def query_logs(
    conn: sqlite3.Connection,
    now: datetime,
    since: str = "24h",
    until: str = "",
    service: str = "",
    kind: str = "",
    limit: int = DEFAULT_LIMIT,
) -> str:
    kind = kind.strip().lower()
    if kind and kind not in KINDS:
        raise BadQuery(f'Unknown kind "{kind}". Use one of: {", ".join(KINDS)}.')
    if not 1 <= limit <= MAX_LIMIT:
        raise BadQuery(f"limit must be between 1 and {MAX_LIMIT}.")
    start, end = window(since, until, now)

    incidents, total = find_incidents(conn, start, end, service, kind, limit)
    if total == 0:
        what = f"{kind} incidents" if kind else "incidents"
        where = f" for {service.strip()}" if service.strip() else ""
        return (
            f"No {what}{where} since {describe_time(start, now)}. Nothing was killed, "
            'crashed or failed in that window. Try a longer window (since="7d"); if '
            "the problem is a wrong result rather than a crash, read the code."
        )
    return format_incidents(incidents, total, start, now)
