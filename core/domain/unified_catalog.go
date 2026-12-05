package domain

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
)

func (s *Store) UpsertCatalogDoc(ctx context.Context, p CatalogDoc) error {
	if err := requireIDs(p.DatasetID, p.DocID); err != nil {
		return err
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error { return upsertUnifiedCatalogDoc(ctx, tx, p) })
}

func upsertUnifiedCatalogDoc(ctx context.Context, tx *sql.Tx, p CatalogDoc) error {
	kind := "file"
	switch {
	case p.Kind == "direct" || p.Kind == "common" || p.Kind == "profile":
		kind = p.Kind
	case p.IsKnowledge || p.Kind == "memory" || p.Kind == "knowledge":
		kind = "memory"
	}
	created := defaultText(p.CreatedAtNS, defaultText(p.CreatedAtRaw, NowUTCMicro()))
	updated := defaultText(p.UpdatedAtNS, created)
	return affectedOne(tx.ExecContext(ctx, `INSERT INTO memories(id,dataset_id,kind,title,content,content_hash,category,
		lesson_type,state_key,session_id,effective_date,sort_ts_desc_key,recall_total,meta_json,created_at,updated_at)
		VALUES(?,?,?,?,'',?,?,?,?,?,?,coalesce(nullif(?,0),memlane_v30_sort(?)),?,
		json_object('doc_name',?,'doc_label',?,'common_category',?,'effective_date_src',?,'raw_data_location',?,
		'pipeline_status',?,'source_updated_at',?,'catalog_only',1),?,?)
		ON CONFLICT(id) DO UPDATE SET meta_json=json_patch(memories.meta_json,json_remove(excluded.meta_json,'$.catalog_only')),
		category=excluded.category,lesson_type=excluded.lesson_type,state_key=excluded.state_key,
		effective_date=coalesce(nullif(excluded.effective_date,''),memories.effective_date)
		WHERE memories.dataset_id=excluded.dataset_id`, p.DocID, p.DatasetID, kind, defaultText(p.DocLabel, p.DocName),
		p.ContentHash, p.Category, p.LessonType, p.StateKey, p.SessionID, p.EffectiveDate, p.SortTSDescKey, updated, p.RecallCount,
		p.DocName, p.DocLabel, p.CommonCategory, p.EffectiveDateSource, p.RawDataLocation, p.PipelineStatus, p.SourceUpdatedAt, created, updated))
}

func (s *Store) UpsertCatalogSession(ctx context.Context, p CatalogSession) error {
	if err := requireIDs(p.DatasetID, p.SessionID); err != nil {
		return err
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error { return upsertUnifiedCatalogSession(ctx, tx, p) })
}

func upsertUnifiedCatalogSession(ctx context.Context, tx *sql.Tx, p CatalogSession) error {
	return affectedOne(tx.ExecContext(ctx, `INSERT INTO sessions(dataset_id,session_id,agent_id,user_id,project_id,status,started_at,last_activity_at,
		sort_ts_desc_key,parent_session_id,root_session_id,subagent_role,nesting_depth,is_top_level,child_count,updated_at)
		SELECT ?,?,?,?,id,?,?,?,coalesce(nullif(?,0),memlane_v30_sort(?)),?,?,?,?,?,?,? FROM projects WHERE dataset_id=? AND status='active'
		ON CONFLICT(dataset_id,session_id,agent_id,user_id) DO UPDATE SET
		status=excluded.status,started_at=excluded.started_at,last_activity_at=excluded.last_activity_at,
		sort_ts_desc_key=excluded.sort_ts_desc_key,parent_session_id=excluded.parent_session_id,root_session_id=excluded.root_session_id,
		subagent_role=excluded.subagent_role,nesting_depth=excluded.nesting_depth,is_top_level=excluded.is_top_level,child_count=excluded.child_count,
		updated_at=excluded.updated_at WHERE sessions.status<>'deleted'`, p.DatasetID, p.SessionID, p.AgentID, p.UserID,
		defaultText(p.Status, "active"), p.StartedAt, p.LastActivityAt, p.SortTSDescKey, p.LastActivityAt, p.ParentSessionID,
		p.RootSessionID, p.SubagentRole, p.NestingDepth, p.IsTopLevel, p.ChildCount, NowUTCMicro(), p.DatasetID))
}

