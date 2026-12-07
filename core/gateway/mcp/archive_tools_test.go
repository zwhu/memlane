package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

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
	store := openTestStore(t)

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

	enqueueSessionQA := func(key, msg, entryID, eventAt, q, a, purpose, sessionID, qaID string) string {
		t.Helper()
		content := map[string]any{"question": q, "answer": a}
		var payload []byte
		if qaID == "" {
			payload, _ = json.Marshal(content)
		} else {
			content["qa_id"] = qaID
			payload, _ = json.Marshal(map[string]any{"content": content})
		}
		archiveID := enqueueTestArchive(t, store, agent, domain.CaptureInboxItem{
			ProjectID: "proj-1", DatasetID: ds, AgentID: agent.ID, SessionID: sessionID,
			MessageID: msg, CaptureKey: key, Kind: "capture_qa", PayloadJSON: string(payload),
		}, "sha-"+key, eventAt, purpose)
		if entryID != "" {
			if err := store.MarkCaptureReceiptSaved(ctx, key, entryID); err != nil {
				t.Fatalf("MarkCaptureReceiptSaved %s: %v", key, err)
			}
		}
		return archiveID
	}
	enqueueQA := func(key, msg, entryID, eventAt, q, a, purpose string) string {
		t.Helper()
		return enqueueSessionQA(key, msg, entryID, eventAt, q, a, purpose, "sess-1", "")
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

	for _, tc := range []struct {
		name    string
		request ReadArchiveRequest
		count   int
		anchor  string
	}{
		{"archive_id", ReadArchiveRequest{ArchiveID: aid3}, 3, aid3},
		{"entry_id", ReadArchiveRequest{EntryID: "rawqa:entry-1"}, 3, ""},
		{"document_id", ReadArchiveRequest{DocumentID: "doc-1"}, -1, aid2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.request.ProjectID = "proj-1"
			resp, err := svc.ReadArchive(ctx, agent, tc.request)
			if err != nil || resp.AnchorType != tc.name || len(resp.Messages) == 0 || tc.count >= 0 && len(resp.Messages) != tc.count {
				t.Fatalf("ReadArchive: %+v, %v", resp, err)
			}
			switch tc.name {
			case "archive_id":
				if msg := resp.Messages[2]; msg.ArchiveID != tc.anchor || !msg.IsAnchor {
					t.Fatalf("last message should be the archive-only anchor: %+v", msg)
				}
			case "document_id":
				if !slices.ContainsFunc(resp.Messages, func(msg ArchiveMessage) bool { return msg.IsAnchor && msg.ArchiveID == tc.anchor }) {
					t.Fatalf("document did not resolve anchor %s: %+v", tc.anchor, resp.Messages)
				}
			}
		})
	}

	// 4. By session_id with limit and cursor.
	limit1 := 1
	resp, err := svc.ReadArchive(ctx, agent, ReadArchiveRequest{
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
	t.Run("orders both page directions by time then row ID", func(t *testing.T) {
		if _, err := store.DB().ExecContext(ctx, `UPDATE messages SET event_at='2026-12-03T09:59:00Z'
        WHERE row_id=?`, aid2); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name, before string
			ids          []string
		}{
			{"forward", "", []string{aid2, aid1, aid3}},
			{"reverse", aid3, []string{aid1, aid2}},
		} {
			req := ReadArchiveRequest{ProjectID: "proj-1", SessionID: "sess-1", Limit: &limit1, BeforeArchiveID: tc.before}
			for _, want := range tc.ids {
				page, err := svc.ReadArchive(ctx, agent, req)
				if err != nil || len(page.Messages) != 1 || page.Messages[0].ArchiveID != want {
					t.Fatalf("%s page = %+v, err = %v, want %s", tc.name, page, err, want)
				}
				if tc.before == "" {
					req.AfterArchiveID = page.NextAfterArchiveID
				} else {
					req.BeforeArchiveID = page.PrevBeforeArchiveID
				}
			}
		}
	})

	t.Run("budgets oversized anchor and retains following anchor", func(t *testing.T) {
		huge := enqueueQA("huge", "m-huge", "entry-huge", "2026-12-03T12:00:00Z",
			strings.Repeat("😀", 4000), strings.Repeat("😀<>&\"\\\u2028\x00\n", 700), "qa")
		server, err := NewServer(Config{Store: store, Engine: eng})
		requireOK(t, err)
		request := `{"jsonrpc":"2.0","id":"archive-budget-\u003ctest\u003e","method":"tools/call","params":{"name":"read_archive","arguments":{"project_id":"proj-1","archive_id":"` +
			huge + `","context_turns":5}}}`
		rec := httptest.NewRecorder()
		server.serveRPC(rec, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(request)), agent)
		type archiveWire struct {
			Result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
				Structured ReadArchiveResponse `json:"structuredContent"`
			} `json:"result"`
		}
		var wire archiveWire
		requireOK(t, json.Unmarshal(rec.Body.Bytes(), &wire))
		got := wire.Result.Structured
		if rec.Code != http.StatusOK || rec.Body.Len() > 32768 || !got.BudgetTruncated ||
			len(got.Messages) != 1 || len(wire.Result.Content) != 1 {
			t.Fatalf("MCP wire response: HTTP=%d bytes=%d messages=%d content=%d truncated=%v",
				rec.Code, rec.Body.Len(), len(got.Messages), len(wire.Result.Content), got.BudgetTruncated)
		}
		var duplicate ReadArchiveResponse
		requireOK(t, json.Unmarshal([]byte(wire.Result.Content[0].Text), &duplicate))
		msg := got.Messages[0]
		if !msg.IsAnchor || msg.ArchiveID != huge || msg.EntryID != "entry-huge" || !msg.AnswerTruncated ||
			!strings.HasPrefix(msg.Answer, "😀") || !slices.Equal(duplicate.Messages, got.Messages) {
			t.Fatalf("MCP wire response lost the anchor or its text counterpart: id=%s", msg.ArchiveID)
		}
		// Vary the RPC ID across one truncation step (two copies of both emoji fields).
		for padding := range 16 {
			batch := "[" + strings.Replace(request, "archive-budget-", strings.Repeat("x", padding)+"archive-budget-", 1) + "]"
			rec := httptest.NewRecorder()
			server.serveRPC(rec, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(batch)), agent)
			var replies []archiveWire
			requireOK(t, json.Unmarshal(rec.Body.Bytes(), &replies))
			if rec.Code != http.StatusOK || rec.Body.Len() > 32768 || len(replies) != 1 {
				t.Fatalf("MCP batch response: HTTP=%d bytes=%d replies=%d padding=%d", rec.Code, rec.Body.Len(), len(replies), padding)
			}
			got := replies[0].Result.Structured
			if !got.BudgetTruncated || len(got.Messages) != 1 || !got.Messages[0].IsAnchor ||
				got.Messages[0].ArchiveID != huge || got.Messages[0].EntryID != "entry-huge" {
				t.Fatalf("MCP batch lost the oversized anchor at RPC ID padding %d", padding)
			}
		}
		small := enqueueQA("small", "m-small", "entry-small", "2026-12-03T12:01:00Z", "Anchor question", "Anchor answer", "qa")
		one := 1
		for _, id := range []string{huge, small} {
			got, err := svc.ReadArchive(ctx, agent, ReadArchiveRequest{ProjectID: "proj-1", ArchiveID: id, ContextTurns: &one})
			requireOK(t, err)
			encoded, err := json.Marshal(got)
			if err != nil || len(encoded) > maxArchivePayloadBytes || !got.BudgetTruncated || !got.Truncated {
				t.Fatalf("anchor %s: JSON bytes=%d truncated=%v err=%v", id, len(encoded), got.Truncated, err)
			}
			if len(got.Messages) != 1 || !got.Messages[0].IsAnchor || got.Messages[0].ArchiveID != id {
				t.Fatalf("wanted only anchor %s, got %d messages", id, len(got.Messages))
			}
			msg := got.Messages[0]
			if id == huge && (!msg.AnswerTruncated || !strings.HasPrefix(msg.Answer, "😀") ||
				!utf8.ValidString(msg.Answer) || !got.HasPrev || !got.HasNext ||
				got.PrevBeforeArchiveID != id || got.NextAfterArchiveID != id) {
				t.Fatal("oversized anchor lost text, UTF-8 integrity, truncation flags or cursors")
			}
			if id == small && (msg.Question != "Anchor question" || msg.Answer != "Anchor answer" ||
				!got.HasPrev || got.PrevBeforeArchiveID != id || got.HasNext) {
				t.Fatalf("small anchor or paging flags were changed: %+v", got)
			}
		}

		if _, err := store.DB().ExecContext(ctx, `UPDATE messages SET archive_state='deleted'
        WHERE row_id=?`, small); err != nil {
			t.Fatal(err)
		}
		for _, req := range []ReadArchiveRequest{
			{ProjectID: "proj-1", ArchiveID: small},
			{ProjectID: "proj-1", EntryID: "entry-small"},
		} {
			if _, err := svc.ReadArchive(ctx, agent, req); !errors.Is(err, domain.ErrNotFound) {
				t.Fatalf("tombstoned anchor returned %v, want ErrNotFound", err)
			}
		}
	})
	t.Run("host QA fallback uses document session and skips archive-only rows", func(t *testing.T) {
		const qaID, sessionID = "reused-qa", "target-session"
		const eventAt = "2026-12-03T13:00:00Z"
		enqueueSessionQA("archive-only", "archive-only", "", eventAt, "Archive only", "A", "archive_only", sessionID, qaID)
		other := enqueueSessionQA("other", "other", "entry-other", eventAt, "Other session", "A", "qa", "other-session", qaID)
		target := enqueueSessionQA("target", "target", "entry-target", eventAt, "Target session", "A", "qa", sessionID, qaID)
		eng.items[ds+":legacy-doc"] = engine.Item{
			ID: "legacy-doc", Metadata: map[string]any{"source_qa_ids": []string{qaID}, "session_id": sessionID},
		}
		zero := 0
		for _, tc := range []struct {
			req  ReadArchiveRequest
			want string
		}{
			{ReadArchiveRequest{ProjectID: "proj-1", DocumentID: "legacy-doc", ContextTurns: &zero}, target},
			{ReadArchiveRequest{ProjectID: "proj-1", EntryID: qaID, ContextTurns: &zero}, other},
		} {
			got, err := svc.ReadArchive(ctx, agent, tc.req)
			if err != nil || len(got.Messages) != 1 || got.Messages[0].ArchiveID != tc.want || !got.Messages[0].IsAnchor {
				t.Fatalf("ReadArchive %+v = %+v, err = %v, want anchor %s", tc.req, got, err, tc.want)
			}
		}
	})
}

