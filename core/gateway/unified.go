package gateway

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/gateway/mcp"
	"github.com/zwhu/memlane/core/hooks"
)

func (s *Server) unifiedIngest(w http.ResponseWriter, r *http.Request, agent domain.Agent) {
	var req captureRequest
	if !decodeJSONObject(w, r, s.cfg.MaxBodyBytes, &req, decodeIngestJSON) {
		return
	}
	ctx := r.Context()
	store := s.cfg.Unified
	if req.SessionID == "" {
		req.SessionID = req.SourceMeta.SessionID
	}
	p, err := store.ResolveGatewayProject(ctx, req.ProjectID, req.Workspace, sessionBindingKey(agent.ID, req.SessionID), req.SessionID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) && req.ProjectID == "" && req.Workspace != "" {
			s.ObserveUnassociatedWorkspace(ctx, agent, req.Workspace, "hook_ingest")
			err = domain.ErrForbidden
		}
		writeDomainError(w, err)
		return
	}
	acl, _, err := store.GatewayAccess(ctx, p.ID, p.DatasetID, agent.ID)
	automatic := req.Mode != "manual" && !strings.EqualFold(r.Header.Get("X-Memlane-Capture-Mode"), "manual")
	if errors.Is(err, domain.ErrForbidden) || err == nil && acl.Access != domain.AccessMaintain {
		s.recordHookError(agent.ID, "ingest", "project_write_denied", "dataset_write_denied", p.ID)
		writeError(w, 403, "dataset_write_denied", "project maintain access required")
		return
	}
	if err == nil && automatic && !acl.CanCapture {
		s.recordHookError(agent.ID, "ingest", "project_disabled", "capture_paused", p.ID)
		err = domain.ErrForbidden
	}
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if req.Kind == "" {
		req.Kind = engine.IngestKindCaptureQA
	}
	var content any
	decoder := json.NewDecoder(strings.NewReader(string(req.Content)))
	decoder.UseNumber()
	if strings.TrimSpace(req.SessionID) == "" || decoder.Decode(&content) != nil {
		writeDomainError(w, domain.ErrInvalidArgument)
		return
	}
	fields, _ := content.(map[string]any)
	switch req.Kind {
	case engine.IngestKindDocument:
		body, ok := content.(string)
		if !ok || strings.TrimSpace(body) == "" {
			writeDomainError(w, domain.ErrInvalidArgument)
			return
		}
	case engine.IngestKindCaptureQA, engine.IngestKindCaptureTrace:
		if fields == nil || !validArchiveContent(req.Kind, fields) {
			writeDomainError(w, domain.ErrInvalidArgument)
			return
		}
	default:
		writeDomainError(w, domain.ErrInvalidArgument)
		return
	}
	if req.ExtractMode != "" && req.ExtractMode != captureExtractDefault {
		writeEngineError(w, engine.ErrUnsupportedCapability)
		return
	}
	if req.Kind == engine.IngestKindCaptureTrace {
		if automatic && hooks.IsSelfCaptureTool(traceTool(fields)) {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "accepted": false, "status": "skipped_self_tool"})
			return
		}
		if automatic {
			defaults, err := store.GetRegistryDefaults(ctx)
			if err != nil {
				writeDomainError(w, err)
				return
			}
			if !acl.CanAutoProcess || !computeToolGraphSettings(defaults.ToolGraphJSON, &p.ToolGraphJSON).Effective {
				writeTraceSkip(w, traceSkipPolicy)
				return
			}
		}
		normalized := maps.Clone(fields)
		command, uncertainExit := normalizeTraceAdmission(req, normalized, agent.Kind)
		hostMatches := req.Host == "" || traceAdmissionHost(req.Host) == traceAdmissionHost(agent.Kind)
		if automatic && hostMatches && lowSignalAutoTrace(agent.Kind, normalized, command, uncertainExit) {
			writeTraceSkip(w, traceSkipLowSignal)
			return
		}
		credentials := req
		credentials.Kind = engine.IngestKindCaptureQA
		if s.filterCapture(w, ctx, credentials, agent, p, tracePrivacySupplements(normalized, hookTraceObservation(req, agent.Kind), command)) {
			return
		}
	}
	if s.filterCapture(w, ctx, req, agent, p, content) {
		return
	}
	credentials := req
	credentials.Kind = engine.IngestKindCaptureQA
	if s.filterCapture(w, ctx, credentials, agent, p, []any{req.SourceMeta.ExternalMetadata, req.SourceMeta.ContextDate, req.SourceMeta.NodeSet, req.UserID, req.ParentSessionID, req.SubagentRole, req.SessionID, req.MessageID}) {
		return
	}
	req.Content, err = json.Marshal(content)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	req.EngineUserID = req.UserID
	task, key, purpose, deduplicated, err := s.enqueueUnifiedCapture(ctx, req, agent, p, fields, automatic)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	s.clearHookErrorForProjectAgent(p.ID, agent.ID)
	status := http.StatusAccepted
	if deduplicated {
		status = http.StatusOK
	} else {
		s.PublishEvent("session_updated", p.ID, p.DatasetID)
		s.PublishEvent("queue_updated", p.ID, p.DatasetID)
	}
	if purpose == "archive_only" {
		archiveID, err := store.CaptureArchiveID(ctx, task, agent.ID)
		if err != nil {
			writeDomainError(w, err)
			return
		}
		writeJSON(w, status, map[string]any{"ok": true, "accepted": true, "archived": true, "archive_id": archiveID,
			"status": "archived_only", "task_id": task, "capture_key": key, "dataset_id": p.DatasetID, "project_id": p.ID,
			"delivery_purpose": purpose, "deduplicated": deduplicated})
		return
	}
	writeJSON(w, status, map[string]any{"ok": true, "accepted": true, "archived": true, "task_id": task, "inbox_id": task,
		"capture_key": key, "dataset_id": p.DatasetID, "project_id": p.ID, "delivery_purpose": purpose, "deduplicated": deduplicated})
}

