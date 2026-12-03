package domain

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

func TestDiscoveredWorkspacesLifecycleAndCap(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	// Reject relative or empty paths.
	if err := store.RecordDiscoveredWorkspace(ctx, DiscoveredWorkspaceInput{WorkspacePath: "relative/dir"}); err != ErrInvalidArgument {
		t.Fatalf("relative path err = %v, want ErrInvalidArgument", err)
	}

	base := t.TempDir()
	projA := filepath.Join(base, "app")
	projA2 := filepath.Join(base, "app2")
	subA := filepath.Join(projA, "pkg")
	for _, dir := range []string{projA, projA2, subA} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if err := store.RecordDiscoveredWorkspace(ctx, DiscoveredWorkspaceInput{
		WorkspacePath: projA, AgentID: "e2e-codex", AgentKind: "codex", Source: "hook_recall", SessionID: "s1",
	}); err != nil {
		t.Fatalf("record projA #1: %v", err)
	}
	if err := store.RecordDiscoveredWorkspace(ctx, DiscoveredWorkspaceInput{
		WorkspacePath: projA, AgentID: "e2e-codex", AgentKind: "codex", Source: "hook_ingest", SessionID: "s2",
	}); err != nil {
		t.Fatalf("record projA #2: %v", err)
	}
	if err := store.RecordDiscoveredWorkspace(ctx, DiscoveredWorkspaceInput{
		WorkspacePath: subA, AgentID: "agent-2", AgentKind: "claude_code", Source: "hook_recall",
	}); err != nil {
		t.Fatalf("record subA: %v", err)
	}
	if err := store.RecordDiscoveredWorkspace(ctx, DiscoveredWorkspaceInput{
		WorkspacePath: projA2, AgentID: "agent-3", AgentKind: "trae_ide", Source: "hook_ingest",
	}); err != nil {
		t.Fatalf("record projA2: %v", err)
	}

	list, err := store.ListPendingDiscoveredWorkspaces(ctx, 20)
	if err != nil {
		t.Fatalf("list pending: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("pending count = %d, want 3 (%+v)", len(list), list)
	}
	var gotA DiscoveredWorkspace
	for _, item := range list {
		if item.WorkspacePath == filepath.Clean(projA) {
			gotA = item
		}
	}
	if gotA.SeenCount != 2 || gotA.Name != "app" || gotA.AgentKind != "codex" || gotA.LastSource != "hook_ingest" || gotA.LastSessionID != "s2" {
		t.Fatalf("unexpected projA row: %+v", gotA)
	}

	// Mark projA linked: covers projA and subA, must NOT mark sibling projA2!
	if err := store.MarkDiscoveredWorkspacesLinked(ctx, "p-app", []string{projA}); err != nil {
		t.Fatalf("MarkDiscoveredWorkspacesLinked: %v", err)
	}
	after, err := store.ListPendingDiscoveredWorkspaces(ctx, 20)
	if err != nil {
		t.Fatalf("list after link: %v", err)
	}
	if len(after) != 1 || after[0].WorkspacePath != filepath.Clean(projA2) {
		t.Fatalf("expected only projA2 pending, got %+v", after)
	}

	// Verify linked status is queryable via discovered_workspaces view.
	var status string
	if err := store.DB().QueryRowContext(ctx, `SELECT status FROM discovered_workspaces WHERE workspace_path=?`, filepath.Clean(projA)).Scan(&status); err != nil {
		t.Fatalf("query discovered_workspaces view: %v", err)
	}
	if status != DiscoveredWorkspaceLinked {
		t.Fatalf("projA view status = %q, want %q", status, DiscoveredWorkspaceLinked)
	}

	// Re-observing a linked workspace transitions it back to pending (e.g. after project removal).
	if err := store.RecordDiscoveredWorkspace(ctx, DiscoveredWorkspaceInput{
		WorkspacePath: projA, AgentID: "e2e-codex", AgentKind: "codex", Source: "hook_recall",
	}); err != nil {
		t.Fatalf("re-record projA: %v", err)
	}
	reopened, err := store.ListPendingDiscoveredWorkspaces(ctx, 20)
	if err != nil {
		t.Fatalf("list reopened: %v", err)
	}
	if len(reopened) != 2 || reopened[0].WorkspacePath != filepath.Clean(projA) || reopened[0].SeenCount != 3 {
		t.Fatalf("expected projA re-pending with seen_count=3, got %+v", reopened)
	}

	// Verify pending cap (maxPendingDiscoveredWorkspaces).
	for i := range maxPendingDiscoveredWorkspaces + 10 {
		p := filepath.Join(base, fmt.Sprintf("cap-%03d", i))
		if err := store.RecordDiscoveredWorkspace(ctx, DiscoveredWorkspaceInput{WorkspacePath: p, AgentKind: "codex", Source: "hook_recall"}); err != nil {
			t.Fatalf("record cap %d: %v", i, err)
		}
	}
	capped, err := store.ListPendingDiscoveredWorkspaces(ctx, 100)
	if err != nil {
		t.Fatalf("list capped: %v", err)
	}
	if len(capped) != maxPendingDiscoveredWorkspaces {
		t.Fatalf("capped pending count = %d, want %d", len(capped), maxPendingDiscoveredWorkspaces)
	}
}

func TestMigrateV24ToV25PreservesRecallForeignKeys(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "memlane-v24.sqlite3")
	store, err := OpenStore(dbPath)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	// Insert a recall event + hit row (testing self-referencing FK in operations).
	if _, err := store.RecordRecallEvent(ctx, RecallEventInput{
		AgentID: "codex-1", EventID: "evt-1", Channel: "automatic", ReceivedAt: NowUTCNS(),
		Hits: []RecallHit{{DatasetID: "ds-1", DocumentID: "doc-1"}},
	}); err != nil {
		t.Fatalf("RecordRecallEvent: %v", err)
	}
	// Rebuild operations with the real v24 CHECK constraint (without 'discovered_workspace')
	// and downgrade user_version + schema_meta to 24 to simulate a genuine pre-v25 store.
	if err := store.WithTx(ctx, func(tx *sql.Tx) error {
		opsColumns, err := storedMigrationColumns(ctx, tx, "operations", "")
		if err != nil {
			return err
		}
		if err := execSQL(ctx, tx, `
			DROP VIEW IF EXISTS discovered_workspaces;
			DROP VIEW IF EXISTS recall_events;
			DROP VIEW IF EXISTS recall_hits;
			DROP VIEW IF EXISTS recall_query_stats;
			DROP VIEW IF EXISTS generation_validations;
			DROP VIEW IF EXISTS generation_handoffs;
			DROP VIEW IF EXISTS user_profiles;
			DROP VIEW IF EXISTS user_profile_attempts;
			DROP VIEW IF EXISTS tool_graph_jobs;
			CREATE TEMP TABLE _v24_ops AS SELECT `+opsColumns+` FROM operations;
			DROP TABLE operations;
		`+operationsModelReceiptDDL+`
			INSERT INTO operations(`+opsColumns+`)
			SELECT `+opsColumns+`
			FROM _v24_ops
			ORDER BY (kind='recall') DESC, rid ASC;
			DROP TABLE _v24_ops;
		`+recallViewsDDL+operationsWorkViews); err != nil {
			return err
		}
		return publishStoreVersion(ctx, tx, 24, NowUTCNS())
	}); err != nil {
		t.Fatalf("simulate v24: %v", err)
	}
	// Confirm v24 CHECK constraint genuinely rejects 'discovered_workspace' before migration.
	if _, err := store.DB().ExecContext(ctx, `INSERT INTO operations(kind,operation_id,op_status,event_at,created_at,updated_at) VALUES('discovered_workspace','/tmp/check','pending','2026-12-02T00:00:00Z','2026-12-02T00:00:00Z','2026-12-02T00:00:00Z')`); err == nil {
		t.Fatal("expected genuine v24 operations CHECK constraint to reject discovered_workspace before migration")
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen: must cleanly migrate v24 -> v25 while preserving recall+hit FK rows.
	migrated, err := OpenStore(dbPath)
	if err != nil {
		t.Fatalf("reopen v24 -> v25: %v", err)
	}
	t.Cleanup(func() { _ = migrated.Close() })

	ver, err := migrated.SchemaVersion()
	if err != nil || ver != SchemaVersion {
		t.Fatalf("SchemaVersion = %d (err=%v), want %d", ver, err, SchemaVersion)
	}
	fkRows, err := migrated.DB().QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		t.Fatalf("PRAGMA foreign_key_check: %v", err)
	}
	defer fkRows.Close()
	if fkRows.Next() {
		t.Fatal("PRAGMA foreign_key_check reported foreign key violations after v25 migration")
	}
	if err := fkRows.Err(); err != nil {
		t.Fatalf("PRAGMA foreign_key_check err: %v", err)
	}
	var recallCount, hitCount int
	if err := migrated.DB().QueryRowContext(ctx, `SELECT count(*) FROM recall_events`).Scan(&recallCount); err != nil {
		t.Fatal(err)
	}
	if err := migrated.DB().QueryRowContext(ctx, `SELECT count(*) FROM recall_hits`).Scan(&hitCount); err != nil {
		t.Fatal(err)
	}
	if recallCount != 1 || hitCount != 1 {
		t.Fatalf("recall rows lost during v25 migration: events=%d hits=%d", recallCount, hitCount)
	}

	ws := filepath.Join(t.TempDir(), "after-migrate")
	if err := migrated.RecordDiscoveredWorkspace(ctx, DiscoveredWorkspaceInput{WorkspacePath: ws, AgentID: "codex-1", AgentKind: "codex", Source: "hook_recall"}); err != nil {
		t.Fatalf("RecordDiscoveredWorkspace after migration: %v", err)
	}
	pending, err := migrated.ListPendingDiscoveredWorkspaces(ctx, 10)
	if err != nil || len(pending) != 1 || pending[0].WorkspacePath != filepath.Clean(ws) {
		t.Fatalf("pending after migration = %+v (err=%v)", pending, err)
	}
}