func TestMCPReadArchiveACLProtectedCrossProjectAndAntiProbing(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)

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
	if _, err := svc.ReadArchive(ctx, agent, ReadArchiveRequest{
		ProjectID: "proj-auth", ProjectPath: "/tmp/denied", SessionID: "s1",
	}); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Fatalf("conflicting read_archive selector returned %v, want ErrInvalidArgument", err)
	}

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
	archiveID := enqueueTestArchive(t, store, agent, domain.CaptureInboxItem{
		ProjectID: "proj-auth", DatasetID: dsAuth, AgentID: agent.ID, SessionID: "sess-del",
		MessageID: "m-del", CaptureKey: "k-del", Kind: "capture_qa", PayloadJSON: `{"question":"q","answer":"a"}`,
	}, "sha-del", "2026-12-03T10:00:00Z", "archive_only")
	if _, err := store.EraseCaptureArchive(ctx, domain.CaptureArchiveScope{
		DatasetID: dsAuth, SessionID: "sess-del", AgentID: agent.ID, UserID: agent.PrincipalID,
	}); err != nil {
		t.Fatalf("EraseCaptureArchive: %v", err)
	}
	if _, err := svc.ReadArchive(ctx, agent, ReadArchiveRequest{ProjectID: "proj-auth", ArchiveID: archiveID}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("erased archive got %v, want ErrNotFound", err)
	}
}

