# VanGuardMCP terminal commands

Go commands run from `~/VanguardMCP/collector`. Demo and Git commands run from
`~/VanguardMCP`. SQL lines are typed inside `sqlite3`.

## Build and install the collector

```sh
cd ~/VanguardMCP/collector
```
Go to the Go module. Every Go command runs from here.

```sh
go build -o ~/.local/bin/vanguard-collector ./cmd/collector
```
Compile the collector into the place the service runs it from.

```sh
mkdir -p ~/.config/systemd/user && cp vanguard-collector.service ~/.config/systemd/user/
```
Install the service file.

```sh
systemctl --user daemon-reload && systemctl --user enable --now vanguard-collector
```
Load the service, start it, and start it at every login.

```sh
loginctl enable-linger $USER
```
Keep it running after logout and start it at boot. Only needed once.

## Control the service

| Command | What it does |
|---|---|
| `systemctl --user status vanguard-collector` | Is it running, since when, and its last log lines |
| `systemctl --user is-active vanguard-collector` | Prints just `active` or `inactive` |
| `journalctl --user -u vanguard-collector -f` | Follow the collector's own messages (Ctrl+C to stop) |
| `systemctl --user restart vanguard-collector` | Restart, for example after deploying a new build |
| `systemctl --user stop vanguard-collector` | Stop until the next login or boot. Nothing is lost; it catches up when started |
| `systemctl --user start vanguard-collector` | Start it again |
| `systemctl --user disable --now vanguard-collector` | Stop it and turn off autostart |
| `systemctl --user enable vanguard-collector` | Turn autostart back on |

## Deploy a change

```sh
cd ~/VanguardMCP/collector && go build -o ~/.local/bin/vanguard-collector ./cmd/collector && systemctl --user restart vanguard-collector
```
Rebuild and restart in one line. Schema upgrades run automatically on start.

```sh
~/.local/bin/vanguard-collector -db /tmp/test.db -retention 48h
```
Run a second collector by hand against a test database. Never point it at the
service's database while the service is running.

### Collector flags

| Flag | Default | Meaning |
|---|---|---|
| `-db` | `sentinel.db` | Path to the SQLite file (the service uses `~/.local/state/vanguard/sentinel.db`) |
| `-retention` | `168h` (7 days) | How long to keep logs. Must be greater than 0 |
| `-cleanup-interval` | `1h` | How often to delete expired logs. Must be greater than 0 |

## Run the tests

| Command | What it does |
|---|---|
| `go test ./...` | All tests, one `ok` per package |
| `go test ./... -v` | Every test and sub-case by name |
| `go test ./internal/store/ -run TestLinkOOMKill -v` | One test |
| `go test -race ./...` | With Go's race detector (slower) |
| `go vet ./... && gofmt -l .` | Static checks; `gofmt` prints any file that isn't formatted |

## Look inside the database

```sh
sqlite3 -readonly ~/.local/state/vanguard/sentinel.db
```
Open it read-only. Install with `sudo apt install sqlite3` if needed. Type
`.mode box` for readable tables and `.quit` to leave.

The 20 newest log lines:
```sql
SELECT datetime(time/1000000,'unixepoch','localtime') AS t, severity, unit, message
FROM logs ORDER BY time DESC LIMIT 20;
```

Errors and worse (severity 0–3):
```sql
SELECT datetime(time/1000000,'unixepoch','localtime') AS t, unit, message
FROM logs WHERE severity <= 3 ORDER BY time DESC LIMIT 20;
```

The 10 newest incidents:
```sql
SELECT id, datetime(start_time/1000000,'unixepoch','localtime') AS t, kind, unit, summary
FROM incidents ORDER BY start_time DESC LIMIT 10;
```

The lines linked to one incident (replace 21 with its id):
```sql
SELECT message FROM logs WHERE incident_id = 21 ORDER BY time;
```

