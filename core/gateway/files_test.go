package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

type projectFilesStub struct {
	engine.MemoryEngine
	sync    func(context.Context, engine.FileSyncRequest) (engine.FileSyncResult, error)
	list    func(engine.FileListRequest) (engine.FileListResult, error)
	item    func(engine.Scope, string) (engine.Item, error)
	extract func(engine.ExtractRequest) (engine.ExtractResult, error)
}

func (e *projectFilesStub) SyncFiles(ctx context.Context, req engine.FileSyncRequest) (engine.FileSyncResult, error) {
	return e.sync(ctx, req)
}

func (e *projectFilesStub) ListFiles(_ context.Context, req engine.FileListRequest) (engine.FileListResult, error) {
	return e.list(req)
}

func (e *projectFilesStub) GetItem(_ context.Context, scope engine.Scope, id string) (engine.Item, error) {
	return e.item(scope, id)
}

func (e *projectFilesStub) Extract(_ context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
	return e.extract(req)
}

func fileRouteError(t *testing.T, w *httptest.ResponseRecorder, want string) {
	t.Helper()
	var body struct{ Error string }
	must(t, json.Unmarshal(w.Body.Bytes(), &body))
	if body.Error != want {
		t.Fatalf("got %s, want %s", w.Body, want)
	}
}

func awaitFileRoute[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case x := <-ch:
		return x
	case <-time.After(5 * time.Second):
		t.Fatal("file route did not settle")
		var zero T
		return zero
	}
}

func TestProjectFilesManagementAndCapability(t *testing.T) {
	s, _, _ := testServer(t, nil)
	for _, prefix := range []string{"/api", "/v1"} {
		for _, route := range []struct{ method, path string }{
			{"POST", "/projects/p/files/sync"},
			{"GET", "/projects/p/files"},
			{"POST", "/projects/p/files/doc/extract"},
		} {
			path := prefix + route.path
			fileRouteError(t, request(t, s, route.method, path, "", nil, 401), "unauthorized")
			fileRouteError(t, request(t, s, route.method, path, "", map[string]string{"X-Api-Key": testAgent}, 403), "management_required")
			fileRouteError(t, manage(t, s, route.method, path, "", 501), "unsupported_capability")
		}
	}
}

func TestProjectFilesSyncListAndRootAuthorization(t *testing.T) {
	stub := &projectFilesStub{MemoryEngine: newFakeEngine()}
	s, store, _ := testServer(t, func(c *Config) { c.Engine = stub })
	project, err := store.GetProject(t.Context(), "p")
	must(t, err)
	root, err := filepath.EvalSymlinks(project.Aliases[0])
	must(t, err)
	rootID := projectFileRootID(project.DatasetID, root)
	calls := make(chan engine.FileSyncRequest, 3)
	stub.sync = func(ctx context.Context, req engine.FileSyncRequest) (engine.FileSyncResult, error) {
		if err := req.VerifyBinding(ctx); err != nil {
			return engine.FileSyncResult{}, err
		}
		calls <- req
		return engine.FileSyncResult{OK: true, ScanID: "scan", DatasetID: req.Scope.DatasetID, RootID: req.RootID,
			Phase: "completed", Generation: 1, AddedCount: 2, EmbeddingEgress: "disabled"}, nil
	}
	stub.list = func(req engine.FileListRequest) (engine.FileListResult, error) {
		if req.Scope.DatasetID != "ds" || req.RootID != rootID || req.Limit != 1 {
			t.Errorf("unexpected list request: %+v", req)
		}
		out := engine.FileListResult{OK: true, Items: []engine.FileEntry{{DocumentID: "a", RootID: rootID}}, HasMore: true, NextCursor: "next"}
		if req.Cursor == "next" {
			out.Items[0].DocumentID, out.HasMore, out.NextCursor = "b", false, ""
		}
		return out, nil
	}
	endpoint := "/api/projects/p/files"
	syncPath := endpoint + "/sync"
	rootBody, err := json.Marshal(map[string]string{"root_id": rootID})
	must(t, err)
	for _, body := range []string{"", string(rootBody)} {
		rec := manage(t, s, "POST", syncPath, body, 200)
		var res engine.FileSyncResult
		must(t, json.Unmarshal(rec.Body.Bytes(), &res))
		req := awaitFileRoute(t, calls)
		if !res.OK || res.ScanID != "scan" || res.RootID != rootID || res.AddedCount != 2 || req.Scope.DatasetID != "ds" ||
			req.CanonicalPath != root || req.BindingVersion != int64(project.DesiredRevision) {
			t.Fatal(res, req.CanonicalPath)
		}
	}
	badPath, err := json.Marshal(map[string]string{"root_id": "different", "path": project.Aliases[0]})
	must(t, err)
	fileRouteError(t, manage(t, s, "POST", syncPath, string(badPath), 400), "invalid_argument")
	fileRouteError(t, manage(t, s, "POST", syncPath, `{"root_id":"unknown"}`, 404), "not_found")
	unregistered, err := json.Marshal(map[string]string{"path": t.TempDir()})
	must(t, err)
	fileRouteError(t, manage(t, s, "POST", syncPath, string(unregistered), 403), "forbidden")
	symlink := filepath.Join(t.TempDir(), "alias")
	must(t, os.Symlink(root, symlink))
	project.Aliases = append(project.Aliases, symlink)
	must(t, store.UpsertProject(t.Context(), project))
	symlinkBody, err := json.Marshal(map[string]string{"path": symlink})
	must(t, err)
	fileRouteError(t, manage(t, s, "POST", syncPath, string(symlinkBody), 403), "forbidden")
	for i, cursor := range []string{"", "&cursor=next"} {
		rec := manage(t, s, "GET", endpoint+"?limit=1&root_id="+rootID+cursor, "", 200)
		var page engine.FileListResult
		must(t, json.Unmarshal(rec.Body.Bytes(), &page))
		if !page.OK || len(page.Items) != 1 || page.Items[0].DocumentID != []string{"a", "b"}[i] ||
			page.HasMore != (i == 0) || page.NextCursor != []string{"next", ""}[i] {
			t.Fatal(page)
		}
	}
}

