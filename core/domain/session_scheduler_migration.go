package domain

import (
	"context"
	"database/sql"
	"fmt"
)

// sessionSchedulerConversationColumns defines the four v26 scheduler diagnostic
// columns appended to conversation. Exported within package domain so future
// table-rebuild migrations (e.g. v27) can reuse the exact column definitions
// without mutating historical v17/v24 constants.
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

var sessionSchedulerAlterColumns = []struct {
	name string
	ddl  string
}{
	{
		name: "extract_queued_at",
		ddl:  `ALTER TABLE conversation ADD COLUMN extract_queued_at TEXT NOT NULL DEFAULT ''`,
	},
	{
		name: "extract_trigger_reason",
		ddl:  `ALTER TABLE conversation ADD COLUMN extract_trigger_reason TEXT NOT NULL DEFAULT '' CHECK(extract_trigger_reason IN ('','debouncing','cooldown_24h','threshold_150','fallback_24h','session_end','manual','retry','legacy'))`,
	},
	{
		name: "extract_slice_index",
		ddl:  `ALTER TABLE conversation ADD COLUMN extract_slice_index INTEGER NOT NULL DEFAULT 0 CHECK(extract_slice_index>=0)`,
	},
	{
		name: "extract_last_progress_at",
		ddl:  `ALTER TABLE conversation ADD COLUMN extract_last_progress_at TEXT NOT NULL DEFAULT ''`,
	},
}

func migrateSessionSchedulerColumns(ctx context.Context, tx *sql.Tx) error {
	existing := make(map[string]bool)
	rows, err := tx.QueryContext(ctx, `PRAGMA table_info(conversation)`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			_ = rows.Close()
			return err
		}
		existing[name] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	for _, col := range sessionSchedulerAlterColumns {
		if existing[col.name] {
			continue
		}
		if err := execSQL(ctx, tx, col.ddl); err != nil {
			return fmt.Errorf("add conversation.%s: %w", col.name, err)
		}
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
