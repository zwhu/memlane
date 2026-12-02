package native

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/zwhu/memlane/core/engine"
)

func isoText(raw string) string {
	raw = strings.TrimSpace(raw)
	if len(raw) >= 19 && raw[10] == ' ' {
		return raw[:10] + "T" + raw[11:]
	}
	return raw
}
func parseTimestamp(raw string) time.Time {
	raw = isoText(raw)
	if len(raw) < 19 || raw[10] != 'T' || strings.Contains(raw, ",") {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05"} {
		stamp, err := time.Parse(layout, raw)
		if err == nil && stamp.Year() > 0 {
			return stamp
		}
	}
	return time.Time{}
}
func descendingTimestamp(stamp time.Time) int64 {
	if stamp.IsZero() {
		return 0
	}
	if stamp.Before(time.Unix(0, math.MinInt64+1)) {
		return math.MaxInt64
	}
	if stamp.After(time.Unix(0, math.MaxInt64)) {
		return -math.MaxInt64
	}
	return -stamp.UnixNano()
}
func listField(meta map[string]any, key string) []string {
	switch values := meta[key].(type) {
	case []any:
		out := make([]string, 0, len(values))
		for _, value := range values {
			if s, ok := value.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return values
	case string:
		if values != "" {
			return []string{values}
		}
	}
	return []string{}
}
func nodeSets(meta map[string]any) []string {
	sets := uniqueStrings(append(append([]string{}, listField(meta, "node_set")...), listField(meta, "node_sets")...))
	if len(sets) == 0 {
		return []string{"uncategorized"}
	}
	return sets
}
func (e *Engine) SnapshotCatalog(ctx context.Context, targets []engine.CatalogDatasetTarget, opts engine.CatalogSnapshotOptions) (*engine.CatalogSnapshot, error) {
	end, err := e.begin()
	if err != nil {
		return nil, err
	}
	defer end()
	snapshot := &engine.CatalogSnapshot{Datasets: make([]engine.CatalogDatasetSnapshot, 0, len(targets))}
	err = e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		for _, target := range targets {
			ds := engine.CatalogDatasetSnapshot{DatasetID: target.DatasetID}
			err := requireDataset(ctx, tx, ds.DatasetID)
			if errors.Is(err, engine.ErrDatasetNotProvisioned) {
				snapshot.Datasets = append(snapshot.Datasets, ds)
				continue
			}
			if err != nil {
				return err
			}
			ds.Exists = true
			if !opts.SessionsOnly {
				rows, err := tx.QueryContext(ctx, `SELECT id,kind,title,content_hash,session_id,lesson_type,state_key,common_category,effective_date,effective_date_src,extract_state,metadata_json,created_at,updated_at,source_mtime_ns
     FROM documents WHERE dataset_id=? AND lifecycle_state='active' ORDER BY updated_at DESC,id`, ds.DatasetID)
				if err != nil {
					return err
				}
				ds.Docs, err = collectRows(rows, func(rows *sql.Rows) (engine.CatalogSnapshotDoc, error) {
					return e.projectDoc(rows, ds.DatasetID, opts.TitleHints)
				})
				if err != nil {
					return err
				}
			}
			ds.Sessions, err = projectSessions(ctx, tx, ds.DatasetID)
			if err != nil {
				return err
			}
			snapshot.Datasets = append(snapshot.Datasets, ds)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return snapshot, nil
}
func (e *Engine) projectDoc(rows *sql.Rows, ds string, hints map[engine.CatalogDocKey]engine.CatalogTitleHint) (engine.CatalogSnapshotDoc, error) {
	d := engine.CatalogSnapshotDoc{DatasetID: ds}
	var kind, rawMeta, updated, extractState string
	var mtime int64
	err := rows.Scan(&d.DocID, &kind, &d.DocLabel, &d.ContentHash, &d.SessionID, &d.LessonType, &d.StateKey, &d.CommonCategory, &d.EffectiveDate, &d.EffectiveDateSource, &extractState, &rawMeta, &d.CreatedAtRaw, &updated, &mtime)
	if err != nil {
		return d, err
	}
	meta, err := objectJSON(rawMeta)
	if err != nil {
		return d, err
	}
	d.Kind = mappedKind(kind)
	d.IsKnowledge = d.Kind != "raw_doc"
	d.Category = field(meta, "category")
	if d.DocLabel == "" {
		hint := hints[engine.CatalogDocKey{DatasetID: ds, DocID: d.DocID}]
		if hint.ContentHash == d.ContentHash && hint.RawDataLocation == "" {
			d.DocLabel = hint.DocLabel
		}
	}
	d.DocName = d.DocLabel
	d.CreatedAtRaw = isoText(d.CreatedAtRaw)
	created, modified := parseTimestamp(d.CreatedAtRaw), parseTimestamp(updated)
	if !created.IsZero() {
		d.CreatedAtNS = created.UTC().Format(timestampLayout)
	}
	if !modified.IsZero() {
		d.UpdatedAtNS = modified.UTC().Format(timestampLayout)
	}
	d.SortTSDescKey = descendingTimestamp(modified)
	if modified.IsZero() {
		d.SortTSDescKey = descendingTimestamp(created)
	}
	d.PipelineStatus = "not_applicable"
	if kind != "profile" {
		switch extractState {
		case "extracted":
			d.PipelineStatus = "DATA_ITEM_PROCESSING_COMPLETED"
		case "queued", "stale", "failed":
			d.PipelineStatus = "pending"
		}
	}
	if kind == "file" || kind == "code" {
		d.SourceUpdatedAt = isoText(updated)
		if mtime != 0 && d.EffectiveDate == "" {
			d.EffectiveDate = time.Unix(0, mtime).In(e.location).Format(time.DateOnly)
			d.EffectiveDateSource = "file_mtime"
		}
	}
	if d.EffectiveDate == "" && d.IsKnowledge {
		for _, key := range []string{"first_source_date", "session_date"} {
			day := field(meta, key)
			if _, err := time.Parse(time.DateOnly, day); err == nil {
				d.EffectiveDate, d.EffectiveDateSource = day, "meta"
				break
			}
		}
	}
	if d.EffectiveDate == "" {
		stamp, source := created, "created_at"
		if !d.IsKnowledge && !modified.IsZero() {
			stamp, source = modified, "updated_at"
		}
		if !stamp.IsZero() {
			d.EffectiveDate, d.EffectiveDateSource = stamp.In(e.location).Format(time.DateOnly), source
		}
	}
	day, _ := strconv.ParseInt(strings.ReplaceAll(d.EffectiveDate, "-", ""), 10, 64)
	d.DayDescKey = -day
	if kind == "memory" {
		first, status := field(meta, "first_source_date"), field(meta, "source_date_status")
		if first == "" {
			first = d.EffectiveDate
		}
		if status == "" {
			status = d.EffectiveDateSource
		}
		d.Provenance = &engine.CatalogSnapshotProvenance{DatasetID: ds, DocumentID: d.DocID, LessonType: d.LessonType, StateKey: d.StateKey,
			FirstSourceDate: first, SourceDateStatus: status, SourceQAIDs: listField(meta, "source_qa_ids")}
	}
	return d, nil
}

func projectSessions(ctx context.Context, tx *sql.Tx, ds string) ([]engine.CatalogSnapshotSession, error) {
	rows, err := tx.QueryContext(ctx, `SELECT user_id,session_id,agent_id,started,last_activity,payload_json FROM (
  SELECT user_id,session_id,agent_id,payload_json,MIN(created_at) OVER session AS started,MAX(created_at) OVER session AS last_activity,
   ROW_NUMBER() OVER(PARTITION BY user_id,session_id ORDER BY (agent_id<>'') DESC,created_at DESC,id) AS position
  FROM raw_entries WHERE dataset_id=? AND session_id<>'' WINDOW session AS (PARTITION BY user_id,session_id)
 ) WHERE position=1 ORDER BY last_activity DESC,user_id,session_id`, ds)
	if err != nil {
		return nil, err
	}
	sessions, err := collectRows(rows, func(rows *sql.Rows) (engine.CatalogSnapshotSession, error) {
		s := engine.CatalogSnapshotSession{DatasetID: ds, IsTopLevel: true}
		var raw string
		if err := rows.Scan(&s.UserID, &s.SessionID, &s.AgentID, &s.StartedAt, &s.LastActivityAt, &raw); err != nil {
			return s, err
		}
		meta, err := parsePayload(raw)
		if err != nil {
			return s, err
		}
		s.StartedAt, s.LastActivityAt = isoText(s.StartedAt), isoText(s.LastActivityAt)
		stamp := parseTimestamp(s.LastActivityAt)
		if stamp.IsZero() {
			stamp = parseTimestamp(s.StartedAt)
		}
		s.SortTSDescKey = descendingTimestamp(stamp)
		s.ParentSessionID = field(meta, "parent_session_id")
		s.RootSessionID = field(meta, "root_session_id")
		s.SubagentRole = field(meta, "subagent_role")
		s.Status = field(meta, "status")
		s.NestingDepth = int(numberField(meta, "nesting_depth"))
		s.IsTopLevel = s.ParentSessionID == ""
		if top, ok := meta["is_top_level"].(bool); ok {
			s.IsTopLevel = top
		}
		return s, nil
	})
	if err != nil {
		return nil, err
	}
	children := map[engine.SessionRef]int{}
	for _, s := range sessions {
		if s.ParentSessionID != "" {
			children[engine.SessionRef{UserID: s.UserID, SessionID: s.ParentSessionID}]++
		}
	}
	for i := range sessions {
		s := &sessions[i]
		s.ChildCount = children[engine.SessionRef{UserID: s.UserID, SessionID: s.SessionID}]
	}
	return sessions, nil
}
func (e *Engine) ReadLocalBody(ctx context.Context, ref engine.LocalBodyRef) (string, error) {
	end, err := e.begin()
	if err != nil {
		return "", err
	}
	defer end()
	if ref.DocumentID == "" || ref.Location != "" || strings.HasPrefix(ref.DocumentID, RawQADocPrefix) {
		return "", engine.ErrUnsupportedCapability
	}
	var body string
	err = e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		if err := requireDataset(ctx, tx, ref.DatasetID); err != nil {
			return err
		}
		err := tx.QueryRowContext(ctx, "SELECT content FROM documents WHERE dataset_id=? AND id=? AND lifecycle_state='active'", ref.DatasetID, ref.DocumentID).Scan(&body)
		if isMissing(err) {
			return engine.ErrNotFound
		}
		return err
	})
	if err != nil {
		return "", err
	}
	if ref.MaxBytes > 0 && len(body) > ref.MaxBytes {
		return "", engine.ErrContentTooLarge
	}
	return body, nil
}
func (e *Engine) DiscoverDatasets(ctx context.Context) ([]engine.DiscoveredDataset, error) {
	end, err := e.begin()
	if err != nil {
		return nil, err
	}
	defer end()
	var out []engine.DiscoveredDataset
	err = e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, "SELECT id,name,protected FROM datasets ORDER BY id")
		if err != nil {
			return err
		}
		out, err = collectRows(rows, func(rows *sql.Rows) (engine.DiscoveredDataset, error) {
			var d engine.DiscoveredDataset
			err := rows.Scan(&d.ID, &d.Name, &d.Protected)
			return d, err
		})
		return err
	})
	return out, err
}
func (e *Engine) ProjectCodeActivity(ctx context.Context, datasetID string) (engine.CodeActivitySnapshot, error) {
	var out engine.CodeActivitySnapshot
	end, err := e.begin()
	if err != nil {
		return out, err
	}
	defer end()
	ds := canonicalDatasetID(datasetID)
	if ds == "" {
		return out, engine.ErrInvalidArgument
	}
	err = e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, "SELECT id,created_at FROM datasets WHERE id=?", ds).
			Scan(&out.CodeDatasetID, &out.DatasetCreatedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return engine.ErrNotFound
		}
		if err != nil {
			return err
		}
		out.DatasetCreatedAt = isoText(out.DatasetCreatedAt)
		err = tx.QueryRowContext(ctx, `SELECT scan_id,phase,started_at,finished_at FROM file_scan_runs
			WHERE dataset_id=? ORDER BY (scan_kind='code_index') DESC,started_at DESC,generation DESC,scan_id DESC LIMIT 1`, ds).
			Scan(&out.RunID, &out.Status, &out.LatestStartedAt, &out.LatestEndedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		out.Active = out.Status == string(FileScanRunning)
		out.LatestStartedAt, out.LatestEndedAt = isoText(out.LatestStartedAt), isoText(out.LatestEndedAt)
		out.LatestCreatedAt = out.LatestStartedAt
		return err
	})
	return out, err
}
func (e *Engine) ListPipelineRuns(ctx context.Context, q engine.PipelineRunsQuery) ([]engine.PipelineRun, error) {
	end, err := e.begin()
	if err != nil {
		return nil, err
	}
	defer end()
	var runs []engine.PipelineRun
	err = e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT * FROM (
    SELECT attempt_id AS id,pipeline_run_id,dataset_id,mode AS kind,'extract' AS pipeline,phase AS status,error_class,started_at,finished_at FROM extract_attempts WHERE attempt_id NOT LIKE 'internal:split_schema:%'
    UNION ALL SELECT scan_id,scan_id,dataset_id,scan_kind,scan_kind,phase,'',started_at,finished_at FROM file_scan_runs
   ) WHERE (?='' OR dataset_id=?) AND (? OR dataset_id IN (SELECT value FROM json_each(?)))
   ORDER BY started_at DESC,id,kind LIMIT ? OFFSET ?`, q.DatasetID, q.DatasetID, q.AllowedDatasetIDs == nil, jsonList(q.AllowedDatasetIDs), pageLimit(q.Limit, 20), max(0, q.Offset))
		if err != nil {
			return err
		}
		runs, err = collectRows(rows, func(rows *sql.Rows) (engine.PipelineRun, error) {
			var r engine.PipelineRun
			err := rows.Scan(&r.ID, &r.PipelineRunID, &r.DatasetID, &r.Kind, &r.PipelineName, &r.Status, &r.ErrorClass, &r.StartedAt, &r.EndedAt)
			r.CreatedAt, r.OperationName, r.Origin = r.StartedAt, r.Kind, EngineName
			switch r.Status {
			case string(AttemptPhaseCommitted), string(AttemptPhaseFailed),
				string(FileScanCompleted), string(FileScanPartialError), string(FileScanCancelled), string(FileScanAbortedUnbind):
				r.Outcome = r.Status
			}
			return r, err
		})
		return err
	})
	return runs, err
}
