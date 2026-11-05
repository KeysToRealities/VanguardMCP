package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Incident is one failure with every log line that describes it: what
// happened (Kind), to which service (Unit), a one-sentence Summary, the facts
// pulled from its lines (Details), and Report, the raw lines that were folded
// into it instead of being kept as separate rows (the kernel's ~110-line OOM
// report, a segfault's code dump). The lines that stay as rows point back to
// it through logs.incident_id.
type Incident struct {
	ID      int64
	Start   time.Time
	End     time.Time
	Kind    string // "oom_kill", "segfault", "core_dump" or "service_failed"
	Unit    string
	Summary string
	Details map[string]string
	Report  string
}

const incidentsSchema = `
CREATE TABLE IF NOT EXISTS incidents (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	start_time INTEGER NOT NULL, -- unix microseconds, UTC
	end_time   INTEGER NOT NULL,
	kind       TEXT NOT NULL,
	unit       TEXT NOT NULL DEFAULT '',
	summary    TEXT NOT NULL,
	details    TEXT NOT NULL DEFAULT '', -- JSON object
	report     TEXT NOT NULL DEFAULT ''  -- folded raw lines
);
CREATE INDEX IF NOT EXISTS idx_incidents_time ON incidents(start_time);
CREATE INDEX IF NOT EXISTS idx_incidents_kind_time ON incidents(kind, start_time);
CREATE INDEX IF NOT EXISTS idx_incidents_unit_time ON incidents(unit, start_time);
`

const linkWatermarkKey = "incident_watermark"

// Windows for deciding that lines belong to the same failure. systemd reports
// a unit's failure within milliseconds of the kernel event; the margins allow
// for a slow or busy machine.
const (
	linkWindow       = 30 * time.Second // kernel event <-> systemd lines for its unit
	causeWindow      = 60 * time.Second // an app's error line before its service failed
	incompleteReport = 60 * time.Second // give up waiting for the end of an OOM report
)

// contextLines is how many of a failed service's own last output lines are
// linked to its incident as context.
const contextLines = 20

var (
	// From the kernel's oom-kill summary line, e.g.
	//   oom-kill:constraint=CONSTRAINT_MEMCG,...,task_memcg=/user.slice/.../app.slice/myapp.service,task=python3,pid=4242,uid=1000
	taskMemcg = regexp.MustCompile(`task_memcg=(\S+?),task=`)
	// memory: usage 65536kB, limit 65536kB, failcnt 18
	memLimit = regexp.MustCompile(`^kernel: memory: usage (\d+)kB, limit (\d+)kB`)
	// systemd's per-unit lines around a failure.
	unitLine = regexp.MustCompile(`^systemd: (\S+): (A process of this unit has been killed by the OOM killer\.|Main process exited, code=(\w+), status=(\S+)|Failed with result '[^']+'\.|Consumed .*|Scheduled restart job.*)`)
	// Lines the kernel prints as part of an OOM report (dump_header, the
	// memory cgroup stats, show_mem, dump_tasks). Only these are folded into
	// an incident; anything else that lands between the report's first and
	// last line, such as a driver or audit message from another CPU, stays a
	// row of its own.
	oomReportLine = regexp.MustCompile(`^(` +
		`\S+ invoked oom-killer: |CPU: \d+ |Tainted: |Hardware name: |Workqueue: |Call [Tt]race:|\s*</?(TASK|IRQ)>` +
		`|\s+(\? )?[\w.$]+\+0x[0-9a-f]+/0x[0-9a-f]+` + // stack frames
		`|(RIP|RSP|RAX|RBX|RCX|RDX|RSI|RDI|RBP|R\d\d): |Code: |(FS|GS|CS|CR\d|DR\d): |(pc|lr|sp) : |x\d+: ` + // registers (x86, arm64)
		`|(memory|memory\+swap|swap|kmem): usage |Memory cgroup (stats for |min protection)` +
		`|[a-z_]+ \d+$` + // one cgroup stat per line: "anon 66871296"
		`|Mem-Info:|Node \d+ |lowmem_reserve\[\]:|active_anon:|\d+ total pagecache pages|\d+ pages |Free swap |Total swap |Swap cache stats:` +
		`|Tasks state |\[\s*pid\s*\]|\[\s*\d+\]\s|oom-kill:` +
		`)`)

	// An output line that reads like an error, used to pick the line that
	// explains a failure out of a service's last output.
	errorish = regexp.MustCompile(`(?i)error|exception|panic|fatal|traceback|failed|denied|refused|not found|no such|cannot|unable`)

	// Unit names that can appear as the last component of a cgroup path.
	unitSuffix = regexp.MustCompile(`\.(service|scope|socket|mount|timer|slice)$`)
)

