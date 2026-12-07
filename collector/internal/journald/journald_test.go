package journald

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// parse runs one journalctl -o json line through the same steps as Stream.
func parse(t *testing.T, line string) (Entry, bool) {
	t.Helper()
	var raw rawEntry
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		t.Fatalf("unmarshal %s: %v", line, err)
	}
	return normalize(raw)
}

func TestNormalize(t *testing.T) {
	const base = `"__CURSOR":"c1","__REALTIME_TIMESTAMP":"1760000000123456"`
	tests := []struct {
		name     string
		line     string
		severity int
		unit     string
		message  string
		source   string // "" means "journald"
	}{
		{
			name:     "plain text",
			line:     `{` + base + `,"PRIORITY":"3","SYSLOG_IDENTIFIER":"nginx","_SYSTEMD_UNIT":"nginx.service","MESSAGE":"bind failed"}`,
			severity: 3, unit: "nginx.service", message: "nginx: bind failed",
		},
		{
			name:     "user service uses _SYSTEMD_USER_UNIT",
			line:     `{` + base + `,"PRIORITY":"6","_SYSTEMD_UNIT":"user@1000.service","_SYSTEMD_USER_UNIT":"app.service","MESSAGE":"hi"}`,
			severity: 6, unit: "app.service", message: "hi",
		},
		{
			name:     "invalid UTF-8 arrives as byte array",
			line:     `{` + base + `,"PRIORITY":"4","MESSAGE":[98,97,100,32,255,254,32,111,107]}`,
			severity: 4, message: "bad � ok",
		},
		{
			name:     "NUL byte replaced",
			line:     `{` + base + `,"PRIORITY":"6","MESSAGE":[97,0,98]}`,
			severity: 6, message: "a�b",
		},
		{
			name:     "repeated field keeps first value",
			line:     `{` + base + `,"PRIORITY":"6","MESSAGE":["first","second"]}`,
			severity: 6, message: "first",
		},
		{
			name:     "repeated field of byte arrays",
			line:     `{` + base + `,"PRIORITY":"6","MESSAGE":[[120,255],[121]]}`,
			severity: 6, message: "x�",
		},
		{
			name:     "non-UTF-8 identifier no longer drops the entry",
			line:     `{` + base + `,"PRIORITY":"6","SYSLOG_IDENTIFIER":[112,255],"MESSAGE":"m"}`,
			severity: 6, message: "p�: m",
		},
		{
			name:     "null message (too large for journalctl to output)",
			line:     `{` + base + `,"PRIORITY":"6","MESSAGE":null}`,
			severity: 6, message: "",
		},
		{
			name:     "kernel transport",
			line:     `{` + base + `,"PRIORITY":"3","_TRANSPORT":"kernel","SYSLOG_IDENTIFIER":"kernel","MESSAGE":"Out of memory: Killed process 7 (x)"}`,
			severity: 3, message: "kernel: Out of memory: Killed process 7 (x)", source: "kernel",
		},
		{
			name:     "missing priority defaults to info",
			line:     `{` + base + `,"MESSAGE":"m"}`,
			severity: 6, message: "m",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, ok := parse(t, tt.line)
			if !ok {
				t.Fatal("entry was dropped")
			}
			if e.Severity != tt.severity || e.Unit != tt.unit || e.Message != tt.message {
				t.Errorf("got severity=%d unit=%q message=%q, want %d %q %q",
					e.Severity, e.Unit, e.Message, tt.severity, tt.unit, tt.message)
			}
			wantSource := tt.source
			if wantSource == "" {
				wantSource = "journald"
			}
			if e.Time.UnixMicro() != 1760000000123456 || e.Cursor != "c1" || e.Source != wantSource {
				t.Errorf("got time=%d cursor=%q source=%q", e.Time.UnixMicro(), e.Cursor, e.Source)
			}
		})
	}
}

func TestNormalizeDropsEntryWithoutTimestamp(t *testing.T) {
	if _, ok := parse(t, `{"__CURSOR":"c1","MESSAGE":"m"}`); ok {
		t.Error("entry without __REALTIME_TIMESTAMP should be dropped")
	}
}

