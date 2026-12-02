package gateway

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

func (s *Server) projectFileAccess(w http.ResponseWriter, r *http.Request) (domain.Project, engine.FileSyncer, bool) {
	if !s.management(w, r) {
		return domain.Project{}, nil, false
	}
	syncer, ok := engine.AsFileSyncer(s.cfg.Engine)
	if !ok {
		writeEngineError(w, engine.ErrUnsupportedCapability)
		return domain.Project{}, nil, false
	}
	project, err := s.cfg.Store.GetProject(r.Context(), r.PathValue("id"))
	if err != nil {
		writeDomainError(w, err)
		return domain.Project{}, nil, false
	}
	if strings.TrimSpace(project.DatasetID) == "" {
		writeError(w, 404, "not_found", "project has no bound dataset")
		return domain.Project{}, nil, false
	}
	return project, syncer, true
}

func projectFileRootID(datasetID, path string) string {
	return "root-" + digest([]byte(datasetID + "|" + path))[:16]
}

func lookupProjectFileRoot(ctx context.Context, syncer engine.FileSyncer, ds, path string) (string, error) {
	if lookup, ok := syncer.(interface {
		LookupFileRootID(context.Context, engine.Scope, string) (string, error)
	}); ok {
		id, err := lookup.LookupFileRootID(ctx, engine.Scope{DatasetID: ds}, path)
		if !errors.Is(err, engine.ErrNotFound) {
			return id, err
		}
	}
	return projectFileRootID(ds, path), nil
}

func isDescendantDir(rootInfo os.FileInfo, candidate string) (os.FileInfo, bool) {
	info, err := os.Stat(candidate)
	if err != nil || !info.IsDir() || os.SameFile(rootInfo, info) {
		return nil, false
	}
	for dir := filepath.Dir(candidate); ; dir = filepath.Dir(dir) {
		if st, err := os.Stat(dir); err == nil && os.SameFile(rootInfo, st) {
			return info, true
		}
		if filepath.Dir(dir) == dir {
			return nil, false
		}
	}
}

type excludedBoundary struct {
	path string
	info os.FileInfo
}

func resolveBoundaryPath(raw string) (path string, info os.FileInfo, ok bool) {
	trimmed := strings.TrimSpace(raw)
	if !filepath.IsAbs(trimmed) {
		return "", nil, false
	}
	clean := filepath.Clean(trimmed)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		if info, err := os.Stat(resolved); err == nil {
			if !info.IsDir() {
				return "", nil, false
			}
			return filepath.Clean(resolved), info, true
		}
	}
	// The alias may be temporarily unavailable. Resolve its nearest existing
	// ancestor so the missing suffix still uses the ancestor's canonical path.
	for child := clean; ; {
		parent := filepath.Dir(child)
		if parent == child {
			break
		}
		if resolved, err := filepath.EvalSymlinks(parent); err == nil {
			if info, err := os.Stat(resolved); err == nil && info.IsDir() {
				suffix, err := filepath.Rel(parent, clean)
				if err == nil {
					return filepath.Join(resolved, suffix), nil, true
				}
			}
		}
		child = parent
	}
	return canonicalSystemPrefix(clean), nil, true
}

func boundaryPathsForAliases(aliases []string) []string {
	var paths []string
	for _, raw := range aliases {
		trimmed := strings.TrimSpace(raw)
		if !filepath.IsAbs(trimmed) {
			continue
		}
		clean := filepath.Clean(trimmed)
		paths = append(paths, clean, canonicalSystemPrefix(clean))
		if resolved, _, ok := resolveBoundaryPath(clean); ok {
			paths = append(paths, resolved)
		}
	}
	slices.Sort(paths)
	return slices.Compact(paths)
}

