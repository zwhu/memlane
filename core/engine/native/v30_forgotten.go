package native

import (
	"context"
	"database/sql"
	"encoding/json"
)

func (e *Engine) SyncForgottenIndex(ctx context.Context, tx *sql.Tx, dataset, restored string, superseded []string) error {
	index := SearchIndexRepo{}
	if err := forgetMemoryIndexes(ctx, tx, dataset, superseded); err != nil {
		return err
	}
	if err := index.deleteTx(ctx, tx, "dataset_id=? AND memory_id=?", dataset, restored); err != nil {
		return err
	}
	var kind, title, content, rawTerms, rawPhrases string
	if err := tx.QueryRowContext(ctx, `SELECT kind,title,content,search_terms_json,source_phrases_json
 FROM memories WHERE dataset_id=? AND id=?`, dataset, restored).Scan(&kind, &title, &content, &rawTerms, &rawPhrases); err != nil {
		return err
	}
	var terms []string
	var phrases []SourcePhrase
	for _, field := range []struct {
		raw  string
		dest any
	}{{rawTerms, &terms}, {rawPhrases, &phrases}} {
		if err := json.Unmarshal([]byte(field.raw), field.dest); err != nil {
			return err
		}
	}
	texts := extractPhraseStrings(phrases)
	return indexMemory(ctx, tx, dataset, restored, kind, title, content, terms, texts)
}

func forgetMemoryIndexes(ctx context.Context, tx *sql.Tx, dataset string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	return (SearchIndexRepo{}).deleteTx(ctx, tx, "dataset_id=? AND memory_id IN (SELECT value FROM json_each(?))", dataset, jsonList(ids))
}
