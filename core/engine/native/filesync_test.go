package native

import (
	"context"
	"database/sql"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/engine"
)

func fileScanRequest(t *testing.T) engine.FileSyncRequest {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	return engine.FileSyncRequest{Scope: engine.Scope{DatasetID: "files"}, RootID: "source", CanonicalPath: root, BindingVersion: 1}
}

func writeScannedFile(t *testing.T, root, rel, text string) {
	t.Helper()
	path := filepath.Join(root, rel)
	must(t, os.MkdirAll(filepath.Dir(path), 0700))
	must(t, os.WriteFile(path, []byte(text), 0600))
}

func runFileScan(t *testing.T, e *Engine, req engine.FileSyncRequest, phase FileScanPhase) engine.FileSyncResult {
	t.Helper()
	res, err := e.SyncFiles(t.Context(), req)
	must(t, err)
	if !res.OK || res.Phase != string(phase) || res.ScanID == "" || res.FinishedAt == "" {
		t.Fatalf("scan = %+v, want %s", res, phase)
	}
	return res
}

func listScannedFiles(t *testing.T, e *Engine, req engine.FileSyncRequest) []engine.FileEntry {
	t.Helper()
	list, err := e.ListFiles(t.Context(), engine.FileListRequest{Scope: req.Scope, RootID: req.RootID})
	must(t, err)
	if !list.OK || list.HasMore {
		t.Fatalf("list = %+v", list)
	}
	return list.Items
}

func TestFileSyncSafeWalkAndChunks(t *testing.T) {
	e := openTest(t, nil)
	req := fileScanRequest(t)
	root := req.CanonicalPath
	writeScannedFile(t, root, "guide.MDX", "# 架构总览\n\nintro\n## 存储边界\n```go\n# ignored\n```\n### 契约\n~~~~\n## ignored\n~~~~\n#### Details\nfinal")
	writeScannedFile(t, root, "module.go", strings.Repeat("code line\n", maxChunkRunes/4)+"\n# literal\n")
	for _, dir := range []string{".git", "node_modules", "build", ".local", ".venv", "venv", "dist", "vendor", ".cache", "__pycache__", ".next", "target"} {
		writeScannedFile(t, root, dir+"/ignored.md", "ignored")
	}
	writeScannedFile(t, root, "nested/.git", "gitdir: elsewhere")
	writeScannedFile(t, root, "nested/readme.md", "nested")
	writeScannedFile(t, root, "nested-dir/.git/config", "config")
	writeScannedFile(t, root, "nested-dir/readme.md", "nested")
	writeScannedFile(t, root, "inside/note.txt", "inside")
	writeScannedFile(t, root, "binary.txt", "\xff")
	writeScannedFile(t, root, "nul.txt", "x\x00y")
	writeScannedFile(t, root, "unknown.bin", "unsupported")
	outside := t.TempDir()
	writeScannedFile(t, outside, "secret.txt", "secret")
	must(t, os.Symlink("guide.MDX", filepath.Join(root, "file.md")))
	must(t, os.Symlink("inside", filepath.Join(root, "link-dir")))
	must(t, os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "escaped.txt")))
	must(t, os.Symlink("loop", filepath.Join(root, "loop")))
	must(t, syscall.Mkfifo(filepath.Join(root, "pipe.txt"), 0600))

	req.MaxFileBytes = 8192
	req.MaxFileBytes = max(req.MaxFileBytes, int64(maxChunkRunes/4*len("code line\n")+len("\n# literal\n")))
	writeScannedFile(t, root, "large.txt", strings.Repeat("x", int(req.MaxFileBytes)+1))
	first := runFileScan(t, e, req, FileScanCompleted)
	if first.AddedCount != 3 || first.ScannedCount != 3 || first.SkippedCount != 23 || first.EmbeddingEgress != "disabled" {
		t.Fatalf("counts = %+v", first)
	}
	files := listScannedFiles(t, e, req)
	wantPaths := []string{"guide.MDX", "inside/note.txt", "module.go"}
	for i, f := range files {
		if f.SourcePath != wantPaths[i] || f.VectorState != "pending" || f.EffectiveDate == "" {
			t.Fatal(files)
		}
	}
	item, err := e.GetItem(t.Context(), req.Scope, files[0].DocumentID)
	must(t, err)
	if item.Kind != "raw_doc" || item.Metadata["native_kind"] != "file" || item.Metadata["source_path"] != "guide.MDX" {
		t.Fatal(item)
	}

	headings := func(id string) []string {
		var values []string
		read(t, e, func(tx *sql.Tx) error {
			rows, err := tx.Query("SELECT chunk_index,heading_path,text FROM chunks WHERE document_id=? ORDER BY chunk_index", id)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var index int
				var path, text string
				if err := rows.Scan(&index, &path, &text); err != nil {
					return err
				}
				if index != len(values) || len([]rune(text)) > maxChunkRunes {
					t.Fatalf("invalid chunk %d %q", index, path)
				}
				values = append(values, path)
			}
			return rows.Err()
		})
		return values
	}
	if got := headings(files[0].DocumentID); !slices.Equal(got, []string{"架构总览", "架构总览 > 存储边界", "架构总览 > 存储边界 > 契约", "架构总览 > 存储边界 > 契约 > Details"}) {
		t.Fatal(got)
	}
	if got := headings(files[2].DocumentID); len(got) < 2 || slices.ContainsFunc(got, func(p string) bool { return p != "module.go" }) {
		t.Fatal(got)
	}
	oldChunks := rawFTSIDs(t, e, "intro")
	second := runFileScan(t, e, req, FileScanCompleted)
	if second.AddedCount+second.UpdatedCount+second.DeletedCount != 0 || !slices.Equal(oldChunks, rawFTSIDs(t, e, "intro")) ||
		listScannedFiles(t, e, req)[0].LastSeenGen != second.Generation {
		t.Fatal(second)
	}
	req.CanonicalPath = filepath.Join(root, "link-dir")
	_, err = e.SyncFiles(t.Context(), req)
	expectError(t, err, engine.ErrPathDenied)
}

