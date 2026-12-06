package gateway

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/gateway/eventbus"
)

type publishingFakeEngine struct {
	*fakeEngine
	touchedDocs []string
}

func (e *publishingFakeEngine) Extract(ctx context.Context, in engine.ExtractRequest) (engine.ExtractResult, error) {
	res, err := e.fakeEngine.Extract(ctx, in)
	if len(e.touchedDocs) > 0 {
		res.TouchedDocIDs = append(res.TouchedDocIDs, e.touchedDocs...)
	}
	return res, err
}

func drainGatewayEvents(sub *eventbus.Subscriber) map[string]int {
	kinds := map[string]int{}
	for {
		select {
		case ev := <-sub.Events:
			if ev.ProjectID == "p" && ev.DatasetID == "ds" {
				kinds[ev.Kind]++
			}
		default:
			return kinds
		}
	}
}

// Extraction and document delivery must notify the desktop app so the queue,
// overview and memory lists refresh without polling.
func TestInboxPublishesQueueAndMemoryEvents(t *testing.T) {
	base := newFakeEngine()
	eng := &publishingFakeEngine{fakeEngine: base}
	s, _, _ := testServer(t, func(cfg *Config) { cfg.Engine = eng })
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, http.StatusOK)
	sub, _, _, _, _, closed := s.events.Subscribe("")
	if closed {
		t.Fatal("event bus closed")
	}
	defer s.events.Unsubscribe(sub)

	// 1. Reviewed-empty extraction emits queue_updated (delivery + claim + settle) without memory_updated.
	agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"s1","message_id":"m1","kind":"capture_qa","content":{"question":"q1","answer":"a1"}}`, http.StatusAccepted)
	drainGatewayEvents(sub)
	processExpectedInboxWork(t, s)
	if len(base.extract) != 1 {
		t.Fatalf("capture was not extracted inline: %+v", base.extract)
	}
	if got := drainGatewayEvents(sub); got["queue_updated"] < 3 || got["memory_updated"] != 0 {
		t.Fatalf("empty extraction events = %v", got)
	}

	// 2. Extraction that publishes memories emits both queue_updated and memory_updated.
	eng.touchedDocs = []string{"mem-1"}
	agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"s2","message_id":"m2","kind":"capture_qa","content":{"question":"q2","answer":"a2"}}`, http.StatusAccepted)
	drainGatewayEvents(sub)
	processExpectedInboxWork(t, s)
	if got := drainGatewayEvents(sub); got["queue_updated"] < 3 || got["memory_updated"] != 1 {
		t.Fatalf("publishing extraction events = %v", got)
	}

	// 3. Failed extraction emits queue_updated on claim and settlement without memory_updated.
	eng.touchedDocs = nil
	base.extractErr = errors.New("extract rejected")
	agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"s3","message_id":"m3","kind":"capture_qa","content":{"question":"q3","answer":"a3"}}`, http.StatusAccepted)
	drainGatewayEvents(sub)
	processExpectedInboxWork(t, s)
	if got := drainGatewayEvents(sub); got["queue_updated"] < 3 || got["memory_updated"] != 0 {
		t.Fatalf("failed extraction events = %v", got)
	}
	base.extractErr = nil

	// 4. Document delivery writes the memory directly and emits memory_updated + queue_updated.
	agentRequest(t, s, "/ingest", `{"project_id":"p","kind":"document","content":"document body"}`, http.StatusAccepted)
	drainGatewayEvents(sub)
	processExpectedInboxWork(t, s)
	if got := drainGatewayEvents(sub); got["queue_updated"] < 1 || got["memory_updated"] < 1 {
		t.Fatalf("document delivery events = %v", got)
	}
}