// LinkIncidents groups stored rows with id <= upTo that haven't been linked
// yet into incidents. Call it a few seconds behind the writer, so all lines
// of a failure have been stored before they're grouped. Everything happens
// in one transaction, together with the watermark recording how far it got,
// so a crash or restart never links a row twice or creates a duplicate
// incident. It returns how many incidents were created.
func (s *Store) LinkIncidents(upTo int64) (int, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	l := &linker{tx: tx}
	if err := l.run(upTo); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return l.created, nil
}

type linker struct {
	tx      *sql.Tx
	created int
	upTo    int64
	// Earliest start of an incident created or changed in this pass; unit
	// lines stored shortly before it are reconsidered.
	minTouched int64
}

type row struct {
	id      int64
	time    int64
	source  string
	unit    string
	message string
	pattern string
	details map[string]string
}

// unitLineSlack lets a systemd line belong to an incident that starts just
// after it: systemd's "killed by the OOM killer" notice for the parent
// user manager is often stored a few milliseconds before the kernel report.
const unitLineSlack = time.Second

func (l *linker) run(upTo int64) error {
	var wm int64
	if v, found, err := getState(l.tx, linkWatermarkKey); err != nil {
		return err
	} else if found {
		wm, _ = strconv.ParseInt(v, 10, 64)
	}
	if upTo <= wm {
		return nil
	}
	l.upTo = upTo
	l.minTouched = math.MaxInt64

	// Only the rows that can start or join an incident; ordinary lines are
	// never read. id > wm makes this a range scan over new rows only.
	cands, err := l.rows(`SELECT id, time, source, unit, message, pattern, details FROM logs
		WHERE id > ? AND id <= ? AND incident_id = 0 AND (
			pattern != ''
			OR (source = 'kernel' AND message LIKE 'kernel: % invoked oom-killer:%'))
		ORDER BY id`, wm, upTo)
	if err != nil {
		return err
	}

	// 1. Kernel OOM reports: fold each into one incident. A report whose
	// last line isn't stored yet holds the watermark back, so it's completed
	// on a later pass instead of being split.
	stopAt := upTo
	done := map[int64]bool{}
	for _, r := range cands {
		if r.source != "kernel" || !strings.Contains(r.message, " invoked oom-killer:") {
			continue
		}
		end, hold, err := l.oomReport(r)
		if err != nil {
			return err
		}
		if hold {
			stopAt = r.id - 1
			break
		}
		done[r.id] = true
		if end != 0 {
			done[end] = true
		}
	}

	// 2. Single-line kernel and oomd events, in order.
	for _, r := range cands {
		if r.id > stopAt || done[r.id] {
			continue
		}
		switch r.pattern {
		case "oom_kill", "segfault", "core_dump":
			if err := l.singleEvent(r); err != nil {
				return err
			}
		}
	}

	// 3. Service failures: attach to the kernel event that caused them, or
	// start their own incident.
	for _, r := range cands {
		if r.id > stopAt || r.pattern != "service_failed" {
			continue
		}
		if err := l.serviceFailed(r); err != nil {
			return err
		}
	}

	// 4. systemd's other lines about each unit, now that every incident of
	// this pass exists.
	if err := l.assignUnitLines(wm, stopAt); err != nil {
		return err
	}

	_, err = l.tx.Exec(setStateSQL, linkWatermarkKey, strconv.FormatInt(stopAt, 10))
	return err
}

