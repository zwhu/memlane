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

	"github.com/google/uuid"
)

// CanonicalUUID normalizes valid UUID strings (including compact, uppercase,
// brace-wrapped, and urn:uuid: forms) to standard lowercase hyphenated UUIDs.
// Non-UUID dataset identifiers are returned trimmed unchanged.
func CanonicalUUID(raw string) string {
	return CatalogIdentityKey(strings.TrimSpace(raw))
}

// CatalogIdentityKey equates valid UUID spellings and preserves every other identifier exactly.
func CatalogIdentityKey(raw string) string {
	if id, err := parseIdentityUUID(raw); err == nil {
		return id.String()
	}
	return raw
}

func parseIdentityUUID(raw string) (uuid.UUID, error) {
	value := strings.TrimSpace(raw)
	// uuid.Parse accepts any outer characters for 38-byte input.
	if len(value) == 38 && (value[0] != '{' || value[37] != '}') {
		return uuid.Nil, ErrInvalidArgument
	}
	return uuid.Parse(value)
}

type AccessLevel string

const (
	AccessNone     AccessLevel = "none"
	AccessRead     AccessLevel = "read"
	AccessMaintain AccessLevel = "maintain"
)

func ValidateAccessLevel(access AccessLevel) error {
	switch access {
	case AccessNone, AccessRead, AccessMaintain:
		return nil
	}
	return fmt.Errorf("invalid access level: %w", ErrInvalidArgument)
}

func IsProtectedProject(name, datasetName string) bool {
	return strings.EqualFold(strings.TrimSpace(name), "ml-user-profiles") ||
		strings.EqualFold(strings.TrimSpace(datasetName), "ml-user-profiles")
}

func isProtectedProject(p Project) bool {
	return IsProtectedProject(p.Name, p.DatasetName) || IsProtectedProject(p.ID, p.DatasetID)
}

type Project struct {
	ID, Name, DatasetID, DatasetName, CodeDatasetID string
	CodeEnabled, CodeConfigured, AutoCapture        bool
	AutoCaptureVersion                              int
	AutoCaptureUpdatedAt, Source, Status            string
	DesiredRevision                                 int
	OperationID                                     string
	ImportACL                                       bool
	ToolGraphJSON, AppliedJSON, ExtraJSON           string
	Aliases                                         []string

	AutoCaptureReason, AutoCaptureActor string
}

type Agent struct {
	ID, Kind, Name, PrincipalID, KeyFile, ControlTokenFile                                   string
	DefaultAccess                                                                            AccessLevel
	HostProfile, HostProfileFingerprint, CapabilitiesJSON, EntrypointsJSON, InstallationJSON string
	Archived                                                                                 bool
	RetiredAt, ExtraJSON                                                                     string
}

type ACLOverride struct {
	TargetKind, TargetID, AgentID string
	Access                        *AccessLevel
	Capture, AutoProcess          *bool
}

type RegistryDefaults struct {
	Access                                                          AccessLevel
	Capture, AutoProcess                                            bool
	Revision                                                        int
	ServiceNamespace                                                string
	RuntimeCatalogImported                                          bool
	ReservedDatasetsJSON, ToolGraphJSON, HostTargetsJSON, ExtraJSON string
}

type CommonConfig struct {
	ID, Name, Kind, DatasetID, DatasetName string
	CodeEnabled                            bool
	Status                                 string
	DesiredRevision                        int
	OperationID, AppliedJSON, ExtraJSON    string
}

type SessionBinding struct {
	SessionKey, ProjectID string
	UpdatedAt             float64
}

type EffectiveACL struct {
	Access               AccessLevel
	Capture, AutoProcess bool
	Permissions          []string
	CanCapture           bool
	CaptureScope         string
	ProjectAutoCapture   bool
	AutoCaptureVersion   int
	AutoCaptureUpdatedAt string
	CanAutoProcess       bool

	AutoCaptureReason, AutoCaptureActor string
}

func (s *Store) UpsertProject(ctx context.Context, p Project) error {
	if err := requireIDs(p.ID, p.Name); err != nil {
		return err
	}
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		inserted, err := tx.ExecContext(ctx, `INSERT INTO registry(record_kind,id,name) VALUES('project',?,?) ON CONFLICT(id) WHERE record_kind='project' DO NOTHING`, p.ID, p.Name)
		if err != nil {
			return err
		}
		if err := execSQL(ctx, tx, `UPDATE registry SET name=?,dataset_id=?,dataset_name=?,code_dataset_id=?,code_enabled=?,
			code_configured=?,auto_capture=?,auto_capture_version=?,auto_capture_updated_at=?,auto_capture_reason=?,auto_capture_actor=?,source=?,status=?,desired_revision=?,
			operation_id=?,import_acl=?,tool_graph_json=?,applied_json=?,extra_json=? WHERE record_kind='project' AND id=?`, p.Name, p.DatasetID, p.DatasetName, p.CodeDatasetID,
			boolToInt(p.CodeEnabled), boolToInt(p.CodeConfigured), boolToInt(p.AutoCapture), max(1, p.AutoCaptureVersion), p.AutoCaptureUpdatedAt,
			p.AutoCaptureReason, p.AutoCaptureActor, p.Source, p.Status, p.DesiredRevision, p.OperationID, boolToInt(p.ImportACL), defaultText(p.ToolGraphJSON, "{}"),
			defaultText(p.AppliedJSON, "{}"), defaultText(p.ExtraJSON, "{}"), p.ID); err != nil {
			return err
		}
		if err := execSQL(ctx, tx, `DELETE FROM registry WHERE record_kind='alias' AND project_id=?`, p.ID); err != nil {
			return err
		}
		for _, alias := range p.Aliases {
			if !filepath.IsAbs(alias) {
				return fmt.Errorf("project alias must be absolute: %w", ErrInvalidArgument)
			}
			if err := execSQL(ctx, tx, `INSERT INTO registry(record_kind,project_id,alias_path) VALUES('alias',?,?) ON CONFLICT DO NOTHING`, p.ID, filepath.Clean(alias)); err != nil {
				return err
			}
		}
		n, err := inserted.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
		return execSQL(ctx, tx, `INSERT INTO registry(record_kind,target_kind,target_id,agent_id,access)
			SELECT 'acl','project',?,id,'none' FROM registered_agents WHERE archived=0 AND retired_at='' AND (? OR default_access='none')
			ON CONFLICT DO NOTHING`, p.ID, isProtectedProject(p))
	})
}

