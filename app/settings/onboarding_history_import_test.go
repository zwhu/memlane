package settings

import (
	"encoding/json"
	"image/png"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/core/wire"
)

func TestOnboardingHistoryImportToggleAndBackgroundApply(t *testing.T) {
	a := settingsFixture()
	a.access.Directory.Projects = nil
	a.config.Projects = nil
	a.initialSetup = true
	a.onboarding.Stage = onboardingStageReview
	a.onboarding.WorkspacesLoaded = true
	a.integrations.Loaded = true
	a.integrations.ConnectionsLoaded = true
	a.integrations.GenerationLoaded = true
	a.onboarding.Discovered = []api.DiscoveredWorkspace{
		{Path: "/tmp/work/memlane", Name: "memlane", AgentKind: "codex", LastSource: "host_history"},
	}

	// Default must be OFF.
	if a.onboarding.ImportHistory {
		t.Fatalf("expected onboarding.ImportHistory default false")
	}

	tt := ui.NewTester(a.View, 1200, 820)
	tt.Frame()
	require(t, tt.HasText("同时导入本机已有的历史对话") && tt.HasText("默认关闭"),
		"expected dimmed history import row with 默认关闭 badge when no project selected")

	// R1-05: Even if an old joined project exists, reopening onboarding without checking any NEW project
	// must NOT enable the history import toggle or include the old joined project.
	a.access.Directory.Projects = []AccessProject{
		{ID: "old-proj", Name: "old", Dataset: "ds-old", Aliases: []string{"/tmp/work/old"}},
	}
	if got := a.onboardingHistoryTargetPaths(); len(got) != 0 {
		t.Fatalf("expected joined old project to be excluded from onboardingHistoryTargetPaths, got %v", got)
	}

	// Select one NEW project -> toggle ON -> warning box expands and review summary includes 后台异步导入历史对话.
	a.onboarding.SelectedProjects = map[string]bool{"/tmp/work/memlane": true}
	a.onboarding.ImportHistory = true
	tt.Frame()
	require(t, tt.HasText("约需几分钟 · 后台导入") && tt.HasText("历史会话较多时约需几分钟，将在后台导入"),
		"expected expanded warning callout when ImportHistory is enabled")

	summary, hasPending := a.onboardingReviewSummary()
	if !hasPending || !strings.Contains(summary, "后台异步导入历史对话") {
		t.Fatalf("unexpected review summary: %q (hasPending=%v)", summary, hasPending)
	}

	items := a.buildOnboardingApplyItems()
	hasHistoryItem := false
	for _, it := range items {
		if it.Kind == "history" {
			hasHistoryItem = true
		}
	}
	if !hasHistoryItem {
		t.Fatalf("expected Kind=history item in buildOnboardingApplyItems: %+v", items)
	}

	// Test real async handoff during Apply: returns Accepted=true -> applyBg & Apply.Done=true immediately!
	tokenDir, err := filepath.EvalSymlinks(t.TempDir())
	requireNoErr(t, err)
	requireNoErr(t, os.Chmod(tokenDir, 0o700))
	tokenFile := filepath.Join(tokenDir, "mgmt.token")
	requireNoErr(t, os.WriteFile(tokenFile, []byte("onboarding-history-async-token-0123456789"), 0o600))

	var gotReq wire.HistoryImportRunRequest
	a.config.ProjectControl = &ProjectControlConfig{
		URL:                 "http://127.0.0.1:18779",
		ManagementTokenFile: tokenFile,
	}
	a.client.Config = a.config
	a.access.Directory.Projects = []AccessProject{
		{ID: "proj-1", Name: "memlane", Dataset: "ds-1", Aliases: []string{"/tmp/work/memlane"}},
	}
	a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/projects":
			_ = json.NewEncoder(w).Encode(a.access.Directory)
		case "/api/history-imports":
			_ = json.NewDecoder(r.Body).Decode(&gotReq)
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(wire.HistoryImportRunResponse{
				Accepted: true,
				Run: wire.HistoryImportRunSummary{
					RunID:   "run-ob-1",
					Status:  "running",
					Phase:   "scanning",
					Trigger: "onboarding",
				},
			})
		case "/api/history-imports/status":
			_ = json.NewEncoder(w).Encode(wire.HistoryImportStatusResponse{
				Running: false,
				LatestRuns: []wire.HistoryImportRunSummary{{
					RunID:           "run-ob-1",
					Status:          "succeeded",
					SessionsTouched: 5,
					ImportedQACount: 14,
				}},
			})
		default:
			http.NotFound(w, r)
		}
	})}
	a.dispatch = func(fn func()) { fn() }
	t.Cleanup(func() { a.onboarding.stopHistoryPoll() })

	a.onboarding.Apply = onboardingApplyState{
		Run: 1,
		Items: []onboardingApplyItem{{
			ID:     "history",
			Kind:   "history",
			Refs:   []string{"/tmp/work/memlane"},
			Label:  "导入所选项目的本机历史对话",
			Status: applyRun,
		}},
		Running: true,
	}
	control, ok := a.accessClient()
	require(t, ok, "expected access client")
	apiCl, err := control.apiClient()
	requireNoErr(t, err)
	createdProjects := map[string]string{"/tmp/work/memlane": "proj-1"}
	a.applyOnboardingHistoryItem(t.Context(), 1, 0, []string{"/tmp/work/memlane", "/tmp/work/failed-proj"}, createdProjects, apiCl)
	a.onboarding.Apply.Running = false
	a.onboarding.Apply.Done = true

	if !gotReq.Async || len(gotReq.ProjectIDs) != 1 || gotReq.ProjectIDs[0] != "proj-1" || gotReq.Trigger != "onboarding" {
		t.Fatalf("unexpected async onboarding history request: %+v", gotReq)
	}
	if a.onboarding.HistoryImportedPaths["/tmp/work/failed-proj"] {
		t.Fatalf("project that failed creation must not be marked in HistoryImportedPaths")
	}
	if a.onboarding.Apply.Items[0].Status != applyBg || !a.onboarding.HistoryJobRunning {
		t.Fatalf("expected applyBg & HistoryJobRunning=true, got item=%+v running=%v",
			a.onboarding.Apply.Items[0], a.onboarding.HistoryJobRunning)
	}

	a.onboarding.Stage = onboardingStageApply
	tt.Frame()
	require(t, tt.HasText("后台运行中") && tt.HasText("下一步：试一下"),
		"expected 后台运行中 badge and enabled 下一步：试一下 button")
}