func TestFileSyncIncompleteDiffAndBinding(t *testing.T) {
	e := openTest(t, nil)
	req := fileScanRequest(t)
	root := req.CanonicalPath
	writeScannedFile(t, root, "a.txt", "first")
	writeScannedFile(t, root, "b.txt", "second")
	writeScannedFile(t, root, "hidden/note.txt", "third")
	runFileScan(t, e, req, FileScanCompleted)
	must(t, os.Remove(filepath.Join(root, "b.txt")))
	writeScannedFile(t, root, "c.txt", "new content")
	for _, test := range []struct {
		name, reason string
		files        int
		bytes        int64
	}{
		{"files", "budget_max_files_exceeded", 1, 0},
		{"bytes", "budget_max_bytes_exceeded", 0, 6},
	} {
		t.Run(test.name, func(t *testing.T) {
			bounded := req
			bounded.MaxFiles, bounded.MaxTotalBytes = test.files, test.bytes
			res := runFileScan(t, e, bounded, FileScanPartialError)
			if res.DeletedCount != 0 || !slices.Contains(res.ErrorDirs, test.reason) || len(listScannedFiles(t, e, req)) != 3 {
				t.Fatal(res)
			}
		})
	}
	unreadable := filepath.Join(root, "hidden")
	t.Run("unreadable directory", func(t *testing.T) {
		must(t, os.Chmod(unreadable, 0))
		t.Cleanup(func() { must(t, os.Chmod(unreadable, 0700)) })
		if os.Geteuid() == 0 {
			t.Skip("root bypasses directory permissions")
		}
		res := runFileScan(t, e, req, FileScanPartialError)
		if res.DeletedCount != 0 || res.AddedCount != 1 || !slices.Contains(res.ErrorDirs, "hidden") || len(listScannedFiles(t, e, req)) != 4 {
			t.Fatal(res)
		}
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	before := listScannedFiles(t, e, req)
	cancelled, err := e.SyncFiles(ctx, req)
	must(t, err)
	if cancelled.Phase != "cancelled" || cancelled.DeletedCount != 0 || !slices.Equal(before, listScannedFiles(t, e, req)) {
		t.Fatal(cancelled)
	}
	writeScannedFile(t, root, "a.txt", "updated")
	req.VerifyBinding = func(context.Context) error { return engine.ErrForbidden }
	aborted, err := e.SyncFiles(t.Context(), req)
	expectError(t, err, engine.ErrConflict)
	if aborted.OK || aborted.Phase != "aborted_unbind" || aborted.FinishedAt == "" || !slices.Equal(before, listScannedFiles(t, e, req)) {
		t.Fatal(aborted)
	}
}

func TestFileSyncRenameUpdateAndIndexRevocation(t *testing.T) {
	e := openTest(t, embedded("file", 4))
	req := fileScanRequest(t)
	root, ds := req.CanonicalPath, req.Scope.DatasetID
	writeScannedFile(t, root, "a.md", "stalevectorword")
	writeScannedFile(t, root, "b.md", "shared")
	first := runFileScan(t, e, req, FileScanCompleted)
	if first.EmbeddingEgress != "local" {
		t.Fatal(first)
	}
	waitForFileVectorState(t, e, req, "indexed")
	files := listScannedFiles(t, e, req)
	a, b := files[0], files[1]
	original := rawFTSIDs(t, e, "stalevectorword")
	if len(original) != 1 || !slices.Contains(nearest(t, e, ds, 4), original[0]) || a.VectorState != "indexed" {
		t.Fatal(files, original)
	}
	entities := []EntityInput{{Name: "Store", Type: "Module"}, {Name: "Index", Type: "Component"}, {Name: "Orphan", Type: "Component"}}
	shared := EdgeInput{Source: 0, Target: 1, Relationship: "manages", FactText: "store manages index"}
	lonely := EdgeInput{Source: 0, Target: 2, Relationship: "links", FactText: "orphan edge"}
	write(t, e, func(tx *sql.Tx) error {
		if err := UpsertEntitiesAndEdgesTx(t.Context(), tx, ds, a.DocumentID, a.ContentHash, entities, []EdgeInput{shared, lonely}); err != nil {
			return err
		}
		return UpsertEntitiesAndEdgesTx(t.Context(), tx, ds, b.DocumentID, b.ContentHash, entities[:2], []EdgeInput{shared})
	})
	execSQL(t, e, "UPDATE documents SET extract_state='extracted' WHERE id=?", a.DocumentID)
	execSQL(t, e, "UPDATE edges SET superseded_by=(SELECT id FROM edges WHERE rel='links') WHERE rel='manages'")
	count := func(query string, args ...any) int {
		t.Helper()
		var n int
		must(t, e.store.Reader().QueryRow(query, args...).Scan(&n))
		return n
	}
	must(t, os.Rename(filepath.Join(root, "a.md"), filepath.Join(root, "z.md")))
	newMtime := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	must(t, os.Chtimes(filepath.Join(root, "z.md"), newMtime, newMtime))
	rename := runFileScan(t, e, req, FileScanCompleted)
	moved := listScannedFiles(t, e, req)[1]
	if rename.AddedCount+rename.UpdatedCount+rename.DeletedCount != 0 || moved.DocumentID != a.DocumentID || moved.SourcePath != "z.md" ||
		moved.EffectiveDate != "2026-12-02" || moved.ExtractState != "extracted" || !slices.Equal(rawFTSIDs(t, e, "stalevectorword"), original) ||
		count("SELECT count(*) FROM edge_sources WHERE document_id=? AND content_hash=?", a.DocumentID, a.ContentHash) != 2 {
		t.Fatal(rename, moved)
	}
	writeScannedFile(t, root, "z.md", "replacementword")
	update := runFileScan(t, e, req, FileScanCompleted)
	updated := listScannedFiles(t, e, req)[1]
	if update.UpdatedCount != 1 || updated.DocumentID != a.DocumentID || updated.ExtractState != "stale" || updated.ContentHash == a.ContentHash ||
		count("SELECT count(*) FROM edge_sources WHERE document_id=?", a.DocumentID) != 0 ||
		count("SELECT count(*) FROM edges WHERE rel='manages' AND superseded_by IS NULL") != 1 ||
		count("SELECT count(*) FROM edges WHERE rel='links'") != 0 ||
		count("SELECT count(*) FROM entities WHERE name='Orphan'") != 0 ||
		len(rawFTSIDs(t, e, "stalevectorword")) != 0 || slices.Contains(nearest(t, e, ds, 4), original[0]) {
		t.Fatal(update, updated)
	}
	must(t, os.Remove(filepath.Join(root, "z.md")))
	must(t, os.Remove(filepath.Join(root, "b.md")))
	deleted := runFileScan(t, e, req, FileScanCompleted)
	if deleted.DeletedCount != 2 || len(listScannedFiles(t, e, req)) != 0 ||
		len(rawFTSIDs(t, e, "replacementword")) != 0 || len(nearest(t, e, ds, 4)) != 0 ||
		count("SELECT count(*) FROM edges") != 0 {
		t.Fatal(deleted)
	}
	// Query vec0 directly so missing chunk joins cannot hide stale rows.
	if n := count("SELECT count(*) FROM chunks_vec_4 WHERE embedding MATCH ? AND k=10", vectorBytes([]float32{1, 0, 0, 0})); n != 0 {
		t.Fatalf("stale vec0 rows: %d", n)
	}
}

func TestFileSyncListAndRecovery(t *testing.T) {
	embedder := embedded("remote", 4)
	embedder.info.Egress = EmbeddingEgressRemote
	e := openTest(t, embedder)
	req := fileScanRequest(t)
	query := engine.FileListRequest{Scope: req.Scope, Limit: 1}
	empty, err := e.ListFiles(t.Context(), query)
	must(t, err)
	if !empty.OK || empty.Items == nil || len(empty.Items) != 0 || empty.LatestScan != nil {
		t.Fatal(empty)
	}
	var provisioned bool
	must(t, e.store.Reader().QueryRow("SELECT EXISTS(SELECT 1 FROM datasets WHERE id=?)", req.Scope.DatasetID).Scan(&provisioned))
	if provisioned {
		t.Fatal("list provisioned a dataset")
	}
	writeScannedFile(t, req.CanonicalPath, "same.txt", "one")
	writeScannedFile(t, req.CanonicalPath, "z.txt", "z")
	res := runFileScan(t, e, req, FileScanCompleted)
	if res.EmbeddingEgress != "remote" {
		t.Fatal(res)
	}
	other := fileScanRequest(t)
	other.RootID = "other"
	writeScannedFile(t, other.CanonicalPath, "same.txt", "two")
	runFileScan(t, e, other, FileScanCompleted)

	var items []engine.FileEntry
	for {
		page, err := e.ListFiles(t.Context(), query)
		must(t, err)
		if len(page.Items) != 1 || page.LatestScan == nil || page.HasMore != (page.NextCursor != "") {
			t.Fatal(page)
		}
		items = append(items, page.Items...)
		if !page.HasMore {
			break
		}
		if len(items) >= 3 {
			t.Fatal("pagination did not terminate")
		}
		query.Cursor = page.NextCursor
	}
	if len(items) != 3 || items[0].SourcePath != "same.txt" || items[1].SourcePath != "same.txt" || items[0].DocumentID >= items[1].DocumentID || items[2].SourcePath != "z.txt" {
		t.Fatal(items)
	}
	query.RootID, query.Cursor = req.RootID, ""
	page, err := e.ListFiles(t.Context(), query)
	must(t, err)
	if page.Items[0].RootID != req.RootID || page.LatestScan.ScanID != res.ScanID || page.LatestScan.AddedCount != 2 {
		t.Fatal(page)
	}

	execSQL(t, e, `INSERT INTO file_scan_runs(scan_id,dataset_id,root_id,generation,phase,started_at)
		VALUES('interrupted',?,?,2,'running',?)`, req.Scope.DatasetID, req.RootID, nowText())
	dbPath := filepath.Join(e.path, NativeDBFilename)
	must(t, e.Close())
	reopened, err := Open(t.Context(), Config{DBPath: dbPath})
	must(t, err)
	t.Cleanup(func() { must(t, reopened.Close()) })
	page, err = reopened.ListFiles(t.Context(), query)
	must(t, err)
	if page.LatestScan == nil || page.LatestScan.Phase != "cancelled" || page.LatestScan.FinishedAt == "" {
		t.Fatal(page)
	}
}

func TestFileSyncExclusiveAndClose(t *testing.T) {
	e := openTest(t, nil)
	req := fileScanRequest(t)
	writeScannedFile(t, req.CanonicalPath, "new.txt", "never published")
	started := make(chan struct{})
	req.VerifyBinding = func(ctx context.Context) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}
	done := make(chan engine.FileSyncResult, 1)
	failures := make(chan error, 1)
	go func() {
		result, err := e.SyncFiles(t.Context(), req)
		failures <- err
		done <- result
	}()
	within(t, started)
	_, err := e.SyncFiles(t.Context(), req)
	assertEngineCode(t, err, "file_sync_already_active")
	closeDone := make(chan error, 1)
	go func() { closeDone <- e.Close() }()
	res := within(t, done)
	must(t, within(t, failures))
	must(t, within(t, closeDone))
	if res.Phase != "cancelled" || res.ScannedCount != 1 || res.AddedCount != 0 {
		t.Fatal(res)
	}
	reopened := openSlice2(t, Config{DBPath: filepath.Join(e.path, NativeDBFilename)})
	list, err := reopened.ListFiles(t.Context(), engine.FileListRequest{Scope: req.Scope})
	must(t, err)
	if len(list.Items) != 0 || list.LatestScan == nil || list.LatestScan.ScanID != res.ScanID ||
		list.LatestScan.Phase != "cancelled" || list.LatestScan.FinishedAt == "" {
		t.Fatal(list)
	}
}

func TestFileSyncAmbiguousRenameAndUnavailableEmbedding(t *testing.T) {
	embedder := embedded("offline", 4)
	embedder.call = func([]string) ([][]float32, error) { return nil, ErrEmbedderUnavailable }
	e := openTest(t, embedder)
	req := fileScanRequest(t)
	root := req.CanonicalPath
	for _, name := range []string{"a.txt", "b.txt"} {
		writeScannedFile(t, root, name, "duplicateword")
	}
	runFileScan(t, e, req, FileScanCompleted)
	waitForFileVectorState(t, e, req, "embed_unavailable")
	before := listScannedFiles(t, e, req)
	if len(before) != 2 || before[0].VectorState != "embed_unavailable" ||
		before[1].VectorState != "embed_unavailable" || len(rawFTSIDs(t, e, "duplicateword")) != 2 {
		t.Fatal(before)
	}
	must(t, os.Rename(filepath.Join(root, "a.txt"), filepath.Join(root, "c.txt")))
	must(t, os.Rename(filepath.Join(root, "b.txt"), filepath.Join(root, "d.txt")))
	out := runFileScan(t, e, req, FileScanCompleted)
	after := listScannedFiles(t, e, req)
	if out.AddedCount != 2 || out.DeletedCount != 2 || len(after) != 2 {
		t.Fatal(out, after)
	}
	for _, f := range after {
		if f.DocumentID == before[0].DocumentID || f.DocumentID == before[1].DocumentID {
			t.Fatal("ambiguous hash incorrectly reused a document ID", f)
		}
	}
}

func waitForFileVectorState(t *testing.T, e *Engine, req engine.FileSyncRequest, state string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; {
		items := listScannedFiles(t, e, req)
		if len(items) != 0 && !slices.ContainsFunc(items, func(item engine.FileEntry) bool { return item.VectorState != state }) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected vector state %s, got %+v", state, items)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestFileSyncCandidateBudget(t *testing.T) {
	e := openTest(t, nil)
	req := fileScanRequest(t)
	writeScannedFile(t, req.CanonicalPath, "old.txt", "retained")
	runFileScan(t, e, req, FileScanCompleted)
	must(t, os.Remove(filepath.Join(req.CanonicalPath, "old.txt")))
	for _, name := range []string{"a.txt", "b.txt", "c.txt", "d.txt", "e.txt", "f.txt"} {
		writeScannedFile(t, req.CanonicalPath, name, "\x00\xff")
	}
	writeScannedFile(t, req.CanonicalPath, "z.txt", "beyond budget")
	req.MaxFiles = 3
	out := runFileScan(t, e, req, FileScanPartialError)
	files := listScannedFiles(t, e, req)
	if !slices.Contains(out.ErrorDirs, "budget_max_files_exceeded") || out.ScannedCount != 0 ||
		out.SkippedCount != 3 || out.DeletedCount != 0 || len(files) != 1 || files[0].SourcePath != "old.txt" {
		t.Fatal(out, files)
	}
	req.MaxFiles, req.MaxFileBytes, req.MaxTotalBytes, req.Timeout = 99999, 99<<20, 999<<20, time.Hour
	clampFileSyncBudgets(&req)
	if req.MaxFiles != 5000 || req.MaxFileBytes != 1<<20 || req.MaxTotalBytes != 128<<20 || req.Timeout != 30*time.Second {
		t.Fatal(req.MaxFiles, req.MaxFileBytes, req.MaxTotalBytes, req.Timeout)
	}
}

type scanMutationReader struct {
	io.Reader
	mutate func()
}

func (r *scanMutationReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if r.mutate != nil {
		r.mutate()
		r.mutate = nil
	}
	return n, err
}

func TestFileSyncRejectsReadRace(t *testing.T) {
	for _, operation := range []string{"rewrite", "replace"} {
		t.Run(operation, func(t *testing.T) {
			e := openTest(t, nil)
			req := fileScanRequest(t)
			writeScannedFile(t, req.CanonicalPath, "old.txt", "keep me")
			runFileScan(t, e, req, FileScanCompleted)
			must(t, os.Remove(filepath.Join(req.CanonicalPath, "old.txt")))
			writeScannedFile(t, req.CanonicalPath, "race.txt", "original")

			root, err := os.OpenRoot(req.CanonicalPath)
			must(t, err)
			defer root.Close()
			out := engine.FileSyncResult{DatasetID: req.Scope.DatasetID, RootID: req.RootID}
			walk := fileWalk{ctx: t.Context(), req: req, out: &out}
			clampFileSyncBudgets(&walk.req)
			walk.readFile = func(root *os.Root, rel string, expected os.FileInfo, limit int64) ([]byte, int64, error) {
				f, err := root.Open(rel)
				if err != nil {
					return nil, 0, err
				}
				defer f.Close()
				r := &scanMutationReader{Reader: f, mutate: func() {
					if operation == "replace" {
						must(t, root.Rename(rel, "moved"))
					}
					writeScannedFile(t, req.CanonicalPath, rel, "modified size")
				}}
				return readVerifiedScanFile(root, rel, f, r, expected, limit)
			}
			walk.directory(root, ".")
			if !slices.Equal(out.ErrorDirs, []string{"race.txt"}) || len(walk.files) != 0 || out.ScannedCount != 0 {
				t.Fatal(out, walk.files)
			}
			out.Phase = string(FileScanPartialError)
			write(t, e, func(tx *sql.Tx) error {
				return e.commitFileScan(t.Context(), tx, walk.files, nil, req.CanonicalPath, &out, new(bool))
			})
			if entries := listScannedFiles(t, e, req); len(entries) != 1 || entries[0].SourcePath != "old.txt" || out.DeletedCount != 0 {
				t.Fatal(out, entries)
			}
		})
	}
}

func TestFileSyncReusesLegacyRoot(t *testing.T) {
	e := openTest(t, nil)
	req := fileScanRequest(t)
	writeScannedFile(t, req.CanonicalPath, "guide.txt", "store uses sqlite")
	first := runFileScan(t, e, req, FileScanCompleted)
	original := listScannedFiles(t, e, req)[0]
	write(t, e, func(tx *sql.Tx) error {
		return UpsertEntitiesAndEdgesTx(t.Context(), tx, req.Scope.DatasetID, original.DocumentID, original.ContentHash,
			[]EntityInput{{Name: "Store", Type: "Module"}, {Name: "SQLite", Type: "Component"}},
			[]EdgeInput{{Source: 0, Target: 1, Relationship: "uses", FactText: "store uses sqlite"}})
	})
	reattached := req
	reattached.RootID, reattached.BindingVersion = "dataset-derived-root", 2
	second := runFileScan(t, e, reattached, FileScanCompleted)
	after := listScannedFiles(t, e, req)[0]
	resolved, err := e.LookupFileRootID(t.Context(), req.Scope, req.CanonicalPath)
	must(t, err)
	var runs, sources, version int
	db := e.store.Reader()
	must(t, db.QueryRow("SELECT count(*) FROM file_scan_runs WHERE root_id=?", req.RootID).Scan(&runs))
	must(t, db.QueryRow("SELECT count(*) FROM edge_sources WHERE document_id=?", original.DocumentID).Scan(&sources))
	must(t, db.QueryRow("SELECT binding_version FROM project_content_roots WHERE root_id=?", req.RootID).Scan(&version))
	if first.RootID != second.RootID || second.Generation != first.Generation+1 || after.DocumentID != original.DocumentID ||
		runs != 2 || sources != 1 || version != 2 || resolved != req.RootID {
		t.Fatal(first, second, after, runs, sources, version)
	}
}

func TestFileSyncReadyBackfillRestarts(t *testing.T) {
	good := embedded("resume", 4)
	blocked := embedded("resume", 4)
	started, release := make(chan struct{}), make(chan struct{})
	blocked.call = func(text []string) ([][]float32, error) {
		if slices.Contains(text, "deferredword") {
			close(started)
			<-release
			return nil, ErrEmbedderUnavailable
		}
		return good.Embed(t.Context(), text)
	}
	e := openTest(t, blocked)
	req := fileScanRequest(t)
	writeScannedFile(t, req.CanonicalPath, "a.txt", "already indexed")
	runFileScan(t, e, req, FileScanCompleted)
	waitForFileVectorState(t, e, req, "indexed")
	writeScannedFile(t, req.CanonicalPath, "b.txt", "deferredword")
	writeScannedFile(t, req.CanonicalPath, "c.txt", strings.Repeat("nextbatch ", maxChunkRunes*64/10))
	done := make(chan error, 1)
	go func() {
		_, err := e.SyncFiles(t.Context(), req)
		done <- err
	}()
	within(t, started)
	select {
	case err := <-done:
		close(release)
		must(t, err)
	case <-time.After(time.Second):
		close(release)
		t.Fatal("file sync blocked on embedding")
	}
	for deadline := time.Now().Add(5 * time.Second); ; {
		items := listScannedFiles(t, e, req)
		if len(items) == 3 && items[0].VectorState == "indexed" && items[1].VectorState == "embed_unavailable" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(items)
		}
		time.Sleep(10 * time.Millisecond)
	}
	var pending int
	must(t, e.store.Reader().QueryRow("SELECT count(*) FROM chunks WHERE dataset_id=? AND vector_state='pending'", req.Scope.DatasetID).Scan(&pending))
	if pending == 0 {
		t.Fatal("expected the next embedding batch to remain pending")
	}
	var space string
	must(t, e.store.Reader().QueryRow("SELECT active_space_id FROM dataset_embedding_state WHERE dataset_id=? AND backfill_state='ready'", req.Scope.DatasetID).Scan(&space))
	must(t, e.Close())
	reopened := openSlice2(t, Config{DBPath: filepath.Join(e.path, NativeDBFilename), Embedder: good})
	waitForFileVectorState(t, reopened, req, "indexed")
	var after string
	must(t, reopened.store.Reader().QueryRow("SELECT active_space_id FROM dataset_embedding_state WHERE dataset_id=? AND backfill_state='ready'", req.Scope.DatasetID).Scan(&after))
	hits := rawFTSIDs(t, reopened, "deferredword")
	var neighbors []int64
	read(t, reopened, func(tx *sql.Tx) error {
		var err error
		neighbors, err = knn(t.Context(), tx, req.Scope.DatasetID, []float32{1, 0, 0, 0}, 100, "")
		return err
	})
	if after != space || len(hits) != 1 || !slices.Contains(neighbors, hits[0]) {
		t.Fatal(space, after, hits)
	}
}

func TestFileSyncMaxFilesBoundary(t *testing.T) {
	e := openTest(t, nil)
	req := fileScanRequest(t)
	root := req.CanonicalPath
	writeScannedFile(t, root, "old.txt", "previously indexed")
	runFileScan(t, e, req, FileScanCompleted)
	must(t, os.Remove(filepath.Join(root, "old.txt")))
	for _, name := range []string{"a.txt", "b.txt", "c.txt", "d.txt"} {
		writeScannedFile(t, root, name, name)
	}
	req.MaxFiles = 3
	partial := runFileScan(t, e, req, FileScanPartialError)
	files := listScannedFiles(t, e, req)
	if partial.ScannedCount != 3 || partial.DeletedCount != 0 ||
		!slices.Equal(partial.ErrorDirs, []string{"budget_max_files_exceeded"}) || len(files) != 4 ||
		!slices.ContainsFunc(files, func(f engine.FileEntry) bool { return f.SourcePath == "old.txt" }) {
		t.Fatal(partial, files)
	}

	opened, err := os.OpenRoot(root)
	must(t, err)
	defer opened.Close()
	var reads []string
	walk := fileWalk{ctx: t.Context(), req: req, out: &engine.FileSyncResult{}}
	walk.readFile = func(root *os.Root, name string, info os.FileInfo, limit int64) ([]byte, int64, error) {
		reads = append(reads, name)
		return readScanFile(root, name, info, limit)
	}
	walk.req.MaxFileBytes, walk.req.MaxTotalBytes = DefaultFileSyncMaxFile, DefaultFileSyncMaxTotal
	walk.directory(opened, ".")
	if !slices.Equal(reads, []string{"a.txt", "b.txt", "c.txt"}) {
		t.Fatalf("opened files = %v", reads)
	}

	must(t, os.Remove(filepath.Join(root, "d.txt")))
	complete := runFileScan(t, e, req, FileScanCompleted)
	files = listScannedFiles(t, e, req)
	if complete.ScannedCount != 3 || complete.DeletedCount != 1 || len(files) != 3 ||
		slices.ContainsFunc(files, func(f engine.FileEntry) bool { return f.SourcePath == "old.txt" }) {
		t.Fatal(complete, files)
	}
}

type fileSyncWriteStore struct {
	Store
	write func(context.Context, func(*sql.Tx) error) error
}

func (s fileSyncWriteStore) WithWriteTx(ctx context.Context, fn func(*sql.Tx) error) error {
	return s.write(ctx, fn)
}

func TestFileSyncBindingHeldDuringCancelledWrite(t *testing.T) {
	e := openTest(t, nil)
	req := fileScanRequest(t)
	writeScannedFile(t, req.CanonicalPath, "a.txt", "new content")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var holdCtx context.Context
	req.VerifyBinding = func(ctx context.Context) error {
		holdCtx = ctx
		return nil
	}
	store := e.store
	writes := 0
	publishRan := false
	e.store = fileSyncWriteStore{Store: store, write: func(ctx context.Context, fn func(*sql.Tx) error) error {
		writes++
		if writes != 2 {
			return store.WithWriteTx(ctx, fn)
		}
		err := store.WithWriteTx(ctx, func(tx *sql.Tx) error {
			if err := fn(tx); err != nil {
				return err
			}
			publishRan = true
			cancel()
			<-ctx.Done()
			if err := holdCtx.Err(); err != nil {
				t.Errorf("binding hold ended during publication: %v", err)
			}
			return ctx.Err()
		})
		if err := holdCtx.Err(); err != nil {
			t.Errorf("binding hold ended before the write returned: %v", err)
		}
		return err
	}}
	out, err := e.SyncFiles(ctx, req)
	must(t, err)
	if !publishRan || !out.OK || out.Phase != "cancelled" || len(listScannedFiles(t, e, req)) != 0 {
		t.Fatalf("publish ran = %v, scan = %+v", publishRan, out)
	}
	if holdCtx.Err() != context.Canceled {
		t.Fatalf("binding hold after sync = %v", holdCtx.Err())
	}
}

func TestFileSyncExcludesRegisteredChildDirectory(t *testing.T) {
	e := openTest(t, nil)
	req := fileScanRequest(t)
	writeScannedFile(t, req.CanonicalPath, "root.txt", "parent")
	writeScannedFile(t, req.CanonicalPath, "apps/public.txt", "sibling")
	writeScannedFile(t, req.CanonicalPath, "apps/secret/nested/private.txt", "child")
	req.ExcludedPaths = []string{filepath.Join(req.CanonicalPath, "apps", "secret")}
	out := runFileScan(t, e, req, FileScanCompleted)
	files := listScannedFiles(t, e, req)
	if out.SkippedCount != 1 || len(files) != 2 || files[0].SourcePath != "apps/public.txt" || files[1].SourcePath != "root.txt" {
		t.Fatal(out, files)
	}
}

func TestFileSyncDiscardedReadsSpendBudget(t *testing.T) {
	req := fileScanRequest(t)
	req.MaxFiles, req.MaxFileBytes, req.MaxTotalBytes = 10, 8, 15
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		writeScannedFile(t, req.CanonicalPath, name, "1234567")
	}
	root, err := os.OpenRoot(req.CanonicalPath)
	must(t, err)
	defer root.Close()
	out := engine.FileSyncResult{}
	walk := fileWalk{ctx: t.Context(), req: req, out: &out}
	walk.readFile = func(root *os.Root, name string, expected os.FileInfo, limit int64) ([]byte, int64, error) {
		f, err := root.Open(name)
		if err != nil {
			return nil, 0, err
		}
		defer f.Close()
		reader := &scanMutationReader{Reader: io.LimitReader(f, expected.Size()), mutate: func() {
			writeScannedFile(t, req.CanonicalPath, name, "12345678")
		}}
		return readVerifiedScanFile(root, name, f, reader, expected, limit)
	}
	walk.directory(root, ".")
	want := []string{"a.txt", "b.txt", "budget_max_bytes_exceeded"}
	if walk.bytes != 14 || !walk.stopped || len(walk.files) != 0 || !slices.Equal(out.ErrorDirs, want) {
		t.Fatal(walk.bytes, walk.stopped, out)
	}
}

