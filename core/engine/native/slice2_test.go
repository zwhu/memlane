package native

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/zwhu/memlane/core/engine"
)

type completionFunc func(context.Context, CompletionRequest) (string, error)

func (f completionFunc) Complete(ctx context.Context, req CompletionRequest) (CompletionResponse, error) {
	content, err := f(ctx, req)
	return CompletionResponse{Content: content}, err
}
func (f completionFunc) Probe(context.Context, engine.ProbeRequest) (engine.ProbeResult, error) {
	return engine.ProbeResult{Status: "passed"}, nil
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestComputeModelDigestPythonParity(t *testing.T) {
	for _, tc := range []struct {
		value float64
		want  string
	}{
		{0, "4ebf44294c900d15db7e96aedde85cdc35e96a344df3a2ecff81fda0647fd1d8"},
		{1, "711e8cfbbe45a3acb5726dc1a2c7aa6791ae350c6e6ef0f606581fc621a36fee"},
		{0.00001, "0e02969038a271711bd47ccde68adda64de7cf1f67afc9ed26bcd1e9058b8a86"},
		{0.0001, "474d62f3d15883ca3509bd6bd901075acaed2d925fa36a1284559d1b3aa3232b"},
	} {
		got, err := ComputeModelDigest(map[string]any{"mode": "provider", "model": "gpt-5", "temperature": tc.value})
		must(t, err)
		if got != tc.want {
			t.Errorf("%v: %s", tc.value, got)
		}
	}
	got, err := ComputeModelDigest(map[string]any{"mode": "provider", "model": "m\u2028\u2029x", "ollama_schema_evidence": map[string]string{"status": "verified", "contract": "ollama-native-nonce-v1"}})
	must(t, err)
	if got != "fe5c73a360fdff7ac6c92fedac2f6db693d1f4dd18f32ddb655018f4c319d565" {
		t.Fatal(got)
	}
	got, err = ComputeModelDigest(map[string]any{"typed": []int{4, 5}, "raw": json.Number("1.0")})
	must(t, err)
	if got != contentHash(`{"raw":1.0,"typed":[4,5]}`) {
		t.Fatal(got)
	}
}

func TestTurnsAndTracePhases(t *testing.T) {
	qa := func(id, second string) RawEntryRow {
		return RawEntryRow{ID: id, Kind: RawEntryKindQA, Payload: map[string]any{"time": "2026-12-01T00:00:" + second + "Z", "question": id, "answer": "response"}}
	}
	trace := func(id, second, command string) RawEntryRow {
		return RawEntryRow{ID: id, Kind: RawEntryKindTrace, Payload: map[string]any{"time": "2026-12-01T00:00:" + second + "Z", "origin_function": "Bash", "method_params": map[string]any{"command": command}}}
	}
	first, second := qa("q1", "10"), qa("q2", "20")
	second.Payload["prompt_time"] = "2026-12-01T00:00:14Z"
	turns := BuildTurns([]RawEntryRow{second, trace("t2", "15", "go test ./..."), trace("t1", "12", "rg file"), first})
	if len(turns) != 2 || turns[0].QAEntryID != "q1" || turns[0].Traces[0].ID != "t1" || turns[1].Traces[0].ID != "t2" {
		t.Fatalf("%+v", turns)
	}
	windows, deferred := PackBudgetWindows(turns, []string{"t1", "t2"}, 0)
	if len(windows) != 1 || len(deferred) != 0 ||
		!strings.Contains(windows[0].LeadInContext, "[Context for Turn 1 — read-only, do not cite]\nUser: q1\nAssistant: response\n") ||
		!strings.Contains(windows[0].LeadInContext, "[Context for Turn 2 — read-only, do not cite]\nUser: q2\nAssistant: response\n") ||
		!strings.Contains(windows[0].FormattedText, "[Turn 2]\n") || strings.Contains(windows[0].FormattedText, "User: q2") ||
		strings.Contains(windows[0].FormattedText, "[entry_id=q2]") || !slices.Equal(windows[0].ClaimedEntryIDs, []string{"t1", "t2"}) {
		t.Fatalf("%+v %v", windows, deferred)
	}
	windows, _ = PackBudgetWindows(BuildTurns([]RawEntryRow{first}), []string{"q1"}, 0)
	if len(windows) != 1 || !strings.Contains(windows[0].FormattedText, "[#1]") {
		t.Fatal(windows)
	}
	for _, tc := range []struct {
		command string
		phase   TracePhase
	}{
		{"rg 'a; rm file' | head -20", PhaseExplore},
		{"cat <<'EOF'\nrm file\nEOF\ngo test ./...", PhaseVerify},
		{"env GOFLAGS=-v timeout 10 bash -lc 'git -C project status && go vet ./...'", PhaseVerify},
		{"cat <<EOF > file\nhello\nEOF\nls", PhaseChange},
		{"python3 - <<'PY'\nfrom pathlib import Path\nPath('file').write_text('new')\nPY", PhaseChange},
		{"python3 -c 'import json; print(json.loads(1))'", PhaseExplore},
		{"python3 -c 'import numpy'", PhaseVerify},
		{"./scripts/test-catalog", PhaseVerify},
		{"mkdir /tmp/scratch; echo hi >/dev/null", ""},
		{"git status; git add file", PhaseChange},
		{"gofmt -w file.go", PhaseChange},
	} {
		if got := ClassifyTracePhase(trace("t", "00", tc.command)); got != tc.phase {
			t.Errorf("%q: %s want %s", tc.command, got, tc.phase)
		}
	}
	var many []RawEntryRow
	var ids []string
	for i := 0; i < MaxEntriesPerWindow*maxWindowsPerRun+1; i++ {
		id := fmt.Sprintf("trace-%04d", i)
		many = append(many, trace(id, "12", "cat "+strings.Repeat("路径", 260)))
		ids = append(ids, id)
	}
	turns = BuildTurns(append([]RawEntryRow{first}, many...))
	windows, deferred = PackBudgetWindows(turns, ids, maxWindowsPerRun)
	var all []string
	for i, w := range windows {
		if w.WindowIndex != i || len(w.ClaimedEntryIDs) > MaxEntriesPerWindow || utf8.RuneCountInString(w.FormattedText+w.LeadInContext) > DefaultWindowMaxChars {
			t.Fatal(i, w.ClaimedEntryIDs)
		}
		all = append(all, w.ClaimedEntryIDs...)
	}
	all = append(all, deferred...)
	if len(windows) != maxWindowsPerRun || !slices.Equal(all, ids) || len(deferred) == 0 {
		t.Fatal(len(windows), len(all), len(deferred))
	}
	if summary := SummarizeTraces(many[:1]); !strings.Contains(summary, "[entry_id=trace-0000]") || utf8.RuneCountInString(summary) > 460 {
		t.Fatal(summary)
	}
}

func TestPackBudgetWindowsExactFinalRepresentation(t *testing.T) {
	turns := []Turn{
		{Request: strings.Repeat("先", MaxLeadInRunes)},
		{QAEntryID: "first", Request: strings.Repeat("问", MaxQAQuestionRunes), FinalAnswer: strings.Repeat("答", MaxQAAnswerRunes)},
		{QAEntryID: "second", Request: strings.Repeat("问", MaxQAQuestionRunes), FinalAnswer: strings.Repeat("答", MaxQAAnswerRunes)},
		{QAEntryID: "third", FinalAnswer: "答"},
	}
	ids := []string{"first", "second", "third"}
	windows, _ := PackBudgetWindows(turns, ids, 0)
	if len(windows) != 1 || utf8.RuneCountInString(windows[0].LeadInContext) != MaxLeadInRunes ||
		len(windows[0].ReadOnlyQATexts) != 1 || !strings.Contains(windows[0].LeadInContext, "User: "+windows[0].ReadOnlyQATexts[0]) {
		t.Fatal(len(windows))
	}
	spare := DefaultWindowMaxChars - utf8.RuneCountInString(windows[0].FormattedText+windows[0].LeadInContext)
	turns[3].FinalAnswer += strings.Repeat("答", spare)
	windows, _ = PackBudgetWindows(turns, ids, 0)
	if len(windows) != 1 || utf8.RuneCountInString(windows[0].FormattedText+windows[0].LeadInContext) != DefaultWindowMaxChars {
		t.Fatal("exact fit must stay in one window", len(windows))
	}
	turns[3].FinalAnswer += "答"
	windows, _ = PackBudgetWindows(turns, ids, 0)
	if len(windows) != 2 || !slices.Equal(windows[0].ClaimedEntryIDs, ids[:2]) ||
		!slices.Equal(windows[1].ClaimedEntryIDs, ids[2:]) || !strings.HasPrefix(windows[1].FormattedText, "[Turn 1]\n") {
		t.Fatal("one rune over must flush", len(windows))
	}
}

func TestPackBudgetWindowsContinuationAndClaimedQuery(t *testing.T) {
	turns := []Turn{
		{Request: "older context"},
		{QAEntryID: "qa", Request: "first question", FinalAnswer: "first answer", Feedback: "background feedback", ContextDate: "2026-12-03"},
		{QAEntryID: "next", Request: "next question", FinalAnswer: "next answer", ContextDate: "2026-12-02"},
	}
	ids := []string{"qa", "qa"}
	for i := range MaxEntriesPerWindow {
		id := fmt.Sprintf("trace-%d", i)
		ids = append(ids, id, id)
		turns[1].Traces = append(turns[1].Traces, RawEntryRow{
			ID: id, Kind: RawEntryKindTrace, Payload: map[string]any{"tool_name": "shell", "command": "go test ./..."},
		})
	}
	ids = append(ids, "next")
	windows, deferred := PackBudgetWindows(turns, ids, 0)
	if len(windows) != 2 || len(windows[0].ClaimedEntryIDs) != MaxEntriesPerWindow || len(deferred) != 0 {
		t.Fatal(len(windows), deferred)
	}
	if w := windows[0]; !strings.Contains(w.FormattedText, "[#1] [role=user] User: first question\n") ||
		!strings.Contains(w.FormattedText, "[#1] [role=assistant] Assistant: first answer\n") ||
		!strings.Contains(w.LeadInContext, "Feedback (read-only context): background feedback") ||
		!slices.Equal(w.ReadOnlyQATexts, []string{"older context"}) {
		t.Fatal(w)
	}
	w := windows[1]
	if w.WindowIndex != 1 || !slices.Equal(w.ClaimedEntryIDs, []string{"trace-39", "next"}) ||
		w.SessionDate != "2026-12-03" || !strings.HasPrefix(w.FormattedText, "[Turn 1 (continued)]\n[Phase: ") ||
		!strings.Contains(w.FormattedText, "[Turn 2]\n[#2] [role=user] User: next question\n") ||
		strings.Contains(w.FormattedText, "first question") ||
		!strings.HasPrefix(w.LeadInContext, "[Context for Turn 1 — read-only, do not cite]\n") ||
		!slices.Equal(w.ReadOnlyQATexts, []string{"first question", "first answer"}) ||
		w.QueryText != "shell\ngo test ./...\nnext question\nnext answer" {
		t.Fatal(w)
	}
	windows, _ = PackBudgetWindows([]Turn{{Traces: turns[1].Traces[:1]}}, []string{"trace-0"}, 0)
	if w := windows[0]; w.LeadInContext != "" || len(w.ReadOnlyQATexts) != 0 ||
		strings.Contains(w.FormattedText, "User:") || strings.Contains(w.FormattedText, "Assistant:") {
		t.Fatal(w)
	}
}

func TestPackBudgetWindowsLeadInClipping(t *testing.T) {
	var turns []Turn
	var ids []string
	for i := range MaxEntriesPerWindow {
		id := fmt.Sprintf("trace-%d", i)
		ids = append(ids, id)
		turns = append(turns, Turn{Request: "问", Traces: []RawEntryRow{{ID: id}}})
	}
	windows, _ := PackBudgetWindows(turns, ids, 0)
	var claimed []string
	for _, w := range windows {
		claimed = append(claimed, w.ClaimedEntryIDs...)
		if len(w.ReadOnlyQATexts) != len(w.ClaimedEntryIDs) || utf8.RuneCountInString(w.LeadInContext) > MaxLeadInRunes {
			t.Fatal(w)
		}
	}
	if !slices.Equal(claimed, ids) {
		t.Fatal(claimed)
	}

	turn := Turn{Request: strings.Repeat("问", MaxLeadInRunes), Traces: []RawEntryRow{{ID: "trace"}}}
	windows, _ = PackBudgetWindows([]Turn{turn}, []string{"trace"}, 0)
	turn.Traces[0].ID += strings.Repeat("字", DefaultWindowMaxChars)
	largeID, _ := PackBudgetWindows([]Turn{turn}, []string{turn.Traces[0].ID}, 0)
	if len(largeID) != 1 || largeID[0].FormattedText != windows[0].FormattedText ||
		largeID[0].LeadInContext != windows[0].LeadInContext ||
		utf8.RuneCountInString(largeID[0].LeadInContext) != MaxLeadInRunes ||
		len(largeID[0].ReadOnlyQATexts) != 1 {
		t.Fatal("entry ID changed projection or clipping")
	}
}

const emptyDistillation = `{"lessons":[],"entities":[],"edges":[]}`
const testEntities = `[{"name":"Store","entity_type":"component","summary":"","aliases":[]},{"name":"SQLite","entity_type":"technology","summary":"","aliases":[]}]`

func lessonJSON(id, kind, key, statement string) string {
	return fmt.Sprintf(`{"title":"Storage rule","statement":%q,"why_learned":"Confirmed","lesson_type":%q,"state_key":%q,"source_entry_ids":[%q],"source_phrases":[]}`, statement, kind, key, id)
}
func graphJSON(index string) string {
	return fmt.Sprintf(`"entities":%s,"edges":[{%s"src_name":"Store","src_type":"component","dst_name":"SQLite","dst_type":"technology","rel":"uses","fact_text":"Store uses SQLite."}]`, testEntities, index)
}
func qaCapture(t *testing.T, e *Engine, session, date string) string {
	t.Helper()
	item, err := e.Ingest(t.Context(), engine.IngestRequest{
		Scope: engine.Scope{DatasetID: "ds"}, Kind: engine.IngestKindCaptureQA,
		Content:    map[string]any{"qa_id": "qa", "question": "How does Store use SQLite?", "answer": "SQLite WAL."},
		SourceMeta: engine.SourceMeta{SessionID: session, ContextDate: date},
	})
	must(t, err)
	return item.EntryID
}
func extractionRequest(attempt string, ids ...string) engine.ExtractRequest {
	return engine.ExtractRequest{Scope: engine.Scope{DatasetID: "ds"}, Mode: engine.ExtractModeSessions, AttemptID: attempt, ExpectedEntryIDs: ids}
}
func openSlice2(t *testing.T, cfg Config) *Engine {
	t.Helper()
	e, err := Open(t.Context(), cfg)
	must(t, err)
	t.Cleanup(func() { must(t, e.Close()) })
	return e
}
func outcome(t *testing.T, e *Engine, id string) string {
	t.Helper()
	var s string
	must(t, e.store.Reader().QueryRow("SELECT distill_state FROM raw_entries WHERE id=?", id).Scan(&s))
	return s
}
func within[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for test signal")
	}
	var zero T
	return zero
}
func TestExtractCommitReplayAndLiveArrival(t *testing.T) {
	cfg := Config{StorePath: t.TempDir()}
	var calls atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	var id string
	cfg.Completer = completionFunc(func(ctx context.Context, r CompletionRequest) (string, error) {
		calls.Add(1)
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		return fmt.Sprintf(`{"lessons":[%s],%s}`, lessonJSON(id, "convention", "", "UseSQLiteWAL"), graphJSON(`"lesson_index":0,`)), nil
	})
	e := openSlice2(t, cfg)
	id = qaCapture(t, e, "s", "2026-12-01")
	empty := qaCapture(t, e, "s", "2026-12-01")
	req := extractionRequest("original", id, empty)
	type response struct {
		result engine.ExtractResult
		err    error
	}
	finished := make(chan response, 1)
	go func() { result, err := e.Extract(t.Context(), req); finished <- response{result, err} }()
	within(t, started)
	pending := qaCapture(t, e, "s", "2026-12-01")
	close(release)
	reply := within(t, finished)
	must(t, reply.err)
	if !reply.result.OK || len(reply.result.TouchedDocIDs) != 1 || outcome(t, e, id) != "accepted" || outcome(t, e, empty) != "reviewed_empty" || outcome(t, e, pending) != "pending" {
		t.Fatalf("%+v", reply)
	}
	must(t, e.Close())
	reopened := openSlice2(t, cfg)
	covered, err := reopened.ConfirmSessionEntryCoverage(t.Context(), extractionRequest("", id, empty, pending))
	must(t, err)
	if len(covered) != 2 || !slices.Equal(covered, reply.result.CoveredEntryIDs) {
		t.Fatal(covered)
	}
	replay, err := reopened.Extract(t.Context(), req)
	must(t, err)
	if replay.PipelineRunID != reply.result.PipelineRunID || !slices.Equal(replay.CoveredEntryIDs, covered) || calls.Load() != 1 {
		t.Fatalf("%+v calls=%d", replay, calls.Load())
	}
	req.ExpectedEntryIDs = []string{id}
	_, err = reopened.Extract(t.Context(), req)
	expectError(t, err, engine.ErrConflict)
	runs, err := reopened.ListPipelineRuns(t.Context(), engine.PipelineRunsQuery{DatasetID: "ds"})
	must(t, err)
	if len(runs) != 1 || runs[0].PipelineRunID != replay.PipelineRunID || runs[0].Kind != "sessions" || runs[0].Status != "committed" || runs[0].Outcome != "committed" {
		t.Fatal(runs)
	}
	_, err = reopened.ProjectCodeActivity(t.Context(), "ds")
	expectError(t, err, engine.ErrUnsupportedCapability)
	_, err = reopened.ProjectCodeActivity(t.Context(), "missing-dataset")
	expectError(t, err, engine.ErrUnsupportedCapability)
	_, err = reopened.Extract(t.Context(), engine.ExtractRequest{Mode: engine.ExtractModeToolGraph})
	expectError(t, err, engine.ErrInvalidArgument)
	if _, ok := engine.AsToolGraphPreviewer(reopened); !ok {
		t.Fatal("tool graph preview unavailable")
	}
	if _, ok := any(reopened).(engine.ToolGraphBatchEngine); !ok {
		t.Fatal("tool graph batch unavailable")
	}
}

