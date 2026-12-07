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

KINDS = ("oom_kill", "segfault", "core_dump", "service_failed", "unclean_shutdown")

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


def boot_start(conn: sqlite3.Connection) -> datetime:
    """When the running boot began: its first stored entry (boots table)."""
    try:
        row = conn.execute(
            "SELECT first_time FROM boots ORDER BY first_time DESC LIMIT 1"
        ).fetchone()
    except sqlite3.OperationalError:  # no boots table: a collector from before boot tracking
        raise BadQuery(
            'since="boot" needs a collector with boot tracking (schema version 4). '
            'Rebuild and restart the collector, or use a time window such as "6h".'
        ) from None
    if row is None:
        raise BadQuery('No boot is recorded yet. Use a time window such as "6h".')
    return _from_micros(row[0])


def parse_time(value: str, now: datetime, conn: sqlite3.Connection | None = None) -> datetime:
    """ "30m", "6h", "2d", "1w" back from now, or a local date/time.

    Absolute times are read in the machine's local time zone, which is how a
    developer reads the clock.
    """
    value = value.strip()
    if m := _RELATIVE.match(value):
        return now - timedelta(**{_UNITS[m.group(2).lower()]: int(m.group(1))})
    if value.lower() == "boot" and conn is not None:
        return boot_start(conn)
    for fmt in _ABSOLUTE:
        try:
            return datetime.strptime(value, fmt).astimezone()
        except ValueError:
            continue
    raise BadQuery(
        f'Can\'t read the time "{value}". Use a window back from now ("30m", "6h", "2d", '
        '"1w"), "boot" for since the last restart, or a local date and time '
        '("2026-12-07 14:00" or "2026-12-07").'
    )


def window(
    since: str, until: str, now: datetime, conn: sqlite3.Connection | None = None
) -> tuple[datetime, datetime]:
    start = parse_time(since, now, conn)
    end = parse_time(until, now, conn) if until.strip() else now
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


def _no_unit(kind: str) -> str:
    return "whole machine" if kind == "unclean_shutdown" else "no unit"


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
        unit = latest.unit or _no_unit(latest.kind)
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
    lines.append("")
    lines.append("For one incident's log lines and kernel report: query_logs(incident=<number>).")
    return "\n".join(lines)


# --- log lines -------------------------------------------------------------

# syslog priorities, as journald stores them: lower is more severe.
SEVERITIES = {
    "emerg": 0, "emergency": 0, "alert": 1, "crit": 2, "critical": 2,
    "err": 3, "error": 3, "warning": 4, "warn": 4, "notice": 5, "info": 6, "debug": 7,
}  # fmt: skip
SEVERITY_NAMES = ("emerg", "alert", "crit", "error", "warning", "notice", "info", "debug")
LINE_MAX = 300

_COLUMNS = "id, time, severity, unit, message, incident_id"


@dataclass
class Line:
    id: int
    time: datetime
    severity: int
    unit: str
    message: str
    incident_id: int


def parse_severity(value: str) -> int:
    value = value.strip().lower()
    if value.isdigit() and int(value) <= 7:
        return int(value)
    if value in SEVERITIES:
        return SEVERITIES[value]
    raise BadQuery(
        f'Unknown severity "{value}". Use one of: {", ".join(SEVERITY_NAMES)} '
        '(each includes everything more severe; "warning" also returns errors).'
    )


def fts_query(text: str) -> str:
    """Words of text as an FTS5 query that matches lines containing all of them.

    Each word is quoted, so punctuation and FTS5 operators (AND, OR, NEAR, -, *)
    in what the agent typed are searched for as plain words, never parsed.
    """
    words = re.findall(r"\w+", text)
    if not words:
        raise BadQuery(f'"{text}" has no words to search for.')
    return " ".join(f'"{w}"' for w in words)


# How many full-text matches a search reads, newest first, before deciding the
# other filters are too narrow for this plan (see _find_text_lines).
FTS_SCAN = 20_000


def _unit_filter(units: list[str], col: str = "unit") -> str:
    return f" AND {col} IN ({','.join('?' * len(units))})" if units else ""


def _to_lines(rows: list[tuple], limit: int) -> tuple[list[Line], bool]:
    rows.sort(key=lambda r: (r[1], r[0]), reverse=True)  # newest first, id breaks ties
    more = len(rows) > limit
    return [Line(r[0], _from_micros(r[1]), r[2], r[3], r[4], r[5]) for r in rows[:limit]], more