func (s *Server) enqueueUnifiedCapture(ctx context.Context, req captureRequest, agent domain.Agent, p domain.Project,
	fields map[string]any, automatic bool) (task, key, purpose string, deduplicated bool, err error) {
	req.SourceMeta.SessionID = req.SessionID
	req.UserID = firstNonEmptyString(agent.PrincipalID, agent.ID)
	req.IdempotencyKey = firstNonEmptyString(req.CaptureKey, req.IdempotencyKey, req.MessageID)
	if req.SourceMeta.ExternalMetadata == nil {
		req.SourceMeta.ExternalMetadata = map[string]any{}
	}
	req.SourceMeta.ExternalMetadata["agent_id"] = agent.ID
	newTask := rand.Text()
	key = tupleDigest(agent.ID, p.DatasetID, req.SessionID, string(req.Kind), firstNonEmptyString(req.IdempotencyKey, newTask))
	req.IdempotencyKey = key
	payload, err := json.Marshal(req.inboxPayload)
	if err != nil {
		return "", "", "", false, err
	}
	metadata := map[string]any{"automatic": automatic, "engine_user_id": req.EngineUserID, "message_id": req.MessageID,
		"archive_parent_id": req.ParentSessionID, "archive_subagent_role": req.SubagentRole}
	admitted := domain.NowUTCMicro()
	metadata["capture_created_at"] = admitted
	eventAt := admitted
	if stamp, err := time.Parse(time.RFC3339Nano, stringField(fields, "time")); err == nil {
		eventAt = domain.FormatUTCMicro(stamp)
	}
	if title, ok := fields["question"].(string); req.Kind == engine.IngestKindCaptureQA && ok && strings.TrimSpace(title) != "" {
		metadata["archive_title"] = strings.TrimSpace(title)
	}
	meta, err := json.Marshal(metadata)
	if err != nil {
		return "", "", "", false, err
	}
	purpose = "qa"
	switch req.Kind {
	case engine.IngestKindCaptureTrace:
		purpose = "tool_evidence"
	case engine.IngestKindDocument:
		purpose = "document"
	}
	auxiliary := ""
	if req.Kind == engine.IngestKindCaptureQA && traceAdmissionHost(agent.Kind) == hooks.HostCodex &&
		req.ParentSessionID == "" && req.SubagentRole == "" {
		auxiliary = codexAuxiliaryRule(stringField(fields, "question"), stringField(fields, "answer"))
		if auxiliary != "" {
			known, err := s.cfg.Unified.KnownCaptureSource(ctx, p.DatasetID, req.SessionID)
			if err != nil {
				return "", "", "", false, err
			}
			if known {
				auxiliary = ""
			}
		}
	}
	m := domain.UnifiedMessage{AuxiliaryKind: auxiliary, TaskID: newTask, CaptureKey: key, NativeIdempotencyKey: key, DatasetID: p.DatasetID, ProjectID: p.ID,
		SessionID: req.SessionID, AgentID: agent.ID, UserID: req.UserID, Kind: string(req.Kind), DeliveryPurpose: purpose,
		ArchiveState: "available", ExtractPhase: "awaiting_capture", PayloadJSON: string(payload), MetaJSON: string(meta),
		EventAt: eventAt}
	task, purpose, err = s.cfg.Unified.EnqueueGatewayCaptureWithPurpose(ctx, m, automatic)
	if err == nil {
		s.inbox.Notify()
	}
	return task, key, purpose, task != newTask, err
}

