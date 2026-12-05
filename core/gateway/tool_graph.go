package gateway

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

type toolGraphSettingsView struct {
	GlobalEnabled bool   `json:"global_enabled"`
	Override      *bool  `json:"override"`
	Effective     bool   `json:"effective"`
	Source        string `json:"source"`
	ChangedAt     string `json:"changed_at,omitempty"`
}

type toolGraphJobView struct {
	OperationID string `json:"operation_id"`
	Status      string `json:"status"`
	ReviewToken string `json:"review_token,omitempty"`
	Sessions    int    `json:"session_count,omitempty"`
	Steps       int    `json:"tool_steps,omitempty"`
}

type toolGraphJobPayload struct {
	ProjectID     string                           `json:"project_id"`
	SessionIDs    []string                         `json:"session_ids,omitempty"`
	ToolSteps     int                              `json:"tool_steps,omitempty"`
	Scope         []engine.ToolGraphSessionPreview `json:"scope,omitempty"`
	Batched       bool                             `json:"batched,omitempty"`
	CurrentBatch  *engine.ToolGraphBatchRequest    `json:"current_batch,omitempty"`
	BatchReceipts []toolGraphBatchReceipt          `json:"batch_receipts,omitempty"`
	StopOutcome   string                           `json:"stop_outcome,omitempty"`
}

func decodeToolGraphJob(job domain.ToolGraphJob) (toolGraphJobPayload, error) {
	var payload toolGraphJobPayload
	if err := json.Unmarshal([]byte(job.PayloadJSON), &payload); err != nil {
		return toolGraphJobPayload{}, err
	}
	return payload, nil
}

func (payload toolGraphJobPayload) view(job domain.ToolGraphJob) toolGraphJobView {
	return toolGraphJobView{OperationID: job.OperationID, Status: job.Status, ReviewToken: job.Signature,
		Sessions: len(payload.SessionIDs), Steps: payload.ToolSteps}
}

type toolGraphPreviewPlan struct {
	ProjectID  string
	DatasetID  string
	SessionIDs []string

	Scope           []engine.ToolGraphSessionPreview
	CoveredReviewed []engine.ToolGraphSessionPreview
	ToolSteps       int

	ReviewToken string
	CreatedAt   time.Time
}

type toolGraphCoordinator struct {
	mu           sync.Mutex
	previews     map[string]toolGraphPreviewPlan
	cancels      map[string]context.CancelFunc
	dispatchMu   sync.Mutex
	dispatch     context.Context
	stopDispatch context.CancelFunc
}

// trackJob requires the caller to hold mu.
func (g *toolGraphCoordinator) trackJob(ctx context.Context, operationID string, ttl time.Duration) (context.Context, context.CancelFunc) {
	jobCtx, cancel := context.WithTimeout(ctx, ttl)
	if g.cancels == nil {
		g.cancels = make(map[string]context.CancelFunc)
	}
	g.cancels[operationID] = cancel
	return jobCtx, cancel
}

func (g *toolGraphCoordinator) untrackJob(operationID string, cancel context.CancelFunc) {
	cancel()
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.cancels, operationID)
}

func (g *toolGraphCoordinator) resetDispatch() {
	g.dispatchMu.Lock()
	defer g.dispatchMu.Unlock()
	if g.dispatch == nil || g.dispatch.Err() != nil {
		g.dispatch, g.stopDispatch = context.WithCancel(context.Background())
	}
}

func (g *toolGraphCoordinator) dispatchContext() context.Context {
	g.dispatchMu.Lock()
	defer g.dispatchMu.Unlock()
	return g.dispatch
}

func (g *toolGraphCoordinator) stop() {
	g.dispatchMu.Lock()
	defer g.dispatchMu.Unlock()
	g.stopDispatch()
}

const (
	toolGraphJobScopeControl = "control"
	toolGraphPreviewTTL      = 30 * time.Minute
	toolGraphMaxActiveJobTTL = 2 * time.Hour
)

