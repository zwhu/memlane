package native

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/zwhu/memlane/core/engine"
)

const (
	GraphVectorTargetEntity  = "entity"
	GraphVectorTargetEdge    = "edge"
	maxGraphVectorL2Distance = 1.25
	maxGraphVectorTextRunes  = 2048
	graphEligibleMatchBudget = 24
)

const indexedGraphVectorSQL = `graph_vectors.dataset_id=?2 AND embed_space_id=?1
 AND vector_state='indexed' AND embed_content_hash=content_hash`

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

func graphEntityTexts(name, entityType string, normAliases []string, summary string) (embedding, lexical string) {
	name = strings.TrimSpace(name)
	normalizedName := NormalizeText(name)
	label := name
	if entityType = strings.TrimSpace(entityType); entityType != "" {
		label = strings.TrimSpace(name + " (" + entityType + ")")
	}
	aliases := uniqueStrings(normAliases)
	aliases = slices.DeleteFunc(aliases, func(alias string) bool { return alias == "" || alias == normalizedName })
	slices.Sort(aliases)
	const separator = " | "
	join := func(parts ...string) string {
		return strings.Join(slices.DeleteFunc(parts, func(part string) bool { return part == "" }), separator)
	}
	summary = strings.TrimSpace(summary)
	lexical = join(label, strings.Join(aliases, ", "), summary)
	if utf8.RuneCountInString(lexical) <= maxGraphVectorTextRunes {
		return lexical, lexical
	}

	label, _ = truncateRunes(label, maxGraphVectorTextRunes)
	budget := maxGraphVectorTextRunes - utf8.RuneCountInString(label)
	summary, _ = truncateRunes(summary, max(0, budget-len(separator)))
	if summary != "" {
		budget -= len(separator) + utf8.RuneCountInString(summary)
	}
	aliasCount := 0
	if budget > len(separator) {
		budget -= len(separator)
		for _, alias := range aliases {
			length := utf8.RuneCountInString(alias)
			if aliasCount > 0 {
				length += len(", ")
			}
			if length > budget {
				break
			}
			aliasCount++
			budget -= length
		}
	}
	return join(label, strings.Join(aliases[:aliasCount], ", "), summary), lexical
}

func graphEdgeVectorText(factText, srcName, rel, dstName string) string {
	text := strings.TrimSpace(factText)
	if text == "" {
		parts := []string{strings.TrimSpace(srcName), strings.TrimSpace(rel), strings.TrimSpace(dstName)}
		text = strings.Join(slices.DeleteFunc(parts, func(part string) bool { return part == "" }), " ")
	}
	return text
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
	lexicalText               string // Full source text used when writing the lexical index and content hash.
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
	row.Text, row.lexicalText = graphEntityTexts(name, typ, aliases, summary)
	return row, nil
}

