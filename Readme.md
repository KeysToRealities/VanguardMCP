# VanGuardMCP

# Project Description

VanGuardMCP gives an AI agent access to a Linux machine's system logs through
the Model Context Protocol (MCP). It has two parts:

1. **Collector (Go):** runs in the background whether or not an agent is
   connected. It streams the systemd journal, including kernel messages, into
   a local SQLite database, tags common failures as they arrive, and deletes
   entries older than the retention window.
2. **MCP server (Python):** reads that database and exposes it to agents
   through two tools: `query_logs` (search by time range, severity, unit or text)
   and `tail_logs` (the most recent entries). *Planned for Sprint 3.*

The two parts only share the SQLite file. It runs in WAL mode, so the server
can read while the collector keeps writing.

### Status

| Component | State |
|---|---|
| SQLite storage (indexes, full-text search) | Done |
| journald streaming with resume cursor | Done |
| Retention cleanup | Done |
| Kernel messages (through journald) | Done |
| Failure pattern recognition | Done |
| Recovery from a corrupted resume cursor | Done |
| Incident linking (failures grouped, service attached) | Done |
| systemd unit for the collector | Done |
| Python MCP server | Planned |

### Recognized failures

Each log row has a `pattern` column naming the failure it shows, if any, and
a `details` column with what was extracted from the message as JSON.

| `pattern` | Recognized from | `details` |
|---|---|---|
| `oom_kill` | kernel OOM killer (system-wide or cgroup limit), systemd-oomd | `process`, `pid`, `anon_rss_kb`, `killer`, `scope` or `cgroup` |
| `segfault` | kernel segfault report | `process`, `pid`, `address`, `ip`, `object` |
| `core_dump` | systemd-coredump (if installed) | `process`, `pid`, `uid` |
| `service_failed` | systemd "Failed with result" | `unit`, `result` (`exit-code`, `oom-kill`, `core-dump`, `signal`, ...) |
| `port_in_use` | "Address already in use" / `EADDRINUSE` | `unit`, `port` when the message names one |
| `disk_full` | "No space left on device" / `ENOSPC` | `unit` |

Kernel messages are stored with `source = 'kernel'`. To list recent failures:

```sql
SELECT datetime(time/1000000,'unixepoch','localtime') AS t, pattern, details, message
FROM logs WHERE pattern != '' ORDER BY time DESC LIMIT 20;
```

When the rules change, rows already stored are re-tagged once on the next
collector start.

### Incidents

The collector also groups the lines of each failure into one row of the
`incidents` table, a few seconds after they arrive:

