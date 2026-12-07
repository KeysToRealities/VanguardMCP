"""query_logs against a temporary database, using real incident text from the
collector's Sprint 2 demo failures and this laptop's own failed services."""

import sqlite3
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
    "details": {
        "exit_status": "1/FAILURE",
        "result": "exit-code",
        "last_output": (
            "Gdm: Failed to list cached users: GDBus.Error:org.freedesktop.DBus.Error.NoReply"
        ),
    },
}


def at(minutes_ago, base):
    return {**base, "at": NOW - timedelta(minutes=minutes_ago)}


def run(make_db, incidents, logs=(), **kwargs):
    conn = db.connect(make_db(incidents=incidents, logs=list(logs)))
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


def test_boot_needs_a_database_to_look_it_up():
    with pytest.raises(query.BadQuery, match='"boot" for since the last restart'):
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
    assert 'since="7d"' in out


# --- log lines -------------------------------------------------------------


def log(minutes_ago, message, severity=6, unit="", **extra):
    return {"at": NOW - timedelta(minutes=minutes_ago), "message": message,
            "severity": severity, "unit": unit, **extra}  # fmt: skip


PORT = log(10, "Error: listen EADDRINUSE: address already in use :::3000", 3, "web.service")
LOGS = [
    log(30, "Started web.service - Web app.", 6, "web.service"),
    PORT,
    log(9, "web.service: Main process exited, code=exited, status=1/FAILURE", 3, "web.service"),
    log(8, "Low disk space on /home", 4, "udisks2.service"),
    log(7, "debug chatter", 7, "web.service"),
    log(5, "wlp5s0: associated", 6, "", source="kernel"),
]


def test_lines_at_info_by_default_newest_first(make_db):
    out = run(make_db, [], LOGS, lines=True)
    assert out.startswith("5 log lines at info or worse since")
    body = out.splitlines()[1:]
    assert "wlp5s0: associated" in body[0] and "Started web.service" in body[-1]
    assert "debug chatter" not in out


def test_severity_includes_everything_worse(make_db):
    out = run(make_db, [], LOGS, severity="warning")
    assert "3 log lines at warning or worse" in out
    assert "Low disk space" in out and "EADDRINUSE" in out and "Started" not in out
    assert " error   web.service: Error: listen EADDRINUSE" in out


def test_severity_accepts_names_and_numbers(make_db):
    assert run(make_db, [], LOGS, severity="err") == run(make_db, [], LOGS, severity="3")


def test_unknown_severity_lists_the_levels(make_db):
    with pytest.raises(query.BadQuery, match="error, warning, notice, info"):
        run(make_db, [], LOGS, severity="loud")


def test_text_search_needs_every_word(make_db):
    out = run(make_db, [], LOGS, text="address in use")
    assert out.startswith('1 log line at info or worse containing "address in use"')
    assert "EADDRINUSE" in out
    assert "No log lines" in run(make_db, [], LOGS, text="address banana")


def test_text_with_fts_syntax_is_searched_literally(make_db):
    # Unquoted, these would be FTS5 operators or a syntax error.
    out = run(make_db, [], LOGS, text='EADDRINUSE: "address" AND (use* OR -x')
    assert "No log lines" in out or "EADDRINUSE" in out


def test_text_without_words_is_explained(make_db):
    with pytest.raises(query.BadQuery, match="no words"):
        run(make_db, [], LOGS, text=" :: ")


def test_service_filter_on_lines(make_db):
    out = run(make_db, [], LOGS, lines=True, service="udisks2")
    assert out.startswith("1 log line at info or worse from udisks2")


def test_lines_show_their_incident(make_db):
    out = run(make_db, [], [{**PORT, "incident": 7}], lines=True)
    assert "[incident #7]" in out


def test_line_limit_says_there_are_more(make_db):
    many = [log(m, f"tick {m}") for m in range(1, 41)]
    out = run(make_db, [], many, lines=True, limit=10)
    assert out.startswith("10 log lines") and "there are more" in out
    assert "tick 1\n" in out + "\n" and "tick 11" not in out


def test_kind_with_lines_is_explained(make_db):
    with pytest.raises(query.BadQuery, match="kind filters incidents"):
        run(make_db, [], LOGS, kind="oom_kill", text="memory")


def test_no_incidents_falls_back_to_warnings_and_errors(make_db):
    out = run(make_db, [], LOGS)
    assert out.startswith("No incidents since")
    assert "3 log lines at warning or worse" in out and "EADDRINUSE" in out


def test_no_incidents_and_no_warnings_points_to_the_code(make_db):
    out = run(make_db, [], [log(5, "all quiet")])
    assert "no warnings or errors either" in out and "read the code" in out


def test_narrow_filter_with_common_word_falls_back_and_stays_complete(make_db, monkeypatch):
    # With a scan of 3, the 30 newer "tick" lines use it up before the one
    # error line is reached; the fallback must still find it.
    monkeypatch.setattr(query, "FTS_SCAN", 3)
    logs = [log(100, "tick failed badly", 3)] + [log(m, f"tick {m}") for m in range(1, 31)]
    out = run(make_db, [], logs, text="tick", severity="error", since="1d")
    assert out.startswith('1 log line at error or worse containing "tick"')
    assert "tick failed badly" in out


