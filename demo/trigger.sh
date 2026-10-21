#!/usr/bin/env bash
# Sets off real failures in throwaway systemd services so the collector can
# recognize them. Each runs as your user, is removed when it finishes, and
# can't affect anything else on the machine.
#
#   demo/trigger.sh oom        # kernel OOM-kills a process at its 64 MB limit
#   demo/trigger.sh segfault   # a process reads address 0 and crashes
#   demo/trigger.sh fail       # a service exits with an error code
#   demo/trigger.sh port       # a program binds a port that's already taken
#   demo/trigger.sh disk       # a program writes to a full device
#   demo/trigger.sh exception  # a service crashes with an error no pattern knows
#   demo/trigger.sh all        # all six, a few seconds apart
#
# Run demo/cleanup.sh afterwards to remove the demo entries.
set -euo pipefail

if [ -t 1 ]; then B=$'\033[1m' R=$'\033[0m'; else B= R=; fi
say() { printf '\n%s▶ %s%s\n' "$B" "$1" "$R"; }
note() { printf '  %s\n' "$1"; }

# Every demo unit is named vgdemo-*, so cleanup.sh can find what we caused.
run() {
	local name=$1; shift
	systemd-run --user --quiet --wait --collect --unit="vgdemo-$name" "$@" >/dev/null 2>&1 || true
}

oom() {
	say "OOM kill: allocate 400 MB inside a service limited to 64 MB"
	note "The kernel's OOM killer will stop it. Watch for OOM KILL from the kernel."
	run oom -p MemoryMax=64M -p MemorySwapMax=0 python3 -c "x = bytearray(400 * 1024 * 1024)"
	note "done"
}

segfault() {
	say "Segfault: a process reads memory address 0"
	note "The kernel reports the crash. Watch for SEGFAULT, and systemd's SERVICE FAILED."
	# A renamed copy of python3: Ubuntu's crash reporter ignores programs that
	# didn't come from a package, so no "problem detected" pop-up appears.
	local dir="${XDG_RUNTIME_DIR:-/tmp}/vgdemo"
	mkdir -p "$dir" && cp /usr/bin/python3 "$dir/crashy"
	run segfault -E PYTHONHOME=/usr "$dir/crashy" -c "import ctypes; ctypes.string_at(0)"
	rm -rf "$dir"
	note "done"
}

fail() {
	say "Service failure: a service exits with code 3"
	note "systemd gives up on it. Watch for SERVICE FAILED with result exit-code."
	run fail sh -c "echo 'starting up'; exit 3"
	note "done"
}

port() {
	local p=$(( 47000 + RANDOM % 1000 ))
	say "Port in use: a program binds port $p twice"
	note "The second bind fails with 'Address already in use'. Watch for PORT IN USE."
	run port python3 -c "
import socket
a = socket.socket(); a.bind(('127.0.0.1', $p)); a.listen()
b = socket.socket(); b.bind(('127.0.0.1', $p))"
	note "done"
}

disk() {
	say "Disk full: a program writes to /dev/full"
	note "Every write fails with 'No space left on device'. Watch for DISK FULL."
	run disk python3 -c "f = open('/dev/full', 'w'); f.write('x'); f.close()"
	note "done"
}

exception() {
	say "Unrecognized crash: a Python service divides by zero"
	note "No pattern knows this error. Watch the failure link the service's own output"
	note "and quote the error line in its summary."
	run exception python3 -c "
import sys
print('starting worker')
print('warning: config missing, using defaults', file=sys.stderr)
total, count = 120, 0
print(total / count)"
	note "done"
}

logger -t vgdemo "demo trigger: ${1:-}" # marks the start, for cleanup.sh

case "${1:-}" in
	oom) oom ;;
	segfault) segfault ;;
	fail) fail ;;
	port) port ;;
	disk) disk ;;
	exception) exception ;;
	all) oom; sleep 3; segfault; sleep 3; fail; sleep 3; port; sleep 3; disk; sleep 3; exception ;;
	*) awk 'NR > 1 && /^#/ { sub(/^# ?/, ""); print; next } NR > 1 { exit }' "$0"; exit 2 ;;
esac
