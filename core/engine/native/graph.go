package native

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/zwhu/memlane/core/engine"
)

type EntityInput struct {
	Name, Type, Summary string
	Aliases             []string
}
type EdgeInput struct {
	Source, Target                     int // Indexes into the accompanying entity inputs.
	Relationship, FactText, SourceDate string
}
type EntityGlossaryEntry struct {
	ID, Name, Type, Summary string
}
type semanticEdge struct {
	ID, Source, Target, Relationship, Text, Date string
	Superseded                                   bool
}

func UpsertEntitiesAndEdgesTx(ctx context.Context, tx *sql.Tx, ds, documentID, hash string, entities []EntityInput, edges []EdgeInput) error {
	return upsertEntitiesAndEdgesTx(ctx, tx, ds, documentID, hash, entities, edges, true)
}

func upsertEntitiesAndEdgesTx(ctx context.Context, tx *sql.Tx, ds, documentID, hash string, entities []EntityInput, edges []EdgeInput, markDirty bool) error {
	var current string
	err := tx.QueryRowContext(ctx, "SELECT content_hash FROM documents WHERE dataset_id=? AND id=? AND lifecycle_state='active'", ds, documentID).Scan(&current)
	if isMissing(err) {
		return engine.ErrNotFound
	}
	if err != nil {
		return err
	}
	if hash != current {
		return engine.ErrConflict
	}
	linked := make([]bool, len(entities))
	for _, edge := range edges {
		if edge.Source < 0 || edge.Source >= len(entities) || edge.Target < 0 || edge.Target >= len(entities) || strings.TrimSpace(edge.Relationship) == "" {
			return engine.ErrInvalidArgument
		}
		linked[edge.Source], linked[edge.Target] = true, true
	}
	ids := make([]string, len(entities))
	stamp := nowText()
	for i, ent := range entities {
		norm := NormalizeText(ent.Name)
		if norm == "" {
			return engine.ErrInvalidArgument
		}
		if ent.Type == "" {
			ent.Type = "concept"
		}
		err := tx.QueryRowContext(ctx, `INSERT INTO entities(id,dataset_id,name,entity_type,norm_name,summary,updated_at) VALUES(?,?,?,?,?,?,?)
  ON CONFLICT(dataset_id,entity_type,norm_name) DO UPDATE SET name=excluded.name,
  summary=coalesce(nullif(excluded.summary,''),entities.summary),updated_at=excluded.updated_at RETURNING id`,
			uuid.NewString(), ds, ent.Name, ent.Type, norm, ent.Summary, stamp).Scan(&ids[i])
		if err != nil {
			return err
		}
		for _, alias := range append([]string{ent.Name}, ent.Aliases...) {
			if norm := NormalizeText(alias); norm != "" {
				if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO entity_aliases(dataset_id,norm_alias,entity_id) VALUES(?,?,?)", ds, norm, ids[i]); err != nil {
					return err
				}
			}
		}
	}
	for _, edge := range edges {
		src, dst := ids[edge.Source], ids[edge.Target]
		var id string
		err := tx.QueryRowContext(ctx, `SELECT id FROM edges WHERE dataset_id=? AND src_id=? AND dst_id=? AND rel=? AND fact_text=? AND superseded_by IS NULL ORDER BY seq DESC LIMIT 1`, ds, src, dst, edge.Relationship, edge.FactText).Scan(&id)
		if isMissing(err) {
			id = uuid.NewString()
			_, err = tx.ExecContext(ctx, `INSERT INTO edges(id,dataset_id,src_id,dst_id,rel,fact_text,source_date,created_at) VALUES(?,?,?,?,?,?,?,?)`, id, ds, src, dst, edge.Relationship, edge.FactText, edge.SourceDate, stamp)
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO edge_sources(dataset_id,edge_id,document_id,content_hash) VALUES(?,?,?,?)`, ds, id, documentID, hash); err != nil {
			return err
		}
	}
	var unlinkedIDs []string
	for i, id := range ids {
		if !linked[i] {
			unlinkedIDs = append(unlinkedIDs, id)
		}
	}
	if len(unlinkedIDs) > 0 {
		if err := mergeGraphDocumentEntities(ctx, tx, ds, documentID, hash, unlinkedIDs); err != nil {
			return err
		}
	}
	if markDirty && len(entities) > 0 {
		return markGraphDirty(ctx, tx, ds)
	}
	return nil
}

const graphMetadata = `(CASE WHEN json_valid(metadata_json) THEN metadata_json ELSE '{}' END)`
const graphEntityIDs = `(CASE WHEN json_type(` + graphMetadata + `,'$.graph_entity_ids')='array'
 THEN json_extract(` + graphMetadata + `,'$.graph_entity_ids') ELSE '[]' END)`
const graphEntityHash = `json_extract(` + graphMetadata + `,'$.graph_entity_hash')`
const currentGraphEntityHash = `(coalesce(` + graphEntityHash + `,'')='' OR ` + graphEntityHash + `=d.content_hash)`

func mergeGraphDocumentEntities(ctx context.Context, tx *sql.Tx, ds, id, hash string, ids []string) error {
	_, err := tx.ExecContext(ctx, `UPDATE documents SET metadata_json=json_set(
 CASE WHEN json_type(`+graphMetadata+`)='object' THEN `+graphMetadata+` ELSE '{}' END,
 '$.graph_entity_hash',?1,
 '$.graph_entity_ids',json((SELECT json_group_array(value) FROM (
   SELECT value FROM json_each(?2)
   UNION
   SELECT value FROM json_each(CASE WHEN `+graphEntityHash+`=?1 THEN `+graphEntityIDs+` ELSE '[]' END) WHERE type='text'
 ))))
 WHERE dataset_id=?3 AND id=?4`, hash, jsonList(ids), ds, id)
	return err
}

func markGraphDirty(ctx context.Context, tx *sql.Tx, ds string) error {
	_, err := tx.ExecContext(ctx, `UPDATE datasets SET conflict_dirty=1,
  conflict_next_retry_at=CASE WHEN conflict_next_retry_at='exhausted' THEN '' ELSE conflict_next_retry_at END,
  conflict_last_error=CASE WHEN conflict_next_retry_at='exhausted' THEN '' ELSE conflict_last_error END,
  conflict_updated_at=? WHERE id=?`, nowText(), ds)
	return err
}
func deleteGraphDocumentSources(ctx context.Context, tx *sql.Tx, ds, id string) error {
	return revokeGraphDocumentSources(ctx, tx, ds, id, "")
}

func revokeGraphDocumentSources(ctx context.Context, tx *sql.Tx, ds, id, keepHash string) error {
	return revokeGraphDocumentSourcesWithDirty(ctx, tx, ds, id, keepHash, true)
}

func revokeGraphDocumentSourcesWithDirty(ctx context.Context, tx *sql.Tx, ds, id, keepHash string, markDirty bool) error {
	const sources = " FROM edge_sources WHERE dataset_id=? AND document_id=? AND (?='' OR content_hash<>?)"
	args := []any{ds, id, keepHash, keepHash}
	rows, err := tx.QueryContext(ctx, "SELECT DISTINCT edge_id"+sources, args...)
	if err != nil {
		return err
	}
	affected, err := collectRows(rows, func(rows *sql.Rows) (string, error) { var id string; err := rows.Scan(&id); return id, err })
	if err != nil {
		return err
	}
	revoked, err := tx.ExecContext(ctx, `UPDATE documents
 SET metadata_json=json_remove(`+graphMetadata+`,'$.graph_entity_ids','$.graph_entity_hash')
 WHERE dataset_id=? AND id=? AND json_array_length(`+graphEntityIDs+`)>0
 AND (?='' OR coalesce(`+graphEntityHash+`,'')<>?)`, args...)
	if err != nil {
		return err
	}
	revokedDocEntities, err := revoked.RowsAffected()
	if err != nil {
		return err
	}
	if len(affected) == 0 && revokedDocEntities == 0 {
		if keepHash != "" && markDirty {
			return markGraphDirty(ctx, tx, ds)
		}
		return nil
	}
	if len(affected) > 0 {
		if _, err := tx.ExecContext(ctx, "DELETE"+sources, args...); err != nil {
			return err
		}
		orphan := `SELECT id FROM edges WHERE dataset_id=? AND id IN (SELECT value FROM json_each(?))
 AND NOT EXISTS(SELECT 1 FROM edge_sources s WHERE s.dataset_id=edges.dataset_id AND s.edge_id=edges.id)`
		if keepHash == "" {
			orphan = `SELECT id FROM edges WHERE dataset_id=? AND id IN (SELECT value FROM json_each(?))
 AND NOT EXISTS(SELECT 1 FROM edge_sources s JOIN documents d ON d.dataset_id=s.dataset_id AND d.id=s.document_id AND d.content_hash=s.content_hash
 WHERE s.dataset_id=edges.dataset_id AND s.edge_id=edges.id AND d.lifecycle_state='active')`
		}
		if _, err := tx.ExecContext(ctx, "UPDATE edges SET superseded_by=NULL,superseded_at='' WHERE dataset_id=? AND superseded_by IN ("+orphan+")", ds, ds, jsonList(affected)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM edges WHERE id IN ("+orphan+")", ds, jsonList(affected)); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM entities WHERE dataset_id=?
 AND NOT EXISTS(SELECT 1 FROM edges WHERE dataset_id=entities.dataset_id AND (src_id=entities.id OR dst_id=entities.id))
 AND NOT EXISTS(
   SELECT 1 FROM documents d WHERE d.dataset_id=entities.dataset_id AND d.lifecycle_state='active'
   AND `+currentGraphEntityHash+`
   AND EXISTS(SELECT 1 FROM json_each(`+graphEntityIDs+`) j WHERE j.value=entities.id)
 )`, ds); err != nil {
		return err
	}
	if markDirty {
		return markGraphDirty(ctx, tx, ds)
	}
	return nil
}

