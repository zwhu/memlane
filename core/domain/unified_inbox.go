package domain

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
)

const unifiedInboxActiveProject = `EXISTS(SELECT 1 FROM projects p WHERE p.dataset_id=messages.dataset_id
	AND p.id=messages.project_id AND p.kind='project' AND p.status='active')`

func (s *Store) ClaimNextInboxItem(ctx context.Context) (CaptureInboxItem, error) {
	return s.ClaimNextInboxItemExcludingDatasets(ctx, nil)
}

func (s *Store) ClaimNextInboxItemExcludingDatasets(ctx context.Context, excluded []string) (CaptureInboxItem, error) {
	return s.claimUnifiedInbox(ctx, excluded, false, false, false)
}

func (s *Store) ClaimNextFastInboxItemExcludingDatasets(ctx context.Context, excluded []string, allowDeferredQA bool) (CaptureInboxItem, error) {
	return s.claimUnifiedInbox(ctx, excluded, false, true, allowDeferredQA)
}

func (s *Store) ClaimNextFastInboxItemInDatasets(ctx context.Context, included []string, allowDeferredQA bool) (CaptureInboxItem, error) {
	return s.claimUnifiedInbox(ctx, included, true, true, allowDeferredQA)
}

func (s *Store) claimUnifiedInbox(ctx context.Context, datasets []string, include, fast, allowDeferredQA bool) (p CaptureInboxItem, err error) {
	ids, err := json.Marshal(datasets)
	if err != nil {
		return p, err
	}
	err = s.WriteTx(ctx, func(tx *sql.Tx) error {
		now := NowUTCMicro()
		p, err = scanUnifiedInboxItem(tx.QueryRowContext(ctx, `UPDATE messages SET capture_phase='claimed',updated_at=?,
			meta_json=json_set(meta_json,'$.capture_attempts',coalesce(json_extract(meta_json,'$.capture_attempts'),0)+1)
			WHERE row_id=(SELECT row_id FROM messages WHERE task_id IS NOT NULL AND capture_phase='pending'
			AND archive_state<>'deleted' AND extract_result_unknown=0 AND `+unifiedInboxActiveProject+`
			AND ?=EXISTS(SELECT 1 FROM json_each(?) WHERE memlane_catalog_identity(value)=memlane_catalog_identity(messages.dataset_id))
			AND (NOT ? OR kind='capture_trace' OR (? AND kind='capture_qa' AND
				coalesce(json_extract(payload_json,'$.extract_mode'),'') IN ('deferred','session')))
			ORDER BY event_at,row_id LIMIT 1) RETURNING `+unifiedInboxCols, now, include, string(ids), fast, allowDeferredQA))
		return err
	})
	return
}

func (s *Store) ClaimPendingSessionQAItems(ctx context.Context, head CaptureInboxItem, limit int) (out []CaptureInboxItem, err error) {
	if limit <= 0 {
		return nil, nil
	}
	err = s.WriteTx(ctx, func(tx *sql.Tx) error {
		now := NowUTCMicro()
		out, err = queryList(ctx, tx, scanUnifiedInboxItem, `UPDATE messages SET capture_phase='claimed',updated_at=?,
			meta_json=json_set(meta_json,'$.capture_attempts',coalesce(json_extract(meta_json,'$.capture_attempts'),0)+1)
			WHERE row_id IN (SELECT row_id FROM messages WHERE task_id IS NOT NULL AND project_id=? AND dataset_id=? AND session_id=?
			AND agent_id=? AND kind='capture_qa' AND capture_phase='pending' AND archive_state<>'deleted' AND extract_result_unknown=0
			AND `+unifiedInboxActiveProject+` ORDER BY event_at,row_id LIMIT ?) RETURNING `+unifiedInboxCols,
			now, head.ProjectID, head.DatasetID, head.SessionID, head.AgentID, limit)
		return err
	})
	return
}

