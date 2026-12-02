package native

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/zwhu/memlane/core/engine"
)

const (
	GraphVectorTargetEntity  = "entity"
	GraphVectorTargetEdge    = "edge"
	maxGraphVectorL2Distance = 1.25
)

const activeGraphVectorSQL = `(
 (graph_vectors.target_kind='entity' AND EXISTS(SELECT 1 FROM entities e
   WHERE e.dataset_id=graph_vectors.dataset_id AND e.id=graph_vectors.target_id AND e.entity_type NOT IN ('CodeFile','Symbol')))
 OR (graph_vectors.target_kind='edge' AND EXISTS(SELECT 1 FROM edges g
   WHERE g.dataset_id=graph_vectors.dataset_id AND g.id=graph_vectors.target_id AND g.superseded_by IS NULL AND g.rel<>'defines'))
)`
const missingGraphEmbeddingSQL = `(graph_vectors.embed_space_id IS NULL OR graph_vectors.embed_space_id<>? OR graph_vectors.embed_content_hash<>graph_vectors.content_hash)`

func isStaticCodeEntityType(entityType string) bool {
	return entityType == "CodeFile" || entityType == "Symbol"
}

func isStaticCodeEdgeRel(rel string) bool {
	return rel == "defines"
}

func graphEntityVectorText(name, entityType string, normAliases []string, summary string) string {
	name = strings.TrimSpace(name)
	normalizedName := NormalizeText(name)
	label := name
	if entityType = strings.TrimSpace(entityType); entityType != "" {
		label = strings.TrimSpace(name + " (" + entityType + ")")
	}
	parts := []string{label}
	aliases := uniqueStrings(normAliases)
	aliases = slices.DeleteFunc(aliases, func(alias string) bool {
		return alias == "" || alias == normalizedName
	})
	slices.Sort(aliases)
	if len(aliases) > 0 {
		parts = append(parts, strings.Join(aliases, ", "))
	}
	if summary = strings.TrimSpace(summary); summary != "" {
		parts = append(parts, summary)
	}
	return strings.Join(slices.DeleteFunc(parts, func(part string) bool { return part == "" }), " | ")
}

func graphEdgeVectorText(factText, srcName, rel, dstName string) string {
	if text := strings.TrimSpace(factText); text != "" {
		return text
	}
	parts := []string{strings.TrimSpace(srcName), strings.TrimSpace(rel), strings.TrimSpace(dstName)}
	return strings.Join(slices.DeleteFunc(parts, func(part string) bool { return part == "" }), " ")
}

func graphVecTable(dims int) (string, error) {
	if dims < 1 || dims > 8192 {
		return "", fmt.Errorf("%w: embedding dimension %d", engine.ErrInvalidArgument, dims)
	}
	return "graph_vec_" + strconv.Itoa(dims), nil
}

func ensureGraphVecTable(ctx context.Context, tx *sql.Tx, dims int) (string, error) {
	table, err := graphVecTable(dims)
	if err != nil {
		return "", err
	}
	_, err = tx.ExecContext(ctx, fmt.Sprintf(`CREATE VIRTUAL TABLE IF NOT EXISTS %s USING vec0(
 dataset_id text partition key, graph_vec_id integer primary key, target_kind text, embedding float[%d])`, table, dims))
	return table, err
}

func unitVector(v []float32) ([]float32, error) {
	norm, err := vectorNorm(v)
	if err != nil {
		return nil, err
	}
	out := make([]float32, len(v))
	for i, value := range v {
		out[i] = float32(float64(value) / norm)
	}
	return out, nil
}

type graphVectorRow struct {
	ID                        int64
	DatasetID, Kind, TargetID string
	Text, ContentHash         string
}

const graphEntityVectorRowsSQL = `SELECT e.dataset_id,e.id,e.name,e.entity_type,e.summary,
 (SELECT json_group_array(a.norm_alias ORDER BY a.norm_alias) FROM entity_aliases a
  WHERE a.dataset_id=e.dataset_id AND a.entity_id=e.id)
 FROM entities e WHERE e.entity_type NOT IN ('CodeFile','Symbol')`

const graphEdgeVectorRowsSQL = `SELECT g.dataset_id,g.id,g.fact_text,src.name,g.rel,dst.name
 FROM edges g
 JOIN entities src ON src.dataset_id=g.dataset_id AND src.id=g.src_id
 JOIN entities dst ON dst.dataset_id=g.dataset_id AND dst.id=g.dst_id
 WHERE g.superseded_by IS NULL AND g.rel<>'defines'`