func TestFileSyncRenameReindexesFilename(t *testing.T) {
	e := openTest(t, embedded("file", 4))
	req := fileScanRequest(t)
	writeScannedFile(t, req.CanonicalPath, "firstlabel.txt", "unchanged body")
	runFileScan(t, e, req, FileScanCompleted)
	waitForFileVectorState(t, e, req, "indexed")
	original := listScannedFiles(t, e, req)[0]
	ds := req.Scope.DatasetID
	write(t, e, func(tx *sql.Tx) error {
		entities := []EntityInput{{Name: "Store", Type: "component"}, {Name: "Index", Type: "component"}}
		edges := []EdgeInput{{Source: 0, Target: 1, Relationship: "uses", FactText: "index provenance"}}
		return UpsertEntitiesAndEdgesTx(t.Context(), tx, ds, original.DocumentID, original.ContentHash, entities, edges)
	})
	search := func(query string) []engine.SearchHit {
		t.Helper()
		result, err := e.Search(t.Context(), engine.SearchRequest{Scopes: []engine.Scope{req.Scope}, Query: query, Mode: engine.SearchModeGraph})
		must(t, err)
		return result.Hits
	}
	if hits := search("firstlabel"); len(hits) != 1 {
		t.Fatal(hits)
	}
	must(t, os.Rename(filepath.Join(req.CanonicalPath, "firstlabel.txt"), filepath.Join(req.CanonicalPath, "nextlabel.txt")))
	runFileScan(t, e, req, FileScanCompleted)
	waitForFileVectorState(t, e, req, "indexed")
	hits := search("nextlabel")
	var sources int
	must(t, e.store.Reader().QueryRow("SELECT count(*) FROM edge_sources WHERE document_id=? AND content_hash=?", original.DocumentID, original.ContentHash).Scan(&sources))
	if len(search("firstlabel")) != 0 || len(hits) != 1 || hits[0].Title != "nextlabel.txt" || hits[0].DocumentID != original.DocumentID || sources != 1 {
		t.Fatal(hits, original, sources)
	}
}

