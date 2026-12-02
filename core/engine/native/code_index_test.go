package native

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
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
		for _, kind := range []string{"", " CoDe ", "qa, CODE"} {
			if hits := find(mode, []engine.Scope{codeScope}, kind); len(hits) != 0 {
				t.Fatalf("%s with kind %q in code scope: %v", mode, kind, hits)
			}
		}
		for _, kind := range []string{" CoDe ", "qa, CODE"} {
			if hits := find(mode, []engine.Scope{project}, kind); len(hits) != 0 {
				t.Fatalf("%s with kind %q in project scope: %v", mode, kind, hits)
			}
		}
	}
	checkCode(find(engine.SearchModeCode, []engine.Scope{project}, ""), project.DatasetID)
	checkCode(find(engine.SearchModeCode, []engine.Scope{codeScope}, ""), codeScope.DatasetID)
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
	writeScannedFile(t, root, "handler.go", "func InternalHandler() {}")
	runCodeIndex(t, e, engine.CodeIndexRequest{DatasetID: scope.DatasetID, RepoPath: root}, 1)
	var code engine.IngestResult
	must(t, e.store.Reader().QueryRow("SELECT id,content_hash FROM documents WHERE kind='code'").Scan(&code.DocumentID, &code.ContentHash))
	staticScope := engine.Scope{DatasetID: "static-code"}
	staticRoot := t.TempDir()
	writeScannedFile(t, staticRoot, "worker.go", "func InternalWorker() {}")
	runCodeIndex(t, e, engine.CodeIndexRequest{DatasetID: staticScope.DatasetID, RepoPath: staticRoot}, 1)
	addConflictEdge(t, e, scope.DatasetID, memory, "Worker", "Queue", "Memory-backed fact")
	addConflictEdge(t, e, scope.DatasetID, code, "Worker", "File", "Code-backed fact")
	write(t, e, func(tx *sql.Tx) error {
		if _, err := e.chunks.DeleteByDocumentTx(t.Context(), tx, scope.DatasetID, memory.DocumentID); err != nil {
			return err
		}
		if err := UpsertEntitiesAndEdgesTx(t.Context(), tx, scope.DatasetID, memory.DocumentID, memory.ContentHash,
			[]EntityInput{{Name: "Standalone", Type: "component"}}, nil); err != nil {
			return err
		}
		return UpsertEntitiesAndEdgesTx(t.Context(), tx, scope.DatasetID, code.DocumentID, code.ContentHash,
			[]EntityInput{{Name: "CodeOnlyOrphan", Type: "component"}}, nil)
	})
	for _, mode := range []engine.SearchMode{engine.SearchModeHybrid, engine.SearchModeGraph} {
		out := search(t, e, mode, "Worker Standalone", []engine.Scope{scope}, engine.SearchFilters{})
		facts := out.GraphContext.Facts
		entities := out.GraphContext.Entities
		if len(out.Hits) != 0 || len(facts) != 1 || facts[0].Text != "Memory-backed fact" || len(entities) != 2 ||
			!slices.ContainsFunc(entities, func(entity engine.GraphSearchEntity) bool { return entity.Name == "Standalone" }) ||
			!slices.ContainsFunc(entities, func(entity engine.GraphSearchEntity) bool { return entity.Name == "Worker" }) {
			t.Fatalf("mode %s: hits=%v graph=%+v", mode, out.Hits, out.GraphContext)
		}
		for _, tc := range []struct {
			scope   engine.Scope
			queries []string
		}{
			{scope, []string{"File", "InternalHandler", "handler.go", "CodeOnlyOrphan"}},
			{staticScope, []string{"InternalWorker", "worker.go"}},
		} {
			for _, query := range tc.queries {
				out := search(t, e, mode, query, []engine.Scope{tc.scope}, engine.SearchFilters{})
				if len(out.GraphContext.Entities) != 0 || len(out.GraphContext.Facts) != 0 {
					t.Fatalf("mode %s for %q: %+v", mode, query, out.GraphContext)
				}
			}
		}
	}
}

func TestGraphDocumentEntityProvenance(t *testing.T) {
	e := openTest(t, nil)
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "project"}
	first := ingestDoc(t, e, scope.DatasetID, "First graph source", nil)
	second := ingestDoc(t, e, scope.DatasetID, "Second graph source", nil)
	legacy := ingestDoc(t, e, scope.DatasetID, "Invalid legacy metadata", nil)
	execSQL(t, e, "UPDATE documents SET metadata_json='invalid json' WHERE id=?", legacy.DocumentID)
	execSQL(t, e, "UPDATE documents SET metadata_json=? WHERE id=?", `{"node_set":["team"],"session_id":"session"}`, first.DocumentID)
	add := func(doc engine.IngestResult, names ...string) {
		t.Helper()
		var entities []EntityInput
		for _, name := range names {
			entities = append(entities, EntityInput{Name: name, Type: "component"})
		}
		write(t, e, func(tx *sql.Tx) error {
			return UpsertEntitiesAndEdgesTx(ctx, tx, scope.DatasetID, doc.DocumentID, doc.ContentHash, entities, nil)
		})
	}
	add(first, "SharedEntity")
	add(first, "SharedEntity", "FirstEntity")
	add(second, "SharedEntity", "SecondEntity")
	var count int
	var metadataHash, nodeSet, sessionID string
	readMetadata := func() {
		t.Helper()
		must(t, e.store.Reader().QueryRowContext(ctx, `SELECT coalesce(json_array_length(metadata_json,'$.graph_entity_ids'),0),
			coalesce(json_extract(metadata_json,'$.graph_entity_hash'),''),json_extract(metadata_json,'$.node_set[0]'),
			json_extract(metadata_json,'$.session_id') FROM documents WHERE id=?`, first.DocumentID).
			Scan(&count, &metadataHash, &nodeSet, &sessionID))
	}
	readMetadata()
	if count != 2 || metadataHash != first.ContentHash || nodeSet != "team" || sessionID != "session" {
		t.Fatalf("merged provenance = %d %q %q %q", count, metadataHash, nodeSet, sessionID)
	}
	must(t, e.DeleteItem(ctx, scope, first.DocumentID))
	readMetadata()
	if count != 0 || metadataHash != "" || nodeSet != "team" || sessionID != "session" {
		t.Fatalf("revoked provenance = %d %q %q %q", count, metadataHash, nodeSet, sessionID)
	}
	graph, err := e.Graph(ctx, engine.GraphRequest{Scope: scope})
	must(t, err)
	if len(graph.Nodes) != 2 ||
		!slices.ContainsFunc(graph.Nodes, func(n engine.GraphNode) bool { return n.Label == "SharedEntity" }) ||
		!slices.ContainsFunc(graph.Nodes, func(n engine.GraphNode) bool { return n.Label == "SecondEntity" }) {
		t.Fatalf("graph after first deletion = %+v", graph)
	}
	must(t, e.DeleteItem(ctx, scope, second.DocumentID))
	graph, err = e.Graph(ctx, engine.GraphRequest{Scope: scope})
	must(t, err)
	if len(graph.Nodes) != 0 || len(graph.Edges) != 0 {
		t.Fatalf("graph after both deletions = %+v", graph)
	}
}