func scanGraphEntityVector(rows *sql.Rows) (graphVectorRow, error) {
	row := graphVectorRow{Kind: GraphVectorTargetEntity}
	var name, typ, summary, rawAliases string
	if err := rows.Scan(&row.DatasetID, &row.TargetID, &name, &typ, &summary, &rawAliases); err != nil {
		return row, err
	}
	var aliases []string
	if err := json.Unmarshal([]byte(rawAliases), &aliases); err != nil {
		return row, err
	}
	row.Text = graphEntityVectorText(name, typ, aliases, summary)
	return row, nil
}

func scanGraphEdgeVector(rows *sql.Rows) (graphVectorRow, error) {
	row := graphVectorRow{Kind: GraphVectorTargetEdge}
	var fact, src, rel, dst string
	if err := rows.Scan(&row.DatasetID, &row.TargetID, &fact, &src, &rel, &dst); err != nil {
		return row, err
	}
	row.Text = graphEdgeVectorText(fact, src, rel, dst)
	return row, nil
}

func syncGraphVectorsTx(ctx context.Context, tx *sql.Tx, ds string, entityIDs, edgeIDs []string, stamp string) (bool, error) {
	var changed bool
	if len(entityIDs) > 0 {
		rows, err := tx.QueryContext(ctx, graphEntityVectorRowsSQL+" AND e.dataset_id=? AND e.id IN (SELECT value FROM json_each(?))", ds, jsonList(entityIDs))
		if err != nil {
			return false, err
		}
		vectors, err := collectRows(rows, scanGraphEntityVector)
		if err != nil {
			return false, err
		}
		for _, row := range vectors {
			written, err := upsertGraphVectorTx(ctx, tx, row, stamp)
			if err != nil {
				return false, err
			}
			changed = changed || written
		}
	}
	if len(edgeIDs) > 0 {
		rows, err := tx.QueryContext(ctx, graphEdgeVectorRowsSQL+" AND g.dataset_id=? AND g.id IN (SELECT value FROM json_each(?))", ds, jsonList(edgeIDs))
		if err != nil {
			return false, err
		}
		vectors, err := collectRows(rows, scanGraphEdgeVector)
		if err != nil {
			return false, err
		}
		for _, row := range vectors {
			written, err := upsertGraphVectorTx(ctx, tx, row, stamp)
			if err != nil {
				return false, err
			}
			changed = changed || written
		}
	}
	return changed, nil
}

func insertGraphFTSTx(ctx context.Context, tx *sql.Tx, id int64, exactTokens, ftsTokens string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO graph_fts(rowid,exact_tokens,fts_tokens) VALUES(?,?,?)`, id, exactTokens, ftsTokens)
	return err
}

func deleteGraphFTSTx(ctx context.Context, tx *sql.Tx, id int64, exactTokens, ftsTokens string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO graph_fts(graph_fts,rowid,exact_tokens,fts_tokens) VALUES('delete',?,?,?)`, id, exactTokens, ftsTokens)
	return err
}

func insertGraphVectorTx(ctx context.Context, tx *sql.Tx, row graphVectorRow, hash, stamp string) (bool, error) {
	exact, tokens := TokenizeForIndex(row.Text, "", "")
	var id int64
	err := tx.QueryRowContext(ctx, `INSERT OR IGNORE INTO graph_vectors
 (dataset_id,target_kind,target_id,text,exact_tokens,fts_tokens,content_hash,updated_at) VALUES(?,?,?,?,?,?,?,?) RETURNING id`,
		row.DatasetID, row.Kind, row.TargetID, row.Text, exact, tokens, hash, stamp).Scan(&id)
	if isMissing(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	err = insertGraphFTSTx(ctx, tx, id, exact, tokens)
	return err == nil, err
}

func seedGraphVectorsMigrationTx(ctx context.Context, tx *sql.Tx) error {
	stamp := nowText()
	for _, source := range []struct {
		query string
		scan  func(*sql.Rows) (graphVectorRow, error)
	}{
		{graphEntityVectorRowsSQL, scanGraphEntityVector},
		{graphEdgeVectorRowsSQL, scanGraphEdgeVector},
	} {
		if err := seedGraphVectorRows(ctx, tx, source.query, source.scan, stamp); err != nil {
			return err
		}
	}
	return nil
}

func seedGraphVectorRows(ctx context.Context, tx *sql.Tx, query string, scan func(*sql.Rows) (graphVectorRow, error), stamp string) error {
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		row, err := scan(rows)
		if err != nil {
			return err
		}
		if row.Text != "" {
			if _, err := insertGraphVectorTx(ctx, tx, row, contentHash(row.Text), stamp); err != nil {
				return err
			}
		}
	}
	return rows.Err()
}