func TestExtractFallbackClosureAndOutcomes(t *testing.T) {
	var id string
	var mu sync.Mutex
	var schemas []string
	resetSchemas := func() {
		mu.Lock()
		defer mu.Unlock()
		schemas = nil
	}
	readSchemas := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(schemas)
	}
	fail := false
	var rejection error
	cfg := Config{StorePath: t.TempDir(), Completer: completionFunc(func(_ context.Context, r CompletionRequest) (string, error) {
		if r.SchemaName == "ConflictReview" {
			return `{"reviewed":[],"supersessions":[]}`, nil
		}
		mu.Lock()
		schemas = append(schemas, r.SchemaName)
		mu.Unlock()
		switch r.SchemaName {
		case "CodingDistillAndGraph":
			if rejection != nil {
				return "", rejection
			}
			return fmt.Sprintf(`{"lessons":[%s],"entities":[],"edges":[]}`, lessonJSON("foreign", "state", "key", "invalid")), nil
		case "CodingDistillOnly":
			return fmt.Sprintf(`{"lessons":[%s]}`, lessonJSON(id, "state", "key", "valid")), nil
		case "GraphExtraction":
			graph := graphJSON(`"lesson_index":0,`)
			if fail {
				graph = strings.Replace(graph, `"dst_name":"SQLite"`, `"dst_name":"absent"`, 1)
			}
			return "{" + graph + "}", nil
		default:
			return "", errors.New("unexpected schema")
		}
	})}
	ctx := t.Context()
	e := openSlice2(t, cfg)
	id = qaCapture(t, e, "s", "")
	reply, err := e.Extract(ctx, extractionRequest("semantic", id))
	var schema *schemaError
	if !errors.As(err, &schema) || schema.code != "evidence_rejected" || reply.OK ||
		outcome(t, e, id) != "pending" || !slices.Equal(readSchemas(), []string{"CodingDistillAndGraph", "CodingDistillAndGraph"}) {
		t.Fatal(reply, err, readSchemas())
	}

	resetSchemas()
	rejection = &engine.EngineError{Code: "codex_schema_unsupported"}
	good, err := e.Extract(ctx, extractionRequest("fallback", id))
	must(t, err)
	allSchemas := []string{"CodingDistillAndGraph", "CodingDistillOnly", "GraphExtraction"}
	if !good.OK || len(good.TouchedDocIDs) != 1 || !slices.Equal(readSchemas(), allSchemas) {
		t.Fatal(good, readSchemas())
	}
	var count int
	must(t, e.store.Reader().QueryRow("SELECT count(*) FROM documents WHERE kind='memory'").Scan(&count))
	if count != 1 {
		t.Fatalf("memory documents = %d", count)
	}
	must(t, e.store.Reader().QueryRow("SELECT count(*) FROM edge_sources WHERE document_id=?", good.TouchedDocIDs[0]).Scan(&count))
	if count != 1 {
		t.Fatalf("graph sources = %d", count)
	}
	runs, err := e.ListPipelineRuns(ctx, engine.PipelineRunsQuery{DatasetID: "ds"})
	must(t, err)
	if len(runs) != 2 {
		t.Fatal(runs)
	}
	for _, run := range runs {
		if strings.HasPrefix(run.ID, splitSchemaAttemptPrefix) {
			t.Fatal(run)
		}
	}

	must(t, e.Close())
	cfg.StorePath = t.TempDir()
	openRetryEngine := func() *Engine {
		e := openSlice2(t, cfg)
		_, err := e.ApplyModel(ctx, engine.ApplyModelRequest{
			OperationID: "retry-model", GenerationConfig: map[string]any{"mode": "agent_bridge", "model": "retry-model"},
		})
		must(t, err)
		return e
	}
	e = openRetryEngine()
	id = qaCapture(t, e, "retry", "")
	rejection = &schemaError{"completion_schema_unsupported"}
	fail = true
	resetSchemas()
	req := extractionRequest("same-retry-id", id)
	reply, err = e.Extract(ctx, req)
	must(t, err)
	if !reply.OK || len(reply.TouchedDocIDs) != 1 || !slices.Equal(readSchemas(), allSchemas) {
		t.Fatal(reply, readSchemas())
	}
	must(t, e.store.Reader().QueryRow("SELECT count(*) FROM edge_sources WHERE document_id=?", reply.TouchedDocIDs[0]).Scan(&count))
	if count != 0 {
		t.Fatalf("invalid graph published %d edge sources", count)
	}

	fail = false
	for _, attempt := range []string{"after-first-restart", "after-second-restart"} {
		must(t, e.Close())
		e = openRetryEngine()
		if attempt != req.AttemptID {
			req = extractionRequest(attempt, qaCapture(t, e, "another-session", ""))
			id = req.ExpectedEntryIDs[0]
		}
		resetSchemas()
		good, err = e.Extract(ctx, req)
		must(t, err)
		must(t, e.store.Reader().QueryRow("SELECT llm_calls FROM extract_attempts WHERE attempt_id=?", attempt).Scan(&count))
		if !good.OK || count != 2 || !slices.Equal(readSchemas(), allSchemas[1:]) {
			t.Fatal(attempt, good, count, readSchemas())
		}
	}
}

func TestExtractOverflowAndTraceOnlyContext(t *testing.T) {
	var calls int
	e := openSlice2(t, Config{StorePath: t.TempDir(), Completer: completionFunc(func(_ context.Context, r CompletionRequest) (string, error) {
		calls++
		if !strings.Contains(r.Messages[1].Content, "User: How does Store use SQLite?") || !strings.Contains(r.Messages[1].Content, "[#1]") {
			t.Error("expected QA context and tagged traces")
		}
		return emptyDistillation, nil
	})})
	qa := qaCapture(t, e, "s", "")
	var ids []string
	for i := 0; i < maxWindowsPerRun*MaxEntriesPerWindow+1; i++ {
		ids = append(ids, capture(t, e, "ds", "", "s", engine.IngestKindCaptureTrace, map[string]any{"origin_function": "Read", "method_params": map[string]any{"path": "file.go"}}).EntryID)
	}
	result, err := e.Extract(t.Context(), extractionRequest("overflow", ids...))
	must(t, err)
	if len(result.CoveredEntryIDs) != len(ids) || calls != maxWindowsPerRun+1 || outcome(t, e, qa) != "pending" {
		t.Fatal(len(result.CoveredEntryIDs), calls)
	}
	var deferred int
	must(t, e.store.Reader().QueryRow(`SELECT count(*) FROM extract_attempt_entries WHERE attempt_id='overflow' AND outcome='deferred_overflow'`).Scan(&deferred))
	if deferred != 0 {
		t.Fatal(deferred)
	}
}

