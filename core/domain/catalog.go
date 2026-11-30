package domain

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

const sessionRelationsDDL = `
CREATE TABLE IF NOT EXISTS session_relations (
 dataset_id TEXT NOT NULL, session_id TEXT NOT NULL, parent_session_id TEXT NOT NULL DEFAULT '',
 root_session_id TEXT NOT NULL DEFAULT '', subagent_role TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL DEFAULT '',
 PRIMARY KEY(dataset_id,session_id)
);
CREATE INDEX IF NOT EXISTS idx_session_relations_parent ON session_relations(dataset_id,parent_session_id);
`

const catalogDDL = `
CREATE TABLE IF NOT EXISTS catalog_docs (
 dataset_id TEXT NOT NULL, doc_id TEXT NOT NULL, cognee_rowid INTEGER NOT NULL DEFAULT 0,
 kind TEXT NOT NULL CHECK(kind IN ('knowledge','common','raw_doc')),
 is_knowledge INTEGER NOT NULL CHECK(is_knowledge IN (0,1)),
 common_category TEXT NOT NULL DEFAULT '' CHECK(common_category IN ('','preference','experience')),
 lesson_type TEXT NOT NULL DEFAULT '', state_key TEXT NOT NULL DEFAULT '', category TEXT NOT NULL DEFAULT '',
 session_id TEXT NOT NULL DEFAULT '', doc_name TEXT NOT NULL DEFAULT '', doc_label TEXT NOT NULL DEFAULT '',
 raw_data_location TEXT NOT NULL DEFAULT '', content_hash TEXT NOT NULL DEFAULT '', created_at_raw TEXT NOT NULL DEFAULT '',
 created_at_ns TEXT NOT NULL DEFAULT '',
 updated_at_ns TEXT NOT NULL DEFAULT '', effective_date TEXT NOT NULL DEFAULT '', effective_date_source TEXT NOT NULL DEFAULT '',
 day_desc_key INTEGER NOT NULL DEFAULT 0, sort_ts_desc_key INTEGER NOT NULL DEFAULT 0, recall_count INTEGER NOT NULL DEFAULT 0,
 recall_desc_key INTEGER NOT NULL DEFAULT 0, pipeline_status TEXT NOT NULL DEFAULT '', source_updated_at TEXT NOT NULL DEFAULT '',
 PRIMARY KEY(dataset_id,doc_id)
);
CREATE INDEX IF NOT EXISTS idx_catalog_docs_knowledge_page ON catalog_docs(dataset_id,kind,day_desc_key,doc_id);
CREATE INDEX IF NOT EXISTS idx_catalog_docs_knowledge_page_ts ON catalog_docs(dataset_id,kind,day_desc_key,sort_ts_desc_key,doc_id);
CREATE INDEX IF NOT EXISTS idx_catalog_docs_knowledge_recall ON catalog_docs(dataset_id,kind,recall_desc_key,day_desc_key,doc_id);
CREATE INDEX IF NOT EXISTS idx_catalog_docs_common_page ON catalog_docs(dataset_id,kind,common_category,sort_ts_desc_key,doc_id);
CREATE INDEX IF NOT EXISTS idx_catalog_docs_raw_page ON catalog_docs(dataset_id,kind,sort_ts_desc_key,doc_id);
CREATE TABLE IF NOT EXISTS catalog (
 dataset_id TEXT PRIMARY KEY,
 has_snapshot INTEGER NOT NULL DEFAULT 0 CHECK(has_snapshot IN (0,1)), dataset_hex TEXT NOT NULL DEFAULT '', doc_count INTEGER NOT NULL DEFAULT 0,
 max_rowid INTEGER NOT NULL DEFAULT 0, sum_rowid INTEGER NOT NULL DEFAULT 0, max_updated_at TEXT NOT NULL DEFAULT '',
 id_checksum INTEGER NOT NULL DEFAULT 0, data_hash TEXT NOT NULL DEFAULT '', knowledge_count INTEGER NOT NULL DEFAULT 0,
 raw_doc_count INTEGER NOT NULL DEFAULT 0, common_count INTEGER NOT NULL DEFAULT 0, session_count INTEGER NOT NULL DEFAULT 0,
 session_sig TEXT NOT NULL DEFAULT '', catalog_version TEXT NOT NULL DEFAULT '', synced_at TEXT NOT NULL DEFAULT '',
 project_id TEXT NOT NULL DEFAULT '',
 publish_phase TEXT CHECK(publish_phase IN ('ok','pending','failed')),
 publish_error TEXT NOT NULL DEFAULT '', publish_error_at TEXT NOT NULL DEFAULT '',
 publish_attempts INTEGER NOT NULL DEFAULT 0, publish_updated_at TEXT NOT NULL DEFAULT '',
 publish_revision TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_catalog_publish_queue ON catalog(publish_phase,publish_updated_at,dataset_id);
CREATE INDEX IF NOT EXISTS idx_catalog_publish_project ON catalog(project_id,publish_phase);
CREATE TABLE IF NOT EXISTS catalog_doc_redirects (
 dataset_id TEXT NOT NULL, old_doc_id TEXT NOT NULL, new_doc_id TEXT NOT NULL,
 updated_at TEXT NOT NULL DEFAULT '', PRIMARY KEY(dataset_id,old_doc_id)
);
CREATE INDEX IF NOT EXISTS idx_catalog_doc_redirects_new ON catalog_doc_redirects(dataset_id,new_doc_id);
`

