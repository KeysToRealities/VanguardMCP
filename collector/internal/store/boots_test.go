package store

import (
	"strings"
	"testing"
	"time"
)

var bootBase = time.UnixMicro(1_765_000_000_000_000)

func bootAt(min float64) time.Time { return bootBase.Add(time.Duration(min * float64(time.Minute))) }

func bootLine(boot string, t time.Time, msg string) LogEntry {
	return LogEntry{Time: t, Severity: 6, Source: "journald", Unit: "init.scope", Message: msg, BootID: boot}
}

func ending(lines ...EndingLine) []EndingLine { return lines }

func end(min float64, msg string) EndingLine {
	return EndingLine{Time: bootAt(min), Unit: "init.scope", Message: msg}
}

func insert(t *testing.T, s *Store, entries ...LogEntry) {
	t.Helper()
	if err := s.InsertBatch(entries, "journald_cursor", "c"); err != nil {
		t.Fatalf("InsertBatch: %v", err)
	}
}

func bootState(t *testing.T, s *Store, id string) (state string, incident int64) {
	t.Helper()
	if err := s.db.QueryRow(`SELECT state, incident_id FROM boots WHERE boot_id = ?`, id).Scan(&state, &incident); err != nil {
		t.Fatalf("boot %s: %v", id, err)
	}
	return state, incident
}

func ended(t *testing.T, s *Store) []string {
	t.Helper()
	ids, err := s.EndedBoots()
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

// Lines captured from this laptop's journal: the system's shutdown, and the
// user session's look-alikes it writes at every logout (stored under the
// same unit, init.scope).
func TestShutdownMarkers(t *testing.T) {
	for msg, want := range map[string]bool{
		"systemd-journald: Journal stopped":                                 true,
		"systemd: Reached target reboot.target - System Reboot.":            true,
		"systemd: Reached target poweroff.target - System Power Off.":       true,
		"systemd-shutdown: Syncing filesystems and block devices.":          true,
		"systemd: Shutting down.":                                           false,
		"systemd: Reached target shutdown.target - Shutdown.":               false,
		"systemd: Reached target gnome-session-shutdown.target - Shutdown.": false,
		"systemd-logind: Performing sleep operation 'suspend'...":           false,
	} {
		if got := isShutdownMarker(msg); got != want {
			t.Errorf("isShutdownMarker(%q) = %v, want %v", msg, got, want)
		}
	}
}

func TestABootEndsWhenTheNextStarts(t *testing.T) {
	s, _ := openTemp(t)
	insert(t, s, bootLine("a", bootAt(0), "systemd: Started session."))
	if got := ended(t, s); len(got) != 0 {
		t.Fatalf("EndedBoots = %v with one boot running, want none", got)
	}
	// The end of a and the start of b can arrive in one batch after a reboot.
	insert(t, s,
		bootLine("a", bootAt(5), "app: still here"),
		bootLine("b", bootAt(6), "kernel: Linux version 7.3"),
	)
	if got := ended(t, s); len(got) != 1 || got[0] != "a" {
		t.Fatalf("EndedBoots = %v, want [a]", got)
	}
	if id, first, ok, err := s.CurrentBoot(); err != nil || !ok || id != "b" || !first.Equal(bootAt(6)) {
		t.Errorf("CurrentBoot = %q %v %v %v, want b at %v", id, first, ok, err, bootAt(6))
	}
}

// The last lines of boot -1 on this laptop, as journald has them.
func TestCleanShutdown(t *testing.T) {
	s, _ := openTemp(t)
	insert(t, s, bootLine("a", bootAt(0), "x"))
	insert(t, s, bootLine("b", bootAt(70), "kernel: Linux version 7.3"))
	err := s.JudgeBoot("a", ending(
		end(59.9, "systemd: Reached target reboot.target - System Reboot."),
		end(59.95, "systemd-shutdown: Syncing filesystems and block devices."),
		end(60, "systemd-journald: Journal stopped"),
	))
	if err != nil {
		t.Fatal(err)
	}
	if state, inc := bootState(t, s, "a"); state != "clean" || inc != 0 {
		t.Errorf("boot a = %q, incident %d; want clean, none", state, inc)
	}
	if got := ended(t, s); len(got) != 0 {
		t.Errorf("EndedBoots after judging = %v, want none", got)
	}
}

// Boot -13 on this laptop: suspended, never woke up.
func TestUncleanShutdownBecomesAnIncident(t *testing.T) {
	s, _ := openTemp(t)
	insert(t, s, bootLine("a", bootAt(0), "systemd: Started session."))
	insert(t, s, bootLine("b", bootAt(30+4*60), "kernel: Linux version 7.3"))
	err := s.JudgeBoot("a", ending(
		end(29, "gnome-shell: screen locked"),
		end(30, "systemd-logind: Performing sleep operation 'suspend'..."),
	))
	if err != nil {
		t.Fatal(err)
	}
	state, inc := bootState(t, s, "a")
	if state != "unclean" || inc == 0 {
		t.Fatalf("boot a = %q, incident %d; want unclean with an incident", state, inc)
	}
	var kind, summary, details, report string
	var start int64
	if err := s.db.QueryRow(`SELECT kind, start_time, summary, details, report FROM incidents WHERE id = ?`, inc).
		Scan(&kind, &start, &summary, &details, &report); err != nil {
		t.Fatal(err)
	}
	if kind != "unclean_shutdown" || start != bootAt(30).UnixMicro() {
		t.Errorf("incident kind %q at %d, want unclean_shutdown at the boot's last line", kind, start)
	}
	for _, want := range []string{"next boot started 4.0 h later", "dead battery", "Performing sleep operation 'suspend'"} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary %q lacks %q", summary, want)
		}
	}
	if !strings.Contains(details, `"down_for":"4.0 h"`) {
		t.Errorf("details %s lack down_for", details)
	}
	if lines := strings.Split(report, "\n"); len(lines) != 2 || !strings.Contains(lines[1], "init.scope: systemd-logind: Performing") {
		t.Errorf("report = %q, want both lines, oldest first, with units", report)
	}
}

