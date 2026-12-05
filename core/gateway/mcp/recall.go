package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"strings"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/gateway/recall"
	"github.com/zwhu/memlane/kit/daemon"
)

type authorizedScope = recall.AuthorizedScope

func (s *Server) scopes(ctx context.Context, agent domain.Agent, selected projectSelector, kind string, health bool) ([]authorizedScope, error) {
	unlock := s.lockRegistry()
	defer unlock()
	var projects []domain.Project
	explicit := !selected.empty()
	if explicit {
		project, err := s.selectedProject(ctx, selected)
		if err != nil {
			return nil, err
		}
		projects = []domain.Project{project}
	}
	if s.cfg.Unified != nil {
		if !explicit {
			var err error
			projects, err = s.cfg.Unified.ListProjects(ctx)
			if err != nil {
				return nil, err
			}
		}
		out := make([]authorizedScope, 0, len(projects))
		for _, project := range projects {
			acl, _, err := s.cfg.Unified.GatewayAccess(ctx, project.ID, project.DatasetID, agent.ID)
			if err == nil && (acl.Access == domain.AccessRead || acl.Access == domain.AccessMaintain) {
				out = append(out, authorizedScope{Scope: engine.Scope{DatasetID: project.DatasetID}, ProjectID: project.ID, Kind: recall.ScopeKindProject})
			} else if err != nil && !errors.Is(err, domain.ErrForbidden) {
				return nil, err
			}
		}
		if len(out) == 0 && !health {
			return nil, domain.ErrForbidden
		}
		return out, nil
	}
	out, err := recall.ResolveScopes(ctx, recall.ResolveInput{
		Store:      s.cfg.Store,
		Agent:      agent,
		UserID:     recall.AgentUserID(agent),
		Projects:   projects,
		Explicit:   explicit,
		AllowEmpty: health,
	})
	if err != nil {
		return nil, err
	}
	return out.Scopes, nil
}

type RecallObservation struct {
	AgentID    string             `json:"agent_id"`
	EventID    string             `json:"event_id"` // Empty when the query was not persisted.
	Channel    string             `json:"channel"`
	ReceivedAt string             `json:"received_at"`
	Hits       []domain.RecallHit `json:"hits"`
}

func (s *Server) recall(ctx context.Context, agent domain.Agent, raw json.RawMessage) (any, error) {
	var args struct {
		projectSelector
		Query   string            `json:"query"`
		Queries json.RawMessage   `json:"queries"`
		Kind    string            `json:"kind"`
		Mode    engine.SearchMode `json:"mode"`
		Limit   int               `json:"limit"`
	}
	if json.Unmarshal(raw, &args) != nil || strings.TrimSpace(args.Query) == "" || args.Limit < 0 {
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
		mode = engine.SearchModeHybrid
	}
	switch mode {
	case engine.SearchModeHybrid, engine.SearchModeGraph, engine.SearchModeChunks:
	default:
		return nil, domain.ErrInvalidArgument
	}
	if args.Limit == 0 {
		args.Limit = 10
	}
	args.Limit = min(args.Limit, 50)
	scopes, err := s.scopes(ctx, agent, args.projectSelector, args.Kind, false)
	if err != nil {
		s.observeUnassociatedWorkspace(ctx, agent, args.projectSelector, err, "mcp_recall")
		return nil, err
	}

	searchCtx, cancel := context.WithTimeout(ctx, s.cfg.SearchTimeout)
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
	if err != nil {
		return nil, err
	}

	recorded := make([]domain.RecallHit, 0, len(out.Hits))
	for _, hit := range out.Hits {
		recorded = append(recorded, domain.RecallHit{DatasetID: hit.DatasetID, DocumentID: hit.DocumentID})
	}
	at, id := domain.NowUTCNS(), "mcp:"+randomID()
	recorder := s.cfg.Store.RecordRecallQuery
	if s.cfg.Unified != nil {
		recorder = s.cfg.Unified.RecordRecallQuery
	}
	if _, err := recorder(ctx, domain.RecallEventInput{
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
		"hits":               out.Hits,
		"channel":            "mcp",
		"mode":               mode,
		"degraded_to_chunks": out.DegradedToChunks,
		"partial":            out.Partial,
	}
	if len(out.ScopeErrors) > 0 {
		reply["scope_errors"] = out.ScopeErrors
	}
	if out.GraphContext != nil {
		reply["graph_context"] = out.GraphContext
	}
	return reply, nil
}

func (s *Server) health(ctx context.Context, agent domain.Agent, _ json.RawMessage) (any, error) {
	status, err := s.cfg.Engine.Health(ctx)
	if err != nil {
		return nil, err
	}
	scopes, err := s.scopes(ctx, agent, projectSelector{}, "", true)
	if err != nil {
		return nil, err
	}
	status.StorePath = ""
	return map[string]any{"engine": status, "scopes": scopes}, nil
}