def _find_by_severity(
    conn: sqlite3.Connection,
    start: datetime,
    end: datetime,
    max_severity: int,
    units: list[str],
    match: str,
    limit: int,
) -> list[tuple]:
    """One query per severity level, merged; optionally only lines matching match.

    Like the collector's Store.Query: an equality on severity lets each query
    read idx_logs_severity_time (or, for a service, idx_logs_unit_severity_time)
    already in time order and stop after limit rows, where a single
    "severity <= ?" query scans the whole window when matches are rare (about
    2 s at a million rows). Severity is 0-7, so this is at most 8 small queries.
    """
    source = "logs INDEXED BY idx_logs_unit_severity_time" if units else "logs"
    text = (
        " AND EXISTS (SELECT 1 FROM logs_fts WHERE logs_fts MATCH ? AND logs_fts.rowid = logs.id)"
        if match
        else ""
    )
    sql = (
        f"SELECT {_COLUMNS} FROM {source} WHERE severity = ? AND time >= ? AND time <= ?"
        f"{_unit_filter(units)}{text} ORDER BY time DESC LIMIT ?"
    )
    rows: list[tuple] = []
    for sev in range(min(max_severity, 7) + 1):
        args = [sev, _micros(start), _micros(end), *units, *([match] if match else []), limit + 1]
        rows += conn.execute(sql, args).fetchall()
    return rows


def _find_text_lines(
    conn: sqlite3.Connection,
    start: datetime,
    end: datetime,
    max_severity: int,
    units: list[str],
    match: str,
    limit: int,
) -> list[tuple]:
    """Lines containing the words, newest first.

    The full-text index hands out matches newest first by id (the collector
    stores lines in time order), and each is joined to its row by primary
    key and checked against the other filters. That stops as soon as limit
    lines pass, so a common word costs well under a millisecond; filtering
    by a set of all matching ids instead took 550 ms for "started" at a
    million rows. It reads at most FTS_SCAN matches. If those run out before
    limit lines pass while more matches exist, the other filters are narrow
    (a rare severity, a quiet service, an old window), so walking their
    indexes and checking each row's words is the fast way to finish.
    """
    cols = ", ".join(f"l.{c.strip()}" for c in _COLUMNS.split(","))
    rows = conn.execute(
        f"SELECT {cols} FROM (SELECT rowid AS r FROM logs_fts WHERE logs_fts MATCH ?"
        f" ORDER BY rowid DESC LIMIT ?) f JOIN logs l ON l.id = f.r"
        f" WHERE l.severity <= ? AND l.time >= ? AND l.time <= ?{_unit_filter(units, 'l.unit')}"
        f" ORDER BY f.r DESC LIMIT ?",
        [match, FTS_SCAN, max_severity, _micros(start), _micros(end), *units, limit + 1],
    ).fetchall()
    if len(rows) > limit:
        return rows
    capped = conn.execute(
        "SELECT count(*) FROM (SELECT rowid FROM logs_fts WHERE logs_fts MATCH ? LIMIT ?)",
        (match, FTS_SCAN + 1),
    ).fetchone()[0]
    if capped <= FTS_SCAN:
        return rows  # every match was read: the answer is complete
    return _find_by_severity(conn, start, end, max_severity, units, match, limit)


def find_lines(
    conn: sqlite3.Connection,
    start: datetime,
    end: datetime,
    max_severity: int = 6,
    service: str = "",
    text: str = "",
    limit: int = DEFAULT_LIMIT,
) -> tuple[list[Line], bool]:
    """Newest first, at most limit, and whether more matched."""
    units = unit_names(service)
    if text:
        rows = _find_text_lines(conn, start, end, max_severity, units, fts_query(text), limit)
    else:
        rows = _find_by_severity(conn, start, end, max_severity, units, "", limit)
    return _to_lines(rows, limit)


def format_line(line: Line, now: datetime) -> tuple[str, bool]:
    local = line.time.astimezone()
    sev = SEVERITY_NAMES[line.severity] if 0 <= line.severity <= 7 else str(line.severity)
    message, cut = _shorten(line.message, LINE_MAX)
    unit = f"{line.unit}: " if line.unit else ""
    incident = f"  [incident #{line.incident_id}]" if line.incident_id else ""
    return f"{local:%b} {local.day} {local:%H:%M:%S} {sev:<7} {unit}{message}{incident}", cut