func TestProjectFilesDetachedGuardAndBinding(t *testing.T) {
	for _, remove := range []string{"alias", "restore_alias", "project"} {
		t.Run(remove, func(t *testing.T) {
			stub := &projectFilesStub{MemoryEngine: newFakeEngine()}
			s, store, _ := testServer(t, func(c *Config) { c.Engine = stub })
			started := make(chan engine.FileSyncRequest, 1)
			resume := make(chan struct{}, 1)
			verified := make(chan error, 1)
			defer close(resume)
			stub.sync = func(ctx context.Context, req engine.FileSyncRequest) (engine.FileSyncResult, error) {
				started <- req
				select {
				case <-resume:
				case <-ctx.Done():
					return engine.FileSyncResult{}, ctx.Err()
				}
				if err := ctx.Err(); err != nil {
					verified <- err
					return engine.FileSyncResult{}, err
				}
				err := req.VerifyBinding(ctx)
				verified <- err
				return engine.FileSyncResult{}, engine.ErrConflict
			}
			path := "/api/projects/p/files/sync"
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req := httptest.NewRequest("POST", path, nil).WithContext(ctx)
			req.Header.Set("X-Memlane-Management", testManagement)
			finished := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				w := httptest.NewRecorder()
				s.Handler().ServeHTTP(w, req)
				finished <- w
			}()
			scan := awaitFileRoute(t, started)
			cancel()
			awaitFileRoute(t, finished)
			fileRouteError(t, manage(t, s, "POST", path, "", 409), "file_sync_already_active")
			if remove != "project" {
				project, err := store.GetProject(t.Context(), "p")
				must(t, err)
				manage(t, s, "PATCH", "/api/projects/p", `{"aliases":[]}`, 200)
				if remove == "restore_alias" {
					body, err := json.Marshal(map[string][]string{"aliases": project.Aliases})
					must(t, err)
					manage(t, s, "PATCH", "/api/projects/p", string(body), 200)
				}
			} else {
				must(t, store.DeleteProject(t.Context(), "p"))
			}
			resume <- struct{}{}
			if err := awaitFileRoute(t, verified); err == nil || errors.Is(err, context.Canceled) ||
				remove == "restore_alias" && !errors.Is(err, engine.ErrConflict) {
				t.Fatalf("binding verification: %v", err)
			}
			deadline := time.Now().Add(5 * time.Second)
			for {
				s.fileSyncMu.Lock()
				_, held := s.fileSyncActive[[2]string{scan.Scope.DatasetID, scan.RootID}]
				s.fileSyncMu.Unlock()
				if !held {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("detached scan did not release guard")
				}
				time.Sleep(time.Millisecond)
			}
		})
	}
}

