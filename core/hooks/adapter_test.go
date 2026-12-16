package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func privateKey(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agent.key")
	requireOK(t, os.WriteFile(path, []byte("test-agent-key\n"), 0o600))
	return path
}

func TestHookEvents(t *testing.T) {
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	dir := t.TempDir()
	scope := `"session_id":"session","cwd":` + string(mustJSON(t, dir)) + `,"workspace_roots":[` + string(mustJSON(t, dir)) + `]`
	type request struct {
		path string
		body object
	}
	requests := make(chan request, 20)
	client := localHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "test-agent-key" || r.Method != "POST" {
			t.Error("wrong gateway authentication or method")
		}
		var body object
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		requests <- request{r.URL.Path, body}
		if r.URL.Path == "/recall" {
			if _, err := io.WriteString(w, `{"hits":[{"title":"Lesson","snippet":"Use the contract"},{"title":"  "}]}`); err != nil {
				t.Error(err)
			}
		} else {
			w.WriteHeader(202)
		}
	})
	cfg := Config{GatewayURL: "http://127.0.0.1:1234", KeyFile: privateKey(t), HTTPClient: client}
	// Codex covers the shared event protocol. Other hosts cover their own identity,
	// workspace selection, response envelopes, and native event names.
	for _, tc := range []struct{ host, event, fields, path, kind string }{
		{HostCodex, SessionStart, "", "", ""},
		{HostCodex, UserPromptSubmit, `,"prompt":"  question  "`, "/recall", ""},
		{HostCodex, PostToolUse, `,"tool_name":"bash","tool_use_id":"a","tool_input":{"cmd":"x"},"tool_response":"ok"`, "/ingest", "capture_trace"},
		{HostCodex, PostToolUseFailure, `,"origin_function":"bash","call_id":"b","error":{"message":"failed"}`, "/ingest", "capture_trace"},
		{HostCodex, Stop, `,"question":"q","last_assistant_message":"a","turn_id":"turn"`, "/ingest", "capture_qa"},
		{HostCodex, SessionEnd, `,"question":"q","answer":"a","event_id":"event"`, "/ingest", "capture_qa"},
		{HostCodex, PostToolUse, `,"tool_name":"memlane_test"`, "", ""},
		{HostCodex, PostToolUse, `,"tool_name":"cognee_recall"`, "", ""},
		{HostTraeIDE, UserPromptSubmit, `,"prompt":"  question  "`, "/recall", ""},
		{HostTraeIDE, PostToolUse, `,"tool_name":"bash","tool_use_id":"a","tool_input":{"cmd":"x"},"tool_response":"ok"`, "/ingest", "capture_trace"},
		{HostTraeIDE, Stop, `,"question":"q","last_assistant_message":"a","turn_id":"turn"`, "/ingest", "capture_qa"},
		{HostTraeX, UserPromptSubmit, `,"prompt":"  question  "`, "/recall", ""},
		{HostTraeX, PostToolUse, `,"tool_name":"bash","tool_use_id":"a","tool_input":{"cmd":"x"},"tool_response":"ok"`, "/ingest", "capture_trace"},
		{HostTraeX, PostToolUseFailure, `,"origin_function":"bash","call_id":"b","error":{"message":"failed"}`, "/ingest", "capture_trace"},
		{HostTraeX, Stop, `,"question":"q","last_assistant_message":"a","turn_id":"turn"`, "/ingest", "capture_qa"},
		{HostAntigravity, UserPromptSubmit, `,"prompt":"  question  "`, "/recall", ""},
		{HostAntigravity, Stop, `,"question":"q","last_assistant_message":"a","turn_id":"turn"`, "/ingest", "capture_qa"},
		{HostAntigravity, PostToolUse, `,"tool_name":"cognee_recall"`, "", ""},
		{HostPi, Stop, `,"question":"q","last_assistant_message":"a","turn_id":"turn"`, "/ingest", "capture_qa"},
		{HostPi, SessionEnd, `,"question":"q","answer":"a","event_id":"event"`, "/ingest", "capture_qa"},
		{HostPi, "recall", `,"query":"question"`, "/recall", ""},
		{HostPi, "capture", `,"event_id":"event","entry":{"type":"trace","origin_function":"bash","call_id":"pi"}`, "/ingest", "capture_trace"},
		{HostPi, "capture", `,"entry":{"question":"q","answer":"a"}`, "/ingest", "capture_qa"},
	} {
		host := tc.host
		t.Run(host+"/"+tc.event, func(t *testing.T) {
			out, err := Handle(context.Background(), host, tc.event, []byte("{"+scope+tc.fields+"}"), cfg)
			requireOK(t, err)
			if tc.path == "" {
				if len(requests) != 0 || string(out) != "{}" {
					t.Fatalf("unexpected operation: %s", out)
				}
				return
			}
			select {
			case got := <-requests:
				wantSession := "session"
				if host == HostAntigravity {
					wantSession = "antigravity-session"
				}
				reject(t, got.path != tc.path || got.body["workspace"] != dir || got.body["session_id"] != wantSession, "%+v", got)
				if tc.path == "/recall" {
					if _, hasInclude := got.body["include_session_context"]; hasInclude ||
						got.body["query"] != "question" || got.body["channel"] != "automatic" ||
						got.body["mode"] != "chunks" || got.body["kind"] != "distilled" || got.body["limit"] != float64(5) ||
						!bytes.Contains(out, []byte("Lesson: Use the contract")) {
						t.Fatalf("%+v %s", got, out)
					}
					if _, err := time.Parse(time.RFC3339, stringField(got.body, "prompt_time")); err != nil {
						t.Fatalf("missing or invalid prompt_time: %+v (%v)", got.body, err)
					}
					outputKey := "hookSpecificOutput"
					switch host {
					case HostPi:
						outputKey = "context"
					case HostAntigravity:
						outputKey = "injectSteps"
					}
					reject(t, !bytes.Contains(out, []byte(outputKey)), "%s", out)
					return
				}
				want := "{}"
				if host == HostPi && (tc.event == "capture" || tc.event == Stop || tc.event == SessionEnd) {
					want = `{"status":"complete"}`
				}
				reject(t, string(out) != want || got.body["kind"] != tc.kind || got.body["host"] != CanonicalHost(host), "%+v %s", got, out)
				content := got.body["content"].(object)
				if _, err := time.Parse(time.RFC3339, content["time"].(string)); err != nil {
					t.Fatal(err)
				}
				switch tc.event {
				case PostToolUse:
					wantStatus := "success"
					if host == HostCodex {
						wantStatus = "unknown"
					}
					if content["status"] != wantStatus || got.body["message_id"] != "tool:a" {
						t.Fatal(got)
					}
				case PostToolUseFailure:
					if content["status"] != "error" || content["error_message"] != "failed" || got.body["message_id"] != "tool:b" {
						t.Fatal(got)
					}
				case Stop:
					if content["answer"] != "a" || got.body["message_id"] != "turn" || got.body["turn_id"] != "turn" || content["context"].(object)["date"] == "" {
						t.Fatal(got)
					}
				case SessionEnd:
					select {
					case endReq := <-requests:
						reject(t,
							endReq.path != "/session-end" || endReq.body["workspace"] != dir ||
								endReq.body["session_id"] != wantSession || endReq.body["host"] != CanonicalHost(host),
							"unexpected /session-end request: %+v", endReq)
					default:
						t.Fatal("expected /session-end request after SessionEnd /ingest")
					}
				}
			default:
				t.Fatal("no forwarded request")
			}
		})
	}
}

func TestTraeIDEHookEventSpelling(t *testing.T) {
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	var requests int
	cfg := Config{
		GatewayURL: "http://127.0.0.1:1234", KeyFile: privateKey(t),
		HTTPClient: localHandler(func(w http.ResponseWriter, r *http.Request) {
			requests++
			if r.Method != http.MethodPost || r.URL.Path != "/ingest" {
				t.Errorf("unexpected gateway request: %s %s", r.Method, r.URL.Path)
			}
			w.WriteHeader(http.StatusAccepted)
		}),
	}
	input := `{"session_id":"session","cwd":` + string(mustJSON(t, t.TempDir())) +
		`,"tool_name":"bash","tool_use_id":"a","tool_input":{"cmd":"x"},"tool_response":"ok"}`
	ctx := context.Background()
	if _, err := Handle(ctx, HostTraeIDE, "post_tool_use", []byte(input), cfg); !errors.Is(err, ErrEvent) {
		t.Fatalf("Handle for snake_case event: %v", err)
	}
	var out bytes.Buffer
	if err := Run(ctx, HostTraeIDE, "post_tool_use", strings.NewReader(input), &out, cfg); err != nil || out.String() != "{}\n" || requests != 0 {
		t.Fatalf("Run for snake_case event: output=%q requests=%d err=%v", out.String(), requests, err)
	}
	if _, err := Handle(ctx, HostTraeIDE, PostToolUse, []byte(input), cfg); err != nil || requests != 1 {
		t.Fatalf("Handle for PascalCase event: requests=%d err=%v", requests, err)
	}
}

func TestCaptureQAPreservesDates(t *testing.T) {
	const date = "2026-11-20"
	const promptTime = "2026-11-24T23:55:00Z"
	const eventTime = "2026-11-24T23:59:00Z"
	for _, tc := range []struct {
		name       string
		context    any
		promptTime string
		eventTime  string
		want       object
	}{
		{"explicit date in map", object{"date": date, "source": "host"}, promptTime, eventTime, object{"date": date, "source": "host"}},
		{"explicit date in JSON", `{"date":"2026-11-20","source":"host"}`, "", "", object{"date": date, "source": "host"}},
		{"prompt time", object{"source": "host"}, promptTime, "", object{"source": "host"}},
		{"event time", nil, "", eventTime, nil},
		{"default date", object{"source": "host"}, "", "", object{"source": "host"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fields := object{"question": "q", "answer": "a", "context": tc.context}
			if tc.promptTime != "" {
				fields["prompt_time"] = tc.promptTime
			}
			if tc.eventTime != "" {
				fields["time"] = tc.eventTime
			}
			kind, _, content := capture(fields, Stop)
			reject(t, kind != "capture_qa", "kind = %q, want capture_qa", kind)
			if got := stringField(content, "prompt_time"); got != tc.promptTime {
				t.Errorf("prompt_time = %q, want %q", got, tc.promptTime)
			}
			gotTime := stringField(content, "time")
			capturedAt, err := time.Parse(time.RFC3339, gotTime)
			requireOK(t, err)
			if tc.eventTime != "" && gotTime != tc.eventTime {
				t.Errorf("time = %q, want %q", gotTime, tc.eventTime)
			}
			if tc.name == "default date" {
				tc.want["date"] = capturedAt.Local().Format("2006-01-02")
				if _, ok := tc.context.(object)["date"]; ok {
					t.Error("capture mutated the incoming context")
				}
			}
			gotContext, present := content["context"]
			if tc.want == nil {
				if present {
					t.Errorf("unexpected context = %#v", gotContext)
				}
			} else if !reflect.DeepEqual(gotContext, tc.want) {
				t.Errorf("context = %#v, want %#v", gotContext, tc.want)
			}
		})
	}
}

func scopedPayload(t *testing.T, workspace, session string, fields object) []byte {
	t.Helper()
	if fields == nil {
		fields = object{}
	}
	fields["cwd"], fields["session_id"] = workspace, session
	return mustJSON(t, fields)
}

func hookGateway(t *testing.T, handler http.HandlerFunc) Config {
	t.Helper()
	return Config{GatewayURL: "http://127.0.0.1:1234", KeyFile: privateKey(t), HTTPClient: localHandler(handler)}
}

type recordedHook struct {
	path string
	body object
}

func recordGateway(t *testing.T, response func(http.ResponseWriter, *http.Request)) (Config, chan recordedHook) {
	t.Helper()
	requests := make(chan recordedHook, 20)
	cfg := hookGateway(t, func(w http.ResponseWriter, r *http.Request) {
		requests <- recordedHook{r.URL.Path, requireResult(decodeRequest(r)).ok(t)}
		response(w, r)
	})
	return cfg, requests
}

func decodeRequest(r *http.Request) (object, error) {
	var body object
	err := json.NewDecoder(r.Body).Decode(&body)
	return body, err
}

func ingestGateway(t *testing.T) (Config, chan object) {
	t.Helper()
	requests := make(chan object, 20)
	cfg := hookGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ingest" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		requests <- requireResult(decodeRequest(r)).ok(t)
		w.WriteHeader(http.StatusAccepted)
	})
	return cfg, requests
}

func capturedHook(t *testing.T, host, event string, input []byte, cfg Config, requests chan object) object {
	t.Helper()
	neutralHook(t, host, event, input, cfg)
	return receiveHook(t, requests)
}

func skippedHook[T any](t *testing.T, host, event string, input []byte, cfg Config, requests chan T) {
	t.Helper()
	neutralHook(t, host, event, input, cfg)
	reject(t, len(requests) != 0, "%s %s forwarded %d unexpected requests", host, event, len(requests))
}

func runNeutralHook(t *testing.T, host, event string, input []byte, cfg Config) {
	t.Helper()
	var out bytes.Buffer
	err := Run(context.Background(), host, event, bytes.NewReader(input), &out, cfg)
	reject(t, err != nil || out.String() != neutral+"\n", "%s %s did not fail open: %q, %v", host, event, out.String(), err)
}

func neutralHook(t *testing.T, host, event string, input []byte, cfg Config) {
	t.Helper()
	out, err := Handle(context.Background(), host, event, input, cfg)
	reject(t, err != nil || string(out) != neutral, "neutral %s %s: output=%q, err=%v", host, event, out, err)
}