func TestCodeIndexRevokesExcludedFilesOnPartialError(t *testing.T) {
	e := openTest(t, nil)
	ctx := t.Context()
	req := engine.CodeIndexRequest{DatasetID: "code", RepoPath: t.TempDir()}
	writeScannedFile(t, req.RepoPath, "parent.go", "func ParentAnchor() {}")
	writeScannedFile(t, req.RepoPath, "child/secret.go", "func ChildSecretToken() {}")
	runCodeIndex(t, e, req, 2)
	var childID string
	must(t, e.store.Reader().QueryRowContext(ctx, "SELECT id FROM documents WHERE source_path='child/secret.go'").Scan(&childID))
	if ids := rawFTSIDs(t, e, "ChildSecretToken"); len(ids) != 1 {
		t.Fatal(ids)
	}
	req.ExcludePaths = []string{filepath.Join(req.RepoPath, "child")}
	// Exhaust the file budget after the parent source and the excluded directory.
	budgetDir := filepath.Join(req.RepoPath, "zz-budget")
	must(t, os.Mkdir(budgetDir, 0700))
	empty := filepath.Join(budgetDir, "0.bin")
	must(t, os.WriteFile(empty, nil, 0600))
	for i := 1; i < DefaultFileSyncMaxFiles; i++ {
		must(t, os.Link(empty, filepath.Join(budgetDir, fmt.Sprintf("%d.bin", i))))
	}

	out, err := e.IndexCode(ctx, req)
	must(t, err)
	if out.OK || out.Status != "errored" || out.ItemsProcessed != 1 || out.PipelineRunID == "" {
		t.Fatalf("partial index = %+v", out)
	}
	var phase string
	var scanned, deleted, skipped int
	must(t, e.store.Reader().QueryRowContext(ctx, `SELECT phase,scanned_count,deleted_count,skipped_count FROM file_scan_runs WHERE scan_id=?`, out.PipelineRunID).
		Scan(&phase, &scanned, &deleted, &skipped))
	if phase != string(FileScanPartialError) || scanned != 1 || deleted != 1 || skipped != DefaultFileSyncMaxFiles {
		t.Fatalf("scan receipt = %s scanned=%d deleted=%d skipped=%d", phase, scanned, deleted, skipped)
	}
	var state, revoked string
	var chunks, sources int
	must(t, e.store.Reader().QueryRowContext(ctx, `SELECT lifecycle_state,index_revoked_at,
		(SELECT count(*) FROM chunks WHERE document_id=documents.id),
		(SELECT count(*) FROM edge_sources WHERE document_id=documents.id)
		FROM documents WHERE id=?`, childID).Scan(&state, &revoked, &chunks, &sources))
	if state != "deleted" || revoked == "" || chunks != 0 || sources != 0 || len(rawFTSIDs(t, e, "ChildSecretToken")) != 0 {
		t.Fatalf("child after exclusion: state=%q revoked=%q chunks=%d sources=%d", state, revoked, chunks, sources)
	}
	graph, err := e.Graph(ctx, engine.GraphRequest{Scope: engine.Scope{DatasetID: req.DatasetID}})
	must(t, err)
	if len(graph.Edges) != 2 || slices.ContainsFunc(graph.Nodes, func(n engine.GraphNode) bool {
		return n.Label == "ChildSecretToken" || n.Label == "child/secret.go"
	}) {
		t.Fatalf("graph after exclusion = %+v", graph)
	}
}

func TestCodeIndexBindingConflictPreventsPublication(t *testing.T) {
	e := openTest(t, nil)
	ctx := t.Context()
	req := engine.CodeIndexRequest{DatasetID: "code", RepoPath: t.TempDir()}
	writeScannedFile(t, req.RepoPath, "main.go", "func PublishedAnchor() {}")
	runCodeIndex(t, e, req, 1)
	writeScannedFile(t, req.RepoPath, "main.go", "func StagedReplacement() {}")
	req.VerifyBinding = func(context.Context) error { return engine.ErrConflict }
	out, err := e.IndexCode(ctx, req)
	expectError(t, err, engine.ErrConflict)
	activity, err := e.ProjectCodeActivity(ctx, req.DatasetID)
	must(t, err)
	if out.OK || activity.Status != string(FileScanAbortedUnbind) || activity.RunID != out.PipelineRunID ||
		len(rawFTSIDs(t, e, "PublishedAnchor")) != 1 || len(rawFTSIDs(t, e, "StagedReplacement")) != 0 {
		t.Fatalf("aborted index = %+v activity=%+v", out, activity)
	}
}

