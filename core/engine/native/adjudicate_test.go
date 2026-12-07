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
	"github.com/zwhu/memlane/kit/agents/bridge"
)

func seedTestMemory(t *testing.T, e *Engine, ds, session, date string, lesson lessonOutput, graph graphOutput) string {
	t.Helper()
	var id string
	err := e.store.WriteTx(t.Context(), func(tx *sql.Tx) error {
		var err error
		id, err = (sqliteMemoryPublisher{}).PublishLessonTx(t.Context(), tx, ds, session, date, lesson, graph, 0)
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
		if out.ModelCalls != 1 || len(out.TouchedDocIDs) != 1 || !slices.Equal(schemas, []string{"CodingDistillAndGraph"}) {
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
			return `{"lessons":[{"title":"Atomic storage barrier","statement":"Atomic storage barrier commits in one transaction","why_learned":"Observed single tx","lesson_type":"convention","state_key":"","source_indices":[1],"search_terms":["atomic storage barrier"]}],"entities":[],"edges":[]}`, nil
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
		}, graphOutput{})

		capture(t, e, "d", "", "s2", engine.IngestKindCaptureQA, map[string]any{
			"question": "How does atomic storage barrier work?",
			"answer":   "Atomic storage barrier commits in one transaction.",
		})
		out, err := e.Extract(ctx, engine.ExtractRequest{Scope: scope, Mode: engine.ExtractModeSessions, SessionIDs: []string{"s2"}})
		must(t, err)
		if out.ModelCalls != 1 || len(out.TouchedDocIDs) != 1 || !slices.Equal(schemas, []string{"CodingDistillAndGraph"}) {
			t.Fatalf("direct-only fast path mismatch: calls=%d docs=%v schemas=%v", out.ModelCalls, out.TouchedDocIDs, schemas)
		}
		must(t, e.VerifySearchIndexIntegrity(ctx))
	})

	t.Run("zero_hit_fallback_uses_title_and_statement", func(t *testing.T) {
		var adjInput adjudicationInput
		e, _ := openV30Test(t, completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
			switch req.SchemaName {
			case "CodingDistillAndGraph":
				// Title has zero lexical overlap with existing memory; only Statement mentions "LoCoMo".
				return `{"lessons":[{"title":"闲聊记忆榜不适用纯词法引擎","statement":"LoCoMo 闲聊榜结论不能外推到纯词法代码记忆","why_learned":"实验核验","lesson_type":"constraint","state_key":"","source_indices":[1],"search_terms":[]}],"entities":[],"edges":[]}`, nil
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
		}, graphOutput{})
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

	t.Run("deduplicates_candidate_pool_and_preserves_full_persisted_statement", func(t *testing.T) {
		var adjInput adjudicationInput
		longStmt := "StrictHookRelevance 接线补充细节：" + strings.Repeat("验证多词元过滤规则", 30)
		e, db := openV30Test(t, completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
			switch req.SchemaName {
			case "CodingDistillAndGraph":
				return fmt.Sprintf(`{"lessons":[
					{"title":"StrictHookRelevance 规则一","statement":%q,"why_learned":"实测确认","lesson_type":"convention","state_key":"","source_indices":[1],"search_terms":["StrictHookRelevance"]},
					{"title":"StrictHookRelevance 规则二","statement":"StrictHookRelevance 单字查询直接跳过","why_learned":"实测确认","lesson_type":"constraint","state_key":"","source_indices":[1],"search_terms":["StrictHookRelevance"]}
				],"entities":[],"edges":[]}`, longStmt), nil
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
			Statement:   "历史背景：" + strings.Repeat("旧检索说明文本", 35),
			WhyLearned:  "Audit",
			Type:        "state",
			StateKey:    "footprint:strict-hook",
			SearchTerms: []string{"StrictHookRelevance"},
		}, graphOutput{})
		capture(t, e, "d", "", "s-pool", engine.IngestKindCaptureQA, map[string]any{
			"question": "StrictHookRelevance 的两条边界是什么？",
			"answer":   longStmt + "；同时单字查询直接跳过。",
		})
		out, err := e.Extract(ctx, engine.ExtractRequest{Scope: scope, Mode: engine.ExtractModeSessions, SessionIDs: []string{"s-pool"}})
		must(t, err)
		if len(adjInput.CandidatePool) != 1 || adjInput.CandidatePool[0].ID != sharedID {
			t.Fatalf("expected 1 deduplicated candidate in pool, got %+v", adjInput.CandidatePool)
		}
		if len([]rune(adjInput.CandidatePool[0].Statement)) != adjudicationCandidateMaxRunes {
			t.Fatalf("candidate statement runes = %d, want %d", len([]rune(adjInput.CandidatePool[0].Statement)), adjudicationCandidateMaxRunes)
		}
		if len([]rune(adjInput.Drafts[0].Statement)) != adjudicationDraftMaxRunes {
			t.Fatalf("draft prompt statement runes = %d, want %d", len([]rune(adjInput.Drafts[0].Statement)), adjudicationDraftMaxRunes)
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
		case "CodingDistillAndGraph":
			return `{"lessons":[{"title":"edit_file exact match","statement":"edit_file Target must match whitespace verbatim","why_learned":"Observed edit failure","lesson_type":"pitfall","state_key":"pitfall:edit_file-exact-match","source_indices":[1],"search_terms":["edit_file","Target"]}],"entities":[],"edges":[]}`, nil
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
	}, graphOutput{})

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

func TestAdjudicationDropDuplicateMixedWindowGraphRemap(t *testing.T) {
	for _, tc := range []struct {
		name  string
		split bool
	}{
		{name: "combined_schema", split: false},
		{name: "split_schema", split: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			scope := engine.Scope{DatasetID: "d"}
			var graphInput string
			e, db := openV30Test(t, completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
				switch req.SchemaName {
				case "CodingDistillAndGraph":
					if tc.split {
						return "", &engine.EngineError{StatusCode: 400, Code: "response_format_unsupported", Err: engine.ErrInvalidArgument}
					}
					return `{
						"lessons":[
							{"title":"Duplicate hook rule","statement":"Hook recall uses FTS5","why_learned":"Known","lesson_type":"convention","state_key":"","source_indices":[1],"search_terms":["FTS5","hook recall"]},
							{"title":"Graph pruning rule","statement":"GraphEdgeRepo prunes edges on supersede","why_learned":"Verified in code","lesson_type":"convention","state_key":"","source_indices":[1],"search_terms":["GraphEdgeRepo","supersede"]}
						],
						"entities":[
							{"name":"HookRecall","entity_type":"component","summary":"Hook recall","aliases":[]},
							{"name":"FTS5","entity_type":"database","summary":"FTS5 index","aliases":[]},
							{"name":"GraphEdgeRepo","entity_type":"component","summary":"Edge repo","aliases":[]},
							{"name":"GraphEdgesTable","entity_type":"table","summary":"graph_edges","aliases":[]}
						],
						"edges":[
							{"lesson_index":0,"src_name":"HookRecall","src_type":"component","dst_name":"FTS5","dst_type":"database","rel":"queries","fact_text":"HookRecall queries FTS5"},
							{"lesson_index":1,"src_name":"GraphEdgeRepo","src_type":"component","dst_name":"GraphEdgesTable","dst_type":"table","rel":"prunes","fact_text":"GraphEdgeRepo prunes GraphEdgesTable"}
						]
					}`, nil
				case "CodingDistillOnly":
					return `{
						"lessons":[
							{"title":"Duplicate hook rule","statement":"Hook recall uses FTS5","why_learned":"Known","lesson_type":"convention","state_key":"","source_indices":[1],"search_terms":["FTS5","hook recall"]},
							{"title":"Graph pruning rule","statement":"GraphEdgeRepo prunes edges on supersede","why_learned":"Verified in code","lesson_type":"convention","state_key":"","source_indices":[1],"search_terms":["GraphEdgeRepo","supersede"]}
						]
					}`, nil
				case "LessonAdjudication":
					return `{"decisions":[
						{"draft_index":0,"action":"drop_duplicate","reuse_state_key":"","supersede_ids":[]},
						{"draft_index":1,"action":"keep","reuse_state_key":"","supersede_ids":[]}
					]}`, nil
				case "GraphExtraction":
					graphInput = req.Messages[1].Content
					return `{
						"entities":[
							{"name":"GraphEdgeRepo","entity_type":"component","summary":"Edge repo","aliases":[]},
							{"name":"GraphEdgesTable","entity_type":"table","summary":"graph_edges","aliases":[]}
						],
						"edges":[
							{"lesson_index":0,"src_name":"GraphEdgeRepo","src_type":"component","dst_name":"GraphEdgesTable","dst_type":"table","rel":"prunes","fact_text":"GraphEdgeRepo prunes GraphEdgesTable"}
						]
					}`, nil
				default:
					return "", fmt.Errorf("unexpected schema %s", req.SchemaName)
				}
			}))
			seedTestMemory(t, e, "d", "s0", "2026-12-01", lessonOutput{
				Title:       "Hook recall FTS5",
				Statement:   "Hook recall queries search_fts via FTS5",
				WhyLearned:  "Prior session",
				Type:        "convention",
				SearchTerms: []string{"FTS5", "hook recall"},
			}, graphOutput{})

			capture(t, e, "d", "", "s1", engine.IngestKindCaptureQA, map[string]any{
				"question": "How do recall and graph pruning work?",
				"answer":   "Hook recall uses FTS5, and GraphEdgeRepo prunes edges on supersede.",
			})
			out, err := e.Extract(ctx, engine.ExtractRequest{Scope: scope, Mode: engine.ExtractModeSessions, SessionIDs: []string{"s1"}})
			must(t, err)
			if len(out.TouchedDocIDs) != 1 {
				t.Fatalf("touched docs = %v, want 1 surviving doc", out.TouchedDocIDs)
			}
			if hasDiagnosticCode(out.Diagnostics, "graph_edge_invalid") {
				t.Fatalf("unexpected spurious graph_edge_invalid diagnostic: %+v", out.Diagnostics)
			}
			if tc.split && strings.Contains(graphInput, "Duplicate hook rule") {
				t.Fatalf("split GraphExtraction received dropped draft: %s", graphInput)
			}

			// Verify only the surviving edge and its entities exist in DB.
			var edgeCount int
			var factText, sourcesJSON string
			must(t, db.QueryRowContext(ctx, "SELECT count(*) FROM graph_edges WHERE dataset_id='d'").Scan(&edgeCount))
			if edgeCount != 1 {
				t.Fatalf("graph_edges count = %d, want 1", edgeCount)
			}
			must(t, db.QueryRowContext(ctx, "SELECT fact_text, sources_json FROM graph_edges WHERE dataset_id='d'").Scan(&factText, &sourcesJSON))
			if factText != "GraphEdgeRepo prunes GraphEdgesTable" || !strings.Contains(sourcesJSON, out.TouchedDocIDs[0]) {
				t.Fatalf("surviving edge mismatch: fact=%q sources=%s doc=%s", factText, sourcesJSON, out.TouchedDocIDs[0])
			}
			var orphanCount int
			must(t, db.QueryRowContext(ctx, "SELECT count(*) FROM graph_entities WHERE dataset_id='d' AND name IN ('HookRecall','FTS5')").Scan(&orphanCount))
			if orphanCount != 0 {
				t.Fatalf("orphaned entities from dropped draft were persisted: %d", orphanCount)
			}
			must(t, e.VerifySearchIndexIntegrity(ctx))
		})
	}

	t.Run("split_schema_all_dropped_skips_graph_extraction", func(t *testing.T) {
		ctx := t.Context()
		scope := engine.Scope{DatasetID: "d"}
		e, _ := openV30Test(t, completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
			switch req.SchemaName {
			case "CodingDistillAndGraph":
				return "", &engine.EngineError{StatusCode: 400, Code: "response_format_unsupported", Err: engine.ErrInvalidArgument}
			case "CodingDistillOnly":
				return `{"lessons":[{"title":"Duplicate hook rule","statement":"Hook recall uses FTS5","why_learned":"Known","lesson_type":"convention","state_key":"","source_indices":[1],"search_terms":["FTS5","hook recall"]}]}`, nil
			case "LessonAdjudication":
				return `{"decisions":[{"draft_index":0,"action":"drop_duplicate","reuse_state_key":"","supersede_ids":[]}]}`, nil
			case "GraphExtraction":
				t.Fatalf("GraphExtraction should be skipped when adjudication drops all drafts")
				return "", nil
			default:
				return "", fmt.Errorf("unexpected schema %s", req.SchemaName)
			}
		}))
		seedTestMemory(t, e, "d", "s0", "2026-12-01", lessonOutput{
			Title:       "Hook recall FTS5",
			Statement:   "Hook recall queries search_fts via FTS5",
			WhyLearned:  "Prior session",
			Type:        "convention",
			SearchTerms: []string{"FTS5", "hook recall"},
		}, graphOutput{})
		capture(t, e, "d", "", "s1", engine.IngestKindCaptureQA, map[string]any{
			"question": "How does hook recall work?",
			"answer":   "Hook recall uses FTS5.",
		})
		out, err := e.Extract(ctx, engine.ExtractRequest{Scope: scope, Mode: engine.ExtractModeSessions, SessionIDs: []string{"s1"}})
		must(t, err)
		if len(out.TouchedDocIDs) != 0 {
			t.Fatalf("expected 0 touched docs, got %v", out.TouchedDocIDs)
		}
	})
}