func TestCatalogFilePipelineStatus(t *testing.T) {
	e := openTest(t, nil)
	req := fileScanRequest(t)
	want := map[string]string{
		"extracted": "DATA_ITEM_PROCESSING_COMPLETED", "not_requested": "not_applicable",
		"stale": "pending", "queued": "pending", "failed": "pending",
	}
	for state := range want {
		writeScannedFile(t, req.CanonicalPath, state+".txt", state)
	}
	runFileScan(t, e, req, FileScanCompleted)
	for state := range want {
		execSQL(t, e, "UPDATE documents SET extract_state=? WHERE source_path=?", state, state+".txt")
	}
	snap, err := e.SnapshotCatalog(t.Context(), []engine.CatalogDatasetTarget{{DatasetID: req.Scope.DatasetID}}, engine.CatalogSnapshotOptions{})
	must(t, err)
	if len(snap.Datasets) != 1 || len(snap.Datasets[0].Docs) != len(want) {
		t.Fatal(snap)
	}
	for _, doc := range snap.Datasets[0].Docs {
		if doc.PipelineStatus != want[strings.TrimSuffix(doc.DocLabel, ".txt")] {
			t.Fatal(doc)
		}
	}
}

func TestFileSyncPartialRevokesExcludedFiles(t *testing.T) {
	e := openTest(t, nil)
	req := fileScanRequest(t)
	for _, name := range []string{"a.txt", "child/secret.txt", "z-sibling.txt"} {
		writeScannedFile(t, req.CanonicalPath, name, name)
	}
	runFileScan(t, e, req, FileScanCompleted)
	var child engine.FileEntry
	for _, f := range listScannedFiles(t, e, req) {
		if f.SourcePath == "child/secret.txt" {
			child = f
		}
	}
	write(t, e, func(tx *sql.Tx) error {
		return UpsertEntitiesAndEdgesTx(t.Context(), tx, req.Scope.DatasetID, child.DocumentID, child.ContentHash,
			[]EntityInput{{Name: "Child", Type: "component"}, {Name: "Secret", Type: "component"}},
			[]EdgeInput{{Source: 0, Target: 1, Relationship: "uses", FactText: "hidden provenance"}})
	})
	req.MaxFiles = 1
	req.ExcludedPaths = []string{filepath.Join(req.CanonicalPath, "child")}
	out := runFileScan(t, e, req, FileScanPartialError)
	files := listScannedFiles(t, e, req)
	if out.DeletedCount != 1 || len(files) != 2 || files[1].SourcePath != "z-sibling.txt" {
		t.Fatal(out, files)
	}
	var chunks, sources int
	must(t, e.store.Reader().QueryRow("SELECT count(*) FROM chunks WHERE document_id=?", child.DocumentID).Scan(&chunks))
	must(t, e.store.Reader().QueryRow("SELECT count(*) FROM edge_sources WHERE document_id=?", child.DocumentID).Scan(&sources))
	if chunks != 0 || sources != 0 {
		t.Fatalf("excluded document retained %d chunks and %d graph sources", chunks, sources)
	}
}

