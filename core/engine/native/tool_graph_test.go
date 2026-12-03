package native

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/engine"
)

const emptyToolGraph = `{"entities":[],"edges":[]}`

func openToolGraphTest(t *testing.T, complete completionFunc) (*Engine, string) {
	t.Helper()
	e := openSlice2(t, Config{DBPath: filepath.Join(t.TempDir(), NativeDBFilename), Completer: complete})
	return e, applyToolGraphTestModel(t, e)
}

func applyToolGraphTestModel(t *testing.T, e *Engine) string {
	t.Helper()
	model, err := e.ApplyModel(t.Context(), engine.ApplyModelRequest{OperationID: "test-model",
		GenerationConfig: map[string]any{"mode": "agent_bridge", "model": "tool-graph-test"}})
	must(t, err)
	return model.ModelDigest
}

func ingestToolGraphTrace(t *testing.T, e *Engine, scope engine.Scope, sid, path string) string {
	t.Helper()
	result, err := e.Ingest(t.Context(), engine.IngestRequest{Scope: scope, Kind: engine.IngestKindCaptureTrace,
		SourceMeta: engine.SourceMeta{SessionID: sid, ContextDate: "2026-12-01"},
		Content:    map[string]any{"origin_function": "Read", "method_params": map[string]any{"path": path, "command": "cat " + path}}})
	must(t, err)
	return result.EntryID
}

func toolGraphPreview(t *testing.T, e *Engine, req engine.ToolGraphPreviewRequest) engine.ToolGraphPreviewResult {
	t.Helper()
	out, err := e.PreviewToolGraph(t.Context(), req)
	must(t, err)
	if !out.OK {
		t.Fatalf("preview: %+v", out)
	}
	return out
}

func prepareToolGraphTestBatch(t *testing.T, e *Engine, req engine.ToolGraphBatchRequest) (engine.ToolGraphBatchRequest, engine.ToolGraphBatchResult) {
	t.Helper()
	req.Action = "prepare"
	res, err := e.ToolGraphBatch(t.Context(), req)
	must(t, err)
	if res.Token != req.Token || res.DatasetID != req.Scope.DatasetID || res.Outcome != "prepared" ||
		res.Batch == nil || res.DocumentID != res.Batch.DocumentID || res.Batch.ContentSHA256 != contentHash(res.Text) ||
		res.Batch.ContentMD5 != contentMD5(res.Text) || res.Batch.Offset != req.Offset || res.Batch.NextOffset != 0 {
		t.Fatalf("prepared receipt: %+v", res)
	}
	req.Action, req.Batch, req.Text, req.NodeSet = "run", res.Batch, res.Text, res.NodeSet
	return req, res
}

func runToolGraphTestBatch(t *testing.T, e *Engine, req engine.ToolGraphBatchRequest) engine.ToolGraphBatchResult {
	t.Helper()
	res, err := e.ToolGraphBatch(t.Context(), req)
	must(t, err)
	if res.Outcome != "completed" || !res.WatermarkConfirmed || res.PipelineRunID == "" ||
		res.Token != req.Token || res.DatasetID != req.Scope.DatasetID || res.DocumentID != req.Batch.DocumentID {
		t.Fatalf("completed receipt: %+v", res)
	}
	return res
}

