package domain

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

const unifiedDefaults = "kind='app_config' AND scope_id='global' AND subject_id='' AND ref_id='global_defaults'"

func (s *UnifiedStore) RegistryRevision(ctx context.Context) (int, error) {
	var revision int
	err := s.Reader().QueryRowContext(ctx, `SELECT coalesce((SELECT json_extract(payload_json,'$.registry_revision') FROM ops_records WHERE `+unifiedDefaults+`),0)`).Scan(&revision)
	return revision, err
}

func (s *UnifiedStore) UpsertRegistryDefaults(ctx context.Context, p RegistryDefaults) error {
	if err := ValidateAccessLevel(p.Access); err != nil {
		return err
	}
	now := NowUTCMicro()
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		return execSQL(ctx, tx, `INSERT INTO ops_records(id,kind,scope_id,ref_id,status,payload_json,created_at,updated_at)
			VALUES('config:defaults','app_config','global','global_defaults','active',
			json_object('access',?,'capture',?,'auto_process',?,'registry_revision',?,
				'service_namespace',?,'runtime_catalog_imported',?,'reserved_datasets',json(?),
				'tool_graph',json(?),'host_targets',json(?),'extra',json(?)),?,?)
			ON CONFLICT(kind,scope_id,subject_id,ref_id) WHERE ref_id<>'' DO UPDATE SET
			payload_json=excluded.payload_json,updated_at=excluded.updated_at`,
			p.Access, boolToInt(p.Capture), boolToInt(p.AutoProcess), p.Revision, p.ServiceNamespace,
			boolToInt(p.RuntimeCatalogImported), defaultText(p.ReservedDatasetsJSON, "[]"),
			defaultText(p.ToolGraphJSON, "{}"), defaultText(p.HostTargetsJSON, "{}"), defaultText(p.ExtraJSON, "{}"), now, now)
	})
}

func affectedOne(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrConflict
	}
	return nil
}

func advanceUnifiedRevision(ctx context.Context, tx *sql.Tx, now string, revision ...int) error {
	if len(revision) > 1 {
		return ErrInvalidArgument
	}
	if err := execSQL(ctx, tx, `INSERT INTO ops_records(id,kind,scope_id,ref_id,status,payload_json,created_at,updated_at)
		VALUES('config:defaults','app_config','global','global_defaults','active','{"registry_revision":0}',?,?) ON CONFLICT DO NOTHING`, now, now); err != nil {
		return err
	}
	var expected *int
	if len(revision) == 1 {
		expected = &revision[0]
	}
	return affectedOne(tx.ExecContext(ctx, `UPDATE ops_records SET payload_json=json_set(payload_json,'$.registry_revision',
		coalesce(json_extract(payload_json,'$.registry_revision'),0)+1),updated_at=?
		WHERE `+unifiedDefaults+` AND (? IS NULL OR coalesce(json_extract(payload_json,'$.registry_revision'),0)=?)`, now, expected, expected))
}

func (s *UnifiedStore) GetProject(ctx context.Context, id string) (Project, error) {
	return getUnifiedProject(ctx, s.Reader(), id)
}

func getUnifiedProject(ctx context.Context, db sqlReader, id string) (Project, error) {
	return scanUnifiedProject(db.QueryRowContext(ctx, `SELECT `+unifiedProjectColumns+`
		FROM projects WHERE id=? AND kind='project' AND status<>'unbound'`, id))
}

const unifiedProjectColumns = `id,dataset_id,name,dataset_name,code_dataset_id,aliases_json,status,
		auto_capture,auto_capture_version,auto_capture_updated_at,auto_capture_reason,auto_capture_actor,tool_graph_json,
		coalesce(json_extract(config_json,'$.code_enabled'),0),coalesce(json_extract(config_json,'$.code_configured'),0),
		coalesce(json_extract(config_json,'$.source'),''),coalesce(json_extract(config_json,'$.desired_revision'),0),
		coalesce(json_extract(config_json,'$.operation_id'),''),coalesce(json_extract(config_json,'$.import_acl'),0),
		coalesce(json_extract(config_json,'$.applied'),'{}'),coalesce(json_extract(config_json,'$.extra'),'{}')`

func scanUnifiedProject(row scanner) (p Project, err error) {
	var aliases string
	err = row.Scan(&p.ID, &p.DatasetID, &p.Name, &p.DatasetName, &p.CodeDatasetID, &aliases, &p.Status,
		&p.AutoCapture, &p.AutoCaptureVersion, &p.AutoCaptureUpdatedAt, &p.AutoCaptureReason, &p.AutoCaptureActor, &p.ToolGraphJSON,
		&p.CodeEnabled, &p.CodeConfigured, &p.Source, &p.DesiredRevision, &p.OperationID, &p.ImportACL, &p.AppliedJSON, &p.ExtraJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNotFound
	}
	if err != nil {
		return p, err
	}
	return p, json.Unmarshal([]byte(aliases), &p.Aliases)
}

// UpsertProject creates, updates or reattaches a project under a registry revision.
func (s *UnifiedStore) UpsertProject(ctx context.Context, p Project, revision ...int) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		return upsertUnifiedProject(ctx, tx, p, revision...)
	})
}