func TestAdjudicationCrossTypeSupersedeAndReuseKeyAndRestore(t *testing.T) {
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "d"}

	var oldPitfallID, oldStateID, oldChangeID string
	e, db := openV30Test(t, completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
		switch req.SchemaName {
		case "CodingDistillAndGraph":
			return `{"lessons":[{"title":"首轮快查已上线","statement":"普通 Hook 快查已改为仅在会话首轮有效提问触发","why_learned":"代码已落地","lesson_type":"state","state_key":"footprint:first-turn-recall","source_indices":[1],"search_terms":["Hook","首轮快查","触发"]}],"entities":[],"edges":[]}`, nil
		case "LessonAdjudication":
			return fmt.Sprintf(`{"decisions":[{"draft_index":0,"action":"supersede","reuse_state_key":"footprint:hook-trigger-cadence","supersede_ids":[%q,%q,%q]}]}`, oldPitfallID, oldStateID, oldChangeID), nil
		default:
			return "", fmt.Errorf("unexpected schema %s", req.SchemaName)
		}
	}))

	// Seed 3 outdated memories across pitfall (keyed + graph edge), state (old key), and change (keyless).
	oldPitfallID = seedTestMemory(t, e, "d", "s0", "2026-11-20", lessonOutput{
		Title:       "Hook 每轮触发尚未修复",
		Statement:   "普通 Hook 快查每条消息都触发，尚未修复",
		WhyLearned:  "Bug report",
		Type:        "pitfall",
		StateKey:    "pitfall:hook-every-turn-unfixed",
		SearchTerms: []string{"Hook", "快查", "触发"},
	}, graphOutput{
		Entities: []entityOutput{
			{Name: "HookFastRecall", Type: "feature", Summary: "Hook fast recall"},
			{Name: "EveryTurnBug", Type: "concept", Summary: "Old per-message trigger"},
		},
		Edges: []edgeOutput{
			{LessonIndex: 0, SrcName: "HookFastRecall", SrcType: "feature", DstName: "EveryTurnBug", DstType: "concept", Rel: "has_bug", Fact: "HookFastRecall triggered on every message"},
		},
	})
	oldStateID = seedTestMemory(t, e, "d", "s0", "2026-11-21", lessonOutput{
		Title:       "Hook 触发频率现状",
		Statement:   "Hook 快查仍是每条消息触发",
		WhyLearned:  "Observed behavior",
		Type:        "state",
		StateKey:    "footprint:hook-trigger-cadence",
		SearchTerms: []string{"Hook", "触发", "快查"},
	}, graphOutput{})
	oldChangeID = seedTestMemory(t, e, "d", "s0", "2026-11-22", lessonOutput{
		Title:       "首轮快查方案锁定",
		Statement:   "首轮快查方案已锁定但运行中尚未上线",
		WhyLearned:  "Design review",
		Type:        "change",
		StateKey:    "",
		SearchTerms: []string{"首轮快查", "Hook", "触发"},
	}, graphOutput{})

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
	var restoredEdges int
	must(t, db.QueryRowContext(ctx, "SELECT count(*) FROM graph_edges WHERE dataset_id='d' AND fact_text='HookFastRecall triggered on every message'").Scan(&restoredEdges))
	if restoredEdges != 1 {
		t.Fatalf("restored forgotten edge count = %d, want 1", restoredEdges)
	}
}