// oomReport folds the kernel report that starts at r into one incident. It
// returns the id of the report's "Killed process" line, or hold=true when
// that line isn't stored yet and the report should be retried later. A
// report whose last line never arrives (another report started first, or a
// minute has passed) is left as plain rows.
func (l *linker) oomReport(r row) (end int64, hold bool, err error) {
	err = l.tx.QueryRow(`SELECT id FROM logs WHERE id > ? AND source = 'kernel' AND pattern = 'oom_kill'
		ORDER BY id LIMIT 1`, r.id).Scan(&end)
	if err != nil && err != sql.ErrNoRows {
		return 0, false, err
	}
	if end == 0 {
		// Not stored yet. Wait, unless it's been long enough that it never will be.
		return 0, time.Since(time.UnixMicro(r.time)) < incompleteReport, nil
	}
	if end > l.upTo {
		return 0, true, nil // stored, but too recently for this pass
	}
	var other int
	if err := l.tx.QueryRow(`SELECT COUNT(*) FROM logs WHERE id > ? AND id < ? AND source = 'kernel'
		AND message LIKE 'kernel: % invoked oom-killer:%'`, r.id, end).Scan(&other); err != nil {
		return 0, false, err
	}
	if other > 0 {
		return 0, false, nil // this report's own end was lost; the next report owns that line
	}

	lines, err := l.rows(`SELECT id, time, source, unit, message, pattern, details FROM logs
		WHERE id >= ? AND id <= ? AND source = 'kernel' ORDER BY id`, r.id, end)
	if err != nil {
		return 0, false, err
	}
	killed := lines[len(lines)-1]

	d := copyDetails(killed.details)
	var report []string
	var folded []int64
	for _, ln := range lines[:len(lines)-1] {
		text := strings.TrimPrefix(ln.message, "kernel: ")
		if !oomReportLine.MatchString(text) {
			continue // an unrelated kernel message that arrived mid-report
		}
		report = append(report, text)
		folded = append(folded, ln.id)
		if m := taskMemcg.FindStringSubmatch(ln.message); m != nil {
			d["cgroup"] = m[1]
		}
		if m := memLimit.FindStringSubmatch(ln.message); m != nil {
			d["memory_usage_kb"], d["memory_limit_kb"] = m[1], m[2]
		}
	}
	unit := unitFromCgroup(d["cgroup"])
	d["folded_lines"] = strconv.Itoa(len(report))

	inc := &Incident{
		Start:   time.UnixMicro(r.time),
		End:     time.UnixMicro(killed.time),
		Kind:    "oom_kill",
		Unit:    unit,
		Details: d,
		Report:  strings.Join(report, "\n"),
	}
	if err := l.insert(inc); err != nil {
		return 0, false, err
	}
	// The report lines now live in the incident; the headline row stays,
	// linked to it, with the unit added to its details.
	for _, id := range folded {
		if _, err := l.tx.Exec(`DELETE FROM logs WHERE id = ?`, id); err != nil {
			return 0, false, err
		}
	}
	return end, false, l.linkRow(killed.id, inc.ID, map[string]string{"unit": unit})
}

// singleEvent turns a one-line kernel or systemd-oomd event into an incident.
func (l *linker) singleEvent(r row) error {
	d := copyDetails(r.details)
	inc := &Incident{Start: time.UnixMicro(r.time), End: time.UnixMicro(r.time), Kind: r.pattern, Details: d}

	switch r.pattern {
	case "oom_kill": // systemd-oomd, or a kernel kill whose report was never completed
		inc.Unit = unitFromCgroup(d["cgroup"])
	case "segfault":
		// The kernel follows a segfault with a "Code:" line of instruction
		// bytes; fold it in.
		var id int64
		var msg string
		err := l.tx.QueryRow(`SELECT id, message FROM logs WHERE id > ? AND id <= ? AND source = 'kernel'
			ORDER BY id LIMIT 1`, r.id, l.upTo).Scan(&id, &msg)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if strings.HasPrefix(msg, "kernel: Code: ") {
			inc.Report = strings.TrimPrefix(msg, "kernel: ")
			if _, err := l.tx.Exec(`DELETE FROM logs WHERE id = ?`, id); err != nil {
				return err
			}
		}
	case "core_dump":
		// systemd-coredump after a segfault: same incident if the PID matches.
		if prev, err := l.find(`kind = 'segfault' AND json_extract(details, '$.pid') = ?
			AND start_time BETWEEN ? AND ?`, d["pid"], r.time-int64(causeWindow/time.Microsecond), r.time); err != nil {
			return err
		} else if prev != nil {
			prev.Details["core_dumped"] = "yes"
			return l.attach(prev, r, nil)
		}
	}
	if err := l.insert(inc); err != nil {
		return err
	}
	return l.linkRow(r.id, inc.ID, nil)
}