// A corrupted cursor makes journalctl fail every time; Stream must report it
// as ErrInvalidCursor so the collector can fall back instead of retrying it
// forever. Runs against the real journalctl, so it's skipped without one.
func TestStreamReportsInvalidCursor(t *testing.T) {
	if _, err := exec.LookPath("journalctl"); err != nil {
		t.Skip("journalctl not available")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := Stream(ctx, Position{Cursor: "not-a-cursor"}, func(Entry) error { return nil })
	if !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("got %v, want ErrInvalidCursor", err)
	}
}

// fakeJournalctl points Stream at a script that records the arguments it was
// given and prints testdata/journalctl.jsonl: real lines captured from
// journalctl -o json, including a kernel segfault. Hermetic: it never reads
// the machine's journal and leaves nothing behind.
func fakeJournalctl(t *testing.T) (argsFile string) {
	t.Helper()
	fixture, err := filepath.Abs("testdata/journalctl.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	argsFile = filepath.Join(dir, "args")
	script := filepath.Join(dir, "journalctl")
	body := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" > %q\ncat %q\n", argsFile, fixture)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	old := journalctlPath
	journalctlPath = script
	t.Cleanup(func() { journalctlPath = old })
	return argsFile
}

// Real journalctl output, kernel line included, goes through Stream the way
// the collector reads it. Replaces a live check in CI: the live version
// (journald_integration_test.go) depends on the machine and writes to its
// journal, so it only runs with -tags integration.
func TestStreamDeliversJournalctlOutput(t *testing.T) {
	argsFile := fakeJournalctl(t)
	var got []Entry
	err := Stream(context.Background(), Position{Cursor: "c1"}, func(e Entry) error {
		got = append(got, e)
		return nil
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}

	// The malformed middle line is skipped; both real entries arrive, in order.
	if len(got) != 2 {
		t.Fatalf("got %d entries, want 2: %+v", len(got), got)
	}
	kernel, service := got[0], got[1]
	if kernel.Source != "kernel" || kernel.Unit != "" ||
		!strings.HasPrefix(kernel.Message, "kernel: python3[857076]: segfault at 0") {
		t.Errorf("kernel entry = %+v, want source kernel, no unit, message \"kernel: python3[857076]: segfault at 0 ...\"", kernel)
	}
	if !kernel.Time.Equal(time.UnixMicro(1793917240943752)) || kernel.Severity != 6 || !strings.Contains(kernel.Cursor, "i=18768e") {
		t.Errorf("kernel entry time/severity/cursor = %v/%d/%q", kernel.Time, kernel.Severity, kernel.Cursor)
	}
	if service.Source != "journald" || service.Unit != "NetworkManager.service" ||
		!strings.HasPrefix(service.Message, "NetworkManager: <info>") {
		t.Errorf("service entry = %+v, want source journald, unit NetworkManager.service", service)
	}

	b, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	if args := strings.Fields(string(b)); !reflect.DeepEqual(args, []string{"-o", "json", "--follow", "-n", "0", "--after-cursor", "c1"}) {
		t.Errorf("journalctl args = %q", args)
	}
}

// Each kind of start position becomes the journalctl arguments that resume
// in the right place, so a restart neither skips nor repeats entries.
func TestStreamJournalctlArgs(t *testing.T) {
	tests := []struct {
		name string
		pos  Position
		want []string
	}{
		{"cursor", Position{Cursor: "c1"}, []string{"-o", "json", "--follow", "-n", "0", "--after-cursor", "c1"}},
		{"since", Position{Since: time.Unix(1700000000, 500)}, []string{"-o", "json", "--follow", "--since", "@1700000000"}},
		{"tail", Position{}, []string{"-o", "json", "--follow", "-n", "0"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			argsFile := fakeJournalctl(t)
			if err := Stream(context.Background(), tt.pos, func(Entry) error { return nil }); err != nil {
				t.Fatalf("Stream: %v", err)
			}
			b, err := os.ReadFile(argsFile)
			if err != nil {
				t.Fatal(err)
			}
			if args := strings.Fields(string(b)); !reflect.DeepEqual(args, tt.want) {
				t.Errorf("args = %q, want %q", args, tt.want)
			}
		})
	}
}

func TestParseBoots(t *testing.T) {
	// Captured from journalctl --list-boots -o json on the dev laptop (shortened).
	out := []byte(`[{"index":0,"boot_id":"c3","first_entry":1796600000000000,"last_entry":1796656000000000},` +
		`{"index":-1,"boot_id":"b2","first_entry":1796520000000000,"last_entry":1796594305000000}]`)
	boots, err := parseBoots(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(boots) != 2 || boots[0].ID != "b2" || boots[1].ID != "c3" {
		t.Fatalf("boots = %+v, want b2 then c3 (oldest first, running last)", boots)
	}
	if !boots[0].Last.Equal(time.UnixMicro(1796594305000000)) {
		t.Errorf("b2 last = %v", boots[0].Last)
	}
}

func TestNormalizeKeepsBootID(t *testing.T) {
	var raw rawEntry
	line := `{"__CURSOR":"c1","__REALTIME_TIMESTAMP":"1760000000123456","MESSAGE":"hi",` +
		`"_BOOT_ID":"a30f4d82cc724415b82e9b6eabfe8dc3"}`
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		t.Fatal(err)
	}
	e, ok := normalize(raw)
	if !ok || e.BootID != "a30f4d82cc724415b82e9b6eabfe8dc3" {
		t.Errorf("BootID = %q (ok %v)", e.BootID, ok)
	}
}

// scriptJournalctl points journalctlPath at a shell script body for one test.
func scriptJournalctl(t *testing.T, body string) {
	t.Helper()
	script := filepath.Join(t.TempDir(), "journalctl")
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := journalctlPath
	journalctlPath = script
	t.Cleanup(func() { journalctlPath = old })
}

func TestBootEndingReadsTheBootsLastLines(t *testing.T) {
	// The end of boot -1 on the dev laptop, as journalctl -b ID -n N -o json gives it.
	scriptJournalctl(t, `[ "$1 $2 $3 $4" = "-b b1 -n 20" ] || { echo "bad args: $*" >&2; exit 2; }
cat <<'JSON'
{"__REALTIME_TIMESTAMP":"1796520095476000","PRIORITY":"6","SYSLOG_IDENTIFIER":"systemd","_SYSTEMD_UNIT":"init.scope","MESSAGE":"Reached target reboot.target - System Reboot.","_BOOT_ID":"b1"}
not json
{"__REALTIME_TIMESTAMP":"1796520095479208","PRIORITY":"6","SYSLOG_IDENTIFIER":"systemd-journald","_SYSTEMD_UNIT":"systemd-journald.service","MESSAGE":"Journal stopped","_BOOT_ID":"b1"}
JSON`)
	got, err := BootEnding(context.Background(), "b1", 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[1].Message != "systemd-journald: Journal stopped" || got[0].Unit != "init.scope" {
		t.Fatalf("BootEnding = %+v", got)
	}
}

func TestBootEndingOfAVacuumedBoot(t *testing.T) {
	// journalctl's real message for a boot it no longer has.
	scriptJournalctl(t, `echo "No journal boot entry found for the specified boot ($2+0)." >&2; exit 1`)
	if _, err := BootEnding(context.Background(), "gone", 20); !errors.Is(err, ErrBootGone) {
		t.Fatalf("err = %v, want ErrBootGone", err)
	}
}

func TestBootEndingOtherFailureIsAnError(t *testing.T) {
	scriptJournalctl(t, `echo "Failed to open journal: Permission denied" >&2; exit 1`)
	_, err := BootEnding(context.Background(), "b1", 20)
	if err == nil || errors.Is(err, ErrBootGone) || !strings.Contains(err.Error(), "Permission denied") {
		t.Fatalf("err = %v, want a retryable error naming the cause", err)
	}
}