func upsertGraphVectorTx(ctx context.Context, tx *sql.Tx, row graphVectorRow, stamp string) (bool, error) {
	if row.Text == "" {
		return false, nil
	}
	hash := contentHash(row.Text)
	var id int64
	var previous, oldExact, oldTokens string
	err := tx.QueryRowContext(ctx, `SELECT id,content_hash,exact_tokens,fts_tokens FROM graph_vectors
 WHERE dataset_id=? AND target_kind=? AND target_id=?`, row.DatasetID, row.Kind, row.TargetID).Scan(&id, &previous, &oldExact, &oldTokens)
	if isMissing(err) {
		return insertGraphVectorTx(ctx, tx, row, hash, stamp)
	}
	if err != nil || previous == hash {
		return false, err
	}
	if err := deleteGraphFTSTx(ctx, tx, id, oldExact, oldTokens); err != nil {
		return false, err
	}
	if err := deleteGraphVectorEntries(ctx, tx, row.DatasetID, []int64{id}, false); err != nil {
		return false, err
	}
	exact, tokens := TokenizeForIndex(row.Text, "", "")
	_, err = tx.ExecContext(ctx, `UPDATE graph_vectors SET text=?,exact_tokens=?,fts_tokens=?,content_hash=?,embed_space_id=NULL,
 embed_content_hash='',embedded_at='',vector_state='pending',vector_error='',updated_at=? WHERE id=?`,
		row.Text, exact, tokens, hash, stamp, id)
	if err != nil {
		return false, err
	}
	err = insertGraphFTSTx(ctx, tx, id, exact, tokens)
	return err == nil, err
}

func scanVectorID(rows *sql.Rows) (int64, error) {
	var id int64
	err := rows.Scan(&id)
	return id, err
}

func deleteGraphVectorEntries(ctx context.Context, tx *sql.Tx, ds string, ids []int64, all bool) error {
	tables, err := dimensionVecTables(ctx, tx, "graph_vec_")
	if err != nil {
		return err
	}
	for _, table := range tables {
		keys := ids
		if all {
			rows, err := tx.QueryContext(ctx, "SELECT graph_vec_id FROM "+table+" WHERE dataset_id=?", ds)
			if err != nil {
				return err
			}
			keys, err = collectRows(rows, scanVectorID)
			if err != nil {
				return err
			}
		}
		for _, id := range keys {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE graph_vec_id=?", id); err != nil {
				return err
			}
		}
	}
	return nil
}

func revokeGraphVectorsTx(ctx context.Context, tx *sql.Tx, ds, kind string, targetIDs []string) error {
	if len(targetIDs) == 0 {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `DELETE FROM graph_vectors WHERE dataset_id=? AND target_kind=?
 AND target_id IN (SELECT value FROM json_each(?)) RETURNING id,exact_tokens,fts_tokens`, ds, kind, jsonList(targetIDs))
	if err != nil {
		return err
	}
	ids, err := deleteGraphFTSRowsTx(ctx, tx, rows)
	if err != nil || len(ids) == 0 {
		return err
	}
	return deleteGraphVectorEntries(ctx, tx, ds, ids, false)
}

func deleteGraphVectorsByDatasetTx(ctx context.Context, tx *sql.Tx, ds string) error {
	rows, err := tx.QueryContext(ctx, "DELETE FROM graph_vectors WHERE dataset_id=? RETURNING id,exact_tokens,fts_tokens", ds)
	if err != nil {
		return err
	}
	if _, err := deleteGraphFTSRowsTx(ctx, tx, rows); err != nil {
		return err
	}
	return deleteGraphVectorEntries(ctx, tx, ds, nil, true)
}

func deleteGraphFTSRowsTx(ctx context.Context, tx *sql.Tx, rows *sql.Rows) ([]int64, error) {
	type indexedRow struct {
		id            int64
		exact, tokens string
	}
	deleted, err := collectRows(rows, func(rows *sql.Rows) (indexedRow, error) {
		var row indexedRow
		err := rows.Scan(&row.id, &row.exact, &row.tokens)
		return row, err
	})
	if err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(deleted))
	for _, row := range deleted {
		if err := deleteGraphFTSTx(ctx, tx, row.id, row.exact, row.tokens); err != nil {
			return nil, err
		}
		ids = append(ids, row.id)
	}
	return ids, nil
}