func computeToolGraphSettings(defaultsJSON string, projectJSON *string) toolGraphSettingsView {
	defCfg := domain.ParseToolGraphConfig(defaultsJSON)
	globalEnabled := defCfg.Enabled != nil && *defCfg.Enabled
	view := toolGraphSettingsView{
		GlobalEnabled: globalEnabled,
		Effective:     globalEnabled,
		Source:        "global",
		ChangedAt:     defCfg.ChangedAt,
	}
	if projectJSON == nil {
		return view
	}
	projCfg := domain.ParseToolGraphConfig(*projectJSON)
	view.Override = projCfg.Enabled
	if projCfg.Enabled != nil {
		view.Effective, view.Source, view.ChangedAt = *projCfg.Enabled, "project", projCfg.ChangedAt
	} else {
		view.ChangedAt = max(view.ChangedAt, projCfg.ChangedAt)
	}
	return view
}

func toolGraphNowUTC() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}

func (s *Server) updateToolGraphSettings(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	projectID := strings.TrimSpace(r.PathValue("id"))
	var in struct {
		ExpectedRevision *int  `json:"expected_revision"`
		Enabled          *bool `json:"enabled"`
	}
	if !decodeJSON(w, r, s.cfg.MaxBodyBytes, &in) {
		return
	}
	if projectID == "" && in.Enabled == nil {
		writeError(w, http.StatusBadRequest, "invalid_tool_graph_enabled", "enabled must be a boolean")
		return
	}

	s.registryMu.Lock()
	defer s.registryMu.Unlock()
	if writeDomainError(w, s.checkRegistryRevision(ctx, in.ExpectedRevision)) {
		return
	}
	if writeDomainError(w, s.store.UpdateToolGraphSettings(ctx, projectID, in.Enabled, toolGraphNowUTC())) {
		return
	}
	s.listProjects(w, r)
}

func (s *Server) projectTraceSessionIDs(ctx context.Context, projectID, datasetID string) ([]string, error) {
	ids, err := readRows(ctx, s.store.Reader(), `
		SELECT DISTINCT t.session_id FROM (
			SELECT session_id FROM sessions WHERE status<>'deleted' AND dataset_id=? AND session_id<>''
			UNION
			SELECT session_id FROM messages WHERE project_id=? AND kind='capture_trace' AND session_id<>''
			AND (delivery_purpose<>'archive_only' OR capture_phase='saved' AND COALESCE(entry_id,'')<>'')
			AND archive_state<>'deleted'
		) t WHERE NOT EXISTS (
			SELECT 1 FROM messages other WHERE other.session_id=t.session_id AND other.dataset_id<>?
			AND other.capture_phase IN ('saved','claimed')
		) AND NOT EXISTS (SELECT 1 FROM messages deleted WHERE deleted.dataset_id=? AND deleted.session_id=t.session_id
			AND deleted.archive_state='deleted')
		AND NOT EXISTS (
			SELECT 1 FROM messages aux WHERE aux.dataset_id=? AND aux.session_id=t.session_id AND aux.auxiliary_kind<>''
			AND aux.archive_state='available' AND aux.delivery_purpose='archive_only' AND coalesce(json_extract(aux.meta_json,'$.manual_requested_at'),'')='' AND NOT EXISTS (SELECT 1 FROM messages normal
				WHERE normal.dataset_id=aux.dataset_id AND normal.session_id=aux.session_id AND normal.auxiliary_kind=''
				AND normal.archive_state='available'))
		ORDER BY t.session_id`, []any{datasetID, projectID, datasetID, datasetID, datasetID}, scanString)
	if err != nil {
		return nil, err
	}
	n := 0
	for _, id := range ids {
		if id = strings.TrimSpace(id); id != "" {
			ids[n] = id
			n++
		}
	}
	if n == 0 {
		return nil, nil
	}
	return ids[:n], nil
}

type projectGraphJob struct {
	domain.ToolGraphJob
	payload toolGraphJobPayload
}

func (s *Server) projectToolGraphJobs(ctx context.Context, projectID, datasetID string) ([]projectGraphJob, error) {
	rows, err := s.store.ListToolGraphJobs(ctx, toolGraphJobScopeControl)
	var jobs []projectGraphJob
	for _, row := range rows {
		if payload, ok := graphJobProjectPayload(row, projectID, datasetID); ok {
			jobs = append(jobs, projectGraphJob{row, payload})
		}
	}
	return jobs, err
}