// serviceFailed handles systemd's "Failed with result" line for a unit.
func (l *linker) serviceFailed(r row) error {
	unit, result := r.details["unit"], r.details["result"]
	from := r.time - int64(linkWindow/time.Microsecond)

	// A kernel event for this unit that no failure has claimed yet is the
	// cause. Requiring "no result yet" keeps a crash loop (killed, restarted,
	// killed again seconds later) from piling every failure onto one incident.
	inc, err := l.find(`unit = ? AND kind IN ('oom_kill', 'segfault', 'core_dump')
		AND json_extract(details, '$.result') IS NULL AND start_time BETWEEN ? AND ?`,
		unit, from, r.time)
	if err != nil {
		return err
	}
	// A crash leaves the kernel's segfault line without a unit; claim it.
	if inc == nil && result == "core-dump" {
		if inc, err = l.find(`unit = '' AND kind IN ('segfault', 'core_dump')
			AND json_extract(details, '$.result') IS NULL AND start_time BETWEEN ? AND ?`,
			from, r.time); err != nil {
			return err
		}
		if inc != nil {
			inc.Unit = unit
		}
	}
	if inc != nil {
		inc.Details["result"] = result
		if err := l.attach(inc, r, nil); err != nil {
			return err
		}
		return l.linkContext(inc, unit, r.time)
	}

	// No kernel event: the service failed on its own. An error the program
	// logged just before (port taken, disk full) is the likely cause.
	inc = &Incident{Start: time.UnixMicro(r.time), End: time.UnixMicro(r.time), Kind: "service_failed",
		Unit: unit, Details: map[string]string{"unit": unit, "result": result}}
	causes, err := l.rows(`SELECT id, time, source, unit, message, pattern, details FROM logs
		WHERE unit = ? AND pattern IN ('port_in_use', 'disk_full') AND incident_id = 0
		AND time BETWEEN ? AND ? AND id <= ? ORDER BY id`,
		unit, r.time-int64(causeWindow/time.Microsecond), r.time, l.upTo)
	if err != nil {
		return err
	}
	if len(causes) > 0 {
		inc.Details["cause"] = causes[0].pattern
		if p := causes[0].details["port"]; p != "" {
			inc.Details["port"] = p
		}
		inc.Start = time.UnixMicro(causes[0].time)
	}
	if err := l.insert(inc); err != nil {
		return err
	}
	for _, c := range causes {
		if err := l.linkRow(c.id, inc.ID, nil); err != nil {
			return err
		}
	}
	if err := l.linkRow(r.id, inc.ID, nil); err != nil {
		return err
	}
	return l.linkContext(inc, unit, r.time)
}

// linkContext links what the service itself printed before it failed (up to
// contextLines lines, since its last start), whatever the text says. Service
// output reaches the journal as INFO even when it's a traceback, so this
// doesn't filter on severity. The last line that reads like an error, or
// failing that the last line, is recorded as the failure's last_output.
func (l *linker) linkContext(inc *Incident, unit string, failed int64) error {
	if unit == "" {
		return nil
	}
	from := failed - int64(causeWindow/time.Microsecond)
	// Don't reach back past the service's last start: in a crash loop that
	// output belongs to an earlier run.
	var started sql.NullInt64
	if err := l.tx.QueryRow(`SELECT MAX(time) FROM logs WHERE time BETWEEN ? AND ? AND message LIKE ?`,
		from, failed, "systemd: Started "+unit+"%").Scan(&started); err != nil {
		return err
	}
	if started.Valid {
		from = started.Int64
	}
	lines, err := l.rows(`SELECT id, time, source, unit, message, pattern, details FROM logs
		WHERE unit = ? AND incident_id = 0 AND time BETWEEN ? AND ? AND id <= ?
		ORDER BY time DESC, id DESC LIMIT ?`, unit, from, failed, l.upTo, contextLines)
	if err != nil || len(lines) == 0 {
		return err
	}
	last := lines[0] // newest; programs often flush ordinary output at exit, after the error
	for _, ln := range lines {
		if errorish.MatchString(ln.message) {
			last = ln
			break
		}
	}
	for _, ln := range lines {
		if err := l.linkRow(ln.id, inc.ID, nil); err != nil {
			return err
		}
	}
	inc.Details["context_lines"] = strconv.Itoa(len(lines))
	inc.Details["last_output"] = withoutIdentifier(last.message)
	return l.update(inc)
}

