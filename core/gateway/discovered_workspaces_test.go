package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/kit/agents"
)

func TestDiscoveredWorkspacesFromHooksAndProjectLink(t *testing.T) {
	const customToken = "custom-discovered-workspace-token"
	s, store, _ := testServer(t, func(cfg *Config) {
		cfg.AgentTokens["e2e-codex-agent"] = customToken
	})
	ctx := t.Context()

	// Seed a non-prefixed agent ID whose authoritative kind is "codex".
	must(t, store.ConnectAgent(ctx, domain.Agent{
		ID: "e2e-codex-agent", Kind: "codex", Name: "E2E Codex Agent",
	}))

	root := t.TempDir()
	gitRepo := filepath.Join(root, "alpha-service")
	gitSubdir := filepath.Join(gitRepo, "cmd", "api")
	plainProj := filepath.Join(root, "beta-notes")
	goneProj := filepath.Join(root, "temp-gone")
	for _, dir := range []string{filepath.Join(gitRepo, ".git"), gitSubdir, plainProj, goneProj} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	headers := map[string]string{"Authorization": "Bearer " + customToken}

	// 1. /recall from a subdirectory inside an unregistered git repo: still returns 403, records git repo root.
	recallBody, _ := json.Marshal(map[string]any{
		"workspace": gitSubdir, "session_id": "sess-1", "query": "architecture", "channel": "automatic",
	})
	requireCode(t, request(t, s, "POST", "/recall", string(recallBody), headers, 403), "dataset_read_denied")

	// 2. /ingest from a plain unregistered folder: still returns 403, records folder.
	ingestBody, _ := json.Marshal(map[string]any{
		"workspace": plainProj, "session_id": "sess-2", "kind": "capture_qa",
		"content": map[string]any{"question": "hi", "answer": "hello"},
	})
	requireCode(t, request(t, s, "POST", "/ingest", string(ingestBody), headers, 403), "project_access_denied")

	// 3. /session-end from a folder that later gets deleted: recorded then filtered out on GET.
	endBody, _ := json.Marshal(map[string]any{
		"workspace": goneProj, "session_id": "sess-3",
	})
	requireCode(t, request(t, s, "POST", "/session-end", string(endBody), headers, 403), "project_access_denied")
	if err := os.RemoveAll(goneProj); err != nil {
		t.Fatal(err)
	}

	// 4. Trivial root "/" and explicit unknown project_id must NOT be recorded.
	rootRecall, _ := json.Marshal(map[string]any{"workspace": "/", "query": "x", "channel": "automatic"})
	request(t, s, "POST", "/recall", string(rootRecall), headers, 403)
	explicitUnknown, _ := json.Marshal(map[string]any{"project_id": "missing-id", "workspace": root, "query": "x", "channel": "automatic"})
	request(t, s, "POST", "/recall", string(explicitUnknown), headers, 403)

	// 5. Management GET /api/discovered-workspaces and /v1/discovered-workspaces return alpha-service & beta-notes.
	for _, route := range []string{"/api/discovered-workspaces", "/v1/discovered-workspaces"} {
		rows := decodeResponse[[]discoveredWorkspaceView](t, manage(t, s, "GET", route, "", 200))
		if len(rows) != 2 {
			t.Fatalf("%s returned %d rows, want 2: %+v", route, len(rows), rows)
		}
		byPath := map[string]discoveredWorkspaceView{}
		for _, row := range rows {
			byPath[row.Path] = row
		}
		alpha, ok := byPath[filepath.Clean(gitRepo)]
		if !ok {
			t.Fatalf("%s missing git root %q in %+v", route, gitRepo, rows)
		}
		if alpha.Name != "alpha-service" || alpha.AgentKind != "codex" || alpha.AgentID != "e2e-codex-agent" || alpha.LastSource != "hook_recall" {
			t.Fatalf("unexpected alpha row: %+v", alpha)
		}
		beta, ok := byPath[filepath.Clean(plainProj)]
		if !ok || beta.Name != "beta-notes" || beta.AgentKind != "codex" || beta.LastSource != "hook_ingest" {
			t.Fatalf("unexpected beta row: %+v", beta)
		}
	}

	// 6. Creating a project with alpha-service workspace marks it linked and removes it from pending list.
	createBody, _ := json.Marshal(map[string]any{"name": "Alpha", "workspace": gitRepo})
	manage(t, s, "POST", "/v1/projects", string(createBody), 201)

	afterCreate := decodeResponse[[]discoveredWorkspaceView](t, manage(t, s, "GET", "/v1/discovered-workspaces", "", 200))
	if len(afterCreate) != 1 || afterCreate[0].Path != filepath.Clean(plainProj) {
		t.Fatalf("after create expected only beta-notes, got %+v", afterCreate)
	}

	// 7. Adding beta-notes as an alias to existing project "p" marks it linked too.
	aliasBody, _ := json.Marshal(map[string]any{"workspace": plainProj})
	manage(t, s, "POST", "/v1/projects/p/aliases", string(aliasBody), 200)

	afterAlias := decodeResponse[[]discoveredWorkspaceView](t, manage(t, s, "GET", "/v1/discovered-workspaces", "", 200))
	if len(afterAlias) != 0 {
		t.Fatalf("after alias expected empty discovered workspaces, got %+v", afterAlias)
	}
}

