package gateway

import (
	"context"
	"crypto/rand"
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
		writeDomainError(w, err)
		return
	}
	acl, _, err := store.GatewayAccess(ctx, p.ID, p.DatasetID, agent.ID)
	automatic := req.Mode != "manual" && !strings.EqualFold(r.Header.Get("X-Memlane-Capture-Mode"), "manual")
	if err == nil && (acl.Access != domain.AccessMaintain || automatic && !acl.CanCapture) {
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
	status := http.StatusAccepted
	if deduplicated {
		status = http.StatusOK
	} else {
		s.PublishEvent("session_updated", p.ID, p.DatasetID)
		s.PublishEvent("queue_updated", p.ID, p.DatasetID)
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
		EventAt: domain.NowUTCMicro()}
	task, purpose, err = s.cfg.Unified.EnqueueGatewayCaptureWithPurpose(ctx, m, automatic)
	if err == nil {
		s.inbox.Notify()
	}
	return task, key, purpose, task != newTask, err
}

func (s *Server) unifiedRecall(w http.ResponseWriter, r *http.Request, agent domain.Agent) {
	var req recallRequest
	if !decodeJSON(w, r, s.cfg.MaxBodyBytes, &req) {
		return
	}
	ctx := r.Context()
	store := s.cfg.Unified
	mode, valid := resolveRecallMode(req.Mode, req.Kind, req.Scope)
	query := strings.TrimSpace(firstNonEmptyString(req.Query, req.Q))
	if req.Channel == "" {
		req.Channel = "automatic"
	}
	if query == "" || !valid || (req.Channel != "automatic" && req.Channel != "explicit") {
		writeDomainError(w, domain.ErrInvalidArgument)
		return
	}
	p, err := store.ResolveGatewayProject(ctx, req.ProjectID, req.Workspace, sessionBindingKey(agent.ID, req.SessionID), req.SessionID)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	authorized := func() error {
		acl, _, err := store.GatewayAccess(ctx, p.ID, p.DatasetID, agent.ID)
		if err == nil && acl.Access != domain.AccessRead && acl.Access != domain.AccessMaintain {
			return domain.ErrForbidden
		}
		return err
	}
	if err := authorized(); err != nil {
		writeDomainError(w, err)
		return
	}
	searchCtx, cancel := context.WithTimeout(ctx, s.cfg.SearchTimeout)
	defer cancel()
	scopes := []engine.Scope{{DatasetID: p.DatasetID}}
	out, err := s.cfg.Engine.Search(searchCtx, engine.SearchRequest{Scopes: scopes, Query: query, Mode: mode, Limit: req.Limit, Filters: engine.SearchFilters{Kind: req.Kind}})
	if err != nil {
		writeEngineError(w, err)
		return
	}
	if err := authorized(); err != nil {
		writeDomainError(w, err)
		return
	}
	event := domain.RecallEventInput{AgentID: agent.ID, EventID: rand.Text(), Channel: req.Channel, Queries: []string{query}}
	for _, hit := range out.Hits {
		event.Hits = append(event.Hits, domain.RecallHit{DatasetID: hit.DatasetID, DocumentID: hit.DocumentID})
	}
	if _, err := store.RecordRecallQuery(ctx, event); err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "event_id": event.EventID, "channel": req.Channel, "mode": mode, "hits": out.Hits,
		"context": formatRecallContext(out.Hits, out.GraphContext, recallFormatOptions{SessionID: req.SessionID, Channel: req.Channel})})
}

