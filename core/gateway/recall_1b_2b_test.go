package gateway

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/zwhu/memlane/core/engine"
)

func TestFormatRecentArchiveBudgetAndOversizedLatestTurn(t *testing.T) {
	// Oversized single latest turn (i = 0) must be truncated with suffix, never empty.
	oversized := []archivedSessionQA{
		{
			EntryID: "e-big",
			QA: engine.SessionQA{
				Question: strings.Repeat("问", 1200),
				Answer:   strings.Repeat("答", 3000),
			},
		},
	}
	out := formatRecentArchiveWithBudget(oversized, 600)
	if out == "" {
		t.Fatal("oversized latest turn must not return empty string")
	}
	if utf8.RuneCountInString(out) > 600 {
		t.Fatalf("oversized latest turn exceeded budget: %d > 600", utf8.RuneCountInString(out))
	}
	if !strings.Contains(out, "… [truncated]") {
		t.Fatalf("expected truncation suffix, got %q", out)
	}

	// Multi-turn exceeding budget keeps newest turns and renders chronologically (old -> new).
	multi := []archivedSessionQA{
		{EntryID: "e-3", QA: engine.SessionQA{Question: "TURN_NEWEST", Answer: strings.Repeat("c", 700)}},
		{EntryID: "e-2", QA: engine.SessionQA{Question: "TURN_MIDDLE", Answer: strings.Repeat("b", 700)}},
		{EntryID: "e-1", QA: engine.SessionQA{Question: "TURN_OLDEST", Answer: strings.Repeat("a", 700)}},
	}
	outMulti := formatRecentArchiveWithBudget(multi, 1600)
	if !strings.Contains(outMulti, "TURN_NEWEST") || !strings.Contains(outMulti, "TURN_MIDDLE") {
		t.Fatalf("expected newest two turns, got:\n%s", outMulti)
	}
	if strings.Contains(outMulti, "TURN_OLDEST") {
		t.Fatalf("oldest turn should be dropped by budget:\n%s", outMulti)
	}
	if strings.Index(outMulti, "TURN_MIDDLE") > strings.Index(outMulti, "TURN_NEWEST") {
		t.Fatalf("turns should be rendered oldest-to-newest:\n%s", outMulti)
	}
}

func TestOrdinaryHookRecallCapFiveAndIsolatedFromCompactRestore(t *testing.T) {
	s, _, fake := testServer(t, nil)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	for i := 1; i <= 8; i++ {
		fake.hits = append(fake.hits, engine.SearchHit{
			DatasetID:  "ds",
			DocumentID: fmt.Sprintf("mem-%d", i),
			Title:      fmt.Sprintf("Memory %d", i),
			Snippet:    fmt.Sprintf("Distilled conclusion %d", i),
			Score:      float64(i) * 0.05,
			Metadata:   map[string]any{"kind": "knowledge", "lesson_type": "convention"},
		})
	}

	// Ordinary hook requesting limit=10 & include_session_context=true is clamped to 5, kind=distilled, StrictHookRelevance=true.
	out := agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"sess-cap","query":"convention","channel":"automatic","limit":10,"include_session_context":true}`, 200)
	hits := out["hits"].([]any)
	if len(hits) != 5 {
		t.Fatalf("ordinary hook hits = %d, want 5", len(hits))
	}
	lastReq := fake.search[len(fake.search)-1]
	if lastReq.Limit != 5 || lastReq.Filters.Kind != "distilled" || !lastReq.Filters.StrictHookRelevance || lastReq.Filters.IncludeSessionContext {
		t.Fatalf("unexpected ordinary hook engine request: %+v", lastReq)
	}

	// compact_restore is isolated from the 5-hit cap and StrictHookRelevance.
	compact := agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"sess-cap","query":"convention","channel":"automatic","purpose":"compact_restore","limit":8,"include_session_context":true}`, 200)
	if len(compact["hits"].([]any)) != 8 {
		t.Fatalf("compact_restore hits = %d, want 8", len(compact["hits"].([]any)))
	}
	compactReq := fake.search[len(fake.search)-1]
	if compactReq.Limit != 8 || compactReq.Filters.Kind == "distilled" || compactReq.Filters.StrictHookRelevance {
		t.Fatalf("compact_restore should not inherit ordinary hook narrowing: %+v", compactReq)
	}
}
