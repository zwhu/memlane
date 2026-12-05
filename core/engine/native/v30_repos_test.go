package native

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/zwhu/memlane/core/engine"
)

func v30TestTx(t *testing.T) *sql.Tx {
	t.Helper()
	db := openV30TestDB(t)
	tx, err := db.BeginTx(t.Context(), nil)
	must(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	_, err = tx.ExecContext(t.Context(), `
		INSERT INTO projects(dataset_id,id,kind,name,created_at,updated_at)
		VALUES ('d','d','project','Test','',''),('other','other','project','Other','','');
		INSERT INTO memories(id,dataset_id,kind,title,content,content_hash,created_at,updated_at)
		VALUES ('a','d','direct','title','body','hash-a','',''),('b','d','direct','title','body','hash-b','','');
		INSERT INTO graph_entities(id,dataset_id,name,norm_name,created_at,updated_at)
		VALUES ('src','d','Src','src','',''),('dst','d','Dst','dst','',''),('foreign','other','Foreign','foreign','','');
	`)
	must(t, err)
	return tx
}

func TestV30SearchIndexInsertAndDelete(t *testing.T) {
	tx := v30TestTx(t)
	ctx := t.Context()
	repo := SearchIndexRepo{}
	chunk := SearchIndexChunk{ChunkRecord: ChunkRecord{
		DatasetID: "d", DocumentID: "a", Kind: "direct", Title: "title",
		Text: "original", HeadingPath: "heading", SearchTerms: []string{"term"},
	}, Synonyms: "synonym"}
	must(t, testError(repo.InsertTx(ctx, tx, chunk)))
	must(t, repo.VerifyIntegrityTx(ctx, tx))
	must(t, repo.DeleteSourceTx(ctx, tx, "d", "direct", "a"))
	must(t, repo.VerifyIntegrityTx(ctx, tx))
}

func TestV30GraphEvidenceValidationAndPruning(t *testing.T) {
	tx := v30TestTx(t)
	ctx := t.Context()
	repo := GraphEdgeRepo{}
	edge := GraphEdgeRecord{ID: "edge", DatasetID: "d", SourceID: "src", TargetID: "dst",
		Relation: "uses", Fact: "source uses target",
		Sources: []GraphSource{{"b", "hash-b"}, {"a", "hash-a"}, {"a", "hash-a"}}}
	for _, invalid := range []GraphEdgeRecord{
		{ID: "edge", DatasetID: "d", SourceID: "src", TargetID: "foreign", Sources: edge.Sources},
		{ID: "edge", DatasetID: "d", SourceID: "src", TargetID: "dst", Sources: []GraphSource{{"a", "old"}}},
		{ID: "edge", DatasetID: "d", SourceID: "src", TargetID: "dst", Sources: []GraphSource{{"missing", "hash-a"}}},
	} {
		if err := repo.UpsertEdgeSourcesTx(ctx, tx, invalid); !errors.Is(err, engine.ErrInvalidArgument) {
			t.Fatalf("invalid edge accepted or unexpected error: %v", err)
		}
	}
	must(t, repo.UpsertEdgeSourcesTx(ctx, tx, edge))
	var sources string
	must(t, tx.QueryRowContext(ctx, "SELECT sources_json FROM graph_edges WHERE id='edge'").Scan(&sources))
	if sources != `[{"document_id":"a","content_hash":"hash-a"},{"document_id":"b","content_hash":"hash-b"}]` {
		t.Fatalf("unexpected canonical sources: %s", sources)
	}
	must(t, repo.PruneDocumentTx(ctx, tx, "d", "a"))
	must(t, tx.QueryRowContext(ctx, "SELECT sources_json FROM graph_edges WHERE id='edge'").Scan(&sources))
	if sources != `[{"document_id":"b","content_hash":"hash-b"}]` {
		t.Fatalf("unexpected remaining evidence: %s", sources)
	}
	must(t, repo.PruneDocumentTx(ctx, tx, "d", "b"))
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM graph_edges WHERE dataset_id='d') +
		(SELECT count(*) FROM graph_entities WHERE dataset_id='d')`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("graph rows after removing final source: %d, %v", count, err)
	}
	must(t, (SearchIndexRepo{}).VerifyIntegrityTx(ctx, tx))
}

func TestV30PruneRestoresSupersededEdge(t *testing.T) {
	tx := v30TestTx(t)
	ctx := t.Context()
	repo := GraphEdgeRepo{}
	old := GraphEdgeRecord{ID: "old", DatasetID: "d", SourceID: "src", TargetID: "dst", Relation: "uses", Fact: "previous evidence", Sources: []GraphSource{{"a", "hash-a"}}}
	replacement := old
	replacement.ID, replacement.Fact, replacement.Sources = "replacement", "current evidence", []GraphSource{{"b", "hash-b"}}
	for _, edge := range []GraphEdgeRecord{old, replacement} {
		must(t, repo.UpsertEdgeSourcesTx(ctx, tx, edge))
	}
	must(t, testError(tx.ExecContext(ctx, "UPDATE graph_edges SET superseded_by='replacement' WHERE id='old'")))
	index := SearchIndexRepo{}
	must(t, index.DeleteSourceTx(ctx, tx, "d", "edge", "old"))
	must(t, repo.PruneDocumentTx(ctx, tx, "d", "b"))
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM graph_edges e JOIN search_chunks c ON c.edge_id=e.id
 JOIN search_fts ON search_fts.rowid=c.chunk_rowid WHERE e.id='old' AND e.superseded_by IS NULL AND search_fts MATCH 'previous'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("restored edge count %d: %v", count, err)
	}
	must(t, index.VerifyIntegrityTx(ctx, tx))
}
