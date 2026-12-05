package native

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/zwhu/memlane/core/engine"
)

// SearchIndexRepo maintains the v30 external-content FTS index in the caller's transaction.
type SearchIndexRepo struct{}

type SearchIndexChunk struct {
	ChunkRecord
	MessageRowID int64
	EntityID     string
	EdgeID       string
	State        string
	Synonyms     string
}

const searchIndexColumns = "exact_tokens,fts_tokens,title,heading_path,phrase_exact_tokens,phrase_fts_tokens,synonym_tokens"

func (SearchIndexRepo) InsertTx(ctx context.Context, tx *sql.Tx, c SearchIndexChunk) (int64, error) {
	prepareChunk(&c.ChunkRecord)
	if c.State == "" {
		c.State = "active"
	}
	var message any
	if c.MessageRowID != 0 {
		message = c.MessageRowID
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO search_chunks
		(dataset_id,source_kind,memory_id,message_row_id,entity_id,edge_id,ordinal,lifecycle_state,content,content_hash,updated_at,`+searchIndexColumns+`)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, c.DatasetID, c.Kind, optionalID(c.DocumentID), message,
		optionalID(c.EntityID), optionalID(c.EdgeID), c.ChunkIndex, c.State, c.Text, c.ContentHash, nowText(),
		c.ExactTokens, c.FTSTokens, c.Title, c.HeadingPath, c.PhraseExactTokens, c.PhraseFTSTokens, c.Synonyms)
	if err != nil {
		return 0, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO search_fts(rowid,`+searchIndexColumns+`)
		SELECT chunk_rowid,`+searchIndexColumns+` FROM search_chunks WHERE chunk_rowid=?`, id)
	return id, err
}

// DeleteSourceTx removes every chunk for a single v30 source.
func (r SearchIndexRepo) DeleteSourceTx(ctx context.Context, tx *sql.Tx, dataset, kind string, source any) error {
	var column string
	switch kind {
	case "memory", "common", "direct", "file":
		column = "memory_id"
	case "qa":
		column = "message_row_id"
	case "entity":
		column = "entity_id"
	case "edge":
		column = "edge_id"
	default:
		return fmt.Errorf("%w: search source kind", engine.ErrInvalidArgument)
	}
	return r.deleteTx(ctx, tx, "dataset_id=? AND source_kind=? AND "+column+"=?", dataset, kind, source)
}

// ReplaceTx replaces the indexed row and returns its new rowid.
func (r SearchIndexRepo) ReplaceTx(ctx context.Context, tx *sql.Tx, c SearchIndexChunk) (int64, error) {
	var id int64
	err := tx.QueryRowContext(ctx, "SELECT chunk_rowid FROM search_chunks WHERE dataset_id=? AND chunk_rowid=?", c.DatasetID, c.ID).Scan(&id)
	if isMissing(err) {
		return 0, engine.ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	if err := r.deleteTx(ctx, tx, "dataset_id=? AND chunk_rowid=?", c.DatasetID, c.ID); err != nil {
		return 0, err
	}
	return r.InsertTx(ctx, tx, c)
}

// predicate is built exclusively from repository-owned SQL identifiers.
func (SearchIndexRepo) deleteTx(ctx context.Context, tx *sql.Tx, predicate string, args ...any) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO search_fts(search_fts,rowid,`+searchIndexColumns+`)
		SELECT 'delete',chunk_rowid,`+searchIndexColumns+` FROM search_chunks WHERE `+predicate, args...); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM search_chunks WHERE "+predicate, args...)
	return err
}

func (SearchIndexRepo) VerifyIntegrityTx(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO search_fts(search_fts, rank) VALUES('integrity-check', 1)")
	return err
}
