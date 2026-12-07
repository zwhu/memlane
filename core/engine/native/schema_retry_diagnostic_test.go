package native

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/zwhu/memlane/core/engine"
)

type locatedTestError struct {
	code     string
	location string
	fault    engine.FaultClass
}

func (e *locatedTestError) Error() string                { return e.code }
func (e *locatedTestError) OutputSchemaLocation() string { return e.location }
func (e *locatedTestError) FaultClass() engine.FaultClass {
	if e.fault != "" {
		return e.fault
	}
	return engine.ClassifyCompletionFault(e.code, 502, nil)
}

func seedSingleQASession(t *testing.T, e *Engine, scope engine.Scope, session string) string {
	t.Helper()
	res, err := e.Ingest(t.Context(), engine.IngestRequest{
		Scope:      scope,
		Kind:       engine.IngestKindCaptureQA,
		SourceMeta: engine.SourceMeta{SessionID: session, ContextDate: "2026-12-07"},
		Content: map[string]any{
			"question": "How does SQLite store WAL files?",
			"answer":   "SQLite writes WAL frames and checkpoints them into the main database file.",
		},
	})
	must(t, err)
	return res.EntryID
}

const validSingleLessonJSON = `{"lessons":[{"title":"SQLite WAL","statement":"SQLite writes WAL frames and checkpoints them into the main database file.","why_learned":"Confirmed in session QA.","lesson_type":"convention","state_key":"","source_indices":[1],"search_terms":["sqlite wal"],"source_phrases":[]}],"entities":[],"edges":[]}`

