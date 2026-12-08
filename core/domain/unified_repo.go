package domain

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	appConfigScope  = "kind='app_config' AND scope_id='global' AND subject_id=''"
	unifiedDefaults = appConfigScope + " AND ref_id='global_defaults'"

	opsRecordConflict      = " ON CONFLICT(kind,scope_id,subject_id,ref_id) WHERE ref_id<>'' DO UPDATE SET "
	replaceOpPayload       = "payload_json=excluded.payload_json,updated_at=excluded.updated_at"
	upsertOpPayload        = opsRecordConflict + replaceOpPayload
	upsertOpStatus         = opsRecordConflict + "status=excluded.status," + replaceOpPayload
	upsertOpStatusAndError = opsRecordConflict + "status=excluded.status,error_code=excluded.error_code," + replaceOpPayload
)

func (s *UnifiedStore) RegistryRevision(ctx context.Context) (int, error) {
	return queryScalar[int](ctx, s.Reader(), `SELECT coalesce((SELECT json_extract(payload_json,'$.registry_revision') FROM ops_records WHERE `+unifiedDefaults+`),0)`)
}

func (s *UnifiedStore) UpsertRegistryDefaults(ctx context.Context, p RegistryDefaults) error {
	if err := ValidateAccessLevel(p.Access); err != nil {
		return err
	}
	now := NowUTCMicro()
	return s.write(ctx, `INSERT INTO ops_records(id,kind,scope_id,ref_id,status,payload_json,created_at,updated_at)
		VALUES('config:defaults','app_config','global','global_defaults','active',
		json_object('access',?,'capture',?,'auto_process',?,'registry_revision',?,
			'service_namespace',?,'runtime_catalog_imported',?,'reserved_datasets',json(?),
			'tool_evidence',json(?),'host_targets',json(?),'extra',json(?)),?,?)`+upsertOpPayload,
		p.Access, p.Capture, p.AutoProcess, p.Revision, p.ServiceNamespace,
		p.RuntimeCatalogImported, defaultText(p.ReservedDatasetsJSON, "[]"),
		defaultText(p.ToolEvidenceJSON, "{}"), defaultText(p.HostTargetsJSON, "{}"), defaultText(p.ExtraJSON, "{}"), now, now)
}

func advanceUnifiedRevision(ctx context.Context, tx *sql.Tx, now string, revision ...int) error {
	if len(revision) > 1 {
		return ErrInvalidArgument
	}
	if err := ensureAppConfig(ctx, tx, "config:defaults", "global_defaults", `{"registry_revision":0}`, now); err != nil {
		return err
	}
	var expected *int
	if len(revision) == 1 {
		expected = &revision[0]
	}
	return execOne(ctx, tx, `UPDATE ops_records SET payload_json=json_set(payload_json,'$.registry_revision',
		coalesce(json_extract(payload_json,'$.registry_revision'),0)+1),updated_at=?
		WHERE `+unifiedDefaults+` AND (? IS NULL OR coalesce(json_extract(payload_json,'$.registry_revision'),0)=?)`, now, expected, expected)
}

func (s *UnifiedStore) GetProject(ctx context.Context, id string) (Project, error) {
	return getUnifiedProject(ctx, s.Reader(), id)
}

func getUnifiedProject(ctx context.Context, db sqlReader, id string) (Project, error) {
	return queryRow(ctx, db, scanUnifiedProject, `SELECT `+unifiedProjectColumns+`
		FROM projects WHERE id=? AND kind='project' AND status<>'unbound'`, id)
}

const unifiedProjectColumns = `id,dataset_id,name,dataset_name,code_dataset_id,aliases_json,status,
		auto_capture,auto_capture_version,auto_capture_updated_at,auto_capture_reason,auto_capture_actor,tool_evidence_json,
		coalesce(json_extract(config_json,'$.code_enabled'),0),coalesce(json_extract(config_json,'$.code_configured'),0),
		coalesce(json_extract(config_json,'$.source'),''),coalesce(json_extract(config_json,'$.desired_revision'),0),
		coalesce(json_extract(config_json,'$.operation_id'),''),coalesce(json_extract(config_json,'$.import_acl'),0),
		coalesce(json_extract(config_json,'$.applied'),'{}'),coalesce(json_extract(config_json,'$.extra'),'{}')`

