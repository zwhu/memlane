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
			QA: sessionQA{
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
		{EntryID: "e-3", QA: sessionQA{Question: "TURN_NEWEST", Answer: strings.Repeat("c", 700)}},
		{EntryID: "e-2", QA: sessionQA{Question: "TURN_MIDDLE", Answer: strings.Repeat("b", 700)}},
		{EntryID: "e-1", QA: sessionQA{Question: "TURN_OLDEST", Answer: strings.Repeat("a", 700)}},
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

func TestOrdinaryHookFirstEligibleTurnRecallLifecycle(t *testing.T) {
	s, _, fake := testServer(t, nil)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	for i := 1; i <= 8; i++ {
		fake.hits = append(fake.hits, engine.SearchHit{
			DatasetID: "ds", DocumentID: fmt.Sprintf("mem-%d", i), Title: fmt.Sprintf("Memory %d", i),
			Snippet: fmt.Sprintf("Distilled conclusion %d", i), Score: float64(i) * 0.05,
			Metadata: map[string]any{"kind": "knowledge", "lesson_type": "convention"},
		})
	}
	assertEmpty := func(name string, out map[string]any) {
		t.Helper()
		if hits, _ := out["hits"].([]any); len(hits) != 0 || out["context"] != "" ||
			out["degraded_to_chunks"] != false || out["partial"] != false || out["event_id"] != "" {
			t.Fatalf("%s should be an empty recall: %+v", name, out)
		}
	}

	// Turn 1: a bare greeting keeps the first-turn recall slot.
	assertEmpty("greeting", agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"sess-life","query":"你好","channel":"automatic","mode":"chunks","limit":5}`, 200))
	if len(fake.search) != 0 {
		t.Fatalf("greeting reached the engine: %+v", fake.search)
	}
	if last, ok := s.prompts.last("agent", "sess-life"); !ok || last.Prompt != "你好" {
		t.Fatalf("greeting prompt not recorded: %+v %v", last, ok)
	}

	// Turn 2: the first real prompt runs fast recall (<=5 distilled chunk hits).
	out := agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"sess-life","query":"convention","channel":"automatic","mode":"chunks","limit":5}`, 200)
	if hits := out["hits"].([]any); len(hits) != 5 || out["mode"] != "chunks" {
		t.Fatalf("first eligible recall = %+v", out)
	}
	if len(fake.search) != 1 || fake.search[0].Mode != engine.SearchModeChunks || fake.search[0].Filters.Kind != "distilled" {
		t.Fatalf("first eligible engine request = %+v", fake.search)
	}

	// Turn 3: follow-up short-circuits, yet its prompt is still recorded for Stop capture.
	assertEmpty("follow-up", agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"sess-life","query":"follow up question","channel":"automatic","mode":"chunks","limit":5}`, 200))
	if len(fake.search) != 1 {
		t.Fatalf("follow-up reached the engine: %+v", fake.search)
	}
	if last, ok := s.prompts.last("agent", "sess-life"); !ok || last.Prompt != "follow up question" {
		t.Fatalf("follow-up prompt not recorded: %+v %v", last, ok)
	}
	agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"sess-life","turn_id":"t3","kind":"capture_qa","content":{"question":"","answer":"done"}}`, 202)

	// Other sessions and stateless recall are unaffected.
	if hits := agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"sess-other","query":"convention","channel":"automatic","mode":"chunks"}`, 200)["hits"].([]any); len(hits) != 5 {
		t.Fatalf("other session hits = %d", len(hits))
	}
	for i := 0; i < 2; i++ {
		if hits := agentRequest(t, s, "/recall", `{"project_id":"p","query":"convention","channel":"automatic","mode":"chunks"}`, 200)["hits"].([]any); len(hits) != 5 {
			t.Fatalf("stateless hits = %d", len(hits))
		}
	}
	if hits := agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"sess-other","query":"convention","channel":"explicit","limit":8}`, 200)["hits"].([]any); len(hits) != 8 {
		t.Fatalf("explicit hits = %d", len(hits))
	}

	// Turn 4: compact_restore still recalls up to 8 hits plus the archived Turn 3 question.
	before := len(fake.search)
	compact := agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"sess-life","purpose":"compact_restore","channel":"automatic","mode":"hybrid","limit":8,"include_session_context":true}`, 200)
	if len(compact["hits"].([]any)) != 8 || len(fake.search) != before+1 || fake.search[before].Query != "follow up question" {
		t.Fatalf("compact_restore = %+v search=%+v", compact, fake.search[before:])
	}
	if ctxText := compact["context"].(string); !strings.Contains(ctxText, "Recent session history") || !strings.Contains(ctxText, "follow up question") {
		t.Fatalf("compact_restore context lacks archived turn: %q", ctxText)
	}

	// Session end releases the tracker so a reused session id gets a fresh slot.
	agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"sess-other","host":"codex"}`, 202)
	if s.firstRecall.has("agent", "sess-other") {
		t.Fatal("session-end kept the first-recall mark")
	}
}

func TestTrivialHookPrompt(t *testing.T) {
	for query, want := range map[string]bool{"你好": true, "好": true, "继续": true, "ok": false, "go": false, "怎么部署": false, "修复 bug": false, "A": false, "": true} {
		if got := trivialHookPrompt(query); got != want {
			t.Errorf("trivialHookPrompt(%q) = %v, want %v", query, got, want)
		}
	}
}
