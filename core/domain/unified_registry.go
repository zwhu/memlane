package domain

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/zwhu/memlane/core/domain/internal/privatesqlite"
)

const unifiedCommonColumns = `id,name,'common',dataset_id,dataset_name,
	coalesce(json_extract(config_json,'$.code_enabled'),0),status,
	coalesce(json_extract(config_json,'$.desired_revision'),0),
	coalesce(json_extract(config_json,'$.operation_id'),''),
	coalesce(json_extract(config_json,'$.applied'),'{}'),
	coalesce(json_extract(config_json,'$.extra'),'{}')`

func (s *Store) GetCommonConfig(ctx context.Context) (CommonConfig, error) {
	var p CommonConfig
	err := s.Reader().QueryRowContext(ctx, `SELECT `+unifiedCommonColumns+` FROM projects
		WHERE kind='common' AND status<>'unbound'`).Scan(&p.ID, &p.Name, &p.Kind, &p.DatasetID, &p.DatasetName,
		&p.CodeEnabled, &p.Status, &p.DesiredRevision, &p.OperationID, &p.AppliedJSON, &p.ExtraJSON)
	return p, rowError(err)
}

func (s *Store) UpsertCommonConfig(ctx context.Context, p CommonConfig) error {
	if err := requireIDs(p.ID, p.Name, p.DatasetID); err != nil {
		return err
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		now := NowUTCMicro()
		if err := execSQL(ctx, tx, `UPDATE projects SET status='unbound',deleted_at=?,updated_at=?
			WHERE kind='common' AND status<>'unbound' AND dataset_id<>?`, now, now, p.DatasetID); err != nil {
			return err
		}
		return execOne(ctx, tx, `INSERT INTO projects(dataset_id,id,kind,name,dataset_name,status,config_json,created_at,updated_at)
			VALUES(?,?,'common',?,?,?,json_object('code_enabled',?,'desired_revision',?,'operation_id',?,
				'applied',json(?),'extra',json(?)),?,?)
			ON CONFLICT(dataset_id) DO UPDATE SET id=excluded.id,name=excluded.name,dataset_name=excluded.dataset_name,
			status=excluded.status,config_json=json_patch(projects.config_json,excluded.config_json),updated_at=excluded.updated_at,deleted_at=''
			WHERE projects.kind='common'`, p.DatasetID, p.ID, p.Name, p.DatasetName, unifiedProjectStatus(p.Status),
			p.CodeEnabled, p.DesiredRevision, p.OperationID, defaultText(p.AppliedJSON, "{}"), defaultText(p.ExtraJSON, "{}"), now, now)
	})
}

// EnsureCommonConfig returns the bound common-knowledge dataset, atomically
// binding the provided default when none is bound. An existing bound common
// dataset always wins; a previously unbound row for the same default dataset is
// rebound in place (same immutable dataset_id), any other dataset row is refused.
func (s *Store) EnsureCommonConfig(ctx context.Context, binding CommonConfig) (CommonConfig, bool, error) {
	if err := requireIDs(binding.ID, binding.Name, binding.DatasetID); err != nil {
		return CommonConfig{}, false, err
	}
	var created bool
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		bound, err := queryScalar[bool](ctx, tx, `SELECT EXISTS(SELECT 1 FROM projects WHERE kind='common' AND status<>'unbound')`)
		if err != nil || bound {
			return err
		}
		now := NowUTCMicro()
		created = true
		return execOne(ctx, tx, `INSERT INTO projects(dataset_id,id,kind,name,dataset_name,status,config_json,created_at,updated_at)
			VALUES(?,?,'common',?,?,'active',json_object('code_enabled',0,'desired_revision',0,'operation_id','',
				'applied',json('{}'),'extra',json_object('source','default')),?,?)
			ON CONFLICT(dataset_id) DO UPDATE SET status='active',deleted_at='',updated_at=excluded.updated_at
			WHERE projects.kind='common' AND projects.status='unbound'`,
			binding.DatasetID, binding.ID, binding.Name, defaultText(binding.DatasetName, binding.Name), now, now)
	})
	if err != nil {
		return CommonConfig{}, false, err
	}
	common, err := s.GetCommonConfig(ctx)
	return common, created, err
}

