package completion

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zwhu/memlane/kit/agents/bridge"
)

func TestExecutorSharesHTTPAdmissionAndDynamicSlots(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	base := setupProfile(t, "#!/bin/sh\nexit 0\n")
	base.MaxConcurrency = 1
	grown := *base
	grown.MaxConcurrency = 2
	var active atomic.Pointer[ActiveProfile]
	active.Store(base)
	resolved := make(chan struct{}, 16)
	entered := make(chan chan struct{}, 3)
	e, err := NewExecutor(ExecutorConfig{
		MaxConcurrency: 1, MaxInflight: 2,
		Gate: gateFunc(func(context.Context) (*ActiveProfile, error) {
			p := active.Load()
			resolved <- struct{}{}
			return p, nil
		}),
		Executor: func(ctx context.Context, _ bridge.ExecOptions, _ *bridge.ParsedRequest) (string, error) {
			release := make(chan struct{})
			entered <- release
			select {
			case <-release:
				return "ok", nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(Config{Token: testToken, SharedExecutor: e, MaxConcurrency: -1, MaxBodyBytes: 1})
	if err != nil {
		t.Fatal(err)
	}

	direct := make(chan error, 1)
	go func() {
		_, err := e.Execute(ctx, ExecuteRequest{RawBody: []byte(testRequest)})
		direct <- err
	}()
	first := awaitExecutor(t, ctx, entered)
	awaitExecutor(t, ctx, resolved)
	awaitExecutor(t, ctx, resolved)

	httpResult := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		httpResult <- request(s, ctx, http.MethodPost, "/v1/chat/completions", testToken, testRequest)
	}()
	awaitExecutor(t, ctx, resolved)
	failCode(t, request(s, ctx, http.MethodPost, "/v1/chat/completions", testToken, testRequest), 429, "bridge_busy")
	_, err = e.Execute(ctx, ExecuteRequest{RawBody: []byte(testRequest)})
	if status, code := failureStatusAndCode(err); status != 429 || code != "bridge_busy" {
		t.Fatalf("direct overflow = %v", err)
	}
	if got := len(entered); got != 0 {
		t.Fatalf("HTTP bypassed the occupied slot: %d extra executions", got)
	}

	active.Store(&grown)
	if h, err := e.Health(ctx); err != nil || h["max_concurrency"] != 2 {
		t.Fatalf("grow: %v, %v", h, err)
	}
	second := awaitExecutor(t, ctx, entered)
	active.Store(base)
	if h, err := e.Health(ctx); err != nil || h["max_concurrency"] != 1 {
		t.Fatalf("shrink: %v, %v", h, err)
	}
	close(first)
	if err := awaitExecutor(t, ctx, direct); err != nil {
		t.Fatal(err)
	}
	go func() {
		_, err := e.Execute(ctx, ExecuteRequest{RawBody: []byte(testRequest)})
		direct <- err
	}()
	// Drain the two health resolutions, HTTP slot-entry resolution, and new direct resolution.
	for range 4 {
		awaitExecutor(t, ctx, resolved)
	}
	if got := len(entered); got != 0 {
		t.Fatalf("execution bypassed the shrunk limit: %d extra executions", got)
	}
	close(second)
	if response := takeResponse(t, ctx, httpResult); response.Code != 200 {
		t.Fatalf("HTTP completion: %d %s", response.Code, response.Body)
	}
	close(awaitExecutor(t, ctx, entered))
	if err := awaitExecutor(t, ctx, direct); err != nil {
		t.Fatal(err)
	}
}

func awaitExecutor[T any](t *testing.T, ctx context.Context, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-ctx.Done():
		t.Fatal("timed out waiting for completion")
		var zero T
		return zero
	}
}

func TestExecutorCandidateIsolation(t *testing.T) {
	candidate := setupProfile(t, "#!/bin/sh\nexit 0\n")
	candidate.Model = "candidate"
	candidate.Defaults.Model = candidate.Model
	candidate.MaxConcurrency = 8
	raw := []byte(strings.Replace(testRequest, "test", candidate.Model, 1))
	var options bridge.ExecOptions
	var trace bridge.TraceEvent
	e, err := NewExecutor(ExecutorConfig{
		Gate: gateFunc(func(context.Context) (*ActiveProfile, error) {
			t.Fatal("candidate consulted the active gate")
			return nil, nil
		}),
		Executor: func(_ context.Context, opts bridge.ExecOptions, _ *bridge.ParsedRequest) (string, error) {
			options = opts
			opts.OnTrace(bridge.TraceEvent{RequestID: opts.RequestID})
			return "ok", nil
		},
		BridgeOptionsCustomizer: func(opts *bridge.ExecOptions) { opts.SchemaName = "candidate_schema" },
		OnTrace:                 func(event bridge.TraceEvent) { trace = event },
	})
	if err != nil {
		t.Fatal(err)
	}
	e.applyEffectiveLimit(2, 7)
	res, err := e.ExecuteWithProfile(context.Background(), candidate, ExecuteRequest{RawBody: raw})
	if err != nil || res.Model != candidate.Model || res.Content != "ok" || res.RequestID == "" {
		t.Fatalf("candidate: %+v, %v", res, err)
	}
	if options.BridgeProvider != "openai" || options.Model != candidate.Model ||
		options.ClientName != "memlane_completion" || options.PermissionProfile != "memlane_completion" ||
		options.AgentName != "memlane-processing" || options.ProcessingEnvKey != "MEMLANE_PROCESSING_SESSION" ||
		options.SchemaEventPrefix != "memlane_schema" || options.SchemaName != "candidate_schema" ||
		options.IdleTimeout != 90*time.Second || trace.RequestID != res.RequestID {
		t.Fatalf("candidate options or trace: %+v, %+v", options, trace)
	}
	invalid := *candidate
	invalid.BridgeProvider = "google"
	res, err = e.ExecuteWithProfile(context.Background(), &invalid, ExecuteRequest{RawBody: raw})
	if status, code := failureStatusAndCode(err); res.RequestID != "" || status != 409 || code != "bridge_profile_mismatch" {
		t.Fatalf("invalid candidate: %+v, %v", res, err)
	}
	if e.currentLimit() != 2 || e.appliedSeq != 7 || e.resolveSeq.Load() != 0 {
		t.Fatal("candidate changed active concurrency state")
	}
}

func TestExecutorFailureReceipt(t *testing.T) {
	profile := setupProfile(t, "#!/bin/sh\nexit 0\n")
	var id string
	var execErr error = errors.New("private error")
	e, err := NewExecutor(ExecutorConfig{Gate: StaticProfileGate{profile},
		Executor: func(_ context.Context, opts bridge.ExecOptions, _ *bridge.ParsedRequest) (string, error) {
			id = opts.RequestID
			return "ok", execErr
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	res, err := e.Execute(ctx, ExecuteRequest{RawBody: []byte(testRequest)})
	if !errors.Is(err, execErr) || res.RequestID == "" || res.RequestID != id || res.Model != profile.Model || res.TotalDur < res.ExecDur {
		t.Fatalf("failure result: %+v, %v", res, err)
	}
	s, err := NewServer(Config{Token: testToken, SharedExecutor: e})
	if err != nil {
		t.Fatal(err)
	}
	assertReceipt := func(w *httptest.ResponseRecorder, code string) string {
		t.Helper()
		receipt := w.Header().Get("X-Memlane-Bridge-Receipt")
		pattern := "^memlane-bridge " + code + ` ref:[0-9a-f]{4}(\.[0-9a-f]{4}){7}$`
		if w.Header().Get("X-Memlane-Bridge-Request-Id") != id ||
			!regexp.MustCompile(pattern).MatchString(receipt) ||
			strings.ReplaceAll(strings.TrimPrefix(receipt, "memlane-bridge "+code+" ref:"), ".", "") != id {
			t.Fatalf("receipt %q, headers %v, want ID %q", receipt, w.Header(), id)
		}
		return receipt
	}
	w := request(s, ctx, http.MethodPost, "/v1/chat/completions", testToken, testRequest)
	failCode(t, w, 502, "bridge_execution_failed")
	receipt := assertReceipt(w, "bridge_execution_failed")
	if !strings.Contains(w.Body.String(), receipt) || strings.Contains(w.Body.String(), execErr.Error()) {
		t.Fatalf("unexpected failure body: %s", w.Body)
	}
	execErr = nil
	w = request(s, ctx, http.MethodPost, "/v1/chat/completions", testToken, testRequest)
	assertReceipt(w, "ok")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "chatcmpl-"+id) {
		t.Fatalf("unexpected success response: %d %s", w.Code, w.Body)
	}
}

func TestExecutorFreezesAgentDefaultsAtSlotEntry(t *testing.T) {
	base := setupProfile(t, "#!/bin/sh\nexit 0\n")
	base.FollowAgentDefaults = true
	base.RouteModel = "route"
	queued := *base
	defaults := *base.Defaults
	defaults.Model = "queued"
	queued.Defaults = &defaults
	var resolves int
	e, err := NewExecutor(ExecutorConfig{
		Gate: gateFunc(func(context.Context) (*ActiveProfile, error) {
			resolves++
			if resolves == 1 {
				return base, nil
			}
			return &queued, nil
		}),
		Executor: func(_ context.Context, opts bridge.ExecOptions, _ *bridge.ParsedRequest) (string, error) {
			if opts.Model != "queued" || opts.Defaults.Model != "queued" {
				t.Errorf("did not freeze queued defaults: %+v", opts)
			}
			return "ok", nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	raw := []byte(strings.Replace(testRequest, `"test"`, `"route"`, 1))
	res, err := e.Execute(context.Background(), ExecuteRequest{RawBody: raw})
	if err != nil || res.Model != "queued" || resolves != 2 {
		t.Fatalf("result: %+v, error: %v, resolutions: %d", res, err, resolves)
	}
}

func TestExecutorParsedRequestStillChecksRawBody(t *testing.T) {
	profile := setupProfile(t, "#!/bin/sh\nexit 0\n")
	parsed, err := bridge.ParseChatRequest([]byte(testRequest), profile.Model, 0)
	if err != nil {
		t.Fatal(err)
	}
	e, err := NewExecutor(ExecutorConfig{
		Gate:         StaticProfileGate{profile},
		MaxBodyBytes: 128 << 10,
		Executor: func(_ context.Context, _ bridge.ExecOptions, req *bridge.ParsedRequest) (string, error) {
			return req.Prompt, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	res, err := e.Execute(ctx, ExecuteRequest{Parsed: parsed})
	if err != nil || res.Content != parsed.Prompt {
		t.Fatalf("parsed-only request: %+v, %v", res, err)
	}
	largeSchema := strings.TrimSuffix(testRequest, "}") +
		`,"response_format":{"type":"json_schema","json_schema":{"schema":{"description":"` +
		strings.Repeat("x", 64<<10) + `"}}}}`
	for _, test := range []struct {
		raw    string
		status int
		code   string
	}{
		{strings.Repeat("x", (128<<10)+1), 413, "request_body_too_large"},
		{largeSchema, 400, "codex_schema_invalid"},
		{strings.Replace(testRequest, `"test"`, `"wrong"`, 1), 400, "codex_model_mismatch"},
	} {
		res, err := e.Execute(ctx, ExecuteRequest{RawBody: []byte(test.raw), Parsed: parsed})
		if status, code := failureStatusAndCode(err); status != test.status || code != test.code || res.RequestID != "" {
			t.Fatalf("want %d %s, got %+v, %v", test.status, test.code, res, err)
		}
	}
}
