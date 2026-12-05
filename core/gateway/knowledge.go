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
	location       string
}

const documentRecallCount = `d.recall_total`
const visibleDocument = `d.lifecycle_state IN ('active','stale')`
const knowledgeDocument = `d.kind IN ('memory','direct','common')`
const documentKind = `CASE d.kind WHEN 'memory' THEN 'knowledge' WHEN 'direct' THEN 'knowledge' WHEN 'file' THEN 'raw_doc' ELSE d.kind END`
const documentName = `coalesce(nullif(json_extract(d.meta_json,'$.doc_name'),''),d.title)`
const documentLabel = `coalesce(nullif(json_extract(d.meta_json,'$.doc_label'),''),d.title)`
const commonCategory = `coalesce(json_extract(d.meta_json,'$.common_category'),'')`
const documentDay = `-coalesce(CAST(replace(d.effective_date,'-','') AS INTEGER),0)`
const docFields = `d.dataset_id,d.id,` + documentKind + `,d.title,` + documentName + `,` + documentLabel + `,
  d.effective_date,d.category,` + commonCategory + `,` + documentRecallCount + `,d.created_at,d.updated_at,
  d.lesson_type,d.state_key,d.session_id,d.content_hash,coalesce(json_extract(d.meta_json,'$.raw_data_location'),''),
  coalesce(json_extract(d.meta_json,'$.pipeline_status'),''),d.agent_id`

const projectField = `CASE WHEN json_extract(ref.value,'$.kind')='common' THEN '' ELSE json_extract(ref.value,'$.project') END`

func scanCatalog(row rowScanner, tail ...any) (catalogItem, error) {
	var item catalogItem
	values := []any{&item.DatasetID, &item.DocID, &item.Kind, &item.Title, &item.DocName, &item.DocLabel,
		&item.EffectiveDate, &item.Category, &item.CommonCategory, &item.RecallCount, &item.CreatedAt, &item.UpdatedAt,
		&item.LessonType, &item.StateKey, &item.SessionID, &item.ContentHash, &item.location, &item.PipelineStatus, &item.AgentID, &item.ProjectID}
	err := row.Scan(append(values, tail...)...)
	item.DocumentID = item.DocID
	return item, err
}

func scanCatalogPage(row rowScanner) (pageRow[catalogItem], error) {
	var k pageKey
	item, err := scanCatalog(row, &k.first, &k.second, &k.dataset, &k.id)
	return pageRow[catalogItem]{item, k}, err
}

type knowledgeOptions struct {
	project, kind, sort, category, day, agent, event string
}

func (s *Server) knowledgePage(w http.ResponseWriter, r *http.Request, kind, day string) {
	q := r.URL.Query()
	in := knowledgeOptions{project: r.PathValue("id"), kind: kind, sort: q.Get("sort"), category: q.Get("category"),
		day: day, agent: q.Get("recall_agent_id"), event: q.Get("recall_event_id")}
	if in.project == "" {
		in.project = q.Get("project_id")
	}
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
	if in.sort != "date" && in.sort != "recall" || (in.agent == "") != (in.event == "") {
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
			if in.day != "" {
				return ref.Kind == "code"
			}
			return ref.Kind != "project" || in.project != "" && ref.ProjectID != in.project
		})
		if len(refs) == 0 && (in.project != "" || kind == "common") {
			return domain.ErrNotFound
		}
		result, err = s.queryKnowledge(ctx, tx, r, in, refs)
		return err
	})
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, 200, result)
}

