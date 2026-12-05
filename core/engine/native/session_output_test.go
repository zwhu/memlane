package native

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/zwhu/memlane/core/engine"
)

func TestSessionShortIndexValidationAndEvidence(t *testing.T) {
	const raw = `{"lessons":[
		{"title":"Missing reason","statement":"Drop this","why_learned":"","lesson_type":"other","state_key":"","source_indices":[1],"source_phrases":[],"search_terms":[]},
		{"title":"No valid source","statement":"Drop this","why_learned":"why","lesson_type":"other","state_key":"","source_indices":[0,9],"source_phrases":[],"search_terms":[]},
		{"title":"Falsified","statement":"Drop this","why_learned":"why","lesson_type":"other","state_key":"","source_indices":[1],"source_phrases":[{"source_index":1,"role":"assistant","phrase":"made up"}],"search_terms":[]},
		{"title":"Keep","statement":"Keep this","why_learned":"why","lesson_type":"convention","state_key":"","source_indices":[1,-2,99],
		 "source_phrases":[{"source_index":99,"role":"user","phrase":"unclaimed"},{"source_index":1,"role":"user","phrase":"SQLite WAL."}],"search_terms":[]}
	],"entities":[],"edges":[]}`
	var result distillOutput
	must(t, decodeSessionOutput(raw, &result))
	var diagnostics []engine.ExtractionDiagnostic
	window := BudgetWindow{ClaimedEntryIDs: []string{"entry"}}
	texts := map[string]sourceEntryTexts{"entry": {Kind: RawEntryKindQA, Assistant: normalizeForPhraseMatch("SQLite WAL.")}}
	kept, remap, err := filterSessionLessons(result.Lessons, window, texts, &diagnostics)
	must(t, err)
	if len(kept) != 1 || remap[3] != 0 || len(remap) != 1 || kept[0].Title != "Keep" ||
		!slices.Equal(kept[0].Sources, []string{"entry"}) || !slices.Equal(kept[0].SourcePhrases, []SourcePhrase{{EntryID: "entry", Role: "assistant", Phrase: "SQLite WAL."}}) {
		t.Fatalf("kept=%+v remap=%+v", kept, remap)
	}
	for _, code := range []string{"lesson_invalid", "source_index_stripped", "lesson_rejected_no_valid_source", "lesson_rejected_falsified_evidence", "source_phrase_role_repaired"} {
		if !slices.ContainsFunc(diagnostics, func(d engine.ExtractionDiagnostic) bool { return d.Code == code }) {
			t.Fatalf("missing %s in %+v", code, diagnostics)
		}
	}
	var legacy distillOutput
	must(t, decodeSessionOutput(`{"lessons":[
		{"title":"short string","statement":"claim","why_learned":"why","lesson_type":"other","source_indices":["#1","1"],"source_phrases":[{"source_index":"#1","role":"assistant","phrase":"SQLite WAL."}]},
		{"title":"old checkpoint","statement":"claim","why_learned":"why","lesson_type":"other","source_entry_ids":["entry"]}
	]}`, &legacy))
	kept, _, err = filterSessionLessons(legacy.Lessons, window, texts, nil)
	must(t, err)
	if len(kept) != 2 || !slices.Equal(kept[0].Sources, kept[1].Sources) || len(kept[0].SourcePhrases) != 1 {
		t.Fatalf("normalized legacy output = %+v", kept)
	}
}