func receiveHook[T any](t *testing.T, requests chan T) T {
	t.Helper()
	select {
	case result := <-requests:
		return result
	default:
		t.Fatal("expected a forwarded gateway request")
		var zero T
		return zero
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	requireOK(t, err)
	return b
}

func TestHookFailsOpen(t *testing.T) {
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	key := privateKey(t)
	symlink := filepath.Join(t.TempDir(), "link")
	requireOK(t, os.Symlink(key, symlink))
	loose := filepath.Join(t.TempDir(), "loose")
	requireOK(t, os.WriteFile(loose, []byte("private"), 0o644))
	requireOK(t, os.Chmod(loose, 0o644))
	client := localHandler(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("X-Api-Key") {
		case "forbidden":
			w.WriteHeader(http.StatusForbidden)
		case "overloaded":
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			w.Header().Set("Location", "http://example.com:1234")
			w.WriteHeader(http.StatusTemporaryRedirect)
		}
	})
	timeoutClient := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, r.Context().Err()
	})}
	const gateway = "http://127.0.0.1:1234"
	slow := filepath.Join(t.TempDir(), "slow")
	requireOK(t, os.WriteFile(slow, []byte("slow"), 0o600))
	keyWithContent := func(value string) string {
		path := filepath.Join(t.TempDir(), "agent.key")
		writeConfig(t, path, value)
		return path
	}
	for _, tc := range []struct {
		url, key string
		want     error
		client   *http.Client
	}{
		{"http://example.com:1234", key, ErrInvalidGateway, client},
		{gateway, symlink, ErrInvalidKey, client},
		{gateway, loose, ErrInvalidKey, client},
		{gateway, slow, ErrTransport, timeoutClient},
		{"http://127.0.0.1:1", key, ErrTransport, nil},
		{gateway, key, HTTPError(307), client},
		{gateway, keyWithContent("forbidden"), HTTPError(403), client},
		{gateway, keyWithContent("overloaded"), HTTPError(503), client},
		{gateway, filepath.Join(t.TempDir(), "missing"), ErrInvalidKey, client},
	} {
		var out, note bytes.Buffer
		cfg := Config{GatewayURL: tc.url, KeyFile: tc.key, HTTPClient: tc.client, Timeout: 100 * time.Millisecond, Verbose: true, ErrOut: &note}
		raw := `{"prompt":"private prompt","cwd":"/project"}`
		if _, err := Handle(context.Background(), HostCodex, UserPromptSubmit, []byte(raw), cfg); !errors.Is(err, tc.want) {
			t.Fatalf("%v, want %v", err, tc.want)
		}
		if err := Run(context.Background(), HostCodex, UserPromptSubmit, strings.NewReader(raw), &out, cfg); err != nil || out.String() != "{}\n" {
			t.Fatalf("%s %v", out.String(), err)
		}
		if strings.Count(note.String(), "\n") != 1 || strings.Contains(note.String(), "private prompt") || strings.Contains(note.String(), tc.key) {
			t.Fatal(note.String())
		}
	}
}

type unreadable struct{}

func (unreadable) Read([]byte) (int, error) { panic("stdin must remain unread") }

func TestHookBypassAndIDEBinding(t *testing.T) {
	var out bytes.Buffer
	t.Setenv("MEMLANE_PROCESSING_SESSION", "1")
	if err := Run(context.Background(), HostPi, "capture", unreadable{}, &out, Config{}); err != nil || out.String() != "{}\n" {
		t.Fatalf("%s %v", out.String(), err)
	}
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	for _, raw := range []string{
		`{"prompt":"q","cwd":"/project","workspace_roots":["/project","/other"],"project_id":"supplied"}`,
		`{"prompt":"q","cwd":"/project","workspace_roots":["/other"]}`,
		`{"prompt":"q","cwd":"/project","workspace_roots":[]}`,
	} {
		got, err := Handle(context.Background(), HostTraeIDE, UserPromptSubmit, []byte(raw), Config{})
		if err != nil || string(got) != "{}" {
			t.Fatalf("%s %v", got, err)
		}
	}
	if _, err := Handle(context.Background(), HostPi, "recall", []byte(`{"query":"q"}`), Config{MaxInputBytes: 4}); !errors.Is(err, ErrInput) {
		t.Fatal(err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func localHandler(handler http.HandlerFunc) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w.Result(), nil
	})}
}

func writeTranscriptJSONL(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	content := strings.Join(lines, "\n") + "\n"
	requireOK(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

func TestAntigravityPreInvocation(t *testing.T) {
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	workspace := t.TempDir()

	hitsBody := `{"hits":[{"title":"Memory","snippet":"Check boundaries first"}]}`
	cfg, requests := recordGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.WriteString(w, hitsBody); err != nil {
			t.Error(err)
		}
	})

	t.Run("empty hits returns neutral object", func(t *testing.T) {
		hitsBody = `{"hits":[]}`
		defer func() { hitsBody = `{"hits":[{"title":"Memory","snippet":"Check boundaries first"}]}` }()
		payload := agyPayload(t, workspace, "antigravity-already-prefixed", "", false, object{"lastUserInput": "Explain layout"})
		out, err := Handle(context.Background(), HostAntigravity, PreInvocation, payload, cfg)
		requireOK(t, err)
		got := receiveHook(t, requests)
		reject(t, got.body["session_id"] != "antigravity-already-prefixed", "double-prefixed session_id: %v", got.body["session_id"])
		if string(out) != "{}" {
			t.Fatalf("expected {}, got %s", out)
		}
	})

	t.Run("empty lastUserInput skips recall", func(t *testing.T) {
		payload := agyPayload(t, workspace, "conv-empty", "", false, object{"lastUserInput": "   "})
		skippedHook(t, HostAntigravity, PreInvocation, payload, cfg, requests)
	})

	t.Run("transcript deduplicates sub-invocation but recalls on new user turn", func(t *testing.T) {
		transcript := writeTranscriptJSONL(t,
			`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"Turn 1"}`,
			`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","tool_calls":[{"id":"c1","name":"run_command"}]}`,
		)
		subPayload := agyPayload(t, workspace, "conv-tr", transcript, false, object{"lastUserInput": "Turn 1", "invocationNum": 1})
		skippedHook(t, HostAntigravity, PreInvocation, subPayload, cfg, requests)

		// New turn added to transcript with no MODEL step yet recalls even if invocationNum is 1.
		transcript2 := writeTranscriptJSONL(t,
			`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"Turn 1"}`,
			`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","content":"Done"}`,
			`{"step_index":2,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"Turn 2"}`,
		)
		newTurnPayload := agyPayload(t, workspace, "conv-tr", transcript2, false, object{"lastUserInput": "Turn 2", "invocationNum": 1})
		out, err := Handle(context.Background(), HostAntigravity, PreInvocation, newTurnPayload, cfg)
		reject(t, err != nil || !bytes.Contains(out, []byte("injectSteps")), "expected recall on fresh user turn, got out=%s err=%v", out, err)
		got := receiveHook(t, requests)
		reject(t, got.body["query"] != "Turn 2", "unexpected query: %+v", got.body)
	})

	t.Run("PreInvocation rejected for non-antigravity host", func(t *testing.T) {
		payload := mustJSON(t, object{"session_id": "s1", "cwd": workspace, "prompt": "hi"})
		if _, err := Handle(context.Background(), HostCodex, PreInvocation, payload, cfg); !errors.Is(err, ErrEvent) {
			t.Fatalf("expected ErrEvent for codex PreInvocation, got %v", err)
		}
	})
}

func TestAntigravityPostToolUse(t *testing.T) {
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	workspace := t.TempDir()
	cfg, requests := ingestGateway(t)
	for _, tc := range []struct {
		name, id, command, detail string
		step                      int
		workspacePaths            bool
		want                      object
	}{
		{"success toolCall", "toolu_01", "npm test", "", 5, true, object{
			"message_id": "tool:toolu_01", "kind": "capture_trace", "host": HostAntigravity,
			"session_id": "antigravity-conv-tool", "workspace": workspace,
			"content": object{"origin_function": "run_command", "status": "success", "method_params": object{"CommandLine": "npm test"}},
		}},
		{"error toolCall with stepIdx fallback", "", "go test ./...", "exit status 1", 9, false, object{
			"message_id": "tool:step:9", "content": object{"status": "error", "method_return_value": "exit status 1"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := object{"name": "run_command", "args": object{"CommandLine": tc.command}}
			if tc.id != "" {
				call["id"] = tc.id
			}
			payload := agyPayload(t, workspace, "conv-tool", "", tc.workspacePaths, object{"stepIdx": tc.step, "toolCall": call, "error": tc.detail})
			wantHookFields(t, capturedHook(t, HostAntigravity, PostToolUse, payload, cfg, requests), tc.want)
		})
	}
	for _, toolName := range []string{"cognee_recall", "memlane_remember"} {
		t.Run("self capture/"+toolName, func(t *testing.T) {
			call := object{"id": "skip-1", "name": toolName, "args": object{}}
			payload := agyPayload(t, workspace, "conv-tool", "", false, object{"stepIdx": 11, "toolCall": call})
			skippedHook(t, HostAntigravity, PostToolUse, payload, cfg, requests)
		})
	}
}

func wantHookFields(t *testing.T, got, want object) {
	t.Helper()
	for _, key := range slices.Sorted(maps.Keys(want)) {
		if child, ok := want[key].(object); ok {
			fields, ok := got[key].(object)
			reject(t, !ok, "%s: expected an object, got %#v", key, got[key])
			wantHookFields(t, fields, child)
		} else if !reflect.DeepEqual(got[key], want[key]) {
			t.Fatalf("%s: got %#v, want %#v in %#v", key, got[key], want[key], got)
		}
	}
}

func TestAntigravityStopTranscript(t *testing.T) {
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	workspace := t.TempDir()
	cfg, requests := ingestGateway(t)

	t.Run("multi-turn extracts latest completed turn deterministically", func(t *testing.T) {
		transcript := writeTranscriptJSONL(t,
			`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-11-26T07:00:00Z","content":"First question"}`,
			`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-11-26T07:00:05Z","content":"First answer"}`,
			`{"step_index":2,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-11-26T07:10:00Z","content":"Second question"}`,
			`{"step_index":3,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-11-26T07:10:02Z","tool_calls":[{"id":"t1","name":"read_file"}]}`,
			`{"step_index":4,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-11-26T07:10:03Z","content":"file contents"}`,
			`{"step_index":5,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-11-26T07:10:08Z","content":"Second answer"}`,
			`{"step_index":6,"source":"MODEL","type":"PLANNER_RESPONSE","status":"IN_PROGRESS","content":"partial"}`,
		)
		payload := agyPayload(t, workspace, "conv-multi", transcript, true, object{"lastUserInput": "Second question", "terminationReason": "NO_TOOL_CALL", "executionNum": 0, "fullyIdle": true})
		out1, err := Handle(context.Background(), HostAntigravity, Stop, payload, cfg)
		if err != nil || string(out1) != "{}" {
			t.Fatalf("out=%s err=%v", out1, err)
		}
		got1 := receiveHook(t, requests)
		out2, err := Handle(context.Background(), HostAntigravity, Stop, payload, cfg)
		if err != nil || string(out2) != "{}" {
			t.Fatalf("repeat out=%s err=%v", out2, err)
		}
		got2 := receiveHook(t, requests)

		content := got1["content"].(object)
		reject(t,
			got1["kind"] != "capture_qa" || got1["host"] != HostAntigravity ||
				got1["session_id"] != "antigravity-conv-multi" || got1["workspace"] != workspace ||
				got1["message_id"] != "turn:conv-multi:2:5" ||
				content["question"] != "Second question" || content["answer"] != "Second answer" ||
				content["prompt_time"] != "2026-11-26T07:10:00Z" || content["time"] != "2026-11-26T07:10:08Z",
			"unexpected capture_qa: %+v", got1)
		reject(t, !reflect.DeepEqual(got1, got2), "repeated Stop payloads diverged:\n1: %+v\n2: %+v", got1, got2)
	})

	for _, tc := range []struct {
		name, session string
		lines         []string
		fields        object
	}{
		{
			name: "unanswered latest turn does not re-emit prior turn", session: "conv-noreply",
			lines: []string{
				`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"Old Q"}`,
				`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","content":"Old A"}`,
				`{"step_index":2,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"New Q"}`,
				`{"step_index":3,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","tool_calls":[{"id":"t1","name":"run_command"}]}`,
			},
			fields: object{"lastUserInput": "New Q"},
		},
		{
			name: "user canceled turn is skipped", session: "conv-cancel",
			lines: []string{
				agyUser(t, 0, "Run tests", nil),
				agyAssistant(t, 1, "Starting tests...", nil),
			},
			fields: object{"terminationReason": "USER_CANCELED"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transcript := writeTranscriptJSONL(t, tc.lines...)
			payload := agyPayload(t, workspace, tc.session, transcript, false, tc.fields)
			skippedHook(t, HostAntigravity, Stop, payload, cfg, requests)
		})
	}

	t.Run("truncated user transcript falls back to lastUserInput", func(t *testing.T) {
		transcript := writeTranscriptJSONL(t,
			`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"short...<truncated>","truncated_fields":["content"]}`,
			`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","content":"Full reply"}`,
		)
		payload := agyPayload(t, workspace, "conv-trunc", transcript, false, object{"lastUserInput": "Full untruncated user prompt"})
		got := capturedHook(t, HostAntigravity, Stop, payload, cfg, requests)
		reject(t, got["content"].(object)["question"] != "Full untruncated user prompt", "expected untruncated question, got %+v", got)
	})

	t.Run("oversized transcript reads bounded 1 MiB tail", func(t *testing.T) {
		filler := `{"step_index":0,"source":"MODEL","type":"GENERIC","status":"DONE","content":"` + strings.Repeat("x", 1024*600) + `"}`
		transcript := writeTranscriptJSONL(t,
			filler,
			filler,
			`{"step_index":10,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-11-26T08:00:00Z","content":"Tail Q"}`,
			`{"step_index":11,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-11-26T08:00:02Z","content":"Tail A"}`,
		)
		payload := agyPayload(t, workspace, "conv-large", transcript, false, nil)
		got := capturedHook(t, HostAntigravity, Stop, payload, cfg, requests)
		content := got["content"].(object)
		reject(t, got["message_id"] != "turn:conv-large:10:11" || content["question"] != "Tail Q" || content["answer"] != "Tail A", "unexpected tail extraction: %+v", got)
	})

	t.Run("symlink transcript is rejected and Run fails open", func(t *testing.T) {
		realFile := writeTranscriptJSONL(t,
			`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"Secret Q"}`,
			`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","content":"Secret A"}`,
		)
		linkPath := filepath.Join(t.TempDir(), "link.jsonl")
		requireOK(t, os.Symlink(realFile, linkPath))
		payload := agyPayload(t, workspace, "conv-sym", linkPath, false, nil)
		if _, err := Handle(context.Background(), HostAntigravity, Stop, payload, cfg); !errors.Is(err, ErrInput) {
			t.Fatalf("expected ErrInput for symlink transcript, got %v", err)
		}
		runNeutralHook(t, HostAntigravity, Stop, payload, cfg)
		reject(t, len(requests) != 0, "symlink transcript must never forward to gateway, got %d requests", len(requests))
	})

	t.Run("directory transcript is rejected and missing transcript is neutral", func(t *testing.T) {
		dirPayload := agyPayload(t, workspace, "conv-dir", t.TempDir(), false, nil)
		if _, err := Handle(context.Background(), HostAntigravity, Stop, dirPayload, cfg); !errors.Is(err, ErrInput) {
			t.Fatalf("expected ErrInput for directory transcript, got %v", err)
		}

		missingPayload := agyPayload(t, workspace, "conv-missing", filepath.Join(t.TempDir(), "does-not-exist.jsonl"), false, nil)
		skippedHook(t, HostAntigravity, Stop, missingPayload, cfg, requests)
	})
}

func TestDefaultHookTimeouts(t *testing.T) {
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	key := privateKey(t)
	workspace := t.TempDir()

	for _, tc := range []struct {
		name      string
		event     string
		payload   object
		explicit  time.Duration
		minBudget time.Duration
		maxBudget time.Duration
	}{
		{
			name:      "recall defaults to 10s",
			event:     PreInvocation,
			payload:   object{"conversationId": "c1", "cwd": workspace, "lastUserInput": "find architecture notes"},
			minBudget: 8 * time.Second,
			maxBudget: 11 * time.Second,
		},
		{
			name:      "ingest defaults to 5s",
			event:     PostToolUse,
			payload:   object{"conversationId": "c1", "cwd": workspace, "toolCall": object{"id": "t1", "name": "run_command", "args": object{}}},
			minBudget: 3 * time.Second,
			maxBudget: 6 * time.Second,
		},
		{
			name:      "explicit timeout overrides default",
			event:     PreInvocation,
			payload:   object{"conversationId": "c1", "cwd": workspace, "lastUserInput": "find architecture notes"},
			explicit:  250 * time.Millisecond,
			minBudget: 50 * time.Millisecond,
			maxBudget: 500 * time.Millisecond,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var remaining time.Duration
			var hasDeadline bool
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				var deadline time.Time
				deadline, hasDeadline = r.Context().Deadline()
				remaining = time.Until(deadline)
				w := httptest.NewRecorder()
				if _, err := io.WriteString(w, `{"hits":[]}`); err != nil {
					t.Error(err)
				}
				return w.Result(), nil
			})}
			cfg := Config{GatewayURL: "http://127.0.0.1:1234", KeyFile: key, HTTPClient: client, Timeout: tc.explicit}
			requireResult(Handle(context.Background(), HostAntigravity, tc.event, mustJSON(t, tc.payload), cfg)).ok(t)
			reject(t, !hasDeadline, "expected request context deadline")
			reject(t, remaining < tc.minBudget || remaining > tc.maxBudget, "deadline remaining=%v, want in [%v, %v]", remaining, tc.minBudget, tc.maxBudget)
		})
	}
}