// EnsureProtectedProfileDataset returns the active protected dataset_id used to
// store user profiles, atomically provisioning the reserved ml-user-profiles
// row (kind='profile', is_protected=1, auto_capture=0) when absent.
func (s *Store) EnsureProtectedProfileDataset(ctx context.Context) (string, error) {
	var datasetID string
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		existing, err := queryScalar[string](ctx, tx, `SELECT dataset_id FROM projects
			WHERE status='active' AND (
				kind='profile'
				OR (is_protected=1 AND (
					lower(trim(dataset_id))='ml-user-profiles'
					OR lower(trim(dataset_name))='ml-user-profiles'
					OR lower(trim(name))='ml-user-profiles'
				))
			)
			ORDER BY CASE WHEN kind='profile' THEN 0 ELSE 1 END, dataset_id
			LIMIT 1`)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if strings.TrimSpace(existing) != "" {
			datasetID = existing
			return nil
		}
		now := NowUTCMicro()
		if err := execOne(ctx, tx, `INSERT INTO projects(dataset_id,id,kind,name,dataset_name,is_protected,status,auto_capture,config_json,created_at,updated_at)
			VALUES(?,?,'profile',?,?,1,'active',0,'{}',?,?)
			ON CONFLICT(dataset_id) DO UPDATE SET kind='profile',is_protected=1,status='active',auto_capture=0,deleted_at='',updated_at=excluded.updated_at
			WHERE projects.kind='profile'`,
			DefaultProfileDatasetID, DefaultProfileID, DefaultProfileName, DefaultProfileName, now, now); err != nil {
			return err
		}
		datasetID = DefaultProfileDatasetID
		return nil
	})
	return datasetID, err
}

func unifiedProjectStatus(status string) string {
	if status == "" || status == "verified" {
		return "active"
	}
	return status
}

func (s *Store) EvaluateProjectACL(ctx context.Context, project, agent string) (EffectiveACL, error) {
	acl, _, err := evaluateUnifiedACL(ctx, s.Reader(), "project", project, "", agent, false)
	return acl, err
}

func (s *Store) EvaluateCommonACL(ctx context.Context, agent string) (EffectiveACL, error) {
	acl, _, err := evaluateUnifiedACL(ctx, s.Reader(), "common", "", "", agent, false)
	return acl, err
}