// ValidateProjectInitialACL checks the grants before the gateway revokes code paths.
// CreateProjectWithACL validates them again in the write transaction.
func (s *Store) ValidateProjectInitialACL(ctx context.Context, p Project, initialACL map[string]AccessLevel) error {
	return validateProjectInitialACL(ctx, s.db, p.ID, isProtectedProject(p), initialACL)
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
		if err := db.QueryRowContext(ctx, `SELECT archived, retired_at FROM registered_agents WHERE id=?`, agentID).
			Scan(&archived, &retiredAt); err != nil {
			return rowError(err)
		}
		if archived || strings.TrimSpace(retiredAt) != "" {
			return ErrForbidden
		}
	}
	return nil
}

// CreateProjectWithACL inserts the project, aliases, and initial grants as one transaction.
// A nil initialACL selects the creation policy. An empty map explicitly denies all agents.
func (s *Store) CreateProjectWithACL(ctx context.Context, p Project, initialACL map[string]AccessLevel, grantActiveMaintain bool) error {
	if err := requireIDs(p.ID, p.Name); err != nil {
		return err
	}
	for _, alias := range p.Aliases {
		if !filepath.IsAbs(alias) {
			return fmt.Errorf("project alias must be absolute: %w", ErrInvalidArgument)
		}
	}
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		protected := isProtectedProject(p)
		if err := validateProjectInitialACL(ctx, tx, p.ID, protected, initialACL); err != nil {
			return err
		}

		result, err := tx.ExecContext(ctx, `INSERT INTO registry(record_kind,id,name) VALUES('project',?,?)
			ON CONFLICT(id) WHERE record_kind='project' DO NOTHING`, p.ID, p.Name)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrConflict
		}
		if err := execSQL(ctx, tx, `UPDATE registry SET name=?,dataset_id=?,dataset_name=?,code_dataset_id=?,code_enabled=?,
			code_configured=?,auto_capture=?,auto_capture_version=?,auto_capture_updated_at=?,auto_capture_reason=?,auto_capture_actor=?,source=?,status=?,desired_revision=?,
			operation_id=?,import_acl=?,tool_graph_json=?,applied_json=?,extra_json=? WHERE record_kind='project' AND id=?`, p.Name, p.DatasetID, p.DatasetName, p.CodeDatasetID,
			boolToInt(p.CodeEnabled), boolToInt(p.CodeConfigured), boolToInt(p.AutoCapture), max(1, p.AutoCaptureVersion), p.AutoCaptureUpdatedAt,
			p.AutoCaptureReason, p.AutoCaptureActor, p.Source, p.Status, p.DesiredRevision, p.OperationID, boolToInt(p.ImportACL), defaultText(p.ToolGraphJSON, "{}"),
			defaultText(p.AppliedJSON, "{}"), defaultText(p.ExtraJSON, "{}"), p.ID); err != nil {
			return err
		}
		for _, alias := range p.Aliases {
			if err := execSQL(ctx, tx, `INSERT INTO registry(record_kind,project_id,alias_path) VALUES('alias',?,?) ON CONFLICT DO NOTHING`,
				p.ID, filepath.Clean(alias)); err != nil {
				return err
			}
		}

		if protected {
			if err := execSQL(ctx, tx, `UPDATE registry SET access='none', capture=NULL, auto_process=NULL
				WHERE record_kind='acl' AND target_kind='project' AND target_id=?`, p.ID); err != nil {
				return err
			}
		}
		insertACL := `INSERT INTO registry(record_kind,target_kind,target_id,agent_id,access) VALUES('acl','project',?,?,?)`
		if protected || initialACL != nil || grantActiveMaintain {
			insertACL += ` ON CONFLICT(target_kind,target_id,agent_id) WHERE record_kind='acl' DO UPDATE SET access=excluded.access`
		} else {
			insertACL += ` ON CONFLICT DO NOTHING`
		}
		type activeAgent struct {
			id, retiredAt string
			access        AccessLevel
		}
		active, err := queryList(ctx, tx, func(row scanner) (activeAgent, error) {
			var a activeAgent
			err := row.Scan(&a.id, &a.access, &a.retiredAt)
			return a, err
		}, `SELECT id, default_access, retired_at FROM registered_agents WHERE archived=0 ORDER BY id`)
		if err != nil {
			return err
		}
		for _, a := range active {
			if strings.TrimSpace(a.retiredAt) != "" {
				continue
			}
			access := AccessNone
			switch {
			case protected:
			case initialACL != nil:
				if level, ok := initialACL[a.id]; ok {
					access = level
				}
			case grantActiveMaintain:
				access = AccessMaintain
			case a.access != AccessNone:
				continue
			}
			if err := execSQL(ctx, tx, insertACL, p.ID, a.id, access); err != nil {
				return err
			}
		}
		return nil
	})
}

