package mcp

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/gateway/recall"
)

var errRememberUnavailable = errors.New("remember service unavailable")

type toolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type tool struct {
	toolDefinition
	call func(context.Context, domain.Agent, json.RawMessage) (any, error)
}

func bindTool[Args, Result any](def toolDefinition, call func(context.Context, domain.Agent, Args) (Result, error)) tool {
	return tool{def, func(ctx context.Context, agent domain.Agent, raw json.RawMessage) (any, error) {
		var args Args
		if json.Unmarshal(raw, &args) != nil {
			return nil, domain.ErrInvalidArgument
		}
		return call(ctx, agent, args)
	}}
}

func schema(properties map[string]any, required ...string) map[string]any {
	if required == nil {
		required = []string{}
	}
	return map[string]any{"type": "object", "properties": properties, "required": required}
}

func (s *Server) memoryTools() []tool {
	text := map[string]string{"type": "string"}
	remember := schema(map[string]any{
		"project_id": text, "project_path": text, "content": text, "session_id": text, "message_id": text,
		"idempotency_key": text, "context_date": text, "metadata": map[string]string{"type": "object"},
		"scope": text, "title": text, "statement": text, "why_learned": text, "lesson_type": text, "state_key": text,
		"source_message_ids": map[string]any{"type": "array", "items": text, "minItems": 1, "maxItems": 100,
			"description": "Source entry_id values from read_archive in this session."},
		"search_terms": map[string]any{"type": "array", "items": text},
		"kind":         map[string]any{"type": "string", "enum": []string{"document", "capture_qa", "capture_trace", "memory"}, "default": "document"},
		"auto_capture": map[string]any{"type": "boolean", "default": false},
	})
	remember["anyOf"] = []map[string][]string{{"required": {"project_id"}}, {"required": {"project_path"}}}
	remember["if"] = map[string]any{"required": []string{"kind"}, "properties": map[string]any{"kind": map[string]any{"const": "memory"}}}
	remember["then"] = map[string]any{"required": []string{"session_id", "title", "statement", "why_learned", "lesson_type", "source_message_ids"}}
	remember["else"] = map[string]any{"required": []string{"content"}}
	return []tool{
		bindTool(toolDefinition{"remember", "Save content to an authorized project.", remember}, s.remember),
		bindTool(toolDefinition{"recall", `Search authorized project and common distilled memories (fast query). Use when you need prior decisions, conventions, bug pitfalls, or component relationships beyond auto-recalled items. Always supply 1–4 queries (synonyms, bilingual terms, exact symbols/paths) when wording may vary. Use mode="graph" for component dependencies or impact analysis. Results include document_id, session_id, and source_entry_ids; call read_archive when you need exact original wording/context.`, schema(map[string]any{
			"project_id": text, "project_path": text, "query": text, "kind": text,
			"queries": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string", "maxLength": recall.MaxExpandedQueryRunes},
				"maxItems":    recall.MaxExpandedQueries,
				"description": `Provide 1–4 synonyms, bilingual variants, or specific tool or symbol names for lexical and graph recall. Example: query="包管理器", queries=["pnpm", "npm", "package manager", "依赖管理"].`,
			},
			"mode":  map[string]any{"type": "string", "enum": []string{"hybrid", "graph", "chunks"}, "default": "hybrid"},
			"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 50, "default": 10},
		}, "query")}, s.recall),
		{toolDefinition{"health", "Show engine health and authorized scopes.", schema(map[string]any{})}, s.health},
		bindTool(toolDefinition{"remember_status", "Check the status of a previously submitted remember task.", schema(map[string]any{
			"task_id": text,
		}, "task_id")}, s.rememberStatus),
		bindTool(readArchiveToolDef(), s.cfg.Archive.ReadArchive),
	}
}

type projectSelector struct {
	ProjectID   string `json:"project_id"`
	ProjectPath string `json:"project_path"`
}

func (sel projectSelector) empty() bool {
	return sel.ProjectID == "" && sel.ProjectPath == ""
}

func selectProject(ctx context.Context, store *domain.Store, sel projectSelector) (domain.Project, error) {
	if sel.empty() {
		return domain.Project{}, domain.ErrInvalidArgument
	}
	if sel.ProjectID == "" {
		return store.MatchProjectByPath(ctx, sel.ProjectPath)
	}
	project, err := store.GetProject(ctx, sel.ProjectID)
	if err != nil || sel.ProjectPath == "" {
		return project, err
	}
	matched, err := store.MatchProjectByPath(ctx, sel.ProjectPath)
	if err == nil && matched.ID != project.ID {
		return project, domain.ErrInvalidArgument
	}
	return project, err
}

func (s *Server) rememberProject(ctx context.Context, agent domain.Agent, args rememberArgs) (domain.Project, error) {
	memory := args.Kind == engine.IngestKindMemory
	if !memory {
		unlock := s.lockRegistry()
		defer unlock()
	}
	project, err := selectProject(ctx, s.store, args.projectSelector)
	if err != nil {
		return project, err
	}
	if recall.IsProtectedProject(project) {
		return project, domain.ErrForbidden
	}
	if memory {
		return project, nil
	}
	acl, _, err := s.store.GatewayAccess(ctx, project.ID, project.DatasetID, agent.ID)
	if err != nil {
		return project, err
	}
	if acl.Access != domain.AccessMaintain || args.AutoCapture && !acl.CanCapture {
		return project, domain.ErrForbidden
	}
	if strings.TrimSpace(project.DatasetID) == "" {
		return project, engine.ErrUnavailable
	}
	return project, nil
}