func TestAntigravityXMLWrapperStripping(t *testing.T) {
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	workspace := t.TempDir()

	for _, tc := range []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "USER_REQUEST with ADDITIONAL_METADATA and USER_SETTINGS_CHANGE",
			raw:  "<USER_REQUEST>\nFix Antigravity XML tags\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nThe current local time is: 2026-11-26T15:30:38+08:00.\n</ADDITIONAL_METADATA>\n<USER_SETTINGS_CHANGE>\nmode=fast\n</USER_SETTINGS_CHANGE>",
			want: "Fix Antigravity XML tags",
		},
		{
			name: "ADDITIONAL_METADATA without USER_REQUEST",
			raw:  "Explain WAL limits\n<ADDITIONAL_METADATA>\nThe current local time is: 2026-11-26\n</ADDITIONAL_METADATA>",
			want: "Explain WAL limits",
		},
		{
			name: "USER_SETTINGS_CHANGE only suffix",
			raw:  "  Check hooks  \n<USER_SETTINGS_CHANGE>\nfoo=bar\n</USER_SETTINGS_CHANGE>",
			want: "Check hooks",
		},
		{
			name: "plain text unchanged",
			raw:  "  Plain question text  ",
			want: "Plain question text",
		},
		{
			name: "metadata only returns empty",
			raw:  "<ADDITIONAL_METADATA>\nonly metadata\n</ADDITIONAL_METADATA>",
			want: "",
		},
		{
			name: "truncated unclosed USER_REQUEST",
			raw:  "<USER_REQUEST>\nLong truncated prompt...",
			want: "Long truncated prompt...",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := cleanAntigravityUserText(tc.raw); got != tc.want {
				t.Fatalf("cleanAntigravityUserText() = %q, want %q", got, tc.want)
			}
		})
	}

	cfg, requests := recordGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/recall" {
			if _, err := io.WriteString(w, `{"hits":[{"title":"Rule","snippet":"Strip wrappers"}]}`); err != nil {
				t.Error(err)
			}
		} else {
			w.WriteHeader(http.StatusAccepted)
		}
	})

	wrappedTurn1 := "<USER_REQUEST>\n为什么下午的对话没记录\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nThe current local time is: 2026-11-26T15:30:38+08:00.\n</ADDITIONAL_METADATA>"
	wrappedTurn2 := "<USER_REQUEST>\n再查一下 hook 日志\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nThe current local time is: 2026-11-26T15:35:00+08:00.\n</ADDITIONAL_METADATA>\n<USER_SETTINGS_CHANGE>\nfast=1\n</USER_SETTINGS_CHANGE>"

	t.Run("PreInvocation strips query and matches wrapped transcript consistently", func(t *testing.T) {
		// Transcript has wrapped USER_INPUT followed by MODEL -> plain lastUserInput must match and skip recall.
		transcriptAnswered := writeTranscriptJSONL(t,
			agyUser(t, 0, wrappedTurn1, nil),
			agyAssistant(t, 1, "", object{"tool_calls": []any{object{"id": "t1", "name": "run_command"}}}),
		)
		skipPayload := agyPayload(t, workspace, "conv-xml-recall", transcriptAnswered, false, object{"lastUserInput": "为什么下午的对话没记录", "invocationNum": 1})
		skippedHook(t, HostAntigravity, PreInvocation, skipPayload, cfg, requests)

		// Fresh wrapped turn with no MODEL step yet -> wrapped lastUserInput recalls with stripped query.
		transcriptFresh := writeTranscriptJSONL(t,
			agyUser(t, 0, wrappedTurn1, nil),
			agyAssistant(t, 1, "Done", nil),
			agyUser(t, 2, wrappedTurn2, nil),
		)
		recallPayload := agyPayload(t, workspace, "conv-xml-recall", transcriptFresh, false, object{"lastUserInput": wrappedTurn2, "invocationNum": 2})
		out, err := Handle(context.Background(), HostAntigravity, PreInvocation, recallPayload, cfg)
		reject(t, err != nil || !bytes.Contains(out, []byte("injectSteps")), "expected recall on fresh wrapped turn, got out=%s err=%v", out, err)
		got := receiveHook(t, requests)
		reject(t, got.path != "/recall" || got.body["query"] != "再查一下 hook 日志", "unexpected recall query: %+v", got)
	})
}

func agyPayload(t *testing.T, workspace, session, transcript string, workspacePaths bool, fields object) []byte {
	t.Helper()
	if fields == nil {
		fields = object{}
	}
	fields["conversationId"] = session
	if workspacePaths {
		fields["workspacePaths"] = []string{workspace}
	} else {
		fields["cwd"] = workspace
	}
	if transcript != "" {
		fields["transcriptPath"] = transcript
	}
	return mustJSON(t, fields)
}

func agyUser(t *testing.T, step int, content string, extra object) string {
	return agyRecord(t, step, "USER_EXPLICIT", "USER_INPUT", content, extra)
}

func agyAssistant(t *testing.T, step int, content string, extra object) string {
	return agyRecord(t, step, "MODEL", "PLANNER_RESPONSE", content, extra)
}

func agySystem(t *testing.T, step int, content string, extra object) string {
	return agyRecord(t, step, "SYSTEM", "SYSTEM_MESSAGE", content, extra)
}

func agyRecord(t *testing.T, step int, source, kind, content string, fields object) string {
	t.Helper()
	if fields == nil {
		fields = object{}
	}
	fields["step_index"], fields["source"], fields["type"], fields["status"] = step, source, kind, "DONE"
	if content != "" {
		fields["content"] = content
	}
	return string(mustJSON(t, fields))
}

func writeBrainTranscript(t *testing.T, brainRoot, convID string, lines ...string) string {
	t.Helper()
	dir := filepath.Join(brainRoot, convID, ".system_generated", "logs")
	requireOK(t, os.MkdirAll(dir, 0o700))
	path := filepath.Join(dir, "transcript.jsonl")
	requireOK(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600))
	return path
}

func TestAntigravityParentLinkage(t *testing.T) {
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	workspace := t.TempDir()
	cfg, requests := ingestGateway(t)

	const parentUUID = "557aa2c8-1b54-4330-9577-e535cf0cfd97"
	const workerUUID = "18b4bf18-cc50-42c7-901d-7d837e901309"
	const memberOnlyUUID = "64805579-8d2f-4fb8-88a2-08400e59f5dd"
	const subagentUUID = "8637694b-fd95-4830-ac3a-08f2e66b9050"

	type captureCase struct {
		event  string
		fields object
	}
	tool := func(id, name string, args object) captureCase {
		return captureCase{PostToolUse, object{"toolCall": object{"id": id, "name": name, "args": args}}}
	}
	workerTool := tool("toolu_w1", "run_command", object{"CommandLine": "git status"})
	workerTool.fields["stepIdx"] = 3
	explicitTool, selfTool := tool("toolu_e1", "read_file", object{}), tool("toolu_e2", "read_file", object{})
	explicitTool.fields["parentConversationId"], explicitTool.fields["subagentRole"] = parentUUID, "custom-reviewer"
	selfTool.fields["parentConversationId"], selfTool.fields["subagent_role"] = "antigravity-"+workerUUID, "verifier"
	for _, tc := range []struct {
		name, session, role string
		lines               []string
		captures            []captureCase
		workspacePaths      bool
	}{
		{
			name: "sender and assignment supply swarm parent and role", session: workerUUID, role: "verifier",
			workspacePaths: true,
			lines: []string{
				agySystem(t, 0, "The following is a <SYSTEM_MESSAGE>.\n\n<SYSTEM_MESSAGE>\n[Message] timestamp=2026-11-26T07:40:13Z sender=system priority=MESSAGE_PRIORITY_HIGH content=[swarm] new board message #3\n</SYSTEM_MESSAGE>", nil),
				agySystem(t, 1, "The following is a <SYSTEM_MESSAGE>.\n\n<SYSTEM_MESSAGE>\n[Message] timestamp=2026-11-26T07:40:13Z sender="+parentUUID+" priority=MESSAGE_PRIORITY_HIGH content=You have just started. Your assignment (recorded on the board as #3 for @verifier):\n\nInspect runtime layout.\n</SYSTEM_MESSAGE>", nil),
				agyAssistant(t, 2, "Starting reconnaissance.", nil),
			},
			captures: []captureCase{workerTool, {Stop, object{"question": "Verify hooks", "answer": "All checks passed"}}},
		},
		{
			name: "parent members file supplies worker role", session: memberOnlyUUID, role: "hook-adapter",
			lines:    []string{agySystem(t, 0, "<SYSTEM_MESSAGE>\n[Message] timestamp=2026-11-26T07:40:13Z sender="+parentUUID+" priority=MESSAGE_PRIORITY_HIGH content=Implement Antigravity hooks.\n</SYSTEM_MESSAGE>", nil)},
			captures: []captureCase{tool("toolu_m1", "edit_file", object{})},
		},
		{
			name: "ordinary worker gets default subagent role", session: subagentUUID, role: "subagent",
			lines:    []string{agySystem(t, 0, "The following is a <SYSTEM_MESSAGE>.\n\n<SYSTEM_MESSAGE>\n[Message] timestamp=2026-11-25T14:20:13Z sender="+parentUUID+" priority=MESSAGE_PRIORITY_HIGH content=Perform read-only code review.\n</SYSTEM_MESSAGE>", nil)},
			captures: []captureCase{tool("toolu_s1", "read_file", object{})},
		},
		{name: "explicit parent and role", session: workerUUID, role: "custom-reviewer", captures: []captureCase{explicitTool}},
		{name: "explicit self-parent rejected", session: workerUUID, captures: []captureCase{selfTool}},
		{
			name: "transcript self-parent and task sender ignored", session: workerUUID,
			lines: []string{
				agySystem(t, 0, "<SYSTEM_MESSAGE>\n[Message] timestamp=2026-11-26T07:40:13Z sender="+workerUUID+" priority=MESSAGE_PRIORITY_HIGH content=self message\n</SYSTEM_MESSAGE>", nil),
				agySystem(t, 1, "<SYSTEM_MESSAGE>\n[Message] timestamp=2026-11-26T07:43:12Z sender="+parentUUID+"/task-6 priority=MESSAGE_PRIORITY_HIGH content=[monitor] tick\n</SYSTEM_MESSAGE>", nil),
			},
			captures: []captureCase{tool("toolu_self", "read_file", object{})},
		},
		{
			name: "subagent reply after user prompt leaves parent unlinked", session: parentUUID,
			lines: []string{
				agyUser(t, 0, "<USER_REQUEST>\nRun parallel checks\n</USER_REQUEST>", nil),
				agyAssistant(t, 1, "Spawning subagent.", nil),
				agySystem(t, 2, "<SYSTEM_MESSAGE>\n[Message] timestamp=2026-11-26T07:45:00Z sender="+subagentUUID+" priority=MESSAGE_PRIORITY_HIGH content=Subagent finished\n</SYSTEM_MESSAGE>", nil),
			},
			captures: []captureCase{tool("toolu_top", "run_command", object{})},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var transcript string
			if len(tc.lines) != 0 {
				brainRoot := t.TempDir()
				transcript = writeBrainTranscript(t, brainRoot, tc.session, tc.lines...)
				if tc.session == memberOnlyUUID {
					dir := filepath.Join(brainRoot, parentUUID, ".system_generated", "swarm")
					requireOK(t, os.MkdirAll(dir, 0o700))
					writeConfig(t, filepath.Join(dir, "members.json"), `{"title":"Swarm","members":{"coordinator":{"conversation_id":"`+parentUUID+`","role":"coordinator"},"hook-adapter":{"conversation_id":"`+memberOnlyUUID+`","role":"worker"}}}`)
				}
			}
			for _, capture := range tc.captures {
				input := agyPayload(t, workspace, tc.session, transcript, tc.workspacePaths, capture.fields)
				got := capturedHook(t, HostAntigravity, capture.event, input, cfg, requests)
				parent, hasParent := got["parent_session_id"]
				role, hasRole := got["subagent_role"]
				if tc.role == "" {
					reject(t, hasParent || hasRole, "%s: unexpected parent linkage: %+v", capture.event, got)
				} else {
					reject(t, parent != "antigravity-"+parentUUID || role != tc.role, "%s: unexpected parent linkage: %+v", capture.event, got)
				}
			}
		})
	}

	t.Run("symlink transcript and symlink members.json are rejected", func(t *testing.T) {
		brainRoot := t.TempDir()
		realTranscript := writeBrainTranscript(t, brainRoot, workerUUID,
			agySystem(t, 0, "<SYSTEM_MESSAGE>\n[Message] sender="+parentUUID+" content=task\n</SYSTEM_MESSAGE>", nil),
		)
		linkTranscript := filepath.Join(t.TempDir(), "transcript-link.jsonl")
		requireOK(t, os.Symlink(realTranscript, linkTranscript))
		symPayload := agyPayload(t, workspace, workerUUID, linkTranscript, false, object{"toolCall": object{"id": "toolu_sym1", "name": "run_command", "args": object{}}})
		if _, err := Handle(context.Background(), HostAntigravity, PostToolUse, symPayload, cfg); !errors.Is(err, ErrInput) {
			t.Fatalf("expected ErrInput for symlink transcript in PostToolUse, got %v", err)
		}

		// Symlink members.json
		swarmDir := filepath.Join(brainRoot, parentUUID, ".system_generated", "swarm")
		requireOK(t, os.MkdirAll(swarmDir, 0o700))
		outside := filepath.Join(t.TempDir(), "outside.json")
		requireOK(t, os.WriteFile(outside, []byte(`{"members":{"leaked":{"conversation_id":"`+workerUUID+`"}}}`), 0o600))
		requireOK(t, os.Symlink(outside, filepath.Join(swarmDir, "members.json")))
		symMembersPayload := agyPayload(t, workspace, workerUUID, realTranscript, false, object{"toolCall": object{"id": "toolu_sym2", "name": "run_command", "args": object{}}})
		if _, err := Handle(context.Background(), HostAntigravity, PostToolUse, symMembersPayload, cfg); !errors.Is(err, ErrInput) {
			t.Fatalf("expected ErrInput for symlink members.json, got %v", err)
		}
		reject(t, len(requests) != 0, "symlink inputs must never forward to gateway, got %d requests", len(requests))
	})
}

