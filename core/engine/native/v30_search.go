package native

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/engine/native/internal/lexical"
	"github.com/zwhu/memlane/core/engine/native/internal/sqliteutil"
)

const liveGraphSourceSQL = "m.dataset_id=e.dataset_id AND m.id=json_extract(source.value,'$.document_id') AND m.content_hash=json_extract(source.value,'$.content_hash') AND m.lifecycle_state IN ('active','stale')"

// memorySourcesSQL resolves the archive entry IDs a memory was distilled from:
// the source column first, then the legacy meta_json copy.
const memorySourcesSQL = `CASE WHEN json_array_length(m.source_message_ids_json)>0 THEN m.source_message_ids_json
 WHEN json_type(m.meta_json,'$.source_entry_ids')='array' THEN json_extract(m.meta_json,'$.source_entry_ids') ELSE '[]' END`

// rawQAScorePrior down-weights raw Q&A evidence relative to distilled memories
// (same multiplicative-prior style as the stale 0.75 factor): a distilled memory
// wins a comparable lexical match, while a clearly stronger raw match can still rank first.
const rawQAScorePrior = "0.8"

// anchorAdoptionPrior is a small, capped multiplicative boost for active
// memories whose anchored files were read or edited after recall in earlier
// sessions (meta_json counters written by the gateway). It is 1.0 for
// unadopted memories, 1.05 per adopted session (at most two), +0.05 once any
// session edited an anchored file, capped at 1.15. Stale memories keep only
// their 0.75 factor: adoption never outweighs a changed anchor.
const anchorAdoptionPrior = `CASE WHEN m.lifecycle_state='active' THEN 1.0 + min(0.15,
 0.05 * min(max(coalesce(json_extract(m.meta_json,'$.recall_adopted_sessions'),0),0),2)
 + 0.05 * (coalesce(json_extract(m.meta_json,'$.recall_adopted_edits'),0) > 0)) ELSE 1.0 END`

func searchSourceEntryIDs(raw string) []string {
	var values []any
	if json.Unmarshal([]byte(raw), &values) != nil {
		return []string{}
	}
	ids := make([]string, 0, len(values))
	for _, value := range values {
		if id, ok := value.(string); ok && strings.TrimSpace(id) != "" && !slices.Contains(ids, strings.TrimSpace(id)) {
			ids = append(ids, strings.TrimSpace(id))
		}
	}
	return ids
}

func (e *Engine) Search(ctx context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
	out := engine.SearchResult{Hits: []engine.SearchHit{}}
	end, err := e.begin()
	if err != nil {
		return out, err
	}
	defer end()
	if req.Mode != engine.SearchModeChunks {
		out.GraphContext = &engine.GraphSearchContext{}
	}
	if req.Mode != "" && req.Mode != engine.SearchModeChunks && req.Mode != engine.SearchModeHybrid && req.Mode != engine.SearchModeGraph {
		return out, engine.ErrInvalidArgument
	}
	query := CompileFTSQuery(req.Query)
	var coverage *strictCoverage
	if req.Filters.StrictHookRelevance {
		strict, ok := newStrictCoverage(query)
		if !ok {
			// Only single CJK characters (or nothing) survived compilation:
			// automatic hook recall abstains instead of matching noise.
			out.OK = true
			return out, nil
		}
		coverage = &strict
	}
	match := cmp.Or(query.ChunkMatch, query.ChunkFallbackMatch)
	if match == "" {
		out.OK = true
		return out, nil
	}
	match = "(" + match + ")"
	for _, term := range append(query.Terms, query.ExactTerms...) {
		match += " OR {title synonym_tokens}:" + ftsLiteral(term)
	}
	out, err = e.searchMatch(ctx, req, out, match, coverage)
	if err == nil && len(out.Hits) == 0 && query.ChunkFallbackMatch != "" && query.ChunkMatch != "" && coverage == nil {
		return e.searchMatch(ctx, req, out, query.ChunkFallbackMatch, nil)
	}
	return out, err
}

// strictCoverage is the minimum lexical evidence a direct chunk must carry for
// ordinary automatic hook recall (SearchFilters.StrictHookRelevance).
type strictCoverage struct {
	exact []string
	terms []string
}

// newStrictCoverage drops single-CJK-character terms (CompileFTSQuery promotes
// them to Terms when nothing else is left); ok is false when no informative
// term or exact identifier remains.
func newStrictCoverage(query CompiledFTSQuery) (strictCoverage, bool) {
	cov := strictCoverage{exact: query.ExactTerms}
	for _, term := range query.Terms {
		if r, n := utf8.DecodeRuneInString(term); n == len(term) && lexical.IsCJK(r) {
			continue
		}
		cov.terms = append(cov.terms, term)
	}
	return cov, len(cov.exact)+len(cov.terms) > 0
}

