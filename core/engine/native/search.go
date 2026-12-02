package native

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/zwhu/memlane/core/engine"
)

const recallJoins = ` LEFT JOIN documents d ON d.dataset_id=chunks.dataset_id AND d.id=chunks.document_id
 LEFT JOIN raw_entries r ON r.dataset_id=chunks.dataset_id AND r.id=chunks.raw_entry_id`
const recallNodeSets = ` AND EXISTS(SELECT 1 FROM json_each(?) requested WHERE requested.value IN (
  WITH tags AS (
   SELECT value FROM json_each(coalesce(d.metadata_json,r.payload_json),'$.node_set')
    WHERE type='text' AND value<>'' AND json_type(coalesce(d.metadata_json,r.payload_json),'$.node_set') IN ('array','text')
   UNION ALL
   SELECT value FROM json_each(coalesce(d.metadata_json,r.payload_json),'$.node_sets')
    WHERE type='text' AND value<>'' AND json_type(coalesce(d.metadata_json,r.payload_json),'$.node_sets') IN ('array','text')
  )
  SELECT value FROM tags UNION ALL SELECT 'uncategorized' WHERE NOT EXISTS(SELECT 1 FROM tags)
 ))`

type recallScope struct {
	where              string
	args               []any
	docWhere           string
	docArgs            []any
	hasOptionalFilters bool
	exactKind          string
	excludeCode        bool
	graphSourceOnly    bool
}

func recallSessionFilter(filters engine.SearchFilters) string {
	if filters.IncludeSessionContext {
		return ""
	}
	return strings.TrimSpace(filters.SessionID)
}

func makeRecallScope(scope engine.Scope, filters engine.SearchFilters, mode engine.SearchMode) recallScope {
	filter := recallScope{
		where:    "chunks.dataset_id=? AND (d.lifecycle_state='active' OR r.kind='qa')",
		args:     []any{scope.DatasetID},
		docWhere: "d.dataset_id=? AND d.lifecycle_state='active'",
		docArgs:  []any{scope.DatasetID},
	}
	addKind := func(predicate string, value any) {
		filter.where += " AND chunks.kind" + predicate
		filter.args = append(filter.args, value)
		filter.docWhere += " AND d.kind" + predicate
		filter.docArgs = append(filter.docArgs, value)
		filter.hasOptionalFilters = true
	}
	if scope.UserID != "" {
		filter.where += " AND (r.id IS NULL OR r.user_id=?)"
		filter.args = append(filter.args, scope.UserID)
		filter.hasOptionalFilters = true
	}
	if session := recallSessionFilter(filters); session != "" {
		filter.where += " AND coalesce(d.session_id,r.session_id)=?"
		filter.args = append(filter.args, session)
		filter.docWhere += " AND d.session_id=?"
		filter.docArgs = append(filter.docArgs, session)
		filter.hasOptionalFilters = true
	}
	kinds := recallKinds(filters.Kind, mode)
	switch {
	case len(kinds) == 1:
		addKind("=?", kinds[0])
		filter.exactKind = kinds[0]
	case len(kinds) > 1:
		addKind(" IN (SELECT value FROM json_each(?))", jsonList(kinds))
	case mode == engine.SearchModeCode:
		filter.where += " AND 0"
		filter.docWhere += " AND 0"
		filter.hasOptionalFilters = true
	}
	if len(filters.NodeSets) > 0 {
		filter.where += recallNodeSets
		filter.args = append(filter.args, jsonList(filters.NodeSets))
		filter.docWhere += strings.ReplaceAll(recallNodeSets, "coalesce(d.metadata_json,r.payload_json)", "d.metadata_json")
		filter.docArgs = append(filter.docArgs, jsonList(filters.NodeSets))
		filter.hasOptionalFilters = true
	}
	if mode != engine.SearchModeCode {
		filter.where += " AND chunks.kind<>'code'"
		filter.docWhere += " AND d.kind<>'code'"
		filter.hasOptionalFilters = true
		filter.excludeCode = true
	}
	return filter
}

