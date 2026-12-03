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

	// 1. Fresh empty store reaches v27 with 4 business tables, triggers, views, and indexes.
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

	// 2. Simulate a v26 published store upgrading to v27.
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
		t.Fatalf("OpenStore upgrade v26->v27: %v", err)
	}
	defer upgraded.Close()

	ver, err = upgraded.SchemaVersion()
	if err != nil || ver != 27 {
		t.Fatalf("upgraded version = %d, err = %v; want 27", ver, err)
	}

	// Inserting a capture_trace with FileReads must not collide with archive_session negative IDs
	// and must not corrupt archive_session counts.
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
			FileReads: []CaptureFileReadInput{
				{RelPath: "core/gateway/hooks.go", ToolName: "read_file"},
				{RelPath: "core/domain/store.go", ToolName: "read_file"},
			},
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
}

func TestFileReadIndexBidirectionalDedupeAndUUIDParity(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(filepath.Join(t.TempDir(), "bidir.sqlite3"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	dsHyphen := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	dsNoHyphen := "aaaaaaaabbbbccccddddeeeeeeeeeeee"
	if err := store.UpsertProject(ctx, Project{
		ID:        "proj-1",
		Name:      "Proj1",
		DatasetID: dsHyphen,
		Aliases:   []string{"/tmp/proj-1"},
	}); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	enqueue := func(key, sess, msg, eventAt string, reads []CaptureFileReadInput) {
		t.Helper()
		_, err := store.ReserveAndEnqueueCapture(ctx, EnqueueCaptureInput{
			Receipt: CaptureReceipt{
				CaptureKey:    key,
				UserID:        "u1",
				DatasetID:     dsHyphen,
				SessionID:     sess,
				MessageID:     msg,
				PayloadSHA256: "sha-" + key,
				EntryType:     "capture_trace",
				Status:        "pending",
			},
			Inbox: CaptureInboxItem{
				ProjectID:   "proj-1",
				DatasetID:   dsHyphen,
				AgentID:     "agent-codex",
				SessionID:   sess,
				MessageID:   msg,
				CaptureKey:  key,
				Kind:        "capture_trace",
				PayloadJSON: `{"tool_name":"read_file","status":"success"}`,
			},
			Archive: &CaptureArchiveInput{
				EventAt:         eventAt,
				DeliveryPurpose: "archive_only",
				FileReads:       reads,
			},
		})
		if err != nil {
			t.Fatalf("enqueue %s: %v", key, err)
		}
	}

	// Session 1 reads two files (with duplicate in same trace to test dedupe).
	enqueue("k1", "sess-1", "m1", "2026-12-03T10:00:00Z", []CaptureFileReadInput{
		{RelPath: "core/gateway/hooks.go", ToolName: "read_file"},
		{RelPath: "core/gateway/hooks.go", ToolName: "read_file"},
		{RelPath: "core/domain/store.go", ToolName: "read_file"},
	})
	// Session 2 reads hooks.go later.
	enqueue("k2", "sess-2", "m2", "2026-12-03T11:00:00Z", []CaptureFileReadInput{
		{RelPath: "core/gateway/hooks.go", ToolName: "view_file"},
	})

	// Query by path using hyphenless UUID.
	sessions, err := store.QueryFileReadSessionsByPath(ctx, dsNoHyphen, "core/gateway/hooks.go", "", 20)
	if err != nil {
		t.Fatalf("QueryFileReadSessionsByPath: %v", err)
	}
	if len(sessions) != 2 {
		t.Fatalf("sessions len = %d, want 2", len(sessions))
	}
	if sessions[0].SessionID != "sess-2" || sessions[1].SessionID != "sess-1" {
		t.Fatalf("unexpected session order: %+v", sessions)
	}

	// Prefix query.
	prefixSessions, err := store.QueryFileReadSessionsByPath(ctx, dsHyphen, "core/domain/", "", 20)
	if err != nil {
		t.Fatalf("QueryFileReadSessionsByPath prefix: %v", err)
	}
	if len(prefixSessions) != 1 || prefixSessions[0].SessionID != "sess-1" {
		t.Fatalf("prefixSessions = %+v, want [sess-1]", prefixSessions)
	}

	// Query by session.
	files, err := store.QueryFileReadsBySession(ctx, dsNoHyphen, "sess-1", "", 20)
	if err != nil {
		t.Fatalf("QueryFileReadsBySession: %v", err)
	}
	if len(files) != 2 {
		t.Fatalf("files len = %d, want 2: %+v", len(files), files)
	}
	if files[0].RelPath != "core/domain/store.go" || files[1].RelPath != "core/gateway/hooks.go" {
		t.Fatalf("unexpected files: %+v", files)
	}
}

func TestFileReadIndexCleanedOnEraseAndDeleteProject(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(filepath.Join(t.TempDir(), "cleanup.sqlite3"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	ds := "12345678-1234-1234-1234-1234567890ab"
	if err := store.UpsertProject(ctx, Project{
		ID:        "proj-c",
		Name:      "CleanupProj",
		DatasetID: ds,
		Aliases:   []string{"/tmp/proj-c"},
	}); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	enqueue := func(key, sess string) {
		t.Helper()
		_, err := store.ReserveAndEnqueueCapture(ctx, EnqueueCaptureInput{
			Receipt: CaptureReceipt{
				CaptureKey:    key,
				UserID:        "u1",
				DatasetID:     ds,
				SessionID:     sess,
				MessageID:     "m-" + key,
				PayloadSHA256: "sha-" + key,
				EntryType:     "capture_trace",
				Status:        "pending",
			},
			Inbox: CaptureInboxItem{
				ProjectID:   "proj-c",
				DatasetID:   ds,
				AgentID:     "agent-1",
				SessionID:   sess,
				MessageID:   "m-" + key,
				CaptureKey:  key,
				Kind:        "capture_trace",
				PayloadJSON: `{"tool_name":"read_file","status":"success"}`,
			},
			Archive: &CaptureArchiveInput{
				EventAt:         "2026-12-03T10:00:00Z",
				DeliveryPurpose: "archive_only",
				FileReads:       []CaptureFileReadInput{{RelPath: "README.md", ToolName: "read_file"}},
			},
		})
		if err != nil {
			t.Fatalf("enqueue %s: %v", key, err)
		}
	}

	enqueue("k1", "sess-erase")
	enqueue("k2", "sess-keep")

	// Erase sess-erase.
	if _, err := store.EraseCaptureArchive(ctx, CaptureArchiveScope{
		DatasetID: ds,
		SessionID: "sess-erase",
		AgentID:   "agent-1",
		UserID:    "u1",
	}); err != nil {
		t.Fatalf("EraseCaptureArchive: %v", err)
	}
	sessions, err := store.QueryFileReadSessionsByPath(ctx, ds, "README.md", "", 20)
	if err != nil {
		t.Fatalf("QueryFileReadSessionsByPath after erase: %v", err)
	}
	if len(sessions) != 1 || sessions[0].SessionID != "sess-keep" {
		t.Fatalf("after erase sessions = %+v, want [sess-keep]", sessions)
	}

	// DeleteProject cleans remaining file_read rows.
	if err := store.DeleteProject(ctx, "proj-c"); err != nil {
		t.Fatalf("DeleteProject: %v", err)
	}
	var remaining int
	if err := store.DB().QueryRowContext(ctx, `SELECT count(*) FROM conversation WHERE record_kind='file_read'`).Scan(&remaining); err != nil {
		t.Fatalf("count remaining file_read: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("remaining file_read rows after DeleteProject = %d, want 0", remaining)
	}
}