func evaluateUnifiedACL(ctx context.Context, db sqlReader, kind, project, dataset, agent string, rejectProtected bool) (acl EffectiveACL, revision int, err error) {
	var protected bool
	var captureOverride *bool
	err = db.QueryRowContext(ctx, `SELECT
		coalesce(o.access,CASE WHEN a.default_access<>'none' THEN coalesce(json_extract(d.payload_json,'$.access'),'maintain') END,'none'),
		coalesce(o.capture,json_extract(d.payload_json,'$.capture'),1),
		coalesce(o.auto_process,json_extract(d.payload_json,'$.auto_process'),1), o.capture,
		p.auto_capture,p.auto_capture_version,p.auto_capture_updated_at,p.auto_capture_reason,p.auto_capture_actor,p.is_protected,
		coalesce(json_extract(d.payload_json,'$.registry_revision'),0)
		FROM projects p JOIN agents a ON a.id=? AND a.archived=0 AND trim(a.retired_at)=''
		LEFT JOIN acl_overrides o ON o.target_kind=p.kind AND o.target_id=p.id AND o.agent_id=a.id
		LEFT JOIN (SELECT payload_json FROM ops_records WHERE `+unifiedDefaults+`) d ON true
		WHERE p.kind=? AND p.status='active' AND (?='' OR p.id=?) AND (?='' OR p.dataset_id=?)
		AND (NOT ? OR p.is_protected=0)`,
		agent, kind, project, project, dataset, dataset, rejectProtected).Scan(&acl.Access, &acl.Capture, &acl.AutoProcess, &captureOverride,
		&acl.ProjectAutoCapture, &acl.AutoCaptureVersion, &acl.AutoCaptureUpdatedAt, &acl.AutoCaptureReason, &acl.AutoCaptureActor, &protected, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		return acl, revision, ErrForbidden
	}
	if err != nil {
		return acl, revision, err
	}
	acl.Permissions = []string{}
	if kind == "common" {
		common := EffectiveACL{Access: AccessNone, Permissions: []string{}, CaptureScope: "project", AutoCaptureVersion: 1}
		if acl.Access != AccessNone {
			common.Access = AccessRead
			common.Permissions = []string{"read"}
		}
		return common, revision, nil
	}
	if protected {
		acl.Access, acl.Capture, acl.AutoProcess = AccessNone, false, false
	}
	switch acl.Access {
	case AccessRead:
		acl.Permissions = []string{"read"}
	case AccessMaintain:
		acl.Permissions = []string{"read", "write"}
	}
	acl.CaptureScope = "ok"
	switch {
	case protected:
		acl.CaptureScope = "default"
	case !acl.ProjectAutoCapture:
		acl.CaptureScope = "project"
	case !acl.Capture && captureOverride != nil:
		acl.CaptureScope = "agent"
	case !acl.Capture:
		acl.CaptureScope = "default"
	}
	acl.CanCapture = acl.Access == AccessMaintain && acl.Capture && acl.ProjectAutoCapture
	acl.CanAutoProcess = acl.Access == AccessMaintain && acl.AutoProcess
	return acl, revision, nil
}

const agentColumns = `id, kind, name, principal_id, key_file, control_token_file, default_access,
		host_profile, host_profile_fingerprint, capabilities_json, entrypoints_json, installation_json, archived, retired_at,
		extra_json`

func scanAgent(row scanner) (Agent, error) {
	var p Agent
	err := row.Scan(&p.ID, &p.Kind, &p.Name, &p.PrincipalID, &p.KeyFile, &p.ControlTokenFile, &p.DefaultAccess,
		&p.HostProfile, &p.HostProfileFingerprint, &p.CapabilitiesJSON, &p.EntrypointsJSON, &p.InstallationJSON, &p.Archived, &p.RetiredAt,
		&p.ExtraJSON)
	return p, rowError(err)
}

func validateProjectInitialACL(ctx context.Context, db sqlReader, projectID string, protected bool, initialACL map[string]AccessLevel) error {
	agentIDs := make([]string, 0, len(initialACL))
	for agentID := range initialACL {
		agentIDs = append(agentIDs, agentID)
	}
	slices.Sort(agentIDs)
	for _, agentID := range agentIDs {
		if strings.TrimSpace(agentID) == "" {
			return ErrInvalidArgument
		}
		access := initialACL[agentID]
		if err := ValidateAccessLevel(access); err != nil {
			return err
		}
		if protected && access != AccessNone {
			return fmt.Errorf("protected project %s cannot grant agent access: %w", projectID, ErrProjectProtected)
		}
		var archived bool
		var retiredAt string
		if err := db.QueryRowContext(ctx, `SELECT archived, retired_at FROM agents WHERE id=?`, agentID).
			Scan(&archived, &retiredAt); err != nil {
			return rowError(err)
		}
		if archived || strings.TrimSpace(retiredAt) != "" {
			return ErrForbidden
		}
	}
	return nil
}

func (s *Store) GetAgent(ctx context.Context, id string) (Agent, error) {
	return queryRow(ctx, s.Reader(), scanAgent, `SELECT `+agentColumns+` FROM agents WHERE id=?`, id)
}

