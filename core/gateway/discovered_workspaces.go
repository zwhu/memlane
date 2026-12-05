package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/kit/agents"
)

type discoveredWorkspaceView struct {
	Path       string `json:"path"`
	Name       string `json:"name"`
	AgentID    string `json:"agent_id,omitempty"`
	AgentKind  string `json:"agent_kind,omitempty"`
	LastSource string `json:"last_source,omitempty"`
	LastSeenAt string `json:"last_seen_at,omitempty"`
	SeenCount  int    `json:"seen_count"`
}

func resolveDiscoverableWorkspace(rawPath string) (string, bool) {
	rawPath = strings.TrimSpace(rawPath)
	if rawPath == "" || !filepath.IsAbs(rawPath) || strings.ContainsRune(rawPath, 0) {
		return "", false
	}
	clean := filepath.Clean(rawPath)
	info, err := os.Stat(clean)
	if err != nil || !info.IsDir() {
		return "", false
	}
	homeDir, _ := os.UserHomeDir()
	homeClean := ""
	homeResolved := ""
	if homeDir != "" {
		homeClean = filepath.Clean(homeDir)
		if r, err := filepath.EvalSymlinks(homeClean); err == nil {
			homeResolved = filepath.Clean(r)
		}
	}
	isTrivialRoot := func(dir string) bool {
		dir = filepath.Clean(dir)
		if dir == string(os.PathSeparator) || filepath.Dir(dir) == dir {
			return true
		}
		if homeClean != "" && dir == homeClean {
			return true
		}
		if r, err := filepath.EvalSymlinks(dir); err == nil {
			r = filepath.Clean(r)
			if r == string(os.PathSeparator) || filepath.Dir(r) == r {
				return true
			}
			if homeResolved != "" && r == homeResolved {
				return true
			}
		}
		return false
	}
	if isTrivialRoot(clean) {
		return "", false
	}
	// Prefer the enclosing git repository or worktree root (stopping before $HOME and /).
	for dir := clean; !isTrivialRoot(dir); dir = filepath.Dir(dir) {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return dir, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
	}
	return clean, true
}

func (s *Server) ObserveUnassociatedWorkspace(ctx context.Context, agent domain.Agent, workspacePath, source string) {
	s.registryMu.Lock()
	defer s.registryMu.Unlock()
	s.observeUnassociatedWorkspace(ctx, hookScope{Workspace: workspacePath}, agent, source)
}

func (s *Server) observeUnassociatedWorkspace(ctx context.Context, scope hookScope, agent domain.Agent, source string) {
	// Only record workspace-scoped misses; explicit unknown project_id calls do not imply an unlinked directory.
	if strings.TrimSpace(scope.ProjectID) != "" || strings.TrimSpace(scope.Workspace) == "" {
		return
	}
	workspace, ok := resolveDiscoverableWorkspace(scope.Workspace)
	if !ok {
		return
	}
	// If resolving up to the git root lands on an already-managed project, do not record it.
	// Fail closed on any unexpected DB error rather than recording a potentially managed path.
	if _, err := s.store.MatchProjectByPath(ctx, workspace); err == nil {
		return
	} else if !errors.Is(err, domain.ErrNotFound) {
		log.Printf("gateway check discovered workspace: %s", sanitizeError(err))
		return
	}
	if resolved, err := filepath.EvalSymlinks(workspace); err == nil && resolved != workspace {
		if _, err := s.store.MatchProjectByPath(ctx, resolved); err == nil {
			return
		} else if !errors.Is(err, domain.ErrNotFound) {
			log.Printf("gateway check resolved discovered workspace: %s", sanitizeError(err))
			return
		}
	}
	err := s.store.RecordDiscoveredWorkspace(ctx, domain.DiscoveredWorkspaceInput{
		WorkspacePath: workspace,
		Name:          filepath.Base(workspace),
		AgentID:       agent.ID,
		AgentKind:     agent.Kind,
		Source:        source,
		SessionID:     strings.TrimSpace(scope.SessionID),
	})
	if err != nil {
		log.Printf("gateway record discovered workspace: %s", sanitizeError(err))
	}
}

func (s *Server) markProjectWorkspacesLinked(ctx context.Context, projectID string, aliases []string) {
	if len(aliases) == 0 {
		return
	}
	if err := s.store.MarkDiscoveredWorkspacesLinked(ctx, projectID, aliases); err != nil {
		log.Printf("gateway mark discovered workspaces linked: %s", sanitizeError(err))
	}
}