func clearDatasetGraphVectors(ctx context.Context, tx *sql.Tx, ds string) error {
	if err := deleteGraphVectorEntries(ctx, tx, ds, nil, true); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE graph_vectors SET vector_state='stale',vector_error='',embed_space_id=NULL,
 embed_content_hash='',embedded_at='' WHERE dataset_id=?`, ds)
	return err
}

func readGraphEmbeddingRows(ctx context.Context, tx *sql.Tx, ds, space string, limit int) ([]graphVectorRow, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,target_kind,text,content_hash FROM graph_vectors WHERE dataset_id=?
 AND `+activeGraphVectorSQL+" AND "+missingGraphEmbeddingSQL+" ORDER BY id LIMIT ?", ds, space, limit)
	if err != nil {
		return nil, err
	}
	return collectRows(rows, func(rows *sql.Rows) (graphVectorRow, error) {
		row := graphVectorRow{DatasetID: ds}
		err := rows.Scan(&row.ID, &row.Kind, &row.Text, &row.ContentHash)
		return row, err
	})
}

func (e *Engine) embedGraphVectors(ctx context.Context, rows []graphVectorRow, info EmbeddingSpaceInfo) ([][]float32, error) {
	texts := make([]string, 0, len(rows))
	positions := make(map[string]int, len(rows))
	for _, row := range rows {
		if _, found := positions[row.Text]; !found {
			positions[row.Text] = len(texts)
			texts = append(texts, row.Text)
		}
	}
	vectors, err := e.embedder.Embed(ctx, texts)
	if err != nil {
		return nil, err
	}
	vectors, err = validateEmbeddings(vectors, len(texts), info)
	if err != nil {
		return nil, err
	}
	normalized := make([][]float32, len(vectors))
	for i, vector := range vectors {
		normalized[i], err = unitVector(vector)
		if err != nil {
			return nil, err
		}
	}
	result := make([][]float32, len(rows))
	for i, row := range rows {
		result[i] = normalized[positions[row.Text]]
	}
	return result, nil
}

func writeGraphEmbeddings(ctx context.Context, tx *sql.Tx, rows []graphVectorRow, space string, vectors [][]float32) error {
	ds := rows[0].DatasetID
	state, err := readDatasetSpace(ctx, tx, ds)
	if err != nil || (state.Active != space && state.Building != space) {
		return err
	}
	var table string
	for i, row := range rows {
		stamp := nowText()
		result, err := tx.ExecContext(ctx, `UPDATE graph_vectors SET vector_state='indexed',vector_error='',embed_space_id=?,
 embed_content_hash=content_hash,embedded_at=?,updated_at=? WHERE dataset_id=? AND id=? AND content_hash=? AND text=? AND `+
			activeGraphVectorSQL+" AND "+missingGraphEmbeddingSQL, space, stamp, stamp, ds, row.ID, row.ContentHash, row.Text, space)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count == 0 {
			continue
		}
		if table == "" {
			table, err = ensureGraphVecTable(ctx, tx, len(vectors[i]))
			if err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE graph_vec_id=?", row.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO "+table+"(graph_vec_id,dataset_id,target_kind,embedding) VALUES(?,?,?,?)",
			row.ID, ds, row.Kind, vectorBytes(vectors[i])); err != nil {
			return err
		}
	}
	if table != "" {
		if err := resumeBuildingSpace(ctx, tx, ds, space); err != nil {
			return err
		}
	}
	return promoteSpace(ctx, tx, ds, space)
}

func (e *Engine) markGraphEmbeddingFailure(ctx context.Context, rows []graphVectorRow, cause error, space string, observed *datasetSpace) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	state := VectorStateEmbedFailed
	if errors.Is(cause, ErrEmbedderUnavailable) {
		state = VectorStateEmbedUnavailable
	}
	return e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
		ds := rows[0].DatasetID
		current, err := readDatasetSpace(ctx, tx, ds)
		if err != nil || (space == "" && observed != nil && current != *observed) ||
			(space != "" && current.Active != space && current.Building != space) {
			return err
		}
		var changed bool
		for _, row := range rows {
			result, err := tx.ExecContext(ctx, `UPDATE graph_vectors SET vector_state=?,vector_error=?,updated_at=?
 WHERE dataset_id=? AND id=? AND content_hash=? AND text=? AND `+activeGraphVectorSQL+" AND "+missingGraphEmbeddingSQL,
				state, cause.Error(), nowText(), ds, row.ID, row.ContentHash, row.Text, space)
			if err != nil {
				return err
			}
			count, err := result.RowsAffected()
			if err != nil {
				return err
			}
			changed = changed || count > 0
		}
		if !changed {
			return nil
		}
		return recordEmbeddingFailure(ctx, tx, ds, space, state, cause.Error())
	})
}