func (e *Engine) QueryEntityGlossary(ctx context.Context, ds, query string, limit int) ([]EntityGlossaryEntry, error) {
	end, err := e.begin()
	if err != nil {
		return nil, err
	}
	defer end()
	var items []EntityGlossaryEntry
	err = e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		if err := requireDataset(ctx, tx, ds); err != nil {
			return err
		}
		items, err = queryGlossary(ctx, tx, ds, query, min(pageLimit(limit, 20), 250))
		return err
	})
	return items, err
}
func scanEntity(rows *sql.Rows) (EntityGlossaryEntry, error) {
	var ent EntityGlossaryEntry
	err := rows.Scan(&ent.ID, &ent.Name, &ent.Type, &ent.Summary)
	return ent, err
}
func queryGlossary(ctx context.Context, tx *sql.Tx, ds, query string, limit int) ([]EntityGlossaryEntry, error) {
	rows, err := tx.QueryContext(ctx, `SELECT e.id,e.name,e.entity_type,e.summary FROM entities e WHERE e.dataset_id=? AND
 (?='' OR instr(e.norm_name,?)>0 OR instr(lower(e.entity_type),?)>0 OR
 EXISTS(SELECT 1 FROM entity_aliases a WHERE a.dataset_id=e.dataset_id AND a.entity_id=e.id AND instr(a.norm_alias,?)>0) OR
 EXISTS(SELECT 1 FROM edges g JOIN edge_sources s ON s.dataset_id=g.dataset_id AND s.edge_id=g.id
 JOIN documents d ON d.dataset_id=s.dataset_id AND d.id=s.document_id AND d.lifecycle_state='active' AND d.content_hash=s.content_hash
 WHERE g.dataset_id=e.dataset_id AND g.superseded_by IS NULL AND (g.src_id=e.id OR g.dst_id=e.id) AND
 EXISTS(SELECT 1 FROM json_each(d.metadata_json,'$.node_set') WHERE lower(value)=?)))
 ORDER BY (SELECT COUNT(*) FROM edges g WHERE g.dataset_id=e.dataset_id AND g.superseded_by IS NULL AND (g.src_id=e.id OR g.dst_id=e.id)) DESC,e.updated_at DESC,e.id LIMIT ?`,
		ds, NormalizeText(query), NormalizeText(query), NormalizeText(query), NormalizeText(query), NormalizeText(query), limit)
	if err != nil {
		return nil, err
	}
	return collectRows(rows, scanEntity)
}
func aliasSeeds(ctx context.Context, tx *sql.Tx, ds, query string, compiled CompiledFTSQuery, excludeCode ...bool) ([]EntityGlossaryEntry, error) {
	terms := compiled.Terms
	if compiled.aliasTerms != nil {
		terms = compiled.aliasTerms
	}
	aliases := append([]string{NormalizeText(query)}, terms...)
	aliases = append(aliases, strings.Fields(NormalizeText(query))...)
	aliases = uniqueStrings(aliases)
	aliases = aliases[:min(32, len(aliases))]
	statement := `SELECT e.id,e.name,e.entity_type,e.summary FROM entities e JOIN (
 SELECT entity_id,MAX(norm_alias=?) AS exact_match FROM entity_aliases WHERE dataset_id=? AND norm_alias IN(SELECT value FROM json_each(?)) GROUP BY entity_id
 ) a ON a.entity_id=e.id WHERE e.dataset_id=?`
	if len(excludeCode) > 0 && excludeCode[0] {
		const incident = `g.dataset_id=e.dataset_id AND (g.src_id=e.id OR g.dst_id=e.id)`
		const docEntity = `d.dataset_id=e.dataset_id AND EXISTS(SELECT 1 FROM json_each(` + graphEntityIDs + `) j WHERE j.value=e.id)`
		statement += ` AND (
 EXISTS(SELECT 1 FROM edges g JOIN edge_sources s ON s.dataset_id=g.dataset_id AND s.edge_id=g.id
   JOIN documents d ON d.dataset_id=s.dataset_id AND d.id=s.document_id AND d.content_hash=s.content_hash
   WHERE ` + incident + ` AND d.lifecycle_state='active' AND d.kind<>'code')
 OR EXISTS(SELECT 1 FROM documents d WHERE ` + docEntity + `
   AND d.lifecycle_state='active' AND d.kind<>'code' AND ` + currentGraphEntityHash + `)
 OR (NOT EXISTS(SELECT 1 FROM edges g WHERE ` + incident + `)
   AND NOT EXISTS(SELECT 1 FROM documents d WHERE ` + docEntity + ` AND d.kind='code'))
 )`
	}
	rows, err := tx.QueryContext(ctx, statement+` ORDER BY a.exact_match DESC,e.updated_at DESC,e.id LIMIT 10`,
		NormalizeText(query), ds, jsonList(aliases), ds)
	if err != nil {
		return nil, err
	}
	return collectRows(rows, scanEntity)
}