// withoutIdentifier drops the "program: " prefix the collector adds.
func withoutIdentifier(msg string) string {
	if i := strings.Index(msg, ": "); i > 0 && !strings.ContainsAny(msg[:i], " \t") {
		return msg[i+2:]
	}
	return msg
}

// assignUnitLines links systemd's per-unit lines ("Main process exited",
// "killed by the OOM killer", "Consumed ...", "Scheduled restart ...") to
// the failure they describe: the most recent incident for that unit (or one
// whose cgroup contains it, like the user manager) that started before the
// line. Picking the most recent one, not any one nearby, keeps the lines of
// back-to-back failures with their own incident. It runs after every
// incident of the pass exists, and also reconsiders unlinked lines stored
// shortly before an incident created in this pass.
func (l *linker) assignUnitLines(wm, stopAt int64) error {
	const unitLines = `SELECT id, time, source, unit, message, pattern, details FROM logs
		WHERE incident_id = 0 AND source = 'journald' AND message LIKE 'systemd: %' AND (
			message LIKE '%: Main process exited, %'
			OR message LIKE '%: A process of this unit has been killed by the OOM killer.%'
			OR message LIKE '%: Consumed %'
			OR message LIKE '%: Scheduled restart job%')`
	lines, err := l.rows(unitLines+` AND id > ? AND id <= ? ORDER BY id`, wm, stopAt)
	if err != nil {
		return err
	}
	if l.minTouched != math.MaxInt64 {
		earlier, err := l.rows(unitLines+` AND id <= ? AND time >= ? ORDER BY id`,
			wm, l.minTouched-int64(linkWindow/time.Microsecond))
		if err != nil {
			return err
		}
		lines = append(earlier, lines...)
	}

	slack := int64(unitLineSlack / time.Microsecond)
	window := int64(linkWindow / time.Microsecond)
	for _, ln := range lines {
		m := unitLine.FindStringSubmatch(ln.message)
		if m == nil {
			continue
		}
		inc, err := l.find(`(unit = ? OR json_extract(details, '$.cgroup') LIKE ?) AND start_time <= ? AND start_time >= ?`,
			m[1], "%/"+m[1]+"/%", ln.time+slack, ln.time-window)
		if err != nil {
			return err
		}
		if inc == nil {
			continue
		}
		absorbUnitLine(inc, m)
		if err := l.attach(inc, ln, nil); err != nil {
			return err
		}
	}
	return nil
}

// absorbUnitLine records the exit code and status from "Main process exited".
func absorbUnitLine(inc *Incident, m []string) {
	if m[3] != "" && m[1] == inc.Unit {
		inc.Details["exit_code"], inc.Details["exit_status"] = m[3], m[4]
	}
}

func (l *linker) attach(inc *Incident, r row, extra map[string]string) error {
	if t := time.UnixMicro(r.time); t.After(inc.End) {
		inc.End = t
	}
	if err := l.linkRow(r.id, inc.ID, extra); err != nil {
		return err
	}
	return l.update(inc)
}

func (l *linker) linkRow(id, incident int64, extra map[string]string) error {
	if len(extra) == 0 || extra["unit"] == "" {
		_, err := l.tx.Exec(`UPDATE logs SET incident_id = ? WHERE id = ?`, incident, id)
		return err
	}
	var raw string
	if err := l.tx.QueryRow(`SELECT details FROM logs WHERE id = ?`, id).Scan(&raw); err != nil {
		return err
	}
	d := map[string]string{}
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &d); err != nil {
			return err
		}
	}
	for k, v := range extra {
		d[k] = v
	}
	enc, err := encodeDetails(d)
	if err != nil {
		return err
	}
	_, err = l.tx.Exec(`UPDATE logs SET incident_id = ?, details = ? WHERE id = ?`, incident, enc, id)
	return err
}

