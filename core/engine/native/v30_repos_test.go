package native

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/zwhu/memlane/core/engine"
)

func v30TestTx(t *testing.T) *sql.Tx {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "test.sqlite3")+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	schema, err := os.ReadFile("../../domain/unified_schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), string(schema)); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	_, err = tx.ExecContext(t.Context(), `
		INSERT INTO projects(dataset_id,id,kind,name,created_at,updated_at)
		VALUES ('d','d','project','Test','',''),('other','other','project','Other','','');
		INSERT INTO memories(id,dataset_id,kind,title,content,content_hash,created_at,updated_at)
		VALUES ('a','d','direct','title','body','hash-a','',''),('b','d','direct','title','body','hash-b','','');
		INSERT INTO graph_entities(id,dataset_id,name,norm_name,created_at,updated_at)
		VALUES ('src','d','Src','src','',''),('dst','d','Dst','dst','',''),('foreign','other','Foreign','foreign','','');
	`)
	if err != nil {
		t.Fatal(err)
	}
	return tx
}

func TestV30SearchIndexReplaceAndDelete(t *testing.T) {
	tx := v30TestTx(t)
	ctx := t.Context()
	repo := SearchIndexRepo{}
	chunk := SearchIndexChunk{ChunkRecord: ChunkRecord{
		DatasetID: "d", DocumentID: "a", Kind: "direct", Title: "title",
		Text: "original", HeadingPath: "heading", SearchTerms: []string{"term"},
	}, Synonyms: "synonym"}
	id, err := repo.InsertTx(ctx, tx, chunk)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.VerifyIntegrityTx(ctx, tx); err != nil {
		t.Fatal(err)
	}
	chunk.ID, chunk.Text = id, "replacement"
	chunk.Title, chunk.HeadingPath, chunk.Synonyms, chunk.SearchTerms = "", "", "", nil
	if _, err := repo.ReplaceTx(ctx, tx, chunk); err != nil {
		t.Fatal(err)
	}
	if err := repo.VerifyIntegrityTx(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := repo.DeleteSourceTx(ctx, tx, "d", "direct", "a"); err != nil {
		t.Fatal(err)
	}
	if err := repo.VerifyIntegrityTx(ctx, tx); err != nil {
		t.Fatal(err)
	}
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
	if err := repo.UpsertEdgeSourcesTx(ctx, tx, edge); err != nil {
		t.Fatal(err)
	}
	var sources string
	if err := tx.QueryRowContext(ctx, "SELECT sources_json FROM graph_edges WHERE id='edge'").Scan(&sources); err != nil {
		t.Fatal(err)
	}
	if sources != `[{"document_id":"a","content_hash":"hash-a"},{"document_id":"b","content_hash":"hash-b"}]` {
		t.Fatalf("unexpected canonical sources: %s", sources)
	}
	if err := repo.PruneDocumentTx(ctx, tx, "d", "a"); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRowContext(ctx, "SELECT sources_json FROM graph_edges WHERE id='edge'").Scan(&sources); err != nil {
		t.Fatal(err)
	}
	if sources != `[{"document_id":"b","content_hash":"hash-b"}]` {
		t.Fatalf("unexpected remaining evidence: %s", sources)
	}
	if err := repo.PruneDocumentTx(ctx, tx, "d", "b"); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM graph_edges WHERE dataset_id='d') +
		(SELECT count(*) FROM graph_entities WHERE dataset_id='d')`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("graph rows after removing final source: %d, %v", count, err)
	}
	if err := (SearchIndexRepo{}).VerifyIntegrityTx(ctx, tx); err != nil {
		t.Fatal(err)
	}
}

func TestV30PruneRestoresSupersededEdge(t *testing.T) {
	tx := v30TestTx(t)
	ctx := t.Context()
	repo := GraphEdgeRepo{}
	old := GraphEdgeRecord{ID: "old", DatasetID: "d", SourceID: "src", TargetID: "dst", Relation: "uses", Fact: "previous evidence", Sources: []GraphSource{{"a", "hash-a"}}}
	replacement := old
	replacement.ID, replacement.Fact, replacement.Sources = "replacement", "current evidence", []GraphSource{{"b", "hash-b"}}
	for _, edge := range []GraphEdgeRecord{old, replacement} {
		if err := repo.UpsertEdgeSourcesTx(ctx, tx, edge); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE graph_edges SET superseded_by='replacement' WHERE id='old'"); err != nil {
		t.Fatal(err)
	}
	index := SearchIndexRepo{}
	if err := index.DeleteSourceTx(ctx, tx, "d", "edge", "old"); err != nil {
		t.Fatal(err)
	}
	if err := repo.PruneDocumentTx(ctx, tx, "d", "b"); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM graph_edges e JOIN search_chunks c ON c.edge_id=e.id
 JOIN search_fts ON search_fts.rowid=c.chunk_rowid WHERE e.id='old' AND e.superseded_by IS NULL AND search_fts MATCH 'previous'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("restored edge count %d: %v", count, err)
	}
	if err := index.VerifyIntegrityTx(ctx, tx); err != nil {
		t.Fatal(err)
	}
}