func TestRetireFileReadsPreservesArchiveReadbackAndACL(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)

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

	enqueueTestArchive(t, store, agentRead, domain.CaptureInboxItem{
		ProjectID: "proj-1", DatasetID: ds, AgentID: agentRead.ID, SessionID: "sess-1",
		MessageID: "m-fr", CaptureKey: "k-fr", Kind: "capture_trace", PayloadJSON: `{"tool_name":"read_file","status":"success","method_params":{"path":"core/gateway/hooks.go"},"method_return_value":"original read output"}`,
	}, "sha-fr", "2026-12-03T10:00:00Z", "archive_only")

	svc := NewDefaultArchiveService(store, &archiveStubEngine{})
	req := ReadArchiveRequest{ProjectID: "proj-1", SessionID: "sess-1", IncludeTraces: "full"}
	page, err := svc.ReadArchive(ctx, agentRead, req)
	if err != nil || len(page.Messages) != 1 {
		t.Fatalf("read trace archive page = %+v, err = %v", page, err)
	}
	trace := page.Messages[0]
	if trace.ToolName != "read_file" || !strings.Contains(trace.Params, "core/gateway/hooks.go") ||
		!strings.Contains(trace.Result, "original read output") {
		t.Fatalf("read trace lost archived content: %+v", trace)
	}
	if _, err := svc.ReadArchive(ctx, agentNone, req); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("expected ErrForbidden for denied agent, got %v", err)
	}
}