func projectWithAliases(ctx context.Context, db sqlReader, id string) (Project, error) {
	p, err := scanProject(db.QueryRowContext(ctx, `SELECT `+projectColumns+` FROM registered_projects WHERE id=?`, id))
	if err != nil {
		return p, err
	}
	p.Aliases, err = queryList(ctx, db, func(row scanner) (string, error) {
		var alias string
		err := row.Scan(&alias)
		return alias, err
	}, `SELECT alias_path FROM project_aliases WHERE project_id=? ORDER BY alias_path`, id)
	return p, err
}

func (s *Store) GetProject(ctx context.Context, id string) (Project, error) {
	var p Project
	err := s.readTx(ctx, func(tx *sql.Tx) error {
		var err error
		p, err = projectWithAliases(ctx, tx, id)
		return err
	})
	return p, err
}

func (s *Store) ListProjects(ctx context.Context) ([]Project, error) {
	var projects []Project
	err := s.readTx(ctx, func(tx *sql.Tx) error {
		var err error
		projects, err = queryList(ctx, tx, scanProject, `SELECT `+projectColumns+` FROM registered_projects ORDER BY id`)
		if err != nil {
			return err
		}
		aliases, err := tx.QueryContext(ctx, `SELECT project_id,alias_path FROM project_aliases ORDER BY project_id,alias_path`)
		if err != nil {
			return err
		}
		defer aliases.Close()
		byID := make(map[string]*Project, len(projects))
		for i := range projects {
			p := &projects[i]
			p.Aliases = []string{}
			byID[p.ID] = p
		}
		for aliases.Next() {
			var id, alias string
			if err := aliases.Scan(&id, &alias); err != nil {
				return err
			}
			if p := byID[id]; p != nil {
				p.Aliases = append(p.Aliases, alias)
			}
		}
		return aliases.Err()
	})
	return projects, err
}

func (s *Store) DeleteProject(ctx context.Context, id string) error {
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		p := Project{ID: id}
		if err := tx.QueryRowContext(ctx, `SELECT name,dataset_id,dataset_name,code_dataset_id FROM registered_projects WHERE id=?`, id).
			Scan(&p.Name, &p.DatasetID, &p.DatasetName, &p.CodeDatasetID); err != nil {
			return rowError(err)
		}
		if isProtectedProject(p) {
			return fmt.Errorf("cannot delete protected project %s: %w", id, ErrForbidden)
		}
		if err := requireAffected(tx.ExecContext(ctx, `DELETE FROM registry WHERE record_kind='project' AND id=?`, id)); err != nil {
			return err
		}
		if err := execSQL(ctx, tx, `DELETE FROM registry WHERE record_kind='acl' AND target_kind='project' AND target_id=?`, id); err != nil {
			return err
		}
		referenced := make(map[string]bool)
		activeProjects := make(map[string]bool)
		type datasetReference struct {
			datasetID string
			project   bool
		}
		refRows, err := queryList(ctx, tx, func(row scanner) (datasetReference, error) {
			var ref datasetReference
			err := row.Scan(&ref.datasetID, &ref.project)
			return ref, err
		}, `SELECT dataset_id,1 FROM registered_projects WHERE dataset_id<>''
			UNION ALL SELECT code_dataset_id,1 FROM registered_projects WHERE code_dataset_id<>''
			UNION ALL SELECT dataset_id,0 FROM common_config WHERE dataset_id<>''`)
		if err != nil {
			return err
		}
		for _, ref := range refRows {
			if canon := CatalogIdentityKey(ref.datasetID); canon != "" {
				referenced[canon] = true
				if ref.project {
					activeProjects[canon] = true
				}
			}
		}

		now := NowUTCMicro()
		seenDatasets := make(map[string]bool, 2)
		for i, rawDS := range []string{p.DatasetID, p.CodeDatasetID} {
			canon := CatalogIdentityKey(rawDS)
			if canon == "" || seenDatasets[canon] {
				continue
			}
			seenDatasets[canon] = true
			if referenced[canon] {
				continue
			}
			if i == 0 {
				if err := rememberRemovedBindingOwnersTx(ctx, tx, id, canon, now, activeProjects); err != nil {
					return err
				}
			}
			if err := execSQL(ctx, tx, `INSERT OR IGNORE INTO conversation(record_kind,dataset_id,session_id,removed_at)
				SELECT 'removed_owner',?,session_id,? FROM conversation
				WHERE record_kind='session' AND memlane_catalog_identity(dataset_id)=?`,
				canon, now, canon); err != nil {
				return err
			}
			if err := clearCatalogDocumentsTx(ctx, tx, " AND memlane_catalog_identity(dataset_id)=?", canon); err != nil {
				return err
			}
			if err := execSQL(ctx, tx, `DELETE FROM conversation WHERE record_kind='session' AND memlane_catalog_identity(dataset_id)=?`, canon); err != nil {
				return err
			}
			if err := execSQL(ctx, tx, `DELETE FROM catalog WHERE record_kind='dataset' AND memlane_catalog_identity(dataset_id)=?`, canon); err != nil {
				return err
			}
			if err := execSQL(ctx, tx, `DELETE FROM conversation WHERE record_kind='relation' AND memlane_catalog_identity(dataset_id)=?`, canon); err != nil {
				return err
			}
		}
		if err := execSQL(ctx, tx, `DELETE FROM conversation WHERE record_kind='binding' AND project_id=?`, id); err != nil {
			return err
		}
		if err := execSQL(ctx, tx, `UPDATE conversation AS capture_messages SET status='cancelled_project_removed',updated_at=?,
			capture_phase=CASE WHEN (`+captureArchiveDispatchSQL+`)='never_dispatched' THEN 'pending'
				WHEN capture_phase IN ('claimed','saved','failed') THEN capture_phase
				WHEN (`+captureArchiveDispatchSQL+`)='dispatched' THEN 'claimed'
				ELSE 'cancelled_project_removed' END,
			capture_phase_at=CASE WHEN capture_phase IN ('claimed','saved','failed') OR (`+captureArchiveDispatchSQL+`)='never_dispatched' THEN capture_phase_at ELSE ? END
			WHERE capture_messages.record_kind='message' AND project_id=? AND status IN ('pending','failed')`, now, now, id); err != nil {
			return err
		}
		if err := execSQL(ctx, tx, `UPDATE conversation AS capture_messages SET extract_work_phase='cancelled_project_removed',
			capture_phase=CASE WHEN capture_phase NOT IN ('claimed','saved','failed') AND (`+captureArchiveDispatchSQL+`)='dispatched'
				THEN 'claimed' ELSE capture_phase END,
			extract_work_phase_at=?,extract_result_unknown=0 WHERE capture_messages.record_kind='message' AND project_id=?
			AND extract_work_phase IN ('awaiting_capture','queued','debouncing','claimed','dispatched','engine_waiting','engine_started','failed')`, now, id); err != nil {
			return err
		}
		return nil
	})
}

