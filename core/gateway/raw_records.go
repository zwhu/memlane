package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"iter"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

type rawItem struct {
	HostNamed       bool      `json:"host_named,omitempty"`
	AuxiliaryKind   string    `json:"auxiliary_kind,omitempty"`
	Archived        bool      `json:"archive_backed,omitempty"`
	DatasetID       string    `json:"dataset_id"`
	ProjectID       string    `json:"project_id,omitempty"`
	Kind            string    `json:"kind"`
	DocID           string    `json:"doc_id,omitempty"`
	DocumentID      string    `json:"document_id,omitempty"`
	SessionID       string    `json:"session_id,omitempty"`
	UserID          string    `json:"user_id,omitempty"`
	AgentID         string    `json:"agent_id,omitempty"`
	AgentKind       string    `json:"agent_kind,omitempty"`
	Title           string    `json:"title"`
	Label           string    `json:"label,omitempty"`
	MsgCount        int       `json:"msg_count"`
	ToolCalls       int       `json:"tool_calls"`
	IsSubagent      bool      `json:"is_subagent,omitempty"`
	DocName         string    `json:"doc_name,omitempty"`
	DocLabel        string    `json:"doc_label,omitempty"`
	Status          string    `json:"status,omitempty"`
	StartedAt       string    `json:"started_at,omitempty"`
	LastActivityAt  string    `json:"last_activity_at,omitempty"`
	ParentSessionID string    `json:"parent_session_id,omitempty"`
	RootSessionID   string    `json:"root_session_id,omitempty"`
	SubagentRole    string    `json:"subagent_role,omitempty"`
	NestingDepth    int       `json:"nesting_depth,omitempty"`
	IsTopLevel      bool      `json:"is_top_level"`
	ChildCount      int       `json:"child_count"`
	ChildrenPreview []rawItem `json:"children_preview,omitempty"`
	ChildrenHasMore bool      `json:"children_has_more"`
	EffectiveDate   string    `json:"effective_date,omitempty"`
	CreatedAt       string    `json:"created_at,omitempty"`
	UpdatedAt       string    `json:"updated_at,omitempty"`
}

const rawSessionColumns = `x.dataset_id,project_id,'session','','',x.session_id,x.user_id,x.agent_id,COALESCE(NULLIF(x.archive_title,''),x.session_id),'','',
	x.status,x.started_at,x.last_activity_at,x.parent_session_id,x.root_session_id,x.subagent_role,x.nesting_depth,x.is_top_level,
	x.child_count,'','','',x.msg_count,x.tool_calls,x.archived,x.archive_title,x.auxiliary_kind,
	x.sort_ts_desc_key AS k1,0 AS k2,json_array(x.dataset_id,x.user_id,x.agent_id) AS k3,x.session_id AS k4`

func (s *Server) rawSessions() string {
	return "SELECT " + rawSessionColumns + " FROM " + s.store.RawSessionDirectory() + " x"
}

const rawDocuments = `SELECT x.dataset_id,project_id,'document',x.id,x.id,x.session_id,'',x.agent_id,
	coalesce(nullif(json_extract(x.meta_json,'$.doc_label'),''),x.title),
	coalesce(json_extract(x.meta_json,'$.doc_name'),''),coalesce(json_extract(x.meta_json,'$.doc_label'),''),
	coalesce(json_extract(x.meta_json,'$.pipeline_status'),''),'','','','','',0,0,0,
	x.effective_date,x.created_at,x.updated_at,0,0,0,'','',x.sort_ts_desc_key AS k1,1 AS k2,json_array(x.dataset_id) AS k3,x.id AS k4
	FROM memories x`

func scanRaw(row rowScanner) (pageRow[rawItem], error) {
	return scanRawWithPrefix(row)
}