func TestMCPReadArchiveEnvelopeDecodingAndMethodReturnValue(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)

	ds := "55555555-5555-5555-5555-555555555555"
	requireOK(t, store.UpsertProject(ctx, domain.Project{ID: "proj-env", Name: "Env", DatasetID: ds, Aliases: []string{"/tmp/env"}}))
	agent := domain.Agent{ID: "agent-env", Name: "Codex", Kind: "codex", PrincipalID: "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"}
	requireOK(t, store.UpsertAgent(ctx, agent))
	setTestACL(t, store, "proj-env", agent.ID, domain.AccessRead)

	enqueue := func(key, msg, kind, ts string, payload map[string]any) string {
		t.Helper()
		b, _ := json.Marshal(payload)
		return enqueueTestArchive(t, store, agent, domain.CaptureInboxItem{
			ProjectID: "proj-env", DatasetID: ds, AgentID: agent.ID, SessionID: "sess-env",
			MessageID: msg, CaptureKey: key, Kind: kind, PayloadJSON: string(b),
		}, "sha-"+key, ts, "archive_only")
	}

	// Standard POST /ingest envelope: {"content": {...}}.
	enqueue("k-qa", "m-qa", "capture_qa", "2026-12-03T10:00:00Z", map[string]any{
		"content": map[string]any{"question": "Real QA question?", "answer": "Real QA answer!"},
	})
	enqueue("k-tr-ok", "m-tr-ok", "capture_trace", "2026-12-03T10:01:00Z", map[string]any{
		"content": map[string]any{
			"origin_function":     "read_file",
			"status":              "success",
			"method_params":       map[string]any{"path": "core/gateway/hooks.go"},
			"method_return_value": "package gateway\n// ok",
		},
	})
	enqueue("k-tr-err", "m-tr-err", "capture_trace", "2026-12-03T10:02:00Z", map[string]any{
		"content": map[string]any{
			"origin_function": "run_command",
			"status":          "error",
			"method_params":   map[string]any{"command": "go test ./..."},
			"error_message":   "SQLITE_BUSY: database is locked",
		},
	})

	svc := NewDefaultArchiveService(store, &archiveStubEngine{})

	// 1. include_traces="full" decodes wrapped content including method_return_value.
	fullResp, err := svc.ReadArchive(ctx, agent, ReadArchiveRequest{
		ProjectID: "proj-env", SessionID: "sess-env", IncludeTraces: "full",
	})
	requireOK(t, err)
	if len(fullResp.Messages) != 3 {
		t.Fatalf("fullResp messages = %d, want 3", len(fullResp.Messages))
	}
	if fullResp.Messages[0].Question != "Real QA question?" || fullResp.Messages[0].Answer != "Real QA answer!" {
		t.Fatalf("decoded QA = %+v", fullResp.Messages[0])
	}
	if fullResp.Messages[1].ToolName != "read_file" || fullResp.Messages[1].Status != "success" ||
		!strings.Contains(fullResp.Messages[1].Params, "hooks.go") ||
		!strings.Contains(fullResp.Messages[1].Result, "package gateway") {
		t.Fatalf("decoded success trace = %+v", fullResp.Messages[1])
	}
	if fullResp.Messages[2].ToolName != "run_command" || fullResp.Messages[2].Status != "error" ||
		!strings.Contains(fullResp.Messages[2].ErrorMessage, "SQLITE_BUSY") {
		t.Fatalf("decoded error trace = %+v", fullResp.Messages[2])
	}

	// 2. include_traces="errors" matches wrapped error trace and excludes success trace.
	errResp, err := svc.ReadArchive(ctx, agent, ReadArchiveRequest{
		ProjectID: "proj-env", SessionID: "sess-env", IncludeTraces: "errors",
	})
	requireOK(t, err)
	if len(errResp.Messages) != 2 || errResp.Messages[1].ToolName != "run_command" {
		t.Fatalf("errors filter got %+v, want [QA, error trace]", errResp.Messages)
	}
}

