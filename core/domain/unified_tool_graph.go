package domain

import (
	"context"
	"database/sql"
	"errors"
)

const unifiedToolGraphColumns = `subject_id,ref_id,scope_id,coalesce(json_extract(payload_json,'$.user_id'),''),
	coalesce(json_extract(payload_json,'$.legacy_status'),status),coalesce(json_extract(payload_json,'$.signature'),''),
	coalesce(json_extract(payload_json,'$.error_code'),error_code),created_at,coalesce(json_extract(payload_json,'$.started_at'),''),
	coalesce(json_extract(payload_json,'$.ended_at'),''),coalesce(json_extract(payload_json,'$.payload'),'{}')`

func scanUnifiedToolGraphJob(row scanner) (p ToolGraphJob, err error) {
	err = row.Scan(&p.Scope, &p.OperationID, &p.DatasetID, &p.UserID, &p.Status, &p.Signature, &p.ErrorCode,
		&p.CreatedAt, &p.StartedAt, &p.EndedAt, &p.PayloadJSON)
	return p, rowError(err)
}

func (s *Store) UpsertToolGraphJob(ctx context.Context, p ToolGraphJob) error {
	return s.SaveToolGraphJob(ctx, p, false)
}

func (s *Store) SaveToolGraphJob(ctx context.Context, p ToolGraphJob, publish bool) error {
	if requireIDs(p.OperationID) != nil || p.Scope != "control" && p.Scope != "service" {
		return ErrInvalidArgument
	}
	status := p.Status
	switch status {
	case "queued":
		status = "pending"
	case "stopping":
		status = "running"
	case "completed":
		status = "succeeded"
	case "", "pending", "running", "succeeded", "failed", "result_unknown", "cancelled", "interrupted", "partial_failed":
	default:
		status = "archived"
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		now := NowUTCMicro()
		if err := execSQL(ctx, tx, `INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,error_code,payload_json,created_at,updated_at)
			VALUES('tool-graph:'||json_array(?,?),'tool_graph_job',?,?,?,?,?,json_object('legacy_status',?,'user_id',?,'signature',?,
			'started_at',?,'ended_at',?,'payload',json(?)),?,?)
			ON CONFLICT(kind,scope_id,subject_id,ref_id) WHERE ref_id<>'' DO UPDATE SET
			status=excluded.status,error_code=excluded.error_code,payload_json=excluded.payload_json,updated_at=excluded.updated_at`,
			p.Scope, p.OperationID, p.DatasetID, p.Scope, p.OperationID, status, p.ErrorCode, p.Status, p.UserID, p.Signature,
			p.StartedAt, p.EndedAt, defaultText(p.PayloadJSON, "{}"), defaultText(p.CreatedAt, now), now); err != nil || !publish {
			return err
		}
		project, err := managedCatalogProject(ctx, tx, p.DatasetID)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		return writeUnifiedCatalogPublish(ctx, tx, CanonicalUUID(p.DatasetID), project, "pending", "")
	})
}

func (s *Store) GetToolGraphJob(ctx context.Context, scope, operation string) (ToolGraphJob, error) {
	return scanUnifiedToolGraphJob(s.Reader().QueryRowContext(ctx, `SELECT `+unifiedToolGraphColumns+
		` FROM ops_records WHERE kind='tool_graph_job' AND subject_id=? AND ref_id=? ORDER BY updated_at DESC LIMIT 1`, scope, operation))
}

func (s *Store) ListToolGraphJobs(ctx context.Context, scope string) ([]ToolGraphJob, error) {
	return queryList(ctx, s.Reader(), scanUnifiedToolGraphJob, `SELECT `+unifiedToolGraphColumns+
		` FROM ops_records WHERE kind='tool_graph_job' AND (?1='' OR subject_id=?1) ORDER BY subject_id,ref_id`, scope)
}

const unresolvedUnifiedToolGraphBatches = `kind='tool_graph_job' AND subject_id='control'
	AND coalesce(json_extract(payload_json,'$.legacy_status'),status) IN ('running','stopping')
	AND json_type(payload_json,'$.payload.current_batch')='object'`

func (s *Store) ToolGraphCleanupPending(ctx context.Context, dataset string) (pending bool, err error) {
	err = s.Reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ops_records WHERE scope_id=? AND `+
		unresolvedUnifiedToolGraphBatches+`)`, dataset).Scan(&pending)
	return
}

func (s *Store) ToolGraphCleanupDatasets(ctx context.Context) ([]string, error) {
	return readStringGatewayRows(ctx, s.Reader(), `SELECT DISTINCT scope_id FROM ops_records WHERE `+unresolvedUnifiedToolGraphBatches)
}