type managedWorkspaceAliases struct {
	paths      map[string]struct{}
	identities agents.FileIdentitySet
}

func (aliases *managedWorkspaceAliases) add(raw string) {
	path := filepath.Clean(strings.TrimSpace(raw))
	if !filepath.IsAbs(path) {
		return
	}
	aliases.paths[path] = struct{}{}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		aliases.paths[resolved] = struct{}{}
	}
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		aliases.identities.Add(info)
	}
}

func pathCoveredByAliases(rawPath string, aliases *managedWorkspaceAliases) bool {
	if len(aliases.paths) == 0 || !filepath.IsAbs(rawPath) {
		return false
	}
	for path := filepath.Clean(rawPath); ; path = filepath.Dir(path) {
		if _, ok := aliases.paths[path]; ok {
			return true
		}
		if info, err := os.Stat(path); err == nil && aliases.identities.Contains(info) {
			return true
		}
		parent := filepath.Dir(path)
		if parent == path {
			return false
		}
	}
}

type workspaceHistoryCall struct {
	done     chan struct{}
	deadline <-chan struct{}
	result   []agents.HostWorkspace
}

type workspaceHistoryFlights struct {
	mu      sync.Mutex
	calls   map[string]*workspaceHistoryCall
	timeout time.Duration
}

func (f *workspaceHistoryFlights) run(ctx context.Context, key string, scan func(context.Context) []agents.HostWorkspace) []agents.HostWorkspace {
	if ctx.Err() != nil {
		return nil
	}
	f.mu.Lock()
	call := f.calls[key]
	if call == nil {
		timeout := f.timeout
		if timeout <= 0 {
			timeout = 15 * time.Second
		}
		// A caller can leave without cancelling the shared scan for other waiters.
		scanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
		call = &workspaceHistoryCall{done: make(chan struct{}), deadline: scanCtx.Done()}
		if f.calls == nil {
			f.calls = make(map[string]*workspaceHistoryCall)
		}
		f.calls[key] = call
		go func() {
			defer cancel()
			call.result = scan(scanCtx)
			f.mu.Lock()
			delete(f.calls, key)
			close(call.done)
			f.mu.Unlock()
		}()
	}
	f.mu.Unlock()
	select {
	case <-call.done:
		if ctx.Err() == nil {
			return call.result
		}
	case <-call.deadline:
		// Closing the scan context after completion can make both cases ready.
		select {
		case <-call.done:
			if ctx.Err() == nil {
				return call.result
			}
		default:
		}
	case <-ctx.Done():
	}
	return nil
}

func (s *Server) scanHostWorkspaceHistory(ctx context.Context, extraProfiles map[string][]string) []agents.HostWorkspace {
	if ctx.Err() != nil {
		return nil
	}
	opts := s.cfg.DiscoveryOptions
	if opts.Home == "" {
		opts.Home, _ = os.UserHomeDir()
	}
	if opts.Home != "" {
		opts.Home = filepath.Clean(opts.Home)
	}
	kinds := agents.AllowedKinds()
	if len(opts.Kinds) > 0 {
		kinds = agents.NormalizeKinds(opts.Kinds)
	}
	// Resolve the environment-provided profile paths once for both the key and the scan.
	opts.RuntimeOverrides = maps.Clone(opts.RuntimeOverrides)
	if opts.RuntimeOverrides == nil {
		opts.RuntimeOverrides = make(map[string]agents.HostOverride)
	}
	profiles := make(map[string][]string)
	for _, kind := range kinds {
		if ctx.Err() != nil {
			return nil
		}
		switch kind {
		case agents.HostCodex, agents.HostClaudeCode, agents.HostPi:
			override := opts.RuntimeOverrides[kind]
			if override.ProfileDir == "" {
				override.ProfileDir = agents.DefaultProfileDir(kind, opts)
			}
			if override.ProfileDir != "" {
				override.ProfileDir = filepath.Clean(override.ProfileDir)
			}
			opts.RuntimeOverrides[kind] = override
			for _, dir := range extraProfiles[kind] {
				if ctx.Err() != nil {
					return nil
				}
				profiles[kind] = append(profiles[kind], filepath.Clean(dir))
			}
			slices.Sort(profiles[kind])
			if len(profiles[kind]) != 0 {
				profiles[kind] = slices.Compact(profiles[kind])
			}
		}
	}
	opts.Environ = func(string) string { return "" }
	key, _ := json.Marshal(struct {
		Home      string
		Kinds     []string
		Overrides map[string]agents.HostOverride
		Profiles  map[string][]string
	}{opts.Home, kinds, opts.RuntimeOverrides, profiles})
	return s.workspaceHistory.run(ctx, string(key), func(scanCtx context.Context) []agents.HostWorkspace {
		return agents.DiscoverHostWorkspacesForProfiles(scanCtx, opts, profiles)
	})
}

