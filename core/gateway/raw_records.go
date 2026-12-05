package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"slices"
	"strconv"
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
	return "SELECT " + rawSessionColumns + " FROM " + s.rawDirectory() + " x"
}

const rawDocuments = `SELECT x.dataset_id,project_id,'document',x.id,x.id,x.session_id,'',x.agent_id,
	coalesce(nullif(json_extract(x.meta_json,'$.doc_label'),''),x.title),
	coalesce(json_extract(x.meta_json,'$.doc_name'),''),coalesce(json_extract(x.meta_json,'$.doc_label'),''),
	coalesce(json_extract(x.meta_json,'$.pipeline_status'),''),'','','','','',0,0,0,
	x.effective_date,x.created_at,x.updated_at,0,0,0,'','',x.sort_ts_desc_key AS k1,1 AS k2,json_array(x.dataset_id) AS k3,x.id AS k4
	FROM memories x`

func scanRaw(row rowScanner) (pageRow[rawItem], error) {
	return scanRawWithPrefix(row, nil)
}

func scanRawWithPrefix(row rowScanner, prefix []any) (pageRow[rawItem], error) {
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

func (s *Server) sessionHistoryReader() engine.SessionHistoryReader {
	if reader, ok := engine.AsSessionHistoryReader(s.cfg.Engine); ok {
		return reader
	}
	if reader, ok := s.cfg.Projector.(engine.SessionHistoryReader); ok {
		return reader
	}
	return nil
}

func hydratedSessionInfo(sessions map[engine.SessionRef]engine.SessionCacheInfo, ref engine.SessionRef) (engine.SessionCacheInfo, bool) {
	if info, ok := sessions[ref]; ok {
		return info, true
	}
	ref.DatasetID = "" // Cognee returns cache keys without a dataset ID.
	info, ok := sessions[ref]
	return info, ok
}

func (s *Server) hydrateRawSessions(ctx context.Context, items []rawItem) (attempted bool, ready bool) {
	reader := s.sessionHistoryReader()
	refs := make([]engine.SessionRef, 0, len(items))
	collectRefs := func(list []rawItem) {
		for _, item := range list {
			if item.Archived {
				ready = true
			}
			if item.Kind == "session" && !item.Archived && item.UserID != "" && item.SessionID != "" {
				refs = append(refs, engine.SessionRef{DatasetID: item.DatasetID, UserID: item.UserID, SessionID: item.SessionID})
			}
		}
	}
	collectRefs(items)
	for i := range items {
		if len(items[i].ChildrenPreview) > 0 {
			collectRefs(items[i].ChildrenPreview)
		}
	}
	if len(refs) == 0 || reader == nil {
		return ready, ready
	}
	hydrated, err := reader.HydrateSessionsFromCache(ctx, refs)
	if err != nil {
		return true, ready
	}
	apply := func(list []rawItem) {
		for i := range list {
			if list[i].Kind != "session" || list[i].Archived {
				continue
			}
			info, ok := hydratedSessionInfo(hydrated, engine.SessionRef{DatasetID: list[i].DatasetID, UserID: list[i].UserID, SessionID: list[i].SessionID})
			if !ok {
				continue
			}
			list[i].MsgCount = info.MsgCount
			list[i].ToolCalls = info.ToolCalls
			if label := strings.TrimSpace(info.Label); label != "" {
				list[i].Label = label
				list[i].Title = label
			}
		}
	}
	apply(items)
	for i := range items {
		if len(items[i].ChildrenPreview) > 0 {
			apply(items[i].ChildrenPreview)
		}
	}
	return true, true
}

func (s *Server) rawRecords(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	project, parent, kind := r.PathValue("id"), r.PathValue("sid"), q.Get("kind")
	if project == "" {
		project = q.Get("project_id")
	}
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
	err := snapshot(ctx, s.cfg.Store, func(tx *sql.Tx) error {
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
				func(row rowScanner) (string, error) {
					var dataset string
					err := row.Scan(&dataset)
					return dataset, err
				})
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
						// Archived children belong to the parent's subject. A unique legacy parent may have cross-user children.
						if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
							SELECT 1 FROM messages WHERE memlane_catalog_identity(dataset_id)=memlane_catalog_identity(?) AND session_id=? AND archive_state IN ('available','legacy_missing')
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
		opts, err := newPageOptions(r, cursorBinding{Endpoint: r.URL.Path, Dataset: tupleDigest(cursorDatasets...), Sort: "date",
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
	if err != nil {
		writeDomainError(w, err)
		return
	}
	hydratedAttempted, hydratedReady := s.hydrateRawSessions(ctx, out.Items)
	applyCodexThreadNames(ctx, s.cfg.Store.DB(), out.Items)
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
		if err := s.cfg.Store.DB().QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM projects WHERE dataset_id=? AND (catalog_version<>'1' OR json_type(config_json,'$.catalog_sync')='object'))", dataset).Scan(&ready); err != nil {
			writeDomainError(w, err)
			return
		}
	}
	writeJSON(w, 200, map[string]any{"project_id": project, "dataset_id": dataset, "kind": kind, "cache_ready": ready,
		"items": entries, "next_cursor": out.NextCursor, "has_more": out.HasMore})
}

func parseNonNegativeInt(raw string) (int, error) {
	if strings.TrimSpace(raw) == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, domain.ErrInvalidArgument
	}
	return n, nil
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
	rows, err := readRows(ctx, s.cfg.Store.DB(), query+" ORDER BY x.user_id,x.agent_id LIMIT 2", args, scanRaw)
	if err != nil {
		return rawItem{}, err
	}
	if len(rows) > 1 && rows[0].item.Archived {
		return rawItem{}, domain.ErrConflict
	}
	if len(rows) > 0 {
		return rows[0].item, nil
	}
	// A knowledge document may still carry the official owner instead of
	// the authenticated host subject. Map only when the directory proves the
	// old identity and exactly one compatible host identity remains.
	if user != "" && agent == "" {
		var catalogAgent string
		err = s.cfg.Store.DB().QueryRowContext(ctx, `SELECT agent_id FROM sessions
			WHERE status<>'deleted' AND dataset_id=? AND session_id=? AND user_id=?`, ds, sid, user).Scan(&catalogAgent)
		if errors.Is(err, sql.ErrNoRows) {
			return rawItem{}, domain.ErrNotFound
		}
		if err != nil {
			return rawItem{}, err
		}
		rows, err = readRows(ctx, s.cfg.Store.DB(), base+" AND x.archived=1 AND (?='' OR x.agent_id=?) LIMIT 2",
			[]any{ds, sid, catalogAgent, catalogAgent}, scanRaw)
		if err != nil {
			return rawItem{}, err
		}
		if len(rows) == 1 {
			return rows[0].item, nil
		}
		if len(rows) > 1 {
			return rawItem{}, domain.ErrConflict
		}
	}
	return rawItem{}, domain.ErrNotFound
}

