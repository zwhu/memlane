package native

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/zwhu/memlane/core/engine"
)

const emptyToolGraph = `{"entities":[],"edges":[]}`

func openToolGraphTest(t *testing.T, complete completionFunc) (*Engine, string) {
	t.Helper()
	e, _ := openV30Test(t, complete)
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
	scope := engine.Scope{DatasetID: "d"}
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
	must(t, e.store.Writer().QueryRowContext(ctx, `SELECT coalesce(json_extract(meta_json,'$.tool_graph.state'),'pending') FROM messages WHERE entry_id=?`, archived).Scan(&state))
	if state != ToolGraphStatePending {
		t.Fatalf("archived trace watermark changed: %s", state)
	}
}

func TestNativeToolGraphPreviewProofsUseScopedTracePrefixes(t *testing.T) {
	e, digest := openToolGraphTest(t, func(context.Context, CompletionRequest) (string, error) { return emptyToolGraph, nil })
	scope := engine.Scope{DatasetID: "d", UserID: "owner"}
	id := ingestToolGraphTrace(t, e, scope, "a", "indexed.go")
	other := ingestToolGraphTrace(t, e, engine.Scope{DatasetID: "d", UserID: "other"}, "a", "private.go")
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
	execSQL(t, e, "UPDATE messages SET meta_json=json_set(meta_json,'$.content_hash','changed') WHERE entry_id=?", id)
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
			scope := engine.Scope{DatasetID: "d"}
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
			must(t, e.store.Reader().QueryRowContext(ctx, "SELECT meta_json FROM memories WHERE dataset_id=? AND id=?", scope.DatasetID, docID).Scan(&raw))
			meta, err := objectJSON(raw)
			must(t, err)
			if got := listField(meta, "node_set"); !slices.Equal(got, want) {
				t.Fatalf("document node sets=%v, want %v", got, want)
			}
			hits, err := e.Search(ctx, engine.SearchRequest{Scopes: []engine.Scope{scope}, Query: "storage.go", Mode: engine.SearchModeChunks,
				Filters: engine.SearchFilters{NodeSets: []string{"feature-auth"}}})
			must(t, err)
			if !slices.ContainsFunc(hits.Hits, func(hit engine.SearchHit) bool { return hit.DocumentID == docID }) {
				t.Fatalf("filtered search omitted ToolGraph document %q: %+v", docID, hits)
			}
		})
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
			scope := engine.Scope{DatasetID: "d"}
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
			must(t, e.store.Reader().QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM memories WHERE dataset_id=? AND id=?)",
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