func TestMCPReadArchiveContextTurnsSkipsFilteredTraces(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)

	ds := "66666666-6666-6666-6666-666666666666"
	requireOK(t, store.UpsertProject(ctx, domain.Project{ID: "proj-t", Name: "Turns", DatasetID: ds, Aliases: []string{"/tmp/t"}}))
	agent := domain.Agent{ID: "agent-t", Name: "Codex", Kind: "codex", PrincipalID: "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"}
	requireOK(t, store.UpsertAgent(ctx, agent))
	setTestACL(t, store, "proj-t", agent.ID, domain.AccessRead)

	enqueue := func(key, kind, ts, text string) string {
		t.Helper()
		var payload map[string]any
		if kind == "capture_qa" {
			payload = map[string]any{"content": map[string]any{"question": text, "answer": "ans-" + text}}
		} else {
			payload = map[string]any{"content": map[string]any{"origin_function": "read_file", "status": "success", "method_return_value": text}}
		}
		b, _ := json.Marshal(payload)
		return enqueueTestArchive(t, store, agent, domain.CaptureInboxItem{
			ProjectID: "proj-t", DatasetID: ds, AgentID: agent.ID, SessionID: "sess-t",
			MessageID: "m-" + key, CaptureKey: key, Kind: kind, PayloadJSON: string(b),
		}, "sha-"+key, ts, "archive_only")
	}

	qa1 := enqueue("qa1", "capture_qa", "2026-12-03T10:00:00Z", "QA1")
	enqueue("tr1", "capture_trace", "2026-12-03T10:01:00Z", "T1")
	enqueue("tr2", "capture_trace", "2026-12-03T10:02:00Z", "T2")
	qa2 := enqueue("qa2", "capture_qa", "2026-12-03T10:03:00Z", "QA2")
	enqueue("tr3", "capture_trace", "2026-12-03T10:04:00Z", "T3")
	enqueue("tr4", "capture_trace", "2026-12-03T10:05:00Z", "T4")
	qa3 := enqueue("qa3", "capture_qa", "2026-12-03T10:06:00Z", "QA3")

	svc := NewDefaultArchiveService(store, &archiveStubEngine{})
	turns1 := 1
	resp, err := svc.ReadArchive(ctx, agent, ReadArchiveRequest{
		ProjectID:     "proj-t",
		ArchiveID:     qa2,
		ContextTurns:  &turns1,
		IncludeTraces: "none",
	})
	requireOK(t, err)
	if len(resp.Messages) != 3 {
		t.Fatalf("expected 3 QA messages [QA1, QA2, QA3], got %d: %+v", len(resp.Messages), resp.Messages)
	}
	if resp.Messages[0].ArchiveID != qa1 || resp.Messages[1].ArchiveID != qa2 || resp.Messages[2].ArchiveID != qa3 {
		t.Fatalf("unexpected sequence: %+v", resp.Messages)
	}
}