func TestDiscoveredWorkspacesMergeHostHistory(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	opts := agents.DiscoveryOptions{Home: home, Environ: func(string) string { return "" }}
	managedRoot := filepath.Join(home, "managed")
	managedChild := filepath.Join(managedRoot, "direct")
	managedTarget := filepath.Join(managedRoot, "nested")
	managedLink := filepath.Join(home, "managed-link")
	hookPath := filepath.Join(home, "seen-by-hook")
	hookLink := filepath.Join(home, "seen-by-host-too")
	codexOnly := filepath.Join(home, "codex-only")
	claudeOnly := filepath.Join(home, "claude-only")
	for _, path := range []string{managedChild, managedTarget, hookPath, codexOnly, claudeOnly} {
		must(t, os.MkdirAll(path, 0o700))
	}
	must(t, os.Symlink(managedTarget, managedLink))
	must(t, os.Symlink(hookPath, hookLink))

	const codexSeen = "2025-12-03T02:00:00Z"
	const claudeSeen = "2025-12-03T01:00:00Z"
	dayDir := filepath.Join(home, ".codex", "sessions", "2025", "12", "03")
	must(t, os.MkdirAll(dayDir, 0o700))
	for i, path := range []string{managedChild, managedLink, hookLink, codexOnly} {
		record := fmt.Sprintf(`{"type":"session_meta","timestamp":%q,"payload":{"cwd":%q}}`, codexSeen, path)
		must(t, os.WriteFile(filepath.Join(dayDir, fmt.Sprintf("session-%d.jsonl", i)), []byte(record+"\n"), 0o600))
	}
	claudeProject := filepath.Join(home, ".claude", "projects", "claude-only")
	must(t, os.MkdirAll(claudeProject, 0o700))
	record := fmt.Sprintf(`{"cwd":%q,"timestamp":%q}`, claudeOnly, claudeSeen)
	must(t, os.WriteFile(filepath.Join(claudeProject, "session.jsonl"), []byte(record+"\n"), 0o600))
	if history := agents.DiscoverHostWorkspaces(opts); len(history) != 5 {
		t.Fatalf("expected all five seeded host-history workspaces before gateway filtering, got %+v", history)
	}

	for _, enabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("enabled=%t", enabled), func(t *testing.T) {
			s, store, _ := testServer(t, func(cfg *Config) {
				cfg.DiscoverHostWorkspaces = enabled
				cfg.DiscoveryOptions = opts
			})
			must(t, store.UpsertProject(t.Context(), domain.Project{
				ID: "managed", Name: "Managed", DatasetID: "managed-ds", Aliases: []string{managedRoot},
			}))
			body := fmt.Sprintf(`{"workspace":%q,"query":"architecture","channel":"automatic"}`, hookPath)
			headers := map[string]string{"Authorization": "Bearer " + testAgent}
			requireCode(t, request(t, s, http.MethodPost, "/recall", body, headers, http.StatusForbidden), "dataset_read_denied")

			rows := decodeResponse[[]discoveredWorkspaceView](t, manage(t, s, http.MethodGet, "/api/discovered-workspaces", "", http.StatusOK))
			wantLen := 1
			if enabled {
				wantLen = 3
			}
			if len(rows) != wantLen {
				t.Fatalf("got %d discovered workspaces, want %d: %+v", len(rows), wantLen, rows)
			}
			hook := rows[0]
			if hook.Path != hookPath || hook.Name != filepath.Base(hookPath) || hook.AgentID != "agent" || hook.AgentKind != agents.HostCodex ||
				hook.LastSource != "hook_recall" || hook.LastSeenAt == "" || hook.SeenCount <= 0 {
				t.Fatalf("first workspace should retain the hook observation: %+v", hook)
			}
			if enabled {
				want := []discoveredWorkspaceView{
					{Path: codexOnly, Name: "codex-only", AgentKind: agents.HostCodex, LastSource: "host_history", LastSeenAt: codexSeen},
					{Path: claudeOnly, Name: "claude-only", AgentKind: agents.HostClaudeCode, LastSource: "host_history", LastSeenAt: claudeSeen},
				}
				for i, expected := range want {
					if got := rows[i+1]; got != expected {
						t.Fatalf("host-history workspace %d = %+v, want %+v", i, got, expected)
					}
				}
			}
		})
	}
}

