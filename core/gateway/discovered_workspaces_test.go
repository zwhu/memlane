package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/kit/agents"
)

func TestDiscoveredWorkspacesFromHooksAndProjectLink(t *testing.T) {
	const customToken = "custom-discovered-workspace-token"
	root := t.TempDir()
	s, store, _ := testServer(t, func(cfg *Config) {
		cfg.AgentTokens["e2e-codex-agent"] = customToken
		cfg.DiscoveryOptions = agents.DiscoveryOptions{Home: root}
	})
	ctx := t.Context()

	// Seed a non-prefixed agent ID whose authoritative kind is "codex".
	must(t, store.ConnectAgent(ctx, domain.Agent{
		ID: "e2e-codex-agent", Kind: "codex", Name: "E2E Codex Agent",
	}))

	gitRepo := filepath.Join(root, "alpha-service")
	gitSubdir := filepath.Join(gitRepo, "cmd", "api")
	plainProj := filepath.Join(root, "beta-notes")
	goneProj := filepath.Join(root, "temp-gone")
	for _, dir := range []string{filepath.Join(gitRepo, ".git"), gitSubdir, plainProj, goneProj} {
		must(t, os.MkdirAll(dir, 0o755))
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
	must(t, os.RemoveAll(goneProj))

	// 4. Trivial root "/" and explicit unknown project_id must NOT be recorded.
	rootRecall, _ := json.Marshal(map[string]any{"workspace": "/", "query": "x", "channel": "automatic"})
	request(t, s, "POST", "/recall", string(rootRecall), headers, 403)
	explicitUnknown, _ := json.Marshal(map[string]any{"project_id": "missing-id", "workspace": root, "query": "x", "channel": "automatic"})
	request(t, s, "POST", "/recall", string(explicitUnknown), headers, 403)

	// 5. Management GET /api/discovered-workspaces returns alpha-service & beta-notes.
	const route = "/api/discovered-workspaces"
	rows := manageJSON[[]discoveredWorkspaceView](t, s, "GET", route, "", 200)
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

	// 6. Creating a project with alpha-service workspace marks it linked and removes it from pending list.
	createBody, _ := json.Marshal(map[string]any{"name": "Alpha", "workspace": gitRepo})
	manage(t, s, "POST", "/api/projects", string(createBody), 201)

	afterCreate := manageJSON[[]discoveredWorkspaceView](t, s, "GET", "/api/discovered-workspaces", "", 200)
	if len(afterCreate) != 1 || afterCreate[0].Path != filepath.Clean(plainProj) {
		t.Fatalf("after create expected only beta-notes, got %+v", afterCreate)
	}

	// 7. Adding beta-notes as an alias to existing project "p" marks it linked too.
	aliasBody, _ := json.Marshal(map[string]any{"workspace": plainProj})
	manage(t, s, "POST", "/api/projects/p/aliases", string(aliasBody), 200)

	afterAlias := manageJSON[[]discoveredWorkspaceView](t, s, "GET", "/api/discovered-workspaces", "", 200)
	if len(afterAlias) != 0 {
		t.Fatalf("after alias expected empty discovered workspaces, got %+v", afterAlias)
	}
}

type discoveredWorkspaceWaitContext struct {
	context.Context
	onWait func()
}

func (ctx discoveredWorkspaceWaitContext) Done() <-chan struct{} {
	ctx.onWait()
	return ctx.Context.Done()
}

func awaitDiscoveredWorkspaceTestResult[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case result := <-ch:
		return result
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for workspace discovery")
		var zero T
		return zero
	}
}

