// Package cleanup periodically deletes log rows past the retention window so
// storage doesn't grow forever.
package cleanup

import (
	"context"
	"log"
	"time"

	"vanguard/collector/internal/store"
)

// Run deletes rows older than retention on a fixed interval until ctx is
// cancelled. It never blocks normal reading or writing: WAL mode lets a
// reader (the MCP server) proceed during the delete, and Store.DeleteOlderThan
// itself works in small batches so no single sweep holds the write lock long
// enough to delay this process's own inserts.
func Run(ctx context.Context, s *store.Store, retention, interval time.Duration, batchSize int) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	sweep := func() {
		cutoff := time.Now().Add(-retention)
		n, err := s.DeleteOlderThan(cutoff, batchSize)
		if err != nil {
			log.Printf("cleanup: delete failed: %v", err)
			return
		}
		if n > 0 {
			log.Printf("cleanup: removed %d rows older than %s", n, retention)
		}
	}

	sweep() // run once at startup rather than waiting a full interval
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sweep()
		}
	}
}
