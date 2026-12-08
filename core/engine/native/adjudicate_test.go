package native

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/zwhu/memlane/core/engine"
)

func seedTestMemory(t *testing.T, e *Engine, ds, session, date string, lesson lessonOutput) string {
	t.Helper()
	var id string
	err := e.store.WriteTx(t.Context(), func(tx *sql.Tx) error {
		var err error
		id, err = (sqliteMemoryPublisher{}).PublishLessonTx(t.Context(), tx, ds, session, date, lesson)
		return err
	})
	must(t, err)
	return id
}

func hasDiagnosticCode(diags []engine.ExtractionDiagnostic, code string) bool {
	return slices.ContainsFunc(diags, func(d engine.ExtractionDiagnostic) bool { return d.Code == code })
}

func TestAdjudicationEmptyLibraryAndZeroCandidateFastPath(t *testing.T) {
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "d"}

	t.Run("empty_library_skips_adjudication", func(t *testing.T) {
		var schemas []string
		e, _ := openV30Test(t, completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
			schemas = append(schemas, req.SchemaName)
			if req.SchemaName == "LessonAdjudication" {
				t.Fatalf("unexpected LessonAdjudication call on empty library")
			}
			return `{"lessons":[{"title":"WAL journal limit","statement":"Configure PRAGMA journal_size_limit on WAL databases","why_learned":"Prevents unbounded WAL growth","lesson_type":"convention","state_key":"","source_indices":[1],"search_terms":["journal_size_limit","wal"]}],"entities":[],"edges":[]}`, nil
		}))
		capture(t, e, "d", "", "s1", engine.IngestKindCaptureQA, map[string]any{
			"question": "How should WAL be configured?",
			"answer":   "Configure PRAGMA journal_size_limit on WAL databases.",
		})
		out, err := e.Extract(ctx, engine.ExtractRequest{Scope: scope, Mode: engine.ExtractModeSessions, SessionIDs: []string{"s1"}})
		must(t, err)
		if out.ModelCalls != 1 || len(out.TouchedDocIDs) != 1 || !slices.Equal(schemas, []string{"CodingDistill"}) {
			t.Fatalf("fast path mismatch: calls=%d docs=%v schemas=%v", out.ModelCalls, out.TouchedDocIDs, schemas)
		}
		must(t, e.VerifySearchIndexIntegrity(ctx))
	})

	t.Run("ignores_direct_memory_and_skips_adjudication_when_zero_memory_candidates", func(t *testing.T) {
		var schemas []string
		e, _ := openV30Test(t, completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
			schemas = append(schemas, req.SchemaName)
			if req.SchemaName == "LessonAdjudication" {
				t.Fatalf("LessonAdjudication must not run when only kind=direct matches")
			}
			return `{"lessons":[{"title":"Atomic storage barrier","statement":"Atomic storage barrier commits in one transaction","why_learned":"Observed single tx","lesson_type":"convention","state_key":"","source_indices":[1],"search_terms":["atomic storage barrier"]}]}`, nil
		}))
		// Seed a user-authored direct memory with identical keywords (kind='direct').
		_, err := e.Ingest(ctx, engine.IngestRequest{
			Scope:   scope,
			Kind:    engine.IngestKindDocument,
			Content: "Atomic storage barrier user direct note",
		})
		must(t, err)
		// Seed an unrelated kind='memory' record.
		seedTestMemory(t, e, "d", "old", "2026-12-01", lessonOutput{
			Title:       "Redis pool timeout",
			Statement:   "Redis pool timeout is 5 seconds",
			WhyLearned:  "Config check",
			Type:        "convention",
			SearchTerms: []string{"redis timeout"},
		})

		capture(t, e, "d", "", "s2", engine.IngestKindCaptureQA, map[string]any{
			"question": "How does atomic storage barrier work?",
			"answer":   "Atomic storage barrier commits in one transaction.",
		})
		out, err := e.Extract(ctx, engine.ExtractRequest{Scope: scope, Mode: engine.ExtractModeSessions, SessionIDs: []string{"s2"}})
		must(t, err)
		if out.ModelCalls != 1 || len(out.TouchedDocIDs) != 1 || !slices.Equal(schemas, []string{"CodingDistill"}) {
			t.Fatalf("direct-only fast path mismatch: calls=%d docs=%v schemas=%v", out.ModelCalls, out.TouchedDocIDs, schemas)
		}
		must(t, e.VerifySearchIndexIntegrity(ctx))
	})

	t.Run("zero_hit_fallback_uses_title_and_statement", func(t *testing.T) {
		var adjInput adjudicationInput
		e, _ := openV30Test(t, completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
			switch req.SchemaName {
			case "CodingDistill":
				// Title has zero lexical overlap with existing memory; only Statement mentions "LoCoMo".
				return `{"lessons":[{"title":"闲聊记忆榜不适用纯词法引擎","statement":"LoCoMo 闲聊榜结论不能外推到纯词法代码记忆","why_learned":"实验核验","lesson_type":"constraint","state_key":"","source_indices":[1],"search_terms":[]}]}`, nil
			case "LessonAdjudication":
				must(t, json.Unmarshal([]byte(req.Messages[1].Content), &adjInput))
				return `{"decisions":[{"draft_index":0,"action":"keep","reuse_state_key":"","supersede_ids":[]}]}`, nil
			default:
				return "", fmt.Errorf("unexpected schema %s", req.SchemaName)
			}
		}))
		existingID := seedTestMemory(t, e, "d", "old", "2026-12-01", lessonOutput{
			Title:       "LoCoMo benchmark scope",
			Statement:   "LoCoMo benchmark does not apply directly to code repository memory",
			WhyLearned:  "Audit",
			Type:        "convention",
			SearchTerms: []string{"LoCoMo"},
		})
		capture(t, e, "d", "", "s3", engine.IngestKindCaptureQA, map[string]any{
			"question": "LoCoMo 榜单能直接指导 FTS5 引擎吗？",
			"answer":   "不能，LoCoMo 闲聊榜结论不能外推到纯词法代码记忆。",
		})
		out, err := e.Extract(ctx, engine.ExtractRequest{Scope: scope, Mode: engine.ExtractModeSessions, SessionIDs: []string{"s3"}})
		must(t, err)
		if out.ModelCalls != 2 || len(adjInput.Drafts) != 1 || len(adjInput.CandidatePool) != 1 || len(adjInput.Drafts[0].CandidateIDs) == 0 || adjInput.Drafts[0].CandidateIDs[0] != existingID || adjInput.CandidatePool[0].ID != existingID {
			t.Fatalf("fallback retrieval failed: calls=%d input=%+v", out.ModelCalls, adjInput)
		}
	})

	t.Run("deduplicates_candidate_pool_and_passes_full_statement_above_160_runes", func(t *testing.T) {
		var adjInput adjudicationInput
		longStmt := "StrictHookRelevance 接线补充细节：" + strings.Repeat("验证多词元过滤规则", 30)
		candStmt := "历史背景：" + strings.Repeat("旧检索说明文本", 35)
		e, db := openV30Test(t, completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
			switch req.SchemaName {
			case "CodingDistill":
				return fmt.Sprintf(`{"lessons":[
					{"title":"StrictHookRelevance 规则一","statement":%q,"why_learned":"实测确认","lesson_type":"convention","state_key":"","source_indices":[1],"search_terms":["StrictHookRelevance"]},
					{"title":"StrictHookRelevance 规则二","statement":"StrictHookRelevance 单字查询直接跳过","why_learned":"实测确认","lesson_type":"constraint","state_key":"","source_indices":[1],"search_terms":["StrictHookRelevance"]}
				]}`, longStmt), nil
			case "LessonAdjudication":
				must(t, json.Unmarshal([]byte(req.Messages[1].Content), &adjInput))
				return `{"decisions":[
					{"draft_index":0,"action":"keep","reuse_state_key":"","supersede_ids":[]},
					{"draft_index":1,"action":"keep","reuse_state_key":"","supersede_ids":[]}
				]}`, nil
			default:
				return "", fmt.Errorf("unexpected schema %s", req.SchemaName)
			}
		}))
		sharedID := seedTestMemory(t, e, "d", "old", "2026-12-01", lessonOutput{
			Title:       "StrictHookRelevance 历史说明",
			Statement:   candStmt,
			WhyLearned:  "Audit",
			Type:        "state",
			StateKey:    "footprint:strict-hook",
			SearchTerms: []string{"StrictHookRelevance"},
		})
		capture(t, e, "d", "", "s-pool", engine.IngestKindCaptureQA, map[string]any{
			"question": "StrictHookRelevance 的两条边界是什么？",
			"answer":   longStmt + "；同时单字查询直接跳过。",
		})
		out, err := e.Extract(ctx, engine.ExtractRequest{Scope: scope, Mode: engine.ExtractModeSessions, SessionIDs: []string{"s-pool"}})
		must(t, err)
		if len(adjInput.CandidatePool) != 1 || adjInput.CandidatePool[0].ID != sharedID {
			t.Fatalf("expected 1 deduplicated candidate in pool, got %+v", adjInput.CandidatePool)
		}
		if adjInput.CandidatePool[0].Statement != candStmt {
			t.Fatalf("candidate statement was prematurely truncated: got %d runes, want %d runes", len([]rune(adjInput.CandidatePool[0].Statement)), len([]rune(candStmt)))
		}
		if adjInput.Drafts[0].Statement != longStmt {
			t.Fatalf("draft prompt statement was prematurely truncated: got %d runes, want %d runes", len([]rune(adjInput.Drafts[0].Statement)), len([]rune(longStmt)))
		}
		if !slices.Equal(adjInput.Drafts[0].CandidateIDs, []string{sharedID}) || !slices.Equal(adjInput.Drafts[1].CandidateIDs, []string{sharedID}) {
			t.Fatalf("draft candidate_ids mismatch: %+v", adjInput.Drafts)
		}
		var stored string
		must(t, db.QueryRowContext(ctx, "SELECT content FROM memories WHERE dataset_id='d' AND id=?", out.TouchedDocIDs[0]).Scan(&stored))
		if stored != longStmt {
			t.Fatalf("persisted statement was truncated: got len=%d, want len=%d", len(stored), len(longStmt))
		}
	})
}