// A project binding identifies the main dataset. The code dataset's ownership
// can only be recovered from its own catalog or capture evidence.
func rememberRemovedBindingOwnersTx(ctx context.Context, tx *sql.Tx, projectID, datasetID, removedAt string, activeProjects map[string]bool) error {
	keys, err := queryList(ctx, tx, func(row scanner) (string, error) {
		var key string
		err := row.Scan(&key)
		return key, err
	}, `SELECT session_key FROM conversation WHERE record_kind='binding' AND project_id=? AND session_key IS NOT NULL`, projectID)
	if err != nil {
		return err
	}
	bindings := make(map[string][]string)
	for _, key := range keys {
		if key == "" {
			continue
		}
		bindings[key] = append(bindings[key], key)
		if decoded := SessionIDForBindingKey(key); decoded != "" && decoded != key {
			bindings[decoded] = append(bindings[decoded], key)
		}
	}
	if len(bindings) == 0 {
		return nil
	}
	sessionIDs := make([]string, 0, len(bindings))
	for id := range bindings {
		sessionIDs = append(sessionIDs, id)
	}
	encoded, err := json.Marshal(sessionIDs)
	if err != nil {
		return err
	}
	type ownerEvidence struct{ sessionID, datasetID, kind string }
	evidence, err := queryList(ctx, tx, func(row scanner) (ownerEvidence, error) {
		var owner ownerEvidence
		err := row.Scan(&owner.sessionID, &owner.datasetID, &owner.kind)
		return owner, err
	}, `WITH wanted(session_id) AS (SELECT value FROM json_each(?))
		SELECT session_id,dataset_id,record_kind FROM conversation
		WHERE record_kind IN ('session','removed_owner','removed_binding') AND session_id IN (SELECT session_id FROM wanted)
		UNION SELECT session_id,dataset_id,'capture' FROM capture_messages WHERE session_id IN (SELECT session_id FROM wanted)`, string(encoded))
	if err != nil {
		return err
	}
	for _, owner := range evidence {
		normalized := CatalogIdentityKey(owner.datasetID)
		if normalized == "" {
			continue
		}
		// Own evidence already covers the session. An earlier retired owner
		// makes a later binding ambiguous. A competing live scope does not
		// erase the binding being removed.
		if normalized == CatalogIdentityKey(datasetID) || owner.kind == "removed_owner" || owner.kind == "removed_binding" || !activeProjects[normalized] {
			delete(bindings, owner.sessionID)
		}
	}
	if len(bindings) == 0 {
		return nil
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT OR IGNORE INTO conversation(record_kind,dataset_id,session_id,session_key,removed_at)
		VALUES('removed_binding',?,?,?,?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, sessionID := range sessionIDs {
		for _, key := range bindings[sessionID] {
			if _, err := stmt.ExecContext(ctx, datasetID, sessionID, key, removedAt); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) ClearRemovedSessionOwners(ctx context.Context, datasetID string) error {
	key := CatalogIdentityKey(datasetID)
	if key == "" {
		return nil
	}
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		return execSQL(ctx, tx, `DELETE FROM conversation WHERE record_kind IN ('removed_owner','removed_binding') AND memlane_catalog_identity(dataset_id)=?`, key)
	})
}

func (s *Store) MatchProjectByPath(ctx context.Context, rawPath string) (Project, error) {
	if !filepath.IsAbs(rawPath) {
		return Project{}, ErrNotFound
	}
	var p Project
	err := s.readTx(ctx, func(tx *sql.Tx) error {
		for path := filepath.Clean(rawPath); ; path = filepath.Dir(path) {
			var id string
			err := tx.QueryRowContext(ctx, `SELECT a.project_id FROM project_aliases a JOIN registered_projects p ON p.id=a.project_id
				WHERE a.alias_path=? ORDER BY a.project_id LIMIT 1`, path).Scan(&id)
			if err == nil {
				p, err = projectWithAliases(ctx, tx, id)
				return err
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if filepath.Dir(path) == path {
				return ErrNotFound
			}
		}
	})
	return p, err
}

func (s *Store) SetProjectAutoCapture(ctx context.Context, projectID string, enabled bool) (Project, error) {
	return s.SetProjectAutoCaptureWithMeta(ctx, projectID, enabled, "user", "")
}

func (s *Store) SetProjectAutoCaptureWithMeta(ctx context.Context, projectID string, enabled bool, actor, reason string) (Project, error) {
	actor = defaultText(actor, "user")
	if reason == "" {
		reason = "user_disabled"
		if enabled {
			reason = "user_enabled"
		}
	}
	var p Project
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		if err := execSQL(ctx, tx, `UPDATE registry SET auto_capture=?,auto_capture_version=auto_capture_version+1,
			auto_capture_updated_at=?,auto_capture_reason=?,auto_capture_actor=? WHERE record_kind='project' AND id=? AND auto_capture<>?`,
			boolToInt(enabled), NowUTCMicro(), reason, actor, projectID, boolToInt(enabled)); err != nil {
			return err
		}
		var err error
		p, err = projectWithAliases(ctx, tx, projectID)
		return err
	})
	return p, err
}

func (s *Store) ConnectAgent(ctx context.Context, a Agent) error {
	a.DefaultAccess = AccessNone
	return s.WithTx(ctx, func(tx *sql.Tx) error { return connectAgent(ctx, tx, a) })
}

func connectAgent(ctx context.Context, tx *sql.Tx, a Agent) error {
	if err := writeAgent(ctx, tx, a, false); err != nil {
		return err
	}
	return execSQL(ctx, tx, `INSERT INTO registry(record_kind,target_kind,target_id,agent_id,access)
		SELECT 'acl','project',id,?,'none' FROM registered_projects
		UNION ALL SELECT 'acl','common',id,?,'none' FROM common_config WHERE singleton=1
		ON CONFLICT DO NOTHING`, a.ID, a.ID)
}

func (s *Store) SaveConnectionAgent(ctx context.Context, a Agent, registered bool, expected int) error {
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		if err := bumpRegistryRevision(ctx, tx, &expected); err != nil {
			return err
		}
		if registered {
			return writeAgent(ctx, tx, a, true)
		}
		a.DefaultAccess = AccessNone
		return connectAgent(ctx, tx, a)
	})
}