func TestFileSyncExclusionUsesDirectoryIdentity(t *testing.T) {
	for _, tc := range []struct{ name, parent, alias string }{
		{"unicode", "caf\u00e9", "cafe\u0301"},
		{"case", "Parent", "parent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := openTest(t, nil)
			req := fileScanRequest(t)
			base := req.CanonicalPath
			req.CanonicalPath = filepath.Join(base, tc.parent)
			writeScannedFile(t, req.CanonicalPath, "child/private.txt", "private")
			alias := filepath.Join(base, tc.alias)
			if _, err := os.Stat(alias); os.IsNotExist(err) {
				writeScannedFile(t, alias, "child/other.txt", "other project")
			} else {
				must(t, err)
			}
			parentInfo, err := os.Stat(req.CanonicalPath)
			must(t, err)
			aliasInfo, err := os.Stat(alias)
			must(t, err)
			runFileScan(t, e, req, FileScanCompleted)
			req.ExcludedPaths = []string{filepath.Join(alias, "child")}
			out := runFileScan(t, e, req, FileScanCompleted)
			want := 0
			if os.SameFile(parentInfo, aliasInfo) {
				want = 1
			}
			if out.SkippedCount != want || out.DeletedCount != want || len(listScannedFiles(t, e, req)) != 1-want {
				t.Fatal(out, want)
			}
		})
	}
}