func TestAdjudicationDropDuplicateAllWindow(t *testing.T) {
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "d"}
	var adjCalls int
	e, db := openV30Test(t, completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
		switch req.SchemaName {
		case "CodingDistill":
			return `{"lessons":[{"title":"edit_file exact match","statement":"edit_file Target must match whitespace verbatim","why_learned":"Observed edit failure","lesson_type":"pitfall","state_key":"pitfall:edit_file-exact-match","source_indices":[1],"search_terms":["edit_file","Target"]}]}`, nil
		case "LessonAdjudication":
			adjCalls++
			return `{"decisions":[{"draft_index":0,"action":"drop_duplicate","reuse_state_key":"","supersede_ids":[]}]}`, nil
		default:
			return "", fmt.Errorf("unexpected schema %s", req.SchemaName)
		}
	}))
	seedTestMemory(t, e, "d", "s0", "2026-12-01", lessonOutput{
		Title:       "edit_file 逐字匹配",
		Statement:   "edit_file Target 必须与原文件空白逐字匹配",
		WhyLearned:  "Earlier failure",
		Type:        "pitfall",
		StateKey:    "pitfall:edit-file-exact-target-match",
		SearchTerms: []string{"edit_file", "Target"},
	})

	qa := capture(t, e, "d", "", "s1", engine.IngestKindCaptureQA, map[string]any{
		"question": "Why did edit_file fail?",
		"answer":   "edit_file Target must match whitespace verbatim.",
	})
	out, err := e.Extract(ctx, engine.ExtractRequest{Scope: scope, Mode: engine.ExtractModeSessions, SessionIDs: []string{"s1"}})
	must(t, err)
	if !out.OK || len(out.TouchedDocIDs) != 0 || adjCalls != 1 || out.ModelCalls != 2 {
		t.Fatalf("unexpected drop-all result: %+v adjCalls=%d", out, adjCalls)
	}
	var phase string
	must(t, db.QueryRowContext(ctx, "SELECT extract_phase FROM messages WHERE entry_id=?", qa.EntryID).Scan(&phase))
	if phase != "reviewed_empty" {
		t.Fatalf("extract_phase = %q, want reviewed_empty", phase)
	}
	var receiptStatus, docIDs string
	must(t, db.QueryRowContext(ctx, "SELECT status, coalesce(json_extract(payload_json,'$.document_ids'),'') FROM ops_records WHERE kind='extract_group_run' AND scope_id='d'").Scan(&receiptStatus, &docIDs))
	if receiptStatus != "committed" || docIDs != "[]" {
		t.Fatalf("receipt status=%q docIDs=%q", receiptStatus, docIDs)
	}

	// Replay must reuse committed receipt with zero LLM calls.
	replay, err := e.Extract(ctx, engine.ExtractRequest{Scope: scope, Mode: engine.ExtractModeSessions, SessionIDs: []string{"s1"}})
	must(t, err)
	if replay.ModelCalls != 0 || replay.ReusedGroups != 1 || len(replay.TouchedDocIDs) != 0 {
		t.Fatalf("replay mismatch: %+v", replay)
	}
	must(t, e.VerifySearchIndexIntegrity(ctx))
}

