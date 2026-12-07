package main

import (
	"path/filepath"
	"testing"
	"time"

	"vanguard/collector/internal/store"
)

func TestValidateFlags(t *testing.T) {
	tests := []struct {
		retention, interval time.Duration
		ok                  bool
	}{
		{168 * time.Hour, time.Hour, true},
		{time.Minute, time.Second, true},
		{0, time.Hour, false},          // would delete every row
		{-time.Hour, time.Hour, false}, // would delete rows as they arrive
		{168 * time.Hour, 0, false},    // NewTicker panics
		{168 * time.Hour, -time.Minute, false},
	}
	for _, tt := range tests {
		err := validateFlags(tt.retention, tt.interval)
		if (err == nil) != tt.ok {
			t.Errorf("validateFlags(%v, %v) = %v, want ok=%v", tt.retention, tt.interval, err, tt.ok)
		}
	}
}

func TestKernelTracker(t *testing.T) {
	t0 := time.UnixMicro(1_760_000_000_000_000)
	var k kernelTracker

	k.see("journald", t0.Add(time.Hour))
	k.see("kernel", t0)
	if !k.committed.IsZero() {
		t.Fatalf("committed = %v before any batch was written, want zero", k.committed)
	}
	k.batchCommitted()
	if !k.committed.Equal(t0) {
		t.Fatalf("committed = %v, want %v (only kernel entries count)", k.committed, t0)
	}

	// A batch with no kernel entries must not move or clear it.
	k.see("journald", t0.Add(2*time.Hour))
	k.batchCommitted()
	if !k.committed.Equal(t0) {
		t.Fatalf("committed = %v after a non-kernel batch, want %v", k.committed, t0)
	}

	// An out-of-order older kernel entry must not move it backwards.
	k.see("kernel", t0.Add(-time.Minute))
	k.batchCommitted()
	if !k.committed.Equal(t0) {
		t.Fatalf("committed = %v after an older kernel entry, want %v", k.committed, t0)
	}

	// A kernel entry in a batch that is never written doesn't count.
	k.see("kernel", t0.Add(time.Minute))
	if !k.committed.Equal(t0) {
		t.Fatalf("committed = %v with the batch still pending, want %v", k.committed, t0)
	}
}

// The first start after upgrading has no saved last_kernel_at: it must come
// from the stored rows, not start as "never".
func TestLoadLastKernelSeedsFromRows(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	got, err := loadLastKernel(s)
	if err != nil || !got.IsZero() {
		t.Fatalf("empty db: got %v, %v; want zero time", got, err)
	}

	kernelAt := time.UnixMicro(1_760_000_000_000_000)
	err = s.InsertBatch([]store.LogEntry{
		{Time: kernelAt, Severity: 6, Source: "kernel", Message: "kernel: wlan up"},
		{Time: kernelAt.Add(time.Hour), Severity: 6, Source: "journald", Message: "later service line"},
	}, "journald_cursor", "c1")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := loadLastKernel(s); err != nil || !got.Equal(kernelAt) {
		t.Fatalf("no saved key: got %v, %v; want %v from the rows", got, err, kernelAt)
	}

	// Saved as "never" by a heartbeat before the fix: still seeded.
	if err := s.WriteHeartbeat(kernelAt, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if got, err := loadLastKernel(s); err != nil || !got.Equal(kernelAt) {
		t.Fatalf("saved as never: got %v, %v; want %v from the rows", got, err, kernelAt)
	}

	// Once a heartbeat has saved it, the saved value wins.
	saved := kernelAt.Add(2 * time.Hour)
	if err := s.WriteHeartbeat(saved, saved); err != nil {
		t.Fatal(err)
	}
	if got, err := loadLastKernel(s); err != nil || !got.Equal(saved) {
		t.Fatalf("saved key: got %v, %v; want %v", got, err, saved)
	}
}