func TestExtractSingleInCallRetryRecoversSchemaInvalid(t *testing.T) {
	cases := []struct {
		name      string
		firstResp string
		firstErr  error
	}{
		{
			name:     "pi_schema_failed with location",
			firstErr: &locatedTestError{code: "pi_schema_failed", location: "lessons[0].source_phrases"},
		},
		{
			name:     "codex_schema_failed root",
			firstErr: &locatedTestError{code: "codex_schema_failed"},
		},
		{
			name:     "antigravity_structured_output_missing",
			firstErr: &locatedTestError{code: "antigravity_structured_output_missing"},
		},
		{
			name:      "decodeSessionOutput invalid json",
			firstResp: "```json\nnot valid json",
		},
		{
			name:      "decodeSessionOutput missing lessons",
			firstResp: `{"entities":[],"edges":[]}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			scope := engine.Scope{DatasetID: "d"}
			calls := 0
			e, db := openV30Test(t, completionFunc(func(context.Context, CompletionRequest) (string, error) {
				calls++
				if calls == 1 {
					return tc.firstResp, tc.firstErr
				}
				return validSingleLessonJSON, nil
			}))
			entryID := seedSingleQASession(t, e, scope, "s-recover")
			must(t, execSQLTest(ctx, db, `UPDATE messages SET extract_phase='engine_started' WHERE dataset_id='d' AND entry_id=?`, entryID))

			out, err := e.Extract(ctx, engine.ExtractRequest{
				Scope:            scope,
				Mode:             engine.ExtractModeSessions,
				SessionIDs:       []string{"s-recover"},
				ExpectedEntryIDs: []string{entryID},
				AttemptID:        "attempt-recover",
			})
			must(t, err)
			if !out.OK || out.ModelCalls != 2 || calls != 2 || out.Failure != nil || len(out.TouchedDocIDs) != 1 {
				t.Fatalf("unexpected recovery result: calls=%d out=%+v", calls, out)
			}
			var phase string
			var unknown int
			must(t, db.QueryRowContext(ctx, `SELECT extract_phase,extract_result_unknown FROM messages WHERE dataset_id='d' AND entry_id=?`, entryID).Scan(&phase, &unknown))
			if phase != "succeeded" || unknown != 0 {
				t.Fatalf("message state = (%q, unknown=%d), want (succeeded, 0)", phase, unknown)
			}
			hits, err := e.Search(ctx, engine.SearchRequest{
				Scopes:  []engine.Scope{scope},
				Query:   "sqlite wal",
				Filters: engine.SearchFilters{Kind: "distilled"},
			})
			must(t, err)
			if len(hits.Hits) != 1 || hits.Hits[0].DocumentID != out.TouchedDocIDs[0] {
				t.Fatalf("committed lesson not searchable: %+v", hits.Hits)
			}
		})
	}
}

func TestExtractSchemaInvalidStrictRetryCapAndDiagnosticPropagation(t *testing.T) {
	t.Run("group 1 field location stops strictly at 2 calls", func(t *testing.T) {
		ctx := t.Context()
		scope := engine.Scope{DatasetID: "d"}
		calls := 0
		e, _ := openV30Test(t, completionFunc(func(context.Context, CompletionRequest) (string, error) {
			calls++
			switch calls {
			case 1:
				return "", &locatedTestError{code: "pi_schema_failed", location: "lessons[0].title"}
			case 2:
				return "", &locatedTestError{code: "pi_schema_failed", location: "lessons[0].source_phrases"}
			default:
				t.Fatalf("exceeded single in-call retry cap: call %d", calls)
				return "", nil
			}
		}))
		entryID := seedSingleQASession(t, e, scope, "s-cap")

		out, err := e.Extract(ctx, engine.ExtractRequest{
			Scope:            scope,
			Mode:             engine.ExtractModeSessions,
			SessionIDs:       []string{"s-cap"},
			ExpectedEntryIDs: []string{entryID},
			AttemptID:        "attempt-cap",
		})
		if err == nil || err.Error() != "pi_schema_failed" {
			t.Fatalf("Extract err = %v, want pi_schema_failed", err)
		}
		if out.OK || out.ModelCalls != 2 || calls != 2 {
			t.Fatalf("calls=%d out=%+v, want ModelCalls=2 OK=false", calls, out)
		}
		if out.Failure == nil || out.Failure.Group != 1 || out.Failure.Field != "lessons[0].source_phrases" || out.Failure.Code != "pi_schema_failed" {
			t.Fatalf("out.Failure = %+v, want group=1 field=lessons[0].source_phrases code=pi_schema_failed", out.Failure)
		}
	})

	t.Run("group 1 root json error preserves group without field", func(t *testing.T) {
		ctx := t.Context()
		scope := engine.Scope{DatasetID: "d"}
		calls := 0
		e, _ := openV30Test(t, completionFunc(func(context.Context, CompletionRequest) (string, error) {
			calls++
			return "", &locatedTestError{code: "pi_schema_failed"}
		}))
		entryID := seedSingleQASession(t, e, scope, "s-root")

		out, err := e.Extract(ctx, engine.ExtractRequest{
			Scope:            scope,
			Mode:             engine.ExtractModeSessions,
			SessionIDs:       []string{"s-root"},
			ExpectedEntryIDs: []string{entryID},
			AttemptID:        "attempt-root",
		})
		if err == nil || err.Error() != "pi_schema_failed" {
			t.Fatalf("Extract err = %v, want pi_schema_failed", err)
		}
		if out.ModelCalls != 2 || calls != 2 {
			t.Fatalf("calls=%d ModelCalls=%d, want 2", calls, out.ModelCalls)
		}
		if out.Failure == nil || out.Failure.Group != 1 || out.Failure.Field != "" || out.Failure.Code != "pi_schema_failed" {
			t.Fatalf("out.Failure = %+v, want group=1 field='' code=pi_schema_failed", out.Failure)
		}
	})

	t.Run("group 2 failure sets group 2 on initial run and replay", func(t *testing.T) {
		ctx := t.Context()
		scope := engine.Scope{DatasetID: "d"}
		calls := 0
		e, _ := openV30Test(t, completionFunc(func(context.Context, CompletionRequest) (string, error) {
			calls++
			if calls == 1 {
				return validSingleLessonJSON, nil
			}
			return "", &locatedTestError{code: "pi_schema_failed", location: "lessons[0].source_phrases"}
		}))
		var entryIDs []string
		for i := range 3 {
			res, err := e.Ingest(ctx, engine.IngestRequest{
				Scope:      scope,
				Kind:       engine.IngestKindCaptureQA,
				SourceMeta: engine.SourceMeta{SessionID: "s-two-groups", ContextDate: "2026-12-07"},
				Content: map[string]any{
					"question": fmt.Sprintf("Q%d %s", i, strings.Repeat("问", MaxQAQuestionRunes)),
					"answer":   fmt.Sprintf("A%d %s", i, strings.Repeat("答", MaxQAAnswerRunes)),
				},
			})
			must(t, err)
			entryIDs = append(entryIDs, res.EntryID)
		}

		req := engine.ExtractRequest{
			Scope:            scope,
			Mode:             engine.ExtractModeSessions,
			SessionIDs:       []string{"s-two-groups"},
			ExpectedEntryIDs: entryIDs,
			AttemptID:        "attempt-two-groups-1",
		}
		out, err := e.Extract(ctx, req)
		if err == nil || err.Error() != "pi_schema_failed" {
			t.Fatalf("Extract err = %v, want pi_schema_failed", err)
		}
		if out.ModelCalls != 3 || calls != 3 || len(out.TouchedDocIDs) != 1 {
			t.Fatalf("first run: calls=%d out=%+v", calls, out)
		}
		if out.Failure == nil || out.Failure.Group != 2 || out.Failure.Field != "lessons[0].source_phrases" || out.Failure.Code != "pi_schema_failed" {
			t.Fatalf("first run out.Failure = %+v, want group=2 field=lessons[0].source_phrases code=pi_schema_failed", out.Failure)
		}

		req.AttemptID = "attempt-two-groups-2"
		replay, err := e.Extract(ctx, req)
		if err == nil || err.Error() != "pi_schema_failed" {
			t.Fatalf("replay err = %v, want pi_schema_failed", err)
		}
		if replay.ReusedGroups != 1 || replay.ModelCalls != 2 || calls != 5 {
			t.Fatalf("replay: calls=%d out=%+v", calls, replay)
		}
		if replay.Failure == nil || replay.Failure.Group != 2 || replay.Failure.Field != "lessons[0].source_phrases" || replay.Failure.Code != "pi_schema_failed" {
			t.Fatalf("replay out.Failure = %+v, want group=2 field=lessons[0].source_phrases code=pi_schema_failed", replay.Failure)
		}
	})

	t.Run("http bridge header preserves search_terms location", func(t *testing.T) {
		ctx := t.Context()
		scope := engine.Scope{DatasetID: "d"}
		calls := 0
		e, _ := openV30Test(t, nil)
		_, err := e.ApplyModel(ctx, engine.ApplyModelRequest{
			OperationID: "bridge-op",
			GenerationConfig: map[string]any{
				"mode":     "agent_bridge",
				"endpoint": "http://127.0.0.1:18791/v1",
				"model":    "pi/deepseek-flash",
				"api_key":  "local",
			},
			OutputLanguage: "zh-CN",
		})
		must(t, err)
		e.httpCompleter.Client = &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
			calls++
			res := &http.Response{
				StatusCode: http.StatusBadGateway,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"pi_schema_failed"}}`)),
			}
			res.Header.Set("X-Memlane-Output-Schema-Location", "lessons[0].search_terms")
			return res, nil
		})}
		entryID := seedSingleQASession(t, e, scope, "s-http-bridge")

		out, err := e.Extract(ctx, engine.ExtractRequest{
			Scope:            scope,
			Mode:             engine.ExtractModeSessions,
			SessionIDs:       []string{"s-http-bridge"},
			ExpectedEntryIDs: []string{entryID},
			AttemptID:        "attempt-http-bridge",
		})
		if err == nil || err.Error() != "pi_schema_failed" {
			t.Fatalf("Extract err = %v, want pi_schema_failed", err)
		}
		if out.ModelCalls != 2 || calls != 2 {
			t.Fatalf("calls=%d ModelCalls=%d, want 2", calls, out.ModelCalls)
		}
		if out.Failure == nil || out.Failure.Group != 1 || out.Failure.Field != "lessons[0].search_terms" || out.Failure.Code != "pi_schema_failed" {
			t.Fatalf("out.Failure = %+v, want group=1 field=lessons[0].search_terms code=pi_schema_failed", out.Failure)
		}
	})
}