func TestExtractMemoryRefreshAndDocumentProvenance(t *testing.T) {
	var id, kind, statement string
	e := openSlice2(t, Config{StorePath: t.TempDir(), Completer: completionFunc(func(_ context.Context, r CompletionRequest) (string, error) {
		if r.SchemaName == "GraphExtraction" {
			return "{" + graphJSON("") + "}", nil
		}
		return fmt.Sprintf(`{"lessons":[%s],%s}`, lessonJSON(id, kind, "key-"+kind, statement), graphJSON(`"lesson_index":0,`)), nil
	})})
	extract := func(typ, date, text string) string {
		t.Helper()
		id, kind, statement = qaCapture(t, e, "s", date), typ, text
		result, err := e.Extract(t.Context(), extractionRequest(id, id))
		must(t, err)
		if len(result.TouchedDocIDs) != 1 {
			t.Fatal(result)
		}
		return result.TouchedDocIDs[0]
	}
	for _, typ := range []string{"state", "pitfall", "convention", "constraint", "location", "change"} {
		first := extract(typ, "2026-12-01", "old"+typ+" Store SQLite")
		var chunk int64
		must(t, e.store.Reader().QueryRow("SELECT id FROM chunks WHERE document_id=?", first).Scan(&chunk))
		second := extract(typ, "2026-12-02", "new"+typ+" Store SQLite")
		replaced := typ == "state" || typ == "pitfall"
		var successor sql.NullString
		must(t, e.store.Reader().QueryRow("SELECT superseded_by_doc FROM documents WHERE id=?", first).Scan(&successor))
		if successor.Valid != replaced || replaced && successor.String != second {
			t.Fatalf("%s replacement: %+v", typ, successor)
		}
		var hits, sources int
		must(t, e.store.Reader().QueryRow("SELECT count(*) FROM chunks_fts WHERE chunks_fts MATCH ? AND rowid=?", "old"+typ, chunk).Scan(&hits))
		must(t, e.store.Reader().QueryRow("SELECT count(*) FROM edge_sources WHERE document_id=?", first).Scan(&sources))
		if (hits == 0) != replaced || (sources == 0) != replaced {
			t.Fatal(typ, hits, sources)
		}
		if replaced {
			older := extract(typ, "2026-11-01", "late old "+typ)
			must(t, e.store.Reader().QueryRow("SELECT superseded_by_doc FROM documents WHERE id=?", older).Scan(&successor))
			if successor.String != second {
				t.Fatal(typ, successor)
			}
		}
	}
	source := ingestDoc(t, e, "ds", "Store uses SQLite, unchanged body.", nil)
	req := engine.ExtractRequest{Scope: engine.Scope{DatasetID: "ds"}, Mode: engine.ExtractModeDocuments, DocIDs: []string{source.DocumentID}, AttemptID: "documents"}
	result, err := e.Extract(t.Context(), req)
	must(t, err)
	if !slices.Equal(result.TouchedDocIDs, req.DocIDs) {
		t.Fatal(result)
	}
	var body, state, hash string
	must(t, e.store.Reader().QueryRow("SELECT content,extract_state,content_hash FROM documents WHERE id=?", source.DocumentID).Scan(&body, &state, &hash))
	if body != "Store uses SQLite, unchanged body." || state != "extracted" || hash != source.ContentHash {
		t.Fatal(body, state, hash)
	}
	var provenance int
	must(t, e.store.Reader().QueryRow("SELECT count(*) FROM edge_sources WHERE dataset_id='ds' AND document_id=? AND content_hash=?", source.DocumentID, hash).Scan(&provenance))
	if provenance != 1 {
		t.Fatal(provenance)
	}
}

func TestModelDrainAndRestart(t *testing.T) {
	arrived, release := make(chan struct{}), make(chan struct{})
	cfg := Config{StorePath: t.TempDir(), Completer: completionFunc(func(ctx context.Context, _ CompletionRequest) (string, error) {
		close(arrived)
		select {
		case <-release:
			return emptyDistillation, nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	})}
	e := openSlice2(t, cfg)
	id := qaCapture(t, e, "s", "")
	initial := engine.ApplyModelRequest{OperationID: "initial", GenerationConfig: map[string]any{"mode": "agent_bridge", "model": "before"}, OutputLanguage: "en"}
	before, err := e.ApplyModel(t.Context(), initial)
	must(t, err)
	extracted := make(chan error, 1)
	go func() { _, err := e.Extract(t.Context(), extractionRequest("finished", id)); extracted <- err }()
	within(t, arrived)
	next := engine.ApplyModelRequest{OperationID: "next", GenerationConfig: map[string]any{"mode": "agent_bridge", "model": "after"}, OutputLanguage: "fr"}
	applied := make(chan error, 1)
	go func() { _, err := e.ApplyModel(t.Context(), next); applied <- err }()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		r, _, err := e.GetHandoff(t.Context(), next.OperationID)
		must(t, err)
		if r.Status == HandoffApplying {
			break
		}
		select {
		case err := <-applied:
			t.Fatalf("apply returned before drain: %v", err)
		case <-deadline.C:
			t.Fatal("handoff did not enter applying")
		case <-time.After(time.Millisecond):
		}
	}
	status, err := e.ModelStatus(t.Context())
	must(t, err)
	if status.ActiveTasks != 1 || status.ModelDigest != before.ModelDigest {
		t.Fatal(status)
	}
	_, err = e.Extract(t.Context(), extractionRequest("blocked", id))
	assertEngineCode(t, err, "generation_handoff_in_progress")
	_, err = e.ApplyModel(t.Context(), initial)
	assertEngineCode(t, err, "generation_handoff_busy")
	ingestDoc(t, e, "ds", "Search remains available", nil)
	search(t, e, engine.SearchModeChunks, "remains", []engine.Scope{{DatasetID: "ds"}}, engine.SearchFilters{})
	close(release)
	must(t, within(t, extracted))
	must(t, within(t, applied))
	execSQL(t, e, `INSERT INTO model_handoffs(operation_id,config_digest,status,started_at) VALUES('stale','digest','applying','now')`)
	execSQL(t, e, `INSERT INTO extract_attempts(attempt_id,dataset_id,mode,input_digest,claimed_ids_json,phase,started_at) VALUES('stale','ds','sessions','digest','[]','engine_started','now')`)
	must(t, e.Close())
	reopened := openSlice2(t, cfg)
	status, err = reopened.ModelStatus(t.Context())
	must(t, err)
	digest, err := ComputeModelDigest(next.GenerationConfig)
	must(t, err)
	if status.ModelDigest != digest || status.ActiveTasks != 0 || status.Mode != "ready" || status.OutputLanguage != "fr" {
		t.Fatal(status)
	}
	handoff, _, err := reopened.GetHandoff(t.Context(), "stale")
	must(t, err)
	if handoff.Status != HandoffFailed || handoff.ErrorMessage != "interrupted_by_restart" {
		t.Fatal(handoff)
	}
	var phase, class string
	must(t, reopened.store.Reader().QueryRow("SELECT phase,error_class FROM extract_attempts WHERE attempt_id='stale'").Scan(&phase, &class))
	if phase != "failed" || class != "interrupted_by_restart" {
		t.Fatal(phase, class)
	}
	must(t, reopened.store.Reader().QueryRow("SELECT phase FROM extract_attempts WHERE attempt_id='finished'").Scan(&phase))
	if phase != "committed" {
		t.Fatal(phase)
	}
	replay, err := reopened.ApplyModel(t.Context(), next)
	must(t, err)
	if !replay.Applied || replay.ModelDigest != digest {
		t.Fatal(replay)
	}
	next.OutputLanguage = "en"
	_, err = reopened.ApplyModel(t.Context(), next)
	expectError(t, err, engine.ErrConflict)
}

func assertEngineCode(t *testing.T, err error, code string) {
	t.Helper()
	var detail *engine.EngineError
	if !errors.As(err, &detail) || detail.StatusCode != 409 || detail.Code != code {
		t.Fatalf("wanted HTTP 409 %s, got %v", code, err)
	}
}

func TestProbeOllamaWireAndCandidateIsolation(t *testing.T) {
	e := openSlice2(t, Config{StorePath: t.TempDir()})
	_, err := e.ApplyModel(t.Context(), engine.ApplyModelRequest{OperationID: "active", GenerationConfig: map[string]any{"mode": "provider", "model": "active"}, OutputLanguage: "en"})
	must(t, err)
	before, err := e.ModelStatus(t.Context())
	must(t, err)
	calls := 0
	spoof, explicit := false, true
	e.httpCompleter.Client = &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.String() != "http://localhost:11434/v1/chat/completions" || req.Header.Get("Authorization") != "Bearer candidate-key" {
			t.Errorf("unexpected destination %s", req.URL)
		}
		var payload map[string]any
		must(t, json.NewDecoder(req.Body).Decode(&payload))
		for _, key := range []string{"temperature", "max_tokens"} {
			v, ok := payload[key]
			if ok != explicit || explicit && v != float64(0) {
				t.Errorf("invalid %s: %v (present=%v)", key, v, ok)
			}
		}
		if payload["model"] != "qwen3:8b" {
			t.Errorf("model=%v", payload["model"])
		}
		prompt := payload["messages"].([]any)[0].(map[string]any)["content"].(string)
		content := "OK"
		if schema, ok := payload["response_format"].(map[string]any); ok {
			spec := schema["json_schema"].(map[string]any)
			if schema["type"] != "json_schema" || spec["strict"] != true {
				t.Error(schema)
			}
			switch spec["name"] {
			case "MemlaneNativeSchemaCheck":
				props := spec["schema"].(map[string]any)["properties"].(map[string]any)
				nonce := props["proof"].(map[string]any)["enum"].([]any)[0].(string)
				if len(nonce) != 32 || strings.Contains(prompt, nonce) || prompt != "Return exactly the plain text MEMLANE-SCHEMA-CHECK." {
					t.Error(prompt)
				}
				if spoof {
					nonce = "spoofed"
				}
				content = fmt.Sprintf(`{"proof":%q,"absent":null}`, nonce)
			case "MemlaneQualityCheck":
				content = `{"ok":true,"summary":"Reserve port 8743 for the local catalog."}`
			}
		}
		body := fmt.Sprintf(`{"choices":[{"finish_reason":"stop","message":{"content":%q}}]}`, content)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})}
	req := engine.ProbeRequest{GenerationMode: "provider", Environment: map[string]string{
		"LLM_PROVIDER": "ollama", "LLM_ENDPOINT": "http://localhost:11434", "LLM_MODEL": "ollama_chat/qwen3:8b", "LLM_API_KEY": "candidate-key", "LLM_TEMPERATURE": "0", "LLM_MAX_COMPLETION_TOKENS": "0",
	}}
	got, err := e.ProbeModel(t.Context(), req)
	must(t, err)
	if got.Status != "passed" || !got.PlainPassed || !got.SchemaPassed || !got.QualityPassed || got.AdapterCalls != 3 {
		t.Fatal(got)
	}
	proof := got.Details["native_schema_evidence"].(map[string]any)
	if proof["endpoint_sha256"] != contentHash(req.Environment["LLM_ENDPOINT"]) || proof["model"] != req.Environment["LLM_MODEL"] || proof["contract"] != "ollama-native-nonce-v1" {
		t.Fatal(proof)
	}
	explicit, spoof = false, true
	delete(req.Environment, "LLM_TEMPERATURE")
	delete(req.Environment, "LLM_MAX_COMPLETION_TOKENS")
	got, err = e.ProbeModel(t.Context(), req)
	must(t, err)
	if got.Status != "failed" || got.SchemaPassed || got.AdapterCalls != 2 {
		t.Fatal(got)
	}
	callsBefore := calls
	for _, endpoint := range []string{"http://localhost.example:11434", "http://user@localhost:11434", "http://localhost:11434/v1", "http://localhost:11434/?x=1"} {
		req.Environment["LLM_ENDPOINT"] = endpoint
		got, err = e.ProbeModel(t.Context(), req)
		must(t, err)
		if got.Status != "failed" || got.AdapterCalls != 0 || calls != callsBefore {
			t.Fatal(endpoint, got, calls)
		}
	}
	after, err := e.ModelStatus(t.Context())
	must(t, err)
	if after != before {
		t.Fatal(before, after)
	}
}

