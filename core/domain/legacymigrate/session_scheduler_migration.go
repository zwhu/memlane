package legacymigrate

import (
	"context"
	"database/sql"
	"fmt"
)

const sessionSchedulerConversationColumns = `
 extract_queued_at TEXT NOT NULL DEFAULT '',
 extract_trigger_reason TEXT NOT NULL DEFAULT '' CHECK(extract_trigger_reason IN ('','debouncing','cooldown_24h','threshold_150','fallback_24h','session_end','manual','retry','legacy')),
 extract_slice_index INTEGER NOT NULL DEFAULT 0 CHECK(extract_slice_index>=0),
 extract_last_progress_at TEXT NOT NULL DEFAULT '',
`

const sessionSchedulerTrailingColumns = `extract_queued_at,extract_trigger_reason,extract_slice_index,extract_last_progress_at`

const captureConversationViewsV26 = `
DROP VIEW IF EXISTS capture_work_messages;
DROP VIEW IF EXISTS capture_messages;
CREATE VIEW IF NOT EXISTS capture_messages AS
 SELECT ` + captureConversationLeadingColumns + `,extract_phase,` + captureConversationTrailingColumns + `,` + sessionSchedulerTrailingColumns + ` FROM conversation WHERE record_kind='message';
CREATE VIEW IF NOT EXISTS capture_work_messages AS SELECT * FROM capture_messages WHERE ` + captureWorkAllowed + `;
`

var sessionSchedulerAlterColumns = []schemaColumn{
	{"extract_queued_at", `TEXT NOT NULL DEFAULT ''`},
	{"extract_trigger_reason", `TEXT NOT NULL DEFAULT '' CHECK(extract_trigger_reason IN ('','debouncing','cooldown_24h','threshold_150','fallback_24h','session_end','manual','retry','legacy'))`},
	{"extract_slice_index", `INTEGER NOT NULL DEFAULT 0 CHECK(extract_slice_index>=0)`},
	{"extract_last_progress_at", `TEXT NOT NULL DEFAULT ''`},
}

func migrateSessionSchedulerColumns(ctx context.Context, tx *sql.Tx) error {
	if err := addMissingColumns(ctx, tx, "conversation", sessionSchedulerAlterColumns...); err != nil {
		return err
	}
	if err := execSQL(ctx, tx, captureConversationViewsV26); err != nil {
		return fmt.Errorf("rebuild capture views v26: %w", err)
	}

	return execSQL(ctx, tx, `
		UPDATE conversation
		SET extract_queued_at = COALESCE(NULLIF(extract_ready_at,''), NULLIF(extract_first_queued_at,''), created_at),
		    extract_trigger_reason = CASE WHEN extract_trigger_reason='' THEN 'legacy' ELSE extract_trigger_reason END
		WHERE record_kind='message'
		  AND extract_target IN ('session','session_end')
		  AND extract_work_phase='queued'
		  AND extract_queued_at='';
		UPDATE conversation
		SET extract_trigger_reason = 'debouncing'
		WHERE record_kind='message'
		  AND extract_work_phase='debouncing'
		  AND extract_trigger_reason='';
	`)
}
