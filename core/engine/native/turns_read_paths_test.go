package native

import (
	"fmt"
	"slices"
	"testing"

	"github.com/zwhu/memlane/core/engine"
)

func TestMergeQAEnrichmentPhrases(t *testing.T) {
	tracePhrases := []string{"core/domain/store.go", "sqlite busy error"}
	readPaths := []string{
		"core/domain/store.go",
		"docs/architecture/boundaries.md",
		"/etc/passwd",
		"../escape.md",
		"AGENTS.md",
	}
	got := mergeQAEnrichmentPhrases(tracePhrases, readPaths)
	want := []string{
		"core/domain/store.go",
		"sqlite busy error",
		"docs/architecture/boundaries.md",
		"AGENTS.md",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("mergeQAEnrichmentPhrases = %v, want %v", got, want)
	}

	// Verify maxQAEnrichmentPhrases cap is enforced.
	var many []string
	for i := 0; i < maxQAEnrichmentPhrases+10; i++ {
		many = append(many, fmt.Sprintf("docs/file_%d.md", i))
	}
	capped := mergeQAEnrichmentPhrases(nil, many)
	if len(capped) != maxQAEnrichmentPhrases {
		t.Fatalf("capped len = %d, want %d", len(capped), maxQAEnrichmentPhrases)
	}
}

func TestReadSessionEntriesCarriesMetaReadPathsIntoTurns(t *testing.T) {
	e, db := openV30Test(t, nil)
	ctx := t.Context()

	_, err := db.ExecContext(ctx, `INSERT INTO messages(
		entry_id,dataset_id,project_id,session_id,agent_id,user_id,kind,delivery_purpose,
		archive_state,capture_phase,extract_phase,payload_json,meta_json,event_at,updated_at
	) VALUES(
		'qa-1','d','d','s-1','ag-1','u-1','capture_qa','qa',
		'available','saved','queued',
		'{"question":"How do boundaries work?","answer":"See boundaries.md"}',
		'{"read_paths":["docs/architecture/boundaries.md","AGENTS.md"]}',
		'2026-12-15T00:00:00Z','2026-12-15T00:00:00Z'
	)`)
	must(t, err)

	entries, err := e.readSessionEntries(ctx, engine.ExtractRequest{
		Scope:      engine.Scope{DatasetID: "d", UserID: "u-1"},
		SessionIDs: []string{"s-1"},
	})
	must(t, err)
	if len(entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(entries))
	}
	wantPaths := []string{"docs/architecture/boundaries.md", "AGENTS.md"}
	if !slices.Equal(entries[0].MetaReadPaths, wantPaths) {
		t.Fatalf("entry.MetaReadPaths = %v, want %v", entries[0].MetaReadPaths, wantPaths)
	}

	turns := BuildTurns(entries)
	if len(turns) != 1 || !slices.Equal(turns[0].MetaReadPaths, wantPaths) {
		t.Fatalf("turn.MetaReadPaths = %v, want %v", turns[0].MetaReadPaths, wantPaths)
	}
	merged := mergeQAEnrichmentPhrases(extractTraceEnrichmentPhrases(turns[0].Traces), turns[0].MetaReadPaths)
	if !slices.Equal(merged, wantPaths) {
		t.Fatalf("merged qa enrichment = %v, want %v", merged, wantPaths)
	}
}
