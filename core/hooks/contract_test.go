package hooks_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/zwhu/memlane/core/hooks"
	"github.com/zwhu/memlane/kit/agents"
)

const (
	syntheticGatewayToken = "synthetic-contract-token-0123456789abcdef"
	syntheticBinaryPath   = "/synthetic/bin/memlane"
	syntheticGatewayURL   = "http://127.0.0.1:18799"
)

func readFixtureBytes(t *testing.T, rel string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", rel))
	if err != nil {
		t.Fatalf("read fixture %s: %v", rel, err)
	}
	return raw
}

func copyFixture(t *testing.T, rel, dst string) []byte {
	t.Helper()
	raw := readFixtureBytes(t, rel)
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		t.Fatalf("mkdir for %s: %v", dst, err)
	}
	if err := os.WriteFile(dst, raw, 0o600); err != nil {
		t.Fatalf("write fixture to %s: %v", dst, err)
	}
	return raw
}

func writePrivateKey(t *testing.T, dir string) string {
	t.Helper()
	keyPath := filepath.Join(dir, "agent.key")
	if err := os.WriteFile(keyPath, []byte(syntheticGatewayToken+"\n"), 0o600); err != nil {
		t.Fatalf("write key file: %v", err)
	}
	return keyPath
}

func loadPayloadWithBrainRoot(t *testing.T, rel, brainRoot string) []byte {
	t.Helper()
	raw := readFixtureBytes(t, rel)
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal fixture %s: %v", rel, err)
	}
	if tp, ok := doc["transcriptPath"].(string); ok && strings.HasPrefix(tp, "/synthetic/brain/") {
		suffix := strings.TrimPrefix(tp, "/synthetic/brain/")
		doc["transcriptPath"] = filepath.Join(brainRoot, filepath.FromSlash(suffix))
	}
	encoded, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal fixture %s: %v", rel, err)
	}
	return encoded
}

func TestContractAntigravityInstall(t *testing.T) {
	t.Run("zero-byte MCP config supports idempotent install", func(t *testing.T) {
		profileDir := t.TempDir()
		keyFile := writePrivateKey(t, t.TempDir())

		emptyBytes := copyFixture(t, "antigravity/empty_mcp_config.json", filepath.Join(profileDir, "mcp_config.json"))
		if len(emptyBytes) != 0 {
			t.Fatalf("expected 0-byte empty_mcp_config.json fixture, got %d bytes", len(emptyBytes))
		}
		opts := hooks.InstallOptions{
			Host:       hooks.HostAntigravity,
			ProfileDir: profileDir,
			BinaryPath: syntheticBinaryPath,
			GatewayURL: syntheticGatewayURL,
			KeyFile:    keyFile,
			Apply:      true,
		}
		res, err := hooks.InstallHostConfig(opts)
		if err != nil || !res.Applied {
			t.Fatalf("InstallHostConfig failed: res=%+v err=%v", res, err)
		}

		// Native top-level "memlane" hooks.json with exact 4 events and grouped PostToolUse.
		hooksRaw, err := os.ReadFile(filepath.Join(profileDir, "hooks.json"))
		if err != nil {
			t.Fatal(err)
		}
		hooksDoc, err := agents.ParseJSONC(hooksRaw)
		if err != nil {
			t.Fatal(err)
		}
		if _, hasLegacyWrapper := hooksDoc["hooks"]; hasLegacyWrapper {
			t.Fatalf("antigravity hooks.json must not emit top-level hooks wrapper: %s", hooksRaw)
		}
		memlaneHooks, ok := hooksDoc["memlane"].(map[string]any)
		if !ok || len(memlaneHooks) != 4 {
			t.Fatalf("expected 4 events under top-level memlane hook, got: %s", hooksRaw)
		}
		for _, event := range []string{hooks.SessionStart, hooks.PreInvocation, hooks.Stop} {
			rows, ok := memlaneHooks[event].([]any)
			if !ok || len(rows) != 1 {
				t.Fatalf("expected single flat command handler for %s: %s", event, hooksRaw)
			}
			entry, _ := rows[0].(map[string]any)
			cmd, _ := entry["command"].(string)
			if entry["type"] != "command" || !strings.Contains(cmd, "hook antigravity "+event) {
				t.Fatalf("unexpected %s handler: %+v", event, entry)
			}
		}
		postRows, ok := memlaneHooks[hooks.PostToolUse].([]any)
		if !ok || len(postRows) != 1 {
			t.Fatalf("expected grouped PostToolUse array: %s", hooksRaw)
		}
		postGroup, _ := postRows[0].(map[string]any)
		nested, _ := postGroup["hooks"].([]any)
		if postGroup["matcher"] != "*" || len(nested) != 1 {
			t.Fatalf("expected PostToolUse matcher '*' with 1 nested hook: %+v", postGroup)
		}
		nestedCmd, _ := nested[0].(map[string]any)["command"].(string)
		if !strings.Contains(nestedCmd, "hook antigravity PostToolUse") {
			t.Fatalf("unexpected PostToolUse command: %q", nestedCmd)
		}

		// 0-byte mcp_config.json populated cleanly with authenticated stdio bridge.
		mcpRaw, err := os.ReadFile(filepath.Join(profileDir, "mcp_config.json"))
		if err != nil {
			t.Fatal(err)
		}
		mcpDoc, err := agents.ParseJSONC(mcpRaw)
		if err != nil {
			t.Fatal(err)
		}
		servers, _ := mcpDoc["mcpServers"].(map[string]any)
		memlaneMCP, _ := servers["memlane"].(map[string]any)
		wantArgs := []any{"mcp", "--host", hooks.HostAntigravity}
		gotArgs, _ := memlaneMCP["args"].([]any)
		if memlaneMCP["command"] != syntheticBinaryPath || memlaneMCP["serverUrl"] != nil || len(gotArgs) != len(wantArgs) {
			t.Fatalf("unexpected mcp_config.json memlane server: %+v", mcpDoc)
		}
		for i, want := range wantArgs {
			if gotArgs[i] != want {
				t.Fatalf("mcp_config.json args[%d] = %v, want %v", i, gotArgs[i], want)
			}
		}

		// Idempotent reinstall produces zero previews.
		repeat, err := hooks.InstallHostConfig(opts)
		if err != nil || len(repeat.Previews) != 0 {
			t.Fatalf("expected idempotent reinstall with 0 previews, got previews=%d err=%v", len(repeat.Previews), err)
		}
	})

}

