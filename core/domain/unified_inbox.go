package domain

import (
	"context"
	"database/sql"
)

const unifiedInboxActiveProject = `EXISTS(SELECT 1 FROM projects p WHERE p.dataset_id=messages.dataset_id
	AND p.id=messages.project_id AND p.kind='project' AND p.status='active')`

func (s *Store) ClaimNextInboxItem(ctx context.Context) (CaptureInboxItem, error) {
	return s.ClaimNextInboxItemExcludingDatasets(ctx, nil)
}

func (s *Store) ClaimNextInboxItemExcludingDatasets(ctx context.Context, excluded []string) (CaptureInboxItem, error) {
	ids := stringListJSON(excluded)
	return writeValue(ctx, s, func(tx *sql.Tx) (CaptureInboxItem, error) {
		now := NowUTCMicro()
		return queryRow(ctx, tx, scanUnifiedInboxItem, `UPDATE messages SET capture_phase='claimed',updated_at=?,
			meta_json=json_set(meta_json,'$.capture_attempts',coalesce(json_extract(meta_json,'$.capture_attempts'),0)+1)
			WHERE row_id=(SELECT row_id FROM messages WHERE task_id IS NOT NULL AND capture_phase='pending'
			AND archive_state<>'deleted' AND extract_result_unknown=0 AND `+unifiedInboxActiveProject+`
			AND NOT `+messageInDatasets+`
			ORDER BY event_at,row_id LIMIT 1) RETURNING `+unifiedInboxCols, now, ids)
	})
}

func (s *Store) RetryInboxItem(ctx context.Context, id string) (CaptureInboxItem, error) {
	return writeValue(ctx, s, func(tx *sql.Tx) (CaptureInboxItem, error) {
		return queryRow(ctx, tx, scanUnifiedInboxItem, `UPDATE messages SET
			capture_phase=CASE WHEN capture_phase='failed' THEN 'pending' ELSE capture_phase END,
			extract_phase=CASE WHEN extract_phase IN ('failed_permanent','evidence_rejected') THEN 'queued' ELSE extract_phase END,
			extract_ready_at='',updated_at=?,meta_json=json_remove(meta_json,'$.extract_error_code','$.extract_error','$.extract_error_at','$.extract_attempts')
			WHERE task_id=? AND (`+unifiedInboxStatus+`)='failed' AND extract_result_unknown=0 AND archive_state<>'deleted'
			AND `+unifiedInboxActiveProject+` RETURNING `+unifiedInboxCols, NowUTCMicro(), id)
	})
}

func (s *Store) GetCaptureTaskDetail(ctx context.Context, id string) (p CaptureTaskDetail, err error) {
	err = transact(ctx, s.Reader(), &sql.TxOptions{ReadOnly: true}, func(tx *sql.Tx) error {
		p.Item, err = scanUnifiedInboxItem(tx.QueryRowContext(ctx, `SELECT `+unifiedInboxCols+` FROM messages WHERE task_id=?`, id))
		if err != nil {
			return err
		}
		if p.Item.CaptureKey != "" {
			p.Receipt, err = getUnifiedCaptureReceipt(ctx, tx, p.Item.CaptureKey)
			if err != nil {
				return err
			}
			p.HasReceipt = true
		}
		return tx.QueryRowContext(ctx, `SELECT coalesce(json_extract(meta_json,'$.document_id'),''),archive_state,extract_phase,
			coalesce(json_extract(meta_json,'$.extract_engine_result_at'),''),extract_result_unknown FROM messages WHERE task_id=?`, id).
			Scan(&p.DocumentID, &p.ArchiveState, &p.ExtractWorkPhase, &p.ExtractEngineResultAt, &p.ExtractResultUnknown)
	})
	return
}

func (s *Store) RecoverStaleProcessingBefore(ctx context.Context, cutoff string) (inbox, extract int, err error) {
	err = s.WriteTx(ctx, func(tx *sql.Tx) error {
		stamp := NowUTCMicro()
		n, err := execAffected(ctx, tx, `UPDATE messages SET capture_phase=CASE WHEN `+unifiedInboxActiveProject+
			` THEN 'historical_unknown' ELSE 'cancelled_project_removed' END,updated_at=?
			WHERE capture_phase='claimed' AND (?='' OR updated_at<=?)`, stamp, cutoff, cutoff)
		if err != nil {
			return err
		}
		inbox = int(n)
		n, err = execAffected(ctx, tx, `UPDATE messages SET
			extract_phase=CASE WHEN NOT `+unifiedInboxActiveProject+` THEN 'cancelled_project_removed'
				WHEN extract_phase='claimed' AND coalesce(json_extract(meta_json,'$.extract_request_started_at'),'')='' THEN 'queued'
				ELSE extract_phase END,
			extract_result_unknown=(extract_phase<>'claimed' OR coalesce(json_extract(meta_json,'$.extract_request_started_at'),'')<>''),
			updated_at=? WHERE extract_phase IN ('claimed','dispatched','engine_waiting','engine_started') AND extract_result_unknown=0
			AND (?='' OR `+extractionReminderTime+`<=?)`, stamp, cutoff, cutoff)
		extract = int(n)
		return err
	})
	return
}
