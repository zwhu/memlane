package domain

import (
	"context"
	"database/sql"
	"fmt"
)

const profilesToolgraphDDL = `
CREATE TABLE IF NOT EXISTS user_profiles (
 instance_id TEXT PRIMARY KEY, kind TEXT NOT NULL DEFAULT '', operation_id TEXT NOT NULL DEFAULT '',
 method TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT '', dataset_id TEXT NOT NULL DEFAULT '',
 document_dataset_id TEXT NOT NULL DEFAULT '', document_data_id TEXT NOT NULL DEFAULT '',
 previous_dataset_id TEXT NOT NULL DEFAULT '', previous_data_id TEXT NOT NULL DEFAULT '', content_hash TEXT NOT NULL DEFAULT '',
 started_at REAL NOT NULL DEFAULT 0, updated_at REAL NOT NULL DEFAULT 0, progress_json TEXT NOT NULL DEFAULT '{}',
 extra_json TEXT NOT NULL DEFAULT '{}'
);
CREATE TABLE IF NOT EXISTS user_profile_attempts (
 operation_id TEXT PRIMARY KEY, instance_id TEXT NOT NULL DEFAULT '', kind TEXT NOT NULL DEFAULT '',
 method TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT '', dataset_id TEXT NOT NULL DEFAULT '',
 document_dataset_id TEXT NOT NULL DEFAULT '', document_data_id TEXT NOT NULL DEFAULT '',
 previous_dataset_id TEXT NOT NULL DEFAULT '', previous_data_id TEXT NOT NULL DEFAULT '', content_hash TEXT NOT NULL DEFAULT '',
 error_code TEXT NOT NULL DEFAULT '', exit_code INTEGER, failure_reason TEXT NOT NULL DEFAULT '',
 started_at REAL NOT NULL DEFAULT 0, updated_at REAL NOT NULL DEFAULT 0, progress_json TEXT NOT NULL DEFAULT '{}',
 extra_json TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX IF NOT EXISTS idx_user_profile_attempts_instance ON user_profile_attempts(instance_id,operation_id);
CREATE TABLE IF NOT EXISTS tool_graph_jobs (
 scope TEXT NOT NULL CHECK(scope IN ('control','service')), operation_id TEXT NOT NULL,
 dataset_id TEXT NOT NULL DEFAULT '', user_id TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT '',
 signature TEXT NOT NULL DEFAULT '', error_code TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL DEFAULT '',
 started_at TEXT NOT NULL DEFAULT '', ended_at TEXT NOT NULL DEFAULT '', payload_json TEXT NOT NULL DEFAULT '{}',
 PRIMARY KEY(scope,operation_id)
);
`

type DocumentRef struct{ DatasetID, DataID string }

type UserProfile struct {
	InstanceID, Kind, OperationID, Method, Status, DatasetID string
	Document, Previous                                       DocumentRef
	ContentHash                                              string
	StartedAt, UpdatedAt                                     float64
	ProgressJSON, ExtraJSON                                  string
}

type UserProfileAttempt struct {
	OperationID, InstanceID, Kind, Method, Status, DatasetID string
	Document, Previous                                       DocumentRef
	ContentHash, ErrorCode                                   string
	ExitCode                                                 *int
	FailureReason                                            string
	StartedAt, UpdatedAt                                     float64
	ProgressJSON, ExtraJSON                                  string
}

const userProfileColumns = `instance_id, kind, operation_id, method, status, dataset_id, document_dataset_id,
		document_data_id, previous_dataset_id, previous_data_id, content_hash, started_at, updated_at, progress_json,
		extra_json`

func scanUserProfile(row scanner) (UserProfile, error) {
	var p UserProfile
	err := row.Scan(&p.InstanceID, &p.Kind, &p.OperationID, &p.Method, &p.Status, &p.DatasetID, &p.Document.DatasetID,
		&p.Document.DataID, &p.Previous.DatasetID, &p.Previous.DataID, &p.ContentHash, &p.StartedAt, &p.UpdatedAt, &p.ProgressJSON,
		&p.ExtraJSON)
	return p, rowError(err)
}

func (s *Store) UpsertUserProfile(ctx context.Context, p UserProfile) error {
	if err := requireIDs(p.InstanceID); err != nil {
		return err
	}
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		return execSQL(ctx, tx, `INSERT INTO operations(kind,`+currentProfileOperationColumns+`)
			VALUES('profile_current',?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(instance_id) WHERE kind='profile_current' DO UPDATE SET
			profile_kind=excluded.profile_kind, operation_id=excluded.operation_id, method=excluded.method,
			op_status=excluded.op_status, dataset_id=excluded.dataset_id, document_dataset_id=excluded.document_dataset_id,
			document_data_id=excluded.document_data_id, previous_dataset_id=excluded.previous_dataset_id, previous_data_id=excluded.previous_data_id,
			content_hash=excluded.content_hash, started_epoch=excluded.started_epoch, updated_epoch=excluded.updated_epoch,
			progress_json=excluded.progress_json, extra_json=excluded.extra_json`,
			p.InstanceID, p.Kind, p.OperationID, p.Method, p.Status, p.DatasetID, p.Document.DatasetID,
			p.Document.DataID, p.Previous.DatasetID, p.Previous.DataID, p.ContentHash, p.StartedAt, p.UpdatedAt, defaultText(p.ProgressJSON, "{}"),
			defaultText(p.ExtraJSON, "{}"))
	})
}