func TestContractAntigravityRuntimeHooks(t *testing.T) {
	type capturedCall struct {
		Path string
		Body map[string]any
	}
	var (
		mu    sync.Mutex
		calls []capturedCall
	)
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != syntheticGatewayToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		calls = append(calls, capturedCall{Path: r.URL.Path, Body: body})
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/recall":
			_, _ = w.Write([]byte(`{"ok":true,"hits":[{"title":"SQLite WAL","snippet":"Use single-writer connection with journal_size_limit."}]}`))
		case "/ingest":
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"ok":true,"accepted":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer gateway.Close()

	keyFile := writePrivateKey(t, t.TempDir())
	cfg := hooks.Config{GatewayURL: gateway.URL, KeyFile: keyFile}
	ctx := context.Background()

	t.Run("PreInvocation emits injectSteps and deduplicates subturns", func(t *testing.T) {
		mu.Lock()
		calls = nil
		mu.Unlock()

		brainRoot := filepath.Join(t.TempDir(), "brain")
		turn1Raw := loadPayloadWithBrainRoot(t, "antigravity/pre_invocation_turn1.json", brainRoot)
		out, err := hooks.Handle(ctx, hooks.HostAntigravity, hooks.PreInvocation, turn1Raw, cfg)
		if err != nil {
			t.Fatalf("PreInvocation turn1 failed: %v", err)
		}
		var resp struct {
			InjectSteps []struct {
				SystemMessage struct {
					SystemMessage string `json:"systemMessage"`
				} `json:"systemMessage"`
			} `json:"injectSteps"`
		}
		if err := json.Unmarshal(out, &resp); err != nil {
			t.Fatalf("decode injectSteps: %v (%s)", err, out)
		}
		if len(resp.InjectSteps) != 1 || !strings.Contains(resp.InjectSteps[0].SystemMessage.SystemMessage, "SQLite WAL") {
			t.Fatalf("expected injectSteps with recalled memory, got: %s", out)
		}

		mu.Lock()
		if len(calls) != 1 || calls[0].Path != "/recall" {
			mu.Unlock()
			t.Fatalf("expected 1 /recall call, got: %+v", calls)
		}
		recallBody := calls[0].Body
		mu.Unlock()

		if recallBody["query"] != "How should we isolate SQLite WAL locks?" {
			t.Fatalf("expected cleaned query without XML tags, got: %q", recallBody["query"])
		}
		if recallBody["session_id"] != "antigravity-11111111-2222-3333-4444-555555555555" {
			t.Fatalf("unexpected normalized session_id: %v", recallBody["session_id"])
		}
		if recallBody["workspace"] != "/synthetic/workspace/demo-repo" {
			t.Fatalf("unexpected workspace: %v", recallBody["workspace"])
		}

		// Subturn payload (invocationNum > 0) must be deduplicated locally without hitting /recall.
		subturnRaw := loadPayloadWithBrainRoot(t, "antigravity/pre_invocation_subturn.json", brainRoot)
		subOut, err := hooks.Handle(ctx, hooks.HostAntigravity, hooks.PreInvocation, subturnRaw, cfg)
		if err != nil {
			t.Fatalf("PreInvocation subturn failed: %v", err)
		}
		if string(subOut) != "{}" {
			t.Fatalf("expected neutral {} on subturn dedup, got: %s", subOut)
		}
		mu.Lock()
		callCount := len(calls)
		mu.Unlock()
		if callCount != 1 {
			t.Fatalf("subturn must not issue extra /recall call, total calls=%d", callCount)
		}
	})

	t.Run("PostToolUse emits capture_trace with Swarm worker parent and role", func(t *testing.T) {
		mu.Lock()
		calls = nil
		mu.Unlock()

		brainRoot := filepath.Join(t.TempDir(), "brain")
		workerTranscript := filepath.Join(brainRoot, "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee", ".system_generated", "logs", "transcript.jsonl")
		membersPath := filepath.Join(brainRoot, "11111111-2222-3333-4444-555555555555", ".system_generated", "swarm", "members.json")
		copyFixture(t, "antigravity/swarm_worker_transcript.jsonl", workerTranscript)
		copyFixture(t, "antigravity/swarm_members.json", membersPath)

		payload := loadPayloadWithBrainRoot(t, "antigravity/post_tool_use.json", brainRoot)
		out, err := hooks.Handle(ctx, hooks.HostAntigravity, hooks.PostToolUse, payload, cfg)
		if err != nil {
			t.Fatalf("PostToolUse failed: %v", err)
		}
		if string(out) != "{}" {
			t.Fatalf("expected neutral {} from PostToolUse, got: %s", out)
		}

		mu.Lock()
		if len(calls) != 1 || calls[0].Path != "/ingest" {
			mu.Unlock()
			t.Fatalf("expected 1 /ingest call, got: %+v", calls)
		}
		body := calls[0].Body
		mu.Unlock()

		if body["kind"] != "capture_trace" {
			t.Fatalf("expected kind capture_trace, got: %v", body["kind"])
		}
		if body["message_id"] != "tool:call-syn-007" {
			t.Fatalf("expected message_id tool:call-syn-007, got: %v", body["message_id"])
		}
		if body["session_id"] != "antigravity-aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee" {
			t.Fatalf("unexpected worker session_id: %v", body["session_id"])
		}
		if body["parent_session_id"] != "antigravity-11111111-2222-3333-4444-555555555555" {
			t.Fatalf("expected Swarm parent_session_id, got: %v", body["parent_session_id"])
		}
		if body["subagent_role"] != "verifier" {
			t.Fatalf("expected subagent_role verifier, got: %v", body["subagent_role"])
		}
		content, _ := body["content"].(map[string]any)
		if content["origin_function"] != "run_command" || content["status"] != "success" {
			t.Fatalf("unexpected trace content: %+v", content)
		}

		// Also verify swarm_members.json role lookup when opening omits `for @verifier):`.
		noRoleLine := `{"step_index":0,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","created_at":"2026-11-26T10:01:00Z","content":"[Message] sender=11111111-2222-3333-4444-555555555555 content=You have just started."}` + "\n"
		if err := os.WriteFile(workerTranscript, []byte(noRoleLine), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := hooks.Handle(ctx, hooks.HostAntigravity, hooks.PostToolUse, payload, cfg); err != nil {
			t.Fatalf("PostToolUse members.json fallback failed: %v", err)
		}
		mu.Lock()
		fallbackBody := calls[len(calls)-1].Body
		mu.Unlock()
		if fallbackBody["parent_session_id"] != "antigravity-11111111-2222-3333-4444-555555555555" || fallbackBody["subagent_role"] != "verifier" {
			t.Fatalf("members.json fallback failed: parent=%v role=%v", fallbackBody["parent_session_id"], fallbackBody["subagent_role"])
		}
	})

	t.Run("Stop strips wrapper XML tags and emits deterministic message_id without parent for coordinator", func(t *testing.T) {
		mu.Lock()
		calls = nil
		mu.Unlock()

		brainRoot := filepath.Join(t.TempDir(), "brain")
		coordTranscript := filepath.Join(brainRoot, "11111111-2222-3333-4444-555555555555", ".system_generated", "logs", "transcript.jsonl")
		copyFixture(t, "antigravity/stop_coordinator_transcript.jsonl", coordTranscript)

		payload := loadPayloadWithBrainRoot(t, "antigravity/stop_coordinator.json", brainRoot)
		for range 2 {
			out, err := hooks.Handle(ctx, hooks.HostAntigravity, hooks.Stop, payload, cfg)
			if err != nil {
				t.Fatalf("Stop failed: %v", err)
			}
			if string(out) != "{}" {
				t.Fatalf("expected neutral {} from Stop, got: %s", out)
			}
		}

		mu.Lock()
		if len(calls) != 2 {
			mu.Unlock()
			t.Fatalf("expected 2 /ingest calls, got %d", len(calls))
		}
		first, second := calls[0].Body, calls[1].Body
		mu.Unlock()

		if first["kind"] != "capture_qa" {
			t.Fatalf("expected kind capture_qa, got: %v", first["kind"])
		}
		if first["message_id"] != "turn:11111111-2222-3333-4444-555555555555:1:4" {
			t.Fatalf("unexpected deterministic message_id: %v", first["message_id"])
		}
		if first["message_id"] != second["message_id"] {
			t.Fatalf("message_id is not deterministic: %v vs %v", first["message_id"], second["message_id"])
		}
		if parent, exists := first["parent_session_id"]; exists && parent != "" {
			t.Fatalf("coordinator must have empty parent_session_id, got: %v", parent)
		}
		content, _ := first["content"].(map[string]any)
		wantQuestion := "Line 1: Audit gateway retries\nLine 2: Keep zero receipt conflict"
		if content["question"] != wantQuestion {
			t.Fatalf("question = %q, want %q", content["question"], wantQuestion)
		}
		for _, forbidden := range []string{"<USER_REQUEST>", "</USER_REQUEST>", "<ADDITIONAL_METADATA>", "<USER_SETTINGS_CHANGE>"} {
			if strings.Contains(content["question"].(string), forbidden) {
				t.Fatalf("question leaked wrapper tag %s: %q", forbidden, content["question"])
			}
		}
		if content["answer"] != "Verified retry path skips duplicate Ingest when receipt is already saved." {
			t.Fatalf("unexpected answer: %q", content["answer"])
		}
	})
}

func TestContractCodexAndTraeIDEInstall(t *testing.T) {
	t.Run("Codex preserves Flux hooks and user settings", func(t *testing.T) {
		profileDir := t.TempDir()
		keyFile := writePrivateKey(t, t.TempDir())
		copyFixture(t, "codex/config.toml", filepath.Join(profileDir, "config.toml"))
		copyFixture(t, "codex/hooks.json", filepath.Join(profileDir, "hooks.json"))

		opts := hooks.InstallOptions{
			Host:       hooks.HostCodex,
			ProfileDir: profileDir,
			BinaryPath: syntheticBinaryPath,
			GatewayURL: syntheticGatewayURL,
			KeyFile:    keyFile,
			Apply:      true,
		}
		res, err := hooks.InstallHostConfig(opts)
		if err != nil || !res.Applied {
			t.Fatalf("Codex install failed: res=%+v err=%v", res, err)
		}

		tomlRaw, err := os.ReadFile(filepath.Join(profileDir, "config.toml"))
		if err != nil {
			t.Fatal(err)
		}
		tomlText := string(tomlRaw)
		tomlDoc, err := agents.ParseTOML(tomlRaw)
		if err != nil {
			t.Fatalf("ParseTOML config.toml: %v\n%s", err, tomlText)
		}
		if tomlDoc["model"] != "gpt-5" || !strings.Contains(tomlText, "# User Codex settings") {
			t.Fatalf("model setting lost: %+v", tomlDoc)
		}
		features, _ := tomlDoc["features"].(map[string]any)
		if features["hooks"] != true {
			t.Fatalf("expected features.hooks=true: %+v", features)
		}
		servers, _ := tomlDoc["mcp_servers"].(map[string]any)
		userTools, _ := servers["user_tools"].(map[string]any)
		memlaneSrv, _ := servers["memlane"].(map[string]any)
		if userTools["url"] != "http://127.0.0.1:9910/mcp" {
			t.Fatalf("unrelated mcp_servers.user_tools altered: %+v", servers)
		}
		wantArgs := []any{"mcp", "--host", hooks.HostCodex}
		gotArgs, _ := memlaneSrv["args"].([]any)
		if memlaneSrv["command"] != syntheticBinaryPath || memlaneSrv["url"] != nil || memlaneSrv["bearer_token_file"] != nil || len(gotArgs) != len(wantArgs) {
			t.Fatalf("unexpected mcp_servers.memlane: %+v", memlaneSrv)
		}
		for i, want := range wantArgs {
			if gotArgs[i] != want {
				t.Fatalf("mcp_servers.memlane args[%d] = %v, want %v", i, gotArgs[i], want)
			}
		}
		plugins, _ := tomlDoc["plugins"].(map[string]any)
		fluxPlugin, _ := plugins["flux"].(map[string]any)
		if fluxPlugin["enabled"] != true || len(plugins) != 1 {
			t.Fatalf("expected plugins.flux preserved, got: %+v", plugins)
		}

		hooksRaw, err := os.ReadFile(filepath.Join(profileDir, "hooks.json"))
		if err != nil {
			t.Fatal(err)
		}
		hooksText := string(hooksRaw)
		for _, keep := range []string{"/synthetic/flux/bin/flux-hook session-start", "/synthetic/flux/bin/flux-hook stop", "hook codex Stop", "hook codex SubagentStop"} {
			if !strings.Contains(hooksText, keep) {
				t.Fatalf("expected %q in hooks.json:\n%s", keep, hooksText)
			}
		}

		repeat, err := hooks.InstallHostConfig(opts)
		if err != nil || len(repeat.Previews) != 0 {
			t.Fatalf("expected idempotent Codex reinstall, got previews=%d err=%v", len(repeat.Previews), err)
		}
	})

	t.Run("TRAE IDE preserves user hook commands", func(t *testing.T) {
		profileDir := t.TempDir()
		keyFile := writePrivateKey(t, t.TempDir())
		copyFixture(t, "trae_ide/hooks.json", filepath.Join(profileDir, "hooks.json"))

		opts := hooks.InstallOptions{
			Host:       hooks.HostTraeIDE,
			ProfileDir: profileDir,
			BinaryPath: syntheticBinaryPath,
			GatewayURL: syntheticGatewayURL,
			KeyFile:    keyFile,
			Apply:      true,
		}
		res, err := hooks.InstallHostConfig(opts)
		if err != nil || !res.Applied {
			t.Fatalf("TRAE IDE install failed: res=%+v err=%v", res, err)
		}

		hooksRaw, err := os.ReadFile(filepath.Join(profileDir, "hooks.json"))
		if err != nil {
			t.Fatal(err)
		}
		hooksText := string(hooksRaw)
		for _, keep := range []string{"/synthetic/user-tools/check-prompt.sh", "/synthetic/user-tools/on-stop.sh", "hook trae-ide Stop"} {
			if !strings.Contains(hooksText, keep) {
				t.Fatalf("expected %q in trae_ide hooks.json:\n%s", keep, hooksText)
			}
		}
		doc, err := agents.ParseJSONC(hooksRaw)
		if err != nil {
			t.Fatal(err)
		}
		if doc["version"] != float64(1) {
			t.Fatalf("expected hooks version 1 preserved, got: %v", doc["version"])
		}

		repeat, err := hooks.InstallHostConfig(opts)
		if err != nil || len(repeat.Previews) != 0 {
			t.Fatalf("expected idempotent TRAE IDE reinstall, got previews=%d err=%v", len(repeat.Previews), err)
		}
	})
}

func TestContractTraeXCLIPath(t *testing.T) {
	t.Run("clean install writes cli/hooks.json and traecli.toml without creating root hooks.json", func(t *testing.T) {
		profileDir := t.TempDir()
		keyFile := writePrivateKey(t, t.TempDir())
		opts := hooks.InstallOptions{
			Host:       hooks.HostTraeX,
			ProfileDir: profileDir,
			BinaryPath: syntheticBinaryPath,
			GatewayURL: syntheticGatewayURL,
			KeyFile:    keyFile,
		}
		preview, err := hooks.InstallHostConfig(opts)
		if err != nil || preview.Applied || len(preview.Previews) != 2 {
			t.Fatalf("clean preview failed: res=%+v err=%v", preview, err)
		}
		if _, err := os.Stat(filepath.Join(profileDir, "cli", "hooks.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("preview must not create cli/hooks.json, stat err=%v", err)
		}

		opts.Apply = true
		res, err := hooks.InstallHostConfig(opts)
		if err != nil || !res.Applied || len(res.Previews) != 2 {
			t.Fatalf("clean apply failed: res=%+v err=%v", res, err)
		}
		if _, err := os.Stat(filepath.Join(profileDir, "hooks.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("clean traex install must not create deprecated root hooks.json, stat err=%v", err)
		}
		cliHooksRaw, err := os.ReadFile(filepath.Join(profileDir, "cli", "hooks.json"))
		if err != nil {
			t.Fatal(err)
		}
		cliDoc, err := agents.ParseJSONC(cliHooksRaw)
		if err != nil {
			t.Fatal(err)
		}
		groups, ok := cliDoc["hooks"].(map[string]any)
		if !ok || len(groups) != 7 {
			t.Fatalf("expected 7 events in cli/hooks.json, got: %s", cliHooksRaw)
		}
		for _, event := range []string{
			hooks.SessionStart, hooks.UserPromptSubmit, hooks.PostToolUse,
			hooks.PostToolUseFailure, hooks.Stop, hooks.PreCompact, hooks.SessionEnd,
		} {
			if _, exists := groups[event]; !exists || !strings.Contains(string(cliHooksRaw), "hook traex "+event) {
				t.Fatalf("cli/hooks.json missing event %s:\n%s", event, cliHooksRaw)
			}
		}

		repeat, err := hooks.InstallHostConfig(opts)
		if err != nil || len(repeat.Previews) != 0 {
			t.Fatalf("expected idempotent traex reinstall, got previews=%d err=%v", len(repeat.Previews), err)
		}

		if _, err := hooks.UninstallHostConfig(opts); err != nil {
			t.Fatalf("traex uninstall failed: %v", err)
		}
		afterRaw, err := os.ReadFile(filepath.Join(profileDir, "cli", "hooks.json"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(afterRaw), "memlane-hook") || strings.Contains(string(afterRaw), "hook traex ") {
			t.Fatalf("managed hook remained in cli/hooks.json after uninstall:\n%s", afterRaw)
		}
		if _, err := os.Stat(filepath.Join(profileDir, "hooks.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("traex uninstall must not create deprecated root hooks.json, stat err=%v", err)
		}
	})

	t.Run("keeps third-party handlers in the active file", func(t *testing.T) {
		profile := t.TempDir()
		path := filepath.Join(profile, "cli", "hooks.json")
		original := copyFixture(t, "traex/cli_hooks.json", path)
		opts := hooks.InstallOptions{
			Host: hooks.HostTraeX, ProfileDir: profile, BinaryPath: syntheticBinaryPath,
			GatewayURL: syntheticGatewayURL, KeyFile: writePrivateKey(t, t.TempDir()), Apply: true,
		}
		if _, err := hooks.InstallHostConfig(opts); err != nil {
			t.Fatal(err)
		}
		installed, err := os.ReadFile(path)
		if err != nil || !strings.Contains(string(installed), "hook traex Stop") {
			t.Fatalf("missing installed Stop handler: %s, %v", installed, err)
		}
		if _, err := hooks.UninstallHostConfig(opts); err != nil {
			t.Fatal(err)
		}
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		beforeDoc, beforeErr := agents.ParseJSONC(original)
		afterDoc, afterErr := agents.ParseJSONC(after)
		if beforeErr != nil || afterErr != nil || !reflect.DeepEqual(beforeDoc, afterDoc) {
			t.Fatalf("third-party handlers changed: %s", after)
		}
	})
}
