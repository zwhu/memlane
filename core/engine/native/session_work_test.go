package native

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/zwhu/memlane/core/engine"
)

func TestSessionCorrectionBudgetRetainsUnknownDispatch(t *testing.T) {
	for _, unavailable := range []bool{false, true} {
		t.Run(fmt.Sprintf("pre-dispatch-unavailable=%t", unavailable), func(t *testing.T) {
			var calls int
			e := openSlice2(t, Config{StorePath: t.TempDir(), Completer: completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
				calls++
				if req.SchemaName != "CodingDistillAndGraph" {
					t.Fatalf("unexpected split after a single incorrect answer: %s", req.SchemaName)
				}
				prompt := req.Messages[0].Content
				if calls == 1 && strings.Contains(prompt, "本次为纠错重试") {
					t.Fatal("first attempt included correction feedback")
				}
				if calls > 1 && (!strings.Contains(prompt, "code=evidence_rejected") ||
					!strings.Contains(prompt, "只引用本窗 [#N] 条目")) {
					t.Fatal("source correction feedback missing", prompt)
				}
				switch calls {
				case 1:
					return fmt.Sprintf(`{"lessons":[%s],"entities":[],"edges":[]}`, lessonJSON("out-of-group", "convention", "", "synthetic")), nil
				case 2:
					if unavailable {
						h := HTTPCompleter{Client: &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
							return &http.Response{StatusCode: http.StatusConflict,
								Body: io.NopCloser(strings.NewReader(`{"error":{"code":"bridge_busy","message":"private detail"}}`))}, nil
						})}}
						req.GenerationConfig = map[string]any{"mode": "agent_bridge", "endpoint": "http://127.0.0.1", "model": "codex", "api_key": "local"}
						_, err := h.Complete(t.Context(), req)
						assertEngineCode(t, err, "bridge_busy")
						if strings.Contains(err.Error(), "private detail") {
							t.Fatal(err)
						}
						return "", err
					}
					return "", fmt.Errorf("%w: stream idle after dispatch", ErrCompleterUnavailable)
				default:
					return emptyDistillation, nil
				}
			})})
			req := extractionRequest("first", qaCapture(t, e, "s", ""))
			req.SessionWorkID = "project/original-batch"
			out, err := e.Extract(t.Context(), req)
			if err == nil || out.OK || calls != 2 || out.PendingGroups != 1 {
				t.Fatal(out, calls, err)
			}

			req.AttemptID = "automatic-redispatch"
			out, err = e.Extract(t.Context(), req)
			if unavailable {
				must(t, err)
				if calls != 3 || !out.OK {
					t.Fatal(out, calls)
				}
				return
			}
			if err == nil || out.OK || calls != 2 || out.Failure == nil || out.Failure.Code != "evidence_rejected" {
				t.Fatal(out, calls, err)
			}

			req.AttemptID, req.SessionRetryID = "explicit", "retry-click"
			out, err = e.Extract(t.Context(), req)
			must(t, err)
			if calls != 3 || !out.OK || len(out.CoveredEntryIDs) != 1 || len(out.TouchedDocIDs) != 0 {
				t.Fatal(out, calls)
			}
		})
	}
}

func TestSessionValidationDistinguishesSourceEvidence(t *testing.T) {
	claimed := []string{"first", "second", "third"}
	texts := map[string]sourceEntryTexts{
		"first":  {Kind: RawEntryKindQA, User: "original selected entry"},
		"second": {Kind: RawEntryKindQA, User: "shared evidence and uniquely matching phrase"},
		"third":  {Kind: RawEntryKindQA, User: "shared evidence"},
	}
	lessons := func(phrases ...SourcePhrase) []lessonOutput {
		return []lessonOutput{{Title: "title", Statement: "statement", WhyLearned: "confirmed", Type: "convention", Sources: claimed[:1], SourcePhrases: phrases}}
	}
	var diagnostics []engine.ExtractionDiagnostic
	out := lessons(SourcePhrase{EntryID: "first", Role: "user", Phrase: "shared evidence"},
		SourcePhrase{EntryID: "first", Role: "user", Phrase: "unmatched evidence"},
		SourcePhrase{EntryID: "first", Role: "user", Phrase: "original selected entry"})
	must(t, validateLessonsWithDiagnostics(out, claimed, texts, &diagnostics, nil))
	if len(diagnostics) != 2 || diagnostics[0].Code != "source_phrase_ambiguous" || diagnostics[1].Code != "source_phrase_unmatched" ||
		len(out[0].SourcePhrases) != 1 || out[0].SourcePhrases[0].Phrase != "original selected entry" {
		t.Fatal(diagnostics, out)
	}
	must(t, validateLessonsWithDiagnostics(lessons(), claimed, texts, &diagnostics, nil))
	if diagnostics[2].Code != "source_phrase_omitted" {
		t.Fatal(diagnostics)
	}
	out = lessons(SourcePhrase{EntryID: "first", Role: " User ", Phrase: "uniquely matching phrase"})
	diagnostics = nil
	if err := validateLessonsWithDiagnostics(out, claimed, texts, &diagnostics, nil); completionErrorCode(err) != "evidence_rejected" {
		t.Fatal(err)
	}
	want := engine.ExtractionDiagnostic{Code: "source_phrase_wrong_entry", Field: "lessons[0].source_phrases[0].phrase", Role: "user", SourcePosition: 1, OtherPosition: 2}
	if !slices.Equal(diagnostics, []engine.ExtractionDiagnostic{want, {Code: "lesson_rejected_falsified_evidence", Field: "lessons[0]"}}) ||
		!slices.Equal(out[0].Sources, []string{"first"}) || isDefiniteSessionOutputCode(want.Code) {
		t.Fatal(diagnostics, out)
	}
}

