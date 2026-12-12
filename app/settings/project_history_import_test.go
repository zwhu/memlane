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
		case "/api/projects":
			_ = json.NewEncoder(w).Encode(a.access.Directory)
		default:
			http.NotFound(w, r)
		}
	})}

	// Cold-start / initial Project「管理」render must fire ZERO /api/history-imports/* requests.
	a.OpenProjectManagement("p")
	tt := ui.NewTester(a.View, 1200, 820)
	tt.Scroll(900, 650, 0, 700)
	tt.Frame()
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
