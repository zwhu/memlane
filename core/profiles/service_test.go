package profiles

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/kit/agents"
)

type runnerFunc func(context.Context, RunRequest, func(Progress)) (string, error)

func (f runnerFunc) Run(ctx context.Context, r RunRequest, report func(Progress)) (string, error) {
	return f(ctx, r, report)
}

type profileEngine struct {
	engine.MemoryEngine
	mu       sync.Mutex
	items    map[string]engine.Item
	onIngest func(context.Context, engine.IngestRequest) (engine.IngestResult, error)
}

func (e *profileEngine) Ingest(ctx context.Context, req engine.IngestRequest) (engine.IngestResult, error) {
	if e.onIngest != nil {
		return e.onIngest(ctx, req)
	}
	return e.ingest(req)
}

func (e *profileEngine) ingest(req engine.IngestRequest) (engine.IngestResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	body := req.Content.(string)
	id := req.IdempotencyKey
	digest := fmt.Sprintf("%x", md5.Sum([]byte(body)))
	e.items[id] = engine.Item{ID: id, DatasetID: req.Scope.DatasetID, Content: body, ContentHash: digest}
	return engine.IngestResult{OK: true, DocumentID: id, ContentHash: digest}, nil
}

func (e *profileEngine) GetItem(_ context.Context, scope engine.Scope, id string) (engine.Item, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	item, ok := e.items[id]
	if !ok || scope.DatasetID != item.DatasetID {
		return engine.Item{}, engine.ErrNotFound
	}
	return item, nil
}

func (e *profileEngine) DeleteItem(_ context.Context, scope engine.Scope, id string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.items[id].DatasetID != scope.DatasetID {
		return engine.ErrNotFound
	}
	delete(e.items, id)
	return nil
}

func (e *profileEngine) setHash(id, hash string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	item := e.items[id]
	item.ContentHash = hash
	e.items[id] = item
}

func profileFixture(t *testing.T) (*domain.Store, *profileEngine) {
	t.Helper()
	store, err := domain.OpenStore(filepath.Join(t.TempDir(), "domain.sqlite"))
	noError(t, err)
	t.Cleanup(func() { store.Close() })
	return store, &profileEngine{items: make(map[string]engine.Item)}
}

func serviceFixture(t *testing.T, store *domain.Store, eng *profileEngine, cfg Config) *Service {
	t.Helper()
	cfg.Store, cfg.Engine = store, eng
	service, err := NewService(cfg)
	noError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := service.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	return service
}

func noError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func failIf(t *testing.T, failed bool, format string, args ...any) {
	t.Helper()
	if failed {
		t.Fatalf(format, args...)
	}
}

func waitFor[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case result := <-ch:
		return result
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for test signal")
		return *new(T)
	}
}

func waitStatus(t *testing.T, store *domain.Store, id, status string) domain.UserProfile {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		row, err := store.GetUserProfile(context.Background(), id)
		if err == nil && row.Status == status {
			return row
		}
		if time.Now().After(deadline) {
			t.Fatalf("profile %s expected %s, got %+v (%v)", id, status, row, err)
		}
		time.Sleep(time.Millisecond)
	}
}

func profileRequests(t *testing.T, s *Service) func(string, string, string, int) *httptest.ResponseRecorder {
	t.Helper()
	h := s.Handler()
	return func(method, path, input string, status int) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(input)))
		failIf(t, rec.Code != status, "%s %s: HTTP %d, want %d: %s", method, path, rec.Code, status, rec.Body)
		return rec
	}
}

func wantSource(t *testing.T, started <-chan string, want string) {
	t.Helper()
	got := waitFor(t, started)
	failIf(t, got != want, "started source %q, want %q", got, want)
}