func TestProjectFilesExtract(t *testing.T) {
	stub := &projectFilesStub{MemoryEngine: newFakeEngine()}
	s, store, _ := testServer(t, func(c *Config) {
		c.Engine, c.OutputLanguage = stub, "zh-CN"
		c.ConflictReviewInterval, c.ConflictReviewIdleDelay = time.Hour, time.Hour
	})
	state, err := store.GetGenerationConfiguration(t.Context())
	must(t, err)
	s.freezeActiveDigest(state.ActiveProfileID, state.ActiveRevision, "file-digest")
	stub.item = func(scope engine.Scope, id string) (engine.Item, error) {
		if scope.DatasetID != "ds" {
			t.Errorf("wrong dataset: %+v", scope)
		}
		switch id {
		case "missing":
			return engine.Item{}, engine.ErrNotFound
		case "unprovisioned":
			return engine.Item{}, engine.ErrDatasetNotProvisioned
		case "other":
			return engine.Item{ContentHash: "hash", Metadata: map[string]any{"source_path": "x.md"}}, nil
		case "qa":
			return engine.Item{ContentHash: "hash", Metadata: map[string]any{"native_kind": "qa"}}, nil
		case "spoofed":
			return engine.Item{ContentHash: "hash", Metadata: map[string]any{"native_kind": "direct", "source_path": "x.md"}}, nil
		default:
			return engine.Item{ContentHash: "hash", Metadata: map[string]any{"native_kind": "file", "root_id": "root"}}, nil
		}
	}
	var calls []engine.ExtractRequest
	stub.extract = func(req engine.ExtractRequest) (engine.ExtractResult, error) {
		calls = append(calls, req)
		return engine.ExtractResult{TouchedDocIDs: []string{"doc"}, PipelineRunID: "run", ModelDigest: "file-digest"}, nil
	}
	for _, test := range []struct {
		id, body, code string
		status         int
	}{
		{"doc", "", "invalid_argument", 400},
		{"doc", `{}`, "invalid_argument", 400},
		{"doc", `{"expected_content_hash":"wrong"}`, "content_hash_mismatch", 409},
		{"other", `{"expected_content_hash":"hash"}`, "not_found", 404},
		{"qa", `{"expected_content_hash":"hash"}`, "not_found", 404},
		{"spoofed", `{"expected_content_hash":"hash"}`, "not_found", 404},
		{"missing", `{"expected_content_hash":"hash"}`, "not_found", 404},
		{"unprovisioned", `{"expected_content_hash":"hash"}`, "not_found", 404},
	} {
		fileRouteError(t, manage(t, s, "POST", "/api/projects/p/files/"+test.id+"/extract", test.body, test.status), test.code)
	}
	if len(calls) != 0 {
		t.Fatal(calls)
	}
	key := [2]string{"ds", "root"}
	if !s.startProjectFileSync(key) {
		t.Fatal("could not reserve root for sync")
	}
	fileRouteError(t, manage(t, s, "POST", "/api/projects/p/files/doc/extract", `{"expected_content_hash":"hash"}`, 409), "file_sync_already_active")
	s.finishProjectFileSync(key)
	original := stub.item
	var reads int
	stub.item = func(scope engine.Scope, id string) (engine.Item, error) {
		item, err := original(scope, id)
		reads++
		if reads == 2 {
			item.ContentHash = "new-hash"
		}
		return item, err
	}
	fileRouteError(t, manage(t, s, "POST", "/api/projects/p/files/doc/extract", `{"expected_content_hash":"hash"}`, 409), "content_hash_mismatch")
	if len(calls) != 0 {
		t.Fatal(calls)
	}
	stub.item = original
	w := manage(t, s, "POST", "/v1/projects/p/files/doc/extract", `{"expected_content_hash":"hash"}`, http.StatusOK)
	var body map[string]any
	must(t, json.Unmarshal(w.Body.Bytes(), &body))
	if body["ok"] != true || body["project_id"] != "p" || body["dataset_id"] != "ds" ||
		body["document_id"] != "doc" || body["pipeline_run_id"] != "run" || body["model_digest"] != "file-digest" ||
		len(calls) != 1 || calls[0].Scope.DatasetID != "ds" || !slices.Equal(calls[0].DocIDs, []string{"doc"}) ||
		calls[0].Mode != engine.ExtractModeDocuments || calls[0].ExpectedModelDigest != "file-digest" || calls[0].OutputLanguage != "zh-CN" {
		t.Fatal(body, calls)
	}
	manage(t, s, "POST", "/api/projects/p/files/doc/extract", `{"expected_content_hash":"hash"}`, http.StatusOK)
	s.inbox.mu.Lock()
	review := s.inbox.conflictReviews["ds"]
	dirty := review != nil && review.dirty && review.dirtyGen == 2
	s.inbox.mu.Unlock()
	if !dirty {
		t.Fatal("manual extraction did not mark conflict review dirty")
	}

	for _, test := range []struct {
		err    error
		status int
		code   string
	}{
		{engine.ErrNotFound, 404, "not_found"},
		{&engine.EngineError{StatusCode: 409, Code: "content_hash_mismatch", Message: "file content changed during extraction", Err: engine.ErrConflict}, 409, "content_hash_mismatch"},
	} {
		stub.extract = func(engine.ExtractRequest) (engine.ExtractResult, error) {
			return engine.ExtractResult{}, test.err
		}
		fileRouteError(t, manage(t, s, "POST", "/api/projects/p/files/doc/extract", `{"expected_content_hash":"hash"}`, test.status), test.code)
	}

}

