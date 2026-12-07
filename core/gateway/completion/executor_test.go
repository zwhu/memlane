package completion

import (
	"bytes"
	"context"
	"errors"
	"log"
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
	base := exitProfile(t, 0)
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
	requireTestOK(t, err)
	s := newTestServer(t, Config{Token: testToken, SharedExecutor: e, MaxConcurrency: -1, MaxBodyBytes: 1})

	direct := make(chan error, 1)
	go func() {
		_, err := e.Execute(ctx, ExecuteRequest{RawBody: []byte(testRequest)})
		direct <- err
	}()
	first := awaitCompletion(t, ctx, entered)
	awaitCompletion(t, ctx, resolved)
	awaitCompletion(t, ctx, resolved)

	httpResult := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		httpResult <- completeRequest(s, ctx)
	}()
	awaitCompletion(t, ctx, resolved)
	failCode(t, completeRequest(s, ctx), 429, "bridge_busy")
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
	second := awaitCompletion(t, ctx, entered)
	active.Store(base)
	if h, err := e.Health(ctx); err != nil || h["max_concurrency"] != 1 {
		t.Fatalf("shrink: %v, %v", h, err)
	}
	close(first)
	requireTestOK(t, awaitCompletion(t, ctx, direct))
	go func() {
		_, err := e.Execute(ctx, ExecuteRequest{RawBody: []byte(testRequest)})
		direct <- err
	}()
	// Drain the two health resolutions, HTTP slot-entry resolution, and new direct resolution.
	for range 4 {
		awaitCompletion(t, ctx, resolved)
	}
	if got := len(entered); got != 0 {
		t.Fatalf("execution bypassed the shrunk limit: %d extra executions", got)
	}
	close(second)
	if response := awaitCompletion(t, ctx, httpResult); response.Code != 200 {
		t.Fatalf("HTTP completion: %d %s", response.Code, response.Body)
	}
	close(awaitCompletion(t, ctx, entered))
	requireTestOK(t, awaitCompletion(t, ctx, direct))
}

func TestExecutorCandidateIsolation(t *testing.T) {
	candidate := exitProfile(t, 0)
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
	requireTestOK(t, err)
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
	profile := exitProfile(t, 0)
	var id string
	var execErr error = errors.New("private error")
	e, err := NewExecutor(ExecutorConfig{Gate: StaticProfileGate{profile},
		Executor: func(_ context.Context, opts bridge.ExecOptions, _ *bridge.ParsedRequest) (string, error) {
			id = opts.RequestID
			return "ok", execErr
		},
	})
	requireTestOK(t, err)
	ctx := context.Background()
	res, err := e.Execute(ctx, ExecuteRequest{RawBody: []byte(testRequest)})
	if !errors.Is(err, execErr) || res.RequestID == "" || res.RequestID != id || res.Model != profile.Model || res.TotalDur < res.ExecDur {
		t.Fatalf("failure result: %+v, %v", res, err)
	}
	s := newTestServer(t, Config{Token: testToken, SharedExecutor: e})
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
	w := completeRequest(s, ctx)
	failCode(t, w, 502, "bridge_execution_failed")
	receipt := assertReceipt(w, "bridge_execution_failed")
	if !strings.Contains(w.Body.String(), receipt) || strings.Contains(w.Body.String(), execErr.Error()) {
		t.Fatalf("unexpected failure body: %s", w.Body)
	}
	execErr = nil
	w = completeRequest(s, ctx)
	assertReceipt(w, "ok")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "chatcmpl-"+id) {
		t.Fatalf("unexpected success response: %d %s", w.Code, w.Body)
	}
}

func TestExecutorFreezesAgentDefaultsAtSlotEntry(t *testing.T) {
	base := exitProfile(t, 0)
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
	requireTestOK(t, err)
	raw := []byte(strings.Replace(testRequest, `"test"`, `"route"`, 1))
	res, err := e.Execute(context.Background(), ExecuteRequest{RawBody: raw})
	if err != nil || res.Model != "queued" || resolves != 2 {
		t.Fatalf("result: %+v, error: %v, resolutions: %d", res, err, resolves)
	}
}