func TestNativeSessionExtractionRechecksScopeAfterDatasetLock(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var prompts []string
	e, digest := openToolGraphTest(t, func(_ context.Context, req CompletionRequest) (string, error) {
		if req.SchemaName != "CodingDistillAndGraph" {
			return "", fmt.Errorf("unexpected schema %q", req.SchemaName)
		}
		prompt := req.Messages[1].Content
		prompts = append(prompts, prompt)
		_, claimed, _ := strings.Cut(prompt, "\nCLAIMED ENTRY IDS\n")
		return fmt.Sprintf(`{"lessons":[{"title":"Storage","statement":"Use SQLite WAL","why_learned":"Session evidence","lesson_type":"convention","state_key":"","source_entry_ids":%s,"source_phrases":[]}],"entities":[],"edges":[]}`, claimed), nil
	})
	scope := engine.Scope{DatasetID: "ds"}
	trace := ingestToolGraphTrace(t, e, scope, "s", "revoked-before-start.go")
	qa := qaCapture(t, e, "s", "2026-12-01")
	unlock, err := e.datasetLocks.acquire(ctx, scope.DatasetID)
	must(t, err)
	var releaseOnce atomic.Bool
	release := func() {
		if releaseOnce.CompareAndSwap(false, true) {
			unlock()
		}
	}
	defer release()
	revoked := errors.New("tool graph scope revoked")
	var disabled atomic.Bool
	waiting := make(chan struct{})
	finished := make(chan error, 1)
	req := extractionRequest("waiting-scope", trace, qa)
	req.ExpectedModelDigest, req.SessionIDs = digest, []string{"s"}
	req.OnEnginePhase = func(phase string) error {
		if phase == "engine_waiting" {
			close(waiting)
		}
		if phase == "engine_started" && disabled.Load() {
			return revoked
		}
		return nil
	}
	go func() {
		_, err := e.Extract(ctx, req)
		finished <- err
	}()
	select {
	case <-waiting:
	case err := <-finished:
		t.Fatalf("extraction exited before waiting: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	disabled.Store(true)
	release()
	select {
	case err := <-finished:
		if !errors.Is(err, revoked) {
			t.Fatalf("revoked extraction error = %v", err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var phase string
	var calls int
	must(t, e.store.Writer().QueryRowContext(ctx, `SELECT phase,llm_calls FROM extract_attempts WHERE attempt_id=?`, req.AttemptID).Scan(&phase, &calls))
	if phase != "failed" || calls != 0 || len(prompts) != 0 {
		t.Fatalf("revoked attempt: phase=%s calls=%d prompts=%v", phase, calls, prompts)
	}
	req.AttemptID, req.ExpectedEntryIDs, req.OnEnginePhase = "qa-only", []string{qa}, nil
	res, err := e.Extract(ctx, req)
	must(t, err)
	if !res.OK || !slices.Equal(res.CoveredEntryIDs, []string{qa}) || len(prompts) != 1 ||
		!strings.Contains(prompts[0], "How does Store use SQLite?") || strings.Contains(prompts[0], "revoked-before-start.go") {
		t.Fatalf("QA-only retry: result=%+v prompts=%v", res, prompts)
	}
}

func TestNativeToolGraphExcludesArchivedEntriesAcrossPreviewAndBatch(t *testing.T) {
	ctx := t.Context()
	var prompts []string
	e, digest := openToolGraphTest(t, func(_ context.Context, req CompletionRequest) (string, error) {
		if req.SchemaName != "GraphExtraction" {
			return "", fmt.Errorf("unexpected schema %q", req.SchemaName)
		}
		prompts = append(prompts, req.Messages[1].Content)
		return emptyToolGraph, nil
	})
	scope := engine.Scope{DatasetID: "ds"}
	archived := ingestToolGraphTrace(t, e, scope, "s", "archived-before-reenable.go")
	allowed := ingestToolGraphTrace(t, e, scope, "s", "authorized-after-reenable.go")
	req := engine.ToolGraphPreviewRequest{Scope: scope, SessionIDs: []string{"s"}, RequireSources: true,
		ExpectedEntryIDs: []string{allowed, archived}, ExcludedEntryIDs: []string{archived}}
	preview := toolGraphPreview(t, e, req)
	if len(preview.Sessions) != 1 || preview.Sessions[0].Total != 1 || preview.ToolSteps != 1 ||
		len(preview.EntryCoverage) != 1 || preview.EntryCoverage[allowed] {
		t.Fatalf("filtered preview: %+v", preview)
	}
	review := preview.Sessions[0]
	batch, prepared := prepareToolGraphTestBatch(t, e, engine.ToolGraphBatchRequest{
		Scope: scope, Review: review, ExcludedEntryIDs: req.ExcludedEntryIDs, OperationID: "automatic",
		Token: "automatic-batch", ExpectedModelDigest: digest,
	})
	if !strings.Contains(prepared.Text, "authorized-after-reenable.go") || strings.Contains(prepared.Text, "archived-before-reenable.go") {
		t.Fatalf("filtered batch text: %s", prepared.Text)
	}
	runToolGraphTestBatch(t, e, batch)
	req.ReviewedScope = []engine.ToolGraphSessionPreview{review}
	after := toolGraphPreview(t, e, req)
	if !after.EntryCoverage[allowed] || len(after.EntryCoverage) != 1 ||
		len(after.CoveredReviewed) != 1 || after.CoveredReviewed[0].Prefix != review.Prefix ||
		after.CoveredReviewed[0].Persisted != review.Total || len(prompts) != 1 ||
		!strings.Contains(prompts[0], "authorized-after-reenable.go") || strings.Contains(prompts[0], "archived-before-reenable.go") {
		t.Fatalf("filtered coverage: %+v, prompts=%v", after, prompts)
	}
	req.ExcludedEntryIDs, req.ReviewedScope = nil, nil
	manual := toolGraphPreview(t, e, req)
	if len(manual.Sessions) != 1 || manual.Sessions[0].Total != 2 || len(manual.EntryCoverage) != 2 ||
		manual.EntryCoverage[archived] || !manual.EntryCoverage[allowed] {
		t.Fatalf("manual preview lost archived source: %+v", manual)
	}
	var state string
	must(t, e.store.Writer().QueryRowContext(ctx, `SELECT tool_graph_state FROM raw_entries WHERE id=?`, archived).Scan(&state))
	if state != ToolGraphStatePending {
		t.Fatalf("archived trace watermark changed: %s", state)
	}
}

func TestNativeToolGraphBatchLifecycleAndIndependentCoverage(t *testing.T) {
	ctx := t.Context()
	var calls atomic.Int32
	e, digest := openToolGraphTest(t, func(_ context.Context, req CompletionRequest) (string, error) {
		switch req.SchemaName {
		case "CodingDistillAndGraph":
			_, claimed, _ := strings.Cut(req.Messages[1].Content, "\nCLAIMED ENTRY IDS\n")
			return fmt.Sprintf(`{"lessons":[{"title":"Storage","statement":"Use WAL for writes","why_learned":"Tool evidence","lesson_type":"convention","state_key":"","source_entry_ids":%s,"source_phrases":[]}],"entities":[],"edges":[]}`, claimed), nil
		case "GraphExtraction":
			calls.Add(1)
			return "{" + graphJSON("") + "}", nil
		case "ConflictReview":
			return `{"reviewed_entity_ids":[],"supersessions":[]}`, nil
		default:
			return "", fmt.Errorf("unexpected schema %q", req.SchemaName)
		}
	})
	scope := engine.Scope{DatasetID: "ds"}
	old := ingestToolGraphTrace(t, e, scope, "s", "old.go")
	qa := qaCapture(t, e, "s", "2026-12-01")
	session := extractionRequest("session-distill", old, qa)
	session.SessionIDs = []string{"s"}
	extracted, err := e.Extract(ctx, session)
	must(t, err)
	if !slices.Contains(extracted.CoveredEntryIDs, old) || outcome(t, e, old) != string(DistillAccepted) {
		t.Fatalf("session extraction did not accept trace: %+v", extracted)
	}
	fresh := ingestToolGraphTrace(t, e, scope, "s", "storage.go")
	var oldAttempt, oldDistilledAt string
	must(t, e.store.Reader().QueryRowContext(ctx, "SELECT last_attempt_id,distilled_at FROM raw_entries WHERE id=?", old).Scan(&oldAttempt, &oldDistilledAt))
	preview := toolGraphPreview(t, e, engine.ToolGraphPreviewRequest{Scope: scope})
	if preview.SessionCount != 1 || preview.ToolSteps != 2 || preview.Sessions[0].Persisted != 0 {
		t.Fatalf("distilled trace missing from tool graph: %+v", preview)
	}
	review := preview.Sessions[0]
	req, prepared := prepareToolGraphTestBatch(t, e, engine.ToolGraphBatchRequest{
		Scope: scope, Review: review, Token: "batch-token", OperationID: "operation", ExpectedModelDigest: digest,
	})
	if !strings.Contains(prepared.Text, "[entry_id="+old+"]") || !strings.Contains(prepared.Text, "[entry_id="+fresh+"]") {
		t.Fatal(prepared.Text)
	}
	done := runToolGraphTestBatch(t, e, req)
	req.Text = "" // The durable intent is replayed without in-memory text.
	replay := runToolGraphTestBatch(t, e, req)
	if replay.PipelineRunID != done.PipelineRunID || calls.Load() != 1 {
		t.Fatalf("batch replay: %+v, graph calls=%d", replay, calls.Load())
	}
	item, err := e.GetItem(ctx, scope, done.DocumentID)
	must(t, err)
	if !strings.Contains(item.Content, "Store uses SQLite.") || !strings.Contains(item.Content, "storage.go") {
		t.Fatalf("tool graph document: %+v", item)
	}
	hits, err := e.Search(ctx, engine.SearchRequest{Scopes: []engine.Scope{scope}, Query: "SQLite", Mode: engine.SearchModeChunks,
		Filters: engine.SearchFilters{NodeSets: []string{"tool_graph"}}})
	must(t, err)
	if !slices.ContainsFunc(hits.Hits, func(hit engine.SearchHit) bool { return hit.DocumentID == done.DocumentID }) {
		t.Fatalf("tool graph document missing from FTS: %+v", hits)
	}
	graph, err := e.Graph(ctx, engine.GraphRequest{Scope: scope})
	must(t, err)
	if !slices.ContainsFunc(graph.Nodes, func(n engine.GraphNode) bool { return n.Label == "SQLite" }) ||
		!slices.ContainsFunc(graph.Edges, func(edge engine.GraphEdge) bool { return edge.Relationship == "uses" }) {
		t.Fatalf("tool graph: %+v", graph)
	}
	runs, err := e.ListPipelineRuns(ctx, engine.PipelineRunsQuery{DatasetID: scope.DatasetID})
	must(t, err)
	if !slices.ContainsFunc(runs, func(run engine.PipelineRun) bool {
		return run.Kind == "tool_graph" && run.PipelineRunID == done.PipelineRunID && run.Status == "committed"
	}) {
		t.Fatalf("pipeline runs: %+v", runs)
	}
	confirmed, err := e.ConfirmSessionEntryCoverage(ctx, extractionRequest("", old, fresh))
	must(t, err)
	var attempt, distilledAt string
	must(t, e.store.Reader().QueryRowContext(ctx, "SELECT last_attempt_id,distilled_at FROM raw_entries WHERE id=?", old).Scan(&attempt, &distilledAt))
	if !slices.Equal(confirmed, []string{old}) || outcome(t, e, fresh) != string(DistillPending) ||
		outcome(t, e, old) != string(DistillAccepted) || attempt != oldAttempt || distilledAt != oldDistilledAt {
		t.Fatalf("tool graph changed session coverage: confirmed=%v attempt=%q distilled=%q", confirmed, attempt, distilledAt)
	}
	preview = toolGraphPreview(t, e, engine.ToolGraphPreviewRequest{Scope: scope, RequireSources: true})
	if preview.SessionCount != 0 || preview.ToolSteps != 0 || len(preview.Sessions) != 1 || preview.Sessions[0].Pending != 0 {
		t.Fatalf("completed preview: %+v", preview)
	}
	exhausted, err := e.ToolGraphBatch(ctx, engine.ToolGraphBatchRequest{Scope: scope, Review: review, Action: "prepare"})
	must(t, err)
	if exhausted.Outcome != "exhausted" || exhausted.Batch != nil {
		t.Fatalf("exhausted receipt: %+v", exhausted)
	}
	req.Action = "cleanup"
	clean, err := e.ToolGraphBatch(ctx, req)
	must(t, err)
	if clean.Outcome != "completed" || !clean.WatermarkConfirmed || !json.Valid(clean.CleanupReceipt) || clean.PipelineRunID != done.PipelineRunID {
		t.Fatalf("confirmed cleanup: %+v", clean)
	}
}

func TestNativeToolGraphMultiBatchAndEmptyGraph(t *testing.T) {
	for _, test := range []struct {
		name, path string
		firstCount int
	}{
		{"trace limit", "storage.go", toolGraphBatchMaxTraces},
		{"byte limit", strings.Repeat("界", 160), 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls int
			e, digest := openToolGraphTest(t, func(context.Context, CompletionRequest) (string, error) {
				calls++
				return emptyToolGraph, nil
			})
			scope := engine.Scope{DatasetID: "ds"}
			var ids []string
			for range toolGraphBatchMaxTraces + 4 {
				ids = append(ids, ingestToolGraphTrace(t, e, scope, "s", test.path))
			}
			preview := toolGraphPreview(t, e, engine.ToolGraphPreviewRequest{Scope: scope})
			req := engine.ToolGraphBatchRequest{Scope: scope, Review: preview.Sessions[0], ExpectedModelDigest: digest, OperationID: "multi"}
			for start := 0; start < len(ids); {
				batch, res := prepareToolGraphTestBatch(t, e, req)
				if batch.Batch.Start != start || batch.Batch.End <= start || batch.Batch.End-start > toolGraphBatchMaxTraces ||
					len(res.Text) > toolGraphBatchMaxBytes ||
					start == 0 && test.firstCount > 0 && batch.Batch.End != test.firstCount ||
					start == 0 && test.firstCount == 0 && batch.Batch.End >= toolGraphBatchMaxTraces {
					t.Fatalf("batch start=%d: %+v bytes=%d", start, batch.Batch, len(res.Text))
				}
				runToolGraphTestBatch(t, e, batch)
				_, err := e.GetItem(t.Context(), scope, batch.Batch.DocumentID)
				expectError(t, err, engine.ErrNotFound)
				start = batch.Batch.End
			}
			var skipped int
			must(t, e.store.Reader().QueryRow("SELECT count(*) FROM raw_entries WHERE tool_graph_state='skipped'").Scan(&skipped))
			after := toolGraphPreview(t, e, engine.ToolGraphPreviewRequest{Scope: scope, ExpectedEntryIDs: ids})
			if calls < 2 || after.ToolSteps != 0 || len(after.EntryCoverage) != len(ids) || skipped != len(ids) {
				t.Fatalf("empty batches: calls=%d skipped=%d preview=%+v", calls, skipped, after)
			}
		})
	}
}

func TestNativeToolGraphCleanupRollsBackUnconfirmedBatch(t *testing.T) {
	ctx := t.Context()
	modelErr := errors.New("model failed")
	e, digest := openToolGraphTest(t, func(context.Context, CompletionRequest) (string, error) { return "", modelErr })
	scope := engine.Scope{DatasetID: "ds"}
	id := ingestToolGraphTrace(t, e, scope, "s", "storage.go")
	preview := toolGraphPreview(t, e, engine.ToolGraphPreviewRequest{Scope: scope})
	req, _ := prepareToolGraphTestBatch(t, e, engine.ToolGraphBatchRequest{
		Scope: scope, Review: preview.Sessions[0], ExpectedModelDigest: digest, OperationID: "cleanup", Token: "token",
	})
	_, err := e.ToolGraphBatch(ctx, req)
	expectError(t, err, modelErr)
	var state, phase string
	must(t, e.store.Reader().QueryRow("SELECT tool_graph_state FROM raw_entries WHERE id=?", id).Scan(&state))
	must(t, e.store.Reader().QueryRow("SELECT phase FROM extract_attempts WHERE mode='tool_graph'").Scan(&phase))
	if state != ToolGraphStateStaged || phase != "failed" {
		t.Fatalf("failed batch: state=%s phase=%s", state, phase)
	}
	// Simulate remnants from an interrupted implementation that stored data before confirming it.
	var graph graphOutput
	must(t, json.Unmarshal([]byte("{"+graphJSON("")+"}"), &graph))
	must(t, e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
		return e.storeToolGraphDocument(ctx, tx, req, toolGraphBatchInput{text: req.Text, date: "2026-12-01"}, graph, nowText())
	}))

	doc := req.Batch.DocumentID
	req.Action, req.Batch = "cleanup", &engine.ToolGraphBatch{DocumentID: doc}
	receipt, err := e.ToolGraphBatch(ctx, req)
	must(t, err)
	var body map[string]any
	must(t, json.Unmarshal(receipt.CleanupReceipt, &body))
	if receipt.Outcome != "deleted" || receipt.DocumentID != doc || receipt.Token != req.Token || receipt.DatasetID != scope.DatasetID ||
		body["status"] != "deleted" || body["data_id"] != doc || body["data_remaining"] != false ||
		body["reverted_traces"] != float64(1) || body["deleted_document"] != true {
		t.Fatalf("cleanup: %+v %s", receipt, receipt.CleanupReceipt)
	}
	var op, ref string
	must(t, e.store.Reader().QueryRow("SELECT tool_graph_state,tool_graph_doc_id,tool_graph_op_id FROM raw_entries WHERE id=?", id).Scan(&state, &ref, &op))
	if state != ToolGraphStatePending || ref != "" || op != "" {
		t.Fatalf("restored state=%s doc=%q op=%q", state, ref, op)
	}
	for _, query := range []string{
		"SELECT count(*) FROM documents WHERE id=?",
		"SELECT count(*) FROM chunks WHERE document_id=?",
		"SELECT count(*) FROM edge_sources WHERE document_id=?",
	} {
		var count int
		must(t, e.store.Reader().QueryRow(query, doc).Scan(&count))
		if count != 0 {
			t.Fatalf("remnant after cleanup: %s: %d", query, count)
		}
	}
	receipt, err = e.ToolGraphBatch(ctx, req)
	must(t, err)
	if receipt.Outcome != "absent" || !json.Valid(receipt.CleanupReceipt) {
		t.Fatalf("repeated cleanup: %+v", receipt)
	}
}

func TestNativeToolGraphCleanupPreservesCommittedBatchAfterCacheDeletion(t *testing.T) {
	ctx := t.Context()
	e, digest := openToolGraphTest(t, func(_ context.Context, req CompletionRequest) (string, error) {
		switch req.SchemaName {
		case "GraphExtraction":
			return "{" + graphJSON("") + "}", nil
		case "ConflictReview":
			return `{"reviewed_entity_ids":[],"supersessions":[]}`, nil
		default:
			return "", fmt.Errorf("unexpected schema %q", req.SchemaName)
		}
	})
	scope := engine.Scope{DatasetID: "ds"}
	id := ingestToolGraphTrace(t, e, scope, "s", "storage.go")
	preview := toolGraphPreview(t, e, engine.ToolGraphPreviewRequest{Scope: scope})
	req, _ := prepareToolGraphTestBatch(t, e, engine.ToolGraphBatchRequest{
		Scope: scope, Review: preview.Sessions[0], ExpectedModelDigest: digest, OperationID: "cleanup",
	})
	done := runToolGraphTestBatch(t, e, req)
	must(t, e.DeleteSessionCache(ctx, scope, "s"))
	expectError(t, e.store.Reader().QueryRowContext(ctx, "SELECT id FROM raw_entries WHERE id=?", id).Scan(&id), sql.ErrNoRows)

	req.Action = "cleanup"
	clean, err := e.ToolGraphBatch(ctx, req)
	must(t, err)
	if clean.Outcome != "completed" || !clean.WatermarkConfirmed || clean.PipelineRunID != done.PipelineRunID || !json.Valid(clean.CleanupReceipt) {
		t.Fatalf("cleanup after cache deletion: %+v", clean)
	}
	_, err = e.GetItem(ctx, scope, done.DocumentID)
	must(t, err)
}

func TestNativeToolGraphPreviewProofsUseScopedTracePrefixes(t *testing.T) {
	e, digest := openToolGraphTest(t, func(context.Context, CompletionRequest) (string, error) { return emptyToolGraph, nil })
	scope := engine.Scope{DatasetID: "ds", UserID: "owner"}
	id := ingestToolGraphTrace(t, e, scope, "a", "indexed.go")
	other := ingestToolGraphTrace(t, e, engine.Scope{DatasetID: "ds", UserID: "other"}, "a", "private.go")
	pending := ingestToolGraphTrace(t, e, scope, "b", "pending.go")
	first := toolGraphPreview(t, e, engine.ToolGraphPreviewRequest{Scope: scope})
	if len(first.Sessions) != 2 || first.Sessions[0].SessionID != "a" || first.Sessions[1].SessionID != "b" {
		t.Fatalf("ordered owner scope: %+v", first)
	}
	review := first.Sessions[0]
	batch, _ := prepareToolGraphTestBatch(t, e, engine.ToolGraphBatchRequest{Scope: scope, Review: review, ExpectedModelDigest: digest})
	runToolGraphTestBatch(t, e, batch)
	tail := ingestToolGraphTrace(t, e, scope, "a", "tail.go")
	req := engine.ToolGraphPreviewRequest{Scope: scope, SessionIDs: []string{"a"},
		ReviewedScope:    []engine.ToolGraphSessionPreview{review, review, first.Sessions[1]},
		ExpectedEntryIDs: []string{id, tail, other, pending, "missing"}}
	after := toolGraphPreview(t, e, req)
	if len(after.EntryCoverage) != 2 || !after.EntryCoverage[id] || after.EntryCoverage[tail] ||
		len(after.CoveredReviewed) != 1 || after.CoveredReviewed[0].Prefix != review.Prefix ||
		after.CoveredReviewed[0].Persisted != 1 || after.CoveredReviewed[0].Pending != 0 ||
		after.ToolSteps != 1 {
		t.Fatalf("owner and prefix coverage: %+v", after)
	}
	if _, present := after.EntryCoverage[tail]; !present {
		t.Fatal("uncovered trace is missing from coverage")
	}
	req.SessionIDs = []string{"b"}
	if got := toolGraphPreview(t, e, req); len(got.CoveredReviewed) != 1 || got.CoveredReviewed[0].SessionID != "a" {
		t.Fatalf("review outside requested sessions: %+v", got)
	}
	execSQL(t, e, "UPDATE raw_entries SET content_hash='changed' WHERE id=?", id)
	if got := toolGraphPreview(t, e, req); len(got.CoveredReviewed) != 0 {
		t.Fatalf("drifted prefix confirmed: %+v", got)
	}
	_, err := e.ToolGraphBatch(t.Context(), engine.ToolGraphBatchRequest{Scope: scope, Review: review, Action: "prepare"})
	var conflict *engine.EngineError
	if !errors.As(err, &conflict) || conflict.StatusCode != 409 || conflict.Code != "tool_graph_scope_changed" {
		t.Fatalf("drifted prepare: %v", err)
	}
	none := toolGraphPreview(t, e, engine.ToolGraphPreviewRequest{Scope: engine.Scope{DatasetID: "missing"}, ExpectedEntryIDs: []string{id}})
	if none.Sessions == nil || len(none.Sessions) != 0 || none.EntryCoverage == nil || len(none.EntryCoverage) != 0 {
		t.Fatalf("empty dataset: %+v", none)
	}
}

func TestNativeToolGraphDirectExtract(t *testing.T) {
	ctx := t.Context()
	var fail atomic.Bool
	modelErr := errors.New("failed after staging")
	e, digest := openToolGraphTest(t, func(_ context.Context, req CompletionRequest) (string, error) {
		if req.SchemaName == "ConflictReview" {
			return `{"reviewed_entity_ids":[],"supersessions":[]}`, nil
		}
		if req.SchemaName != "GraphExtraction" || !strings.Contains(req.Messages[1].Content, "OUTPUT LANGUAGE: English") {
			return "", fmt.Errorf("unexpected completion: %+v", req)
		}
		if fail.Load() {
			return "", modelErr
		}
		return "{" + graphJSON("") + "}", nil
	})
	scope := engine.Scope{DatasetID: "ds"}
	id := ingestToolGraphTrace(t, e, scope, "s", "storage.go")
	req := engine.ExtractRequest{Scope: scope, Mode: engine.ExtractModeToolGraph, SessionIDs: []string{"s"},
		ExpectedEntryIDs: []string{id}, ExpectedModelDigest: "different-model", OutputLanguage: "English"}
	var phases []string
	req.OnDispatched = func() error { phases = append(phases, "dispatched"); return nil }
	req.OnEnginePhase = func(phase string) error { phases = append(phases, phase); return nil }
	_, err := e.Extract(ctx, req)
	expectError(t, err, engine.ErrModelDigestMismatch)
	if len(phases) != 0 {
		t.Fatalf("mismatched request dispatched: %v", phases)
	}
	req.ExpectedModelDigest = digest
	req.ExpectedEntryIDs = []string{"missing"}
	_, err = e.Extract(ctx, req)
	expectError(t, err, engine.ErrNotFound)

	req.ExpectedEntryIDs = []string{id}
	req.ToolGraphScope = toolGraphPreview(t, e, engine.ToolGraphPreviewRequest{Scope: scope}).Sessions
	tail := ingestToolGraphTrace(t, e, scope, "s", "later.go")
	phases = nil
	result, err := e.Extract(ctx, req)
	must(t, err)
	if !result.OK || result.ModelDigest != digest || result.PipelineRunID == "" || len(result.TouchedDocIDs) != 1 ||
		!slices.Equal(result.CoveredEntryIDs, []string{id}) || !slices.Equal(phases, []string{"dispatched", "engine_waiting", "engine_started"}) {
		t.Fatalf("direct extraction: %+v phases=%v", result, phases)
	}
	req.ToolGraphScope = nil
	req.ExpectedEntryIDs = []string{tail}
	fail.Store(true)
	_, err = e.Extract(ctx, req)
	expectError(t, err, modelErr)
	var state string
	must(t, e.store.Reader().QueryRowContext(ctx, "SELECT tool_graph_state FROM raw_entries WHERE id=?", tail).Scan(&state))
	if state != ToolGraphStatePending {
		t.Fatalf("direct failure left %s trace", state)
	}
}

func TestNativeToolGraphEntityOnlyDocumentDeletion(t *testing.T) {
	for _, name := range []string{"delete entity-only document", "delete another document first"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			e, digest := openToolGraphTest(t, func(_ context.Context, req CompletionRequest) (string, error) {
				switch req.SchemaName {
				case "GraphExtraction":
					if strings.Contains(req.Messages[1].Content, "solo.go") {
						return `{"entities":[{"name":"SoloEntity","entity_type":"component","summary":"","aliases":[]}],"edges":[]}`, nil
					}
					return `{"entities":[{"name":"Alpha","entity_type":"component","summary":"","aliases":[]},
{"name":"Beta","entity_type":"component","summary":"","aliases":[]}],
"edges":[{"src_name":"Alpha","src_type":"component","dst_name":"Beta","dst_type":"component","rel":"uses","fact_text":"Alpha uses Beta."}]}`, nil
				case "ConflictReview":
					return `{"reviewed_entity_ids":[],"supersessions":[]}`, nil
				default:
					return "", fmt.Errorf("unexpected schema %q", req.SchemaName)
				}
			})
			scope := engine.Scope{DatasetID: "ds"}
			ingestToolGraphTrace(t, e, scope, "solo", "solo.go")
			preview := toolGraphPreview(t, e, engine.ToolGraphPreviewRequest{Scope: scope})
			req, _ := prepareToolGraphTestBatch(t, e, engine.ToolGraphBatchRequest{
				Scope: scope, Review: preview.Sessions[0], OperationID: "solo", ExpectedModelDigest: digest,
			})
			solo := runToolGraphTestBatch(t, e, req)
			assertToolGraphEntities(t, e, scope, 0, "SoloEntity")

			if name == "delete another document first" {
				other := ingestDoc(t, e, scope.DatasetID, "Alpha uses Beta.", map[string]any{"kind": "memory"})
				_, err := e.Extract(ctx, engine.ExtractRequest{
					Scope: scope, Mode: engine.ExtractModeDocuments, DocIDs: []string{other.DocumentID}, ExpectedModelDigest: digest,
				})
				must(t, err)
				assertToolGraphEntities(t, e, scope, 1, "Alpha", "Beta", "SoloEntity")
				must(t, e.DeleteItem(ctx, scope, other.DocumentID))
				assertToolGraphEntities(t, e, scope, 0, "SoloEntity")
			}
			must(t, e.DeleteItem(ctx, scope, solo.DocumentID))
			assertToolGraphEntities(t, e, scope, 0)
		})
	}
}