func TestRememberArchiveReadUsesStoredRecordsThroughDeletion(t *testing.T) {
	ctx := t.Context()
	store := openTestStore(t)
	agent := domain.Agent{ID: "a", Name: "Agent", Kind: "codex", PrincipalID: "u"}
	for _, err := range []error{
		store.UpsertProject(ctx, domain.Project{ID: "p", DatasetID: "ds", Name: "P"}),
		store.UpsertAgent(ctx, agent),
	} {
		requireOK(t, err)
	}
	setTestACL(t, store, "p", "a", domain.AccessRead)
	req := domain.EnqueueCaptureInput{
		Receipt: domain.CaptureReceipt{CaptureKey: "k", UserID: "u", DatasetID: "ds", SessionID: "s", MessageID: "k", PayloadSHA256: "sha", EntryType: "capture_trace"},
		Inbox: domain.CaptureInboxItem{ID: "task", ProjectID: "p", DatasetID: "ds", AgentID: "a", SessionID: "s", MessageID: "k", CaptureKey: "k", Kind: "capture_trace",
			PayloadJSON: `{"content":{"origin_function":"Bash","status":"error","method_params":{"command":"go test"},"method_return_value":"alpha head ⟦omitted 12000 runes⟧ omega tail","error_message":"real failure"}}`},
	}
	submitted, err := store.SubmitRememberCapture(ctx, req, nil, false)
	requireOK(t, err)
	svc := NewDefaultArchiveService(store, &archiveStubEngine{})
	for _, mode := range []string{"full", "errors"} {
		report, err := svc.ReadArchive(ctx, agent, ReadArchiveRequest{ProjectID: "p", ArchiveID: submitted.ArchiveID, IncludeTraces: mode, Contains: "omega"})
		if err != nil || len(report.Messages) != 1 {
			t.Fatalf("read mode %s: %+v / %v", mode, report, err)
		}
		row := report.Messages[0]
		if !row.IsAnchor || row.ResultTruncated || row.Result != "alpha head ⟦omitted 12000 runes⟧ omega tail" || row.ErrorMessage != "real failure" ||
			!strings.Contains(row.Params, "go test") {
			t.Fatalf("wrong saved trace: %+v", row)
		}
	}
	filtered, err := svc.ReadArchive(ctx, agent, ReadArchiveRequest{ProjectID: "p", SessionID: "s", IncludeTraces: "full", Contains: "lost middle"})
	if err == nil && len(filtered.Messages) != 0 {
		t.Fatal("archive found omitted bytes")
	}
	state, err := store.EraseCaptureArchive(ctx, domain.CaptureArchiveScope{DatasetID: "ds", SessionID: "s", AgentID: "a", UserID: "u"})
	if err != nil || state != "complete" {
		t.Fatalf("erase state %s: %v", state, err)
	}
	if _, err := svc.ReadArchive(ctx, agent, ReadArchiveRequest{ProjectID: "p", ArchiveID: submitted.ArchiveID}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("deleted anchor fetched: %v", err)
	}
	if _, err := store.SubmitRememberCapture(ctx, req, nil, false); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("replay restored deleted anchor: %v", err)
	}
}

