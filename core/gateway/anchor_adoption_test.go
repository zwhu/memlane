package gateway

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/hooks"
)

func seedAdoptionMemory(t *testing.T, store *domain.Store, id, anchors string) {
	t.Helper()
	_, err := store.Writer().ExecContext(t.Context(), `INSERT INTO memories(id,dataset_id,kind,title,content,content_hash,lifecycle_state,code_anchors_json,created_at,updated_at)
		VALUES(?,'ds','memory',?,'','hash','active',?,'','')`, id, id, anchors)
	must(t, err)
}

func adoptionCount(t *testing.T, store *domain.Store, id string) domain.RecallDocCount {
	t.Helper()
	count, err := store.GetRecallDocCount(t.Context(), "ds", id)
	must(t, err)
	return count
}

func wantAdoption(t *testing.T, store *domain.Store, id string, sessions, reads, edits int) {
	t.Helper()
	if got := adoptionCount(t, store, id); got.AdoptedSessions != sessions || got.AdoptedReads != reads || got.AdoptedEdits != edits {
		t.Fatalf("%s adoption = sessions %d reads %d edits %d (last %q), want %d/%d/%d",
			id, got.AdoptedSessions, got.AdoptedReads, got.AdoptedEdits, got.LastAdoptedAt, sessions, reads, edits)
	}
}

func adoptionRecall(t *testing.T, s *Server, fake *fakeEngine, session string, hits ...engine.SearchHit) {
	t.Helper()
	fake.mu.Lock()
	fake.hits = hits
	fake.mu.Unlock()
	out := agentRequest(t, s, "/recall", fmt.Sprintf(`{"query":"ingest hooks","project_id":"p","channel":"explicit","session_id":%q}`, session), 200)
	if len(out["hits"].([]any)) != len(hits) {
		t.Fatalf("recall hits = %v", out)
	}
}

func adoptionTrace(t *testing.T, s *Server, session, tool, params string, want int) map[string]any {
	t.Helper()
	return agentRequest(t, s, "/ingest", fmt.Sprintf(`{"project_id":"p","session_id":%q,"kind":"capture_trace",
		"content":{"origin_function":%q,"status":"success","method_params":%s}}`, session, tool, params), want)
}

func adoptionQATurn(t *testing.T, s *Server, session string, n int) {
	t.Helper()
	agentRequest(t, s, "/ingest", fmt.Sprintf(`{"project_id":"p","session_id":%q,"kind":"capture_qa",
		"content":{"question":"turn %d question","answer":"turn %d answer"}}`, session, n, n), 202)
}

