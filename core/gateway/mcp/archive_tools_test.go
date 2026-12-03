package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

type archiveStubEngine struct {
	engine.MemoryEngine
	items map[string]engine.Item // key: datasetID + ":" + docID
}

func (e *archiveStubEngine) GetItem(_ context.Context, scope engine.Scope, id string) (engine.Item, error) {
	if item, ok := e.items[scope.DatasetID+":"+id]; ok {
		return item, nil
	}
	return engine.Item{}, engine.ErrNotFound
}

func setTestACL(t *testing.T, store *domain.Store, projectID, agentID string, access domain.AccessLevel) {
	t.Helper()
	if err := store.SetACLOverride(t.Context(), domain.ACLOverride{
		TargetKind: "project",
		TargetID:   projectID,
		AgentID:    agentID,
		Access:     &access,
	}); err != nil {
		t.Fatalf("SetACLOverride(%s,%s): %v", projectID, agentID, err)
	}
}

func TestMCPReadArchiveByArchiveIDEntryIDDocumentIDAndSession(t *testing.T) {
	ctx := context.Background()
	store, err := domain.OpenStore(filepath.Join(t.TempDir(), "mcp-archive.sqlite3"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	ds := "11111111-2222-3333-4444-555555555555"
	if err := store.UpsertProject(ctx, domain.Project{
		ID:        "proj-1",
		Name:      "Proj1",
		DatasetID: ds,
		Aliases:   []string{"/tmp/proj-1"},
	}); err != nil {
		t.Fatalf("UpsertProject: %v", err)
	}
	agent := domain.Agent{
		ID:          "agent-1",
		Name:        "Codex",
		Kind:        "codex",
		PrincipalID: "11111111-1111-1111-1111-111111111111",
	}
	if err := store.UpsertAgent(ctx, agent); err != nil {
		t.Fatalf("UpsertAgent: %v", err)
	}
	setTestACL(t, store, "proj-1", agent.ID, domain.AccessRead)

	enqueueQA := func(key, msg, entryID, eventAt, q, a, purpose string) string {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{"question": q, "answer": a})
		res, err := store.ReserveAndEnqueueCapture(ctx, domain.EnqueueCaptureInput{
			Receipt: domain.CaptureReceipt{
				CaptureKey:    key,
				UserID:        agent.PrincipalID,
				DatasetID:     ds,
				SessionID:     "sess-1",
				MessageID:     msg,
				PayloadSHA256: "sha-" + key,
				EntryType:     "capture_qa",
				Status:        "pending",
			},
			Inbox: domain.CaptureInboxItem{
				ProjectID:   "proj-1",
				DatasetID:   ds,
				AgentID:     agent.ID,
				SessionID:   "sess-1",
				MessageID:   msg,
				CaptureKey:  key,
				Kind:        "capture_qa",
				PayloadJSON: string(payload),
			},
			Archive: &domain.CaptureArchiveInput{
				EventAt:         eventAt,
				DeliveryPurpose: purpose,
			},
		})
		if err != nil {
			t.Fatalf("enqueue %s: %v", key, err)
		}
		if entryID != "" {
			if err := store.MarkCaptureReceiptSaved(ctx, key, entryID); err != nil {
				t.Fatalf("MarkCaptureReceiptSaved %s: %v", key, err)
			}
		}
		return res.ArchiveID
	}

	aid1 := enqueueQA("k1", "m1", "entry-1", "2026-12-03T10:00:00Z", "Q1", "A1", "qa")
	aid2 := enqueueQA("k2", "m2", "entry-2", "2026-12-03T10:01:00Z", "Q2", "A2", "qa")
	aid3 := enqueueQA("k3", "m3", "", "2026-12-03T10:02:00Z", "ArchiveOnlyQ3", "ArchiveOnlyA3", "archive_only")

	eng := &archiveStubEngine{
		items: map[string]engine.Item{
			ds + ":doc-1": {
				ID:       "doc-1",
				Metadata: map[string]any{"source_qa_ids": []string{"entry-2"}},
			},
		},
	}
	svc := NewDefaultArchiveService(store, eng)

	// 1. By archive_id (archive_only message works!).
	resp, err := svc.ReadArchive(ctx, agent, ReadArchiveRequest{
		ProjectID: "proj-1",
		ArchiveID: aid3,
	})
	if err != nil {
		t.Fatalf("ReadArchive archive_id: %v", err)
	}
	if resp.AnchorType != "archive_id" || len(resp.Messages) != 3 {
		t.Fatalf("archive_id resp = %+v, want 3 messages", resp)
	}
	if resp.Messages[2].ArchiveID != aid3 || !resp.Messages[2].IsAnchor {
		t.Fatalf("expected aid3 as anchor: %+v", resp.Messages[2])
	}

	// 2. By entry_id (rawqa: prefix supported).
	resp, err = svc.ReadArchive(ctx, agent, ReadArchiveRequest{
		ProjectID: "proj-1",
		EntryID:   "rawqa:entry-1",
	})
	if err != nil || resp.AnchorType != "entry_id" || len(resp.Messages) != 3 {
		t.Fatalf("ReadArchive entry_id = %+v, err = %v", resp, err)
	}

	// 3. By document_id.
	resp, err = svc.ReadArchive(ctx, agent, ReadArchiveRequest{
		ProjectID:  "proj-1",
		DocumentID: "doc-1",
	})
	if err != nil || resp.AnchorType != "document_id" || len(resp.Messages) == 0 {
		t.Fatalf("ReadArchive document_id = %+v, err = %v", resp, err)
	}
	foundAnchor := false
	for _, m := range resp.Messages {
		if m.ArchiveID == aid2 && m.IsAnchor {
			foundAnchor = true
		}
	}
	if !foundAnchor {
		t.Fatalf("expected aid2 as anchor for doc-1: %+v", resp.Messages)
	}

	// 4. By session_id with limit and cursor.
	limit1 := 1
	resp, err = svc.ReadArchive(ctx, agent, ReadArchiveRequest{
		ProjectID: "proj-1",
		SessionID: "sess-1",
		Limit:     &limit1,
	})
	if err != nil || len(resp.Messages) != 1 || resp.Messages[0].ArchiveID != aid1 || !resp.HasNext || resp.NextAfterArchiveID != aid1 {
		t.Fatalf("session page 1 = %+v, err = %v", resp, err)
	}

	// 5. Reject blank entry_id (no anchor).
	if _, err := svc.ReadArchive(ctx, agent, ReadArchiveRequest{ProjectID: "proj-1", EntryID: "   "}); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for blank entry_id, got %v", err)
	}

	// 6. 32 KiB payload budget truncation.
	bigAnswer := strings.Repeat("x", 5500)
	for i := 0; i < 8; i++ {
		enqueueQA("big-"+string(rune('a'+i)), "mbig-"+string(rune('a'+i)), "", "2026-12-03T11:0"+string(rune('0'+i))+":00Z", "bigQ", bigAnswer, "archive_only")
	}
	limit10 := 10
	bigResp, err := svc.ReadArchive(ctx, agent, ReadArchiveRequest{
		ProjectID: "proj-1",
		SessionID: "sess-1",
		Limit:     &limit10,
	})
	if err != nil {
		t.Fatalf("ReadArchive big: %v", err)
	}
	if !bigResp.BudgetTruncated {
		t.Fatalf("expected BudgetTruncated=true for >32 KiB payload")
	}
	encoded, _ := json.Marshal(bigResp)
	if len(encoded) > maxArchivePayloadBytes {
		t.Fatalf("encoded payload %d > %d", len(encoded), maxArchivePayloadBytes)
	}
}