func conflictDocument(t *testing.T, e *Engine, ds string) engine.IngestResult {
	t.Helper()
	return ingestDoc(t, e, ds, "Source document body", nil)
}
func addConflictEdge(t *testing.T, e *Engine, ds string, doc engine.IngestResult, src, dst, text string) string {
	t.Helper()
	entities := []EntityInput{{Name: src, Type: "component"}, {Name: dst, Type: "component"}}
	edges := []EdgeInput{{Source: 0, Target: 1, Relationship: "uses", FactText: text}}
	write(t, e, func(tx *sql.Tx) error {
		return UpsertEntitiesAndEdgesTx(t.Context(), tx, ds, doc.DocumentID, doc.ContentHash, entities, edges)
	})
	var id string
	must(t, e.store.Reader().QueryRow("SELECT id FROM edges WHERE dataset_id=? AND fact_text=?", ds, text).Scan(&id))
	return id
}
func TestConflictReviewAnchorAndRetry(t *testing.T) {
	var e *Engine
	var calls int
	var doc engine.IngestResult
	var first, second, newEdge, foreign string
	cfg := Config{StorePath: t.TempDir(), Completer: completionFunc(func(_ context.Context, r CompletionRequest) (string, error) {
		calls++
		input := r.Messages[1].Content
		subjects := reviewSubjects(input)
		if calls == 1 {
			var service string
			must(t, e.store.Reader().QueryRow("SELECT id FROM entities WHERE dataset_id='ds' AND name='Service'").Scan(&service))
			newEdge = addConflictEdge(t, e, "ds", doc, "New", "Value", "inserted during review")
			if strings.Contains(input, newEdge) {
				t.Error("review snapshot includes late edge")
			}
			return fmt.Sprintf(`{"reviewed_entity_ids":%s,"supersessions":[{"old_edge_id":%q,"new_edge_id":%q,"evidence":"handover","confidence":0.9},{"old_edge_id":%q,"new_edge_id":%q,"evidence":"cross dataset","confidence":0.9}]}`, jsonList([]string{service}), first, second, second, foreign), nil
		}
		if calls == 2 && !strings.Contains(input, "inserted during review") {
			t.Error("late edge skipped")
		}
		if calls == 2 && len(subjects) != 2 {
			t.Errorf("expected retried subject and eligible late endpoint: %v", subjects)
		}
		return fmt.Sprintf(`{"reviewed_entity_ids":%s,"supersessions":[]}`, jsonList(subjects)), nil
	})}
	e = openSlice2(t, cfg)
	doc = conflictDocument(t, e, "ds")
	other := conflictDocument(t, e, "other")
	foreign = addConflictEdge(t, e, "other", other, "Service", "Other", "other dataset")
	first = addConflictEdge(t, e, "ds", doc, "Service", "Old", "previous")
	second = addConflictEdge(t, e, "ds", doc, "Service", "Current", "replacement")
	addConflictEdge(t, e, "ds", doc, "Current", "New", "existing dependency")
	var start int
	must(t, e.store.Reader().QueryRow("SELECT max(seq) FROM edges WHERE dataset_id='ds'").Scan(&start))
	if err := e.ReviewDatasetConflicts(t.Context(), "ds"); err == nil {
		t.Fatal("partial review reported success")
	}
	var seq, dirty int
	var failed string
	must(t, e.store.Reader().QueryRow("SELECT conflict_last_reviewed_seq,conflict_dirty,conflict_failed_entity_ids_json FROM datasets WHERE id='ds'").Scan(&seq, &dirty, &failed))
	if seq != start || dirty != 1 || failed == "[]" {
		t.Fatal(seq, dirty, failed)
	}
	var successor sql.NullString
	must(t, e.store.Reader().QueryRow("SELECT superseded_by FROM edges WHERE id=?", first).Scan(&successor))
	if successor.String != second {
		t.Fatal(successor)
	}
	must(t, e.store.Reader().QueryRow("SELECT superseded_by FROM edges WHERE id=?", second).Scan(&successor))
	if successor.Valid {
		t.Fatal(successor)
	}
	must(t, e.ReviewDatasetConflicts(t.Context(), "ds"))
	must(t, e.ReviewDatasetConflicts(t.Context(), "ds"))
	if calls != 2 {
		t.Fatal(calls)
	}
	var actual string
	must(t, e.store.Reader().QueryRow("SELECT content FROM documents WHERE id=?", doc.DocumentID).Scan(&actual))
	if actual != "Source document body" {
		t.Fatal(actual)
	}
}

func TestConflictSupersessionCycles(t *testing.T) {
	e := openTest(t, nil)
	doc := conflictDocument(t, e, "ds")
	a := addConflictEdge(t, e, "ds", doc, "Subject", "A", "a")
	b := addConflictEdge(t, e, "ds", doc, "Subject", "B", "b")
	c := addConflictEdge(t, e, "ds", doc, "Subject", "C", "c")
	other := conflictDocument(t, e, "other")
	x := addConflictEdge(t, e, "other", other, "Subject", "X", "x")
	for _, proposals := range [][]edgeSupersession{
		{{Old: a, New: a, Confidence: 1}, {Old: a, New: b, Confidence: 1}, {Old: b, New: a, Confidence: 1}},
		{{Old: a, New: b, Confidence: 1}, {Old: b, New: c, Confidence: 1}, {Old: c, New: a, Confidence: 1}},
		{{Old: a, New: x, Confidence: 1}, {Old: b, New: c, Confidence: 0.59}},
	} {
		write(t, e, func(tx *sql.Tx) error { return applySupersessions(t.Context(), tx, "ds", proposals) })
		var count int
		must(t, e.store.Reader().QueryRow("SELECT count(*) FROM edges WHERE superseded_by IS NOT NULL").Scan(&count))
		if count != 0 {
			t.Fatal(proposals, count)
		}
	}
}

func TestCancelledHandoffAndCloseCancelExtraction(t *testing.T) {
	for _, closeEngine := range []bool{false, true} {
		t.Run(fmt.Sprintf("close=%t", closeEngine), func(t *testing.T) {
			started := make(chan struct{})
			e := openSlice2(t, Config{StorePath: t.TempDir(), Completer: completionFunc(func(ctx context.Context, _ CompletionRequest) (string, error) {
				close(started)
				<-ctx.Done()
				return "", ctx.Err()
			})})
			id := qaCapture(t, e, "s", "")
			extracted := make(chan error, 1)
			go func() {
				_, err := e.Extract(t.Context(), extractionRequest("cancelled-extract", id))
				extracted <- err
			}()
			within(t, started)
			finished := make(chan error, 1)
			if closeEngine {
				go func() { finished <- e.Close() }()
				expectError(t, within(t, extracted), context.Canceled)
				must(t, within(t, finished))
				return
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req := engine.ApplyModelRequest{OperationID: "cancelled-handoff", GenerationConfig: map[string]any{"mode": "agent_bridge"}}
			go func() {
				_, err := e.ApplyModel(ctx, req)
				finished <- err
			}()
			deadline := time.NewTimer(5 * time.Second)
			defer deadline.Stop()
			for {
				rec, _, err := e.GetHandoff(t.Context(), req.OperationID)
				must(t, err)
				if rec.Status == HandoffApplying {
					break
				}
				select {
				case <-deadline.C:
					t.Fatal("handoff did not begin")
				case <-time.After(time.Millisecond):
				}
			}
			cancel()
			expectError(t, within(t, extracted), context.Canceled)
			expectError(t, within(t, finished), context.Canceled)
			rec, _, err := e.GetHandoff(t.Context(), req.OperationID)
			must(t, err)
			status, err := e.ModelStatus(t.Context())
			must(t, err)
			if rec.Status != HandoffFailed || status.Mode != "setup_ready" || status.ActiveTasks != 0 {
				t.Fatal(rec, status)
			}
			_, err = e.ApplyModel(t.Context(), req)
			must(t, err)
		})
	}
}

func TestAgentBridgeProbeUsesCandidateEndpoint(t *testing.T) {
	e := openSlice2(t, Config{StorePath: t.TempDir(), Completer: completionFunc(func(context.Context, CompletionRequest) (string, error) {
		t.Fatal("completion called on the installed bridge")
		return "", nil
	})})
	probe := engine.ProbeRequest{GenerationMode: "agent_bridge"}
	result, err := e.ProbeModel(t.Context(), probe)
	must(t, err)
	if result.Status != "passed" || result.AdapterCalls != 0 {
		t.Fatal(result)
	}
	calls := 0
	e.httpCompleter.Client = &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.Path != "/v1/chat/completions" || req.Header.Get("Authorization") != "Bearer candidate" {
			t.Error("probe did not use candidate bridge")
		}
		var payload struct {
			MaxTokens *int `json:"max_tokens"`
		}
		must(t, json.NewDecoder(req.Body).Decode(&payload))
		if payload.MaxTokens == nil || *payload.MaxTokens != 0 {
			t.Error("expected explicit zero from LLM_ARGS")
		}
		content := "OK"
		if calls == 2 {
			content = `{"ok":true,"summary":"Schema confirmed."}`
		}
		if calls == 3 {
			content = `{"ok":true,"summary":"本地目录保留端口 8743。"}`
		}
		body := fmt.Sprintf(`{"choices":[{"finish_reason":"stop","message":{"content":%q}}]}`, content)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})}
	probe.Environment = map[string]string{"LLM_ENDPOINT": "http://127.0.0.1:18791/v1", "LLM_MODEL": "openai/candidate", "LLM_API_KEY": "candidate", "LLM_ARGS": `{"max_tokens":0}`}
	probe.Runtime = map[string]any{"output_language": "zh-CN"}
	result, err = e.ProbeModel(t.Context(), probe)
	must(t, err)
	if result.Status != "passed" || result.AdapterCalls != 3 || calls != 3 {
		t.Fatal(result, calls)
	}
}

func TestClaimedSessionWindowFailureIsAtomic(t *testing.T) {
	var first string
	var windowOrder []bool
	failed := errors.New("second window failed")
	e := openSlice2(t, Config{StorePath: t.TempDir(), Completer: completionFunc(func(_ context.Context, r CompletionRequest) (string, error) {
		isFirst := strings.Contains(r.Messages[1].Content, "first window marker")
		windowOrder = append(windowOrder, isFirst)
		if !isFirst {
			return "", failed
		}
		return fmt.Sprintf(`{"lessons":[%s],%s}`, lessonJSON(first, "state", "key", "Store uses SQLite"), graphJSON(`"lesson_index":0,`)), nil
	})})
	first = capture(t, e, "ds", "", "s1", engine.IngestKindCaptureQA, map[string]any{
		"qa_id": "qa", "question": "first window marker", "answer": "Store uses SQLite",
		"time": "2026-12-01T00:00:00Z",
	}).EntryID
	second := capture(t, e, "ds", "", "s2", engine.IngestKindCaptureQA, map[string]any{
		"qa_id": "qa", "question": "second window", "answer": "Second answer",
		"time": "2026-12-02T00:00:00Z",
	}).EntryID
	const countArtifacts = `(SELECT count(*) FROM documents)+(SELECT count(*) FROM chunks)+
 (SELECT count(*) FROM edges)+(SELECT count(*) FROM extract_attempt_entries)`
	var baseline int
	must(t, e.store.Reader().QueryRow("SELECT "+countArtifacts).Scan(&baseline))
	got, err := e.Extract(t.Context(), extractionRequest("atomic-session", first, second))
	expectError(t, err, failed)
	if got.OK || got.CoveredEntryIDs != nil {
		t.Fatal(got)
	}
	var phase string
	var calls, artifacts int
	must(t, e.store.Reader().QueryRow(`SELECT phase,llm_calls,`+countArtifacts+
		` FROM extract_attempts WHERE attempt_id='atomic-session'`).Scan(&phase, &calls, &artifacts))
	if phase != "failed" || calls != 2 || !slices.Equal(windowOrder, []bool{true, false}) || artifacts != baseline || outcome(t, e, first) != "pending" || outcome(t, e, second) != "pending" {
		t.Fatal(phase, calls, artifacts)
	}
}

func reviewSubjects(input string) []string {
	var ids []string
	for _, line := range strings.Split(input, "\n") {
		if rest, ok := strings.CutPrefix(line, "Subject ["); ok {
			id, _, _ := strings.Cut(rest, "]")
			ids = append(ids, id)
		}
	}
	return ids
}

func TestConflictPartialReviewPersistsRetry(t *testing.T) {
	calls := 0
	failure := errors.New("second review batch failed")
	e := openSlice2(t, Config{StorePath: t.TempDir(), Completer: completionFunc(func(_ context.Context, r CompletionRequest) (string, error) {
		calls++
		if calls == 2 {
			return "", failure
		}
		return fmt.Sprintf(`{"reviewed_entity_ids":%s,"supersessions":[]}`, jsonList(reviewSubjects(r.Messages[1].Content))), nil
	})})
	doc := conflictDocument(t, e, "ds")
	for i := range 12 {
		addConflictEdge(t, e, "ds", doc, fmt.Sprint("node", i), fmt.Sprint("node", (i+1)%12), fmt.Sprint("fact", i))
	}
	expectError(t, e.ReviewDatasetConflicts(t.Context(), "ds"), failure)
	var dirty bool
	var failed, lastError, retry string
	must(t, e.store.Reader().QueryRow("SELECT conflict_dirty,conflict_failed_entity_ids_json,conflict_last_error,conflict_next_retry_at FROM datasets WHERE id='ds'").Scan(&dirty, &failed, &lastError, &retry))
	var ids []string
	must(t, json.Unmarshal([]byte(failed), &ids))
	due, err := time.Parse(timestampLayout, retry)
	must(t, err)
	if calls != 2 || !dirty || len(ids) != 2 || lastError == "" || !due.After(time.Now()) {
		t.Fatal(calls, dirty, failed, lastError, retry)
	}
}

func TestConflictRecoveryOnOpenAndApply(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%t", restart), func(t *testing.T) {
			calls := make(chan time.Time, 4)
			cancelled := make(chan struct{})
			var block atomic.Bool
			cfg := Config{StorePath: t.TempDir(), Completer: completionFunc(func(ctx context.Context, r CompletionRequest) (string, error) {
				calls <- time.Now()
				if block.Load() {
					<-ctx.Done()
					close(cancelled)
					return "", ctx.Err()
				}
				return fmt.Sprintf(`{"reviewed_entity_ids":%s,"supersessions":[]}`, jsonList(reviewSubjects(r.Messages[1].Content))), nil
			})}
			e := openSlice2(t, cfg)
			apply := func(id string) {
				t.Helper()
				_, err := e.ApplyModel(t.Context(), engine.ApplyModelRequest{OperationID: id, GenerationConfig: map[string]any{"mode": "agent_bridge"}})
				must(t, err)
			}
			if restart {
				apply("initial")
				must(t, e.Close())
				// Seed persisted dirty work with no runnable completer.
				e = openSlice2(t, Config{StorePath: cfg.StorePath})
			}
			doc := conflictDocument(t, e, "ds")
			addConflictEdge(t, e, "ds", doc, "Service", "Port", "first")
			addConflictEdge(t, e, "ds", doc, "Service", "Dependency", "second incident fact")
			due := time.Now().Add(250 * time.Millisecond)
			execSQL(t, e, fmt.Sprintf("UPDATE datasets SET conflict_next_retry_at='%s' WHERE id='ds'", due.UTC().Format(timestampLayout)))
			if restart {
				must(t, e.Close())
				e = openSlice2(t, cfg)
				select {
				case <-calls:
					t.Fatal("background review ran before model hydration")
				case <-time.After(time.Until(due.Add(80 * time.Millisecond))):
				}
			}
			apply("initial")
			if at := within(t, calls); at.Before(due) {
				t.Fatalf("review began %s before retry deadline", due.Sub(at))
			}
			deadline := time.NewTimer(5 * time.Second)
			defer deadline.Stop()
			for {
				var dirty bool
				must(t, e.store.Reader().QueryRow("SELECT conflict_dirty FROM datasets WHERE id='ds'").Scan(&dirty))
				if !dirty {
					break
				}
				select {
				case <-deadline.C:
					t.Fatal("background review did not clear dirty state")
				case <-time.After(time.Millisecond):
				}
			}
			block.Store(true)
			addConflictEdge(t, e, "ds", doc, "Service", "New", "second")
			apply("wake-again")
			within(t, calls)
			must(t, e.Close())
			within(t, cancelled)
		})
	}
}

