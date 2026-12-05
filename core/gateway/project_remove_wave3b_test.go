package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

func TestProjectReconnectTriggersCatalogSync(t *testing.T) {
	proj := &reconnectProjector{}
	s, _, _ := testServer(t, func(c *Config) {
		c.Projector = proj
	})

	// Creating a brand-new project (empty dataset_id) does NOT need reconnect sync.
	manage(t, s, "POST", "/api/projects", `{"id":"fresh","name":"Fresh"}`, http.StatusCreated)
	if got := proj.calls.Load(); got != 0 {
		t.Fatalf("fresh project creation should not call SyncCatalog, got %d", got)
	}

	// Reconnecting an existing dataset_id triggers best-effort SyncCatalog and surfaces restored docs immediately.
	view := decodeResponse[projectView](t, manage(t, s, "POST", "/api/projects", `{"id":"reconn","name":"Reconnected","dataset_id":"ds-reconnected"}`, http.StatusCreated))
	if got := proj.calls.Load(); got != 1 {
		t.Fatalf("expected 1 SyncCatalog call on reconnect, got %d", got)
	}
	if view.KnowledgeCount != 1 {
		t.Fatalf("expected restored KnowledgeCount=1 immediately after reconnect, got %+v", view)
	}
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

func TestCatalogPublishFailureRetriesWithZeroLLMCalls(t *testing.T) {
	snapshot := func(docID string) func([]engine.CatalogDatasetTarget, engine.CatalogSnapshotOptions) (*engine.CatalogSnapshot, error) {
		return func(targets []engine.CatalogDatasetTarget, _ engine.CatalogSnapshotOptions) (*engine.CatalogSnapshot, error) {
			ds := targets[0].DatasetID
			return &engine.CatalogSnapshot{Datasets: []engine.CatalogDatasetSnapshot{{
				DatasetID: ds, Exists: true,
				Docs: []engine.CatalogSnapshotDoc{{DatasetID: ds, DocID: docID, Kind: "knowledge", IsKnowledge: true, DocLabel: docID}},
			}}}, nil
		}
	}
	proj := &wave3aRecordingProjector{onCall: snapshot("previous-doc")}
	s, store, fake := testServer(t, func(cfg *Config) {
		cfg.Projector = proj
	})
	ctx := context.Background()
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	_, err := s.SyncDatasetCatalog(ctx, "ds")
	must(t, err)
	type knowledgePage struct {
		Items   []catalogItem `json:"items"`
		Version string        `json:"catalog_version"`
	}
	page := func() knowledgePage {
		return decodeResponse[knowledgePage](t, manage(t, s, "GET", "/api/knowledge?project_id=p", "", http.StatusOK))
	}
	original := page()
	if len(original.Items) != 1 || original.Items[0].DocID != "previous-doc" || original.Version == "" {
		t.Fatalf("initial snapshot not visible through knowledge list: %+v", original)
	}
	proj.onCall = nil
	proj.err = errors.New("cognee sqlite temporarily busy")

	// Enqueue a capture_qa item.
	resp := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"sess-pub-fail","message_id":"m-pub-1","kind":"capture_qa",
		"content":{"question":"why did publish fail?","answer":"sqlite busy"}
	}`, http.StatusAccepted)
	inboxID := resp["inbox_id"].(string)

	// ProcessOnce: Ingest + Extract succeed, catalog publish fails.
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked {
		t.Fatal("expected QA item to be processed")
	}
	if len(fake.ingest) != 1 || len(fake.extract) != 1 {
		t.Fatalf("expected 1 ingest + 1 extract, got ingest=%d extract=%d", len(fake.ingest), len(fake.extract))
	}

	// Inbox item must be marked succeeded (NOT failed) so LLM is never re-invoked.
	item, err := store.GetInboxItem(ctx, inboxID)
	must(t, err)
	if item.Status != "succeeded" {
		t.Fatalf("inbox item status = %q, want succeeded", item.Status)
	}

	// InboxSummary must expose independent catalog publish failure.
	summary, err := s.Inbox().Summary(ctx, "p")
	must(t, err)
	if summary.Failed != 0 || summary.CatalogPublishFailed != 1 || summary.CatalogPublishError == "" || summary.CatalogPublishErrorAt == "" {
		t.Fatalf("summary = %+v, want failed=0 catalog_publish_failed=1", summary)
	}
	globalSummary, err := s.Inbox().Summary(ctx, "")
	must(t, err)
	if globalSummary.CatalogPublishFailed != 1 {
		t.Fatalf("global summary = %+v, want catalog_publish_failed=1", globalSummary)
	}

	visible := page()
	if len(visible.Items) != 1 || visible.Items[0].DocID != "previous-doc" || visible.Version != original.Version {
		t.Fatalf("failed publication changed the visible snapshot: %+v", visible)
	}

	// Clear projector error and retry via POST /api/projects/p/retry -> ZERO LLM calls!
	proj.err, proj.onCall = nil, snapshot("replacement-doc")
	retryResp := decodeResponse[map[string]any](t, manage(t, s, "POST", "/api/projects/p/retry", "", http.StatusOK))
	if retryResp["retried_count"] != float64(1) {
		t.Fatalf("retryResp = %+v, want retried_count=1", retryResp)
	}
	if len(fake.ingest) != 1 || len(fake.extract) != 1 {
		t.Fatalf("catalog publish retry must NOT re-run Ingest or Extract: ingest=%d extract=%d", len(fake.ingest), len(fake.extract))
	}
	summaryAfter, err := s.Inbox().Summary(ctx, "p")
	must(t, err)
	if summaryAfter.CatalogPublishFailed != 0 || summaryAfter.CatalogPublishError != "" {
		t.Fatalf("summary after retry = %+v, want catalog_publish_failed=0", summaryAfter)
	}
	replacement := page()
	if len(replacement.Items) != 1 || replacement.Items[0].DocID != "replacement-doc" || replacement.Version == original.Version {
		t.Fatalf("retry did not publish the replacement snapshot: %+v", replacement)
	}
}

func TestCatalogNewRequestSurvivesFailedGatewayRefresh(t *testing.T) {
	for _, path := range []string{"worker", "manual retry", "inbox completion"} {
		t.Run(path, func(t *testing.T) {
			ctx := context.Background()
			proj := &wave3aRecordingProjector{}
			s, store, fake := testServer(t, func(cfg *Config) { cfg.Projector = proj })
			must(t, store.MarkCatalogPublishPending(ctx, "ds", "p"))
			old, err := store.GetCatalogPublishState(ctx, "ds")
			must(t, err)
			proj.onCall = func(_ []engine.CatalogDatasetTarget, _ engine.CatalogSnapshotOptions) (*engine.CatalogSnapshot, error) {
				if err := store.MarkCatalogPublishPending(ctx, "ds", "p"); err != nil {
					return nil, err
				}
				// Force equal clock timestamps, as can happen on two requests in the
				// same clock tick. A request owns its state by identity.
				if _, err := store.DB().ExecContext(ctx, `UPDATE catalog SET publish_updated_at=? WHERE dataset_id='ds'`, old.UpdatedAt); err != nil {
					return nil, err
				}
				return nil, errors.New("older snapshot failed")
			}

			switch path {
			case "worker":
				worked, err := s.Inbox().ProcessOnce(ctx)
				must(t, err)
				if !worked {
					t.Fatal("expected the older request to be attempted")
				}
			case "manual retry":
				if _, err := s.Inbox().RetryFailed(ctx, "p"); err == nil {
					t.Fatal("manual retry did not report the snapshot error")
				}
			case "inbox completion":
				manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, http.StatusOK)
				reply := agentRequest(t, s, "/ingest", `{
					"project_id":"p","session_id":"sess-new-catalog","message_id":"m","kind":"capture_qa",
					"content":{"question":"which request was published?","answer":"the older one failed"}
				}`, http.StatusAccepted)
				item, err := store.ClaimNextInboxItem(ctx)
				must(t, err)
				if item.ID != reply["inbox_id"].(string) {
					t.Fatalf("claimed wrong inbox item: %q", item.ID)
				}
				worked, err := s.Inbox().finishInboxItem(ctx, item, false)
				must(t, err)
				if !worked || len(fake.extract) != 1 {
					t.Fatalf("expected one extraction and inbox completion: worked=%v extracts=%d", worked, len(fake.extract))
				}
				item, err = store.GetInboxItem(ctx, item.ID)
				must(t, err)
				if item.Status != "succeeded" {
					t.Fatalf("inbox status after catalog failure = %q", item.Status)
				}
			}
			next, err := store.NextPendingCatalogPublishExcludingDatasets(ctx, nil)
			must(t, err)
			if next.DatasetID != "ds" || next.Attempts != old.Attempts || next.LastError != old.LastError {
				t.Fatalf("older error changed the newer ready request: %+v", next)
			}
			proj.onCall = nil
			retried, err := s.Inbox().RetryFailed(ctx, "p")
			must(t, err)
			if !slices.Equal(retried, []string{"catalog:ds"}) {
				t.Fatalf("new request was not retryable: %v", retried)
			}
			current, err := store.GetCatalogPublishState(ctx, "ds")
			must(t, err)
			if current.Status != "ok" || current.LastError != "" {
				t.Fatalf("new request did not settle successfully: %+v", current)
			}
		})
	}
}

func TestCatalogPendingRequestSurvivesOlderGatewaySnapshot(t *testing.T) {
	ctx := context.Background()
	proj := &wave3aRecordingProjector{}
	s, store, _ := testServer(t, func(cfg *Config) { cfg.Projector = proj })
	proj.onCall = func(targets []engine.CatalogDatasetTarget, _ engine.CatalogSnapshotOptions) (*engine.CatalogSnapshot, error) {
		ds := targets[0].DatasetID
		// The gateway recorded the snapshot start before calling the projector.
		if err := store.MarkCatalogPublishPending(ctx, ds, "p"); err != nil {
			return nil, err
		}
		return &engine.CatalogSnapshot{Datasets: []engine.CatalogDatasetSnapshot{{
			DatasetID: ds, Exists: true,
			Docs: []engine.CatalogSnapshotDoc{{DatasetID: ds, DocID: "visible-doc", Kind: "knowledge", IsKnowledge: true}},
		}}}, nil
	}

	_, err := s.SyncDatasetCatalog(ctx, "ds")
	must(t, err)
	publish, err := store.GetCatalogPublishState(ctx, "ds")
	must(t, err)
	snapshot, err := store.GetCatalogSyncState(ctx, "ds")
	must(t, err)
	if publish.Status != "pending" || snapshot.CatalogVersion == "" || snapshot.KnowledgeCount != 1 {
		t.Fatalf("older snapshot must update the visible catalog and preserve the newer request: snapshot=%+v publish=%+v", snapshot, publish)
	}
}

func TestCatalogFullRefreshPreservesRequestsForOmittedManagedDataset(t *testing.T) {
	ctx := context.Background()
	proj := &wave3aRecordingProjector{}
	s, store, _ := testServer(t, func(cfg *Config) { cfg.Projector = proj })
	must(t, store.UpsertProject(ctx, domain.Project{ID: "p-extra", Name: "Extra", DatasetID: "ds-extra"}))
	proj.onCall = func(_ []engine.CatalogDatasetTarget, _ engine.CatalogSnapshotOptions) (*engine.CatalogSnapshot, error) {
		if err := store.MarkCatalogPublishPending(ctx, "ds-extra", "p-extra"); err != nil {
			return nil, err
		}
		return &engine.CatalogSnapshot{Datasets: []engine.CatalogDatasetSnapshot{{DatasetID: "ds", Exists: true}}}, nil
	}

	_, err := s.SyncCatalog(ctx)
	must(t, err)
	next, err := store.NextPendingCatalogPublishExcludingDatasets(ctx, nil)
	must(t, err)
	if next.DatasetID != "ds-extra" {
		t.Fatalf("omitted managed dataset lost its request: %+v", next)
	}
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

func TestCatalogShutdownBeforeAttemptRetainsPendingWork(t *testing.T) {
	for _, name := range []string{"no request", "existing request"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			proj := &wave3aRecordingProjector{}
			s, store, _ := testServer(t, func(cfg *Config) { cfg.Projector = proj })
			item := claimCatalogTrace(t, s, store)
			var previous string
			if name == "existing request" {
				must(t, store.MarkCatalogPublishPending(ctx, "ds", "p"))
				must(t, store.DB().QueryRow(`SELECT publish_revision FROM catalog WHERE dataset_id='ds'`).Scan(&previous))
			}
			worker := s.Inbox()
			worker.mu.Lock()
			worker.run = &inboxRun{stopping: true, done: make(chan struct{})}
			worker.mu.Unlock()
			defer func() {
				worker.mu.Lock()
				worker.run = nil
				worker.mu.Unlock()
			}()
			release := sync.OnceFunc(s.catalogSync.lockDataset("ds"))
			defer release()
			run, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := worker.finishInboxItem(run, item, true)
				done <- err
			}()
			ticker := time.NewTicker(time.Millisecond)
			defer ticker.Stop()
			for {
				receipt, err := store.GetCaptureReceipt(ctx, item.CaptureKey)
				must(t, err)
				if receipt.Status == "saved" {
					break
				}
				select {
				case err := <-done:
					t.Fatalf("worker stopped before saving: %v", err)
				case <-run.Done():
					t.Fatal("worker did not save the trace")
				case <-ticker.C:
				}
			}
			cancel()
			release()
			select {
			case err := <-done:
				must(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("worker did not settle the accepted message on shutdown")
			}
			if len(proj.calls) != 0 {
				t.Fatal("projection started before the attempt could be claimed")
			}
			saved, err := store.GetInboxItem(ctx, item.ID)
			must(t, err)
			pending, err := store.NextPendingCatalogPublishExcludingDatasets(ctx, nil)
			must(t, err)
			if saved.Status != "succeeded" || pending.DatasetID != "ds" {
				t.Fatalf("accepted trace state=%q pending=%+v", saved.Status, pending)
			}
			var current string
			must(t, store.DB().QueryRow(`SELECT publish_revision FROM catalog WHERE dataset_id='ds'`).Scan(&current))
			if previous != "" && current != previous {
				t.Fatalf("shutdown replaced an existing pending identity: %q → %q", previous, current)
			}
		})
	}
}

func TestCatalogSessionsFailurePreservesQueuedFullRefresh(t *testing.T) {
	ctx := context.Background()
	proj := &wave3aRecordingProjector{
		onCall: func(_ []engine.CatalogDatasetTarget, opts engine.CatalogSnapshotOptions) (*engine.CatalogSnapshot, error) {
			if opts.SessionsOnly {
				return nil, errors.New("sessions-only snapshot failed")
			}
			return &engine.CatalogSnapshot{}, nil
		},
	}
	s, store, fake := testServer(t, func(cfg *Config) { cfg.Projector = proj })
	item := claimCatalogTrace(t, s, store)
	must(t, store.MarkCatalogPublishPending(ctx, "ds", "p"))
	var revision string
	must(t, store.DB().QueryRow(`SELECT publish_revision FROM catalog WHERE dataset_id='ds'`).Scan(&revision))
	worked, err := s.Inbox().finishInboxItem(ctx, item, true)
	must(t, err)
	if !worked {
		t.Fatal("trace completion stalled")
	}
	pending, err := store.NextPendingCatalogPublishExcludingDatasets(ctx, nil)
	must(t, err)
	var current string
	must(t, store.DB().QueryRow(`SELECT publish_revision FROM catalog WHERE dataset_id='ds'`).Scan(&current))
	if pending.DatasetID != "ds" || current != revision {
		t.Fatalf("sessions-only failure changed the full request: %+v", pending)
	}
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	settled, err := store.GetCatalogPublishState(ctx, "ds")
	must(t, err)
	if !worked || settled.Status != "ok" || len(proj.calls) != 2 || proj.calls[1].sessionsOnly || len(fake.extract) != 0 {
		t.Fatalf("full worker did not settle pending without extraction: worked=%v state=%+v calls=%+v extractions=%d",
			worked, settled, proj.calls, len(fake.extract))
	}
}

func TestSyncDatasetCatalogAndSessionsPreventGhostCatalogResurrection(t *testing.T) {
	ctx := context.Background()
	var s *Server
	var store *domain.Store
	removeDuringSnapshot := false
	proj := &wave3aRecordingProjector{
		onCall: func(targets []engine.CatalogDatasetTarget, opts engine.CatalogSnapshotOptions) (*engine.CatalogSnapshot, error) {
			if removeDuringSnapshot {
				if err := store.DeleteProject(ctx, "p"); err != nil {
					return nil, err
				}
			}
			ds := targets[0].DatasetID
			return &engine.CatalogSnapshot{
				Datasets: []engine.CatalogDatasetSnapshot{{
					DatasetID: ds,
					Exists:    true,
					Docs: []engine.CatalogSnapshotDoc{{
						DatasetID: ds, DocID: "ghost-doc", Kind: "knowledge", IsKnowledge: true, DocLabel: "Ghost",
					}},
					Sessions: []engine.CatalogSnapshotSession{{
						DatasetID: ds, UserID: "u1", SessionID: "ghost-sess", Status: "active",
					}},
				}},
			}, nil
		},
	}
	s, store, _ = testServer(t, func(cfg *Config) {
		cfg.Projector = proj
	})

	// Seed existing catalog rows for project p ("ds").
	seedDoc(t, store, "ds", "existing-doc", "knowledge", "项目状态", time.Now(), -20261127)
	must(t, store.MarkCatalogPublishFailed(ctx, "ds", "p", "prior error"))

	// Case 1: Project removed mid-flight during SnapshotCatalog -> must clean up and NOT resurrect ghost rows.
	removeDuringSnapshot = true
	_, err := s.SyncDatasetCatalog(ctx, "ds")
	must(t, err)
	if n := countRows(t, store, "catalog_docs"); n != 0 {
		t.Fatalf("ghost catalog_docs resurrected: count=%d", n)
	}
	var sessionCount int
	if err := store.DB().QueryRow(`SELECT count(*) FROM conversation WHERE record_kind='session'`).Scan(&sessionCount); err != nil {
		t.Fatal(err)
	}
	if n := sessionCount; n != 0 {
		t.Fatalf("ghost catalog_sessions resurrected: count=%d", n)
	}
	if n := countRows(t, store, "catalog"); n != 0 {
		t.Fatalf("ghost catalog state resurrected: count=%d", n)
	}

	// Case 2: SyncDatasetSessions on already-removed project skips SnapshotCatalog and leaves zero rows.
	removeDuringSnapshot = false
	proj.calls = nil
	_, err = s.SyncDatasetSessions(ctx, "ds")
	must(t, err)
	if len(proj.calls) != 0 {
		t.Fatalf("expected SyncDatasetSessions on removed project to skip SnapshotCatalog, got %d calls", len(proj.calls))
	}
}

func TestCaptureTraceSessionsOnlyDoesNotRewriteCatalogDocs(t *testing.T) {
	ctx := context.Background()
	proj := &wave3aRecordingProjector{
		onCall: func(targets []engine.CatalogDatasetTarget, opts engine.CatalogSnapshotOptions) (*engine.CatalogSnapshot, error) {
			return &engine.CatalogSnapshot{
				Datasets: []engine.CatalogDatasetSnapshot{{
					DatasetID: targets[0].DatasetID,
					Exists:    true,
					Sessions: []engine.CatalogSnapshotSession{{
						DatasetID: targets[0].DatasetID, UserID: "u1", SessionID: "s-trace", Status: "active",
					}},
				}},
			}, nil
		},
	}
	s, store, _ := testServer(t, func(cfg *Config) {
		cfg.Projector = proj
	})
	enableToolEvidence(t, store)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)

	// Pre-seed a knowledge doc in catalog_docs.
	seedDoc(t, store, "ds", "keep-me", "knowledge", "项目约定", time.Now(), -20261127)

	agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-trace","message_id":"m-t1","kind":"capture_trace",
		"content":{"origin_function":"apply_patch"}
	}`, http.StatusAccepted)
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked {
		t.Fatal("expected trace item to be processed")
	}
	if len(proj.calls) != 1 || !proj.calls[0].sessionsOnly || len(proj.calls[0].targets) != 1 || proj.calls[0].targets[0].DatasetID != "ds" {
		t.Fatalf("unexpected projector calls for capture_trace: %+v", proj.calls)
	}
	docs, err := store.ListCatalogDocs(ctx, "ds", "knowledge", 10)
	must(t, err)
	if len(docs) != 1 || docs[0].DocID != "keep-me" {
		t.Fatalf("capture_trace rewrote catalog_docs: %+v", docs)
	}
	sessions, err := store.ListCatalogSessions(ctx, "ds", 10)
	must(t, err)
	if len(sessions) != 1 || sessions[0].SessionID != "s-trace" {
		t.Fatalf("expected s-trace in catalog_sessions, got %+v", sessions)
	}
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

