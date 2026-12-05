package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"

	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/gateway/mcp"
)

func TestVerifyAuthorizedSessionIgnoresRemovedProjectResidualsAndStillBlocksActiveConflict(t *testing.T) {
	s, store, fake := testServer(t, nil)
	ctx := context.Background()

	// Seed a capture receipt + inbox row on original project "p" (dataset "ds") for session "sess-reused".
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain","capture":true}`, 200)
	agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"sess-reused","message_id":"m1","kind":"capture_qa",
		"content":{"question":"old question","answer":"old answer"}
	}`, http.StatusAccepted)

	// Remove project "p" (leaves historical capture_receipts & cancelled capture_inbox for ds).
	manage(t, s, "DELETE", "/api/projects/p", "", http.StatusNoContent)

	// Recreate project with the same name and a brand-new dataset_id.
	created := decodeResponse[projectView](t, manage(t, s, "POST", "/api/projects", `{"id":"p-new","name":"Project","dataset_id":"ds-new"}`, http.StatusCreated))
	if created.DatasetID != "ds-new" {
		t.Fatalf("unexpected recreated dataset_id: %+v", created)
	}
	manage(t, s, "PUT", "/api/projects/p-new/acl/agent", `{"access":"maintain","capture":true}`, 200)

	// Record a new session binding for "sess-reused" on p-new and verify:
	// 1. verifyAuthorizedSession degrades to sessionOwnershipUnknown (NOT Conflict, NOT Authorized)
	//    so normal recall succeeds without leaking old dataset session context from cache.db.
	must(t, store.UpsertSessionBinding(ctx, sessionBindingKey("agent", "sess-reused"), "p-new", 200))
	fake.hits = []engine.SearchHit{{DatasetID: "ds-new", DocumentID: "doc-new", Title: "New"}}

	ownership, _ := s.verifyAuthorizedSession(ctx, domain.Agent{ID: "agent"}, "sess-reused", []engine.Scope{{DatasetID: "ds-new"}}, "common")
	if ownership != sessionOwnershipUnknown {
		t.Fatalf("recreated project reusing old session_id must degrade to sessionOwnershipUnknown (not Conflict or Authorized); got %v", ownership)
	}
	recallResp := agentRequest(t, s, "/recall", `{"project_id":"p-new","session_id":"sess-reused","query":"new","include_session_context":true}`, http.StatusOK)
	if recallResp["ok"] != true {
		t.Fatalf("ordinary recall after project recreate failed: %+v", recallResp)
	}
	if len(fake.search) == 0 || fake.search[len(fake.search)-1].Filters.SessionID != "" || fake.search[len(fake.search)-1].Filters.IncludeSessionContext {
		t.Fatalf("recreated project must not pass ambiguous SessionID/IncludeSessionContext to engine: %+v", fake.search)
	}

	// Reconnecting with the ORIGINAL dataset_id "ds" (on a clean session without a conflicting active binding)
	// restores sessionOwnershipAuthorized.
	_, _, err := store.ReserveCaptureReceipt(ctx, domain.CaptureReceipt{
		CaptureKey: "ck-reconn", UserID: "agent", DatasetID: "ds", SessionID: "sess-reconn",
		MessageID: "m-reconn", PayloadSHA256: "sha-reconn", EntryType: "capture_qa",
	})
	must(t, err)
	reconnOwnership, _ := s.verifyAuthorizedSession(ctx, domain.Agent{ID: "agent"}, "sess-reconn", []engine.Scope{{DatasetID: "ds"}}, "common")
	if reconnOwnership != sessionOwnershipAuthorized {
		t.Fatalf("reconnected original dataset must restore sessionOwnershipAuthorized; got %v", reconnOwnership)
	}

	// Active unauthorized project's dataset_id AND code_dataset_id must both trigger sessionOwnershipConflict.
	must(t, store.UpsertProject(ctx, domain.Project{ID: "p-other", Name: "Other", DatasetID: "ds-other", CodeDatasetID: "ds-other-code"}))
	_, _, err = store.ReserveCaptureReceipt(ctx, domain.CaptureReceipt{
		CaptureKey: "ck-other", UserID: "agent", DatasetID: "ds-other", SessionID: "sess-conflict",
		MessageID: "m-other", PayloadSHA256: "sha-other", EntryType: "capture_qa",
	})
	must(t, err)
	_, _, err = store.ReserveCaptureReceipt(ctx, domain.CaptureReceipt{
		CaptureKey: "ck-other-code", UserID: "agent", DatasetID: "ds-other-code", SessionID: "sess-code-conflict",
		MessageID: "m-code", PayloadSHA256: "sha-code", EntryType: "capture_qa",
	})
	must(t, err)

	conflictOwnership, _ := s.verifyAuthorizedSession(ctx, domain.Agent{ID: "agent"}, "sess-conflict", []engine.Scope{{DatasetID: "ds-new"}}, "common")
	if conflictOwnership != sessionOwnershipConflict {
		t.Fatalf("active unauthorized project session must still return sessionOwnershipConflict; got %v", conflictOwnership)
	}
	codeConflictOwnership, _ := s.verifyAuthorizedSession(ctx, domain.Agent{ID: "agent"}, "sess-code-conflict", []engine.Scope{{DatasetID: "ds-new"}}, "common")
	if codeConflictOwnership != sessionOwnershipConflict {
		t.Fatalf("active unauthorized project code_dataset_id session must return sessionOwnershipConflict; got %v", codeConflictOwnership)
	}
}

func TestCreateProjectNormalizesUUIDAndRejectsAlternateFormatDuplicate(t *testing.T) {
	s, _, _ := testServer(t, nil)
	created := decodeResponse[projectView](t, manage(t, s, "POST", "/api/projects",
		`{"id":"p-uuid","name":"UUID","dataset_id":"{11111111-2222-3333-4444-555566667777}","code_dataset_id":"urn:uuid:AAAAAAAA-BBBB-CCCC-DDDD-EEEEEEEEEEEE"}`,
		http.StatusCreated))
	if created.DatasetID != "11111111-2222-3333-4444-555566667777" || created.CodeDatasetID != "" {
		t.Fatalf("UUIDs were not normalized: dataset=%q code=%q", created.DatasetID, created.CodeDatasetID)
	}
	manage(t, s, "POST", "/api/projects",
		`{"id":"p-uuid-dup","name":"Dup","dataset_id":"11111111222233334444555566667777"}`,
		http.StatusConflict)
}

func TestRemovedCogneeImportedSessionTombstoneIsolation(t *testing.T) {
	s, store, _ := testServer(t, nil)
	ctx := context.Background()

	// Seed an imported catalog_session on project "p" ("ds") with NO capture_receipts / capture_inbox rows.
	must(t, store.UpsertCatalogSession(ctx, domain.CatalogSession{
		DatasetID: "ds", UserID: "u1", SessionID: "sess-imported", Status: "active",
	}))
	// Remove project "p" -> must tombstone ("ds", "sess-imported") in removed_session_owners.
	manage(t, s, "DELETE", "/api/projects/p", "", http.StatusNoContent)

	// Recreate with a NEW dataset_id "ds-new" and bind "sess-imported" -> must degrade to sessionOwnershipUnknown.
	manage(t, s, "POST", "/api/projects", `{"id":"p-new","name":"Project","dataset_id":"ds-new"}`, http.StatusCreated)
	must(t, store.UpsertSessionBinding(ctx, sessionBindingKey("agent", "sess-imported"), "p-new", 100))
	ownership, _ := s.verifyAuthorizedSession(ctx, domain.Agent{ID: "agent"}, "sess-imported", []engine.Scope{{DatasetID: "ds-new"}}, "common")
	if ownership != sessionOwnershipUnknown {
		t.Fatalf("imported session reused in recreated project must degrade to sessionOwnershipUnknown, got %v", ownership)
	}

	// Reconnect original dataset "ds" -> tombstone cleared, and session in "ds" restores Authorized.
	manage(t, s, "DELETE", "/api/projects/p-new", "", http.StatusNoContent)
	manage(t, s, "POST", "/api/projects", `{"id":"p-reconn","name":"Project","dataset_id":"ds"}`, http.StatusCreated)
	must(t, store.UpsertCatalogSession(ctx, domain.CatalogSession{
		DatasetID: "ds", UserID: "u1", SessionID: "sess-imported", Status: "active",
	}))
	reconnOwnership, _ := s.verifyAuthorizedSession(ctx, domain.Agent{ID: "agent"}, "sess-imported", []engine.Scope{{DatasetID: "ds"}}, "common")
	if reconnOwnership != sessionOwnershipAuthorized {
		t.Fatalf("reconnected original dataset must restore sessionOwnershipAuthorized, got %v", reconnOwnership)
	}
}

func TestDeleteProjectRetainsBindingOnlyOwnersAcrossDatasetReconnect(t *testing.T) {
	for _, kind := range []string{"plain", "agent tuple"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			s, store, fake := testServer(t, nil)
			project, err := store.GetProject(ctx, "p")
			must(t, err)
			project.CodeDatasetID = "code-ds"
			must(t, store.UpsertProject(ctx, project))
			key := func(session string) string {
				if kind == "plain" {
					return session
				}
				return sessionBindingKey("agent", session)
			}
			must(t, store.UpsertSessionBinding(ctx, key("same-session"), "p", 10))
			must(t, store.UpsertSessionBinding(ctx, key("original-only"), "p", 11))
			manage(t, s, "DELETE", "/api/projects/p", "", http.StatusNoContent)

			manage(t, s, "POST", "/api/projects", `{"id":"new","name":"New","dataset_id":"new-ds"}`, http.StatusCreated)
			manage(t, s, "PUT", "/api/projects/new/acl/agent", `{"access":"maintain"}`, http.StatusOK)
			must(t, store.UpsertSessionBinding(ctx, key("same-session"), "new", 20))
			fake.hits = []engine.SearchHit{{DatasetID: "new-ds", DocumentID: "new-doc", Title: "New"}}
			reply := agentRequest(t, s, "/recall", `{"project_id":"new","session_id":"same-session","query":"ordinary recall","include_session_context":true}`, http.StatusOK)
			if reply["ok"] != true || len(fake.search) != 1 {
				t.Fatalf("ordinary recall was not available: %+v", reply)
			}
			if filter := fake.search[0].Filters; filter.SessionID != "" || filter.IncludeSessionContext {
				t.Fatalf("different dataset recalled session context: %+v", filter)
			}
			var main, fabricatedCode int
			must(t, store.DB().QueryRow(`SELECT
				COALESCE(SUM(dataset_id='ds'),0),COALESCE(SUM(dataset_id='code-ds'),0) FROM conversation
				WHERE record_kind IN ('removed_owner','removed_binding') AND session_id IN ('same-session','original-only')`).Scan(&main, &fabricatedCode))
			if main != 2 || fabricatedCode != 0 {
				t.Fatalf("binding-only evidence: original=%d code=%d", main, fabricatedCode)
			}

			manage(t, s, "DELETE", "/api/projects/new", "", http.StatusNoContent)
			manage(t, s, "POST", "/api/projects", `{"id":"reconnect","name":"Reconnect","dataset_id":"ds"}`, http.StatusCreated)
			manage(t, s, "PUT", "/api/projects/reconnect/acl/agent", `{"access":"maintain"}`, http.StatusOK)
			must(t, store.UpsertSessionBinding(ctx, key("same-session"), "reconnect", 30))
			fake.hits = []engine.SearchHit{{DatasetID: "ds", DocumentID: "original-doc", Title: "Original"}}
			agentRequest(t, s, "/recall", `{"project_id":"reconnect","session_id":"same-session","query":"reconnected","purpose":"compact_restore","include_session_context":true}`, http.StatusOK)
			if filter := fake.search[len(fake.search)-1].Filters; filter.SessionID != "same-session" || !filter.IncludeSessionContext {
				t.Fatalf("original dataset lost session context on reconnect: %+v", filter)
			}
			must(t, store.DB().QueryRow(`SELECT count(*) FROM conversation WHERE record_kind IN ('removed_owner','removed_binding') AND dataset_id='ds'`).Scan(&main))
			if main != 0 {
				t.Fatalf("original dataset reconnect retained %d removed owners", main)
			}
		})
	}
}

func TestDeleteProjectKeepsConflictWithOtherLiveSessionEvidence(t *testing.T) {
	for _, evidence := range []string{"catalog", "capture", "capture dataset alias"} {
		t.Run(evidence, func(t *testing.T) {
			ctx := context.Background()
			s, store, fake := testServer(t, nil)
			must(t, store.UpsertSessionBinding(ctx, sessionBindingKey("agent", "live-overlap"), "p", 10))
			manage(t, s, "POST", "/api/projects", `{"id":"other","name":"Other","dataset_id":"12345678-1234-1234-abcd-123456789abc"}`, http.StatusCreated)
			manage(t, s, "PUT", "/api/projects/other/acl/agent", `{"access":"maintain"}`, http.StatusOK)
			if evidence == "catalog" {
				must(t, store.UpsertCatalogSession(ctx, domain.CatalogSession{DatasetID: "12345678-1234-1234-abcd-123456789abc", SessionID: "live-overlap"}))
			} else {
				datasetID := "12345678-1234-1234-abcd-123456789abc"
				if evidence == "capture dataset alias" {
					datasetID = "1234567812341234ABCD123456789ABC"
				}
				_, _, err := store.ReserveCaptureReceipt(ctx, domain.CaptureReceipt{
					CaptureKey: "overlap", UserID: "agent", DatasetID: datasetID, SessionID: "live-overlap",
					MessageID: "m", PayloadSHA256: "hash", EntryType: "capture_qa",
				})
				must(t, err)
			}
			scopes := []engine.Scope{{DatasetID: "12345678-1234-1234-abcd-123456789abc"}}
			agent := domain.Agent{ID: "agent"}
			if before, _ := s.verifyAuthorizedSession(ctx, agent, "live-overlap", scopes, "common"); before != sessionOwnershipConflict {
				t.Fatalf("expected the competing project binding before deletion, got %v", before)
			}
			manage(t, s, "DELETE", "/api/projects/p", "", http.StatusNoContent)
			fake.hits = []engine.SearchHit{{DatasetID: "12345678-1234-1234-abcd-123456789abc", DocumentID: "doc", Title: "Ordinary"}}
			reply := agentRequest(t, s, "/recall", `{"project_id":"other","session_id":"live-overlap","query":"ordinary recall","include_session_context":true}`, http.StatusOK)
			if reply["ok"] != true || len(fake.search) != 1 {
				t.Fatalf("ordinary recall not available: %+v", reply)
			}
			if filter := fake.search[0].Filters; filter.SessionID != "" || filter.IncludeSessionContext {
				t.Fatalf("deleting the competing project unlocked session context: %+v", filter)
			}
		})
	}
}

func TestDeleteProjectRetainsLiteralAndDecodedBindingKeyMatches(t *testing.T) {
	ctx := context.Background()
	s, store, fake := testServer(t, nil)
	raw := sessionBindingKey("agent", "decoded-session")
	must(t, store.UpsertSessionBinding(ctx, raw, "p", 10))
	manage(t, s, "DELETE", "/api/projects/p", "", http.StatusNoContent)
	var originalKeys int
	must(t, store.DB().QueryRow(`SELECT count(*) FROM conversation WHERE record_kind='removed_binding' AND dataset_id='ds' AND session_key=?`, raw).Scan(&originalKeys))
	if originalKeys != 2 {
		t.Fatalf("expected both match forms to keep the original binding key, found %d", originalKeys)
	}
	manage(t, s, "POST", "/api/projects", `{"id":"other","name":"Other","dataset_id":"other-ds"}`, http.StatusCreated)
	manage(t, s, "PUT", "/api/projects/other/acl/agent", `{"access":"maintain"}`, http.StatusOK)
	must(t, store.UpsertSessionBinding(ctx, raw, "other", 20))
	fake.hits = []engine.SearchHit{{DatasetID: "other-ds", DocumentID: "doc", Title: "Ordinary"}}
	for _, sessionID := range []string{raw, "decoded-session"} {
		body, err := json.Marshal(map[string]any{
			"project_id": "other", "session_id": sessionID, "query": "ordinary recall", "include_session_context": true,
		})
		must(t, err)
		reply := agentRequest(t, s, "/recall", string(body), http.StatusOK)
		if reply["ok"] != true || len(fake.search) == 0 {
			t.Fatalf("ordinary recall not available: %+v", reply)
		}
		if filter := fake.search[len(fake.search)-1].Filters; filter.SessionID != "" || filter.IncludeSessionContext {
			t.Fatalf("another dataset could use original binding key %q for context: %+v", sessionID, filter)
		}
	}
}

func TestDeleteProjectDoesNotTombstoneBindingOnSharedDataset(t *testing.T) {
	ctx := context.Background()
	s, store, _ := testServer(t, nil)
	must(t, store.UpsertProject(ctx, domain.Project{ID: "shared", Name: "Shared", DatasetID: "ds"}))
	must(t, store.UpsertSessionBinding(ctx, sessionBindingKey("agent", "shared-session"), "p", 10))
	manage(t, s, "DELETE", "/api/projects/p", "", http.StatusNoContent)
	var owners int
	must(t, store.DB().QueryRow(`SELECT count(*) FROM conversation WHERE record_kind IN ('removed_owner','removed_binding') AND dataset_id='ds'`).Scan(&owners))
	if owners != 0 {
		t.Fatalf("shared live dataset acquired %d removed owners", owners)
	}
}

func TestDeleteProjectDatasetIDGuardPreventsStaleRemoval(t *testing.T) {
	s, store, _ := testServer(t, nil)
	ctx := context.Background()

	// Mismatched dataset_id query param returns 409 Conflict and preserves project "p".
	manage(t, s, "DELETE", "/api/projects/p?dataset_id=other-ds", "", http.StatusConflict)
	if _, err := store.GetProject(ctx, "p"); err != nil {
		t.Fatalf("project p should remain intact after 409 conflict: %v", err)
	}
	// Matching dataset_id succeeds with 204.
	manage(t, s, "DELETE", "/api/projects/p?dataset_id=ds", "", http.StatusNoContent)
	if _, err := store.GetProject(ctx, "p"); err == nil {
		t.Fatal("project p should be deleted after matching dataset_id")
	}
}

func TestConcurrentSessionEndAndDeleteProjectNoOrphanFlush(t *testing.T) {
	s, store, _ := testServer(t, nil)
	ctx := context.Background()
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain","capture":true}`, 200)

	// Seed a saved trace receipt so sessionNeedsConsolidation returns true.
	_, _, err := store.ReserveCaptureReceipt(ctx, domain.CaptureReceipt{
		CaptureKey: "ck-trace", UserID: "agent", DatasetID: "ds", SessionID: "sess-race",
		MessageID: "m1", PayloadSHA256: "sha1", EntryType: "capture_trace",
	})
	must(t, err)
	must(t, store.MarkCaptureReceiptSaved(ctx, "ck-trace", "entry-1"))

	var wg sync.WaitGroup
	start := make(chan struct{})
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		req := httptest.NewRequest(http.MethodPost, "/session-end", strings.NewReader(`{"project_id":"p","session_id":"sess-race"}`))
		req.Header.Set("Authorization", "Bearer "+testAgent)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusAccepted && rec.Code != http.StatusForbidden && rec.Code != http.StatusNotFound {
			t.Errorf("unexpected /session-end status %d: %s", rec.Code, rec.Body.String())
		}
	}()
	go func() {
		defer wg.Done()
		<-start
		manage(t, s, "DELETE", "/api/projects/p", "", http.StatusNoContent)
	}()
	close(start)
	wg.Wait()

	// After DeleteProject completes, there must be ZERO pending session_flush_jobs for project "p".
	pendingFlushes, err := store.ListSessionFlushJobs(ctx, "p", "pending", 10)
	must(t, err)
	if len(pendingFlushes) != 0 {
		t.Fatalf("orphan pending flush jobs remained after DeleteProject: %+v", pendingFlushes)
	}
}

