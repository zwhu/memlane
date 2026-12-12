package domain

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestHistoryImportArchiveOnlyColumnsFTSZeroQueueAndEraseTombstone(t *testing.T) {
	s := openTestUnified(t)
	ctx := t.Context()

	must(t, s.UpsertProject(ctx, Project{
		ID:        "proj-hist",
		DatasetID: "ds-hist",
		Name:      "History Project",
		Aliases:   []string{"/tmp/memlane-hist-proj"},
	}, 0))

	wmPath := "/tmp/fake-codex/sessions/2026/12/01/rollout-01.jsonl"
	batch := HistorySessionBatchInput{
		ProjectID: "proj-hist",
		DatasetID: "ds-hist",
		SessionID: "sess-hist-1",
		AgentKind: "codex",
		Title:     "Fix SQLite WAL Size Guard",
		Turns: []HistoryTurnInput{
			{
				MessageID: "turn:1",
				TurnIndex: 0,
				Question:  "<USER_REQUEST>How do we enforce journal_size_limit on WAL databases?</USER_REQUEST>",
				Answer:    "Use privatesqlite.Open with journal_size_limit=4194304 enforced by arch_guard_test.",
				PromptAt:  "2026-12-01T09:00:00Z",
				EventAt:   "2026-12-01T09:00:12Z",
			},
			{
				MessageID: "turn:2",
				TurnIndex: 1,
				Question:  "continue",
				Answer:    "Done.",
				EventAt:   "2026-12-01T09:01:00Z",
			},
			{
				MessageID: "turn:3",
				TurnIndex: 2,
				Question:  "continue",
				Answer:    "Done.",
				EventAt:   "2026-12-01T09:02:00Z",
			},
		},
		Traces: []HistoryTraceInput{
			{
				CallID:   "call-rg-1",
				ToolName: "exec_command",
				Status:   "ok",
				Params:   map[string]any{"cmd": "git grep journal_size_limit"},
				Result:   "core/domain/unified_store.go:201",
				EventAt:  "2026-12-01T09:00:05Z",
			},
		},
		Watermark: &HistorySourceWatermark{
			SourcePath:          wmPath,
			FileSize:            4096,
			MtimeNS:             1765000000000000000,
			HeadFingerprint:     "head-sha-01",
			ResumeByteOffset:    4096,
			BoundaryFingerprint: "bound-sha-01",
			NextTurnIndex:       3,
			LastMessageID:       "turn:3",
			LastEventAt:         "2026-12-01T09:02:00Z",
			ImportedQACount:     3,
			ImportedTraceCount:  1,
			LastRunID:           "run-1",
		},
	}

	res, err := s.ImportHistoricalSessionBatch(ctx, batch)
	must(t, err)
	if res.AgentID != "codex" || res.UserID != HistoryLocalUserID {
		t.Fatalf("resolved subject = (%q, %q), want (codex, %q)", res.AgentID, res.UserID, HistoryLocalUserID)
	}
	if res.ImportedQACount != 3 || res.ImportedTraceCount != 1 || res.IndexedQACount != 3 || res.DedupSkippedCount != 0 {
		t.Fatalf("unexpected import counts: %+v", res)
	}

	// 1. Verify exact column states & JSON envelope on messages.
	var taskID sql.NullString
	var entryID, purpose, archiveState, capturePhase, extractPhase, endPhase, payloadJSON, metaJSON string
	var unknown int
	must(t, s.Reader().QueryRowContext(ctx, `SELECT task_id, entry_id, delivery_purpose, archive_state,
		capture_phase, extract_phase, session_end_phase, extract_result_unknown, payload_json, meta_json
		FROM messages WHERE dataset_id='ds-hist' AND session_id='sess-hist-1' AND kind='capture_qa'
		ORDER BY row_id ASC LIMIT 1`).Scan(
		&taskID, &entryID, &purpose, &archiveState, &capturePhase, &extractPhase, &endPhase, &unknown, &payloadJSON, &metaJSON,
	))
	if taskID.Valid {
		t.Fatalf("expected NULL task_id, got %q", taskID.String)
	}
	if !strings.HasPrefix(entryID, "lh_") || len(entryID) != 35 {
		t.Fatalf("entry_id = %q, want lh_<32-hex>", entryID)
	}
	if purpose != "archive_only" || archiveState != "available" || capturePhase != "saved" ||
		extractPhase != "not_required" || endPhase != "" || unknown != 0 {
		t.Fatalf("unexpected message states: purpose=%q archive=%q capture=%q extract=%q end=%q unknown=%d",
			purpose, archiveState, capturePhase, extractPhase, endPhase, unknown)
	}
	var contentExtract sql.NullString
	must(t, s.Reader().QueryRowContext(ctx, `SELECT json_extract(?, '$.content')`, payloadJSON).Scan(&contentExtract))
	if !contentExtract.Valid || !strings.Contains(contentExtract.String, "journal_size_limit") {
		t.Fatalf("payload_json must carry $.content envelope for /api/search substring match: %s", payloadJSON)
	}
	var metaMap map[string]any
	must(t, json.Unmarshal([]byte(metaJSON), &metaMap))
	if metaMap["capture_origin"] != CaptureOriginHistoryImport {
		t.Fatalf("meta_json.capture_origin = %v, want %q", metaMap["capture_origin"], CaptureOriginHistoryImport)
	}
	for _, forbiddenKey := range []string{"capture_created_at", "capture_phase_at", "receipt_updated_at"} {
		if _, present := metaMap[forbiddenKey]; present {
			t.Fatalf("meta_json must omit %q to prevent spoofing live hook activity: %s", forbiddenKey, metaJSON)
		}
	}

	// Trace row must have entry_id='' and 0 search_chunks.
	var traceEntryID string
	var traceRowID int64
	must(t, s.Reader().QueryRowContext(ctx,
		`SELECT row_id, entry_id FROM messages WHERE dataset_id='ds-hist' AND session_id='sess-hist-1' AND kind='capture_trace'`).
		Scan(&traceRowID, &traceEntryID))
	if traceEntryID != "" {
		t.Fatalf("trace entry_id = %q, want empty", traceEntryID)
	}
	var traceChunks int
	must(t, s.Reader().QueryRowContext(ctx,
		`SELECT count(*) FROM search_chunks WHERE dataset_id='ds-hist' AND message_row_id=?`, traceRowID).Scan(&traceChunks))
	if traceChunks != 0 {
		t.Fatalf("expected 0 search_chunks for trace row, got %d", traceChunks)
	}

	// 2. Verify ZERO InboxWorker / NextGatewayWork / ReadInboxWorkSnapshot / MonitorProjectQueues pending work.
	work, err := s.NextGatewayWork(ctx)
	must(t, err)
	if len(work) != 0 {
		t.Fatalf("NextGatewayWork claimed imported rows: %+v", work)
	}
	if _, err := s.ClaimNextInboxItem(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ClaimNextInboxItem err = %v, want ErrNotFound", err)
	}
	snap, err := s.ReadInboxWorkSnapshot(ctx, "proj-hist")
	must(t, err)
	if snap.Pending != 0 || snap.Processing != 0 || snap.Failed != 0 || snap.Unconfirmed != 0 ||
		snap.CapturePending != 0 || snap.ExtractionPending != 0 {
		t.Fatalf("unexpected inbox snapshot for archive_only history import: %+v", snap)
	}
	queues, err := s.MonitorProjectQueues(ctx)
	must(t, err)
	if len(queues) != 1 || queues[0].Pending != 0 || queues[0].Processing != 0 || queues[0].Failed != 0 {
		t.Fatalf("unexpected monitor project queues: %+v", queues)
	}

	// 3. Verify ReadArchivedSessionPage hides ManualState ("") for history_import rows.
	scope := CaptureArchiveScope{DatasetID: "ds-hist", SessionID: "sess-hist-1", AgentID: "codex", UserID: HistoryLocalUserID}
	upper, err := s.ArchivedSessionUpper(ctx, scope)
	must(t, err)
	page, err := s.ReadArchivedSessionPage(ctx, scope, "capture_qa", upper, 10, 0)
	must(t, err)
	if len(page) != 3 {
		t.Fatalf("archived page len = %d, want 3", len(page))
	}
	for i, item := range page {
		if item.ManualState != "" {
			t.Fatalf("turn %d ManualState = %q, want empty for history_import", i, item.ManualState)
		}
	}

	// 4. Verify sessions summary row & FTS5 search hit.
	var sessStatus, sessTitle string
	var qaCount, traceCount int
	must(t, s.Reader().QueryRowContext(ctx,
		`SELECT status, title, qa_count, trace_count FROM sessions WHERE dataset_id='ds-hist' AND session_id='sess-hist-1'`).
		Scan(&sessStatus, &sessTitle, &qaCount, &traceCount))
	if sessStatus != "archived" || sessTitle != "Fix SQLite WAL Size Guard" || qaCount != 3 || traceCount != 1 {
		t.Fatalf("session summary = (%q, %q, qa=%d, trace=%d)", sessStatus, sessTitle, qaCount, traceCount)
	}
	var ftsCount int
	must(t, s.Reader().QueryRowContext(ctx,
		`SELECT count(*) FROM search_fts WHERE search_fts MATCH 'privatesqlite'`).Scan(&ftsCount))
	if ftsCount == 0 {
		t.Fatal("expected FTS5 match for imported historical QA")
	}

	// 5. Re-importing the exact same batch (including two identical "continue"/"Done." turns) is 100% idempotent.
	res2, err := s.ImportHistoricalSessionBatch(ctx, batch)
	must(t, err)
	if res2.ImportedQACount != 0 || res2.ImportedTraceCount != 0 || res2.DedupSkippedCount != 4 {
		t.Fatalf("re-import not idempotent: %+v", res2)
	}

	// 6. EraseCaptureArchive synchronously deletes search_chunks + search_fts, sets complete, and blocks resurrection.
	cleanupState, err := s.EraseCaptureArchive(ctx, scope)
	must(t, err)
	if cleanupState != "complete" {
		t.Fatalf("EraseCaptureArchive state = %q, want complete", cleanupState)
	}
	var remainingChunks, remainingFTS int
	must(t, s.Reader().QueryRowContext(ctx,
		`SELECT count(*) FROM search_chunks WHERE dataset_id='ds-hist'`).Scan(&remainingChunks))
	must(t, s.Reader().QueryRowContext(ctx,
		`SELECT count(*) FROM search_fts WHERE search_fts MATCH 'privatesqlite'`).Scan(&remainingFTS))
	if remainingChunks != 0 || remainingFTS != 0 {
		t.Fatalf("expected 0 remaining FTS chunks after EraseCaptureArchive, got chunks=%d fts=%d", remainingChunks, remainingFTS)
	}
	retirementExec(t, s.Writer(), `INSERT INTO search_fts(search_fts, rank) VALUES('integrity-check', 1)`)

	var sessCleanupState string
	must(t, s.Reader().QueryRowContext(ctx,
		`SELECT status, cache_cleanup_state FROM sessions WHERE dataset_id='ds-hist' AND session_id='sess-hist-1'`).
		Scan(&sessStatus, &sessCleanupState))
	if sessStatus != "deleted" || sessCleanupState != "complete" {
		t.Fatalf("erased session = (status=%q, cleanup=%q), want (deleted, complete)", sessStatus, sessCleanupState)
	}

	// Re-importing an erased session must respect the tombstone and never resurrect it.
	res3, err := s.ImportHistoricalSessionBatch(ctx, batch)
	must(t, err)
	if !res3.TombstoneSkipped || res3.ImportedQACount != 0 || res3.ImportedTraceCount != 0 || res3.Watermark == nil || !res3.Watermark.Tombstoned {
		t.Fatalf("tombstoned re-import result = %+v", res3)
	}
	var availableAfterErase int
	must(t, s.Reader().QueryRowContext(ctx,
		`SELECT count(*) FROM messages WHERE dataset_id='ds-hist' AND session_id='sess-hist-1' AND archive_state='available'`).
		Scan(&availableAfterErase))
	if availableAfterErase != 0 {
		t.Fatalf("tombstoned session resurrected %d messages", availableAfterErase)
	}
}

