package native

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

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
			if err == nil || completionErrorCode(err) != tc.wantCode {
				t.Fatalf("unexpected completion error: %v", err)
			}
			var remote *engine.EngineError
			var transient bool
			if errors.As(err, &remote) {
				_, transient = engine.ExtractionCompletionClass(remote.Code, remote.StatusCode)
			}
			if transient != tc.transient {
				t.Fatalf("transient = %t for %v, want %t", transient, err, tc.transient)
			}
		})
	}
}
