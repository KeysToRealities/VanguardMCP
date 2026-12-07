from datetime import timedelta

import pytest

from mcp_server import db, query
from mcp_server.tests.conftest import NOW


def log(minutes_ago, message, severity=6, unit="", **extra):
    return {"at": NOW - timedelta(minutes=minutes_ago), "message": message,
            "severity": severity, "unit": unit, **extra}  # fmt: skip


def tail(make_db, logs, incidents=(), **kwargs):
    conn = db.connect(make_db(logs=logs, incidents=list(incidents)))
    try:
        return query.tail_logs(conn, NOW, **kwargs)
    finally:
        conn.close()


def test_newest_lines_oldest_first(make_db):
    logs = [log(m, f"line {m}") for m in range(100, 0, -1)]  # stored in time order
    out = tail(make_db, logs, count=3)
    body = out.splitlines()
    assert body[0].startswith("Last 3 log lines at info or worse, oldest first")
    assert [b.split()[-1] for b in body[1:]] == ["3", "2", "1"]


def test_old_lines_still_shown_without_a_window(make_db):
    out = tail(make_db, [log(60 * 24 * 5, "five days ago")], count=10)
    assert "Last 1 log line" in out and "five days ago" in out


def test_service_and_severity(make_db):
    logs = [
        log(5, "web says hi", 6, "web.service"),
        log(4, "web broke", 3, "web.service"),
        log(3, "db broke", 3, "db.service"),
        log(2, "web debug", 7, "web.service"),
    ]
    out = tail(make_db, logs, service="web", severity="warning")
    assert "web broke" in out and "web says hi" not in out and "db broke" not in out
    assert "from web" in out.splitlines()[0]


def test_failures_in_the_span_come_first(make_db):
    logs = [log(m, f"tick {m}", unit="worker.service") for m in range(10, 0, -1)]
    incidents = [
        {"at": NOW - timedelta(minutes=4), "kind": "oom_kill", "unit": "worker.service",
         "summary": "worker.service: python3 was killed for running out of memory."},
        {"at": NOW - timedelta(hours=5), "kind": "oom_kill", "unit": "worker.service",
         "summary": "older kill, before the span"},
    ]  # fmt: skip
    out = tail(make_db, logs, incidents, count=10)
    assert out.startswith("1 incident since")
    assert out.index("killed for running out of memory") < out.index("Last 10 log lines")
    assert "older kill" not in out


def test_empty_database(make_db):
    assert tail(make_db, []) == "No log lines at info or worse are stored yet."


@pytest.mark.parametrize("count", [0, 501])
def test_count_is_bounded(make_db, count):
    with pytest.raises(query.BadQuery, match="between 1 and 500"):
        tail(make_db, [], count=count)
