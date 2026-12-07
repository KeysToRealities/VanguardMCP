// Package journald streams the systemd journal in real time by shelling out
// to journalctl rather than binding libsystemd directly. That keeps the
// collector a single cgo-free static binary, consistent with the pure-Go
// SQLite driver used in internal/store.
package journald

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"sort"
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
	BootID   string // journald's _BOOT_ID: which boot of the machine logged it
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
	Transport         field `json:"_TRANSPORT"`
	BootID            field `json:"_BOOT_ID"`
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

// Position says where Stream starts reading. Cursor resumes right after
// that entry; otherwise Since starts at that time; with neither, it starts
// at the current tail.
type Position struct {
	Cursor string
	Since  time.Time
}

// ErrInvalidCursor means journalctl couldn't use the saved cursor at all
// (it's corrupted, not merely old: an old cursor resumes from the nearest
// entry still on disk). Resuming from the same cursor will never succeed.
var ErrInvalidCursor = errors.New("journalctl rejected the saved cursor")

// journalctlPath is the command Stream runs. Tests point it at a fake that
// replays captured output, so they don't depend on the machine's journal.
var journalctlPath = "journalctl"

// Stream follows the journal from pos and calls fn for each entry, in order,
// until ctx is cancelled or journalctl exits on its own. It returns when the
// stream ends; callers that want "runs continuously" should reconnect in a
// loop (see cmd/collector).
func Stream(ctx context.Context, pos Position, fn func(Entry) error) error {
	args := []string{"-o", "json", "--follow"}
	switch {
	case pos.Cursor != "":
		args = append(args, "-n", "0", "--after-cursor", pos.Cursor)
	case !pos.Since.IsZero():
		// --since takes whole seconds; the caller drops anything it already has.
		args = append(args, "--since", "@"+strconv.FormatInt(pos.Since.Unix(), 10))
	default:
		args = append(args, "-n", "0")
	}
	cmd := exec.CommandContext(ctx, journalctlPath, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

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
		msg := strings.TrimSpace(stderr.String())
		if strings.Contains(msg, "Failed to seek to cursor") {
			return fmt.Errorf("%w: %s", ErrInvalidCursor, msg)
		}
		return fmt.Errorf("journalctl exited: %w: %s", waitErr, msg)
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
	// journald reads the kernel's ring buffer itself and marks those entries
	// with _TRANSPORT=kernel; keep them apart so kernel failures (OOM kills,
	// segfaults) can be told from programs that merely print similar text.
	source := "journald"
	if raw.Transport == "kernel" {
		source = "kernel"
	}
	return Entry{
		Time:     time.UnixMicro(micros),
		Severity: priority,
		Source:   source,
		Unit:     unit,
		Message:  msg,
		BootID:   string(raw.BootID),
		Cursor:   string(raw.Cursor),
	}, true
}

// Boot is one boot of the machine as journald records it: its ID and the
// times of its first and last journal entries.
type Boot struct {
	ID    string
	First time.Time
	Last  time.Time
}

// ListBoots returns the boots journald still has entries for, oldest first.
// The last one is the boot the machine is running now.
func ListBoots(ctx context.Context) ([]Boot, error) {
	out, err := exec.CommandContext(ctx, journalctlPath, "--list-boots", "-o", "json").Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return nil, fmt.Errorf("journalctl --list-boots: %w: %s", err, bytes.TrimSpace(exit.Stderr))
		}
		return nil, fmt.Errorf("journalctl --list-boots: %w", err)
	}
	return parseBoots(out)
}

// ErrBootGone means journald no longer has entries for a boot (it was
// vacuumed), so how that boot ended can't be known.
var ErrBootGone = errors.New("journald has no entries for that boot")

// BootEnding returns a boot's last n journal entries, oldest first, as
// journald has them. Reading them from journald rather than from what was
// stored matters: resuming from a cursor near the end of a boot, journalctl
// jumps to the next boot and skips the old one's last lines, which are the
// shutdown lines that tell a clean shutdown from a crash.
func BootEnding(ctx context.Context, bootID string, n int) ([]Entry, error) {
	cmd := exec.CommandContext(ctx, journalctlPath, "-b", bootID, "-n", strconv.Itoa(n), "-o", "json", "--no-pager")
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			if bytes.Contains(exit.Stderr, []byte("No journal boot entry found")) {
				return nil, ErrBootGone
			}
			return nil, fmt.Errorf("journalctl -b %s: %w: %s", bootID, err, bytes.TrimSpace(exit.Stderr))
		}
		return nil, fmt.Errorf("journalctl -b %s: %w", bootID, err)
	}
	var entries []Entry
	for _, line := range bytes.Split(out, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var raw rawEntry
		if err := json.Unmarshal(line, &raw); err != nil {
			continue // same as Stream: one unreadable line doesn't lose the rest
		}
		if e, ok := normalize(raw); ok {
			entries = append(entries, e)
		}
	}
	return entries, nil
}

func parseBoots(out []byte) ([]Boot, error) {
	var raw []struct {
		Index int    `json:"index"`
		ID    string `json:"boot_id"`
		First int64  `json:"first_entry"`
		Last  int64  `json:"last_entry"`
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, fmt.Errorf("parse journalctl --list-boots: %w", err)
	}
	sort.Slice(raw, func(i, j int) bool { return raw[i].Index < raw[j].Index })
	boots := make([]Boot, 0, len(raw))
	for _, b := range raw {
		boots = append(boots, Boot{ID: b.ID, First: time.UnixMicro(b.First), Last: time.UnixMicro(b.Last)})
	}
	return boots, nil
}