func (s *Server) unifiedKnowledge(w http.ResponseWriter, r *http.Request) {
	if !s.management(w, r) {
		return
	}
	ctx := r.Context()
	p, err := s.cfg.Unified.GetProject(ctx, r.PathValue("id"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	q := r.URL.Query()
	limit := parseLimit(q.Get("limit"), 30, 100)
	view := "project_date"
	switch q.Get("sort") {
	case "", "date":
	case "recall":
		view = "project_recall"
	default:
		writeDomainError(w, domain.ErrInvalidArgument)
		return
	}
	binding := cursorBinding{Endpoint: "unified-project-knowledge", Dataset: p.DatasetID, Sort: view}
	var after *domain.UnifiedPageCursor
	if token := q.Get("cursor"); token != "" {
		values, err := s.cursors.decode(binding, token, 4)
		if err != nil {
			writeDomainError(w, err)
			return
		}
		sortKey, sortErr := strconv.ParseInt(values[2], 10, 64)
		recall, recallErr := strconv.Atoi(values[3])
		if sortErr != nil || recallErr != nil {
			writeDomainError(w, domain.ErrInvalidArgument)
			return
		}
		after = &domain.UnifiedPageCursor{ID: values[0], EffectiveDate: values[1], SortKey: sortKey, RecallTotal: recall, DatasetID: p.DatasetID}
	}
	rows, err := s.cfg.Unified.ListMemoryPage(ctx, view, p.DatasetID, after, limit+1)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	out := pageResult[catalogItem]{Items: make([]catalogItem, 0, min(limit, len(rows))), HasMore: len(rows) > limit}
	for _, row := range rows[:min(len(rows), limit)] {
		out.Items = append(out.Items, unifiedCatalogItem(p.ID, row))
	}
	if out.HasMore {
		last := rows[limit-1]
		out.NextCursor = s.cursors.encode(binding, []string{last.ID, last.EffectiveDate, strconv.FormatInt(last.SortKey, 10), strconv.Itoa(last.RecallTotal)})
	}
	writeJSON(w, 200, out)
}

func unifiedCatalogItem(project string, row domain.UnifiedMemoryPageRow) catalogItem {
	return catalogItem{ProjectID: project, DatasetID: row.DatasetID, DocID: row.ID, DocumentID: row.ID,
		Title: row.Title, DocName: row.Title, DocLabel: row.Title, Kind: row.Kind, EffectiveDate: row.EffectiveDate, RecallCount: row.RecallTotal}
}

func (s *Server) unifiedRawRecords(w http.ResponseWriter, r *http.Request) {
	if !s.management(w, r) {
		return
	}
	ctx := r.Context()
	id := firstNonEmptyString(r.PathValue("id"), r.URL.Query().Get("project_id"))
	rows, err := s.cfg.Unified.ListGatewaySessions(ctx, id)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		writeDomainError(w, err)
		return
	}
	items := make([]rawItem, 0, len(rows))
	for _, row := range rows {
		items = append(items, rawItem{ProjectID: row.ProjectID, DatasetID: row.DatasetID, SessionID: row.ID, AgentID: row.AgentID,
			UserID: row.UserID, Kind: "session", Title: row.Title, Label: row.Title, IsTopLevel: true, Archived: true,
			MsgCount: row.MessageCount, ToolCalls: row.ToolCount, ChildCount: row.ChildCount})
	}
	writeJSON(w, 200, pageResult[rawItem]{Items: items})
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

func (s *Server) unifiedProjectView(ctx context.Context, p domain.Project) (projectView, error) {
	view := projectView{ID: p.ID, DatasetName: p.DatasetName, CodeDatasetID: p.CodeDatasetID, CodeEnabled: p.CodeEnabled,
		Status: p.Status, Aliases: p.Aliases, projectSummary: projectSummary{ProjectID: p.ID, Name: p.Name, DatasetID: p.DatasetID,
			AutoCapture: p.AutoCapture, AutoCaptureVersion: p.AutoCaptureVersion}}
	var err error
	view.KnowledgeCount, view.RawDocCount, view.SessionCount, err = s.cfg.Unified.GatewayProjectCounts(ctx, p.DatasetID)
	return view, err
}

func (s *Server) unifiedProjectViews(ctx context.Context) ([]projectView, error) {
	projects, err := s.cfg.Unified.ListProjects(ctx)
	if err != nil {
		return nil, err
	}
	views := make([]projectView, 0, len(projects))
	for _, project := range projects {
		view, err := s.unifiedProjectView(ctx, project)
		if err != nil {
			return nil, err
		}
		views = append(views, view)
	}
	return views, nil
}

func (s *Server) unifiedProjects(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	views, err := s.unifiedProjectViews(ctx)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	agents, err := s.cfg.Unified.ListAgents(ctx, false)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	public := make([]agentView, 0, len(agents))
	for _, agent := range agents {
		public = append(public, publicAgent(agent))
	}
	defaults, err := s.cfg.Unified.GetRegistryDefaults(ctx)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"projects": views, "agents": public, "tool_graph": computeToolGraphSettings(defaults.ToolGraphJSON, nil),
		"revision": defaults.Revision, "defaults": map[string]any{"access": defaults.Access, "capture": defaults.Capture, "auto_process": defaults.AutoProcess}})
}

