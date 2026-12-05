package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/kit/agents/bridge"
)

func TestSessionFlushTransientBackoffAndUnknownProtection(t *testing.T) {
	for _, tc := range []struct {
		name        string
		failure     error
		delays      []time.Duration
		phase, code string
		unknown     bool
	}{
		{"timeout", &engine.EngineError{Code: "codex_timeout"}, []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute}, "failed", "codex_timeout", false},
		{"rate limit", &engine.EngineError{StatusCode: 429}, []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute}, "failed", "429", false},
		{"bare 503", &engine.EngineError{StatusCode: 503}, []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute}, "failed", "503", false},
		{"generation paused", &engine.EngineError{Code: "generation_not_configured", StatusCode: 503}, nil, "queued", "generation_not_configured", false},
		{"bridge busy", &engine.EngineError{Code: "bridge_busy", StatusCode: 429}, nil, "queued", "bridge_busy", false},
		{"bridge inactive", &engine.EngineError{Code: "bridge_inactive", StatusCode: 503}, nil, "queued", "bridge_inactive", false},
		{"process unavailable", &engine.EngineError{Code: "codex_process_unavailable", StatusCode: 503}, nil, "queued", "codex_process_unavailable", false},
		{"schema failed", &engine.EngineError{Code: "codex_schema_failed", StatusCode: 502}, nil, "failed", "codex_schema_failed", false},
		{"tools not isolated", &engine.EngineError{Code: "traex_tools_not_isolated", StatusCode: 502}, nil, "failed", "traex_tools_not_isolated", false},
		{"unavailable model", &engine.EngineError{Code: "codex_model_unavailable", StatusCode: 503}, nil, "failed", "codex_model_unavailable", false},
		{"authentication", &engine.EngineError{Code: "auth_failed"}, nil, "failed", "auth_failed", false},
		{"unknown", errors.Join(errExtractionResultUnconfirmed, &engine.EngineError{Code: "codex_timeout"}), nil, "dispatched", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			calls := 0
			s, store, _ := testServer(t, func(cfg *Config) {
				cfg.SessionExtractFallback = 24 * time.Hour
				cfg.Engine = &extractionContractEngine{fakeEngine: cfg.Engine.(*fakeEngine), extract: func(callCtx context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
					calls++
					must(t, req.AuthorizeWork(callCtx))
					must(t, req.OnDispatched())
					return engine.ExtractResult{PipelineRunID: fmt.Sprintf("run-%d", calls)}, tc.failure
				}}
			})
			must(t, setExtractionContractAccess(ctx, store, domain.AccessMaintain))
			captureCompletedQA(t, s, "p", "session", "qa")
			processExpectedInboxWork(t, s)
			agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"session"}`, http.StatusAccepted)
			worker := s.Inbox()
			now := worker.clock()
			worker.now = func() time.Time { return now }
			job, err := store.ClaimNextSessionFlushExcludingDatasetsAt(ctx, nil, now)
			must(t, err)
			batch, members := job.ID, job.EntryIDs
			for i, delay := range tc.delays {
				_, err := worker.FinishSessionFlushJob(ctx, job)
				must(t, err)
				var ready string
				must(t, store.DB().QueryRowContext(ctx, `SELECT extract_ready_at FROM capture_messages WHERE extract_batch_id=?`, batch).Scan(&ready))
				due, ok := domain.ParseUTCMicro(ready)
				if !ok || !due.Equal(now.Add(delay).Truncate(time.Microsecond)) {
					t.Fatalf("retry %d due=%q for now=%v and delay=%v", i+1, ready, now, delay)
				}
				// A second SessionEnd must not remove an existing backoff.
				agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"session"}`, http.StatusAccepted)
				_, err = store.ClaimNextSessionFlushExcludingDatasetsAt(ctx, nil, due.Add(-time.Millisecond))
				if !errors.Is(err, domain.ErrNotFound) {
					t.Fatalf("claimed before %v: %v", due, err)
				}
				previousAttempt := job.AttemptID
				job, err = store.ClaimNextSessionFlushExcludingDatasetsAt(ctx, nil, due)
				must(t, err)
				if job.ID != batch || job.AttemptID == previousAttempt || !slices.Equal(job.EntryIDs, members) {
					t.Fatal(job)
				}
				now = due
			}
			_, err = worker.FinishSessionFlushJob(ctx, job)
			must(t, err)
			var phase, code string
			var unknown bool
			must(t, store.DB().QueryRowContext(ctx, `SELECT extract_work_phase,extract_result_unknown,extract_error
				FROM capture_messages WHERE extract_batch_id=?`, batch).Scan(&phase, &unknown, &code))
			if calls != 1+len(tc.delays) || phase != tc.phase || unknown != tc.unknown || tc.code != "" && !strings.Contains(code, tc.code) {
				t.Fatal(calls, phase, unknown, code)
			}
			if tc.phase == "queued" {
				_, err = store.ClaimNextSessionFlushExcludingDatasetsAt(ctx, nil, now)
				must(t, err)
				return
			}
			_, err = store.ClaimNextSessionFlushExcludingDatasetsAt(ctx, nil, now.Add(48*time.Hour))
			if !errors.Is(err, domain.ErrNotFound) {
				t.Fatalf("terminal job was claimed: %v", err)
			}
		})
	}
}