func (s *Server) unifiedKnowledge(w http.ResponseWriter, r *http.Request) {
	if !s.management(w, r) {
		return
	}
	if r.URL.Query().Has("recall_agent_id") || r.URL.Query().Has("recall_event_id") {
		s.unifiedRecalledKnowledge(w, r)
		return
	}
	s.knowledge(w, r)
}

func (s *Server) unifiedRecalledKnowledge(w http.ResponseWriter, r *http.Request) {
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
	err := snapshotDB(ctx, s.cfg.Store.Reader(), func(tx *sql.Tx) error {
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

func unifiedCatalogItem(project string, row domain.UnifiedMemoryPageRow) catalogItem {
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

func (s *Server) unifiedHealth(w http.ResponseWriter, r *http.Request) {
	if !s.management(w, r) {
		return
	}
	inbox, err := s.inbox.Summary(r.Context(), "")
	if err != nil {
		writeDomainError(w, err)
		return
	}
	health := s.engineHealth(r.Context())
	ok := health.OK
	status := "ready"
	if !ok {
		status = "degraded"
	}
	daemonMap, _, _, _ := s.inspectDaemonEngine(r.Context())
	writeJSON(w, 200, map[string]any{"ok": ok, "gateway_ok": true, "gateway_ready": true, "engine_ok": ok, "engine_ready": ok,
		"owner_pid": resolveOwnerPID(daemonMap), "status": status, "uptime_seconds": s.uptime(), "inbox": inbox,
		"setup_required": ok && health.Mode == engine.HealthModeSetupReady})
}

func (s *Server) unifiedProjectViews(ctx context.Context) ([]projectView, error) {
	projects, err := s.cfg.Unified.ListProjects(ctx)
	if err != nil {
		return nil, err
	}
	views := make([]projectView, 0, len(projects))
	for _, project := range projects {
		view, err := s.projectView(ctx, project)
		if err != nil {
			return nil, err
		}
		views = append(views, view)
	}
	return views, nil
}

func (s *Server) unifiedOverview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	views, err := s.unifiedProjectViews(ctx)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	out := overviewSnapshot{Generation: catalogGeneration, LocalTZName: localZone(time.Now()), Projects: make([]projectSummary, 0, len(views)),
		DayBuckets: []dayBucket{}, RecentItems: []catalogItem{}, RecallEvents: []overviewRecall{}, RecallStats: []overviewRecallStat{},
		Searches: s.searches.recent(20)}
	for _, view := range views {
		out.Projects = append(out.Projects, view.projectSummary)
		out.TotalKnowledge += view.KnowledgeCount
		out.TotalRaw += view.RawDocCount + view.SessionCount
	}
	if common, err := s.cfg.Store.GetCommonConfig(ctx); err == nil {
		out.Common = &projectSummary{ProjectID: common.ID, Name: common.Name, DatasetID: common.DatasetID}
		if err := catalogCounts(ctx, s.cfg.Store.Reader(), common.DatasetID, out.Common); err != nil {
			writeDomainError(w, err)
			return
		}
		out.TotalKnowledge += out.Common.KnowledgeCount
		out.TotalRaw += out.Common.RawDocCount
	} else if !errors.Is(err, domain.ErrNotFound) {
		writeDomainError(w, err)
		return
	}
	now := time.Now()
	days := parseLimit(r.URL.Query().Get("days"), 365, 3650)
	heatmap, err := s.cfg.Unified.MemoryHeatmap(ctx, now.AddDate(0, 0, 1-days).Format(time.DateOnly), now.AddDate(0, 0, 1).Format(time.DateOnly))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	for day, count := range heatmap {
		out.DayBuckets = append(out.DayBuckets, dayBucket{Day: day, Count: count})
	}
	sort.Slice(out.DayBuckets, func(i, j int) bool { return out.DayBuckets[i].Day < out.DayBuckets[j].Day })
	recent, err := s.cfg.Unified.ListMemoryPage(ctx, "recent", "", nil, parseLimit(r.URL.Query().Get("recent_limit"), 20, 50))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	projects := make(map[string]string, len(views))
	for _, view := range views {
		projects[view.DatasetID] = view.ProjectID
	}
	if out.Common != nil {
		projects[out.Common.DatasetID] = out.Common.ProjectID
	}
	for _, row := range recent {
		if project := projects[row.DatasetID]; project != "" {
			out.RecentItems = append(out.RecentItems, unifiedCatalogItem(project, row))
		}
	}
	err = snapshotDB(ctx, s.cfg.Store.Reader(), func(tx *sql.Tx) error {
		if err := backfillCatalogItemAgents(ctx, tx, out.RecentItems); err != nil {
			return err
		}
		return out.loadRecall(ctx, tx, parseLimit(r.URL.Query().Get("recall_limit"), 20, 50))
	})
	if err != nil {
		writeDomainError(w, err)
		return
	}
	out.Inbox, err = s.inbox.Summary(ctx, "")
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, 200, out)
}

func (s *Server) unifiedGraph(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := firstNonEmptyString(r.PathValue("id"), r.URL.Query().Get("project_id"))
	ds := r.URL.Query().Get("dataset_id")
	if id != "" {
		p, err := s.cfg.Unified.GetProject(ctx, id)
		if err != nil {
			writeDomainError(w, err)
			return
		}
		if ds == "" {
			ds = p.DatasetID
		} else if ds != p.DatasetID && ds != p.CodeDatasetID {
			writeDomainError(w, domain.ErrForbidden)
			return
		}
	}
	managed, err := s.cfg.Unified.IsManagedProjectDataset(ctx, ds)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if !managed {
		writeDomainError(w, domain.ErrForbidden)
		return
	}
	out, err := s.cfg.Engine.Graph(ctx, engine.GraphRequest{Scope: engine.Scope{DatasetID: ds}, Filter: r.URL.Query().Get("filter")})
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": out.OK, "dataset_id": ds, "nodes": append([]engine.GraphNode{}, out.Nodes...),
		"edges": append([]engine.GraphEdge{}, out.Edges...), "color_maps": out.ColorMaps})
}