func TestGatewayEndToEndSessionRelationFoldingInRawRecords(t *testing.T) {
	ctx := context.Background()
	proj := &wave3aRecordingProjector{
		onCall: func(targets []engine.CatalogDatasetTarget, _ engine.CatalogSnapshotOptions) (*engine.CatalogSnapshot, error) {
			ds := targets[0].DatasetID
			return &engine.CatalogSnapshot{
				Datasets: []engine.CatalogDatasetSnapshot{{
					DatasetID: ds,
					Exists:    true,
					Sessions: []engine.CatalogSnapshotSession{
						{DatasetID: ds, UserID: "u1", SessionID: "parent-1", Status: "active", StartedAt: "2026-11-26T10:00:00Z", LastActivityAt: "2026-11-26T10:10:00Z", SortTSDescKey: -100},
						{DatasetID: ds, UserID: "u1", SessionID: "child-1", Status: "active", StartedAt: "2026-11-26T10:01:00Z", LastActivityAt: "2026-11-26T10:08:00Z", SortTSDescKey: -90},
						{DatasetID: ds, UserID: "u1", SessionID: "orphan-1", Status: "active", StartedAt: "2026-11-26T10:02:00Z", LastActivityAt: "2026-11-26T10:05:00Z", SortTSDescKey: -80},
					},
				}},
			}, nil
		},
	}
	s, store, _ := testServer(t, func(cfg *Config) {
		cfg.Projector = proj
	})
	must(t, store.UpsertSessionRelation(ctx, domain.SessionRelation{
		DatasetID: "ds", SessionID: "child-1", ParentSessionID: "parent-1", SubagentRole: "verifier",
	}))
	must(t, store.UpsertSessionRelation(ctx, domain.SessionRelation{
		DatasetID: "ds", SessionID: "orphan-1", ParentSessionID: "missing-parent", SubagentRole: "explorer",
	}))
	_, err := s.SyncDatasetCatalog(ctx, "ds")
	must(t, err)

	w := manage(t, s, "GET", "/api/projects/p/raw-records", "", http.StatusOK)
	var payload struct {
		Items []struct {
			SessionID    string `json:"session_id"`
			ChildCount   int    `json:"child_count"`
			IsSubagent   bool   `json:"is_subagent"`
			SubagentRole string `json:"subagent_role"`
		} `json:"items"`
	}
	must(t, json.Unmarshal(w.Body.Bytes(), &payload))
	if len(payload.Items) != 2 {
		t.Fatalf("expected 2 top-level sessions (parent-1 + orphan-1), got %+v", payload.Items)
	}
	for _, it := range payload.Items {
		if it.SessionID == "child-1" {
			t.Fatalf("nested child-1 leaked into top-level raw-records: %+v", payload.Items)
		}
		if it.SessionID == "parent-1" && it.ChildCount != 1 {
			t.Fatalf("parent-1 child_count = %d, want 1", it.ChildCount)
		}
		if it.SessionID == "orphan-1" && (!it.IsSubagent || it.SubagentRole != "explorer") {
			t.Fatalf("orphan-1 = %+v", it)
		}
	}
}

