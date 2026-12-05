package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/kit/agents/bridge"
)

const extractionTestSecret = "raw subprocess stderr: private-test-token"

func TestExtractionCompletionBridgeContract(t *testing.T) {
	pre, issued, terminal := bridge.DispatchPhasePreDispatch, bridge.DispatchPhaseIssued, bridge.DispatchPhaseTerminal
	fault := bridge.NewBridgeError
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"busy", fault("bridge_busy", 429, pre, nil), "queued"},
		{"busy cancellation", fault("bridge_busy", 429, pre, context.Canceled), "queued"},
		{"busy deadline", fault("bridge_busy", 429, pre, context.DeadlineExceeded), "queued"},
		{"pool closing", fault("codex_cancelled", 499, pre, bridge.ErrPoolClosing), "queued"},
		{"pre-dispatch caller cancel", fault("codex_cancelled", 499, pre, context.Canceled), "queued"},
		{"pre-dispatch caller deadline", fault("codex_cancelled", 499, pre, context.DeadlineExceeded), "queued"},
		{"issued caller cancel", fault("codex_cancelled", 499, issued, context.Canceled), "unknown"},
		{"issued caller deadline", fault("codex_cancelled", 499, issued, context.DeadlineExceeded), "unknown"},
		{"remote codex interrupt", fault("codex_cancelled", 499, terminal, bridge.ErrRemoteInterrupted), "failed"},
		{"remote antigravity interrupt", fault("antigravity_cancelled", 499, terminal, bridge.ErrRemoteInterrupted), "failed"},
		{"bare HTTP cancellation", &engine.EngineError{StatusCode: 499, Code: "codex_cancelled"}, "failed"},
		{"cleanup sentinel", bridge.ErrCleanupUnknown, "unknown"},
		{"cleanup beats pre-dispatch", fault("codex_process_cleanup_unknown", 503, pre, bridge.ErrCleanupUnknown), "unknown"},
		{"cleanup code beats caller deadline", fault("pi_process_cleanup_unknown", 503, pre, context.DeadlineExceeded), "unknown"},
		{"cleanup from HTTP codex", &engine.EngineError{StatusCode: 503, Code: "codex_process_cleanup_unknown"}, "unknown"},
		{"cleanup from HTTP pi", &engine.EngineError{StatusCode: 503, Code: "pi_process_cleanup_unknown"}, "unknown"},
		{"unavailable model", fault("codex_model_unavailable", 502, pre, nil), "failed"},
		{"private process stderr", fault("codex_schema_failed", 502, terminal, errors.New(extractionTestSecret)), "failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requireExtractionCompletion(t, tc.err, tc.want)
		})
	}
	for _, host := range []string{"codex", "pi", "antigravity", "traex"} {
		t.Run(host+" watchdog", func(t *testing.T) {
			code := host + "_timeout"
			requireExtractionCompletion(t, fault(code, 504, issued, bridge.ErrIdleTimeout), "failed")
			requireExtractionCompletion(t, fault(code, 504, pre, bridge.ErrTurnTimeout), "failed")
			requireExtractionCompletion(t, &engine.EngineError{StatusCode: 504, Code: code}, "failed")
		})
	}
	for _, code := range []string{"bridge_busy", "bridge_inactive", "generation_not_configured", "generation_handoff_in_progress",
		"codex_process_unavailable", "pi_process_unavailable", "antigravity_process_unavailable"} {
		t.Run(code, func(t *testing.T) {
			requireExtractionCompletion(t, fault(code, 503, pre, nil), "queued")
			requireExtractionCompletion(t, &engine.EngineError{StatusCode: 503, Code: code}, "queued")
		})
	}
	for _, code := range []string{"official_extract_failed", "bridge_turn_timeout_invalid", "codex_authentication_required",
		"traex_tools_not_isolated", "codex_schema_failed", "codex_model_unavailable"} {
		t.Run(code+" terminal failure", func(t *testing.T) {
			requireExtractionCompletion(t, fault(code, 503, pre, nil), "failed")
			requireExtractionCompletion(t, &engine.EngineError{StatusCode: 503, Code: code}, "failed")
		})
	}
}