func TestHistoryImportCrossChannelLiveOverlapAndPiContentDedup(t *testing.T) {
	s := openTestUnified(t)
	ctx := t.Context()

	must(t, s.UpsertProject(ctx, Project{ID: "proj-overlap", DatasetID: "ds-overlap", Name: "Overlap"}, 0))
	must(t, s.UpsertAgent(ctx, Agent{
		ID:            "pi-work",
		Kind:          "pi",
		Name:          "Pi Agent",
		PrincipalID:   "principal-pi",
		DefaultAccess: AccessMaintain,
	}))
	maintain := AccessMaintain
	tr := true
	must(t, s.SetACLOverride(ctx, ACLOverride{
		TargetKind:  "project",
		TargetID:    "proj-overlap",
		AgentID:     "pi-work",
		Access:      &maintain,
		Capture:     &tr,
		AutoProcess: &tr,
	}))

	// Simulate live Hook (/ingest) capturing Turn 2 with a random UUID message_id (Pi host behavior),
	// already delivered & extracted (`extract_phase='succeeded'`, `delivery_purpose='qa'`, `entry_id='live-entry-2'`),
	// plus an active `sessions` row (`status='active'`).
	livePayload := `{"content":{"question":"<USER_REQUEST>\nWhy did FTS5 rebuild fail?\n</USER_REQUEST>","answer":"Because external content rowid mismatched."},"source_meta":{"session_id":"sess-pi-1","context_date":"2026-12-03"}}`
	liveMeta := `{"message_id":"random-uuid-live-turn2","archive_title":"Why did FTS5 rebuild fail?"}`
	_, err := s.InsertMessage(ctx, UnifiedMessage{
		TaskID:               "live-task-2",
		EntryID:              "live-entry-2",
		CaptureKey:           "live-ck-random-2",
		NativeIdempotencyKey: "live-ck-random-2",
		DatasetID:            "ds-overlap",
		ProjectID:            "proj-overlap",
		SessionID:            "sess-pi-1",
		AgentID:              "pi-work",
		UserID:               "principal-pi",
		Kind:                 "capture_qa",
		DeliveryPurpose:      "qa",
		ArchiveState:         "available",
		CapturePhase:         "saved",
		ExtractPhase:         "succeeded",
		PayloadJSON:          livePayload,
		MetaJSON:             liveMeta,
		EventAt:              "2026-12-03T10:05:00.000000+00:00",
	})
	must(t, err)
	// Also seed a live tool trace with random message_id and mark session status='active'.
	liveTracePayload := `{"content":{"origin_function":"bash","status":"ok","method_params":{"command":"go vet ./..."},"method_return_value":"ok","error_message":""}}`
	_, err = s.InsertMessage(ctx, UnifiedMessage{
		TaskID:               "live-task-tr",
		EntryID:              "live-entry-tr",
		CaptureKey:           "live-ck-tr",
		NativeIdempotencyKey: "live-ck-tr",
		DatasetID:            "ds-overlap",
		ProjectID:            "proj-overlap",
		SessionID:            "sess-pi-1",
		AgentID:              "pi-work",
		UserID:               "principal-pi",
		Kind:                 "capture_trace",
		DeliveryPurpose:      "tool_evidence",
		ArchiveState:         "available",
		CapturePhase:         "saved",
		ExtractPhase:         "reviewed_empty",
		PayloadJSON:          liveTracePayload,
		MetaJSON:             `{"message_id":"random-uuid-trace"}`,
		EventAt:              "2026-12-03T10:04:30.000000+00:00",
	})
	must(t, err)
	retirementExec(t, s.Writer(), `UPDATE sessions SET status='active' WHERE dataset_id='ds-overlap' AND session_id='sess-pi-1'`)

	// Now import the historical Pi transcript containing Turn 1 (missing from DB), Turn 2 (already live with random UUID
	// and unwrapped prompt!), Turn 3 (missing from DB), plus the same tool trace + 1 new tool trace.
	res, err := s.ImportHistoricalSessionBatch(ctx, HistorySessionBatchInput{
		DatasetID: "ds-overlap",
		SessionID: "sess-pi-1",
		AgentKind: "pi",
		Turns: []HistoryTurnInput{
			{
				MessageID: "pi-hist-1",
				TurnIndex: 0,
				Question:  "Inspect search_fts DDL.",
				Answer:    "Checked unified_schema.sql.",
				EventAt:   "2026-12-03T10:00:00Z",
			},
			{
				MessageID: "pi-hist-2",
				TurnIndex: 1,
				Question:  "Why did FTS5 rebuild fail?",
				Answer:    "Because external content rowid mismatched.",
				EventAt:   "2026-12-03T10:05:00Z",
			},
			{
				MessageID: "pi-hist-3",
				TurnIndex: 2,
				Question:  "Verify integrity-check.",
				Answer:    "All 28 indexes and FTS5 integrity passed.",
				EventAt:   "2026-12-03T10:10:00Z",
			},
		},
		Traces: []HistoryTraceInput{
			{
				MessageID: "pi-tr-existing",
				ToolName:  "bash",
				Status:    "ok",
				Params:    map[string]any{"command": "go vet ./..."},
				Result:    "ok",
				EventAt:   "2026-12-03T10:04:29Z",
			},
			{
				MessageID: "pi-tr-new",
				CallID:    "call-99",
				ToolName:  "read_file",
				Status:    "ok",
				Params:    map[string]any{"path": "core/domain/unified_schema.sql"},
				Result:    "374 lines",
				EventAt:   "2026-12-03T10:00:10Z",
			},
		},
	})
	must(t, err)

	// Subject must inherit ("pi-work", "principal-pi") from existing live session!
	if res.AgentID != "pi-work" || res.UserID != "principal-pi" {
		t.Fatalf("inherited subject = (%q, %q), want (pi-work, principal-pi)", res.AgentID, res.UserID)
	}
	if res.ImportedQACount != 2 || res.ImportedTraceCount != 1 || res.DedupSkippedCount != 2 {
		t.Fatalf("unexpected overlap import counts: %+v", res)
	}

	// Verify live Turn 2 kept its exact delivery_purpose='qa', extract_phase='succeeded', and entry_id='live-entry-2'.
	var livePurpose, livePhase, liveEntry string
	must(t, s.Reader().QueryRowContext(ctx,
		`SELECT delivery_purpose, extract_phase, entry_id FROM messages WHERE capture_key='live-ck-random-2'`).
		Scan(&livePurpose, &livePhase, &liveEntry))
	if livePurpose != "qa" || livePhase != "succeeded" || liveEntry != "live-entry-2" {
		t.Fatalf("live turn corrupted: purpose=%q phase=%q entry=%q", livePurpose, livePhase, liveEntry)
	}

	// Verify single sessions row with preserved status='active', qa_count=3, trace_count=2.
	var sessRows, qaCount, traceCount int
	var status string
	must(t, s.Reader().QueryRowContext(ctx,
		`SELECT count(*), max(status), max(qa_count), max(trace_count)
		 FROM sessions WHERE dataset_id='ds-overlap' AND session_id='sess-pi-1'`).
		Scan(&sessRows, &status, &qaCount, &traceCount))
	if sessRows != 1 || status != "active" || qaCount != 3 || traceCount != 2 {
		t.Fatalf("sessions summary = (rows=%d, status=%q, qa=%d, trace=%d), want (1, active, 3, 2)",
			sessRows, status, qaCount, traceCount)
	}
}