func TestR101ConcurrentSameDatasetSnapshotAndPublishSerialized(t *testing.T) {
	ctx := context.Background()
	var active atomic.Int32
	var overlap atomic.Bool
	var callNum atomic.Int32
	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})

	proj := &wave3aRecordingProjector{
		onCall: func(targets []engine.CatalogDatasetTarget, _ engine.CatalogSnapshotOptions) (*engine.CatalogSnapshot, error) {
			if active.Add(1) > 1 {
				overlap.Store(true)
			}
			defer active.Add(-1)
			n := callNum.Add(1)
			ds := targets[0].DatasetID
			if n == 1 {
				close(firstEntered)
				<-releaseFirst
				return &engine.CatalogSnapshot{
					Datasets: []engine.CatalogDatasetSnapshot{{
						DatasetID: ds, Exists: true,
						Docs: []engine.CatalogSnapshotDoc{{DatasetID: ds, DocID: "v1-doc", Kind: "knowledge", IsKnowledge: true, DocLabel: "V1"}},
					}},
				}, nil
			}
			return &engine.CatalogSnapshot{
				Datasets: []engine.CatalogDatasetSnapshot{{
					DatasetID: ds, Exists: true,
					Docs: []engine.CatalogSnapshotDoc{
						{DatasetID: ds, DocID: "v1-doc", Kind: "knowledge", IsKnowledge: true, DocLabel: "V1"},
						{DatasetID: ds, DocID: "v2-doc", Kind: "knowledge", IsKnowledge: true, DocLabel: "V2"},
					},
				}},
			}, nil
		},
	}
	s, store, _ := testServer(t, func(cfg *Config) { cfg.Projector = proj })

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = s.SyncDatasetCatalog(ctx, "ds")
	}()
	<-firstEntered
	go func() {
		defer wg.Done()
		_, _ = s.SyncDatasetCatalog(ctx, "ds")
	}()
	time.Sleep(30 * time.Millisecond)
	close(releaseFirst)
	wg.Wait()

	if overlap.Load() {
		t.Fatal("same-dataset SnapshotCatalog + Publish overlapped concurrently")
	}
	docs, err := store.ListCatalogDocs(ctx, "ds", "knowledge", 10)
	must(t, err)
	if len(docs) != 2 {
		t.Fatalf("stale snapshot overwrote newer catalog: got %d docs (%+v), want 2", len(docs), docs)
	}
}