func (s *Store) RequeueInboxItem(ctx context.Context, id string) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := requeueUnifiedInbox(ctx, tx, id, nil, false)
		return err
	})
}

func (s *Store) RequeueInboxItemAttemptWithStatus(ctx context.Context, item CaptureInboxItem) (status string, err error) {
	err = s.WriteTx(ctx, func(tx *sql.Tx) error {
		status, err = requeueUnifiedInbox(ctx, tx, item.ID, &item.Attempts, false)
		return err
	})
	return
}

func (s *Store) DeferToolGraphBlockedInboxItem(ctx context.Context, id string) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := requeueUnifiedInbox(ctx, tx, id, nil, true)
		return err
	})
}

func requeueUnifiedInbox(ctx context.Context, tx *sql.Tx, id string, attempt *int, restore bool) (status string, err error) {
	err = tx.QueryRowContext(ctx, `UPDATE messages SET updated_at=?,
		capture_phase=CASE WHEN NOT `+unifiedInboxActiveProject+` THEN 'cancelled_project_removed' ELSE 'pending' END,
		meta_json=json_set(meta_json,'$.capture_attempts',max(coalesce(json_extract(meta_json,'$.capture_attempts'),0)-?,0))
		WHERE task_id=? AND capture_phase='claimed' AND extract_result_unknown=0 AND archive_state<>'deleted'
		AND (? IS NULL OR coalesce(json_extract(meta_json,'$.capture_attempts'),0)=?) RETURNING capture_phase`,
		NowUTCMicro(), restore, id, attempt, attempt).Scan(&status)
	return status, rowError(err)
}

func (s *Store) RetryInboxItem(ctx context.Context, id string) (out CaptureInboxItem, err error) {
	err = s.WriteTx(ctx, func(tx *sql.Tx) error {
		out, err = scanUnifiedInboxItem(tx.QueryRowContext(ctx, `UPDATE messages SET
			capture_phase=CASE WHEN capture_phase='failed' THEN 'pending' ELSE capture_phase END,
			extract_phase=CASE WHEN extract_phase='failed_permanent' THEN 'queued' ELSE extract_phase END,
			extract_ready_at='',updated_at=?,meta_json=json_remove(meta_json,'$.extract_error','$.extract_error_at')
			WHERE task_id=? AND (`+unifiedInboxStatus+`)='failed' AND extract_result_unknown=0 AND archive_state<>'deleted'
			AND `+unifiedInboxActiveProject+` RETURNING `+unifiedInboxCols, NowUTCMicro(), id))
		return err
	})
	return
}

func (s *Store) MarkInboxSucceeded(ctx context.Context, id string) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error { return settleUnifiedInbox(ctx, tx, id, "succeeded", "") })
}

func (s *Store) MarkInboxFailed(ctx context.Context, id, lastError string) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error { return settleUnifiedInbox(ctx, tx, id, "failed", lastError) })
}

func settleUnifiedInbox(ctx context.Context, tx *sql.Tx, id, status, lastError string) error {
	capture, extract := "saved", "succeeded"
	errorAt := ""
	stamp := NowUTCMicro()
	if status == "failed" {
		capture, extract, errorAt = "failed", "failed_permanent", stamp
	}
	return affectedOne(tx.ExecContext(ctx, `UPDATE messages SET updated_at=?,
		capture_phase=CASE WHEN NOT `+unifiedInboxActiveProject+` THEN 'cancelled_project_removed'
			WHEN capture_phase='saved' THEN 'saved' ELSE ? END,
		extract_phase=CASE WHEN NOT `+unifiedInboxActiveProject+` THEN 'cancelled_project_removed'
			WHEN extract_phase IN ('not_required','awaiting_capture','claimed','dispatched','engine_waiting','engine_started') THEN ?
			ELSE extract_phase END,
		meta_json=json_set(meta_json,'$.extract_error',?,'$.extract_error_at',?)
		WHERE task_id=? AND archive_state<>'deleted' AND extract_result_unknown=0
		AND (capture_phase IN ('claimed','saved') OR extract_phase IN ('claimed','dispatched','engine_waiting','engine_started'))`,
		stamp, capture, extract, lastError, errorAt, id))
}