func unifiedUnsupported(w http.ResponseWriter, _ *http.Request) {
	writeEngineError(w, engine.ErrUnsupportedCapability)
}

func (s *Server) unifiedHandlers() map[string]http.HandlerFunc {
	if s.cfg.Unified == nil {
		return nil
	}
	handlers := map[string]http.HandlerFunc{
		"POST /ingest":                             s.agentOnly(s.unifiedIngest),
		"POST /recall":                             s.agentOnly(s.recall),
		"POST /session-end":                        s.agentOnly(s.unifiedSessionEnd),
		"GET /api/search":                          s.search,
		"POST /api/search":                         s.search,
		"GET /v1/search/metadata":                  s.search,
		"GET /api/knowledge/{ds}/{doc}":            s.document,
		"GET /api/knowledge/{ds}/{doc}/body":       s.document,
		"GET /v1/knowledge/recall-events":          s.recallEvents,
		"GET /v1/knowledge/recalls":                s.knowledgeRecalls,
		"GET /v1/knowledge/recall-counts":          s.knowledgeRecalls,
		"GET /api/common":                          s.commonList,
		"GET /v1/common/knowledge":                 s.commonList,
		"GET /api/knowledge":                       s.unifiedKnowledge,
		"PUT /api/projects/{id}/acl":               s.projectACL,
		"PUT /api/projects/{id}/acl/{agent_id}":    s.projectACL,
		"PUT /v1/projects/{id}/overrides":          s.projectACL,
		"DELETE /api/projects/{id}/acl/{agent_id}": s.projectACL,
	}
	for path, handler := range map[string]http.HandlerFunc{
		"/health": s.unifiedHealth, "/completion/health": s.completionHealth, "/capabilities": s.capabilities, "/runtime/monitor": s.monitor,
		"/overview/bootstrap": s.unifiedOverview, "/search/recent": s.searchRecent, "/overview/first-memory": s.firstMemory, "/projects": s.listProjects, "/projects/{id}": s.getProject,
		"/linkable-datasets": s.listLinkableDatasets, "/discovered-workspaces": s.listDiscoveredWorkspaces,
		"/projects/{id}/knowledge": s.unifiedKnowledge, "/projects/{id}/graph": s.unifiedGraph, "/graph": s.unifiedGraph,
		"/projects/{id}/filtered-captures": s.listFilteredCaptures, "/raw-records": s.rawRecords, "/projects/{id}/raw-records": s.rawRecords,
		"/agents": s.listAgents, "/connections": s.listConnections, "/connections/{id}/preview": s.previewConnection,
		"/projects/{id}/tool-graph/preview": s.previewToolGraph, "/projects/{id}/tool-graph/{operation}": s.getToolGraphJob,
		"/raw-records/session-history": s.rawSessionHistory, "/raw-records/session-message": s.rawSessionMessage,
		"/generation/agent-models": s.agentModels, "/generation": s.generation, "/generation/state": s.generation, "/generation/snapshot": s.generation,
	} {
		for _, prefix := range []string{"/api", "/v1"} {
			handlers["GET "+prefix+path] = handler
		}
	}
	for _, prefix := range []string{"/api", "/v1"} {
		handlers["POST "+prefix+"/agents"] = s.connectAgent
		handlers["POST "+prefix+"/agents/{id}/retire"] = s.retireAgent
		handlers["POST "+prefix+"/connections/{id}/prepare"] = s.prepareConnection
		handlers["POST "+prefix+"/connections/{id}/activate"] = s.activateConnection
		handlers["POST "+prefix+"/connections/{id}/review"] = s.reviewConnection
		handlers["POST "+prefix+"/connections/{id}/repair-trae-hooks"] = s.repairTraeHooks
		handlers["PUT "+prefix+"/tool-graph/settings"] = s.updateToolGraphSettings
		handlers["PUT "+prefix+"/projects/{id}/tool-graph/settings"] = s.updateToolGraphSettings
		handlers["POST "+prefix+"/projects/{id}/tool-graph"] = s.startToolGraph
		handlers["DELETE "+prefix+"/projects/{id}/tool-graph/{operation}"] = s.cancelToolGraphJob
		handlers["POST "+prefix+"/projects"] = s.createProject
		handlers["PATCH "+prefix+"/projects/{id}"] = s.updateProject
		handlers["PUT "+prefix+"/projects/{id}/name"] = s.updateProject
		handlers["PUT "+prefix+"/projects/{id}/auto-capture"] = s.toggleCapture
		handlers["PUT "+prefix+"/defaults"] = s.updateDefaults
		handlers["POST "+prefix+"/projects/{id}/aliases"] = s.addAlias
		handlers["DELETE "+prefix+"/projects/{id}"] = s.deleteProject
		handlers["GET "+prefix+"/datasets/{ds}/documents/{doc}"] = s.document
		handlers["GET "+prefix+"/datasets/{ds}/documents/{doc}/body"] = s.document
		handlers["GET "+prefix+"/datasets/{ds}/sessions/{sid}"] = s.session
		handlers["GET "+prefix+"/projects/{id}/raw-records/sessions/{sid}/children"] = s.rawRecords
		handlers["GET "+prefix+"/projects/{id}/raw-records/sessions/{sid}"] = s.rawSessionCleanup
		handlers["DELETE "+prefix+"/projects/{id}/raw-records/sessions/{sid}"] = s.rawSessionCleanup
		handlers["POST "+prefix+"/projects/{id}/raw-records/sessions/{sid}/extract-qa"] = s.extractArchivedQA
		handlers["POST "+prefix+"/projects/{id}/retry"] = s.projectRetryHandler(s.inbox.RetryFailed, false)
		handlers["POST "+prefix+"/projects/{id}/retry-failures"] = s.projectRetryHandler(s.inbox.retryKnownFailures, true)
		handlers["POST "+prefix+"/projects/{id}/reconcile-extractions"] = s.projectRetryHandler(s.inbox.reconcileUnknownExtractions, true)
		handlers["POST "+prefix+"/projects/{id}/dismiss-extraction-reminder"] = s.dismissProjectExtractionReminder
	}
	return handlers
}

