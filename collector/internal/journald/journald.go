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
	"strings"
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

// rawEntry mirrors journalctl -o json field names.
type rawEntry struct {
	Cursor            field `json:"__CURSOR"`
	RealtimeTimestamp field `json:"__REALTIME_TIMESTAMP"`
	Priority          field `json:"PRIORITY"`
	Message           field `json:"MESSAGE"`
	SyslogIdentifier  field `json:"SYSLOG_IDENTIFIER"`
	Unit              field `json:"_SYSTEMD_UNIT"`
	UserUnit          field `json:"_SYSTEMD_USER_UNIT"`
}

// field decodes one journald field. Journald fields are byte strings, and
// journalctl -o json writes each one in whichever form fits: a JSON string
// when it is valid UTF-8, an array of byte values when it isn't, an array of
// either when the field occurs more than once in the entry, or null when it's
// too large to output. Decoding every field through this type means an odd
// form never fails the whole entry; the text is kept, with invalid bytes
// replaced by U+FFFD so a program's garbled output is still recorded.
type field string

func (f *field) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		*f = field(s)
		return nil
	}
	// Strings were handled above, so this only matches the byte-array form
	// (a JSON string here would otherwise be read as base64).
	var raw []byte
	if err := json.Unmarshal(data, &raw); err != nil {
		// Repeated field: keep the first value, in whichever form it came.
		var multi []json.RawMessage
		if err := json.Unmarshal(data, &multi); err != nil || len(multi) == 0 {
			*f = "" // null, or a shape journalctl doesn't produce
			return nil
		}
		return f.UnmarshalJSON(multi[0])
	}
	text := strings.ToValidUTF8(string(raw), "\uFFFD")
	// NUL is valid UTF-8 but truncates text in many SQLite clients.
	*f = field(strings.ReplaceAll(text, "\x00", "\uFFFD"))
	return nil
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
	micros, err := strconv.ParseInt(string(raw.RealtimeTimestamp), 10, 64)
	if err != nil {
		return Entry{}, false
	}
	priority, err := strconv.Atoi(string(raw.Priority))
	if err != nil {
		priority = 6 // journald omits PRIORITY occasionally; default to "info"
	}
	msg := string(raw.Message)
	// The unit gets its own column so queries can filter on it; the syslog
	// identifier (the program name) stays in the text as readable context.
	if raw.SyslogIdentifier != "" {
		msg = string(raw.SyslogIdentifier) + ": " + msg
	}
	// A user service's _SYSTEMD_UNIT is its user manager (user@1000.service);
	// the service itself is named in _SYSTEMD_USER_UNIT.
	unit := string(raw.UserUnit)
	if unit == "" {
		unit = string(raw.Unit)
	}
	return Entry{
		Time:     time.UnixMicro(micros),
		Severity: priority,
		Source:   "journald",
		Unit:     unit,
		Message:  msg,
		Cursor:   string(raw.Cursor),
	}, true
}
