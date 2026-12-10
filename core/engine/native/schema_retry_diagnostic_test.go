package native

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/kit/llm"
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

const validSingleLessonJSON = `{"lessons":[{"title":"SQLite WAL","statement":"SQLite writes WAL frames and checkpoints them into the main database file.","why_learned":"Confirmed in session QA.","lesson_type":"convention","state_key":"","source_indices":[1],"search_terms":["wal checkpointing"],"source_phrases":[]}]}`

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
	t.Run("FaultSchemaUnsupported does not retry", func(t *testing.T) {
		ctx := t.Context()
		scope := engine.Scope{DatasetID: "d"}
		calls := 0
		e, _ := openV30Test(t, completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
			calls++
			return "", &locatedTestError{code: "pi_provider_schema_unsupported", fault: engine.FaultSchemaUnsupported}
		}))
		entryID := seedSingleQASession(t, e, scope, "s-unsupported")

		out, err := e.Extract(ctx, engine.ExtractRequest{
			Scope:            scope,
			Mode:             engine.ExtractModeSessions,
			SessionIDs:       []string{"s-unsupported"},
			ExpectedEntryIDs: []string{entryID},
			AttemptID:        "attempt-unsupported",
		})
		if err == nil || out.OK || out.ModelCalls != 1 || calls != 1 {
			t.Fatalf("unsupported schema should fail in 1 call: calls=%d out=%+v err=%v", calls, out, err)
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

	t.Run("evidence_rejected retries once with targeted hint and respects shared 2-call budget", func(t *testing.T) {
		ctx := t.Context()
		scope := engine.Scope{DatasetID: "d"}
		badResp := `{"lessons":[{"title":"Bad","statement":"Claim","why_learned":"Why","lesson_type":"convention","state_key":"","source_indices":[99],"search_terms":[],"source_phrases":[]}]}`
		goodResp := `{"lessons":[{"title":"WAL","statement":"SQLite writes WAL frames.","why_learned":"Verified in QA","lesson_type":"convention","state_key":"","source_indices":[1],"search_terms":[],"source_phrases":[{"source_index":1,"role":"assistant","phrase":"SQLite writes WAL frames"}]}]}`

		// 1. First attempt evidence_rejected -> targeted system hint -> second attempt succeeds.
		calls := 0
		var prompts, inputs []string
		e, _ := openV30Test(t, completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
			calls++
			prompts = append(prompts, req.Messages[0].Content)
			inputs = append(inputs, req.Messages[1].Content)
			if calls == 1 {
				return badResp, nil
			}
			return goodResp, nil
		}))
		entryID := seedSingleQASession(t, e, scope, "s-ev-recover")
		out, err := e.Extract(ctx, engine.ExtractRequest{
			Scope:            scope,
			Mode:             engine.ExtractModeSessions,
			SessionIDs:       []string{"s-ev-recover"},
			ExpectedEntryIDs: []string{entryID},
			AttemptID:        "att-ev-recover",
		})
		if err != nil {
			t.Fatalf("expected evidence retry recovery, got err=%v", err)
		}
		if calls != 2 || out.ModelCalls != 2 || len(out.TouchedDocIDs) != 1 {
			t.Fatalf("calls=%d ModelCalls=%d docs=%d, want 2/2/1", calls, out.ModelCalls, len(out.TouchedDocIDs))
		}
		if inputs[0] != inputs[1] {
			t.Fatal("evidence retry mutated user input")
		}
		if !strings.Contains(prompts[1], "source_indices") || !strings.Contains(prompts[1], "1 到 1") {
			t.Fatalf("second prompt missing targeted source_indices hint: %q", prompts[1])
		}

		// 2. Repeated evidence_rejected stops strictly at 2 calls and persists group diagnostics.
		calls = 0
		e2, _ := openV30Test(t, completionFunc(func(context.Context, CompletionRequest) (string, error) {
			calls++
			return badResp, nil
		}))
		entryID2 := seedSingleQASession(t, e2, scope, "s-ev-fail")
		out2, err2 := e2.Extract(ctx, engine.ExtractRequest{
			Scope:            scope,
			Mode:             engine.ExtractModeSessions,
			SessionIDs:       []string{"s-ev-fail"},
			ExpectedEntryIDs: []string{entryID2},
			AttemptID:        "att-ev-fail",
		})
		if err2 == nil || engine.DiagnosticCode(err2) != "evidence_rejected" {
			t.Fatalf("err = %v (code=%q), want evidence_rejected", err2, engine.DiagnosticCode(err2))
		}
		if calls != 2 || out2.ModelCalls != 2 {
			t.Fatalf("calls=%d ModelCalls=%d, want 2", calls, out2.ModelCalls)
		}
		var payload string
		must(t, e2.store.Reader().QueryRowContext(ctx, `SELECT payload_json FROM ops_records
			WHERE kind='extract_group_run' AND subject_id='att-ev-fail' AND status='failed' AND error_code='evidence_rejected'`).Scan(&payload))
		if !strings.Contains(payload, `"lesson_rejected_no_valid_source"`) {
			t.Fatalf("extract_group_run payload_json missing group diagnostics: %s", payload)
		}

		// 3. Schema retry consumes the 2-call budget; a subsequent evidence_rejected does NOT trigger a 3rd call.
		calls = 0
		e3, _ := openV30Test(t, completionFunc(func(context.Context, CompletionRequest) (string, error) {
			calls++
			if calls == 1 {
				return "not-json", nil
			}
			return badResp, nil
		}))
		entryID3 := seedSingleQASession(t, e3, scope, "s-ev-budget")
		out3, err3 := e3.Extract(ctx, engine.ExtractRequest{
			Scope:            scope,
			Mode:             engine.ExtractModeSessions,
			SessionIDs:       []string{"s-ev-budget"},
			ExpectedEntryIDs: []string{entryID3},
			AttemptID:        "att-ev-budget",
		})
		if err3 == nil || engine.DiagnosticCode(err3) != "evidence_rejected" {
			t.Fatalf("err = %v, want evidence_rejected", err3)
		}
		if calls != 2 || out3.ModelCalls != 2 {
			t.Fatalf("shared budget exceeded: calls=%d ModelCalls=%d, want 2", calls, out3.ModelCalls)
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
		"decisions[0].action",
	} {
		if !sessionOutputPosition.MatchString(valid) {
			t.Errorf("sessionOutputPosition rejected valid path %q", valid)
		}
	}
	for _, invalid := range []string{
		"",
		"lessons[0].undeclared_secret_key",
		"entities[0].name",
		"edges[0].fact_text",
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

	prompt := getPrompt("coding_distill")
	if strings.Contains(prompt, "省略引文") || strings.Contains(prompt, "必要时返回 lessons: []") {
		t.Fatalf("prompt still contains contradictory omission wording: %s", prompt)
	}
	for _, required := range []string{
		"纯 JSON",
		"不要使用 Markdown 代码块围栏",
		"lessons",
		"state_key",
		"source_phrases",
		"search_terms",
		"不要省略",
		"code_derivable",
		"not_durable",
	} {
		if !strings.Contains(prompt, required) {
			t.Errorf("prompt missing expected schema guidance %q", required)
		}
	}
}

func TestExtractDocumentsSingleRetryAndDiagnosticPropagation(t *testing.T) {
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "d"}

	t.Run("recovers on attempt 2 after decodeSessionOutput failure", func(t *testing.T) {
		calls := 0
		e, _ := openV30Test(t, completionFunc(func(context.Context, CompletionRequest) (string, error) {
			calls++
			if calls == 1 {
				return `{"lessons":"not-an-array"}`, nil
			}
			return `{"lessons":[]}`, nil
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
			return `{"lessons":"not-an-array"}`, nil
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
		if out.Failure == nil || out.Failure.Group != 1 || out.Failure.Field != "lessons" || out.Failure.Code != "completion_schema_invalid" {
			t.Fatalf("out.Failure = %+v, want group=1 field=lessons code=completion_schema_invalid", out.Failure)
		}
	})
}

type detailedSchemaTestError struct {
	code     string
	location string
	reason   string
	expected string
	rawLeak  string
}

func (e *detailedSchemaTestError) Error() string {
	if e.rawLeak != "" {
		return e.code + ": " + e.rawLeak
	}
	return e.code
}
func (e *detailedSchemaTestError) OutputSchemaLocation() string { return e.location }
func (e *detailedSchemaTestError) OutputSchemaReason() string   { return e.reason }
func (e *detailedSchemaTestError) OutputSchemaExpected() string { return e.expected }
func (e *detailedSchemaTestError) FaultClass() engine.FaultClass {
	return engine.ClassifyCompletionFault(e.code, 502, nil)
}

func wrapBridgeDetailedErr(e *detailedSchemaTestError) error {
	return &engine.EngineError{StatusCode: 502, Code: e.code, Message: e.rawLeak, Err: e}
}

func assertGuidedRetryMessages(t *testing.T, attempt0, attempt1 []CompletionMessage, wantSubstrings, forbidSubstrings []string) {
	t.Helper()
	if len(attempt0) != 2 || len(attempt1) != 2 {
		t.Fatalf("message counts = (%d, %d), want (2, 2)", len(attempt0), len(attempt1))
	}
	if attempt0[0].Role != "system" || attempt1[0].Role != "system" || attempt0[1].Role != "user" || attempt1[1].Role != "user" {
		t.Fatalf("unexpected message roles: attempt0=%+v attempt1=%+v", attempt0, attempt1)
	}
	// Guardrail #1: user input MUST remain byte-for-byte unchanged.
	if attempt1[1].Content != attempt0[1].Content {
		t.Fatalf("user message mutated on retry!\nattempt0=%q\nattempt1=%q", attempt0[1].Content, attempt1[1].Content)
	}
	prefix := attempt0[0].Content + "\n"
	if !strings.HasPrefix(attempt1[0].Content, prefix) {
		t.Fatalf("retry system prompt did not append hint to original system prompt")
	}
	hint := strings.TrimPrefix(attempt1[0].Content, prefix)
	if hint == "" {
		t.Fatal("retry system hint is empty")
	}
	// Guardrail #2: dry imperative rule wording only — never narrative past-tense wording.
	for _, narrative := range []string{"上一次", "上次", "未通过校验", "校验失败"} {
		if strings.Contains(hint, narrative) {
			t.Errorf("system repair hint contains forbidden narrative %q: %q", narrative, hint)
		}
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(hint, want) {
			t.Errorf("system repair hint missing %q: %q", want, hint)
		}
	}
	for _, forbid := range forbidSubstrings {
		if strings.Contains(hint, forbid) {
			t.Errorf("system repair hint leaked forbidden text %q: %q", forbid, hint)
		}
	}
}

func TestExtractGuidedSystemPromptRepairRetryInProcess(t *testing.T) {
	const rawSecret = "SECRET_RAW_MODEL_OUTPUT_LEAK_999"
	cases := []struct {
		name             string
		firstResp        string
		firstErr         error
		wantSubstrings   []string
		forbidSubstrings []string
	}{
		{
			name: "type_mismatch on lessons[0].search_terms",
			firstErr: wrapBridgeDetailedErr(&detailedSchemaTestError{
				code: "pi_schema_failed", location: "lessons[0].search_terms",
				reason: "type_mismatch", expected: "array", rawLeak: rawSecret,
			}),
			wantSubstrings:   []string{"lessons[0].search_terms", "array"},
			forbidSubstrings: []string{rawSecret},
		},
		{
			name: "schema_mismatch enum on lessons[0].lesson_type",
			firstErr: &detailedSchemaTestError{
				code: "pi_schema_failed", location: "lessons[0].lesson_type",
				reason: "schema_mismatch", rawLeak: rawSecret,
			},
			wantSubstrings:   []string{"lessons[0].lesson_type", `"pitfall"`, `"convention"`, `"constraint"`, `"other"`},
			forbidSubstrings: []string{rawSecret},
		},
		{
			name: "schema_mismatch enum on lessons[0].source_phrases[0].role",
			firstErr: &detailedSchemaTestError{
				code: "pi_schema_failed", location: "lessons[0].source_phrases[0].role",
				reason: "schema_mismatch", rawLeak: rawSecret,
			},
			wantSubstrings:   []string{"lessons[0].source_phrases[0].role", `"user"`, `"assistant"`, `"tool"`},
			forbidSubstrings: []string{rawSecret},
		},
		{
			name:           "missing_required on lessons from decodeSessionOutput",
			firstResp:      `{"entities":[],"edges":[]}`,
			wantSubstrings: []string{"lessons", "array", "必填"},
		},
		{
			name:           "type_mismatch on lessons from decodeSessionOutput",
			firstResp:      `{"lessons":"oops","entities":[],"edges":[]}`,
			wantSubstrings: []string{"lessons", "array"},
		},
		{
			name: "additional_property on lessons[0]",
			firstErr: &detailedSchemaTestError{
				code: "pi_schema_failed", location: "lessons[0]",
				reason: "additional_property", rawLeak: rawSecret,
			},
			wantSubstrings:   []string{"lessons[0]", "未声明"},
			forbidSubstrings: []string{rawSecret},
		},
		{
			name: "invalid_json via bridge reason",
			firstErr: &detailedSchemaTestError{
				code: "pi_schema_failed", reason: "invalid_json", rawLeak: rawSecret,
			},
			wantSubstrings:   []string{"纯 JSON", "Markdown"},
			forbidSubstrings: []string{rawSecret},
		},
		{
			name:             "invalid_json from decodeSessionOutput fenced garbage",
			firstResp:        "```json\n" + rawSecret,
			wantSubstrings:   []string{"纯 JSON", "Markdown"},
			forbidSubstrings: []string{rawSecret},
		},
		{
			name: "untrusted location reason expected are scrubbed",
			firstErr: &detailedSchemaTestError{
				code: "pi_schema_failed", location: "lessons[0].undeclared_secret_key",
				reason: "injected_reason_token", expected: "EVIL_TYPE", rawLeak: rawSecret,
			},
			wantSubstrings:   []string{"JSON Schema"},
			forbidSubstrings: []string{"undeclared_secret_key", "injected_reason_token", "EVIL_TYPE", rawSecret},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			scope := engine.Scope{DatasetID: "d"}
			var seen [][]CompletionMessage
			e, _ := openV30Test(t, completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
				seen = append(seen, slices.Clone(req.Messages))
				if len(seen) == 1 {
					return tc.firstResp, tc.firstErr
				}
				return validSingleLessonJSON, nil
			}))
			entryID := seedSingleQASession(t, e, scope, "s-guided-"+tc.name)

			out, err := e.Extract(ctx, engine.ExtractRequest{
				Scope:            scope,
				Mode:             engine.ExtractModeSessions,
				SessionIDs:       []string{"s-guided-" + tc.name},
				ExpectedEntryIDs: []string{entryID},
				AttemptID:        "attempt-guided-" + tc.name,
			})
			must(t, err)
			if !out.OK || out.ModelCalls != 2 || len(seen) != 2 || out.Failure != nil {
				t.Fatalf("unexpected recovery: calls=%d out=%+v", len(seen), out)
			}
			assertGuidedRetryMessages(t, seen[0], seen[1], tc.wantSubstrings, tc.forbidSubstrings)
		})
	}
}

