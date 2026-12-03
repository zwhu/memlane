package native

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	GraphLexicalTargetEntity = "entity"
	GraphLexicalTargetEdge   = "edge"
	maxGraphLexicalTextRunes = 2048
	graphEligibleMatchBudget = 24
)

const staticCodeEdgeEndpointsSQL = `EXISTS(SELECT 1 FROM entities endpoint
 WHERE endpoint.dataset_id=g.dataset_id AND endpoint.id IN (g.src_id,g.dst_id)
 AND endpoint.entity_type IN ('CodeFile','Symbol'))`

const activeGraphLexicalSQL = `(
 (graph_lexical.target_kind='entity' AND EXISTS(SELECT 1 FROM entities e
   WHERE e.dataset_id=graph_lexical.dataset_id AND e.id=graph_lexical.target_id AND e.entity_type NOT IN ('CodeFile','Symbol')))
 OR (graph_lexical.target_kind='edge' AND EXISTS(SELECT 1 FROM edges g
   WHERE g.dataset_id=graph_lexical.dataset_id AND g.id=graph_lexical.target_id AND g.superseded_by IS NULL AND NOT ` + staticCodeEdgeEndpointsSQL + `))
)`

func isStaticCodeEntityType(entityType string) bool {
	return entityType == "CodeFile" || entityType == "Symbol"
}

