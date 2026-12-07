#!/usr/bin/env bash
# The end-to-end demo: set off a real failure, then ask Claude Code why it
# happened. Claude may only use VanGuardMCP's two tools (no shell, no file
# reads), so its answer has to come from the logs the collector recorded.
#
#   demo/ask.sh oom          # oom | segfault | fail | port | disk | exception
#   demo/ask.sh oom --watch  # also print each tool call as it happens
#
# Needs: the collector running, the vanguard server registered with Claude
# Code (see the README), and a signed-in `claude`. Each run is one Claude
# Code request on your account. Run demo/cleanup.sh afterwards.
set -euo pipefail

cd "$(dirname "$0")/.."
failure=${1:-}
watch=${2:-}

# The question a developer would ask: it names the service, not the cause.
case "$failure" in
	oom)       question="My vgdemo-oom service keeps dying. Why?" ;;
	segfault)  question="My vgdemo-segfault service just crashed. What happened?" ;;
	fail)      question="vgdemo-fail won't stay up. What's wrong with it?" ;;
	port)      question="My vgdemo-port service failed to start. Why?" ;;
	disk)      question="vgdemo-disk is failing when it writes. What's going on?" ;;
	exception) question="vgdemo-exception keeps failing. Can you tell me why?" ;;
	*)
		echo "usage: demo/ask.sh oom|segfault|fail|port|disk|exception [--watch]" >&2
		exit 2
		;;
esac

for cmd in claude systemctl; do
	command -v "$cmd" >/dev/null || { echo "$cmd not found" >&2; exit 1; }
done
if ! systemctl --user is-active --quiet vanguard-collector; then
	echo "The collector isn't running: systemctl --user start vanguard-collector" >&2
	exit 1
fi

if [ -t 1 ]; then B=$'\033[1m' R=$'\033[0m'; else B= R=; fi

demo/trigger.sh "$failure"

# The collector stores lines within a second and groups a failure's lines
# into an incident once they've settled for 3 seconds.
printf '\n%s▶ Waiting for the collector to record it%s\n' "$B" "$R"
sleep 6

printf '\n%s▶ Asking Claude Code:%s %s\n' "$B" "$R" "$question"
printf '  (allowed tools: query_logs and tail_logs only)\n\n'

tools="mcp__vanguard__query_logs,mcp__vanguard__tail_logs"
if [ "$watch" = "--watch" ]; then
	# Stream events and show each tool call, then the final answer.
	claude -p "$question" --allowedTools "$tools" --output-format stream-json --verbose |
		python3 -c '
import json, sys
for line in sys.stdin:
    try:
        ev = json.loads(line)
    except ValueError:
        continue
    if ev.get("type") == "assistant":
        for part in ev["message"].get("content", []):
            if part.get("type") == "tool_use":
                args = ", ".join(f"{k}={v!r}" for k, v in part["input"].items())
                name = part["name"].removeprefix("mcp__vanguard__")
                print(f"  → {name}({args})", flush=True)
    elif ev.get("type") == "result":
        print("\n" + ev.get("result", ""), flush=True)
'
else
	claude -p "$question" --allowedTools "$tools"
fi