func (s *Store) UpsertCatalogSyncState(ctx context.Context, p CatalogSyncState) error {
	if err := requireIDs(p.DatasetID); err != nil {
		return err
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		return requireAffected(tx.ExecContext(ctx, `UPDATE projects SET catalog_version=coalesce(nullif(?,''),catalog_version),
			config_json=json_set(config_json,'$.catalog_sync',json_object(
			'dataset_hex',?,'doc_count',?,'max_row_id',?,'sum_row_id',?,'max_updated_at',?,'id_checksum',?,'data_hash',?,
			'knowledge_count',?,'raw_doc_count',?,'common_count',?,'session_count',?,'session_sig',?,'synced_at',?))
			WHERE dataset_id=?`, p.CatalogVersion, p.DatasetHex, p.DocCount, p.MaxRowID, p.SumRowID, p.MaxUpdatedAt, p.IDChecksum,
			p.DataHash, p.KnowledgeCount, p.RawDocCount, p.CommonCount, p.SessionCount, p.SessionSig, p.SyncedAt, p.DatasetID))
	})
}

const unifiedCatalogPublish = `kind='app_config' AND subject_id='' AND ref_id='catalog_publish'`

func (a CatalogPublishAttempt) Started() bool { return a.revision != "" }

func managedCatalogProject(ctx context.Context, db sqlReader, dataset string) (string, error) {
	var project string
	err := db.QueryRowContext(ctx, `SELECT id FROM projects WHERE status='active'
		AND (memlane_catalog_identity(dataset_id)=? OR memlane_catalog_identity(code_dataset_id)=?) LIMIT 1`,
		CatalogIdentityKey(dataset), CatalogIdentityKey(dataset)).Scan(&project)
	return project, rowError(err)
}

func (s *Store) BeginCatalogPublishAttempt(ctx context.Context, dataset string, sessionsOnly bool) (a CatalogPublishAttempt, err error) {
	dataset = CanonicalUUID(dataset)
	a.sessionsOnly = sessionsOnly
	err = s.WriteTx(ctx, func(tx *sql.Tx) error {
		project, err := managedCatalogProject(ctx, tx, dataset)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if sessionsOnly {
			err := tx.QueryRowContext(ctx, `SELECT coalesce(json_extract(payload_json,'$.revision'),'') FROM ops_records
				WHERE `+unifiedCatalogPublish+` AND scope_id=?`, dataset).Scan(&a.revision)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if a.Started() {
				return nil
			}
		}
		a.revision = rand.Text()
		stamp := NowUTCMicro()
		return execSQL(ctx, tx, `INSERT INTO ops_records(id,kind,scope_id,ref_id,payload_json,created_at,updated_at)
			VALUES('catalog:publish:'||?,'app_config',?,'catalog_publish',json_object('revision',?,'project_id',?),?,?)
			ON CONFLICT(kind,scope_id,subject_id,ref_id) WHERE ref_id<>'' DO UPDATE SET
			payload_json=json_set(ops_records.payload_json,'$.revision',?)`,
			dataset, dataset, a.revision, project, stamp, stamp, a.revision)
	})
	return
}

func (s *Store) FinishCatalogPublishAttempt(ctx context.Context, dataset, project, status, lastError string, a CatalogPublishAttempt) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		return finishUnifiedCatalogPublish(ctx, tx, dataset, project, status, lastError, a)
	})
}

