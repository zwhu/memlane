package gateway

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/gateway/recall"
	"github.com/zwhu/memlane/core/gateway/tracepolicy"
	"github.com/zwhu/memlane/core/hooks"
	"github.com/zwhu/memlane/core/wire"
	"github.com/zwhu/memlane/kit/agents"
	"github.com/zwhu/memlane/kit/agents/history"
)

// HistoryImportOptions configures local transcript discovery and store persistence
// for both online Gateway HTTP endpoints and offline CLI execution.
type HistoryImportOptions struct {
	Store            *domain.Store
	Discovery        agents.DiscoveryOptions
	OnProgress       func(wire.HistoryImportRunSummary)
	OnProjectTouched func(projectID, datasetID string)
}

func (s *Server) decodeOptionalBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	if r.Body == nil {
		return true
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.cfg.MaxBodyBytes))
	var large *http.MaxBytesError
	if errors.As(err, &large) {
		writeError(w, http.StatusRequestEntityTooLarge, "request_body_too_large", "request exceeds the body limit")
		return false
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", "valid JSON object required")
		return false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return true
	}
	if ct := strings.TrimSpace(r.Header.Get("Content-Type")); ct != "" {
		media, _, parseErr := mime.ParseMediaType(ct)
		if parseErr != nil || media != "application/json" {
			writeError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "application/json required")
			return false
		}
	}
	if trimmed[0] != '{' || json.Unmarshal(trimmed, dst) != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", "valid JSON object required")
		return false
	}
	return true
}

func (s *Server) historyImportOptions() HistoryImportOptions {
	return HistoryImportOptions{
		Store:     s.store,
		Discovery: s.cfg.DiscoveryOptions,
		OnProgress: func(summary wire.HistoryImportRunSummary) {
			cloned := cloneHistoryRunSummary(summary)
			s.historyImportStateMu.Lock()
			s.activeHistoryRun = &cloned
			s.historyImportStateMu.Unlock()
		},
		OnProjectTouched: func(projectID, datasetID string) {
			s.BumpDocReadsGen(datasetID)
			s.PublishEvent("session_updated", projectID, datasetID)
		},
	}
}

func (s *Server) currentActiveHistoryRun() *wire.HistoryImportRunSummary {
	s.historyImportStateMu.Lock()
	defer s.historyImportStateMu.Unlock()
	if s.activeHistoryRun == nil {
		return nil
	}
	cloned := cloneHistoryRunSummary(*s.activeHistoryRun)
	return &cloned
}

func (s *Server) clearActiveHistoryRun() {
	s.historyImportStateMu.Lock()
	s.activeHistoryRun = nil
	s.historyImportStateMu.Unlock()
}

func cloneHistoryRunSummary(in wire.HistoryImportRunSummary) wire.HistoryImportRunSummary {
	out := in
	out.RequestedProjectIDs = slices.Clone(in.RequestedProjectIDs)
	out.RequestedAgentKinds = slices.Clone(in.RequestedAgentKinds)
	out.TouchedProjectIDs = slices.Clone(in.TouchedProjectIDs)
	out.TouchedDatasetIDs = slices.Clone(in.TouchedDatasetIDs)
	out.Projects = slices.Clone(in.Projects)
	out.SourceErrors = slices.Clone(in.SourceErrors)
	return out
}

