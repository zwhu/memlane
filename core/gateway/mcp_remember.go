package gateway

import (
	"context"
	"encoding/json"
	"maps"
	"strings"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/gateway/mcp"
	"github.com/zwhu/memlane/core/gateway/tracepolicy"
	"github.com/zwhu/memlane/core/hooks"
)

type rememberService struct{ server *Server }

func (m rememberService) Remember(ctx context.Context, in mcp.RememberRequest) (mcp.RememberResult, error) {
	switch in.Kind {
	case engine.IngestKindDocument, engine.IngestKindCaptureQA, engine.IngestKindCaptureTrace:
	default:
		return mcp.RememberResult{}, domain.ErrInvalidArgument
	}
	session := firstNonEmptyString(in.SessionID, in.IdempotencyKey, in.Agent.ID)
	content, err := decodeRememberContent(in.Content)
	if err != nil {
		return mcp.RememberResult{}, err
	}
	fields, object := content.(map[string]any)
	if in.Kind == engine.IngestKindDocument {
		if body, ok := content.(string); !ok || strings.TrimSpace(body) == "" {
			return mcp.RememberResult{}, domain.ErrInvalidArgument
		}
	} else {
		if !object || !validArchiveContent(in.Kind, fields) {
			return mcp.RememberResult{}, domain.ErrInvalidArgument
		}
		if in.RawContent != nil {
			original, err := decodeRememberContent(in.RawContent)
			originalFields, object := original.(map[string]any)
			if err != nil || !object || !validArchiveContent(in.Kind, originalFields) {
				return mcp.RememberResult{}, domain.ErrInvalidArgument
			}
		}
	}
	command := hooks.TraceCommand{}
	if in.Kind == engine.IngestKindCaptureTrace && in.Automatic {
		store := m.server.store
		acl, _, err := store.GatewayAccess(ctx, in.Project.ID, in.Project.DatasetID, in.Agent.ID)
		if err != nil {
			return mcp.RememberResult{}, err
		}
		if hooks.IsSelfCaptureTool(tracepolicy.ToolName(fields)) {
			return mcp.RememberResult{OK: true, Status: "skipped", DatasetID: in.Project.DatasetID}, nil
		}
		normalized := maps.Clone(fields)
		var uncertain bool
		command, uncertain = tracepolicy.NormalizeAdmission("", nil, normalized, in.Agent.Kind)
		// Observed before the skip policies, as on the HTTP /ingest path.
		m.server.observeAnchorAdoption(ctx, in.Agent, in.Project, in.SessionID, normalized, command)
		defaults, err := store.GetRegistryDefaults(ctx)
		if err != nil {
			return mcp.RememberResult{}, err
		}
		if !acl.CanAutoProcess || !computeToolEvidenceSettings(defaults.ToolEvidenceJSON, &in.Project.ToolEvidenceJSON).Effective {
			return mcp.RememberResult{OK: true, Status: "skipped", DatasetID: in.Project.DatasetID}, nil
		}
		if tracepolicy.LowSignalAutoTrace(in.Agent.Kind, normalized, command, uncertain) {
			m.server.touchSessionExtractSchedule(ctx, in.Project.DatasetID, session, in.Agent.ID, firstNonEmptyString(in.ReceiptUser, in.Agent.PrincipalID, in.Agent.ID))
			return mcp.RememberResult{OK: true, Status: "skipped", DatasetID: in.Project.DatasetID}, nil
		}
		fields = normalized
	}
	for _, content := range []any{content, in.RawContent, []any{in.Metadata, in.ContextDate, in.MessageID, session, in.UserID}} {
		content, err := decodeRememberContent(content)
		if err != nil {
			return mcp.RememberResult{}, err
		}
		if result := hooks.EvaluateCaptureFilter(hooks.CaptureFilterInput{Host: in.Agent.Kind, Kind: string(in.Kind), Content: content}); result.Blocked {
			_, err := m.server.recordCaptureFilter(ctx, in.Project.ID, in.Agent.ID, session, result)
			return mcp.RememberResult{Status: "filtered", DatasetID: in.Project.DatasetID}, err
		}
	}
	if in.Kind == engine.IngestKindCaptureTrace {
		if !in.Automatic {
			command = hooks.ResolveTraceCommand(fields)
		}
		fields = tracepolicy.RetainWithCommand(fields, command)
	}
	if in.Kind == engine.IngestKindCaptureQA && strings.TrimSpace(in.ContextDate) == "" {
		in.ContextDate = captureQAContextDate(fields)
	}
	payload, err := json.Marshal(content)
	if err != nil {
		return mcp.RememberResult{}, domain.ErrInvalidArgument
	}
	req := captureRequest{hookScope: hookScope{SessionID: session}, Kind: in.Kind, MessageID: in.MessageID,
		archiveSession: in.Kind == engine.IngestKindDocument && strings.TrimSpace(in.SessionID) == "",
		inboxPayload: inboxPayload{Content: payload, UserID: in.ReceiptUser, EngineUserID: in.UserID, IdempotencyKey: in.IdempotencyKey,
			SourceMeta: engine.SourceMeta{ContextDate: in.ContextDate, ExternalMetadata: in.Metadata}}}
	task, key, _, deduplicated, err := m.server.enqueueCapture(ctx, req, in.Agent, in.Project, fields, in.Automatic, true)
	if err != nil {
		return mcp.RememberResult{}, err
	}
	reply := mcp.RememberResult{OK: true, Status: "pending", TaskID: task, IdempotencyKey: key, DatasetID: in.Project.DatasetID, Deduplicated: deduplicated}
	return m.observe(ctx, in, reply)
}

