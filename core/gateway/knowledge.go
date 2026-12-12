package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

const catalogGeneration int64 = 1

type catalogItem struct {
	ProjectID      string `json:"project_id,omitempty"`
	DatasetID      string `json:"dataset_id"`
	DocID          string `json:"doc_id"`
	DocumentID     string `json:"document_id"`
	Kind           string `json:"kind"`
	MemoryKind     string `json:"memory_kind,omitempty"` // memories.kind: memory|direct|common
	// SourceEntryIDs are the raw archive entry ids (QA/tool evidence) the memory
	// was distilled from, so readers can anchor provenance to the exact entry.
	SourceEntryIDs []string `json:"source_entry_ids,omitempty"`
	Title          string `json:"title"`
	DocName        string `json:"doc_name"`
	DocLabel       string `json:"doc_label"`
	EffectiveDate  string `json:"effective_date"`
	Category       string `json:"category"`
	CommonCategory string `json:"common_category"`
	RecallCount    int    `json:"recall_count"`
	CreatedAt      string `json:"created_at"`
	UpdatedAt      string `json:"updated_at"`
	LessonType     string `json:"lesson_type"`
	StateKey       string `json:"state_key"`
	SessionID      string `json:"session_id"`
	AgentID        string `json:"agent_id,omitempty"`
	AgentKind      string `json:"agent_kind,omitempty"`
	ContentHash    string `json:"content_hash"`
	PipelineStatus string `json:"pipeline_status"`
}

const documentRecallCount = `d.recall_total`
const visibleDocument = `d.lifecycle_state IN ('active','stale')`
const knowledgeDocument = `d.kind IN ('memory','direct','common')`
const documentKind = `CASE d.kind WHEN 'memory' THEN 'knowledge' WHEN 'direct' THEN 'knowledge' WHEN 'file' THEN 'raw_doc' ELSE d.kind END`
const documentName = `coalesce(nullif(json_extract(d.meta_json,'$.doc_name'),''),d.title)`
const documentLabel = `coalesce(nullif(json_extract(d.meta_json,'$.doc_label'),''),d.title)`
const commonCategory = `coalesce(json_extract(d.meta_json,'$.common_category'),'')`
const knowledgeCategoryExpr = `CASE
  WHEN trim(d.category)<>'' THEN trim(d.category)
  WHEN d.kind='direct' AND trim(d.lesson_type)='' THEN '直接保存'
  WHEN trim(d.lesson_type)='state' THEN '项目状态'
  WHEN trim(d.lesson_type)='pitfall' THEN '踩坑经验'
  WHEN trim(d.lesson_type)='convention' THEN '项目约定'
  WHEN trim(d.lesson_type)='location' THEN '代码位置与关联'
  WHEN trim(d.lesson_type)='change' THEN '代码变更'
  WHEN trim(d.lesson_type)='constraint' THEN '约束条件'
  WHEN trim(d.lesson_type)='other' THEN '其他'
  ELSE trim(d.lesson_type)
END`
const documentDay = `-coalesce(CAST(replace(d.effective_date,'-','') AS INTEGER),0)`
const docFields = `d.dataset_id,d.id,` + documentKind + `,d.title,` + documentName + `,` + documentLabel + `,
  d.effective_date,` + knowledgeCategoryExpr + `,` + commonCategory + `,` + documentRecallCount + `,d.created_at,d.updated_at,
  d.lesson_type,d.state_key,d.session_id,d.content_hash,
  coalesce(json_extract(d.meta_json,'$.pipeline_status'),''),d.agent_id,d.kind,d.source_message_ids_json`

var lessonTypeCategoryLabels = map[string]string{
	"state":      "项目状态",
	"pitfall":    "踩坑经验",
	"convention": "项目约定",
	"location":   "代码位置与关联",
	"change":     "代码变更",
	"constraint": "约束条件",
	"other":      "其他",
}

func effectiveKnowledgeCategory(kind, category, lessonType string) string {
	if c := strings.TrimSpace(category); c != "" {
		return c
	}
	lt := strings.TrimSpace(lessonType)
	if kind == "direct" && lt == "" {
		return "直接保存"
	}
	if label := lessonTypeCategoryLabels[lt]; label != "" {
		return label
	}
	return lt
}

