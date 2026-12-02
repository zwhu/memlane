package gateway

import (
	"net/http"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

func TestToolGraphGuardRejectsDocumentIngestMode(t *testing.T) {
	s, _, fake := testServer(t, func(cfg *Config) {
		cfg.Engine = &previewCapableFakeEngine{fakeEngine: cfg.Engine.(*fakeEngine)}
	})
	manage(t, s, http.MethodPut, "/api/projects/p/acl/agent", `{"access":"maintain"}`, http.StatusOK)
	out := agentRequest(t, s, "/ingest", `{"project_id":"p","kind":"document","extract_mode":"tool_graph","content":{"text":"bypass"}}`, http.StatusBadRequest)
	if out["error"] != "invalid_extract_mode" {
		t.Fatalf("invalid ingest mode response = %v", out)
	}
	inbox, err := s.Inbox().Summary(t.Context(), "p")
	must(t, err)
	if inbox.Pending != 0 || len(fake.ingest) != 0 || len(fake.extract) != 0 {
		t.Fatal("invalid document created engine work")
	}
}

func TestToolGraphGuardSkipsHistoricalInboxWhenDisabled(t *testing.T) {
	s, store, fake := testServer(t, func(cfg *Config) {
		cfg.Engine = &previewCapableFakeEngine{fakeEngine: cfg.Engine.(*fakeEngine)}
	})
	ctx := t.Context()
	manage(t, s, http.MethodPut, "/api/tool-graph/settings", `{"enabled":false}`, http.StatusOK)
	item, err := store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{
		ProjectID: "p", DatasetID: "ds", SessionID: "legacy", AgentID: "agent", MessageID: "queued-graph",
		Kind: "capture_trace", PayloadJSON: `{"content":{"origin_function":"Read"},"extract_mode":"tool_graph"}`,
	})
	must(t, err)
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	var status, phase, purpose string
	must(t, store.DB().QueryRowContext(ctx, `SELECT status,extract_work_phase,delivery_purpose FROM capture_messages WHERE id=?`, item.ID).
		Scan(&status, &phase, &purpose))
	if !worked || status != "succeeded" || phase != "not_required" || purpose != "archive_only" ||
		len(fake.ingest) != 0 || len(fake.extract) != 0 || s.Inbox().inExtractBackoff() {
		t.Fatalf("legacy job was not skipped: status=%s phase=%s purpose=%s ingests=%d extracts=%d", status, phase, purpose, len(fake.ingest), len(fake.extract))
	}
}

func TestToolGraphGuardHistoricalInboxCanFinishIfDisabledBeforeExtractionClaim(t *testing.T) {
	s, store, fake := testServer(t, func(cfg *Config) {
		cfg.Engine = &previewCapableFakeEngine{fakeEngine: cfg.Engine.(*fakeEngine)}
	})
	ctx := t.Context()
	_, err := store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{
		ProjectID: "p", DatasetID: "ds", SessionID: "legacy", AgentID: "agent", MessageID: "queued-graph",
		Kind: "capture_trace", PayloadJSON: `{"content":{"origin_function":"Read"},"extract_mode":"tool_graph"}`,
	})
	must(t, err)
	item, err := store.ClaimNextInboxItem(ctx)
	must(t, err)
	must(t, store.ConfirmCaptureStored(ctx, item, "already-ingested", ""))
	manage(t, s, http.MethodPut, "/api/tool-graph/settings", `{"enabled":false}`, http.StatusOK)
	items, published, err := runImmediateCaptureExtractionWithPublished(ctx, store, s.cfg.Engine,
		[]domain.CaptureInboxItem{item}, engine.ExtractRequest{Mode: engine.ExtractModeToolGraph}, false)
	must(t, err)
	if len(items) != 1 || published || len(fake.extract) != 0 {
		t.Fatalf("archive-only legacy item did not finish cleanly: items=%v published=%t calls=%d", items, published, len(fake.extract))
	}
}

func TestToolGraphGuardDeliversHistoricalDocumentWithoutExtraction(t *testing.T) {
	s, store, fake := testServer(t, func(cfg *Config) {
		cfg.Engine = &previewCapableFakeEngine{fakeEngine: cfg.Engine.(*fakeEngine)}
	})
	ctx := t.Context()
	manage(t, s, http.MethodPut, "/api/tool-graph/settings", `{"enabled":false}`, http.StatusOK)
	item, err := store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{
		ProjectID: "p", DatasetID: "ds", SessionID: "legacy", AgentID: "agent", MessageID: "queued-document",
		Kind: "document", PayloadJSON: `{"content":"Legacy document body","extract_mode":"tool_graph"}`,
	})
	must(t, err)
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	saved, err := store.GetInboxItem(ctx, item.ID)
	must(t, err)
	if !worked || saved.Status != "succeeded" || len(fake.ingest) != 1 || len(fake.extract) != 0 || len(fake.documents) != 1 {
		t.Fatalf("legacy document delivery: status=%s ingests=%d extracts=%d documents=%d", saved.Status, len(fake.ingest), len(fake.extract), len(fake.documents))
	}
}

func TestToolGraphGuardKeepsManualPreviewAndStartWhenDisabled(t *testing.T) {
	eng := &toolGraphTestEngine{
		previewRes: engine.ToolGraphPreviewResult{OK: true, SessionCount: 1, ToolSteps: 1,
			Sessions: []engine.ToolGraphSessionPreview{{SessionID: "cached", Pending: 1, Total: 1}}},
		extractDone: make(chan engine.ExtractRequest, 1),
	}
	s, store, _ := testServer(t, func(cfg *Config) { cfg.Engine = eng })
	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `INSERT INTO conversation(record_kind,dataset_id,session_id,status)
	 VALUES('session','ds','cached','active')`)
	must(t, err)
	const path = "/v1/projects/p/tool-graph"
	manage(t, s, http.MethodPut, "/api/tool-graph/settings", `{"enabled":false}`, http.StatusOK)
	preview := decodeRecMap(t, manage(t, s, http.MethodGet, path+"/preview", "", http.StatusOK))
	token, _ := preview["review_token"].(string)
	if token == "" || preview["tool_steps"] != float64(1) {
		t.Fatalf("manual tool graph preview unavailable: %v", preview)
	}
	manage(t, s, http.MethodPost, path, `{"operation_id":"manual","review_token":"`+token+`"}`, http.StatusOK)
	select {
	case req := <-eng.extractDone:
		if req.Mode != engine.ExtractModeToolGraph || len(req.SessionIDs) != 1 || req.SessionIDs[0] != "cached" {
			t.Fatalf("manual tool graph extract: %+v", req)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("manual request never dispatched")
	}
}

func TestToolGraphGuardEmptySessionDoesNotDispatchOrBackOff(t *testing.T) {
	s, store, fake := testServer(t, nil)
	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `INSERT INTO conversation
	 (id,project_id,dataset_id,session_id,kind,status,extract_batch_id,extract_work_phase,extract_target)
	 VALUES('anchor','p','ds','empty','capture_qa','succeeded','flush:empty','queued','session_end')`)
	must(t, err)
	job, err := store.ClaimNextSessionFlushExcludingDatasets(ctx, nil)
	must(t, err)
	worked, err := s.Inbox().FinishSessionFlushJob(ctx, job)
	must(t, err)
	if !worked || len(fake.extract) != 0 || s.Inbox().inExtractBackoff() {
		t.Fatalf("empty session left active or extracted: worked=%t calls=%d", worked, len(fake.extract))
	}
}