func TestExtractNoRetryBoundaries(t *testing.T) {
	t.Run("FaultSchemaUnsupported falls back to split schema without wasting a retry", func(t *testing.T) {
		ctx := t.Context()
		scope := engine.Scope{DatasetID: "d"}
		var schemas []string
		e, _ := openV30Test(t, completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
			schemas = append(schemas, req.SchemaName)
			switch req.SchemaName {
			case "CodingDistillAndGraph":
				return "", &locatedTestError{code: "pi_provider_schema_unsupported", fault: engine.FaultSchemaUnsupported}
			case "CodingDistillOnly":
				return `{"lessons":[{"title":"SQLite WAL","statement":"SQLite writes WAL frames.","why_learned":"Confirmed.","lesson_type":"convention","state_key":"","source_indices":[1],"search_terms":[],"source_phrases":[]}]}`, nil
			case "GraphExtraction":
				return `{"entities":[],"edges":[]}`, nil
			default:
				return "", fmt.Errorf("unexpected schema %s", req.SchemaName)
			}
		}))
		entryID := seedSingleQASession(t, e, scope, "s-split")

		out, err := e.Extract(ctx, engine.ExtractRequest{
			Scope:            scope,
			Mode:             engine.ExtractModeSessions,
			SessionIDs:       []string{"s-split"},
			ExpectedEntryIDs: []string{entryID},
			AttemptID:        "attempt-split",
		})
		must(t, err)
		wantSchemas := []string{"CodingDistillAndGraph", "CodingDistillOnly", "GraphExtraction"}
		if !out.OK || out.ModelCalls != 3 || !slices.Equal(schemas, wantSchemas) {
			t.Fatalf("split fallback: out=%+v schemas=%v, want %v", out, schemas, wantSchemas)
		}
	})

	t.Run("ctx cancellation prevents attempt 2", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		scope := engine.Scope{DatasetID: "d"}
		calls := 0
		e, _ := openV30Test(t, completionFunc(func(context.Context, CompletionRequest) (string, error) {
			calls++
			cancel()
			return "", &locatedTestError{code: "pi_schema_failed", location: "lessons[0].source_phrases"}
		}))
		entryID := seedSingleQASession(t, e, scope, "s-cancel")

		out, err := e.Extract(ctx, engine.ExtractRequest{
			Scope:            scope,
			Mode:             engine.ExtractModeSessions,
			SessionIDs:       []string{"s-cancel"},
			ExpectedEntryIDs: []string{entryID},
			AttemptID:        "attempt-cancel",
		})
		if err == nil {
			t.Fatal("expected error after cancellation")
		}
		if calls != 1 || out.ModelCalls != 1 {
			t.Fatalf("calls=%d ModelCalls=%d, want 1", calls, out.ModelCalls)
		}
	})

	t.Run("beforeCall ErrForbidden prevents attempt 2", func(t *testing.T) {
		ctx := t.Context()
		scope := engine.Scope{DatasetID: "d"}
		calls := 0
		authChecks := 0
		e, _ := openV30Test(t, completionFunc(func(context.Context, CompletionRequest) (string, error) {
			calls++
			return "", &locatedTestError{code: "pi_schema_failed", location: "lessons[0].source_phrases"}
		}))
		entryID := seedSingleQASession(t, e, scope, "s-forbid")

		out, err := e.Extract(ctx, engine.ExtractRequest{
			Scope:            scope,
			Mode:             engine.ExtractModeSessions,
			SessionIDs:       []string{"s-forbid"},
			ExpectedEntryIDs: []string{entryID},
			AttemptID:        "attempt-forbid",
			AuthorizeWork: func(context.Context) error {
				authChecks++
				// Check 1 is Extract entry guard; check 2 is attempt 0; check 3 is attempt 1.
				if authChecks >= 3 {
					return engine.ErrForbidden
				}
				return nil
			},
		})
		if !errors.Is(err, engine.ErrForbidden) {
			t.Fatalf("Extract err = %v, want ErrForbidden", err)
		}
		if calls != 1 || out.ModelCalls != 1 {
			t.Fatalf("calls=%d ModelCalls=%d, want 1", calls, out.ModelCalls)
		}
	})

	t.Run("non-schema errors never retry", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			resp        string
			err         error
			wantCode    string
			wantField   string
		}{
			{
				name:      "lesson_source_invalid via bridge location",
				err:       &locatedTestError{code: "pi_schema_failed", location: "lessons[0].source_phrases[0].entry_id"},
				wantCode:  "lesson_source_invalid",
				wantField: "lessons[0].source_phrases[0].entry_id",
			},
			{
				name:     "evidence_rejected",
				resp:     `{"lessons":[{"title":"Bad","statement":"Claim","why_learned":"Why","lesson_type":"convention","state_key":"","source_indices":[99],"search_terms":[],"source_phrases":[]}],"entities":[],"edges":[]}`,
				wantCode: "evidence_rejected",
			},
			{
				name:     "pi_timeout",
				err:      &engine.EngineError{StatusCode: 504, Code: "pi_timeout"},
				wantCode: "extract_failed",
			},
			{
				name:     "pi_rate_limited",
				err:      &engine.EngineError{StatusCode: 429, Code: "pi_rate_limited"},
				wantCode: "extract_failed",
			},
			{
				name:     "pi_authentication_required",
				err:      &engine.EngineError{StatusCode: 409, Code: "pi_authentication_required"},
				wantCode: "extract_failed",
			},
			{
				name:     "completer_unavailable",
				err:      ErrCompleterUnavailable,
				wantCode: "model_unavailable",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx := t.Context()
				scope := engine.Scope{DatasetID: "d"}
				calls := 0
				e, _ := openV30Test(t, completionFunc(func(context.Context, CompletionRequest) (string, error) {
					calls++
					return tc.resp, tc.err
				}))
				entryID := seedSingleQASession(t, e, scope, "s-noretry-"+tc.name)

				out, err := e.Extract(ctx, engine.ExtractRequest{
					Scope:            scope,
					Mode:             engine.ExtractModeSessions,
					SessionIDs:       []string{"s-noretry-" + tc.name},
					ExpectedEntryIDs: []string{entryID},
					AttemptID:        "attempt-noretry-" + tc.name,
				})
				if err == nil {
					t.Fatal("expected error")
				}
				if calls != 1 || out.ModelCalls != 1 {
					t.Fatalf("calls=%d ModelCalls=%d, want 1", calls, out.ModelCalls)
				}
				if out.Failure == nil || out.Failure.Group != 1 || out.Failure.Code != tc.wantCode || out.Failure.Field != tc.wantField {
					t.Fatalf("out.Failure = %+v, want group=1 code=%q field=%q", out.Failure, tc.wantCode, tc.wantField)
				}
			})
		}
	})
}