const projectField = `CASE WHEN json_extract(ref.value,'$.kind')='common' THEN '' ELSE json_extract(ref.value,'$.project') END`

const catalogDatasetSource = ` FROM json_each(?1) ref JOIN memories d ON d.dataset_id=json_extract(ref.value,'$.id') WHERE ` + visibleDocument

func scanCatalog(row rowScanner, tail ...any) (catalogItem, error) {
	var item catalogItem
	var sources string
	values := []any{&item.DatasetID, &item.DocID, &item.Kind, &item.Title, &item.DocName, &item.DocLabel,
		&item.EffectiveDate, &item.Category, &item.CommonCategory, &item.RecallCount, &item.CreatedAt, &item.UpdatedAt,
		&item.LessonType, &item.StateKey, &item.SessionID, &item.ContentHash, &item.PipelineStatus, &item.AgentID, &item.MemoryKind, &sources, &item.ProjectID}
	err := row.Scan(append(values, tail...)...)
	item.DocumentID = item.DocID
	if err == nil && sources != "" && json.Unmarshal([]byte(sources), &item.SourceEntryIDs) != nil {
		item.SourceEntryIDs = nil
	}
	if len(item.SourceEntryIDs) == 0 {
		item.SourceEntryIDs = nil
	}
	return item, err
}

func readCatalogItems(ctx context.Context, db sqlRead, query string, args []any) ([]catalogItem, error) {
	items, err := readRows(ctx, db, query, args, func(row rowScanner) (catalogItem, error) {
		return scanCatalog(row)
	})
	if err != nil {
		return nil, err
	}
	return items, backfillCatalogItemAgents(ctx, db, items)
}

func scanCatalogPage(row rowScanner) (pageRow[catalogItem], error) {
	var k pageKey
	item, err := scanCatalog(row, &k.first, &k.second, &k.dataset, &k.id)
	return pageRow[catalogItem]{item, k}, err
}

type knowledgeOptions struct {
	project, kind, sort, category string
}

func (s *Server) knowledgePage(w http.ResponseWriter, r *http.Request, kind string) {
	q := r.URL.Query()
	in := knowledgeOptions{project: projectParam(r, q), kind: kind, sort: q.Get("sort"), category: q.Get("category")}
	if in.sort == "" {
		in.sort = "date"
	}
	switch kind {
	case "common":
		in.project, in.sort, in.category = "", "date", q.Get("common_category")
		if in.category == "all" {
			in.category = ""
		}
		if in.category != "" && !validCommonCategory(in.category) {
			writeDomainError(w, domain.ErrInvalidArgument)
			return
		}
	}
	if in.sort != "date" && in.sort != "recall" {
		writeDomainError(w, domain.ErrInvalidArgument)
		return
	}
	ctx := r.Context()
	var result map[string]any
	err := snapshot(ctx, s.store, func(tx *sql.Tx) error {
		refs, err := datasetRefs(ctx, tx)
		if err != nil {
			return err
		}
		refs = slices.DeleteFunc(refs, func(ref datasetRef) bool {
			if in.kind == "common" {
				return ref.Kind != "common"
			}
			return ref.Kind != "project" || in.project != "" && ref.ProjectID != in.project
		})
		if len(refs) == 0 && (in.project != "" || kind == "common") {
			return domain.ErrNotFound
		}
		result, err = s.queryKnowledge(ctx, tx, r, in, refs)
		return err
	})
	writeStoreResult(w, http.StatusOK, result, err)
}