func assertToolGraphEntities(t *testing.T, e *Engine, scope engine.Scope, edgeCount int, want ...string) {
	t.Helper()
	ctx := t.Context()
	graph, err := e.Graph(ctx, engine.GraphRequest{Scope: scope})
	must(t, err)
	var names []string
	for _, node := range graph.Nodes {
		if strings.HasPrefix(node.ID, "ent:") {
			names = append(names, node.Label)
		}
	}
	slices.Sort(names)
	var semanticEdges int
	for _, edge := range graph.Edges {
		if strings.HasPrefix(edge.ID, "edge:") {
			semanticEdges++
		}
	}
	if !slices.Equal(names, want) || semanticEdges != edgeCount {
		t.Fatalf("Graph entities=%v edges=%d, want entities=%v edges=%d", names, semanticEdges, want, edgeCount)
	}
	rows, err := e.store.Reader().QueryContext(ctx, "SELECT name FROM entities WHERE dataset_id=? ORDER BY name", scope.DatasetID)
	must(t, err)
	stored, err := collectRows(rows, func(rows *sql.Rows) (name string, err error) {
		err = rows.Scan(&name)
		return name, err
	})
	must(t, err)
	if !slices.Equal(stored, want) {
		t.Fatalf("stored entities=%v, want %v", stored, want)
	}
}