func (s *Store) ListAgents(ctx context.Context, includeArchived bool) ([]Agent, error) {
	return listUnifiedAgents(ctx, s.Reader(), includeArchived)
}

func listUnifiedAgents(ctx context.Context, db sqlReader, includeArchived bool) ([]Agent, error) {
	return queryList(ctx, db, scanAgent, `SELECT `+agentColumns+` FROM agents
		WHERE ? OR (archived=0 AND trim(retired_at)='') ORDER BY id`, includeArchived)
}

func ListStoredAgents(ctx context.Context, path string) ([]Agent, error) {
	if err := privatesqlite.CheckPath(path); err != nil {
		return nil, err
	}
	db, err := openUnifiedReader(path)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if _, err := unifiedVersion(ctx, db, false); err != nil {
		return nil, err
	}
	return listUnifiedAgents(ctx, db, true)
}

func (s *Store) UpsertAgent(ctx context.Context, a Agent) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error { return writeUnifiedAgent(ctx, tx, a, true) })
}

func (s *Store) ConnectAgent(ctx context.Context, a Agent) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error { return connectUnifiedAgent(ctx, tx, a) })
}

func connectUnifiedAgent(ctx context.Context, tx *sql.Tx, a Agent) error {
	a.DefaultAccess = AccessNone
	if err := writeUnifiedAgent(ctx, tx, a, false); err != nil {
		return err
	}
	now := NowUTCMicro()
	return execSQL(ctx, tx, `INSERT INTO acl_overrides(target_kind,target_id,agent_id,access,created_at,updated_at)
		SELECT kind,id,?,'none',?,? FROM projects WHERE status='active' AND kind IN ('project','common')
		ON CONFLICT DO NOTHING`, a.ID, now, now)
}

func (s *Store) SaveConnectionAgent(ctx context.Context, a Agent, registered bool, expected int) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := advanceUnifiedRevision(ctx, tx, NowUTCMicro(), expected); err != nil {
			return err
		}
		if registered {
			return writeUnifiedAgent(ctx, tx, a, true)
		}
		return connectUnifiedAgent(ctx, tx, a)
	})
}

func writeUnifiedAgent(ctx context.Context, tx *sql.Tx, a Agent, upsert bool) error {
	if err := requireIDs(a.ID, a.Name); err != nil {
		return err
	}
	if a.DefaultAccess == "" {
		a.DefaultAccess = AccessNone
	}
	if err := ValidateAccessLevel(a.DefaultAccess); err != nil {
		return err
	}
	query := `INSERT INTO agents(` + agentColumns + `,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`
	if upsert {
		query += ` ON CONFLICT(id) DO UPDATE SET kind=excluded.kind,name=excluded.name,principal_id=excluded.principal_id,
			key_file=excluded.key_file,control_token_file=excluded.control_token_file,default_access=excluded.default_access,
			host_profile=excluded.host_profile,host_profile_fingerprint=excluded.host_profile_fingerprint,
			capabilities_json=excluded.capabilities_json,entrypoints_json=excluded.entrypoints_json,installation_json=excluded.installation_json,
			archived=excluded.archived,retired_at=excluded.retired_at,extra_json=excluded.extra_json,updated_at=excluded.updated_at`
	}
	now := NowUTCMicro()
	return insertError(execSQL(ctx, tx, query, a.ID, a.Kind, a.Name, a.PrincipalID, a.KeyFile, a.ControlTokenFile, a.DefaultAccess,
		a.HostProfile, a.HostProfileFingerprint, defaultText(a.CapabilitiesJSON, "{}"), defaultText(a.EntrypointsJSON, "[]"),
		defaultText(a.InstallationJSON, "{}"), a.Archived, a.RetiredAt, defaultText(a.ExtraJSON, "{}"), now, now))
}

func (s *Store) ValidateProjectInitialACL(ctx context.Context, p Project, initialACL map[string]AccessLevel) error {
	return validateProjectInitialACL(ctx, s.Reader(), p.ID, isProtectedProject(p), initialACL)
}

