#!/usr/bin/env bash
# Removes what the demo scripts left behind: their entries in the collector's
# database (including the kernel's OOM report, the crash reporter's activity
# and the restart lines they caused) and Ubuntu crash reports for python3.
#
#   demo/cleanup.sh            # show what would be removed, then remove it
#   demo/cleanup.sh --dry-run  # only show
set -euo pipefail

DB=${VANGUARD_DB:-$HOME/.local/state/vanguard/sentinel.db}
DRY=${1:-}

python3 - "$DB" "$DRY" <<'EOF'
import sqlite3, sys

db = sqlite3.connect(sys.argv[1], timeout=10)
dry = sys.argv[2] == "--dry-run"

marked = db.execute("""SELECT MIN(time), MAX(time) FROM logs
                       WHERE unit LIKE 'vgdemo-%' OR message LIKE '%vgdemo%'""").fetchone()
if marked[0] is None:
    marked = db.execute("SELECT MIN(start_time), MAX(end_time) FROM incidents WHERE unit LIKE 'vgdemo-%'").fetchone()
if marked[0] is None:
    print("No demo entries found.")
    sys.exit(0)
lo, hi = marked[0] - 2_000_000, marked[1] + 10_000_000

ids = {r[0] for r in db.execute(
    "SELECT id FROM logs WHERE unit LIKE 'vgdemo-%' OR message LIKE '%vgdemo%'")}

# Side effects of the demo inside its time window.
side = """SELECT id FROM logs WHERE time BETWEEN ? AND ? AND (
      (source = 'kernel' AND (message LIKE 'kernel: python3%' OR message LIKE 'kernel: crashy%'
                              OR message LIKE 'kernel: Memory cgroup out of memory%'
                              OR message LIKE 'kernel: oom-kill:%'
                              OR message LIKE 'kernel: Code: %'))
   OR unit IN ('whoopsie.service', 'update-notifier-crash.service', 'apport.service')
   OR message LIKE 'systemd: %whoopsie%' OR message LIKE 'systemd: %update-notifier-crash%'
   OR message LIKE 'update-notifier-crash:%'
   OR message LIKE 'systemd: user@%.service: A process of this unit has been killed by the OOM killer.'
   OR message LIKE 'systemd: vanguard-collector.service:%')"""
ids |= {r[0] for r in db.execute(side, (lo, hi))}

# The kernel prints an OOM report of ~110 lines between these two markers.
for start, end in db.execute("""
        SELECT a.id, MIN(b.id) FROM logs a JOIN logs b
          ON b.id > a.id AND b.source = 'kernel' AND b.message LIKE 'kernel: Memory cgroup out of memory: Killed process%'
        WHERE a.time BETWEEN ? AND ? AND a.source = 'kernel' AND a.message LIKE 'kernel: python3 invoked oom-killer%'
        GROUP BY a.id""", (lo, hi)).fetchall():
    ids |= {r[0] for r in db.execute(
        "SELECT id FROM logs WHERE id BETWEEN ? AND ? AND source = 'kernel'", (start, end))}

print(f"Demo entries in the database: {len(ids)}")
if dry:
    for (m,) in db.execute(f"SELECT substr(message, 1, 100) FROM logs WHERE id IN ({','.join(map(str, ids))}) "
                           "AND pattern != '' ORDER BY time"):
        print("  tagged:", m)
    sys.exit(0)
# Incidents the demo caused, whether or not their rows were already removed.
inc = {r[0] for r in db.execute(
    "SELECT id FROM incidents WHERE unit LIKE 'vgdemo-%' OR (start_time BETWEEN ? AND ? AND "
    "(unit = 'vanguard-collector.service' OR summary LIKE 'crashy%' OR summary LIKE '%python3 (pid%'))", (lo, hi))}
inc |= {r[0] for r in db.execute(
    f"SELECT DISTINCT incident_id FROM logs WHERE incident_id != 0 AND id IN ({','.join(map(str, ids))})")}
print(f"Demo incidents: {len(inc)}")
db.executemany("DELETE FROM logs WHERE id = ?", [(i,) for i in ids])
db.executemany("DELETE FROM logs WHERE incident_id = ?", [(i,) for i in inc])
db.executemany("DELETE FROM incidents WHERE id = ?", [(i,) for i in inc])
db.commit()
print("Removed.")
EOF

shopt -s nullglob
for f in /var/crash/_usr_bin_python3*."$(id -u)".crash; do
	if [ -O "$f" ]; then
		if [ "$DRY" = --dry-run ]; then echo "Crash report: $f"; else rm -f "$f" && echo "Removed crash report: $f"; fi
	fi
done