func TestSessionValidationRepairsClaimedPhraseSources(t *testing.T) {
	claimed := []string{"first", "second", "trace"}
	texts := map[string]sourceEntryTexts{
		"first":  {Kind: RawEntryKindQA, User: "one two three four five six seven eight nine ten"},
		"second": {Kind: RawEntryKindQA, User: "shared evidence true file 好的", Assistant: "retain both and keep punctuation. shared evidence"},
		"trace":  {Kind: RawEntryKindTrace, ToolValues: []string{"run the tests"}},
	}
	var capped []SourcePhrase
	for _, phrase := range strings.Fields("one two three four five six seven eight") {
		capped = append(capped, SourcePhrase{EntryID: "first", Role: "user", Phrase: phrase})
	}
	capped = append(capped, SourcePhrase{EntryID: "second", Role: "user", Phrase: "keep punctuation."})

	for _, tc := range []struct {
		name        string
		sources     []string
		phrases     []SourcePhrase
		wantSources []string
		wantPhrases []SourcePhrase
		wantCodes   []string
	}{
		{
			name: "opposite side repair, widening and canonical deduplication",
			phrases: []SourcePhrase{
				{EntryID: "second", Role: " User ", Phrase: " keep punctuation. "},
				{EntryID: "second", Role: "user", Phrase: "keep punctuation."},
				{EntryID: "second", Role: "assistant", Phrase: "KEEP PUNCTUATION."},
			},
			wantSources: []string{"first", "second"},
			wantPhrases: []SourcePhrase{{EntryID: "second", Role: "assistant", Phrase: "keep punctuation."}},
			wantCodes:   []string{"source_phrase_role_repaired", "lesson_source_repaired"},
		},
		{
			name:        "both sides retain declared role",
			sources:     []string{"second"},
			phrases:     []SourcePhrase{{EntryID: "second", Role: "user", Phrase: "shared evidence"}},
			wantPhrases: []SourcePhrase{{EntryID: "second", Role: "user", Phrase: "shared evidence"}},
		},
		{
			name: "neither role matches",
			phrases: []SourcePhrase{
				{EntryID: "first", Role: "assistant", Phrase: "absent evidence"},
				{EntryID: "second", Role: "assistant", Phrase: "absent evidence"},
			},
			wantCodes: []string{"source_phrase_unmatched", "source_phrase_entry_unlisted"},
		},
		{
			name:    "invalid kinds and unknown role",
			sources: []string{"second", "trace"},
			phrases: []SourcePhrase{
				{EntryID: "second", Role: "tool", Phrase: "keep punctuation."},
				{EntryID: "second", Role: "other", Phrase: "keep punctuation."},
				{EntryID: "trace", Role: "user", Phrase: "run the tests"},
				{EntryID: "trace", Role: "assistant", Phrase: "run the tests"},
			},
			wantCodes: []string{"source_phrase_unmatched", "source_phrase_unmatched", "source_phrase_unmatched", "source_phrase_unmatched"},
		},
		{
			name: "generic evidence cannot widen",
			phrases: []SourcePhrase{
				{EntryID: "second", Role: "user", Phrase: "true"},
				{EntryID: "second", Role: "user", Phrase: "file"},
				{EntryID: "second", Role: "user", Phrase: "好的"},
			},
			wantCodes: []string{"source_phrase_entry_unlisted", "source_phrase_entry_unlisted", "source_phrase_entry_unlisted"},
		},
		{
			name:        "ninth candidate cannot widen or emit repair",
			phrases:     capped,
			wantPhrases: capped[:8],
		},
		{
			name:      "model emitted empty list",
			phrases:   []SourcePhrase{},
			wantCodes: []string{"source_phrase_omitted"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.sources == nil {
				tc.sources = claimed[:1]
			}
			if tc.wantSources == nil {
				tc.wantSources = tc.sources
			}
			lessons := []lessonOutput{{Title: "title", Statement: "statement", WhyLearned: "confirmed", Type: "convention", Sources: tc.sources, SourcePhrases: tc.phrases}}
			var diagnostics []engine.ExtractionDiagnostic
			err := validateLessonsWithDiagnostics(lessons, claimed, texts, &diagnostics, nil)
			if len(tc.phrases) > 0 && len(tc.wantPhrases) == 0 {
				if err == nil || completionErrorCode(err) != "evidence_rejected" {
					t.Fatal(err)
				}
				tc.wantCodes = append(tc.wantCodes, "lesson_rejected_falsified_evidence")
				tc.wantPhrases = tc.phrases
			} else {
				must(t, err)
			}
			var codes []string
			for _, d := range diagnostics {
				codes = append(codes, d.Code)
			}
			if !slices.Equal(codes, tc.wantCodes) || !slices.Equal(lessons[0].Sources, tc.wantSources) ||
				!slices.Equal(lessons[0].SourcePhrases, tc.wantPhrases) || !slices.Equal(claimed, []string{"first", "second", "trace"}) {
				t.Fatal(diagnostics, claimed, lessons)
			}
		})
	}

	lesson := lessonOutput{Title: "title", Statement: "statement", WhyLearned: "confirmed", Type: "convention", Sources: claimed[:1], SourcePhrases: []SourcePhrase{
		{EntryID: "second", Role: "user", Phrase: "keep punctuation."},
		{EntryID: "unclaimed", Role: "assistant", Phrase: "keep punctuation."},
	}}
	lessons := []lessonOutput{lesson}
	var diagnostics []engine.ExtractionDiagnostic
	err := validateLessonsWithDiagnostics(lessons, claimed, texts, &diagnostics, nil)
	must(t, err)
	if !slices.ContainsFunc(diagnostics, func(d engine.ExtractionDiagnostic) bool { return d.Code == "source_index_stripped" }) ||
		!slices.Equal(lessons[0].Sources, []string{"first", "second"}) || len(lessons[0].SourcePhrases) != 1 {
		t.Fatal(diagnostics, lessons)
	}
}