func TestProjectFilesBindingHeldThroughPublish(t *testing.T) {
	stub := &projectFilesStub{MemoryEngine: newFakeEngine()}
	s, _, _ := testServer(t, func(c *Config) { c.Engine = stub })
	stub.sync = func(ctx context.Context, req engine.FileSyncRequest) (engine.FileSyncResult, error) {
		verifyCtx, published := context.WithCancel(ctx)
		defer published()
		if err := req.VerifyBinding(verifyCtx); err != nil {
			return engine.FileSyncResult{}, err
		}
		if s.registryMu.TryLock() {
			s.registryMu.Unlock()
			t.Error("registry lock released before publication")
		}
		published()
		deadline := time.Now().Add(2 * time.Second)
		for !s.registryMu.TryLock() {
			if time.Now().After(deadline) {
				t.Error("registry lock held after publication")
				return engine.FileSyncResult{}, engine.ErrConflict
			}
			time.Sleep(time.Millisecond)
		}
		s.registryMu.Unlock()
		return engine.FileSyncResult{OK: true, Phase: "completed"}, nil
	}
	manage(t, s, "POST", "/api/projects/p/files/sync", "", 200)
}

func TestProjectFilesBindingLockCancellation(t *testing.T) {
	stub := &projectFilesStub{MemoryEngine: newFakeEngine()}
	s, _, _ := testServer(t, func(c *Config) { c.Engine = stub })
	stub.sync = func(ctx context.Context, req engine.FileSyncRequest) (engine.FileSyncResult, error) {
		s.registryMu.Lock()
		defer s.registryMu.Unlock()
		verifyCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- req.VerifyBinding(verifyCtx) }()
		select {
		case err := <-done:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("verification error = %v", err)
			}
		case <-time.After(time.Second):
			t.Error("cancelled verifier is still waiting for registry lock")
		}
		return engine.FileSyncResult{OK: true, Phase: "cancelled"}, nil
	}
	manage(t, s, "POST", "/api/projects/p/files/sync", "", 200)
}

func TestProjectFilesBindingGenerationIsolated(t *testing.T) {
	stub := &projectFilesStub{MemoryEngine: newFakeEngine()}
	s, _, _ := testServer(t, func(c *Config) { c.Engine = stub })
	manage(t, s, "POST", "/api/projects", `{"id":"other","name":"Other"}`, 201)
	started := make(chan struct{})
	resume := make(chan struct{})
	defer close(resume)
	stub.sync = func(ctx context.Context, req engine.FileSyncRequest) (engine.FileSyncResult, error) {
		close(started)
		select {
		case <-resume:
		case <-ctx.Done():
			return engine.FileSyncResult{}, ctx.Err()
		}
		if err := req.VerifyBinding(ctx); err != nil {
			return engine.FileSyncResult{}, err
		}
		return engine.FileSyncResult{OK: true, Phase: "completed"}, nil
	}

	req := httptest.NewRequest("POST", "/api/projects/p/files/sync", nil).WithContext(t.Context())
	req.Header.Set("X-Memlane-Management", testManagement)
	finished := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		finished <- w
	}()
	awaitFileRoute(t, started)
	manage(t, s, "PUT", "/api/projects/other/name", `{"name":"Renamed"}`, 200)
	body, err := json.Marshal(map[string][]string{"aliases": {t.TempDir()}})
	must(t, err)
	manage(t, s, "PATCH", "/api/projects/other", string(body), 200)
	select {
	case resume <- struct{}{}:
	case <-t.Context().Done():
		t.Fatal(t.Context().Err())
	}
	w := awaitFileRoute(t, finished)
	var scan engine.FileSyncResult
	must(t, json.Unmarshal(w.Body.Bytes(), &scan))
	if w.Code != 200 || !scan.OK || scan.Phase != "completed" {
		t.Fatalf("sync response = %d %s", w.Code, w.Body)
	}
}

