package domain

import (
	"context"

	"database/sql"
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

func (s *Store) ListSessionRelations(ctx context.Context, dataset string) ([]SessionRelation, error) {
	return queryList(ctx, s.Reader(), func(row scanner) (p SessionRelation, err error) {
		err = row.Scan(&p.DatasetID, &p.SessionID, &p.ParentSessionID, &p.RootSessionID, &p.SubagentRole, &p.UpdatedAt)
		return
	}, `SELECT dataset_id,session_id,parent_session_id,root_session_id,subagent_role,updated_at FROM sessions
		WHERE (?1='' OR dataset_id=?1) AND status<>'deleted' AND parent_session_id<>'' ORDER BY dataset_id,session_id,agent_id,user_id`, dataset)
}