func TestCodeIndexStaticGraphLifecycle(t *testing.T) {
	e := openTest(t, nil)
	ctx := t.Context()
	req := engine.CodeIndexRequest{DatasetID: "code", RepoPath: t.TempDir()}
	scope := engine.Scope{DatasetID: req.DatasetID}
	checkGraph := func(path string) {
		t.Helper()
		graph, err := e.Graph(ctx, engine.GraphRequest{Scope: scope})
		must(t, err)
		if !slices.ContainsFunc(graph.Nodes, func(n engine.GraphNode) bool { return n.Type == "CodeFile" && n.Label == path }) ||
			!slices.ContainsFunc(graph.Nodes, func(n engine.GraphNode) bool { return n.Type == "Symbol" && n.Label == "First" }) ||
			slices.ContainsFunc(graph.Nodes, func(n engine.GraphNode) bool { return n.Type == "Symbol" && n.Label == "Last" }) {
			t.Fatalf("unexpected nodes after indexing %q: %+v", path, graph.Nodes)
		}
		defines := 0
		for _, edge := range graph.Edges {
			if edge.Relationship == "defines" {
				defines++
			}
		}
		if defines != 30 || len(graph.Nodes) != 32 {
			t.Fatalf("graph after indexing %q: %d nodes, %d defines", path, len(graph.Nodes), defines)
		}
	}
	var body strings.Builder
	body.WriteString("package sample\nfunc (a A) First() {}\nfunc (b B) First() {}\n")
	for i := 1; i < 30; i++ {
		fmt.Fprintf(&body, "func Symbol%d() {}\n", i)
	}
	body.WriteString("func Last() {}\n")
	writeScannedFile(t, req.RepoPath, "before.go", body.String())
	runCodeIndex(t, e, req, 1)
	checkGraph("before.go")
	renamed := filepath.Join(req.RepoPath, "after.go")
	must(t, os.Rename(filepath.Join(req.RepoPath, "before.go"), renamed))
	runCodeIndex(t, e, req, 1)
	checkGraph("after.go")
	must(t, os.Remove(renamed))
	runCodeIndex(t, e, req, 0)
	graph, err := e.Graph(ctx, engine.GraphRequest{Scope: scope})
	must(t, err)
	var dirty bool
	must(t, e.store.Reader().QueryRowContext(ctx, "SELECT conflict_dirty FROM datasets WHERE id=?", scope.DatasetID).Scan(&dirty))
	if dirty || len(graph.Nodes) != 0 || len(graph.Edges) != 0 {
		t.Fatalf("graph after deleting code = %+v conflict_dirty=%v", graph, dirty)
	}
}