func TestExtractGuidedSystemPromptRepairRetryHTTPHeaders(t *testing.T) {
	cases := []struct {
		name           string
		location       string
		reason         string
		expected       string
		wantSubstrings []string
	}{
		{
			name:           "http header type_mismatch search_terms",
			location:       "lessons[0].search_terms",
			reason:         "type_mismatch",
			expected:       "array",
			wantSubstrings: []string{"lessons[0].search_terms", "array"},
		},
		{
			name:           "http header enum lesson_type without expected uses static schema",
			location:       "lessons[0].lesson_type",
			reason:         "schema_mismatch",
			wantSubstrings: []string{"lessons[0].lesson_type", `"pitfall"`, `"state"`, `"other"`},
		},
		{
			name:           "http header additional_property",
			location:       "lessons[0]",
			reason:         "additional_property",
			wantSubstrings: []string{"lessons[0]", "未声明"},
		},
		{
			name:           "http header invalid_json root",
			reason:         "invalid_json",
			wantSubstrings: []string{"纯 JSON", "Markdown"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			scope := engine.Scope{DatasetID: "d"}
			e, _ := openV30Test(t, nil)
			_, err := e.ApplyModel(ctx, engine.ApplyModelRequest{
				OperationID: "bridge-guided-op",
				GenerationConfig: map[string]any{
					"mode":     "agent_bridge",
					"endpoint": "http://127.0.0.1:18791/v1",
					"model":    "pi/deepseek-flash",
					"api_key":  "local",
				},
				OutputLanguage: "zh-CN",
			})
			must(t, err)

			var seen [][]CompletionMessage
			e.httpCompleter.Client = &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				var payload struct {
					Messages []CompletionMessage `json:"messages"`
				}
				if err := json.Unmarshal(body, &payload); err != nil {
					return nil, err
				}
				seen = append(seen, payload.Messages)
				if len(seen) == 1 {
					res := &http.Response{
						StatusCode: http.StatusBadGateway,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"pi_schema_failed"}}`)),
					}
					if tc.location != "" {
						res.Header.Set("X-Memlane-Output-Schema-Location", tc.location)
					}
					if tc.reason != "" {
						res.Header.Set("X-Memlane-Output-Schema-Reason", tc.reason)
					}
					if tc.expected != "" {
						res.Header.Set("X-Memlane-Output-Schema-Expected", tc.expected)
					}
					return res, nil
				}
				reply, _ := json.Marshal(map[string]any{
					"id":      "ok-1",
					"model":   "pi/deepseek-flash",
					"choices": []map[string]any{{"finish_reason": "stop", "message": map[string]any{"content": validSingleLessonJSON}}},
				})
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(string(reply))),
				}, nil
			})}

			entryID := seedSingleQASession(t, e, scope, "s-http-guided-"+tc.name)
			out, err := e.Extract(ctx, engine.ExtractRequest{
				Scope:            scope,
				Mode:             engine.ExtractModeSessions,
				SessionIDs:       []string{"s-http-guided-" + tc.name},
				ExpectedEntryIDs: []string{entryID},
				AttemptID:        "attempt-http-guided-" + tc.name,
			})
			must(t, err)
			if !out.OK || out.ModelCalls != 2 || len(seen) != 2 || out.Failure != nil {
				t.Fatalf("http guided recovery: calls=%d out=%+v", len(seen), out)
			}
			assertGuidedRetryMessages(t, seen[0], seen[1], tc.wantSubstrings, nil)
		})
	}
}

func TestDecodeStructuredGuidedRepairReasons(t *testing.T) {
	t.Run("document graph type_mismatch missing_required additional_property", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			raw         string
			wantField   string
			wantReason  string
			wantExpect  string
			wantHintSub []string
		}{
			{
				name:        "invalid_json",
				raw:         "not json",
				wantReason:  "invalid_json",
				wantHintSub: []string{"纯 JSON", "Markdown"},
			},
			{
				name:        "missing_required lessons",
				raw:         `{}`,
				wantField:   "lessons",
				wantReason:  "missing_required",
				wantExpect:  "array",
				wantHintSub: []string{"lessons", "array", "必填"},
			},
			{
				name:        "type_mismatch lessons[0].title",
				raw:         `{"lessons":[{"title":123}]}`,
				wantField:   "lessons[0].title",
				wantReason:  "type_mismatch",
				wantExpect:  "string",
				wantHintSub: []string{"lessons[0].title", "string"},
			},
			{
				name:        "missing_required lessons[0].why_learned",
				raw:         `{"lessons":[{"title":"WAL","statement":"Use WAL.","lesson_type":"convention","source_indices":[1]}]}`,
				wantField:   "lessons[0].why_learned",
				wantReason:  "missing_required",
				wantExpect:  "string",
				wantHintSub: []string{"lessons[0].why_learned", "string", "必填"},
			},
			{
				name:        "additional_property on lesson",
				raw:         `{"lessons":[{"title":"WAL","statement":"Use WAL.","why_learned":"QA","lesson_type":"convention","source_indices":[1],"extra":"bad"}]}`,
				wantField:   "lessons[0]",
				wantReason:  "additional_property",
				wantHintSub: []string{"lessons[0]", "未声明"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var out distillOutput
				err := decodeStructured(tc.raw, CodingDistillSchema, &out)
				if err == nil {
					t.Fatal("expected error")
				}
				var detail *outputDiagnosticError
				if !errors.As(err, &detail) {
					t.Fatalf("expected *outputDiagnosticError, got %T", err)
				}
				if detail.diagnostic.Field != tc.wantField || detail.schemaReason != tc.wantReason || detail.schemaExpected != tc.wantExpect {
					t.Fatalf("detail = (field=%q reason=%q expected=%q), want (%q, %q, %q)",
						detail.diagnostic.Field, detail.schemaReason, detail.schemaExpected, tc.wantField, tc.wantReason, tc.wantExpect)
				}
				hint := schemaRepairHint(CodingDistillSchema, err)
				for _, sub := range tc.wantHintSub {
					if !strings.Contains(hint, sub) {
						t.Errorf("hint %q missing %q", hint, sub)
					}
				}
			})
		}
	})

	t.Run("adjudication enum mismatch surfaces allowed action literals", func(t *testing.T) {
		var out adjudicationOutput
		err := decodeStructured(`{"decisions":[{"draft_index":0,"action":"delete_all","reuse_state_key":"","supersede_ids":[]}]}`, LessonAdjudicationSchema, &out)
		if err == nil {
			t.Fatal("expected error")
		}
		var detail *outputDiagnosticError
		if !errors.As(err, &detail) {
			t.Fatalf("expected *outputDiagnosticError, got %T", err)
		}
		if detail.diagnostic.Field != "decisions[0].action" || detail.schemaReason != "schema_mismatch" {
			t.Fatalf("detail = (field=%q reason=%q), want (decisions[0].action, schema_mismatch)", detail.diagnostic.Field, detail.schemaReason)
		}
		hint := schemaRepairHint(LessonAdjudicationSchema, err)
		for _, sub := range []string{"decisions[0].action", `"keep"`, `"drop_duplicate"`, `"supersede"`} {
			if !strings.Contains(hint, sub) {
				t.Errorf("adjudication hint %q missing %q", hint, sub)
			}
		}
		if strings.Contains(hint, "delete_all") {
			t.Errorf("adjudication hint leaked raw model value: %q", hint)
		}
	})
}

func TestAnthropicOutputSchemaEnforcesEnum(t *testing.T) {
	schema := strictSessionSchema(CodingDistillSchema)
	valid := `{"lessons":[{"title":"WAL","statement":"Use WAL.","why_learned":"QA","lesson_type":"convention","state_key":"","source_indices":[1],"search_terms":["wal"],"source_phrases":[{"source_index":1,"role":"user","phrase":"WAL"}]}]}`
	if !llm.ValidateJSONSchema(schema, valid) {
		t.Fatal("ValidateJSONSchema rejected valid enum values")
	}

	badLessonType := strings.Replace(valid, `"convention"`, `"architecture_rule"`, 1)
	if llm.ValidateJSONSchema(schema, badLessonType) {
		t.Fatal("ValidateJSONSchema accepted invalid lesson_type enum")
	}

	badRole := strings.Replace(valid, `"role":"user"`, `"role":"engineer"`, 1)
	if llm.ValidateJSONSchema(schema, badRole) {
		t.Fatal("ValidateJSONSchema accepted invalid source_phrases.role enum")
	}
}
