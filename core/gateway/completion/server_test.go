package completion

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/zwhu/memlane/kit/agents"
	"github.com/zwhu/memlane/kit/agents/bridge"
)

const testToken = "sample-bearer-token-must-be-long"
const testRequest = `{"model":"test","messages":[{"role":"user","content":"hi"}]}`

func newTestServer(t *testing.T, cfg Config) *Server {
	t.Helper()
	s, err := NewServer(cfg)
	requireTestOK(t, err)
	return s
}

func setupProfile(t *testing.T, script string) *ActiveProfile {
	t.Helper()
	home := t.TempDir()
	path := filepath.Join(home, "cli")
	for file, data := range map[string]string{path: script, filepath.Join(home, "auth.json"): "{}", filepath.Join(home, "config.toml"): `model = "test"`} {
		mode := os.FileMode(0o600)
		if file == path {
			mode = 0o700
		}
		requireTestOK(t, os.WriteFile(file, []byte(data), mode))
	}
	return &ActiveProfile{Mode: "agent_bridge", BridgeKind: "codex", Model: "test", Executable: path, AuthHome: home,
		Defaults: &agents.ModelDefaults{Model: "test", Provider: "openai", Source: "agent_config"}}
}

type gateFunc func(context.Context) (*ActiveProfile, error)

func (f gateFunc) ResolveActive(ctx context.Context) (*ActiveProfile, error) { return f(ctx) }

func request(s *Server, ctx context.Context, method, path, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	return w
}
func failCode(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	var body struct{ Error map[string]string }
	if w.Code != status || json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Error["code"] != code || body.Error["type"] != "completion_error" {
		t.Fatalf("response %d %s, want %d %s", w.Code, w.Body, status, code)
	}
	message := body.Error["message"]
	id := w.Header().Get("X-Memlane-Bridge-Request-Id")
	if id == "" && message != code || id != "" && (len(id) != 32 || strings.ReplaceAll(message, ".", "") != "memlane-bridge "+code+" ref:"+id) {
		t.Fatalf("error message %q does not match code %q and request ID %q", message, code, id)
	}
}

func TestDefaultCompletionLogsRejectedProtocolItem(t *testing.T) {
	t.Cleanup(bridge.CloseAllPools)
	profile := setupProfile(t, `#!/bin/sh
if [ "$1" = features ]; then printf 'plugins stable false\n'; exit 0; fi
IFS= read -r line || exit 3
printf '%s\n' '{"id":1,"result":{}}'
IFS= read -r line || exit 3
IFS= read -r line || exit 3
printf '%s\n' '{"id":2,"result":{"thread":{"id":"t"},"model":"test","modelProvider":"openai","runtimeWorkspaceRoots":[],"activePermissionProfile":{"id":"memlane_completion"}}}'
IFS= read -r line || exit 3
printf '%s\n' '{"id":3,"result":{"turn":{"id":"turn"}}}'
printf '%s\n' '{"method":"item/commandExecution/outputDelta","params":{"threadId":"t","turnId":"turn","delta":"private-output-marker"}}'
`)
	s := newTestServer(t, Config{Token: testToken, Gate: StaticProfileGate{profile}})
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	response := completeRequest(s, context.Background())
	failCode(t, response, 502, "codex_unexpected_tool_execution")
	id := response.Header().Get("X-Memlane-Bridge-Request-Id")
	if got := output.String(); id == "" || !strings.Contains(got, "request_id="+id+" ") || !strings.Contains(got, "event=codex_item_rejected code=codex_unexpected_tool_execution method=item/commandExecution/outputDelta item_type=none") || strings.Contains(got, "private-output-marker") {
		t.Fatalf("unexpected bridge logs: %s", got)
	}
}