func graphJobProjectPayload(job domain.ToolGraphJob, projectID, datasetID string) (toolGraphJobPayload, bool) {
	if datasetID == "" || job.DatasetID != datasetID {
		return toolGraphJobPayload{}, false
	}
	payload, err := decodeToolGraphJob(job)
	return payload, err == nil && (payload.ProjectID == "" || payload.ProjectID == projectID)
}

func activeGraphJob(status string) bool {
	return status == "queued" || status == "running" || status == "stopping"
}

func graphJobPriority(status string) int {
	switch {
	case activeGraphJob(status):
		return 2
	case status == "result_unknown":
		return 1
	default:
		return 0
	}
}

func latestGraphJob(jobs []projectGraphJob) *toolGraphJobView {
	if len(jobs) == 0 {
		return nil
	}
	latest := slices.MaxFunc(jobs, func(a, b projectGraphJob) int {
		return cmp.Or(cmp.Compare(graphJobPriority(a.Status), graphJobPriority(b.Status)),
			strings.Compare(a.CreatedAt, b.CreatedAt), strings.Compare(a.OperationID, b.OperationID))
	})
	view := latest.payload.view(latest.ToolGraphJob)
	return &view
}

func graphScopeCovered(scope engine.ToolGraphSessionPreview, proofs []engine.ToolGraphSessionPreview) bool {
	return scope.Total > 0 && scope.Prefix != "" && slices.ContainsFunc(proofs, func(proof engine.ToolGraphSessionPreview) bool {
		return proof.SessionID == scope.SessionID && proof.Total == scope.Total && proof.Prefix == scope.Prefix
	})
}

func traceSessionBlocked(sid string, jobs []projectGraphJob, proofs []engine.ToolGraphSessionPreview) bool {
	for _, job := range jobs {
		if job.Status != "result_unknown" {
			continue
		}
		payload := job.payload
		if len(payload.SessionIDs) == 0 {
			return true
		}
		if !slices.Contains(payload.SessionIDs, sid) {
			continue
		}
		reviewed := slices.IndexFunc(payload.Scope, func(scope engine.ToolGraphSessionPreview) bool { return scope.SessionID == sid })
		if reviewed < 0 || !graphScopeCovered(payload.Scope[reviewed], proofs) {
			return true
		}
	}
	return false
}

func toolGraphReviewToken(projectID, datasetID string, sessions []engine.ToolGraphSessionPreview) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s|%s|", projectID, datasetID)
	sorted := slices.Clone(sessions)
	slices.SortFunc(sorted, func(a, b engine.ToolGraphSessionPreview) int {
		return strings.Compare(a.SessionID, b.SessionID)
	})
	for _, item := range sorted {
		_, _ = fmt.Fprintf(h, "%q:%d:%d:%d:%q;", item.SessionID, item.Total, item.Persisted, item.Pending, item.Prefix)
	}
	return hex.EncodeToString(h.Sum(nil))[:24]
}

func supportsToolGraphExtraction(e engine.MemoryEngine) bool {
	_, canPreview := engine.AsToolGraphPreviewer(e)
	_, canBatch := e.(engine.ToolGraphBatchEngine)
	return canPreview || canBatch
}

