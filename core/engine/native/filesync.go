package native

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/zwhu/memlane/core/engine"
)

var _ engine.FileSyncer = (*Engine)(nil)

type scannedFile struct {
	path, body, hash string
	mtime            time.Time
	chunks           []ChunkRecord
	prepared         bool
}

type indexedFile struct {
	id, hash, path string
	mtime          int64
}

func (e *Engine) beginFileScan(key [2]string) (func(), error) {
	e.bgMu.Lock()
	defer e.bgMu.Unlock()
	if e.bgCtx.Err() != nil {
		return nil, ErrEngineClosed
	}
	if _, exists := e.fileScans[key]; exists {
		return nil, &engine.EngineError{StatusCode: 409, Code: "file_sync_already_active", Message: "file sync already active", Err: engine.ErrConflict}
	}
	if e.fileScans == nil {
		e.fileScans = make(map[[2]string]struct{})
	}
	e.fileScans[key] = struct{}{}
	e.bgWG.Add(1)
	return func() {
		e.bgMu.Lock()
		delete(e.fileScans, key)
		e.bgMu.Unlock()
		e.bgWG.Done()
	}, nil
}

func (e *Engine) SyncFiles(ctx context.Context, req engine.FileSyncRequest) (engine.FileSyncResult, error) {
	var out engine.FileSyncResult
	ds := req.Scope.DatasetID
	if strings.TrimSpace(ds) == "" || strings.TrimSpace(req.RootID) == "" || !filepath.IsAbs(req.CanonicalPath) {
		return out, engine.ErrInvalidArgument
	}
	if slices.Contains(strings.Split(req.CanonicalPath, string(filepath.Separator)), "..") {
		return out, engine.ErrPathDenied
	}
	req.CanonicalPath = filepath.Clean(req.CanonicalPath)
	resolved, err := filepath.EvalSymlinks(req.CanonicalPath)
	// macOS exposes /tmp and /var through system aliases.
	if err != nil || (resolved != req.CanonicalPath && !systemFileAlias(req.CanonicalPath, resolved)) {
		return out, engine.ErrPathDenied
	}
	check, err := os.OpenFile(req.CanonicalPath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err != nil {
		return out, engine.ErrPathDenied
	}
	defer check.Close()
	info, err := check.Stat()
	if err != nil {
		return out, engine.ErrPathDenied
	}
	end, err := e.beginFileScan([2]string{ds, req.CanonicalPath})
	if err != nil {
		return out, err
	}
	defer end()
	// The directory suffix prevents a replacement FIFO from blocking OpenRoot.
	root, err := os.OpenRoot(req.CanonicalPath + string(filepath.Separator) + ".")
	if err != nil {
		return out, engine.ErrPathDenied
	}
	defer root.Close()
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) || verifyScanRoot(req.CanonicalPath, opened) != nil {
		return out, engine.ErrPathDenied
	}

	clampFileSyncBudgets(&req)
	workCtx, cancel := context.WithTimeout(ctx, req.Timeout)
	defer cancel()
	stop := context.AfterFunc(e.bgCtx, cancel)
	defer stop()

	out = engine.FileSyncResult{
		ScanID: uuid.NewString(), DatasetID: ds, RootID: req.RootID,
		StartedAt: nowText(), EmbeddingEgress: "disabled",
	}
	// Even a pre-cancelled caller receives a terminal scan receipt.
	startCtx, cancelStart := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	err = e.store.WithWriteTx(startCtx, func(tx *sql.Tx) error { return e.startFileScan(startCtx, tx, req, &out) })
	cancelStart()
	if err != nil {
		return engine.FileSyncResult{}, err
	}

	req.RootID = out.RootID
	var previous map[string]indexedFile
	err = e.store.WithReadTx(workCtx, func(tx *sql.Tx) error {
		var err error
		previous, err = e.activeIndexedFiles(workCtx, tx, ds, req.RootID, "file")
		return err
	})
	walk := fileWalk{ctx: workCtx, req: req, out: &out, previous: previous, readFile: readScanFile, exclusions: scanExclusions(req, opened, resolved)}
	if err == nil {
		walk.directory(root, ".")
	} else if workCtx.Err() == nil {
		out.ErrorDirs = append(out.ErrorDirs, ".")
	}

	finish := func(phase FileScanPhase) error {
		out.Phase, out.FinishedAt = string(phase), nowText()
		finishCtx, cancelFinish := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancelFinish()
		return e.store.WithWriteTx(finishCtx, func(tx *sql.Tx) error { return e.finishFileScan(finishCtx, tx, out) })
	}
	cancelled := func() (engine.FileSyncResult, error) {
		err := finish(FileScanCancelled)
		out.OK = err == nil
		return out, err
	}
	bindingErr := workCtx.Err()
	if bindingErr == nil {
		bindingErr = verifyScanRoot(req.CanonicalPath, opened)
	}
	holdCtx, releaseHold := context.WithCancel(context.Background())
	defer releaseHold()
	if bindingErr == nil && req.VerifyBinding != nil {
		stopBridge := context.AfterFunc(workCtx, releaseHold)
		bindingErr = req.VerifyBinding(holdCtx)
		// Cancellation can interrupt lock acquisition, but the hold must
		// survive publication and any rollback.
		stopped := stopBridge()
		if !stopped || workCtx.Err() != nil {
			releaseHold()
			return cancelled()
		}
		if bindingErr == nil {
			bindingErr = verifyScanRoot(req.CanonicalPath, opened)
		}
	}
	if workCtx.Err() != nil {
		releaseHold()
		return cancelled()
	}
	if bindingErr != nil {
		releaseHold()
		err := finish(FileScanAbortedUnbind)
		return out, errors.Join(engine.ErrConflict, err)
	}

	base := out
	out.Phase = string(FileScanCompleted)
	if len(out.ErrorDirs) > 0 {
		out.Phase = string(FileScanPartialError)
	}
	insertedChunks, revived := false, false
	err = e.store.WithWriteTx(workCtx, func(tx *sql.Tx) error {
		if err := e.commitFileScan(workCtx, tx, walk.files, walk.exclusions, req.CanonicalPath, opened, &out, &insertedChunks, &revived); err != nil {
			return err
		}
		out.FinishedAt = nowText()
		return e.finishFileScan(workCtx, tx, out)
	})
	if err != nil {
		out = base
		if workCtx.Err() != nil {
			return cancelled()
		}
		out.ErrorDirs = append(out.ErrorDirs, "commit_failed")
		err = errors.Join(err, finish(FileScanPartialError))
		return out, err
	}
	cancel()
	out.OK = true
	_ = insertedChunks
	_ = revived
	return out, nil
}