func TestDiscoveredWorkspaceRejectsNullStatus(t *testing.T) {
	const insertNullStatus = `INSERT INTO operations(kind,operation_id,op_status,event_at,created_at,updated_at)
		VALUES('discovered_workspace','/tmp/new-null-status',NULL,'2026-12-02T00:00:00Z','2026-12-02T00:00:00Z','2026-12-02T00:00:00Z')`
	assertRejected := func(t *testing.T, store *Store) {
		t.Helper()
		_, err := store.DB().ExecContext(t.Context(), insertNullStatus)
		var sqliteErr *sqlite.Error
		if !errors.As(err, &sqliteErr) || sqliteErr.Code() != sqlite3.SQLITE_CONSTRAINT_CHECK {
			t.Fatalf("inserting NULL workspace status returned %v, want a CHECK constraint violation", err)
		}
	}

	t.Run("fresh", func(t *testing.T) {
		store, err := OpenStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
		must(t, err)
		t.Cleanup(func() { _ = store.Close() })
		assertRejected(t, store)
	})

	t.Run("published v25", func(t *testing.T) {
		const (
			legacyPath      = "/tmp/null-status"
			legacyAgentID   = "codex-legacy"
			legacyReason    = "hook_ingest"
			legacyEventAt   = "2026-12-02T00:01:00Z"
			legacyCreatedAt = "2026-12-02T00:00:00Z"
			legacyUpdatedAt = "2026-12-02T00:02:00Z"
			legacyPayload   = `{"name":"legacy-null","agent_kind":"codex","seen_count":3,"last_session_id":"sess-null"}`
		)
		ctx := t.Context()
		path := filepath.Join(t.TempDir(), "memlane.sqlite3")
		store, err := OpenStore(path)
		must(t, err)
		t.Cleanup(func() { _ = store.Close() })

		oldDDL := strings.Replace(operationsDiscoveredWorkspaceDDL,
			"op_status IS NOT NULL AND op_status IN ('pending','linked','dismissed')",
			"op_status IN ('pending','linked','dismissed')", 1)
		must(t, store.WithTx(ctx, func(tx *sql.Tx) error {
			return execSQL(ctx, tx, `DROP TABLE operations;`+oldDDL)
		}))
		must(t, execSQL(ctx, store.DB(), `INSERT INTO operations
			(kind,operation_id,op_status,agent_id,reason,event_at,created_at,updated_at,payload_json)
			VALUES('discovered_workspace',?,NULL,?,?,?,?,?,?)`,
			legacyPath, legacyAgentID, legacyReason, legacyEventAt, legacyCreatedAt, legacyUpdatedAt, legacyPayload))
		var legacyRID int64
		must(t, store.DB().QueryRowContext(ctx, `SELECT rid FROM operations
			WHERE kind='discovered_workspace' AND operation_id=? AND op_status IS NULL`, legacyPath).Scan(&legacyRID))
		_, err = store.RecordRecallEvent(ctx, RecallEventInput{
			AgentID: "codex-1", EventID: "evt-1", Channel: "automatic", ReceivedAt: NowUTCNS(),
			Hits: []RecallHit{{DatasetID: "ds-1", DocumentID: "doc-1"}},
		})
		must(t, err)
		// A hit with a lower row ID requires the migration to copy its recall first.
		must(t, execSQL(ctx, store.DB(), `UPDATE operations SET rid=0 WHERE kind='hit'`))
		workspacePath := filepath.Join(t.TempDir(), "workspace")
		must(t, store.RecordDiscoveredWorkspace(ctx, DiscoveredWorkspaceInput{WorkspacePath: workspacePath}))
		var publishedAt string
		must(t, store.DB().QueryRowContext(ctx, `SELECT schema_updated_at FROM registry WHERE record_kind='global'`).Scan(&publishedAt))
		must(t, store.Close())

		reopened, err := OpenStore(path)
		must(t, err)
		t.Cleanup(func() { _ = reopened.Close() })
		version, err := reopened.SchemaVersion()
		must(t, err)
		var updatedAt string
		must(t, reopened.DB().QueryRowContext(ctx, `SELECT schema_updated_at FROM registry WHERE record_kind='global'`).Scan(&updatedAt))
		if version != SchemaVersion || updatedAt != publishedAt {
			t.Fatalf("publication metadata after repair = (%d, %q), want (%d, %q)", version, updatedAt, SchemaVersion, publishedAt)
		}
		var hits, violations int
		must(t, reopened.DB().QueryRowContext(ctx, `SELECT count(*) FROM recall_events
			JOIN recall_hits USING (agent_id,event_id)
			WHERE agent_id='codex-1' AND event_id='evt-1' AND dataset_id='ds-1' AND document_id='doc-1'`).Scan(&hits))
		must(t, reopened.DB().QueryRowContext(ctx, `SELECT count(*) FROM pragma_foreign_key_check`).Scan(&violations))
		if hits != 1 || violations != 0 {
			t.Fatalf("after repair: found %d matching recall/hit pairs and %d foreign key violations", hits, violations)
		}
		var rid int64
		var operationID, status, agentID, reason, eventAt, createdAt, updatedAtRow, payload string
		must(t, reopened.DB().QueryRowContext(ctx, `SELECT rid,operation_id,op_status,agent_id,reason,event_at,created_at,updated_at,payload_json
			FROM operations WHERE kind='discovered_workspace' AND operation_id=?`, legacyPath).
			Scan(&rid, &operationID, &status, &agentID, &reason, &eventAt, &createdAt, &updatedAtRow, &payload))
		if rid != legacyRID || operationID != legacyPath || status != DiscoveredWorkspacePending ||
			agentID != legacyAgentID || reason != legacyReason || eventAt != legacyEventAt ||
			createdAt != legacyCreatedAt || updatedAtRow != legacyUpdatedAt || payload != legacyPayload {
			t.Fatalf("repaired workspace row: rid=%d path=%q status=%q agent_id=%q reason=%q event_at=%q created_at=%q updated_at=%q payload=%q",
				rid, operationID, status, agentID, reason, eventAt, createdAt, updatedAtRow, payload)
		}
		pending, err := reopened.ListPendingDiscoveredWorkspaces(ctx, 10)
		must(t, err)
		pendingByPath := make(map[string]DiscoveredWorkspace, len(pending))
		for _, workspace := range pending {
			pendingByPath[workspace.WorkspacePath] = workspace
		}
		repaired, foundRepaired := pendingByPath[legacyPath]
		_, foundExisting := pendingByPath[workspacePath]
		if len(pending) != 2 || !foundRepaired || !foundExisting {
			t.Fatalf("pending workspaces after repair = %+v, want %q and %q", pending, legacyPath, workspacePath)
		}
		if repaired.Name != "legacy-null" || repaired.AgentKind != "codex" || repaired.SeenCount != 3 ||
			repaired.LastSessionID != "sess-null" || repaired.Status != DiscoveredWorkspacePending {
			t.Fatalf("unexpected repaired pending workspace: %+v", repaired)
		}
		assertRejected(t, reopened)
		must(t, reopened.Close())

		before, err := os.ReadFile(path)
		must(t, err)
		current, err := OpenStore(path)
		must(t, err)
		must(t, current.Close())
		after, err := os.ReadFile(path)
		must(t, err)
		if !bytes.Equal(before, after) {
			t.Fatal("opening the repaired store changed the database")
		}
	})
}