func (s *Server) previewToolGraph(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	projectID := strings.TrimSpace(r.PathValue("id"))
	proj, err := s.store.GetProject(ctx, projectID)
	if writeDomainError(w, err) {
		return
	}
	if writeDomainError(w, s.managedDataset(ctx, proj.DatasetID)) {
		return
	}

	previewer, canPreview := engine.AsToolGraphPreviewer(s.cfg.Engine)
	if !canPreview {
		writeJSON(w, http.StatusOK, map[string]any{
			"supported": false, "session_count": 0, "tool_steps": 0, "review_token": "",
		})
		return
	}

	sessionIDs, err := s.projectTraceSessionIDs(ctx, proj.ID, proj.DatasetID)
	if writeDomainError(w, err) {
		return
	}
	jobs, err := s.projectToolGraphJobs(ctx, proj.ID, proj.DatasetID)
	if writeDomainError(w, err) {
		return
	}
	var reviewed []engine.ToolGraphSessionPreview
	for _, job := range jobs {
		if job.Status == "result_unknown" {
			reviewed = append(reviewed, job.payload.Scope...)
		}
	}
	var previewRes engine.ToolGraphPreviewResult
	if len(sessionIDs) > 0 {
		previewRes, err = previewer.PreviewToolGraph(ctx, engine.ToolGraphPreviewRequest{
			Scope: engine.Scope{DatasetID: proj.DatasetID}, SessionIDs: sessionIDs, ReviewedScope: reviewed,
		})
		if writeEngineError(w, err) {
			return
		}
	}

	s.registryMu.Lock()
	defer s.registryMu.Unlock()
	current, err := s.store.GetProject(ctx, proj.ID)
	if err != nil || current.DatasetID != proj.DatasetID {
		writeError(w, http.StatusConflict, "tool_graph_scope_changed", "项目数据集已变化，请重新预览")
		return
	}
	s.toolGraph.mu.Lock()
	defer s.toolGraph.mu.Unlock()
	jobs, err = s.projectToolGraphJobs(ctx, proj.ID, proj.DatasetID)
	if writeDomainError(w, err) {
		return
	}
	for i := range jobs {
		job := &jobs[i]
		if job.Status != "result_unknown" {
			continue
		}
		payload := job.payload
		if len(payload.Scope) == 0 || len(payload.Scope) != len(payload.SessionIDs) {
			continue
		}
		if slices.ContainsFunc(payload.Scope, func(scope engine.ToolGraphSessionPreview) bool {
			return !graphScopeCovered(scope, previewRes.CoveredReviewed)
		}) {
			continue
		}
		job.Status, job.ErrorCode, job.EndedAt = "completed", "", toolGraphNowUTC()
		if writeDomainError(w, s.store.UpsertToolGraphJob(ctx, job.ToolGraphJob)) {
			return
		}
		if s.inbox != nil {
			s.inbox.Notify()
		}
	}
	pendingSessions := make([]string, 0, len(previewRes.Sessions))
	var pendingScope []engine.ToolGraphSessionPreview
	var steps int
	for _, item := range previewRes.Sessions {
		if item.Pending > 0 && item.SessionID != "" && !traceSessionBlocked(item.SessionID, jobs, previewRes.CoveredReviewed) {
			pendingSessions = append(pendingSessions, item.SessionID)
			pendingScope = append(pendingScope, item)
			steps += item.Pending
		}
	}
	slices.Sort(pendingSessions)
	token := toolGraphReviewToken(proj.ID, proj.DatasetID, pendingScope)
	if s.toolGraph.previews == nil {
		s.toolGraph.previews = map[string]toolGraphPreviewPlan{}
	}
	s.toolGraph.previews[proj.ID] = toolGraphPreviewPlan{
		ProjectID: proj.ID, DatasetID: proj.DatasetID, SessionIDs: pendingSessions,
		Scope: pendingScope, CoveredReviewed: previewRes.CoveredReviewed, ToolSteps: steps,
		ReviewToken: token, CreatedAt: time.Now(),
	}
	resp := map[string]any{
		"supported": true, "session_count": len(pendingSessions), "tool_steps": steps, "review_token": token,
	}
	if latestJob := latestGraphJob(jobs); latestJob != nil {
		resp["job"] = latestJob
		resp["independent_scope"] = latestJob.Status == "result_unknown" && len(pendingSessions) > 0
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) startToolGraph(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	s.registryMu.Lock()
	defer s.registryMu.Unlock()
	projectID := strings.TrimSpace(r.PathValue("id"))
	proj, err := s.store.GetProject(ctx, projectID)
	if writeDomainError(w, err) {
		return
	}
	if !supportsToolGraphExtraction(s.cfg.Engine) {
		writeError(w, http.StatusNotImplemented, "unsupported_capability", "current engine folds tool traces into session distillation")
		return
	}
	var in struct {
		OperationID string `json:"operation_id"`
		ReviewToken string `json:"review_token"`
	}
	if !decodeJSON(w, r, s.cfg.MaxBodyBytes, &in) {
		return
	}
	opID := strings.TrimSpace(in.OperationID)
	reviewToken := strings.TrimSpace(in.ReviewToken)
	if opID == "" || reviewToken == "" {
		writeError(w, http.StatusBadRequest, "invalid_tool_graph_request", "operation_id and review_token are required")
		return
	}

	s.toolGraph.mu.Lock()
	defer s.toolGraph.mu.Unlock()

	// Idempotent replay check for the same operation_id.
	if existing, err := s.store.GetToolGraphJob(ctx, toolGraphJobScopeControl, opID); err == nil {
		payload, matches := graphJobProjectPayload(existing, proj.ID, proj.DatasetID)
		if !matches {
			writeError(w, http.StatusConflict, "tool_graph_operation_conflict", "operation belongs to another project")
			return
		}
		writeJSON(w, http.StatusOK, payload.view(existing))
		return
	} else if !errors.Is(err, domain.ErrNotFound) {
		writeDomainError(w, err)
		return
	}
	dispatchCtx := s.toolGraph.dispatchContext()
	if dispatchCtx.Err() != nil {
		writeError(w, http.StatusServiceUnavailable, "tool_graph_stopping", "服务正在停止，请稍后重试")
		return
	}

	plan, ok := s.toolGraph.previews[proj.ID]
	if !ok || plan.ProjectID != proj.ID || plan.DatasetID != proj.DatasetID || plan.ReviewToken != reviewToken || time.Since(plan.CreatedAt) > toolGraphPreviewTTL {
		writeError(w, http.StatusConflict, "tool_graph_scope_changed", "请重新预览待提炼的工具记录范围")
		return
	}
	if len(plan.SessionIDs) == 0 {
		writeError(w, http.StatusConflict, "tool_graph_empty_scope", "当前没有需要提炼的新工具记录")
		return
	}
	jobs, err := s.projectToolGraphJobs(ctx, proj.ID, proj.DatasetID)
	if writeDomainError(w, err) {
		return
	}
	for _, job := range jobs {
		switch {
		case activeGraphJob(job.Status):
			writeError(w, http.StatusConflict, "tool_graph_job_active", "该项目已有工具图谱任务正在运行")
			return
		case job.Status == "completed" && job.Signature == reviewToken:
			writeError(w, http.StatusConflict, "tool_graph_scope_changed", "该范围已处理，请重新预览")
			return
		}
	}
	if slices.ContainsFunc(plan.SessionIDs, func(sid string) bool { return traceSessionBlocked(sid, jobs, plan.CoveredReviewed) }) {
		writeError(w, http.StatusConflict, "tool_graph_scope_changed", "原范围结果待核对，请重新预览")
		return
	}

	digest, err := s.expectedActiveModelDigest(ctx)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "generation_not_configured", "尚未配置可用的记忆提炼模型")
		return
	}
	if dispatchCtx.Err() != nil {
		writeError(w, http.StatusServiceUnavailable, "tool_graph_stopping", "服务正在停止，请稍后重试")
		return
	}

	now := toolGraphNowUTC()
	runner, batched := s.cfg.Engine.(engine.ToolGraphBatchEngine)
	payload := toolGraphJobPayload{
		Batched:    batched,
		ProjectID:  proj.ID,
		SessionIDs: plan.SessionIDs,
		ToolSteps:  plan.ToolSteps,
		Scope:      plan.Scope,
	}
	job := domain.ToolGraphJob{
		Scope:       toolGraphJobScopeControl,
		OperationID: opID,
		DatasetID:   proj.DatasetID,
		Status:      "running",
		Signature:   reviewToken,
		CreatedAt:   now,
		StartedAt:   now,
	}
	if writeDomainError(w, s.persistToolGraphPayload(ctx, job, payload)) {
		return
	}
	jobCtx, cancel := s.toolGraph.trackJob(dispatchCtx, opID, toolGraphMaxActiveJobTTL)

	go s.runToolGraphJob(jobCtx, cancel, job, plan, digest, runner)
	writeJSON(w, http.StatusOK, payload.view(job))
}

