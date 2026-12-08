package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/gateway/recall"
	"github.com/zwhu/memlane/kit/daemon"
)

type authorizedScope = recall.AuthorizedScope

func (s *Server) resolveScopes(ctx context.Context, agent domain.Agent, selected projectSelector, allowEmpty bool) ([]recall.AuthorizedScope, string, error) {
	unlock := s.lockRegistry()
	defer unlock()
	selected = selected.normalized()
	var projects []domain.Project
	var projectID string
	explicit := !selected.empty()
	if explicit {
		project, err := selectProject(ctx, s.store, selected)
		if err != nil {
			return nil, "", err
		}
		projectID = project.ID
		projects = []domain.Project{project}
	}

	out, err := recall.ResolveScopes(ctx, recall.ResolveInput{
		Store: s.store, Agent: agent, UserID: recall.AgentUserID(agent), Projects: projects, Explicit: explicit, AllowEmpty: allowEmpty,
	})
	return out.Scopes, projectID, err
}

type RecallObservation struct {
	AgentID    string             `json:"agent_id"`
	EventID    string             `json:"event_id"` // Empty when the query was not persisted.
	Channel    string             `json:"channel"`
	ReceivedAt string             `json:"received_at"`
	Hits       []domain.RecallHit `json:"hits"`
}

type recallArgs struct {
	projectSelector
	AllAuthorized bool              `json:"all_authorized"`
	Query         string            `json:"query"`
	Queries       json.RawMessage   `json:"queries"`
	Kind          string            `json:"kind"`
	Mode          engine.SearchMode `json:"mode"`
	Limit         int               `json:"limit"`
}

func (s *Server) readArchive(ctx context.Context, agent domain.Agent, req ReadArchiveRequest) (any, error) {
	parsed, err := validateReadArchiveRequest(req)
	if err != nil {
		return nil, err
	}
	unlock := s.lockRegistry()
	projects, err := authorizedArchiveProjects(ctx, s.store, agent, parsed.projectID, parsed.projectPath)
	unlock()
	if err != nil {
		s.observeUnassociatedWorkspace(ctx, agent, projectSelector{ProjectID: parsed.projectID, ProjectPath: parsed.projectPath}, err, "mcp_read_archive")
		return nil, err
	}
	scopeKey := "anchor"
	switch {
	case parsed.hasProject:
		scopeKey = "project:" + projects[0].ID
	case req.AllAuthorized:
		scopeKey = "all_authorized"
	}
	if !s.burst.allow(agent.ID, scopeKey) {
		return map[string]any{
			"rate_limited": true,
			"messages":     []ArchiveMessage{},
			"message":      fmt.Sprintf("Per-turn recall query budget (%d) exhausted; stop querying and answer with gathered evidence.", s.burst.budget()),
		}, nil
	}
	if svc, ok := s.cfg.Archive.(*DefaultArchiveService); ok {
		return svc.readArchiveAuthorized(ctx, agent, parsed, projects)
	}
	return s.cfg.Archive.ReadArchive(ctx, agent, req)
}

func (s *Server) recall(ctx context.Context, agent domain.Agent, args recallArgs) (any, error) {
	args.projectSelector = args.projectSelector.normalized()
	if strings.TrimSpace(args.Query) == "" || args.Limit < 0 {
		return nil, domain.ErrInvalidArgument
	}
	// Require either an explicit project selector (single-project isolation + optional authorized common)
	// or explicit all_authorized=true (deliberate cross-project recall), never both or neither.
	if hasProject := !args.projectSelector.empty(); hasProject == args.AllAuthorized {
		return nil, domain.ErrInvalidArgument
	}
	expandedQueries, err := recall.ParseExpandedQueries(args.Query, args.Queries)
	if err != nil {
		return nil, err
	}
	if strings.EqualFold(strings.TrimSpace(args.Kind), "code") {
		return nil, domain.ErrInvalidArgument
	}
	mode := engine.SearchMode(strings.TrimSpace(string(args.Mode)))
	if mode == "" {
		mode = engine.SearchModeChunks
	}
	if mode != engine.SearchModeChunks {
		return nil, domain.ErrInvalidArgument
	}
	if args.Limit == 0 {
		args.Limit = 10
	}
	args.Limit = min(args.Limit, 50)
	scopes, projectID, err := s.resolveScopes(ctx, agent, args.projectSelector, false)
	if err != nil {
		s.observeUnassociatedWorkspace(ctx, agent, args.projectSelector, err, "mcp_recall")
		return nil, err
	}
	scopeKey := "all_authorized"
	if !args.AllAuthorized {
		scopeKey = "project:" + projectID
	}
	if !s.burst.allow(agent.ID, scopeKey) {
		return map[string]any{
			"rate_limited": true,
			"hits":         []engine.SearchHit{},
			"message":      fmt.Sprintf("Per-turn recall query budget (%d) exhausted; stop querying and answer with gathered evidence.", s.burst.budget()),
		}, nil
	}

	searchCtx, cancel := context.WithTimeout(ctx, s.cfg.SearchTimeout)
	started := time.Now()
	out, err := recall.Execute(searchCtx, recall.SearchOptions{
		Engine:  s.cfg.Engine,
		Scopes:  scopes,
		Query:   args.Query,
		Queries: expandedQueries,
		Mode:    mode,
		Limit:   args.Limit,
		Kind:    args.Kind,
	})
	cancel()
	if elapsed := time.Since(started); errors.Is(err, context.DeadlineExceeded) || elapsed >= 2*time.Second {
		reason := "slow_search"
		if errors.Is(err, context.DeadlineExceeded) {
			reason = "engine_timeout"
		} else if errors.Is(err, context.Canceled) {
			reason = "client_canceled"
		}
		log.Printf("gateway search diagnostic endpoint=mcp_recall mode=%s scopes=%d elapsed_ms=%d reason=%s",
			mode, len(scopes), elapsed.Milliseconds(), reason)
	}
	if err != nil {
		return nil, err
	}

	recorded := make([]domain.RecallHit, 0, len(out.Hits))
	for _, hit := range out.Hits {
		recorded = append(recorded, domain.RecallHit{DatasetID: hit.DatasetID, DocumentID: hit.DocumentID})
	}
	at, id := domain.NowUTCNS(), "mcp:"+randomID()
	if _, err := s.store.RecordRecallQuery(ctx, domain.RecallEventInput{
		AgentID:    agent.ID,
		EventID:    id,
		Channel:    "explicit",
		ReceivedAt: at,
		Hits:       recorded,
		Queries:    recall.CanonicalAuditQueries(args.Query, expandedQueries),
	}); err != nil {
		log.Printf("mcp recall record query: %s", daemon.RedactLogLine(err.Error()))
		id = ""
	}
	if s.cfg.OnRecall != nil {
		s.cfg.OnRecall(RecallObservation{AgentID: agent.ID, EventID: id, Channel: "mcp", ReceivedAt: at, Hits: recorded})
	}
	reply := map[string]any{
		"hits":    out.Hits,
		"channel": "mcp",
		"partial": out.Partial,
	}
	if len(out.ScopeErrors) > 0 {
		reply["scope_errors"] = out.ScopeErrors
	}
	return reply, nil
}

func (s *Server) health(ctx context.Context, agent domain.Agent, _ json.RawMessage) (any, error) {
	status, err := s.cfg.Engine.Health(ctx)
	if err != nil {
		return nil, err
	}
	scopes, _, err := s.resolveScopes(ctx, agent, projectSelector{}, true)
	if err != nil {
		return nil, err
	}
	status.StorePath = ""
	return map[string]any{"engine": status, "scopes": scopes}, nil
}
