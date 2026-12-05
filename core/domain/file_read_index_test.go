package domain

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

func TestMigrateFileReadIndexPreservesFourTableTriggersAndEntryIndex(t *testing.T) {
	ctx := context.Background()

	// 1. Fresh empty store reaches the current version with 4 business tables, triggers, views, and indexes.
	freshPath := filepath.Join(t.TempDir(), "fresh.sqlite3")
	fresh, err := OpenStore(freshPath)
	if err != nil {
		t.Fatalf("OpenStore fresh: %v", err)
	}
	defer fresh.Close()

	ver, err := fresh.SchemaVersion()
	if err != nil || ver != SchemaVersion {
		t.Fatalf("fresh schema version = %d, err = %v; want %d", ver, err, SchemaVersion)
	}
	var tableCount int
	if err := fresh.DB().QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE type='table' AND name NOT GLOB 'sqlite_*'`).Scan(&tableCount); err != nil {
		t.Fatalf("count business tables: %v", err)
	}
	if tableCount != 4 {
		t.Fatalf("business table count = %d, want 4", tableCount)
	}

	// Verify EXPLAIN QUERY PLAN uses idx_capture_messages_entry_id.
	rows, err := fresh.DB().QueryContext(ctx, `EXPLAIN QUERY PLAN SELECT message_row_id FROM conversation WHERE record_kind='message' AND entry_id='entry-abc' AND entry_id<>''`)
	if err != nil {
		t.Fatalf("explain query plan: %v", err)
	}
	var planLines []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			_ = rows.Close()
			t.Fatalf("scan plan: %v", err)
		}
		planLines = append(planLines, detail)
	}
	_ = rows.Close()
	if !strings.Contains(strings.Join(planLines, "\n"), "idx_capture_messages_entry_id") {
		t.Fatalf("expected idx_capture_messages_entry_id in query plan, got:\n%s", strings.Join(planLines, "\n"))
	}

	// 2. Simulate a v26 published store upgrading to the current version.
	upgradePath := filepath.Join(t.TempDir(), "v26.sqlite3")
	s26, err := OpenStore(upgradePath)
	if err != nil {
		t.Fatalf("OpenStore seed: %v", err)
	}
	if err := s26.UpsertProject(ctx, Project{
		ID:        "proj-u",
		Name:      "UpgradeProj",
		DatasetID: "11111111-2222-3333-4444-555555555555",
		Aliases:   []string{"/tmp/proj-u"},
	}); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	// Downgrade user_version & schema_meta to 26 and drop v27-only objects to simulate a real v26 store.
	if err := s26.WithTx(ctx, func(tx *sql.Tx) error {
		if err := execSQL(ctx, tx, `
			DROP VIEW IF EXISTS file_read_index;
			DROP INDEX IF EXISTS idx_file_read_identity;
			DROP INDEX IF EXISTS idx_file_read_by_path;
			DROP INDEX IF EXISTS idx_file_read_by_session;
			DROP INDEX IF EXISTS idx_file_read_by_message;
			DROP INDEX IF EXISTS idx_capture_messages_entry_id;
		`); err != nil {
			return err
		}
		return publishStoreVersion(ctx, tx, 26, NowUTCNS())
	}); err != nil {
		t.Fatalf("downgrade to v26: %v", err)
	}
	if err := s26.Close(); err != nil {
		t.Fatalf("close v26 seed: %v", err)
	}

	upgraded, err := OpenStore(upgradePath)
	if err != nil {
		t.Fatalf("OpenStore upgrade from v26: %v", err)
	}
	defer upgraded.Close()

	ver, err = upgraded.SchemaVersion()
	if err != nil || ver != SchemaVersion {
		t.Fatalf("upgraded version = %d, err = %v; want %d", ver, err, SchemaVersion)
	}

	// A read trace still contributes to its archive summary after migration.
	res, err := upgraded.ReserveAndEnqueueCapture(ctx, EnqueueCaptureInput{
		Receipt: CaptureReceipt{
			CaptureKey:    "ck-1",
			UserID:        "u1",
			DatasetID:     "11111111-2222-3333-4444-555555555555",
			SessionID:     "sess-1",
			MessageID:     "msg-1",
			PayloadSHA256: "sha-1",
			EntryType:     "capture_trace",
			Status:        "pending",
		},
		Inbox: CaptureInboxItem{
			ProjectID:   "proj-u",
			DatasetID:   "11111111-2222-3333-4444-555555555555",
			AgentID:     "agent-1",
			SessionID:   "sess-1",
			MessageID:   "msg-1",
			CaptureKey:  "ck-1",
			Kind:        "capture_trace",
			PayloadJSON: `{"tool_name":"read_file","status":"success"}`,
		},
		Archive: &CaptureArchiveInput{
			EventAt:         "2026-12-03T10:00:00Z",
			DeliveryPurpose: "archive_only",
		},
	})
	if err != nil {
		t.Fatalf("ReserveAndEnqueueCapture: %v", err)
	}
	if res.ArchiveID == "" {
		t.Fatalf("expected non-empty ArchiveID")
	}

	var toolCalls, archiveMsgCount int
	if err := upgraded.DB().QueryRowContext(ctx, `SELECT tool_calls, archive_message_count FROM conversation WHERE record_kind='archive_session' AND session_id='sess-1'`).Scan(&toolCalls, &archiveMsgCount); err != nil {
		t.Fatalf("query archive_session: %v", err)
	}
	if toolCalls != 1 || archiveMsgCount != 1 {
		t.Fatalf("archive_session counts = (tool_calls=%d, total=%d), want (1, 1)", toolCalls, archiveMsgCount)
	}
	var derivedRows int
	if err := upgraded.DB().QueryRowContext(ctx, `SELECT count(*) FROM conversation WHERE record_kind='file_read'`).Scan(&derivedRows); err != nil || derivedRows != 0 {
		t.Fatalf("read trace created %d derived rows, err = %v", derivedRows, err)
	}
}
