package native

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"github.com/zwhu/memlane/core/engine"
)

func v30StartFileScan(ctx context.Context, tx *sql.Tx, req engine.FileSyncRequest, out *engine.FileSyncResult) error {
	var active bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM projects WHERE dataset_id=? AND status='active')", out.DatasetID).Scan(&active); err != nil {
		return err
	}
	if !active {
		return engine.ErrDatasetNotProvisioned
	}
	var index string
	var rootID, canonicalPath string
	err := tx.QueryRowContext(ctx, `SELECT root.key,json_extract(root.value,'$.root_id'),json_extract(root.value,'$.canonical_path')
     FROM projects p JOIN json_each(p.config_json,'$.content_roots') root
     WHERE p.dataset_id=? AND (json_extract(root.value,'$.root_id')=? OR json_extract(root.value,'$.canonical_path')=?)
     ORDER BY json_extract(root.value,'$.root_id')=? DESC LIMIT 1`, out.DatasetID, req.RootID, req.CanonicalPath, req.RootID).Scan(&index, &rootID, &canonicalPath)
	path := "$.content_roots[#]"
	if err == nil {
		if canonicalPath != req.CanonicalPath {
			return engine.ErrConflict
		}
		out.RootID = rootID
		path = "$.content_roots[" + index + "]"
	} else if !isMissing(err) {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE projects SET config_json=json_set(
     json_insert(config_json,'$.content_roots',json('[]')),?,json_object('root_id',?,'canonical_path',?,'binding_version',?,'state','active','updated_at',?))
     WHERE dataset_id=?`, path, out.RootID, req.CanonicalPath, req.BindingVersion, out.StartedAt, out.DatasetID); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, "SELECT coalesce(max(json_extract(payload_json,'$.generation')),0)+1 FROM ops_records WHERE kind='file_scan_run' AND scope_id=? AND subject_id=?", out.DatasetID, out.RootID).Scan(&out.Generation); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,payload_json,created_at,updated_at) VALUES(?,'file_scan_run',?,?,?,'running',json_object('generation',?,'phase','running'),?,?)", "scan:"+out.ScanID, out.DatasetID, out.RootID, out.ScanID, out.Generation, out.StartedAt, out.StartedAt)
	return err
}
func v30FinishFileScan(ctx context.Context, tx *sql.Tx, out engine.FileSyncResult) error {
	status := "succeeded"
	switch FileScanPhase(out.Phase) {
	case FileScanCancelled:
		status = "cancelled"
	case FileScanAbortedUnbind:
		status = "aborted_unbind"
	case FileScanPartialError:
		status = "partial_failed"
	}
	res, err := tx.ExecContext(ctx, "UPDATE ops_records SET status=?,payload_json=?,updated_at=? WHERE id=? AND kind='file_scan_run' AND status='running'", status, jsonList(out), out.FinishedAt, "scan:"+out.ScanID)
	return requireToolGraphRows(res, err, 1)
}
func v30IndexedFiles(ctx context.Context, tx *sql.Tx, ds, root, kind string) (map[string]indexedFile, error) {
	rows, err := tx.QueryContext(ctx, `SELECT coalesce(json_extract(meta_json,'$.source_path'),''),id,content_hash,coalesce(json_extract(meta_json,'$.source_mtime_ns'),0)
 FROM memories WHERE dataset_id=? AND kind=? AND lifecycle_state IN ('active','stale') AND json_extract(meta_json,'$.root_id')=?`, ds, kind, root)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	files := map[string]indexedFile{}
	for rows.Next() {
		var f indexedFile
		if err := rows.Scan(&f.path, &f.id, &f.hash, &f.mtime); err != nil {
			return nil, err
		}
		files[f.path] = f
	}
	return files, rows.Err()
}
func (e *Engine) v30CommitFileScan(ctx context.Context, tx *sql.Tx, files []scannedFile, exclusions []scanExclusion, root string, info os.FileInfo, out *engine.FileSyncResult) error {
	ds := out.DatasetID
	existing, err := v30IndexedFiles(ctx, tx, ds, out.RootID, "file")
	if err != nil {
		return err
	}
	missing, renames := map[string]indexedFile{}, map[string]indexedFile{}
	if out.Phase == string(FileScanCompleted) {
		missing, renames = v30FileDiff(existing, files)
	}
	for path, old := range existing {
		if isExcludedFilePath(path, root, info, exclusions) {
			missing[path] = old
		}
	}
	for _, old := range renames {
		delete(missing, old.path)
	}
	stamp := nowText()
	for _, old := range missing {
		if err := v30RemoveIndex(ctx, tx, ds, old.id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE memories SET lifecycle_state='deleted',updated_at=?,sort_ts_desc_key=? WHERE dataset_id=? AND id=?", stamp, v30SortTSDescKey(stamp), ds, old.id); err != nil {
			return err
		}
		out.DeletedCount++
	}
	moving := map[string]bool{}
	for _, old := range renames {
		moving[old.id] = true
		if _, err := tx.ExecContext(ctx, "UPDATE memories SET file_key='' WHERE dataset_id=? AND id=?", ds, old.id); err != nil {
			return err
		}
	}
	for _, file := range files {
		old := existing[file.path]
		if _, deleted := missing[file.path]; deleted {
			old = indexedFile{}
		}
		if moving[old.id] {
			old = indexedFile{}
		}
		if renamed, ok := renames[file.path]; ok {
			old = renamed
		}
		id := old.id
		title := filepath.Base(file.path)
		meta := jsonList(map[string]any{"root_id": out.RootID, "source_path": file.path, "source_mtime_ns": file.mtime.UnixNano(), "last_seen_gen": out.Generation, "effective_date_src": "file_mtime"})
		date := file.mtime.In(e.location).Format(time.DateOnly)
		if id == "" {
			id = uuid.NewString()
			_, err = tx.ExecContext(ctx, `INSERT INTO memories(id,dataset_id,kind,file_key,title,content,content_hash,effective_date,meta_json,created_at,updated_at,sort_ts_desc_key)
VALUES(?,?,'file',?,?,?,?,?,?,?,?,?)`, id, ds, jsonList([]string{out.RootID, file.path}), title, file.body, file.hash, date, meta, stamp, stamp, v30SortTSDescKey(stamp))
			out.AddedCount++
		} else {
			if old.hash != file.hash {
				if err := v30RemoveIndex(ctx, tx, ds, id); err != nil {
					return err
				}
				out.UpdatedCount++
			} else if old.path != file.path {
				if err := (SearchIndexRepo{}).DeleteSourceTx(ctx, tx, ds, "file", id); err != nil {
					return err
				}
			}
			_, err = tx.ExecContext(ctx, `UPDATE memories SET file_key=?,title=?,content=?,content_hash=?,effective_date=?,meta_json=json_patch(meta_json,?),updated_at=?,sort_ts_desc_key=? WHERE dataset_id=? AND id=?`, jsonList([]string{out.RootID, file.path}), title, file.body, file.hash, date, meta, stamp, v30SortTSDescKey(stamp), ds, id)
		}
		if err != nil {
			return err
		}
		if old.hash == file.hash && old.path == file.path {
			continue
		}
		for _, chunk := range splitFileChunks(file.path, file.body) {
			chunk.DatasetID, chunk.Kind, chunk.DocumentID, chunk.Title = ds, "file", id, title
			if _, err := (SearchIndexRepo{}).InsertTx(ctx, tx, SearchIndexChunk{ChunkRecord: chunk}); err != nil {
				return err
			}
		}
	}

	return nil
}

// Match unique content moves among changed paths, including overwrites and swaps.
func v30FileDiff(existing map[string]indexedFile, files []scannedFile) (map[string]indexedFile, map[string]indexedFile) {
	missing := make(map[string]indexedFile, len(existing))
	oldByHash := map[string][]indexedFile{}
	newCount := map[string]int{}
	for path, old := range existing {
		missing[path] = old
	}
	for _, file := range files {
		if old, ok := existing[file.path]; ok && old.hash == file.hash {
			delete(missing, file.path)
		} else {
			newCount[file.hash]++
		}
	}
	for _, old := range missing {
		oldByHash[old.hash] = append(oldByHash[old.hash], old)
	}
	renames := map[string]indexedFile{}
	moving := map[string]bool{}
	for _, file := range files {
		if existing[file.path].hash == file.hash {
			continue
		}
		if olds := oldByHash[file.hash]; len(olds) == 1 && newCount[file.hash] == 1 {
			renames[file.path] = olds[0]
			moving[olds[0].id] = true
			delete(missing, olds[0].path)
		}
	}
	for _, file := range files {
		if _, renamed := renames[file.path]; !renamed || moving[existing[file.path].id] {
			delete(missing, file.path)
		}
	}
	return missing, renames
}