func TestProjectCodeActivityIgnoresFileSyncRuns(t *testing.T) {
	e := openTest(t, nil)
	ctx := t.Context()
	files := fileScanRequest(t)
	completed := runFileScan(t, e, files, FileScanCompleted)
	execSQL(t, e, `INSERT INTO file_scan_runs(scan_id,dataset_id,root_id,generation,phase,started_at,scan_kind)
		VALUES(?,?,?,?,'running',?,'file_sync')`, "running-files", completed.DatasetID, completed.RootID, completed.Generation+1, nowText())
	activity, err := e.ProjectCodeActivity(ctx, files.Scope.DatasetID)
	must(t, err)
	if activity.Active || activity.Status != "" || activity.RunID != "" {
		t.Fatalf("activity for file sync runs = %+v", activity)
	}
	runs, err := e.ListPipelineRuns(ctx, engine.PipelineRunsQuery{DatasetID: files.Scope.DatasetID})
	must(t, err)
	if len(runs) != 2 || runs[0].Kind != "file_sync" || runs[1].Kind != "file_sync" {
		t.Fatalf("pipeline runs = %+v", runs)
	}
	repo := t.TempDir()
	writeScannedFile(t, repo, "main.go", "func MainBeacon() {}")
	runCodeIndex(t, e, engine.CodeIndexRequest{DatasetID: files.Scope.DatasetID, RepoPath: repo}, 1)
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
	holds := make(chan context.Context, 1)
	req.VerifyBinding = func(hold context.Context) error {
		holds <- hold
		return nil
	}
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
	hold := within(t, holds)
	if err := hold.Err(); err != nil {
		t.Fatalf("binding hold ended before publish: %v", err)
	}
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
	expectError(t, hold.Err(), context.Canceled)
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

func TestCodeIndexerCapabilitiesRemainOptional(t *testing.T) {
	// Embed only the existing contracts to model a two-method CodeIndexer.
	legacy := struct {
		engine.MemoryEngine
		engine.CodeIndexer
	}{}
	if _, ok := engine.AsCodeIndexer(legacy); !ok {
		t.Fatal("the existing two-method indexer is no longer recognized")
	}
	if _, ok := engine.AsCodePathRevoker(legacy); ok {
		t.Fatal("expected revocation to be optional")
	}
	if _, ok := engine.AsCodeDatasetProvisioner(legacy); ok {
		t.Fatal("expected explicit provisioning to be optional")
	}
}

func TestEnsureCodeDatasetIDCapability(t *testing.T) {
	e := openTest(t, nil)
	ctx := t.Context()
	// The legacy lookup creates a different ID for the same name.
	legacy, err := e.EnsureDataset(ctx, "p-code")
	must(t, err)
	provisioner, ok := engine.AsCodeDatasetProvisioner(e)
	if !ok {
		t.Fatal("missing explicit code dataset provisioning")
	}
	const id = "custom-code-ds-1"
	got, err := provisioner.EnsureCodeDatasetID(ctx, " "+id+" ", " p-code ")
	must(t, err)
	if got.ID != id || got.ID == legacy.ID || got.Name != "p-code" || got.CreatedAt == "" {
		t.Fatal(got)
	}
	again, err := provisioner.EnsureCodeDatasetID(ctx, id, "different-name")
	must(t, err)
	if again != got {
		t.Fatalf("idempotent result = %+v, want %+v", again, got)
	}
	var kind string
	must(t, e.store.Reader().QueryRowContext(ctx, "SELECT kind FROM datasets WHERE id=?", id).Scan(&kind))
	if kind != "code" {
		t.Fatal(kind)
	}

	const uuid = "aabbccdd-aaaa-4bbb-8ccc-ddeeff001122"
	canonical, err := provisioner.EnsureCodeDatasetID(ctx, " {"+strings.ToUpper(uuid)+"} ", "")
	must(t, err)
	if canonical.ID != uuid || canonical.Name != uuid {
		t.Fatal(canonical)
	}
	again, err = provisioner.EnsureCodeDatasetID(ctx, uuid, "different-name")
	must(t, err)
	if again != canonical {
		t.Fatal(again)
	}
	_, err = provisioner.EnsureCodeDatasetID(ctx, " ", "p-code")
	expectError(t, err, engine.ErrInvalidArgument)
}

func TestRevokeCodePaths(t *testing.T) {
	for _, scenario := range []string{"live", "moved-child", "stat-error", "moved-root"} {
		t.Run(scenario, func(t *testing.T) {
			e := openTest(t, nil)
			ctx := t.Context()
			parent := t.TempDir()
			req := engine.CodeIndexRequest{DatasetID: "code", RepoPath: filepath.Join(parent, "repo")}
			writeScannedFile(t, req.RepoPath, "parent.go", "func parentanchor() {}")
			writeScannedFile(t, req.RepoPath, "child/secret.go", "func childsecrettoken() {}")
			writeScannedFile(t, req.RepoPath, "child-extra/public.go", "func neighboranchor() {}")
			runCodeIndex(t, e, req, 3)
			otherRoot := filepath.Join(req.RepoPath, "other")
			writeScannedFile(t, otherRoot, "main.go", "func otherrootsecret() {}")
			// Exclude descendants in both registered roots.
			writeScannedFile(t, otherRoot, "nested/private.go", "func nestedsecret() {}")
			runCodeIndex(t, e, engine.CodeIndexRequest{DatasetID: req.DatasetID, RepoPath: otherRoot}, 2)
			var id, hash string
			must(t, e.store.Reader().QueryRowContext(ctx, "SELECT id,content_hash FROM documents WHERE source_path='child/secret.go'").Scan(&id, &hash))
			childChunks := rawFTSIDs(t, e, "childsecrettoken")
			if len(childChunks) != 1 {
				t.Fatal(childChunks)
			}
			// Revocation must also clear vectors and provenance created by extraction.
			var vecTable string
			write(t, e, func(tx *sql.Tx) error {
				var err error
				vecTable, err = ensureVecTable(ctx, tx, 4)
				if err != nil {
					return err
				}
				_, err = tx.ExecContext(ctx, "INSERT INTO "+vecTable+"(chunk_id,dataset_id,kind,embedding) VALUES(?,?,?,?)",
					childChunks[0], req.DatasetID, "code", vectorBytes([]float32{1, 0, 0, 0}))
				return err
			})
			write(t, e, func(tx *sql.Tx) error {
				return UpsertEntitiesAndEdgesTx(ctx, tx, req.DatasetID, id, hash, []EntityInput{{Name: "ChildOnlyEntity", Type: "concept"}}, nil)
			})
			switch scenario {
			case "moved-child", "stat-error":
				child := filepath.Join(req.RepoPath, "child")
				must(t, os.Rename(child, filepath.Join(parent, "moved")))
				if scenario == "stat-error" {
					must(t, os.Symlink("child", child))
					_, err := os.Stat(child)
					expectError(t, err, syscall.ELOOP)
				}
			case "moved-root":
				must(t, os.Rename(req.RepoPath, filepath.Join(parent, "moved")))
			}
			revoker, ok := engine.AsCodePathRevoker(e)
			if !ok {
				t.Fatal("missing code path revocation")
			}
			paths := []string{filepath.Join(req.RepoPath, "child"), filepath.Join(otherRoot, "nested")}
			must(t, revoker.RevokeCodePaths(ctx, "unprovisioned", paths))
			must(t, revoker.RevokeCodePaths(ctx, " code ", paths))
			must(t, revoker.RevokeCodePaths(ctx, req.DatasetID, paths))
			expectError(t, revoker.RevokeCodePaths(ctx, " ", paths), engine.ErrInvalidArgument)

			var state, revoked string
			var chunks, sources, unprovisioned, vectors int
			must(t, e.store.Reader().QueryRowContext(ctx, `SELECT lifecycle_state,index_revoked_at,
				(SELECT count(*) FROM chunks WHERE document_id=documents.id),
				(SELECT count(*) FROM edge_sources WHERE document_id=documents.id),
				(SELECT count(*) FROM datasets WHERE id='unprovisioned')
				FROM documents WHERE id=?`, id).Scan(&state, &revoked, &chunks, &sources, &unprovisioned))
			must(t, e.store.Reader().QueryRowContext(ctx, "SELECT count(*) FROM "+vecTable+" WHERE chunk_id=?", childChunks[0]).Scan(&vectors))
			if state != "deleted" || revoked == "" || chunks != 0 || sources != 0 || unprovisioned != 0 || vectors != 0 {
				t.Fatalf("state=%q revoked=%q chunks=%d sources=%d new datasets=%d vectors=%d", state, revoked, chunks, sources, unprovisioned, vectors)
			}
			for _, name := range []string{"childsecrettoken", "nestedsecret"} {
				if len(rawFTSIDs(t, e, name)) != 0 {
					t.Fatalf("FTS still contains %s", name)
				}
			}
			for _, name := range []string{"parentanchor", "neighboranchor", "otherrootsecret"} {
				if len(rawFTSIDs(t, e, name)) != 1 {
					t.Fatalf("FTS lost %s", name)
				}
			}
			graph, err := e.Graph(ctx, engine.GraphRequest{Scope: engine.Scope{DatasetID: req.DatasetID}})
			must(t, err)
			if len(graph.Edges) != 6 || slices.ContainsFunc(graph.Nodes, func(n engine.GraphNode) bool {
				return slices.Contains([]string{"childsecrettoken", "child/secret.go", "ChildOnlyEntity", "nestedsecret", "nested/private.go"}, n.Label)
			}) {
				t.Fatalf("graph after revocation = %+v", graph)
			}
		})
	}
}

func insertLegacyEntity(t *testing.T, e *Engine, ds, name string) {
	t.Helper()
	write(t, e, func(tx *sql.Tx) error {
		_, err := tx.Exec("INSERT INTO entities(id,dataset_id,name,entity_type,norm_name,updated_at) VALUES(?,?,?,'concept',?,?)",
			ds+"-"+name, ds, name, NormalizeText(name), nowText())
		if err != nil {
			return err
		}
		_, err = tx.Exec("INSERT INTO entity_aliases(dataset_id,norm_alias,entity_id) VALUES(?,?,?)", ds, NormalizeText(name), ds+"-"+name)
		return err
	})
}

func TestCodeRecallRequiresPositiveNonCodeProvenance(t *testing.T) {
	e := openTest(t, nil)
	ctx := t.Context()
	mixed := engine.Scope{DatasetID: "mixed"}
	memory := ingestDoc(t, e, mixed.DatasetID, "Memory source", nil)
	execSQL(t, e, "UPDATE documents SET kind='memory' WHERE id=?", memory.DocumentID)
	write(t, e, func(tx *sql.Tx) error {
		return UpsertEntitiesAndEdgesTx(ctx, tx, mixed.DatasetID, memory.DocumentID, memory.ContentHash,
			[]EntityInput{{Name: "SharedSymbol", Type: "Symbol"}}, nil)
	})
	repo := t.TempDir()
	writeScannedFile(t, repo, "shared.go", "func SharedSymbol() {}")
	runCodeIndex(t, e, engine.CodeIndexRequest{DatasetID: mixed.DatasetID, RepoPath: repo}, 1)
	insertLegacyEntity(t, e, mixed.DatasetID, "MixedLegacy")
	code, err := e.EnsureDataset(ctx, "code-only")
	must(t, err)
	insertLegacyEntity(t, e, code.ID, "CodeLegacy")
	ingestDoc(t, e, "pure", "Legacy source", nil)
	insertLegacyEntity(t, e, "pure", "PureLegacy")

	for _, mode := range []engine.SearchMode{engine.SearchModeHybrid, engine.SearchModeGraph} {
		for _, tc := range []struct {
			ds, name string
			want     bool
		}{
			{mixed.DatasetID, "SharedSymbol", true},
			{mixed.DatasetID, "MixedLegacy", false},
			{code.ID, "CodeLegacy", false},
			{"pure", "PureLegacy", true},
		} {
			t.Run(string(mode)+"/"+tc.name, func(t *testing.T) {
				out := search(t, e, mode, tc.name, []engine.Scope{{DatasetID: tc.ds}}, engine.SearchFilters{})
				found := slices.ContainsFunc(out.GraphContext.Entities, func(ent engine.GraphSearchEntity) bool { return ent.Name == tc.name })
				if found != tc.want || len(out.GraphContext.Facts) != 0 || len(out.GraphContext.Conflicts) != 0 {
					t.Fatalf("want entity=%v and no facts, got %+v", tc.want, out.GraphContext)
				}
			})
		}
	}
}

func TestTargetedGraphPruningOnDocumentDeletion(t *testing.T) {
	e := openTest(t, nil)
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "project"}
	legacy := ingestDoc(t, e, scope.DatasetID, "Legacy edgeless source", nil)
	insertLegacyEntity(t, e, scope.DatasetID, "LegacyEntity")
	modern := ingestDoc(t, e, scope.DatasetID, "Modern edgeless source", nil)
	write(t, e, func(tx *sql.Tx) error {
		return UpsertEntitiesAndEdgesTx(ctx, tx, scope.DatasetID, modern.DocumentID, modern.ContentHash,
			[]EntityInput{{Name: "ModernEntity", Type: "concept"}}, nil)
	})
	unrelated := ingestDoc(t, e, scope.DatasetID, "Unrelated edge source", nil)
	addConflictEdge(t, e, scope.DatasetID, unrelated, "UnrelatedFrom", "UnrelatedTo", "Unrelated fact")
	must(t, e.DeleteItem(ctx, scope, unrelated.DocumentID))
	assertEntityNames(t, e, scope.DatasetID, "LegacyEntity", "ModernEntity")
	must(t, e.DeleteItem(ctx, scope, legacy.DocumentID))
	assertEntityNames(t, e, scope.DatasetID, "LegacyEntity", "ModernEntity")
	must(t, e.DeleteItem(ctx, scope, modern.DocumentID))
	assertEntityNames(t, e, scope.DatasetID, "LegacyEntity")
}