func (s *Store) GetUserProfile(ctx context.Context, instanceID string) (UserProfile, error) {
	return scanUserProfile(s.db.QueryRowContext(ctx, `SELECT `+userProfileColumns+` FROM user_profiles`+` WHERE instance_id=?`, instanceID))
}

func (s *Store) ListUserProfiles(ctx context.Context) ([]UserProfile, error) {
	return queryList(ctx, s.db, scanUserProfile, `SELECT `+userProfileColumns+` FROM user_profiles WHERE instance_id IS NOT NULL ORDER BY instance_id`)
}

func (s *Store) DeleteUserProfile(ctx context.Context, instanceID string) error {
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		return requireAffected(tx.ExecContext(ctx, `DELETE FROM operations WHERE kind='profile_current' AND instance_id=?`, instanceID))
	})
}

const userProfileAttemptColumns = `operation_id, instance_id, kind, method, status, dataset_id, document_dataset_id,
		document_data_id, previous_dataset_id, previous_data_id, content_hash, error_code, exit_code, failure_reason,
		started_at, updated_at, progress_json, extra_json`

func scanUserProfileAttempt(row scanner) (UserProfileAttempt, error) {
	var p UserProfileAttempt
	err := row.Scan(&p.OperationID, &p.InstanceID, &p.Kind, &p.Method, &p.Status, &p.DatasetID, &p.Document.DatasetID,
		&p.Document.DataID, &p.Previous.DatasetID, &p.Previous.DataID, &p.ContentHash, &p.ErrorCode, &p.ExitCode, &p.FailureReason,
		&p.StartedAt, &p.UpdatedAt, &p.ProgressJSON, &p.ExtraJSON)
	return p, rowError(err)
}

func (s *Store) UpsertUserProfileAttempt(ctx context.Context, p UserProfileAttempt) error {
	if err := requireIDs(p.OperationID, p.InstanceID); err != nil {
		return err
	}
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		return execSQL(ctx, tx, `INSERT INTO operations(kind,`+profileAttemptOperationColumns+`)
			VALUES('profile_attempt',?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(operation_id) WHERE kind='profile_attempt' DO UPDATE SET
			instance_id=excluded.instance_id, profile_kind=excluded.profile_kind, method=excluded.method,
			op_status=excluded.op_status, dataset_id=excluded.dataset_id, document_dataset_id=excluded.document_dataset_id,
			document_data_id=excluded.document_data_id, previous_dataset_id=excluded.previous_dataset_id, previous_data_id=excluded.previous_data_id,
			content_hash=excluded.content_hash, error_code=excluded.error_code, exit_code=excluded.exit_code,
			failure_reason=excluded.failure_reason, started_epoch=excluded.started_epoch, updated_epoch=excluded.updated_epoch,
			progress_json=excluded.progress_json, extra_json=excluded.extra_json`,
			p.OperationID, p.InstanceID, p.Kind, p.Method, p.Status, p.DatasetID, p.Document.DatasetID,
			p.Document.DataID, p.Previous.DatasetID, p.Previous.DataID, p.ContentHash, p.ErrorCode, p.ExitCode, p.FailureReason,
			p.StartedAt, p.UpdatedAt, defaultText(p.ProgressJSON, "{}"), defaultText(p.ExtraJSON, "{}"))
	})
}

func (s *Store) GetUserProfileAttempt(ctx context.Context, operationID string) (UserProfileAttempt, error) {
	return scanUserProfileAttempt(s.db.QueryRowContext(ctx, `SELECT `+userProfileAttemptColumns+` FROM user_profile_attempts`+` WHERE operation_id=?`, operationID))
}

func (s *Store) ListUserProfileAttempts(ctx context.Context, instanceID string) ([]UserProfileAttempt, error) {
	return queryList(ctx, s.db, scanUserProfileAttempt, `SELECT `+userProfileAttemptColumns+` FROM user_profile_attempts WHERE operation_id IS NOT NULL AND (?='' OR instance_id=?) ORDER BY operation_id`, instanceID, instanceID)
}

func (s *Store) DeleteUserProfileAttempt(ctx context.Context, operationID string) error {
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		return requireAffected(tx.ExecContext(ctx, `DELETE FROM operations WHERE kind='profile_attempt' AND operation_id=?`, operationID))
	})
}

type ToolGraphJob struct {
	Scope       string
	OperationID string
	DatasetID   string
	UserID      string
	Status      string
	Signature   string
	ErrorCode   string
	CreatedAt   string
	StartedAt   string
	EndedAt     string
	PayloadJSON string
}