func scanUnifiedProject(row scanner) (p Project, err error) {
	var aliases string
	err = row.Scan(&p.ID, &p.DatasetID, &p.Name, &p.DatasetName, &p.CodeDatasetID, &aliases, &p.Status,
		&p.AutoCapture, &p.AutoCaptureVersion, &p.AutoCaptureUpdatedAt, &p.AutoCaptureReason, &p.AutoCaptureActor, &p.ToolEvidenceJSON,
		&p.CodeEnabled, &p.CodeConfigured, &p.Source, &p.DesiredRevision, &p.OperationID, &p.ImportACL, &p.AppliedJSON, &p.ExtraJSON)
	if err != nil {
		return p, rowError(err)
	}
	return p, json.Unmarshal([]byte(aliases), &p.Aliases)
}

// CanonicalWorkspacePath normalizes an absolute path by cleaning it and
// resolving symlinks on the deepest existing ancestor while preserving
// non-existent leaf segments. It returns "" if raw is not an absolute path or
// contains a NUL byte.
func CanonicalWorkspacePath(raw string) string {
	if !filepath.IsAbs(raw) || strings.ContainsRune(raw, 0) {
		return ""
	}
	cleaned := filepath.Clean(raw)
	for path := cleaned; ; path = filepath.Dir(path) {
		resolved, err := filepath.EvalSymlinks(path)
		if err == nil && filepath.IsAbs(resolved) {
			return filepath.Clean(filepath.Join(resolved, strings.TrimPrefix(cleaned, path)))
		}
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(path) == path {
			return cleaned
		}
	}
}

func normalizeProjectAliases(aliases []string) ([]string, error) {
	paths := make([]string, 0, len(aliases))
	seen := make(map[string]struct{}, len(aliases))
	for _, alias := range aliases {
		canon := CanonicalWorkspacePath(alias)
		if canon == "" {
			return nil, ErrInvalidArgument
		}
		if _, dup := seen[canon]; dup {
			continue
		}
		seen[canon] = struct{}{}
		paths = append(paths, canon)
	}
	return paths, nil
}

// CheckProjectAliasConflict verifies that none of the supplied aliases share a
// canonical path with another active project (status<>'unbound', kind='project').
// Nested parent/child directories (e.g. monorepo root vs sub-package) are
// permitted; ResolveGatewayProject resolves them by deepest-ancestor match.
func (s *UnifiedStore) CheckProjectAliasConflict(ctx context.Context, projectID string, aliases []string) error {
	paths, err := normalizeProjectAliases(aliases)
	if err != nil {
		return err
	}
	return checkProjectAliasConflict(ctx, s.Reader(), projectID, paths)
}

