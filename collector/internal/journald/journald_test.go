package journald

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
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

// Kernel messages (OOM kills, segfaults) are what the collector is for, and
// losing them is silent: a user who can't read the system journal still gets
// output from journalctl, just none of the kernel's. So make the kernel log a
// line we can recognise, a segfault with a known PID, and check that Stream
// delivers it as a kernel entry. Needs journalctl and python3.
func TestStreamSeesKernelMessages(t *testing.T) {
	for _, bin := range []string{"journalctl", "python3"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not available", bin)
		}
	}
	// With exception-trace off, the kernel doesn't log segfaults at all.
	if b, err := os.ReadFile("/proc/sys/debug/exception-trace"); err == nil && strings.TrimSpace(string(b)) == "0" {
		t.Skip("debug.exception-trace is 0: the kernel won't log the segfault")
	}

	// --since has one-second resolution; start a little early.
	since := time.Now().Add(-2 * time.Second)

	// Reading address 0 makes the kernel log "python3[PID]: segfault at 0 ...".
	// PR_SET_DUMPABLE (4) = 0 first, so no core dump is written or handed to a
	// crash reporter such as apport or systemd-coredump on every run.
	crash := exec.Command("python3", "-c",
		"import ctypes; ctypes.CDLL(None).prctl(4, 0, 0, 0, 0); ctypes.string_at(0)")
	_ = crash.Run() // exits with SIGSEGV by design; checked below
	if crash.ProcessState == nil {
		t.Fatal("python3 did not start")
	}
	if ws, ok := crash.ProcessState.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGSEGV {
		t.Skipf("python3 did not segfault (%v), so there is no kernel line to look for", crash.ProcessState)
	}
	want := fmt.Sprintf("[%d]: segfault at", crash.Process.Pid)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	errFound := errors.New("found")
	kernelEntries := 0
	err := Stream(ctx, Position{Since: since}, func(e Entry) error {
		if e.Source != "kernel" {
			return nil
		}
		kernelEntries++
		if strings.Contains(e.Message, want) {
			return errFound
		}
		return nil
	})
	switch {
	case errors.Is(err, errFound):
		return
	case kernelEntries == 0:
		t.Fatalf("no kernel entries reached Stream in 10s (err: %v). Either this user can't "+
			"read the system journal (it needs the systemd-journal or adm group), or "+
			"normalize no longer marks _TRANSPORT=kernel entries as source \"kernel\".", err)
	default:
		t.Fatalf("saw %d kernel entries but not %q in 10s (err: %v)", kernelEntries, want, err)
	}
}
