"""query_logs against a temporary database, using real incident text from the
collector's Sprint 2 demo failures and this laptop's own failed services."""

from datetime import datetime, timedelta

import pytest

from mcp_server import db, query
from mcp_server.tests.conftest import NOW

OOM = {
    "kind": "oom_kill",
    "unit": "worker.service",
    "summary": (
        "worker.service: python3 (pid 221420) was killed for running out of memory at its "
        "512 MB memory limit, using 511 MB; result oom-kill."
    ),
    "details": {
        "memory_limit_kb": "524288",
        "memory_usage_kb": "523264",
        "exit_status": "9/KILL",
        "unit": "worker.service",
    },
}
GDM = {
    "kind": "service_failed",
    "unit": "gdm.service",
    "summary": (
        'gdm.service failed; result exit-code, exit status 1/FAILURE. Last output: "Gdm: '
        'Failed to list cached users: GDBus.Error:org.freedesktop.DBus.Error.NoReply"'
    ),
    "details": {"exit_status": "1/FAILURE", "result": "exit-code", "last_output": "Gdm: …"},
}


def at(minutes_ago, base):
    return {**base, "at": NOW - timedelta(minutes=minutes_ago)}


def run(make_db, incidents, **kwargs):
    conn = db.connect(make_db(incidents=incidents))
    try:
        return query.query_logs(conn, NOW, **kwargs)
    finally:
        conn.close()


# --- time parsing ----------------------------------------------------------


@pytest.mark.parametrize(
    ("text", "delta"),
    [
        ("30m", timedelta(minutes=30)),
        ("6h", timedelta(hours=6)),
        ("2d", timedelta(days=2)),
        ("1w", timedelta(weeks=1)),
        (" 45 min ", timedelta(minutes=45)),
        ("3H", timedelta(hours=3)),
    ],
)
def test_relative_times(text, delta):
    assert query.parse_time(text, NOW) == NOW - delta


def test_absolute_times_are_local():
    got = query.parse_time("2026-12-07 09:30", NOW)
    assert got == datetime(2026, 12, 7, 9, 30).astimezone()
    assert query.parse_time("2026-12-07", NOW) == datetime(2026, 12, 7).astimezone()


@pytest.mark.parametrize("bad", ["yesterday", "5 parsecs", "", "2026-13-01"])
def test_unreadable_time_explains_the_forms(bad):
    with pytest.raises(query.BadQuery, match='"30m", "6h"'):
        query.parse_time(bad, NOW)


def test_boot_is_explained_until_boot_tracking_exists():
    with pytest.raises(query.BadQuery, match="boot tracking"):
        query.parse_time("boot", NOW)


def test_window_must_run_forwards():
    with pytest.raises(query.BadQuery, match="must be before"):
        query.window("1h", "2h", NOW)


# --- incidents -------------------------------------------------------------


def test_newest_first_with_summary_and_details(make_db):
    out = run(make_db, [at(300, GDM), at(12, OOM)])
    assert out.startswith("2 incidents since")
    assert out.index("oom_kill") < out.index("service_failed")
    assert "512 MB memory limit" in out
    assert "exit status 9/KILL" in out and "memory limit kb 524288" in out
    # Already in the summary or the header: not repeated as details.
    assert "unit worker.service" not in out and "last output" not in out
    # Every GDM detail is in its summary, so only the OOM incident has a Details line.
    assert [ln for ln in out.splitlines() if ln.startswith("Details:")] == [
        "Details: exit status 9/KILL, memory limit kb 524288, memory usage kb 523264"
    ]


def test_window_excludes_older_incidents(make_db):
    out = run(make_db, [at(60 * 30, OOM), at(5, GDM)], since="24h")
    assert "1 incident since" in out and "oom_kill" not in out


def test_until_ends_the_window(make_db):
    out = run(make_db, [at(5, OOM), at(120, GDM)], since="6h", until="1h")
    assert "gdm.service" in out and "worker.service" not in out


@pytest.mark.parametrize("service", ["worker.service", "worker"])
def test_service_filter_accepts_with_or_without_suffix(make_db, service):
    out = run(make_db, [at(5, OOM), at(6, GDM)], service=service)
    assert "worker.service" in out and "gdm" not in out


def test_kind_filter(make_db):
    out = run(make_db, [at(5, OOM), at(6, GDM)], kind="service_failed")
    assert "gdm.service" in out and "oom_kill" not in out


def test_unknown_kind_lists_the_real_ones(make_db):
    with pytest.raises(query.BadQuery, match="oom_kill, segfault, core_dump, service_failed"):
        run(make_db, [], kind="crash")


@pytest.mark.parametrize("limit", [0, 201])
def test_limit_is_bounded(make_db, limit):
    with pytest.raises(query.BadQuery, match="between 1 and 200"):
        run(make_db, [], limit=limit)


def test_repeats_are_grouped_with_their_rhythm(make_db):
    # Stored oldest first, like the collector, so the newest has the highest id.
    out = run(make_db, [at(m, OOM) for m in (17, 12, 7, 2)])
    assert "4 incidents · oom_kill · worker.service" in out
    assert "every ~5 min" in out and "(#4, #3, #2, #1)" in out
    assert out.count("512 MB memory limit") == 1


def test_limit_cuts_and_says_so(make_db):
    out = run(make_db, [at(m, GDM) for m in range(1, 31)], limit=5)
    assert out.startswith("30 incidents since") and "showing the newest 5" in out


def test_long_summary_is_shortened_with_a_note(make_db):
    long = {**GDM, "summary": "gdm.service failed. " + "x" * 2000}
    out = run(make_db, [at(5, long)])
    assert "…" in out and "Some long text was shortened" in out
    assert len(out) < 1000


def test_nothing_found_says_what_was_searched(make_db):
    out = run(make_db, [at(5, GDM)], service="worker", kind="oom_kill")
    assert out.startswith("No oom_kill incidents for worker since")
    assert "read the code" in out