func TestHybridRecallContextAndHitsFallback(t *testing.T) {
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	workspace := t.TempDir()

	responseBody := `{"context":"## Project Memory\n- Prefer hybrid context","hits":[{"title":"Legacy","snippet":"Should not override"}]}`
	cfg, requests := recordGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.WriteString(w, responseBody); err != nil {
			t.Error(err)
		}
	})

	for _, tc := range []struct {
		name  string
		host  string
		event string
		input object
		check func(t *testing.T, out []byte, want string)
	}{
		{
			name:  "codex",
			host:  HostCodex,
			event: UserPromptSubmit,
			input: object{"cwd": workspace, "session_id": "s-codex", "prompt": "check architecture", "turn_id": "turn-42"},
			check: func(t *testing.T, out []byte, want string) {
				var doc struct {
					HookSpecificOutput struct {
						HookEventName     string `json:"hookEventName"`
						AdditionalContext string `json:"additionalContext"`
					} `json:"hookSpecificOutput"`
				}
				if err := json.Unmarshal(out, &doc); err != nil {
					t.Fatalf("invalid json %s: %v", out, err)
				}
				reject(t, doc.HookSpecificOutput.HookEventName != UserPromptSubmit || doc.HookSpecificOutput.AdditionalContext != want, "got %+v, want %q", doc.HookSpecificOutput, want)
			},
		},
		{
			name:  "antigravity",
			host:  HostAntigravity,
			event: PreInvocation,
			input: object{"cwd": workspace, "conversationId": "conv-1", "lastUserInput": "check architecture", "turn_id": "turn-42"},
			check: func(t *testing.T, out []byte, want string) {
				var doc struct {
					InjectSteps []struct {
						SystemMessage struct {
							SystemMessage string `json:"systemMessage"`
						} `json:"systemMessage"`
					} `json:"injectSteps"`
				}
				if err := json.Unmarshal(out, &doc); err != nil {
					t.Fatalf("invalid json %s: %v", out, err)
				}
				reject(t, len(doc.InjectSteps) != 1 || doc.InjectSteps[0].SystemMessage.SystemMessage != want, "got %+v, want %q", doc.InjectSteps, want)
			},
		},
		{
			name:  "pi",
			host:  HostPi,
			event: "recall",
			input: object{"cwd": workspace, "session_id": "s-pi", "query": "check architecture", "turn_id": "turn-42"},
			check: func(t *testing.T, out []byte, want string) {
				var doc struct {
					Status  string `json:"status"`
					Context string `json:"context"`
				}
				if err := json.Unmarshal(out, &doc); err != nil {
					t.Fatalf("invalid json %s: %v", out, err)
				}
				reject(t, doc.Status != "complete" || doc.Context != want, "got %+v, want %q", doc, want)
			},
		},
	} {
		t.Run(tc.name+"/prefers context", func(t *testing.T) {
			responseBody = `{"context":"## Project Memory\n- Prefer hybrid context","hits":[{"title":"Legacy","snippet":"Should not override"}]}`
			out, err := Handle(context.Background(), tc.host, tc.event, mustJSON(t, tc.input), cfg)
			requireOK(t, err)
			got := receiveHook(t, requests)
			if _, hasInclude := got.body["include_session_context"]; hasInclude ||
				got.path != "/recall" || got.body["mode"] != "chunks" || got.body["kind"] != "distilled" || got.body["limit"] != float64(5) ||
				got.body["turn_id"] != "turn-42" || got.body["channel"] != "automatic" {
				t.Fatalf("unexpected recall payload: %+v", got)
			}
			if _, err := time.Parse(time.RFC3339, stringField(got.body, "prompt_time")); err != nil {
				t.Fatalf("invalid prompt_time: %+v", got.body)
			}
			tc.check(t, out, "## Project Memory\n- Prefer hybrid context")
		})

		t.Run(tc.name+"/falls back to legacy hits when context empty", func(t *testing.T) {
			responseBody = `{"context":"   ","hits":[{"title":"Rule","snippet":"Use fallback"}]}`
			out, err := Handle(context.Background(), tc.host, tc.event, mustJSON(t, tc.input), cfg)
			requireOK(t, err)
			receiveHook(t, requests)
			tc.check(t, out, "- Rule: Use fallback")
		})
	}

	t.Run("omits include_session_context when session_id is empty", func(t *testing.T) {
		responseBody = `{"context":"Shared rule"}`
		payload := mustJSON(t, object{"cwd": workspace, "prompt": "check"})
		requireResult(Handle(context.Background(), HostCodex, UserPromptSubmit, payload, cfg)).ok(t)
		got := receiveHook(t, requests)
		if _, exists := got.body["include_session_context"]; exists {
			t.Fatalf("expected include_session_context omitted without session_id, got %+v", got.body)
		}
	})
}

func TestSessionStartCompactRestore(t *testing.T) {
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	workspace := t.TempDir()

	statusCode := http.StatusOK
	responseBody := `{"context":"## Restored Memory\n- Keep WAL bounded"}`
	cfg, requests := recordGateway(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(statusCode)
		if _, err := io.WriteString(w, responseBody); err != nil {
			t.Error(err)
		}
	})

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"empty stdin", ""},
		{"whitespace stdin", "   \n"},
		{"startup", `{"source":"startup","cwd":"` + workspace + `","session_id":"s1"}`},
		{"resume", `{"source":"resume","cwd":"` + workspace + `","session_id":"s1"}`},
		{"clear", `{"source":"clear","cwd":"` + workspace + `","session_id":"s1"}`},
		{"missing source", `{"cwd":"` + workspace + `","session_id":"s1"}`},
	} {
		t.Run("no-op "+tc.name, func(t *testing.T) {
			skippedHook(t, HostCodex, SessionStart, []byte(tc.raw), cfg, requests)
			var runOut bytes.Buffer
			if err := Run(context.Background(), HostCodex, SessionStart, strings.NewReader(tc.raw), &runOut, cfg); err != nil || runOut.String() != "{}\n" || len(requests) != 0 {
				t.Fatalf("Run no-op failed: out=%q err=%v reqs=%d", runOut.String(), err, len(requests))
			}
		})
	}

	t.Run("compact restores context through Run and Handle", func(t *testing.T) {
		payload := scopedPayload(t, workspace, "s-compact", object{"source": "compact", "project_id": "proj-1"})
		var runOut bytes.Buffer
		requireOK(t, Run(context.Background(), HostCodex, SessionStart, bytes.NewReader(payload), &runOut, cfg))
		got := receiveHook(t, requests)
		reject(t,
			got.path != "/recall" || got.body["purpose"] != "compact_restore" || got.body["mode"] != "chunks" ||
				got.body["include_session_context"] != true || got.body["channel"] != "automatic" ||
				got.body["limit"] != float64(8) || got.body["query"] != "" || got.body["project_id"] != "proj-1",
			"unexpected compact restore request: %+v", got)
		var doc struct {
			HookSpecificOutput struct {
				HookEventName     string `json:"hookEventName"`
				AdditionalContext string `json:"additionalContext"`
			} `json:"hookSpecificOutput"`
		}
		if err := json.Unmarshal(runOut.Bytes(), &doc); err != nil {
			t.Fatalf("invalid Run output %q: %v", runOut.String(), err)
		}
		reject(t, doc.HookSpecificOutput.HookEventName != SessionStart || doc.HookSpecificOutput.AdditionalContext != "## Restored Memory\n- Keep WAL bounded", "unexpected compact restore output: %+v", doc.HookSpecificOutput)
	})

	t.Run("compact empty context returns neutral object", func(t *testing.T) {
		responseBody = `{"context":"","hits":[]}`
		defer func() { responseBody = `{"context":"## Restored Memory\n- Keep WAL bounded"}` }()
		payload := mustJSON(t, object{"source": "compact", "cwd": workspace, "session_id": "s-compact"})
		out, err := Handle(context.Background(), HostTraeX, SessionStart, payload, cfg)
		if err != nil || string(out) != "{}" {
			t.Fatalf("expected {}, got out=%s err=%v", out, err)
		}
		receiveHook(t, requests)
	})

	t.Run("compact fails open on gateway error", func(t *testing.T) {
		statusCode = http.StatusServiceUnavailable
		defer func() { statusCode = http.StatusOK }()
		payload := mustJSON(t, object{"source": "compact", "cwd": workspace, "session_id": "s-compact"})
		runNeutralHook(t, HostCodex, SessionStart, payload, cfg)
		receiveHook(t, requests)
	})

	t.Run("trae-ide rejects multi-root workspace on compact", func(t *testing.T) {
		payload := scopedPayload(t, workspace, "s-ide", object{"source": "compact", "workspace_roots": []string{workspace, t.TempDir()}})
		skippedHook(t, HostTraeIDE, SessionStart, payload, cfg, requests)
	})
}

