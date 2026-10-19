# VanGuardMCP

# Project Description

VanGuardMCP gives an AI agent access to a Linux machine's system logs through
the Model Context Protocol (MCP). It has two parts:

1. **Collector (Go):** runs in the background whether or not an agent is
   connected. It streams the systemd journal into a local SQLite database and
   deletes entries older than the retention window.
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
| kmsg (kernel ring buffer) collection | Planned |
| systemd unit for the collector | Done |
| Python MCP server | Planned |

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

# Running the tests

```sh
cd collector
go test ./...
```

The tests cover each Sprint 1 acceptance criterion that doesn't need a live
journal: required fields (SCRUM-9), searches answered from indexes (SCRUM-10),
retention cleanup (SCRUM-12), reads during a large cleanup (SCRUM-13) and
journal field parsing (SCRUM-15), plus the schema migration, batch/cursor
saving and flag validation. Streaming from a live journal and running as a
service (SCRUM-16) are checked by hand.