func TestExportProgressAndNonCancellableSaving(t *testing.T) {
	store, eng := profileFixture(t)
	step := make(chan string)
	started := make(chan bool, 1)
	returned := make(chan struct{})
	saving := make(chan context.Context, 1)
	release := make(chan struct{})
	defer close(returned)
	eng.onIngest = func(ctx context.Context, req engine.IngestRequest) (engine.IngestResult, error) {
		saving <- ctx
		select {
		case <-release:
			return eng.ingest(req)
		case <-returned:
			return engine.IngestResult{}, errors.New("test ended")
		}
	}
	runner := runnerFunc(func(ctx context.Context, req RunRequest, report func(Progress)) (string, error) {
		_, hasDeadline := ctx.Deadline()
		started <- hasDeadline || req.Prompt != "custom" || req.IdleThreshold != time.Millisecond
		for {
			select {
			case state := <-step:
				if state == "return" {
					return " # exported\n\n", nil
				}
				report(Progress{State: state, LastActivityAt: 42, ElapsedSeconds: 7, IdleSeconds: 2})
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
	})
	s := serviceFixture(t, store, eng, Config{Runner: runner, Prompt: "custom", IdleThreshold: time.Millisecond})
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	id, replay, err := s.Import(ctx, "codex", "export")
	failIf(t, id != "export" || replay || err != nil || waitFor(t, started), "start = %q %t %v, or runner received an invalid request", id, replay, err)
	waitStatus(t, store, "codex", "queued")
	for _, state := range []string{"activity", "waiting", "exited"} {
		step <- state
		row := waitStatus(t, store, "codex", state)
		var p Progress
		wantProcess := map[string]string{"activity": "running", "waiting": "running", "exited": "exited"}[state]
		failIf(t, json.Unmarshal([]byte(row.ProgressJSON), &p) != nil || p.ProcessState != wantProcess || p.LastActivityAt != 42 || p.ElapsedSeconds != 7 || p.IdleSeconds != 2, "progress for %s: %+v", state, p)
	}
	step <- "return"
	saveCtx := waitFor(t, saving)
	waitStatus(t, store, "codex", "saving")
	err = s.Cancel(t.Context(), "codex", id)
	failIf(t, !errors.Is(err, ErrCancelUnavailable), "Cancel while saving: %v", err)
	request := profileRequests(t, s)
	request("POST", "/api/profiles/codex/cancel", "", 409)
	request("DELETE", "/api/profiles/codex", "", 409)
	cancel()
	closeCtx, stopClosing := context.WithCancel(context.Background())
	stopClosing()
	err = s.Close(closeCtx)
	failIf(t, !errors.Is(err, context.Canceled), "Close did not wait for saving: %v", err)
	failIf(t, saveCtx.Err() != nil || saveCtx.Done() != nil, "saving context was cancellable")
	close(release)
	noError(t, s.Close(t.Context()))
	row := waitStatus(t, store, "codex", "saved")
	attempt, err := store.GetUserProfileAttempt(t.Context(), id)
	failIf(t, err != nil || attempt.Status != "saved" || attempt.Document != row.Document || attempt.ContentHash != row.ContentHash, "attempt: %+v, %v", attempt, err)
	_, body, err := s.Get(t.Context(), "codex")
	failIf(t, err != nil || body != " # exported\n\n", "read body %q, %v", body, err)
}

func TestCancelBeforeSavingAndWhileQueuedForSlot(t *testing.T) {
	store, eng := profileFixture(t)
	started := make(chan string, 2)
	s := serviceFixture(t, store, eng, Config{Runner: runnerFunc(func(ctx context.Context, req RunRequest, report func(Progress)) (string, error) {
		report(Progress{State: "activity"})
		started <- req.Source
		<-ctx.Done()
		return "must not be saved", nil
	})})
	ctx := t.Context()
	noError(t, s.Manual(ctx, "codex", "previous", "# previous"))
	request := profileRequests(t, s)
	request("POST", "/api/profiles/codex/import", `{"operation_id":"run"}`, 202)
	wantSource(t, started, "codex")
	request("POST", "/api/profiles/codex/import", `{"operation_id":"run"}`, 200)
	request("POST", "/api/profiles/codex/import", "{}", 409)
	request("POST", "/pi/import", "", 202)
	waitStatus(t, store, "pi", "queued")
	request("POST", "/pi/cancel", "", 200)
	waitStatus(t, store, "pi", "cancelled")
	request("POST", "/codex/cancel", `{"operation_id":"other"}`, 409)
	request("POST", "/codex/cancel", `{"operation_id":"run"}`, 200)
	row := waitStatus(t, store, "codex", "cancelled")
	failIf(t, row.Document.DataID != "previous" || row.Previous != row.Document || len(started) > 0, "previous or serialization lost: %+v", row)
	attempt, err := store.GetUserProfileAttempt(ctx, "run")
	failIf(t, err != nil || attempt.ErrorCode != "profile_cancelled" || attempt.Document != row.Document, "cancel attempt %+v (%v)", attempt, err)
}

func TestManualSaveVerificationAndHTTP(t *testing.T) {
	store, eng := profileFixture(t)
	const body = " \n# 中文\r\n\n"
	eng.onIngest = func(_ context.Context, req engine.IngestRequest) (engine.IngestResult, error) {
		if req.Scope != (engine.Scope{DatasetID: "protected-id"}) || req.Kind != engine.IngestKindDocument {
			t.Errorf("bad profile scope: %+v", req)
		}
		switch req.IdempotencyKey {
		case "bad-receipt":
			return engine.IngestResult{OK: true, DocumentID: "original", ContentHash: "invalid"}, nil
		case "dedup":
			eng.setHash("original", "")
			return engine.IngestResult{OK: true, DocumentID: "original", Deduplicated: true}, nil
		case "bad-item":
			doc, err := eng.ingest(req)
			eng.setHash(doc.DocumentID, "invalid")
			return doc, err
		case "missing-item":
			marked := req.Content.(string)
			return engine.IngestResult{OK: true, DocumentID: "missing", ContentHash: fmt.Sprintf("%x", sha256.Sum256([]byte(marked)))}, nil
		default:
			want := markerPrefix + `{"source":"manual:chatgpt","operation":"original"}` + markerEnd + body
			if req.Content != want || req.SourceMeta.ExternalMetadata["profile_operation"] != "original" ||
				req.SourceMeta.ExternalMetadata["memlane_kind"] != "user_profile" {
				t.Errorf("ingested %+v, want %q", req, want)
			}
			return eng.ingest(req)
		}
	}
	s := serviceFixture(t, store, eng, Config{DatasetResolver: func(context.Context) (string, error) { return "protected-id", nil }})
	request := profileRequests(t, s)
	list := request("GET", "/api/profiles", "", 200)
	var payload struct {
		Profiles []profileView
		Prompt   string
	}
	prompt, err := os.ReadFile("prompts/user-profile-export.md")
	failIf(t, err != nil || json.Unmarshal(list.Body.Bytes(), &payload) != nil || payload.Prompt != strings.TrimSpace(string(prompt)) || len(payload.Profiles) != len(sources), "invalid profiles directory: %s", list.Body)
	request("GET", "/api/profiles/unknown", "", 404)
	request("GET", "/api/profiles/chatgpt", "", 404)
	request("POST", "/api/profiles/cursor/import", "", 409)
	request("POST", "/api/profiles/chatgpt/manual", `{"body":" "}`, 400)
	badUTF8 := `{"body":"` + string([]byte{0xff}) + `"}`
	request("POST", "/chatgpt/manual", badUTF8, 400)
	request("POST", "/chatgpt/manual", `{"body":"`+strings.Repeat("a", MaxDocumentBytes+1)+`"}`, 400)

	input, _ := json.Marshal(map[string]string{"content": body, "operation_id": "original"})
	request("POST", "/api/profiles/chatgpt/manual", string(input), 200)
	for _, id := range []string{"bad-receipt", "dedup", "bad-item", "missing-item"} {
		err := s.Manual(t.Context(), "chatgpt", id, "changed")
		failIf(t, !errors.Is(err, ErrSaveUnconfirmed), "save %s returned %v", id, err)
		a, err := store.GetUserProfileAttempt(t.Context(), id)
		failIf(t, err != nil || a.ErrorCode != "profile_save_unconfirmed" || a.Document.DataID != "original" || a.Previous != a.Document || a.ContentHash == "", "failure attempt %+v (%v)", a, err)
	}
	rec := request("GET", "/manual:chatgpt", "", 200)
	var profile profileView
	failIf(t, json.Unmarshal(rec.Body.Bytes(), &profile) != nil || profile.Body != body || profile.Document.DataID != "original", "read after failure: %s", rec.Body)
	request("DELETE", "/api/profiles/chatgpt", "", 200)
	request("GET", "/chatgpt", "", 404)
	_, err = eng.GetItem(t.Context(), engine.Scope{DatasetID: "protected-id"}, "original")
	failIf(t, !errors.Is(err, engine.ErrNotFound), "unexpected error: %v", err)
}

func TestRestartAndSanitizedFailureTelemetry(t *testing.T) {
	store, eng := profileFixture(t)
	ctx := t.Context()
	states := []string{"queued", "waiting", "activity", "exited", "saving"}
	for i, status := range states {
		id := sources[i].id
		row := domain.UserProfile{InstanceID: id, Kind: id, OperationID: status, Status: status,
			Document: domain.DocumentRef{DatasetID: "protected-id", DataID: "prior"}}
		noError(t, store.UpsertUserProfile(ctx, row))
	}
	runs := make(chan string, 8)
	stderr := "\x1b[31mERROR authentication failed at https://private.example/path with Bearer bear-token api_key='api value' sk-sensitive user@example.com, /Users/Hidden Name/config\x1b[0m"
	s := serviceFixture(t, store, eng, Config{Runner: runnerFunc(func(_ context.Context, req RunRequest, _ func(Progress)) (string, error) {
		runs <- req.Source
		code := 7
		return "", agentFailure(&code, []byte(stderr))
	})})
	for i, status := range states {
		row := waitStatus(t, store, sources[i].id, "unknown")
		a, err := store.GetUserProfileAttempt(ctx, status)
		failIf(t, err != nil || a.ErrorCode != "profile_interrupted" || a.Document != row.Document || row.Document.DataID != "prior", "recovery %+v %+v (%v)", row, a, err)
	}
	failIf(t, len(runs) != 0, "runner started without an explicit import")
	request := profileRequests(t, s)
	request("POST", "/api/profiles/claude/import", `{"operation_id":"failed-run"}`, 202)
	wantSource(t, runs, "claude_code")
	row := waitStatus(t, store, "claude_code", "failed")
	a, err := store.GetUserProfileAttempt(ctx, "failed-run")
	failIf(t, err != nil || a.ExitCode == nil || *a.ExitCode != 7 || a.FailureReason != "authentication_required" || a.ErrorCode != "profile_agent_failed", "attempt %+v (%v)", a, err)
	for _, secret := range []string{"private.example", "bear-token", "api value", "sk-sensitive", "user@example.com", "/Users", "Hidden Name", "\x1b"} {
		failIf(t, strings.Contains(row.ExtraJSON, secret) || strings.Contains(SanitizeFailureDetail(stderr), secret), "leaked %q: %s", secret, row.ExtraJSON)
	}
}

func TestManualSaveSurvivesCallerCancellation(t *testing.T) {
	store, eng := profileFixture(t)
	started := make(chan struct{})
	release := make(chan struct{})
	eng.onIngest = func(ctx context.Context, req engine.IngestRequest) (engine.IngestResult, error) {
		close(started)
		<-release
		if err := ctx.Err(); err != nil {
			return engine.IngestResult{}, err
		}
		return eng.ingest(req)
	}
	s := serviceFixture(t, store, eng, Config{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Manual(ctx, "pi", "manual", " #-pasted ") }()
	waitFor(t, started)
	cancel()
	close(release)
	noError(t, waitFor(t, done))
	waitStatus(t, store, "pi", "saved")
}

func TestProcessOutputAndPostExitPipeGuard(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	run := func(script string, grace time.Duration) ([]byte, []byte, []string, error) {
		var states []string
		out, stderr, err := runProcess(ctx, shell(script), time.Millisecond, grace, func(p Progress) {
			states = append(states, p.State)
		})
		return out, stderr, states, err
	}
	out, stderr, states, err := run("printf hello; printf 'error detail' >&2", time.Second)
	failIf(t, err != nil || string(out) != "hello" || string(stderr) != "error detail" || states[len(states)-1] != "exited",
		"out=%q stderr=%q progress=%v err=%v", out, stderr, states, err)

	out, stderr, states, err = run("sleep 30 & exit 0", 30*time.Millisecond)
	failIf(t, !errors.Is(err, ErrOutputPipeOpen) || out != nil || stderr != nil || !slices.Contains(states, "exited"),
		"pipe guard: %+v, %v", states, err)
}

func TestProcessCancellationAndIsolatedEnvironment(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := shell("printf active; sleep 30 & wait")
	_, _, err := runProcess(ctx, cmd, 2*time.Millisecond, time.Second, func(p Progress) {
		if p.State == "activity" {
			cancel()
		}
	})
	failIf(t, !errors.Is(err, context.Canceled), "runProcess: %v", err)

	env := isolatedEnv(strings.Fields("PATH=/bin HOME=/tmp COGNEE_TOKEN=1 MEMLANE_PROJECT_NAME=1 LLM_MODEL=1 OPENAI_API_KEY=1 ANTHROPIC_API_KEY=1 GEMINI_API_KEY=1 OLLAMA_HOST=1 FALLBACK_PROVIDER=1 MEMLANE_PROCESSING_SESSION=0 openai_api_key=1 cognee_token=1"))
	failIf(t, len(env) != 3 || env["MEMLANE_PROCESSING_SESSION"] != "1" || env["PATH"] != "/bin" || env["HOME"] != "/tmp", "unexpected environment: %v", env)
}

func shell(script string) *exec.Cmd { return exec.Command("/bin/sh", "-c", script) }

func TestDirectoryFiltersToDetectedHostsAndPreservesSavedProfiles(t *testing.T) {
	store, eng := profileFixture(t)
	home := t.TempDir()
	appsDir := t.TempDir()
	binDir := t.TempDir()

	writeExec := func(path string) {
		t.Helper()
		noError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		noError(t, os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o700))
	}
	writePlist := func(appName string) {
		t.Helper()
		plist := filepath.Join(appsDir, appName, "Contents", "Info.plist")
		noError(t, os.MkdirAll(filepath.Dir(plist), 0o700))
		noError(t, os.WriteFile(plist, []byte("<plist></plist>"), 0o600))
	}

	// Detected on machine: codex (CLI), claude_code (app only, no CLI), trae_ide (app only).
	codexBin := filepath.Join(binDir, "codex")
	writeExec(codexBin)
	writePlist("Claude.app")
	writePlist("Trae CN.app")

	discovery := agents.DiscoveryOptions{
		Home:    home,
		AppDirs: []string{appsDir},
		Environ: func(string) string { return "" },
		LookPath: func(name string) (string, error) {
			if name == "codex" {
				return codexBin, nil
			}
			return "", exec.ErrNotFound
		},
	}

	s := serviceFixture(t, store, eng, Config{
		Discovery:           discovery,
		FilterDetectedHosts: true,
	})
	request := profileRequests(t, s)

	listSources := func() map[string]profileView {
		t.Helper()
		rec := request("GET", "/api/profiles", "", 200)
		var payload struct {
			Profiles []profileView `json:"profiles"`
		}
		noError(t, json.Unmarshal(rec.Body.Bytes(), &payload))
		out := make(map[string]profileView, len(payload.Profiles))
		for _, p := range payload.Profiles {
			out[p.InstanceID] = p
		}
		return out
	}

	got := listSources()
	failIf(t, len(got) != 3, "expected exactly 3 detected hosts, got %d: %+v", len(got), got)
	failIf(t, !got["codex"].CanGenerate, "codex with CLI should allow automatic import")
	failIf(t, got["claude_code"].CanGenerate, "claude_code detected only via Claude.app without CLI must not advertise CanGenerate")
	failIf(t, got["trae_ide"].CanGenerate, "trae_ide should not advertise CanGenerate")
	for _, hidden := range []string{"pi", "traex", "antigravity", "cursor", "opencode", "manual:chatgpt", "manual:claude", "manual:gemini", "manual:grok", "manual:deepseek"} {
		_, present := got[hidden]
		failIf(t, present, "undetected or unsaved manual source %q should not appear in directory", hidden)
	}

	// If a user already saved a profile for a source that is no longer detected (e.g. legacy manual:chatgpt),
	// keep it visible so existing data is never silently hidden.
	noError(t, s.Manual(t.Context(), "chatgpt", "saved-legacy", "# Saved ChatGPT profile"))
	after := listSources()
	failIf(t, len(after) != 4 || after["manual:chatgpt"].Document == nil, "saved legacy profile missing from directory: %+v", after)
}