func TestMCPReadArchiveACLProtectedCrossProjectAndAntiProbing(t *testing.T) {
	ctx := context.Background()
	store, err := domain.OpenStore(filepath.Join(t.TempDir(), "mcp-acl.sqlite3"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	dsAuth := "11111111-1111-1111-1111-111111111111"
	dsDenied := "22222222-2222-2222-2222-222222222222"
	dsProtected := "33333333-3333-3333-3333-333333333333"
	for _, p := range []domain.Project{
		{ID: "proj-auth", Name: "Auth", DatasetID: dsAuth, Aliases: []string{"/tmp/auth"}},
		{ID: "proj-denied", Name: "Denied", DatasetID: dsDenied, Aliases: []string{"/tmp/denied"}},
		{ID: "ml-user-profiles", Name: "ml-user-profiles", DatasetID: dsProtected, DatasetName: "ml-user-profiles"},
	} {
		if err := store.UpsertProject(ctx, p); err != nil {
			t.Fatalf("UpsertProject %s: %v", p.ID, err)
		}
	}
	agent := domain.Agent{
		ID:          "agent-1",
		Name:        "Codex",
		Kind:        "codex",
		PrincipalID: "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa",
	}
	if err := store.UpsertAgent(ctx, agent); err != nil {
		t.Fatalf("UpsertAgent: %v", err)
	}
	setTestACL(t, store, "proj-auth", agent.ID, domain.AccessRead)
	setTestACL(t, store, "proj-denied", agent.ID, domain.AccessNone)

	eng := &archiveStubEngine{
		items: map[string]engine.Item{
			dsDenied + ":doc-secret":  {ID: "doc-secret", Metadata: map[string]any{"source_qa_ids": []string{"e-secret"}}},
			dsProtected + ":doc-prof": {ID: "doc-prof", Metadata: map[string]any{"source_qa_ids": []string{"e-prof"}}},
		},
	}
	svc := NewDefaultArchiveService(store, eng)

	// 1. AccessNone project rejected with ErrForbidden.
	if _, err := svc.ReadArchive(ctx, agent, ReadArchiveRequest{ProjectID: "proj-denied", SessionID: "s1"}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("expected ErrForbidden for denied project, got %v", err)
	}
	// 2. Protected project ml-user-profiles rejected with ErrForbidden.
	if _, err := svc.ReadArchive(ctx, agent, ReadArchiveRequest{ProjectID: "ml-user-profiles", SessionID: "s1"}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("expected ErrForbidden for protected project, got %v", err)
	}
	// 3. Anti-probing: unauthorized document_id, protected document_id, and missing document_id ALL return identical ErrNotFound.
	for _, docID := range []string{"doc-secret", "doc-prof", "doc-does-not-exist"} {
		if _, err := svc.ReadArchive(ctx, agent, ReadArchiveRequest{DocumentID: docID}); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("document_id=%s got %v, want identical ErrNotFound", docID, err)
		}
	}
	// 4. Erased archive returns ErrNotFound.
	res, err := store.ReserveAndEnqueueCapture(ctx, domain.EnqueueCaptureInput{
		Receipt: domain.CaptureReceipt{
			CaptureKey: "k-del", UserID: agent.PrincipalID, DatasetID: dsAuth, SessionID: "sess-del",
			MessageID: "m-del", PayloadSHA256: "sha-del", EntryType: "capture_qa", Status: "pending",
		},
		Inbox: domain.CaptureInboxItem{
			ProjectID: "proj-auth", DatasetID: dsAuth, AgentID: agent.ID, SessionID: "sess-del",
			MessageID: "m-del", CaptureKey: "k-del", Kind: "capture_qa", PayloadJSON: `{"question":"q","answer":"a"}`,
		},
		Archive: &domain.CaptureArchiveInput{EventAt: "2026-12-03T10:00:00Z", DeliveryPurpose: "archive_only"},
	})
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if _, err := store.EraseCaptureArchive(ctx, domain.CaptureArchiveScope{
		DatasetID: dsAuth, SessionID: "sess-del", AgentID: agent.ID, UserID: agent.PrincipalID,
	}); err != nil {
		t.Fatalf("EraseCaptureArchive: %v", err)
	}
	if _, err := svc.ReadArchive(ctx, agent, ReadArchiveRequest{ProjectID: "proj-auth", ArchiveID: res.ArchiveID}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("erased archive got %v, want ErrNotFound", err)
	}
}

func TestMCPQueryFileReadsBidirectionalAndACL(t *testing.T) {
	ctx := context.Background()
	store, err := domain.OpenStore(filepath.Join(t.TempDir(), "mcp-filereads.sqlite3"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	ds := "44444444-4444-4444-4444-444444444444"
	if err := store.UpsertProject(ctx, domain.Project{
		ID: "proj-1", Name: "Proj1", DatasetID: ds, Aliases: []string{"/tmp/proj-1"},
	}); err != nil {
		t.Fatalf("UpsertProject: %v", err)
	}
	agentRead := domain.Agent{ID: "agent-r", Name: "R", Kind: "codex", PrincipalID: "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"}
	agentNone := domain.Agent{ID: "agent-n", Name: "N", Kind: "codex", PrincipalID: "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"}
	requireOK(t, store.UpsertAgent(ctx, agentRead))
	requireOK(t, store.UpsertAgent(ctx, agentNone))
	setTestACL(t, store, "proj-1", agentRead.ID, domain.AccessRead)
	setTestACL(t, store, "proj-1", agentNone.ID, domain.AccessNone)

	_, err = store.ReserveAndEnqueueCapture(ctx, domain.EnqueueCaptureInput{
		Receipt: domain.CaptureReceipt{
			CaptureKey: "k-fr", UserID: agentRead.PrincipalID, DatasetID: ds, SessionID: "sess-1",
			MessageID: "m-fr", PayloadSHA256: "sha-fr", EntryType: "capture_trace", Status: "pending",
		},
		Inbox: domain.CaptureInboxItem{
			ProjectID: "proj-1", DatasetID: ds, AgentID: agentRead.ID, SessionID: "sess-1",
			MessageID: "m-fr", CaptureKey: "k-fr", Kind: "capture_trace", PayloadJSON: `{"tool_name":"read_file","status":"success"}`,
		},
		Archive: &domain.CaptureArchiveInput{
			EventAt:         "2026-12-03T10:00:00Z",
			DeliveryPurpose: "archive_only",
			FileReads:       []domain.CaptureFileReadInput{{RelPath: "core/gateway/hooks.go", ToolName: "read_file"}},
		},
	})
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	svc := NewDefaultArchiveService(store, &archiveStubEngine{})

	// By path.
	byPath, err := svc.QueryFileReads(ctx, agentRead, QueryFileReadsRequest{ProjectID: "proj-1", Path: "core/gateway/hooks.go"})
	if err != nil || byPath.Mode != "sessions_for_path" || len(byPath.Sessions) != 1 || byPath.Sessions[0].SessionID != "sess-1" {
		t.Fatalf("QueryFileReads by path = %+v, err = %v", byPath, err)
	}
	// By session.
	bySess, err := svc.QueryFileReads(ctx, agentRead, QueryFileReadsRequest{ProjectID: "proj-1", SessionID: "sess-1"})
	if err != nil || bySess.Mode != "files_for_session" || len(bySess.Files) != 1 || bySess.Files[0].RelPath != "core/gateway/hooks.go" {
		t.Fatalf("QueryFileReads by session = %+v, err = %v", bySess, err)
	}
	// Denied agent rejected.
	if _, err := svc.QueryFileReads(ctx, agentNone, QueryFileReadsRequest{ProjectID: "proj-1", SessionID: "sess-1"}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("expected ErrForbidden for denied agent, got %v", err)
	}
}