func (s *Server) queryKnowledge(ctx context.Context, db sqlRead, r *http.Request, in knowledgeOptions, refs []datasetRef) (map[string]any, error) {
	raw, err := json.Marshal(refs)
	if err != nil {
		return nil, err
	}
	from := ` FROM json_each(?) ref JOIN memories d ON d.dataset_id=json_extract(ref.value,'$.id') WHERE ` +
		visibleDocument + " AND " + knowledgeDocument
	args := []any{string(raw)}
	category := "d.category"
	first, second := documentDay, "d.sort_ts_desc_key"
	if in.kind == "common" {
		from += " AND d.kind='common'"
		category, first, second = commonCategory, "d.sort_ts_desc_key", "0"
	} else if in.day == "" {
		from += " AND d.kind<>'common'"
	}
	if in.sort == "recall" {
		first, second = "-("+documentRecallCount+")", documentDay
	}
	if in.day != "" {
		from += " AND d.effective_date=?"
		args = append(args, in.day)
	}
	if in.agent != "" {
		from += ` AND EXISTS(SELECT 1 FROM recall_hits h WHERE h.agent_id=? AND h.event_id=? AND memlane_catalog_identity(h.dataset_id)=memlane_catalog_identity(d.dataset_id) AND memlane_catalog_identity(h.document_id)=memlane_catalog_identity(d.id))`
		args = append(args, in.agent, in.event)
	}
	type count struct {
		category string
		count    int
	}
	groups, err := readRows(ctx, db, "SELECT "+category+",COUNT(*)"+from+" GROUP BY "+category, args, func(row rowScanner) (count, error) {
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
	total := 0
	for _, g := range groups {
		counts[g.category] = g.count
		if in.category == "" || g.category == in.category {
			total += g.count
		}
	}
	if in.category != "" {
		from += " AND " + category + "=?"
		args = append(args, in.category)
	}
	binding := cursorBinding{Endpoint: r.URL.Path, Dataset: digest(raw), Sort: in.sort,
		Filter: tupleDigest(in.kind, in.category, in.day, in.agent, in.event)}
	opts, err := newPageOptions(r, binding)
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
	if in.project != "" && in.kind == "knowledge" && in.day == "" && opts.cursor == "" && total > 0 {
		var id, changedAt, hash string
		err := db.QueryRowContext(ctx, "SELECT d.id,COALESCE(NULLIF(d.updated_at,''),d.created_at),d.content_hash"+
			from+" ORDER BY d.sort_ts_desc_key,d.id DESC LIMIT 1", args...).Scan(&id, &changedAt, &hash)
		if err != nil {
			return nil, err
		}
		latest = map[string]string{"doc_id": id, "changed_at": changedAt, "content_hash": hash}
	}
	return map[string]any{"latest_change": latest, "generation": catalogGeneration, "common_category": in.category, "project_id": in.project, "dataset_id": dataset, "sort": in.sort, "day": in.day,
		"items": result.Items, "next_cursor": result.NextCursor, "prev_cursor": result.PrevCursor,
		"has_more": result.HasMore, "has_prev": result.HasPrev, "total_filtered": total, "total_count": total,
		"category_counts": counts, "catalog_version": version}, nil
}

const maxDocumentBody = 1 << 20

func (s *Server) loadDocument(ctx context.Context, ds, doc string) (catalogItem, string, string, error) {
	item := catalogItem{DatasetID: ds, DocID: doc, DocumentID: doc}
	err := s.store.Reader().QueryRowContext(ctx, `SELECT p.id,m.kind,m.title,coalesce(json_extract(m.meta_json,'$.doc_name'),''),
		coalesce(nullif(json_extract(m.meta_json,'$.doc_label'),''),m.title),m.created_at,m.updated_at,m.content_hash,m.session_id,m.agent_id,
		coalesce(a.kind,''),coalesce(json_extract(m.meta_json,'$.raw_data_location'),'')
		FROM memories m JOIN projects p ON m.dataset_id=p.dataset_id LEFT JOIN agents a ON a.id=m.agent_id
		WHERE m.dataset_id=? AND m.id=? AND m.lifecycle_state IN ('active','stale') AND p.status='active'`, ds, doc).
		Scan(&item.ProjectID, &item.Kind, &item.Title, &item.DocName, &item.DocLabel, &item.CreatedAt, &item.UpdatedAt, &item.ContentHash,
			&item.SessionID, &item.AgentID, &item.AgentKind, &item.location)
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
	if err != nil {
		writeEngineError(w, err)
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
	if err := s.managedDataset(r.Context(), ds); err != nil {
		writeDomainError(w, err)
		return
	}
	s.serveDocument(w, r, ds, doc)
}

type pageOptions struct {
	binding        cursorBinding
	cursor, anchor string
	previous       bool
	limit          int
}

func newPageOptions(r *http.Request, binding cursorBinding) (pageOptions, error) {
	q := r.URL.Query()
	direction := q.Get("direction")
	if direction != "" && direction != "next" && direction != "prev" {
		return pageOptions{}, domain.ErrInvalidArgument
	}
	p := pageOptions{binding: binding, cursor: q.Get("cursor"), anchor: q.Get("anchor_doc_id"),
		previous: direction == "prev", limit: parseLimit(q.Get("limit"), 30, 50)}
	if p.anchor != "" && p.cursor != "" {
		return p, domain.ErrInvalidArgument
	}
	return p, nil
}

type pageKey struct {
	first, second int64
	dataset, id   string
}

const keyColumns = "k1,k2,k3,k4"

func (k pageKey) args() []any { return []any{k.first, k.second, k.dataset, k.id} }

func (k pageKey) strings() []string {
	return []string{strconv.FormatInt(k.first, 10), strconv.FormatInt(k.second, 10), k.dataset, k.id}
}
func (k *pageKey) scan(row rowScanner) error { return row.Scan(&k.first, &k.second, &k.dataset, &k.id) }

type pageRow[T any] struct {
	item T
	key  pageKey
}
type pageResult[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"next_cursor"`
	PrevCursor string `json:"prev_cursor"`
	HasMore    bool   `json:"has_more"`
	HasPrev    bool   `json:"has_prev"`
}

func page[T any](ctx context.Context, db sqlRead, codec cursorCodec, options pageOptions,
	source string, args []any, scan func(rowScanner) (pageRow[T], error)) (pageResult[T], error) {
	out := pageResult[T]{Items: []T{}}
	var boundary pageKey
	op := ""
	switch {
	case options.cursor != "":
		values, err := codec.decode(options.binding, options.cursor, 4)
		if err != nil {
			return out, err
		}
		first, e1 := strconv.ParseInt(values[0], 10, 64)
		second, e2 := strconv.ParseInt(values[1], 10, 64)
		if errors.Join(e1, e2) != nil {
			return out, domain.ErrInvalidArgument
		}
		boundary = pageKey{first, second, values[2], values[3]}
		op = ">"
		if options.previous {
			op = "<"
		}
	case options.anchor != "":
		err := boundary.scan(db.QueryRowContext(ctx, "SELECT "+keyColumns+" FROM ("+source+") WHERE k4=? ORDER BY "+keyColumns+" LIMIT 1",
			append(slices.Clone(args), options.anchor)...))
		if err != nil {
			return out, err
		}
		op = ">="
		if options.previous {
			op = "<="
		}
	}
	query := "SELECT * FROM (" + source + ")"
	pageArgs := slices.Clone(args)
	if op != "" {
		query += " WHERE (" + keyColumns + ") " + op + " (?,?,?,?)"
		pageArgs = append(pageArgs, boundary.args()...)
	}
	order := keyColumns
	if options.previous {
		order = "k1 DESC,k2 DESC,k3 DESC,k4 DESC"
	}
	rows, err := readRows(ctx, db, query+" ORDER BY "+order+" LIMIT ?", append(pageArgs, options.limit+1), scan)
	if err != nil || len(rows) == 0 {
		return out, err
	}
	more := len(rows) > options.limit
	rows = rows[:min(len(rows), options.limit)]
	if options.previous {
		slices.Reverse(rows)
	}
	first, last := rows[0].key, rows[len(rows)-1].key
	out.HasMore = more
	if options.previous {
		out.HasPrev, out.HasMore = more, false
	}
	if op != "" || options.previous {
		probe, cmp, dst := first, "<", &out.HasPrev
		if options.previous {
			probe, cmp, dst = last, ">", &out.HasMore
		}
		err = db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM ("+source+") WHERE ("+keyColumns+") "+cmp+" (?,?,?,?))",
			append(slices.Clone(args), probe.args()...)...).Scan(dst)
		if err != nil {
			return out, err
		}
	}
	if out.HasMore {
		out.NextCursor = codec.encode(options.binding, last.strings())
	}
	if out.HasPrev {
		out.PrevCursor = codec.encode(options.binding, first.strings())
	}
	for _, row := range rows {
		out.Items = append(out.Items, row.item)
	}
	return out, nil
}

func (s *Server) knowledge(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Has("recall_agent_id") || r.URL.Query().Has("recall_event_id") {
		s.recalledKnowledge(w, r)
		return
	}
	s.knowledgePage(w, r, "knowledge", "")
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
		if err != nil {
			writeDomainError(w, err)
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
	err := snapshotDB(ctx, s.store.Reader(), func(tx *sql.Tx) error {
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
	if err != nil {
		writeDomainError(w, err)
		return
	}
	out := struct {
		pageResult[catalogItem]
		TotalFiltered int `json:"total_filtered"`
	}{pageResult[catalogItem]{Items: make([]catalogItem, 0, min(limit, len(rows))), HasMore: len(rows) > limit}, total}
	for _, row := range rows[:min(limit, len(rows))] {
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
	return catalogItem{ProjectID: project, DatasetID: row.DatasetID, DocID: row.ID, DocumentID: row.ID,
		Title: row.Title, DocName: firstNonEmptyString(row.DocName, row.Title), DocLabel: firstNonEmptyString(row.DocLabel, row.Title),
		Kind: kind, EffectiveDate: row.EffectiveDate, RecallCount: row.RecallTotal, Category: row.Category, CommonCategory: row.CommonCategory,
		ContentHash: row.ContentHash, SessionID: row.SessionID, AgentID: row.AgentID, AgentKind: row.AgentKind, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
		LessonType: row.LessonType, StateKey: row.StateKey}
}
