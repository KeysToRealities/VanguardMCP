# VanguardMCP

# Project Description

VanguardMCP gives an AI agent access to a Linux machine's system logs through
the Model Context Protocol (MCP). It has two parts:

1. **Collector (Go):** runs in the background whether or not an agent is
   connected. It streams the systemd journal into a local SQLite database and
   deletes entries older than the retention window.
2. **MCP server (Python):** reads that database and exposes it to agents
   through tools like `search_logs` and `get_service_status`. *Not built yet.*

The two parts only share the SQLite file. It runs in WAL mode, so the server
can read while the collector keeps writing.

### Status

| Component | State |
|---|---|
| SQLite storage (indexes, full-text search) | Done |
| journald streaming with resume cursor | Done |
| Retention cleanup | Done |
| kmsg (kernel ring buffer) collection | Planned |
| Service-status polling | Planned |
| systemd unit for the collector | Planned |
| Python MCP server | Planned |

See [`collector/README.md`](collector/README.md) for collector internals.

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
git clone <repo-url> VanguardMCP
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

### 3. Set up the Python environment (for the MCP server)

```sh
python3 -m venv .venv
source .venv/bin/activate
pip install -r requirements.txt
```
