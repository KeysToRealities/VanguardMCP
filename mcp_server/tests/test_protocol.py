"""Start the server over stdio the way Claude Code does, and talk MCP to it."""

import asyncio
import sys
from pathlib import Path

from mcp import Client, StdioServerParameters

REPO = Path(__file__).resolve().parents[2]


def run_client(db_path: Path, calls):
    params = StdioServerParameters(
        command=sys.executable,
        args=["-m", "mcp_server.server"],
        env={"VANGUARD_DB": str(db_path)},
        cwd=REPO,
    )

    async def go():
        async with Client(params) as client:
            return await calls(client)

    return asyncio.run(go())


def text_of(result) -> str:
    return "\n".join(c.text for c in result.content)


def test_lists_both_tools_with_instructions(make_db):
    async def calls(client):
        tools = await client.list_tools()
        return client.instructions, tools

    instructions, tools = run_client(make_db(), calls)
    assert sorted(t.name for t in tools.tools) == ["query_logs", "tail_logs"]
    assert all(t.annotations.read_only_hint for t in tools.tools)
    assert "out-of-memory" in instructions


def test_tool_reports_missing_database(tmp_path):
    async def calls(client):
        return await client.call_tool("query_logs", {"since": "1h"})

    result = run_client(tmp_path / "missing.db", calls)
    assert "No VanGuardMCP database" in text_of(result)


def test_tool_adds_heartbeat_warning(make_db):
    async def calls(client):
        return await client.call_tool("tail_logs", {})

    result = run_client(make_db(state={}), calls)
    assert "never recorded a heartbeat" in text_of(result)


def test_query_logs_returns_incidents(make_db):
    from datetime import UTC, datetime, timedelta

    db_path = make_db(
        state={"heartbeat_at": datetime.now(UTC)},
        incidents=[
            {
                "at": datetime.now(UTC) - timedelta(minutes=3),
                "kind": "oom_kill",
                "unit": "worker.service",
                "summary": "worker.service: python3 was killed for running out of memory.",
            }
        ],
    )

    async def calls(client):
        return await client.call_tool("query_logs", {"since": "1h", "service": "worker"})

    out = text_of(run_client(db_path, calls))
    assert "Incident #1 · oom_kill · worker.service" in out and "3 min ago" in out


def test_query_logs_bad_argument_is_text_not_a_crash(make_db):
    async def calls(client):
        return await client.call_tool("query_logs", {"since": "yesterday"})

    assert "Can't read the time" in text_of(run_client(make_db(), calls))


def test_query_logs_incident_over_the_protocol(make_db):
    from datetime import UTC, datetime

    db_path = make_db(
        incidents=[
            {"at": datetime.now(UTC), "kind": "segfault", "unit": "app.service",
             "summary": "app.service: app crashed with a segfault.", "report": "Code: 48 8b 07"}
        ]
    )  # fmt: skip

    async def calls(client):
        return await client.call_tool("query_logs", {"incident": 1})

    out = text_of(run_client(db_path, calls))
    assert "Incident #1 · segfault · app.service" in out and "Code: 48 8b 07" in out