func completeStorageToolGraph(_ context.Context, req CompletionRequest) (string, error) {
	switch req.SchemaName {
	case "GraphExtraction":
		return "{" + graphJSON("") + "}", nil
	case "ConflictReview":
		return `{"reviewed_entity_ids":[],"supersessions":[]}`, nil
	default:
		return "", fmt.Errorf("unexpected schema %q", req.SchemaName)
	}
}

func TestNativeToolGraphPreservesTraceNodeSets(t *testing.T) {
	for _, path := range []string{"prepared", "replayed intent", "direct extract"} {
		t.Run(path, func(t *testing.T) {
			ctx := t.Context()
			e, digest := openToolGraphTest(t, completeStorageToolGraph)
			scope := engine.Scope{DatasetID: "ds"}
			_, err := e.Ingest(ctx, engine.IngestRequest{Scope: scope, Kind: engine.IngestKindCaptureTrace,
				SourceMeta: engine.SourceMeta{SessionID: "s", ContextDate: "2026-12-01", NodeSet: []string{"feature-auth", "sprint-4", " feature-auth ", " "}},
				Content: map[string]any{
					"origin_function": "Read", "method_params": map[string]any{"path": "storage.go"}, "node_sets": " backend ",
				},
			})
			must(t, err)
			capture(t, e, scope.DatasetID, scope.UserID, "s", engine.IngestKindCaptureTrace, map[string]any{
				"origin_function": "Read", "method_params": map[string]any{"path": "router.go"},
				"node_sets": []any{"sprint-4", " routing ", 1},
			})
			ingestToolGraphTrace(t, e, scope, "s", "untagged.go")
			want := []string{"tool_graph", "feature-auth", "sprint-4", "backend", "routing"}
			preview := toolGraphPreview(t, e, engine.ToolGraphPreviewRequest{Scope: scope})
			req, prepared := prepareToolGraphTestBatch(t, e, engine.ToolGraphBatchRequest{
				Scope: scope, Review: preview.Sessions[0], OperationID: "tags", ExpectedModelDigest: digest,
			})
			if !slices.Equal(prepared.NodeSet, want) {
				t.Fatalf("prepared node sets=%v, want %v", prepared.NodeSet, want)
			}

			var docID string
			switch path {
			case "prepared":
				req.NodeSet = append(req.NodeSet, " supplemental ", "tool_graph", "")
				want = append(want, "supplemental")
				docID = runToolGraphTestBatch(t, e, req).DocumentID
			case "replayed intent":
				intent, err := json.Marshal(req)
				must(t, err)
				var replay engine.ToolGraphBatchRequest
				must(t, json.Unmarshal(intent, &replay))
				docID = runToolGraphTestBatch(t, e, replay).DocumentID
			case "direct extract":
				result, err := e.Extract(ctx, engine.ExtractRequest{
					Scope: scope, Mode: engine.ExtractModeToolGraph, SessionIDs: []string{"s"}, ExpectedModelDigest: digest,
				})
				must(t, err)
				if !result.OK || !slices.Equal(result.TouchedDocIDs, []string{req.Batch.DocumentID}) {
					t.Fatalf("direct extraction: %+v", result)
				}
				docID = result.TouchedDocIDs[0]
			}

			var raw string
			must(t, e.store.Reader().QueryRowContext(ctx, "SELECT metadata_json FROM documents WHERE dataset_id=? AND id=?", scope.DatasetID, docID).Scan(&raw))
			meta, err := objectJSON(raw)
			must(t, err)
			if got := listField(meta, "node_set"); !slices.Equal(got, want) {
				t.Fatalf("document node sets=%v, want %v", got, want)
			}
			hits, err := e.Search(ctx, engine.SearchRequest{Scopes: []engine.Scope{scope}, Query: "SQLite", Mode: engine.SearchModeChunks,
				Filters: engine.SearchFilters{NodeSets: []string{"feature-auth"}}})
			must(t, err)
			if !slices.ContainsFunc(hits.Hits, func(hit engine.SearchHit) bool { return hit.DocumentID == docID }) {
				t.Fatalf("filtered search omitted ToolGraph document %q: %+v", docID, hits)
			}
		})
	}
}

