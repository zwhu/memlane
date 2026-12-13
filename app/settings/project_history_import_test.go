package settings

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/core/wire"
)

func TestProjectHistoryImportTwoStepUIAndGenerationGuard(t *testing.T) {
	a := settingsFixture()
	tokenDir, err := filepath.EvalSymlinks(t.TempDir())
	requireNoErr(t, err)
	requireNoErr(t, os.Chmod(tokenDir, 0o700))
	tokenFile := filepath.Join(tokenDir, "mgmt.token")
	requireNoErr(t, os.WriteFile(tokenFile, []byte("project-history-ui-management-token-012345"), 0o600))

	var scanCalls, importCalls atomic.Int32
	scanBlock := make(chan struct{})
	close(scanBlock)

	updates := make(chan func(), 32)
	a.dispatch = func(fn func()) { updates <- fn }
	drainUpdates := func() {
		t.Helper()
		deadline := time.After(3 * time.Second)
		for {
			select {
			case fn := <-updates:
				fn()
				for len(updates) > 0 {
					(<-updates)()
				}
				return
			case <-deadline:
				t.Fatal("timed out waiting for async UI dispatch")
			}
		}
	}

	a.config.ProjectControl = &ProjectControlConfig{
		URL:                 "http://127.0.0.1:18777",
		ManagementTokenFile: tokenFile,
	}
	a.client.Config = a.config
	a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/history-imports/scan":
			<-scanBlock
			n := scanCalls.Add(1)
			_ = json.NewEncoder(w).Encode(wire.HistoryImportScanResponse{
				SupportedAgentKinds: []string{"codex", "claude_code", "pi", "antigravity"},
				ProjectID:           "p",
				FilesScanned:        3,
				NewSessions:         1,
				UpdatedSessions:     1,
				NewQACount:          int(3 * n),
				MatchedProjects: []wire.HistoryImportProjectPreview{{
					ProjectID:       "p",
					ProjectName:     "memlane",
					DatasetID:       "ds",
					FilesScanned:    3,
					NewSessions:     1,
					UpdatedSessions: 1,
					NewQACount:      int(3 * n),
				}},
			})
		case "/api/history-imports":
			importCalls.Add(1)
			_ = json.NewEncoder(w).Encode(wire.HistoryImportRunResponse{
				Run: wire.HistoryImportRunSummary{
					RunID:           "run-ui-1",
					ProjectID:       "p",
					Status:          "succeeded",
					SessionsTouched: 2,
					ImportedQACount: 3,
				},
				Projects: []wire.HistoryImportProjectResult{{
					ProjectID:       "p",
					ProjectName:     "memlane",
					DatasetID:       "ds",
					SessionsTouched: 2,
					ImportedQACount: 3,
				}},
			})
		case "/api/history-imports/status":
			_ = json.NewEncoder(w).Encode(wire.HistoryImportStatusResponse{
				Running:   false,
				ProjectID: "p",
			})
		case "/api/projects":
			_ = json.NewEncoder(w).Encode(a.access.Directory)
		default:
			http.NotFound(w, r)
		}
	})}

	// Cold-start / initial Project「管理」render must fire ZERO scan/import requests (only one-shot status sync).
	a.OpenProjectManagement("p")
	tt := ui.NewTester(a.View, 1200, 820)
	tt.Scroll(900, 650, 0, 700)
	tt.Frame()
	drainUpdates()
	if scanCalls.Load() != 0 || importCalls.Load() != 0 {
		t.Fatalf("unexpected cold-start history requests: scan=%d import=%d", scanCalls.Load(), importCalls.Load())
	}
	require(t, tt.HasText("历史对话导入") && tt.HasText("扫描本机记录"), "missing history import group or scan button")

	// Step 1: Click 扫描本机记录 -> inline preview + 导入归档 button.
	requireNoErr(t, tt.Click("扫描本机记录"))
	drainUpdates()
	tt.Frame()
	require(t, tt.HasText("发现 2 个会话（新增 1 · 增量 1），共 3 条问答") && tt.HasText("导入归档"),
		"expected inline scan preview and import confirm button")

	// Step 2: Click 导入归档 -> completion summary + dataset invalidation.
	prevAuthEpoch := a.authVersion
	requireNoErr(t, tt.Click("导入归档"))
	drainUpdates()
	// Drain optional RefreshProjectDirectory follow-up if queued.
	select {
	case fn := <-updates:
		fn()
	case <-time.After(100 * time.Millisecond):
	}
	tt.Frame()
	require(t, tt.HasText("已归档 2 个会话 · 3 条问答"), "expected inline archive completion receipt")
	if a.authVersion == prevAuthEpoch {
		t.Fatal("expected InvalidateDataset callback after history import completed")
	}

	// Step 3: Dataset generation guard — if project dataset changes while scan is in flight, stale callback is discarded.
	scanBlock = make(chan struct{})
	p := a.access.Directory.Projects[0]
	a.scanProjectHistoryImport(p)
	// Simulate project unbind + recreate under a new dataset_id before scan finishes.
	a.access.Directory.Projects[0].Dataset = "ds-recreated"
	close(scanBlock)
	drainUpdates()
	stNew := a.projectHistoryImportState(a.access.Directory.Projects[0])
	if stNew.ScanDone || stNew.Preview != nil {
		t.Fatalf("stale scan callback leaked across dataset recreation: %+v", stNew)
	}
}