func graphEntityTexts(name, entityType string, normAliases []string, summary string) (display, lexical string) {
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
	if utf8.RuneCountInString(lexical) <= maxGraphLexicalTextRunes {
		return lexical, lexical
	}

	label, _ = truncateRunes(label, maxGraphLexicalTextRunes)
	budget := maxGraphLexicalTextRunes - utf8.RuneCountInString(label)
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

func graphEdgeLexicalText(factText, srcName, rel, dstName string) string {
	text := strings.TrimSpace(factText)
	if text == "" {
		parts := []string{strings.TrimSpace(srcName), strings.TrimSpace(rel), strings.TrimSpace(dstName)}
		text = strings.Join(slices.DeleteFunc(parts, func(part string) bool { return part == "" }), " ")
	}
	return text
}

type graphLexicalRow struct {
	ID                        int64
	DatasetID, Kind, TargetID string
	Text, ContentHash         string
	lexicalText               string // Full source text used when writing the lexical index and content hash.
}

const graphEntityLexicalRowsSQL = `SELECT e.dataset_id,e.id,e.name,e.entity_type,e.summary,
 (SELECT json_group_array(a.norm_alias ORDER BY a.norm_alias) FROM entity_aliases a
  WHERE a.dataset_id=e.dataset_id AND a.entity_id=e.id)
 FROM entities e WHERE e.entity_type NOT IN ('CodeFile','Symbol')`

const graphEdgeLexicalRowsSQL = `SELECT g.dataset_id,g.id,g.fact_text,src.name,g.rel,dst.name
 FROM edges g
 JOIN entities src ON src.dataset_id=g.dataset_id AND src.id=g.src_id
 JOIN entities dst ON dst.dataset_id=g.dataset_id AND dst.id=g.dst_id
 WHERE g.superseded_by IS NULL AND NOT ` + staticCodeEdgeEndpointsSQL + ``

func scanGraphEntityLexical(rows *sql.Rows) (graphLexicalRow, error) {
	row := graphLexicalRow{Kind: GraphLexicalTargetEntity}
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

func scanGraphEdgeLexical(rows *sql.Rows) (graphLexicalRow, error) {
	row := graphLexicalRow{Kind: GraphLexicalTargetEdge}
	var fact, src, rel, dst string
	if err := rows.Scan(&row.DatasetID, &row.TargetID, &fact, &src, &rel, &dst); err != nil {
		return row, err
	}
	row.Text = graphEdgeLexicalText(fact, src, rel, dst)
	row.lexicalText = row.Text
	return row, nil
}

func syncGraphLexicalTx(ctx context.Context, tx *sql.Tx, ds string, entityIDs, edgeIDs []string, stamp string) (bool, error) {
	var changed bool
	if len(entityIDs) > 0 {
		rows, err := tx.QueryContext(ctx, graphEntityLexicalRowsSQL+" AND e.dataset_id=? AND e.id IN (SELECT value FROM json_each(?))", ds, jsonList(entityIDs))
		if err != nil {
			return false, err
		}
		entries, err := collectRows(rows, scanGraphEntityLexical)
		if err != nil {
			return false, err
		}
		for _, row := range entries {
			written, err := upsertGraphLexicalTx(ctx, tx, row, stamp)
			if err != nil {
				return false, err
			}
			changed = changed || written
		}
	}
	if len(edgeIDs) > 0 {
		rows, err := tx.QueryContext(ctx, graphEdgeLexicalRowsSQL+" AND g.dataset_id=? AND g.id IN (SELECT value FROM json_each(?))", ds, jsonList(edgeIDs))
		if err != nil {
			return false, err
		}
		entries, err := collectRows(rows, scanGraphEdgeLexical)
		if err != nil {
			return false, err
		}
		for _, row := range entries {
			written, err := upsertGraphLexicalTx(ctx, tx, row, stamp)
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

func insertGraphLexicalTx(ctx context.Context, tx *sql.Tx, row graphLexicalRow, hash, stamp string) (bool, error) {
	exact, tokens := TokenizeForIndex(row.lexicalText, "", "")
	var id int64
	err := tx.QueryRowContext(ctx, `INSERT OR IGNORE INTO graph_lexical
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

func seedGraphLexicalMigrationTx(ctx context.Context, tx *sql.Tx) error {
	stamp := nowText()
	for _, source := range []struct {
		query string
		scan  func(*sql.Rows) (graphLexicalRow, error)
	}{
		{graphEntityLexicalRowsSQL, scanGraphEntityLexical},
		{graphEdgeLexicalRowsSQL, scanGraphEdgeLexical},
	} {
		if err := seedGraphLexicalRows(ctx, tx, source.query, source.scan, stamp); err != nil {
			return err
		}
	}
	return nil
}

func seedGraphLexicalRows(ctx context.Context, tx *sql.Tx, query string, scan func(*sql.Rows) (graphLexicalRow, error), stamp string) error {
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
			if _, err := insertGraphLexicalTx(ctx, tx, row, contentHash(row.lexicalText), stamp); err != nil {
				return err
			}
		}
	}
	return rows.Err()
}

func upsertGraphLexicalTx(ctx context.Context, tx *sql.Tx, row graphLexicalRow, stamp string) (bool, error) {
	if row.Text == "" {
		return false, nil
	}
	hash := contentHash(row.lexicalText)
	var id int64
	var previous, oldExact, oldTokens string
	err := tx.QueryRowContext(ctx, `SELECT id,content_hash,exact_tokens,fts_tokens FROM graph_lexical
 WHERE dataset_id=? AND target_kind=? AND target_id=?`, row.DatasetID, row.Kind, row.TargetID).Scan(&id, &previous, &oldExact, &oldTokens)
	if isMissing(err) {
		return insertGraphLexicalTx(ctx, tx, row, hash, stamp)
	}
	if err != nil || previous == hash {
		return false, err
	}
	if err := deleteGraphFTSTx(ctx, tx, id, oldExact, oldTokens); err != nil {
		return false, err
	}
	exact, tokens := TokenizeForIndex(row.lexicalText, "", "")
	_, err = tx.ExecContext(ctx, `UPDATE graph_lexical SET text=?,exact_tokens=?,fts_tokens=?,content_hash=?,updated_at=? WHERE id=?`,
		row.Text, exact, tokens, hash, stamp, id)
	if err != nil {
		return false, err
	}
	err = insertGraphFTSTx(ctx, tx, id, exact, tokens)
	return err == nil, err
}

func revokeGraphLexicalTx(ctx context.Context, tx *sql.Tx, ds, kind string, targetIDs []string) error {
	if len(targetIDs) == 0 {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `DELETE FROM graph_lexical WHERE dataset_id=? AND target_kind=?
 AND target_id IN (SELECT value FROM json_each(?)) RETURNING id,exact_tokens,fts_tokens`, ds, kind, jsonList(targetIDs))
	if err != nil {
		return err
	}
	_, err = deleteGraphFTSRowsTx(ctx, tx, rows)
	return err
}

func deleteGraphLexicalByDatasetTx(ctx context.Context, tx *sql.Tx, ds string) error {
	rows, err := tx.QueryContext(ctx, "DELETE FROM graph_lexical WHERE dataset_id=? RETURNING id,exact_tokens,fts_tokens", ds)
	if err != nil {
		return err
	}
	_, err = deleteGraphFTSRowsTx(ctx, tx, rows)
	return err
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

func scanGraphMatch(rows *sql.Rows) (graphLexicalRow, error) {
	var match graphLexicalRow
	err := rows.Scan(&match.Kind, &match.TargetID)
	return match, err
}

func graphFTSMatchSeeds(ctx context.Context, tx *sql.Tx, ds, match string, excludeCode bool, filter *recallScope, prior map[string]bool, needSeeds int) ([]aliasSeed, []semanticEdge, error) {
	if match == "" {
		return nil, nil, nil
	}
	var hasGraphLexical bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM graph_lexical WHERE dataset_id=?)", ds).Scan(&hasGraphLexical); err != nil || !hasGraphLexical {
		return nil, nil, err
	}
	const globalLimit = graphEligibleMatchBudget
	rows, err := tx.QueryContext(ctx, `WITH top AS MATERIALIZED (
 SELECT rowid,bm25(graph_fts,8,1) AS score FROM graph_fts WHERE graph_fts MATCH ?
 ORDER BY score,rowid LIMIT ?
 )
 SELECT coalesce(graph_lexical.target_kind,''),coalesce(graph_lexical.target_id,'')
 FROM top LEFT JOIN graph_lexical ON graph_lexical.id=top.rowid
 AND graph_lexical.dataset_id=? AND `+activeGraphLexicalSQL+" ORDER BY top.score,top.rowid", match, globalLimit, ds)
	if err != nil {
		return nil, nil, err
	}
	ranked, err := collectRows(rows, scanGraphMatch)
	if err != nil {
		return nil, nil, err
	}
	exhausted := len(ranked) < globalLimit
	matches := slices.DeleteFunc(ranked, func(row graphLexicalRow) bool { return row.Kind == "" })
	result := newGraphSeedMatches(prior, needSeeds)
	if err := result.add(ctx, tx, ds, matches, excludeCode, filter); err != nil {
		return nil, nil, err
	}
	if exhausted || result.full() {
		return result.seeds, result.edges, nil
	}
	const maxScopedFTSMatches = 1024
	rows, err = tx.QueryContext(ctx, `SELECT graph_lexical.target_kind,graph_lexical.target_id
 FROM graph_fts JOIN graph_lexical ON graph_lexical.id=graph_fts.rowid
 WHERE graph_fts MATCH ? AND graph_lexical.dataset_id=? AND `+activeGraphLexicalSQL+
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

func (result *graphSeedMatches) add(ctx context.Context, tx *sql.Tx, ds string, matches []graphLexicalRow, excludeCode bool, filter *recallScope) error {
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

func resolveGraphMatches(ctx context.Context, tx *sql.Tx, ds string, matches []graphLexicalRow, excludeCode bool, filter *recallScope) ([]aliasSeed, []semanticEdge, int, error) {
	var edgeIDs []string
	for _, match := range matches {
		if match.Kind == GraphLexicalTargetEdge {
			edgeIDs = append(edgeIDs, match.TargetID)
		}
	}
	edges, err := graphLexicalEdges(ctx, tx, ds, edgeIDs, excludeCode, filter)
	if err != nil {
		return nil, nil, 0, err
	}
	var entityIDs []string
	var preferred []semanticEdge
	entityMatches := map[string]int{}
	for _, match := range matches {
		switch match.Kind {
		case GraphLexicalTargetEntity:
			entityIDs = append(entityIDs, match.TargetID)
			entityMatches[match.TargetID]++
		case GraphLexicalTargetEdge:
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

func graphLexicalEdgeSourceSQL(dataset string, excludeCode bool, docFilter string) string {
	if !excludeCode && docFilter == "" {
		return ""
	}
	predicate := "d.lifecycle_state='active'"
	if excludeCode {
		predicate = activeNonCodeGraphSource
	}
	return " AND " + eligibleGraphEdgeSourceSQL("g", dataset, predicate+docFilter)
}

func graphLexicalEdges(ctx context.Context, tx *sql.Tx, ds string, ids []string, excludeCode bool, filter *recallScope) (map[string]semanticEdge, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	docFilter, docArgs := graphDocumentFilter(filter)
	query := `SELECT ` + edgeColumns + ` FROM edges g WHERE dataset_id=?1 AND id IN (SELECT value FROM json_each(?2))
 AND superseded_by IS NULL AND NOT ` + staticCodeEdgeEndpointsSQL + graphLexicalEdgeSourceSQL("?1", excludeCode, docFilter)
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
