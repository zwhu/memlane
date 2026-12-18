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
	// - "docs/process/scratch.md" is no longer hardcoded-excluded (CE-10 universal discovery)
	docRespRaw := manageJSON[map[string]any](t, s, http.MethodGet, "/api/projects/p-doc/doc-reads", "", http.StatusOK)
	rawItems, _ := json.Marshal(docRespRaw["items"])
	var items []docReadItem
	must(t, json.Unmarshal(rawItems, &items))
	byPath := make(map[string]docReadItem, len(items))
	for _, it := range items {
		byPath[it.Path] = it
	}
	if scratchItem, ok := byPath["docs/process/scratch.md"]; !ok || !scratchItem.ExistsOnDisk {
		t.Fatalf("expected docs/process/scratch.md discovered under universal CE-10 rules, got ok=%v item=%+v", ok, scratchItem)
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
	// 1. Non-Git bounded walk skips hard-excluded dirs (.git, node_modules) and symlinks,
	// while keeping ordinary docs (no hardcoded docs/process exclusion).
	dir := t.TempDir()
	must(t, os.MkdirAll(filepath.Join(dir, "docs", "process"), 0o755))
	must(t, os.MkdirAll(filepath.Join(dir, "node_modules", "pkg"), 0o755))
	must(t, os.MkdirAll(filepath.Join(dir, ".git"), 0o755))
	must(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# hi\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(dir, "docs", "process", "draft.md"), []byte("# draft\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(dir, "node_modules", "pkg", "README.md"), []byte("# dep\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(dir, ".git", "notes.md"), []byte("# git\n"), 0o644))
	must(t, os.Symlink(filepath.Join(dir, "README.md"), filepath.Join(dir, "LINK.md")))

	canon, onDisk, truncated := enumerateProjectDocs(t.Context(), dir)
	if truncated {
		t.Fatal("unexpected truncation on small directory")
	}
	if !onDisk["README.md"] || canon["readme.md"] != "README.md" || !onDisk["docs/process/draft.md"] {
		t.Fatalf("expected README.md and docs/process/draft.md, got onDisk=%v canon=%v", onDisk, canon)
	}
	if onDisk["node_modules/pkg/README.md"] || onDisk[".git/notes.md"] || onDisk["LINK.md"] {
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

func TestDocReadsGitUntrackedAndDeletedFilesOnDisk(t *testing.T) {
	repoDir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(repoDir, "AGENTS.md"), []byte("# agents\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(repoDir, "REMOVED.md"), []byte("# removed\n"), 0o644))

	gitRun := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	gitRun("init")
	gitRun("add", "AGENTS.md", "REMOVED.md")

	// Create a new untracked .md file (not git added) and remove REMOVED.md from disk (not git committed).
	must(t, os.WriteFile(filepath.Join(repoDir, "NEW_UNTRACKED.md"), []byte("# new\n"), 0o644))
	must(t, os.Remove(filepath.Join(repoDir, "REMOVED.md")))

	s, _ := seedDocReadsTestEnv(t, repoDir)
	resp := manageJSON[docReadsResponse](t, s, http.MethodGet, "/api/projects/p-doc/doc-reads", "", http.StatusOK)
	byPath := make(map[string]docReadItem, len(resp.Items))
	for _, it := range resp.Items {
		byPath[it.Path] = it
	}
	if it, ok := byPath["NEW_UNTRACKED.md"]; !ok || !it.ExistsOnDisk {
		t.Fatalf("expected untracked NEW_UNTRACKED.md exists_on_disk=true, got ok=%v item=%+v", ok, it)
	}
	if it, ok := byPath["REMOVED.md"]; ok && it.ExistsOnDisk {
		t.Fatalf("expected disk-deleted REMOVED.md exists_on_disk=false, got %+v", it)
	}
	if it, ok := byPath["AGENTS.md"]; !ok || !it.ExistsOnDisk {
		t.Fatalf("expected AGENTS.md exists_on_disk=true, got ok=%v item=%+v", ok, it)
	}
}

func TestDocReads91DayBucketsSessionsEndpointAndRecallsRecorded(t *testing.T) {
	repoDir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(repoDir, "AGENTS.md"), []byte("# agents\n"), 0o644))
	s, store := seedDocReadsTestEnv(t, repoDir)
	ctx := t.Context()

	// Fix clock to 2026-12-15 10:00:00 UTC (18:00:00 +08:00).
	fixedNow := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	s.docReads.now = func() time.Time { return fixedNow }

	// Seed 3 sessions across different days + turn indices + subagent_read_paths:
	// - s-today: 2026-12-15 (today, bucket 90), turns 1 & 3 read AGENTS.md, turn 2 does not.
	// - s-35d:   2026-11-10 (35 days ago, bucket 55, outside 30d but inside 90d), reads AGENTS.md via subagent_read_paths.
	// - s-old:   2026-01-01 (pre-upgrade, outside 90d), 0 recalls -> session_recalls_recorded=false.
	must(t, store.WriteTx(ctx, func(tx *sql.Tx) error {
		inserts := []struct {
			sid, title, eventAt, meta string
		}{
			{"s-today", "Today Session", "2026-12-15T01:00:00Z", `{"archive_title":"Today Session","read_paths":["AGENTS.md"]}`},
			{"s-today", "Today Session", "2026-12-15T02:00:00Z", `{"archive_title":"Today Session"}`},
			{"s-today", "Today Session", "2026-12-15T03:00:00Z", `{"archive_title":"Today Session","read_paths":["agents.md"]}`},
			{"s-35d", "35d Session", "2026-11-10T05:00:00Z", `{"archive_title":"35d Session","subagent_read_paths":["AGENTS.md"]}`},
			{"s-old", "Legacy Pre-Upgrade", "2026-01-01T00:00:00Z", `{"archive_title":"Legacy Pre-Upgrade"}`},
		}
		for i, ins := range inserts {
			if _, err := tx.ExecContext(ctx, `INSERT INTO messages(
				entry_id,dataset_id,project_id,session_id,agent_id,user_id,kind,delivery_purpose,
				archive_state,capture_phase,extract_phase,payload_json,meta_json,event_at,updated_at
			) VALUES(
				?,'ds-doc','p-doc',?,'ag-1','u-1','capture_qa','archive_only',
				'available','saved','not_required',
				'{"question":"Q","answer":"A"}',?,?,?
			)`, fmt.Sprintf("e-%d", i), ins.sid, ins.meta, ins.eventAt, ins.eventAt); err != nil {
				return err
			}
		}
		for _, sid := range []string{"s-today", "s-35d", "s-old"} {
			if err := domain.RecomputeSessionSummaryTx(ctx, tx, "ds-doc", sid); err != nil {
				return err
			}
		}
		return nil
	}))

	// 1. Verify GET /api/projects/p-doc/doc-reads?tz_offset_min=480
	docResp := manageJSON[docReadsResponse](t, s, http.MethodGet, "/api/projects/p-doc/doc-reads?tz_offset_min=480", "", http.StatusOK)
	if docResp.TodayDate != "2026-12-15" {
		t.Fatalf("today_date = %q, want 2026-12-15", docResp.TodayDate)
	}
	if docResp.ActiveSessions30d != 1 || docResp.ActiveSessions90d != 2 {
		t.Fatalf("active sessions = (30d:%d, 90d:%d), want (1, 2)", docResp.ActiveSessions30d, docResp.ActiveSessions90d)
	}
	if len(docResp.Items) != 1 || docResp.Items[0].Path != "AGENTS.md" {
		t.Fatalf("unexpected items: %+v", docResp.Items)
	}
	it := docResp.Items[0]
	if len(it.DailySessions) != 91 {
		t.Fatalf("daily_sessions len = %d, want 91", len(it.DailySessions))
	}
	if it.Sessions30d != 1 || it.Sessions90d != 2 {
		t.Fatalf("item sessions = (30d:%d, 90d:%d), want (1, 2)", it.Sessions30d, it.Sessions90d)
	}
	if it.DailySessions[90] != 1 || it.DailySessions[90-35] != 1 {
		t.Fatalf("unexpected daily buckets: today=%d d-35=%d", it.DailySessions[90], it.DailySessions[90-35])
	}

	// 2. Verify GET /api/projects/p-doc/doc-reads/sessions matches daily bucket 1:1 and computes exact read_turns!
	sessAll := manageJSON[docReadSessionsResponse](t, s, http.MethodGet, "/api/projects/p-doc/doc-reads/sessions?path=agents.md&tz_offset_min=480", "", http.StatusOK)
	if sessAll.Path != "AGENTS.md" || sessAll.Total != 2 || len(sessAll.Items) != 2 {
		t.Fatalf("doc-reads/sessions all = %+v", sessAll)
	}
	if sessAll.Items[0].SessionID != "s-today" || !slices.Equal(sessAll.Items[0].ReadTurns, []int{1, 3}) || sessAll.Items[0].ViaSubagent {
		t.Fatalf("unexpected s-today item: %+v", sessAll.Items[0])
	}
	if sessAll.Items[1].SessionID != "s-35d" || len(sessAll.Items[1].ReadTurns) != 0 || !sessAll.Items[1].ViaSubagent {
		t.Fatalf("unexpected s-35d item: %+v", sessAll.Items[1])
	}

	// Filter by exact day 2026-12-15 -> must equal DailySessions[90] == 1.
	sessToday := manageJSON[docReadSessionsResponse](t, s, http.MethodGet,
		"/api/projects/p-doc/doc-reads/sessions?path=AGENTS.md&from=2026-12-15&to=2026-12-15&tz_offset_min=480", "", http.StatusOK)
	if sessToday.Total != it.DailySessions[90] || len(sessToday.Items) != 1 || sessToday.Items[0].SessionID != "s-today" {
		t.Fatalf("day filter mismatch: total=%d bucket=%d items=%+v", sessToday.Total, it.DailySessions[90], sessToday.Items)
	}

	// Pagination with limit=1.
	page1 := manageJSON[docReadSessionsResponse](t, s, http.MethodGet,
		"/api/projects/p-doc/doc-reads/sessions?path=AGENTS.md&limit=1", "", http.StatusOK)
	if page1.Total != 2 || len(page1.Items) != 1 || page1.NextCursor != "1" {
		t.Fatalf("page1 = %+v", page1)
	}
	page2 := manageJSON[docReadSessionsResponse](t, s, http.MethodGet,
		"/api/projects/p-doc/doc-reads/sessions?path=AGENTS.md&limit=1&cursor=1", "", http.StatusOK)
	if page2.Total != 2 || len(page2.Items) != 1 || page2.NextCursor != "" || page2.Items[0].SessionID != "s-35d" {
		t.Fatalf("page2 = %+v", page2)
	}

	// 3. Verify session_recalls_recorded distinguishes pre-upgrade vs post-upgrade sessions
	//    even when a legacy recall_event with non-empty subject_id but NO $.session_id exists!
	must(t, store.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO ops_records(
			id,kind,scope_id,subject_id,ref_id,status,error_code,attempt_count,schema_ver,payload_json,created_at,updated_at
		) VALUES(
			'recall:event:legacy-1','recall_event','','legacy-subject','req-legacy','succeeded','',1,1,
			'{"channel":"automatic","hits":[]}','2025-01-01T00:00:00Z','2025-01-01T00:00:00Z'
		)`)
		return err
	}))
	histOld := manageJSON[map[string]any](t, s, http.MethodGet,
		"/api/raw-records/session-history?dataset_id=ds-doc&session_id=s-old&user_id=u-1&agent_id=ag-1", "", http.StatusOK)
	if histOld["session_recalls_recorded"] != false {
		t.Fatalf("pre-upgrade session s-old session_recalls_recorded = %v, want false", histOld["session_recalls_recorded"])
	}
	// Paginated request (qa_offset=1) must also preserve session_recalls_recorded.
	histOldPage := manageJSON[map[string]any](t, s, http.MethodGet,
		"/api/raw-records/session-history?dataset_id=ds-doc&session_id=s-old&user_id=u-1&agent_id=ag-1&qa_offset=1", "", http.StatusOK)
	if histOldPage["session_recalls_recorded"] != false {
		t.Fatalf("paginated pre-upgrade session_recalls_recorded = %v, want false", histOldPage["session_recalls_recorded"])
	}
	// Seed a new session with event_at >= now (after started_at) and 0 recalls -> session_recalls_recorded=true.
	futureTS := domain.FormatUTCMicro(time.Now().UTC().Add(time.Minute))
	must(t, store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO messages(
			entry_id,dataset_id,project_id,session_id,agent_id,user_id,kind,delivery_purpose,
			archive_state,capture_phase,extract_phase,payload_json,meta_json,event_at,updated_at
		) VALUES(
			'e-new','ds-doc','p-doc','s-new','ag-1','u-1','capture_qa','archive_only',
			'available','saved','not_required','{"question":"Q","answer":"A"}','{}',?,?
		)`, futureTS, futureTS); err != nil {
			return err
		}
		return domain.RecomputeSessionSummaryTx(ctx, tx, "ds-doc", "s-new")
	}))
	histNew := manageJSON[map[string]any](t, s, http.MethodGet,
		"/api/raw-records/session-history?dataset_id=ds-doc&session_id=s-new&user_id=u-1&agent_id=ag-1", "", http.StatusOK)
	if histNew["session_recalls_recorded"] != true {
		t.Fatalf("post-upgrade session s-new session_recalls_recorded = %v, want true", histNew["session_recalls_recorded"])
	}
	histNewPage := manageJSON[map[string]any](t, s, http.MethodGet,
		"/api/raw-records/session-history?dataset_id=ds-doc&session_id=s-new&user_id=u-1&agent_id=ag-1&qa_offset=1", "", http.StatusOK)
	if histNewPage["session_recalls_recorded"] != true {
		t.Fatalf("paginated post-upgrade session_recalls_recorded = %v, want true", histNewPage["session_recalls_recorded"])
	}

	// 4. Verify /doc-reads/sessions rejects non-doc / .git / sensitive paths with 400.
	for _, badPath := range []string{".git/notes.md", "core/gateway/doc_reads.go", ".env", "../secret.md"} {
		manage(t, s, http.MethodGet, "/api/projects/p-doc/doc-reads/sessions?path="+badPath, "", http.StatusBadRequest)
	}

	// 5. Verify deleted & codex_title sessions are excluded from L1 & L2, and XML/UUID titles are cleaned.
	must(t, store.WriteTx(ctx, func(tx *sql.Tx) error {
		// Seed a deleted session, a codex_title session, and an XML-wrapped title session + UUID-only title session.
		for i, row := range []struct {
			sid, aux, status, title string
		}{
			{"s-deleted", "", "deleted", "Should Not Appear"},
			{"s-aux", "codex_title", "active", "Title Aux"},
			{"s-xml", "", "active", "<ADDITIONAL_METADATA>x</ADDITIONAL_METADATA><USER_REQUEST>Clean XML Prompt\nSecond line</USER_REQUEST>"},
			{"11111111-2222-3333-4444-555555555555", "", "active", ""},
		} {
			ts := "2026-12-15T04:00:00Z"
			if _, err := tx.ExecContext(ctx, `INSERT INTO messages(
				entry_id,dataset_id,project_id,session_id,agent_id,user_id,kind,delivery_purpose,
				archive_state,auxiliary_kind,capture_phase,extract_phase,payload_json,meta_json,event_at,updated_at
			) VALUES(
				?,'ds-doc','p-doc',?,'ag-1','u-1','capture_qa','archive_only',
				'available',?,'saved','not_required','{"question":"Q","answer":"A"}',
				'{"read_paths":["AGENTS.md"]}',?,?
			)`, fmt.Sprintf("e-extra-%d", i), row.sid, row.aux, ts, ts); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO sessions(
				dataset_id,session_id,agent_id,user_id,project_id,title,is_top_level,auxiliary_kind,status,
				archive_msg_count,qa_count,trace_count,started_at,last_activity_at,sort_ts_desc_key,updated_at
			) VALUES('ds-doc',?,'ag-1','u-1','p-doc',?,1,?,?,1,1,0,?,?,0,?)`,
				row.sid, row.title, row.aux, row.status, ts, ts, ts); err != nil {
				return err
			}
		}
		return nil
	}))
	s.BumpDocReadsGen("ds-doc")
	docAfter := manageJSON[docReadsResponse](t, s, http.MethodGet, "/api/projects/p-doc/doc-reads?tz_offset_min=480", "", http.StatusOK)
	// Today now has s-today + s-xml + UUID session = 3 (s-deleted and s-aux excluded!).
	if docAfter.Items[0].DailySessions[90] != 3 {
		t.Fatalf("today bucket = %d, want 3 (deleted and codex_title must be excluded)", docAfter.Items[0].DailySessions[90])
	}
	sessAfter := manageJSON[docReadSessionsResponse](t, s, http.MethodGet,
		"/api/projects/p-doc/doc-reads/sessions?path=AGENTS.md&from=2026-12-15&to=2026-12-15&tz_offset_min=480", "", http.StatusOK)
	if sessAfter.Total != 3 {
		t.Fatalf("L2 today total = %d, want 3 (must match L1 bucket)", sessAfter.Total)
	}
	titlesBySID := make(map[string]string, len(sessAfter.Items))
	for _, si := range sessAfter.Items {
		titlesBySID[si.SessionID] = si.Title
	}
	if titlesBySID["s-xml"] != "Clean XML Prompt Second line" {
		t.Fatalf("XML title not unwrapped: %q", titlesBySID["s-xml"])
	}
	if titlesBySID["11111111-2222-3333-4444-555555555555"] != "Codex 会话" {
		t.Fatalf("UUID-only title not humanized: %q", titlesBySID["11111111-2222-3333-4444-555555555555"])
	}
}

func TestDocReadsProjectDocsCancelledContextNoCachePoison(t *testing.T) {
	repoDir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(repoDir, "AGENTS.md"), []byte("# agents\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(repoDir, "UNREAD.md"), []byte("# unread\n"), 0o644))
	s, _ := seedDocReadsTestEnv(t, repoDir)

	// 1. Call projectDocs with an already-cancelled context (simulating a cancelled L2 request).
	cancelledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	_ = s.docReads.projectDocs(cancelledCtx, "ds-doc", []string{repoDir})

	// 2. Subsequent normal L1 /doc-reads must NOT see a poisoned empty/truncated disk cache.
	resp := manageJSON[docReadsResponse](t, s, http.MethodGet, "/api/projects/p-doc/doc-reads", "", http.StatusOK)
	if resp.DiskTruncated {
		t.Fatalf("expected disk_truncated=false after cancelled projectDocs call, got true")
	}
	byPath := make(map[string]docReadItem, len(resp.Items))
	for _, it := range resp.Items {
		byPath[it.Path] = it
	}
	for _, want := range []string{"AGENTS.md", "UNREAD.md"} {
		if it, ok := byPath[want]; !ok || !it.ExistsOnDisk {
			t.Fatalf("expected %s exists_on_disk=true after cancelled ctx, got ok=%v item=%+v", want, ok, it)
		}
	}
}

func TestDocReadsThreeTierGitIgnoreDirsSummaryAndRefresh(t *testing.T) {
	repoDir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit("init")

	// Create tracked, agent-rule ignored, normal ignored, and nested-git files.
	must(t, os.WriteFile(filepath.Join(repoDir, ".gitignore"), []byte(".trae/\nCLAUDE.local.md\nignored-notes/\nnested-repo/\n"), 0o644))
	must(t, os.MkdirAll(filepath.Join(repoDir, "docs", "sub"), 0o755))
	must(t, os.WriteFile(filepath.Join(repoDir, "docs", "a.md"), []byte("# a\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(repoDir, "docs", "b.md"), []byte("# b\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(repoDir, "docs", "sub", "c.md"), []byte("# c\n"), 0o644))
	must(t, os.MkdirAll(filepath.Join(repoDir, ".trae", "rules"), 0o755))
	must(t, os.WriteFile(filepath.Join(repoDir, ".trae", "rules", "coding.md"), []byte("# rule\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(repoDir, "CLAUDE.local.md"), []byte("# local claude\n"), 0o644))
	must(t, os.MkdirAll(filepath.Join(repoDir, "ignored-notes"), 0o755))
	must(t, os.WriteFile(filepath.Join(repoDir, "ignored-notes", "hit.md"), []byte("# hit\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(repoDir, "ignored-notes", "sibling.md"), []byte("# sib\n"), 0o644))
	must(t, os.MkdirAll(filepath.Join(repoDir, "nested-repo", ".git"), 0o755))
	must(t, os.WriteFile(filepath.Join(repoDir, "nested-repo", "README.md"), []byte("# nested\n"), 0o644))
	runGit("add", ".gitignore", "docs/a.md", "docs/b.md", "docs/sub/c.md")
	runGit("commit", "-m", "init")

	s, store := seedDocReadsTestEnv(t, repoDir)
	ctx := t.Context()
	nowUTC := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	s.docReads.now = func() time.Time { return nowUTC }

	// Step 1: Before any reads, agent-rule ignored docs (.trae/rules/coding.md, CLAUDE.local.md)
	// MUST be discovered with git_ignored=true; normal ignored dir (ignored-notes/) MUST NOT
	// be scanned yet; nested-repo/ MUST be skipped.
	resp0 := manageJSON[docReadsResponse](t, s, http.MethodGet, "/api/projects/p-doc/doc-reads?tz_offset_min=0", "", http.StatusOK)
	byPath0 := make(map[string]docReadItem, len(resp0.Items))
	for _, it := range resp0.Items {
		byPath0[it.Path] = it
	}
	if it, ok := byPath0[".trae/rules/coding.md"]; !ok || !it.ExistsOnDisk || !it.GitIgnored {
		t.Fatalf("expected .trae/rules/coding.md discovered with git_ignored=true, got ok=%v item=%+v", ok, it)
	}
	if it, ok := byPath0["CLAUDE.local.md"]; !ok || !it.ExistsOnDisk || !it.GitIgnored {
		t.Fatalf("expected CLAUDE.local.md discovered with git_ignored=true, got ok=%v item=%+v", ok, it)
	}
	if _, leaked := byPath0["ignored-notes/hit.md"]; leaked {
		t.Fatalf("ignored-notes/hit.md must not be scanned when 0 reads exist")
	}
	if _, leaked := byPath0["nested-repo/README.md"]; leaked {
		t.Fatalf("nested-repo/README.md must be excluded (nested .git)")
	}
	if !slices.Contains(resp0.IgnoredRoots, "ignored-notes") {
		t.Fatalf("expected ignored_roots to contain ignored-notes, got %v", resp0.IgnoredRoots)
	}

	// Step 2: Seed a single session reading docs/a.md, docs/b.md, docs/sub/c.md, AND ignored-notes/hit.md today.
	must(t, store.WriteTx(ctx, func(tx *sql.Tx) error {
		nowStr := nowUTC.Format(time.RFC3339)
		if _, err := tx.ExecContext(ctx, `INSERT INTO messages(
			entry_id,capture_key,native_idem_key,dataset_id,project_id,session_id,agent_id,user_id,
			kind,delivery_purpose,archive_state,auxiliary_kind,capture_phase,extract_phase,session_end_phase,
			extract_result_unknown,extract_batch_id,extract_attempt_id,extract_ready_at,
			payload_json,meta_json,event_at,updated_at
		) VALUES('e-t1','ck-t1','ck-t1','ds-doc','p-doc','sess-multi','ag-1','u-1',
			'capture_qa','archive_only','available','','saved','not_required','',0,'','','',
			'{"content":{"question":"read docs","answer":"done"}}',
			'{"read_paths":["docs/a.md","docs/b.md","docs/sub/c.md","ignored-notes/hit.md"]}',?,?)`, nowStr, nowStr); err != nil {
			return err
		}
		return domain.RecomputeSessionSummaryTx(ctx, tx, "ds-doc", "sess-multi")
	}))
	s.BumpDocReadsGen("ds-doc")

	resp1 := manageJSON[docReadsResponse](t, s, http.MethodGet, "/api/projects/p-doc/doc-reads?tz_offset_min=0", "", http.StatusOK)
	byPath1 := make(map[string]docReadItem, len(resp1.Items))
	for _, it := range resp1.Items {
		byPath1[it.Path] = it
	}
	// Once ignored-notes/hit.md is read, both hit.md (read=1) and sibling.md (bounded discovery) appear with git_ignored=true.
	if it, ok := byPath1["ignored-notes/hit.md"]; !ok || !it.ExistsOnDisk || !it.GitIgnored || it.RootSessionCount != 1 {
		t.Fatalf("unexpected ignored-notes/hit.md: ok=%v item=%+v", ok, it)
	}
	if it, ok := byPath1["ignored-notes/sibling.md"]; !ok || !it.ExistsOnDisk || !it.GitIgnored || it.RootSessionCount != 0 {
		t.Fatalf("unexpected ignored-notes/sibling.md: ok=%v item=%+v", ok, it)
	}
	// Verify dirs[] deduplicated session counts: same session read 3 files under docs/, so docs count MUST be 1 (not 3).
	dirByPath := make(map[string]docReadDirSummary, len(resp1.Dirs))
	for _, d := range resp1.Dirs {
		dirByPath[d.Path] = d
	}
	docsDir, ok := dirByPath["docs"]
	if !ok {
		t.Fatalf("expected docs in dirs[], got %+v", resp1.Dirs)
	}
	if docsDir.RootSessionCount != 1 || docsDir.Sessions30d != 1 || docsDir.Sessions90d != 1 || len(docsDir.DailySessions) != 91 || docsDir.DailySessions[90] != 1 {
		t.Fatalf("expected deduplicated docs dir summary count=1, got %+v", docsDir)
	}
	if docsDir.GitIgnored {
		t.Fatalf("expected docs dir git_ignored=false, got true")
	}
	if subDir, ok := dirByPath["docs/sub"]; !ok || subDir.RootSessionCount != 1 || subDir.Sessions30d != 1 {
		t.Fatalf("expected docs/sub dir summary count=1, got ok=%v dir=%+v", ok, subDir)
	}
	if igDir, ok := dirByPath["ignored-notes"]; !ok || !igDir.GitIgnored || igDir.RootSessionCount != 1 {
		t.Fatalf("expected ignored-notes dir summary git_ignored=true count=1, got ok=%v dir=%+v", ok, igDir)
	}

	// Step 3: Add a new doc on disk within the 30s TTL; normal GET returns cached result,
	// while ?refresh=1 calls BumpDocReadsGen and immediately returns the newly added file.
	must(t, os.WriteFile(filepath.Join(repoDir, "docs", "brand_new.md"), []byte("# new\n"), 0o644))
	cachedResp := manageJSON[docReadsResponse](t, s, http.MethodGet, "/api/projects/p-doc/doc-reads?tz_offset_min=0", "", http.StatusOK)
	for _, it := range cachedResp.Items {
		if it.Path == "docs/brand_new.md" {
			t.Fatalf("expected cached response within TTL not to contain docs/brand_new.md yet")
		}
	}
	refreshedResp := manageJSON[docReadsResponse](t, s, http.MethodGet, "/api/projects/p-doc/doc-reads?tz_offset_min=0&refresh=1", "", http.StatusOK)
	foundNew := false
	for _, it := range refreshedResp.Items {
		if it.Path == "docs/brand_new.md" && it.ExistsOnDisk {
			foundNew = true
			break
		}
	}
	if !foundNew {
		t.Fatalf("expected ?refresh=1 to discover docs/brand_new.md immediately, got %+v", refreshedResp.Items)
	}
}

func TestDocReadsDirRootKeyDedupAndGitIgnoreAncestorFolding(t *testing.T) {
	repoDir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit("init")

	// Pattern: docs/process/* + !docs/process/README.md + .DS_Store;
	// node_modules is intentionally NOT in .gitignore to verify Tier-1 hard exclusion on --others!
	must(t, os.WriteFile(filepath.Join(repoDir, ".gitignore"), []byte("docs/process/*\n!docs/process/README.md\n.DS_Store\n"), 0o644))
	must(t, os.MkdirAll(filepath.Join(repoDir, "docs", "process", "2026-12-15-foo"), 0o755))
	must(t, os.MkdirAll(filepath.Join(repoDir, "docs", "process", "2026-12-15-bar"), 0o755))
	must(t, os.MkdirAll(filepath.Join(repoDir, "node_modules", "pkg"), 0o755))
	must(t, os.WriteFile(filepath.Join(repoDir, "docs", "a.md"), []byte("# a\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(repoDir, "docs", "b.md"), []byte("# b\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(repoDir, "docs", "c.md"), []byte("# c\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(repoDir, "docs", "process", "README.md"), []byte("# readme\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(repoDir, "docs", "process", "2026-12-15-foo", "plan.md"), []byte("# plan\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(repoDir, "docs", "process", "2026-12-15-bar", "other.md"), []byte("# other\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(repoDir, ".DS_Store"), []byte("junk"), 0o644))
	must(t, os.WriteFile(filepath.Join(repoDir, "node_modules", "pkg", "README.md"), []byte("# dep\n"), 0o644))
	runGit("add", ".gitignore", "docs/a.md", "docs/b.md", "docs/c.md", "docs/process/README.md")
	runGit("commit", "-m", "init")

	s, store := seedDocReadsTestEnv(t, repoDir)
	ctx := t.Context()
	nowUTC := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	s.docReads.now = func() time.Time { return nowUTC }
	nowStr := nowUTC.Format(time.RFC3339)

	// Seed 1 parent session + 2 active subagent sessions reading docs/a.md, docs/b.md, docs/c.md today,
	// plus reading docs/process/2026-12-15-foo/plan.md AND historical .worktrees/x/AGENTS.md.
	must(t, store.WriteTx(ctx, func(tx *sql.Tx) error {
		seedSess := func(sid, parentSID, rootSID string, isTop int, readPathsJSON string) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO messages(
				entry_id,capture_key,native_idem_key,dataset_id,project_id,session_id,agent_id,user_id,
				kind,delivery_purpose,archive_state,auxiliary_kind,capture_phase,extract_phase,session_end_phase,
				extract_result_unknown,extract_batch_id,extract_attempt_id,extract_ready_at,
				payload_json,meta_json,event_at,updated_at
			) VALUES(?,?,?,'ds-doc','p-doc',?,'ag-1','u-1',
				'capture_qa','archive_only','available','','saved','not_required','',0,'','','',
				'{"content":{"question":"q","answer":"a"}}',?,?,?)`,
				"e-"+sid, "ck-"+sid, "ck-"+sid, sid, readPathsJSON, nowStr, nowStr); err != nil {
				return err
			}
			if err := domain.RecomputeSessionSummaryTx(ctx, tx, "ds-doc", sid); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx,
				`UPDATE sessions SET parent_session_id=?, root_session_id=?, is_top_level=? WHERE dataset_id='ds-doc' AND session_id=?`,
				parentSID, rootSID, isTop, sid)
			return err
		}
		if err := seedSess("root-1", "", "root-1", 1, `{"read_paths":["docs/a.md","docs/process/2026-12-15-foo/plan.md",".worktrees/x/AGENTS.md"]}`); err != nil {
			return err
		}
		if err := seedSess("sub-1", "root-1", "root-1", 0, `{"read_paths":["docs/b.md"]}`); err != nil {
			return err
		}
		return seedSess("sub-2", "root-1", "root-1", 0, `{"read_paths":["docs/c.md"]}`)
	}))

	resp := manageJSON[docReadsResponse](t, s, http.MethodGet, "/api/projects/p-doc/doc-reads?tz_offset_min=0", "", http.StatusOK)

	// 1. Verify [P1-1]: dirs["docs"] and ActiveSessions deduplicate parent + 2 subagents by rootKey -> all counts == 1.
	if resp.ActiveSessions30d != 1 || resp.ActiveSessions90d != 1 {
		t.Fatalf("expected active sessions deduplicated by rootKey == 1, got (30d:%d, 90d:%d)", resp.ActiveSessions30d, resp.ActiveSessions90d)
	}
	dirByPath := make(map[string]docReadDirSummary, len(resp.Dirs))
	for _, d := range resp.Dirs {
		dirByPath[d.Path] = d
	}
	docsDir, ok := dirByPath["docs"]
	if !ok {
		t.Fatalf("expected docs in dirs[], got %+v", resp.Dirs)
	}
	if docsDir.RootSessionCount != 1 || docsDir.Sessions30d != 1 || docsDir.Sessions90d != 1 || docsDir.DailySessions[90] != 1 {
		t.Fatalf("expected dirs[docs] deduplicated by rootKey == 1, got %+v", docsDir)
	}

	// 2. Verify [P1-2A]: docs/process/* + !docs/process/README.md folds to ignoredRoot "docs/process",
	// discovers sibling 2026-12-15-bar/other.md, marks dirs["docs/process"].GitIgnored=true,
	// keeps tracked README.md GitIgnored=false, and excludes .DS_Store from ignored_roots.
	if !slices.Contains(resp.IgnoredRoots, "docs/process") {
		t.Fatalf("expected ignored_roots to contain folded docs/process, got %v", resp.IgnoredRoots)
	}
	if slices.Contains(resp.IgnoredRoots, ".DS_Store") {
		t.Fatalf("ignored_roots must not contain non-doc .DS_Store, got %v", resp.IgnoredRoots)
	}
	if procDir, ok := dirByPath["docs/process"]; !ok || !procDir.GitIgnored {
		t.Fatalf("expected dirs[docs/process].GitIgnored=true, got ok=%v dir=%+v", ok, procDir)
	}
	byPath := make(map[string]docReadItem, len(resp.Items))
	for _, it := range resp.Items {
		byPath[it.Path] = it
	}
	if readme, ok := byPath["docs/process/README.md"]; !ok || !readme.ExistsOnDisk || readme.GitIgnored {
		t.Fatalf("expected tracked docs/process/README.md GitIgnored=false, got ok=%v item=%+v", ok, readme)
	}
	if other, ok := byPath["docs/process/2026-12-15-bar/other.md"]; !ok || !other.ExistsOnDisk || !other.GitIgnored {
		t.Fatalf("expected sibling ignored doc docs/process/2026-12-15-bar/other.md discovered with GitIgnored=true, got ok=%v item=%+v", ok, other)
	}

	// 3. Verify [P1-2B]: untracked node_modules and historical .worktrees are hard-excluded in L1 and L2.
	if _, leaked := byPath["node_modules/pkg/README.md"]; leaked {
		t.Fatal("untracked node_modules/pkg/README.md must be hard-excluded")
	}
	if _, leaked := byPath[".worktrees/x/AGENTS.md"]; leaked {
		t.Fatal("historical .worktrees/x/AGENTS.md must be hard-excluded")
	}
	manage(t, s, http.MethodGet, "/api/projects/p-doc/doc-reads/sessions?path=.worktrees/x/AGENTS.md", "", http.StatusBadRequest)
}

