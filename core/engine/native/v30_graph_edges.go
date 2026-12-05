package native

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/engine/native/internal/sqliteutil"
)

type GraphEdgeRepo struct{}

type GraphSource struct {
	DocumentID  string `json:"document_id"`
	ContentHash string `json:"content_hash"`
}

type GraphEdgeRecord struct {
	ID, DatasetID, SourceID, TargetID, Relation, Fact, SourceDate string
	Sources                                                       []GraphSource
}

func loadActiveEdge(ctx context.Context, tx *sql.Tx, edge *GraphEdgeRecord) error {
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT id,sources_json FROM graph_edges
		WHERE dataset_id=? AND src_id=? AND dst_id=? AND rel=? AND fact_text=? AND superseded_by IS NULL`,
		edge.DatasetID, edge.SourceID, edge.TargetID, edge.Relation, edge.Fact).Scan(&edge.ID, &raw)
	if isMissing(err) {
		edge.ID = uuid.NewString()
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(raw), &edge.Sources)
}

func (r GraphEdgeRepo) addSourceTx(ctx context.Context, tx *sql.Tx, edge GraphEdgeRecord, source GraphSource) error {
	if err := loadActiveEdge(ctx, tx, &edge); err != nil {
		return err
	}
	edge.Sources = append(edge.Sources, source)
	return r.UpsertEdgeSourcesTx(ctx, tx, edge)
}

func validateGraphSources(ctx context.Context, tx *sql.Tx, dataset string, sources []GraphSource) (string, error) {
	if len(sources) == 0 {
		return "", fmt.Errorf("%w: edge requires evidence", engine.ErrInvalidArgument)
	}
	sources = slices.Clone(sources)
	slices.SortFunc(sources, func(a, b GraphSource) int {
		if a.DocumentID != b.DocumentID {
			return cmp.Compare(a.DocumentID, b.DocumentID)
		}
		return cmp.Compare(a.ContentHash, b.ContentHash)
	})
	payload := jsonList(slices.Compact(sources))
	valid, err := sqliteutil.Value[bool](ctx, tx, `SELECT NOT EXISTS (
	 SELECT 1 FROM json_each(?) AS evidence WHERE NOT EXISTS (
	  SELECT 1 FROM memories WHERE dataset_id=? AND id=json_extract(evidence.value,'$.document_id')
	   AND content_hash=json_extract(evidence.value,'$.content_hash') AND lifecycle_state IN ('active','stale')
	 ))`, payload, dataset)
	if err == nil && !valid {
		err = fmt.Errorf("%w: edge evidence does not match current memory", engine.ErrInvalidArgument)
	}
	return payload, err
}

func (GraphEdgeRepo) UpsertEdgeSourcesTx(ctx context.Context, tx *sql.Tx, edge GraphEdgeRecord) error {
	sources, err := validateGraphSources(ctx, tx, edge.DatasetID, edge.Sources)
	if err != nil {
		return err
	}
	endpoints, err := sqliteutil.Value[int](ctx, tx, "SELECT count(*) FROM graph_entities WHERE dataset_id=? AND id IN (?,?)",
		edge.DatasetID, edge.SourceID, edge.TargetID)
	if err != nil {
		return err
	}
	if endpoints != 2 {
		return fmt.Errorf("%w: edge requires two endpoints in its dataset", engine.ErrInvalidArgument)
	}
	stamp := nowText()
	result, err := tx.ExecContext(ctx, `INSERT INTO graph_edges
		(id,dataset_id,src_id,dst_id,rel,norm_rel,fact_text,source_date,sources_json,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET
		src_id=excluded.src_id,dst_id=excluded.dst_id,rel=excluded.rel,norm_rel=excluded.norm_rel,
		fact_text=excluded.fact_text,source_date=excluded.source_date,sources_json=excluded.sources_json,updated_at=excluded.updated_at
		WHERE graph_edges.dataset_id=excluded.dataset_id AND graph_edges.superseded_by IS NULL`,
		edge.ID, edge.DatasetID, edge.SourceID, edge.TargetID, edge.Relation, NormalizeText(edge.Relation),
		edge.Fact, edge.SourceDate, sources, stamp, stamp)
	if err := requireAffectedRows(result, err, 1, engine.ErrNotFound); err != nil {
		return err
	}
	return indexGraphEdge(ctx, tx, edge.DatasetID, edge)
}

func (r GraphEdgeRepo) PruneDocumentTx(ctx context.Context, tx *sql.Tx, dataset, documentID string) error {
	return r.pruneDocumentsTx(ctx, tx, dataset, []string{documentID})
}

func (r GraphEdgeRepo) pruneDocumentsTx(ctx context.Context, tx *sql.Tx, dataset string, documentIDs []string) error {
	edges, err := sqliteutil.Query(ctx, tx, func(rows *sql.Rows) (GraphEdgeRecord, error) {
		edge := GraphEdgeRecord{DatasetID: dataset}
		var raw string
		if err := rows.Scan(&edge.ID, &edge.SourceID, &edge.TargetID, &edge.Relation, &edge.Fact, &edge.SourceDate, &raw); err != nil {
			return edge, err
		}
		return edge, json.Unmarshal([]byte(raw), &edge.Sources)
	}, `SELECT e.id,e.src_id,e.dst_id,e.rel,e.fact_text,e.source_date,e.sources_json
		FROM graph_edges e WHERE e.dataset_id=? AND EXISTS (
		SELECT 1 FROM json_each(e.sources_json) WHERE json_extract(value,'$.document_id') IN (SELECT value FROM json_each(?)))`,
		dataset, jsonList(documentIDs))
	if err != nil {
		return err
	}
	var removed, candidates []string
	for i := range edges {
		edge := &edges[i]
		edge.Sources = slices.DeleteFunc(edge.Sources, func(s GraphSource) bool { return slices.Contains(documentIDs, s.DocumentID) })
		if len(edge.Sources) == 0 {
			removed = append(removed, edge.ID)
			candidates = append(candidates, edge.SourceID, edge.TargetID)
		}
	}
	// Find surviving predecessors before removing their replacement edges.
	predecessors, err := sqliteutil.Query(ctx, tx, func(row *sql.Rows) (edge GraphEdgeRecord, err error) {
		err = row.Scan(&edge.ID, &edge.Relation, &edge.Fact)
		return
	}, `SELECT id,rel,fact_text FROM graph_edges
     WHERE dataset_id=? AND superseded_by IN (SELECT value FROM json_each(?))
       AND id NOT IN (SELECT value FROM json_each(?)) ORDER BY id`, dataset, jsonList(removed), jsonList(removed))
	if err != nil {
		return err
	}
	index := SearchIndexRepo{}
	for _, edge := range edges {
		if len(edge.Sources) > 0 {
			sources, err := validateGraphSources(ctx, tx, dataset, edge.Sources)
			if err != nil {
				return err
			}
			if err := sqliteutil.Exec(ctx, tx, "UPDATE graph_edges SET sources_json=?,updated_at=? WHERE dataset_id=? AND id=?", sources, nowText(), dataset, edge.ID); err != nil {
				return err
			}
			continue
		}
		if err := index.DeleteSourceTx(ctx, tx, dataset, "edge", edge.ID); err != nil {
			return err
		}
	}
	// Release active fact keys before restoring predecessors, while all FK targets still exist.
	if len(predecessors) > 0 {
		if err := sqliteutil.Exec(ctx, tx, `UPDATE graph_edges SET superseded_by=?
           WHERE dataset_id=? AND id IN (SELECT value FROM json_each(?))`, predecessors[0].ID, dataset, jsonList(removed)); err != nil {
			return err
		}
	}
	for _, edge := range predecessors {
		active, err := sqliteutil.Value[bool](ctx, tx, `UPDATE graph_edges AS predecessor SET
         superseded_by=(SELECT id FROM graph_edges active WHERE active.dataset_id=predecessor.dataset_id
           AND active.src_id=predecessor.src_id AND active.dst_id=predecessor.dst_id
           AND active.rel=predecessor.rel AND active.fact_text=predecessor.fact_text AND active.superseded_by IS NULL),
         superseded_at=''
         WHERE dataset_id=? AND id=? RETURNING superseded_by IS NULL`, dataset, edge.ID)
		if err != nil {
			return err
		}
		if active {
			if err := indexGraphEdge(ctx, tx, dataset, edge); err != nil {
				return err
			}
		}
	}
	if err := sqliteutil.Exec(ctx, tx, "DELETE FROM graph_edges WHERE dataset_id=? AND id IN (SELECT value FROM json_each(?))", dataset, jsonList(removed)); err != nil {
		return err
	}
	const orphans = `SELECT id FROM graph_entities AS entity WHERE dataset_id=?
	 AND id IN (SELECT value FROM json_each(?)) AND NOT EXISTS (
	 SELECT 1 FROM graph_edges WHERE dataset_id=entity.dataset_id AND (src_id=entity.id OR dst_id=entity.id))`
	args := []any{dataset, jsonList(candidates)}
	if err := index.deleteTx(ctx, tx, "entity_id IN ("+orphans+") AND dataset_id=? AND source_kind='entity'", append(args, dataset)...); err != nil {
		return err
	}
	return sqliteutil.Exec(ctx, tx, "DELETE FROM graph_entities WHERE id IN ("+orphans+") AND dataset_id=?",
		append(args, dataset)...)
}

// upsertEntityTx merges aliases by their normalized spelling.
func (GraphEdgeRepo) upsertEntityTx(ctx context.Context, tx *sql.Tx, ds string, entity entityOutput) (string, error) {
	id, stamp := uuid.NewString(), nowText()
	norm := NormalizeText(entity.Name)
	var raw string
	err := tx.QueryRowContext(ctx, "SELECT id,aliases_json FROM graph_entities WHERE dataset_id=? AND entity_type=? AND norm_name=?", ds, entity.Type, norm).Scan(&id, &raw)
	aliases := []string{}
	if err == nil {
		if err := json.Unmarshal([]byte(raw), &aliases); err != nil {
			return "", err
		}
	} else if !isMissing(err) {
		return "", err
	}
	all := slices.Concat(aliases, entity.Aliases)
	aliases = aliases[:0]
	seen := map[string]bool{norm: true, "": true}
	for _, alias := range all {
		key := NormalizeText(alias)
		if !seen[key] {
			aliases = append(aliases, alias)
			seen[key] = true
		}
	}
	err = tx.QueryRowContext(ctx, `INSERT INTO graph_entities(id,dataset_id,name,norm_name,entity_type,summary,aliases_json,created_at,updated_at)
VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET aliases_json=excluded.aliases_json,updated_at=excluded.updated_at RETURNING name,summary`,
		id, ds, entity.Name, norm, entity.Type, entity.Summary, jsonList(aliases), stamp, stamp).Scan(&entity.Name, &entity.Summary)
	if err != nil {
		return "", err
	}
	err = replaceGraphIndex(ctx, tx, ds, "entity", id, SearchIndexChunk{
		EntityID: id,
		ChunkRecord: ChunkRecord{DatasetID: ds, Kind: "entity", Title: entity.Name,
			Text: strings.Join(append([]string{entity.Name, entity.Summary}, aliases...), " ")},
	})
	return id, err
}
