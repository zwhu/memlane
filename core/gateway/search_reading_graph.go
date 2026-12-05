package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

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
	if r.Method == http.MethodPost && !decodeJSON(w, r, s.cfg.MaxBodyBytes, &in) {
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
	if s.cfg.Unified != nil {
		s.unifiedSearch(w, r, in)
		return
	}
	metadata := r.URL.Path == "/v1/search/metadata"
	ctx := r.Context()
	var items []catalogItem
	var sessions []rawItem
	var refs []datasetRef
	var matchedNames map[codexThreadKey]string
	if in.Filter == "raw" || in.Filter == "all" {
		matchedNames = codexThreadNames(ctx, s.cfg.Store.DB(), nil, in.Query)
	}
	err := snapshot(ctx, s.cfg.Store, func(tx *sql.Tx) error {
		var err error
		refs, err = datasetRefs(ctx, tx)
		if err != nil {
			return err
		}
		refs = slices.DeleteFunc(refs, func(ref datasetRef) bool {
			return in.ProjectID != "" && ref.ProjectID != in.ProjectID || in.DatasetID != "" && domain.CatalogIdentityKey(ref.ID) != domain.CatalogIdentityKey(in.DatasetID)
		})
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
		query := in
		if metadata {
			query.Limit++
		}
		items, sessions, err = s.catalogSearch(ctx, tx, query, refs, matchedNames)
		return err
	})
	if err != nil {
		writeDomainError(w, err)
		return
	}
	applyCodexThreadNames(ctx, s.cfg.Store.DB(), sessions)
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
		res, err := s.cfg.Engine.Search(searchCtx, engine.SearchRequest{Scopes: scopes, Query: in.Query, Limit: engineLimit,
			Filters: engine.SearchFilters{Limit: engineLimit}})
		if err == nil {
			err = searchCtx.Err()
		}
		if err == nil && !res.OK {
			err = engine.ErrUnavailable
		}
		if err != nil {
			writeEngineError(w, err)
			return
		}
		hits = authorizedHits(res.Hits, scopes, max(len(res.Hits), engineLimit))
		hits, err = s.filterSemanticHits(searchCtx, in.Filter, hits)
		if err != nil {
			writeDomainError(w, err)
			return
		}
		if len(hits) > in.Limit {
			hits = hits[:in.Limit]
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
	hasMore := len(combined) > in.Limit
	writeJSON(w, 200, map[string]any{"ok": true, "query": in.Query, "filter": in.Filter,
		"items": combined[:min(len(combined), in.Limit)], "semantic_hits": hits, "generation": catalogGeneration, "has_more": hasMore})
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
	query := `SELECT CAST(ref.key AS INTEGER), d.kind FROM json_each(?) ref
  JOIN catalog_docs d ON d.dataset_id=json_extract(ref.value,'$[0]') AND d.doc_id=json_extract(ref.value,'$[1]')`
	kind := filter
	if filter == "raw" {
		kind = "raw_doc"
	}
	type catalogMatch struct {
		index int
		kind  string
	}
	rows, err := readRows(ctx, s.cfg.Store.DB(), query, []any{string(raw)}, func(row rowScanner) (catalogMatch, error) {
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

func (s *Server) catalogSearch(ctx context.Context, db sqlRead, in searchInput, refs []datasetRef, matchedNames map[codexThreadKey]string) ([]catalogItem, []rawItem, error) {
	raw, err := json.Marshal(refs)
	if err != nil {
		return nil, nil, err
	}
	match := `(instr(lower(d.doc_name),lower(?2))>0 OR instr(lower(d.doc_label),lower(?2))>0 OR instr(lower(d.category),lower(?2))>0
		OR instr(lower(d.common_category),lower(?2))>0 OR d.doc_id=?2 OR d.session_id=?2)`
	query := "SELECT " + docFields + "," + projectField + ` FROM json_each(?1) ref JOIN catalog d ON d.dataset_id=json_extract(ref.value,'$.id') WHERE ` +
		visibleDocument + " AND " + match
	switch in.Filter {
	case "knowledge":
		query += " AND d.is_knowledge=1 AND d.kind<>'common'"
	case "common":
		query += " AND d.kind='common'"
	case "raw":
		query += " AND d.kind='raw_doc'"
	}
	items, err := readRows(ctx, db, query+" ORDER BY d.sort_ts_desc_key,d.dataset_id,d.doc_id LIMIT ?3",
		[]any{string(raw), in.Query, in.Limit}, func(row rowScanner) (catalogItem, error) { return scanCatalog(row) })
	if err != nil {
		return nil, nil, err
	}
	if err := backfillCatalogItemAgents(ctx, db, items); err != nil {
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
				JOIN conversation m INDEXED BY idx_capture_messages_archive
				  ON m.dataset_id=json_extract(ds.value,'$.raw')
				 AND m.session_id=x.session_id
				 AND m.agent_id=x.agent_id
				 AND m.user_id=x.user_id
				WHERE json_extract(ds.value,'$.id')=p.identity
				  AND m.record_kind='message'
				  AND m.archive_state IN ('available','legacy_missing')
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
		SELECT MIN(dataset_id) FROM conversation INDEXED BY idx_capture_messages_archive
		WHERE record_kind='message' AND archive_state IN ('available','legacy_missing')
		UNION ALL
		SELECT (
			SELECT MIN(m.dataset_id) FROM conversation m INDEXED BY idx_capture_messages_archive
			WHERE m.record_kind='message' AND m.archive_state IN ('available','legacy_missing')
			  AND m.dataset_id > raw_ds.dataset_id
		)
		FROM raw_ds WHERE raw_ds.dataset_id IS NOT NULL
	)
	SELECT dataset_id FROM raw_ds WHERE dataset_id IS NOT NULL`
	rows, err := db.QueryContext(ctx, q)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	type datasetSpelling struct {
		ID  string `json:"id"`
		Raw string `json:"raw"`
	}
	seen := make(map[datasetSpelling]bool)
	out := make([]datasetSpelling, 0, len(allowed))
	for rows.Next() {
		var rawID string
		if err := rows.Scan(&rawID); err != nil {
			return "", err
		}
		canon := domain.CatalogIdentityKey(rawID)
		if !allowed[canon] {
			continue
		}
		item := datasetSpelling{ID: canon, Raw: rawID}
		if !seen[item] {
			seen[item] = true
			out = append(out, item)
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(out) == 0 {
		return "[]", nil
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

func (s *Server) searchRecent(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	limit := parseLimit(r.URL.Query().Get("limit"), 20, 50)
	var items []catalogItem
	var sessions []rawItem
	err := snapshot(ctx, s.cfg.Store, func(tx *sql.Tx) error {
		refs, err := datasetRefs(ctx, tx)
		if err != nil {
			return err
		}
		q := r.URL.Query()
		project, dataset := q.Get("project_id"), q.Get("dataset_id")
		refs = slices.DeleteFunc(refs, func(ref datasetRef) bool {
			return project != "" && ref.ProjectID != project || dataset != "" && domain.CatalogIdentityKey(ref.ID) != domain.CatalogIdentityKey(dataset)
		})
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
	if err != nil {
		writeDomainError(w, err)
		return
	}
	applyCodexThreadNames(ctx, s.cfg.Store.DB(), sessions)
	writeJSON(w, 200, map[string]any{"recent_searches": s.searches.recent(limit), "recent_items": items, "generation": catalogGeneration, "knowledge_items": items, "session_items": sessions})
}

func (s *Server) graph(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ds := q.Get("dataset_id")
	ctx := r.Context()
	if id := q.Get("project_id"); id != "" {
		p, err := s.cfg.Store.GetProject(ctx, id)
		if err != nil && !errors.Is(err, domain.ErrNotFound) {
			writeDomainError(w, err)
			return
		}
		if err != nil || ds != "" && ds != p.DatasetID && (!p.CodeEnabled || ds != p.CodeDatasetID) {
			writeDomainError(w, domain.ErrForbidden)
			return
		}
		if ds == "" {
			ds = p.DatasetID
		}
	}
	if err := s.managedDataset(ctx, ds); err != nil {
		writeDomainError(w, err)
		return
	}
	payload, err := s.cfg.Engine.Graph(ctx, engine.GraphRequest{Scope: engine.Scope{DatasetID: ds}, Filter: q.Get("filter")})
	if err == nil && !payload.OK {
		err = engine.ErrUnavailable
	}
	if err != nil {
		writeEngineError(w, err)
		return
	}
	resp := map[string]any{
		"ok":         true,
		"dataset_id": ds,
		"nodes":      append([]engine.GraphNode{}, payload.Nodes...),
		"edges":      append([]engine.GraphEdge{}, payload.Edges...),
	}
	if len(payload.ColorMaps) > 0 {
		resp["color_maps"] = payload.ColorMaps
	}
	writeJSON(w, 200, resp)
}