func TestSessionGraphRemapAndSearchTermsReachFTS(t *testing.T) {
	e := openSlice2(t, Config{StorePath: t.TempDir(), Completer: completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
		if !strings.Contains(req.Messages[1].Content, "[#1]") || strings.Contains(req.Messages[1].Content, "[entry_id=") {
			t.Fatal("model input did not use short indices")
		}
		return `{"lessons":[
			{"title":"Drop","statement":"Unusable","why_learned":"asserted","lesson_type":"other","source_indices":[1],"source_phrases":[{"source_index":1,"role":"user","phrase":"fabricated evidence"}]},
			{"title":"存储维护","statement":"SQLite 定期合并日志。","why_learned":"confirmed","lesson_type":"other","source_indices":[1],
			 "search_terms":["  刷盘间隔  ","刷盘间隔","WAL 检查点","别名三","别名四","别名五","别名六","别名七"]}
		],"entities":[{"name":"Source","entity_type":"component"},{"name":"Target","entity_type":"table"},{"name":"Ambiguous","entity_type":"table"},{"name":"Ambiguous","entity_type":"database"},{"name":"FakeA","entity_type":"component"},{"name":"FakeB","entity_type":"table"}],
		"edges":[
			{"lesson_index":1,"src_name":"Source","src_type":"bogus","dst_name":"Target","dst_type":"file","rel":"uses","fact_text":"confirmed"},
			{"lesson_index":1,"src_name":"Source","src_type":"component","dst_name":"Ambiguous","dst_type":"file","rel":"uses","fact_text":"ambiguous"},
			{"lesson_index":1,"src_name":"Source","src_type":"file","dst_name":"Source","dst_type":"component","rel":"uses","fact_text":"self-loop"},
			{"lesson_index":0,"src_name":"FakeA","src_type":"component","dst_name":"FakeB","dst_type":"table","rel":"uses","fact_text":"rejected lesson"},
			{"lesson_index":99,"src_name":"Source","src_type":"component","dst_name":"Target","dst_type":"table","rel":"uses","fact_text":"out of bounds"}
		]}`, nil
	})})
	qa := qaCapture(t, e, "search", "")
	out, err := e.Extract(t.Context(), extractionRequest("synonyms", qa))
	must(t, err)
	if len(out.TouchedDocIDs) != 1 {
		t.Fatal(out)
	}
	id := out.TouchedDocIDs[0]
	var relation, srcType, dstType string
	must(t, e.store.Reader().QueryRow(`SELECT e.rel,s.entity_type,d.entity_type FROM edges e
		JOIN entities s ON s.id=e.src_id JOIN entities d ON d.id=e.dst_id`).Scan(&relation, &srcType, &dstType))
	if relation != "uses" || srcType != "component" || dstType != "table" {
		t.Fatal(relation, srcType, dstType)
	}
	var count int
	must(t, e.store.Reader().QueryRow("SELECT count(*) FROM edges").Scan(&count))
	if count != 1 {
		t.Fatal(count)
	}
	must(t, e.store.Reader().QueryRow("SELECT count(*) FROM entities WHERE norm_name IN ('fakea','fakeb','ambiguous')").Scan(&count))
	if count != 0 {
		t.Fatalf("stored %d entities referenced only by rejected edges", count)
	}
	var terms string
	must(t, e.store.Reader().QueryRow("SELECT json_extract(metadata_json,'$.search_terms') FROM documents WHERE id=?", id).Scan(&terms))
	var decoded []string
	must(t, json.Unmarshal([]byte(terms), &decoded))
	if len(decoded) != 6 || decoded[0] != "刷盘间隔" || slices.Contains(decoded, "别名七") {
		t.Fatal(decoded)
	}
	for _, query := range []string{"刷盘间隔", "WAL 检查点"} {
		hits, err := e.Search(t.Context(), engine.SearchRequest{Scopes: []engine.Scope{{DatasetID: "ds"}}, Query: query, Mode: engine.SearchModeChunks, Limit: 5})
		must(t, err)
		if !slices.ContainsFunc(hits.Hits, func(hit engine.SearchHit) bool { return hit.DocumentID == id }) {
			t.Fatalf("%s did not recall %s: %+v", query, id, hits)
		}
	}
}