func TestAdjudicationSafetyGuards(t *testing.T) {
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "d"}

	t.Run("hallucinated_targets_and_invalid_reuse_key_blocked", func(t *testing.T) {
		var directID, otherDSID, unrelatedID, validCandID string
		e, db := openV30Test(t, completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
			switch req.SchemaName {
			case "CodingDistillAndGraph":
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
		}, graphOutput{})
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
		}, graphOutput{})
		validCandID = seedTestMemory(t, e, "d", "s0", "2026-12-01", lessonOutput{
			Title:       "Cache invalidation v1",
			Statement:   "Cache invalidation only cleared L1 shards",
			WhyLearned:  "Old impl",
			Type:        "state",
			StateKey:    "footprint:cache-v1",
			SearchTerms: []string{"cache invalidation", "shards"},
		}, graphOutput{})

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
			case "CodingDistillAndGraph":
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
		}, graphOutput{})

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
		}, graphOutput{})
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
			case "CodingDistillAndGraph":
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
		}, graphOutput{})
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
				}, graphOutput{})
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
			case "CodingDistillAndGraph":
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
		}, graphOutput{})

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
		}, graphOutput{})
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
			case "CodingDistillAndGraph":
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
		}, graphOutput{})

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
}

func TestAdjudicationHTTPCompleterFaultClassification(t *testing.T) {
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "d"}

	for _, tc := range []struct {
		name       string
		statusCode int
		wantFault  engine.FaultClass
	}{
		{name: "http_429_rate_limit", statusCode: http.StatusTooManyRequests, wantFault: bridge.FaultRateLimited},
		{name: "http_503_unavailable", statusCode: http.StatusServiceUnavailable, wantFault: bridge.FaultUnavailable},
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
					if payload.ResponseFormat.JSONSchema.Name != "CodingDistillAndGraph" {
						t.Errorf("first schema = %q, want CodingDistillAndGraph", payload.ResponseFormat.JSONSchema.Name)
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"id":"req-1","model":"gpt-test","choices":[{"message":{"content":"{\"lessons\":[{\"title\":\"Retry classification\",\"statement\":\"HTTP 429 and 503 must be classified as retryable faults\",\"why_learned\":\"Verified\",\"lesson_type\":\"convention\",\"state_key\":\"\",\"source_indices\":[1],\"search_terms\":[\"retryable faults\"]}],\"entities\":[],\"edges\":[]}"}}]}`)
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
			}, graphOutput{})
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
