package native

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/google/uuid"
	"slices"
	"strings"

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
	sources = slices.Compact(sources)
	for _, source := range sources {
		var found int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM memories WHERE dataset_id=? AND id=? AND content_hash=?
			AND lifecycle_state IN ('active','stale')`, dataset, source.DocumentID, source.ContentHash).Scan(&found)
		if isMissing(err) {
			return "", fmt.Errorf("%w: edge evidence does not match current memory", engine.ErrInvalidArgument)
		}
		if err != nil {
			return "", err
		}
	}
	return marshalJSON(sources)
}

func (GraphEdgeRepo) UpsertEdgeSourcesTx(ctx context.Context, tx *sql.Tx, edge GraphEdgeRecord) error {
	sources, err := validateGraphSources(ctx, tx, edge.DatasetID, edge.Sources)
	if err != nil {
		return err
	}
	var endpoints int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM graph_entities WHERE dataset_id=? AND id IN (?,?)",
		edge.DatasetID, edge.SourceID, edge.TargetID).Scan(&endpoints); err != nil {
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
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return engine.ErrNotFound
	}
	index := SearchIndexRepo{}
	if err := index.DeleteSourceTx(ctx, tx, edge.DatasetID, "edge", edge.ID); err != nil {
		return err
	}
	_, err = index.InsertTx(ctx, tx, SearchIndexChunk{EdgeID: edge.ID,
		ChunkRecord: ChunkRecord{DatasetID: edge.DatasetID, Kind: "edge", Title: edge.Relation, Text: edge.Fact}})
	return err
}

func (r GraphEdgeRepo) PruneDocumentTx(ctx context.Context, tx *sql.Tx, dataset, documentID string) error {
	return r.pruneDocumentsTx(ctx, tx, dataset, []string{documentID})
}

func (r GraphEdgeRepo) pruneDocumentsTx(ctx context.Context, tx *sql.Tx, dataset string, documentIDs []string) error {
	rows, err := tx.QueryContext(ctx, `SELECT e.id,e.src_id,e.dst_id,e.rel,e.fact_text,e.source_date,e.sources_json
		FROM graph_edges e WHERE e.dataset_id=? AND EXISTS (
		SELECT 1 FROM json_each(e.sources_json) WHERE json_extract(value,'$.document_id') IN (SELECT value FROM json_each(?)))`,
		dataset, jsonList(documentIDs))
	if err != nil {
		return err
	}
	edges, err := sqliteutil.CollectRows(rows, func(rows *sql.Rows) (GraphEdgeRecord, error) {
		edge := GraphEdgeRecord{DatasetID: dataset}
		var raw string
		if err := rows.Scan(&edge.ID, &edge.SourceID, &edge.TargetID, &edge.Relation, &edge.Fact, &edge.SourceDate, &raw); err != nil {
			return edge, err
		}
		return edge, json.Unmarshal([]byte(raw), &edge.Sources)
	})
	if err != nil {
		return err
	}
	var removed []string
	for i := range edges {
		edge := &edges[i]
		edge.Sources = slices.DeleteFunc(edge.Sources, func(s GraphSource) bool { return slices.Contains(documentIDs, s.DocumentID) })
		if len(edge.Sources) == 0 {
			removed = append(removed, edge.ID)
		}
	}
	// Find surviving predecessors before removing their replacement edges.
	rows, err = tx.QueryContext(ctx, `SELECT id,rel,fact_text FROM graph_edges
     WHERE dataset_id=? AND superseded_by IN (SELECT value FROM json_each(?))
       AND id NOT IN (SELECT value FROM json_each(?))`, dataset, jsonList(removed), jsonList(removed))
	if err != nil {
		return err
	}
	predecessors, err := sqliteutil.CollectRows(rows, func(row *sql.Rows) (edge GraphEdgeRecord, err error) {
		err = row.Scan(&edge.ID, &edge.Relation, &edge.Fact)
		return
	})
	if err != nil {
		return err
	}
	slices.SortFunc(predecessors, func(a, b GraphEdgeRecord) int { return cmp.Compare(a.ID, b.ID) })
	index := SearchIndexRepo{}
	for _, edge := range edges {
		if len(edge.Sources) > 0 {
			sources, err := validateGraphSources(ctx, tx, dataset, edge.Sources)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE graph_edges SET sources_json=?,updated_at=? WHERE dataset_id=? AND id=?", sources, nowText(), dataset, edge.ID); err != nil {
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
		if _, err := tx.ExecContext(ctx, `UPDATE graph_edges SET superseded_by=?
           WHERE dataset_id=? AND id IN (SELECT value FROM json_each(?))`, predecessors[0].ID, dataset, jsonList(removed)); err != nil {
			return err
		}
	}
	for _, edge := range predecessors {
		var active bool
		err := tx.QueryRowContext(ctx, `UPDATE graph_edges AS predecessor SET
         superseded_by=(SELECT id FROM graph_edges active WHERE active.dataset_id=predecessor.dataset_id
           AND active.src_id=predecessor.src_id AND active.dst_id=predecessor.dst_id
           AND active.rel=predecessor.rel AND active.fact_text=predecessor.fact_text AND active.superseded_by IS NULL),
         superseded_at=''
         WHERE dataset_id=? AND id=? RETURNING superseded_by IS NULL`, dataset, edge.ID).Scan(&active)
		if err != nil {
			return err
		}
		if !active {
			continue
		}
		if err := index.DeleteSourceTx(ctx, tx, dataset, "edge", edge.ID); err != nil {
			return err
		}
		if _, err := index.InsertTx(ctx, tx, SearchIndexChunk{EdgeID: edge.ID, ChunkRecord: ChunkRecord{DatasetID: dataset, Kind: "edge", Title: edge.Relation, Text: edge.Fact}}); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM graph_edges WHERE dataset_id=? AND id IN (SELECT value FROM json_each(?))", dataset, jsonList(removed)); err != nil {
		return err
	}
	for _, edge := range edges {
		if len(edge.Sources) > 0 {
			continue
		}
		for _, id := range []string{edge.SourceID, edge.TargetID} {
			var orphan int
			if err := tx.QueryRowContext(ctx, `SELECT NOT EXISTS (
				SELECT 1 FROM graph_edges WHERE dataset_id=? AND (src_id=? OR dst_id=?))`, dataset, id, id).Scan(&orphan); err != nil {
				return err
			}
			if orphan == 0 {
				continue
			}
			if err := index.DeleteSourceTx(ctx, tx, dataset, "entity", id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM graph_entities WHERE dataset_id=? AND id=?", dataset, id); err != nil {
				return err
			}
		}
	}
	return nil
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
	index := SearchIndexRepo{}
	if err := index.DeleteSourceTx(ctx, tx, ds, "entity", id); err != nil {
		return "", err
	}
	_, err = index.InsertTx(ctx, tx, SearchIndexChunk{EntityID: id, ChunkRecord: ChunkRecord{DatasetID: ds, Kind: "entity", Title: entity.Name, Text: strings.Join(append([]string{entity.Name, entity.Summary}, aliases...), " ")}})
	return id, err
}