func TestSessionOutputPositionSearchTermsAndPromptContract(t *testing.T) {
	for _, valid := range []string{
		"lessons",
		"lessons[0].search_terms",
		"lessons[0].search_terms[2]",
		"lessons[0].source_phrases",
		"lessons[0].source_phrases[0].phrase",
		"entities[0].name",
		"edges[0].fact_text",
	} {
		if !sessionOutputPosition.MatchString(valid) {
			t.Errorf("sessionOutputPosition rejected valid path %q", valid)
		}
	}
	for _, invalid := range []string{
		"",
		"lessons[0].undeclared_secret_key",
		"../etc/passwd",
	} {
		if sessionOutputPosition.MatchString(invalid) {
			t.Errorf("sessionOutputPosition accepted invalid path %q", invalid)
		}
	}

	err := bridgeOutputError("pi_schema_failed", "lessons[0].search_terms")
	diag := sessionErrorDiagnostic(err)
	if diag.Code != "pi_schema_failed" || diag.Field != "lessons[0].search_terms" {
		t.Fatalf("bridgeOutputError diagnostic = %+v", diag)
	}

	prompt := getPrompt("coding_distill_and_graph")
	if strings.Contains(prompt, "省略引文") || strings.Contains(prompt, "必要时返回 lessons: []") {
		t.Fatalf("prompt still contains contradictory omission wording: %s", prompt)
	}
	for _, required := range []string{
		"纯 JSON",
		"不要使用 Markdown 代码块围栏",
		"lessons",
		"entities",
		"edges",
		"state_key",
		"source_phrases",
		"search_terms",
		"不要省略",
	} {
		if !strings.Contains(prompt, required) {
			t.Errorf("prompt missing expected schema guidance %q", required)
		}
	}
}