def format_lines(lines: list[Line], more: bool, start: datetime, now: datetime, what: str) -> str:
    n = len(lines)
    head = f"{n} log line{'s' if n != 1 else ''} {what} since {describe_time(start, now)}"
    head += ", newest first"
    if more:
        head += "; there are more (narrow the time, service or text, or raise limit)"
    out = [head + "."]
    any_cut = False
    for line in lines:
        text, cut = format_line(line, now)
        out.append(text)
        any_cut |= cut
    if any_cut:
        out.append("Some long lines were shortened (…).")
    return "\n".join(out)


def _describe_filters(severity: int, service: str, text: str) -> str:
    parts = [f"at {SEVERITY_NAMES[severity]} or worse" if severity < 7 else "of any severity"]
    if service.strip():
        parts.append(f"from {service.strip()}")
    if text.strip():
        parts.append(f'containing "{text.strip()}"')
    return " ".join(parts)


# --- one incident ----------------------------------------------------------

INCIDENT_LINES_MAX = 100
REPORT_LINES_MAX = 120


def show_incident(conn: sqlite3.Connection, incident_id: int, now: datetime) -> str:
    """One incident in full: summary, every detail, its lines and its report.

    The linked lines are the rows the collector kept and pointed at the
    incident (logs.incident_id, indexed): systemd's lines about the unit and
    the service's own last output. The report is what it folded away instead
    of keeping as rows, such as the kernel's ~110-line OOM report.
    """
    row = conn.execute(
        "SELECT id, start_time, end_time, kind, unit, summary, details, report"
        " FROM incidents WHERE id = ?",
        (incident_id,),
    ).fetchone()
    if row is None:
        return (
            f"No incident #{incident_id}. It may be older than the collector keeps "
            "(7 days by default). Run query_logs without incident to list recent ones."
        )
    start, end = _from_micros(row[1]), _from_micros(row[2])
    unit = row[4] or _no_unit(row[3])
    out = [f"Incident #{row[0]} · {row[3]} · {unit} · {describe_time(start, now)}"]
    if end - start >= timedelta(seconds=1):
        out[0] += f", lasting {int((end - start).total_seconds())} s"
    out.append(row[5])

    try:
        details = json.loads(row[6]) if row[6] else {}
    except json.JSONDecodeError:
        details = {}
    # Every fact, unshortened, except those the summary already states.
    shown = {
        k: v
        for k, v in details.items()
        if k not in ("unit", "context_lines") and str(v) not in row[5]
    }
    if shown:
        out.append(
            "Details: " + ", ".join(f"{k.replace('_', ' ')} {shown[k]}" for k in sorted(shown))
        )

    linked = conn.execute(
        f"SELECT {_COLUMNS} FROM logs WHERE incident_id = ? ORDER BY time, id LIMIT ?",
        (incident_id, INCIDENT_LINES_MAX + 1),
    ).fetchall()
    out.append("")
    if linked:
        out.append(f"Log lines ({min(len(linked), INCIDENT_LINES_MAX)}, oldest first):")
        any_cut = False
        for r in linked[:INCIDENT_LINES_MAX]:
            text, cut = format_line(Line(r[0], _from_micros(r[1]), r[2], r[3], r[4], 0), now)
            out.append(text)
            any_cut |= cut
        if len(linked) > INCIDENT_LINES_MAX:
            out.append(f"(Only the first {INCIDENT_LINES_MAX} lines are shown.)")
        if any_cut:
            out.append("Some long lines were shortened (…).")
    else:
        out.append("No log lines are linked to it (they may have been cleaned up).")

    report = row[7].splitlines()
    if report:
        out.append("")
        out.append(f"Folded report ({len(report)} lines):")
        out.extend(report[:REPORT_LINES_MAX])
        if len(report) > REPORT_LINES_MAX:
            out.append(f"(… {len(report) - REPORT_LINES_MAX} more report lines not shown.)")
    return "\n".join(out)


# --- the tool --------------------------------------------------------------


