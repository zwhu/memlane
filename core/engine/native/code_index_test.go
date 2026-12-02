package native

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/zwhu/memlane/core/engine"
)

func TestEnsureCodeDataset(t *testing.T) {
	e := openTest(t, nil)
	ctx := t.Context()
	_, err := e.EnsureDataset(ctx, "  ")
	expectError(t, err, engine.ErrInvalidArgument)
	named, err := e.EnsureDataset(ctx, " repo-code ")
	must(t, err)
	if named.Name != "repo-code" || named.CreatedAt == "" || named.ID == named.Name {
		t.Fatal(named)
	}
	const canonical = "aabbccdd-aaaa-4bbb-8ccc-ddeeff001122"
	spellings := []string{" {" + strings.ToUpper(canonical) + "} ", strings.ToUpper(canonical), canonical}
	for _, spelling := range spellings {
		got, err := e.EnsureDataset(ctx, spelling)
		must(t, err)
		if got.ID != canonical || got.Name != canonical || got.CreatedAt == "" {
			t.Fatal(got)
		}
	}
	for _, spelling := range []string{"repo-code", named.ID} {
		got, err := e.EnsureDataset(ctx, spelling)
		must(t, err)
		if got != named {
			t.Fatalf("EnsureDataset(%q) = %+v, want %+v", spelling, got, named)
		}
	}
	malformed := "[" + canonical + "]"
	other, err := e.EnsureDataset(ctx, malformed)
	must(t, err)
	if other.ID == canonical || other.Name != malformed {
		t.Fatal(other)
	}
	var kind string
	must(t, e.store.Reader().QueryRowContext(ctx, "SELECT kind FROM datasets WHERE id=?", named.ID).Scan(&kind))
	if kind != "code" {
		t.Fatalf("dataset kind = %q", kind)
	}
}

func runCodeIndex(t *testing.T, e *Engine, req engine.CodeIndexRequest, count int) engine.CodeIndexResult {
	t.Helper()
	out, err := e.IndexCode(t.Context(), req)
	must(t, err)
	if !out.OK || out.Status != "completed" || out.PipelineRunID == "" || out.DatasetID != req.DatasetID || out.ItemsProcessed != count {
		t.Fatalf("IndexCode = %+v, want %d processed", out, count)
	}
	return out
}

