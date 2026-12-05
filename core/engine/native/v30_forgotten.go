package native

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/google/uuid"
)

func (e *Engine) SyncForgottenIndex(ctx context.Context, tx *sql.Tx, dataset, restored string, superseded []string) error {
	index := SearchIndexRepo{}
	if err := v30ForgetMemoryIndexes(ctx, tx, dataset, superseded); err != nil {
		return err
	}
	if err := index.deleteTx(ctx, tx, "dataset_id=? AND memory_id=?", dataset, restored); err != nil {
		return err
	}
	var kind, title, content, rawTerms, rawPhrases, rawEdges, hash string
	if err := tx.QueryRowContext(ctx, `SELECT kind,title,content,search_terms_json,source_phrases_json,
 coalesce(json_extract(meta_json,'$.forgotten_edges'),'[]'),content_hash
 FROM memories WHERE dataset_id=? AND id=?`, dataset, restored).Scan(&kind, &title, &content, &rawTerms, &rawPhrases, &rawEdges, &hash); err != nil {
		return err
	}
	var terms []string
	var phrases []SourcePhrase
	var edges []forgottenEdge
	for _, field := range []struct {
		raw  string
		dest any
	}{{rawTerms, &terms}, {rawPhrases, &phrases}, {rawEdges, &edges}} {
		if err := json.Unmarshal([]byte(field.raw), field.dest); err != nil {
			return err
		}
	}
	texts := extractPhraseStrings(phrases)
	if err := v30IndexMemory(ctx, tx, dataset, restored, kind, title, content, terms, texts); err != nil {
		return err
	}
	for _, edge := range edges {
		if err := restoreForgottenEdge(ctx, tx, edge, dataset, GraphSource{DocumentID: restored, ContentHash: hash}); err != nil {
			return err
		}
	}
	return nil
}

type forgottenEdge struct {
	GraphEdgeRecord
	From, To entityOutput
}

func v30ForgetMemoryIndexes(ctx context.Context, tx *sql.Tx, dataset string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	for _, id := range ids {
		_, err := tx.ExecContext(ctx, `UPDATE memories SET meta_json=json_set(meta_json,'$.forgotten_edges',
 json((SELECT json_group_array(json_object('SourceID',e.src_id,'TargetID',e.dst_id,
 'Relation',e.rel,'Fact',e.fact_text,'SourceDate',e.source_date,
 'From',json_object('name',src.name,'entity_type',src.entity_type,'summary',src.summary,'aliases',json(src.aliases_json)),
 'To',json_object('name',dst.name,'entity_type',dst.entity_type,'summary',dst.summary,'aliases',json(dst.aliases_json))))
 FROM graph_edges e JOIN graph_entities src ON src.dataset_id=e.dataset_id AND src.id=e.src_id
 JOIN graph_entities dst ON dst.dataset_id=e.dataset_id AND dst.id=e.dst_id WHERE e.dataset_id=?
 AND e.superseded_by IS NULL AND EXISTS(SELECT 1 FROM json_each(e.sources_json) WHERE json_extract(value,'$.document_id')=?))))
 WHERE dataset_id=? AND id=?`, dataset, id, dataset, id)
		if err != nil {
			return err
		}
		if err := (SearchIndexRepo{}).deleteTx(ctx, tx, "dataset_id=? AND memory_id=?", dataset, id); err != nil {
			return err
		}
	}
	return (GraphEdgeRepo{}).pruneDocumentsTx(ctx, tx, dataset, ids)
}

func restoreForgottenEdge(ctx context.Context, tx *sql.Tx, edge forgottenEdge, dataset string, source GraphSource) error {
	repo := GraphEdgeRepo{}
	edge.DatasetID = dataset
	var err error
	edge.SourceID, err = resolveForgottenEntity(ctx, tx, repo, dataset, edge.SourceID, edge.From)
	if err != nil {
		return err
	}
	edge.TargetID, err = resolveForgottenEntity(ctx, tx, repo, dataset, edge.TargetID, edge.To)
	if err != nil || edge.SourceID == edge.TargetID {
		return err
	}
	var id, sources string
	err = tx.QueryRowContext(ctx, `SELECT id,sources_json FROM graph_edges WHERE dataset_id=? AND src_id=? AND dst_id=?
 AND rel=? AND fact_text=? AND superseded_by IS NULL`, dataset, edge.SourceID, edge.TargetID, edge.Relation, edge.Fact).Scan(&id, &sources)
	if err == nil {
		edge.ID = id
		if err := json.Unmarshal([]byte(sources), &edge.Sources); err != nil {
			return err
		}
	} else {
		if !isMissing(err) {
			return err
		}
		edge.ID = uuid.NewString()
	}
	edge.Sources = append(edge.Sources, source)
	return repo.UpsertEdgeSourcesTx(ctx, tx, edge.GraphEdgeRecord)
}

func resolveForgottenEntity(ctx context.Context, tx *sql.Tx, repo GraphEdgeRepo, dataset, id string, snapshot entityOutput) (string, error) {
	var found string
	err := tx.QueryRowContext(ctx, "SELECT id FROM graph_entities WHERE dataset_id=? AND id=?", dataset, id).Scan(&found)
	if isMissing(err) {
		return repo.upsertEntityTx(ctx, tx, dataset, snapshot)
	}
	return found, err
}