func (s *Server) unifiedSessionEnd(w http.ResponseWriter, r *http.Request, agent domain.Agent) {
	var req sessionEndRequest
	if !decodeJSON(w, r, s.cfg.MaxBodyBytes, &req) {
		return
	}
	ctx := r.Context()
	if strings.TrimSpace(req.SessionID) == "" {
		writeDomainError(w, domain.ErrInvalidArgument)
		return
	}
	p, err := s.cfg.Unified.ResolveGatewayProject(ctx, req.ProjectID, req.Workspace, sessionBindingKey(agent.ID, req.SessionID), req.SessionID)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	manual := req.Mode == "manual" || strings.EqualFold(r.Header.Get("X-Memlane-Capture-Mode"), "manual")
	if err := s.cfg.Unified.EndGatewaySession(ctx, p, agent.ID, firstNonEmptyString(agent.PrincipalID, agent.ID), req.SessionID, !manual); err != nil {
		writeDomainError(w, err)
		return
	}
	s.inbox.Notify()
	writeJSON(w, 202, map[string]any{"ok": true, "accepted": true, "project_id": p.ID, "dataset_id": p.DatasetID})
}

type unifiedRememberService struct{ server *Server }

func (m unifiedRememberService) Remember(ctx context.Context, in mcp.RememberRequest) (mcp.RememberResult, error) {
	if in.Kind == engine.IngestKindMemory {
		return m.rememberMemory(ctx, in)
	}
	session := in.SessionID
	if session == "" {
		session = "mcp:" + tupleDigest(in.Agent.ID, in.IdempotencyKey)
	}
	content := in.Content
	if raw, ok := content.(json.RawMessage); ok {
		decoder := json.NewDecoder(strings.NewReader(string(raw)))
		decoder.UseNumber()
		if err := decoder.Decode(&content); err != nil {
			return mcp.RememberResult{}, domain.ErrInvalidArgument
		}
	}
	fields, _ := content.(map[string]any)
	if in.Kind != engine.IngestKindDocument && !validArchiveContent(in.Kind, fields) {
		return mcp.RememberResult{}, domain.ErrInvalidArgument
	}
	if in.Automatic && in.Kind == engine.IngestKindCaptureTrace {
		store := m.server.cfg.Unified
		acl, _, err := store.GatewayAccess(ctx, in.Project.ID, in.Project.DatasetID, in.Agent.ID)
		if err != nil {
			return mcp.RememberResult{}, err
		}
		defaults, err := store.GetRegistryDefaults(ctx)
		if err != nil {
			return mcp.RememberResult{}, err
		}
		if hooks.IsSelfCaptureTool(traceTool(fields)) || !acl.CanAutoProcess || !computeToolGraphSettings(defaults.ToolGraphJSON, &in.Project.ToolGraphJSON).Effective {
			return mcp.RememberResult{OK: true, Status: "skipped", DatasetID: in.Project.DatasetID}, nil
		}
		normalized := maps.Clone(fields)
		req := captureRequest{Kind: in.Kind, Host: in.Agent.Kind}
		command, uncertain := normalizeTraceAdmission(req, normalized, in.Agent.Kind)
		if lowSignalAutoTrace(in.Agent.Kind, normalized, command, uncertain) {
			return mcp.RememberResult{OK: true, Status: "skipped", DatasetID: in.Project.DatasetID}, nil
		}
	}
	for _, content := range []any{content, in.RawContent, []any{in.Metadata, in.ContextDate, in.MessageID, session, in.UserID}} {
		if raw, ok := content.(json.RawMessage); ok {
			if err := json.Unmarshal(raw, &content); err != nil {
				return mcp.RememberResult{}, domain.ErrInvalidArgument
			}
		}
		if result := hooks.EvaluateCaptureFilter(hooks.CaptureFilterInput{Host: in.Agent.Kind, Kind: string(in.Kind), Content: content}); result.Blocked {
			_, err := m.server.cfg.Unified.RecordCaptureFilterEvent(ctx, domain.CaptureFilterEvent{
				ProjectID: in.Project.ID, AgentID: in.Agent.ID, SessionID: safeFilterSessionID(session), HostKind: result.HostKind, ToolName: result.ToolName,
				Rule: result.Rule, Category: result.Category, Source: result.Source, Reason: result.Reason, NextAction: result.NextAction})
			return mcp.RememberResult{Status: "filtered", DatasetID: in.Project.DatasetID}, err
		}
	}
	payload, err := json.Marshal(in.Content)
	if err != nil {
		return mcp.RememberResult{}, domain.ErrInvalidArgument
	}
	req := captureRequest{hookScope: hookScope{SessionID: session}, Kind: in.Kind, MessageID: in.MessageID,
		inboxPayload: inboxPayload{Content: payload, EngineUserID: in.UserID, IdempotencyKey: in.IdempotencyKey,
			SourceMeta: engine.SourceMeta{ContextDate: in.ContextDate, ExternalMetadata: in.Metadata}}}
	task, key, _, deduplicated, err := m.server.enqueueUnifiedCapture(ctx, req, in.Agent, in.Project, fields, in.Automatic)
	if err != nil {
		return mcp.RememberResult{}, err
	}
	return mcp.RememberResult{OK: true, Status: "pending", TaskID: task, IdempotencyKey: key, DatasetID: in.Project.DatasetID, Deduplicated: deduplicated}, nil
}

func (m unifiedRememberService) LookupTask(ctx context.Context, agent domain.Agent, task string) (mcp.TaskStatusResult, error) {
	row, err := m.server.cfg.Unified.GatewayTask(ctx, agent.ID, task)
	if err != nil {
		return mcp.TaskStatusResult{}, err
	}
	return mcp.TaskStatusResult{OK: true, TaskID: row.TaskID, ProjectID: row.ProjectID, DatasetID: row.DatasetID,
		Status: row.CapturePhase, Saved: row.CapturePhase == "saved", EntryID: row.EntryID, DocumentID: row.DocumentID,
		IdempotencyKey: row.Key, UpdatedAt: row.UpdatedAt, LastError: row.ErrorCode}, nil
}