func TestAuthAndProfileFailures(t *testing.T) {
	profile := exitProfile(t, 1)
	ok := func(context.Context, bridge.ExecOptions, *bridge.ParsedRequest) (string, error) { return "reply", nil }
	s := newTestServer(t, Config{Token: testToken, Gate: StaticProfileGate{profile}, Executor: ok})
	ctx := context.Background()
	complete := "/v1/chat/completions"
	for _, token := range []string{"", "wrong", testToken + " "} {
		failCode(t, request(s, ctx, "POST", complete, token, testRequest), 401, "unauthorized")
	}
	if w := request(s, ctx, "POST", complete, testToken, testRequest); w.Code != 200 || !strings.Contains(w.Body.String(), `"content":"reply"`) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	failCode(t, request(s, ctx, "POST", complete, testToken, strings.Replace(testRequest, `"test"`, `"other"`, 1)), 400, "codex_model_mismatch")
	var typedNil *StaticProfileGate
	inactive := *profile
	inactive.Mode = "provider"
	changed := *profile
	changed.ExpectedFingerprint = strings.Repeat("0", 64)
	mismatch := *profile
	mismatch.Model = "different"
	for _, item := range []struct {
		gate   ActiveProfileGate
		status int
		code   string
	}{
		{nil, 503, "bridge_inactive"}, {typedNil, 503, "bridge_inactive"}, {StaticProfileGate{&inactive}, 503, "bridge_inactive"},
		{StaticProfileGate{&changed}, 409, "generation_bridge_changed_revalidate"},
		{gateFunc(func(context.Context) (*ActiveProfile, error) { return &mismatch, nil }), 409, "bridge_profile_mismatch"},
	} {
		s := newTestServer(t, Config{Token: testToken, Gate: item.gate, Executor: ok})
		failCode(t, request(s, ctx, "GET", "/health", "", ""), item.status, item.code)
		failCode(t, request(s, ctx, "POST", complete, testToken, testRequest), item.status, item.code)
	}
}

func TestBoundsAndSafeErrors(t *testing.T) {
	profile := exitProfile(t, 1)
	ctx := context.Background()
	complete := "/v1/chat/completions"
	for _, testErr := range []error{errors.New("Bearer sk-private"), &bridge.BridgeError{Code: "provider_secret", Status: 400}} {
		s := newTestServer(t, Config{Token: testToken, Gate: StaticProfileGate{profile}, MaxBodyBytes: 128,
			Executor: func(context.Context, bridge.ExecOptions, *bridge.ParsedRequest) (string, error) { return "", testErr }})
		failCode(t, request(s, ctx, "POST", complete, testToken, testRequest), 502, "bridge_execution_failed")
		failCode(t, request(s, ctx, "POST", complete, testToken, strings.Repeat("x", 129)), 413, "request_body_too_large")
		failCode(t, request(s, ctx, "GET", complete, testToken, ""), 405, "method_not_allowed")
		failCode(t, request(s, ctx, "GET", "/missing", "", ""), 404, "not_found")
	}
	for _, cfg := range []Config{{Token: "short"}, {Token: testToken, MaxConcurrency: 3, MaxInflight: 2},
		{Token: testToken, MaxInflight: 33}, {Token: testToken, IdleTimeout: -time.Second}} {
		if _, err := NewServer(cfg); err == nil {
			t.Errorf("allowed invalid configuration")
		}
	}
}