func clampFileSyncBudgets(req *engine.FileSyncRequest) {
	if req.MaxFiles <= 0 || req.MaxFiles > DefaultFileSyncMaxFiles {
		req.MaxFiles = DefaultFileSyncMaxFiles
	}
	if req.MaxFileBytes <= 0 || req.MaxFileBytes > DefaultFileSyncMaxFile {
		req.MaxFileBytes = DefaultFileSyncMaxFile
	}
	if req.MaxTotalBytes <= 0 || req.MaxTotalBytes > DefaultFileSyncMaxTotal {
		req.MaxTotalBytes = DefaultFileSyncMaxTotal
	}
	if req.Timeout <= 0 || req.Timeout > DefaultFileSyncTimeout {
		req.Timeout = DefaultFileSyncTimeout
	}
}

func systemFileAlias(path, resolved string) bool {
	return resolved == alternateSystemPath(path) && resolved == "/private"+path
}

func alternateSystemPath(path string) string {
	unprefixed := strings.TrimPrefix(path, "/private")
	for _, prefix := range []string{"/tmp", "/var", "/etc"} {
		if unprefixed == prefix || strings.HasPrefix(unprefixed, prefix+"/") {
			if unprefixed != path {
				return unprefixed
			}
			return "/private" + path
		}
	}
	return path
}

func verifyScanRoot(path string, opened os.FileInfo) error {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || (resolved != path && !systemFileAlias(path, resolved)) {
		return engine.ErrPathDenied
	}
	current, err := os.Lstat(path)
	if err != nil || !current.IsDir() || !os.SameFile(current, opened) {
		return engine.ErrPathDenied
	}
	return nil
}

func (e *Engine) startFileScan(ctx context.Context, tx *sql.Tx, req engine.FileSyncRequest, out *engine.FileSyncResult) error {
	if e.unified {
		return v30StartFileScan(ctx, tx, req, out)
	}
	ds := out.DatasetID
	if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO datasets(id,name,kind,protected,created_at) VALUES(?,?,'project',0,?)", ds, ds, out.StartedAt); err != nil {
		return err
	}
	err := tx.QueryRowContext(ctx, `INSERT INTO project_content_roots(root_id,dataset_id,canonical_path,binding_version,state,updated_at)
		VALUES(?,?,?,?,'active',?) ON CONFLICT(dataset_id,canonical_path) DO UPDATE SET binding_version=excluded.binding_version,state='active',updated_at=excluded.updated_at
		ON CONFLICT(root_id) DO NOTHING RETURNING root_id`,
		req.RootID, ds, req.CanonicalPath, req.BindingVersion, out.StartedAt).Scan(&out.RootID)
	if isMissing(err) {
		return engine.ErrConflict
	}
	if err != nil {
		return err
	}
	return tx.QueryRowContext(ctx, `INSERT INTO file_scan_runs(scan_id,dataset_id,root_id,generation,phase,started_at)
		SELECT ?,?,?,COALESCE(MAX(generation),0)+1,'running',? FROM file_scan_runs WHERE dataset_id=? AND root_id=? RETURNING generation`,
		out.ScanID, ds, out.RootID, out.StartedAt, ds, out.RootID).Scan(&out.Generation)
}