func (s *Server) historyImportsScan(w http.ResponseWriter, r *http.Request) {
	var req wire.HistoryImportScanRequest
	if !s.decodeOptionalBody(w, r, &req) {
		return
	}
	resp, err := ScanHistoryImports(r.Context(), s.historyImportOptions(), req)
	if writeDomainError(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) historyImportsRun(w http.ResponseWriter, r *http.Request) {
	var req wire.HistoryImportRunRequest
	if !s.decodeOptionalBody(w, r, &req) {
		return
	}
	if !req.Async {
		if !s.historyImportMu.TryLock() {
			writeError(w, http.StatusConflict, "history_import_running", "a historical conversation import is already running")
			return
		}
		defer s.historyImportMu.Unlock()
		defer s.clearActiveHistoryRun()

		opts := s.historyImportOptions()
		// Publish events after run completes in sync mode to preserve existing semantics.
		opts.OnProjectTouched = nil
		resp, touched, err := executeHistoryImportWithEvents(r.Context(), opts, req, nil)
		if writeDomainError(w, err) {
			return
		}
		for _, item := range touched {
			s.BumpDocReadsGen(item[1])
			s.PublishEvent("session_updated", item[0], item[1])
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}

	// Async daemon-managed mode: validate inputs synchronously before acquiring the single-flight lock.
	if s.store == nil {
		writeDomainError(w, domain.ErrInvalidArgument)
		return
	}
	kinds, err := validateRequestedHistoryKinds(req.AgentKinds)
	if writeDomainError(w, err) {
		return
	}
	requestedProjectIDs, err := normalizeRequestedProjectIDs(req.ProjectID, req.ProjectIDs)
	if writeDomainError(w, err) {
		return
	}
	_, activeByID, err := loadActiveHistoryProjects(r.Context(), s.store, requestedProjectIDs)
	if writeDomainError(w, err) {
		return
	}
	if !s.historyImportMu.TryLock() {
		writeError(w, http.StatusConflict, "history_import_running", "a historical conversation import is already running")
		return
	}

	bgCtx, ok := s.tryStartBackgroundHistoryImport()
	if !ok {
		s.historyImportMu.Unlock()
		writeError(w, http.StatusServiceUnavailable, "server_shutting_down", "gateway is shutting down")
		return
	}
	releaseBg := func() {
		s.historyBgActive.Add(-1)
		s.historyBgWG.Done()
		s.historyImportMu.Unlock()
	}

	if _, _, recErr := s.store.RecoverStaleHistoryImports(r.Context(), ""); recErr != nil {
		releaseBg()
		writeDomainError(w, recErr)
		return
	}

	scopeID := "global"
	singleProjectID := ""
	if len(requestedProjectIDs) == 1 {
		singleProjectID = requestedProjectIDs[0]
		scopeID = activeByID[singleProjectID].DatasetID
	}
	trigger := cmp.Or(strings.TrimSpace(req.Trigger), "api")
	var initialProjects []domain.HistoryImportProjectSummary
	for _, pid := range requestedProjectIDs {
		if p, ok := activeByID[pid]; ok {
			initialProjects = append(initialProjects, domain.HistoryImportProjectSummary{
				ProjectID:   p.ID,
				ProjectName: p.Name,
				DatasetID:   p.DatasetID,
			})
		}
	}
	initialRun := domain.HistoryImportRun{
		RunID:               rand.Text(),
		ScopeID:             scopeID,
		ProjectID:           singleProjectID,
		Trigger:             trigger,
		RequestedProjectID:  singleProjectID,
		RequestedProjectIDs: slices.Clone(requestedProjectIDs),
		RequestedAgentKinds: kinds,
		IncludeToolTraces:   req.IncludeToolTraces,
		EnrichReadPaths:     req.EnrichReadPaths,
		DiscoverWorkspaces:  req.DiscoverWorkspaces,
		Status:              domain.HistoryStatusRunning,
		Phase:               "scanning",
		AttemptCount:        1,
		StartedAt:           domain.NowUTCMicro(),
		Projects:            initialProjects,
	}
	savedRun, saveErr := s.store.SaveHistoryImportRun(r.Context(), initialRun)
	if saveErr != nil {
		releaseBg()
		writeDomainError(w, saveErr)
		return
	}
	opts := s.historyImportOptions()
	summary := domainRunToWireSummary(savedRun)
	opts.OnProgress(summary)

	go func() {
		defer releaseBg()
		defer s.clearActiveHistoryRun()
		_, _, _ = executeHistoryImportWithEvents(bgCtx, opts, req, &savedRun)
	}()

	writeJSON(w, http.StatusAccepted, wire.HistoryImportRunResponse{
		Accepted:            true,
		Run:                 summary,
		Projects:            []wire.HistoryImportProjectResult{},
		UnmatchedWorkspaces: []wire.HistoryUnmatchedWorkspace{},
	})
}

func (s *Server) historyImportsStatus(w http.ResponseWriter, r *http.Request) {
	projectID := strings.TrimSpace(r.URL.Query().Get("project_id"))
	active := s.currentActiveHistoryRun()
	resp, err := ReadHistoryImportStatus(r.Context(), s.store, projectID, active)
	if writeDomainError(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func normalizeHistoryDiscovery(disc agents.DiscoveryOptions) agents.DiscoveryOptions {
	out := disc
	out.Kinds = slices.Clone(disc.Kinds)
	out.AppDirs = slices.Clone(disc.AppDirs)
	if strings.TrimSpace(out.Home) != "" {
		out.Home = filepath.Clean(strings.TrimSpace(out.Home))
		if out.Environ == nil {
			out.Environ = func(string) string { return "" }
		}
		return out
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		out.Home = filepath.Clean(home)
	}
	if out.Environ == nil {
		out.Environ = os.Getenv
	}
	return out
}

func validateRequestedHistoryKinds(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return history.SupportedKinds(), nil
	}
	seen := make(map[string]bool, len(raw))
	var kinds []string
	for _, entry := range raw {
		for part := range strings.SplitSeq(entry, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			norm := history.NormalizeAgentKind(part)
			if !history.IsSupportedKind(norm) {
				return nil, fmt.Errorf("unsupported historical agent kind %q: %w", part, domain.ErrInvalidArgument)
			}
			if !seen[norm] {
				seen[norm] = true
				kinds = append(kinds, norm)
			}
		}
	}
	if len(kinds) == 0 {
		return history.SupportedKinds(), nil
	}
	var ordered []string
	for _, k := range history.SupportedKinds() {
		if seen[k] {
			ordered = append(ordered, k)
		}
	}
	return ordered, nil
}

func collectHistoryExtraProfiles(ctx context.Context, store *domain.Store, disc agents.DiscoveryOptions) map[string][]string {
	extra := make(map[string][]string)
	add := func(rawKind, profileDir string) {
		profileDir = strings.TrimSpace(profileDir)
		if profileDir == "" || !filepath.IsAbs(profileDir) {
			return
		}
		kind := history.NormalizeAgentKind(rawKind)
		if !history.IsSupportedKind(kind) {
			return
		}
		clean := filepath.Clean(profileDir)
		if !slices.Contains(extra[kind], clean) {
			extra[kind] = append(extra[kind], clean)
		}
	}

	if store != nil {
		if registered, err := store.ListAgents(ctx, true); err == nil {
			for _, ag := range registered {
				add(ag.Kind, ag.HostProfile)
			}
		}
	}
	if strings.TrimSpace(disc.Home) != "" {
		if bindingPath, err := hooks.ResolveBindingFilePath(disc.Home, disc.Environ); err == nil {
			if file, _, _, readErr := hooks.ReadHookBinding(bindingPath, "", ""); readErr == nil {
				for host, profiles := range file.Hosts {
					for profileDir := range profiles {
						add(host, profileDir)
					}
				}
			}
		}
	}
	return extra
}

func isEligibleHistoryProject(p domain.Project) bool {
	if strings.TrimSpace(p.ID) == "" || strings.TrimSpace(p.DatasetID) == "" {
		return false
	}
	if recall.IsProtectedProject(p) || domain.IsProtectedProject(p.Name, p.DatasetName) || domain.IsProtectedProject(p.ID, p.DatasetID) {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(p.DatasetID), domain.DefaultCommonDatasetID) ||
		strings.EqualFold(strings.TrimSpace(p.ID), domain.DefaultCommonID) {
		return false
	}
	return true
}

func normalizeRequestedProjectIDs(single string, many []string) ([]string, error) {
	trimmedSingle := strings.TrimSpace(single)
	if many != nil {
		if len(many) == 0 && trimmedSingle == "" {
			return nil, fmt.Errorf("project_ids must not be empty: %w", domain.ErrInvalidArgument)
		}
		for _, id := range many {
			if strings.TrimSpace(id) == "" {
				return nil, fmt.Errorf("project_ids must not contain blank entries: %w", domain.ErrInvalidArgument)
			}
		}
	}
	var out []string
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || slices.Contains(out, id) {
			return
		}
		out = append(out, id)
	}
	add(trimmedSingle)
	for _, id := range many {
		add(id)
	}
	return out, nil
}

func isProtectedHistoryProjectID(id string) bool {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return false
	}
	return domain.IsProtectedProject(trimmed, trimmed) ||
		strings.EqualFold(trimmed, domain.DefaultCommonID) ||
		strings.EqualFold(trimmed, domain.DefaultCommonDatasetID)
}

func loadActiveHistoryProjects(ctx context.Context, store *domain.Store, requestedProjectIDs []string) ([]domain.Project, map[string]domain.Project, error) {
	for _, requestedProjectID := range requestedProjectIDs {
		if isProtectedHistoryProjectID(requestedProjectID) {
			return nil, nil, domain.ErrProjectProtected
		}
	}
	if store == nil {
		if len(requestedProjectIDs) > 0 {
			return nil, nil, domain.ErrNotFound
		}
		return nil, map[string]domain.Project{}, nil
	}
	all, err := store.ListProjects(ctx)
	if err != nil {
		return nil, nil, err
	}
	requestedSet := make(map[string]bool, len(requestedProjectIDs))
	for _, id := range requestedProjectIDs {
		requestedSet[id] = true
	}
	byID := make(map[string]domain.Project, len(all))
	var active []domain.Project
	for _, p := range all {
		if !isEligibleHistoryProject(p) {
			if requestedSet[p.ID] {
				return nil, nil, domain.ErrProjectProtected
			}
			continue
		}
		byID[p.ID] = p
		active = append(active, p)
	}
	for _, requestedProjectID := range requestedProjectIDs {
		if _, ok := byID[requestedProjectID]; !ok {
			existing, getErr := store.GetProject(ctx, requestedProjectID)
			if getErr == nil && !isEligibleHistoryProject(existing) {
				return nil, nil, domain.ErrProjectProtected
			}
			return nil, nil, domain.ErrNotFound
		}
	}
	return active, byID, nil
}

func activeProjectsAllowedTCC(activeByID map[string]domain.Project, home string) map[string]bool {
	var paths []string
	for _, p := range activeByID {
		paths = append(paths, p.Aliases...)
	}
	return agents.AllowedTCCFolders(paths, home)
}

func matchHistoryWorkspaceProject(ctx context.Context, store *domain.Store, activeByID map[string]domain.Project, rawWorkspace, home string) (domain.Project, bool) {
	if store == nil {
		return domain.Project{}, false
	}
	rawWorkspace = strings.TrimSpace(rawWorkspace)
	if rawWorkspace == "" || !filepath.IsAbs(rawWorkspace) || strings.ContainsRune(rawWorkspace, 0) {
		return domain.Project{}, false
	}
	clean := filepath.Clean(rawWorkspace)
	home = cmp.Or(strings.TrimSpace(home), agents.CurrentUserHomeDir())
	allowedTCC := activeProjectsAllowedTCC(activeByID, home)
	if agents.IsUnmanagedTCCPath(clean, home, allowedTCC) {
		return domain.Project{}, false
	}
	if domain.IsBrokenGitWorktreeWithTCC(clean, home, allowedTCC) {
		return domain.Project{}, false
	}
	canon := domain.CanonicalWorkspacePath(clean)
	if canon == "" || agents.IsUnmanagedTCCPath(canon, home, allowedTCC) || domain.IsBrokenGitWorktreeWithTCC(canon, home, allowedTCC) {
		return domain.Project{}, false
	}
	proj, err := store.MatchProjectByPath(ctx, canon)
	if errors.Is(err, domain.ErrNotFound) {
		if mappedMain, mainRoot, ok := domain.ResolveGitWorktreeMainPathWithTCC(canon, home, allowedTCC); ok && !domain.IsBrokenGitWorktreeWithTCC(mainRoot, home, allowedTCC) {
			proj, err = store.MatchProjectByPath(ctx, cmp.Or(mappedMain, mainRoot))
		}
	}
	if err != nil {
		return domain.Project{}, false
	}
	if !isEligibleHistoryProject(proj) {
		return domain.Project{}, false
	}
	if full, ok := activeByID[proj.ID]; ok {
		return full, true
	}
	return proj, true
}

func classifyUnmatchedHistoryWorkspace(ctx context.Context, store *domain.Store, activeByID map[string]domain.Project, rawWorkspace string, wsFilter agents.WorkspacePathFilter) (resolvedPath string, existsOnDisk bool, matchedProj domain.Project, isMatched bool, validUnmatched bool) {
	rawWorkspace = strings.TrimSpace(rawWorkspace)
	if rawWorkspace == "" || !filepath.IsAbs(rawWorkspace) || strings.ContainsRune(rawWorkspace, 0) {
		return "", false, domain.Project{}, false, false
	}
	clean := filepath.Clean(rawWorkspace)
	// Step 0: pure lexical TCC guard (must NOT reject .gemini/.worktrees before
	// resolveDiscoverableWorkspace so active linked worktrees still map to main repo).
	if clean == string(filepath.Separator) || wsFilter.IsTCCProtected(clean) {
		return "", false, domain.Project{}, false, false
	}
	home := wsFilter.Home()
	if domain.IsBrokenGitWorktreeWithTCC(clean, home, nil) {
		return "", false, domain.Project{}, false, false
	}
	if resolved, ok := resolveDiscoverableWorkspace(clean, wsFilter); ok {
		if proj, matched := matchHistoryWorkspaceProject(ctx, store, activeByID, resolved, home); matched {
			return "", true, proj, true, false
		}
		return resolved, true, domain.Project{}, false, true
	}
	if _, statErr := agents.ProbeStat(clean); !errors.Is(statErr, os.ErrNotExist) {
		return "", false, domain.Project{}, false, false
	}
	// Historical transcript referencing a workspace directory that was later deleted from disk:
	// allow reporting in scan preview (ExistsOnDisk=false) if its deepest existing ancestor is an allowed user directory.
	normHome := agents.NormalizeLexicalPathForOS(home, runtime.GOOS)
	ancestor := filepath.Dir(clean)
	for ancestor != "" && ancestor != string(filepath.Separator) {
		if wsFilter.IsTCCProtected(ancestor) {
			break
		}
		if normHome != "" && strings.EqualFold(agents.NormalizeLexicalPathForOS(ancestor, runtime.GOOS), normHome) {
			break
		}
		if info, err := agents.ProbeStat(ancestor); err == nil && info.IsDir() {
			if !wsFilter.AllowsDirectory(ancestor) {
				return "", false, domain.Project{}, false, false
			}
			rel, relErr := filepath.Rel(ancestor, clean)
			if relErr != nil {
				return "", false, domain.Project{}, false, false
			}
			for seg := range strings.SplitSeq(rel, string(filepath.Separator)) {
				if strings.HasPrefix(seg, ".") || strings.EqualFold(seg, "node_modules") {
					return "", false, domain.Project{}, false, false
				}
			}
			canon := cmp.Or(domain.CanonicalWorkspacePath(clean), clean)
			return canon, false, domain.Project{}, false, true
		}
		next := filepath.Dir(ancestor)
		if next == ancestor {
			break
		}
		ancestor = next
	}
	return "", false, domain.Project{}, false, false
}

func historyWatermarkToCursor(wm domain.HistorySourceWatermark) history.ImportCursor {
	return history.ImportCursor{
		AgentKind:           wm.AgentKind,
		SourcePath:          wm.SourcePath,
		Device:              wm.Device,
		Inode:               wm.Inode,
		FileSize:            wm.FileSize,
		MtimeNS:             wm.MtimeNS,
		HeadFingerprint:     wm.HeadFingerprint,
		ResumeByteOffset:    wm.ResumeByteOffset,
		BoundaryFingerprint: wm.BoundaryFingerprint,
		NextTurnIndex:       wm.NextTurnIndex,
		LastMessageID:       wm.LastMessageID,
		LastEventAt:         wm.LastEventAt,
		CurrentCWD:          wm.CurrentCWD,
		HasOpenTurn:         wm.HasOpenTurn,
	}
}

func watermarkAllowsFastSkip(wm domain.HistorySourceWatermark) bool {
	return wm.Status == domain.HistoryStatusCommitted || wm.Status == domain.HistoryStatusPartialFailed
}

type unmatchedAcc struct {
	path     string
	exists   bool
	kinds    map[string]bool
	sessions map[string]bool
}

func (u *unmatchedAcc) add(kind, sessionKey string, exists bool) {
	if exists {
		u.exists = true
	}
	if u.kinds == nil {
		u.kinds = make(map[string]bool)
	}
	if u.sessions == nil {
		u.sessions = make(map[string]bool)
	}
	if kind != "" {
		u.kinds[kind] = true
	}
	if sessionKey != "" {
		u.sessions[sessionKey] = true
	}
}

func buildUnmatchedSlice(byPath map[string]*unmatchedAcc) []wire.HistoryUnmatchedWorkspace {
	if len(byPath) == 0 {
		return []wire.HistoryUnmatchedWorkspace{}
	}
	out := make([]wire.HistoryUnmatchedWorkspace, 0, len(byPath))
	for _, acc := range byPath {
		kinds := make([]string, 0, len(acc.kinds))
		for _, k := range history.SupportedKinds() {
			if acc.kinds[k] {
				kinds = append(kinds, k)
			}
		}
		out = append(out, wire.HistoryUnmatchedWorkspace{
			Path:         acc.path,
			Name:         filepath.Base(acc.path),
			AgentKinds:   kinds,
			SessionCount: len(acc.sessions),
			ExistsOnDisk: acc.exists,
		})
	}
	slices.SortFunc(out, func(a, b wire.HistoryUnmatchedWorkspace) int {
		if c := cmp.Compare(b.SessionCount, a.SessionCount); c != 0 {
			return c
		}
		return cmp.Compare(a.Path, b.Path)
	})
	return out
}

type projectReadPathContext struct {
	projector  tracepolicy.PathProjector
	singleRoot string
}

func buildProjectReadPathContext(proj domain.Project) *projectReadPathContext {
	canonical := domain.CanonicalProjectAliases(proj.Aliases)
	if len(canonical) == 0 {
		return nil
	}
	singleRoot := ""
	if len(canonical) == 1 {
		singleRoot = canonical[0]
	}
	return &projectReadPathContext{
		projector: func(rawPath, cwd string) (string, bool) {
			return domain.ProjectRelativeReadPath(rawPath, cwd, canonical)
		},
		singleRoot: singleRoot,
	}
}

func projectRawReadCandidates(cands []history.RawReadCandidate, pctx *projectReadPathContext) (readPaths, postErrorPaths []string, truncated int) {
	if pctx == nil || pctx.projector == nil || len(cands) == 0 {
		return nil, nil, 0
	}
	seen := make(map[string]struct{}, min(len(cands), domain.MaxTurnReadPaths))
	for _, c := range cands {
		dc := tracepolicy.DirectReadCandidate{
			ToolName: c.ToolName,
			Command:  c.Command,
			PathArgs: c.PathArgs,
			CWD:      c.CWD,
		}
		if strings.TrimSpace(dc.CWD) == "" && pctx.singleRoot != "" && tracepolicy.IsDirectReadTool(dc.ToolName) {
			dc.CWD = pctx.singleRoot
		}
		for _, rel := range tracepolicy.ExtractCandidateDirectReadPaths(dc, pctx.projector) {
			if _, dup := seen[rel]; dup {
				continue
			}
			seen[rel] = struct{}{}
			if len(readPaths) < domain.MaxTurnReadPaths {
				readPaths = append(readPaths, rel)
				if c.AfterError {
					postErrorPaths = append(postErrorPaths, rel)
				}
			} else {
				truncated++
			}
		}
	}
	return readPaths, postErrorPaths, truncated
}

type parsedHistoryCandidate struct {
	meta                       history.ParsedSessionMeta
	nextCur                    history.ImportCursor
	diag                       history.ParseDiagnostics
	turns                      []domain.HistoryTurnInput
	traces                     []domain.HistoryTraceInput
	trailingReadPaths          []string
	trailingPostErrorReadPaths []string
	trailingReadPathsTruncated int
	filtered                   int
	malformed                  int
}

func parseAndFilterHistorySource(ctx context.Context, src history.SourceFile, cur *history.ImportCursor, includeTraces bool, pctx *projectReadPathContext) (parsedHistoryCandidate, error) {
	var out parsedHistoryCandidate
	res, err := history.ParseFileStream(ctx, src, history.ParseOptions{
		Cursor:            cur,
		IncludeToolTraces: includeTraces,
	}, history.ParseCallbacks{
		OnMeta: func(m history.ParsedSessionMeta) error {
			out.meta = m
			return nil
		},
		OnTurn: func(t history.ParsedTurn) error {
			qaBody := map[string]any{
				"question": t.Question,
				"answer":   t.Answer,
			}
			if t.TurnID != "" {
				qaBody["turn_id"] = t.TurnID
			}
			if hooks.EvaluateCaptureFilter(hooks.CaptureFilterInput{
				Host:    src.AgentKind,
				Kind:    "capture_qa",
				Content: qaBody,
			}).Blocked {
				out.filtered++
				return nil
			}
			auxKind := ""
			if src.AgentKind == agents.HostCodex || src.AgentKind == agents.HostTraeX {
				auxKind = tracepolicy.CodexAuxiliaryRule(t.Question, t.Answer)
			}
			var extraContent map[string]any
			if t.ToolCount > 0 || len(t.ToolSummary) > 0 {
				extraContent = map[string]any{"tool_count": max(t.ToolCount, len(t.ToolSummary))}
			}
			readPaths, postErrPaths, truncated := projectRawReadCandidates(t.RawReadCandidates, pctx)
			out.turns = append(out.turns, domain.HistoryTurnInput{
				MessageID:          t.MessageID,
				TurnID:             t.TurnID,
				TurnIndex:          t.TurnIndex,
				Question:           t.Question,
				Answer:             t.Answer,
				PromptAt:           t.PromptAt,
				EventAt:            cmp.Or(t.AnswerAt, t.PromptAt),
				AuxiliaryKind:      auxKind,
				ReadPaths:          readPaths,
				PostErrorReadPaths: postErrPaths,
				ReadPathsTruncated: truncated,
				ExtraContent:       extraContent,
			})
			return nil
		},
		OnTrace: func(tr history.ParsedToolTrace) error {
			if !includeTraces {
				return nil
			}
			if strings.TrimSpace(tr.ToolName) == "" || hooks.IsSelfCaptureTool(tr.ToolName) {
				return nil
			}
			rawFields := map[string]any{
				"origin_function":     tr.ToolName,
				"tool_name":           tr.ToolName,
				"status":              tr.Status,
				"method_params":       tr.Params,
				"method_return_value": tr.Result,
				"error_message":       tr.ErrorMessage,
			}
			if hooks.EvaluateCaptureFilter(hooks.CaptureFilterInput{
				Host:    src.AgentKind,
				Kind:    "capture_trace",
				Content: rawFields,
			}).Blocked {
				out.filtered++
				return nil
			}
			cmdInfo := hooks.ResolveTraceCommand(rawFields)
			retained := tracepolicy.RetainWithCommand(rawFields, cmdInfo)
			errText, _ := retained["error_message"].(string)
			out.traces = append(out.traces, domain.HistoryTraceInput{
				MessageID: tr.MessageID,
				CallID:    tr.CallID,
				ToolName:  tr.ToolName,
				Status:    tr.Status,
				Params:    retained["method_params"],
				Result:    retained["method_return_value"],
				Error:     cmp.Or(errText, tr.ErrorMessage),
				EventAt:   tr.EventAt,
			})
			return nil
		},
	})
	if err != nil {
		return out, err
	}
	out.meta = res.Meta
	out.nextCur = res.NextCursor
	out.diag = res.Diagnostics
	out.malformed = res.Diagnostics.MalformedLinesSkipped + res.Diagnostics.OversizedLinesSkipped
	out.trailingReadPaths, out.trailingPostErrorReadPaths, out.trailingReadPathsTruncated = projectRawReadCandidates(res.Meta.TrailingReadCandidates, pctx)
	return out, nil
}

type readOnlySessionDedupSnapshot struct {
	exists                         bool
	tombstoned                     bool
	agentID                        string
	captureKeys                    map[string]bool
	messageIDs                     map[[2]string]bool
	callIDs                        map[string]bool
	qaHashes                       map[string]int
	traceHashes                    map[string]int
	tier1Matcher                   *domain.HistoryTier1Matcher
	latestAvailableQARowID         int64
	latestAvailableQAReadPaths     []string
	latestAvailableTraceRowID      int64
	latestAvailableTraceReadPaths  []string
	parentAvailableQARowID         int64
	parentAvailableQASubagentPaths []string
}

func sha256Hex(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func normWS(text string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(text, "\r\n", "\n")), " ")
}

