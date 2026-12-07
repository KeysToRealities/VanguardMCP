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