func TestAdjudicationSameStateKeyAndCodeAnchorExpansion(t *testing.T) {
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "d"}
	var adjInput adjudicationInput
	e, db := openV30Test(t, completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
		switch req.SchemaName {
		case "CodingDistill":
			// Draft has same state_key as oldStateKeyID and mentions go.mod (basename match with oldAnchorID),
			// with zero other lexical overlap with either existing memory.
			return `{"lessons":[{"title":"Toolchain version note","statement":"go.mod pins Go 1.27.4 for reproducible builds","why_learned":"Verified in CI","lesson_type":"state","state_key":"shared:toolchain","source_indices":[1],"search_terms":[]}]}`, nil
		case "LessonAdjudication":
			must(t, json.Unmarshal([]byte(req.Messages[1].Content), &adjInput))
			// Explicitly choose keep: must NOT blindly SQL-overwrite oldStateKeyID!
			return `{"decisions":[{"draft_index":0,"action":"keep","reuse_state_key":"","supersede_ids":[]}]}`, nil
		default:
			return "", fmt.Errorf("unexpected schema %s", req.SchemaName)
		}
	}))
	oldStateKeyID := seedTestMemory(t, e, "d", "s0", "2026-12-01", lessonOutput{
		Title:      "Unrelated phrasing alpha",
		Statement:  "Completely distinct lexical content beta",
		WhyLearned: "Prior",
		Type:       "state",
		StateKey:   "shared:toolchain",
	})
	oldAnchorID := seedTestMemory(t, e, "d", "s0", "2026-12-01", lessonOutput{
		Title:      "Unrelated anchor gamma",
		Statement:  "Completely distinct lexical content delta",
		WhyLearned: "Prior",
		Type:       "convention",
	})
	must(t, testError(db.ExecContext(ctx, `UPDATE memories SET code_anchors_json='[{"path":"sub/go.mod","blob_sha":"0123456789abcdef0123456789abcdef01234567"}]' WHERE id=?`, oldAnchorID)))

	capture(t, e, "d", "", "s1", engine.IngestKindCaptureQA, map[string]any{
		"question": "Which Go version is pinned?",
		"answer":   "go.mod pins Go 1.27.4 for reproducible builds.",
	})
	out, err := e.Extract(ctx, engine.ExtractRequest{Scope: scope, Mode: engine.ExtractModeSessions, SessionIDs: []string{"s1"}})
	must(t, err)
	if len(out.TouchedDocIDs) != 1 {
		t.Fatalf("touched docs = %v, want 1", out.TouchedDocIDs)
	}
	if len(adjInput.Drafts) != 1 || !slices.Contains(adjInput.Drafts[0].CandidateIDs, oldStateKeyID) || !slices.Contains(adjInput.Drafts[0].CandidateIDs, oldAnchorID) {
		t.Fatalf("expected both same-state_key (%s) and shared-anchor (%s) candidates, got %+v", oldStateKeyID, oldAnchorID, adjInput.Drafts)
	}
	// Because LLM adjudication chose "keep", oldStateKeyID must remain active (no blind SQL overwrite).
	var oldState string
	must(t, db.QueryRowContext(ctx, "SELECT lifecycle_state FROM memories WHERE id=?", oldStateKeyID).Scan(&oldState))
	if oldState != "active" {
		t.Fatalf("same-state_key memory was blindly overwritten despite keep decision: state=%q", oldState)
	}
	must(t, e.VerifySearchIndexIntegrity(ctx))
}

func TestAdjudicationCrossTypeSupersedeAndReuseKeyAndRestore(t *testing.T) {
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "d"}

	var oldPitfallID, oldStateID, oldChangeID string
	e, db := openV30Test(t, completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
		switch req.SchemaName {
		case "CodingDistill":
			return `{"lessons":[{"title":"首轮快查已上线","statement":"普通 Hook 快查已改为仅在会话首轮有效提问触发","why_learned":"代码已落地","lesson_type":"state","state_key":"footprint:first-turn-recall","source_indices":[1],"search_terms":["Hook","首轮快查","触发"]}]}`, nil
		case "LessonAdjudication":
			return fmt.Sprintf(`{"decisions":[{"draft_index":0,"action":"supersede","reuse_state_key":"footprint:hook-trigger-cadence","supersede_ids":[%q,%q,%q]}]}`, oldPitfallID, oldStateID, oldChangeID), nil
		default:
			return "", fmt.Errorf("unexpected schema %s", req.SchemaName)
		}
	}))

	// Seed 3 outdated memories across pitfall (keyed), state (old key), and change (keyless).
	oldPitfallID = seedTestMemory(t, e, "d", "s0", "2026-11-20", lessonOutput{
		Title:       "Hook 每轮触发尚未修复",
		Statement:   "普通 Hook 快查每条消息都触发，尚未修复",
		WhyLearned:  "Bug report",
		Type:        "pitfall",
		StateKey:    "pitfall:hook-every-turn-unfixed",
		SearchTerms: []string{"Hook", "快查", "触发"},
	})
	oldStateID = seedTestMemory(t, e, "d", "s0", "2026-11-21", lessonOutput{
		Title:       "Hook 触发频率现状",
		Statement:   "Hook 快查仍是每条消息触发",
		WhyLearned:  "Observed behavior",
		Type:        "state",
		StateKey:    "footprint:hook-trigger-cadence",
		SearchTerms: []string{"Hook", "触发", "快查"},
	})
	oldChangeID = seedTestMemory(t, e, "d", "s0", "2026-11-22", lessonOutput{
		Title:       "首轮快查方案锁定",
		Statement:   "首轮快查方案已锁定但运行中尚未上线",
		WhyLearned:  "Design review",
		Type:        "change",
		StateKey:    "",
		SearchTerms: []string{"首轮快查", "Hook", "触发"},
	})

	capture(t, e, "d", "", "s1", engine.IngestKindCaptureQA, map[string]any{
		"question": "Hook 快查现在怎么触发？",
		"answer":   "普通 Hook 快查已改为仅在会话首轮有效提问触发。",
	})
	out, err := e.Extract(ctx, engine.ExtractRequest{Scope: scope, Mode: engine.ExtractModeSessions, SessionIDs: []string{"s1"}})
	must(t, err)
	if len(out.TouchedDocIDs) != 1 {
		t.Fatalf("touched docs = %v, want 1", out.TouchedDocIDs)
	}
	newID := out.TouchedDocIDs[0]

	// Verify reused canonical state_key on new memory.
	var newKey string
	must(t, db.QueryRowContext(ctx, "SELECT state_key FROM memories WHERE id=?", newID).Scan(&newKey))
	if newKey != "footprint:hook-trigger-cadence" {
		t.Fatalf("reused state_key = %q, want footprint:hook-trigger-cadence", newKey)
	}

	// Verify all 3 old memories are superseded by newID and purged from search_chunks.
	for _, oldID := range []string{oldPitfallID, oldStateID, oldChangeID} {
		var state, by string
		must(t, db.QueryRowContext(ctx, "SELECT lifecycle_state, coalesce(superseded_by_id,'') FROM memories WHERE id=?", oldID).Scan(&state, &by))
		if state != "superseded" || by != newID {
			t.Fatalf("old memory %s: state=%q superseded_by_id=%q, want superseded by %s", oldID, state, by, newID)
		}
		var chunkCount int
		must(t, db.QueryRowContext(ctx, "SELECT count(*) FROM search_chunks WHERE dataset_id='d' AND memory_id=?", oldID).Scan(&chunkCount))
		if chunkCount != 0 {
			t.Fatalf("old memory %s still has %d search_chunks", oldID, chunkCount)
		}
	}

	// Searching old outdated claim must NOT recall any of the 3 superseded docs.
	hits := search(t, e, engine.SearchModeChunks, "尚未修复 每条消息触发", []engine.Scope{scope}, engine.SearchFilters{Kind: "memory"})
	for _, hit := range hits.Hits {
		if slices.Contains([]string{oldPitfallID, oldStateID, oldChangeID}, hit.DocumentID) {
			t.Fatalf("superseded memory %s was still recalled: %+v", hit.DocumentID, hits.Hits)
		}
	}
	must(t, e.VerifySearchIndexIntegrity(ctx))

	// Verify SyncForgottenIndex restoration path works cleanly on explicitly superseded memory.
	write(t, e, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE memories SET lifecycle_state='active', superseded_by_id=NULL WHERE dataset_id='d' AND id=?", oldPitfallID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE memories SET lifecycle_state='superseded', superseded_by_id=? WHERE dataset_id='d' AND id=?", oldPitfallID, newID); err != nil {
			return err
		}
		return e.SyncForgottenIndex(ctx, tx, "d", oldPitfallID, []string{newID})
	})
	must(t, e.VerifySearchIndexIntegrity(ctx))
	restoredHits := search(t, e, engine.SearchModeChunks, "尚未修复", []engine.Scope{scope}, engine.SearchFilters{Kind: "memory"})
	if len(restoredHits.Hits) == 0 || restoredHits.Hits[0].DocumentID != oldPitfallID {
		t.Fatalf("restored memory not searchable: %+v", restoredHits.Hits)
	}
}

