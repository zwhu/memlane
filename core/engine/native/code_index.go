package native

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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

var (
	_ engine.CodeIndexer            = (*Engine)(nil)
	_ engine.CodePathRevoker        = (*Engine)(nil)
	_ engine.CodeDatasetProvisioner = (*Engine)(nil)
)

const currentCodeGraphVersion = 1

var errCodeScanNeedsPrepare = errors.New("code scan needs preparation")

type codeFilePreparation struct {
	index int
	full  bool
}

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

func (e *Engine) EnsureCodeDatasetID(ctx context.Context, id, name string) (engine.DatasetRecord, error) {
	var out engine.DatasetRecord
	id = canonicalDatasetID(id)
	if id == "" {
		return out, engine.ErrInvalidArgument
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = id
	}
	end, err := e.begin()
	if err != nil {
		return out, err
	}
	defer end()
	err = e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, "SELECT id,name,created_at FROM datasets WHERE id=? LIMIT 1", id).
			Scan(&out.ID, &out.Name, &out.CreatedAt)
		if err == nil {
			out.CreatedAt = isoText(out.CreatedAt)
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		out = engine.DatasetRecord{ID: id, Name: name, CreatedAt: nowText()}
		_, err = tx.ExecContext(ctx, "INSERT INTO datasets(id,name,kind,protected,created_at) VALUES(?,?,'code',0,?)",
			out.ID, out.Name, out.CreatedAt)
		return err
	})
	return out, err
}