func (s *Server) runToolGraphJob(ctx context.Context, cancel context.CancelFunc, job domain.ToolGraphJob, plan toolGraphPreviewPlan, digest string, runner engine.ToolGraphBatchEngine) {
	defer func() {
		s.toolGraph.untrackJob(job.OperationID, cancel)
		if s.inbox != nil {
			s.inbox.Notify()
		}
	}()
	if runner != nil {
		err := s.runBatchedToolGraph(ctx, job, plan, digest, runner)
		finish, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		_ = s.settleAndCleanupToolGraphBatch(finish, job.OperationID, runner, err)
		return
	}
	var result engine.ExtractResult
	err := ctx.Err()
	requestStarted := err == nil
	if requestStarted {
		result, err = s.cfg.Engine.Extract(ctx, engine.ExtractRequest{
			Scope:               engine.Scope{DatasetID: job.DatasetID},
			SessionIDs:          plan.SessionIDs,
			ToolGraphScope:      plan.Scope,
			ExpectedModelDigest: digest,
			OutputLanguage:      s.cfg.OutputLanguage,
			Mode:                engine.ExtractModeToolGraph,
		})
	}
	updateCtx, updateCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer updateCancel()
	s.toolGraph.mu.Lock()
	defer s.toolGraph.mu.Unlock()
	current, getErr := s.store.GetToolGraphJob(updateCtx, toolGraphJobScopeControl, job.OperationID)
	if getErr != nil || (current.Status != "running" && current.Status != "stopping") {
		return
	}
	current.EndedAt = toolGraphNowUTC()
	switch {
	case err == nil && result.OK:
		current.Status = "completed"
		current.ErrorCode = ""
	case !requestStarted && current.Status == "stopping":
		current.Status = "cancelled"
	default:
		current.Status = "result_unknown"
		current.ErrorCode = "tool_graph_completion_unverified"
		if err != nil {
			current.ErrorCode = sanitizeError(err)
		}
	}
	_ = s.store.UpsertToolGraphJob(updateCtx, current)
}