func (s *Server) listDiscoveredWorkspaces(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rows, err := s.store.ListPendingDiscoveredWorkspaces(ctx, 50)
	if writeDomainError(w, err) {
		return
	}
	projects, err := s.store.ListProjects(ctx)
	if writeDomainError(w, err) {
		return
	}
	managedAliases := managedWorkspaceAliases{paths: make(map[string]struct{}, len(projects))}
	for _, p := range projects {
		for _, alias := range p.Aliases {
			managedAliases.add(alias)
		}
	}
	registeredAgents, err := s.store.ListAgents(ctx, true)
	if writeDomainError(w, err) {
		return
	}
	agentKinds := make(map[string]string, len(registeredAgents))
	extraProfiles := make(map[string][]string)
	for _, a := range registeredAgents {
		kind := strings.TrimSpace(a.Kind)
		if kind != "" {
			agentKinds[a.ID] = kind
			if profile := strings.TrimSpace(a.HostProfile); profile != "" && !a.Archived && strings.TrimSpace(a.RetiredAt) == "" {
				extraProfiles[kind] = append(extraProfiles[kind], profile)
			}
		}
	}
	seen := make(map[string]struct{}, len(rows))
	var seenIdentities agents.FileIdentitySet
	include := func(cleanPath string) bool {
		if !filepath.IsAbs(cleanPath) || ctx.Err() != nil {
			return false
		}
		info, err := os.Stat(cleanPath)
		if err != nil || !info.IsDir() || pathCoveredByAliases(cleanPath, &managedAliases) {
			return false
		}
		dedupKey := cleanPath
		if resolved, err := filepath.EvalSymlinks(cleanPath); err == nil && resolved != cleanPath {
			if pathCoveredByAliases(resolved, &managedAliases) {
				return false
			}
			dedupKey = resolved
		}
		if _, dup := seen[dedupKey]; dup || !seenIdentities.Add(info) {
			return false
		}
		seen[dedupKey] = struct{}{}
		return true
	}
	out := make([]discoveredWorkspaceView, 0, len(rows))
	for _, row := range rows {
		cleanPath := filepath.Clean(row.WorkspacePath)
		if !include(cleanPath) {
			continue
		}
		kind := strings.TrimSpace(row.AgentKind)
		if kind == "" && row.AgentID != "" {
			kind = agentKinds[row.AgentID]
		}
		name := discoveredWorkspaceName(row.Name, cleanPath)
		out = append(out, discoveredWorkspaceView{
			Path:       cleanPath,
			Name:       name,
			AgentID:    row.AgentID,
			AgentKind:  kind,
			LastSource: row.LastSource,
			LastSeenAt: row.LastSeenAt,
			SeenCount:  row.SeenCount,
		})
	}
	if s.cfg.DiscoverHostWorkspaces && len(out) < 50 {
		hostAdded := 0
		for _, hw := range s.scanHostWorkspaceHistory(ctx, extraProfiles) {
			if hostAdded >= 20 || len(out) >= 50 || ctx.Err() != nil {
				break
			}
			cleanPath := filepath.Clean(strings.TrimSpace(hw.Path))
			if !include(cleanPath) {
				continue
			}
			name := discoveredWorkspaceName(hw.Name, cleanPath)
			out = append(out, discoveredWorkspaceView{
				Path:       cleanPath,
				Name:       name,
				AgentKind:  strings.TrimSpace(hw.HostKind),
				LastSource: hw.Source,
				LastSeenAt: hw.LastSeenAt,
				SeenCount:  0,
			})
			hostAdded++
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func discoveredWorkspaceName(name, path string) string {
	if trimmed := strings.TrimSpace(name); trimmed != "" {
		return trimmed
	}
	return filepath.Base(path)
}