func TestConcurrencyAndProfileRecheck(t *testing.T) {
	for _, scenario := range []string{"waiter-cancel", "profile-switch", "fingerprint-drift", "success"} {
		t.Run(scenario, func(t *testing.T) {
			profile := exitProfile(t, 1)
			var active atomic.Pointer[ActiveProfile]
			active.Store(profile)
			checked := make(chan struct{}, 8)
			gate := gateFunc(func(context.Context) (*ActiveProfile, error) {
				current := active.Load()
				checked <- struct{}{}
				return current, nil
			})
			entered := make(chan struct{}, 2)
			release := make(chan struct{})
			var calls atomic.Int32
			s := newTestServer(t, Config{Token: testToken, Gate: gate, MaxConcurrency: 1, MaxInflight: 2, Executor: func(ctx context.Context, opts bridge.ExecOptions, req *bridge.ParsedRequest) (string, error) {
				if calls.Add(1) == 1 {
					entered <- struct{}{}
					select {
					case <-release:
						return "", errors.New("internal secret")
					case <-ctx.Done():
						return "", ctx.Err()
					}
				}
				return "next", nil
			}})
			var first, second = make(chan *httptest.ResponseRecorder, 1), make(chan *httptest.ResponseRecorder, 1)
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			wait, cancelWait := context.WithCancel(ctx)
			defer cancelWait()
			go func() { first <- completeRequest(s, ctx) }()
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("executor did not start")
			}
			<-checked
			<-checked
			bodyRead := make(chan struct{}, 1)
			go func() {
				body := io.MultiReader(&readNotice{ready: bodyRead}, strings.NewReader(testRequest))
				req := httptest.NewRequestWithContext(wait, "POST", "/v1/chat/completions", body)
				req.Header.Set("Authorization", "Bearer "+testToken)
				recorder := httptest.NewRecorder()
				s.Handler().ServeHTTP(recorder, req)
				second <- recorder
			}()
			select {
			case <-bodyRead:
			case <-ctx.Done():
				t.Fatal("waiter did not finish its initial profile check")
			}
			failCode(t, completeRequest(s, ctx), 429, "bridge_busy")
			switch scenario {
			case "waiter-cancel":
				cancelWait()
				failCode(t, awaitCompletion(t, ctx, second), 429, "bridge_busy")
			case "profile-switch":
				newProfile := *profile
				newProfile.Mode = "provider"
				active.Store(&newProfile)
			case "fingerprint-drift":
				requireTestOK(t, os.Chtimes(profile.Executable, time.Unix(100, 0), time.Unix(100, 0)))
			}
			close(release)
			failCode(t, awaitCompletion(t, ctx, first), 502, "bridge_execution_failed")
			switch scenario {
			case "profile-switch":
				failCode(t, awaitCompletion(t, ctx, second), 503, "bridge_inactive")
				active.Store(profile)
			case "fingerprint-drift":
				failCode(t, awaitCompletion(t, ctx, second), 409, "generation_bridge_changed_revalidate")
			case "success":
				if w := awaitCompletion(t, ctx, second); w.Code != 200 {
					t.Fatalf("waiter: %d %s", w.Code, w.Body)
				}
			}
			if w := completeRequest(s, ctx); w.Code != 200 {
				t.Fatalf("slot leaked: %d %s", w.Code, w.Body)
			}
		})
	}
}

type readNotice struct{ ready chan<- struct{} }

func (notice *readNotice) Read([]byte) (int, error) {
	notice.ready <- struct{}{}
	return 0, io.EOF
}

type handlerTransport struct{ handler http.Handler }

func (h handlerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	recorder := httptest.NewRecorder()
	h.handler.ServeHTTP(recorder, req)
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	return recorder.Result(), nil
}