func (s *Store) CreateProjectWithACL(ctx context.Context, p Project, initialACL map[string]AccessLevel, grantActiveMaintain bool) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		protected := isProtectedProject(p)
		if err := validateProjectInitialACL(ctx, tx, p.ID, protected, initialACL); err != nil {
			return err
		}
		existing, err := queryScalar[bool](ctx, tx, `SELECT EXISTS(SELECT 1 FROM projects WHERE id=? AND status<>'unbound')`, p.ID)
		if err != nil {
			return err
		}
		if existing {
			return ErrConflict
		}
		if err := advanceUnifiedRevision(ctx, tx, NowUTCMicro()); err != nil {
			return err
		}
		if err := upsertUnifiedProject(ctx, tx, p); err != nil {
			return err
		}
		active, err := listUnifiedAgents(ctx, tx, false)
		if err != nil {
			return err
		}
		now := NowUTCMicro()
		for _, a := range active {
			level := AccessNone
			switch {
			case protected:
			case initialACL != nil:
				if specified, ok := initialACL[a.ID]; ok {
					level = specified
				}
			case grantActiveMaintain:
				level = AccessMaintain
			case a.DefaultAccess != AccessNone:
				continue
			}
			if err := execSQL(ctx, tx, `INSERT INTO acl_overrides(target_kind,target_id,agent_id,access,created_at,updated_at)
				VALUES('project',?,?,?,?,?)`, p.ID, a.ID, level, now, now); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) SetProjectAutoCaptureWithMeta(ctx context.Context, id string, enabled bool, actor, reason string) (Project, error) {
	actor = defaultText(actor, "user")
	if enabled {
		reason = defaultText(reason, "user_enabled")
	} else {
		reason = defaultText(reason, "user_disabled")
	}
	return writeValue(ctx, s, func(tx *sql.Tx) (Project, error) {
		now := NowUTCMicro()
		if err := execSQL(ctx, tx, `UPDATE projects SET auto_capture=?,auto_capture_version=auto_capture_version+1,
			auto_capture_updated_at=?,auto_capture_actor=?,auto_capture_reason=?,updated_at=?
			WHERE id=? AND kind='project' AND status='active' AND auto_capture<>?`, enabled, now, actor, reason, now, id, enabled); err != nil {
			return Project{}, err
		}
		return getUnifiedProject(ctx, tx, id)
	})
}

func (s *Store) SetProjectAutoCapture(ctx context.Context, id string, enabled bool) (Project, error) {
	return s.SetProjectAutoCaptureWithMeta(ctx, id, enabled, "user", "")
}

func (s *Store) UpdateACLOverride(ctx context.Context, a ACLOverride, expected *int) error {
	if expected != nil {
		return s.SetACLOverride(ctx, a, *expected)
	}
	return s.SetACLOverride(ctx, a)
}

func (s *Store) DeleteACLOverride(ctx context.Context, kind, id, agent string) error {
	return s.SetACLOverride(ctx, ACLOverride{TargetKind: kind, TargetID: id, AgentID: agent})
}

func (s *Store) ListACLOverrides(ctx context.Context, kind, id string) ([]ACLOverride, error) {
	return queryList(ctx, s.Reader(), func(row scanner) (a ACLOverride, err error) {
		err = row.Scan(&a.TargetKind, &a.TargetID, &a.AgentID, &a.Access, &a.Capture, &a.AutoProcess)
		return
	}, `SELECT target_kind,target_id,agent_id,access,capture,auto_process FROM acl_overrides WHERE target_kind=? AND target_id=? ORDER BY agent_id`, kind, id)
}

func (s *Store) ClearRemovedSessionOwners(ctx context.Context, dataset string) error {
	return s.write(ctx, `DELETE FROM ops_records WHERE kind='removed_owner' AND scope_id=?`, dataset)
}