type rememberArgs struct {
	projectSelector
	engine.SessionMemory
	Scope          string            `json:"scope"`
	Content        string            `json:"content"`
	Kind           engine.IngestKind `json:"kind"`
	AutoCapture    bool              `json:"auto_capture"`
	SessionID      string            `json:"session_id"`
	MessageID      string            `json:"message_id"`
	IdempotencyKey string            `json:"idempotency_key"`
	ContextDate    string            `json:"context_date"`
	Metadata       map[string]any    `json:"metadata"`
}

func randomID() string {
	var id [16]byte
	rand.Read(id[:])
	return hex.EncodeToString(id[:])
}

func hash(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func (args rememberArgs) contents() (keyContent, content, rawContent any) {
	raw := json.RawMessage(args.Content)
	isObject := args.Kind != engine.IngestKindDocument && object(raw) && json.Valid(raw)
	if isObject {
		rawContent = raw
	}
	if args.Kind == engine.IngestKindMemory {
		return args.SessionMemory, args.SessionMemory, rawContent
	}
	if isObject {
		var parsed any
		dec := json.NewDecoder(strings.NewReader(args.Content))
		dec.UseNumber()
		if err := dec.Decode(&parsed); err == nil {
			if canonicalJSON, err := json.Marshal(parsed); err == nil {
				return parsed, json.RawMessage(canonicalJSON), raw
			}
			return parsed, raw, raw
		}
	}
	return args.Content, args.Content, rawContent
}

func deterministicRememberKey(agentID, receiptUser, datasetID string, args rememberArgs, canonicalContent any) string {
	if key := strings.TrimSpace(args.IdempotencyKey); key != "" {
		return key
	}
	if args.SessionID != "" && args.MessageID != "" {
		identity, _ := json.Marshal([]string{receiptUser, datasetID, args.SessionID, args.MessageID, string(args.Kind)})
		return "mcp:" + hash(identity)
	}
	var canonicalMeta any
	if len(args.Metadata) > 0 {
		canonicalMeta = args.Metadata
	}
	identity, _ := json.Marshal([]any{
		agentID,
		receiptUser,
		datasetID,
		string(args.Kind),
		args.SessionID,
		args.MessageID,
		canonicalContent,
		strings.TrimSpace(args.ContextDate),
		canonicalMeta,
	})
	return "mcp:" + hash(identity)
}

func (s *Server) remember(ctx context.Context, agent domain.Agent, args rememberArgs) (any, error) {
	if args.Kind == "" {
		args.Kind = engine.IngestKindDocument
	}
	switch args.Kind {
	case engine.IngestKindMemory:
		if args.Scope == "common" || args.ProjectID == "common" || args.AutoCapture {
			return nil, domain.ErrForbidden
		}
		if args.Scope != "" && args.Scope != "project" || strings.TrimSpace(args.SessionID) == "" ||
			strings.TrimSpace(args.Title) == "" || strings.TrimSpace(args.Statement) == "" ||
			strings.TrimSpace(args.WhyLearned) == "" || len(args.SourceMessageIDs) == 0 {
			return nil, domain.ErrInvalidArgument
		}
	case engine.IngestKindDocument, engine.IngestKindCaptureQA, engine.IngestKindCaptureTrace:
		if strings.TrimSpace(args.Content) == "" {
			return nil, domain.ErrInvalidArgument
		}
	default:
		return nil, domain.ErrInvalidArgument
	}
	project, err := s.rememberProject(ctx, agent, args)
	if err != nil {
		s.observeUnassociatedWorkspace(ctx, agent, args.projectSelector, err, "mcp_remember")
		return nil, err
	}
	userID := recall.AgentUserID(agent)
	receiptUser := userID
	if receiptUser == "" {
		receiptUser = agent.ID
	}
	canonicalForKey, content, rawContent := args.contents()
	key := deterministicRememberKey(agent.ID, receiptUser, project.DatasetID, args, canonicalForKey)
	svc := s.rememberService()
	if svc == nil {
		return nil, errRememberUnavailable
	}
	return svc.Remember(ctx, RememberRequest{
		Agent:          agent,
		Project:        project,
		UserID:         userID,
		ReceiptUser:    receiptUser,
		Kind:           args.Kind,
		Automatic:      args.AutoCapture,
		Content:        content,
		RawContent:     rawContent,
		SessionID:      args.SessionID,
		MessageID:      args.MessageID,
		IdempotencyKey: key,
		ContextDate:    args.ContextDate,
		Metadata:       args.Metadata,
	})
}

type rememberStatusArgs struct {
	TaskID string `json:"task_id"`
}

func (s *Server) rememberStatus(ctx context.Context, agent domain.Agent, args rememberStatusArgs) (any, error) {
	taskID := strings.TrimSpace(args.TaskID)
	if taskID == "" {
		return nil, domain.ErrInvalidArgument
	}
	svc := s.rememberService()
	if svc == nil {
		return nil, errRememberUnavailable
	}
	return svc.LookupTask(ctx, agent, taskID)
}
