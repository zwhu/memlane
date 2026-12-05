package native

import (
	"context"
	"database/sql"
	"sort"
	"strings"

	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/engine/native/internal/sqliteutil"
)

const v30GraphSource = "m.dataset_id=e.dataset_id AND m.id=json_extract(source.value,'$.document_id') AND m.content_hash=json_extract(source.value,'$.content_hash') AND m.lifecycle_state IN ('active','stale')"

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
	match := query.ChunkMatch
	if match == "" {
		match = query.ChunkFallbackMatch
	}
	if match == "" {
		out.OK = true
		return out, nil
	}
	match = "(" + match + ")"
	for _, term := range append(query.Terms, query.ExactTerms...) {
		match += " OR {title synonym_tokens}:" + ftsLiteral(term)
	}
	out, err = e.v30SearchMatch(ctx, req, out, match)
	if err == nil && len(out.Hits) == 0 && query.ChunkFallbackMatch != "" && query.ChunkMatch != "" {
		return e.v30SearchMatch(ctx, req, out, query.ChunkFallbackMatch)
	}
	return out, err
}

func (e *Engine) v30SearchMatch(ctx context.Context, req engine.SearchRequest, out engine.SearchResult, match string) (engine.SearchResult, error) {
	limit := min(pageLimit(req.Limit, pageLimit(req.Filters.Limit, 20)), 1000)
	if req.Filters.Limit > 0 {
		limit = min(limit, req.Filters.Limit)
	}
	seen := map[[2]string]engine.SearchHit{}
	facts := map[[2]string]bool{}
	err := e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		for _, scope := range req.Scopes {
			rows, err := tx.QueryContext(ctx, `
WITH matches AS MATERIALIZED (
 SELECT c.*, -bm25(search_fts) AS relevance FROM search_fts JOIN search_chunks c ON c.chunk_rowid=search_fts.rowid
 WHERE search_fts MATCH ? AND c.dataset_id=? AND c.lifecycle_state IN ('active','stale')
), candidates AS (
 SELECT m.id,m.kind,c.title,c.content,m.lifecycle_state,m.session_id,m.meta_json,1.0 + c.relevance AS score, true AS direct_match
 FROM matches c JOIN memories m ON m.id=c.memory_id
 WHERE m.lifecycle_state IN ('active','stale') AND m.kind IN ('memory','direct','common','file') AND ?<>'graph'
 UNION ALL
 SELECT q.entry_id,'qa',c.title,c.content,'active',q.session_id,json_patch(CASE WHEN json_type(q.payload_json,'$.source_meta')='object' THEN json_extract(q.payload_json,'$.source_meta') ELSE '{}' END,  `+strings.ReplaceAll(v30MessageContent, "payload_json", "q.payload_json")+`),1.0 + c.relevance,true
 FROM matches c JOIN messages q ON q.row_id=c.message_row_id
 WHERE q.kind='capture_qa' AND q.archive_state='available' AND q.delivery_purpose IN ('qa','in_session_pending') AND q.extract_result_unknown=0 AND coalesce(json_extract(q.meta_json,'$.session_end_result_unknown'),0)=0 AND q.entry_id<>'' AND (?='' OR coalesce(nullif(json_extract(q.meta_json,'$.engine_user_id'),''),q.user_id)=?) AND ?<>'graph'
 UNION ALL
 SELECT m.id,m.kind,m.title,e.fact_text,m.lifecycle_state,m.session_id,m.meta_json,0.5,false
 FROM graph_edges e JOIN json_each(e.sources_json) source JOIN memories m ON `+v30GraphSource+`
 WHERE e.dataset_id=? AND e.superseded_by IS NULL AND ?<>'chunks' AND EXISTS (
 SELECT 1 FROM matches c WHERE c.edge_id=e.id OR c.entity_id IN (e.src_id,e.dst_id) OR
 EXISTS (
 SELECT 1 FROM graph_edges anchor JOIN json_each(anchor.sources_json) evidence
 JOIN memories seed ON seed.id=json_extract(evidence.value,'$.document_id') AND seed.dataset_id=e.dataset_id
 AND seed.content_hash=json_extract(evidence.value,'$.content_hash') AND seed.lifecycle_state IN ('active','stale')
 WHERE anchor.dataset_id=e.dataset_id AND anchor.superseded_by IS NULL AND (c.edge_id=anchor.id OR c.memory_id=seed.id)
 AND (anchor.src_id IN (e.src_id,e.dst_id) OR anchor.dst_id IN (e.src_id,e.dst_id))
 ))
)
SELECT id,kind,title,content,score*CASE lifecycle_state WHEN 'stale' THEN 0.75 ELSE 1 END,direct_match
FROM candidates WHERE (?='' OR session_id=?)
AND (coalesce(json_array_length(?),0)=0 OR kind IN (SELECT value FROM json_each(?)))
AND (coalesce(json_array_length(?),0)=0 OR EXISTS (
 SELECT 1 FROM (SELECT 1) WHERE 1=1 `+recallNodeSets+`
))
ORDER BY 5 DESC,id`, match, scope.DatasetID, req.Mode, scope.UserID, scope.UserID, req.Mode, scope.DatasetID, req.Mode,
				recallSessionFilter(req.Filters), recallSessionFilter(req.Filters), jsonList(recallKinds(req.Filters.Kind)), jsonList(recallKinds(req.Filters.Kind)), jsonList(req.Filters.NodeSets), jsonList(req.Filters.NodeSets))
			if err != nil {
				return err
			}
			hits, err := sqliteutil.CollectRows(rows, func(row *sql.Rows) (hit engine.SearchHit, err error) {
				var kind string
				hit.DatasetID = scope.DatasetID
				err = row.Scan(&hit.DocumentID, &kind, &hit.Title, &hit.Snippet, &hit.Score, &hit.DirectMatch)
				if kind == "qa" {
					hit.DocumentID = RawQADocPrefix + hit.DocumentID
				}
				hit.Metadata = map[string]any{"native_kind": kind}
				return
			})
			if err != nil {
				return err
			}
			for _, hit := range hits {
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
		}
		return nil
	})
	if err != nil {
		return out, err
	}
	for _, hit := range seen {
		out.Hits = append(out.Hits, hit)
	}
	sort.Slice(out.Hits, func(i, j int) bool {
		a, b := out.Hits[i], out.Hits[j]
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		if a.DatasetID != b.DatasetID {
			return a.DatasetID < b.DatasetID
		}
		return a.DocumentID < b.DocumentID
	})
	out.Hits = out.Hits[:min(limit, len(out.Hits))]
	out.OK = true
	return out, nil
}
func (e *Engine) Graph(ctx context.Context, req engine.GraphRequest) (out engine.GraphPayload, err error) {
	end, err := e.begin()
	if err != nil {
		return out, err
	}
	defer end()
	err = e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT e.id,e.src_id,e.dst_id,e.rel,e.fact_text,a.name,a.entity_type,b.name,b.entity_type
FROM graph_edges e JOIN graph_entities a ON a.dataset_id=e.dataset_id AND a.id=e.src_id JOIN graph_entities b ON b.dataset_id=e.dataset_id AND b.id=e.dst_id
WHERE e.dataset_id=? AND e.superseded_by IS NULL AND (?='' OR instr(lower(a.name||' '||b.name||' '||e.fact_text),lower(?))>0)
AND EXISTS (SELECT 1 FROM json_each(e.sources_json) source JOIN memories m ON `+v30GraphSource+`) ORDER BY e.seq LIMIT 2000`, req.Scope.DatasetID, req.Filter, req.Filter)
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

const recallNodeSets = ` AND EXISTS(SELECT 1 FROM json_each(?) requested WHERE requested.value IN (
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
	for _, value := range strings.Split(strings.ToLower(raw), ",") {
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