func TestR10304PendingCatalogPublishDrainsWithZeroLLMCallsAndShutdownCancel(t *testing.T) {
	ctx := context.Background()
	eng := &mcpFastPathEngine{fakeEngine: newFakeEngine()}
	var extractCalls atomic.Int32
	eng.extractFn = func(_ context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
		extractCalls.Add(1)
		return engine.ExtractResult{OK: true, TouchedDocIDs: req.DocIDs, CoveredEntryIDs: req.ExpectedEntryIDs}, nil
	}
	var failSnapshot atomic.Bool
	failSnapshot.Store(true)
	eng.snapshotCatalogFn = func(_ context.Context, targets []engine.CatalogDatasetTarget, _ engine.CatalogSnapshotOptions) (*engine.CatalogSnapshot, error) {
		if failSnapshot.Load() {
			return nil, errors.New("temporary snapshot error")
		}
		ds := targets[0].DatasetID
		return &engine.CatalogSnapshot{
			Datasets: []engine.CatalogDatasetSnapshot{{
				DatasetID: ds, Exists: true,
				Docs: []engine.CatalogSnapshotDoc{{DatasetID: ds, DocID: "published-doc", Kind: "knowledge", IsKnowledge: true, DocLabel: "Published"}},
			}},
		}, nil
	}

	srv, store, _, _ := setupMCPGateway(t, true, eng)
	startMCPWorker(t, srv)
	proj, _ := store.GetProject(ctx, "p")
	agent, _ := store.GetAgent(ctx, "agent-a")

	// 1. Worker Extract succeeds, SnapshotCatalog fails, and the catalog remains independently retryable.
	res, err := srv.MCPRememberService().Remember(ctx, mcp.RememberRequest{
		Agent: agent, Project: proj, UserID: agent.PrincipalID, ReceiptUser: agent.PrincipalID,
		Kind: engine.IngestKindDocument, Content: "hello", IdempotencyKey: "r1-03-key",
	})
	must(t, err)
	if res.Status != "queued" || res.Saved {
		t.Fatalf("unexpected result: %+v", res)
	}
	item, err := store.GetInboxItem(ctx, res.TaskID)
	must(t, err)
	if item.Status != "succeeded" {
		t.Fatalf("inbox status = %q, want succeeded", item.Status)
	}
	pubBefore, err := store.GetCatalogPublishState(ctx, "ds")
	must(t, err)
	if pubBefore.Status != "failed" {
		t.Fatalf("catalog_publish_state = %+v, want failed", pubBefore)
	}

	// 2. Background ProcessOnce drains pending catalog publish with ZERO additional Extract calls!
	must(t, srv.Inbox().Stop(ctx))
	failSnapshot.Store(false)
	retried, err := srv.Inbox().RetryFailed(ctx, "p")
	must(t, err)
	if len(retried) != 1 || retried[0] != "catalog:ds" || extractCalls.Load() != 1 {
		t.Fatalf("catalog retry = %v, extract calls = %d", retried, extractCalls.Load())
	}
	must(t, store.MarkCatalogPublishPending(ctx, "ds", "p"))
	worked, err := srv.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked {
		t.Fatal("expected ProcessOnce to drain pending catalog publish")
	}
	if extractCalls.Load() != 1 {
		t.Fatalf("pending catalog publish re-invoked Extract: count=%d, want 1", extractCalls.Load())
	}
	pubAfter, err := store.GetCatalogPublishState(ctx, "ds")
	must(t, err)
	if pubAfter.Status != "ok" {
		t.Fatalf("catalog_publish_state after drain = %+v, want ok", pubAfter)
	}

	// 3. Shutdown cancellation during catalog publish writes pending + completes inbox without re-running Extract.
	eng.snapshotCatalogFn = func(_ context.Context, _ []engine.CatalogDatasetTarget, _ engine.CatalogSnapshotOptions) (*engine.CatalogSnapshot, error) {
		return nil, context.Canceled
	}
	srv.Inbox().mu.Lock()
	srv.Inbox().run = &inboxRun{stopping: true, done: make(chan struct{})}
	srv.Inbox().mu.Unlock()
	defer func() {
		srv.Inbox().mu.Lock()
		srv.Inbox().run = nil
		srv.Inbox().mu.Unlock()
	}()
	enq := domain.CaptureInboxItem{
		ID: "shutdown-item", ProjectID: "p", DatasetID: "ds", AgentID: "agent-a",
		SessionID: "s-shut", MessageID: "m-shut", CaptureKey: "ck-shut", Kind: string(engine.IngestKindCaptureQA),
		PayloadJSON: `{"content":{"question":"q","answer":"a"},"extract_mode":"default"}`,
	}
	_, err = store.ReserveAndEnqueueCapture(ctx, domain.EnqueueCaptureInput{
		Receipt: domain.CaptureReceipt{
			CaptureKey: "ck-shut", UserID: "u", DatasetID: "ds", SessionID: "s-shut", MessageID: "m-shut",
			PayloadSHA256: "sha", EntryType: string(engine.IngestKindCaptureQA),
		},
		Inbox:  enq,
		Limits: domain.CaptureLimits{MaxPendingItems: 100, MaxPendingBytes: 1 << 20},
	})
	must(t, err)
	_, err = srv.Inbox().ProcessOnce(ctx)
	must(t, err)
	shutItem, err := store.GetInboxItem(ctx, "shutdown-item")
	must(t, err)
	if shutItem.Status != "succeeded" {
		t.Fatalf("shutdown-canceled publish must NOT requeue inbox item: status=%q", shutItem.Status)
	}
	shutPub, err := store.GetCatalogPublishState(ctx, "ds")
	must(t, err)
	if shutPub.Status != "pending" {
		t.Fatalf("shutdown-canceled publish should set pending, got %+v", shutPub)
	}
}

