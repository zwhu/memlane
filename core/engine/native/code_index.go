package native

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/zwhu/memlane/core/engine"
)

var _ engine.CodeIndexer = (*Engine)(nil)

var codeDatasetNamespace = uuid.MustParse("97c76340-189c-485c-bb85-2d864d05109f")
var codeRootNamespace = uuid.MustParse("5010268c-1b15-4bb9-a2d7-95ac7da89d40")

func parseDatasetUUID(value string) (uuid.UUID, error) {
	if len(value) == 38 && (value[0] != '{' || value[37] != '}') {
		return uuid.Nil, engine.ErrInvalidArgument
	}
	return uuid.Parse(value)
}

func canonicalDatasetID(raw string) string {
	value := strings.TrimSpace(raw)
	if id, err := parseDatasetUUID(value); err == nil {
		return id.String()
	}
	return value
}

func (e *Engine) EnsureDataset(ctx context.Context, name string) (engine.DatasetRecord, error) {
	var out engine.DatasetRecord
	end, err := e.begin()
	if err != nil {
		return out, err
	}
	defer end()
	name = strings.TrimSpace(name)
	if name == "" {
		return out, engine.ErrInvalidArgument
	}
	canonical := canonicalDatasetID(name)
	err = e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `SELECT id,name,created_at FROM datasets WHERE id=? OR name=?
			ORDER BY CASE WHEN id=? THEN 0 ELSE 1 END,created_at ASC,id ASC LIMIT 1`, canonical, name, canonical).
			Scan(&out.ID, &out.Name, &out.CreatedAt)
		if err == nil {
			out.CreatedAt = isoText(out.CreatedAt)
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		out = engine.DatasetRecord{ID: canonical, Name: canonical, CreatedAt: nowText()}
		if _, err := parseDatasetUUID(name); err != nil {
			out.ID = uuid.NewSHA1(codeDatasetNamespace, []byte(name)).String()
			out.Name = name
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO datasets(id,name,kind,protected,created_at) VALUES(?,?,'code',0,?)",
			out.ID, out.Name, out.CreatedAt)
		return err
	})
	return out, err
}

func (e *Engine) IndexCode(ctx context.Context, req engine.CodeIndexRequest) (engine.CodeIndexResult, error) {
	var result engine.CodeIndexResult
	end, err := e.begin()
	if err != nil {
		return result, err
	}
	defer end()
	ds := canonicalDatasetID(req.DatasetID)
	if ds == "" || !filepath.IsAbs(req.RepoPath) {
		return result, engine.ErrInvalidArgument
	}
	if slices.Contains(strings.Split(req.RepoPath, string(filepath.Separator)), "..") {
		return result, engine.ErrPathDenied
	}
	endScan, err := e.beginFileScan([2]string{"code_index", ds})
	if errors.Is(err, engine.ErrConflict) {
		return result, &engine.EngineError{StatusCode: 409, Code: "code_index_already_active", Message: "code indexing already active", Err: engine.ErrConflict}
	}
	if err != nil {
		return result, err
	}
	defer endScan()

	path := filepath.Clean(req.RepoPath)
	root, opened, canonical, err := openCodeRoot(path)
	if err != nil {
		return result, err
	}
	defer root.Close()

	workCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	stop := context.AfterFunc(e.bgCtx, cancel)
	defer stop()

	scan := engine.FileSyncResult{DatasetID: ds, ScanID: uuid.NewString(), StartedAt: nowText()}
	startCtx, cancelStart := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	err = e.store.WithWriteTx(startCtx, func(tx *sql.Tx) error {
		return startCodeScan(startCtx, tx, canonical, &scan)
	})
	cancelStart()
	if err != nil {
		return result, err
	}
	result = engine.CodeIndexResult{DatasetID: ds, PipelineRunID: scan.ScanID, Status: "errored"}

	walk := fileWalk{
		ctx: workCtx, out: &scan, readFile: readScanFile, codeIndex: true,
		req: engine.FileSyncRequest{MaxFiles: DefaultFileSyncMaxFiles, MaxFileBytes: DefaultFileSyncMaxFile, MaxTotalBytes: DefaultFileSyncMaxTotal},
	}
	walk.directory(root, ".")
	result.ItemsProcessed = scan.ScannedCount

	finish := func(phase FileScanPhase) error {
		scan.Phase, scan.FinishedAt = string(phase), nowText()
		finishCtx, cancelFinish := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancelFinish()
		return e.store.WithWriteTx(finishCtx, func(tx *sql.Tx) error { return finishFileScan(finishCtx, tx, scan) })
	}
	if err := workCtx.Err(); err != nil {
		return result, errors.Join(err, finish(FileScanCancelled))
	}
	if err := verifyScanRoot(path, opened); err != nil {
		return result, errors.Join(err, finish(FileScanAbortedUnbind))
	}

	phase := FileScanCompleted
	if len(scan.ErrorDirs) > 0 {
		phase = FileScanPartialError
	}
	base := scan
	inserted := false
	err = e.store.WithWriteTx(workCtx, func(tx *sql.Tx) error {
		if err := verifyScanRoot(path, opened); err != nil {
			return err
		}
		if err := e.commitCodeScan(workCtx, tx, walk.files, phase, &scan, &inserted); err != nil {
			return err
		}
		if err := verifyScanRoot(path, opened); err != nil {
			return err
		}
		scan.Phase, scan.FinishedAt = string(phase), nowText()
		return finishFileScan(workCtx, tx, scan)
	})
	if err != nil {
		scan = base
		switch {
		case workCtx.Err() != nil:
			return result, errors.Join(workCtx.Err(), finish(FileScanCancelled))
		case errors.Is(err, engine.ErrPathDenied):
			return result, errors.Join(err, finish(FileScanAbortedUnbind))
		default:
			scan.ErrorDirs = append(scan.ErrorDirs, "commit_failed")
			return result, errors.Join(err, finish(FileScanPartialError))
		}
	}
	if e.embedder != nil && inserted {
		e.scheduleBackfill(ds)
	}
	if phase == FileScanCompleted || scan.ScannedCount > 0 {
		result.OK, result.Status = true, "completed"
	}
	return result, nil
}