func recallKinds(raw string, mode engine.SearchMode) []string {
	var kinds []string
	for _, value := range strings.Split(strings.ToLower(raw), ",") {
		kind := strings.TrimSpace(value)
		if mode == engine.SearchModeCode {
			switch kind {
			case "", "raw_doc", "code":
				kinds = append(kinds, "code", "file")
			case "file":
				kinds = append(kinds, kind)
			}
			continue
		}
		switch kind {
		case "knowledge":
			kinds = append(kinds, "memory", "direct")
		case "raw_doc":
			kinds = append(kinds, "file", "qa")
		case "":
		default:
			kinds = append(kinds, kind)
		}
	}
	return uniqueStrings(kinds)
}

type searchCandidate struct {
	hit     engine.SearchHit
	updated string
}

func (e *Engine) embedQuery(ctx context.Context, expected EmbeddingSpaceInfo, query string) ([]float32, error) {
	load := func(ctx context.Context) ([]float32, error) {
		embedded, err := e.embedder.Embed(ctx, []string{query})
		if err != nil {
			return nil, err
		}
		embedded, err = validateEmbeddings(embedded, 1, expected)
		if err != nil {
			return nil, err
		}
		return embedded[0], nil
	}
	if e.queryVecCache == nil {
		return load(ctx)
	}
	return e.queryVecCache.get(ctx, newQueryVecCacheKey(expected.ID, expected.Dims, query), load)
}

