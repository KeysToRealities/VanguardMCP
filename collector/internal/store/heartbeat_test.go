package store

import (
	"testing"
	"time"
)

func readTime(t *testing.T, s *Store, key string) time.Time {
	t.Helper()
	v, err := s.ReadTimeState(key)
	if err != nil {
		t.Fatalf("ReadTimeState(%s): %v", key, err)
	}
	return v
}

// On an empty database the heartbeat is recorded and the entry times read
// as "never", not as 1970 or a garbage value.
func TestWriteHeartbeatEmptyDB(t *testing.T) {
	s, _ := openTemp(t)
	now := time.UnixMicro(1_760_000_000_000_000)

	if err := s.WriteHeartbeat(now, time.Time{}); err != nil {
		t.Fatalf("WriteHeartbeat: %v", err)
	}
	if got := readTime(t, s, HeartbeatKey); !got.Equal(now) {
		t.Errorf("heartbeat = %v, want %v", got, now)
	}
	for _, key := range []string{NewestEntryKey, LastKernelKey} {
		raw, found, err := s.GetState(key)
		if err != nil || !found || raw != "" {
			t.Errorf("%s = %q (found %v, err %v), want stored as \"\"", key, raw, found, err)
		}
	}
}

// The heartbeat carries the newest stored row's time, so a reader can tell
// "alive but behind" from "down".
func TestWriteHeartbeatRecordsNewestAndKernel(t *testing.T) {
	s, _ := openTemp(t)
	base := time.UnixMicro(1_760_000_000_000_000)
	err := s.InsertBatch([]LogEntry{
		{Time: base, Severity: 6, Source: "journald", Message: "older"},
		{Time: base.Add(time.Minute), Severity: 6, Source: "journald", Message: "newest"},
	}, "cursor", "c1")
	if err != nil {
		t.Fatalf("InsertBatch: %v", err)
	}
	kernel := base.Add(-time.Hour)

	if err := s.WriteHeartbeat(base.Add(2*time.Minute), kernel); err != nil {
		t.Fatalf("WriteHeartbeat: %v", err)
	}
	if got, want := readTime(t, s, NewestEntryKey), base.Add(time.Minute); !got.Equal(want) {
		t.Errorf("newest entry = %v, want %v", got, want)
	}
	if got := readTime(t, s, LastKernelKey); !got.Equal(kernel) {
		t.Errorf("last kernel = %v, want %v", got, kernel)
	}
}

// Later heartbeats replace earlier ones; its age is what shows downtime.
func TestWriteHeartbeatOverwrites(t *testing.T) {
	s, _ := openTemp(t)
	first := time.UnixMicro(1_760_000_000_000_000)
	second := first.Add(30 * time.Second)
	for _, at := range []time.Time{first, second} {
		if err := s.WriteHeartbeat(at, time.Time{}); err != nil {
			t.Fatalf("WriteHeartbeat: %v", err)
		}
	}
	if got := readTime(t, s, HeartbeatKey); !got.Equal(second) {
		t.Errorf("heartbeat = %v, want %v", got, second)
	}
}

func TestReadTimeStateMissingKey(t *testing.T) {
	s, _ := openTemp(t)
	if got := readTime(t, s, LastKernelKey); !got.IsZero() {
		t.Errorf("missing key = %v, want zero time", got)
	}
}
