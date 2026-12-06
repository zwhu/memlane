package domain

import (
	"context"
	"database/sql"
)

func (s *Store) UpsertCatalogDoc(ctx context.Context, p CatalogDoc) error {
	if err := requireIDs(p.DatasetID, p.DocID); err != nil {
		return err
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		kind := "file"
		switch {
		case p.Kind == "direct" || p.Kind == "common" || p.Kind == "profile":
			kind = p.Kind
		case p.IsKnowledge || p.Kind == "memory" || p.Kind == "knowledge":
			kind = "memory"
		}
		created := defaultText(p.CreatedAtNS, defaultText(p.CreatedAtRaw, NowUTCMicro()))
		updated := defaultText(p.UpdatedAtNS, created)
		return execOne(ctx, tx, `INSERT INTO memories(id,dataset_id,kind,title,content,content_hash,category,
			lesson_type,state_key,session_id,effective_date,sort_ts_desc_key,recall_total,meta_json,created_at,updated_at)
			VALUES(?,?,?,?,'',?,?,?,?,?,?,coalesce(nullif(?,0),memlane_v30_sort(?)),?,
			json_object('doc_name',?,'doc_label',?,'common_category',?,'effective_date_src',?,'raw_data_location',?,
			'pipeline_status',?,'source_updated_at',?,'catalog_only',1),?,?)
			ON CONFLICT(id) DO UPDATE SET meta_json=json_patch(memories.meta_json,json_remove(excluded.meta_json,'$.catalog_only')),
			category=excluded.category,lesson_type=excluded.lesson_type,state_key=excluded.state_key,
			effective_date=coalesce(nullif(excluded.effective_date,''),memories.effective_date)
			WHERE memories.dataset_id=excluded.dataset_id`, p.DocID, p.DatasetID, kind, defaultText(p.DocLabel, p.DocName),
			p.ContentHash, p.Category, p.LessonType, p.StateKey, p.SessionID, p.EffectiveDate, p.SortTSDescKey, updated, p.RecallCount,
			p.DocName, p.DocLabel, p.CommonCategory, p.EffectiveDateSource, p.RawDataLocation, p.PipelineStatus, p.SourceUpdatedAt, created, updated)
	})
}

func (s *Store) UpsertCatalogSession(ctx context.Context, p CatalogSession) error {
	if err := requireIDs(p.DatasetID, p.SessionID); err != nil {
		return err
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		return execOne(ctx, tx, `INSERT INTO sessions(dataset_id,session_id,agent_id,user_id,project_id,status,started_at,last_activity_at,
			sort_ts_desc_key,parent_session_id,root_session_id,subagent_role,nesting_depth,is_top_level,child_count,updated_at)
			SELECT ?,?,?,?,id,?,?,?,coalesce(nullif(?,0),memlane_v30_sort(?)),?,?,?,?,?,?,? FROM projects WHERE dataset_id=? AND status='active'
			ON CONFLICT(dataset_id,session_id,agent_id,user_id) DO UPDATE SET
			status=excluded.status,started_at=excluded.started_at,last_activity_at=excluded.last_activity_at,
			sort_ts_desc_key=excluded.sort_ts_desc_key,parent_session_id=excluded.parent_session_id,root_session_id=excluded.root_session_id,
			subagent_role=excluded.subagent_role,nesting_depth=excluded.nesting_depth,is_top_level=excluded.is_top_level,child_count=excluded.child_count,
			updated_at=excluded.updated_at WHERE sessions.status<>'deleted'`, p.DatasetID, p.SessionID, p.AgentID, p.UserID,
			defaultText(p.Status, "active"), p.StartedAt, p.LastActivityAt, p.SortTSDescKey, p.LastActivityAt, p.ParentSessionID,
			p.RootSessionID, p.SubagentRole, p.NestingDepth, p.IsTopLevel, p.ChildCount, NowUTCMicro(), p.DatasetID)
	})
}