func TestCodeIndexIncrementalLifecycle(t *testing.T) {
	e := openTest(t, nil)
	ctx := t.Context()
	req := engine.CodeIndexRequest{DatasetID: "code", RepoPath: t.TempDir()}
	scope := engine.Scope{DatasetID: req.DatasetID}
	find := func(query string) engine.SearchResult {
		return search(t, e, engine.SearchModeCode, query, []engine.Scope{scope}, engine.SearchFilters{})
	}
	writeScannedFile(t, req.RepoPath, "first.go", "package example\nfunc OldBeacon() {}")
	first := runCodeIndex(t, e, req, 1)
	initial := find("OldBeacon")
	if len(initial.Hits) != 1 {
		t.Fatal(initial)
	}
	id := initial.Hits[0].DocumentID
	chunkIDs := rawFTSIDs(t, e, "OldBeacon")
	if len(chunkIDs) != 1 {
		t.Fatal(chunkIDs)
	}
	var generation, mtime int64
	var date string
	must(t, e.store.Reader().QueryRowContext(ctx, "SELECT last_seen_gen,source_mtime_ns,effective_date FROM documents WHERE id=?", id).
		Scan(&generation, &mtime, &date))
	if generation != 1 || mtime == 0 || date == "" {
		t.Fatalf("initial generation=%d mtime=%d date=%s", generation, mtime, date)
	}

	newTime := time.Unix(1700000000, 0).UTC()
	filePath := filepath.Join(req.RepoPath, "first.go")
	must(t, os.Chtimes(filePath, newTime, newTime))
	runCodeIndex(t, e, req, 1)
	must(t, e.store.Reader().QueryRowContext(ctx, "SELECT last_seen_gen,source_mtime_ns,effective_date FROM documents WHERE id=?", id).
		Scan(&generation, &mtime, &date))
	if generation != 2 || mtime != newTime.UnixNano() || date != newTime.Format(time.DateOnly) || !slices.Equal(chunkIDs, rawFTSIDs(t, e, "OldBeacon")) {
		t.Fatalf("unchanged source churned: generation=%d mtime=%d date=%s", generation, mtime, date)
	}
	catalog, err := e.SnapshotCatalog(ctx, []engine.CatalogDatasetTarget{{DatasetID: req.DatasetID}}, engine.CatalogSnapshotOptions{})
	must(t, err)
	doc := catalog.Datasets[0].Docs[0]
	if doc.EffectiveDate != date || doc.EffectiveDateSource != "file_mtime" || doc.SourceUpdatedAt == "" {
		t.Fatal(doc)
	}

	execSQL(t, e, "UPDATE documents SET extract_state='extracted' WHERE id=?", id)
	writeScannedFile(t, req.RepoPath, "first.go", "package example\nfunc UpdatedMarker() {}")
	runCodeIndex(t, e, req, 1)
	newChunkIDs := rawFTSIDs(t, e, "UpdatedMarker")
	if len(find("OldBeacon").Hits) != 0 || len(rawFTSIDs(t, e, "OldBeacon")) != 0 || len(newChunkIDs) != 1 || slices.Equal(chunkIDs, newChunkIDs) {
		t.Fatal("modified code left stale chunks or did not index the new symbol")
	}
	modified := find("UpdatedMarker")
	if len(modified.Hits) != 1 || modified.Hits[0].DocumentID != id {
		t.Fatal(modified)
	}
	var extraction string
	must(t, e.store.Reader().QueryRowContext(ctx, "SELECT extract_state FROM documents WHERE id=?", id).Scan(&extraction))
	if extraction != "stale" {
		t.Fatalf("modified document extraction = %q", extraction)
	}

	renamedPath := filepath.Join(req.RepoPath, "second.go")
	must(t, os.Rename(filePath, renamedPath))
	runCodeIndex(t, e, req, 1)
	renamed := find("UpdatedMarker")
	if len(renamed.Hits) != 1 || renamed.Hits[0].DocumentID != id || renamed.Hits[0].Title != "second.go" ||
		renamed.Hits[0].Metadata["source_path"] != "second.go" ||
		len(renamed.GraphContext.CodeFacts) != 1 || renamed.GraphContext.CodeFacts[0].File != "second.go" {
		t.Fatal(renamed)
	}
	var heading string
	must(t, e.store.Reader().QueryRowContext(ctx, "SELECT heading_path FROM chunks WHERE document_id=?", id).Scan(&heading))
	if heading != "second.go > UpdatedMarker" {
		t.Fatal(heading)
	}

	must(t, os.Remove(renamedPath))
	runCodeIndex(t, e, req, 0)
	var state, revoked string
	must(t, e.store.Reader().QueryRowContext(ctx, "SELECT lifecycle_state,index_revoked_at FROM documents WHERE id=?", id).Scan(&state, &revoked))
	if state != "deleted" || revoked == "" || len(rawFTSIDs(t, e, "UpdatedMarker")) != 0 || len(find("UpdatedMarker").Hits) != 0 {
		t.Fatalf("deleted code: state=%q revoked=%q", state, revoked)
	}
	files, err := e.ListFiles(ctx, engine.FileListRequest{Scope: scope})
	must(t, err)
	if files.LatestScan != nil || len(files.Items) != 0 {
		t.Fatal(files)
	}

	fileReq := fileScanRequest(t)
	fileReq.Scope = scope
	fileScan := runFileScan(t, e, fileReq, FileScanCompleted)
	runs, err := e.ListPipelineRuns(ctx, engine.PipelineRunsQuery{DatasetID: scope.DatasetID})
	must(t, err)
	if len(runs) != 6 {
		t.Fatal(runs)
	}
	byID := make(map[string]engine.PipelineRun)
	for _, run := range runs {
		byID[run.PipelineRunID] = run
	}
	for id, kind := range map[string]string{first.PipelineRunID: "code_index", fileScan.ScanID: "file_sync"} {
		run := byID[id]
		if run.Kind != kind || run.PipelineName != kind || run.Status != "completed" {
			t.Fatal(run)
		}
	}
	activity, err := e.ProjectCodeActivity(ctx, scope.DatasetID)
	must(t, err)
	if activity.RunID == fileScan.ScanID || activity.Status != "completed" {
		t.Fatal(activity)
	}
}

