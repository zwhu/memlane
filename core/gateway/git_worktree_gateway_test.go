package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/gateway/mcp"
	"github.com/zwhu/memlane/kit/agents"
)

func runGitGatewayTest(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Memlane Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Memlane Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
}

func createGitRepoWithWorktreeIn(t *testing.T, base, name string) (mainRepo, wtDir string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available in PATH")
	}
	mainRepo = filepath.Join(base, name)
	wtDir = filepath.Join(base, "worktrees", name+"-wt")
	if err := os.MkdirAll(filepath.Join(mainRepo, "internal", "svc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainRepo, "internal", "svc", "svc.go"), []byte("package svc\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitGatewayTest(t, mainRepo, "init")
	runGitGatewayTest(t, mainRepo, "add", ".")
	runGitGatewayTest(t, mainRepo, "commit", "-m", "initial")
	runGitGatewayTest(t, mainRepo, "worktree", "add", "-b", "wt/"+name, wtDir)
	return mainRepo, wtDir
}

func TestGatewayAndMCPGitWorktreeRoutingAndSecurity(t *testing.T) {
	const agentToken = "worktree-e2e-agent-token-0123456789"
	const mgmtToken = "worktree-e2e-mgmt-token-0123456789"
	const datasetID = "ds-main-worktree"
	const docID = "mem-worktree-anchor-1"

	home := t.TempDir()
	mainRepo, wtDir := createGitRepoWithWorktreeIn(t, filepath.Join(home, "repos-main"), "memlane-main")
	wtSubdir := filepath.Join(wtDir, "internal", "svc")

	ctx := t.Context()
	store, err := domain.OpenUnifiedStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	must(t, err)
	t.Cleanup(func() { _ = store.Close() })

	must(t, store.ConnectAgent(ctx, domain.Agent{
		ID: "wt-agent", Kind: "codex", Name: "Worktree Agent", PrincipalID: "user-wt",
	}))
	must(t, store.UpsertProject(ctx, domain.Project{
		ID: "proj-main", DatasetID: datasetID, Name: "Memlane Main", Aliases: []string{mainRepo}, AutoCapture: true,
	}))
	maintain := domain.AccessMaintain
	allow := true
	must(t, store.SetACLOverride(ctx, domain.ACLOverride{
		TargetKind: "project", TargetID: "proj-main", AgentID: "wt-agent",
		Access: &maintain, Capture: &allow, AutoProcess: &allow,
	}))

	eng := newFakeEngine()
	eng.hits = []engine.SearchHit{{
		DatasetID:  datasetID,
		DocumentID: docID,
		Title:      "Worktree Routing Rule",
		Snippet:    "Linked worktrees automatically map back to their main repository project.",
		Score:      0.95,
	}}

	mcpSrv, err := mcp.NewServer(mcp.Config{Store: store, Engine: eng})
	must(t, err)
	srv, err := NewServer(Config{
		Store:            store,
		Engine:           eng,
		ManagementToken:  mgmtToken,
		AgentTokens:      map[string]string{"wt-agent": agentToken},
		MCPHandler:       mcpSrv.Handler(),
		DiscoveryOptions: agents.DiscoveryOptions{Home: home},
	})
	must(t, err)
	mcpSrv.SetUnassociatedWorkspaceObserver(srv.ObserveUnassociatedWorkspace)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

	authHeaders := map[string]string{"Authorization": "Bearer " + agentToken}
	mgmtHeaders := map[string]string{"Authorization": "Bearer " + mgmtToken}

	// 1. /recall from worktree subdirectory -> 200, hits main project memory, recall_total +1.
	recallPayload, _ := json.Marshal(map[string]any{
		"workspace":  wtSubdir,
		"session_id": "sess-wt-1",
		"query":      "worktree routing rule",
		"channel":    "automatic",
	})
	recallResp := request(t, srv, http.MethodPost, "/recall", string(recallPayload), authHeaders, http.StatusOK)
	var recallJSON struct {
		OK   bool               `json:"ok"`
		Hits []engine.SearchHit `json:"hits"`
	}
	must(t, json.Unmarshal(recallResp.Body.Bytes(), &recallJSON))
	if !recallJSON.OK || len(recallJSON.Hits) == 0 || recallJSON.Hits[0].DocumentID != docID {
		t.Fatalf("/recall from worktree expected hit %q, got %+v", docID, recallJSON)
	}
	rc1, err := store.RecallCount(ctx, datasetID, docID)
	must(t, err)
	if rc1.TotalHits != 1 {
		t.Fatalf("recall_total after /recall = %d, want 1", rc1.TotalHits)
	}

	// 2. /ingest from worktree -> 202, archived into main project, discovered_workspaces stays 0.
	ingestPayload, _ := json.Marshal(map[string]any{
		"workspace":  wtDir,
		"session_id": "sess-wt-1",
		"kind":       "capture_qa",
		"content":    map[string]any{"question": "how does worktree routing work?", "answer": "via bidirectional gitdir check"},
	})
	ingestResp := request(t, srv, http.MethodPost, "/ingest", string(ingestPayload), authHeaders, http.StatusAccepted)
	var ingestJSON struct {
		OK        bool   `json:"ok"`
		ProjectID string `json:"project_id"`
		DatasetID string `json:"dataset_id"`
	}
	must(t, json.Unmarshal(ingestResp.Body.Bytes(), &ingestJSON))
	if !ingestJSON.OK || ingestJSON.ProjectID != "proj-main" || ingestJSON.DatasetID != datasetID {
		t.Fatalf("/ingest from worktree got %+v, want proj-main / %s", ingestJSON, datasetID)
	}
	pending, err := store.ListPendingDiscoveredWorkspaces(ctx, 20)
	must(t, err)
	if len(pending) != 0 {
		t.Fatalf("expected 0 pending discovered workspaces after worktree /recall & /ingest, got %+v", pending)
	}

	// 3. MCP recall with project_path = wtDir -> succeeds and hits main project memory.
	mcpReqBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "recall",
			"arguments": map[string]any{
				"project_path": wtDir,
				"query":        "worktree routing rule",
			},
		},
	})
	mcpReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(string(mcpReqBody)))
	mcpReq.Header.Set("Authorization", "Bearer "+agentToken)
	mcpReq.Header.Set("Content-Type", "application/json")
	mcpRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(mcpRec, mcpReq)
	if mcpRec.Code != http.StatusOK {
		t.Fatalf("MCP recall status = %d, body = %s", mcpRec.Code, mcpRec.Body.String())
	}
	var mcpResp struct {
		Result struct {
			IsError           bool `json:"isError"`
			StructuredContent struct {
				Hits []engine.SearchHit `json:"hits"`
			} `json:"structuredContent"`
		} `json:"result"`
	}
	must(t, json.Unmarshal(mcpRec.Body.Bytes(), &mcpResp))
	if mcpResp.Result.IsError || len(mcpResp.Result.StructuredContent.Hits) == 0 || mcpResp.Result.StructuredContent.Hits[0].DocumentID != docID {
		t.Fatalf("MCP recall from worktree unexpected response: %s", mcpRec.Body.String())
	}
	rc2, err := store.RecallCount(ctx, datasetID, docID)
	must(t, err)
	if rc2.TotalHits != 2 {
		t.Fatalf("recall_total after MCP recall = %d, want 2", rc2.TotalHits)
	}

	// 4. Forged external .git pointing to real mainRepo/.git/worktrees/* -> 403 on /recall & /ingest, denied on MCP.
	realDotGit, err := os.ReadFile(filepath.Join(wtDir, ".git"))
	must(t, err)
	evilDir := filepath.Join(t.TempDir(), "evil-forged-wt")
	must(t, os.MkdirAll(evilDir, 0o755))
	must(t, os.WriteFile(filepath.Join(evilDir, ".git"), realDotGit, 0o644))

	evilRecall, _ := json.Marshal(map[string]any{
		"workspace": evilDir, "session_id": "sess-evil", "query": "worktree routing rule", "channel": "automatic",
	})
	requireCode(t, request(t, srv, http.MethodPost, "/recall", string(evilRecall), authHeaders, http.StatusForbidden), "dataset_read_denied")

	evilIngest, _ := json.Marshal(map[string]any{
		"workspace": evilDir, "session_id": "sess-evil", "kind": "capture_qa",
		"content": map[string]any{"question": "steal?", "answer": "no"},
	})
	requireCode(t, request(t, srv, http.MethodPost, "/ingest", string(evilIngest), authHeaders, http.StatusForbidden), "project_access_denied")

	evilMCPBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{
			"name":      "recall",
			"arguments": map[string]any{"project_path": evilDir, "query": "worktree routing rule"},
		},
	})
	evilMCPReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(string(evilMCPBody)))
	evilMCPReq.Header.Set("Authorization", "Bearer "+agentToken)
	evilMCPReq.Header.Set("Content-Type", "application/json")
	evilMCPRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(evilMCPRec, evilMCPReq)
	var evilMCPResp struct {
		Result struct {
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	must(t, json.Unmarshal(evilMCPRec.Body.Bytes(), &evilMCPResp))
	if !evilMCPResp.Result.IsError {
		t.Fatalf("forged .git MCP recall must be denied, got %s", evilMCPRec.Body.String())
	}

	// 4b. Self-signed external metadata dir (evil/.git -> meta/{gitdir,commondir -> victim/.git})
	// must also be rejected with 403 / MCP error.
	ssBase := t.TempDir()
	ssEvil := filepath.Join(ssBase, "ss-evil")
	ssMeta := filepath.Join(ssBase, "ss-meta")
	must(t, os.MkdirAll(ssEvil, 0o755))
	must(t, os.MkdirAll(ssMeta, 0o755))
	must(t, os.WriteFile(filepath.Join(ssEvil, ".git"), []byte("gitdir: "+ssMeta+"\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(ssMeta, "gitdir"), []byte(filepath.Join(ssEvil, ".git")+"\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(ssMeta, "commondir"), []byte(filepath.Join(mainRepo, ".git")+"\n"), 0o644))

	ssRecall, _ := json.Marshal(map[string]any{
		"workspace": ssEvil, "session_id": "sess-ss", "query": "worktree routing rule", "channel": "automatic",
	})
	requireCode(t, request(t, srv, http.MethodPost, "/recall", string(ssRecall), authHeaders, http.StatusForbidden), "dataset_read_denied")
	ssIngest, _ := json.Marshal(map[string]any{
		"workspace": ssEvil, "session_id": "sess-ss", "kind": "capture_qa",
		"content": map[string]any{"question": "steal?", "answer": "no"},
	})
	requireCode(t, request(t, srv, http.MethodPost, "/ingest", string(ssIngest), authHeaders, http.StatusForbidden), "project_access_denied")

	// 5. Discovered workspaces filtering & merging:
	// 5a. Pre-existing pending discovered record for wtDir is hidden because mainRepo is managed.
	must(t, store.RecordDiscoveredWorkspace(ctx, domain.DiscoveredWorkspaceInput{
		WorkspacePath: wtDir, AgentID: "wt-agent", AgentKind: "codex", Source: "hook_recall",
	}))
	// 5b. Unregistered repo's worktree recommends the durable main repo root, not the ephemeral worktree.
	unregMain, unregWT := createGitRepoWithWorktreeIn(t, filepath.Join(home, "repos-unreg"), "unregistered-repo")
	unregRecall, _ := json.Marshal(map[string]any{
		"workspace": filepath.Join(unregWT, "internal", "svc"), "session_id": "sess-unreg", "query": "hello", "channel": "automatic",
	})
	requireCode(t, request(t, srv, http.MethodPost, "/recall", string(unregRecall), authHeaders, http.StatusForbidden), "dataset_read_denied")

	// 5c. Pre-existing ops_records pending row pointing directly to an unregistered worktree
	// is normalized to its main repo root & name and deduplicated on GET /api/discovered-workspaces.
	unregMain2, unregWT2 := createGitRepoWithWorktreeIn(t, filepath.Join(home, "repos-legacy"), "legacy-pending-repo")
	must(t, store.RecordDiscoveredWorkspace(ctx, domain.DiscoveredWorkspaceInput{
		WorkspacePath: unregWT2, Name: filepath.Base(unregWT2), AgentID: "wt-agent", AgentKind: "codex", Source: "hook_recall",
	}))
	must(t, store.RecordDiscoveredWorkspace(ctx, domain.DiscoveredWorkspaceInput{
		WorkspacePath: unregMain2, Name: filepath.Base(unregMain2), AgentID: "wt-agent", AgentKind: "codex", Source: "hook_recall",
	}))

	listResp := request(t, srv, http.MethodGet, "/api/discovered-workspaces", "", mgmtHeaders, http.StatusOK)
	var discovered []discoveredWorkspaceView
	must(t, json.Unmarshal(listResp.Body.Bytes(), &discovered))
	canonUnregMain := domain.CanonicalWorkspacePath(unregMain)
	canonUnregMain2 := domain.CanonicalWorkspacePath(unregMain2)
	canonWT := domain.CanonicalWorkspacePath(wtDir)
	canonUnregWT := domain.CanonicalWorkspacePath(unregWT)
	canonUnregWT2 := domain.CanonicalWorkspacePath(unregWT2)
	foundUnregMain := false
	unregMain2Count := 0
	for _, row := range discovered {
		c := domain.CanonicalWorkspacePath(row.Path)
		if c == canonWT {
			t.Fatalf("managed project's worktree %q must be hidden from discovered workspaces: %+v", wtDir, discovered)
		}
		if c == canonUnregWT || c == canonUnregWT2 {
			t.Fatalf("unregistered worktree %q should merge to main repo, not appear directly: %+v", row.Path, discovered)
		}
		if c == canonUnregMain {
			foundUnregMain = true
		}
		if c == canonUnregMain2 {
			unregMain2Count++
			if row.Name != filepath.Base(unregMain2) {
				t.Fatalf("merged discovered workspace Name = %q, want %q", row.Name, filepath.Base(unregMain2))
			}
		}
	}
	if !foundUnregMain {
		t.Fatalf("expected unregistered main repo %q in discovered workspaces, got %+v", canonUnregMain, discovered)
	}
	if unregMain2Count != 1 {
		t.Fatalf("expected legacy pending worktree + main repo to deduplicate to 1 entry for %q, got %d in %+v", canonUnregMain2, unregMain2Count, discovered)
	}

	// 6. Anchor adoption: absolute file path inside linked worktree resolves to main repo relative path.
	wtFile := filepath.Join(wtDir, "internal", "svc", "svc.go")
	if rel := adoptionRelPath(wtFile, []string{mainRepo}); rel != "internal/svc/svc.go" {
		t.Fatalf("adoptionRelPath(worktree file) = %q, want %q", rel, "internal/svc/svc.go")
	}
}

func TestDiscoveredWorkspacesWorktreeAndExcludedPathFiltering(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available in PATH")
	}
	const agentToken = "worktree-filter-agent-token-0123456789"
	const mgmtToken = "worktree-filter-mgmt-token-0123456789"

	home, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	ctx := t.Context()

	store, err := domain.OpenUnifiedStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	must(t, err)
	t.Cleanup(func() { _ = store.Close() })

	must(t, store.ConnectAgent(ctx, domain.Agent{
		ID: "antigravity-agent", Kind: "antigravity", Name: "Antigravity", PrincipalID: "user-ag",
	}))

	initRepo := func(dir string) {
		t.Helper()
		must(t, os.MkdirAll(filepath.Join(dir, "pkg", "api"), 0o755))
		must(t, os.WriteFile(filepath.Join(dir, "pkg", "api", "api.go"), []byte("package api\n"), 0o644))
		runGitGatewayTest(t, dir, "init")
		runGitGatewayTest(t, dir, "add", ".")
		runGitGatewayTest(t, dir, "commit", "-m", "initial")
	}

	// 1. Registered main repo with an active worktree under ~/.gemini/antigravity/worktrees/...
	regMain := filepath.Join(home, "work", "registered-app")
	initRepo(regMain)
	regGeminiWT := filepath.Join(home, ".gemini", "antigravity", "worktrees", "run-reg", "swarm-reg")
	runGitGatewayTest(t, regMain, "worktree", "add", "-b", "wt/reg", regGeminiWT)
	must(t, store.UpsertProject(ctx, domain.Project{
		ID: "proj-reg", DatasetID: "ds-reg", Name: "Registered App", Aliases: []string{regMain}, AutoCapture: true,
	}))

	// 2. Unregistered main repos with active worktrees under ~/.gemini/antigravity/worktrees/... and .worktrees/.
	unregMainGemini := filepath.Join(home, "work", "unreg-gemini-app")
	initRepo(unregMainGemini)
	unregGeminiWT := filepath.Join(home, ".gemini", "antigravity", "worktrees", "run-unreg", "swarm-unreg")
	runGitGatewayTest(t, unregMainGemini, "worktree", "add", "-b", "wt/unreg-gemini", unregGeminiWT)

	unregMainDotWT := filepath.Join(home, "work", "unreg-dotwt-app")
	initRepo(unregMainDotWT)
	unregDotWT := filepath.Join(unregMainDotWT, ".worktrees", "feature-x")
	runGitGatewayTest(t, unregMainDotWT, "worktree", "add", "-b", "wt/unreg-dotwt", unregDotWT)

	// 3. Orphan/dangling worktree OUTSIDE .gemini/worktrees (its main .git/worktrees/<name> is deleted).
	orphanParent := filepath.Join(home, "work", "orphan-parent")
	initRepo(orphanParent)
	orphanWT := filepath.Join(home, "work", "orphan-checkout")
	runGitGatewayTest(t, orphanParent, "worktree", "add", "-b", "wt/orphan", orphanWT)
	orphanDotGit, err := os.ReadFile(filepath.Join(orphanWT, ".git"))
	must(t, err)
	orphanMetaDir := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(orphanDotGit)), "gitdir:"))
	must(t, os.RemoveAll(orphanMetaDir))

	// 4. Excluded host-internal/temporary directories:
	// - Full git clone under ~/.gemini/antigravity/worktrees/...
	geminiClone := filepath.Join(home, ".gemini", "antigravity", "worktrees", "run-clone", "swarm-clone")
	initRepo(geminiClone)
	// - Empty shell containing only .local/ under ~/.gemini/antigravity/worktrees/...
	geminiEmptyShell := filepath.Join(home, ".gemini", "antigravity", "worktrees", "run-empty", "swarm-shell")
	must(t, os.MkdirAll(filepath.Join(geminiEmptyShell, ".local"), 0o755))
	// - Clones under .worktrees/ and worktrees/
	dotWTClone := filepath.Join(home, "work", ".worktrees", "scratch-clone")
	initRepo(dotWTClone)
	wtDirClone := filepath.Join(home, "work", "worktrees", "scratch-clone-2")
	initRepo(wtDirClone)
	// - Temporary directory outside home ($TMPDIR)
	externalTempDir := filepath.Join(t.TempDir(), "tmp-scratch")
	must(t, os.MkdirAll(externalTempDir, 0o755))
	// - Active worktree whose main repo itself sits in an excluded directory (~/.cache/...)
	excludedMain := filepath.Join(home, ".cache", "excluded-main-repo")
	initRepo(excludedMain)
	wtOfExcludedMain := filepath.Join(home, "work", "wt-of-excluded-main")
	runGitGatewayTest(t, excludedMain, "worktree", "add", "-b", "wt/excluded-main", wtOfExcludedMain)

	// 5. Legitimate git submodule inside an unregistered parent repo.
	submodParent := filepath.Join(home, "work", "submod-parent")
	initRepo(submodParent)
	submodDir := filepath.Join(submodParent, "deps", "valid-submod")
	submodSub := filepath.Join(submodDir, "src")
	submodMeta := filepath.Join(submodParent, ".git", "modules", "valid-submod")
	for _, d := range []string{submodSub, submodMeta} {
		must(t, os.MkdirAll(d, 0o755))
	}
	must(t, os.WriteFile(filepath.Join(submodDir, ".git"), []byte("gitdir: ../../.git/modules/valid-submod\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(submodMeta, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))

	// 6. Forged .git file in a normal directory pointing to an existing worktree metadata dir.
	realRegDotGit, err := os.ReadFile(filepath.Join(regGeminiWT, ".git"))
	must(t, err)
	forgedDir := filepath.Join(home, "work", "forged-wt")
	must(t, os.MkdirAll(forgedDir, 0o755))
	must(t, os.WriteFile(filepath.Join(forgedDir, ".git"), realRegDotGit, 0o644))

	eng := newFakeEngine()
	srv, err := NewServer(Config{
		Store:            store,
		Engine:           eng,
		ManagementToken:  mgmtToken,
		AgentTokens:      map[string]string{"antigravity-agent": agentToken},
		DiscoveryOptions: agents.DiscoveryOptions{Home: home},
	})
	must(t, err)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

	authHeaders := map[string]string{"Authorization": "Bearer " + agentToken}
	mgmtHeaders := map[string]string{"Authorization": "Bearer " + mgmtToken}

	postRecall := func(workspace string) {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{
			"workspace": workspace, "session_id": "sess-filter", "query": "architecture", "channel": "automatic",
		})
		requireCode(t, request(t, srv, http.MethodPost, "/recall", string(payload), authHeaders, http.StatusForbidden), "dataset_read_denied")
	}

	// Trigger write-side rejection for every excluded / broken / managed-worktree path first.
	for _, rejected := range []string{
		regGeminiWT,
		filepath.Join(regGeminiWT, "pkg", "api"),
		orphanWT,
		filepath.Join(orphanWT, "pkg", "api"),
		geminiClone,
		geminiEmptyShell,
		dotWTClone,
		wtDirClone,
		externalTempDir,
		wtOfExcludedMain,
		forgedDir,
	} {
		postRecall(rejected)
	}
	// Direct observer invocation on a managed repo's active worktree under ~/.gemini must also write 0 rows.
	agAgent, err := store.GetAgent(ctx, "antigravity-agent")
	must(t, err)
	srv.ObserveUnassociatedWorkspace(ctx, agAgent, regGeminiWT, "mcp_recall")
	pendingAfterRejected, err := store.ListPendingDiscoveredWorkspaces(ctx, 50)
	must(t, err)
	if len(pendingAfterRejected) != 0 {
		t.Fatalf("expected 0 ops_records rows for rejected/broken/managed-worktree paths, got %+v", pendingAfterRejected)
	}

	// Trigger write-side discovery for valid targets:
	// - active worktree under ~/.gemini/antigravity/worktrees/... for unregistered main repo -> maps to main repo
	postRecall(filepath.Join(unregGeminiWT, "pkg", "api"))
	// - active worktree under .worktrees/ for unregistered main repo -> maps to main repo
	postRecall(filepath.Join(unregDotWT, "pkg", "api"))
	// - valid git submodule -> NOT misclassified as broken worktree
	postRecall(submodSub)

	pendingAfterValid, err := store.ListPendingDiscoveredWorkspaces(ctx, 50)
	must(t, err)
	gotPendingPaths := make(map[string]bool, len(pendingAfterValid))
	for _, row := range pendingAfterValid {
		gotPendingPaths[domain.CanonicalWorkspacePath(row.WorkspacePath)] = true
	}
	wantValidPaths := []string{
		domain.CanonicalWorkspacePath(unregMainGemini),
		domain.CanonicalWorkspacePath(unregMainDotWT),
		domain.CanonicalWorkspacePath(submodDir),
	}
	if len(pendingAfterValid) != len(wantValidPaths) {
		t.Fatalf("ops_records pending rows = %+v, want exactly %v", pendingAfterValid, wantValidPaths)
	}
	for _, want := range wantValidPaths {
		if !gotPendingPaths[want] {
			t.Fatalf("ops_records missing expected path %q in %+v", want, pendingAfterValid)
		}
	}

	// Seed pre-existing historical dirty rows directly into ops_records to verify
	// read-side fallback filtering AND strict read-only behavior of GET /api/discovered-workspaces.
	dirtyRows := []string{
		regGeminiWT,
		orphanWT,
		geminiClone,
		geminiEmptyShell,
		dotWTClone,
		wtDirClone,
		externalTempDir,
		wtOfExcludedMain,
		forgedDir,
		filepath.Join(home, ".gemini", "antigravity", "worktrees", "run-deleted", "already-deleted"),
	}
	for _, dirty := range dirtyRows {
		must(t, store.RecordDiscoveredWorkspace(ctx, domain.DiscoveredWorkspaceInput{
			WorkspacePath: dirty, Name: filepath.Base(dirty), AgentID: "antigravity-agent", AgentKind: "antigravity", Source: "hook_recall",
		}))
	}
	// Also seed a historical pending row pointing directly to the unregistered active worktree under ~/.gemini
	// to verify read-side Step 1 resolves it to main repo and deduplicates with the existing main repo row.
	must(t, store.RecordDiscoveredWorkspace(ctx, domain.DiscoveredWorkspaceInput{
		WorkspacePath: unregGeminiWT, Name: filepath.Base(unregGeminiWT), AgentID: "antigravity-agent", AgentKind: "antigravity", Source: "hook_recall",
	}))

	beforeGET, err := store.ListPendingDiscoveredWorkspaces(ctx, 50)
	must(t, err)

	listResp := request(t, srv, http.MethodGet, "/api/discovered-workspaces", "", mgmtHeaders, http.StatusOK)
	var discovered []discoveredWorkspaceView
	must(t, json.Unmarshal(listResp.Body.Bytes(), &discovered))

	if len(discovered) != len(wantValidPaths) {
		t.Fatalf("GET /api/discovered-workspaces returned %d rows (%+v), want %d (%v)", len(discovered), discovered, len(wantValidPaths), wantValidPaths)
	}
	gotReturned := make(map[string]discoveredWorkspaceView, len(discovered))
	for _, row := range discovered {
		gotReturned[domain.CanonicalWorkspacePath(row.Path)] = row
	}
	for _, want := range wantValidPaths {
		if _, ok := gotReturned[want]; !ok {
			t.Fatalf("GET /api/discovered-workspaces missing %q in %+v", want, discovered)
		}
	}

	// GET /api/discovered-workspaces must be strictly read-only (ops_records untouched).
	afterGET, err := store.ListPendingDiscoveredWorkspaces(ctx, 50)
	must(t, err)
	if len(afterGET) != len(beforeGET) {
		t.Fatalf("GET /api/discovered-workspaces mutated ops_records: before=%d after=%d", len(beforeGET), len(afterGET))
	}
}