func openCodeRoot(path string) (*os.Root, os.FileInfo, string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || (resolved != path && !systemFileAlias(path, resolved)) {
		return nil, nil, "", engine.ErrPathDenied
	}
	check, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err != nil {
		return nil, nil, "", engine.ErrPathDenied
	}
	defer check.Close()
	info, err := check.Stat()
	if err != nil {
		return nil, nil, "", engine.ErrPathDenied
	}
	root, err := os.OpenRoot(path + string(filepath.Separator) + ".")
	if err != nil {
		return nil, nil, "", engine.ErrPathDenied
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) || verifyScanRoot(path, opened) != nil {
		root.Close()
		return nil, nil, "", engine.ErrPathDenied
	}
	return root, opened, resolved, nil
}

func startCodeScan(ctx context.Context, tx *sql.Tx, path string, scan *engine.FileSyncResult) error {
	ds := scan.DatasetID
	if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO datasets(id,name,kind,protected,created_at) VALUES(?,?,'code',0,?)",
		ds, ds, scan.StartedAt); err != nil {
		return err
	}
	rootID := uuid.NewSHA1(codeRootNamespace, []byte(ds+"\x00"+path)).String()
	err := tx.QueryRowContext(ctx, `INSERT INTO project_content_roots(root_id,dataset_id,canonical_path,state,updated_at)
		VALUES(?,?,?,'active',?) ON CONFLICT(dataset_id,canonical_path) DO UPDATE SET state='active',updated_at=excluded.updated_at
		RETURNING root_id`, rootID, ds, path, scan.StartedAt).Scan(&scan.RootID)
	if err != nil {
		return err
	}
	return tx.QueryRowContext(ctx, `INSERT INTO file_scan_runs(scan_id,dataset_id,root_id,generation,phase,started_at,scan_kind)
		SELECT ?,?,?,COALESCE(MAX(generation),0)+1,'running',?,'code_index' FROM file_scan_runs
		WHERE dataset_id=? AND root_id=? RETURNING generation`, scan.ScanID, ds, scan.RootID, scan.StartedAt, ds, scan.RootID).Scan(&scan.Generation)
}