func (e *Engine) Search(ctx context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
	out := engine.SearchResult{Hits: []engine.SearchHit{}}
	end, err := e.begin()
	if err != nil {
		return out, err
	}
	defer end()
	mode := req.Mode
	if mode == "" {
		mode = engine.SearchModeHybrid
	}
	switch mode {
	case engine.SearchModeChunks:
	case engine.SearchModeHybrid, engine.SearchModeGraph:
		out.GraphContext = &engine.GraphSearchContext{}
	case engine.SearchModeCode:
		out.GraphContext = &engine.GraphSearchContext{}
	default:
		return out, engine.ErrInvalidArgument
	}
	limit := pageLimit(req.Limit, pageLimit(req.Filters.Limit, 20))
	if req.Filters.Limit > 0 {
		limit = min(limit, req.Filters.Limit)
	}
	compiled := CompileFTSQuery(req.Query)
	seen := map[engine.Scope]bool{}
	type scopedRecall struct {
		scope     engine.Scope
		space     string
		vector    []float32
		lexical   []int64
		neighbors []int64
		hits      map[[2]string]searchCandidate
		err       error
	}
	scopes := make([]scopedRecall, 0, len(req.Scopes))
	candidates := map[[2]string]searchCandidate{}
	var embedInfo EmbeddingSpaceInfo
	if e.embedder != nil {
		embedInfo = e.embedder.Info()
	}
	// The query is shared across all scopes in this search.
	type spaceKey struct {
		id   string
		dims int
	}
	unavailable := map[spaceKey]bool{}
	for _, scope := range req.Scopes {
		if seen[scope] {
			continue
		}
		seen[scope] = true
		var expected EmbeddingSpaceInfo
		if compiled.Match != "" && e.embedder != nil && embedInfo.Egress != EmbeddingEgressDisabled {
			err := e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
				space, err := activeDatasetSpace(ctx, tx, scope.DatasetID)
				if err != nil || space.ID == "" || !matchesEmbedder(space.Provider, space.Model, embedInfo) ||
					(embedInfo.Dims != 0 && space.Dims != embedInfo.Dims) {
					return err
				}
				if mode == engine.SearchModeGraph {
					indexed, err := hasIndexedGraphVectors(ctx, tx, scope.DatasetID, space)
					if err != nil || !indexed {
						return err
					}
				}
				expected = space
				return nil
			})
			if err != nil {
				return out, err
			}
		}
		var query []float32
		key := spaceKey{expected.ID, expected.Dims}
		if expected.ID != "" && !unavailable[key] {
			query, err = e.embedQuery(ctx, expected, req.Query)
			if errors.Is(err, ErrEmbedderUnavailable) {
				unavailable[key] = true
			} else if err != nil {
				return out, err
			}
		}
		scopes = append(scopes, scopedRecall{scope: scope, space: expected.ID, vector: query})
	}
	graphFiltered := req.Filters.Kind != "" || len(req.Filters.NodeSets) > 0 || recallSessionFilter(req.Filters) != ""
	selectedSeeds := 0
	queryGraph := func(tx *sql.Tx, part *scopedRecall, chunksFilter recallScope, query []float32, lexical []int64) ([]string, error) {
		scope := part.scope
		if compiled.Match == "" || selectedSeeds >= 10 {
			return nil, nil
		}
		var filter *recallScope
		switch {
		case graphFiltered:
			filter = &chunksFilter
		case chunksFilter.excludeCode:
			filter = &recallScope{graphSourceOnly: true, excludeCode: true}
		}
		ds := scope.DatasetID
		seeds, err := scopedAliasSeeds(ctx, tx, ds, req.Query, compiled, chunksFilter.excludeCode, filter)
		if err != nil {
			return nil, err
		}
		maxSeeds := 10 - selectedSeeds
		seeds = seeds[:min(len(seeds), maxSeeds)]
		var matchedEdges []semanticEdge
		aliasCount := len(seeds)
		seen := make(map[string]bool, aliasCount)
		for _, seed := range seeds {
			seen[seed.ID] = true
		}
		appendSeeds := func(matches []aliasSeed) {
			for _, seed := range matches {
				if len(seeds) >= maxSeeds {
					break
				}
				if !seen[seed.ID] {
					seeds = append(seeds, seed)
					seen[seed.ID] = true
				}
			}
		}
		appendFTS := func(match string) error {
			textSeeds, edges, err := graphFTSMatchSeeds(ctx, tx, ds, match, chunksFilter.excludeCode, filter, seen, maxSeeds-len(seeds))
			appendSeeds(textSeeds)
			matchedEdges = append(matchedEdges, edges...)
			return err
		}
		if err := appendFTS(compiled.Match); err != nil {
			return nil, err
		}
		if len(query) > 0 && part.space != "" {
			semantic, edges, err := graphVectorSeeds(ctx, tx, ds, part.space, query, chunksFilter.excludeCode, filter, seen, maxSeeds-len(seeds))
			if err != nil {
				return nil, err
			}
			appendSeeds(semantic)
			matchedEdges = append(matchedEdges, edges...)
		}
		var hasDocSeeds bool
		if mode == engine.SearchModeHybrid && len(lexical) > 0 && len(seeds) < maxSeeds {
			docSeeds, err := lexicalDocGraphSeeds(ctx, tx, ds, lexical, chunksFilter.excludeCode, filter)
			if err != nil {
				return nil, err
			}
			hasDocSeeds = len(docSeeds) > 0
			appendSeeds(docSeeds)
		}
		if len(seeds) == 0 && compiled.FallbackMatch != "" {
			if err := appendFTS(compiled.FallbackMatch); err != nil {
				return nil, err
			}
		}
		preferred := reachableGraphEdgeIDs(matchedEdges, seen)
		selectedSeeds += len(seeds)
		docs, err := graphSearchWithPreferred(ctx, tx, ds, seeds, preferred, out.GraphContext, filter)
		if mode == engine.SearchModeHybrid && aliasCount == len(seeds) && len(preferred) == 0 && !hasDocSeeds {
			return nil, err
		}
		return docs, err
	}
	currentQueryVector := func(tx *sql.Tx, part *scopedRecall) ([]float32, error) {
		if len(part.vector) == 0 {
			return nil, nil
		}
		// A model switch might have committed while embedding or between read transactions.
		current, err := activeDatasetSpace(ctx, tx, part.scope.DatasetID)
		if err != nil || current.ID != part.space {
			return nil, err
		}
		return part.vector, nil
	}
	includeSession := req.Filters.IncludeSessionContext && req.Filters.SessionID != "" && mode != engine.SearchModeCode
	readSession := func(tx *sql.Tx, scope engine.Scope) error {
		if includeSession {
			guidance, err := sessionGuidance(ctx, tx, scope, req.Filters.SessionID)
			if err != nil {
				return err
			}
			if guidance != "" {
				if out.GraphContext == nil {
					out.GraphContext = &engine.GraphSearchContext{}
				}
				out.GraphContext.SessionGuidance = guidance
				includeSession = false
			}
		}
		return nil
	}
	size := max(64, min(limit, 1024)*4)
	rankScope := func(part *scopedRecall) {
		scope := part.scope
		part.hits = map[[2]string]searchCandidate{}
		part.err = e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
			query, err := currentQueryVector(tx, part)
			if err != nil {
				return err
			}
			filter := makeRecallScope(scope, req.Filters, mode)
			var lexical, neighbors []int64
			if compiled.Match != "" {
				lexical, err = ftsCandidates(ctx, tx, compiled, filter, size)
				if err != nil {
					return err
				}
			}
			hybrid := len(query) > 0 && mode != engine.SearchModeGraph
			if hybrid {
				neighbors, err = knnCandidates(ctx, tx, scope, query, size, filter)
				if err != nil {
					return err
				}
			}
			directLexicalCount := len(lexical)
			if mode == engine.SearchModeGraph || (mode == engine.SearchModeHybrid && len(scopes) == 1) {
				support, err := queryGraph(tx, part, filter, query, lexical)
				if err != nil {
					return err
				}
				if len(support) > 0 {
					ids, err := supportingChunks(ctx, tx, filter, support, size)
					if err != nil {
						return err
					}
					if mode == engine.SearchModeGraph {
						lexical = uniqueIDs(append(ids, lexical...))
					} else {
						lexical = uniqueIDs(append(lexical, ids...))
					}
				}
			} else if mode == engine.SearchModeHybrid {
				part.lexical, part.neighbors = lexical, neighbors
			}
			if mode != engine.SearchModeHybrid {
				directLexicalCount = len(lexical)
			}
			if err := scoreCandidates(ctx, tx, scope.DatasetID, lexical, neighbors, directLexicalCount, hybrid, part.hits); err != nil {
				return err
			}
			if len(scopes) == 1 {
				return readSession(tx, scope)
			}
			return nil
		})
	}
	if mode == engine.SearchModeGraph || len(scopes) <= 1 {
		// Entity-first queries share a graph expansion budget in scope order.
		for i := range scopes {
			rankScope(&scopes[i])
		}
	} else {
		var group sync.WaitGroup
		workers := min(len(scopes), e.store.Reader().Stats().MaxOpenConnections)
		for worker := range workers {
			group.Go(func() {
				for i := worker; i < len(scopes); i += workers {
					rankScope(&scopes[i])
				}
			})
		}
		group.Wait()
	}
	for i := range scopes {
		part := &scopes[i]
		if part.err != nil {
			return out, part.err
		}
		readGraph := mode == engine.SearchModeHybrid && compiled.Match != "" && selectedSeeds < 10
		if len(scopes) > 1 && (readGraph || includeSession) {
			err := e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
				if readGraph {
					query, err := currentQueryVector(tx, part)
					if err != nil {
						return err
					}
					filter := makeRecallScope(part.scope, req.Filters, mode)
					docs, err := queryGraph(tx, part, filter, query, part.lexical)
					if err != nil {
						return err
					}
					if len(docs) > 0 {
						ids, err := supportingChunks(ctx, tx, filter, docs, size)
						if err != nil {
							return err
						}
						lexical := uniqueIDs(append(part.lexical, ids...))
						if len(lexical) > len(part.lexical) {
							clear(part.hits)
							neighbors := part.neighbors
							if len(query) == 0 {
								neighbors = nil
							}
							if err := scoreCandidates(ctx, tx, part.scope.DatasetID, lexical, neighbors, len(part.lexical), len(query) > 0, part.hits); err != nil {
								return err
							}
						}
					}
				}
				return readSession(tx, part.scope)
			})
			if err != nil {
				return out, err
			}
		}
		for key, hit := range part.hits {
			if prior, exists := candidates[key]; !exists || betterCandidate(hit, prior) {
				candidates[key] = hit
			}
		}
	}
	ranked := make([]searchCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		if mode == engine.SearchModeCode && candidate.hit.Metadata["kind"] == "code" {
			// RRF distances are at least 1/2. Rank indexed code ahead of legacy files.
			candidate.hit.Score *= 0.5
		}
		ranked = append(ranked, candidate)
	}
	sort.Slice(ranked, func(i, j int) bool { return betterCandidate(ranked[i], ranked[j]) })
	for _, entry := range ranked[:min(limit, len(ranked))] {
		out.Hits = append(out.Hits, entry.hit)
	}
	if mode == engine.SearchModeCode {
		out.GraphContext.CodeFacts = matchedCodeFacts(compiled, out.Hits)
	}
	out.OK = true
	return out, nil
}