func qaPreviewHashes(q, a string) (string, string) {
	na := normWS(a)
	nq := normWS(q)
	nu := normWS(engine.UnwrapQAPrompt(q))
	return sha256Hex(nq + "\x00" + na), sha256Hex(nu + "\x00" + na)
}

func canonicalPreviewTraceJSON(val any) string {
	if val == nil {
		return ""
	}
	switch v := val.(type) {
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return ""
		}
		var parsed any
		if json.Unmarshal([]byte(trimmed), &parsed) == nil {
			if raw, err := json.Marshal(parsed); err == nil {
				return string(raw)
			}
		}
		return normWS(trimmed)
	default:
		if raw, err := json.Marshal(v); err == nil {
			return string(raw)
		}
		return fmt.Sprint(v)
	}
}

func tracePreviewHash(tool string, params, result any, errText string) string {
	return sha256Hex(strings.ToLower(strings.TrimSpace(tool)) + "\x00" +
		canonicalPreviewTraceJSON(params) + "\x00" +
		canonicalPreviewTraceJSON(result) + "\x00" +
		normWS(errText))
}

func loadReadOnlySessionSnapshot(ctx context.Context, db *sql.DB, datasetID, sessionID, parentSessionID, agentKind string) (readOnlySessionDedupSnapshot, error) {
	snap := readOnlySessionDedupSnapshot{
		captureKeys: make(map[string]bool),
		messageIDs:  make(map[[2]string]bool),
		callIDs:     make(map[string]bool),
		qaHashes:    make(map[string]int),
		traceHashes: make(map[string]int),
	}
	if strings.TrimSpace(datasetID) == "" || strings.TrimSpace(sessionID) == "" {
		return snap, nil
	}
	hasDeleted, hasAvailable := false, false
	sessRows, err := db.QueryContext(ctx,
		`SELECT agent_id, status FROM sessions WHERE dataset_id=? AND session_id=? ORDER BY (status<>'deleted') DESC, updated_at DESC`,
		datasetID, sessionID)
	if err != nil {
		return snap, err
	}
	for sessRows.Next() {
		var agID, st string
		if scanErr := sessRows.Scan(&agID, &st); scanErr != nil {
			_ = sessRows.Close()
			return snap, scanErr
		}
		if st == "deleted" {
			hasDeleted = true
		} else {
			hasAvailable = true
			if snap.agentID == "" && strings.TrimSpace(agID) != "" {
				snap.agentID = strings.TrimSpace(agID)
			}
		}
	}
	if err := sessRows.Err(); err != nil {
		_ = sessRows.Close()
		return snap, err
	}
	_ = sessRows.Close()

	msgRows, err := db.QueryContext(ctx,
		`SELECT row_id, agent_id, kind, archive_state, capture_key, native_idem_key,
		        coalesce(json_extract(meta_json,'$.message_id'),''),
		        coalesce(json_extract(meta_json,'$.read_paths'),'[]'),
		        payload_json
		 FROM messages WHERE dataset_id=? AND session_id=? ORDER BY row_id ASC`,
		datasetID, sessionID)
	if err != nil {
		return snap, err
	}
	var tier1Rows []domain.HistoryTier1Row
	for msgRows.Next() {
		var rowID int64
		var agID, kind, arch, ck, idem, mid, readPathsRaw, payload string
		if scanErr := msgRows.Scan(&rowID, &agID, &kind, &arch, &ck, &idem, &mid, &readPathsRaw, &payload); scanErr != nil {
			_ = msgRows.Close()
			return snap, scanErr
		}
		readPaths := domain.DecodeJSONStringSlice(readPathsRaw)
		tier1Rows = append(tier1Rows, domain.HistoryTier1Row{
			RowID:         rowID,
			AgentID:       agID,
			Kind:          kind,
			ArchiveState:  arch,
			CaptureKey:    ck,
			NativeIdemKey: idem,
			MessageID:     mid,
			ReadPaths:     readPaths,
		})
		if arch == "deleted" {
			hasDeleted = true
		} else if arch == "available" {
			hasAvailable = true
			if snap.agentID == "" && strings.TrimSpace(agID) != "" {
				snap.agentID = strings.TrimSpace(agID)
			}
			if kind == "capture_qa" {
				snap.latestAvailableQARowID = rowID
				snap.latestAvailableQAReadPaths = readPaths
			} else if kind == "capture_trace" {
				snap.latestAvailableTraceRowID = rowID
				snap.latestAvailableTraceReadPaths = readPaths
			}
		}
		if ck != "" {
			snap.captureKeys[ck] = true
		}
		if idem != "" {
			snap.captureKeys[idem] = true
		}
		if mid != "" {
			snap.messageIDs[[2]string{kind, mid}] = true
			if kind == "capture_trace" {
				if cid, ok := strings.CutPrefix(mid, "tool:"); ok && strings.TrimSpace(cid) != "" {
					snap.callIDs[strings.TrimSpace(cid)] = true
				}
			}
		}
		if arch == "deleted" {
			continue
		}
		var top map[string]any
		if json.Unmarshal([]byte(payload), &top) != nil || top == nil {
			continue
		}
		body, _ := top["content"].(map[string]any)
		if body == nil {
			body = top
		}
		switch kind {
		case "capture_qa":
			q, _ := body["question"].(string)
			a, _ := body["answer"].(string)
			eh, uh := qaPreviewHashes(q, a)
			snap.qaHashes[eh]++
			if uh != eh {
				snap.qaHashes[uh]++
			}
		case "capture_trace":
			for _, k := range []string{"call_id", "tool_call_id", "id"} {
				if cid, ok := body[k].(string); ok && strings.TrimSpace(cid) != "" {
					snap.callIDs[strings.TrimSpace(cid)] = true
				}
			}
			tool, _ := body["origin_function"].(string)
			if tool == "" {
				tool, _ = body["tool_name"].(string)
			}
			snap.traceHashes[tracePreviewHash(tool, body["method_params"], body["method_return_value"], fmt.Sprint(cmp.Or(body["error_message"], "")))]++
		}
	}
	if err := msgRows.Err(); err != nil {
		_ = msgRows.Close()
		return snap, err
	}
	_ = msgRows.Close()

	if snap.agentID == "" {
		var singleAgent string
		agRows, agErr := db.QueryContext(ctx,
			`SELECT id FROM agents WHERE kind=? AND archived=0 AND trim(retired_at)='' ORDER BY id ASC LIMIT 2`, agentKind)
		if agErr == nil {
			var found []string
			for agRows.Next() {
				var id string
				if agRows.Scan(&id) == nil {
					found = append(found, strings.TrimSpace(id))
				}
			}
			_ = agRows.Close()
			if len(found) == 1 {
				singleAgent = found[0]
			}
		}
		snap.agentID = cmp.Or(singleAgent, agentKind)
	}

	snap.tombstoned = hasDeleted && !hasAvailable
	snap.exists = hasAvailable
	snap.tier1Matcher = domain.NewHistoryTier1Matcher(datasetID, sessionID, snap.agentID, tier1Rows)
	parentID := strings.TrimSpace(parentSessionID)
	if !snap.tombstoned && snap.latestAvailableQARowID == 0 && snap.latestAvailableTraceRowID == 0 && parentID != "" && parentID != sessionID && snap.agentID != "" {
		var pRowID int64
		var pSubRaw string
		if pErr := db.QueryRowContext(ctx,
			`SELECT row_id, coalesce(json_extract(meta_json,'$.subagent_read_paths'),'[]')
			 FROM messages
			 WHERE dataset_id=? AND session_id=? AND agent_id=? AND kind='capture_qa' AND archive_state='available'
			 ORDER BY row_id DESC LIMIT 1`,
			datasetID, parentID, snap.agentID).Scan(&pRowID, &pSubRaw); pErr == nil && pRowID > 0 {
			snap.parentAvailableQARowID = pRowID
			snap.parentAvailableQASubagentPaths = domain.DecodeJSONStringSlice(pSubRaw)
		}
	}
	return snap, nil
}