func (s *Store) ClearCatalogProjection(ctx context.Context) error {
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		if err := clearCatalogDocumentsTx(ctx, tx, ""); err != nil {
			return err
		}
		if err := execSQL(ctx, tx, `DELETE FROM conversation WHERE record_kind='session'`); err != nil {
			return err
		}
		return clearCatalogSnapshotsTx(ctx, tx, "")
	})
}

// Discard the projection, keeping independently retained source or recall evidence.
func clearCatalogDocumentsTx(ctx context.Context, tx *sql.Tx, filter string, args ...any) error {
	const visibleDocuments = `WHERE record_kind='document' AND visible=1`
	if err := execSQL(ctx, tx, `DELETE FROM catalog `+visibleDocuments+` AND has_provenance=0 AND has_recall=0`+filter, args...); err != nil {
		return err
	}
	return execSQL(ctx, tx, `UPDATE catalog SET visible=0,cognee_rowid=0,kind='',is_knowledge=0,common_category='',
		lesson_type='',state_key='',category='',session_id='',doc_name='',doc_label='',raw_data_location='',content_hash='',
		created_at_raw='',created_at_ns='',updated_at_ns='',effective_date='',effective_date_source='',day_desc_key=0,sort_ts_desc_key=0,
		recall_count=0,recall_desc_key=0,pipeline_status='',source_updated_at='' `+visibleDocuments+filter, args...)
}

func clearCatalogSnapshotsTx(ctx context.Context, tx *sql.Tx, filter string, args ...any) error {
	if err := execSQL(ctx, tx, `DELETE FROM catalog WHERE record_kind='dataset' AND publish_phase IS NULL AND publish_revision=''`+filter, args...); err != nil {
		return err
	}
	return execSQL(ctx, tx, `UPDATE catalog SET has_snapshot=0,
		dataset_hex='', doc_count=0, max_rowid=0, sum_rowid=0, max_updated_at='', id_checksum=0,
		data_hash='', knowledge_count=0, raw_doc_count=0, common_count=0, session_count=0, session_sig='',
		catalog_version='', synced_at='' WHERE record_kind='dataset' AND has_snapshot=1`+filter, args...)
}

func (s *Store) ListCatalogDocs(ctx context.Context, datasetID, kind string, limit int) ([]CatalogDoc, error) {
	var order string
	switch kind {
	case "knowledge":
		order = "day_desc_key,sort_ts_desc_key,doc_id"
	case "common", "raw_doc":
		order = "sort_ts_desc_key,doc_id"
	default:
		return nil, fmt.Errorf("catalog kind: %w", ErrInvalidArgument)
	}
	return queryList(ctx, s.db, scanCatalogDoc, `SELECT `+catalogDocColumns+` FROM catalog_docs
		WHERE dataset_id=? AND kind=? ORDER BY `+order+` LIMIT ?`, datasetID, kind, pageLimit(limit))
}