func (s *Server) toolGraphJob(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	projectID := strings.TrimSpace(r.PathValue("id"))
	opID := strings.TrimSpace(r.PathValue("operation"))
	proj, err := s.store.GetProject(ctx, projectID)
	if writeDomainError(w, err) {
		return
	}
	cancelJob := r.Method == http.MethodDelete
	if cancelJob {
		s.toolGraph.mu.Lock()
		defer s.toolGraph.mu.Unlock()
	}
	job, err := s.store.GetToolGraphJob(ctx, toolGraphJobScopeControl, opID)
	if writeDomainError(w, err) {
		return
	}
	payload, matches := graphJobProjectPayload(job, proj.ID, proj.DatasetID)
	if !matches {
		writeError(w, http.StatusNotFound, "tool_graph_job_not_found", "tool graph job not found")
		return
	}
	if cancelJob && (job.Status == "queued" || job.Status == "running") {
		job.Status, payload.StopOutcome = "stopping", "cancelled"
		if writeDomainError(w, s.persistToolGraphPayload(ctx, job, payload)) {
			return
		}
		if cancel := s.toolGraph.cancels[opID]; cancel != nil {
			cancel()
		}
	}
	writeJSON(w, http.StatusOK, payload.view(job))
}

func (s *Server) reconcileStaleToolGraphJobs(ctx context.Context) {
	jobs, err := s.store.ListToolGraphJobs(ctx, toolGraphJobScopeControl)
	if err != nil {
		return
	}
	now := toolGraphNowUTC()
	for _, job := range jobs {
		if !activeGraphJob(job.Status) {
			continue
		}
		if payload, err := decodeToolGraphJob(job); err == nil && payload.Batched {
			_ = s.finishToolGraphBatch(ctx, job.OperationID, errToolGraphInterrupted)
		} else {
			job.Status, job.EndedAt = "result_unknown", now
			_ = s.store.UpsertToolGraphJob(ctx, job)
		}
	}
}