func TestAnchorAdoptionGatewayFlow(t *testing.T) {
	s, store, fake := testServer(t, nil)
	grantTestProject(t, s, domain.AccessMaintain)
	enableToolEvidence(t, store)
	project, err := store.GetProject(t.Context(), "p")
	must(t, err)
	root := project.Aliases[0]
	seedAdoptionMemory(t, store, "m-text", "[]")
	seedAdoptionMemory(t, store, "m-bound", `[{"path":"internal/bound/anchor.go","blob_sha":"`+strings.Repeat("a", 40)+`"}]`)
	textHit := engine.SearchHit{DatasetID: "ds", DocumentID: "m-text", Title: "Ingest gate", Snippet: "Edit `core/gateway/hooks.go:120` before the skip policy."}
	boundHit := engine.SearchHit{DatasetID: "ds", DocumentID: "m-bound", Title: "Bound anchor", Snippet: "no path in text"}
	rawHit := engine.SearchHit{DatasetID: "ds", DocumentID: "rawqa:entry", Snippet: "core/gateway/hooks.go"}

	// Session 1: a codex read_file is dropped by LowSignalAutoTrace, yet it
	// still credits read adoption for the text-anchored memory only.
	adoptionRecall(t, s, fake, "s1", textHit, boundHit, rawHit)
	checkTraceSkip(t, s, `{"project_id":"p","session_id":"s1","kind":"capture_trace",
		"content":{"origin_function":"read_file","status":"success","params":{"path":"core/gateway/hooks.go"}}}`, traceSkipLowSignal)
	wantAdoption(t, store, "m-text", 1, 1, 0)
	wantAdoption(t, store, "m-bound", 0, 0, 0)
	if got := adoptionCount(t, store, "m-text"); got.LastAdoptedAt == "" || got.TotalHits != 1 {
		t.Fatalf("read adoption metadata: %+v", got)
	}
	// Repeated read: no-op. Absolute edit under the project alias upgrades the
	// same session to edit-adopted without a second session credit.
	checkTraceSkip(t, s, `{"project_id":"p","session_id":"s1","kind":"capture_trace",
		"content":{"origin_function":"read_file","status":"success","params":{"path":"core/gateway/hooks.go"}}}`, traceSkipLowSignal)
	adoptionTrace(t, s, "s1", "replace_file_content", fmt.Sprintf(`{"TargetFile":%q}`, filepath.Join(root, "core", "gateway", "hooks.go")), 202)
	wantAdoption(t, store, "m-text", 1, 1, 1)
	rev := adoptionCount(t, store, "m-text").Rev
	adoptionTrace(t, s, "s1", "replace_file_content", fmt.Sprintf(`{"TargetFile":%q,"Instruction":"second edit"}`, filepath.Join(root, "core", "gateway", "hooks.go")), 202)
	if got := adoptionCount(t, store, "m-text"); got.Rev != rev || got.AdoptedEdits != 1 {
		t.Fatalf("further touches must not write: %+v (rev %d)", got, rev)
	}
	// The bound code_anchors_json path is tracked too; a failed read never credits.
	adoptionTrace(t, s, "s1", "read_file", `{"path":"internal/bound/missing.go"}`, 200)
	agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"s1","kind":"capture_trace",
		"content":{"origin_function":"read_file","status":"error","params":{"path":"internal/bound/anchor.go"}}}`, 202)
	wantAdoption(t, store, "m-bound", 0, 0, 0)
	adoptionTrace(t, s, "s1", "Bash", `{"command":"cat internal/bound/anchor.go"}`, 200)
	wantAdoption(t, store, "m-bound", 1, 1, 0)

	// Session 2: an apply_patch edit first counts a new session and an edit.
	adoptionRecall(t, s, fake, "s2", textHit)
	adoptionTrace(t, s, "s2", "apply_patch", `{"input":"*** Begin Patch\n*** Update File: core/gateway/hooks.go\n@@\n-a\n+b\n*** End Patch"}`, 202)
	wantAdoption(t, store, "m-text", 2, 1, 2)
	// A read after an edit in the same session is a no-op.
	adoptionTrace(t, s, "s2", "read_file", `{"path":"core/gateway/hooks.go"}`, 200)
	wantAdoption(t, store, "m-text", 2, 1, 2)
	// Another agent session and an unrelated path never touch the counters.
	adoptionTrace(t, s, "s-unrecalled", "read_file", `{"path":"core/gateway/hooks.go"}`, 200)
	adoptionRecall(t, s, fake, "s-other", textHit)
	adoptionTrace(t, s, "s-other", "read_file", `{"path":"core/gateway/server.go"}`, 200)
	adoptionTrace(t, s, "s-other", "read_file", `{"path":"hooks.go"}`, 200)
	wantAdoption(t, store, "m-text", 2, 1, 2)
}

func TestAnchorAdoptionWindowTurnBudgetAndSessionEnd(t *testing.T) {
	s, store, fake := testServer(t, nil)
	grantTestProject(t, s, domain.AccessMaintain)
	enableToolEvidence(t, store)
	seedAdoptionMemory(t, store, "m-expire", "[]")
	seedAdoptionMemory(t, store, "m-keep", "[]")
	seedAdoptionMemory(t, store, "m-end", "[]")
	hit := func(id string) engine.SearchHit {
		return engine.SearchHit{DatasetID: "ds", DocumentID: id, Snippet: "see pkg/" + id + "/main.go"}
	}

	// Control: after exactly adoptionTurnBudget QA turns (plus skipped/deduped
	// retries that must not consume budget) the window is still open.
	fake.mu.Lock()
	fake.hits = []engine.SearchHit{hit("m-keep")}
	fake.mu.Unlock()
	agentRequest(t, s, "/recall", `{"query":"ingest hooks","project_id":"p","channel":"explicit","session_id":"keep","turn_id":"t-keep"}`, 200)
	for i := range adoptionTurnBudget - 1 {
		adoptionQATurn(t, s, "keep", i)
	}
	const lastTurn = `{"project_id":"p","session_id":"keep","idempotency_key":"keep-last","kind":"capture_qa","content":{"question":"last turn question","answer":"last turn answer"}}`
	agentRequest(t, s, "/ingest", lastTurn, 202)
	// Missing-question skip and idempotent retry must not burn extra turns.
	if got := agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"keep","turn_id":"t-other","kind":"capture_qa","content":{"answer":"orphan answer"}}`, 200); got["status"] != "skipped_missing_question" {
		t.Fatalf("missing question = %v", got)
	}
	if got := agentRequest(t, s, "/ingest", lastTurn, 200); got["deduplicated"] != true {
		t.Fatalf("deduplicated QA = %v", got)
	}
	adoptionTrace(t, s, "keep", "read_file", `{"path":"pkg/m-keep/main.go"}`, 200)
	wantAdoption(t, store, "m-keep", 1, 1, 0)

	// More than adoptionTurnBudget turns without touching the file closes it.
	adoptionRecall(t, s, fake, "expire", hit("m-expire"))
	for i := range adoptionTurnBudget + 1 {
		adoptionQATurn(t, s, "expire", i)
	}
	adoptionTrace(t, s, "expire", "read_file", `{"path":"pkg/m-expire/main.go"}`, 200)
	wantAdoption(t, store, "m-expire", 0, 0, 0)
	// A fresh recall in the same session reopens the window.
	adoptionRecall(t, s, fake, "expire", hit("m-expire"))
	adoptionTrace(t, s, "expire", "read_file", `{"path":"pkg/m-expire/main.go"}`, 200)
	wantAdoption(t, store, "m-expire", 1, 1, 0)

	// /session-end clears the window.
	adoptionRecall(t, s, fake, "end", hit("m-end"))
	agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"end"}`, 202)
	adoptionTrace(t, s, "end", "read_file", `{"path":"pkg/m-end/main.go"}`, 200)
	wantAdoption(t, store, "m-end", 0, 0, 0)
}

func TestAnchorAdoptionTrackerIdempotencyAndBounds(t *testing.T) {
	now := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	tr := anchorAdoptionTracker{now: func() time.Time { return now }}
	tr.register("a", "s", "ds", map[string][]string{"m": {"core/x.go"}})
	credits := func(paths []string, edit bool) []domain.AnchorAdoptionInput {
		return tr.observe("a", "s", "ds", paths, edit)
	}
	if got := credits([]string{"core/x.go"}, false); len(got) != 1 || !got[0].AddSession || !got[0].AddRead || got[0].AddEdit {
		t.Fatalf("first read: %+v", got)
	}
	if got := credits([]string{"core/x.go"}, false); len(got) != 0 {
		t.Fatalf("second read: %+v", got)
	}
	if got := credits([]string{"core/x.go"}, true); len(got) != 1 || got[0].AddSession || got[0].AddRead || !got[0].AddEdit {
		t.Fatalf("edit upgrade: %+v", got)
	}
	if got := credits([]string{"core/x.go"}, true); len(got) != 0 {
		t.Fatalf("second edit: %+v", got)
	}
	// Re-registration keeps per-session credit state.
	tr.register("a", "s", "ds", map[string][]string{"m": {"core/x.go"}})
	if got := credits([]string{"core/x.go"}, false); len(got) != 0 {
		t.Fatalf("re-registered read: %+v", got)
	}
	// TTL expiry.
	now = now.Add(adoptionSessionTTL + time.Second)
	if tr.active("a", "s", "ds") {
		t.Fatal("session survived TTL")
	}
	// LRU bound.
	for i := range maxAdoptionSessions + 10 {
		tr.register("a", fmt.Sprint("s", i), "ds", map[string][]string{"m": {"core/x.go"}})
	}
	if len(tr.sessions) != maxAdoptionSessions || len(tr.order) != maxAdoptionSessions || tr.active("a", "s0", "ds") || !tr.active("a", fmt.Sprint("s", maxAdoptionSessions+9), "ds") {
		t.Fatalf("tracker bound: %d sessions %d order", len(tr.sessions), len(tr.order))
	}
	// Empty or invalid-only registrations never allocate a session or evict the
	// oldest active session (s10 after s0..s9 were evicted above).
	tr.register("a", "empty", "ds", map[string][]string{"m": nil})
	tr.register("a", "empty-invalid", "ds", map[string][]string{"m": {"", "../escape.go"}})
	if _, exists := tr.sessions[makeFirstRecallKey("a", "empty", "ds")]; exists {
		t.Fatal("empty registration allocated a session entry")
	}
	if _, exists := tr.sessions[makeFirstRecallKey("a", "empty-invalid", "ds")]; exists {
		t.Fatal("invalid-only registration allocated a session entry")
	}
	if !tr.active("a", "s10", "ds") || len(tr.sessions) != maxAdoptionSessions || len(tr.order) != maxAdoptionSessions {
		t.Fatalf("empty registration evicted active session s10: active=%t sessions=%d order=%d",
			tr.active("a", "s10", "ds"), len(tr.sessions), len(tr.order))
	}
}

func TestAnchorAdoptionPathExtraction(t *testing.T) {
	root := filepath.Join(t.TempDir(), "repo")
	aliases := []string{root}
	for _, tc := range []struct {
		name    string
		fields  map[string]any
		command hooks.TraceCommand
		paths   []string
		edit    bool
	}{
		{"antigravityView", map[string]any{"origin_function": "view_file", "method_params": map[string]any{"AbsolutePath": filepath.Join(root, "core", "a.go")}}, hooks.TraceCommand{}, []string{"core/a.go"}, false},
		{"claudeRead", map[string]any{"tool_name": "Read", "tool_input": map[string]any{"file_path": "./core/b.go:12"}}, hooks.TraceCommand{}, []string{"core/b.go"}, false},
		{"claudeEdit", map[string]any{"tool_name": "Edit", "tool_input": map[string]any{"file_path": filepath.Join(root, "c.go")}}, hooks.TraceCommand{}, []string{"c.go"}, true},
		{"mcpWrite", map[string]any{"origin_function": "functions.mcp__fs__write_file", "arguments": `{"path":"d/e.go"}`}, hooks.TraceCommand{}, []string{"d/e.go"}, true},
		{"outsideAlias", map[string]any{"origin_function": "read_file", "params": map[string]any{"path": "/etc/passwd"}}, hooks.TraceCommand{}, nil, false},
		{"parentEscape", map[string]any{"origin_function": "read_file", "params": map[string]any{"path": "../secret.go"}}, hooks.TraceCommand{}, nil, false},
		{"shell", map[string]any{"origin_function": "Bash"}, hooks.TraceCommand{Text: "sed -n 1,20p core/f.go | head > out"}, []string{"core/f.go"}, false},
		{"ambiguousShell", map[string]any{"origin_function": "Bash"}, hooks.TraceCommand{Text: "cat core/f.go", Ambiguous: true}, nil, false},
		{"shellPatch", map[string]any{"origin_function": "exec_command"}, hooks.TraceCommand{Text: "apply_patch <<'EOF'\n*** Begin Patch\n*** Add File: g/h.go\n*** End Patch\nEOF"}, []string{"g/h.go"}, true},
		{"pathList", map[string]any{"origin_function": "read_many", "params": map[string]any{"paths": []any{"x/y.go", 3, "x/z.md"}}}, hooks.TraceCommand{}, []string{"x/y.go", "x/z.md"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paths, edit := adoptionTouchedPaths(tc.fields, tc.command, aliases)
			slices.Sort(paths)
			if !slices.Equal(paths, tc.paths) || edit != tc.edit {
				t.Fatalf("paths=%v edit=%t, want %v %t", paths, edit, tc.paths, tc.edit)
			}
		})
	}
	for _, tc := range []struct {
		anchor, touched string
		want            bool
	}{
		{"core/a.go", "core/a.go", true},
		{"repo/core/a.go", "core/a.go", true},
		{"core/a.go", "sub/core/a.go", true},
		{"core/a.go", "a.go", false},
		{"a.go", "core/a.go", false},
		{"core/a.go", "xcore/a.go", false},
	} {
		if got := anchorPathMatches(tc.anchor, tc.touched); got != tc.want {
			t.Errorf("anchorPathMatches(%q,%q)=%t", tc.anchor, tc.touched, got)
		}
	}
	if got := anchorPathTokens("Use `core/gateway/hooks.go:12-20`, (README.md), and go.mod; ignore 0.75, v1.2, s.store, /abs/x.go or ../up.go", nil); !slices.Equal(got, []string{"core/gateway/hooks.go", "README.md", "go.mod"}) {
		t.Fatalf("anchor tokens = %v", got)
	}
	for _, failed := range []map[string]any{
		{"status": "error"}, {"status": "failed"}, {"event": "PostToolUseFailure"}, {"result": map[string]any{"isError": true}},
	} {
		if !adoptionTraceFailed(failed) {
			t.Errorf("failure not detected: %v", failed)
		}
	}
	if adoptionTraceFailed(map[string]any{"status": "success"}) || adoptionTraceFailed(map[string]any{"status": "unknown"}) {
		t.Fatal("successful trace treated as failure")
	}
}

func TestAnchorAdoptionAntigravityReadFileCrossSlice(t *testing.T) {
	s, store, fake := testServer(t, nil)
	grantTestProject(t, s, domain.AccessMaintain)
	enableToolEvidence(t, store)
	agent, err := store.GetAgent(t.Context(), "agent")
	must(t, err)
	agent.Kind = hooks.HostAntigravity
	must(t, store.UpsertAgent(t.Context(), agent))
	project, err := store.GetProject(t.Context(), "p")
	must(t, err)
	root := project.Aliases[0]

	seedAdoptionMemory(t, store, "m-agy", `[{"path":"core/gateway/hooks.go","blob_sha":"`+strings.Repeat("b", 40)+`"}]`)
	adoptionRecall(t, s, fake, "agy-s1", engine.SearchHit{
		DatasetID:  "ds",
		DocumentID: "m-agy",
		Title:      "Antigravity anchor",
		Snippet:    "no inline path",
	})

	readBody := fmt.Sprintf(`{"project_id":"p","session_id":"agy-s1","kind":"capture_trace",
		"content":{"origin_function":"read_file","status":"success","method_params":{"Path":%q,"StartLine":1,"EndLine":80,"ByteOffset":0}}}`,
		filepath.Join(root, "core", "gateway", "hooks.go"))
	checkTraceSkip(t, s, readBody, traceSkipLowSignal)
	wantAdoption(t, store, "m-agy", 1, 1, 0)
	if got := adoptionCount(t, store, "m-agy"); got.LastAdoptedAt == "" || got.TotalHits != 1 {
		t.Fatalf("antigravity read adoption metadata: %+v", got)
	}

	// Mutating Antigravity edit_file on the same anchored file is NOT skipped
	// and upgrades the same session to edit-adopted without double-counting sessions.
	editBody := fmt.Sprintf(`{"project_id":"p","session_id":"agy-s1","kind":"capture_trace",
		"content":{"origin_function":"edit_file","status":"success","method_params":{"Path":%q,"Target":"a","Replacement":"b"}}}`,
		filepath.Join(root, "core", "gateway", "hooks.go"))
	agentRequest(t, s, "/ingest", editBody, 202)
	wantAdoption(t, store, "m-agy", 1, 1, 1)
}

func TestAdoptionRelPathCanonicalizesSymlinks(t *testing.T) {
	base := t.TempDir()
	realRoot := filepath.Join(base, "real-repo")
	must(t, os.MkdirAll(filepath.Join(realRoot, "core", "gateway"), 0o700))
	symRoot := filepath.Join(base, "link-repo")
	must(t, os.Symlink(realRoot, symRoot))

	canonRoot := domain.CanonicalWorkspacePath(realRoot)
	got := adoptionRelPath(filepath.Join(symRoot, "core", "gateway", "hooks.go"), []string{canonRoot})
	if got != "core/gateway/hooks.go" {
		t.Fatalf("adoptionRelPath via symlink = %q, want %q", got, "core/gateway/hooks.go")
	}
}

func TestAnchorAdoptionFullContentRegistrationAndRecallsEndpoint(t *testing.T) {
	s, store, fake := testServer(t, nil)
	grantTestProject(t, s, domain.AccessMaintain)
	enableToolEvidence(t, store)
	project, err := store.GetProject(t.Context(), "p")
	must(t, err)
	root := project.Aliases[0]

	// Seed 3 memories:
	// 1. Project memory whose file path only appears in full content tail (Snippet omits it).
	// 2. Pure conceptual project memory (no path in title/content/anchors).
	// 3. Common memory that mentions a path (must still report has_file_anchors=false).
	_, err = store.Writer().ExecContext(t.Context(), `INSERT INTO memories(id,dataset_id,kind,title,content,content_hash,code_anchors_json,lifecycle_state,meta_json,created_at,updated_at)
		VALUES
		('m-tail','ds','memory','Tail path memory','Leading summary without paths.\n...\nSee core/gateway/tail_anchor.go for details.','h1','[]','active','{}','',''),
		('m-concept','ds','memory','Pure concept','Always prefer simple explicit error handling.','h2','[]','active','{}','',''),
		('m-common','common','common','Common note','Mentions core/gateway/tail_anchor.go in common memory.','h3','[]','active','{}','','')`)
	must(t, err)

	// Recall m-tail with a truncated Snippet that does NOT contain the path.
	adoptionRecall(t, s, fake, "sess-tail", engine.SearchHit{
		DatasetID:  "ds",
		DocumentID: "m-tail",
		Title:      "Tail path memory",
		Snippet:    "Leading summary without paths.",
	})

	// Verify recall_event recorded session_id and project scope_id.
	var scopeID, sid string
	must(t, store.Reader().QueryRowContext(t.Context(), `SELECT scope_id,coalesce(json_extract(payload_json,'$.session_id'),'')
		FROM ops_records WHERE kind='recall_event' AND subject_id='agent' ORDER BY created_at DESC LIMIT 1`).Scan(&scopeID, &sid))
	if scopeID != "ds" || sid != "sess-tail" {
		t.Fatalf("recall_event scope/session = (%q,%q), want (ds,sess-tail)", scopeID, sid)
	}

	// Reading the tail-anchored file credits adoption in both memories.meta_json and recall_event payload_json.
	readBody := fmt.Sprintf(`{"project_id":"p","session_id":"sess-tail","kind":"capture_trace",
		"content":{"origin_function":"read_file","status":"success","method_params":{"Path":%q}}}`,
		filepath.Join(root, "core", "gateway", "tail_anchor.go"))
	checkTraceSkip(t, s, readBody, traceSkipLowSignal)
	wantAdoption(t, store, "m-tail", 1, 1, 0)

	var readsJSON string
	must(t, store.Reader().QueryRowContext(t.Context(), `SELECT coalesce(json_extract(payload_json,'$.adopted_reads'),'')
		FROM ops_records WHERE kind='recall_event' AND subject_id='agent' ORDER BY created_at DESC LIMIT 1`).Scan(&readsJSON))
	if readsJSON != `["m-tail"]` {
		t.Fatalf("recall_event adopted_reads = %q, want [\"m-tail\"]", readsJSON)
	}

	// Query GET /api/knowledge/recalls for each memory and verify has_file_anchors + counts.
	queryRecall := func(ds, doc string) map[string]any {
		t.Helper()
		req := httptest.NewRequest("GET", "/api/knowledge/recalls?dataset_id="+ds+"&document_id="+doc, nil)
		req.Header.Set("Authorization", "Bearer "+s.cfg.ManagementToken)
		rec := recordTestRequest(s.Handler(), req)
		if rec.Code != 200 {
			t.Fatalf("GET /api/knowledge/recalls (%s/%s) status %d: %s", ds, doc, rec.Code, rec.Body.String())
		}
		var out map[string]any
		must(t, json.Unmarshal(rec.Body.Bytes(), &out))
		return out
	}
	tailResp := queryRecall("ds", "m-tail")
	if tailResp["has_file_anchors"] != true || tailResp["count"] != float64(1) || tailResp["explicit_count"] != float64(1) || tailResp["adopted_sessions"] != float64(1) || tailResp["adopted_reads"] != float64(1) {
		t.Fatalf("m-tail /api/knowledge/recalls = %+v", tailResp)
	}
	conceptResp := queryRecall("ds", "m-concept")
	if conceptResp["has_file_anchors"] != false {
		t.Fatalf("m-concept has_file_anchors = %v, want false", conceptResp["has_file_anchors"])
	}
	commonResp := queryRecall("common", "m-common")
	if commonResp["has_file_anchors"] != false {
		t.Fatalf("m-common has_file_anchors = %v, want false", commonResp["has_file_anchors"])
	}
}

func TestLoadSessionRecallsQueryPlanUsesIdentityIndex(t *testing.T) {
	_, store, _ := testServer(t, nil)
	rows, err := store.Reader().QueryContext(t.Context(), `EXPLAIN QUERY PLAN
		SELECT id,payload_json,created_at FROM ops_records
		WHERE kind='recall_event' AND scope_id=?1 AND subject_id=?2 AND ref_id<>''
		AND json_extract(payload_json,'$.session_id')=?3
		UNION ALL
		SELECT id,payload_json,created_at FROM ops_records
		WHERE kind='recall_event' AND scope_id='' AND subject_id=?2 AND ref_id<>''
		AND json_extract(payload_json,'$.session_id')=?3`, "ds", "agent", "sess-1")
	must(t, err)
	defer rows.Close()
	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		must(t, rows.Scan(&id, &parent, &notused, &detail))
		details = append(details, detail)
	}
	must(t, rows.Err())
	joined := strings.Join(details, "\n")
	if strings.Count(joined, "idx_ops_records_identity") < 2 {
		t.Fatalf("expected both UNION ALL branches to use idx_ops_records_identity, got:\n%s", joined)
	}
	if strings.Contains(joined, "TEMP B-TREE") {
		t.Fatalf("unexpected TEMP B-TREE in loadSessionRecalls plan:\n%s", joined)
	}
}
