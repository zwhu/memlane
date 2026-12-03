package native

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/zwhu/memlane/core/engine"
)

const (
	revivedEdgeFact  = "The worker reads from the original queue"
	revivedEdgeQuery = "original queue"
)

func TestFileSyncRevivesGraphLexicalEdge(t *testing.T) {
	for _, operation := range []string{"delete", "update without chunks"} {
		t.Run(operation, func(t *testing.T) {
			e := openTest(t, nil)
			req := fileScanRequest(t)
			writeScannedFile(t, req.CanonicalPath, "f1.md", "Original configuration notes")
			writeScannedFile(t, req.CanonicalPath, "f2.md", "Replacement configuration notes")
			runFileScan(t, e, req, FileScanCompleted)
			ds := req.Scope.DatasetID
			oldDoc := indexedGraphSource(t, e, ds, "f1.md")
			newDoc := indexedGraphSource(t, e, ds, "f2.md")
			oldEdge, newEdge := seedSupersededGraphEdge(t, e, ds, oldDoc, newDoc)

			var deleted, updated int
			if operation == "delete" {
				must(t, os.Remove(filepath.Join(req.CanonicalPath, "f2.md")))
				deleted = 1
			} else {
				writeScannedFile(t, req.CanonicalPath, "f2.md", "")
				updated = 1
			}
			out := runFileScan(t, e, req, FileScanCompleted)
			if out.AddedCount != 0 || out.UpdatedCount != updated || out.DeletedCount != deleted {
				t.Fatalf("unexpected scan counts: %+v", out)
			}
			assertGraphEdgeRevived(t, e, ds, oldEdge, newEdge, newDoc.DocumentID)
		})
	}
}

func indexedGraphSource(t *testing.T, e *Engine, ds, path string) engine.IngestResult {
	t.Helper()
	var doc engine.IngestResult
	must(t, e.store.Reader().QueryRowContext(t.Context(), `SELECT id,content_hash FROM documents
 WHERE dataset_id=? AND source_path=? AND lifecycle_state='active'`, ds, path).Scan(&doc.DocumentID, &doc.ContentHash))
	return doc
}

func seedSupersededGraphEdge(t *testing.T, e *Engine, ds string, oldDoc, newDoc engine.IngestResult) (oldEdge, newEdge string) {
	t.Helper()
	oldEdge = addConflictEdge(t, e, ds, oldDoc, "Worker", "Queue", revivedEdgeFact)
	newEdge = addConflictEdge(t, e, ds, newDoc, "Worker", "Archive", "The worker reads from the replacement archive")
	write(t, e, func(tx *sql.Tx) error {
		return applySupersessions(t.Context(), tx, ds, []edgeSupersession{{Old: oldEdge, New: newEdge, Confidence: 1}})
	})
	if indexedGraphEdge(t, t.Context(), e, ds, oldEdge) || !indexedGraphEdge(t, t.Context(), e, ds, newEdge) {
		t.Fatalf("expected only the superseding edge indexed in graph_lexical")
	}
	return oldEdge, newEdge
}

func indexedGraphEdge(t *testing.T, ctx context.Context, e *Engine, ds, edgeID string) bool {
	t.Helper()
	var indexed bool
	must(t, e.store.Reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM graph_lexical g
 WHERE g.dataset_id=? AND g.target_kind='edge' AND g.target_id=?)`, ds, edgeID).Scan(&indexed))
	return indexed
}

func assertGraphEdgeRevived(t *testing.T, e *Engine, ds, oldEdge, newEdge, revokedDoc string) {
	t.Helper()
	if !indexedGraphEdge(t, t.Context(), e, ds, oldEdge) {
		t.Fatalf("revived edge %s was not synchronously indexed in graph_lexical", oldEdge)
	}
	var remaining int
	must(t, e.store.Reader().QueryRowContext(t.Context(), `SELECT count(*) FROM edges WHERE id=?`, newEdge).Scan(&remaining))
	if remaining != 0 {
		t.Fatalf("superseding edge %s was not revoked", newEdge)
	}
	must(t, e.store.Reader().QueryRowContext(t.Context(), `SELECT count(*) FROM chunks WHERE document_id=?`, revokedDoc).Scan(&remaining))
	if remaining != 0 {
		t.Fatalf("revoked document %s has %d chunks, want zero", revokedDoc, remaining)
	}
	result := search(t, e, engine.SearchModeGraph, revivedEdgeQuery, []engine.Scope{{DatasetID: ds}}, engine.SearchFilters{})
	if !slices.ContainsFunc(result.GraphContext.Facts, func(f engine.GraphSearchFact) bool { return f.Text == revivedEdgeFact }) {
		t.Fatalf("lexical graph search did not recall revived edge: %+v", result.GraphContext)
	}
}