func TestProjectFilesExcludedChildBinding(t *testing.T) {
	stub := &projectFilesStub{MemoryEngine: newFakeEngine()}
	s, store, _ := testServer(t, func(c *Config) { c.Engine = stub })
	parent, err := store.GetProject(t.Context(), "p")
	must(t, err)
	child := filepath.Join(parent.Aliases[0], "apps", "child")
	late := filepath.Join(parent.Aliases[0], "apps", "late")
	for _, path := range []string{child, late} {
		must(t, os.MkdirAll(path, 0700))
	}
	canonicalChild, err := filepath.EvalSymlinks(child)
	must(t, err)
	alias := filepath.Join(t.TempDir(), "child-link")
	must(t, os.Symlink(child, alias))
	must(t, store.UpsertProject(t.Context(), domain.Project{ID: "child", Name: "Child", Aliases: []string{alias}}))
	checked := make(chan error, 1)
	stub.sync = func(ctx context.Context, req engine.FileSyncRequest) (engine.FileSyncResult, error) {
		if !slices.Equal(req.ExcludedPaths, []string{canonicalChild}) {
			t.Errorf("ExcludedPaths = %v", req.ExcludedPaths)
		}
		body, err := json.Marshal(map[string]any{"id": "late", "name": "Late", "aliases": []string{late}})
		if err != nil {
			return engine.FileSyncResult{}, err
		}
		add := httptest.NewRequest("POST", "/api/projects", bytes.NewReader(body)).WithContext(ctx)
		add.Header.Set("X-Memlane-Management", testManagement)
		add.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, add)
		if w.Code != http.StatusCreated {
			t.Errorf("register child = %d %s", w.Code, w.Body)
		}
		err = req.VerifyBinding(ctx)
		checked <- err
		return engine.FileSyncResult{}, err
	}
	manage(t, s, "POST", "/api/projects/p/files/sync", "", http.StatusConflict)
	if err := awaitFileRoute(t, checked); !errors.Is(err, engine.ErrConflict) {
		t.Fatal(err)
	}
}

func TestSearchRawSemanticIncludesAuthorizedQAInScoreOrder(t *testing.T) {
	s, store, fake := testServer(t, nil)
	now := time.Now()
	seedDoc(t, store, "ds", "raw", "raw_doc", "", now, -1)
	seedDoc(t, store, "ds", "rawqa:catalog-knowledge", "knowledge", "tips", now, -2)
	seedDoc(t, store, "common", "common", "common", "preference", now, -3)
	fake.hits = []engine.SearchHit{
		{DatasetID: "ds", DocumentID: "rawqa:answer", Score: 20, Metadata: map[string]any{"kind": "qa"}},
		{DatasetID: "private", DocumentID: "rawqa:private", Score: 19},
		{DatasetID: "ds", DocumentID: "rawqa:catalog-knowledge", Score: 18},
		{DatasetID: "common", DocumentID: "common", Score: 17},
		{DatasetID: "ds", DocumentID: "raw", Score: 16},
		{DatasetID: "ds", DocumentID: "rawqa:metadata-knowledge", Score: 15, Metadata: map[string]any{"kind": "knowledge"}},
		{DatasetID: "ds", DocumentID: "rawqa:", Score: 14},
	}
	for i := range 5 {
		fake.hits = append(fake.hits, engine.SearchHit{DatasetID: "ds", DocumentID: fmt.Sprintf("missing-%d", i), Score: float64(13 - i)})
	}
	seedDoc(t, store, "ds", "last", "raw_doc", "", now, -4)
	fake.hits = append(fake.hits, engine.SearchHit{DatasetID: "ds", DocumentID: "last", Score: 1})
	result := decodeResponse[struct {
		Hits []engine.SearchHit `json:"semantic_hits"`
	}](t,
		manage(t, s, "GET", "/api/search?q=answer&filter=raw&semantic=true", "", 200))
	var ids []string
	for _, hit := range result.Hits {
		ids = append(ids, hit.DocumentID)
	}
	if !slices.Equal(ids, []string{"rawqa:answer", "raw", "last"}) {
		t.Fatal(ids)
	}
}

