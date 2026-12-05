package domain

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
)

// CommitSessionMemory serializes receipt lookup, source authorization, and
// publication with the background worker's extraction lease.
func (s *UnifiedStore) CommitSessionMemory(ctx context.Context, project Project, agent Agent, session, key, hash string, sourceIDs []string,
	contentAllowed func() bool, sourceAllowed func(payload string) bool,
	publish func(*sql.Tx, []string) (string, error)) (status, document string, replay bool, err error) {
	if session == "" || key == "" || len(sourceIDs) == 0 || len(sourceIDs) > 100 {
		return "", "", false, ErrInvalidArgument
	}
	err = s.WriteTx(ctx, func(tx *sql.Tx) error {
		principal := agent.PrincipalID
		if principal == "" {
			principal = agent.ID
		}
		var current string
		if err := tx.QueryRowContext(ctx, "SELECT coalesce(nullif(principal_id,''),id) FROM agents WHERE id=? AND archived=0 AND retired_at=''", agent.ID).Scan(&current); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrForbidden
			}
			return err
		}
		if principal != current {
			return ErrForbidden
		}
		ref := "in_session:" + key
		var previousHash, previousPrincipal string
		err := tx.QueryRowContext(ctx, `SELECT status,json_extract(payload_json,'$.document_id'),
			json_extract(payload_json,'$.hash'),json_extract(payload_json,'$.principal')
			FROM ops_records WHERE kind='extract_attempt' AND scope_id=? AND subject_id=? AND ref_id=?`,
			project.DatasetID, agent.ID, ref).Scan(&status, &document, &previousHash, &previousPrincipal)
		if err == nil {
			if previousPrincipal != principal {
				return ErrForbidden
			}
			if previousHash != hash {
				return ErrConflict
			}
			replay = true
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		acl, _, err := unifiedGatewayAccess(ctx, tx, project.ID, project.DatasetID, agent.ID)
		if err != nil {
			return err
		}
		if acl.Access != AccessMaintain || !contentAllowed() {
			return ErrForbidden
		}
		rows := make([]int64, 0, len(sourceIDs))
		entries := make([]string, 0, len(sourceIDs))
		seen := make(map[int64]bool, len(sourceIDs))
		processed := false
		for _, id := range sourceIDs {
			var row int64
			var phase, payload, entry string
			var automatic, unknown bool
			err := tx.QueryRowContext(ctx, `SELECT row_id,entry_id,extract_phase,payload_json,NOT (`+unifiedWorkKnown+`),
				(coalesce(json_extract(meta_json,'$.automatic'),0)=1 OR
				 (coalesce(json_extract(meta_json,'$.policy_version'),'')<>'' AND coalesce(json_extract(meta_json,'$.manual_requested_at'),'')=''))
				FROM messages WHERE dataset_id=? AND project_id=? AND session_id=? AND agent_id=? AND user_id=?
				AND kind='capture_qa' AND archive_state='available' AND auxiliary_kind='' AND capture_phase='saved'
				AND delivery_purpose IN ('qa','in_session_pending') AND entry_id<>'' AND entry_id=?`,
				project.DatasetID, project.ID, session, agent.ID, principal, id).Scan(&row, &entry, &phase, &payload, &unknown, &automatic)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrForbidden
			}
			if err != nil {
				return err
			}
			if automatic && !acl.CanAutoProcess || !sourceAllowed(payload) {
				return ErrForbidden
			}
			if unknown || seen[row] {
				return ErrConflict
			}
			seen[row] = true
			switch phase {
			case "succeeded", "reviewed_empty":
				processed = true
			case "in_session_waiting", "in_session_failed":
				rows = append(rows, row)
				entries = append(entries, entry)
			default:
				return ErrConflict
			}
		}
		stamp, receipt := NowUTCMicro(), rand.Text()
		status = "committed"
		if processed {
			if len(rows) != 0 {
				return ErrConflict
			}
			status = "succeeded"
		} else {
			for _, row := range rows {
				if err := affectedOne(tx.ExecContext(ctx, `UPDATE messages SET extract_phase='in_session_committed',updated_at=?,
					meta_json=json_set(meta_json,'$.in_session_receipt_id',?)
					WHERE row_id=? AND extract_phase IN ('in_session_waiting','in_session_failed') AND `+unifiedWorkKnown, stamp, receipt, row)); err != nil {
					return err
				}
			}
			document, err = publish(tx, entries)
			if err != nil {
				return err
			}
		}
		return execSQL(ctx, tx, `INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,payload_json,created_at,updated_at)
			VALUES(?,'extract_attempt',?,?,?,?,json_object('principal',?,'hash',?,'document_id',?),?,?)`,
			receipt, project.DatasetID, agent.ID, ref, status, principal, hash, document, stamp, stamp)
	})
	return
}