func TestSessionPhraseMatchingReadOnlyQAIsDiagnosticOnly(t *testing.T) {
	trace := RawEntryRow{ID: "trace", Kind: RawEntryKindTrace, Payload: map[string]any{"tool_name": "test"}}
	windows, _ := PackBudgetWindows([]Turn{
		{QAEntryID: "unclaimed", Request: "read-only question", FinalAnswer: "read-only answer",
			Feedback: "read-only feedback", Traces: []RawEntryRow{trace}},
		{QAEntryID: "qa", Request: "claimed question", FinalAnswer: "claimed answer"},
	}, []string{"trace", "qa"}, 0)
	if len(windows) != 1 {
		t.Fatal(windows)
	}
	for _, listed := range []bool{true, false} {
		sources, code, field := []string{"qa"}, "source_phrase_entry_unlisted", "entry_id"
		if listed {
			sources, code, field = []string{"trace"}, "source_phrase_unmatched", "phrase"
		}
		var diagnostics []engine.ExtractionDiagnostic
		lessons := []lessonOutput{{Title: "title", Statement: "statement", WhyLearned: "confirmed", Type: "convention", Sources: sources, SourcePhrases: []SourcePhrase{
			{EntryID: "trace", Role: "tool", Phrase: "read-only answer"},
			{EntryID: "trace", Role: "tool", Phrase: "claimed answer"},
			{EntryID: "trace", Role: "tool", Phrase: "read-only feedback"},
		}}}
		window := windows[0]
		if err := validateLessonsWithDiagnostics(lessons, window.ClaimedEntryIDs, buildSourceEntryTexts([]RawEntryRow{trace}), &diagnostics, window.ReadOnlyQATexts); err == nil || completionErrorCode(err) != "evidence_rejected" {
			t.Fatal(err)
		}
		want := []engine.ExtractionDiagnostic{
			{Code: code, Field: "lessons[0].source_phrases[0]." + field, Role: "tool", Reason: "qa_header_match", SourcePosition: 1},
			{Code: code, Field: "lessons[0].source_phrases[1]." + field, Role: "tool", SourcePosition: 1},
			{Code: code, Field: "lessons[0].source_phrases[2]." + field, Role: "tool", SourcePosition: 1},
			{Code: "lesson_rejected_falsified_evidence", Field: "lessons[0]"},
		}
		if !slices.Equal(diagnostics, want) || !slices.Equal(lessons[0].Sources, sources) {
			t.Fatal(diagnostics, lessons)
		}
	}
}

func TestSessionExtractRepairsSourcesAndDropsWrongEntryPhrase(t *testing.T) {
	for _, split := range []bool{false, true} {
		t.Run(fmt.Sprintf("split=%t", split), func(t *testing.T) {
			var first, second string
			var schemas []string
			e := openSlice2(t, Config{StorePath: t.TempDir(), Completer: completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
				schemas = append(schemas, req.SchemaName)
				if split && req.SchemaName == "CodingDistillAndGraph" {
					return "", &schemaError{"completion_schema_unsupported"}
				}
				if req.SchemaName == "GraphExtraction" {
					return `{"entities":[],"edges":[]}`, nil
				}
				lessons := fmt.Sprintf(`{"lessons":[{"title":"Storage rule","statement":"Keep WAL enabled","why_learned":"Confirmed",
					"lesson_type":"convention","state_key":"","source_entry_ids":[%q],"source_phrases":[
					{"entry_id":%q,"role":"user","phrase":"Keep WAL enabled."},
					{"entry_id":%q,"role":"assistant","phrase":"Keep WAL enabled."}]}]`, first, second, first)
				if req.SchemaName == "CodingDistillOnly" {
					return lessons + "}", nil
				}
				return lessons + `,"entities":[],"edges":[]}`, nil
			})})
			first = capture(t, e, "ds", "", "s", engine.IngestKindCaptureQA, map[string]any{
				"qa_id": "first", "question": "How does Store use SQLite?", "answer": "SQLite WAL.",
				"time": "2026-12-01T00:00:00Z",
			}).EntryID
			second = capture(t, e, "ds", "", "s", engine.IngestKindCaptureQA, map[string]any{
				"qa_id": "second", "question": "What is the storage rule?", "answer": "Keep WAL enabled.",
				"time": "2026-12-02T00:00:00Z",
			}).EntryID
			req := extractionRequest("source-evidence", first, second)
			req.SessionWorkID = "project/source-evidence"
			out, err := e.Extract(t.Context(), req)
			must(t, err)
			wantSchemas := []string{"CodingDistillAndGraph"}
			if split {
				wantSchemas = append(wantSchemas, "CodingDistillOnly", "GraphExtraction")
			}
			if !out.OK || out.ModelCalls != len(wantSchemas) || !slices.Equal(schemas, wantSchemas) ||
				out.PendingGroups != 0 || out.Failure != nil || len(out.TouchedDocIDs) != 1 {
				t.Fatal(out, schemas)
			}
			wantDiagnostics := []engine.ExtractionDiagnostic{
				{Group: 1, Code: "source_phrase_role_repaired", Field: "lessons[0].source_phrases[0].role", Role: "assistant", SourcePosition: 2},
				{Group: 1, Code: "lesson_source_repaired", Field: "lessons[0].source_phrases[0].entry_id", Role: "assistant", SourcePosition: 2},
				{Group: 1, Code: "source_phrase_wrong_entry", Field: "lessons[0].source_phrases[1].phrase", Role: "assistant", SourcePosition: 1, OtherPosition: 2},
			}
			if !slices.Equal(out.Diagnostics, wantDiagnostics) {
				t.Fatal(out.Diagnostics)
			}
			var raw string
			must(t, e.store.Reader().QueryRow("SELECT metadata_json FROM documents WHERE id=?", out.TouchedDocIDs[0]).Scan(&raw))
			var metadata lessonOutput
			must(t, json.Unmarshal([]byte(raw), &metadata))
			if !slices.Equal(metadata.Sources, []string{first, second}) ||
				!slices.Equal(metadata.SourcePhrases, []SourcePhrase{{EntryID: second, Role: "assistant", Phrase: "Keep WAL enabled."}}) {
				t.Fatal(metadata)
			}
		})
	}
}