func TestProjectFilesUnicodeChildBinding(t *testing.T) {
	stub := &projectFilesStub{MemoryEngine: newFakeEngine()}
	s, store, _ := testServer(t, func(c *Config) { c.Engine = stub })
	ctx := t.Context()
	parent, err := store.GetProject(ctx, "p")
	must(t, err)
	base := parent.Aliases[0]
	root := filepath.Join(base, "caf\u00e9")
	child := filepath.Join(root, "child")
	alias := filepath.Join(base, "cafe\u0301", "child")
	must(t, os.MkdirAll(child, 0o700))
	parent.Aliases = []string{root}
	must(t, store.UpsertProject(ctx, parent))
	project := domain.Project{ID: "child", Name: "Child", Aliases: []string{alias}}
	must(t, store.UpsertProject(ctx, project))
	if _, err := os.Stat(alias); os.IsNotExist(err) {
		boundaries, err := s.excludedChildProjectPaths(ctx, parent.ID, root)
		must(t, err)
		if len(boundaries) != 0 {
			t.Fatal(boundaries)
		}
		return
	} else {
		must(t, err)
	}
	stub.sync = func(ctx context.Context, req engine.FileSyncRequest) (engine.FileSyncResult, error) {
		if len(req.ExcludedPaths) != 1 {
			t.Fatalf("excluded paths = %v", req.ExcludedPaths)
		}
		project.Aliases = []string{child}
		must(t, store.UpsertProject(ctx, project))
		return engine.FileSyncResult{OK: true}, req.VerifyBinding(ctx)
	}
	manage(t, s, "POST", "/api/projects/p/files/sync", "", http.StatusOK)
}

func TestProjectFilesPreservesMissingChildBoundary(t *testing.T) {
	stub := &projectFilesStub{MemoryEngine: newFakeEngine()}
	s, store, _ := testServer(t, func(c *Config) { c.Engine = stub })
	ctx := t.Context()
	parent, err := store.GetProject(ctx, "p")
	must(t, err)
	root := parent.Aliases[0]
	child := filepath.Join(root, "nested")
	must(t, os.Mkdir(child, 0700))
	canonicalChild, err := filepath.EvalSymlinks(child)
	must(t, err)
	project := domain.Project{ID: "child", Name: "Child", Aliases: []string{child}}
	must(t, store.UpsertProject(ctx, project))
	must(t, os.Rename(child, filepath.Join(t.TempDir(), "moved")))
	replacement := filepath.Join(filepath.Dir(canonicalChild), "other-child")

	t.Run("missing path remains excluded", func(t *testing.T) {
		s.registryMu.Lock()
		boundaries, err := s.excludedChildProjectPaths(ctx, parent.ID, root)
		s.registryMu.Unlock()
		must(t, err)
		if len(boundaries) != 1 || boundaries[0].path != canonicalChild || boundaries[0].info != nil {
			t.Fatalf("missing child boundary = %+v", boundaries)
		}
	})
	t.Run("missing paths compare by path", func(t *testing.T) {
		initial := []excludedBoundary{{path: canonicalChild}}
		if !sameExcludedBoundaries(initial, []excludedBoundary{{path: canonicalChild}}) {
			t.Error("identical missing boundaries differ")
		}
		if sameExcludedBoundaries(initial, []excludedBoundary{{path: replacement}}) {
			t.Error("different missing boundaries compare equal")
		}
	})
	t.Run("binding changes while both paths are missing", func(t *testing.T) {
		checked := make(chan error, 1)
		stub.sync = func(ctx context.Context, req engine.FileSyncRequest) (engine.FileSyncResult, error) {
			project.Aliases = []string{replacement}
			if err := store.UpsertProject(ctx, project); err != nil {
				return engine.FileSyncResult{}, err
			}
			err := req.VerifyBinding(ctx)
			checked <- err
			return engine.FileSyncResult{OK: err == nil}, err
		}
		manage(t, s, "POST", "/api/projects/p/files/sync", "", http.StatusConflict)
		if err := awaitFileRoute(t, checked); !errors.Is(err, engine.ErrConflict) {
			t.Fatal(err)
		}
	})
}