func assertEntityNames(t *testing.T, e *Engine, ds string, want ...string) {
	t.Helper()
	rows, err := e.store.Reader().QueryContext(t.Context(), "SELECT name FROM entities WHERE dataset_id=? ORDER BY name", ds)
	must(t, err)
	names, err := collectRows(rows, func(rows *sql.Rows) (string, error) {
		var name string
		err := rows.Scan(&name)
		return name, err
	})
	must(t, err)
	if !slices.Equal(names, want) {
		t.Fatalf("entities=%v, want %v", names, want)
	}
}

func TestCodeScanBatchPrunesOnlyReplacedEntities(t *testing.T) {
	e := openTest(t, nil)
	ctx := t.Context()
	req := engine.CodeIndexRequest{DatasetID: "mixed", RepoPath: t.TempDir()}
	ingestDoc(t, e, req.DatasetID, "Legacy edgeless source", nil)
	insertLegacyEntity(t, e, req.DatasetID, "LegacyEntity")
	modern := ingestDoc(t, e, req.DatasetID, "Modern edgeless source", nil)
	write(t, e, func(tx *sql.Tx) error {
		return UpsertEntitiesAndEdgesTx(ctx, tx, req.DatasetID, modern.DocumentID, modern.ContentHash,
			[]EntityInput{{Name: "ModernEntity", Type: "concept"}}, nil)
	})
	const files = 210
	for i := range files {
		writeScannedFile(t, req.RepoPath, fmt.Sprintf("file%d.go", i), fmt.Sprintf("func OldSymbol%d() {}", i))
	}
	runCodeIndex(t, e, req, files)
	for i := range files {
		writeScannedFile(t, req.RepoPath, fmt.Sprintf("file%d.go", i), fmt.Sprintf("func NewSymbol%d() {}", i))
	}
	start := time.Now()
	runCodeIndex(t, e, req, files)
	elapsed := time.Since(start)
	var old, current, unrelated int
	must(t, e.store.Reader().QueryRowContext(ctx, `SELECT
		count(*) FILTER (WHERE name LIKE 'OldSymbol%'),count(*) FILTER (WHERE name LIKE 'NewSymbol%'),
		count(*) FILTER (WHERE name IN ('LegacyEntity','ModernEntity')) FROM entities WHERE dataset_id=?`,
		req.DatasetID).Scan(&old, &current, &unrelated))
	if old != 0 || current != files || unrelated != 2 {
		t.Fatalf("batch result old=%d current=%d unrelated=%d", old, current, unrelated)
	}
	if elapsed >= 10*time.Second {
		t.Fatalf("batch publication took %s", elapsed)
	}
	t.Logf("batch publication: %s", elapsed)
}