func (e *Engine) finishFileScan(ctx context.Context, tx *sql.Tx, out engine.FileSyncResult) error {
	if e.unified {
		return v30FinishFileScan(ctx, tx, out)
	}
	dirs := out.ErrorDirs
	if dirs == nil {
		dirs = []string{}
	}
	var result sql.Result
	var err error
	if out.Phase == string(FileScanCancelled) {
		result, err = tx.ExecContext(ctx, `UPDATE file_scan_runs SET phase='cancelled',scanned_count=?,skipped_count=?,error_dirs_json=?,finished_at=?
		WHERE scan_id=? AND phase='running'`, out.ScannedCount, out.SkippedCount, jsonList(dirs), out.FinishedAt, out.ScanID)
	} else {
		result, err = tx.ExecContext(ctx, `UPDATE file_scan_runs SET phase=?,scanned_count=?,added_count=?,updated_count=?,deleted_count=?,skipped_count=?,error_dirs_json=?,finished_at=?
		WHERE scan_id=? AND phase='running'`, out.Phase, out.ScannedCount, out.AddedCount, out.UpdatedCount, out.DeletedCount,
			out.SkippedCount, jsonList(dirs), out.FinishedAt, out.ScanID)
	}
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		return errors.Join(engine.ErrConflict, err)
	}
	return nil
}