func TestCodexPreCompactReturnsNeutralWithoutRecall(t *testing.T) {
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	payload := mustJSON(t, object{"cwd": t.TempDir(), "session_id": "s-precompact"})
	key := privateKey(t)
	for _, tc := range []struct {
		name string
		body string
	}{
		{"available memory", `{"context":"Available memory"}`},
		{"empty memory", `{"context":"","hits":[]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			client := localHandler(func(w http.ResponseWriter, _ *http.Request) {
				calls++
				if _, err := io.WriteString(w, tc.body); err != nil {
					t.Error(err)
				}
			})
			cfg := Config{GatewayURL: "http://127.0.0.1:1234", KeyFile: key, HTTPClient: client}
			var out bytes.Buffer
			err := Run(context.Background(), HostCodex, PreCompact, bytes.NewReader(payload), &out, cfg)
			if err != nil || out.String() != "{}\n" || calls != 0 {
				t.Fatalf("expected neutral Codex response without gateway calls, got out=%q err=%v calls=%d", out.String(), err, calls)
			}
		})
	}
}

func TestPreCompactAnchor(t *testing.T) {
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	workspace := t.TempDir()

	statusCode := http.StatusOK
	responseBody := `{"context":"### Session State\n- Active branch: main"}`
	cfg, requests := recordGateway(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(statusCode)
		if _, err := io.WriteString(w, responseBody); err != nil {
			t.Error(err)
		}
	})

	t.Run("adds Memlane Memory Anchor header when context is non-empty", func(t *testing.T) {
		payload := scopedPayload(t, workspace, "s-precompact", object{"prompt": "keep current refactor state"})
		out, err := Handle(context.Background(), HostTraeX, PreCompact, payload, cfg)
		requireOK(t, err)
		got := receiveHook(t, requests)
		reject(t,
			got.path != "/recall" || got.body["purpose"] != "precompact" || got.body["mode"] != "chunks" ||
				got.body["include_session_context"] != true || got.body["channel"] != "automatic" ||
				got.body["limit"] != float64(5) || got.body["query"] != "keep current refactor state",
			"unexpected PreCompact request: %+v", got)
		var doc struct {
			HookSpecificOutput struct {
				HookEventName     string `json:"hookEventName"`
				AdditionalContext string `json:"additionalContext"`
			} `json:"hookSpecificOutput"`
		}
		if err := json.Unmarshal(out, &doc); err != nil {
			t.Fatalf("invalid PreCompact output %s: %v", out, err)
		}
		want := "## Memlane Memory Anchor\n### Session State\n- Active branch: main"
		reject(t, doc.HookSpecificOutput.HookEventName != PreCompact || doc.HookSpecificOutput.AdditionalContext != want, "got %+v, want %q", doc.HookSpecificOutput, want)
	})

	t.Run("does not duplicate anchor header if gateway already provides it", func(t *testing.T) {
		responseBody = `{"context":"## Memlane Memory Anchor\n- Preserved fact"}`
		defer func() { responseBody = `{"context":"### Session State\n- Active branch: main"}` }()
		payload := mustJSON(t, object{"cwd": workspace, "session_id": "s-precompact"})
		out, err := Handle(context.Background(), HostTraeX, PreCompact, payload, cfg)
		requireOK(t, err)
		receiveHook(t, requests)
		var doc struct {
			HookSpecificOutput struct {
				AdditionalContext string `json:"additionalContext"`
			} `json:"hookSpecificOutput"`
		}
		requireOK(t, json.Unmarshal(out, &doc))
		reject(t, strings.Count(doc.HookSpecificOutput.AdditionalContext, "## Memlane Memory Anchor") != 1, "duplicated anchor header: %q", doc.HookSpecificOutput.AdditionalContext)
	})

	t.Run("empty context returns neutral object and errors fail open", func(t *testing.T) {
		responseBody = `{"context":"","hits":[]}`
		payload := mustJSON(t, object{"cwd": workspace, "session_id": "s-precompact"})
		out, err := Handle(context.Background(), HostTraeX, PreCompact, payload, cfg)
		if err != nil || string(out) != "{}" {
			t.Fatalf("expected {}, got out=%s err=%v", out, err)
		}
		receiveHook(t, requests)

		statusCode = http.StatusServiceUnavailable
		defer func() { statusCode = http.StatusOK }()
		runNeutralHook(t, HostTraeX, PreCompact, payload, cfg)
		receiveHook(t, requests)
	})
}

func TestCodexStopQARecovery(t *testing.T) {
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	workspace := t.TempDir()
	cfg, requests := ingestGateway(t)

	t.Run("only a matching Codex side chat header supplies the btw relation", func(t *testing.T) {
		const child = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
		const parent = "11111111-2222-4333-8444-555555555555"
		for _, tc := range []struct {
			source, id, forkedFrom, wantParent string
		}{
			{"tui_side_chat", child, parent, parent},
			{"user", child, parent, ""},
			{"tui_side_chat", parent, child, ""},
			{"tui_side_chat", child, child, ""},
		} {
			meta := object{"id": tc.id, "thread_source": tc.source, "forked_from_id": tc.forkedFrom}
			transcript := writeTranscriptJSONL(t, string(mustJSON(t, object{"type": "session_meta", "payload": meta})))
			body := mustJSON(t, object{"cwd": workspace, "session_id": child, "transcript_path": transcript,
				"question": "q", "last_assistant_message": "a", "tool_name": "read", "tool_use_id": "t"})
			for _, event := range []string{PostToolUse, Stop} {
				requireResult(Handle(context.Background(), HostCodex, event, body, cfg)).ok(t)
				got := receiveHook(t, requests)
				role := stringField(got, "subagent_role")
				reject(t, stringField(got, "parent_session_id") != tc.wantParent || (role == "btw") != (tc.wantParent != ""), "%s header %+v: unexpected relation in %+v", event, tc, got)
			}
		}
	})

	filler := `{"timestamp":"2026-11-26T09:00:00Z","type":"event_msg","payload":{"type":"agent_message","message":"` + strings.Repeat("x", 600*1024) + `"}}`
	for _, tc := range []struct {
		name, host, session, answer string
		lines                       []string
		want                        object
	}{
		{
			name: "recovers QA from Codex event_msg rollout JSONL", host: HostCodex, session: "codex-s1", answer: "Implemented two-tier Stop recovery.",
			lines: []string{
				`{"timestamp":"2026-11-26T10:00:00Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"turn-1","item":{"type":"UserMessage","id":"u1","content":[{"type":"text","text":"First question"}]}}}`,
				`{"timestamp":"2026-11-26T10:00:05Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-1","last_agent_message":"First answer"}}`,
				`{"timestamp":"2026-11-26T10:05:00Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"turn-2","item":{"type":"UserMessage","id":"u2","content":[{"type":"text","text":"Fix Stop hook pairing"}]}}}`,
				`{"timestamp":"2026-11-26T10:05:08Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"turn-2","item":{"type":"AgentMessage","id":"m2","content":[{"type":"Text","text":"Implemented two-tier Stop recovery."}]}}}`,
			},
			want: object{
				"kind": "capture_qa", "turn_id": "turn-2", "message_id": "turn-2",
				"content": object{"question": "Fix Stop hook pairing", "answer": "Implemented two-tier Stop recovery.",
					"prompt_time": "2026-11-26T10:05:00Z", "time": "2026-11-26T10:05:08Z"},
			},
		},
		{
			name: "recovers QA from Codex response_item skipping injected wrappers", host: HostTraeX, session: "traex-s1", answer: "Added PreCompact to Codex and TraeX.",
			lines: []string{
				`{"timestamp":"2026-11-26T10:00:00Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<environment_context>\ncwd: /tmp\n</environment_context>"}]}}`,
				`{"timestamp":"2026-11-26T10:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"# AGENTS.md instructions for repo"}]}}`,
				`{"timestamp":"2026-11-26T10:01:00Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Add PreCompact hook"}]}}`,
			},
			want: object{
				"content": object{"question": "Add PreCompact hook", "answer": "Added PreCompact to Codex and TraeX.",
					"prompt_time": "2026-11-26T10:01:00Z"},
			},
		},
		{
			name: "recovers QA from Claude-style JSONL and ignores tool_result and meta lines", host: HostCodex, session: "claude-s1", answer: "",
			lines: []string{
				`{"type":"user","uuid":"u-meta","timestamp":"2026-11-26T11:00:00Z","isMeta":true,"message":{"role":"user","content":"ignored meta"}}`,
				`{"type":"user","uuid":"u-1","timestamp":"2026-11-26T11:00:01Z","message":{"role":"user","content":"Check session end wakeup"}}`,
				`{"type":"assistant","uuid":"a-tool","timestamp":"2026-11-26T11:00:02Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"go test"}}]}}`,
				`{"type":"user","uuid":"u-res","timestamp":"2026-11-26T11:00:03Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"PASS"}]}}`,
				`{"type":"assistant","uuid":"a-1","timestamp":"2026-11-26T11:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"SessionEnd now calls /session-end."}]}}`,
			},
			want: object{
				"message_id": "turn:u-1", "content": object{"question": "Check session end wakeup",
					"answer": "SessionEnd now calls /session-end.", "prompt_time": "2026-11-26T11:00:01Z", "time": "2026-11-26T11:00:04Z"},
			},
		},
		{
			name: "oversized rollout reads bounded 1 MiB tail", host: HostCodex, session: "codex-big", answer: "Tail assistant answer",
			lines: []string{
				filler,
				filler,
				`{"timestamp":"2026-11-26T12:00:00Z","type":"event_msg","payload":{"type":"user_message","message":"Tail user question"}}`,
				`{"timestamp":"2026-11-26T12:00:05Z","type":"event_msg","payload":{"type":"agent_message","message":"Tail assistant answer"}}`,
			},
			want: object{
				"content": object{"question": "Tail user question", "answer": "Tail assistant answer"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fields := object{"transcript_path": writeTranscriptJSONL(t, tc.lines...)}
			if tc.answer != "" {
				fields["last_assistant_message"] = tc.answer
			}
			payload := scopedPayload(t, workspace, tc.session, fields)
			wantHookFields(t, capturedHook(t, tc.host, Stop, payload, cfg, requests), tc.want)
		})
	}

	t.Run("pairs late async Stop with matching earlier unit and skips aborted turns", func(t *testing.T) {
		transcript := writeTranscriptJSONL(t,
			`{"timestamp":"2026-11-26T10:00:00Z","type":"session_meta","payload":{"forked_from_id":"parent-1","history_mode":"legacy","timestamp":"2026-11-26T10:00:00Z"}}`,
			`{"timestamp":"2026-11-26T09:59:00Z","type":"event_msg","payload":{"type":"user_message","message":"Pre-fork parent question"}}`,
			`{"timestamp":"2026-11-26T09:59:10Z","type":"event_msg","payload":{"type":"agent_message","message":"Pre-fork parent answer"}}`,
			`{"timestamp":"2026-11-26T10:01:00Z","type":"event_msg","payload":{"type":"user_message","message":"Turn 1 question"}}`,
			`{"timestamp":"2026-11-26T10:01:05Z","type":"event_msg","payload":{"type":"task_complete","last_agent_message":"Turn 1   answer"}}`,
			`{"timestamp":"2026-11-26T10:02:00Z","type":"event_msg","payload":{"type":"user_message","message":"Turn 2 still running"}}`,
		)
		latePayload := scopedPayload(t, workspace, "codex-late", object{"transcript_path": transcript, "last_assistant_message": "Turn 1 answer"})
		got := capturedHook(t, HostCodex, Stop, latePayload, cfg, requests)
		content := got["content"].(object)
		reject(t, content["question"] != "Turn 1 question" || content["answer"] != "Turn 1 answer", "expected late Stop to match Turn 1, got %+v", got)

		abortedTranscript := writeTranscriptJSONL(t,
			`{"timestamp":"2026-11-26T10:01:00Z","type":"event_msg","payload":{"type":"user_message","message":"Completed Q"}}`,
			`{"timestamp":"2026-11-26T10:01:05Z","type":"event_msg","payload":{"type":"agent_message","message":"Completed A"}}`,
			`{"timestamp":"2026-11-26T10:02:00Z","type":"event_msg","payload":{"type":"user_message","message":"Aborted Q"}}`,
			`{"timestamp":"2026-11-26T10:02:02Z","type":"event_msg","payload":{"type":"turn_aborted"}}`,
		)
		abortedPayload := scopedPayload(t, workspace, "codex-aborted", object{"transcript_path": abortedTranscript})
		skippedHook(t, HostCodex, Stop, abortedPayload, cfg, requests)

		// R1-B1: interrupted transcript WITH last_assistant_message must skip /ingest completely (no tier-2 leak).
		abortedWithMsg := scopedPayload(t, workspace, "codex-aborted", object{"transcript_path": abortedTranscript, "last_assistant_message": "Partial progress before Esc"})
		skippedHook(t, HostCodex, Stop, abortedWithMsg, cfg, requests)

		claudeInterrupted := writeTranscriptJSONL(t,
			`{"type":"user","uuid":"u-int","timestamp":"2026-11-26T10:03:00Z","message":{"role":"user","content":"Run migration"}}`,
			`{"type":"assistant","uuid":"a-int","timestamp":"2026-11-26T10:03:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Starting migration..."}]}}`,
			`{"type":"user","uuid":"u-esc","timestamp":"2026-11-26T10:03:03Z","message":{"role":"user","content":"[Request interrupted by user for tool use]"}}`,
		)
		claudeInterruptedPayload := scopedPayload(t, workspace, "claude-aborted", object{"transcript_path": claudeInterrupted, "last_assistant_message": "Starting migration..."})
		skippedHook(t, HostCodex, Stop, claudeInterruptedPayload, cfg, requests)
	})

	t.Run("matches late Stop by turn_id and refuses to hijack newer turn", func(t *testing.T) {
		// Turn 1 (t1) has no flushed answer yet, Turn 2 (t2) already entered transcript.
		// Late Stop(turn_id=t1) must pair with Q1 (not Q2).
		bothInTranscript := writeTranscriptJSONL(t,
			`{"timestamp":"2026-11-26T10:10:00Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"t1","item":{"type":"UserMessage","id":"u1","content":[{"type":"text","text":"Question 1"}]}}}`,
			`{"timestamp":"2026-11-26T10:11:00Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"t2","item":{"type":"UserMessage","id":"u2","content":[{"type":"text","text":"Question 2"}]}}}`,
		)
		lateMatchPayload := scopedPayload(t, workspace, "codex-turn-match", object{"turn_id": "t1", "transcript_path": bothInTranscript, "last_assistant_message": "Answer 1"})
		gotMatched := capturedHook(t, HostCodex, Stop, lateMatchPayload, cfg, requests)
		matchedContent := gotMatched["content"].(object)
		reject(t, gotMatched["turn_id"] != "t1" || matchedContent["question"] != "Question 1" || matchedContent["answer"] != "Answer 1", "expected late Stop(t1) to pair with Question 1, got %+v", gotMatched)

		// Turn 1 (t1) is absent from transcript tail; only Turn 2 (t2) is present.
		// Late Stop(turn_id=t1) must NOT hijack Question 2; instead fall back to gateway pairing by turn_id.
		onlyNewTurn := writeTranscriptJSONL(t,
			`{"timestamp":"2026-11-26T10:11:00Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"t2","item":{"type":"UserMessage","id":"u2","content":[{"type":"text","text":"Question 2"}]}}}`,
		)
		lateFallbackPayload := scopedPayload(t, workspace, "codex-turn-fallback", object{"turn_id": "t1", "transcript_path": onlyNewTurn, "last_assistant_message": "Answer 1"})
		gotFallback := capturedHook(t, HostCodex, Stop, lateFallbackPayload, cfg, requests)
		fallbackContent := gotFallback["content"].(object)
		reject(t,
			gotFallback["turn_id"] != "t1" || gotFallback["message_id"] != "t1" ||
				fallbackContent["question"] != "" || fallbackContent["answer"] != "Answer 1",
			"expected tier-2 fallback without hijacking Question 2, got %+v", gotFallback)
		if _, hasCtx := fallbackContent["context"]; hasCtx {
			t.Fatalf("empty-question tier-2 capture must not pre-fill context.date: %+v", fallbackContent)
		}
	})

	t.Run("rejects symlink, directory, and relative transcript_path and fails open", func(t *testing.T) {
		realFile := writeTranscriptJSONL(t,
			`{"timestamp":"2026-11-26T12:00:00Z","type":"event_msg","payload":{"type":"user_message","message":"Secret prompt"}}`,
		)
		linkPath := filepath.Join(t.TempDir(), "rollout-link.jsonl")
		requireOK(t, os.Symlink(realFile, linkPath))
		for _, badPath := range []string{linkPath, t.TempDir(), "relative/rollout.jsonl"} {
			payload := scopedPayload(t, workspace, "codex-bad", object{"transcript_path": badPath, "last_assistant_message": "Answer"})
			if _, err := Handle(context.Background(), HostCodex, Stop, payload, cfg); !errors.Is(err, ErrInput) {
				t.Fatalf("path %q: expected ErrInput, got %v", badPath, err)
			}
			runNeutralHook(t, HostCodex, Stop, payload, cfg)
		}
		reject(t, len(requests) != 0, "rejected transcript_path must never forward to gateway, got %d requests", len(requests))
	})

	t.Run("forwards empty-question capture_qa for gateway pending-prompt pairing when transcript absent", func(t *testing.T) {
		payload := scopedPayload(t, workspace, "codex-pending", object{"turn_id": "turn-99", "last_assistant_message": "Final answer without transcript"})
		got := capturedHook(t, HostCodex, Stop, payload, cfg, requests)
		content := got["content"].(object)
		reject(t,
			got["kind"] != "capture_qa" || got["session_id"] != "codex-pending" ||
				got["turn_id"] != "turn-99" || got["message_id"] != "turn-99" ||
				content["question"] != "" || content["answer"] != "Final answer without transcript",
			"unexpected Tier-2 Stop capture: %+v", got)
		if _, hasCtx := content["context"]; hasCtx {
			t.Fatalf("empty-question Tier-2 capture must not pre-fill context.date: %+v", content)
		}

		// Also works for TRAE IDE with valid single workspace_root and missing transcript file.
		idePayload := scopedPayload(t, workspace, "ide-pending", object{"workspace_roots": []string{workspace}, "transcript_path": filepath.Join(t.TempDir(), "missing.jsonl"), "last_assistant_message": "IDE answer"})
		gotIDE := capturedHook(t, HostTraeIDE, Stop, idePayload, cfg, requests)
		ideContent := gotIDE["content"].(object)
		reject(t, gotIDE["host"] != HostTraeIDE || ideContent["question"] != "" || ideContent["answer"] != "IDE answer", "unexpected TRAE IDE Tier-2 capture: %+v", gotIDE)
	})

	t.Run("skips Stop when question and session_id are both empty", func(t *testing.T) {
		payload := mustJSON(t, object{
			"cwd":                    workspace,
			"last_assistant_message": "Orphan answer without session",
		})
		skippedHook(t, HostCodex, Stop, payload, cfg, requests)
	})
}

func TestSessionEndNotification(t *testing.T) {
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	workspace := t.TempDir()

	sessionEndStatus := http.StatusAccepted
	cfg, requests := recordGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/session-end" {
			w.WriteHeader(sessionEndStatus)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})

	t.Run("SessionEnd without QA sends only /session-end", func(t *testing.T) {
		payload := scopedPayload(t, workspace, "s-end", object{"project_id": "proj-end"})
		neutralHook(t, HostCodex, SessionEnd, payload, cfg)
		got := receiveHook(t, requests)
		reject(t,
			got.path != "/session-end" || got.body["workspace"] != workspace ||
				got.body["project_id"] != "proj-end" || got.body["session_id"] != "s-end" || got.body["host"] != HostCodex,
			"unexpected /session-end request: %+v", got)
		reject(t, len(requests) != 0, "unexpected extra requests: %d", len(requests))
	})

	t.Run("SessionEnd with QA sends /ingest then /session-end", func(t *testing.T) {
		payload := scopedPayload(t, workspace, "s-end-qa", object{"question": "final question", "answer": "final answer", "event_id": "ev-end"})
		neutralHook(t, HostTraeX, SessionEnd, payload, cfg)
		first := receiveHook(t, requests)
		second := receiveHook(t, requests)
		reject(t, first.path != "/ingest" || first.body["kind"] != "capture_qa", "expected /ingest first, got %+v", first)
		reject(t, second.path != "/session-end" || second.body["session_id"] != "s-end-qa" || second.body["host"] != HostTraeX, "expected /session-end second, got %+v", second)
	})

	t.Run("SessionEnd skips /session-end without session_id or resolvable scope", func(t *testing.T) {
		for _, payload := range []object{
			{"cwd": workspace},
			{"session_id": "s-no-scope"},
		} {
			skippedHook(t, HostCodex, SessionEnd, mustJSON(t, payload), cfg, requests)
		}
	})

	t.Run("SessionEnd fails open when /session-end returns HTTP error", func(t *testing.T) {
		sessionEndStatus = http.StatusNotFound
		defer func() { sessionEndStatus = http.StatusAccepted }()
		payload := mustJSON(t, object{"cwd": workspace, "session_id": "s-404"})
		runNeutralHook(t, HostCodex, SessionEnd, payload, cfg)
		receiveHook(t, requests)
	})
}