func TestCodeIndexSymbolsAndLegacyRanking(t *testing.T) {
	e := openTest(t, nil)
	req := engine.CodeIndexRequest{DatasetID: "code", RepoPath: t.TempDir()}
	scopes := []engine.Scope{{DatasetID: req.DatasetID}}
	cases := []struct{ path, declaration, name, kind string }{
		{"src/one.go", "func (r *Reader) DecodePackets() {}", "DecodePackets", "method"},
		{"src/two.ts", "export const normalizeURL = (input: string): string => input", "normalizeURL", "function"},
		{"src/three.py", "async def fetch_customer(): pass", "fetch_customer", "def"},
		{"src/four.rs", "pub(crate) async fn process_queue() {}", "process_queue", "fn"},
		{"src/five.sql", "CREATE OR REPLACE VIEW app.active_accounts AS SELECT 1", "active_accounts", "view"},
		{"src/Employee.java", "public static int salaryGrade() { return 0; }", "salaryGrade", "method"},
		{"src/registry.cc", "int Registry::countEntries()\n{ return 0; }", "countEntries", "function"},
	}
	for _, tc := range cases {
		writeScannedFile(t, req.RepoPath, tc.path, "\n"+tc.declaration)
	}
	runCodeIndex(t, e, req, len(cases))
	fileReq := fileScanRequest(t)
	fileReq.Scope = scopes[0]
	writeScannedFile(t, fileReq.CanonicalPath, "legacy.go", "func DecodePackets() {}")
	runFileScan(t, e, fileReq, FileScanCompleted)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := search(t, e, engine.SearchModeCode, tc.name, scopes, engine.SearchFilters{})
			if len(out.Hits) == 0 || out.Hits[0].Metadata["native_kind"] != "code" || out.Hits[0].Metadata["kind"] != "code" ||
				out.GraphContext == nil || out.GraphContext.DegradedToChunks || len(out.GraphContext.CodeFacts) == 0 {
				t.Fatalf("search = %+v", out)
			}
			fact := out.GraphContext.CodeFacts[0]
			if fact.DatasetID != req.DatasetID || fact.Name != tc.name || fact.Kind != tc.kind || fact.File != tc.path || fact.Line != 2 {
				t.Fatalf("fact = %+v", fact)
			}
			if tc.name == "DecodePackets" && (len(out.Hits) != 2 || out.Hits[1].Title != "legacy.go") {
				t.Fatalf("code/legacy precedence = %+v", out.Hits)
			}
		})
	}
	legacy := search(t, e, engine.SearchModeCode, "DecodePackets", scopes, engine.SearchFilters{Kind: "file"})
	if len(legacy.Hits) != 1 || legacy.Hits[0].Title != "legacy.go" || len(legacy.GraphContext.CodeFacts) != 0 {
		t.Fatal(legacy)
	}
}

