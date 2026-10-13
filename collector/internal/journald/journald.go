// Package journald streams the systemd journal in real time by shelling out
// to journalctl rather than binding libsystemd directly. That keeps the
// collector a single cgo-free static binary, consistent with the pure-Go
// SQLite driver used in internal/store.
package journald

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"time"
)

// Entry is one parsed journal record, already normalized to feed store.LogEntry.
type Entry struct {
	Time     time.Time
	Severity int
	Source   string
	Unit     string // systemd unit, empty for entries without one (e.g. kernel)
	Message  string
	Cursor   string // opaque resume position; persist and pass back into Stream after a restart
}

// rawEntry mirrors journalctl -o json field names. Every journald field is a
// byte array that may not be valid text, so json emits it as a string when it
// decodes as UTF-8 and as a byte array otherwise — hence MESSAGE being `any`.
type rawEntry struct {
	Cursor            string `json:"__CURSOR"`
	RealtimeTimestamp string `json:"__REALTIME_TIMESTAMP"`
	Priority          string `json:"PRIORITY"`
	Message           any    `json:"MESSAGE"`
	SyslogIdentifier  string `json:"SYSLOG_IDENTIFIER"`
	Unit              string `json:"_SYSTEMD_UNIT"`
}

// Stream follows the journal from afterCursor (empty = start at the current
// tail) and calls fn for each entry, in order, until ctx is cancelled or
// journalctl exits on its own. It returns when the stream ends; callers that
// want "runs continuously" should reconnect in a loop (see cmd/collector).
func Stream(ctx context.Context, afterCursor string, fn func(Entry) error) error {
	args := []string{"-o", "json", "--follow", "-n", "0"}
	if afterCursor != "" {
		args = append(args, "--after-cursor", afterCursor)
	}
	cmd := exec.CommandContext(ctx, "journalctl", args...)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("journalctl stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start journalctl: %w", err)
	}

	scanner := bufio.NewScanner(stdout)
	// Default 64KB scanner buffer is too small for entries with embedded
	// stack traces; allow up to 1MB per line.
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)

	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var raw rawEntry
		if err := json.Unmarshal(line, &raw); err != nil {
			continue // one malformed line shouldn't kill the stream
		}
		entry, ok := normalize(raw)
		if !ok {
			continue
		}
		if err := fn(entry); err != nil {
			_ = cmd.Process.Kill()
			return err
		}
	}
	scanErr := scanner.Err()
	waitErr := cmd.Wait()

	if scanErr != nil {
		return fmt.Errorf("read journalctl output: %w", scanErr)
	}
	if waitErr != nil && ctx.Err() == nil {
		return fmt.Errorf("journalctl exited: %w", waitErr)
	}
	return nil
}

func normalize(raw rawEntry) (Entry, bool) {
	micros, err := strconv.ParseInt(raw.RealtimeTimestamp, 10, 64)
	if err != nil {
		return Entry{}, false
	}
	priority, err := strconv.Atoi(raw.Priority)
	if err != nil {
		priority = 6 // journald omits PRIORITY occasionally; default to "info"
	}
	msg, ok := raw.Message.(string)
	if !ok {
		return Entry{}, false // skip non-UTF8 binary payloads
	}
	// The unit gets its own column so queries can filter on it; the syslog
	// identifier (the program name) stays in the text as readable context.
	if raw.SyslogIdentifier != "" {
		msg = raw.SyslogIdentifier + ": " + msg
	}
	return Entry{
		Time:     time.UnixMicro(micros),
		Severity: priority,
		Source:   "journald",
		Unit:     raw.Unit,
		Message:  msg,
		Cursor:   raw.Cursor,
	}, true
}
