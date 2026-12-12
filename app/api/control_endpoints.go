package api

import (
	"context"
	"net/http"
	"strconv"

	"github.com/zwhu/memlane/core/wire"
)

const (
	ControlPageLimitBytes    int64 = 512 * 1024
	SessionHistoryLimitBytes int64 = 8 * 1024 * 1024
)

func controlQueryPath(base string, pairs ...string) string {
	if enc := queryStrings(pairs...).Encode(); enc != "" {
		return base + "?" + enc
	}
	return base
}

func positiveParam(n, capMax int) string {
	if n <= 0 {
		return ""
	}
	if capMax > 0 && n > capMax {
		n = capMax
	}
	return strconv.Itoa(n)
}

func (c *Client) ControlProjects(ctx context.Context, out any) error {
	return c.RequestWithHeaders(ctx, http.MethodGet, "/api/projects", nil, nil, out, 0)
}
func (c *Client) ControlProjectView(ctx context.Context, projectID string) (ProjectView, error) {
	return Do[ProjectView](ctx, c, http.MethodGet, projectPath(projectID), nil)
}
func (c *Client) ControlCreateProject(ctx context.Context, revision int64, name, workspace, dataset string, agentAccess map[string]string, out any) error {
	input := map[string]any{"expected_revision": revision, "name": name}
	if workspace != "" {
		input["workspace"] = workspace
	}
	if dataset != "" {
		input["dataset_id"] = dataset
	}
	if agentAccess != nil {
		input["agent_access"] = agentAccess
	}
	return c.RequestWithHeaders(ctx, http.MethodPost, "/api/projects", nil, input, out, 0)
}
func (c *Client) ControlRenameProject(ctx context.Context, revision int64, projectID, name string, out any) error {
	return c.RequestWithHeaders(ctx, http.MethodPut, projectPath(projectID)+"/name", nil, map[string]any{"expected_revision": revision, "name": name}, out, 0)
}
func (c *Client) ControlUpdateOverrides(ctx context.Context, revision int64, projectID, agentID string, fields map[string]any, out any) error {
	return c.RequestWithHeaders(ctx, http.MethodPut, projectPath(projectID)+"/overrides", nil, map[string]any{"expected_revision": revision, "agent_id": agentID, "fields": fields}, out, 0)
}
func (c *Client) ControlSetProjectAutoCapture(ctx context.Context, projectID string, enabled bool, out any) error {
	return c.RequestWithHeaders(ctx, http.MethodPut, projectPath(projectID)+"/auto-capture", nil, map[string]bool{"enabled": enabled}, out, 0)
}
func (c *Client) ControlReconcileProject(ctx context.Context, revision int64, projectID string, out any) error {
	return c.RequestWithHeaders(ctx, http.MethodPost, projectPath(projectID)+"/reconcile", nil, map[string]any{"expected_revision": revision}, out, 0)
}
func (c *Client) ControlPrepareCommon(ctx context.Context, reconcile bool, revision int64, out any) error {
	path := "/api/common"
	if reconcile {
		path = "/api/common/reconcile"
	}
	return c.RequestWithHeaders(ctx, http.MethodPost, path, nil, map[string]any{"expected_revision": revision}, out, 0)
}
func (c *Client) ControlDeleteProject(ctx context.Context, projectID, datasetID string) error {
	return c.RequestWithHeaders(ctx, http.MethodDelete, controlQueryPath(projectPath(projectID), "dataset_id", datasetID), nil, nil, nil, 0)
}
func (c *Client) ControlSetToolEvidenceSetting(ctx context.Context, revision int64, projectID string, enabled *bool, out any) error {
	path := "/api/tool-evidence/settings"
	if projectID != "" {
		path = projectPath(projectID) + "/tool-evidence/settings"
	}
	return c.RequestWithHeaders(ctx, http.MethodPut, path, nil, map[string]any{"expected_revision": revision, "enabled": enabled}, out, 0)
}
func (c *Client) ControlConnections(ctx context.Context, force bool, out any) error {
	path := "/api/connections"
	if force {
		path += "?force=1"
	}
	return c.RequestWithHeaders(ctx, http.MethodGet, path, nil, nil, out, 0)
}
func (c *Client) ControlUpdateConnectionEnvironment(ctx context.Context, payload, out any) error {
	return c.RequestWithHeaders(ctx, http.MethodPost, "/api/connections/environment", nil, payload, out, 0)
}
func (c *Client) ControlConnectionAction(ctx context.Context, method, connectionID, action string, payload, out any) error {
	return c.RequestWithHeaders(ctx, method, "/api/connections/"+segment(connectionID)+"/"+action, nil, payload, out, 0)
}
func (c *Client) ControlGeneration(ctx context.Context, out any) error {
	return c.RequestWithHeaders(ctx, http.MethodGet, "/api/generation", nil, nil, out, 0)
}
func (c *Client) ControlGenerationAgentModels(ctx context.Context, kind string, out any) error {
	return c.RequestWithHeaders(ctx, http.MethodGet, controlQueryPath("/api/generation/agent-models", "kind", kind), nil, nil, out, 0)
}
func (c *Client) ControlSaveGenerationProfile(ctx context.Context, profileID string, payload, out any) error {
	return c.RequestWithHeaders(ctx, http.MethodPut, "/api/generation/profiles/"+segment(profileID), nil, payload, out, 0)
}
func (c *Client) ControlValidateGeneration(ctx context.Context, payload, out any) error {
	return c.RequestWithHeaders(ctx, http.MethodPost, "/api/generation/validate", nil, payload, out, 0)
}
func (c *Client) ControlDeleteGenerationProfile(ctx context.Context, profileID string, payload, out any) error {
	return c.RequestWithHeaders(ctx, http.MethodPost, "/api/generation/profiles/"+segment(profileID)+"/delete", nil, payload, out, 0)
}
func (c *Client) ControlActivateGeneration(ctx context.Context, payload, out any) error {
	return c.RequestWithHeaders(ctx, http.MethodPost, "/api/generation/activate", nil, payload, out, 0)
}
func (c *Client) ControlRuntimeMonitor(ctx context.Context, includeLogs bool, out any) error {
	path := "/api/runtime/monitor"
	if includeLogs {
		path += "?include_logs=1"
	}
	return c.RequestWithHeaders(ctx, http.MethodGet, path, nil, nil, out, 0)
}
func (c *Client) ControlCompletionHealth(ctx context.Context, out any) error {
	return c.RequestWithHeaders(ctx, http.MethodGet, "/api/completion/health", nil, nil, out, 0)
}
func (c *Client) ControlOverviewBootstrap(ctx context.Context, days, recentLimit, activityLimit, recallLimit int, out any) error {
	path := controlQueryPath("/api/overview/bootstrap", "days", positiveParam(days, 0), "recent_limit", positiveParam(recentLimit, 50), "activity_limit", positiveParam(activityLimit, 50), "recall_limit", positiveParam(recallLimit, 50))
	return c.RequestWithHeaders(ctx, http.MethodGet, path, nil, nil, out, ControlPageLimitBytes)
}
func (c *Client) ControlSessionHistory(ctx context.Context, datasetID, sessionID, userID, agentID, cursor string, qaOffset, traceOffset, limit int, out any) error {
	path := controlQueryPath("/api/raw-records/session-history", "dataset_id", datasetID, "session_id", sessionID, "qa_offset", strconv.Itoa(qaOffset), "trace_offset", strconv.Itoa(traceOffset), "limit", strconv.Itoa(limit), "user_id", userID, "agent_id", agentID, "history_cursor", cursor)
	return c.RequestWithHeaders(ctx, http.MethodGet, path, nil, nil, out, SessionHistoryLimitBytes)
}
func (c *Client) ControlKnowledgeRecalls(ctx context.Context, datasetID, documentID string, out any) error {
	return c.RequestWithHeaders(ctx, http.MethodGet, controlQueryPath("/api/knowledge/recalls", "dataset_id", datasetID, "document_id", documentID), nil, nil, out, 0)
}
func (c *Client) ControlRecallEvents(ctx context.Context, limit int, out any) error {
	return c.RequestWithHeaders(ctx, http.MethodGet, "/api/knowledge/recall-events?limit="+strconv.Itoa(min(100, limit)), nil, nil, out, 0)
}
func (c *Client) ScanHistoryImports(ctx context.Context, req wire.HistoryImportScanRequest) (wire.HistoryImportScanResponse, error) {
	return DoWithLimit[wire.HistoryImportScanResponse](ctx, c, http.MethodPost, "/api/history-imports/scan", req, SessionHistoryLimitBytes)
}
func (c *Client) RunHistoryImport(ctx context.Context, req wire.HistoryImportRunRequest) (wire.HistoryImportRunResponse, error) {
	return DoWithLimit[wire.HistoryImportRunResponse](ctx, c, http.MethodPost, "/api/history-imports", req, SessionHistoryLimitBytes)
}
func (c *Client) GetHistoryImportStatus(ctx context.Context, projectID string) (wire.HistoryImportStatusResponse, error) {
	return DoWithLimit[wire.HistoryImportStatusResponse](ctx, c, http.MethodGet, controlQueryPath("/api/history-imports/status", "project_id", projectID), nil, SessionHistoryLimitBytes)
}