func (e *Engine) activeIndexedFiles(ctx context.Context, tx *sql.Tx, ds, rootID, kind string) (map[string]indexedFile, error) {
	if e.unified {
		return v30IndexedFiles(ctx, tx, ds, rootID, kind)
	}
	rows, err := tx.QueryContext(ctx, `SELECT source_path,id,content_hash,source_mtime_ns FROM documents
		WHERE dataset_id=? AND root_id=? AND kind=? AND lifecycle_state='active'`, ds, rootID, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	files := make(map[string]indexedFile)
	for rows.Next() {
		var f indexedFile
		if err := rows.Scan(&f.path, &f.id, &f.hash, &f.mtime); err != nil {
			return nil, err
		}
		files[f.path] = f
	}
	return files, rows.Err()
}

type fileWalk struct {
	ctx            context.Context
	req            engine.FileSyncRequest
	out            *engine.FileSyncResult
	previous       map[string]indexedFile
	files          []scannedFile
	bytes          int64
	stopped        bool
	attemptedFiles int
	exclusions     []scanExclusion
	readFile       func(*os.Root, string, os.FileInfo, int64) ([]byte, int64, error)
	codeIndex      bool
}

type scanExclusion struct {
	rel  string
	info os.FileInfo
}

func isDescendantDir(rootInfo os.FileInfo, candidate string) (os.FileInfo, bool) {
	if rootInfo == nil {
		return nil, false
	}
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

func exactRelIfInside(root, path string) string {
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return ""
	}
	return filepath.ToSlash(rel)
}

func scanExclusions(req engine.FileSyncRequest, rootInfo os.FileInfo, alternateRoot string) []scanExclusion {
	var exclusions []scanExclusion
	for _, path := range req.ExcludedPaths {
		rel := exactRelIfInside(req.CanonicalPath, path)
		if rel == "" && alternateRoot != req.CanonicalPath {
			rel = exactRelIfInside(alternateRoot, path)
		}
		if rel == "" {
			rel = exactRelIfInside(req.CanonicalPath, alternateSystemPath(path))
		}
		if info, ok := isDescendantDir(rootInfo, path); ok {
			exclusions = append(exclusions, scanExclusion{rel, info})
		} else if _, err := os.Stat(path); rel != "" && err != nil {
			exclusions = append(exclusions, scanExclusion{rel: rel})
		}
	}
	return exclusions
}

func matchesExcludedRel(rel string, excluded scanExclusion) bool {
	return excluded.rel != "" && (rel == excluded.rel || strings.HasPrefix(rel, excluded.rel+"/"))
}

func (w *fileWalk) isExcluded(rel string, expected os.FileInfo) bool {
	for _, excluded := range w.exclusions {
		if excluded.info != nil && os.SameFile(excluded.info, expected) ||
			excluded.info == nil && matchesExcludedRel(rel, excluded) {
			return true
		}
	}
	return false
}

func isExcludedFilePath(relPath, canonicalRoot string, rootInfo os.FileInfo, exclusions []scanExclusion) bool {
	for _, excluded := range exclusions {
		if matchesExcludedRel(relPath, excluded) {
			return true
		}
	}
	for dir := filepath.Dir(filepath.Join(canonicalRoot, filepath.FromSlash(relPath))); dir != canonicalRoot; dir = filepath.Dir(dir) {
		if info, err := os.Stat(dir); err == nil {
			if rootInfo != nil && os.SameFile(rootInfo, info) {
				break
			}
			for _, excluded := range exclusions {
				if excluded.info != nil && os.SameFile(info, excluded.info) {
					return true
				}
			}
		}
		if filepath.Dir(dir) == dir {
			break
		}
	}
	return false
}

func (w *fileWalk) directory(root *os.Root, rel string) {
	if w.stopped || w.ctx.Err() != nil {
		return
	}
	dir, err := root.OpenFile(".", os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err != nil {
		w.out.ErrorDirs = append(w.out.ErrorDirs, rel)
		return
	}
	entries, err := dir.ReadDir(-1)
	dir.Close()
	if err != nil {
		w.out.ErrorDirs = append(w.out.ErrorDirs, rel)
		return
	}
	slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	for _, entry := range entries {
		if w.stopped || w.ctx.Err() != nil {
			return
		}
		name := entry.Name()
		if !filepath.IsLocal(name) || name == "." || name == ".." || !utf8.ValidString(name) {
			w.out.SkippedCount++
			continue
		}
		child := filepath.Join(rel, name)
		info, err := root.Lstat(name)
		if err != nil {
			w.out.ErrorDirs = append(w.out.ErrorDirs, child)
			continue
		}
		switch {
		case info.IsDir():
			w.subdirectory(root, child, name, info)
		case info.Mode().IsRegular():
			w.file(root, child, name, info)
		default:
			w.out.SkippedCount++
		}
	}
}

func (w *fileWalk) subdirectory(parent *os.Root, rel, name string, expected os.FileInfo) {
	if w.isExcluded(rel, expected) {
		w.out.SkippedCount++
		return
	}
	switch name {
	case ".git", "node_modules", "build", ".local", ".venv", "venv", "dist", "vendor", ".cache", "__pycache__", ".next", "target":
		w.out.SkippedCount++
		return
	}
	check, err := parent.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err != nil {
		w.out.ErrorDirs = append(w.out.ErrorDirs, rel)
		return
	}
	defer check.Close()
	checked, err := check.Stat()
	if err != nil || !os.SameFile(expected, checked) || !sameScanEntry(parent, name, expected) {
		w.out.ErrorDirs = append(w.out.ErrorDirs, rel)
		return
	}
	root, err := parent.OpenRoot(name + string(filepath.Separator) + ".")
	if err != nil {
		w.out.ErrorDirs = append(w.out.ErrorDirs, rel)
		return
	}
	defer root.Close()
	info, err := root.Stat(".")
	if err != nil || !os.SameFile(expected, info) || !sameScanEntry(parent, name, expected) {
		w.out.ErrorDirs = append(w.out.ErrorDirs, rel)
		return
	}
	if _, err := root.Lstat(".git"); err == nil {
		w.out.SkippedCount++
	} else if !errors.Is(err, fs.ErrNotExist) {
		w.out.ErrorDirs = append(w.out.ErrorDirs, rel)
	} else {
		first := len(w.files)
		w.directory(root, rel)
		if !sameScanEntry(parent, name, expected) {
			w.out.ErrorDirs = append(w.out.ErrorDirs, rel)
			w.out.ScannedCount -= len(w.files) - first
			w.files = w.files[:first]
		}
	}
}

func sameScanEntry(root *os.Root, name string, expected os.FileInfo) bool {
	current, err := root.Lstat(name)
	return err == nil && current.Mode()&os.ModeSymlink == 0 && os.SameFile(expected, current)
}

func markdownFile(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".md", ".mdx", ".markdown":
		return true
	}
	return false
}

func textFile(name string) bool {
	if markdownFile(name) || name == "Makefile" || name == "Dockerfile" || strings.HasSuffix(strings.ToLower(name), ".env.example") {
		return true
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".txt", ".rst", ".go", ".py", ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs", ".json", ".yaml", ".yml", ".toml", ".sql",
		".sh", ".zsh", ".bash", ".rs", ".java", ".kt", ".swift", ".c", ".h", ".cpp", ".hpp", ".rb", ".css", ".scss", ".html", ".xml":
		return true
	}
	return false
}

func (w *fileWalk) stopBudget(reason string) {
	w.out.ErrorDirs = append(w.out.ErrorDirs, reason)
	w.stopped = true
}

func (w *fileWalk) file(root *os.Root, rel, name string, info os.FileInfo) {
	if w.attemptedFiles >= w.req.MaxFiles {
		w.stopBudget("budget_max_files_exceeded")
		return
	}
	w.attemptedFiles++
	supported := textFile(name)
	if !supported || info.Size() > w.req.MaxFileBytes {
		w.out.SkippedCount++
		return
	}
	remaining := w.req.MaxTotalBytes - w.bytes
	if info.Size() > remaining {
		w.stopBudget("budget_max_bytes_exceeded")
		return
	}
	// Allow an oversize probe byte only when the total budget can pay for it.
	raw, readBytes, err := w.readFile(root, name, info, min(w.req.MaxFileBytes+1, remaining))
	w.bytes += readBytes
	if w.bytes > w.req.MaxTotalBytes {
		w.stopBudget("budget_max_bytes_exceeded")
		return
	}
	if err != nil {
		w.out.ErrorDirs = append(w.out.ErrorDirs, rel)
		return
	}
	size := int64(len(raw))
	if size > w.req.MaxFileBytes {
		w.out.SkippedCount++
		return
	}
	if size > remaining {
		w.stopBudget("budget_max_bytes_exceeded")
		return
	}
	if !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
		w.out.SkippedCount++
		return
	}
	w.out.ScannedCount++
	f := scannedFile{path: rel, body: string(raw), mtime: info.ModTime()}
	f.hash = contentHash(f.body)
	old := w.previous[rel]
	if old.hash != f.hash {
		f.chunks = splitFileChunks(f.path, f.body)
		f.prepared = true
	}
	w.files = append(w.files, f)
}

