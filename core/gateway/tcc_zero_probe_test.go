package gateway

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/wire"
	"github.com/zwhu/memlane/kit/agents"
	_ "modernc.org/sqlite"
)

func TestGatewayZeroTCCProbesAcrossBackfillDiscoveryAdoptionAndTitles(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS TCC probe test runs on darwin")
	}
	ctx := t.Context()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	restoreHome := agents.SetUserHomeDirForTest(home)
	defer restoreHome()

	workRepo := filepath.Join(home, "work", "app")
	docCodex := filepath.Join(home, "Documents", "Codex")
	docOther := filepath.Join(home, "Documents", "secret")
	for _, d := range []string{workRepo, docCodex, docOther} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Seed Codex state_5.sqlite with a thread in ~/Documents/Codex.
	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stateDB, err := sql.Open("sqlite", filepath.Join(codexDir, "state_5.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stateDB.Exec(`CREATE TABLE threads (id TEXT PRIMARY KEY, name TEXT, cwd TEXT, title TEXT, updated_at INTEGER)`); err != nil {
		t.Fatal(err)
	}
	if _, err := stateDB.Exec(`INSERT INTO threads VALUES ('thr-doc', 'Doc Native Name', ?, 'Doc Thread Title', 1765000000)`, docCodex); err != nil {
		t.Fatal(err)
	}
	if _, err := stateDB.Exec(`INSERT INTO threads VALUES ('thr-work', 'Work Native Name', ?, 'Work Thread Title', 1765000001)`, workRepo); err != nil {
		t.Fatal(err)
	}
	_ = stateDB.Close()

	// Seed Codex session files (one in ~/Documents/Codex, one in ~/work/app that read ~/Documents/secret/a.md).
	codexDay := filepath.Join(codexDir, "sessions", "2026", "12", "16")
	if err := os.MkdirAll(codexDay, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexDay, "rollout-2026-12-16T00-00-01-thr-doc.jsonl"),
		[]byte(`{"timestamp":"2026-12-16T00:00:01Z","type":"session_meta","payload":{"id":"thr-doc","cwd":"`+docCodex+`"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexDay, "rollout-2026-12-16T00-00-02-thr-work.jsonl"),
		[]byte(`{"timestamp":"2026-12-16T00:00:02Z","type":"session_meta","payload":{"id":"thr-work","cwd":"`+workRepo+`"}}`+"\n"+
			`{"timestamp":"2026-12-16T00:00:03Z","type":"response_item","payload":{"type":"function_call","name":"exec_command","call_id":"c1","arguments":"{\"cmd\":\"cat `+filepath.Join(docOther, "a.md")+`\"}"}}`+"\n"+
			`{"timestamp":"2026-12-16T00:00:04Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c1","output":"Exit code: 0\nhello"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	store, err := domain.OpenStore(filepath.Join(home, "memlane.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := store.UpsertProject(ctx, domain.Project{
		ID:        "proj-work",
		DatasetID: "ds-work",
		Name:      "Work App",
		Aliases:   []string{workRepo},
	}, 0); err != nil {
		t.Fatal(err)
	}
	// Seed an active session so runLocalTranscriptReadPathsBackfillOnce executes full ScanSources + parse.
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO sessions(dataset_id,project_id,session_id,agent_id,user_id,title,status,updated_at)
			 VALUES('ds-work','proj-work','thr-work','codex','user-1','Work','active','2026-12-16T00:00:00Z')`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// Seed dirty pending discovered_workspace row in ~/Documents/secret.
	if err := store.RecordDiscoveredWorkspace(ctx, domain.DiscoveredWorkspaceInput{
		WorkspacePath: docOther,
		Name:          "secret",
		AgentID:       "codex",
		AgentKind:     "codex",
		Source:        "hook_403",
	}); err != nil {
		t.Fatal(err)
	}

	srv, err := NewServer(Config{
		Store:                  store,
		Engine:                 &fakeEngine{},
		ManagementToken:        "012345678901234567890123",
		DiscoverHostWorkspaces: true,
		DiscoveryOptions: agents.DiscoveryOptions{
			Home:    home,
			Environ: func(string) string { return "" },
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	var (
		mu        sync.Mutex
		tccProbes []string
	)
	restoreProbe := agents.SetPathProbeObserverForTest(func(op, path string) {
		if agents.IsTCCProtectedUserPath(path, home) {
			mu.Lock()
			tccProbes = append(tccProbes, op+":"+path)
			mu.Unlock()
		}
	})
	defer restoreProbe()

	// 0. Startup local transcript read_paths backfill scanning ~/Documents/Codex + reading ~/Documents/secret/a.md.
	if _, err := srv.runLocalTranscriptReadPathsBackfillOnce(ctx); err != nil {
		t.Fatalf("runLocalTranscriptReadPathsBackfillOnce: %v", err)
	}

	// 1. GET /api/discovered-workspaces with dirty ~/Documents row + Codex state_5.sqlite ~/Documents/Codex.
	req := httptest.NewRequest(http.MethodGet, "/api/discovered-workspaces", nil)
	req.Header.Set("Authorization", "Bearer 012345678901234567890123")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/discovered-workspaces status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var discovered []discoveredWorkspaceView
	if err := json.Unmarshal(rec.Body.Bytes(), &discovered); err != nil {
		t.Fatalf("decode discovered: %v", err)
	}
	for _, row := range discovered {
		if agents.IsTCCProtectedUserPath(row.Path, home) {
			t.Fatalf("unexpected TCC path returned by /api/discovered-workspaces: %+v", row)
		}
	}

	// 2. adoptionRelPath with aliases == nil and non-TCC aliases.
	if got := adoptionRelPath(filepath.Join(docOther, "a.md"), nil); got != "" {
		t.Fatalf("adoptionRelPath(abs, nil) = %q, want empty", got)
	}
	if got := adoptionRelPath(filepath.Join(docOther, "a.md"), []string{workRepo}); got != "" {
		t.Fatalf("adoptionRelPath(unmanaged TCC, workRepo) = %q, want empty", got)
	}

	// 3. codexThreadNames scanning state_5.sqlite with ~/Documents/Codex + ~/work/app threads:
	// positively verify thr-work resolves while thr-doc is skipped with zero TCC probes.
	names := codexThreadNames(ctx, store.Reader(), map[string][]string{agents.HostCodex: {"thr-doc", "thr-work"}}, "", srv.cfg.DiscoveryOptions)
	wantKey := codexThreadKey{Dataset: domain.CatalogIdentityKey("ds-work"), Agent: agents.HostCodex, ID: "thr-work"}
	if got := names[wantKey]; got != "Work Native Name" {
		t.Fatalf("codexThreadNames[%+v] = %q, want %q (all=%+v)", wantKey, got, "Work Native Name", names)
	}
	for k := range names {
		if k.ID == "thr-doc" {
			t.Fatalf("unexpected ~/Documents/Codex thread returned by codexThreadNames: %+v", names)
		}
	}

	// 4. classifyUnmatchedHistoryWorkspace on deleted ~/Documents path.
	wsFilter := agents.NewWorkspacePathFilter(home)
	_, _, _, _, valid := classifyUnmatchedHistoryWorkspace(ctx, store, map[string]domain.Project{
		"proj-work": {ID: "proj-work", DatasetID: "ds-work", Aliases: []string{workRepo}},
	}, filepath.Join(home, "Documents", "deleted-repo", "sub"), wsFilter)
	if valid {
		t.Fatal("expected deleted Documents path not reported as valid unmatched workspace")
	}

	if len(tccProbes) > 0 {
		t.Fatalf("expected ZERO TCC probes across gateway paths, got: %v", tccProbes)
	}

	// 5. Managed project inside ~/Documents/my-repo: adoptionRelPath works normally.
	docManaged := filepath.Join(home, "Documents", "my-repo")
	if err := os.MkdirAll(docManaged, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := adoptionRelPath(filepath.Join(docManaged, "docs", "spec.md"), []string{docManaged}); got != "docs/spec.md" {
		t.Fatalf("managed Documents adoptionRelPath = %q, want docs/spec.md", got)
	}
}

func TestScanHistoryImportsExplicitDiscoveryHomeZeroTCCProbes(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS TCC probe test runs on darwin")
	}
	ctx := t.Context()
	// Intentionally do NOT call SetUserHomeDirForTest so Discovery.Home differs
	// from process $HOME, verifying matchHistoryWorkspaceProject uses wsFilter.Home().
	customHome, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	workRepo := filepath.Join(customHome, "work", "app")
	docOther := filepath.Join(customHome, "Documents", "unmanaged-repo")
	for _, d := range []string{workRepo, docOther} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	codexDay := filepath.Join(customHome, ".codex", "sessions", "2026", "12", "16")
	if err := os.MkdirAll(codexDay, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexDay, "rollout-2026-12-16T00-00-01-doc.jsonl"),
		[]byte(`{"timestamp":"2026-12-16T00:00:01Z","type":"session_meta","payload":{"id":"hist-doc","cwd":"`+docOther+`"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	store, err := domain.OpenStore(filepath.Join(customHome, "memlane.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.UpsertProject(ctx, domain.Project{
		ID:        "proj-work",
		DatasetID: "ds-work",
		Name:      "Work App",
		Aliases:   []string{workRepo},
	}, 0); err != nil {
		t.Fatal(err)
	}

	var (
		mu        sync.Mutex
		tccProbes []string
	)
	restoreProbe := agents.SetPathProbeObserverForTest(func(op, path string) {
		if agents.IsTCCProtectedUserPath(path, customHome) {
			mu.Lock()
			tccProbes = append(tccProbes, op+":"+path)
			mu.Unlock()
		}
	})
	defer restoreProbe()

	if _, err := ScanHistoryImports(ctx, HistoryImportOptions{
		Store: store,
		Discovery: agents.DiscoveryOptions{
			Home:    customHome,
			Environ: func(string) string { return "" },
		},
	}, wire.HistoryImportScanRequest{}); err != nil {
		t.Fatalf("ScanHistoryImports: %v", err)
	}
	if len(tccProbes) > 0 {
		t.Fatalf("expected ZERO TCC probes under explicit Discovery.Home, got: %v", tccProbes)
	}
}