| Column | Meaning |
|---|---|
| `kind` | `oom_kill`, `segfault`, `core_dump` or `service_failed` |
| `unit` | The service it happened to, even for kernel events (read from the kernel's cgroup path) |
| `summary` | One sentence, e.g. *myapp.service: python3 (pid 4242) was killed for running out of memory at its 512 MB memory limit, using 511 MB; result oom-kill.* |
| `details` | JSON: process, pid, memory limit and usage, exit status, cause (`port_in_use`, `disk_full`), `last_output` ... |
| `report` | Raw lines folded into the incident instead of kept as rows (the kernel's ~110-line OOM report, a segfault's code dump) |

When a service fails, its own last output (up to 20 lines since it last
started) is linked to the incident too, whatever the text says. That way an
error no pattern recognizes, such as a Python exception, still explains the
failure: the line that reads like an error is quoted as `last_output` in the
summary.

The lines that stay as log rows point to their incident through
`logs.incident_id`. One OOM kill goes from about 116 rows to 5 linked rows
plus the incident.

```sql
SELECT datetime(start_time/1000000,'unixepoch','localtime') AS t, kind, unit, summary
FROM incidents ORDER BY start_time DESC LIMIT 10;
```

# Tech Stack

- **Go 1.26:** the collector
- **SQLite** via [`modernc.org/sqlite`](https://pkg.go.dev/modernc.org/sqlite):
  pure Go, so no cgo is needed. Uses WAL mode and FTS5.
- **journalctl:** reads the systemd journal through `journalctl -o json --follow`
- **Python 3 + [`mcp`](https://pypi.org/project/mcp/) SDK:** the MCP server

# Installation Steps

### Prerequisites

- Linux with systemd (`journalctl` on `PATH`)
- Go 1.26+
- Python 3.10+

### 1. Clone the repo

```sh
git clone https://github.com/KeysToRealities/VanguardMCP.git
cd VanguardMCP
```

### 2. Build and run the collector

```sh
cd collector
go build -o collector ./cmd/collector
./collector -db sentinel.db -retention 168h -cleanup-interval 1h
```

| Flag | Default | Meaning |
|---|---|---|
| `-db` | `sentinel.db` | Path to the SQLite file |
| `-retention` | `168h` (7 days) | How long to keep log rows |
| `-cleanup-interval` | `1h` | How often to delete expired rows |

Without extra permissions, the collector only sees your own user's logs. To
read all system units, add your user to the `systemd-journal` group and log in
again:

```sh
sudo usermod -aG systemd-journal "$USER"
```

The collector stops cleanly on `Ctrl+C` / `SIGTERM`. After a restart it picks
up where it left off, without skipping or duplicating entries.

Running it this way ties it to your terminal: closing the terminal stops it.
For normal use, run it as a background service instead (next step).

### 3. Run as a background service

`collector/vanguard-collector.service` is a systemd **user** unit. It runs the
collector with no terminal attached, restarts it if it crashes, and starts it
automatically. It doesn't need root.

```sh
cd collector
go build -o ~/.local/bin/vanguard-collector ./cmd/collector
mkdir -p ~/.config/systemd/user
cp vanguard-collector.service ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now vanguard-collector
```

To keep it running when you're logged out, and start it at boot before anyone
logs in, turn on lingering for your user (once):

```sh
loginctl enable-linger "$USER"
```

The service stores its database at `~/.local/state/vanguard/sentinel.db`.

| Task | Command |
|---|---|
| Check it's running | `systemctl --user status vanguard-collector` |
| See its own log output | `journalctl --user -u vanguard-collector -f` |
| Stop / start / restart | `systemctl --user stop\|start\|restart vanguard-collector` |
| Disable autostart | `systemctl --user disable --now vanguard-collector` |
| Deploy a new build | rerun the `go build` line above, then `systemctl --user restart vanguard-collector` |

To change retention or other flags, edit `ExecStart=` in
`~/.config/systemd/user/vanguard-collector.service`, then run
`systemctl --user daemon-reload` and restart.

### 4. Set up the Python environment (for the MCP server)

```sh
python3 -m venv .venv
source .venv/bin/activate
pip install -r requirements.txt
```

# Demo

Shows the collector recognizing real failures, with no UI needed. Use two
terminals side by side:

```sh
python3 demo/watch.py          # terminal 1: live view, refreshes every second
demo/trigger.sh oom            # terminal 2: oom | segfault | fail | port | disk | exception | all
demo/resilience.sh restart     # kill -9 the service; it comes back, nothing duplicated
demo/resilience.sh cursor      # corrupted bookmark on a database copy; it recovers
demo/cleanup.sh                # afterwards: remove the demo entries
```

Every failure runs in a throwaway `vgdemo-*` user service, so nothing else on
the machine is affected.

# Running the tests

```sh
cd collector
go test ./...
```

The tests cover each acceptance criterion that doesn't need a live journal:
required fields (SCRUM-9), searches answered from indexes (SCRUM-10),
retention cleanup (SCRUM-12), reads during a large cleanup (SCRUM-13) and
journal field parsing (SCRUM-15) from Sprint 1; kernel message tagging,
failure pattern recognition and re-tagging, and corrupted-cursor detection
from Sprint 2; plus the schema migrations, batch/cursor saving and flag
validation. Streaming from a live journal and running as a service
(SCRUM-16) are checked by hand.