func countNewPreviewItems(datasetID, sessionID string, snap *readOnlySessionDedupSnapshot, cand parsedHistoryCandidate) (newQA, newTraces, dedupSkipped, enrichableTurns int) {
	if snap.tombstoned {
		return 0, 0, len(cand.turns) + len(cand.traces), 0
	}
	for idx, turn := range cand.turns {
		if strings.TrimSpace(turn.Question) == "" && strings.TrimSpace(turn.Answer) == "" {
			continue
		}
		turnIdent, rawMsgID, eh, uh := domain.HistoryTurnIdentity(turn, idx)
		ck := tupleDigest("legacy_history", datasetID, snap.agentID, sessionID, "capture_qa", turnIdent)
		liveCK := ""
		if rawMsgID != "" {
			liveCK = tupleDigest(snap.agentID, datasetID, sessionID, "capture_qa", rawMsgID)
		}
		dup := snap.captureKeys[ck] ||
			(liveCK != "" && snap.captureKeys[liveCK]) ||
			(rawMsgID != "" && snap.messageIDs[[2]string{"capture_qa", rawMsgID}]) ||
			snap.messageIDs[[2]string{"capture_qa", turnIdent}]
		if !dup {
			if snap.qaHashes[eh] > 0 {
				snap.qaHashes[eh]--
				if uh != eh && snap.qaHashes[uh] > 0 {
					snap.qaHashes[uh]--
				}
				dup = true
			} else if snap.qaHashes[uh] > 0 {
				snap.qaHashes[uh]--
				dup = true
			}
		}
		if dup {
			dedupSkipped++
			if len(turn.ReadPaths) > 0 {
				if _, existingPaths, unique := snap.tier1Matcher.MatchUniqueQA(turnIdent, rawMsgID); unique && domain.HasNewReadPaths(existingPaths, turn.ReadPaths) {
					enrichableTurns++
				}
			}
			continue
		}
		snap.captureKeys[ck] = true
		snap.messageIDs[[2]string{"capture_qa", cmp.Or(rawMsgID, turnIdent)}] = true
		snap.qaHashes[eh]++
		if uh != eh {
			snap.qaHashes[uh]++
		}
		newQA++
	}
	for idx, tr := range cand.traces {
		toolName := strings.TrimSpace(tr.ToolName)
		if toolName == "" {
			continue
		}
		callID := strings.TrimSpace(tr.CallID)
		rawMsgID := strings.TrimSpace(tr.MessageID)
		if callID == "" && strings.HasPrefix(rawMsgID, "tool:") {
			callID = strings.TrimSpace(strings.TrimPrefix(rawMsgID, "tool:"))
		}
		fp := tracePreviewHash(toolName, tr.Params, tr.Result, tr.Error)
		traceIdent := rawMsgID
		if traceIdent == "" {
			if callID != "" {
				traceIdent = "tool:" + callID
			} else {
				traceIdent = fmt.Sprintf("trace:%d:%s", idx, fp[:16])
			}
		}
		ck := tupleDigest("legacy_history", datasetID, snap.agentID, sessionID, "capture_trace", traceIdent)
		liveCK := ""
		if rawMsgID != "" || callID != "" {
			liveCK = tupleDigest(snap.agentID, datasetID, sessionID, "capture_trace", cmp.Or(rawMsgID, "tool:"+callID))
		}
		dup := snap.captureKeys[ck] ||
			(liveCK != "" && snap.captureKeys[liveCK]) ||
			(rawMsgID != "" && snap.messageIDs[[2]string{"capture_trace", rawMsgID}]) ||
			snap.messageIDs[[2]string{"capture_trace", traceIdent}] ||
			(callID != "" && snap.callIDs[callID])
		if !dup && snap.traceHashes[fp] > 0 {
			snap.traceHashes[fp]--
			dup = true
		}
		if dup {
			dedupSkipped++
			continue
		}
		snap.captureKeys[ck] = true
		snap.messageIDs[[2]string{"capture_trace", traceIdent}] = true
		if callID != "" {
			snap.callIDs[callID] = true
		}
		snap.traceHashes[fp]++
		newTraces++
	}
	if len(cand.trailingReadPaths) > 0 {
		switch {
		case snap.latestAvailableQARowID > 0:
			if domain.HasNewReadPaths(snap.latestAvailableQAReadPaths, cand.trailingReadPaths) {
				enrichableTurns++
			}
		case snap.latestAvailableTraceRowID > 0:
			if domain.HasNewReadPaths(snap.latestAvailableTraceReadPaths, cand.trailingReadPaths) {
				enrichableTurns++
			}
		case snap.parentAvailableQARowID > 0:
			if domain.HasNewReadPaths(snap.parentAvailableQASubagentPaths, cand.trailingReadPaths) {
				enrichableTurns++
			}
		}
	}
	return newQA, newTraces, dedupSkipped, enrichableTurns
}