func scanGraphEdgeVector(rows *sql.Rows) (graphVectorRow, error) {
	row := graphVectorRow{Kind: GraphVectorTargetEdge}
	var fact, src, rel, dst string
	if err := rows.Scan(&row.DatasetID, &row.TargetID, &fact, &src, &rel, &dst); err != nil {
		return row, err
	}
	row.Text = graphEdgeVectorText(fact, src, rel, dst)
	row.lexicalText = row.Text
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
	exact, tokens := TokenizeForIndex(row.lexicalText, "", "")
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
			if _, err := insertGraphVectorTx(ctx, tx, row, contentHash(row.lexicalText), stamp); err != nil {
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
	hash := contentHash(row.lexicalText)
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
	exact, tokens := TokenizeForIndex(row.lexicalText, "", "")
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
	return readGraphEmbeddingRowsAfter(ctx, tx, ds, space, 0, limit)
}

const graphEmbeddingRowsAfterSQL = `SELECT id,target_kind,text,content_hash FROM graph_vectors NOT INDEXED
 WHERE dataset_id=? AND id>? AND ` + activeGraphVectorSQL + " AND " + missingGraphEmbeddingSQL + " ORDER BY id LIMIT ?"

func readGraphEmbeddingRowsAfter(ctx context.Context, tx *sql.Tx, ds, space string, afterID int64, limit int) ([]graphVectorRow, error) {
	// Seek by rowid instead of sorting the dataset's index entries for each page.
	rows, err := tx.QueryContext(ctx, graphEmbeddingRowsAfterSQL, ds, afterID, space, limit)
	if err != nil {
		return nil, err
	}
	return collectRows(rows, func(rows *sql.Rows) (graphVectorRow, error) {
		row := graphVectorRow{DatasetID: ds}
		err := rows.Scan(&row.ID, &row.Kind, &row.Text, &row.ContentHash)
		return row, err
	})
}

type graphEmbeddingBatch struct {
	vectors    [][]float32
	rejections []error
	dims       int
}

func (e *Engine) embedGraphVectors(ctx context.Context, rows []graphVectorRow, info EmbeddingSpaceInfo) (graphEmbeddingBatch, error) {
	texts := make([]string, 0, len(rows))
	positions := make(map[string]int, len(rows))
	rowPositions := make([]int, len(rows))
	for i, row := range rows {
		// Edges and older rows may store the full text.
		text, _ := truncateRunes(strings.ToValidUTF8(row.Text, "\uFFFD"), maxGraphVectorTextRunes)
		position, found := positions[text]
		if !found {
			position = len(texts)
			positions[text] = position
			texts = append(texts, text)
		}
		rowPositions[i] = position
	}
	batch, err := e.embedGraphTextsIsolated(ctx, texts, info)
	if err != nil {
		return graphEmbeddingBatch{}, err
	}
	result := graphEmbeddingBatch{
		vectors: make([][]float32, len(rows)), rejections: make([]error, len(rows)), dims: batch.dims,
	}
	for i, position := range rowPositions {
		result.vectors[i] = batch.vectors[position]
		result.rejections[i] = batch.rejections[position]
	}
	return result, nil
}

func normalizeGraphEmbeddings(vectors [][]float32, count int, info EmbeddingSpaceInfo) ([][]float32, error) {
	validated, err := validateEmbeddings(vectors, count, info)
	if err != nil {
		return nil, err
	}
	normalized := make([][]float32, count)
	for i, vector := range validated {
		normalized[i], err = unitVector(vector)
		if err != nil {
			return nil, err
		}
	}
	return normalized, nil
}

func (e *Engine) embedGraphTextsIsolated(ctx context.Context, texts []string, info EmbeddingSpaceInfo) (graphEmbeddingBatch, error) {
	batch := graphEmbeddingBatch{vectors: make([][]float32, len(texts)), rejections: make([]error, len(texts))}
	vectors, batchErr := e.embedder.Embed(ctx, texts)
	if ctx.Err() != nil {
		return graphEmbeddingBatch{}, ctx.Err()
	}
	if batchErr == nil {
		normalized, err := normalizeGraphEmbeddings(vectors, len(texts), info)
		if err != nil {
			return graphEmbeddingBatch{}, err
		}
		if len(normalized) > 0 {
			batch.dims = len(normalized[0])
		}
		copy(batch.vectors, normalized)
		return batch, nil
	}
	if errors.Is(batchErr, ErrEmbedderUnavailable) || len(texts) == 0 {
		return graphEmbeddingBatch{}, batchErr
	}

	// Only isolate rejected inputs after the provider accepts a known input.
	probe, probeErr := e.embedder.Embed(ctx, []string{"probe"})
	if ctx.Err() != nil {
		return graphEmbeddingBatch{}, ctx.Err()
	}
	if probeErr == nil {
		probe, probeErr = normalizeGraphEmbeddings(probe, 1, info)
	}
	if errors.Is(probeErr, ErrEmbedderUnavailable) {
		return graphEmbeddingBatch{}, probeErr
	}
	if probeErr != nil {
		return graphEmbeddingBatch{}, batchErr
	}
	batch.dims = len(probe[0])

	var isolate func(start, end int, vectors [][]float32, cause error) error
	isolate = func(start, end int, vectors [][]float32, cause error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if cause == nil {
			normalized, err := normalizeGraphEmbeddings(vectors, end-start, info)
			if err != nil {
				return err
			}
			if len(normalized[0]) != batch.dims {
				return errors.New("inconsistent embedding dimensions")
			}
			copy(batch.vectors[start:end], normalized)
			return nil
		}
		if errors.Is(cause, ErrEmbedderUnavailable) {
			return cause
		}
		if end-start == 1 {
			batch.rejections[start] = cause
			return nil
		}
		mid := start + (end-start)/2
		left, err := e.embedder.Embed(ctx, texts[start:mid])
		if err := isolate(start, mid, left, err); err != nil {
			return err
		}
		right, err := e.embedder.Embed(ctx, texts[mid:end])
		return isolate(mid, end, right, err)
	}

	if err := isolate(0, len(texts), nil, batchErr); err != nil {
		return graphEmbeddingBatch{}, err
	}
	return batch, nil
}

func writeGraphEmbeddings(ctx context.Context, tx *sql.Tx, rows []graphVectorRow, space string, batch graphEmbeddingBatch) error {
	ds := rows[0].DatasetID
	state, err := readDatasetSpace(ctx, tx, ds)
	if err != nil || (state.Active != space && state.Building != space) {
		return err
	}
	var table string
	var rejected []int64
	for i, row := range rows {
		stamp := nowText()
		vectorState, vectorError, embeddedAt := VectorStateIndexed, "", stamp
		if cause := batch.rejections[i]; cause != nil {
			vectorState, vectorError, embeddedAt = VectorStateEmbedFailed, cause.Error(), ""
		}
		result, err := tx.ExecContext(ctx, `UPDATE graph_vectors SET vector_state=?,vector_error=?,embed_space_id=?,
 embed_content_hash=content_hash,embedded_at=?,updated_at=? WHERE dataset_id=? AND id=? AND content_hash=? AND text=? AND `+
			activeGraphVectorSQL+" AND "+missingGraphEmbeddingSQL, vectorState, vectorError, space, embeddedAt, stamp, ds, row.ID, row.ContentHash, row.Text, space)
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
		if vectorState == VectorStateEmbedFailed {
			rejected = append(rejected, row.ID)
			continue
		}
		if table == "" {
			table, err = ensureGraphVecTable(ctx, tx, batch.dims)
			if err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE graph_vec_id=?", row.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO "+table+"(graph_vec_id,dataset_id,target_kind,embedding) VALUES(?,?,?,?)",
			row.ID, ds, row.Kind, vectorBytes(batch.vectors[i])); err != nil {
			return err
		}
	}
	if len(rejected) > 0 {
		if err := deleteGraphVectorEntries(ctx, tx, ds, rejected, false); err != nil {
			return err
		}
	}
	if table != "" || len(rejected) > 0 {
		return resumeBuildingSpace(ctx, tx, ds, space)
	}
	return nil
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

func graphVectorSeeds(ctx context.Context, tx *sql.Tx, ds, space string, query []float32, excludeCode bool, filter *recallScope, prior map[string]bool, needSeeds int) ([]aliasSeed, []semanticEdge, error) {
	table, err := graphVecTable(len(query))
	if err != nil {
		return nil, nil, err
	}
	exists, err := migrationTableExists(ctx, tx, table)
	if err != nil || !exists {
		return nil, nil, err
	}
	query, err = unitVector(query)
	if err != nil {
		return nil, nil, err
	}
	embedding := vectorBytes(query)
	seenRows := map[int64]bool{}
	result := newGraphSeedMatches(prior, needSeeds)
	addNeighbors := func(neighbors []graphVectorNeighbor) error {
		var matches []graphVectorRow
		for _, row := range neighbors {
			if row.distance > maxGraphVectorL2Distance {
				break
			}
			if seenRows[row.ID] {
				continue
			}
			seenRows[row.ID] = true
			if row.Kind != "" {
				matches = append(matches, row.graphVectorRow)
			}
		}
		return result.add(ctx, tx, ds, matches, excludeCode, filter)
	}
	for _, k := range []int{graphEligibleMatchBudget, graphEligibleMatchBudget * 4, graphEligibleMatchBudget * 16} {
		neighbors, err := readGraphVectorNeighbors(ctx, tx, table, "", "", []any{space, ds, embedding, k})
		if err != nil {
			return nil, nil, err
		}
		if err := addNeighbors(neighbors); err != nil {
			return nil, nil, err
		}
		if result.full() || len(neighbors) < k || neighbors[len(neighbors)-1].distance > maxGraphVectorL2Distance {
			return result.seeds, result.edges, nil
		}
	}
	prefix, docArgs := eligibleGraphVectorCTEs(excludeCode, filter)
	// The CTEs use ?1 for space and ?2 for dataset. Bind their document filters
	// before the anonymous embedding and k parameters in nearest.
	args := append([]any{space, ds}, docArgs...)
	args = append(args, embedding, graphEligibleMatchBudget)
	neighbors, err := readGraphVectorNeighbors(ctx, tx, table, prefix,
		" AND graph_vec_id IN (SELECT id FROM eligible_vectors)", args)
	if err != nil {
		return nil, nil, err
	}
	if err := addNeighbors(neighbors); err != nil {
		return nil, nil, err
	}
	return result.seeds, result.edges, nil
}

type graphVectorNeighbor struct {
	graphVectorRow
	distance float64
}

func readGraphVectorNeighbors(ctx context.Context, tx *sql.Tx, table, prefix, restriction string, args []any) ([]graphVectorNeighbor, error) {
	rows, err := tx.QueryContext(ctx, `WITH `+prefix+`nearest AS MATERIALIZED (
 SELECT graph_vec_id,distance FROM `+table+` WHERE dataset_id=?2 AND embedding MATCH ? AND k=?`+restriction+` ORDER BY distance
 )
 SELECT nearest.graph_vec_id,nearest.distance,coalesce(graph_vectors.target_kind,''),coalesce(graph_vectors.target_id,'')
 FROM nearest LEFT JOIN graph_vectors ON graph_vectors.id=nearest.graph_vec_id
 AND `+indexedGraphVectorSQL+` AND `+activeGraphVectorSQL+` ORDER BY nearest.distance,nearest.graph_vec_id`, args...)
	if err != nil {
		return nil, err
	}
	return collectRows(rows, func(rows *sql.Rows) (graphVectorNeighbor, error) {
		var row graphVectorNeighbor
		err := rows.Scan(&row.ID, &row.distance, &row.Kind, &row.TargetID)
		return row, err
	})
}

func eligibleGraphVectorCTEs(excludeCode bool, filter *recallScope) (string, []any) {
	docFilter, docArgs := graphDocumentFilter(filter)
	const matched = `WITH matched AS MATERIALIZED (
 SELECT target_id AS entity_id,0 AS exact_match FROM graph_vectors WHERE ` + indexedGraphVectorSQL + ` AND target_kind='entity'
 )`
	entities := graphEntitySeedsSQL(matched, "", excludeCode, docFilter)
	edgeSource := graphVectorEdgeSourceSQL("?2", excludeCode, docFilter)
	args := append(graphSeedArgs(nil, docArgs), docArgs...)
	return `eligible_entities AS MATERIALIZED (` + entities + `),
 eligible_vectors AS (
 SELECT graph_vectors.id FROM graph_vectors WHERE ` + indexedGraphVectorSQL + ` AND ` + activeGraphVectorSQL + `
 AND ((target_kind='entity' AND target_id IN (SELECT id FROM eligible_entities))
   OR (target_kind='edge' AND EXISTS(SELECT 1 FROM edges g WHERE g.dataset_id=?2 AND g.id=graph_vectors.target_id` +
		edgeSource + `)))
 ), `, args
}

func scanGraphMatch(rows *sql.Rows) (graphVectorRow, error) {
	var match graphVectorRow
	err := rows.Scan(&match.Kind, &match.TargetID)
	return match, err
}

func graphFTSMatchSeeds(ctx context.Context, tx *sql.Tx, ds, match string, excludeCode bool, filter *recallScope, prior map[string]bool, needSeeds int) ([]aliasSeed, []semanticEdge, error) {
	if match == "" {
		return nil, nil, nil
	}
	var hasGraphVectors bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM graph_vectors WHERE dataset_id=?)", ds).Scan(&hasGraphVectors); err != nil || !hasGraphVectors {
		return nil, nil, err
	}
	const globalLimit = graphEligibleMatchBudget
	rows, err := tx.QueryContext(ctx, `WITH top AS MATERIALIZED (
 SELECT rowid,bm25(graph_fts,8,1) AS score FROM graph_fts WHERE graph_fts MATCH ?
 ORDER BY score,rowid LIMIT ?
 )
 SELECT coalesce(graph_vectors.target_kind,''),coalesce(graph_vectors.target_id,'')
 FROM top LEFT JOIN graph_vectors ON graph_vectors.id=top.rowid
 AND graph_vectors.dataset_id=? AND `+activeGraphVectorSQL+" ORDER BY top.score,top.rowid", match, globalLimit, ds)
	if err != nil {
		return nil, nil, err
	}
	ranked, err := collectRows(rows, scanGraphMatch)
	if err != nil {
		return nil, nil, err
	}
	exhausted := len(ranked) < globalLimit
	matches := slices.DeleteFunc(ranked, func(row graphVectorRow) bool { return row.Kind == "" })
	result := newGraphSeedMatches(prior, needSeeds)
	if err := result.add(ctx, tx, ds, matches, excludeCode, filter); err != nil {
		return nil, nil, err
	}
	if exhausted || result.full() {
		return result.seeds, result.edges, nil
	}
	const maxScopedFTSMatches = 1024
	rows, err = tx.QueryContext(ctx, `SELECT graph_vectors.target_kind,graph_vectors.target_id
 FROM graph_fts JOIN graph_vectors ON graph_vectors.id=graph_fts.rowid
 WHERE graph_fts MATCH ? AND graph_vectors.dataset_id=? AND `+activeGraphVectorSQL+
		" ORDER BY bm25(graph_fts,8,1),graph_fts.rowid LIMIT ?", match, ds, maxScopedFTSMatches)
	if err != nil {
		return nil, nil, err
	}
	scoped, err := collectRows(rows, scanGraphMatch)
	if err != nil {
		return nil, nil, err
	}
	// The scoped matches from the global batch are a prefix of the same ranking.
	scoped = scoped[min(len(matches), len(scoped)):]
	for batch := range slices.Chunk(scoped, 64) {
		if result.full() {
			break
		}
		if err := result.add(ctx, tx, ds, batch, excludeCode, filter); err != nil {
			return nil, nil, err
		}
	}
	return result.seeds, result.edges, nil
}

