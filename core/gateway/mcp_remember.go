package gateway

import (
	"context"
	"encoding/json"
	"maps"
	"strings"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/gateway/mcp"
	"github.com/zwhu/memlane/core/hooks"
)

type rememberService struct{ server *Server }

func (m rememberService) Remember(ctx context.Context, in mcp.RememberRequest) (mcp.RememberResult, error) {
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
		store := m.server.store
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
			_, err := m.server.store.RecordCaptureFilterEvent(ctx, domain.CaptureFilterEvent{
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
	task, key, _, deduplicated, err := m.server.enqueueCapture(ctx, req, in.Agent, in.Project, fields, in.Automatic, true)
	if err != nil {
		return mcp.RememberResult{}, err
	}
	return mcp.RememberResult{OK: true, Status: "pending", TaskID: task, IdempotencyKey: key, DatasetID: in.Project.DatasetID, Deduplicated: deduplicated}, nil
}

func (m rememberService) LookupTask(ctx context.Context, agent domain.Agent, task string) (mcp.TaskStatusResult, error) {
	row, err := m.server.store.GatewayTask(ctx, agent.ID, task)
	if err != nil {
		return mcp.TaskStatusResult{}, err
	}
	return mcp.TaskStatusResult{OK: true, TaskID: row.TaskID, ProjectID: row.ProjectID, DatasetID: row.DatasetID,
		Status: row.CapturePhase, Saved: row.CapturePhase == "saved", EntryID: row.EntryID, DocumentID: row.DocumentID,
		IdempotencyKey: row.Key, UpdatedAt: row.UpdatedAt, LastError: row.ErrorCode}, nil
}

func (s *Server) MCPRememberService() mcp.RememberService { return rememberService{s} }

const mcpQueuedMessage = "已接收，等待保存"