func TestNativeToolGraphDirectExtractRecoversStagedTracesAfterRestart(t *testing.T) {
	ctx := t.Context()
	complete := completionFunc(func(ctx context.Context, req CompletionRequest) (string, error) {
		if req.SchemaName == "GraphExtraction" && strings.Contains(req.Messages[1].Content, "skip.go") {
			return emptyToolGraph, nil
		}
		return completeStorageToolGraph(ctx, req)
	})
	e, digest := openToolGraphTest(t, complete)
	scope := engine.Scope{DatasetID: "ds"}
	indexed := ingestToolGraphTrace(t, e, scope, "indexed", "indexed.go")
	skipped := ingestToolGraphTrace(t, e, scope, "skipped", "skip.go")
	_, err := e.Extract(ctx, engine.ExtractRequest{
		Scope: scope, Mode: engine.ExtractModeToolGraph, SessionIDs: []string{"indexed", "skipped"}, ExpectedModelDigest: digest,
	})
	must(t, err)
	staged := ingestToolGraphTrace(t, e, scope, "interrupted", "first.go")
	preview := toolGraphPreview(t, e, engine.ToolGraphPreviewRequest{Scope: scope, SessionIDs: []string{"interrupted"}})
	intent, _ := prepareToolGraphTestBatch(t, e, engine.ToolGraphBatchRequest{Scope: scope, Review: preview.Sessions[0]})
	intent.OperationID = "direct:" + intent.Batch.DocumentID
	stageReceipt := toolGraphBatchResult(intent)
	input, err := e.readToolGraphBatch(ctx, intent, &stageReceipt)
	must(t, err)
	// Persist the same state an interrupted direct extraction leaves before the model returns.
	must(t, e.stageToolGraphBatch(ctx, intent, modelSnapshot{ModelRuntimeSnapshot: ModelRuntimeSnapshot{ModelDigest: digest}}, input, "interrupted-run"))
	assertToolGraphTraceState(t, e, staged, ToolGraphStateStaged, intent.Batch.DocumentID, intent.OperationID)

	path := filepath.Join(e.path, NativeDBFilename)
	must(t, e.Close())
	e = openSlice2(t, Config{DBPath: path, Completer: complete})
	assertToolGraphTraceState(t, e, staged, ToolGraphStatePending, "", "")
	var phase, errorClass string
	must(t, e.store.Reader().QueryRowContext(ctx, "SELECT phase,error_class FROM extract_attempts WHERE attempt_id=?",
		toolGraphAttemptID(intent.Batch.DocumentID)).Scan(&phase, &errorClass))
	if phase != "failed" || errorClass != "interrupted_by_restart" {
		t.Fatalf("interrupted attempt phase=%q class=%q", phase, errorClass)
	}
	for id, want := range map[string]string{indexed: ToolGraphStateIndexed, skipped: ToolGraphStateSkipped} {
		var state string
		must(t, e.store.Reader().QueryRowContext(ctx, "SELECT tool_graph_state FROM raw_entries WHERE id=?", id).Scan(&state))
		if state != want {
			t.Fatalf("committed trace %s state=%q, want %q", id, state, want)
		}
	}
	intent.Action = "cleanup"
	clean, err := e.ToolGraphBatch(ctx, intent)
	must(t, err)
	if clean.Outcome != "absent" || clean.WatermarkConfirmed {
		t.Fatalf("interrupted batch cleanup: %+v", clean)
	}

	digest = applyToolGraphTestModel(t, e)
	fresh := ingestToolGraphTrace(t, e, scope, "interrupted", "second.go")
	result, err := e.Extract(ctx, engine.ExtractRequest{Scope: scope, Mode: engine.ExtractModeToolGraph,
		SessionIDs: []string{"interrupted"}, ExpectedEntryIDs: []string{staged, fresh}, ExpectedModelDigest: digest,
	})
	must(t, err)
	if !result.OK || len(result.TouchedDocIDs) != 1 || result.TouchedDocIDs[0] == intent.Batch.DocumentID ||
		len(result.CoveredEntryIDs) != 2 || !slices.Contains(result.CoveredEntryIDs, staged) || !slices.Contains(result.CoveredEntryIDs, fresh) {
		t.Fatalf("restarted extraction: %+v", result)
	}
	doc := result.TouchedDocIDs[0]
	assertToolGraphTraceState(t, e, staged, ToolGraphStateIndexed, doc, "direct:"+doc)
	assertToolGraphTraceState(t, e, fresh, ToolGraphStateIndexed, doc, "direct:"+doc)
}

