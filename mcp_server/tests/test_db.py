import sqlite3
from datetime import timedelta

import pytest

from mcp_server import db
from mcp_server.tests.conftest import NOW


def fresh_state(**overrides):
    state = {
        db.HEARTBEAT_KEY: NOW - timedelta(seconds=20),
        db.NEWEST_ENTRY_KEY: NOW - timedelta(seconds=30),
        db.LAST_KERNEL_KEY: NOW - timedelta(hours=2),
    }
    state.update(overrides)
    return state


def warnings_for(make_db, **state):
    conn = db.connect(make_db(state=fresh_state(**state)))
    try:
        return db.freshness(conn, now=NOW).warnings
    finally:
        conn.close()


def test_writes_are_refused(make_db):
    conn = db.connect(make_db())
    with pytest.raises(sqlite3.OperationalError, match="readonly"):
        conn.execute("INSERT INTO collector_state VALUES ('x', 'y')")
    with pytest.raises(sqlite3.OperationalError, match="readonly"):
        conn.execute("DELETE FROM logs")
    conn.close()


def test_missing_database_says_how_to_fix(tmp_path):
    with pytest.raises(db.DatabaseUnavailable, match="hasn't run yet.*systemctl --user start"):
        db.connect(tmp_path / "nope.db")


def test_old_schema_is_rejected(make_db):
    with pytest.raises(db.DatabaseUnavailable, match="older collector.*version 2, need 3"):
        db.connect(make_db(version=2))


def test_default_path_honours_env(monkeypatch, tmp_path):
    monkeypatch.setenv("VANGUARD_DB", str(tmp_path / "x.db"))
    assert db.default_db_path() == tmp_path / "x.db"
    monkeypatch.delenv("VANGUARD_DB")
    monkeypatch.setenv("XDG_STATE_HOME", str(tmp_path))
    assert db.default_db_path() == tmp_path / "vanguard" / "sentinel.db"


def test_fresh_collector_has_no_warnings(make_db):
    assert warnings_for(make_db) == []


def test_stale_heartbeat_warns_with_age(make_db):
    (w,) = warnings_for(make_db, heartbeat_at=NOW - timedelta(days=3))
    assert "last ran" in w and "3 days ago" in w


def test_heartbeat_just_under_limit_is_fine(make_db):
    assert warnings_for(make_db, heartbeat_at=NOW - timedelta(seconds=119)) == []


def test_no_heartbeat_means_old_collector(make_db):
    conn = db.connect(make_db(state={}))
    (w,) = db.freshness(conn, now=NOW).warnings
    assert "never recorded a heartbeat" in w


def test_kernel_silence_warns_when_other_logs_arrive(make_db):
    (w,) = warnings_for(make_db, last_kernel_at=NOW - timedelta(days=2))
    assert "no kernel messages" in w and "systemd-journal" in w


def test_kernel_never_seen_warns(make_db):
    (w,) = warnings_for(make_db, last_kernel_at=None)
    assert "stored ever" in w


def test_kernel_silence_ignored_when_everything_is_quiet(make_db):
    # Nothing new at all: the heartbeat check covers this, not the kernel one.
    assert (
        warnings_for(
            make_db,
            newest_entry_at=NOW - timedelta(hours=5),
            last_kernel_at=NOW - timedelta(days=2),
        )
        == []
    )


@pytest.mark.parametrize(
    ("seconds", "want"),
    [
        (5, "just now"),
        (180, "3 min ago"),
        (7200, "2 h ago"),
        (86400, "1 day ago"),
        (3 * 86400, "3 days ago"),
    ],
)
def test_ago(seconds, want):
    assert db.ago(timedelta(seconds=seconds)) == want
