package cleanup

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"vanguard/collector/internal/store"
)

// SCRUM-12: Run removes rows past the configured retention as soon as it
// starts, keeps rows inside it, and stops when its context is cancelled.
func TestRunAppliesRetention(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	now := time.Now()
	if err := s.InsertBatch([]store.LogEntry{
		{Time: now.Add(-49 * time.Hour), Severity: 6, Source: "t", Message: "expired"},
		{Time: now.Add(-47 * time.Hour), Severity: 6, Source: "t", Message: "kept"},
	}, "cursor", "x"); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		Run(ctx, s, 48*time.Hour, time.Hour, 100)
		close(stopped)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		rows, err := s.Query(now.Add(-72*time.Hour), now, 7, "", 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) == 1 {
			if rows[0].Message != "kept" {
				t.Fatalf("wrong row survived: %q", rows[0].Message)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("startup sweep didn't run: %d rows remain", len(rows))
		}
		time.Sleep(10 * time.Millisecond)
	}

	cancel()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Run didn't return after cancel")
	}
}