func (s *Store) UpsertAgent(ctx context.Context, a Agent) error {
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		return writeAgent(ctx, tx, a, true)
	})
}

func writeAgent(ctx context.Context, db sqlExecer, a Agent, upsert bool) error {
	if err := requireIDs(a.ID, a.Name); err != nil {
		return err
	}
	if a.DefaultAccess == "" {
		a.DefaultAccess = AccessNone
	}
	if err := ValidateAccessLevel(a.DefaultAccess); err != nil {
		return err
	}
	query := `INSERT INTO registry (record_kind,` + agentColumns + `) VALUES('agent',?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`
	if upsert {
		query += ` ON CONFLICT(id) WHERE record_kind='agent' DO UPDATE SET kind=excluded.kind,name=excluded.name,principal_id=excluded.principal_id,
			key_file=excluded.key_file,control_token_file=excluded.control_token_file,default_access=excluded.default_access,
			host_profile=excluded.host_profile,host_profile_fingerprint=excluded.host_profile_fingerprint,
			capabilities_json=excluded.capabilities_json,entrypoints_json=excluded.entrypoints_json,installation_json=excluded.installation_json,
			archived=excluded.archived,retired_at=excluded.retired_at,extra_json=excluded.extra_json`
	}
	return insertError(execSQL(ctx, db, query, a.ID, a.Kind, a.Name, a.PrincipalID, a.KeyFile, a.ControlTokenFile, a.DefaultAccess,
		a.HostProfile, a.HostProfileFingerprint, defaultText(a.CapabilitiesJSON, "{}"), defaultText(a.EntrypointsJSON, "[]"),
		defaultText(a.InstallationJSON, "{}"), boolToInt(a.Archived), a.RetiredAt, defaultText(a.ExtraJSON, "{}")))
}