func TestSplitCodeChunksTracksLines(t *testing.T) {
	body := "func StartHere() {}\n" + strings.Repeat("界", maxChunkRunes*2) + "\nfunc FinishHere() {}\n"
	symbols := extractCodeSymbols("go", body)
	chunks := splitCodeChunks("main.go", body, symbols)
	if len(chunks) < 3 {
		t.Fatalf("chunk count = %d", len(chunks))
	}
	if chunks[0].HeadingPath != "main.go > StartHere" || chunks[len(chunks)-1].HeadingPath != "main.go > FinishHere" {
		t.Fatalf("chunk boundaries: %d, first=%q, last=%q", len(chunks), chunks[0].HeadingPath, chunks[len(chunks)-1].HeadingPath)
	}
	for _, chunk := range chunks {
		if utf8.RuneCountInString(chunk.Text) > maxChunkRunes {
			t.Fatal("oversized chunk")
		}
	}
}

func TestCodeSearchScopeIsolation(t *testing.T) {
	e := openTest(t, nil)
	ctx := t.Context()
	project := engine.Scope{DatasetID: "project"}
	memory := ingestDoc(t, e, project.DatasetID, "SharedSignal project memory", nil)
	code, err := e.EnsureDataset(ctx, "dedicated-code")
	must(t, err)
	codeScope := engine.Scope{DatasetID: code.ID}
	root := t.TempDir()
	writeScannedFile(t, root, "signal.go", "func SharedSignal() {}")
	for _, scope := range []engine.Scope{project, codeScope} {
		runCodeIndex(t, e, engine.CodeIndexRequest{DatasetID: scope.DatasetID, RepoPath: root}, 1)
	}

	find := func(mode engine.SearchMode, scopes []engine.Scope, kind string) []engine.SearchHit {
		return search(t, e, mode, "SharedSignal", scopes, engine.SearchFilters{Kind: kind}).Hits
	}
	checkMemory := func(hits []engine.SearchHit) {
		t.Helper()
		if len(hits) != 1 || hits[0].DocumentID != memory.DocumentID {
			t.Fatal(hits)
		}
	}
	checkCode := func(hits []engine.SearchHit, ds string) {
		t.Helper()
		if len(hits) != 1 || hits[0].Metadata["kind"] != "code" || hits[0].DatasetID != ds {
			t.Fatal(hits)
		}
	}
	for _, mode := range []engine.SearchMode{engine.SearchModeChunks, engine.SearchModeHybrid, engine.SearchModeGraph} {
		checkMemory(find(mode, []engine.Scope{project}, ""))
		checkMemory(find(mode, []engine.Scope{project, codeScope}, ""))
		checkCode(find(mode, []engine.Scope{codeScope}, ""), codeScope.DatasetID)
		checkCode(find(mode, []engine.Scope{project}, " CoDe "), project.DatasetID)
	}
	checkCode(find(engine.SearchModeCode, []engine.Scope{project}, ""), project.DatasetID)
	checkCode(find(engine.SearchModeHybrid, []engine.Scope{project}, "qa, CODE"), project.DatasetID)
}

func TestCodeIndexRootConfinement(t *testing.T) {
	e := openTest(t, nil)
	ctx := t.Context()
	repo, outside := t.TempDir(), t.TempDir()
	writeScannedFile(t, outside, "private.go", "func PrivateSentinel() {}")
	writeScannedFile(t, repo, "public.go", "func PublicEntryPoint() {}")
	writeScannedFile(t, repo, ".vscode/secret.go", "func PrivateSentinel() {}")
	writeScannedFile(t, repo, "nested/.git", "gitdir: external")
	writeScannedFile(t, repo, "nested/secret.go", "func PrivateSentinel() {}")
	writeScannedFile(t, repo, "binary.go", "PrivateSentinel\x00")
	writeScannedFile(t, repo, "invalid.go", "PrivateSentinel\xff")
	must(t, os.Symlink(filepath.Join(outside, "private.go"), filepath.Join(repo, "linked.go")))
	must(t, os.Symlink(outside, filepath.Join(repo, "linked-dir")))
	link := filepath.Join(t.TempDir(), "linked-repo")
	must(t, os.Symlink(repo, link))
	sep := string(filepath.Separator)
	for _, denied := range []string{link, link + sep + ".", repo + sep + ".." + sep + filepath.Base(repo)} {
		_, err := e.IndexCode(ctx, engine.CodeIndexRequest{DatasetID: "ds", RepoPath: denied})
		expectError(t, err, engine.ErrPathDenied)
	}
	runCodeIndex(t, e, engine.CodeIndexRequest{DatasetID: "ds", RepoPath: repo}, 1)
	if hits := search(t, e, engine.SearchModeCode, "PrivateSentinel", []engine.Scope{{DatasetID: "ds"}}, engine.SearchFilters{}).Hits; len(hits) != 0 {
		t.Fatal(hits)
	}
}