// keeps reports whether a chunk matches an exact identifier, or enough distinct
// query terms in its combined lexical bag (body, write-time phrases, title, synonyms).
func (s strictCoverage) keeps(exactTokens, wordTokens, title, synonyms string) bool {
	extraExact, titleWords := lexical.Tokenize(title)
	synExact, synWords := lexical.Tokenize(synonyms)
	exactBag := " " + exactTokens + " " + strings.Join(extraExact, " ") + " " + strings.Join(synExact, " ") + " "
	for _, term := range s.exact {
		if strings.Contains(exactBag, " "+term+" ") {
			return true
		}
	}
	need := min(2, len(s.terms))
	if need == 0 || len(s.terms) == 1 && len(s.exact) > 0 {
		return false
	}
	words := map[string]bool{}
	for _, word := range slices.Concat(strings.Fields(wordTokens), titleWords, synWords) {
		words[word] = true
	}
	matched := 0
	for _, term := range s.terms {
		if words[term] {
			matched++
		}
	}
	return matched >= need
}

type searchRow struct {
	hit  engine.SearchHit
	keep bool
}

// searchMatchSQL builds the single-statement retrieval query for Search.
// Parameter slots:
//
//	?1 = FTS MATCH expression
//	?2 = scope.DatasetID
//	?3 = req.Mode
//	?4 = scope.UserID
//	?5 = session filter
//	?6 = JSON array of allowed kinds
//	?7 = JSON array of requested node_sets
func searchMatchSQL(withCoverage bool) string {
	// Coverage columns are only materialized for strict hook recall; every other
	// caller selects constant empty strings and keeps its original SQL plan and scores.
	directCoverage, noCoverage := "'' AS cov_exact,'' AS cov_words,'' AS cov_title,'' AS cov_synonyms", "'','','',''"
	if withCoverage {
		directCoverage = "c.exact_tokens||' '||c.phrase_exact_tokens AS cov_exact,c.fts_tokens||' '||c.phrase_fts_tokens AS cov_words,c.title AS cov_title,c.synonym_tokens AS cov_synonyms"
	}
	return `
WITH matches AS MATERIALIZED (
 SELECT c.*, -bm25(search_fts) AS relevance FROM search_fts JOIN search_chunks c ON c.chunk_rowid=search_fts.rowid
 WHERE search_fts MATCH ?1 AND c.dataset_id=?2 AND c.lifecycle_state IN ('active','stale')
), matched_edges AS MATERIALIZED (
 SELECT DISTINCT edge_id AS id FROM matches WHERE edge_id IS NOT NULL
), matched_memories AS MATERIALIZED (
 SELECT DISTINCT memory_id AS id FROM matches WHERE memory_id IS NOT NULL
), anchor_edges AS MATERIALIZED (
 SELECT DISTINCT anchor.src_id, anchor.dst_id
 FROM graph_edges anchor
 CROSS JOIN json_each(anchor.sources_json) evidence
 CROSS JOIN memories seed
 WHERE ?3<>'chunks' AND anchor.dataset_id=?2 AND anchor.superseded_by IS NULL
 AND (anchor.id IN (SELECT id FROM matched_edges) OR json_extract(evidence.value,'$.document_id') IN (SELECT id FROM matched_memories))
 AND seed.dataset_id=anchor.dataset_id AND seed.id=json_extract(evidence.value,'$.document_id')
 AND seed.content_hash=json_extract(evidence.value,'$.content_hash') AND seed.lifecycle_state IN ('active','stale')
), seed_entities AS MATERIALIZED (
 SELECT DISTINCT entity_id AS id FROM matches WHERE entity_id IS NOT NULL
 UNION
 SELECT src_id FROM anchor_edges
 UNION
 SELECT dst_id FROM anchor_edges
), candidates AS (
 SELECT m.id,m.kind,c.title,c.content,m.lifecycle_state,m.session_id,m.meta_json,(1.0 + c.relevance) * ` + anchorAdoptionPrior + ` AS score, true AS direct_match,` + memorySourcesSQL + ` AS sources,` + directCoverage + `
 FROM matches c CROSS JOIN memories m ON m.id=c.memory_id
 WHERE m.lifecycle_state IN ('active','stale') AND m.kind IN ('memory','direct','common','file') AND ?3<>'graph'
 UNION ALL
 SELECT q.entry_id,'qa',c.title,c.content,'active',q.session_id,json_patch(CASE WHEN json_type(q.payload_json,'$.source_meta')='object' THEN json_extract(q.payload_json,'$.source_meta') ELSE '{}' END,  ` + strings.ReplaceAll(messageContentSQL, "payload_json", "q.payload_json") + `),` + rawQAScorePrior + ` * (1.0 + c.relevance),true,json_array(q.entry_id),` + directCoverage + `
 FROM matches c CROSS JOIN messages q ON q.row_id=c.message_row_id
 WHERE q.kind='capture_qa' AND q.archive_state='available' AND q.delivery_purpose='qa' AND q.extract_result_unknown=0 AND coalesce(json_extract(q.meta_json,'$.session_end_result_unknown'),0)=0 AND q.entry_id<>'' AND (?4='' OR coalesce(nullif(json_extract(q.meta_json,'$.engine_user_id'),''),q.user_id)=?4) AND ?3<>'graph'
 UNION ALL
 SELECT m.id,m.kind,m.title,e.fact_text,m.lifecycle_state,m.session_id,m.meta_json,0.5,false,` + memorySourcesSQL + `,` + noCoverage + `
 FROM graph_edges e CROSS JOIN json_each(e.sources_json) source CROSS JOIN memories m
 WHERE ?3<>'chunks' AND e.dataset_id=?2 AND e.superseded_by IS NULL AND ` + liveGraphSourceSQL + `
 AND (e.id IN (SELECT id FROM matched_edges) OR e.src_id IN (SELECT id FROM seed_entities) OR e.dst_id IN (SELECT id FROM seed_entities))
)
SELECT id,kind,title,content,score*CASE lifecycle_state WHEN 'stale' THEN 0.75 ELSE 1 END,direct_match,session_id,sources,cov_exact,cov_words,cov_title,cov_synonyms
FROM candidates WHERE (?5='' OR session_id=?5)
AND (coalesce(json_array_length(?6),0)=0 OR kind IN (SELECT value FROM json_each(?6)))
AND (coalesce(json_array_length(?7),0)=0 OR EXISTS (
 SELECT 1 FROM (SELECT 1) WHERE 1=1 ` + recallNodeSets + `
))
ORDER BY 5 DESC,id`
}