func finishUnifiedCatalogPublish(ctx context.Context, tx *sql.Tx, dataset, project, status, lastError string, a CatalogPublishAttempt) error {
	if !a.Started() {
		return nil
	}
	dataset = CanonicalUUID(dataset)
	resolved, err := managedCatalogProject(ctx, tx, dataset)
	if errors.Is(err, ErrNotFound) {
		return deleteUnifiedCatalogProjection(ctx, tx, dataset)
	}
	if err != nil {
		return err
	}
	var current bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ops_records WHERE `+unifiedCatalogPublish+
		` AND scope_id=? AND json_extract(payload_json,'$.revision')=? AND (NOT ? OR status<>'pending'))`,
		dataset, a.revision, a.sessionsOnly).Scan(&current); err != nil || !current {
		return err
	}
	return writeUnifiedCatalogPublish(ctx, tx, dataset, defaultText(project, resolved), status, lastError)
}

func writeUnifiedCatalogPublish(ctx context.Context, tx *sql.Tx, dataset, project, status, lastError string) error {
	switch status {
	case "ok":
		status = "succeeded"
	case "pending", "failed":
	default:
		return ErrInvalidArgument
	}
	now := NowUTCMicro()
	attempts, errorAt := 0, ""
	if status == "failed" {
		attempts, errorAt = 1, now
	}
	return execSQL(ctx, tx, `INSERT INTO ops_records(id,kind,scope_id,ref_id,status,attempt_count,payload_json,created_at,updated_at)
		VALUES('catalog:publish:'||?,'app_config',?,'catalog_publish',?,?,json_object('project_id',?,'last_error',?,'last_error_at',?),?,?)
		ON CONFLICT(kind,scope_id,subject_id,ref_id) WHERE ref_id<>'' DO UPDATE SET
		status=excluded.status,
		attempt_count=CASE WHEN excluded.status='succeeded' THEN 0 ELSE ops_records.attempt_count+excluded.attempt_count END,
		payload_json=json_patch(ops_records.payload_json,excluded.payload_json),updated_at=excluded.updated_at`,
		dataset, dataset, status, attempts, project, lastError, errorAt, now, now)
}

const unifiedCatalogPublishColumns = `scope_id,coalesce(json_extract(payload_json,'$.project_id'),''),
	CASE status WHEN 'succeeded' THEN 'ok' ELSE status END,
	coalesce(json_extract(payload_json,'$.last_error'),''),coalesce(json_extract(payload_json,'$.last_error_at'),''),attempt_count,updated_at`

func scanUnifiedCatalogPublish(row scanner) (p CatalogPublishState, err error) {
	err = row.Scan(&p.DatasetID, &p.ProjectID, &p.Status, &p.LastError, &p.LastErrorAt, &p.Attempts, &p.UpdatedAt)
	return p, rowError(err)
}

func (s *Store) GetCatalogPublishState(ctx context.Context, dataset string) (CatalogPublishState, error) {
	return scanUnifiedCatalogPublish(s.Reader().QueryRowContext(ctx, `SELECT `+unifiedCatalogPublishColumns+` FROM ops_records WHERE `+
		unifiedCatalogPublish+` AND scope_id=? AND status<>''`, CanonicalUUID(dataset)))
}

func (s *Store) ListFailedCatalogPublishStates(ctx context.Context, project string) ([]CatalogPublishState, error) {
	return queryList(ctx, s.Reader(), scanUnifiedCatalogPublish, `SELECT `+unifiedCatalogPublishColumns+` FROM ops_records WHERE `+
		unifiedCatalogPublish+` AND status IN ('pending','failed') AND (?1='' OR json_extract(payload_json,'$.project_id')=?1)
		ORDER BY updated_at,scope_id`, project)
}

func (s *Store) NextPendingCatalogPublishExcludingDatasets(ctx context.Context, excluded []string) (CatalogPublishState, error) {
	ids, err := json.Marshal(excluded)
	if err != nil {
		return CatalogPublishState{}, err
	}
	return scanUnifiedCatalogPublish(s.Reader().QueryRowContext(ctx, `SELECT `+unifiedCatalogPublishColumns+` FROM ops_records WHERE `+
		unifiedCatalogPublish+` AND status='pending' AND NOT EXISTS(SELECT 1 FROM json_each(?) WHERE memlane_catalog_identity(value)=scope_id)
		AND EXISTS(SELECT 1 FROM projects WHERE status='active' AND scope_id IN (memlane_catalog_identity(dataset_id),memlane_catalog_identity(code_dataset_id)))
		ORDER BY updated_at,scope_id LIMIT 1`, string(ids)))
}

func (s *Store) ListCatalogTitleHints(ctx context.Context, datasets []string) (map[CatalogDocKey]CatalogTitleHint, error) {
	ids, err := json.Marshal(datasets)
	if err != nil {
		return nil, err
	}
	rows, err := s.Reader().QueryContext(ctx, `SELECT dataset_id,id,coalesce(json_extract(meta_json,'$.doc_label'),''),content_hash,
		coalesce(json_extract(meta_json,'$.raw_data_location'),'') FROM memories
		WHERE lifecycle_state<>'deleted' AND memlane_catalog_identity(dataset_id) IN (SELECT memlane_catalog_identity(value) FROM json_each(?))`, string(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	hints := map[CatalogDocKey]CatalogTitleHint{}
	for rows.Next() {
		var key CatalogDocKey
		var hint CatalogTitleHint
		if err := rows.Scan(&key.DatasetID, &key.DocID, &hint.DocLabel, &hint.ContentHash, &hint.RawDataLocation); err != nil {
			return nil, err
		}
		hints[key] = hint
	}
	return hints, rows.Err()
}

func (s *Store) DeleteCatalogDoc(ctx context.Context, dataset, id string) error {
	if err := requireIDs(dataset, id); err != nil {
		return err
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		return execSQL(ctx, tx, `DELETE FROM memories WHERE dataset_id=? AND id=? AND json_extract(meta_json,'$.catalog_only')=1
			AND NOT EXISTS(SELECT 1 FROM search_chunks WHERE memory_id=memories.id)`, dataset, id)
	})
}

func (s *Store) DeleteCatalogForDataset(ctx context.Context, dataset string) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error { return deleteUnifiedCatalogProjection(ctx, tx, dataset) })
}

func deleteUnifiedCatalogProjection(ctx context.Context, tx *sql.Tx, dataset string) error {
	if err := execSQL(ctx, tx, `DELETE FROM memories WHERE memlane_catalog_identity(dataset_id)=? AND json_extract(meta_json,'$.catalog_only')=1
		AND NOT EXISTS(SELECT 1 FROM search_chunks WHERE memory_id=memories.id)`, CatalogIdentityKey(dataset)); err != nil {
		return err
	}
	return execSQL(ctx, tx, `DELETE FROM ops_records WHERE `+unifiedCatalogPublish+` AND scope_id=?`, CanonicalUUID(dataset))
}

func (s *Store) PublishDatasetCatalog(ctx context.Context, input CatalogPublishInput) (*CatalogPublishStats, error) {
	return s.PublishFullCatalog(ctx, []CatalogPublishInput{input})
}

func (s *Store) PublishFullCatalog(ctx context.Context, inputs []CatalogPublishInput) (*CatalogPublishStats, error) {
	stats := new(CatalogPublishStats)
	users := map[string]struct{}{}
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		for _, in := range inputs {
			if err := publishUnifiedCatalog(ctx, tx, in, stats, users); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	stats.DistinctSessionUsers = len(users)
	return stats, nil
}

func (s *Store) PublishDatasetSessions(ctx context.Context, dataset string, sessions []CatalogSession) (*CatalogPublishStats, error) {
	return s.PublishDatasetCatalog(ctx, CatalogPublishInput{DatasetID: dataset, Exists: true, Sessions: sessions, Attempt: CatalogPublishAttempt{sessionsOnly: true}})
}

func publishUnifiedCatalog(ctx context.Context, tx *sql.Tx, in CatalogPublishInput, stats *CatalogPublishStats, users map[string]struct{}) error {
	if err := requireIDs(in.DatasetID); err != nil {
		return err
	}
	project, err := managedCatalogProject(ctx, tx, in.DatasetID)
	if errors.Is(err, ErrNotFound) || err == nil && !in.Exists {
		return deleteUnifiedCatalogProjection(ctx, tx, in.DatasetID)
	}
	if err != nil {
		return err
	}
	stats.Datasets++
	for _, d := range in.Docs {
		d.DatasetID = in.DatasetID
		if err := upsertUnifiedCatalogDoc(ctx, tx, d.CatalogDoc); err != nil {
			return err
		}
		stats.DocsProjected++
		switch {
		case d.IsKnowledge:
			stats.KnowledgeCount++
		case d.Kind == "common":
			stats.CommonCount++
		default:
			stats.RawDocCount++
		}
	}
	for _, p := range in.Sessions {
		p.DatasetID = in.DatasetID
		if err := upsertUnifiedCatalogSession(ctx, tx, p); err != nil {
			return err
		}
		stats.SessionsProjected++
		if p.UserID != "" {
			users[p.UserID] = struct{}{}
		}
	}
	if in.Attempt.sessionsOnly && !in.Attempt.Started() {
		return nil
	}
	if in.Attempt.Started() {
		return finishUnifiedCatalogPublish(ctx, tx, in.DatasetID, project, "ok", "", in.Attempt)
	}
	return writeUnifiedCatalogPublish(ctx, tx, CanonicalUUID(in.DatasetID), project, "ok", "")
}

func (s *Store) ListCatalogDocs(ctx context.Context, dataset, kind string, limit int) ([]CatalogDoc, error) {
	var kinds, order string
	switch kind {
	case "knowledge":
		kinds, order = "('memory','direct')", "effective_date DESC,sort_ts_desc_key,id"
	case "common":
		kinds, order = "('common')", "sort_ts_desc_key,id"
	case "raw_doc":
		kinds, order = "('file')", "sort_ts_desc_key,id"
	default:
		return nil, ErrInvalidArgument
	}
	return queryList(ctx, s.Reader(), func(row scanner) (p CatalogDoc, err error) {
		p.Kind, p.IsKnowledge = kind, kind == "knowledge"
		err = row.Scan(&p.DatasetID, &p.DocID, &p.CommonCategory, &p.LessonType, &p.StateKey, &p.Category, &p.SessionID,
			&p.DocName, &p.DocLabel, &p.RawDataLocation, &p.ContentHash, &p.CreatedAtNS, &p.UpdatedAtNS, &p.EffectiveDate,
			&p.EffectiveDateSource, &p.SortTSDescKey, &p.RecallCount, &p.PipelineStatus, &p.SourceUpdatedAt)
		p.CreatedAtRaw = p.CreatedAtNS
		return
	}, `SELECT dataset_id,id,coalesce(json_extract(meta_json,'$.common_category'),''),lesson_type,state_key,category,session_id,
		coalesce(json_extract(meta_json,'$.doc_name'),''),coalesce(nullif(json_extract(meta_json,'$.doc_label'),''),title),
		coalesce(json_extract(meta_json,'$.raw_data_location'),''),content_hash,created_at,updated_at,effective_date,
		coalesce(json_extract(meta_json,'$.effective_date_src'),''),sort_ts_desc_key,recall_total,
		coalesce(json_extract(meta_json,'$.pipeline_status'),''),coalesce(json_extract(meta_json,'$.source_updated_at'),'')
		FROM memories WHERE dataset_id=? AND lifecycle_state IN ('active','stale') AND kind IN `+
		kinds+` ORDER BY `+order+` LIMIT ?`, dataset, pageLimit(limit))
}

func (s *Store) ListCatalogSessions(ctx context.Context, dataset string, limit int) ([]CatalogSession, error) {
	return queryList(ctx, s.Reader(), func(row scanner) (p CatalogSession, err error) {
		err = row.Scan(&p.DatasetID, &p.UserID, &p.SessionID, &p.AgentID, &p.Status, &p.StartedAt, &p.LastActivityAt,
			&p.SortTSDescKey, &p.ParentSessionID, &p.RootSessionID, &p.SubagentRole, &p.NestingDepth, &p.IsTopLevel, &p.ChildCount)
		return
	}, `SELECT dataset_id,user_id,session_id,agent_id,status,started_at,last_activity_at,sort_ts_desc_key,parent_session_id,
		root_session_id,subagent_role,nesting_depth,is_top_level,child_count FROM sessions WHERE dataset_id=? AND status<>'deleted'
		ORDER BY sort_ts_desc_key,user_id,session_id LIMIT ?`, dataset, pageLimit(limit))
}

func (s *Store) GetCatalogSyncState(ctx context.Context, dataset string) (p CatalogSyncState, err error) {
	err = s.Reader().QueryRowContext(ctx, `SELECT dataset_id,catalog_version,
		coalesce(json_extract(config_json,'$.catalog_sync.dataset_hex'),''),coalesce(json_extract(config_json,'$.catalog_sync.doc_count'),0),
		coalesce(json_extract(config_json,'$.catalog_sync.max_row_id'),0),coalesce(json_extract(config_json,'$.catalog_sync.sum_row_id'),0),
		coalesce(json_extract(config_json,'$.catalog_sync.max_updated_at'),''),coalesce(json_extract(config_json,'$.catalog_sync.id_checksum'),0),
		coalesce(json_extract(config_json,'$.catalog_sync.data_hash'),''),coalesce(json_extract(config_json,'$.catalog_sync.knowledge_count'),0),
		coalesce(json_extract(config_json,'$.catalog_sync.raw_doc_count'),0),coalesce(json_extract(config_json,'$.catalog_sync.common_count'),0),
		coalesce(json_extract(config_json,'$.catalog_sync.session_count'),0),coalesce(json_extract(config_json,'$.catalog_sync.session_sig'),''),
		coalesce(json_extract(config_json,'$.catalog_sync.synced_at'),'') FROM projects WHERE dataset_id=? AND json_type(config_json,'$.catalog_sync')='object'`,
		dataset).Scan(&p.DatasetID, &p.CatalogVersion, &p.DatasetHex, &p.DocCount, &p.MaxRowID, &p.SumRowID, &p.MaxUpdatedAt, &p.IDChecksum,
		&p.DataHash, &p.KnowledgeCount, &p.RawDocCount, &p.CommonCount, &p.SessionCount, &p.SessionSig, &p.SyncedAt)
	return p, rowError(err)
}

func (s *Store) markUnifiedCatalogPublish(ctx context.Context, dataset, project, status, lastError string) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		resolved, err := managedCatalogProject(ctx, tx, dataset)
		if err != nil {
			return err
		}
		return writeUnifiedCatalogPublish(ctx, tx, CanonicalUUID(dataset), defaultText(project, resolved), status, lastError)
	})
}

func (s *Store) MarkCatalogPublishPending(ctx context.Context, dataset, project string) error {
	return s.markUnifiedCatalogPublish(ctx, dataset, project, "pending", "")
}

func (s *Store) MarkCatalogPublishFailed(ctx context.Context, dataset, project, lastError string) error {
	return s.markUnifiedCatalogPublish(ctx, dataset, project, "failed", lastError)
}

func (s *Store) MarkCatalogPublishOK(ctx context.Context, dataset, project string) error {
	return s.markUnifiedCatalogPublish(ctx, dataset, project, "ok", "")
}

func (s *Store) UpsertSessionRelation(ctx context.Context, p SessionRelation) error {
	if err := requireIDs(p.DatasetID, p.SessionID); err != nil {
		return err
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		now := defaultText(p.UpdatedAt, NowUTCMicro())
		return execSQL(ctx, tx, `INSERT INTO sessions(dataset_id,session_id,project_id,parent_session_id,root_session_id,subagent_role,
			nesting_depth,is_top_level,updated_at) SELECT ?,?,id,?,?,?,?,?,? FROM projects WHERE dataset_id=? AND status='active'
			ON CONFLICT(dataset_id,session_id,agent_id,user_id) DO UPDATE SET parent_session_id=excluded.parent_session_id,
			root_session_id=excluded.root_session_id,subagent_role=excluded.subagent_role,nesting_depth=excluded.nesting_depth,
			is_top_level=excluded.is_top_level,updated_at=excluded.updated_at WHERE sessions.status<>'deleted'`,
			p.DatasetID, p.SessionID, p.ParentSessionID, defaultText(p.RootSessionID, p.SessionID), p.SubagentRole, boolToInt(p.ParentSessionID != ""), p.ParentSessionID == "", now, p.DatasetID)
	})
}

func (s *Store) ListSessionRelations(ctx context.Context, dataset string) ([]SessionRelation, error) {
	return queryList(ctx, s.Reader(), func(row scanner) (p SessionRelation, err error) {
		err = row.Scan(&p.DatasetID, &p.SessionID, &p.ParentSessionID, &p.RootSessionID, &p.SubagentRole, &p.UpdatedAt)
		return
	}, `SELECT dataset_id,session_id,parent_session_id,root_session_id,subagent_role,updated_at FROM sessions
		WHERE (?1='' OR dataset_id=?1) AND status<>'deleted' AND parent_session_id<>'' ORDER BY dataset_id,session_id,agent_id,user_id`, dataset)
}