type reconnectProjector struct {
	calls atomic.Int32
}

func (p *reconnectProjector) SnapshotCatalog(_ context.Context, targets []engine.CatalogDatasetTarget, _ engine.CatalogSnapshotOptions) (*engine.CatalogSnapshot, error) {
	p.calls.Add(1)
	datasets := make([]engine.CatalogDatasetSnapshot, 0, len(targets))
	for _, target := range targets {
		if target.DatasetID == "ds-reconnected" {
			datasets = append(datasets, engine.CatalogDatasetSnapshot{
				DatasetID: target.DatasetID,
				Exists:    true,
				Docs: []engine.CatalogSnapshotDoc{{
					DatasetID:     target.DatasetID,
					DocID:         "restored-doc",
					Kind:          "knowledge",
					IsKnowledge:   true,
					DocName:       "Restored",
					EffectiveDate: "2026-11-27",
				}},
			})
		}
	}
	return &engine.CatalogSnapshot{Datasets: datasets}, nil
}

func (p *reconnectProjector) ReadLocalBody(_ context.Context, _ engine.LocalBodyRef) (string, error) {
	return "", engine.ErrNotFound
}

type wave3aRecordingProjector struct {
	err    error
	calls  []wave3aSnapshotCall
	onCall func(targets []engine.CatalogDatasetTarget, opts engine.CatalogSnapshotOptions) (*engine.CatalogSnapshot, error)
}