func TestMCPReadArchiveProjectScopingAndAllAuthorized(t *testing.T) {
	ctx := t.Context()
	store := openTestStore(t)

	dsA := "aaaaaaaa-1111-1111-1111-111111111111"
	dsB := "bbbbbbbb-2222-2222-2222-222222222222"
	dsDenied := "cccccccc-3333-3333-3333-333333333333"
	dsProtected := "dddddddd-4444-4444-4444-444444444444"
	for _, p := range []domain.Project{
		{ID: "proj-a", Name: "ProjA", DatasetID: dsA, Aliases: []string{"/tmp/archive/proj-a"}},
		{ID: "proj-b", Name: "ProjB", DatasetID: dsB, Aliases: []string{"/tmp/archive/proj-b"}},
		{ID: "proj-denied", Name: "Denied", DatasetID: dsDenied, Aliases: []string{"/tmp/archive/denied"}},
		{ID: "ml-user-profiles", Name: "ml-user-profiles", DatasetID: dsProtected, DatasetName: "ml-user-profiles"},
	} {
		requireOK(t, store.UpsertProject(ctx, p))
	}
	agent := domain.Agent{
		ID:            "active",
		Name:          "Codex",
		Kind:          "codex",
		PrincipalID:   activePrincipalID,
		DefaultAccess: domain.AccessNone,
	}
	addAgent(t, store, agent, activeToken, 0o600)
	setTestACL(t, store, "proj-a", agent.ID, domain.AccessRead)
	setTestACL(t, store, "proj-b", agent.ID, domain.AccessRead)
	setTestACL(t, store, "proj-denied", agent.ID, domain.AccessNone)

	seed := func(projectID, ds, sessionID, key, entryID, q string) string {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{"question": q, "answer": "ans-" + q})
		aid := enqueueTestArchive(t, store, agent, domain.CaptureInboxItem{
			ProjectID: projectID, DatasetID: ds, AgentID: agent.ID, SessionID: sessionID,
			MessageID: "m-" + key, CaptureKey: key, Kind: "capture_qa", PayloadJSON: string(payload),
		}, "sha-"+key, "2026-12-03T10:00:00Z", "qa")
		if entryID != "" {
			requireOK(t, store.MarkCaptureReceiptSaved(ctx, key, entryID))
		}
		return aid
	}
	aidA := seed("proj-a", dsA, "sess-only-a", "k-a", "entry-a", "Q-A")
	aidB := seed("proj-b", dsB, "sess-only-b", "k-b", "entry-b", "Q-B")
	seed("proj-a", dsA, "sess-shared", "k-shared-a", "entry-shared-a", "Q-Shared-A")
	seed("proj-b", dsB, "sess-shared", "k-shared-b", "entry-shared-b", "Q-Shared-B")
	aidDenied := seed("proj-denied", dsDenied, "sess-denied", "k-denied", "entry-denied", "Q-Denied")
	aidProtected := seed("ml-user-profiles", dsProtected, "sess-prof", "k-prof", "entry-prof", "Q-Prof")

	eng := &archiveStubEngine{
		items: map[string]engine.Item{
			dsA + ":doc-a":             {ID: "doc-a", Metadata: map[string]any{"source_qa_ids": []string{"entry-a"}}},
			dsB + ":doc-b":             {ID: "doc-b", Metadata: map[string]any{"source_qa_ids": []string{"entry-b"}}},
			dsDenied + ":doc-denied":   {ID: "doc-denied", Metadata: map[string]any{"source_qa_ids": []string{"entry-denied"}}},
			dsProtected + ":doc-prof":  {ID: "doc-prof", Metadata: map[string]any{"source_qa_ids": []string{"entry-prof"}}},
		},
	}
	svc := NewDefaultArchiveService(store, eng)

	// 1. session_id without project_id/project_path and without all_authorized=true fails closed with ErrInvalidArgument.
	for _, req := range []ReadArchiveRequest{
		{SessionID: "sess-only-a"},
		{SessionID: "sess-only-a", AllAuthorized: false},
		{ProjectID: "   ", SessionID: "sess-only-a"},
		{ProjectPath: " \t ", SessionID: "sess-only-a"},
	} {
		if _, err := svc.ReadArchive(ctx, agent, req); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Fatalf("unscoped session read_archive %+v returned %v, want ErrInvalidArgument", req, err)
		}
	}

	// 2. Contradictory project selector + all_authorized=true is rejected for all anchor types.
	for _, req := range []ReadArchiveRequest{
		{ProjectID: "proj-a", AllAuthorized: true, SessionID: "sess-only-a"},
		{ProjectPath: "/tmp/archive/proj-a", AllAuthorized: true, SessionID: "sess-only-a"},
		{ProjectID: "proj-a", AllAuthorized: true, ArchiveID: aidA},
		{ProjectPath: "/tmp/archive/proj-a", AllAuthorized: true, EntryID: "entry-a"},
		{ProjectID: "proj-a", AllAuthorized: true, DocumentID: "doc-a"},
	} {
		if _, err := svc.ReadArchive(ctx, agent, req); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Fatalf("contradictory read_archive %+v returned %v, want ErrInvalidArgument", req, err)
		}
	}

	// 3. Explicit project_id/project_path strictly isolates session_id and unique anchors to that single project.
	respA, err := svc.ReadArchive(ctx, agent, ReadArchiveRequest{ProjectPath: "/tmp/archive/proj-a/sub", SessionID: "sess-only-a"})
	requireOK(t, err)
	if respA.ProjectID != "proj-a" || len(respA.Messages) != 1 || respA.Messages[0].ArchiveID != aidA {
		t.Fatalf("explicit project_path session read = %+v", respA)
	}
	for _, cross := range []ReadArchiveRequest{
		{ProjectID: "proj-a", SessionID: "sess-only-b"},
		{ProjectID: "proj-a", ArchiveID: aidB},
		{ProjectID: "proj-a", EntryID: "entry-b"},
		{ProjectID: "proj-a", DocumentID: "doc-b"},
	} {
		if _, err := svc.ReadArchive(ctx, agent, cross); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("cross-project read_archive %+v returned %v, want ErrNotFound", cross, err)
		}
	}

	// 4. session_id with explicit all_authorized=true resolves unique authorized sessions, rejects cross-project session collision, and never reads denied/protected sessions.
	respB, err := svc.ReadArchive(ctx, agent, ReadArchiveRequest{AllAuthorized: true, SessionID: "sess-only-b"})
	requireOK(t, err)
	if respB.ProjectID != "proj-b" || len(respB.Messages) != 1 || respB.Messages[0].ArchiveID != aidB {
		t.Fatalf("all_authorized unique session read = %+v", respB)
	}
	if _, err := svc.ReadArchive(ctx, agent, ReadArchiveRequest{AllAuthorized: true, SessionID: "sess-shared"}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("colliding session_id across two authorized projects returned %v, want ErrForbidden", err)
	}
	for _, forbiddenSess := range []string{"sess-denied", "sess-prof", "sess-missing"} {
		if _, err := svc.ReadArchive(ctx, agent, ReadArchiveRequest{AllAuthorized: true, SessionID: forbiddenSess}); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("all_authorized session_id=%s returned %v, want identical ErrNotFound", forbiddenSess, err)
		}
	}

	// 5. Unique provenance anchors (archive_id/entry_id/document_id) without project selector resolve authorized targets and preserve identical ErrNotFound anti-probing.
	for _, tc := range []struct {
		name string
		req  ReadArchiveRequest
	}{
		{"archive_id", ReadArchiveRequest{ArchiveID: aidB}},
		{"entry_id", ReadArchiveRequest{EntryID: "entry-b"}},
		{"document_id", ReadArchiveRequest{DocumentID: "doc-b"}},
	} {
		got, err := svc.ReadArchive(ctx, agent, tc.req)
		requireOK(t, err)
		if got.ProjectID != "proj-b" || len(got.Messages) != 1 || got.Messages[0].ArchiveID != aidB {
			t.Fatalf("unique anchor %s = %+v, want proj-b/%s", tc.name, got, aidB)
		}
	}
	for _, probe := range []ReadArchiveRequest{
		{ArchiveID: aidDenied},
		{ArchiveID: aidProtected},
		{ArchiveID: "999999"},
		{EntryID: "entry-denied"},
		{EntryID: "entry-prof"},
		{EntryID: "entry-missing"},
		{DocumentID: "doc-denied"},
		{DocumentID: "doc-prof"},
		{DocumentID: "doc-missing"},
	} {
		if _, err := svc.ReadArchive(ctx, agent, probe); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("anti-probing anchor %+v returned %v, want identical ErrNotFound", probe, err)
		}
	}

	// 6. Wire-level check: unscoped session_id returns JSON-RPC -32602 and schema advertises all_authorized.
	h := newTestServer(t, Config{Store: store, Engine: eng})
	badSession := rpc(t, h, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read_archive","arguments":{"session_id":"sess-only-a"}}}`)
	if badSession.Error == nil || badSession.Error.Code != -32602 {
		t.Fatalf("wire unscoped session_id returned %+v, want -32602", badSession)
	}
	listReply := rpc(t, h, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	list := decodeTestJSON[struct{ Tools []toolDefinition }](t, listReply.Result)
	foundArchive := false
	for _, tool := range list.Tools {
		if tool.Name != "read_archive" {
			continue
		}
		props, _ := tool.InputSchema["properties"].(map[string]any)
		allProp, _ := props["all_authorized"].(map[string]any)
		if allProp["type"] != "boolean" || allProp["default"] != false {
			t.Fatalf("read_archive schema missing all_authorized boolean: %+v", tool)
		}
		foundArchive = true
	}
	if !foundArchive {
		t.Fatal("read_archive tool missing from tools/list")
	}
}