func TestCodeGraphSelectsCompleteEndpointPairs(t *testing.T) {
	e := openTest(t, nil)
	req := engine.CodeIndexRequest{DatasetID: "code", RepoPath: t.TempDir()}
	for i := range 251 {
		writeScannedFile(t, req.RepoPath, fmt.Sprintf("file%03d.go", i), fmt.Sprintf("func First%d() {}\nfunc Second%d() {}", i, i))
	}
	runCodeIndex(t, e, req, 251)
	for _, filter := range []string{"", "First0", "codefile", "edge-source-set"} {
		t.Run(filter, func(t *testing.T) {
			if filter == "edge-source-set" {
				execSQL(t, e, `UPDATE documents SET metadata_json=json_set(metadata_json,'$.node_set',json('["edge-source-set"]'))
					WHERE source_path='file000.go'`)
			}
			graph, err := e.Graph(t.Context(), engine.GraphRequest{Scope: engine.Scope{DatasetID: req.DatasetID}, Filter: filter})
			must(t, err)
			if len(graph.Nodes) == 0 || len(graph.Nodes) > 300 || len(graph.Edges) > 1500 ||
				!slices.ContainsFunc(graph.Edges, func(edge engine.GraphEdge) bool { return edge.Relationship == "defines" }) {
				t.Fatalf("filter=%q nodes=%d edges=%d, want a bounded graph containing defines edges", filter, len(graph.Nodes), len(graph.Edges))
			}
			ids := map[string]bool{}
			for _, node := range graph.Nodes {
				ids[node.ID] = true
			}
			for _, edge := range graph.Edges {
				if !ids[edge.Source] || !ids[edge.Target] {
					t.Fatalf("edge %s has a missing endpoint", edge.ID)
				}
			}
		})
	}
}

func TestSameContentCodeRenamePreservesExtractedGraph(t *testing.T) {
	e, digest := openToolGraphTest(t, func(_ context.Context, req CompletionRequest) (string, error) {
		switch req.SchemaName {
		case "GraphExtraction":
			entities := strings.TrimSuffix(testEntities, "]") + `,{"name":"Standalone","entity_type":"concept","summary":"","aliases":[]}]`
			return "{" + strings.Replace(graphJSON(""), testEntities, entities, 1) + "}", nil
		case "ConflictReview":
			return `{"reviewed_entity_ids":[],"supersessions":[]}`, nil
		default:
			return "", fmt.Errorf("unexpected schema %q", req.SchemaName)
		}
	})
	ctx := t.Context()
	req := engine.CodeIndexRequest{DatasetID: "code", RepoPath: t.TempDir()}
	scope := engine.Scope{DatasetID: req.DatasetID}
	writeScannedFile(t, req.RepoPath, "before.go", "func Storage() {}")
	runCodeIndex(t, e, req, 1)
	var id string
	must(t, e.store.Reader().QueryRowContext(ctx, "SELECT id FROM documents WHERE source_path='before.go'").Scan(&id))
	out, err := e.Extract(ctx, engine.ExtractRequest{Scope: scope, Mode: engine.ExtractModeDocuments, DocIDs: []string{id}, ExpectedModelDigest: digest})
	must(t, err)
	if !slices.Equal(out.TouchedDocIDs, []string{id}) {
		t.Fatal(out)
	}

	must(t, os.Rename(filepath.Join(req.RepoPath, "before.go"), filepath.Join(req.RepoPath, "after.go")))
	runCodeIndex(t, e, req, 1)
	var state, path, heading string
	var standalone bool
	var static, semantic int
	must(t, e.store.Reader().QueryRowContext(ctx, `SELECT extract_state,source_path,
		(SELECT heading_path FROM chunks WHERE document_id=d.id LIMIT 1),
		EXISTS(SELECT 1 FROM json_each(d.metadata_json,'$.graph_entity_ids') j JOIN entities e ON e.id=j.value WHERE e.name='Standalone')
		FROM documents d WHERE id=?`, id).Scan(&state, &path, &heading, &standalone))
	must(t, e.store.Reader().QueryRowContext(ctx, `SELECT
		count(*) FILTER (WHERE g.rel='defines' AND src.name='after.go'),
		count(*) FILTER (WHERE g.rel='uses' AND src.name='Store' AND s.document_id=?)
		FROM edges g JOIN entities src ON src.id=g.src_id JOIN edge_sources s ON s.edge_id=g.id`, id).Scan(&static, &semantic))
	if state != "extracted" || path != "after.go" || !strings.Contains(heading, "after.go") || !standalone ||
		static != 1 || semantic != 1 {
		t.Fatalf("state=%q path=%q heading=%q standalone=%v static=%d semantic=%d", state, path, heading, standalone, static, semantic)
	}
	assertEntityNames(t, e, scope.DatasetID, "SQLite", "Standalone", "Storage", "Store", "after.go")

	writeScannedFile(t, req.RepoPath, "after.go", "func Replacement() {}")
	runCodeIndex(t, e, req, 1)
	must(t, e.store.Reader().QueryRowContext(ctx, "SELECT extract_state FROM documents WHERE id=?", id).Scan(&state))
	if state != "stale" {
		t.Fatal(state)
	}
	assertEntityNames(t, e, scope.DatasetID, "Replacement", "after.go")
}