func TestOnboardingApplyHistoryRunsBeforeVerifyAndSurvivesVerifyFailSkipRetry(t *testing.T) {
	a := settingsFixture()
	a.access.Directory.Projects = nil
	a.config.Projects = nil
	a.initialSetup = true
	a.onboarding.Stage = onboardingStageReview
	a.onboarding.WorkspacesLoaded = true
	a.integrations.Loaded = true
	a.integrations.ConnectionsLoaded = true
	a.integrations.GenerationLoaded = true
	a.integrations.DraftMode = "provider"
	a.integrations.ProviderLabel = "OpenAI"
	a.integrations.Endpoint = "https://api.openai.com/v1"
	a.integrations.Model = "gpt-4.1-mini"
	a.integrations.APIKey = "" // intentionally missing so verify fails fast
	a.onboarding.Discovered = []api.DiscoveredWorkspace{
		{Path: "/tmp/work/alpha", Name: "alpha", AgentKind: "codex", LastSource: "host_history"},
	}
	a.onboarding.SelectedProjects = map[string]bool{"/tmp/work/alpha": true}
	a.onboarding.ImportHistory = true

	// 1. Verify item order: project -> history -> verify -> enable.
	items := a.buildOnboardingApplyItems()
	var kinds []string
	for _, it := range items {
		kinds = append(kinds, it.Kind)
	}
	if len(kinds) != 4 || kinds[0] != "project" || kinds[1] != "history" || kinds[2] != "verify" || kinds[3] != "enable" {
		t.Fatalf("expected apply order [project history verify enable], got %v", kinds)
	}

	// 2. Run full apply sequence: project creates OK -> history launches async (applyBg) -> verify fails.
	tokenDir, err := filepath.EvalSymlinks(t.TempDir())
	requireNoErr(t, err)
	requireNoErr(t, os.Chmod(tokenDir, 0o700))
	tokenFile := filepath.Join(tokenDir, "mgmt.token")
	requireNoErr(t, os.WriteFile(tokenFile, []byte("onboarding-verify-fail-history-token-0123"), 0o600))

	var historyCalls atomic.Int32
	a.config.ProjectControl = &ProjectControlConfig{
		URL:                 "http://127.0.0.1:18781",
		ManagementTokenFile: tokenFile,
	}
	a.client.Config = a.config
	a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects":
			_ = json.NewEncoder(w).Encode(a.access.Directory)
		case r.Method == http.MethodPost && r.URL.Path == "/api/projects":
			created := AccessProject{ID: "proj-alpha", Name: "alpha", Dataset: "ds-alpha", Aliases: []string{"/tmp/work/alpha"}}
			a.access.Directory.Projects = []AccessProject{created}
			_ = json.NewEncoder(w).Encode(created)
		case r.Method == http.MethodPost && r.URL.Path == "/api/history-imports":
			historyCalls.Add(1)
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(wire.HistoryImportRunResponse{
				Accepted: true,
				Run: wire.HistoryImportRunSummary{
					RunID:   "run-before-verify",
					Status:  "running",
					Trigger: "onboarding",
				},
			})
		default:
			http.NotFound(w, r)
		}
	})}
	a.dispatch = func(fn func()) { fn() }
	t.Cleanup(func() { a.onboarding.stopHistoryPoll() })

	a.onboarding.Apply = onboardingApplyState{
		Run:             1,
		Items:           items,
		Running:         true,
		CreatedProjects: make(map[string]string),
	}
	a.runOnboardingApplySequence(t.Context(), 1, 0)

	if historyCalls.Load() != 1 {
		t.Fatalf("expected history import to be triggered once before verify, got %d", historyCalls.Load())
	}
	if a.onboarding.Apply.Items[1].Status != applyBg || !a.onboarding.HistoryJobRunning {
		t.Fatalf("expected history item in applyBg after verify failure, got item=%+v running=%v",
			a.onboarding.Apply.Items[1], a.onboarding.HistoryJobRunning)
	}
	if !a.onboarding.Apply.Failed || a.onboarding.Apply.Items[2].Status != applyFail {
		t.Fatalf("expected verify item to fail, got apply=%+v", a.onboarding.Apply)
	}
	if a.onboarding.Apply.CreatedProjects["/tmp/work/alpha"] != "proj-alpha" {
		t.Fatalf("expected CreatedProjects to retain newly created project ID, got %+v", a.onboarding.Apply.CreatedProjects)
	}

	// 3. Clicking "稍后再配，继续" (skipOnboardingVerify) must preserve history=applyBg and finish cleanly.
	a.skipOnboardingVerify()
	if !a.onboarding.Apply.Done || a.onboarding.Apply.Failed {
		t.Fatalf("expected Apply.Done=true after skipOnboardingVerify, got %+v", a.onboarding.Apply)
	}
	if a.onboarding.Apply.Items[1].Status != applyBg {
		t.Fatalf("expected history item to remain applyBg after skipOnboardingVerify, got %+v", a.onboarding.Apply.Items[1])
	}
	if a.onboarding.Apply.Items[2].Status != applySkip || a.onboarding.Apply.Items[3].Status != applySkip {
		t.Fatalf("expected verify/enable skipped, got %+v", a.onboarding.Apply.Items)
	}
}

