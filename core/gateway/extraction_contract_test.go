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
	state, message := extractionCompletion(engine.ExtractResult{}, err, nil)
	if state != want {
		t.Errorf("completion(%v) = (%q, %q), want %q", err, state, message, want)
	}
	if want == "unknown" && isRetryableEnginePause(err) {
		t.Errorf("unconfirmed error is retryable: %v", err)
	}
	requireSecretFree(t, message, sanitizeError(err))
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
		cfg.SessionExtractFallback = 24 * time.Hour
		runner = &extractionContractEngine{fakeEngine: cfg.Engine.(*fakeEngine), extract: func(callCtx context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
			calls++
			must(t, callCtx.Err())
			if req.AuthorizeWork == nil || req.AuthorizeResult == nil || req.GuardPublication == nil ||
				req.AuthorizeSessionWork == nil || req.AuthorizeSessionResult == nil || req.GuardSessionPublication == nil {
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
	if immediate {
		item := enqueueExtractionContractRemember(t, store, "qa", "capture_qa", `{"content":{"question":"q","answer":"a"}}`, true)
		must(t, store.ConfirmCaptureStored(ctx, item, "entry-qa", "doc-qa"))
		confirmed, err := runImmediateCaptureExtraction(ctx, store, runner, []domain.CaptureInboxItem{item},
			engine.ExtractRequest{Scope: engine.Scope{DatasetID: "ds"}, Mode: engine.ExtractModeSessions, SessionIDs: []string{item.SessionID}}, false)
		if len(confirmed) != 0 || !errors.Is(err, errExtractionResultUnconfirmed) {
			t.Fatalf("immediate extraction = (%+v, %v)", confirmed, err)
		}
	} else {
		captureCompletedQA(t, s, "p", "session", "qa")
		processExpectedInboxWork(t, s)
		agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"session"}`, http.StatusAccepted)
		job, err := store.ClaimNextSessionFlushExcludingDatasets(ctx, nil)
		must(t, err)
		worked, err := s.Inbox().finishSessionFlushJob(ctx, job)
		must(t, err)
		if !worked {
			t.Fatal("session flush did not settle the dispatched attempt")
		}
	}
	must(t, ctx.Err())
	var unknown bool
	var phase, settledAt, extractError, lastError string
	must(t, store.DB().QueryRowContext(ctx, `SELECT extract_result_unknown,extract_work_phase,extract_engine_result_at,extract_error,last_error
		FROM capture_messages WHERE session_id='session' AND message_id='qa'`).Scan(&unknown, &phase, &settledAt, &extractError, &lastError))
	if calls != 1 || !unknown || phase != "dispatched" || settledAt != "" || extractError == "" {
		t.Fatalf("calls=%d unknown=%t phase=%q result_at=%q extract_error=%q", calls, unknown, phase, settledAt, extractError)
	}
	requireSecretFree(t, extractError, lastError)
}

func setExtractionContractAccess(ctx context.Context, store *domain.Store, access domain.AccessLevel) error {
	return store.SetACLOverride(ctx, domain.ACLOverride{TargetKind: "project", TargetID: "p", AgentID: "agent", Access: &access})
}

func enqueueExtractionContractRemember(t *testing.T, store *domain.Store, id, kind, payload string, inline bool) domain.CaptureInboxItem {
	t.Helper()
	item := domain.CaptureInboxItem{
		ID: id, ProjectID: "p", DatasetID: "ds", AgentID: "agent", SessionID: "session",
		MessageID: id, CaptureKey: "key-" + id, Kind: kind, PayloadJSON: payload,
	}
	out, err := store.SubmitRememberCapture(t.Context(), domain.EnqueueCaptureInput{
		Inbox: item,
		Receipt: domain.CaptureReceipt{CaptureKey: item.CaptureKey, UserID: "owner", DatasetID: item.DatasetID, SessionID: item.SessionID,
			MessageID: item.MessageID, PayloadSHA256: "digest-" + id, EntryType: kind},
	}, nil, inline)
	must(t, err)
	return out.InboxItem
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
	item := enqueueExtractionContractRemember(t, store, "manual", "document", `{"content":"note","extract_mode":"conflict_review"}`, false)
	processExpectedInboxWork(t, s)
	if len(requests) != 2 || requests[1].Mode != engine.ExtractModeConflictReview || requests[1].AutomaticConflictReview {
		t.Fatalf("manual conflict review requests: %+v", requests)
	}
	detail, err := store.GetCaptureTaskDetail(ctx, item.ID)
	must(t, err)
	if detail.Item.Status != "succeeded" {
		t.Fatalf("manual review status: %+v", detail)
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
			item := enqueueExtractionContractRemember(t, store, "document", "document", `{"content":"note"}`, tc.saved)
			if tc.saved {
				must(t, store.ConfirmCaptureAndHandoff(ctx, item, "entry", "doc"))
			}
			must(t, setExtractionContractAccess(ctx, store, tc.access))
			processExpectedInboxWork(t, s)
			detail, err := store.GetCaptureTaskDetail(ctx, item.ID)
			must(t, err)
			var startedAt string
			must(t, store.DB().QueryRowContext(ctx, `SELECT extract_request_started_at FROM capture_messages WHERE id=?`, item.ID).Scan(&startedAt))
			if len(fake.ingest) != 0 || len(fake.extract) != 0 || detail.Item.Status != "failed" ||
				detail.ExtractResultUnknown || detail.ExtractEngineResultAt != "" || startedAt != "" {
				t.Fatalf("revoked document crossed request boundary: ingest=%d extract=%d started=%q task=%+v",
					len(fake.ingest), len(fake.extract), startedAt, detail)
			}
		})
	}
}

func TestInboxDocumentRevocationBlocksPublication(t *testing.T) {
	for _, access := range []domain.AccessLevel{domain.AccessRead, domain.AccessNone} {
		t.Run(string(access), func(t *testing.T) {
			calls, publishes := 0, 0
			var store *domain.Store
			s, settings, _ := testServer(t, func(cfg *Config) {
				cfg.Engine = &extractionContractEngine{fakeEngine: cfg.Engine.(*fakeEngine), extract: func(ctx context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
					if req.Mode != engine.ExtractModeDocuments || req.AuthorizeWork == nil || req.AuthorizeResult == nil || req.GuardPublication == nil {
						t.Fatalf("document request lacks live authorization: %+v", req)
					}
					must(t, req.AuthorizeWork(ctx))
					must(t, req.OnDispatched())
					calls++
					must(t, setExtractionContractAccess(ctx, store, access))
					if err := req.AuthorizeResult(ctx); !errors.Is(err, domain.ErrForbidden) {
						t.Fatalf("result recheck = %v, want forbidden", err)
					}
					err := req.GuardPublication(ctx, func() error { publishes++; return nil })
					if !errors.Is(err, domain.ErrForbidden) {
						t.Fatalf("publication guard = %v, want forbidden", err)
					}
					return engine.ExtractResult{ModelCalls: 1}, err
				}}
			})
			store = settings
			ctx := t.Context()
			must(t, setExtractionContractAccess(ctx, store, domain.AccessMaintain))
			item := enqueueExtractionContractRemember(t, store, "document", "document", `{"content":"note"}`, false)
			processExpectedInboxWork(t, s)
			detail, err := store.GetCaptureTaskDetail(ctx, item.ID)
			must(t, err)
			if calls != 1 || publishes != 0 || detail.Item.Status != "failed" || detail.ExtractWorkPhase != "failed" ||
				detail.ExtractEngineResultAt != "" || detail.ExtractResultUnknown {
				t.Fatalf("publication after revocation: calls=%d publishes=%d task=%+v", calls, publishes, detail)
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
	job, err := store.GetSessionFlushJob(ctx, "ds", "hook-session")
	must(t, err)
	if job.Status != "pending" || job.ReadyAt == "" || len(fake.extract) != 0 {
		t.Fatalf("Hook QA did not defer: job=%+v extracts=%d", job, len(fake.extract))
	}

	trace := enqueueExtractionContractRemember(t, store, "trace", "capture_trace", `{"content":{"tool_name":"read"},"engine_user_id":""}`, false)
	processExpectedInboxWork(t, s)
	traceDetail, err := store.GetCaptureTaskDetail(ctx, trace.ID)
	must(t, err)
	if traceDetail.Item.Status != "succeeded" || traceDetail.ExtractWorkPhase != "not_required" || len(fake.extract) != 0 {
		t.Fatalf("explicit trace did not complete without extraction: task=%+v calls=%d", traceDetail, len(fake.extract))
	}
	if _, err := store.GetSessionFlushJob(ctx, "ds", trace.SessionID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("explicit trace unexpectedly scheduled session extraction: %v", err)
	}

	qa := enqueueExtractionContractRemember(t, store, "explicit", "capture_qa", `{"content":{"question":"q","answer":"a"},"engine_user_id":""}`, false)
	processExpectedInboxWork(t, s)
	qaDetail, err := store.GetCaptureTaskDetail(ctx, qa.ID)
	must(t, err)
	if len(fake.extract) != 1 || fake.extract[0].Mode != engine.ExtractModeSessions || fake.extract[0].Scope.UserID != "" ||
		qaDetail.Item.Status != "succeeded" || qaDetail.ExtractWorkPhase != "succeeded" {
		t.Fatalf("explicit QA did not extract immediately: task=%+v requests=%+v", qaDetail, fake.extract)
	}
}

func TestInboxDirectSessionQACoalescingIsolatesActorAndOrigin(t *testing.T) {
	s, store, fake := testServer(t, nil)
	ctx := t.Context()
	must(t, setExtractionContractAccess(ctx, store, domain.AccessMaintain))
	const payload = `{"engine_user_id":"","content":{"question":"q","answer":"a"}}`
	head := enqueueExtractionContractRemember(t, store, "head", "capture_qa", payload, true)
	sameOrigin := enqueueExtractionContractRemember(t, store, "same-origin", "capture_qa", payload, false)
	otherOrigin, err := store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{
		ID: "other-origin", ProjectID: head.ProjectID, DatasetID: head.DatasetID, AgentID: head.AgentID,
		SessionID: head.SessionID, MessageID: "other-origin-message", Kind: head.Kind, PayloadJSON: payload,
	})
	must(t, err)
	otherActor, err := store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{
		ID: "other-actor", ProjectID: head.ProjectID, DatasetID: head.DatasetID, AgentID: "different-agent",
		SessionID: head.SessionID, MessageID: "other-actor-message", Kind: head.Kind, PayloadJSON: head.PayloadJSON,
	})
	must(t, err)

	worked, err := s.Inbox().finishInboxItem(ctx, head, false)
	must(t, err)
	if !worked || len(fake.extract) != 1 || len(fake.extract[0].ExpectedEntryIDs) != 2 {
		t.Fatalf("coalesced extraction: worked=%t requests=%+v", worked, fake.extract)
	}
	for _, item := range []domain.CaptureInboxItem{head, sameOrigin, otherOrigin, otherActor} {
		current, err := store.GetInboxItem(ctx, item.ID)
		must(t, err)
		want := "pending"
		if item.ID == head.ID || item.ID == sameOrigin.ID {
			want = "succeeded"
		}
		if current.Status != want {
			t.Errorf("task %q status = %q, want %q", item.ID, current.Status, want)
		}
	}
}