func TestConflictReviewVerbatimEchoAndPrefixTolerance(t *testing.T) {
	for _, tc := range []struct {
		name, prefix string
	}{
		{"verbatim_echo", ""},
		{"legacy_e_prefix_normalized", " e: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := openSlice2(t, Config{StorePath: t.TempDir(), Completer: completionFunc(func(_ context.Context, r CompletionRequest) (string, error) {
				input := r.Messages[1].Content
				if strings.Contains(input, "[e:") {
					t.Error("prompt contains a noncanonical ID")
				}
				subjects := reviewSubjects(input)
				for i, id := range subjects {
					subjects[i] = tc.prefix + id
				}
				var old, next string
				for _, line := range strings.Split(input, "\n") {
					if rest, ok := strings.CutPrefix(line, "["); ok {
						id, _, _ := strings.Cut(rest, "]")
						switch {
						case strings.HasSuffix(line, " | previous"):
							old = tc.prefix + id
						case strings.HasSuffix(line, " | replacement"):
							next = tc.prefix + id
						}
					}
				}
				return fmt.Sprintf(`{"reviewed_entity_ids":%s,"supersessions":[{"old_edge_id":%q,"new_edge_id":%q,"evidence":"handover","confidence":0.9}]}`, jsonList(subjects), old, next), nil
			})})
			doc := conflictDocument(t, e, "ds")
			old := addConflictEdge(t, e, "ds", doc, "Service", "Old", "previous")
			next := addConflictEdge(t, e, "ds", doc, "Service", "New", "replacement")
			must(t, e.ReviewDatasetConflicts(t.Context(), "ds"))
			var successor sql.NullString
			must(t, e.store.Reader().QueryRow("SELECT superseded_by FROM edges WHERE id=?", old).Scan(&successor))
			var dirty bool
			var failed string
			var anchor, latest int64
			must(t, e.store.Reader().QueryRow(`SELECT conflict_dirty,conflict_failed_entity_ids_json,conflict_last_reviewed_seq,
				(SELECT max(seq) FROM edges WHERE dataset_id='ds') FROM datasets WHERE id='ds'`).Scan(&dirty, &failed, &anchor, &latest))
			if successor.String != next || dirty || failed != "[]" || anchor != latest {
				t.Fatalf("successor=%v (want %s), dirty=%t, failed=%s, anchor=%d (want %d)", successor, next, dirty, failed, anchor, latest)
			}
		})
	}
}

func TestConflictReviewExponentialBackoffAndRetryCap(t *testing.T) {
	calls := make(chan struct{}, 16)
	failure := errors.New("conflict completion failed")
	var fail atomic.Bool
	fail.Store(true)
	cfg := Config{StorePath: t.TempDir(), Completer: completionFunc(func(_ context.Context, r CompletionRequest) (string, error) {
		select {
		case calls <- struct{}{}:
		default:
		}
		if fail.Load() {
			return "", failure
		}
		return fmt.Sprintf(`{"reviewed_entity_ids":%s,"supersessions":[]}`, jsonList(reviewSubjects(r.Messages[1].Content))), nil
	})}
	e := openSlice2(t, cfg)
	doc := conflictDocument(t, e, "ds")
	addConflictEdge(t, e, "ds", doc, "Service", "Port", "first")
	addConflictEdge(t, e, "ds", doc, "Service", "Dependency", "second incident fact")
	for i, delay := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 0} {
		if i == 2 {
			must(t, e.Close())
			e = openSlice2(t, cfg)
		}
		expectError(t, e.ReviewDatasetConflicts(t.Context(), "ds"), failure)
		within(t, calls)
		var retry, updated, lastError, failed string
		var dirty bool
		must(t, e.store.Reader().QueryRow(`SELECT conflict_next_retry_at,conflict_updated_at,conflict_last_error,conflict_failed_entity_ids_json,conflict_dirty
			FROM datasets WHERE id='ds'`).Scan(&retry, &updated, &lastError, &failed, &dirty))
		if !dirty || failed == "[]" {
			t.Fatalf("failure %d lost pending work: dirty=%t, failed=%s", i+1, dirty, failed)
		}
		if delay == 0 {
			if retry != "exhausted" || !strings.HasPrefix(lastError, "conflict_review_retry_exhausted:") {
				t.Fatalf("failure %d: retry=%q, last_error=%q", i+1, retry, lastError)
			}
			continue
		}
		due, err := time.Parse(timestampLayout, retry)
		must(t, err)
		stamp, err := time.Parse(timestampLayout, updated)
		must(t, err)
		if got := due.Sub(stamp); got != delay {
			t.Fatalf("failure %d: delay=%s, want %s", i+1, got, delay)
		}
	}
	_, err := e.ApplyModel(t.Context(), engine.ApplyModelRequest{OperationID: "initial", GenerationConfig: map[string]any{"mode": "agent_bridge"}})
	must(t, err)
	e.wakeConflictRecovery()
	select {
	case <-calls:
		t.Fatal("background review retried an exhausted dataset")
	case <-time.After(80 * time.Millisecond):
	}
	fail.Store(false)
	addConflictEdge(t, e, "ds", doc, "Service", "New", "fresh")
	var retry, lastError string
	must(t, e.store.Reader().QueryRow("SELECT conflict_next_retry_at,conflict_last_error FROM datasets WHERE id='ds'").Scan(&retry, &lastError))
	if retry != "" || lastError != "" {
		t.Fatalf("fresh edge did not clear exhaustion: retry=%q, last_error=%q", retry, lastError)
	}
	e.wakeConflictRecovery()
	within(t, calls)
}

func TestRestartUnhydratedModelDefersConflictAndRejectsExtract(t *testing.T) {
	calls := make(chan string, 8)
	cfg := Config{StorePath: t.TempDir(), Completer: completionFunc(func(_ context.Context, r CompletionRequest) (string, error) {
		calls <- r.SchemaName
		if r.GenerationConfig["model"] != "gpt-6.2-sol" {
			return "", errors.New("missing generation config")
		}
		if r.SchemaName == "ConflictReview" {
			return fmt.Sprintf(`{"reviewed_entity_ids":%s,"supersessions":[]}`, jsonList(reviewSubjects(r.Messages[1].Content))), nil
		}
		return emptyDistillation, nil
	})}
	e := openSlice2(t, cfg)
	apply := engine.ApplyModelRequest{OperationID: "initial", GenerationConfig: map[string]any{"mode": "agent_bridge", "model": "gpt-6.2-sol"}}
	_, err := e.ApplyModel(t.Context(), apply)
	must(t, err)
	must(t, e.Close())

	// Seed pending work while the persisted model receipt is unhydrated.
	e = openSlice2(t, Config{StorePath: cfg.StorePath})
	entry := qaCapture(t, e, "restart-session", "2026-11-01")
	doc := conflictDocument(t, e, "ds")
	addConflictEdge(t, e, "ds", doc, "Service", "Port", "pending")
	addConflictEdge(t, e, "ds", doc, "Service", "Dependency", "second incident fact")
	must(t, e.Close())
	e = openSlice2(t, cfg)

	req := extractionRequest("restart-extraction", entry)
	_, err = e.Extract(t.Context(), req)
	var unavailable *engine.EngineError
	if !errors.Is(err, engine.ErrUnavailable) || !errors.As(err, &unavailable) ||
		unavailable.StatusCode != 503 || unavailable.Code != "generation_not_configured" {
		t.Fatalf("unhydrated extraction error = %v", err)
	}
	select {
	case schema := <-calls:
		t.Fatalf("unhydrated completion called for %s", schema)
	case <-time.After(80 * time.Millisecond):
	}
	_, err = e.ApplyModel(t.Context(), apply)
	must(t, err)
	out, err := e.Extract(t.Context(), req)
	must(t, err)
	if !out.OK {
		t.Fatalf("hydrated extraction = %+v", out)
	}
	seen := map[string]bool{within(t, calls): true, within(t, calls): true}
	if !seen["ConflictReview"] || len(seen) != 2 {
		t.Fatalf("expected review and extraction completions, got %v", seen)
	}
}

func TestConflictReviewPairsAndAtomicReceipt(t *testing.T) {
	var old, replacement string
	var calls, paired int
	fail := false
	failure := errors.New("review failed")
	e := openSlice2(t, Config{StorePath: t.TempDir(), Completer: completionFunc(func(_ context.Context, r CompletionRequest) (string, error) {
		calls++
		if fail {
			return "", failure
		}
		input := r.Messages[1].Content
		if n := strings.Count(input, "\n["); n > maxReviewEdges {
			t.Errorf("review contained %d edges", n)
		}
		proposals := "[]"
		if strings.Contains(input, "["+old+"]") && strings.Contains(input, "["+replacement+"]") {
			paired++
			proposals = fmt.Sprintf(`[{"old_edge_id":%q,"new_edge_id":%q,"evidence":"port changed","confidence":0.9}]`, old, replacement)
		}
		return fmt.Sprintf(`{"reviewed_entity_ids":%s,"supersessions":%s}`, jsonList(reviewSubjects(input)), proposals), nil
	})})
	doc := conflictDocument(t, e, "ds")
	old = addConflictEdge(t, e, "ds", doc, "Service", "Old", "old port")
	for i := range 59 {
		name := fmt.Sprint("Filler", i)
		addConflictEdge(t, e, "ds", doc, "Service", name, name)
	}
	execSQL(t, e, "UPDATE datasets SET conflict_last_reviewed_seq=(SELECT max(seq) FROM edges) WHERE id='ds'")
	replacement = addConflictEdge(t, e, "ds", doc, "Service", "New", "new port")
	req := engine.ExtractRequest{Scope: engine.Scope{DatasetID: "ds"}, Mode: engine.ExtractModeConflictReview, AttemptID: "conflict-atomic"}
	execSQL(t, e, `CREATE TRIGGER abort_conflict_receipt BEFORE UPDATE ON extract_attempts
 WHEN NEW.phase='committed' BEGIN SELECT RAISE(ABORT, 'receipt write failed'); END`)
	if got, err := e.Extract(t.Context(), req); err == nil || got.OK {
		t.Fatal(got, err)
	}
	var successor sql.NullString
	var dirty bool
	var phase string
	must(t, e.store.Reader().QueryRow(`SELECT superseded_by,conflict_dirty,phase FROM edges JOIN datasets ON datasets.id=edges.dataset_id
 JOIN extract_attempts USING(dataset_id) WHERE edges.id=? AND attempt_id=?`, old, req.AttemptID).Scan(&successor, &dirty, &phase))
	if successor.Valid || !dirty || phase != "failed" {
		t.Fatal(successor, dirty, phase)
	}
	execSQL(t, e, "DROP TRIGGER abort_conflict_receipt")
	got, err := e.Extract(t.Context(), req)
	must(t, err)
	must(t, e.store.Reader().QueryRow(`SELECT superseded_by,conflict_dirty,phase FROM edges JOIN datasets ON datasets.id=edges.dataset_id
 JOIN extract_attempts USING(dataset_id) WHERE edges.id=? AND attempt_id=?`, old, req.AttemptID).Scan(&successor, &dirty, &phase))
	if !got.OK || successor.String != replacement || dirty || phase != "committed" || paired != 2 {
		t.Fatal(got, successor, dirty, phase, paired)
	}
	before := calls
	replay, err := e.Extract(t.Context(), req)
	must(t, err)
	if !replay.OK || replay.PipelineRunID != got.PipelineRunID || before != calls {
		t.Fatal(replay, calls, before)
	}

	fail = true
	addConflictEdge(t, e, "ds", doc, "Service", "Later", "next port")
	req.AttemptID = "conflict-model-failed"
	got, err = e.Extract(t.Context(), req)
	expectError(t, err, failure)
	must(t, e.store.Reader().QueryRow(`SELECT phase,conflict_dirty FROM extract_attempts JOIN datasets ON datasets.id=extract_attempts.dataset_id WHERE attempt_id=?`, req.AttemptID).Scan(&phase, &dirty))
	if got.OK || phase != "failed" || !dirty {
		t.Fatal(got, phase, dirty)
	}
}