// journald logs "Journal stopped" when it merely restarts; that doesn't make
// a boot that crashes later clean.
func TestEarlyMarkerDoesNotCount(t *testing.T) {
	s, _ := openTemp(t)
	insert(t, s, bootLine("a", bootAt(0), "x"))
	insert(t, s, bootLine("b", bootAt(20), "y"))
	if err := s.JudgeBoot("a", ending(
		end(0, "systemd-journald: Journal stopped"),
		end(10, "app: still running"),
	)); err != nil {
		t.Fatal(err)
	}
	if state, _ := bootState(t, s, "a"); state != "unclean" {
		t.Errorf("boot a = %q, want unclean", state)
	}
}

// A boot journald has vacuumed can't be judged: unknown, never unclean.
func TestBootJournaldNoLongerHas(t *testing.T) {
	s, _ := openTemp(t)
	insert(t, s, bootLine("a", bootAt(0), "x"))
	insert(t, s, bootLine("b", bootAt(20), "y"))
	if err := s.JudgeBoot("a", nil); err != nil {
		t.Fatal(err)
	}
	if state, inc := bootState(t, s, "a"); state != "unknown" || inc != 0 {
		t.Errorf("boot a = %q, incident %d; want unknown, none", state, inc)
	}
}

func TestBackfillBoots(t *testing.T) {
	s, _ := openTemp(t)
	// Rows from before boot tracking: no boot ID.
	insert(t, s,
		bootLine("", bootAt(-5), "orphan: older than any listed boot"),
		bootLine("", bootAt(0), "boot 1"),
		bootLine("", bootAt(10), "boot 1 end"),
		bootLine("", bootAt(20), "boot 2"),
		bootLine("", bootAt(100), "boot 3, running"),
	)
	listed := []BootRange{
		{"b3", bootAt(100), bootAt(120)},
		{"b1", bootAt(0), bootAt(10.5)},
		{"b2", bootAt(20), bootAt(30)},
		{"b0", bootAt(-500), bootAt(-400)}, // nothing stored from it
	}
	n, err := s.BackfillBoots(listed)
	if err != nil || n != 4 {
		t.Fatalf("BackfillBoots = %d, %v; want 4 rows tagged", n, err)
	}
	if got := count(t, s, "boot_id = ?", UnknownBoot); got != 1 {
		t.Errorf("%d rows tagged unknown, want 1 (the orphan)", got)
	}
	if got := ended(t, s); strings.Join(got, ",") != "b1,b2" {
		t.Errorf("EndedBoots = %v, want [b1 b2] to judge from journald", got)
	}
	if n, err := s.BackfillBoots(listed); err != nil || n != 0 {
		t.Errorf("second BackfillBoots = %d, %v; want a no-op", n, err)
	}
	// Streaming then continues the running boot.
	insert(t, s, bootLine("b3", bootAt(121), "app: new line"))
	if id, _, _, _ := s.CurrentBoot(); id != "b3" {
		t.Errorf("CurrentBoot = %q, want b3", id)
	}
}

func TestCleanupRemovesOldBoots(t *testing.T) {
	s, _ := openTemp(t)
	insert(t, s, bootLine("a", bootAt(0), "x"))
	insert(t, s, bootLine("b", bootAt(60*24*10), "y"))
	if _, err := s.DeleteOlderThan(bootAt(60*24*5), 100); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM boots`).Scan(&n); err != nil || n != 1 {
		t.Errorf("boots left = %d (%v), want 1", n, err)
	}
}