func (s *Store) ListCatalogSessions(ctx context.Context, datasetID string, limit int) ([]CatalogSession, error) {
	return queryList(ctx, s.db, scanCatalogSession, `SELECT `+catalogSessionColumns+` FROM conversation
		WHERE record_kind='session' AND dataset_id=? ORDER BY sort_ts_desc_key,user_id,session_id LIMIT ?`, datasetID, pageLimit(limit))
}

func (s *Store) GetCatalogSyncState(ctx context.Context, datasetID string) (CatalogSyncState, error) {
	return scanCatalogSyncState(s.db.QueryRowContext(ctx, `SELECT `+catalogSyncColumns+` FROM catalog_dataset_states WHERE has_snapshot=1 AND dataset_id=?`, datasetID))
}

type CatalogDoc struct {
	DatasetID           string
	DocID               string
	Kind                string
	IsKnowledge         bool
	CommonCategory      string
	LessonType          string
	StateKey            string
	Category            string
	SessionID           string
	DocName             string
	DocLabel            string
	RawDataLocation     string
	ContentHash         string
	CreatedAtRaw        string
	CreatedAtNS         string
	UpdatedAtNS         string
	EffectiveDate       string
	EffectiveDateSource string
	DayDescKey          int64
	SortTSDescKey       int64
	RecallCount         int
	RecallDescKey       int64
	PipelineStatus      string
	SourceUpdatedAt     string
}

const catalogDocColumns = `dataset_id, doc_id,` + catalogDocProjectionColumns

const catalogDocProjectionColumns = `kind, is_knowledge, common_category, lesson_type,
		state_key, category, session_id, doc_name, doc_label, raw_data_location, content_hash,
		created_at_raw, created_at_ns, updated_at_ns, effective_date, effective_date_source, day_desc_key,
		sort_ts_desc_key, recall_count, recall_desc_key, pipeline_status, source_updated_at`

func scanCatalogDoc(row scanner) (CatalogDoc, error) {
	var p CatalogDoc
	err := row.Scan(&p.DatasetID, &p.DocID, &p.Kind, &p.IsKnowledge, &p.CommonCategory, &p.LessonType,
		&p.StateKey, &p.Category, &p.SessionID, &p.DocName, &p.DocLabel, &p.RawDataLocation, &p.ContentHash,
		&p.CreatedAtRaw, &p.CreatedAtNS, &p.UpdatedAtNS, &p.EffectiveDate, &p.EffectiveDateSource, &p.DayDescKey,
		&p.SortTSDescKey, &p.RecallCount, &p.RecallDescKey, &p.PipelineStatus, &p.SourceUpdatedAt)
	return p, rowError(err)
}

const catalogProjectionUpsert = `INSERT INTO catalog (record_kind,visible,cognee_rowid, ` + catalogDocColumns + `)
			VALUES('document',1,0,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(dataset_id,doc_id) WHERE record_kind='document' DO UPDATE SET visible=1,
			cognee_rowid=0, kind=excluded.kind, is_knowledge=excluded.is_knowledge,
			common_category=excluded.common_category, lesson_type=excluded.lesson_type, state_key=excluded.state_key,
			category=excluded.category, session_id=excluded.session_id, doc_name=excluded.doc_name,
			doc_label=excluded.doc_label, raw_data_location=excluded.raw_data_location, content_hash=excluded.content_hash,
			created_at_raw=excluded.created_at_raw, created_at_ns=excluded.created_at_ns,
			updated_at_ns=excluded.updated_at_ns, effective_date=excluded.effective_date, effective_date_source=excluded.effective_date_source,
			day_desc_key=excluded.day_desc_key, sort_ts_desc_key=excluded.sort_ts_desc_key, recall_count=excluded.recall_count,
			recall_desc_key=excluded.recall_desc_key, pipeline_status=excluded.pipeline_status, source_updated_at=excluded.source_updated_at`