func (e *Engine) searchMatch(ctx context.Context, req engine.SearchRequest, out engine.SearchResult, match string, coverage *strictCoverage) (engine.SearchResult, error) {
	limit := min(pageLimit(req.Limit, pageLimit(req.Filters.Limit, 20)), 1000)
	if req.Filters.Limit > 0 {
		limit = min(limit, req.Filters.Limit)
	}
	seen := map[[2]string]engine.SearchHit{}
	facts := map[[2]string]bool{}
	session, kinds, tags := recallSessionFilter(req.Filters), jsonList(recallKinds(req.Filters.Kind)), jsonList(req.Filters.NodeSets)
	querySQL := searchMatchSQL(coverage != nil)
	var rows []searchRow
	err := e.readTx(ctx, func(tx *sql.Tx) error {
		for _, scope := range req.Scopes {
			hits, err := sqliteutil.Query(ctx, tx, func(row *sql.Rows) (out searchRow, err error) {
				var kind, sources, covExact, covWords, covTitle, covSynonyms string
				hit := &out.hit
				hit.DatasetID = scope.DatasetID
				if err = row.Scan(&hit.DocumentID, &kind, &hit.Title, &hit.Snippet, &hit.Score, &hit.DirectMatch, &hit.SessionID, &sources,
					&covExact, &covWords, &covTitle, &covSynonyms); err != nil {
					return
				}
				hit.SourceEntryIDs = searchSourceEntryIDs(sources)
				if kind == "qa" {
					hit.DocumentID = RawQADocPrefix + hit.DocumentID
				}
				hit.NativeKind, hit.SourceType = kind, engine.SearchSourceType(kind)
				hit.Metadata = map[string]any{"native_kind": kind}
				out.keep = coverage == nil || !hit.DirectMatch || coverage.keeps(covExact, covWords, covTitle, covSynonyms)
				return
			}, querySQL, match, scope.DatasetID, req.Mode, scope.UserID, session, kinds, tags)
			if err != nil {
				return err
			}
			rows = append(rows, hits...)
		}
		return nil
	})
	if err != nil {
		return out, err
	}
	// Strict hook recall drops under-covered direct chunks before the limit is
	// applied, and never surfaces graph expansion for a dataset without a
	// surviving direct match in that same dataset.
	var directDatasets map[string]bool
	if coverage != nil {
		directDatasets = make(map[string]bool)
		for _, row := range rows {
			if row.keep && row.hit.DirectMatch {
				directDatasets[row.hit.DatasetID] = true
			}
		}
	}
	for _, row := range rows {
		hit := row.hit
		if !row.keep || !hit.DirectMatch && coverage != nil && !directDatasets[hit.DatasetID] {
			continue
		}
		if !hit.DirectMatch && out.GraphContext != nil && len(out.GraphContext.Facts) < limit {
			key := [2]string{hit.DatasetID, hit.Snippet}
			if !facts[key] {
				facts[key] = true
				out.GraphContext.Facts = append(out.GraphContext.Facts, engine.GraphSearchFact{DatasetID: hit.DatasetID, Text: hit.Snippet})
			}
		}
		key := [2]string{hit.DatasetID, hit.DocumentID}
		if old, ok := seen[key]; !ok || hit.Score > old.Score {
			seen[key] = hit
		}
	}
	for _, hit := range seen {
		out.Hits = append(out.Hits, hit)
	}
	slices.SortFunc(out.Hits, func(a, b engine.SearchHit) int {
		// Keep the original score order and stable identity tie-breaks.
		if a.Score != b.Score {
			return cmp.Compare(b.Score, a.Score)
		}
		return cmp.Or(cmp.Compare(a.DatasetID, b.DatasetID), cmp.Compare(a.DocumentID, b.DocumentID))
	})
	out.Hits = out.Hits[:min(limit, len(out.Hits))]
	out.OK = true
	return out, nil
}