func readScanFile(root *os.Root, rel string, expected os.FileInfo, limit int64) ([]byte, int64, error) {
	f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	return readVerifiedScanFile(root, rel, f, f, expected, limit)
}

func readVerifiedScanFile(root *os.Root, rel string, f *os.File, reader io.Reader, expected os.FileInfo, limit int64) ([]byte, int64, error) {
	preStat, err := f.Stat()
	if err != nil || !preStat.Mode().IsRegular() || !os.SameFile(expected, preStat) || !sameScanEntry(root, rel, expected) ||
		preStat.Size() != expected.Size() || !preStat.ModTime().Equal(expected.ModTime()) {
		return nil, 0, engine.ErrPathDenied
	}
	raw, err := io.ReadAll(io.LimitReader(reader, limit))
	if err != nil {
		return nil, int64(len(raw)), err
	}
	postStat, statErr := f.Stat()
	lstatAfter, pathErr := root.Lstat(rel)
	if statErr != nil || pathErr != nil || !os.SameFile(preStat, postStat) || !os.SameFile(postStat, lstatAfter) ||
		postStat.Size() != preStat.Size() || !postStat.ModTime().Equal(preStat.ModTime()) ||
		lstatAfter.Size() != postStat.Size() || !lstatAfter.ModTime().Equal(postStat.ModTime()) {
		return nil, int64(len(raw)), engine.ErrPathDenied
	}
	return raw, int64(len(raw)), nil
}

func splitFileChunks(path, body string) []ChunkRecord {
	if markdownFile(path) {
		return SplitChunks(body)
	}
	var chunks []ChunkRecord
	for rest := []rune(body); len(rest) > 0; {
		end := min(len(rest), maxChunkRunes)
		if end < len(rest) {
			lineEnd := 0
			for i := end - 1; i >= end/2; i-- {
				if rest[i] == '\n' {
					if lineEnd == 0 {
						lineEnd = i + 1
					}
					if i > 0 && rest[i-1] == '\n' {
						lineEnd = i + 1
						break
					}
				}
			}
			if lineEnd != 0 {
				end = lineEnd
			}
		}
		if text := string(rest[:end]); strings.TrimSpace(text) != "" {
			chunks = append(chunks, ChunkRecord{ChunkIndex: len(chunks), HeadingPath: path, Text: text})
		}
		rest = rest[end:]
	}
	return chunks
}