func (l *linker) insert(inc *Incident) error {
	inc.Summary = summarize(inc)
	details, err := encodeDetails(inc.Details)
	if err != nil {
		return err
	}
	res, err := l.tx.Exec(`INSERT INTO incidents (start_time, end_time, kind, unit, summary, details, report)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		inc.Start.UnixMicro(), inc.End.UnixMicro(), inc.Kind, inc.Unit, inc.Summary, details, inc.Report)
	if err != nil {
		return err
	}
	inc.ID, err = res.LastInsertId()
	l.created++
	l.touched(inc)
	return err
}

func (l *linker) update(inc *Incident) error {
	inc.Summary = summarize(inc)
	details, err := encodeDetails(inc.Details)
	if err != nil {
		return err
	}
	_, err = l.tx.Exec(`UPDATE incidents SET end_time = ?, unit = ?, summary = ?, details = ? WHERE id = ?`,
		inc.End.UnixMicro(), inc.Unit, inc.Summary, details, inc.ID)
	l.touched(inc)
	return err
}

func (l *linker) touched(inc *Incident) {
	if t := inc.Start.UnixMicro(); t < l.minTouched {
		l.minTouched = t
	}
}

// find returns the most recent incident matching where, or nil.
func (l *linker) find(where string, args ...any) (*Incident, error) {
	incs, err := scanIncidents(l.tx.Query(`SELECT id, start_time, end_time, kind, unit, summary, details, report
		FROM incidents WHERE `+where+` ORDER BY start_time DESC LIMIT 1`, args...))
	if err != nil || len(incs) == 0 {
		return nil, err
	}
	return &incs[0], nil
}

func (l *linker) rows(q string, args ...any) ([]row, error) {
	rs, err := l.tx.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rs.Close() }()
	var out []row
	for rs.Next() {
		var r row
		var details string
		if err := rs.Scan(&r.id, &r.time, &r.source, &r.unit, &r.message, &r.pattern, &details); err != nil {
			return nil, err
		}
		r.details = map[string]string{}
		if details != "" {
			if err := json.Unmarshal([]byte(details), &r.details); err != nil {
				return nil, fmt.Errorf("row %d details: %w", r.id, err)
			}
		}
		out = append(out, r)
	}
	return out, rs.Err()
}

func getState(tx *sql.Tx, key string) (string, bool, error) {
	var v string
	err := tx.QueryRow(`SELECT value FROM collector_state WHERE key = ?`, key).Scan(&v)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	return v, err == nil, err
}

func copyDetails(d map[string]string) map[string]string {
	out := make(map[string]string, len(d)+4)
	for k, v := range d {
		out[k] = v
	}
	return out
}

// unitFromCgroup returns the unit a cgroup path ends in, e.g.
// /user.slice/user-1000.slice/user@1000.service/app.slice/myapp.service -> myapp.service.
func unitFromCgroup(path string) string {
	last := path[strings.LastIndex(path, "/")+1:]
	if unitSuffix.MatchString(last) {
		return last
	}
	return ""
}

// summarize writes the one sentence an agent (or a person) reads first.
func summarize(inc *Incident) string {
	d := inc.Details
	who := d["process"]
	if d["pid"] != "" {
		who += " (pid " + d["pid"] + ")"
	}
	prefix := ""
	if inc.Unit != "" {
		prefix = inc.Unit + ": "
	}

	var s string
	switch inc.Kind {
	case "oom_kill":
		if d["killer"] == "systemd-oomd" {
			s = prefix + "killed by systemd-oomd because of " + d["reason"]
			break
		}
		s = prefix + who + " was killed for running out of memory"
		if lim := d["memory_limit_kb"]; lim != "" {
			s += " at its " + kbText(lim) + " memory limit"
		} else if d["scope"] == "system" {
			s += " (the whole system was out of memory)"
		}
		if rss := d["anon_rss_kb"]; rss != "" {
			s += ", using " + kbText(rss)
		}
	case "segfault":
		s = prefix + who + " crashed with a segmentation fault"
		if o := d["object"]; o != "" {
			s += " in " + o
		}
		if a := d["address"]; a != "" {
			s += " (bad address 0x" + a + ")"
		}
	case "core_dump":
		s = prefix + who + " crashed and dumped core"
	case "service_failed":
		s = inc.Unit + " failed"
		switch d["cause"] {
		case "port_in_use":
			s += " because its port was already in use"
			if p := d["port"]; p != "" {
				s += " (port " + p + ")"
			}
		case "disk_full":
			s += " because the disk was full"
		}
	default:
		s = prefix + inc.Kind
	}
	if inc.Kind == "service_failed" || d["result"] != "" {
		var extra []string
		if r := d["result"]; r != "" {
			extra = append(extra, "result "+r)
		}
		if st := d["exit_status"]; st != "" && d["exit_code"] == "exited" {
			extra = append(extra, "exit status "+st)
		}
		if len(extra) > 0 {
			s += "; " + strings.Join(extra, ", ")
		}
	}
	if lo := d["last_output"]; lo != "" && inc.Kind == "service_failed" && d["cause"] == "" {
		if len(lo) > 120 {
			lo = lo[:117] + "..."
		}
		return s + `. Last output: "` + lo + `"`
	}
	return s + "."
}

func kbText(kb string) string {
	n, err := strconv.ParseFloat(kb, 64)
	if err != nil {
		return kb + " kB"
	}
	switch {
	case n >= 1024*1024:
		return strconv.FormatFloat(n/1024/1024, 'f', 1, 64) + " GB"
	case n >= 1024:
		return strconv.FormatFloat(n/1024, 'f', 0, 64) + " MB"
	}
	return strconv.FormatFloat(n, 'f', 0, 64) + " kB"
}

// QueryIncidents returns incidents that started in [since, until], newest
// first, optionally only of one kind and/or for one unit ("" means any).
func (s *Store) QueryIncidents(since, until time.Time, kind, unit string, limit int) ([]Incident, error) {
	q := `SELECT id, start_time, end_time, kind, unit, summary, details, report FROM incidents
		WHERE start_time >= ? AND start_time <= ?`
	args := []any{since.UnixMicro(), until.UnixMicro()}
	if kind != "" {
		q += ` AND kind = ?`
		args = append(args, kind)
	}
	if unit != "" {
		q += ` AND unit = ?`
		args = append(args, unit)
	}
	q += ` ORDER BY start_time DESC LIMIT ?`
	args = append(args, limit)
	return scanIncidents(s.db.Query(q, args...))
}

// IncidentLines returns the log rows linked to an incident, oldest first.
// The incident's Report holds the lines that were folded into it.
func (s *Store) IncidentLines(id int64) ([]LogEntry, error) {
	var out []LogEntry
	err := s.queryInto(&out, selectColumns+` WHERE incident_id = ? ORDER BY id`, id)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Time.Before(out[j].Time) })
	return out, err
}

func scanIncidents(rs *sql.Rows, err error) ([]Incident, error) {
	if err != nil {
		return nil, err
	}
	defer func() { _ = rs.Close() }()
	var out []Incident
	for rs.Next() {
		var inc Incident
		var start, end int64
		var details string
		if err := rs.Scan(&inc.ID, &start, &end, &inc.Kind, &inc.Unit, &inc.Summary, &details, &inc.Report); err != nil {
			return nil, err
		}
		inc.Start, inc.End = time.UnixMicro(start), time.UnixMicro(end)
		inc.Details = map[string]string{}
		if details != "" {
			if err := json.Unmarshal([]byte(details), &inc.Details); err != nil {
				return nil, fmt.Errorf("incident %d details: %w", inc.ID, err)
			}
		}
		out = append(out, inc)
	}
	return out, rs.Err()
}

// MaxID returns the id of the newest stored row, or 0 for an empty table.
func (s *Store) MaxID() (int64, error) {
	var id sql.NullInt64
	err := s.db.QueryRow(`SELECT MAX(id) FROM logs`).Scan(&id)
	return id.Int64, err
}
