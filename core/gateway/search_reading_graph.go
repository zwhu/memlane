package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

const slowSearchLogThreshold = 2 * time.Second

func logSlowOrTimedOutSearch(endpoint string, mode engine.SearchMode, scopeCount int, started time.Time, err error) {
	elapsed := time.Since(started)
	reason := ""
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		reason = "engine_timeout"
	case errors.Is(err, context.Canceled) && elapsed >= slowSearchLogThreshold:
		reason = "client_canceled"
	case elapsed >= slowSearchLogThreshold:
		reason = "slow_search"
	default:
		return
	}
	modeLabel := string(mode)
	if modeLabel == "" {
		modeLabel = "default"
	}
	log.Printf("gateway search diagnostic endpoint=%s mode=%s scopes=%d elapsed_ms=%d reason=%s",
		endpoint, modeLabel, scopeCount, elapsed.Milliseconds(), reason)
}

type searchInput struct {
	Query     string `json:"q"`
	Filter    string `json:"filter"`
	ProjectID string `json:"project_id"`
	DatasetID string `json:"dataset_id"`
	Limit     int    `json:"limit"`
	Semantic  bool   `json:"semantic"`
}

func (s *Server) search(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	in := searchInput{Query: q.Get("q"), Filter: q.Get("filter"), ProjectID: q.Get("project_id"), DatasetID: q.Get("dataset_id"),
		Limit: parseLimit(q.Get("limit"), 30, 50), Semantic: parseBool(q.Get("semantic"))}
	if r.Method == http.MethodPost && !s.decodeBody(w, r, &in) {
		return
	}
	if in.Filter == "" {
		in.Filter = "all"
	}
	in.Query = strings.TrimSpace(in.Query)
	if in.Query == "" || utf8.RuneCountInString(in.Query) > 256 ||
		!slices.Contains([]string{"all", "knowledge", "common", "raw"}, in.Filter) {
		writeDomainError(w, domain.ErrInvalidArgument)
		return
	}
	if in.Limit < 1 {
		in.Limit = 30
	}
	in.Limit = min(in.Limit, 50)
	ctx := r.Context()
	var items []catalogItem
	var sessions []rawItem
	var refs []datasetRef
	var matchedNames map[codexThreadKey]string
	if in.Filter == "raw" || in.Filter == "all" {
		matchedNames = codexThreadNames(ctx, s.store.Reader(), nil, in.Query)
	}
	err := snapshot(ctx, s.store, func(tx *sql.Tx) error {
		var err error
		refs, err = datasetRefs(ctx, tx)
		if err != nil {
			return err
		}
		refs = filterDatasetRefs(refs, in.ProjectID, in.DatasetID)
		if len(refs) == 0 && (in.ProjectID != "" || in.DatasetID != "") {
			return domain.ErrForbidden
		}
		refs = slices.DeleteFunc(refs, func(ref datasetRef) bool {
			switch in.Filter {
			case "common":
				return ref.Kind != "common"
			case "knowledge", "raw":
				return ref.Kind == "common"
			default:
				return false
			}
		})
		items, sessions, err = s.catalogSearch(ctx, tx, in, refs, matchedNames)
		return err
	})
	if writeDomainError(w, err) {
		return
	}
	applyCodexThreadNames(ctx, s.store.Reader(), sessions)
	hits := []engine.SearchHit{}
	if in.Semantic && len(refs) > 0 {
		scopes := make([]engine.Scope, 0, len(refs))
		for _, ref := range refs {
			scopes = append(scopes, engine.Scope{DatasetID: ref.ID})
		}
		engineLimit := in.Limit
		if in.Filter != "all" {
			engineLimit = min(max(in.Limit*4, 50), 200)
		}
		searchCtx, cancel := context.WithTimeout(ctx, s.cfg.SearchTimeout)
		defer cancel()
		started := time.Now()
		res, err := s.cfg.Engine.Search(searchCtx, engine.SearchRequest{Scopes: scopes, Query: in.Query, Limit: engineLimit,
			Filters: engine.SearchFilters{Limit: engineLimit}})
		if err == nil {
			err = searchCtx.Err()
		}
		logSlowOrTimedOutSearch("api_search", "", len(scopes), started, err)
		if err == nil && !res.OK {
			err = engine.ErrUnavailable
		}
		if writeEngineError(w, err) {
			return
		}
		hits = authorizedHits(res.Hits, scopes, max(len(res.Hits), engineLimit))
		hits, err = s.filterSemanticHits(searchCtx, in.Filter, hits)
		if writeDomainError(w, err) {
			return
		}
		if len(hits) > in.Limit {
			hits = hits[:in.Limit]
		}
		if err = enrichSearchHits(searchCtx, s.store.Reader(), hits); writeDomainError(w, err) {
			return
		}
	}
	if r.Method == http.MethodPost {
		s.searches.add(searchEntry{in.Query, in.Filter, in.ProjectID, in.DatasetID, len(items) + len(sessions) + len(hits), domain.NowUTCNS()})
	}
	combined := make([]any, 0, len(items)+len(sessions))
	for _, item := range items {
		combined = append(combined, item)
	}
	for _, session := range sessions {
		combined = append(combined, session)
	}
	combined, hasMore := pageWindow(combined, in.Limit)
	writeJSON(w, 200, map[string]any{"ok": true, "query": in.Query, "filter": in.Filter,
		"items": combined, "semantic_hits": hits, "generation": catalogGeneration, "has_more": hasMore})
}