func (e *Engine) commitFileScan(ctx context.Context, tx *sql.Tx, files []scannedFile, exclusions []scanExclusion, canonicalRoot string, rootInfo os.FileInfo, out *engine.FileSyncResult, insertedChunks, revived *bool) error {
	if e.unified {
		return e.v30CommitFileScan(ctx, tx, files, exclusions, canonicalRoot, rootInfo, out)
	}
	ds := out.DatasetID
	existing, err := e.activeIndexedFiles(ctx, tx, ds, out.RootID, "file")
	if err != nil {
		return err
	}
	revoked := make(map[string]indexedFile)
	if len(exclusions) > 0 {
		for path, old := range existing {
			if isExcludedFilePath(path, canonicalRoot, rootInfo, exclusions) {
				revoked[path] = old
				delete(existing, path)
			}
		}
	}
	missing := make(map[string]indexedFile)
	renames := make(map[string]indexedFile)
	if out.Phase == string(FileScanCompleted) {
		missing, renames = fileDiff(existing, files)
	}
	for path, old := range revoked {
		missing[path] = old
	}
	stamp := nowText()
	var affected []string
	var graphDirty bool
	for _, f := range files {
		if _, excluded := revoked[f.path]; excluded {
			continue
		}
		if old, ok := renames[f.path]; ok {
			_, err := tx.ExecContext(ctx, `UPDATE documents SET source_path=?,title=?,source_mtime_ns=?,last_seen_gen=?,effective_date=?,effective_date_src='file_mtime',
				metadata_json=json_patch(`+graphMetadata+`,?),updated_at=?
				WHERE dataset_id=? AND id=?`, f.path, filepath.Base(f.path), f.mtime.UnixNano(), out.Generation, f.mtime.In(e.location).Format(time.DateOnly), fileMetadata(out.RootID, f.path), stamp, ds, old.id)
			if err != nil {
				return err
			}
			if markdownFile(old.path) != markdownFile(f.path) {
				if _, err := e.chunks.DeleteByDocumentTx(ctx, tx, ds, old.id); err != nil {
					return err
				}
				if err := e.insertFileChunks(ctx, tx, ds, old.id, f, stamp, insertedChunks); err != nil {
					return err
				}
				continue
			}
			updated, err := e.retitleFileChunks(ctx, tx, ds, old, f.path)
			if err != nil {
				return err
			}
			*insertedChunks = *insertedChunks || updated
			continue
		}
		if err := e.commitScannedFile(ctx, tx, existing[f.path], f, stamp, out, insertedChunks, revived, &affected, &graphDirty); err != nil {
			return err
		}
	}
	for _, old := range missing {
		revoked, err := e.revokeIndexedFileTx(ctx, tx, ds, old.id, stamp)
		if err != nil {
			return err
		}
		affected = append(affected, revoked.affected...)
		graphDirty = graphDirty || revoked.changed
		*revived = *revived || revoked.revived
		out.DeletedCount++
	}
	if err := pruneOrphanEntitiesTx(ctx, tx, ds, affected); err != nil {
		return err
	}
	if graphDirty {
		return markGraphDirty(ctx, tx, ds)
	}
	return nil
}

func (e *Engine) revokeIndexedFileTx(ctx context.Context, tx *sql.Tx, ds, id, stamp string) (graphSourceRevocation, error) {
	if _, err := e.chunks.DeleteByDocumentTx(ctx, tx, ds, id); err != nil {
		return graphSourceRevocation{}, err
	}
	revoked, err := revokeGraphDocumentSourcesCollect(ctx, tx, ds, id, "", false)
	if err != nil {
		return graphSourceRevocation{}, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE documents SET superseded_by_doc=NULL,lifecycle_state='deleted',index_revoked_at=?,updated_at=?
		WHERE dataset_id=? AND id=?`, stamp, stamp, ds, id)
	return revoked, err
}

func (e *Engine) retitleFileChunks(ctx context.Context, tx *sql.Tx, ds string, old indexedFile, path string) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,chunk_index,kind,heading_path,text,content_hash,created_at
  FROM chunks WHERE dataset_id=? AND document_id=? ORDER BY chunk_index,id`, ds, old.id)
	if err != nil {
		return false, err
	}
	chunks, err := collectRows(rows, func(row *sql.Rows) (ChunkRecord, error) {
		c := ChunkRecord{DatasetID: ds, DocumentID: old.id, Title: filepath.Base(path)}
		err := row.Scan(&c.ID, &c.ChunkIndex, &c.Kind, &c.HeadingPath, &c.Text, &c.ContentHash, &c.CreatedAt)
		return c, err
	})
	if err != nil {
		return false, err
	}
	for _, c := range chunks {
		if !markdownFile(path) || c.HeadingPath == "" || c.HeadingPath == old.path {
			c.HeadingPath = path
		}
		if err := e.chunks.UpdateTx(ctx, tx, c); err != nil {
			return false, err
		}
	}
	return len(chunks) > 0, nil
}

func fileDiff(existing map[string]indexedFile, files []scannedFile) (missing, renames map[string]indexedFile) {
	missing = make(map[string]indexedFile, len(existing))
	for path, old := range existing {
		missing[path] = old
	}
	newCounts := make(map[string]int)
	for _, f := range files {
		delete(missing, f.path)
		if _, ok := existing[f.path]; !ok {
			newCounts[f.hash]++
		}
	}
	oldCounts := make(map[string]int)
	oldPaths := make(map[string]string)
	for path, old := range missing {
		oldCounts[old.hash]++
		oldPaths[old.hash] = path
	}
	renames = make(map[string]indexedFile)
	for _, f := range files {
		if _, exists := existing[f.path]; !exists && oldCounts[f.hash] == 1 && newCounts[f.hash] == 1 {
			oldPath := oldPaths[f.hash]
			renames[f.path] = missing[oldPath]
			delete(missing, oldPath)
		}
	}
	return missing, renames
}

func fileMetadata(rootID, path string) string {
	return jsonList(map[string]string{"native_kind": "file", "root_id": rootID, "source_path": path})
}