func (e *Engine) RevokeCodePaths(ctx context.Context, datasetID string, excludedPaths []string) error {
	ds := canonicalDatasetID(datasetID)
	if ds == "" {
		return engine.ErrInvalidArgument
	}
	if len(excludedPaths) == 0 {
		return nil
	}
	end, err := e.begin()
	if err != nil {
		return err
	}
	defer end()
	revived := false
	err = e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if err := requireDataset(ctx, tx, ds); err != nil {
			if errors.Is(err, engine.ErrDatasetNotProvisioned) {
				return nil
			}
			return err
		}
		rows, err := tx.QueryContext(ctx, "SELECT root_id,canonical_path FROM project_content_roots WHERE dataset_id=?", ds)
		if err != nil {
			return err
		}
		type contentRoot struct{ id, path string }
		roots, err := collectRows(rows, func(rows *sql.Rows) (contentRoot, error) {
			var root contentRoot
			err := rows.Scan(&root.id, &root.path)
			return root, err
		})
		if err != nil {
			return err
		}
		var affected []string
		stamp := nowText()
		for _, root := range roots {
			rootInfo, _ := os.Stat(root.path)
			req := engine.FileSyncRequest{CanonicalPath: root.path, ExcludedPaths: excludedPaths}
			exclusions := scanExclusions(req, rootInfo, alternateSystemPath(root.path))
			if len(exclusions) == 0 {
				continue
			}
			docs, err := activeIndexedFiles(ctx, tx, ds, root.id, "code")
			if err != nil {
				return err
			}
			for path, doc := range docs {
				if !isExcludedFilePath(path, root.path, rootInfo, exclusions) {
					continue
				}
				revoked, err := e.revokeIndexedFileTx(ctx, tx, ds, doc.id, stamp)
				if err != nil {
					return err
				}
				affected = append(affected, revoked.affected...)
				revived = revived || revoked.revived
			}
		}
		return pruneOrphanEntitiesTx(ctx, tx, ds, affected)
	})
	if err == nil && e.embedder != nil && revived {
		e.scheduleBackfill(ds)
	}
	return err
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

	var previous map[string]indexedFile
	err = e.store.WithReadTx(workCtx, func(tx *sql.Tx) error {
		var err error
		previous, err = activeIndexedFiles(workCtx, tx, ds, scan.RootID, "code")
		return err
	})
	walkReq := engine.FileSyncRequest{
		CanonicalPath: canonical, ExcludedPaths: req.ExcludePaths,
		MaxFiles: DefaultFileSyncMaxFiles, MaxFileBytes: DefaultFileSyncMaxFile, MaxTotalBytes: DefaultFileSyncMaxTotal,
	}
	walk := fileWalk{
		ctx: workCtx, req: walkReq, out: &scan, previous: previous, readFile: readScanFile, codeIndex: true,
		exclusions: scanExclusions(walkReq, opened, path),
	}
	if err == nil {
		walk.directory(root, ".")
	} else if workCtx.Err() == nil {
		scan.ErrorDirs = append(scan.ErrorDirs, ".")
	}
	result.ItemsProcessed = scan.ScannedCount

	finish := func(phase FileScanPhase) error {
		scan.Phase, scan.FinishedAt = string(phase), nowText()
		finishCtx, cancelFinish := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancelFinish()
		return e.store.WithWriteTx(finishCtx, func(tx *sql.Tx) error { return finishFileScan(finishCtx, tx, scan) })
	}
	cancelled := func() (engine.CodeIndexResult, error) {
		err := workCtx.Err()
		return result, errors.Join(err, finish(FileScanCancelled))
	}
	phase := FileScanCompleted
	if len(scan.ErrorDirs) > 0 {
		phase = FileScanPartialError
	}
	base := scan
	inserted, revived := false, false
	for attempt := 0; ; attempt++ {
		bindingErr := workCtx.Err()
		if bindingErr == nil {
			bindingErr = verifyScanRoot(path, opened)
		}
		holdCtx, releaseHold := context.WithCancel(context.Background())
		defer releaseHold()
		if bindingErr == nil && req.VerifyBinding != nil {
			stopBridge := context.AfterFunc(workCtx, releaseHold)
			bindingErr = req.VerifyBinding(holdCtx)
			// Keep the registry hold through publication and any rollback.
			if !stopBridge() || workCtx.Err() != nil {
				releaseHold()
				return cancelled()
			}
			if bindingErr == nil {
				bindingErr = verifyScanRoot(path, opened)
			}
		}
		if workCtx.Err() != nil {
			releaseHold()
			return cancelled()
		}
		if bindingErr != nil {
			releaseHold()
			return result, errors.Join(bindingErr, finish(FileScanAbortedUnbind))
		}

		var pending []codeFilePreparation
		err = e.store.WithWriteTx(workCtx, func(tx *sql.Tx) error {
			if err := verifyScanRoot(path, opened); err != nil {
				return err
			}
			if err := e.commitCodeScan(workCtx, tx, walk.files, walk.exclusions, canonical, opened, phase, &scan, &inserted, &revived, &pending); err != nil {
				return err
			}
			if err := verifyScanRoot(path, opened); err != nil {
				return err
			}
			scan.Phase, scan.FinishedAt = string(phase), nowText()
			return finishFileScan(workCtx, tx, scan)
		})
		releaseHold()
		if !errors.Is(err, errCodeScanNeedsPrepare) || attempt != 0 || workCtx.Err() != nil {
			break
		}
		scan, inserted, revived = base, false, false
		for _, item := range pending {
			if workCtx.Err() != nil {
				return cancelled()
			}
			walk.files[item.index].prepareCode(item.full)
		}
	}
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
	if e.embedder != nil && (inserted || revived) {
		e.scheduleBackfill(ds)
	}
	if phase == FileScanCompleted {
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

func (f *scannedFile) prepareCode(full bool) {
	if !f.symbolsPrepared {
		f.language = codeLanguage(filepath.Base(f.path))
		f.symbols = extractCodeSymbols(f.language, f.body)
		f.symbolsPrepared = true
	}
	if full {
		f.chunks = splitCodeChunks(f.path, f.body, f.symbols)
		f.prepared = true
	}
}

func (e *Engine) commitCodeScan(ctx context.Context, tx *sql.Tx, files []scannedFile, exclusions []scanExclusion, canonicalRoot string, rootInfo os.FileInfo, phase FileScanPhase, scan *engine.FileSyncResult, inserted, revived *bool, pending *[]codeFilePreparation) error {
	ds := scan.DatasetID
	existing, err := activeIndexedFiles(ctx, tx, ds, scan.RootID, "code")
	if err != nil {
		return err
	}
	revoked := make(map[string]indexedFile)
	visible := files
	var excludedPaths map[string]bool
	if len(exclusions) > 0 {
		for path, old := range existing {
			if isExcludedFilePath(path, canonicalRoot, rootInfo, exclusions) {
				revoked[path] = old
				delete(existing, path)
			}
		}
		excludedPaths = make(map[string]bool)
		visible = make([]scannedFile, 0, len(files))
		for _, f := range files {
			if _, wasRevoked := revoked[f.path]; wasRevoked || isExcludedFilePath(f.path, canonicalRoot, rootInfo, exclusions) {
				excludedPaths[f.path] = true
			} else {
				visible = append(visible, f)
			}
		}
	}
	missing := make(map[string]indexedFile)
	var renames map[string]indexedFile
	if phase == FileScanCompleted {
		missing, renames = fileDiff(existing, visible)
	}
	maps.Copy(missing, revoked)
	stamp := nowText()
	var affected []string
	for index, f := range files {
		if excludedPaths[f.path] {
			continue
		}
		old := existing[f.path]
		if renamed, ok := renames[f.path]; ok {
			old = renamed
		}
		err := e.commitCodeFile(ctx, tx, f, old, stamp, scan, inserted, revived, &affected)
		if errors.Is(err, errCodeScanNeedsPrepare) {
			full := old.id == "" || old.path != f.path || old.hash != f.hash
			*pending = append(*pending, codeFilePreparation{index: index, full: full})
		} else if err != nil {
			return err
		}
	}
	if len(*pending) > 0 {
		return errCodeScanNeedsPrepare
	}
	for _, path := range slices.Sorted(maps.Keys(missing)) {
		revoked, err := e.revokeIndexedFileTx(ctx, tx, ds, missing[path].id, stamp)
		if err != nil {
			return err
		}
		affected = append(affected, revoked.affected...)
		*revived = *revived || revoked.revived
		scan.DeletedCount++
	}
	return pruneOrphanEntitiesTx(ctx, tx, ds, affected)
}

func (e *Engine) commitCodeFile(ctx context.Context, tx *sql.Tx, f scannedFile, old indexedFile, stamp string, scan *engine.FileSyncResult, inserted, revived *bool, affected *[]string) error {
	ds, id := scan.DatasetID, old.id
	mtime, date := f.mtime.UnixNano(), f.mtime.In(e.location).Format(time.DateOnly)
	if id != "" && old.path == f.path && old.hash == f.hash {
		if old.codeGraphVersion < currentCodeGraphVersion {
			if !f.symbolsPrepared && !f.prepared {
				return errCodeScanNeedsPrepare
			}
			if err := writeStaticCodeGraph(ctx, tx, ds, id, date, f); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE documents SET metadata_json=json_set(`+graphMetadata+`,'$.code_graph_version',?)
				WHERE dataset_id=? AND id=?`, currentCodeGraphVersion, ds, id); err != nil {
				return err
			}
		}
		if old.mtime == mtime {
			_, err := tx.ExecContext(ctx, "UPDATE documents SET last_seen_gen=? WHERE dataset_id=? AND id=?", scan.Generation, ds, id)
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE documents SET source_mtime_ns=?,last_seen_gen=?,effective_date=?,effective_date_src='file_mtime',updated_at=?
			WHERE dataset_id=? AND id=?`, mtime, scan.Generation, date, stamp, ds, id)
		return err
	}
	if !f.prepared {
		return errCodeScanNeedsPrepare
	}

	title := filepath.Base(f.path)
	metadata := jsonList(map[string]any{
		"native_kind": "code", "root_id": scan.RootID, "source_path": f.path, "language": f.language,
		"symbols": f.symbols[:min(len(f.symbols), 64)], "code_graph_version": currentCodeGraphVersion,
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
		renamed := old.hash == f.hash
		revoked, err := revokeGraphDocumentSourcesCollect(ctx, tx, ds, id, "", renamed)
		if err != nil {
			return err
		}
		*affected = append(*affected, revoked.affected...)
		*revived = *revived || revoked.revived
		metaUpdate := "?"
		if renamed {
			metaUpdate = `json_patch(` + graphMetadata + `,?)`
		}
		if _, err := tx.ExecContext(ctx, `UPDATE documents SET source_path=?,title=?,content=?,content_hash=?,source_mtime_ns=?,last_seen_gen=?,
			effective_date=?,effective_date_src='file_mtime',metadata_json=`+metaUpdate+`,updated_at=?,
			extract_state=CASE WHEN content_hash<>? AND extract_state IN ('extracted','queued') THEN 'stale' ELSE extract_state END
			WHERE dataset_id=? AND id=?`,
			f.path, title, f.body, f.hash, mtime, scan.Generation, date, metadata, stamp, f.hash, ds, id); err != nil {
			return err
		}
		if _, err := e.chunks.DeleteByDocumentTx(ctx, tx, ds, id); err != nil {
			return err
		}
		scan.UpdatedCount++
	}
	for _, chunk := range f.chunks {
		chunk.DatasetID, chunk.DocumentID, chunk.Kind, chunk.Title, chunk.CreatedAt = ds, id, ChunkKindCode, title, stamp
		if _, err := e.chunks.InsertTx(ctx, tx, chunk); err != nil {
			return err
		}
		*inserted = true
	}
	return writeStaticCodeGraph(ctx, tx, ds, id, date, f)
}

func writeStaticCodeGraph(ctx context.Context, tx *sql.Tx, ds, id, date string, f scannedFile) error {
	if len(f.symbols) == 0 {
		return nil
	}
	entities, edges := staticCodeGraph(f, date)
	return upsertEntitiesAndEdgesTx(ctx, tx, ds, id, f.hash, entities, edges, false)
}

func staticCodeGraph(f scannedFile, date string) ([]EntityInput, []EdgeInput) {
	const maxSymbols = 30
	entities := []EntityInput{{Name: f.path, Type: "CodeFile", Summary: f.language}}
	edges := make([]EdgeInput, 0, min(len(f.symbols), maxSymbols))
	seen := make(map[string]bool, cap(edges))
	for _, sym := range f.symbols {
		if seen[sym.Name] {
			continue
		}
		seen[sym.Name] = true
		edges = append(edges, EdgeInput{
			Source: 0, Target: len(entities), Relationship: "defines",
			FactText: fmt.Sprintf("%s defines %s", f.path, sym.Name), SourceDate: date,
		})
		entities = append(entities, EntityInput{
			Name: sym.Name, Type: "Symbol", Summary: fmt.Sprintf("%s (%s:%d)", sym.Kind, f.path, sym.Line),
		})
		if len(edges) == maxSymbols {
			break
		}
	}
	return entities, edges
}