An incident's folded kernel report:
```sql
SELECT report FROM incidents WHERE id = 21;
```

How many lines of each failure type are stored:
```sql
SELECT pattern, COUNT(*) FROM logs WHERE pattern != '' GROUP BY pattern;
```

Kernel messages only:
```sql
SELECT datetime(time/1000000,'unixepoch','localtime') AS t, message
FROM logs WHERE source = 'kernel' ORDER BY time DESC LIMIT 20;
```

Database size on disk:
```sh
du -h ~/.local/state/vanguard/sentinel.db*
```

Severity numbers: 0 emergency, 1 alert, 2 critical, 3 error, 4 warning,
5 notice, 6 info, 7 debug.

## Run the demo

| Command | What it does |
|---|---|
| `python3 demo/watch.py --minutes 60` | Terminal 1: the live view (Ctrl+C to stop) |
| `demo/trigger.sh oom` | Out-of-memory kill: 400 MB under a 64 MB limit |
| `demo/trigger.sh segfault` | A process reads memory address 0 |
| `demo/trigger.sh fail` | A service exits with an error code |
| `demo/trigger.sh port` | A program binds a port that's already taken |
| `demo/trigger.sh disk` | A program writes to a full device |
| `demo/trigger.sh exception` | A Python service crashes with an error no pattern knows |
| `demo/trigger.sh all` | All six, a few seconds apart |
| `demo/resilience.sh restart` | `kill -9` the collector and show it recover |
| `demo/resilience.sh cursor` | Corrupt the bookmark on a database copy and show it recover |
| `demo/cleanup.sh --dry-run` | List what the demo left behind |
| `demo/cleanup.sh` | Remove all demo entries, incidents and crash reports |

## Look at the raw source: the journal

| Command | What it does |
|---|---|
| `journalctl -f` | Everything journald receives, live |
| `journalctl -k -n 20` | The 20 newest kernel messages. If this is empty, the collector can't see kernel messages either |
| `journalctl -o json -n 1 \| python3 -m json.tool` | One entry exactly as the collector receives it |

## Troubleshooting

| Command | What it does |
|---|---|
| `id -nG` | Your groups. `adm`, `wheel` or `systemd-journal` lets the collector read system and kernel logs |
| `sudo usermod -aG systemd-journal $USER` | Grant journal access if needed, then log out and back in |
| `loginctl show-user $USER -p Linger` | Should print `Linger=yes` |
| `ls /var/crash/` | Ubuntu crash reports, if a demo segfault left one |

## Save your work

```sh
cd ~/VanguardMCP && git status
```
What changed. The database, binary and `.venv/` never appear here.

```sh
git add -A && git commit -m "describe the change" && git push
```
Commit everything and send it to GitHub.

## MCP server (Sprint 3)

```bash
# One-time setup: Python environment for the server
cd ~/VanguardMCP && python3 -m venv .venv && .venv/bin/pip install -r requirements-dev.txt

# Register it with Claude Code (all projects); then `claude mcp list` shows "vanguard"
claude mcp add vanguard -s user -- ~/VanguardMCP/.venv/bin/python ~/VanguardMCP/mcp_server/server.py

# Use a different database file (default: ~/.local/state/vanguard/sentinel.db)
claude mcp add vanguard -s user -e VANGUARD_DB=/var/lib/vanguard/sentinel.db -- ~/VanguardMCP/.venv/bin/python ~/VanguardMCP/mcp_server/server.py

# Tests and lint
.venv/bin/python -m pytest -q mcp_server && .venv/bin/ruff check mcp_server
```

## End-to-end demo

```bash
demo/ask.sh oom            # trigger an OOM kill, then ask Claude Code why (tools: query_logs, tail_logs only)
demo/ask.sh port --watch   # any failure; --watch prints each tool call Claude makes
demo/cleanup.sh            # afterwards: remove the demo entries
```
One Claude Code request per run.
