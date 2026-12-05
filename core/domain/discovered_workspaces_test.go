package domain

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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

	// Verify linked status is queryable.
	var status string
	if err := store.DB().QueryRowContext(ctx, `SELECT status FROM ops_records WHERE kind='discovered_workspace' AND ref_id=?`, filepath.Clean(projA)).Scan(&status); err != nil {
		t.Fatalf("query workspace status: %v", err)
	}
	if status != DiscoveredWorkspaceLinked {
		t.Fatalf("projA status = %q, want %q", status, DiscoveredWorkspaceLinked)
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

func TestDiscoveredWorkspaceRejectsNullStatus(t *testing.T) {
	const insertNullStatus = `INSERT INTO ops_records(id,kind,ref_id,status,created_at,updated_at)
		VALUES('test-null-status','discovered_workspace','/tmp/new-null-status',NULL,'2026-12-02T00:00:00Z','2026-12-02T00:00:00Z')`
	assertRejected := func(t *testing.T, store *Store) {
		t.Helper()
		_, err := store.DB().ExecContext(t.Context(), insertNullStatus)
		var sqliteErr *sqlite.Error
		if !errors.As(err, &sqliteErr) || sqliteErr.Code() != sqlite3.SQLITE_CONSTRAINT_NOTNULL {
			t.Fatalf("inserting NULL workspace status returned %v, want a NOT NULL constraint violation", err)
		}
	}

	t.Run("fresh", func(t *testing.T) {
		store, err := OpenStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
		must(t, err)
		t.Cleanup(func() { _ = store.Close() })
		assertRejected(t, store)
	})

}