func TestModelDrainTimeoutAndFailedOperationDigest(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	e := openSlice2(t, Config{StorePath: t.TempDir(), ModelDrainTimeout: time.Millisecond, Completer: completionFunc(func(context.Context, CompletionRequest) (string, error) {
		close(started)
		<-release
		return emptyDistillation, nil
	})})
	id := qaCapture(t, e, "s", "")
	extracted := make(chan error, 1)
	go func() {
		_, err := e.Extract(t.Context(), extractionRequest("stuck", id))
		extracted <- err
	}()
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	within(t, started)
	req := engine.ApplyModelRequest{OperationID: "op-x", GenerationConfig: map[string]any{"mode": "agent_bridge", "model": "A"}}
	_, err := e.ApplyModel(t.Context(), req)
	assertEngineCode(t, err, "generation_handoff_busy")
	expectError(t, err, engine.ErrConflict)
	rec, found, err := e.GetHandoff(t.Context(), req.OperationID)
	must(t, err)
	if !found || rec.Status != HandoffFailed || rec.ErrorMessage != "drain_timeout" || rec.FinishedAt == "" {
		t.Fatal(rec)
	}
	other := req
	other.GenerationConfig = map[string]any{"mode": "agent_bridge", "model": "B"}
	_, err = e.ApplyModel(t.Context(), other)
	expectError(t, err, engine.ErrConflict)
	unblock()
	expectError(t, within(t, extracted), context.Canceled)
	got, err := e.ApplyModel(t.Context(), req)
	must(t, err)
	if !got.Applied {
		t.Fatal(got)
	}
}

func TestDefaultHTTPCompleterTimeouts(t *testing.T) {
	client := NewHTTPCompleter().Client
	transport, ok := client.Transport.(*http.Transport)
	if !ok || transport == http.DefaultTransport || client.Timeout != 0 || transport.DialContext == nil ||
		transport.TLSHandshakeTimeout != 15*time.Second || transport.IdleConnTimeout != 90*time.Second ||
		transport.ResponseHeaderTimeout != 90*time.Second {
		t.Fatalf("unexpected default completion transport: %+v", client)
	}
}

func TestConflictWindowsCoverNewAndRetriedPairs(t *testing.T) {
	facts := make([]conflictFact, 97)
	for i := range facts {
		facts[i].seq = int64(len(facts) - i)
	}
	for _, last := range []int64{0, 63, 97} {
		seen := make(map[[2]int64]bool)
		for _, window := range conflictWindows(facts, last) {
			if len(window) > maxReviewEdges {
				t.Fatal(len(window))
			}
			for i, newer := range window {
				for _, older := range window[i+1:] {
					seen[[2]int64{newer.seq, older.seq}] = true
				}
			}
		}
		for _, newer := range facts {
			if last != int64(len(facts)) && newer.seq <= last {
				break
			}
			for older := int64(1); older < newer.seq; older++ {
				if !seen[[2]int64{newer.seq, older}] {
					t.Fatalf("anchor %d: missing pair %d and %d", last, newer.seq, older)
				}
			}
		}
	}
}

func TestHTTPCompleterBodyIdleTimeout(t *testing.T) {
	for _, trickle := range []bool{false, true} {
		t.Run(fmt.Sprintf("trickle=%t", trickle), func(t *testing.T) {
			client, server := net.Pipe()
			defer client.Close()
			defer server.Close()
			go func() {
				defer server.Close()
				req, err := http.ReadRequest(bufio.NewReader(server))
				if err != nil {
					return
				}
				if err := req.Body.Close(); err != nil {
					return
				}
				parts := []string{`{"choices":`, `[{`, `"message":`, `{`, `"content":`, `"OK"`, `}`, `}]}`}
				length := len(strings.Join(parts, ""))
				if _, err := fmt.Fprintf(server, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n", length); err != nil {
					return
				}
				if !trickle {
					_, _ = server.Read(make([]byte, 1))
					return
				}
				for _, part := range parts {
					time.Sleep(20 * time.Millisecond)
					if _, err := io.WriteString(server, part); err != nil {
						return
					}
				}
			}()

			transport := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
				return client, nil
			}}
			defer transport.CloseIdleConnections()
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			h := HTTPCompleter{Client: &http.Client{Transport: transport}, IdleReadTimeout: 60 * time.Millisecond}
			got, err := h.Complete(ctx, CompletionRequest{GenerationConfig: map[string]any{"endpoint": "http://test", "model": "test"}})
			if trickle {
				must(t, err)
				if got.Content != "OK" {
					t.Fatal(got)
				}
			} else {
				expectError(t, err, ErrCompleterUnavailable)
			}
		})
	}
}

