package store

import (
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Boot tracking: every stored row records which boot of the machine logged
// it (journald's _BOOT_ID), and the boots table keeps one row per boot. A
// boot that ended without a normal shutdown (a kernel panic, a freeze, power
// loss, a dead battery after suspend) is recorded as an unclean_shutdown
// incident, so the MCP server reports it like any other failure.
//
// Boots are recorded from the stream, but judged from journald's own record
// of how each one ended (see JudgeBoot), not from the stored rows: resuming
// from a cursor near the end of a boot, journalctl jumps to the next boot and
// skips the old one's last lines, which are exactly the shutdown lines.

const bootsSchema = `
CREATE TABLE IF NOT EXISTS boots (
	boot_id     TEXT PRIMARY KEY,
	first_time  INTEGER NOT NULL, -- unix microseconds, first stored entry
	last_time   INTEGER NOT NULL, -- last entry, stored or reported by journald
	entries     INTEGER NOT NULL DEFAULT 0, -- stored entries
	state       TEXT NOT NULL DEFAULT '', -- '' running or not judged yet, 'clean', 'unclean', 'unknown'
	incident_id INTEGER NOT NULL DEFAULT 0 -- its unclean_shutdown incident, 0 if none
);
CREATE INDEX IF NOT EXISTS idx_boots_first ON boots(first_time);
`

// UnknownBoot marks rows stored before boot tracking that no boot journald
// still knows about could be matched to.
const UnknownBoot = "unknown"

// cleanWindow is how close to a boot's last entry a shutdown line must be for
// the boot to count as shut down cleanly. A line earlier than that (journald
// logs "Journal stopped" when it merely restarts) doesn't count.
const cleanWindow = 60 * time.Second

// isShutdownMarker reports whether a message (as stored: "identifier: text")
// is one only the system writes while shutting down. The user session's
// systemd also logs "Shutting down." and "Reached target shutdown.target" at
// every logout, and its lines are stored under the same unit (init.scope) as
// the system manager's, so only lines it never writes count.
func isShutdownMarker(message string) bool {
	switch {
	case message == "systemd-journald: Journal stopped":
		return true
	case strings.HasPrefix(message, "systemd-shutdown: "):
		return true
	case strings.HasPrefix(message, "systemd: Reached target "):
		target := strings.TrimPrefix(message, "systemd: Reached target ")
		for _, t := range []string{"reboot.target", "poweroff.target", "halt.target", "kexec.target"} {
			if strings.HasPrefix(target, t) {
				return true
			}
		}
	}
	return false
}

// trackBoots records the boots of a batch of just-inserted entries, inside
// the batch's transaction.
func trackBoots(tx *sql.Tx, entries []LogEntry) error {
	type stats struct {
		first, last int64
		n           int
	}
	byBoot := map[string]*stats{}
	for _, e := range entries {
		if e.BootID == "" {
			continue
		}
		t := e.Time.UnixMicro()
		b := byBoot[e.BootID]
		if b == nil {
			b = &stats{first: t, last: t}
			byBoot[e.BootID] = b
		}
		b.first, b.last = min(b.first, t), max(b.last, t)
		b.n++
	}
	for id, b := range byBoot {
		if err := upsertBoot(tx, id, b.first, b.last, b.n); err != nil {
			return err
		}
	}
	return nil
}

func upsertBoot(tx *sql.Tx, id string, first, last int64, n int) error {
	_, err := tx.Exec(`INSERT INTO boots (boot_id, first_time, last_time, entries) VALUES (?, ?, ?, ?)
		ON CONFLICT(boot_id) DO UPDATE SET first_time = MIN(first_time, excluded.first_time),
			last_time = MAX(last_time, excluded.last_time), entries = entries + excluded.entries`,
		id, first, last, n)
	return err
}

// EndedBoots returns the boots that have ended but haven't been judged yet:
// every unjudged boot except the newest, oldest first. A boot is over once a
// later one has started.
func (s *Store) EndedBoots() ([]string, error) {
	rows, err := s.db.Query(`SELECT boot_id FROM boots
		WHERE state = '' AND first_time < (SELECT MAX(first_time) FROM boots)
		ORDER BY first_time`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// EndingLine is one of a boot's last journal lines, as journald reports it.
type EndingLine struct {
	Time    time.Time
	Unit    string
	Message string
}

// JudgeBoot decides how an ended boot finished, from its last journal lines
// (oldest first, as journald has them): clean if a shutdown line came in its
// last cleanWindow, otherwise unclean, recorded as an incident with those
// lines as its report. With no lines (journald no longer has the boot) the
// boot is marked 'unknown', never unclean.
func (s *Store) JudgeBoot(bootID string, ending []EndingLine) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if len(ending) == 0 {
		if _, err := tx.Exec(`UPDATE boots SET state = 'unknown' WHERE boot_id = ? AND state = ''`, bootID); err != nil {
			return err
		}
		return tx.Commit()
	}
	last := ending[len(ending)-1].Time
	clean := false
	for _, l := range ending {
		if isShutdownMarker(l.Message) && !l.Time.Before(last.Add(-cleanWindow)) {
			clean = true
		}
	}
	// journald may know of later lines than were stored.
	if _, err := tx.Exec(`UPDATE boots SET last_time = MAX(last_time, ?) WHERE boot_id = ?`,
		last.UnixMicro(), bootID); err != nil {
		return err
	}
	if clean {
		if _, err := tx.Exec(`UPDATE boots SET state = 'clean' WHERE boot_id = ?`, bootID); err != nil {
			return err
		}
		return tx.Commit()
	}
	id, err := recordUncleanShutdown(tx, bootID, ending)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE boots SET state = 'unclean', incident_id = ? WHERE boot_id = ?`, id, bootID); err != nil {
		return err
	}
	return tx.Commit()
}

// recordUncleanShutdown adds an unclean_shutdown incident at the boot's last
// line, with its final lines as the report.
func recordUncleanShutdown(tx *sql.Tx, bootID string, ending []EndingLine) (int64, error) {
	last := ending[len(ending)-1]
	report := make([]string, len(ending))
	for i, l := range ending {
		line := l.Time.Format("Jan 2 15:04:05") + " "
		if l.Unit != "" {
			line += l.Unit + ": "
		}
		report[i] = line + l.Message
	}

	var next sql.NullInt64
	if err := tx.QueryRow(`SELECT MIN(first_time) FROM boots WHERE first_time > ?`, last.Time.UnixMicro()).Scan(&next); err != nil {
		return 0, err
	}
	summary := "The machine went down without a clean shutdown"
	details := map[string]string{"boot_id": bootID}
	if next.Valid {
		gap := roundGap(time.UnixMicro(next.Int64).Sub(last.Time))
		summary += "; the next boot started " + gap + " later"
		details["down_for"] = gap
	}
	summary += ". Likely a kernel panic, a freeze, power loss, or a dead battery after suspend."
	short := last.Message
	if len(short) > 160 {
		short = short[:160] + "…"
	}
	summary += fmt.Sprintf(" Its last log line was: %q", short)

	encoded, err := encodeDetails(details)
	if err != nil {
		return 0, err
	}
	at := last.Time.UnixMicro()
	res, err := tx.Exec(`INSERT INTO incidents (start_time, end_time, kind, unit, summary, details, report)
		VALUES (?, ?, 'unclean_shutdown', '', ?, ?, ?)`, at, at, summary, encoded, strings.Join(report, "\n"))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func roundGap(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%d s", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%d min", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%.1f h", d.Hours())
	default:
		return fmt.Sprintf("%d days", int(d.Hours()/24))
	}
}

// BootRange is one boot as journald lists it (see journald.ListBoots).
type BootRange struct {
	ID          string
	First, Last time.Time
}

// BackfillBoots tags rows stored before boot tracking with their boot, by
// time range from journald's boot list, and records those boots (unjudged:
// EndedBoots then returns the past ones). Rows no listed boot covers are
// tagged UnknownBoot. It does nothing once no untagged rows remain, and
// returns how many rows it tagged.
func (s *Store) BackfillBoots(listed []BootRange) (int64, error) {
	var untagged bool
	if err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM logs WHERE boot_id = '')`).Scan(&untagged); err != nil || !untagged {
		return 0, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	sort.Slice(listed, func(i, j int) bool { return listed[i].First.Before(listed[j].First) })
	var tagged int64
	for _, b := range listed {
		res, err := tx.Exec(`UPDATE logs SET boot_id = ? WHERE boot_id = '' AND time >= ? AND time <= ?`,
			b.ID, b.First.UnixMicro(), b.Last.UnixMicro())
		if err != nil {
			return 0, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, err
		}
		if n == 0 {
			continue // nothing stored from this boot
		}
		tagged += n
		var first, last int64
		if err := tx.QueryRow(`SELECT MIN(time), MAX(time) FROM logs WHERE boot_id = ?`, b.ID).Scan(&first, &last); err != nil {
			return 0, err
		}
		if err := upsertBoot(tx, b.ID, first, last, int(n)); err != nil {
			return 0, err
		}
	}
	if _, err := tx.Exec(`UPDATE logs SET boot_id = ? WHERE boot_id = ''`, UnknownBoot); err != nil {
		return 0, err
	}
	return tagged, tx.Commit()
}

// CurrentBoot returns the newest boot's ID and first stored entry time, or
// false when no boot is recorded yet.
func (s *Store) CurrentBoot() (string, time.Time, bool, error) {
	var id string
	var first int64
	err := s.db.QueryRow(`SELECT boot_id, first_time FROM boots ORDER BY first_time DESC LIMIT 1`).Scan(&id, &first)
	if err == sql.ErrNoRows {
		return "", time.Time{}, false, nil
	}
	if err != nil {
		return "", time.Time{}, false, err
	}
	return id, time.UnixMicro(first), true, nil
}
