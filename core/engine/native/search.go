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
const recallWhere = `chunks.dataset_id=? AND (d.lifecycle_state='active' OR r.kind='qa') AND
 (r.id IS NULL OR ?='' OR r.user_id=?) AND
 (?='' OR coalesce(d.session_id,r.session_id)=?) AND
 (?='' OR (?='knowledge' AND chunks.kind IN ('memory','direct')) OR (?='raw_doc' AND chunks.kind IN ('file','qa')) OR chunks.kind=?) AND
 (? OR EXISTS(SELECT 1 FROM json_each(?) requested WHERE requested.value IN (
  WITH tags AS (
   SELECT value FROM json_each(coalesce(d.metadata_json,r.payload_json),'$.node_set')
    WHERE type='text' AND value<>'' AND json_type(coalesce(d.metadata_json,r.payload_json),'$.node_set') IN ('array','text')
   UNION ALL
   SELECT value FROM json_each(coalesce(d.metadata_json,r.payload_json),'$.node_sets')
    WHERE type='text' AND value<>'' AND json_type(coalesce(d.metadata_json,r.payload_json),'$.node_sets') IN ('array','text')
  )
  SELECT value FROM tags UNION ALL SELECT 'uncategorized' WHERE NOT EXISTS(SELECT 1 FROM tags)
 )))`

type recallScope struct {
	where string
	args  []any
}

func recallSessionFilter(filters engine.SearchFilters) string {
	if filters.IncludeSessionContext {
		return ""
	}
	return strings.TrimSpace(filters.SessionID)
}

func makeRecallScope(scope engine.Scope, filters engine.SearchFilters, mode engine.SearchMode) recallScope {
	kind := filters.Kind
	if kind == "code" {
		kind = "file"
	}
	where := recallWhere
	if mode == engine.SearchModeCode {
		where += " AND chunks.kind='file'"
	}
	session := recallSessionFilter(filters)
	return recallScope{where: where, args: []any{scope.DatasetID, scope.UserID, scope.UserID, session, session, kind, kind, kind, kind, len(filters.NodeSets) == 0, jsonList(filters.NodeSets)}}
}

