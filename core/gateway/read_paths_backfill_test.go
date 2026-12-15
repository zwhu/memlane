package gateway

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/wire"
	"github.com/zwhu/memlane/kit/agents"
)

func TestTraceReadPathsBackfillOnceRowIDOrderAndIdempotent(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()
	projDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(projDir, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := domain.OpenStore(filepath.Join(tmp, "memlane.sqlite3"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	if err := store.UpsertProject(ctx, domain.Project{
		ID:        "proj-h1",
		DatasetID: "ds-h1",
		Name:      "H1 Repo",
		Aliases:   []string{projDir},
	}, 0); err != nil {
		t.Fatalf("UpsertProject: %v", err)
	}

	// Insert traces & QAs with intentionally scrambled event_at timestamps to prove
	// H1 orders strictly by monotonic row_id within (dataset_id, session_id, agent_id, user_id).
	var qa1RowID, qa2RowID int64
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		ins := func(ck, kind, payload, eventAt string) (int64, error) {
			var id int64
			err := tx.QueryRowContext(ctx,
				`INSERT INTO messages(
					task_id,entry_id,capture_key,native_idem_key,dataset_id,project_id,session_id,agent_id,user_id,
					kind,delivery_purpose,archive_state,auxiliary_kind,capture_phase,extract_phase,session_end_phase,
					extract_result_unknown,extract_batch_id,extract_attempt_id,extract_ready_at,
					payload_json,meta_json,event_at,updated_at
				) VALUES(NULL,?,?,?,'ds-h1','proj-h1','sess-h1','agent-1','user-1',?,'archive_only','available','','saved','not_required','',0,'','','',?,'{}',?,?)
				RETURNING row_id`,
				"e_"+ck, ck, ck, kind, payload, eventAt, eventAt).Scan(&id)
			return id, err
		}

		// Row 1: successful read_file AGENTS.md (belongs to QA 1)
		if _, err := ins("t1", "capture_trace", `{"content":{"origin_function":"read_file","status":"ok","method_params":{"path":"AGENTS.md"}}}`, "2026-12-01T10:05:00Z"); err != nil {
			return err
		}
		// Row 2: PostToolUseFailure trace -> sets seenErrInTurn for QA 1, NOT extracted
		if _, err := ins("t2", "capture_trace", `{"content":{"origin_function":"read_file","event":"PostToolUseFailure","status":"ok","method_params":{"path":"failed_hook.md"}}}`, "2026-12-01T10:04:00Z"); err != nil {
			return err
		}
		// Row 2b: nested method_return_value non-zero exit_code -> failed, NOT extracted
		if _, err := ins("t2b", "capture_trace", `{"content":{"origin_function":"bash","status":"ok","method_params":{"command":"cat bad_nested.md","cwd":"`+projDir+`"},"method_return_value":{"exit_code":2,"output":"No such file"}}}`, "2026-12-01T10:03:30Z"); err != nil {
			return err
		}
		// Row 2c: status="unknown" shell trace -> skipped, NOT extracted
		if _, err := ins("t2c", "capture_trace", `{"content":{"origin_function":"exec_command","status":"unknown","method_params":{"cmd":"cat unknown_status.md","cwd":"`+projDir+`"}}}`, "2026-12-01T10:03:20Z"); err != nil {
			return err
		}
		// Row 3: successful shell cat CONTEXT.md after error -> post_error_read_paths for QA 1
		if _, err := ins("t3", "capture_trace", `{"content":{"origin_function":"bash","status":"ok","method_params":{"command":"cat CONTEXT.md","cwd":"`+projDir+`"}}}`, "2026-12-01T10:03:00Z"); err != nil {
			return err
		}
		// Row 4: QA 1 (with existing FTS trace phrase that must be preserved!)
		var err error
		qa1RowID, err = ins("qa1", "capture_qa", `{"content":{"question":"First Q","answer":"First A"}}`, "2026-12-01T10:01:00Z")
		if err != nil {
			return err
		}
		if err := engine.InsertQASearchChunksTx(ctx, tx, "ds-h1", qa1RowID, "First Q", "First A", "2026-12-01T10:01:00Z"); err != nil {
			return err
		}
		if err := engine.AppendQASearchPhrasesTx(ctx, tx, "ds-h1", qa1RowID, []string{"KEEP_OLD_TRACE_TOKEN"}); err != nil {
			return err
		}
		// Row 5: QA 2
		qa2RowID, err = ins("qa2", "capture_qa", `{"content":{"question":"Second Q","answer":"Second A"}}`, "2026-12-01T10:02:00Z")
		if err != nil {
			return err
		}
		// Row 6: trailing trace after last QA -> must attach to QA 2!
		if _, err := ins("t4", "capture_trace", `{"content":{"origin_function":"read_file","status":"ok","method_params":{"path":"docs/product/roadmap.md"}}}`, "2026-12-01T10:00:00Z"); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed messages: %v", err)
	}

	srv := &Server{store: store}
	touched, err := srv.runTraceReadPathsBackfillOnce(ctx)
	if err != nil {
		t.Fatalf("runTraceReadPathsBackfillOnce: %v", err)
	}
	if !slices.Equal(touched, []string{"ds-h1"}) {
		t.Fatalf("touchedDatasets = %v, want [ds-h1]", touched)
	}

	// Verify QA 1 read_paths, post_error_read_paths, and FTS preservation.
	var meta1Raw string
	if err := store.Reader().QueryRowContext(ctx, `SELECT meta_json FROM messages WHERE row_id=?`, qa1RowID).Scan(&meta1Raw); err != nil {
		t.Fatalf("query qa1: %v", err)
	}
	var meta1 struct {
		ReadPaths          []string `json:"read_paths"`
		PostErrorReadPaths []string `json:"post_error_read_paths"`
	}
	if err := json.Unmarshal([]byte(meta1Raw), &meta1); err != nil {
		t.Fatalf("unmarshal qa1 meta: %v", err)
	}
	if !slices.Equal(meta1.ReadPaths, []string{"AGENTS.md", "CONTEXT.md"}) {
		t.Fatalf("qa1 read_paths = %v, want [AGENTS.md CONTEXT.md]", meta1.ReadPaths)
	}
	if !slices.Equal(meta1.PostErrorReadPaths, []string{"CONTEXT.md"}) {
		t.Fatalf("qa1 post_error_read_paths = %v, want [CONTEXT.md]", meta1.PostErrorReadPaths)
	}

	var phraseExact string
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT phrase_exact_tokens FROM search_chunks WHERE dataset_id='ds-h1' AND source_kind='qa' AND message_row_id=? LIMIT 1`,
		qa1RowID).Scan(&phraseExact); err != nil {
		t.Fatalf("query qa1 search_chunks: %v", err)
	}
	wantOldExact, _ := engine.TokenizeLexical("KEEP_OLD_TRACE_TOKEN")
	wantNewExact, _ := engine.TokenizeLexical("AGENTS.md")
	if len(wantOldExact) == 0 || len(wantNewExact) == 0 ||
		!strings.Contains(phraseExact, wantOldExact[0]) || !strings.Contains(phraseExact, wantNewExact[0]) {
		t.Fatalf("qa1 phrase_exact_tokens = %q, want both %q and %q", phraseExact, wantOldExact, wantNewExact)
	}

	// Verify QA 2 received trailing docs/product/roadmap.md.
	var meta2Raw string
	if err := store.Reader().QueryRowContext(ctx, `SELECT meta_json FROM messages WHERE row_id=?`, qa2RowID).Scan(&meta2Raw); err != nil {
		t.Fatalf("query qa2: %v", err)
	}
	var meta2 struct {
		ReadPaths []string `json:"read_paths"`
	}
	if err := json.Unmarshal([]byte(meta2Raw), &meta2); err != nil {
		t.Fatalf("unmarshal qa2 meta: %v", err)
	}
	if !slices.Equal(meta2.ReadPaths, []string{"docs/product/roadmap.md"}) {
		t.Fatalf("qa2 read_paths = %v, want [docs/product/roadmap.md]", meta2.ReadPaths)
	}

	// Original capture_trace rows must still be untouched (6 rows).
	var traceCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT count(*) FROM messages WHERE kind='capture_trace'`).Scan(&traceCount); err != nil {
		t.Fatalf("count traces: %v", err)
	}
	if traceCount != 6 {
		t.Fatalf("traceCount = %d, want 6", traceCount)
	}

	// Second call must be an O(1) idempotent no-op via ops_records marker.
	touched2, err := srv.runTraceReadPathsBackfillOnce(ctx)
	if err != nil {
		t.Fatalf("second runTraceReadPathsBackfillOnce: %v", err)
	}
	if len(touched2) != 0 {
		t.Fatalf("second call should be no-op, got touched=%v", touched2)
	}
}

func TestHistoryImportsOnDemandEnrichReadPathsWatermarkUpgrade(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	projDir := filepath.Join(home, "work", "memlane-h3")
	if err := os.MkdirAll(projDir, 0o700); err != nil {
		t.Fatal(err)
	}

	store, err := domain.OpenStore(filepath.Join(home, "memlane.sqlite3"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	if err := store.UpsertProject(ctx, domain.Project{
		ID:        "proj-h3",
		DatasetID: "ds-h3",
		Name:      "H3 Repo",
		Aliases:   []string{projDir},
	}, 0); err != nil {
		t.Fatalf("UpsertProject: %v", err)
	}

	// Write a Codex transcript with a direct read_file tool call.
	const sessID = "22222222-3333-4444-8555-666666666666"
	rolloutPath := filepath.Join(home, ".codex", "sessions", "2026", "12", "15", "rollout-"+sessID+".jsonl")
	transcript := strings.Join([]string{
		`{"type":"session_meta","timestamp":"2026-12-15T10:00:00Z","payload":{"id":"` + sessID + `","cwd":"` + projDir + `"}}`,
		`{"timestamp":"2026-12-15T10:00:01Z","type":"event_msg","payload":{"type":"user_message","turn_id":"turn-h3-1","message":"Check AGENTS"}}`,
		`{"timestamp":"2026-12-15T10:00:02Z","type":"response_item","payload":{"type":"function_call","call_id":"c1","name":"Read","arguments":"{\"file_path\":\"AGENTS.md\"}"}}`,
		`{"timestamp":"2026-12-15T10:00:03Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c1","output":"ok"}}`,
		`{"timestamp":"2026-12-15T10:00:04Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-h3-1","last_agent_message":"Checked AGENTS.md."}}`,
	}, "\n") + "\n"
	writeHistoryTestFile(t, rolloutPath, transcript)

	opts := HistoryImportOptions{
		Store: store,
		Discovery: agents.DiscoveryOptions{
			Home:    home,
			Environ: func(string) string { return "" },
		},
	}

	// 1. Run normal import first, then downgrade the watermark to ReadPathsVersion=0
	//    and clear read_paths on the QA row to simulate a pre-Step-2 legacy database.
	if _, err := ExecuteHistoryImport(ctx, opts, wire.HistoryImportRunRequest{ProjectID: "proj-h3"}); err != nil {
		t.Fatalf("initial ExecuteHistoryImport: %v", err)
	}
	wms, err := store.LoadHistoryWatermarks(ctx, "ds-h3", agents.HostCodex)
	if err != nil || len(wms) != 1 {
		t.Fatalf("LoadHistoryWatermarks: len=%d err=%v", len(wms), err)
	}
	legacyWM := wms[0]
	legacyWM.ReadPathsVersion = 0
	if _, err := store.UpsertHistoryWatermark(ctx, legacyWM); err != nil {
		t.Fatalf("downgrade watermark: %v", err)
	}
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE messages SET meta_json=json_remove(meta_json,'$.read_paths','$.post_error_read_paths') WHERE dataset_id='ds-h3'`)
		return err
	}); err != nil {
		t.Fatalf("clear read_paths: %v", err)
	}

	// 2. Normal scan (EnrichReadPaths: false) MUST stay O(1) fast-skip AND report LegacyWatermarksWithoutReadPaths=1!
	scanFast, err := ScanHistoryImports(ctx, opts, wire.HistoryImportScanRequest{ProjectID: "proj-h3"})
	if err != nil {
		t.Fatalf("normal scan: %v", err)
	}
	if scanFast.FilesUnchanged != 1 || scanFast.LegacyWatermarksWithoutReadPaths != 1 || scanFast.EnrichableTurnCount != 0 {
		t.Fatalf("unexpected normal scan result: unchanged=%d legacyWM=%d enrichable=%d",
			scanFast.FilesUnchanged, scanFast.LegacyWatermarksWithoutReadPaths, scanFast.EnrichableTurnCount)
	}

	// 3. On-demand scan (EnrichReadPaths: true) streams from byte 0 and reports EnrichableSessions=1, EnrichableTurnCount=1!
	scanEnrich, err := ScanHistoryImports(ctx, opts, wire.HistoryImportScanRequest{
		ProjectID:       "proj-h3",
		EnrichReadPaths: true,
	})
	if err != nil {
		t.Fatalf("enrich scan: %v", err)
	}
	if scanEnrich.EnrichableSessions != 1 || scanEnrich.EnrichableTurnCount != 1 {
		t.Fatalf("unexpected enrich scan result: sessions=%d turns=%d",
			scanEnrich.EnrichableSessions, scanEnrich.EnrichableTurnCount)
	}

	// 4. ExecuteHistoryImport with EnrichReadPaths=true enriches the existing QA row and upgrades watermark to version 1!
	runResp, err := ExecuteHistoryImport(ctx, opts, wire.HistoryImportRunRequest{
		ProjectID:       "proj-h3",
		EnrichReadPaths: true,
	})
	if err != nil {
		t.Fatalf("enrich run: %v", err)
	}
	if runResp.Run.EnrichedSessions != 1 || runResp.Run.EnrichedTurnCount != 1 || runResp.Run.ImportedQACount != 0 {
		t.Fatalf("unexpected enrich run summary: %+v", runResp.Run)
	}

	var readPathsRaw string
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT coalesce(json_extract(meta_json,'$.read_paths'),'[]') FROM messages WHERE dataset_id='ds-h3' AND kind='capture_qa' LIMIT 1`).
		Scan(&readPathsRaw); err != nil {
		t.Fatalf("query enriched read_paths: %v", err)
	}
	if !slices.Equal(domain.DecodeJSONStringSlice(readPathsRaw), []string{"AGENTS.md"}) {
		t.Fatalf("enriched read_paths = %s, want [AGENTS.md]", readPathsRaw)
	}

	// 5. Subsequent scan sees ReadPathsVersion == 1 -> LegacyWatermarksWithoutReadPaths == 0 and O(1) fast-skip!
	scanAfter, err := ScanHistoryImports(ctx, opts, wire.HistoryImportScanRequest{ProjectID: "proj-h3"})
	if err != nil {
		t.Fatalf("post-enrich scan: %v", err)
	}
	if scanAfter.FilesUnchanged != 1 || scanAfter.LegacyWatermarksWithoutReadPaths != 0 {
		t.Fatalf("unexpected post-enrich scan: unchanged=%d legacyWM=%d",
			scanAfter.FilesUnchanged, scanAfter.LegacyWatermarksWithoutReadPaths)
	}
}

func TestHistoryImportsIncrementalLegacyWatermarkPreservesVersionAndTraceFlag(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	projDir := filepath.Join(home, "work", "memlane-inc")
	if err := os.MkdirAll(projDir, 0o700); err != nil {
		t.Fatal(err)
	}

	store, err := domain.OpenStore(filepath.Join(home, "memlane.sqlite3"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	if err := store.UpsertProject(ctx, domain.Project{
		ID:        "proj-inc",
		DatasetID: "ds-inc",
		Name:      "Inc Repo",
		Aliases:   []string{projDir},
	}, 0); err != nil {
		t.Fatalf("UpsertProject: %v", err)
	}

	const sessID = "33333333-4444-4555-8666-777777777777"
	rolloutPath := filepath.Join(home, ".codex", "sessions", "2026", "12", "15", "rollout-"+sessID+".jsonl")
	turn0Lines := strings.Join([]string{
		`{"type":"session_meta","timestamp":"2026-12-15T10:00:00Z","payload":{"id":"` + sessID + `","cwd":"` + projDir + `"}}`,
		`{"timestamp":"2026-12-15T10:00:01Z","type":"event_msg","payload":{"type":"user_message","turn_id":"turn-inc-0","message":"First turn"}}`,
		`{"timestamp":"2026-12-15T10:00:02Z","type":"response_item","payload":{"type":"function_call","call_id":"c0","name":"Read","arguments":"{\"file_path\":\"AGENTS.md\"}"}}`,
		`{"timestamp":"2026-12-15T10:00:03Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c0","output":"ok"}}`,
		`{"timestamp":"2026-12-15T10:00:04Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-inc-0","last_agent_message":"Done turn 0."}}`,
	}, "\n") + "\n"
	writeHistoryTestFile(t, rolloutPath, turn0Lines)

	opts := HistoryImportOptions{
		Store: store,
		Discovery: agents.DiscoveryOptions{
			Home:    home,
			Environ: func(string) string { return "" },
		},
	}

	// 1. Import Turn 0 with IncludeToolTraces=true, then simulate legacy ReadPathsVersion=0 without read_paths on Turn 0.
	if _, err := ExecuteHistoryImport(ctx, opts, wire.HistoryImportRunRequest{
		ProjectID:         "proj-inc",
		IncludeToolTraces: true,
	}); err != nil {
		t.Fatalf("initial import: %v", err)
	}
	wms, err := store.LoadHistoryWatermarks(ctx, "ds-inc", agents.HostCodex)
	if err != nil || len(wms) != 1 {
		t.Fatalf("LoadHistoryWatermarks: len=%d err=%v", len(wms), err)
	}
	wm := wms[0]
	wm.ReadPathsVersion = 0
	if _, err := store.UpsertHistoryWatermark(ctx, wm); err != nil {
		t.Fatalf("downgrade wm: %v", err)
	}
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE messages SET meta_json=json_remove(meta_json,'$.read_paths') WHERE dataset_id='ds-inc'`)
		return err
	}); err != nil {
		t.Fatalf("clear turn0 read_paths: %v", err)
	}

	// 2. Append Turn 1 and run normal incremental import (EnrichReadPaths: false, IncludeToolTraces: true).
	//    It resumes from curPtr != nil, so ReadPathsVersion MUST stay 0 (Turn 0 was NOT rescanned!).
	turn1Lines := strings.Join([]string{
		`{"timestamp":"2026-12-15T10:05:01Z","type":"event_msg","payload":{"type":"user_message","turn_id":"turn-inc-1","message":"Second turn"}}`,
		`{"timestamp":"2026-12-15T10:05:02Z","type":"response_item","payload":{"type":"function_call","call_id":"c1","name":"Read","arguments":"{\"file_path\":\"CONTEXT.md\"}"}}`,
		`{"timestamp":"2026-12-15T10:05:03Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c1","output":"ok"}}`,
		`{"timestamp":"2026-12-15T10:05:04Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-inc-1","last_agent_message":"Done turn 1."}}`,
	}, "\n") + "\n"
	writeHistoryTestFile(t, rolloutPath, turn0Lines+turn1Lines)

	if _, err := ExecuteHistoryImport(ctx, opts, wire.HistoryImportRunRequest{
		ProjectID:         "proj-inc",
		IncludeToolTraces: true,
	}); err != nil {
		t.Fatalf("incremental import: %v", err)
	}
	wms, err = store.LoadHistoryWatermarks(ctx, "ds-inc", agents.HostCodex)
	if err != nil || len(wms) != 1 {
		t.Fatalf("reload wm after incremental: len=%d err=%v", len(wms), err)
	}
	if wms[0].ReadPathsVersion != 0 {
		t.Fatalf("incremental tail resume must NOT prematurely upgrade ReadPathsVersion to %d", wms[0].ReadPathsVersion)
	}

	// 3. Now run on-demand EnrichReadPaths=true (with IncludeToolTraces: false):
	//    Must rescan from byte 0, enrich Turn 0's AGENTS.md, upgrade ReadPathsVersion=1, AND preserve IncludeToolTraces=true!
	enrichResp, err := ExecuteHistoryImport(ctx, opts, wire.HistoryImportRunRequest{
		ProjectID:         "proj-inc",
		IncludeToolTraces: false,
		EnrichReadPaths:   true,
	})
	if err != nil {
		t.Fatalf("enrich import: %v", err)
	}
	if enrichResp.Run.EnrichedTurnCount != 1 {
		t.Fatalf("expected EnrichedTurnCount=1 for Turn 0, got %d", enrichResp.Run.EnrichedTurnCount)
	}
	wms, err = store.LoadHistoryWatermarks(ctx, "ds-inc", agents.HostCodex)
	if err != nil || len(wms) != 1 {
		t.Fatalf("reload wm after enrich: len=%d err=%v", len(wms), err)
	}
	if wms[0].ReadPathsVersion != domain.HistoryReadPathsVersion || !wms[0].IncludeToolTraces {
		t.Fatalf("expected ReadPathsVersion=%d and IncludeToolTraces=true preserved, got %+v", domain.HistoryReadPathsVersion, wms[0])
	}
}

func TestNewServerZeroBackgroundGoroutineNoShutdownRace(t *testing.T) {
	// Verify NewServer spawns zero background goroutines (no TempDir -wal/-shm
	// cleanup race or sql: database is closed when callers never call Shutdown).
	for i := range 20 {
		dir := t.TempDir()
		store, err := domain.OpenStore(filepath.Join(dir, "store.sqlite3"))
		if err != nil {
			t.Fatalf("iter %d open store: %v", i, err)
		}
		srv, err := NewServer(Config{
			Store:           store,
			Engine:          newFakeEngine(),
			ManagementToken: testManagement,
		})
		if err != nil {
			_ = store.Close()
			t.Fatalf("iter %d NewServer: %v", i, err)
		}
		if srv.historyBgActive.Load() != 0 {
			_ = store.Close()
			t.Fatalf("iter %d: NewServer spawned background work (active=%d)", i, srv.historyBgActive.Load())
		}
		if err := store.Close(); err != nil {
			t.Fatalf("iter %d close store: %v", i, err)
		}
	}
}

func TestLocalTranscriptReadPathsBackfillOnce(t *testing.T) {
	ctx := t.Context()
	homeDir := t.TempDir()
	projDir := filepath.Join(homeDir, "work", "repo")
	must(t, os.MkdirAll(filepath.Join(projDir, "docs"), 0o755))
	must(t, os.WriteFile(filepath.Join(projDir, "AGENTS.md"), []byte("# agents\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(projDir, "docs", "guide.md"), []byte("# guide\n"), 0o644))

	// Create isolated fake Claude Code home with two local JSONL transcripts:
	// 1. "sess-live-1": already exists in sessions (pre-upgrade live session with 0 legacy_history watermarks),
	//    reads AGENTS.md directly AND reads docs/guide.md from a deleted Antigravity Swarm worktree path.
	// 2. "sess-unarchived-99": NOT in sessions -> MUST NOT be imported!
	claudeProjDir := filepath.Join(homeDir, ".claude", "projects", "-tmp-repo")
	must(t, os.MkdirAll(claudeProjDir, 0o755))

	deletedWTPath := filepath.Join(homeDir, ".gemini", "antigravity", "worktrees", "sess-live-1", "swarm-worker-1", "docs", "guide.md")
	liveJSONL := strings.Join([]string{
		`{"type":"user","sessionId":"sess-live-1","cwd":` + jsonString(projDir) + `,"uuid":"u-1","timestamp":"2026-12-10T09:00:00Z","message":{"role":"user","content":"Check AGENTS and guide"}}`,
		`{"type":"assistant","sessionId":"sess-live-1","cwd":` + jsonString(projDir) + `,"uuid":"a-1","timestamp":"2026-12-10T09:00:02Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"call-1","name":"Read","input":{"file_path":` + jsonString(filepath.Join(projDir, "AGENTS.md")) + `}},{"type":"tool_use","id":"call-2","name":"Read","input":{"file_path":` + jsonString(deletedWTPath) + `}}]}}`,
		`{"type":"user","sessionId":"sess-live-1","cwd":` + jsonString(projDir) + `,"uuid":"u-1-res","timestamp":"2026-12-10T09:00:03Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"call-1","content":"# agents"},{"type":"tool_result","tool_use_id":"call-2","content":"# guide"}]}}`,
		`{"type":"assistant","sessionId":"sess-live-1","cwd":` + jsonString(projDir) + `,"uuid":"a-2","timestamp":"2026-12-10T09:00:05Z","message":{"role":"assistant","content":[{"type":"text","text":"Checked both docs."}]}}`,
	}, "\n") + "\n"
	must(t, os.WriteFile(filepath.Join(claudeProjDir, "sess-live-1.jsonl"), []byte(liveJSONL), 0o644))

	unarchivedJSONL := strings.Join([]string{
		`{"type":"user","sessionId":"sess-unarchived-99","cwd":` + jsonString(projDir) + `,"uuid":"u-99","timestamp":"2026-12-10T10:00:00Z","message":{"role":"user","content":"Should not import"}}`,
		`{"type":"assistant","sessionId":"sess-unarchived-99","cwd":` + jsonString(projDir) + `,"uuid":"a-99","timestamp":"2026-12-10T10:00:05Z","message":{"role":"assistant","content":[{"type":"text","text":"Never imported"}]}}`,
	}, "\n") + "\n"
	must(t, os.WriteFile(filepath.Join(claudeProjDir, "sess-unarchived-99.jsonl"), []byte(unarchivedJSONL), 0o644))

	store, err := domain.OpenStore(filepath.Join(homeDir, "memlane.sqlite3"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	must(t, store.UpsertProject(ctx, domain.Project{
		ID:        "proj-lt",
		DatasetID: "ds-lt",
		Name:      "LT Repo",
		Aliases:   []string{projDir},
	}, 0))

	// Seed pre-upgrade live session (0 legacy_history watermarks, 1 capture_qa row with empty read_paths).
	var qaRowID int64
	must(t, store.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx,
			`INSERT INTO messages(
				task_id,entry_id,capture_key,native_idem_key,dataset_id,project_id,session_id,agent_id,user_id,
				kind,delivery_purpose,archive_state,auxiliary_kind,capture_phase,extract_phase,session_end_phase,
				extract_result_unknown,extract_batch_id,extract_attempt_id,extract_ready_at,
				payload_json,meta_json,event_at,updated_at
			) VALUES(NULL,'e-lt-1','ck-lt-1','ck-lt-1','ds-lt','proj-lt','sess-live-1','claude-code','u-1',
				'capture_qa','archive_only','available','','saved','not_required','',0,'','','',
				'{"content":{"question":"Check AGENTS and guide","answer":"Checked both docs."}}',
				'{}','2026-12-10T09:00:05Z','2026-12-10T09:00:05Z')
			RETURNING row_id`).Scan(&qaRowID); err != nil {
			return err
		}
		if err := engine.InsertQASearchChunksTx(ctx, tx, "ds-lt", qaRowID, "Check AGENTS and guide", "Checked both docs.", "2026-12-10T09:00:05Z"); err != nil {
			return err
		}
		return domain.RecomputeSessionSummaryTx(ctx, tx, "ds-lt", "sess-live-1")
	}))

	srv, err := NewServer(Config{
		Store:           store,
		Engine:          newFakeEngine(),
		ManagementToken: testManagement,
		DiscoveryOptions: agents.DiscoveryOptions{
			Home:    homeDir,
			Environ: func(string) string { return "" },
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	touched, err := srv.runLocalTranscriptReadPathsBackfillOnce(ctx)
	if err != nil {
		t.Fatalf("runLocalTranscriptReadPathsBackfillOnce: %v", err)
	}
	if !slices.Equal(touched, []string{"ds-lt"}) {
		t.Fatalf("touchedDatasets = %v, want [ds-lt]", touched)
	}

	// Verify existing live QA row received BOTH AGENTS.md and deleted-worktree docs/guide.md.
	var metaRaw string
	must(t, store.Reader().QueryRowContext(ctx, `SELECT meta_json FROM messages WHERE row_id=?`, qaRowID).Scan(&metaRaw))
	var meta struct {
		ReadPaths []string `json:"read_paths"`
	}
	must(t, json.Unmarshal([]byte(metaRaw), &meta))
	if !slices.Equal(meta.ReadPaths, []string{"AGENTS.md", "docs/guide.md"}) {
		t.Fatalf("qa read_paths = %v, want [AGENTS.md docs/guide.md]", meta.ReadPaths)
	}

	// Verify ZERO new sessions were silently imported (sess-unarchived-99 must NOT exist).
	var sessionCount int
	must(t, store.Reader().QueryRowContext(ctx, `SELECT count(*) FROM sessions`).Scan(&sessionCount))
	if sessionCount != 1 {
		t.Fatalf("sessions count = %d, want 1 (must never silently import unarchived sessions)", sessionCount)
	}
	var msgCount int
	must(t, store.Reader().QueryRowContext(ctx, `SELECT count(*) FROM messages`).Scan(&msgCount))
	if msgCount != 1 {
		t.Fatalf("messages count = %d, want 1 (must never insert new messages)", msgCount)
	}

	// Verify idempotency: second run is a no-op and migration key is recorded in ops_records.
	var status string
	must(t, store.Reader().QueryRowContext(ctx,
		`SELECT status FROM ops_records WHERE kind='app_config' AND subject_id=?`,
		localTranscriptReadPathsBackfillMigrationID).Scan(&status))
	if status != "succeeded" {
		t.Fatalf("migration status = %q, want succeeded", status)
	}
	touched2, err := srv.runLocalTranscriptReadPathsBackfillOnce(ctx)
	if err != nil || len(touched2) != 0 {
		t.Fatalf("second run: touched=%v err=%v, want empty/nil", touched2, err)
	}
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestLocalTranscriptBackfillTraceOnlySubagentAndCrossDayParentAlignment(t *testing.T) {
	ctx := t.Context()
	homeDir := t.TempDir()
	projDir := filepath.Join(homeDir, "work", "repo")
	must(t, os.MkdirAll(filepath.Join(projDir, "docs"), 0o755))
	must(t, os.WriteFile(filepath.Join(projDir, "docs", "sub_doc.md"), []byte("# sub doc\n"), 0o644))

	// Local Claude subagent transcript on Day 1 (2026-12-10T09:00:05Z) with 2 QA turns reading docs/sub_doc.md.
	claudeSubDir := filepath.Join(homeDir, ".claude", "projects", "-tmp-repo", "parent-sess-1", "subagents")
	must(t, os.MkdirAll(claudeSubDir, 0o755))
	subJSONL := strings.Join([]string{
		`{"type":"user","sessionId":"sub-trace-only","parentUuid":"parent-sess-1","isSidechain":true,"cwd":` + jsonString(projDir) + `,"uuid":"su-1","timestamp":"2026-12-10T09:00:00Z","message":{"role":"user","content":"Turn 1"}}`,
		`{"type":"assistant","sessionId":"sub-trace-only","parentUuid":"parent-sess-1","isSidechain":true,"cwd":` + jsonString(projDir) + `,"uuid":"sa-1","timestamp":"2026-12-10T09:00:02Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"sc-1","name":"Read","input":{"file_path":` + jsonString(filepath.Join(projDir, "docs", "sub_doc.md")) + `}}]}}`,
		`{"type":"user","sessionId":"sub-trace-only","parentUuid":"parent-sess-1","isSidechain":true,"cwd":` + jsonString(projDir) + `,"uuid":"su-1-r","timestamp":"2026-12-10T09:00:03Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"sc-1","content":"# sub doc"}]}}`,
		`{"type":"assistant","sessionId":"sub-trace-only","parentUuid":"parent-sess-1","isSidechain":true,"cwd":` + jsonString(projDir) + `,"uuid":"sa-2","timestamp":"2026-12-10T09:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Answer 1"}]}}`,
		`{"type":"user","sessionId":"sub-trace-only","parentUuid":"parent-sess-1","isSidechain":true,"cwd":` + jsonString(projDir) + `,"uuid":"su-2","timestamp":"2026-12-10T09:00:05Z","message":{"role":"user","content":"Turn 2"}}`,
		`{"type":"assistant","sessionId":"sub-trace-only","parentUuid":"parent-sess-1","isSidechain":true,"cwd":` + jsonString(projDir) + `,"uuid":"sa-3","timestamp":"2026-12-10T09:00:06Z","message":{"role":"assistant","content":[{"type":"text","text":"Answer 2"}]}}`,
	}, "\n") + "\n"
	must(t, os.WriteFile(filepath.Join(claudeSubDir, "agent-sub-trace-only.jsonl"), []byte(subJSONL), 0o644))

	store, err := domain.OpenStore(filepath.Join(homeDir, "memlane.sqlite3"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	must(t, store.UpsertProject(ctx, domain.Project{
		ID:        "proj-sub",
		DatasetID: "ds-sub",
		Name:      "Sub Repo",
		Aliases:   []string{projDir},
	}, 0))

	// Seed parent session with 2 capture_qa rows across 2 days (Day 1 and Day 2),
	// plus an active subagent session in DB with qa_count=0, trace_count=1!
	var day1ParentQA, day2ParentQA int64
	must(t, store.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx,
			`INSERT INTO messages(
				task_id,entry_id,capture_key,native_idem_key,dataset_id,project_id,session_id,agent_id,user_id,
				kind,delivery_purpose,archive_state,auxiliary_kind,capture_phase,extract_phase,session_end_phase,
				extract_result_unknown,extract_batch_id,extract_attempt_id,extract_ready_at,
				payload_json,meta_json,event_at,updated_at
			) VALUES(NULL,'e-p1','ck-p1','ck-p1','ds-sub','proj-sub','parent-sess-1','claude-code','u-1',
				'capture_qa','archive_only','available','','saved','not_required','',0,'','','',
				'{"content":{"question":"Day 1 Q","answer":"Day 1 A"}}',
				'{}','2026-12-10T09:01:00Z','2026-12-10T09:01:00Z')
			RETURNING row_id`).Scan(&day1ParentQA); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx,
			`INSERT INTO messages(
				task_id,entry_id,capture_key,native_idem_key,dataset_id,project_id,session_id,agent_id,user_id,
				kind,delivery_purpose,archive_state,auxiliary_kind,capture_phase,extract_phase,session_end_phase,
				extract_result_unknown,extract_batch_id,extract_attempt_id,extract_ready_at,
				payload_json,meta_json,event_at,updated_at
			) VALUES(NULL,'e-p2','ck-p2','ck-p2','ds-sub','proj-sub','parent-sess-1','claude-code','u-1',
				'capture_qa','archive_only','available','','saved','not_required','',0,'','','',
				'{"content":{"question":"Day 2 Q","answer":"Day 2 A"}}',
				'{}','2026-12-11T15:00:00Z','2026-12-11T15:00:00Z')
			RETURNING row_id`).Scan(&day2ParentQA); err != nil {
			return err
		}
		if err := domain.RecomputeSessionSummaryTx(ctx, tx, "ds-sub", "parent-sess-1"); err != nil {
			return err
		}
		// Active subagent session with qa_count=0, trace_count=1.
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO messages(
				task_id,entry_id,capture_key,native_idem_key,dataset_id,project_id,session_id,agent_id,user_id,
				kind,delivery_purpose,archive_state,auxiliary_kind,capture_phase,extract_phase,session_end_phase,
				extract_result_unknown,extract_batch_id,extract_attempt_id,extract_ready_at,
				payload_json,meta_json,event_at,updated_at
			) VALUES(NULL,'e-sub-tr','ck-sub-tr','ck-sub-tr','ds-sub','proj-sub','sub-trace-only','claude-code','u-1',
				'capture_trace','archive_only','available','','saved','not_required','',0,'','','',
				'{"content":{"origin_function":"Read","status":"ok"}}',
				'{}','2026-12-10T09:00:02Z','2026-12-10T09:00:02Z')`); err != nil {
			return err
		}
		if err := domain.RecomputeSessionSummaryTx(ctx, tx, "ds-sub", "sub-trace-only"); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			`UPDATE sessions SET parent_session_id='parent-sess-1', root_session_id='parent-sess-1', is_top_level=0
			 WHERE dataset_id='ds-sub' AND session_id='sub-trace-only'`)
		return err
	}))

	srv, err := NewServer(Config{
		Store:           store,
		Engine:          newFakeEngine(),
		ManagementToken: testManagement,
		DiscoveryOptions: agents.DiscoveryOptions{
			Home:    homeDir,
			Environ: func(string) string { return "" },
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	touched, err := srv.runLocalTranscriptReadPathsBackfillOnce(ctx)
	if err != nil {
		t.Fatalf("runLocalTranscriptReadPathsBackfillOnce: %v", err)
	}
	if !slices.Equal(touched, []string{"ds-sub"}) {
		t.Fatalf("touched = %v, want [ds-sub]", touched)
	}

	var day1Sub, day2Sub string
	must(t, store.Reader().QueryRowContext(ctx, `SELECT coalesce(json_extract(meta_json,'$.subagent_read_paths'),'[]') FROM messages WHERE row_id=?`, day1ParentQA).Scan(&day1Sub))
	must(t, store.Reader().QueryRowContext(ctx, `SELECT coalesce(json_extract(meta_json,'$.subagent_read_paths'),'[]') FROM messages WHERE row_id=?`, day2ParentQA).Scan(&day2Sub))
	if !slices.Equal(domain.DecodeJSONStringSlice(day1Sub), []string{"docs/sub_doc.md"}) {
		t.Fatalf("day1 parent subagent_read_paths = %s, want [docs/sub_doc.md]", day1Sub)
	}
	if len(domain.DecodeJSONStringSlice(day2Sub)) != 0 {
		t.Fatalf("day2 parent subagent_read_paths = %s, want empty (must align to Day 1 turn)", day2Sub)
	}
}