func TestHistoryImportSubagentBtwHierarchyAndAuxiliaryIsolation(t *testing.T) {
	s := openTestUnified(t)
	ctx := t.Context()

	must(t, s.UpsertProject(ctx, Project{ID: "proj-tree", DatasetID: "ds-tree", Name: "Tree"}, 0))

	// Import child worker subagent BEFORE parent session (out-of-order arrival).
	subRes, err := s.ImportHistoricalSessionBatch(ctx, HistorySessionBatchInput{
		DatasetID:       "ds-tree",
		SessionID:       "agy-child-worker",
		AgentKind:       "antigravity",
		ParentSessionID: "agy-root",
		SubagentRole:    "worker",
		Turns: []HistoryTurnInput{
			{MessageID: "w-1", Question: "Worker slice task needle_subagent_only", Answer: "Worker slice result", EventAt: "2026-12-04T01:02:00Z"},
		},
	})
	must(t, err)
	if subRes.IndexedQACount != 0 || subRes.ImportedQACount != 1 {
		t.Fatalf("non-btw subagent must not index FTS: %+v", subRes)
	}

	// Import /btw side-chat child session (MUST be FTS-indexed!).
	btwRes, err := s.ImportHistoricalSessionBatch(ctx, HistorySessionBatchInput{
		DatasetID:       "ds-tree",
		SessionID:       "agy-child-btw",
		AgentKind:       "antigravity",
		ParentSessionID: "agy-root",
		SubagentRole:    "btw",
		Turns: []HistoryTurnInput{
			{MessageID: "b-1", Question: "Side question needle_btw_searchable", Answer: "Side answer", EventAt: "2026-12-04T01:03:00Z"},
		},
	})
	must(t, err)
	if btwRes.IndexedQACount != 1 {
		t.Fatalf("btw side-chat must be FTS-indexed: %+v", btwRes)
	}

	// Import auxiliary codex_title session (MUST NOT be FTS-indexed!).
	auxRes, err := s.ImportHistoricalSessionBatch(ctx, HistorySessionBatchInput{
		DatasetID:     "ds-tree",
		SessionID:     "agy-aux-title",
		AgentKind:     "antigravity",
		AuxiliaryKind: "codex_title",
		Turns: []HistoryTurnInput{
			{MessageID: "a-1", Question: "Summarize title needle_aux_hidden", Answer: "Short Title", EventAt: "2026-12-04T01:01:30Z"},
		},
	})
	must(t, err)
	if auxRes.IndexedQACount != 0 {
		t.Fatalf("auxiliary codex_title must not index FTS: %+v", auxRes)
	}

	// Now import the parent root session; RecomputeSessionSummaryTx must link both children!
	rootRes, err := s.ImportHistoricalSessionBatch(ctx, HistorySessionBatchInput{
		DatasetID: "ds-tree",
		SessionID: "agy-root",
		AgentKind: "antigravity",
		Turns: []HistoryTurnInput{
			{MessageID: "r-1", Question: "Coordinate swarm needle_root_searchable", Answer: "All slices merged", EventAt: "2026-12-04T01:00:00Z"},
		},
	})
	must(t, err)
	if rootRes.IndexedQACount != 1 {
		t.Fatalf("root session must be FTS-indexed: %+v", rootRes)
	}

	var rootTop, rootChildren, workerTop, workerDepth int
	var workerRoot string
	must(t, s.Reader().QueryRowContext(ctx,
		`SELECT is_top_level, child_count FROM sessions WHERE dataset_id='ds-tree' AND session_id='agy-root'`).
		Scan(&rootTop, &rootChildren))
	must(t, s.Reader().QueryRowContext(ctx,
		`SELECT is_top_level, nesting_depth, root_session_id FROM sessions WHERE dataset_id='ds-tree' AND session_id='agy-child-worker'`).
		Scan(&workerTop, &workerDepth, &workerRoot))
	if rootTop != 1 || rootChildren != 2 || workerTop != 0 || workerDepth != 1 || workerRoot != "agy-root" {
		t.Fatalf("hierarchy mismatch: root=(top=%d, children=%d) worker=(top=%d, depth=%d, root=%q)",
			rootTop, rootChildren, workerTop, workerDepth, workerRoot)
	}

	for _, tc := range []struct {
		token string
		want  int
	}{
		{"needle_root_searchable", 1},
		{"needle_btw_searchable", 1},
		{"needle_subagent_only", 0},
		{"needle_aux_hidden", 0},
	} {
		var hits int
		must(t, s.Reader().QueryRowContext(ctx,
			`SELECT count(DISTINCT c.message_row_id)
			 FROM search_fts JOIN search_chunks c ON c.chunk_rowid=search_fts.rowid
			 WHERE search_fts MATCH ?`, `"`+tc.token+`"`).Scan(&hits))
		if hits != tc.want {
			t.Fatalf("FTS distinct QA match %q = %d, want %d", tc.token, hits, tc.want)
		}
	}
}

