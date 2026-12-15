package gateway

import (
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
)

func TestTurnReadTrackerPostErrorOrderingAndCap(t *testing.T) {
	var tr turnReadTracker
	// Read before error -> must NOT be marked post_error_read_paths even if re-read after error.
	tr.recordReads("ag-1", "s-1", "ds-1", "", []string{"AGENTS.md"})
	tr.recordError("ag-1", "s-1", "ds-1", "")
	tr.recordReads("ag-1", "s-1", "ds-1", "", []string{"AGENTS.md", "docs/architecture/boundaries.md"})

	delta := tr.consumeTurn("ag-1", "s-1", "ds-1", "")
	if !slices.Equal(delta.ReadPaths, []string{"AGENTS.md", "docs/architecture/boundaries.md"}) {
		t.Fatalf("ReadPaths = %v", delta.ReadPaths)
	}
	if !slices.Equal(delta.PostErrorReadPaths, []string{"docs/architecture/boundaries.md"}) {
		t.Fatalf("PostErrorReadPaths = %v, want [docs/architecture/boundaries.md]", delta.PostErrorReadPaths)
	}
	if delta.ReadPathsTruncated != 0 {
		t.Fatalf("ReadPathsTruncated = %d, want 0", delta.ReadPathsTruncated)
	}

	// Verify 64-path cap and truncation counter.
	var many []string
	for i := 0; i < domain.MaxTurnReadPaths+5; i++ {
		many = append(many, fmt.Sprintf("docs/f_%02d.md", i))
	}
	tr.recordReads("ag-1", "s-1", "ds-1", "t-1", many)
	delta = tr.consumeTurn("ag-1", "s-1", "ds-1", "t-1")
	if len(delta.ReadPaths) != domain.MaxTurnReadPaths || delta.ReadPathsTruncated != 5 {
		t.Fatalf("capped len=%d truncated=%d, want 64 and 5", len(delta.ReadPaths), delta.ReadPathsTruncated)
	}
}

func TestTurnReadTrackerSubSlotsDiscardTTLAndRace(t *testing.T) {
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	tr := turnReadTracker{now: func() time.Time { return now }}

	// Separate turn_id sub-slots do not bleed into each other.
	tr.recordReads("ag-1", "s-1", "ds-1", "t-1", []string{"a.md"})
	tr.recordReads("ag-1", "s-1", "ds-1", "t-2", []string{"b.md"})
	tr.discardTurn("ag-1", "s-1", "ds-1", "t-1")
	d2 := tr.consumeTurn("ag-1", "s-1", "ds-1", "t-2")
	if !slices.Equal(d2.ReadPaths, []string{"b.md"}) {
		t.Fatalf("t-2 ReadPaths = %v, want [b.md]", d2.ReadPaths)
	}

	// TTL eviction after 12h.
	tr.recordReads("ag-1", "s-ttl", "ds-1", "", []string{"old.md"})
	now = now.Add(turnReadSessionTTL + time.Minute)
	if !tr.consumeSession("ag-1", "s-ttl", "ds-1").Empty() {
		t.Fatal("expected expired session reads to be pruned")
	}

	// Concurrent access under -race.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			sid := fmt.Sprintf("s-%d", id)
			tr.recordReads("ag-1", sid, "ds-1", "", []string{"AGENTS.md"})
			tr.recordError("ag-1", sid, "ds-1", "")
			tr.recordReads("ag-1", sid, "ds-1", "", []string{"CONTEXT.md"})
			_ = tr.consumeSession("ag-1", sid, "ds-1")
		}(i)
	}
	wg.Wait()
}
