package store

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"vanguard/collector/internal/patterns"
)

// line is one journal entry as the collector would store it.
type line struct {
	ms      int // milliseconds after the scenario starts
	sev     int
	source  string
	unit    string
	message string
}

// Captured from a real cgroup OOM kill, a segfault, and a port clash on
// Ubuntu 24.04 (systemd 255), trimmed to the lines that matter plus a few
// representative report lines and unrelated noise.
var oomLines = []line{
	{0, 6, "journald", "init.scope", "systemd: Started demo-oom.service - /usr/bin/python3 -c \"x = bytearray(400 * 1024 * 1024)\"."},
	{180, 5, "journald", "init.scope", "systemd: user@1000.service: A process of this unit has been killed by the OOM killer."},
	{200, 4, "kernel", "", "kernel: python3 invoked oom-killer: gfp_mask=0xcc0(GFP_KERNEL), order=0, oom_score_adj=200"},
	{200, 4, "kernel", "", "kernel: CPU: 7 UID: 1000 PID: 199219 Comm: python3 Tainted: G           OE       7.0.0-30-generic"},
	{200, 4, "kernel", "", "kernel: Call Trace:"},
	{200, 4, "kernel", "", "kernel:  oom_kill_process+0xd7/0x250"},
	{200, 4, "kernel", "", "kernel:  out_of_memory+0x101/0x340"},
	{201, 6, "journald", "NetworkManager.service", "NetworkManager: <info>  [1792509701.2] dhcp4 (wlp61s0): state changed"},
	{201, 6, "kernel", "", "kernel: memory: usage 65536kB, limit 65536kB, failcnt 18"},
	{201, 6, "kernel", "", "kernel: Memory cgroup stats for /user.slice/user-1000.slice/user@1000.service/app.slice/demo-oom.service:"},
	{201, 6, "kernel", "", "kernel: anon 66871296"},
	{201, 6, "kernel", "", "kernel: [ 199219]  1000 199219   107514    18070    16326     1744         0   204800        0           200 python3"},
	{201, 6, "kernel", "", "kernel: oom-kill:constraint=CONSTRAINT_MEMCG,nodemask=(null),cpuset=/,mems_allowed=0,oom_memcg=/user.slice/user-1000.slice/user@1000.service/app.slice/demo-oom.service,task_memcg=/user.slice/user-1000.slice/user@1000.service/app.slice/demo-oom.service,task=python3,pid=199219,uid=1000"},
	{201, 3, "kernel", "", "kernel: Memory cgroup out of memory: Killed process 199219 (python3) total-vm:430056kB, anon-rss:65304kB, file-rss:6976kB, shmem-rss:0kB, UID:1000 pgtables:204kB oom_score_adj:200"},
	{260, 5, "journald", "init.scope", "systemd: demo-oom.service: A process of this unit has been killed by the OOM killer."},
	{261, 4, "journald", "init.scope", "systemd: demo-oom.service: Main process exited, code=killed, status=9/KILL"},
	{262, 4, "journald", "init.scope", "systemd: demo-oom.service: Failed with result 'oom-kill'."},
	{263, 6, "journald", "init.scope", "systemd: demo-oom.service: Consumed 512ms CPU time, 64M memory peak."},
}

var segfaultLines = []line{
	{0, 6, "journald", "init.scope", "systemd: Started demo-segfault.service - /run/user/1000/vgdemo/crashy -c \"import ctypes; ctypes.string_at(0)\"."},
	{150, 6, "kernel", "", "kernel: crashy[199229]: segfault at 0 ip 000072e167b8badd sp 00007ffc07103788 error 4 in libc.so.6[18badd,72e167a28000+189000] likely on CPU 0 (core 0, socket 0)"},
	{150, 6, "kernel", "", "kernel: Code: 00 00 66 2e 0f 1f 84 00 00 00 00 00 90 f3 0f 1e fa 89 f8 48 89 fa"},
	{300, 4, "journald", "init.scope", "systemd: demo-segfault.service: Main process exited, code=dumped, status=11/SEGV"},
	{301, 4, "journald", "init.scope", "systemd: demo-segfault.service: Failed with result 'core-dump'."},
}