func TestHistoryWatermarksRunReceiptsRecoveryAndProjectGuards(t *testing.T) {
	s := openTestUnified(t)
	ctx := t.Context()

	must(t, s.UpsertProject(ctx, Project{ID: "proj-wm", DatasetID: "ds-wm", Name: "Watermark"}, 0))
	must(t, s.UpsertProject(ctx, Project{ID: DefaultProfileID, DatasetID: DefaultProfileDatasetID, Name: DefaultProfileName}, 1))

	// 1. Protected project (ml-user-profiles) must always be rejected.
	_, err := s.ImportHistoricalSessionBatch(ctx, HistorySessionBatchInput{
		DatasetID: DefaultProfileDatasetID,
		SessionID: "s-prof",
		AgentKind: "codex",
		Turns:     []HistoryTurnInput{{Question: "q", Answer: "a"}},
	})
	if !errors.Is(err, ErrProjectProtected) {
		t.Fatalf("protected project err = %v, want ErrProjectProtected", err)
	}

	// 2. Watermark lifecycle: running (auto-attempt=1 -> 2) -> rejected_conflict -> committed + run receipt + recovery.
	srcPath := "/tmp/fake-claude/projects/slug/session-a.jsonl"
	wm1, err := s.UpsertHistoryWatermark(ctx, HistorySourceWatermark{
		DatasetID:  "ds-wm",
		ProjectID:  "proj-wm",
		AgentKind:  "claude_code",
		SourcePath: srcPath,
		Status:     HistoryStatusRunning,
		FileSize:   1024,
	})
	must(t, err)
	if wm1.AttemptCount != 1 || wm1.Status != HistoryStatusRunning {
		t.Fatalf("wm1 = %+v", wm1)
	}

	wm2, err := s.UpsertHistoryWatermark(ctx, HistorySourceWatermark{
		DatasetID:  "ds-wm",
		ProjectID:  "proj-wm",
		AgentKind:  "claude_code",
		SourcePath: srcPath,
		Status:     HistoryStatusRunning,
		FileSize:   2048,
	})
	must(t, err)
	if wm2.AttemptCount != 2 {
		t.Fatalf("expected auto-incremented attempt_count=2, got %d", wm2.AttemptCount)
	}

	run, err := s.SaveHistoryImportRun(ctx, HistoryImportRun{
		RunID:               "run-stale-1",
		ScopeID:             "ds-wm",
		ProjectID:           "proj-wm",
		Trigger:             "api",
		RequestedProjectID:  "proj-wm",
		RequestedAgentKinds: []string{"claude_code"},
		Status:              HistoryStatusRunning,
		FilesScanned:        3,
	})
	must(t, err)
	if run.Status != HistoryStatusRunning || run.AttemptCount != 1 {
		t.Fatalf("saved run = %+v", run)
	}

	// Crash recovery transitions orphaned running watermarks and runs to 'interrupted'.
	recWM, recRuns, err := s.RecoverStaleHistoryImports(ctx, "")
	must(t, err)
	if recWM != 1 || recRuns != 1 {
		t.Fatalf("recovered = (wm=%d, runs=%d), want (1, 1)", recWM, recRuns)
	}
	gotWM, err := s.GetHistoryWatermark(ctx, "ds-wm", "claude_code", srcPath)
	must(t, err)
	if gotWM.Status != HistoryStatusInterrupted || gotWM.ErrorCode != HistoryStatusInterrupted {
		t.Fatalf("recovered watermark = %+v", gotWM)
	}
	gotRun, err := s.GetHistoryImportRun(ctx, "run-stale-1")
	must(t, err)
	if gotRun.Status != HistoryStatusInterrupted || gotRun.FinishedAt == "" {
		t.Fatalf("recovered run = %+v", gotRun)
	}

	// Conflict transition + LatestHistoryImportRuns lookup by project_id.
	_, err = s.UpsertHistoryWatermark(ctx, HistorySourceWatermark{
		DatasetID:        "ds-wm",
		ProjectID:        "proj-wm",
		AgentKind:        "claude_code",
		SourcePath:       srcPath,
		Status:           HistoryStatusRejectedConflict,
		ErrorCode:        "head_fingerprint_mismatch",
		ResumeByteOffset: 0,
	})
	must(t, err)
	watermarks, err := s.LoadHistoryWatermarks(ctx, "ds-wm", "claude_code")
	must(t, err)
	if len(watermarks) != 1 || watermarks[0].Status != HistoryStatusRejectedConflict || watermarks[0].ErrorCode != "head_fingerprint_mismatch" {
		t.Fatalf("loaded watermarks = %+v", watermarks)
	}

	_, err = s.SaveHistoryImportRun(ctx, HistoryImportRun{
		RunID:             "run-ok-2",
		ScopeID:           "global",
		Trigger:           "cli",
		Status:            HistoryStatusSucceeded,
		ImportedQACount:   12,
		TouchedProjectIDs: []string{"proj-wm"},
		TouchedDatasetIDs: []string{"ds-wm"},
	})
	must(t, err)
	runsForProj, err := s.LatestHistoryImportRuns(ctx, "proj-wm", 10)
	must(t, err)
	if len(runsForProj) != 2 || runsForProj[0].RunID != "run-ok-2" {
		t.Fatalf("LatestHistoryImportRuns(proj-wm) = %+v", runsForProj)
	}

	// 3. Unbinding the project mid-import records a durable 'aborted_unbind' watermark without importing rows.
	must(t, s.DeleteProject(ctx, "proj-wm"))
	unbindRes, err := s.ImportHistoricalSessionBatch(ctx, HistorySessionBatchInput{
		DatasetID: "ds-wm",
		SessionID: "sess-after-unbind",
		AgentKind: "claude_code",
		Turns:     []HistoryTurnInput{{Question: "q", Answer: "a"}},
		Watermark: &HistorySourceWatermark{
			SourcePath: "/tmp/fake-claude/projects/slug/session-unbound.jsonl",
			FileSize:   512,
		},
	})
	if !errors.Is(err, ErrConflict) || !unbindRes.AbortedUnbind {
		t.Fatalf("unbound import = (%+v, err=%v), want AbortedUnbind+ErrConflict", unbindRes, err)
	}
	unboundWM, err := s.GetHistoryWatermark(ctx, "ds-wm", "claude_code", "/tmp/fake-claude/projects/slug/session-unbound.jsonl")
	must(t, err)
	if unboundWM.Status != HistoryStatusAbortedUnbind || unboundWM.ErrorCode != "project_unbound" {
		t.Fatalf("expected persisted aborted_unbind watermark, got %+v", unboundWM)
	}
}
