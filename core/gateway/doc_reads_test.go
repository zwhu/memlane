package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/hooks"
)

func seedDocReadsTestEnv(t *testing.T, repoDir string) (*Server, *domain.Store) {
	t.Helper()
	store := openTestStore(t)
	ctx := t.Context()
	must(t, store.UpsertProject(ctx, domain.Project{
		ID:          "p-doc",
		Name:        "DocDemo",
		DatasetID:   "ds-doc",
		Aliases:     []string{repoDir},
		AutoCapture: true,
	}))
	must(t, store.ConnectAgent(ctx, domain.Agent{
		ID:          "ag-1",
		Name:        "Codex",
		Kind:        hooks.HostCodex,
		PrincipalID: "u-1",
	}))
	s := newTestGateway(t, Config{
		Store:           store,
		Engine:          newFakeEngine(),
		ManagementToken: testManagement,
		AgentTokens:     map[string]string{"ag-1": testAgent},
	})
	manage(t, s, http.MethodPut, "/api/projects/p-doc/acl/ag-1", `{"access":"maintain"}`, http.StatusOK)
	return s, store
}

func TestLiveTurnReadsDocReadsAPIFilterAndArchiveErase(t *testing.T) {
	repoDir := t.TempDir()
	must(t, os.MkdirAll(filepath.Join(repoDir, "docs", "architecture"), 0o755))
	must(t, os.MkdirAll(filepath.Join(repoDir, "docs", "process"), 0o755))
	must(t, os.WriteFile(filepath.Join(repoDir, "AGENTS.md"), []byte("# agents\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(repoDir, "docs", "architecture", "boundaries.md"), []byte("# boundaries\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(repoDir, "docs", "architecture", "unread.md"), []byte("# unread\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(repoDir, "docs", "process", "scratch.md"), []byte("# scratch\n"), 0o644))

	// Initialize a git repo so git ls-files path is exercised.
	gitRun := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	gitRun("init")
	gitRun("add", "AGENTS.md", "docs/architecture/boundaries.md", "docs/architecture/unread.md", "docs/process/scratch.md")

	s, store := seedDocReadsTestEnv(t, repoDir)

	// 1. Successful direct read trace (skipped as low-signal, still recorded in turnReads!).
	// Intentionally pass lowercase "agents.md" to verify APFS case folding against git's "AGENTS.md".
	agentRequest(t, s, "/ingest", fmt.Sprintf(`{
		"project_id":"p-doc","session_id":"sess-1","message_id":"t-read-1","kind":"capture_trace",
		"content":{"origin_function":"read_file","status":"success","method_params":{"path":%q}}
	}`, filepath.Join(repoDir, "agents.md")), http.StatusOK)

	// 2. Failed trace sets seenError=true for the turn (high-signal -> 202 Accepted).
	agentRequest(t, s, "/ingest", `{
		"project_id":"p-doc","session_id":"sess-1","message_id":"t-err-1","kind":"capture_trace",
		"content":{"origin_function":"bash","status":"error","error_message":"test failed","method_params":{"command":"go test ./..."}}
	}`, http.StatusAccepted)

	// 3. Post-error direct read trace using real top-level "workspace" (no "cwd" inside content).
	agentRequest(t, s, "/ingest", fmt.Sprintf(`{
		"project_id":"p-doc","workspace":%q,"session_id":"sess-1","message_id":"t-read-2","kind":"capture_trace",
		"content":{"origin_function":"bash","status":"success","method_params":{"command":"cat docs/architecture/boundaries.md"}}
	}`, repoDir), http.StatusOK)

	// 4. Close QA turn -> persists read_paths & post_error_read_paths.
	agentRequest(t, s, "/ingest", `{
		"project_id":"p-doc","session_id":"sess-1","message_id":"qa-1","kind":"capture_qa",
		"content":{"question":"How do boundaries work?","answer":"Follow boundaries.md"}
	}`, http.StatusAccepted)

	// 5. Deduplicated QA re-send with an additional buffered read -> atomically merges into existing row.
	agentRequest(t, s, "/ingest", fmt.Sprintf(`{
		"project_id":"p-doc","session_id":"sess-1","message_id":"t-read-dedup","kind":"capture_trace",
		"content":{"origin_function":"view_file","status":"success","method_params":{"AbsolutePath":%q}}
	}`, filepath.Join(repoDir, "docs", "process", "scratch.md")), http.StatusOK)
	agentRequest(t, s, "/ingest", `{
		"project_id":"p-doc","session_id":"sess-1","message_id":"qa-1","kind":"capture_qa",
		"content":{"question":"How do boundaries work?","answer":"Follow boundaries.md"}
	}`, http.StatusOK)

	// 6. Trailing read after last QA + /session-end -> merges into latest capture_qa with ZERO kind='session_end' rows!
	agentRequest(t, s, "/ingest", fmt.Sprintf(`{
		"project_id":"p-doc","session_id":"sess-1","message_id":"t-trailing","kind":"capture_trace",
		"content":{"origin_function":"read_file","status":"success","method_params":{"path":%q}}
	}`, filepath.Join(repoDir, "CONTEXT.md")), http.StatusOK)
	agentRequest(t, s, "/session-end", `{"project_id":"p-doc","session_id":"sess-1"}`, http.StatusAccepted)

	// Verify ZERO kind='session_end' rows were inserted.
	var sessionEndRows int
	must(t, store.Reader().QueryRowContext(t.Context(), `SELECT count(*) FROM messages WHERE kind='session_end'`).Scan(&sessionEndRows))
	if sessionEndRows != 0 {
		t.Fatalf("expected 0 kind='session_end' rows, got %d", sessionEndRows)
	}

	// Verify session-history returns read_paths and post_error_read_paths on sessionQA.
	hist := manageJSON[map[string]any](t, s, http.MethodGet,
		"/api/raw-records/session-history?dataset_id=ds-doc&session_id=sess-1&user_id=u-1&agent_id=ag-1", "", http.StatusOK)
	qas, _ := hist["qas"].([]any)
	if len(qas) != 1 {
		t.Fatalf("expected 1 QA in session-history, got %d", len(qas))
	}
	qa0, _ := qas[0].(map[string]any)
	rawRP, _ := json.Marshal(qa0["read_paths"])
	var gotRP []string
	must(t, json.Unmarshal(rawRP, &gotRP))
	wantRP := []string{"agents.md", "docs/architecture/boundaries.md", "docs/process/scratch.md", "CONTEXT.md"}
	if !slices.Equal(gotRP, wantRP) {
		t.Fatalf("sessionQA.read_paths = %v, want %v", gotRP, wantRP)
	}
	rawPE, _ := json.Marshal(qa0["post_error_read_paths"])
	var gotPE []string
	must(t, json.Unmarshal(rawPE, &gotPE))
	if !slices.Equal(gotPE, []string{"docs/architecture/boundaries.md"}) {
		t.Fatalf("sessionQA.post_error_read_paths = %v, want [docs/architecture/boundaries.md]", gotPE)
	}

	// Verify GET /api/projects/{id}/doc-reads:
	// - "agents.md" folded to "AGENTS.md" (exists_on_disk=true, early_turn_count=1)
	// - "docs/architecture/boundaries.md" (exists_on_disk=true, late_or_post_error_turn_count=1)
	// - "CONTEXT.md" (exists_on_disk=false, root_session_count=1)
	// - "docs/architecture/unread.md" (exists_on_disk=true, root_session_count=0)
	// - "docs/process/scratch.md" excluded!
	docRespRaw := manageJSON[map[string]any](t, s, http.MethodGet, "/api/projects/p-doc/doc-reads", "", http.StatusOK)
	rawItems, _ := json.Marshal(docRespRaw["items"])
	var items []docReadItem
	must(t, json.Unmarshal(rawItems, &items))
	byPath := make(map[string]docReadItem, len(items))
	for _, it := range items {
		byPath[it.Path] = it
	}
	if _, leaked := byPath["docs/process/scratch.md"]; leaked {
		t.Fatal("docs/process/scratch.md must be excluded from doc-reads")
	}
	if agentsItem, ok := byPath["AGENTS.md"]; !ok || !agentsItem.ExistsOnDisk || agentsItem.RootSessionCount != 1 || agentsItem.EarlyTurnCount != 1 || agentsItem.LateOrPostErrorTurnCount != 0 {
		t.Fatalf("unexpected AGENTS.md item: %+v (all=%+v)", agentsItem, items)
	}
	if bItem, ok := byPath["docs/architecture/boundaries.md"]; !ok || !bItem.ExistsOnDisk || bItem.RootSessionCount != 1 || bItem.LateOrPostErrorTurnCount != 1 {
		t.Fatalf("unexpected boundaries.md item: %+v", bItem)
	}
	if cItem, ok := byPath["CONTEXT.md"]; !ok || cItem.ExistsOnDisk || cItem.RootSessionCount != 1 {
		t.Fatalf("unexpected CONTEXT.md item: %+v", cItem)
	}
	if uItem, ok := byPath["docs/architecture/unread.md"]; !ok || !uItem.ExistsOnDisk || uItem.RootSessionCount != 0 {
		t.Fatalf("unexpected unread.md item: %+v", uItem)
	}

	// Verify GET /api/projects/{id}/raw-records?read_path=AGENTS.md (case-insensitive match against "agents.md").
	filtered := manageJSON[map[string]any](t, s, http.MethodGet, "/api/projects/p-doc/raw-records?read_path=AGENTS.md", "", http.StatusOK)
	filteredItems, _ := filtered["items"].([]any)
	if len(filteredItems) != 1 {
		t.Fatalf("expected 1 session matching read_path=AGENTS.md, got %d (%+v)", len(filteredItems), filtered)
	}

	// Verify EraseCaptureArchive invalidates doc-reads cache via BumpDocReadsGen.
	manage(t, s, http.MethodDelete, "/api/projects/p-doc/raw-records/sessions/sess-1?dataset_id=ds-doc&agent_id=ag-1&user_id=u-1", "", http.StatusOK)
	afterErase := manageJSON[map[string]any](t, s, http.MethodGet, "/api/projects/p-doc/doc-reads", "", http.StatusOK)
	rawItems, _ = json.Marshal(afterErase["items"])
	items = nil
	must(t, json.Unmarshal(rawItems, &items))
	for _, it := range items {
		if it.RootSessionCount != 0 {
			t.Fatalf("expected 0 root_session_count after archive erase, got %+v", it)
		}
	}
}

func TestDocReadsManagerSingleflightAndNonGitWalk(t *testing.T) {
	// 1. Non-Git bounded walk skips docs/process and symlinks.
	dir := t.TempDir()
	must(t, os.MkdirAll(filepath.Join(dir, "docs", "process"), 0o755))
	must(t, os.MkdirAll(filepath.Join(dir, "node_modules", "pkg"), 0o755))
	must(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# hi\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(dir, "docs", "process", "draft.md"), []byte("# draft\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(dir, "node_modules", "pkg", "README.md"), []byte("# dep\n"), 0o644))
	must(t, os.Symlink(filepath.Join(dir, "README.md"), filepath.Join(dir, "LINK.md")))

	canon, onDisk, truncated := enumerateProjectDocs(t.Context(), dir)
	if truncated {
		t.Fatal("unexpected truncation on small directory")
	}
	if !onDisk["README.md"] || canon["readme.md"] != "README.md" {
		t.Fatalf("expected README.md, got onDisk=%v canon=%v", onDisk, canon)
	}
	if onDisk["docs/process/draft.md"] || onDisk["node_modules/pkg/README.md"] || onDisk["LINK.md"] {
		t.Fatalf("unexpected excluded/symlink file in onDisk=%v", onDisk)
	}

	// 2. Singleflight coalescing under -race.
	var mgr docReadsManager
	var calls atomic.Int32
	gate := make(chan struct{})
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := mgr.get(t.Context(), "ds-race", func(ctx context.Context) (docReadsResponse, error) {
				calls.Add(1)
				<-gate
				return docReadsResponse{DatasetID: "ds-race"}, nil
			})
			if err != nil || resp.DatasetID != "ds-race" {
				t.Errorf("unexpected resp=%+v err=%v", resp, err)
			}
		}()
	}
	time.Sleep(15 * time.Millisecond)
	close(gate)
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("expected singleflight to coalesce 6 callers into 1 compute, got %d", calls.Load())
	}
	// Bump invalidates cache.
	mgr.bump("ds-race")
	_, err := mgr.get(t.Context(), "ds-race", func(ctx context.Context) (docReadsResponse, error) {
		calls.Add(1)
		return docReadsResponse{DatasetID: "ds-race"}, nil
	})
	must(t, err)
	if calls.Load() != 2 {
		t.Fatalf("expected recompute after bump, got calls=%d", calls.Load())
	}

	// 3. Bump during an in-flight compute must NOT allow a post-bump caller to join the stale flight.
	oldStarted := make(chan struct{})
	oldRelease := make(chan struct{})
	oldDone := make(chan docReadsResponse, 1)
	go func() {
		resp, _ := mgr.get(t.Context(), "ds-stale", func(ctx context.Context) (docReadsResponse, error) {
			close(oldStarted)
			<-oldRelease
			return docReadsResponse{ProjectID: "old-flight", DatasetID: "ds-stale"}, nil
		})
		oldDone <- resp
	}()
	<-oldStarted
	mgr.bump("ds-stale")
	freshResp, err := mgr.get(t.Context(), "ds-stale", func(ctx context.Context) (docReadsResponse, error) {
		return docReadsResponse{ProjectID: "fresh-flight", DatasetID: "ds-stale"}, nil
	})
	must(t, err)
	if freshResp.ProjectID != "fresh-flight" {
		t.Fatalf("post-bump caller joined stale flight: %+v", freshResp)
	}
	close(oldRelease)
	<-oldDone

	// 4. Panic inside compute must be recovered into an error without deadlocking waiters.
	_, err = mgr.get(t.Context(), "ds-panic", func(ctx context.Context) (docReadsResponse, error) {
		panic("boom")
	})
	if err == nil {
		t.Fatal("expected error from recovered compute panic")
	}
}

func TestReverseDedupHistoryImportMergesReadPathsAndFTS(t *testing.T) {
	repoDir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(repoDir, "AGENTS.md"), []byte("# agents\n"), 0o644))
	s, store := seedDocReadsTestEnv(t, repoDir)
	ctx := t.Context()

	// Seed an imported history_import capture_qa row (task_id=NULL) + its search_chunks row.
	var histRowID int64
	must(t, store.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `INSERT INTO messages(
			task_id,entry_id,capture_key,native_idem_key,dataset_id,project_id,session_id,agent_id,user_id,
			kind,delivery_purpose,archive_state,capture_phase,extract_phase,payload_json,meta_json,event_at,updated_at
		) VALUES(
			NULL,'hist-entry-1','hist-ck-1','','ds-doc','p-doc','sess-hist','ag-1','u-1',
			'capture_qa','archive_only','available','saved','not_required',
			'{"content":{"question":"History question?","answer":"History answer."}}',
			'{"capture_origin":"history_import","message_id":"msg-hist-1"}',
			'2026-12-15T00:00:00Z','2026-12-15T00:00:00Z'
		) RETURNING row_id`).Scan(&histRowID); err != nil {
			return err
		}
		if err := engine.InsertQASearchChunksTx(ctx, tx, "ds-doc", histRowID, "History question?", "History answer.", "2026-12-15T00:00:00Z"); err != nil {
			return err
		}
		return domain.RecomputeSessionSummaryTx(ctx, tx, "ds-doc", "sess-hist")
	}))

	// Send live direct-read trace + matching QA (same message_id -> reconcileLiveCaptureWithHistoryTx returns lh_dedup:<row_id>).
	agentRequest(t, s, "/ingest", fmt.Sprintf(`{
		"project_id":"p-doc","workspace":%q,"session_id":"sess-hist","message_id":"t-hist-read","kind":"capture_trace",
		"content":{"origin_function":"read_file","status":"success","method_params":{"path":"AGENTS.md"}}
	}`, repoDir), http.StatusOK)
	agentRequest(t, s, "/ingest", `{
		"project_id":"p-doc","session_id":"sess-hist","message_id":"msg-hist-1","kind":"capture_qa",
		"content":{"question":"History question?","answer":"History answer."}
	}`, http.StatusOK)

	var metaRaw, phraseFTS string
	must(t, store.Reader().QueryRowContext(ctx, `SELECT meta_json FROM messages WHERE row_id=?`, histRowID).Scan(&metaRaw))
	var meta map[string]any
	must(t, json.Unmarshal([]byte(metaRaw), &meta))
	rawRP, _ := json.Marshal(meta["read_paths"])
	var gotRP []string
	must(t, json.Unmarshal(rawRP, &gotRP))
	if !slices.Equal(gotRP, []string{"AGENTS.md"}) {
		t.Fatalf("history_import reverse-dedup read_paths = %v, want [AGENTS.md]", gotRP)
	}
	must(t, store.Reader().QueryRowContext(ctx, `SELECT phrase_fts_tokens FROM search_chunks WHERE dataset_id='ds-doc' AND source_kind='qa' AND message_row_id=? LIMIT 1`, histRowID).Scan(&phraseFTS))
	if phraseFTS == "" {
		t.Fatalf("expected non-empty phrase_fts_tokens after reverse-dedup merge")
	}
}