# --- one incident ----------------------------------------------------------

REPORT = "\n".join(
    ["python3 invoked oom-killer: gfp_mask=0xcc0(GFP_KERNEL), order=0, oom_score_adj=0"]
    + [f"Call Trace frame {i}" for i in range(150)]
    + ["memory: usage 524288kB, limit 524288kB, failcnt 18"]
)


def test_incident_in_full(make_db):
    linked = [
        log(12.1, "worker: allocating batch 4812", 6, "worker.service", incident=1),
        log(12, "worker.service: A process of this unit has been killed by the OOM killer.",
            5, "init.scope", incident=1),
        log(11, "unrelated line", 6, "worker.service"),
    ]  # fmt: skip
    out = run(make_db, [{**at(12, OOM), "report": REPORT}], linked, incident=1)
    assert out.startswith("Incident #1 · oom_kill · worker.service")
    assert "512 MB memory limit" in out and "memory usage kb 523264" in out
    body = out.split("Log lines (2, oldest first):")[1]
    assert body.index("allocating batch") < body.index("killed by the OOM killer")
    assert "init.scope:" in body and "unrelated line" not in out
    assert "Folded report (152 lines):" in out and "invoked oom-killer" in out
    assert "Call Trace frame 118" in out and "Call Trace frame 119" not in out
    assert "(… 32 more report lines not shown.)" in out


def test_incident_without_lines_or_report(make_db):
    out = run(make_db, [at(5, GDM)], incident=1)
    assert "No log lines are linked" in out and "Folded report" not in out
    assert "Details:" not in out  # every GDM detail is already in its summary


def test_missing_incident_explains_retention(make_db):
    out = run(make_db, [at(5, GDM)], incident=99)
    assert out.startswith("No incident #99") and "7 days" in out


def test_incident_with_search_filters_is_explained(make_db):
    with pytest.raises(query.BadQuery, match="incident shows one incident"):
        run(make_db, [at(5, GDM)], incident=1, text="gdm")


def test_incident_list_points_to_drill_down(make_db):
    assert "query_logs(incident=<number>)" in run(make_db, [at(5, GDM)])


# --- boots -----------------------------------------------------------------

BOOTS = [
    {"id": "b1", "first": NOW - timedelta(days=2), "last": NOW - timedelta(hours=30)},
    {"id": "b2", "first": NOW - timedelta(hours=3), "last": NOW},
]
UNCLEAN = {
    "kind": "unclean_shutdown",
    "summary": (
        "The machine went down without a clean shutdown; the next boot started 4.0 h later. "
        "Likely a kernel panic, a freeze, power loss, or a dead battery after suspend."
    ),
    "details": {"boot_id": "b1", "down_for": "4.0 h"},
}


def run_boot(make_db, incidents=(), logs=(), boots=BOOTS, **kwargs):
    conn = db.connect(make_db(incidents=list(incidents), logs=list(logs), boots=boots))
    try:
        return query.query_logs(conn, NOW, **kwargs)
    finally:
        conn.close()


def test_since_boot_starts_at_the_running_boot(make_db):
    out = run_boot(make_db, [at(60 * 5, OOM), at(60 * 2, GDM)], since="boot")
    assert out.startswith("1 incident since") and "gdm.service" in out and "worker" not in out


def test_since_boot_for_lines(make_db):
    logs = [log(60 * 4, "before the boot"), log(60, "after the boot")]
    out = run_boot(make_db, logs=logs, since="boot", lines=True)
    assert "after the boot" in out and "before the boot" not in out


def test_since_boot_with_no_boot_recorded(make_db):
    with pytest.raises(query.BadQuery, match="No boot is recorded"):
        run_boot(make_db, boots=[], since="boot")


def test_since_boot_on_an_older_collector(make_db):
    path = make_db()
    raw = sqlite3.connect(path)
    raw.execute("DROP TABLE boots")
    raw.commit()
    raw.close()
    conn = db.connect(path)
    with pytest.raises(query.BadQuery, match="schema version 4"):
        query.query_logs(conn, NOW, since="boot")
    conn.close()


def test_unclean_shutdowns_are_incidents_of_the_whole_machine(make_db):
    out = run_boot(make_db, [{**UNCLEAN, "at": NOW - timedelta(hours=30)}], since="3d")
    assert "Incident #1 · unclean_shutdown · whole machine" in out
    assert "dead battery" in out and "down for" not in out  # already in the summary
    assert "boot id b1" in out  # usable with journalctl -b
    assert "whole machine" in run_boot(
        make_db, [{**UNCLEAN, "at": NOW - timedelta(hours=30)}], incident=1
    )
    only = run_boot(make_db, [at(5, GDM), {**UNCLEAN, "at": NOW - timedelta(hours=30)}],
                    since="3d", kind="unclean_shutdown")  # fmt: skip
    assert "gdm" not in only and "unclean_shutdown" in only
