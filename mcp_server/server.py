"""VanGuardMCP server: gives a coding agent the system logs its code can't show.

Claude Code starts this over stdio. It reads the collector's database
read-only and offers two tools, query_logs and tail_logs.

Register it with Claude Code with the command in COMMANDS.md ("MCP server").
"""

from __future__ import annotations

import sys
from pathlib import Path

# Allow running as a script (python mcp_server/server.py) as well as -m.
if __package__ in (None, ""):
    sys.path.insert(0, str(Path(__file__).resolve().parent.parent))
    __package__ = "mcp_server"

from mcp.server.mcpserver import MCPServer
from mcp.types import ToolAnnotations

from mcp_server import db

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


def _answer(body: str) -> str:
    """Open the database, prepend any freshness warnings, and return text.

    Each call opens its own connection, so a database created after the
    server started is picked up, and nothing stays locked between calls.
    """
    try:
        conn = db.connect()
    except db.DatabaseUnavailable as e:
        return str(e)
    try:
        warnings = db.freshness(conn).warnings
    finally:
        conn.close()
    return "\n".join([*warnings, body])


NOT_YET = "This tool is being built (Sprint 3); it can't return log data yet."


@server.tool(annotations=READ_ONLY)
def query_logs(since: str = "24h", service: str = "") -> str:
    """Search the machine's stored failures and logs.

    Returns incidents (OOM kills, segfaults, core dumps, failed services) by
    default. Use it to find out why a program crashed, was killed, or won't
    start.

    Args:
        since: How far back to look: "30m", "6h", or "2026-12-07 14:00".
        service: Only this systemd unit, e.g. "myapp.service".
    """
    return _answer(NOT_YET)


@server.tool(annotations=READ_ONLY)
def tail_logs(count: int = 50, service: str = "") -> str:
    """Show the newest log entries, oldest to newest.

    Use it to see what a service is doing right now, or right after a restart.

    Args:
        count: How many of the newest lines (up to 500).
        service: Only this systemd unit, e.g. "myapp.service".
    """
    return _answer(NOT_YET)


def main() -> None:
    server.run("stdio")


if __name__ == "__main__":
    main()