type graphSeedMatches struct {
	seeds    []aliasSeed
	edges    []semanticEdge
	seen     map[string]bool
	limit    int
	eligible int
}

func newGraphSeedMatches(prior map[string]bool, limit int) graphSeedMatches {
	seen := make(map[string]bool, len(prior)+limit)
	maps.Copy(seen, prior)
	return graphSeedMatches{seen: seen, limit: limit}
}

func (result *graphSeedMatches) full() bool {
	return (result.limit > 0 && len(result.seeds) >= result.limit) || result.eligible >= graphEligibleMatchBudget
}

func (result *graphSeedMatches) add(ctx context.Context, tx *sql.Tx, ds string, matches []graphVectorRow, excludeCode bool, filter *recallScope) error {
	seeds, edges, eligibleMatches, err := resolveGraphMatches(ctx, tx, ds, matches, excludeCode, filter)
	if err != nil {
		return err
	}
	for _, seed := range seeds {
		if len(result.seeds) >= result.limit {
			break
		}
		if !result.seen[seed.ID] {
			result.seeds = append(result.seeds, seed)
			result.seen[seed.ID] = true
		}
	}
	result.edges = append(result.edges, edges...)
	result.eligible += eligibleMatches
	return nil
}

func resolveGraphMatches(ctx context.Context, tx *sql.Tx, ds string, matches []graphVectorRow, excludeCode bool, filter *recallScope) ([]aliasSeed, []semanticEdge, int, error) {
	var edgeIDs []string
	for _, match := range matches {
		if match.Kind == GraphVectorTargetEdge {
			edgeIDs = append(edgeIDs, match.TargetID)
		}
	}
	edges, err := graphVectorEdges(ctx, tx, ds, edgeIDs, excludeCode, filter)
	if err != nil {
		return nil, nil, 0, err
	}
	var entityIDs []string
	var preferred []semanticEdge
	entityMatches := map[string]int{}
	for _, match := range matches {
		switch match.Kind {
		case GraphVectorTargetEntity:
			entityIDs = append(entityIDs, match.TargetID)
			entityMatches[match.TargetID]++
		case GraphVectorTargetEdge:
			if edge, ok := edges[match.TargetID]; ok {
				preferred = append(preferred, edge)
				entityIDs = append(entityIDs, edge.Source, edge.Target)
			}
		}
	}
	seeds, err := orderedGraphEntitySeeds(ctx, tx, ds, entityIDs, excludeCode, filter)
	eligibleMatches := len(preferred)
	for _, seed := range seeds {
		eligibleMatches += entityMatches[seed.ID]
	}
	return seeds, preferred, eligibleMatches, err
}