const edgeColumns = `g.id,g.src_id,g.dst_id,g.rel,g.fact_text,g.source_date,g.superseded_by IS NOT NULL`

func scanEdge(rows *sql.Rows) (semanticEdge, error) {
	var edge semanticEdge
	err := rows.Scan(&edge.ID, &edge.Source, &edge.Target, &edge.Relationship, &edge.Text, &edge.Date, &edge.Superseded)
	return edge, err
}

const activeSourceJoin = ` FROM edge_sources s JOIN documents d ON d.dataset_id=s.dataset_id AND d.id=s.document_id AND d.content_hash=s.content_hash
 WHERE s.dataset_id=? AND s.edge_id=? AND d.lifecycle_state='active'`

func edgeDocs(ctx context.Context, tx *sql.Tx, ds, edge string, limit int, filter *recallScope) ([]engine.GraphNode, error) {
	query := `SELECT DISTINCT d.id,d.title,d.kind,d.metadata_json` + activeSourceJoin
	args := []any{ds, edge}
	if filter != nil {
		query += " AND d.id IN (SELECT chunks.document_id FROM chunks" + recallJoins + " WHERE " + filter.where + ")"
		args = append(args, filter.args...)
	}
	rows, err := tx.QueryContext(ctx, query+" ORDER BY d.id LIMIT ?", append(args, limit)...)
	if err != nil {
		return nil, err
	}
	return collectRows(rows, func(rows *sql.Rows) (engine.GraphNode, error) {
		var node engine.GraphNode
		var kind, raw string
		if err := rows.Scan(&node.ID, &node.Label, &kind, &raw); err != nil {
			return node, err
		}
		meta, err := objectJSON(raw)
		sets := nodeSets(meta)
		node.Properties = map[string]any{"stage": "document", "document_id": node.ID, "kind": mappedKind(kind), "belongs_to_set": sets, "node_sets": sets}
		node.ID = "doc:" + node.ID
		node.Type = "Document"
		return node, err
	})
}
func (e *Engine) Graph(ctx context.Context, req engine.GraphRequest) (engine.GraphPayload, error) {
	out := engine.GraphPayload{Nodes: []engine.GraphNode{}, Edges: []engine.GraphEdge{}, ColorMaps: map[string]map[string]string{"node_set": {}}}
	end, err := e.begin()
	if err != nil {
		return out, err
	}
	defer end()
	ds := req.Scope.DatasetID
	err = e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		if err := requireDataset(ctx, tx, ds); err != nil {
			return err
		}
		entities, err := queryGlossary(ctx, tx, ds, req.Filter, 250)
		if err != nil {
			return err
		}
		positions := map[string]int{}
		ids := make([]string, 0, len(entities))
		entitySets := map[string][]string{}
		for _, ent := range entities {
			positions["ent:"+ent.ID] = len(out.Nodes)
			ids = append(ids, ent.ID)
			out.Nodes = append(out.Nodes, engine.GraphNode{ID: "ent:" + ent.ID, Label: ent.Name, Type: ent.Type, Properties: map[string]any{"stage": "entity", "entity_type": ent.Type, "summary": ent.Summary}})
		}
		rows, err := tx.QueryContext(ctx, `SELECT `+edgeColumns+` FROM edges g WHERE g.dataset_id=? AND g.superseded_by IS NULL
   AND g.src_id IN (SELECT value FROM json_each(?2)) AND g.dst_id IN (SELECT value FROM json_each(?2))
   ORDER BY g.seq DESC LIMIT 1500`, ds, jsonList(ids))
		if err != nil {
			return err
		}
		edges, err := collectRows(rows, scanEdge)
		if err != nil {
			return err
		}
		for _, edge := range edges {
			if len(out.Edges) >= 1500 {
				break
			}
			docs, err := edgeDocs(ctx, tx, ds, edge.ID, 300, nil)
			if err != nil {
				return err
			}
			var docIDs []string
			var provenance []engine.GraphEdge
			for _, doc := range docs {
				if _, exists := positions[doc.ID]; !exists {
					if len(out.Nodes) >= 300 || len(out.Edges)+len(provenance)+1 >= 1500 {
						continue
					}
					positions[doc.ID] = len(out.Nodes)
					out.Nodes = append(out.Nodes, doc)
				}
				docID := doc.Properties["document_id"].(string)
				docIDs = append(docIDs, docID)
				sets := doc.Properties["node_sets"].([]string)
				entitySets[edge.Source] = append(entitySets[edge.Source], sets...)
				entitySets[edge.Target] = append(entitySets[edge.Target], sets...)
				provenance = append(provenance, engine.GraphEdge{ID: "src:" + edge.ID + ":" + docID, Source: "ent:" + edge.Source, Target: doc.ID, Label: "sourced_from", Relationship: "sourced_from", Properties: map[string]any{"edge_class": "provenance", "document_id": docID}})
			}
			if docIDs == nil {
				docIDs = []string{}
			}
			out.Edges = append(out.Edges, engine.GraphEdge{ID: "edge:" + edge.ID, Source: "ent:" + edge.Source, Target: "ent:" + edge.Target, Label: edge.Relationship, Relationship: edge.Relationship,
				Properties: map[string]any{"edge_class": "semantic", "fact_text": edge.Text, "source_date": edge.Date, "document_ids": docIDs}})
			out.Edges = append(out.Edges, provenance[:min(1500-len(out.Edges), len(provenance))]...)
		}
		palette := []string{"#4F86C6", "#5A9976", "#AB7457", "#9474AF", "#B4914B"}
		for _, ent := range entities {
			sets := uniqueStrings(entitySets[ent.ID])
			if len(sets) == 0 {
				sets = []string{"uncategorized"}
			}
			slices.Sort(sets)
			node := out.Nodes[positions["ent:"+ent.ID]]
			node.Properties["belongs_to_set"], node.Properties["node_sets"] = sets, sets
		}
		colors := out.ColorMaps["node_set"]
		for _, node := range out.Nodes {
			for _, set := range node.Properties["node_sets"].([]string) {
				if _, exists := colors[set]; !exists {
					colors[set] = palette[len(colors)%len(palette)]
				}
			}
		}
		out.OK = true
		return fitGraph(&out)
	})
	return out, err
}