func TestCodeSearchGraphSourcesStayIsolated(t *testing.T) {
	e := openTest(t, nil)
	scope := engine.Scope{DatasetID: "project"}
	memory := ingestDoc(t, e, scope.DatasetID, "Memory graph source", nil)
	root := t.TempDir()
	writeScannedFile(t, root, "worker.go", "func InternalWorker() {}")
	runCodeIndex(t, e, engine.CodeIndexRequest{DatasetID: scope.DatasetID, RepoPath: root}, 1)
	var code engine.IngestResult
	must(t, e.store.Reader().QueryRow("SELECT id,content_hash FROM documents WHERE kind='code'").Scan(&code.DocumentID, &code.ContentHash))
	addConflictEdge(t, e, scope.DatasetID, memory, "Worker", "Queue", "Memory-backed fact")
	addConflictEdge(t, e, scope.DatasetID, code, "Worker", "File", "Code-backed fact")
	write(t, e, func(tx *sql.Tx) error {
		if _, err := e.chunks.DeleteByDocumentTx(t.Context(), tx, scope.DatasetID, memory.DocumentID); err != nil {
			return err
		}
		return UpsertEntitiesAndEdgesTx(t.Context(), tx, scope.DatasetID, memory.DocumentID, memory.ContentHash,
			[]EntityInput{{Name: "Standalone", Type: "component"}}, nil)
	})
	for _, mode := range []engine.SearchMode{engine.SearchModeHybrid, engine.SearchModeGraph} {
		out := search(t, e, mode, "Worker Standalone", []engine.Scope{scope}, engine.SearchFilters{})
		facts := out.GraphContext.Facts
		if len(out.Hits) != 0 || len(facts) != 1 || facts[0].Text != "Memory-backed fact" ||
			!slices.ContainsFunc(out.GraphContext.Entities, func(entity engine.GraphSearchEntity) bool { return entity.Name == "Standalone" }) {
			t.Fatalf("mode %s: hits=%v graph=%+v", mode, out.Hits, out.GraphContext)
		}
	}
}

// Hold the publication transaction after the running receipt has committed.
type gatedCodeStore struct {
	Store
	entered chan struct{}
	release chan struct{}
	writes  int
}

func TestCodeIndexAbortsOnRootReplacement(t *testing.T) {
	e := openTest(t, nil)
	root := filepath.Join(t.TempDir(), "repo")
	writeScannedFile(t, root, "main.go", "func UnpublishedBeacon() {}")
	gate := &gatedCodeStore{Store: e.store, entered: make(chan struct{}), release: make(chan struct{})}
	e.store = gate
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := e.IndexCode(ctx, engine.CodeIndexRequest{DatasetID: "code", RepoPath: root})
		done <- err
	}()
	within(t, gate.entered)
	must(t, os.Rename(root, root+"-previous"))
	must(t, os.Mkdir(root, 0700))
	close(gate.release)
	expectError(t, within(t, done), engine.ErrPathDenied)
	activity, err := e.ProjectCodeActivity(ctx, "code")
	must(t, err)
	if activity.Active || activity.Status != "aborted_unbind" || len(rawFTSIDs(t, e, "UnpublishedBeacon")) != 0 {
		t.Fatal(activity)
	}
}

