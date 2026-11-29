package gateway

import (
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

type toolGraphStoredConfig struct {
	Enabled   *bool  `json:"enabled"`
	ChangedAt string `json:"changed_at,omitempty"`
}

type toolGraphJobView struct {
	OperationID string `json:"operation_id"`
	Status      string `json:"status"`
}

type toolGraphJobPayload struct {
	ProjectID  string   `json:"project_id"`
	SessionIDs []string `json:"session_ids,omitempty"`
	ToolSteps  int      `json:"tool_steps,omitempty"`
}

type toolGraphPreviewPlan struct {
	ProjectID    string
	DatasetID    string
	SessionIDs   []string
	SessionCount int
	ToolSteps    int
	ReviewToken  string
	CreatedAt    time.Time
}

type toolGraphCoordinator struct {
	mu       sync.Mutex
	previews map[string]toolGraphPreviewPlan
	cancels  map[string]context.CancelFunc
}

const (
	toolGraphJobScopeControl = "control"
	toolGraphPreviewTTL      = 30 * time.Minute
	toolGraphMaxActiveJobTTL = 2 * time.Hour
)

func parseToolGraphStoredConfig(raw string) toolGraphStoredConfig {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "{}" || raw == "null" {
		return toolGraphStoredConfig{}
	}
	var cfg toolGraphStoredConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return toolGraphStoredConfig{}
	}
	return cfg
}

func computeToolGraphSettings(defaultsJSON string, projectJSON *string) toolGraphSettingsView {
	defCfg := parseToolGraphStoredConfig(defaultsJSON)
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
	projCfg := parseToolGraphStoredConfig(*projectJSON)
	view.Override = projCfg.Enabled
	if projCfg.Enabled != nil {
		view.Effective = *projCfg.Enabled
		view.Source = "project"
		view.ChangedAt = projCfg.ChangedAt
	} else if projCfg.ChangedAt > view.ChangedAt {
		view.ChangedAt = projCfg.ChangedAt
	}
	return view
}

func toolGraphNowUTC() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}

func (s *Server) reconcileStaleToolGraphJobs(ctx context.Context) {
	jobs, err := s.cfg.Store.ListToolGraphJobs(ctx, toolGraphJobScopeControl)
	if err != nil {
		return
	}
	now := toolGraphNowUTC()
	for _, job := range jobs {
		switch job.Status {
		case "queued", "running", "stopping":
			job.Status = "result_unknown"
			job.EndedAt = now
			_ = s.cfg.Store.UpsertToolGraphJob(ctx, job)
		}
	}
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
	if err := s.checkRegistryRevision(ctx, in.ExpectedRevision); err != nil {
		writeDomainError(w, err)
		return
	}
	defaults, err := s.cfg.Store.GetRegistryDefaults(ctx)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	now := toolGraphNowUTC()
	if projectID == "" {
		cur := parseToolGraphStoredConfig(defaults.ToolGraphJSON)
		oldEnabled := cur.Enabled != nil && *cur.Enabled
		if oldEnabled != *in.Enabled {
			raw, _ := json.Marshal(toolGraphStoredConfig{Enabled: in.Enabled, ChangedAt: now})
			defaults.ToolGraphJSON = string(raw)
			defaults.Revision++
			if err := s.cfg.Store.UpsertRegistryDefaults(ctx, defaults); err != nil {
				writeDomainError(w, err)
				return
			}
		}
		s.listProjects(w, r)
		return
	}

	proj, err := s.cfg.Store.GetProject(ctx, projectID)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	cur := parseToolGraphStoredConfig(proj.ToolGraphJSON)
	changed := (cur.Enabled == nil) != (in.Enabled == nil) || (cur.Enabled != nil && in.Enabled != nil && *cur.Enabled != *in.Enabled)
	if changed {
		raw, _ := json.Marshal(toolGraphStoredConfig{Enabled: in.Enabled, ChangedAt: now})
		proj.ToolGraphJSON = string(raw)
		if err := s.cfg.Store.UpsertProject(ctx, proj); err != nil {
			writeDomainError(w, err)
			return
		}
		defaults.Revision++
		if err := s.cfg.Store.UpsertRegistryDefaults(ctx, defaults); err != nil {
			writeDomainError(w, err)
			return
		}
	}
	s.listProjects(w, r)
}

