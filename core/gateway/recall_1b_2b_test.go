package gateway

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/zwhu/memlane/core/engine"
)

func TestCompactRestoreDeduplicatesCurrentSessionRawAndFollowupZeroHitEmpty(t *testing.T) {
	ctx := context.Background()
	s, store, fake := testServer(t, nil)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	fake.hits = []engine.SearchHit{
		{DatasetID: "ds", DocumentID: "rawqa:e-1", Title: "QA 1", Snippet: "ALPHA_TOKEN_901", Score: 0.1, Metadata: map[string]any{"kind": "raw_doc", "session_id": "sess-1"}},
		{DatasetID: "ds", DocumentID: "rawqa:e-2", Title: "QA 2", Snippet: "BETA_TOKEN_902", Score: 0.2, Metadata: map[string]any{"kind": "raw_doc", "session_id": "sess-1"}},
		{DatasetID: "ds", DocumentID: "doc-distilled-cur", Title: "Current Distilled", Snippet: "Current session lesson retained", Score: 0.3, Metadata: map[string]any{"kind": "knowledge", "lesson_type": "state", "session_id": "sess-1"}},
		{DatasetID: "ds", DocumentID: "doc-cross-session", Title: "Cross Session", Snippet: "Previous session lesson", Score: 0.4, Metadata: map[string]any{"kind": "knowledge", "lesson_type": "convention", "session_id": "sess-old"}},
	}

	// Seed 2 available capture_qa rows + 1 auxiliary row in capture_work_messages.
	for i, row := range []struct {
		id, q, a, aux string
	}{
		{"e-1", "Question ALPHA_TOKEN_901", "Answer ALPHA_TOKEN_901", ""},
		{"e-2", "Question BETA_TOKEN_902", "Answer BETA_TOKEN_902", ""},
		{"e-aux", "Auxiliary prompt", "Auxiliary answer", "codex_title"},
	} {
		_, err := store.DB().ExecContext(ctx, `INSERT INTO conversation(message_row_id,id,project_id,dataset_id,agent_id,session_id,user_id,message_id,kind,payload_json,attempts,archive_state,archive_auxiliary_kind,event_at,updated_at)
			VALUES(?,?,?,?,?,?,?,?,?,'{"content":{"question":"`+row.q+`","answer":"`+row.a+`"}}',1,'available',?,?,?)`,
			81000+i, row.id, "p", "ds", "agent", "sess-1", "agent", "m-"+row.id, "capture_qa", row.aux, fmt.Sprintf("2026-12-03T10:0%d:00Z", i), "")
		must(t, err)
	}

	// Also seed a legacy/archive_only row with NULL entry_id to verify COALESCE scan safety.
	_, err := store.DB().ExecContext(ctx, `INSERT INTO conversation(message_row_id,id,entry_id,project_id,dataset_id,agent_id,session_id,user_id,message_id,kind,payload_json,attempts,archive_state,archive_auxiliary_kind,event_at,updated_at)
		VALUES(81099,'e-null-entry',NULL,'p','ds','agent','sess-1','agent','m-null-entry','capture_qa','{"content":{"question":"Question NULL_ENTRY_OK","answer":"Answer NULL_ENTRY_OK"}}',1,'available','','2026-12-03T10:09:00Z','')`)
	must(t, err)

	// 1. compact_restore: rawqa:e-1 / rawqa:e-2 suppressed from hits & recall_hits; distilled + cross-session retained; auxiliary excluded.
	compact := agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"sess-1","query":"ALPHA_TOKEN_901 BETA_TOKEN_902","purpose":"compact_restore","include_session_context":true}`, 200)
	rawHits := compact["hits"].([]any)
	if len(rawHits) != 2 {
		t.Fatalf("compact_restore hits = %+v, want 2 (distilled + cross-session)", rawHits)
	}
	for _, h := range rawHits {
		docID := h.(map[string]any)["document_id"].(string)
		if strings.HasPrefix(docID, "rawqa:") {
			t.Fatalf("compact_restore leaked duplicate rawqa hit %q", docID)
		}
	}
	ctxText := compact["context"].(string)
	if !strings.Contains(ctxText, "Recent session history") {
		t.Fatalf("compact_restore missing Recent session history:\n%s", ctxText)
	}
	if strings.Count(ctxText, "Question ALPHA_TOKEN_901") != 1 || strings.Count(ctxText, "Question BETA_TOKEN_902") != 1 || strings.Count(ctxText, "Question NULL_ENTRY_OK") != 1 {
		t.Fatalf("compact_restore duplicated or missed QA in context:\n%s", ctxText)
	}
	if strings.Contains(ctxText, "Auxiliary prompt") {
		t.Fatalf("compact_restore included auxiliary archive:\n%s", ctxText)
	}
	var rawRecallHits int
	must(t, store.DB().QueryRowContext(ctx, `SELECT count(*) FROM recall_hits WHERE document_id LIKE 'rawqa:%'`).Scan(&rawRecallHits))
	if rawRecallHits != 0 {
		t.Fatalf("suppressed rawqa hits should not be recorded in recall_hits, got %d", rawRecallHits)
	}

	// 2. Follow-up ordinary UserPromptSubmit with 0 hits (both false and legacy true include_session_context) -> empty context!
	fake.hits = nil
	for _, includeFlag := range []bool{false, true} {
		next := agentRequest(t, s, "/recall", fmt.Sprintf(`{"project_id":"p","session_id":"sess-1","query":"unrelated zero hit","channel":"automatic","include_session_context":%t}`, includeFlag), 200)
		if gotCtx, _ := next["context"].(string); gotCtx != "" {
			t.Fatalf("ordinary hook (include_session_context=%t) with 0 hits returned non-empty context: %q", includeFlag, gotCtx)
		}
	}
}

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