func scanRawWithPrefix(row rowScanner, prefix ...any) (pageRow[rawItem], error) {
	var i rawItem
	var k pageKey
	err := row.Scan(append(prefix, &i.DatasetID, &i.ProjectID, &i.Kind, &i.DocID, &i.DocumentID, &i.SessionID, &i.UserID, &i.AgentID,
		&i.Title, &i.DocName, &i.DocLabel, &i.Status, &i.StartedAt, &i.LastActivityAt, &i.ParentSessionID, &i.RootSessionID,
		&i.SubagentRole, &i.NestingDepth, &i.IsTopLevel, &i.ChildCount, &i.EffectiveDate, &i.CreatedAt, &i.UpdatedAt, &i.MsgCount, &i.ToolCalls, &i.Archived, &i.Label, &i.AuxiliaryKind,
		&k.first, &k.second, &k.dataset, &k.id)...)
	if i.Kind != "session" {
		i.Label = i.Title
	}
	i.ChildrenHasMore = i.ChildCount > 0
	i.IsSubagent = i.Kind == "session" && (!i.IsTopLevel || i.ParentSessionID != "" || i.SubagentRole != "")
	return pageRow[rawItem]{i, k}, err
}

func scanRawItem(row rowScanner) (rawItem, error) {
	pageRow, err := scanRaw(row)
	return pageRow.item, err
}

func (item rawItem) sessionRef() engine.SessionRef {
	return engine.SessionRef{DatasetID: item.DatasetID, UserID: item.UserID, SessionID: item.SessionID}
}

func (s *Server) sessionHistoryReader() engine.SessionHistoryReader {
	reader, _ := engine.AsSessionHistoryReader(s.cfg.Engine)
	return reader
}

func rawItemsWithPreviews(items []rawItem) iter.Seq[*rawItem] {
	return func(yield func(*rawItem) bool) {
		for i := range items {
			if !yield(&items[i]) {
				return
			}
		}
		for i := range items {
			for j := range items[i].ChildrenPreview {
				if !yield(&items[i].ChildrenPreview[j]) {
					return
				}
			}
		}
	}
}

func (s *Server) hydrateRawSessions(ctx context.Context, items []rawItem) (attempted bool, ready bool) {
	reader := s.sessionHistoryReader()
	refs := make([]engine.SessionRef, 0, len(items))
	for item := range rawItemsWithPreviews(items) {
		if item.Archived {
			ready = true
		} else if item.Kind == "session" && item.UserID != "" && item.SessionID != "" {
			refs = append(refs, item.sessionRef())
		}
	}
	if len(refs) == 0 || reader == nil {
		return ready, ready
	}
	hydrated, err := reader.HydrateSessionsFromCache(ctx, refs)
	if err != nil {
		return true, ready
	}
	for item := range rawItemsWithPreviews(items) {
		if item.Kind != "session" || item.Archived {
			continue
		}
		if info, ok := hydrated[item.sessionRef()]; ok {
			item.MsgCount, item.ToolCalls = info.MsgCount, info.ToolCalls
			if label := strings.TrimSpace(info.Label); label != "" {
				item.Label, item.Title = label, label
			}
		}
	}
	return true, true
}