type wave3aSnapshotCall struct {
	targets      []engine.CatalogDatasetTarget
	sessionsOnly bool
}

func (p *wave3aRecordingProjector) SnapshotCatalog(_ context.Context, targets []engine.CatalogDatasetTarget, opts engine.CatalogSnapshotOptions) (*engine.CatalogSnapshot, error) {
	p.calls = append(p.calls, wave3aSnapshotCall{targets: append([]engine.CatalogDatasetTarget(nil), targets...), sessionsOnly: opts.SessionsOnly})
	if p.onCall != nil {
		return p.onCall(targets, opts)
	}
	if p.err != nil {
		return nil, p.err
	}
	return &engine.CatalogSnapshot{}, nil
}

func (p *wave3aRecordingProjector) ReadLocalBody(context.Context, engine.LocalBodyRef) (string, error) {
	return "", engine.ErrNotFound
}

func claimCatalogTrace(t *testing.T, s *Server, store *domain.Store) domain.CaptureInboxItem {
	t.Helper()
	enableToolEvidence(t, store)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, http.StatusOK)
	reply := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-trace-fence","message_id":"m-trace","kind":"capture_trace",
		"content":{"origin_function":"apply_patch"}
	}`, http.StatusAccepted)
	item, err := store.ClaimNextInboxItem(context.Background())
	must(t, err)
	if item.ID != reply["inbox_id"].(string) {
		t.Fatalf("claimed another inbox item: %q", item.ID)
	}
	return item
}

func TestMCPRememberRejectsRemovedProjectWithForbidden(t *testing.T) {
	ctx := context.Background()
	eng := &mcpFastPathEngine{fakeEngine: newFakeEngine()}
	srv, store, _, _ := setupMCPGateway(t, true, eng)
	proj, err := store.GetProject(ctx, "p")
	must(t, err)
	agent, err := store.GetAgent(ctx, "agent-a")
	must(t, err)

	// Remove the project before calling Remember.
	must(t, store.DeleteProject(ctx, "p"))

	svc := srv.MCPRememberService()
	_, err = svc.Remember(ctx, mcp.RememberRequest{
		Agent: agent, Project: proj, UserID: agent.PrincipalID, ReceiptUser: agent.PrincipalID,
		Kind: engine.IngestKindDocument, Content: "late remember", IdempotencyKey: "late-key",
	})
	if !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("Remember on removed project err = %v, want ErrForbidden", err)
	}
}

type discoverableProjector struct {
	wave3aRecordingProjector
	datasets []engine.DiscoveredDataset
}

func (d *discoverableProjector) DiscoverDatasets(context.Context) ([]engine.DiscoveredDataset, error) {
	return d.datasets, nil
}

func TestR1MCPRememberRejectsDowngradedACLInLock(t *testing.T) {
	ctx := context.Background()
	eng := &mcpFastPathEngine{fakeEngine: newFakeEngine()}
	srv, store, _, _ := setupMCPGateway(t, true, eng)
	proj, err := store.GetProject(ctx, "p")
	must(t, err)
	agent, err := store.GetAgent(ctx, "agent-a")
	must(t, err)

	// Downgrade agent-a from maintain to read.
	read := domain.AccessRead
	must(t, store.SetACLOverride(ctx, domain.ACLOverride{TargetKind: "project", TargetID: "p", AgentID: "agent-a", Access: &read}))

	_, err = srv.MCPRememberService().Remember(ctx, mcp.RememberRequest{
		Agent: agent, Project: proj, UserID: agent.PrincipalID, ReceiptUser: agent.PrincipalID,
		Kind: engine.IngestKindDocument, Content: "denied after downgrade", IdempotencyKey: "downgraded-key",
	})
	if !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("Remember after ACL downgrade err = %v, want ErrForbidden", err)
	}
}