func (s *Server) unifiedProject(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, err := s.cfg.Unified.GetProject(ctx, r.PathValue("id"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	view, err := s.unifiedProjectView(ctx, p)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, 200, view)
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
	now := time.Now()
	days := parseLimit(r.URL.Query().Get("days"), 365, 3650)
	heatmap, err := s.cfg.Unified.MemoryHeatmap(ctx, now.AddDate(0, 0, 1-days).Format(time.DateOnly), now.Format(time.DateOnly))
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
	for _, row := range recent {
		if project := projects[row.DatasetID]; project != "" {
			out.RecentItems = append(out.RecentItems, unifiedCatalogItem(project, row))
		}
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
		"POST /ingest":            s.agentOnly(s.unifiedIngest),
		"POST /recall":            s.agentOnly(s.unifiedRecall),
		"POST /session-end":       s.agentOnly(s.unifiedSessionEnd),
		"GET /api/search":         s.search,
		"POST /api/search":        s.search,
		"GET /v1/search/metadata": s.search,
	}
	for path, handler := range map[string]http.HandlerFunc{
		"/health": s.unifiedHealth, "/capabilities": s.capabilities, "/runtime/monitor": s.unifiedMonitor,
		"/overview/bootstrap": s.unifiedOverview, "/projects": s.unifiedProjects, "/projects/{id}": s.unifiedProject,
		"/projects/{id}/knowledge": s.unifiedKnowledge, "/projects/{id}/graph": s.unifiedGraph, "/graph": s.unifiedGraph,
		"/projects/{id}/filtered-captures": s.listFilteredCaptures, "/raw-records": s.unifiedRawRecords, "/projects/{id}/raw-records": s.unifiedRawRecords, "/agents": s.listAgents,
		"/raw-records/session-history": s.unifiedRawSessionHistory, "/raw-records/session-message": s.rawSessionMessage,
		"/generation/agent-models": s.agentModels, "/generation": s.generation, "/generation/state": s.generation, "/generation/snapshot": s.generation,
	} {
		for _, prefix := range []string{"/api", "/v1"} {
			handlers["GET "+prefix+path] = handler
		}
	}
	return handlers
}

func (s *Server) unifiedMonitor(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	queues, err := s.cfg.Unified.MonitorProjectQueues(ctx)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	inbox, err := s.inbox.Summary(ctx, "")
	if err != nil {
		writeDomainError(w, err)
		return
	}
	health := s.engineHealth(ctx)
	state := "ready"
	if !health.OK {
		state = "degraded"
	}
	daemon, _, _, _ := s.inspectDaemonEngine(ctx)
	writeJSON(w, 200, map[string]any{"ok": health.OK, "status": state, "engine": health, "daemon": daemon, "inbox": inbox, "project_queues": queues})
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

func (s *Server) unifiedSearch(w http.ResponseWriter, r *http.Request, in searchInput) {
	ctx := r.Context()
	projects, err := s.cfg.Unified.ListProjects(ctx)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	scopes := make([]engine.Scope, 0, len(projects))
	byDataset := make(map[string]string, len(projects))
	for _, p := range projects {
		if (in.ProjectID == "" || in.ProjectID == p.ID) && (in.DatasetID == "" || in.DatasetID == p.DatasetID) {
			scopes = append(scopes, engine.Scope{DatasetID: p.DatasetID})
			byDataset[p.DatasetID] = p.ID
		}
	}
	if len(scopes) == 0 && (in.ProjectID != "" || in.DatasetID != "") {
		writeDomainError(w, domain.ErrForbidden)
		return
	}
	hits := []engine.SearchHit{}
	items := []catalogItem{}
	if len(scopes) > 0 && in.Filter != "common" {
		ctx, cancel := context.WithTimeout(ctx, s.cfg.SearchTimeout)
		defer cancel()
		result, err := s.cfg.Engine.Search(ctx, engine.SearchRequest{Scopes: scopes, Query: in.Query, Limit: min(200, in.Limit*4)})
		if err == nil && !result.OK {
			err = engine.ErrUnavailable
		}
		if err != nil {
			writeEngineError(w, err)
			return
		}
		for _, hit := range result.Hits {
			project, allowed := byDataset[hit.DatasetID]
			if !allowed {
				continue
			}
			kind, _ := hit.Metadata["native_kind"].(string)
			knowledge := kind == "memory" || kind == "direct"
			if in.Filter == "knowledge" && !knowledge || in.Filter == "raw" && knowledge {
				continue
			}
			itemKind := "knowledge"
			switch kind {
			case "file":
				itemKind = "raw_doc"
			case "qa":
				itemKind = "raw_qa"
			}
			items = append(items, catalogItem{ProjectID: project, DatasetID: hit.DatasetID, DocID: hit.DocumentID, DocumentID: hit.DocumentID,
				Kind: itemKind, Title: hit.Title, DocName: hit.Title, DocLabel: hit.Title})
			if in.Semantic {
				hits = append(hits, hit)
			}
		}
	}
	if r.Method == http.MethodPost {
		s.searches.add(searchEntry{in.Query, in.Filter, in.ProjectID, in.DatasetID, len(items), domain.NowUTCNS()})
	}
	writeJSON(w, 200, map[string]any{"ok": true, "query": in.Query, "filter": in.Filter, "generation": catalogGeneration,
		"items": items[:min(len(items), in.Limit)], "semantic_hits": hits[:min(len(hits), in.Limit)], "has_more": len(items) > in.Limit})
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

func (s *Server) unifiedRawSessionHistory(w http.ResponseWriter, r *http.Request) {
	ctx, q := r.Context(), r.URL.Query()
	dataset, session := strings.TrimSpace(q.Get("dataset_id")), strings.TrimSpace(q.Get("session_id"))
	if dataset == "" || session == "" {
		writeDomainError(w, domain.ErrInvalidArgument)
		return
	}
	if err := s.managedDataset(ctx, dataset); err != nil {
		writeDomainError(w, err)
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
	row, err := s.cfg.Unified.GatewaySession(ctx, dataset, session, q.Get("agent_id"), q.Get("user_id"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	item := rawItem{DatasetID: dataset, SessionID: session, AgentID: row.AgentID, UserID: row.UserID, Label: firstNonEmptyString(row.Title, session)}
	history, cursor, err := s.readArchivedSession(ctx, item, qaOffset, traceOffset, limit, q.Get("history_cursor"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"dataset_id": dataset, "session_id": session, "agent_id": row.AgentID, "user_id": row.UserID,
		"label": history.Label, "qas": history.QAs, "traces": history.Traces, "msg_count": history.MsgCount, "tool_calls": history.ToolCalls,
		"history_available": history.MsgCount+history.ToolCalls > 0, "history_paging": true, "archive_backed": true, "history_cursor": cursor,
		"qa_offset": qaOffset, "trace_offset": traceOffset, "page_limit": limit,
		"qa_more": qaOffset+len(history.QAs) < history.MsgCount, "trace_more": traceOffset+len(history.Traces) < history.ToolCalls})
}