func TestSessionEndIngestFailureStillSendsSessionEnd(t *testing.T) {
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	payload := scopedPayload(t, t.TempDir(), "sess-decouple", object{"question": "q", "answer": "a"})
	for _, tc := range []struct {
		name   string
		status int
	}{
		{"ingest 500 still forwards session-end", http.StatusAccepted},
		{"both fail returns joined error", http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var paths []string
			cfg := hookGateway(t, func(w http.ResponseWriter, r *http.Request) {
				paths = append(paths, r.URL.Path)
				if r.URL.Path == "/ingest" {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				w.WriteHeader(tc.status)
			})
			_, err := Handle(context.Background(), HostCodex, SessionEnd, payload, cfg)
			reject(t, !errors.Is(err, HTTPError(http.StatusInternalServerError)), "missing ingest error: %v", err)
			reject(t, tc.status >= 400 && !errors.Is(err, HTTPError(tc.status)), "missing joined session-end error: %v", err)
			reject(t, !slices.Equal(paths, []string{"/ingest", "/session-end"}), "unexpected requests: %v", paths)
		})
	}
}

func TestCaptureFilterPatchTargetsAndSecrets(t *testing.T) {
	const token = "sk-abcdefghijklmnopqrstuvwxyz0123456789"
	for _, tc := range []struct {
		name, tool, patch, rule, category string
	}{
		{"ordinary properties", "APPLY_PATCH", "*** Begin Patch\n*** Update File: foo.go\n@@\n+value := item.key\n-obj.key\n*** End Patch", "", ""},
		{"native hunk with header-shaped body", "apply_patch", "*** Begin Patch\n*** Update File: foo.go\n@@\n+++ b/private.key\n*** End Patch", "", ""},
		{"unified hunk with header-shaped body", "apply_patch", "--- a/foo.go\n+++ b/foo.go\n@@ -1 +1 @@\n--- a/private.key\n+++ b/private.key", "", ""},
		{"sensitive update", "apply_patch", "*** Update File: certs/server.key\n+body stays local", "*.key", "sensitive_path"},
		{"sensitive addition", "Edit", "*** Add File: tls/dev.pem\n+body stays local", "*.pem", "sensitive_path"},
		{"sensitive deletion", "PATCH", "*** Delete File: /private/.netrc", ".netrc", "sensitive_path"},
		{"sensitive rename", "edit_patch", "*** Update File: foo.go\n*** Move to: certs/server.key", "*.key", "sensitive_path"},
		{"unified addition", "edit", "--- /dev/null\n+++ b/.env.local\n@@ -0,0 +1 @@\n+body stays local", ".env.*", "sensitive_path"},
		{"single unified header", "patch", "+++ b/.env.local", ".env.*", "sensitive_path"},
		{"placeholder", "apply_patch", "*** Update File: foo.go\n+Authorization: Bearer <token>\n+Authorization: Bearer REDACTED", "", ""},
		{"real private key", "apply_patch", "*** Update File: foo.go\n+-----BEGIN PRIVATE KEY-----", "private_key", "secret_value"},
		{"real API token", "apply_patch", "*** Update File: foo.go\n+" + token, "api_token", "secret_value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := EvaluateCaptureFilter(CaptureFilterInput{Host: "traex", Kind: "capture_trace", Content: map[string]any{
				"origin_function": tc.tool, "method_params": map[string]any{"command": tc.patch},
			}})
			reject(t, got.Blocked != (tc.rule != "") || got.Rule != tc.rule || got.Category != tc.category, "unexpected decision: %+v", got)
			reject(t,
				tc.category == "sensitive_path" && (got.Source != "apply_patch" ||
					!strings.Contains(got.Reason, "TRAE CLI 补丁路径命中 `"+tc.rule+"`") ||
					!strings.Contains(got.Reason, "规则命中本身不足以确认补丁包含密钥")),
				"unexpected reason: %+v", got)
			for _, private := range []string{"certs/server.key", "tls/dev.pem", ".env.local", "/private/.netrc", "body stays local", "-----BEGIN PRIVATE KEY-----", token} {
				reject(t, strings.Contains(got.Reason+got.NextAction, private), "private content leaked in the filter result")
			}
		})
	}
}

func TestCaptureFilterShellArgumentsAndStructuredCredentials(t *testing.T) {
	for command, rule := range map[string]string{
		"grep item.key foo.go": "", "rg --glob '*.go' obj.key": "", "rg -e 'obj.key' foo.go": "",
		"grep 'obj.key' 'certs/server.key'": "*.key", "cat certs/server.key": "*.key",
		"cat 'a path/server.key'": "*.key", "cat server.key": "*.key", "cat .env": ".env",
		"cat ~/.ssh/id_rsa": "id_rsa", "openssl req -out tls.key": "*.key",
		"grep foo src.go; cat > private.key": "*.key", "node -e 'item.key'": "",
	} {
		got := EvaluateCaptureFilter(CaptureFilterInput{Kind: "capture_trace", Content: map[string]any{"cmd": command}})
		if got.Rule != rule || got.Blocked && got.Source != "shell_command" {
			t.Errorf("%q: %+v", command, got)
		}
	}
	for _, tc := range []struct {
		kind, rule, source string
		content            any
	}{
		{"capture_trace", "*.p12", "tool_path", map[string]any{"tool_name": "read", "paths": []any{"src.go", "certs/private.p12"}}},
		{"capture_qa", "bearer_token", "content", map[string]any{"context": map[string]any{"Authorization": "Bearer x1Y2z3"}}},
		{"capture_qa", "api_token", "content", map[string]any{"answer": "ghp_abcdefghijklmnopqrstuvwxyz"}},
		{"document", "api_token", "content", "AKIA12345678901ABCDE"},
		{"capture_qa", "", "", map[string]any{"question": "obj.key", "answer": "Authorization: Bearer REDACTED"}},
	} {
		got := EvaluateCaptureFilter(CaptureFilterInput{Kind: tc.kind, Content: tc.content})
		if got.Rule != tc.rule || got.Source != tc.source {
			t.Errorf("%v: %+v", tc, got)
		}
	}
}

func TestAntigravityMultiRootWorkspaceIsolation(t *testing.T) {
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	base := t.TempDir()
	rootA := filepath.Join(base, "repo-a")
	rootB := filepath.Join(base, "repo-b")
	rootBSub := filepath.Join(rootB, "pkg", "api")
	outside := filepath.Join(base, "outside")
	requireOK(t, os.MkdirAll(rootA, 0o700))
	requireOK(t, os.MkdirAll(rootBSub, 0o700))
	requireOK(t, os.MkdirAll(outside, 0o700))
	symRootB := filepath.Join(base, "repo-b-link")
	requireOK(t, os.Symlink(rootB, symRootB))

	cfg, requests := recordGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/recall" {
			_, _ = io.WriteString(w, `{"hits":[{"title":"Memory","snippet":"ok"}]}`)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})

	t.Run("multi-root without cwd fails closed even with supplied project_id", func(t *testing.T) {
		for _, tc := range []struct {
			event   string
			payload object
		}{
			{PreInvocation, object{
				"conversationId": "conv-multi-1",
				"workspacePaths": []string{rootA, rootB},
				"project_id":     "supplied",
				"lastUserInput":  "check isolation",
			}},
			{PostToolUse, object{
				"conversationId": "conv-multi-1",
				"workspacePaths": []string{rootA, rootB},
				"project_id":     "supplied",
				"toolCall":       object{"id": "call-1", "name": "run_command", "args": object{"CommandLine": "go test"}},
			}},
			{Stop, object{
				"conversationId": "conv-multi-1",
				"workspacePaths": []string{rootA, rootB},
				"project_id":     "supplied",
				"question":       "q",
				"answer":         "a",
			}},
		} {
			skippedHook(t, HostAntigravity, tc.event, mustJSON(t, tc.payload), cfg, requests)
		}
	})

	t.Run("multi-root with cwd uniquely matching one root uses cwd including symlinks", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			roots []string
			cwd   string
		}{
			{"exact root match", []string{rootA, rootB}, rootB},
			{"nested subdir match", []string{rootA, rootB}, rootBSub},
			{"symlinked root match", []string{rootA, symRootB}, rootBSub},
			{"duplicate symlinked same root", []string{rootB, symRootB}, rootBSub},
		} {
			t.Run(tc.name, func(t *testing.T) {
				payload := mustJSON(t, object{
					"conversationId": "conv-multi-ok",
					"workspacePaths": tc.roots,
					"cwd":            tc.cwd,
					"lastUserInput":  "find notes",
				})
				out, err := Handle(context.Background(), HostAntigravity, PreInvocation, payload, cfg)
				reject(t, err != nil || !bytes.Contains(out, []byte("injectSteps")), "out=%s err=%v", out, err)
				got := receiveHook(t, requests)
				reject(t, got.path != "/recall" || got.body["workspace"] != filepath.Clean(tc.cwd), "got=%+v want workspace=%q", got, tc.cwd)
			})
		}
	})

	t.Run("multi-root rejects outside, ambiguous nested, or invalid roots", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			roots any
			cwd   string
		}{
			{"cwd outside all roots", []string{rootA, rootB}, outside},
			{"ambiguous nested roots", []string{rootB, rootBSub}, filepath.Join(rootBSub, "handler")},
			{"relative root entry", []string{rootA, "relative/root"}, rootA},
			{"non-string root entry", []any{rootA, 42}, rootA},
		} {
			t.Run(tc.name, func(t *testing.T) {
				payload := mustJSON(t, object{
					"conversationId": "conv-multi-bad",
					"workspacePaths": tc.roots,
					"cwd":            tc.cwd,
					"lastUserInput":  "find notes",
				})
				skippedHook(t, HostAntigravity, PreInvocation, payload, cfg, requests)
			})
		}
	})

	t.Run("single-root workspacePaths remains supported with and without cwd", func(t *testing.T) {
		rootASub := filepath.Join(rootA, "pkg", "web")
		requireOK(t, os.MkdirAll(rootASub, 0o700))
		for _, tc := range []struct {
			name   string
			cwd    string
			wantWS string
		}{
			{"single root without cwd", "", rootA},
			{"single root with subdir cwd", rootASub, rootASub},
			{"single root with outside cwd", rootBSub, rootBSub},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fields := object{
					"conversationId": "conv-single",
					"workspacePaths": []string{rootA},
					"lastUserInput":  "find notes",
				}
				if tc.cwd != "" {
					fields["cwd"] = tc.cwd
				}
				out, err := Handle(context.Background(), HostAntigravity, PreInvocation, mustJSON(t, fields), cfg)
				reject(t, err != nil || !bytes.Contains(out, []byte("injectSteps")), "out=%s err=%v", out, err)
				got := receiveHook(t, requests)
				reject(t, got.path != "/recall" || got.body["workspace"] != tc.wantWS, "got=%+v want workspace=%q", got, tc.wantWS)
			})
		}
	})
}