func TestSessionCorrectionFeedbackSanitizesDiagnostics(t *testing.T) {
	const private = "raw user text with secret token and entry-id"
	detail := &engine.ExtractionDiagnostic{
		Code: "source_phrase_wrong_entry", Field: "lessons[0].source_phrases[1].phrase", SourcePosition: 1, OtherPosition: 2,
	}
	note := sessionCorrectionFeedback(private, detail)
	if !strings.Contains(note, "code=source_phrase_wrong_entry, field=lessons[0].source_phrases[1].phrase, source_position=1, other_position=2") ||
		!strings.Contains(note, "逐字摘录对应条目的原文") || strings.Contains(note, private) {
		t.Fatal(note)
	}
	detail.Code, detail.Field = private, "edges[0].dst_name\n"+private
	detail.Role, detail.Reason, detail.Group = private, private, -3
	detail.SourcePosition, detail.OtherPosition = 0, -1
	note = sessionCorrectionFeedback("graph_endpoint_type_mismatch", detail)
	if !strings.Contains(note, "code=graph_endpoint_type_mismatch）") || !strings.Contains(note, "同名实体的类型一致") ||
		strings.Contains(note, private) || strings.Contains(note, "field=") || strings.Contains(note, "_position=") {
		t.Fatal(note)
	}
	if note := sessionCorrectionFeedback(private, detail); note != "" {
		t.Fatal(note)
	}
	if note := sessionCorrectionFeedback("completion_schema_invalid", nil); !strings.Contains(note, "code=completion_schema_invalid）") {
		t.Fatal(note)
	}
	var recorded []engine.ExtractionDiagnostic
	recordExtractionDiagnostic(&recorded, *detail)
	if len(recorded) != 0 {
		t.Fatal(recorded)
	}
	detail.Code = "source_phrase_unmatched"
	recordExtractionDiagnostic(&recorded, *detail)
	if !slices.Equal(recorded, []engine.ExtractionDiagnostic{{Code: "source_phrase_unmatched"}}) {
		t.Fatal(recorded)
	}
	detail.Role, detail.Reason = "tool", "qa_header_match"
	detail.Code, detail.Field = "lesson_source_invalid", "lessons[0].source_phrases[0].entry_id"
	recordExtractionDiagnostic(&recorded, *detail)
	if recorded[1].Role != "tool" || recorded[1].Reason != "qa_header_match" ||
		!strings.Contains(sessionCorrectionFeedback("", detail), "role=tool, reason=qa_header_match") {
		t.Fatal(recorded)
	}
}

func TestSessionToolSnippetHygiene(t *testing.T) {
	trace := RawEntryRow{Kind: RawEntryKindTrace}
	snippet := func(key string, value any) string {
		trace.Payload = map[string]any{"tool_name": "inspect", "method_params": map[string]any{key: value}}
		return distillTraceSnippet(trace)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte("storage rule")))
	if got := snippet("message", digest); !strings.Contains(got, "(quote the value only):\n"+digest) {
		t.Fatal(got)
	}
	// Fernet's version byte, timestamp, IV, ciphertext block and HMAC.
	token := make([]byte, 73)
	token[0] = 0x80
	fernet := base64.URLEncoding.EncodeToString(token)
	private := "private-test-string"
	got := snippet("message", fernet)
	if strings.Contains(got, fernet) || strings.Contains(got, "(quote the value only):") || !strings.Contains(got, "message: [redacted]") {
		t.Fatal(got)
	}
	got = snippet("nested", []any{map[string]any{"value": fernet, "API_KEY": private, "digest": digest}})
	if !strings.Contains(got, "Parameters (context):") || strings.Count(got, "[redacted]") != 2 ||
		!strings.Contains(got, digest) || strings.Contains(got, fernet) || strings.Contains(got, private) {
		t.Fatal(got)
	}
	for _, value := range []string{"https://example.test/" + strings.Repeat("route", 40), "/tmp/" + strings.Repeat("file", 50), strings.Repeat("identifier", 20)} {
		got := snippet("path", value)
		if !strings.Contains(got, "path: "+clipped(value, 160)) || strings.Contains(got, "(quote the value only):") {
			t.Fatal(got)
		}
	}
	for _, line := range []struct{ value, quote string }{
		{"go test " + strings.Repeat("longarg", 30), "go test"},
		{"先验证存储配置，" + strings.Repeat("继续检查", 60), "先验证存储配置，"},
		{strings.Repeat("测试", 100), strings.Repeat("测试", 80)},
	} {
		if got := snippet("command", line.value); !strings.HasSuffix(got, "(quote the value only):\n"+line.quote) ||
			utf8.RuneCountInString(got) > 400 {
			t.Fatal(got)
		}
	}
}

func TestSessionToolQuoteLabelsOnlyVerifiableValues(t *testing.T) {
	trace := RawEntryRow{ID: "tool", Kind: RawEntryKindTrace, Payload: map[string]any{
		"origin_function": "Terminal", "path": "/relative/example", "message": strings.Repeat("片段", 100),
		"method_params": map[string]any{"command": "ls", "file_path": "x"},
	}}
	lines := strings.Split(distillTraceSnippet(trace), "\n")
	texts := buildSourceEntryTexts([]RawEntryRow{trace})
	for i, line := range lines {
		if strings.HasSuffix(line, "(quote the value only):") &&
			!matchesSourcePhrase(texts[trace.ID], "tool", lines[i+1]) {
			t.Fatal(line, lines[i+1])
		}
	}
	if matchesSourcePhrase(texts[trace.ID], "tool", "Terminal /relative/example") {
		t.Fatal("matched across separate raw fields")
	}
	if !slices.Contains(lines, "ls") || !slices.Contains(lines, "file_path: x") {
		t.Fatal(lines)
	}
	trace.Payload = map[string]any{"tool_name": "query", "method_params": map[string]any{"query": "SELECT project"}}
	if snippet := distillTraceSnippet(trace); !strings.Contains(snippet, "SELECT project") || strings.Contains(snippet, "(quote the value only):") {
		t.Fatal(snippet)
	}
}