func edgeActiveDocIDs(ctx context.Context, tx *sql.Tx, ds string, edgeIDs []string, filter *recallScope) (map[string][]string, error) {
	docs := make(map[string][]string, len(edgeIDs))
	if len(edgeIDs) == 0 {
		return docs, nil
	}
	query := `SELECT DISTINCT s.edge_id,d.id
 FROM edge_sources s
 JOIN documents d ON d.dataset_id=s.dataset_id AND d.id=s.document_id AND d.content_hash=s.content_hash
 WHERE s.dataset_id=? AND s.edge_id IN (SELECT value FROM json_each(?)) AND d.lifecycle_state='active'`
	args := []any{ds, jsonList(edgeIDs)}
	if filter != nil && (filter.graphSourceOnly || filter.excludeCode) {
		query += " AND d.kind<>'code'"
	}
	if filter != nil && !filter.graphSourceOnly {
		query += " AND d.id IN (SELECT chunks.document_id FROM chunks" + recallJoins + " WHERE " + filter.where + ")"
		args = append(args, filter.args...)
	}
	rows, err := tx.QueryContext(ctx, query+" ORDER BY s.edge_id,d.id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var edgeID, docID string
		if err := rows.Scan(&edgeID, &docID); err != nil {
			return nil, err
		}
		if len(docs[edgeID]) < 20 {
			docs[edgeID] = append(docs[edgeID], docID)
		}
	}
	return docs, rows.Err()
}

