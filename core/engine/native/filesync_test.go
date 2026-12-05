package native

import (
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/engine"
)

func fileScanRequest(t *testing.T) engine.FileSyncRequest {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	return engine.FileSyncRequest{Scope: engine.Scope{DatasetID: "d"}, RootID: "source", CanonicalPath: root, BindingVersion: 1}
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

func TestFileSyncCandidateBudget(t *testing.T) {
	e, _ := openV30Test(t, nil)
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
			e, _ := openV30Test(t, nil)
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
				return e.v30CommitFileScan(t.Context(), tx, walk.files, nil, req.CanonicalPath, nil, &out)
			})
			if entries := listScannedFiles(t, e, req); len(entries) != 1 || entries[0].SourcePath != "old.txt" || out.DeletedCount != 0 {
				t.Fatal(out, entries)
			}
		})
	}
}

func TestFileSyncMaxFilesBoundary(t *testing.T) {
	e, _ := openV30Test(t, nil)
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

func TestFileSyncExcludesRegisteredChildDirectory(t *testing.T) {
	e, _ := openV30Test(t, nil)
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

func TestFileSyncExclusionUsesDirectoryIdentity(t *testing.T) {
	for _, tc := range []struct{ name, parent, alias string }{
		{"unicode", "caf\u00e9", "cafe\u0301"},
		{"case", "Parent", "parent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, _ := openV30Test(t, nil)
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