// ScanHistoryImports performs a 100% read-only local transcript discovery and
// incremental preview against existing project roots and ops_records watermarks.
func ScanHistoryImports(ctx context.Context, opts HistoryImportOptions, req wire.HistoryImportScanRequest) (wire.HistoryImportScanResponse, error) {
	kinds, err := validateRequestedHistoryKinds(req.AgentKinds)
	if err != nil {
		return wire.HistoryImportScanResponse{}, err
	}
	requestedProjectIDs, err := normalizeRequestedProjectIDs(req.ProjectID, req.ProjectIDs)
	if err != nil {
		return wire.HistoryImportScanResponse{}, err
	}
	requestedProjectID := ""
	if len(requestedProjectIDs) == 1 {
		requestedProjectID = requestedProjectIDs[0]
	}
	targetProjects := make(map[string]bool, len(requestedProjectIDs))
	for _, id := range requestedProjectIDs {
		targetProjects[id] = true
	}
	activeProjects, activeByID, err := loadActiveHistoryProjects(ctx, opts.Store, requestedProjectIDs)
	if err != nil {
		return wire.HistoryImportScanResponse{}, err
	}
	disc := normalizeHistoryDiscovery(opts.Discovery)
	extraProfiles := collectHistoryExtraProfiles(ctx, opts.Store, disc)

	sources, err := history.ScanSources(ctx, history.ScanOptions{
		Discovery:       disc,
		Kinds:           kinds,
		ExtraProfiles:   extraProfiles,
		IncludeSubagent: true,
	})
	if err != nil {
		return wire.HistoryImportScanResponse{}, err
	}

	// Load existing watermarks read-only.
	datasetFilter := ""
	if requestedProjectID != "" {
		datasetFilter = activeByID[requestedProjectID].DatasetID
	}
	var storedWMs []domain.HistorySourceWatermark
	if opts.Store != nil {
		storedWMs, err = opts.Store.LoadHistoryWatermarks(ctx, datasetFilter, "")
		if err != nil {
			return wire.HistoryImportScanResponse{}, err
		}
	}
	wmByKey := make(map[[2]string]domain.HistorySourceWatermark, len(storedWMs))
	for _, wm := range storedWMs {
		refID := cmp.Or(wm.RefID, domain.HistoryWatermarkRefID(wm.SourcePath))
		key := [2]string{wm.DatasetID, refID}
		if _, exists := wmByKey[key]; !exists {
			wmByKey[key] = wm
		}
	}

	type projAcc struct {
		proj           domain.Project
		readPathCtx    *projectReadPathContext
		preview        wire.HistoryImportProjectPreview
		agents         map[string]*wire.HistoryImportAgentPreview
		newSess        map[string]bool
		updatedSess    map[string]bool
		enrichableSess map[string]bool
		snapshots      map[string]*readOnlySessionDedupSnapshot
	}
	projAccs := make(map[string]*projAcc, len(activeProjects))
	getProjAcc := func(p domain.Project) *projAcc {
		acc, ok := projAccs[p.ID]
		if !ok {
			acc = &projAcc{
				proj:        p,
				readPathCtx: buildProjectReadPathContext(p),
				preview: wire.HistoryImportProjectPreview{
					ProjectID:   p.ID,
					ProjectName: p.Name,
					DatasetID:   p.DatasetID,
				},
				agents:         make(map[string]*wire.HistoryImportAgentPreview),
				newSess:        make(map[string]bool),
				updatedSess:    make(map[string]bool),
				enrichableSess: make(map[string]bool),
				snapshots:      make(map[string]*readOnlySessionDedupSnapshot),
			}
			projAccs[p.ID] = acc
		}
		return acc
	}
	getAgentAcc := func(pa *projAcc, kind string) *wire.HistoryImportAgentPreview {
		ag, ok := pa.agents[kind]
		if !ok {
			ag = &wire.HistoryImportAgentPreview{AgentKind: kind}
			pa.agents[kind] = ag
		}
		return ag
	}

	wsFilter := agents.NewWorkspacePathFilter(disc.Home)
	unmatchedByPath := make(map[string]*unmatchedAcc)

	type matchedSource struct {
		src  history.SourceFile
		proj domain.Project
	}
	var matched []matchedSource

	for _, src := range sources {
		if err := ctx.Err(); err != nil {
			return wire.HistoryImportScanResponse{}, err
		}
		ws := strings.TrimSpace(src.WorkspacePath)
		if ws == "" {
			// Rare fallback when cwd appeared past the 64 KiB header peek.
			if cand, parseErr := parseAndFilterHistorySource(ctx, src, nil, false, nil); parseErr == nil {
				ws = strings.TrimSpace(cand.meta.WorkspacePath)
				src.WorkspacePath = ws
			}
		}
		if proj, ok := matchHistoryWorkspaceProject(ctx, opts.Store, activeByID, ws, wsFilter.Home()); ok {
			if len(targetProjects) > 0 && !targetProjects[proj.ID] {
				continue
			}
			matched = append(matched, matchedSource{src: src, proj: proj})
			continue
		}
		uPath, uExists, climbedProj, climbedMatched, validUnmatched := classifyUnmatchedHistoryWorkspace(ctx, opts.Store, activeByID, ws, wsFilter)
		if climbedMatched {
			if len(targetProjects) > 0 && !targetProjects[climbedProj.ID] {
				continue
			}
			matched = append(matched, matchedSource{src: src, proj: climbedProj})
			continue
		}
		if validUnmatched && len(targetProjects) == 0 {
			acc := unmatchedByPath[uPath]
			if acc == nil {
				acc = &unmatchedAcc{path: uPath}
				unmatchedByPath[uPath] = acc
			}
			acc.add(src.AgentKind, cmp.Or(src.SessionIDHint, src.SourcePath), uExists)
		}
	}

	// Process top-level sessions before child subagents and paginated SQLite sources before JSONL
	// continuations for the same session so preview counts remain consistent.
	slices.SortStableFunc(matched, func(a, b matchedSource) int {
		aSub := strings.TrimSpace(a.src.ParentSessionIDHint) != ""
		bSub := strings.TrimSpace(b.src.ParentSessionIDHint) != ""
		if aSub != bSub {
			if !aSub {
				return -1
			}
			return 1
		}
		aSQL := strings.Contains(a.src.SourcePath, "#thread=")
		bSQL := strings.Contains(b.src.SourcePath, "#thread=")
		if aSQL != bSQL {
			if aSQL {
				return -1
			}
			return 1
		}
		return 0
	})

	resp := wire.HistoryImportScanResponse{
		SupportedAgentKinds: history.SupportedKinds(),
		ProjectID:           requestedProjectID,
		MatchedProjects:     []wire.HistoryImportProjectPreview{},
		UnmatchedWorkspaces: buildUnmatchedSlice(unmatchedByPath),
	}

	for _, item := range matched {
		if err := ctx.Err(); err != nil {
			return wire.HistoryImportScanResponse{}, err
		}
		src, proj := item.src, item.proj
		pa := getProjAcc(proj)
		ag := getAgentAcc(pa, src.AgentKind)

		pa.preview.FilesScanned++
		ag.FilesScanned++
		resp.FilesScanned++

		refID := domain.HistoryWatermarkRefID(src.SourcePath)
		wm, hasWM := wmByKey[[2]string{proj.DatasetID, refID}]
		var curPtr *history.ImportCursor
		needsTraceBackfill := req.IncludeToolTraces && hasWM && !wm.IncludeToolTraces
		isLegacyWM := hasWM && !wm.Tombstoned && wm.ReadPathsVersion < domain.HistoryReadPathsVersion
		if isLegacyWM {
			pa.preview.LegacyWatermarksWithoutReadPaths++
			ag.LegacyWatermarksWithoutReadPaths++
			resp.LegacyWatermarksWithoutReadPaths++
		}
		needsReadPathsEnrich := req.EnrichReadPaths && isLegacyWM
		if hasWM && watermarkAllowsFastSkip(wm) && !needsTraceBackfill && !needsReadPathsEnrich {
			cur := historyWatermarkToCursor(wm)
			if history.CursorMatchesUnchanged(src, cur) {
				pa.preview.FilesUnchanged++
				ag.FilesUnchanged++
				resp.FilesUnchanged++
				continue
			}
			if cur.ResumeByteOffset > 0 {
				curPtr = &cur
			}
		}

		cand, parseErr := parseAndFilterHistorySource(ctx, src, curPtr, req.IncludeToolTraces, pa.readPathCtx)
		if parseErr != nil {
			continue
		}
		pa.preview.FilteredCount += cand.filtered
		ag.FilteredCount += cand.filtered

		sessionID := cmp.Or(strings.TrimSpace(cand.meta.SessionID), strings.TrimSpace(src.SessionIDHint))
		if sessionID == "" || (len(cand.turns) == 0 && len(cand.traces) == 0 && len(cand.trailingReadPaths) == 0) {
			continue
		}
		parentID := cmp.Or(strings.TrimSpace(cand.meta.ParentSessionID), strings.TrimSpace(src.ParentSessionIDHint))
		snap, ok := pa.snapshots[sessionID]
		if !ok {
			loadedSnap, snapErr := loadReadOnlySessionSnapshot(ctx, opts.Store.Reader(), proj.DatasetID, sessionID, parentID, src.AgentKind)
			if snapErr != nil {
				return wire.HistoryImportScanResponse{}, snapErr
			}
			if hasWM && (wm.ImportedQACount > 0 || wm.ImportedTraceCount > 0) {
				loadedSnap.exists = true
			}
			snap = &loadedSnap
			pa.snapshots[sessionID] = snap
		}
		newQA, newTraces, dedup, enrichableTurns := countNewPreviewItems(proj.DatasetID, sessionID, snap, cand)
		pa.preview.NewQACount += newQA
		pa.preview.NewTraceCount += newTraces
		pa.preview.DedupSkippedCount += dedup
		pa.preview.EnrichableTurnCount += enrichableTurns
		ag.NewQACount += newQA
		ag.NewTraceCount += newTraces
		ag.DedupSkippedCount += dedup
		ag.EnrichableTurnCount += enrichableTurns
		resp.NewQACount += newQA
		resp.NewTraceCount += newTraces
		resp.EnrichableTurnCount += enrichableTurns

		if enrichableTurns > 0 {
			agentSessKey := src.AgentKind + "\x00" + sessionID
			if !pa.enrichableSess[sessionID] {
				pa.enrichableSess[sessionID] = true
				pa.preview.EnrichableSessions++
				resp.EnrichableSessions++
			}
			if !pa.enrichableSess[agentSessKey] {
				pa.enrichableSess[agentSessKey] = true
				ag.EnrichableSessions++
			}
		}

		if newQA > 0 || newTraces > 0 {
			agentSessKey := src.AgentKind + "\x00" + sessionID
			if snap.exists {
				if !pa.updatedSess[sessionID] && !pa.newSess[sessionID] {
					pa.updatedSess[sessionID] = true
					pa.preview.UpdatedSessions++
					resp.UpdatedSessions++
				}
				if !pa.updatedSess[agentSessKey] && !pa.newSess[agentSessKey] {
					pa.updatedSess[agentSessKey] = true
					ag.UpdatedSessions++
				}
			} else {
				if !pa.newSess[sessionID] {
					pa.newSess[sessionID] = true
					pa.preview.NewSessions++
					resp.NewSessions++
				}
				if !pa.newSess[agentSessKey] {
					pa.newSess[agentSessKey] = true
					ag.NewSessions++
				}
			}
		}
	}

	for _, p := range activeProjects {
		pa, ok := projAccs[p.ID]
		if !ok {
			if targetProjects[p.ID] {
				resp.MatchedProjects = append(resp.MatchedProjects, wire.HistoryImportProjectPreview{
					ProjectID:   p.ID,
					ProjectName: p.Name,
					DatasetID:   p.DatasetID,
				})
			}
			continue
		}
		for _, k := range history.SupportedKinds() {
			if ag, exists := pa.agents[k]; exists {
				pa.preview.Agents = append(pa.preview.Agents, *ag)
			}
		}
		resp.MatchedProjects = append(resp.MatchedProjects, pa.preview)
	}
	return resp, nil
}

func domainRunToWireSummary(run domain.HistoryImportRun) wire.HistoryImportRunSummary {
	errs := make([]wire.HistoryImportSourceError, 0, len(run.SourceErrors))
	for _, se := range run.SourceErrors {
		errs = append(errs, wire.HistoryImportSourceError{
			AgentKind: se.AgentKind,
			ErrorCode: se.ErrorCode,
			Count:     se.Count,
		})
	}
	projs := make([]wire.HistoryImportProjectResult, 0, len(run.Projects))
	for _, p := range run.Projects {
		projs = append(projs, wire.HistoryImportProjectResult{
			ProjectID:          p.ProjectID,
			ProjectName:        p.ProjectName,
			DatasetID:          p.DatasetID,
			FilesScanned:       p.FilesScanned,
			FilesUnchanged:     p.FilesUnchanged,
			SessionsTouched:    p.SessionsTouched,
			ImportedQACount:    p.ImportedQACount,
			ImportedTraceCount: p.ImportedTraceCount,
			EnrichedSessions:   p.EnrichedSessions,
			EnrichedTurnCount:  p.EnrichedTurnCount,
			DedupSkippedCount:  p.DedupSkippedCount,
			FilteredCount:      p.FilteredCount,
		})
	}
	return wire.HistoryImportRunSummary{
		RunID:                   run.RunID,
		ScopeID:                 run.ScopeID,
		ProjectID:               run.ProjectID,
		Trigger:                 run.Trigger,
		RequestedProjectID:      run.RequestedProjectID,
		RequestedProjectIDs:     slices.Clone(run.RequestedProjectIDs),
		RequestedAgentKinds:     slices.Clone(run.RequestedAgentKinds),
		IncludeToolTraces:       run.IncludeToolTraces,
		EnrichReadPaths:         run.EnrichReadPaths,
		DiscoverWorkspaces:      run.DiscoverWorkspaces,
		Status:                  run.Status,
		Phase:                   run.Phase,
		ErrorCode:               run.ErrorCode,
		AttemptCount:            run.AttemptCount,
		StartedAt:               run.StartedAt,
		FinishedAt:              run.FinishedAt,
		FilesScanned:            run.FilesScanned,
		FilesUnchanged:          run.FilesUnchanged,
		SessionsTouched:         run.SessionsTouched,
		ImportedQACount:         run.ImportedQACount,
		ImportedTraceCount:      run.ImportedTraceCount,
		EnrichedSessions:        run.EnrichedSessions,
		EnrichedTurnCount:       run.EnrichedTurnCount,
		DedupSkippedCount:       run.DedupSkippedCount,
		FilteredCount:           run.FilteredCount,
		MalformedCount:          run.MalformedCount,
		UnmatchedWorkspaceCount: run.UnmatchedWorkspaceCount,
		DiscoveredRecordedCount: run.DiscoveredRecordedCount,
		FailedSourceCount:       run.FailedSourceCount,
		TouchedProjectIDs:       slices.Clone(run.TouchedProjectIDs),
		TouchedDatasetIDs:       slices.Clone(run.TouchedDatasetIDs),
		Projects:                projs,
		SourceErrors:            errs,
		UpdatedAt:               run.UpdatedAt,
	}
}