func hasIndexedGraphVectors(ctx context.Context, tx *sql.Tx, ds string, space EmbeddingSpaceInfo) (bool, error) {
	table, err := graphVecTable(space.Dims)
	if err != nil {
		return false, err
	}
	exists, err := migrationTableExists(ctx, tx, table)
	if err != nil || !exists {
		return false, err
	}
	var indexed bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM graph_vectors WHERE dataset_id=? AND embed_space_id=?
 AND vector_state='indexed' AND embed_content_hash=content_hash AND `+activeGraphVectorSQL+")", ds, space.ID).Scan(&indexed)
	return indexed, err
}

func graphVectorMatches(ctx context.Context, tx *sql.Tx, ds, space string, query []float32) ([]graphVectorRow, error) {
	table, err := graphVecTable(len(query))
	if err != nil {
		return nil, err
	}
	exists, err := migrationTableExists(ctx, tx, table)
	if err != nil || !exists {
		return nil, err
	}
	query, err = unitVector(query)
	if err != nil {
		return nil, err
	}
	const fetchK = 24
	rows, err := tx.QueryContext(ctx, `WITH nearest AS MATERIALIZED (
 SELECT graph_vec_id,distance FROM `+table+` WHERE dataset_id=? AND embedding MATCH ? AND k=? ORDER BY distance
 )
 SELECT graph_vectors.target_kind,graph_vectors.target_id FROM nearest
 CROSS JOIN graph_vectors ON graph_vectors.id=nearest.graph_vec_id
 WHERE graph_vectors.dataset_id=? AND embed_space_id=? AND vector_state='indexed' AND embed_content_hash=content_hash
 AND distance<=? AND `+activeGraphVectorSQL+" ORDER BY distance,graph_vec_id",
		ds, vectorBytes(query), fetchK, ds, space, maxGraphVectorL2Distance)
	if err != nil {
		return nil, err
	}
	return collectRows(rows, scanGraphMatch)
}

func scanGraphMatch(rows *sql.Rows) (graphVectorRow, error) {
	var match graphVectorRow
	err := rows.Scan(&match.Kind, &match.TargetID)
	return match, err
}

func graphFTSMatches(ctx context.Context, tx *sql.Tx, ds string, compiled CompiledFTSQuery) ([]graphVectorRow, error) {
	if compiled.Match == "" {
		return nil, nil
	}
	matches, err := readGraphFTSMatches(ctx, tx, ds, compiled.Match)
	if err == nil && len(matches) == 0 && compiled.FallbackMatch != "" {
		return readGraphFTSMatches(ctx, tx, ds, compiled.FallbackMatch)
	}
	return matches, err
}

func readGraphFTSMatches(ctx context.Context, tx *sql.Tx, ds, match string) ([]graphVectorRow, error) {
	const limit = 24
	const fetchK = 2 * limit
	rows, err := tx.QueryContext(ctx, `WITH top AS MATERIALIZED (
 SELECT rowid,bm25(graph_fts,8,1) AS score FROM graph_fts WHERE graph_fts MATCH ?
 ORDER BY score,rowid LIMIT ?
 )
 SELECT coalesce(graph_vectors.target_kind,''),coalesce(graph_vectors.target_id,'')
 FROM top LEFT JOIN graph_vectors ON graph_vectors.id=top.rowid
 AND graph_vectors.dataset_id=? AND `+activeGraphVectorSQL+" ORDER BY top.score,top.rowid", match, fetchK, ds)
	if err != nil {
		return nil, err
	}
	ranked, err := collectRows(rows, scanGraphMatch)
	if err != nil {
		return nil, err
	}
	full := len(ranked) == fetchK
	matches := slices.DeleteFunc(ranked, func(row graphVectorRow) bool { return row.Kind == "" })
	if len(matches) >= limit || !full {
		return matches[:min(limit, len(matches))], nil
	}
	// Global matches may have been dominated by other datasets.
	rows, err = tx.QueryContext(ctx, `SELECT graph_vectors.target_kind,graph_vectors.target_id
 FROM graph_fts JOIN graph_vectors ON graph_vectors.id=graph_fts.rowid
 WHERE graph_fts MATCH ? AND graph_vectors.dataset_id=? AND `+activeGraphVectorSQL+
		" ORDER BY bm25(graph_fts,8,1),graph_fts.rowid LIMIT ?", match, ds, limit)
	if err != nil {
		return nil, err
	}
	return collectRows(rows, scanGraphMatch)
}

func graphVectorSeeds(ctx context.Context, tx *sql.Tx, ds, space string, query []float32, excludeCode bool, filter *recallScope) ([]aliasSeed, []string, error) {
	matches, err := graphVectorMatches(ctx, tx, ds, space, query)
	if err != nil {
		return nil, nil, err
	}
	return resolveGraphMatches(ctx, tx, ds, matches, excludeCode, filter)
}

func graphFTSSeeds(ctx context.Context, tx *sql.Tx, ds string, compiled CompiledFTSQuery, excludeCode bool, filter *recallScope) ([]aliasSeed, []string, error) {
	matches, err := graphFTSMatches(ctx, tx, ds, compiled)
	if err != nil {
		return nil, nil, err
	}
	return resolveGraphMatches(ctx, tx, ds, matches, excludeCode, filter)
}

func resolveGraphMatches(ctx context.Context, tx *sql.Tx, ds string, matches []graphVectorRow, excludeCode bool, filter *recallScope) ([]aliasSeed, []string, error) {
	var edgeIDs []string
	for _, match := range matches {
		if match.Kind == GraphVectorTargetEdge {
			edgeIDs = append(edgeIDs, match.TargetID)
		}
	}
	edges, err := graphVectorEdges(ctx, tx, ds, edgeIDs, excludeCode, filter)
	if err != nil {
		return nil, nil, err
	}
	var entityIDs, preferred []string
	for _, match := range matches {
		if match.Kind == GraphVectorTargetEntity {
			entityIDs = append(entityIDs, match.TargetID)
		} else if edge, ok := edges[match.TargetID]; ok {
			preferred = append(preferred, match.TargetID)
			entityIDs = append(entityIDs, edge.Source, edge.Target)
		}
	}
	seeds, err := orderedGraphEntitySeeds(ctx, tx, ds, entityIDs, excludeCode)
	return seeds, preferred, err
}

func orderedGraphEntitySeeds(ctx context.Context, tx *sql.Tx, ds string, entityIDs []string, excludeCode bool) ([]aliasSeed, error) {
	if len(entityIDs) == 0 {
		return nil, nil
	}
	const matched = `WITH matched AS MATERIALIZED (
 SELECT value AS entity_id,-key AS exact_match FROM json_each(?1)
 )`
	rows, err := tx.QueryContext(ctx, graphEntitySeedsSQL(matched, "", excludeCode),
		jsonList(uniqueStrings(entityIDs)), ds)
	if err != nil {
		return nil, err
	}
	return collectRows(rows, scanAliasSeed)
}

func graphVectorEdges(ctx context.Context, tx *sql.Tx, ds string, ids []string, excludeCode bool, filter *recallScope) (map[string]semanticEdge, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	query := `SELECT ` + edgeColumns + ` FROM edges g WHERE dataset_id=? AND id IN (SELECT value FROM json_each(?))
 AND superseded_by IS NULL AND rel<>'defines'`
	if excludeCode {
		query += ` AND EXISTS(SELECT 1 FROM edge_sources s JOIN documents d
 ON d.dataset_id=s.dataset_id AND d.id=s.document_id AND d.content_hash=s.content_hash
 WHERE s.dataset_id=g.dataset_id AND s.edge_id=g.id AND ` + activeNonCodeGraphSource + ")"
	}
	rows, err := tx.QueryContext(ctx, query, ds, jsonList(ids))
	if err != nil {
		return nil, err
	}
	edges, err := collectRows(rows, scanEdge)
	if err != nil {
		return nil, err
	}
	var docs map[string][]string
	if filter != nil && !filter.graphSourceOnly {
		docs, err = edgeActiveDocIDs(ctx, tx, ds, ids, filter)
		if err != nil {
			return nil, err
		}
	}
	valid := make(map[string]semanticEdge, len(edges))
	for _, edge := range edges {
		if docs == nil || len(docs[edge.ID]) > 0 {
			valid[edge.ID] = edge
		}
	}
	return valid, nil
}