func TestAdjudicationSafetyGuards(t *testing.T) {
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "d"}

	t.Run("hallucinated_targets_and_invalid_reuse_key_blocked", func(t *testing.T) {
		var directID, otherDSID, unrelatedID, validCandID string
		e, db := openV30Test(t, completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
			switch req.SchemaName {
			case "CodingDistill":
				return `{
					"lessons":[
						{"title":"Cache invalidation updated","statement":"Cache invalidation now clears L2 shards","why_learned":"Updated","lesson_type":"state","state_key":"footprint:cache-v2","source_indices":[1],"search_terms":["cache invalidation","shards"]},
						{"title":"Naming convention","statement":"Use snake_case for SQL columns","why_learned":"Style","lesson_type":"convention","state_key":"","source_indices":[1],"search_terms":["cache invalidation","snake_case"]}
					],
					"entities":[],"edges":[]
				}`, nil
			case "LessonAdjudication":
				return fmt.Sprintf(`{"decisions":[
					{"draft_index":0,"action":"supersede","reuse_state_key":"footprint:invented-key","supersede_ids":[%q,%q,%q,"nonexistent-id",%q]},
					{"draft_index":1,"action":"supersede","reuse_state_key":"footprint:cache-v1","supersede_ids":[%q]},
					{"draft_index":99,"action":"drop_duplicate","reuse_state_key":"","supersede_ids":[]},
					{"draft_index":0,"action":"drop_duplicate","reuse_state_key":"","supersede_ids":[]}
				]}`, directID, otherDSID, unrelatedID, validCandID, validCandID), nil
			default:
				return "", fmt.Errorf("unexpected schema %s", req.SchemaName)
			}
		}))
		// Seed another project/dataset.
		execSQL(t, e, "INSERT INTO projects(dataset_id,id,kind,name,created_at,updated_at) VALUES('other','other','project','Other','','')")
		otherDSID = seedTestMemory(t, e, "other", "s0", "2026-12-01", lessonOutput{
			Title:       "Other dataset cache invalidation",
			Statement:   "Cache invalidation in other dataset",
			WhyLearned:  "Other",
			Type:        "state",
			StateKey:    "footprint:other-cache",
			SearchTerms: []string{"cache invalidation"},
		})
		directRes, err := e.Ingest(ctx, engine.IngestRequest{
			Scope:   scope,
			Kind:    engine.IngestKindDocument,
			Content: "User authored cache invalidation note",
		})
		must(t, err)
		directID = directRes.DocumentID
		unrelatedID = seedTestMemory(t, e, "d", "s0", "2026-12-01", lessonOutput{
			Title:       "Unrelated telemetry port",
			Statement:   "Telemetry listens on port 9090",
			WhyLearned:  "Config",
			Type:        "convention",
			SearchTerms: []string{"telemetry", "9090"},
		})
		validCandID = seedTestMemory(t, e, "d", "s0", "2026-12-01", lessonOutput{
			Title:       "Cache invalidation v1",
			Statement:   "Cache invalidation only cleared L1 shards",
			WhyLearned:  "Old impl",
			Type:        "state",
			StateKey:    "footprint:cache-v1",
			SearchTerms: []string{"cache invalidation", "shards"},
		})

		capture(t, e, "d", "", "s1", engine.IngestKindCaptureQA, map[string]any{
			"question": "How did cache invalidation change?",
			"answer":   "Cache invalidation now clears L2 shards, and SQL columns use snake_case.",
		})
		out, err := e.Extract(ctx, engine.ExtractRequest{Scope: scope, Mode: engine.ExtractModeSessions, SessionIDs: []string{"s1"}})
		must(t, err)
		if len(out.TouchedDocIDs) != 2 {
			t.Fatalf("expected both drafts kept (duplicate draft_index=0 takes first), got %v", out.TouchedDocIDs)
		}
		for _, wantCode := range []string{"adjudication_target_invalid", "adjudication_state_key_invalid", "adjudication_index_invalid"} {
			if !hasDiagnosticCode(out.Diagnostics, wantCode) {
				t.Fatalf("missing diagnostic %q in %+v", wantCode, out.Diagnostics)
			}
		}
		// Protected targets must remain active.
		for _, protectedID := range []string{directID, otherDSID, unrelatedID} {
			var state string
			must(t, db.QueryRowContext(ctx, "SELECT lifecycle_state FROM memories WHERE id=?", protectedID).Scan(&state))
			if state != "active" {
				t.Fatalf("protected memory %s was modified to %q", protectedID, state)
			}
		}
		// Valid candidate must be superseded.
		var validState string
		must(t, db.QueryRowContext(ctx, "SELECT lifecycle_state FROM memories WHERE id=?", validCandID).Scan(&validState))
		if validState != "superseded" {
			t.Fatalf("valid candidate %s state = %q, want superseded", validCandID, validState)
		}
		// Convention draft must keep empty state_key even when adjudicator proposed reuse_state_key.
		var convKey string
		must(t, db.QueryRowContext(ctx, "SELECT state_key FROM memories WHERE id=?", out.TouchedDocIDs[1]).Scan(&convKey))
		if convKey != "" {
			t.Fatalf("convention draft got non-empty state_key %q", convKey)
		}
		must(t, e.VerifySearchIndexIntegrity(ctx))
	})

	t.Run("historical_date_inversion_blocked", func(t *testing.T) {
		var newerID string
		e, db := openV30Test(t, completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
			switch req.SchemaName {
			case "CodingDistill":
				return `{"lessons":[{"title":"Old retry policy","statement":"Retry policy used 1 attempt","why_learned":"Historical session","lesson_type":"state","state_key":"footprint:retry-old","source_indices":[1],"search_terms":["retry policy"]}],"entities":[],"edges":[]}`, nil
			case "LessonAdjudication":
				return fmt.Sprintf(`{"decisions":[{"draft_index":0,"action":"supersede","reuse_state_key":"footprint:retry-current","supersede_ids":[%q]}]}`, newerID), nil
			default:
				return "", fmt.Errorf("unexpected schema %s", req.SchemaName)
			}
		}))
		newerID = seedTestMemory(t, e, "d", "s-new", "2026-02-01", lessonOutput{
			Title:       "Current retry policy",
			Statement:   "Retry policy uses exponential backoff",
			WhyLearned:  "New fix",
			Type:        "state",
			StateKey:    "footprint:retry-current",
			SearchTerms: []string{"retry policy"},
		})

		// Ingest an older historical QA with context_date = 2026-01-01.
		_, err := e.Ingest(ctx, engine.IngestRequest{
			Scope: scope,
			Kind:  engine.IngestKindCaptureQA,
			SourceMeta: engine.SourceMeta{
				SessionID:   "s-old",
				ContextDate: "2026-01-01",
			},
			Content: map[string]any{
				"question": "What was the retry policy?",
				"answer":   "Retry policy used 1 attempt.",
			},
		})
		must(t, err)

		out, err := e.Extract(ctx, engine.ExtractRequest{Scope: scope, Mode: engine.ExtractModeSessions, SessionIDs: []string{"s-old"}})
		must(t, err)
		if !hasDiagnosticCode(out.Diagnostics, "adjudication_date_inversion") || !hasDiagnosticCode(out.Diagnostics, "adjudication_state_key_invalid") {
			t.Fatalf("expected date_inversion + state_key_invalid diagnostics, got %+v", out.Diagnostics)
		}
		var state string
		must(t, db.QueryRowContext(ctx, "SELECT lifecycle_state FROM memories WHERE id=?", newerID).Scan(&state))
		if state != "active" {
			t.Fatalf("newer memory %s was wrongly superseded: %q", newerID, state)
		}
		// Also verify DB-level PublishLessonTx rejects date inversion directly.
		seedTestMemory(t, e, "d", "s-direct-old", "2026-01-01", lessonOutput{
			Title:        "Direct old backfill",
			Statement:    "Backfill attempt should not displace newer memory",
			WhyLearned:   "Backfill",
			Type:         "change",
			SupersedeIDs: []string{newerID},
		})
		must(t, db.QueryRowContext(ctx, "SELECT lifecycle_state FROM memories WHERE id=?", newerID).Scan(&state))
		if state != "active" {
			t.Fatalf("DB-level date inversion failed: newer memory state=%q", state)
		}
		must(t, e.VerifySearchIndexIntegrity(ctx))
	})

	t.Run("schema_invalid_falls_back_to_keep", func(t *testing.T) {
		adjCalls := 0
		e, _ := openV30Test(t, completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
			switch req.SchemaName {
			case "CodingDistill":
				return `{"lessons":[{"title":"WAL checkpoint","statement":"WAL checkpoint runs on close","why_learned":"Verified","lesson_type":"convention","state_key":"","source_indices":[1],"search_terms":["WAL checkpoint"]}],"entities":[],"edges":[]}`, nil
			case "LessonAdjudication":
				adjCalls++
				// Simulate legacy stub returning {"lessons":[]} instead of {"decisions":[]}.
				return `{"lessons":[]}`, nil
			default:
				return "", fmt.Errorf("unexpected schema %s", req.SchemaName)
			}
		}))
		seedTestMemory(t, e, "d", "s0", "2026-12-01", lessonOutput{
			Title:       "WAL checkpoint earlier",
			Statement:   "WAL checkpoint truncates log",
			WhyLearned:  "Prior",
			Type:        "convention",
			SearchTerms: []string{"WAL checkpoint"},
		})
		capture(t, e, "d", "", "s1", engine.IngestKindCaptureQA, map[string]any{
			"question": "When does WAL checkpoint run?",
			"answer":   "WAL checkpoint runs on close.",
		})
		out, err := e.Extract(ctx, engine.ExtractRequest{Scope: scope, Mode: engine.ExtractModeSessions, SessionIDs: []string{"s1"}})
		must(t, err)
		if adjCalls != 2 {
			t.Fatalf("expected 1 retry (2 calls) on schema invalid, got %d", adjCalls)
		}
		if len(out.TouchedDocIDs) != 1 {
			t.Fatalf("fallback keep must preserve Pass 1 draft, got %v", out.TouchedDocIDs)
		}
		if !slices.ContainsFunc(out.Diagnostics, func(d engine.ExtractionDiagnostic) bool {
			return d.Code == "adjudication_fallback_keep" && d.Field == "decisions"
		}) {
			t.Fatalf("missing adjudication_fallback_keep diagnostic: %+v", out.Diagnostics)
		}
		must(t, e.VerifySearchIndexIntegrity(ctx))
	})

	t.Run("rate_limit_and_cancel_propagate_error", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			err  error
		}{
			{
				name: "rate_limit",
				err:  &engine.EngineError{StatusCode: 429, Code: "rate_limited", Message: "too many requests", Err: engine.ErrUnavailable},
			},
			{
				name: "context_canceled",
				err:  context.Canceled,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				e, _ := openV30Test(t, completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
					if req.SchemaName == "LessonAdjudication" {
						return "", tc.err
					}
					return `{"lessons":[{"title":"Queue backoff","statement":"Queue backoff retries transient errors","why_learned":"Verified","lesson_type":"convention","state_key":"","source_indices":[1],"search_terms":["queue backoff"]}],"entities":[],"edges":[]}`, nil
				}))
				seedTestMemory(t, e, "d", "s0", "2026-12-01", lessonOutput{
					Title:       "Queue backoff earlier",
					Statement:   "Queue backoff handles 429",
					WhyLearned:  "Prior",
					Type:        "convention",
					SearchTerms: []string{"queue backoff"},
				})
				capture(t, e, "d", "", "s1", engine.IngestKindCaptureQA, map[string]any{
					"question": "How does queue backoff work?",
					"answer":   "Queue backoff retries transient errors.",
				})
				out, err := e.Extract(ctx, engine.ExtractRequest{Scope: scope, Mode: engine.ExtractModeSessions, SessionIDs: []string{"s1"}})
				if !errors.Is(err, tc.err) {
					t.Fatalf("error = %v, want %v", err, tc.err)
				}
				if out.OK || len(out.TouchedDocIDs) != 0 {
					t.Fatalf("transient error must not publish drafts: %+v", out)
				}
			})
		}
	})

	t.Run("empty_context_date_blocks_future_candidate_and_empty_date_publish", func(t *testing.T) {
		var futureID string
		e, db := openV30Test(t, completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
			switch req.SchemaName {
			case "CodingDistill":
				return `{"lessons":[{"title":"Current schedule rule","statement":"Schedule runs every 30 minutes","why_learned":"Verified today","lesson_type":"state","state_key":"footprint:current-rule","source_indices":[1],"search_terms":["schedule rule"]}],"entities":[],"edges":[]}`, nil
			case "LessonAdjudication":
				return fmt.Sprintf(`{"decisions":[{"draft_index":0,"action":"supersede","reuse_state_key":"footprint:future-rule","supersede_ids":[%q]}]}`, futureID), nil
			default:
				return "", fmt.Errorf("unexpected schema %s", req.SchemaName)
			}
		}))
		futureID = seedTestMemory(t, e, "d", "s-future", "2099-01-01", lessonOutput{
			Title:       "Future schedule rule",
			Statement:   "Schedule runs every 5 minutes in 2099",
			WhyLearned:  "Future record",
			Type:        "state",
			StateKey:    "footprint:future-rule",
			SearchTerms: []string{"schedule rule"},
		})

		// Capture QA without ContextDate so window.SessionDate is empty and must resolve to today.
		capture(t, e, "d", "", "s-no-date", engine.IngestKindCaptureQA, map[string]any{
			"question": "How often does schedule run?",
			"answer":   "Schedule runs every 30 minutes.",
		})
		out, err := e.Extract(ctx, engine.ExtractRequest{Scope: scope, Mode: engine.ExtractModeSessions, SessionIDs: []string{"s-no-date"}})
		must(t, err)
		if len(out.TouchedDocIDs) != 1 {
			t.Fatalf("touched docs = %v, want 1", out.TouchedDocIDs)
		}
		if !hasDiagnosticCode(out.Diagnostics, "adjudication_date_inversion") || !hasDiagnosticCode(out.Diagnostics, "adjudication_state_key_invalid") {
			t.Fatalf("expected date_inversion + state_key_invalid diagnostics, got %+v", out.Diagnostics)
		}
		var futureState string
		must(t, db.QueryRowContext(ctx, "SELECT lifecycle_state FROM memories WHERE id=?", futureID).Scan(&futureState))
		if futureState != "active" {
			t.Fatalf("future candidate %s was modified to %q, want active", futureID, futureState)
		}
		var newState, newKey string
		must(t, db.QueryRowContext(ctx, "SELECT lifecycle_state, state_key FROM memories WHERE id=?", out.TouchedDocIDs[0]).Scan(&newState, &newKey))
		if newState != "active" || newKey != "footprint:current-rule" {
			t.Fatalf("new memory corrupted: state=%q key=%q", newState, newKey)
		}

		// Direct PublishLessonTx with empty date must NOT supersede a dated future memory.
		seedTestMemory(t, e, "d", "s-empty-date-direct", "", lessonOutput{
			Title:        "Empty date direct publish",
			Statement:    "Empty date must not displace dated memory",
			WhyLearned:   "Guard check",
			Type:         "change",
			SupersedeIDs: []string{futureID},
		})
		must(t, db.QueryRowContext(ctx, "SELECT lifecycle_state FROM memories WHERE id=?", futureID).Scan(&futureState))
		if futureState != "active" {
			t.Fatalf("direct empty-date publish displaced dated memory: state=%q", futureState)
		}
		must(t, e.VerifySearchIndexIntegrity(ctx))
	})

	t.Run("cross_type_supersede_rejects_mismatched_reuse_state_key", func(t *testing.T) {
		var oldPitfallID string
		e, db := openV30Test(t, completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
			switch req.SchemaName {
			case "CodingDistill":
				return `{"lessons":[{"title":"Pi failure settlement updated","statement":"FaultModelFailed now retries via retry_backoff","why_learned":"Fixed in inbox_worker","lesson_type":"state","state_key":"footprint:pi-failure-settlement","source_indices":[1],"search_terms":["FaultModelFailed","retry_backoff"]}],"entities":[],"edges":[]}`, nil
			case "LessonAdjudication":
				return fmt.Sprintf(`{"decisions":[{"draft_index":0,"action":"supersede","reuse_state_key":"pitfall:fault-model-failed-no-retry","supersede_ids":[%q]}]}`, oldPitfallID), nil
			default:
				return "", fmt.Errorf("unexpected schema %s", req.SchemaName)
			}
		}))
		oldPitfallID = seedTestMemory(t, e, "d", "s0", "2026-12-01", lessonOutput{
			Title:       "FaultModelFailed zero retry pitfall",
			Statement:   "FaultModelFailed previously collapsed to failed_permanent without retry",
			WhyLearned:  "Earlier bug",
			Type:        "pitfall",
			StateKey:    "pitfall:fault-model-failed-no-retry",
			SearchTerms: []string{"FaultModelFailed", "retry_backoff"},
		})

		capture(t, e, "d", "", "s1", engine.IngestKindCaptureQA, map[string]any{
			"question": "How is FaultModelFailed settled now?",
			"answer":   "FaultModelFailed now retries via retry_backoff.",
		})
		out, err := e.Extract(ctx, engine.ExtractRequest{Scope: scope, Mode: engine.ExtractModeSessions, SessionIDs: []string{"s1"}})
		must(t, err)
		if len(out.TouchedDocIDs) != 1 {
			t.Fatalf("touched docs = %v, want 1", out.TouchedDocIDs)
		}
		if !hasDiagnosticCode(out.Diagnostics, "adjudication_state_key_invalid") {
			t.Fatalf("expected adjudication_state_key_invalid diagnostic, got %+v", out.Diagnostics)
		}
		var oldState, oldBy string
		must(t, db.QueryRowContext(ctx, "SELECT lifecycle_state, coalesce(superseded_by_id,'') FROM memories WHERE id=?", oldPitfallID).Scan(&oldState, &oldBy))
		if oldState != "superseded" || oldBy != out.TouchedDocIDs[0] {
			t.Fatalf("old pitfall state=%q superseded_by_id=%q, want superseded by %s", oldState, oldBy, out.TouchedDocIDs[0])
		}
		var newKey string
		must(t, db.QueryRowContext(ctx, "SELECT state_key FROM memories WHERE id=?", out.TouchedDocIDs[0]).Scan(&newKey))
		if newKey != "footprint:pi-failure-settlement" {
			t.Fatalf("new state key polluted to %q, want footprint:pi-failure-settlement", newKey)
		}
		must(t, e.VerifySearchIndexIntegrity(ctx))
	})

	t.Run("explicit_keep_preserves_db_state_key_and_omitted_draft_falls_back_to_supersede", func(t *testing.T) {
		t.Run("explicit_keep_preserves_existing_db_state_key", func(t *testing.T) {
			e, db := openV30Test(t, completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
				switch req.SchemaName {
				case "CodingDistill":
					return `{"lessons":[
						{"title":"Secondary channel note","statement":"Internal mirror also tracks beta channel","why_learned":"Parallel channel","lesson_type":"state","state_key":"deploy:channel","source_indices":[1],"search_terms":["deploy channel"]}
					]}`, nil
				case "LessonAdjudication":
					return `{"decisions":[{"draft_index":0,"action":"keep","reuse_state_key":"","supersede_ids":[]}]}`, nil
				default:
					return "", fmt.Errorf("unexpected schema %s", req.SchemaName)
				}
			}))
			existingID := seedTestMemory(t, e, "d", "s0", "2026-12-01", lessonOutput{
				Title:       "Primary deploy channel",
				Statement:   "Production deploy channel is stable",
				WhyLearned:  "Existing policy",
				Type:        "state",
				StateKey:    "deploy:channel",
				SearchTerms: []string{"deploy channel"},
			})

			capture(t, e, "d", "", "s1", engine.IngestKindCaptureQA, map[string]any{
				"question": "Any channel updates?",
				"answer":   "Internal mirror also tracks beta channel.",
			})
			out, err := e.Extract(ctx, engine.ExtractRequest{Scope: scope, Mode: engine.ExtractModeSessions, SessionIDs: []string{"s1"}})
			must(t, err)
			if len(out.TouchedDocIDs) != 1 {
				t.Fatalf("touched docs = %v, want 1", out.TouchedDocIDs)
			}
			var existingState string
			must(t, db.QueryRowContext(ctx, "SELECT lifecycle_state FROM memories WHERE id=?", existingID).Scan(&existingState))
			if existingState != "active" {
				t.Fatalf("existing DB state_key memory was clobbered despite explicit keep: state=%q", existingState)
			}
			must(t, e.VerifySearchIndexIntegrity(ctx))
		})

		t.Run("omitted_draft_falls_back_to_deterministic_state_key_supersede", func(t *testing.T) {
			e, db := openV30Test(t, completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
				switch req.SchemaName {
				case "CodingDistill":
					return `{"lessons":[
						{"title":"Channel switched to beta","statement":"Production deploy channel switched to beta","why_learned":"Release update","lesson_type":"state","state_key":"deploy:channel","source_indices":[1],"search_terms":["deploy channel"]}
					]}`, nil
				case "LessonAdjudication":
					// Omit draft 0 completely so it remains Adjudicated=false.
					return `{"decisions":[]}`, nil
				default:
					return "", fmt.Errorf("unexpected schema %s", req.SchemaName)
				}
			}))
			existingID := seedTestMemory(t, e, "d", "s0", "2026-12-01", lessonOutput{
				Title:       "Primary deploy channel",
				Statement:   "Production deploy channel is stable",
				WhyLearned:  "Existing policy",
				Type:        "state",
				StateKey:    "deploy:channel",
				SearchTerms: []string{"deploy channel"},
			})

			capture(t, e, "d", "", "s1", engine.IngestKindCaptureQA, map[string]any{
				"question": "Any channel updates?",
				"answer":   "Production deploy channel switched to beta.",
			})
			out, err := e.Extract(ctx, engine.ExtractRequest{Scope: scope, Mode: engine.ExtractModeSessions, SessionIDs: []string{"s1"}})
			must(t, err)
			if len(out.TouchedDocIDs) != 1 {
				t.Fatalf("touched docs = %v, want 1", out.TouchedDocIDs)
			}
			var existingState, existingBy string
			must(t, db.QueryRowContext(ctx, "SELECT lifecycle_state, coalesce(superseded_by_id,'') FROM memories WHERE id=?", existingID).Scan(&existingState, &existingBy))
			if existingState != "superseded" || existingBy != out.TouchedDocIDs[0] {
				t.Fatalf("omitted draft did not fall back to state_key supersede: state=%q superseded_by=%q want superseded by %s", existingState, existingBy, out.TouchedDocIDs[0])
			}
			must(t, e.VerifySearchIndexIntegrity(ctx))
		})
	})

	t.Run("intra_batch_duplicate_state_key_supersedes_earlier_draft_without_clobbering_kept_db", func(t *testing.T) {
		e, db := openV30Test(t, completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
			switch req.SchemaName {
			case "CodingDistill":
				return `{"lessons":[
					{"title":"Channel set to canary","statement":"Release channel switched to canary","why_learned":"First step","lesson_type":"state","state_key":"deploy:channel","source_indices":[1],"search_terms":["release channel canary"]},
					{"title":"Channel promoted to stable","statement":"Release channel promoted to stable","why_learned":"Final step","lesson_type":"state","state_key":"deploy:channel","source_indices":[1],"search_terms":["release channel stable"]}
				]}`, nil
			case "LessonAdjudication":
				return `{"decisions":[{"draft_index":0,"action":"keep","reuse_state_key":"","supersede_ids":[]},{"draft_index":1,"action":"keep","reuse_state_key":"","supersede_ids":[]}]}`, nil
			default:
				return "", fmt.Errorf("unexpected schema %s", req.SchemaName)
			}
		}))
		keptDBID := seedTestMemory(t, e, "d", "s0", "2026-12-01", lessonOutput{
			Title:       "Legacy channel baseline",
			Statement:   "Legacy channel baseline kept for reference",
			WhyLearned:  "Historical baseline",
			Type:        "state",
			StateKey:    "deploy:channel",
			SearchTerms: []string{"release channel baseline"},
		})

		capture(t, e, "d", "", "s1", engine.IngestKindCaptureQA, map[string]any{
			"question": "How did release channel evolve today?",
			"answer":   "First switched to canary, then promoted to stable.",
		})
		out, err := e.Extract(ctx, engine.ExtractRequest{Scope: scope, Mode: engine.ExtractModeSessions, SessionIDs: []string{"s1"}})
		must(t, err)
		if len(out.TouchedDocIDs) != 2 {
			t.Fatalf("touched docs = %v, want 2", out.TouchedDocIDs)
		}
		firstDraftID, secondDraftID := out.TouchedDocIDs[0], out.TouchedDocIDs[1]

		var firstState, firstBy, secondState, keptState string
		must(t, db.QueryRowContext(ctx, "SELECT lifecycle_state, coalesce(superseded_by_id,'') FROM memories WHERE id=?", firstDraftID).Scan(&firstState, &firstBy))
		must(t, db.QueryRowContext(ctx, "SELECT lifecycle_state FROM memories WHERE id=?", secondDraftID).Scan(&secondState))
		must(t, db.QueryRowContext(ctx, "SELECT lifecycle_state FROM memories WHERE id=?", keptDBID).Scan(&keptState))
		if firstState != "superseded" || firstBy != secondDraftID {
			t.Fatalf("earlier intra-batch draft state=%q superseded_by=%q, want superseded by %s", firstState, firstBy, secondDraftID)
		}
		if secondState != "active" {
			t.Fatalf("later intra-batch draft state=%q, want active", secondState)
		}
		if keptState != "active" {
			t.Fatalf("LLM-kept existing DB memory was clobbered: state=%q, want active", keptState)
		}
		var firstChunks int
		must(t, db.QueryRowContext(ctx, "SELECT count(*) FROM search_chunks WHERE memory_id=?", firstDraftID).Scan(&firstChunks))
		if firstChunks != 0 {
			t.Fatalf("superseded intra-batch draft still has %d search_chunks", firstChunks)
		}
		must(t, e.VerifySearchIndexIntegrity(ctx))
	})
}

