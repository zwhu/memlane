package cognee

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/zwhu/memlane/core/engine"
)

func TestToolGraphBatchGroupsShortTracesAndSplitsOnlyOversized(t *testing.T) {
	req := engine.ToolGraphBatchRequest{Scope: engine.Scope{DatasetID: "ds"}, Token: "tok",
		Review: engine.ToolGraphSessionPreview{SessionID: "session", Total: 100}}
	var short []toolGraphTraceEvidence
	for i := range 100 {
		short = append(short, toolGraphTraceEvidence{Text: "brief", Prefix: fmt.Sprint(i)})
	}
	grouped, err := prepareToolGraphDocument(req, toolGraphBatchEvidence{Traces: short})
	requireNoError(t, err)
	if grouped.Batch.End != 100 || grouped.Batch.NextOffset != 0 ||
		strings.Count(grouped.Text, "brief") != 100 || grouped.Batch.Prefix != "99" {
		t.Fatalf("one batch should consume all 100 short traces: %+v", grouped.Batch)
	}

	oversized := strings.Repeat("界🙂", maxToolGraphDocumentBytes/2)
	req.Review.Total = 1
	var rebuilt strings.Builder
	previousID := ""
	for {
		runes := []rune(oversized)
		raw := string(runes[req.Offset:])
		result, err := prepareToolGraphDocument(req, toolGraphBatchEvidence{Traces: []toolGraphTraceEvidence{{Text: raw, Prefix: "whole"}}})
		requireNoError(t, err)
		if len(result.Text) > maxToolGraphDocumentBytes || !utf8.ValidString(result.Text) || previousID == result.Batch.DocumentID {
			t.Fatalf("invalid bounded document identity or length: %+v len=%d", result.Batch, len(result.Text))
		}
		repeat, err := prepareToolGraphDocument(req, toolGraphBatchEvidence{Traces: []toolGraphTraceEvidence{{Text: raw, Prefix: "whole"}}})
		requireNoError(t, err)
		if repeat.Batch.DocumentID != result.Batch.DocumentID || repeat.Batch.ContentSHA256 != result.Batch.ContentSHA256 {
			t.Fatalf("same range did not resolve to same identity or digest")
		}
		rebuilt.WriteString(strings.TrimPrefix(result.Text, "Session ID: session\n\n"))
		if result.Batch.End == 1 {
			break
		}
		if result.Batch.NextOffset <= req.Offset {
			t.Fatal("slice failed to advance")
		}
		req.Offset, previousID = result.Batch.NextOffset, result.Batch.DocumentID
	}
	if rebuilt.String() != oversized {
		t.Fatal("slicing changed the trace text")
	}
}

func TestToolGraphBatchLostAddReceiptReconcilesOnlyOwnedPendingDocument(t *testing.T) {
	for _, tc := range []struct {
		name, owner, outcome string
		completed, deletes   bool
	}{
		{"owned pending", "token", "deleted", false, true},
		{"shared pending", "different", "shared", false, false},
		{"completed", "token", "completed", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := engine.ToolGraphBatchRequest{Scope: engine.Scope{DatasetID: "ds"}, Token: "token", Action: "run",
				Batch: &engine.ToolGraphBatch{End: 1, Prefix: "range", DocumentID: "pinned", ContentSHA256: "sha", ContentMD5: "md5"},
				Text:  "batch body"}
			var added, deleted bool
			runner, _ := openTestAdapter(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/internal/v1/ingest":
					var packet map[string]any
					if err := json.NewDecoder(r.Body).Decode(&packet); err != nil {
						t.Error(err)
					}
					meta, _ := packet["source_meta"].(map[string]any)
					if meta["document_id"] != "pinned" || meta["tool_graph_token"] != "token" {
						t.Errorf("ingest pin missing: %+v", meta)
					}
					added = true
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = fmt.Fprint(w, `{"error":"unavailable"}`)
				case "/internal/v1/tool-graph/batch":
					var command toolGraphBatchCommand
					if err := json.NewDecoder(r.Body).Decode(&command); err != nil {
						t.Error(err)
					}
					evidence := toolGraphBatchEvidence{Token: command.Token, DatasetID: "ds"}
					if command.Action == "finish" && added {
						if !command.Cleanup || command.ContentMD5 != "md5" || command.ContentSHA256 != "sha" {
							t.Errorf("conditional cleanup arguments lost: %+v", command)
						}
						evidence.DocumentID, evidence.Completed, evidence.Owned = "pinned", tc.completed, tc.owner == "token"
						evidence.WatermarkConfirmed = tc.completed
						if evidence.Owned && !evidence.Completed {
							deleted, evidence.Deleted = true, true
							evidence.Receipt = json.RawMessage(`{"status":"success","dataset_id":"ds","data_id":"pinned","data_remaining":false}`)
						}
					}
					_ = json.NewEncoder(w).Encode(evidence)
				default:
					t.Errorf("unexpected method %s path %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			})
			if _, err := runner.ToolGraphBatch(context.Background(), req); err == nil {
				t.Fatal("lost add receipt was treated as success")
			}
			req.Action = "cleanup"
			receipt, err := runner.ToolGraphBatch(context.Background(), req)
			requireNoError(t, err)
			if receipt.Outcome != tc.outcome || deleted != tc.deletes {
				t.Fatalf("expected %s, got %+v deleted=%t", tc.outcome, receipt, deleted)
			}
		})
	}
}

func TestToolGraphOrdinaryIngestCannotClaimBatchDocument(t *testing.T) {
	runner, _ := openTestAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		var packet map[string]any
		if err := json.NewDecoder(r.Body).Decode(&packet); err != nil {
			t.Error(err)
		}
		meta, _ := packet["source_meta"].(map[string]any)
		external, _ := meta["external_metadata"].(map[string]any)
		if meta["document_id"] != nil || meta["tool_graph_token"] != nil || len(external) != 1 || external["ordinary"] != "value" {
			t.Errorf("ordinary ingest forwarded private ownership data: %+v", meta)
		}
		_, _ = fmt.Fprint(w, `{"ok":true,"document_id":"ordinary"}`)
	})
	var req engine.IngestRequest
	requireNoError(t, json.Unmarshal([]byte(`{"kind":"document","content":"body","source_meta":{
		"document_id":"forged","tool_graph_token":"forged","external_metadata":{
			"memlane_tool_graph_owner":"forged","memlane_tool_graph_sha256":"forged","ordinary":"value"}}}`), &req))
	_, err := runner.Ingest(context.Background(), req)
	requireNoError(t, err)
}
