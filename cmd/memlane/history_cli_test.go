package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine/native"
	"github.com/zwhu/memlane/core/gateway"
	"github.com/zwhu/memlane/core/gateway/mcp"
	"github.com/zwhu/memlane/core/wire"
	"github.com/zwhu/memlane/kit/agents"
	"github.com/zwhu/memlane/kit/daemon"
)

func TestSetupHistoryCLIOfflineOnlineAndNativeFTS(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	projectDir := filepath.Join(home, "work", "cli-project")
	unmatchedDir := filepath.Join(home, "work", "cli-unmatched")
	if err := os.MkdirAll(projectDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(unmatchedDir, 0o700); err != nil {
		t.Fatal(err)
	}

	disc := agents.DiscoveryOptions{
		Home:     home,
		AppDirs:  []string{},
		LookPath: func(string) (string, error) { return "", os.ErrNotExist },
		Environ:  func(string) string { return "" },
	}
	prevOverride := historyCLIDiscoveryOverride
	historyCLIDiscoveryOverride = &disc
	t.Cleanup(func() { historyCLIDiscoveryOverride = prevOverride })

	// Create synthetic Pi + Antigravity transcripts under home.
	piPath := filepath.Join(home, ".pi", "agent", "sessions", "cli-proj", "pi-cli-1.jsonl")
	if err := os.MkdirAll(filepath.Dir(piPath), 0o700); err != nil {
		t.Fatal(err)
	}
	piLines := []string{
		`{"type":"session","version":3,"id":"pi-cli-sess","timestamp":"2026-12-11T12:00:00Z","cwd":"` + projectDir + `"}`,
		`{"type":"message","id":"m-u1","timestamp":"2026-12-11T12:01:00Z","message":{"role":"user","content":[{"type":"text","text":"Explain flock owner lock acquisition for offline history CLI"}]}}`,
		`{"type":"message","id":"m-a1","timestamp":"2026-12-11T12:01:02Z","message":{"role":"assistant","stopReason":"toolUse","content":[{"type":"toolCall","id":"tc-1","name":"bash","arguments":{"command":"ls kit/daemon"}}]}}`,
		`{"type":"message","id":"m-tr1","timestamp":"2026-12-11T12:01:03Z","message":{"role":"toolResult","toolCallId":"tc-1","toolName":"bash","isError":false,"content":[{"type":"text","text":"owner.go"}]}}`,
		`{"type":"message","id":"m-a2","timestamp":"2026-12-11T12:01:05Z","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"Offline CLI acquires .service-owner via daemon.AcquireOwner before opening UnifiedStore."}]}}`,
	}
	if err := os.WriteFile(piPath, []byte(strings.Join(piLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	unmatchedPi := filepath.Join(home, ".pi", "agent", "sessions", "other", "pi-unmatched.jsonl")
	if err := os.MkdirAll(filepath.Dir(unmatchedPi), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unmatchedPi, []byte(strings.Join([]string{
		`{"type":"session","version":3,"id":"pi-unmatched-sess","timestamp":"2026-12-11T12:10:00Z","cwd":"` + unmatchedDir + `"}`,
		`{"type":"message","id":"u1","timestamp":"2026-12-11T12:10:01Z","message":{"role":"user","content":"Hello unmatched"}}`,
		`{"type":"message","id":"a1","timestamp":"2026-12-11T12:10:02Z","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"Reply unmatched"}]}}`,
	}, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Set up a developer-style runtime.json (without first_install receipt, verifying no external_readonly block).
	runtimeRoot := t.TempDir()
	storeRoot := filepath.Join(runtimeRoot, "store")
	if err := os.MkdirAll(storeRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	const mgmtTok = "cli-history-management-token-0123456789"
	const agentTok = "cli-history-mcp-agent-token-0123456789"
	tokenFile := filepath.Join(runtimeRoot, "management.token")
	if err := os.WriteFile(tokenFile, []byte(mgmtTok), 0o600); err != nil {
		t.Fatal(err)
	}

	initStore, err := domain.OpenUnifiedStore(filepath.Join(storeRoot, "memlane.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	if err := initStore.UpsertProject(ctx, domain.Project{
		ID: "proj-cli", Name: "CLIProject", DatasetID: "ds-cli", AutoCapture: true, Aliases: []string{projectDir},
	}); err != nil {
		t.Fatal(err)
	}
	if err := initStore.ConnectAgent(ctx, domain.Agent{ID: "cli-agent", Name: "cli-agent", Kind: agents.HostPi}); err != nil {
		t.Fatal(err)
	}
	maintain := domain.AccessMaintain
	if err := initStore.SetACLOverride(ctx, domain.ACLOverride{
		TargetKind: "project", TargetID: "proj-cli", AgentID: "cli-agent", Access: &maintain,
	}); err != nil {
		t.Fatal(err)
	}
	if err := initStore.Close(); err != nil {
		t.Fatal(err)
	}

	configPath := filepath.Join(runtimeRoot, "runtime.json")
	writeRuntimeJSON := func(gatewayURL string) {
		t.Helper()
		raw, mErr := json.Marshal(map[string]any{
			"engine":                "native",
			"store_root":            storeRoot,
			"gateway_url":           gatewayURL,
			"management_token_file": tokenFile,
		})
		if mErr != nil {
			t.Fatal(mErr)
		}
		if wErr := os.WriteFile(configPath, raw, 0o600); wErr != nil {
			t.Fatal(wErr)
		}
	}
	writeRuntimeJSON("http://127.0.0.1:18799")

	runCLI := func(args ...string) (int, string, string) {
		t.Helper()
		var outBuf, errBuf bytes.Buffer
		code := runMain(ctx, append([]string{"setup", "history"}, args...), strings.NewReader(""), &outBuf, &errBuf)
		return code, outBuf.String(), errBuf.String()
	}

	// 1. Offline mode: daemon is stopped, CLI acquires .service-owner flock lock and releases cleanly.
	code, outStr, errStr := runCLI("scan", "--config", configPath, "--agent", "pi,codex", "--include-traces", "--json")
	if code != 0 {
		t.Fatalf("offline scan failed (code=%d): stderr=%s stdout=%s", code, errStr, outStr)
	}
	var scanResp wire.HistoryImportScanResponse
	if err := json.Unmarshal([]byte(outStr), &scanResp); err != nil {
		t.Fatalf("decode offline scan JSON: %v (%s)", err, outStr)
	}
	if scanResp.NewSessions != 1 || scanResp.NewQACount != 1 || scanResp.NewTraceCount != 1 || len(scanResp.UnmatchedWorkspaces) != 1 {
		t.Fatalf("unexpected offline scan response: %+v", scanResp)
	}

	code, outStr, errStr = runCLI("import", "--config", configPath, "--include-traces", "--discover-workspaces", "--json")
	if code != 0 {
		t.Fatalf("offline import failed (code=%d): stderr=%s stdout=%s", code, errStr, outStr)
	}
	var importResp wire.HistoryImportRunResponse
	if err := json.Unmarshal([]byte(outStr), &importResp); err != nil {
		t.Fatalf("decode offline import JSON: %v (%s)", err, outStr)
	}
	if importResp.Run.Status != domain.HistoryStatusSucceeded || importResp.Run.ImportedQACount != 1 ||
		importResp.Run.ImportedTraceCount != 1 || importResp.Run.DiscoveredRecordedCount != 1 {
		t.Fatalf("unexpected offline import response: %+v", importResp.Run)
	}

	// Verify .service-owner was cleanly released without leaving a stale receipt (daemon can acquire lock immediately).
	ownerLock, err := daemon.AcquireOwner(storeRoot)
	if err != nil {
		t.Fatalf("AcquireOwner after offline CLI failed (stale receipt or unreleased lock): %v", err)
	}
	t.Cleanup(func() { _ = ownerLock.Release() })

	// 2. Start REAL native engine + live loopback gateway while holding ownerLock, then test online CLI routing + real FTS5 search + MCP recall/read_archive.
	liveStore, err := domain.OpenUnifiedStore(filepath.Join(storeRoot, "memlane.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = liveStore.Close() })

	nativeEng, err := native.OpenWithHandles(ctx, native.Config{StorePath: storeRoot}, liveStore)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = nativeEng.Close() })

	mcpSrv, err := mcp.NewServer(mcp.Config{Store: liveStore, Engine: nativeEng})
	if err != nil {
		t.Fatal(err)
	}
	gwSrv, err := gateway.NewServer(gateway.Config{
		Store:            liveStore,
		Engine:           nativeEng,
		MCPHandler:       mcpSrv.Handler(),
		ManagementToken:  mgmtTok,
		AgentTokens:      map[string]string{"cli-agent": agentTok},
		DiscoveryOptions: disc,
	})
	if err != nil {
		t.Fatal(err)
	}
	addr, err := gwSrv.StartLoopback("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gwSrv.Shutdown(context.Background()) })
	liveURL := "http://" + addr
	writeRuntimeJSON(liveURL)

	// Append a second turn to piPath and run online CLI import (routed via controlplane.Client because ownerLock is held).
	appendedLines := append(piLines,
		`{"type":"message","id":"m-u2","timestamp":"2026-12-11T12:05:00Z","message":{"role":"user","content":[{"type":"text","text":"How does online CLI avoid SQLite lock contention?"}]}}`,
		`{"type":"message","id":"m-a3","timestamp":"2026-12-11T12:05:03Z","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"Online CLI routes through controlplane.Client to /api/history-imports."}]}}`,
	)
	if err := os.WriteFile(piPath, []byte(strings.Join(appendedLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	code, outStr, errStr = runCLI("import", "--config", configPath, "--project", "proj-cli", "--json")
	if code != 0 {
		t.Fatalf("online CLI import failed (code=%d): stderr=%s stdout=%s", code, errStr, outStr)
	}
	var onlineRun wire.HistoryImportRunResponse
	if err := json.Unmarshal([]byte(outStr), &onlineRun); err != nil {
		t.Fatal(err)
	}
	if onlineRun.Run.ImportedQACount != 1 || onlineRun.Run.DedupSkippedCount != 0 {
		t.Fatalf("expected incremental online import of 1 new QA turn, got %+v", onlineRun.Run)
	}

	code, outStr, errStr = runCLI("status", "--config", configPath, "--project", "proj-cli", "--json")
	if code != 0 {
		t.Fatalf("online CLI status failed (code=%d): stderr=%s stdout=%s", code, errStr, outStr)
	}
	var stResp wire.HistoryImportStatusResponse
	if err := json.Unmarshal([]byte(outStr), &stResp); err != nil {
		t.Fatal(err)
	}
	if stResp.WatermarkCount != 1 || len(stResp.LatestRuns) < 2 {
		t.Fatalf("unexpected online status response: %+v", stResp)
	}

	// 3. Verify REAL native engine FTS5 /api/search (Semantic:true) returns rawqa:<entry_id> for both offline & online imported turns.
	searchReq, err := http.NewRequestWithContext(ctx, http.MethodPost, liveURL+"/api/search",
		strings.NewReader(`{"q":"AcquireOwner","project_id":"proj-cli","semantic":true,"limit":10}`))
	if err != nil {
		t.Fatal(err)
	}
	searchReq.Header.Set("Authorization", "Bearer "+mgmtTok)
	searchReq.Header.Set("Content-Type", "application/json")
	searchRes, err := http.DefaultClient.Do(searchReq)
	if err != nil {
		t.Fatal(err)
	}
	searchBody, _ := io.ReadAll(searchRes.Body)
	_ = searchRes.Body.Close()
	if searchRes.StatusCode != http.StatusOK || !strings.Contains(string(searchBody), `"rawqa:lh_`) || !strings.Contains(string(searchBody), `"pi-cli-sess"`) {
		t.Fatalf("real native /api/search missed offline-imported rawqa hit: HTTP %d %s", searchRes.StatusCode, searchBody)
	}

	// 4. Verify MCP recall (raw_qa) & read_archive against real native engine.
	callMCP := func(toolName string, argsObj map[string]any) string {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      toolName,
				"arguments": argsObj,
			},
		})
		req, rErr := http.NewRequestWithContext(ctx, http.MethodPost, liveURL+"/mcp", bytes.NewReader(payload))
		if rErr != nil {
			t.Fatal(rErr)
		}
		req.Header.Set("X-Api-Key", agentTok)
		req.Header.Set("Content-Type", "application/json")
		res, dErr := http.DefaultClient.Do(req)
		if dErr != nil {
			t.Fatal(dErr)
		}
		raw, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		var rpc struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if uErr := json.Unmarshal(raw, &rpc); uErr != nil || rpc.Result.IsError || len(rpc.Result.Content) == 0 {
			t.Fatalf("MCP %s failed: %s", toolName, raw)
		}
		return rpc.Result.Content[0].Text
	}

	recallText := callMCP("recall", map[string]any{
		"project_id": "proj-cli",
		"query":      "controlplane.Client SQLite lock contention",
	})
	if !strings.Contains(recallText, `"raw_qa"`) || !strings.Contains(recallText, `"rawqa:lh_`) {
		t.Fatalf("MCP recall missed imported historical raw_qa: %s", recallText)
	}

	archiveText := callMCP("read_archive", map[string]any{
		"project_id":     "proj-cli",
		"session_id":     "pi-cli-sess",
		"include_traces": "full",
	})
	if !strings.Contains(archiveText, "AcquireOwner") || !strings.Contains(archiveText, "controlplane.Client") || !strings.Contains(archiveText, "owner.go") {
		t.Fatalf("MCP read_archive missed Q&A turns or tool trace: %s", archiveText)
	}
}