func (s *Store) CompleteInboxAfterCatalogAttempt(ctx context.Context, id, dataset, project, status, lastError string, attempt CatalogPublishAttempt) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := finishUnifiedCatalogPublish(ctx, tx, dataset, project, status, lastError, attempt); err != nil {
			return err
		}
		return settleUnifiedInbox(ctx, tx, id, "succeeded", "")
	})
}

func (s *Store) CaptureDocumentID(ctx context.Context, id string) (doc string, err error) {
	err = s.Reader().QueryRowContext(ctx, `SELECT coalesce(json_extract(meta_json,'$.document_id'),'') FROM messages WHERE task_id=?`, id).Scan(&doc)
	return doc, rowError(err)
}

func (s *Store) ConfirmCaptureStored(ctx context.Context, item CaptureInboxItem, entry, doc string) error {
	return s.confirmUnifiedCapture(ctx, item, entry, doc, false)
}

func (s *Store) ConfirmCaptureAndHandoff(ctx context.Context, item CaptureInboxItem, entry, doc string) error {
	return s.confirmUnifiedCapture(ctx, item, entry, doc, true)
}

func (s *Store) confirmUnifiedCapture(ctx context.Context, item CaptureInboxItem, entry, doc string, handoff bool) error {
	if err := requireIDs(item.ID, entry); err != nil {
		return err
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		return affectedOne(tx.ExecContext(ctx, `UPDATE messages SET capture_phase='saved',entry_id=?,updated_at=?,
			extract_phase=CASE WHEN ? AND extract_phase='awaiting_capture' THEN 'queued' ELSE extract_phase END,
			meta_json=json_set(meta_json,'$.document_id',?)
			WHERE task_id=? AND project_id=? AND dataset_id=? AND agent_id=? AND capture_phase='claimed'
			AND coalesce(json_extract(meta_json,'$.capture_attempts'),0)=? AND archive_state<>'deleted'
			AND (entry_id='' OR entry_id=?) AND `+unifiedInboxActiveProject,
			entry, NowUTCMicro(), handoff, doc, item.ID, item.ProjectID, item.DatasetID, item.AgentID, item.Attempts, entry))
	})
}

func (s *Store) MarkArchiveDeliveryUnconfirmed(ctx context.Context, item CaptureInboxItem) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		now := NowUTCMicro()
		return affectedOne(tx.ExecContext(ctx, `UPDATE messages SET capture_phase='historical_unknown',updated_at=?,
			meta_json=json_set(meta_json,'$.extract_error','capture_delivery_result_unknown','$.extract_error_at',?)
			WHERE task_id=? AND capture_phase='claimed' AND archive_state='available' AND
			coalesce(json_extract(meta_json,'$.capture_attempts'),0)=?`, now, now, item.ID, item.Attempts))
	})
}

func (s *Store) AbortInlineCaptureAttempt(ctx context.Context, item CaptureInboxItem) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE task_id=? AND capture_key=? AND capture_phase='claimed'
			AND entry_id='' AND coalesce(json_extract(meta_json,'$.capture_attempts'),0)=?`, item.ID, item.CaptureKey, item.Attempts)
		if err := affectedOne(res, err); err != nil {
			return err
		}
		return RecomputeSessionSummaryTx(ctx, tx, item.DatasetID, item.SessionID)
	})
}

func (s *Store) RememberTaskDeleted(ctx context.Context, item CaptureInboxItem) (deleted bool, err error) {
	err = s.Reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages WHERE capture_key=? AND project_id=? AND archive_state='deleted'
		AND ((task_id=? AND agent_id=?) OR EXISTS(SELECT 1 FROM json_each(meta_json,'$.task_aliases')
			WHERE json_extract(value,'$.id')=? AND json_extract(value,'$.agent_id')=?)))`,
		item.CaptureKey, item.ProjectID, item.ID, item.AgentID, item.ID, item.AgentID).Scan(&deleted)
	return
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