func TestAdjudicationHTTPCompleterFaultClassification(t *testing.T) {
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "d"}

	for _, tc := range []struct {
		name       string
		statusCode int
		wantFault  engine.FaultClass
	}{
		{name: "http_429_rate_limit", statusCode: http.StatusTooManyRequests, wantFault: engine.FaultClass("rate_limited")},
		{name: "http_503_unavailable", statusCode: http.StatusServiceUnavailable, wantFault: engine.FaultClass("unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read request body: %v", err)
				}
				var payload struct {
					ResponseFormat struct {
						JSONSchema struct {
							Name string `json:"name"`
						} `json:"json_schema"`
					} `json:"response_format"`
				}
				_ = json.Unmarshal(body, &payload)
				n := calls.Add(1)
				if n == 1 {
					if payload.ResponseFormat.JSONSchema.Name != "CodingDistill" {
						t.Errorf("first schema = %q, want CodingDistill", payload.ResponseFormat.JSONSchema.Name)
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"id":"req-1","model":"gpt-test","choices":[{"message":{"content":"{\"lessons\":[{\"title\":\"Retry classification\",\"statement\":\"HTTP 429 and 503 must be classified as retryable faults\",\"why_learned\":\"Verified\",\"lesson_type\":\"convention\",\"state_key\":\"\",\"source_indices\":[1],\"search_terms\":[\"retryable faults\"]}]}"}}]}`)
					return
				}
				if payload.ResponseFormat.JSONSchema.Name != "LessonAdjudication" {
					t.Errorf("second schema = %q, want LessonAdjudication", payload.ResponseFormat.JSONSchema.Name)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.statusCode)
				_, _ = io.WriteString(w, `{"error":{"message":"upstream busy"}}`)
			}))
			defer srv.Close()

			e, _ := openV30TestConfig(t, Config{Completer: HTTPCompleter{Client: srv.Client()}})
			_, err := e.ApplyModel(ctx, engine.ApplyModelRequest{
				OperationID: "op-" + tc.name,
				GenerationConfig: map[string]any{
					"mode":     "provider",
					"provider": "openai",
					"endpoint": srv.URL + "/v1",
					"model":    "gpt-test",
					"api_key":  "test-key",
				},
			})
			must(t, err)

			seedTestMemory(t, e, "d", "s0", "2026-12-01", lessonOutput{
				Title:       "Prior retry classification",
				Statement:   "Retryable faults are retried by worker",
				WhyLearned:  "Prior",
				Type:        "convention",
				SearchTerms: []string{"retryable faults"},
			})
			capture(t, e, "d", "", "s1", engine.IngestKindCaptureQA, map[string]any{
				"question": "How should HTTP 429 and 503 be classified?",
				"answer":   "HTTP 429 and 503 must be classified as retryable faults.",
			})

			out, err := e.Extract(ctx, engine.ExtractRequest{Scope: scope, Mode: engine.ExtractModeSessions, SessionIDs: []string{"s1"}})
			if err == nil {
				t.Fatalf("expected error on HTTP %d, got nil", tc.statusCode)
			}
			if got := engine.CompletionFault(err); got != tc.wantFault {
				t.Fatalf("CompletionFault(%v) = %q, want %q", err, got, tc.wantFault)
			}
			if out.OK || len(out.TouchedDocIDs) != 0 || calls.Load() != 2 {
				t.Fatalf("unexpected result: out=%+v calls=%d", out, calls.Load())
			}
		})
	}
}