func TestCodeIndexCommitFailurePreservesFileSyncDocument(t *testing.T) {
	e := openTest(t, nil)
	fileReq := fileScanRequest(t)
	writeScannedFile(t, fileReq.CanonicalPath, "main.go", "func PreservedEntry() {}")
	runFileScan(t, e, fileReq, FileScanCompleted)
	ctx := t.Context()
	req := engine.CodeIndexRequest{DatasetID: fileReq.Scope.DatasetID, RepoPath: fileReq.CanonicalPath}
	failed, err := e.IndexCode(ctx, req)
	if err == nil || failed.OK || failed.Status != "errored" || failed.PipelineRunID == "" {
		t.Fatalf("colliding index = %+v, err=%v", failed, err)
	}
	activity, err := e.ProjectCodeActivity(ctx, req.DatasetID)
	must(t, err)
	if activity.Status != "partial_error" || activity.RunID != failed.PipelineRunID || activity.Active {
		t.Fatal(activity)
	}
	files := listScannedFiles(t, e, fileReq)
	if len(files) != 1 || files[0].SourcePath != "main.go" || len(rawFTSIDs(t, e, "PreservedEntry")) != 1 {
		t.Fatal(files)
	}
}

func (s *gatedCodeStore) WithWriteTx(ctx context.Context, fn func(*sql.Tx) error) error {
	s.writes++
	if s.writes == 2 {
		close(s.entered)
		select {
		case <-s.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return s.Store.WithWriteTx(ctx, fn)
}

func TestProjectCodeActivityAndExclusiveIndex(t *testing.T) {
	e := openTest(t, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err := e.ProjectCodeActivity(ctx, "missing")
	expectError(t, err, engine.ErrNotFound)
	rec, err := e.EnsureDataset(ctx, "repo-code")
	must(t, err)
	activity, err := e.ProjectCodeActivity(ctx, strings.ToUpper(rec.ID))
	must(t, err)
	if activity.CodeDatasetID != rec.ID || activity.Active || activity.Status != "" || activity.DatasetCreatedAt == "" {
		t.Fatal(activity)
	}

	gate := &gatedCodeStore{Store: e.store, entered: make(chan struct{}), release: make(chan struct{})}
	e.store = gate
	req := engine.CodeIndexRequest{DatasetID: rec.ID, RepoPath: t.TempDir()}
	writeScannedFile(t, req.RepoPath, "main.go", "package main\nfunc main() {}")
	type outcome struct {
		result engine.CodeIndexResult
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := e.IndexCode(ctx, req)
		done <- outcome{result, err}
	}()
	within(t, gate.entered)
	activity, err = e.ProjectCodeActivity(ctx, rec.ID)
	must(t, err)
	if !activity.Active || activity.Status != "running" || activity.RunID == "" || activity.LatestStartedAt == "" || activity.LatestEndedAt != "" {
		t.Fatal(activity)
	}
	conflict := req
	conflict.DatasetID = "{" + strings.ToUpper(req.DatasetID) + "}"
	_, err = e.IndexCode(ctx, conflict)
	expectError(t, err, engine.ErrConflict)
	assertEngineCode(t, err, "code_index_already_active")
	close(gate.release)
	finished := within(t, done)
	must(t, finished.err)
	activity, err = e.ProjectCodeActivity(ctx, rec.ID)
	must(t, err)
	if activity.Active || activity.Status != "completed" || activity.RunID != finished.result.PipelineRunID || activity.LatestCreatedAt == "" ||
		activity.LatestStartedAt == "" || activity.LatestEndedAt == "" {
		t.Fatal(activity)
	}

	cancel()
	cancelled, err := e.IndexCode(ctx, req)
	expectError(t, err, context.Canceled)
	activity, err = e.ProjectCodeActivity(t.Context(), rec.ID)
	must(t, err)
	if activity.Active || activity.Status != "cancelled" || activity.RunID != cancelled.PipelineRunID || activity.LatestEndedAt == "" {
		t.Fatal(activity)
	}
}