type lexicalCandidate struct {
	id                                 int64
	score                              float64
	terms, exact, text, title, heading string
}

func ftsCandidates(ctx context.Context, tx *sql.Tx, q CompiledFTSQuery, scope recallScope, limit int) ([]int64, error) {
	matches, err := readFTSCandidates(ctx, tx, q.Match, scope, limit)
	if err != nil {
		return nil, err
	}
	if len(matches) == 0 && q.FallbackMatch != "" {
		matches, err = readFTSCandidates(ctx, tx, q.FallbackMatch, scope, limit)
		if err != nil {
			return nil, err
		}
		q.Terms = q.FallbackTerms
		q.Proximity = nil
	}
	padTerms := func(terms []string) []string {
		padded := make([]string, len(terms))
		for i, term := range terms {
			padded[i] = " " + term + " "
		}
		return padded
	}
	terms, exactTerms := padTerms(q.Terms), padTerms(q.ExactTerms)
	for i := range matches {
		c := &matches[i]
		words := " " + c.terms + " "
		exact := " " + c.exact + " "
		gain := 0.0
		for _, term := range terms {
			if strings.Contains(words, term) {
				gain += 1 / float64(len(q.Terms))
			}
		}
		for _, term := range exactTerms {
			if strings.Contains(exact, term) {
				gain += 2
			}
		}
		if strings.Contains(NormalizeText(c.title+" "+c.heading+" "+c.text), q.Phrase) {
			gain += 1
		} else if len(q.Proximity) > 0 {
			gain += nearbyTerms(c.terms, q.Proximity) * 0.5
		}
		c.score = math.Log1p(-c.score) + gain
	}
	sort.SliceStable(matches, func(i, j int) bool { return matches[i].score > matches[j].score })
	ids := make([]int64, len(matches))
	for i, c := range matches {
		ids[i] = c.id
	}
	return ids, nil
}