func TestAntigravityChildSessionStopCapture(t *testing.T) {
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	workspace := t.TempDir()
	cfg, requests := ingestGateway(t)

	const coordUUID = "11111111-2222-4333-8444-555555555555"
	const prevPosterUUID = "99999999-8888-4777-8666-555555555555"
	const workerUUID = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	const monitorUUID = "bbbbbbbb-cccc-4ddd-8eee-ffffffffffff"
	const subagentUUID = "cccccccc-dddd-4eee-8fff-111111111111"

	t.Run("swarm worker resolves coordinator past step 0 wakeup stub and captures post_message reply", func(t *testing.T) {
		brainRoot := t.TempDir()
		transcript := writeBrainTranscript(t, brainRoot, workerUUID,
			agySystem(t, 0, "<SYSTEM_MESSAGE>\n[Message] timestamp=2026-12-07T10:00:00Z sender="+prevPosterUUID+" priority=MESSAGE_PRIORITY_HIGH content=[swarm] new board message #31\n</SYSTEM_MESSAGE>", object{"created_at": "2026-12-07T10:00:00Z"}),
			agySystem(t, 1, "<SYSTEM_MESSAGE>\n[Message] timestamp=2026-12-07T10:00:01Z sender="+coordUUID+" priority=MESSAGE_PRIORITY_HIGH content=You have just started. Your assignment (recorded on the board as #31 for @author):\n\nFix child Stop capture.\n</SYSTEM_MESSAGE>", object{"created_at": "2026-12-07T10:00:01Z"}),
			agyAssistant(t, 2, "Meanwhile, committing.", object{
				"created_at": "2026-12-07T10:01:00Z",
				"tool_calls": []any{object{"name": "run_command", "args": object{"CommandLine": "git commit"}}},
			}),
			agyAssistant(t, 3, "", object{
				"created_at": "2026-12-07T10:02:00Z",
				"tool_calls": []any{object{"name": "swarm_wait", "args": object{"since": 31}}},
			}),
			agyAssistant(t, 4, "", object{
				"created_at": "2026-12-07T10:03:00Z",
				"tool_calls": []any{
					object{"name": "post_message", "args": object{"text": `"@coordinator Done.\nAll tests pass."`}},
					object{"name": "swarm_wait", "args": object{"since": 32}},
				},
			}),
		)
		payload := agyPayload(t, workspace, workerUUID, transcript, false, nil)
		got := capturedHook(t, HostAntigravity, Stop, payload, cfg, requests)
		content := got["content"].(object)
		reject(t,
			got["kind"] != "capture_qa" ||
				got["session_id"] != "antigravity-"+workerUUID ||
				got["parent_session_id"] != "antigravity-"+coordUUID ||
				got["subagent_role"] != "author" ||
				got["message_id"] != "turn:"+workerUUID+":1:4" ||
				!strings.Contains(stringField(content, "question"), "Fix child Stop capture.") ||
				content["answer"] != "@coordinator Done.\nAll tests pass." ||
				content["prompt_time"] != "2026-12-07T10:00:01Z" ||
				content["time"] != "2026-12-07T10:03:00Z",
			"unexpected swarm worker Stop capture: %+v", got)
	})

	t.Run("swarm worker recovers truncated compact args and sibling transcript_full.jsonl", func(t *testing.T) {
		brainRoot := t.TempDir()
		// First test truncated compact JSON-quoted string without sibling full file.
		transcriptNoFull := writeBrainTranscript(t, brainRoot, workerUUID,
			agySystem(t, 0, "<SYSTEM_MESSAGE>\n[Message] sender="+prevPosterUUID+" content=[swarm] new board message #31\n</SYSTEM_MESSAGE>", object{"created_at": "2026-12-07T10:00:00Z"}),
			agySystem(t, 1, "<SYSTEM_MESSAGE>\n[Message] sender="+coordUUID+" content=Implement feature X\n</SYSTEM_MESSAGE>", object{"created_at": "2026-12-07T10:00:01Z"}),
			agyAssistant(t, 2, "", object{
				"created_at": "2026-12-07T10:03:00Z",
				"tool_calls": []any{object{"name": "post_message", "args": object{"text": `"@coordinator Done\nLine \"quoted\" \\\\path`}}},
			}),
		)
		swarmDir := filepath.Join(brainRoot, coordUUID, ".system_generated", "swarm")
		requireOK(t, os.MkdirAll(swarmDir, 0o700))
		writeConfig(t, filepath.Join(swarmDir, "members.json"), `{"members":{"hook-worker":{"conversation_id":"`+workerUUID+`"}}}`)
		got := capturedHook(t, HostAntigravity, Stop, agyPayload(t, workspace, workerUUID, transcriptNoFull, false, nil), cfg, requests)
		reject(t,
			got["parent_session_id"] != "antigravity-"+coordUUID ||
				got["subagent_role"] != "hook-worker" ||
				got["content"].(object)["answer"] != "@coordinator Done\nLine \"quoted\" \\\\path",
			"unexpected truncated fallback capture: %+v", got)

		// Now write compact transcript with truncated_fields + sibling transcript_full.jsonl.
		brainRoot2 := t.TempDir()
		transcript := writeBrainTranscript(t, brainRoot2, workerUUID,
			agySystem(t, 0, "<SYSTEM_MESSAGE>\n[Message] sender="+coordUUID+" content=Truncated prompt...\n</SYSTEM_MESSAGE>", object{
				"created_at":       "2026-12-07T10:00:00Z",
				"truncated_fields": []string{"content"},
			}),
			agyAssistant(t, 1, "", object{
				"created_at":       "2026-12-07T10:03:00Z",
				"truncated_fields": []string{"tool_calls"},
				"tool_calls":       []any{object{"name": "post_message", "args": object{"text": `"@coordinator short...`}}},
			}),
		)
		fullPath := filepath.Join(filepath.Dir(transcript), "transcript_full.jsonl")
		fullLines := strings.Join([]string{
			agySystem(t, 0, "<SYSTEM_MESSAGE>\n[Message] sender="+coordUUID+" content=Full untruncated assignment for @reviewer): audit everything\n</SYSTEM_MESSAGE>", object{"created_at": "2026-12-07T10:00:00Z"}),
			agyAssistant(t, 1, "", object{
				"created_at": "2026-12-07T10:03:00Z",
				"tool_calls": []any{object{"name": "post_message", "args": object{"text": "@coordinator Full untruncated review report"}}},
			}),
		}, "\n") + "\n"
		writeConfig(t, fullPath, fullLines)

		gotFull := capturedHook(t, HostAntigravity, Stop, agyPayload(t, workspace, workerUUID, transcript, false, nil), cfg, requests)
		contentFull := gotFull["content"].(object)
		reject(t,
			!strings.Contains(stringField(contentFull, "question"), "Full untruncated assignment") ||
				contentFull["answer"] != "@coordinator Full untruncated review report",
			"expected sibling transcript_full.jsonl untruncation, got: %+v", gotFull)
	})

	t.Run("monitor silent cron tick skipped while stall alert captured and not re-emitted on later silent tick", func(t *testing.T) {
		brainRoot := t.TempDir()
		// 1. Silent cron tick: read_board + swarm_wait, no post_message -> skipped.
		silentTranscript := writeBrainTranscript(t, brainRoot, monitorUUID,
			agySystem(t, 0, "<SYSTEM_MESSAGE>\n[Message] sender="+coordUUID+" content=You are monitor for @monitor): check swarm health\n</SYSTEM_MESSAGE>", object{"created_at": "2026-12-07T10:00:00Z"}),
			agyAssistant(t, 1, "", object{
				"created_at": "2026-12-07T10:00:05Z",
				"tool_calls": []any{
					object{"name": "read_board", "args": object{"since": 0}},
					object{"name": "swarm_wait", "args": object{"since": 1}},
				},
			}),
		)
		skippedHook(t, HostAntigravity, Stop, agyPayload(t, workspace, monitorUUID, silentTranscript, false, nil), cfg, requests)

		// 2. Monitor posts stall alert -> captured.
		alertTranscript := writeBrainTranscript(t, brainRoot, monitorUUID,
			agySystem(t, 0, "<SYSTEM_MESSAGE>\n[Message] sender="+coordUUID+" content=You are monitor for @monitor): check swarm health\n</SYSTEM_MESSAGE>", object{"created_at": "2026-12-07T10:00:00Z"}),
			agyAssistant(t, 1, "", object{
				"created_at": "2026-12-07T10:05:00Z",
				"tool_calls": []any{object{"name": "post_message", "args": object{"text": "@author Please check stalled build"}}},
			}),
		)
		gotAlert := capturedHook(t, HostAntigravity, Stop, agyPayload(t, workspace, monitorUUID, alertTranscript, false, nil), cfg, requests)
		reject(t, gotAlert["content"].(object)["answer"] != "@author Please check stalled build" || gotAlert["subagent_role"] != "monitor", "unexpected alert capture: %+v", gotAlert)

		// 3. Subsequent wakeup + silent tick after stall alert -> skipped (must NOT re-emit step 1).
		laterSilentTranscript := writeBrainTranscript(t, brainRoot, monitorUUID,
			agySystem(t, 0, "<SYSTEM_MESSAGE>\n[Message] sender="+coordUUID+" content=You are monitor for @monitor): check swarm health\n</SYSTEM_MESSAGE>", object{"created_at": "2026-12-07T10:00:00Z"}),
			agyAssistant(t, 1, "", object{
				"created_at": "2026-12-07T10:05:00Z",
				"tool_calls": []any{object{"name": "post_message", "args": object{"text": "@author Please check stalled build"}}},
			}),
			agySystem(t, 2, "<SYSTEM_MESSAGE>\n[Message] sender="+coordUUID+" content=[swarm] new board message #40\n</SYSTEM_MESSAGE>", object{"created_at": "2026-12-07T10:10:00Z"}),
			agyAssistant(t, 3, "", object{
				"created_at": "2026-12-07T10:10:02Z",
				"tool_calls": []any{
					object{"name": "read_board", "args": object{"since": 39}},
					object{"name": "swarm_wait", "args": object{"since": 40}},
				},
			}),
		)
		skippedHook(t, HostAntigravity, Stop, agyPayload(t, workspace, monitorUUID, laterSilentTranscript, false, nil), cfg, requests)
	})

	t.Run("multi-turn invoke_subagent send_message and top-level coordinator regression", func(t *testing.T) {
		brainRoot := t.TempDir()
		// Turn 1 + Turn 2 for invoke_subagent using send_message.
		subTranscript := writeBrainTranscript(t, brainRoot, subagentUUID,
			agySystem(t, 0, "<SYSTEM_MESSAGE>\n[Message] sender="+coordUUID+" content=Turn 1: inspect kit/agents\n</SYSTEM_MESSAGE>", object{"created_at": "2026-12-07T10:00:00Z"}),
			agyAssistant(t, 1, "", object{
				"created_at": "2026-12-07T10:01:00Z",
				"tool_calls": []any{object{"name": "send_message", "args": object{"Message": "Turn 1 report: kit/agents clean"}}},
			}),
			agySystem(t, 2, "<SYSTEM_MESSAGE>\n[Message] sender="+coordUUID+" content=Turn 2: inspect core/hooks\n</SYSTEM_MESSAGE>", object{"created_at": "2026-12-07T10:02:00Z"}),
			agyAssistant(t, 3, "Checking files.", object{
				"created_at": "2026-12-07T10:02:30Z",
				"tool_calls": []any{object{"name": "read_file", "args": object{"Path": "/tmp/a.go"}}},
			}),
			agyAssistant(t, 4, "", object{
				"created_at": "2026-12-07T10:03:00Z",
				"tool_calls": []any{object{"name": "send_message", "args": object{"message": "Turn 2 report: core/hooks clean"}}},
			}),
		)
		gotSub := capturedHook(t, HostAntigravity, Stop, agyPayload(t, workspace, subagentUUID, subTranscript, false, nil), cfg, requests)
		subContent := gotSub["content"].(object)
		reject(t,
			gotSub["parent_session_id"] != "antigravity-"+coordUUID ||
				gotSub["message_id"] != "turn:"+subagentUUID+":2:4" ||
				subContent["question"] != "Turn 2: inspect core/hooks" ||
				subContent["answer"] != "Turn 2 report: core/hooks clean",
			"unexpected Turn 2 subagent capture: %+v", gotSub)

		// Top-level coordinator with USER_EXPLICIT + subagent reply SYSTEM_MESSAGE stays unlinked.
		coordTranscript := writeBrainTranscript(t, brainRoot, coordUUID,
			agyUser(t, 0, "<USER_REQUEST>\nCoordinate the review\n</USER_REQUEST>", object{"created_at": "2026-12-07T10:00:00Z"}),
			agyAssistant(t, 1, "Dispatching subagent.", object{
				"created_at": "2026-12-07T10:00:10Z",
				"tool_calls": []any{object{"name": "invoke_subagent", "args": object{"Prompt": "inspect"}}},
			}),
			agySystem(t, 2, "<SYSTEM_MESSAGE>\n[Message] sender="+subagentUUID+" content=Turn 1 report: clean\n</SYSTEM_MESSAGE>", object{"created_at": "2026-12-07T10:01:00Z"}),
			agyAssistant(t, 3, "All checks passed across subagents.", object{"created_at": "2026-12-07T10:01:30Z"}),
		)
		gotCoord := capturedHook(t, HostAntigravity, Stop, agyPayload(t, workspace, coordUUID, coordTranscript, false, nil), cfg, requests)
		_, hasParent := gotCoord["parent_session_id"]
		_, hasRole := gotCoord["subagent_role"]
		coordContent := gotCoord["content"].(object)
		reject(t,
			hasParent || hasRole ||
				gotCoord["message_id"] != "turn:"+coordUUID+":0:3" ||
				coordContent["question"] != "Coordinate the review" ||
				coordContent["answer"] != "All checks passed across subagents.",
			"unexpected coordinator Stop capture: %+v", gotCoord)
	})

	t.Run("tool reply takes precedence over transitional preamble content and non-btw role is sanitized", func(t *testing.T) {
		brainRoot := t.TempDir()
		transcript := writeBrainTranscript(t, brainRoot, workerUUID,
			agySystem(t, 0, "<SYSTEM_MESSAGE>\n[Message] sender="+coordUUID+" content=You have just started. Your assignment (recorded on the board as #50 for @btw):\n\nAudit hooks.\n</SYSTEM_MESSAGE>", object{"created_at": "2026-12-07T10:00:00Z"}),
			agyAssistant(t, 1, "Posting report.", object{
				"created_at": "2026-12-07T10:02:00Z",
				"tool_calls": []any{object{"name": "post_message", "args": object{"text": "@coordinator Full report: all checks passed."}}},
			}),
		)
		got := capturedHook(t, HostAntigravity, Stop, agyPayload(t, workspace, workerUUID, transcript, false, nil), cfg, requests)
		content := got["content"].(object)
		reject(t,
			got["parent_session_id"] != "antigravity-"+coordUUID ||
				got["subagent_role"] != "subagent" ||
				content["answer"] != "@coordinator Full report: all checks passed.",
			"expected tool reply over preamble and btw->subagent sanitization, got: %+v", got)
	})
}

