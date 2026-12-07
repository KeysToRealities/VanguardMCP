"""query_logs speed on a 1,000,000-row database (the Sprint 3 target: 50 ms).

Building the database takes about a minute, so this runs only when asked:

    VANGUARD_SPEED=1 .venv/bin/python -m pytest -q mcp_server/tests/test_speed.py -s
"""

import itertools
import os
import random
import sqlite3
import time
from datetime import timedelta
from pathlib import Path

import pytest

from mcp_server import db, query
from mcp_server.tests.conftest import NOW, SCHEMA, micros

pytestmark = pytest.mark.skipif(not os.environ.get("VANGUARD_SPEED"), reason="VANGUARD_SPEED unset")

ROWS = 1_000_000
BUDGET_MS = 50
SPAN = timedelta(days=7)  # the collector's default retention

# Severity mix of a real journal: mostly info, few errors, critical is rare.
SEVERITY_WEIGHTS = [1, 1, 3, 400, 1500, 2000, 95000, 1095]
UNITS = [f"svc{i}.service" for i in range(60)] + ["", "", "", "gdm.service", "quiet.service"]
UNIT_WEIGHTS = [10] * 60 + [100, 100, 100, 10, 0.01]
WORDS = (
    "started stopped listening connection accepted closed request handled timeout retry "
    "session opened user device mounted network link up down address already in use "
    "permission denied memory cache flush disk write read sync worker batch done"
).split()


@pytest.fixture(scope="module")
def big_db(tmp_path_factory) -> Path:
    path = tmp_path_factory.mktemp("speed") / "million.db"
    rng = random.Random(7)
    conn = sqlite3.connect(path)
    conn.execute("PRAGMA journal_mode=WAL")
    conn.execute("PRAGMA synchronous=OFF")
    conn.executescript(SCHEMA)
    start = micros(NOW - SPAN)
    step = int(SPAN.total_seconds() * 1_000_000) // ROWS

    def rows():
        for i in range(ROWS):
            yield (
                int(start) + i * step,
                rng.choices(range(8), SEVERITY_WEIGHTS)[0],
                "journald",
                rng.choices(UNITS, UNIT_WEIGHTS)[0],
                " ".join(rng.choices(WORDS, k=rng.randint(4, 12))),
            )

    it = rows()
    while batch := list(itertools.islice(it, 50_000)):
        conn.executemany(
            "INSERT INTO logs (time, severity, source, unit, message) VALUES (?, ?, ?, ?, ?)",
            batch,
        )
    conn.commit()
    conn.execute("ANALYZE")  # the collector's database gets the same from PRAGMA optimize
    conn.commit()
    conn.close()
    return path


CASES = {
    "lines, defaults": dict(lines=True),
    "lines, 1h": dict(lines=True, since="1h"),
    "lines, 7d": dict(lines=True, since="7d"),
    "severity error, 7d": dict(severity="error", since="7d"),
    "severity crit (rare), 7d": dict(severity="crit", since="7d"),
    "severity debug, 7d": dict(severity="debug", since="7d"),
    "busy service, 7d": dict(lines=True, service="svc3", since="7d"),
    "quiet service, 7d": dict(lines=True, service="quiet.service", since="7d"),
    "service + error, 7d": dict(service="svc3", severity="error", since="7d"),
    "common word, 7d": dict(text="started", since="7d"),
    "two words, 7d": dict(text="address already", since="7d"),
    "rare word, 7d": dict(text="nonexistentword", since="7d"),
    "word + service, 7d": dict(text="timeout", service="svc3", since="7d"),
    "word + error, 7d": dict(text="denied", severity="error", since="7d"),
    "word + crit + service": dict(text="denied", severity="crit", service="svc3", since="7d"),
    # A common word with a narrow filter reads FTS_SCAN matches, then falls back.
    "common word + crit": dict(text="started", severity="crit", since="7d"),
    "common word + quiet service": dict(text="started", service="quiet.service", since="7d"),
    "common word, old window": dict(text="started", since="6d", until="5d"),
    "limit 200, 7d": dict(lines=True, since="7d", limit=200),
    "no incidents fallback": dict(since="7d"),
    "until, 2d window": dict(lines=True, since="5d", until="3d"),
}


TAIL_CASES = {
    "tail, defaults": dict(),
    "tail 500": dict(count=500),
    "tail, quiet service": dict(service="quiet.service"),
    "tail, crit only": dict(severity="crit"),
}


@pytest.mark.parametrize("case", TAIL_CASES)
def test_tail_is_fast(big_db, case):
    conn = db.connect(big_db)
    try:
        query.tail_logs(conn, NOW, **TAIL_CASES[case])
        best = (
            min(
                (
                    lambda t0: (
                        query.tail_logs(conn, NOW, **TAIL_CASES[case]),
                        time.perf_counter() - t0,
                    )
                )(time.perf_counter())[1]
                for _ in range(3)
            )
            * 1000
        )
    finally:
        conn.close()
    print(f"\n  {case:<28} {best:7.1f} ms")
    assert best < BUDGET_MS, f"{case}: {best:.1f} ms"


@pytest.mark.parametrize("case", CASES)
def test_every_filter_combination_is_fast(big_db, case):
    conn = db.connect(big_db)
    try:
        query.query_logs(conn, NOW, **CASES[case])  # warm the page cache once
        times = []
        for _ in range(3):
            t0 = time.perf_counter()
            query.query_logs(conn, NOW, **CASES[case])
            times.append((time.perf_counter() - t0) * 1000)
    finally:
        conn.close()
    best = min(times)
    print(f"\n  {case:<28} {best:7.1f} ms")
    assert best < BUDGET_MS, f"{case}: {best:.1f} ms"