func (s *Store) GetAgent(ctx context.Context, id string) (Agent, error) {
	return scanAgent(s.db.QueryRowContext(ctx, `SELECT `+agentColumns+` FROM registered_agents WHERE id=?`, id))
}

func (s *Store) ListAgents(ctx context.Context, includeArchived bool) ([]Agent, error) {
	return queryList(ctx, s.db, scanAgent, `SELECT `+agentColumns+` FROM registered_agents WHERE (? OR archived=0) ORDER BY id`, includeArchived)
}

// ListStoredAgents reads registrations without opening or migrating the store.
func ListStoredAgents(ctx context.Context, path string) ([]Agent, error) {
	db, err := openMigrationSQLite(path, "ro")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return (&Store{db: db}).ListAgents(ctx, true)
}

const aclColumns = "target_kind,target_id,agent_id,access,capture,auto_process"

func scanACL(row scanner) (ACLOverride, error) {
	var a ACLOverride
	err := row.Scan(&a.TargetKind, &a.TargetID, &a.AgentID, &a.Access, &a.Capture, &a.AutoProcess)
	return a, rowError(err)
}

func (s *Store) SetACLOverride(ctx context.Context, a ACLOverride) error {
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		return writeACLOverride(ctx, tx, a)
	})
}

func (s *Store) UpdateACLOverride(ctx context.Context, a ACLOverride, expected *int) error {
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		if err := bumpRegistryRevision(ctx, tx, expected); err != nil {
			return err
		}
		return writeACLOverride(ctx, tx, a)
	})
}

func bumpRegistryRevision(ctx context.Context, tx *sql.Tx, expected *int) error {
	result, err := tx.ExecContext(ctx, `UPDATE registry SET revision=revision+1 WHERE record_kind='global' AND defaults_present=1 AND (? IS NULL OR revision=?)`, expected, expected)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err == nil && changed == 0 {
		return ErrConflict
	}
	return err
}

func writeACLOverride(ctx context.Context, tx *sql.Tx, a ACLOverride) error {
	if a.TargetKind != "project" && a.TargetKind != "common" {
		return ErrInvalidArgument
	}
	if err := requireIDs(a.TargetID, a.AgentID); err != nil {
		return err
	}
	if a.Access != nil {
		if err := ValidateAccessLevel(*a.Access); err != nil {
			return err
		}
	}
	if a.TargetKind == "project" && (a.Access != nil && *a.Access != AccessNone ||
		a.Capture != nil && *a.Capture || a.AutoProcess != nil && *a.AutoProcess) {
		p := Project{ID: a.TargetID}
		if !isProtectedProject(p) {
			err := tx.QueryRowContext(ctx, `SELECT name,dataset_id,dataset_name FROM registered_projects WHERE id=?`, p.ID).
				Scan(&p.Name, &p.DatasetID, &p.DatasetName)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if isProtectedProject(p) {
			return fmt.Errorf("protected project %s cannot grant agent access: %w", a.TargetID, ErrProjectProtected)
		}
	}
	return execSQL(ctx, tx, `INSERT INTO registry(record_kind,`+aclColumns+`) VALUES('acl',?,?,?,?,?,?)
		ON CONFLICT(target_kind,target_id,agent_id) WHERE record_kind='acl' DO UPDATE SET access=excluded.access,capture=excluded.capture,
		auto_process=excluded.auto_process`, a.TargetKind, a.TargetID, a.AgentID, a.Access, a.Capture, a.AutoProcess)
}

func getACL(ctx context.Context, db sqlReader, kind, id, agentID string) (ACLOverride, error) {
	return scanACL(db.QueryRowContext(ctx, `SELECT `+aclColumns+` FROM project_acl_overrides WHERE target_kind=? AND target_id=? AND agent_id=?`, kind, id, agentID))
}

func (s *Store) GetACLOverride(ctx context.Context, kind, id, agentID string) (ACLOverride, error) {
	return getACL(ctx, s.db, kind, id, agentID)
}

func (s *Store) DeleteACLOverride(ctx context.Context, kind, id, agentID string) error {
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		return execSQL(ctx, tx, `DELETE FROM registry WHERE record_kind='acl' AND target_kind=? AND target_id=? AND agent_id=?`, kind, id, agentID)
	})
}

func (s *Store) ListACLOverrides(ctx context.Context, kind, id string) ([]ACLOverride, error) {
	return queryList(ctx, s.db, scanACL, `SELECT `+aclColumns+` FROM project_acl_overrides WHERE target_kind=? AND target_id=? ORDER BY agent_id`, kind, id)
}

func (s *Store) GetRegistryDefaults(ctx context.Context) (RegistryDefaults, error) {
	return scanRegistryDefaults(s.db.QueryRowContext(ctx, `SELECT `+registryDefaultsColumns+` FROM defaults WHERE singleton=1`))
}

func (s *Store) GetCommonConfig(ctx context.Context) (CommonConfig, error) {
	return scanCommonConfig(s.db.QueryRowContext(ctx, `SELECT `+commonConfigColumns+` FROM common_config WHERE singleton=1`))
}