func TestR1SQLPrecedenceInInboxSummary(t *testing.T) {
	ctx := context.Background()
	s, store, _ := testServer(t, nil)
	must(t, store.UpsertProject(ctx, domain.Project{ID: "p2", Name: "Project 2", DatasetID: "ds2", AutoCapture: true}))

	// p has status='ok' with stale error text manually injected (simulated), p2 has status='failed'.
	must(t, store.MarkCatalogPublishOK(ctx, "ds", "p"))
	must(t, store.MarkCatalogPublishFailed(ctx, "ds2", "p2", "p2 real failure"))
	// Inject a non-empty last_error on an 'ok' row to prove SQL precedence filters by status='failed' AND (project_id OR dataset_id).
	_, err := store.DB().ExecContext(ctx, `UPDATE catalog SET publish_error='stale-ok-err' WHERE dataset_id='ds'`)
	must(t, err)

	sumP, err := s.Inbox().Summary(ctx, "p")
	must(t, err)
	if sumP.CatalogPublishFailed != 0 || sumP.CatalogPublishError != "" {
		t.Fatalf("summary(p) leaked non-failed row: %+v", sumP)
	}
	sumP2, err := s.Inbox().Summary(ctx, "p2")
	must(t, err)
	if sumP2.CatalogPublishFailed != 1 || sumP2.CatalogPublishError != "p2 real failure" {
		t.Fatalf("summary(p2) = %+v, want failed=1 error='p2 real failure'", sumP2)
	}
}