func TestDistillationAttributesEntitiesToTheirLesson(t *testing.T) {
	for _, edgeLesson := range []int{0, 1} {
		t.Run(fmt.Sprintf("edge-in-lesson-%d", edgeLesson), func(t *testing.T) {
			var firstQA, secondQA string
			e, digest := openToolGraphTest(t, func(_ context.Context, req CompletionRequest) (string, error) {
				switch req.SchemaName {
				case "CodingDistillAndGraph":
					return fmt.Sprintf(`{"lessons":[%s,%s],%s}`,
						lessonJSON(firstQA, "convention", "", "First lesson"),
						lessonJSON(secondQA, "convention", "", "Second lesson"),
						graphJSON(fmt.Sprintf(`"lesson_index":%d,`, edgeLesson))), nil
				case "ConflictReview":
					return `{"reviewed_entity_ids":[],"supersessions":[]}`, nil
				default:
					return "", fmt.Errorf("unexpected schema %q", req.SchemaName)
				}
			})
			ctx := t.Context()
			firstQA = qaCapture(t, e, "multi", "2026-12-01")
			input := capture(t, e, "ds", "", "multi", engine.IngestKindCaptureQA,
				map[string]any{"qa_id": "second", "question": "What else?", "answer": "Keep lessons independent."})
			secondQA = input.EntryID
			req := extractionRequest("two-lessons", firstQA, secondQA)
			req.SessionIDs = []string{"multi"}
			req.ExpectedModelDigest = digest
			out, err := e.Extract(ctx, req)
			must(t, err)
			if len(out.TouchedDocIDs) != 2 {
				t.Fatal(out)
			}
			assertEntityNames(t, e, req.Scope.DatasetID, "SQLite", "Store")
			var owner string
			must(t, e.store.Reader().QueryRowContext(ctx, "SELECT document_id FROM edge_sources").Scan(&owner))
			must(t, e.DeleteItem(ctx, req.Scope, owner))
			assertEntityNames(t, e, req.Scope.DatasetID)
		})
	}
}

func TestCodeIndexBackfillsStaticGraphWithoutRechunking(t *testing.T) {
	e := openTest(t, nil)
	ctx := t.Context()
	req := engine.CodeIndexRequest{DatasetID: "code", RepoPath: t.TempDir()}
	writeScannedFile(t, req.RepoPath, "legacy.go", "func UpgradeAnchor() {}")
	runCodeIndex(t, e, req, 1)
	chunks := rawFTSIDs(t, e, "UpgradeAnchor")
	if len(chunks) != 1 {
		t.Fatal(chunks)
	}
	execSQL(t, e, "UPDATE documents SET metadata_json=json_remove(metadata_json,'$.code_graph_version')")
	execSQL(t, e, "DELETE FROM entities")
	runCodeIndex(t, e, req, 1)
	if got := rawFTSIDs(t, e, "UpgradeAnchor"); !slices.Equal(got, chunks) {
		t.Fatalf("chunk IDs = %v, want %v", got, chunks)
	}
	var version, defines int
	must(t, e.store.Reader().QueryRowContext(ctx, `SELECT coalesce(json_extract(metadata_json,'$.code_graph_version'),0),
		(SELECT count(*) FROM edges WHERE rel='defines') FROM documents WHERE source_path='legacy.go'`).Scan(&version, &defines))
	if version != 1 || defines != 1 {
		t.Fatalf("backfill version=%d defines=%d", version, defines)
	}
	assertEntityNames(t, e, req.DatasetID, "UpgradeAnchor", "legacy.go")
}

type codeScanDeletionStore struct {
	Store
	beforePublish func()
	writes        int
	errors        []error
}

func (s *codeScanDeletionStore) WithWriteTx(ctx context.Context, fn func(*sql.Tx) error) error {
	s.writes++
	if s.writes == 2 {
		s.beforePublish()
	}
	err := s.Store.WithWriteTx(ctx, fn)
	s.errors = append(s.errors, err)
	return err
}