func (s *Server) queryKnowledge(ctx context.Context, db sqlRead, r *http.Request, in knowledgeOptions, refs []datasetRef) (map[string]any, error) {
	raw, err := json.Marshal(refs)
	if err != nil {
		return nil, err
	}
	from := catalogDatasetSource + " AND " + knowledgeDocument
	args := []any{string(raw)}
	category := knowledgeCategoryExpr
	first, second := documentDay, "d.sort_ts_desc_key"
	if in.kind == "common" {
		from += " AND d.kind='common'"
		category, first, second = commonCategory, "d.sort_ts_desc_key", "0"
	} else {
		from += " AND d.kind<>'common'"
	}
	if in.sort == "recall" {
		first, second = "-("+documentRecallCount+")", documentDay
	}
	type count struct {
		category string
		count    int
	}
	groups, err := readRows(ctx, db, "SELECT "+category+",COUNT(*)"+from+" GROUP BY 1", args, func(row rowScanner) (count, error) {
		var group count
		err := row.Scan(&group.category, &group.count)
		return group, err
	})
	if err != nil {
		return nil, err
	}
	counts := map[string]int{}
	if in.kind == "common" {
		counts["preference"], counts["experience"] = 0, 0
	}
	for _, g := range groups {
		counts[g.category] = g.count
	}
	if in.kind != "common" {
		if mapped := lessonTypeCategoryLabels[strings.TrimSpace(in.category)]; mapped != "" && counts[in.category] == 0 {
			in.category = mapped
		}
	}
	total := 0
	for cat, n := range counts {
		if in.category == "" || cat == in.category {
			total += n
		}
	}
	if in.category != "" {
		from += " AND (" + category + ")=?"
		args = append(args, in.category)
	}
	binding := cursorBinding{Endpoint: r.URL.Path, Dataset: digest(raw), Sort: in.sort,
		Filter: tupleDigest(in.kind, in.category, "", "", "")}
	opts, err := newPageOptions(r.URL.Query(), binding)
	if err != nil {
		return nil, err
	}
	query := "SELECT " + docFields + "," + projectField + "," + first + " AS k1," + second + " AS k2,d.dataset_id AS k3,d.id AS k4" + from
	result, err := page(ctx, db, s.cursors, opts, query, args, scanCatalogPage)
	if err != nil {
		return nil, err
	}
	if err := backfillCatalogItemAgents(ctx, db, result.Items); err != nil {
		return nil, err
	}
	var version string
	dataset := ""
	if len(refs) == 1 {
		dataset = refs[0].ID
		err := db.QueryRowContext(ctx, `SELECT catalog_version FROM projects WHERE dataset_id=?`, dataset).Scan(&version)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	// The display order follows the source day. A newly saved memory can belong
	// to an older day, so expose its identity independently of page position.
	var latest map[string]string
	if in.project != "" && in.kind == "knowledge" && opts.cursor == "" && total > 0 {
		var id, changedAt, hash string
		err := db.QueryRowContext(ctx, "SELECT d.id,COALESCE(NULLIF(d.updated_at,''),d.created_at),d.content_hash"+
			from+" ORDER BY d.sort_ts_desc_key,d.id DESC LIMIT 1", args...).Scan(&id, &changedAt, &hash)
		if err != nil {
			return nil, err
		}
		latest = map[string]string{"doc_id": id, "changed_at": changedAt, "content_hash": hash}
	}
	return map[string]any{"latest_change": latest, "generation": catalogGeneration, "common_category": in.category, "project_id": in.project, "dataset_id": dataset, "sort": in.sort, "day": "",
		"items": result.Items, "next_cursor": result.NextCursor, "prev_cursor": result.PrevCursor,
		"has_more": result.HasMore, "has_prev": result.HasPrev, "total_filtered": total, "total_count": total,
		"category_counts": counts, "catalog_version": version}, nil
}

const maxDocumentBody = 1 << 20

func (s *Server) loadDocument(ctx context.Context, ds, doc string) (catalogItem, string, string, error) {
	item, err := scanCatalog(s.store.Reader().QueryRowContext(ctx, `SELECT `+docFields+`,p.id
		FROM memories d JOIN projects p ON d.dataset_id=p.dataset_id
		WHERE d.dataset_id=? AND d.id=? AND `+visibleDocument+` AND p.status='active'`, ds, doc))
	missing := errors.Is(err, sql.ErrNoRows)
	if err != nil && !missing {
		return item, "", "", err
	}
	if !missing {
		items := []catalogItem{item}
		if err := backfillCatalogItemAgents(ctx, s.store.Reader(), items); err != nil {
			return item, "", "", err
		}
		item = items[0]
	}
	mime := "text/plain"
	var content string
	var record engine.Item
	record, err = s.cfg.Engine.GetItem(ctx, engine.Scope{DatasetID: ds}, doc)
	if err == nil && (record.DatasetID != "" && record.DatasetID != ds || record.ID != "" && record.ID != doc) {
		return item, "", "", engine.ErrForbidden
	}
	if missing {
		item = catalogItem{DatasetID: ds, DocID: doc, DocumentID: doc, Kind: record.Kind, Title: record.Label,
			DocLabel: record.Label, DocName: record.Name, CreatedAt: record.CreatedAt, UpdatedAt: record.UpdatedAt, ContentHash: record.ContentHash}
		if item.Title == "" {
			item.Title = record.Name
		}
	}
	content = record.Content
	if record.MimeType != "" {
		mime = record.MimeType
	}
	if err == nil && len(content) > maxDocumentBody {
		err = engine.ErrContentTooLarge
	}
	return item, content, mime, err
}

func (s *Server) serveDocument(w http.ResponseWriter, r *http.Request, ds, doc string) {
	item, content, mime, err := s.loadDocument(r.Context(), ds, doc)
	if writeEngineError(w, err) {
		return
	}
	if strings.HasSuffix(r.Pattern, "/body") {
		writeJSON(w, 200, map[string]any{"dataset_id": ds, "document_id": doc, "content": content, "mime_type": mime,
			"id": doc, "body": content, "content_hash": item.ContentHash, "bytes_total": len(content), "truncated": false})
		return
	}
	writeJSON(w, 200, struct {
		catalogItem
		Content  string `json:"content"`
		MimeType string `json:"mime_type"`
		ID       string `json:"id"`
		Dataset  string `json:"datasetId"`
		Name     string `json:"name"`
		Label    string `json:"label"`
		Created  string `json:"createdAt"`
		Updated  string `json:"updatedAt"`
		Hash     string `json:"contentHash"`
	}{item, content, mime, doc, ds, item.DocName, item.DocLabel, item.CreatedAt, item.UpdatedAt, item.ContentHash})
}

func (s *Server) document(w http.ResponseWriter, r *http.Request) {
	ds, doc := r.PathValue("ds"), r.PathValue("doc")
	if writeDomainError(w, s.managedDataset(r.Context(), ds)) {
		return
	}
	s.serveDocument(w, r, ds, doc)
}

func (s *Server) projectForKnowledgeDataset(ctx context.Context, ds string) (projectID, datasetID string, err error) {
	if ds == "" {
		return "", "", domain.ErrForbidden
	}
	err = s.store.Reader().QueryRowContext(ctx, `SELECT id,dataset_id FROM projects
		WHERE status='active' AND is_protected=0 AND kind='project'
		AND memlane_catalog_identity(dataset_id)=memlane_catalog_identity(?)`, ds).Scan(&projectID, &datasetID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", domain.ErrForbidden
	}
	return projectID, datasetID, err
}

func (s *Server) requireProjectKnowledgeDocument(ctx context.Context, ds, doc string) error {
	if doc == "" {
		return domain.ErrInvalidArgument
	}
	var id string
	err := s.store.Reader().QueryRowContext(ctx, `SELECT id FROM memories
		WHERE dataset_id=? AND id=? AND kind IN ('memory','direct')
		AND lifecycle_state IN ('active','stale')`, ds, doc).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ErrNotFound
	}
	return err
}