func upsertUnifiedProject(ctx context.Context, tx *sql.Tx, p Project, revision ...int) error {
	if err := requireIDs(p.ID, p.DatasetID, p.Name); err != nil {
		return err
	}
	paths := make([]string, 0, len(p.Aliases))
	for _, alias := range p.Aliases {
		if !filepath.IsAbs(alias) || strings.ContainsRune(alias, 0) {
			return ErrInvalidArgument
		}
		paths = append(paths, filepath.Clean(alias))
	}
	aliases, err := json.Marshal(paths)
	if err != nil {
		return err
	}
	now := NowUTCMicro()
	var activeDataset string
	err = tx.QueryRowContext(ctx, `SELECT dataset_id FROM projects WHERE id=? AND status<>'unbound'`, p.ID).Scan(&activeDataset)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	rebind := activeDataset != "" && activeDataset != p.DatasetID
	if len(revision) > 0 || rebind {
		if err := advanceUnifiedRevision(ctx, tx, now, revision...); err != nil {
			return err
		}
	}
	if rebind {
		if err := unbindUnifiedProject(ctx, tx, p.ID, activeDataset, now); err != nil {
			return err
		}
	}
	if activeDataset == "" {
		if err := execSQL(ctx, tx, `DELETE FROM acl_overrides WHERE target_kind='project' AND target_id=?`, p.ID); err != nil {
			return err
		}
	}
	return affectedOne(tx.ExecContext(ctx, `INSERT INTO projects(dataset_id,id,kind,name,dataset_name,code_dataset_id,
			aliases_json,is_protected,auto_capture,auto_capture_version,auto_capture_updated_at,auto_capture_reason,auto_capture_actor,
			tool_graph_json,config_json,created_at,updated_at)
			VALUES(?,?,'project',?,?,?,?,?,?,?,?,?,?,?,json_object('code_enabled',?,'code_configured',?,'source',?,
			'desired_revision',?,'operation_id',?,'import_acl',?,'applied',json(?),'extra',json(?)),?,?)
			ON CONFLICT(dataset_id) DO UPDATE SET name=excluded.name,dataset_name=excluded.dataset_name,
			code_dataset_id=excluded.code_dataset_id,aliases_json=excluded.aliases_json,is_protected=excluded.is_protected,
			auto_capture=excluded.auto_capture,auto_capture_version=max(projects.auto_capture_version,excluded.auto_capture_version)
				+(projects.auto_capture<>excluded.auto_capture AND excluded.auto_capture_version<=projects.auto_capture_version),
			auto_capture_updated_at=excluded.auto_capture_updated_at,auto_capture_reason=excluded.auto_capture_reason,
			auto_capture_actor=excluded.auto_capture_actor,tool_graph_json=excluded.tool_graph_json,
			config_json=json_patch(projects.config_json,excluded.config_json),
			status=CASE WHEN projects.status='unbound' THEN 'active' ELSE projects.status END,deleted_at='',updated_at=excluded.updated_at
			WHERE projects.id=excluded.id AND projects.kind='project' AND projects.status IN ('active','unbound')`,
		p.DatasetID, p.ID, p.Name, p.DatasetName, p.CodeDatasetID, string(aliases), isProtectedProject(p),
		p.AutoCapture, p.AutoCaptureVersion, p.AutoCaptureUpdatedAt, p.AutoCaptureReason, p.AutoCaptureActor, defaultText(p.ToolGraphJSON, "{}"),
		p.CodeEnabled, p.CodeConfigured, p.Source, p.DesiredRevision, p.OperationID, p.ImportACL,
		defaultText(p.AppliedJSON, "{}"), defaultText(p.ExtraJSON, "{}"), now, now))
}

func (s *UnifiedStore) GetACLOverride(ctx context.Context, kind, id, agent string) (ACLOverride, error) {
	var o ACLOverride
	o.TargetKind, o.TargetID, o.AgentID = kind, id, agent
	err := s.Reader().QueryRowContext(ctx, `SELECT access,capture,auto_process FROM acl_overrides WHERE target_kind=? AND target_id=? AND agent_id=?`, kind, id, agent).
		Scan(&o.Access, &o.Capture, &o.AutoProcess)
	if errors.Is(err, sql.ErrNoRows) {
		return o, ErrNotFound
	}
	return o, err
}

