//go:build integration

// Live tests: they need a real journal and leave real entries in it, so a
// plain `go test` and CI skip them. Run on purpose with
//
//	go test -tags integration ./internal/journald
//
// on your machine after changing this package, and on the server (Phase 5),
// where the service user's journal access is what's being checked.

package journald

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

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