func (s *Store) SubmitRememberCapture(ctx context.Context, in EnqueueCaptureInput, legacyDigests []string, claimInline bool) (EnqueueCaptureResult, error) {
	var envelope map[string]json.RawMessage
	if json.Unmarshal([]byte(in.Inbox.PayloadJSON), &envelope) != nil || envelope == nil {
		return EnqueueCaptureResult{}, ErrInvalidArgument
	}
	if in.Inbox.Kind == "capture_qa" || in.Inbox.Kind == "capture_trace" {
		archive, ok := validateRememberContent(in.Inbox.Kind, envelope["content"])
		if !ok {
			return EnqueueCaptureResult{}, ErrInvalidArgument
		}
		in.Archive = &archive
		envelope["capture_origin"] = json.RawMessage(`"` + RememberCaptureOrigin + `"`)
		payload, err := json.Marshal(envelope)
		if err != nil {
			return EnqueueCaptureResult{}, err
		}
		in.Inbox.PayloadJSON = string(payload)
	}
	in.PreviousTraceDigests = append(in.PreviousTraceDigests, legacyDigests...)
	return s.reserveAndEnqueueUnifiedCapture(ctx, in, claimInline)
}

func (s *Store) RecoverStaleProcessingBefore(ctx context.Context, cutoff string) (inbox, extract int, err error) {
	err = s.WriteTx(ctx, func(tx *sql.Tx) error {
		stamp := NowUTCMicro()
		res, err := tx.ExecContext(ctx, `UPDATE messages SET capture_phase=CASE WHEN `+unifiedInboxActiveProject+
			` THEN 'historical_unknown' ELSE 'cancelled_project_removed' END,updated_at=?
			WHERE capture_phase='claimed' AND (?='' OR updated_at<=?)`, stamp, cutoff, cutoff)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		inbox = int(n)
		res, err = tx.ExecContext(ctx, `UPDATE messages SET
			extract_phase=CASE WHEN NOT `+unifiedInboxActiveProject+` THEN 'cancelled_project_removed'
				WHEN extract_phase='claimed' AND coalesce(json_extract(meta_json,'$.extract_request_started_at'),'')='' THEN 'queued'
				ELSE extract_phase END,
			extract_result_unknown=(extract_phase<>'claimed' OR coalesce(json_extract(meta_json,'$.extract_request_started_at'),'')<>''),
			updated_at=? WHERE extract_phase IN ('claimed','dispatched','engine_waiting','engine_started') AND extract_result_unknown=0
			AND (?='' OR coalesce(json_extract(meta_json,'$.extract_phase_at'),updated_at)<=?)`, stamp, cutoff, cutoff)
		if err != nil {
			return err
		}
		n, err = res.RowsAffected()
		extract = int(n)
		return err
	})
	return
}

func (s *Store) PruneSucceededInboxPayloads(ctx context.Context, olderThan string) (count int64, err error) {
	err = s.WriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE messages SET payload_json='{}' WHERE archive_state='' AND capture_phase='saved'
			AND extract_phase IN ('not_required','succeeded','reviewed_empty') AND extract_result_unknown=0
			AND payload_json<>'{}' AND (?='' OR updated_at<?)`, strings.TrimSpace(olderThan), strings.TrimSpace(olderThan))
		if err != nil {
			return err
		}
		count, err = res.RowsAffected()
		return err
	})
	return
}

func (s *Store) RecoverStaleProcessing(ctx context.Context) (int, int, error) {
	return s.RecoverStaleProcessingBefore(ctx, "")
}