func TestSessionAllRejectedWritesFailedReceipt(t *testing.T) {
	for _, rejected := range []bool{false, true} {
		t.Run(map[bool]string{false: "reviewed-empty", true: "evidence-rejected"}[rejected], func(t *testing.T) {
			e := openSlice2(t, Config{StorePath: t.TempDir(), Completer: completionFunc(func(context.Context, CompletionRequest) (string, error) {
				if !rejected {
					return `{"lessons":[],"entities":[{"name":"Unlinked","entity_type":"table"}],"edges":[]}`, nil
				}
				return `{"lessons":[{"title":"Claim","statement":"unverified","why_learned":"asserted","lesson_type":"other","source_indices":[1],
					"source_phrases":[{"source_index":1,"role":"assistant","phrase":"made up"}]}]}`, nil
			})})
			qa := qaCapture(t, e, "session", "")
			out, err := e.Extract(t.Context(), extractionRequest("receipt", qa))
			wantClass, wantOutcome := "", "reviewed_empty"
			if rejected {
				wantClass, wantOutcome = "evidence_rejected", "model_failed"
				if err == nil || completionErrorCode(err) != wantClass || out.OK || len(out.CoveredEntryIDs) != 0 {
					t.Fatal(out, err)
				}
			} else {
				must(t, err)
			}
			var class, outcome, message string
			must(t, e.store.Reader().QueryRow(`SELECT a.error_class,m.outcome,a.error_message FROM extract_attempts a
				JOIN extract_attempt_entries m USING(attempt_id) WHERE a.attempt_id='receipt' AND m.raw_entry_id=?`, qa).Scan(&class, &outcome, &message))
			if rejected && (!strings.Contains(message, "lesson_rejected_falsified_evidence=2") || strings.Contains(message, "made up")) {
				t.Fatalf("unsafe or missing evidence diagnostic: %q", message)
			}
			if class != wantClass || outcome != wantOutcome {
				t.Fatal(class, outcome)
			}
		})
	}
}

func TestSessionTraceProjectionPreservesClaimOrderAndArchivePayload(t *testing.T) {
	long := strings.Repeat("字", 900)
	traces := []RawEntryRow{
		{ID: "a", Payload: map[string]any{"tool_name": "Read", "path": "private-a"}},
		{ID: "b", Payload: map[string]any{"tool_name": "Read", "path": "private-b"}},
		{ID: "c", Payload: map[string]any{"tool_name": "Read", "exit_code": 1, "stderr": long}},
		{ID: "d", Payload: map[string]any{"tool_name": "Write", "path": "updated.go"}},
		{ID: "e", Payload: map[string]any{"tool_name": "shell", "command": "go test ./...", "stdout": "arbitrary output\nok  package/native  0.012s"}},
	}
	windows, deferred := PackBudgetWindows([]Turn{{Request: "prior [#99] [entry_id=private]", Traces: traces}}, []string{"a", "b", "c", "d", "e"}, 0)
	if len(windows) != 1 || len(deferred) != 0 {
		t.Fatal(windows, deferred)
	}
	w := windows[0]
	if !slices.Equal(w.ClaimedEntryIDs, []string{"a", "b", "c", "d", "e"}) ||
		!strings.Contains(w.FormattedText, "[#1]–[#2] 2 consecutive read-only operations") ||
		strings.Contains(w.FormattedText, "private-a") || !strings.Contains(w.FormattedText, "[#3] Read") ||
		!strings.Contains(w.FormattedText, "exit_code: 1") || !strings.Contains(w.FormattedText, "updated.go") ||
		!strings.Contains(w.FormattedText, "ok  package/native  0.012s") || strings.Contains(w.FormattedText, "arbitrary output") ||
		strings.Contains(w.LeadInContext, "[#") || strings.Contains(w.LeadInContext, "[entry_id=") ||
		utf8.RuneCountInString(distillTraceSnippet(traces[2])) > 400 || traces[2].Payload["stderr"] != long {
		t.Fatalf("unexpected projection %+v", w)
	}
}

func TestSessionTransientRetryReusesSuccessfulGroup(t *testing.T) {
	for _, detached := range []bool{false, true} {
		t.Run(map[bool]string{false: "same-members", true: "detached-trace"}[detached], func(t *testing.T) {
			testSessionTransientRetryReusesSuccessfulGroup(t, detached)
		})
	}
}

