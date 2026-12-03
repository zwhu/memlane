package native

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"

	"github.com/zwhu/memlane/core/engine"
)

type chunkRepo struct{}

var _ ChunkRepo = chunkRepo{}

func NewChunkRepo() ChunkRepo { return chunkRepo{} }

func prepareChunk(c *ChunkRecord) {
	c.ExactTokens, c.FTSTokens = TokenizeForIndex(c.Text, c.Title, c.HeadingPath)
	if len(c.SourcePhrases) > 0 {
		c.PhraseExactTokens, c.PhraseFTSTokens = TokenizeForIndex(strings.Join(c.SourcePhrases, "\n"), "", "")
	} else {
		c.PhraseExactTokens, c.PhraseFTSTokens = "", ""
	}
	if c.ContentHash == "" {
		c.ContentHash = contentHash(c.Text)
	}
	if c.VectorState == "" {
		c.VectorState = VectorStatePending
	}
	if c.CreatedAt == "" {
		c.CreatedAt = nowText()
	}
}
func optionalID(id string) any {
	if id == "" {
		return nil
	}
	return id
}

func (chunkRepo) InsertTx(ctx context.Context, tx *sql.Tx, c ChunkRecord) (int64, error) {
	prepareChunk(&c)
	result, err := tx.ExecContext(ctx, `INSERT INTO chunks(dataset_id,document_id,raw_entry_id,kind,chunk_index,title,heading_path,text,exact_tokens,fts_tokens,phrase_exact_tokens,phrase_fts_tokens,content_hash,vector_state,vector_error,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		c.DatasetID, optionalID(c.DocumentID), optionalID(c.RawEntryID), c.Kind, c.ChunkIndex, c.Title, c.HeadingPath, c.Text, c.ExactTokens, c.FTSTokens, c.PhraseExactTokens, c.PhraseFTSTokens, c.ContentHash, c.VectorState, c.VectorError, c.CreatedAt)
	if err != nil {
		return 0, err
	}
	c.ID, err = result.LastInsertId()
	if err != nil {
		return 0, err
	}
	return c.ID, insertFTS(ctx, tx, c)
}
func insertFTS(ctx context.Context, tx *sql.Tx, c ChunkRecord) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO chunks_fts(rowid,exact_tokens,fts_tokens,title,heading_path,phrase_exact_tokens,phrase_fts_tokens) VALUES(?,?,?,?,?,?,?)`, c.ID, c.ExactTokens, c.FTSTokens, c.Title, c.HeadingPath, c.PhraseExactTokens, c.PhraseFTSTokens)
	return err
}

func vecTables(ctx context.Context, tx *sql.Tx) ([]string, error) {
	return dimensionVecTables(ctx, tx, "chunks_vec_")
}