func checkProjectAliasConflict(ctx context.Context, db sqlReader, projectID string, canonicalPaths []string) error {
	if len(canonicalPaths) == 0 {
		return nil
	}
	wanted := make(map[string]struct{}, len(canonicalPaths))
	for _, path := range canonicalPaths {
		wanted[path] = struct{}{}
	}
	type projectPaths struct {
		rootPath    string
		aliasesJSON string
	}
	rows, err := queryOptionalList(ctx, db, `SELECT root_path, aliases_json FROM projects
		WHERE id<>? AND status<>'unbound' AND kind='project'`, func(row scanner) (p projectPaths, err error) {
		err = row.Scan(&p.rootPath, &p.aliasesJSON)
		return
	}, projectID)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if canon := CanonicalWorkspacePath(row.rootPath); canon != "" {
			if _, dup := wanted[canon]; dup {
				return ErrConflict
			}
		}
		var aliases []string
		if err := json.Unmarshal([]byte(row.aliasesJSON), &aliases); err != nil {
			return fmt.Errorf("decode project aliases: %w", err)
		}
		for _, alias := range aliases {
			if canon := CanonicalWorkspacePath(alias); canon != "" {
				if _, dup := wanted[canon]; dup {
					return ErrConflict
				}
			}
		}
	}
	return nil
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
	paths, err := normalizeProjectAliases(p.Aliases)
	if err != nil {
		return err
	}
	if err := checkProjectAliasConflict(ctx, tx, p.ID, paths); err != nil {
		return err
	}
	now := NowUTCMicro()
	activeDataset, err := queryScalar[string](ctx, tx, `SELECT dataset_id FROM projects WHERE id=? AND status<>'unbound'`, p.ID)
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
	return execOne(ctx, tx, `INSERT INTO projects(dataset_id,id,kind,name,dataset_name,code_dataset_id,
			aliases_json,is_protected,auto_capture,auto_capture_version,auto_capture_updated_at,auto_capture_reason,auto_capture_actor,
			tool_evidence_json,config_json,created_at,updated_at)
			VALUES(?,?,'project',?,?,?,?,?,?,?,?,?,?,?,json_object('code_enabled',?,'code_configured',?,'source',?,
			'desired_revision',?,'operation_id',?,'import_acl',?,'applied',json(?),'extra',json(?)),?,?)
			ON CONFLICT(dataset_id) DO UPDATE SET id=excluded.id,name=excluded.name,dataset_name=excluded.dataset_name,
			code_dataset_id=excluded.code_dataset_id,aliases_json=excluded.aliases_json,is_protected=excluded.is_protected,
			auto_capture=excluded.auto_capture,auto_capture_version=max(projects.auto_capture_version,excluded.auto_capture_version)
				+(projects.auto_capture<>excluded.auto_capture AND excluded.auto_capture_version<=projects.auto_capture_version),
			auto_capture_updated_at=excluded.auto_capture_updated_at,auto_capture_reason=excluded.auto_capture_reason,
			auto_capture_actor=excluded.auto_capture_actor,tool_evidence_json=excluded.tool_evidence_json,
			config_json=json_patch(projects.config_json,excluded.config_json),
			status=CASE WHEN projects.status='unbound' THEN 'active' ELSE projects.status END,deleted_at='',updated_at=excluded.updated_at
			WHERE projects.kind='project' AND (projects.status='unbound' OR projects.id=excluded.id AND projects.status='active')`,
		p.DatasetID, p.ID, p.Name, p.DatasetName, p.CodeDatasetID, stringListJSON(paths), isProtectedProject(p),
		p.AutoCapture, p.AutoCaptureVersion, p.AutoCaptureUpdatedAt, p.AutoCaptureReason, p.AutoCaptureActor, defaultText(p.ToolEvidenceJSON, "{}"),
		p.CodeEnabled, p.CodeConfigured, p.Source, p.DesiredRevision, p.OperationID, p.ImportACL,
		defaultText(p.AppliedJSON, "{}"), defaultText(p.ExtraJSON, "{}"), now, now)
}

