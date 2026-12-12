package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/gateway/mcp"
	"github.com/zwhu/memlane/core/wire"
	"github.com/zwhu/memlane/kit/agents"
)

func writeHistoryTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func doHistoryManage(t *testing.T, srv *Server, token, method, target, body string, wantCode int) *httptest.ResponseRecorder {
	t.Helper()
	var reader *strings.Reader
	if body != "" {
		reader = strings.NewReader(body)
	} else {
		reader = strings.NewReader("")
	}
	req := httptest.NewRequest(method, target, reader)
	req.Header.Set("Authorization", "Bearer "+token)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != wantCode {
		t.Fatalf("%s %s: got %d want %d (%s)", method, target, rec.Code, wantCode, rec.Body.String())
	}
	return rec
}

func TestHistoryImportsGatewayControlPlaneAndSideEffectGuards(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	projectDir := filepath.Join(home, "work", "memlane-repo")
	unmatchedDir := filepath.Join(home, "work", "unlinked-tool")
	if err := os.MkdirAll(projectDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(unmatchedDir, 0o700); err != nil {
		t.Fatal(err)
	}

	const (
		codexSessID = "11111111-1111-4111-8111-111111111111"
		claudeSess  = "claude-hist-1"
	)

	// 1. Codex transcript with 1 valid turn, 1 secret-bearing turn (must be privacy-filtered), and state_1.sqlite title.
	codexRollout := filepath.Join(home, ".codex", "sessions", "2026", "12", "11", "rollout-"+codexSessID+".jsonl")
	writeHistoryTestFile(t, codexRollout, strings.Join([]string{
		`{"type":"session_meta","timestamp":"2026-12-11T09:00:00Z","payload":{"id":"` + codexSessID + `","cwd":"` + projectDir + `","thread_source":"user"}}`,
		`{"timestamp":"2026-12-11T09:01:00Z","type":"event_msg","payload":{"type":"user_message","turn_id":"c-turn-1","message":"How do we configure SQLite WAL?"}}`,
		`{"timestamp":"2026-12-11T09:01:05Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"c-turn-1","last_agent_message":"Set PRAGMA journal_size_limit=4194304 in OpenPrivateSQLite."}}`,
		`{"timestamp":"2026-12-11T09:02:00Z","type":"event_msg","payload":{"type":"user_message","turn_id":"c-turn-secret","message":"Use sk-proj-abcdefghijklmnopqrstuvwxyz123456"}}`,
		`{"timestamp":"2026-12-11T09:02:02Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"c-turn-secret","last_agent_message":"Never store secrets."}}`,
	}, "\n")+"\n")

	codexDB, err := sql.Open("sqlite", filepath.Join(home, ".codex", "state_1.sqlite"))
	must(t, err)
	_, err = codexDB.Exec(`CREATE TABLE threads(id TEXT PRIMARY KEY, name TEXT, cwd TEXT);
		INSERT INTO threads VALUES (?, 'WAL 尺寸限制配置', ?);`, codexSessID, projectDir)
	must(t, err)
	must(t, codexDB.Close())

	// 2. Claude Code transcript (unregistered agent in DB) + unmatched workspace transcript.
	claudePath := filepath.Join(home, ".claude", "projects", "-work-memlane-repo", claudeSess+".jsonl")
	writeHistoryTestFile(t, claudePath, strings.Join([]string{
		`{"type":"user","uuid":"u-c1","sessionId":"` + claudeSess + `","cwd":"` + projectDir + `","timestamp":"2026-12-11T10:00:00Z","message":{"role":"user","content":"Verify zero LLM distillation during history import"}}`,
		`{"type":"assistant","uuid":"a-c1","timestamp":"2026-12-11T10:00:04Z","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"All imported records use delivery_purpose=archive_only and extract_phase=not_required."}]}}`,
	}, "\n")+"\n")

	unmatchedClaudePath := filepath.Join(home, ".claude", "projects", "-work-unlinked-tool", "unlinked-sess.jsonl")
	writeHistoryTestFile(t, unmatchedClaudePath, strings.Join([]string{
		`{"type":"user","uuid":"u-un1","sessionId":"unlinked-sess","cwd":"` + unmatchedDir + `","timestamp":"2026-12-11T11:00:00Z","message":{"role":"user","content":"Unlinked project prompt"}}`,
		`{"type":"assistant","uuid":"a-un1","timestamp":"2026-12-11T11:00:02Z","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"Unlinked project reply."}]}}`,
	}, "\n")+"\n")

	storePath := filepath.Join(t.TempDir(), "memlane.sqlite3")
	store, err := domain.OpenStore(storePath)
	must(t, err)
	t.Cleanup(func() { _ = store.Close() })

	must(t, store.UpsertProject(ctx, domain.Project{
		ID: "proj-hist", Name: "MemlaneRepo", DatasetID: "ds-hist", AutoCapture: false, Aliases: []string{projectDir},
	}))
	_, err = store.EnsureProtectedProfileDataset(ctx)
	must(t, err)

	// Register "codex" agent (waiting for its first live hook session) and an MCP reader agent.
	codexProfileDir := filepath.Join(home, ".codex")
	codexKeyFile := filepath.Join(home, "codex.key")
	const codexTok = "codex-live-agent-token-0123456789"
	writeHistoryTestFile(t, codexKeyFile, codexTok)
	must(t, store.UpsertAgent(ctx, domain.Agent{
		ID:            "codex",
		Name:          "Codex",
		Kind:          agents.HostCodex,
		HostProfile:   codexProfileDir,
		KeyFile:       codexKeyFile,
		DefaultAccess: domain.AccessMaintain,
	}))
	const readerTok = "mcp-reader-agent-token-0123456789"
	must(t, store.ConnectAgent(ctx, domain.Agent{ID: "mcp-reader", Name: "Reader", Kind: agents.HostPi}))
	readAccess := domain.AccessRead
	must(t, store.SetACLOverride(ctx, domain.ACLOverride{
		TargetKind: "project", TargetID: "proj-hist", AgentID: "mcp-reader", Access: &readAccess,
	}))

	// Seed an orphaned 'running' run receipt to verify RecoverStaleHistoryImports transitions it to 'interrupted'.
	_, err = store.SaveHistoryImportRun(ctx, domain.HistoryImportRun{
		RunID:   "orphan-run-1",
		ScopeID: "global",
		Status:  domain.HistoryStatusRunning,
		Phase:   "importing",
	})
	must(t, err)

	eng := &fakeEngine{}
	mcpSrv, err := mcp.NewServer(mcp.Config{Store: store, Engine: eng})
	must(t, err)

	const mgmtTok = "history-gateway-management-token-012345"
	srv, err := NewServer(Config{
		Store:           store,
		Engine:          eng,
		MCPHandler:      mcpSrv.Handler(),
		ManagementToken: mgmtTok,
		AgentTokens:     map[string]string{"codex": codexTok, "mcp-reader": readerTok},
		DiscoveryOptions: agents.DiscoveryOptions{
			Home:     home,
			AppDirs:  []string{},
			LookPath: func(string) (string, error) { return "", os.ErrNotExist },
			Environ:  func(string) string { return "" },
		},
	})
	must(t, err)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

	// Auth & input validation checks.
	unauthReq := httptest.NewRequest(http.MethodPost, "/api/history-imports/scan", strings.NewReader(`{}`))
	unauthReq.Header.Set("Content-Type", "application/json")
	unauthRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated scan status = %d, want 401", unauthRec.Code)
	}

	doHistoryManage(t, srv, mgmtTok, http.MethodPost, "/api/history-imports/scan", `{"agent_kinds":["cursor"]}`, http.StatusBadRequest)
	doHistoryManage(t, srv, mgmtTok, http.MethodPost, "/api/history-imports/scan", `{"project_id":"ml-user-profiles"}`, http.StatusForbidden)

	// Read-only Scan: must report matched & unmatched counts with ZERO database writes.
	scanRec := doHistoryManage(t, srv, mgmtTok, http.MethodPost, "/api/history-imports/scan", `{}`, http.StatusOK)
	var scanResp wire.HistoryImportScanResponse
	must(t, json.Unmarshal(scanRec.Body.Bytes(), &scanResp))
	if len(scanResp.MatchedProjects) != 1 || scanResp.MatchedProjects[0].ProjectID != "proj-hist" ||
		scanResp.MatchedProjects[0].NewSessions != 2 || scanResp.MatchedProjects[0].NewQACount != 2 ||
		scanResp.MatchedProjects[0].FilteredCount != 1 {
		t.Fatalf("unexpected scan preview: %+v", scanResp)
	}
	if len(scanResp.UnmatchedWorkspaces) != 1 || scanResp.UnmatchedWorkspaces[0].SessionCount != 1 {
		t.Fatalf("unexpected unmatched workspaces preview: %+v", scanResp.UnmatchedWorkspaces)
	}
	var msgCountAfterScan int
	must(t, store.Reader().QueryRowContext(ctx, `SELECT count(*) FROM messages`).Scan(&msgCountAfterScan))
	if msgCountAfterScan != 0 {
		t.Fatalf("scan wrote %d messages, want 0", msgCountAfterScan)
	}

	// Single-flight 409 check while historyImportMu is held.
	srv.historyImportMu.Lock()
	var conflictWG sync.WaitGroup
	conflictWG.Add(1)
	go func() {
		defer conflictWG.Done()
		doHistoryManage(t, srv, mgmtTok, http.MethodPost, "/api/history-imports", `{}`, http.StatusConflict)
	}()
	conflictWG.Wait()
	srv.historyImportMu.Unlock()

	// Execute import with DiscoverWorkspaces=true.
	sinceOnboarding := time.Now().UTC().Add(-1 * time.Minute)
	runRec := doHistoryManage(t, srv, mgmtTok, http.MethodPost, "/api/history-imports", `{"discover_workspaces":true}`, http.StatusOK)
	var runResp wire.HistoryImportRunResponse
	must(t, json.Unmarshal(runRec.Body.Bytes(), &runResp))
	if runResp.Run.Status != domain.HistoryStatusSucceeded || runResp.Run.SessionsTouched != 2 ||
		runResp.Run.ImportedQACount != 2 || runResp.Run.FilteredCount != 1 || runResp.Run.DiscoveredRecordedCount != 1 {
		t.Fatalf("unexpected import run response: %+v", runResp.Run)
	}

	// Orphaned run must now be 'interrupted'.
	orphanRun, err := store.GetHistoryImportRun(ctx, "orphan-run-1")
	must(t, err)
	if orphanRun.Status != domain.HistoryStatusInterrupted {
		t.Fatalf("orphan run status = %q, want interrupted", orphanRun.Status)
	}

	// Unlinked workspace must NOT be auto-created as a project, only recorded in discovered_workspaces with source=host_history.
	projects, err := store.ListProjects(ctx)
	must(t, err)
	if len(projects) != 1 || projects[0].ID != "proj-hist" {
		t.Fatalf("zero-silent-takeover violated, projects = %+v", projects)
	}
	discovered, err := store.ListPendingDiscoveredWorkspaces(ctx, 10)
	must(t, err)
	if len(discovered) != 1 || discovered[0].LastSource != "host_history" {
		t.Fatalf("unexpected discovered workspaces: %+v", discovered)
	}

	// Side-Effect Guard 1: loadCaptureActivity / projectLastSavedAt must ignore capture_origin=history_import.
	inboxAct, receiptAct, err := srv.loadCaptureActivity(ctx)
	must(t, err)
	if st := mergeCaptureStats(domain.Agent{ID: "codex"}, inboxAct, receiptAct); st.newSessions != 0 || st.savedCount != 0 {
		t.Fatalf("historical import spoofed live capture activity stats: %+v", st)
	}
	lastSaved, err := srv.projectLastSavedAt(ctx, domain.Agent{ID: "codex"}, projects[0])
	must(t, err)
	if lastSaved != 0 {
		t.Fatalf("historical import spoofed projectLastSavedAt = %v, want 0", lastSaved)
	}

	// Side-Effect Guard 2: onboarding first-memory must remain waiting_session.
	fmRec := doHistoryManage(t, srv, mgmtTok, http.MethodGet, "/api/overview/first-memory?since="+url.QueryEscape(sinceOnboarding.Format(time.RFC3339Nano)), "", http.StatusOK)
	var fm firstMemoryProgress
	must(t, json.Unmarshal(fmRec.Body.Bytes(), &fm))
	if fm.State != "waiting_session" {
		t.Fatalf("historical import spoofed onboarding first-memory state: %+v", fm)
	}

	// Side-Effect Guard 3: MCP read_archive resolves AgentKind="claude_code" even when claude_code is unregistered in agents.
	archiveSvc := mcp.NewDefaultArchiveService(store, eng)
	readerAgent, err := store.GetAgent(ctx, "mcp-reader")
	must(t, err)
	archResp, err := archiveSvc.ReadArchive(ctx, readerAgent, mcp.ReadArchiveRequest{
		ProjectID: "proj-hist",
		SessionID: claudeSess,
	})
	must(t, err)
	if len(archResp.Messages) != 1 || archResp.Messages[0].AgentKind != agents.HostClaudeCode {
		t.Fatalf("expected unregistered claude_code AgentKind in MCP read_archive, got %+v", archResp.Messages)
	}

	// Side-Effect Guard 4: Unregistered Codex session still hydrates live Codex native thread names.
	_, err = store.DB().ExecContext(ctx, `DELETE FROM acl_overrides WHERE agent_id='codex'; DELETE FROM agents WHERE id='codex';`)
	must(t, err)
	rawRec := doHistoryManage(t, srv, mgmtTok, http.MethodGet, "/api/projects/proj-hist/raw-records", "", http.StatusOK)
	if !strings.Contains(rawRec.Body.String(), "WAL 尺寸限制配置") {
		t.Fatalf("expected unregistered Codex thread title hydrated from state_1.sqlite, body=%s", rawRec.Body.String())
	}

	// Status endpoint reflects latest run & watermarks.
	stRec := doHistoryManage(t, srv, mgmtTok, http.MethodGet, "/api/history-imports/status?project_id=proj-hist", "", http.StatusOK)
	var stResp wire.HistoryImportStatusResponse
	must(t, json.Unmarshal(stRec.Body.Bytes(), &stResp))
	if stResp.Running || stResp.WatermarkCount != 2 || len(stResp.LatestRuns) == 0 || stResp.LatestRuns[0].RunID != runResp.Run.RunID {
		t.Fatalf("unexpected history import status: %+v", stResp)
	}
}
