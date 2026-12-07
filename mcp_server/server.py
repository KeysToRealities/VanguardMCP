"""VanGuardMCP server: gives a coding agent the system logs its code can't show.

Claude Code starts this over stdio. It reads the collector's database
read-only and offers two tools, query_logs and tail_logs.

Register it with Claude Code with the command in COMMANDS.md ("MCP server").
"""

from __future__ import annotations

import sqlite3
import sys
from collections.abc import Callable
from datetime import UTC, datetime
from pathlib import Path

# Allow running as a script (python mcp_server/server.py) as well as -m.
if __package__ in (None, ""):
    sys.path.insert(0, str(Path(__file__).resolve().parent.parent))
    __package__ = "mcp_server"

from mcp.server.mcpserver import MCPServer
from mcp.types import ToolAnnotations

from mcp_server import db, query

INSTRUCTIONS = """\
VanGuardMCP holds this machine's system logs: the kernel and every systemd
service, recorded continuously by a background collector, with recognized
failures grouped into incidents.

Use it when a problem may come from outside the code: a process that was
killed or keeps dying, out-of-memory kills, segfaults and core dumps, services
that fail to start or restart in a loop, ports already in use, full disks,
permission errors, or a machine that rebooted or lost power. The code can't
show any of these; the logs can.

For logic bugs (wrong output, bad conditions, exceptions the code raises
itself), read the code instead.

Start with query_logs for what went wrong; use tail_logs to see what a
service is doing right now, for example right after a restart.
"""

READ_ONLY = ToolAnnotations(read_only_hint=True, open_world_hint=False)

server = MCPServer("vanguard", instructions=INSTRUCTIONS)


def _answer(body: Callable[[sqlite3.Connection, datetime], str]) -> str:
    """Open the database, run body, and put any freshness warnings first.

    Each call opens its own connection, so a database created after the
    server started is picked up, and nothing stays locked between calls.
    A mistake in the arguments comes back as text the agent can act on.
    """
    try:
        conn = db.connect()
    except db.DatabaseUnavailable as e:
        return str(e)
    now = datetime.now(UTC)
    try:
        warnings = db.freshness(conn, now).warnings
        try:
            text = body(conn, now)
        except query.BadQuery as e:
            text = str(e)
    finally:
        conn.close()
    return "\n".join([*warnings, text])


@server.tool(annotations=READ_ONLY)
def query_logs(
    since: str = "24h",
    until: str = "",
    service: str = "",
    kind: str = "",
    severity: str = "",
    text: str = "",
    lines: bool = False,
    limit: int = query.DEFAULT_LIMIT,
    incident: int | None = None,
) -> str:
    """Find out why a program crashed, was killed, or won't start.

    By default returns incidents, newest first: out-of-memory kills,
    segfaults, core dumps, failed systemd services and unclean shutdowns
    (the machine crashed, froze or lost power), each with a one-line
    summary of what happened (the memory limit it hit, its exit status, its
    last output). Repeats of the same failure are grouped. When there are no
    incidents, it returns the recent warnings and errors instead.

    Set lines=True, severity or text to search the raw log lines instead, e.g.
    text="address already in use" or severity="error" for one service.

    Set incident to an incident's number to see it in full: every detail, the
    log lines linked to it, and the kernel report folded into it.

    Args:
        since: How far back to look: "30m", "6h", "2d", "1w", "boot" for since
            the machine last started, or a local time such as "2026-12-07 14:00".
        until: End of the window, in the same forms; empty means now.
        service: Only this systemd unit, e.g. "myapp.service" or "myapp".
        kind: Incidents of one kind only: oom_kill, segfault, core_dump,
            service_failed or unclean_shutdown.
        severity: Log lines at this level or worse: error, warning, notice,
            info (default) or debug.
        text: Log lines containing all of these words.
        lines: Return log lines instead of incidents.
        limit: Maximum incidents or lines to return (1-200).
        incident: One incident's number, from an earlier answer; the other
            arguments are then not used.
    """
    return _answer(
        lambda conn, now: query.query_logs(
            conn, now, since, until, service, kind, severity, text, lines, limit, incident
        )
    )


@server.tool(annotations=READ_ONLY)
def tail_logs(count: int = query.DEFAULT_TAIL, service: str = "", severity: str = "") -> str:
    """Show the newest log lines, oldest to newest, like tail -f.

    Use it to see what a service is doing right now, or right after a
    restart or a deploy. Any failures (OOM kills, crashes, failed services)
    in the same span are listed first.

    Args:
        count: How many of the newest lines (1-500).
        service: Only this systemd unit, e.g. "myapp.service" or "myapp".
        severity: Only lines at this level or worse: error, warning, notice,
            info (default) or debug.
    """
    return _answer(lambda conn, now: query.tail_logs(conn, now, count, service, severity))


def main() -> None:
    server.run("stdio")


if __name__ == "__main__":
    main()
