package gateway

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/zwhu/memlane/core/domain"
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