// graphQuerySQL lists active live-backed graph edges for a dataset.
// Parameter slots:
//
//	?1 = req.Scope.DatasetID
//	?2 = req.Filter
const graphQuerySQL = `SELECT e.id,e.src_id,e.dst_id,e.rel,e.fact_text,a.name,a.entity_type,b.name,b.entity_type
FROM graph_edges e JOIN graph_entities a ON a.dataset_id=e.dataset_id AND a.id=e.src_id JOIN graph_entities b ON b.dataset_id=e.dataset_id AND b.id=e.dst_id
WHERE e.dataset_id=?1 AND e.superseded_by IS NULL AND (?2='' OR instr(lower(a.name||' '||b.name||' '||e.fact_text),lower(?2))>0)
AND EXISTS (SELECT 1 FROM json_each(e.sources_json) source CROSS JOIN memories m WHERE ` + liveGraphSourceSQL + `) ORDER BY e.seq LIMIT 2000`

func (e *Engine) Graph(ctx context.Context, req engine.GraphRequest) (out engine.GraphPayload, err error) {
	end, err := e.begin()
	if err != nil {
		return out, err
	}
	defer end()
	err = e.readTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, graphQuerySQL, req.Scope.DatasetID, req.Filter)
		if err != nil {
			return err
		}
		defer rows.Close()
		seen := map[string]bool{}
		for rows.Next() {
			var edge engine.GraphEdge
			var a, b engine.GraphNode
			if err := rows.Scan(&edge.ID, &a.ID, &b.ID, &edge.Relationship, &edge.Label, &a.Label, &a.Type, &b.Label, &b.Type); err != nil {
				return err
			}
			edge.Source, edge.Target = a.ID, b.ID
			for _, n := range []engine.GraphNode{a, b} {
				if !seen[n.ID] {
					seen[n.ID] = true
					out.Nodes = append(out.Nodes, n)
				}
			}
			out.Edges = append(out.Edges, edge)
		}
		return rows.Err()
	})
	out.OK = err == nil
	return
}

// recallNodeSets filters candidates by requested node_sets using numbered
// parameter ?7 from searchMatchSQL.
const recallNodeSets = ` AND EXISTS(SELECT 1 FROM json_each(?7) requested WHERE requested.value IN (
  WITH tags AS (
   SELECT value FROM json_each(candidates.meta_json,'$.node_set')
    WHERE type='text' AND value<>'' AND json_type(candidates.meta_json,'$.node_set') IN ('array','text')
   UNION ALL
   SELECT value FROM json_each(candidates.meta_json,'$.node_sets')
    WHERE type='text' AND value<>'' AND json_type(candidates.meta_json,'$.node_sets') IN ('array','text')
  )
  SELECT value FROM tags UNION ALL SELECT 'uncategorized' WHERE NOT EXISTS(SELECT 1 FROM tags)
 ))`

func recallSessionFilter(filters engine.SearchFilters) string {
	if filters.IncludeSessionContext {
		return ""
	}
	return strings.TrimSpace(filters.SessionID)
}

func recallKinds(raw string) []string {
	var kinds []string
	for value := range strings.SplitSeq(strings.ToLower(raw), ",") {
		kind := strings.TrimSpace(value)
		switch kind {
		case "knowledge":
			kinds = append(kinds, "memory", "direct")
		case "distilled":
			kinds = append(kinds, "memory", "common", "direct")
		case "raw_doc":
			kinds = append(kinds, "file", "qa")
		case "":
		default:
			kinds = append(kinds, kind)
		}
	}
	return uniqueStrings(kinds)
}