func TestSessionTransientProviderClassification(t *testing.T) {
	for _, err := range []error{
		&engine.EngineError{StatusCode: 502}, &engine.EngineError{StatusCode: 503},
		&engine.EngineError{Code: "rate_limit"},
		bridge.NewBridgeError("deadline_exceeded", 504, bridge.DispatchPhasePreDispatch, context.DeadlineExceeded),
		bridge.NewBridgeError("temporary_disconnect", 502, bridge.DispatchPhaseTerminal, bridge.ErrRemoteInterrupted),
	} {
		if code, transient := sessionExtractionRetryClass(err); code == "" || !transient {
			t.Fatalf("%v was classified as (%q, %t)", err, code, transient)
		}
	}
}

func TestImmediateSessionExtractionBackoffRetainsPinnedInboxEntries(t *testing.T) {
	ctx := t.Context()
	var calls int
	var workID string
	var runner *extractionContractEngine
	_, store, _ := testServer(t, func(cfg *Config) {
		runner = &extractionContractEngine{fakeEngine: cfg.Engine.(*fakeEngine), extract: func(callCtx context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
			calls++
			must(t, req.AuthorizeWork(callCtx))
			must(t, req.OnDispatched())
			if !slices.Equal(req.ExpectedEntryIDs, []string{"entry"}) || req.SessionWorkID == "" {
				t.Fatal(req.ExpectedEntryIDs, req.SessionWorkID)
			}
			if calls == 1 {
				workID = req.SessionWorkID
			} else if workID != req.SessionWorkID {
				t.Fatal("automatic retry changed the native checkpoint key")
			}
			return engine.ExtractResult{}, &engine.EngineError{Code: "502", StatusCode: http.StatusBadGateway}
		}}
		cfg.Engine = runner
	})
	must(t, setExtractionContractAccess(ctx, store, domain.AccessMaintain))
	item, err := store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{
		ID: "direct", ProjectID: "p", DatasetID: "ds", AgentID: "agent", SessionID: "session",
		MessageID: "direct", Kind: "capture_qa", PayloadJSON: `{"content":{"question":"q","answer":"a"}}`,
	})
	must(t, err)
	item, err = store.ClaimNextInboxItem(ctx)
	must(t, err)
	must(t, store.ConfirmCaptureStored(ctx, item, "entry", ""))
	req := engine.ExtractRequest{Scope: engine.Scope{DatasetID: "ds"}, SessionIDs: []string{"session"}, Mode: engine.ExtractModeSessions}
	for i := range 4 {
		_, err := runImmediateCaptureExtraction(ctx, store, runner, []domain.CaptureInboxItem{item}, req, false)
		if i == 3 {
			if errors.Is(err, errSessionExtractionBackoff) || extractionErrorCode(err) != "502" {
				t.Fatal(err)
			}
			break
		}
		if !errors.Is(err, errSessionExtractionBackoff) {
			t.Fatal(err)
		}
		_, err = store.ClaimNextInboxItem(ctx)
		if !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("inbox member was claimable before backoff: %v", err)
		}
		_, err = store.DB().ExecContext(ctx, "UPDATE conversation SET extract_ready_at=? WHERE id=?",
			domain.FormatUTCMicro(time.Now().Add(-time.Minute)), item.ID)
		must(t, err)
		_, err = store.ClaimNextFastInboxItemExcludingDatasets(ctx, nil, true)
		if !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("pinned retry was routed to the capture-only lane: %v", err)
		}
		item, err = store.ClaimNextInboxItem(ctx)
		must(t, err)
	}
	phase, err := store.MessageExtractionOutcome(ctx, item)
	must(t, err)
	if phase != "failed" || calls != 4 {
		t.Fatal(phase, calls)
	}
}

func TestUnifiedExtractionOutcome(t *testing.T) {
	for _, test := range []struct {
		name       string
		err        error
		want, code string
	}{
		{"rate limit", &engine.EngineError{StatusCode: 429}, "retry_backoff", "429"},
		{"invalid configuration", &engine.EngineError{StatusCode: 503, Code: "generation_not_configured"}, "failed_permanent", "generation_not_configured"},
		{"authentication", &engine.EngineError{StatusCode: 401, Code: "auth_failed"}, "failed_permanent", "auth_failed"},
		{"evidence rejected", &engine.EngineError{Code: "evidence_rejected"}, "failed_permanent", "evidence_rejected"},
		{"cancelled", context.Canceled, "unknown", "result_unconfirmed"},
		{"deadline", context.DeadlineExceeded, "unknown", "result_unconfirmed"},
		{"provider timeout", &engine.EngineError{Code: "provider_timeout"}, "unknown", "result_unconfirmed"},
		{"cleanup unknown", bridge.ErrCleanupUnknown, "unknown", "result_unconfirmed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			phase, code := unifiedExtractionOutcome(t.Context(), engine.ExtractResult{}, test.err)
			if phase != test.want || code != test.code {
				t.Fatalf("outcome = %s, %s", phase, code)
			}
		})
	}
}