func TestDiscoveredWorkspacesHostHistoryLimits(t *testing.T) {
	home := t.TempDir()
	opts := agents.DiscoveryOptions{Home: home, Environ: func(string) string { return "" }}
	projects := make(map[string]struct{}, 25)
	for i := range 25 {
		path := filepath.Join(home, fmt.Sprintf("host-%02d", i))
		must(t, os.Mkdir(path, 0o700))
		projects[path] = struct{}{}
	}
	config, err := json.Marshal(map[string]any{"projects": projects})
	must(t, err)
	must(t, os.WriteFile(filepath.Join(home, ".claude.json"), config, 0o600))

	for _, tc := range []struct {
		pending, wantHost int
	}{
		{pending: 0, wantHost: 20},
		{pending: 35, wantHost: 15},
		{pending: 50, wantHost: 0},
	} {
		t.Run(fmt.Sprintf("pending=%d", tc.pending), func(t *testing.T) {
			s, store, _ := testServer(t, func(cfg *Config) {
				cfg.DiscoverHostWorkspaces = true
				cfg.DiscoveryOptions = opts
			})
			root := t.TempDir()
			for i := range tc.pending {
				path := filepath.Join(root, fmt.Sprintf("pending-%02d", i))
				must(t, os.Mkdir(path, 0o700))
				must(t, store.RecordDiscoveredWorkspace(t.Context(), domain.DiscoveredWorkspaceInput{
					WorkspacePath: path, Source: "hook_recall",
				}))
			}
			rows := decodeResponse[[]discoveredWorkspaceView](t, manage(t, s, http.MethodGet, "/api/discovered-workspaces", "", http.StatusOK))
			if want := tc.pending + tc.wantHost; len(rows) != want {
				t.Fatalf("got %d discovered workspaces, want %d", len(rows), want)
			}
			for _, row := range rows[:tc.pending] {
				if row.LastSource != "hook_recall" || row.SeenCount != 1 {
					t.Fatalf("expected pending observations first, got %+v", row)
				}
			}
			for _, row := range rows[tc.pending:] {
				if _, ok := projects[row.Path]; !ok || row.LastSource != "host_history" || row.AgentKind != agents.HostClaudeCode || row.LastSeenAt != "" || row.SeenCount != 0 {
					t.Fatalf("unexpected Claude config workspace: %+v", row)
				}
			}
		})
	}
}