type discoverableProjector struct {
	wave3aRecordingProjector
	datasets []engine.DiscoveredDataset
}

func (d *discoverableProjector) DiscoverDatasets(context.Context) ([]engine.DiscoveredDataset, error) {
	return d.datasets, nil
}

func TestR1LinkableDatasetsEndpointAfterProjectRemoval(t *testing.T) {
	ctx := context.Background()
	dsActive := "11111111-1111-4111-8111-111111111111"
	dsRemoved := "22222222-2222-4222-8222-222222222222"
	dsProtected := "33333333-3333-4333-8333-333333333333"
	proj := &discoverableProjector{
		datasets: []engine.DiscoveredDataset{
			{ID: dsActive, Name: "Active"},
			{ID: dsRemoved, Name: "OldProject"},
			{ID: dsProtected, Name: "ml-user-profiles", Protected: true},
		},
	}
	s, store, _ := testServer(t, func(cfg *Config) { cfg.Projector = proj })
	must(t, store.UpsertProject(ctx, domain.Project{ID: "p-active", Name: "Active", DatasetID: dsActive}))
	must(t, store.UpsertProject(ctx, domain.Project{ID: "p-old", Name: "OldProject", DatasetID: dsRemoved}))

	// Before removal: neither occupied dataset nor protected dataset is linkable.
	for _, route := range []string{"/api/linkable-datasets", "/v1/linkable-datasets"} {
		items := decodeResponse[[]linkableDatasetView](t, manage(t, s, "GET", route, "", http.StatusOK))
		if len(items) != 0 {
			t.Fatalf("GET %s before removal = %+v, want []", route, items)
		}
	}

	// After removing p-old: dsRemoved becomes linkable!
	must(t, store.DeleteProject(ctx, "p-old"))
	for _, route := range []string{"/api/linkable-datasets", "/v1/linkable-datasets"} {
		items := decodeResponse[[]linkableDatasetView](t, manage(t, s, "GET", route, "", http.StatusOK))
		if len(items) != 1 || items[0].ID != dsRemoved || items[0].Name != "OldProject" {
			t.Fatalf("GET %s after removal = %+v, want [%s]", route, items, dsRemoved)
		}
	}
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

func TestR204PendingCatalogPublishNotBlockedByUnverifiedModelAndRetryable(t *testing.T) {
	ctx := context.Background()
	proj := &wave3aRecordingProjector{}
	s, store, _ := testServer(t, func(cfg *Config) { cfg.Projector = proj })

	// Force model unverified (startup error) so LLM extraction is paused.
	_, err := store.DB().ExecContext(ctx, `UPDATE registry SET startup_error='model_unverified' WHERE record_kind='global' AND generation_present=1`)
	must(t, err)
	must(t, store.MarkCatalogPublishPending(ctx, "ds", "p"))

	// ProcessOnce must STILL drain pending catalog publish despite unverified model!
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || len(proj.calls) != 1 {
		t.Fatalf("pending catalog publish was blocked by model gate: worked=%v calls=%d", worked, len(proj.calls))
	}
	st, err := store.GetCatalogPublishState(ctx, "ds")
	must(t, err)
	if st.Status != "ok" {
		t.Fatalf("catalog_publish_state = %+v, want ok", st)
	}

	// RetryFailed also picks up status='pending' catalog publish items.
	must(t, store.MarkCatalogPublishPending(ctx, "ds", "p"))
	retried, err := s.Inbox().RetryFailed(ctx, "p")
	must(t, err)
	if len(retried) != 1 || retried[0] != "catalog:ds" {
		t.Fatalf("RetryFailed did not retry pending catalog publish: %v", retried)
	}
}

func TestSimilarNonUUIDDatasetsKeepSeparateSessionOwnershipAndDisplay(t *testing.T) {
	ctx := t.Context()
	proj := &discoverableProjector{datasets: []engine.DiscoveredDataset{{ID: "scopea", Name: "B"}}}
	s, store, _ := testServer(t, func(cfg *Config) { cfg.Projector = proj })
	manage(t, s, "POST", "/api/projects", `{"id":"a","name":"A","dataset_id":"scope-a"}`, http.StatusCreated)
	t.Run("linkable", func(t *testing.T) {
		items := decodeResponse[[]linkableDatasetView](t, manage(t, s, "GET", "/api/linkable-datasets", "", 200))
		if len(items) != 1 || items[0].ID != "scopea" {
			t.Fatalf("available dataset hidden by similar ID: %+v", items)
		}
	})
	manage(t, s, "POST", "/api/projects", `{"id":"b","name":"B","dataset_id":"scopea"}`, http.StatusCreated)
	_, err := store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{
		ID: "similar-capture", ProjectID: "b", DatasetID: "scopea", AgentID: "foreign-agent", SessionID: "same", MessageID: "m",
		Kind: "capture_qa", PayloadJSON: `{"question":"q","answer":"a"}`,
	})
	must(t, err)
	must(t, store.UpsertCatalogSession(ctx, domain.CatalogSession{
		DatasetID: "scope-a", SessionID: "same", UserID: "a-user", IsTopLevel: true,
	}))
	must(t, store.UpsertCatalogDoc(ctx, domain.CatalogDoc{
		DatasetID: "scope-a", DocID: "project-a-doc", Kind: "knowledge", IsKnowledge: true, SessionID: "same",
	}))
	t.Run("display", func(t *testing.T) {
		knowledge := decodeResponse[pageResult[catalogItem]](t, manage(t, s, "GET", "/api/projects/a/knowledge", "", 200))
		raw := decodeResponse[pageResult[rawItem]](t, manage(t, s, "GET", "/api/projects/a/raw-records?kind=session", "", 200))
		if len(knowledge.Items) != 1 || knowledge.Items[0].AgentID != "" {
			t.Errorf("knowledge assigned a foreign agent: %+v", knowledge.Items)
		}
		if len(raw.Items) != 1 || raw.Items[0].AgentID != "" {
			t.Errorf("raw session assigned a foreign agent: %+v", raw.Items)
		}
	})
	t.Run("access", func(t *testing.T) {
		owner, _ := s.verifyAuthorizedSession(ctx, domain.Agent{ID: "agent"}, "same", []engine.Scope{{DatasetID: "scope-a"}}, "")
		if owner != sessionOwnershipConflict {
			t.Fatalf("foreign live capture did not veto session authorization: %v", owner)
		}
	})
	must(t, store.UpsertSessionBinding(ctx, "old-binding", "a", 10))
	manage(t, s, "DELETE", "/api/projects/a", "", 204)
	countEvidence := func() int {
		var count int
		must(t, store.DB().QueryRow(`SELECT count(*) FROM conversation WHERE record_kind='removed_binding' AND dataset_id='scope-a' AND session_id='old-binding'`).Scan(&count))
		return count
	}
	if got := countEvidence(); got != 1 {
		t.Fatalf("missing original binding evidence: %d", got)
	}
	t.Run("reconnect", func(t *testing.T) {
		manage(t, s, "DELETE", "/api/projects/b", "", 204)
		manage(t, s, "POST", "/api/projects", `{"id":"b-new","name":"B Again","dataset_id":"scopea"}`, 201)
		if got := countEvidence(); got != 1 {
			t.Errorf("unrelated reconnect cleared original binding evidence: %d", got)
		}
		manage(t, s, "POST", "/api/projects", `{"id":"a-new","name":"A Again","dataset_id":"scope-a"}`, 201)
		if got := countEvidence(); got != 0 {
			t.Errorf("original reconnect retained removed binding evidence: %d", got)
		}
	})
}
