package domain

import (
	"context"
	"database/sql"
)

// normalizeRetiredPushMessages upgrades rows written by the retired push path
// within v30. Keep existing receipts and leases for recovery and recall.
func normalizeRetiredPushMessages(ctx context.Context, tx *sql.Tx) error {
	return execSQL(ctx, tx, `UPDATE messages SET delivery_purpose='qa',
		extract_phase=CASE extract_phase
			WHEN 'in_session_committed' THEN 'succeeded'
			WHEN 'in_session_waiting' THEN CASE WHEN archive_state='deleted' THEN 'not_required' ELSE 'queued' END
			WHEN 'in_session_failed' THEN CASE WHEN archive_state='deleted' THEN 'not_required' ELSE 'queued' END
			ELSE extract_phase END,
		extract_ready_at=CASE WHEN extract_phase IN ('awaiting_capture','in_session_waiting','in_session_failed')
			THEN '' ELSE extract_ready_at END
		WHERE delivery_purpose='in_session_pending'`)
}