func TestExecutorParsedRequestStillChecksRawBody(t *testing.T) {
	profile := exitProfile(t, 0)
	parsed, err := bridge.ParseChatRequest([]byte(testRequest), profile.Model, 0)
	requireTestOK(t, err)
	e, err := NewExecutor(ExecutorConfig{
		Gate:         StaticProfileGate{profile},
		MaxBodyBytes: 128 << 10,
		Executor: func(_ context.Context, _ bridge.ExecOptions, req *bridge.ParsedRequest) (string, error) {
			return req.Prompt, nil
		},
	})
	requireTestOK(t, err)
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

func TestSanitizeBridgeErrorSchemaReasonAllowlist(t *testing.T) {
	for _, reason := range []string{
		bridge.SchemaReasonInvalidJSON,
		bridge.SchemaReasonOutputTooLarge,
		bridge.SchemaReasonMissingRequired,
		bridge.SchemaReasonAdditionalProperty,
		bridge.SchemaReasonTypeMismatch,
		bridge.SchemaReasonSchemaMismatch,
	} {
		in := bridge.NewBridgeErrorWithSchemaReason("pi_schema_failed", 502, bridge.DispatchPhaseTerminal, nil, "lessons[0].title", reason)
		got := SanitizeBridgeError(in)
		var be *bridge.BridgeError
		if !errors.As(got, &be) || be.OutputSchemaLocation() != "lessons[0].title" || be.OutputSchemaReason() != reason || be.OutputSchemaExpected() != "" {
			t.Fatalf("reason %q: got %#v", reason, got)
		}
	}

	for _, expected := range []string{"object", "array", "string", "integer", "number", "boolean", "null"} {
		in := bridge.NewBridgeErrorWithSchemaDetail("pi_schema_failed", 502, bridge.DispatchPhaseTerminal, nil, "lessons[0].search_terms", bridge.SchemaReasonTypeMismatch, expected)
		got := SanitizeBridgeError(in)
		var be *bridge.BridgeError
		if !errors.As(got, &be) || be.OutputSchemaLocation() != "lessons[0].search_terms" ||
			be.OutputSchemaReason() != bridge.SchemaReasonTypeMismatch || be.OutputSchemaExpected() != expected {
			t.Fatalf("expected %q: got %#v", expected, got)
		}
	}

	// Raw struct literals bypassing constructors must still be scrubbed by SanitizeBridgeError.
	dirty := &bridge.BridgeError{
		Code:           "pi_schema_failed",
		Status:         502,
		Phase:          "private phase",
		SchemaLocation: "private\nsecret_key",
		SchemaReason:   "raw model text secret",
		SchemaExpected: "secret expected type",
	}
	got := SanitizeBridgeError(dirty)
	var be *bridge.BridgeError
	if !errors.As(got, &be) || be.Code != "pi_schema_failed" || be.Phase != bridge.DispatchPhaseUnknown ||
		be.OutputSchemaLocation() != "" || be.OutputSchemaReason() != "" || be.OutputSchemaExpected() != "" {
		t.Fatalf("dirty error not scrubbed: %#v", got)
	}
}

func TestExecutorLogsAllowlistedSchemaDiagnostics(t *testing.T) {
	profile := exitProfile(t, 0)
	cases := []struct {
		name           string
		execErr        error
		wantSubstrings []string
		banSubstrings  []string
	}{
		{
			name:    "status_200_stays_clean",
			execErr: nil,
			wantSubstrings: []string{
				"status=200 code=ok",
			},
			banSubstrings: []string{
				"schema_reason=",
				"schema_location=",
				"schema_expected=",
			},
		},
		{
			name:    "pi_schema_failed_reason_only",
			execErr: bridge.NewBridgeErrorWithSchemaReason("pi_schema_failed", 502, bridge.DispatchPhaseTerminal, nil, "", bridge.SchemaReasonInvalidJSON),
			wantSubstrings: []string{
				"status=502 code=pi_schema_failed",
				"schema_reason=invalid_json",
			},
			banSubstrings: []string{
				"schema_location=",
				"schema_expected=",
			},
		},
		{
			name:    "pi_schema_failed_reason_and_location",
			execErr: bridge.NewBridgeErrorWithSchemaReason("pi_schema_failed", 502, bridge.DispatchPhaseTerminal, nil, "lessons[0].title", bridge.SchemaReasonTypeMismatch),
			wantSubstrings: []string{
				"status=502 code=pi_schema_failed",
				"schema_reason=type_mismatch schema_location=lessons[0].title",
			},
			banSubstrings: []string{
				"schema_expected=",
			},
		},
		{
			name:    "pi_schema_failed_reason_location_and_expected",
			execErr: bridge.NewBridgeErrorWithSchemaDetail("pi_schema_failed", 502, bridge.DispatchPhaseTerminal, nil, "lessons[0].search_terms", bridge.SchemaReasonTypeMismatch, "array"),
			wantSubstrings: []string{
				"status=502 code=pi_schema_failed",
				"schema_reason=type_mismatch schema_location=lessons[0].search_terms schema_expected=array",
			},
		},
		{
			name: "unsafe_schema_fields_never_logged",
			execErr: &bridge.BridgeError{
				Code:           "pi_schema_failed",
				Status:         502,
				Phase:          bridge.DispatchPhaseTerminal,
				SchemaLocation: "secret\nundeclared_key",
				SchemaReason:   "private raw model output",
				SchemaExpected: "secret expected type",
			},
			wantSubstrings: []string{
				"status=502 code=pi_schema_failed",
			},
			banSubstrings: []string{
				"schema_reason=",
				"schema_location=",
				"schema_expected=",
				"secret",
				"private",
				"undeclared_key",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(previous)

			e, err := NewExecutor(ExecutorConfig{
				Gate: StaticProfileGate{profile},
				Executor: func(_ context.Context, _ bridge.ExecOptions, _ *bridge.ParsedRequest) (string, error) {
					if tc.execErr != nil {
						return "", tc.execErr
					}
					return "ok", nil
				},
			})
			requireTestOK(t, err)
			_, err = e.Execute(t.Context(), ExecuteRequest{RawBody: []byte(testRequest)})
			if (err != nil) != (tc.execErr != nil) {
				t.Fatalf("Execute err=%v, wantErr=%t", err, tc.execErr != nil)
			}
			got := logs.String()
			for _, want := range tc.wantSubstrings {
				if !strings.Contains(got, want) {
					t.Fatalf("missing %q in log:\n%s", want, got)
				}
			}
			for _, ban := range tc.banSubstrings {
				if strings.Contains(got, ban) {
					t.Fatalf("unexpected %q in log:\n%s", ban, got)
				}
			}
		})
	}
}