func (s *Store) UpsertCatalogSyncState(ctx context.Context, p CatalogSyncState) error {
	if err := requireIDs(p.DatasetID); err != nil {
		return err
	}
	return s.writeRequired(ctx, `UPDATE projects SET catalog_version=coalesce(nullif(?,''),catalog_version),
		config_json=json_set(config_json,'$.catalog_sync',json_object(
		'dataset_hex',?,'doc_count',?,'max_row_id',?,'sum_row_id',?,'max_updated_at',?,'id_checksum',?,'data_hash',?,
		'knowledge_count',?,'raw_doc_count',?,'common_count',?,'session_count',?,'session_sig',?,'synced_at',?))
		WHERE dataset_id=?`, p.CatalogVersion, p.DatasetHex, p.DocCount, p.MaxRowID, p.SumRowID, p.MaxUpdatedAt, p.IDChecksum,
		p.DataHash, p.KnowledgeCount, p.RawDocCount, p.CommonCount, p.SessionCount, p.SessionSig, p.SyncedAt, p.DatasetID)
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

type UnifiedPageCursor struct {
	EffectiveDate, DatasetID, ID, UserID, AgentID string
	SortKey                                       int64
	RecallTotal                                   int
}

type UnifiedMemoryPageRow struct {
	UnifiedPageCursor
	Kind, Title, LifecycleState                 string
	DocName, DocLabel, Category, CommonCategory string
	ContentHash, SessionID, AgentID, AgentKind  string
	CreatedAt, UpdatedAt, LessonType, StateKey  string
	SourceMessageIDsJSON                        string
}

func (s *UnifiedStore) ListMemoryPage(ctx context.Context, view, dataset string, after *UnifiedPageCursor, limit int) ([]UnifiedMemoryPageRow, error) {
	query, args, err := unifiedMemoryPageSQL(view, dataset, after, limit)
	if err != nil {
		return nil, err
	}
	return queryOptionalList(ctx, s.Reader(), query, func(row scanner) (UnifiedMemoryPageRow, error) {
		var r UnifiedMemoryPageRow
		err := row.Scan(&r.DatasetID, &r.ID, &r.Kind, &r.Title, &r.LifecycleState, &r.EffectiveDate, &r.SortKey, &r.RecallTotal,
			&r.DocName, &r.DocLabel, &r.Category, &r.CommonCategory, &r.ContentHash, &r.SessionID, &r.AgentID, &r.AgentKind, &r.CreatedAt,
			&r.UpdatedAt, &r.LessonType, &r.StateKey, &r.SourceMessageIDsJSON)
		return r, err
	}, args...)
}

func unifiedMemoryPageSQL(view, dataset string, after *UnifiedPageCursor, limit int) (string, []any, error) {
	predicate := "dataset_id=? AND lifecycle_state IN ('active','stale') AND kind IN ('memory','direct')"
	args := []any{dataset}
	order := "effective_date DESC,sort_ts_desc_key,id"
	var seek string
	var keys []any
	switch view {
	case "project_date":
		seek = "(effective_date<? OR (effective_date=? AND (sort_ts_desc_key,id)>(?,?)))"
		if after != nil {
			keys = []any{after.EffectiveDate, after.EffectiveDate, after.SortKey, after.ID}
		}
	case "project_recall":
		order = "recall_total DESC,effective_date DESC,id"
		seek = "((recall_total,effective_date)<(?,?) OR ((recall_total,effective_date)=(?,?) AND id>?))"
		if after != nil {
			keys = []any{after.RecallTotal, after.EffectiveDate, after.RecallTotal, after.EffectiveDate, after.ID}
		}
	case "recent":
		args = nil
		predicate = "lifecycle_state IN ('active','stale') AND kind IN ('memory','direct','common')"
		order = "effective_date DESC,sort_ts_desc_key,dataset_id,id"
		seek = "(effective_date<? OR (effective_date=? AND (sort_ts_desc_key,dataset_id,id)>(?,?,?)))"
		if after != nil {
			keys = []any{after.EffectiveDate, after.EffectiveDate, after.SortKey, after.DatasetID, after.ID}
		}
	case "common", "superseded":
		predicate = "dataset_id=? AND lifecycle_state='superseded'"
		if view == "common" {
			predicate = "dataset_id=? AND lifecycle_state IN ('active','stale') AND kind='common'"
		}
		order = "sort_ts_desc_key,id"
		seek = "(sort_ts_desc_key,id)>(?,?)"
		if after != nil {
			keys = []any{after.SortKey, after.ID}
		}
	default:
		return "", nil, ErrInvalidArgument
	}
	if limit <= 0 || limit > 1000 {
		return "", nil, ErrInvalidArgument
	}
	if view != "recent" {
		if err := requireIDs(dataset); err != nil {
			return "", nil, err
		}
	}
	if after != nil {
		predicate += " AND " + seek
		args = append(args, keys...)
	}
	return `SELECT dataset_id,id,kind,title,lifecycle_state,effective_date,sort_ts_desc_key,recall_total,
		coalesce(json_extract(meta_json,'$.doc_name'),''),coalesce(json_extract(meta_json,'$.doc_label'),''),
		category,coalesce(json_extract(meta_json,'$.common_category'),''),content_hash,session_id,agent_id,
		coalesce((SELECT kind FROM agents WHERE id=memories.agent_id),''),
		created_at,updated_at,lesson_type,state_key,source_message_ids_json FROM memories WHERE ` + predicate + " ORDER BY " + order + " LIMIT ?", append(args, limit), nil
}

type UnifiedSessionPageRow struct {
	UnifiedPageCursor
	Title, ParentID, RootID string
	Depth, ChildCount       int
}

func (s *UnifiedStore) ListSessionPage(ctx context.Context, dataset, parent string, after *UnifiedPageCursor, limit int) ([]UnifiedSessionPageRow, error) {
	query, args, err := unifiedSessionPageSQL(dataset, parent, after, limit)
	if err != nil {
		return nil, err
	}
	return queryOptionalList(ctx, s.Reader(), query, func(row scanner) (UnifiedSessionPageRow, error) {
		r := UnifiedSessionPageRow{UnifiedPageCursor: UnifiedPageCursor{DatasetID: dataset}}
		err := row.Scan(&r.ID, &r.UserID, &r.AgentID, &r.SortKey, &r.Title, &r.ParentID, &r.RootID, &r.Depth, &r.ChildCount)
		return r, err
	}, args...)
}

func unifiedSessionPageSQL(dataset, parent string, after *UnifiedPageCursor, limit int) (string, []any, error) {
	if dataset == "" || limit <= 0 || limit > 1000 {
		return "", nil, ErrInvalidArgument
	}
	where := "dataset_id=? AND status<>'deleted' AND auxiliary_kind<>'codex_title'"
	args := []any{dataset}
	if parent == "" {
		where += " AND is_top_level=1"
	} else {
		where += " AND is_top_level=0 AND parent_session_id=?"
		args = append(args, parent)
	}
	if after != nil {
		where += " AND (sort_ts_desc_key,user_id,agent_id,session_id)>(?,?,?,?)"
		args = append(args, after.SortKey, after.UserID, after.AgentID, after.ID)
	}
	return "SELECT session_id,user_id,agent_id,sort_ts_desc_key,title,parent_session_id,root_session_id,nesting_depth,child_count FROM sessions WHERE " + where + " ORDER BY sort_ts_desc_key,user_id,agent_id,session_id LIMIT ?", append(args, limit), nil
}

const unifiedHeatmapSQL = `SELECT m.effective_date,count(*) FROM memories m
	WHERE m.lifecycle_state IN ('active','stale') AND m.kind IN ('memory','direct','common')
	AND m.effective_date>=? AND m.effective_date<? AND EXISTS (
		SELECT 1 FROM projects p WHERE p.dataset_id=m.dataset_id AND p.status='active' AND p.kind IN ('project','common')
	) GROUP BY m.effective_date ORDER BY m.effective_date DESC`

func (s *UnifiedStore) MemoryHeatmap(ctx context.Context, from, to string) (map[string]int, error) {
	if from == "" || to <= from {
		return nil, ErrInvalidArgument
	}
	rows, err := s.Reader().QueryContext(ctx, unifiedHeatmapSQL, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var date string
		var n int
		if err := rows.Scan(&date, &n); err != nil {
			return nil, err
		}
		out[date] = n
	}
	return out, rows.Err()
}