func TestPendingSessionRevalidatesGraphEndpointOutsideGlossary(t *testing.T) {
	var first, second string
	var revised bool
	calls := make(map[string]int)
	e := openSlice2(t, Config{StorePath: t.TempDir(), Completer: completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
		input := req.Messages[1].Content
		if strings.Contains(input, "ExternalEndpoint") {
			t.Fatal("fixture endpoint was included in the frozen glossary")
		}
		if strings.Contains(input, "first external marker") {
			calls[first]++
			lesson := lessonJSON(first, "convention", "", "fixture lesson")
			if revised {
				return fmt.Sprintf(`{"lessons":[%s],"entities":[],"edges":[]}`, lesson), nil
			}
			return fmt.Sprintf(`{"lessons":[%s],
				"entities":[{"name":"Store","entity_type":"component","summary":"","aliases":[]}],
				"edges":[{"lesson_index":0,"src_name":"Store","src_type":"component",
				 "dst_name":"ExternalEndpoint","dst_type":"component","rel":"uses","fact_text":"fixture"}]}`, lesson), nil
		}
		calls[second]++
		if !revised {
			return "", ErrCompleterUnavailable
		}
		return emptyDistillation, nil
	})})
	first = capture(t, e, "ds", "", "first", engine.IngestKindCaptureQA, map[string]any{
		"qa_id": "qa", "question": "first external marker", "answer": "The endpoint exists",
		"time": "2026-12-01T00:00:00Z",
	}).EntryID
	second = capture(t, e, "ds", "", "second", engine.IngestKindCaptureQA, map[string]any{
		"qa_id": "qa", "question": "second external marker", "answer": "Other evidence",
		"time": "2026-12-02T00:00:00Z",
	}).EntryID
	execSQL(t, e, `INSERT INTO entities(id,dataset_id,name,norm_name,entity_type,updated_at)
		VALUES('external','ds','ExternalEndpoint','externalendpoint','component','1')`)
	for i := range 20 {
		name := fmt.Sprintf("Glossary%d", i)
		execSQL(t, e, `INSERT INTO entities(id,dataset_id,name,norm_name,entity_type,updated_at)
			VALUES(?,'ds',?,?,'component','2')`, name, name, strings.ToLower(name))
	}
	req := extractionRequest("first-attempt", first, second)
	req.SessionWorkID = "project/batch"
	out, err := e.Extract(t.Context(), req)
	expectError(t, err, ErrCompleterUnavailable)
	if out.ModelCalls != 2 || out.PendingGroups != 1 {
		t.Fatal(out)
	}
	execSQL(t, e, "DELETE FROM entities WHERE id='external'")
	revised = true
	req.AttemptID = "retry-attempt"
	out, err = e.Extract(t.Context(), req)
	must(t, err)
	if calls[first] != 2 || calls[second] != 2 || !out.OK || len(out.CoveredEntryIDs) != 2 || len(out.TouchedDocIDs) != 1 ||
		!slices.ContainsFunc(out.Diagnostics, func(d engine.ExtractionDiagnostic) bool { return d.Code == "group_graph_dependency_changed" }) {
		t.Fatal(out, calls)
	}
}

func TestSessionRestartsWithReviewedEmptyGroup(t *testing.T) {
	var calls int
	var shouldSucceed bool
	cfg := Config{StorePath: t.TempDir(), Completer: completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
		calls++
		input := req.Messages[1].Content
		if strings.Contains(input, "[#40]") {
			return emptyDistillation, nil
		}
		if !strings.Contains(input, "[#1]") || strings.Contains(input, "[#2]") {
			t.Fatal("unexpected group members", input)
		}
		if !shouldSucceed {
			return `{"lessons":[{"title":"unsupported","statement":"unverifiable","why_learned":"claim","lesson_type":"other","source_indices":[1],"source_phrases":[{"source_index":99,"role":"assistant","phrase":"fabricated"}]}]}`, nil
		}
		return `{"lessons":[{"title":"Storage","statement":"synthetic trace lesson","why_learned":"confirmed","lesson_type":"convention","source_indices":[1]}],"entities":[],"edges":[]}`, nil
	})}
	e := openSlice2(t, cfg)
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	ids := make([]string, 0, MaxEntriesPerWindow+1)
	for i := range MaxEntriesPerWindow {
		row := capture(t, e, "ds", "u", "s", engine.IngestKindCaptureTrace,
			map[string]any{"origin_function": "Read", "method_params": map[string]any{"path": "test.txt"},
				"time": base.Add(time.Duration(i) * time.Second).Format(time.RFC3339)})
		ids = append(ids, row.EntryID)
	}
	row := capture(t, e, "ds", "u", "s", engine.IngestKindCaptureQA,
		map[string]any{"qa_id": "qa", "question": "Question", "answer": "Answer", "time": base.Add(time.Minute).Format(time.RFC3339)})
	ids = append(ids, row.EntryID)
	req := extractionRequest("first", ids...)
	req.SessionWorkID = "project/original-batch"
	out, err := e.Extract(t.Context(), req)
	if err == nil || out.OK || calls != 3 || out.PendingGroups != 1 || len(out.CoveredEntryIDs) != 0 {
		t.Fatal(out, calls, err)
	}
	var count int
	must(t, e.store.Reader().QueryRow("SELECT count(*) FROM extract_attempt_entries").Scan(&count))
	if count != 1 {
		t.Fatal("expected one failed-member receipt", count)
	}
	workKey := sessionWorkKey(req)
	var version, groupsJSON string
	must(t, e.store.Reader().QueryRow("SELECT input_version, groups_json FROM session_extract_work WHERE work_key=?", workKey).Scan(&version, &groupsJSON))
	var groups []sessionWorkGroup
	must(t, json.Unmarshal([]byte(groupsJSON), &groups))
	want := engine.ExtractionDiagnostic{Code: "evidence_rejected"}
	if len(groups) != 2 || groups[1].FailureDetail == nil || *groups[1].FailureDetail != want {
		t.Fatal("missing persisted failure detail", groupsJSON)
	}
	must(t, e.Close())
	e = openSlice2(t, cfg)
	shouldSucceed = true
	req.AttemptID, req.SessionRetryID = "second", "explicit-retry"
	if sessionWorkKey(req) != workKey {
		t.Fatal("manual retry changed the journal key")
	}
	req.AuthorizeSessionResult = func(ctx context.Context) error {
		var currentVersion string
		must(t, e.store.Reader().QueryRowContext(ctx, "SELECT input_version FROM session_extract_work WHERE work_key=?", workKey).Scan(&currentVersion))
		if currentVersion != version {
			t.Fatal("manual retry changed the journal input version")
		}
		return nil
	}
	out, err = e.Extract(t.Context(), req)
	must(t, err)
	if !out.OK || calls != 4 || out.ModelCalls != 1 || out.ReusedGroups != 1 || !slices.Equal(out.CoveredEntryIDs, sortedStrings(ids)) || len(out.TouchedDocIDs) != 1 {
		t.Fatal(out, calls)
	}
	must(t, e.store.Reader().QueryRow("SELECT count(*) FROM session_extract_work").Scan(&count))
	if count != 0 {
		t.Fatal("published session left a checkpoint", count)
	}
}