func (s *UnifiedStore) GetACLOverride(ctx context.Context, kind, id, agent string) (ACLOverride, error) {
	var o ACLOverride
	o.TargetKind, o.TargetID, o.AgentID = kind, id, agent
	err := s.Reader().QueryRowContext(ctx, `SELECT access,capture,auto_process FROM acl_overrides WHERE target_kind=? AND target_id=? AND agent_id=?`, kind, id, agent).
		Scan(&o.Access, &o.Capture, &o.AutoProcess)
	return o, rowError(err)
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
		protected, err := queryRequiredScalar[bool](ctx, tx, `SELECT is_protected FROM projects WHERE kind=? AND id=? AND status='active'
			AND EXISTS(SELECT 1 FROM agents WHERE id=? AND archived=0 AND retired_at='')`, o.TargetKind, o.TargetID, o.AgentID)
		if err != nil {
			return err
		}
		if protected && (o.Access != nil && *o.Access != AccessNone ||
			o.Capture != nil && *o.Capture || o.AutoProcess != nil && *o.AutoProcess) {
			return ErrProjectProtected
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
	if err := execOne(ctx, tx, `UPDATE projects SET status='unbound',deleted_at=?,updated_at=?
			WHERE id=? AND dataset_id=? AND status='active' AND kind='project' AND is_protected=0`, now, now, id, dataset); err != nil {
		return err
	}
	if err := execSQL(ctx, tx, `UPDATE messages SET capture_phase='cancelled_project_removed',
			extract_phase='cancelled_project_removed',updated_at=? WHERE dataset_id=? AND project_id=?
			AND capture_phase='pending' AND extract_result_unknown=0
			AND extract_phase NOT IN ('claimed','dispatched','engine_waiting','engine_started')`, now, dataset, id); err != nil {
		return err
	}
	if err := execSQL(ctx, tx, `INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,payload_json,created_at,updated_at)
			SELECT 'unbound:owner:'||json_array(dataset_id,session_id,agent_id,user_id),'removed_owner',dataset_id,session_id,
			json_array(agent_id,user_id),'archived',json_object('project_id',?,'agent_id',agent_id,'user_id',user_id,'removed_at',?),?,?
			FROM (SELECT session_id,agent_id,user_id,dataset_id FROM sessions WHERE dataset_id=?
			UNION SELECT session_id,agent_id,user_id,dataset_id FROM messages WHERE dataset_id=?)
			WHERE session_id<>''`+upsertOpPayload, id, now, now, now, dataset, dataset); err != nil {
		return err
	}
	return removeUnifiedBindings(ctx, tx, id, dataset, now)
}

func removeUnifiedBindings(ctx context.Context, tx *sql.Tx, id, dataset, now string) error {
	bindings, err := queryOptionalList(ctx, tx, `SELECT ref_id,coalesce(json_extract(payload_json,'$.session_id'),'') FROM ops_records
  WHERE kind='session_binding' AND json_extract(payload_json,'$.project_id')=?`, readGatewayPair, id)
	if err != nil {
		return err
	}
	for _, b := range bindings {
		bindingKey, session := b[0], b[1]
		if session == "" {
			session = SessionIDForBindingKey(bindingKey)
		}
		for _, key := range []string{bindingKey, session} {
			if err := execSQL(ctx, tx, `INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,payload_json,created_at,updated_at)
				VALUES('unbound:binding:'||json_array(?,?,?),'removed_binding',?,?,?,'archived',json_object('project_id',?,'removed_at',?),?,?)`+upsertOpPayload, dataset, session, key, dataset, session, key, id, now, now, now); err != nil {
				return err
			}
		}
		if err := execSQL(ctx, tx, `DELETE FROM ops_records WHERE kind='session_binding' AND scope_id='' AND subject_id='' AND ref_id=?`, bindingKey); err != nil {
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
	m.MetaJSON = defaultText(m.MetaJSON, "{}")
	m.CapturePhase = defaultText(m.CapturePhase, "pending")
	m.ExtractPhase = defaultText(m.ExtractPhase, "not_required")
	m.DeliveryPurpose = defaultText(m.DeliveryPurpose, "qa")
	row, err := writeValue(ctx, s, func(tx *sql.Tx) (int64, error) {
		return insertUnifiedMessage(ctx, tx, m)
	})
	if err != nil {
		return 0, err
	}
	return row, nil
}

func insertUnifiedMessage(ctx context.Context, tx *sql.Tx, m UnifiedMessage) (int64, error) {
	row, err := queryScalar[int64](ctx, tx, `INSERT INTO messages(task_id,entry_id,capture_key,native_idem_key,dataset_id,project_id,session_id,agent_id,user_id,
			kind,delivery_purpose,archive_state,auxiliary_kind,capture_phase,extract_phase,session_end_phase,extract_batch_id,extract_attempt_id,extract_ready_at,payload_json,meta_json,event_at,updated_at)
			SELECT nullif(?,''),?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,? FROM projects WHERE id=? AND dataset_id=? AND status='active'
			RETURNING row_id`, m.TaskID, m.EntryID, m.CaptureKey, m.NativeIdempotencyKey, m.DatasetID, m.ProjectID, m.SessionID, m.AgentID, m.UserID,
		m.Kind, m.DeliveryPurpose, m.ArchiveState, m.AuxiliaryKind, m.CapturePhase, m.ExtractPhase, m.SessionEndPhase, m.BatchID, m.AttemptID, m.ReadyAt, m.PayloadJSON, m.MetaJSON, m.EventAt, NowUTCMicro(), m.ProjectID, m.DatasetID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrForbidden
	}
	if err == nil && m.ArchiveState == "available" {
		err = RecomputeSessionSummaryTx(ctx, tx, m.DatasetID, m.SessionID)
	}
	return row, err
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

func advanceUnifiedMember(ctx context.Context, tx *sql.Tx, l UnifiedCommitLease, m UnifiedMessageVersion, documentID, digest, now string) (string, error) {
	if m.RowID <= 0 || m.UpdatedAt == "" {
		return "", ErrInvalidArgument
	}
	entryID, err := queryScalar[string](ctx, tx, `UPDATE messages SET extract_phase='succeeded',extract_result_unknown=0,updated_at=?
		WHERE row_id=? AND updated_at=? AND dataset_id=? AND project_id=? AND extract_batch_id=? AND extract_attempt_id=?
		AND capture_phase='saved' AND extract_phase IN ('claimed','dispatched','engine_waiting','engine_started')
		AND ((?='' AND archive_state='available' AND kind IN ('capture_qa','capture_trace'))
		OR (?<>'' AND kind='document' AND json_extract(meta_json,'$.document_id')=?
			AND EXISTS(SELECT 1 FROM memories WHERE dataset_id=? AND id=? AND content_hash=? AND lifecycle_state IN ('active','stale'))))
		RETURNING entry_id`,
		now, m.RowID, m.UpdatedAt, l.DatasetID, l.ProjectID, l.BatchID, l.AttemptID, documentID, documentID, documentID, l.DatasetID, documentID, digest)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrConflict
	}
	return entryID, err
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
			entryID, err := advanceUnifiedMember(ctx, tx, l, m, "", "", now)
			if err != nil {
				return err
			}
			if entryID == "" {
				return ErrConflict
			}
			entryIDs = append(entryIDs, entryID)
		}
		return execOne(ctx, tx, `INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,payload_json,created_at,updated_at)
			VALUES('group:'||json_array(?,?,?),'extract_group_run',?,?,?,'committed',json_object('group_input_digest',?,'entry_ids',json(?)),?,?)`+opsRecordConflict+`status=excluded.status,error_code='',payload_json=excluded.payload_json,updated_at=excluded.updated_at
			WHERE ops_records.status IN ('running','failed')`, l.DatasetID, l.AttemptID, key, l.DatasetID, l.AttemptID, key, digest, stringListJSON(entryIDs), now, now)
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
		_, err := advanceUnifiedMember(ctx, tx, l, d.Member, id, digest, NowUTCMicro())
		return err
	}
}

// CheckHotQueryPlans checks the same SQL used by the paging and heatmap readers.
func (s *UnifiedStore) CheckHotQueryPlans(ctx context.Context, dataset, parent string) error {
	explain := func(index, query string, args ...any) error {
		found := false
		err := queryEach(ctx, s.Reader(), func(row scanner) error {
			var id, parent, unused int
			var detail string
			if err := row.Scan(&id, &parent, &unused, &detail); err != nil {
				return err
			}
			if strings.Contains(detail, "USE TEMP B-TREE") {
				return fmt.Errorf("%s uses a temporary B-tree", index)
			}
			found = found || strings.Contains(detail, index)
			return nil
		}, "EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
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
