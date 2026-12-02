package native

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/engine"
)

const (
	revivedEdgeFact  = "The worker reads from the original queue"
	revivedEdgeQuery = "message delivery infrastructure"
)

func TestFileSyncBackfillsRevivedGraphEdge(t *testing.T) {
	for _, operation := range []string{"delete", "update without chunks"} {
		t.Run(operation, func(t *testing.T) {
			e := openGraphRevivalEngine(t)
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
			assertGraphEdgeBackfilled(t, e, ds, oldEdge, newEdge, newDoc.DocumentID)
		})
	}
}

func TestCodeIndexBackfillsRevivedGraphEdge(t *testing.T) {
	for _, operation := range []string{"delete", "update without chunks"} {
		t.Run(operation, func(t *testing.T) {
			e := openGraphRevivalEngine(t)
			req := engine.CodeIndexRequest{DatasetID: "code", RepoPath: t.TempDir()}
			writeScannedFile(t, req.RepoPath, "keep.go", "package example\nfunc Keep() {}")
			writeScannedFile(t, req.RepoPath, "remove.go", "package example\nfunc Remove() {}")
			runCodeIndex(t, e, req, 2)
			oldDoc := ingestDoc(t, e, req.DatasetID, "Original configuration notes", nil)
			newDoc := indexedGraphSource(t, e, req.DatasetID, "remove.go")
			oldEdge, newEdge := seedSupersededGraphEdge(t, e, req.DatasetID, oldDoc, newDoc)

			var deleted, updated int
			if operation == "delete" {
				must(t, os.Remove(filepath.Join(req.RepoPath, "remove.go")))
				deleted = 1
			} else {
				writeScannedFile(t, req.RepoPath, "remove.go", "")
				updated = 1
			}
			out := runCodeIndex(t, e, req, 2-deleted)
			var added, scanUpdated, scanDeleted int
			must(t, e.store.Reader().QueryRowContext(t.Context(), `SELECT added_count,updated_count,deleted_count
 FROM file_scan_runs WHERE scan_id=?`, out.PipelineRunID).Scan(&added, &scanUpdated, &scanDeleted))
			if added != 0 || scanUpdated != updated || scanDeleted != deleted {
				t.Fatalf("unexpected code scan counts: added=%d updated=%d deleted=%d", added, scanUpdated, scanDeleted)
			}
			assertGraphEdgeBackfilled(t, e, req.DatasetID, oldEdge, newEdge, newDoc.DocumentID)
		})
	}
}

func TestRevokeCodePathsBackfillsRevivedGraphEdge(t *testing.T) {
	e := openGraphRevivalEngine(t)
	req := engine.CodeIndexRequest{DatasetID: "code", RepoPath: t.TempDir()}
	writeScannedFile(t, req.RepoPath, "keep.go", "package example\nfunc Keep() {}")
	writeScannedFile(t, req.RepoPath, "private/excluded.go", "package example\nfunc Excluded() {}")
	runCodeIndex(t, e, req, 2)
	oldDoc := ingestDoc(t, e, req.DatasetID, "Original configuration notes", nil)
	newDoc := indexedGraphSource(t, e, req.DatasetID, "private/excluded.go")
	oldEdge, newEdge := seedSupersededGraphEdge(t, e, req.DatasetID, oldDoc, newDoc)

	must(t, e.RevokeCodePaths(t.Context(), req.DatasetID, []string{filepath.Join(req.RepoPath, "private")}))
	assertGraphEdgeBackfilled(t, e, req.DatasetID, oldEdge, newEdge, newDoc.DocumentID)
}

func openGraphRevivalEngine(t *testing.T) *Engine {
	t.Helper()
	return openTest(t, graphTestEmbedder("revival", 4, func(text string) int {
		if text == revivedEdgeQuery || text == revivedEdgeFact {
			return 0
		}
		return 1
	}))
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
	// Drain work scheduled by the initial scan before setting up the edges.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		e.bgMu.Lock()
		_, running := e.bgJobs[ds]
		e.bgMu.Unlock()
		if !running {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("initial embedding backfill did not finish")
		case <-ticker.C:
		}
	}
	oldEdge = addConflictEdge(t, e, ds, oldDoc, "Worker", "Queue", revivedEdgeFact)
	newEdge = addConflictEdge(t, e, ds, newDoc, "Worker", "Archive", "The worker reads from the replacement archive")
	write(t, e, func(tx *sql.Tx) error {
		return applySupersessions(t.Context(), tx, ds, []edgeSupersession{{Old: oldEdge, New: newEdge, Confidence: 1}})
	})
	must(t, e.BackfillDatasetEmbeddings(t.Context(), ds, 64))
	var state string
	must(t, e.store.Reader().QueryRowContext(t.Context(), "SELECT embed_backfill_state FROM datasets WHERE id=?", ds).Scan(&state))
	if state != "ready" || indexedGraphEdge(t, t.Context(), e, ds, oldEdge) || !indexedGraphEdge(t, t.Context(), e, ds, newEdge) {
		t.Fatalf("expected a ready dataset with only the superseding edge indexed, state=%s", state)
	}
	return oldEdge, newEdge
}

func indexedGraphEdge(t *testing.T, ctx context.Context, e *Engine, ds, edgeID string) bool {
	t.Helper()
	var indexed bool
	must(t, e.store.Reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM graph_vectors g
 JOIN graph_vec_4 v ON v.graph_vec_id=g.id AND v.dataset_id=g.dataset_id AND v.target_kind=g.target_kind
 WHERE g.dataset_id=? AND g.target_kind='edge' AND g.target_id=? AND g.vector_state='indexed')`, ds, edgeID).Scan(&indexed))
	return indexed
}

func assertGraphEdgeBackfilled(t *testing.T, e *Engine, ds, oldEdge, newEdge, revokedDoc string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for !indexedGraphEdge(t, t.Context(), e, ds, oldEdge) {
		select {
		case <-ctx.Done():
			t.Fatalf("background backfill did not index revived edge %s", oldEdge)
		case <-ticker.C:
		}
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
		t.Fatalf("semantic search did not recall revived edge: %+v", result.GraphContext)
	}
}