func (s *Server) hasLegacySessionProvenance(ctx context.Context, dataset, sessionID string) bool {
	var exists bool
	_ = s.cfg.Store.DB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM memories WHERE dataset_id=? AND session_id=? AND lifecycle_state<>'deleted')`,
		dataset, sessionID).Scan(&exists)
	return exists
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
	if err != nil {
		writeDomainError(w, err)
		return
	}
	traceOffset, err := parseNonNegativeInt(q.Get("trace_offset"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	limit := parseLimit(q.Get("limit"), 20, 50)
	ctx := r.Context()
	if err := s.managedDataset(ctx, ds); err != nil {
		writeDomainError(w, err)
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
	if strings.TrimSpace(sess.AgentID) == "" {
		single := []rawItem{sess}
		if agentErr := backfillRawSessionAgents(ctx, s.cfg.Store.DB(), single); agentErr != nil {
			writeDomainError(w, agentErr)
			return
		}
		sess.AgentID = single[0].AgentID
		sess.AgentKind = single[0].AgentKind
	}
	history := engine.SessionHistoryResult{
		QAs:    []engine.SessionQA{},
		Traces: []engine.SessionTrace{},
	}
	historyAvailable := false
	historyMissingReason := "expired_or_missing"
	if !catalogFound && s.hasLegacySessionProvenance(ctx, ds, sid) {
		historyMissingReason = "legacy_missing"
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
		historyAvailable = history.MsgCount > 0 || history.ToolCalls > 0
		historyMissingReason = "legacy_missing"
	} else if q.Get("history_cursor") != "" {
		writeDomainError(w, domain.ErrNotFound)
		return
	}
	// Never query cache.db without a verified catalog_sessions row: an empty
	// UserID would scan globally across datasets/users in cache.db.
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
			if history.MsgCount > 0 || history.ToolCalls > 0 || len(history.QAs) > 0 || len(history.Traces) > 0 {
				historyAvailable = true
				historyMissingReason = ""
			}
		}
	}

	var parentLabel string
	var parentInScope bool
	if sess.Archived && sess.ParentSessionID != "" {
		parentInScope = s.cfg.Store.DB().QueryRowContext(ctx, "SELECT archive_title FROM "+s.rawDirectory()+
			" WHERE memlane_catalog_identity(dataset_id)=memlane_catalog_identity(?) AND session_id=? AND agent_id=? AND user_id=?",
			ds, sess.ParentSessionID, sess.AgentID, sess.UserID).Scan(&parentLabel) == nil
	} else if sess.ParentSessionID != "" {
		parentUserID := sess.UserID
		var resolvedParentUser, resolvedParentAgent string
		if err := s.cfg.Store.DB().QueryRowContext(ctx,
			`SELECT user_id,agent_id FROM sessions WHERE status<>'deleted' AND dataset_id=? AND session_id=? ORDER BY (user_id=?) DESC, user_id LIMIT 1`,
			ds, sess.ParentSessionID, sess.UserID).Scan(&resolvedParentUser, &resolvedParentAgent); err == nil && resolvedParentUser != "" {
			parentInScope = resolvedParentUser == sess.UserID && resolvedParentAgent == sess.AgentID
			parentUserID = resolvedParentUser
		}
		if parentUserID != "" && reader != nil {
			parentRef := engine.SessionRef{DatasetID: ds, UserID: parentUserID, SessionID: sess.ParentSessionID}
			if parentInfo, err := reader.HydrateSessionsFromCache(ctx, []engine.SessionRef{parentRef}); err == nil {
				info, _ := hydratedSessionInfo(parentInfo, parentRef)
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
		if rows, err := readRows(ctx, s.cfg.Store.DB(), childQuery+" ORDER BY k1,k3,k4 LIMIT 50", childArgs, scanRaw); err == nil {
			subagents = make([]rawItem, 0, len(rows))
			for _, child := range rows {
				subagents = append(subagents, child.item)
			}
			if err := backfillRawSessionAgents(ctx, s.cfg.Store.DB(), subagents); err != nil {
				writeDomainError(w, err)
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
		applyCodexThreadNames(ctx, s.cfg.Store.DB(), related)
		history.Label = related[0].Label
		if len(related) > 1 {
			parentLabel, parentHostNamed = related[1].Label, related[1].HostNamed
		}
	}

	responseUser := sess.UserID
	if user != "" && user != sess.UserID && sess.Archived {
		responseUser = user
	}
	if agentID := strings.TrimSpace(sess.AgentID); agentID != "" && strings.TrimSpace(sess.AgentKind) == "" {
		kinds, kindErr := lookupAgentKinds(ctx, s.cfg.Store.DB(), []string{agentID})
		if kindErr != nil {
			writeDomainError(w, kindErr)
			return
		}
		sess.AgentKind = kinds[agentID]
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
	if !historyAvailable && historyMissingReason != "" {
		resp["history_missing_reason"] = historyMissingReason
	}
	writeJSON(w, 200, resp)
}

func (s *Server) session(w http.ResponseWriter, r *http.Request) {
	ds, sid := r.PathValue("ds"), r.PathValue("sid")
	ctx := r.Context()
	if err := s.managedDataset(ctx, ds); err != nil {
		writeDomainError(w, err)
		return
	}
	q := r.URL.Query()
	item, err := s.lookupRawSession(ctx, ds, sid, q.Get("user_id"), q.Get("agent_id"))
	if errors.Is(err, domain.ErrNotFound) && s.hasLegacySessionProvenance(ctx, ds, sid) {
		var hidden bool
		if err := s.cfg.Store.DB().QueryRowContext(ctx, `SELECT
			EXISTS(SELECT 1 FROM messages WHERE memlane_catalog_identity(dataset_id)=memlane_catalog_identity(?1) AND session_id=?2 AND archive_state='deleted')`, ds, sid).Scan(&hidden); err != nil {
			writeDomainError(w, err)
			return
		}
		item, err = rawItem{Kind: "session", DatasetID: ds, SessionID: sid, UserID: q.Get("user_id"), IsTopLevel: true}, nil
		if hidden {
			writeJSON(w, http.StatusOK, item)
			return
		}
	}
	if err != nil {
		writeDomainError(w, err)
		return
	}
	items := []rawItem{item}
	if err := backfillRawSessionAgents(ctx, s.cfg.Store.DB(), items); err != nil {
		writeDomainError(w, err)
		return
	}
	s.hydrateRawSessions(ctx, items)
	applyCodexThreadNames(ctx, s.cfg.Store.DB(), items)
	writeJSON(w, 200, items[0])
}

func (s *Server) rawSessionSearch(ctx context.Context, db sqlRead, scope string, args []any, limit int) ([]rawItem, error) {
	rows, err := readRows(ctx, db, s.rawSessions()+scope+" AND x.auxiliary_kind<>'codex_title' ORDER BY k1,k3,k4 LIMIT ?", append(args, limit), scanRaw)
	if err != nil {
		return nil, err
	}
	items := make([]rawItem, 0, len(rows))
	for _, row := range rows {
		items = append(items, row.item)
	}
	if err := backfillRawSessionAgents(ctx, db, items); err != nil {
		return nil, err
	}
	return items, nil
}

func lookupUniquePrincipalAgents(ctx context.Context, db sqlRead) (map[string]string, error) {
	byPrincipal := make(map[string][]string)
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
	for _, r := range rows {
		id := strings.TrimSpace(r.id)
		key := canonicalDatasetID(r.principalID)
		if id == "" || key == "" {
			continue
		}
		byPrincipal[key] = append(byPrincipal[key], id)
	}
	out := make(map[string]string, len(byPrincipal))
	for key, ids := range byPrincipal {
		// Only map when the principal belongs to strictly one registered agent
		// across both active and retired/archived records, preventing historical
		// sessions of a retired agent from being misattributed to a newer active one.
		if len(ids) == 1 {
			out[key] = ids[0]
		}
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
	unique := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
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

func backfillRawSessionAgents(ctx context.Context, db sqlRead, items []rawItem) error {
	if len(items) == 0 {
		return nil
	}
	var allSessions []*rawItem
	var targets []*rawItem
	seen := make(map[[2]string]struct{})
	var pairs [][3]string
	collect := func(list []rawItem) {
		for i := range list {
			it := &list[i]
			if it.Kind != "session" {
				continue
			}
			it.AgentID = strings.TrimSpace(it.AgentID)
			it.AgentKind = strings.TrimSpace(it.AgentKind)
			allSessions = append(allSessions, it)
			if it.AgentID != "" || it.DatasetID == "" || it.SessionID == "" {
				continue
			}
			targets = append(targets, it)
			k := [2]string{it.DatasetID, it.SessionID}
			if _, ok := seen[k]; !ok {
				seen[k] = struct{}{}
				pairs = append(pairs, [3]string{it.DatasetID, it.SessionID, domain.CatalogIdentityKey(it.DatasetID)})
			}
		}
	}
	collect(items)
	for i := range items {
		if len(items[i].ChildrenPreview) > 0 {
			collect(items[i].ChildrenPreview)
		}
	}
	if len(targets) > 0 {
		raw, err := json.Marshal(pairs)
		if err != nil {
			return err
		}
		type resolvedRow struct {
			ds, sid, agentID string
		}
		resolved, err := readRows(ctx, db, captureDatasetIdentities+` SELECT json_extract(ref.value,'$[0]'), json_extract(ref.value,'$[1]'),
			COALESCE(
				(SELECT i.agent_id FROM messages i
				 WHERE i.dataset_id=json_extract(ref.value,'$[0]') AND i.session_id=json_extract(ref.value,'$[1]') AND i.agent_id<>''
				 ORDER BY i.updated_at DESC LIMIT 1),
				(SELECT i.agent_id FROM identities alternate JOIN messages i USING(dataset_id)
				 WHERE alternate.identity=json_extract(ref.value,'$[2]') AND alternate.dataset_id<>json_extract(ref.value,'$[0]')
				   AND i.session_id=json_extract(ref.value,'$[1]') AND i.agent_id<>''
				 ORDER BY i.updated_at DESC LIMIT 1),
				''
			)
			FROM json_each(?) ref`, []any{string(raw)}, func(row rowScanner) (resolvedRow, error) {
			var r resolvedRow
			err := row.Scan(&r.ds, &r.sid, &r.agentID)
			return r, err
		})
		if err != nil {
			return err
		}
		inboxAgents := make(map[[2]string]string, len(resolved))
		for _, r := range resolved {
			if aid := strings.TrimSpace(r.agentID); aid != "" {
				inboxAgents[[2]string{r.ds, r.sid}] = aid
			}
		}

		needPrincipal := false
		for _, it := range targets {
			if aid := inboxAgents[[2]string{it.DatasetID, it.SessionID}]; aid != "" {
				it.AgentID = aid
			} else if strings.TrimSpace(it.UserID) != "" {
				needPrincipal = true
			}
		}
		if needPrincipal {
			principalAgents, err := lookupUniquePrincipalAgents(ctx, db)
			if err != nil {
				return err
			}
			for _, it := range targets {
				if it.AgentID != "" {
					continue
				}
				if uid := canonicalDatasetID(it.UserID); uid != "" {
					if aid := principalAgents[uid]; aid != "" {
						it.AgentID = aid
					}
				}
			}
		}
	}
	var agentIDs []string
	for _, it := range allSessions {
		if it.AgentID != "" && it.AgentKind == "" {
			agentIDs = append(agentIDs, it.AgentID)
		}
	}
	if len(agentIDs) > 0 {
		kinds, err := lookupAgentKinds(ctx, db, agentIDs)
		if err != nil {
			return err
		}
		for _, it := range allSessions {
			if it.AgentID != "" && it.AgentKind == "" {
				it.AgentKind = kinds[it.AgentID]
			}
		}
	}
	return nil
}

// backfillCatalogItemAgents resolves source session agent_id and agent_kind for catalog items
// (knowledge lessons / documents with a source session_id) in batched queries.
func backfillCatalogItemAgents(ctx context.Context, db sqlRead, items []catalogItem) error {
	if len(items) == 0 {
		return nil
	}
	var targets []*catalogItem
	seen := make(map[[2]string]struct{})
	var pairs [][3]string
	for i := range items {
		it := &items[i]
		it.AgentID = strings.TrimSpace(it.AgentID)
		it.AgentKind = strings.TrimSpace(it.AgentKind)
		sid := strings.TrimSpace(it.SessionID)
		if it.AgentID != "" || it.DatasetID == "" || sid == "" {
			continue
		}
		targets = append(targets, it)
		k := [2]string{it.DatasetID, sid}
		if _, ok := seen[k]; !ok {
			seen[k] = struct{}{}
			pairs = append(pairs, [3]string{it.DatasetID, sid, domain.CatalogIdentityKey(it.DatasetID)})
		}
	}
	if len(targets) > 0 {
		raw, err := json.Marshal(pairs)
		if err != nil {
			return err
		}
		type resolvedRow struct {
			ds, sid, agentID, userID string
		}
		resolved, err := readRows(ctx, db, captureDatasetIdentities+` SELECT json_extract(ref.value,'$[0]'), json_extract(ref.value,'$[1]'),
			COALESCE(
				(SELECT s.agent_id FROM sessions s
				 WHERE s.status<>'deleted' AND s.dataset_id=json_extract(ref.value,'$[0]') AND s.session_id=json_extract(ref.value,'$[1]') AND s.agent_id<>''
				 ORDER BY s.sort_ts_desc_key, s.user_id LIMIT 1),
				(SELECT i.agent_id FROM messages i
				 WHERE i.dataset_id=json_extract(ref.value,'$[0]') AND i.session_id=json_extract(ref.value,'$[1]') AND i.agent_id<>''
				 ORDER BY i.updated_at DESC LIMIT 1),
				(SELECT i.agent_id FROM identities alternate JOIN messages i USING(dataset_id)
				 WHERE alternate.identity=json_extract(ref.value,'$[2]') AND alternate.dataset_id<>json_extract(ref.value,'$[0]')
				   AND i.session_id=json_extract(ref.value,'$[1]') AND i.agent_id<>''
				 ORDER BY i.updated_at DESC LIMIT 1),
				''
			),
			COALESCE(
				(SELECT s.user_id FROM sessions s
				 WHERE s.status<>'deleted' AND s.dataset_id=json_extract(ref.value,'$[0]') AND s.session_id=json_extract(ref.value,'$[1]') AND s.user_id<>''
				 ORDER BY s.sort_ts_desc_key, s.user_id LIMIT 1),
				''
			)
			FROM json_each(?) ref`, []any{string(raw)}, func(row rowScanner) (resolvedRow, error) {
			var r resolvedRow
			err := row.Scan(&r.ds, &r.sid, &r.agentID, &r.userID)
			return r, err
		})
		if err != nil {
			return err
		}
		agentByPair := make(map[[2]string]string, len(resolved))
		userByPair := make(map[[2]string]string)
		needPrincipal := false
		for _, r := range resolved {
			k := [2]string{r.ds, r.sid}
			if aid := strings.TrimSpace(r.agentID); aid != "" {
				agentByPair[k] = aid
			} else if uid := canonicalDatasetID(r.userID); uid != "" {
				userByPair[k] = uid
				needPrincipal = true
			}
		}
		if needPrincipal {
			principalAgents, err := lookupUniquePrincipalAgents(ctx, db)
			if err != nil {
				return err
			}
			for k, uid := range userByPair {
				if aid := principalAgents[uid]; aid != "" {
					agentByPair[k] = aid
				}
			}
		}
		for _, it := range targets {
			if aid := agentByPair[[2]string{it.DatasetID, strings.TrimSpace(it.SessionID)}]; aid != "" {
				it.AgentID = aid
			}
		}
	}
	var agentIDs []string
	for i := range items {
		if items[i].AgentID != "" && items[i].AgentKind == "" {
			agentIDs = append(agentIDs, items[i].AgentID)
		}
	}
	if len(agentIDs) > 0 {
		kinds, err := lookupAgentKinds(ctx, db, agentIDs)
		if err != nil {
			return err
		}
		for i := range items {
			if items[i].AgentID != "" && items[i].AgentKind == "" {
				items[i].AgentKind = kinds[items[i].AgentID]
			}
		}
	}
	return nil
}
