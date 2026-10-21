#!/usr/bin/env python3
"""Live terminal view of what the VanGuardMCP collector has stored.

Shows whether the collector is running, how fresh the data is, the incidents
it has recorded (each failure grouped with its log lines and the service it
hit), other errors that match no known pattern, and the newest journal lines,
refreshing once a second.
Opens the database read-only, the same way the Sprint 3 MCP server will.

    python3 demo/watch.py                 # last 10 minutes, refresh every 1s
    python3 demo/watch.py --minutes 30
    python3 demo/watch.py --once          # print one frame and exit
"""

import argparse
import json
import os
import re
import shutil
import sqlite3
import subprocess
import sys
import time

DEFAULT_DB = os.path.expanduser("~/.local/state/vanguard/sentinel.db")
SERVICE = "vanguard-collector"

USE_COLOR = sys.stdout.isatty() and "NO_COLOR" not in os.environ


def c(code, text):
    return f"\033[{code}m{text}\033[0m" if USE_COLOR else text


BOLD, DIM = "1", "2"
PATTERN_STYLE = {
    "oom_kill": ("1;31", "OOM KILL"),
    "segfault": ("1;35", "SEGFAULT"),
    "core_dump": ("1;35", "CORE DUMP"),
    "service_failed": ("1;33", "SERVICE FAILED"),
    "port_in_use": ("1;36", "PORT IN USE"),
    "disk_full": ("1;34", "DISK FULL"),
}
SEVERITY = ["EMERG", "ALERT", "CRIT", "ERR", "WARN", "NOTICE", "INFO", "DEBUG"]

# Which extracted details to show for each pattern, in order.
DETAIL_KEYS = {
    "oom_kill": ["process", "pid", "anon_rss_kb", "scope", "killer", "cgroup"],
    "segfault": ["process", "pid", "object", "address"],
    "core_dump": ["process", "pid", "uid"],
    "service_failed": ["unit", "result"],
    "port_in_use": ["unit", "port"],
    "disk_full": ["unit"],
}


def service_state():
    try:
        out = subprocess.run(
            ["systemctl", "--user", "is-active", SERVICE],
            capture_output=True, text=True, timeout=2,
        ).stdout.strip()
        return out or "unknown"
    except (OSError, subprocess.TimeoutExpired):
        return "unknown"


def ago(seconds):
    if seconds < 60:
        return f"{seconds:.0f}s ago"
    if seconds < 3600:
        return f"{seconds / 60:.0f}m ago"
    return f"{seconds / 3600:.1f}h ago"


def describe(pattern, details):
    parts = []
    for key in DETAIL_KEYS.get(pattern, sorted(details)):
        if key not in details:
            continue
        value = details[key]
        if key == "anon_rss_kb":
            parts.append(f"{int(value) / 1024:.0f} MB in use")
        elif key == "pid":
            parts.append(f"pid {value}")
        elif key == "result":
            parts.append(f"result {value}")
        elif key == "port":
            parts.append(f"port {value}")
        elif key == "object":
            parts.append(f"in {value}")
        elif key == "address":
            parts.append(f"at address {value}")
        elif key == "killer":
            parts.append(f"killed by {value}")
        elif key == "scope":
            parts.append("cgroup limit" if value == "cgroup" else "system out of memory")
        else:
            parts.append(value)
    return " · ".join(parts)


NUMBERS = re.compile(r"\d+")


def other_errors(db, since, limit=5):
    """Errors (severity 0-3) that match no pattern and belong to no incident,
    grouped by text with numbers ignored, most frequent first."""
    groups = {}
    for t, unit, message in db.execute(
        "SELECT time, unit, message FROM logs "
        "WHERE severity <= 3 AND pattern = '' AND incident_id = 0 AND time >= ?",
        (since,),
    ):
        key = (unit, NUMBERS.sub("N", message))
        n, last, _ = groups.get(key, (0, 0, message))
        groups[key] = (n + 1, max(last, t), message if t >= last else _)
    ranked = sorted(groups.items(), key=lambda kv: (-kv[1][0], -kv[1][1]))
    return [(n, last, unit, msg) for (unit, _), (n, last, msg) in ranked[:limit]]