func TestProjectHistoryImportAsyncPollingAndStatusAdopt(t *testing.T) {
	a := settingsFixture()
	// Mirror real desktop wiring (app/settings_wiring.go): InvalidateDataset clears ProjectQueues/HistoryImports.
	a.host.InvalidateDataset = a.ClearProjectQueues
	tokenDir, err := filepath.EvalSymlinks(t.TempDir())
	requireNoErr(t, err)
	requireNoErr(t, os.Chmod(tokenDir, 0o700))
	tokenFile := filepath.Join(tokenDir, "mgmt.token")
	requireNoErr(t, os.WriteFile(tokenFile, []byte("project-history-async-token-0123456789"), 0o600))

	var statusCalls atomic.Int32
	updates := make(chan func(), 32)
	a.dispatch = func(fn func()) { updates <- fn }
	drain := func() {
		t.Helper()
		select {
		case fn := <-updates:
			fn()
			for len(updates) > 0 {
				(<-updates)()
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for dispatch")
		}
	}

	a.config.ProjectControl = &ProjectControlConfig{
		URL:                 "http://127.0.0.1:18780",
		ManagementTokenFile: tokenFile,
	}
	a.client.Config = a.config
	a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/history-imports/status":
			n := statusCalls.Add(1)
			if n == 1 {
				_ = json.NewEncoder(w).Encode(wire.HistoryImportStatusResponse{
					Running:   true,
					ProjectID: "p",
					ActiveRun: &wire.HistoryImportRunSummary{
						RunID:           "run-from-ob",
						Status:          "running",
						SessionsTouched: 7,
						ImportedQACount: 21,
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(wire.HistoryImportStatusResponse{
				Running:   false,
				ProjectID: "p",
				LatestRuns: []wire.HistoryImportRunSummary{{
					RunID:           "run-from-ob",
					ProjectID:       "p",
					Status:          "succeeded",
					SessionsTouched: 9,
					ImportedQACount: 28,
					Projects: []wire.HistoryImportProjectResult{{
						ProjectID:       "p",
						DatasetID:       "ds",
						SessionsTouched: 9,
						ImportedQACount: 28,
					}},
				}},
			})
		case "/api/projects":
			_ = json.NewEncoder(w).Encode(a.access.Directory)
		default:
			http.NotFound(w, r)
		}
	})}
	t.Cleanup(func() {
		for _, st := range a.access.HistoryImports {
			st.stopPoll()
		}
	})

	a.OpenProjectManagement("p")
	tt := ui.NewTester(a.View, 1200, 820)
	tt.Scroll(900, 650, 0, 700)
	tt.Frame()
	// First render triggers one-shot syncProjectHistoryImportStatusOnce asynchronously.
	drain()
	tt.Frame()

	st := a.access.HistoryImports["p"]
	if st == nil || !st.Importing || st.ActiveRun == nil || st.ActiveRun.SessionsTouched != 7 {
		t.Fatalf("expected Project Management tab to adopt in-flight daemon run, got %+v", st)
	}
	require(t, tt.HasText("正在后台归档：已处理 7 个会话 · 21 条问答"),
		"expected live async progress text in Project Management tab")

	// Drive the completion poll with real InvalidateDataset -> ClearProjectQueues wiring:
	// final receipt must survive InvalidateDataset and render cleanly in the UI.
	st.stopPoll()
	a.pollProjectHistoryImportStatus("p", "ds", st.RequestSeq, st.pollGen)
	drain()
	tt.Frame()

	stDone := a.access.HistoryImports["p"]
	if stDone == nil || stDone.Importing || !stDone.StatusChecked || stDone.LastRun == nil || stDone.LastImported == nil {
		t.Fatalf("expected completion receipt to survive InvalidateDataset, got %+v", stDone)
	}
	require(t, tt.HasText("已归档 9 个会话 · 28 条问答"),
		"expected completed receipt text after async poll completion with real InvalidateDataset wiring")

	// R1-06: ClearProjectQueues must stop active poll timer cleanly.
	a.scheduleProjectHistoryImportPoll("p", "ds", stDone.RequestSeq, 1500*time.Millisecond)
	a.ClearProjectQueues("ds")
	if stDone.pollTimer != nil {
		t.Fatalf("expected ClearProjectQueues to stop active pollTimer")
	}
}

func TestCaptureOnboardingHistoryImportScreenshots(t *testing.T) {
	outDir := os.Getenv("MEMLANE_CAPTURE_ONBOARDING_HISTORY_DIR")
	if outDir == "" {
		t.Skip("set MEMLANE_CAPTURE_ONBOARDING_HISTORY_DIR to capture @2x light/dark PNGs")
	}
	requireNoErr(t, os.MkdirAll(outDir, 0o755))

	save := func(name string, tt *ui.Tester, dark bool) {
		t.Helper()
		tt.SetScale(2)
		tt.SetDark(dark)
		tt.SetPreferences(ui.Preferences{ReduceMotion: true})
		tt.Advance(time.Second)
		tt.Frame()
		tt.Advance(time.Second)
		tt.Frame()
		img := tt.Image()
		suffix := "light"
		if dark {
			suffix = "dark"
		}
		path := filepath.Join(outDir, name+"-"+suffix+".png")
		f, err := os.Create(path)
		requireNoErr(t, err)
		defer f.Close()
		requireNoErr(t, png.Encode(f, img))
	}

	// 0. Onboarding Scan (first screen with 72x72 HD BrandMark mascot on light & dark backgrounds)
	brandRaw, err := os.ReadFile(filepath.Join("..", "brand_icons", "sidebar_brand.png"))
	requireNoErr(t, err)
	brandImg, err := ui.DecodeImage(brandRaw)
	requireNoErr(t, err)
	aScan := settingsFixture()
	aScan.host.BrandMark = brandImg
	aScan.initialSetup = true
	aScan.onboarding.Stage = onboardingStageScan
	aScan.onboarding.WorkspacesLoaded = true
	aScan.integrations.Loaded = true
	aScan.integrations.ConnectionsLoaded = true
	aScan.integrations.GenerationLoaded = true
	ttScan := ui.NewTester(aScan.View, 1200, 820)
	save("onboarding-scan", ttScan, false)
	save("onboarding-scan", ttScan, true)

	// 1 & 2. Onboarding Review (default OFF vs toggled ON with Warning box)
	a := settingsFixture()
	a.initialSetup = true
	a.onboarding.Stage = onboardingStageReview
	a.onboarding.WorkspacesLoaded = true
	a.integrations.Loaded = true
	a.integrations.ConnectionsLoaded = true
	a.integrations.GenerationLoaded = true
	a.onboarding.Discovered = []api.DiscoveredWorkspace{
		{Path: "/Users/dev/work/memlane", Name: "memlane", AgentKind: "codex", LastSource: "host_history"},
		{Path: "/Users/dev/work/api-gateway", Name: "api-gateway", AgentKind: "traex", LastSource: "host_history"},
	}
	a.onboarding.SelectedProjects = map[string]bool{"/Users/dev/work/memlane": true}
	a.onboarding.ImportHistory = false

	ttRev := ui.NewTester(a.View, 1200, 820)
	save("onboarding-review-off", ttRev, false)
	save("onboarding-review-off", ttRev, true)

	a.onboarding.ImportHistory = true
	save("onboarding-review-on", ttRev, false)
	save("onboarding-review-on", ttRev, true)

	// 3. Onboarding Apply (background history import running, Apply done)
	a.onboarding.Stage = onboardingStageApply
	a.onboarding.Apply = onboardingApplyState{
		Run: 1,
		Items: []onboardingApplyItem{
			{ID: "skill", Kind: "skill", Label: "安装 memlane-recall Skill", Sub: "~/.agents/skills/memlane-recall/SKILL.md", Status: applyOK},
			{ID: "agent:codex", Kind: "agent", Label: "连接 Codex", Sub: "备份并写入 ~/.codex/hooks.json · ~/.codex/config.toml", Status: applyOK},
			{ID: "project:memlane", Kind: "project", Label: "加入 memlane", Sub: "~/work/memlane · 授权 1 个 Agent 读写", Status: applyOK},
			{ID: "history", Kind: "history", Label: "导入所选项目的本机历史对话", Note: "已归档 42 个会话 · 138 条问答 · 约需几分钟，无需在此等待", Status: applyBg},
		},
		Running: false,
		Done:    true,
	}
	ttApply := ui.NewTester(a.View, 1200, 820)
	save("onboarding-apply-bg", ttApply, false)
	save("onboarding-apply-bg", ttApply, true)

	// 4. Project Management tab (async history import in progress)
	aProj := settingsFixture()
	aProj.OpenProjectManagement("p")
	st := aProj.projectHistoryImportState(AccessProject{ID: "p", Name: "memlane", Dataset: "ds"})
	st.StatusChecked = true
	st.Importing = true
	st.ActiveRun = &wire.HistoryImportRunSummary{
		RunID:           "run-proj-1",
		Status:          "running",
		SessionsTouched: 18,
		ImportedQACount: 64,
	}
	ttProj := ui.NewTester(aProj.View, 1200, 820)
	ttProj.Scroll(900, 650, 0, 700)
	save("project-management-importing", ttProj, false)
	save("project-management-importing", ttProj, true)
}