func (s *Store) EvaluateProjectACL(ctx context.Context, projectID, agentID string) (EffectiveACL, error) {
	var result EffectiveACL
	err := s.readTx(ctx, func(tx *sql.Tx) error {
		p, err := scanProject(tx.QueryRowContext(ctx, `SELECT `+projectColumns+` FROM registered_projects WHERE id=?`, projectID))
		if err != nil {
			return err
		}
		result, err = evaluateACL(ctx, tx, "project", projectID, agentID, p)
		return err
	})
	return result, err
}

func (s *Store) EvaluateCommonACL(ctx context.Context, agentID string) (EffectiveACL, error) {
	var result EffectiveACL
	err := s.readTx(ctx, func(tx *sql.Tx) error {
		var id string
		if err := tx.QueryRowContext(ctx, `SELECT id FROM common_config WHERE singleton=1`).Scan(&id); err != nil {
			return rowError(err)
		}
		var err error
		result, err = evaluateACL(ctx, tx, "common", id, agentID, Project{AutoCaptureVersion: 1})
		return err
	})
	return result, err
}

func evaluateACL(ctx context.Context, tx *sql.Tx, kind, id, agentID string, p Project) (EffectiveACL, error) {
	d, err := scanRegistryDefaults(tx.QueryRowContext(ctx, `SELECT `+registryDefaultsColumns+` FROM defaults WHERE singleton=1`))
	if err != nil {
		return EffectiveACL{}, err
	}
	var agentDefault AccessLevel
	var archived bool
	var retiredAt string
	err = tx.QueryRowContext(ctx, `SELECT default_access, archived, retired_at FROM registered_agents WHERE id=?`, agentID).
		Scan(&agentDefault, &archived, &retiredAt)
	if errors.Is(err, sql.ErrNoRows) {
		return EffectiveACL{}, fmt.Errorf("agent not registered: %w", ErrForbidden)
	}
	if err != nil {
		return EffectiveACL{}, err
	}
	if archived || strings.TrimSpace(retiredAt) != "" {
		return EffectiveACL{}, fmt.Errorf("agent archived or retired: %w", ErrForbidden)
	}
	o, err := getACL(ctx, tx, kind, id, agentID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return EffectiveACL{}, err
	}
	if o.Access != nil {
		d.Access = *o.Access
	} else if agentDefault == AccessNone {
		d.Access = AccessNone
	}
	if kind == "common" {
		acl := EffectiveACL{Access: AccessNone, Permissions: []string{}, CaptureScope: "project", AutoCaptureVersion: p.AutoCaptureVersion}
		if d.Access != AccessNone {
			acl.Access = AccessRead
			acl.Permissions = []string{"read"}
		}
		return acl, nil
	}
	if o.Capture != nil {
		d.Capture = *o.Capture
	}
	if o.AutoProcess != nil {
		d.AutoProcess = *o.AutoProcess
	}
	protected := isProtectedProject(p)
	if protected {
		d.Access, d.Capture, d.AutoProcess = AccessNone, false, false
	}
	permissions := []string{}
	switch d.Access {
	case AccessRead:
		permissions = []string{"read"}
	case AccessMaintain:
		permissions = []string{"read", "write"}
	}
	scope := "ok"
	switch {
	case protected:
		scope = "default"
	case !p.AutoCapture:
		scope = "project"
	case !d.Capture && o.Capture != nil:
		scope = "agent"
	case !d.Capture:
		scope = "default"
	}
	return EffectiveACL{Access: d.Access, Capture: d.Capture, AutoProcess: d.AutoProcess, Permissions: permissions,
		CanCapture: p.AutoCapture && d.Capture && d.Access == AccessMaintain, CaptureScope: scope, ProjectAutoCapture: p.AutoCapture,
		AutoCaptureVersion: p.AutoCaptureVersion, AutoCaptureUpdatedAt: p.AutoCaptureUpdatedAt, AutoCaptureReason: p.AutoCaptureReason, AutoCaptureActor: p.AutoCaptureActor, CanAutoProcess: d.AutoProcess && d.Access == AccessMaintain}, nil
}

// SessionIDForBindingKey decodes the current agent/session tuple and the
// original binding format, in which the complete key was the session ID.
func SessionIDForBindingKey(key string) string {
	var tuple []string
	if json.Unmarshal([]byte(key), &tuple) == nil && len(tuple) == 2 {
		return tuple[1]
	}
	return key
}

func scanSessionBinding(row scanner) (SessionBinding, error) {
	var b SessionBinding
	err := row.Scan(&b.SessionKey, &b.ProjectID, &b.UpdatedAt)
	return b, rowError(err)
}
func upsertSessionBindingTx(ctx context.Context, tx *sql.Tx, sessionKey, projectID string, updatedAt float64) error {
	if err := requireIDs(sessionKey, projectID); err != nil {
		return err
	}
	return execSQL(ctx, tx, `INSERT INTO conversation(record_kind,session_key,project_id,binding_updated_at) VALUES('binding',?,?,?)
		ON CONFLICT(session_key) WHERE record_kind='binding' DO UPDATE SET
		project_id=excluded.project_id,binding_updated_at=excluded.binding_updated_at`, sessionKey, projectID, updatedAt)
}