func isLexicalChildBoundary(root, path string) bool {
	descendant := func(base string) bool {
		rel, err := filepath.Rel(base, path)
		return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	if descendant(root) || descendant(canonicalSystemPrefix(root)) {
		return true
	}
	unprefixed, ok := strings.CutPrefix(root, "/private")
	return ok && canonicalSystemPrefix(unprefixed) == root && descendant(unprefixed)
}

// excludedChildProjectPaths runs under registryMu.
func (s *Server) excludedChildProjectPaths(ctx context.Context, projectID, canonicalRoot string) ([]excludedBoundary, error) {
	rootInfo, err := os.Stat(canonicalRoot)
	if err != nil {
		return nil, err
	}
	projects, err := s.cfg.Store.ListProjects(ctx)
	if err != nil {
		return nil, err
	}
	var excluded []excludedBoundary
	for _, other := range projects {
		if other.ID == projectID {
			continue
		}
		for _, alias := range other.Aliases {
			path, info, ok := resolveBoundaryPath(alias)
			if !ok {
				continue
			}
			if info == nil {
				if isLexicalChildBoundary(canonicalRoot, path) && !slices.ContainsFunc(excluded, func(b excludedBoundary) bool {
					return b.path == path
				}) {
					excluded = append(excluded, excludedBoundary{path: path})
				}
				continue
			}
			descInfo, ok := isDescendantDir(rootInfo, path)
			if !ok {
				continue
			}
			i := slices.IndexFunc(excluded, func(b excludedBoundary) bool {
				if b.info == nil {
					return b.path == path
				}
				return os.SameFile(b.info, descInfo)
			})
			if i < 0 {
				excluded = append(excluded, excludedBoundary{path: path, info: descInfo})
			} else {
				b := &excluded[i]
				b.info = descInfo
				if len(path) < len(b.path) || len(path) == len(b.path) && path < b.path {
					b.path = path
				}
			}
		}
	}
	return excluded, nil
}

func sameExcludedBoundary(x, y excludedBoundary) bool {
	if x.info != nil && y.info != nil {
		return os.SameFile(x.info, y.info)
	}
	return x.info == nil && y.info == nil && x.path == y.path
}

func sameExcludedBoundaries(a, b []excludedBoundary) bool {
	if len(a) != len(b) {
		return false
	}
	for _, boundary := range a {
		if !slices.ContainsFunc(b, func(other excludedBoundary) bool { return sameExcludedBoundary(boundary, other) }) {
			return false
		}
	}
	return true
}

func (s *Server) syncProjectFiles(w http.ResponseWriter, r *http.Request) {
	s.registryMu.Lock()
	project, syncer, ok := s.projectFileAccess(w, r)
	startGen := s.projectBindingGen(project.ID)
	s.registryMu.Unlock()
	if !ok {
		return
	}
	var body struct {
		RootID string `json:"root_id"`
		Path   string `json:"path"`
	}
	if r.Body != nil && r.Body != http.NoBody && r.ContentLength != 0 && !decodeJSON(w, r, 16<<10, &body) {
		return
	}
	body.Path, body.RootID = strings.TrimSpace(body.Path), strings.TrimSpace(body.RootID)
	var path, rootID string
	var err error
	if body.Path == "" && body.RootID != "" {
		for _, alias := range project.Aliases {
			candidate, ok := resolveAuthorizedRepoPath(strings.TrimSpace(alias), project.Aliases)
			if !ok {
				continue
			}
			rootID, err = lookupProjectFileRoot(r.Context(), syncer, project.DatasetID, candidate)
			if err != nil {
				writeEngineError(w, err)
				return
			}
			if body.RootID == rootID || body.RootID == projectFileRootID(project.DatasetID, candidate) {
				path = candidate
				break
			}
		}
		if path == "" {
			writeError(w, 404, "not_found", "registered file root not found")
			return
		}
	} else {
		path, ok = resolveAuthorizedRepoPath(body.Path, project.Aliases)
		if !ok {
			writeError(w, 403, "forbidden", "path must match a registered local project directory")
			return
		}
		rootID, err = lookupProjectFileRoot(r.Context(), syncer, project.DatasetID, path)
		if err != nil {
			writeEngineError(w, err)
			return
		}
		if body.RootID != "" && body.RootID != rootID && body.RootID != projectFileRootID(project.DatasetID, path) {
			writeError(w, 400, "invalid_argument", "root_id does not match path")
			return
		}
	}
	if err := s.registryMu.LockContext(r.Context()); err != nil {
		writeEngineError(w, err)
		return
	}
	if s.projectBindingGen(project.ID) != startGen {
		s.registryMu.Unlock()
		writeEngineError(w, engine.ErrConflict)
		return
	}
	startExcluded, err := s.excludedChildProjectPaths(r.Context(), project.ID, path)
	s.registryMu.Unlock()
	if err != nil {
		writeEngineError(w, err)
		return
	}
	excludedPaths := make([]string, 0, len(startExcluded))
	for _, b := range startExcluded {
		excludedPaths = append(excludedPaths, b.path)
	}
	slices.Sort(excludedPaths)
	key := [2]string{project.DatasetID, rootID}
	if !s.startProjectFileSync(key) {
		writeError(w, 409, "file_sync_already_active", "file sync already active")
		return
	}

	type outcome struct {
		result engine.FileSyncResult
		err    error
	}
	ctx := r.Context()
	done := make(chan outcome, 1)
	go func() {
		var out outcome
		defer func() {
			s.finishProjectFileSync(key)
			done <- out
		}()
		lifetime, settle := context.WithCancel(context.WithoutCancel(ctx))
		defer settle()
		scanCtx, cancel := context.WithTimeout(lifetime, 30*time.Second)
		defer cancel()
		out.result, out.err = syncer.SyncFiles(scanCtx, engine.FileSyncRequest{
			Scope: engine.Scope{DatasetID: project.DatasetID}, RootID: rootID, CanonicalPath: path,
			BindingVersion: int64(project.DesiredRevision), ExcludedPaths: excludedPaths,
			VerifyBinding: func(ctx context.Context) error {
				return s.verifyProjectFileBinding(ctx, lifetime, project, path, startGen, startExcluded)
			},
		})
		cancel()
		settle()
		if out.result.OK {
			catalogCtx, cancelCatalog := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancelCatalog()
			s.refreshFileCatalog(catalogCtx, project.DatasetID)
		}
	}()
	select {
	case out := <-done:
		var conflict *engine.EngineError
		switch {
		case out.err == nil:
			writeJSON(w, 200, out.result)
		case errors.As(out.err, &conflict) && conflict.Code == "file_sync_already_active":
			writeError(w, 409, conflict.Code, conflict.Message)
		default:
			writeEngineError(w, out.err)
		}
	case <-ctx.Done():
		writeEngineError(w, ctx.Err())
	}
}

func (s *Server) verifyProjectFileBinding(ctx, lifetime context.Context, project domain.Project, path string, startGen uint64, startExcluded []excludedBoundary) error {
	if err := s.registryMu.LockContext(ctx); err != nil {
		return err
	}
	authorized := false
	defer func() {
		if !authorized {
			s.registryMu.Unlock()
		}
	}()
	readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	current, err := s.cfg.Store.GetProject(readCtx, project.ID)
	if err != nil {
		return err
	}
	if s.projectBindingGen(project.ID) != startGen || current.DatasetID != project.DatasetID || current.DesiredRevision != project.DesiredRevision {
		return engine.ErrConflict
	}
	currentExcluded, err := s.excludedChildProjectPaths(readCtx, project.ID, path)
	if err != nil {
		return err
	}
	if !sameExcludedBoundaries(currentExcluded, startExcluded) {
		return engine.ErrConflict
	}
	for _, alias := range current.Aliases {
		if candidate, ok := resolveAuthorizedRepoPath(strings.TrimSpace(alias), current.Aliases); ok && candidate == path {
			// The native engine ends this context after the publish transaction.
			// Other implementations release it no later than SyncFiles returning.
			authorized = true
			release := sync.OnceFunc(s.registryMu.Unlock)
			stop := context.AfterFunc(ctx, release)
			context.AfterFunc(lifetime, func() {
				stop()
				release()
			})
			return nil
		}
	}
	return engine.ErrConflict
}

func (s *Server) startProjectFileSync(key [2]string) bool {
	s.fileSyncMu.Lock()
	defer s.fileSyncMu.Unlock()
	if _, active := s.fileSyncActive[key]; active {
		return false
	}
	if s.fileSyncActive == nil {
		s.fileSyncActive = make(map[[2]string]struct{})
	}
	s.fileSyncActive[key] = struct{}{}
	return true
}

func (s *Server) finishProjectFileSync(key [2]string) {
	s.fileSyncMu.Lock()
	delete(s.fileSyncActive, key)
	s.fileSyncMu.Unlock()
}

func (s *Server) refreshFileCatalog(ctx context.Context, ds string) {
	if _, err := s.SyncDatasetCatalog(ctx, ds); err != nil {
		log.Printf("project files catalog refresh: %s", sanitizeError(err))
	}
}

func (s *Server) listProjectFiles(w http.ResponseWriter, r *http.Request) {
	project, syncer, ok := s.projectFileAccess(w, r)
	if !ok {
		return
	}
	query := r.URL.Query()
	items, err := syncer.ListFiles(r.Context(), engine.FileListRequest{
		Scope: engine.Scope{DatasetID: project.DatasetID}, RootID: query.Get("root_id"),
		Limit: parseLimit(query.Get("limit"), 50, 200), Cursor: query.Get("cursor"),
	})
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, 200, items)
}