type searchCandidate struct {
	hit     engine.SearchHit
	updated string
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
		out.GraphContext = &engine.GraphSearchContext{DegradedToChunks: true}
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
		scope  engine.Scope
		space  string
		vector []float32
		hits   map[[2]string]searchCandidate
		err    error
	}
	scopes := make([]scopedRecall, 0, len(req.Scopes))
	candidates := map[[2]string]searchCandidate{}
	var embedInfo EmbeddingSpaceInfo
	if e.embedder != nil {
		embedInfo = e.embedder.Info()
	}
	type queryVector struct {
		value       []float32
		unavailable bool
	}
	vectors := map[int]queryVector{}
	for _, scope := range req.Scopes {
		if seen[scope] {
			continue
		}
		seen[scope] = true
		var expected EmbeddingSpaceInfo
		if compiled.Match != "" && e.embedder != nil && mode != engine.SearchModeGraph && embedInfo.Egress != EmbeddingEgressDisabled {
			err := e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
				space, err := activeDatasetSpace(ctx, tx, scope.DatasetID)
				if matchesEmbedder(space.Provider, space.Model, embedInfo) && (embedInfo.Dims == 0 || space.Dims == embedInfo.Dims) {
					expected = space
				}
				return err
			})
			if err != nil {
				return out, err
			}
		}
		var query []float32
		if expected.ID != "" {
			cached, exists := vectors[expected.Dims]
			if !exists {
				embedded, err := e.embedder.Embed(ctx, []string{req.Query})
				if errors.Is(err, ErrEmbedderUnavailable) {
					cached.unavailable = true
				} else if err != nil {
					return out, err
				} else {
					embedded, err = validateEmbeddings(embedded, 1, expected)
					if err != nil {
						return out, err
					}
					cached.value = embedded[0]
				}
				vectors[expected.Dims] = cached
			}
			if !cached.unavailable {
				query = cached.value
			}
		}
		scopes = append(scopes, scopedRecall{scope: scope, space: expected.ID, vector: query})
	}
	selectedSeeds := 0
	queryGraph := func(tx *sql.Tx, scope engine.Scope) ([]string, error) {
		if compiled.Match == "" || selectedSeeds >= 10 {
			return nil, nil
		}
		seeds, err := aliasSeeds(ctx, tx, scope.DatasetID, req.Query, compiled)
		if err != nil {
			return nil, err
		}
		seeds = seeds[:min(len(seeds), 10-selectedSeeds)]
		selectedSeeds += len(seeds)
		var filter *recallScope
		if req.Filters.Kind != "" || len(req.Filters.NodeSets) > 0 || recallSessionFilter(req.Filters) != "" {
			f := makeRecallScope(scope, req.Filters, mode)
			filter = &f
		}
		return graphSearch(ctx, tx, scope.DatasetID, seeds, out.GraphContext, filter)
	}
	rankScope := func(part *scopedRecall) {
		scope := part.scope
		query := part.vector
		part.hits = map[[2]string]searchCandidate{}
		part.err = e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
			// A model switch might have committed while the query was embedding.
			if len(query) > 0 {
				current, err := activeDatasetSpace(ctx, tx, scope.DatasetID)
				if err != nil {
					return err
				}
				if current.ID != part.space {
					query = nil
				}
			}
			filter := makeRecallScope(scope, req.Filters, mode)
			size := max(64, min(limit, 1024)*4)
			var lexical, neighbors []int64
			var err error
			if compiled.Match != "" {
				lexical, err = ftsCandidates(ctx, tx, compiled, filter, size)
				if err != nil {
					return err
				}
			}
			if len(query) > 0 {
				neighbors, err = knn(ctx, tx, scope.DatasetID, query, size,
					" AND chunk_id IN (SELECT chunks.id FROM chunks"+recallJoins+" WHERE "+filter.where+")", filter.args...)
				if err != nil {
					return err
				}
			}
			if mode == engine.SearchModeGraph {
				support, err := queryGraph(tx, scope)
				if err != nil {
					return err
				}
				if len(support) > 0 {
					ids, err := supportingChunks(ctx, tx, filter, support, size)
					if err != nil {
						return err
					}
					lexical = uniqueIDs(append(ids, lexical...))
				}
			}
			return scoreCandidates(ctx, tx, scope.DatasetID, lexical, neighbors, len(query) > 0, part.hits)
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
	includeSession := req.Filters.IncludeSessionContext && req.Filters.SessionID != "" && mode != engine.SearchModeCode
	for _, part := range scopes {
		if part.err != nil {
			return out, part.err
		}
		for key, hit := range part.hits {
			if prior, exists := candidates[key]; !exists || betterCandidate(hit, prior) {
				candidates[key] = hit
			}
		}
		readGraph := mode == engine.SearchModeHybrid && compiled.Match != "" && selectedSeeds < 10
		if !readGraph && !includeSession {
			continue
		}
		err := e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
			if readGraph {
				if _, err := queryGraph(tx, part.scope); err != nil {
					return err
				}
			}
			if includeSession {
				guidance, err := sessionGuidance(ctx, tx, part.scope, req.Filters.SessionID)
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
		})
		if err != nil {
			return out, err
		}
	}
	ranked := make([]searchCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		ranked = append(ranked, candidate)
	}
	sort.Slice(ranked, func(i, j int) bool { return betterCandidate(ranked[i], ranked[j]) })
	for _, entry := range ranked[:min(limit, len(ranked))] {
		out.Hits = append(out.Hits, entry.hit)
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
	args := append([]any{q.Match}, scope.args...)
	rows, err := tx.QueryContext(ctx, `SELECT chunks.id,bm25(chunks_fts,8,1,0,0),chunks.fts_tokens,chunks.exact_tokens,chunks.text,chunks.title,chunks.heading_path
 FROM chunks_fts JOIN chunks ON chunks.id=chunks_fts.rowid`+recallJoins+
		" WHERE chunks_fts MATCH ? AND "+scope.where+" ORDER BY bm25(chunks_fts,8,1,0,0),chunks.id LIMIT ?", append(args, limit)...)
	if err != nil {
		return nil, err
	}
	matches, err := collectRows(rows, func(rows *sql.Rows) (lexicalCandidate, error) {
		var c lexicalCandidate
		err := rows.Scan(&c.id, &c.score, &c.terms, &c.exact, &c.text, &c.title, &c.heading)
		return c, err
	})
	if err != nil {
		return nil, err
	}
	for i := range matches {
		c := &matches[i]
		words := " " + c.terms + " "
		exact := " " + c.exact + " "
		gain := 0.0
		for _, term := range q.Terms {
			if strings.Contains(words, " "+term+" ") {
				gain += 1 / float64(len(q.Terms))
			}
		}
		for _, term := range q.ExactTerms {
			if strings.Contains(exact, " "+term+" ") {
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
	if a.updated != b.updated {
		return a.updated > b.updated
	}
	if a.hit.DocumentID != b.hit.DocumentID {
		return a.hit.DocumentID < b.hit.DocumentID
	}
	return a.hit.DatasetID < b.hit.DatasetID
}

func scoreCandidates(ctx context.Context, tx *sql.Tx, ds string, lexical, neighbors []int64, hybrid bool, out map[[2]string]searchCandidate) error {
	if len(lexical)+len(neighbors) == 0 {
		return nil
	}
	weights := map[int64]float64{}
	weight := 1.0
	if hybrid {
		weight = 0.5
	}
	ids := uniqueIDs(append(slices.Clone(lexical), neighbors...))
	for i, id := range lexical {
		weights[id] += weight / (61 + float64(i))
	}
	for i, id := range neighbors {
		weights[id] += 0.5 / (61 + float64(i))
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
		hit.Snippet, _ = truncateRunes(hit.Snippet, 600)
		hit.Score = 1 / (1 + 60*weights[id])
		parsed, err := parsePayload(meta)
		if err != nil {
			return err
		}
		sets := nodeSets(parsed)
		hit.Metadata = map[string]any{"native_rrf": weights[id], "kind": mappedKind(kind), "node_set": sets, "node_sets": sets}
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