const toolGraphJobColumns = `scope, operation_id, dataset_id, user_id, status, signature, error_code,
		created_at, started_at, ended_at, payload_json`

func scanToolGraphJob(row scanner) (ToolGraphJob, error) {
	var p ToolGraphJob
	err := row.Scan(&p.Scope, &p.OperationID, &p.DatasetID, &p.UserID, &p.Status, &p.Signature, &p.ErrorCode,
		&p.CreatedAt, &p.StartedAt, &p.EndedAt, &p.PayloadJSON)
	return p, rowError(err)
}

func (s *Store) UpsertToolGraphJob(ctx context.Context, p ToolGraphJob) error {
	return s.SaveToolGraphJob(ctx, p, false)
}

// SaveToolGraphJob records a graph receipt and its catalog work together.
func (s *Store) SaveToolGraphJob(ctx context.Context, p ToolGraphJob, publish bool) error {
	if err := requireIDs(p.OperationID); err != nil {
		return err
	}
	if p.Scope != "control" && p.Scope != "service" {
		return fmt.Errorf("tool graph scope: %w", ErrInvalidArgument)
	}
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		if err := execSQL(ctx, tx, `INSERT INTO operations(kind,`+toolGraphOperationColumns+`)
			VALUES('tool_graph',?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(namespace,operation_id) WHERE kind='tool_graph' DO UPDATE SET
			dataset_id=excluded.dataset_id, user_id=excluded.user_id, op_status=excluded.op_status,
			signature=excluded.signature, error_code=excluded.error_code, created_at=excluded.created_at,
			started_at=excluded.started_at, ended_at=excluded.ended_at, payload_json=excluded.payload_json`,
			p.Scope, p.OperationID, p.DatasetID, p.UserID, p.Status, p.Signature, p.ErrorCode,
			p.CreatedAt, p.StartedAt, p.EndedAt, defaultText(p.PayloadJSON, "{}")); err != nil || !publish {
			return err
		}
		managed, projectID, err := isDatasetManagedTx(ctx, tx, p.DatasetID)
		if err != nil || !managed {
			return err
		}
		return upsertCatalogPublishStateTx(ctx, tx, p.DatasetID, projectID, "pending", "")
	})
}

func (s *Store) GetToolGraphJob(ctx context.Context, scope string, operationID string) (ToolGraphJob, error) {
	return scanToolGraphJob(s.db.QueryRowContext(ctx, `SELECT `+toolGraphJobColumns+` FROM tool_graph_jobs`+` WHERE scope=? AND operation_id=?`, scope, operationID))
}

func (s *Store) ListToolGraphJobs(ctx context.Context, scope string) ([]ToolGraphJob, error) {
	return queryList(ctx, s.db, scanToolGraphJob, `SELECT `+toolGraphJobColumns+` FROM tool_graph_jobs WHERE (?='' OR scope=?) ORDER BY scope,operation_id`, scope, scope)
}

func (s *Store) DeleteToolGraphJob(ctx context.Context, scope string, operationID string) error {
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		return requireAffected(tx.ExecContext(ctx, `DELETE FROM operations WHERE kind='tool_graph' AND namespace=? AND operation_id=?`, scope, operationID))
	})
}

// ToolGraphCleanupPending blocks extraction while its dataset contains a batch
// whose outcome and cleanup have not yet been recorded.
func (s *Store) ToolGraphCleanupPending(ctx context.Context, datasetID string) (bool, error) {
	var pending bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM tool_graph_jobs WHERE dataset_id=? AND `+unresolvedToolGraphBatches+`
	)`, datasetID).Scan(&pending)
	return pending, err
}

const unresolvedToolGraphBatches = `scope='control' AND status IN ('running','stopping')
    AND CASE WHEN json_valid(payload_json) THEN json_type(payload_json, '$.current_batch') = 'object' ELSE 0 END`

func (s *Store) ToolGraphCleanupDatasets(ctx context.Context) ([]string, error) {
	return queryList(ctx, s.db, func(row scanner) (string, error) {
		var datasetID string
		err := row.Scan(&datasetID)
		return datasetID, err
	}, `SELECT DISTINCT dataset_id FROM tool_graph_jobs WHERE `+unresolvedToolGraphBatches)
}

func (s *Store) DeferToolGraphBlockedExtraction(ctx context.Context, job SessionFlushJob) error {
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		if err := execSQL(ctx, tx, `UPDATE conversation SET extract_attempts=MAX(extract_attempts-1,0)
			WHERE record_kind='message' AND extract_batch_id=? AND extract_attempt_id=? AND extract_engine_started_at=''
			AND extract_work_phase IN `+extractionActive, job.ID, job.AttemptID); err != nil {
			return err
		}
		return completeSessionExtractionTx(ctx, tx, job, "queued", "", "", nil)
	})
}