func readFTSCandidates(ctx context.Context, tx *sql.Tx, match string, scope recallScope, limit int) ([]lexicalCandidate, error) {
	fetchK := limit
	if scope.hasOptionalFilters {
		fetchK = min(max(limit*4, 128), 512)
	}
	type rankedRow struct {
		id    int64
		score float64
	}
	rows, err := tx.QueryContext(ctx, `SELECT rowid, bm25(chunks_fts,8,1,0,0) AS score
 FROM chunks_fts
 WHERE chunks_fts MATCH ?
 ORDER BY score, rowid
 LIMIT ?`, match, fetchK)
	if err != nil {
		return nil, err
	}
	ranked, err := collectRows(rows, func(rows *sql.Rows) (rankedRow, error) {
		var item rankedRow
		err := rows.Scan(&item.id, &item.score)
		return item, err
	})
	if err != nil || len(ranked) == 0 {
		return nil, err
	}

	ids := make([]int64, len(ranked))
	for i, item := range ranked {
		ids[i] = item.id
	}
	rows, err = tx.QueryContext(ctx, `SELECT chunks.id, chunks.fts_tokens, chunks.exact_tokens, chunks.text, chunks.title, chunks.heading_path
 FROM chunks`+recallJoins+`
 WHERE chunks.id IN (SELECT value FROM json_each(?)) AND `+scope.where, append([]any{jsonList(ids)}, scope.args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byID := make(map[int64]lexicalCandidate, len(ranked))
	for rows.Next() {
		var c lexicalCandidate
		if err := rows.Scan(&c.id, &c.terms, &c.exact, &c.text, &c.title, &c.heading); err != nil {
			return nil, err
		}
		byID[c.id] = c
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	matches := make([]lexicalCandidate, 0, min(limit, len(byID)))
	for _, item := range ranked {
		c, ok := byID[item.id]
		if !ok {
			continue
		}
		c.score = item.score
		matches = append(matches, c)
		if len(matches) == limit {
			return matches, nil
		}
	}
	if len(ranked) < fetchK {
		return matches, nil
	}

	// FTS matches beyond the cap may still satisfy the scope.
	args := append(append([]any{match}, scope.args...), limit)
	rows, err = tx.QueryContext(ctx, `WITH top AS MATERIALIZED (
 SELECT chunks.id, bm25(chunks_fts,8,1,0,0) AS score
 FROM chunks_fts JOIN chunks ON chunks.id=chunks_fts.rowid`+recallJoins+`
 WHERE chunks_fts MATCH ? AND `+scope.where+`
 ORDER BY score, chunks.id LIMIT ?
 )
 SELECT c.id, top.score, c.fts_tokens, c.exact_tokens, c.text, c.title, c.heading_path
 FROM top JOIN chunks c ON c.id=top.id
 ORDER BY top.score, c.id`, args...)
	if err != nil {
		return nil, err
	}
	return collectRows(rows, func(rows *sql.Rows) (lexicalCandidate, error) {
		var c lexicalCandidate
		err := rows.Scan(&c.id, &c.score, &c.terms, &c.exact, &c.text, &c.title, &c.heading)
		return c, err
	})
}

func nearbyTerms(indexed string, pairs [][2]string) float64 {
	tokens := strings.Fields(indexed)
	last := map[string]int{}
	near := map[[2]string]bool{}
	for i, token := range tokens {
		for _, pair := range pairs {
			if token == pair[1] {
				if pos, ok := last[pair[0]]; ok && i-pos <= 5 {
					near[pair] = true
				}
			}
		}
		last[token] = i
	}
	return float64(len(near)) / float64(len(pairs))
}

func supportingChunks(ctx context.Context, tx *sql.Tx, scope recallScope, docs []string, limit int) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT chunks.id FROM chunks`+recallJoins+" WHERE "+scope.where+
		" AND chunks.document_id IN (SELECT value FROM json_each(?)) ORDER BY d.updated_at DESC,chunks.id LIMIT ?", append(slices.Clone(scope.args), jsonList(docs), limit)...)
	if err != nil {
		return nil, err
	}
	return collectRows(rows, func(rows *sql.Rows) (int64, error) { var id int64; err := rows.Scan(&id); return id, err })
}

func lexicalDocGraphEdgesSQL() string {
	return scopedLexicalDocGraphEdgesSQL("")
}

func scopedLexicalDocGraphEdgesSQL(docFilter string) string {
	// Start with the bounded list of lexical matches and look up chunks by row ID.
	return `WITH docs AS MATERIALIZED (
 SELECT c.document_id,d.content_hash,MIN(r.key) AS pos
 FROM json_each(?1) r
 CROSS JOIN chunks c ON c.id=r.value
 CROSS JOIN documents d ON d.dataset_id=c.dataset_id AND d.id=c.document_id
 WHERE c.dataset_id=?2 AND c.document_id IS NOT NULL AND ` + activeNonCodeGraphSource + docFilter + `
 GROUP BY c.document_id ORDER BY pos LIMIT 5
 )
 SELECT g.id,g.src_id,g.dst_id FROM docs
 CROSS JOIN edge_sources s INDEXED BY idx_edge_sources_doc
   ON s.dataset_id=?2 AND s.document_id=docs.document_id AND s.content_hash=docs.content_hash
 CROSS JOIN edges g ON g.dataset_id=s.dataset_id AND g.id=s.edge_id
 WHERE g.superseded_by IS NULL AND g.rel<>'defines'
 GROUP BY g.id ORDER BY MIN(docs.pos),g.seq DESC LIMIT 30`
}

func lexicalDocGraphSeeds(ctx context.Context, tx *sql.Tx, ds string, lexical []int64, excludeCode bool, filter *recallScope) ([]aliasSeed, error) {
	if len(lexical) == 0 {
		return nil, nil
	}
	docFilter, docArgs := graphDocumentFilter(filter)
	rows, err := tx.QueryContext(ctx, scopedLexicalDocGraphEdgesSQL(docFilter), append([]any{jsonList(lexical), ds}, docArgs...)...)
	if err != nil {
		return nil, err
	}
	edges, err := collectRows(rows, func(rows *sql.Rows) (semanticEdge, error) {
		var edge semanticEdge
		err := rows.Scan(&edge.ID, &edge.Source, &edge.Target)
		return edge, err
	})
	if err != nil || len(edges) == 0 {
		return nil, err
	}
	entityIDs := make([]string, 0, 2*len(edges))
	for _, edge := range edges {
		entityIDs = append(entityIDs, edge.Source, edge.Target)
	}
	return orderedGraphEntitySeeds(ctx, tx, ds, entityIDs, excludeCode, filter)
}

func reachableGraphEdgeIDs(edges []semanticEdge, seen map[string]bool) []string {
	var ids []string
	for _, edge := range edges {
		if seen[edge.Source] || seen[edge.Target] {
			ids = append(ids, edge.ID)
		}
	}
	return uniqueStrings(ids)
}

func uniqueIDs(ids []int64) []int64 {
	out := make([]int64, 0, len(ids))
	seen := map[int64]bool{}
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}
func betterCandidate(a, b searchCandidate) bool {
	if a.hit.Score != b.hit.Score {
		return a.hit.Score < b.hit.Score
	}
	if a.hit.DirectMatch != b.hit.DirectMatch {
		return a.hit.DirectMatch
	}
	if a.updated != b.updated {
		return a.updated > b.updated
	}
	if a.hit.DocumentID != b.hit.DocumentID {
		return a.hit.DocumentID < b.hit.DocumentID
	}
	return a.hit.DatasetID < b.hit.DatasetID
}

func scoreCandidates(ctx context.Context, tx *sql.Tx, ds string, lexical, neighbors []int64, directLexicalCount int, hybrid bool, out map[[2]string]searchCandidate) error {
	if len(lexical)+len(neighbors) == 0 {
		return nil
	}
	weights := map[int64]float64{}
	direct := make(map[int64]bool, directLexicalCount+len(neighbors))
	weight := 1.0
	if hybrid {
		weight = 0.5
	}
	ids := uniqueIDs(append(slices.Clone(lexical), neighbors...))
	for i, id := range lexical {
		weights[id] += weight / (61 + float64(i))
		if i < directLexicalCount {
			direct[id] = true
		}
	}
	for i, id := range neighbors {
		weights[id] += 0.5 / (61 + float64(i))
		direct[id] = true
	}
	rows, err := tx.QueryContext(ctx, `SELECT chunks.id,coalesce(d.id,'rawqa:'||r.id),chunks.kind,chunks.title,chunks.text,
 coalesce(d.session_id,r.session_id,''),coalesce(d.updated_at,r.created_at),coalesce(d.metadata_json,r.payload_json,'{}')
 FROM chunks`+recallJoins+` WHERE chunks.dataset_id=? AND chunks.id IN (SELECT value FROM json_each(?))
 ORDER BY chunks.id`, ds, jsonList(ids))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		candidate := searchCandidate{hit: engine.SearchHit{DatasetID: ds}}
		var id int64
		var session, kind, meta string
		hit := &candidate.hit
		if err := rows.Scan(&id, &hit.DocumentID, &kind, &hit.Title, &hit.Snippet, &session, &candidate.updated, &meta); err != nil {
			return err
		}
		hit.DirectMatch = direct[id]
		hit.Snippet, _ = truncateRunes(hit.Snippet, 600)
		hit.Score = 1 / (1 + 60*weights[id])
		parsed, err := parsePayload(meta)
		if err != nil {
			return err
		}
		sets := nodeSets(parsed)
		hit.Metadata = map[string]any{"native_rrf": weights[id], "kind": mappedKind(kind), "node_set": sets, "node_sets": sets}
		if kind == "code" {
			hit.Metadata["kind"], hit.Metadata["native_kind"] = "code", "code"
			if path := field(parsed, "source_path"); path != "" {
				hit.Metadata["source_path"] = path
			}
			hit.Metadata["symbols"] = parsed["symbols"]
		}
		for _, key := range []string{"lesson_type", "state_key"} {
			if value := field(parsed, key); value != "" {
				hit.Metadata[key] = value
			}
		}
		setSessionMetadata(hit.Metadata, session)
		key := [2]string{ds, hit.DocumentID}
		if previous, ok := out[key]; !ok || betterCandidate(candidate, previous) {
			out[key] = candidate
		}
	}
	return rows.Err()
}

func matchedCodeFacts(query CompiledFTSQuery, hits []engine.SearchHit) []engine.CodeSearchFact {
	const limit = 20
	type factKey struct {
		dataset, name, path string
		line                int
	}
	var exact, matched, fallback []engine.CodeSearchFact
	seen := make(map[factKey]bool)
	for _, hit := range hits {
		if hit.Metadata["kind"] != "code" {
			continue
		}
		path := field(hit.Metadata, "source_path")
		symbols, _ := hit.Metadata["symbols"].([]any)
		for _, raw := range symbols {
			symbol, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			fact := engine.CodeSearchFact{DatasetID: hit.DatasetID, Name: field(symbol, "name"), Kind: field(symbol, "kind"), File: path, Line: int(numberField(symbol, "line"))}
			if fact.Name == "" || fact.Line < 1 {
				continue
			}
			key := factKey{fact.DatasetID, fact.Name, fact.File, fact.Line}
			if seen[key] {
				continue
			}
			seen[key] = true
			identifiers, words := tokenize(fact.Name)
			switch {
			case NormalizeText(fact.Name) == query.Phrase ||
				slices.ContainsFunc(identifiers, func(word string) bool { return slices.Contains(query.ExactTerms, word) }):
				exact = append(exact, fact)
				if len(exact) == limit {
					return exact
				}
			case slices.ContainsFunc(words, func(word string) bool { return slices.Contains(query.Terms, word) }):
				if len(matched) < limit {
					matched = append(matched, fact)
				}
			default:
				if len(fallback) < limit {
					fallback = append(fallback, fact)
				}
			}
		}
	}
	if len(exact)+len(matched) > 0 {
		return append(exact, matched[:min(limit-len(exact), len(matched))]...)
	}
	return fallback
}
func sessionGuidance(ctx context.Context, tx *sql.Tx, scope engine.Scope, session string) (string, error) {
	var payload string
	err := tx.QueryRowContext(ctx, `SELECT payload_json FROM raw_entries WHERE dataset_id=? AND session_id=? AND kind='qa' AND
 (?='' OR user_id=?) ORDER BY created_at DESC,id LIMIT 1`, scope.DatasetID, session, scope.UserID, scope.UserID).Scan(&payload)
	if isMissing(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	meta, err := parsePayload(payload)
	if err != nil {
		return "", err
	}
	if field(meta, "question") == "" && field(meta, "answer") == "" {
		return "", nil
	}
	guidance, _ := truncateRunes(formatQA(meta), 1600)
	return guidance, nil
}