func graphSearch(ctx context.Context, tx *sql.Tx, ds string, seeds []EntityGlossaryEntry, out *engine.GraphSearchContext, filter *recallScope) ([]string, error) {
	if len(seeds) == 0 {
		return nil, nil
	}
	seedIDs := make([]string, 0, len(seeds))
	for _, seed := range seeds {
		seedIDs = append(seedIDs, seed.ID)
	}
	// Count self-edges only once per seed, while retaining edges shared by two seeds.
	rows, err := tx.QueryContext(ctx, `WITH incident AS (
 SELECT g.src_id AS seed_id,g.id,g.src_id,g.dst_id,g.rel,g.fact_text,g.superseded_by IS NOT NULL AS superseded,g.seq
 FROM edges g INDEXED BY idx_edges_src WHERE g.dataset_id=?1 AND g.src_id IN (SELECT value FROM json_each(?2))
 UNION ALL
 SELECT g.dst_id,g.id,g.src_id,g.dst_id,g.rel,g.fact_text,g.superseded_by IS NOT NULL,g.seq
 FROM edges g INDEXED BY idx_edges_dst WHERE g.dataset_id=?1 AND g.dst_id IN (SELECT value FROM json_each(?2)) AND g.src_id<>g.dst_id
 ),
 ranked AS (
 SELECT incident.*,ROW_NUMBER() OVER (PARTITION BY seed_id ORDER BY superseded,seq DESC) AS rn
 FROM incident
 )
 SELECT r.seed_id,r.id,r.rel,r.fact_text,r.superseded,a.name,b.name
 FROM ranked r
 JOIN entities a ON a.dataset_id=?1 AND a.id=r.src_id
 JOIN entities b ON b.dataset_id=?1 AND b.id=r.dst_id
 WHERE r.rn<=20
 ORDER BY r.seed_id,r.rn`, ds, jsonList(seedIDs))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type recallEdge struct {
		ID, Relationship, Text, sourceName, targetName string
		Superseded                                     bool
	}
	bySeed := make(map[string][]recallEdge, len(seeds))
	for rows.Next() {
		var seedID string
		var edge recallEdge
		if err := rows.Scan(&seedID, &edge.ID, &edge.Relationship, &edge.Text, &edge.Superseded, &edge.sourceName, &edge.targetName); err != nil {
			return nil, err
		}
		bySeed[seedID] = append(bySeed[seedID], edge)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var edgeIDs []string
	for _, seed := range seeds {
		for _, edge := range bySeed[seed.ID] {
			edgeIDs = append(edgeIDs, edge.ID)
		}
	}
	docsByEdge, err := edgeActiveDocIDs(ctx, tx, ds, uniqueStrings(edgeIDs), filter)
	if err != nil {
		return nil, err
	}
	seenEdges := map[string]bool{}
	var supportingDocs []string
	for _, seed := range seeds {
		entity := engine.GraphSearchEntity{DatasetID: ds, Name: seed.Name, Type: seed.Type}
		matched := false
		for _, edge := range bySeed[seed.ID] {
			if len(out.Facts)+len(out.Conflicts) >= 50 {
				break
			}
			if seenEdges[edge.ID] {
				matched = true
				continue
			}
			docs := docsByEdge[edge.ID]
			if len(docs) == 0 {
				continue
			}
			seenEdges[edge.ID] = true
			matched = true
			entity.Edges = append(entity.Edges, engine.GraphSearchEdge{Text: edge.Text, Source: edge.sourceName, Target: edge.targetName, Relationship: edge.Relationship, Superseded: edge.Superseded, Authoritative: !edge.Superseded})
			if edge.Superseded {
				entity.Conflicts = append(entity.Conflicts, edge.Text)
				out.Conflicts = append(out.Conflicts, engine.GraphSearchConflict{DatasetID: ds, Text: edge.Text})
			} else {
				out.Facts = append(out.Facts, engine.GraphSearchFact{DatasetID: ds, Text: edge.Text})
				supportingDocs = append(supportingDocs, docs...)
			}
		}
		if filter == nil || matched || (filter.graphSourceOnly && len(bySeed[seed.ID]) == 0) {
			out.Entities = append(out.Entities, entity)
		}
	}
	return uniqueStrings(supportingDocs), nil
}

// fitGraph keeps the serialized contract within budget while retaining endpoint
// closure. A single oversized node is omitted with all of its incident edges.
func fitGraph(out *engine.GraphPayload) error {
	const budget = 2 << 20
	data, err := json.Marshal(out)
	if err != nil {
		return err
	}
	for len(data) > budget {
		if len(out.Edges) > 0 {
			out.Edges = out.Edges[:len(out.Edges)*3/4]
		} else if len(out.Nodes) > 0 {
			out.Nodes = out.Nodes[:len(out.Nodes)*3/4]
		}
		used := map[string]bool{}
		for _, node := range out.Nodes {
			for _, set := range node.Properties["node_sets"].([]string) {
				used[set] = true
			}
		}
		for set := range out.ColorMaps["node_set"] {
			if !used[set] {
				delete(out.ColorMaps["node_set"], set)
			}
		}
		data, err = json.Marshal(out)
		if err != nil {
			return err
		}
	}
	return nil
}