func TestRetriedConflictEntityPairsOldAndPreviouslyFailedEdges(t *testing.T) {
	var old, replacement string
	e := openSlice2(t, Config{StorePath: t.TempDir(), Completer: completionFunc(func(_ context.Context, r CompletionRequest) (string, error) {
		input := r.Messages[1].Content
		if count := strings.Count(input, "\n["); count > maxReviewEdges {
			t.Errorf("review contained %d edges", count)
		}
		proposals := "[]"
		if strings.Contains(input, "["+old+"]") && strings.Contains(input, "["+replacement+"]") {
			proposals = fmt.Sprintf(`[{"old_edge_id":%q,"new_edge_id":%q,"evidence":"port changed","confidence":0.9}]`, old, replacement)
		}
		return fmt.Sprintf(`{"reviewed_entity_ids":%s,"supersessions":%s}`, jsonList(reviewSubjects(input)), proposals), nil
	})})
	doc := conflictDocument(t, e, "ds")
	old = addConflictEdge(t, e, "ds", doc, "Service", "Old", "old port")
	for i := range 59 {
		name := fmt.Sprint("Filler", i)
		addConflictEdge(t, e, "ds", doc, "Service", name, name)
	}
	replacement = addConflictEdge(t, e, "ds", doc, "Service", "Replacement", "new port")
	write(t, e, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE datasets SET conflict_last_reviewed_seq=(SELECT max(seq) FROM edges),
 conflict_failed_entity_ids_json=(SELECT json_array(id) FROM entities WHERE dataset_id='ds' AND name='Service'),
 conflict_next_retry_at=? WHERE id='ds'`, time.Now().Add(time.Hour).UTC().Format(timestampLayout))
		return err
	})
	addConflictEdge(t, e, "ds", doc, "Service", "Later", "unrelated arrival")
	must(t, e.ReviewDatasetConflicts(t.Context(), "ds"))

	var successor sql.NullString
	must(t, e.store.Reader().QueryRow("SELECT superseded_by FROM edges WHERE id=?", old).Scan(&successor))
	if successor.String != replacement {
		t.Fatalf("edge %s superseded by %v, want %s", old, successor, replacement)
	}
}

func TestApplyModelCallerCancelDuringStuckDrainReturnsCanceled(t *testing.T) {
	started, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	e := openSlice2(t, Config{StorePath: t.TempDir(), ModelDrainTimeout: time.Millisecond, Completer: completionFunc(func(ctx context.Context, _ CompletionRequest) (string, error) {
		close(started)
		<-ctx.Done()
		close(canceled)
		<-release
		return "", ctx.Err()
	})})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	id := qaCapture(t, e, "s", "")
	extracted := make(chan error, 1)
	go func() {
		_, err := e.Extract(t.Context(), extractionRequest("stuck-cancel", id))
		extracted <- err
	}()
	within(t, started)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := engine.ApplyModelRequest{OperationID: "stuck-cancel-handoff", GenerationConfig: map[string]any{"mode": "agent_bridge"}}
	finished := make(chan error, 1)
	go func() {
		_, err := e.ApplyModel(ctx, req)
		finished <- err
	}()
	within(t, canceled)
	cancel()
	select {
	case err := <-finished:
		expectError(t, err, context.Canceled)
	case <-time.After(10 * time.Second):
		t.Fatal("handoff did not finish after drain grace")
	}
	rec, found, err := e.GetHandoff(t.Context(), req.OperationID)
	must(t, err)
	if !found || rec.Status != HandoffFailed || rec.ErrorMessage != "cancelled" {
		t.Fatal(rec)
	}
	unblock()
	expectError(t, within(t, extracted), context.Canceled)
}

func TestHandoffAppliedReplayWakesConflictRecovery(t *testing.T) {
	e := openSlice2(t, Config{StorePath: t.TempDir(), Completer: completionFunc(func(_ context.Context, r CompletionRequest) (string, error) {
		return fmt.Sprintf(`{"reviewed_entity_ids":%s,"supersessions":[]}`, jsonList(reviewSubjects(r.Messages[1].Content))), nil
	})})
	doc := conflictDocument(t, e, "ds")
	addConflictEdge(t, e, "ds", doc, "Service", "Port", "first")
	write(t, e, func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE datasets SET conflict_next_retry_at=? WHERE id='ds'", time.Now().Add(time.Hour).UTC().Format(timestampLayout))
		return err
	})
	req := engine.ApplyModelRequest{OperationID: "initial", GenerationConfig: map[string]any{"mode": "agent_bridge"}}
	_, err := e.ApplyModel(t.Context(), req)
	must(t, err)

	// Let the worker park on the original retry deadline before moving it forward.
	time.Sleep(100 * time.Millisecond)
	write(t, e, func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE datasets SET conflict_next_retry_at=? WHERE id='ds'", time.Now().Add(-time.Hour).UTC().Format(timestampLayout))
		return err
	})
	_, err = e.ApplyModel(t.Context(), req)
	must(t, err)

	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		var dirty bool
		must(t, e.store.Reader().QueryRow("SELECT conflict_dirty FROM datasets WHERE id='ds'").Scan(&dirty))
		if !dirty {
			return
		}
		select {
		case <-deadline.C:
			t.Fatal("applied replay did not wake conflict recovery")
		case <-tick.C:
		}
	}
}

func TestExtractDocumentsRejectsMissingOrChangedInput(t *testing.T) {
	for _, change := range []string{"missing_at_load", "deleted_during_completion", "modified_during_completion"} {
		t.Run(change, func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{}, 1)
			e := openSlice2(t, Config{StorePath: t.TempDir(), Completer: completionFunc(func(ctx context.Context, _ CompletionRequest) (string, error) {
				close(started)
				select {
				case <-release:
					return "{" + graphJSON("") + "}", nil
				case <-ctx.Done():
					return "", ctx.Err()
				}
			})})
			req := fileScanRequest(t)
			writeScannedFile(t, req.CanonicalPath, "doc.txt", "Store uses SQLite.")
			runFileScan(t, e, req, FileScanCompleted)
			doc := listScannedFiles(t, e, req)[0]
			extract := engine.ExtractRequest{Scope: req.Scope, Mode: engine.ExtractModeDocuments, AttemptID: change, DocIDs: []string{doc.DocumentID}}
			if change == "missing_at_load" {
				extract.DocIDs = append(extract.DocIDs, "missing")
				_, err := e.Extract(t.Context(), extract)
				expectError(t, err, engine.ErrNotFound)
				var phase, class string
				must(t, e.store.Reader().QueryRow("SELECT phase,error_class FROM extract_attempts WHERE attempt_id=?", change).Scan(&phase, &class))
				if phase != "failed" || class != "missing_documents" {
					t.Fatal(phase, class)
				}
				return
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := e.Extract(ctx, extract)
				done <- err
			}()
			within(t, started)
			if change == "deleted_during_completion" {
				must(t, e.DeleteItem(t.Context(), req.Scope, doc.DocumentID))
			} else {
				writeScannedFile(t, req.CanonicalPath, "doc.txt", "New content for Store.")
				runFileScan(t, e, req, FileScanCompleted)
			}
			release <- struct{}{}
			err := within(t, done)
			if change == "deleted_during_completion" {
				expectError(t, err, engine.ErrNotFound)
				var phase, class string
				must(t, e.store.Reader().QueryRow("SELECT phase,error_class FROM extract_attempts WHERE attempt_id=?", change).Scan(&phase, &class))
				if phase != "failed" || class != "missing_documents" {
					t.Fatal(phase, class)
				}
			} else {
				assertEngineCode(t, err, "content_hash_mismatch")
				if state := listScannedFiles(t, e, req)[0].ExtractState; state == "extracted" {
					t.Fatal(state)
				}
			}
			var sources int
			must(t, e.store.Reader().QueryRow("SELECT count(*) FROM edge_sources WHERE document_id=?", doc.DocumentID).Scan(&sources))
			if sources != 0 {
				t.Fatal(sources)
			}
		})
	}
}

func TestSupersessionUsesLessonType(t *testing.T) {
	var id, kind, statement string
	e := openSlice2(t, Config{StorePath: t.TempDir(), Completer: completionFunc(func(_ context.Context, _ CompletionRequest) (string, error) {
		return fmt.Sprintf(`{"lessons":[%s],"entities":[],"edges":[]}`, lessonJSON(id, kind, "retry", statement)), nil
	})})
	extract := func(typ, date, body string) string {
		t.Helper()
		id, kind, statement = qaCapture(t, e, body, date), typ, body
		result, err := e.Extract(t.Context(), extractionRequest(id, id))
		must(t, err)
		if len(result.TouchedDocIDs) != 1 {
			t.Fatal(result)
		}
		return result.TouchedDocIDs[0]
	}
	successor := func(doc string) string {
		t.Helper()
		var next string
		must(t, e.store.Reader().QueryRow("SELECT coalesce(superseded_by_doc,'') FROM documents WHERE id=?", doc).Scan(&next))
		return next
	}
	initial := extract("state", "2026-11-01", "old state")
	pitfall := extract("pitfall", "2026-11-02", "retry pitfall")
	if got := successor(initial); got != "" {
		t.Fatalf("pitfall superseded state: %s", got)
	}
	current := extract("state", "2026-11-03", "new state")
	if successor(initial) != current || successor(pitfall) != "" {
		t.Fatal(initial, pitfall, current)
	}
}

func TestExtractMissingExpectedEntriesIsAtomic(t *testing.T) {
	var calls int
	e := openSlice2(t, Config{StorePath: t.TempDir(), Completer: completionFunc(func(_ context.Context, _ CompletionRequest) (string, error) {
		calls++
		return emptyDistillation, nil
	})})
	id := qaCapture(t, e, "present", "")
	result, err := e.Extract(t.Context(), extractionRequest("missing-batch", id, id, "missing"))
	expectError(t, err, engine.ErrNotFound)
	if calls != 0 || result.OK || len(result.CoveredEntryIDs) != 0 || outcome(t, e, id) != "pending" {
		t.Fatal(result, calls)
	}
	var phase, class string
	var recorded int
	must(t, e.store.Reader().QueryRow("SELECT phase,error_class,llm_calls FROM extract_attempts WHERE attempt_id='missing-batch'").Scan(&phase, &class, &recorded))
	if phase != "failed" || class != "missing_raw_entries" || recorded != 0 {
		t.Fatal(phase, class, recorded)
	}
}

func TestConflictRecoveryWakesAfterDocumentExtraction(t *testing.T) {
	var documentCalls int
	e := openSlice2(t, Config{StorePath: t.TempDir(), Completer: completionFunc(func(_ context.Context, r CompletionRequest) (string, error) {
		if r.SchemaName != "ConflictReview" {
			documentCalls++
			graph := graphJSON("")
			if documentCalls == 2 {
				graph = strings.ReplaceAll(graph, "SQLite", "Postgres")
			}
			return "{" + graph + "}", nil
		}
		input := r.Messages[1].Content
		var oldID, newID string
		for _, line := range strings.Split(input, "\n") {
			if rest, ok := strings.CutPrefix(line, "["); ok {
				id, _, _ := strings.Cut(rest, "]")
				switch {
				case strings.HasSuffix(line, "| Store uses SQLite."):
					oldID = id
				case strings.HasSuffix(line, "| Store uses Postgres."):
					newID = id
				}
			}
		}
		supersessions := "[]"
		if oldID != "" && newID != "" {
			supersessions = fmt.Sprintf(`[{"old_edge_id":%q,"new_edge_id":%q,"evidence":"replacement","confidence":0.95}]`, oldID, newID)
		}
		return fmt.Sprintf(`{"reviewed_entity_ids":%s,"supersessions":%s}`, jsonList(reviewSubjects(input)), supersessions), nil
	})})
	_, err := e.ApplyModel(t.Context(), engine.ApplyModelRequest{OperationID: "enable-conflict-recovery", GenerationConfig: map[string]any{"mode": "agent_bridge"}})
	must(t, err)
	for _, body := range []string{"First configuration uses SQLite.", "Updated configuration uses Postgres."} {
		doc := ingestDoc(t, e, "ds", body, nil)
		_, err := e.Extract(t.Context(), engine.ExtractRequest{Scope: engine.Scope{DatasetID: "ds"}, Mode: engine.ExtractModeDocuments, DocIDs: []string{doc.DocumentID}})
		must(t, err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; {
		var successor string
		must(t, e.store.Reader().QueryRow("SELECT coalesce(superseded_by,'') FROM edges WHERE fact_text='Store uses SQLite.'").Scan(&successor))
		if successor != "" {
			var fact string
			must(t, e.store.Reader().QueryRow("SELECT fact_text FROM edges WHERE id=?", successor).Scan(&fact))
			if fact != "Store uses Postgres." {
				t.Fatal(fact)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("document extraction did not wake conflict recovery")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestNoticeNativeAttribution(t *testing.T) {
	for _, file := range []string{"../../../NOTICE", "../../../THIRD_PARTY_LICENSES.md", "prompts/NOTICE"} {
		text, err := os.ReadFile(file)
		must(t, err)
		fragments := []string{"ec6f40859e5f2df9e7862dde27d580ac3268ed43", "turns.go", "extract.go", "conflicts.go",
			"prompts/coding_distill_and_graph.txt", "prompts/document_distill_and_graph.txt", "prompts/conflict_review.txt",
			"sqlite-vec", "Copyright (c) 2024 Alex Garcia", "MIT"}
		if strings.HasSuffix(file, "THIRD_PARTY_LICENSES.md") {
			fragments = append(fragments, "Permission is hereby granted", "THE SOFTWARE IS PROVIDED")
		}
		for _, fragment := range fragments {
			if !strings.Contains(string(text), fragment) {
				t.Errorf("%s is missing %q", file, fragment)
			}
		}
	}
	raw, err := os.ReadFile("../../../mygo.json")
	must(t, err)
	var manifest struct {
		Resources []string `json:"resources"`
	}
	must(t, json.Unmarshal(raw, &manifest))
	for _, resource := range []string{"LICENSE", "NOTICE", "THIRD_PARTY_LICENSES.md"} {
		if !slices.Contains(manifest.Resources, resource) {
			t.Errorf("mygo.json is missing %s", resource)
		}
	}
}

func TestHTTPBridgePreservesMissingCodexModel(t *testing.T) {
	h := HTTPCompleter{Client: &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusBadGateway, Body: io.NopCloser(strings.NewReader(
			`{"error":{"code":"codex_model_unavailable","message":"private upstream detail"}}`))}, nil
	})}}
	for _, mode := range []string{"agent_bridge", "provider"} {
		_, err := h.Complete(t.Context(), CompletionRequest{
			GenerationConfig: map[string]any{"mode": mode, "endpoint": "http://127.0.0.1/v1", "model": "retired", "api_key": "local"},
			JSONSchema:       json.RawMessage(`{"type":"object"}`),
		})
		if err == nil || strings.Contains(err.Error(), "private upstream detail") ||
			(completionErrorCode(err) == "codex_model_unavailable") != (mode == "agent_bridge") {
			t.Errorf("%s returned %v", mode, err)
		}
	}
}

func TestHTTPCompleterPreservesNamespacedModelsAcrossProbeAndComplete(t *testing.T) {
	for _, tc := range []struct{ provider, model, envModel string }{
		{"custom", "deepseek/deepseek-chat", "openai/deepseek/deepseek-chat"},
		{"custom", "openai/gpt-4o", "openai/gpt-4o"},
		{"ollama", "qwen3:8b", "ollama_chat/qwen3:8b"},
	} {
		t.Run(tc.model, func(t *testing.T) {
			const endpoint = "http://localhost:11434"
			var models []string
			h := HTTPCompleter{Client: &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
				var payload map[string]any
				must(t, json.NewDecoder(req.Body).Decode(&payload))
				model, _ := payload["model"].(string)
				models = append(models, model)
				content := "OK"
				if format, ok := payload["response_format"].(map[string]any); ok {
					spec := format["json_schema"].(map[string]any)
					content = `{"ok":true,"summary":"Reserve port 8743 for the local catalog."}`
					if spec["name"] == "MemlaneNativeSchemaCheck" {
						props := spec["schema"].(map[string]any)["properties"].(map[string]any)
						nonce := props["proof"].(map[string]any)["enum"].([]any)[0]
						content = fmt.Sprintf(`{"proof":%q,"absent":null}`, nonce)
					}
				}
				body := fmt.Sprintf(`{"choices":[{"finish_reason":"stop","message":{"content":%q}}]}`, content)
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}}
			out, err := h.Probe(t.Context(), engine.ProbeRequest{Model: tc.model, GenerationMode: "provider", Environment: map[string]string{
				"LLM_MODEL": tc.envModel, "LLM_PROVIDER": tc.provider, "LLM_ENDPOINT": endpoint,
			}})
			must(t, err)
			if out.Status != "passed" {
				t.Fatal(out)
			}
			_, err = h.Complete(t.Context(), CompletionRequest{
				GenerationConfig: map[string]any{"mode": "provider", "provider": tc.provider, "model": tc.model, "endpoint": endpoint},
				Messages:         []CompletionMessage{{Role: "user", Content: "Reply with OK."}},
			})
			must(t, err)
			if !slices.Equal(models, []string{tc.model, tc.model, tc.model, tc.model}) {
				t.Fatal(models)
			}
		})
	}
}

func TestTurnHeaderPreservesLongAuditAnswerAndHeadTailClips(t *testing.T) {
	const opening = "审计范围"
	const conclusion = "结论：尚未修复"
	answerOfSize := func(size int) string {
		return opening + strings.Repeat("证", size-utf8.RuneCountInString(opening+conclusion)) + conclusion
	}
	answer := answerOfSize(5000)
	header := turnHeader(Turn{Request: "Review", FinalAnswer: answer})
	if !strings.Contains(header, "\nAssistant: "+answer+"\n") {
		t.Fatal("5,000-rune answer was modified")
	}

	header = turnHeader(Turn{Request: answerOfSize(10000), FinalAnswer: answerOfSize(10000)})
	question, answer, ok := strings.Cut(strings.TrimPrefix(header, "User: "), "\nAssistant: ")
	if !ok {
		t.Fatal("missing assistant header")
	}
	for _, block := range []struct {
		name, text string
		limit      int
	}{
		{"question", question, MaxQAQuestionRunes},
		{"answer", strings.TrimSuffix(answer, "\n"), MaxQAAnswerRunes},
	} {
		if !utf8.ValidString(block.text) || utf8.RuneCountInString(block.text) != block.limit ||
			!strings.HasPrefix(block.text, opening) || !strings.HasSuffix(block.text, conclusion) ||
			!strings.Contains(block.text, "\n...[truncated]...\n") {
			t.Errorf("%s did not preserve both ends within its rune budget", block.name)
		}
	}
}

func TestConflictReviewTrivialSubjectsCommitWithoutModelCalls(t *testing.T) {
	for _, failedSubject := range []string{"", "trivial", "deleted"} {
		t.Run("previously-failed="+failedSubject, func(t *testing.T) {
			e := openSlice2(t, Config{StorePath: t.TempDir(), Completer: completionFunc(func(_ context.Context, _ CompletionRequest) (string, error) {
				t.Fatal("trivial subject sent to the model")
				return "", nil
			})})
			doc := conflictDocument(t, e, "ds")
			edge := addConflictEdge(t, e, "ds", doc, "Service", "Port", "single fact")
			var expectedAnchor int
			must(t, e.store.Reader().QueryRow("SELECT seq FROM edges WHERE id=?", edge).Scan(&expectedAnchor))
			if failedSubject != "" {
				subjectID := "deleted-entity"
				if failedSubject == "trivial" {
					must(t, e.store.Reader().QueryRow("SELECT id FROM entities WHERE dataset_id='ds' AND name='Service'").Scan(&subjectID))
				}
				execSQL(t, e, "UPDATE datasets SET conflict_failed_entity_ids_json=? WHERE id='ds'", jsonList([]string{subjectID}))
			}
			execSQL(t, e, `UPDATE datasets SET conflict_last_error='old failure',conflict_next_retry_at='exhausted' WHERE id='ds'`)
			e.setConflictRetryCount("ds", 5)
			req := engine.ExtractRequest{Scope: engine.Scope{DatasetID: "ds"}, Mode: engine.ExtractModeConflictReview, AttemptID: "trivial"}
			out, err := e.Extract(t.Context(), req)
			must(t, err)
			var anchor, calls int
			var dirty bool
			var failed, lastError, retry, phase string
			must(t, e.store.Reader().QueryRow(`SELECT conflict_last_reviewed_seq,conflict_dirty,conflict_failed_entity_ids_json,
				conflict_last_error,conflict_next_retry_at FROM datasets WHERE id='ds'`).Scan(&anchor, &dirty, &failed, &lastError, &retry))
			must(t, e.store.Reader().QueryRow("SELECT phase,llm_calls FROM extract_attempts WHERE attempt_id=?", req.AttemptID).Scan(&phase, &calls))
			if !out.OK || out.ModelCalls != 0 || calls != 0 || phase != "committed" || anchor != expectedAnchor || dirty ||
				failed != "[]" || lastError != "" || retry != "" || e.conflictRetryCount("ds") != 0 {
				t.Fatal(out, calls, phase, anchor, dirty, failed, lastError, retry, e.conflictRetryCount("ds"))
			}
		})
	}
}

func TestConflictReviewOnlySendsEligibleSubjectsAndKeepsLateArrival(t *testing.T) {
	var e *Engine
	var doc engine.IngestResult
	var inputs []string
	e = openSlice2(t, Config{StorePath: t.TempDir(), Completer: completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
		input := req.Messages[1].Content
		inputs = append(inputs, input)
		if len(inputs) == 1 {
			addConflictEdge(t, e, "ds", doc, "Service", "LateEndpoint", "late fact")
		}
		return fmt.Sprintf(`{"reviewed_entity_ids":%s,"supersessions":[]}`, jsonList(reviewSubjects(input))), nil
	})})
	doc = conflictDocument(t, e, "ds")
	addConflictEdge(t, e, "ds", doc, "Service", "Old", "old fact")
	addConflictEdge(t, e, "ds", doc, "Service", "Current", "current fact")
	addConflictEdge(t, e, "ds", doc, "TrivialSource", "TrivialTarget", "isolated fact")
	var serviceID string
	var start int
	must(t, e.store.Reader().QueryRow("SELECT id FROM entities WHERE name='Service'").Scan(&serviceID))
	must(t, e.store.Reader().QueryRow("SELECT max(seq) FROM edges").Scan(&start))
	must(t, e.ReviewDatasetConflicts(t.Context(), "ds"))
	if len(inputs) != 1 || !slices.Equal(reviewSubjects(inputs[0]), []string{serviceID}) ||
		strings.Contains(inputs[0], "isolated fact") || strings.Contains(inputs[0], "late fact") {
		t.Fatal(inputs)
	}

	var dirty bool
	var anchor int
	var failed string
	must(t, e.store.Reader().QueryRow(`SELECT conflict_dirty,conflict_last_reviewed_seq,conflict_failed_entity_ids_json
		FROM datasets WHERE id='ds'`).Scan(&dirty, &anchor, &failed))
	if !dirty || anchor != start || failed != "[]" {
		t.Fatal(dirty, anchor, failed)
	}
	must(t, e.ReviewDatasetConflicts(t.Context(), "ds"))
	if len(inputs) != 2 || !strings.Contains(inputs[1], "late fact") {
		t.Fatal(inputs)
	}
	must(t, e.store.Reader().QueryRow("SELECT conflict_dirty FROM datasets WHERE id='ds'").Scan(&dirty))
	if dirty {
		t.Fatal("late arrival remained dirty after review")
	}
}

func TestConflictReviewMissingSubjectFromOneWindowRemainsFailed(t *testing.T) {
	calls := 0
	var serviceID string
	e := openSlice2(t, Config{StorePath: t.TempDir(), Completer: completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
		calls++
		subjects := reviewSubjects(req.Messages[1].Content)
		if !slices.Equal(subjects, []string{serviceID}) {
			t.Fatal(subjects)
		}
		if calls == 2 {
			subjects = []string{}
		}
		return fmt.Sprintf(`{"reviewed_entity_ids":%s,"supersessions":[]}`, jsonList(subjects)), nil
	})})
	doc := conflictDocument(t, e, "ds")
	for i := range maxReviewEdges + 1 {
		addConflictEdge(t, e, "ds", doc, "Service", fmt.Sprint("endpoint-", i), fmt.Sprint("fact-", i))
	}
	must(t, e.store.Reader().QueryRow("SELECT id FROM entities WHERE name='Service'").Scan(&serviceID))
	err := e.ReviewDatasetConflicts(t.Context(), "ds")
	if err == nil || err.Error() != "conflict_review_incomplete" {
		t.Fatal(err)
	}
	var failed string
	must(t, e.store.Reader().QueryRow("SELECT conflict_failed_entity_ids_json FROM datasets WHERE id='ds'").Scan(&failed))
	if calls != 3 || failed != jsonList([]string{serviceID}) {
		t.Fatal(calls, failed)
	}
}

func TestConflictReviewAutomaticGatePreservesRetryState(t *testing.T) {
	for _, retry := range []string{conflictRetryExhausted, time.Now().Add(time.Hour).UTC().Format(timestampLayout)} {
		t.Run(retry, func(t *testing.T) {
			calls := 0
			e := openSlice2(t, Config{StorePath: t.TempDir(), Completer: completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
				calls++
				return fmt.Sprintf(`{"reviewed_entity_ids":%s,"supersessions":[]}`, jsonList(reviewSubjects(req.Messages[1].Content))), nil
			})})
			doc := conflictDocument(t, e, "ds")
			addConflictEdge(t, e, "ds", doc, "Service", "Old", "old fact")
			addConflictEdge(t, e, "ds", doc, "Service", "Current", "current fact")
			var serviceID string
			must(t, e.store.Reader().QueryRow("SELECT id FROM entities WHERE name='Service'").Scan(&serviceID))
			lastError := "conflict_review_incomplete"
			if retry == conflictRetryExhausted {
				lastError = conflictExhaustedPrefix + lastError
			}
			execSQL(t, e, `UPDATE datasets SET conflict_failed_entity_ids_json=?,conflict_last_error=?,conflict_next_retry_at=? WHERE id='ds'`,
				jsonList([]string{serviceID}), lastError, retry)
			e.setConflictRetryCount("ds", 5)
			type datasetReviewState struct {
				dirty                       bool
				anchor                      int
				failed, err, retry, updated string
			}
			readState := func() (state datasetReviewState) {
				t.Helper()
				must(t, e.store.Reader().QueryRow(`SELECT conflict_dirty,conflict_last_reviewed_seq,
					conflict_failed_entity_ids_json,conflict_last_error,conflict_next_retry_at,conflict_updated_at
					FROM datasets WHERE id='ds'`).Scan(&state.dirty, &state.anchor, &state.failed, &state.err, &state.retry, &state.updated))
				return state
			}
			before := readState()
			must(t, e.reviewDatasetConflicts(t.Context(), "ds", true))
			req := engine.ExtractRequest{Scope: engine.Scope{DatasetID: "ds"}, Mode: engine.ExtractModeConflictReview,
				AttemptID: "automatic", AutomaticConflictReview: true}
			out, err := e.Extract(t.Context(), req)
			must(t, err)
			var phase string
			var recordedCalls int
			must(t, e.store.Reader().QueryRow("SELECT phase,llm_calls FROM extract_attempts WHERE attempt_id=?", req.AttemptID).Scan(&phase, &recordedCalls))
			if after := readState(); !out.OK || out.ModelCalls != 0 || calls != 0 || after != before ||
				phase != "committed" || recordedCalls != 0 || e.conflictRetryCount("ds") != 5 {
				t.Fatal(out, calls, before, after, phase, recordedCalls)
			}

			req.AutomaticConflictReview, req.AttemptID = false, "manual"
			out, err = e.Extract(t.Context(), req)
			must(t, err)
			if after := readState(); !out.OK || calls != 1 || out.ModelCalls != 1 || after.dirty ||
				after.failed != "[]" || after.err != "" || after.retry != "" || e.conflictRetryCount("ds") != 0 {
				t.Fatal(out, calls, after)
			}
		})
	}
}

func TestConflictReviewGroundingAndConflictingSuccessors(t *testing.T) {
	e := openTest(t, nil)
	doc := conflictDocument(t, e, "ds")
	old := addConflictEdge(t, e, "ds", doc, "Service", "Old", "old fact")
	left := addConflictEdge(t, e, "ds", doc, "Service", "Left", "left successor")
	right := addConflictEdge(t, e, "ds", doc, "Service", "Right", "right successor")
	other := addConflictEdge(t, e, "ds", doc, "Other", "Endpoint", "other fact")
	batch := []conflictSubject{
		{id: "service", facts: []conflictFact{{id: old}, {id: left}, {id: right}}},
		{id: "other", facts: []conflictFact{{id: other}}},
	}
	p := edgeSupersession{Old: old, New: left, Evidence: "dated handover", Confidence: .6}
	q := edgeSupersession{Old: old, New: right, Evidence: "alternative handover", Confidence: 1}
	response := normalizeConflictReview(conflictReview{
		Reviewed: []string{" e: service ", "service", " e: ", "e:other", "other"},
		Supersessions: []edgeSupersession{
			{Old: old, New: left, Evidence: "   ", Confidence: .9},
			{Old: old, New: left, Evidence: "too high", Confidence: 1.01},
			{Old: old, New: left, Evidence: "too low", Confidence: .59},
			{Old: old, New: left, Evidence: "non-finite", Confidence: math.NaN()},
			{Old: old, New: left, Evidence: "non-finite", Confidence: math.Inf(1)},
			{Old: old, New: other, Evidence: "cross subject", Confidence: .9},
			{Old: old, New: old, Evidence: "same edge", Confidence: .9},
			{Old: "", New: left, Evidence: "missing edge", Confidence: .9},
			{Old: "e:" + old, New: "e:" + left, Evidence: p.Evidence, Confidence: p.Confidence},
			p, q,
		},
	})
	if !slices.Equal(response.Reviewed, []string{"service", "other"}) {
		t.Fatal(response.Reviewed)
	}
	grounded := groundedSupersessions(batch, response)
	if !slices.Equal(grounded, []edgeSupersession{p, q}) {
		t.Fatal(grounded)
	}
	if unreviewed := groundedSupersessions(batch, conflictReview{Reviewed: []string{"other"}, Supersessions: []edgeSupersession{p}}); len(unreviewed) != 0 {
		t.Fatal(unreviewed)
	}
	write(t, e, func(tx *sql.Tx) error {
		return applySupersessions(t.Context(), tx, "ds", grounded)
	})
	var successor sql.NullString
	must(t, e.store.Reader().QueryRow("SELECT superseded_by FROM edges WHERE id=?", old).Scan(&successor))
	if successor.Valid {
		t.Fatal("applied a competing successor", successor)
	}
	write(t, e, func(tx *sql.Tx) error {
		return applySupersessions(t.Context(), tx, "ds", []edgeSupersession{
			{Old: old, New: left, Confidence: math.NaN()},
			{Old: old, New: right, Confidence: 2},
			{Old: old, New: right, Confidence: .59},
		})
	})
	must(t, e.store.Reader().QueryRow("SELECT superseded_by FROM edges WHERE id=?", old).Scan(&successor))
	if successor.Valid {
		t.Fatal("applied a proposal with invalid confidence", successor)
	}
}

func TestHTTPCompleterBridgeHeaderTimeoutSelection(t *testing.T) {
	h := NewHTTPCompleter()
	if h.Client != defaultCompletionClient {
		t.Fatal("constructor should use the default client")
	}
	transport := func(bridge bool) *http.Transport {
		return h.completionClient(bridge).Transport.(*http.Transport)
	}
	if got := transport(true).ResponseHeaderTimeout; got != 6*time.Minute {
		t.Fatal(got)
	}
	if got := transport(false).ResponseHeaderTimeout; got != 90*time.Second {
		t.Fatal(got)
	}
	var override = 12 * time.Second
	e := openSlice2(t, Config{StorePath: t.TempDir(), BridgeResponseHeaderTimeout: override})
	h = e.httpCompleter
	if transport(true).ResponseHeaderTimeout != override || transport(false).ResponseHeaderTimeout != 90*time.Second ||
		defaultBridgeCompletionClient.Transport.(*http.Transport).ResponseHeaderTimeout != 6*time.Minute {
		t.Fatal("default client override leaked across modes")
	}
	custom := &http.Transport{ResponseHeaderTimeout: time.Second}
	h.Client = &http.Client{Transport: custom}
	if got := transport(true); got == custom || got.ResponseHeaderTimeout != override ||
		transport(false) != custom || custom.ResponseHeaderTimeout != time.Second {
		t.Fatal("custom transport was not cloned exclusively for bridge requests")
	}
	opaque := transportFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("unexpected request") })
	h.Client.Transport = &opaque
	if h.completionClient(true).Transport != &opaque {
		t.Fatal("custom round tripper was replaced")
	}
}

func TestHTTPCompleterSanitizesBridgeErrorDetails(t *testing.T) {
	const validID = "abcdef0123456789abcdef0123456789"
	for _, tc := range []struct {
		code, requestID, message string
	}{
		{"antigravity_structured_output_missing", validID, "bridge_request_id=" + validID},
		{"codex_process_cleanup_unknown", strings.ToUpper(validID), ""},
		{"bridge_busy", validID, ""},
		{"private_internal_error", validID, ""},
	} {
		t.Run(tc.code, func(t *testing.T) {
			h := HTTPCompleter{Client: &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
				res := &http.Response{
					StatusCode: http.StatusBadGateway,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(fmt.Sprintf(`{"error":{"code":%q,"message":"private message"}}`, tc.code))),
				}
				res.Header.Set("X-Memlane-Bridge-Request-Id", tc.requestID)
				return res, nil
			})}}
			_, err := h.Complete(t.Context(), CompletionRequest{
				GenerationConfig: map[string]any{"mode": "agent_bridge", "endpoint": "http://127.0.0.1", "model": "local", "api_key": "local"},
			})
			if tc.code == "private_internal_error" {
				if err == nil || err.Error() != "completion HTTP status 502" {
					t.Fatal(err)
				}
				return
			}
			var actual *engine.EngineError
			if !errors.As(err, &actual) || actual.Code != tc.code || actual.StatusCode != http.StatusBadGateway || actual.Message != tc.message {
				t.Fatal(err)
			}
		})
	}
}