func TestFileSyncFormatChangingRename(t *testing.T) {
	e := openTest(t, embedded("file", 4))
	req := fileScanRequest(t)
	writeScannedFile(t, req.CanonicalPath, "notes.txt", "# First\n\nalpha body\n\n# Second\n\nbeta body")
	runFileScan(t, e, req, FileScanCompleted)
	waitForFileVectorState(t, e, req, "indexed")
	original := listScannedFiles(t, e, req)[0]
	write(t, e, func(tx *sql.Tx) error {
		return UpsertEntitiesAndEdgesTx(t.Context(), tx, req.Scope.DatasetID, original.DocumentID, original.ContentHash,
			[]EntityInput{{Name: "Store", Type: "component"}, {Name: "Index", Type: "component"}},
			[]EdgeInput{{Source: 0, Target: 1, Relationship: "uses", FactText: "index provenance"}})
	})
	var plainChunks int
	must(t, e.store.Reader().QueryRow("SELECT count(*) FROM chunks WHERE document_id=?", original.DocumentID).Scan(&plainChunks))
	if plainChunks != 1 {
		t.Fatal(plainChunks)
	}
	must(t, os.Rename(filepath.Join(req.CanonicalPath, "notes.txt"), filepath.Join(req.CanonicalPath, "notes.md")))
	runFileScan(t, e, req, FileScanCompleted)
	waitForFileVectorState(t, e, req, "indexed")
	files := listScannedFiles(t, e, req)
	if len(files) != 1 || files[0].DocumentID != original.DocumentID || files[0].SourcePath != "notes.md" {
		t.Fatal(files)
	}
	var sources int
	must(t, e.store.Reader().QueryRow("SELECT count(*) FROM edge_sources WHERE document_id=? AND content_hash=?", original.DocumentID, original.ContentHash).Scan(&sources))
	if sources != 1 {
		t.Fatal(sources)
	}
	rows, err := e.store.Reader().Query(`SELECT c.heading_path FROM chunks_fts JOIN chunks c ON c.id=chunks_fts.rowid
		WHERE chunks_fts MATCH 'notes' AND c.document_id=? AND c.title='notes.md' ORDER BY c.chunk_index`, original.DocumentID)
	must(t, err)
	headings, err := collectRows(rows, func(row *sql.Rows) (string, error) {
		var heading string
		err := row.Scan(&heading)
		return heading, err
	})
	must(t, err)
	if !slices.Equal(headings, []string{"First", "Second"}) {
		t.Fatal(headings)
	}
}