func (s *UnifiedStore) SetACLOverride(ctx context.Context, o ACLOverride, revision ...int) error {
	if err := requireIDs(o.TargetID, o.AgentID); err != nil {
		return err
	}
	if o.TargetKind != "project" && o.TargetKind != "common" {
		return ErrInvalidArgument
	}
	if o.Access != nil && *o.Access != AccessNone && *o.Access != AccessRead && *o.Access != AccessMaintain {
		return ErrInvalidArgument
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		var ok bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM projects WHERE kind=? AND id=? AND status='active' AND is_protected=0)
			AND EXISTS(SELECT 1 FROM agents WHERE id=? AND archived=0 AND retired_at='')`, o.TargetKind, o.TargetID, o.AgentID).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		now := NowUTCMicro()
		if err := advanceUnifiedRevision(ctx, tx, now, revision...); err != nil {
			return err
		}
		if o.Access == nil && o.Capture == nil && o.AutoProcess == nil {
			return execSQL(ctx, tx, `DELETE FROM acl_overrides WHERE target_kind=? AND target_id=? AND agent_id=?`, o.TargetKind, o.TargetID, o.AgentID)
		}
		return execSQL(ctx, tx, `INSERT INTO acl_overrides(target_kind,target_id,agent_id,access,capture,auto_process,created_at,updated_at)
			VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(target_kind,target_id,agent_id) DO UPDATE SET
			access=excluded.access,capture=excluded.capture,auto_process=excluded.auto_process,updated_at=excluded.updated_at`,
			o.TargetKind, o.TargetID, o.AgentID, o.Access, o.Capture, o.AutoProcess, now, now)
	})
}

// DeleteProject unbinds the current dataset, or checks an explicit dataset and revision.
func (s *UnifiedStore) DeleteProject(ctx context.Context, id string, guard ...any) error {
	if err := requireIDs(id); err != nil {
		return err
	}
	var dataset string
	var revision []int
	switch len(guard) {
	case 0:
	case 2:
		var ok bool
		dataset, ok = guard[0].(string)
		expected, valid := guard[1].(int)
		if !ok || !valid || requireIDs(dataset) != nil {
			return ErrInvalidArgument
		}
		revision = []int{expected}
	default:
		return ErrInvalidArgument
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		if dataset == "" {
			p, err := getUnifiedProject(ctx, tx, id)
			if err != nil {
				return err
			}
			if isProtectedProject(p) {
				return ErrProjectProtected
			}
			dataset = p.DatasetID
		}
		now := NowUTCMicro()
		if err := advanceUnifiedRevision(ctx, tx, now, revision...); err != nil {
			return err
		}
		if err := unbindUnifiedProject(ctx, tx, id, dataset, now); err != nil {
			return err
		}
		return execSQL(ctx, tx, `DELETE FROM acl_overrides WHERE target_kind='project' AND target_id=?`, id)
	})
}

func unbindUnifiedProject(ctx context.Context, tx *sql.Tx, id, dataset, now string) error {
	if err := affectedOne(tx.ExecContext(ctx, `UPDATE projects SET status='unbound',deleted_at=?,updated_at=?
			WHERE id=? AND dataset_id=? AND status='active' AND kind='project' AND is_protected=0`, now, now, id, dataset)); err != nil {
		return err
	}
	if err := execSQL(ctx, tx, `UPDATE messages SET capture_phase='cancelled_project_removed',
			extract_phase='cancelled_project_removed',updated_at=? WHERE dataset_id=? AND project_id=?
			AND capture_phase IN ('pending','failed') AND extract_result_unknown=0
			AND extract_phase NOT IN ('claimed','dispatched','engine_waiting','engine_started')`, now, dataset, id); err != nil {
		return err
	}
	if err := execSQL(ctx, tx, `INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,payload_json,created_at,updated_at)
			SELECT 'unbound:owner:'||json_array(dataset_id,session_id,agent_id,user_id),'removed_owner',dataset_id,session_id,
			json_array(agent_id,user_id),'archived',json_object('project_id',?,'agent_id',agent_id,'user_id',user_id,'removed_at',?),?,?
			FROM (SELECT session_id,agent_id,user_id,dataset_id FROM sessions WHERE dataset_id=?
			UNION SELECT session_id,agent_id,user_id,dataset_id FROM messages WHERE dataset_id=?)
			WHERE session_id<>'' ON CONFLICT(kind,scope_id,subject_id,ref_id) WHERE ref_id<>''
			DO UPDATE SET payload_json=excluded.payload_json,updated_at=excluded.updated_at`, id, now, now, now, dataset, dataset); err != nil {
		return err
	}
	return removeUnifiedBindings(ctx, tx, id, dataset, now)
}

func removeUnifiedBindings(ctx context.Context, tx *sql.Tx, id, dataset, now string) error {
	rows, err := tx.QueryContext(ctx, `SELECT ref_id,coalesce(json_extract(payload_json,'$.session_id'),'') FROM ops_records
		WHERE kind='session_binding' AND json_extract(payload_json,'$.project_id')=?`, id)
	if err != nil {
		return err
	}
	type binding struct{ key, session string }
	var bindings []binding
	for rows.Next() {
		var b binding
		if err := rows.Scan(&b.key, &b.session); err != nil {
			rows.Close()
			return err
		}
		bindings = append(bindings, b)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, b := range bindings {
		if b.session == "" {
			b.session = SessionIDForBindingKey(b.key)
		}
		for _, key := range []string{b.key, b.session} {
			if err := execSQL(ctx, tx, `INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,payload_json,created_at,updated_at)
				VALUES('unbound:binding:'||json_array(?,?,?),'removed_binding',?,?,?,'archived',json_object('project_id',?,'removed_at',?),?,?)
				ON CONFLICT(kind,scope_id,subject_id,ref_id) WHERE ref_id<>''
				DO UPDATE SET payload_json=excluded.payload_json,updated_at=excluded.updated_at`, dataset, b.session, key, dataset, b.session, key, id, now, now, now); err != nil {
				return err
			}
		}
		if err := execSQL(ctx, tx, `DELETE FROM ops_records WHERE kind='session_binding' AND scope_id='' AND subject_id='' AND ref_id=?`, b.key); err != nil {
			return err
		}
	}
	return nil
}

// UnifiedMessage carries the immutable archive identity and the initial queue state.
type UnifiedMessage struct {
	TaskID, EntryID, CaptureKey, NativeIdempotencyKey                        string
	DatasetID, ProjectID, SessionID, AgentID, UserID                         string
	Kind, DeliveryPurpose, ArchiveState, AuxiliaryKind                       string
	CapturePhase, ExtractPhase, SessionEndPhase, BatchID, AttemptID, ReadyAt string
	PayloadJSON, MetaJSON, EventAt                                           string
}

func (s *UnifiedStore) InsertMessage(ctx context.Context, m UnifiedMessage) (int64, error) {
	if err := requireIDs(m.DatasetID, m.ProjectID, m.SessionID, m.Kind, m.EventAt); err != nil {
		return 0, err
	}
	if m.MetaJSON == "" {
		m.MetaJSON = "{}"
	}
	if m.CapturePhase == "" {
		m.CapturePhase = "pending"
	}
	if m.ExtractPhase == "" {
		m.ExtractPhase = "not_required"
	}
	if m.DeliveryPurpose == "" {
		m.DeliveryPurpose = "qa"
	}
	var row int64
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		return insertUnifiedMessage(ctx, tx, m, &row)
	})
	if err != nil {
		return 0, err
	}
	return row, nil
}

func insertUnifiedMessage(ctx context.Context, tx *sql.Tx, m UnifiedMessage, row *int64) error {
	err := tx.QueryRowContext(ctx, `INSERT INTO messages(task_id,entry_id,capture_key,native_idem_key,dataset_id,project_id,session_id,agent_id,user_id,
			kind,delivery_purpose,archive_state,auxiliary_kind,capture_phase,extract_phase,session_end_phase,extract_batch_id,extract_attempt_id,extract_ready_at,payload_json,meta_json,event_at,updated_at)
			SELECT nullif(?,''),?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,? FROM projects WHERE id=? AND dataset_id=? AND status='active'
			RETURNING row_id`, m.TaskID, m.EntryID, m.CaptureKey, m.NativeIdempotencyKey, m.DatasetID, m.ProjectID, m.SessionID, m.AgentID, m.UserID,
		m.Kind, m.DeliveryPurpose, m.ArchiveState, m.AuxiliaryKind, m.CapturePhase, m.ExtractPhase, m.SessionEndPhase, m.BatchID, m.AttemptID, m.ReadyAt, m.PayloadJSON, m.MetaJSON, m.EventAt, NowUTCMicro(), m.ProjectID, m.DatasetID).Scan(row)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrForbidden
	}
	if err != nil {
		return err
	}
	if m.ArchiveState == "available" || m.ArchiveState == "legacy_missing" {
		return RecomputeSessionSummaryTx(ctx, tx, m.DatasetID, m.SessionID)
	}
	return nil
}

type UnifiedCommitLease struct {
	ProjectID, DatasetID, AgentID, AttemptID, BatchID string
	RegistryRevision, AutoCaptureVersion              int
	Automatic                                         bool
}

type UnifiedMessageVersion struct {
	RowID     int64
	UpdatedAt string
}

// UnifiedGroupCommit identifies the lease's members for one engine group key.
type UnifiedGroupCommit struct {
	InputDigest string
	Members     []UnifiedMessageVersion
}

type UnifiedDocCommit struct {
	ContentHash string
	Member      UnifiedMessageVersion
}

func authorizeUnifiedCommit(ctx context.Context, tx *sql.Tx, l UnifiedCommitLease) error {
	if err := requireIDs(l.ProjectID, l.DatasetID, l.AgentID, l.AttemptID, l.BatchID); err != nil {
		return err
	}
	acl, revision, err := unifiedGatewayAccess(ctx, tx, l.ProjectID, l.DatasetID, l.AgentID)
	if err != nil {
		return err
	}
	if acl.Access != AccessMaintain || l.Automatic && !acl.CanAutoProcess {
		return ErrForbidden
	}
	if revision != l.RegistryRevision || acl.AutoCaptureVersion != l.AutoCaptureVersion {
		return ErrConflict
	}
	return nil
}

func advanceUnifiedMember(ctx context.Context, tx *sql.Tx, l UnifiedCommitLease, m UnifiedMessageVersion, documentID, digest, now string) error {
	if m.RowID <= 0 || m.UpdatedAt == "" {
		return ErrInvalidArgument
	}
	return affectedOne(tx.ExecContext(ctx, `UPDATE messages SET extract_phase='succeeded',extract_result_unknown=0,updated_at=?
		WHERE row_id=? AND updated_at=? AND dataset_id=? AND project_id=? AND extract_batch_id=? AND extract_attempt_id=?
		AND capture_phase='saved' AND extract_phase IN ('claimed','dispatched','engine_waiting','engine_started')
		AND ((?='' AND archive_state='available' AND kind IN ('capture_qa','capture_trace'))
		OR (?<>'' AND kind='document' AND json_extract(meta_json,'$.document_id')=?
			AND EXISTS(SELECT 1 FROM memories WHERE dataset_id=? AND id=? AND content_hash=? AND lifecycle_state IN ('active','stale'))))`,
		now, m.RowID, m.UpdatedAt, l.DatasetID, l.ProjectID, l.BatchID, l.AttemptID, documentID, documentID, documentID, l.DatasetID, documentID, digest))
}

// BuildGroupCommitHook borrows the engine transaction. Its caller must return any error from the transaction body.
func BuildGroupCommitHook(l UnifiedCommitLease, groups map[string]UnifiedGroupCommit) func(context.Context, *sql.Tx, string, string) error {
	return func(ctx context.Context, tx *sql.Tx, key, digest string) error {
		if err := authorizeUnifiedCommit(ctx, tx, l); err != nil {
			return err
		}
		g, ok := groups[key]
		if !ok || key == "" || digest == "" || len(g.Members) == 0 || g.InputDigest != "" && g.InputDigest != digest {
			return ErrConflict
		}
		now := NowUTCMicro()
		entryIDs := make([]string, 0, len(g.Members))
		for _, m := range g.Members {
			if err := advanceUnifiedMember(ctx, tx, l, m, "", "", now); err != nil {
				return err
			}
			var entryID string
			if err := tx.QueryRowContext(ctx, `SELECT entry_id FROM messages WHERE row_id=?`, m.RowID).Scan(&entryID); err != nil {
				return err
			}
			if entryID == "" {
				return ErrConflict
			}
			entryIDs = append(entryIDs, entryID)
		}
		entries, err := json.Marshal(entryIDs)
		if err != nil {
			return err
		}
		return affectedOne(tx.ExecContext(ctx, `INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,payload_json,created_at,updated_at)
			VALUES('group:'||json_array(?,?,?),'extract_group_run',?,?,?,'committed',json_object('group_input_digest',?,'entry_ids',json(?)),?,?)
			ON CONFLICT(kind,scope_id,subject_id,ref_id) WHERE ref_id<>'' DO UPDATE SET
				status=excluded.status,error_code='',payload_json=excluded.payload_json,updated_at=excluded.updated_at
			WHERE ops_records.status IN ('running','failed')`, l.DatasetID, l.AttemptID, key, l.DatasetID, l.AttemptID, key, digest, string(entries), now, now))
	}
}

func BuildDocCommitHook(l UnifiedCommitLease, docs map[string]UnifiedDocCommit) func(context.Context, *sql.Tx, string, string) error {
	return func(ctx context.Context, tx *sql.Tx, id, digest string) error {
		if err := authorizeUnifiedCommit(ctx, tx, l); err != nil {
			return err
		}
		d, ok := docs[id]
		if !ok || id == "" || digest == "" || d.ContentHash != digest {
			return ErrConflict
		}
		return advanceUnifiedMember(ctx, tx, l, d.Member, id, digest, NowUTCMicro())
	}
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
}

func (s *UnifiedStore) ListMemoryPage(ctx context.Context, view, dataset string, after *UnifiedPageCursor, limit int) ([]UnifiedMemoryPageRow, error) {
	query, args, err := unifiedMemoryPageSQL(view, dataset, after, limit)
	if err != nil {
		return nil, err
	}
	rows, err := s.Reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UnifiedMemoryPageRow
	for rows.Next() {
		var r UnifiedMemoryPageRow
		if err := rows.Scan(&r.DatasetID, &r.ID, &r.Kind, &r.Title, &r.LifecycleState, &r.EffectiveDate, &r.SortKey, &r.RecallTotal,
			&r.DocName, &r.DocLabel, &r.Category, &r.CommonCategory, &r.ContentHash, &r.SessionID, &r.AgentID, &r.AgentKind, &r.CreatedAt,
			&r.UpdatedAt, &r.LessonType, &r.StateKey); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func unifiedMemoryPageSQL(view, dataset string, after *UnifiedPageCursor, limit int) (string, []any, error) {
	predicate := "dataset_id=? AND lifecycle_state IN ('active','stale') AND kind IN ('memory','direct')"
	var args []any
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
		args = append(args, dataset)
	}
	if after != nil {
		predicate += " AND " + seek
		args = append(args, keys...)
	}
	return `SELECT dataset_id,id,kind,title,lifecycle_state,effective_date,sort_ts_desc_key,recall_total,
		coalesce(json_extract(meta_json,'$.doc_name'),''),coalesce(json_extract(meta_json,'$.doc_label'),''),
		category,coalesce(json_extract(meta_json,'$.common_category'),''),content_hash,session_id,agent_id,
		coalesce((SELECT kind FROM agents WHERE id=memories.agent_id),''),
		created_at,updated_at,lesson_type,state_key FROM memories WHERE ` + predicate + " ORDER BY " + order + " LIMIT ?", append(args, limit), nil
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
	rows, err := s.Reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UnifiedSessionPageRow
	for rows.Next() {
		r := UnifiedSessionPageRow{UnifiedPageCursor: UnifiedPageCursor{DatasetID: dataset}}
		if err := rows.Scan(&r.ID, &r.UserID, &r.AgentID, &r.SortKey, &r.Title, &r.ParentID, &r.RootID, &r.Depth, &r.ChildCount); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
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

const unifiedHeatmapSQL = `SELECT effective_date,count(*) FROM memories
	WHERE lifecycle_state IN ('active','stale') AND kind IN ('memory','direct','common')
	AND effective_date>=? AND effective_date<? GROUP BY effective_date ORDER BY effective_date DESC`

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

func (s *UnifiedStore) RecordRecallQuery(ctx context.Context, in RecallEventInput) (bool, error) {
	return s.recordUnifiedRecall(ctx, in, true)
}

func (s *UnifiedStore) RecordRecallEvent(ctx context.Context, in RecallEventInput) (bool, error) {
	return s.recordUnifiedRecall(ctx, in, false)
}

func (s *UnifiedStore) recordUnifiedRecall(ctx context.Context, in RecallEventInput, countQuery bool) (bool, error) {
	if err := requireIDs(in.AgentID, in.EventID); err != nil {
		return false, err
	}
	if !validRecallChannel(in.Channel) || len(in.Hits) > 100 || (!countQuery && len(in.Hits) == 0) {
		return false, ErrInvalidArgument
	}
	hits := slices.Clone(in.Hits)
	for _, hit := range hits {
		if err := requireIDs(hit.DatasetID, hit.DocumentID); err != nil {
			return false, err
		}
	}
	slices.SortFunc(hits, func(a, b RecallHit) int {
		if cmp := strings.Compare(a.DatasetID, b.DatasetID); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.DocumentID, b.DocumentID)
	})
	hits = slices.Compact(hits)
	hash, err := recallEventRequestHash(in.Channel, hits, in.Queries)
	if err != nil {
		return false, err
	}
	eventHits := make([]map[string]string, 0, len(hits))
	for _, h := range hits {
		eventHits = append(eventHits, map[string]string{"dataset_id": h.DatasetID, "document_id": h.DocumentID})
	}
	payload, err := json.Marshal(map[string]any{"channel": in.Channel, "request_hash": hash, "query_hit_count": len(hits), "queries": in.Queries, "hits": eventHits})
	if err != nil {
		return false, err
	}
	now := in.ReceivedAt
	if now == "" {
		now = NowUTCMicro()
	}
	inserted := false
	err = s.WriteTx(ctx, func(tx *sql.Tx) error {
		var existing string
		err := tx.QueryRowContext(ctx, `SELECT coalesce(json_extract(payload_json,'$.request_hash'),'') FROM ops_records
			WHERE kind='recall_event' AND scope_id='' AND subject_id=? AND ref_id=?`, in.AgentID, in.EventID).Scan(&existing)
		if err == nil {
			if existing != hash {
				return ErrConflict
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := execSQL(ctx, tx, `INSERT INTO ops_records(id,kind,subject_id,ref_id,status,payload_json,created_at,updated_at)
			VALUES('recall:event:'||json_array(?,?),'recall_event',?,?,'committed',?,?,?)`, in.AgentID, in.EventID, in.AgentID, in.EventID, string(payload), now, now); err != nil {
			return err
		}
		for _, hit := range hits {
			if err := incrementUnifiedRecall(ctx, tx, hit, in.Channel, now); err != nil {
				return err
			}
		}
		if countQuery {
			if err := recordUnifiedRecallStat(ctx, tx, in.Channel, len(hits), now); err != nil {
				return err
			}
		}
		inserted = true
		return nil
	})
	return inserted && err == nil, err
}

func incrementUnifiedRecall(ctx context.Context, tx *sql.Tx, h RecallHit, channel, now string) error {
	automatic, explicit := channel == "automatic", channel == "explicit"
	res, err := tx.ExecContext(ctx, `UPDATE memories SET recall_total=recall_total+1,meta_json=json_set(meta_json,
		'$.recall_auto',coalesce(json_extract(meta_json,'$.recall_auto'),0)+?,
		'$.recall_explicit',coalesce(json_extract(meta_json,'$.recall_explicit'),0)+?,
		'$.recall_rev',coalesce(json_extract(meta_json,'$.recall_rev'),0)+1,
		'$.last_recalled_at',max(coalesce(json_extract(meta_json,'$.last_recalled_at'),''),?)) WHERE dataset_id=? AND id=?`,
		automatic, explicit, now, h.DatasetID, h.DocumentID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil || n > 0 {
		return err
	}
	return execSQL(ctx, tx, `INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,payload_json,created_at,updated_at)
		VALUES('recall:count:'||json_array(?,?),'recall_count',?,?,'count','active',
			json_object('total_hits',1,'auto_hits',?,'explicit_hits',?,'rev',1,'last_recalled_at',?),?,?)
		ON CONFLICT(kind,scope_id,subject_id,ref_id) WHERE ref_id<>'' DO UPDATE SET
			payload_json=json_set(ops_records.payload_json,
			'$.total_hits',coalesce(json_extract(ops_records.payload_json,'$.total_hits'),0)+1,
			'$.auto_hits',coalesce(json_extract(ops_records.payload_json,'$.auto_hits'),0)+?,
			'$.explicit_hits',coalesce(json_extract(ops_records.payload_json,'$.explicit_hits'),0)+?,
			'$.rev',coalesce(json_extract(ops_records.payload_json,'$.rev'),0)+1,
			'$.last_recalled_at',max(coalesce(json_extract(ops_records.payload_json,'$.last_recalled_at'),''),?)),updated_at=?`,
		h.DatasetID, h.DocumentID, h.DatasetID, h.DocumentID, automatic, explicit, now, now, now, automatic, explicit, now, now)
}

func (s *UnifiedStore) RecallCount(ctx context.Context, dataset, id string) (RecallDocCount, error) {
	out := RecallDocCount{DatasetID: dataset, DocumentID: id}
	err := s.Reader().QueryRowContext(ctx, `SELECT recall_total,coalesce(json_extract(meta_json,'$.recall_auto'),0),
		coalesce(json_extract(meta_json,'$.recall_explicit'),0),coalesce(json_extract(meta_json,'$.last_recalled_at'),''),
		coalesce(json_extract(meta_json,'$.recall_rev'),0) FROM memories WHERE dataset_id=? AND id=?
		UNION ALL SELECT json_extract(payload_json,'$.total_hits'),json_extract(payload_json,'$.auto_hits'),
		json_extract(payload_json,'$.explicit_hits'),json_extract(payload_json,'$.last_recalled_at'),json_extract(payload_json,'$.rev')
		FROM ops_records WHERE kind='recall_count' AND scope_id=? AND subject_id=? AND ref_id='count' LIMIT 1`,
		dataset, id, dataset, id).Scan(&out.TotalHits, &out.AutoHits, &out.ExplicitHits, &out.LastRecalledAt, &out.Rev)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	return out, err
}

type UnifiedUnknownResolution struct {
	Extraction, SessionEnd string
}

// ReconcileUnknownAttempt resolves each lease from its own receipts and only
// requeues uncommitted work after positively establishing termination.
func (s *UnifiedStore) ReconcileUnknownAttempt(ctx context.Context, dataset string, rowID int64) (UnifiedUnknownResolution, error) {
	var out UnifiedUnknownResolution
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		var extractUnknown, endUnknown, deleted, fallback bool
		var entry, session, extractAttempt, endAttempt string
		var extractPhase, endPhase string
		err := tx.QueryRowContext(ctx, `SELECT entry_id,session_id,extract_attempt_id,coalesce(json_extract(meta_json,'$.session_end_attempt_id'),''),
			extract_result_unknown,coalesce(json_extract(meta_json,'$.session_end_result_unknown'),0),extract_phase,session_end_phase,
			archive_state='deleted',delivery_purpose='in_session_pending'
			FROM messages WHERE dataset_id=? AND row_id=?`, dataset, rowID).Scan(&entry, &session, &extractAttempt, &endAttempt,
			&extractUnknown, &endUnknown, &extractPhase, &endPhase, &deleted, &fallback)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if deleted {
			return ErrConflict
		}
		if extractUnknown {
			out.Extraction, err = resolveUnifiedAttempt(ctx, tx, dataset, session, entry, extractAttempt, extractPhase, false)
			if err != nil {
				return err
			}
		}
		if endUnknown {
			out.SessionEnd, err = resolveUnifiedAttempt(ctx, tx, dataset, session, entry, endAttempt, endPhase, true)
			if err != nil {
				return err
			}
		}
		// Either unresolved stage can still be in flight on this same row.
		if out.Extraction == "queued" && out.SessionEnd == "unknown" {
			out.Extraction = "unknown"
		}
		if out.SessionEnd == "queued" && out.Extraction == "unknown" {
			out.SessionEnd = "unknown"
		}
		now := NowUTCMicro()
		if out.Extraction != "" && out.Extraction != "unknown" {
			requeue := out.Extraction == "queued"
			if fallback && (requeue || out.Extraction == "evidence_rejected") {
				out.Extraction = "in_session_failed"
			}
			if err := execSQL(ctx, tx, `UPDATE messages SET extract_phase=?,extract_result_unknown=0,updated_at=?,
				extract_ready_at=CASE WHEN ? THEN CASE WHEN ? THEN ? ELSE '' END ELSE extract_ready_at END,
				extract_attempt_id=CASE WHEN ? THEN '' ELSE extract_attempt_id END,
				extract_batch_id=CASE WHEN ? AND session_end_phase='' THEN '' ELSE extract_batch_id END,
				meta_json=json_set(meta_json,'$.extract_checked_at',?) WHERE row_id=?`, out.Extraction, now,
				out.Extraction == "in_session_failed", requeue, now, requeue, requeue, now, rowID); err != nil {
				return err
			}
		}
		if out.SessionEnd != "" && out.SessionEnd != "unknown" {
			return execSQL(ctx, tx, `UPDATE messages SET session_end_phase=?,updated_at=?,
				meta_json=json_set(meta_json,'$.session_end_result_unknown',0,'$.session_end_checked_at',?,
					'$.session_end_attempt_id',CASE WHEN ?='queued' THEN '' ELSE json_extract(meta_json,'$.session_end_attempt_id') END)
				WHERE row_id=?`, out.SessionEnd, now, now, out.SessionEnd, rowID)
		}
		return nil
	})
	if err != nil {
		return UnifiedUnknownResolution{}, err
	}
	return out, nil
}

func resolveUnifiedAttempt(ctx context.Context, tx *sql.Tx, dataset, session, entry, attempt, phase string, end bool) (string, error) {
	switch phase {
	case "succeeded", "reviewed_empty", "in_session_committed", "cancelled_project_removed":
		return phase, nil
	}
	if attempt == "" || entry == "" {
		return "unknown", nil
	}
	var state string
	err := tx.QueryRowContext(ctx, `WITH receipts AS (
		SELECT json_extract(j.value,'$.outcome') AS outcome
		FROM ops_records a,json_each(a.payload_json,'$.entries') j
		WHERE a.kind='extract_attempt' AND a.scope_id=?1 AND a.ref_id=?4 AND a.subject_id IN ('',?2)
		AND a.status='committed' AND json_extract(j.value,'$.entry_id')=?3
	) SELECT CASE
		WHEN EXISTS(SELECT 1 FROM receipts WHERE outcome IN ('reviewed_empty','processed_no_lesson')) THEN 'reviewed_empty'
		WHEN EXISTS(SELECT 1 FROM receipts WHERE outcome IN ('succeeded','lesson_committed','accepted')) THEN 'succeeded'
		WHEN EXISTS(SELECT 1 FROM ops_records g,json_each(g.payload_json,'$.entry_ids') j
			WHERE NOT ?5 AND g.kind='extract_group_run' AND g.scope_id=?1 AND g.status='committed' AND j.value=?3
			AND json_array_length(g.payload_json,'$.document_ids')>0) THEN 'succeeded'
		WHEN EXISTS(SELECT 1 FROM ops_records g,json_each(g.payload_json,'$.entry_ids') j
			WHERE NOT ?5 AND g.kind='extract_group_run' AND g.scope_id=?1 AND g.status='committed' AND j.value=?3
			AND (json_type(g.payload_json,'$.document_ids')='null' OR
				(json_type(g.payload_json,'$.document_ids')='array' AND json_array_length(g.payload_json,'$.document_ids')=0)))
			THEN 'reviewed_empty'
		WHEN EXISTS(SELECT 1 FROM ops_records g WHERE NOT ?5 AND g.kind='extract_group_run' AND g.scope_id=?1
			AND g.subject_id=?4 AND g.status='failed' AND g.error_code='evidence_rejected'
			AND coalesce(json_extract(g.payload_json,'$.terminated_at'),'')<>'') THEN 'evidence_rejected'
		WHEN EXISTS(SELECT 1 FROM ops_records a WHERE a.kind='extract_attempt' AND a.scope_id=?1 AND a.ref_id=?4 AND a.subject_id IN ('',?2)
			AND (a.status='failed' OR (a.status='committed' AND json_type(a.payload_json,'$.entries')='array'))
			AND coalesce(json_extract(a.payload_json,'$.terminated_at'),'')<>'') THEN 'queued'
		ELSE 'unknown' END`, dataset, session, entry, attempt, end).Scan(&state)
	return state, err
}

// CheckHotQueryPlans checks the same SQL used by the paging and heatmap readers.
func (s *UnifiedStore) CheckHotQueryPlans(ctx context.Context, dataset, parent string) error {
	explain := func(index, query string, args ...any) error {
		rows, err := s.Reader().QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		found := false
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				return err
			}
			if strings.Contains(detail, "USE TEMP B-TREE") {
				return fmt.Errorf("%s uses a temporary B-tree", index)
			}
			found = found || strings.Contains(detail, index)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("query skipped %s", index)
		}
		return nil
	}
	cursor := &UnifiedPageCursor{EffectiveDate: "2026-12-05", DatasetID: dataset, ID: "cursor", SortKey: -100}
	for _, test := range []struct{ view, index string }{
		{"project_date", "idx_memories_project_date"}, {"project_recall", "idx_memories_project_recall"},
		{"recent", "idx_memories_recent_all"}, {"common", "idx_memories_common_date"}, {"superseded", "idx_memories_superseded"},
	} {
		query, args, err := unifiedMemoryPageSQL(test.view, dataset, cursor, 10)
		if err != nil {
			return err
		}
		if err := explain(test.index, query, args...); err != nil {
			return err
		}
	}
	for _, test := range []struct{ parent, index string }{{"", "idx_sessions_top_level"}, {parent, "idx_sessions_parent"}} {
		query, args, err := unifiedSessionPageSQL(dataset, test.parent, cursor, 10)
		if err != nil {
			return err
		}
		if err := explain(test.index, query, args...); err != nil {
			return err
		}
	}
	return explain("idx_memories_recent_all", unifiedHeatmapSQL, "2025-12-05", "2026-12-05")
}

func recordUnifiedRecallStat(ctx context.Context, tx *sql.Tx, channel string, hits int, now string) error {
	return execSQL(ctx, tx, `INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,payload_json,created_at,updated_at)
				VALUES('recall:stat:'||?,'recall_stat','global','channel',?,'active',
					json_object('total_queries',1,'hit_queries',?>0,'empty_queries',?=0,'total_hits',?,'last_query_at',?),?,?)
				ON CONFLICT(kind,scope_id,subject_id,ref_id) WHERE ref_id<>'' DO UPDATE SET
					payload_json=json_set(ops_records.payload_json,
					'$.total_queries',coalesce(json_extract(ops_records.payload_json,'$.total_queries'),0)+1,
					'$.hit_queries',coalesce(json_extract(ops_records.payload_json,'$.hit_queries'),0)+(? > 0),
					'$.empty_queries',coalesce(json_extract(ops_records.payload_json,'$.empty_queries'),0)+(? = 0),
					'$.total_hits',coalesce(json_extract(ops_records.payload_json,'$.total_hits'),0)+?,
					'$.last_query_at',max(coalesce(json_extract(ops_records.payload_json,'$.last_query_at'),''),?)),updated_at=?`,
		channel, channel, hits, hits, hits, now, now, now, hits, hits, hits, now, now)
}
