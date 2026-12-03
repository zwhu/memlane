package native

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/zwhu/memlane/core/engine"
)

func TestRawJSONDocumentIngest(t *testing.T) {
	e := openTest(t, nil)
	req := engine.IngestRequest{Scope: engine.Scope{DatasetID: ReservedProfileDatasetID}, Kind: engine.IngestKindDocument}
	for _, body := range []string{"hello profile", "  <!-- profile -->\nhello profile\n "} {
		raw, err := json.Marshal(body)
		must(t, err)
		req.Content = json.RawMessage(raw)
		out, err := e.Ingest(t.Context(), req)
		must(t, err)
		item, err := e.GetItem(t.Context(), req.Scope, out.DocumentID)
		must(t, err)
		hash := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
		if out.ContentHash != hash || item.ContentHash != hash || item.Content != body {
			t.Fatalf("result=%+v item=%+v", out, item)
		}
	}
	for _, raw := range []string{`{"k":1}`, "null", "123", "[]", `"hello" false`} {
		req.Content = json.RawMessage(raw)
		_, err := e.Ingest(t.Context(), req)
		expectError(t, err, engine.ErrInvalidArgument)
	}
}

func TestRecallSessionContextAndUncategorized(t *testing.T) {
	e := openTest(t, nil)
	scope := engine.Scope{DatasetID: "project", UserID: "owner"}
	mem, err := e.Ingest(t.Context(), engine.IngestRequest{Scope: scope, Kind: engine.IngestKindDocument,
		Content: "recall prior memory", SourceMeta: engine.SourceMeta{SessionID: "S1", ExternalMetadata: map[string]any{"kind": "memory"}}})
	must(t, err)
	doc := ingestDoc(t, e, scope.DatasetID, "recall direct document", map[string]any{"node_sets": []string{}})
	qa := capture(t, e, scope.DatasetID, scope.UserID, "S2", engine.IngestKindCaptureQA, map[string]any{"question": "recall current", "answer": "owner guidance"})
	other := capture(t, e, scope.DatasetID, "other", "S2", engine.IngestKindCaptureQA, map[string]any{"question": "recall current", "answer": "private guidance"})
	scopes := []engine.Scope{scope}
	got := search(t, e, engine.SearchModeHybrid, "recall", scopes, engine.SearchFilters{SessionID: "S2", IncludeSessionContext: true})
	hits := map[string]engine.SearchHit{}
	for _, hit := range got.Hits {
		hits[hit.DocumentID] = hit
	}
	if hits[doc.DocumentID].DocumentID == "" || hits[mem.DocumentID].Metadata["session_id"] != "S1" ||
		hits[mem.DocumentID].Metadata["source_session_id"] != "S1" || hits[RawQADocPrefix+other.EntryID].DocumentID != "" ||
		got.GraphContext == nil || !strings.Contains(got.GraphContext.SessionGuidance, "owner guidance") {
		t.Fatalf("session context search: %+v", got)
	}
	strict := search(t, e, engine.SearchModeHybrid, "recall", scopes, engine.SearchFilters{SessionID: " S2 "})
	if len(strict.Hits) != 1 || strict.Hits[0].DocumentID != RawQADocPrefix+qa.EntryID {
		t.Fatalf("explicit session filtering: %+v", strict)
	}
	filtered := search(t, e, engine.SearchModeChunks, "direct", scopes, engine.SearchFilters{NodeSets: []string{"uncategorized"}})
	for _, hit := range filtered.Hits {
		if hit.DocumentID == doc.DocumentID {
			return
		}
	}
	t.Fatalf("uncategorized search: %+v", filtered)
}