func TestDocumentExtractionAuthorization(t *testing.T) {
	for _, tc := range []struct {
		name      string
		wantCalls int
	}{
		{"before-first-call", 0},
		{"before-second-chunk", 1},
		{"before-second-document", 1},
		{"guard-publication", 1},
		{"authorize-result", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls, checks := 0, 0
			e := openSlice2(t, Config{StorePath: t.TempDir(), Completer: completionFunc(func(_ context.Context, _ CompletionRequest) (string, error) {
				calls++
				return "{" + graphJSON("") + "}", nil
			})})
			body := "Store uses SQLite."
			if tc.name == "before-second-chunk" {
				body = strings.Repeat("Store uses SQLite. ", DefaultWindowMaxChars/10)
			}
			doc := ingestDoc(t, e, "ds", body, nil)
			req := engine.ExtractRequest{Scope: engine.Scope{DatasetID: "ds"}, Mode: engine.ExtractModeDocuments,
				AttemptID: tc.name, DocIDs: []string{doc.DocumentID}}
			if tc.name == "before-second-document" {
				other := ingestDoc(t, e, "ds", "Other document with the same graph.", nil)
				req.DocIDs = append(req.DocIDs, other.DocumentID)
			}
			deny := func(context.Context) error { return engine.ErrForbidden }
			switch tc.name {
			case "guard-publication":
				req.GuardPublication = func(context.Context, func() error) error { return engine.ErrForbidden }
			case "authorize-result":
				req.AuthorizeSessionResult = deny
			default:
				req.AuthorizeWork = func(context.Context) error {
					checks++
					if checks == tc.wantCalls+2 {
						return engine.ErrForbidden
					}
					return nil
				}
				// The general callback takes precedence over the legacy callback.
				req.AuthorizeSessionWork = deny
			}

			var originalState string
			must(t, e.store.Reader().QueryRow("SELECT extract_state FROM documents WHERE id=?", doc.DocumentID).Scan(&originalState))
			out, err := e.Extract(t.Context(), req)
			expectError(t, err, engine.ErrForbidden)
			if out.OK || len(out.TouchedDocIDs) != 0 || len(out.CoveredEntryIDs) != 0 || calls != tc.wantCalls {
				t.Fatal(out, calls)
			}
			var unchanged, edges, recordedCalls int
			var phase string
			must(t, e.store.Reader().QueryRow("SELECT count(*) FROM documents WHERE dataset_id='ds' AND extract_state=?", originalState).Scan(&unchanged))
			must(t, e.store.Reader().QueryRow("SELECT count(*) FROM edges WHERE dataset_id='ds'").Scan(&edges))
			must(t, e.store.Reader().QueryRow("SELECT phase,llm_calls FROM extract_attempts WHERE attempt_id=?", req.AttemptID).Scan(&phase, &recordedCalls))
			if unchanged != len(req.DocIDs) || edges != 0 || phase != "failed" || recordedCalls != tc.wantCalls {
				t.Fatal(unchanged, edges, phase, recordedCalls)
			}
		})
	}
}

func TestDocumentExtractionReplayRechecksAuthorization(t *testing.T) {
	for _, afterDatasetLock := range []bool{false, true} {
		t.Run(fmt.Sprintf("after-dataset-lock=%t", afterDatasetLock), func(t *testing.T) {
			calls := 0
			e := openSlice2(t, Config{StorePath: t.TempDir(), Completer: completionFunc(func(_ context.Context, _ CompletionRequest) (string, error) {
				calls++
				return "{" + graphJSON("") + "}", nil
			})})
			doc := ingestDoc(t, e, "ds", "Store uses SQLite.", nil)
			req := engine.ExtractRequest{Scope: engine.Scope{DatasetID: "ds"}, Mode: engine.ExtractModeDocuments,
				AttemptID: "document-replay", DocIDs: []string{doc.DocumentID}}
			out, err := e.Extract(t.Context(), req)
			must(t, err)
			if !out.OK || !slices.Equal(out.TouchedDocIDs, req.DocIDs) {
				t.Fatal(out)
			}
			if afterDatasetLock {
				// Make the committed receipt visible between the two replay checks.
				execSQL(t, e, "UPDATE extract_attempts SET phase='failed' WHERE attempt_id=?", req.AttemptID)
				req.OnEnginePhase = func(phase string) error {
					if phase == "engine_waiting" {
						execSQL(t, e, "UPDATE extract_attempts SET phase='committed' WHERE attempt_id=?", req.AttemptID)
					}
					return nil
				}
			}
			req.AuthorizeSessionWork = func(context.Context) error { return engine.ErrForbidden }
			out, err = e.Extract(t.Context(), req)
			expectError(t, err, engine.ErrForbidden)
			if out.OK || len(out.TouchedDocIDs) != 0 || calls != 1 {
				t.Fatal(out, calls)
			}
		})
	}
}