func (s *Server) extractProjectFile(w http.ResponseWriter, r *http.Request) {
	project, _, ok := s.projectFileAccess(w, r)
	if !ok {
		return
	}
	var body struct {
		ExpectedContentHash string `json:"expected_content_hash"`
	}
	if r.Body != nil && r.Body != http.NoBody && r.ContentLength != 0 && !decodeJSON(w, r, 16<<10, &body) {
		return
	}
	if strings.TrimSpace(body.ExpectedContentHash) == "" {
		writeError(w, 400, "invalid_argument", "expected_content_hash is required")
		return
	}
	ctx := r.Context()
	docID := r.PathValue("doc_id")
	scope := engine.Scope{DatasetID: project.DatasetID}
	item, err := s.cfg.Engine.GetItem(ctx, scope, docID)
	if errors.Is(err, engine.ErrDatasetNotProvisioned) {
		err = engine.ErrNotFound
	}
	if err != nil {
		writeEngineError(w, err)
		return
	}
	kind, _ := item.Metadata["native_kind"].(string)
	if kind != "file" {
		writeError(w, 404, "not_found", "synced file not found")
		return
	}
	if item.ContentHash != body.ExpectedContentHash {
		writeError(w, 409, "content_hash_mismatch", "file content changed since last read")
		return
	}
	digest, err := s.expectedActiveModelDigest(ctx)
	if err != nil || digest == "" {
		writeError(w, 503, "generation_not_configured", "active generation model is unavailable")
		return
	}
	if rootID, _ := item.Metadata["root_id"].(string); rootID != "" {
		// Reserve this root while extracting and re-read the hash under the
		// reservation. A management sync cannot swap the model input meanwhile.
		key := [2]string{scope.DatasetID, rootID}
		if !s.startProjectFileSync(key) {
			writeError(w, 409, "file_sync_already_active", "file sync already active")
			return
		}
		defer s.finishProjectFileSync(key)
		current, err := s.cfg.Engine.GetItem(ctx, scope, docID)
		if err != nil {
			writeEngineError(w, err)
			return
		}
		if current.ContentHash != body.ExpectedContentHash {
			writeError(w, 409, "content_hash_mismatch", "file content changed since last read")
			return
		}
	}
	res, err := s.cfg.Engine.Extract(ctx, engine.ExtractRequest{
		Scope: scope, DocIDs: []string{docID}, Mode: engine.ExtractModeDocuments,
		ExpectedModelDigest: digest, OutputLanguage: s.cfg.OutputLanguage,
	})
	if err != nil {
		var detail *engine.EngineError
		if errors.As(err, &detail) && detail.Code == "content_hash_mismatch" {
			writeError(w, 409, detail.Code, detail.Message)
		} else {
			writeEngineError(w, err)
		}
		return
	}
	if s.inbox != nil {
		s.inbox.markConflictReviewDirty(project.DatasetID)
		s.inbox.Notify()
	}
	s.refreshFileCatalog(ctx, project.DatasetID)
	writeJSON(w, 200, map[string]any{
		"ok": true, "project_id": project.ID, "dataset_id": project.DatasetID, "document_id": docID,
		"touched_doc_ids": res.TouchedDocIDs, "pipeline_run_id": res.PipelineRunID, "model_digest": res.ModelDigest,
	})
}