func (s *Store) UpsertSessionBinding(ctx context.Context, sessionKey, projectID string, updatedAt float64) error {
	if err := requireIDs(sessionKey, projectID); err != nil {
		return err
	}
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		return upsertSessionBindingTx(ctx, tx, sessionKey, projectID, updatedAt)
	})
}
func (s *Store) GetSessionBinding(ctx context.Context, sessionKey string) (SessionBinding, error) {
	return scanSessionBinding(s.db.QueryRowContext(ctx, `SELECT session_key,project_id,binding_updated_at FROM conversation WHERE record_kind='binding' AND session_key=?`, sessionKey))
}
func (s *Store) ListProjectSessions(ctx context.Context, projectID string) ([]SessionBinding, error) {
	return queryList(ctx, s.db, scanSessionBinding, `SELECT session_key,project_id,binding_updated_at FROM conversation WHERE record_kind='binding' AND project_id=? ORDER BY session_key`, projectID)
}

const projectColumns = `id, name, dataset_id, dataset_name, code_dataset_id, code_enabled, code_configured,
		auto_capture, auto_capture_version, auto_capture_updated_at, auto_capture_reason, auto_capture_actor, source, status, desired_revision, operation_id,
		import_acl, tool_graph_json, applied_json, extra_json`

func scanProject(row scanner) (Project, error) {
	var p Project
	err := row.Scan(&p.ID, &p.Name, &p.DatasetID, &p.DatasetName, &p.CodeDatasetID, &p.CodeEnabled, &p.CodeConfigured,
		&p.AutoCapture, &p.AutoCaptureVersion, &p.AutoCaptureUpdatedAt, &p.AutoCaptureReason, &p.AutoCaptureActor, &p.Source, &p.Status, &p.DesiredRevision, &p.OperationID,
		&p.ImportACL, &p.ToolGraphJSON, &p.AppliedJSON, &p.ExtraJSON)
	return p, rowError(err)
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

const registryDefaultsColumns = `access, capture, auto_process, revision, service_namespace, runtime_catalog_imported, reserved_datasets_json,
		tool_graph_json, host_targets_json, extra_json`

func scanRegistryDefaults(row scanner) (RegistryDefaults, error) {
	var p RegistryDefaults
	err := row.Scan(&p.Access, &p.Capture, &p.AutoProcess, &p.Revision, &p.ServiceNamespace, &p.RuntimeCatalogImported, &p.ReservedDatasetsJSON,
		&p.ToolGraphJSON, &p.HostTargetsJSON, &p.ExtraJSON)
	return p, rowError(err)
}

func (s *Store) UpsertRegistryDefaults(ctx context.Context, p RegistryDefaults) error {
	if err := ValidateAccessLevel(p.Access); err != nil {
		return err
	}
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		return execSQL(ctx, tx, `INSERT INTO registry(record_kind,defaults_present,`+registryDefaultsColumns+`)
			VALUES('global',1,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(record_kind) WHERE record_kind='global' DO UPDATE SET
			defaults_present=1,
			access=excluded.access, capture=excluded.capture, auto_process=excluded.auto_process,
			revision=excluded.revision, service_namespace=excluded.service_namespace, runtime_catalog_imported=excluded.runtime_catalog_imported,
			reserved_datasets_json=excluded.reserved_datasets_json, tool_graph_json=excluded.tool_graph_json, host_targets_json=excluded.host_targets_json,
			extra_json=excluded.extra_json`,
			p.Access, boolToInt(p.Capture), boolToInt(p.AutoProcess), p.Revision, p.ServiceNamespace, boolToInt(p.RuntimeCatalogImported), defaultText(p.ReservedDatasetsJSON, "[]"),
			defaultText(p.ToolGraphJSON, "{}"), defaultText(p.HostTargetsJSON, "{}"), defaultText(p.ExtraJSON, "{}"))
	})
}

const commonConfigColumns = `id, name, kind, dataset_id, dataset_name, code_enabled, status,
		desired_revision, operation_id, applied_json, extra_json`

func scanCommonConfig(row scanner) (CommonConfig, error) {
	var p CommonConfig
	err := row.Scan(&p.ID, &p.Name, &p.Kind, &p.DatasetID, &p.DatasetName, &p.CodeEnabled, &p.Status,
		&p.DesiredRevision, &p.OperationID, &p.AppliedJSON, &p.ExtraJSON)
	return p, rowError(err)
}

func (s *Store) UpsertCommonConfig(ctx context.Context, p CommonConfig) error {
	if err := requireIDs(p.ID, p.Name); err != nil {
		return err
	}
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		return execSQL(ctx, tx, `INSERT INTO registry(record_kind,`+commonConfigColumns+`)
			VALUES('common',?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(record_kind) WHERE record_kind='common' DO UPDATE SET
			id=excluded.id, name=excluded.name, kind=excluded.kind,
			dataset_id=excluded.dataset_id, dataset_name=excluded.dataset_name, code_enabled=excluded.code_enabled,
			status=excluded.status, desired_revision=excluded.desired_revision, operation_id=excluded.operation_id,
			applied_json=excluded.applied_json, extra_json=excluded.extra_json`,
			p.ID, p.Name, defaultText(p.Kind, "common"), p.DatasetID, p.DatasetName, boolToInt(p.CodeEnabled), p.Status,
			p.DesiredRevision, p.OperationID, defaultText(p.AppliedJSON, "{}"), defaultText(p.ExtraJSON, "{}"))
	})
}