func TestSessionSharedFailureTakesPrecedenceAndStopsDispatch(t *testing.T) {
	for _, tc := range []struct {
		name, outcome string
		err           error
	}{
		{"cleanup-unknown", "transport_uncertain", &engine.EngineError{Code: "codex_process_cleanup_unknown"}},
		{"deadline", "transport_uncertain", context.DeadlineExceeded},
		{"authorization", "auth_lost", engine.ErrForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			e := openSlice2(t, Config{StorePath: t.TempDir(), Completer: completionFunc(func(_ context.Context, _ CompletionRequest) (string, error) {
				calls++
				switch calls {
				case 1, 2:
					return "", sourceDiagnostic("lesson_source_invalid", "lessons[0].source_entry_ids[0]", 0, 0)
				case 3:
					return "", tc.err
				default:
					t.Fatal("model called after a shared failure")
					return "", nil
				}
			})})
			req := extractionRequest("precedence", qaCapture(t, e, "first", "2026-11-01"),
				qaCapture(t, e, "second", "2026-11-02"), qaCapture(t, e, "third", "2026-11-03"))
			req.SessionWorkID = "precedence-batch"
			out, err := e.Extract(t.Context(), req)
			expectError(t, err, tc.err)
			must(t, t.Context().Err())
			if out.OK || out.ModelCalls != 3 || calls != 3 || out.PendingGroups != 3 || out.Failure == nil || out.Failure.Group != 2 ||
				!slices.ContainsFunc(out.Diagnostics, func(d engine.ExtractionDiagnostic) bool {
					return d.Group == 1 && d.Code == "lesson_source_invalid"
				}) {
				t.Fatal(out, calls)
			}
			var raw string
			must(t, e.store.Reader().QueryRow("SELECT groups_json FROM session_extract_work").Scan(&raw))
			var groups []sessionWorkGroup
			must(t, json.Unmarshal([]byte(raw), &groups))
			if len(groups) != 3 || groups[0].LastOutcome != "definite_failed" || groups[0].FailureDetail == nil ||
				groups[1].LastOutcome != tc.outcome || groups[2].LastOutcome != "" {
				t.Fatal(raw)
			}
		})
	}
}

func TestSplitSessionCorrectionResumesGraphWithoutRepeatingLessons(t *testing.T) {
	for _, busy := range []bool{false, true} {
		t.Run(fmt.Sprintf("busy=%t", busy), func(t *testing.T) {
			var id string
			var lessonCalls, graphCalls int
			e := openSlice2(t, Config{StorePath: t.TempDir(), Completer: completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
				switch req.SchemaName {
				case "CodingDistillAndGraph":
					return "", &schemaError{"completion_schema_unsupported"}
				case "CodingDistillOnly":
					lessonCalls++
					source := id
					if lessonCalls == 1 {
						source = "out-of-group"
					}
					return fmt.Sprintf(`{"lessons":[%s]}`, lessonJSON(source, "convention", "", "SQLite WAL.")), nil
				case "GraphExtraction":
					graphCalls++
					if graphCalls == 1 {
						if busy {
							return "", &engine.EngineError{Code: "bridge_busy", StatusCode: http.StatusConflict}
						}
						return "", ErrCompleterUnavailable
					}
					return `{"entities":[],"edges":[]}`, nil
				default:
					t.Fatal(req.SchemaName)
					return "", nil
				}
			})})
			id = qaCapture(t, e, "session", "")
			req := extractionRequest("initial-split", id)
			req.SessionWorkID = "split-batch"
			out, err := e.Extract(t.Context(), req)
			if busy {
				assertEngineCode(t, err, "bridge_busy")
			} else {
				expectError(t, err, ErrCompleterUnavailable)
			}
			if out.OK || lessonCalls != 2 || graphCalls != 1 {
				t.Fatal(out, lessonCalls, graphCalls)
			}
			var raw string
			must(t, e.store.Reader().QueryRow("SELECT groups_json FROM session_extract_work").Scan(&raw))
			var groups []sessionWorkGroup
			must(t, json.Unmarshal([]byte(raw), &groups))
			if len(groups) != 1 || len(groups[0].SplitLessons) != 1 || groups[0].AutomaticUsed == busy {
				t.Fatal(raw)
			}

			req.AttemptID = "automatic-split"
			out, err = e.Extract(t.Context(), req)
			if !busy {
				if err == nil || out.OK || out.ModelCalls != 0 || lessonCalls != 2 || graphCalls != 1 {
					t.Fatal(out, err, lessonCalls, graphCalls)
				}
				req.AttemptID, req.SessionRetryID = "explicit-split", "manual-retry"
				out, err = e.Extract(t.Context(), req)
			}
			must(t, err)
			if !out.OK || out.ModelCalls != 1 || !slices.Equal(out.CoveredEntryIDs, []string{id}) || len(out.TouchedDocIDs) != 1 ||
				lessonCalls != 2 || graphCalls != 2 {
				t.Fatal(out, lessonCalls, graphCalls)
			}
		})
	}
}

func TestPendingSessionRejectsSupersededSimilarLesson(t *testing.T) {
	ctx := t.Context()
	var id string
	e := openSlice2(t, Config{StorePath: t.TempDir(), Completer: completionFunc(func(_ context.Context, _ CompletionRequest) (string, error) {
		return fmt.Sprintf(`{"lessons":[%s],"entities":[],"edges":[]}`,
			lessonJSON(id, "state", "store", "Store uses SQLite WAL.")), nil
	})})
	mem := func(date string) string {
		t.Helper()
		id = qaCapture(t, e, "memory-source", date)
		out, err := e.Extract(ctx, extractionRequest(id, id))
		must(t, err)
		if len(out.TouchedDocIDs) != 1 {
			t.Fatal(out)
		}
		return out.TouchedDocIDs[0]
	}
	old := mem("2026-11-01")
	req := extractionRequest("pending", qaCapture(t, e, "pending-source", "2026-11-02"))
	req.SessionWorkID = "pending-batch"
	claimed, qa, err := e.readSessionEntries(ctx, req)
	must(t, err)
	model := modelSnapshot{}
	work, err := e.loadSessionWork(ctx, req, model, claimed, qa)
	must(t, err)
	if !slices.Contains(work.references, "document:"+old) {
		t.Fatal(work.references)
	}
	must(t, e.verifySessionJournal(ctx, "ds", work))

	replacement := mem("2026-11-03")
	var state string
	must(t, e.store.Reader().QueryRow("SELECT lifecycle_state FROM documents WHERE id=?", old).Scan(&state))
	if state != "superseded" {
		t.Fatal(state)
	}
	var n int
	must(t, e.store.Reader().QueryRow("SELECT count(*) FROM session_extract_work WHERE work_key=?", work.key).Scan(&n))
	if n != 0 {
		t.Fatal("supersession left stale work", n)
	}

	// Verify that the read paths reject a stale reference even if a journal row exists.
	execSQL(t, e, `INSERT INTO session_extract_work(work_key,dataset_id,input_version,raw_versions_json,references_json,glossary,groups_json)
		VALUES(?,'ds',?,?,?,?,?)`, work.key, work.version, jsonList(work.raw), jsonList(work.references), work.glossary, jsonList(work.groups))
	expectError(t, e.verifySessionJournal(ctx, "ds", work), engine.ErrNotFound)
	regenerated, err := e.loadSessionWork(ctx, req, model, claimed, qa)
	must(t, err)
	if slices.Contains(regenerated.references, "document:"+old) || !slices.Contains(regenerated.references, "document:"+replacement) {
		t.Fatal(regenerated.references)
	}
	must(t, e.verifySessionJournal(ctx, "ds", regenerated))
}