func (s *Server) projectTraceSessionIDs(ctx context.Context, projectID, datasetID string) ([]string, error) {
	rows, err := s.cfg.Store.DB().QueryContext(ctx, `
		SELECT DISTINCT session_id FROM (
			SELECT session_id FROM catalog_sessions WHERE dataset_id=? AND session_id<>''
			UNION
			SELECT session_id FROM capture_messages WHERE project_id=? AND kind='capture_trace' AND session_id<>''
		) ORDER BY session_id`, datasetID, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var sid string
		if err := rows.Scan(&sid); err != nil {
			return nil, err
		}
		if sid = strings.TrimSpace(sid); sid != "" {
			out = append(out, sid)
		}
	}
	return out, rows.Err()
}

func (s *Server) latestProjectToolGraphJob(ctx context.Context, projectID, datasetID string) (*toolGraphJobView, error) {
	jobs, err := s.cfg.Store.ListToolGraphJobs(ctx, toolGraphJobScopeControl)
	if err != nil {
		return nil, err
	}
	var latest *domain.ToolGraphJob
	for i := range jobs {
		job := jobs[i]
		if !toolGraphJobBelongsToProject(job, projectID, datasetID) {
			continue
		}
		if latest == nil || job.CreatedAt > latest.CreatedAt || (job.CreatedAt == latest.CreatedAt && job.OperationID > latest.OperationID) {
			j := job
			latest = &j
		}
	}
	if latest == nil {
		return nil, nil
	}
	return &toolGraphJobView{OperationID: latest.OperationID, Status: latest.Status}, nil
}

func toolGraphJobBelongsToProject(job domain.ToolGraphJob, projectID, datasetID string) bool {
	if job.PayloadJSON != "" && job.PayloadJSON != "{}" {
		var p toolGraphJobPayload
		if json.Unmarshal([]byte(job.PayloadJSON), &p) == nil && p.ProjectID != "" {
			return p.ProjectID == projectID
		}
	}
	return datasetID != "" && job.DatasetID == datasetID
}

func toolGraphReviewToken(projectID, datasetID string, sessions []engine.ToolGraphSessionPreview) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s|%s|", projectID, datasetID)
	sorted := slices.Clone(sessions)
	slices.SortFunc(sorted, func(a, b engine.ToolGraphSessionPreview) int {
		return strings.Compare(a.SessionID, b.SessionID)
	})
	for _, item := range sorted {
		_, _ = fmt.Fprintf(h, "%s:%d:%d:%d;", item.SessionID, item.Total, item.Persisted, item.Pending)
	}
	return hex.EncodeToString(h.Sum(nil))[:24]
}