func TestObserveUnassociatedWorkspaceSerializesWithProjectLink(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	path := filepath.Join(home, "workspace")
	must(t, os.MkdirAll(path, 0o700))
	s, store, _ := testServer(t, func(cfg *Config) {
		cfg.DiscoveryOptions = agents.DiscoveryOptions{Home: home}
	})
	ctx := t.Context()
	agent, err := store.GetAgent(ctx, "agent")
	must(t, err)
	s.ObserveUnassociatedWorkspace(ctx, agent, path, "mcp_remember")
	rows, err := store.ListPendingDiscoveredWorkspaces(ctx, 50)
	must(t, err)
	if len(rows) != 1 || rows[0].WorkspacePath != path {
		t.Fatalf("expected a pending workspace before linking, got %+v", rows)
	}

	checking := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	resume := func() { releaseOnce.Do(func() { close(release) }) }
	defer resume()
	var pauseOnce sync.Once
	observationCtx := discoveredWorkspaceWaitContext{ctx, func() {
		pauseOnce.Do(func() {
			close(checking)
			<-release
		})
	}}
	observed := make(chan struct{})
	go func() {
		defer close(observed)
		s.ObserveUnassociatedWorkspace(observationCtx, agent, path, "mcp_remember")
	}()
	awaitDiscoveredWorkspaceTestResult(t, checking)
	if s.registryMu.TryLock() {
		s.registryMu.Unlock()
		t.Fatal("observer reached the project lookup without holding the registry lock")
	}

	request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/projects", strings.NewReader(fmt.Sprintf(`{"name":"Linked","workspace":%q}`, path)))
	request.Header.Set("Authorization", "Bearer "+testManagement)
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	started, linked := make(chan struct{}), make(chan struct{})
	go func() {
		close(started)
		defer close(linked)
		s.Handler().ServeHTTP(response, request)
	}()
	awaitDiscoveredWorkspaceTestResult(t, started)
	resume()
	awaitDiscoveredWorkspaceTestResult(t, observed)
	awaitDiscoveredWorkspaceTestResult(t, linked)
	if response.Code != http.StatusCreated {
		t.Fatalf("project link returned %d: %s", response.Code, response.Body)
	}
	s.ObserveUnassociatedWorkspace(ctx, agent, path, "mcp_remember")
	rows, err = store.ListPendingDiscoveredWorkspaces(ctx, 50)
	must(t, err)
	if len(rows) != 0 {
		t.Fatalf("linked workspace became pending: %+v", rows)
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
	if history := agents.DiscoverHostWorkspaces(t.Context(), opts); len(history) != 5 {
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

			rows := manageJSON[[]discoveredWorkspaceView](t, s, http.MethodGet, "/api/discovered-workspaces", "", http.StatusOK)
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
			root := filepath.Join(home, fmt.Sprintf("pending-batch-%d", tc.pending))
			must(t, os.MkdirAll(root, 0o700))
			for i := range tc.pending {
				path := filepath.Join(root, fmt.Sprintf("pending-%02d", i))
				must(t, os.Mkdir(path, 0o700))
				must(t, store.RecordDiscoveredWorkspace(t.Context(), domain.DiscoveredWorkspaceInput{
					WorkspacePath: path, Source: "hook_recall",
				}))
			}
			rows := manageJSON[[]discoveredWorkspaceView](t, s, http.MethodGet, "/api/discovered-workspaces", "", http.StatusOK)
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

func TestDiscoveredWorkspacesScansActiveRegisteredProfiles(t *testing.T) {
	home := t.TempDir()
	s, store, _ := testServer(t, func(cfg *Config) {
		cfg.DiscoverHostWorkspaces = true
		cfg.DiscoveryOptions = agents.DiscoveryOptions{Home: home, Environ: func(string) string { return "" }}
	})
	seed := func(profile, kind, name string) string {
		path := filepath.Join(home, name)
		must(t, os.Mkdir(path, 0o700))
		var relative, record string
		switch kind {
		case agents.HostCodex:
			relative = "sessions/2025/12/03/session.jsonl"
			record = fmt.Sprintf(`{"type":"session_meta","payload":{"cwd":%q}}`, path)
		case agents.HostClaudeCode:
			relative = "projects/project/session.jsonl"
			record = fmt.Sprintf(`{"cwd":%q}`, path)
		case agents.HostPi:
			relative = "sessions/project/session.jsonl"
			record = fmt.Sprintf(`{"type":"session","cwd":%q}`, path)
		}
		file := filepath.Join(profile, relative)
		must(t, os.MkdirAll(filepath.Dir(file), 0o700))
		must(t, os.WriteFile(file, []byte(record+"\n"), 0o600))
		return path
	}
	want := map[string]string{
		seed(filepath.Join(home, ".claude"), agents.HostClaudeCode, "default-claude"): agents.HostClaudeCode,
	}
	for _, kind := range []string{agents.HostCodex, agents.HostClaudeCode, agents.HostPi} {
		profile := filepath.Join(home, "profile-"+kind)
		want[seed(profile, kind, "workspace-"+kind)] = kind
		must(t, store.UpsertAgent(t.Context(), domain.Agent{
			ID: "custom-" + kind, Kind: " " + kind + " ", Name: kind, HostProfile: " " + profile + " ", RetiredAt: " ",
		}))
	}
	for _, agent := range []domain.Agent{
		{ID: "archived", Name: "Archived", Kind: agents.HostCodex, Archived: true},
		{ID: "retired", Name: "Retired", Kind: agents.HostPi, RetiredAt: "2025-12-03T00:00:00Z"},
	} {
		agent.HostProfile = filepath.Join(home, "profile-"+agent.ID)
		seed(agent.HostProfile, agent.Kind, "workspace-"+agent.ID)
		must(t, store.UpsertAgent(t.Context(), agent))
	}
	rows := manageJSON[[]discoveredWorkspaceView](t, s, http.MethodGet, "/api/discovered-workspaces", "", http.StatusOK)
	if len(rows) != len(want) {
		t.Fatalf("got %+v, want host-history paths %+v", rows, want)
	}
	for _, row := range rows {
		if kind := want[row.Path]; kind == "" || row.AgentKind != kind || row.LastSource != "host_history" {
			t.Fatalf("unexpected host-history row %+v", row)
		}
	}
}

func TestDiscoveredWorkspacesManagedAliasesAndSeenUseDirectoryIdentity(t *testing.T) {
	for _, symlinks := range []bool{true, false} {
		t.Run(fmt.Sprintf("symlinks=%t", symlinks), func(t *testing.T) {
			home := t.TempDir()
			s, store, _ := testServer(t, func(cfg *Config) {
				cfg.DiscoverHostWorkspaces = true
				cfg.DiscoveryOptions = agents.DiscoveryOptions{Home: home, Kinds: []string{agents.HostClaudeCode}, Environ: func(string) string { return "" }}
			})
			managed := filepath.Join(home, "Work", "Repo")
			free := filepath.Join(home, "Work", "Free")
			must(t, os.MkdirAll(filepath.Join(managed, "child"), 0o700))
			must(t, os.Mkdir(free, 0o700))
			managedVariant, freeVariant := filepath.Join(home, "work", "repo"), filepath.Join(home, "work", "free")
			if symlinks {
				managedVariant, freeVariant = filepath.Join(home, "managed-alias"), filepath.Join(home, "free-alias")
				must(t, os.Symlink(managed, managedVariant))
				must(t, os.Symlink(free, freeVariant))
			} else {
				must(t, os.MkdirAll(filepath.Join(managedVariant, "child"), 0o700))
				must(t, os.MkdirAll(freeVariant, 0o700))
			}
			child := filepath.Join(managedVariant, "child")
			must(t, store.UpsertProject(t.Context(), domain.Project{
				ID: "managed", Name: "Managed", DatasetID: "managed-ds", Aliases: []string{managed},
			}))
			for _, path := range []string{managedVariant, free, freeVariant} {
				must(t, store.RecordDiscoveredWorkspace(t.Context(), domain.DiscoveredWorkspaceInput{
					WorkspacePath: path, Source: "hook_recall",
				}))
			}
			config, err := json.Marshal(map[string]any{"projects": map[string]any{child: nil, freeVariant: nil}})
			must(t, err)
			must(t, os.WriteFile(filepath.Join(home, ".claude.json"), config, 0o600))
			rows := manageJSON[[]discoveredWorkspaceView](t, s, http.MethodGet, "/api/discovered-workspaces", "", http.StatusOK)

			managedInfo, err := os.Stat(managed)
			must(t, err)
			variantInfo, err := os.Stat(managedVariant)
			must(t, err)
			if os.SameFile(managedInfo, variantInfo) {
				if len(rows) != 1 || (rows[0].Path != free && rows[0].Path != freeVariant) || rows[0].LastSource != "hook_recall" {
					t.Fatalf("expected a single observation of the unmanaged directory, got %+v", rows)
				}
				return
			}
			var got []string
			for _, row := range rows {
				got = append(got, row.Path)
			}
			slices.Sort(got)
			want := []string{free, freeVariant, managedVariant, child}
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Fatalf("case-sensitive aliases returned %q, want %q", got, want)
			}
		})
	}
}

func TestDiscoveredWorkspacesFiltersManagedProjectsBeforeHostLimit(t *testing.T) {
	home := t.TempDir()
	s, store, _ := testServer(t, func(cfg *Config) {
		cfg.DiscoverHostWorkspaces = true
		cfg.DiscoveryOptions = agents.DiscoveryOptions{Home: home, Kinds: []string{agents.HostClaudeCode}, Environ: func(string) string { return "" }}
	})
	projects := make(map[string]struct{}, 35)
	var want []string
	for i := range 35 {
		name := fmt.Sprintf("history-%02d", i)
		path := filepath.Join(home, name)
		must(t, os.Mkdir(path, 0o700))
		projects[path] = struct{}{}
		if i < 30 {
			must(t, store.UpsertProject(t.Context(), domain.Project{ID: name, Name: name, DatasetID: name, Aliases: []string{path}}))
		} else {
			want = append(want, path)
		}
	}
	config, err := json.Marshal(map[string]any{"projects": projects})
	must(t, err)
	must(t, os.WriteFile(filepath.Join(home, ".claude.json"), config, 0o600))
	rows := manageJSON[[]discoveredWorkspaceView](t, s, http.MethodGet, "/api/discovered-workspaces", "", http.StatusOK)
	var got []string
	for _, row := range rows {
		got = append(got, row.Path)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("host history after filtering the first 30 entries = %q, want %q", got, want)
	}
}

func TestWorkspaceHistoryFlightsShareScanAcrossCallerCancellation(t *testing.T) {
	s := &Server{}
	want := []agents.HostWorkspace{{Path: "/workspace"}}
	var scans atomic.Int32
	started := make(chan context.Context, 2)
	release := make(chan struct{})
	var once sync.Once
	finish := func() { once.Do(func() { close(release) }) }
	defer finish()
	scan := func(ctx context.Context) []agents.HostWorkspace {
		scans.Add(1)
		started <- ctx
		select {
		case <-release:
			return want
		case <-ctx.Done():
			return nil
		}
	}
	firstCtx, cancelFirst := context.WithCancel(t.Context())
	defer cancelFirst()
	first := make(chan []agents.HostWorkspace, 1)
	go func() { first <- s.workspaceHistory.run(firstCtx, "same", scan) }()
	scanCtx := awaitDiscoveredWorkspaceTestResult(t, started)
	if _, bounded := scanCtx.Deadline(); !bounded {
		t.Fatal("shared scan has no deadline")
	}

	joined := make(chan struct{})
	liveCtx := discoveredWorkspaceWaitContext{t.Context(), func() { close(joined) }}
	live := make(chan []agents.HostWorkspace, 1)
	go func() { live <- s.workspaceHistory.run(liveCtx, "same", scan) }()
	awaitDiscoveredWorkspaceTestResult(t, joined)
	cancelFirst()
	if got := awaitDiscoveredWorkspaceTestResult(t, first); got != nil || scanCtx.Err() != nil {
		t.Fatalf("cancelled caller returned %+v, shared scan error %v", got, scanCtx.Err())
	}
	otherCtx, cancelOther := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelOther()
	other := []agents.HostWorkspace{{Path: "/other-workspace"}}
	if got := s.workspaceHistory.run(otherCtx, "different", func(context.Context) []agents.HostWorkspace { return other }); !slices.Equal(got, other) {
		t.Fatalf("different scan key returned %+v, want %+v", got, other)
	}
	finish()
	if got := awaitDiscoveredWorkspaceTestResult(t, live); !slices.Equal(got, want) || scans.Load() != 1 {
		t.Fatalf("live caller got %+v across %d scans, want %+v from one scan", got, scans.Load(), want)
	}
	if got := s.workspaceHistory.run(t.Context(), "same", scan); !slices.Equal(got, want) || scans.Load() != 2 {
		t.Fatalf("sequential caller got %+v across %d scans, want %+v from a fresh scan", got, scans.Load(), want)
	}
}

func TestWorkspaceHistoryFlightsReleaseWaitersAtDeadline(t *testing.T) {
	flights := workspaceHistoryFlights{timeout: 50 * time.Millisecond}
	const key = "same"
	want := []agents.HostWorkspace{{Path: "/workspace"}}
	var scans atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	scan := func(context.Context) []agents.HostWorkspace {
		if scans.Add(1) == 1 {
			close(started)
		}
		<-release
		return want
	}

	first := make(chan []agents.HostWorkspace, 1)
	go func() { first <- flights.run(t.Context(), key, scan) }()
	awaitDiscoveredWorkspaceTestResult(t, started)
	joined := make(chan struct{})
	joinCtx := discoveredWorkspaceWaitContext{t.Context(), func() { close(joined) }}
	second := make(chan []agents.HostWorkspace, 1)
	go func() { second <- flights.run(joinCtx, key, scan) }()
	awaitDiscoveredWorkspaceTestResult(t, joined)
	if got := awaitDiscoveredWorkspaceTestResult(t, first); got != nil {
		t.Fatalf("first waiter returned %+v, want nil", got)
	}
	if got := awaitDiscoveredWorkspaceTestResult(t, second); got != nil {
		t.Fatalf("joining waiter returned %+v, want nil", got)
	}

	flights.mu.Lock()
	expired := flights.calls[key]
	flights.mu.Unlock()
	if expired == nil {
		t.Fatal("expired flight was removed while its scan was still blocked")
	}
	select {
	case <-expired.deadline:
	default:
		t.Fatal("waiters returned before the shared deadline")
	}
	late := make(chan []agents.HostWorkspace, 1)
	go func() { late <- flights.run(t.Context(), key, scan) }()
	if got := awaitDiscoveredWorkspaceTestResult(t, late); got != nil || scans.Load() != 1 {
		t.Fatalf("late waiter returned %+v across %d scans, want nil with only one scan", got, scans.Load())
	}
	unblock()
	awaitDiscoveredWorkspaceTestResult(t, expired.done)
	if got := flights.run(t.Context(), key, scan); !slices.Equal(got, want) || scans.Load() != 2 {
		t.Fatalf("subsequent waiter returned %+v across %d scans, want %+v from a fresh scan", got, scans.Load(), want)
	}
}
