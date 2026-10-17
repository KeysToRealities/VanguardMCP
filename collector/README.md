# SentinelMCP Collector

Stage 1 of SentinelMCP: runs continuously in the background, independent of
whether an agent is connected, and writes normalized log events into a
SQLite database that Stage 3 (the Python MCP server) reads.

## What's implemented

- **SQLite storage** (`internal/store`) — every row has `time`, `severity`,
  `source`, `unit` (the systemd unit, empty if none), `message`. WAL mode is
  on, so the MCP server can query while this process keeps writing, without
  either side blocking. Indexes on `time`, `(severity, time)` and
  `(unit, time)` keep the common searches (by time range, by minimum
  severity, by service) fast. Databases created before `unit` existed are
  migrated automatically on startup. An FTS5 index over `message` is wired up via
  triggers for the `search_logs` MCP tool coming in Sprint 2.
- **Retention cleanup** (`internal/cleanup`) — sweeps on a timer and deletes
  rows older than `-retention`, in small batches, so it never holds the
  write lock long enough to stall an insert or a reader.
- **journald streaming** (`internal/journald`) — shells out to
  `journalctl -o json --follow` (no cgo/libsystemd binding needed), parses
  timestamp/priority/unit/message (user services are recorded under their own
  unit name, and invalid UTF-8 is kept with `�` in place of the bad bytes
  rather than dropped), and persists a resume cursor in SQLite so a
  restart neither replays nor drops entries. Entries are written in batches
  (every 256 entries or 1s, whichever comes first), each committed in one
  transaction together with its cursor.

## Running

```sh
go run ./cmd/collector -db sentinel.db -retention 168h -cleanup-interval 1h
```

Flags:
- `-db` — path to the SQLite file (default `sentinel.db`)
- `-retention` — how long to keep rows before cleanup deletes them (default `168h` / 7 days)
- `-cleanup-interval` — how often to sweep for expired rows (default `1h`)

Requires read access to the journal (works unprivileged for the invoking
user's own logs; add the user to the `systemd-journal` group, or run as
root, to see all units).

Stops cleanly on `SIGINT`/`SIGTERM`.

## Not yet built

- kmsg (kernel ring buffer) collection — tagged `source = "kmsg"` in the
  same table, no schema change needed.
- Systemd unit/service-status polling for `get_service_status`.
- Dedup/fingerprinting of repeated events.
- The MCP server itself (Python), which reads this database read-only.
