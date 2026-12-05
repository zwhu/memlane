package domain

import (
	"context"
	"database/sql"
	"fmt"
)

// migrateRetireFileReads removes the derived index in the store upgrade
// transaction. Its historical columns and checks stay in conversation.
func migrateRetireFileReads(ctx context.Context, tx *sql.Tx) error {
	if err := execSQL(ctx, tx, `
		DROP VIEW IF EXISTS file_read_index;
		DELETE FROM conversation WHERE record_kind = 'file_read';
		DROP INDEX IF EXISTS idx_file_read_identity;
		DROP INDEX IF EXISTS idx_file_read_by_path;
		DROP INDEX IF EXISTS idx_file_read_by_session;
		DROP INDEX IF EXISTS idx_file_read_by_message;
	`); err != nil {
		return fmt.Errorf("retire file reads: %w", err)
	}
	return nil
}