func TestHTTPCodexRetryAndCancel(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "ready")
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
	script := `#!/bin/sh
if [ "$1" = features ]; then printf 'plugins stable false\n'; exit 0; fi
IFS= read -r line || exit 3
printf '%s\n' '{"id":1,"result":{}}'
IFS= read -r line || exit 3
IFS= read -r line || exit 3
printf '%s\n' '{"id":2,"result":{"thread":{"id":"t"},"model":"test","modelProvider":"openai","runtimeWorkspaceRoots":[],"activePermissionProfile":{"id":"memlane_completion"}}}'
IFS= read -r turn || exit 3
printf '%s\n' '{"id":3,"result":{"turn":{"id":"turn"}}}'
printf '%s\n' '{"method":"turn/started","params":{"threadId":"t","turn":{"id":"turn"}}}'
case "$turn" in
  *cancel-me*)
    /bin/sleep 300 &
    grandson=$!
    trap 'wait "$grandson"; exit 0' TERM INT
    printf '%s' "$grandson" > ` + quote(ready) + `
    while IFS= read -r line; do :; done
    wait "$grandson"
    ;;
  *)
    printf '%s\n' '{"method":"item/completed","params":{"threadId":"t","turnId":"turn","item":{"type":"agentMessage","text":"{\"text\":\"partial\"}"}}}'
    printf '%s\n' '{"method":"error","params":{"threadId":"t","turnId":"turn","willRetry":true,"error":{"codexErrorInfo":"responseStreamDisconnected","message":"Bearer sk-local-secret"}}}'
    printf '%s\n' '{"method":"item/completed","params":{"threadId":"t","turnId":"turn","item":{"type":"agentMessage","text":"{\"text\":\"ok\"}"}}}'
    printf '%s\n' '{"method":"turn/completed","params":{"threadId":"t","turn":{"id":"turn","status":"completed","error":null}}}'
    ;;
esac
`
	profile := setupProfile(t, script)
	trace := make(chan bridge.TraceEvent, 1)
	s := newTestServer(t, Config{Token: testToken, Gate: StaticProfileGate{profile}, OnTrace: func(event bridge.TraceEvent) { trace <- event }})
	for _, address := range []string{"localhost:0", "0.0.0.0:0", "[::1]:0"} {
		if _, err := s.StartLoopback(address); err == nil {
			t.Errorf("accepted %s", address)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	client := &http.Client{}
	base := "http://127.0.0.1"
	addr, err := s.StartLoopback("127.0.0.1:0")
	switch {
	case errors.Is(err, syscall.EPERM), errors.Is(err, syscall.EACCES):
		t.Logf("loopback bind unavailable, using in-process HTTP transport: %v", err)
		client.Transport = handlerTransport{s.Handler()}
	case err != nil:
		t.Fatal(err)
	default:
		defer func() {
			if err := s.Shutdown(ctx); err != nil {
				t.Error(err)
			}
		}()
		client.Transport = &http.Transport{Proxy: nil}
		base = "http://" + addr
	}
	defer client.CloseIdleConnections()
	health, err := client.Get(base + "/health")
	requireTestOK(t, err)
	health.Body.Close()
	if health.StatusCode != 200 {
		t.Fatalf("health: %s", health.Status)
	}
	send := func(ctx context.Context, body string) (*http.Response, error) {
		r, err := http.NewRequestWithContext(ctx, "POST", base+"/v1/chat/completions", strings.NewReader(body))
		if err != nil {
			return nil, err
		}
		r.Header.Set("Authorization", "Bearer "+testToken)
		return client.Do(r)
	}
	response, err := send(ctx, testRequest)
	requireTestOK(t, err)
	data, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil || response.StatusCode != 200 || !strings.Contains(string(data), `"content":"ok"`) || strings.Contains(string(data), "partial") {
		t.Fatalf("completion: %d %s %v", response.StatusCode, data, err)
	}
	select {
	case event := <-trace:
		if !event.WillRetry || event.Code != "codex_stream_disconnected" || event.RequestID == "" {
			t.Fatalf("trace %+v", event)
		}
	case <-ctx.Done():
		t.Fatal("missing retry trace")
	}
	cancelCtx, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() {
		resp, err := send(cancelCtx, strings.Replace(testRequest, `"hi"`, `"cancel-me"`, 1))
		if resp != nil {
			resp.Body.Close()
		}
		done <- err
	}()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	var pid int
	for pid <= 1 {
		select {
		case <-ctx.Done():
			t.Fatal("subprocess did not enter the turn")
		case <-tick.C:
			if raw, err := os.ReadFile(ready); err == nil {
				pid, _ = strconv.Atoi(string(raw))
			}
		}
	}
	stop()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("client did not cancel")
	}
	for s.exec.admitted.Load() != 0 {
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatal("server retained the execution slot")
		}
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("grandchild %d still exists: %v", pid, err)
	}
}