def query_logs(
    conn: sqlite3.Connection,
    now: datetime,
    since: str = "24h",
    until: str = "",
    service: str = "",
    kind: str = "",
    severity: str = "",
    text: str = "",
    lines: bool = False,
    limit: int = DEFAULT_LIMIT,
    incident: int | None = None,
) -> str:
    if incident is not None:
        if kind.strip() or severity.strip() or text.strip() or lines or service.strip():
            raise BadQuery(
                "incident shows one incident in full; it can't be combined with service, "
                "kind, severity, text or lines. Drop incident to search."
            )
        return show_incident(conn, incident, now)
    kind = kind.strip().lower()
    if kind and kind not in KINDS:
        raise BadQuery(f'Unknown kind "{kind}". Use one of: {", ".join(KINDS)}.')
    if not 1 <= limit <= MAX_LIMIT:
        raise BadQuery(f"limit must be between 1 and {MAX_LIMIT}.")
    # Asking for a severity or words means the agent wants log lines.
    lines = lines or bool(severity.strip()) or bool(text.strip())
    if kind and lines:
        raise BadQuery(
            "kind filters incidents; it can't be combined with lines, severity or text. "
            "Drop kind to search log lines, or drop the others to list incidents."
        )
    max_sev = parse_severity(severity) if severity.strip() else SEVERITIES["info"]
    if text.strip():
        fts_query(text)  # reject a search with no words before querying
    start, end = window(since, until, now, conn)

    if lines:
        found, more = find_lines(conn, start, end, max_sev, service, text, limit)
        what = _describe_filters(max_sev, service, text)
        if not found:
            return f"No log lines {what} since {describe_time(start, now)}."
        return format_lines(found, more, start, now, what)

    incidents, total = find_incidents(conn, start, end, service, kind, limit)
    if total:
        return format_incidents(incidents, total, start, now)

    what = f"{kind} incidents" if kind else "incidents"
    where = f" for {service.strip()}" if service.strip() else ""
    none = (
        f"No {what}{where} since {describe_time(start, now)}: nothing was killed, "
        "crashed or failed in that window."
    )
    if kind:
        return none + ' Try a longer window (since="7d").'
    # No failures recorded: the warnings and errors are the next best evidence.
    warn = SEVERITIES["warning"]
    found, more = find_lines(conn, start, end, warn, service, "", limit)
    if not found:
        return (
            none + " There are no warnings or errors either. If the problem is a wrong "
            "result rather than a crash, read the code."
        )
    what = _describe_filters(warn, service, "")
    return none + "\n\n" + format_lines(found, more, start, now, what)


# --- tail_logs -------------------------------------------------------------

DEFAULT_TAIL = 50
MAX_TAIL = 500
_EPOCH = datetime(1970, 1, 1, tzinfo=UTC)


def tail_logs(
    conn: sqlite3.Connection,
    now: datetime,
    count: int = DEFAULT_TAIL,
    service: str = "",
    severity: str = "",
) -> str:
    """The newest lines, oldest to newest, with any failures in that span first.

    No time window: the newest count lines, however old. Each severity level
    is read newest first from its index and stops after count rows, so this
    costs the same on a quiet machine and a busy one.
    """
    if not 1 <= count <= MAX_TAIL:
        raise BadQuery(f"count must be between 1 and {MAX_TAIL}.")
    max_sev = parse_severity(severity) if severity.strip() else SEVERITIES["info"]
    units = unit_names(service)
    # Up to a day ahead, in case a line was stamped by a clock running fast.
    rows = _find_by_severity(conn, _EPOCH, now + timedelta(days=1), max_sev, units, "", count)
    found, _ = _to_lines(rows, count)
    what = _describe_filters(max_sev, service, "")
    if not found:
        return f"No log lines {what} are stored yet."
    found.reverse()  # oldest first, like a terminal's tail

    out: list[str] = []
    span_start = found[0].time
    incidents, total = find_incidents(conn, span_start, now, service, "", DEFAULT_LIMIT)
    if incidents:
        out += [format_incidents(incidents, total, span_start, now), ""]

    first, last = found[0].time.astimezone(), found[-1].time.astimezone()
    out.append(
        f"Last {len(found)} log line{'s' if len(found) != 1 else ''} {what}, oldest first "
        f"({describe_time(first, now)} to {last:%H:%M:%S}):"
    )
    any_cut = False
    for line in found:
        text, cut = format_line(line, now)
        out.append(text)
        any_cut |= cut
    if any_cut:
        out.append("Some long lines were shortened (…).")
    return "\n".join(out)