func decodeRememberContent(content any) (any, error) {
	if raw, ok := content.(json.RawMessage); ok {
		if decodeJSONWithNumbers(raw, &content) != nil {
			return nil, domain.ErrInvalidArgument
		}
	}
	return content, nil
}

func (m rememberService) observe(ctx context.Context, in mcp.RememberRequest, reply mcp.RememberResult) (mcp.RememberResult, error) {
	w := m.server.inbox
	run := w.currentRun()
	wait, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if run == nil && !reply.Deduplicated && !in.Automatic && in.Kind != engine.IngestKindDocument {
		if err := w.deliverNewArchive(wait, reply.TaskID); err != nil && wait.Err() == nil {
			return mcp.RememberResult{}, err
		}
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		row, err := w.store.GatewayTask(wait, in.Agent.ID, reply.TaskID)
		if err != nil {
			if wait.Err() != nil {
				return reply, nil
			}
			return reply, err
		}
		status := rememberTaskStatus(row)
		switch status {
		case "unconfirmed":
			reply.Message = "原文已保存，提炼结果待核对"
		case "failed":
			reply.OK, reply.Message = false, "保存或提炼失败"
		case "saved":
			if run != nil && in.Kind == engine.IngestKindDocument && !extractionFinished(row.ExtractPhase) {
				status = "pending"
			}
		}
		if status != "pending" {
			reply.Status, reply.Saved = status, status == "saved"
			reply.EntryID, reply.DocumentID = row.EntryID, row.DocumentID
			return reply, nil
		}
		if run == nil {
			return reply, nil
		}
		select {
		case <-wait.Done():
			return reply, nil
		case <-run.drain:
			return reply, nil
		case <-run.done:
			return reply, nil
		case <-ticker.C:
		}
	}
}

func extractionFinished(phase string) bool {
	switch phase {
	case "succeeded", "reviewed_empty", "not_required":
		return true
	}
	return false
}

func rememberTaskStatus(row domain.UnifiedGatewayTask) string {
	switch {
	case row.Unknown || row.CapturePhase == "historical_unknown":
		return "unconfirmed"
	case row.CapturePhase == "failed" || row.ExtractPhase == "failed_permanent":
		return "failed"
	case row.CapturePhase == "saved":
		return "saved"
	default:
		return "pending"
	}
}

func (m rememberService) LookupTask(ctx context.Context, agent domain.Agent, task string) (mcp.TaskStatusResult, error) {
	row, err := m.server.store.GatewayTask(ctx, agent.ID, task)
	if err != nil {
		return mcp.TaskStatusResult{}, err
	}
	status := rememberTaskStatus(row)
	return mcp.TaskStatusResult{OK: true, TaskID: row.TaskID, ProjectID: row.ProjectID, DatasetID: row.DatasetID,
		Status: status, Saved: status == "saved", EntryID: row.EntryID, DocumentID: row.DocumentID,
		IdempotencyKey: row.Key, UpdatedAt: row.UpdatedAt, LastError: row.ErrorCode}, nil
}

func (s *Server) MCPRememberService() mcp.RememberService { return rememberService{s} }
