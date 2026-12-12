package native

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"

	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/engine/native/internal/sqliteutil"
)

// SearchIndexRepo maintains the unified external-content FTS index in the caller's transaction.
type SearchIndexRepo struct{}

type SearchIndexChunk struct {
	ChunkRecord
	MessageRowID int64
	State        string
	Synonyms     string
}

const searchIndexColumns = "exact_tokens,fts_tokens,title,heading_path,phrase_exact_tokens,phrase_fts_tokens,synonym_tokens"

func indexText(ctx context.Context, tx *sql.Tx, source SearchIndexChunk, body string) error {
	for _, chunk := range SplitChunks(body) {
		source.ChunkIndex, source.HeadingPath, source.Text = chunk.ChunkIndex, chunk.HeadingPath, chunk.Text
		if _, err := (SearchIndexRepo{}).InsertTx(ctx, tx, source); err != nil {
			return err
		}
	}
	return nil
}

func (SearchIndexRepo) InsertTx(ctx context.Context, tx *sql.Tx, c SearchIndexChunk) (int64, error) {
	prepareChunk(&c.ChunkRecord)
	c.State = cmp.Or(c.State, "active")
	synonyms := joinNonEmptyTokens(c.SynonymTokens, c.Synonyms)
	id, err := sqliteutil.Value[int64](ctx, tx, `INSERT INTO search_chunks
		(dataset_id,source_kind,memory_id,message_row_id,ordinal,lifecycle_state,content,content_hash,updated_at,`+searchIndexColumns+`)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) RETURNING chunk_rowid`, c.DatasetID, c.Kind, optionalValue(c.DocumentID), optionalValue(c.MessageRowID),
		c.ChunkIndex, c.State, c.Text, c.ContentHash, nowText(),
		c.ExactTokens, c.FTSTokens, c.Title, c.HeadingPath, c.PhraseExactTokens, c.PhraseFTSTokens, synonyms)
	if err != nil {
		return 0, err
	}
	err = sqliteutil.Exec(ctx, tx, `INSERT INTO search_fts(rowid,`+searchIndexColumns+`)
		SELECT chunk_rowid,`+searchIndexColumns+` FROM search_chunks WHERE chunk_rowid=?`, id)
	return id, err
}

// DeleteSourceTx removes every chunk for a single search source.
func (r SearchIndexRepo) DeleteSourceTx(ctx context.Context, tx *sql.Tx, dataset, kind string, source any) error {
	var column string
	switch kind {
	case "memory", "common", "direct", "file":
		column = "memory_id"
	case "qa":
		if rowID, ok := source.(int64); ok {
			return engine.DeleteQASearchChunksTx(ctx, tx, dataset, []int64{rowID})
		}
		column = "message_row_id"
	default:
		return fmt.Errorf("%w: search source kind", engine.ErrInvalidArgument)
	}
	return r.deleteTx(ctx, tx, "dataset_id=? AND source_kind=? AND "+column+"=?", dataset, kind, source)
}

// predicate is built exclusively from repository-owned SQL identifiers.
func (SearchIndexRepo) deleteTx(ctx context.Context, tx *sql.Tx, predicate string, args ...any) error {
	if err := sqliteutil.Exec(ctx, tx, `INSERT INTO search_fts(search_fts,rowid,`+searchIndexColumns+`)
		SELECT 'delete',chunk_rowid,`+searchIndexColumns+` FROM search_chunks WHERE `+predicate, args...); err != nil {
		return err
	}
	return sqliteutil.Exec(ctx, tx, "DELETE FROM search_chunks WHERE "+predicate, args...)
}

func (SearchIndexRepo) VerifyIntegrityTx(ctx context.Context, tx *sql.Tx) error {
	return sqliteutil.Exec(ctx, tx, "INSERT INTO search_fts(search_fts, rank) VALUES('integrity-check', 1)")
}