func TestExtractDocumentsSingleRetryAndDiagnosticPropagation(t *testing.T) {
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "d"}

	t.Run("recovers on attempt 2 after decodeStructured failure", func(t *testing.T) {
		calls := 0
		e, _ := openV30Test(t, completionFunc(func(context.Context, CompletionRequest) (string, error) {
			calls++
			if calls == 1 {
				return `{"entities":[{"name":123,"entity_type":"concept","summary":"","aliases":[]}],"edges":[]}`, nil
			}
			return `{"entities":[],"edges":[]}`, nil
		}))
		doc, err := e.Ingest(ctx, engine.IngestRequest{Scope: scope, Kind: engine.IngestKindDocument, Content: "doc body"})
		must(t, err)
		out, err := e.Extract(ctx, engine.ExtractRequest{Scope: scope, Mode: engine.ExtractModeDocuments, DocIDs: []string{doc.DocumentID}})
		must(t, err)
		if !out.OK || out.ModelCalls != 2 || calls != 2 || out.Failure != nil {
			t.Fatalf("doc retry recovery: calls=%d out=%+v", calls, out)
		}
	})

	t.Run("stops at 2 calls and records group 1 field diagnostic", func(t *testing.T) {
		calls := 0
		e, _ := openV30Test(t, completionFunc(func(context.Context, CompletionRequest) (string, error) {
			calls++
			return `{"entities":[{"name":123,"entity_type":"concept","summary":"","aliases":[]}],"edges":[]}`, nil
		}))
		doc, err := e.Ingest(ctx, engine.IngestRequest{Scope: scope, Kind: engine.IngestKindDocument, Content: "doc body"})
		must(t, err)
		out, err := e.Extract(ctx, engine.ExtractRequest{Scope: scope, Mode: engine.ExtractModeDocuments, DocIDs: []string{doc.DocumentID}})
		if err == nil || err.Error() != "completion_schema_invalid" {
			t.Fatalf("doc extract err = %v, want completion_schema_invalid", err)
		}
		if out.OK || out.ModelCalls != 2 || calls != 2 {
			t.Fatalf("calls=%d out=%+v", calls, out)
		}
		if out.Failure == nil || out.Failure.Group != 1 || out.Failure.Field != "entities[0].name" || out.Failure.Code != "completion_schema_invalid" {
			t.Fatalf("out.Failure = %+v, want group=1 field=entities[0].name code=completion_schema_invalid", out.Failure)
		}
	})
}