func TestZeroQAZeroTraceSubagentFlushesToParentSubagentReadPaths(t *testing.T) {
	repoDir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(repoDir, "AGENTS.md"), []byte("# agents\n"), 0o644))
	s, _ := seedDocReadsTestEnv(t, repoDir)

	// Parent session has one saved QA.
	agentRequest(t, s, "/ingest", `{
		"project_id":"p-doc","session_id":"parent-1","message_id":"p-qa-1","kind":"capture_qa",
		"content":{"question":"Check docs","answer":"Spawning reader subagent."}
	}`, http.StatusAccepted)

	// Subagent does ONLY a low-signal read (0 QA, 0 saved traces -> no row in sessions table), carrying parent_session_id.
	agentRequest(t, s, "/ingest", fmt.Sprintf(`{
		"project_id":"p-doc","workspace":%q,"session_id":"child-readonly","parent_session_id":"parent-1",
		"message_id":"c-read-1","kind":"capture_trace",
		"content":{"origin_function":"read_file","status":"success","method_params":{"path":"AGENTS.md"}}
	}`, repoDir), http.StatusOK)

	// Subagent ends -> trailing read must flush into parent-1's capture_qa.meta_json.subagent_read_paths!
	agentRequest(t, s, "/session-end", `{"project_id":"p-doc","session_id":"child-readonly"}`, http.StatusAccepted)

	hist := manageJSON[map[string]any](t, s, http.MethodGet,
		"/api/raw-records/session-history?dataset_id=ds-doc&session_id=parent-1&user_id=u-1&agent_id=ag-1", "", http.StatusOK)
	qas, _ := hist["qas"].([]any)
	if len(qas) != 1 {
		t.Fatalf("expected 1 QA in parent-1, got %d", len(qas))
	}
	qa0, _ := qas[0].(map[string]any)
	rawSub, _ := json.Marshal(qa0["subagent_read_paths"])
	var gotSub []string
	must(t, json.Unmarshal(rawSub, &gotSub))
	if !slices.Equal(gotSub, []string{"AGENTS.md"}) {
		t.Fatalf("parent subagent_read_paths = %v, want [AGENTS.md]", gotSub)
	}
}