const orderedGraphEntities = `WITH matched AS MATERIALIZED (
 SELECT value AS entity_id,-key AS exact_match FROM json_each(?1)
 )`

func orderedGraphEntitySeeds(ctx context.Context, tx *sql.Tx, ds string, entityIDs []string, excludeCode bool, filter *recallScope) ([]aliasSeed, error) {
	if len(entityIDs) == 0 {
		return nil, nil
	}
	docFilter, docArgs := graphDocumentFilter(filter)
	rows, err := tx.QueryContext(ctx, graphEntitySeedsSQL(orderedGraphEntities, "", excludeCode, docFilter),
		graphSeedArgs([]any{jsonList(uniqueStrings(entityIDs)), ds}, docArgs)...)
	if err != nil {
		return nil, err
	}
	return collectGraphEntitySeeds(rows, excludeCode, filter, docFilter)
}

func graphVectorEdgeSourceSQL(dataset string, excludeCode bool, docFilter string) string {
	if !excludeCode && docFilter == "" {
		return ""
	}
	predicate := "d.lifecycle_state='active'"
	if excludeCode {
		predicate = activeNonCodeGraphSource
	}
	return " AND " + eligibleGraphEdgeSourceSQL("g", dataset, predicate+docFilter)
}

func graphVectorEdges(ctx context.Context, tx *sql.Tx, ds string, ids []string, excludeCode bool, filter *recallScope) (map[string]semanticEdge, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	docFilter, docArgs := graphDocumentFilter(filter)
	query := `SELECT ` + edgeColumns + ` FROM edges g WHERE dataset_id=?1 AND id IN (SELECT value FROM json_each(?2))
 AND superseded_by IS NULL AND rel<>'defines'` + graphVectorEdgeSourceSQL("?1", excludeCode, docFilter)
	rows, err := tx.QueryContext(ctx, query, append([]any{ds, jsonList(ids)}, docArgs...)...)
	if err != nil {
		return nil, err
	}
	edges, err := collectRows(rows, scanEdge)
	if err != nil {
		return nil, err
	}
	valid := make(map[string]semanticEdge, len(edges))
	for _, edge := range edges {
		valid[edge.ID] = edge
	}
	return valid, nil
}