var portLines = []line{
	{0, 6, "journald", "init.scope", "systemd: Started demo-port.service - /usr/bin/python3 -c ..."},
	{90, 3, "journald", "demo-port.service", "python3: Traceback (most recent call last):"},
	{90, 3, "journald", "demo-port.service", "python3: OSError: [Errno 98] Address already in use"},
	{120, 4, "journald", "init.scope", "systemd: demo-port.service: Main process exited, code=exited, status=1/FAILURE"},
	{121, 4, "journald", "init.scope", "systemd: demo-port.service: Failed with result 'exit-code'."},
}

// store inserts lines the way the collector does: tagged by patterns.Detect.
func storeLines(t *testing.T, s *Store, start time.Time, lines []line) {
	t.Helper()
	var batch []LogEntry
	for i, l := range lines {
		e := LogEntry{
			// Same-millisecond lines keep their order through distinct microseconds.
			Time:     start.Add(time.Duration(l.ms)*time.Millisecond + time.Duration(i)*time.Microsecond),
			Severity: l.sev, Source: l.source, Unit: l.unit, Message: l.message,
		}
		e.Pattern, e.Details = patterns.Detect(e.Source, e.Unit, e.Message)
		batch = append(batch, e)
	}
	if err := s.InsertBatch(batch, "cursor", "x"); err != nil {
		t.Fatal(err)
	}
}

func linkAll(t *testing.T, s *Store) int {
	t.Helper()
	max, err := s.MaxID()
	if err != nil {
		t.Fatal(err)
	}
	n, err := s.LinkIncidents(max)
	if err != nil {
		t.Fatalf("LinkIncidents: %v", err)
	}
	return n
}