func TestProjectHistoryImportFailureStatusAuthWithdrawalAndDirectoryCleanup(t *testing.T) {
	a := settingsFixture()
	tokenDir, err := filepath.EvalSymlinks(t.TempDir())
	requireNoErr(t, err)
	requireNoErr(t, os.Chmod(tokenDir, 0o700))
	tokenFile := filepath.Join(tokenDir, "mgmt.token")
	requireNoErr(t, os.WriteFile(tokenFile, []byte("project-history-ui-r1-management-token-0123"), 0o600))

	updates := make(chan func(), 32)
	a.dispatch = func(fn func()) { updates <- fn }
	drainUpdates := func() {
		t.Helper()
		deadline := time.After(3 * time.Second)
		for {
			select {
			case fn := <-updates:
				fn()
				for len(updates) > 0 {
					(<-updates)()
				}
				return
			case <-deadline:
				t.Fatal("timed out waiting for async UI dispatch")
			}
		}
	}

	var scanAuthDeny atomic.Bool
	var importStatus atomic.Value
	importStatus.Store("failed")
	scanGate := make(chan struct{})
	close(scanGate)

	a.config.ProjectControl = &ProjectControlConfig{
		URL:                 "http://127.0.0.1:18777",
		ManagementTokenFile: tokenFile,
	}
	a.client.Config = a.config
	a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/history-imports/scan":
			<-scanGate
			if scanAuthDeny.Load() {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"unauthorized","message":"invalid token"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(wire.HistoryImportScanResponse{
				ProjectID:  "p",
				NewQACount: 2,
				MatchedProjects: []wire.HistoryImportProjectPreview{{
					ProjectID:   "p",
					ProjectName: "memlane",
					DatasetID:   "ds",
					NewSessions: 1,
					NewQACount:  2,
				}},
			})
		case "/api/history-imports":
			st, _ := importStatus.Load().(string)
			switch st {
			case "partial_failed":
				_ = json.NewEncoder(w).Encode(wire.HistoryImportRunResponse{
					Run: wire.HistoryImportRunSummary{
						RunID:             "run-partial",
						ProjectID:         "p",
						Status:            "partial_failed",
						SessionsTouched:   1,
						ImportedQACount:   2,
						FailedSourceCount: 1,
					},
					Projects: []wire.HistoryImportProjectResult{{
						ProjectID:       "p",
						DatasetID:       "ds",
						SessionsTouched: 1,
						ImportedQACount: 2,
					}},
				})
			default:
				_ = json.NewEncoder(w).Encode(wire.HistoryImportRunResponse{
					Run: wire.HistoryImportRunSummary{
						RunID:             "run-failed",
						ProjectID:         "p",
						Status:            "failed",
						ErrorCode:         "source_io_error",
						FailedSourceCount: 1,
					},
				})
			}
		case "/api/history-imports/status":
			_ = json.NewEncoder(w).Encode(wire.HistoryImportStatusResponse{
				Running:   false,
				ProjectID: "p",
			})
		case "/api/projects":
			_ = json.NewEncoder(w).Encode(a.access.Directory)
		default:
			http.NotFound(w, r)
		}
	})}

	a.OpenProjectManagement("p")
	tt := ui.NewTester(a.View, 1200, 820)
	tt.Scroll(900, 650, 0, 700)
	tt.Frame()

	// 1. Scan succeeds -> 导入归档 visible; then rescan fails with 401 -> stale preview & 导入归档 immediately withdrawn + authEpoch invalidated!
	requireNoErr(t, tt.Click("扫描本机记录"))
	drainUpdates()
	tt.Frame()
	require(t, tt.HasText("导入归档"), "expected 导入归档 button after initial scan")

	prevEpoch := a.authVersion
	scanAuthDeny.Store(true)
	requireNoErr(t, tt.Click("重新扫描"))
	drainUpdates()
	tt.Frame()
	if tt.HasText("导入归档") || tt.HasText("发现 1 个可导入会话") {
		t.Fatal("stale scan preview and 导入归档 button survived 401 rescan error")
	}
	require(t, tt.HasText("本地管理连接凭据不可用，请检查服务状态后重试。"), "expected sanitized Chinese auth error")
	if a.authVersion == prevEpoch {
		t.Fatal("expected auth-denied rescan to trigger reading invalidation")
	}

	// 2. Import run returning Status="failed" with 0 imported QAs must surface error and NEVER claim "没有新增历史记录需要归档".
	scanAuthDeny.Store(false)
	requireNoErr(t, tt.Click("扫描本机记录"))
	drainUpdates()
	tt.Frame()
	requireNoErr(t, tt.Click("导入归档"))
	drainUpdates()
	select {
	case fn := <-updates:
		fn()
	case <-time.After(50 * time.Millisecond):
	}
	tt.Frame()
	if tt.HasText("已完成核对，当前项目没有新增历史记录需要归档") {
		t.Fatal("failed import run was misreported as already up to date")
	}
	require(t, tt.HasText("导入历史会话失败，源文件不可读或写入中断，请稍后重试。"), "expected failed run error message")

	// 3. Import run returning Status="partial_failed" surfaces skipped/failed count honestly.
	importStatus.Store("partial_failed")
	requireNoErr(t, tt.Click("重新扫描"))
	drainUpdates()
	tt.Frame()
	requireNoErr(t, tt.Click("导入归档"))
	drainUpdates()
	select {
	case fn := <-updates:
		fn()
	case <-time.After(50 * time.Millisecond):
	}
	tt.Frame()
	require(t, tt.HasText("已归档 1 个会话 · 2 条问答（跳过 1 项异常或拦截记录）"), "expected partial_failed summary with skipped count")

	// 4. authEpoch change while scan is in flight drops stale callback.
	scanGate = make(chan struct{})
	proj := a.access.Directory.Projects[0]
	a.scanProjectHistoryImport(proj)
	a.authVersion++ // simulate runtime/token switch bumping authEpoch
	close(scanGate)
	drainUpdates()
	if cur := a.projectHistoryImportState(proj); cur.ScanDone || cur.Preview != nil {
		t.Fatalf("stale scan across authEpoch switch was not dropped: %+v", cur)
	}

	// 5. ApplyAccessDirectory (unbind) & ClearProjectQueues prune HistoryImports state so re-association starts clean.
	stBefore := a.projectHistoryImportState(proj)
	stBefore.ScanDone = true
	stBefore.Preview = &wire.HistoryImportProjectPreview{ProjectID: proj.ID, DatasetID: proj.Dataset, NewQACount: 5}
	savedDir := a.access.Directory
	emptyDir := savedDir
	emptyDir.Revision = savedDir.Revision + 1
	emptyDir.Projects = nil
	a.ApplyAccessDirectory(emptyDir)
	if _, exists := a.access.HistoryImports[proj.ID]; exists {
		t.Fatal("ApplyAccessDirectory failed to prune unbound project from HistoryImports")
	}
	reboundDir := savedDir
	reboundDir.Revision = emptyDir.Revision + 1
	a.ApplyAccessDirectory(reboundDir)
	if stAfter := a.projectHistoryImportState(proj); stAfter.ScanDone || stAfter.Preview != nil || stAfter.LastRun != nil {
		t.Fatalf("re-associated project resurrected stale HistoryImports state: %+v", stAfter)
	}
}