func TestFileSyncStoreVerificationKeepsLocks(t *testing.T) {
	const probePath = "MEMLANE_TEST_SQLITE_LOCK_PATH"
	if path := os.Getenv(probePath); path != "" {
		for _, suffix := range []string{"", "-wal", "-shm"} {
			f, err := os.Open(path + suffix)
			if err != nil {
				t.Fatal(err)
			}
			lock := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: 0, Start: 0, Len: 1}
			err = syscall.FcntlFlock(f.Fd(), syscall.F_GETLK, &lock)
			f.Close()
			if err != nil || lock.Type != syscall.F_WRLCK {
				t.Fatalf("%s lock was released: %+v, %v", suffix, lock, err)
			}
		}
		return
	}

	path := filepath.Join(t.TempDir(), "database")
	store, err := OpenStore(t.Context(), path, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	mainInfo, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		info, err := os.Lstat(path + suffix)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("%s permissions: %v, %v", suffix, info, err)
		}
		f, err := os.OpenFile(path+suffix, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		lock := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: 0, Start: 0, Len: 1}
		if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lock); err != nil {
			t.Fatal(err)
		}
	}
	if err := verifySQLiteFiles(path, mainInfo); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestFileSyncStoreVerificationKeepsLocks$")
	cmd.Env = append(os.Environ(), probePath+"="+path)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("lock probe: %v\n%s", err, output)
	}
}

func TestFileSyncStoreRejectsSQLiteSymlinks(t *testing.T) {
	for _, suffix := range []string{"", "-wal", "-shm"} {
		t.Run("database"+suffix, func(t *testing.T) {
			dir := t.TempDir()
			target, path := filepath.Join(dir, "target"), filepath.Join(dir, "database")
			must(t, os.WriteFile(target, []byte("untouched"), 0o644))
			must(t, os.Chmod(target, 0o644))
			must(t, os.Symlink(target, path+suffix))
			if store, err := OpenStore(t.Context(), path, 1); err == nil {
				store.Close()
				t.Fatal("opened a database with a symlink")
			}
			info, err := os.Stat(target)
			must(t, err)
			data, err := os.ReadFile(target)
			must(t, err)
			if info.Mode().Perm() != 0o644 || string(data) != "untouched" {
				t.Fatalf("symlink target changed: %v %q", info.Mode(), data)
			}
		})
	}
}