func TestCodexSubagentRoutingAndSubagentStop(t *testing.T) {
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	workspace := t.TempDir()
	cfg, requests := ingestGateway(t)

	const parentUUID = "11111111-2222-4333-8444-555555555555"
	const childUUID = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"

	t.Run("SubagentStop rejected for non-Codex hosts", func(t *testing.T) {
		payload := scopedPayload(t, workspace, parentUUID, object{"agent_id": childUUID, "last_assistant_message": "done"})
		for _, host := range []string{HostTraeX, HostTraeIDE, HostAntigravity} {
			if _, err := Handle(context.Background(), host, SubagentStop, payload, cfg); !errors.Is(err, ErrEvent) {
				t.Fatalf("host %s SubagentStop: got err=%v, want ErrEvent", host, err)
			}
		}
	})

	t.Run("PostToolUse and PostToolUseFailure with agent_id route to child session", func(t *testing.T) {
		parentRollout := writeTranscriptJSONL(t,
			string(mustJSON(t, object{
				"type":    "session_meta",
				"payload": object{"id": parentUUID, "thread_source": "user", "source": "cli"},
			})),
		)
		toolPayload := scopedPayload(t, workspace, parentUUID, object{
			"agent_id":        childUUID,
			"agent_type":      "explorer",
			"transcript_path": parentRollout,
			"tool_name":       "read_file",
			"tool_use_id":     "call-sub-1",
			"tool_input":      object{"path": "core/hooks/adapter.go"},
			"tool_response":   "ok",
		})
		got := capturedHook(t, HostCodex, PostToolUse, toolPayload, cfg, requests)
		reject(t,
			got["kind"] != "capture_trace" ||
				got["session_id"] != childUUID ||
				got["parent_session_id"] != parentUUID ||
				got["subagent_role"] != "explorer",
			"unexpected Codex subagent PostToolUse: %+v", got)

		failPayload := scopedPayload(t, workspace, parentUUID, object{
			"agent_id":        childUUID,
			"agent_type":      "btw",
			"transcript_path": parentRollout,
			"origin_function": "bash",
			"call_id":         "call-sub-2",
			"error":           object{"message": "exit 1"},
		})
		gotFail := capturedHook(t, HostCodex, PostToolUseFailure, failPayload, cfg, requests)
		reject(t,
			gotFail["session_id"] != childUUID ||
				gotFail["parent_session_id"] != parentUUID ||
				gotFail["subagent_role"] != "subagent",
			"expected btw role sanitized to subagent, got: %+v", gotFail)
	})

	t.Run("SubagentStop reads agent_transcript_path encrypted agent_message without leaking ciphertext or reading parent rollout", func(t *testing.T) {
		parentRollout := writeTranscriptJSONL(t,
			string(mustJSON(t, object{
				"type":    "session_meta",
				"payload": object{"id": parentUUID, "thread_source": "user"},
			})),
			`{"timestamp":"2026-12-07T09:00:00Z","type":"event_msg","payload":{"type":"user_message","message":"PARENT SECRET QUESTION"}}`,
			`{"timestamp":"2026-12-07T09:00:05Z","type":"event_msg","payload":{"type":"agent_message","message":"PARENT SECRET ANSWER"}}`,
		)
		childRollout := writeTranscriptJSONL(t,
			string(mustJSON(t, object{
				"type": "session_meta",
				"payload": object{
					"id":               childUUID,
					"parent_thread_id": parentUUID,
					"thread_source":    "subagent",
					"agent_path":       "/root/aux_implement",
					"agent_nickname":   "Plato",
					"source": object{
						"subagent": object{
							"thread_spawn": object{
								"parent_thread_id": parentUUID,
								"agent_path":       "/root/aux_implement",
								"agent_nickname":   "Plato",
								"agent_role":       "default",
							},
						},
					},
				},
			})),
			string(mustJSON(t, object{
				"timestamp": "2026-12-07T10:00:00Z",
				"type":      "response_item",
				"payload": object{
					"type": "agent_message",
					"content": []any{
						object{"type": "input_text", "text": "Message Type: NEW_TASK\nTask name: /root/aux_implement\nSender: /root\nPayload:\n"},
						object{"type": "encrypted_content", "encrypted_content": "gAAAAABencryptedSecretCiphertext"},
					},
					"internal_chat_message_metadata_passthrough": object{"turn_id": "turn-sub-42"},
				},
			})),
			`{"timestamp":"2026-12-07T10:02:00Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-sub-42","last_agent_message":"Implemented aux module cleanly."}}`,
		)

		payload := scopedPayload(t, workspace, parentUUID, object{
			"agent_id":               childUUID,
			"agent_type":             "default",
			"agent_transcript_path":  childRollout,
			"transcript_path":        parentRollout,
			"last_assistant_message": "Implemented aux module cleanly.",
			"turn_id":                "turn-sub-42",
		})
		got := capturedHook(t, HostCodex, SubagentStop, payload, cfg, requests)
		content := got["content"].(object)
		q := stringField(content, "question")
		wantQ := "Message Type: NEW_TASK\nTask name: /root/aux_implement\nSender: /root\n[Payload encrypted by Codex host]"
		reject(t,
			got["kind"] != "capture_qa" ||
				got["session_id"] != childUUID ||
				got["parent_session_id"] != parentUUID ||
				got["subagent_role"] != "aux_implement" ||
				got["turn_id"] != "turn-sub-42" ||
				got["message_id"] != "turn-sub-42" ||
				q != wantQ ||
				strings.Contains(q, "gAAAAAB") ||
				strings.Contains(q, "PARENT SECRET") ||
				content["answer"] != "Implemented aux module cleanly." ||
				content["prompt_time"] != "2026-12-07T10:00:00Z" ||
				content["time"] != "2026-12-07T10:02:00Z",
			"unexpected Codex SubagentStop capture: %+v", got)
	})

	t.Run("SubagentStop handles null agent_transcript_path fallback and empty answer skip", func(t *testing.T) {
		parentRollout := writeTranscriptJSONL(t,
			string(mustJSON(t, object{
				"type":    "session_meta",
				"payload": object{"id": parentUUID, "thread_source": "user"},
			})),
			`{"timestamp":"2026-12-07T09:00:00Z","type":"event_msg","payload":{"type":"user_message","message":"DO NOT READ PARENT"}}`,
		)
		nullPayload := scopedPayload(t, workspace, parentUUID, object{
			"agent_id":               childUUID,
			"agent_type":             "verifier",
			"agent_transcript_path":  nil,
			"transcript_path":        parentRollout,
			"last_assistant_message": "All assertions verified.",
		})
		got1 := capturedHook(t, HostCodex, SubagentStop, nullPayload, cfg, requests)
		got2 := capturedHook(t, HostCodex, SubagentStop, nullPayload, cfg, requests)
		content := got1["content"].(object)
		reject(t,
			got1["session_id"] != childUUID ||
				got1["parent_session_id"] != parentUUID ||
				got1["subagent_role"] != "verifier" ||
				content["question"] != "[Codex Subagent · verifier]" ||
				content["answer"] != "All assertions verified." ||
				stringField(got1, "message_id") == "" ||
				got1["message_id"] != got2["message_id"],
			"unexpected null-transcript SubagentStop fallback: %+v", got1)

		emptyAnswerPayload := scopedPayload(t, workspace, parentUUID, object{
			"agent_id":               childUUID,
			"agent_type":             "verifier",
			"agent_transcript_path":  nil,
			"last_assistant_message": "",
		})
		skippedHook(t, HostCodex, SubagentStop, emptyAnswerPayload, cfg, requests)
	})

	t.Run("SubagentStop with missing or self agent_id and non-subagent transcript skips without writing parent session", func(t *testing.T) {
		nonSubRollout := writeTranscriptJSONL(t,
			string(mustJSON(t, object{
				"type":    "session_meta",
				"payload": object{"id": parentUUID, "thread_source": "user"},
			})),
		)
		for _, tc := range []struct {
			name   string
			fields object
		}{
			{
				name: "missing agent_id with null transcript",
				fields: object{
					"agent_transcript_path":  nil,
					"last_assistant_message": "Should not leak to parent",
				},
			},
			{
				name: "self agent_id with non-subagent transcript",
				fields: object{
					"agent_id":               parentUUID,
					"agent_transcript_path":  nonSubRollout,
					"last_assistant_message": "Should not leak to parent",
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				payload := scopedPayload(t, workspace, parentUUID, tc.fields)
				skippedHook(t, HostCodex, SubagentStop, payload, cfg, requests)
			})
		}
	})
}

func TestForwardRetriesLoopbackConnRefusedOnly(t *testing.T) {
	key := privateKey(t)

	t.Run("retries ECONNREFUSED and preserves payload body", func(t *testing.T) {
		var attempts atomic.Int32
		var gotPayload object
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if attempts.Add(1) < 3 {
				return nil, syscall.ECONNREFUSED
			}
			defer r.Body.Close()
			if err := json.NewDecoder(r.Body).Decode(&gotPayload); err != nil {
				t.Errorf("decode retry body: %v", err)
			}
			w := httptest.NewRecorder()
			w.WriteHeader(http.StatusAccepted)
			return w.Result(), nil
		})}
		cfg := Config{GatewayURL: "http://127.0.0.1:1234", KeyFile: key, HTTPClient: client}
		err := forward(context.Background(), cfg, "/ingest", object{"message_id": "m-retry"}, nil)
		requireOK(t, err)
		if attempts.Load() != 3 {
			t.Fatalf("attempts = %d, want 3", attempts.Load())
		}
		if gotPayload["message_id"] != "m-retry" {
			t.Fatalf("retried body = %+v", gotPayload)
		}
	})

	t.Run("does not retry non-ECONNREFUSED transport errors", func(t *testing.T) {
		var attempts atomic.Int32
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			attempts.Add(1)
			return nil, syscall.ECONNRESET
		})}
		cfg := Config{GatewayURL: "http://127.0.0.1:1234", KeyFile: key, HTTPClient: client}
		err := forward(context.Background(), cfg, "/ingest", object{"message_id": "m-reset"}, nil)
		if !errors.Is(err, ErrTransport) {
			t.Fatalf("err = %v, want ErrTransport", err)
		}
		if attempts.Load() != 1 {
			t.Fatalf("attempts = %d, want 1", attempts.Load())
		}
	})

	t.Run("honors ctx cancellation during retry backoff", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var attempts atomic.Int32
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if attempts.Add(1) == 1 {
				cancel()
			}
			return nil, syscall.ECONNREFUSED
		})}
		cfg := Config{GatewayURL: "http://127.0.0.1:1234", KeyFile: key, HTTPClient: client}
		start := time.Now()
		err := forward(ctx, cfg, "/ingest", object{"message_id": "m-cancel"}, nil)
		if !errors.Is(err, ErrTransport) {
			t.Fatalf("err = %v, want ErrTransport", err)
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("canceled forward took %v, expected prompt return", elapsed)
		}
		if attempts.Load() != 1 {
			t.Fatalf("attempts = %d, want 1", attempts.Load())
		}
	})
}