func (e *Engine) commitScannedFile(ctx context.Context, tx *sql.Tx, old indexedFile, f scannedFile, stamp string, out *engine.FileSyncResult, insertedChunks, revived *bool, affected *[]string, graphDirty *bool) error {
	ds := out.DatasetID
	id := old.id
	mtime := f.mtime.UnixNano()
	date := f.mtime.In(e.location).Format(time.DateOnly)
	title := filepath.Base(f.path)
	if id != "" && old.hash == f.hash {
		if old.mtime == mtime {
			_, err := tx.ExecContext(ctx, "UPDATE documents SET last_seen_gen=? WHERE dataset_id=? AND id=?", out.Generation, ds, id)
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE documents SET source_mtime_ns=?,last_seen_gen=?,effective_date=?,updated_at=? WHERE dataset_id=? AND id=?`,
			mtime, out.Generation, date, stamp, ds, id)
		return err
	}
	meta := fileMetadata(out.RootID, f.path)
	if id == "" {
		id = uuid.NewString()
		if _, err := tx.ExecContext(ctx, `INSERT INTO documents(id,dataset_id,kind,root_id,source_path,title,content,content_hash,source_mtime_ns,last_seen_gen,
			effective_date,effective_date_src,metadata_json,created_at,updated_at) VALUES(?,?,'file',?,?,?,?,?,?,?,?,'file_mtime',?,?,?)`,
			id, ds, out.RootID, f.path, title, f.body, f.hash, mtime, out.Generation, date, meta, stamp, stamp); err != nil {
			return err
		}
		out.AddedCount++
	} else {
		revoked, err := revokeGraphDocumentSourcesCollect(ctx, tx, ds, id, f.hash, false)
		if err != nil {
			return err
		}
		*affected = append(*affected, revoked.affected...)
		*revived = *revived || revoked.revived
		*graphDirty = true
		if _, err := tx.ExecContext(ctx, `UPDATE documents SET title=?,content=?,content_hash=?,source_mtime_ns=?,last_seen_gen=?,
			effective_date=?,effective_date_src='file_mtime',extract_state=CASE WHEN extract_state IN ('extracted','queued') THEN 'stale' ELSE extract_state END,
			metadata_json=json_patch(`+graphMetadata+`,?),updated_at=? WHERE dataset_id=? AND id=?`, title, f.body, f.hash, mtime, out.Generation, date, meta, stamp, ds, id); err != nil {
			return err
		}
		if _, err := e.chunks.DeleteByDocumentTx(ctx, tx, ds, id); err != nil {
			return err
		}
		out.UpdatedCount++
	}
	return e.insertFileChunks(ctx, tx, ds, id, f, stamp, insertedChunks)
}

func (e *Engine) insertFileChunks(ctx context.Context, tx *sql.Tx, ds, id string, f scannedFile, stamp string, insertedChunks *bool) error {
	title := filepath.Base(f.path)
	if !f.prepared {
		f.chunks = splitFileChunks(f.path, f.body)
	}
	for _, chunk := range f.chunks {
		chunk.DatasetID, chunk.DocumentID, chunk.Kind, chunk.Title, chunk.CreatedAt = ds, id, ChunkKindFile, title, stamp
		chunk.ContentHash = contentHash(chunk.Text)
		var err error
		chunk.ID, err = e.chunks.InsertTx(ctx, tx, chunk)
		if err != nil {
			return err
		}
		*insertedChunks = true
	}
	return nil
}

// LookupFileRootID returns the persisted identity, including roots created
// before IDs were derived from the dataset and canonical path.
func (e *Engine) LookupFileRootID(ctx context.Context, scope engine.Scope, canonicalPath string) (string, error) {
	end, err := e.begin()
	if err != nil {
		return "", err
	}
	defer end()
	var id string
	if e.unified {
		err = e.store.Reader().QueryRowContext(ctx, `SELECT json_extract(root.value,'$.root_id') FROM projects p JOIN json_each(p.config_json,'$.content_roots') root
 WHERE p.dataset_id=? AND p.status='active' AND json_extract(root.value,'$.canonical_path')=? AND json_extract(root.value,'$.state')='active'`, scope.DatasetID, canonicalPath).Scan(&id)
		if isMissing(err) {
			return "", engine.ErrNotFound
		}
		return id, err
	}

	err = e.store.Reader().QueryRowContext(ctx, `SELECT root_id FROM project_content_roots WHERE dataset_id=? AND canonical_path=?`,
		scope.DatasetID, canonicalPath).Scan(&id)
	if isMissing(err) {
		return "", engine.ErrNotFound
	}
	return id, err
}

func (e *Engine) ListFiles(ctx context.Context, req engine.FileListRequest) (engine.FileListResult, error) {
	out := engine.FileListResult{Items: []engine.FileEntry{}}
	if strings.TrimSpace(req.Scope.DatasetID) == "" {
		return out, engine.ErrInvalidArgument
	}
	var cursorPath, cursorID string
	if req.Cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(req.Cursor)
		var ok bool
		cursorPath, cursorID, ok = strings.Cut(string(raw), "\x00")
		if err != nil || !ok || cursorPath == "" || cursorID == "" || strings.ContainsRune(cursorID, 0) {
			return out, engine.ErrInvalidArgument
		}
	}
	end, err := e.begin()
	if err != nil {
		return out, err
	}
	defer end()
	limit := min(pageLimit(req.Limit, 50), 200)
	err = e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		where, args := "dataset_id=?", []any{req.Scope.DatasetID}
		if req.RootID != "" {
			where += " AND root_id=?"
			args = append(args, req.RootID)
		}
		prefix := ""
		if e.unified {
			prefix = `WITH documents AS (SELECT id,dataset_id,title,content_hash,effective_date,updated_at,kind,lifecycle_state,
            coalesce(json_extract(meta_json,'$.root_id'),'') AS root_id,coalesce(json_extract(meta_json,'$.source_path'),'') AS source_path,
            coalesce(json_extract(meta_json,'$.source_mtime_ns'),0) AS source_mtime_ns,coalesce(json_extract(meta_json,'$.last_seen_gen'),0) AS last_seen_gen,
            coalesce(json_extract(meta_json,'$.extract_state'),'pending') AS extract_state FROM memories) `
		}
		rows, err := tx.QueryContext(ctx, prefix+`SELECT d.id,d.dataset_id,d.root_id,d.source_path,d.title,d.content_hash,d.source_mtime_ns,d.last_seen_gen,
			'',
			d.extract_state,d.effective_date,d.updated_at FROM documents d WHERE `+where+
			` AND kind='file' AND lifecycle_state='active' AND (source_path,id)>(?,?) ORDER BY source_path,id LIMIT ?`,
			append(slices.Clone(args), cursorPath, cursorID, limit+1)...)
		if err != nil {
			return err
		}
		out.Items, err = collectRows(rows, func(rows *sql.Rows) (engine.FileEntry, error) {
			var f engine.FileEntry
			err := rows.Scan(&f.DocumentID, &f.DatasetID, &f.RootID, &f.SourcePath, &f.Title, &f.ContentHash, &f.SourceMtimeNS,
				&f.LastSeenGen, &f.VectorState, &f.ExtractState, &f.EffectiveDate, &f.UpdatedAt)
			return f, err
		})
		if err != nil {
			return err
		}
		if e.unified {
			var raw, scanID, rootID, status, started string
			err := tx.QueryRowContext(ctx, `SELECT payload_json,ref_id,subject_id,status,created_at FROM ops_records WHERE kind='file_scan_run' AND scope_id=? AND (?='' OR subject_id=?) ORDER BY created_at DESC,id DESC LIMIT 1`, req.Scope.DatasetID, req.RootID, req.RootID).Scan(&raw, &scanID, &rootID, &status, &started)
			if isMissing(err) {
				return nil
			}
			if err != nil {
				return err
			}
			scan := new(engine.FileScanRunSummary)
			if err := json.Unmarshal([]byte(raw), scan); err != nil {
				return err
			}
			if scanID != "" {
				scan.ScanID = scanID
			}
			scan.RootID = rootID
			if scan.StartedAt == "" {
				scan.StartedAt = started
			}
			switch status {
			case "succeeded":
				status = string(FileScanCompleted)
			case "partial_failed":
				status = string(FileScanPartialError)
			}
			scan.Phase = status
			out.LatestScan = scan
			return nil
		}
		out.LatestScan, err = latestFileScan(ctx, tx, where, args)
		return err
	})
	if err != nil {
		return out, err
	}
	if len(out.Items) > limit {
		out.Items = out.Items[:limit]
		last := out.Items[limit-1]
		out.HasMore = true
		out.NextCursor = base64.RawURLEncoding.EncodeToString([]byte(last.SourcePath + "\x00" + last.DocumentID))
	}
	out.OK = true
	return out, nil
}

func latestFileScan(ctx context.Context, tx *sql.Tx, where string, args []any) (*engine.FileScanRunSummary, error) {
	var scan engine.FileScanRunSummary
	var dirs string
	err := tx.QueryRowContext(ctx, `SELECT scan_id,root_id,generation,phase,scanned_count,added_count,updated_count,deleted_count,skipped_count,error_dirs_json,started_at,finished_at
		FROM file_scan_runs WHERE `+where+" AND scan_kind='file_sync' ORDER BY generation DESC, started_at DESC, scan_id DESC LIMIT 1", args...).
		Scan(&scan.ScanID, &scan.RootID, &scan.Generation, &scan.Phase, &scan.ScannedCount, &scan.AddedCount, &scan.UpdatedCount,
			&scan.DeletedCount, &scan.SkippedCount, &dirs, &scan.StartedAt, &scan.FinishedAt)
	if isMissing(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(dirs), &scan.ErrorDirs); err != nil {
		return nil, fmt.Errorf("decode file scan errors: %w", err)
	}
	return &scan, nil
}
