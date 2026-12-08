package native

import (
	"database/sql"
	"testing"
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
		Text: "original", HeadingPath: "heading",
		SourcePhrases: []string{"verbatim quote"},
		SearchTerms:   []string{"colloquial term", "config", "original"},
	}}
	rowID, err := repo.InsertTx(ctx, tx, chunk)
	must(t, err)
	var phraseFTS, synTokens string
	must(t, tx.QueryRowContext(ctx, "SELECT phrase_fts_tokens, synonym_tokens FROM search_chunks WHERE chunk_rowid=?", rowID).Scan(&phraseFTS, &synTokens))
	if phraseFTS == "" || synTokens == "" {
		t.Fatalf("expected separate phrase_fts_tokens and synonym_tokens, got phrase=%q syn=%q", phraseFTS, synTokens)
	}
	must(t, repo.VerifyIntegrityTx(ctx, tx))
	must(t, repo.DeleteSourceTx(ctx, tx, "d", "direct", "a"))
	must(t, repo.VerifyIntegrityTx(ctx, tx))
}