func (e *Engine) commitCodeScan(ctx context.Context, tx *sql.Tx, files []scannedFile, phase FileScanPhase, scan *engine.FileSyncResult, inserted *bool) error {
	ds := scan.DatasetID
	rows, err := tx.QueryContext(ctx, `SELECT source_path,id,content_hash,source_mtime_ns FROM documents
		WHERE dataset_id=? AND root_id=? AND kind='code' AND lifecycle_state='active'`, ds, scan.RootID)
	if err != nil {
		return err
	}
	indexed, err := collectRows(rows, func(row *sql.Rows) (indexedFile, error) {
		var f indexedFile
		err := row.Scan(&f.path, &f.id, &f.hash, &f.mtime)
		return f, err
	})
	if err != nil {
		return err
	}
	existing := make(map[string]indexedFile, len(indexed))
	for _, f := range indexed {
		existing[f.path] = f
	}
	var missing, renames map[string]indexedFile
	if phase == FileScanCompleted {
		missing, renames = fileDiff(existing, files)
	}
	stamp := nowText()
	for _, f := range files {
		old := existing[f.path]
		if renamed, ok := renames[f.path]; ok {
			old = renamed
		}
		if err := e.commitCodeFile(ctx, tx, f, old, stamp, scan, inserted); err != nil {
			return err
		}
	}
	for _, path := range slices.Sorted(maps.Keys(missing)) {
		id := missing[path].id
		if _, err := e.chunks.DeleteByDocumentTx(ctx, tx, ds, id); err != nil {
			return err
		}
		if err := deleteGraphDocumentSources(ctx, tx, ds, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE documents SET superseded_by_doc=NULL,lifecycle_state='deleted',index_revoked_at=?,updated_at=?
			WHERE dataset_id=? AND id=?`, stamp, stamp, ds, id); err != nil {
			return err
		}
		scan.DeletedCount++
	}
	return nil
}

func (e *Engine) commitCodeFile(ctx context.Context, tx *sql.Tx, f scannedFile, old indexedFile, stamp string, scan *engine.FileSyncResult, inserted *bool) error {
	ds, id := scan.DatasetID, old.id
	mtime, date := f.mtime.UnixNano(), f.mtime.In(e.location).Format(time.DateOnly)
	if id != "" && old.path == f.path && old.hash == f.hash {
		if old.mtime == mtime {
			_, err := tx.ExecContext(ctx, "UPDATE documents SET last_seen_gen=? WHERE dataset_id=? AND id=?", scan.Generation, ds, id)
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE documents SET source_mtime_ns=?,last_seen_gen=?,effective_date=?,effective_date_src='file_mtime',updated_at=?
			WHERE dataset_id=? AND id=?`, mtime, scan.Generation, date, stamp, ds, id)
		return err
	}

	title := filepath.Base(f.path)
	language := codeLanguage(title)
	symbols := extractCodeSymbols(language, f.body)
	metadata := jsonList(map[string]any{
		"native_kind": "code", "root_id": scan.RootID, "source_path": f.path, "language": language,
		"symbols": symbols[:min(len(symbols), 64)],
	})
	if id == "" {
		id = uuid.NewString()
		if _, err := tx.ExecContext(ctx, `INSERT INTO documents(id,dataset_id,kind,root_id,source_path,title,content,content_hash,source_mtime_ns,last_seen_gen,
			effective_date,effective_date_src,metadata_json,created_at,updated_at) VALUES(?,?,'code',?,?,?,?,?,?,?,?,'file_mtime',?,?,?)`,
			id, ds, scan.RootID, f.path, title, f.body, f.hash, mtime, scan.Generation, date, metadata, stamp, stamp); err != nil {
			return err
		}
		scan.AddedCount++
	} else {
		if _, err := tx.ExecContext(ctx, `UPDATE documents SET source_path=?,title=?,content=?,content_hash=?,source_mtime_ns=?,last_seen_gen=?,
			effective_date=?,effective_date_src='file_mtime',metadata_json=?,updated_at=?,
			extract_state=CASE WHEN content_hash<>? AND extract_state IN ('extracted','queued') THEN 'stale' ELSE extract_state END
			WHERE dataset_id=? AND id=?`,
			f.path, title, f.body, f.hash, mtime, scan.Generation, date, metadata, stamp, f.hash, ds, id); err != nil {
			return err
		}
		if _, err := e.chunks.DeleteByDocumentTx(ctx, tx, ds, id); err != nil {
			return err
		}
		if old.hash != f.hash {
			if err := revokeGraphDocumentSources(ctx, tx, ds, id, f.hash); err != nil {
				return err
			}
		}
		scan.UpdatedCount++
	}
	for _, chunk := range splitCodeChunks(f.path, f.body, symbols) {
		chunk.DatasetID, chunk.DocumentID, chunk.Kind, chunk.Title, chunk.CreatedAt = ds, id, ChunkKindCode, title, stamp
		if _, err := e.chunks.InsertTx(ctx, tx, chunk); err != nil {
			return err
		}
		*inserted = true
	}
	return nil
}