func (s *Server) filterSemanticHits(ctx context.Context, filter string, hits []engine.SearchHit) ([]engine.SearchHit, error) {
	if filter == "all" || len(hits) == 0 {
		return hits, nil
	}
	ids := make([][2]string, 0, len(hits))
	for _, hit := range hits {
		ids = append(ids, [2]string{hit.DatasetID, hit.DocumentID})
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	// A search adapter can search whole datasets. Qualify each result using the catalog.
	query := `SELECT CAST(ref.key AS INTEGER), ` + documentKind + ` FROM json_each(?) ref
  JOIN memories d ON d.dataset_id=json_extract(ref.value,'$[0]') AND d.id=json_extract(ref.value,'$[1]') WHERE ` + visibleDocument
	kind := filter
	if filter == "raw" {
		kind = "raw_doc"
	}
	type catalogMatch struct {
		index int
		kind  string
	}
	rows, err := readRows(ctx, s.store.Reader(), query, []any{string(raw)}, func(row rowScanner) (catalogMatch, error) {
		var match catalogMatch
		err := row.Scan(&match.index, &match.kind)
		return match, err
	})
	if err != nil {
		return nil, err
	}
	kinds := make(map[int]string, len(rows))
	for _, match := range rows {
		kinds[match.index] = match.kind
	}
	out := make([]engine.SearchHit, 0, len(hits))
	for i, hit := range hits {
		catalogKind, found := kinds[i]
		if found && catalogKind == kind {
			out = append(out, hit)
		} else if !found && filter == "raw" && strings.HasPrefix(hit.DocumentID, "rawqa:") && len(hit.DocumentID) > len("rawqa:") {
			metadataKind, _ := hit.Metadata["kind"].(string)
			switch metadataKind {
			case "", "raw_doc", "raw_qa", "qa":
				out = append(out, hit)
			}
		}
	}
	return out, nil
}

// enrichSearchHits fills SessionID/AgentID/UserID on rawqa: semantic search hits
// from archived messages (consistent with enrichRecallHits in overview.go) so
// desktop search clicks can open the exact agent/user session without ambiguity.
func enrichSearchHits(ctx context.Context, db sqlRead, hits []engine.SearchHit) error {
	candidates := map[[2]string][]*engine.SearchHit{}
	var wanted [][2]string
	for i := range hits {
		hit := &hits[i]
		entryID, ok := strings.CutPrefix(hit.DocumentID, "rawqa:")
		if !ok || entryID == "" {
			continue
		}
		if hit.SourceType != "" && hit.SourceType != engine.SearchSourceRawQA {
			continue
		}
		if hit.SessionID != "" && hit.AgentID != "" && hit.UserID != "" {
			continue
		}
		key := [2]string{domain.CatalogIdentityKey(hit.DatasetID), entryID}
		if len(candidates[key]) == 0 {
			wanted = append(wanted, key)
		}
		candidates[key] = append(candidates[key], hit)
	}
	if len(wanted) == 0 {
		return nil
	}
	encoded, err := json.Marshal(wanted)
	if err != nil {
		return err
	}
	type target struct {
		key                         [2]string
		sessionID, userID, agentID  string
	}
	rows, err := readRows(ctx, db, `WITH wanted AS (
		SELECT json_extract(value,'$[0]') identity,json_extract(value,'$[1]') entry_id FROM json_each(?)
	), knowledge AS MATERIALIZED (
		SELECT DISTINCT w.identity,w.entry_id FROM wanted w JOIN memories m ON m.id='rawqa:'||w.entry_id
		WHERE memlane_catalog_identity(m.dataset_id)=w.identity AND m.kind IN ('memory','direct')
		AND m.lifecycle_state IN ('active','stale')
	), ranked AS (
		SELECT w.identity,w.entry_id,m.session_id,m.user_id,m.agent_id,
			row_number() OVER (PARTITION BY w.identity,w.entry_id ORDER BY m.updated_at DESC,m.row_id DESC) AS rank
		FROM wanted w JOIN messages m ON m.entry_id=w.entry_id AND memlane_catalog_identity(m.dataset_id)=w.identity
		JOIN projects p ON p.dataset_id=m.dataset_id AND p.status='active'
		WHERE m.kind='capture_qa' AND m.archive_state='available' AND m.session_id<>''
		AND NOT EXISTS (SELECT 1 FROM knowledge k WHERE k.identity=w.identity AND k.entry_id=w.entry_id)
	)
	SELECT identity,entry_id,session_id,user_id,agent_id FROM ranked WHERE rank=1`,
		[]any{string(encoded)}, func(row rowScanner) (target, error) {
			var t target
			err := row.Scan(&t.key[0], &t.key[1], &t.sessionID, &t.userID, &t.agentID)
			return t, err
		})
	if err != nil {
		return err
	}
	for _, row := range rows {
		for _, hit := range candidates[row.key] {
			if hit.SessionID == "" {
				hit.SessionID = row.sessionID
			}
			if hit.AgentID == "" {
				hit.AgentID = row.agentID
			}
			if hit.UserID == "" {
				hit.UserID = row.userID
			}
		}
	}
	return nil
}

func (s *Server) catalogSearch(ctx context.Context, db sqlRead, in searchInput, refs []datasetRef, matchedNames map[codexThreadKey]string) ([]catalogItem, []rawItem, error) {
	raw, err := json.Marshal(refs)
	if err != nil {
		return nil, nil, err
	}
	match := `(instr(lower(` + documentName + `),lower(?2))>0 OR instr(lower(` + documentLabel + `),lower(?2))>0
    OR instr(lower(d.category),lower(?2))>0 OR instr(lower(` + commonCategory + `),lower(?2))>0 OR d.id=?2 OR d.session_id=?2)`
	query := "SELECT " + docFields + "," + projectField + catalogDatasetSource + " AND " + match
	switch in.Filter {
	case "knowledge":
		query += " AND d.kind IN ('memory','direct')"
	case "common":
		query += " AND d.kind='common'"
	case "raw":
		query += " AND d.kind='file'"
	}
	items, err := readCatalogItems(ctx, db, query+" ORDER BY d.sort_ts_desc_key,d.dataset_id,d.id LIMIT ?3",
		[]any{string(raw), in.Query, in.Limit})
	if err != nil {
		return nil, nil, err
	}
	sessions := []rawItem{}
	if in.Filter == "raw" || in.Filter == "all" {
		matchJSON, resolveErr := codexSearchIdentities(ctx, db, matchedNames)
		if resolveErr != nil {
			return nil, nil, resolveErr
		}
		datasetSpellingsJSON, spellingErr := resolveArchiveDatasetSpellings(ctx, db, refs)
		if spellingErr != nil {
			return nil, nil, spellingErr
		}
		scope := ` JOIN (SELECT json_extract(value,'$.project') AS project_id,json_extract(value,'$.id') AS dataset,
				memlane_catalog_identity(json_extract(value,'$.id')) AS identity
			FROM json_each(?1) WHERE json_extract(value,'$.kind')='project') p ON p.identity=memlane_catalog_identity(x.dataset_id)
			WHERE (instr(lower(x.session_id),lower(?2))>0 OR instr(lower(x.agent_id),lower(?2))>0
				OR instr(lower(x.archive_title),lower(?2))>0 OR (x.auxiliary_kind='' AND (
					CASE WHEN x.agent_id='' THEN x.dataset_id ELSE memlane_catalog_identity(x.dataset_id) END,
					x.agent_id,x.session_id,CASE WHEN x.agent_id='' THEN x.user_id ELSE '' END
				) IN (SELECT value->>'$[0]',value->>'$[1]',value->>'$[2]',value->>'$[3]' FROM json_each(?3))) OR EXISTS (
				SELECT 1 FROM json_each(?4) ds
				JOIN messages m
				  ON m.dataset_id=json_extract(ds.value,'$.raw')
				 AND m.session_id=x.session_id
				 AND m.agent_id=x.agent_id
				 AND m.user_id=x.user_id
				WHERE json_extract(ds.value,'$.id')=p.identity
				  AND m.archive_state='available'
				  AND instr(lower(json_extract(m.payload_json,'$.content')),lower(?2))>0))`
		sessions, err = s.rawSessionSearch(ctx, db, scope, []any{string(raw), in.Query, matchJSON, datasetSpellingsJSON}, in.Limit-len(items))
	}
	return items, sessions, err
}

func resolveArchiveDatasetSpellings(ctx context.Context, db sqlRead, refs []datasetRef) (string, error) {
	allowed := make(map[string]bool, len(refs))
	for _, ref := range refs {
		if ref.Kind == "project" && ref.ID != "" {
			allowed[domain.CatalogIdentityKey(ref.ID)] = true
		}
	}
	if len(allowed) == 0 {
		return "[]", nil
	}
	const q = `WITH RECURSIVE raw_ds(dataset_id) AS (
		SELECT MIN(dataset_id) FROM messages
		WHERE archive_state='available'
		UNION ALL
		SELECT (
			SELECT MIN(m.dataset_id) FROM messages m
			WHERE m.archive_state='available'
			  AND m.dataset_id > raw_ds.dataset_id
		)
		FROM raw_ds WHERE raw_ds.dataset_id IS NOT NULL
	)
	SELECT dataset_id FROM raw_ds WHERE dataset_id IS NOT NULL`
	ids, err := readRows(ctx, db, q, nil, scanString)
	if err != nil {
		return "", err
	}
	type datasetSpelling struct {
		ID  string `json:"id"`
		Raw string `json:"raw"`
	}
	out := make([]datasetSpelling, 0, len(allowed))
	for _, rawID := range ids {
		canonical := domain.CatalogIdentityKey(rawID)
		if allowed[canonical] {
			out = append(out, datasetSpelling{ID: canonical, Raw: rawID})
		}
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

func filterDatasetRefs(refs []datasetRef, project, dataset string) []datasetRef {
	datasetKey := domain.CatalogIdentityKey(dataset)
	return slices.DeleteFunc(refs, func(ref datasetRef) bool {
		return project != "" && ref.ProjectID != project || dataset != "" && domain.CatalogIdentityKey(ref.ID) != datasetKey
	})
}

func (s *Server) searchRecent(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	limit := parseLimit(r.URL.Query().Get("limit"), 20, 50)
	var items []catalogItem
	var sessions []rawItem
	err := snapshot(ctx, s.store, func(tx *sql.Tx) error {
		refs, err := datasetRefs(ctx, tx)
		if err != nil {
			return err
		}
		q := r.URL.Query()
		project, dataset := q.Get("project_id"), q.Get("dataset_id")
		refs = filterDatasetRefs(refs, project, dataset)
		items, err = recentKnowledge(ctx, tx, refs, limit)
		if err != nil {
			return err
		}
		raw, err := json.Marshal(refs)
		if err != nil {
			return err
		}
		sessions, err = s.rawSessionSearch(ctx, tx, ` JOIN (
   SELECT json_extract(value,'$.project') AS project_id,json_extract(value,'$.id') AS dataset_id
   FROM json_each(?) WHERE json_extract(value,'$.kind')='project'
  ) p ON memlane_catalog_identity(p.dataset_id)=memlane_catalog_identity(x.dataset_id) WHERE x.is_top_level=1`, []any{string(raw)}, limit)
		return err
	})
	if writeDomainError(w, err) {
		return
	}
	applyCodexThreadNames(ctx, s.store.Reader(), sessions)
	writeJSON(w, 200, map[string]any{"recent_searches": s.searches.recent(limit), "recent_items": items, "generation": catalogGeneration, "knowledge_items": items, "session_items": sessions})
}

func (s *Server) graph(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	id := firstNonEmptyString(r.PathValue("id"), q.Get("project_id"))
	ds := q.Get("dataset_id")
	if id != "" {
		p, err := s.store.GetProject(ctx, id)
		if writeDomainError(w, err) {
			return
		}
		if ds == "" {
			ds = p.DatasetID
		} else if ds != p.DatasetID && ds != p.CodeDatasetID {
			writeDomainError(w, domain.ErrForbidden)
			return
		}
	}
	if writeDomainError(w, s.managedDataset(ctx, ds)) {
		return
	}
	out, err := s.cfg.Engine.Graph(ctx, engine.GraphRequest{Scope: engine.Scope{DatasetID: ds}, Filter: q.Get("filter")})
	if writeEngineError(w, err) {
		return
	}
	writeJSON(w, 200, map[string]any{"ok": out.OK, "dataset_id": ds, "nodes": append([]engine.GraphNode{}, out.Nodes...),
		"edges": append([]engine.GraphEdge{}, out.Edges...), "color_maps": out.ColorMaps})
}
