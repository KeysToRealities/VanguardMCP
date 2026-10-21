#!/usr/bin/env bash
# Shows the collector recovering from things that would lose or duplicate
# data in a naive logger.
#
#   demo/resilience.sh restart   # kill -9 the running service; systemd brings
#                                # it back and nothing is stored twice
#   demo/resilience.sh cursor    # corrupt the saved bookmark on a copy of the
#                                # database; the collector recovers by itself
#
# Run demo/cleanup.sh afterwards to remove the demo entries.
set -euo pipefail

SERVICE=vanguard-collector
DB=${VANGUARD_DB:-$HOME/.local/state/vanguard/sentinel.db}
BIN=${VANGUARD_BIN:-$HOME/.local/bin/vanguard-collector}

if [ -t 1 ]; then B=$'\033[1m' R=$'\033[0m'; else B= R=; fi
say() { printf '\n%s▶ %s%s\n' "$B" "$1" "$R"; }
note() { printf '  %s\n' "$1"; }

dupes() {
	python3 - "$DB" <<'EOF'
import sqlite3, sys, time
db = sqlite3.connect(f"file:{sys.argv[1]}?mode=ro", uri=True, timeout=5)
since = int((time.time() - 600) * 1e6)
print(db.execute("""SELECT COUNT(*) FROM (SELECT 1 FROM logs WHERE time > ?
                    GROUP BY time, unit, message HAVING COUNT(*) > 1)""", (since,)).fetchone()[0])
EOF
}

stored() {
	python3 - "$1" "$2" <<'EOF'
import sqlite3, sys
db = sqlite3.connect(f"file:{sys.argv[1]}?mode=ro", uri=True, timeout=5)
print(db.execute("SELECT COUNT(*) FROM logs WHERE message LIKE ?", ("%" + sys.argv[2] + "%",)).fetchone()[0])
EOF
}

restart() {
	local pid restarts tag
	pid=$(systemctl --user show -p MainPID --value $SERVICE)
	restarts=$(systemctl --user show -p NRestarts --value $SERVICE)
	say "Crash: kill -9 the collector (PID $pid)"
	note "Duplicates in the last 10 minutes before: $(dupes)"
	kill -KILL "$pid"
	tag="vgdemo-gap-$RANDOM"
	logger -t vgdemo "$tag written while the collector was down"
	note "Killed. One log line was written while it was down. Waiting for systemd..."
	sleep 6
	note "Service: $(systemctl --user is-active $SERVICE), new PID $(systemctl --user show -p MainPID --value $SERVICE), restarts $restarts -> $(systemctl --user show -p NRestarts --value $SERVICE)"
	sleep 2
	note "Line written while down was stored: $([ "$(stored "$DB" "$tag")" = 1 ] && echo yes || echo NO)"
	note "Duplicates in the last 10 minutes after: $(dupes)"
}

cursor() {
	local tag
	DEMO_DIR=$(mktemp -d); local dir=$DEMO_DIR
	trap 'rm -rf "$DEMO_DIR"' EXIT
	say "Corrupted bookmark: break the saved cursor in a copy of the database"
	python3 - "$DB" "$dir/copy.db" <<'EOF'
import sqlite3, sys
src = sqlite3.connect(f"file:{sys.argv[1]}?mode=ro", uri=True)
dst = sqlite3.connect(sys.argv[2]); src.backup(dst)
dst.execute("UPDATE collector_state SET value = 'not-a-cursor' WHERE key = 'journald_cursor'")
dst.commit()
EOF
	note "Copy made, cursor set to 'not-a-cursor'. Starting a second collector on the copy..."
	"$BIN" -db "$dir/copy.db" >"$dir/out.log" 2>&1 &
	local pid=$!
	sleep 3
	tag="vgdemo-cursor-$RANDOM"
	logger -t vgdemo "$tag written after the cursor was corrupted"
	sleep 3
	kill -TERM "$pid"; wait "$pid" 2>/dev/null || true
	note "What the collector logged:"
	grep -E 'rejected|resuming' "$dir/out.log" | sed -E 's/^[0-9/]+ [0-9:]+ /    /; s/(.{150}).*/\1.../'
	note "New line stored after recovery: $([ "$(stored "$dir/copy.db" "$tag")" = 1 ] && echo yes || echo NO)"
	note "(Your real database was not touched.)"
}

case "${1:-}" in
	restart) restart ;;
	cursor) cursor ;;
	*) awk 'NR > 1 && /^#/ { sub(/^# ?/, ""); print; next } NR > 1 { exit }' "$0"; exit 2 ;;
esac