func requireExtractionCompletion(t *testing.T, err error, want string) {
	t.Helper()
	if got := extractionTransportUnconfirmed(err); got != (want == "unknown") {
		t.Errorf("unconfirmed(%v) = %t, want state %q", err, got, want)
	}
	phase, code := unifiedExtractionOutcome(t.Context(), engine.ExtractResult{}, err)
	state := "failed"
	switch phase {
	case "queued", "retry_backoff":
		state = "queued"
	case "unknown":
		state = "unknown"
	}
	if state != want {
		t.Errorf("completion(%v) = (%q, %q), want %q", err, state, code, want)
	}
	if want == "unknown" && isRetryableEnginePause(err) {
		t.Errorf("unconfirmed error is retryable: %v", err)
	}
	requireSecretFree(t, code, sanitizeError(err))
}

func requireSecretFree(t *testing.T, messages ...string) {
	t.Helper()
	for _, message := range messages {
		if strings.Contains(message, "raw subprocess stderr") || strings.Contains(message, "private-test-token") {
			t.Error("extraction exposed a private subprocess error")
		}
	}
}

type extractionContractEngine struct {
	*fakeEngine
	extract func(context.Context, engine.ExtractRequest) (engine.ExtractResult, error)
}

func (e *extractionContractEngine) Extract(ctx context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
	return e.extract(ctx, req)
}

func TestExtractionDispatchedFailurePersistsUnknown(t *testing.T) {
	for _, tc := range []struct {
		name, failureCode string
		fault             error
	}{
		{"two groups with lost model result", "model_unavailable", errors.New("model_unavailable")},
		{"cleanup unknown", "codex_process_cleanup_unknown", bridge.NewBridgeError("codex_process_cleanup_unknown", 503,
			bridge.DispatchPhasePreDispatch, fmt.Errorf("%s: %w", extractionTestSecret, bridge.ErrCleanupUnknown))},
		{"caller deadline with live workflow context", "provider_timeout", context.DeadlineExceeded},
	} {
		for _, immediate := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/immediate=%v", tc.name, immediate), func(t *testing.T) {
				twoGroupExtractionPersistsUnknown(t, immediate, tc.failureCode, tc.fault)
			})
		}
	}
}