func (s *Store) UpsertCatalogDoc(ctx context.Context, p CatalogDoc) error {
	if err := requireIDs(p.DatasetID, p.DocID); err != nil {
		return err
	}
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		return execSQL(ctx, tx, catalogProjectionUpsert,
			p.DatasetID, p.DocID, p.Kind, boolToInt(p.IsKnowledge), p.CommonCategory, p.LessonType,
			p.StateKey, p.Category, p.SessionID, p.DocName, p.DocLabel, p.RawDataLocation, p.ContentHash,
			p.CreatedAtRaw, p.CreatedAtNS, p.UpdatedAtNS, p.EffectiveDate, p.EffectiveDateSource, p.DayDescKey,
			p.SortTSDescKey, p.RecallCount, p.RecallDescKey, p.PipelineStatus, p.SourceUpdatedAt)
	})
}

func (s *Store) DeleteCatalogDoc(ctx context.Context, datasetID, docID string) error {
	if err := requireIDs(datasetID, docID); err != nil {
		return err
	}
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		return clearCatalogDocumentsTx(ctx, tx, " AND dataset_id=? AND doc_id=?", datasetID, docID)
	})
}

type CatalogSession struct {
	DatasetID       string
	UserID          string
	SessionID       string
	AgentID         string
	Status          string
	StartedAt       string
	LastActivityAt  string
	SortTSDescKey   int64
	ParentSessionID string
	RootSessionID   string
	SubagentRole    string
	NestingDepth    int
	IsTopLevel      bool
	ChildCount      int
}

const catalogSessionColumns = `dataset_id, user_id, session_id, agent_id, status, started_at, last_activity_at,
		sort_ts_desc_key, parent_session_id, root_session_id, subagent_role, nesting_depth, is_top_level, child_count`

func scanCatalogSession(row scanner) (CatalogSession, error) {
	var p CatalogSession
	err := row.Scan(&p.DatasetID, &p.UserID, &p.SessionID, &p.AgentID, &p.Status, &p.StartedAt, &p.LastActivityAt,
		&p.SortTSDescKey, &p.ParentSessionID, &p.RootSessionID, &p.SubagentRole, &p.NestingDepth, &p.IsTopLevel, &p.ChildCount)
	return p, rowError(err)
}

func (s *Store) UpsertCatalogSession(ctx context.Context, p CatalogSession) error {
	if err := requireIDs(p.DatasetID, p.SessionID); err != nil {
		return err
	}
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		return execSQL(ctx, tx, `INSERT INTO conversation (record_kind,`+catalogSessionColumns+`)
			VALUES('session',?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(dataset_id,user_id,session_id) WHERE record_kind='session' DO UPDATE SET
			agent_id=excluded.agent_id, status=excluded.status, started_at=excluded.started_at,
			last_activity_at=excluded.last_activity_at, sort_ts_desc_key=excluded.sort_ts_desc_key, parent_session_id=excluded.parent_session_id,
			root_session_id=excluded.root_session_id, subagent_role=excluded.subagent_role, nesting_depth=excluded.nesting_depth,
			is_top_level=excluded.is_top_level, child_count=excluded.child_count`,
			p.DatasetID, p.UserID, p.SessionID, p.AgentID, p.Status, p.StartedAt, p.LastActivityAt,
			p.SortTSDescKey, p.ParentSessionID, p.RootSessionID, p.SubagentRole, p.NestingDepth, boolToInt(p.IsTopLevel), p.ChildCount)
	})
}

type CatalogSyncState struct {
	DatasetID      string
	DatasetHex     string
	DocCount       int
	MaxRowID       int64
	SumRowID       int64
	MaxUpdatedAt   string
	IDChecksum     int64
	DataHash       string
	KnowledgeCount int
	RawDocCount    int
	CommonCount    int
	SessionCount   int
	SessionSig     string
	CatalogVersion string
	SyncedAt       string
}

const catalogSyncColumns = `dataset_id, dataset_hex, doc_count, max_rowid, sum_rowid, max_updated_at, id_checksum,
		data_hash, knowledge_count, raw_doc_count, common_count, session_count, session_sig, catalog_version,
		synced_at`