func TestSessionJournalVersionFencesCheckpointAndPreservesReceipt(t *testing.T) {
	ctx := t.Context()
	calls := 0
	e := openSlice2(t, Config{StorePath: t.TempDir(), Completer: completionFunc(func(_ context.Context, _ CompletionRequest) (string, error) {
		calls++
		return emptyDistillation, nil
	})})
	committed := extractionRequest("committed", qaCapture(t, e, "committed-session", "2026-11-01"))
	committed.SessionWorkID = "committed-batch"
	out, err := e.Extract(ctx, committed)
	must(t, err)

	pending := extractionRequest("pending", qaCapture(t, e, "pending-session", "2026-11-02"))
	pending.SessionWorkID = "pending-batch"
	claimed, qa, err := e.readSessionEntries(ctx, pending)
	must(t, err)
	model := modelSnapshot{}
	oldWork, err := e.loadSessionWork(ctx, pending, model, claimed, qa)
	must(t, err)
	oldWork.version = "version-one"
	execSQL(t, e, "UPDATE session_extract_work SET input_version=? WHERE work_key=?", oldWork.version, oldWork.key)
	oldWork.groups[0].Result = &distillOutput{}
	must(t, e.persistSessionGroup(ctx, oldWork.key, oldWork.version, 0, &oldWork.groups[0]))

	work, err := e.loadSessionWork(ctx, pending, model, claimed, qa)
	must(t, err)
	if work.version == oldWork.version || len(work.groups) != 1 || work.groups[0].Result != nil {
		t.Fatal(work.version, work.groups)
	}
	expectError(t, e.persistSessionGroup(ctx, oldWork.key, oldWork.version, 0, &oldWork.groups[0]), engine.ErrNotFound)
	var cached bool
	must(t, e.store.Reader().QueryRow(`SELECT json_type(groups_json,'$[0].result') IS NOT NULL
		FROM session_extract_work WHERE work_key=?`, work.key).Scan(&cached))
	if cached {
		t.Fatal("stale finalizer wrote to replacement journal")
	}

	replay, err := e.Extract(ctx, committed)
	must(t, err)
	if !replay.OK || calls != 1 || replay.ModelCalls != 0 || replay.PipelineRunID != out.PipelineRunID ||
		!slices.Equal(replay.CoveredEntryIDs, committed.ExpectedEntryIDs) {
		t.Fatal(replay, calls)
	}
}

func TestV7UpgradeInvalidatesNonActiveSessionReferences(t *testing.T) {
	cfg := Config{StorePath: t.TempDir()}
	e := openSlice2(t, cfg)
	stale := ingestDoc(t, e, "ds", "referenced before upgrade", nil)
	active := ingestDoc(t, e, "ds", "referenced after upgrade", nil)
	execSQL(t, e, `
		DROP TRIGGER delete_session_extract_work_doc;
		CREATE TRIGGER delete_session_extract_work_doc AFTER UPDATE OF lifecycle_state ON documents
		WHEN NEW.lifecycle_state = 'deleted' AND OLD.lifecycle_state <> 'deleted' BEGIN
			DELETE FROM session_extract_work WHERE dataset_id = OLD.dataset_id
			AND EXISTS (SELECT 1 FROM json_each(session_extract_work.references_json) WHERE value = 'document:' || OLD.id);
		END;
		PRAGMA user_version = 7;
	`)
	for key, id := range map[string]string{"stale": stale.DocumentID, "active": active.DocumentID} {
		execSQL(t, e, `INSERT INTO session_extract_work(work_key,dataset_id,input_version,raw_versions_json,references_json,glossary,groups_json)
			VALUES(?,'ds','old','[]',?,'','[]')`, key, jsonList([]string{"document:" + id}))
	}
	execSQL(t, e, "UPDATE documents SET lifecycle_state='superseded' WHERE id=?", stale.DocumentID)
	var n int
	must(t, e.store.Reader().QueryRow("SELECT count(*) FROM session_extract_work").Scan(&n))
	if n != 2 {
		t.Fatal("invalid v7 fixture", n)
	}
	must(t, e.Close())
	e = openSlice2(t, cfg)

	var version int
	must(t, e.store.Reader().QueryRow("PRAGMA user_version").Scan(&version))
	var key string
	must(t, e.store.Reader().QueryRow("SELECT work_key FROM session_extract_work").Scan(&key))
	must(t, e.store.Reader().QueryRow("SELECT count(*) FROM session_extract_work").Scan(&n))
	if version != 8 || key != "active" || n != 1 {
		t.Fatal(version, key, n)
	}
	execSQL(t, e, "UPDATE documents SET lifecycle_state='superseded' WHERE id=?", active.DocumentID)
	must(t, e.store.Reader().QueryRow("SELECT count(*) FROM session_extract_work").Scan(&n))
	if n != 0 {
		t.Fatal("upgraded trigger left stale work", n)
	}
}

func validateLessonsWithDiagnostics(lessons []lessonOutput, claimed []string, texts map[string]sourceEntryTexts, diagnostics *[]engine.ExtractionDiagnostic, readOnlyQA []string) error {
	kept, _, err := filterSessionLessons(lessons, BudgetWindow{ClaimedEntryIDs: claimed, ReadOnlyQATexts: readOnlyQA}, texts, diagnostics)
	copy(lessons, kept)
	return err
}