func dimensionVecTables(ctx context.Context, tx *sql.Tx, prefix string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type='table' AND name GLOB ?", prefix+"[0-9]*")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		dims, err := strconv.Atoi(strings.TrimPrefix(name, prefix))
		if err == nil && dims >= 1 && dims <= 8192 && name == prefix+strconv.Itoa(dims) {
			names = append(names, name)
		}
	}
	return names, rows.Err()
}
func revokeChunks(ctx context.Context, tx *sql.Tx, ds, condition string, args ...any) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,exact_tokens,fts_tokens,title,heading_path,phrase_exact_tokens,phrase_fts_tokens FROM chunks WHERE dataset_id=?`+condition, append([]any{ds}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var old []ChunkRecord
	for rows.Next() {
		var c ChunkRecord
		if err := rows.Scan(&c.ID, &c.ExactTokens, &c.FTSTokens, &c.Title, &c.HeadingPath, &c.PhraseExactTokens, &c.PhraseFTSTokens); err != nil {
			return nil, err
		}
		old = append(old, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(old) == 0 {
		return nil, nil
	}
	tables, err := vecTables(ctx, tx)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(old))
	for _, c := range old {
		if _, err := tx.ExecContext(ctx, `INSERT INTO chunks_fts(chunks_fts,rowid,exact_tokens,fts_tokens,title,heading_path,phrase_exact_tokens,phrase_fts_tokens) VALUES('delete',?,?,?,?,?,?,?)`, c.ID, c.ExactTokens, c.FTSTokens, c.Title, c.HeadingPath, c.PhraseExactTokens, c.PhraseFTSTokens); err != nil {
			return nil, err
		}
		for _, table := range tables {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE chunk_id=?", c.ID); err != nil {
				return nil, err
			}
		}
		ids = append(ids, c.ID)
	}
	return ids, nil
}
func (chunkRepo) UpdateTx(ctx context.Context, tx *sql.Tx, c ChunkRecord) error {
	ids, err := revokeChunks(ctx, tx, c.DatasetID, " AND id=?", c.ID)
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		return engine.ErrNotFound
	}
	c.VectorState, c.VectorError = VectorStatePending, ""
	prepareChunk(&c)
	_, err = tx.ExecContext(ctx, `UPDATE chunks SET document_id=?,raw_entry_id=?,kind=?,chunk_index=?,title=?,heading_path=?,text=?,exact_tokens=?,fts_tokens=?,phrase_exact_tokens=?,phrase_fts_tokens=?,content_hash=?,vector_state=?,vector_error='',
 embed_space_id=NULL,embed_content_hash='',embedded_at='' WHERE id=? AND dataset_id=?`, optionalID(c.DocumentID), optionalID(c.RawEntryID), c.Kind, c.ChunkIndex, c.Title, c.HeadingPath, c.Text, c.ExactTokens, c.FTSTokens, c.PhraseExactTokens, c.PhraseFTSTokens, c.ContentHash, c.VectorState, c.ID, c.DatasetID)
	if err != nil {
		return err
	}
	return insertFTS(ctx, tx, c)
}
func deleteChunks(ctx context.Context, tx *sql.Tx, ds, condition string, args ...any) ([]int64, error) {
	ids, err := revokeChunks(ctx, tx, ds, condition, args...)
	if err != nil || len(ids) == 0 {
		return ids, err
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM chunks WHERE dataset_id=?"+condition, append([]any{ds}, args...)...)
	return ids, err
}
func jsonList(value any) string {
	data, err := marshalJSON(value)
	if err != nil {
		panic(err)
	}
	return data
}
func (chunkRepo) DeleteByIDsTx(ctx context.Context, tx *sql.Tx, ds string, ids []int64) error {
	_, err := deleteChunks(ctx, tx, ds, " AND id IN (SELECT value FROM json_each(?))", jsonList(ids))
	return err
}
func (chunkRepo) DeleteByDocumentTx(ctx context.Context, tx *sql.Tx, ds, id string) ([]int64, error) {
	return deleteChunks(ctx, tx, ds, " AND document_id=?", id)
}
func (chunkRepo) DeleteByRawEntriesTx(ctx context.Context, tx *sql.Tx, ds string, ids []string) ([]int64, error) {
	return deleteChunks(ctx, tx, ds, " AND raw_entry_id IN (SELECT value FROM json_each(?))", jsonList(ids))
}
func (chunkRepo) DeleteByDatasetTx(ctx context.Context, tx *sql.Tx, ds string) ([]int64, error) {
	return deleteChunks(ctx, tx, ds, "")
}

const maxChunkRunes = 1600

// SplitChunks preserves source text, splitting at Markdown headings and bounding
// large sections. Headings inside fenced blocks remain part of the code.
func SplitChunks(text string) []ChunkRecord {
	var chunks []ChunkRecord
	var headings [6]string
	var body strings.Builder
	var fence string
	flush := func() {
		section := body.String()
		if strings.TrimSpace(section) == "" {
			return
		}
		body.Reset()
		var path []string
		for _, heading := range headings {
			if heading != "" {
				path = append(path, heading)
			}
		}
		headingPath := strings.Join(path, " > ")
		runes := []rune(section)
		for len(runes) > 0 {
			end := min(maxChunkRunes, len(runes))
			if end < len(runes) {
				for i := end - 1; i >= end/2; i-- {
					if runes[i] == '\n' {
						end = i + 1
						break
					}
				}
			}
			chunks = append(chunks, ChunkRecord{ChunkIndex: len(chunks), HeadingPath: headingPath, Text: string(runes[:end])})
			runes = runes[end:]
		}
	}
	for _, line := range strings.SplitAfter(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if fence != "" {
			if strings.HasPrefix(trimmed, fence) && strings.Trim(trimmed, fence[:1]) == "" {
				fence = ""
			}
		} else if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			n := len(trimmed) - len(strings.TrimLeft(trimmed, trimmed[:1]))
			fence = trimmed[:n]
		} else {
			level := len(trimmed) - len(strings.TrimLeft(trimmed, "#"))
			if level >= 1 && level <= 6 && level < len(trimmed) && trimmed[level] == ' ' {
				flush()
				headings[level-1] = strings.TrimSpace(strings.TrimRight(trimmed[level:], "#"))
				clear(headings[level:])
			}
		}
		body.WriteString(line)
	}
	flush()
	return chunks
}

func isMissing(err error) bool { return errors.Is(err, sql.ErrNoRows) }