func scanCatalogSyncState(row scanner) (CatalogSyncState, error) {
	var p CatalogSyncState
	err := row.Scan(&p.DatasetID, &p.DatasetHex, &p.DocCount, &p.MaxRowID, &p.SumRowID, &p.MaxUpdatedAt, &p.IDChecksum,
		&p.DataHash, &p.KnowledgeCount, &p.RawDocCount, &p.CommonCount, &p.SessionCount, &p.SessionSig, &p.CatalogVersion,
		&p.SyncedAt)
	return p, rowError(err)
}

func (s *Store) UpsertCatalogSyncState(ctx context.Context, p CatalogSyncState) error {
	if err := requireIDs(p.DatasetID); err != nil {
		return err
	}
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		return upsertCatalogSyncStateTx(ctx, tx, p)
	})
}

type SessionRelation struct {
	DatasetID       string
	SessionID       string
	ParentSessionID string
	RootSessionID   string
	SubagentRole    string
	UpdatedAt       string
}

const sessionRelationColumns = `dataset_id, session_id, parent_session_id, root_session_id, subagent_role, updated_at`

func scanSessionRelation(row scanner) (SessionRelation, error) {
	var r SessionRelation
	err := row.Scan(&r.DatasetID, &r.SessionID, &r.ParentSessionID, &r.RootSessionID, &r.SubagentRole, &r.UpdatedAt)
	return r, rowError(err)
}

func upsertSessionRelationTx(ctx context.Context, tx *sql.Tx, rel SessionRelation) error {
	rel.DatasetID = strings.TrimSpace(rel.DatasetID)
	rel.SessionID = strings.TrimSpace(rel.SessionID)
	rel.ParentSessionID = strings.TrimSpace(rel.ParentSessionID)
	rel.RootSessionID = strings.TrimSpace(rel.RootSessionID)
	rel.SubagentRole = strings.TrimSpace(rel.SubagentRole)
	if err := requireIDs(rel.DatasetID, rel.SessionID); err != nil {
		return err
	}
	if rel.ParentSessionID != "" && rel.ParentSessionID == rel.SessionID {
		return fmt.Errorf("session cannot be its own parent: %w", ErrInvalidArgument)
	}
	if rel.UpdatedAt == "" {
		rel.UpdatedAt = NowUTCNS()
	}
	return execSQL(ctx, tx, `INSERT INTO conversation (record_kind,`+sessionRelationColumns+`)
		VALUES('relation',?,?,?,?,?,?) ON CONFLICT(dataset_id,session_id) WHERE record_kind='relation' DO UPDATE SET
		parent_session_id=CASE WHEN excluded.parent_session_id<>'' THEN excluded.parent_session_id ELSE conversation.parent_session_id END,
		root_session_id=CASE WHEN excluded.root_session_id<>'' THEN excluded.root_session_id ELSE conversation.root_session_id END,
		subagent_role=CASE WHEN excluded.subagent_role<>'' THEN excluded.subagent_role ELSE conversation.subagent_role END,
		updated_at=excluded.updated_at`,
		rel.DatasetID, rel.SessionID, rel.ParentSessionID, rel.RootSessionID, rel.SubagentRole, rel.UpdatedAt)
}

func (s *Store) UpsertSessionRelation(ctx context.Context, rel SessionRelation) error {
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		return upsertSessionRelationTx(ctx, tx, rel)
	})
}

func (s *Store) ListSessionRelations(ctx context.Context, datasetID string) ([]SessionRelation, error) {
	datasetID = strings.TrimSpace(datasetID)
	if datasetID == "" {
		return queryList(ctx, s.db, scanSessionRelation,
			`SELECT `+sessionRelationColumns+` FROM conversation WHERE record_kind='relation' ORDER BY dataset_id, session_id`)
	}
	return queryList(ctx, s.db, scanSessionRelation,
		`SELECT `+sessionRelationColumns+` FROM conversation WHERE record_kind='relation' AND dataset_id=? ORDER BY session_id`, datasetID)
}