func (s *Server) rawRecords(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	project, parent, kind := projectParam(r, q), r.PathValue("sid"), q.Get("kind")
	if kind == "" {
		kind = "all"
	}
	if parent != "" {
		kind = "session"
	}
	if kind != "all" && kind != "session" && kind != "document" {
		writeDomainError(w, domain.ErrInvalidArgument)
		return
	}
	ctx := r.Context()
	var out pageResult[rawItem]
	var dataset string
	var total int
	err := snapshot(ctx, s.store, func(tx *sql.Tx) error {
		args := []any{}
		var cursorDatasets []string
		scope := ` JOIN (SELECT dataset_id,id AS project_id FROM projects WHERE kind='project' AND status='active'`
		if project != "" {
			if err := tx.QueryRowContext(ctx, "SELECT dataset_id FROM projects WHERE id=? AND kind='project' AND status='active'", project).Scan(&dataset); err != nil {
				return err
			}
			if dataset == "" {
				return domain.ErrNotFound
			}
			scope += " AND id=? AND dataset_id=?"
			args = append(args, project, dataset)
			cursorDatasets = []string{project, dataset}
		} else {
			var err error
			cursorDatasets, err = readRows(ctx, tx,
				"SELECT dataset_id FROM projects WHERE kind='project' AND status='active' ORDER BY dataset_id,id", nil,
				scanString)
			if err != nil {
				return err
			}
		}
		sessionScope := scope + ") p ON memlane_catalog_identity(p.dataset_id)=memlane_catalog_identity(x.dataset_id)"
		docScope := scope + ") p ON p.dataset_id=x.dataset_id"
		sessions, docs := s.rawSessions()+sessionScope+` WHERE x.is_top_level=1 AND x.auxiliary_kind<>'codex_title'`, rawDocuments+docScope+` WHERE x.kind='file' AND x.lifecycle_state='active'`
		source := docs
		switch kind {
		case "all":
			source = sessions + " UNION ALL " + docs
			args = append(args, slices.Clone(args)...)
		case "session":
			source = sessions
			if parent != "" {
				source = s.rawSessions() + sessionScope + " WHERE x.parent_session_id=? AND x.is_top_level=0 AND x.auxiliary_kind<>'codex_title'"
				args = append(args, parent)
				agentID := q.Get("agent_id")
				if agentID != "" {
					source += " AND x.agent_id=?"
					args = append(args, agentID)
				}
				if userID := q.Get("user_id"); userID != "" {
					filterUser := agentID != ""
					if !filterUser {
						// Archived children and ambiguous parent sessions require user scoping.
						if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
							SELECT 1 FROM messages WHERE memlane_catalog_identity(dataset_id)=memlane_catalog_identity(?) AND session_id=? AND archive_state NOT IN ('','deleted')
						) OR (SELECT COUNT(DISTINCT user_id) > 1 FROM sessions WHERE status<>'deleted' AND dataset_id=? AND session_id=?)`,
							dataset, parent, dataset, parent).Scan(&filterUser); err != nil {
							return err
						}
					}
					if filterUser {
						source += " AND x.user_id=?"
						args = append(args, userID)
					}
				}
			}
		}
		opts, err := newPageOptions(q, cursorBinding{Endpoint: r.URL.Path, Dataset: tupleDigest(cursorDatasets...), Sort: "date",
			Filter: tupleDigest(kind, parent, q.Get("user_id"), q.Get("agent_id"))})
		if err != nil {
			return err
		}
		if parent != "" {
			if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM ("+source+")", args...).Scan(&total); err != nil {
				return err
			}
		}
		out, err = page(ctx, tx, s.cursors, opts, source, args, scanRaw)
		if err != nil {
			return err
		}
		if parent == "" {
			if err := s.addChildrenPreviews(ctx, tx, out.Items); err != nil {
				return err
			}
		}
		return backfillRawSessionAgents(ctx, tx, out.Items)
	})
	if writeDomainError(w, err) {
		return
	}
	hydratedAttempted, hydratedReady := s.hydrateRawSessions(ctx, out.Items)
	applyCodexThreadNames(ctx, s.store.Reader(), out.Items)
	if !strings.HasPrefix(r.URL.Path, "/v1/") {
		writeJSON(w, 200, out)
		return
	}
	if parent != "" {
		writeJSON(w, 200, struct {
			pageResult[rawItem]
			ProjectID string `json:"project_id"`
			DatasetID string `json:"dataset_id"`
			Parent    string `json:"parent_session_id"`
			Total     int    `json:"total_count"`
		}{out, project, dataset, parent, total})
		return
	}
	type desktopEntry struct {
		rawItem
		ItemKind string         `json:"item_kind"`
		SortTS   int64          `json:"sort_ts_ns"`
		Session  *rawItem       `json:"session,omitempty"`
		Document map[string]any `json:"document,omitempty"`
	}
	entries := make([]desktopEntry, 0, len(out.Items))
	for i := range out.Items {
		item := out.Items[i]
		entry := desktopEntry{rawItem: item, ItemKind: item.Kind}
		timestamp := item.LastActivityAt
		if item.Kind == "session" {
			sessionCopy := item
			entry.Session = &sessionCopy
		} else {
			timestamp = item.UpdatedAt
			if timestamp == "" {
				timestamp = item.CreatedAt
			}
			entry.Document = map[string]any{"id": item.DocID, "datasetId": item.DatasetID, "label": item.DocLabel,
				"name": item.DocName, "createdAt": item.CreatedAt, "updatedAt": item.UpdatedAt}
		}
		if at, err := time.Parse(time.RFC3339Nano, timestamp); err == nil {
			entry.SortTS = at.UnixNano()
		}
		entries = append(entries, entry)
	}
	ready := hydratedReady
	if !hydratedAttempted && dataset != "" {
		if writeDomainError(w, s.store.Reader().QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM projects WHERE dataset_id=? AND (catalog_version<>'1' OR json_type(config_json,'$.catalog_sync')='object'))", dataset).Scan(&ready)) {
			return
		}
	}
	writeJSON(w, 200, map[string]any{"project_id": project, "dataset_id": dataset, "kind": kind, "cache_ready": ready,
		"items": entries, "next_cursor": out.NextCursor, "has_more": out.HasMore})
}

func (s *Server) lookupRawSession(ctx context.Context, ds, sid, user, agent string) (rawItem, error) {
	base := s.rawSessions() + " CROSS JOIN (SELECT '' AS project_id) WHERE memlane_catalog_identity(x.dataset_id)=memlane_catalog_identity(?) AND x.session_id=?"
	query, args := base, []any{ds, sid}
	if user != "" {
		query += " AND x.user_id=?"
		args = append(args, user)
	}
	if agent != "" {
		query += " AND x.agent_id=?"
		args = append(args, agent)
	}
	rows, err := readRows(ctx, s.store.Reader(), query+" ORDER BY x.user_id,x.agent_id LIMIT 2", args, scanRawItem)
	if err != nil {
		return rawItem{}, err
	}
	if len(rows) > 1 && rows[0].Archived {
		return rawItem{}, domain.ErrConflict
	}
	if len(rows) > 0 {
		return rows[0], nil
	}
	// A knowledge document may still carry the official owner instead of
	// the authenticated host subject. Map only when the directory proves the
	// old identity and exactly one compatible host identity remains.
	if user != "" && agent == "" {
		var catalogAgent string
		err = s.store.Reader().QueryRowContext(ctx, `SELECT agent_id FROM sessions
			WHERE status<>'deleted' AND dataset_id=? AND session_id=? AND user_id=?`, ds, sid, user).Scan(&catalogAgent)
		if errors.Is(err, sql.ErrNoRows) {
			return rawItem{}, domain.ErrNotFound
		}
		if err != nil {
			return rawItem{}, err
		}
		rows, err = readRows(ctx, s.store.Reader(), base+" AND x.archived=1 AND (?='' OR x.agent_id=?) LIMIT 2",
			[]any{ds, sid, catalogAgent, catalogAgent}, scanRawItem)
		if err != nil {
			return rawItem{}, err
		}
		if len(rows) == 1 {
			return rows[0], nil
		}
		if len(rows) > 1 {
			return rawItem{}, domain.ErrConflict
		}
	}
	return rawItem{}, domain.ErrNotFound
}

func (s *Server) rawSessionHistory(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ds := strings.TrimSpace(q.Get("dataset_id"))
	sid := strings.TrimSpace(q.Get("session_id"))
	user := strings.TrimSpace(q.Get("user_id"))
	if ds == "" || sid == "" {
		writeDomainError(w, domain.ErrInvalidArgument)
		return
	}
	qaOffset, err := parseNonNegativeInt(q.Get("qa_offset"))
	if writeDomainError(w, err) {
		return
	}
	traceOffset, err := parseNonNegativeInt(q.Get("trace_offset"))
	if writeDomainError(w, err) {
		return
	}
	limit := parseLimit(q.Get("limit"), 20, 50)
	ctx := r.Context()
	if writeDomainError(w, s.managedDataset(ctx, ds)) {
		return
	}
	sess, err := s.lookupRawSession(ctx, ds, sid, user, strings.TrimSpace(q.Get("agent_id")))
	catalogFound := err == nil
	if errors.Is(err, domain.ErrNotFound) {
		sess = rawItem{Kind: "session", DatasetID: ds, SessionID: sid, UserID: user}
	} else if err != nil {
		writeDomainError(w, err)
		return
	}
	items := []rawItem{sess}
	if writeDomainError(w, backfillRawSessionAgents(ctx, s.store.Reader(), items)) {
		return
	}
	sess = items[0]
	history := engine.SessionHistoryResult{
		QAs:    []engine.SessionQA{},
		Traces: []engine.SessionTrace{},
	}
	reader := s.sessionHistoryReader()
	var historyCursor string
	if sess.Archived {
		var readErr error
		history, historyCursor, readErr = s.readArchivedSession(ctx, sess, qaOffset, traceOffset, limit, q.Get("history_cursor"))
		if readErr != nil {
			writeDomainError(w, readErr)
			return
		}
	} else if q.Get("history_cursor") != "" {
		writeDomainError(w, domain.ErrNotFound)
		return
	}
	// Require a catalog session before querying the engine to keep history scoped.
	if catalogFound && !sess.Archived && reader != nil {
		readResult, readErr := reader.ReadSessionHistory(ctx, engine.SessionHistoryRequest{
			DatasetID:   sess.DatasetID,
			UserID:      sess.UserID,
			SessionID:   sess.SessionID,
			QAOffset:    qaOffset,
			TraceOffset: traceOffset,
			Limit:       limit,
		})
		if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
			writeEngineError(w, readErr)
			return
		}
		if readErr == nil {
			history = readResult
		}
	}

	var parentLabel string
	var parentInScope bool
	if sess.Archived && sess.ParentSessionID != "" {
		parentInScope = s.store.Reader().QueryRowContext(ctx, "SELECT archive_title FROM "+s.store.RawSessionDirectory()+
			" WHERE memlane_catalog_identity(dataset_id)=memlane_catalog_identity(?) AND session_id=? AND agent_id=? AND user_id=?",
			ds, sess.ParentSessionID, sess.AgentID, sess.UserID).Scan(&parentLabel) == nil
	} else if sess.ParentSessionID != "" {
		parentUserID := sess.UserID
		var resolvedParentUser, resolvedParentAgent string
		if err := s.store.Reader().QueryRowContext(ctx,
			`SELECT user_id,agent_id FROM sessions WHERE status<>'deleted' AND dataset_id=? AND session_id=? ORDER BY (user_id=?) DESC, user_id LIMIT 1`,
			ds, sess.ParentSessionID, sess.UserID).Scan(&resolvedParentUser, &resolvedParentAgent); err == nil && resolvedParentUser != "" {
			parentInScope = resolvedParentUser == sess.UserID && resolvedParentAgent == sess.AgentID
			parentUserID = resolvedParentUser
		}
		if parentUserID != "" && reader != nil {
			parentRef := engine.SessionRef{DatasetID: ds, UserID: parentUserID, SessionID: sess.ParentSessionID}
			if parentInfo, err := reader.HydrateSessionsFromCache(ctx, []engine.SessionRef{parentRef}); err == nil {
				info := parentInfo[parentRef]
				parentLabel = strings.TrimSpace(info.Label)
			}
		}
	}

	var subagents []rawItem
	if sess.ChildCount > 0 {
		childQuery := s.rawSessions() + " CROSS JOIN (SELECT '' AS project_id) WHERE memlane_catalog_identity(x.dataset_id)=memlane_catalog_identity(?) AND x.parent_session_id=? AND x.is_top_level=0 AND x.auxiliary_kind<>'codex_title'"
		childArgs := []any{ds, sid}
		if sess.Archived {
			childQuery += " AND x.agent_id=? AND x.user_id=?"
			childArgs = append(childArgs, sess.AgentID, sess.UserID)
		}
		if children, err := readRows(ctx, s.store.Reader(), childQuery+" ORDER BY k1,k3,k4 LIMIT 50", childArgs, scanRawItem); err == nil {
			subagents = children
			if writeDomainError(w, backfillRawSessionAgents(ctx, s.store.Reader(), subagents)) {
				return
			}
			s.hydrateRawSessions(ctx, subagents)
		}
	}

	var parentHostNamed bool
	related := []rawItem{sess}
	if parentInScope {
		related = append(related, rawItem{Kind: "session", DatasetID: sess.DatasetID, AgentID: sess.AgentID, SessionID: sess.ParentSessionID, Label: parentLabel})
	}
	if catalogFound {
		related[0].Label = history.Label
		related[0].ChildrenPreview = subagents
		applyCodexThreadNames(ctx, s.store.Reader(), related)
		history.Label = related[0].Label
		if len(related) > 1 {
			parentLabel, parentHostNamed = related[1].Label, related[1].HostNamed
		}
	}

	responseUser := sess.UserID
	if user != "" && user != sess.UserID && sess.Archived {
		responseUser = user
	}
	historyAvailable := history.MsgCount > 0 || history.ToolCalls > 0
	if !sess.Archived {
		historyAvailable = historyAvailable || len(history.QAs) > 0 || len(history.Traces) > 0
	}
	resp := map[string]any{
		"session_id":        sess.SessionID,
		"dataset_id":        sess.DatasetID,
		"user_id":           responseUser,
		"agent_id":          sess.AgentID,
		"agent_kind":        sess.AgentKind,
		"status":            sess.Status,
		"started_at":        sess.StartedAt,
		"last_activity_at":  sess.LastActivityAt,
		"is_subagent":       sess.IsSubagent,
		"parent_session_id": sess.ParentSessionID,
		"subagent_role":     sess.SubagentRole,
		"nesting_depth":     sess.NestingDepth,
		"label":             history.Label,
		"host_named":        related[0].HostNamed,
		"parent_host_named": parentHostNamed,
		"qas":               history.QAs,
		"traces":            history.Traces,
		"msg_count":         history.MsgCount,
		"tool_calls":        history.ToolCalls,
		"history_available": historyAvailable,
		"history_paging":    true,
		"archive_backed":    sess.Archived,
		"auxiliary_kind":    sess.AuxiliaryKind,
		"history_cursor":    historyCursor,
		"qa_offset":         qaOffset,
		"trace_offset":      traceOffset,
		"page_limit":        limit,
		"qa_more":           qaOffset+len(history.QAs) < history.MsgCount,
		"trace_more":        traceOffset+len(history.Traces) < history.ToolCalls,
		"parent_label":      parentLabel,
		"subagents":         subagents,
	}
	if !historyAvailable {
		resp["history_missing_reason"] = "expired_or_missing"
	}
	writeJSON(w, 200, resp)
}

func (s *Server) session(w http.ResponseWriter, r *http.Request) {
	ds, sid := r.PathValue("ds"), r.PathValue("sid")
	ctx := r.Context()
	if writeDomainError(w, s.managedDataset(ctx, ds)) {
		return
	}
	q := r.URL.Query()
	item, err := s.lookupRawSession(ctx, ds, sid, q.Get("user_id"), q.Get("agent_id"))
	if writeDomainError(w, err) {
		return
	}
	items := []rawItem{item}
	if writeDomainError(w, backfillRawSessionAgents(ctx, s.store.Reader(), items)) {
		return
	}
	s.hydrateRawSessions(ctx, items)
	applyCodexThreadNames(ctx, s.store.Reader(), items)
	writeJSON(w, 200, items[0])
}

func (s *Server) rawSessionSearch(ctx context.Context, db sqlRead, scope string, args []any, limit int) ([]rawItem, error) {
	items, err := readRows(ctx, db, s.rawSessions()+scope+" AND x.auxiliary_kind<>'codex_title' ORDER BY k1,k3,k4 LIMIT ?", append(args, limit), scanRawItem)
	if err != nil {
		return nil, err
	}
	return items, backfillRawSessionAgents(ctx, db, items)
}

func lookupUniquePrincipalAgents(ctx context.Context, db sqlRead) (map[string]string, error) {
	type rowData struct {
		id, principalID string
	}
	rows, err := readRows(ctx, db, `SELECT id, principal_id FROM agents WHERE principal_id<>''`, nil,
		func(row rowScanner) (rowData, error) {
			var r rowData
			err := row.Scan(&r.id, &r.principalID)
			return r, err
		})
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(rows))
	for _, r := range rows {
		id, principal := strings.TrimSpace(r.id), domain.CanonicalUUID(r.principalID)
		if id == "" || principal == "" {
			continue
		}
		// Retired and archived agents also count when deciding whether the owner is unique.
		if _, seen := out[principal]; seen {
			id = ""
		}
		out[principal] = id
	}
	return out, nil
}

// backfillRawSessionAgents fills empty AgentID fields on session items (including
// nested children_preview rows) with a single covering-index batch lookup against
// capture_messages and an optional unambiguous agents.principal_id fallback.
const captureDatasetIdentities = `WITH RECURSIVE
	message_datasets AS NOT MATERIALIZED (
		SELECT dataset_id FROM messages INDEXED BY idx_messages_session_timeline
	), dataset_keys(dataset_id) AS (
		SELECT MIN(dataset_id) FROM message_datasets
		UNION ALL
		SELECT (SELECT MIN(m.dataset_id) FROM message_datasets m WHERE m.dataset_id>d.dataset_id)
		FROM dataset_keys d WHERE d.dataset_id IS NOT NULL
	), identities AS MATERIALIZED (
		SELECT dataset_id,memlane_catalog_identity(dataset_id) AS identity FROM dataset_keys WHERE dataset_id IS NOT NULL
	)`

func lookupAgentKinds(ctx context.Context, db sqlRead, ids []string) (map[string]string, error) {
	unique := dedupeTrimmedStrings(ids)
	if len(unique) == 0 {
		return nil, nil
	}
	encoded, err := json.Marshal(unique)
	if err != nil {
		return nil, err
	}
	type agentKindRow struct {
		id, kind string
	}
	rows, err := readRows(ctx, db, `SELECT a.id, a.kind FROM agents a
		WHERE a.id IN (SELECT value FROM json_each(?)) AND a.kind<>''`, []any{string(encoded)},
		func(row rowScanner) (agentKindRow, error) {
			var r agentKindRow
			err := row.Scan(&r.id, &r.kind)
			return r, err
		})
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(rows))
	for _, r := range rows {
		if id, kind := strings.TrimSpace(r.id), strings.TrimSpace(r.kind); id != "" && kind != "" {
			out[id] = kind
		}
	}
	return out, nil
}

type sessionAgentFields struct {
	dataset, session, user string
	id, kind               *string
}

func backfillRawSessionAgents(ctx context.Context, db sqlRead, items []rawItem) error {
	var sources []sessionAgentFields
	for item := range rawItemsWithPreviews(items) {
		if item.Kind == "session" {
			sources = append(sources, sessionAgentFields{item.DatasetID, item.SessionID, item.UserID, &item.AgentID, &item.AgentKind})
		}
	}
	return backfillSourceAgents(ctx, db, sources, false)
}

func backfillCatalogItemAgents(ctx context.Context, db sqlRead, items []catalogItem) error {
	sources := make([]sessionAgentFields, 0, len(items))
	for i := range items {
		item := &items[i]
		sources = append(sources, sessionAgentFields{item.DatasetID, strings.TrimSpace(item.SessionID), "", &item.AgentID, &item.AgentKind})
	}
	return backfillSourceAgents(ctx, db, sources, true)
}

func backfillSourceAgents(ctx context.Context, db sqlRead, sources []sessionAgentFields, inferSessionOwner bool) error {
	var targets []sessionAgentFields
	seen := make(map[[2]string]bool)
	var pairs [][3]string
	for _, source := range sources {
		*source.id = strings.TrimSpace(*source.id)
		*source.kind = strings.TrimSpace(*source.kind)
		if *source.id != "" || source.dataset == "" || source.session == "" {
			continue
		}
		targets = append(targets, source)
		key := [2]string{source.dataset, source.session}
		if !seen[key] {
			seen[key] = true
			pairs = append(pairs, [3]string{source.dataset, source.session, domain.CatalogIdentityKey(source.dataset)})
		}
	}
	if len(targets) > 0 {
		if err := resolveSourceAgents(ctx, db, targets, pairs, inferSessionOwner); err != nil {
			return err
		}
	}
	var ids []string
	for _, source := range sources {
		if *source.id != "" && *source.kind == "" {
			ids = append(ids, *source.id)
		}
	}
	kinds, err := lookupAgentKinds(ctx, db, ids)
	if err != nil {
		return err
	}
	for _, source := range sources {
		if *source.id != "" && *source.kind == "" {
			*source.kind = kinds[*source.id]
		}
	}
	return nil
}

func resolveSourceAgents(ctx context.Context, db sqlRead, targets []sessionAgentFields, pairs [][3]string, inferSessionOwner bool) error {
	raw, err := json.Marshal(pairs)
	if err != nil {
		return err
	}
	// Catalog items can infer both fields from sessions. For raw items the caller
	// already selected a specific session row, including its user.
	sessionAgent, sessionUser := "", "''"
	if inferSessionOwner {
		const sessionSource = ` FROM sessions s
			WHERE s.status<>'deleted' AND s.dataset_id=json_extract(ref.value,'$[0]') AND s.session_id=json_extract(ref.value,'$[1]')`
		const latestSession = " ORDER BY s.sort_ts_desc_key, s.user_id LIMIT 1)"
		sessionAgent = "(SELECT s.agent_id" + sessionSource + " AND s.agent_id<>''" + latestSession + ","
		sessionUser = "COALESCE((SELECT s.user_id" + sessionSource + " AND s.user_id<>''" + latestSession + ",'')"
	}
	type resolvedRow struct {
		dataset, session, agent, user string
	}
	resolved, err := readRows(ctx, db, captureDatasetIdentities+` SELECT json_extract(ref.value,'$[0]'), json_extract(ref.value,'$[1]'),
		COALESCE(`+sessionAgent+`
			(SELECT i.agent_id FROM messages i
			 WHERE i.dataset_id=json_extract(ref.value,'$[0]') AND i.session_id=json_extract(ref.value,'$[1]') AND i.agent_id<>''
			 ORDER BY i.updated_at DESC LIMIT 1),
			(SELECT i.agent_id FROM identities alternate JOIN messages i USING(dataset_id)
			 WHERE alternate.identity=json_extract(ref.value,'$[2]') AND alternate.dataset_id<>json_extract(ref.value,'$[0]')
			   AND i.session_id=json_extract(ref.value,'$[1]') AND i.agent_id<>''
			 ORDER BY i.updated_at DESC LIMIT 1),
			''
		),`+sessionUser+` FROM json_each(?) ref`, []any{string(raw)}, func(row rowScanner) (resolvedRow, error) {
		var r resolvedRow
		err := row.Scan(&r.dataset, &r.session, &r.agent, &r.user)
		r.agent = strings.TrimSpace(r.agent)
		return r, err
	})
	if err != nil {
		return err
	}
	bySession := make(map[[2]string]resolvedRow, len(resolved))
	for _, row := range resolved {
		bySession[[2]string{row.dataset, row.session}] = row
	}
	var principalAgents map[string]string
	for _, source := range targets {
		row := bySession[[2]string{source.dataset, source.session}]
		if row.agent != "" {
			*source.id = row.agent
			continue
		}
		user := firstNonEmptyString(source.user, row.user)
		if user == "" || inferSessionOwner && domain.CanonicalUUID(user) == "" {
			continue
		}
		if principalAgents == nil {
			principalAgents, err = lookupUniquePrincipalAgents(ctx, db)
			if err != nil {
				return err
			}
		}
		*source.id = principalAgents[domain.CanonicalUUID(user)]
	}
	return nil
}
