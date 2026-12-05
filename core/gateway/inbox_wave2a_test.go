package gateway

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
)

func TestHookEngineUserIDTamperResistance(t *testing.T) {
	s, store, fake := testServer(t, nil)
	agent, err := store.GetAgent(t.Context(), "agent")
	must(t, err)
	agent.PrincipalID = "principal-v4-1"
	must(t, store.UpsertAgent(t.Context(), agent))
	grantTestProject(t, s, domain.AccessMaintain)
	agentRequest(t, s, "/ingest", `{
    "project_id":"p","session_id":"s-spoof","message_id":"m-spoof","kind":"capture_qa",
    "user_id":"spoofed-user","engine_user_id":"spoofed-engine-user",
    "content":{"question":"spoof","answer":"blocked"}
  }`, http.StatusAccepted)
	processExpectedInboxWork(t, s)
	if len(fake.ingest) != 1 || len(fake.extract) != 1 || fake.ingest[0].Scope.UserID != "" || fake.extract[0].Scope.UserID != "" {
		t.Fatalf("hook spoofed the owner scope: ingest=%+v extract=%+v", fake.ingest, fake.extract)
	}
}

func TestInboxAutoPrunePreservesArchivedPayload(t *testing.T) {
	s, store, _ := testServer(t, func(cfg *Config) {
		cfg.InboxWorkers = 1
		cfg.InboxPruneInterval = 1
		cfg.InboxPruneRetention = time.Nanosecond
	})
	ctx := context.Background()
	grantTestProject(t, s, domain.AccessMaintain)

	enq := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-prune","message_id":"m-prune","kind":"capture_qa",
		"content":{"question":"prune me","answer":"automatically"}
	}`, http.StatusAccepted)
	id := enq["inbox_id"].(string)

	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked {
		t.Fatal("expected item to process")
	}
	// Auto-prune retains archived content at completion.
	item, err := store.GetInboxItem(ctx, id)
	must(t, err)
	if item.Status != "succeeded" || !strings.Contains(item.PayloadJSON, "prune me") {
		t.Fatalf("expected preserved archive on succeeded item, got %+v", item)
	}
	// Resending the same /ingest must still deduplicate cleanly via capture_receipts.
	dup := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-prune","message_id":"m-prune","kind":"capture_qa",
		"content":{"question":"prune me","answer":"automatically"}
	}`, http.StatusOK)
	if dup["deduplicated"] != true || dup["inbox_id"] != id {
		t.Fatalf("duplicate after auto-prune = %+v", dup)
	}
}

func TestInboxFastPathUnblockedDuringModelApplyLock(t *testing.T) {
	s, store, _ := testServer(t, func(cfg *Config) {
		cfg.InboxWorkers = 1
		cfg.SessionExtractFallback = 60 * time.Second
		cfg.SessionExtractBatchSize = 8
	})
	ctx := context.Background()
	enableToolEvidence(t, store)
	grantTestProject(t, s, domain.AccessMaintain)

	// 1. Hold generationMu (simulating an in-progress model applying handoff) and verify
	// fast-lane capture_trace and deferred capture_qa drain immediately without blocking!
	s.generationMu.Lock()
	traceID := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-apply","message_id":"tr-apply","kind":"capture_trace",
		"content":{"origin_function":"apply_patch"}
	}`, http.StatusAccepted)["inbox_id"].(string)
	qaID := agentRequest(t, s, "/ingest", `{
		"project_id":"p","session_id":"s-apply","message_id":"qa-apply","kind":"capture_qa",
		"content":{"question":"q-apply","answer":"a-apply"}
	}`, http.StatusAccepted)["inbox_id"].(string)

	for range 2 {
		done := make(chan struct{})
		var worked bool
		var err error
		go func() {
			worked, err = s.Inbox().ProcessOnce(ctx)
			close(done)
		}()
		select {
		case <-done:
			must(t, err)
			if !worked {
				s.generationMu.Unlock()
				t.Fatal("expected fast item to drain while generationMu is locked")
			}
		case <-time.After(1 * time.Second):
			s.generationMu.Unlock()
			t.Fatal("ProcessOnce blocked on generationMu instead of draining fast-lane item")
		}
	}
	// With no more fast items while generationMu is locked, ProcessOnce returns non-blockingly.
	doneEmpty := make(chan struct{})
	go func() {
		_, _ = s.Inbox().ProcessOnce(ctx)
		close(doneEmpty)
	}()
	select {
	case <-doneEmpty:
	case <-time.After(1 * time.Second):
		s.generationMu.Unlock()
		t.Fatal("ProcessOnce blocked on generationMu when idle during model switch")
	}
	s.generationMu.Unlock()
	for _, id := range []string{traceID, qaID} {
		it, err := store.GetInboxItem(ctx, id)
		must(t, err)
		if it.Status != "succeeded" {
			t.Fatalf("fast item %s did not succeed while generationMu held: %+v", id, it)
		}
	}

}