func watermarkErrorAndStatus(cand parsedHistoryCandidate) (status, errorCode string) {
	switch {
	case cand.diag.MalformedLinesSkipped > 0:
		return domain.HistoryStatusPartialFailed, "malformed_jsonl_line"
	case cand.diag.OversizedLinesSkipped > 0:
		return domain.HistoryStatusPartialFailed, "oversize_turn_skipped"
	case cand.filtered > 0:
		return domain.HistoryStatusPartialFailed, "privacy_filtered"
	default:
		return domain.HistoryStatusCommitted, ""
	}
}

// ExecuteHistoryImport runs an archive-only incremental historical conversation import,
// committing per-session batches + FTS5 chunks + source watermarks atomically.
func ExecuteHistoryImport(ctx context.Context, opts HistoryImportOptions, req wire.HistoryImportRunRequest) (wire.HistoryImportRunResponse, error) {
	resp, _, err := executeHistoryImportWithEvents(ctx, opts, req, nil)
	return resp, err
}

func isContextCancelErr(ctx context.Context, err error) bool {
	return (ctx != nil && ctx.Err() != nil) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func saveHistoryRunFinal(ctx context.Context, store *domain.Store, run domain.HistoryImportRun) domain.HistoryImportRun {
	if store == nil {
		return run
	}
	saveCtx := ctx
	var cancel context.CancelFunc
	if saveCtx == nil || saveCtx.Err() != nil || run.Status == domain.HistoryStatusCancelled {
		saveCtx, cancel = context.WithTimeout(context.WithoutCancel(cmp.Or(ctx, context.Background())), 3*time.Second)
		defer cancel()
	}
	if saved, err := store.SaveHistoryImportRun(saveCtx, run); err == nil {
		return saved
	}
	return run
}

func executeHistoryImportWithEvents(ctx context.Context, opts HistoryImportOptions, req wire.HistoryImportRunRequest, precreatedRun *domain.HistoryImportRun) (wire.HistoryImportRunResponse, [][2]string, error) {
	if opts.Store == nil {
		return wire.HistoryImportRunResponse{}, nil, domain.ErrInvalidArgument
	}
	kinds, err := validateRequestedHistoryKinds(req.AgentKinds)
	if err != nil {
		return wire.HistoryImportRunResponse{}, nil, err
	}
	requestedProjectIDs, err := normalizeRequestedProjectIDs(req.ProjectID, req.ProjectIDs)
	if err != nil {
		return wire.HistoryImportRunResponse{}, nil, err
	}
	requestedProjectID := ""
	if len(requestedProjectIDs) == 1 {
		requestedProjectID = requestedProjectIDs[0]
	}
	targetProjects := make(map[string]bool, len(requestedProjectIDs))
	for _, id := range requestedProjectIDs {
		targetProjects[id] = true
	}
	activeProjects, activeByID, err := loadActiveHistoryProjects(ctx, opts.Store, requestedProjectIDs)
	if err != nil {
		return wire.HistoryImportRunResponse{}, nil, err
	}

	var run domain.HistoryImportRun
	if precreatedRun != nil {
		run = *precreatedRun
	} else {
		if _, _, recErr := opts.Store.RecoverStaleHistoryImports(ctx, ""); recErr != nil {
			return wire.HistoryImportRunResponse{}, nil, recErr
		}
		scopeID := "global"
		singleProjectID := ""
		if requestedProjectID != "" {
			singleProjectID = requestedProjectID
			scopeID = activeByID[requestedProjectID].DatasetID
		}
		trigger := cmp.Or(strings.TrimSpace(req.Trigger), "api")
		nowStart := domain.NowUTCMicro()
		run = domain.HistoryImportRun{
			RunID:               rand.Text(),
			ScopeID:             scopeID,
			ProjectID:           singleProjectID,
			Trigger:             trigger,
			RequestedProjectID:  requestedProjectID,
			RequestedProjectIDs: slices.Clone(requestedProjectIDs),
			RequestedAgentKinds: kinds,
			IncludeToolTraces:   req.IncludeToolTraces,
			EnrichReadPaths:     req.EnrichReadPaths,
			DiscoverWorkspaces:  req.DiscoverWorkspaces,
			Status:              domain.HistoryStatusRunning,
			Phase:               "scanning",
			AttemptCount:        1,
			StartedAt:           nowStart,
		}
		run, err = opts.Store.SaveHistoryImportRun(ctx, run)
		if err != nil {
			return wire.HistoryImportRunResponse{}, nil, err
		}
	}
	notifyProgress := func() {
		if opts.OnProgress != nil {
			opts.OnProgress(domainRunToWireSummary(run))
		}
	}
	notifyProgress()

	disc := normalizeHistoryDiscovery(opts.Discovery)
	extraProfiles := collectHistoryExtraProfiles(ctx, opts.Store, disc)
	sources, scanErr := history.ScanSources(ctx, history.ScanOptions{
		Discovery:       disc,
		Kinds:           kinds,
		ExtraProfiles:   extraProfiles,
		IncludeSubagent: true,
	})
	if scanErr != nil {
		run.Status = domain.HistoryStatusFailed
		run.Phase = "failed"
		run.ErrorCode = "scan_sources_failed"
		run.FinishedAt = domain.NowUTCMicro()
		if isContextCancelErr(ctx, scanErr) {
			run.Status = domain.HistoryStatusCancelled
			run.Phase = "cancelled"
			run.ErrorCode = "context_cancelled"
		}
		_ = saveHistoryRunFinal(ctx, opts.Store, run)
		return wire.HistoryImportRunResponse{}, nil, scanErr
	}

	datasetFilter := ""
	if requestedProjectID != "" {
		datasetFilter = activeByID[requestedProjectID].DatasetID
	}
	storedWMs, wmErr := opts.Store.LoadHistoryWatermarks(ctx, datasetFilter, "")
	if wmErr != nil {
		run.Status = domain.HistoryStatusFailed
		run.Phase = "failed"
		run.ErrorCode = "load_watermarks_failed"
		run.FinishedAt = domain.NowUTCMicro()
		if isContextCancelErr(ctx, wmErr) {
			run.Status = domain.HistoryStatusCancelled
			run.Phase = "cancelled"
			run.ErrorCode = "context_cancelled"
		}
		_ = saveHistoryRunFinal(ctx, opts.Store, run)
		return wire.HistoryImportRunResponse{}, nil, wmErr
	}
	wmByKey := make(map[[2]string]domain.HistorySourceWatermark, len(storedWMs))
	for _, wm := range storedWMs {
		refID := cmp.Or(wm.RefID, domain.HistoryWatermarkRefID(wm.SourcePath))
		key := [2]string{wm.DatasetID, refID}
		if _, exists := wmByKey[key]; !exists {
			wmByKey[key] = wm
		}
	}

	wsFilter := agents.NewWorkspacePathFilter(disc.Home)
	unmatchedByPath := make(map[string]*unmatchedAcc)

	type matchedSource struct {
		src  history.SourceFile
		proj domain.Project
	}
	var matched []matchedSource

	for _, src := range sources {
		if ctxErr := ctx.Err(); ctxErr != nil {
			run.Status = domain.HistoryStatusCancelled
			run.Phase = "cancelled"
			run.ErrorCode = "context_cancelled"
			run.FinishedAt = domain.NowUTCMicro()
			if saved, saveErr := opts.Store.SaveHistoryImportRun(context.Background(), run); saveErr == nil {
				run = saved
			}
			return wire.HistoryImportRunResponse{
				Run:                 domainRunToWireSummary(run),
				Projects:            []wire.HistoryImportProjectResult{},
				UnmatchedWorkspaces: buildUnmatchedSlice(unmatchedByPath),
			}, nil, ctxErr
		}
		ws := strings.TrimSpace(src.WorkspacePath)
		if ws == "" {
			if cand, pErr := parseAndFilterHistorySource(ctx, src, nil, false, nil); pErr == nil {
				ws = strings.TrimSpace(cand.meta.WorkspacePath)
				src.WorkspacePath = ws
			}
		}
		if proj, ok := matchHistoryWorkspaceProject(ctx, opts.Store, activeByID, ws, wsFilter.Home()); ok {
			if len(targetProjects) > 0 && !targetProjects[proj.ID] {
				continue
			}
			matched = append(matched, matchedSource{src: src, proj: proj})
			continue
		}
		uPath, uExists, climbedProj, climbedMatched, validUnmatched := classifyUnmatchedHistoryWorkspace(ctx, opts.Store, activeByID, ws, wsFilter)
		if climbedMatched {
			if len(targetProjects) > 0 && !targetProjects[climbedProj.ID] {
				continue
			}
			matched = append(matched, matchedSource{src: src, proj: climbedProj})
			continue
		}
		if validUnmatched && len(targetProjects) == 0 {
			acc := unmatchedByPath[uPath]
			if acc == nil {
				acc = &unmatchedAcc{path: uPath}
				unmatchedByPath[uPath] = acc
			}
			acc.add(src.AgentKind, cmp.Or(src.SessionIDHint, src.SourcePath), uExists)
		}
	}

	// Group by project, import top-level sessions before child subagents, and paginated SQLite sources
	// before JSONL continuations within each project so subagents inherit parent identity and turns merge cleanly.
	slices.SortStableFunc(matched, func(a, b matchedSource) int {
		if c := cmp.Compare(a.proj.ID, b.proj.ID); c != 0 {
			return c
		}
		aSub := strings.TrimSpace(a.src.ParentSessionIDHint) != ""
		bSub := strings.TrimSpace(b.src.ParentSessionIDHint) != ""
		if aSub != bSub {
			if !aSub {
				return -1
			}
			return 1
		}
		aSQL := strings.Contains(a.src.SourcePath, "#thread=")
		bSQL := strings.Contains(b.src.SourcePath, "#thread=")
		if aSQL != bSQL {
			if aSQL {
				return -1
			}
			return 1
		}
		return 0
	})

	unmatchedList := buildUnmatchedSlice(unmatchedByPath)
	run.UnmatchedWorkspaceCount = len(unmatchedList)
	run.Phase = "importing"
	notifyProgress()

	type projRunAcc struct {
		proj             domain.Project
		readPathCtx      *projectReadPathContext
		res              wire.HistoryImportProjectResult
		sessions         map[string]bool
		enrichedSessions map[string]bool
	}
	projResults := make(map[string]*projRunAcc, len(activeProjects))
	getProjRes := func(p domain.Project) *projRunAcc {
		pr, ok := projResults[p.ID]
		if !ok {
			pr = &projRunAcc{
				proj:        p,
				readPathCtx: buildProjectReadPathContext(p),
				res: wire.HistoryImportProjectResult{
					ProjectID:   p.ID,
					ProjectName: p.Name,
					DatasetID:   p.DatasetID,
				},
				sessions:         make(map[string]bool),
				enrichedSessions: make(map[string]bool),
			}
			projResults[p.ID] = pr
		}
		return pr
	}

	sourceErrCounts := make(map[[2]string]int)
	recordSourceErr := func(agentKind, code string) {
		run.FailedSourceCount++
		sourceErrCounts[[2]string{agentKind, code}]++
	}
	touchedSet := make(map[string]string) // projectID -> datasetID
	emittedProjEvents := make(map[string]bool)
	flushProjectEvent := func(projectID string) {
		if opts.OnProjectTouched == nil || projectID == "" || emittedProjEvents[projectID] {
			return
		}
		if ds, ok := touchedSet[projectID]; ok {
			emittedProjEvents[projectID] = true
			opts.OnProjectTouched(projectID, ds)
		}
	}
	touchedSessionsGlobal := make(map[string]bool)
	enrichedSessionsGlobal := make(map[string]bool)
	changedSourcesAttempted := 0
	abortedTargetProject := false
	lastProjID := ""

	for _, item := range matched {
		if lastProjID != "" && item.proj.ID != lastProjID {
			flushProjectEvent(lastProjID)
		}
		lastProjID = item.proj.ID
		if ctxErr := ctx.Err(); ctxErr != nil {
			run.Status = domain.HistoryStatusCancelled
			run.Phase = "cancelled"
			run.ErrorCode = "context_cancelled"
			break
		}
		src, proj := item.src, item.proj
		pr := getProjRes(proj)
		run.FilesScanned++
		pr.res.FilesScanned++

		refID := domain.HistoryWatermarkRefID(src.SourcePath)
		prevWM, hasWM := wmByKey[[2]string{proj.DatasetID, refID}]
		var curPtr *history.ImportCursor
		needsTraceBackfill := req.IncludeToolTraces && hasWM && !prevWM.IncludeToolTraces
		needsReadPathsEnrich := req.EnrichReadPaths && hasWM && !prevWM.Tombstoned && prevWM.ReadPathsVersion < domain.HistoryReadPathsVersion
		if hasWM && watermarkAllowsFastSkip(prevWM) && !needsTraceBackfill && !needsReadPathsEnrich {
			cur := historyWatermarkToCursor(prevWM)
			if history.CursorMatchesUnchanged(src, cur) {
				run.FilesUnchanged++
				pr.res.FilesUnchanged++
				continue
			}
			if cur.ResumeByteOffset > 0 {
				curPtr = &cur
			}
		}

		changedSourcesAttempted++
		attemptNum := prevWM.AttemptCount + 1

		// Detect truncation conflict before streaming so rejected_conflict is recorded explicitly.
		if hasWM && prevWM.ResumeByteOffset > 0 && src.FileSize < prevWM.ResumeByteOffset {
			conflictWM := prevWM
			conflictWM.DatasetID = proj.DatasetID
			conflictWM.ProjectID = proj.ID
			conflictWM.AgentKind = src.AgentKind
			conflictWM.SourcePath = src.SourcePath
			conflictWM.RefID = refID
			conflictWM.Status = domain.HistoryStatusRejectedConflict
			conflictWM.ErrorCode = "source_truncated"
			conflictWM.AttemptCount = attemptNum
			conflictWM.LastRunID = run.RunID
			conflictWM.LastPhase = domain.HistoryStatusRejectedConflict
			_, _ = opts.Store.UpsertHistoryWatermark(ctx, conflictWM)
			curPtr = nil
		}

		cand, parseErr := parseAndFilterHistorySource(ctx, src, curPtr, req.IncludeToolTraces, pr.readPathCtx)
		if parseErr != nil {
			if isContextCancelErr(ctx, parseErr) {
				run.Status = domain.HistoryStatusCancelled
				run.Phase = "cancelled"
				run.ErrorCode = "context_cancelled"
				break
			}
			errCode := "source_io_error"
			failWM := prevWM
			failWM.DatasetID = proj.DatasetID
			failWM.ProjectID = proj.ID
			failWM.AgentKind = src.AgentKind
			failWM.SourcePath = src.SourcePath
			failWM.RefID = refID
			failWM.Status = domain.HistoryStatusFailed
			failWM.ErrorCode = errCode
			failWM.AttemptCount = attemptNum
			failWM.LastRunID = run.RunID
			failWM.LastPhase = domain.HistoryStatusFailed
			_, _ = opts.Store.UpsertHistoryWatermark(ctx, failWM)
			recordSourceErr(src.AgentKind, errCode)
			notifyProgress()
			continue
		}

		if hasWM && prevWM.ResumeByteOffset > 0 && curPtr != nil && cand.diag.ResetFromZero {
			conflictWM := prevWM
			conflictWM.DatasetID = proj.DatasetID
			conflictWM.ProjectID = proj.ID
			conflictWM.AgentKind = src.AgentKind
			conflictWM.SourcePath = src.SourcePath
			conflictWM.RefID = refID
			conflictWM.Status = domain.HistoryStatusRejectedConflict
			conflictWM.ErrorCode = "fingerprint_mismatch"
			conflictWM.AttemptCount = attemptNum
			conflictWM.LastRunID = run.RunID
			conflictWM.LastPhase = domain.HistoryStatusRejectedConflict
			_, _ = opts.Store.UpsertHistoryWatermark(ctx, conflictWM)
		}

		run.FilteredCount += cand.filtered
		run.MalformedCount += cand.malformed
		pr.res.FilteredCount += cand.filtered

		sessionID := cmp.Or(strings.TrimSpace(cand.meta.SessionID), strings.TrimSpace(src.SessionIDHint))
		wmStatus, wmErrCode := watermarkErrorAndStatus(cand)
		wmFiltered := cand.filtered
		wmMalformed := cand.malformed
		if curPtr != nil && !cand.diag.ResetFromZero {
			wmFiltered += prevWM.FilteredCount
			wmMalformed += prevWM.MalformedCount
		}

		parsedFromZero := !hasWM || curPtr == nil || prevWM.ResumeByteOffset == 0 || cand.diag.ResetFromZero
		nextReadPathsVer := prevWM.ReadPathsVersion
		if parsedFromZero || prevWM.ReadPathsVersion >= domain.HistoryReadPathsVersion {
			nextReadPathsVer = domain.HistoryReadPathsVersion
		}
		nextIncludeTraces := req.IncludeToolTraces
		if !req.IncludeToolTraces && hasWM && prevWM.IncludeToolTraces && !cand.diag.ResetFromZero && cand.nextCur.ResumeByteOffset <= prevWM.ResumeByteOffset {
			nextIncludeTraces = true
		}

		nextWM := domain.HistorySourceWatermark{
			DatasetID:           proj.DatasetID,
			ProjectID:           proj.ID,
			AgentKind:           src.AgentKind,
			SessionID:           sessionID,
			RefID:               refID,
			Status:              wmStatus,
			ErrorCode:           wmErrCode,
			AttemptCount:        attemptNum,
			SourcePath:          src.SourcePath,
			Device:              cand.nextCur.Device,
			Inode:               cand.nextCur.Inode,
			FileSize:            cand.nextCur.FileSize,
			MtimeNS:             cand.nextCur.MtimeNS,
			HeadFingerprint:     cand.nextCur.HeadFingerprint,
			ResumeByteOffset:    cand.nextCur.ResumeByteOffset,
			BoundaryFingerprint: cand.nextCur.BoundaryFingerprint,
			NextTurnIndex:       cand.nextCur.NextTurnIndex,
			LastMessageID:       cand.nextCur.LastMessageID,
			LastEventAt:         cand.nextCur.LastEventAt,
			CurrentCWD:          cand.nextCur.CurrentCWD,
			HasOpenTurn:         cand.nextCur.HasOpenTurn,
			IncludeToolTraces:   nextIncludeTraces,
			ReadPathsVersion:    nextReadPathsVer,
			ImportedQACount:     prevWM.ImportedQACount,
			ImportedTraceCount:  prevWM.ImportedTraceCount,
			DedupSkippedCount:   prevWM.DedupSkippedCount,
			FilteredCount:       wmFiltered,
			MalformedCount:      wmMalformed,
			LastRunID:           run.RunID,
			LastPhase:           wmStatus,
		}

		if sessionID == "" || (len(cand.turns) == 0 && len(cand.traces) == 0 && len(cand.trailingReadPaths) == 0) {
			if savedWM, upErr := opts.Store.UpsertHistoryWatermark(ctx, nextWM); upErr == nil {
				wmByKey[[2]string{proj.DatasetID, refID}] = savedWM
			} else {
				recordSourceErr(src.AgentKind, "sqlite_write_failed")
			}
			notifyProgress()
			continue
		}

		parentID := cmp.Or(strings.TrimSpace(cand.meta.ParentSessionID), strings.TrimSpace(src.ParentSessionIDHint))
		subRole := cmp.Or(strings.TrimSpace(cand.meta.SubagentRole), strings.TrimSpace(src.SubagentRoleHint))
		title := cmp.Or(strings.TrimSpace(cand.meta.HostTitle), strings.TrimSpace(src.TitleHint))

		sessionAux := ""
		if len(cand.turns) > 0 {
			firstAux := cand.turns[0].AuxiliaryKind
			allSameAux := firstAux != ""
			for _, t := range cand.turns[1:] {
				if t.AuxiliaryKind != firstAux {
					allSameAux = false
					break
				}
			}
			if allSameAux {
				sessionAux = firstAux
			}
		}

		batchRes, batchErr := opts.Store.ImportHistoricalSessionBatch(ctx, domain.HistorySessionBatchInput{
			ProjectID:                  proj.ID,
			DatasetID:                  proj.DatasetID,
			SessionID:                  sessionID,
			AgentKind:                  src.AgentKind,
			Title:                      title,
			ParentSessionID:            parentID,
			SubagentRole:               subRole,
			AuxiliaryKind:              sessionAux,
			Turns:                      cand.turns,
			Traces:                     cand.traces,
			TrailingReadPaths:          cand.trailingReadPaths,
			TrailingPostErrorReadPaths: cand.trailingPostErrorReadPaths,
			TrailingReadPathsTruncated: cand.trailingReadPathsTruncated,
			Watermark:                  &nextWM,
			AccumulateWatermarkCounts:  true,
		})
		if batchErr != nil {
			if isContextCancelErr(ctx, batchErr) {
				run.Status = domain.HistoryStatusCancelled
				run.Phase = "cancelled"
				run.ErrorCode = "context_cancelled"
				break
			}
			if batchRes.AbortedUnbind {
				if targetProjects[proj.ID] {
					abortedTargetProject = true
				}
				recordSourceErr(src.AgentKind, "project_unbound")
			} else {
				failWM := prevWM
				failWM.DatasetID = proj.DatasetID
				failWM.ProjectID = proj.ID
				failWM.AgentKind = src.AgentKind
				failWM.SessionID = sessionID
				failWM.SourcePath = src.SourcePath
				failWM.RefID = refID
				failWM.Status = domain.HistoryStatusFailed
				failWM.ErrorCode = "sqlite_write_failed"
				failWM.AttemptCount = attemptNum
				failWM.LastRunID = run.RunID
				failWM.LastPhase = domain.HistoryStatusFailed
				_, _ = opts.Store.UpsertHistoryWatermark(ctx, failWM)
				recordSourceErr(src.AgentKind, "sqlite_write_failed")
			}
			notifyProgress()
			continue
		}

		if batchRes.Watermark != nil {
			wmByKey[[2]string{proj.DatasetID, refID}] = *batchRes.Watermark
			if needsReadPathsEnrich && batchRes.Watermark.ReadPathsVersion > prevWM.ReadPathsVersion {
				touchedSet[proj.ID] = proj.DatasetID
			}
		}

		run.ImportedQACount += batchRes.ImportedQACount
		run.ImportedTraceCount += batchRes.ImportedTraceCount
		run.EnrichedTurnCount += batchRes.EnrichedTurnCount
		run.DedupSkippedCount += batchRes.DedupSkippedCount
		pr.res.ImportedQACount += batchRes.ImportedQACount
		pr.res.ImportedTraceCount += batchRes.ImportedTraceCount
		pr.res.EnrichedTurnCount += batchRes.EnrichedTurnCount
		pr.res.DedupSkippedCount += batchRes.DedupSkippedCount

		if batchRes.EnrichedTurnCount > 0 {
			touchedSet[proj.ID] = proj.DatasetID
			if !pr.enrichedSessions[sessionID] {
				pr.enrichedSessions[sessionID] = true
				pr.res.EnrichedSessions++
			}
			gKey := proj.DatasetID + "\x00" + sessionID
			if !enrichedSessionsGlobal[gKey] {
				enrichedSessionsGlobal[gKey] = true
				run.EnrichedSessions++
			}
		}

		if batchRes.ImportedQACount > 0 || batchRes.ImportedTraceCount > 0 {
			touchedSet[proj.ID] = proj.DatasetID
			if !pr.sessions[sessionID] {
				pr.sessions[sessionID] = true
				pr.res.SessionsTouched++
			}
			gKey := proj.DatasetID + "\x00" + sessionID
			if !touchedSessionsGlobal[gKey] {
				touchedSessionsGlobal[gKey] = true
				run.SessionsTouched++
			}
		}
		notifyProgress()
	}
	flushProjectEvent(lastProjID)

	if req.DiscoverWorkspaces && run.Status != domain.HistoryStatusCancelled {
		for _, uw := range unmatchedList {
			if !uw.ExistsOnDisk {
				continue
			}
			primaryKind := ""
			if len(uw.AgentKinds) > 0 {
				primaryKind = uw.AgentKinds[0]
			}
			recErr := opts.Store.RecordDiscoveredWorkspace(ctx, domain.DiscoveredWorkspaceInput{
				WorkspacePath: uw.Path,
				Name:          uw.Name,
				AgentID:       primaryKind,
				AgentKind:     primaryKind,
				Source:        "host_history",
			})
			if recErr == nil {
				run.DiscoveredRecordedCount++
			}
		}
	}

	var touchedEvents [][2]string
	for _, p := range activeProjects {
		if ds, ok := touchedSet[p.ID]; ok {
			run.TouchedProjectIDs = append(run.TouchedProjectIDs, p.ID)
			if !slices.Contains(run.TouchedDatasetIDs, ds) {
				run.TouchedDatasetIDs = append(run.TouchedDatasetIDs, ds)
			}
			touchedEvents = append(touchedEvents, [2]string{p.ID, ds})
		}
	}

	for key, cnt := range sourceErrCounts {
		run.SourceErrors = append(run.SourceErrors, domain.HistorySourceErrorSummary{
			AgentKind: key[0],
			ErrorCode: key[1],
			Count:     cnt,
		})
	}
	slices.SortFunc(run.SourceErrors, func(a, b domain.HistorySourceErrorSummary) int {
		if c := cmp.Compare(a.AgentKind, b.AgentKind); c != 0 {
			return c
		}
		return cmp.Compare(a.ErrorCode, b.ErrorCode)
	})

	if ctx.Err() != nil {
		run.Status = domain.HistoryStatusCancelled
		run.Phase = "cancelled"
		run.ErrorCode = "context_cancelled"
	} else if run.Status != domain.HistoryStatusCancelled {
		switch {
		case abortedTargetProject:
			run.Status = domain.HistoryStatusAbortedUnbind
			run.Phase = domain.HistoryStatusAbortedUnbind
			run.ErrorCode = "project_unbound"
		case run.FailedSourceCount > 0 && changedSourcesAttempted > 0 && run.FailedSourceCount == changedSourcesAttempted &&
			run.ImportedQACount == 0 && run.ImportedTraceCount == 0 && run.DedupSkippedCount == 0:
			run.Status = domain.HistoryStatusFailed
			run.Phase = domain.HistoryStatusFailed
			if len(run.SourceErrors) > 0 {
				run.ErrorCode = run.SourceErrors[0].ErrorCode
			} else {
				run.ErrorCode = "source_io_error"
			}
		case run.FailedSourceCount > 0:
			run.Status = domain.HistoryStatusPartialFailed
			run.Phase = domain.HistoryStatusPartialFailed
			run.ErrorCode = "partial_source_errors"
		case run.MalformedCount > 0:
			run.Status = domain.HistoryStatusPartialFailed
			run.Phase = domain.HistoryStatusPartialFailed
			run.ErrorCode = "malformed_jsonl_line"
		default:
			run.Status = domain.HistoryStatusSucceeded
			run.Phase = domain.HistoryStatusSucceeded
			run.ErrorCode = ""
		}
	}

	projectList := make([]wire.HistoryImportProjectResult, 0, len(projResults))
	domainProjects := make([]domain.HistoryImportProjectSummary, 0, len(projResults))
	for _, p := range activeProjects {
		var item wire.HistoryImportProjectResult
		include := false
		if pr, ok := projResults[p.ID]; ok {
			item = pr.res
			include = true
		} else if targetProjects[p.ID] {
			item = wire.HistoryImportProjectResult{
				ProjectID:   p.ID,
				ProjectName: p.Name,
				DatasetID:   p.DatasetID,
			}
			include = true
		}
		if include {
			projectList = append(projectList, item)
			domainProjects = append(domainProjects, domain.HistoryImportProjectSummary{
				ProjectID:          item.ProjectID,
				ProjectName:        item.ProjectName,
				DatasetID:          item.DatasetID,
				FilesScanned:       item.FilesScanned,
				FilesUnchanged:     item.FilesUnchanged,
				SessionsTouched:    item.SessionsTouched,
				ImportedQACount:    item.ImportedQACount,
				ImportedTraceCount: item.ImportedTraceCount,
				EnrichedSessions:   item.EnrichedSessions,
				EnrichedTurnCount:  item.EnrichedTurnCount,
				DedupSkippedCount:  item.DedupSkippedCount,
				FilteredCount:      item.FilteredCount,
			})
		}
	}
	run.Projects = domainProjects
	run.FinishedAt = domain.NowUTCMicro()
	run = saveHistoryRunFinal(ctx, opts.Store, run)

	return wire.HistoryImportRunResponse{
		Run:                 domainRunToWireSummary(run),
		Projects:            projectList,
		UnmatchedWorkspaces: unmatchedList,
	}, touchedEvents, ctx.Err()
}

// ReadHistoryImportStatus queries in-flight and persisted historical import run receipts and watermarks.
func ReadHistoryImportStatus(ctx context.Context, store *domain.Store, projectID string, activeRun *wire.HistoryImportRunSummary) (wire.HistoryImportStatusResponse, error) {
	projectID = strings.TrimSpace(projectID)
	if store == nil {
		if projectID != "" {
			if domain.IsProtectedProject(projectID, projectID) {
				return wire.HistoryImportStatusResponse{}, domain.ErrProjectProtected
			}
			return wire.HistoryImportStatusResponse{}, domain.ErrNotFound
		}
		return wire.HistoryImportStatusResponse{
			Running:             false,
			SupportedAgentKinds: history.SupportedKinds(),
			LatestRuns:          []wire.HistoryImportRunSummary{},
			WatermarkCount:      0,
			Watermarks:          []wire.HistoryImportWatermarkSummary{},
		}, nil
	}
	datasetFilter := ""
	if projectID != "" {
		_, byID, err := loadActiveHistoryProjects(ctx, store, []string{projectID})
		if err != nil {
			return wire.HistoryImportStatusResponse{}, err
		}
		datasetFilter = byID[projectID].DatasetID
	}

	runs, err := store.LatestHistoryImportRunsForDataset(ctx, datasetFilter, 10)
	if err != nil {
		return wire.HistoryImportStatusResponse{}, err
	}
	latest := make([]wire.HistoryImportRunSummary, 0, len(runs))
	for _, r := range runs {
		latest = append(latest, domainRunToWireSummary(r))
	}

	watermarks, err := store.LoadHistoryWatermarks(ctx, datasetFilter, "")
	if err != nil {
		return wire.HistoryImportStatusResponse{}, err
	}
	type wmGroupKey struct {
		datasetID string
		projectID string
		agentKind string
	}
	grouped := make(map[wmGroupKey]*wire.HistoryImportWatermarkSummary)
	for _, wm := range watermarks {
		key := wmGroupKey{datasetID: wm.DatasetID, projectID: wm.ProjectID, agentKind: wm.AgentKind}
		g := grouped[key]
		if g == nil {
			g = &wire.HistoryImportWatermarkSummary{
				DatasetID: wm.DatasetID,
				ProjectID: wm.ProjectID,
				AgentKind: wm.AgentKind,
			}
			grouped[key] = g
		}
		g.SourceCount++
		g.ImportedQACount += wm.ImportedQACount
		g.ImportedTraceCount += wm.ImportedTraceCount
		if wm.UpdatedAt > g.LastUpdatedAt {
			g.LastUpdatedAt = wm.UpdatedAt
		}
	}
	wmSummaries := make([]wire.HistoryImportWatermarkSummary, 0, len(grouped))
	for _, g := range grouped {
		wmSummaries = append(wmSummaries, *g)
	}
	slices.SortFunc(wmSummaries, func(a, b wire.HistoryImportWatermarkSummary) int {
		if c := cmp.Compare(a.ProjectID, b.ProjectID); c != 0 {
			return c
		}
		if c := cmp.Compare(a.DatasetID, b.DatasetID); c != 0 {
			return c
		}
		return cmp.Compare(a.AgentKind, b.AgentKind)
	})

	running := activeRun != nil
	if running && projectID != "" {
		if len(activeRun.RequestedProjectIDs) > 0 {
			if !slices.Contains(activeRun.RequestedProjectIDs, projectID) {
				activeRun = nil
				running = false
			}
		} else if (activeRun.RequestedProjectID != "" && activeRun.RequestedProjectID != projectID) ||
			(activeRun.ScopeID != "" && activeRun.ScopeID != "global" && activeRun.ScopeID != datasetFilter) {
			activeRun = nil
			running = false
		}
	}

	return wire.HistoryImportStatusResponse{
		Running:             running,
		ProjectID:           projectID,
		SupportedAgentKinds: history.SupportedKinds(),
		ActiveRun:           activeRun,
		LatestRuns:          latest,
		WatermarkCount:      len(watermarks),
		Watermarks:          wmSummaries,
	}, nil
}