func TestDocReadsUnifiedRootSessionContractAcrossAgents(t *testing.T) {
	repoDir := t.TempDir()
	must(t, os.MkdirAll(filepath.Join(repoDir, "docs"), 0o755))
	must(t, os.WriteFile(filepath.Join(repoDir, "AGENTS.md"), []byte("# agents\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(repoDir, "docs", "sub-only.md"), []byte("# sub\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(repoDir, "docs", "grandchild.md"), []byte("# gc\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(repoDir, "docs", "orphan.md"), []byte("# orphan\n"), 0o644))

	s, store := seedDocReadsTestEnv(t, repoDir)
	ctx := t.Context()
	nowUTC := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	s.docReads.now = func() time.Time { return nowUTC }
	nowStr := nowUTC.Format(time.RFC3339)

	must(t, store.WriteTx(ctx, func(tx *sql.Tx) error {
		seed := func(entryID, sid, agentID, parentSID, rootSID string, isTop int, metaJSON string) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO messages(
				entry_id,capture_key,native_idem_key,dataset_id,project_id,session_id,agent_id,user_id,
				kind,delivery_purpose,archive_state,auxiliary_kind,capture_phase,extract_phase,session_end_phase,
				extract_result_unknown,extract_batch_id,extract_attempt_id,extract_ready_at,
				payload_json,meta_json,event_at,updated_at
			) VALUES(?,?,?,'ds-doc','p-doc',?,?,'u-1',
				'capture_qa','archive_only','available','','saved','not_required','',0,'','','',
				'{"content":{"question":"q","answer":"a"}}',?,?,?)`,
				entryID, "ck-"+entryID, "ck-"+entryID, sid, agentID, metaJSON, nowStr, nowStr); err != nil {
				return err
			}
			if err := domain.RecomputeSessionSummaryTx(ctx, tx, "ds-doc", sid); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx,
				`UPDATE sessions SET parent_session_id=?, root_session_id=?, is_top_level=?
				 WHERE dataset_id='ds-doc' AND session_id=? AND agent_id=?`,
				parentSID, rootSID, isTop, sid, agentID)
			return err
		}

		// 1. TraeX/Codex 1-level subagent: root + child both read AGENTS.md; child also reads docs/sub-only.md.
		if err := seed("tx-root", "tx-root-1", "traex", "", "tx-root-1", 1,
			`{"archive_title":"TraeX Root","read_paths":["AGENTS.md"]}`); err != nil {
			return err
		}
		if err := seed("tx-sub", "tx-sub-1", "traex", "tx-root-1", "tx-root-1", 0,
			`{"archive_title":"TraeX Sub","archive_parent_id":"tx-root-1","read_paths":["AGENTS.md","docs/sub-only.md"]}`); err != nil {
			return err
		}

		// 2. Antigravity multi-level subagents (root -> child -> grandchild) + subagent_read_paths on root.
		if err := seed("agy-root", "agy-root-1", "antigravity", "", "agy-root-1", 1,
			`{"archive_title":"AGY Root","read_paths":["AGENTS.md"],"subagent_read_paths":["AGENTS.md"]}`); err != nil {
			return err
		}
		if err := seed("agy-child", "agy-child-1", "antigravity", "agy-root-1", "agy-root-1", 0,
			`{"archive_title":"AGY Child","archive_parent_id":"agy-root-1","read_paths":["AGENTS.md"]}`); err != nil {
			return err
		}
		if err := seed("agy-grand", "agy-grand-1", "antigravity", "agy-child-1", "agy-root-1", 0,
			`{"archive_title":"AGY Grandchild","archive_parent_id":"agy-child-1","read_paths":["AGENTS.md","docs/grandchild.md"]}`); err != nil {
			return err
		}

		// 3. Orphan subagent whose parent session does not exist (like traex standalone review subagent).
		return seed("tx-orphan", "tx-orphan-1", "traex", "missing-parent", "tx-orphan-1", 0,
			`{"archive_title":"Orphan Review","archive_parent_id":"missing-parent","read_paths":["docs/orphan.md"]}`)
	}))

	resp := manageJSON[docReadsResponse](t, s, http.MethodGet, "/api/projects/p-doc/doc-reads?tz_offset_min=0", "", http.StatusOK)

	// Total active root sessions: tx-root-1 + agy-root-1 + tx-orphan-1 = 3 (NOT 6!).
	if resp.ActiveSessions30d != 3 || resp.ActiveSessions90d != 3 {
		t.Fatalf("active sessions = (30d:%d, 90d:%d), want (3, 3)", resp.ActiveSessions30d, resp.ActiveSessions90d)
	}

	byPath := make(map[string]docReadItem, len(resp.Items))
	for _, it := range resp.Items {
		byPath[it.Path] = it
	}
	// AGENTS.md was read by tx-root+tx-sub and agy-root+agy-child+agy-grand -> collapsed to 2 root sessions.
	if it := byPath["AGENTS.md"]; it.Sessions30d != 2 || it.Sessions90d != 2 || it.RootSessionCount != 2 || it.DailySessions[90] != 2 {
		t.Fatalf("AGENTS.md counts mismatch: %+v", it)
	}
	// docs/sub-only.md read only by tx-sub-1 -> 1 root session (tx-root-1).
	if it := byPath["docs/sub-only.md"]; it.Sessions30d != 1 || it.DailySessions[90] != 1 {
		t.Fatalf("docs/sub-only.md counts mismatch: %+v", it)
	}
	// docs/grandchild.md read only by agy-grand-1 -> 1 root session (agy-root-1).
	if it := byPath["docs/grandchild.md"]; it.Sessions30d != 1 || it.DailySessions[90] != 1 {
		t.Fatalf("docs/grandchild.md counts mismatch: %+v", it)
	}
	// docs/orphan.md read by orphan subagent -> falls back to tx-orphan-1 -> 1 session.
	if it := byPath["docs/orphan.md"]; it.Sessions30d != 1 || it.DailySessions[90] != 1 {
		t.Fatalf("docs/orphan.md counts mismatch: %+v", it)
	}

	// Verify docs/ dir summary == 3 (tx-root-1, agy-root-1, tx-orphan-1), matching ActiveSessions30d.
	var docsDir docReadDirSummary
	for _, d := range resp.Dirs {
		if d.Path == "docs" {
			docsDir = d
		}
	}
	if docsDir.Sessions30d != 3 || docsDir.RootSessionCount != 3 || docsDir.DailySessions[90] != 3 {
		t.Fatalf("docs dir summary mismatch: %+v", docsDir)
	}

	// Verify L2 /doc-reads/sessions matches L1 1:1 for every case.
	sessAgents := manageJSON[docReadSessionsResponse](t, s, http.MethodGet,
		"/api/projects/p-doc/doc-reads/sessions?path=AGENTS.md&tz_offset_min=0", "", http.StatusOK)
	if sessAgents.Total != 2 || len(sessAgents.Items) != 2 {
		t.Fatalf("L2 AGENTS.md = %+v, want total=2", sessAgents)
	}
	for _, si := range sessAgents.Items {
		if si.IsSubagent || si.ViaSubagent || len(si.ReadTurns) != 1 || si.ReadTurns[0] != 1 {
			t.Fatalf("L2 AGENTS.md expected direct root session with turn 1, got %+v", si)
		}
	}

	sessSubOnly := manageJSON[docReadSessionsResponse](t, s, http.MethodGet,
		"/api/projects/p-doc/doc-reads/sessions?path=docs/sub-only.md&tz_offset_min=0", "", http.StatusOK)
	if sessSubOnly.Total != 1 || len(sessSubOnly.Items) != 1 || sessSubOnly.Items[0].SessionID != "tx-root-1" || !sessSubOnly.Items[0].ViaSubagent || len(sessSubOnly.Items[0].ReadTurns) != 0 {
		t.Fatalf("L2 docs/sub-only.md = %+v, want collapsed to tx-root-1 with ViaSubagent=true", sessSubOnly)
	}

	sessGrand := manageJSON[docReadSessionsResponse](t, s, http.MethodGet,
		"/api/projects/p-doc/doc-reads/sessions?path=docs/grandchild.md&tz_offset_min=0", "", http.StatusOK)
	if sessGrand.Total != 1 || len(sessGrand.Items) != 1 || sessGrand.Items[0].SessionID != "agy-root-1" || !sessGrand.Items[0].ViaSubagent {
		t.Fatalf("L2 docs/grandchild.md = %+v, want collapsed to agy-root-1 with ViaSubagent=true", sessGrand)
	}

	sessOrphan := manageJSON[docReadSessionsResponse](t, s, http.MethodGet,
		"/api/projects/p-doc/doc-reads/sessions?path=docs/orphan.md&tz_offset_min=0", "", http.StatusOK)
	if sessOrphan.Total != 1 || len(sessOrphan.Items) != 1 || sessOrphan.Items[0].SessionID != "tx-orphan-1" || !sessOrphan.Items[0].IsSubagent || sessOrphan.Items[0].ViaSubagent {
		t.Fatalf("L2 docs/orphan.md = %+v, want fallback to orphan subagent tx-orphan-1 with IsSubagent=true", sessOrphan)
	}
}