func (s *Server) retireKnowledgeRecord(ctx context.Context, ds, doc string) error {
	// Native DeleteItem already retires the memory and removes its search index.
	return s.store.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE memories SET lifecycle_state='deleted',updated_at=?
			WHERE dataset_id=? AND id=? AND kind IN ('memory','direct') AND lifecycle_state IN ('active','stale')
			AND json_extract(meta_json,'$.catalog_only')=1`, domain.NowUTCMicro(), ds, doc)
		return err
	})
}

func (s *Server) deleteKnowledge(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ds, doc := r.PathValue("ds"), r.PathValue("doc")
	projectID, datasetID, err := s.projectForKnowledgeDataset(ctx, ds)
	if writeDomainError(w, err) {
		return
	}
	if writeDomainError(w, s.requireProjectKnowledgeDocument(ctx, datasetID, doc)) {
		return
	}
	if err := s.cfg.Engine.DeleteItem(ctx, engine.Scope{DatasetID: datasetID}, doc); err != nil && !errors.Is(err, engine.ErrNotFound) {
		writeEngineError(w, err)
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if !writeDomainError(w, s.retireKnowledgeRecord(cleanupCtx, datasetID, doc)) {
		s.PublishEvent("memory_updated", projectID, datasetID)
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) knowledge(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Has("recall_agent_id") || r.URL.Query().Has("recall_event_id") {
		s.recalledKnowledge(w, r)
		return
	}
	s.knowledgePage(w, r, "knowledge")
}

func (s *Server) recalledKnowledge(w http.ResponseWriter, r *http.Request) {
	ctx, params := r.Context(), r.URL.Query()
	agent, event := params.Get("recall_agent_id"), params.Get("recall_event_id")
	if agent == "" || event == "" {
		writeDomainError(w, domain.ErrInvalidArgument)
		return
	}
	project := r.PathValue("id")
	limit := parseLimit(params.Get("limit"), 30, 100)
	identity, _ := json.Marshal([2]string{agent, event})
	binding := cursorBinding{Endpoint: "v30-recalled-knowledge", Dataset: project, Filter: string(identity)}
	var date, doc string
	var sortKey int64
	if token := params.Get("cursor"); token != "" {
		parts, err := s.cursors.decode(binding, token, 3)
		if writeDomainError(w, err) {
			return
		}
		date, doc = parts[0], parts[2]
		sortKey, err = strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			writeDomainError(w, domain.ErrInvalidArgument)
			return
		}
	}
	type result struct {
		item catalogItem
		key  int64
	}
	const base = `WITH hits AS MATERIALIZED (SELECT DISTINCT memlane_catalog_identity(json_extract(h.value,'$.dataset_id')) ds,
		memlane_catalog_identity(json_extract(h.value,'$.document_id')) doc
		FROM ops_records o,json_each(o.payload_json,'$.hits') h
		WHERE o.kind='recall_event' AND o.subject_id=?1 AND o.ref_id=?2), docs AS (
		SELECT p.id project_id,m.dataset_id,m.id,m.title,m.effective_date,m.sort_ts_desc_key,m.recall_total
		FROM memories m JOIN projects p ON p.dataset_id=m.dataset_id JOIN hits
			ON hits.ds=memlane_catalog_identity(m.dataset_id) AND hits.doc=memlane_catalog_identity(m.id)
		WHERE p.kind='project' AND p.status='active' AND (?3='' OR p.id=?3)
		AND m.kind IN ('memory','direct') AND m.lifecycle_state IN ('active','stale')
	)`
	var total int
	var rows []result
	err := snapshot(ctx, s.store, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, base+` SELECT count(*) FROM docs`, agent, event, project).Scan(&total); err != nil {
			return err
		}
		var err error
		rows, err = readRows(ctx, tx, base+` SELECT project_id,dataset_id,id,title,effective_date,sort_ts_desc_key,recall_total
			FROM docs WHERE ?4='' OR effective_date<?5 OR (effective_date=?5 AND (sort_ts_desc_key,id)>(?6,?4))
			ORDER BY effective_date DESC,sort_ts_desc_key,id LIMIT ?7`, []any{agent, event, project, doc, date, sortKey, limit + 1},
			func(row rowScanner) (p result, err error) {
				i := &p.item
				err = row.Scan(&i.ProjectID, &i.DatasetID, &i.DocID, &i.Title, &i.EffectiveDate, &p.key, &i.RecallCount)
				i.DocumentID, i.DocName, i.DocLabel, i.Kind = i.DocID, i.Title, i.Title, "knowledge"
				return
			})
		return err
	})
	if writeDomainError(w, err) {
		return
	}
	rows, more := pageWindow(rows, limit)
	out := struct {
		pageResult[catalogItem]
		TotalFiltered int `json:"total_filtered"`
	}{pageResult[catalogItem]{Items: make([]catalogItem, 0, len(rows)), HasMore: more}, total}
	for _, row := range rows {
		out.Items = append(out.Items, row.item)
	}
	if out.HasMore {
		last := rows[limit-1]
		out.NextCursor = s.cursors.encode(binding, []string{last.item.EffectiveDate, strconv.FormatInt(last.key, 10), last.item.DocID})
	}
	writeJSON(w, 200, out)
}

func catalogItemFromMemory(project string, row domain.UnifiedMemoryPageRow) catalogItem {
	kind := "knowledge"
	if row.Kind == "common" {
		kind = "common"
	}
	var sources []string
	if row.SourceMessageIDsJSON != "" && json.Unmarshal([]byte(row.SourceMessageIDsJSON), &sources) != nil {
		sources = nil
	}
	if len(sources) == 0 {
		sources = nil
	}
	return catalogItem{ProjectID: project, DatasetID: row.DatasetID, DocID: row.ID, DocumentID: row.ID,
		Title: row.Title, DocName: firstNonEmptyString(row.DocName, row.Title), DocLabel: firstNonEmptyString(row.DocLabel, row.Title),
		Kind: kind, MemoryKind: row.Kind, SourceEntryIDs: sources, EffectiveDate: row.EffectiveDate, RecallCount: row.RecallTotal,
		Category: effectiveKnowledgeCategory(row.Kind, row.Category, row.LessonType), CommonCategory: row.CommonCategory,
		ContentHash: row.ContentHash, SessionID: row.SessionID, AgentID: row.AgentID, AgentKind: row.AgentKind, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
		LessonType: row.LessonType, StateKey: row.StateKey}
}

func validCommonCategory(category string) bool {
	return category == "preference" || category == "experience"
}

func (s *Server) commonList(w http.ResponseWriter, r *http.Request) {
	s.knowledgePage(w, r, "common")
}

func (s *Server) commonConfig(ctx context.Context) (domain.CommonConfig, error) {
	c, err := s.store.GetCommonConfig(ctx)
	if err == nil && c.DatasetID == "" {
		err = domain.ErrNotFound
	}
	return c, err
}

func (s *Server) listForgotten(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, err := s.store.GetProject(ctx, r.PathValue("id"))
	if writeDomainError(w, err) {
		return
	}
	query := r.URL.Query()
	binding := cursorBinding{Endpoint: "forgotten", Dataset: p.DatasetID, Sort: "updated"}
	var cursor *domain.ForgottenCursor
	if encoded := query.Get("cursor"); encoded != "" {
		values, err := s.cursors.decode(binding, encoded, 2)
		if err != nil {
			writeDomainError(w, domain.ErrInvalidArgument)
			return
		}
		sortKey, err := strconv.ParseInt(values[0], 10, 64)
		if err != nil || values[1] == "" {
			writeDomainError(w, domain.ErrInvalidArgument)
			return
		}
		cursor = &domain.ForgottenCursor{SortKey: sortKey, ID: values[1]}
	}
	limit := parseLimit(query.Get("limit"), 30, 100)
	items, err := s.store.ListForgottenMemories(ctx, p.DatasetID, limit+1, cursor)
	if writeDomainError(w, err) {
		return
	}
	next := ""
	if len(items) > limit {
		items = items[:limit]
		last := items[limit-1]
		next = s.cursors.encode(binding, []string{strconv.FormatInt(last.SortKey, 10), last.ID})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "next_cursor": next})
}

func (s *Server) getForgotten(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, err := s.store.GetProject(ctx, r.PathValue("id"))
	if writeDomainError(w, err) {
		return
	}
	if writeDomainError(w, s.managedDataset(ctx, p.DatasetID)) {
		return
	}
	memoryID := strings.TrimSpace(r.PathValue("memory_id"))
	if memoryID == "" {
		writeDomainError(w, domain.ErrInvalidArgument)
		return
	}
	detail, err := s.store.GetForgottenMemory(ctx, p.DatasetID, memoryID)
	if writeDomainError(w, err) {
		return
	}
	if len(detail.Content) > maxDocumentBody {
		writeEngineError(w, engine.ErrContentTooLarge)
		return
	}
	if len(detail.SupersededByContent) > maxDocumentBody {
		detail.SupersededByContent = ""
	}
	writeJSON(w, http.StatusOK, detail)
}

func (s *Server) restoreForgotten(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, err := s.store.GetProject(ctx, r.PathValue("id"))
	if writeDomainError(w, err) {
		return
	}
	index, ok := s.cfg.Engine.(interface {
		SyncForgottenIndex(context.Context, *sql.Tx, string, string, []string) error
	})
	if !ok {
		writeEngineError(w, engine.ErrUnsupportedCapability)
		return
	}
	id := r.PathValue("memory_id")
	err = s.store.RestoreForgottenMemory(ctx, p.DatasetID, id, index.SyncForgottenIndex)
	if writeDomainError(w, err) {
		return
	}
	s.PublishEvent("forgotten_updated", p.ID, p.DatasetID)
	s.PublishEvent("memory_updated", p.ID, p.DatasetID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "memory_id": id})
}
