package native

import (
	"context"
	"strings"

	"github.com/zwhu/memlane/core/engine"
)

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

func (e *Engine) Search(ctx context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
	out := engine.SearchResult{Hits: []engine.SearchHit{}}
	end, err := e.begin()
	if err != nil {
		return out, err
	}
	defer end()

	return e.v30Search(ctx, req)
}