def frame(db, minutes):
    now = time.time()
    since = int((now - minutes * 60) * 1e6)
    width, height = shutil.get_terminal_size((100, 30))
    other = other_errors(db, since)
    # Each incident takes 3 lines; leave room for the header, the other-errors
    # section and the journal panel.
    max_failures = max(2, (height - 13 - len(other) - 3) // 3)
    lines = []

    state = service_state()
    total, newest = db.execute("SELECT COUNT(*), MAX(time) FROM logs").fetchone()
    fresh = ago(now - newest / 1e6) if newest else "no data"
    state_txt = c("1;32", "● running") if state == "active" else c("1;31", f"● {state}")
    lines.append(c(BOLD, "VanGuardMCP collector") + f"   {state_txt}   "
                 + c(DIM, f"{total:,} entries stored · newest {fresh}"))
    lines.append(c(DIM, "─" * min(width, 100)))

    incidents = db.execute(
        "SELECT start_time, kind, unit, summary, details, id FROM incidents "
        "WHERE start_time >= ? ORDER BY start_time DESC",
        (since,),
    ).fetchall()

    def label_of(kind, details):
        # A service failure with a known cause is shown as that cause.
        cause = details.get("cause", "") if kind == "service_failed" else ""
        return cause or kind

    counts = {}
    for _, kind, _, _, details, _ in incidents:
        k = label_of(kind, json.loads(details) if details else {})
        counts[k] = counts.get(k, 0) + 1
    summary = []
    for pattern, (style, label) in PATTERN_STYLE.items():
        n = counts.get(pattern, 0)
        summary.append(c(style, f"{label} {n}") if n else c(DIM, f"{label} 0"))
    lines.append(c(BOLD, f"Incidents, last {minutes} min:  ") + "   ".join(summary))
    lines.append("")

    pending = db.execute(
        "SELECT COUNT(*) FROM logs WHERE pattern != '' AND incident_id = 0 AND time >= ?", (since,)
    ).fetchone()[0]
    if not incidents:
        lines.append(c(DIM, "  No incidents yet. Trigger a failure and it will appear here."))
    for t, kind, unit, text, details, inc_id in incidents[:max_failures]:
        d = json.loads(details) if details else {}
        style, label = PATTERN_STYLE.get(label_of(kind, d), (BOLD, kind.upper()))
        stamp = time.strftime("%H:%M:%S", time.localtime(t / 1e6))
        linked = db.execute("SELECT COUNT(*) FROM logs WHERE incident_id = ?", (inc_id,)).fetchone()[0]
        folded = int(d.get("folded_lines", 0))
        grouped = f"{linked} log lines linked" + (f" · {folded} kernel lines folded into its report" if folded else "")
        lines.append(f"  {c(DIM, stamp)}  {c(style, f'{label:<15}')} {c(BOLD, unit or '(no service)')}")
        lines.append(f"            {text[:max(20, min(width, 130) - 12)]}")
        lines.append(c(DIM, f"            {grouped}"))
    if pending:
        lines.append(c(DIM, f"  … {pending} recognized line(s) being grouped into incidents"))
    lines.append("")

    lines.append(c(BOLD, f"Other errors, last {minutes} min") + c(DIM, "  (severity error or worse, no recognized pattern)"))
    if not other:
        lines.append(c(DIM, "  None."))
    for n, last, unit, text in other:
        stamp = time.strftime("%H:%M:%S", time.localtime(last / 1e6))
        times = c("31", f"{n}×") if n > 1 else c(DIM, " 1×")
        where = c(DIM, f"{(unit or 'kernel')[:24]:<24}")
        lines.append(f"  {c(DIM, stamp)}  {times:>4}  {where}  {text[:max(20, min(width, 130) - 40)]}")
    lines.append("")

    lines.append(c(BOLD, "Newest journal entries"))
    for t, sev, source, unit, message in db.execute(
        "SELECT time, severity, source, unit, message FROM logs ORDER BY time DESC LIMIT 5"
    ):
        stamp = time.strftime("%H:%M:%S", time.localtime(t / 1e6))
        sev_txt = SEVERITY[sev] if 0 <= sev < 8 else str(sev)
        sev_txt = c("31", f"{sev_txt:<6}") if sev <= 3 else c(DIM, f"{sev_txt:<6}")
        text = message[:max(20, min(width, 120) - 18)]
        lines.append(f"  {c(DIM, stamp)}  {sev_txt}  {text}")
    return "\n".join(lines)


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--db", default=DEFAULT_DB, help="database path (default: the service's)")
    ap.add_argument("--minutes", type=int, default=10, help="how far back to list failures (default 10)")
    ap.add_argument("--once", action="store_true", help="print one frame and exit")
    args = ap.parse_args()

    if not os.path.exists(args.db):
        sys.exit(f"No database at {args.db}. Is the collector installed and running?")
    db = sqlite3.connect(f"file:{args.db}?mode=ro", uri=True, timeout=5)

    if args.once:
        print(frame(db, args.minutes))
        return
    try:
        while True:
            out = frame(db, args.minutes)
            sys.stdout.write("\033[H\033[J" + out + "\n")
            sys.stdout.flush()
            time.sleep(1)
    except KeyboardInterrupt:
        print()


if __name__ == "__main__":
    main()