func TestCodeScanRetriesPreparationAfterConcurrentDeletion(t *testing.T) {
	e := openTest(t, nil)
	ctx := t.Context()
	req := engine.CodeIndexRequest{DatasetID: "code", RepoPath: t.TempDir()}
	scope := engine.Scope{DatasetID: req.DatasetID}
	writeScannedFile(t, req.RepoPath, "a.go", "func firstrestored() {}")
	writeScannedFile(t, req.RepoPath, "b.go", "func secondrestored() {}")
	runCodeIndex(t, e, req, 2)
	var holds []context.Context
	req.VerifyBinding = func(hold context.Context) error {
		if len(holds) > 0 && holds[len(holds)-1].Err() != context.Canceled {
			t.Fatal("previous binding hold still active")
		}
		holds = append(holds, hold)
		return nil
	}
	store := e.store
	wrapper := &codeScanDeletionStore{Store: store}
	wrapper.beforePublish = func() {
		e.store = store
		defer func() { e.store = wrapper }()
		rows, err := store.Reader().QueryContext(ctx, "SELECT id FROM documents WHERE lifecycle_state='active'")
		must(t, err)
		ids, err := collectRows(rows, func(rows *sql.Rows) (string, error) {
			var id string
			err := rows.Scan(&id)
			return id, err
		})
		must(t, err)
		for _, id := range ids {
			must(t, e.DeleteItem(ctx, scope, id))
		}
	}
	e.store = wrapper
	runCodeIndex(t, e, req, 2)
	if len(holds) != 2 || holds[1].Err() != context.Canceled || wrapper.writes != 3 ||
		wrapper.errors[1] == nil || wrapper.errors[2] != nil {
		t.Fatalf("binding holds=%d write results=%v", len(holds), wrapper.errors)
	}
	for _, name := range []string{"firstrestored", "secondrestored"} {
		if len(rawFTSIDs(t, e, name)) != 1 {
			t.Fatal(name)
		}
	}
	assertEntityNames(t, e, req.DatasetID, "a.go", "b.go", "firstrestored", "secondrestored")
}

func TestAliasSeedsScaleMaterializesMatches(t *testing.T) {
	e := openTest(t, nil)
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "scale-code"}
	repo := t.TempDir()
	const files = 1600
	// Single-token identifiers isolate alias lookup from FTS fan-out on shared words.
	for i := range files {
		writeScannedFile(t, repo, fmt.Sprintf("file%04d.go", i), fmt.Sprintf("func scaleentry%d() {}", i))
	}
	runCodeIndex(t, e, engine.CodeIndexRequest{DatasetID: scope.DatasetID, RepoPath: repo}, files)
	var entities, edges, stats int
	must(t, e.store.Reader().QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM entities),(SELECT count(*) FROM edges WHERE rel='defines'),
		(SELECT count(*) FROM sqlite_schema WHERE name='sqlite_stat1')`).Scan(&entities, &edges, &stats))
	if entities != 2*files || edges != files || stats != 0 {
		t.Fatalf("entities=%d defines=%d analyzed=%v", entities, edges, stats != 0)
	}
	// Keep this symbol recallable through non-code provenance in a code-heavy dataset.
	const query = "scaleentry1599"
	doc := ingestDoc(t, e, scope.DatasetID, "Reference for "+query, nil)
	write(t, e, func(tx *sql.Tx) error {
		return UpsertEntitiesAndEdgesTx(ctx, tx, scope.DatasetID, doc.DocumentID, doc.ContentHash,
			[]EntityInput{{Name: query, Type: "Symbol"}}, nil)
	})
	compiled := CompileFTSQuery(query)
	read(t, e, func(tx *sql.Tx) error {
		normalized := NormalizeText(query)
		rows, err := tx.QueryContext(ctx, "EXPLAIN QUERY PLAN "+aliasSeedsSQL(true), normalized, scope.DatasetID,
			jsonList(append([]string{normalized}, compiled.aliasTerms...)))
		if err != nil {
			return err
		}
		plan, err := collectRows(rows, func(rows *sql.Rows) (string, error) {
			var id, parent, unused int
			var detail string
			err := rows.Scan(&id, &parent, &unused, &detail)
			return detail, err
		})
		if err != nil {
			return err
		}
		joined := strings.Join(plan, "\n")
		for _, want := range []string{"MATERIALIZE matched", "SEARCH entity_aliases", "SEARCH e USING", "idx_edges_src", "idx_edges_dst", "idx_docs_active"} {
			if !strings.Contains(joined, want) {
				t.Errorf("query plan lacks %q:\n%s", want, joined)
			}
		}
		for _, detail := range plan {
			if detail == "SCAN e" || strings.HasPrefix(detail, "SCAN e ") || strings.HasPrefix(detail, "SCAN entities") {
				t.Errorf("query plan scans entities:\n%s", joined)
			}
		}
		start := time.Now()
		seeds, err := aliasSeeds(ctx, tx, scope.DatasetID, query, compiled, true)
		elapsed := time.Since(start)
		if err != nil {
			return err
		}
		if len(seeds) != 1 || seeds[0].Name != query || !seeds[0].hasNonCodeStandalone {
			t.Fatalf("unexpected seeds: %+v", seeds)
		}
		t.Logf("aliasSeeds with %d code files: %s", files, elapsed)
		if elapsed >= 50*time.Millisecond {
			t.Errorf("aliasSeeds took %s, want <50ms", elapsed)
		}
		return nil
	})
	start := time.Now()
	out := search(t, e, engine.SearchModeHybrid, query, []engine.Scope{scope}, engine.SearchFilters{})
	elapsed := time.Since(start)
	t.Logf("hybrid search with %d code files: %s", files, elapsed)
	if elapsed >= 50*time.Millisecond || len(out.GraphContext.Entities) != 1 || out.GraphContext.Entities[0].Name != query ||
		len(out.GraphContext.Facts) != 0 || len(out.GraphContext.CodeFacts) != 0 {
		t.Fatalf("hybrid search took %s (want <50ms), graph=%+v", elapsed, out.GraphContext)
	}
}