func TestDefaultConcurrencyAlignedToFour(t *testing.T) {
	if DefaultBridgeMaxConcurrency != 4 {
		t.Fatalf("DefaultBridgeMaxConcurrency = %d, want 4", DefaultBridgeMaxConcurrency)
	}
	profile := exitProfile(t, 0)
	entered := make(chan struct{}, 4)
	release := make(chan struct{})
	var inflight, peak atomic.Int32
	s := newTestServer(t, Config{
		Token: testToken,
		Gate:  StaticProfileGate{profile},
		Executor: func(ctx context.Context, _ bridge.ExecOptions, _ *bridge.ParsedRequest) (string, error) {
			cur := inflight.Add(1)
			recordTestPeak(&peak, cur)
			if cur <= 4 {
				entered <- struct{}{}
			}
			select {
			case <-release:
			case <-ctx.Done():
				inflight.Add(-1)
				return "", ctx.Err()
			}
			inflight.Add(-1)
			return "ok", nil
		},
	})
	if s.exec.effectiveLimitFor(nil) != 4 {
		t.Fatalf("default effective limit = %d, want 4", s.exec.effectiveLimitFor(nil))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	results := make(chan *httptest.ResponseRecorder, 5)
	for range 5 {
		go func() { results <- completeRequest(s, ctx) }()
	}
	for range 4 {
		select {
		case <-entered:
		case <-ctx.Done():
			close(release)
			t.Fatalf("expected 4 concurrent executions, peak=%d", peak.Load())
		}
	}
	time.Sleep(30 * time.Millisecond)
	if peak.Load() != 4 {
		close(release)
		t.Fatalf("peak concurrency = %d, want 4", peak.Load())
	}
	close(release)
	for range 5 {
		if w := awaitCompletion(t, ctx, results); w.Code != 200 {
			t.Fatalf("unexpected completion response: %d %s", w.Code, w.Body)
		}
	}
}

func TestDynamicConcurrencyFollowsActiveProfile(t *testing.T) {
	base := exitProfile(t, 0)
	var current atomic.Pointer[ActiveProfile]
	current.Store(base)
	gate := gateFunc(func(context.Context) (*ActiveProfile, error) { return current.Load(), nil })

	var inflight, peak atomic.Int32
	entered := make(chan struct{}, 16)
	var releaseMu sync.Mutex
	release := make(chan struct{})
	s := newTestServer(t, Config{
		Token: testToken,
		Gate:  gate,
		Executor: func(ctx context.Context, _ bridge.ExecOptions, _ *bridge.ParsedRequest) (string, error) {
			recordTestPeak(&peak, inflight.Add(1))
			entered <- struct{}{}
			releaseMu.Lock()
			ch := release
			releaseMu.Unlock()
			select {
			case <-ch:
			case <-ctx.Done():
				inflight.Add(-1)
				return "", ctx.Err()
			}
			inflight.Add(-1)
			return "ok", nil
		},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	assertConcurrency := func(want int) {
		t.Helper()
		hw := request(s, ctx, "GET", "/health", "", "")
		if hw.Code != 200 {
			t.Fatalf("health = %d %s", hw.Code, hw.Body)
		}
		var h map[string]any
		if err := json.Unmarshal(hw.Body.Bytes(), &h); err != nil || int(h["max_concurrency"].(float64)) != want {
			t.Fatalf("health max_concurrency = %v, want %d", h["max_concurrency"], want)
		}
		peak.Store(0)
		releaseMu.Lock()
		release = make(chan struct{})
		releaseMu.Unlock()
		total := want + 1
		res := make(chan *httptest.ResponseRecorder, total)
		for range total {
			go func() { res <- completeRequest(s, ctx) }()
		}
		for range want {
			select {
			case <-entered:
			case <-ctx.Done():
				close(release)
				t.Fatalf("timed out waiting for %d concurrent executions (peak=%d)", want, peak.Load())
			}
		}
		time.Sleep(30 * time.Millisecond)
		if got := peak.Load(); got != int32(want) {
			close(release)
			t.Fatalf("peak concurrency = %d, want %d", got, want)
		}
		close(release)
		for range total {
			if w := awaitCompletion(t, ctx, res); w.Code != 200 {
				t.Fatalf("completion failed: %d %s", w.Code, w.Body)
			}
		}
		for len(entered) > 0 {
			<-entered
		}
	}

	// Default 4 -> profile override 6 -> back to default 4.
	assertConcurrency(4)
	p6 := *base
	p6.MaxConcurrency = 6
	current.Store(&p6)
	assertConcurrency(6)
	current.Store(base)
	assertConcurrency(4)
}

type blockingReader struct {
	data    string
	offset  int
	started chan struct{}
	once    sync.Once
	release <-chan struct{}
}

func (b *blockingReader) Read(p []byte) (int, error) {
	b.once.Do(func() { close(b.started) })
	<-b.release
	if b.offset >= len(b.data) {
		return 0, io.EOF
	}
	n := copy(p, b.data[b.offset:])
	b.offset += n
	return n, nil
}

func TestDynamicConcurrencyStaleRequestCannotOverwriteShrunkLimit(t *testing.T) {
	base := exitProfile(t, 0)
	p6 := *base
	p6.MaxConcurrency = 6
	var current atomic.Pointer[ActiveProfile]
	current.Store(&p6)

	var blockResolveA atomic.Bool
	resolveAEntered := make(chan struct{})
	resolveARelease := make(chan struct{})
	var resolveAOnce sync.Once
	gate := gateFunc(func(ctx context.Context) (*ActiveProfile, error) {
		prof := current.Load()
		if blockResolveA.Load() {
			first := false
			resolveAOnce.Do(func() {
				first = true
				close(resolveAEntered)
			})
			if first {
				select {
				case <-resolveARelease:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
		}
		return prof, nil
	})

	var inflight, peak atomic.Int32
	entered := make(chan struct{}, 16)
	releaseExec := make(chan struct{})
	s := newTestServer(t, Config{
		Token: testToken,
		Gate:  gate,
		Executor: func(ctx context.Context, _ bridge.ExecOptions, _ *bridge.ParsedRequest) (string, error) {
			recordTestPeak(&peak, inflight.Add(1))
			entered <- struct{}{}
			select {
			case <-releaseExec:
			case <-ctx.Done():
				inflight.Add(-1)
				return "", ctx.Err()
			}
			inflight.Add(-1)
			return "ok", nil
		},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Part 1: Request A resolves limit=6 at :328 and pauses while reading body before acquireSlot.
	bodyStarted := make(chan struct{})
	bodyRelease := make(chan struct{})
	resA := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", &blockingReader{
			data: testRequest, started: bodyStarted, release: bodyRelease,
		}).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+testToken)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		resA <- w
	}()
	select {
	case <-bodyStarted:
	case <-ctx.Done():
		t.Fatal("timed out waiting for stale request A to resolve limit=6")
	}
	if got := s.exec.currentLimit(); got != 6 {
		t.Fatalf("limit after A resolve = %d, want 6", got)
	}

	// Switch active profile to limit=4 and saturate all 4 slots + 1 queued waiter.
	current.Store(base)
	resB := make(chan *httptest.ResponseRecorder, 5)
	for range 5 {
		go func() { resB <- completeRequest(s, ctx) }()
	}
	for range 4 {
		select {
		case <-entered:
		case <-ctx.Done():
			close(bodyRelease)
			close(releaseExec)
			t.Fatalf("timed out waiting for 4 active executions (peak=%d)", peak.Load())
		}
	}
	if got := s.exec.currentLimit(); got != 4 {
		close(bodyRelease)
		close(releaseExec)
		t.Fatalf("limit after shrink = %d, want 4", got)
	}

	// Resume stale Request A; it MUST NOT overwrite effectiveLimit back to 6 or allow >4 executions!
	close(bodyRelease)
	time.Sleep(50 * time.Millisecond)
	if got := s.exec.currentLimit(); got != 4 {
		close(releaseExec)
		t.Fatalf("stale request A overwrote shrunk limit: got %d, want 4", got)
	}
	if got := peak.Load(); got > 4 {
		close(releaseExec)
		t.Fatalf("concurrency exceeded shrunk limit 4: peak=%d", got)
	}
	close(releaseExec)
	if w := awaitCompletion(t, ctx, resA); w.Code != 200 {
		t.Fatalf("request A failed: %d %s", w.Code, w.Body)
	}
	for range 5 {
		if w := awaitCompletion(t, ctx, resB); w.Code != 200 {
			t.Fatalf("request B failed: %d %s", w.Code, w.Body)
		}
	}
	if got := peak.Load(); got > 4 {
		t.Fatalf("peak concurrency across shrink = %d, want <= 4", got)
	}

	// Part 2: Stale request paused INSIDE Gate.ResolveActive after reading limit=6 must also
	// not overwrite effectiveLimit=4 once a newer request has synced limit=4.
	current.Store(&p6)
	blockResolveA.Store(true)
	resStaleResolve := make(chan *httptest.ResponseRecorder, 1)
	go func() { resStaleResolve <- request(s, ctx, "GET", "/health", "", "") }()
	select {
	case <-resolveAEntered:
	case <-ctx.Done():
		t.Fatal("timed out waiting for stale ResolveActive to enter")
	}
	current.Store(base)
	blockResolveA.Store(false)
	hw := request(s, ctx, "GET", "/health", "", "")
	if hw.Code != 200 || s.exec.currentLimit() != 4 {
		close(resolveARelease)
		t.Fatalf("newer health failed or limit != 4: code=%d limit=%d", hw.Code, s.exec.currentLimit())
	}
	close(resolveARelease)
	if w := awaitCompletion(t, ctx, resStaleResolve); w.Code != 200 {
		t.Fatalf("stale health failed: %d %s", w.Code, w.Body)
	}
	if got := s.exec.currentLimit(); got != 4 {
		t.Fatalf("stale in-flight ResolveActive overwrote shrunk limit: got %d, want 4", got)
	}
}

func TestHTTPFailureEmitsAllowlistedOutputSchemaHeaders(t *testing.T) {
	profile := exitProfile(t, 0)
	cases := []struct {
		name         string
		execErr      error
		wantLoc      string
		wantReason   string
		wantExpected string
		wantPhase    string
	}{
		{
			name:         "type_mismatch_all_three_headers",
			execErr:      bridge.NewBridgeErrorWithSchemaDetail("pi_schema_failed", 502, bridge.DispatchPhaseTerminal, nil, "lessons[0].search_terms", bridge.SchemaReasonTypeMismatch, "array"),
			wantLoc:      "lessons[0].search_terms",
			wantReason:   bridge.SchemaReasonTypeMismatch,
			wantExpected: "array",
			wantPhase:    string(bridge.DispatchPhaseTerminal),
		},
		{
			name:         "enum_schema_mismatch_with_string_expected",
			execErr:      bridge.NewBridgeErrorWithSchemaDetail("codex_schema_failed", 502, bridge.DispatchPhaseTerminal, nil, "lessons[0].lesson_type", bridge.SchemaReasonSchemaMismatch, "string"),
			wantLoc:      "lessons[0].lesson_type",
			wantReason:   bridge.SchemaReasonSchemaMismatch,
			wantExpected: "string",
			wantPhase:    string(bridge.DispatchPhaseTerminal),
		},
		{
			name:       "invalid_json_reason_only",
			execErr:    bridge.NewBridgeErrorWithSchemaDetail("pi_schema_failed", 502, bridge.DispatchPhaseTerminal, nil, "", bridge.SchemaReasonInvalidJSON, ""),
			wantReason: bridge.SchemaReasonInvalidJSON,
			wantPhase:  string(bridge.DispatchPhaseTerminal),
		},
		{
			name: "dirty_struct_literal_headers_omitted",
			execErr: &bridge.BridgeError{
				Code:           "pi_schema_failed",
				Status:         502,
				Phase:          "private phase",
				SchemaLocation: "secret\nundeclared_key",
				SchemaReason:   "raw secret model output",
				SchemaExpected: "secret expected type",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestServer(t, Config{
				Token: testToken,
				Gate:  StaticProfileGate{profile},
				Executor: func(context.Context, bridge.ExecOptions, *bridge.ParsedRequest) (string, error) {
					return "", tc.execErr
				},
			})
			w := completeRequest(s, t.Context())
			var be *bridge.BridgeError
			if !errors.As(tc.execErr, &be) {
				t.Fatalf("test error must be BridgeError: %v", tc.execErr)
			}
			failCode(t, w, be.Status, be.Code)
			if got := w.Header().Get("X-Memlane-Output-Schema-Location"); got != tc.wantLoc {
				t.Fatalf("X-Memlane-Output-Schema-Location = %q, want %q", got, tc.wantLoc)
			}
			if got := w.Header().Get("X-Memlane-Output-Schema-Reason"); got != tc.wantReason {
				t.Fatalf("X-Memlane-Output-Schema-Reason = %q, want %q", got, tc.wantReason)
			}
			if got := w.Header().Get("X-Memlane-Output-Schema-Expected"); got != tc.wantExpected {
				t.Fatalf("X-Memlane-Output-Schema-Expected = %q, want %q", got, tc.wantExpected)
			}
			if got := w.Header().Get("X-Memlane-Bridge-Phase"); got != tc.wantPhase {
				t.Fatalf("X-Memlane-Bridge-Phase = %q, want %q", got, tc.wantPhase)
			}
			if strings.Contains(w.Body.String(), "secret") || strings.Contains(w.Body.String(), "private") {
				t.Fatalf("leaked secret in response body: %s", w.Body.String())
			}
		})
	}
}