func twoGroupExtractionPersistsUnknown(t *testing.T, immediate bool, failureCode string, fault error) {
	t.Helper()
	ctx := t.Context()
	calls := 0
	var runner *extractionContractEngine
	s, store, _ := testServer(t, func(cfg *Config) {
		if !immediate {
			cfg.SessionExtractFallback = 24 * time.Hour
		}
		runner = &extractionContractEngine{fakeEngine: cfg.Engine.(*fakeEngine), extract: func(callCtx context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
			calls++
			must(t, callCtx.Err())
			if req.AuthorizeWork == nil || req.AuthorizeResult == nil || req.OnGroupCommitTx == nil || req.PrepareGroupCommit == nil {
				t.Fatal("session request lacks authorization hooks")
			}
			must(t, req.AuthorizeWork(callCtx))
			must(t, req.OnDispatched())
			return engine.ExtractResult{
				PendingGroups: 2, ModelCalls: 3,
				Diagnostics: []engine.ExtractionDiagnostic{{Group: 1, Code: "lesson_source_invalid"}},
				Failure:     &engine.ExtractionDiagnostic{Group: 2, Code: failureCode},
			}, fault
		}}
		cfg.Engine = runner
	})
	must(t, setExtractionContractAccess(ctx, store, domain.AccessMaintain))
	captureCompletedQA(t, s, "p", "session", "qa")
	processExpectedInboxWork(t, s)
	if !immediate {
		agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"session"}`, http.StatusAccepted)
		processExpectedInboxWork(t, s)
	}
	must(t, ctx.Err())
	var unknown bool
	var phase, settledAt, extractError, lastError string
	must(t, store.DB().QueryRowContext(ctx, `SELECT extract_result_unknown,extract_phase,coalesce(json_extract(meta_json,'$.extract_engine_result_at'),''),
 coalesce(json_extract(meta_json,'$.extract_error_code'),''),''
 FROM messages WHERE session_id='session' AND json_extract(meta_json,'$.message_id')='qa'`).Scan(&unknown, &phase, &settledAt, &extractError, &lastError))
	if calls != 1 || !unknown || phase != "dispatched" || settledAt != "" || extractError == "" {
		t.Fatalf("calls=%d unknown=%t phase=%q result_at=%q extract_error=%q", calls, unknown, phase, settledAt, extractError)
	}
	requireSecretFree(t, extractError, lastError)
}

func setExtractionContractAccess(ctx context.Context, store *domain.Store, access domain.AccessLevel) error {
	return store.SetACLOverride(ctx, domain.ACLOverride{TargetKind: "project", TargetID: "p", AgentID: "agent", Access: &access})
}

func enqueueExtractionContractWork(t *testing.T, store *domain.Store, agent, id, kind, mode string, explicit bool) string {
	t.Helper()
	content := `"note"`
	purpose := "document"
	switch kind {
	case "capture_qa":
		content, purpose = `{"question":"q","answer":"a"}`, "qa"
	case "capture_trace":
		content, purpose = `{"tool_name":"read"}`, "tool_evidence"
	}
	task, _, err := store.EnqueueGatewayCaptureWithPurpose(t.Context(), domain.UnifiedMessage{
		TaskID: id, CaptureKey: "key-" + id, NativeIdempotencyKey: "key-" + id,
		DatasetID: "ds", ProjectID: "p", SessionID: "session", AgentID: agent, UserID: agent,
		Kind: kind, DeliveryPurpose: purpose, ArchiveState: "available", ExtractPhase: "awaiting_capture",
		PayloadJSON: fmt.Sprintf(`{"content":%s,"source_meta":{"session_id":"session"}}`, content),
		MetaJSON:    fmt.Sprintf(`{"automatic":false,"explicit_remember":%t,"extract_mode":%q}`, explicit, mode),
		EventAt:     domain.NowUTCMicro(),
	}, false)
	must(t, err)
	return task
}

func extractionContractPhase(t *testing.T, store *domain.Store, task string) (capture, phase string, unknown bool) {
	t.Helper()
	must(t, store.Reader().QueryRowContext(t.Context(), `SELECT capture_phase,extract_phase,extract_result_unknown FROM messages WHERE task_id=?`, task).Scan(&capture, &phase, &unknown))
	return
}

func TestInboxConflictReviewAutomaticAndManualModes(t *testing.T) {
	now := time.Now()
	var requests []engine.ExtractRequest
	s, store, _ := testServer(t, func(cfg *Config) {
		cfg.ConflictReviewIdleDelay = time.Minute
		cfg.ConflictReviewInterval = time.Hour
		cfg.Engine = &extractionContractEngine{fakeEngine: cfg.Engine.(*fakeEngine), extract: func(_ context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
			requests = append(requests, req)
			// The automatic review sweep has no eligible work after exhaustion.
			return engine.ExtractResult{OK: true, ModelCalls: 0}, nil
		}}
	})
	ctx := t.Context()
	worker := s.Inbox()
	worker.now = func() time.Time { return now }
	must(t, setExtractionContractAccess(ctx, store, domain.AccessMaintain))
	worker.markConflictReviewDirty("ds")
	now = now.Add(2 * time.Minute)
	processExpectedInboxWork(t, s)
	if len(requests) != 1 || requests[0].Mode != engine.ExtractModeConflictReview || !requests[0].AutomaticConflictReview {
		t.Fatalf("automatic conflict review requests: %+v", requests)
	}
	now = now.Add(2 * time.Hour)
	worked, err := worker.ProcessOnce(ctx)
	must(t, err)
	if worked || len(requests) != 1 {
		t.Fatalf("exhausted dirty dataset retriggered automatic review: worked=%t requests=%d", worked, len(requests))
	}
	task := enqueueExtractionContractWork(t, store, "agent", "manual", "document", "conflict_review", true)
	processExpectedInboxWork(t, s)
	if len(requests) != 2 || requests[1].Mode != engine.ExtractModeConflictReview || requests[1].AutomaticConflictReview {
		t.Fatalf("manual conflict review requests: %+v", requests)
	}
	_, phase, unknown := extractionContractPhase(t, store, task)
	if phase != "reviewed_empty" || unknown {
		t.Fatalf("manual review phase=%s unknown=%t", phase, unknown)
	}
}

func TestInboxDocumentRevocationBlocksIngestOrExtraction(t *testing.T) {
	for _, tc := range []struct {
		name   string
		saved  bool
		access domain.AccessLevel
	}{
		{"before raw ingest", false, domain.AccessRead},
		{"before extraction request", true, domain.AccessNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, store, fake := testServer(t, nil)
			ctx := t.Context()
			must(t, setExtractionContractAccess(ctx, store, domain.AccessMaintain))
			task := enqueueExtractionContractWork(t, store, "agent", "document", "document", "", true)
			if tc.saved {
				work, err := store.NextGatewayWork(ctx)
				must(t, err)
				if len(work) != 1 {
					t.Fatalf("expected one delivery: %v", work)
				}
				must(t, store.FinishGatewayDelivery(ctx, work[0], "entry", "doc", "hash"))
			}
			must(t, setExtractionContractAccess(ctx, store, tc.access))
			processExpectedInboxWork(t, s)
			capture, phase, unknown := extractionContractPhase(t, store, task)
			if len(fake.ingest) != 0 || len(fake.extract) != 0 || phase != "failed_permanent" || unknown {
				t.Fatalf("revoked document crossed request boundary: ingest=%d extract=%d capture=%s phase=%s unknown=%t", len(fake.ingest), len(fake.extract), capture, phase, unknown)
			}
		})
	}
}

func TestInboxDocumentRevocationBlocksPublication(t *testing.T) {
	for _, access := range []domain.AccessLevel{domain.AccessRead, domain.AccessNone} {
		t.Run(string(access), func(t *testing.T) {
			calls := 0
			var store *domain.Store
			s, settings, _ := testServer(t, func(cfg *Config) {
				cfg.Engine = &extractionContractEngine{fakeEngine: cfg.Engine.(*fakeEngine), extract: func(ctx context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
					if req.Mode != engine.ExtractModeDocuments || req.AuthorizeWork == nil || req.AuthorizeResult == nil || req.OnDocCommitTx == nil {
						t.Fatalf("document request lacks live authorization: %+v", req)
					}
					must(t, req.AuthorizeWork(ctx))
					must(t, req.OnDispatched())
					calls++
					must(t, setExtractionContractAccess(ctx, store, access))
					if err := req.AuthorizeResult(ctx); !errors.Is(err, domain.ErrForbidden) {
						t.Fatalf("result recheck = %v, want forbidden", err)
					}
					return engine.ExtractResult{ModelCalls: 1}, req.AuthorizeResult(ctx)
				}}
			})
			store = settings
			ctx := t.Context()
			must(t, setExtractionContractAccess(ctx, store, domain.AccessMaintain))
			task := enqueueExtractionContractWork(t, store, "agent", "document", "document", "", true)
			worked, err := s.Inbox().ProcessOnce(ctx)
			if !worked || !errors.Is(err, domain.ErrForbidden) {
				t.Fatalf("publication after revocation: worked=%t err=%v", worked, err)
			}
			_, phase, unknown := extractionContractPhase(t, store, task)
			if calls != 1 || phase != "failed_permanent" || unknown {
				t.Fatalf("publication after revocation: calls=%d phase=%s unknown=%t", calls, phase, unknown)
			}
		})
	}
}

func TestInboxExplicitRememberRoutingWithDeferredHookQA(t *testing.T) {
	s, store, fake := testServer(t, func(cfg *Config) {
		cfg.SessionExtractFallback = 24 * time.Hour
	})
	ctx := t.Context()
	must(t, setExtractionContractAccess(ctx, store, domain.AccessMaintain))
	captureCompletedQA(t, s, "p", "hook-session", "hook")
	processExpectedInboxWork(t, s)
	var phase, readyAt string
	must(t, store.Reader().QueryRowContext(ctx, `SELECT extract_phase,extract_ready_at FROM messages WHERE session_id='hook-session'`).Scan(&phase, &readyAt))
	if phase != "queued" || readyAt == "" || len(fake.extract) != 0 {
		t.Fatalf("hook QA did not defer: phase=%s ready=%q extracts=%d", phase, readyAt, len(fake.extract))
	}
	trace := enqueueExtractionContractWork(t, store, "agent", "trace", "capture_trace", "", true)
	processExpectedInboxWork(t, s)
	capture, phase, unknown := extractionContractPhase(t, store, trace)
	if capture != "saved" || phase != "reviewed_empty" || unknown || len(fake.extract) != 0 {
		t.Fatalf("explicit trace called extraction: capture=%s phase=%s unknown=%t requests=%v", capture, phase, unknown, fake.extract)
	}
	qa := enqueueExtractionContractWork(t, store, "agent", "explicit", "capture_qa", "", true)
	processExpectedInboxWork(t, s)
	capture, phase, unknown = extractionContractPhase(t, store, qa)
	if len(fake.extract) != 1 || fake.extract[0].Mode != engine.ExtractModeSessions || fake.extract[0].Scope.UserID != "" || capture != "saved" || phase != "reviewed_empty" || unknown {
		t.Fatalf("explicit QA did not extract immediately: capture=%s phase=%s unknown=%t requests=%v", capture, phase, unknown, fake.extract)
	}
}

func TestInboxDirectSessionQACoalescingIsolatesActorAndOrigin(t *testing.T) {
	s, store, fake := testServer(t, nil)
	ctx := t.Context()
	must(t, setExtractionContractAccess(ctx, store, domain.AccessMaintain))
	must(t, store.UpsertAgent(ctx, domain.Agent{ID: "other", Name: "Other", Kind: "codex"}))
	must(t, store.SetACLOverride(ctx, domain.ACLOverride{TargetKind: "project", TargetID: "p", AgentID: "other", Access: new(domain.AccessMaintain)}))
	head := enqueueExtractionContractWork(t, store, "agent", "head", "capture_qa", "", true)
	same := enqueueExtractionContractWork(t, store, "agent", "same-origin", "capture_qa", "", true)
	otherOrigin := enqueueExtractionContractWork(t, store, "agent", "other-origin", "capture_qa", "", false)
	otherActor := enqueueExtractionContractWork(t, store, "other", "other-actor", "capture_qa", "", true)
	for range 5 {
		processExpectedInboxWork(t, s)
	}
	if len(fake.extract) != 1 || len(fake.extract[0].ExpectedEntryIDs) != 2 {
		t.Fatalf("coalesced extraction requests: %+v", fake.extract)
	}
	for _, task := range []string{head, same, otherOrigin, otherActor} {
		_, phase, _ := extractionContractPhase(t, store, task)
		want := "queued"
		if task == head || task == same {
			want = "reviewed_empty"
		}
		if phase != want {
			t.Errorf("task %q phase = %q, want %q", task, phase, want)
		}
	}
}