func assertToolGraphTraceState(t *testing.T, e *Engine, id, wantState, wantDoc, wantOp string) {
	t.Helper()
	var state, doc, op string
	must(t, e.store.Reader().QueryRowContext(t.Context(), "SELECT tool_graph_state,tool_graph_doc_id,tool_graph_op_id FROM raw_entries WHERE id=?",
		id).Scan(&state, &doc, &op))
	if state != wantState || doc != wantDoc || op != wantOp {
		t.Fatalf("trace %s state=%q doc=%q op=%q, want state=%q doc=%q op=%q", id, state, doc, op, wantState, wantDoc, wantOp)
	}
}

func TestNativeToolGraphCleanupReportsWhetherCommittedDocumentExists(t *testing.T) {
	for _, test := range []struct {
		name    string
		skipped bool
	}{
		{name: "empty", skipped: true},
		{name: "indexed", skipped: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			e, digest := openToolGraphTest(t, func(ctx context.Context, req CompletionRequest) (string, error) {
				if test.skipped && req.SchemaName == "GraphExtraction" {
					return emptyToolGraph, nil
				}
				return completeStorageToolGraph(ctx, req)
			})
			scope := engine.Scope{DatasetID: "ds"}
			ingestToolGraphTrace(t, e, scope, "s", "storage.go")
			preview := toolGraphPreview(t, e, engine.ToolGraphPreviewRequest{Scope: scope})
			req, _ := prepareToolGraphTestBatch(t, e, engine.ToolGraphBatchRequest{
				Scope: scope, Review: preview.Sessions[0], OperationID: "cleanup", ExpectedModelDigest: digest,
			})
			done := runToolGraphTestBatch(t, e, req)
			replay := runToolGraphTestBatch(t, e, req)
			if done.Skipped != test.skipped || replay.Skipped != test.skipped || replay.PipelineRunID != done.PipelineRunID {
				t.Fatalf("run=%+v replay=%+v, want skipped=%v", done, replay, test.skipped)
			}
			var docExists bool
			must(t, e.store.Reader().QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM documents WHERE dataset_id=? AND id=?)",
				scope.DatasetID, req.Batch.DocumentID).Scan(&docExists))
			if docExists == test.skipped {
				t.Fatalf("document exists=%v for batch with skipped=%v", docExists, test.skipped)
			}

			req.Action = "cleanup"
			clean, err := e.ToolGraphBatch(ctx, req)
			must(t, err)
			var body map[string]any
			must(t, json.Unmarshal(clean.CleanupReceipt, &body))
			if clean.Outcome != "completed" || !clean.WatermarkConfirmed || clean.Skipped != test.skipped ||
				clean.DocumentID != done.DocumentID || clean.PipelineRunID != done.PipelineRunID || body["data_remaining"] != docExists {
				t.Fatalf("cleanup=%+v receipt=%s, want skipped=%v data_remaining=%v", clean, clean.CleanupReceipt, test.skipped, docExists)
			}
		})
	}
}

func TestToolGraphNodeSetsExcludeUncategorized(t *testing.T) {
	got := toolGraphNodeSets([]RawEntryRow{{Payload: map[string]any{
		"node_set":  []any{"uncategorized", "from_trace"},
		"node_sets": []any{"tools", " UNCATEGORIZED "},
	}}}, []string{"Uncategorized", "from_request"})
	want := []string{"tool_graph", "from_trace", "tools", "from_request"}
	if !slices.Equal(got, want) {
		t.Fatalf("node sets = %v, want %v", got, want)
	}
}
