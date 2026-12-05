package native

import (
	"context"
	"errors"
	"fmt"
	"slices"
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

func TestNativeToolGraphPreviewProofsUseScopedTracePrefixes(t *testing.T) {
	ctx := t.Context()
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
	res, err := e.Extract(ctx, engine.ExtractRequest{
		Scope: scope, Mode: engine.ExtractModeToolGraph, SessionIDs: []string{"a"},
		ToolGraphScope: []engine.ToolGraphSessionPreview{review}, ExpectedModelDigest: digest,
	})
	must(t, err)
	if !res.OK {
		t.Fatalf("extract: %+v", res)
	}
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
	_, err = e.Extract(ctx, engine.ExtractRequest{
		Scope: scope, Mode: engine.ExtractModeToolGraph, SessionIDs: []string{"a"},
		ToolGraphScope: []engine.ToolGraphSessionPreview{review}, ExpectedModelDigest: digest,
	})
	var conflict *engine.EngineError
	if !errors.As(err, &conflict) || conflict.StatusCode != 409 || conflict.Code != "tool_graph_scope_changed" {
		t.Fatalf("drifted extract: %v", err)
	}
	none := toolGraphPreview(t, e, engine.ToolGraphPreviewRequest{Scope: engine.Scope{DatasetID: "missing"}, ExpectedEntryIDs: []string{id}})
	if none.Sessions == nil || len(none.Sessions) != 0 || none.EntryCoverage == nil || len(none.EntryCoverage) != 0 {
		t.Fatalf("empty dataset: %+v", none)
	}
}

func completeStorageToolGraph(_ context.Context, req CompletionRequest) (string, error) {
	if req.SchemaName == "GraphExtraction" {
		return "{" + graphJSON("") + "}", nil
	}
	return "", fmt.Errorf("unexpected schema %q", req.SchemaName)
}

func TestNativeToolGraphPreservesTraceNodeSets(t *testing.T) {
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
	result, err := e.Extract(ctx, engine.ExtractRequest{
		Scope: scope, Mode: engine.ExtractModeToolGraph, SessionIDs: []string{"s"}, ExpectedModelDigest: digest,
	})
	must(t, err)
	if !result.OK || len(result.TouchedDocIDs) != 1 {
		t.Fatalf("direct extraction: %+v", result)
	}
	docID := result.TouchedDocIDs[0]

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
}

func TestNativeToolGraphMarksEmptyAndIndexedTraces(t *testing.T) {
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
			entryID := ingestToolGraphTrace(t, e, scope, "s", "storage.go")
			res, err := e.Extract(ctx, engine.ExtractRequest{
				Scope: scope, Mode: engine.ExtractModeToolGraph, SessionIDs: []string{"s"}, ExpectedModelDigest: digest,
			})
			must(t, err)
			if !res.OK || (len(res.TouchedDocIDs) == 0) != test.skipped {
				t.Fatalf("extract=%+v, want skipped=%v", res, test.skipped)
			}
			var state string
			must(t, e.store.Reader().QueryRowContext(ctx, `SELECT coalesce(json_extract(meta_json,'$.tool_graph.state'),'') FROM messages WHERE entry_id=?`, entryID).Scan(&state))
			wantState := ToolGraphStateIndexed
			if test.skipped {
				wantState = ToolGraphStateSkipped
			}
			if state != wantState {
				t.Fatalf("watermark state = %q, want %q", state, wantState)
			}
		})
	}
}

func TestToolGraphNodeSetsExcludeUncategorized(t *testing.T) {
	got := toolGraphNodeSets([]RawEntryRow{{Payload: map[string]any{
		"node_set":  []any{"uncategorized", "from_trace"},
		"node_sets": []any{"tools", " UNCATEGORIZED "},
	}}})
	want := []string{"tool_graph", "from_trace", "tools"}
	if !slices.Equal(got, want) {
		t.Fatalf("node sets = %v, want %v", got, want)
	}
}