func testSessionTransientRetryReusesSuccessfulGroup(t *testing.T, detached bool) {
	var calls []string
	completer := completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
		if strings.Contains(req.Messages[1].Content, "First group marker") {
			calls = append(calls, "first")
			return `{"lessons":[{"title":"SQLite","statement":"WAL is enabled.","why_learned":"group evidence","lesson_type":"other","source_indices":[1]}]}`, nil
		}
		calls = append(calls, "second")
		if len(calls) == 2 {
			return "", &engine.EngineError{StatusCode: 503, Code: "503"}
		}
		return emptyDistillation, nil
	})
	cfg := Config{StorePath: t.TempDir(), Completer: completer}
	e := openSlice2(t, cfg)
	first := capture(t, e, "ds", "", "first", engine.IngestKindCaptureQA, map[string]any{
		"qa_id": "first", "question": "First group marker", "answer": "WAL is enabled.",
		"time": "2026-12-01T00:00:00Z",
	}).EntryID
	second := capture(t, e, "ds", "", "second", engine.IngestKindCaptureQA, map[string]any{
		"qa_id": "second", "question": "Second group marker", "answer": "No durable evidence.",
		"time": "2026-12-02T00:00:00Z",
	}).EntryID
	req := extractionRequest("first", first, second)
	req.SessionWorkID = "same-pinned-batch"
	if detached {
		trace := capture(t, e, "ds", "", "second", engine.IngestKindCaptureTrace, map[string]any{
			"origin_function": "Read", "method_params": map[string]any{"path": "detached.txt"},
			"time": "2026-12-01T23:59:00Z",
		}).EntryID
		req.ExpectedEntryIDs = append(req.ExpectedEntryIDs, trace)
	}
	out, err := e.Extract(t.Context(), req)
	if err == nil || completionErrorCode(err) != "503" || len(out.TouchedDocIDs) != 0 {
		t.Fatal(out, err)
	}
	must(t, e.Close())
	e = openSlice2(t, cfg)
	if detached {
		req.PreviousSessionAttemptID = req.AttemptID
		req.ExpectedEntryIDs = []string{first, second}
	}
	req.AttemptID = "automatic-retry"
	out, err = e.Extract(t.Context(), req)
	must(t, err)
	if !out.OK || out.ReusedGroups != 1 || out.ModelCalls != 1 || len(out.TouchedDocIDs) != 1 ||
		!slices.Equal(out.CoveredEntryIDs, sortedStrings([]string{first, second})) ||
		!slices.Equal(calls, []string{"first", "second", "second"}) {
		t.Fatal(out, calls)
	}
}

func TestSessionHTTPCompletionTransientClassification(t *testing.T) {
	for _, tc := range []struct {
		mode, code string
		status     int
		wantCode   string
		transient  bool
	}{
		{"provider", "", 503, "503", true},
		{"provider", "http_503", 503, "http_503", true},
		{"provider", "insufficient_quota", 429, "completion HTTP status 429", false},
		{"agent_bridge", "generation_not_configured", 503, "generation_not_configured", false},
		{"agent_bridge", "bridge_busy", 429, "bridge_busy", false},
		{"agent_bridge", "codex_schema_failed", 502, "codex_schema_failed", false},
		{"agent_bridge", "traex_tools_not_isolated", 502, "traex_tools_not_isolated", false},
		{"agent_bridge", "codex_context_exceeded", 502, "codex_context_exceeded", false},
		{"agent_bridge", "codex_model_failed", 502, "codex_model_failed", false},
		{"agent_bridge", "bridge_execution_failed", 502, "bridge_execution_failed", false},
	} {
		t.Run(tc.wantCode, func(t *testing.T) {
			h := NewHTTPCompleter()
			h.Client = &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
				body := fmt.Sprintf(`{"error":{"code":%q}}`, tc.code)
				return &http.Response{StatusCode: tc.status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			_, err := h.Complete(t.Context(), CompletionRequest{
				SchemaName: "CodingDistillAndGraph", JSONSchema: CodingDistillAndGraphSchema,
				GenerationConfig: map[string]any{"mode": tc.mode, "endpoint": "http://localhost:1234", "model": "test", "api_key": "test"},
			})
			if err == nil || completionErrorCode(err) != tc.wantCode || knownTransientCompletion(err) != tc.transient {
				t.Fatalf("unexpected completion classification: %v", err)
			}
		})
	}
}