func (s *Server) previewToolGraph(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	projectID := strings.TrimSpace(r.PathValue("id"))
	proj, err := s.cfg.Store.GetProject(ctx, projectID)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if err := s.managedDataset(ctx, proj.DatasetID); err != nil {
		writeDomainError(w, err)
		return
	}

	sessionIDs, err := s.projectTraceSessionIDs(ctx, proj.ID, proj.DatasetID)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	var previewRes engine.ToolGraphPreviewResult
	if len(sessionIDs) > 0 {
		if previewer, ok := engine.AsToolGraphPreviewer(s.cfg.Engine); ok {
			previewRes, err = previewer.PreviewToolGraph(ctx, engine.ToolGraphPreviewRequest{
				Scope:      engine.Scope{DatasetID: proj.DatasetID},
				SessionIDs: sessionIDs,
			})
			if err != nil {
				writeEngineError(w, err)
				return
			}
		}
	}
	pendingSessions := make([]string, 0, len(previewRes.Sessions))
	for _, item := range previewRes.Sessions {
		if item.Pending > 0 && strings.TrimSpace(item.SessionID) != "" {
			pendingSessions = append(pendingSessions, strings.TrimSpace(item.SessionID))
		}
	}
	slices.Sort(pendingSessions)
	token := toolGraphReviewToken(proj.ID, proj.DatasetID, previewRes.Sessions)
	s.toolGraph.mu.Lock()
	if s.toolGraph.previews == nil {
		s.toolGraph.previews = map[string]toolGraphPreviewPlan{}
	}
	s.toolGraph.previews[proj.ID] = toolGraphPreviewPlan{
		ProjectID:    proj.ID,
		DatasetID:    proj.DatasetID,
		SessionIDs:   pendingSessions,
		SessionCount: len(pendingSessions),
		ToolSteps:    previewRes.ToolSteps,
		ReviewToken:  token,
		CreatedAt:    time.Now(),
	}
	s.toolGraph.mu.Unlock()

	latestJob, err := s.latestProjectToolGraphJob(ctx, proj.ID, proj.DatasetID)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	resp := map[string]any{
		"session_count": len(pendingSessions),
		"tool_steps":    previewRes.ToolSteps,
		"review_token":  token,
	}
	if latestJob != nil {
		resp["job"] = latestJob
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) startToolGraph(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	projectID := strings.TrimSpace(r.PathValue("id"))
	proj, err := s.cfg.Store.GetProject(ctx, projectID)
	if err != nil {
		writeDomainError(w, err)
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

	// Idempotent replay check for the same operation_id.
	if existing, err := s.cfg.Store.GetToolGraphJob(ctx, toolGraphJobScopeControl, opID); err == nil {
		if !toolGraphJobBelongsToProject(existing, proj.ID, proj.DatasetID) {
			writeError(w, http.StatusConflict, "tool_graph_operation_conflict", "operation belongs to another project")
			return
		}
		writeJSON(w, http.StatusOK, toolGraphJobView{OperationID: existing.OperationID, Status: existing.Status})
		return
	} else if !errors.Is(err, domain.ErrNotFound) {
		writeDomainError(w, err)
		return
	}

	s.toolGraph.mu.Lock()
	plan, ok := s.toolGraph.previews[proj.ID]
	if !ok || plan.ReviewToken != reviewToken || time.Since(plan.CreatedAt) > toolGraphPreviewTTL {
		s.toolGraph.mu.Unlock()
		writeError(w, http.StatusConflict, "tool_graph_scope_changed", "请重新预览待提炼的工具记录范围")
		return
	}
	if len(plan.SessionIDs) == 0 {
		s.toolGraph.mu.Unlock()
		writeError(w, http.StatusConflict, "tool_graph_empty_scope", "当前没有需要提炼的新工具记录")
		return
	}
	if latest, err := s.latestProjectToolGraphJob(ctx, proj.ID, proj.DatasetID); err == nil && latest != nil &&
		(latest.Status == "queued" || latest.Status == "running" || latest.Status == "stopping") {
		s.toolGraph.mu.Unlock()
		writeError(w, http.StatusConflict, "tool_graph_job_active", "该项目已有工具图谱任务正在运行")
		return
	}

	digest, err := s.expectedActiveModelDigest(ctx)
	if err != nil {
		s.toolGraph.mu.Unlock()
		writeError(w, http.StatusServiceUnavailable, "generation_not_configured", "尚未配置可用的记忆提炼模型")
		return
	}

	now := toolGraphNowUTC()
	payloadRaw, _ := json.Marshal(toolGraphJobPayload{
		ProjectID:  proj.ID,
		SessionIDs: plan.SessionIDs,
		ToolSteps:  plan.ToolSteps,
	})
	job := domain.ToolGraphJob{
		Scope:       toolGraphJobScopeControl,
		OperationID: opID,
		DatasetID:   proj.DatasetID,
		Status:      "running",
		Signature:   reviewToken,
		CreatedAt:   now,
		StartedAt:   now,
		PayloadJSON: string(payloadRaw),
	}
	if err := s.cfg.Store.UpsertToolGraphJob(ctx, job); err != nil {
		s.toolGraph.mu.Unlock()
		writeDomainError(w, err)
		return
	}
	jobCtx, cancel := context.WithTimeout(context.Background(), toolGraphMaxActiveJobTTL)
	if s.toolGraph.cancels == nil {
		s.toolGraph.cancels = map[string]context.CancelFunc{}
	}
	s.toolGraph.cancels[opID] = cancel
	sessionIDs := slices.Clone(plan.SessionIDs)
	s.toolGraph.mu.Unlock()

	go s.runToolGraphJob(jobCtx, cancel, job, sessionIDs, digest)
	writeJSON(w, http.StatusOK, toolGraphJobView{OperationID: opID, Status: "running"})
}

func (s *Server) runToolGraphJob(ctx context.Context, cancel context.CancelFunc, job domain.ToolGraphJob, sessionIDs []string, digest string) {
	defer func() {
		cancel()
		s.toolGraph.mu.Lock()
		delete(s.toolGraph.cancels, job.OperationID)
		s.toolGraph.mu.Unlock()
	}()
	_, err := s.cfg.Engine.Extract(ctx, engine.ExtractRequest{
		Scope:               engine.Scope{DatasetID: job.DatasetID},
		SessionIDs:          sessionIDs,
		ExpectedModelDigest: digest,
		OutputLanguage:      s.cfg.OutputLanguage,
		Mode:                engine.ExtractModeToolGraph,
	})
	updateCtx, updateCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer updateCancel()
	current, getErr := s.cfg.Store.GetToolGraphJob(updateCtx, toolGraphJobScopeControl, job.OperationID)
	if getErr != nil {
		return
	}
	if current.Status == "cancelled" {
		return
	}
	current.EndedAt = toolGraphNowUTC()
	switch {
	case err == nil:
		current.Status = "completed"
		current.ErrorCode = ""
	case errors.Is(err, context.Canceled):
		current.Status = "cancelled"
	default:
		current.Status = "result_unknown"
		current.ErrorCode = sanitizeError(err)
	}
	_ = s.cfg.Store.UpsertToolGraphJob(updateCtx, current)
	if err == nil {
		_, _ = s.SyncDatasetCatalog(updateCtx, job.DatasetID)
	}
}

func (s *Server) getToolGraphJob(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	projectID := strings.TrimSpace(r.PathValue("id"))
	opID := strings.TrimSpace(r.PathValue("operation"))
	proj, err := s.cfg.Store.GetProject(ctx, projectID)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	job, err := s.cfg.Store.GetToolGraphJob(ctx, toolGraphJobScopeControl, opID)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if !toolGraphJobBelongsToProject(job, proj.ID, proj.DatasetID) {
		writeError(w, http.StatusNotFound, "tool_graph_job_not_found", "tool graph job not found")
		return
	}
	writeJSON(w, http.StatusOK, toolGraphJobView{OperationID: job.OperationID, Status: job.Status})
}

func (s *Server) cancelToolGraphJob(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	projectID := strings.TrimSpace(r.PathValue("id"))
	opID := strings.TrimSpace(r.PathValue("operation"))
	proj, err := s.cfg.Store.GetProject(ctx, projectID)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	job, err := s.cfg.Store.GetToolGraphJob(ctx, toolGraphJobScopeControl, opID)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if !toolGraphJobBelongsToProject(job, proj.ID, proj.DatasetID) {
		writeError(w, http.StatusNotFound, "tool_graph_job_not_found", "tool graph job not found")
		return
	}
	s.toolGraph.mu.Lock()
	cancel := s.toolGraph.cancels[opID]
	s.toolGraph.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if job.Status == "queued" || job.Status == "running" || job.Status == "stopping" {
		job.Status = "cancelled"
		job.EndedAt = toolGraphNowUTC()
		if err := s.cfg.Store.UpsertToolGraphJob(ctx, job); err != nil {
			writeDomainError(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, toolGraphJobView{OperationID: job.OperationID, Status: job.Status})
}
