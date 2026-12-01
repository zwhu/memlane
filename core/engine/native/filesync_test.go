package native

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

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
	rename := runFileScan(t, e, req, FileScanCompleted)
	moved := listScannedFiles(t, e, req)[1]
	if rename.AddedCount+rename.UpdatedCount+rename.DeletedCount != 0 || moved.DocumentID != a.DocumentID || moved.SourcePath != "z.md" ||
		moved.ExtractState != "extracted" || !slices.Equal(rawFTSIDs(t, e, "stalevectorword"), original) ||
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
	started, release := make(chan struct{}), make(chan struct{})
	req.VerifyBinding = func(ctx context.Context) error {
		close(started)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	done := make(chan error, 1)
	go func() {
		_, err := e.SyncFiles(t.Context(), req)
		done <- err
	}()
	within(t, started)
	defer close(release)
	_, err := e.SyncFiles(t.Context(), req)
	var conflict *engine.EngineError
	if !errors.As(err, &conflict) || conflict.Code != "file_sync_already_active" {
		t.Fatal(err)
	}
	closeDone := make(chan error, 1)
	go func() { closeDone <- e.Close() }()
	within(t, e.bgCtx.Done())
	select {
	case err := <-closeDone:
		t.Fatalf("Close returned while a scan was active: %v", err)
	default:
	}
	release <- struct{}{}
	must(t, within(t, done))
	must(t, within(t, closeDone))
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