func onlyIncident(t *testing.T, s *Store) Incident {
	t.Helper()
	incs, err := s.QueryIncidents(time.Unix(0, 0), time.Now().Add(time.Hour), "", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(incs) != 1 {
		t.Fatalf("got %d incidents, want 1: %+v", len(incs), incs)
	}
	return incs[0]
}

func TestLinkOOMKill(t *testing.T) {
	s, _ := openTemp(t)
	storeLines(t, s, time.Now().Add(-time.Minute), oomLines)
	before := count(t, s, `1`)

	if n := linkAll(t, s); n != 1 {
		t.Fatalf("created %d incidents, want 1", n)
	}
	inc := onlyIncident(t, s)

	if inc.Kind != "oom_kill" || inc.Unit != "demo-oom.service" {
		t.Errorf("kind/unit = %q/%q, want oom_kill/demo-oom.service", inc.Kind, inc.Unit)
	}
	for k, want := range map[string]string{
		"process": "python3", "pid": "199219", "memory_limit_kb": "65536", "memory_usage_kb": "65536",
		"anon_rss_kb": "65304", "scope": "cgroup", "result": "oom-kill",
		"exit_code": "killed", "exit_status": "9/KILL", "folded_lines": "10",
	} {
		if inc.Details[k] != want {
			t.Errorf("details[%s] = %q, want %q", k, inc.Details[k], want)
		}
	}
	const summary = "demo-oom.service: python3 (pid 199219) was killed for running out of memory at its 64 MB memory limit, using 64 MB; result oom-kill."
	if inc.Summary != summary {
		t.Errorf("summary:\n got %s\nwant %s", inc.Summary, summary)
	}
	if !strings.Contains(inc.Report, "Call Trace:") || !strings.Contains(inc.Report, "oom-kill:constraint") {
		t.Errorf("report missing kernel lines:\n%s", inc.Report)
	}

	// The report's 10 lines are folded; only the "Killed process" line stays.
	if after := count(t, s, `1`); after != before-10 {
		t.Errorf("rows %d -> %d, want 10 fewer", before, after)
	}
	if n := count(t, s, `source = 'kernel'`); n != 1 {
		t.Errorf("%d kernel rows left, want 1", n)
	}

	lines, err := s.IncidentLines(inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, l := range lines {
		got = append(got, l.Message)
	}
	want := []string{
		"systemd: user@1000.service: A process of this unit has been killed by the OOM killer.",
		oomLines[13].message,
		"systemd: demo-oom.service: A process of this unit has been killed by the OOM killer.",
		"systemd: demo-oom.service: Main process exited, code=killed, status=9/KILL",
		"systemd: demo-oom.service: Failed with result 'oom-kill'.",
		"systemd: demo-oom.service: Consumed 512ms CPU time, 64M memory peak.",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("linked lines:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if lines[1].Details["unit"] != "demo-oom.service" {
		t.Errorf("headline row details missing unit: %v", lines[1].Details)
	}

	// Unrelated lines are neither linked nor removed.
	if n := count(t, s, `message LIKE 'NetworkManager:%' AND incident_id = 0`); n != 1 {
		t.Error("unrelated line was linked or removed")
	}
	if n := count(t, s, `message LIKE 'systemd: Started%' AND incident_id = 0`); n != 1 {
		t.Error("'Started' line should not be linked")
	}
}

func TestLinkSegfaultClaimsUnit(t *testing.T) {
	s, _ := openTemp(t)
	storeLines(t, s, time.Now().Add(-time.Minute), segfaultLines)
	linkAll(t, s)
	inc := onlyIncident(t, s)

	if inc.Kind != "segfault" || inc.Unit != "demo-segfault.service" {
		t.Errorf("kind/unit = %q/%q", inc.Kind, inc.Unit)
	}
	const summary = "demo-segfault.service: crashy (pid 199229) crashed with a segmentation fault in libc.so.6 (bad address 0x0); result core-dump."
	if inc.Summary != summary {
		t.Errorf("summary:\n got %s\nwant %s", inc.Summary, summary)
	}
	if !strings.HasPrefix(inc.Report, "Code: ") {
		t.Errorf("Code line not folded into report: %q", inc.Report)
	}
	if n := count(t, s, `message LIKE 'kernel: Code:%'`); n != 0 {
		t.Error("Code line still stored as a row")
	}
	if n := count(t, s, `incident_id = ?`, inc.ID); n != 3 {
		t.Errorf("%d rows linked, want 3 (segfault, Main process exited, Failed)", n)
	}
}

func TestLinkServiceFailureWithCause(t *testing.T) {
	s, _ := openTemp(t)
	storeLines(t, s, time.Now().Add(-time.Minute), portLines)
	linkAll(t, s)
	inc := onlyIncident(t, s)

	if inc.Kind != "service_failed" || inc.Unit != "demo-port.service" || inc.Details["cause"] != "port_in_use" {
		t.Errorf("got kind=%q unit=%q cause=%q", inc.Kind, inc.Unit, inc.Details["cause"])
	}
	const summary = "demo-port.service failed because its port was already in use; result exit-code, exit status 1/FAILURE."
	if inc.Summary != summary {
		t.Errorf("summary:\n got %s\nwant %s", inc.Summary, summary)
	}
	// The cause line, the traceback line before it, Main process exited, Failed.
	if n := count(t, s, `incident_id = ?`, inc.ID); n != 4 {
		t.Errorf("%d rows linked, want 4", n)
	}
}

// Linking runs a few seconds behind the writer, so a pass can stop in the
// middle of an OOM report. The report must be finished on the next pass,
// not split into two incidents, and re-running must change nothing.
func TestLinkAcrossPassesIsIdempotent(t *testing.T) {
	s, _ := openTemp(t)
	start := time.Now().Add(-20 * time.Second) // recent: an unfinished report is waited for
	storeLines(t, s, start, oomLines[:8])      // stops inside the kernel report
	mid, _ := s.MaxID()
	if n, err := s.LinkIncidents(mid); err != nil || n != 0 {
		t.Fatalf("partial report: created %d, err %v; want 0 (wait for the rest)", n, err)
	}

	storeLines(t, s, start, oomLines[8:])
	if n := linkAll(t, s); n != 1 {
		t.Fatalf("second pass created %d, want 1", n)
	}
	if n := linkAll(t, s); n != 0 {
		t.Fatalf("third pass created %d, want 0", n)
	}
	// The watermark lets each pass skip rows already looked at, instead of
	// rescanning the whole table every second.
	max, _ := s.MaxID()
	if wm, _, _ := s.GetState(linkWatermarkKey); wm != fmt.Sprint(max) {
		t.Errorf("watermark = %q, want %d", wm, max)
	}
	inc := onlyIncident(t, s)
	if inc.Unit != "demo-oom.service" || inc.Details["folded_lines"] != "10" {
		t.Errorf("incident after split passes: unit %q, folded %q", inc.Unit, inc.Details["folded_lines"])
	}
}

func TestLinkSeparatesIncidents(t *testing.T) {
	s, _ := openTemp(t)
	base := time.Now().Add(-10 * time.Minute)
	storeLines(t, s, base, oomLines)
	storeLines(t, s, base.Add(2*time.Minute), segfaultLines)
	storeLines(t, s, base.Add(4*time.Minute), portLines)
	if n := linkAll(t, s); n != 3 {
		t.Fatalf("created %d incidents, want 3", n)
	}
	for kind, unit := range map[string]string{
		"oom_kill": "demo-oom.service", "segfault": "demo-segfault.service", "service_failed": "demo-port.service",
	} {
		incs, err := s.QueryIncidents(base, time.Now(), kind, "", 10)
		if err != nil || len(incs) != 1 || incs[0].Unit != unit {
			t.Errorf("%s: got %+v, err %v; want one for %s", kind, incs, err, unit)
		}
	}
	if incs, _ := s.QueryIncidents(base, time.Now(), "", "demo-segfault.service", 10); len(incs) != 1 {
		t.Errorf("by unit: got %d incidents, want 1", len(incs))
	}
}

func TestCleanupRemovesOldIncidents(t *testing.T) {
	s, _ := openTemp(t)
	storeLines(t, s, time.Now().Add(-48*time.Hour), oomLines)
	linkAll(t, s)
	if _, err := s.DeleteOlderThan(time.Now().Add(-24*time.Hour), 500); err != nil {
		t.Fatal(err)
	}
	incs, err := s.QueryIncidents(time.Unix(0, 0), time.Now(), "", "", 10)
	if err != nil || len(incs) != 0 {
		t.Errorf("got %d incidents after cleanup, err %v; want 0", len(incs), err)
	}
}

// Two OOM kills of the same service: an hour apart, and 10 seconds apart as
// in a crash loop. Each must be its own incident with its own lines; the
// close pair used to hand the second kill's systemd lines to the first.
func TestLinkRepeatedOOMKills(t *testing.T) {
	for _, gap := range []time.Duration{time.Hour, 10 * time.Second} {
		t.Run(gap.String(), func(t *testing.T) {
			s, _ := openTemp(t)
			base := time.Now().Add(-2 * time.Hour)
			storeLines(t, s, base, oomLines)
			storeLines(t, s, base.Add(gap), oomLines)
			if n := linkAll(t, s); n != 2 {
				t.Fatalf("created %d incidents, want 2", n)
			}
			incs, err := s.QueryIncidents(base.Add(-time.Minute), time.Now(), "oom_kill", "", 10)
			if err != nil || len(incs) != 2 {
				t.Fatalf("got %d incidents, err %v", len(incs), err)
			}
			for _, inc := range incs {
				lines, _ := s.IncidentLines(inc.ID)
				if len(lines) != 6 {
					var got []string
					for _, l := range lines {
						got = append(got, l.Time.Format("15:04:05.000")+" "+l.Message)
					}
					t.Errorf("incident at %s has %d linked lines, want 6:\n%s",
						inc.Start.Format("15:04:05"), len(lines), strings.Join(got, "\n"))
				}
				if inc.Details["result"] != "oom-kill" || inc.Details["exit_status"] != "9/KILL" {
					t.Errorf("incident at %s: result %q exit %q", inc.Start.Format("15:04:05"),
						inc.Details["result"], inc.Details["exit_status"])
				}
				for _, l := range lines {
					if l.Time.Before(inc.Start.Add(-time.Second)) || l.Time.After(inc.Start.Add(5*time.Second)) {
						t.Errorf("line from %s linked to incident at %s", l.Time.Format("15:04:05"), inc.Start.Format("15:04:05"))
					}
				}
			}
		})
	}
}

// A kernel message from something else that lands in the middle of an OOM
// report stays a searchable row instead of being folded into the report.
func TestLinkKeepsUnrelatedKernelLines(t *testing.T) {
	s, _ := openTemp(t)
	lines := append([]line{}, oomLines[:6]...)
	lines = append(lines,
		line{200, 3, "kernel", "", "kernel: Bluetooth: hci0: Reading supported features failed (-16)"},
		line{200, 5, "kernel", "", "kernel: audit: type=1107 audit(1792509717.497:2875): pid=1468 uid=101"},
		line{200, 6, "kernel", "", "kernel: RAS: Correctable Errors collector initialized."},
	)
	lines = append(lines, oomLines[6:]...)
	storeLines(t, s, time.Now().Add(-time.Minute), lines)
	linkAll(t, s)
	inc := onlyIncident(t, s)

	if inc.Details["folded_lines"] != "10" {
		t.Errorf("folded %s lines, want 10 (the report only)", inc.Details["folded_lines"])
	}
	for _, m := range []string{"Bluetooth", "audit:", "RAS:"} {
		if strings.Contains(inc.Report, m) {
			t.Errorf("unrelated %q line folded into the report", m)
		}
		if n := count(t, s, `source = 'kernel' AND message LIKE ? AND incident_id = 0`, "%"+m+"%"); n != 1 {
			t.Errorf("unrelated %q line: %d rows left, want 1", m, n)
		}
	}
}

// A report whose last line never arrives must not block linking forever:
// after a minute it's left as plain rows and later failures are linked.
func TestLinkGivesUpOnUnfinishedReport(t *testing.T) {
	s, _ := openTemp(t)
	base := time.Now().Add(-10 * time.Minute)
	storeLines(t, s, base, oomLines[:8]) // never finished
	storeLines(t, s, base.Add(2*time.Minute), portLines)
	if n := linkAll(t, s); n != 1 {
		t.Fatalf("created %d incidents, want 1 (the port failure)", n)
	}
	if inc := onlyIncident(t, s); inc.Kind != "service_failed" {
		t.Errorf("got %s incident", inc.Kind)
	}
	if n := count(t, s, `source = 'kernel' AND incident_id = 0`); n != 5 {
		t.Errorf("%d kernel rows of the unfinished report left, want all 5", n)
	}
	max, _ := s.MaxID()
	if wm, _, _ := s.GetState(linkWatermarkKey); wm != fmt.Sprint(max) {
		t.Errorf("watermark stuck at %s, want %d", wm, max)
	}
}

// If one report's "Killed process" line was lost, the next report's must
// not be taken as its end.
func TestLinkLostEndBeforeNextReport(t *testing.T) {
	s, _ := openTemp(t)
	base := time.Now().Add(-10 * time.Minute)
	storeLines(t, s, base, oomLines[2:8]) // report without its end
	storeLines(t, s, base.Add(20*time.Second), oomLines)
	linkAll(t, s)
	inc := onlyIncident(t, s)
	if inc.Details["folded_lines"] != "10" || !inc.Start.After(base.Add(19*time.Second)) {
		t.Errorf("incident folded %s lines starting %s; want the second report only",
			inc.Details["folded_lines"], inc.Start.Sub(base))
	}
}

// An OOM kill, then the same service failing again 10 seconds later for a
// different reason (exit code, no kernel event). The second failure must be
// its own incident, not a second result piled onto the OOM kill.
func TestLinkDifferentFailureAfterOOM(t *testing.T) {
	s, _ := openTemp(t)
	base := time.Now().Add(-10 * time.Minute)
	storeLines(t, s, base, oomLines)
	storeLines(t, s, base.Add(10*time.Second), []line{
		{0, 4, "journald", "init.scope", "systemd: demo-oom.service: Main process exited, code=exited, status=2/INVALIDARGUMENT"},
		{1, 4, "journald", "init.scope", "systemd: demo-oom.service: Failed with result 'exit-code'."},
	})
	if n := linkAll(t, s); n != 2 {
		t.Fatalf("created %d incidents, want 2", n)
	}
	oom, _ := s.QueryIncidents(base.Add(-time.Minute), time.Now(), "oom_kill", "", 10)
	failed, _ := s.QueryIncidents(base.Add(-time.Minute), time.Now(), "service_failed", "", 10)
	if len(oom) != 1 || len(failed) != 1 {
		t.Fatalf("got %d oom_kill and %d service_failed incidents, want 1 each", len(oom), len(failed))
	}
	if oom[0].Details["result"] != "oom-kill" || failed[0].Details["exit_status"] != "2/INVALIDARGUMENT" {
		t.Errorf("oom result %q, second failure exit %q", oom[0].Details["result"], failed[0].Details["exit_status"])
	}
}

// Captured from a real Python service crashing with an exception. All of a
// service's output reaches the journal as INFO, and "starting worker" (stdout)
// arrives after the traceback (stderr) because Python flushes stdout at exit.
var exceptionLines = []line{
	{0, 6, "journald", "init.scope", "systemd: Started demo-ctx.service - /usr/bin/python3 -c ..."},
	{40, 6, "journald", "demo-ctx.service", "python3: warning: config missing, using defaults"},
	{41, 6, "journald", "demo-ctx.service", "python3: Traceback (most recent call last):"},
	{41, 6, "journald", "demo-ctx.service", "python3:   File \"<string>\", line 4, in <module>"},
	{41, 6, "journald", "demo-ctx.service", "python3: ZeroDivisionError: division by zero"},
	{42, 6, "journald", "demo-ctx.service", "python3: starting worker"},
	{60, 5, "journald", "init.scope", "systemd: demo-ctx.service: Main process exited, code=exited, status=1/FAILURE"},
	{61, 4, "journald", "init.scope", "systemd: demo-ctx.service: Failed with result 'exit-code'."},
}

// A service that dies from its own error, with no pattern for the text:
// its output is linked to the failure and the error line is in the summary.
func TestLinkServiceFailureContext(t *testing.T) {
	s, _ := openTemp(t)
	storeLines(t, s, time.Now().Add(-time.Minute), exceptionLines)
	linkAll(t, s)
	inc := onlyIncident(t, s)

	if inc.Details["context_lines"] != "5" || inc.Details["last_output"] != "ZeroDivisionError: division by zero" {
		t.Errorf("context_lines %q, last_output %q", inc.Details["context_lines"], inc.Details["last_output"])
	}
	const summary = `demo-ctx.service failed; result exit-code, exit status 1/FAILURE. Last output: "ZeroDivisionError: division by zero"`
	if inc.Summary != summary {
		t.Errorf("summary:\n got %s\nwant %s", inc.Summary, summary)
	}
	if n := count(t, s, `incident_id = ?`, inc.ID); n != 7 {
		t.Errorf("%d rows linked, want 7 (5 output lines, Main process exited, Failed)", n)
	}
	if n := count(t, s, `message LIKE 'systemd: Started%' AND incident_id = 0`); n != 1 {
		t.Error("the Started line should not be linked")
	}
}

// In a crash loop, each failure gets only its own run's output.
func TestLinkContextStopsAtLastStart(t *testing.T) {
	s, _ := openTemp(t)
	base := time.Now().Add(-time.Minute)
	run := func(n int) []line {
		return []line{
			{0, 6, "journald", "init.scope", "systemd: Started demo-ctx.service - worker"},
			{10, 6, "journald", "demo-ctx.service", fmt.Sprintf("worker: run %d: fatal error", n)},
			{20, 4, "journald", "init.scope", "systemd: demo-ctx.service: Failed with result 'exit-code'."},
		}
	}
	storeLines(t, s, base, run(1))
	storeLines(t, s, base.Add(5*time.Second), run(2))
	linkAll(t, s)
	incs, _ := s.QueryIncidents(base.Add(-time.Minute), time.Now(), "", "", 10)
	if len(incs) != 2 {
		t.Fatalf("got %d incidents, want 2", len(incs))
	}
	for i, inc := range incs { // newest first
		want := fmt.Sprintf("run %d: fatal error", 2-i)
		if inc.Details["last_output"] != want || inc.Details["context_lines"] != "1" {
			t.Errorf("incident %d: last_output %q (%s lines), want %q from its own run only",
				i, inc.Details["last_output"], inc.Details["context_lines"], want)
		}
	}
}

// A chatty service contributes only its last lines, not everything it said.
func TestLinkContextIsCapped(t *testing.T) {
	s, _ := openTemp(t)
	var lines []line
	lines = append(lines, line{0, 6, "journald", "init.scope", "systemd: Started demo-ctx.service - chatty"})
	for i := 0; i < 50; i++ {
		lines = append(lines, line{10 + i, 6, "journald", "demo-ctx.service", fmt.Sprintf("app: request %d ok", i)})
	}
	lines = append(lines, line{100, 4, "journald", "init.scope", "systemd: demo-ctx.service: Failed with result 'exit-code'."})
	storeLines(t, s, time.Now().Add(-time.Minute), lines)
	linkAll(t, s)
	inc := onlyIncident(t, s)
	if inc.Details["context_lines"] != "20" || inc.Details["last_output"] != "request 49 ok" {
		t.Errorf("context_lines %q, last_output %q; want 20 and the newest line",
			inc.Details["context_lines"], inc.Details["last_output"])
	}
}

// A run that ended cleanly leaves its output unlinked; the next run's failure
// must not claim it.
func TestLinkContextIgnoresEarlierCleanRun(t *testing.T) {
	s, _ := openTemp(t)
	base := time.Now().Add(-time.Minute)
	storeLines(t, s, base, []line{
		{0, 6, "journald", "init.scope", "systemd: Started demo-ctx.service - worker"},
		{10, 6, "journald", "demo-ctx.service", "worker: run 1: cannot reach cache, continuing"},
		{20, 6, "journald", "init.scope", "systemd: demo-ctx.service: Deactivated successfully."},
	})
	storeLines(t, s, base.Add(5*time.Second), []line{
		{0, 6, "journald", "init.scope", "systemd: Started demo-ctx.service - worker"},
		{10, 6, "journald", "demo-ctx.service", "worker: run 2: fatal error"},
		{20, 4, "journald", "init.scope", "systemd: demo-ctx.service: Failed with result 'exit-code'."},
	})
	linkAll(t, s)
	inc := onlyIncident(t, s)
	if inc.Details["context_lines"] != "1" || inc.Details["last_output"] != "run 2: fatal error" {
		t.Errorf("context_lines %q, last_output %q; want only run 2's line",
			inc.Details["context_lines"], inc.Details["last_output"])
	}
}
